//go:build integration

package postgres

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
// deletions can reach is gone from its transaction after them, or has
// another name or schema there than before the first deletion (ADR-0063): a
// table of the walk, with rows to delete or the referencing table of a
// foreign key that the walk met, every relation of the trees of such tables,
// and every table of allow_unplanned_changes with its partitions, whether
// or not the transaction had written them. A trigger of the deletions or a
// constraint trigger deferred to the commit does it, and the error says so,
// with the name before the first deletion and, for a rename or a move, the
// name after. The database is as it was after such a stop. A table that the
// deletions cannot reach may be renamed. A partition that a trigger detaches
// is still there, under its name, which this check does not see (Known
// limits): beside a declared partition, the apply commits, and below a table
// of the walk, the comparison of the schema names the detach as a change of
// another session.
func TestApplyStopsOnRelationsThatTheDeletionsDropOrRename(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			// compared and counted say why the apply holds a relation: for a
			// table of the walk and its partitions, and for the other
			// relations.
			const (
				compared = "whose schema decides what the deletions do"
				counted  = "whose counts the apply reads after the deletions"
			)
			dropped := func(table string) string {
				return "table " + table + ", " + compared + ", is gone from the transaction of the apply: " +
					"a trigger, a rule, or a constraint trigger deferred to the commit dropped it while the apply ran, so nothing was written: " +
					"find the trigger, the rule, or the constraint trigger that drops table " + table + ", on that table or on another, and change it"
			}
			goneCounts := func(noun, table string) string {
				return noun + " " + table + ", " + counted + ", is gone from the transaction of the apply: " +
					"a trigger, a rule, or a constraint trigger deferred to the commit dropped it while the apply ran, " +
					"so the apply cannot tell what the transaction did there, and nothing was written: " +
					"find the trigger, the rule, or the constraint trigger that drops " + noun + " " + table + ", on that table or on another, and change it"
			}
			// renamed is the error of a relation that a trigger renamed, moved,
			// or both: did says what the trigger did, and does what to look for.
			renamed := func(why, table, now, did, does string) string {
				return "table " + table + ", " + why + ", is named " + now + " in the transaction of the apply: " +
					"a trigger, a rule, or a constraint trigger deferred to the commit " + did + " while the apply ran, so nothing was written: " +
					"find the trigger, the rule, or the constraint trigger that " + does + ", on that table or on another, and change it"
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
				// setUp follows schema.
				setUp     string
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
					// A detach keeps the partition and its rows, under its name, so
					// the check does not see it (Known limits).
					name:   "another partition of the tree of a declared partition, which a trigger detaches",
					schema: regionsSchema, setUp: onTable("app.orders_eu", "ALTER TABLE app.orders DETACH PARTITION app.orders_us;"),
					files: regions, modes: regionModes, tables: regionTables,
					after: []string{"app.orders", "app.orders_us"},
					rows:  []string{"app.orders_us (2,us)", "app.orders_us (3,us)"},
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
					// A detach keeps the partition under its name, and takes it
					// out of the snapshot of the apply alone: the comparison of the
					// schema names it as a change of another session (Known
					// limits).
					name:   "a partition of a table of the walk, which a trigger detaches",
					schema: lohi, setUp: onTable("app.plans", "ALTER TABLE app.orders DETACH PARTITION app.orders_hi;"),
					files: plans, modes: planModes, tables: lohiTables,
					wantErr: "another session changed the schema while the apply ran: it attached or created partition app.orders_hi of table app.orders after the apply began, " +
						"and made 1 more change to the schema of the tables that the deletions reach, so the deletions may have done other than the plan shows: " +
						"the apply stops before its commit, and nothing was changed: run the apply again, and make schema changes before an apply, not while it runs",
				},
				{
					name:   "a table of the walk, which a trigger drops",
					schema: plansSchema, setUp: onTable("app.plans", "DROP TABLE app.orders;"),
					files: plans, modes: planModes, tables: []string{"app.plans", "app.orders"},
					wantErr: dropped("app.orders"),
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
