// Package apply brings the rows of the target database to the declared state
// in one transaction (ADR-0017), behind the guards on deletions (ADR-0018),
// and commits only when the declared tables are as declared (ADR-0042).
//
// The package holds what is the same for every database: the order of the
// tables along their foreign keys, the cycles, and the guards. What differs
// for each database is behind the Database interface (ADR-0019).
package apply

import (
	"context"
	"errors"

	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// Database is what an apply needs from the target database. Each supported
// database implements it in its own package (ADR-0019).
//
// The methods of plan.Database compute the difference. The declared rows
// that Diff loads stay loaded until the session ends, in a plan too, because
// Effects reads them (ADR-0039), Insert, Update, and Delete write from them,
// and DiffAgain compares them again. Everything happens in one transaction,
// which only Commit makes lasting.
//
// An apply that deletes calls the methods in this order: Diff for every
// table; Effects, through plan.Build; PrepareDeletes, before any write;
// Insert and Update; Effects again, after the inserts and updates, whose
// result the apply compares with the first; Delete for every table with rows
// to delete; CheckEffect; DiffAgain for every table; MoveSequences; and
// Commit. An apply without deletions leaves out PrepareDeletes, the second
// Effects, Delete, and CheckEffect. When its plan has rows to delete, which
// it leaves in place, it calls PrepareLeftOut before any write, and
// CountLeftOut after DiffAgain. It calls MoveSequences for each table whose
// plan shows a sequence to move, or one that it could not read or that
// stays with a goal, last before Commit (ADR-0045). An apply
// that writes nothing calls none of the methods after Diff, Sequences, and
// Effects (ADR-0042).
type Database interface {
	plan.Database

	// ForeignKeys returns the foreign keys from one named table to another
	// named table, also from a table to itself, sorted by the referencing
	// table and then by the name of the constraint, each marked when the
	// database does not enforce it (ForeignKey.NotEnforced).
	ForeignKeys(ctx context.Context, names []declaration.TableName) ([]ForeignKey, error)

	// Defer postpones the check of the given foreign keys, which must be
	// deferrable, to the commit.
	Defer(ctx context.Context, keys []ForeignKey) error

	// PrepareDeletes checks, before the first write of an apply that
	// deletes, what CheckEffect needs from the session to check the
	// deletions, so that an apply that could not check them stops before it
	// writes.
	PrepareDeletes(ctx context.Context) error

	// Insert picks the declared rows that the table lacks when it runs, with
	// the conditions of the plan, adds them, and returns both numbers, which
	// the apply holds to the plan (CheckCount). The request is the one that
	// Diff got for the table.
	Insert(ctx context.Context, req plan.DiffRequest) (Count, error)

	// Update picks the rows that differ when it runs, sets their compared
	// columns to the declared values, and returns both numbers.
	Update(ctx context.Context, req plan.DiffRequest) (Count, error)

	// Delete picks the rows that the declaration lacks, removes them, and
	// returns both numbers. Effects must have computed the effect of the
	// deletions after the inserts and updates, before the first Delete.
	Delete(ctx context.Context, req plan.DiffRequest) (Count, error)

	// CheckEffect checks, after the deletions and before the commit, that
	// they did what the last call of Effects counted: every row that it
	// counted as deleted or changed through a foreign key is gone or changed,
	// and no table lost or changed other rows, as a foreign key or a
	// partition that another transaction added during the apply, a trigger,
	// or a rule of a table that the deletions reach could make them do. An
	// error stops the apply, which then rolls back. Nothing that changes rows
	// runs between it and Commit but what the commit would run: DiffAgain
	// and CountLeftOut read, and MoveSequences runs the deferred
	// constraints, which the commit would run, and moves sequences.
	//
	// The tables of unplanned are those that the settings name in
	// allow_unplanned_changes and that the plan found as tables of their own
	// (plan.Plan.UnplannedNames). Their rows may be deleted, updated, and
	// inserted beyond what the plan counted, never fewer than it counted,
	// and CheckEffect returns what the deletions did to each of them beyond
	// the plan, for each table where they did something (ADR-0051).
	CheckEffect(ctx context.Context, unplanned []declaration.TableName) ([]Unplanned, error)

	// DiffAgain compares the declared rows that Diff loaded for the table of
	// req with the rows of the table again, after the writes of the apply
	// and before its commit, in the same transaction and with the
	// comparison of Diff, and returns what still differs, as Diff returns
	// it: the rows to insert, and those to update and to delete when the
	// mode of the table allows them (ADR-0042). It reads, and changes no row.
	// The request is the one that Diff got for the table.
	DiffAgain(ctx context.Context, req plan.DiffRequest) (plan.TableDiff, error)

	// PrepareLeftOut checks, before the first write of an apply without
	// Options.AllowDelete, what CountLeftOut needs from the session to count
	// what the writes do to the named tables, whose rows to delete the apply
	// leaves in place, and starts to count, so that an apply that could not
	// count stops before it writes (ADR-0042).
	PrepareLeftOut(ctx context.Context, names []declaration.TableName) error

	// CountLeftOut returns, after the writes of the apply, the rows that its
	// transaction deleted from and inserted into each table that
	// PrepareLeftOut named, since then, as the database counts them. It
	// leaves out a table whose counts would not tell a row that moves within
	// the table, from one of its partitions to another, from a row deleted
	// and another inserted: the apply checks such a table by the number of
	// its rows that the declaration lacks alone.
	CountLeftOut(ctx context.Context) (map[declaration.TableName]Written, error)

	// MoveSequences gets every sequence of the plan of a table, and moves
	// those that the plan shows an apply to move, or could not read
	// (plan.Sequence.Tries), each until its next value lies beyond the
	// values of its column as the transaction sees them after its writes,
	// and never back (ADR-0045). The apply calls it after the comparison
	// before the commit, and before PrepareCommit, because a move is not
	// rolled back with the transaction, for each table that has a sequence to move
	// or one that stays with a goal. Before its first move, it runs the
	// constraints that wait for the commit, as the commit would, so that
	// one that fails stops the apply before any sequence moves, with the
	// error that the commit would give. It returns every sequence it got, in
	// their order, each with where it stood before the move (Next), where
	// it was to go (Goal), and where it stands after it, as the database
	// read it again (After); or with why it stays, or moved only part way
	// (Stays), and what to do (Advice), from where it stands after the
	// writes. A statement that the database ends, as for a lock that
	// another session holds, or a privilege that the role lacks, leaves the
	// rows to commit all the same. Another error, such as an interrupt or a
	// connection that broke, stops the apply, and the sequences that it
	// returns with it moved before the error, or may have moved
	// (plan.Sequence.Unknown).
	MoveSequences(ctx context.Context, table declaration.TableName, sequences []plan.Sequence) ([]plan.Sequence, error)

	// PrepareCommit reads, last before Commit, what the session needs to
	// learn the outcome of a commit whose answer may not come from the
	// database, and to name its session and its transaction when the outcome
	// is not known (ADR-0069). It is a step before the commit: the apply
	// calls it under the context of the run, which an interrupt ends as it
	// ends any step before the commit, and its error stops the apply as an
	// error before the commit does.
	PrepareCommit(ctx context.Context) error

	// Commit makes the changes lasting. Without it, closing the session
	// leaves the database as it was. When the database rejects the commit,
	// nothing was changed. When Commit cannot learn the answer of the
	// database, for example because the connection broke, its error matches
	// ErrUnknownOutcome.
	Commit(ctx context.Context) error
}

// UnknownOutcome is what the error of every commit whose outcome is not
// known says first, after "commit the apply: ", and what a pipeline looks for
// in standard error (ADR-0065).
const UnknownOutcome = "the commit got no answer from the database, so it is not known whether the changes were made"

// UnknownOutcomeAdvice says how to learn the outcome of a commit that is not
// known: the session of the apply may still run the commit on the server,
// as while it waits for a synchronous standby, and a plan sees the changes
// only once it has ended.
const UnknownOutcomeAdvice = "run kortopi plan to see the state of the database once the session of the apply has ended its commit on the server, " +
	"as a plan does not see the changes before"

// ErrUnknownOutcome is the error of a commit whose result is not known: the
// changes may have been made or not. Its text is UnknownOutcome and
// UnknownOutcomeAdvice; an UnknownOutcomeError can say more.
var ErrUnknownOutcome = errors.New(UnknownOutcome + ": " + UnknownOutcomeAdvice)

// UnknownOutcomeError is the error of the commit of an apply whose outcome is
// not known, with what the database tells of how to learn it (ADR-0069). It
// matches ErrUnknownOutcome and Cause.
type UnknownOutcomeError struct {
	// Advice says how to learn the outcome: UnknownOutcomeAdvice, and the
	// names of the session and the transaction of the commit, as the
	// database knows them. Empty, the error gives UnknownOutcomeAdvice.
	Advice string
	// Cause is why the answer of the commit is not known, such as a
	// connection that broke.
	Cause error
}

func (e *UnknownOutcomeError) Error() string {
	advice := e.Advice
	if advice == "" {
		advice = UnknownOutcomeAdvice
	}
	return "commit the apply: " + UnknownOutcome + ": " + advice + " (cause: " + e.Cause.Error() + ")"
}

// Unwrap returns ErrUnknownOutcome and the cause.
func (e *UnknownOutcomeError) Unwrap() []error {
	return []error{ErrUnknownOutcome, e.Cause}
}

// ForeignKey is a foreign key between two tables of a run.
type ForeignKey struct {
	// Name is the name of the constraint.
	Name string
	// Table is the referencing table, and References the referenced one.
	Table      declaration.TableName
	References declaration.TableName
	// On is the table that defines the constraint, when it is not Table: a
	// partitioned table above Table, whose key every partition holds, or a
	// partition below Table, whose rows are rows of Table. It is the zero
	// name when Table defines the constraint, also when the constraint
	// references a partitioned table of which References is a partition. The
	// constraint is deferred by its name in the schema of that table, which
	// defers with it the constraints that the database made from it for the
	// partitions on either side (ADR-0054).
	On declaration.TableName
	// Deferrable is true when the check of the constraint can be postponed
	// to the commit.
	Deferrable bool
	// NotEnforced is true for a key that the database neither checks nor
	// acts on, as a foreign key NOT ENFORCED of PostgreSQL 18 and later. It
	// does not order the tables, is never deferred, and closes no cycle
	// (ADR-0049). The zero value is a key that the database enforces.
	NotEnforced bool
}

// Constraint returns the table that defines the constraint of the key: On,
// or Table when On is the zero name.
func (k ForeignKey) Constraint() declaration.TableName {
	if k.On == (declaration.TableName{}) {
		return k.Table
	}
	return k.On
}

// RowsOf returns, for a key that another table defines for the rows of
// Table, a partitioned table above it or a partition below it, the words
// that follow the name of the key and of that table in a message, as in
// " (for the rows of app.rates_low)". It is empty for a key that Table
// defines.
func (k ForeignKey) RowsOf() string {
	if k.On == (declaration.TableName{}) || k.On == k.Table {
		return ""
	}
	return " (for the rows of " + k.Table.String() + ")"
}

// sameConstraint reports whether two keys are one constraint of the
// database, which an apply defers as a whole.
func sameConstraint(a, b ForeignKey) bool {
	return a.Name == b.Name && a.Constraint() == b.Constraint()
}

// Options are the guards of an apply (ADR-0018), and how it shows its plan.
type Options struct {
	// AllowDelete lets the apply delete rows of tables in mode sync. Without
	// it, the apply makes the other changes and leaves the deletions out.
	AllowDelete bool
	// MaxDelete is the largest number of rows that the deletions of one
	// apply delete or change, over all tables, with the rows that foreign
	// keys delete or change with them at every depth (ADR-0039). An apply
	// that would delete or change more stops before it changes anything.
	// The rows that the deletions delete beyond the plan in the tables of
	// allow_unplanned_changes count too: the apply counts them after the
	// deletions, and stops before its commit when they pass the limit
	// (ADR-0051).
	MaxDelete int
	// Planned, when it is not nil, gets the plan as soon as it is computed
	// and every declared table and column exists: before the guards and the
	// first write. A caller shows with it what the apply is about to do, also
	// when the apply then fails. An error of Planned stops the apply before
	// it writes.
	Planned func(*plan.Plan) error
	// Committing, when it is not nil, is called last before the commit,
	// with the sequences that the apply moved, or may have moved, and those
	// that a note names if the commit is made, as a SequencesMovedError of a
	// commit whose outcome is not known holds them: a caller that reports a
	// crash of the commit says them (ADR-0068).
	Committing func(moved, left []SequenceMove)
}

// DefaultMaxDelete is the limit of deleted rows when the user names none.
const DefaultMaxDelete = 100

// Result is what an apply did.
type Result struct {
	// Plan is the difference that the apply found, as a plan shows it.
	Plan *plan.Plan
	// Inserted, Updated, and Deleted count the rows that the statements of
	// the apply wrote, as the database reported them.
	Inserted int
	Updated  int
	Deleted  int
	// SkippedDeletes counts the rows to delete that the apply left in place
	// because Options.AllowDelete was false.
	SkippedDeletes int
	// Uneven holds the updates whose picks found fewer rows that still
	// differ than the plan shows, in the order of the writes. The check
	// before the commit found the declared tables as declared all the same:
	// the other writes of the apply had brought the rows to their declared
	// values already (ADR-0042). Any other count that differs from the plan
	// stops the apply (CheckCount).
	Uneven []Uneven
	// Unplanned holds what the deletions did beyond the plan to the tables
	// of allow_unplanned_changes, sorted by schema and then by name, for each
	// table where they did something (ADR-0051).
	Unplanned []Unplanned
	// Sequences holds each sequence that the plan shows, in the order of
	// the plan, and what the apply did with it: moved it, or left it where
	// it was, with the reason (ADR-0045).
	Sequences []SequenceMove
	// Committed is true when the apply committed its transaction.
	Committed bool
}

// SequenceMove is a sequence of a table of the plan of an apply. After a
// move, Next holds where the sequence stood when the move came, and After
// where it stands after it, as the database read it again. A sequence that
// the apply left where it was, or moved only part way, holds the reason in
// Stays, and what to do in Advice.
type SequenceMove struct {
	Table declaration.TableName
	plan.Sequence
}

// SequencesMovedError is the error of an apply that moved sequences and
// then failed: an interrupt or an error during or after the moves, or a
// commit that the database rejected, or whose outcome is not known. Its rows
// are not written, or may not be, but the sequences stay where the apply
// moved them, because a move is not rolled back with the transaction: they
// only skip values (ADR-0045). Moved holds them, and the sequence whose move
// an interrupt stopped, which may have moved forward
// (plan.Sequence.Unknown).
type SequencesMovedError struct {
	Err   error
	Moved []SequenceMove
	// Left holds, for a commit whose outcome is not known, the sequences
	// that the apply left behind the values of their columns, or whose
	// positions it does not know (SequenceNotes): if the commit was made,
	// they need the moves that their notes give.
	Left []SequenceMove
}

func (e *SequencesMovedError) Error() string {
	return e.Err.Error()
}

func (e *SequencesMovedError) Unwrap() error {
	return e.Err
}

// Uneven is an update of an apply whose pick found fewer rows that still
// differ than the plan shows, and that wrote the rows that it picked.
type Uneven struct {
	Table declaration.TableName
	// Wrote is the number of rows that the update picked and wrote, and
	// Planned the number that the plan shows.
	Wrote   int
	Planned int
}

// Count is what one write of an apply did: Picked is the number of rows
// that its pick took, with the conditions of the plan, when the write ran,
// and Wrote the number of rows that its statement then inserted, updated, or
// deleted, as the database reports it (ADR-0037).
type Count struct {
	Picked int
	Wrote  int
}

// Unplanned is what the deletions of an apply did to a table of
// allow_unplanned_changes beyond what its plan counted, by the counts that
// the database keeps of the rows of the transaction since its first
// deletion, which hold what the constraints deferred to the commit did too
// (ADR-0051). The partitions of a partitioned table count with it. They are
// counts of the database, not rows that the table lost or gained: they hold
// what a block of a trigger rolled back, and a row that moves to another
// partition counts as a deletion and an insertion.
type Unplanned struct {
	Table declaration.TableName
	// Deleted counts the deletions in the table beyond those of the rows that
	// the plan deletes from it and that the effect of the deletions counted,
	// and Inserted the insertions into it.
	Deleted  int
	Inserted int
	// Updates is the number of updates of rows of the table, which can
	// update one row more than once, and MostUpdates the most that the
	// actions SET NULL and SET DEFAULT of the deletions can make, as the plan
	// counted them. Only the updates beyond MostUpdates are beyond the plan
	// for certain; within it, the counts cannot tell them apart.
	Updates     int
	MostUpdates int
}

// Written counts the rows that the transaction of an apply deleted from a
// table and inserted into it, by every statement, trigger, rule, and action
// of a foreign key, as CountLeftOut returns them.
type Written struct {
	Deleted  int
	Inserted int
}
