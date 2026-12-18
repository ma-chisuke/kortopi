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
// driver. Whenever the server is idle outside a transaction, the proxy
// sends a statement of its own before the next message of the client, as a
// pooler in transaction mode does when it hands the server connection over
// (handOverQuery, ADR-0072).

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
	// notIdleCommit passes the commit to the server, drops its answer, and
	// answers with an error message whose ReadyForQuery says that a
	// transaction is open, which PostgreSQL never says after COMMIT.
	notIdleCommit
	// lateCommit passes the commit to the server, and answers with an error
	// message at once. It relays the answer of the server to the commit
	// later, right before what the client sends next, as a pooler that
	// gives the answer of the server to a client that it had answered.
	lateCommit
	// lostCommit passes the commit to the server, drops its answer, and
	// answers with an error message, and then closes the connection of the
	// client, with no ReadyForQuery (ADR-0071).
	lostCommit
	// silentCommit passes the commit to the server, drops its answer, and
	// closes the connection of the client without a message.
	silentCommit
	// heldRefuseCommit closes committing, waits until the test releases the
	// commit, and then does what refuseCommit does: a commit that the
	// server takes long to refuse, which nothing on the server makes since
	// an apply runs the constraints deferred to the commit before its checks
	// (ADR-0084).
	heldRefuseCommit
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
	// hold, when it is not empty, makes the proxy hold the first Parse whose
	// query holds it, until the test closes release: it closes held then.
	hold    string
	held    chan struct{}
	holding atomic.Bool
	// release, in modes leaveCommit and heldRefuseCommit, and for what the
	// proxy holds, is closed by the test when the proxy may go on.
	release chan struct{}
	// committing, in mode heldRefuseCommit, is closed when the proxy holds
	// the commit.
	committing chan struct{}
	// stop is closed when the test ends.
	stop chan struct{}
	// answered is true once the proxy has answered a commit: it answers the
	// first one alone.
	answered atomic.Bool
	// cancels counts the cancel requests that reached the proxy, and
	// cancelled is closed at the first one.
	cancels    atomic.Int32
	cancelled  chan struct{}
	cancelOnce sync.Once
	// pid is the process ID of the first connection of the proxy to the
	// server.
	pid atomic.Uint32
	ln  net.Listener

	mu    sync.Mutex
	conns []net.Conn
}

// startProxy starts a proxy in front of db, which answers the commit of an
// apply as answer says, and stops it when the test ends.
func startProxy(t *testing.T, db *pgtest.DB, answer commitAnswer) *commitProxy {
	t.Helper()
	return startHoldingProxy(t, db, answer, "")
}

// startHoldingProxy starts a proxy as startProxy does, which also holds the
// first Parse whose query holds hold (commitProxy.hold).
func startHoldingProxy(t *testing.T, db *pgtest.DB, answer commitAnswer, hold string) *commitProxy {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &commitProxy{
		t: t, db: db, answer: answer, hold: hold, held: make(chan struct{}),
		release: make(chan struct{}), committing: make(chan struct{}), stop: make(chan struct{}), cancelled: make(chan struct{}), ln: ln,
	}
	go p.accept()
	t.Cleanup(func() {
		close(p.stop)
		_ = ln.Close()
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, c := range p.conns {
			_ = c.Close()
		}
	})
	return p
}

// standIn is something that the tests put between kortopi and the server,
// which listens on a TCP address: the proxy of this file, or the stand-in
// for a connection pooler (poolStandIn).
type standIn interface {
	address() *net.TCPAddr
}

// through returns a copy of e whose command connects through b.
func (e *e2e) through(b standIn) *e2e {
	c := *e
	c.settings = maps.Clone(e.settings)
	addr := b.address()
	c.conn = []string{"--host", addr.IP.String(), "--port", strconv.Itoa(addr.Port), "--user", e.db.Config.User, "--dbname", e.db.Name}
	return &c
}

// address returns the address where the proxy listens.
func (p *commitProxy) address() *net.TCPAddr {
	addr, ok := p.ln.Addr().(*net.TCPAddr)
	if !ok {
		p.t.Fatalf("the proxy listens on %v, not on TCP", p.ln.Addr())
	}
	return addr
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
			p.cancels.Add(1)
			p.cancelOnce.Do(func() { close(p.cancelled) })
			p.cancel(m)
			return
		case *pgproto3.StartupMessage:
			params = maps.Clone(m.Parameters)
		default:
			return
		}
	}
	s := &proxySession{p: p, params: params, client: be, conn: client, idle: true}
	up, err := s.connect()
	if err != nil {
		be.Send(&pgproto3.ErrorResponse{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "08006", Message: "the proxy cannot reach the server: " + err.Error()})
		_ = be.Flush()
		return
	}
	p.pid.CompareAndSwap(0, up.PID)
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
	sendCancel(p.db, m)
}

// sendCancel sends the cancel request m to the server of db.
func sendCancel(db *pgtest.DB, m *pgproto3.CancelRequest) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(db.Config.Host, strconv.Itoa(int(db.Config.Port))))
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
	// conn is the connection of the client.
	conn net.Conn

	// sendMu orders what the proxy sends to the client.
	sendMu sync.Mutex
	// mu guards up, the connection to the server that the client uses;
	// swallow, which is true while the proxy drops the answer of the server
	// to the commit, until its ReadyForQuery; left, the connection whose
	// commit the client leaves, whose messages the proxy drops from the
	// moment the commit goes to the server; and, in mode lateCommit, late,
	// which holds the answer of the server to the commit, and lateDone,
	// which is closed once late holds all of it. idle is true while the
	// server is idle outside a transaction, as the last ReadyForQuery that
	// the client got says, and handing counts the statements of the proxy
	// (handOverQuery) whose answers the proxy drops.
	mu       sync.Mutex
	up       *pgconn.HijackedConn
	swallow  bool
	left     *pgconn.HijackedConn
	late     []byte
	lateDone chan struct{}
	lateOpen bool
	idle     bool
	handing  int
	// trips follows the round trips of the client (tripCheck).
	trips tripCheck
}

// connect connects to the server as the client asked, with the password of
// the role of the test, and takes the connection from the driver.
func (s *proxySession) connect() (*pgconn.HijackedConn, error) {
	up, err := serverConn(s.p.db, s.params)
	if err != nil {
		return nil, err
	}
	s.p.keep(up.Conn)
	return up, nil
}

// serverConn connects to the server of db with the parameters of the startup
// message of a client, as the role of the test, and takes the connection
// from the driver.
func serverConn(db *pgtest.DB, params map[string]string) (*pgconn.HijackedConn, error) {
	cfg := db.Config.Config.Copy()
	cfg.User = params["user"]
	cfg.Database = params["database"]
	cfg.RuntimeParams = make(map[string]string)
	for name, value := range params {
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
	return conn.Hijack()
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
			rfq, ready := msg.(*pgproto3.ReadyForQuery)
			s.mu.Lock()
			current, swallow, late := s.up == up && s.left != up, s.swallow, s.lateOpen
			handing := current && s.handing > 0
			switch {
			case handing:
				if ready {
					s.handing--
				}
			case swallow && current && ready:
				s.swallow = false
			case current && !late && ready:
				s.idle = rfq.TxStatus == 'I'
			}
			if late && current {
				// The message is the proxy's to keep: the next Receive
				// reuses it.
				s.late, err = msg.Encode(s.late)
				if err != nil {
					s.p.t.Error(err)
				}
				if ready {
					s.lateOpen = false
					close(s.lateDone)
				}
			}
			s.mu.Unlock()
			switch {
			case handing:
				// The answer of the statement of the proxy.
			case !current, late:
				// The answer of a commit that the client has left, or that
				// the proxy relays later.
			case swallow && (s.p.answer == lostCommit || s.p.answer == silentCommit):
				if ready {
					s.answerLost()
				}
			case swallow:
				if ready {
					status := byte('I')
					if s.p.answer == notIdleCommit {
						status = 'T'
					}
					s.answerError(status)
				}
			default:
				s.send(msg)
			}
		}
	}()
}

// relayLate sends the client the answer of the server to the commit, in mode
// lateCommit, once it has come whole.
func (s *proxySession) relayLate() error {
	s.mu.Lock()
	done := s.lateDone
	s.mu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
	case <-s.p.stop:
		return errors.New("the test ended")
	}
	s.mu.Lock()
	late := s.late
	s.late, s.lateDone = nil, nil
	s.mu.Unlock()
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	_, err := s.conn.Write(late)
	return err
}

// send sends msg to the client.
func (s *proxySession) send(msg pgproto3.BackendMessage) {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	s.client.Send(msg)
	_ = s.client.Flush()
}

// answerError answers the commit with the error message of the proxy, and a
// ReadyForQuery whose status of the transaction is status: 'I' says that no
// transaction is open, as a pooler does.
func (s *proxySession) answerError(status byte) {
	s.mu.Lock()
	s.idle = status == 'I'
	s.mu.Unlock()
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	s.client.Send(poolerError)
	s.client.Send(&pgproto3.ReadyForQuery{TxStatus: status})
	_ = s.client.Flush()
}

// answerLost answers the commit with the error message of the proxy in mode
// lostCommit, and with nothing in mode silentCommit, and closes the
// connection of the client, with no ReadyForQuery.
func (s *proxySession) answerLost() {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.p.answer == lostCommit {
		s.client.Send(poolerError)
		_ = s.client.Flush()
	}
	_ = s.conn.Close()
}

// relay passes what the client sends to the server, and answers the first
// commit as the proxy says. It holds the first Parse that commitProxy.hold
// names, until the test releases it.
func (s *proxySession) relay() {
	for {
		msg, err := s.client.Receive()
		if err != nil {
			return
		}
		if err := s.relayLate(); err != nil {
			return
		}
		if q, ok := msg.(*pgproto3.Query); ok && strings.HasSuffix(q.String, "; COMMIT") && !s.p.answered.Swap(true) {
			if err := s.commit(q); err != nil {
				return
			}
			continue
		}
		if m, ok := msg.(*pgproto3.Parse); ok && s.p.hold != "" && strings.Contains(m.Query, s.p.hold) && !s.p.holding.Swap(true) {
			close(s.p.held)
			select {
			case <-s.p.release:
			case <-s.p.stop:
				return
			}
		}
		if err := s.toServer(msg); err != nil {
			return
		}
		if _, ok := msg.(*pgproto3.Terminate); ok {
			return
		}
	}
}

// toServer sends msg on the connection of the client to the server, after
// the statement of the proxy when the server is idle outside a transaction
// (handOverQuery).
func (s *proxySession) toServer(msg pgproto3.FrontendMessage) error {
	buf, err := msg.Encode(nil)
	if err != nil {
		return err
	}
	s.mu.Lock()
	up := s.up
	if why := s.trips.see(buf[0], s.idle); why != "" {
		s.p.t.Errorf("the proxy got %s", why)
	}
	if s.idle {
		s.idle = false
		s.handing++
		up.Frontend.Send(handOverQuery(s.params["application_name"]))
	}
	s.mu.Unlock()
	up.Frontend.Send(msg)
	return up.Frontend.Flush()
}

// commit answers the commit q as the proxy says.
func (s *proxySession) commit(q *pgproto3.Query) error {
	switch s.p.answer {
	case passCommit, notIdleCommit, lostCommit, silentCommit:
		s.mu.Lock()
		s.swallow = true
		s.mu.Unlock()
		return s.toServer(q)
	case lateCommit:
		s.mu.Lock()
		s.lateOpen, s.lateDone = true, make(chan struct{})
		s.mu.Unlock()
		if err := s.toServer(q); err != nil {
			return err
		}
		s.answerError('I')
		return nil
	case refuseCommit, heldRefuseCommit:
		if s.p.answer == heldRefuseCommit {
			close(s.p.committing)
			<-s.p.release
		}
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
		s.answerError('I')
		return nil
	}
	return errors.New("no such answer")
}

// causeFromBetween is what the cause of a commit whose outcome is not known
// says after an error message that did not come from PostgreSQL (ADR-0070).
const causeFromBetween = ", which did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler"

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
				want := lines("kortopi: commit: query timeout: "+fromBetween, "kortopi: nothing was changed")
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
				want := unknownLine(pid, xid, "ERROR: query timeout (SQLSTATE 08P01)"+causeFromBetween+", and then the server said that the transaction was still in progress")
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
				// The key fails where the apply runs the constraints deferred
				// to the commit, after its last write (ADR-0084).
				wantStderr := lines(
					`kortopi: run the constraints deferred to the commit: insert or update on table "child" violates foreign key constraint "child_parent_id_fkey" `+
						`(detail: Key (parent_id)=(9) is not present in table "parent".) (constraint: child_parent_id_fkey): `+
						"a foreign key deferred to the commit failed when the apply checked it after every write: "+
						"a row refers to a row that does not exist, or a row that the apply deleted is still referenced: "+
						"declare the referenced row, or keep in the declaration a row that other rows reference",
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

// TestCommitQuestionThroughAPooler applies through something between kortopi
// and the server that answers the commit with an error message, while the
// server makes the commit, and that holds the question of what became of
// the transaction, or the read before the commit, or answers as PostgreSQL
// never does. kortopi says why the question ended: the bound of the wait, or
// the second interrupt, which ends it at once; and no cancel request leaves
// kortopi once the commit has started. The first interrupt during the
// question does not end it, as it does not end the commit; during the read
// before the commit, it stops the apply, which changed nothing. An answer
// that PostgreSQL never sends leaves the outcome not known, and never makes
// kortopi say what the server did not say. A connection that is lost after
// the error message, or without one, leaves no connection to ask on, and
// the outcome not known (ADR-0043, ADR-0069, ADR-0071).
func TestCommitQuestionThroughAPooler(t *testing.T) {
	planned := lines(
		"m.status (upsert, key: code)",
		`  ~ code=paid  label: Paid -> "Paid in full"`,
		"  0 to insert, 1 to update",
		"",
		"Plan: 0 to insert, 1 to update, 0 to delete in 1 table.",
	)
	applied := planned + lines("", "Applied: 0 inserted, 1 updated, 0 deleted.")
	notice := "kortopi: " + errCommitStarted.Error() + "\n"
	const (
		rows      = "SELECT string_agg(code || '=' || label, ' ' ORDER BY code) FROM m.status"
		changed   = "open=Open paid=Paid in full"
		unchanged = "open=Open paid=Paid"
		timeout   = "ERROR: query timeout (SQLSTATE 08P01)"
	)
	// within fails the test unless ch is closed within a minute.
	within := func(t *testing.T, ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(time.Minute):
			t.Fatalf("%s did not come", what)
		}
	}
	for _, base := range eachServer(t) {
		t.Run(base.Name, func(t *testing.T) {
			t.Parallel()
			// setUp returns a database with the table of the tests, a proxy
			// in front of it, and the directory of the declaration.
			setUp := func(t *testing.T, answer commitAnswer, hold string) (*pgtest.DB, *commitProxy, *e2e, string) {
				t.Helper()
				db := base.Database(t)
				db.Exec(t, statusSchema)
				p := startHoldingProxy(t, db, answer, hold)
				dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
				return db, p, connect(t, db).through(p), dir
			}
			// named returns the session and the transaction of the apply: the
			// process of the first connection of the proxy, and the
			// transaction that wrote the changed row.
			named := func(t *testing.T, db *pgtest.DB, p *commitProxy) (pid, xid string) {
				t.Helper()
				return fmt.Sprint(p.pid.Load()), db.Query(t, "SELECT xmin FROM m.status WHERE code = 'paid'")[0][0]
			}
			for _, tt := range []struct {
				name   string
				answer commitAnswer
				cause  string
			}{
				{
					name: "a connection lost after the error message", answer: lostCommit,
					cause: timeout + causeFromBetween + ", and then the connection had closed, so the session could not ask the server what became of the transaction",
				},
				{name: "a connection lost without a message", answer: silentCommit, cause: "conn closed: " + lostWithout},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db, p, e, dir := setUp(t, tt.answer, "")
					code, stdout, stderr := e.command(t, "apply", "--dir", dir)
					pid, xid := named(t, db, p)
					want := unknownLine(pid, xid, tt.cause)
					if code != exitError || stdout != planned || stderr != want {
						t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, stdout, stderr, exitError, planned, want)
					}
					// The server made the commit, which the error does not
					// deny.
					if got := db.Query(t, rows); got[0][0] != changed {
						t.Errorf("rows after the apply: %v, want the commit that the server made", got)
					}
				})
			}
			t.Run("no answer to the question", func(t *testing.T) {
				t.Parallel()
				db, p, e, dir := setUp(t, passCommit, "pg_xact_status(")
				r, _ := e.start(t, nil, "apply", "--dir", dir)
				within(t, p.held, "the question")
				start := time.Now()
				code := r.wait(t)
				elapsed := time.Since(start)
				pid, xid := named(t, db, p)
				want := unknownLine(pid, xid, timeout+causeFromBetween+", and then the server did not answer the question of what became of the transaction within 2s")
				if code != exitError || r.stdout.String() != planned || r.stderr.String() != want {
					t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, r.stdout.String(), r.stderr.String(), exitError, planned, want)
				}
				// The bound started as the session asked, right before the
				// proxy held the question.
				if elapsed < 1500*time.Millisecond || elapsed > 10*time.Second {
					t.Errorf("the question ended %v after it reached the proxy, want about 2s", elapsed)
				}
				if n := p.cancels.Load(); n != 0 {
					t.Errorf("%d cancel requests reached the proxy, want none", n)
				}
				if got := db.Query(t, rows); got[0][0] != changed {
					t.Errorf("rows after the apply: %v, want the commit that the server made", got)
				}
			})
			t.Run("a second interrupt during the question", func(t *testing.T) {
				t.Parallel()
				db, p, e, dir := setUp(t, passCommit, "pg_xact_status(")
				again := make(chan struct{})
				r, interrupt := e.start(t, again, "apply", "--dir", dir)
				within(t, p.held, "the question")
				interrupt()
				r.stderr.waitFor(t, notice)
				close(again)
				start := time.Now()
				code := r.wait(t)
				pid, xid := named(t, db, p)
				want := notice + unknownLine(pid, xid, timeout+causeFromBetween+", and then, as the session asked the server what became of the transaction, "+
					"a second interrupt gave up the wait for the answer")
				if code != exitError || r.stderr.String() != want {
					t.Errorf("kortopi apply = %d, stderr\n%s\nwant %d, stderr\n%s", code, r.stderr.String(), exitError, want)
				}
				if elapsed := time.Since(start); elapsed > time.Second {
					t.Errorf("kortopi exited %v after the second interrupt, want at once", elapsed)
				}
				if n := p.cancels.Load(); n != 0 {
					t.Errorf("%d cancel requests reached the proxy, want none", n)
				}
			})
			t.Run("a first interrupt during the question", func(t *testing.T) {
				t.Parallel()
				db, p, e, dir := setUp(t, passCommit, "pg_xact_status(")
				r, interrupt := e.start(t, nil, "apply", "--dir", dir)
				within(t, p.held, "the question")
				interrupt()
				r.stderr.waitFor(t, notice)
				close(p.release)
				code := r.wait(t)
				want := notice + "note: the commit was made, although its answer was an error that did not come from the commit of PostgreSQL, " +
					"such as one of a connection pooler between kortopi and the server: " + timeout + ": the server confirms that the transaction committed\n"
				if code != exitOK || r.stdout.String() != applied || r.stderr.String() != want {
					t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, r.stdout.String(), r.stderr.String(), exitOK, applied, want)
				}
				if n := p.cancels.Load(); n != 0 {
					t.Errorf("%d cancel requests reached the proxy, want none", n)
				}
				if got := db.Query(t, rows); got[0][0] != changed {
					t.Errorf("rows after the apply: %v, want the declared rows", got)
				}
			})
			t.Run("an interrupt during the read before the commit", func(t *testing.T) {
				t.Parallel()
				db, p, e, dir := setUp(t, passCommit, "pg_current_xact_id_if_assigned(")
				r, interrupt := e.start(t, nil, "apply", "--dir", dir)
				within(t, p.held, "the read before the commit")
				interrupt()
				// The read is a statement before the commit, which the
				// interrupt cancels; the proxy lets it reach the server once
				// the cancel request has come.
				within(t, p.cancelled, "the cancel request")
				close(p.release)
				code := r.wait(t)
				want := "kortopi: interrupted: the apply was stopped\nkortopi: nothing was changed\n"
				if code != exitError || r.stdout.String() != planned || r.stderr.String() != want {
					t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, r.stdout.String(), r.stderr.String(), exitError, planned, want)
				}
				if p.answered.Load() {
					t.Error("the commit reached the proxy after the interrupt")
				}
				if got := db.Query(t, rows); got[0][0] != unchanged {
					t.Errorf("rows after the apply: %v, want them unchanged", got)
				}
			})
			t.Run("an error whose ReadyForQuery is not idle", func(t *testing.T) {
				t.Parallel()
				db, p, e, dir := setUp(t, notIdleCommit, "")
				code, stdout, stderr := e.command(t, "apply", "--dir", dir)
				pid, xid := named(t, db, p)
				// The driver closes the connection after such an answer.
				want := unknownLine(pid, xid, timeout+causeFromBetween+", and then the connection had closed, so the session could not ask the server what became of the transaction")
				if code != exitError || stdout != planned || stderr != want {
					t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, stdout, stderr, exitError, planned, want)
				}
			})
			t.Run("the answer of the commit after the error", func(t *testing.T) {
				t.Parallel()
				db, p, e, dir := setUp(t, lateCommit, "")
				code, stdout, stderr := e.command(t, "apply", "--dir", dir)
				pid, xid := named(t, db, p)
				// The driver reads the answer of the commit, whose first
				// statement returns a column for each setting that the
				// commit sets again, as the answer of the question, which
				// then fails: no answer is taken for another. The words of
				// the driver after "failed: " are its own, and its count of
				// the columns follows the settings that kortopi pins, so
				// the test pins the start of them alone.
				const driver = "number of field descriptions must equal number of destinations"
				before, after, _ := strings.Cut(unknownLine(pid, xid, timeout+causeFromBetween+", and then the question of what became of the transaction failed: \x00"), "\x00")
				rest, starts := strings.CutPrefix(stderr, before)
				if code != exitError || stdout != planned || !starts || !strings.HasPrefix(rest, driver) || !strings.HasSuffix(rest, after) {
					t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s%s...%s", code, stdout, stderr, exitError, planned, before, driver, after)
				}
				if got := db.Query(t, rows); got[0][0] != changed {
					t.Errorf("rows after the apply: %v, want the commit that the server made", got)
				}
			})
		})
	}
}
