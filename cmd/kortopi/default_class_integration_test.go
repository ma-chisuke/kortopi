//go:build integration

package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// issue229 is the table of issue 229: a column of citext, of the extension in
// the schema public, whose only key is a unique index of text_ops, the
// default class of text and not of citext. The index keeps apart a and A,
// which the equality of citext, by which a plan matches rows, takes for one
// key, and the table holds both.
const issue229 = `CREATE EXTENSION citext;
	CREATE SCHEMA app;
	CREATE TABLE app.labels (code citext NOT NULL, name text);
	CREATE UNIQUE INDEX labels_code ON app.labels (code text_ops);
	INSERT INTO app.labels VALUES ('a', 'lower'), ('A', 'upper');`

// TestKeyOfTheDefaultClassOfAnotherTypeCommand runs, as the binary does, the
// case of issue 229, and compares the whole output and the exit status. A
// plan and an apply do not take the index for a key, with key in the
// settings or without: they stop before any write, and name the key and why
// it cannot match rows, where the apply used to match one declared row with
// both stored rows and update both (ADR-0087). A unique index of the default
// class of citext matches rows.
func TestKeyOfTheDefaultClassOfAnotherTypeCommand(t *testing.T) {
	const rows = `SELECT coalesce(string_agg(r::text, ' ' ORDER BY r::text COLLATE "C"), '') FROM app.labels AS r`
	const reason = `the unique key ("code") cannot, because its index uses an operator class that is not the default for column "code"`
	const advice = `give the table a primary key or a unique key whose columns are NOT NULL and whose index uses the collation of each column and its default operator class, ` +
		`and name it with key in [tables."app.labels"] of {settings} if it is a unique key`
	noKey := "kortopi: table app.labels has no key that can match rows: " + reason + ": " + advice + "\n"
	keyError := `kortopi: {settings}: key ("code") of table app.labels is a unique key that cannot match rows, ` +
		`because its index uses an operator class that is not the default for column "code", and the table has no other key: ` + advice + "\n"
	files := map[string]string{"app/labels.csv": "code,name\na,x\n"}
	withKey := map[string]string{"app/labels.csv": "code,name\na,x\n", "kortopi.toml": "[tables.\"app.labels\"]\nkey = [\"code\"]\n"}
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name, schema string
				files        map[string]string
				args         []string
				wantCode     int
				wantStdout   string
				wantStderr   string
				// wantRows are the stored rows after the run, or empty for
				// the rows before it.
				wantRows string
			}{
				{
					name: "issue 229, a plan", schema: issue229, files: files, args: []string{"plan"},
					wantCode: exitError, wantStderr: noKey,
				},
				{
					name: "issue 229, an apply", schema: issue229, files: files, args: []string{"apply"},
					wantCode: exitError, wantStderr: noKey + "kortopi: nothing was changed\n",
				},
				{
					name: "issue 229 with key, a plan", schema: issue229, files: withKey, args: []string{"plan"},
					wantCode: exitError, wantStderr: keyError,
				},
				{
					name: "issue 229 with key, an apply", schema: issue229, files: withKey, args: []string{"apply"},
					wantCode: exitError, wantStderr: keyError + "kortopi: nothing was changed\n",
				},
				{
					// The index of the default class of citext keeps a and A
					// together, as the plan does, and matches rows.
					name: "a unique index of the default class of citext",
					schema: `CREATE EXTENSION citext;
						CREATE SCHEMA app;
						CREATE TABLE app.labels (code citext NOT NULL, name text);
						CREATE UNIQUE INDEX labels_code ON app.labels (code);
						INSERT INTO app.labels VALUES ('a', 'lower');`,
					files: withKey, args: []string{"apply"},
					wantStdout: lines(
						"app.labels (upsert, key: code)",
						"  ~ code=a  name: lower -> x",
						"  0 to insert, 1 to update",
						"",
						"Plan: 0 to insert, 1 to update, 0 to delete in 1 table.",
						"",
						"Applied: 0 inserted, 1 updated, 0 deleted.",
					),
					wantRows: "(a,x)",
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, tt.schema)
					e := connect(t, db)
					dir := writeFiles(t, tt.files)
					before := fmt.Sprint(db.Query(t, rows))
					code, stdout, stderr := e.command(t, append(tt.args, "--dir", dir)...)
					wantStderr := strings.ReplaceAll(tt.wantStderr, "{settings}", filepath.Join(dir, "kortopi.toml"))
					if code != tt.wantCode || stdout != tt.wantStdout || stderr != wantStderr {
						t.Errorf("kortopi %s = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s",
							tt.args[0], code, stdout, stderr, tt.wantCode, tt.wantStdout, wantStderr)
					}
					want := before
					if tt.wantRows != "" {
						want = fmt.Sprint([][]string{{tt.wantRows}})
					}
					if got := fmt.Sprint(db.Query(t, rows)); got != want {
						t.Errorf("rows after the run: %s, want %s", got, want)
					}
				})
			}
		})
	}
}

// TestExportKeyOfTheDefaultClassOfAnotherType exports the table of issue
// 229: the export works, sorts the rows by all their columns, as for a table
// without a key, and its note says why a plan does not use the unique index
// (ADR-0087).
func TestExportKeyOfTheDefaultClassOfAnotherType(t *testing.T) {
	const want = `note: table app.labels has no key that can match rows, so its rows are sorted by all their columns, and a plan of it fails: ` +
		`the unique key ("code") cannot, because its index uses an operator class that is not the default for column "code": ` +
		`give the table a primary key or a unique key whose columns are NOT NULL and whose index uses the collation of each column and its default operator class` + "\n"
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			db := srv.Database(t)
			db.Exec(t, issue229)
			e := connect(t, db)
			dir := filepath.Join(t.TempDir(), "data")
			code, stdout, stderr := e.command(t, "export", "--dir", dir, "--table", "app.labels")
			wantStdout := lines("wrote "+filepath.Join(dir, "app", "labels.csv")+" (2 rows)", "Exported 1 table with 2 rows.")
			if code != exitOK || stdout != wantStdout || stderr != want {
				t.Errorf("kortopi export = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, stdout, stderr, exitOK, wantStdout, want)
			}
			if got, want := readFile(t, dir, "app/labels.csv"), "code,name\na,lower\nA,upper\n"; got != want {
				t.Errorf("app/labels.csv:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}
