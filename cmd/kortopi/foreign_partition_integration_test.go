//go:build integration

package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestApplyThroughAForeignPartitionCommand runs applies that write rows of a
// foreign partition, a table of postgres_fdw that points back to the same
// database, and compares the whole output and the exit status. The database
// counts no write of the transaction in a foreign table, so the lower bounds
// of the counts do not hold for such a tree (ADR-0084): an update and a
// deletion there commit, as does an insertion, which has no bound of the
// plan. The upper bounds hold the rows that the plan deletes or updates in
// the foreign partition, which the database does not count, so they are
// loose by that number: an update beyond the plan in a local partition of
// the tree commits beside an update of the plan in the foreign partition,
// and a deletion beyond the plan there stops the apply, as the plan deletes
// no row of the foreign partition.
//
// A partitioned table with a foreign partition can have no unique index of
// its own tree, so the primary key here is the one of the partitioned table
// alone, as ALTER TABLE ONLY makes it.
func TestApplyThroughAForeignPartitionCommand(t *testing.T) {
	// The foreign partition app.r_far holds the rows from 10 to 20, which
	// far.r_far stores.
	const schema = `CREATE EXTENSION postgres_fdw;
		CREATE SERVER loop FOREIGN DATA WRAPPER postgres_fdw OPTIONS (dbname '{db}');
		CREATE USER MAPPING FOR CURRENT_USER SERVER loop OPTIONS (user '{user}');
		CREATE SCHEMA app; CREATE SCHEMA far;
		CREATE TABLE far.r_far (id int NOT NULL, v text);
		CREATE TABLE app.r (id int NOT NULL, v text) PARTITION BY RANGE (id);
		CREATE TABLE app.r_local PARTITION OF app.r FOR VALUES FROM (0) TO (10);
		CREATE FOREIGN TABLE app.r_far PARTITION OF app.r FOR VALUES FROM (10) TO (20) SERVER loop OPTIONS (schema_name 'far', table_name 'r_far');
		ALTER TABLE ONLY app.r ADD PRIMARY KEY (id);`
	const rows = `SELECT string_agg(id || '/' || v, ' ' ORDER BY id) FROM app.r`
	const sync = "[tables.\"app.r\"]\nmode = \"sync\"\n"
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name, extra, stored string
				files               map[string]string
				args                []string
				wantCode            int
				wantStdout          string
				wantStderr          string
				// wantRows holds the rows after the apply, which an apply that
				// stops leaves as they were.
				wantRows string
			}{
				{
					name: "an update of a row of the foreign partition", stored: "(1, 'a'), (11, 'b'), (12, 'c')",
					files:    map[string]string{"app/r.csv": "id,v\n1,a\n11,B\n12,c\n", "kortopi.toml": ""},
					wantCode: exitOK,
					wantStdout: lines(
						"app.r (upsert, key: id)",
						"  ~ id=11  v: b -> B",
						"  0 to insert, 1 to update",
						"",
						"Plan: 0 to insert, 1 to update, 0 to delete in 1 table.",
						"",
						"Applied: 0 inserted, 1 updated, 0 deleted.",
					),
					wantRows: "[[1/a 11/B 12/c]]",
				},
				{
					name: "a deletion of a row of the foreign partition", stored: "(1, 'a'), (11, 'b'), (12, 'c')",
					files:    map[string]string{"app/r.csv": "id,v\n1,a\n11,b\n", "kortopi.toml": sync},
					args:     []string{"--allow-delete"},
					wantCode: exitOK,
					wantStdout: lines(
						"app.r (sync, key: id)",
						"  - id=12",
						"  0 to insert, 0 to update, 1 to delete",
						"",
						"Plan: 0 to insert, 0 to update, 1 to delete in 1 table.",
						"",
						"Applied: 0 inserted, 0 updated, 1 deleted.",
					),
					wantRows: "[[1/a 11/b]]",
				},
				{
					name: "an insertion into the foreign partition", stored: "(1, 'a'), (11, 'b'), (12, 'c')",
					files:    map[string]string{"app/r.csv": "id,v\n1,a\n11,b\n12,c\n13,d\n", "kortopi.toml": ""},
					wantCode: exitOK,
					wantStdout: lines(
						"app.r (upsert, key: id)",
						"  + id=13  v=d",
						"  1 to insert, 0 to update",
						"",
						"Plan: 1 to insert, 0 to update, 0 to delete in 1 table.",
						"",
						"Applied: 1 inserted, 0 updated, 0 deleted.",
					),
					wantRows: "[[1/a 11/b 12/c 13/d]]",
				},
				{
					name: "an update beyond the plan in the local partition", stored: "(1, 'a'), (2, 'x'), (11, 'b'), (12, 'c')",
					extra: `CREATE FUNCTION app.touch_two() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN UPDATE app.r_local SET v = v || '+' WHERE id = 2; RETURN NULL; END $$;
						CREATE TRIGGER r_touch_two AFTER UPDATE ON app.r FOR EACH STATEMENT EXECUTE FUNCTION app.touch_two();`,
					files:    map[string]string{"app/r.csv": "id,v\n1,a\n11,B\n12,c\n", "kortopi.toml": ""},
					wantCode: exitOK,
					wantStdout: lines(
						"app.r (upsert, key: id)",
						"  ~ id=11  v: b -> B",
						"  0 to insert, 1 to update",
						"  1 stored row is not declared, which mode upsert does not delete",
						"",
						"Plan: 0 to insert, 1 to update, 0 to delete in 1 table.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  app.r: r_touch_two (UPDATE)",
						"Not declared: 1 stored row in 1 table, which mode upsert does not delete.",
						"",
						"Applied: 0 inserted, 1 updated, 0 deleted.",
					),
					wantRows: "[[1/a 2/x+ 11/B 12/c]]",
				},
				{
					name: "a deletion beyond the plan in the local partition", stored: "(1, 'a'), (2, 'x'), (11, 'b'), (12, 'c')",
					extra: `CREATE FUNCTION app.drop_two() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN DELETE FROM app.r_local WHERE id = 2; RETURN NULL; END $$;
						CREATE TRIGGER r_drop_two AFTER UPDATE ON app.r FOR EACH STATEMENT EXECUTE FUNCTION app.drop_two();`,
					files:    map[string]string{"app/r.csv": "id,v\n1,a\n11,B\n12,c\n", "kortopi.toml": ""},
					wantCode: exitError,
					wantStdout: lines(
						"app.r (upsert, key: id)",
						"  ~ id=11  v: b -> B",
						"  0 to insert, 1 to update",
						"  1 stored row is not declared, which mode upsert does not delete",
						"",
						"Plan: 0 to insert, 1 to update, 0 to delete in 1 table.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  app.r: r_drop_two (UPDATE)",
						"Not declared: 1 stored row in 1 table, which mode upsert does not delete.",
					),
					wantStderr: "kortopi: table app.r: the database counted 1 deletion in the transaction of the apply, and the plan has 0\n" +
						"kortopi: the database deleted or updated rows beyond the plan, so the apply stops before its commit: " +
						"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger does that: " +
						"find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it, " +
						"or, if it changes the table on purpose, name it in allow_unplanned_changes of {settings}, as allow_unplanned_changes = [\"app.r\"]\n" +
						"kortopi: nothing was changed\n",
					wantRows: "[[1/a 2/x 11/b 12/c]]",
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					// The foreign table reads far.r_far in a session of its own,
					// which sees only what is committed.
					db.Exec(t, strings.NewReplacer("{db}", db.Name, "{user}", db.Config.User).Replace(schema)+tt.extra)
					db.Exec(t, "INSERT INTO app.r VALUES "+tt.stored)
					e := connect(t, db)
					dir := writeFiles(t, tt.files)
					code, stdout, stderr := e.command(t, append([]string{"apply", "--dir", dir}, tt.args...)...)
					wantStderr := strings.ReplaceAll(tt.wantStderr, "{settings}", filepath.Join(dir, "kortopi.toml"))
					if code != tt.wantCode || stdout != tt.wantStdout || stderr != wantStderr {
						t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, stdout, stderr, tt.wantCode, tt.wantStdout, wantStderr)
					}
					if got := fmt.Sprint(db.Query(t, rows)); got != tt.wantRows {
						t.Errorf("rows after the apply: %s, want %s", got, tt.wantRows)
					}
				})
			}
		})
	}
}
