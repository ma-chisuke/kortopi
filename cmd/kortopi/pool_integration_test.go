//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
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

// The tests start no connection pooler (ADR-0019, ADR-0070). This file holds
// a stand-in for one in transaction mode, which speaks the protocol with the
// packages of the driver: it gives a client a server connection of its pool
// from the first message that the client sends outside a transaction until
// the end of the transaction, or of the round trip outside one, and the
// client waits meanwhile while every server connection of the pool is in
// use. Each time it gives a client a server connection, it first sends a
// statement of its own on it, as a pooler does (handOverQuery): a statement
// outside a transaction that takes two round trips fails then, as it fails
// behind a pooler, and the stand-in fails the test on it too (tripCheck),
// also when kortopi takes that failure for something else (ADR-0072). Its
// limits answer as a pooler does, with error messages that carry a severity,
// a SQLSTATE, and a message, and no field that PostgreSQL adds: one on the
// wait of a client for a server connection, and one on the time of a query,
// which closes the server connection with no cancel request, as a pooler
// did, so that the session on the server runs on with its statement and its
// locks until the statement ends (ADR-0075).

// The error messages of the limits of the stand-in. Both close the
// connection of the client, so both are FATAL, as a pooler sent them, with
// the severity only in the field that PostgreSQL translates, and not in the
// one that it never translates (ADR-0072). The limit on a query can also end
// it with an ERROR before the close, or with the close alone
// (queryEndsWith): the reader of the driver for a statement of the simple
// protocol, or for a batch, loses an ERROR that the close follows, and
// kortopi says what it lost (ADR-0070, ADR-0071).
var (
	poolWaitEnded = &pgproto3.ErrorResponse{Severity: "FATAL", Code: "08P01", Message: "query_wait_timeout"}
	queryTimedOut = &pgproto3.ErrorResponse{Severity: "FATAL", Code: "08P01", Message: "query timeout"}
)

// poolStandIn is the stand-in for a connection pooler in transaction mode in
// front of db, which every client reaches as the role of the test, without
// a password.
type poolStandIn struct {
	t  *testing.T
	db *pgtest.DB
	ln net.Listener
	// slots holds a token for each server connection of the pool that no
	// client uses.
	slots chan struct{}
	// waitLimit ends the wait of a client for a server connection, and
	// queryLimit a statement, from the message that ends it, as a Sync, to
	// its answer. Zero is no limit. queryLimit holds from the first message
	// of a client that holds limitFrom on, so that the speed of the machine
	// does not decide which statement it ends.
	waitLimit, queryLimit time.Duration
	limitFrom             []byte
	// queryEnd is the error message with which queryLimit ends a
	// statement, before it closes the connection of the client, or nil for
	// none.
	queryEnd *pgproto3.ErrorResponse
	// login makes the start of each session wait for a server connection
	// too, as a pooler that checks the password with one.
	login bool
	// inTurn hands out the idle server connection that came back to the pool
	// first, rather than last, so that two round trips of a client in a row
	// outside a transaction get two server connections of a pool of two in
	// turn, as a pooler can hand them out.
	inTurn bool
	// statuses are the parameters of the server that the stand-in reports
	// at the start of each session.
	statuses map[string]string
	stop     chan struct{}

	// waiting counts the clients that wait for a server connection now, and
	// waited the waits that have begun. passed counts the cancel requests
	// that the stand-in passed on to a server connection, and ignored those
	// of a client that waited for one, which it does not pass on, as a
	// pooler does not.
	waiting, waited, passed, ignored atomic.Int32

	// held is the statement that the stand-in holds back, or nil
	// (holdBack).
	held atomic.Pointer[heldStatement]

	mu      sync.Mutex
	idle    []*pgconn.HijackedConn
	clients map[uint32]*poolClient
	nextPID uint32
	conns   []net.Conn
}

// heldStatement is a statement that the stand-in holds back from the server
// connection of the first client that sends it: came is closed when it
// comes, and release lets it go on.
type heldStatement struct {
	sql     []byte
	came    chan struct{}
	release chan struct{}
	taken   atomic.Bool
}

// holdBack makes the stand-in hold back the first message of a client that
// holds sql, before it reaches the server connection of the client, until
// release is called; came is closed when such a message comes. The client
// keeps its server connection meanwhile, as in a transaction.
func (p *poolStandIn) holdBack(sql string) (came <-chan struct{}, release func()) {
	h := &heldStatement{sql: []byte(sql), came: make(chan struct{}), release: make(chan struct{})}
	p.held.Store(h)
	var once sync.Once
	return h.came, func() { once.Do(func() { close(h.release) }) }
}

// hold holds back m when it is the statement of holdBack, until the test
// releases it, and reports whether the client can go on.
func (c *poolClient) hold(m clientMessage) bool {
	h := c.p.held.Load()
	if h == nil || !bytes.Contains(m.buf, h.sql) || !h.taken.CompareAndSwap(false, true) {
		return true
	}
	close(h.came)
	select {
	case <-h.release:
		return true
	case <-c.gone:
		return false
	case <-c.p.stop:
		return false
	}
}

// startPool starts a stand-in in front of db with a pool of size server
// connections, which the options adjust, and stops it when the test ends.
func startPool(t *testing.T, db *pgtest.DB, size int, options ...func(*poolStandIn)) *poolStandIn {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	template, err := serverConn(db, map[string]string{"user": db.Config.User, "database": db.Name})
	if err != nil {
		t.Fatal(err)
	}
	_ = template.Conn.Close()
	p := &poolStandIn{
		t: t, db: db, ln: ln, slots: make(chan struct{}, size), statuses: maps.Clone(template.ParameterStatuses),
		stop: make(chan struct{}), clients: make(map[uint32]*poolClient), nextPID: 1 << 22, queryEnd: queryTimedOut,
	}
	for range size {
		p.slots <- struct{}{}
	}
	for _, o := range options {
		o(p)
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

// waitLimit, queryLimit, queryEndsWith, loginWaits, and inTurn are the
// options of startPool. queryLimit limits the time of a query to one second,
// from the first one whose text starts with from on.
func waitLimit(d time.Duration) func(*poolStandIn) {
	return func(p *poolStandIn) { p.waitLimit = d }
}

func queryLimit(from string) func(*poolStandIn) {
	return func(p *poolStandIn) { p.queryLimit, p.limitFrom = time.Second, []byte(from) }
}

func queryEndsWith(m *pgproto3.ErrorResponse) func(*poolStandIn) {
	return func(p *poolStandIn) { p.queryEnd = m }
}

func loginWaits(p *poolStandIn) {
	p.login = true
}

func inTurn(p *poolStandIn) {
	p.inTurn = true
}

// address returns the address where the stand-in listens.
func (p *poolStandIn) address() *net.TCPAddr {
	addr, ok := p.ln.Addr().(*net.TCPAddr)
	if !ok {
		p.t.Fatalf("the stand-in listens on %v, not on TCP", p.ln.Addr())
	}
	return addr
}

// keep records a connection that the stand-in closes when the test ends.
func (p *poolStandIn) keep(c net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conns = append(p.conns, c)
}

// client connects to the stand-in as a client of its own, as the role of
// the test, and closes the connection when the test ends.
func (p *poolStandIn) client(t *testing.T) *pgconn.PgConn {
	t.Helper()
	addr := p.address()
	cfg := p.db.Config.Config.Copy()
	port, err := strconv.ParseUint(strconv.Itoa(addr.Port), 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Host, cfg.Port, cfg.TLSConfig, cfg.Fallbacks = addr.IP.String(), uint16(port), nil, nil
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	conn, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// hold connects to the stand-in as a client of its own, and holds a server
// connection of the pool in a transaction until the test calls the function
// that it returns, or ends.
func (p *poolStandIn) hold(t *testing.T) (release func()) {
	t.Helper()
	conn := p.client(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if _, err := conn.Exec(ctx, "BEGIN; SELECT 1").ReadAll(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			if _, err := conn.Exec(t.Context(), "COMMIT").ReadAll(); err != nil {
				t.Error(err)
			}
		})
	}
}

// waitForWaiting waits until one client waits for a server connection, and
// fails the test after a minute.
func (p *poolStandIn) waitForWaiting(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if p.waiting.Load() == 1 {
			return
		}
	}
	t.Fatalf("%d clients wait for a server connection of the stand-in, want 1", p.waiting.Load())
}

func (p *poolStandIn) accept() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.keep(c)
		go p.serve(c)
	}
}

// errWaitLimit, errGone, and errStopped end the wait of a client for a
// server connection: the limit of the wait, the client, which went, and the
// end of the test.
var (
	errWaitLimit = errors.New("the wait for a server connection reached its limit")
	errGone      = errors.New("the client went")
	errStopped   = errors.New("the test ended")
)

// acquire takes a server connection of the pool for c, and waits for one
// while all are in use. Before the first message of c reaches it, the
// stand-in sets the application_name of c on it (handOver).
func (p *poolStandIn) acquire(c *poolClient) (*pgconn.HijackedConn, error) {
	if err := p.slot(c); err != nil {
		return nil, err
	}
	p.mu.Lock()
	var srv *pgconn.HijackedConn
	switch n := len(p.idle); {
	case n > 0 && p.inTurn:
		srv = p.idle[0]
		p.idle = p.idle[1:]
	case n > 0:
		srv = p.idle[n-1]
		p.idle = p.idle[:n-1]
	}
	p.mu.Unlock()
	if srv == nil {
		var err error
		if srv, err = serverConn(p.db, c.params); err != nil {
			p.slots <- struct{}{}
			return nil, err
		}
		p.keep(srv.Conn)
	}
	if err := handOver(srv, c.params["application_name"]); err != nil {
		p.discard(srv)
		return nil, err
	}
	return srv, nil
}

// handOver sends the server connection srv, idle outside a transaction, a
// statement of the stand-in's own before a client takes it (handOverQuery),
// and drops the answer.
func handOver(srv *pgconn.HijackedConn, application string) error {
	srv.Frontend.Send(handOverQuery(application))
	if err := srv.Frontend.Flush(); err != nil {
		return err
	}
	var failed error
	for {
		msg, err := srv.Frontend.Receive()
		if err != nil {
			return err
		}
		switch m := msg.(type) {
		case *pgproto3.ErrorResponse:
			failed = pgconn.ErrorResponseToPgError(m)
		case *pgproto3.ReadyForQuery:
			return failed
		}
	}
}

// handOverQuery is the statement that something between kortopi and the
// server sends on a server connection that is idle outside a transaction
// before it passes the next message of a client, as a pooler sets the
// application_name of its next client. A simple query drops the unnamed
// statement of the session, so a statement that kortopi sent in two round
// trips outside a transaction, which a pooler in transaction mode can hand
// over between them as it would hand the server connection to another
// client, finds no statement in its second round trip (ADR-0072).
func handOverQuery(application string) *pgproto3.Query {
	return &pgproto3.Query{String: "SET application_name = '" + strings.ReplaceAll(application, "'", "''") + "'"}
}

// slot takes the token of a server connection, as acquire says.
func (p *poolStandIn) slot(c *poolClient) error {
	select {
	case <-p.slots:
		return nil
	default:
	}
	p.waiting.Add(1)
	p.waited.Add(1)
	c.queued.Store(true)
	defer func() {
		c.queued.Store(false)
		p.waiting.Add(-1)
	}()
	var limit <-chan time.Time
	if p.waitLimit > 0 {
		timer := time.NewTimer(p.waitLimit)
		defer timer.Stop()
		limit = timer.C
	}
	select {
	case <-p.slots:
		return nil
	case <-limit:
		return errWaitLimit
	case <-c.gone:
		return errGone
	case <-p.stop:
		return errStopped
	}
}

// release gives the server connection srv back to the pool, and discard
// closes it, which ends its session on the server, and frees its place.
func (p *poolStandIn) release(srv *pgconn.HijackedConn) {
	p.mu.Lock()
	p.idle = append(p.idle, srv)
	p.mu.Unlock()
	p.slots <- struct{}{}
}

func (p *poolStandIn) discard(srv *pgconn.HijackedConn) {
	_ = srv.Conn.Close()
	p.slots <- struct{}{}
}

// cancel passes the cancel request m on to the server connection of its
// client, while the client has one.
func (p *poolStandIn) cancel(m *pgproto3.CancelRequest) {
	p.mu.Lock()
	c := p.clients[m.ProcessID]
	p.mu.Unlock()
	if c == nil || string(c.key) != string(m.SecretKey) {
		return
	}
	c.mu.Lock()
	srv := c.server
	c.mu.Unlock()
	if srv == nil {
		p.ignored.Add(1)
		return
	}
	p.passed.Add(1)
	sendCancel(p.db, &pgproto3.CancelRequest{ProcessID: srv.PID, SecretKey: srv.SecretKey})
}

// tripCheck follows the extended messages that a client sends from one Sync
// to the next, a round trip, and tells half of a statement in two round
// trips while the server is idle outside a transaction: a round trip that
// parses or describes a statement and runs none, or that runs a statement
// that an earlier round trip parsed. Something between kortopi and the
// server can hand the server connection over between the two, so kortopi
// sends each statement outside a transaction in one round trip (ADR-0072).
type tripCheck struct {
	open, idle, parsed, described, executed, bound bool
}

// see takes the kind of a message of the client, and whether the server was
// idle outside a transaction when it came, and returns what is wrong with
// the round trip that a Sync ends, or nothing.
func (c *tripCheck) see(kind byte, idle bool) string {
	switch kind {
	case 'P', 'B', 'D', 'E', 'C':
		if !c.open {
			*c = tripCheck{open: true, idle: idle}
		}
	}
	switch kind {
	case 'P':
		c.parsed = true
	case 'B':
		c.bound = c.bound || !c.parsed
	case 'D':
		c.described = true
	case 'E':
		c.executed = true
	case 'S':
		trip := *c
		*c = tripCheck{}
		switch {
		case !trip.open || !trip.idle:
		case (trip.parsed || trip.described) && !trip.executed:
			return "a round trip that describes a statement and runs none while no transaction is open, the first of two: kortopi sends each statement outside a transaction in one round trip (ADR-0072)"
		case trip.bound:
			return "a round trip that runs a statement that an earlier round trip parsed while no transaction is open, the second of two: kortopi sends each statement outside a transaction in one round trip (ADR-0072)"
		}
	}
	return ""
}

// clientMessage is a message of a client, as it came.
type clientMessage struct {
	buf []byte
}

func (m clientMessage) kind() byte {
	return m.buf[0]
}

// poolClient is a client of the stand-in.
type poolClient struct {
	p      *poolStandIn
	conn   net.Conn
	be     *pgproto3.Backend
	params map[string]string
	pid    uint32
	key    []byte
	// in gets each message of the client, and gone is closed once the
	// client has gone.
	in   chan clientMessage
	gone chan struct{}
	// queued is true while the client waits for a server connection.
	queued atomic.Bool
	// trips follows the round trips of the client.
	trips tripCheck

	sendMu sync.Mutex
	// mu guards server, the server connection of the client, or nil;
	// pending, the statements that it sent and that have no answer yet;
	// timer, the limit of the time of the statement; and limited, whether a
	// message of the client held limitFrom.
	mu      sync.Mutex
	server  *pgconn.HijackedConn
	pending int
	timer   *time.Timer
	limited bool
}

// serve serves one client: it takes the startup message, starts the session
// without a server connection, unless the start of a session waits for one,
// and passes the messages of the client to a server connection of the pool
// as transaction mode says.
func (p *poolStandIn) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	be := pgproto3.NewBackend(conn, conn)
	var params map[string]string
	for params == nil {
		msg, err := be.ReceiveStartupMessage()
		if err != nil {
			return
		}
		switch m := msg.(type) {
		case *pgproto3.SSLRequest, *pgproto3.GSSEncRequest:
			if _, err := conn.Write([]byte("N")); err != nil {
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
	c := &poolClient{p: p, conn: conn, be: be, params: params, in: make(chan clientMessage, 4096), gone: make(chan struct{})}
	p.mu.Lock()
	p.nextPID++
	c.pid = p.nextPID
	c.key = binary.BigEndian.AppendUint32(nil, c.pid*7919)
	p.clients[c.pid] = c
	p.mu.Unlock()
	if p.login {
		// The client sends nothing until its session starts: a read ends
		// only when it goes, or when the deadline stops the watch.
		watched := make(chan struct{})
		go c.watchGone(watched)
		err := p.slot(c)
		_ = conn.SetReadDeadline(time.Now())
		<-watched
		_ = conn.SetReadDeadline(time.Time{})
		if err != nil {
			if errors.Is(err, errWaitLimit) {
				c.send(poolWaitEnded)
			}
			return
		}
		p.slots <- struct{}{}
	}
	c.send(&pgproto3.AuthenticationOk{})
	for name, value := range p.statuses {
		c.send(&pgproto3.ParameterStatus{Name: name, Value: value})
	}
	c.send(&pgproto3.BackendKeyData{ProcessID: c.pid, SecretKey: c.key})
	c.send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	go c.read()
	c.dispatch()
}

// watchGone closes gone when the client closes its connection before its
// session has started, and then watched.
func (c *poolClient) watchGone(watched chan<- struct{}) {
	defer close(watched)
	var b [1]byte
	_, err := c.conn.Read(b[:])
	var ne net.Error
	if err != nil && (!errors.As(err, &ne) || !ne.Timeout()) {
		close(c.gone)
	}
}

// read passes each message of the client to dispatch, and closes gone when
// the client has gone.
func (c *poolClient) read() {
	defer close(c.in)
	defer close(c.gone)
	for {
		msg, err := c.be.Receive()
		if err != nil {
			return
		}
		buf, err := msg.Encode(nil)
		if err != nil {
			return
		}
		c.in <- clientMessage{buf: buf}
	}
}

// dispatch passes the messages of the client to its server connection, and
// takes one for the first message after the end of a transaction.
func (c *poolClient) dispatch() {
	defer c.close()
	for {
		var m clientMessage
		var ok bool
		select {
		case m, ok = <-c.in:
		case <-c.p.stop:
			return
		}
		if !ok || m.kind() == 'X' {
			return
		}
		c.mu.Lock()
		srv := c.server
		c.mu.Unlock()
		if why := c.trips.see(m.kind(), srv == nil); why != "" {
			c.p.t.Errorf("the stand-in for a pooler got %s", why)
		}
		if srv == nil {
			var err error
			if srv, err = c.p.acquire(c); err != nil {
				if errors.Is(err, errWaitLimit) {
					c.send(poolWaitEnded)
				}
				return
			}
			c.mu.Lock()
			c.server = srv
			c.mu.Unlock()
			go c.fromServer(srv)
		}
		if !c.hold(m) {
			return
		}
		c.mu.Lock()
		c.limited = c.limited || bytes.Contains(m.buf, c.p.limitFrom)
		if kind := m.kind(); kind == 'S' || kind == 'Q' {
			c.pending++
			if c.pending == 1 && c.p.queryLimit > 0 && c.limited {
				c.timer = time.AfterFunc(c.p.queryLimit, func() { c.timedOut(srv) })
			}
		}
		c.mu.Unlock()
		if _, err := srv.Conn.Write(m.buf); err != nil {
			return
		}
	}
}

// fromServer passes what the server connection srv sends to the client,
// until the client gives it back to the pool at the end of a transaction,
// or the connection ends.
func (c *poolClient) fromServer(srv *pgconn.HijackedConn) {
	for {
		msg, err := srv.Frontend.Receive()
		if err != nil {
			c.mu.Lock()
			current := c.server == srv
			c.mu.Unlock()
			if current {
				_ = c.conn.Close()
			}
			return
		}
		// The message is the driver's to reuse at the next Receive, which
		// another client may make once the connection is back in the pool.
		buf, err := msg.Encode(nil)
		if err != nil {
			c.p.t.Error(err)
			return
		}
		ready, isReady := msg.(*pgproto3.ReadyForQuery)
		back := false
		c.mu.Lock()
		if c.server != srv {
			c.mu.Unlock()
			return
		}
		if isReady {
			c.pending--
			if c.pending == 0 {
				if c.timer != nil {
					c.timer.Stop()
					c.timer = nil
				}
				if ready.TxStatus == 'I' {
					c.server, back = nil, true
				}
			}
		}
		c.mu.Unlock()
		if back {
			c.p.release(srv)
		}
		c.write(buf)
		if back {
			return
		}
	}
}

// timedOut ends the statement of the client on the server connection srv
// that ran longer than the limit, as a pooler did: it closes that
// connection, with no cancel request, answers with the error message of the
// limit, if it has one, and closes the connection of the client. The session
// on the server runs on with its statement until the statement ends, and
// notices the closed connection only then, unless client_connection_check_interval
// of the session makes it look sooner (ADR-0075). A cancel request of the
// client, which the driver sends as it drops a connection that closed
// without an error message, is not passed on: the client has no server
// connection any more.
func (c *poolClient) timedOut(srv *pgconn.HijackedConn) {
	c.mu.Lock()
	if c.server != srv || c.pending == 0 {
		c.mu.Unlock()
		return
	}
	c.server, c.timer = nil, nil
	c.mu.Unlock()
	c.p.discard(srv)
	if c.p.queryEnd != nil {
		c.send(c.p.queryEnd)
	}
	_ = c.conn.Close()
}

// close ends the client: a server connection that it still has is closed,
// as its transaction may be open.
func (c *poolClient) close() {
	c.mu.Lock()
	srv := c.server
	c.server = nil
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.mu.Unlock()
	if srv != nil {
		c.p.discard(srv)
	}
	c.p.mu.Lock()
	delete(c.p.clients, c.pid)
	c.p.mu.Unlock()
	_ = c.conn.Close()
}

// send sends msg to the client, and write the bytes of messages.
func (c *poolClient) send(msg pgproto3.BackendMessage) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	c.be.Send(msg)
	_ = c.be.Flush()
}

func (c *poolClient) write(buf []byte) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	_, _ = c.conn.Write(buf)
}
