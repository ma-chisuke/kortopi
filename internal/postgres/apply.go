package postgres

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

var _ apply.Database = (*Session)(nil)

// loadedTable is a declared table that Diff loaded, and what the plan found
// in it. Effects reads it, and in an apply, Insert, Update, and Delete write
// from it, and DiffAgain compares it again.
type loadedTable struct {
	meta *tableMeta
	c    *comparison
	// inserts, updates, and deletes count the rows of each kind that the
	// plan showed.
	inserts int
	updates int
	deletes int
	// updating and sync say whether the mode of the table updates rows and
	// deletes them (ADR-0013).
	updating bool
	sync     bool
	// tree holds the table and its partitions at every depth, ancestors the
	// partitioned tables above it, and top the partitioned table at the top,
	// or the table itself, as Effects read them.
	tree      []uint32
	ancestors []uint32
	top       uint32
	// settingsFile is the settings file of the data directory, which the
	// advice of an error names.
	settingsFile string
	// deleteKeys holds the keys of the first rows to delete of the plan, at
	// most maxNamedRows of them, as the plan prints them, for the error of a
	// deletion that a foreign key refuses.
	deleteKeys []string
}

// maxNamedRows is the number of rows that an error names at most, before it
// counts the others.
const maxNamedRows = 5

// firstKeys returns the keys of the first rows of rows, at most maxNamedRows
// of them, by the columns of key, as the plan prints them.
func firstKeys(key []column, rows []plan.Row) []string {
	names := make([]string, len(key))
	for i, k := range key {
		names[i] = k.name
	}
	keys := make([]string, 0, min(len(rows), maxNamedRows))
	for _, r := range rows[:min(len(rows), maxNamedRows)] {
		keys = append(keys, plan.KeyText(names, r.Key))
	}
	return keys
}

// ErrConflict is the error of an apply that another transaction may have got
// in the way of: PostgreSQL reports a serialization failure, a deadlock, or a
// violation of the index of the match key in a write, and the apply rolls
// back. Running it again compares with the new rows. Its text is the advice
// of a serialization failure; a deadlock and a violation of the match key
// say what they are (deadlockAdvice, keyConflictAdvice).
var ErrConflict = errors.New("another transaction changed the rows while the apply ran, so nothing was written: run the apply again")

// deadlockAdvice is the advice of a deadlock, which PostgreSQL ends by
// cancelling one of the transactions that wait for each other: here, the
// apply.
const deadlockAdvice = "the apply and another transaction waited for each other's locks, directly or through other transactions, " +
	"a deadlock, which PostgreSQL broke by ending the apply, so nothing was written: run the apply again"

// keyConflictAdvice is the advice of a violation of the index of the match
// key of table in the write verb. The write picked the rows that the table
// lacked by their keys, in the snapshot of the apply, so either another
// transaction added such a row after the snapshot, which a second run sees,
// or a trigger of the write gave a row the key of a row that the table
// holds, which a second run meets again. kortopi cannot tell the two apart
// once the transaction has failed.
func keyConflictAdvice(verb string, table declaration.TableName) string {
	if verb == "insert into" {
		return fmt.Sprintf("another transaction inserted a row with the key of a row to insert after the apply read table %s, "+
			"or a trigger of the insert changed the key of a row to insert to the key of a row that the table holds, so nothing was written: "+
			"run the apply again, and if it fails again, check the triggers of table %s", table, table)
	}
	return fmt.Sprintf("a trigger of the %s changed the key of a row to the key of another row of table %s, "+
		"or another transaction changed the rows while the apply ran, so nothing was written: "+
		"run the apply again, and if it fails again, check the triggers of table %s", verbNoun(verb), table, table)
}

// verbNoun names the statement of the verb of a write, for messages: the
// insert, the update, or the deletion.
func verbNoun(verb string) string {
	switch verb {
	case "insert into":
		return "insert"
	case "delete from":
		return "deletion"
	}
	return verb
}

// errNotApply is the error of a write on a session of a plan.
var errNotApply = errors.New("the session is for a plan, which writes nothing: open it with Options.Apply")

// ForeignKeys returns the foreign keys from one named table to another named
// table, also from a table to itself, sorted by the referencing table and
// then by the name of the constraint. It reads only the keys that a table
// defines itself (conparentid = 0): a key that a partition holds because its
// partitioned table defines it is not read, so it orders nothing when the
// partition is declared without its partitioned table. A key NOT ENFORCED, of
// PostgreSQL 18 and later, has no triggers, so PostgreSQL neither checks it
// nor runs its action: it comes marked NotEnforced, and the order of an
// apply leaves it out (ADR-0049). Servers before enforcedSince have no such
// keys, and no column conenforced.
func (s *Session) ForeignKeys(ctx context.Context, names []declaration.TableName) (_ []apply.ForeignKey, err error) {
	defer s.explainWait(ctx, &err)
	schemas := make([]string, len(names))
	tables := make([]string, len(names))
	for i, n := range names {
		schemas[i], tables[i] = n.Schema, n.Name
	}
	notEnforced := "false"
	if s.major >= enforcedSince {
		notEnforced = "NOT co.conenforced"
	}
	rows, err := s.tx.Query(ctx, `WITH named AS (
			SELECT c.oid, n.nspname::pg_catalog.text AS schema, c.relname::pg_catalog.text AS name
			FROM ROWS FROM (pg_catalog.unnest($1::pg_catalog.text[]), pg_catalog.unnest($2::pg_catalog.text[])) AS r(nspname, relname)
			JOIN pg_catalog.pg_namespace AS n ON n.nspname = r.nspname
			JOIN pg_catalog.pg_class AS c ON c.relnamespace = n.oid AND c.relname = r.relname
		)
		SELECT co.conname::pg_catalog.text, f.schema, f.name, t.schema, t.name, co.condeferrable, `+notEnforced+`
		FROM pg_catalog.pg_constraint AS co
		JOIN named AS f ON f.oid = co.conrelid
		JOIN named AS t ON t.oid = co.confrelid
		WHERE co.contype = 'f' AND co.conparentid = 0
		ORDER BY f.schema COLLATE pg_catalog."C", f.name COLLATE pg_catalog."C", co.conname COLLATE pg_catalog."C"`,
		schemas, tables)
	if err != nil {
		return nil, fmt.Errorf("read the foreign keys of the tables: %w", err)
	}
	defer rows.Close()
	var keys []apply.ForeignKey
	for rows.Next() {
		var k apply.ForeignKey
		if err := rows.Scan(&k.Name, &k.Table.Schema, &k.Table.Name, &k.References.Schema, &k.References.Name, &k.Deferrable, &k.NotEnforced); err != nil {
			return nil, fmt.Errorf("read the foreign keys of the tables: %w", err)
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the foreign keys of the tables: %w", err)
	}
	return keys, nil
}

// Defer postpones the check of the given foreign keys to the commit, with
// SET CONSTRAINTS. Each must be deferrable.
func (s *Session) Defer(ctx context.Context, keys []apply.ForeignKey) (err error) {
	defer s.explainWait(ctx, &err)
	if !s.apply {
		return errNotApply
	}
	if len(keys) == 0 {
		return nil
	}
	names := make([]string, len(keys))
	for i, k := range keys {
		if !k.Deferrable {
			return fmt.Errorf("foreign key %q of table %s is not DEFERRABLE, so its check cannot wait for the commit", k.Name, k.Table)
		}
		// A constraint lives in the schema of its table.
		names[i] = quoteIdent(k.Table.Schema) + "." + quoteIdent(k.Name)
	}
	if err := s.checkConstraintNames(ctx, keys); err != nil {
		return err
	}
	if _, err := s.tx.Exec(ctx, "SET CONSTRAINTS "+strings.Join(names, ", ")+" DEFERRED"); err != nil {
		return fmt.Errorf("defer the foreign keys %s: %w", strings.Join(names, ", "), err)
	}
	return nil
}

// checkConstraintNames returns an error when a constraint of another table
// in the schema of a key has the name of the key and is not deferrable. SET
// CONSTRAINTS names constraints by schema and name only, so it would try to
// defer that constraint too, and fail: also when that constraint is NOT
// ENFORCED and not deferrable, as a test shows on PostgreSQL 18.
func (s *Session) checkConstraintNames(ctx context.Context, keys []apply.ForeignKey) error {
	schemas := make([]string, len(keys))
	names := make([]string, len(keys))
	for i, k := range keys {
		schemas[i], names[i] = k.Table.Schema, k.Name
	}
	var i int64
	var other declaration.TableName
	err := s.tx.QueryRow(ctx, `SELECT k.i, n.nspname::pg_catalog.text, cl.relname::pg_catalog.text
		FROM ROWS FROM (pg_catalog.unnest($1::pg_catalog.text[]), pg_catalog.unnest($2::pg_catalog.text[]))
			WITH ORDINALITY AS k(schema, name, i)
		JOIN pg_catalog.pg_namespace AS n ON n.nspname = k.schema
		JOIN pg_catalog.pg_constraint AS c ON c.connamespace = n.oid AND c.conname = k.name AND NOT c.condeferrable
		JOIN pg_catalog.pg_class AS cl ON cl.oid = c.conrelid
		ORDER BY k.i, cl.relname COLLATE pg_catalog."C" LIMIT 1`, schemas, names).Scan(&i, &other.Schema, &other.Name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the names of the constraints to defer: %w", err)
	}
	k := keys[i-1]
	return fmt.Errorf("foreign key %q of table %s cannot be deferred: table %s has a constraint of the same name in schema %q "+
		"that is not DEFERRABLE, and SET CONSTRAINTS names a constraint by its schema and name only: rename one of the two constraints",
		k.Name, k.Table, other, k.Table.Schema)
}

// Insert picks the declared rows that the table lacks when it runs, from the
// rows that Diff loaded, inserts them, and returns both numbers, which the
// apply holds to the plan (ADR-0042).
func (s *Session) Insert(ctx context.Context, req plan.DiffRequest) (_ apply.Count, err error) {
	defer s.explainWait(ctx, &err)
	lt, err := s.loadedFor(req)
	if err != nil || lt.inserts == 0 {
		return apply.Count{}, err
	}
	table := lt.meta.name
	picked, values := s.nextTemp(), ""
	prepare := []batchStatement{{what: "pick the rows to insert into table " + table.String(), sql: lt.c.pickInsertsSQL(picked)}}
	if len(lt.c.onInsert) > 0 {
		// The values of on_insert are read in the pinned settings, as a plan
		// reads them, into one row typed like their columns (ADR-0035).
		values = s.nextTemp()
		columns := make([]tempColumn, len(lt.c.onInsert))
		for i, col := range lt.c.onInsert {
			columns[i] = tempColumn{name: col.name, typed: true}
		}
		prepare = append(prepare,
			batchStatement{what: "create the temporary table of the values of on_insert of table " + table.String(), sql: createDeclaredSQL(values, table, columns)},
			batchStatement{what: "read the values of on_insert of table " + table.String(), sql: lt.c.insertValuesSQL(values)})
	}
	return s.write(ctx, lt, "insert into", prepare, lt.c.insertSQL(picked, values))
}

// Update picks the rows whose compared columns differ when it runs, sets
// those columns to the declared values, and returns both numbers.
func (s *Session) Update(ctx context.Context, req plan.DiffRequest) (_ apply.Count, err error) {
	defer s.explainWait(ctx, &err)
	lt, err := s.loadedFor(req)
	if err != nil || lt.updates == 0 || !req.Updates {
		return apply.Count{}, err
	}
	picked := s.nextTemp()
	pick := batchStatement{what: "pick the rows to update in table " + lt.meta.name.String(), sql: lt.c.pickUpdatesSQL(picked)}
	return s.write(ctx, lt, "update", []batchStatement{pick}, lt.c.updateSQL(picked))
}

// Delete picks the rows that the declaration lacks, removes them, and
// returns both numbers. The first call checks that the role may delete from
// every loaded table that has rows to delete, before the first row is
// deleted.
func (s *Session) Delete(ctx context.Context, req plan.DiffRequest) (_ apply.Count, err error) {
	defer s.explainWait(ctx, &err)
	lt, err := s.loadedFor(req)
	if err != nil || lt.deletes == 0 || !req.Deletes {
		return apply.Count{}, err
	}
	if !s.deletesChecked {
		if err := s.checkDeletes(ctx); err != nil {
			return apply.Count{}, err
		}
		s.deletesChecked = true
	}
	if s.deleted == nil {
		s.deleted = make(map[declaration.TableName]int)
	}
	s.deleted[lt.meta.name] = len(s.deleted)
	picked := s.nextTemp()
	pick := batchStatement{what: "pick the rows to delete from table " + lt.meta.name.String(), sql: lt.c.pickDeletesSQL(picked)}
	return s.write(ctx, lt, "delete from", []batchStatement{pick}, lt.c.deleteSQL(picked))
}

// checkDeletes returns an error when the role may not delete from a loaded
// table that has rows to delete, or when Effects did not compute the effect
// of the deletions. It looks at every such table, so that the error comes
// before the first row is deleted. It then reads the counters of the rows
// that the transaction deleted and updated so far, which CheckEffect
// compares with the counters after the deletions.
func (s *Session) checkDeletes(ctx context.Context) error {
	names := sortedNames(s.loaded)
	for _, name := range names {
		if lt := s.loaded[name]; lt.deletes > 0 && !lt.meta.deletable {
			return fmt.Errorf("an apply needs DELETE on table %s, and the role %q lacks it: grant the role DELETE on the table, "+
				"or apply without deleting rows", name, s.role)
		}
	}
	if s.effect == "" {
		return errors.New("the effect of the deletions is not known: compute it with Effects before the first deletion")
	}
	counts, err := s.writtenRows(ctx, true)
	if err != nil {
		return err
	}
	s.writtenBefore = counts
	return nil
}

// sortedNames returns the names of the loaded tables, sorted by schema and
// then by name.
func sortedNames(loaded map[declaration.TableName]*loadedTable) []declaration.TableName {
	names := make([]declaration.TableName, 0, len(loaded))
	for name := range loaded {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b declaration.TableName) int {
		return cmp.Or(cmp.Compare(a.Schema, b.Schema), cmp.Compare(a.Name, b.Name))
	})
	return names
}

// Commit makes the changes of the apply lasting.
//
// Once the commit has started, no cancel request leaves kortopi, also when
// ctx is done: the commit runs on the server to its end. The second
// interrupt (Options.GiveUp) ends the wait for its answer, and so does a
// connection whose keepalive finds the server gone; the outcome is then not
// known (ADR-0043).
func (s *Session) Commit(ctx context.Context) (err error) {
	switch {
	case !s.apply:
		return errNotApply
	case s.closed || s.committed:
		return errors.New("the session has ended: there is nothing to commit")
	}
	if s.guard != nil {
		s.guard.noCancel.Store(true)
		s.guard.committing.Store(true)
	}
	s.commitSent = true
	// A deferred trigger or constraint can wait for a lock at the commit.
	defer s.explainWait(ctx, &err)
	// The transaction commits with commitSQL, which sets the settings of
	// the session first: the deferred constraints and triggers of the
	// writes run with them, as the writes do (ADR-0037).
	if err := s.tx.Commit(ctx); err != nil {
		var pgErr *pgconn.PgError
		if s.gaveUp() && !errors.As(err, &pgErr) && !errors.Is(err, pgx.ErrTxCommitRollback) {
			err = errGaveUp
		}
		// A deferred foreign key that the commit refused ended the
		// transaction.
		return s.referencedChange(ctx, commitError(err), true)
	}
	s.committed = true
	return nil
}

// inFailedTransaction is the SQLSTATE of PostgreSQL for a statement in a
// transaction that has failed, which ignores every statement until its end.
const inFailedTransaction = "25P02"

// commitError turns the error of COMMIT into the error of Commit. An error
// of PostgreSQL that rejects the commit, such as a deferred foreign key or a
// serialization failure, leaves the database as it was. Any other error
// means that no answer came: the connection broke, a timeout passed, or the
// context ended while kortopi waited, and the commit may have been made or
// not. A FATAL error is such a case too: the server ended the session, and
// its message does not say whether the commit came first.
//
// A transaction that had failed before the commit is rolled back. COMMIT
// alone gets the answer ROLLBACK then; the statement that sets the settings
// of the session before COMMIT (commitSQL) gets the error of a failed
// transaction instead, and COMMIT does not run.
func commitError(err error) error {
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrTxCommitRollback) || errors.As(err, &pgErr) && pgErr.Code == inFailedTransaction:
		// PostgreSQL answered with ROLLBACK: the transaction had failed.
		return fmt.Errorf("commit the apply: PostgreSQL rolled the transaction back, so nothing was changed: %w", err)
	case errors.As(err, &pgErr) && pgErr.SeverityUnlocalized != "FATAL" && pgErr.SeverityUnlocalized != "PANIC":
		return &writeError{statement: "commit", err: pgErr, advice: adviceFor(pgErr, "commit", declaration.TableName{})}
	}
	return fmt.Errorf("commit the apply: %w (cause: %w)", apply.ErrUnknownOutcome, err)
}

// loadedFor returns the rows that Diff loaded for the table of req, in a
// session of an apply.
func (s *Session) loadedFor(req plan.DiffRequest) (*loadedTable, error) {
	if !s.apply {
		return nil, errNotApply
	}
	if s.closed || s.committed {
		return nil, errors.New("the session has ended: it writes nothing more")
	}
	if len(req.Pending) > 0 {
		return nil, fmt.Errorf("table %s: column %q does not exist yet: apply the schema first", req.Table.Name, req.Pending[0])
	}
	lt, ok := s.loaded[req.Table.Name]
	if !ok {
		return nil, fmt.Errorf("table %s: Diff has not loaded its declared rows", req.Table.Name)
	}
	return lt, nil
}

// matchKeyIndex reports whether index is the index of the match key of the
// table.
func (lt *loadedTable) matchKeyIndex(index string) bool {
	columns, ok := lt.meta.keyIndexes[index]
	if !ok || len(columns) != len(lt.c.key) {
		return false
	}
	for _, k := range lt.c.key {
		if !slices.Contains(columns, k.name) {
			return false
		}
	}
	return true
}

// write runs one statement of an apply, after the statements of prepare,
// the first of which picks its rows, and returns the number of rows that the
// pick took and the number that the statement changed, as PostgreSQL reports
// them: the rows of the statement itself, without those of the triggers and
// the actions of foreign keys that it fires. The statement runs with the
// settings of the session, and the others with the pinned settings
// (execWrite).
//
// Before the first write, it reads the tables that the foreign keys of the
// loaded tables reference, for the error of a write that a foreign key
// refuses after another session changed such a table (referencedChange).
func (s *Session) write(ctx context.Context, lt *loadedTable, verb string, prepare []batchStatement, sql string) (apply.Count, error) {
	if err := s.readReferences(ctx); err != nil {
		return apply.Count{}, err
	}
	pick, wrote, failed, isWrite, err := s.execWrite(ctx, prepare, batchStatement{what: verb + " table " + lt.meta.name.String(), sql: sql})
	if err != nil {
		return apply.Count{}, s.referencedChange(ctx, lt.writeFailure(failed, isWrite, verb, err), false)
	}
	return apply.Count{Picked: int(pick.RowsAffected()), Wrote: int(wrote.RowsAffected())}, nil
}

// writeFailure returns the error of a statement of the batch of a write
// that failed, which failed names. An error of PostgreSQL keeps its message,
// detail, hint, and constraint, and gets the advice of its kind, whichever
// statement of the batch it comes from (ADR-0026); a violation of the index
// of the match key in the write itself means that another transaction
// added a row with the key after the apply read the table.
func (lt *loadedTable) writeFailure(failed string, isWrite bool, verb string, err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return fmt.Errorf("%s: %w", failed, err)
	}
	e := &writeError{statement: failed, err: pgErr, advice: lt.advice(pgErr, verb), refers: refersToMissing(pgErr, verb, lt.meta.name)}
	if isWrite && pgErr.Code == uniqueViolation && lt.matchKeyIndex(pgErr.ConstraintName) {
		e.conflict = true
		e.advice = keyConflictAdvice(verb, lt.meta.name)
	}
	return e
}

// advice says what to do about the error of PostgreSQL in the statement verb
// on the table, as adviceFor does, with what the table tells about the
// cause.
func (lt *loadedTable) advice(err *pgconn.PgError, verb string) string {
	switch {
	case err.Code == notNullViolation && err.ColumnName == "" && err.DataTypeName != "":
		return lt.domainNullAdvice(err, verb)
	case err.Code == foreignKeyViolation && verb == "delete from" && len(lt.deleteKeys) > 0:
		return lt.stillReferencedAdvice()
	case err.Code == checkViolation && verb == "insert into" && len(lt.c.onInsert) > 0:
		// The constraint may check a column that on_insert sets.
		return fmt.Sprintf("a row to insert breaks a CHECK constraint of the table with a declared value or a value of on_insert of [tables.%s] in %s: "+
			"change the value", strconv.Quote(lt.meta.name.String()), lt.settingsFile)
	}
	return adviceFor(err, verb, lt.meta.name)
}

// stillReferencedAdvice says what to do about a deletion that a foreign key
// refuses. PostgreSQL names the row that is still referenced by the columns
// that the key references, such as a generated ID, and the plan names the
// rows to delete by the match key, so the advice names those: the row is one
// of them, or a row that the deletion of one deletes in turn.
func (lt *loadedTable) stillReferencedAdvice() string {
	table := lt.meta.name
	if lt.deletes == 1 {
		key := lt.deleteKeys[0]
		return fmt.Sprintf("the row is still referenced by other rows: it is %s, the row to delete of table %s, "+
			"or a row that the deletion deletes with it, through ON DELETE CASCADE or a trigger: "+
			"change or remove the rows that reference it first, or keep %s in the declaration", key, table, key)
	}
	keys := slices.Clone(lt.deleteKeys)
	if more := lt.deletes - len(keys); more > 0 {
		keys = append(keys, strconv.Itoa(more)+" more")
	}
	return fmt.Sprintf("the row is still referenced by other rows: it is one of the %d rows to delete of table %s, %s, "+
		"or a row that the deletion deletes with them, through ON DELETE CASCADE or a trigger: "+
		"change or remove the rows that reference it first, or keep the row to delete in the declaration", lt.deletes, table, joinAnd(keys))
}

// checkViolation is the SQLSTATE of PostgreSQL for a row that breaks a CHECK
// constraint.
const checkViolation = "23514"

// notNullViolation is the SQLSTATE of PostgreSQL for NULL in a column that
// is NOT NULL, or in a value of a domain that is NOT NULL.
const notNullViolation = "23502"

// domainNullAdvice says what to do about NULL in a value of a domain that is
// NOT NULL. PostgreSQL names the domain, not the column, so the advice names
// the columns of the table that have the domain. A column of a domain over
// the domain has none of them.
func (lt *loadedTable) domainNullAdvice(err *pgconn.PgError, verb string) string {
	domain := quoteIdent(err.SchemaName) + "." + quoteIdent(err.DataTypeName)
	var columns []string
	for _, c := range lt.meta.columns {
		if c.typeName == domain {
			columns = append(columns, strconv.Quote(c.name))
		}
	}
	table := lt.meta.name
	var which, it string
	switch len(columns) {
	case 0:
		which, it = fmt.Sprintf("a column of table %s has this domain, or a domain over it", table), "it"
	case 1:
		which, it = fmt.Sprintf("column %s of table %s has this domain", columns[0], table), "it"
	default:
		which, it = fmt.Sprintf("columns %s of table %s have this domain", joinAnd(columns), table), "one of them"
	}
	holds := fmt.Sprintf("%s, and a row that the %s writes holds NULL in %s: ", which, verbNoun(verb), it)
	if verb != "insert into" {
		// An update writes the declared values alone.
		return holds + "declare a value of the column in every row"
	}
	declare := "declare the column with a value in every row"
	if len(columns) > 1 {
		declare = "declare each of them with a value in every row"
	}
	return holds + declare + fmt.Sprintf(", give it a value in on_insert of [tables.%s] in %s, or give it a default in the schema",
		strconv.Quote(table.String()), lt.settingsFile)
}

// joinAnd joins items with commas and a last "and": "a", "a and b", or
// "a, b, and c".
func joinAnd(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	}
	return strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
}

// writeError is an error of PostgreSQL in a statement of an apply. It keeps
// the message, detail, hint, and constraint of PostgreSQL, and adds what to
// do for the common cases.
type writeError struct {
	statement string
	err       *pgconn.PgError
	advice    string
	// conflict is true for an error that another transaction caused, as
	// for a serialization failure.
	conflict bool
	// refers is true for a foreign key that refuses a row that the write
	// gives a reference (refersToMissing).
	refers bool
}

// refersToMissing reports whether err is a foreign key that refuses a row
// that the write verb on table writes, for a reference that finds no row,
// rather than a row that the write deletes or changes while other rows
// reference it. The table of the error is the referencing table.
func refersToMissing(err *pgconn.PgError, verb string, table declaration.TableName) bool {
	return err.Code == foreignKeyViolation && (verb == "insert into" || verb == "update" && err.TableName == table.Name)
}

// Error returns the statement, what PostgreSQL said, and the advice, on one
// line: a detail or a hint that PostgreSQL writes on several lines, as the
// detail of a deadlock names each process on a line of its own, has its
// lines joined with spaces.
func (e *writeError) Error() string {
	var b strings.Builder
	b.WriteString(e.statement + ": " + e.err.Message)
	if e.err.Detail != "" {
		b.WriteString(" (detail: " + oneLine(e.err.Detail) + ")")
	}
	if e.err.Hint != "" {
		b.WriteString(" (hint: " + oneLine(e.err.Hint) + ")")
	}
	if e.err.ConstraintName != "" {
		b.WriteString(" (constraint: " + e.err.ConstraintName + ")")
	}
	if e.advice != "" {
		b.WriteString(": " + e.advice)
	}
	return b.String()
}

// lineBreaks replaces each line break of a text with a space.
var lineBreaks = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ")

// oneLine returns s with each of its line breaks replaced by a space.
func oneLine(s string) string {
	return lineBreaks.Replace(s)
}

// Unwrap returns the error of PostgreSQL, and ErrConflict for a
// serialization failure or a deadlock.
func (e *writeError) Unwrap() []error {
	if e.conflict || conflict(e.err) {
		return []error{e.err, ErrConflict}
	}
	return []error{e.err}
}

// conflict reports whether err is a serialization failure or a deadlock.
func conflict(err *pgconn.PgError) bool {
	return err.Code == "40001" || err.Code == deadlockDetected
}

// deadlockDetected is the SQLSTATE of PostgreSQL for a deadlock.
const deadlockDetected = "40P01"

// refersAdvice says what to do about a reference that foreign key ref
// refused in the write of we, when kortopi can tell more than adviceFor: the
// key is MATCH FULL, which refuses NULL in some of its columns and not in
// all, or the key references columns that the declaration of the referenced
// table does not hold, such as an ID that the database generates, so that a
// declared reference can hold the value of another database. Otherwise it
// returns "".
func (s *Session) refersAdvice(we *writeError, ref readTable) string {
	if !we.refers {
		return ""
	}
	key := strconv.Quote(we.err.ConstraintName)
	if ref.matchFull {
		return fmt.Sprintf("a row refers to a row that does not exist, or holds NULL in some of the columns of foreign key %s but not in all of them, "+
			"which MATCH FULL does not allow: declare the referenced row too, correct the reference, "+
			"or give the row a value in every column of the key, or NULL in each", key)
	}
	lt, ok := s.loaded[ref.name]
	if !ok {
		return ""
	}
	var undeclared []string
	for _, name := range ref.columns {
		if !slices.ContainsFunc(slices.Concat(lt.c.key, lt.c.compare), func(c column) bool { return c.name == name }) {
			undeclared = append(undeclared, strconv.Quote(name))
		}
	}
	if len(undeclared) == 0 {
		return ""
	}
	columns := "its column " + undeclared[0]
	if len(undeclared) > 1 {
		columns = "its columns " + joinAnd(undeclared)
	}
	return fmt.Sprintf("a row refers to a row that does not exist: table %s, which foreign key %s references, is declared, but not %s, "+
		"which the key references, so the declaration does not decide the values that a reference finds, and they can differ between databases: "+
		"declare %s for table %s too, with the values that the references hold, "+
		"make the key reference the match key of table %s, which the declaration holds, or correct the reference",
		ref.name, key, columns, strings.TrimPrefix(columns, "its "), ref.name, ref.name)
}

// deferredForeignKey says what a foreign key that fails when its deferred
// check runs found.
const deferredForeignKey = "a row refers to a row that does not exist, or a deleted row is still referenced"

// checkDeferredVerb is the verb of adviceFor for the check of the deferred
// constraints before the first move of a sequence (checkDeferred).
const checkDeferredVerb = "check the deferred constraints"

// adviceFor says what to do about the error of PostgreSQL in the statement
// verb on table, for the common cases.
func adviceFor(err *pgconn.PgError, verb string, table declaration.TableName) string {
	switch err.Code {
	case "40001":
		return ErrConflict.Error()
	case deadlockDetected:
		return deadlockAdvice
	case foreignKeyViolation:
		// The table of the error is the referencing table: for a row to
		// delete, or for an update of a referenced value, it is another table.
		switch verb {
		case "commit":
			return "a deferred foreign key failed at the commit: " + deferredForeignKey
		case checkDeferredVerb:
			return "a deferred foreign key failed before the moves of the sequences, as it would at the commit: " + deferredForeignKey
		}
		if verb == "delete from" || (verb == "update" && err.TableName != table.Name) {
			return "the row is still referenced by other rows: change or remove those rows first, or keep the row in the declaration"
		}
		return "a row refers to a row that does not exist: declare the referenced row too, or correct the reference"
	case uniqueViolation:
		return uniqueAdvice(verb)
	case exclusionViolation:
		return exclusionAdvice(verb)
	case checkViolation:
		return "a declared value breaks a CHECK constraint of the table: change the value"
	case notNullViolation:
		return fmt.Sprintf("column %q gets no value: declare the column, or give it a default", err.ColumnName)
	case "42501":
		return "the role lacks a privilege that the statement needs: grant it to the role"
	}
	return ""
}

// uniqueAdvice says where the other row of a violation of a unique key other
// than the match key may come from, in the statement verb, and what to do.
// An apply inserts the rows of a table before it updates them, and deletes
// last. PostgreSQL checks a unique key that is not DEFERRABLE as each row is
// written, so two rows of an update cannot swap its values, and one that is
// DEFERRABLE at the end of the statement, or at the commit when it is
// deferred.
func uniqueAdvice(verb string) string {
	switch verb {
	case "insert into":
		return "another row already holds the value of a unique key other than the match key: " + otherRowOfInsert +
			"change the declared value, match the rows by that key, or change or delete that row in an earlier apply " +
			"(declare its new value, or remove it from the declaration and apply with --allow-delete), and then declare the new row"
	case "update":
		return "another row already holds the value of a unique key other than the match key: " +
			"PostgreSQL checks a unique key that is not DEFERRABLE for each row as the update writes it, " +
			"so declared rows that swap their values of the key, or pass them on, fail although the result would be unique: " +
			"make the key DEFERRABLE, which PostgreSQL then checks at the end of the statement, " +
			"or change the rows in two applies, the first of which gives them values that no row holds; " + otherRowOfUpdate +
			"change the declared value, delete that row in an earlier apply (remove it from the declaration and apply with --allow-delete), " +
			"or match the rows by that key"
	}
	return "two rows hold the same value of a unique key that is deferred to the commit, after the writes of the apply: " +
		"change the declared value, or the row of the database that holds it"
}

// exclusionAdvice says where the other row of a violation of an exclusion
// constraint may come from, in the statement verb, and what to do. PostgreSQL
// checks an exclusion constraint as it checks a unique key.
func exclusionAdvice(verb string) string {
	switch verb {
	case "insert into":
		return "another row already holds values that conflict with the row under the exclusion constraint: " + otherRowOfInsert +
			"change the declared values, or change or delete that row in an earlier apply " +
			"(declare its new values, or remove it from the declaration and apply with --allow-delete), and then declare the new row"
	case "update":
		return "another row already holds values that conflict with the row under the exclusion constraint: " +
			"PostgreSQL checks an exclusion constraint that is not DEFERRABLE for each row as the update writes it, " +
			"so declared rows that swap their values, or pass them on, fail although the result would not conflict: " +
			"make the constraint DEFERRABLE, which PostgreSQL then checks at the end of the statement, " +
			"or change the rows in two applies, the first of which gives them values that conflict with no row; " + otherRowOfUpdate +
			"change the declared values, or delete that row in an earlier apply (remove it from the declaration and apply with --allow-delete)"
	}
	return "two rows conflict under an exclusion constraint that is deferred to the commit, after the writes of the apply: " +
		"change the declared values, or the row of the database that conflicts with them"
}

// otherRowOfInsert says which rows can hold the value that an insert writes,
// for uniqueAdvice and exclusionAdvice.
const otherRowOfInsert = "the row may be one that this apply updates or deletes later, since an apply inserts before it updates and deletes, " +
	"one that it leaves in place without --allow-delete, or another declared row: "

// otherRowOfUpdate says which rows other than the declared rows of the update
// can hold the value that it writes.
const otherRowOfUpdate = "otherwise the row may be one that this apply deletes later, or one that it leaves in place without --allow-delete: "

// checkWrites returns an error when the role may not insert into or update
// the columns that the plan of the table needs to write: the declared
// columns, and the columns of on_insert, which an insert writes too.
func (s *Session) checkWrites(lt *loadedTable, table declaration.Table) error {
	if lt.inserts > 0 {
		names := make([]string, 0, len(lt.c.key)+len(lt.c.compare)+len(lt.c.onInsert))
		for _, col := range slices.Concat(lt.c.key, lt.c.compare) {
			names = append(names, col.name)
		}
		for _, col := range lt.c.onInsert {
			names = append(names, col.name)
		}
		for _, name := range names {
			if m, _ := lt.meta.column(name); !m.insertable {
				return fmt.Errorf("an apply needs INSERT on table %s, and the role %q may not insert into its column %q: "+
					"grant the role INSERT on the table", table.Name, s.role, name)
			}
		}
	}
	if lt.updates > 0 {
		for _, col := range lt.c.compare {
			if m, _ := lt.meta.column(col.name); !m.updatable {
				return fmt.Errorf("an apply needs UPDATE on table %s, and the role %q may not update its column %q: "+
					"grant the role UPDATE on the table", table.Name, s.role, col.name)
			}
		}
	}
	return nil
}

// onDeleteActions are the actions of a foreign key, pg_constraint.confdeltype,
// as SQL writes them.
var onDeleteActions = map[string]string{
	"a": "NO ACTION",
	"r": "RESTRICT",
	"c": "CASCADE",
	"n": "SET NULL",
	"d": "SET DEFAULT",
}
