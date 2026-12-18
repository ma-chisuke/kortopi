package postgres

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// writeKind is a kind of write, with its bit of pg_trigger.tgtype.
type writeKind int

// The kinds of write, and the bit of a row trigger in pg_trigger.tgtype.
const (
	writeInsert writeKind = 4
	writeDelete writeKind = 8
	writeUpdate writeKind = 16
	rowTrigger            = 1
)

// ruleKinds names the kind of write of each kind of statement of
// pg_rewrite.ev_type that writes rows.
var ruleKinds = map[string]writeKind{"2": writeUpdate, "3": writeInsert, "4": writeDelete}

// firing is a statement that a run sends to a relation, or that the action
// of a foreign key runs on it, for the triggers and the rules that it can
// fire (ADR-0081).
type firing struct {
	rel  uint32
	kind writeKind
	// set holds, for an update, the columns that it sets in an apply, and
	// sqlSet those in a session that runs the plan as SQL. A trigger UPDATE
	// OF certain columns fires when the update sets one of them.
	set    []string
	sqlSet []string
	// moves holds, for an update, the columns whose change can move a row to
	// another partition of the tree of the relation.
	moves []string
	// rows is true when rows can be written, so that the row triggers of the
	// relation and of its partitions fire, and not only its statement
	// triggers.
	rows bool
	// rules is true for an action of a foreign key, which fires the rules of
	// the relation. A rule that a write of the plan would fire stops the plan
	// (ADR-0038).
	rules bool
}

// treeRelation is a relation of the tree of a relation that a statement
// writes: the relation, or a partition of it at any depth.
type treeRelation struct {
	name        declaration.TableName
	partitioned bool
	// foreign is true for a foreign table.
	foreign bool
	// keyExpression is true for a partitioned table whose key holds an
	// expression, and key holds the columns of its key.
	keyExpression bool
	key           []string
}

// tableTrigger is a trigger of the catalogs that a team created: no trigger
// that enforces a foreign key.
type tableTrigger struct {
	oid, rel uint32
	// parent is the trigger of the partitioned table that a trigger of a
	// partition was made from, or 0.
	parent uint32
	name   string
	typ    int
	// enabled is true when the trigger fires in a session whose
	// session_replication_role is origin, as an apply requires: tgenabled O,
	// or A for ENABLE ALWAYS.
	enabled bool
	// columns holds, for a trigger UPDATE OF certain columns, the columns
	// whose update fires it: those columns, and the columns that a generated
	// column among them reads. It is empty for a trigger that every update
	// fires.
	columns []string
}

// updateKey is a foreign key ON UPDATE CASCADE, SET NULL, or SET DEFAULT
// that an update of the plan can run, or that such an action can run in
// turn, by the columns that it changes: the bounds of the counts of an
// apply allow the updates that it makes in the rows that the plan writes
// (ADR-0084).
type updateKey struct {
	oid  uint32
	name string
	// action is CASCADE, SET NULL, or SET DEFAULT.
	action string
	// rel is the referencing relation, relName its name, top the
	// partitioned table at the top of its tree, or rel itself, and topName
	// the name of top.
	rel, top uint32
	relName  declaration.TableName
	topName  declaration.TableName
	// columns holds the columns of the key in rel, in their order, which
	// the action sets.
	columns []string
	// refName is the referenced relation, and refColumns its columns that
	// the key references, in the order of columns. ops holds the operators
	// of the key by which the action finds the referencing rows of a
	// referenced row, in the same order: each takes the referenced value
	// first. It is empty when an operator cannot be named.
	refName    declaration.TableName
	refColumns []string
	ops        []equality
	// collations holds, in the order of columns, the collation of each
	// column of the key, qualified and quoted, where it differs from the one
	// of its referenced column, and "" where they are the same, and
	// reachCollations the collation by which the action finds the
	// referencing rows likewise (actionCollation). An update compares the
	// values of a column of the key with its own collation.
	collations, reachCollations []string
	// moves is true when the action can move a row of rel to another
	// partition: a partitioned table of the tree of rel has a key with one
	// of columns, or with an expression.
	moves bool
	// reached holds, for each declared table whose rows are rows of rel,
	// the rows that the action reaches and that the plan writes, as an
	// apply reads them before its first write (reachedReads).
	reached map[declaration.TableName]reachedRows
}

// reachedRows counts the rows of a declared table that an action ON UPDATE
// of a foreign key reaches, by the values that they hold before the first
// write of the apply, and that the plan updates, where the action does not
// leave them as declared, or deletes.
type reachedRows struct {
	updated, deleted int64
}

// updateActions names the actions of pg_constraint.confupdtype that write.
var updateActions = map[string]string{"c": "CASCADE", "n": "SET NULL", "d": "SET DEFAULT"}

// tableRule is a rule of a relation that fires in a session of origin.
type tableRule struct {
	name string
	kind writeKind
}

// firedName names a trigger or a rule of a relation.
type firedName struct {
	name string
	rule bool
}

// Triggers names the triggers, the rules, and the event triggers that a run
// of the plan can fire (ADR-0081), from the catalogs of the snapshot of the
// plan, which every role may read, with no lock on a table:
//
//   - the triggers of each statement of writes: its statement triggers, and
//     the row triggers of the table and of its partitions at every depth;
//     where an update changes a column of a partition key of the tree, or
//     the key is an expression, the row triggers of DELETE and INSERT of the
//     partitions too, since PostgreSQL moves a row to another partition by a
//     deletion and an insertion;
//   - the triggers and the rules of the referencing relation of each foreign
//     key ON DELETE CASCADE, SET NULL, or SET DEFAULT that the walk of the
//     deletions of the plan met: its statement triggers for every such key,
//     also one without referencing rows, and its row triggers where the walk
//     counted rows or could not count them. A key whose triggers are
//     disabled runs no action and fires nothing;
//   - the triggers and the rules of UPDATE of the referencing relation of
//     each foreign key ON UPDATE CASCADE, SET NULL, or SET DEFAULT that
//     references a column whose value an update of writes changes, row and
//     statement triggers: the plan does not count the rows of such an
//     action, nor follow a key behind it (ADR-0027). Where such a key
//     exists, whatever its action, the names stop, as they stop at a step
//     of the walk whose effect is not known, and Stopped says so. The
//     session keeps those keys, and the keys with such an action behind
//     them, for the bounds of the counts of an apply (ADR-0084), with the
//     declared tables whose updates can move a row to another partition;
//   - the event triggers that kortopi's commands raise: a DDL command on a
//     temporary table, and the login of a connection.
//
// A trigger fires in a session whose session_replication_role is origin. A
// trigger that a partition has from its partitioned table is named once,
// with the highest relation of the tree that defines it. A trigger UPDATE OF
// certain columns is named for an update that sets one of them, for an apply
// and for the plan as SQL each. Where the setting event_triggers is off,
// which PostgreSQL 17 and later have, no event trigger is named.
func (s *Session) Triggers(ctx context.Context, writes []plan.TableWrites) (_ plan.Triggers, err error) {
	defer s.explainWait(ctx, &err)
	if s.export {
		return plan.Triggers{}, errExport
	}
	var out plan.Triggers
	written := make([]uint32, len(writes))
	var firings []firing
	for i, w := range writes {
		lt, ok := s.loaded[w.Name]
		if !ok {
			return plan.Triggers{}, fmt.Errorf("table %s: Diff has not loaded its declared rows", w.Name)
		}
		written[i] = lt.meta.oid
		if w.Inserts {
			firings = append(firings, firing{rel: lt.meta.oid, kind: writeInsert, rows: true})
		}
		if w.Updates {
			firings = append(firings, firing{rel: lt.meta.oid, kind: writeUpdate, set: w.Set, sqlSet: w.Changed, moves: w.Changed, rows: true})
		}
		if w.Deletes {
			firings = append(firings, firing{rel: lt.meta.oid, kind: writeDelete, rows: true})
		}
	}
	for _, k := range s.effectMet {
		if k.disabled {
			// PostgreSQL runs no action of the key, whether or not the role
			// may read its referencing table.
			continue
		}
		if k.unknown != plan.Known {
			out.Stopped = true
		}
		f := firing{rel: k.fromOID, kind: writeDelete, rows: k.rows || k.unknown.Unread(), rules: true}
		if k.onDelete != "CASCADE" {
			f.kind, f.set, f.sqlSet, f.moves = writeUpdate, k.set, k.set, k.set
		}
		firings = append(firings, f)
	}
	actions, keys, err := s.onUpdateActions(ctx, written, writes)
	if err != nil {
		return plan.Triggers{}, err
	}
	firings = append(firings, actions...)
	behind, err := s.keysBehind(ctx, actions)
	if err != nil {
		return plan.Triggers{}, err
	}
	out.Stopped = out.Stopped || behind
	var further []updateKey
	if behind {
		if further, err = s.followUpdateKeys(ctx, keys); err != nil {
			return plan.Triggers{}, err
		}
	}

	roots := make([]uint32, 0, len(firings))
	for _, f := range firings {
		if !slices.Contains(roots, f.rel) {
			roots = append(roots, f.rel)
		}
	}
	// An apply reads, in the same round trip, the rows that each key
	// reaches, before its first write.
	var reads []batchRead
	if s.apply {
		reads = slices.Concat(s.reachedReads(keys), s.reachedReads(further))
	}
	rels, trees, err := s.readTrees(ctx, roots, reads...)
	if err != nil {
		return plan.Triggers{}, err
	}
	for i, w := range writes {
		lt := s.loaded[w.Name]
		lt.movesOnUpdate = w.Updates && movesRows(rels, trees[written[i]], w.Changed)
		lt.foreignPartition = slices.ContainsFunc(trees[written[i]], func(rel uint32) bool { return rels[rel].foreign })
	}
	for i := range keys {
		keys[i].moves = movesRows(rels, trees[keys[i].rel], keys[i].columns)
	}
	s.updateKeys = slices.Concat(keys, further)
	triggers, err := s.readTableTriggers(ctx, slices.Sorted(maps.Keys(rels)))
	if err != nil {
		return plan.Triggers{}, err
	}
	var ruled []uint32
	for _, f := range firings {
		if f.rules && !slices.Contains(ruled, f.rel) {
			ruled = append(ruled, f.rel)
		}
	}
	rules, err := s.readFiringRules(ctx, ruled)
	if err != nil {
		return plan.Triggers{}, err
	}
	if out.Events, err = s.readEventTriggers(ctx); err != nil {
		return plan.Triggers{}, err
	}

	names := make(map[uint32]map[firedName]*plan.Trigger)
	for _, f := range firings {
		f.fire(rels, trees[f.rel], triggers, rules[f.rel], names)
	}
	out.Tables = triggerTables(rels, trees, written, roots, names)
	return out, nil
}

// fire adds the names that f can fire to names, by the relation that names
// each: its statement triggers, the row triggers of its tree when rows can
// be written, and its rules for an action of a foreign key.
func (f *firing) fire(rels map[uint32]*treeRelation, tree []uint32, triggers map[uint32][]*tableTrigger, rules []tableRule,
	names map[uint32]map[firedName]*plan.Trigger) {
	add := func(rel uint32, n firedName, kind writeKind, columns []string) {
		if names[rel] == nil {
			names[rel] = make(map[firedName]*plan.Trigger)
		}
		t := names[rel][n]
		if t == nil {
			t = &plan.Trigger{Name: n.name, Rule: n.rule}
			names[rel][n] = t
		}
		if kind != writeUpdate || len(columns) == 0 || sets(f.set, columns) {
			addKind(&t.Kinds, kind)
		}
		if kind != writeUpdate || len(columns) == 0 || sets(f.sqlSet, columns) {
			addKind(&t.SQLKinds, kind)
		}
	}
	for _, tg := range triggers[f.rel] {
		if tg.enabled && tg.typ&rowTrigger == 0 && tg.typ&int(f.kind) != 0 {
			add(f.rel, firedName{name: tg.name}, f.kind, tg.columns)
		}
	}
	if f.rows {
		// PostgreSQL fires row triggers on the partitions that hold the rows,
		// those that a partition has from its partitioned table among them,
		// and the statement triggers of the relation of the statement alone.
		moves := f.kind == writeUpdate && movesRows(rels, tree, f.moves)
		byOID := make(map[uint32]*tableTrigger)
		for _, rel := range tree {
			for _, tg := range triggers[rel] {
				byOID[tg.oid] = tg
			}
		}
		for _, rel := range tree {
			if rels[rel].partitioned {
				continue
			}
			for _, tg := range triggers[rel] {
				if !tg.enabled || tg.typ&rowTrigger == 0 {
					continue
				}
				named := tg
				for p := byOID[named.parent]; p != nil; p = byOID[named.parent] {
					named = p
				}
				n := firedName{name: named.name}
				if tg.typ&int(f.kind) != 0 {
					add(named.rel, n, f.kind, tg.columns)
				}
				for _, k := range []writeKind{writeInsert, writeDelete} {
					if moves && tg.typ&int(k) != 0 {
						add(named.rel, n, k, nil)
					}
				}
			}
		}
	}
	if f.rules {
		for _, r := range rules {
			if r.kind == f.kind {
				add(f.rel, firedName{name: r.name, rule: true}, f.kind, nil)
			}
		}
	}
}

// sets reports whether an update of the columns set sets one of columns.
func sets(set, columns []string) bool {
	return slices.ContainsFunc(columns, func(c string) bool { return slices.Contains(set, c) })
}

// addKind adds kind to kinds.
func addKind(kinds *plan.WriteKinds, kind writeKind) {
	switch kind {
	case writeInsert:
		kinds.Insert = true
	case writeUpdate:
		kinds.Update = true
	case writeDelete:
		kinds.Delete = true
	}
}

// movesRows reports whether an update of the columns changed can move a row
// of the tree to another partition: a partitioned table of the tree has a
// key with one of the columns, or with an expression, which may read one.
func movesRows(rels map[uint32]*treeRelation, tree []uint32, changed []string) bool {
	return slices.ContainsFunc(tree, func(rel uint32) bool {
		r := rels[rel]
		return r.partitioned && (r.keyExpression || sets(changed, r.key))
	})
}

// triggerTables returns the relations of names that have a name, in the
// order of the lines of a plan: each table of written, in its order,
// followed by the partitions of its tree by schema and then by name; then
// the relations that only foreign keys reach: the top of each tree of
// roots that holds them, by schema and then by name, each followed by the
// other relations of its tree in the same way.
func triggerTables(rels map[uint32]*treeRelation, trees map[uint32][]uint32, written, roots []uint32,
	names map[uint32]map[firedName]*plan.Trigger) []plan.TriggerTable {
	byName := func(a, b uint32) int {
		return cmp.Or(cmp.Compare(rels[a].name.Schema, rels[b].name.Schema), cmp.Compare(rels[a].name.Name, rels[b].name.Name))
	}
	var out []plan.TriggerTable
	placed := make(map[uint32]bool)
	place := func(top uint32, reached bool) {
		tree := trees[top]
		rest := slices.SortedFunc(slices.Values(tree[1:]), byName)
		for _, rel := range append([]uint32{top}, rest...) {
			if placed[rel] || len(names[rel]) == 0 {
				continue
			}
			placed[rel] = true
			t := plan.TriggerTable{Name: rels[rel].name, Reached: reached}
			for _, n := range names[rel] {
				t.Names = append(t.Names, *n)
			}
			slices.SortFunc(t.Names, func(a, b plan.Trigger) int {
				if a.Rule != b.Rule {
					if a.Rule {
						return 1
					}
					return -1
				}
				return cmp.Compare(a.Name, b.Name)
			})
			out = append(out, t)
		}
	}
	inTree := func(rel uint32, tops []uint32) bool {
		return slices.ContainsFunc(tops, func(top uint32) bool { return top != rel && slices.Contains(trees[top], rel) })
	}
	for _, rel := range written {
		place(rel, false)
	}
	var reached []uint32
	for _, rel := range roots {
		if !slices.Contains(written, rel) && !inTree(rel, written) && !inTree(rel, roots) {
			reached = append(reached, rel)
		}
	}
	slices.SortFunc(reached, byName)
	for _, rel := range reached {
		place(rel, true)
	}
	return out
}

// onUpdateActions returns an update of the referencing relation of each
// foreign key ON UPDATE CASCADE, SET NULL, or SET DEFAULT that references a
// column whose value an update of writes changes, for the tables of
// written, their OIDs, and the keys themselves. PostgreSQL runs the action
// of the key when the value of a referenced column changes, and an action
// sets the columns of the key. A key whose triggers of the update do not
// fire in a session of origin runs no action.
func (s *Session) onUpdateActions(ctx context.Context, written []uint32, writes []plan.TableWrites) ([]firing, []updateKey, error) {
	var oids []uint32
	var columns []string
	for i, w := range writes {
		for _, c := range w.Changed {
			oids, columns = append(oids, written[i]), append(columns, c)
		}
	}
	if len(oids) == 0 {
		return nil, nil, nil
	}
	keys, err := s.readUpdateKeys(ctx, oids, columns)
	if err != nil {
		return nil, nil, fmt.Errorf("read the foreign keys that reference the columns that the updates change: %w", err)
	}
	out := make([]firing, len(keys))
	for i, k := range keys {
		out[i] = firing{kind: writeUpdate, rows: true, rules: true, rel: k.rel, set: k.columns, sqlSet: k.columns, moves: k.columns}
	}
	return out, keys, nil
}

// readUpdateKeys reads the foreign keys ON UPDATE CASCADE, SET NULL, or SET
// DEFAULT that reference a column whose value changes, whose triggers of the
// update fire in a session of origin, by keysOfChangedColumns.
func (s *Session) readUpdateKeys(ctx context.Context, oids []uint32, columns []string) ([]updateKey, error) {
	rows, err := s.keysOfChangedColumns(ctx, oids, columns, ` AND co.confupdtype IN ('c', 'n', 'd')
			AND EXISTS (WITH RECURSIVE made(oid) AS (
					SELECT co.oid
					UNION ALL SELECT c2.oid FROM pg_catalog.pg_constraint AS c2 JOIN made ON c2.conparentid = made.oid
				)
				SELECT FROM pg_catalog.pg_trigger AS tg
				JOIN made ON tg.tgconstraint = made.oid
				JOIN pg_catalog.pg_proc AS fn ON fn.oid = tg.tgfoid
				WHERE tg.tgenabled IN ('O', 'A')
					AND fn.proname IN ('RI_FKey_cascade_upd', 'RI_FKey_setnull_upd', 'RI_FKey_setdefault_upd'))`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []updateKey
	for rows.Next() {
		var k updateKey
		var action string
		var opSchemas, opNames, refCollSchemas, refCollNames, collSchemas, collNames []string
		var refDeterministic []bool
		if err := rows.Scan(&k.oid, &k.rel, &k.columns, &k.name, &action, &k.top, &k.topName.Schema, &k.topName.Name,
			&k.relName.Schema, &k.relName.Name, &k.refName.Schema, &k.refName.Name, &k.refColumns, &opSchemas, &opNames,
			&refCollSchemas, &refCollNames, &refDeterministic, &collSchemas, &collNames); err != nil {
			return nil, err
		}
		k.action = updateActions[action]
		refCollations := qualifiedCollations(refCollSchemas, refCollNames, len(k.columns))
		k.collations = qualifiedCollations(collSchemas, collNames, len(k.columns))
		k.reachCollations = make([]string, len(k.columns))
		for j := range k.reachCollations {
			k.reachCollations[j] = actionCollation(k.action, refCollations[j], j >= len(refDeterministic) || refDeterministic[j], k.collations[j])
		}
		if len(opNames) == len(k.columns) && len(k.refColumns) == len(k.columns) && !slices.ContainsFunc(opNames, func(op string) bool { return !validOperator(op) }) {
			for i, op := range opNames {
				k.ops = append(k.ops, equality{kind: compareOperator, schema: opSchemas[i], op: op})
			}
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// qualifiedCollations returns the collations of schemas and names, qualified
// and quoted, n of them, with "" for a collation that has no name.
func qualifiedCollations(schemas, names []string, n int) []string {
	out := make([]string, n)
	for i := range out {
		if i < len(schemas) && i < len(names) && names[i] != "" {
			out[i] = quoteIdent(schemas[i]) + "." + quoteIdent(names[i])
		}
	}
	return out
}

// actionCollation returns the collation by which the action ON UPDATE
// action of a foreign key finds the referencing rows of a column of the key
// whose collation col differs from the collation ref of its referenced
// column, or "" where the two are the same, as PostgreSQL 15 to 17 do:
// CASCADE by the collation of the column of the key, and SET NULL and SET
// DEFAULT by the collation of the referenced column where that collation is
// nondeterministic, and by the one of the column of the key otherwise.
// PostgreSQL 18 refuses a key whose columns have different collations where
// one is nondeterministic, and two deterministic collations take the same
// values for equal, so the choice is the same there.
func actionCollation(action, ref string, refDeterministic bool, col string) string {
	if action != "CASCADE" && !refDeterministic {
		return ref
	}
	return col
}

// collated returns expr with the collation c, or expr itself where c is "".
func collated(expr, c string) string {
	if c == "" {
		return expr
	}
	return "(" + expr + " COLLATE " + c + ")"
}

// followUpdateKeys returns the foreign keys ON UPDATE CASCADE, SET NULL, or
// SET DEFAULT that reference a column that the action of a key of keys
// sets, and those behind them in turn, each once, with whether its action
// can move a row to another partition. The plan names no trigger behind
// them (keysBehind), but the bounds of the counts of an apply allow the
// updates that they make in the rows that the plan updates (ADR-0084).
func (s *Session) followUpdateKeys(ctx context.Context, keys []updateKey) ([]updateKey, error) {
	seen := make(map[uint32]bool, len(keys))
	for _, k := range keys {
		seen[k.oid] = true
	}
	var out []updateKey
	for last := keys; len(last) > 0; {
		var oids []uint32
		var columns []string
		for _, k := range last {
			for _, c := range k.columns {
				oids, columns = append(oids, k.rel), append(columns, c)
			}
		}
		next, err := s.readUpdateKeys(ctx, oids, columns)
		if err != nil {
			return nil, fmt.Errorf("read the foreign keys that reference the columns that the actions ON UPDATE change: %w", err)
		}
		last = nil
		for _, k := range next {
			if !seen[k.oid] {
				seen[k.oid] = true
				last = append(last, k)
			}
		}
		out = append(out, last...)
	}
	if len(out) == 0 {
		return nil, nil
	}
	roots := make([]uint32, 0, len(out))
	for _, k := range out {
		if !slices.Contains(roots, k.rel) {
			roots = append(roots, k.rel)
		}
	}
	rels, trees, err := s.readTrees(ctx, roots)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].moves = movesRows(rels, trees[out[i].rel], out[i].columns)
	}
	return out, nil
}

// keysBehind reports whether a foreign key, whatever its action, references
// a column that one of actions, the updates of the actions ON UPDATE, sets.
// The plan does not follow such a key (ADR-0027), so the names stop at the
// referencing relation of the action, as they stop at a step of the walk of
// the deletions whose columns another key references (plan.FollowsOnUpdate).
func (s *Session) keysBehind(ctx context.Context, actions []firing) (bool, error) {
	var oids []uint32
	var columns []string
	for _, f := range actions {
		for _, c := range f.set {
			oids, columns = append(oids, f.rel), append(columns, c)
		}
	}
	if len(oids) == 0 {
		return false, nil
	}
	rows, err := s.keysOfChangedColumns(ctx, oids, columns, "")
	if err != nil {
		return false, fmt.Errorf("read the foreign keys that reference the columns that the actions ON UPDATE change: %w", err)
	}
	defer rows.Close()
	behind := rows.Next()
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("read the foreign keys that reference the columns that the actions ON UPDATE change: %w", err)
	}
	return behind, nil
}

// keysOfChangedColumns reads, by OID, each foreign key that PostgreSQL
// enforces and that references a column whose value changes, with its
// referencing relation and the columns of the key in their order, its name,
// its action ON UPDATE, and the partitioned table at the top of the tree of
// the referencing relation, or the relation itself, with its name; then the
// names of the referencing and of the referenced relation, the referenced
// columns, the schemas and the names of the operators PK = FK of the key,
// and the collations of the key (keyCollationsSQL), each in the order of
// the columns of the key. oids and
// columns pair a relation with a name of its column that changes. A key
// references a column of the relation, of a partition of it, or of a
// partitioned table above it, or a generated column that reads one; a key
// of a partitioned table is read once, from the partitioned table. The
// query walks pg_inherits, which locks nothing, where pg_partition_tree
// takes a lock on each partition. where holds more conditions on the key,
// co.
func (s *Session) keysOfChangedColumns(ctx context.Context, oids []uint32, columns []string, where string) (pgx.Rows, error) {
	enforced := ""
	if s.major >= enforcedSince {
		enforced = " AND co.conenforced"
	}
	return s.tx.Query(ctx, `WITH RECURSIVE changed(relid, name) AS (
			SELECT c.relid, c.name FROM ROWS FROM (pg_catalog.unnest($1::pg_catalog.oid[]), pg_catalog.unnest($2::pg_catalog.text[])) AS c(relid, name)
		), down(top, relid) AS (
			SELECT c.relid, c.relid FROM changed AS c
			UNION
			SELECT d.top, h.inhrelid FROM down AS d
				JOIN pg_catalog.pg_class AS p ON p.oid = d.relid AND p.relkind = 'p'
				JOIN pg_catalog.pg_inherits AS h ON h.inhparent = d.relid
		), up(top, relid) AS (
			SELECT c.relid, c.relid FROM changed AS c
			UNION
			SELECT u.top, h.inhparent FROM up AS u
				JOIN pg_catalog.pg_class AS r ON r.oid = u.relid AND r.relispartition
				JOIN pg_catalog.pg_inherits AS h ON h.inhrelid = u.relid
		), referenced(top, relid) AS (
			SELECT top, relid FROM down UNION SELECT top, relid FROM up
		)
		SELECT DISTINCT co.oid, co.conrelid,
			ARRAY(SELECT a.attname::pg_catalog.text FROM pg_catalog.unnest(co.conkey) WITH ORDINALITY AS k(attnum, i)
				JOIN pg_catalog.pg_attribute AS a ON a.attrelid = co.conrelid AND a.attnum = k.attnum ORDER BY k.i),
			co.conname::pg_catalog.text, co.confupdtype::pg_catalog.text, t.oid, tn.nspname::pg_catalog.text, t.relname::pg_catalog.text,
			rn.nspname::pg_catalog.text, r.relname::pg_catalog.text, fn.nspname::pg_catalog.text, fr.relname::pg_catalog.text,
			ARRAY(SELECT a.attname::pg_catalog.text FROM pg_catalog.unnest(co.confkey) WITH ORDINALITY AS k(attnum, i)
				JOIN pg_catalog.pg_attribute AS a ON a.attrelid = co.confrelid AND a.attnum = k.attnum ORDER BY k.i),
			ARRAY(SELECT n.nspname::pg_catalog.text FROM pg_catalog.unnest(co.conpfeqop) WITH ORDINALITY AS e(op, i)
				JOIN pg_catalog.pg_operator AS o ON o.oid = e.op JOIN pg_catalog.pg_namespace AS n ON n.oid = o.oprnamespace ORDER BY e.i),
			ARRAY(SELECT o.oprname::pg_catalog.text FROM pg_catalog.unnest(co.conpfeqop) WITH ORDINALITY AS e(op, i)
				JOIN pg_catalog.pg_operator AS o ON o.oid = e.op ORDER BY e.i),
			`+keyCollationsSQL()+`
		FROM referenced AS f
		JOIN pg_catalog.pg_constraint AS co ON co.confrelid = f.relid
		JOIN pg_catalog.pg_class AS t ON t.oid = COALESCE(pg_catalog.pg_partition_root(co.conrelid::pg_catalog.regclass)::pg_catalog.oid, co.conrelid)
		JOIN pg_catalog.pg_namespace AS tn ON tn.oid = t.relnamespace
		JOIN pg_catalog.pg_class AS r ON r.oid = co.conrelid
		JOIN pg_catalog.pg_namespace AS rn ON rn.oid = r.relnamespace
		JOIN pg_catalog.pg_class AS fr ON fr.oid = co.confrelid
		JOIN pg_catalog.pg_namespace AS fn ON fn.oid = fr.relnamespace
		WHERE co.contype = 'f' AND co.conparentid = 0`+enforced+`
			AND EXISTS (SELECT FROM pg_catalog.unnest(co.confkey) AS k(attnum)
				JOIN pg_catalog.pg_attribute AS a ON a.attrelid = co.confrelid AND a.attnum = k.attnum
				WHERE `+changesWith("a", "ARRAY(SELECT c.name FROM changed AS c WHERE c.relid = f.top)")+`)`+where+`
		ORDER BY co.oid`, oids, columns)
}

// keyCollationsSQL returns the arrays that hold, for each column of the
// foreign key co in its order, where the column and its referenced column
// have different collations: the schema and the name of the collation of
// the referenced column, whether that collation is deterministic, and the
// schema and the name of the collation of the column; and "", "", true, "",
// and "" where they have the same.
func keyCollationsSQL() string {
	fields := []string{
		"COALESCE(rns.nspname::pg_catalog.text, '')", "COALESCE(rcl.collname::pg_catalog.text, '')", "COALESCE(rcl.collisdeterministic, true)",
		"COALESCE(kns.nspname::pg_catalog.text, '')", "COALESCE(kcl.collname::pg_catalog.text, '')",
	}
	arrays := make([]string, len(fields))
	for i, field := range fields {
		arrays[i] = `ARRAY(SELECT ` + field + `
				FROM ROWS FROM (pg_catalog.unnest(co.conkey), pg_catalog.unnest(co.confkey)) WITH ORDINALITY AS k(fk, pk, i)
				JOIN pg_catalog.pg_attribute AS fa ON fa.attrelid = co.conrelid AND fa.attnum = k.fk
				JOIN pg_catalog.pg_attribute AS pa ON pa.attrelid = co.confrelid AND pa.attnum = k.pk
				LEFT JOIN pg_catalog.pg_collation AS rcl ON rcl.oid = pa.attcollation AND pa.attcollation <> fa.attcollation
				LEFT JOIN pg_catalog.pg_namespace AS rns ON rns.oid = rcl.collnamespace
				LEFT JOIN pg_catalog.pg_collation AS kcl ON kcl.oid = fa.attcollation AND pa.attcollation <> fa.attcollation
				LEFT JOIN pg_catalog.pg_namespace AS kns ON kns.oid = kcl.collnamespace ORDER BY k.i)`
	}
	return strings.Join(arrays, ",\n\t\t\t")
}

// changesWith returns the condition that the column attr, an alias of
// pg_attribute, changes with an update of the columns that names, an
// expression of the type text[], gives: it is one of them, or a generated
// column that reads one. PostgreSQL records that the expression of a
// generated column, in pg_attrdef, depends on each column that it reads, in
// pg_depend.
func changesWith(attr, names string) string {
	return "(" + attr + ".attname::pg_catalog.text = ANY (" + names + ") OR (" + attr + ".attgenerated <> '' AND EXISTS (SELECT " +
		"FROM pg_catalog.pg_attrdef AS ad " +
		"JOIN pg_catalog.pg_depend AS d ON d.classid = 'pg_catalog.pg_attrdef'::pg_catalog.regclass AND d.objid = ad.oid " +
		"AND d.refclassid = 'pg_catalog.pg_class'::pg_catalog.regclass AND d.refobjid = ad.adrelid " +
		"JOIN pg_catalog.pg_attribute AS b ON b.attrelid = d.refobjid AND b.attnum = d.refobjsubid " +
		"WHERE ad.adrelid = " + attr + ".attrelid AND ad.adnum = " + attr + ".attnum AND b.attname::pg_catalog.text = ANY (" + names + "))))"
}

// batchRead is a query that a read sends in its own round trip, after its
// own query: what an error of it says that it read, its statement, and
// scan, which reads its rows.
type batchRead struct {
	what string
	sql  string
	scan func(pgx.Rows) error
}

// readTrees reads the tree of each relation of roots: the relation and its
// partitions at every depth, by pg_inherits, which locks nothing, where
// pg_partition_tree takes a lock on each partition. It returns the relations
// of the trees by OID, and the relations of the tree of each root, the root
// first. The queries of reads go in the same round trip, after it.
func (s *Session) readTrees(ctx context.Context, roots []uint32, reads ...batchRead) (_ map[uint32]*treeRelation, _ map[uint32][]uint32, err error) {
	rels := make(map[uint32]*treeRelation)
	trees := make(map[uint32][]uint32, len(roots))
	if len(roots) == 0 {
		return rels, trees, nil
	}
	b := &pgx.Batch{}
	b.Queue(`WITH RECURSIVE tree(root, relid, depth) AS (
			SELECT g.oid, g.oid, 0 FROM pg_catalog.unnest($1::pg_catalog.oid[]) AS g(oid)
			UNION
			SELECT t.root, h.inhrelid, t.depth + 1 FROM tree AS t
				JOIN pg_catalog.pg_class AS p ON p.oid = t.relid AND p.relkind = 'p'
				JOIN pg_catalog.pg_inherits AS h ON h.inhparent = t.relid
		)
		SELECT t.root, t.relid, n.nspname::pg_catalog.text, c.relname::pg_catalog.text, c.relkind = 'p', c.relkind = 'f',
			COALESCE(pt.partexprs IS NOT NULL, false),
			ARRAY(SELECT a.attname::pg_catalog.text FROM pg_catalog.unnest(pt.partattrs::pg_catalog.int2[]) AS k(attnum)
				JOIN pg_catalog.pg_attribute AS a ON a.attrelid = pt.partrelid AND a.attnum = k.attnum)
		FROM tree AS t
		JOIN pg_catalog.pg_class AS c ON c.oid = t.relid
		JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
		LEFT JOIN pg_catalog.pg_partitioned_table AS pt ON pt.partrelid = t.relid
		ORDER BY t.root, t.depth, t.relid`, roots)
	for _, r := range reads {
		b.Queue(r.sql)
	}
	br := s.tx.SendBatch(ctx, b)
	defer func() {
		if cErr := br.Close(); err == nil && cErr != nil {
			err = fmt.Errorf("read the partitions of the tables that the run writes: %w", cErr)
		}
	}()
	rows, err := br.Query()
	if err != nil {
		return nil, nil, fmt.Errorf("read the partitions of the tables that the run writes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var root, rel uint32
		r := &treeRelation{}
		if err := rows.Scan(&root, &rel, &r.name.Schema, &r.name.Name, &r.partitioned, &r.foreign, &r.keyExpression, &r.key); err != nil {
			return nil, nil, fmt.Errorf("read the partitions of the tables that the run writes: %w", err)
		}
		rels[rel] = r
		if !slices.Contains(trees[root], rel) {
			trees[root] = append(trees[root], rel)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("read the partitions of the tables that the run writes: %w", err)
	}
	for _, root := range roots {
		if len(trees[root]) == 0 {
			return nil, nil, fmt.Errorf("read the partitions of the tables that the run writes: the catalogs have no relation of OID %d", root)
		}
	}
	for _, r := range reads {
		rows, err := br.Query()
		if err == nil {
			err = r.scan(rows)
			rows.Close()
		}
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", r.what, err)
		}
	}
	return rels, trees, nil
}

// readTableTriggers reads the triggers of the relations rels that a team
// created, by relation: no trigger that enforces a foreign key, which is
// internal.
func (s *Session) readTableTriggers(ctx context.Context, rels []uint32) (map[uint32][]*tableTrigger, error) {
	rows, err := s.tx.Query(ctx, `SELECT t.oid, t.tgrelid, t.tgparentid, t.tgname::pg_catalog.text, t.tgtype::pg_catalog.int4,
			t.tgenabled IN ('O', 'A'),
			ARRAY(SELECT a.attname::pg_catalog.text FROM pg_catalog.unnest(t.tgattr::pg_catalog.int2[]) AS k(attnum)
					JOIN pg_catalog.pg_attribute AS a ON a.attrelid = t.tgrelid AND a.attnum = k.attnum
				UNION
				SELECT a.attname::pg_catalog.text FROM pg_catalog.unnest(t.tgattr::pg_catalog.int2[]) AS k(attnum)
					JOIN pg_catalog.pg_attribute AS g ON g.attrelid = t.tgrelid AND g.attnum = k.attnum AND g.attgenerated <> ''
					JOIN pg_catalog.pg_attrdef AS ad ON ad.adrelid = g.attrelid AND ad.adnum = g.attnum
					JOIN pg_catalog.pg_depend AS d ON d.classid = 'pg_catalog.pg_attrdef'::pg_catalog.regclass AND d.objid = ad.oid
						AND d.refclassid = 'pg_catalog.pg_class'::pg_catalog.regclass AND d.refobjid = ad.adrelid
					JOIN pg_catalog.pg_attribute AS a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid)
		FROM pg_catalog.pg_trigger AS t
		WHERE t.tgrelid = ANY ($1::pg_catalog.oid[]) AND NOT t.tgisinternal
		ORDER BY t.oid`, rels)
	if err != nil {
		return nil, fmt.Errorf("read the triggers of the tables that the run writes: %w", err)
	}
	defer rows.Close()
	out := make(map[uint32][]*tableTrigger)
	for rows.Next() {
		tg := &tableTrigger{}
		if err := rows.Scan(&tg.oid, &tg.rel, &tg.parent, &tg.name, &tg.typ, &tg.enabled, &tg.columns); err != nil {
			return nil, fmt.Errorf("read the triggers of the tables that the run writes: %w", err)
		}
		out[tg.rel] = append(out[tg.rel], tg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the triggers of the tables that the run writes: %w", err)
	}
	return out, nil
}

// readFiringRules reads the rules of the relations rels that rewrite a
// statement that writes rows in a session of origin, by relation, as
// readRules reads those of a declared table (ADR-0038). A rule fires for a
// statement on its own relation, not for one on a partitioned table above
// it.
func (s *Session) readFiringRules(ctx context.Context, rels []uint32) (map[uint32][]tableRule, error) {
	out := make(map[uint32][]tableRule)
	if len(rels) == 0 {
		return out, nil
	}
	rows, err := s.tx.Query(ctx, `SELECT r.ev_class, r.rulename::pg_catalog.text, r.ev_type::pg_catalog.text
		FROM pg_catalog.pg_rewrite AS r
		WHERE r.ev_class = ANY ($1::pg_catalog.oid[]) AND r.ev_type IN ('2', '3', '4') AND r.ev_enabled IN ('O', 'A')`, rels)
	if err != nil {
		return nil, fmt.Errorf("read the rules of the tables that the foreign keys reach: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var rel uint32
		var name, event string
		if err := rows.Scan(&rel, &name, &event); err != nil {
			return nil, fmt.Errorf("read the rules of the tables that the foreign keys reach: %w", err)
		}
		out[rel] = append(out[rel], tableRule{name: name, kind: ruleKinds[event]})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the rules of the tables that the foreign keys reach: %w", err)
	}
	return out, nil
}

// runTags names the events of event triggers that a run of kortopi raises,
// with the command tags of its DDL commands that raise each: it creates
// temporary tables, with CREATE TABLE and CREATE TABLE AS, and drops one with
// DROP TABLE, when a declared table has a column of a date or time type
// (checkRelativeTimes). The event login fires for each connection of the
// run, in PostgreSQL 17 and later, and takes no tags. ANALYZE, which the run
// sends too, raises no event.
var runTags = map[string][]string{
	"ddl_command_start": {"CREATE TABLE", "CREATE TABLE AS", "DROP TABLE"},
	"ddl_command_end":   {"CREATE TABLE", "CREATE TABLE AS", "DROP TABLE"},
	"sql_drop":          {"DROP TABLE"},
	"login":             nil,
}

// readEventTriggers reads the event triggers that a run can fire, sorted by
// name (eventTriggers).
func (s *Session) readEventTriggers(ctx context.Context) ([]plan.EventTrigger, error) {
	return eventTriggers(ctx, s.tx.Query, runTags)
}

// commandTags returns the events of runTags that the DDL command of kortopi
// with the command tag command raises, each with that tag alone: the events
// of the event triggers that the command can have fired.
func commandTags(command string) map[string][]string {
	out := make(map[string][]string)
	for event, raised := range runTags {
		if slices.Contains(raised, command) {
			out[event] = []string{command}
		}
	}
	return out
}

// eventTriggersSQL reads the event triggers that are enabled in a session
// whose session_replication_role is origin, evtenabled O or A, unless the
// setting event_triggers of the session is off, where none fires. An apply
// reads them after a failed pick too, outside its transaction, in the
// settings of the session, so the query qualifies every operator, as a read
// after a failure does (ADR-0055): an IN list compares with an operator =
// that the search path finds.
var eventTriggersSQL = `SELECT e.evtname::pg_catalog.text, e.evtevent::pg_catalog.text,
		COALESCE(e.evttags, '{}'::pg_catalog.text[])
	FROM pg_catalog.pg_event_trigger AS e
	WHERE (e.evtenabled` + op("=") + `'O' OR e.evtenabled` + op("=") + `'A')
		AND COALESCE(pg_catalog.current_setting('event_triggers', true), 'on')` + op("<>") + `'off'`

// eventTriggers reads through query the event triggers that can fire for
// tags, the command tags of the DDL commands of a run by event, sorted by
// name: those that eventTriggersSQL reads, whose event tags holds, without
// tags or with one of the tags of the event.
func eventTriggers(ctx context.Context, query func(context.Context, string, ...any) (pgx.Rows, error), tags map[string][]string) ([]plan.EventTrigger, error) {
	rows, err := query(ctx, eventTriggersSQL)
	if err != nil {
		return nil, fmt.Errorf("read the event triggers: %w", err)
	}
	defer rows.Close()
	var out []plan.EventTrigger
	for rows.Next() {
		var e plan.EventTrigger
		var evtTags []string
		if err := rows.Scan(&e.Name, &e.Event, &evtTags); err != nil {
			return nil, fmt.Errorf("read the event triggers: %w", err)
		}
		raised, ok := tags[e.Event]
		if ok && (len(evtTags) == 0 || slices.ContainsFunc(evtTags, func(tag string) bool {
			return slices.ContainsFunc(raised, func(r string) bool { return strings.EqualFold(r, tag) })
		})) {
			out = append(out, e)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the event triggers: %w", err)
	}
	slices.SortFunc(out, func(a, b plan.EventTrigger) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}
