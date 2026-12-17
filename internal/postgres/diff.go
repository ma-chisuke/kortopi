package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// errExport is the error of a comparison on a session of an export, which
// only reads and has no temporary tables.
var errExport = errors.New("the session is for an export, which only reads: open a session for a plan to compare rows")

// maxDuplicates is the number of repeated keys that an error lists.
const maxDuplicates = 10

// maxFlaggedRows is the number of rows that an error about the values of a
// column lists, such as NULL in a NOT NULL column.
const maxFlaggedRows = 5

// Diff loads the declared rows of an existing table into a temporary table
// and compares them with the stored rows, in SQL (ADR-0009). It returns the
// rows to insert, and, when req allows them, the rows to update and to
// delete, each sorted by the match key in the order of the key's types.
// Values are text as PostgreSQL prints them.
//
// After the first read of the table, Diff checks that the table is the one
// that the snapshot shows (ADR-0047): another session can have rewritten or
// truncated it after the snapshot, which would make it look empty.
//
// The work of one table runs inside a savepoint, so that an error leaves the
// session usable. The savepoint is released, and the declared rows stay
// loaded until the session ends: Effects reads them for every table, and in
// an apply, Insert, Update, and Delete write from them, and DiffAgain
// compares them again before the commit.
//
// What the rows to delete do to other rows through foreign keys, Effects
// computes once every table is compared (ADR-0039).
func (s *Session) Diff(ctx context.Context, req plan.DiffRequest) (_ plan.TableDiff, err error) {
	defer s.explainWait(ctx, &err)
	if s.export {
		return plan.TableDiff{}, errExport
	}
	table := req.Table
	meta, err := s.table(ctx, table.Name)
	if err != nil {
		return plan.TableDiff{}, err
	}
	if !meta.exists {
		return plan.TableDiff{}, fmt.Errorf("table %s does not exist: %s compares the rows of existing tables only", table.Name, s.needs())
	}
	columns, c, err := s.prepare(meta, req)
	if err != nil {
		return plan.TableDiff{}, err
	}
	if err := s.checkTemporary(ctx); err != nil {
		return plan.TableDiff{}, err
	}

	if err := s.checkReading(meta, table.Name, table.Columns); err != nil {
		return plan.TableDiff{}, err
	}

	var diff plan.TableDiff
	// The declared rows stay loaded until the session ends, also in a plan:
	// Effects reads the declared rows of every table (ADR-0039), and an apply
	// writes from them.
	err = s.savepoint(ctx, true, func(tx pgx.Tx) error {
		// The words for relative times are checked before the typed load
		// turns them into dates.
		if err := s.checkRelativeTimes(ctx, tx, table, c, dateTimeColumns(meta, table)); err != nil {
			return err
		}
		if err := s.create(ctx, tx, table, createTableAs, createDeclaredSQL(c.declared, table.Name, columns)); err != nil {
			return err
		}
		if _, err := s.load(ctx, tx, table, c.declared); err != nil {
			return err
		}
		// Statistics let the planner choose the joins for a large table.
		if _, err := tx.Exec(ctx, "ANALYZE "+c.declared); err != nil {
			return fmt.Errorf("analyze the declared rows of table %s: %w", table.Name, err)
		}
		if err := s.checkKeys(ctx, tx, table, c, splitColumns(meta, c)); err != nil {
			return err
		}
		if err := s.checkNotNull(ctx, tx, table, c, req.Updates); err != nil {
			return err
		}
		if diff, err = compareRows(ctx, tx, table.Name, c, req.Updates, req.Deletes); err != nil || req.Deletes {
			return err
		}
		diff.Undeclared, diff.Uncounted, err = s.countUndeclared(ctx, tx, table.Name, c)
		return err
	})
	err = s.explainMissingType(ctx, meta, table.Columns, err)
	// The first read of the rows of the table took a lock that keeps out a
	// change that gives it new storage or replaces it until the transaction
	// ends, so the check sees every such change (ADR-0047). A read that
	// failed may have failed because of such a change too, such as a type
	// that a rewrite changed, and the error then says both.
	if err := s.checkAfter(ctx, err, []readTable{{oid: meta.oid, name: table.Name}}); err != nil {
		return plan.TableDiff{}, err
	}
	lt := &loadedTable{
		meta: meta, c: c, inserts: len(diff.Inserts), updates: len(diff.Updates), deletes: len(diff.Deletes),
		updating: req.Updates, sync: req.Deletes, undeclared: diff.Undeclared > 0 || diff.Uncounted != "", settingsFile: filepath.Join(s.dir, config.FileName),
		deleteKeys: firstKeys(c.key, diff.Deletes),
	}
	if s.apply {
		if err := s.checkWrites(lt, table); err != nil {
			return plan.TableDiff{}, err
		}
	}
	s.loaded[table.Name] = lt
	return diff, nil
}

// missingType matches the message of PostgreSQL for a type that does not
// exist, with its name, when the name has no schema. The message is that of
// a server whose messages are in English.
var missingType = regexp.MustCompile(`^type "([^".]+)" does not exist$`)

// explainMissingType returns err, the error of the load of a table, with the
// hint that names the schemas that have the type when err is a cast of a SQL
// file to a type without its schema, and another schema has a type of that
// name: the session reads the files with the search path set to pg_catalog
// (ADR-0023), so such a cast names no type. When one of those types is the
// type of a declared column, which the cast most likely writes, the hint
// suggests it; otherwise it names the schemas, and picks none. The savepoint
// of the load has been rolled back, so the session can read the catalogs. It
// returns err as it is when it finds no such type, or cannot read them.
func (s *Session) explainMissingType(ctx context.Context, meta *tableMeta, declared []string, err error) error {
	var le *LoadError
	if !errors.As(err, &le) || le.Err.Code != undefinedObject {
		return err
	}
	m := missingType.FindStringSubmatch(le.Err.Message)
	if m == nil {
		return err
	}
	rows, qerr := s.tx.Query(ctx, `SELECT n.nspname::pg_catalog.text, pg_catalog.quote_ident(n.nspname) || '.' || pg_catalog.quote_ident(t.typname)
		FROM pg_catalog.pg_type AS t
		JOIN pg_catalog.pg_namespace AS n ON n.oid = t.typnamespace
		WHERE t.typname = $1 AND n.nspname <> 'pg_catalog'
		ORDER BY n.nspname COLLATE pg_catalog."C"`, m[1])
	if qerr != nil {
		return err
	}
	defer rows.Close()
	var schemas, names []string
	// The types of that name that a declared column of the table has, as SQL
	// names them, and the columns: the cast is most likely of such a column.
	var types, columns []string
	for rows.Next() {
		var schema, name string
		if rows.Scan(&schema, &name) != nil {
			return err
		}
		schemas, names = append(schemas, strconv.Quote(schema)), append(names, name)
		for _, c := range meta.columns {
			if c.typeName == quoteIdent(schema)+"."+quoteIdent(m[1]) && slices.Contains(declared, c.name) {
				types, columns = append(types, name), append(columns, strconv.Quote(c.name))
			}
		}
	}
	if rows.Err() != nil || len(schemas) == 0 {
		return err
	}
	where := "schema " + schemas[0] + " has"
	if len(schemas) > 1 {
		where = "schemas " + joinAnd(schemas) + " have"
	}
	advice := "write the cast with the schema of the type"
	switch {
	case len(slices.Compact(slices.Clone(types))) == 1:
		// The type of the column that the cast most likely means.
		of := "the type of column " + joinAnd(columns)
		if len(schemas) > 1 {
			of = "of which " + types[0] + " is the type of column " + joinAnd(columns)
		} else if len(columns) > 1 {
			of = "the type of columns " + joinAnd(columns)
		}
		where += " a type of that name, " + of
		advice = "write the cast as ::" + types[0]
	case len(schemas) == 1:
		where += " a type of that name"
		advice += ", as in ::" + names[0]
	default:
		where += " a type of that name"
		advice += " that the value means"
	}
	le.hint = fmt.Sprintf("kortopi reads a SQL file with the search path set to pg_catalog, so a cast to a type of another schema names its schema, "+
		"and %s: %s, or remove the cast", where, advice)
	return err
}

// compareRows compares the declared rows in the temporary table of c with
// the stored rows of table, and returns the rows to insert, and the rows to
// update and to delete when updates and deletes say so. It is the comparison
// of a plan, which Diff runs once the rows are loaded and checked, and
// DiffAgain runs again after the writes of an apply (ADR-0042).
func compareRows(ctx context.Context, tx pgx.Tx, table declaration.TableName, c *comparison, updates, deletes bool) (plan.TableDiff, error) {
	var diff plan.TableDiff
	var err error
	if diff.Inserts, err = queryRows(ctx, tx, c.insertsSQL(), len(c.key), len(c.compare)); err != nil {
		return plan.TableDiff{}, fmt.Errorf("find the rows to insert into table %s: %w", table, err)
	}
	if updates && len(c.compare) > 0 {
		if diff.Updates, err = queryUpdates(ctx, tx, c); err != nil {
			return plan.TableDiff{}, fmt.Errorf("find the rows to update in table %s: %w", table, err)
		}
	}
	if deletes {
		if diff.Deletes, err = queryRows(ctx, tx, c.deletesSQL(), len(c.key), 0); err != nil {
			return plan.TableDiff{}, fmt.Errorf("find the rows to delete from table %s: %w", table, err)
		}
	}
	return diff, nil
}

// countUndeclared counts, for a table whose mode deletes no row, the stored
// rows of table that no declared row matches (ADR-0046), in a savepoint of
// its own. The count reads the key of every stored row, so it can take
// longer than the rest of the comparison, and it must not turn a plan that
// would succeed into a failure: when PostgreSQL ends it with an error, such
// as a statement_timeout, countUndeclared rolls back to the savepoint and
// returns why it did not count, and the plan goes on. err is an interrupt,
// a connection that broke, or an error that ended the session, which stop
// the run as before. The comparison before the commit of an apply does not
// count (ADR-0042).
func (s *Session) countUndeclared(ctx context.Context, tx pgx.Tx, table declaration.TableName, c *comparison) (n int, uncounted string, err error) {
	what := "count the stored rows of table " + table.String() + " that the declaration lacks"
	sp, err := tx.Begin(ctx)
	if err != nil {
		return 0, "", fmt.Errorf("%s: %w", what, err)
	}
	var count int64
	err = func() error {
		if s.beforeCount != nil {
			if err := s.beforeCount(ctx, sp); err != nil {
				return err
			}
		}
		return sp.QueryRow(ctx, c.undeclaredSQL()).Scan(&count)
	}()
	if err == nil {
		if err := sp.Commit(ctx); err != nil {
			return 0, "", fmt.Errorf("%s: %w", what, err)
		}
		return int(count), "", nil
	}
	var pgErr *pgconn.PgError
	if ctx.Err() != nil || !errors.As(err, &pgErr) || fatal(pgErr) {
		return 0, "", fmt.Errorf("%s: %w", what, err)
	}
	if rbErr := sp.Rollback(ctx); rbErr != nil {
		return 0, "", fmt.Errorf("%s: %w", what, rolledBack(err, rbErr))
	}
	return 0, s.uncounted(pgErr), nil
}

// uncounted says why PostgreSQL ended the count of countUndeclared, with
// what the user can do for a statement that took too long or waited too
// long for a lock.
func (s *Session) uncounted(err *pgconn.PgError) string {
	why := "PostgreSQL ended the count: " + err.Error()
	switch err.Code {
	case queryCanceled:
		why += ": statement_timeout of the session, or another session, cancelled it: allow the session more time to count them"
	case lockNotAvailable:
		why += ": another session held a lock that the count needed longer than " + s.lockLimit() + " allows: plan again once the lock is gone" + s.moreTime()
	}
	return why
}

// DiffAgain compares the declared rows that Diff loaded for the table of req
// with the rows of the table again, after the writes of an apply and before
// its commit (ADR-0042), and returns what still differs. It runs the
// comparison of Diff, with the kinds of change that Diff computed for the
// table, on the temporary table that Diff loaded: in the transaction of the
// apply, which sees its writes, and in the pinned settings, which every
// write sets again after it (ADR-0037). It reads the declared columns, as
// Diff does, and changes no row.
func (s *Session) DiffAgain(ctx context.Context, req plan.DiffRequest) (_ plan.TableDiff, err error) {
	defer s.explainRead(ctx, &err)
	lt, err := s.loadedFor(req)
	if err != nil {
		return plan.TableDiff{}, err
	}
	diff, err := compareRows(ctx, s.tx, req.Table.Name, lt.c, lt.updating, lt.sync)
	if err != nil {
		return plan.TableDiff{}, fmt.Errorf("the check before the commit, which compares table %s again, failed, so the apply stops, and nothing was changed: %w", req.Table.Name, err)
	}
	return diff, nil
}

// prepare checks req against what the catalogs say about the table, and
// returns the columns of the temporary table and the comparison. A declared
// column that the table has takes the type of the real column; any other
// declared column, a pending column, is text.
func (s *Session) prepare(meta *tableMeta, req plan.DiffRequest) ([]tempColumn, *comparison, error) {
	table := req.Table
	if len(req.Key) == 0 {
		return nil, nil, fmt.Errorf("table %s: the request names no key column", table.Name)
	}
	if dup, ok := repeated(table.Columns); ok {
		return nil, nil, fmt.Errorf("%s: column %q is declared twice: declare each column once", table.Path(s.dir), dup)
	}
	columns := make([]tempColumn, len(table.Columns))
	for i, name := range table.Columns {
		_, typed := meta.column(name)
		columns[i] = tempColumn{name: name, typed: typed}
	}
	c := &comparison{stored: quoteTable(table.Name), table: quoteTable(table.Name), declared: s.nextTemp()}
	if !meta.partitioned {
		c.stored = "ONLY " + c.stored
	}
	for _, name := range req.Key {
		if col, ok := meta.column(name); ok && col.identityAlways {
			c.overriding = true
		}
	}
	var err error
	if c.key, err = requestColumns(meta, table, req.Key); err != nil {
		return nil, nil, err
	}
	for _, k := range c.key {
		col, _ := meta.column(k.name)
		switch {
		case k.eq.kind != compareOperator:
			return nil, nil, fmt.Errorf("table %s: the type of key column %q has no equality, so no row can be matched by it: choose another key",
				table.Name, k.name)
		case !col.ordered:
			return nil, nil, fmt.Errorf("table %s: the type of key column %q has no B-tree ordering, so a plan cannot sort the rows by it: choose another key",
				table.Name, k.name)
		}
	}
	if c.compare, err = requestColumns(meta, table, req.Compare); err != nil {
		return nil, nil, err
	}
	for i, col := range c.compare {
		// An interval compares by its months, its days, and its time, which
		// its text tells apart and its equality does not (ADR-0040). A key
		// column keeps the equality of its type, as the unique index of the
		// key does, and checkKeys stops a plan where the two disagree.
		if m, _ := meta.column(col.name); m.interval {
			c.compare[i].eq = textEquality
		}
	}
	if c.notNull, err = requestColumns(meta, table, req.NotNull); err != nil {
		return nil, nil, err
	}
	if c.onInsert, err = insertColumns(meta, table, req.OnInsert); err != nil {
		return nil, nil, err
	}
	for _, name := range req.Pending {
		if !slices.Contains(table.Columns, name) {
			return nil, nil, fmt.Errorf("table %s: pending column %q is not declared", table.Name, name)
		}
		if _, ok := meta.column(name); ok {
			return nil, nil, fmt.Errorf("table %s: pending column %q exists in the table", table.Name, name)
		}
	}
	return columns, c, nil
}

// checkPrivileges returns an error when the role of the session may not
// read the declared columns of the table: a plan reads them, in the
// statements that compare the rows.
func (s *Session) checkPrivileges(meta *tableMeta, table declaration.TableName, columns []string) error {
	if !meta.schemaUsage {
		// With a role for each schema, the role of one schema meets the
		// tables of another: --schema narrows a plan or an apply to the
		// schemas of the role. An export names its tables itself.
		other := "or leave the tables of the schema out of the export"
		if !s.export {
			other = fmt.Sprintf("or narrow the %s with --schema to the schemas that the role may use", s.work())
		}
		return fmt.Errorf("%s needs USAGE on schema %q and SELECT on table %s, and the role %q lacks USAGE on the schema: "+
			"grant the role USAGE on the schema and SELECT on the table, %s", s.needs(), table.Schema, table, s.role, other)
	}
	var denied []string
	declared := 0
	for _, name := range columns {
		if col, ok := meta.column(name); ok {
			declared++
			if !col.selectable {
				denied = append(denied, name)
			}
		}
	}
	switch {
	case len(denied) == 0:
		return nil
	case len(denied) == declared:
		return fmt.Errorf("%s needs SELECT on table %s, and the role %q lacks it: grant the role SELECT on the table",
			s.needs(), table, s.role)
	}
	return fmt.Errorf("%s needs SELECT on table %s, and the role %q may not read its column %q: grant the role SELECT on the table",
		s.needs(), table, s.role, denied[0])
}

// checkReading returns an error when the role of the session may not read
// columns of the table, or when row-level security would hide rows of the
// table from it.
func (s *Session) checkReading(meta *tableMeta, table declaration.TableName, columns []string) error {
	if err := s.checkPrivileges(meta, table, columns); err != nil {
		return err
	}
	if !meta.rowSecurity {
		return nil
	}
	what := "would take the others for missing rows"
	if s.export {
		what = "would leave the others out"
	}
	return fmt.Errorf("table %s has row-level security, so the role %q sees only the rows that its policies allow, "+
		"and %s %s: %s as a role with BYPASSRLS, "+
		"or as the owner of the table if the table does not force row-level security", table, s.role, s.needs(), what, s.work())
}

// dateTimeColumns returns the declared columns of table that the real table
// has with a type that involves a date or time type.
func dateTimeColumns(meta *tableMeta, table declaration.Table) []string {
	var names []string
	for _, name := range table.Columns {
		if col, ok := meta.column(name); ok && col.dateTime {
			names = append(names, name)
		}
	}
	return names
}

// requestColumns returns the columns that a request names, which must be
// declared columns that the table has.
func requestColumns(meta *tableMeta, table declaration.Table, names []string) ([]column, error) {
	columns := make([]column, len(names))
	for i, name := range names {
		col, ok := meta.column(name)
		if !ok {
			return nil, fmt.Errorf("table %s has no column %q", table.Name, name)
		}
		if !slices.Contains(table.Columns, name) {
			return nil, fmt.Errorf("table %s: column %q is not declared", table.Name, name)
		}
		columns[i] = column{name: name, eq: col.eq}
	}
	return columns, nil
}

// repeated returns a name that names holds twice.
func repeated(names []string) (string, bool) {
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if seen[name] {
			return name, true
		}
		seen[name] = true
	}
	return "", false
}

// CountRows returns the number of rows that the declaration of a table
// holds, for a table that the database does not have. A SQL declaration
// counts the rows of its INSERT statements. A CSV file is loaded into a
// temporary table of text columns, so PostgreSQL reads it as it would read
// the file of an existing table.
func (s *Session) CountRows(ctx context.Context, table declaration.Table) (_ int, err error) {
	defer s.explainWait(ctx, &err)
	if s.export {
		return 0, errExport
	}
	switch table.Format {
	case declaration.SQL:
		n := 0
		for _, ins := range table.Inserts {
			n += ins.Rows
		}
		return n, nil
	case declaration.CSV:
	default:
		return 0, fmt.Errorf("%s: unknown format %d of table %s", table.Path(s.dir), table.Format, table.Name)
	}
	if dup, ok := repeated(table.Columns); ok {
		return 0, fmt.Errorf("%s: column %q is declared twice: declare each column once", table.Path(s.dir), dup)
	}
	if err := s.checkTemporary(ctx); err != nil {
		return 0, err
	}
	var n int64
	err = s.savepoint(ctx, false, func(tx pgx.Tx) error {
		temp := s.nextTemp()
		if err := s.create(ctx, tx, table, createTable, createTextSQL(temp, table.Columns)); err != nil {
			return err
		}
		var err error
		n, err = s.load(ctx, tx, table, temp)
		return err
	})
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// nextTemp returns the name of a new temporary table.
func (s *Session) nextTemp() string {
	s.temps++
	return tempTable(s.temps)
}

// savepoint runs f inside a savepoint. It rolls back to the savepoint when f
// fails, or when keep is false. When keep is true and f succeeds, it
// releases the savepoint, so that what f did stays.
//
// It releases a savepoint that it rolls back to as well. ROLLBACK TO
// SAVEPOINT keeps the savepoint, and with it a level of subtransaction that
// every later statement of the transaction would run in, nested under the
// levels of the savepoints before it; PostgreSQL gives each such level that
// writes, or under which a write runs, an ID of its own, and caches 64 of
// them for a transaction. The savepoints are kortopi's own, named after a
// count of the session, rather than those of the driver, whose rollback
// does not release them.
//
// When f failed, and the connection closed during f or an interrupt
// cancelled ctx, the rollback is not sent, and the error of f alone says
// what happened: the error of the rollback is no second finding
// (rolledBack). When f failed in a DDL command of kortopi, after the
// rollback, the error names the event triggers that can have fired for the
// command (nameEventTriggers).
func (s *Session) savepoint(ctx context.Context, keep bool, f func(tx pgx.Tx) error) error {
	if s.closed || s.committed {
		return errors.New("the session has ended")
	}
	s.savepoints++
	name := "kortopi_" + strconv.Itoa(s.savepoints)
	if _, err := s.tx.Exec(ctx, "SAVEPOINT "+name); err != nil {
		return fmt.Errorf("start a savepoint: %w", err)
	}
	ferr := f(s.tx)
	if keep && ferr == nil {
		if _, err := s.tx.Exec(ctx, "RELEASE SAVEPOINT "+name); err != nil {
			return fmt.Errorf("release the savepoint: %w", err)
		}
		return nil
	}
	if _, err := s.tx.Exec(ctx, "ROLLBACK TO SAVEPOINT "+name+"; RELEASE SAVEPOINT "+name); err != nil {
		return rolledBack(ferr, fmt.Errorf("roll back to the savepoint: %w", err))
	}
	s.nameEventTriggers(ctx, ferr)
	return ferr
}

// rolledBack returns the error of a step, err, whose rollback to a savepoint
// failed with rbErr: err alone when err is not nil and the driver did not
// send the rollback, and both otherwise. The driver does not send it when
// the connection had closed during the step (notSent): the step, which lost
// the connection, says so (Session.lost). Nor does it when an interrupt had
// cancelled the context of the step (cancelledBefore): the run stops, the
// session sends nothing more under that context, and its close rolls the
// whole transaction back under a context of its own (ADR-0043), so the
// savepoint that stays leaves nothing behind. After a step that succeeded,
// rbErr alone is the error, whatever kept the rollback back, as it is, so
// that what it says of the rollback stays on its chain: the caller must not
// go on as if the rollback had run.
func rolledBack(err, rbErr error) error {
	switch {
	case err == nil:
		return rbErr
	case notSent(rbErr) || cancelledBefore(rbErr):
		return err
	}
	return errors.Join(err, rbErr)
}

// cancelledBefore reports whether err, the error of a statement, as the
// rollback to a savepoint, or of a step that wraps it, is the error with
// which the driver refuses a statement under a context that was cancelled
// before it, as an interrupt cancels the context of the run, under which
// every step of the run runs: the driver finds the context done as it takes
// the connection for a call, before it sends the messages of that call, and
// that error alone wraps context.Canceled with nothing between and says that
// it is safe to retry. The begin of a transaction that finds the context
// done gives such an error too (unsentError). The call that was not sent is
// the statement, or, for a query that the session prepares in a round trip
// of its own first, the execution after it: the preparation, which can take
// a lock on a table, may have run, and so may the statements of the step
// before the call. A statement that a cancel ended after the driver sent it
// fails with the error message of PostgreSQL, or with context.Canceled as
// it is, which says nothing of a retry. A context
// whose deadline passed is not one: it is a bound of kortopi, after which a
// run could go on, as in the transaction inside a savepoint whose rollback
// was not sent, and the error would say why its next statement fails. The
// test follows the chain of err alone, not the errors that err joins, which
// are of other statements.
func cancelledBefore(err error) bool {
	for ; err != nil; err = errors.Unwrap(err) {
		retry, ok := err.(interface{ SafeToRetry() bool })
		if ok && retry.SafeToRetry() && isCanceled(errors.Unwrap(err)) {
			return true
		}
	}
	return false
}

// isCanceled reports whether err is context.Canceled itself: not an error
// that wraps it, joins it, or says that it matches it, so that errors.Is
// compares err alone.
func isCanceled(err error) bool {
	_, wraps := err.(interface{ Unwrap() error })
	_, joins := err.(interface{ Unwrap() []error })
	_, matches := err.(interface{ Is(error) bool })
	return !wraps && !joins && !matches && errors.Is(err, context.Canceled)
}

// create runs the statement that creates the temporary table of table, a
// DDL command whose command tag is command, and returns its error as a
// ddlError.
//
// The statement names the columns of the table that the catalogs of the run
// show, which the run read in its snapshot, without a lock on the table. A
// column that another session dropped or renamed after the snapshot is gone
// from the newest catalogs, which the statement reads: it leaves the storage
// of the table as it is (ADR-0047), and the statement fails on the name
// (columnChange).
func (s *Session) create(ctx context.Context, tx pgx.Tx, table declaration.Table, command, sql string) error {
	if _, err := tx.Exec(ctx, sql); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "25006" {
			// read_only_sql_transaction: checkTemporary did not see it coming.
			return s.temporaryError("the transaction is read-only")
		}
		return &ddlError{command: command, err: s.columnChange(table.Name, fmt.Errorf("create the temporary table of table %s: %w", table.Name, err))}
	}
	return nil
}

// load loads the declared rows of table into the temporary table temp, and
// returns the number of rows.
func (s *Session) load(ctx context.Context, tx pgx.Tx, table declaration.Table, temp string) (int64, error) {
	switch table.Format {
	case declaration.CSV:
		return s.copyCSV(ctx, tx, table, temp)
	case declaration.SQL:
		return s.insertSQL(ctx, tx, table, temp)
	}
	return 0, fmt.Errorf("%s: unknown format %d of table %s", table.Path(s.dir), table.Format, table.Name)
}

// copyCSV streams the CSV file of table into temp with COPY.
func (s *Session) copyCSV(ctx context.Context, tx pgx.Tx, table declaration.Table, temp string) (int64, error) {
	s.stampCSV(table)
	f, err := declaration.OpenCSV(s.dir, table)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	var r io.Reader = f
	var guard *endMarkerGuard
	if s.major < endMarkerIsDataSince {
		guard = &endMarkerGuard{r: f, line: 1, recordStart: true}
		r = guard
	}
	tag, err := tx.Conn().PgConn().CopyFrom(ctx, r, copySQL(temp, table.Columns))
	if guard != nil && guard.found > 0 {
		return 0, fmt.Errorf("%s:%d: %w", table.Path(s.dir), guard.found, errEndMarker)
	}
	if err != nil {
		return 0, s.csvError(table, err)
	}
	return tag.RowsAffected(), nil
}

// insertSQL runs the INSERT statements of table against temp. Each
// statement runs alone through the extended protocol, which refuses more
// than one statement in a string.
func (s *Session) insertSQL(ctx context.Context, tx pgx.Tx, table declaration.Table, temp string) (int64, error) {
	var n int64
	for _, ins := range table.Inserts {
		sent, err := retarget(ins, temp)
		if err != nil {
			return 0, fmt.Errorf("%s:%d: %w", table.Path(s.dir), ins.Line, err)
		}
		res := tx.Conn().PgConn().ExecParams(ctx, sent, nil, nil, nil, nil).Read()
		if res.Err != nil {
			return 0, sqlError(table.Path(s.dir), ins, temp, res.Err)
		}
		n += res.CommandTag.RowsAffected()
	}
	return n, nil
}

// checkKeys returns an error when a declared row holds NULL in a key column,
// or when two declared rows hold the same key: such rows match no stored
// row, or the same one. For the key columns of splits, whose type holds an
// interval, it also returns an error when the equality of their type and
// their text disagree on a declared key (checkDeclaredSplits and
// checkStoredSplits).
func (s *Session) checkKeys(ctx context.Context, tx pgx.Tx, table declaration.Table, c *comparison, splits []column) error {
	names := make([]string, len(c.key))
	for i, k := range c.key {
		names[i] = k.name
	}
	keyNames := strings.Join(names, ", ")

	var nulls int64
	if err := tx.QueryRow(ctx, c.keyNullsSQL()).Scan(&nulls); err != nil {
		return fmt.Errorf("check the keys of the declared rows of table %s: %w", table.Name, err)
	}
	if nulls > 0 {
		return s.keyNullsError(table, c, nulls, keyNames)
	}
	// Keys that differ only by their text would look repeated below.
	if err := s.checkDeclaredSplits(ctx, tx, table, c, splits); err != nil {
		return err
	}

	rows, err := tx.Query(ctx, c.duplicatesSQL(maxDuplicates+1))
	if err != nil {
		return fmt.Errorf("check the keys of the declared rows of table %s: %w", table.Name, err)
	}
	defer rows.Close()
	var dups []string
	var dupTexts [][]string
	var dupCounts []int64
	for rows.Next() {
		values := make([]pgtype.Text, len(c.key))
		var count int64
		dest := make([]any, 0, len(c.key)+1)
		for i := range values {
			dest = append(dest, &values[i])
		}
		dest = append(dest, &count)
		if err := rows.Scan(dest...); err != nil {
			return fmt.Errorf("check the keys of the declared rows of table %s: %w", table.Name, err)
		}
		texts := make([]string, len(values))
		for i, v := range values {
			texts[i] = v.String
		}
		dups = append(dups, fmt.Sprintf("(%s)=(%s) %d times", keyNames, strings.Join(texts, ", "), count))
		dupTexts, dupCounts = append(dupTexts, texts), append(dupCounts, count)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("check the keys of the declared rows of table %s: %w", table.Name, err)
	}
	if len(dups) == 0 {
		return s.checkStoredSplits(ctx, tx, table, c, splits)
	}
	more := ""
	if len(dups) > maxDuplicates {
		dups = dups[:maxDuplicates]
		more = ", and more"
	}
	if table.Format == declaration.CSV {
		// The lines of each key, where the file holds the key as the
		// database prints it, in every row that holds it, from one read of
		// the file.
		matches := make([]func([]csvField) bool, len(dups))
		for i := range dups {
			matches[i] = textsMatch(dupTexts[i])
		}
		lines, _ := s.csvKeyLines(table, c.key, matches)
		for i := range lines {
			if int64(len(lines[i])) == dupCounts[i] {
				dups[i] += ", on " + linesPhrase(lines[i], len(lines[i]))
			}
		}
	}
	return fmt.Errorf("%s: declared rows repeat a key, so they would match the same row: %s%s: declare each key once",
		table.Path(s.dir), strings.Join(dups, ", "), more)
}

// keyNullsError is the error of nulls declared rows of table that hold NULL
// in a column of the key. For a CSV file, it names the lines of the rows,
// where it finds as many as the database counted, and says so when they are
// all empty lines, which COPY reads as rows that hold NULL in a file of one
// column.
func (s *Session) keyNullsError(table declaration.Table, c *comparison, nulls int64, keyNames string) error {
	rows := fmt.Sprintf("%d declared %s NULL in the key (%s)", nulls, plural(nulls, "row holds", "rows hold"), keyNames)
	advice := "give every row a value in each key column"
	if table.Format == declaration.CSV {
		if lines, empty := s.csvKeyLines(table, c.key, []func([]csvField) bool{anyNull}); len(lines) == 1 && int64(len(lines[0])) == nulls {
			rows += ", on " + linesPhrase(lines[0], len(lines[0]))
			if empty[0] {
				advice = plural(nulls, "the line is empty", "the lines are empty") +
					", and in a file of one column, COPY reads an empty line as a row that holds NULL: " +
					plural(nulls, "remove the line", "remove the empty lines")
			}
		}
	}
	return fmt.Errorf("%s: %s: %s", table.Path(s.dir), rows, advice)
}

// flagged is what flaggedSQL found for one condition.
type flagged struct {
	// index is the number of the condition, from 0.
	index int
	total int64
	// rows hold the key of each row that the query listed, as
	// (column, ...)=(value, ...), and value the value of the flag.
	rows   []string
	values []pgtype.Text
}

// queryFlagged runs a query of flaggedSQL and returns what it found, in the
// order of the conditions.
func queryFlagged(ctx context.Context, tx pgx.Tx, sql string, key []column) ([]*flagged, error) {
	rows, err := tx.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keyNames := make([]string, len(key))
	for i, k := range key {
		keyNames[i] = k.name
	}
	var out []*flagged
	keys := make([]pgtype.Text, len(key))
	var i int32
	var total int64
	var value pgtype.Text
	dest := []any{&i, &total, &value}
	for j := range keys {
		dest = append(dest, &keys[j])
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].index != int(i)-1 {
			out = append(out, &flagged{index: int(i) - 1, total: total})
		}
		f := out[len(out)-1]
		texts := make([]string, len(keys))
		for j, k := range keys {
			texts[j] = k.String
		}
		f.rows = append(f.rows, "("+strings.Join(keyNames, ", ")+")=("+strings.Join(texts, ", ")+")")
		f.values = append(f.values, value)
	}
	return out, rows.Err()
}

// more returns ", and N more" for the rows that f found but did not list.
func (f *flagged) more() string {
	if n := f.total - int64(len(f.rows)); n > 0 {
		return fmt.Sprintf(", and %d more", n)
	}
	return ""
}

// checkNotNull returns an error for each NOT NULL column in which a declared
// row holds NULL, with the keys of the first such rows: the temporary table
// has no constraints, so the rows load, but an apply of them would fail.
// Without updates, it looks only at the rows to insert, because an apply
// writes no other row.
func (s *Session) checkNotNull(ctx context.Context, tx pgx.Tx, table declaration.Table, c *comparison, updates bool) error {
	if len(c.notNull) == 0 {
		return nil
	}
	found, err := queryFlagged(ctx, tx, c.flaggedSQL(c.declared, c.nullFlags(), !updates), c.key)
	if err != nil {
		return fmt.Errorf("check the NOT NULL columns of the declared rows of table %s: %w", table.Name, err)
	}
	cause := ""
	if table.Format == declaration.CSV {
		cause = `, and write "" for the empty string, because in a CSV file an unquoted empty field is NULL`
	}
	errs := make([]error, 0, len(found))
	for _, f := range found {
		errs = append(errs, fmt.Errorf("%s: column %q of table %s is NOT NULL, but %d declared %s NULL in it: %s%s: give each row a value%s",
			table.Path(s.dir), c.notNull[f.index].name, table.Name, f.total, plural(f.total, "row holds", "rows hold"),
			strings.Join(f.rows, ", "), f.more(), cause))
	}
	return errors.Join(errs...)
}

// checkRelativeTimes returns an error for each declared column of a date or
// time type whose text, as the file wrote it, holds now, today, tomorrow, or
// yesterday. PostgreSQL reads these words as the moment of reading, so such
// a declaration would differ from the database on every plan. The check
// loads the rows once more, into a temporary table of text columns, because
// the typed load has already turned the words into dates.
func (s *Session) checkRelativeTimes(ctx context.Context, tx pgx.Tx, table declaration.Table, c *comparison, columns []string) error {
	if len(columns) == 0 {
		return nil
	}
	temp := s.nextTemp()
	if err := s.create(ctx, tx, table, createTable, createTextSQL(temp, table.Columns)); err != nil {
		return err
	}
	if _, err := s.load(ctx, tx, table, temp); err != nil {
		return err
	}
	found, err := queryFlagged(ctx, tx, c.flaggedSQL(temp, relativeTimeFlags(columns), false), c.key)
	if err != nil {
		return fmt.Errorf("check the dates and times of the declared rows of table %s: %w", table.Name, err)
	}
	// The savepoint keeps what it made; this table is no longer needed.
	if _, err := tx.Exec(ctx, "DROP TABLE "+temp); err != nil {
		return &ddlError{command: dropTable, err: fmt.Errorf("drop the text of the declared rows of table %s: %w", table.Name, err)}
	}
	errs := make([]error, 0, len(found))
	for _, f := range found {
		rows := make([]string, len(f.rows))
		for i, r := range f.rows {
			rows[i] = r + " " + strconv.Quote(f.values[i].String)
		}
		errs = append(errs, fmt.Errorf("%s: column %q of table %s holds a word that PostgreSQL reads as the current date or time, "+
			"so the plan would differ on every run: %s%s: write the date or time itself",
			table.Path(s.dir), columns[f.index], table.Name, strings.Join(rows, ", "), f.more()))
	}
	return errors.Join(errs...)
}

// plural returns one when n is 1, and many otherwise.
func plural(n int64, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// queryRows runs a query whose columns are keys texts and then values
// texts, and returns its rows.
func queryRows(ctx context.Context, tx pgx.Tx, sql string, keys, values int) ([]plan.Row, error) {
	rows, err := tx.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []plan.Row
	texts := make([]pgtype.Text, keys+values)
	dest := make([]any, len(texts))
	for i := range texts {
		dest[i] = &texts[i]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		row := plan.Row{Key: toValues(texts[:keys])}
		if values > 0 {
			row.Values = toValues(texts[keys:])
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// queryUpdates runs the query of the updates of c, and returns the changed
// columns of each row.
func queryUpdates(ctx context.Context, tx pgx.Tx, c *comparison) ([]plan.Update, error) {
	rows, err := tx.Query(ctx, c.updatesSQL())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make([]pgtype.Text, len(c.key))
	olds := make([]pgtype.Text, len(c.compare))
	news := make([]pgtype.Text, len(c.compare))
	differ := make([]bool, len(c.compare))
	dest := make([]any, 0, len(keys)+3*len(c.compare))
	for i := range keys {
		dest = append(dest, &keys[i])
	}
	for i := range c.compare {
		dest = append(dest, &olds[i], &news[i], &differ[i])
	}
	var out []plan.Update
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		u := plan.Update{Key: toValues(keys)}
		for i, col := range c.compare {
			if differ[i] {
				u.Changes = append(u.Changes, plan.Change{Column: col.name, Old: toValue(olds[i]), New: toValue(news[i])})
			}
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// toValue returns a value of the plan.
func toValue(t pgtype.Text) plan.Value {
	if !t.Valid {
		return plan.Value{Null: true}
	}
	return plan.Value{Text: t.String}
}

// toValues returns values of the plan.
func toValues(texts []pgtype.Text) []plan.Value {
	values := make([]plan.Value, len(texts))
	for i, t := range texts {
		values[i] = toValue(t)
	}
	return values
}
