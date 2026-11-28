//go:build integration

package main

import (
	"path/filepath"
	"slices"
	"testing"
)

// TestApplyInsertionsWhereTheDeletionsReachCommand runs the case of issue 70
// as the binary does, against each version: the deletion of a plan cascades
// into an order, and a trigger AFTER DELETE of the orders inserts the order
// again, without its plan.
//
//   - Without allow_unplanned_changes, the apply stops before its commit on
//     the insertion that the database counted in the orders, which the
//     deletions reach, with an error that names the table, the counts, the
//     likely cause, and the setting, and nothing changes.
//   - With the setting naming the orders, the apply commits, says what the
//     database counted beyond the plan, and the database holds what it said.
func TestApplyInsertionsWhereTheDeletionsReachCommand(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			db := srv.Database(t)
			db.Exec(t, `CREATE SCHEMA app;
				CREATE TABLE app.plans (code text PRIMARY KEY);
				CREATE TABLE app.orders (id integer PRIMARY KEY, plan_code text REFERENCES app.plans ON DELETE CASCADE, note text NOT NULL DEFAULT '');
				INSERT INTO app.plans VALUES ('basic'), ('legacy');
				INSERT INTO app.orders VALUES (1, 'basic'), (2, 'legacy');
				CREATE FUNCTION app.keep_order() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					INSERT INTO app.orders VALUES (OLD.id, NULL, 'kept');
					RETURN NULL;
				END
				$$;
				CREATE TRIGGER keep_order AFTER DELETE ON app.orders
					FOR EACH ROW EXECUTE FUNCTION app.keep_order();`)
			e := connect(t, db)
			rows := func() []string {
				var got []string
				for _, r := range db.Query(t, `SELECT 'plans ' || string_agg(code, ' ' ORDER BY code) FROM app.plans
					UNION ALL SELECT 'orders ' || string_agg(id || '/' || coalesce(plan_code, 'NULL') || '/' || note, ' ' ORDER BY id) FROM app.orders`) {
					got = append(got, r[0])
				}
				return got
			}
			before := []string{"plans basic legacy", "orders 1/basic/ 2/legacy/"}
			if got := rows(); !slices.Equal(got, before) {
				t.Fatalf("rows before the apply: %v", got)
			}
			declared := map[string]string{"app/plans.csv": "code\nbasic\n"}
			sync := "[tables.\"app.plans\"]\nmode = \"sync\"\n"
			planText := lines(
				"app.plans (sync, key: code)",
				"  - code=legacy",
				"  0 to insert, 0 to update, 1 to delete",
				"  Through foreign keys, the deletion of this row also reaches other rows:",
				"    1 row of app.orders (plan_code) references it through orders_plan_code_fkey, ON DELETE CASCADE, so the deletion deletes this row too.",
				"",
				"Plan: 0 to insert, 0 to update, 1 to delete in 1 table.",
				"Through foreign keys, the deletion also deletes 1 row.",
			)

			without := writeFiles(t, with(declared, map[string]string{"kortopi.toml": sync}))
			code, stdout, stderr := runTest(t, append([]string{"apply", "--dir", without, "--allow-delete"}, e.conn...), e.dialects(t))
			checkRun(t, code, stdout, stderr, exitError, planText,
				"kortopi: after its first deletion, the database counted 1 insertion in table app.orders for the transaction, and the plan counted 0: "+
					"the deletions delete or change rows of the table, and a trigger or a rule that inserts rows into it when rows of it are deleted or changed, "+
					"or a constraint trigger deferred to the commit, which the apply runs before this check, inserted rows that the plan does not show, "+
					"which can put back a row that it shows as deleted, or attempted to in a block that it rolled back, which the count holds too, "+
					"so nothing was written: check the triggers and the rules of the tables that the deletions reach, "+
					"and the constraint triggers of the tables that the apply writes, for one that inserts rows into table app.orders, and change it, "+
					"or, if it inserts rows into table app.orders on purpose, name the table in allow_unplanned_changes of "+filepath.Join(without, "kortopi.toml")+"\n"+
					"kortopi: nothing was changed\n")
			if got := rows(); !slices.Equal(got, before) {
				t.Errorf("rows after the apply without the setting: %v, want %v", got, before)
			}

			dir := writeFiles(t, with(declared, map[string]string{"kortopi.toml": "allow_unplanned_changes = [\"app.orders\"]\n\n" + sync}))
			planWith := planText + lines(
				"The deletion may also delete, update, or insert rows of app.orders beyond what the plan shows, which allow_unplanned_changes in kortopi.toml allows.",
			)
			code, stdout, stderr = runTest(t, append([]string{"apply", "--dir", dir, "--allow-delete"}, e.conn...), e.dialects(t))
			checkRun(t, code, stdout, stderr, exitOK, planWith+lines(
				"",
				"Applied: 0 inserted, 0 updated, 1 deleted.",
				"Through foreign keys, the deletion also deleted 1 row.",
				"Unplanned changes in app.orders, by the counts of the database: 1 insertion.",
			))
			if got, want := rows(), []string{"plans basic", "orders 1/basic/ 2/NULL/kept"}; !slices.Equal(got, want) {
				t.Errorf("rows after the apply: %v, want %v", got, want)
			}
		})
	}
}
