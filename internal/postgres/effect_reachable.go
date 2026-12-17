package postgres

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// This file holds the check that the relations that the deletions of an
// apply can reach, and the declared tables, are after the deletions as they
// were before the first deletion (ADR-0063).
//
// The relations, the set, are the tables of the walk, with rows to delete or
// the referencing table of a foreign key that the walk met, and every
// relation of their partition trees, from the partitioned table at the top
// down, also the partitions that the deletions do not touch; the tables of
// allow_unplanned_changes and their partitions; and the declared tables and
// their partitions, which the comparison before the commit reads by their
// names. The transaction of the apply reads them by their OIDs before the
// first deletion, with the locks in ACCESS EXCLUSIVE mode that it holds, and
// again after the deletions and the constraints deferred to the commit.
//
// Both reads see the snapshot of the apply and what the transaction wrote,
// so the rows of the catalogs differ between them only where the transaction
// wrote: a version of a row that the first read saw and the second does not
// is one that the transaction deleted or replaced, and a row that only the
// second sees is one that it inserted. So a relation of the set that it
// dropped, a partition that it detached or attached, and a name that it
// changed show as such. But the transaction writes a new version of a row on
// the newest version, which another session may have committed after the
// snapshot: the transaction then sees two versions of the row, the one of
// its snapshot, which the other session replaced, and its own, which holds
// what the other session changed, a name among it. So the reads take the
// newest version that the transaction sees, and a name that differs while
// the version of the first read is still there may come from another
// session: the check says so, and names the transaction alone where it cannot
// be another session.
//
// A row that the transaction writes can also point to a row that the
// snapshot does not show at all: a relation that it moves into a schema, or
// attaches to a partitioned table, that another session created after the
// snapshot. The reads join such a row as missing, and keep the relation: the
// system cache names the schema or the partitioned table, and a schema whose
// row the first read did not see has no version to compare.
//
// A lock in ACCESS EXCLUSIVE mode on a relation of the set that the
// transaction did not hold before the first deletion is one that a trigger, a
// rule, or a constraint trigger deferred to the commit took while the
// deletions ran, or an event trigger that the temporary table of a deletion
// fires, as TRUNCATE, LOCK TABLE in its default mode, and many changes of the
// definition of a table do, and the errors name all four (byTransaction,
// findWhat): the apply stops on it too, but for the relations
// of allow_unplanned_changes, where a trigger may empty or refresh the
// relation on purpose. The counts there see the rows that the transaction
// deletes, updates, and inserts, and a TRUNCATE or a refresh that sets them
// below those of the first deletion (ADR-0053), but not a change of the
// definition, which passes. pg_locks is no catalog, and the snapshot does not
// apply to it; a block of a trigger that rolls back gives up the locks that
// it took. The locks are those of the backend of the apply alone: work that a
// trigger hands to another session, which commits with the apply, is not
// seen.

// byTransaction names what can change or lock a relation, or an object of
// the schema of a table, in the transaction of an apply while it runs, in
// the errors of the checks after the deletions (ADR-0063, ADR-0082): a
// trigger, a rule, or a constraint trigger deferred to the commit, which the
// writes of the apply fire, or an event trigger on DDL commands, which the
// temporary tables of the apply fire, as the temporary table of the rows of
// each deletion does.
const byTransaction = "a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger"

// runAgain is the first step of the advice of an error that cannot tell a
// change of another session from one of the transaction of the apply: a
// change of another session does not come back in the next apply, and one
// of the transaction does.
const runAgain = "run the apply again, and make schema changes before an apply, not while it runs; if it stops again, "

// findWhat returns the advice of an error of what byTransaction did: to find
// what does it, among the triggers, the rules, and the constraint triggers
// of the table that the error names and of the other tables, and the event
// triggers on DDL commands, and to change it. It is the one list of the
// places to look of these errors.
func findWhat(does string) string {
	return "find what " + does + ", among the triggers, the rules, and the constraint triggers of that table and of others, " +
		"and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it"
}

// rowVersion identifies a version of a row of a catalog, by its ctid and its
// xmin, as text. No version that the transaction saw is pruned while it runs,
// so no other version takes its place.
type rowVersion struct{ ctid, xmin string }

// reachableRelation is a relation of the set, as the transaction saw it
// before the first deletion.
type reachableRelation struct {
	oid  uint32
	name declaration.TableName
	// namespace is the OID of the schema of the relation.
	namespace uint32
	// row and namespaceRow are the versions of the rows of the relation in
	// pg_class and of its schema in pg_namespace that the first read saw;
	// namespaceRow is empty where it saw no version of the row of the schema,
	// which another session created after the snapshot.
	row, namespaceRow rowVersion
	// parent is the partitioned table above the relation, or 0, and
	// parentName its name.
	parent     uint32
	parentName declaration.TableName
	// view is true for a materialized view, which allow_unplanned_changes
	// can name.
	view bool
	// compared is true for a relation whose schema the comparison after the
	// deletions compares (ADR-0048): a table of the walk, or a partition of
	// one at any depth. declared is true for a declared table or a partition
	// of one, and setting for a table of allow_unplanned_changes or a
	// partition of one.
	compared, declared, setting bool
}

// noun names the kind of the relation in an error.
func (r reachableRelation) noun() string {
	if r.view {
		return "materialized view"
	}
	return "table"
}

// countsWhy says why the apply holds a relation whose counts it reads after
// the deletions.
const countsWhy = "whose counts the apply reads after the deletions"

// why says, in an error, why the apply holds the relation.
func (r reachableRelation) why() string {
	switch {
	case r.compared:
		return "whose schema decides what the deletions do"
	case r.declared:
		return "whose rows the apply compares with the declaration after the deletions"
	}
	return countsWhy
}

// reachableNow is a relation of the set as the transaction sees it after the
// deletions.
type reachableNow struct {
	// present is true when the transaction sees a version of the row of the
	// relation in pg_class, and kept when it still sees the version that the
	// first read saw. exists is true when the system cache, which holds the
	// newest catalogs and what the transaction wrote, finds the relation.
	present, kept, exists bool
	name                  declaration.TableName
	namespace             uint32
	// namespaceKept is true when the transaction still sees the version of
	// the row of the schema of the first read, or when the first read saw
	// none.
	namespaceKept bool
	// parentKept is true when the relation had no parent, or is still a
	// partition of the parent of the first read; parent is the newest, or 0,
	// and parentName its name.
	parentKept bool
	parent     uint32
	parentName declaration.TableName
}

// addedPartition is a partition of a relation of the set that the first read
// did not see.
type addedPartition struct {
	name   declaration.TableName
	parent uint32
}

// exclusiveLocks holds the relations, and the schemas, that the transaction
// holds a lock in ACCESS EXCLUSIVE mode on, by their OIDs.
type exclusiveLocks struct {
	relations, schemas map[uint32]bool
}

// newest orders the versions of a row of the catalog of alias that the
// transaction sees, and keeps the newest. The transaction sees two where
// another session replaced the row after the snapshot, and the transaction
// then replaced the version of the other session: the version of the
// snapshot, which holds the other session in xmax, and its own, which holds
// none, unless a block of the transaction that rolled back replaced it
// again. The age of xmin, the transaction that wrote the version, comes next:
// the own one is the youngest.
func newest(alias string) string {
	return " ORDER BY " + alias + ".xmax::pg_catalog.text = '0' DESC, pg_catalog.age(" + alias + ".xmin) LIMIT 1"
}

// cachedNamesSQL selects the names of the object oid of the catalog, a
// relation of pg_class or a schema of pg_namespace, from the system cache, as
// an array: the schema and the name of a relation, or the name of a schema,
// or NULL where the cache does not find the object. The snapshot of the apply
// does not show a row that another session committed after it, such as the
// row of a schema or of a partitioned table that the other session created,
// but the transaction can write a row that points to it, as a move of a
// relation into that schema, or an attach of a table to that partitioned
// table, does. The system cache holds the newest catalogs and what the
// transaction wrote, and names it.
func cachedNamesSQL(catalog, oid string) string {
	return `(pg_catalog.pg_identify_object_as_address('pg_catalog.` + catalog + `'::pg_catalog.regclass, ` + oid + `, 0)).object_names`
}

// relationSQL selects the newest version of the row of the relation oid in
// pg_class, with the newest of its schema in pg_namespace, as the columns
// relkind, relispartition, relnamespace, nspname, relname, row_ctid,
// row_xmin, nsp_ctid, and nsp_xmin. It selects no row where the transaction
// sees no version of the row of the relation. Where it sees one, but no
// version of the row of its schema, which another session created after the
// snapshot, the system cache names the schema, and the version of its row is
// empty. The queries look each relation up by the indexes of the catalogs,
// so that a plan of the server cannot compare thousands of relations with
// thousands of rows.
func relationSQL(oid string) string {
	return `SELECT c.relkind, c.relispartition, c.relnamespace,
			COALESCE(n.nspname, ` + cachedNamesSQL("pg_namespace", "c.relnamespace") + `[1], c.relnamespace::pg_catalog.text) AS nspname,
			c.relname, c.row_ctid, c.row_xmin, COALESCE(n.nsp_ctid, '') AS nsp_ctid, COALESCE(n.nsp_xmin, '') AS nsp_xmin
		FROM (SELECT c.relkind, c.relispartition, c.relnamespace, c.relname::pg_catalog.text AS relname,
				c.ctid::pg_catalog.text AS row_ctid, c.xmin::pg_catalog.text AS row_xmin
			FROM pg_catalog.pg_class AS c WHERE c.oid = ` + oid + newest("c") + `) AS c
		LEFT JOIN LATERAL (SELECT n.nspname::pg_catalog.text AS nspname, n.ctid::pg_catalog.text AS nsp_ctid, n.xmin::pg_catalog.text AS nsp_xmin
			FROM pg_catalog.pg_namespace AS n WHERE n.oid = c.relnamespace` + newest("n") + `) AS n ON true`
}

// parentSQL selects the table above the relation oid, by the newest row of
// pg_inherits of the relation, as the columns parent, nspname, and relname.
// A partition has one row there, of its partitioned table, and a child of
// inheritance one or more, of tables of other kinds: the caller joins it
// only for a relation whose own row says that it is a partition,
// relispartition, and not by the kind of the parent, whose row the snapshot
// may not show. The transaction sees two rows where another session detached
// the partition after the snapshot, and the transaction attached it since.
// The parent is named by its row, or by the system cache where the
// transaction sees no version of it, as for a partitioned table that another
// session created after the snapshot, and that the transaction attached the
// relation to.
func parentSQL(oid string) string {
	return `SELECT h.inhparent AS parent,
			COALESCE(r.nspname, ` + cachedNamesSQL("pg_class", "h.inhparent") + `[1], '') AS nspname,
			COALESCE(r.relname, ` + cachedNamesSQL("pg_class", "h.inhparent") + `[2], '') AS relname
		FROM (SELECT h.inhparent FROM pg_catalog.pg_inherits AS h WHERE h.inhrelid = ` + oid + newest("h") + `) AS h
		LEFT JOIN LATERAL (` + relationSQL("h.inhparent") + `) AS r ON true`
}

// reachableSQL returns the query that reads the set from the tables of the walk, $1, the tables of
// allow_unplanned_changes, $2, and the declared tables, $3: up from each
// table of the walk to the partitioned table at the top of its tree, then
// down from every relation found so far, and from each table of the setting
// and each declared table, to the partitions at every depth, by pg_inherits,
// which the snapshot shows with what the transaction wrote, and no function
// that reads the system cache, which names a schema or a parent alone. A
// relation below a table of the walk is compared, below a declared table
// declared, and below a table of the setting of the setting.
func reachableSQL() string {
	return `WITH RECURSIVE up(relid) AS (
		SELECT g.oid FROM pg_catalog.unnest($1::pg_catalog.oid[]) AS g(oid)
		UNION
		SELECT h.inhparent FROM up
		JOIN pg_catalog.pg_inherits AS h ON h.inhrelid = up.relid
		WHERE EXISTS (SELECT FROM pg_catalog.pg_class AS p WHERE p.oid = h.inhparent AND p.relkind = 'p')
	), down(relid, root) AS (
		SELECT r.relid, r.root FROM (
			SELECT up.relid, 't'::pg_catalog.text AS root FROM up
			UNION SELECT g.oid, 'c' FROM pg_catalog.unnest($1::pg_catalog.oid[]) AS g(oid)
			UNION SELECT g.oid, 's' FROM pg_catalog.unnest($2::pg_catalog.oid[]) AS g(oid)
			UNION SELECT g.oid, 'd' FROM pg_catalog.unnest($3::pg_catalog.oid[]) AS g(oid)
		) AS r
		UNION
		SELECT h.inhrelid, down.root FROM down
		JOIN pg_catalog.pg_inherits AS h ON h.inhparent = down.relid
		WHERE EXISTS (SELECT FROM pg_catalog.pg_class AS p WHERE p.oid = down.relid AND p.relkind = 'p')
	), reached AS (
		SELECT relid, pg_catalog.bool_or(root = 'c') AS compared, pg_catalog.bool_or(root = 'd') AS declared,
			pg_catalog.bool_or(root = 's') AS setting
		FROM down GROUP BY relid
	)
	SELECT reached.relid, r.relnamespace, r.nspname, r.relname, r.relkind = 'm', r.row_ctid, r.row_xmin, r.nsp_ctid, r.nsp_xmin,
		COALESCE(p.parent, 0::pg_catalog.oid), COALESCE(p.nspname, ''), COALESCE(p.relname, ''),
		reached.compared, reached.declared, reached.setting
	FROM reached
	CROSS JOIN LATERAL (` + relationSQL("reached.relid") + `) AS r
	LEFT JOIN LATERAL (` + parentSQL("reached.relid") + `) AS p ON r.relispartition`
}

// readReachable reads, before the first deletion, the relations of the set,
// which checkReachable reads again after them: the tables of the last walk of
// Effects and their trees, the tables of allow_unplanned_changes that
// Unplanned found, and the declared tables, with their partitions.
func (s *Session) readReachable(ctx context.Context) ([]reachableRelation, error) {
	declared := make([]uint32, 0, len(s.loaded))
	for _, lt := range s.loaded {
		if lt.meta.oid != 0 {
			declared = append(declared, lt.meta.oid)
		}
	}
	rows, err := s.tx.Query(ctx, reachableSQL(), s.effectRelations, s.unplannedOIDs, declared)
	if err != nil {
		return nil, fmt.Errorf("read the tables that the deletions can reach: %w", err)
	}
	defer rows.Close()
	var out []reachableRelation
	for rows.Next() {
		var r reachableRelation
		if err := rows.Scan(&r.oid, &r.namespace, &r.name.Schema, &r.name.Name, &r.view, &r.row.ctid, &r.row.xmin,
			&r.namespaceRow.ctid, &r.namespaceRow.xmin, &r.parent, &r.parentName.Schema, &r.parentName.Name,
			&r.compared, &r.declared, &r.setting); err != nil {
			return nil, fmt.Errorf("read the tables that the deletions can reach: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the tables that the deletions can reach: %w", err)
	}
	return out, nil
}

// exclusiveLocksSQL selects the relations and the schemas of the database
// that the transaction holds a lock in ACCESS EXCLUSIVE mode on, whether
// each is a schema, and its OID, where filter, a condition on the OID,
// holds.
func exclusiveLocksSQL(filter string) string {
	return `SELECT l.locktype = 'object', COALESCE(l.relation, l.objid)
		FROM pg_catalog.pg_locks AS l
		WHERE l.pid = pg_catalog.pg_backend_pid() AND l.granted AND l.mode = 'AccessExclusiveLock'
			AND l.database = (SELECT d.oid FROM pg_catalog.pg_database AS d WHERE d.datname = pg_catalog.current_database())
			AND (l.locktype = 'relation' OR l.locktype = 'object' AND l.classid = 'pg_catalog.pg_namespace'::pg_catalog.regclass AND l.objsubid = 0)
			AND ` + filter
}

// readExclusiveLocks reads the relations and the schemas of the database that
// the transaction holds a lock in ACCESS EXCLUSIVE mode on.
func (s *Session) readExclusiveLocks(ctx context.Context) (exclusiveLocks, error) {
	locks := exclusiveLocks{relations: make(map[uint32]bool), schemas: make(map[uint32]bool)}
	rows, err := s.tx.Query(ctx, exclusiveLocksSQL("true"))
	if err != nil {
		return exclusiveLocks{}, fmt.Errorf("read the locks of the transaction: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var schema bool
		var oid uint32
		if err := rows.Scan(&schema, &oid); err != nil {
			return exclusiveLocks{}, fmt.Errorf("read the locks of the transaction: %w", err)
		}
		if schema {
			locks.schemas[oid] = true
		} else {
			locks.relations[oid] = true
		}
	}
	if err := rows.Err(); err != nil {
		return exclusiveLocks{}, fmt.Errorf("read the locks of the transaction: %w", err)
	}
	return locks, nil
}

// checkReachable returns an error, after the deletions and the constraints
// deferred to the commit, when a relation of the set, as readReachable read
// it before the first deletion, is gone from the transaction of the apply,
// has another name, schema, or partitioned table above it there, has a
// partition that it did not have, or is locked in ACCESS EXCLUSIVE mode by
// the transaction, which did not hold that lock then (reachableChange).
//
// It reads again the schema that decides what the deletions do, which
// PrepareDeletes read before the first write, and adds what the transaction
// changed of it (transactionFindings).
func (s *Session) checkReachable(ctx context.Context) error {
	var objects []reachableFinding
	if s.schemaBefore != nil {
		after, err := s.readSchema(ctx, s.schemaBefore.relations)
		if err != nil {
			return fmt.Errorf("the check after the deletions, which compares the schema of the tables that they reach, failed, so the apply stops, and nothing was changed: "+
				"read the foreign keys, the triggers, the rules, and the partitions of the tables in the snapshot of the apply: %w", err)
		}
		s.schemaAfter = &after
		objects = transactionFindings(*s.schemaBefore, after)
	}
	if len(s.reachable) == 0 {
		return reachableChange(nil, nil, nil, exclusiveLocks{}, exclusiveLocks{}, objects)
	}
	now, err := s.readReachableAgain(ctx)
	if err != nil {
		return err
	}
	added, err := s.addedPartitions(ctx)
	if err != nil {
		return err
	}
	locks, err := s.readExclusiveLocks(ctx)
	if err != nil {
		return err
	}
	return reachableChange(s.reachable, now, added, s.reachableLocks, locks, objects)
}

// reachableAgainSQL returns the query of readReachableAgain, from the OIDs of
// the relations, $1, the versions of their rows, $2 and $3, the OIDs of their
// schemas, $4, the versions of the rows of these, $5 and $6, and the OIDs of
// their partitioned tables, $7. The schema of a relation whose row the first
// read did not see, and named by the system cache, has an empty version,
// which counts as kept: the transaction cannot have replaced a version that
// it did not see then, and a name of the schema that differs is told by the
// lock on the schema alone.
func reachableAgainSQL() string {
	return `SELECT g.oid, r.relname IS NOT NULL,
			EXISTS (SELECT FROM pg_catalog.pg_class AS k WHERE k.oid = g.oid AND k.ctid::pg_catalog.text = g.row_ctid AND k.xmin::pg_catalog.text = g.row_xmin),
			pg_catalog.pg_table_is_visible(g.oid) IS NOT NULL,
			COALESCE(r.relnamespace, 0::pg_catalog.oid), COALESCE(r.nspname, ''), COALESCE(r.relname, ''),
			g.nsp_ctid = '' OR EXISTS (SELECT FROM pg_catalog.pg_namespace AS k
				WHERE k.oid = g.nsp AND k.ctid::pg_catalog.text = g.nsp_ctid AND k.xmin::pg_catalog.text = g.nsp_xmin),
			g.parent = 0 OR EXISTS (SELECT FROM pg_catalog.pg_inherits AS h WHERE h.inhrelid = g.oid AND h.inhparent = g.parent),
			COALESCE(p.parent, 0::pg_catalog.oid), COALESCE(p.nspname, ''), COALESCE(p.relname, '')
		FROM ROWS FROM (pg_catalog.unnest($1::pg_catalog.oid[]), pg_catalog.unnest($2::pg_catalog.text[]), pg_catalog.unnest($3::pg_catalog.text[]),
			pg_catalog.unnest($4::pg_catalog.oid[]), pg_catalog.unnest($5::pg_catalog.text[]), pg_catalog.unnest($6::pg_catalog.text[]),
			pg_catalog.unnest($7::pg_catalog.oid[])) AS g(oid, row_ctid, row_xmin, nsp, nsp_ctid, nsp_xmin, parent)
		LEFT JOIN LATERAL (` + relationSQL("g.oid") + `) AS r ON true
		LEFT JOIN LATERAL (` + parentSQL("g.oid") + `) AS p ON r.relispartition`
}

// readReachableAgain reads the relations of the set by their OIDs after the
// deletions. A relation that the transaction dropped has no version of its
// row that the transaction sees, but where another session replaced the row
// after the snapshot, the version of the snapshot stays: the system cache,
// pg_table_is_visible, which gives NULL for a relation that it does not find,
// then tells it.
func (s *Session) readReachableAgain(ctx context.Context) (map[uint32]reachableNow, error) {
	n := len(s.reachable)
	oids, namespaces, parents := make([]uint32, n), make([]uint32, n), make([]uint32, n)
	rowCtids, rowXmins, nspCtids, nspXmins := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	for i, r := range s.reachable {
		oids[i], namespaces[i], parents[i] = r.oid, r.namespace, r.parent
		rowCtids[i], rowXmins[i], nspCtids[i], nspXmins[i] = r.row.ctid, r.row.xmin, r.namespaceRow.ctid, r.namespaceRow.xmin
	}
	rows, err := s.tx.Query(ctx, reachableAgainSQL(), oids, rowCtids, rowXmins, namespaces, nspCtids, nspXmins, parents)
	if err != nil {
		return nil, fmt.Errorf("read the tables that the deletions can reach again: %w", err)
	}
	defer rows.Close()
	out := make(map[uint32]reachableNow, n)
	for rows.Next() {
		var oid uint32
		var r reachableNow
		if err := rows.Scan(&oid, &r.present, &r.kept, &r.exists, &r.namespace, &r.name.Schema, &r.name.Name,
			&r.namespaceKept, &r.parentKept, &r.parent, &r.parentName.Schema, &r.parentName.Name); err != nil {
			return nil, fmt.Errorf("read the tables that the deletions can reach again: %w", err)
		}
		out[oid] = r
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the tables that the deletions can reach again: %w", err)
	}
	return out, nil
}

// reachableCheck reads one relation of the set again in the batch of a
// write, before the pick of a deletion after the first, which finds the
// table by its name: a trigger of an earlier deletion of the apply may have
// renamed it, moved it to another schema, dropped it, or renamed its schema,
// and the pick then fails with an error of PostgreSQL that names no cause,
// such as relation "app.a" does not exist (ADR-0082). The read runs in the
// round trip of the write, so it costs none of its own, and the pick that
// fails ends the transaction, which can read nothing after it.
type reachableCheck struct {
	relation reachableRelation
	// now is the relation as the read saw it, and locks the locks in ACCESS
	// EXCLUSIVE mode of the transaction on it and on its schema; read is
	// true once both came.
	now        reachableNow
	locks      exclusiveLocks
	read, held bool
}

// reachableCheck returns the check of the relation oid, or nil where the
// first read did not see it.
func (s *Session) reachableCheck(oid uint32) *reachableCheck {
	for _, r := range s.reachable {
		if r.oid == oid {
			return &reachableCheck{relation: r, locks: exclusiveLocks{relations: make(map[uint32]bool), schemas: make(map[uint32]bool)}}
		}
	}
	return nil
}

// statements returns the reads of the check: the query of readReachableAgain
// for the relation alone, and the locks of the transaction on it and on its
// schema, each with its parameters as text.
func (c *reachableCheck) statements() []batchStatement {
	r := c.relation
	oids := func(oids ...uint32) []byte {
		parts := make([]string, len(oids))
		for i, oid := range oids {
			parts[i] = strconv.FormatUint(uint64(oid), 10)
		}
		return []byte("{" + strings.Join(parts, ",") + "}")
	}
	texts := func(v string) []byte {
		return []byte(`{"` + strings.ReplaceAll(strings.ReplaceAll(v, `\`, `\\`), `"`, `\"`) + `"}`)
	}
	what := "read table " + r.name.String() + " again before the pick of its rows to delete"
	return []batchStatement{
		{
			what: what, sql: reachableAgainSQL(),
			params: [][]byte{
				oids(r.oid), texts(r.row.ctid), texts(r.row.xmin),
				oids(r.namespace), texts(r.namespaceRow.ctid), texts(r.namespaceRow.xmin), oids(r.parent),
			},
			read: c.readRelation,
		},
		{
			what: "read the locks of the transaction on table " + r.name.String() + " before the pick of its rows to delete",
			sql:  exclusiveLocksSQL("COALESCE(l.relation, l.objid) = ANY ($1::pg_catalog.oid[])"), params: [][]byte{oids(r.oid, r.namespace)},
			read: c.readLocks,
		},
	}
}

// readRelation reads the row of the query of readReachableAgain, in text.
func (c *reachableCheck) readRelation(res *pgconn.Result) {
	if len(res.Rows) != 1 || len(res.Rows[0]) != 12 {
		return
	}
	row := res.Rows[0]
	flag := func(i int) bool { return string(row[i]) == "t" }
	oid := func(i int) uint32 {
		n, _ := strconv.ParseUint(string(row[i]), 10, 32)
		return uint32(n)
	}
	c.now = reachableNow{
		present: flag(1), kept: flag(2), exists: flag(3), namespace: oid(4),
		name:          declaration.TableName{Schema: string(row[5]), Name: string(row[6])},
		namespaceKept: flag(7), parentKept: flag(8), parent: oid(9),
		parentName: declaration.TableName{Schema: string(row[10]), Name: string(row[11])},
	}
	c.read = true
}

// readLocks reads the rows of exclusiveLocksSQL, in text.
func (c *reachableCheck) readLocks(res *pgconn.Result) {
	for _, row := range res.Rows {
		if len(row) != 2 {
			return
		}
		n, err := strconv.ParseUint(string(row[1]), 10, 32)
		if err != nil {
			return
		}
		if string(row[0]) == "t" {
			c.locks.schemas[uint32(n)] = true
		} else {
			c.locks.relations[uint32(n)] = true
		}
	}
	c.held = true
}

// explain returns the explain of the pick: where the pick finds no relation
// of the name of the table, as also where its schema has another name, and
// the check read the relation first, the error of reachableChange, which says
// what the transaction or another session did to it, with baseline, the
// locks before the first deletion, among the findings after which the name
// finds no relation: a drop, a rename, a move to another schema, or a rename
// of the schema (reachableFinding.lost). Another finding, as a lock alone, or
// a partition detached or attached, leaves the name of the table to the
// relation, so it explains no such error, which can come from another
// relation, such as one that an event trigger reads: the pick keeps its own.
func (c *reachableCheck) explain(baseline exclusiveLocks) func(*pgconn.PgError) error {
	return func(err *pgconn.PgError) error {
		if !c.read || !c.held || err.Code != undefinedTable {
			return nil
		}
		found := reachableFindings([]reachableRelation{c.relation}, map[uint32]reachableNow{c.relation.oid: c.now}, nil, baseline, c.locks, nil)
		f, ok := firstFinding(slices.DeleteFunc(found, func(f reachableFinding) bool { return !f.lost }))
		if !ok {
			return nil
		}
		return f.err
	}
}

// addedPartitions returns the partitions of the relations of the set that
// are not in it. The first read walked down from every relation of the set,
// so every partition of one that it saw is in the set: such a partition is
// one that the transaction attached or created since, also in a schema that
// another session created after the snapshot. A relation that comes into a
// tree of the set above it, as the transaction attaches a table at the top
// of a tree to another, comes with a relation of the set that has another
// partitioned table above it, which reachableChange names.
func (s *Session) addedPartitions(ctx context.Context) ([]addedPartition, error) {
	oids := make([]uint32, len(s.reachable))
	for i, r := range s.reachable {
		oids[i] = r.oid
	}
	rows, err := s.tx.Query(ctx, `WITH reached(oid) AS (SELECT g.oid FROM pg_catalog.unnest($1::pg_catalog.oid[]) AS g(oid))
		SELECT DISTINCT h.inhparent, r.nspname, r.relname
		FROM pg_catalog.pg_inherits AS h
		CROSS JOIN LATERAL (`+relationSQL("h.inhrelid")+`) AS r
		WHERE h.inhparent IN (SELECT oid FROM reached) AND h.inhrelid NOT IN (SELECT oid FROM reached)
			AND EXISTS (SELECT FROM pg_catalog.pg_class AS p WHERE p.oid = h.inhparent AND p.relkind = 'p')`, oids)
	if err != nil {
		return nil, fmt.Errorf("read the partitions of the tables that the deletions can reach: %w", err)
	}
	defer rows.Close()
	var out []addedPartition
	for rows.Next() {
		var a addedPartition
		if err := rows.Scan(&a.parent, &a.name.Schema, &a.name.Name); err != nil {
			return nil, fmt.Errorf("read the partitions of the tables that the deletions can reach: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the partitions of the tables that the deletions can reach: %w", err)
	}
	return out, nil
}

// The ranks of what reachableChange finds, in the order of the error: what
// the transaction of the apply did, from a relation that it dropped to one
// that it locked, with a change of an object of the schema of a table before
// a lock, which the change can explain, as DROP TRIGGER takes that lock; then
// a name, or an object, that it or another session changed, which the check
// cannot tell apart; then a name that another session changed.
const (
	rankGone = iota
	rankChanged
	rankAdded
	rankObject
	rankLocked
	rankUnclear
	rankOther
)

// reachableFinding is what reachableChange found of one relation. lost is
// true where the name of the relation before the first deletion finds no
// relation since: the relation was dropped, renamed, or moved to another
// schema, or its schema was renamed.
type reachableFinding struct {
	rank int
	name declaration.TableName
	err  error
	lost bool
}

// reachableChange returns the error of the first that it finds of the
// relations of before, which the first read saw, now, which the second read
// saw of them, added, the partitions of them that the first read did not
// see, and the locks of the transaction before the first deletion, baseline,
// and now. By rank, then by the name before the first deletion, or the name
// of an added partition:
//
//   - a relation that the transaction dropped, the highest of its tree that
//     is gone, as DROP TABLE of a partitioned table drops its partitions with
//     it: no version of its row is left, or the transaction holds a lock in
//     ACCESS EXCLUSIVE mode on it, which a drop takes, and the system cache
//     does not find it. No other session can drop a relation that the
//     transaction holds that lock on;
//   - a relation that the transaction renamed, moved to another schema,
//     detached, or attached to another partitioned table, or whose schema it
//     renamed: the version of the row of the first read is gone, or a row of
//     pg_inherits came or went;
//   - a partition that the transaction attached or created;
//   - a relation that the transaction holds a lock in ACCESS EXCLUSIVE mode
//     on, and did not before the first deletion, but one of
//     allow_unplanned_changes, and one that has a finding of its own;
//   - a relation, or a schema, whose name differs while the version of the
//     first read is still there, which another session replaced after the
//     snapshot, and that the transaction holds a lock in ACCESS EXCLUSIVE
//     mode on: the transaction or the other session changed the name;
//   - the same without such a lock, which a rename, a move, and a rename of a
//     schema take: another session changed the name.
//
// objects are what the transaction changed of the schema of the tables that
// the deletions reach (transactionFindings), which come with their ranks.
func reachableChange(before []reachableRelation, now map[uint32]reachableNow, added []addedPartition, baseline, locks exclusiveLocks,
	objects []reachableFinding,
) error {
	if f, ok := firstFinding(reachableFindings(before, now, added, baseline, locks, objects)); ok {
		return f.err
	}
	return nil
}

// reachableFindings returns every finding of reachableChange, unordered.
func reachableFindings(before []reachableRelation, now map[uint32]reachableNow, added []addedPartition, baseline, locks exclusiveLocks,
	objects []reachableFinding,
) []reachableFinding {
	byOID := make(map[uint32]reachableRelation, len(before))
	for _, r := range before {
		byOID[r.oid] = r
	}
	gone := func(r reachableRelation) bool {
		n := now[r.oid]
		return !n.present || !n.exists && locks.relations[r.oid]
	}
	var found []reachableFinding
	add := func(rank int, name declaration.TableName, err error) {
		found = append(found, reachableFinding{rank: rank, name: name, err: err})
	}
	// lose adds a finding after which the name of the relation finds no
	// relation.
	lose := func(rank int, name declaration.TableName, err error) {
		found = append(found, reachableFinding{rank: rank, name: name, err: err, lost: true})
	}
	for _, r := range before {
		n := now[r.oid]
		if gone(r) {
			// A partition of a relation that is gone went with it.
			if p, ok := byOID[r.parent]; !ok || !gone(p) {
				lose(rankGone, r.name, r.goneError())
			}
			continue
		}
		// A lock alone comes for a relation that nothing else came for: the
		// error of a name that the transaction or another session changed
		// names the lock too.
		was := len(found)
		moved, renamed := n.namespace != r.namespace, n.name.Name != r.name.Name
		if moved || renamed {
			switch {
			case !n.kept:
				lose(rankChanged, r.name, r.renamedError(n.name, moved, renamed))
			case locks.relations[r.oid]:
				lose(rankUnclear, r.name, r.unclearError(n.name, moved, renamed))
			default:
				lose(rankOther, r.name, r.otherRenamedError(n.name, moved, renamed))
			}
		}
		if !moved && n.name.Schema != r.name.Schema {
			switch {
			case !n.namespaceKept:
				lose(rankChanged, r.name, r.schemaRenamedError(n.name.Schema))
			case locks.schemas[r.namespace]:
				lose(rankUnclear, r.name, r.unclearSchemaError(n.name.Schema))
			default:
				lose(rankOther, r.name, otherSessionError(fmt.Sprintf("it renamed schema %s to %s", r.name.Schema, n.name.Schema)))
			}
		}
		if !n.parentKept || n.parent != 0 && n.parent != r.parent {
			add(rankChanged, r.name, r.parentError(n))
		}
		if len(found) == was && locks.relations[r.oid] && !baseline.relations[r.oid] && !r.setting {
			add(rankLocked, r.name, r.lockedError())
		}
	}
	for _, a := range added {
		p := byOID[a.parent]
		add(rankAdded, a.name, addedError(a.name, p.name))
	}
	return append(found, objects...)
}

// firstFinding returns the first of found by rank, then by name, and of two
// alike the one that comes first in found, and whether found holds one.
func firstFinding(found []reachableFinding) (reachableFinding, bool) {
	if len(found) == 0 {
		return reachableFinding{}, false
	}
	first := found[0]
	for _, f := range found[1:] {
		if cmp.Or(cmp.Compare(f.rank, first.rank), cmp.Compare(f.name.Schema, first.name.Schema), cmp.Compare(f.name.Name, first.name.Name)) < 0 {
			first = f
		}
	}
	return first, true
}

// goneError is the error of the relation, which the transaction of the apply
// dropped while the apply ran.
func (r reachableRelation) goneError() error {
	if r.compared {
		return droppedError(r.name)
	}
	return goneError(r.noun(), r.name, r.why())
}

// goneCountsError is the error of a relation whose counts the apply reads
// after the deletions, and that the transaction of the apply dropped while
// the apply ran: a relation of a tree that the deletions reach, or a table
// of allow_unplanned_changes or one of its partitions.
func goneCountsError(noun string, name declaration.TableName) error {
	return goneError(noun, name, countsWhy)
}

// goneError is the error of a relation that the transaction of the apply
// dropped while the apply ran, and that the apply holds for why.
func goneError(noun string, name declaration.TableName, why string) error {
	return fmt.Errorf("%s %s, %s, is gone from the transaction of the apply: %s dropped it while the apply ran, "+
		"so the apply cannot tell what the transaction did there, and nothing was written: %s", noun, name, why, byTransaction, findWhat("drops "+noun+" "+name.String()))
}

// renamedWhat says what a rename, a move to another schema, or both did to
// the relation, and what does it.
func (r reachableRelation) renamedWhat(moved, renamed bool) (did, does string) {
	switch {
	case moved && renamed:
		return "renamed it and moved it to another schema", "renames " + r.noun() + " " + r.name.String() + " and moves it to another schema"
	case moved:
		return "moved it to another schema", "moves " + r.noun() + " " + r.name.String() + " to another schema"
	}
	return "renamed it", "renames " + r.noun() + " " + r.name.String()
}

// renamedError is the error of the relation, which the transaction of the
// apply renamed, moved to another schema, or both, while the apply ran, so
// that it is now there. The commit would keep a change of the schema that no
// plan showed.
func (r reachableRelation) renamedError(now declaration.TableName, moved, renamed bool) error {
	did, does := r.renamedWhat(moved, renamed)
	return fmt.Errorf("%s %s, %s, is named %s in the transaction of the apply: %s %s while the apply ran, so nothing was written: %s",
		r.noun(), r.name, r.why(), now, byTransaction, did, findWhat(does))
}

// unclearError is the error of the relation, which has another name or
// schema in the transaction of the apply, which holds a lock in ACCESS
// EXCLUSIVE mode on it, while another session replaced its row after the
// snapshot: either may have renamed it or moved it.
func (r reachableRelation) unclearError(now declaration.TableName, moved, renamed bool) error {
	did, does := r.renamedWhat(moved, renamed)
	return fmt.Errorf("%s %s, %s, is named %s in the transaction of the apply, which holds a lock in ACCESS EXCLUSIVE mode on it, "+
		"and another session changed the %s after the apply began, so the apply cannot tell whether the other session %s, or %s did, "+
		"and nothing was written: %s%s", r.noun(), r.name, r.why(), now, r.noun(), did, byTransaction, runAgain, findWhat(does))
}

// schemaRenamedError is the error of the relation, whose schema the
// transaction of the apply renamed to schema while the apply ran.
func (r reachableRelation) schemaRenamedError(schema string) error {
	now := declaration.TableName{Schema: schema, Name: r.name.Name}
	return fmt.Errorf("%s %s, %s, is named %s in the transaction of the apply: %s renamed schema %s to %s while the apply ran, so nothing was written: %s",
		r.noun(), r.name, r.why(), now, byTransaction, r.name.Schema, schema, findWhat("renames schema "+r.name.Schema))
}

// unclearSchemaError is the error of the relation, whose schema has the
// name schema in the transaction of the apply, which holds a lock in ACCESS
// EXCLUSIVE mode on the schema, while another session replaced the row of
// the schema after the snapshot: either may have renamed it.
func (r reachableRelation) unclearSchemaError(schema string) error {
	now := declaration.TableName{Schema: schema, Name: r.name.Name}
	return fmt.Errorf("%s %s, %s, is named %s in the transaction of the apply, which holds a lock in ACCESS EXCLUSIVE mode on its schema, "+
		"and another session changed the schema after the apply began, so the apply cannot tell whether the other session renamed schema %s to %s, "+
		"or %s did, and nothing was written: %s%s", r.noun(), r.name, r.why(), now, r.name.Schema, schema, byTransaction, runAgain,
		findWhat("renames schema "+r.name.Schema))
}

// otherRenamedError is the error of the relation, which another session
// renamed, moved to another schema, or both, after the snapshot, as the
// transaction of the apply sees it after it replaced the row of the relation
// itself.
func (r reachableRelation) otherRenamedError(now declaration.TableName, moved, renamed bool) error {
	what := fmt.Sprintf("it renamed %s %s to %s", r.noun(), r.name, now)
	switch {
	case moved && renamed:
		what = fmt.Sprintf("it renamed %s %s and moved it to schema %s, as %s", r.noun(), r.name, now.Schema, now)
	case moved:
		what = fmt.Sprintf("it moved %s %s to schema %s", r.noun(), r.name, now.Schema)
	}
	return otherSessionError(what)
}

// otherSessionError is the error of a change of the schema, what, that
// another session made after the snapshot, to a relation of the set.
func otherSessionError(what string) error {
	return fmt.Errorf("another session changed the schema while the apply ran: %s after the apply began, which the plan does not show: "+
		"the apply stops before its commit, and nothing was changed: run the apply again, and make schema changes before an apply, not while it runs", what)
}

// parentError is the error of the relation, which the transaction of the
// apply detached from its partitioned table, attached to another, or both,
// while the apply ran, as it is now.
func (r reachableRelation) parentError(now reachableNow) error {
	switch {
	case now.parentKept:
		return fmt.Errorf("%s %s, %s, is a partition of table %s in the transaction of the apply, which it was not before the first deletion: "+
			"%s attached it while the apply ran, so nothing was written: %s",
			r.noun(), r.name, r.why(), now.parentName, byTransaction, findWhat(fmt.Sprintf("attaches %s %s to table %s", r.noun(), r.name, now.parentName)))
	case now.parent != 0:
		return fmt.Errorf("%s %s, %s, is a partition of table %s in the transaction of the apply, and no longer of table %s: "+
			"%s detached it and attached it to table %s while the apply ran, so nothing was written: %s",
			r.noun(), r.name, r.why(), now.parentName, r.parentName, byTransaction, now.parentName,
			findWhat(fmt.Sprintf("detaches %s %s from table %s", r.noun(), r.name, r.parentName)))
	}
	return fmt.Errorf("%s %s, %s, is no longer a partition of table %s in the transaction of the apply: "+
		"%s detached it while the apply ran, so nothing was written: %s",
		r.noun(), r.name, r.why(), r.parentName, byTransaction, findWhat(fmt.Sprintf("detaches %s %s from table %s", r.noun(), r.name, r.parentName)))
}

// addedError is the error of the partition name of the table parent, a
// relation of the set, which the transaction of the apply attached or
// created while the apply ran.
func addedError(name, parent declaration.TableName) error {
	return fmt.Errorf("table %s is a partition of table %s in the transaction of the apply, which it was not before the first deletion: "+
		"%s attached it, or created it as a partition, while the apply ran, so the commit would keep a partition of table %s that no plan showed, "+
		"and nothing was written: %s", name, parent, byTransaction, parent, findWhat(fmt.Sprintf("attaches table %s to table %s, or creates it", name, parent)))
}

// lockedError is the error of the relation, which the transaction of the
// apply locked in ACCESS EXCLUSIVE mode while the apply ran.
func (r reachableRelation) lockedError() error {
	return fmt.Errorf("%s %s, %s, is locked in ACCESS EXCLUSIVE mode by the transaction of the apply, which did not hold that lock before the first deletion: "+
		"%s took it while the apply ran, as TRUNCATE, LOCK TABLE in its default mode, and many changes of the definition of a table do, "+
		"so the apply cannot tell what the transaction did to the %s, and nothing was written: %s",
		r.noun(), r.name, r.why(), byTransaction, r.noun(), findWhat(fmt.Sprintf("truncates, changes, or locks %s %s", r.noun(), r.name)))
}
