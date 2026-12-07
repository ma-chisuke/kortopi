package postgres

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"

	"github.com/ma-chisuke/kortopi/internal/dialect"
)

// This file holds what a session does when its run is interrupted, and how
// its connection notices a server that no longer answers (ADR-0043).

// cancelWait is how long a session waits, after an interrupt, for the server
// to end the statement that runs and to roll the transaction back. The
// server ends a statement at its next check for an interrupt, which comes
// within milliseconds in a query, a sort, a wait for a lock, or pg_sleep, so
// a server that has not answered after this time is busy elsewhere or out of
// reach.
const cancelWait = 5 * time.Second

// cancelSendWait is how long a session that the second interrupt gave up
// waits, as it closes before the commit, for the driver to send the cancel
// request that it sends in the background as it gives the connection up:
// the process of kortopi may end right after, and the request with it. A
// server within reach takes it in milliseconds.
const cancelSendWait = time.Second

// closeTimeout bounds the rollback and the close of a session that Connect
// ends itself, after an error.
const closeTimeout = 10 * time.Second

// The keepalive of the connection: the operating system probes a connection
// that has been idle for keepAliveIdle, every keepAliveInterval, and drops it
// after keepAliveCount probes without an answer, so a server that no longer
// answers, as behind a cut network, is noticed after about 30 seconds of
// silence, instead of the 15 seconds and 9 probes of 15 seconds of the
// runtime, or the two hours of many systems. A server that is slow to answer
// still answers the probes, so a commit that waits for a standby waits as
// long as it takes.
const (
	keepAliveIdle     = 10 * time.Second
	keepAliveInterval = 5 * time.Second
	keepAliveCount    = 4
)

// errGaveUp is the cause of a commit whose answer kortopi stopped waiting
// for.
var errGaveUp = errors.New("a second interrupt gave up the wait for the answer")

// errNoCancel is the error of a cancel request during a commit, which
// kortopi does not send.
var errNoCancel = errors.New("kortopi sends no cancel request during a commit")

// guard is what the connection of a session, its dialer, and the watcher of
// its contexts share with the session.
type guard struct {
	// wait is how long a cancelled statement may take to end on the server.
	wait time.Duration
	// keepAlive is the keepalive of the connection.
	keepAlive net.KeepAliveConfig
	// noCancel is true while a done context must end a wait at once, with no
	// cancel request: while the session closes after an interrupt, and while
	// the commit runs.
	noCancel atomic.Bool
	// committing is true from the start of the commit: no cancel request
	// leaves kortopi then, so a commit that kortopi stops waiting for runs on
	// the server to its end.
	committing atomic.Bool
	// mu orders the deadlines that the watcher and giveUp set on the
	// connection, and gaveUp is true after giveUp, whose deadline stays. It
	// also guards messages, which watches the messages of the server on the
	// connection (frontend).
	mu       sync.Mutex
	gaveUp   bool
	messages *messageWatch
	// pinned, when it is not empty, is the address of TCP that every dial
	// of the connection reaches, whatever host it names: that of the
	// connection of the apply, for its second session (ADR-0048).
	pinned string
	// crash is Options.Crash. The driver runs the dialer and the watcher in
	// goroutines of its own, as for a cancel request, so each recovers its
	// panics with it (ADR-0068).
	crash dialect.Crash
	// dialed, when it is set, is called after each connection that the
	// dialer makes: it starts the clock of the line of a start of the
	// session that waits (waitLine).
	dialed func()
}

// giveUp ends every wait of the connection conn for the server, at once and
// for good: the second interrupt came.
func (g *guard) giveUp(conn net.Conn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.gaveUp = true
	// A deadline that has passed ends the read that waits for the server,
	// and every later one.
	_ = conn.SetDeadline(time.Now())
}

// handler returns the watcher of the contexts of conn, which pgx calls when
// the context of a statement is done (BuildContextWatcherHandler).
func (g *guard) handler(conn *pgconn.PgConn) ctxwatch.Handler {
	return &watcher{
		guard:    g,
		cancel:   &pgconn.CancelRequestContextWatcherHandler{Conn: conn, DeadlineDelay: g.wait},
		deadline: &pgconn.DeadlineContextWatcherHandler{Conn: conn.Conn()},
	}
}

// dial returns the dialer of the driver for a session: it dials as the
// default dialer of the driver does, with timeout, the connect_timeout of
// the settings, sets the keepalive of each TCP connection as keepAlive says,
// as far as the system lets it, and refuses the connection of a cancel
// request during the commit. The driver dials for the session and for each
// cancel request. With guard.pinned, every dial of TCP reaches that address.
//
// The dialer of Go would set its own keepalive, 15 seconds, 15 seconds, and
// 9 probes, on each socket before kortopi sets its own, and a value that
// kortopi leaves, as a 0 of the settings of libpq does, would then be the
// one of Go, not the one of the system: so its own keepalive is off.
func (g *guard) dial(timeout time.Duration) pgconn.DialFunc {
	d := &net.Dialer{Timeout: timeout, KeepAlive: -1}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		defer dialect.Recover(g.crash)
		if g.committing.Load() {
			return nil, errNoCancel
		}
		if g.pinned != "" && strings.HasPrefix(network, "tcp") {
			addr = g.pinned
		}
		conn, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, deadlineError(ctx, err)
		}
		if tcp, ok := conn.(*net.TCPConn); ok {
			tuneKeepAlive(tcp, g.keepAlive)
		}
		if g.dialed != nil {
			g.dialed()
		}
		return conn, nil
	}
}

// deadlineError returns the error of a dial that failed with err: the error
// of the deadline of ctx, when that has passed, and err otherwise. The
// deadline of the context of an attempt is its connect timeout. The poller
// of Go can end the dial at that deadline before the timer of the context
// fires, with an "i/o timeout" that is not the error of the context, and the
// driver would then give it alone, as for a timeout of the system
// (connectTimedOut).
func deadlineError(ctx context.Context, err error) error {
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return err
}

// tuneKeepAlive sets the keepalive of conn to ka, as far as the system lets
// it, and keeps the connection whatever it refuses, as the dialer of Go does.
// A system can refuse one value, as Windows before 10 version 1709 refuses
// the count of probes, and Linux and macOS an idle time of millions of
// seconds: kortopi then sets what it can, and at least turns the keepalive
// on or off.
func tuneKeepAlive(conn *net.TCPConn, ka net.KeepAliveConfig) {
	if conn.SetKeepAliveConfig(ka) == nil {
		return
	}
	withoutCount := ka
	withoutCount.Count = -1
	if conn.SetKeepAliveConfig(withoutCount) == nil {
		return
	}
	_ = conn.SetKeepAlive(ka.Enable)
}

// watcher ends the wait of a statement whose context is done. Unless the
// guard says otherwise, it asks the server to cancel the statement, with the
// cancel request of the protocol, and waits up to guard.wait for the answer,
// so that the server ends the statement and its locks (ADR-0043). The
// default of the driver only stops reading, and the server goes on.
type watcher struct {
	guard    *guard
	cancel   *pgconn.CancelRequestContextWatcherHandler
	deadline *pgconn.DeadlineContextWatcherHandler
	// active is the handler that HandleCancel chose. The context watcher of
	// the driver calls HandleUnwatchAfterCancel only after HandleCancel has
	// returned.
	active ctxwatch.Handler
}

// HandleCancel ends the wait of a statement whose context is done: with a
// cancel request and a deadline guard.wait away, or, when the guard says so,
// with a deadline that has passed, as it does when the bound of the opening
// of the second session of an apply ended the wait for the start of its
// transaction, which has no work to cancel (errOpeningBound). The driver
// calls it in a goroutine of context.AfterFunc.
func (w *watcher) HandleCancel(ctx context.Context) {
	defer dialect.Recover(w.guard.crash)
	w.guard.mu.Lock()
	defer w.guard.mu.Unlock()
	w.active = w.choose(ctx)
	w.active.HandleCancel(ctx)
}

// choose returns the handler that ends the wait of a statement whose context
// ctx is done, as HandleCancel says. The guard is locked.
func (w *watcher) choose(ctx context.Context) ctxwatch.Handler {
	if w.guard.gaveUp || w.guard.noCancel.Load() || errors.Is(context.Cause(ctx), errOpeningBound) {
		return w.deadline
	}
	return w.cancel
}

// HandleUnwatchAfterCancel clears the deadline of HandleCancel once the
// statement has returned, but the deadline of the second interrupt. The
// driver calls it in the goroutine of the statement.
func (w *watcher) HandleUnwatchAfterCancel() {
	defer dialect.Recover(w.guard.crash)
	// This clears the deadline, and may wait for the cancel request to go
	// out, so the guard is not locked meanwhile.
	w.active.HandleUnwatchAfterCancel()
	w.guard.mu.Lock()
	defer w.guard.mu.Unlock()
	if w.guard.gaveUp {
		_ = w.deadline.Conn.SetDeadline(time.Now())
	}
}

// keepAliveConfig returns the keepalive of a connection whose parameters are
// params, and removes from params the settings of libpq for it: keepalives,
// keepalives_idle, keepalives_interval, and keepalives_count. libpq takes
// them from a connection string or a service file, and so does the driver,
// which does not know them and would pass them to the server as settings of
// the session, which it refuses. kortopi applies them itself, as libpq
// does: keepalives turns the keepalive off when it is 0, and on otherwise,
// and for the others 0 keeps the value of the system, and so does a negative
// value, which libpq takes for 0. A value that is not a whole number is an
// error, as in libpq.
func keepAliveConfig(params map[string]string) (net.KeepAliveConfig, error) {
	ka := net.KeepAliveConfig{Enable: true, Idle: keepAliveIdle, Interval: keepAliveInterval, Count: keepAliveCount}
	// A negative field leaves the option of the socket as it is, which is
	// the value of the system, since kortopi dials with the keepalive of Go
	// off (guard.dial).
	seconds := func(n int) time.Duration {
		if n <= 0 {
			return -1
		}
		return time.Duration(n) * time.Second
	}
	for _, p := range [...]struct {
		name string
		set  func(n int)
	}{
		{"keepalives", func(n int) { ka.Enable = n != 0 }},
		{"keepalives_idle", func(n int) { ka.Idle = seconds(n) }},
		{"keepalives_interval", func(n int) { ka.Interval = seconds(n) }},
		{"keepalives_count", func(n int) {
			ka.Count = n
			if n <= 0 {
				ka.Count = -1
			}
		}},
	} {
		v, ok := params[p.name]
		if !ok {
			continue
		}
		delete(params, p.name)
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return net.KeepAliveConfig{}, fmt.Errorf("read the connection settings: %s is not a whole number: "+
				"correct %s in the service that PGSERVICE names", p.name, p.name)
		}
		p.set(n)
	}
	return ka, nil
}

// interruption is what a session knows of the interrupt of its run, which
// cancels the context of Connect.
type interruption struct {
	mu sync.Mutex
	// endBy is when the session stops waiting for the server, after the
	// interrupt: zero until it comes.
	endBy time.Time
	// gaveUp is true after the second interrupt.
	gaveUp bool
	// closed is closed once the session has closed.
	closed chan struct{}
}

// watchInterrupt makes the session notice the interrupt of its run, which
// cancels run, and the second interrupt, which closes giveUp. The session
// keeps the time by which it stops waiting for the server, and the second
// interrupt ends every read and write of the connection at once.
func (s *Session) watchInterrupt(run context.Context, giveUp <-chan struct{}) {
	s.run = run
	s.interrupt.closed = make(chan struct{})
	s.stopWatch = context.AfterFunc(run, func() {
		defer dialect.Recover(s.crash)
		s.interrupt.mu.Lock()
		s.interrupt.endBy = time.Now().Add(s.guard.wait)
		s.interrupt.mu.Unlock()
		if giveUp == nil {
			return
		}
		select {
		case <-giveUp:
		case <-s.interrupt.closed:
			return
		}
		s.interrupt.mu.Lock()
		s.interrupt.gaveUp = true
		s.interrupt.mu.Unlock()
		s.guard.giveUp(s.conn.PgConn().Conn())
	})
}

// interrupted reports whether an interrupt stopped the run of the session,
// and if so, by when the session stops waiting for the server.
func (s *Session) interrupted() (bool, time.Time) {
	if s.run == nil || s.run.Err() == nil {
		return false, time.Time{}
	}
	s.interrupt.mu.Lock()
	defer s.interrupt.mu.Unlock()
	if s.interrupt.endBy.IsZero() {
		// The interrupt came, and the function that keeps its time has not
		// run yet.
		return true, time.Now().Add(s.guard.wait)
	}
	return true, s.interrupt.endBy
}

// gaveUp reports whether the second interrupt came.
func (s *Session) gaveUp() bool {
	s.interrupt.mu.Lock()
	defer s.interrupt.mu.Unlock()
	return s.interrupt.gaveUp
}

// notEnded returns the error of a session that an interrupt stopped, when
// the server did not confirm that its work ended: within guard.wait, or
// before the second interrupt. It names the session as pg_stat_activity
// shows it, by its application_name and, when kortopi read it in the
// transaction, its process ID, and the start of the transaction, xact_start.
//
// With the process ID, the error gives a statement that checks the session
// and ends it at once: it signals the process only while pg_stat_activity
// shows the start of the transaction of the session as its xact_start.
// After the transaction, the process ID can name another session, or, behind
// a connection pooler in transaction mode, the same server connection in a
// transaction of another client, which begins later, so its xact_start is
// another. A statement that returns no row ended nothing, and the pages say
// what no row can mean: the session has ended or serves another
// transaction, the role that asks cannot see xact_start, or the session does
// not report its activity (ADR-0071).
//
// Without the process ID, the session may never have reached the server, as
// when it waits in a connection pooler for a server connection of the pool,
// and a session of the server with the same application_name may be of
// another run, as of the same command in another job. While such a run is in
// progress, nothing in pg_stat_activity tells its session from this one: its
// state, its query, and when it began can all be those of this one. The
// error says to end a session found by the name only when no other run with
// the name is in progress, and names none to end (ADR-0070). A session idle
// in transaction (aborted) that shows no xact_start, after an error or a
// cancel outside a savepoint, holds no lock, as the experiments of ADR-0071
// found, and the error says so. A session whose transaction began, as the
// last answer of the server said, reached the server, also without the
// process ID: began says so, and the error then does not say that it may
// never have (ADR-0075).
func (s *Session) notEnded(began bool) error {
	still := "its statement may still run on the server and hold its locks until the server notices that kortopi has gone, " +
		"although its transaction can no longer commit"
	if s.newest {
		// The second session of an apply only reads the catalogs, in a
		// transaction of its own.
		still = "its query may still run on the server, and hold or wait for a lock on a system catalog, until the server notices that kortopi has gone"
	}
	why := fmt.Sprintf("the server did not confirm within %s that %s ended", s.guard.wait, s.sessionName())
	if s.gaveUp() {
		why = fmt.Sprintf("a second interrupt gave up the wait for the server to end %s", s.sessionName())
	}
	return s.endSession(why, still, began, false)
}

// goneOn returns the error of a session whose connection closed, with no
// interrupt, while its transaction was open, before PostgreSQL said that the
// session ended: something between kortopi and the server, as a connection
// pooler at its limit on the time of a query, may have closed the server
// connection without a cancel request, and the statement then runs on, with
// its locks, until it ends and the server finds the connection closed; a
// network that was cut leaves the server to notice later still. It names the
// session as notEnded does, with the process ID and the start of its
// transaction when kortopi read them. The transaction has begun on the
// server, as its answer said, so the session reached the server. The client
// of the session has gone, so the error ends it with pg_terminate_backend
// alone (endSession, ADR-0075). What the session may still do differs for
// the second session of an apply, which only reads the catalogs, and for the
// transaction that waits for another apply, whose commit got no answer after
// it took the lock of kortopi (waitEnding).
func (s *Session) goneOn() error {
	still := "its statement may still run on the server, and hold its locks, until it ends and the server notices that the connection has closed, " +
		"although its transaction can no longer commit"
	switch {
	case s.newest:
		still = "its query may still run on the server, and hold or wait for a lock on a system catalog, " +
			"until it ends and the server notices that the connection has closed"
	case s.waitEnding:
		// The transaction that waits for another apply holds the lock of
		// kortopi from the moment that pg_advisory_xact_lock returns until
		// its commit, which got no answer: it holds nothing of the
		// declaration, and its commit may have run.
		still = "the commit of its transaction that waited for another apply, which had taken the lock of kortopi, got no answer: " +
			"the session may still hold that lock on the server until the server notices that the connection has closed, " +
			"and if the commit ran, the session holds nothing, and the statement returns no row"
	}
	return s.endSession(fmt.Sprintf("the connection closed before PostgreSQL said that %s ended", s.sessionName()), still, true, true)
}

// sessionName names the session in the error of a session whose end the
// server did not confirm.
func (s *Session) sessionName() string {
	if s.newest {
		return "the read-only session of the check after the deletions"
	}
	return "the session of the " + s.work()
}

// endSession returns the error of a session whose end the server did not
// confirm, which says why, what the session may still do, still, and how to
// find and end it, as notEnded says. began is true when the transaction of
// the session has begun on the server: the session did reach it then.
//
// gone is true when the connection of the session has closed, before
// PostgreSQL said that the session ended (goneOn): the client of the session
// has gone, so pg_cancel_backend has nothing gentler to offer than
// pg_terminate_backend. It ends the statement alone, and to a session that
// is idle in its transaction, as one whose server connection something
// between keeps open, it does nothing, and still returns true. The error
// then ends the session with pg_terminate_backend alone (ADR-0075). The line
// of an interrupt, which also comes only once the connection has closed,
// keeps the order that ADR-0043 and ADR-0071 decided, pg_cancel_backend
// first: ADR-0075 does not reopen it.
func (s *Session) endSession(why, still string, began, gone bool) error {
	if s.pid == 0 {
		where := fmt.Sprintf("kortopi does not know the process ID of the session, and %s may never have reached the server, "+
			"as when it waits in a connection pooler for a server connection: if it did, %s", s.of(), still)
		if began {
			where = "kortopi does not know the process ID of the session: " + still
		}
		end := "with pg_cancel_backend(pid), or with pg_terminate_backend(pid) if it does not end"
		if gone {
			end = "with pg_terminate_backend(pid)"
		}
		return &dialect.NotEndedError{Message: fmt.Sprintf("%s: %s: "+
			"a session in pg_stat_activity where application_name is %q may also be of another run: "+
			"end one only when no other run with that application_name is in progress, and its state is active, idle in transaction, or idle in transaction (aborted), "+
			"%s: one idle in transaction (aborted) that shows no xact_start holds no lock, "+
			"and while another run with that application_name is in progress, pg_stat_activity cannot tell the session of that run from the one of %s",
			why, where, s.application, end, s.of())}
	}
	end := fmt.Sprintf("SELECT pg_cancel_backend(pid) FROM pg_stat_activity WHERE pid = %d AND xact_start = '%s', "+
		"or, if it does not end, with the same statement with pg_terminate_backend in place of pg_cancel_backend", s.pid, serverTime(s.xactStart))
	if gone {
		end = fmt.Sprintf("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid = %d AND xact_start = '%s'", s.pid, serverTime(s.xactStart))
	}
	return &dialect.NotEndedError{Message: fmt.Sprintf("%s: %s: find the session in pg_stat_activity, where application_name is %q and pid is %d, "+
		"and end it with %s: "+
		"the condition on xact_start, when the transaction of the session began, keeps the statement from ending a later transaction of the process, "+
		"and a statement that returns no row ended nothing",
		why, still, s.application, s.pid, end)}
}

// serverTime returns t as PostgreSQL prints a timestamp with time zone in
// the ISO style, in UTC, to the microsecond, such as 2026-12-05
// 23:05:10.604455+00. With its offset, a condition on xact_start reads it as
// the same time whatever the time zone and the date style of the session
// that reads pg_stat_activity, as the experiments of ADR-0071 found.
func serverTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.999999") + "+00"
}

// joinNotEnded returns the error of the close of the session of an apply,
// own, with what the close of its second session, check, says when the
// server did not confirm the end of that session: the session of the apply,
// which holds the locks and the written rows, comes first, and the second
// session in a line of its own. The other errors of the close of the second
// session change nothing: it only read the catalogs.
func joinNotEnded(own, check error) error {
	var ownNotEnded, checkNotEnded *dialect.NotEndedError
	if !errors.As(check, &checkNotEnded) {
		return own
	}
	if errors.As(own, &ownNotEnded) {
		return &dialect.NotEndedError{Message: ownNotEnded.Message + "\n" + checkNotEnded.Message}
	}
	return errors.Join(own, checkNotEnded)
}

// withoutNotEnded returns err, which ConnectConfig returned, without the
// *dialect.NotEndedError that it joins to the error of the begin.
func withoutNotEnded(err error) error {
	join, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return err
	}
	var rest []error
	for _, e := range join.Unwrap() {
		if !errors.As(e, new(*dialect.NotEndedError)) {
			rest = append(rest, e)
		}
	}
	if len(rest) == 1 {
		return rest[0]
	}
	return errors.Join(rest...)
}
