package postgres

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/dialect"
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
	// deletes them (ADR-0013). undeclared is true, in a mode that deletes no
	// row, when the plan counted stored rows that the declaration lacks, or
	// could not count them.
	updating   bool
	sync       bool
	undeclared bool
	// tree holds the table and its partitions at every depth, ancestors the
	// partitioned tables above it, as Effects read them, and top the
	// partitioned table at the top, or the table itself, as Effects or
	// PrepareWrites read it.
	tree      []uint32
	ancestors []uint32
	top       uint32
	// movesOnUpdate is true when an update of the plan can move a row of
	// the table to another partition, as Triggers read it: the update
	// changes a column of a partition key of its tree (ADR-0084).
	movesOnUpdate bool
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
// holds, which a second run meets again. When facts show that the table has
// no trigger of the statement, the advice names another transaction alone;
// otherwise kortopi cannot tell the two apart, since the key that the error
// names is only in the detail of PostgreSQL, whose words depend on the
// language of the server (ADR-0055).
func keyConflictAdvice(verb string, table declaration.TableName, facts writeFacts) string {
	if facts.known && !facts.triggers {
		// No trigger of the statement can have changed a key.
		if verb == "insert into" {
			return fmt.Sprintf("another transaction inserted a row with the key of a row to insert after the apply read table %s, so nothing was written: "+
				"run the apply again", table)
		}
		return ErrConflict.Error()
	}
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
// table, also from a table to itself, sorted by the referencing table, the
// name of the constraint, and the referenced table.
//
// A named table can be a partition, or a partitioned table, whose rows are
// rows of the tables above and below it in its tree. So a constraint links
// two named tables when the table that defines it is the first named table,
// a partitioned table above it, or a partition below it, and the table that
// it references is the second, a partitioned table above it, or a partition
// below it: a declared partition holds the key of its partitioned table at
// every depth, and a key to a partitioned table references the rows of a
// declared partition of it (ADR-0054). Each constraint is read once, where it
// is defined (conparentid = 0): the constraints that PostgreSQL makes from it
// for the partitions on either side, which readReferences reads for the
// errors of the writes, are copies of it, with its deferrability and its
// enforcement. A key that a named table holds through another table comes
// with that table, apply.ForeignKey.On. The keys are sorted by that table
// too, last, so that two constraints of one name between the same tables
// keep their order.
//
// A key of a tree of partitions to itself links no two named partitions of
// the tree that it keeps apart: when, at the partitioned table where the
// trees of the two partitions part, the lowest above both, the key maps each
// column of the partition key to itself, a row and the row that it
// references have equal values there, by the equality of the key. Where that
// equality is the one by which PostgreSQL routes the rows, it routes them to
// the same partition below that table, so the pair is left out, as in a table
// of each tenant whose key holds the tenant. That holds for the default
// operator class of the type, B-tree for a partition by list or range and
// hash for a partition by hash, whose comparison or hash agrees with its
// equality, under a deterministic collation. It is kept where that is not
// certain: a partition key that is an expression, a column of it that the
// key does not map to itself, a collation of the partition key that differs
// from that of the column, on either side, or that is not deterministic, an
// operator class that is not the default one, whose comparison can differ
// from the equality of its family, as text_pattern_ops compares bytes where
// = compares by the collation, and an equality of the key that is not that of
// the operator family of the partition key (ADR-0054).
//
// A key NOT ENFORCED, of PostgreSQL 18 and later, has no triggers, so
// PostgreSQL neither checks it nor runs its action: it comes marked
// NotEnforced, and the order of an apply leaves it out (ADR-0049). Servers
// before enforcedSince have no such keys, and no column conenforced.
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
	// span holds, for each named table, the relations whose rows are among
	// its rows or hold them: the table, its partitions at every depth, and
	// the partitioned tables above it, by pg_inherits, as readReferences
	// reads the partitions. A table that inherits from another is no
	// partition, and links only itself.
	rows, err := s.tx.Query(ctx, `WITH RECURSIVE named AS (
			SELECT c.oid, n.nspname::pg_catalog.text AS schema, c.relname::pg_catalog.text AS name
			FROM ROWS FROM (pg_catalog.unnest($1::pg_catalog.text[]), pg_catalog.unnest($2::pg_catalog.text[])) AS r(nspname, relname)
			JOIN pg_catalog.pg_namespace AS n ON n.nspname = r.nspname
			JOIN pg_catalog.pg_class AS c ON c.relnamespace = n.oid AND c.relname = r.relname
		), down(top, relid) AS (
			SELECT oid, oid FROM named
			UNION
			SELECT d.top, h.inhrelid FROM down AS d
			JOIN pg_catalog.pg_class AS p ON p.oid = d.relid AND p.relkind = 'p'
			JOIN pg_catalog.pg_inherits AS h ON h.inhparent = d.relid
		), up(top, relid, depth) AS (
			SELECT oid, oid, 0 FROM named
			UNION
			SELECT u.top, h.inhparent, u.depth + 1 FROM up AS u
			JOIN pg_catalog.pg_class AS c ON c.oid = u.relid AND c.relispartition
			JOIN pg_catalog.pg_inherits AS h ON h.inhrelid = u.relid
		), span(top, relid) AS (
			SELECT top, relid FROM down UNION SELECT top, relid FROM up
		)
		SELECT co.conname::pg_catalog.text, f.schema, f.name, t.schema, t.name, dn.nspname::pg_catalog.text, dc.relname::pg_catalog.text,
			co.condeferrable, `+notEnforced+`
		FROM pg_catalog.pg_constraint AS co
		JOIN span AS fs ON fs.relid = co.conrelid
		JOIN named AS f ON f.oid = fs.top
		JOIN span AS ts ON ts.relid = co.confrelid
		JOIN named AS t ON t.oid = ts.top
		JOIN pg_catalog.pg_class AS dc ON dc.oid = co.conrelid
		JOIN pg_catalog.pg_namespace AS dn ON dn.oid = dc.relnamespace
		WHERE co.contype = 'f' AND co.conparentid = 0
			AND NOT (f.oid <> t.oid AND EXISTS (
				SELECT FROM pg_catalog.pg_partitioned_table AS pt
				WHERE pt.partrelid = (SELECT ua.relid FROM up AS ua JOIN up AS ub ON ub.top = t.oid AND ub.relid = ua.relid
						WHERE ua.top = f.oid ORDER BY ua.depth LIMIT 1)
					AND NOT EXISTS (
						SELECT FROM ROWS FROM (pg_catalog.unnest(pt.partattrs::pg_catalog.int2[]), pg_catalog.unnest(pt.partcollation::pg_catalog.oid[]),
								pg_catalog.unnest(pt.partclass::pg_catalog.oid[])) AS k(attnum, coll, opclass)
						LEFT JOIN pg_catalog.pg_attribute AS pa ON pa.attrelid = pt.partrelid AND pa.attnum = k.attnum
						LEFT JOIN pg_catalog.pg_opclass AS oc ON oc.oid = k.opclass
						LEFT JOIN pg_catalog.pg_collation AS kc ON kc.oid = k.coll
						WHERE pa.attname IS NULL OR pa.attcollation <> k.coll OR NOT COALESCE(oc.opcdefault, false)
							OR NOT COALESCE(kc.collisdeterministic, true) OR NOT EXISTS (
							SELECT FROM ROWS FROM (pg_catalog.unnest(co.conkey), pg_catalog.unnest(co.confkey), pg_catalog.unnest(co.conpfeqop)) AS m(fk, pk, eqop)
							JOIN pg_catalog.pg_attribute AS fa ON fa.attrelid = co.conrelid AND fa.attnum = m.fk
							JOIN pg_catalog.pg_attribute AS ra ON ra.attrelid = co.confrelid AND ra.attnum = m.pk
							JOIN pg_catalog.pg_am AS am ON am.oid = oc.opcmethod
							JOIN pg_catalog.pg_amop AS ao ON ao.amopfamily = oc.opcfamily AND ao.amopopr = m.eqop
								AND ao.amopstrategy = CASE am.amname WHEN 'btree' THEN 3 WHEN 'hash' THEN 1 END
							WHERE fa.attname = pa.attname AND ra.attname = pa.attname
								AND fa.attcollation = pa.attcollation AND ra.attcollation = pa.attcollation))))
		ORDER BY f.schema COLLATE pg_catalog."C", f.name COLLATE pg_catalog."C", co.conname COLLATE pg_catalog."C",
			t.schema COLLATE pg_catalog."C", t.name COLLATE pg_catalog."C", dn.nspname COLLATE pg_catalog."C", dc.relname COLLATE pg_catalog."C"`,
		schemas, tables)
	if err != nil {
		return nil, fmt.Errorf("read the foreign keys of the tables: %w", err)
	}
	defer rows.Close()
	var keys []apply.ForeignKey
	for rows.Next() {
		var k apply.ForeignKey
		if err := rows.Scan(&k.Name, &k.Table.Schema, &k.Table.Name, &k.References.Schema, &k.References.Name,
			&k.On.Schema, &k.On.Name, &k.Deferrable, &k.NotEnforced); err != nil {
			return nil, fmt.Errorf("read the foreign keys of the tables: %w", err)
		}
		if k.On == k.Table {
			k.On = declaration.TableName{}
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
	for _, k := range keys {
		if !k.Deferrable {
			return fmt.Errorf("foreign key %q of table %s%s is not DEFERRABLE, so its check cannot wait for the commit", k.Name, k.Constraint(), k.RowsOf())
		}
	}
	if err := s.checkConstraintNames(ctx, keys); err != nil {
		return err
	}
	if err := s.checkConstraintSchemas(ctx, keys); err != nil {
		return err
	}
	names := constraintNames(keys)
	if _, err := s.tx.Exec(ctx, "SET CONSTRAINTS "+strings.Join(names, ", ")+" DEFERRED"); err != nil {
		return fmt.Errorf("defer the foreign keys %s: %w", strings.Join(names, ", "), err)
	}
	return nil
}

// constraintNames returns the names of the constraints of keys for SET
// CONSTRAINTS, each once: a constraint lives in the schema of the table that
// defines it, and SET CONSTRAINTS defers with it the constraints that
// PostgreSQL made from it for the partitions on either side, at every depth,
// in whatever schema they are (ADR-0054).
func constraintNames(keys []apply.ForeignKey) []string {
	var names []string
	for _, k := range keys {
		name := quoteIdent(k.Constraint().Schema) + "." + quoteIdent(k.Name)
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// checkConstraintSchemas returns an error, before SET CONSTRAINTS, when the
// role may not use the schema of the table that defines a key, where SET
// CONSTRAINTS names it: a declared partition can be in another schema than
// its partitioned table, whose key it holds. Without USAGE, SET CONSTRAINTS
// fails, in the transaction of the apply.
func (s *Session) checkConstraintSchemas(ctx context.Context, keys []apply.ForeignKey) error {
	schemas := make([]string, len(keys))
	for i, k := range keys {
		schemas[i] = k.Constraint().Schema
	}
	var i int64
	err := s.tx.QueryRow(ctx, `SELECT k.i FROM pg_catalog.unnest($1::pg_catalog.text[]) WITH ORDINALITY AS k(schema, i)
		JOIN pg_catalog.pg_namespace AS n ON n.nspname = k.schema
		WHERE NOT pg_catalog.has_schema_privilege(n.oid, 'USAGE')
		ORDER BY k.i LIMIT 1`, schemas).Scan(&i)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the privileges on the schemas of the constraints to defer: %w", err)
	}
	k := keys[i-1]
	return fmt.Errorf("foreign key %q of table %s%s cannot be deferred: SET CONSTRAINTS names it in schema %q, of the table that defines it, "+
		"and the role %q may not use that schema: grant the role USAGE on schema %q", k.Name, k.Constraint(), k.RowsOf(), k.Constraint().Schema, s.role, k.Constraint().Schema)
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
		schemas[i], names[i] = k.Constraint().Schema, k.Name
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
	return fmt.Errorf("foreign key %q of table %s%s cannot be deferred: table %s has a constraint of the same name in schema %q "+
		"that is not DEFERRABLE, and SET CONSTRAINTS names a constraint by its schema and name only: rename one of the two constraints",
		k.Name, k.Constraint(), k.RowsOf(), other, k.Constraint().Schema)
}

// Insert picks the declared rows that the table lacks when it runs, from the
// rows that Diff loaded, inserts them, and returns both numbers, which the
// apply holds to the plan (ADR-0042). Right before the insert, it checks
// that the table still has a unique index for its match key, which refuses
// a row whose key another transaction added after the snapshot (keyCheck,
// ADR-0086).
func (s *Session) Insert(ctx context.Context, req plan.DiffRequest) (_ apply.Count, err error) {
	defer s.explainWait(ctx, &err)
	lt, err := s.loadedFor(req)
	if err != nil || lt.inserts == 0 {
		return apply.Count{}, err
	}
	table := lt.meta.name
	picked, values := s.nextTemp(), ""
	prepare := []batchStatement{{what: "pick the rows to insert into table " + table.String(), sql: lt.c.pickInsertsSQL(picked), command: createTableAs}}
	if len(lt.c.onInsert) > 0 {
		// The values of on_insert are read in the pinned settings, as a plan
		// reads them, into one row typed like their columns (ADR-0035).
		values = s.nextTemp()
		columns := make([]tempColumn, len(lt.c.onInsert))
		for i, col := range lt.c.onInsert {
			columns[i] = tempColumn{name: col.name, typed: true}
		}
		prepare = append(prepare,
			batchStatement{
				what: "create the temporary table of the values of on_insert of table " + table.String(), sql: createDeclaredSQL(values, table, columns),
				command: createTableAs,
			},
			batchStatement{what: "read the values of on_insert of table " + table.String(), sql: lt.c.insertValuesSQL(values)})
	}
	var probe *batchStatement
	if a, ok := lt.keyArbiter(); ok {
		var read batchStatement
		read, probe = lt.keyCheck(a, picked, values)
		prepare = append(prepare, read)
	}
	return s.write(ctx, lt, "insert into", prepare, lt.c.insertSQL(picked, values), probe)
}

// Update picks the rows whose compared columns differ when it runs, sets
// those columns to the declared values, and returns both numbers. The
// session keeps the order of the update among the updates of the apply, and
// the temporary table of its pick, which holds the rows that its statement
// wrote, for the allowance of the actions ON UPDATE (ADR-0088). After the
// pick, the batch notes which columns of the keys of those actions changed
// in the reached rows of the table before its statement (noteReach,
// ADR-0089).
func (s *Session) Update(ctx context.Context, req plan.DiffRequest) (_ apply.Count, err error) {
	defer s.explainWait(ctx, &err)
	lt, err := s.loadedFor(req)
	if err != nil || lt.updates == 0 || !req.Updates {
		return apply.Count{}, err
	}
	picked := s.nextTemp()
	if s.updated == nil {
		s.updated = make(map[declaration.TableName]int)
		s.updatePicks = make(map[declaration.TableName]string)
	}
	s.updated[lt.meta.name] = len(s.updated)
	s.updatePicks[lt.meta.name] = picked
	prepare := []batchStatement{{what: "pick the rows to update in table " + lt.meta.name.String(), sql: lt.c.pickUpdatesSQL(picked), command: createTableAs}}
	if note, ok := s.noteReach(lt); ok {
		prepare = append(prepare, note)
	}
	return s.write(ctx, lt, "update", prepare, lt.c.updateSQL(picked), nil)
}

// Delete picks the rows that the declaration lacks, removes them, and
// returns both numbers. The first call checks that the role may delete from
// every loaded table that has rows to delete, before the first row is
// deleted. The session keeps the temporary table of the pick, which holds
// the rows that the statement deleted, for the allowance of the actions ON
// UPDATE (ADR-0088).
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
		s.deletePicks = make(map[declaration.TableName]string)
	}
	picked := s.nextTemp()
	s.deletePicks[lt.meta.name] = picked
	var prepare []batchStatement
	pick := batchStatement{what: "pick the rows to delete from table " + lt.meta.name.String(), sql: lt.c.pickDeletesSQL(picked), command: createTableAs}
	// A deletion after the first reads the table again before its pick,
	// which finds it by its name: a trigger of an earlier deletion may have
	// renamed, moved, or dropped it (ADR-0082).
	if check := s.reachableCheck(lt.meta.oid); len(s.deleted) > 0 && check != nil {
		prepare = check.statements()
		pick.explain = check.explain(s.reachableLocks)
	}
	s.deleted[lt.meta.name] = len(s.deleted)
	return s.write(ctx, lt, "delete from", append(prepare, pick), lt.c.deleteSQL(picked), nil)
}

// checkDeletes returns an error when the role may not delete from a loaded
// table that has rows to delete, or when Effects did not compute the effect
// of the deletions. It looks at every such table, so that the error comes
// before the first row is deleted. It then reads the counters of the rows
// that the transaction deleted, updated, and inserted so far, which
// CheckCounts compares with the counters at its check, for the insertions
// and the counts that fall after the first deletion (ADR-0053), the
// relations that the
// deletions can reach and the declared tables, with their names, and the
// locks in ACCESS EXCLUSIVE mode that the transaction holds, which
// CheckCounts reads again (ADR-0063).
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
	counts, err := s.writtenRows(ctx)
	if err != nil {
		return err
	}
	s.writtenBefore = counts
	if s.reachable, err = s.readReachable(ctx); err != nil {
		return err
	}
	s.reachableLocks, err = s.readExclusiveLocks(ctx)
	return err
}

// within reports whether the rows of the table are rows of the relation
// name: the table is that relation, or a partition below it.
func (lt *loadedTable) within(name declaration.TableName) bool {
	return lt.meta.name == name || slices.Contains(lt.meta.partitionOf, name)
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
// It hands the advice of a commit whose outcome is not known, which names
// the transaction and the session as PrepareCommit read them, to
// dialect.CommitStarting, and sends the commit.
//
// Once the commit has started, no cancel request leaves kortopi, also when
// ctx is done: the commit runs on the server to its end. The second
// interrupt (Options.GiveUp) ends the wait for its answer, and so does a
// connection whose keepalive finds the server gone; the outcome is then not
// known (ADR-0043). When the answer is an error message that may not come
// from PostgreSQL, Commit asks the server what became of the transaction
// (askCommit, ADR-0069). Once the outcome is known, whether PostgreSQL
// committed or refused, Commit says so through dialect.CommitAnswered,
// before it reads anything after a refused commit.
//
// A commit that the driver did not send, as it sends nothing on a connection
// that it had closed before (notSent), has an outcome that is known: no byte
// of it left kortopi, so the transaction cannot commit, and nothing was
// changed. Its error says so, and where to look for the cause of the close,
// which no step before it said (ADR-0071).
func (s *Session) Commit(ctx context.Context) (err error) {
	switch {
	case !s.apply:
		return errNotApply
	case s.closed || s.committed:
		return errors.New("the session has ended: there is nothing to commit")
	}
	// PrepareCommit read the identity before the commit, if the apply called
	// it: without it, the commit goes on all the same.
	id := s.commitID
	if s.guard != nil {
		s.guard.noCancel.Store(true)
		s.guard.committing.Store(true)
	}
	s.commitSent = true
	// A deferred trigger or constraint can wait for a lock at the commit.
	defer s.explainWait(ctx, &err)
	dialect.CommitStarting(ctx, s.unknownAdvice(id))
	// The transaction commits with commitSQL, which sets the settings of
	// the session first: the deferred constraints and triggers of the
	// writes run with them, as the writes do (ADR-0037).
	s.notes.startCommit()
	err = s.tx.Commit(ctx)
	if err == nil {
		s.notes.endCommit(true)
		dialect.CommitAnswered(ctx)
		s.committed = true
		return nil
	}
	if notSent(err) {
		s.commitSent = false
		s.notes.endCommit(false)
		dialect.CommitAnswered(ctx)
		return fmt.Errorf("commit the apply: %w: the connection to the server had closed before the commit, so kortopi did not send it: %s", err, lostWhere)
	}
	var pgErr *pgconn.PgError
	if s.gaveUp() && !errors.As(err, &pgErr) && !errors.Is(err, pgx.ErrTxCommitRollback) {
		err = errGaveUp
	}
	// The connection was lost before the answer of the commit came. An error
	// message that came last before is the answer of the commit, as one that
	// the driver returned is, and goes through the same judgment; without
	// one, the cause says that the connection was lost (ADR-0071).
	err = s.lost(ctx, err)
	if lost := (*lostError)(nil); errors.As(err, &lost) && lost.message != nil {
		err = lost.message
	}
	status := s.askCommit(ctx, id, err)
	standby := s.notes.endCommit(status.committed)
	if status.committed {
		s.notes.note(committedNote(err))
		dialect.CommitAnswered(ctx)
		s.committed = true
		return nil
	}
	err = s.commitError(id, err, standby, status)
	if !errors.Is(err, apply.ErrUnknownOutcome) {
		// PostgreSQL answered: it refused the commit.
		dialect.CommitAnswered(ctx)
	}
	// A deferred foreign key that the commit refused ended the
	// transaction.
	readCtx, cancel := s.refusedCommitContext(ctx, err)
	defer cancel()
	return s.referencedChange(readCtx, err, true)
}

// refusedCommitContext returns the context of the read after a commit that
// PostgreSQL refused with err (referencedChange). The commit runs under a
// context that no interrupt cancels, and no cancel request leaves kortopi
// while it runs (ADR-0043). Once PostgreSQL has answered that it refused the
// commit, no commit runs, so the read ends at the interrupt of the run, with
// a cancel request, as the reads after a failed write do (ADR-0055,
// ADR-0064); without an answer, the commit may still run, and nothing reads
// after it.
func (s *Session) refusedCommitContext(ctx context.Context, err error) (context.Context, context.CancelFunc) {
	var we *writeError
	if !errors.As(err, &we) || s.run == nil {
		return ctx, func() {}
	}
	readCtx, cancel := context.WithCancel(ctx)
	if s.run.Err() != nil {
		cancel()
		return readCtx, cancel
	}
	if s.guard != nil {
		s.guard.noCancel.Store(false)
		s.guard.committing.Store(false)
	}
	stop := context.AfterFunc(s.run, func() {
		defer dialect.Recover(s.crash)
		cancel()
	})
	return readCtx, func() {
		stop()
		cancel()
	}
}

// inFailedTransaction is the SQLSTATE of PostgreSQL for a statement in a
// transaction that has failed, which ignores every statement until its end.
const inFailedTransaction = "25P02"

// commitError turns the error of COMMIT, err, into the error of Commit,
// with the identity of the commit, id, and what the session learned when it
// asked the server what became of the transaction, status (askCommit). A
// commit that PostgreSQL refused, as for a deferred foreign key or a
// serialization failure, leaves the database as it was. The error message
// of a refused commit does not say by itself that PostgreSQL sent it: a
// connection pooler between kortopi and the server can send one while the
// server goes on with the commit. So an error message is a refused commit
// only when the server that ran the transaction says that the transaction
// aborted (ADR-0069).
//
// Any other error means that the outcome is not known: no answer came, as
// when the connection broke, a timeout passed, or the second interrupt gave
// up the wait; the server ended the session, with a FATAL error, whose
// message does not say whether the commit came first; or an error message
// came, and the session could not ask the server, or the server did not
// say that the transaction aborted.
//
// A transaction that had failed before the commit is rolled back. COMMIT
// alone gets the answer ROLLBACK then; the statement that sets the settings
// of the session before COMMIT (commitSQL) gets the error of a failed
// transaction instead, and COMMIT does not run.
//
// standby is true when the server warned during the commit that its wait
// for a synchronous standby ended (serverNotes.endCommit), which it does
// only after it made the commit: an end of the session or a fast shutdown of
// the server then closes the connection with no answer to COMMIT. Whatever
// error came after the warning, PostgreSQL did not refuse the commit then,
// so the error is that of a commit whose outcome is not known, which also
// says what the warning tells (standbyError).
func (s *Session) commitError(id commitIdentity, err error, standby bool, status commitStatus) error {
	var pgErr *pgconn.PgError
	switch {
	case standby:
		// The warning says why the connection closed, as the end of the
		// session or a shutdown of the server closes it with no error
		// message, so the cause is the error of the driver alone, without
		// where to look for the cause of a lost connection (ADR-0071).
		if lost := (*lostError)(nil); errors.As(err, &lost) {
			err = lost.err
		}
		return &standbyError{cause: status.cause(causeFromBetween(err)), pid: s.commitPID(id), xid: id.xid}
	case errors.Is(err, pgx.ErrTxCommitRollback) || errors.As(err, &pgErr) && pgErr.Code == inFailedTransaction && fromPostgreSQL(pgErr):
		// PostgreSQL answered with ROLLBACK: the transaction had failed. The
		// SQLSTATE of an error message that did not come from PostgreSQL
		// tells nothing of the transaction (ADR-0070, ADR-0071).
		return fmt.Errorf("commit the apply: PostgreSQL rolled the transaction back, so nothing was changed: %w", err)
	case status.aborted && errors.As(err, &pgErr):
		return &writeError{statement: "commit", err: pgErr, advice: adviceFor(pgErr, "commit", declaration.TableName{})}
	}
	// The cause says when the error message did not come from PostgreSQL
	// (ADR-0070).
	return s.unknownOutcome(id, status.cause(causeFromBetween(err)))
}

// standbyError is the error of a commit that got no answer after the server
// warned that its wait for a synchronous standby ended, after it made the
// commit. kortopi has no answer to the commit, only the word of the warning,
// so the error is one of a commit whose outcome is not known: it matches
// apply.ErrUnknownOutcome, and it says what that error says, that it is not
// known whether the changes were made, and then what the warning tells, how
// to learn the outcome on that server, by the process ID of the session and
// the ID of the transaction when they are known, and what a plan cannot
// show.
type standbyError struct {
	cause error
	pid   int32
	xid   string
}

func (e *standbyError) Error() string {
	return "commit the apply: " + apply.UnknownOutcome + ", " +
		"although the server warned during the commit that the transaction had committed on it, as it does when its wait for a synchronous standby ends early: " +
		"run kortopi plan to see whether the changes are on that server once the session of the apply has ended its commit there, as a plan does not see the changes before" +
		identityAdvice(e.pid, e.xid) + "; and check the standbys that synchronous_standby_names names, " +
		"as pg_stat_replication on that server shows them, since a plan does not show what a standby holds (cause: " + e.cause.Error() + ")"
}

// Unwrap returns apply.ErrUnknownOutcome and the error of the commit.
func (e *standbyError) Unwrap() []error {
	return []error{apply.ErrUnknownOutcome, e.cause}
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

// matchKeyError reports whether err, a violation of a unique key, is one of
// the match key of the table: of its index, on the table or a partition of
// it. An index of another table can have the same name.
func (lt *loadedTable) matchKeyError(err *pgconn.PgError) bool {
	return lt.owns(err) && lt.matchKeyIndex(err.ConstraintName)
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
// The batch of the first write records, after its pick, the rows that the
// actions ON UPDATE of foreign keys reach (recordReach, ADR-0088).
//
// probe, when it is not nil, runs right before the statement, and plans it
// (keyCheck). An error of the probe that its explain does not explain is one
// that the statement would meet too, so it is the error of the statement,
// with its advice.
func (s *Session) write(ctx context.Context, lt *loadedTable, verb string, prepare []batchStatement, sql string, probe *batchStatement) (apply.Count, error) {
	if err := s.readReferences(ctx); err != nil {
		return apply.Count{}, err
	}
	prepare = s.recordReach(prepare)
	what := verb + " table " + lt.meta.name.String()
	pick, wrote, failed, isWrite, err := s.execWrite(ctx, prepare, batchStatement{what: what, sql: sql, probe: probe})
	if err != nil {
		// The reads that tell the cause of the error, and the read of the
		// table that a foreign key that refused the write references, run
		// under the context of the apply, so an interrupt ends them at once,
		// and within failureReadWait. When an interrupt came after the
		// failure, the error of the write is the error of the apply, with the
		// advice of the facts that the reads gave, or of facts not known
		// (ADR-0055, ADR-0064).
		first := ctx.Err() == nil
		if s.afterFailedWrite != nil {
			s.afterFailedWrite()
		}
		if probe != nil && failed == probe.what {
			if explained := explainFailed([]batchStatement{*probe}, failed, err); explained != nil {
				return apply.Count{}, failedBefore(ctx, first, explained)
			}
			failed, isWrite = what, true
		}
		readCtx, cancel := context.WithTimeout(ctx, s.readWait())
		defer cancel()
		if explained := explainFailed(prepare, failed, err); explained != nil {
			s.nameCommandTriggers(readCtx, prepare, failed, explained)
			return apply.Count{}, failedBefore(ctx, first, explained)
		}
		facts := s.failureFacts(readCtx, lt, verb, isWrite, err)
		failure := lt.writeFailure(failed, isWrite, verb, err, facts)
		s.nameCommandTriggers(readCtx, prepare, failed, failure)
		err = s.referencedChange(ctx, failure, false)
		return apply.Count{}, failedBefore(ctx, first, err)
	}
	return apply.Count{Picked: int(pick.RowsAffected()), Wrote: int(wrote.RowsAffected())}, nil
}

// nameCommandTriggers gives failure, the error of a write whose statement
// that failed, which failed names, is a DDL command of kortopi of prepare,
// or reads what such a command before it can have changed (after), the
// event triggers that can have fired for the command, which it reads
// outside the transaction, once that has ended, within the deadline of ctx
// (ADR-0082). A read that fails leaves failure as it was.
//
// At a done context, as after an interrupt, it reads nothing and leaves the
// rollback to Close (ADR-0043), as failureFacts does: the driver would break
// the connection at a rollback under a done context, and Close could then
// not tell that the server ended the session.
func (s *Session) nameCommandTriggers(ctx context.Context, prepare []batchStatement, failed string, failure error) {
	var we *writeError
	if ctx.Err() != nil || !errors.As(failure, &we) {
		return
	}
	for _, p := range prepare {
		command := p.command
		if command == "" {
			command = p.after
		}
		if p.what != failed || command == "" {
			continue
		}
		if !s.endFailed(ctx) {
			return
		}
		if triggers := commandTriggers(ctx, s.queryOutside, command); len(triggers) > 0 {
			we.hint = eventTriggersHint(command, triggers)
		}
		return
	}
}

// explainFailed returns the error that the statement of prepare that
// failed, which failed names, gives in place of err, its error of
// PostgreSQL (batchStatement), or nil.
func explainFailed(prepare []batchStatement, failed string, err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return nil
	}
	for _, p := range prepare {
		if p.what == failed && p.explain != nil {
			return p.explain(pgErr)
		}
	}
	return nil
}

// failedBefore returns err, the error of a step of an apply that failed
// while ctx, the context of the run, was not done yet, as first says, as a
// dialect.FailedBeforeInterruptError when an interrupt came since, while the
// session read the cause of the failure: the interrupt did not stop the
// step, so the run reports its error, and not the interrupt (ADR-0055).
func failedBefore(ctx context.Context, first bool, err error) error {
	if first && ctx.Err() != nil {
		return &dialect.FailedBeforeInterruptError{Err: err}
	}
	return err
}

// writeFailure returns the error of a statement of the batch of a write
// that failed, which failed names. An error of PostgreSQL keeps its message,
// detail, hint, and constraint, and gets the advice of its kind, whichever
// statement of the batch it comes from (ADR-0026), with what facts tell of
// its cause. A violation of the index of the match key in the write itself
// is a conflict: another transaction added a row with the key after the
// apply read the table, or a trigger of the write gave a row such a key.
func (lt *loadedTable) writeFailure(failed string, isWrite bool, verb string, err error, facts writeFacts) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return fmt.Errorf("%s: %w", failed, err)
	}
	e := &writeError{statement: failed, err: pgErr, advice: lt.advice(pgErr, verb, facts), refers: lt.refersToMissing(pgErr, verb)}
	if isWrite && pgErr.Code == uniqueViolation && lt.matchKeyError(pgErr) {
		e.conflict = true
		e.advice = keyConflictAdvice(verb, lt.meta.name, facts)
	}
	return e
}

// writeFacts is what the catalogs tell of the cause of a write that failed,
// read once the transaction has been rolled back (failureFacts). known is
// false when kortopi did not read them.
type writeFacts struct {
	known bool
	// deferrable is true for a unique key or an exclusion constraint that
	// is DEFERRABLE, and referenced for a unique key that a foreign key
	// references, which keeps it from being DEFERRABLE.
	deferrable, referenced bool
	// triggers is true when the table or a partition of it has a trigger
	// that fires on the statement.
	triggers bool
	// action is the action ON DELETE of the foreign key that refused a
	// deletion, as pg_constraint.confdeltype holds it.
	action string
	// selfKeys and selfActions hold, for NULL that an update wrote into a
	// column of the table, the names of the foreign keys of the table to
	// itself whose action ON UPDATE SET NULL or SET DEFAULT sets the column,
	// and their actions, as pg_constraint.confupdtype holds them.
	selfKeys, selfActions []string
}

// failureFacts reads what the catalogs tell of the cause of err, the error
// of the write verb on lt, which isWrite says came from the write itself:
// for a violation of the match key, whether the table has triggers of the
// statement, which can give a row the key of another; for another unique key
// or an exclusion constraint, whether it is DEFERRABLE, and whether a foreign
// key references it; for a foreign key that refused a deletion, its action ON
// DELETE. The transaction has failed and can read nothing more, and the apply
// stops on err, so it rolls the transaction back first (endFailed). It
// returns no facts for another error, or when the read fails, and the advice
// then names every cause that the read would have told apart.
//
// The reads run after the rollback, outside a transaction, so each takes one
// round trip (queryRowOutside), without the settings that the session pins,
// such as its search path and the lock_timeout of --lock-timeout, so they
// qualify every operator (op), and read the catalogs alone, with no
// function that takes a lock on a table: a lock that another session holds
// on the table or a partition of it does not hold them up. A lock on a
// system catalog can, until the deadline of ctx (failureReadWait), and an
// interrupt ends them.
func (s *Session) failureFacts(ctx context.Context, lt *loadedTable, verb string, isWrite bool, err error) writeFacts {
	var pgErr *pgconn.PgError
	if ctx.Err() != nil || !errors.As(err, &pgErr) {
		return writeFacts{}
	}
	facts := writeFacts{known: true}
	var row func() pgx.Row
	var dest []any
	switch {
	case isWrite && pgErr.Code == uniqueViolation && lt.matchKeyError(pgErr):
		row = func() pgx.Row { return s.queryRowOutside(ctx, triggersSQL, lt.meta.oid, triggerTypes[verb]) }
		dest = []any{&facts.triggers}
	case pgErr.Code == uniqueViolation || pgErr.Code == exclusionViolation:
		row = func() pgx.Row { return s.queryRowOutside(ctx, uniqueIndexSQL, pgErr.SchemaName, pgErr.ConstraintName) }
		dest = []any{&facts.deferrable, &facts.referenced}
	case pgErr.Code == foreignKeyViolation && verb == "delete from":
		row = func() pgx.Row {
			return s.queryRowOutside(ctx, foreignKeyActionSQL, pgErr.SchemaName, pgErr.TableName, pgErr.ConstraintName)
		}
		dest = []any{&facts.action}
	case lt.ownNull(pgErr) && verb == "update":
		row = func() pgx.Row { return s.queryRowOutside(ctx, selfNullKeysSQL, lt.meta.oid, pgErr.ColumnName) }
		dest = []any{&facts.selfKeys, &facts.selfActions}
	default:
		return writeFacts{}
	}
	if !s.endFailed(ctx) || row().Scan(dest...) != nil {
		return writeFacts{}
	}
	return facts
}

// endFailed rolls back the transaction of an apply whose statement failed,
// once, so that the session can read the newest catalogs for the error: the
// transaction can read nothing more, and the apply stops. It reports whether
// the transaction has ended.
func (s *Session) endFailed(ctx context.Context) bool {
	if !s.failedEnded {
		if err := s.tx.Rollback(ctx); err != nil {
			return false
		}
		s.failedEnded = true
	}
	return true
}

// failureReadWait is the longest time that the reads of the cause of a
// failed write take (failureFacts), and so does the read of the table that a
// foreign key that refused a write references (referencedChange), each with
// the rollback before it, well under the wait of a close after an interrupt
// (ADR-0043): what they cannot read in it, the advice names as not known.
const failureReadWait = 2 * time.Second

// readWait returns how long a read after a failure may take:
// failureReadWait, unless a test set Session.failureWait.
func (s *Session) readWait() time.Duration {
	if s.failureWait > 0 {
		return s.failureWait
	}
	return failureReadWait
}

// The bits of pg_trigger.tgtype for a trigger of each statement of a write.
var triggerTypes = map[string]int{"insert into": 4, "delete from": 8, "update": 16}

// partitionTreeSQL is the table $1 and its partitions at every depth, as
// relid, by pg_inherits, which locks nothing, where pg_partition_tree takes a
// lock on each partition. It is the start of a query of a read after a
// failure (failureFacts), so its operators are qualified.
var partitionTreeSQL = `WITH RECURSIVE tree(relid) AS (
		SELECT c.oid FROM pg_catalog.pg_class AS c WHERE c.oid` + op("=") + `$1::pg_catalog.oid
		UNION
		SELECT h.inhrelid FROM tree
		JOIN pg_catalog.pg_class AS p ON p.oid` + op("=") + `tree.relid AND p.relkind` + op("=") + `'p'
		JOIN pg_catalog.pg_inherits AS h ON h.inhparent` + op("=") + `tree.relid
	)`

// triggersSQL reports whether the table $1, or a partition of it at any
// depth, has a trigger that fires on a statement of the kind of $2 in a
// session whose session_replication_role is origin, as an apply needs.
var triggersSQL = partitionTreeSQL + `
	SELECT EXISTS (SELECT FROM pg_catalog.pg_trigger AS t
		JOIN tree ON t.tgrelid` + op("=") + `tree.relid
		WHERE NOT t.tgisinternal AND (t.tgenabled` + op("=") + `'O' OR t.tgenabled` + op("=") + `'A')
			AND (t.tgtype::pg_catalog.int4` + op("&") + `$2::pg_catalog.int4)` + op("<>") + `0)`

// uniqueIndexSQL reads, for the index $2 of schema $1 of a unique key or an
// exclusion constraint, which a violation of it names, whether it is
// DEFERRABLE, and whether a foreign key references it.
var uniqueIndexSQL = `SELECT NOT i.indimmediate,
		EXISTS (SELECT FROM pg_catalog.pg_constraint AS f WHERE f.contype` + op("=") + `'f' AND f.conindid` + op("=") + `i.indexrelid)
	FROM pg_catalog.pg_index AS i
	JOIN pg_catalog.pg_class AS ic ON ic.oid` + op("=") + `i.indexrelid
	JOIN pg_catalog.pg_namespace AS n ON n.oid` + op("=") + `ic.relnamespace
	WHERE n.nspname` + op("=") + `$1 AND ic.relname` + op("=") + `$2`

// foreignKeyActionSQL reads the action ON DELETE of the foreign key $3 of
// the table $2 of schema $1.
var foreignKeyActionSQL = `SELECT co.confdeltype::pg_catalog.text
	FROM pg_catalog.pg_constraint AS co
	JOIN pg_catalog.pg_class AS c ON c.oid` + op("=") + `co.conrelid
	JOIN pg_catalog.pg_namespace AS n ON n.oid` + op("=") + `c.relnamespace
	WHERE n.nspname` + op("=") + `$1 AND c.relname` + op("=") + `$2 AND co.conname` + op("=") + `$3 AND co.contype` + op("=") + `'f'`

// selfNullKeysSQL reads, for the table $1 and a name of its columns $2, the
// names of the foreign keys of the table to itself whose action ON UPDATE SET
// NULL or SET DEFAULT sets the column, and their actions: a key whose
// referencing and referenced relations are both in the tree of the table,
// read once, where it was created, and whose triggers of the action fire in
// a session of origin, without which PostgreSQL runs no action. It is a read
// after a failure (failureFacts), so its operators are qualified.
var selfNullKeysSQL = partitionTreeSQL + `
	SELECT COALESCE(pg_catalog.array_agg(co.conname::pg_catalog.text ORDER BY co.conname), '{}'),
		COALESCE(pg_catalog.array_agg(co.confupdtype::pg_catalog.text ORDER BY co.conname), '{}')
	FROM pg_catalog.pg_constraint AS co
	WHERE co.contype` + op("=") + `'f' AND co.conparentid` + op("=") + `0
		AND (co.confupdtype` + op("=") + `'n' OR co.confupdtype` + op("=") + `'d')
		AND EXISTS (SELECT FROM tree WHERE tree.relid` + op("=") + `co.conrelid)
		AND EXISTS (SELECT FROM tree WHERE tree.relid` + op("=") + `co.confrelid)
		AND EXISTS (SELECT FROM pg_catalog.unnest(co.conkey) AS k(attnum)
			JOIN pg_catalog.pg_attribute AS a ON a.attrelid` + op("=") + `co.conrelid AND a.attnum` + op("=") + `k.attnum
			WHERE a.attname::pg_catalog.text` + op("=") + `$2::pg_catalog.text)
		AND EXISTS (WITH RECURSIVE made(oid) AS (
				SELECT co.oid
				UNION ALL SELECT c2.oid FROM pg_catalog.pg_constraint AS c2 JOIN made ON c2.conparentid` + op("=") + `made.oid
			)
			SELECT FROM pg_catalog.pg_trigger AS tg
			JOIN made ON tg.tgconstraint` + op("=") + `made.oid
			JOIN pg_catalog.pg_proc AS fn ON fn.oid` + op("=") + `tg.tgfoid
			WHERE (tg.tgenabled` + op("=") + `'O' OR tg.tgenabled` + op("=") + `'A')
				AND (fn.proname` + op("=") + `'RI_FKey_setnull_upd' OR fn.proname` + op("=") + `'RI_FKey_setdefault_upd'))`

// advice says what to do about the error of PostgreSQL in the statement verb
// on the table, as adviceFor does, with what the table and facts tell of
// the cause.
func (lt *loadedTable) advice(err *pgconn.PgError, verb string, facts writeFacts) string {
	switch {
	case err.Code == notNullViolation && (verb == "delete from" || err.TableName != "" && !lt.owns(err)):
		return writtenNullAdvice(err, verb)
	case err.Code == notNullViolation && err.ColumnName == "" && err.DataTypeName != "":
		return lt.domainNullAdvice(err, verb)
	case lt.ownNull(err) && (verb == "insert into" || verb == "update"):
		return lt.ownNullAdvice(err, verb, facts)
	case err.Code == foreignKeyViolation && verb == "delete from" && facts.action == "d":
		return setDefaultAdvice(err)
	case err.Code == foreignKeyViolation && verb == "delete from" && !facts.known:
		// The read of the action of the key failed: it may be SET DEFAULT.
		still := stillReferencedRow
		if len(lt.deleteKeys) > 0 {
			still = lt.stillReferencedAdvice()
		}
		return still + "; or " + setDefaultAdvice(err)
	case err.Code == foreignKeyViolation && verb == "delete from" && len(lt.deleteKeys) > 0:
		return lt.stillReferencedAdvice()
	case err.Code == foreignKeyViolation && verb == "update":
		// The table of the error is the referencing table, or a partition of
		// it.
		if lt.owns(err) {
			return "a row refers to a row that does not exist: declare the referenced row too, or correct the reference"
		}
		return referencedUpdateAdvice(err)
	case err.Code == restrictViolation && verb == "delete from" && len(lt.deleteKeys) > 0:
		// RESTRICT refuses a row that is still referenced, and sets no
		// default, so the action of the key needs no read.
		return lt.stillReferencedAdvice()
	case err.Code == uniqueViolation && (verb == "insert into" || verb == "update" || verb == "delete from"):
		return lt.uniqueAdvice(verb, err.ConstraintName, facts)
	case err.Code == exclusionViolation && (verb == "insert into" || verb == "update" || verb == "delete from"):
		return lt.exclusionAdvice(verb, facts)
	case err.Code == checkViolation && verb == "insert into":
		onInsert := ""
		if len(lt.c.onInsert) > 0 {
			onInsert = fmt.Sprintf(" a value of on_insert of [tables.%s] in %s,", strconv.Quote(lt.meta.name.String()), lt.settingsFile)
		}
		return "a row to insert breaks a CHECK constraint of the table with a declared value," + onInsert +
			" the default of a column that the declaration does not name, or a value that a trigger writes: change the value that breaks it"
	case err.Code == checkViolation && verb == "update":
		return "a row to update breaks a CHECK constraint of the table with a declared value, or a value that a trigger writes: change the value that breaks it"
	}
	return adviceFor(err, verb, lt.meta.name)
}

// setDefaultAdvice says what to do about a deletion that a foreign key
// refused after its action ON DELETE SET DEFAULT gave the referencing rows a
// default that refers to a row that does not exist.
func setDefaultAdvice(err *pgconn.PgError) string {
	return fmt.Sprintf("the deletion set the columns of foreign key %q in rows of table %s that reference a row that it deletes to their defaults, "+
		"through ON DELETE SET DEFAULT, and the defaults refer to a row that does not exist: give those columns defaults that refer to a row that stays, "+
		"change or remove the rows that reference the rows to delete first, or keep the rows to delete in the declaration",
		err.ConstraintName, declaration.TableName{Schema: err.SchemaName, Name: err.TableName})
}

// writtenNullAdvice says what to do about NULL that the statement verb wrote
// into a column of another table than its own, or that a deletion wrote: an
// action of a foreign key or a trigger wrote it, not a declared value, so
// the advice names neither the declaration of the column nor its default.
// PostgreSQL names the column and its table, or, for a domain that is NOT
// NULL, the domain alone.
func writtenNullAdvice(err *pgconn.PgError, verb string) string {
	what := fmt.Sprintf("column %q of table %s", err.ColumnName, declaration.TableName{Schema: err.SchemaName, Name: err.TableName})
	if err.ColumnName == "" && err.DataTypeName != "" {
		what = "a column of domain " + declaration.TableName{Schema: err.SchemaName, Name: err.DataTypeName}.String()
	}
	switch verb {
	case "delete from":
		return "the deletion wrote NULL into " + what + ", which does not allow it, through an action of a foreign key that references a row to delete, " +
			"ON DELETE SET NULL, or SET DEFAULT with a default that is NULL or missing, or through a trigger: " +
			"change or remove the rows that reference the rows to delete first, or keep the rows to delete in the declaration"
	case "update":
		return "the update wrote NULL into " + what + ", which does not allow it, through an action of a foreign key that references a row to update, " +
			"ON UPDATE SET NULL, or SET DEFAULT with a default that is NULL or missing, or through a trigger: " +
			"change or remove the rows that reference the rows to update first, or declare those rows with the values that they reference"
	}
	return "the " + verbNoun(verb) + " wrote NULL into " + what + ", which does not allow it, through a trigger: change the trigger"
}

// ownNull reports whether err is NULL in a column of the table itself, or of
// a partition of it, which PostgreSQL names with its table.
func (lt *loadedTable) ownNull(err *pgconn.PgError) bool {
	return err.Code == notNullViolation && err.ColumnName != "" && (err.TableName == "" || lt.owns(err))
}

// ownNullAdvice says what to do about NULL that the insert or the update
// verb wrote into a column of the table itself, and names each cause that
// is left, with the step that tells them apart (ADR-0083). A plan stops on a
// declared NULL in a NOT NULL column, and on such a column without a
// default that neither the declaration nor on_insert names, and a value of
// on_insert is never NULL (ADR-0035), so what the statement gives is not the
// cause. These are left:
//
//   - a trigger of the statement can write NULL into a row that it writes,
//     and the plan names the triggers that the changes can fire (ADR-0081);
//   - a generated column, which no statement sets, gets NULL from its
//     expression, and no action of a foreign key sets it;
//   - a new row takes the default of a column that neither the declaration
//     nor on_insert names, or of its domain, which can be NULL;
//   - an update fires the action ON UPDATE SET NULL or SET DEFAULT of a
//     foreign key of the table to itself, which writes into the rows that
//     reference a row to update: the keys that facts name, or, when the read
//     of facts failed, any such key. An update writes no default itself.
//
// A column without a default that nothing names, which only a run without
// the checks of a plan meets, gets the advice to give it a value.
func (lt *loadedTable) ownNullAdvice(err *pgconn.PgError, verb string, facts writeFacts) string {
	col := err.ColumnName
	m, _ := lt.meta.column(col)
	head := fmt.Sprintf("the %s wrote NULL into column %q of table %s, which does not allow it, through ", verbNoun(verb), col, lt.meta.name)
	trigger := "a trigger of the " + verbNoun(verb)
	findTrigger := "find the trigger among those that the plan names, and change it"
	referencing := "change or remove the rows that reference the rows to update first, or declare those rows with the values that they reference; " +
		"if it stops again, " + findTrigger
	given := lt.declares(col) || verb == "insert into" && slices.ContainsFunc(lt.c.onInsert, func(c insertColumn) bool { return c.name == col })
	switch {
	case m.generated:
		return head + "the expression of the generated column, from the other values of the row: " +
			"change the declared values that the expression reads, or the expression; " +
			"if it stops again, find what writes those values, such as a trigger that the plan names, and change it"
	case verb == "update" && !facts.known:
		return head + "an action of a foreign key of the table to itself that references a row to update, " +
			"ON UPDATE SET NULL, or SET DEFAULT with a default that is NULL or missing, or through " + trigger + ": " + referencing
	case verb == "update" && len(facts.selfKeys) > 0:
		keys := make([]string, len(facts.selfKeys))
		for i, k := range facts.selfKeys {
			keys[i] = fmt.Sprintf("ON UPDATE SET NULL of foreign key %q of the table to itself", k)
			if i < len(facts.selfActions) && facts.selfActions[i] == "d" {
				keys[i] = fmt.Sprintf("ON UPDATE SET DEFAULT of foreign key %q of the table to itself, with a default that is NULL or missing", k)
			}
		}
		return head + strings.Join(keys, ", or ") + ", in a row that references a row to update, or through " + trigger + ": " + referencing
	case verb == "update":
		return head + trigger + ", since the update writes no NULL itself, and no foreign key of the table to itself sets the column ON UPDATE: " + findTrigger
	case given:
		return head + trigger + ", since each row to insert gives the column a value: " + findTrigger
	case m.hasDefault:
		return head + "the default of the column or of its domain, since neither the declaration nor on_insert names the column, or through " + trigger + ": " +
			fmt.Sprintf("declare the column, give it a value in on_insert of [tables.%s] in %s, or give it a default that is not NULL in the schema; if it stops again, ",
				strconv.Quote(lt.meta.name.String()), lt.settingsFile) + findTrigger
	}
	return fmt.Sprintf("column %q gets no value: declare the column, or give it a default", col)
}

// owns reports whether the table of err, which PostgreSQL names by its
// schema and its name, is the table or one of its partitions.
func (lt *loadedTable) owns(err *pgconn.PgError) bool {
	name := declaration.TableName{Schema: err.SchemaName, Name: err.TableName}
	if err.SchemaName == "" {
		name.Schema = lt.meta.name.Schema
	}
	return name == lt.meta.name || slices.Contains(lt.meta.partitions, name)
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
		which, it = fmt.Sprintf("a column of table %s has a domain over this domain", table), "it"
	case 1:
		which, it = fmt.Sprintf("column %s of table %s has this domain", columns[0], table), "it"
	default:
		which, it = fmt.Sprintf("columns %s of table %s have this domain", joinAnd(columns), table), "one of them"
	}
	own := fmt.Sprintf("%s, and a row that the %s writes holds NULL in %s", which, verbNoun(verb), it)
	// An update writes the declared values alone.
	ownWay := "declare a value of the column in every row"
	other := "a trigger wrote NULL into a column of this domain in another table"
	otherWay := "change the trigger"
	if verb == "insert into" {
		declare := "declare the column with a value in every row"
		if len(columns) > 1 {
			declare = "declare each of them with a value in every row"
		}
		ownWay = declare + fmt.Sprintf(", give it a value in on_insert of [tables.%s] in %s, or give it a default in the schema",
			strconv.Quote(table.String()), lt.settingsFile)
	} else {
		other = "an action of a foreign key that references a row to " + strings.TrimSuffix(verb, " from") +
			", as ON " + strings.ToUpper(strings.TrimSuffix(verb, " from")) + " SET NULL, or a trigger, wrote NULL into a column of this domain in another table"
		otherWay = "change or remove the rows that reference the rows to " + strings.TrimSuffix(verb, " from") +
			" first, or declare those rows with the values that they reference"
	}
	if len(columns) == 0 {
		// PostgreSQL names no table in the error of a domain, and no column
		// of the table has this domain.
		return other + ", or " + own + ": " + otherWay + ", or " + ownWay
	}
	return own + ", or " + other + ": " + ownWay + ", or " + otherWay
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
	// adviceAfterLoss is true when the error of a lost connection wraps
	// this one and gives betweenAdvice at the end of its line, so this one
	// leaves it out (Session.lost, ADR-0072).
	adviceAfterLoss bool
	// hint is a hint of kortopi on a cause that it cannot be sure of, after
	// what PostgreSQL said, as the event triggers that can have fired for a
	// statement that is a DDL command (nameCommandTriggers).
	hint string
}

// refersToMissing reports whether err is a foreign key that refuses a row
// that the write verb on the table writes, for a reference that finds no
// row, rather than a row that the write deletes or changes while other rows
// reference it. The table of the error is the referencing table, or a
// partition of it.
func (lt *loadedTable) refersToMissing(err *pgconn.PgError, verb string) bool {
	return err.Code == foreignKeyViolation && (verb == "insert into" || verb == "update" && lt.owns(err))
}

// Error returns the statement, what PostgreSQL said, and the advice, on one
// line: a detail or a hint that PostgreSQL writes on several lines, as the
// detail of a deadlock names each process on a line of its own, has its
// lines joined with spaces. An error message that did not come from
// PostgreSQL gets betweenAdvice in place of the advice, which reads it as
// one of PostgreSQL by its SQLSTATE (ADR-0070), unless the error of a lost
// connection gives it after the loss (adviceAfterLoss).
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
	if e.hint != "" {
		b.WriteString(" (hint: " + e.hint + ")")
	}
	advice := e.advice
	switch {
	case fromPostgreSQL(e.err):
	case e.adviceAfterLoss:
		advice = ""
	default:
		advice = betweenAdvice
	}
	if advice != "" {
		b.WriteString(": " + advice)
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
		"declare the referenced row too, if it is missing, declare %s for table %s, with the values that the references hold, "+
		"make the key reference the match key of table %s, which the declaration holds, or correct the reference",
		ref.name, key, columns, strings.TrimPrefix(columns, "its "), ref.name, ref.name)
}

// stillReferencedRow says what to do about a deletion that a foreign key
// refuses, when the rows to delete are not known.
const stillReferencedRow = "the row is still referenced by other rows: change or remove those rows first, or keep the row in the declaration"

// deferredForeignKey says what a foreign key that fails when its deferred
// check runs found.
const deferredForeignKey = "a row refers to a row that does not exist, or a deleted row is still referenced"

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
		if verb == "commit" {
			return "a deferred foreign key failed at the commit: " + deferredForeignKey
		}
		switch {
		case verb == "delete from":
			return stillReferencedRow
		case verb == "update" && err.TableName != table.Name:
			return referencedUpdateAdvice(err)
		}
		return "a row refers to a row that does not exist: declare the referenced row too, or correct the reference"
	case restrictViolation:
		// A foreign key RESTRICT refuses only a row that rows still
		// reference, which the statement deletes or whose referenced values
		// it changes, and the table of the error is the referencing table,
		// also when it is the table itself. It never waits for the commit:
		// at the commit, a constraint trigger deferred to the commit made the
		// change, and the advice of a deferred key would not hold.
		switch verb {
		case "delete from":
			return stillReferencedRow
		case "update":
			return referencedUpdateAdvice(err)
		}
		return ""
	case uniqueViolation:
		return deferredUniqueAdvice()
	case exclusionViolation:
		return deferredExclusionAdvice()
	case checkViolation:
		return "a row that the apply writes breaks a CHECK constraint of the table: change the value that breaks it"
	case notNullViolation:
		return fmt.Sprintf("column %q gets no value: declare the column, or give it a default", err.ColumnName)
	case "42501":
		return "the role lacks a privilege that the statement needs: grant it to the role"
	}
	return ""
}

// referencedUpdateAdvice says what to do about an update that a foreign key
// of another table refuses: the row to update is declared, and the update
// changes the values that the key references.
func referencedUpdateAdvice(err *pgconn.PgError) string {
	return fmt.Sprintf("the update changes the values of a row that rows of table %s still reference through foreign key %q: "+
		"change or remove those rows first, or declare the row with the values that they reference",
		declaration.TableName{Schema: err.SchemaName, Name: err.TableName}, err.ConstraintName)
}

// deferredUniqueAdvice says what to do about a violation of a unique key
// other than the match key in a statement that is not a write of the apply,
// such as the commit, after every write of the apply.
func deferredUniqueAdvice() string {
	return "two rows hold the same value of a unique key that is deferred to the commit, after the writes of the apply: " +
		"change the declared value, or the row of the database that holds it"
}

// deferredExclusionAdvice is deferredUniqueAdvice for an exclusion
// constraint.
func deferredExclusionAdvice() string {
	return "two rows conflict under an exclusion constraint that is deferred to the commit, after the writes of the apply: " +
		"change the declared values, or the row of the database that conflicts with them"
}

// uniqueAdvice says where the other row of a violation of a unique key other
// than the match key in the write verb may come from, and what to do, by the
// mode of the table, what the plan counted, and what the catalogs tell of
// index, the index of the key. An apply inserts the rows of a table before
// it updates them, and deletes last. PostgreSQL checks a unique key that is
// not DEFERRABLE as each row is written, so two rows of an update cannot
// swap its values, and one that is DEFERRABLE at the end of the statement. A
// row that another transaction wrote after the apply read the table can
// always be the other row.
//
// The ways out are those that the kind of the key and the mode of the table
// allow; whether one fits the rows at hand is for the operator to judge. A
// unique key that can match rows, which the catalogs of the plan hold by its
// index (keyIndexes), has columns, not expressions, is not partial, and is
// not DEFERRABLE: rows can be matched by it when the declaration names its
// columns and they are NOT NULL, as a match key needs, and it can be created
// again as a DEFERRABLE constraint when no foreign key references it, which
// facts tell. Another index offers neither, and kortopi does not know its
// columns.
func (lt *loadedTable) uniqueAdvice(verb, index string, facts writeFacts) string {
	if verb == "delete from" {
		return "the deletion wrote a value of a unique key that another row holds: ON DELETE SET NULL or SET DEFAULT of a foreign key " +
			"set a column of the key in a row that references a row to delete, or a trigger of the deletion wrote the row: " +
			"change the rows that reference the rows to delete first, or the default of the column, or keep the rows to delete in the declaration"
	}
	columns, plain := lt.meta.keyIndexes[index]
	var undeclared []string
	matchable := plain
	for _, name := range columns {
		if !slices.ContainsFunc(slices.Concat(lt.c.key, lt.c.compare), func(c column) bool { return c.name == name }) {
			undeclared = append(undeclared, name)
		}
		if m, ok := lt.meta.column(name); !ok || !m.notNull {
			matchable = false
		}
	}
	matchable = matchable && len(undeclared) == 0
	deferrable := plain && facts.known && !facts.referenced
	head := "another row already holds the value of a unique key other than the match key: the row may be "
	if verb == "insert into" {
		causes := append(lt.laterRows(verb), "another declared row")
		ways := []string{"change the declared value"}
		switch {
		case !plain:
			causes = append(causes, "another row to insert, with a declared value, a value of on_insert, or the default of a column that the declaration does not name")
			ways = []string{"change the value that the rows give the key"}
		case len(undeclared) > 0:
			given, change := lt.givenValues(undeclared)
			causes = append(causes, given...)
			ways = change
		}
		if matchable {
			ways = append(ways, "match the rows by that key")
		}
		ways = append(ways, lt.changeFirst("value")+", and then declare the new row", concurrentWay)
		return head + joinOr(append(causes, concurrentRow)) + ": " + joinOr(ways)
	}
	causes := []string{"another declared row that holds the same value"}
	ways := []string{"give each declared row a value of its own"}
	if !facts.known || !facts.deferrable {
		causes = append(causes, "a declared row whose value of the key the update changes too, as when declared rows swap their values or pass them on, "+
			lt.rowByRow(facts, "the key"))
		ways = append(ways, "change rows that swap or pass on their values in two applies, the first of which gives them values that no row holds")
		if deferrable {
			ways = append(ways, "create the key again as DEFERRABLE, which PostgreSQL then checks at the end of the statement")
		}
	}
	ways = append(ways, lt.changeFirst("value"), concurrentWay)
	return head + joinOr(append(append(causes, lt.laterRows(verb)...), concurrentRow)) + ": " + joinOr(ways)
}

// A row that another transaction wrote after the apply read the table is a
// cause of a violation of a unique key or an exclusion constraint that
// nothing rules out, and running the apply again its way out.
const (
	concurrentRow = "a row that another transaction wrote after the apply read the table"
	concurrentWay = "run the apply again, if another transaction wrote it"
)

// givenValues names where the values of the columns of names, which the
// declaration does not name, come from in a row to insert, as causes, and
// how to change them, as ways out: on_insert, which gives every row to
// insert one value; a generated column, which PostgreSQL computes from the
// other columns; and the default of the column, which gives every row one
// value when it is a constant, or a value that a stored row holds when it
// takes it from a sequence that is behind the values of the table.
func (lt *loadedTable) givenValues(names []string) (causes, ways []string) {
	var fromOnInsert, generated, identities, defaults []string
	for _, name := range names {
		switch m, _ := lt.meta.column(name); {
		case slices.ContainsFunc(lt.c.onInsert, func(c insertColumn) bool { return c.name == name }):
			fromOnInsert = append(fromOnInsert, name)
		case m.generated:
			generated = append(generated, name)
		case m.identityAlways:
			identities = append(identities, name)
		default:
			defaults = append(defaults, name)
		}
	}
	columns := func(names []string) string {
		return plural(int64(len(names)), "column ", "columns ") + quotedAnd(names)
	}
	if len(fromOnInsert) > 0 {
		causes = append(causes, fmt.Sprintf("another row to insert, which gets the same value of on_insert of [tables.%s] in %s for %s",
			strconv.Quote(lt.meta.name.String()), lt.settingsFile, columns(fromOnInsert)))
		ways = append(ways, "declare "+columns(fromOnInsert)+" with a value of its own in each row")
	}
	if len(generated) > 0 {
		causes = append(causes, "another row whose declared values give generated "+columns(generated)+" the same value")
		ways = append(ways, "change the declared values that generated "+columns(generated)+" "+plural(int64(len(generated)), "is", "are")+" computed from")
	}
	if len(identities) > 0 {
		// A row cannot give such a column a value of its own.
		causes = append(causes, "a stored row that holds the value that the sequence of identity "+columns(identities)+", which is GENERATED ALWAYS, gives, "+
			"as it does when it is behind the values that the table holds")
		ways = append(ways, "move the sequence beyond the values that the table holds")
	}
	if len(defaults) > 0 {
		causes = append(causes, "a row that holds the value that the default of "+columns(defaults)+", which the declaration does not name, gives: "+
			"another row to insert, when the default gives every row the same value, or a stored row, when it takes the value from a sequence "+
			"that is behind the values that the table holds")
		ways = append(ways, "declare "+columns(defaults)+" with a value of its own in each row, or move the sequence beyond the values that the table holds")
	}
	return causes, ways
}

// quotedAnd joins names, each quoted, with joinAnd.
func quotedAnd(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = strconv.Quote(n)
	}
	return joinAnd(quoted)
}

// exclusionAdvice is uniqueAdvice for an exclusion constraint, which no
// foreign key references.
func (lt *loadedTable) exclusionAdvice(verb string, facts writeFacts) string {
	if verb == "delete from" {
		return "the deletion wrote values that conflict with another row under an exclusion constraint: ON DELETE SET NULL or SET DEFAULT of a foreign key " +
			"set a column of the constraint in a row that references a row to delete, or a trigger of the deletion wrote the row: " +
			"change the rows that reference the rows to delete first, or the default of the column, or keep the rows to delete in the declaration"
	}
	head := "another row already holds values that conflict with the row under the exclusion constraint: the row may be "
	if verb == "insert into" {
		ways := []string{"change the declared values", lt.changeFirst("values") + ", and then declare the new row", concurrentWay}
		return head + joinOr(append(lt.laterRows(verb), "another declared row", concurrentRow)) + ": " + joinOr(ways)
	}
	causes := []string{"another declared row whose values conflict with it"}
	ways := []string{"give the declared rows values that do not conflict"}
	if !facts.known || !facts.deferrable {
		causes = append(causes, "a declared row whose values the update changes too, as when declared rows swap their values or pass them on, "+
			lt.rowByRow(facts, "the constraint"))
		ways = append(ways, "change rows that swap or pass on their values in two applies, the first of which gives them values that conflict with no row")
		if facts.known {
			ways = append(ways, "create the constraint again as DEFERRABLE, which PostgreSQL then checks at the end of the statement")
		}
	}
	ways = append(ways, lt.changeFirst("values"), concurrentWay)
	return head + joinOr(append(append(causes, lt.laterRows(verb)...), concurrentRow)) + ": " + joinOr(ways)
}

// rowByRow says why an update fails on rows that swap their values of what,
// a unique key or an exclusion constraint: PostgreSQL checks it for each row
// as the update writes it, when it is not DEFERRABLE, which facts tell or do
// not.
func (lt *loadedTable) rowByRow(facts writeFacts, what string) string {
	if facts.known {
		return "which fails because " + what + " is not DEFERRABLE, so PostgreSQL checks it for each row as the update writes it"
	}
	return "which fails when " + what + " is not DEFERRABLE, as PostgreSQL then checks it for each row as the update writes it"
}

// laterRows names the rows besides the declared rows of the write verb that
// can hold a value that it writes, as far as the plan shows them: those that
// a later update of the apply changes, when the plan has rows to update, and
// those that the declaration lacks, which mode sync deletes later and the
// other modes leave in place, when the plan has such rows, or could not
// count them. Any update can change a value of a key, also of a column that
// it does not write: a generated column, a trigger, or ON UPDATE CASCADE
// does.
func (lt *loadedTable) laterRows(verb string) []string {
	var rows []string
	if verb == "insert into" && lt.updates > 0 {
		rows = append(rows, "one that this apply updates later, since an apply inserts before it updates")
	}
	switch {
	case lt.sync && lt.deletes > 0:
		rows = append(rows, "one that this apply deletes later, with --allow-delete, or leaves in place, without it")
	case !lt.sync && lt.undeclared:
		rows = append(rows, fmt.Sprintf("a stored row that the declaration lacks, which mode %s leaves in place", lt.mode()))
	}
	return rows
}

// changeFirst says how to change or delete, before the apply, the other row
// that holds what, the value or the values, by the mode of the table: an
// apply of mode sync deletes it with --allow-delete, one of mode upsert can
// only change it, and one of mode insert can do neither.
func (lt *loadedTable) changeFirst(what string) string {
	switch {
	case lt.sync:
		return fmt.Sprintf("change or delete that row in an earlier apply (declare its new %s, or remove it from the declaration and apply with --allow-delete)", what)
	case lt.updating:
		return fmt.Sprintf("change or delete that row first (declare its new %s in an earlier apply, or delete it with a statement of your own)", what)
	}
	return "change or delete that row first, with a statement of your own"
}

// mode names the mode of the table.
func (lt *loadedTable) mode() string {
	switch {
	case lt.sync:
		return "sync"
	case lt.updating:
		return "upsert"
	}
	return "insert"
}

// joinOr joins items with commas and a last "or": "a", "a or b", or "a, b,
// or c".
func joinOr(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " or " + items[1]
	}
	return strings.Join(items[:len(items)-1], ", ") + ", or " + items[len(items)-1]
}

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
