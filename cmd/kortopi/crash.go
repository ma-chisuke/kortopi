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
	// it prints a line for each file once the file is in place, and a panic
	// leaves the temporary files that it had not moved (export.Run).
	errExportCrashed = errors.New("the export was stopped: it may have written files of the tables, which standard output names once they are in place, " +
		"and left temporary files, whose names start with a dot and end with .tmp, in the data directory: remove the temporary files, and export again")
	// errCommitCrashed is the error of an apply that a panic stopped once
	// its commit had started: the commit may have gone to the database, and
	// the server then finishes it without kortopi.
	errCommitCrashed = fmt.Errorf("commit the apply: %w (cause: kortopi stopped on an internal error after the commit had started)", apply.ErrUnknownOutcome)
)

// crash reports a panic of a run, and says what kortopi knows of the
// database at that moment: the line of the outcome of the command, as its
// last line (ADR-0068).
//
// run recovers a panic of its own goroutine, and returns the status of a
// failed run. Every goroutine that kortopi starts recovers its panics with
// dialect.Recover, whose report ends the process, since nothing else can
// stop the goroutine of the run. Either way, the process ends: its
// connections close, and the server rolls back a transaction that had not
// committed, once it notices that the connection closed.
type crash struct {
	stderr io.Writer
	// exit ends the process after the report of a panic of a goroutine
	// other than the one of the run: os.Exit, in main. Without it, as in a
	// test, the panic goes on after its report.
	exit func(code int)

	mu sync.Mutex
	// command is the command of the run that says an outcome: plan, apply,
	// or export; or empty.
	command string
	// committing is true once an apply has called the commit of its
	// session: from then on, the commit may have gone to the database.
	committing bool
	// moved holds the sequences that an apply moved, or may have moved, as
	// its session said; moving holds those of the table whose moves run,
	// each of which may have moved forward.
	moved, moving []apply.SequenceMove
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

// startCommit records that an apply calls the commit of its session.
func (c *crash) startCommit() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.committing = true
}

// startMoves records the sequences of table that an apply tries to move,
// before their moves: each may move forward.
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

// recoverRun, which start and run defer, reports a panic of the goroutine of
// the run, and sets the status of the run to that of a failed run.
func (c *crash) recoverRun(code *int) {
	if v := recover(); v != nil {
		c.report(v, debug.Stack())
		*code = exitError
	}
}

// goroutine reports a panic that a goroutine other than the one of the run
// recovered (dialect.Recover), and ends the process with the status of a
// failed run. It is the dialect.Crash of the run.
func (c *crash) goroutine(value any, stack []byte) {
	c.report(value, stack)
	if c.exit == nil {
		panic(value)
	}
	c.exit(exitError)
}

// report writes the report of a panic: the error, with the value of the
// panic; the stack of the goroutine that panicked, as the runtime prints it;
// and the line of the outcome of the command. It reports one panic only.
func (c *crash) report(value any, stack []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reported {
		return
	}
	c.reported = true
	printError(c.stderr, fmt.Errorf("internal error: %v: kortopi stopped on a bug of its own: report it, with the stack that follows", value))
	if len(stack) > 0 && stack[len(stack)-1] != '\n' {
		stack = append(stack, '\n')
	}
	_, _ = c.stderr.Write(stack)
	switch c.command {
	case "plan":
		printError(c.stderr, errPlanCrashed)
	case "export":
		printError(c.stderr, errExportCrashed)
	case "apply":
		moved := slices.Concat(c.moved, c.moving)
		if c.committing {
			printUnknownOutcome(c.stderr, &apply.SequencesMovedError{Err: errCommitCrashed, Moved: moved})
			return
		}
		// The process ends without a commit, so the server rolls the
		// transaction back, but the sequences that moved stay moved.
		printError(c.stderr, nothingChanged(&apply.SequencesMovedError{Err: errNothingChanged, Moved: moved}))
	}
}
