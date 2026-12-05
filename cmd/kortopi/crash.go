package main

import (
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"slices"
	"sync"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// This file holds what kortopi does when a panic, a bug of kortopi, stops a
// run (ADR-0068).

var (
	// errPlanCrashed is the last line of a plan that a panic stopped: a plan
	// changes nothing.
	errPlanCrashed = errors.New("the plan was stopped, and the database is as it was")
	// errExportCrashed is the last line of an export that a panic stopped:
	// a panic leaves the temporary files that the export had not moved
	// (export.Run), and the export may go on moving files into place until
	// the process ends, without naming them.
	errExportCrashed = errors.New("the export was stopped: it may have written files of the tables, " +
		"and left temporary files, whose names start with a dot and end with .tmp, in the data directory: remove the temporary files, and export again")
	// errCrashedInCommit is the cause of the error of an apply that a panic
	// stopped once its commit had started (crash.commitCrashed).
	errCrashedInCommit = errors.New("kortopi stopped on an internal error after the commit had started")
	// errMovedCrashed is the last line of an apply that a panic stopped
	// before its commit, after it had moved sequences or started to, when
	// the line that names them could not be written (crash.leastOutcome).
	errMovedCrashed = fmt.Errorf("%w but the sequences that the apply had moved before its commit, which a rollback does not move back, so they only skip values",
		errNothingChanged)
)

// crash reports a panic of a run, and says what kortopi knows of the
// database at that moment: the line of the outcome of the command, as its
// last line (ADR-0068).
//
// run recovers a panic of its own goroutine, and returns the status of a
// failed run, which main then exits with (end). Every goroutine that kortopi
// starts, and every function of kortopi that a library runs in a goroutine
// of its own, recovers its panics with dialect.Recover, whose report ends
// the process, since nothing else can stop the goroutine of the run. Either
// way, the process ends: its connections close, and the server rolls back a
// transaction that had not committed, once it notices that the connection
// closed.
//
// The report is whole, and the line of its outcome is the last line of
// kortopi: mu orders the report with what the run does that the outcome
// speaks of (start, startMoves, endMoves, beforeCommit, startCommit,
// commitStarting), with
// every line of the run (writer), and with the exit of main (end).
type crash struct {
	stderr io.Writer
	// exit ends the process after the report of a panic of a goroutine
	// other than the one of the run, and in end: os.Exit, in main. Without
	// it, as in a test, the panic goes on after its report.
	exit func(code int)

	// mu stays locked from the start of the report of a goroutine other
	// than the one of the run until the process is gone (goroutine), and
	// from end on.
	mu sync.Mutex
	// command is the command of the run that says an outcome: plan, apply,
	// or export; or empty.
	command string
	// committing is true once an apply has called the commit of its
	// session: from then on, the commit may have gone to the database.
	// advice is what the session said, right before it sent the commit, of
	// how to learn its outcome, which names the session and the transaction
	// (dialect.CommitStarting); empty until then.
	committing bool
	advice     string
	// moved holds the sequences that an apply moved, or may have moved, as
	// its session said; moving holds those of the table whose moves run,
	// each of which may have moved forward.
	moved, moving []apply.SequenceMove
	// left holds, once an apply heads for its commit, the sequences that a
	// note names if the commit was made (apply.Options.Committing).
	left []apply.SequenceMove
	// reported is true once a panic was reported: a panic of another
	// goroutine after it ends the process without a report of its own.
	reported bool
}

// newCrash returns the reporter of the panics of a run, which writes to
// stderr, and ends the process with exit after a panic of a goroutine other
// than the one of the run.
func newCrash(stderr io.Writer, exit func(int)) *crash {
	return &crash{stderr: stderr, exit: exit}
}

// start records the command of the run, before it does anything.
func (c *crash) start(command string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.command = command
}

// startCommit records that an apply calls the commit of its session. Once a
// report of another goroutine has begun, it never returns, so that no commit
// leaves kortopi after a report that may say that nothing was changed.
func (c *crash) startCommit() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.committing = true
}

// commitStarting records the advice of the session of an apply, right
// before it sends the commit, on how to learn the outcome of the commit
// (dialect.WithCommitStarting). Once a report of another goroutine has
// begun, it never returns, so that no commit leaves kortopi after a report
// that names no session.
func (c *crash) commitStarting(advice string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.advice = advice
}

// commitCrashed returns the error of an apply that a panic stopped once its
// commit had started: the commit may have gone to the database, and the
// server then finishes it without kortopi. It gives the advice of the
// session, which names the session and the transaction, once the session has
// said it (commitStarting), as the error of a commit whose outcome is not
// known does (ADR-0069).
func (c *crash) commitCrashed() error {
	return &apply.UnknownOutcomeError{Advice: c.advice, Cause: errCrashedInCommit}
}

// beforeCommit records, last before an apply commits, the sequences that it
// moved, or may have moved, and those that a note names if the commit was
// made, as the error of a commit whose outcome is not known holds them
// (apply.Options.Committing).
func (c *crash) beforeCommit(moved, left []apply.SequenceMove) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.moved, c.moving, c.left = moved, nil, left
}

// startMoves records the sequences of table that an apply tries to move,
// before their moves: each may move forward. Once a report of another
// goroutine has begun, it never returns, so that no sequence moves after a
// report that does not name it.
func (c *crash) startMoves(table declaration.TableName, sequences []plan.Sequence) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.moving = nil
	for _, s := range sequences {
		if s.Tries() {
			s.Unknown = true
			c.moving = append(c.moving, apply.SequenceMove{Table: table, Sequence: s})
		}
	}
}

// endMoves records the sequences of table that the session moved, or may
// have moved, as it returned them, as moveSequences of apply.Run does.
func (c *crash) endMoves(table declaration.TableName, done []plan.Sequence) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.moving = nil
	for _, s := range done {
		if s.Moved() || s.Unknown {
			c.moved = append(c.moved, apply.SequenceMove{Table: table, Sequence: s})
		}
	}
}

// writer returns w for the lines of the run: a line waits while a report is
// written, and is dropped once a panic was reported, so that the line of the
// outcome of the report is the last line of kortopi.
func (c *crash) writer(w io.Writer) io.Writer {
	return &crashWriter{crash: c, w: w}
}

// crashWriter is a writer of crash.writer.
type crashWriter struct {
	crash *crash
	w     io.Writer
}

func (w *crashWriter) Write(p []byte) (int, error) {
	w.crash.mu.Lock()
	defer w.crash.mu.Unlock()
	if w.crash.reported {
		return len(p), nil
	}
	return w.w.Write(p)
}

// recoverRun, which start and run defer, reports a panic of the goroutine of
// the run, and sets the status of the run to that of a failed run. The
// functions that the run deferred, such as the close of its session, have
// run by then.
func (c *crash) recoverRun(code *int) {
	v := recover()
	if v == nil {
		return
	}
	*code = exitError
	stack := debug.Stack()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.report(v, stack)
}

// goroutine reports a panic that a goroutine other than the one of the run
// recovered (dialect.Recover), and ends the process with the status of a
// failed run. It is the dialect.Crash of the run.
//
// mu stays locked until the process is gone. The run goes on until the exit
// takes effect, and it can then neither commit nor move a sequence, nor
// write a line, and main cannot exit with the status of the run: each waits
// for mu. This cannot hold up the exit, since nothing that this goroutine
// does after the lock needs mu, and os.Exit runs no deferred function.
func (c *crash) goroutine(value any, stack []byte) {
	c.mu.Lock()
	c.report(value, stack)
	if c.exit == nil {
		panic(value)
	}
	c.exit(exitError)
}

// end ends the process with code, the status of the run, once the run has
// returned. It waits for a report that has begun, whose goroutine then ends
// the process, and keeps a later report from beginning, since mu stays
// locked.
func (c *crash) end(code int) {
	c.mu.Lock()
	c.exit(code)
}

// report writes the report of a panic, with mu locked: the error, with the
// value of the panic; the stack of the goroutine that panicked, as the
// runtime prints it; and the line of the outcome of the command. It reports
// one panic only.
func (c *crash) report(value any, stack []byte) {
	if c.reported {
		return
	}
	c.reported = true
	defer c.recoverReport()
	printError(c.stderr, fmt.Errorf("internal error: %v: kortopi stopped on a bug of its own: report it, with the stack that follows", value))
	writeStack(c.stderr, stack)
	switch c.command {
	case "plan":
		printError(c.stderr, errPlanCrashed)
	case "export":
		printError(c.stderr, errExportCrashed)
	case "apply":
		moved := slices.Concat(c.moved, c.moving)
		if c.committing {
			printUnknownOutcome(c.stderr, &apply.SequencesMovedError{Err: c.commitCrashed(), Moved: moved, Left: c.left})
			return
		}
		// The process ends without a commit, so the server rolls the
		// transaction back, but the sequences that moved stay moved.
		printError(c.stderr, nothingChanged(&apply.SequencesMovedError{Err: errNothingChanged, Moved: moved}))
	}
}

// recoverReport, which report defers, reports a panic of the report itself:
// the error and the stack of that panic, and then the line of the outcome
// that names nothing (leastOutcome), so that the last line still says what
// is true.
func (c *crash) recoverReport() {
	v := recover()
	if v == nil {
		return
	}
	printError(c.stderr, fmt.Errorf("internal error: %v: kortopi stopped on a second bug of its own as it wrote the outcome: report it, with the stack that follows", v))
	writeStack(c.stderr, debug.Stack())
	if err := c.leastOutcome(); err != nil {
		printError(c.stderr, err)
	}
}

// leastOutcome returns the line of the outcome that the state of the run
// makes true by itself, without the names of sequences, which the full line
// of the report could not give: nothing was changed only when the apply had
// neither started its commit nor moved a sequence.
func (c *crash) leastOutcome() error {
	switch c.command {
	case "plan":
		return errPlanCrashed
	case "export":
		return errExportCrashed
	case "apply":
		switch {
		case c.committing:
			return c.commitCrashed()
		case len(c.moved) > 0 || len(c.moving) > 0:
			return errMovedCrashed
		}
		return errNothingChanged
	}
	return nil
}

// writeStack writes a stack as the runtime prints it, with a line feed at
// its end.
func writeStack(w io.Writer, stack []byte) {
	if len(stack) > 0 && stack[len(stack)-1] != '\n' {
		stack = append(stack, '\n')
	}
	_, _ = w.Write(stack)
}
