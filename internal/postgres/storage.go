package postgres

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// This file holds the check that a table that a session read is the table
// that its snapshot shows (ADR-0047).
//
// A session takes its snapshot with its first query after the begin of its
// transaction, before it holds a lock on any table that it reads. A schema
// change that rewrites a table, such as ALTER TABLE ... ALTER COLUMN ...
// TYPE, or TRUNCATE, can commit in between: the session waits for its lock,
// and then reads the new storage of the table with its older snapshot, which
// shows none of the rows that the change wrote, so the table looks empty.
// Once the session has read the table, it holds a lock that keeps such a
// change out until its transaction ends, so a check after the first read is
// final.

// readTable is a table that a session read: by the OID that the catalogs of
// its snapshot give it, and by the name with which its statements named it.
// For the table that a foreign key references (readReferences), notEnforced
// says that the catalogs of the snapshot show the key NOT ENFORCED.
type readTable struct {
	oid         uint32
	name        declaration.TableName
	notEnforced bool
	// columns are the columns that a foreign key references, in the order
	// of the key, and matchFull is true for a key MATCH FULL, for the advice
	// of a write that the key refuses (refersAdvice). Only the keys that
	// readReferences reads have them.
	columns   []string
	matchFull bool
}

// storageSQL reads, for each table of $1 and $2, the relations that hold its
// rows, each with its file, as the snapshot shows them and as the server
// uses them now:
//
//   - kind "snapshot": the table, and the partitions of a partitioned table
//     at every depth, by pg_inherits, which a query reads in the snapshot,
//     with the relfilenode of pg_class in the snapshot, its schema, and its
//     name;
//   - kind "pending": a partition whose detach the snapshot shows pending
//     (pg_inherits.inhdetachpending), with its schema and its name, and the
//     schema and the name of the partitioned table that it is a partition
//     of;
//   - kind "now": the table that the name names now, and its partitions, by
//     to_regclass and pg_partition_tree, which read the newest catalogs, with
//     the file that pg_relation_filenode gives, from the newest catalogs too;
//   - kind "name": the OID that the name names now, or NULL.
//
// Only relations with storage count: a partitioned table has none. A table
// is read with ONLY, unless it is partitioned, so the children of a table
// that inherits from it are not its rows. A partition whose detach the
// snapshot shows pending, and the partitions below it, are no relations of
// kind "snapshot": PostgreSQL leaves them out of the table in a snapshot
// that sees the detach begun, and so does pg_partition_tree, so they would
// look detached; the session stops on them instead (pendingError).
const storageSQL = `WITH RECURSIVE r AS (
		SELECT g.oid, g.name, g.i
		FROM ROWS FROM (pg_catalog.unnest($1::pg_catalog.oid[]), pg_catalog.unnest($2::pg_catalog.text[])) WITH ORDINALITY AS g(oid, name, i)
	), snap(i, relid, parent, pending, below) AS (
		SELECT r.i, r.oid, 0::pg_catalog.oid, false, false FROM r
		UNION
		SELECT s.i, h.inhrelid, s.relid, h.inhdetachpending, s.pending OR s.below FROM snap AS s
		JOIN pg_catalog.pg_class AS p ON p.oid = s.relid AND p.relkind = 'p'
		JOIN pg_catalog.pg_inherits AS h ON h.inhparent = s.relid
	), cur AS (
		SELECT r.i, pg_catalog.to_regclass(r.name) AS rel FROM r
	)
	SELECT s.i, 'snapshot', c.oid, c.relfilenode, n.nspname::pg_catalog.text, c.relname::pg_catalog.text, NULL::pg_catalog.text, NULL::pg_catalog.text
	FROM snap AS s
	JOIN pg_catalog.pg_class AS c ON c.oid = s.relid
	JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
	WHERE c.relkind = 'r' AND NOT s.pending AND NOT s.below
	UNION ALL
	SELECT s.i, 'pending', c.oid, NULL, n.nspname::pg_catalog.text, c.relname::pg_catalog.text, parentns.nspname::pg_catalog.text, parent.relname::pg_catalog.text
	FROM snap AS s
	JOIN pg_catalog.pg_class AS c ON c.oid = s.relid
	JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
	JOIN pg_catalog.pg_class AS parent ON parent.oid = s.parent
	JOIN pg_catalog.pg_namespace AS parentns ON parentns.oid = parent.relnamespace
	WHERE s.pending AND NOT s.below
	UNION ALL
	SELECT cur.i, 'now', l.relid, pg_catalog.pg_relation_filenode(l.relid), NULL, NULL, NULL, NULL
	FROM cur CROSS JOIN LATERAL (
		SELECT cur.rel::pg_catalog.oid AS relid
		UNION SELECT t.relid::pg_catalog.oid FROM pg_catalog.pg_partition_tree(cur.rel) AS t
	) AS l
	WHERE pg_catalog.pg_relation_filenode(l.relid) IS NOT NULL
	UNION ALL
	SELECT cur.i, 'name', cur.rel::pg_catalog.oid, NULL, NULL, NULL, NULL, NULL FROM cur
	ORDER BY 1, 2, 3`

// storage is what storageSQL found for one table.
type storage struct {
	// now is the OID that the name of the table names now, or 0.
	now uint32
	// snapshot holds the relations with storage of the table in the
	// snapshot, by OID, and current those that the server uses now, each
	// with its file.
	snapshot map[uint32]storedRelation
	current  map[uint32]uint32
	// pending holds the partitions of the table whose detach the snapshot
	// shows pending.
	pending []pendingPartition
}

// pendingPartition is a partition whose detach the snapshot shows pending,
// and the partitioned table that it is a partition of.
type pendingPartition struct {
	partition, parent declaration.TableName
}

// storedRelation is a relation of the table in the snapshot.
type storedRelation struct {
	filenode uint32
	name     declaration.TableName
}

// checkStorage returns an error when a table that the session has read is
// not the table that its snapshot shows: another session rewrote or
// truncated it, or a partition of it, after the snapshot, replaced it with
// another table of the same name, or attached or detached a partition of it
// (ADR-0047). What the session read from it then is not what its snapshot
// holds, and may not be what the table holds. It also returns an error when
// the snapshot shows the detach of a partition of the table pending, which a
// DETACH PARTITION ... CONCURRENTLY that did not finish leaves (pendingError,
// ADR-0064). It is one query, which reads the catalogs and changes nothing.
func (s *Session) checkStorage(ctx context.Context, tables []readTable) error {
	if len(tables) == 0 {
		return nil
	}
	found, err := s.readStorage(ctx, tables)
	if err != nil {
		return fmt.Errorf("check that the tables that the %s read are those of its snapshot: %w", s.work(), err)
	}
	for i, t := range tables {
		st := found[i]
		// A table that is not the one of the snapshot any more is what the
		// error says, whatever partitions the snapshot shows of it.
		if st.now == t.oid && len(st.pending) > 0 {
			return &pendingError{table: t.name, pending: st.pending, work: s.work(), apply: s.apply}
		}
		if cause := storageChange(t, st); cause != "" {
			return &storageError{cause: cause, work: s.work(), apply: s.apply}
		}
	}
	return nil
}

// checkAfter checks tables after a step that read them and returned err
// (ADR-0047). After a step that succeeded, it returns the error of the
// check. After a step that failed, the error of the step stays, and when the
// check finds that another session changed a table, the error says both:
// the change may be why the step failed, as a type of a column that a
// rewrite changed, or a table that is gone, makes a read fail. The change
// then takes the place of a column that the step says another session
// dropped or renamed (columnError): a table that another session replaced
// may lack a column too. An interrupt is not followed by the check.
func (s *Session) checkAfter(ctx context.Context, err error, tables []readTable) error {
	if err != nil && ctx.Err() != nil {
		return err
	}
	serr := s.checkStorage(ctx, tables)
	var changed *storageError
	switch {
	case err == nil:
		return serr
	case serr == nil || !errors.As(serr, &changed):
		return err
	}
	var column *columnError
	if errors.As(err, &column) {
		column.tableChanged = true
	}
	changed.failed = err
	return changed
}

// columnError is the error of a statement of a run that names a column of
// a table that the catalogs of the run show, and that the newest catalogs,
// which the statement reads, do not: another session dropped or renamed the
// column after the run read the catalogs, and the error says so after the
// error of the statement.
type columnError struct {
	// err is the error of the statement, with what the statement was for.
	err   error
	table declaration.TableName
	// work is what the session is for, and apply is true for an apply, whose
	// last line says that nothing was changed.
	work  string
	apply bool
	// tableChanged is true when the check after the step found that another
	// session changed the table, which the error of the check says in the
	// place of the column (checkAfter).
	tableChanged bool
}

func (e *columnError) Error() string {
	if e.tableChanged {
		return e.err.Error()
	}
	unchanged := ": nothing was changed"
	if e.apply {
		unchanged = ""
	}
	return fmt.Sprintf("%v: another session dropped or renamed a column of table %s after the %s began, which the catalogs that the %s read still show%s: "+
		"run the %s again, and make schema changes before a run of kortopi, not during one", e.err, e.table, e.work, e.work, unchanged, e.work)
}

// Unwrap returns the error of the statement.
func (e *columnError) Unwrap() error {
	return e.err
}

// columnChange returns err, the error of a statement that names columns of
// table as the catalogs of the run show them, as a columnError when
// PostgreSQL says that a column does not exist.
func (s *Session) columnChange(table declaration.TableName, err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == undefinedColumn {
		return &columnError{err: err, table: table, work: s.work(), apply: s.apply}
	}
	return err
}

// undefinedColumn is the SQLSTATE of PostgreSQL for a column that does not
// exist.
const undefinedColumn = "42703"

// readStorage runs storageSQL for tables in the transaction of s, and returns
// what it found for each table, in their order.
func (s *Session) readStorage(ctx context.Context, tables []readTable) ([]storage, error) {
	oids := make([]uint32, len(tables))
	names := make([]string, len(tables))
	for i, t := range tables {
		oids[i], names[i] = t.oid, quoteTable(t.name)
	}
	rows, err := s.tx.Query(ctx, storageSQL, oids, names)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := make([]storage, len(tables))
	for i := range found {
		found[i] = storage{snapshot: make(map[uint32]storedRelation), current: make(map[uint32]uint32)}
	}
	for rows.Next() {
		var i int
		var kind string
		var relid, filenode *uint32
		var schema, name, parentSchema, parentName *string
		if err := rows.Scan(&i, &kind, &relid, &filenode, &schema, &name, &parentSchema, &parentName); err != nil {
			return nil, err
		}
		st := &found[i-1]
		switch {
		case kind == "name" && relid != nil:
			st.now = *relid
		case kind == "snapshot" && relid != nil && filenode != nil && schema != nil && name != nil:
			st.snapshot[*relid] = storedRelation{filenode: *filenode, name: declaration.TableName{Schema: *schema, Name: *name}}
		case kind == "pending" && schema != nil && name != nil && parentSchema != nil && parentName != nil:
			st.pending = append(st.pending, pendingPartition{
				partition: declaration.TableName{Schema: *schema, Name: *name},
				parent:    declaration.TableName{Schema: *parentSchema, Name: *parentName},
			})
		case kind == "now" && relid != nil && filenode != nil:
			st.current[*relid] = *filenode
		}
	}
	return found, rows.Err()
}

// droppedError is the error of a run whose reading of the catalogs of its
// snapshot names table, while the functions that read the newest catalogs,
// such as those of the privileges, find no such table: another session
// dropped it after the snapshot, or dropped it and created another of the
// same name (ADR-0047).
func (s *Session) droppedError(table declaration.TableName) error {
	return &storageError{cause: "dropped or replaced table " + table.String(), work: s.work(), apply: s.apply, catalogs: true}
}

// constraintKey names a foreign key as an error of PostgreSQL names it: by
// the schema and the name of its table, which may be a partition, and by its
// name.
type constraintKey struct {
	schema, table, name string
}

// referencesSQL reads, in the snapshot, the foreign keys of the tables of $1
// and of their partitions at every depth:
//
//   - kind "key": a foreign key, by the schema and the name of its table and
//     its name, with the OID, the schema, and the name of the table that it
//     references, from PostgreSQL 18, whether it is NOT ENFORCED, and the
//     columns that it references and whether it is MATCH FULL;
//   - kind "storage": a relation with storage of a referenced table, the
//     table itself or a partition of it at every depth, by pg_inherits, with
//     the OID of the referenced table, its own OID, the relfilenode of
//     pg_class, its schema, and its name, as storageSQL reads them. A
//     partition whose detach the snapshot shows pending, and the partitions
//     below it, are none: PostgreSQL leaves them out of the table, and so
//     does currentStorageSQL, which reads the table after a failure, so they
//     would look detached since the snapshot.
//
// It reads the catalogs alone, with no function that needs a privilege: the
// role of an apply need not use the schema of a referenced table, whose key
// PostgreSQL checks as the owner of the table.
func referencesSQL(major int) string {
	notEnforced := "false"
	if major >= enforcedSince {
		notEnforced = "NOT co.conenforced"
	}
	return `WITH RECURSIVE t(relid) AS (
		SELECT g.oid FROM pg_catalog.unnest($1::pg_catalog.oid[]) AS g(oid)
		UNION
		SELECT h.inhrelid FROM t
		JOIN pg_catalog.pg_class AS p ON p.oid = t.relid AND p.relkind = 'p'
		JOIN pg_catalog.pg_inherits AS h ON h.inhparent = t.relid
	), k AS (
		SELECT n.nspname::pg_catalog.text AS schema, c.relname::pg_catalog.text AS name, co.conname::pg_catalog.text AS conname, co.confrelid,
			` + notEnforced + ` AS not_enforced,
			ARRAY(SELECT a.attname::pg_catalog.text
				FROM pg_catalog.unnest(co.confkey) WITH ORDINALITY AS u(attnum, n)
				JOIN pg_catalog.pg_attribute AS a ON a.attrelid = co.confrelid AND a.attnum = u.attnum
				ORDER BY u.n) AS columns,
			co.confmatchtype = 'f' AS match_full
		FROM t
		JOIN pg_catalog.pg_constraint AS co ON co.conrelid = t.relid AND co.contype = 'f'
		JOIN pg_catalog.pg_class AS c ON c.oid = co.conrelid
		JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
	), s(top, relid, pending) AS (
		SELECT DISTINCT k.confrelid, k.confrelid, false FROM k
		UNION
		SELECT s.top, h.inhrelid, s.pending OR h.inhdetachpending FROM s
		JOIN pg_catalog.pg_class AS p ON p.oid = s.relid AND p.relkind = 'p'
		JOIN pg_catalog.pg_inherits AS h ON h.inhparent = s.relid
	)
	SELECT 'key', k.schema, k.name, k.conname, k.confrelid, 0::pg_catalog.oid, 0::pg_catalog.oid,
		fn.nspname::pg_catalog.text, fc.relname::pg_catalog.text, k.not_enforced, k.columns, k.match_full
	FROM k
	JOIN pg_catalog.pg_class AS fc ON fc.oid = k.confrelid
	JOIN pg_catalog.pg_namespace AS fn ON fn.oid = fc.relnamespace
	UNION ALL
	SELECT 'storage', '', '', '', s.top, c.oid, c.relfilenode, n.nspname::pg_catalog.text, c.relname::pg_catalog.text, false,
		'{}'::pg_catalog.text[], false
	FROM s
	JOIN pg_catalog.pg_class AS c ON c.oid = s.relid
	JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
	WHERE c.relkind = 'r' AND NOT s.pending`
}

// currentStorageSQL reads, from the newest catalogs, once the transaction of
// the apply has ended, the relation $1 and its partitions at every depth, by
// pg_inherits, each with the relfilenode of pg_class and whether it has
// storage, which only an ordinary table has among them. It leaves out a
// partition whose detach is pending (pg_inherits.inhdetachpending), with the
// partitions below it: PostgreSQL leaves it out of the table, and so does
// pg_partition_tree. It finds no row for a relation that is gone, and needs
// no privilege.
//
// It is a read after a failure, so it follows the rules of those reads
// (failureFacts, ADR-0055, ADR-0064): it takes one round trip, outside a
// transaction (queryOutside), and it reads the catalogs alone, with no
// function that takes a lock on a table, as pg_partition_tree takes one on
// each partition, so a lock that another session holds on the table or a
// partition of it does not hold it up, and it qualifies every operator.
var currentStorageSQL = `WITH RECURSIVE tree(relid, pending) AS (
		SELECT c.oid, false FROM pg_catalog.pg_class AS c WHERE c.oid` + op("=") + `$1::pg_catalog.oid
		UNION
		SELECT h.inhrelid, tree.pending OR h.inhdetachpending FROM tree
		JOIN pg_catalog.pg_class AS p ON p.oid` + op("=") + `tree.relid AND p.relkind` + op("=") + `'p'
		JOIN pg_catalog.pg_inherits AS h ON h.inhparent` + op("=") + `tree.relid
	)
	SELECT tree.relid, c.relfilenode, c.relkind` + op("=") + `'r'
	FROM tree
	JOIN pg_catalog.pg_class AS c ON c.oid` + op("=") + `tree.relid
	WHERE NOT tree.pending`

// readReferences reads, once, before the first write of an apply, the tables
// that the foreign keys of the loaded tables reference, and how the snapshot
// stores them. The check of a foreign key that a write fires reads the
// referenced table in the snapshot, so a table that another session rewrote
// after the snapshot looks empty to it, and the key refuses a reference to a
// row that the table holds. Once a write failed, the transaction can no
// longer read its snapshot, so referencedChange compares with what this
// read (ADR-0047). It also reads which of the keys the snapshot shows NOT
// ENFORCED: such a key refuses a write only when another session made it
// enforced after the snapshot (ADR-0049).
func (s *Session) readReferences(ctx context.Context) error {
	if s.references != nil {
		return nil
	}
	oids := make([]uint32, 0, len(s.loaded))
	for _, name := range sortedNames(s.loaded) {
		oids = append(oids, s.loaded[name].meta.oid)
	}
	rows, err := s.tx.Query(ctx, referencesSQL(s.major), oids)
	if err != nil {
		return fmt.Errorf("read the tables that the foreign keys of the declared tables reference: %w", err)
	}
	defer rows.Close()
	references := make(map[constraintKey]readTable)
	referenced := make(map[uint32]map[uint32]storedRelation)
	for rows.Next() {
		var kind string
		var k constraintKey
		var top, relid, filenode uint32
		var schema, name string
		var notEnforced, matchFull bool
		var columns []string
		if err := rows.Scan(&kind, &k.schema, &k.table, &k.name, &top, &relid, &filenode, &schema, &name, &notEnforced, &columns, &matchFull); err != nil {
			return fmt.Errorf("read the tables that the foreign keys of the declared tables reference: %w", err)
		}
		table := declaration.TableName{Schema: schema, Name: name}
		switch kind {
		case "key":
			references[k] = readTable{oid: top, name: table, notEnforced: notEnforced, columns: columns, matchFull: matchFull}
		case "storage":
			if referenced[top] == nil {
				referenced[top] = make(map[uint32]storedRelation)
			}
			referenced[top][relid] = storedRelation{filenode: filenode, name: table}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the tables that the foreign keys of the declared tables reference: %w", err)
	}
	s.references, s.referenced = references, referenced
	return nil
}

// referencedChange returns err, the error of a write, of the check of the
// constraints deferred to the commit before it, or of the commit of an
// apply, or, when a foreign key refused it, an error that names what another
// session changed after the snapshot of the apply, before err: the table that
// the key references, whose rows the check of the key may not have seen
// (ADR-0047), or the key itself, when the snapshot shows it NOT ENFORCED: such
// a key refuses a write only once another session made it enforced, after
// the apply ordered its writes without it (ADR-0049). The transaction cannot
// read its snapshot once a statement of it failed, so the change of the table
// is found from what readReferences read in the snapshot and what the
// catalogs hold now, which a query reads once the transaction has ended:
// ended says whether it has, and otherwise referencedChange rolls it back
// first. The apply stops on err either way, and nothing was changed.
//
// The key checks the relation that it references by its OID, so the change
// is one of that relation: its storage, or its partitions, or a relation
// that is gone.
//
// The read is a read after a failure (ADR-0055, ADR-0064): it takes no lock
// on a table, it ends within failureReadWait, and ctx, the context of the
// run, ends it at an interrupt. When it cannot tell, the advice of err names
// the change as a cause that kortopi could not rule out (referenceNotKnown),
// and an interrupt that came after the failure leaves err the error of the
// apply (FailedBeforeInterruptError, which the callers give it).
//
// From PostgreSQL 18, a key RESTRICT refuses a deletion or an update with an
// error of its own (refusedByKey), which is held to the same changes as its
// error before PostgreSQL 18, that of NO ACTION: a key that the snapshot
// shows NOT ENFORCED refuses no deletion and no update either.
func (s *Session) referencedChange(ctx context.Context, err error, ended bool) error {
	var we *writeError
	if !errors.As(err, &we) || !refusedByKey(we.err) {
		return err
	}
	ref, ok := s.references[constraintKey{schema: we.err.SchemaName, table: we.err.TableName, name: we.err.ConstraintName}]
	if !ok {
		return err
	}
	readCtx, cancel := context.WithTimeout(ctx, s.readWait())
	defer cancel()
	cause, known := s.referencedStorageChange(readCtx, ref, ended)
	table := declaration.TableName{Schema: we.err.SchemaName, Name: we.err.TableName}
	switch {
	case ref.notEnforced:
		// The key alone makes the apply run again, whatever the read of the
		// table could not tell.
		return &enforcedError{cause: cause, key: we.err.ConstraintName, table: table, referenced: ref.name, err: we}
	case cause != "":
		return &referenceError{cause: cause, key: we.err.ConstraintName, table: table, referenced: ref.name, err: we}
	}
	if advice := s.refersAdvice(we, ref); advice != "" {
		we.advice = advice
	}
	if !known {
		we.advice = referenceNotKnown(we.advice, ref.name)
	}
	return err
}

// referenceNotKnown returns advice, the advice of a write that a foreign key
// refused, with the cause that the read of the referenced table after the
// failure would have ruled out, when it could not tell (referencedChange):
// another session changed that table after the snapshot of the apply, so
// that the check of the key did not see its rows. Its way out is the one of
// a referenceError.
func referenceNotKnown(advice string, referenced declaration.TableName) string {
	return fmt.Sprintf("%s; or another session rewrote, truncated, or replaced table %s, which the key references, or changed its partitions, after the apply began, "+
		"so the check of the key may not have seen its rows, which kortopi could not rule out, as it could not read the table after the failure: "+
		"if so, run the apply again, and make schema changes before a run of kortopi, not during one", advice, referenced)
}

// referencedStorageChange says what another session did to table ref, which
// a foreign key references, after the snapshot (storageChange), or returns
// nothing when the table is as the snapshot shows it. known is false when
// the session cannot tell: ctx ended, as at an interrupt or at its deadline,
// or the rollback or the read failed. It rolls the transaction back first
// unless it has ended.
func (s *Session) referencedStorageChange(ctx context.Context, ref readTable, ended bool) (cause string, known bool) {
	if ctx.Err() != nil || !ended && !s.endFailed(ctx) {
		return "", false
	}
	rows, err := s.queryOutside(ctx, currentStorageSQL, ref.oid)
	if err != nil {
		return "", false
	}
	defer rows.Close()
	st := storage{snapshot: s.referenced[ref.oid], current: make(map[uint32]uint32)}
	if st.snapshot == nil {
		st.snapshot = make(map[uint32]storedRelation)
	}
	for rows.Next() {
		var relid, filenode uint32
		var stored bool
		if err := rows.Scan(&relid, &filenode, &stored); err != nil {
			return "", false
		}
		if relid == ref.oid {
			st.now = relid
		}
		if stored {
			st.current[relid] = filenode
		}
	}
	if rows.Err() != nil {
		return "", false
	}
	return storageChange(ref, st), true
}

// storageChange says what another session did to table t after the
// snapshot, as st shows it, or returns nothing when the table is the one
// that the snapshot shows.
func storageChange(t readTable, st storage) string {
	if st.now != t.oid {
		return fmt.Sprintf("dropped, renamed, or replaced table %s", t.name)
	}
	oids := make([]uint32, 0, len(st.snapshot))
	for oid := range st.snapshot {
		oids = append(oids, oid)
	}
	// The table itself first, and then its partitions by name, so that the
	// message is the same on every run.
	slices.SortFunc(oids, func(a, b uint32) int {
		x, y := st.snapshot[a].name, st.snapshot[b].name
		return cmp.Or(-cmp.Compare(boolInt(a == t.oid), boolInt(b == t.oid)),
			cmp.Compare(x.Schema, y.Schema), cmp.Compare(x.Name, y.Name), cmp.Compare(a, b))
	})
	for _, oid := range oids {
		file, ok := st.current[oid]
		if !ok || file == st.snapshot[oid].filenode {
			continue
		}
		if oid == t.oid {
			return fmt.Sprintf("rewrote or truncated table %s", t.name)
		}
		return fmt.Sprintf("rewrote or truncated partition %s of table %s", st.snapshot[oid].name, t.name)
	}
	for _, oid := range oids {
		if _, ok := st.current[oid]; !ok {
			return fmt.Sprintf("detached or dropped a partition of table %s", t.name)
		}
	}
	for oid := range st.current {
		if _, ok := st.snapshot[oid]; !ok {
			return fmt.Sprintf("attached or created a partition of table %s", t.name)
		}
	}
	return ""
}

// boolInt returns 1 for true and 0 for false, to sort by a condition.
func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// storageError is the error of a session that read a table that is not the
// table of its snapshot.
type storageError struct {
	// cause is what another session did, as storageChange says it, with
	// the table.
	cause string
	// work is what the session is for, and apply is true for an apply, whose
	// last line says that nothing was changed.
	work  string
	apply bool
	// failed is the error of the step that read the table, when it failed:
	// the error then says both, and does not say that the change caused it.
	failed error
	// catalogs is true when the session found the change as it read the
	// catalogs, before it read the table (droppedError).
	catalogs bool
}

func (e *storageError) Error() string {
	unchanged := ": nothing was changed"
	if e.apply {
		unchanged = ""
	}
	again := fmt.Sprintf("run the %s again, and make schema changes before a run of kortopi, not during one", e.work)
	switch {
	case e.catalogs:
		return fmt.Sprintf("another session %s while the %s read the catalogs%s: %s", e.cause, e.work, unchanged, again)
	case e.failed != nil:
		return fmt.Sprintf("%v, and another session %s after the %s began, so the failure may come from that change%s: %s", e.failed, e.cause, e.work, unchanged, again)
	}
	return fmt.Sprintf("another session %s after the %s began, so what the %s read from the table may not be what it holds%s: %s",
		e.cause, e.work, e.work, unchanged, again)
}

// Unwrap returns the error of the step that failed, if any.
func (e *storageError) Unwrap() error {
	return e.failed
}

// pendingError is the error of a session that read a partitioned table
// whose snapshot shows the detach of a partition of it pending, as a DETACH
// PARTITION ... CONCURRENTLY leaves it when it was cancelled or failed, or
// before it finishes. PostgreSQL leaves such a partition out of the table,
// while the catalogs still hold it as a partition, and kortopi does not run
// on the table until the detach is finished (ADR-0064). The snapshot shows
// it so only when the detach began before it. A detach that begins later
// waits for the transactions that hold a lock on the partitioned table, and
// then for those that hold one on the partition: once the session holds such
// a lock, the detach waits for it, and the session sees the partition in the
// table; before, the detach removes the partition, and the check of the table
// finds it detached (storageError).
type pendingError struct {
	// table is the table that the session read, and pending the partitions
	// whose detach is pending, which the error names the first of by name.
	table   declaration.TableName
	pending []pendingPartition
	// work is what the session is for, and apply is true for an apply, whose
	// last line says that nothing was changed.
	work  string
	apply bool
}

func (e *pendingError) Error() string {
	pending := slices.Clone(e.pending)
	slices.SortFunc(pending, func(a, b pendingPartition) int {
		return cmp.Or(cmp.Compare(a.partition.Schema, b.partition.Schema), cmp.Compare(a.partition.Name, b.partition.Name))
	})
	first := pending[0]
	what := fmt.Sprintf("partition %s of table %s", first.partition, first.parent)
	if first.parent != e.table {
		what += fmt.Sprintf(", below table %s,", e.table)
	}
	finish := fmt.Sprintf("finish the detach with ALTER TABLE %s DETACH PARTITION %s FINALIZE, unless it still runs", quoteTable(first.parent), quoteTable(first.partition))
	if len(pending) > 1 {
		others := fmt.Sprintf("%d other partitions below table %s are", len(pending)-1, e.table)
		if len(pending) == 2 {
			others = fmt.Sprintf("1 other partition below table %s is", e.table)
		}
		what += fmt.Sprintf(" is pending detach, and %s too", others)
		finish = fmt.Sprintf("finish the detaches with ALTER TABLE %s DETACH PARTITION %s FINALIZE and the same statement for the others, unless they still run",
			quoteTable(first.parent), quoteTable(first.partition))
	} else {
		what += " is pending detach"
	}
	unchanged := ": nothing was changed"
	if e.apply {
		unchanged = ""
	}
	return fmt.Sprintf("%s: a DETACH PARTITION ... CONCURRENTLY was cancelled or failed, or has not finished yet, and PostgreSQL leaves the rows of the partition out of table %s, "+
		"while the catalogs still hold it as a partition%s: %s, and run the %s again", what, e.table, unchanged, finish, e.work)
}

// referenceError is the error of a write of an apply that a foreign key
// refused, after another session changed the table that the key references
// after the snapshot of the apply (referencedChange).
type referenceError struct {
	// cause is what another session did, as storageChange says it, key the
	// foreign key, table its table, as the error of PostgreSQL names it, and
	// referenced the table that it references.
	cause             string
	key               string
	table, referenced declaration.TableName
	err               *writeError
}

// Error names the change, and the error of PostgreSQL after it, without the
// advice of the error, which assumes that the referenced row is missing.
func (e *referenceError) Error() string {
	return fmt.Sprintf("another session %s after the apply began, and foreign key %q of table %s references table %s, "+
		"so the check of the key may not have seen its rows: run the apply again, and make schema changes before a run of kortopi, not during one: %s",
		e.cause, e.key, e.table, e.referenced, (&writeError{statement: e.err.statement, err: e.err.err}).Error())
}

// Unwrap returns the error of the write.
func (e *referenceError) Unwrap() error {
	return e.err
}

// enforcedError is the error of a write of an apply that a foreign key
// refused, which the catalogs of the snapshot of the apply show NOT
// ENFORCED: another session made the key enforced after the snapshot, or
// replaced it with a key of the same name that is enforced, and the apply
// planned and ordered its writes without the key (referencedChange,
// ADR-0049).
type enforcedError struct {
	// cause is what another session did to the table that the key
	// references, as storageChange says it, or nothing; key, table, and
	// referenced are as for referenceError.
	cause             string
	key               string
	table, referenced declaration.TableName
	err               *writeError
}

// Error names the change, and the error of PostgreSQL after it, without the
// advice of the error, which assumes that the declaration is wrong.
func (e *enforcedError) Error() string {
	also := ""
	if e.cause != "" {
		also = fmt.Sprintf(", and it also %s after the apply began, so the check of the key may not have seen the rows of table %s", e.cause, e.referenced)
	}
	return fmt.Sprintf("another session made foreign key %q of table %s, which references table %s, enforced after the apply began, "+
		"or replaced it with a key of the same name that PostgreSQL enforces, and the apply planned its writes without the key, "+
		"which its snapshot shows NOT ENFORCED%s: run the apply again, and make schema changes before a run of kortopi, not during one: %s",
		e.key, e.table, e.referenced, also, (&writeError{statement: e.err.statement, err: e.err.err}).Error())
}

// Unwrap returns the error of the write.
func (e *enforcedError) Unwrap() error {
	return e.err
}
