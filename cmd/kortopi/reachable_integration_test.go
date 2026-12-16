//go:build integration

package main

import (
	"slices"
	"testing"
)

// TestApplyRelationsThatTheDeletionsDropOrRenameCommand runs, as the binary
// does, against each version, applies whose trigger of the deletions drops,
// renames, or moves a relation that the deletions can reach (ADR-0063):
//
//   - a declared partition of mode sync loses its row, and the trigger drops
//     another partition of its tree, which the transaction had not written:
//     the apply stops before its commit, also with --max-delete 1, which the
//     row of the plan alone keeps to;
//   - a declared table of mode sync loses a row, and the trigger renames a
//     table that references it, whose rows the deletion does not reach, or
//     moves it to another schema, or renames or moves the declared table
//     itself: the apply stops before its commit, with an error that names
//     both names;
//   - the trigger renames a table that the deletions cannot reach: the apply
//     commits.
//
// After a stop, the rows and the names are as they were.
func TestApplyRelationsThatTheDeletionsDropOrRenameCommand(t *testing.T) {
	regions := `CREATE SCHEMA app;
		CREATE TABLE app.orders (id integer, region text, PRIMARY KEY (id, region)) PARTITION BY LIST (region);
		CREATE TABLE app.orders_eu PARTITION OF app.orders FOR VALUES IN ('eu');
		CREATE TABLE app.orders_us PARTITION OF app.orders FOR VALUES IN ('us');
		INSERT INTO app.orders VALUES (1, 'eu'), (2, 'us'), (3, 'us');
		CREATE FUNCTION app.drop_us() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			DROP TABLE app.orders_us;
			RETURN NULL;
		END $$;
		CREATE TRIGGER orders_eu_drop_us AFTER DELETE ON app.orders_eu FOR EACH STATEMENT EXECUTE FUNCTION app.drop_us();`
	regionRows := `SELECT tableoid::regclass::text || ' ' || id || ' ' || region FROM app.orders ORDER BY id`
	regionPlan := lines(
		"app.orders_eu (sync, key: id, region)",
		"  - id=1  region=eu",
		"  0 to insert, 0 to update, 1 to delete",
		"",
		"Plan: 0 to insert, 0 to update, 1 to delete in 1 table.",
		"The changes can fire these triggers, and the plan does not show what they do:",
		"  app.orders_eu: orders_eu_drop_us (DELETE)",
	)
	// plans holds the plans and the orders that reference them, none of them
	// the plan legacy, and a trigger of the deletion of the plans that runs
	// statement.
	plans := func(statement string) string {
		return `CREATE SCHEMA app;
			CREATE SCHEMA archive;
			CREATE TABLE app.plans (code text PRIMARY KEY);
			CREATE TABLE app.orders (id integer PRIMARY KEY, plan_code text REFERENCES app.plans (code));
			CREATE TABLE app.log (what text);
			INSERT INTO app.plans VALUES ('basic'), ('legacy');
			CREATE FUNCTION app.t() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				` + statement + `
				RETURN NULL;
			END $$;
			CREATE TRIGGER plans_t AFTER DELETE ON app.plans FOR EACH STATEMENT EXECUTE FUNCTION app.t();`
	}
	planRows := `SELECT 'plans ' || string_agg(code, ' ' ORDER BY code) FROM app.plans
		UNION ALL SELECT 'orders ' || count(*) FROM app.orders`
	plansPlan := lines(
		"app.plans (sync, key: code)",
		"  - code=legacy",
		"  0 to insert, 0 to update, 1 to delete",
		"",
		"Plan: 0 to insert, 0 to update, 1 to delete in 1 table.",
		"The changes can fire these triggers, and the plan does not show what they do:",
		"  app.plans: plans_t (DELETE)",
	)
	// among ends the advice of the errors of what the transaction of the
	// apply did.
	const among = ", among the triggers, the rules, and the constraint triggers of that table and of others, " +
		"and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it"
	// renamed is the error of a table that the trigger renamed, moved, or
	// both: did says what it did, and does what to look for.
	renamed := func(table, why, now, did, does string) string {
		return "kortopi: table " + table + ", " + why + ", is named " + now + " in the transaction of the apply: " +
			"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger " + did + " while the apply ran, so nothing was written: " +
			"find what " + does + among + "\n" +
			"kortopi: nothing was changed\n"
	}
	const compared = "whose schema decides what the deletions do"
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name   string
				schema string
				files  map[string]string
				// rows reads the stored rows, before and after each run.
				rows string
				// flags are the flags of each run beside --allow-delete.
				flags [][]string
				plan  string
				// stderr is what the run prints there; without it, the apply
				// commits, and the rows are then after.
				stderr string
				after  [][]string
			}{
				{
					name:   "another partition of the tree of a declared partition, which a trigger drops",
					schema: regions,
					files:  map[string]string{"app/orders_eu.csv": "id,region\n", "kortopi.toml": "[tables.\"app.orders_eu\"]\nmode = \"sync\"\n"},
					rows:   regionRows,
					flags:  [][]string{nil, {"--max-delete", "1"}},
					plan:   regionPlan,
					stderr: "kortopi: table app.orders_us, whose counts the apply reads after the deletions, is gone from the transaction of the apply: " +
						"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger dropped it while the apply ran, " +
						"so the apply cannot tell what the transaction did there, and nothing was written: " +
						"find what drops table app.orders_us" + among + "\n" +
						"kortopi: nothing was changed\n",
				},
				{
					name:   "a table that the deletions reach, which a trigger renames",
					schema: plans("ALTER TABLE app.orders RENAME TO orders_old;"),
					rows:   planRows,
					plan:   plansPlan,
					stderr: renamed("app.orders", compared, "app.orders_old", "renamed it", "renames table app.orders"),
				},
				{
					name:   "a table that the deletions reach, which a trigger moves to another schema",
					schema: plans("ALTER TABLE app.orders SET SCHEMA archive;"),
					rows:   planRows,
					plan:   plansPlan,
					stderr: renamed("app.orders", compared, "archive.orders", "moved it to another schema", "moves table app.orders to another schema"),
				},
				{
					name:   "the declared table, which a trigger renames",
					schema: plans("ALTER TABLE app.plans RENAME TO plans_old;"),
					rows:   planRows,
					plan:   plansPlan,
					stderr: renamed("app.plans", compared, "app.plans_old", "renamed it", "renames table app.plans"),
				},
				{
					name:   "the declared table, which a trigger moves to another schema",
					schema: plans("ALTER TABLE app.plans SET SCHEMA archive;"),
					rows:   planRows,
					plan:   plansPlan,
					stderr: renamed("app.plans", compared, "archive.plans", "moved it to another schema", "moves table app.plans to another schema"),
				},
				{
					name:   "a table that the deletions cannot reach, which a trigger renames",
					schema: plans("ALTER TABLE app.log RENAME TO log_old;"),
					rows:   planRows + ` UNION ALL SELECT 'logs ' || string_agg(tablename, ' ') FROM pg_catalog.pg_tables WHERE schemaname = 'app' AND tablename LIKE 'log%'`,
					plan:   plansPlan,
					after:  [][]string{{"plans basic"}, {"orders 0"}, {"logs log_old"}},
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, tt.schema)
					e := connect(t, db)
					files := tt.files
					if files == nil {
						files = map[string]string{"app/plans.csv": "code\nbasic\n", "kortopi.toml": "[tables.\"app.plans\"]\nmode = \"sync\"\n"}
					}
					dir := writeFiles(t, files)
					before := db.Query(t, tt.rows)
					code, stdout, stderr := runTest(t, append([]string{"plan", "--dir", dir}, e.conn...), e.dialects(t))
					checkRun(t, code, stdout, stderr, exitOK, tt.plan)
					if tt.stderr == "" {
						code, stdout, stderr = runTest(t, append([]string{"apply", "--dir", dir, "--allow-delete"}, e.conn...), e.dialects(t))
						checkRun(t, code, stdout, stderr, exitOK, tt.plan+lines("", "Applied: 0 inserted, 0 updated, 1 deleted."))
						if got := db.Query(t, tt.rows); !slices.EqualFunc(got, tt.after, slices.Equal) {
							t.Errorf("rows after the apply: %v, want %v", got, tt.after)
						}
						return
					}
					runs := tt.flags
					if runs == nil {
						runs = [][]string{nil}
					}
					for _, flags := range runs {
						args := append(append([]string{"apply", "--dir", dir, "--allow-delete"}, flags...), e.conn...)
						code, stdout, stderr = runTest(t, args, e.dialects(t))
						if code != exitError || stdout != tt.plan || stderr != tt.stderr {
							t.Errorf("apply %v: exit status %d, stdout:\n%s\nstderr:\n%s\nwant %d, stdout:\n%s\nstderr:\n%s", flags, code, stdout, stderr, exitError, tt.plan, tt.stderr)
						}
						if got := db.Query(t, tt.rows); !slices.EqualFunc(got, before, slices.Equal) {
							t.Errorf("rows after the apply %v: %v, want %v", flags, got, before)
						}
					}
				})
			}
		})
	}
}
