package postgres

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// lines is a writer that the timer of a line and the test share.
type lines struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// A step that has had no answer for the time of the line gets one line,
// once, which says what it waits for and what the wait is behind a
// connection pooler; a step that has its answer before gets none, and so
// does a step that stopped, whose line can then never come after what the
// run prints next.
func TestWaitLine(t *testing.T) {
	t.Parallel()

	const after = 20 * time.Millisecond
	var w lines
	ls := waitLines{w: &w, after: after, database: "app"}
	want := `kortopi: still waiting for database "app" to answer the start of the transaction of the plan, after 20ms: ` +
		"behind a connection pooler, this is the wait for a server connection of its pool\n"

	stop := ls.waitFor(t.Context(), "answer the start of the transaction of the plan")
	time.Sleep(5 * after)
	stop()
	time.Sleep(2 * after)
	if w.String() != want {
		t.Errorf("a step that waited:\n%q\nwant\n%q", w.String(), want)
	}

	// A step that has its answer in time.
	var quick lines
	ls.w = &quick
	ls.waitFor(t.Context(), "answer the start of the transaction of the plan")()
	time.Sleep(3 * after)
	if quick.String() != "" {
		t.Errorf("a step answered in time wrote %q", quick.String())
	}

	// The clock of the start of a session runs from the first connection
	// that the dialer makes: before it, and after the step, it writes
	// nothing.
	var login lines
	ls.w = &login
	l := ls.line(t.Context(), "answer the start of the session of the apply", pooledLoginWait)
	time.Sleep(3 * after)
	if login.String() != "" {
		t.Errorf("a line before its clock started wrote %q", login.String())
	}
	l.start()
	l.start()
	time.Sleep(5 * after)
	l.stop()
	l.start()
	time.Sleep(3 * after)
	if want := `kortopi: still waiting for database "app" to answer the start of the session of the apply, after 20ms: ` +
		"behind a connection pooler, this can be the wait for a server connection of its pool\n"; login.String() != want {
		t.Errorf("the start of a session that waited:\n%q\nwant\n%q", login.String(), want)
	}

	// After an interrupt, the run stops, and the line would say what is no
	// longer true.
	var interrupted lines
	ls.w = &interrupted
	done, cancel := context.WithCancel(t.Context())
	stop = ls.waitFor(done, "answer the start of the transaction of the plan")
	cancel()
	time.Sleep(5 * after)
	stop()
	if interrupted.String() != "" {
		t.Errorf("a step after an interrupt wrote %q", interrupted.String())
	}

	// Without a writer, nothing is written, and stop still works.
	ls.w = nil
	ls.waitFor(t.Context(), "answer the start of the transaction of the plan")()
}

// The timer of a line recovers a panic of its own with the crash of the run,
// as every goroutine of kortopi does (ADR-0068).
func TestWaitLineRecovers(t *testing.T) {
	t.Parallel()

	crashed := make(chan any, 1)
	l := waitLines{w: panicWriter{}, after: time.Millisecond, crash: func(v any, _ []byte) { crashed <- v }}.line(t.Context(), "answer", pooledWait)
	l.start()
	select {
	case v := <-crashed:
		if v != "a writer that panics" {
			t.Errorf("crash got %v", v)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the panic of the timer of a line did not reach the crash of the run")
	}
	l.stop()
}

type panicWriter struct{}

func (panicWriter) Write([]byte) (int, error) { panic("a writer that panics") }

// The first transaction of the second session of an apply starts within
// what the connection left of the bound of its opening: when that has
// passed, the start fails with the bound, and sends nothing. The bound holds
// for the first start alone (ADR-0070).
func TestOpeningBound(t *testing.T) {
	t.Parallel()

	s := &Session{newest: true, openBy: time.Now().Add(-time.Millisecond), opening: 10 * time.Second}
	_, err := s.beginWaiting(t.Context(), "the transaction of the check after the deletions", "BEGIN", false)
	var opening *openingError
	if !errors.As(err, &opening) || opening.bound != 10*time.Second || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("beginWaiting after the bound = %v, want the error of the bound of 10s", err)
	}
	if opening != nil && !opening.unsent {
		t.Error("a start after the bound counts as sent, want it unsent: the connection used the whole bound")
	}
	if !s.openBy.IsZero() {
		t.Errorf("after the first start, the bound is still %v", s.openBy)
	}

	// An interrupt is no end of the bound.
	done, cancel := context.WithCancel(t.Context())
	cancel()
	s = &Session{newest: true, openBy: time.Now().Add(time.Hour), opening: 10 * time.Second}
	if _, err := s.beginWaiting(done, "the transaction of the check after the deletions", "BEGIN", false); !errors.Is(err, context.Canceled) || errors.As(err, &opening) {
		t.Errorf("beginWaiting after an interrupt = %v, want the error of the interrupt alone", err)
	}
}

// The end of the bound of the opening ends the wait of the connection at
// once, with its deadline, and not with a cancel request, which a connection
// pooler would not pass on for a client that waits for a server connection;
// an interrupt still sends one, also when it comes before the end of the
// bound (ADR-0043, ADR-0070).
func TestOpeningBoundEndsTheWaitAtOnce(t *testing.T) {
	t.Parallel()

	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	newWatcher := func() *watcher {
		return &watcher{guard: &guard{wait: time.Hour}, cancel: &pgconn.CancelRequestContextWatcherHandler{}, deadline: &pgconn.DeadlineContextWatcherHandler{Conn: client}}
	}

	bounded, cancel := context.WithDeadlineCause(t.Context(), time.Now(), errOpeningBound)
	defer cancel()
	<-bounded.Done()
	w := newWatcher()
	w.HandleCancel(bounded)
	if w.active != w.deadline {
		t.Fatalf("the end of the bound chose %T, want the deadline of the connection", w.active)
	}
	if _, err := client.Read(make([]byte, 1)); !isTimeout(err) {
		t.Errorf("a read after the end of the bound = %v, want the timeout of the deadline", err)
	}
	w.HandleUnwatchAfterCancel()

	interrupted, stop := context.WithCancel(t.Context())
	stop()
	boundAfter, cancelAfter := context.WithDeadlineCause(interrupted, time.Now(), errOpeningBound)
	defer cancelAfter()
	for _, ctx := range []context.Context{interrupted, boundAfter} {
		if w := newWatcher(); w.choose(ctx) != w.cancel {
			t.Errorf("an interrupt (cause %v) would end the wait without a cancel request", context.Cause(ctx))
		}
	}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
