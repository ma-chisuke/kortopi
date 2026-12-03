package postgres

import (
	"testing"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// reachableChange names a relation that is gone first, the highest of its
// tree that is gone, then a relation that has another name, each the first
// by its name before the first deletion, and says why the apply holds it and
// what the transaction did to it.
func TestReachableChange(t *testing.T) {
	name := func(schema, table string) declaration.TableName {
		return declaration.TableName{Schema: schema, Name: table}
	}
	orders := reachableRelation{oid: 10, name: name("app", "orders"), compared: true}
	ordersLo := reachableRelation{oid: 11, parent: 10, name: name("app", "a_orders_lo"), compared: true}
	codes := reachableRelation{oid: 20, name: name("app", "codes")}
	codesB := reachableRelation{oid: 21, parent: 20, name: name("app", "codes_b")}
	list := reachableRelation{oid: 30, name: name("app", "plan_list"), view: true}
	all := []reachableRelation{orders, ordersLo, codes, codesB, list}
	// kept returns the names of every relation but those of gone, and those
	// of renamed in place of theirs.
	kept := func(renamed map[uint32]declaration.TableName, gone ...uint32) map[uint32]declaration.TableName {
		now := make(map[uint32]declaration.TableName)
		for _, r := range all {
			now[r.oid] = r.name
		}
		for oid, n := range renamed {
			now[oid] = n
		}
		for _, oid := range gone {
			delete(now, oid)
		}
		return now
	}
	const tail = " while the apply ran, so nothing was written: find the trigger, the rule, or the constraint trigger that "
	for _, tt := range []struct {
		name string
		now  map[uint32]declaration.TableName
		want string
	}{
		{name: "nothing changed", now: kept(nil)},
		{
			// The partition sorts first, but went with its partitioned table.
			name: "a partitioned table of the walk and its partition gone", now: kept(nil, 10, 11),
			want: "table app.orders, whose schema decides what the deletions do, is gone from the transaction of the apply: " +
				"a trigger, a rule, or a constraint trigger deferred to the commit dropped it" + tail + "drops table app.orders, on that table or on another, and change it",
		},
		{
			name: "a partition outside the walk gone, and a table of the walk renamed", now: kept(map[uint32]declaration.TableName{10: name("app", "a")}, 21),
			want: "table app.codes_b, whose counts the apply reads after the deletions, is gone from the transaction of the apply: " +
				"a trigger, a rule, or a constraint trigger deferred to the commit dropped it while the apply ran, " +
				"so the apply cannot tell what the transaction did there, and nothing was written: " +
				"find the trigger, the rule, or the constraint trigger that drops table app.codes_b, on that table or on another, and change it",
		},
		{
			name: "a materialized view gone", now: kept(nil, 30),
			want: "materialized view app.plan_list, whose counts the apply reads after the deletions, is gone from the transaction of the apply: " +
				"a trigger, a rule, or a constraint trigger deferred to the commit dropped it while the apply ran, " +
				"so the apply cannot tell what the transaction did there, and nothing was written: " +
				"find the trigger, the rule, or the constraint trigger that drops materialized view app.plan_list, on that table or on another, and change it",
		},
		{
			name: "two tables renamed", now: kept(map[uint32]declaration.TableName{20: name("app", "codes_old"), 10: name("app", "orders_old")}),
			want: "table app.codes, whose counts the apply reads after the deletions, is named app.codes_old in the transaction of the apply: " +
				"a trigger, a rule, or a constraint trigger deferred to the commit renamed it" + tail + "renames table app.codes, on that table or on another, and change it",
		},
		{
			name: "a table of the walk moved", now: kept(map[uint32]declaration.TableName{10: name("archive", "orders")}),
			want: "table app.orders, whose schema decides what the deletions do, is named archive.orders in the transaction of the apply: " +
				"a trigger, a rule, or a constraint trigger deferred to the commit moved it to another schema" + tail +
				"moves table app.orders to another schema, on that table or on another, and change it",
		},
		{
			name: "a materialized view renamed and moved", now: kept(map[uint32]declaration.TableName{30: name("archive", "plans")}),
			want: "materialized view app.plan_list, whose counts the apply reads after the deletions, is named archive.plans in the transaction of the apply: " +
				"a trigger, a rule, or a constraint trigger deferred to the commit renamed it and moved it to another schema" + tail +
				"renames materialized view app.plan_list and moves it to another schema, on that table or on another, and change it",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := reachableChange(all, tt.now)
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("reachableChange() = %v, want nil", err)
			case tt.want != "" && (err == nil || err.Error() != tt.want):
				t.Errorf("reachableChange() = %v\nwant %s", err, tt.want)
			}
		})
	}
}
