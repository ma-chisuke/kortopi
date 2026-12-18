//go:build integration

package main

import (
	"testing"
)

// issue219Schema is the reproduction of issue 219: the collation k.ci takes
// A and a for equal, and "C" does not. The row A of k.label references the
// row A of k.cat, and the row a of k.label the row a, which the declaration
// leaves out.
const issue219Schema = `CREATE SCHEMA k;
CREATE COLLATION k.ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false);
CREATE TABLE k.cat (code text COLLATE "C" PRIMARY KEY);
CREATE TABLE k.label (cat_code text COLLATE k.ci REFERENCES k.cat ON DELETE CASCADE);
INSERT INTO k.cat VALUES ('a'), ('A');
INSERT INTO k.label VALUES ('A'), ('a');`

// issue219Rows lists the rows of the tables of issue219Schema.
const issue219Rows = `SELECT 'cat ' || coalesce(string_agg(code, ' ' ORDER BY code), '') FROM k.cat
UNION ALL SELECT 'label ' || coalesce(string_agg(cat_code, ' ' ORDER BY cat_code COLLATE "C"), '') FROM k.label`

// issue219Plan is the plan of the reproduction: ON DELETE CASCADE finds the
// rows of k.label by the collation of k.label.cat_code, the referencing
// column, where the collation of the referenced column is deterministic, so
// the deletion of the row a deletes both rows of k.label.
var issue219Plan = lines(
	"k.cat (sync, key: code)",
	"  - code=a",
	"  0 to insert, 0 to update, 1 to delete",
	"  Through foreign keys, the deletion of this row also reaches other rows:",
	"    2 rows of k.label (cat_code) reference it through label_cat_code_fkey, ON DELETE CASCADE, so the deletion deletes these rows too.",
	"",
	"Plan: 0 to insert, 0 to update, 1 to delete in 1 table.",
	"Through foreign keys, the deletion also deletes 2 rows.",
)

// TestCascadeAcrossCollationsCommand runs the reproduction of issue 219 as
// the binary does. The plan used to count 1 row of k.label, by the collation
// of the referenced column, and the apply then stopped on the count of the
// database, with an error that blamed a trigger. The plan counts the 2 rows
// that the cascade deletes, and the apply deletes them as planned, without
// allow_unplanned_changes. PostgreSQL 18 refuses a foreign key whose columns
// have different collations where one is nondeterministic, so the case
// exists on 15 to 17 alone.
func TestCascadeAcrossCollationsCommand(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			if srv.Major >= 18 {
				t.Skipf("PostgreSQL %d refuses the foreign key", srv.Major)
			}
			db := srv.Database(t)
			db.Exec(t, issue219Schema)
			e := connect(t, db)
			dir := writeFiles(t, map[string]string{
				"k/cat.csv":    "code\nA\n",
				"kortopi.toml": "[tables.\"k.cat\"]\nmode = \"sync\"\n",
			})
			before := [][]string{{"cat A a"}, {"label A a"}}

			code, stdout, stderr := e.command(t, "plan", "--dir", dir)
			checkRun(t, code, stdout, stderr, exitOK, issue219Plan)
			checkRows(t, db.Query(t, issue219Rows), before)

			code, stdout, stderr = e.command(t, "apply", "--dir", dir, "--allow-delete")
			checkRun(t, code, stdout, stderr, exitOK, issue219Plan+lines("",
				"Applied: 0 inserted, 0 updated, 1 deleted.",
				"Through foreign keys, the deletion also deleted 2 rows."))
			checkRows(t, db.Query(t, issue219Rows), [][]string{{"cat A"}, {"label "}})
		})
	}
}
