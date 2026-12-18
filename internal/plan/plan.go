// Package plan computes how the declared rows differ from the rows of the
// target database, and prints the difference (ADR-0016).
//
// The package holds what is the same for every database: which table is
// compared by which key, which columns wait for a schema change, and which
// kinds of change a mode allows. What differs for each database is behind the
// Database interface (ADR-0019).
package plan

import (
	"context"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// Database is what a plan needs from the target database. Each supported
// database implements it in its own package (ADR-0019).
//
// An implementation changes no table of the database. The only objects that
// it creates are temporary tables of its session (ADR-0010).
type Database interface {
	// Describe reports what the database knows about each named table. The
	// result has an entry for every name, also for a table that does not
	// exist.
	Describe(ctx context.Context, names []declaration.TableName) (map[declaration.TableName]TableInfo, error)

	// Diff loads the declared rows of one existing table and compares them
	// with the rows of the table.
	Diff(ctx context.Context, req DiffRequest) (TableDiff, error)

	// CountRows returns the number of rows that the declaration of a table
	// holds. Build calls it for a table that the database does not have, so
	// it must not need the table.
	CountRows(ctx context.Context, table declaration.Table) (int, error)

	// Effects returns the whole effect of the deletions of the named tables,
	// in their order, after Diff compared every table of the plan
	// (ADR-0039): what the foreign keys that reference their rows to delete
	// do, at every depth, and the declared rows that the deletions would
	// delete or change. Build calls it once, with the tables that have rows
	// to delete, in the order of the plan. An implementation reads the rows
	// in the transaction of the plan, and runs no deletion.
	Effects(ctx context.Context, names []declaration.TableName) (Effects, error)

	// CheckValues reads each value of on_insert by the type of its column of
	// an existing table, as an insert of the value would, and returns the
	// values that the database refuses, in the order of values (ADR-0035).
	// Build calls it for every table with such values, before any row is
	// loaded, so that a value that an insert would refuse is a mistake of
	// the plan, also when there is no row to insert. A refused value does not
	// end the session; any other error is an error of the database.
	CheckValues(ctx context.Context, table declaration.TableName, values []config.InsertValue) ([]RefusedValue, error)

	// Sequences reports, for the named columns of a table, which own a
	// sequence and which the plan of the table writes explicit values into,
	// where each sequence stands and where an apply would move it, beyond
	// the values of its column after the apply, or why the apply leaves it
	// where it is (ADR-0045). It leaves out a sequence whose next value lies
	// beyond those values already. Build calls it after Diff compared the
	// table, for a table with rows to insert or to update. An implementation
	// reads the sequences, and moves none of them.
	Sequences(ctx context.Context, table declaration.TableName, columns []string) ([]Sequence, error)

	// Unplanned reports what the database knows about each table that the
	// settings name in allow_unplanned_changes, in the order of names
	// (ADR-0051): whether it has a table of the name, and, for a partition,
	// the partitioned table at the top of its tree, with which an apply
	// checks the counts of the partition. Build calls it once, after Effects,
	// for a plan with rows to delete. An implementation reads the catalogs,
	// and no row of a table.
	Unplanned(ctx context.Context, names []declaration.TableName) ([]UnplannedTable, error)

	// Triggers names the triggers, the rules, and the event triggers that a
	// run of the plan can fire (ADR-0081): those that the writes fire, one
	// TableWrites for each table with a row to insert, update, or delete, in
	// the order of the plan; those that the actions of the foreign keys fire
	// that the walk of the deletions of this plan met, and none of an earlier
	// plan of the session; and those that the actions ON UPDATE fire of the
	// foreign keys that reference a column whose value an update changes.
	// Build calls it once, last, for a plan with such a row. An
	// implementation reads the catalogs in the snapshot of the plan, no row
	// of a table, and takes no lock on a table.
	Triggers(ctx context.Context, writes []TableWrites) (Triggers, error)
}

// UnplannedTable is a table that the settings name in
// allow_unplanned_changes, as the database knows it (ADR-0051).
type UnplannedTable struct {
	Name declaration.TableName
	// Missing is true when the database has no table of the name: none at
	// all, or a relation of another kind than a table or a materialized view,
	// such as a view.
	Missing bool
	// Top names, for a partition, the partitioned table at the top of its
	// tree. It is the zero name for a table that is no partition.
	Top declaration.TableName
	// Near holds, for a name that the database has no table of, the tables
	// and materialized views whose names differ from it only in their
	// Unicode normalization form: the name is then a mistake (ADR-0059).
	Near []declaration.TableName
}

// Partition reports whether the table is a partition.
func (u UnplannedTable) Partition() bool {
	return u.Top != declaration.TableName{}
}

// RefusedValue is a value of on_insert that the database does not read by
// the type of its column.
type RefusedValue struct {
	Column string
	// Reason is what the database says, as in `invalid input syntax for type
	// integer: "x"`.
	Reason string
}

// Options change what Build reports.
type Options struct {
	// NoPending makes every declared table and column that the database does
	// not have a mistake, reported with the other mistakes before any row is
	// compared, instead of a table or a column that waits for a schema change
	// (ADR-0034). A run that knows that the schema is applied sets it, so
	// that a misspelled name stops the plan.
	NoPending bool
}

// TableInfo is what the database knows about a table.
type TableInfo struct {
	Exists  bool
	Columns []ColumnInfo
	// PrimaryKey holds the columns of the primary key, in the order of the
	// key. It is empty for a table without one, and for a table whose
	// primary key cannot match rows, which SetAsideKeys holds (ADR-0085).
	PrimaryKey []string
	// UniqueKeys holds the columns of each key that can match rows besides
	// the primary key: a UNIQUE constraint, or a unique index over plain
	// columns that covers every row.
	UniqueKeys [][]string
	// SetAsideKeys holds the unique indexes and constraints that cannot
	// match rows as a plan compares them, with the reason, the primary key
	// among them. Build names them in its errors, so that a user learns why
	// a key that exists is not used.
	SetAsideKeys []SetAsideKey
	// PartitionOf holds, for a partition, the partitioned tables whose rows
	// include its rows: its parent first, then the parent of that table, up
	// to the root. It is empty for a table that is not a partition. A
	// declaration of a partition and of one of these tables declares the same
	// rows twice.
	PartitionOf []declaration.TableName
	// Partitions holds, for a partitioned table, its partitions at every
	// depth: the tables whose rows are rows of this table too. An export
	// checks them against the declared tables.
	Partitions []declaration.TableName
	// NearNames holds, for a table that does not exist, the tables of the
	// database whose schema and name equal the declared ones once white space
	// is trimmed, both are in Unicode normalization form NFC, and case is
	// folded (ADR-0031, ADR-0059). NearSchemas holds, when no such table
	// exists and the declared schema does not exist either, the schemas that
	// equal it in the same way. A name that differs from a name of the
	// database only so is more likely a mistake than a table that waits for
	// a schema change.
	NearNames   []declaration.TableName
	NearSchemas []string
	// Rules holds the rules of the table that rewrite a statement that
	// writes its rows, sorted by name: a rule on INSERT, UPDATE, or DELETE
	// that fires in a session that writes as an apply does. A rule that is
	// disabled, or that fires only on a replica, is left out. kortopi does
	// not write through rules (ADR-0038).
	Rules []Rule
	// Keyless is set for a table that can have no key that matches rows,
	// whatever keys it has, as a partitioned table that holds a foreign
	// table as a partition (ADR-0085). A plan of the table fails, with or
	// without a key in the settings, and its error, as the note of an
	// export, gives the reason and the step of Keyless in place of the keys
	// of the table, which no step on the table makes match rows.
	Keyless *Keyless
}

// Keyless says why a table can have no key that matches rows, and what
// works in its place, as phrases of the database package for the advice of
// an error (ADR-0085).
type Keyless struct {
	// Reason says why, as in "the table holds a foreign table ...".
	Reason string
	// Step says what to declare in place of the table.
	Step string
}

// Rule is a rule of the database that rewrites the statements of one kind
// on a table into other statements, or into none.
type Rule struct {
	Name string
	// Event is the kind of statement that the rule rewrites.
	Event RuleEvent
}

// RuleEvent is the kind of statement that a rule rewrites.
type RuleEvent string

// The kinds of statement that write rows, which a rule can rewrite.
const (
	RuleOnInsert RuleEvent = "INSERT"
	RuleOnUpdate RuleEvent = "UPDATE"
	RuleOnDelete RuleEvent = "DELETE"
)

// SetAsideKey is a unique index or constraint, or the primary key, that
// cannot match rows as a plan compares them.
type SetAsideKey struct {
	// Columns holds the columns of the key, in the order of the key. It is
	// empty for a unique index that holds an expression, which Index names,
	// with its key columns and expressions in Expression, as the database
	// prints them, such as lower(code).
	Columns           []string
	Index, Expression string
	// Reason says why the key cannot match rows, as a short phrase of the
	// database package, such as "its index uses another collation than the
	// column".
	Reason string
	// Structural is true for a key that cannot match rows for what its index
	// holds or when it checks the rows: a partial index, an expression, a
	// constraint that is DEFERRABLE, or an index that is not valid; and false
	// for one whose index compares the values otherwise than a plan, by its
	// collation or its operator class.
	Structural bool
	// Primary is true for the primary key of the table, which a plan does
	// not take for its match key when its index is not valid (ADR-0085).
	// Step then says what makes the key match rows, as a step of the
	// database package for the advice of an error, such as how to make its
	// index valid.
	Primary bool
	Step    string
}

// ColumnInfo is what the database knows about a column.
type ColumnInfo struct {
	Name    string
	NotNull bool
	// Generated is true for a column whose value the database computes from
	// other columns, so a declaration cannot set it.
	Generated bool
	// HasDefault is true when a new row gets a value for the column without
	// the declaration naming it: the column has a default, is an identity
	// column, or is generated. A column that is NotNull, has no default, and
	// is not declared makes every insert fail.
	HasDefault bool
	// IdentityAlways is true for an identity column that the database fills
	// in unless a statement overrides it. A declaration can set it in a new
	// row, so it may be part of the match key, but an update cannot change
	// it, so it cannot be a compared column.
	IdentityAlways bool
	// Sequence is true for a column that owns a sequence that gives it its
	// values: an identity column, or a column of an integer type whose
	// default takes the next value of a sequence that the column owns, as
	// serial makes it. An apply that writes explicit values into the column
	// moves the sequence beyond them (ADR-0045).
	Sequence bool
}

// DiffRequest names what Diff compares.
type DiffRequest struct {
	Table declaration.Table
	// Key holds the columns of the match key (ADR-0012).
	Key []string
	// Compare holds the declared columns that the table has and that are not
	// part of the key, in the order of the declaration.
	Compare []string
	// NotNull holds the columns of Compare that the table declares NOT NULL.
	// The key columns are NOT NULL as well (ADR-0012). The database returns
	// an error when a declared row holds NULL in such a column, because an
	// apply of that row would fail.
	NotNull []string
	// Pending holds the declared columns that the table does not have yet
	// (ADR-0016). The database loads their values and compares nothing.
	Pending []string
	// Updates and Deletes say whether the mode of the table allows these
	// kinds of change. The database does not compute a kind that is false.
	// When Deletes is false, the database counts instead the stored rows
	// that no declared row matches, into TableDiff.Undeclared (ADR-0046).
	Updates bool
	Deletes bool
	// OnInsert holds the values of on_insert whose columns the table has,
	// sorted by column (ADR-0035). An insert gives them to every new row,
	// and nothing compares them: they are not columns of Compare, and the
	// declaration does not name them.
	OnInsert []config.InsertValue
}

// Value is the value of one column of one row, as the database prints it.
type Value struct {
	Text string
	Null bool
}

// Row is a row to insert or to delete.
type Row struct {
	// Key holds the values of the match key, in the order of
	// DiffRequest.Key.
	Key []Value
	// Values holds the values of the other declared columns that the table
	// has, in the order of DiffRequest.Compare. It is empty for a row to
	// delete.
	Values []Value
}

// Update is a row whose declared values differ from the stored ones.
type Update struct {
	Key     []Value
	Changes []Change
}

// Change is one column of an update.
type Change struct {
	Column string
	Old    Value
	New    Value
}

// TableDiff is the difference of one table, each kind sorted by the match
// key.
type TableDiff struct {
	Inserts []Row
	Updates []Update
	Deletes []Row
	// Undeclared counts, for a table whose mode deletes no row, the stored
	// rows that no declared row matches by the match key: the rows that a
	// table of mode sync would show as rows to delete (ADR-0046). The mode
	// deletes none of them, so they are no change of the plan, and a plan
	// shows only their number. It is 0 for a table of mode sync, whose rows
	// to delete are those rows.
	Undeclared int
	// Uncounted says why the database could not count those rows, as a
	// phrase of the database package, such as "PostgreSQL ended the count:
	// ...", or is empty when it counted them. The plan goes on without the
	// count, so that the count never turns a plan that would succeed into a
	// failure (ADR-0046).
	Uncounted string
}

// Table is the plan of one table.
type Table struct {
	Name declaration.TableName
	Mode config.Mode
	// Key and Compare are the columns that the plan matched and compared.
	// They are empty when PendingTable is true.
	Key     []string
	Compare []string
	// PendingTable is true for a declared table that the database does not
	// have yet. DeclaredRows then holds the number of its declared rows.
	PendingTable bool
	DeclaredRows int
	// Partition is true for a declared table that is a partition of a
	// partitioned table. A deletion there must pick as many rows as the plan
	// shows: the counts of its tree cannot tell a row that another write
	// deleted from one that an update moved to another partition (ADR-0084).
	Partition bool
	// PendingColumns holds the declared columns that the table does not have
	// yet.
	PendingColumns []string
	// PendingOnInsert holds the columns of on_insert that the table does not
	// have yet (ADR-0035). They wait for the schema change as the pending
	// columns do, and the output says that they come from the settings.
	PendingOnInsert []string
	// OnInsert holds the values that the inserts of the table give the new
	// rows, as the settings write them, for the columns that the table has
	// (ADR-0035). They are not compared.
	OnInsert []config.InsertValue
	Diff     TableDiff
	// Effect is what the rows to delete of the table do to other rows
	// through foreign keys, at every depth (ADR-0039). It is empty for a
	// table without rows to delete.
	Effect Effect
	// Sequences holds the sequences of the columns that the plan of the
	// table writes explicit values into, which an apply moves beyond those
	// values, or leaves where they are with the reason, in the order of the
	// columns of the table (ADR-0045). A sequence whose next value lies
	// beyond the values of its column already is not among them.
	Sequences []Sequence
}

// Plan is the difference between a declaration and a database.
type Plan struct {
	// Tables are sorted by schema and then by name.
	Tables []Table
	// Unplanned holds the tables that the settings name in
	// allow_unplanned_changes, as the database knows them, sorted by schema
	// and then by name, for a plan with a row to insert, to update, or to
	// delete (ADR-0051, ADR-0084). It is empty for a plan without one: the
	// check of the counts of an apply, which lets such tables change beyond
	// the plan, runs only in an apply that writes.
	Unplanned []UnplannedTable
	// Triggers names the triggers, the rules, and the event triggers that
	// the run can fire, for a plan with a row to insert, update, or delete
	// (ADR-0081). It is empty for a plan without one.
	Triggers Triggers
}
