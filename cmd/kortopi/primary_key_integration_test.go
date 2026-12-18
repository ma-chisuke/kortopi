//go:build integration

package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestPrimaryKeyWhoseIndexIsNotValidCommand runs, as the binary does, the
// case of issue 218 and its neighbors, and compares the whole output and
// the exit status. ALTER TABLE ONLY gives a partitioned table with a
// partition a primary key whose index is not valid, and the table can hold
// two rows with one value of the key. A plan, an apply, and an export do not
// take it for the match key: a plan and an apply stop before any write, and
// name the primary key, why it cannot match rows, and what makes it, or a
// unique key, match rows; an export sorts the rows by all their columns
// (ADR-0085). A primary key whose index is valid works as before: on a
// partitioned table whose partitions have their indexes attached, which the
// advice of the error does, and on a partition with a key of its own.
func TestPrimaryKeyWhoseIndexIsNotValidCommand(t *testing.T) {
	// issue218 is the table of the issue, which holds two rows with one
	// value of its key.
	const issue218 = `CREATE SCHEMA app;
		CREATE TABLE app.r (id int NOT NULL, v text) PARTITION BY RANGE (id);
		CREATE TABLE app.r_a PARTITION OF app.r DEFAULT;
		ALTER TABLE ONLY app.r ADD PRIMARY KEY (id);
		INSERT INTO app.r VALUES (1, 'b'), (1, 'a'), (0, 'z');`
	// unique is a table such as that of the issue, with a unique key that
	// can match rows besides.
	const unique = `CREATE SCHEMA app;
		CREATE TABLE app.r (id int NOT NULL, code text NOT NULL, v text, CONSTRAINT r_code UNIQUE (code, id)) PARTITION BY RANGE (id);
		CREATE TABLE app.r_a PARTITION OF app.r DEFAULT;
		ALTER TABLE ONLY app.r ADD PRIMARY KEY (id);
		INSERT INTO app.r VALUES (1, 'a', 'old'), (1, 'b', 'old');`
	// detached is a table such as that of the issue, whose only partition a
	// detach took away.
	const detached = `CREATE SCHEMA app;
		CREATE TABLE app.r (id int NOT NULL, v text) PARTITION BY RANGE (id);
		CREATE TABLE app.r_a PARTITION OF app.r FOR VALUES FROM (0) TO (10);
		ALTER TABLE ONLY app.r ADD PRIMARY KEY (id);
		ALTER TABLE app.r DETACH PARTITION app.r_a;`
	const rows = `SELECT coalesce(string_agg(r::text, ' ' ORDER BY r), '') FROM app.r AS r`
	const notValid = `the primary key ("id") cannot, because its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions is`
	const step = `give each partition a primary key of the same columns, and attach the index of each to the index of the primary key with ALTER INDEX ATTACH PARTITION, ` +
		`or drop the primary key and add it again without ONLY`
	const uniqueKey = `give the table a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, ` +
		`or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class`
	noKey := "kortopi: table app.r has no key that can match rows: " + notValid + ": " + step + ", or " + uniqueKey +
		`, and name it with key in [tables."app.r"] of {settings}` + "\n"
	// noPartition is the error of the table without partitions, whose key
	// only the step of the advice makes valid.
	noPartition := `kortopi: table app.r has no key that can match rows: the primary key ("id") cannot, because its index is not valid, ` +
		`as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions stays after they are all detached: ` +
		`drop the primary key and add it again without ONLY, or ` + uniqueKey + `, and name it with key in [tables."app.r"] of {settings}` + "\n"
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
					name: "issue 218, a plan", schema: issue218,
					files:    map[string]string{"app/r.csv": "id,v\n1,c\n"},
					args:     []string{"plan"},
					wantCode: exitError, wantStderr: noKey,
				},
				{
					name: "issue 218, an apply", schema: issue218,
					files:    map[string]string{"app/r.csv": "id,v\n1,c\n"},
					args:     []string{"apply"},
					wantCode: exitError, wantStderr: noKey + "kortopi: nothing was changed\n",
				},
				{
					name: "issue 218, an apply of a value that one stored row holds", schema: issue218,
					files:    map[string]string{"app/r.csv": "id,v\n1,a\n"},
					args:     []string{"apply"},
					wantCode: exitError, wantStderr: noKey + "kortopi: nothing was changed\n",
				},
				{
					name: "a key that names the primary key", schema: issue218,
					files:    map[string]string{"app/r.csv": "id,v\n1,c\n", "kortopi.toml": "[tables.\"app.r\"]\nkey = [\"id\"]\n"},
					args:     []string{"plan"},
					wantCode: exitError,
					wantStderr: `kortopi: {settings}: key ("id") of table app.r is the primary key, which cannot match rows, because its index is not valid, ` +
						`as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions is, and the table has no other key: ` +
						step + ", or " + uniqueKey + `, and name it with key in [tables."app.r"] of {settings}` + "\n",
				},
				{
					name: "a unique key besides, without a key", schema: unique,
					files:    map[string]string{"app/r.csv": "id,code,v\n1,a,new\n"},
					args:     []string{"apply"},
					wantCode: exitError,
					wantStderr: "kortopi: table app.r has no primary key that can match rows: " + notValid + ": " +
						`name its unique key ("code", "id") with key in [tables."app.r"] of {settings}, or ` + step + "\n" +
						"kortopi: nothing was changed\n",
				},
				{
					name: "a unique key besides, named with key", schema: unique,
					files: map[string]string{"app/r.csv": "id,code,v\n1,a,new\n", "kortopi.toml": "[tables.\"app.r\"]\nkey = [\"code\", \"id\"]\n"},
					args:  []string{"apply"},
					wantStdout: lines(
						"app.r (upsert, key: code, id)",
						"  ~ code=a  id=1  v: old -> new",
						"  0 to insert, 1 to update",
						"  1 stored row is not declared, which mode upsert does not delete",
						"",
						"Plan: 0 to insert, 1 to update, 0 to delete in 1 table.",
						"Not declared: 1 stored row in 1 table, which mode upsert does not delete.",
						"",
						"Applied: 0 inserted, 1 updated, 0 deleted.",
					),
					wantRows: "(1,a,new) (1,b,old)",
				},
				{
					// The step of the advice makes the index valid, and the
					// primary key matches rows.
					name: "a primary key whose partitions have their indexes attached",
					schema: `CREATE SCHEMA app;
						CREATE TABLE app.r (id int NOT NULL, v text) PARTITION BY RANGE (id);
						CREATE TABLE app.r_a PARTITION OF app.r DEFAULT;
						ALTER TABLE ONLY app.r ADD PRIMARY KEY (id);
						INSERT INTO app.r VALUES (1, 'a');
						ALTER TABLE app.r_a ADD PRIMARY KEY (id);
						ALTER INDEX app.r_pkey ATTACH PARTITION app.r_a_pkey;`,
					files: map[string]string{"app/r.csv": "id,v\n1,c\n2,d\n"},
					args:  []string{"apply"},
					wantStdout: lines(
						"app.r (upsert, key: id)",
						"  + id=2  v=d",
						"  ~ id=1  v: a -> c",
						"  1 to insert, 1 to update",
						"",
						"Plan: 1 to insert, 1 to update, 0 to delete in 1 table.",
						"",
						"Applied: 1 inserted, 1 updated, 0 deleted.",
					),
					wantRows: "(1,c) (2,d)",
				},
				{
					name: "a table that a detach left without partitions, a plan", schema: detached,
					files:    map[string]string{"app/r.csv": "id,v\n1,a\n"},
					args:     []string{"plan"},
					wantCode: exitError, wantStderr: noPartition,
				},
				{
					name: "a table that a detach left without partitions, an apply", schema: detached,
					files:    map[string]string{"app/r.csv": "id,v\n1,a\n"},
					args:     []string{"apply"},
					wantCode: exitError, wantStderr: noPartition + "kortopi: nothing was changed\n",
				},
				{
					// The step of the advice makes the index valid, and so does
					// the index of a partition that is created after it.
					name: "a table that a detach left without partitions, with the key added again",
					schema: detached + `ALTER TABLE app.r DROP CONSTRAINT r_pkey;
						ALTER TABLE app.r ADD PRIMARY KEY (id);
						CREATE TABLE app.r_b PARTITION OF app.r DEFAULT;`,
					files: map[string]string{"app/r.csv": "id,v\n1,a\n"},
					args:  []string{"apply"},
					wantStdout: lines(
						"app.r (upsert, key: id)",
						"  + id=1  v=a",
						"  1 to insert, 0 to update",
						"",
						"Plan: 1 to insert, 0 to update, 0 to delete in 1 table.",
						"",
						"Applied: 1 inserted, 0 updated, 0 deleted.",
					),
					wantRows: "(1,a)",
				},
				{
					// The partitioned table has a primary key whose index is
					// not valid, and the partition a key of its own.
					name: "a partition with a primary key of its own",
					schema: `CREATE SCHEMA app;
						CREATE TABLE app.r (id int NOT NULL, v text) PARTITION BY RANGE (id);
						CREATE TABLE app.r_a PARTITION OF app.r FOR VALUES FROM (0) TO (10);
						CREATE TABLE app.r_b PARTITION OF app.r FOR VALUES FROM (10) TO (20);
						ALTER TABLE ONLY app.r ADD PRIMARY KEY (id);
						ALTER TABLE app.r_b ADD PRIMARY KEY (id);
						INSERT INTO app.r VALUES (1, 'a'), (1, 'b'), (11, 'a');`,
					files: map[string]string{"app/r_b.csv": "id,v\n11,c\n"},
					args:  []string{"apply"},
					wantStdout: lines(
						"app.r_b (upsert, key: id)",
						"  ~ id=11  v: a -> c",
						"  0 to insert, 1 to update",
						"",
						"Plan: 0 to insert, 1 to update, 0 to delete in 1 table.",
						"",
						"Applied: 0 inserted, 1 updated, 0 deleted.",
					),
					wantRows: "(1,a) (1,b) (11,c)",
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

// TestExportPrimaryKeyWhoseIndexIsNotValid exports the table of issue 218,
// whose primary key cannot match rows, and a table that a detach left
// without partitions, whose key cannot either: the export works, sorts the
// rows by all their columns, as for a table without a key, and its note says
// that the table has a primary key, why a plan does not use it, and what
// makes it match rows (ADR-0085).
func TestExportPrimaryKeyWhoseIndexIsNotValid(t *testing.T) {
	const uniqueKey = `give the table a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, ` +
		`or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class`
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name, schema           string
				wantStdout, wantStderr string
				wantFile               string
			}{
				{
					name: "issue 218",
					schema: `CREATE SCHEMA app;
						CREATE TABLE app.r (id int NOT NULL, v text) PARTITION BY RANGE (id);
						CREATE TABLE app.r_a PARTITION OF app.r DEFAULT;
						ALTER TABLE ONLY app.r ADD PRIMARY KEY (id);
						INSERT INTO app.r VALUES (1, 'b'), (1, 'a'), (0, 'z');`,
					wantStdout: lines("wrote {file} (3 rows)", "Exported 1 table with 3 rows."),
					wantStderr: `note: table app.r has no key that can match rows, so its rows are sorted by all their columns, and a plan of it fails: ` +
						`the primary key ("id") cannot, because its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions is: ` +
						`give each partition a primary key of the same columns, and attach the index of each to the index of the primary key with ALTER INDEX ATTACH PARTITION, ` +
						`or drop the primary key and add it again without ONLY, or ` + uniqueKey + "\n",
					wantFile: "id,v\n0,z\n1,a\n1,b\n",
				},
				{
					name: "a table that a detach left without partitions",
					schema: `CREATE SCHEMA app;
						CREATE TABLE app.r (id int NOT NULL, v text) PARTITION BY RANGE (id);
						CREATE TABLE app.r_a PARTITION OF app.r FOR VALUES FROM (0) TO (10);
						ALTER TABLE ONLY app.r ADD PRIMARY KEY (id);
						ALTER TABLE app.r DETACH PARTITION app.r_a;`,
					wantStdout: lines("wrote {file} (0 rows)", "Exported 1 table with 0 rows."),
					wantStderr: `note: table app.r has no key that can match rows, so its rows are sorted by all their columns, and a plan of it fails: ` +
						`the primary key ("id") cannot, because its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions stays after they are all detached: ` +
						`drop the primary key and add it again without ONLY, or ` + uniqueKey + "\n",
					wantFile: "id,v\n",
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, tt.schema)
					e := connect(t, db)
					dir := filepath.Join(t.TempDir(), "data")
					code, stdout, stderr := e.command(t, "export", "--dir", dir, "--table", "app.r")
					wantStdout := strings.ReplaceAll(tt.wantStdout, "{file}", filepath.Join(dir, "app", "r.csv"))
					if code != exitOK || stdout != wantStdout || stderr != tt.wantStderr {
						t.Errorf("kortopi export = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, stdout, stderr, exitOK, wantStdout, tt.wantStderr)
					}
					if got := readFile(t, dir, "app/r.csv"); got != tt.wantFile {
						t.Errorf("app/r.csv:\n%s\nwant:\n%s", got, tt.wantFile)
					}
				})
			}
		})
	}
}
