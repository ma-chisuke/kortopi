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
	s.writesDeletes = deletes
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
// foreign keys at most, by what the writes of the apply did to the rows that
// the actions reach (allowanceSQL). A table that no write reaches has no
// deletion and no update. One error names every table whose counts differ.
//
// The bounds leave room where an action that the allowance counts did not
// write its row, so a tree within them is checked once more, in the same
// round trip (ADR-0090, ADR-0091): the first write saved the versions of the
// rows of the roots of the tree, its declared tables that the role may read
// whole, that the plan does not show, with the file node of each relation of
// the tree and the updates and deletions counted in the roots and their
// partitions before the save (versionSave), and the read after the writes
// (versionsSQL) finds the saved rows that the transaction deleted or
// updated, the relations that it rewrote, and the writes before the save.
// The rest of the tree, where the plan shows no row, is held to no update
// and no deletion in its counts. A tree that shows any of them gets a line
// of its own in the error. A tree that the settings name, or with a
// declared table whose rows the plan writes and that the role may not read
// whole, is not checked so, and neither is one whose top the role may not
// read whole, or that holds a foreign table, where the effect of the
// deletions reaches the tree outside the roots, which makes the top the one
// root.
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
	var after afterWrites
	if deleted {
		if after, err = s.runDeferred(ctx, false); err != nil {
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
	} else if after, err = s.runDeferred(ctx, true); err != nil {
		return apply.Counted{}, err
	} else {
		now = after.counts
	}
	named := make(map[uint32]declaration.TableName, len(unplanned))
	for oid, name := range s.unplannedTops {
		if slices.Contains(unplanned, name) {
			named[oid] = name
		}
	}
	bounds := countBounds(s.countedTables(tables), effect, s.updateKeys, after.allowed)
	c := countCheck{s: s, now: now, bounds: bounds, versions: after.versions, named: named, unplanned: unplanned, deleted: deleted}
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
			TableWrites: t, top: lt.top, topName: topName, sync: lt.sync && lt.top == lt.meta.oid, moves: lt.movesOnUpdate,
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
}

// countBounds returns the bounds of the counts of every tree that the plan
// or the effect of its deletions reaches, by the partitioned table at the
// top (ADR-0084). It is the one place that computes the bounds: of an apply
// with or without deletions, whose effect enters as numbers, by tree.
//
// The allowance of the actions ON UPDATE: for each declared table of the
// tree, what allowed holds for it, by the rows that the actions of foreign
// keys ON UPDATE CASCADE, SET NULL, or SET DEFAULT reach and what the writes
// of the apply did to them (allowanceSQL, ADR-0088): the updates that the
// actions make beyond the rows to update of the plan, and, where the apply
// deletes, the updates that they make in rows that its deletion deleted. An
// action that updates a row that the deletion of the apply deletes, or that
// the update of the apply writes again after it, is so within the plan, and
// an action on any other row has no room of its own.
func countBounds(tables []countedTable, effect map[uint32]effectCount, keys []updateKey, allowed map[declaration.TableName]actionAllowance) map[uint32]*treeBound {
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
		a := allowed[t.Plan.Name]
		b.most += a.updates
		if t.Deletes {
			b.most += a.deletes
		}
	}
	for top, e := range effect {
		b := bound(top, e.name)
		b.deletions += e.deleted
		b.least += e.changed
		b.most += e.most
		b.moves = b.moves || e.moves
		b.reached = b.reached || e.deleted > 0 || e.changed > 0
	}
	for i, k := range keys {
		b := bound(k.top, k.topName)
		b.keys = append(b.keys, k)
		b.moves = b.moves || k.moves
		// The key reaches rows that the apply deletes: its update can change
		// the key of such a row, which the deletion then misses.
		deletes := slices.ContainsFunc(tables, func(t countedTable) bool {
			return t.top == k.top && t.Deletes && slices.Contains(allowed[t.Plan.Name].deleteKeys, i)
		})
		if deletes && !slices.ContainsFunc(b.deleteKeys, func(d updateKey) bool { return d.name == k.name && d.relName == k.relName }) {
			b.deleteKeys = append(b.deleteKeys, k)
		}
	}
	return bounds
}

// countCheck is one check of the counts of CheckCounts.
type countCheck struct {
	s *Session
	// now holds the counts at the check, by relation.
	now    relationCounts
	bounds map[uint32]*treeBound
	// versions holds what the check of the versions of the rows that the
	// plan does not show found, by the top of each checked tree (ADR-0090).
	versions map[uint32]versionCount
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
		// A checked tree within its bounds whose transaction wrote rows that
		// the plan does not show, as in the room that the allowance of the
		// actions ON UPDATE gives (ADR-0090), or whose counts show an update
		// or a deletion outside its scanned part, where the plan shows no row
		// (ADR-0091).
		if v, ok := c.versions[top]; ok && !isNamed {
			v.outside = c.outside(top, v.scanned)
			if v.fails() {
				l.versions = &v
				lines = append(lines, l)
				continue
			}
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

// outside returns what the database counted since the beginning of the
// transaction in each relation of the tree of top that is not in scanned,
// the scanned part of the check of the versions, and that shows updates or
// deletions, in the order of their names (ADR-0091). The plan shows no row
// of such a relation: the declared tables of the tree that the plan writes
// are in the scanned part, and so is every relation that the effect of the
// deletions reaches (versionRoots). The counts follow the newest catalogs,
// so a partition that another session attached outside the scanned part
// after the snapshot has its counts in the tree, and a write that a
// subtransaction rolled back counts too.
func (c *countCheck) outside(top uint32, scanned map[uint32]bool) []outsideCount {
	var out []outsideCount
	for rel, n := range c.now {
		if n.top != top || scanned[rel] {
			continue
		}
		if w := c.sinceStart(rel); w.updated > 0 || w.deleted > 0 {
			out = append(out, outsideCount{name: n.name, updated: w.updated, deleted: w.deleted})
		}
	}
	slices.SortFunc(out, func(a, b outsideCount) int {
		return cmp.Or(cmp.Compare(a.name.Schema, b.name.Schema), cmp.Compare(a.name.Name, b.name.Name))
	})
	return out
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
	// versions, of a tree within its bounds, is what the check of the
	// versions of the rows that the plan does not show found there, which
	// stops the apply (ADR-0090), and nil for a line of the bounds.
	versions *versionCount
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
// update can move its rows to another partition.
func (b *treeBound) check(name declaration.TableName, got written, named bool) boundLine {
	l := boundLine{name: name, b: b, got: got, deletions: got.deleted, updates: got.updated, named: named}
	if moved := got.deleted - b.deletions; b.moves && moved > 0 {
		paired := min(moved, max(got.inserted-b.inserts, 0))
		l.deletions -= paired
		l.updates += paired
	}
	lifted := named && !b.moves
	l.fewerDeletions = l.deletions < b.deletions
	l.moreDeletions = l.deletions > b.deletions && !lifted
	l.fewerUpdates = l.updates < b.least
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
	if l.versions != nil {
		// The check of the versions leaves out a tree that the setting
		// names, but a partition that another session attached or created
		// is no cause for the setting: the next apply saves its rows.
		return !l.named && !dotted(l.name) && l.versions.kind() != versionsAttached
	}
	return !l.named && !l.short() && !l.b.moves && !dotted(l.name) && (!l.b.sync || !l.moreDeletions)
}

// writtenByKeys reports whether the line of the versions counts rows that
// the transaction wrote, or writes outside the scanned part, which an action
// ON UPDATE can have made, rather than writes before the first write of the
// apply, a change of the partitions, or a rewrite.
func (l boundLine) writtenByKeys() bool {
	return l.beyondPlan() && len(l.b.keys) > 0
}

// beyondPlan reports whether the line of the versions counts writes of rows
// that the plan does not show: saved rows that the transaction wrote, or
// updates and deletions outside the scanned part.
func (l boundLine) beyondPlan() bool {
	kind := l.versionsKind()
	return kind == versionsRows || kind == versionsOutside
}

// versionsKind returns the kind of the line of the versions, or 0 for a line
// of the bounds.
func (l boundLine) versionsKind() int {
	if l.versions == nil {
		return 0
	}
	return l.versions.kind()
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
	if l.versions != nil {
		return l.versionsText()
	}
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

// attachedWhat says when another session attached or created the partition
// of a line of the versions whose rows the save does not hold (versionsText).
const attachedWhat = " during or after the first write of the apply"

// versionsText returns the line of the error for l, a line of the versions
// of the rows that the plan does not show (ADR-0090, ADR-0091): what the
// transaction wrote in the scanned part before the first write of the apply,
// where the database counted such writes; a change of the partitions of the
// tree after the first write; a rewrite of the table or of a partition of it
// after the first write; the rows that the plan does not show that the
// transaction deleted or updated, with the counts of the updates and their
// bounds, within which they fell; the updates and the deletions that the
// database counted outside the scanned part, where the plan shows no row,
// by relation, with the same counts and bounds; or a partition that another
// session attached below a partitioned root, after the statement before the
// save listed the partitions, in the round trip of the first write.
//
// The line of another session says that it attached or created the
// partition during or after the first write. ATTACH PARTITION takes SHARE
// UPDATE EXCLUSIVE on the partitioned table, which the locks of the plan do
// not hold off where the tree has no default partition. CREATE TABLE ...
// PARTITION OF takes ACCESS EXCLUSIVE on it, which the plan holds off below
// a partitioned root, whose rows it read, but the words of the line stay
// those of ADR-0090. A partition that comes in between the statement before
// the save and the save is one that neither list of the save holds, though
// the scan of the save may have read its rows, so the line says no more than
// that the apply cannot tell whether its transaction changed them. A
// partition that another session attached before the statement before the
// save is one that the save holds.
func (l boundLine) versionsText() string {
	v := l.versions
	line := "table " + l.name.String() + ": "
	switch v.kind() {
	case versionsEarly:
		var parts []string
		if v.updated > 0 {
			parts = append(parts, counted(v.updated, "update", "updates"))
		}
		if v.deleted > 0 {
			parts = append(parts, counted(v.deleted, "deletion", "deletions"))
		}
		return line + "the database counted " + strings.Join(parts, " and ") + " in the transaction of the apply before its first write, " +
			"which an event trigger that fires for a temporary table of the apply can make, also in a block that it rolls back, " +
			"so the apply cannot tell which rows were written"
	case versionsPartitions:
		return line + "the transaction of the apply attached, detached, created, or dropped a partition in the tree of the table after its first write, " +
			"so the apply cannot tell whether it changed rows that the plan does not show"
	case versionsRewrite:
		what := "the table"
		if v.partitioned {
			what = "the table, or a partition of it,"
		}
		return line + "the transaction of the apply rewrote " + what + " after its first write, " +
			"as CLUSTER, TRUNCATE, ALTER TABLE ... SET TABLESPACE, and an ALTER TABLE that changes the type of a column can, " +
			"so the apply cannot tell whether it changed rows that the plan does not show"
	case versionsAttached:
		return line + "another session attached or created a partition in the tree of the table" + attachedWhat +
			", so the apply cannot tell whether its transaction changed rows of that partition"
	}
	within := "the updates that the plan allows"
	if len(l.b.keys) > 0 {
		within = "the updates that " + keysPhrase(l.b.keys) + " can make"
	}
	noun, nouns := "update", "updates"
	if l.b.moves {
		noun, nouns = "update or move to another partition", "updates or moves to another partition"
	}
	bound := fmt.Sprintf("and the plan allows from %d to %d", l.b.least, l.b.most)
	if l.b.least == l.b.most {
		bound = fmt.Sprintf("and the plan has %d", l.b.least)
	}
	tail := ", within " + within + ": the database counted " + counted(l.updates, noun, nouns) + ", " + bound
	if v.kind() == versionsOutside {
		return line + "the database counted " + outsidePhrase(v.outside) + " in the transaction of the apply, where the plan shows no row" + tail
	}
	return line + "the transaction of the apply deleted or updated " + counted(v.written, "row", "rows") + " that the plan does not show" + tail
}

// outsidePhrase names the counts of each relation of outside, as in "1
// update in partition app.b_two", and, for several, "1 deletion in
// partition app.b_three, and 1 update in partition app.b_two".
func outsidePhrase(outside []outsideCount) string {
	parts := make([]string, len(outside))
	for i, o := range outside {
		var counts []string
		if o.updated > 0 {
			counts = append(counts, counted(o.updated, "update", "updates"))
		}
		if o.deleted > 0 {
			counts = append(counts, counted(o.deleted, "deletion", "deletions"))
		}
		parts[i] = strings.Join(counts, " and ") + " in partition " + o.name.String()
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + ", and " + parts[len(parts)-1]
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
	// unclear counts the lines of the versions that cannot tell whether rows
	// changed: a write before the save, a change of the partitions, or a
	// rewrite, of which the last two are commands that the step can move out
	// of the apply. attached counts the lines of a partition that another
	// session attached or created, and own the other lines, whose causes
	// the transaction holds.
	var beyond, short, byKeys, keyed, rewrites, partitions bool
	var unclear, attached, own int
	for _, l := range lines {
		out = append(out, l.text(settingsFile))
		kind := l.versionsKind()
		if kind == versionsAttached {
			attached++
			continue
		}
		own++
		if l.letThrough() {
			through = append(through, strconv.Quote(l.name.String()))
		}
		beyond = beyond || l.moreDeletions || l.moreUpdates || l.beyondPlan()
		if kind == versionsEarly || kind == versionsPartitions || kind == versionsRewrite {
			unclear++
		}
		rewrites = rewrites || kind == versionsRewrite
		partitions = partitions || kind == versionsPartitions
		short = short || l.short()
		byKeys = byKeys || l.moreUpdates || l.namesDeleteKeys() || l.writtenByKeys()
		keyed = keyed || l.namesKeys() || l.namesDeleteKeys()
	}
	// A partition that another session attached or created does not come
	// back in the next apply, which saves its rows, as a change of the
	// schema of another session does not (ADR-0082).
	if own == 0 {
		what := "a partition in the tree of the table"
		if attached > 1 {
			what = "partitions in the trees of these tables"
		}
		return errors.New(strings.Join(append(out, "another session attached or created "+what+attachedWhat+
			", so the apply stops before its commit: run the apply again, and make schema changes before an apply, not while it runs"), "\n"))
	}
	these, them := "these tables", "them"
	if own == 1 {
		these, them = "the table", "it"
	}
	var what string
	switch {
	case beyond && short:
		what = "the database counted other deletions or updates than the plan has"
	case short:
		what = "the database counted fewer deletions or updates than the plan has"
	case beyond:
		what = "the database deleted or updated rows beyond the plan"
	}
	// A line of the versions that cannot tell whether rows changed does not
	// say that the database deleted or updated rows beyond the plan.
	const unclearWhat = " in a way that keeps the apply from telling whether it deleted or updated rows that the plan does not show"
	switch {
	case unclear > 0 && what == "":
		what = "the transaction of the apply changed " + these + unclearWhat
	case unclear == 1:
		what += ", and the transaction of the apply changed another table" + unclearWhat
	case unclear > 1:
		what += ", and the transaction of the apply changed other tables" + unclearWhat
	}
	switch {
	case attached == 1:
		what += ", and another session attached or created a partition in the tree of another table" + attachedWhat
	case attached > 1:
		what += ", and another session attached or created partitions in the trees of other tables" + attachedWhat
	}
	causes := countCauses + " does that"
	if byKeys {
		causes += ", or an action ON UPDATE of a foreign key"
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
	if rewrites || partitions {
		// A command that rewrites a table or changes its partitions does
		// what it does as well outside the transaction of the apply, where
		// the check of the versions does not see it.
		command, table := "the command", "the table"
		if own > 1 {
			command, table = "a command", "a table"
		}
		does := "rewrites " + table
		switch {
		case rewrites && partitions:
			does += " or changes its partitions"
		case partitions:
			does = "changes the partitions of " + table
		}
		last += ", or run " + command + " that " + does + " before or after the apply, rather than in its transaction"
	}
	if len(through) > 0 {
		changes := them
		if own == 1 {
			changes = "the table"
		}
		names, list := "them", "["+strings.Join(through, ", ")+"]"
		if len(through) == 1 {
			names = "it"
		}
		if len(through) < own {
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
