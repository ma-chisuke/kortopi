//go:build integration

package postgres

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// regionsSchema holds orders partitioned by their region, whose partition of
// the region eu a declaration declares, in mode sync, without its row: the
// partition of the region us is another partition of its tree, which the
// deletions do not touch, and which the transaction does not write before
// the first deletion.
const regionsSchema = `
CREATE SCHEMA app;
CREATE SCHEMA archive;
CREATE TABLE app.orders (id integer, region text, PRIMARY KEY (id, region)) PARTITION BY LIST (region);
CREATE TABLE app.orders_eu PARTITION OF app.orders FOR VALUES IN ('eu');
CREATE TABLE app.orders_us PARTITION OF app.orders FOR VALUES IN ('us');
INSERT INTO app.orders VALUES (1, 'eu'), (2, 'us'), (3, 'us');
`

// plansSchema holds plans, declared in mode sync without the plan legacy,
// and orders that reference the plans, none of them legacy: the deletion of
// legacy reaches the orders through the foreign key, which the walk meets.
const plansSchema = `
CREATE SCHEMA app;
CREATE SCHEMA archive;
CREATE TABLE app.plans (code text PRIMARY KEY);
CREATE TABLE app.orders (id integer PRIMARY KEY, plan_code text REFERENCES app.plans (code));
INSERT INTO app.plans VALUES ('basic'), ('legacy');
INSERT INTO app.orders VALUES (1, 'basic');
`

// An apply that deletes stops before its commit when a relation that its
// deletions can reach, or a declared table, is gone from its transaction
// after them, has another name, schema, or partitioned table above it there
// than before the first deletion, has a partition that it did not have, or is
// locked in ACCESS EXCLUSIVE mode by the transaction, which did not hold that
// lock then (ADR-0063): a table of the walk, with rows to delete or the
// referencing table of a foreign key that the walk met, every relation of the
// trees of such tables, every table of allow_unplanned_changes with its
// partitions, whether or not the transaction had written them, and every
// declared table. A trigger of the deletions or a constraint trigger deferred
// to the commit does it, and the error says so, with the name before the
// first deletion and, for a rename or a move, the name after. The database is
// as it was after such a stop. A table that the deletions cannot reach may be
// renamed, a lock that a block of a trigger rolled back is gone with it, a
// lock in a weaker mode passes, and so do CREATE INDEX, ANALYZE, and GRANT. A
// table of allow_unplanned_changes keeps the rules of its counts, which a
// TRUNCATE or a REFRESH MATERIALIZED VIEW that leaves no counts below those
// of the first deletion passes. A partition pending detach beside a declared
// partition, or below a table of allow_unplanned_changes, which the check of
// ADR-0064 does not read, is a partition of its tree for the reads, which see
// it alike before the first deletion and after the deletions, so the apply
// commits; a trigger that finishes its detach with FINALIZE stops the apply
// as a detach does.
func TestApplyStopsOnRelationsThatTheDeletionsDropOrRename(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			// compared, declared, and counted say why the apply holds a
			// relation: for a table of the walk and its partitions, for a
			// declared table and its partitions, and for the other relations.
			const (
				compared = "whose schema decides what the deletions do"
				declared = "whose rows the apply compares with the declaration after the deletions"
				counted  = "whose counts the apply reads after the deletions"
			)
			dropped := func(table string) string {
				return "table " + table + ", " + compared + ", is gone from the transaction of the apply: " +
					"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger dropped it while the apply ran, so nothing was written: " +
					"find what drops table " + table + amongTail
			}
			gone := func(noun, table, why string) string {
				return noun + " " + table + ", " + why + ", is gone from the transaction of the apply: " +
					"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger dropped it while the apply ran, " +
					"so the apply cannot tell what the transaction did there, and nothing was written: " +
					"find what drops " + noun + " " + table + amongTail
			}
			goneCounts := func(noun, table string) string { return gone(noun, table, counted) }
			// detached is the error of a partition that a trigger detached.
			detached := func(why, table, parent string) string {
				return "table " + table + ", " + why + ", is no longer a partition of table " + parent + " in the transaction of the apply: " +
					"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger detached it while the apply ran, so nothing was written: " +
					"find what detaches table " + table + " from table " + parent + amongTail
			}
			// added is the error of a partition that a trigger attached or
			// created.
			added := func(table, parent string) string {
				return "table " + table + " is a partition of table " + parent + " in the transaction of the apply, which it was not before the first deletion: " +
					"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger attached it, or created it as a partition, while the apply ran, " +
					"so the commit would keep a partition of table " + parent + " that no plan showed, and nothing was written: " +
					"find what attaches table " + table + " to table " + parent + ", or creates it" + amongTail
			}
			// locked is the error of a table that a trigger locked in ACCESS
			// EXCLUSIVE mode.
			locked := func(why, table string) string {
				return "table " + table + ", " + why + ", is locked in ACCESS EXCLUSIVE mode by the transaction of the apply, which did not hold that lock before the first deletion: " +
					"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger took it while the apply ran, " +
					"as TRUNCATE, LOCK TABLE in its default mode, and many changes of the definition of a table do, " +
					"so the apply cannot tell what the transaction did to the table, and nothing was written: " +
					"find what truncates, changes, or locks table " + table + amongTail
			}
			// renamed is the error of a relation that a trigger renamed, moved,
			// or both: did says what the trigger did, and does what to look for.
			renamed := func(why, table, now, did, does string) string {
				return "table " + table + ", " + why + ", is named " + now + " in the transaction of the apply: " +
					"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger " + did + " while the apply ran, so nothing was written: " +
					"find what " + does + amongTail
			}
			// onTable runs body once after the deletion of the rows of table.
			onTable := func(table, body string) string {
				return `CREATE FUNCTION app.after_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN ` + body + ` RETURN NULL; END $$;
					CREATE TRIGGER after_delete AFTER DELETE ON ` + table + ` FOR EACH STATEMENT EXECUTE FUNCTION app.after_delete();`
			}
			regions := map[string]string{"app/orders_eu.csv": "id,region\n"}
			regionModes := map[declaration.TableName]config.Mode{tn("app", "orders_eu"): config.ModeSync}
			regionTables := []string{"app.orders_eu", "app.orders_us"}
			plans := map[string]string{"app/plans.csv": "code\nbasic\n"}
			// regionsTable is a table of regions, which plansRegions declares,
			// and which the deletions of the plans do not reach.
			regionsTable := `CREATE TABLE app.regions (code text PRIMARY KEY); INSERT INTO app.regions VALUES ('eu');`
			plansRegions := map[string]string{"app/plans.csv": "code\nbasic\n", "app/regions.csv": "code\neu\n"}
			// withColumns gives the orders columns that a trigger can drop or
			// change.
			withColumns := `ALTER TABLE app.orders ADD COLUMN note text, ADD COLUMN amount numeric NOT NULL DEFAULT 1;`
			planModes := map[declaration.TableName]config.Mode{tn("app", "plans"): config.ModeSync}
			// lohi holds orders partitioned by their ID, whose foreign key to
			// the plans, ON DELETE CASCADE, the walk meets on the partitioned
			// table: its partitions are in the comparison of the schema.
			lohi := `CREATE SCHEMA app;
				CREATE TABLE app.plans (code text PRIMARY KEY);
				CREATE TABLE app.orders (id integer PRIMARY KEY, plan_code text REFERENCES app.plans ON DELETE CASCADE) PARTITION BY RANGE (id);
				CREATE TABLE app.orders_lo PARTITION OF app.orders FOR VALUES FROM (MINVALUE) TO (100);
				CREATE TABLE app.orders_hi PARTITION OF app.orders FOR VALUES FROM (100) TO (MAXVALUE);
				INSERT INTO app.plans VALUES ('basic'), ('legacy');
				INSERT INTO app.orders VALUES (1, 'basic'), (2, 'legacy'), (200, 'basic');`
			lohiTables := []string{"app.plans", "app.orders_lo", "app.orders_hi"}
			for _, tt := range []struct {
				name   string
				schema string
				// setUp follows schema. pending, the partitioned table and a
				// partition of it, follows setUp: the partition is left pending
				// detach, as a DETACH PARTITION ... CONCURRENTLY that was
				// cancelled leaves it (ADR-0064).
				setUp     string
				pending   [2]string
				files     map[string]string
				modes     map[declaration.TableName]config.Mode
				unplanned []declaration.TableName
				maxDelete int
				// tables are the tables to dump before the apply and after it.
				tables []string
				// wantErr is the whole error; without it, the apply commits, and
				// rows are the rows of after then, or of tables.
				wantErr string
				after   []string
				rows    []string
			}{
				{
					name:   "a declared partition beside another, without a trigger",
					schema: regionsSchema, files: regions, modes: regionModes, tables: regionTables,
					rows: []string{"app.orders_us (2,us)", "app.orders_us (3,us)"},
				},
				{
					name:   "another partition of the tree of a declared partition, which a trigger drops",
					schema: regionsSchema, setUp: onTable("app.orders_eu", "DROP TABLE app.orders_us;"),
					files: regions, modes: regionModes, tables: regionTables,
					wantErr: goneCounts("table", "app.orders_us"),
				},
				{
					// The check of ADR-0064 reads the declared partition down, and
					// not the partition beside it. The reads of the set follow
					// pg_inherits, which still holds the partition, and see it
					// alike before the first deletion and after the deletions.
					name:   "another partition of the tree of a declared partition, pending detach, without a trigger",
					schema: regionsSchema, pending: [2]string{"app.orders", "app.orders_us"},
					files: regions, modes: regionModes, tables: regionTables,
					rows: []string{"app.orders_us (2,us)", "app.orders_us (3,us)"},
				},
				{
					// FINALIZE runs in the transaction, unlike CONCURRENTLY, and
					// removes the row of pg_inherits.
					name:   "another partition of the tree of a declared partition, pending detach, whose detach a trigger finalizes",
					schema: regionsSchema, setUp: onTable("app.orders_eu", "ALTER TABLE app.orders DETACH PARTITION app.orders_us FINALIZE;"),
					pending: [2]string{"app.orders", "app.orders_us"},
					files:   regions, modes: regionModes, tables: regionTables,
					wantErr: detached(counted, "app.orders_us", "app.orders"),
				},
				{
					// The limit counts the row of the plan alone, which it allows,
					// and the check stops the apply all the same.
					name:   "another partition of the tree of a declared partition, which a trigger drops, with a limit of 1",
					schema: regionsSchema, setUp: onTable("app.orders_eu", "DROP TABLE app.orders_us;"),
					files: regions, modes: regionModes, tables: regionTables, maxDelete: 1,
					wantErr: goneCounts("table", "app.orders_us"),
				},
				{
					name:   "another partition of the tree of a declared partition, which a constraint trigger deferred to the commit drops",
					schema: regionsSchema,
					setUp: `CREATE FUNCTION app.drop_us() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN DROP TABLE app.orders_us; RETURN NULL; END $$;
						CREATE CONSTRAINT TRIGGER drop_us AFTER DELETE ON app.orders_eu DEFERRABLE INITIALLY DEFERRED
							FOR EACH ROW EXECUTE FUNCTION app.drop_us();`,
					files: regions, modes: regionModes, tables: regionTables,
					wantErr: goneCounts("table", "app.orders_us"),
				},
				{
					// The insert of the apply defers the trigger, which runs after
					// the deletions, before the check.
					name:   "another partition of the tree of a declared partition, which a constraint trigger of the insert of the apply drops",
					schema: regionsSchema,
					setUp: `CREATE FUNCTION app.drop_us() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN DROP TABLE app.orders_us; RETURN NULL; END $$;
						CREATE CONSTRAINT TRIGGER drop_us AFTER INSERT ON app.orders_eu DEFERRABLE INITIALLY DEFERRED
							FOR EACH ROW EXECUTE FUNCTION app.drop_us();`,
					files: map[string]string{"app/orders_eu.csv": "id,region\n5,eu\n"}, modes: regionModes, tables: regionTables,
					wantErr: goneCounts("table", "app.orders_us"),
				},
				{
					name:   "another partition of the tree of a declared partition, which a trigger renames",
					schema: regionsSchema, setUp: onTable("app.orders_eu", "ALTER TABLE app.orders_us RENAME TO orders_us_old;"),
					files: regions, modes: regionModes, tables: regionTables,
					wantErr: renamed(counted, "app.orders_us", "app.orders_us_old", "renamed it", "renames table app.orders_us"),
				},
				{
					name:   "another partition of the tree of a declared partition, which a trigger moves to another schema",
					schema: regionsSchema, setUp: onTable("app.orders_eu", "ALTER TABLE app.orders_us SET SCHEMA archive;"),
					files: regions, modes: regionModes, tables: regionTables,
					wantErr: renamed(counted, "app.orders_us", "archive.orders_us", "moved it to another schema", "moves table app.orders_us to another schema"),
				},
				{
					name:   "the partitioned table above a declared partition, which a trigger renames",
					schema: regionsSchema, setUp: onTable("app.orders_eu", "ALTER TABLE app.orders RENAME TO orders_all;"),
					files: regions, modes: regionModes, tables: regionTables,
					wantErr: renamed(counted, "app.orders", "app.orders_all", "renamed it", "renames table app.orders"),
				},
				{
					// The detach locks the partitioned table too, but the partition
					// comes first.
					name:   "another partition of the tree of a declared partition, which a trigger detaches",
					schema: regionsSchema, setUp: onTable("app.orders_eu", "ALTER TABLE app.orders DETACH PARTITION app.orders_us;"),
					files: regions, modes: regionModes, tables: regionTables,
					wantErr: detached(counted, "app.orders_us", "app.orders"),
				},
				{
					// The counts of the deletions go to the partitioned table at
					// the top of a relation, which the detach changes, but the
					// detach comes first.
					name:   "the declared partition, which a constraint trigger deferred to the commit detaches",
					schema: regionsSchema,
					setUp: `CREATE FUNCTION app.detach_eu() RETURNS trigger LANGUAGE plpgsql AS $$
							BEGIN ALTER TABLE app.orders DETACH PARTITION app.orders_eu; RETURN NULL; END $$;
						CREATE CONSTRAINT TRIGGER detach_eu AFTER DELETE ON app.orders_eu DEFERRABLE INITIALLY DEFERRED
							FOR EACH ROW EXECUTE FUNCTION app.detach_eu();`,
					files: regions, modes: regionModes, tables: regionTables,
					wantErr: detached(compared, "app.orders_eu", "app.orders"),
				},
				{
					// The attach locks the table that it attaches, which is not in
					// the tree before, and not the partitioned table.
					name:   "a table with a row, which a trigger attaches to the tree of a declared partition",
					schema: regionsSchema,
					setUp: `CREATE TABLE app.orders_asia (id integer, region text, PRIMARY KEY (id, region)); INSERT INTO app.orders_asia VALUES (9, 'asia');` +
						onTable("app.orders_eu", "ALTER TABLE app.orders ATTACH PARTITION app.orders_asia FOR VALUES IN ('asia');"),
					files: regions, modes: regionModes, tables: append(slices.Clone(regionTables), "app.orders_asia"),
					wantErr: added("app.orders_asia", "app.orders"),
				},
				{
					// The creation locks the partitioned table too, but the
					// partition comes first.
					name:   "a partition that a trigger creates in the tree of a declared partition",
					schema: regionsSchema, setUp: onTable("app.orders_eu", "CREATE TABLE app.orders_asia PARTITION OF app.orders FOR VALUES IN ('asia');"),
					files: regions, modes: regionModes, tables: regionTables,
					wantErr: added("app.orders_asia", "app.orders"),
				},
				{
					name:   "another partition of the tree of a declared partition, which a trigger truncates",
					schema: regionsSchema, setUp: onTable("app.orders_eu", "TRUNCATE app.orders_us;"),
					files: regions, modes: regionModes, tables: regionTables,
					wantErr: locked(counted, "app.orders_us"),
				},
				{
					name:   "another partition of the tree of a declared partition, which a trigger locks",
					schema: regionsSchema, setUp: onTable("app.orders_eu", "LOCK TABLE app.orders_us;"),
					files: regions, modes: regionModes, tables: regionTables,
					wantErr: locked(counted, "app.orders_us"),
				},
				{
					// The block keeps the TRUNCATE, and the lock with it.
					name:   "another partition of the tree of a declared partition, which a block of a trigger truncates",
					schema: regionsSchema,
					setUp:  onTable("app.orders_eu", `BEGIN TRUNCATE app.orders_us; EXCEPTION WHEN raise_exception THEN NULL; END;`),
					files:  regions, modes: regionModes, tables: regionTables,
					wantErr: locked(counted, "app.orders_us"),
				},
				{
					// A block that rolls back gives up the locks that it took.
					name:   "another partition of the tree of a declared partition, which a block of a trigger truncates and rolls back",
					schema: regionsSchema,
					setUp:  onTable("app.orders_eu", `BEGIN TRUNCATE app.orders_us; RAISE EXCEPTION 'undo'; EXCEPTION WHEN raise_exception THEN NULL; END;`),
					files:  regions, modes: regionModes, tables: regionTables,
					rows: []string{"app.orders_us (2,us)", "app.orders_us (3,us)"},
				},
				{
					name:   "another partition of the tree of a declared partition, which a block of a trigger drops and rolls back",
					schema: regionsSchema,
					setUp:  onTable("app.orders_eu", `BEGIN DROP TABLE app.orders_us; RAISE EXCEPTION 'undo'; EXCEPTION WHEN raise_exception THEN NULL; END;`),
					files:  regions, modes: regionModes, tables: regionTables,
					rows: []string{"app.orders_us (2,us)", "app.orders_us (3,us)"},
				},
				{
					// None of these takes a lock in ACCESS EXCLUSIVE mode on the
					// partition, or changes its rows or its name: CREATE INDEX
					// takes that lock on the index alone.
					name:   "another partition of the tree of a declared partition, which a trigger locks in SHARE mode, indexes, analyzes, and grants",
					schema: regionsSchema,
					setUp: onTable("app.orders_eu", `LOCK TABLE app.orders_us IN SHARE MODE; CREATE INDEX ON app.orders_us (id);
						ANALYZE app.orders_us; GRANT SELECT ON app.orders_us TO PUBLIC;`),
					files: regions, modes: regionModes, tables: regionTables,
					rows: []string{"app.orders_us (2,us)", "app.orders_us (3,us)"},
				},
				{
					// A known limit: the trigger of the insert of the apply locked
					// the partition before the first deletion, so the lock of the
					// TRUNCATE is not new, and the counts of the partition, which
					// the transaction had not written, stay at zero.
					name:   "another partition of the tree of a declared partition, which a trigger truncates after a trigger of the insert locked it",
					schema: regionsSchema,
					setUp: `CREATE FUNCTION app.after_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN LOCK TABLE app.orders_us; RETURN NULL; END $$;
						CREATE TRIGGER after_insert AFTER INSERT ON app.orders_eu FOR EACH STATEMENT EXECUTE FUNCTION app.after_insert();` +
						onTable("app.orders_eu", "TRUNCATE app.orders_us;"),
					files: map[string]string{"app/orders_eu.csv": "id,region\n5,eu\n"}, modes: regionModes, tables: regionTables,
					rows: []string{"app.orders_eu (5,eu)"},
				},
				{
					// A known limit: the constraint trigger that the apply runs
					// before the check defers the constraints again, so the one
					// that its insertion fires runs at the commit, after the check,
					// and drops the partition there.
					name:   "another partition of the tree of a declared partition, which a constraint trigger drops at the commit",
					schema: regionsSchema,
					setUp: `CREATE TABLE app.queue (x integer);
						CREATE FUNCTION app.drop_us() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN DROP TABLE app.orders_us; RETURN NULL; END $$;
						CREATE CONSTRAINT TRIGGER drop_us AFTER INSERT ON app.queue DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION app.drop_us();
						CREATE FUNCTION app.defer() RETURNS trigger LANGUAGE plpgsql AS $$
							BEGIN SET CONSTRAINTS ALL DEFERRED; INSERT INTO app.queue VALUES (1); RETURN NULL; END $$;
						CREATE CONSTRAINT TRIGGER defer AFTER DELETE ON app.orders_eu DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION app.defer();`,
					files: regions, modes: regionModes, tables: regionTables,
					after: []string{"app.orders"},
				},
				{
					// The relations of a schema that is renamed keep their names,
					// in it.
					name:   "the schema of a declared partition, which a trigger renames",
					schema: regionsSchema, setUp: onTable("app.orders_eu", "ALTER SCHEMA app RENAME TO app2;"),
					files: regions, modes: regionModes, tables: regionTables,
					wantErr: "table app.orders, " + counted + ", is named app2.orders in the transaction of the apply: " +
						"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger renamed schema app to app2 while the apply ran, so nothing was written: " +
						"find what renames schema app" + amongTail,
				},
				{
					// The comparison of the schema compares the partitions of a
					// table of the walk, which the drop of the partition took away
					// from the snapshot of the apply.
					name:   "a partition of a table of the walk, which a trigger drops",
					schema: lohi, setUp: onTable("app.plans", "DROP TABLE app.orders_hi;"),
					files: plans, modes: planModes, tables: lohiTables,
					wantErr: dropped("app.orders_hi"),
				},
				{
					// The comparison of the schema, which comes after this check,
					// would name the detach as a change of another session.
					name:   "a partition of a table of the walk, which a trigger detaches",
					schema: lohi, setUp: onTable("app.plans", "ALTER TABLE app.orders DETACH PARTITION app.orders_hi;"),
					files: plans, modes: planModes, tables: lohiTables,
					wantErr: detached(compared, "app.orders_hi", "app.orders"),
				},
				{
					// The comparison of the schema, which comes after this check,
					// gives the same error for a table of the walk that the
					// transaction dropped, so this case holds the error alone; the
					// partition above, which the comparison would name as one that
					// another session attached, holds the check.
					name:   "a table of the walk, which a trigger drops",
					schema: plansSchema, setUp: onTable("app.plans", "DROP TABLE app.orders;"),
					files: plans, modes: planModes, tables: []string{"app.plans", "app.orders"},
					wantErr: dropped("app.orders"),
				},
				{
					name:   "a table of the walk, which a trigger truncates",
					schema: plansSchema, setUp: onTable("app.plans", "TRUNCATE app.orders;"),
					files: plans, modes: planModes, tables: []string{"app.plans", "app.orders"},
					wantErr: locked(compared, "app.orders"),
				},
				{
					name:   "a table of the walk, a column of which a trigger drops",
					schema: plansSchema, setUp: withColumns + onTable("app.plans", "ALTER TABLE app.orders DROP COLUMN note;"),
					files: plans, modes: planModes, tables: []string{"app.plans", "app.orders"},
					wantErr: locked(compared, "app.orders"),
				},
				{
					name:   "a table of the walk, the type of a column of which a trigger changes",
					schema: plansSchema, setUp: withColumns + onTable("app.plans", "ALTER TABLE app.orders ALTER COLUMN amount TYPE integer USING 0;"),
					files: plans, modes: planModes, tables: []string{"app.plans", "app.orders"},
					wantErr: locked(compared, "app.orders"),
				},
				{
					// CREATE TRIGGER takes no lock in ACCESS EXCLUSIVE mode. The
					// comparison of the schema (ADR-0048) finds the trigger, which
					// the second connection does not see, and names it as a change
					// of another session.
					name:   "a table of the walk, on which a trigger creates a trigger",
					schema: plansSchema, setUp: onTable("app.plans", "CREATE TRIGGER noop AFTER INSERT ON app.orders FOR EACH ROW EXECUTE FUNCTION app.after_delete();"),
					files: plans, modes: planModes, tables: []string{"app.plans", "app.orders"},
					wantErr: "the transaction of the apply changed the schema of the tables that the deletions reach: " + causes +
						`created trigger "noop" of table app.orders while the apply ran, so the deletions may have done other than the plan shows: ` +
						`the apply stops before its commit, and nothing was changed: find what creates trigger "noop" of table app.orders` + amongTail,
				},
				{
					name:   "a table of the walk, which a trigger renames",
					schema: plansSchema, setUp: onTable("app.plans", "ALTER TABLE app.orders RENAME TO orders_old;"),
					files: plans, modes: planModes, tables: []string{"app.plans", "app.orders"},
					wantErr: renamed(compared, "app.orders", "app.orders_old", "renamed it", "renames table app.orders"),
				},
				{
					name:   "a table of the walk, which a trigger moves to another schema",
					schema: plansSchema, setUp: onTable("app.plans", "ALTER TABLE app.orders SET SCHEMA archive;"),
					files: plans, modes: planModes, tables: []string{"app.plans", "app.orders"},
					wantErr: renamed(compared, "app.orders", "archive.orders", "moved it to another schema", "moves table app.orders to another schema"),
				},
				{
					name:   "a table of the walk, which a trigger renames and moves to another schema",
					schema: plansSchema, setUp: onTable("app.plans", "ALTER TABLE app.orders RENAME TO orders_old; ALTER TABLE app.orders_old SET SCHEMA archive;"),
					files: plans, modes: planModes, tables: []string{"app.plans", "app.orders"},
					wantErr: renamed(compared, "app.orders", "archive.orders_old", "renamed it and moved it to another schema",
						"renames table app.orders and moves it to another schema"),
				},
				{
					// The check before the commit would not find the table by its
					// name.
					name:   "the declared table, which a trigger of its deletion renames",
					schema: plansSchema, setUp: onTable("app.plans", "ALTER TABLE app.plans RENAME TO plans_old;"),
					files: plans, modes: planModes, tables: []string{"app.plans", "app.orders"},
					wantErr: renamed(compared, "app.plans", "app.plans_old", "renamed it", "renames table app.plans"),
				},
				{
					name:   "the declared table, which a trigger of its deletion moves to another schema",
					schema: plansSchema, setUp: onTable("app.plans", "ALTER TABLE app.plans SET SCHEMA archive;"),
					files: plans, modes: planModes, tables: []string{"app.plans", "app.orders"},
					wantErr: renamed(compared, "app.plans", "archive.plans", "moved it to another schema", "moves table app.plans to another schema"),
				},
				{
					name:   "a table of allow_unplanned_changes, which a trigger drops before the transaction writes it",
					schema: plansSchema, setUp: `CREATE TABLE app.log (what text); INSERT INTO app.log VALUES ('old');` + onTable("app.plans", "DROP TABLE app.log;"),
					files: plans, modes: planModes, unplanned: []declaration.TableName{tn("app", "log")}, tables: []string{"app.plans", "app.log"},
					wantErr: goneCounts("table", "app.log"),
				},
				{
					// The deletions do not reach the regions, which the comparison
					// before the commit reads by their name.
					name:   "a declared table that the deletions do not reach, which a trigger of the deletions renames",
					schema: plansSchema, setUp: regionsTable + onTable("app.plans", "ALTER TABLE app.regions RENAME TO regions_old;"),
					files: plansRegions, modes: planModes, tables: []string{"app.plans", "app.regions"},
					wantErr: renamed(declared, "app.regions", "app.regions_old", "renamed it", "renames table app.regions"),
				},
				{
					name:   "a declared table that the deletions do not reach, which a trigger of the deletions drops",
					schema: plansSchema, setUp: regionsTable + onTable("app.plans", "DROP TABLE app.regions;"),
					files: plansRegions, modes: planModes, tables: []string{"app.plans", "app.regions"},
					wantErr: gone("table", "app.regions", declared),
				},
				{
					name:   "a declared table that the deletions do not reach, which a trigger of the deletions truncates",
					schema: plansSchema, setUp: regionsTable + onTable("app.plans", "TRUNCATE app.regions;"),
					files: plansRegions, modes: planModes, tables: []string{"app.plans", "app.regions"},
					wantErr: locked(declared, "app.regions"),
				},
				{
					// A table that inherits from another is no partition of it:
					// what takes it out of the inheritance is no detach, and locks
					// it.
					name:   "a declared table that inherits from another, which a trigger of the deletions takes out of the inheritance",
					schema: plansSchema, setUp: `CREATE TABLE app.places (code text);
						CREATE TABLE app.regions (code text PRIMARY KEY) INHERITS (app.places); INSERT INTO app.regions VALUES ('eu');` +
						onTable("app.plans", "ALTER TABLE app.regions NO INHERIT app.places;"),
					files: plansRegions, modes: planModes, tables: []string{"app.plans", "app.regions"},
					wantErr: locked(declared, "app.regions"),
				},
				{
					// The setting keeps the rules of the counts (ADR-0053): a
					// TRUNCATE of a table that the transaction had not written
					// leaves no counts below those of the first deletion.
					name:   "a table of allow_unplanned_changes, which a trigger truncates before the transaction writes it",
					schema: plansSchema, setUp: `CREATE TABLE app.log (what text); INSERT INTO app.log VALUES ('old');` + onTable("app.plans", "TRUNCATE app.log;"),
					files: plans, modes: planModes, unplanned: []declaration.TableName{tn("app", "log")}, tables: []string{"app.plans", "app.log"},
					rows: []string{"app.plans (basic)"},
				},
				{
					// The refresh without CONCURRENTLY counts only insertions, from
					// zero, which the view had at the first deletion.
					name:   "a materialized view of allow_unplanned_changes, which a trigger refreshes without CONCURRENTLY",
					schema: plansSchema, setUp: `CREATE MATERIALIZED VIEW app.plan_list AS SELECT code FROM app.plans;` +
						onTable("app.plans", "REFRESH MATERIALIZED VIEW app.plan_list;"),
					files: plans, modes: planModes, unplanned: []declaration.TableName{tn("app", "plan_list")}, tables: []string{"app.plans", "app.plan_list"},
					rows: []string{"app.plans (basic)", "app.plan_list (basic)"},
				},
				{
					name:   "a table of allow_unplanned_changes, which a trigger renames",
					schema: plansSchema, setUp: `CREATE TABLE app.log (what text);` + onTable("app.plans", "ALTER TABLE app.log RENAME TO log_old;"),
					files: plans, modes: planModes, unplanned: []declaration.TableName{tn("app", "log")}, tables: []string{"app.plans", "app.log"},
					wantErr: renamed(counted, "app.log", "app.log_old", "renamed it", "renames table app.log"),
				},
				{
					name:   "a partition of a table of allow_unplanned_changes, which a trigger drops before the transaction writes it",
					schema: plansSchema, setUp: `CREATE TABLE app.plog (what text) PARTITION BY LIST (what);
						CREATE TABLE app.plog_a PARTITION OF app.plog DEFAULT; INSERT INTO app.plog VALUES ('old');` +
						onTable("app.plans", "DROP TABLE app.plog_a;"),
					files: plans, modes: planModes, unplanned: []declaration.TableName{tn("app", "plog")}, tables: []string{"app.plans", "app.plog"},
					wantErr: goneCounts("table", "app.plog_a"),
				},
				{
					// No check of ADR-0064 reads a table of the setting that is
					// neither declared nor of the walk.
					name:   "a partition of a table of allow_unplanned_changes, pending detach, without a trigger",
					schema: plansSchema, setUp: `CREATE TABLE app.plog (what text) PARTITION BY LIST (what);
						CREATE TABLE app.plog_a PARTITION OF app.plog FOR VALUES IN ('a'); CREATE TABLE app.plog_b PARTITION OF app.plog FOR VALUES IN ('b');
						INSERT INTO app.plog VALUES ('a'), ('b');`,
					pending: [2]string{"app.plog", "app.plog_b"},
					files:   plans, modes: planModes, unplanned: []declaration.TableName{tn("app", "plog")}, tables: []string{"app.plans", "app.plog_a", "app.plog_b"},
					rows: []string{"app.plans (basic)", "app.plog_a (a)", "app.plog_b (b)"},
				},
				{
					name:   "a materialized view of allow_unplanned_changes, which a trigger drops",
					schema: plansSchema, setUp: `CREATE MATERIALIZED VIEW app.plan_list AS SELECT code FROM app.plans;` +
						onTable("app.plans", "DROP MATERIALIZED VIEW app.plan_list;"),
					files: plans, modes: planModes, unplanned: []declaration.TableName{tn("app", "plan_list")}, tables: []string{"app.plans", "app.plan_list"},
					wantErr: goneCounts("materialized view", "app.plan_list"),
				},
				{
					// The deletions cannot reach the log, and the setting does not
					// name it.
					name:   "a table that the deletions cannot reach, which a trigger renames",
					schema: plansSchema, setUp: `CREATE TABLE app.log (what text);` + onTable("app.plans", "ALTER TABLE app.log RENAME TO log_old;"),
					files: plans, modes: planModes, tables: []string{"app.plans", "app.orders"},
					after: []string{"app.plans", "app.orders", "app.log_old"},
					rows:  []string{"app.plans (basic)", "app.orders (1,basic)"},
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, tt.schema+tt.setUp)
					if tt.pending[0] != "" {
						db.LeaveDetachPending(t, tt.pending[0], tt.pending[1])
					}
					dir := writeFiles(t, tt.files)
					decl, err := declaration.Load(dir, Parser{})
					if err != nil {
						t.Fatal(err)
					}
					modes := make(map[declaration.TableName]config.Table)
					for name, mode := range tt.modes {
						modes[name] = config.Table{Mode: mode}
					}
					before := dump(t, db, tt.tables...)
					r, err := applyWith(t, db, decl, config.New(modes, tt.unplanned...),
						apply.Options{AllowDelete: true, MaxDelete: cmp.Or(tt.maxDelete, apply.DefaultMaxDelete)})
					if tt.wantErr != "" {
						want := strings.ReplaceAll(tt.wantErr, "{settings}", filepath.Join(dir, config.FileName))
						if err == nil || err.Error() != want {
							t.Errorf("apply: %v\nwant %s", err, want)
						}
						if got := dump(t, db, tt.tables...); !slices.Equal(got, before) {
							t.Errorf("rows after the failed apply: %v, want %v", got, before)
						}
						return
					}
					if err != nil {
						t.Fatalf("apply: %v", err)
					}
					if r.Deleted != 1 {
						t.Errorf("apply: %d deleted, want 1", r.Deleted)
					}
					after := tt.after
					if after == nil {
						after = tt.tables
					}
					if got, want := slices.Sorted(slices.Values(dump(t, db, after...))), slices.Sorted(slices.Values(tt.rows)); !slices.Equal(got, want) {
						t.Errorf("rows after the apply: %v, want %v", got, want)
					}
				})
			}
		})
	}
}

// An apply tells what its transaction did to a relation that its deletions
// can reach from what another session did to it after the snapshot
// (ADR-0063). A trigger of the deletion waits for the advisory lock 4242,
// which the test holds, while another session changes a partition beside the
// declared one, or the schema, and commits. The trigger then drops the
// partition, whose row the other session replaced, so that the snapshot
// still shows it; renames it, or the schema, which leaves the version of the
// snapshot beside that of the transaction; or replaces the row of a partition
// or of a schema that the other session renamed, by a GRANT, or by a
// TRUNCATE. The transaction cannot rename without a lock in ACCESS EXCLUSIVE
// mode, and a name that differs without it is one of the other session.
//
// Another session can also create a schema, or a partitioned table, whose
// row the snapshot of the apply does not show, and the transaction then
// writes a row that points to it: a trigger moves a relation of the set into
// the schema, attaches a table of the schema to a tree of the set, or
// attaches a table of the setting to the partitioned table. The reads keep
// such a relation, named as the system cache names it, and the error says
// what the trigger did. So does a trigger of the insert of the apply that
// moves a partition into such a schema before the first deletion: the first
// read keeps it there, and a trigger of the deletion that drops it stops the
// apply.
//
// Nothing was written: the rows are those of before, through the partitioned
// table.
func TestApplyTellsItsTransactionFromAnotherSessionOnTheRelationsThatTheDeletionsReach(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			const (
				counted = "whose counts the apply reads after the deletions"
				again   = "run the apply again, and make schema changes before an apply, not while it runs; if it stops again, "
				other   = "another session changed the schema while the apply ran: "
				end     = " after the apply began, which the plan does not show: the apply stops before its commit, and nothing was changed: " +
					"run the apply again, and make schema changes before an apply, not while it runs"
			)
			unclear := "table app.orders_us, " + counted + ", is named app.orders_us_x in the transaction of the apply, which holds a lock in ACCESS EXCLUSIVE mode on it, " +
				"and another session changed the table after the apply began, so the apply cannot tell whether the other session renamed it, " +
				"or a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger did, and nothing was written: " + again +
				"find what renames table app.orders_us" + amongTail
			for _, tt := range []struct {
				name string
				// setUp follows regionsSchema. trigger runs after the deletion of
				// the declared partition, once the test let it go, but where
				// onInsert is set: the apply then inserts a row into the declared
				// partition, and a trigger of the insert waits for the test, then
				// runs onInsert, before the first deletion. concurrent runs in
				// another session while the trigger waits.
				setUp, onInsert, trigger, concurrent string
				unplanned                            []declaration.TableName
				// orders is the partitioned table after the apply, and tables
				// are other tables to dump before the apply and after it.
				orders  string
				tables  []string
				wantErr string
			}{
				{
					name:    "a partition that a trigger drops after another session granted on it",
					trigger: "DROP TABLE app.orders_us;", concurrent: "GRANT SELECT ON app.orders_us TO PUBLIC", orders: "app.orders",
					wantErr: "table app.orders_us, " + counted + ", is gone from the transaction of the apply: " +
						"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger dropped it while the apply ran, " +
						"so the apply cannot tell what the transaction did there, and nothing was written: " +
						"find what drops table app.orders_us" + amongTail,
				},
				{
					name:    "a partition that a trigger renames after another session granted on it",
					trigger: "ALTER TABLE app.orders_us RENAME TO orders_us_x;", concurrent: "GRANT SELECT ON app.orders_us TO PUBLIC", orders: "app.orders",
					wantErr: unclear,
				},
				{
					name:    "a partition that another session renamed, which a trigger truncates",
					trigger: "TRUNCATE app.orders_us_x;", concurrent: "ALTER TABLE app.orders_us RENAME TO orders_us_x", orders: "app.orders",
					wantErr: unclear,
				},
				{
					name:    "a partition that another session renamed, on which a trigger grants",
					trigger: "GRANT SELECT ON ALL TABLES IN SCHEMA app TO PUBLIC;", concurrent: "ALTER TABLE app.orders_us RENAME TO orders_us_x", orders: "app.orders",
					wantErr: other + "it renamed table app.orders_us to app.orders_us_x" + end,
				},
				{
					name: "a schema that another session renamed, on which a trigger grants",
					// The session of the apply learns the new name of the schema
					// when it looks up a table: a lookup of the schema alone
					// would not find it.
					trigger:    "PERFORM 1 FROM app2.orders_us LIMIT 1; GRANT USAGE ON SCHEMA app2 TO PUBLIC;",
					concurrent: "ALTER SCHEMA app RENAME TO app2", orders: "app2.orders",
					wantErr: other + "it renamed schema app to app2" + end,
				},
				{
					// The rename of a schema locks the schema, not its relations.
					name:    "a schema that a trigger renames after another session granted on it",
					trigger: "ALTER SCHEMA app RENAME TO app2;", concurrent: "GRANT USAGE ON SCHEMA app TO PUBLIC", orders: "app.orders",
					wantErr: "table app.orders, " + counted + ", is named app2.orders in the transaction of the apply, which holds a lock in ACCESS EXCLUSIVE mode on its schema, " +
						"and another session changed the schema after the apply began, so the apply cannot tell whether the other session renamed schema app to app2, " +
						"or a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger did, and nothing was written: " + again +
						"find what renames schema app" + amongTail,
				},
				{
					// The attach locks the table that it attaches, which is not in
					// the set, and writes its row in pg_class, which points to the
					// schema of the other session.
					name:       "a table with a row in a schema that another session created, which a trigger attaches to the tree of the declared partition",
					trigger:    "ALTER TABLE app.orders ATTACH PARTITION staging.orders_asia FOR VALUES IN ('asia');",
					concurrent: "CREATE SCHEMA staging; CREATE TABLE staging.orders_asia (id integer, region text, PRIMARY KEY (id, region)); INSERT INTO staging.orders_asia VALUES (9, 'asia')",
					orders:     "app.orders", tables: []string{"staging.orders_asia"},
					wantErr: "table staging.orders_asia is a partition of table app.orders in the transaction of the apply, which it was not before the first deletion: " +
						"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger attached it, or created it as a partition, while the apply ran, " +
						"so the commit would keep a partition of table app.orders that no plan showed, and nothing was written: " +
						"find what attaches table staging.orders_asia to table app.orders, or creates it" + amongTail,
				},
				{
					name:       "a partition that a trigger moves to a schema that another session created",
					trigger:    "ALTER TABLE app.orders_us SET SCHEMA newsch;",
					concurrent: "CREATE SCHEMA newsch", orders: "app.orders",
					wantErr: "table app.orders_us, " + counted + ", is named newsch.orders_us in the transaction of the apply: " +
						"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger moved it to another schema while the apply ran, so nothing was written: " +
						"find what moves table app.orders_us to another schema" + amongTail,
				},
				{
					// The move before the first deletion is a known limit, but the
					// first read sees the partition where the move left it.
					name:       "a partition that a trigger of the insert moves to a schema that another session created, and that a trigger of the deletion drops",
					onInsert:   "ALTER TABLE app.orders_us SET SCHEMA newsch;",
					trigger:    "DROP TABLE newsch.orders_us;",
					concurrent: "CREATE SCHEMA newsch", orders: "app.orders",
					wantErr: "table newsch.orders_us, " + counted + ", is gone from the transaction of the apply: " +
						"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger dropped it while the apply ran, " +
						"so the apply cannot tell what the transaction did there, and nothing was written: " +
						"find what drops table newsch.orders_us" + amongTail,
				},
				{
					// The partitioned table of the other session has a partition, so
					// the attach does not write its row, and the lock of the attach
					// does not stop the apply on a table of the setting.
					name:       "a table of allow_unplanned_changes, which a trigger attaches to a partitioned table that another session created",
					setUp:      "CREATE TABLE app.log (what text); INSERT INTO app.log VALUES ('old');",
					trigger:    "ALTER TABLE app.logs ATTACH PARTITION app.log FOR VALUES IN ('old');",
					concurrent: "CREATE TABLE app.logs (what text) PARTITION BY LIST (what); CREATE TABLE app.logs_new PARTITION OF app.logs FOR VALUES IN ('new')",
					unplanned:  []declaration.TableName{tn("app", "log")}, orders: "app.orders", tables: []string{"app.log"},
					wantErr: "table app.log, " + counted + ", is a partition of table app.logs in the transaction of the apply, which it was not before the first deletion: " +
						"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger attached it while the apply ran, so nothing was written: " +
						"find what attaches table app.log to table app.logs" + amongTail,
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					const wait = "PERFORM pg_advisory_xact_lock(4242); "
					onDelete, onInsert, rows := wait+tt.trigger, "", "id,region\n"
					if tt.onInsert != "" {
						onDelete, rows = tt.trigger, "id,region\n5,eu\n"
						onInsert = `CREATE FUNCTION app.after_insert() RETURNS trigger LANGUAGE plpgsql AS $$
							BEGIN ` + wait + tt.onInsert + ` RETURN NULL; END $$;
							CREATE TRIGGER after_insert AFTER INSERT ON app.orders_eu FOR EACH STATEMENT EXECUTE FUNCTION app.after_insert();`
					}
					db.Exec(t, regionsSchema+tt.setUp+`CREATE FUNCTION app.after_delete() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN `+onDelete+` RETURN NULL; END $$;
						CREATE TRIGGER after_delete AFTER DELETE ON app.orders_eu FOR EACH STATEMENT EXECUTE FUNCTION app.after_delete();`+onInsert)
					dir := writeFiles(t, map[string]string{"app/orders_eu.csv": rows})
					decl, err := declaration.Load(dir, Parser{})
					if err != nil {
						t.Fatal(err)
					}
					settings := config.New(map[declaration.TableName]config.Table{tn("app", "orders_eu"): {Mode: config.ModeSync}}, tt.unplanned...)
					lock := holder(t, db, "SELECT pg_advisory_xact_lock(4242)")
					applied := make(chan error, 1)
					go func() {
						s, err := ConnectConfig(t.Context(), db.Config, Options{Dir: dir, Apply: true})
						if err != nil {
							applied <- err
							return
						}
						_, err = apply.Run(t.Context(), decl, settings, s, apply.Options{AllowDelete: true, MaxDelete: apply.DefaultMaxDelete})
						if cerr := s.Close(context.Background()); err == nil {
							err = cerr
						}
						applied <- err
					}()
					waitForBackend(t, db, "wait_event = 'advisory'")
					db.Exec(t, "SET lock_timeout = '30s'; "+tt.concurrent)
					before := dump(t, db, tt.tables...)
					if err := lock.Rollback(t.Context()); err != nil {
						t.Fatal(err)
					}
					select {
					case err := <-applied:
						if err == nil || err.Error() != tt.wantErr {
							t.Errorf("apply: %v\nwant %s", err, tt.wantErr)
						}
					case <-time.After(2 * time.Minute):
						t.Fatal("the apply did not end")
					}
					want := [][]string{{"1", "eu"}, {"2", "us"}, {"3", "us"}}
					if got := db.Query(t, "SELECT id, region FROM "+tt.orders+" ORDER BY id"); !slices.EqualFunc(got, want, slices.Equal) {
						t.Errorf("rows after the failed apply: %v, want %v", got, want)
					}
					if got := dump(t, db, tt.tables...); !slices.Equal(got, before) {
						t.Errorf("rows after the failed apply: %v, want %v", got, before)
					}
				})
			}
		})
	}
}

// A declared table with rows to delete that a trigger of an earlier deletion
// of the apply renames, moves to another schema, or drops, or whose schema it
// renames, stops the apply where it picks the rows of the table by its name,
// with the error of the check of ADR-0063, which reads the table again
// before the pick in the same round trip, rather than the bare error of
// PostgreSQL, such as relation "app.a" does not exist (ADR-0082). Nothing was
// written.
func TestApplyNamesWhatAnEarlierDeletionDidToADeclaredTable(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			const compared = "whose schema decides what the deletions do"
			for _, tt := range []struct {
				name, trigger string
				// setUp follows the tables and the trigger.
				setUp string
				// tables are the tables to dump after the failed apply, which
				// holds the rows of app.a and app.b before it.
				tables  []string
				wantErr string
			}{
				{
					name: "a declared table that a trigger renames", trigger: "ALTER TABLE app.a RENAME TO a_old;", tables: []string{"app.a", "app.b"},
					wantErr: "table app.a, " + compared + ", is named app.a_old in the transaction of the apply: " + causes +
						"renamed it while the apply ran, so nothing was written: find what renames table app.a" + amongTail,
				},
				{
					name: "a declared table that a trigger moves to another schema", trigger: "ALTER TABLE app.a SET SCHEMA archive;", tables: []string{"app.a", "app.b"},
					wantErr: "table app.a, " + compared + ", is named archive.a in the transaction of the apply: " + causes +
						"moved it to another schema while the apply ran, so nothing was written: find what moves table app.a to another schema" + amongTail,
				},
				{
					name: "a declared table that a trigger drops", trigger: "DROP TABLE app.a;", tables: []string{"app.a", "app.b"},
					wantErr: "table app.a, " + compared + ", is gone from the transaction of the apply: " + causes +
						"dropped it while the apply ran, so nothing was written: find what drops table app.a" + amongTail,
				},
				{
					name: "a declared table whose schema a trigger renames", trigger: "ALTER SCHEMA app RENAME TO app2;", tables: []string{"app.a", "app.b"},
					wantErr: "table app.a, " + compared + ", is named app2.a in the transaction of the apply: " + causes +
						"renamed schema app to app2 while the apply ran, so nothing was written: find what renames schema app" + amongTail,
				},
				{
					// The pick of app.a finds no relation for another cause, an
					// event trigger that reads a table that does not exist: the
					// lock alone does not explain it, so the error of the pick
					// stays.
					name: "a declared table that a trigger locks, whose pick finds no other relation", trigger: "LOCK TABLE app.a;",
					setUp: `CREATE FUNCTION public.read_gone() RETURNS event_trigger LANGUAGE plpgsql AS $e$
						BEGIN IF current_query() LIKE '%FROM ONLY "app"."a" AS s WHERE NOT EXISTS%' THEN PERFORM FROM public.gone; END IF; END $e$;
						CREATE EVENT TRIGGER read_gone ON ddl_command_end WHEN TAG IN ('CREATE TABLE AS') EXECUTE FUNCTION public.read_gone();`,
					tables: []string{"app.a", "app.b"},
					wantErr: `pick the rows to delete from table app.a: relation "public.gone" does not exist` +
						eventTriggersHintOf("CREATE TABLE AS", "read_gone (ddl_command_end)"),
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, `CREATE SCHEMA app; CREATE SCHEMA archive;
						CREATE TABLE app.a (id integer PRIMARY KEY);
						CREATE TABLE app.b (id integer PRIMARY KEY);
						INSERT INTO app.a VALUES (1), (2);
						INSERT INTO app.b VALUES (1), (2);
						CREATE FUNCTION app.change_a() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN `+tt.trigger+` RETURN NULL; END $$;
						CREATE TRIGGER b_change_a AFTER DELETE ON app.b FOR EACH STATEMENT EXECUTE FUNCTION app.change_a();`+tt.setUp)
					dir := writeFiles(t, map[string]string{"app/a.csv": "id\n1\n", "app/b.csv": "id\n1\n"})
					decl, err := declaration.Load(dir, Parser{})
					if err != nil {
						t.Fatal(err)
					}
					before := dump(t, db, tt.tables...)
					settings := config.New(map[declaration.TableName]config.Table{
						tn("app", "a"): {Mode: config.ModeSync}, tn("app", "b"): {Mode: config.ModeSync},
					})
					_, err = applyWith(t, db, decl, settings, apply.Options{AllowDelete: true, MaxDelete: apply.DefaultMaxDelete})
					if err == nil || err.Error() != tt.wantErr {
						t.Errorf("apply: %v\nwant %s", err, tt.wantErr)
					}
					if got := dump(t, db, tt.tables...); !slices.Equal(got, before) {
						t.Errorf("rows after the failed apply: %v, want %v", got, before)
					}
				})
			}
		})
	}
}

// An event trigger on DDL commands that the temporary table of a deletion
// fires, and that locks another partition of the tree of a declared
// partition, stops the apply with the error of the lock, which names the
// event triggers among what can take it (ADR-0082). It has a database of its
// own, since an event trigger fires for every session of its database.
func TestApplyNamesTheEventTriggersAmongTheCausesOfALock(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, regionsSchema+`CREATE FUNCTION app.lock_us_on_ddl() RETURNS event_trigger LANGUAGE plpgsql AS $$
				BEGIN IF current_query() LIKE '%FROM ONLY%' THEN LOCK TABLE app.orders_us; END IF; END $$;
				CREATE EVENT TRIGGER lock_us_on_ddl ON ddl_command_end WHEN TAG IN ('CREATE TABLE AS') EXECUTE FUNCTION app.lock_us_on_ddl();`)
			dir := writeFiles(t, map[string]string{"app/orders_eu.csv": "id,region\n"})
			decl, err := declaration.Load(dir, Parser{})
			if err != nil {
				t.Fatal(err)
			}
			tables := []string{"app.orders_eu", "app.orders_us"}
			before := dump(t, db, tables...)
			settings := config.New(map[declaration.TableName]config.Table{tn("app", "orders_eu"): {Mode: config.ModeSync}})
			_, err = applyWith(t, db, decl, settings, apply.Options{AllowDelete: true, MaxDelete: apply.DefaultMaxDelete})
			want := "table app.orders_us, whose counts the apply reads after the deletions, is locked in ACCESS EXCLUSIVE mode by the transaction of the apply, " +
				"which did not hold that lock before the first deletion: " + causes + "took it while the apply ran, " +
				"as TRUNCATE, LOCK TABLE in its default mode, and many changes of the definition of a table do, " +
				"so the apply cannot tell what the transaction did to the table, and nothing was written: " +
				"find what truncates, changes, or locks table app.orders_us" + amongTail
			if err == nil || err.Error() != want {
				t.Errorf("apply: %v\nwant %s", err, want)
			}
			if got := dump(t, db, tables...); !slices.Equal(got, before) {
				t.Errorf("rows after the failed apply: %v, want %v", got, before)
			}
		})
	}
}
