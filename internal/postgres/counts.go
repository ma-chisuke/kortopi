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

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// PrepareWrites returns an error, before the first write of an apply, when
// the session cannot count the rows that its transaction deletes, updates,
// and inserts, which CheckCounts compares with the plan (ADR-0084): with
// track_counts off, PostgreSQL counts none, and every check would pass. It
// takes the setting that the start read of the transaction read (readStart).
//
// Then it reads, in one batch where it needs them, the partitioned table at
// the top of the tree of each declared partition that Effects did not read,
// by which CheckCounts adds up its counts, and, with deletes, the schema
// that decides what the deletions do, as the transaction sees it before its
// first write, which CheckCounts reads again after the deletions, to tell
// what the transaction itself changed of it (ADR-0082).
func (s *Session) PrepareWrites(ctx context.Context, deletes bool) (err error) {
	defer s.explainWait(ctx, &err)
	if !s.apply {
		return errNotApply
	}
	if s.trackCounts != "on" {
		return fmt.Errorf("an apply that writes rows needs track_counts = on, but the session has %q: "+
			"the apply checks before its commit that the database counted no deletion and no update beyond its plan, "+
			"and PostgreSQL keeps those counts only with track_counts on: apply in a session that leaves track_counts on, as it is by default", s.trackCounts)
	}
	return s.readBeforeWrites(ctx, deletes)
}

// CheckCounts checks, after the last write of an apply, the counts that the
// database keeps of the rows that the transaction deleted, updated, and
// inserted, from the beginning of the transaction, against the plan
// (ADR-0084).
//
// It first runs the constraints and the constraint triggers that the writes
// deferred to the commit, with SET CONSTRAINTS ALL IMMEDIATE (runDeferred),
// so that what they do is counted, and none is left for the commit. In an
// apply that deleted, it then runs the checks of what the deletions did
// (ADR-0039): every relation that the deletions can reach, and every
// declared table, is still there in the transaction as it was, and the
// transaction changed none of the schema that decides what the deletions do
// (checkReachable, ADR-0063, ADR-0082); that schema is the one of the newest
// catalogs (checkSchema, ADR-0048); and every row that Effects counted as
// deleted or changed through a foreign key is gone from the snapshot of the
// transaction (checkReachedRows). A relation that a trigger, a rule, a
// constraint trigger deferred to the commit, or an event trigger dropped,
// renamed, moved, detached, attached, or changed in another way that takes
// a lock in ACCESS EXCLUSIVE mode, as TRUNCATE does, stops the apply there,
// before its counts are read.
//
// Then it reads the counts, takes from them those of the beginning of the
// transaction (readStart), adds them up by the partitioned table at the top
// of each relation, and holds each such table to the bounds of the plan
// (countBounds): its deletions to the rows that the plan deletes from it
// and the effect of the deletions counted, and its updates to the rows that
// the updates of the apply wrote and the effect counted at least, and to the
// rows to update of the plan, the effect, and the actions ON UPDATE of its
// foreign keys at most. A table that no write reaches has no deletion and
// no update. One error names every table whose counts differ.
//
// A table of unplanned, which the settings name in allow_unplanned_changes,
// may show more deletions and updates than the plan, and any insertions,
// but not fewer than the plan counted (ADR-0051), unless an update can move
// its rows to another partition, which its counts cannot tell from a row
// that a trigger deletes and another that it inserts: such a table is held
// to the plan. CheckCounts returns what the transaction did to each such
// table beyond the plan.
//
// In an apply that deleted, the counts of the first deletion hold two more
// checks (ADR-0053): a relation of a tree that the deletions reach whose
// counts fell since, as a TRUNCATE or a refresh of a materialized view
// without CONCURRENTLY sets them back, stops the apply, while a table of
// unplanned that the deletions do not reach is reported as set back; and a
// tree that the deletions reach gained no insertion since but those of the
// rows that SET NULL or SET DEFAULT of the deletions move to another
// partition, unless the settings name it.
func (s *Session) CheckCounts(ctx context.Context, tables []apply.TableWrites, unplanned []declaration.TableName) (_ apply.Counted, err error) {
	defer s.explainWait(ctx, &err)
	if !s.apply {
		return apply.Counted{}, errNotApply
	}
	deleted := s.effect != "" && s.deletesChecked
	var now relationCounts
	var effect map[uint32]effectCount
	if deleted {
		if _, err := s.runDeferred(ctx, false); err != nil {
			return apply.Counted{}, err
		}
		if err := s.checkReachable(ctx); err != nil {
			return apply.Counted{}, err
		}
		if err := s.checkSchema(ctx); err != nil {
			return apply.Counted{}, err
		}
		if err := s.checkReachedRows(ctx); err != nil {
			return apply.Counted{}, err
		}
		if now, effect, err = s.readCountsAndEffect(ctx); err != nil {
			return apply.Counted{}, err
		}
	} else if now, err = s.runDeferred(ctx, true); err != nil {
		return apply.Counted{}, err
	}
	named := make(map[uint32]declaration.TableName, len(unplanned))
	for oid, name := range s.unplannedTops {
		if slices.Contains(unplanned, name) {
			named[oid] = name
		}
	}
	bounds := countBounds(s.countedTables(tables), effect, s.updateKeys)
	c := countCheck{s: s, now: now, bounds: bounds, named: named, unplanned: unplanned, deleted: deleted}
	return c.run(ctx, tables)
}

// effectCount is what the effect of the deletions counted in the tree of a
// partitioned table at the top, or of a table that is no partition
// (ADR-0039): the rows that it deletes, the rows that SET NULL and SET
// DEFAULT change and that stay, and the most updates that they can make;
// and whether such a change can move a row to another partition.
type effectCount struct {
	name                   declaration.TableName
	deleted, changed, most int64
	moves                  bool
}

// readCountsAndEffect reads, in one round trip, the counts of the
// transaction, and the rows that the effect of the deletions counted, by
// the partitioned table at the top of each relation, with the most updates
// and the moves of the effect.
func (s *Session) readCountsAndEffect(ctx context.Context) (relationCounts, map[uint32]effectCount, error) {
	b := &pgx.Batch{}
	b.Queue(writtenSQL)
	b.Queue(`SELECT e.top, COALESCE(n.nspname::pg_catalog.text, ''), COALESCE(c.relname::pg_catalog.text, ''), e.deleted, e.changed
		FROM (SELECT COALESCE(pg_catalog.pg_partition_root(x.rel)::pg_catalog.oid, x.rel),
				pg_catalog.count(*) FILTER (WHERE x.kind OPERATOR(pg_catalog.=) '` + kindDeleted + `'),
				pg_catalog.count(*) FILTER (WHERE x.kind OPERATOR(pg_catalog.=) '` + kindChanged + `')
			FROM ` + s.effect + ` AS x GROUP BY 1) AS e(top, deleted, changed)
		LEFT JOIN pg_catalog.pg_class AS c ON c.oid = e.top
		LEFT JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace`)
	br := s.tx.SendBatch(ctx, b)
	defer func() { _ = br.Close() }()
	rows, err := br.Query()
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", writtenWhat, err)
	}
	now, err := scanWritten(rows)
	if err != nil {
		return nil, nil, err
	}
	const what = "read the rows that the deletions reached"
	if rows, err = br.Query(); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", what, err)
	}
	effect := make(map[uint32]effectCount)
	for rows.Next() {
		var oid uint32
		var e effectCount
		if err := rows.Scan(&oid, &e.name.Schema, &e.name.Name, &e.deleted, &e.changed); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("%s: %w", what, err)
		}
		effect[oid] = e
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", what, err)
	}
	if err := br.Close(); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", what, err)
	}
	// The most updates of each table: the pairs of Effects, but those whose
	// referencing rows the same statement, or one that came before,
	// deleted.
	for oid, n := range s.effectUpdates {
		e := effect[oid]
		e.most += n
		effect[oid] = e
	}
	for _, g := range s.effectGone {
		first, okFirst := s.deleted[g.first]
		then, okThen := s.deleted[g.then]
		if okFirst && okThen && first <= then {
			e := effect[g.top]
			e.most -= g.pairs
			effect[g.top] = e
		}
	}
	for oid := range s.effectMoves {
		e := effect[oid]
		e.moves = s.effectMoves[oid]
		effect[oid] = e
	}
	return now, effect, nil
}

// countedTable is a table of the plan of an apply, with what the bounds of
// the counts need to know of it from the session: the partitioned table at
// the top of its tree, or the table itself, by which the counts add up; the
// mode of the table; and whether an update of the plan can move its rows
// to another partition.
type countedTable struct {
	apply.TableWrites
	top     uint32
	topName declaration.TableName
	sync    bool
	moves   bool
	foreign bool
}

// countedTables returns the tables of the plan that the session loaded,
// with their trees.
func (s *Session) countedTables(tables []apply.TableWrites) []countedTable {
	out := make([]countedTable, 0, len(tables))
	for _, t := range tables {
		lt, ok := s.loaded[t.Plan.Name]
		if !ok || lt.top == 0 {
			// A table whose declared rows were not loaded has no write.
			continue
		}
		topName := lt.meta.name
		if n := len(lt.meta.partitionOf); n > 0 {
			topName = lt.meta.partitionOf[n-1]
		}
		out = append(out, countedTable{
			TableWrites: t, top: lt.top, topName: topName, sync: lt.sync && lt.top == lt.meta.oid, moves: lt.movesOnUpdate, foreign: lt.foreignPartition,
		})
	}
	return out
}

// treeBound is what the plan of an apply allows in the counts of the tree of
// a partitioned table at the top, or of a table that is no partition, from
// the beginning of its transaction (ADR-0084).
type treeBound struct {
	name declaration.TableName
	// deletions is the number of deletions that the tree must show: the
	// rows to delete of the plan, with --allow-delete, and the rows that
	// the effect of the deletions counted as deleted.
	deletions int64
	// least and most bound the updates of the tree: at least the rows that
	// the updates of the apply wrote and the rows that SET NULL and SET
	// DEFAULT of the deletions change and that stay, and at most the rows to
	// update of the plan, the most updates of the effect, and the allowance
	// of the actions ON UPDATE.
	least, most int64
	// planned is the number of rows to update of the plan, and inserts the
	// number of rows to insert.
	planned, inserts int64
	// moves is true when an update can move a row of the tree to another
	// partition: each deletion beyond the plan then comes with an insertion
	// beyond the rows to insert, and counts as one update.
	moves bool
	// keys holds the foreign keys with an action ON UPDATE whose
	// referencing relation lies in the tree, which the error names.
	keys []updateKey
	// deleteKeys holds those of keys whose action reaches rows that the
	// apply deletes: its update can change the key of such a row, which the
	// deletion then misses, and the error names them where the deletions
	// fall below the plan.
	deleteKeys []updateKey
	// reached is true when the deletions of the apply reach the tree, which
	// the checks of ADR-0053 hold.
	reached bool
	// sync is true when the top is a declared table of mode sync, whose
	// rows are declared or left in place, or when a declared partition of
	// mode sync of the tree shows deletions beyond the plan
	// (markSyncPartitions): a deletion beyond the plan there stops the apply
	// in the comparison before the commit, or in the check of the rows left
	// in place, whatever the settings name.
	sync bool
	// leftInPlace is true when the apply leaves rows to delete of a declared
	// table of the tree in place, as without --allow-delete.
	leftInPlace bool
	// foreign is true when the tree of a declared table of the tree holds a
	// foreign table as a partition, at any depth. The database counts no
	// write of the transaction in a foreign table, so the tree can show fewer
	// deletions and updates than the apply wrote there, and its lower bounds
	// do not hold.
	foreign bool
}

// countBounds returns the bounds of the counts of every tree that the plan
// or the effect of its deletions reaches, by the partitioned table at the
// top (ADR-0084). It is the one place that computes the bounds: of an apply
// with or without deletions, whose effect enters as numbers, by tree.
//
// The allowance of the actions ON UPDATE: for each foreign key with an
// action ON UPDATE CASCADE, SET NULL, or SET DEFAULT whose referencing table
// lies in the tree, the rows of the declared tables of the tree that the
// action reaches and that the plan writes, as the apply read them before its
// first write (reachedReads): the rows that the plan updates and that the
// action does not leave as declared, and, where the apply deletes, the rows
// that it deletes. An action that updates a row that the plan deletes, or
// that the plan updates again after it, is so within the plan, and an
// action on any other row has no room of its own.
func countBounds(tables []countedTable, effect map[uint32]effectCount, keys []updateKey) map[uint32]*treeBound {
	bounds := make(map[uint32]*treeBound)
	bound := func(top uint32, name declaration.TableName) *treeBound {
		b := bounds[top]
		if b == nil {
			b = &treeBound{name: name}
			bounds[top] = b
		}
		return b
	}
	for _, t := range tables {
		b := bound(t.top, t.topName)
		d := &t.Plan.Diff
		if t.Deletes && len(d.Deletes) > 0 {
			b.deletions += int64(len(d.Deletes))
			b.reached = true
		}
		b.leftInPlace = b.leftInPlace || !t.Deletes && len(d.Deletes) > 0
		b.least += int64(t.Updated)
		b.most += int64(len(d.Updates))
		b.planned += int64(len(d.Updates))
		b.inserts += int64(len(d.Inserts))
		b.moves = b.moves || t.moves && len(d.Updates) > 0
		b.sync = b.sync || t.sync
		b.foreign = b.foreign || t.foreign
	}
	for top, e := range effect {
		b := bound(top, e.name)
		b.deletions += e.deleted
		b.least += e.changed
		b.most += e.most
		b.moves = b.moves || e.moves
		b.reached = b.reached || e.deleted > 0 || e.changed > 0
	}
	for _, k := range keys {
		b := bound(k.top, k.topName)
		b.keys = append(b.keys, k)
		b.moves = b.moves || k.moves
		for _, t := range tables {
			r, ok := k.reached[t.Plan.Name]
			if t.top != k.top || !ok {
				continue
			}
			b.most += r.updated
			if t.Deletes && r.deleted > 0 {
				b.most += r.deleted
				if !slices.ContainsFunc(b.deleteKeys, func(d updateKey) bool { return d.name == k.name && d.relName == k.relName }) {
					b.deleteKeys = append(b.deleteKeys, k)
				}
			}
		}
	}
	return bounds
}

// reachedReads returns the reads, before the first write of an apply, of the
// rows that the action of each key of keys reaches and that the plan writes
// (ADR-0084), which set reached of the key: for each declared table whose
// rows are rows of the referencing relation of the key, the stored rows that
// the plan updates, in whatever column, and those that it deletes, that
// reference, by the values that they hold, a stored row of a declared table
// of the referenced relation whose referenced columns the plan changes. A
// row references a row by the operators of the key, and by the collation by
// which the action finds the rows (actionCollation), as the action finds
// it, so a row with NULL in a column of the key references none. The check of
// the counts takes the rows to delete only where the apply deletes them.
// A row to update of a key of the table to itself counts only where it
// references a row of another declared table: one statement writes the
// referenced row and the referencing row, and its action, which runs after
// the statement, finds the row holding its declared value already.
//
// A row to update counts only where the action does not leave it as its
// declared row has it (keptCondition). A row that the action leaves so
// shows one update, the action, which stands for the update that the plan
// shows: the update of the plan then finds the row holding its declared
// values, and writes nothing. A row that the action does not leave so shows
// two, the action and the update of the plan, and the allowance holds the
// second. A row that the apply deletes counts either way.
//
// Where the read cannot establish that a row is reached, the row does not
// count, and the check errs on the side of stopping: a column of the key
// that the role may not read, an operator that cannot be named, a declared
// table above the relation of the key, whose other rows the key does not
// hold, and a referenced row whose referenced columns only an action
// changes. Where it cannot establish that the action leaves a reached row
// as declared, the row counts.
func (s *Session) reachedReads(keys []updateKey) []batchRead {
	names := sortedNames(s.loaded)
	var out []batchRead
	for i := range keys {
		k := &keys[i]
		if len(k.ops) == 0 {
			continue
		}
		var parts []string
		var tables []declaration.TableName
		for _, name := range names {
			lt := s.loaded[name]
			if !lt.within(k.relName) || !lt.meta.readable(k.columns) {
				continue
			}
			var differs []string
			if lt.updates > 0 {
				for _, col := range lt.c.compare {
					differs = append(differs, lt.c.differs(col))
				}
			}
			updated, deleted := "false", "false"
			if reach := s.reachCondition(names, k, name, nil); len(differs) > 0 && reach != "" {
				cond := lt.c.match() + " AND (" + strings.Join(differs, " OR ") + ")"
				if kept := s.keptCondition(names, k, name, lt); kept != "" {
					cond += " AND NOT (" + kept + ")"
				}
				updated = "EXISTS (SELECT FROM " + lt.c.declared + " AS " + declaredAlias + " WHERE " + cond + ") AND (" + reach + ")"
			}
			if reach := s.reachCondition(names, k, declaration.TableName{}, nil); lt.sync && lt.deletes > 0 && reach != "" {
				deleted = lt.c.unmatched() + " AND (" + reach + ")"
			}
			if updated == "false" && deleted == "false" {
				continue
			}
			parts = append(parts, "SELECT "+strconv.Itoa(len(tables))+", pg_catalog.count(*) FILTER (WHERE "+updated+"), pg_catalog.count(*) FILTER (WHERE "+deleted+")"+
				" FROM "+lt.c.stored+" AS "+storedAlias+" WHERE ("+updated+") OR ("+deleted+")")
			tables = append(tables, name)
		}
		if len(parts) == 0 {
			continue
		}
		out = append(out, batchRead{
			what: fmt.Sprintf("read the rows that foreign key %q (ON UPDATE %s) reaches", k.name, k.action),
			sql:  strings.Join(parts, " UNION ALL "),
			scan: func(rows pgx.Rows) error {
				k.reached = make(map[declaration.TableName]reachedRows, len(tables))
				for rows.Next() {
					var i int
					var r reachedRows
					if err := rows.Scan(&i, &r.updated, &r.deleted); err != nil {
						return err
					}
					if i < 0 || i >= len(tables) {
						return fmt.Errorf("the read returned the table number %d of %d", i, len(tables))
					}
					k.reached[tables[i]] = r
				}
				return rows.Err()
			},
		})
	}
	return out
}

// Aliases of a referenced row in the reads of reachedReads: p is the stored
// row, and q its declared row.
const (
	referencedAlias         = "p"
	referencedDeclaredAlias = "q"
)

// reachCondition returns the condition that the stored row s of the
// referencing relation of k references, by the operators of the key, a
// stored row p of a declared table of the referenced relation whose
// referenced columns the plan changes, or "" when no declared table of
// names but skip holds such a row. With more, p and its declared row q must
// also meet the condition that more returns for their declared table, which
// leaves the table out where it returns "". The condition of more is read
// only for a row p that s references and whose referenced columns the plan
// changes, so that a cast in it converts only values that the action writes.
func (s *Session) reachCondition(names []declaration.TableName, k *updateKey, skip declaration.TableName, more func(rt *loadedTable) string) string {
	var parts []string
	for _, name := range names {
		rt := s.loaded[name]
		if name == skip || !rt.within(k.refName) || rt.updates == 0 || !rt.meta.readable(k.refColumns) {
			continue
		}
		var differs []string
		for _, col := range rt.c.compare {
			if slices.Contains(k.refColumns, col.name) {
				differs = append(differs, differsExpr(col.eq, referencedAlias+"."+quoteIdent(col.name), referencedDeclaredAlias+"."+quoteIdent(col.name)))
			}
		}
		if len(differs) == 0 {
			continue
		}
		// The comparison takes the collation by which the action finds the
		// referencing rows.
		refs := make([]string, len(k.columns))
		for j, column := range k.columns {
			refs[j] = equalExpr(k.ops[j], referencedAlias+"."+quoteIdent(k.refColumns[j]), collated(storedAlias+"."+quoteIdent(column), k.reachCollations[j]))
		}
		where := "(" + strings.Join(differs, " OR ") + ") AND " + strings.Join(refs, " AND ")
		if more != nil {
			m := more(rt)
			if m == "" {
				continue
			}
			where += " AND CASE WHEN " + where + " THEN " + m + " END"
		}
		parts = append(parts, "EXISTS (SELECT FROM "+rt.c.stored+" AS "+referencedAlias+" JOIN "+rt.c.declared+" AS "+referencedDeclaredAlias+
			" ON "+rt.c.matchWith(referencedDeclaredAlias, referencedAlias)+" WHERE "+where+")")
	}
	return strings.Join(parts, " OR ")
}

// keptCondition returns the condition that the action of k leaves the
// stored row s of the declared table lt, a row that the action reaches, as
// its declared row d has it, so that the update of the plan finds the row
// holding its declared values and writes nothing, or "" where the read
// cannot establish it. Each compared column beyond the key must hold its
// declared value already. SET NULL leaves the row so where d holds NULL in
// each compared column of the key, and CASCADE where it writes the declared
// value into each (cascadeKept). SET DEFAULT writes the default of each
// column of the key, which the apply does not read, so its rows count.
// skip is the declared table that reachCondition leaves out for the rows to
// update.
func (s *Session) keptCondition(names []declaration.TableName, k *updateKey, skip declaration.TableName, lt *loadedTable) string {
	var others, nulls []string
	for _, col := range lt.c.compare {
		if slices.Contains(k.columns, col.name) {
			nulls = append(nulls, declaredAlias+"."+quoteIdent(col.name)+" IS NULL")
		} else {
			others = append(others, lt.c.differs(col))
		}
	}
	var kept string
	switch k.action {
	case "SET NULL":
		kept = strings.Join(nulls, " AND ")
	case "CASCADE":
		if c := s.reachCondition(names, k, skip, func(rt *loadedTable) string { return cascadeKept(k, lt, rt) }); c != "" {
			kept = "(" + c + ")"
		}
	}
	if kept == "" || len(others) == 0 {
		return kept
	}
	return "NOT (" + strings.Join(others, " OR ") + ") AND " + kept
}

// cascadeKept returns the condition that CASCADE of k writes, into each
// compared column of the key of the stored row s of lt, the value of its
// declared row d, from the stored row p of rt that s references and its
// declared row q, or "" where it cannot tell.
//
// The action writes the value that p holds after the update of the plan:
// the declared value of a referenced column whose value the update changes,
// as differsExpr decides, and the stored value otherwise. An assignment
// converts the value to the type of the column of the key, which stores it
// with its own collation. The condition casts the value to that type where
// the types differ, gives it the collation of the column of the key where
// the collations differ, and compares it with the declared value by the
// equality of the column of the key, with differsExpr, as the update of the
// plan does after the action when it picks the rows to write. It does not
// compare by the operator of the key: the operator finds the referencing
// rows, and can take two values for equal that the update tells apart, as
// the equality of interval does, which a plan compares by the text of the
// values (ADR-0040).
//
// The cast names the type without its modifier, so it does not round or
// cut the value as the assignment can. A declared value already fits the
// modifier, so a value that equals it is the one that the assignment
// stores; a value that the assignment would round to it differs from it,
// and the row counts.
func cascadeKept(k *updateKey, lt, rt *loadedTable) string {
	var parts []string
	for j, name := range k.columns {
		i := slices.IndexFunc(lt.c.compare, func(c column) bool { return c.name == name })
		if i < 0 {
			continue
		}
		ref := k.refColumns[j]
		fkMeta, ok := lt.meta.column(name)
		refMeta, refOK := rt.meta.column(ref)
		if !ok || !refOK {
			return ""
		}
		value := referencedAlias + "." + quoteIdent(ref)
		if r := slices.IndexFunc(rt.c.compare, func(c column) bool { return c.name == ref }); r >= 0 {
			declared := referencedDeclaredAlias + "." + quoteIdent(ref)
			value = "CASE WHEN " + differsExpr(rt.c.compare[r].eq, value, declared) + " THEN " + declared + " ELSE " + value + " END"
		}
		if fkMeta.typ != refMeta.typ {
			value = "CAST(" + value + " AS " + fkMeta.typeName + ")"
		}
		// The column of the key stores the value with its own collation, by
		// which the update of the plan compares it.
		value = collated(value, k.collations[j])
		parts = append(parts, "NOT ("+differsExpr(lt.c.compare[i].eq, value, declaredAlias+"."+quoteIdent(name))+")")
	}
	return strings.Join(parts, " AND ")
}

// countCheck is one check of the counts of CheckCounts.
type countCheck struct {
	s *Session
	// now holds the counts at the check, by relation.
	now    relationCounts
	bounds map[uint32]*treeBound
	// named holds the tables of allow_unplanned_changes that are no
	// partitions, by their OIDs, and unplanned their names.
	named     map[uint32]declaration.TableName
	unplanned []declaration.TableName
	// deleted is true for an apply that deleted rows.
	deleted bool
}

// run checks the counts, and returns what the transaction did beyond the
// plan to the tables of the setting, and to the tables whose rows to delete
// the apply leaves in place.
func (c *countCheck) run(ctx context.Context, tables []apply.TableWrites) (apply.Counted, error) {
	var before relationCounts
	setBack := make(map[uint32]declaration.TableName)
	if c.deleted {
		var err error
		if before, err = c.countsGoOn(ctx, setBack); err != nil {
			return apply.Counted{}, err
		}
	}
	c.markSyncPartitions(tables)
	got := make(map[uint32]written)
	names := make(map[uint32]declaration.TableName)
	for rel, n := range c.now {
		w := got[n.top]
		d := c.sinceStart(rel)
		w.deleted += d.deleted
		w.updated += d.updated
		w.inserted += d.inserted
		got[n.top] = w
		names[n.top] = n.topName
	}
	for top, b := range c.bounds {
		if _, ok := names[top]; !ok {
			names[top] = b.name
		}
	}
	// A TRUNCATE can leave a table of the setting without counts in the
	// transaction, which the view then leaves out.
	for top, name := range setBack {
		if _, ok := names[top]; !ok {
			names[top] = name
		}
	}
	tops := slices.SortedFunc(maps.Keys(names), func(a, b uint32) int {
		return cmp.Or(cmp.Compare(names[a].Schema, names[b].Schema), cmp.Compare(names[a].Name, names[b].Name), cmp.Compare(a, b))
	})
	var out apply.Counted
	var lines []boundLine
	for _, top := range tops {
		w := got[top]
		name, isNamed := c.named[top]
		b := c.bounds[top]
		if b == nil {
			b = &treeBound{name: names[top]}
		}
		// A table of the setting whose counts a TRUNCATE set back still
		// holds its lower bounds: the writes of the plan that a TRUNCATE
		// took leave fewer deletions or updates than the plan has.
		_, set := setBack[top]
		l := b.check(names[top], w, isNamed || set)
		if l.fails() {
			lines = append(lines, l)
			continue
		}
		if set {
			out.Unplanned = append(out.Unplanned, apply.Unplanned{Table: names[top], Deleted: int(w.deleted), Inserted: int(w.inserted), Updates: int(w.updated), SetBack: true})
			continue
		}
		if isNamed && !b.moves {
			u := apply.Unplanned{
				Table: name, Deleted: int(w.deleted - b.deletions), Inserted: int(max(w.inserted-b.inserts, 0)),
				Updates: int(w.updated), MostUpdates: int(b.most), PlannedUpdates: int(b.planned),
			}
			if u.Deleted > 0 || u.Inserted > 0 || u.Updates > u.MostUpdates {
				out.Unplanned = append(out.Unplanned, u)
			}
		}
	}
	if len(lines) > 0 {
		return apply.Counted{}, c.boundsError(lines)
	}
	if c.deleted {
		if err := c.checkInsertions(before, tops); err != nil {
			return apply.Counted{}, err
		}
	}
	out.LeftOut = make(map[declaration.TableName]apply.Written)
	for _, t := range tables {
		lt, ok := c.s.loaded[t.Plan.Name]
		if !ok || t.Deletes || len(t.Plan.Diff.Deletes) == 0 || lt.meta.partitioned {
			continue
		}
		w := c.sinceStart(lt.meta.oid)
		out.LeftOut[t.Plan.Name] = apply.Written{Deleted: int(w.deleted), Inserted: int(w.inserted)}
	}
	return out, nil
}

// markSyncPartitions marks as sync the bound of each tree that holds a
// declared partition of mode sync whose own counts show more deletions than
// the plan deletes from it, none without --allow-delete: such a deletion
// takes a declared row of the partition, or one that the apply leaves in
// place, as in a declared table of mode sync at the top of its tree, so
// naming the tree does not help.
func (c *countCheck) markSyncPartitions(tables []apply.TableWrites) {
	for _, t := range tables {
		lt, ok := c.s.loaded[t.Plan.Name]
		if !ok || !lt.sync || lt.meta.partitioned || lt.top == lt.meta.oid || c.bounds[lt.top] == nil {
			continue
		}
		planned := 0
		if t.Deletes {
			planned = len(t.Plan.Diff.Deletes)
		}
		if c.sinceStart(lt.meta.oid).deleted > int64(planned) {
			c.bounds[lt.top].sync = true
		}
	}
}

// sinceStart returns what the transaction wrote in the relation rel, by the
// counts at the check and at the beginning of the transaction. A TRUNCATE
// sets the counts of the relation back to those at the beginning, and what
// it removed does not count; a relation that the transaction dropped has no
// counts at the check, and none here.
func (c *countCheck) sinceStart(rel uint32) written {
	n, ok := c.now[rel]
	if !ok {
		return written{}
	}
	w := n.since(c.s.writtenStart[rel].written)
	return written{deleted: max(w.deleted, 0), updated: max(w.updated, 0), inserted: max(w.inserted, 0)}
}

// boundLine is what the counts of one tree showed against its bound.
type boundLine struct {
	name declaration.TableName
	b    *treeBound
	got  written
	// deletions and updates are the counts as the bound reads them: a
	// deletion beyond the plan that pairs with an insertion beyond it in a
	// tree where an update can move a row counts as an update.
	deletions, updates int64
	// fewerDeletions, moreDeletions, fewerUpdates, and moreUpdates say
	// which bound the counts break.
	fewerDeletions, moreDeletions, fewerUpdates, moreUpdates bool
	named                                                    bool
}

// fails reports whether the counts break a bound.
func (l boundLine) fails() bool {
	return l.fewerDeletions || l.moreDeletions || l.fewerUpdates || l.moreUpdates
}

// namesKeys reports whether the line names the foreign keys with an action
// ON UPDATE of the tree, which can make its updates.
func (l boundLine) namesKeys() bool {
	return (l.fewerUpdates || l.moreUpdates) && len(l.b.keys) > 0
}

// namesDeleteKeys reports whether the line names the foreign keys with an
// action ON UPDATE that reaches rows that the apply deletes, whose update
// can change the key of such a row, so that the deletion misses it: the
// deletions are below the plan.
func (l boundLine) namesDeleteKeys() bool {
	return l.fewerDeletions && len(l.b.deleteKeys) > 0
}

// short reports whether the counts are below a bound.
func (l boundLine) short() bool {
	return l.fewerDeletions || l.fewerUpdates
}

// check holds got, the counts of the tree name, to b. A table of the
// setting may show more deletions and updates than the plan, unless an
// update can move its rows to another partition. A tree that holds a
// foreign table as a partition may show fewer.
func (b *treeBound) check(name declaration.TableName, got written, named bool) boundLine {
	l := boundLine{name: name, b: b, got: got, deletions: got.deleted, updates: got.updated, named: named}
	if moved := got.deleted - b.deletions; b.moves && moved > 0 {
		paired := min(moved, max(got.inserted-b.inserts, 0))
		l.deletions -= paired
		l.updates += paired
	}
	lifted := named && !b.moves
	l.fewerDeletions = l.deletions < b.deletions && !b.foreign
	l.moreDeletions = l.deletions > b.deletions && !lifted
	l.fewerUpdates = l.updates < b.least && !b.foreign
	l.moreUpdates = l.updates > b.most && !lifted
	return l
}

// letThrough reports whether naming the table of l in allow_unplanned_changes
// lets the apply pass the check of the counts: a table that the setting
// does not name, whose counts go beyond the plan and not below it, which
// the setting can name, and whose rows no update can move to another
// partition, where it would be held to the plan. A declared table of mode
// sync that shows deletions beyond the plan is not let through: such a
// deletion takes a declared row, or a row that the apply leaves in place,
// and the comparison before the commit, or the check of those rows, stops
// the apply all the same.
func (l boundLine) letThrough() bool {
	return !l.named && !l.short() && !l.b.moves && !dotted(l.name) && (!l.b.sync || !l.moreDeletions)
}

// dotted reports whether the name of a table holds a dot, which
// allow_unplanned_changes cannot name.
func dotted(name declaration.TableName) bool {
	return strings.Contains(name.Schema, ".") || strings.Contains(name.Name, ".")
}

// text returns the line of the error for l, as in "table shop.totals: the
// database counted 1 update in the transaction of the apply, and the plan
// has 0": the counts that break a bound, and the numbers of the plan as the
// bound reads them, "has 2" for the deletions, and "allows from 2 to 4" for
// the updates.
func (l boundLine) text(settingsFile string) string {
	var parts, has []string
	deletions := l.fewerDeletions || l.moreDeletions
	updates := l.fewerUpdates || l.moreUpdates
	moved := l.b.moves && l.moreDeletions
	switch {
	case moved:
		// The deletions beyond the plan do not pair with insertions beyond
		// it, so they are not all moves: the line gives what the database
		// counted, and what the plan allows of each.
		parts = append(parts, counted(l.got.deleted, "deletion", "deletions")+" and "+counted(l.got.inserted, "insertion", "insertions"))
		has = append(has, "has "+counted(l.b.deletions, "deletion", "deletions")+" and "+counted(l.b.inserts, "row to insert", "rows to insert")+
			", and one more of each for each row that an update moves to another partition")
	case deletions:
		parts = append(parts, counted(l.deletions, "deletion", "deletions"))
		has = append(has, strconv.FormatInt(l.b.deletions, 10))
	}
	if updates {
		noun, nouns := "update", "updates"
		if l.b.moves {
			noun, nouns = "update or move to another partition", "updates or moves to another partition"
		}
		parts = append(parts, counted(l.updates, noun, nouns))
		if l.b.least == l.b.most {
			has = append(has, strconv.FormatInt(l.b.least, 10))
		} else {
			has = append(has, fmt.Sprintf("from %d to %d", l.b.least, l.b.most))
		}
	}
	verb := func(i int) string {
		if updates && i == len(has)-1 && l.b.least != l.b.most {
			return "allows "
		}
		if moved && i == 0 {
			return ""
		}
		return "has "
	}
	// fewer is the phrase of counts below the bound, with the causes that
	// are left for each kind: an update that changes the key of a row to
	// delete, which the deletion then misses, and a TRUNCATE, whose rows the
	// database does not count.
	fewer := func(deletions, updates bool) string {
		var phrase string
		switch {
		case deletions && updates:
			phrase = ", fewer than the plan has, as when an update changes the key of a row that the plan deletes, " +
				"or a TRUNCATE takes rows that the plan deletes or updates, which the database does not count"
		case deletions:
			phrase = ", fewer than the plan has, as when an update changes the key of a row that the plan deletes, or a TRUNCATE takes it, which the database does not count"
		default:
			return ", fewer than the plan has, as when a TRUNCATE takes rows that the plan updates, which the database does not count"
		}
		if l.namesDeleteKeys() {
			phrase += ", and " + keysPhrase(l.b.deleteKeys) + " can make such an update"
		}
		return phrase
	}
	line := "table " + l.name.String() + ": the database counted "
	var plan string
	// mixed is true for a line whose counts are below one bound and beyond
	// the other: the phrase of the counts below follows the count that it
	// speaks of.
	mixed := !moved && len(parts) == 2 && l.short() && (!l.fewerDeletions || !l.fewerUpdates)
	switch {
	case len(parts) == 1:
		line += parts[0] + " in the transaction of the apply"
		plan = "the plan " + verb(0) + has[0]
	case moved:
		// Each count gets its bound, since one sentence would join them in a
		// way that the reader cannot take apart.
		line += parts[0] + " in the transaction of the apply, and the plan " + has[0] + ", and it counted " + parts[1]
		plan = "the plan " + verb(1) + has[1]
	default:
		if mixed {
			line += parts[0] + " in the transaction of the apply"
			if l.fewerDeletions {
				line += fewer(true, false)
			}
			line += ", and " + parts[1]
			if l.fewerUpdates {
				line += fewer(false, true)
			}
		} else {
			line += parts[0] + " and " + parts[1] + " in the transaction of the apply"
		}
		plan = "the plan has " + counted(l.b.deletions, "deletion", "deletions") + " and "
		if verb(1) == "has " {
			plan += counted(l.b.least, "update", "updates")
		} else {
			plan += "allows " + has[1] + " updates"
		}
	}
	if l.namesKeys() {
		line += ", which " + keysPhrase(l.b.keys) + " can make"
	}
	if l.short() && !mixed {
		line += fewer(l.fewerDeletions, l.fewerUpdates)
	}
	line += ", and " + plan
	switch {
	case l.named && l.short():
		line += fmt.Sprintf(", and %s of %s names the table, which allows more deletions and updates than the plan has, not fewer", config.UnplannedKey, settingsFile)
	case l.named:
		line += fmt.Sprintf(", and %s of %s names the table, but an update can move its rows to another partition, "+
			"which its counts cannot tell from a row that a trigger deletes and another that it inserts, so the apply holds it to the plan", config.UnplannedKey, settingsFile)
	case l.short():
	case l.b.sync && l.moreDeletions:
		if l.b.leftInPlace {
			line += ", and naming the table does not help, since the row is declared or left in place: remove from the declaration the rows that the trigger deletes, " +
				"or, where it deletes rows that the apply leaves in place, apply with --allow-delete, or change the trigger"
		} else {
			line += ", and naming the table does not help, since the row is declared: remove from the declaration the rows that the trigger deletes, or change the trigger"
		}
	case l.b.moves:
		line += fmt.Sprintf(", and naming the table in %s does not help, since an update can move its rows to another partition, "+
			"which its counts cannot tell from a row that a trigger deletes and another that it inserts", config.UnplannedKey)
	case dotted(l.name):
		line += fmt.Sprintf(", and %s cannot name the table, since its name holds a dot", config.UnplannedKey)
	}
	return line
}

// keysPhrase names the foreign keys of keys with their actions, as in
// `foreign key "labels_category_fkey" (ON UPDATE CASCADE)`.
func keysPhrase(keys []updateKey) string {
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = strconv.Quote(k.name) + " (ON UPDATE " + k.action + ")"
	}
	if len(parts) == 1 {
		return "foreign key " + parts[0]
	}
	return "foreign keys " + joinAnd(parts)
}

// boundsError is the error of the counts that break their bounds: a line for
// each table, in the order of their schemas and names, and a last line with
// the causes and the step, which names in an example of the setting the
// tables that naming lets through (ADR-0084).
func (c *countCheck) boundsError(lines []boundLine) error {
	settingsFile := filepath.Join(c.s.dir, config.FileName)
	out := make([]string, 0, len(lines)+1)
	var through []string
	var beyond, short, byKeys, keyed bool
	for _, l := range lines {
		out = append(out, l.text(settingsFile))
		if l.letThrough() {
			through = append(through, strconv.Quote(l.name.String()))
		}
		beyond = beyond || l.moreDeletions || l.moreUpdates
		short = short || l.short()
		byKeys = byKeys || l.moreUpdates || l.namesDeleteKeys()
		keyed = keyed || l.namesKeys() || l.namesDeleteKeys()
	}
	what := "the database deleted or updated rows beyond the plan"
	switch {
	case beyond && short:
		what = "the database counted other deletions or updates than the plan has"
	case short:
		what = "the database counted fewer deletions or updates than the plan has"
	}
	causes := countCauses + " does that"
	if byKeys {
		causes += ", or an action ON UPDATE of a foreign key"
	}
	these, them := "these tables", "them"
	if len(lines) == 1 {
		these, them = "the table", "it"
	}
	last := what + ", so the apply stops before its commit: " + causes + ": find what changes " + these +
		", among the triggers, the rules, and the event triggers that the plan names, and change it"
	if keyed {
		// The step that works where the action changes a column of the match
		// key of a declared row, which no declaration can show as the one
		// change that it is (ADR-0042).
		last += ", or, where an action ON UPDATE of a foreign key that a line names made the updates, " +
			"change the referenced key with an UPDATE of your own before the apply, which the action follows"
	}
	if len(through) > 0 {
		changes := them
		if len(lines) == 1 {
			changes = "the table"
		}
		names, list := "them", "["+strings.Join(through, ", ")+"]"
		if len(through) == 1 {
			names = "it"
		}
		if len(through) < len(lines) {
			names = "those that naming lets through"
			if len(through) == 1 {
				names = "the one that naming lets through"
			}
		}
		last += fmt.Sprintf(", or, if it changes %s on purpose, name %s in %s of %s, as %s = %s", changes, names, config.UnplannedKey, settingsFile, config.UnplannedKey, list)
	}
	return errors.New(strings.Join(append(out, last), "\n"))
}

// countCauses names what can delete, update, or insert rows in the
// transaction of an apply beyond its plan, in the errors of the counts of
// the database (ADR-0082, ADR-0084).
const countCauses = "a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger"

// countsGoOn returns the counts of the first deletion that the insertions
// since then are taken from. A TRUNCATE of a relation in the transaction
// sets its counts back, and so does a REFRESH MATERIALIZED VIEW without
// CONCURRENTLY of a view, so its deletions, updates, and insertions since
// the first deletion no longer show in them. In a tree that the deletions
// reach, the check cannot then tell what the deletions did, so a count below
// that of the first deletion is an error (ADR-0053), and so is such a
// relation that the transaction dropped, whose counts are gone. A table of
// allow_unplanned_changes that the deletions do not reach goes into
// setBack, with the name of the table at the top of its tree, by its OID,
// and the apply reports it as set back (ADR-0084). checkReachable finds first a relation that the
// transaction dropped, and one that it locked in ACCESS EXCLUSIVE mode while
// the deletions ran, as a TRUNCATE and a refresh do, but for a relation of
// allow_unplanned_changes, and one that it held that lock on before the
// first deletion, which this still holds. Any other relation is out of
// sight of the counts there, as ADR-0039 has it for a TRUNCATE.
func (c *countCheck) countsGoOn(ctx context.Context, setBack map[uint32]declaration.TableName) (relationCounts, error) {
	s := c.s
	before := make(relationCounts, len(s.writtenBefore))
	for _, rel := range slices.Sorted(maps.Keys(s.writtenBefore)) {
		b := s.writtenBefore[rel]
		n, counted := c.now[rel]
		if n.deleted >= b.deleted && n.updated >= b.updated && n.inserted >= b.inserted {
			before[rel] = b
			continue
		}
		reached := c.bounds[b.top] != nil && c.bounds[b.top].reached
		_, named := c.named[b.top]
		named = named || slices.Contains(c.unplanned, b.topName)
		if !reached && !named {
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
		if !reached {
			setBack[b.top] = b.topName
			continue
		}
		advice := fmt.Sprintf("find what empties table %s, among the triggers, the rules, and the event triggers that the plan names, and change it", b.name)
		if named {
			advice = fmt.Sprintf("%s of %s names the table, which lets it change beyond the plan but leaves the counts that the check needs, so "+
				"have the trigger delete the rows, which the database counts, rather than truncate the table, or write and delete in two applies, first without --allow-delete",
				config.UnplannedKey, filepath.Join(s.dir, config.FileName))
		}
		return nil, fmt.Errorf("after its first deletion, the database counted fewer deletions, updates, or insertions in table %s for the transaction than before it, "+
			"which a TRUNCATE of the table in the transaction does, run by %s, so the apply cannot check what its deletions did there, and nothing was written: %s",
			b.name, countCauses, advice)
	}
	return before, nil
}

// checkInsertions checks the insertions that the database counted since the
// first deletion in each tree that the deletions reach, among tops (ADR-0053):
// one for each row that SET NULL or SET DEFAULT moves to another partition,
// beyond the deletions of the plan, and none in any other such tree, where
// an insertion can put back a row that the plan shows as deleted. The
// inserts of the apply come before its first deletion, so the counts hold
// none of them. A tree that the deletions do not reach may gain rows, as a
// log of the deletions does, and so may a table of the setting, but where
// an update can move its rows to another partition.
func (c *countCheck) checkInsertions(before relationCounts, tops []uint32) error {
	s := c.s
	since := make(map[uint32]written)
	for rel, n := range c.now {
		b, ok := before[rel]
		if !ok {
			if _, counted := s.writtenBefore[rel]; counted {
				// Its counts fell, out of sight of the counts.
				continue
			}
		}
		w := since[n.top]
		d := n.since(b.written)
		w.deleted += d.deleted
		w.inserted += d.inserted
		since[n.top] = w
	}
	settingsFile := filepath.Join(s.dir, config.FileName)
	for _, top := range tops {
		b := c.bounds[top]
		w := since[top]
		_, named := c.named[top]
		if b == nil || !b.reached || named && !b.moves {
			continue
		}
		var allowed int64
		if s.effectMoves[top] {
			allowed = max(w.deleted-b.deletions, 0)
		}
		if w.inserted <= allowed {
			continue
		}
		name := b.name
		if n, ok := c.named[top]; ok {
			name = n
		} else if r, ok := c.nameOf(top); ok {
			name = r
		}
		var setting string
		switch {
		case named:
			setting = fmt.Sprintf(": %s of %s names table %s, but an update can move its rows to another partition, "+
				"which its counts cannot tell from a row that a trigger deletes and another that it inserts, so the apply holds it to the plan",
				config.UnplannedKey, settingsFile, name)
		case b.moves:
			// Naming the table would not let the apply pass.
		case dotted(name):
			setting = fmt.Sprintf(", which %s of %s cannot name, since its name holds a dot", config.UnplannedKey, settingsFile)
		case s.insertedIntoSync(top, c.now):
			// In a declared table of mode sync, or in a partition below one,
			// a row that the declaration lacks stops the comparison before
			// the commit, named or not (ADR-0042): naming the table lets the
			// apply pass only when no inserted row stays, as when a block
			// rolled the insertion back.
			setting = fmt.Sprintf(", or, if no row that it inserts into table %s stays, as when a block rolls the insertion back, name the table in %s of %s: "+
				"a row that stays in a declared table or partition of mode sync is one that the declaration lacks, which the comparison before the commit stops on, named or not",
				name, config.UnplannedKey, settingsFile)
		default:
			setting = fmt.Sprintf(", or, if it inserts rows into table %s on purpose, name the table in %s of %s", name, config.UnplannedKey, settingsFile)
		}
		// The trigger, the rule, or the constraint trigger that inserted the
		// rows can belong to any table, one that the deletions do not reach
		// too, as a trigger of a table that a trigger of the deletions
		// writes. The counts hold what a block of a trigger rolled back, so
		// the check errs on the side of stopping, and the error says so.
		return fmt.Errorf("after its first deletion, the database counted %s in table %s for the transaction, and the plan counted %d: "+
			"%s inserted rows into the table, which the deletions reach, or attempted to in a block that it rolled back, which the count holds too, "+
			"so nothing was written: find what inserts rows into table %s, among the triggers, the rules, and the event triggers that the plan names, and change it%s",
			counted(w.inserted, "insertion", "insertions"), name, allowed, countCauses, name, setting)
	}
	return nil
}

// nameOf returns the name of the partitioned table at the top top, or of
// the table that is no partition, as the counts at the check give it.
func (c *countCheck) nameOf(top uint32) (declaration.TableName, bool) {
	for _, n := range c.now {
		if n.top == top {
			return n.topName, true
		}
	}
	return declaration.TableName{}, false
}
