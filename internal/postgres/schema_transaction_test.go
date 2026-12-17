package postgres

import (
	"testing"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// The comparison of two readings of the schema in the transaction of an
// apply, before its first write and after its deletions, names what the
// transaction did, as it did it, by the OIDs of the objects: the first
// change, which counts the others, in the order of the comparison with the
// newest catalogs; a table that it dropped, before them; and an object that
// it sees in two versions, which another session and the transaction both
// changed (ADR-0082).
func TestTransactionFindings(t *testing.T) {
	orders := declaration.TableName{Schema: "app", Name: "orders"}
	plans := declaration.TableName{Schema: "app", Name: "plans"}
	part := declaration.TableName{Schema: "app", Name: "orders_2"}
	trigger := func(oid uint32, name, def, enabled string) schemaObject {
		return schemaObject{kind: schemaTrigger, oid: oid, relid: 10, name: name, def: def, enabled: enabled, table: orders}
	}
	rule := func(oid uint32, name, enabled string) schemaObject {
		return schemaObject{kind: schemaRule, oid: oid, relid: 10, name: name, def: "r", enabled: enabled, table: orders}
	}
	key := func(oid uint32, name, def string) schemaObject {
		return schemaObject{kind: schemaForeignKey, oid: oid, relid: 10, other: 20, name: name, def: def, table: orders, otherTable: plans}
	}
	constraint := schemaObject{kind: schemaConstraint, oid: 60, relid: 10, name: "orders_code_key", def: "u", table: orders}
	partition := schemaObject{kind: schemaPartition, relid: 10, other: 12, def: "(f)", table: orders, otherTable: part}
	partTrigger := schemaObject{kind: schemaTrigger, oid: 71, relid: 12, name: "audit", def: "t", enabled: "O", derived: true, table: part}
	reading := func(tables []uint32, os ...schemaObject) schemaReading {
		r := schemaReading{tables: make(map[uint32]bool), names: map[uint32]declaration.TableName{10: orders, 12: part, 20: plans}, rows: os}
		for _, t := range tables {
			r.tables[t] = true
		}
		return r
	}
	one := []uint32{10, 20}
	two := []uint32{10, 12, 20}
	audit := trigger(50, "audit", "t", "O")
	made := func(did, does, more string) string {
		return "the transaction of the apply changed the schema of the tables that the deletions reach: " + causes + did + " while the apply ran" + more + ", " +
			"so the deletions may have done other than the plan shows: the apply stops before its commit, and nothing was changed: find what " + does + amongTail
	}
	for _, tt := range []struct {
		name          string
		before, after schemaReading
		rank          int
		want          string
	}{
		{name: "nothing changed", before: reading(one, audit, key(40, "orders_plan_fkey", "c")), after: reading(one, key(40, "orders_plan_fkey", "c"), audit)},
		{
			// Another session replaced the row, and the transaction wrote the
			// version that the snapshot sees: both are the same.
			name: "two versions alike", before: reading(one, audit), after: reading(one, audit, audit),
		},
		{
			name: "a trigger dropped", before: reading(one, audit), after: reading(one), rank: rankObject,
			want: made(`dropped trigger "audit" of table app.orders`, `drops trigger "audit" of table app.orders`, ""),
		},
		{
			name: "a trigger created", before: reading(one), after: reading(one, audit), rank: rankObject,
			want: made(`created trigger "audit" of table app.orders`, `creates trigger "audit" of table app.orders`, ""),
		},
		{
			// By name, it would be one dropped and one created.
			name: "a trigger renamed", before: reading(one, audit), after: reading(one, trigger(50, "audit_old", "t", "O")), rank: rankObject,
			want: made(`renamed trigger "audit" of table app.orders to "audit_old"`, `renames trigger "audit" of table app.orders`, ""),
		},
		{
			name: "a trigger renamed and disabled", before: reading(one, audit), after: reading(one, trigger(50, "audit_old", "t", "D")), rank: rankObject,
			want: made(`renamed trigger "audit" of table app.orders to "audit_old", and changed it`, `renames trigger "audit" of table app.orders, and changes it`, ""),
		},
		{
			name: "a trigger dropped and created again", before: reading(one, audit), after: reading(one, trigger(51, "audit", "t", "O")), rank: rankObject,
			want: made(`dropped trigger "audit" of table app.orders`, `drops trigger "audit" of table app.orders`, ", and made 1 more change to that schema"),
		},
		{
			// The counter of oids wrapped around between the two: the drop
			// still comes first.
			name: "a trigger dropped and created again with a lower oid", before: reading(one, audit), after: reading(one, trigger(49, "audit", "t", "O")), rank: rankObject,
			want: made(`dropped trigger "audit" of table app.orders`, `drops trigger "audit" of table app.orders`, ", and made 1 more change to that schema"),
		},
		{
			name: "a trigger disabled", before: reading(one, audit), after: reading(one, trigger(50, "audit", "t", "D")), rank: rankObject,
			want: made(`disabled trigger "audit" of table app.orders`, `disables trigger "audit" of table app.orders`, ""),
		},
		{
			name: "a disabled trigger enabled", before: reading(one, trigger(50, "audit", "t", "D")), after: reading(one, audit), rank: rankObject,
			want: made(`enabled trigger "audit" of table app.orders`, `enables trigger "audit" of table app.orders`, ""),
		},
		{
			name: "a trigger enabled on a replica", before: reading(one, audit), after: reading(one, trigger(50, "audit", "t", "R")), rank: rankObject,
			want: made(`enabled trigger "audit" of table app.orders for other values of session_replication_role`,
				`enables trigger "audit" of table app.orders for other values of session_replication_role`, ""),
		},
		{
			name: "a trigger changed", before: reading(one, audit), after: reading(one, trigger(50, "audit", "u", "O")), rank: rankObject,
			want: made(`changed trigger "audit" of table app.orders`, `changes trigger "audit" of table app.orders`, ""),
		},
		{
			name: "a trigger changed and disabled", before: reading(one, audit), after: reading(one, trigger(50, "audit", "u", "D")), rank: rankObject,
			want: made(`changed trigger "audit" of table app.orders, and disabled it`, `changes trigger "audit" of table app.orders, and disables it`, ""),
		},
		{
			name: "a rule disabled", before: reading(one, rule(55, "seen", "O")), after: reading(one, rule(55, "seen", "D")), rank: rankObject,
			want: made(`disabled rule "seen" of table app.orders`, `disables rule "seen" of table app.orders`, ""),
		},
		{
			name: "a foreign key added", before: reading(one), after: reading(one, key(40, "orders_plan_fkey", "c")), rank: rankObject,
			want: made(`added foreign key "orders_plan_fkey" of table app.orders, which references table app.plans,`,
				`adds foreign key "orders_plan_fkey" of table app.orders, which references table app.plans`, ""),
		},
		{
			name: "a foreign key dropped", before: reading(one, key(40, "orders_plan_fkey", "c")), after: reading(one), rank: rankObject,
			want: made(`dropped foreign key "orders_plan_fkey" of table app.orders, which references table app.plans,`,
				`drops foreign key "orders_plan_fkey" of table app.orders, which references table app.plans`, ""),
		},
		{
			name: "a foreign key renamed", before: reading(one, key(40, "orders_plan_fkey", "c")), after: reading(one, key(40, "orders_fkey", "c")), rank: rankObject,
			want: made(`renamed foreign key "orders_plan_fkey" of table app.orders, which references table app.plans, to "orders_fkey"`,
				`renames foreign key "orders_plan_fkey" of table app.orders, which references table app.plans`, ""),
		},
		{
			name: "the triggers of a foreign key disabled", before: reading(one, key(40, "orders_plan_fkey", "c O")), after: reading(one, key(40, "orders_plan_fkey", "c D")),
			rank: rankObject,
			want: made(`changed foreign key "orders_plan_fkey" of table app.orders, which references table app.plans, or enabled or disabled its triggers,`,
				`changes foreign key "orders_plan_fkey" of table app.orders, which references table app.plans, or enables or disables its triggers`, ""),
		},
		{
			name: "a deferrable unique key added", before: reading(one), after: reading(one, constraint), rank: rankObject,
			want: made(`added constraint "orders_code_key" of table app.orders`, `adds constraint "orders_code_key" of table app.orders`, ""),
		},
		{
			// The partition comes before the trigger that it brings.
			name: "a partition attached, with its trigger", before: reading(one), after: reading(two, partTrigger, partition), rank: rankObject,
			want: made("attached or created partition app.orders_2 of table app.orders", "attaches table app.orders_2 to table app.orders, or creates it",
				", and made 1 more change to that schema"),
		},
		{
			name: "a partition detached, with its trigger", before: reading(two, partition, partTrigger), after: reading(one), rank: rankObject,
			want: made("detached or dropped partition app.orders_2 of table app.orders", "detaches table app.orders_2 from table app.orders, or drops it",
				", and made 1 more change to that schema"),
		},
		{
			// A trigger on a partitioned table comes before its clones.
			name: "a trigger created with its clone", before: reading(two, partition), after: reading(two, partition, partTrigger, trigger(70, "audit", "t", "O")),
			rank: rankObject,
			want: made(`created trigger "audit" of table app.orders`, `creates trigger "audit" of table app.orders`, ", and made 1 more change to that schema"),
		},
		{
			name: "a table dropped, with its objects", before: reading(one, audit),
			after: schemaReading{tables: map[uint32]bool{10: true, 20: true}, names: map[uint32]declaration.TableName{20: plans}},
			rank:  rankGone,
			want: "table app.orders, whose schema decides what the deletions do, is gone from the transaction of the apply: " + causes +
				"dropped it while the apply ran, so nothing was written: find what drops table app.orders" + amongTail,
		},
		{
			name: "a trigger that another session and the transaction changed", before: reading(one, audit), after: reading(one, audit, trigger(50, "audit", "t", "A")),
			rank: rankUnclear,
			want: `another session changed trigger "audit" of table app.orders after the apply began, and ` + causes +
				"changed it again in the transaction of the apply, so the apply cannot tell what either did to it: " +
				"the apply stops before its commit, and nothing was changed: " +
				"run the apply again, and make schema changes before an apply, not while it runs; if it stops again, " +
				`find what changes trigger "audit" of table app.orders` + amongTail,
		},
		{
			name: "a foreign key that another session and the transaction changed", before: reading(one, key(40, "orders_plan_fkey", "c")),
			after: reading(one, key(40, "orders_plan_fkey", "c"), key(40, "orders_fkey", "c")), rank: rankUnclear,
			want: `another session changed foreign key "orders_plan_fkey" of table app.orders, which references table app.plans, after the apply began, and ` + causes +
				"changed it again in the transaction of the apply, so the apply cannot tell what either did to it: " +
				"the apply stops before its commit, and nothing was changed: " +
				"run the apply again, and make schema changes before an apply, not while it runs; if it stops again, " +
				`find what changes foreign key "orders_plan_fkey" of table app.orders, which references table app.plans` + amongTail,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			found := transactionFindings(tt.before, tt.after)
			if tt.want == "" {
				if len(found) > 0 {
					t.Errorf("transactionFindings() = %v, want none", found[0].err)
				}
				return
			}
			if len(found) == 0 {
				t.Fatalf("transactionFindings() found nothing, want %s", tt.want)
			}
			if f := found[0]; f.rank != tt.rank || f.err.Error() != tt.want {
				t.Errorf("transactionFindings() = rank %d, %v\nwant rank %d, %s", f.rank, f.err, tt.rank, tt.want)
			}
		})
	}
}
