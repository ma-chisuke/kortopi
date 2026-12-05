//go:build integration

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/ma-chisuke/kortopi/internal/postgres/pgtest"
)

// The tests of this file put something between kortopi and the server that
// answers the commit of an apply with an error message of severity ERROR,
// as a connection pooler can when its own limit of time passes, while the
// server goes on with the commit or not (ADR-0069). The tests start no
// pooler: the proxy below speaks the protocol with the packages of the
// driver.

// commitAnswer is how the proxy answers the commit of an apply, the query
// that ends with "; COMMIT" (commitSQL). Every other message passes.
type commitAnswer int

const (
	// passCommit passes the commit to the server, drops its answer, and
	// answers with an error message.
	passCommit commitAnswer = iota
	// refuseCommit sends ROLLBACK to the server instead of the commit, and
	// answers with an error message.
	refuseCommit
	// leaveCommit passes the commit to the server, waits until the test
	// releases it, and then answers with an error message, and gives the
	// client a new connection to the server, as a pooler in transaction mode
	// does, while the commit goes on in the first one.
	leaveCommit
)

// poolerError is the error message that the proxy sends instead of the
// answer of the commit.
var poolerError = &pgproto3.ErrorResponse{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "08P01", Message: "query timeout"}

// commitProxy is a server of the protocol of PostgreSQL in front of db, which
// every client reaches as its role, without a password.
type commitProxy struct {
	t      *testing.T
	db     *pgtest.DB
	answer commitAnswer
	// release, in mode leaveCommit, is closed by the test when the proxy may
	// answer the commit.
	release chan struct{}
	// answered is true once the proxy has answered a commit: it answers the
	// first one alone.
	answered atomic.Bool
	ln       net.Listener

	mu    sync.Mutex
	conns []net.Conn
}

// startProxy starts a proxy in front of db, which answers the commit of an
// apply as answer says, and stops it when the test ends.
func startProxy(t *testing.T, db *pgtest.DB, answer commitAnswer) *commitProxy {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &commitProxy{t: t, db: db, answer: answer, release: make(chan struct{}), ln: ln}
	go p.accept()
	t.Cleanup(func() {
		_ = ln.Close()
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, c := range p.conns {
			_ = c.Close()
		}
	})
	return p
}

// through returns a copy of e whose command connects through the proxy.
func (e *e2e) through(p *commitProxy) *e2e {
	c := *e
	c.settings = maps.Clone(e.settings)
	addr, ok := p.ln.Addr().(*net.TCPAddr)
	if !ok {
		p.t.Fatalf("the proxy listens on %v, not on TCP", p.ln.Addr())
	}
	c.conn = []string{"--host", addr.IP.String(), "--port", strconv.Itoa(addr.Port), "--user", e.db.Config.User, "--dbname", e.db.Name}
	return &c
}

// keep records a connection that the proxy closes when the test ends.
func (p *commitProxy) keep(c net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conns = append(p.conns, c)
}

func (p *commitProxy) accept() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.keep(c)
		go p.serve(c)
	}
}

// serve serves one client: it takes the startup message, connects to the
// server with its parameters, and relays the messages until either side
// ends. A cancel request goes to the server as it came.
func (p *commitProxy) serve(client net.Conn) {
	defer func() { _ = client.Close() }()
	be := pgproto3.NewBackend(client, client)
	var params map[string]string
	for params == nil {
		msg, err := be.ReceiveStartupMessage()
		if err != nil {
			return
		}
		switch m := msg.(type) {
		case *pgproto3.SSLRequest, *pgproto3.GSSEncRequest:
			if _, err := client.Write([]byte("N")); err != nil {
				return
			}
		case *pgproto3.CancelRequest:
			p.cancel(m)
			return
		case *pgproto3.StartupMessage:
			params = maps.Clone(m.Parameters)
		default:
			return
		}
	}
	s := &proxySession{p: p, params: params, client: be}
	up, err := s.connect()
	if err != nil {
		be.Send(&pgproto3.ErrorResponse{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "08006", Message: "the proxy cannot reach the server: " + err.Error()})
		_ = be.Flush()
		return
	}
	be.Send(&pgproto3.AuthenticationOk{})
	for name, value := range up.ParameterStatuses {
		be.Send(&pgproto3.ParameterStatus{Name: name, Value: value})
	}
	be.Send(&pgproto3.BackendKeyData{ProcessID: up.PID, SecretKey: up.SecretKey})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if err := be.Flush(); err != nil {
		return
	}
	s.use(up)
	s.relay()
}

// cancel sends a cancel request to the server.
func (p *commitProxy) cancel(m *pgproto3.CancelRequest) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(p.db.Config.Host, strconv.Itoa(int(p.db.Config.Port))))
	if err != nil {
		return
	}
	defer func() { _ = c.Close() }()
	buf, err := m.Encode(nil)
	if err != nil {
		return
	}
	_, _ = c.Write(buf)
	_, _ = io.Copy(io.Discard, c)
}

// proxySession is the relay of one client.
type proxySession struct {
	p      *commitProxy
	params map[string]string
	client *pgproto3.Backend

	// sendMu orders what the proxy sends to the client.
	sendMu sync.Mutex
	// mu guards up, the connection to the server that the client uses;
	// swallow, which is true while the proxy drops the answer of the server
	// to the commit, until its ReadyForQuery; and left, the connection whose
	// commit the client leaves, whose messages the proxy drops from the
	// moment the commit goes to the server.
	mu      sync.Mutex
	up      *pgconn.HijackedConn
	swallow bool
	left    *pgconn.HijackedConn
}

// connect connects to the server as the client asked, with the password of
// the role of the test, and takes the connection from the driver.
func (s *proxySession) connect() (*pgconn.HijackedConn, error) {
	cfg := s.p.db.Config.Config.Copy()
	cfg.User = s.params["user"]
	cfg.Database = s.params["database"]
	cfg.RuntimeParams = make(map[string]string)
	for name, value := range s.params {
		if name != "user" && name != "database" {
			cfg.RuntimeParams[name] = value
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := conn.SyncConn(ctx); err != nil {
		return nil, err
	}
	up, err := conn.Hijack()
	if err != nil {
		return nil, err
	}
	s.p.keep(up.Conn)
	return up, nil
}

// use makes up the connection of the client, and relays what the server
// sends on it, until the client gets another one.
func (s *proxySession) use(up *pgconn.HijackedConn) {
	s.mu.Lock()
	s.up = up
	s.mu.Unlock()
	go func() {
		for {
			msg, err := up.Frontend.Receive()
			if err != nil {
				return
			}
			s.mu.Lock()
			current, swallow := s.up == up && s.left != up, s.swallow
			if swallow && current {
				if _, ok := msg.(*pgproto3.ReadyForQuery); ok {
					s.swallow = false
				}
			}
			s.mu.Unlock()
			switch {
			case !current:
				// The answer of a commit that the client has left.
			case swallow:
				if _, ok := msg.(*pgproto3.ReadyForQuery); ok {
					s.answerError()
				}
			default:
				s.send(msg)
			}
		}
	}()
}

// send sends msg to the client.
func (s *proxySession) send(msg pgproto3.BackendMessage) {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	s.client.Send(msg)
	_ = s.client.Flush()
}

// answerError answers the commit with the error message of the proxy, and
// says that no transaction is open, as a pooler does.
func (s *proxySession) answerError() {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	s.client.Send(poolerError)
	s.client.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	_ = s.client.Flush()
}

// relay passes what the client sends to the server, and answers the first
// commit as the proxy says.
func (s *proxySession) relay() {
	for {
		msg, err := s.client.Receive()
		if err != nil {
			return
		}
		if q, ok := msg.(*pgproto3.Query); ok && strings.HasSuffix(q.String, "; COMMIT") && !s.p.answered.Swap(true) {
			if err := s.commit(q); err != nil {
				return
			}
			continue
		}
		if err := s.toServer(msg); err != nil {
			return
		}
		if _, ok := msg.(*pgproto3.Terminate); ok {
			return
		}
	}
}

// toServer sends msg on the connection of the client to the server.
func (s *proxySession) toServer(msg pgproto3.FrontendMessage) error {
	s.mu.Lock()
	up := s.up
	s.mu.Unlock()
	up.Frontend.Send(msg)
	return up.Frontend.Flush()
}

// commit answers the commit q as the proxy says.
func (s *proxySession) commit(q *pgproto3.Query) error {
	switch s.p.answer {
	case passCommit:
		s.mu.Lock()
		s.swallow = true
		s.mu.Unlock()
		return s.toServer(q)
	case refuseCommit:
		s.mu.Lock()
		s.swallow = true
		s.mu.Unlock()
		return s.toServer(&pgproto3.Query{String: "ROLLBACK"})
	case leaveCommit:
		s.mu.Lock()
		s.left = s.up
		s.mu.Unlock()
		if err := s.toServer(q); err != nil {
			return err
		}
		<-s.p.release
		up, err := s.connect()
		if err != nil {
			return err
		}
		s.use(up)
		s.answerError()
		return nil
	}
	return errors.New("no such answer")
}

// unknownLine is the line of a commit whose outcome is not known, which names
// the session pid and the transaction xid, with its cause.
func unknownLine(pid, xid, cause string) string {
	return "kortopi: commit the apply: the commit got no answer from the database, so it is not known whether the changes were made: " +
		"run kortopi plan to see the state of the database once the session of the apply has ended its commit on the server, as a plan does not see the changes before: " +
		"the session is pid " + pid + " in pg_stat_activity, and SELECT pg_xact_status('" + xid + "') on that server tells what became of its transaction: " +
		"committed, aborted, or in progress, unless the server has restarted or failed over since: " +
		"the pid and the ID can then name another session and another transaction, and only a plan tells (cause: " + cause + ")\n"
}

// TestCommitAnsweredByAPooler applies through something between kortopi and
// the server that answers the commit with an error message of severity
// ERROR, which PostgreSQL sends when it refuses a commit. kortopi asks the
// server what became of the transaction, on the same connection, and says
// what the server tells: the commit was made, and the apply succeeds with a
// note of the error; the transaction aborted, and nothing was changed; or it
// is in progress, as while the commit waits for a synchronous standby, and
// the outcome is not known, with the session and the transaction to ask
// about. Without anything between, a commit that PostgreSQL refuses says
// what it said before (ADR-0069).
func TestCommitAnsweredByAPooler(t *testing.T) {
	planned := lines(
		"m.status (upsert, key: code)",
		`  ~ code=paid  label: Paid -> "Paid in full"`,
		"  0 to insert, 1 to update",
		"",
		"Plan: 0 to insert, 1 to update, 0 to delete in 1 table.",
	)
	applied := planned + lines("", "Applied: 0 inserted, 1 updated, 0 deleted.")
	const rows = "SELECT string_agg(code || '=' || label, ' ' ORDER BY code) FROM m.status"
	for _, base := range eachServer(t) {
		t.Run(base.Name, func(t *testing.T) {
			t.Parallel()
			t.Run("the server made the commit", func(t *testing.T) {
				t.Parallel()
				db := base.Database(t)
				db.Exec(t, statusSchema)
				e := connect(t, db).through(startProxy(t, db, passCommit))
				dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
				code, stdout, stderr := e.command(t, "apply", "--dir", dir)
				want := "note: the commit was made, although its answer was an error that did not come from the commit of PostgreSQL, " +
					"such as one of a connection pooler between kortopi and the server: ERROR: query timeout (SQLSTATE 08P01): " +
					"the server confirms that the transaction committed\n"
				if code != exitOK || stdout != applied || stderr != want {
					t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, stdout, stderr, exitOK, applied, want)
				}
				if got := db.Query(t, rows); got[0][0] != "open=Open paid=Paid in full" {
					t.Errorf("rows after the apply: %v, want the declared rows", got)
				}
			})
			t.Run("the transaction aborted", func(t *testing.T) {
				t.Parallel()
				db := base.Database(t)
				db.Exec(t, statusSchema)
				e := connect(t, db).through(startProxy(t, db, refuseCommit))
				dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
				code, stdout, stderr := e.command(t, "apply", "--dir", dir)
				want := lines("kortopi: commit: query timeout", "kortopi: nothing was changed")
				if code != exitError || stdout != planned || stderr != want {
					t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, stdout, stderr, exitError, planned, want)
				}
				if got := db.Query(t, rows); got[0][0] != "open=Open paid=Paid" {
					t.Errorf("rows after the apply: %v, want them unchanged", got)
				}
			})
			t.Run("the commit waits for a synchronous standby", func(t *testing.T) {
				t.Parallel()
				// The setting is one of the whole server, so the test starts
				// a server of its own.
				srv := base.Start(t, "-c", "synchronous_standby_names=nobody")
				db := srv.Database(t)
				db.Exec(t, statusSchema)
				p := startProxy(t, db, leaveCommit)
				// The session of the apply asks for the wait, which the
				// servers of the tests leave off.
				e := connect(t, db).withOptions("-c synchronous_commit=on").through(p)
				dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
				dialects := e.dialects(t)
				type result struct {
					code           int
					stdout, stderr string
				}
				done := make(chan result, 1)
				go func() {
					code, stdout, stderr := runTest(t, append([]string{"apply", "--dir", dir}, e.conn...), dialects)
					done <- result{code, stdout, stderr}
				}()
				pid := waitForKortopi(t, db, "wait_event = 'SyncRep'")
				xid := db.Query(t, "SELECT backend_xid FROM pg_stat_activity WHERE pid = "+pid)[0][0]
				close(p.release)
				var r result
				select {
				case r = <-done:
				case <-time.After(time.Minute):
					t.Fatal("the apply did not end")
				}
				want := unknownLine(pid, xid, "ERROR: query timeout (SQLSTATE 08P01), and then the server said that the transaction was still in progress")
				if r.code != exitError || r.stdout != planned || r.stderr != want {
					t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", r.code, r.stdout, r.stderr, exitError, planned, want)
				}
				// What the error says is true: the commit is in progress, and
				// the rows are as they were until the session ends it.
				if got := db.Query(t, "SELECT pg_xact_status('"+xid+"'), ("+rows+")"); fmt.Sprint(got) != "[[in progress open=Open paid=Paid]]" {
					t.Errorf("the transaction and the rows during the commit: %v, want it in progress and the rows unchanged", got)
				}
				db.Exec(t, "SELECT pg_cancel_backend("+pid+")")
				for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
					if got := db.Query(t, "SELECT pg_xact_status('"+xid+"'), ("+rows+")"); fmt.Sprint(got) == "[[committed open=Open paid=Paid in full]]" {
						return
					}
				}
				t.Errorf("the commit did not end: %v", db.Query(t, "SELECT pg_xact_status('"+xid+"'), ("+rows+")"))
			})
			t.Run("a deferred foreign key without anything between", func(t *testing.T) {
				t.Parallel()
				db := base.Database(t)
				db.Exec(t, `CREATE SCHEMA m;
					CREATE TABLE m.parent (id integer PRIMARY KEY);
					CREATE TABLE m.child (id integer PRIMARY KEY, parent_id integer REFERENCES m.parent DEFERRABLE INITIALLY DEFERRED);
					INSERT INTO m.parent VALUES (1);
					INSERT INTO m.child VALUES (1, 1);`)
				e := connect(t, db)
				dir := writeFiles(t, map[string]string{"m/child.csv": "id,parent_id\n1,1\n2,9\n"})
				code, stdout, stderr := e.command(t, "apply", "--dir", dir)
				wantStdout := lines(
					"m.child (upsert, key: id)",
					"  + id=2  parent_id=9",
					"  1 to insert, 0 to update",
					"",
					"Plan: 1 to insert, 0 to update, 0 to delete in 1 table.",
				)
				wantStderr := lines(
					`kortopi: commit: insert or update on table "child" violates foreign key constraint "child_parent_id_fkey" `+
						`(detail: Key (parent_id)=(9) is not present in table "parent".) (constraint: child_parent_id_fkey): `+
						"a deferred foreign key failed at the commit: a row refers to a row that does not exist, or a deleted row is still referenced",
					"kortopi: nothing was changed",
				)
				if code != exitError || stdout != wantStdout || stderr != wantStderr {
					t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, stdout, stderr, exitError, wantStdout, wantStderr)
				}
				if got := db.Query(t, "SELECT string_agg(id || '=' || parent_id, ' ' ORDER BY id) FROM m.child"); got[0][0] != "1=1" {
					t.Errorf("rows after the apply: %v, want them unchanged", got)
				}
			})
		})
	}
}
