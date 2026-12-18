package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/dialect"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// applyOnlyFlags is the help of the flags that only apply has (ADR-0018).
var applyOnlyFlags = "  --allow-delete    delete the rows that the declaration lacks, in tables\n" +
	"                    of mode sync\n" +
	"  --max-delete <n>  change nothing when the deletions would delete or\n" +
	"                    change more than n rows: with --allow-delete, the rows\n" +
	"                    to delete, with the rows that foreign keys delete or\n" +
	"                    change with them, at every depth; in every apply, the\n" +
	"                    deletions beyond the plan that the database counts in\n" +
	"                    the tables of allow_unplanned_changes (default: " + strconv.Itoa(apply.DefaultMaxDelete) + ")\n"

// applyFlags lists the flags of apply, for its help.
var applyFlags = sourceFlags("apply") + applyOnlyFlags + lockTimeoutFlag + connectionFlags

// applyUsage is the short help of apply, which follows an error in its
// flags.
var applyUsage = "usage: kortopi apply [flags]\n" +
	"\n" +
	"flags:\n" +
	applyFlags

// applyHelp is the help of apply.
var applyHelp = "usage: kortopi apply [flags]\n" +
	"\n" +
	"Change the rows of the database to match the declaration: insert, update,\n" +
	"and delete the rows that a plan shows, in one transaction. The plan is\n" +
	"printed before the first change, and what was written after the commit.\n" +
	"When any check or statement fails, nothing is changed. Rows are deleted\n" +
	"only in tables of mode sync, and only with --allow-delete. Last before the\n" +
	"commit, the sequence of a column that the apply writes values into moves\n" +
	"beyond them; a commit that fails then leaves it moved.\n" +
	"\n" +
	"flags:\n" +
	applyFlags +
	"\n" +
	connectionHelp +
	"\n" +
	"exit status:\n" +
	"  0   the apply committed its changes, or there was nothing to change\n" +
	"  1   the apply failed: nothing was changed, unless the error says that\n" +
	"      the outcome of the commit is not known\n"

// applyOptions are the flags of apply.
type applyOptions struct {
	common
	allowDelete bool
	maxDelete   int
	// maxDeleteSet is true when the user gave --max-delete.
	maxDeleteSet bool
}

var (
	// errApplyInterrupted replaces the error of an apply that an interrupt
	// stopped.
	errApplyInterrupted = errors.New("interrupted: the apply was stopped")
	// errNothingChanged is the last line of a failed apply.
	errNothingChanged = errors.New("nothing was changed")
	// errCommitStarted is the line of an interrupt that comes after the
	// commit has started, which it does not stop (ADR-0043).
	errCommitStarted = errors.New("the commit has started, so the interrupt does not stop it: " +
		"waiting for the answer of the database, so that the outcome is known: interrupt again to give up the wait")
)

// runApply runs `kortopi apply`.
func runApply(ctx context.Context, args []string, e env) int {
	o, err := parseApply(args)
	if err == nil {
		err = checkMaxDelete(o)
	}
	if err != nil {
		return flagError(e, err, applyHelp, applyUsage)
	}
	r, closeErr, err := makeApply(ctx, o, e)
	switch {
	case errors.Is(err, apply.ErrUnknownOutcome):
		// The changes may have been made or not, also after an interrupt:
		// the error says how to find out, and nothing claims otherwise.
		printUnknownOutcome(e.stderr, err)
		return exitError
	case err != nil:
		// An interrupt does not stop a commit that has started, so the error
		// of the commit is what happened, also after an interrupt.
		var commitErr *commitFailure
		if errors.As(err, &commitErr) {
			printError(e.stderr, err)
		} else {
			printError(e.stderr, interrupted(ctx, err, errApplyInterrupted))
		}
		printError(e.stderr, nothingChanged(err))
		return exitError
	}
	if err := apply.RenderSummary(e.stdout, r); err != nil {
		if !committed(r) {
			printError(e.stderr, fmt.Errorf("write the result of the apply: %w", err))
			printError(e.stderr, errNothingChanged)
			return exitError
		}
		// The changes are lasting: the status says so, and the error says
		// what was lost.
		printError(e.stderr, fmt.Errorf("the apply committed its changes, but its result could not be written: %w", err))
	}
	// A sequence that the apply left behind the values of its column, or
	// could not read, gets a note with what to do (ADR-0045).
	for _, note := range apply.SequenceNotes(r) {
		_, _ = fmt.Fprintln(e.stderr, note)
	}
	if closeErr != nil {
		printError(e.stderr, fmt.Errorf("the apply committed its changes, but closing the connection failed: %w", closeErr))
	}
	return exitOK
}

// printUnknownOutcome prints err, the error of an apply whose commit has an
// outcome that is not known, and then the sequences that the apply had moved
// before the commit, which stay moved either way, and the notes of the
// sequences that it left behind, which need their moves if the commit was
// made.
func printUnknownOutcome(w io.Writer, err error) {
	printError(w, err)
	if moved := movedSequences(err); moved != "" {
		printError(w, fmt.Errorf("whether or not the commit was made, the sequences that the apply had moved before it stay moved, "+
			"which only skips values: %s", moved))
	}
	var left *apply.SequencesMovedError
	if errors.As(err, &left) {
		for _, note := range apply.NotesOf(left.Left) {
			_, _ = fmt.Fprintln(w, "note: if the commit was made, "+strings.TrimPrefix(note, "note: "))
		}
	}
}

// nothingChanged returns the last line of a failed apply: errNothingChanged,
// or, when the apply had moved sequences before it failed, a line that
// names them: a rollback does not move a sequence back, so they stay where
// the apply moved them, and only skip values (ADR-0045).
func nothingChanged(err error) error {
	moved := movedSequences(err)
	if moved == "" {
		return errNothingChanged
	}
	return fmt.Errorf("%w but the sequences that the apply had moved before its commit, which a rollback does not move back, so they only skip values: %s",
		errNothingChanged, moved)
}

// movedSequences names the sequences of the SequencesMovedError in err,
// each with where the apply read it after its move, as in
// "app.plans_id_seq to next value 3", or with "which may have moved
// forward" for one whose move an interrupt stopped before the apply could
// read it again; or returns "" for none.
func movedSequences(err error) string {
	var moved *apply.SequencesMovedError
	if !errors.As(err, &moved) || len(moved.Moved) == 0 {
		return ""
	}
	names := make([]string, len(moved.Moved))
	for i, m := range moved.Moved {
		if m.Unknown {
			names[i] = plan.FormatSequence(m.Name) + ", which may have moved forward"
			continue
		}
		names[i] = plan.FormatSequence(m.Name) + " to next value " + m.After
	}
	return strings.Join(names, ", ")
}

// parseApply parses the flags of apply.
func parseApply(args []string) (applyOptions, error) {
	var o applyOptions
	if err := parse(applyFlagSet(&o), args, "give the data directory with --dir"); err != nil {
		return applyOptions{}, err
	}
	return o, nil
}

// checkMaxDelete returns an error of the flags for --max-delete without
// --allow-delete when the settings name no table in allow_unplanned_changes:
// the limit then has no effect, since such an apply deletes no row of its
// plan, and only the deletions beyond the plan that the database counts in
// the tables of the setting count against it (ADR-0027, ADR-0084). It reads
// the settings file for it; a data directory or a settings file that cannot
// be read is left to the apply, which reports it.
func checkMaxDelete(o applyOptions) error {
	if !o.maxDeleteSet || o.allowDelete || !readableSettings(o.dir) {
		return nil
	}
	if settings, err := config.Load(o.dir); err == nil && len(settings.UnplannedChanges()) == 0 {
		return fmt.Errorf("flag --max-delete needs --allow-delete, or a table that %s of %s names, without either of which the limit has no effect: "+
			"an apply without --allow-delete deletes no row of its plan, and counts against the limit only the deletions beyond the plan in the tables of the setting: "+
			"add --allow-delete, or remove --max-delete", config.UnplannedKey, filepath.Join(o.dir, config.FileName))
	}
	return nil
}

// readableSettings reports whether dir is a data directory whose settings an
// apply reads.
func readableSettings(dir string) bool {
	return declaration.CheckDir(dir, false) == nil
}

// applyFlagSet returns the flags of apply, which parsing writes into o.
func applyFlagSet(o *applyOptions) *flag.FlagSet {
	fs := newFlagSet("apply")
	o.define(fs)
	o.maxDelete = apply.DefaultMaxDelete
	fs.BoolVar(&o.allowDelete, "allow-delete", false, "")
	fs.Func("max-delete", "", func(s string) error {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return errors.New("give the largest number of rows to delete, a whole number from 0")
		}
		o.maxDelete, o.maxDeleteSet = n, true
		return nil
	})
	return fs
}

// makeApply chooses the dialect, reads the declaration and the settings, and
// only then connects to the database and applies. It prints the plan on
// standard output as soon as the apply has it, before the guards and the
// first write, so that the output shows what the apply was about to do also
// when it fails. It returns the error of closing the session apart when the
// apply committed: the changes are lasting all the same.
//
// The session closes also when a panic stops the apply, before the report
// of the panic, so that the server ends the session at once and rolls back
// a transaction that had not committed (ADR-0068). A commit that the panic
// stopped before its answer keeps the connection busy: the rollback then
// sends nothing, the close sends no cancel request during a commit
// (ADR-0043), and the server finishes the commit, as when the process ends.
func makeApply(ctx context.Context, o applyOptions, e env) (r *apply.Result, closeErr, err error) {
	d, err := e.dialects.Choose()
	if err != nil {
		return nil, nil, err
	}
	decl, settings, err := load(o.common, d.Parser())
	if err != nil {
		return nil, nil, err
	}
	notes := &heldNotes{w: e.stderr}
	db, err := o.open(ctx, d, dialect.Options{Dir: decl.Dir, Apply: true, Wait: e.stderr, Notes: notes}, e)
	if err != nil {
		return nil, nil, err
	}
	returned := false
	defer func() {
		if !returned {
			_ = closeSession(ctx, db)
		}
	}()
	r, err = apply.Run(ctx, decl, settings, committing{Session: db, run: ctx, stderr: e.stderr, notes: notes, crash: e.crash}, apply.Options{
		AllowDelete: o.allowDelete,
		MaxDelete:   o.maxDelete,
		Planned: func(p *plan.Plan) error {
			if err := plan.Render(e.stdout, p); err != nil {
				return fmt.Errorf("write the plan: %w", err)
			}
			return nil
		},
		Committing: e.crash.beforeCommit,
	})
	returned = true
	closeErr = closeSession(ctx, db)
	switch {
	case err != nil:
		return nil, nil, withNotEnded(err, closeErr)
	case closeErr != nil && !committed(r):
		return nil, nil, closeErr
	}
	return r, closeErr, nil
}

// committing is the session of an apply, whose commit says on standard error
// when an interrupt comes while it runs. The commit goes on, so that its
// outcome is known, and the second interrupt gives up the wait for its
// answer (ADR-0043). It tells the reporter of a panic when the commit starts,
// which sequences move, and how the session says to learn the outcome of the
// commit, so that the report of a panic says what may have changed and how
// to find out (ADR-0068, ADR-0069).
type committing struct {
	dialect.Session
	// run is the context of the run, which the first interrupt cancels.
	run    context.Context
	stderr io.Writer
	// notes are the notes of the server, which the session writes, and
	// which wait during the commit (heldNotes).
	notes *heldNotes
	crash *crash
}

// MoveSequences moves the sequences of table, and tells the reporter of a
// panic which ones may move, and then which ones moved.
func (c committing) MoveSequences(ctx context.Context, table declaration.TableName, sequences []plan.Sequence) ([]plan.Sequence, error) {
	c.crash.startMoves(table, sequences)
	done, err := c.Session.MoveSequences(ctx, table, sequences)
	c.crash.endMoves(table, done)
	return done, err
}

// Commit commits, and writes errCommitStarted as soon as the first
// interrupt comes, also when it came just before the commit started, while
// the answer of the database is outstanding. Once the database has answered
// (dialect.CommitAnswered), the line is not true, and an interrupt then ends
// the reads of the session after a refused commit (ADR-0064). The notes that
// the session writes during the commit, such as of a warning of the commit,
// come after that line, as the outcome that they say comes after the
// interrupt.
func (c committing) Commit(ctx context.Context) error {
	c.notes.hold()
	defer c.notes.release()
	done := make(chan struct{})
	exited := make(chan struct{})
	var answered atomic.Bool
	go func() {
		defer dialect.Recover(c.crash.goroutine)
		defer close(exited)
		select {
		case <-c.run.Done():
			select {
			case <-done:
				// The commit had returned.
			default:
				if !answered.Load() {
					printError(c.stderr, errCommitStarted)
				}
			}
		case <-done:
		}
	}()
	// From here on, the commit may have gone to the database.
	c.crash.startCommit()
	ctx = dialect.WithCommitStarting(dialect.WithCommitAnswered(ctx, func() { answered.Store(true) }), c.crash.commitStarting)
	err := c.Session.Commit(ctx)
	close(done)
	// Nothing writes to stderr until the line has been written.
	<-exited
	if err != nil {
		return &commitFailure{err: err}
	}
	return nil
}

// heldNotes writes the notes of the server to w, and holds those that come
// between hold and release, so that the line of an interrupt during the
// commit comes before them (committing.Commit).
type heldNotes struct {
	w io.Writer

	mu      sync.Mutex
	holding bool
	held    bytes.Buffer
}

func (h *heldNotes) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.holding {
		return h.held.Write(p)
	}
	return h.w.Write(p)
}

// hold holds the notes from now on.
func (h *heldNotes) hold() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.holding = true
}

// release writes the notes that it held, and no longer holds them.
func (h *heldNotes) release() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.holding = false
	if h.held.Len() > 0 {
		_, _ = h.w.Write(h.held.Bytes())
		h.held.Reset()
	}
}

// commitFailure is the error of a commit that started. An interrupt did not
// stop it, so this error, and not the interrupt, is what the apply reports.
type commitFailure struct {
	err error
}

func (e *commitFailure) Error() string {
	return e.err.Error()
}

func (e *commitFailure) Unwrap() error {
	return e.err
}

// committed reports whether an apply committed. An apply that had rows to
// write commits, also when the other writes of the apply had done the work
// of all of its statements, so that they wrote no row (ADR-0042).
func committed(r *apply.Result) bool {
	return r.Committed
}
