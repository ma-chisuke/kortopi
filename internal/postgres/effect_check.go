package postgres

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// written counts the rows of a relation that the transaction deleted,
// updated, and inserted.
type written struct {
	deleted  int64
	updated  int64
	inserted int64
}

// since returns what the transaction wrote after the counts before: the
// check after the deletions counts from the first deletion, and the check of
// the tables whose rows to delete an apply leaves in place from the first
// write (ADR-0042).
func (w written) since(before written) written {
	return written{deleted: w.deleted - before.deleted, updated: w.updated - before.updated, inserted: w.inserted - before.inserted}
}

// relationCount is what the transaction wrote in one relation, with top,
// the partitioned table at the top of the tree of the relation, or the
// relation itself, and its name, topName, its own name, and whether it is a
// materialized view.
type relationCount struct {
	written
	top           uint32
	topName, name declaration.TableName
	view          bool
}

// relationCounts holds the counts of relations by their OIDs.
type relationCounts map[uint32]relationCount

// byTop adds the counts up by the partitioned table at the top of each
// relation: PostgreSQL counts the rows of a partitioned table in its
// partitions.
func (c relationCounts) byTop() map[uint32]written {
	out := make(map[uint32]written, len(c))
	for _, r := range c {
		w := out[r.top]
		w.deleted += r.deleted
		w.updated += r.updated
		w.inserted += r.inserted
		out[r.top] = w
	}
	return out
}

// writtenRows returns the rows that the transaction deleted, updated, and
// inserted so far in each relation that is not temporary, by relation, so
// that a partition has its own counts, each with the partitioned table at
// the top of its tree, the names of both, and its kind. A relation of no
// count is left out.
func (s *Session) writtenRows(ctx context.Context) (relationCounts, error) {
	rows, err := s.tx.Query(ctx, `SELECT t.relid, r.oid, t.n_tup_del, t.n_tup_upd, t.n_tup_ins,
			rn.nspname::pg_catalog.text, r.relname::pg_catalog.text, n.nspname::pg_catalog.text, c.relname::pg_catalog.text, c.relkind = 'm'
		FROM pg_catalog.pg_stat_xact_user_tables AS t
		JOIN pg_catalog.pg_class AS c ON c.oid = t.relid
		JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
		JOIN pg_catalog.pg_class AS r ON r.oid = COALESCE(pg_catalog.pg_partition_root(t.relid)::pg_catalog.oid, t.relid)
		JOIN pg_catalog.pg_namespace AS rn ON rn.oid = r.relnamespace
		WHERE c.relpersistence <> 't' AND (t.n_tup_del > 0 OR t.n_tup_upd > 0 OR t.n_tup_ins > 0)`)
	if err != nil {
		return nil, fmt.Errorf("read the rows that the transaction deleted, updated, and inserted: %w", err)
	}
	defer rows.Close()
	out := make(relationCounts)
	for rows.Next() {
		var oid uint32
		var r relationCount
		if err := rows.Scan(&oid, &r.top, &r.deleted, &r.updated, &r.inserted,
			&r.topName.Schema, &r.topName.Name, &r.name.Schema, &r.name.Name, &r.view); err != nil {
			return nil, fmt.Errorf("read the rows that the transaction deleted, updated, and inserted: %w", err)
		}
		out[oid] = r
	}
	return out, rows.Err()
}

// CheckEffect checks, after the deletions of an apply and before its
// commit, that they did what the last call of Effects counted (ADR-0039).
// It first runs the constraints deferred to the commit, with SET CONSTRAINTS
// ALL IMMEDIATE (runDeferred), so that every check of a foreign key and every
// constraint trigger has run when it compares the schema, and none is left
// for the commit (ADR-0048). Then it checks:
//
//   - every relation that the deletions can reach, and every declared table,
//     is still there in the transaction, under the name, in the schema, and
//     below the partitioned table that it had before the first deletion,
//     with no partition that it did not have, and without a lock in ACCESS
//     EXCLUSIVE mode that the transaction did not hold then: the tables of
//     the walk, every relation of their partition trees, the tables of
//     allow_unplanned_changes with their partitions, which the lock alone
//     does not stop, and the declared tables with their partitions
//     (checkReachable, ADR-0063); and the transaction created, dropped,
//     renamed, or changed none of the foreign keys, the partitions, the
//     triggers, and the rules of the tables that the deletions reach since
//     before its first write, as two readings in it show (ADR-0082);
//   - the foreign keys, the partitions, the triggers, and the rules of the
//     tables that the deletions reach are those that the catalogs of the
//     snapshot show, by the newest catalogs, which a second session reads
//     (ADR-0048);
//   - every row that Effects counted as deleted or changed through a
//     foreign key is gone from the snapshot of the transaction, which its
//     deletion, or the new version that its change wrote, takes away;
//   - every table lost as many rows as the plan deletes from it and Effects
//     counted, and its rows were updated no fewer times than Effects counted
//     rows that SET NULL and SET DEFAULT change and that stay, and no more
//     times than one for each referencing row and foreign key that such an
//     action can change, by the counters of the rows of the transaction
//     since the first deletion, by the partitioned table at the top of each
//     relation; a table that Effects did not reach lost and changed none. In
//     a table where such an action sets a column of a partition key, a
//     changed row that moves to another partition counts as one deletion
//     and one insertion instead of an update. A table with rows to delete,
//     or whose rows Effects counted as deleted or changed, gained no
//     insertion but those of such moves, and no relation of a tree that the
//     deletions reach, or of a table of allow_unplanned_changes, has fewer
//     counts than at the first deletion, as a TRUNCATE in the transaction
//     leaves it, or a REFRESH MATERIALIZED VIEW without CONCURRENTLY (ADR-0053).
//
// The first finds a relation that a trigger, a rule, or a constraint trigger
// deferred to the commit, or an event trigger, dropped, renamed, moved,
// detached, attached, or changed in another way that takes such a lock, such
// as TRUNCATE, while the apply ran, or an object of the schema that one
// changed, and comes first, so that such a change is not named as the
// opposite change of another session in the comparison of the schema, and
// a detach, which moves the counts of a partition to another partitioned
// table, is not named as counts that differ from the plan. The second
// finds a foreign key, a partition, a trigger, or a rule that another
// session added, removed, or changed after the snapshot, which a query of
// the catalogs in the snapshot cannot see, and comes before the rest, since
// such a change explains what the others find. The third finds a row that
// another transaction deleted, or pointed at another row, after the
// snapshot, or that a trigger BEFORE DELETE or a rule of a table that the
// deletions reach kept. The fourth finds rows that a trigger or a rule of a
// table that the deletions reach made the deletions delete or change, and
// rows that one inserted into a table whose rows the deletions delete or
// change, such as a row that the plan shows as deleted, put back. A plan
// stops on the rules of the declared tables that its apply would fire
// (ADR-0038), but not on those of the other tables that a cascade reaches.
//
// A table of unplanned, which the settings name in allow_unplanned_changes,
// may lose, gain, and change rows beyond what the plan counted, and its
// partitions with it (ADR-0051): the fourth check holds it only to the least
// that the plan counted, the rows that it deletes and the rows that SET NULL
// and SET DEFAULT change. CheckEffect returns what the deletions did beyond
// the plan to each such table, sorted by name. The first three checks hold
// for it as for any table, and so does the fourth for a table whose counts
// cannot tell a row that SET NULL or SET DEFAULT moves to another partition
// from a row that a trigger deletes and another that it inserts.
func (s *Session) CheckEffect(ctx context.Context, unplanned []declaration.TableName) (_ []apply.Unplanned, err error) {
	defer s.explainWait(ctx, &err)
	if !s.apply {
		return nil, errNotApply
	}
	if s.effect == "" || !s.deletesChecked {
		return nil, nil
	}
	if err := s.runDeferred(ctx); err != nil {
		return nil, err
	}
	if err := s.checkReachable(ctx); err != nil {
		return nil, err
	}
	if err := s.checkSchema(ctx); err != nil {
		return nil, err
	}
	if err := s.checkReachedRows(ctx); err != nil {
		return nil, err
	}
	named, err := s.unplannedTops(ctx, unplanned)
	if err != nil {
		return nil, err
	}
	return s.checkWrittenRows(ctx, named, unplanned)
}

// unplannedTops returns the tables of unplanned that the snapshot shows as
// ordinary or partitioned tables that are no partitions, or as materialized
// views, by their OIDs: the
// OID of the partitioned table at the top of a relation, by which
// checkWrittenRows adds up the counts, is that of such a table.
func (s *Session) unplannedTops(ctx context.Context, unplanned []declaration.TableName) (map[uint32]declaration.TableName, error) {
	tops := make(map[uint32]declaration.TableName, len(unplanned))
	if len(unplanned) == 0 {
		return tops, nil
	}
	relations, err := s.unplannedRelations(ctx, unplanned)
	if err != nil {
		return nil, err
	}
	for _, r := range relations {
		if r.oid != 0 && r.top == (declaration.TableName{}) {
			tops[r.oid] = r.name
		}
	}
	return tops, nil
}

// deferredWhat says what the statement of runDeferred does, in its errors.
const deferredWhat = "run the constraints deferred to the commit"

// runDeferred runs, after the deletions, the constraints and the constraint
// triggers that the writes of the apply deferred to the commit, with SET
// CONSTRAINTS ALL IMMEDIATE, as a write runs: with the settings of the
// session, as the commit would run them, and the pinned settings again after
// it (ADR-0037). An apply writes nothing after it, so nothing is left to
// defer to the commit. A constraint that fails is the error of a write,
// with its advice, and nothing was changed; a foreign key that fails is
// held to what another session changed after the snapshot, as at the commit
// (referencedChange), and stays the error of the apply when an interrupt
// comes during that read (failedBefore).
func (s *Session) runDeferred(ctx context.Context) error {
	_, _, failed, _, err := s.execWrite(ctx, nil, batchStatement{what: deferredWhat, sql: "SET CONSTRAINTS ALL IMMEDIATE"})
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return fmt.Errorf("%s: %w", failed, err)
	}
	first := ctx.Err() == nil
	return failedBefore(ctx, first, s.referencedChange(ctx, deferredError(failed, pgErr), false))
}

// deferredError is the error of the statement failed of the batch of
// runDeferred. A constraint that fails at SET CONSTRAINTS gets advice that
// holds there, where every write of the apply has run, its deletions among
// them, and the advice of a write, which can assume that a later write of
// the apply changes the rows, would not: a foreign key, a unique key or a
// primary key, an exclusion constraint, and a constraint trigger, which
// raises any error. The other statements of the batch set the settings.
func deferredError(failed string, pgErr *pgconn.PgError) error {
	if failed != deferredWhat {
		return &writeError{statement: failed, err: pgErr}
	}
	after := "deferred to the commit failed when the apply checked it after every write, its deletions among them: "
	var advice string
	switch pgErr.Code {
	case "40001":
		advice = ErrConflict.Error()
	case deadlockDetected:
		advice = deadlockAdvice
	case foreignKeyViolation:
		advice = "a foreign key " + after + "a row refers to a row that does not exist, or a row that the apply deleted is still referenced: " +
			"declare the referenced row, or keep in the declaration a row that other rows reference"
	case uniqueViolation:
		advice = "a unique key or a primary key " + after + "two rows hold the same value of the key: change the declared value, or the row of the database that holds it"
	case exclusionViolation:
		advice = "an exclusion constraint " + after + "two rows conflict on it: change the declared values, or the row of the database that conflicts with them"
	default:
		// Also the refusal of a key RESTRICT, which is never deferred: a
		// constraint trigger deleted or changed a row that it refuses.
		advice = "a constraint trigger deferred to the commit failed when the apply ran it after every write, its deletions among them: " +
			"check the constraint triggers of the tables that the apply writes, and what their functions read and write"
	}
	return &writeError{statement: failed, err: pgErr, advice: advice}
}

// The SQLSTATE of PostgreSQL for a foreign key, a unique key, and an
// exclusion constraint that a statement breaks. A foreign key ON DELETE
// RESTRICT or ON UPDATE RESTRICT refuses the deletion or the update of a row
// that rows still reference with restrictViolation from PostgreSQL 18, and
// with foreignKeyViolation before it, as NO ACTION does on every version.
// undefinedTable is that of a relation that a statement names and that does
// not exist, also where its schema does not exist.
const (
	foreignKeyViolation = "23503"
	restrictViolation   = "23001"
	uniqueViolation     = "23505"
	exclusionViolation  = "23P01"
	undefinedTable      = "42P01"
)

// refusedByKey reports whether err is the error of a foreign key that
// refused a write: a reference to a row that does not exist, or a row that
// rows still reference, which a key RESTRICT reports with a SQLSTATE of its
// own from PostgreSQL 18.
func refusedByKey(err *pgconn.PgError) bool {
	return err.Code == foreignKeyViolation || err.Code == restrictViolation
}

// PrepareDeletes returns an error, before the first write of an apply that
// deletes, when the session cannot count the rows that its transaction
// deletes and updates, which CheckEffect compares with the effect of the
// deletions: with track_counts off, PostgreSQL counts none, and every
// deletion would look like one that did less than the plan counted.
//
// In the same round trip, it reads the schema that decides what the
// deletions do, as the transaction sees it before its first write, which
// CheckEffect reads again after the deletions, to tell what the transaction
// itself changed of it (ADR-0082).
func (s *Session) PrepareDeletes(ctx context.Context) (err error) {
	defer s.explainWait(ctx, &err)
	if !s.apply {
		return errNotApply
	}
	counts, err := s.readBeforeWrites(ctx)
	if err != nil || counts == "on" {
		return err
	}
	return fmt.Errorf("an apply that deletes rows needs track_counts = on, but the session has %q: "+
		"the apply checks before its commit what its deletions did by the counts of the rows that its transaction deleted and updated, "+
		"which PostgreSQL keeps only with track_counts on: apply in a session that leaves track_counts on, as it is by default", counts)
}

// trackCountsSQL reads the setting track_counts of the session: with it off,
// PostgreSQL counts none of the rows that the transaction writes, which
// writtenRows reads.
const trackCountsSQL = "SELECT pg_catalog.current_setting('track_counts')"

// trackCounts returns the setting track_counts of the session.
func (s *Session) trackCounts(ctx context.Context) (string, error) {
	var counts string
	if err := s.tx.QueryRow(ctx, trackCountsSQL).Scan(&counts); err != nil {
		return "", fmt.Errorf("read track_counts: %w", err)
	}
	return counts, nil
}

// readBeforeWrites returns the setting track_counts of the session, and
// keeps the schema of the tables of the last walk of Effects as the
// transaction sees it, in s.schemaBefore, reading both in one batch.
func (s *Session) readBeforeWrites(ctx context.Context) (string, error) {
	if len(s.effectRelations) == 0 {
		return s.trackCounts(ctx)
	}
	relations := slices.Clone(s.effectRelations)
	b := &pgx.Batch{}
	b.Queue(trackCountsSQL)
	b.Queue(schemaSQL(s.major), relations)
	br := s.tx.SendBatch(ctx, b)
	var counts string
	if err := br.QueryRow().Scan(&counts); err != nil {
		_ = br.Close()
		return "", fmt.Errorf("read track_counts: %w", err)
	}
	rows, err := br.Query()
	if err == nil {
		var before schemaReading
		if before, err = scanSchema(rows, relations); err == nil {
			s.schemaBefore = &before
		}
	}
	if cerr := br.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("read the foreign keys, the triggers, the rules, and the partitions of the tables that the deletions reach, before the first write: %w", err)
	}
	return counts, nil
}

// reachedTable is a relation through which Effects reached rows.
type reachedTable struct {
	oid         uint32
	name        declaration.TableName
	partitioned bool
}

// checkReachedRows checks that every row that Effects counted as deleted
// or changed is gone from the snapshot of the transaction.
func (s *Session) checkReachedRows(ctx context.Context) error {
	rows, err := s.tx.Query(ctx, `SELECT DISTINCT x.via, n.nspname::pg_catalog.text, c.relname::pg_catalog.text, c.relkind = 'p'
		FROM `+s.effect+` AS x
		JOIN pg_catalog.pg_class AS c ON c.oid = x.via
		JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
		WHERE x.kind OPERATOR(pg_catalog.<>) '`+kindBlocking+`'
		ORDER BY 2, 3`)
	if err != nil {
		return fmt.Errorf("read the rows that the deletions reached: %w", err)
	}
	var tables []reachedTable
	for rows.Next() {
		var r reachedTable
		if err := rows.Scan(&r.oid, &r.name.Schema, &r.name.Name, &r.partitioned); err != nil {
			rows.Close()
			return fmt.Errorf("read the rows that the deletions reached: %w", err)
		}
		tables = append(tables, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the rows that the deletions reached: %w", err)
	}
	for _, t := range tables {
		from := quoteTable(t.name)
		if !t.partitioned {
			from = "ONLY " + from
		}
		var left int64
		// The array of identities makes PostgreSQL look the rows up by them.
		if err := s.tx.QueryRow(ctx, "SELECT pg_catalog.count(*) FROM "+from+" AS "+walkRowAlias+" JOIN "+s.effect+" AS x ON x.rel OPERATOR(pg_catalog.=) "+
			walkRowAlias+".tableoid AND x.tid OPERATOR(pg_catalog.=) "+walkRowAlias+".ctid AND x.kind OPERATOR(pg_catalog.<>) '"+kindBlocking+"' "+
			"WHERE "+walkRowAlias+".ctid OPERATOR(pg_catalog.=) ANY (ARRAY(SELECT y.tid FROM "+s.effect+" AS y WHERE y.via OPERATOR(pg_catalog.=) $1 "+
			"AND y.kind OPERATOR(pg_catalog.<>) '"+kindBlocking+"'))", t.oid).Scan(&left); err != nil {
			return fmt.Errorf("check the rows of table %s that the deletions reached: %w", t.name, err)
		}
		if left > 0 {
			return fmt.Errorf("the deletions did not delete or change %d %s of table %s that the plan counted: "+
				"another transaction deleted %s or pointed %s at another row while the apply ran, or a trigger BEFORE DELETE or BEFORE UPDATE "+
				"that returns NULL or a rule of a table that the deletions reach kept %s, so nothing was written: "+
				"run the apply again, and if this happens again, check the triggers and the rules of table %s",
				left, plural(left, "row", "rows"), t.name, plural(left, "it", "them"), plural(left, "it", "them"), plural(left, "it", "them"), t.name)
		}
	}
	return nil
}

// checkWrittenRows compares the rows that the deletions deleted and changed
// in each table, by the counters of the transaction, with the rows that the
// plan deletes and that Effects counted, and returns what they did beyond
// the plan to the tables of tops, by their OIDs, which allow_unplanned_changes
// names (ADR-0051). unplanned holds the names that it gives, also of a table
// that the transaction dropped, which tops no longer holds.
func (s *Session) checkWrittenRows(ctx context.Context, tops map[uint32]declaration.TableName, unplanned []declaration.TableName) ([]apply.Unplanned, error) {
	nowRel, err := s.writtenRows(ctx)
	if err != nil {
		return nil, err
	}
	// expected holds the rows that the deletions delete and change in each
	// table, by the partitioned table at the top of each relation.
	expected := make(map[uint32]written)
	rows, err := s.tx.Query(ctx, `SELECT COALESCE(pg_catalog.pg_partition_root(x.rel)::pg_catalog.oid, x.rel),
			pg_catalog.count(*) FILTER (WHERE x.kind OPERATOR(pg_catalog.=) '`+kindDeleted+`'),
			pg_catalog.count(*) FILTER (WHERE x.kind OPERATOR(pg_catalog.=) '`+kindChanged+`')
		FROM `+s.effect+` AS x GROUP BY 1`)
	if err != nil {
		return nil, fmt.Errorf("read the rows that the deletions reached: %w", err)
	}
	for rows.Next() {
		var oid uint32
		var w written
		if err := rows.Scan(&oid, &w.deleted, &w.updated); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read the rows that the deletions reached: %w", err)
		}
		expected[oid] = w
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the rows that the deletions reached: %w", err)
	}
	for _, lt := range s.loaded {
		if lt.deletes == 0 {
			continue
		}
		w := expected[lt.top]
		w.deleted += int64(lt.deletes)
		expected[lt.top] = w
	}
	// The counts must not go back in a tree that the deletions reach, whose
	// rows they delete or change, nor in a table of tops, whose counts the
	// apply returns (ADR-0053).
	// A table of unplanned that the transaction dropped is no longer among
	// tops, which the snapshot resolves now, so its relations are guarded by
	// the name of their top at the first deletion too.
	guarded := func(b relationCount) bool {
		_, named := tops[b.top]
		return named || slices.Contains(unplanned, b.topName) || expected[b.top].deleted > 0 || expected[b.top].updated > 0
	}
	beforeRel, err := s.checkCountsGoOn(ctx, nowRel, guarded)
	if err != nil {
		return nil, err
	}
	now, before := nowRel.byTop(), beforeRel.byTop()

	oids := make([]uint32, 0, len(now)+len(expected))
	for oid := range now {
		oids = append(oids, oid)
	}
	for oid := range expected {
		if _, ok := now[oid]; !ok {
			oids = append(oids, oid)
		}
	}
	for oid := range s.effectUpdates {
		if _, ok := now[oid]; !ok {
			if _, ok := expected[oid]; !ok {
				oids = append(oids, oid)
			}
		}
	}
	slices.Sort(oids)
	// upper holds the most updates of each table: the pairs of Effects, but
	// those whose referencing rows the same statement, or one that came
	// before, deleted.
	upper := make(map[uint32]int64, len(s.effectUpdates))
	for oid, n := range s.effectUpdates {
		upper[oid] = n
	}
	for _, g := range s.effectGone {
		first, okFirst := s.deleted[g.first]
		then, okThen := s.deleted[g.then]
		if okFirst && okThen && first <= then {
			upper[g.top] -= g.pairs
		}
	}
	var beyond []apply.Unplanned
	for _, oid := range oids {
		want := expected[oid]
		most := upper[oid]
		got := now[oid].since(before[oid])
		// PostgreSQL moves a row whose partition key changes to another
		// partition, as a deletion and an insertion: each further deletion
		// must come with an insertion, and counts as one change.
		var moved int64
		gone := got.deleted == want.deleted
		if s.effectMoves[oid] {
			moved = got.deleted - want.deleted
			gone = moved >= 0 && got.inserted == moved
		}
		changes := got.updated + moved
		// In a table whose rows the deletions delete or change, the
		// insertions must be those that the plan explains (ADR-0053): one for
		// each row that SET NULL or SET DEFAULT moves to another partition,
		// which gone holds above, and none in any other such table, where an
		// insertion can put back a row that the plan shows as deleted. The
		// inserts of the apply come before its first deletion, so the counts
		// hold none of them. A table that the deletions do not reach may gain
		// rows, as a log of the deletions does.
		inserts := (want.deleted > 0 || want.updated > 0) && !s.effectMoves[oid] && got.inserted > 0
		// The counts of a table of allow_unplanned_changes may go beyond what
		// the plan counted, but not below it (ADR-0051). They are counts of the
		// database, which hold what a block of a trigger rolled back, and both
		// halves of a move between partitions, so they say nothing of the rows
		// themselves: a counted row that a trigger kept with an update leaves
		// its deletion to be made up by any other deletion that the database
		// counts. In a table where a change can move a row to another
		// partition, the counts cannot tell such a move from a row that a
		// trigger deleted and another that it inserted, so the table is held to
		// the plan.
		unplanned, named := tops[oid]
		lifted := named && !s.effectMoves[oid]
		short := got.deleted < want.deleted || changes < want.updated
		// onlyInserts is true when the insertions alone go beyond the plan.
		var onlyInserts bool
		switch {
		case lifted && !short:
			if u := (apply.Unplanned{
				Table: unplanned, Deleted: int(got.deleted - want.deleted), Inserted: int(got.inserted), Updates: int(got.updated), MostUpdates: int(most),
			}); u.Deleted > 0 || u.Inserted > 0 || u.Updates > u.MostUpdates {
				beyond = append(beyond, u)
			}
			continue
		case lifted:
			// Rows that the plan counted, and that the deletions did not delete
			// or change.
		case !gone:
			// Rows that a cascade would delete and a trigger or a rule kept,
			// or rows that the deletions reached beyond the plan.
		case changes < want.updated || changes > most:
			// Rows that the actions SET NULL and SET DEFAULT that the plan
			// counted did not change, or changes beyond them: of a trigger,
			// or a rule. A key or a partition that the catalogs of the
			// snapshot do not show stopped the apply before, in checkSchema.
		case inserts:
			// Rows that a trigger or a rule inserted into a table that the
			// deletions reach, or attempted to insert.
			onlyInserts = true
		default:
			continue
		}
		name, err := s.relationName(ctx, oid)
		if err != nil {
			return nil, err
		}
		// The counts are what the database counted for the transaction, not
		// rows that the table lost or gained, and the error says so.
		what := fmt.Sprintf("%s in table %s for the transaction, and the plan counted %d", counted(got.deleted, "deletion", "deletions"), name, want.deleted)
		allows := strconv.FormatInt(want.updated, 10)
		if most != want.updated {
			allows = fmt.Sprintf("from %d to %d", want.updated, most)
		}
		switch {
		case onlyInserts:
			what = fmt.Sprintf("%s in table %s for the transaction, and the plan counted 0", counted(got.inserted, "insertion", "insertions"), name)
		case lifted && got.deleted < want.deleted:
		case !gone && s.effectMoves[oid] && moved >= 0:
			what = fmt.Sprintf("%s and %s in table %s for the transaction, and the plan counted %s, "+
				"and one more deletion and one insertion for each row that SET NULL or SET DEFAULT moves to another partition",
				counted(got.deleted, "deletion", "deletions"), counted(got.inserted, "insertion", "insertions"), name, counted(want.deleted, "deletion", "deletions"))
		case !gone && !lifted:
		case most == 0:
			what = fmt.Sprintf("%s in table %s for the transaction, which the plan did not count", counted(changes, "update", "updates"), name)
		case s.effectMoves[oid]:
			what = fmt.Sprintf("%s in table %s for the transaction, and the plan allows %s", counted(changes, "update or move to another partition", "updates or moves to another partition"), name, allows)
		default:
			what = fmt.Sprintf("%s in table %s for the transaction, and the plan allows %s", counted(got.updated, "update", "updates"), name, allows)
		}
		// A foreign key, a partition, or disabled triggers that another
		// session added after the snapshot stopped the apply already, in
		// checkSchema (ADR-0048). The counts are those of the transaction
		// since its first deletion, which hold what the constraint triggers
		// deferred to the commit did too, of any write of the apply, since
		// runDeferred ran them first. The trigger or the rule that changed the
		// table can belong to another table, so the advice names where to
		// look for it, and, for rows beyond the plan, names the setting that
		// lets them be (ADR-0051).
		settingsFile := filepath.Join(s.dir, config.FileName)
		var setting string
		switch {
		case named && s.effectMoves[oid]:
			setting = fmt.Sprintf(": %s of %s names table %s, but SET NULL or SET DEFAULT of the deletions can move its rows to another partition, "+
				"which its counts cannot tell from a row that a trigger deletes and another that it inserts, so the apply holds it to the plan",
				config.UnplannedKey, settingsFile, name)
		case named:
			setting = fmt.Sprintf(": %s of %s names table %s, which lets the database count more deletions, updates, and insertions in it than the plan counted, but not fewer",
				config.UnplannedKey, settingsFile, name)
		case short || s.effectMoves[oid]:
			// Naming the table would not let the apply pass.
		case strings.Contains(name.Schema, ".") || strings.Contains(name.Name, "."):
			setting = fmt.Sprintf(", which %s of %s cannot name, since its name holds a dot", config.UnplannedKey, settingsFile)
		case onlyInserts && s.insertedIntoSync(oid, nowRel):
			// In a declared table of mode sync, or in a partition below one,
			// a row that the declaration lacks stops the comparison before
			// the commit, named or not (ADR-0042): naming the table lets the
			// apply pass only when no inserted row stays, as when a block
			// rolled the insertion back.
			setting = fmt.Sprintf(", or, if no row that it inserts into table %s stays, as when a block rolls the insertion back, name the table in %s of %s: "+
				"a row that stays in a declared table or partition of mode sync is one that the declaration lacks, which the comparison before the commit stops on, named or not",
				name, config.UnplannedKey, settingsFile)
		case onlyInserts:
			setting = fmt.Sprintf(", or, if it inserts rows into table %s on purpose, name the table in %s of %s", name, config.UnplannedKey, settingsFile)
		default:
			setting = fmt.Sprintf(", or, if it changes table %s on purpose, name the table in %s of %s", name, config.UnplannedKey, settingsFile)
		}
		if onlyInserts {
			// The trigger, the rule, or the constraint trigger that inserted the
			// rows can belong to any table, one that the deletions do not reach
			// too, as a trigger of a table that a trigger of the deletions
			// writes. The counts hold what a block of a trigger rolled back, so
			// the check errs on the side of stopping, and the error says so.
			return nil, fmt.Errorf("after its first deletion, the database counted %s: a trigger, a rule, or a constraint trigger deferred to the commit "+
				"inserted rows into the table, which the deletions reach, or attempted to in a block that it rolled back, which the count holds too, "+
				"so nothing was written: find the trigger, the rule, or the constraint trigger that inserts rows into table %s, "+
				"on that table or on another, and change it%s", what, name, setting)
		}
		return nil, fmt.Errorf("after its first deletion, the database counted %s: a trigger or a rule of a table that the deletions reach, "+
			"or a constraint trigger deferred to the commit, which the apply runs before this check, did other than the plan shows, "+
			"so nothing was written: check the triggers and the rules of the tables that the deletions reach, "+
			"and the constraint triggers of the tables that the apply writes, for one that changes table %s%s", what, name, setting)
	}
	slices.SortFunc(beyond, func(a, b apply.Unplanned) int {
		return cmp.Or(cmp.Compare(a.Table.Schema, b.Table.Schema), cmp.Compare(a.Table.Name, b.Table.Name))
	})
	return beyond, nil
}

// checkCountsGoOn returns the counts of the first deletion that the counts
// of now, by relation, are taken from. A TRUNCATE of a relation in the
// transaction sets its counts back, and so does a REFRESH MATERIALIZED VIEW
// without CONCURRENTLY of a view, so its deletions, updates, and insertions
// since the first deletion no longer show in them. Where guarded holds for
// the relation, in a tree that the deletions reach or of a table of
// allow_unplanned_changes, the check after the deletions cannot then tell
// what the deletions did, nor the apply count what they did beyond the plan,
// so a count below that of the first deletion is an error (ADR-0053), and so
// is such a relation that the transaction dropped, whose counts are gone.
// checkReachable finds first a relation that the transaction dropped, and
// one that it locked in ACCESS EXCLUSIVE mode while the deletions ran, as a
// TRUNCATE and a refresh do, but for a relation of allow_unplanned_changes,
// and one that it held that lock on before the first deletion, which this
// still holds. Any other relation is out of sight of the counts there, as ADR-0039 has it for
// a TRUNCATE: its counts are taken from zero, the counts since it went back,
// and a relation that the transaction dropped is left out.
func (s *Session) checkCountsGoOn(ctx context.Context, now relationCounts, guarded func(relationCount) bool) (relationCounts, error) {
	before := make(relationCounts, len(s.writtenBefore))
	for _, rel := range slices.Sorted(maps.Keys(s.writtenBefore)) {
		b := s.writtenBefore[rel]
		n, counted := now[rel]
		switch {
		case n.deleted >= b.deleted && n.updated >= b.updated && n.inserted >= b.inserted:
			before[rel] = b
			continue
		case !guarded(b):
			continue
		}
		if !counted {
			// A relation of no counts may be gone. checkReachable, which runs
			// first, names every relation of the trees and of the setting that
			// the transaction saw at the first deletion; this holds the
			// relations that the transaction wrote, by their counts, whatever
			// it saw.
			if _, err := s.relationName(ctx, rel); errors.Is(err, pgx.ErrNoRows) {
				noun := "table"
				if b.view {
					noun = "materialized view"
				}
				return nil, goneCountsError(noun, b.name)
			} else if err != nil {
				return nil, err
			}
		}
		if b.view {
			settingsFile := filepath.Join(s.dir, config.FileName)
			return nil, fmt.Errorf("after its first deletion, the database counted fewer deletions, updates, or insertions in materialized view %s for the transaction than before it, "+
				"which a REFRESH MATERIALIZED VIEW without CONCURRENTLY in the transaction does, so the apply cannot return what the transaction did there, "+
				"as %s of %s asks by naming the view, and nothing was written: take the view out of %s, which a refresh without CONCURRENTLY does not need, "+
				"since the deletions do not reach a view and the database counts only insertions for such a refresh, "+
				"or refresh the view with CONCURRENTLY, whose counts the apply reads", b.name, config.UnplannedKey, settingsFile, config.UnplannedKey)
		}
		return nil, fmt.Errorf("after its first deletion, the database counted fewer deletions, updates, or insertions in table %s for the transaction than before it, "+
			"which a TRUNCATE of the table in the transaction does, so the apply cannot check what its deletions did there, and nothing was written: "+
			"find the trigger, the rule, or the constraint trigger that empties table %s, on that table or on another, and change it", b.name, b.name)
	}
	return before, nil
}

// relationName returns the name of the relation oid, and pgx.ErrNoRows,
// wrapped, when the transaction no longer sees it.
func (s *Session) relationName(ctx context.Context, oid uint32) (declaration.TableName, error) {
	var name declaration.TableName
	if err := s.tx.QueryRow(ctx, `SELECT n.nspname::pg_catalog.text, c.relname::pg_catalog.text
		FROM pg_catalog.pg_class AS c JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
		WHERE c.oid = $1`, oid).Scan(&name.Schema, &name.Name); err != nil {
		return declaration.TableName{}, fmt.Errorf("read the name of a table that the deletions changed: %w", err)
	}
	return name, nil
}

// insertedIntoSync reports whether the transaction inserted rows since its
// first deletion, by now, its counts by relation, into a declared table of
// mode sync in the tree of the table oid, the partitioned table at the top of
// a relation or a table that is no partition: the declared table itself, a
// declared partition, or a partition below one. The counts of each relation
// are its own, so insertions into the other partitions of the tree do not
// count.
func (s *Session) insertedIntoSync(oid uint32, now relationCounts) bool {
	for _, lt := range s.loaded {
		if !lt.sync || lt.top != oid {
			continue
		}
		for _, rel := range lt.tree {
			if now[rel].inserted > s.writtenBefore[rel].inserted {
				return true
			}
		}
	}
	return false
}

// counted returns n with the singular or the plural noun, as in "2
// deletions".
func counted(n int64, one, many string) string {
	return strconv.FormatInt(n, 10) + " " + plural(n, one, many)
}
