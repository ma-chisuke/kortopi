package postgres

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// causes are what can change the schema in the transaction of an apply, in
// its errors (byTransaction).
const causes = "a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger "

// amongTail ends the advice of the errors of what the transaction of an
// apply did (findWhat).
const amongTail = ", among the triggers, the rules, and the constraint triggers of that table and of others, " +
	"and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it"

// reachableChange names, by rank and then by name, a relation that the
// transaction dropped, the highest of its tree that is gone; one that it
// renamed, moved, detached, or attached, or whose schema it renamed; a
// partition that it attached or created; one that it locked in ACCESS
// EXCLUSIVE mode, but one of the setting; then a name that it or another
// session changed; then one that another session changed. It says why the
// apply holds the relation, and what the transaction or the other session
// did.
func TestReachableChange(t *testing.T) {
	name := func(schema, table string) declaration.TableName {
		return declaration.TableName{Schema: schema, Name: table}
	}
	const app, archive = 100, 101
	orders := reachableRelation{oid: 10, name: name("app", "orders"), namespace: app, compared: true}
	ordersLo := reachableRelation{oid: 11, name: name("app", "a_orders_lo"), namespace: app, parent: 10, parentName: orders.name, compared: true}
	codes := reachableRelation{oid: 20, name: name("app", "codes"), namespace: app}
	codesB := reachableRelation{oid: 21, name: name("app", "codes_b"), namespace: app, parent: 20, parentName: codes.name}
	list := reachableRelation{oid: 30, name: name("app", "plan_list"), namespace: app, view: true, setting: true}
	regions := reachableRelation{oid: 40, name: name("app", "regions"), namespace: app, declared: true}
	all := []reachableRelation{orders, ordersLo, codes, codesB, list, regions}
	// change gives the relations as the first read saw them, but where a
	// function of a test changes them.
	type change func(map[uint32]reachableNow)
	seen := func(changes ...change) map[uint32]reachableNow {
		now := make(map[uint32]reachableNow)
		for _, r := range all {
			now[r.oid] = reachableNow{present: true, kept: true, exists: true, name: r.name, namespace: r.namespace,
				namespaceKept: true, parentKept: true, parent: r.parent, parentName: r.parentName}
		}
		for _, c := range changes {
			c(now)
		}
		return now
	}
	edit := func(oid uint32, f func(*reachableNow)) change {
		return func(now map[uint32]reachableNow) {
			n := now[oid]
			f(&n)
			now[oid] = n
		}
	}
	dropped := func(oid uint32) change { return edit(oid, func(n *reachableNow) { *n = reachableNow{} }) }
	// renamedTo gives the relation the name to, in the schema of the OID
	// namespace, in a version of its row that the transaction wrote, or, when
	// kept, beside the version of the first read.
	renamedTo := func(oid uint32, to declaration.TableName, namespace uint32, kept bool) change {
		return edit(oid, func(n *reachableNow) { n.name, n.namespace, n.kept = to, namespace, kept })
	}
	locks := func(relations ...uint32) exclusiveLocks {
		l := exclusiveLocks{relations: make(map[uint32]bool), schemas: make(map[uint32]bool)}
		for _, oid := range relations {
			l.relations[oid] = true
		}
		return l
	}
	none := locks()
	errObject := errors.New("an object of the schema")
	const (
		compared = "whose schema decides what the deletions do"
		counted  = "whose counts the apply reads after the deletions"
		declared = "whose rows the apply compares with the declaration after the deletions"
		find     = "find what "
		again    = "run the apply again, and make schema changes before an apply, not while it runs; if it stops again, "
		other    = "another session changed the schema while the apply ran: "
		otherEnd = " after the apply began, which the plan does not show: the apply stops before its commit, and nothing was changed: " +
			"run the apply again, and make schema changes before an apply, not while it runs"
	)
	gone := func(noun, table, why string) string {
		return noun + " " + table + ", " + why + ", is gone from the transaction of the apply: " + causes + "dropped it while the apply ran, " +
			"so the apply cannot tell what the transaction did there, and nothing was written: " + find + "drops " + noun + " " + table + amongTail
	}
	locked := func(table, why string) string {
		return "table " + table + ", " + why + ", is locked in ACCESS EXCLUSIVE mode by the transaction of the apply, which did not hold that lock before the first deletion: " +
			causes + "took it while the apply ran, as TRUNCATE, LOCK TABLE in its default mode, and many changes of the definition of a table do, " +
			"so the apply cannot tell what the transaction did to the table, and nothing was written: " +
			find + "truncates, changes, or locks table " + table + amongTail
	}
	for _, tt := range []struct {
		name            string
		now             map[uint32]reachableNow
		added           []addedPartition
		baseline, locks exclusiveLocks
		// objects are what the transaction changed of the schema of the
		// tables, which transactionFindings gives with their ranks.
		objects []reachableFinding
		want    string
	}{
		{name: "nothing changed", now: seen(), baseline: none, locks: none},
		{
			// The version of the first read is gone, the name is the same: a
			// GRANT, or a TRUNCATE of a relation of the setting.
			name: "a row that the transaction replaced, and a lock of a table of the setting", now: seen(edit(30, func(n *reachableNow) { n.kept = false })),
			baseline: none, locks: locks(30),
		},
		{
			name: "a lock that the transaction held before the first deletion", now: seen(),
			baseline: locks(20), locks: locks(20),
		},
		{
			// The partition sorts first, but went with its partitioned table.
			name: "a partitioned table of the walk and its partition gone", now: seen(dropped(10), dropped(11)),
			baseline: none, locks: locks(10, 11),
			want: "table app.orders, " + compared + ", is gone from the transaction of the apply: " + causes +
				"dropped it while the apply ran, so nothing was written: " + find + "drops table app.orders" + amongTail,
		},
		{
			// Another session replaced the row of the partition, so the version
			// of the snapshot stays; the system cache does not find it, and the
			// transaction holds the lock of its drop.
			name: "a partition gone, whose row another session replaced", now: seen(edit(21, func(n *reachableNow) { n.exists = false })),
			baseline: none, locks: locks(20, 21),
			want: gone("table", "app.codes_b", counted),
		},
		{
			// Without the lock, another session dropped it after the
			// snapshot, which this check leaves to the others.
			name: "a partition that the system cache does not find, without a lock", now: seen(edit(21, func(n *reachableNow) { n.exists = false })),
			baseline: none, locks: none,
		},
		{
			name: "a partition outside the walk gone, and a table of the walk renamed", now: seen(dropped(21), renamedTo(10, name("app", "a"), app, false)),
			baseline: none, locks: locks(10, 20, 21),
			want: gone("table", "app.codes_b", counted),
		},
		{name: "a materialized view gone", now: seen(dropped(30)), baseline: none, locks: locks(30), want: gone("materialized view", "app.plan_list", counted)},
		{name: "a declared table gone", now: seen(dropped(40)), baseline: none, locks: locks(40), want: gone("table", "app.regions", declared)},
		{
			name:     "two tables renamed",
			now:      seen(renamedTo(20, name("app", "codes_old"), app, false), renamedTo(10, name("app", "orders_old"), app, false)),
			baseline: none, locks: locks(10, 20),
			want: "table app.codes, " + counted + ", is named app.codes_old in the transaction of the apply: " + causes +
				"renamed it while the apply ran, so nothing was written: " + find + "renames table app.codes" + amongTail,
		},
		{
			name: "a table of the walk moved", now: seen(renamedTo(10, name("archive", "orders"), archive, false)),
			baseline: none, locks: locks(10),
			want: "table app.orders, " + compared + ", is named archive.orders in the transaction of the apply: " + causes +
				"moved it to another schema while the apply ran, so nothing was written: " + find + "moves table app.orders to another schema" + amongTail,
		},
		{
			name: "a materialized view renamed and moved", now: seen(renamedTo(30, name("archive", "plans"), archive, false)),
			baseline: none, locks: locks(30),
			want: "materialized view app.plan_list, " + counted + ", is named archive.plans in the transaction of the apply: " + causes +
				"renamed it and moved it to another schema while the apply ran, so nothing was written: " +
				find + "renames materialized view app.plan_list and moves it to another schema" + amongTail,
		},
		{
			// A lock that the transaction held before the first deletion does
			// not make the rename unclear: the version of the first read is
			// gone, so the transaction replaced it since.
			name: "a declared table renamed, with a lock from before the first deletion", now: seen(renamedTo(40, name("app", "regions_old"), app, false)),
			baseline: locks(40), locks: locks(40),
			want: "table app.regions, " + declared + ", is named app.regions_old in the transaction of the apply: " + causes +
				"renamed it while the apply ran, so nothing was written: " + find + "renames table app.regions" + amongTail,
		},
		{
			name: "a schema renamed", now: seen(func(now map[uint32]reachableNow) {
				for oid, n := range now {
					n.name.Schema, n.namespaceKept = "app2", false
					now[oid] = n
				}
			}),
			baseline: none, locks: exclusiveLocks{relations: map[uint32]bool{}, schemas: map[uint32]bool{app: true}},
			want: "table app.a_orders_lo, " + compared + ", is named app2.a_orders_lo in the transaction of the apply: " + causes +
				"renamed schema app to app2 while the apply ran, so nothing was written: " + find + "renames schema app" + amongTail,
		},
		{
			name: "a partition detached", now: seen(edit(21, func(n *reachableNow) { n.parentKept, n.parent, n.parentName = false, 0, declaration.TableName{} })),
			baseline: none, locks: locks(20, 21),
			want: "table app.codes_b, " + counted + ", is no longer a partition of table app.codes in the transaction of the apply: " + causes +
				"detached it while the apply ran, so nothing was written: " + find + "detaches table app.codes_b from table app.codes" + amongTail,
		},
		{
			name: "a partition detached and attached to another table", now: seen(edit(21, func(n *reachableNow) { n.parentKept, n.parent, n.parentName = false, 10, orders.name })),
			baseline: none, locks: locks(20, 21),
			want: "table app.codes_b, " + counted + ", is a partition of table app.orders in the transaction of the apply, and no longer of table app.codes: " + causes +
				"detached it and attached it to table app.orders while the apply ran, so nothing was written: " +
				find + "detaches table app.codes_b from table app.codes" + amongTail,
		},
		{
			name: "a table attached to another", now: seen(edit(40, func(n *reachableNow) { n.parent, n.parentName = 10, orders.name })),
			baseline: none, locks: locks(40),
			want: "table app.regions, " + declared + ", is a partition of table app.orders in the transaction of the apply, which it was not before the first deletion: " + causes +
				"attached it while the apply ran, so nothing was written: " + find + "attaches table app.regions to table app.orders" + amongTail,
		},
		{
			// The partitioned table is locked too, as CREATE TABLE ... PARTITION
			// OF locks it, but the partition comes first.
			name: "a partition added", now: seen(), added: []addedPartition{{name: name("app", "orders_new"), parent: 10}},
			baseline: none, locks: locks(10),
			want: "table app.orders_new is a partition of table app.orders in the transaction of the apply, which it was not before the first deletion: " + causes +
				"attached it, or created it as a partition, while the apply ran, so the commit would keep a partition of table app.orders that no plan showed, and nothing was written: " +
				find + "attaches table app.orders_new to table app.orders, or creates it" + amongTail,
		},
		{name: "a table of the walk locked", now: seen(), baseline: none, locks: locks(10, 11), want: locked("app.a_orders_lo", compared)},
		{
			// DROP TRIGGER takes the lock: the change of the object explains it.
			name: "a table locked, and an object of the schema that the transaction changed", now: seen(), baseline: none, locks: locks(10),
			objects: []reachableFinding{{rank: rankObject, name: name("app", "plans"), err: errObject}},
			want:    errObject.Error(),
		},
		{
			name: "a partition added, and an object of the schema that the transaction changed", now: seen(),
			added: []addedPartition{{name: name("app", "orders_new"), parent: 10}}, baseline: none, locks: none,
			objects: []reachableFinding{{rank: rankObject, name: name("app", "a"), err: errObject}},
			want: "table app.orders_new is a partition of table app.orders in the transaction of the apply, which it was not before the first deletion: " + causes +
				"attached it, or created it as a partition, while the apply ran, so the commit would keep a partition of table app.orders that no plan showed, and nothing was written: " +
				find + "attaches table app.orders_new to table app.orders, or creates it" + amongTail,
		},
		{
			name: "a table locked, and an object that the transaction and another session changed", now: seen(), baseline: none, locks: locks(40),
			objects: []reachableFinding{{rank: rankUnclear, name: name("app", "a"), err: errObject}},
			want:    locked("app.regions", declared),
		},
		{
			name: "an object that the transaction and another session changed, and a name of another session", now: seen(renamedTo(21, name("app", "codes_x"), app, true)),
			baseline: none, locks: none,
			objects: []reachableFinding{{rank: rankUnclear, name: name("app", "z"), err: errObject}},
			want:    errObject.Error(),
		},
		{name: "a declared table locked", now: seen(), baseline: locks(10), locks: locks(10, 40), want: locked("app.regions", declared)},
		{
			// The version of the first read is still there: another session
			// replaced it, and the transaction then replaced the version of the
			// other session. A lock comes first.
			name: "a table locked, and a name of another session", now: seen(renamedTo(20, name("app", "codes_x"), app, true)),
			baseline: none, locks: locks(40),
			want: locked("app.regions", declared),
		},
		{
			// The lock is new, and the error of the name names it.
			name: "a name of the transaction or of another session", now: seen(renamedTo(20, name("app", "codes_x"), app, true)),
			baseline: none, locks: locks(20),
			want: "table app.codes, " + counted + ", is named app.codes_x in the transaction of the apply, which holds a lock in ACCESS EXCLUSIVE mode on it, " +
				"and another session changed the table after the apply began, so the apply cannot tell whether the other session renamed it, " +
				"or a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger did, and nothing was written: " + again +
				find + "renames table app.codes" + amongTail,
		},
		{
			name: "a schema name of the transaction or of another session", now: seen(edit(40, func(n *reachableNow) { n.name.Schema = "app2" })),
			baseline: none, locks: exclusiveLocks{relations: map[uint32]bool{}, schemas: map[uint32]bool{app: true}},
			want: "table app.regions, " + declared + ", is named app2.regions in the transaction of the apply, which holds a lock in ACCESS EXCLUSIVE mode on its schema, " +
				"and another session changed the schema after the apply began, so the apply cannot tell whether the other session renamed schema app to app2, " +
				"or a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger did, and nothing was written: " + again +
				find + "renames schema app" + amongTail,
		},
		{
			name: "a name of another session", now: seen(renamedTo(21, name("app", "codes_x"), app, true)), baseline: none, locks: none,
			want: other + "it renamed table app.codes_b to app.codes_x" + otherEnd,
		},
		{
			name: "a move of another session", now: seen(renamedTo(21, name("archive", "codes_b"), archive, true)), baseline: none, locks: none,
			want: other + "it moved table app.codes_b to schema archive" + otherEnd,
		},
		{
			name: "a rename and a move of another session", now: seen(renamedTo(30, name("archive", "list"), archive, true)), baseline: none, locks: none,
			want: other + "it renamed materialized view app.plan_list and moved it to schema archive, as archive.list" + otherEnd,
		},
		{
			name: "a schema name of another session", now: seen(edit(40, func(n *reachableNow) { n.name.Schema = "app2" })), baseline: none, locks: none,
			want: other + "it renamed schema app to app2" + otherEnd,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := reachableChange(all, tt.now, tt.added, tt.baseline, tt.locks, tt.objects)
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("reachableChange() = %v, want nil", err)
			case tt.want != "" && (err == nil || err.Error() != tt.want):
				t.Errorf("reachableChange() = %v\nwant %s", err, tt.want)
			}
		})
	}
}

// A pick of the rows to delete of a declared table that finds no relation
// takes the error of the check of its relation only where the reads before
// the pick find that the name of the table finds no relation since: the
// relation dropped, renamed, or moved, or its schema renamed, by the
// transaction or by another session. A lock alone, or a partition detached
// or attached, leaves the name to the relation, so the pick keeps the error
// of PostgreSQL, which can come from another relation (ADR-0082).
func TestReachableExplain(t *testing.T) {
	t.Parallel()
	const app, parted = 100, 9
	name := func(schema, table string) declaration.TableName {
		return declaration.TableName{Schema: schema, Name: table}
	}
	a := reachableRelation{oid: 10, name: name("app", "a"), namespace: app, parent: parted, parentName: name("app", "parted"), declared: true}
	seen := func(f func(*reachableNow)) reachableNow {
		n := reachableNow{present: true, kept: true, exists: true, name: a.name, namespace: app, namespaceKept: true,
			parentKept: true, parent: a.parent, parentName: a.parentName}
		f(&n)
		return n
	}
	unchanged := func(*reachableNow) {}
	locks := func(relations ...uint32) exclusiveLocks {
		l := exclusiveLocks{relations: make(map[uint32]bool), schemas: make(map[uint32]bool)}
		for _, oid := range relations {
			l.relations[oid] = true
		}
		return l
	}
	missing := &pgconn.PgError{Code: undefinedTable, Message: `relation "app.a" does not exist`}
	const (
		declared = "whose rows the apply compares with the declaration after the deletions"
		otherEnd = " after the apply began, which the plan does not show: the apply stops before its commit, and nothing was changed: " +
			"run the apply again, and make schema changes before an apply, not while it runs"
	)
	for _, tt := range []struct {
		name string
		now  reachableNow
		// unread is true where the reads did not come back.
		unread bool
		locks  exclusiveLocks
		err    *pgconn.PgError
		want   string
	}{
		{
			name: "renamed", now: seen(func(n *reachableNow) { n.name, n.kept = name("app", "a_old"), false }), locks: locks(10), err: missing,
			want: "table app.a, " + declared + ", is named app.a_old in the transaction of the apply: " + causes +
				"renamed it while the apply ran, so nothing was written: find what renames table app.a" + amongTail,
		},
		{
			name: "dropped", now: seen(func(n *reachableNow) { *n = reachableNow{} }), locks: locks(10), err: missing,
			want: "table app.a, " + declared + ", is gone from the transaction of the apply: " + causes +
				"dropped it while the apply ran, so the apply cannot tell what the transaction did there, and nothing was written: find what drops table app.a" + amongTail,
		},
		{
			name: "its schema renamed", now: seen(func(n *reachableNow) { n.name.Schema, n.namespaceKept = "app2", false }),
			locks: exclusiveLocks{relations: map[uint32]bool{}, schemas: map[uint32]bool{app: true}}, err: missing,
			want: "table app.a, " + declared + ", is named app2.a in the transaction of the apply: " + causes +
				"renamed schema app to app2 while the apply ran, so nothing was written: find what renames schema app" + amongTail,
		},
		{
			// The partition detached comes first among the findings, but
			// leaves the name to the relation.
			name: "detached, and renamed by another session",
			now: seen(func(n *reachableNow) {
				n.parentKept, n.parent, n.parentName, n.name = false, 0, declaration.TableName{}, name("app", "a_x")
			}),
			locks: locks(), err: missing,
			want: "another session changed the schema while the apply ran: it renamed table app.a to app.a_x" + otherEnd,
		},
		{name: "a lock alone", now: seen(unchanged), locks: locks(10), err: missing},
		{
			name: "detached", now: seen(func(n *reachableNow) { n.parentKept, n.parent, n.parentName = false, 0, declaration.TableName{} }),
			locks: locks(parted, 10), err: missing,
		},
		{
			name: "attached to another table", now: seen(func(n *reachableNow) { n.parentKept, n.parent, n.parentName = false, 20, name("app", "other") }),
			locks: locks(parted, 10, 20), err: missing,
		},
		{name: "nothing", now: seen(unchanged), locks: locks(), err: missing},
		{
			name: "renamed, and another error", now: seen(func(n *reachableNow) { n.name, n.kept = name("app", "a_old"), false }), locks: locks(10),
			err: &pgconn.PgError{Code: "42501", Message: "permission denied for table ddl_log"},
		},
		{name: "renamed, and the reads did not come", now: seen(func(n *reachableNow) { n.name, n.kept = name("app", "a_old"), false }), unread: true, locks: locks(10), err: missing},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &reachableCheck{relation: a, now: tt.now, locks: tt.locks, read: !tt.unread, held: !tt.unread}
			err := c.explain(locks())(tt.err)
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("explain() = %v, want nil: the pick keeps its own error", err)
			case tt.want != "" && (err == nil || err.Error() != tt.want):
				t.Errorf("explain() = %v\nwant %s", err, tt.want)
			}
		})
	}
}
