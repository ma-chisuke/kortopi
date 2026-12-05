package postgres

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/ma-chisuke/kortopi/internal/dialect"
)

// This file holds the line that a session prints when the database has not
// answered the start of the session, or the start of a transaction, for a
// while: behind a connection pooler, such a step waits for a server
// connection of the pool, which kortopi cannot see (ADR-0070).

// answerWait is how long a step of a session waits for an answer of the
// database before the session says that it still waits. The server answers
// the start of a transaction within milliseconds, and the start of a session
// within the round trips of its authentication and of TLS, so a step that
// has had no answer for this long waits for something else.
const answerWait = 5 * time.Second

// What the line of a step that waits says of the wait, behind a connection
// pooler, which kortopi cannot see: a statement there waits for a server
// connection of the pool, and so can the start of a session, as at a pooler
// that needs one to check the password, or that gives each client a server
// connection of its own.
const (
	pooledWait      = "behind a connection pooler, this is the wait for a server connection of its pool"
	pooledLoginWait = "behind a connection pooler, this can be the wait for a server connection of its pool"
)

// waitLines is where the lines of the waits of a session go, and when.
type waitLines struct {
	// w gets the lines (Options.Wait). Without it, no line is written.
	w io.Writer
	// after is answerWait, or what a test sets instead.
	after time.Duration
	// database is the name of the database, as the settings give it.
	database string
	// crash is Options.Crash, which the timer of each line defers.
	crash dialect.Crash
}

// line returns the line of a step under ctx that waits for the database to
// do what, such as "answer the start of the transaction of the plan", and
// whose wait is wait behind a connection pooler. Its clock has not started.
func (ls waitLines) line(ctx context.Context, what, wait string) *waitLine {
	return &waitLine{
		ctx: ctx, w: ls.w, after: ls.after, crash: ls.crash,
		text: fmt.Sprintf("kortopi: still waiting for database %q to %s, after %s: %s\n", ls.database, what, ls.after, wait),
	}
}

// waitFor starts the clock of a statement under ctx that waits for the
// database to do what, and returns the function that stops it, which the
// step defers.
func (ls waitLines) waitFor(ctx context.Context, what string) func() {
	l := ls.line(ctx, what, pooledWait)
	l.start()
	return l.stop
}

// waitLine says once that a step of a session still waits for an answer of
// the database, when the step has had none for after since its clock
// started. It writes nothing once the step has stopped it, so its line never
// follows what the run prints after the step, and nothing after an
// interrupt, which ends ctx, as the run then stops. The line is one of
// kortopi, as the line of a wait for another apply is: it is no error, and
// the run goes on.
type waitLine struct {
	ctx   context.Context
	w     io.Writer
	after time.Duration
	text  string
	crash dialect.Crash

	mu      sync.Mutex
	timer   *time.Timer
	stopped bool
}

// start starts the clock of the step, unless it has started or stopped.
// The dialer of a session calls it for each connection that it makes, so the
// clock of the start of the session runs from the first one: a server that
// answers no connection at all is the connect timeout's (ADR-0056).
func (l *waitLine) start() {
	if l.w == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped || l.timer != nil {
		return
	}
	l.timer = time.AfterFunc(l.after, func() {
		defer dialect.Recover(l.crash)
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.stopped || l.ctx.Err() != nil {
			return
		}
		l.stopped = true
		_, _ = io.WriteString(l.w, l.text)
	})
}

// stop stops the clock of the step: the step has its answer, or has failed.
// A line that is being written has been written when stop returns, and none
// comes after it.
func (l *waitLine) stop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stopped = true
	if l.timer != nil {
		l.timer.Stop()
	}
}
