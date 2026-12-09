// Package dialect is the one place where a command of kortopi meets a
// database (ADR-0019, ADR-0036).
//
// A dialect is the package of one database, such as internal/postgres: it
// reads the SQL declarations in the grammar of its database, and opens the
// sessions that plan, apply, and export against it. This package defines
// what a command needs from a dialect, and a registry of the dialects that a
// build holds. It is the seam through which the commands use a dialect,
// and not a dialect itself: it knows no database, and imports no package of
// a dialect, which the linter enforces (.golangci.yml).
package dialect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"strings"
	"time"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/export"
	"github.com/ma-chisuke/kortopi/internal/script"
)

// Dialect is one database that kortopi supports.
type Dialect interface {
	// Name names the dialect in the registry, such as postgres.
	Name() string

	// Parser returns the reader of the SQL declarations, in the grammar of
	// the database.
	Parser() declaration.SQLParser

	// Open connects to the database that opts name, and starts the
	// transaction of a session for what opts say.
	Open(ctx context.Context, opts Options) (Session, error)
}

// Options name the database and say what a session is for.
//
// Host, Port, User, and Database are the flags of the connection, as the
// command collected them. An empty field leaves the setting to the dialect,
// which may read it from the environment. They are the flags of the first
// dialect, PostgreSQL; how they generalize is decided with a second dialect
// (ADR-0036).
type Options struct {
	Host     string
	Port     string
	User     string
	Database string
	// Dir is the data directory of the declaration, from which the session
	// reads the declared files.
	Dir string
	// Apply opens a session that can write, for an apply. Without Apply or
	// Export, the session is for a plan, and writes nothing.
	Apply bool
	// Export opens a session that only reads, for an export. Apply and Export
	// exclude each other.
	Export bool
	// Wait gets one line when an apply waits for another apply to finish,
	// and one for each step of the opening of the session that waits a while
	// for an answer of the database, as behind a connection pooler whose pool
	// has no free server connection. Each line starts with "kortopi:" and is
	// no error, and none comes after the session has opened or failed to. It
	// may be nil.
	Wait io.Writer
	// Notes gets a line, "note: ...", for the warnings that the server sends
	// during the run, such as the warning of a commit whose wait for a
	// synchronous standby ended early, after the commit: each text once, a
	// bounded number of different ones, and, at the end of the run, a line
	// that says how many more came. It may be nil.
	Notes io.Writer
	// LockTimeout is the longest time that a statement of the session waits
	// for a lock that another session holds, from --lock-timeout: the wait
	// for another apply, the reads, the writes, and the commit (ADR-0044).
	// Zero leaves the waits to the settings of the session.
	LockTimeout time.Duration
	// GiveUp is closed by a second interrupt. The first interrupt cancels
	// the context of Open: the session then asks the database to stop the
	// statement that runs, and waits a short time for it to confirm that the
	// work of the session ended. GiveUp ends that wait at once, and the wait
	// for the answer of a commit, which the first interrupt does not stop
	// (ADR-0043). It may be nil.
	GiveUp <-chan struct{}
	// Crash reports a panic of a goroutine that the session starts, and of
	// a function of the session that the driver runs (Recover), and ends the
	// process (ADR-0068). It may be nil: such a panic then ends the process
	// as the runtime ends it.
	Crash Crash
}

// Crash reports a panic of kortopi that a goroutine recovered, with the
// stack of that goroutine, and ends the process with the status of a failed
// run: it says what kortopi knows of the database at that moment, which only
// the command knows (ADR-0068). It does not return: from the start of the
// report, the run neither commits, nor moves a sequence, nor writes a line.
type Crash func(value any, stack []byte)

// Recover hands a panic of the goroutine that defers it to crash. Every
// goroutine that kortopi starts, with a go statement, with
// context.AfterFunc, or with Go of a group, defers it first, and so does
// every function of kortopi that a library runs in a goroutine of its own,
// such as a dialer of the driver, as
//
//	go func() {
//		defer dialect.Recover(crash)
//		...
//	}()
//
// Recover must be the deferred function itself, since only a deferred
// function that calls recover directly stops a panic. With crash nil, it
// leaves the panic alone.
func Recover(crash Crash) {
	if crash == nil {
		return
	}
	if v := recover(); v != nil {
		crash(v, debug.Stack())
	}
}

// Session is a session on the target database, for any command: each
// command uses the methods that it needs. Its transaction is rolled back
// when it closes, unless an apply committed it.
type Session interface {
	apply.Database
	script.Database
	export.Database

	// DatabaseName returns the name of the database of the session, and
	// nothing else of the connection, for the header of a plan as SQL.
	DatabaseName() string

	// Close rolls back the transaction of the session, unless it was
	// committed, and closes it. When the database did not confirm that the
	// work of the session ended, after an interrupt, or as the connection
	// closed with the transaction open, its error holds a *NotEndedError.
	Close(ctx context.Context) error
}

// NotEndedError is the error of a session whose work the database did not
// confirm the end of before its commit: an interrupt stopped the session, and
// the database did not confirm the end in time (ADR-0043), or the connection
// closed with the transaction open, before the database said that the
// session ended (ADR-0075). Its statement may still run, and hold its locks,
// although its transaction can no longer commit. Open and Close return it,
// also joined to the error that ended the session. The message says how to
// find the session in the database and how to end it.
type NotEndedError struct {
	Message string
}

func (e *NotEndedError) Error() string {
	return e.Message
}

// FailedBeforeInterruptError is the error of a step of a session that the
// database refused before an interrupt came, which the session then
// finished reporting, as a write of an apply whose error the session reads
// the cause of: the interrupt did not stop the step, so the run reports this
// error, and not the interrupt (ADR-0055).
type FailedBeforeInterruptError struct {
	Err error
}

func (e *FailedBeforeInterruptError) Error() string {
	return e.Err.Error()
}

// Unwrap returns the error of the step.
func (e *FailedBeforeInterruptError) Unwrap() error {
	return e.Err
}

// NotSentAfterInterruptError is the error of a step of a session that ended
// at a statement that the session did not send, because an interrupt had
// cancelled the context of the run before it. What was not sent is the
// statement that the error is of, or, for a query that the session prepares
// in a round trip of its own first, its execution: the preparation, which
// can take a lock on a table, may have run, and so may the statements of the
// step before it. The error says only that the run stopped there, which the
// line of the interrupt says. A statement that ran, and that the cancel of
// the interrupt ended, gives the error message of the database instead, or
// context.Canceled as it is when the database did not act on the cancel in
// time, and is not marked: its error says where the run stopped.
type NotSentAfterInterruptError struct {
	Err error
}

func (e *NotSentAfterInterruptError) Error() string {
	return e.Err.Error()
}

// Unwrap returns the error of the step.
func (e *NotSentAfterInterruptError) Unwrap() error {
	return e.Err
}

// commitAnsweredKey is the key of the function of WithCommitAnswered.
type commitAnsweredKey struct{}

// WithCommitAnswered returns ctx with answered, for the Commit of a session:
// the session calls it (CommitAnswered) once the outcome of the commit is
// known, whether the database committed or refused, before it reads
// anything after a refused commit, and when the commit failed before it was
// sent. A command learns so that an interrupt after that comes while no
// answer is outstanding (ADR-0043, ADR-0064).
func WithCommitAnswered(ctx context.Context, answered func()) context.Context {
	return context.WithValue(ctx, commitAnsweredKey{}, answered)
}

// CommitAnswered calls the function that WithCommitAnswered gave ctx, if
// any. A dialect calls it in the Commit of a session once the database has
// answered the commit.
func CommitAnswered(ctx context.Context) {
	if answered, ok := ctx.Value(commitAnsweredKey{}).(func()); ok {
		answered()
	}
}

// commitStartingKey is the key of the function of WithCommitStarting.
type commitStartingKey struct{}

// WithCommitStarting returns ctx with starting, for the Commit of a session:
// the session calls it (CommitStarting) right before it sends the commit,
// with the advice that its error gives when the outcome of the commit is not
// known, which names the session and the transaction of the commit
// (apply.UnknownOutcomeError). A command that reports a crash once the commit
// has started says the same (ADR-0068, ADR-0069).
func WithCommitStarting(ctx context.Context, starting func(advice string)) context.Context {
	return context.WithValue(ctx, commitStartingKey{}, starting)
}

// CommitStarting calls the function that WithCommitStarting gave ctx, if any,
// with advice. A dialect calls it in the Commit of a session right before it
// sends the commit.
func CommitStarting(ctx context.Context, advice string) {
	if starting, ok := ctx.Value(commitStartingKey{}).(func(string)); ok {
		starting(advice)
	}
}

// ErrNoDialect is the error of Choose when the build holds no dialect: its
// build tags left every database out (ADR-0036).
var ErrNoDialect = errors.New("this build of kortopi supports no database: " +
	"build kortopi again without the build tags that leave a database out, kortopi_no_<database>")

// Registry holds the dialects of a build. The command builds it once, when
// it starts, from the dialects that its build tags keep, and nothing changes
// it afterwards. The zero value is an empty registry.
type Registry struct {
	dialects []Dialect
}

// NewRegistry returns a registry that holds dialects, in their order. Two
// dialects of the same name are an error: a mistake of the build.
func NewRegistry(dialects ...Dialect) (*Registry, error) {
	r := &Registry{}
	for _, d := range dialects {
		for _, other := range r.dialects {
			if other.Name() == d.Name() {
				return nil, fmt.Errorf("this build of kortopi holds the database %s twice: build kortopi again with each database once", d.Name())
			}
		}
		r.dialects = append(r.dialects, d)
	}
	return r, nil
}

// Choose returns the dialect that a command works with. A build that holds
// one dialect uses it, with no flag and no setting.
//
// How a user chooses among several dialects of one build is not decided
// (ADR-0036): this is where that choice will be made. Until then, a build
// with several dialects is an error.
func (r *Registry) Choose() (Dialect, error) {
	switch len(r.dialects) {
	case 0:
		return nil, ErrNoDialect
	case 1:
		return r.dialects[0], nil
	}
	names := make([]string, len(r.dialects))
	for i, d := range r.dialects {
		names[i] = d.Name()
	}
	return nil, fmt.Errorf("this build of kortopi supports several databases, %s, and cannot choose among them yet: "+
		"build kortopi with one of them", strings.Join(names, ", "))
}
