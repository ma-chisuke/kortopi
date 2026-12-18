//go:build integration

package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestApplyThroughAForeignPartitionCommand runs commands on a tree that
// holds foreign tables of postgres_fdw, which point back to the same
// database, and compares the whole output, the exit status, and the rows.
//
// A table that holds a foreign table as a partition, at any depth, can have
// no key: PostgreSQL makes no unique index on it, and the index of a primary
// key or a unique index that ONLY gives it never becomes valid. So a plan and
// an apply of the partitioned table, and of a partitioned partition that
// holds a foreign table, stop before any write, whatever keys the table has,
// also with a key in the settings, and also where the foreign partition holds
// two rows with one value of the key, and an export without a key in the
// settings says why (ADR-0085). The error and the note name no key of the
// table, and say what works: the partitions that neither are nor hold a
// foreign table, which can have keys of their own, are declared in place of
// the table, and the rows of the foreign tables where they are stored. An
// export with a key in the settings sorts the rows by it, and says nothing.
//
// A declared local partition adds up its counts at the top of the tree,
// app.r, as every partition does (ADR-0084). The plan writes nothing in a
// foreign partition, and the database counts nothing there, so the bounds
// hold as in a tree without a foreign table: a deletion or an update beyond
// the plan in another local partition stops the apply. A write that a
// trigger makes in a foreign partition is in no count, and the apply
// commits it (ADR-0080).
func TestApplyThroughAForeignPartitionCommand(t *testing.T) {
	// app.r_far holds the rows from 10 to 20, which far.r_far stores, and
	// app.r_mid_far, a partition of app.r_mid, those from 20 to 30, which
	// far.r_mid_far stores.
	const schema = `CREATE EXTENSION postgres_fdw;
		CREATE SERVER loop FOREIGN DATA WRAPPER postgres_fdw OPTIONS (dbname '{db}');
		CREATE USER MAPPING FOR CURRENT_USER SERVER loop OPTIONS (user '{user}');
		CREATE SCHEMA app; CREATE SCHEMA far;
		CREATE TABLE far.r_far (id int NOT NULL, v text);
		CREATE TABLE far.r_mid_far (id int NOT NULL, v text);
		CREATE TABLE app.r (id int NOT NULL, v text) PARTITION BY RANGE (id);
		CREATE TABLE app.r_local PARTITION OF app.r FOR VALUES FROM (0) TO (10);
		CREATE FOREIGN TABLE app.r_far PARTITION OF app.r FOR VALUES FROM (10) TO (20) SERVER loop OPTIONS (schema_name 'far', table_name 'r_far');
		CREATE TABLE app.r_mid PARTITION OF app.r FOR VALUES FROM (20) TO (40) PARTITION BY RANGE (id);
		CREATE FOREIGN TABLE app.r_mid_far PARTITION OF app.r_mid FOR VALUES FROM (20) TO (30) SERVER loop OPTIONS (schema_name 'far', table_name 'r_mid_far');
		CREATE TABLE app.r_side PARTITION OF app.r FOR VALUES FROM (40) TO (50) PARTITION BY RANGE (id);
		CREATE TABLE app.r_side_a PARTITION OF app.r_side FOR VALUES FROM (40) TO (50);
		ALTER TABLE ONLY app.r ADD PRIMARY KEY (id);
		ALTER TABLE ONLY app.r_mid ADD PRIMARY KEY (id);
		ALTER TABLE app.r_local ADD PRIMARY KEY (id);
		ALTER INDEX app.r_pkey ATTACH PARTITION app.r_local_pkey;
		ALTER TABLE app.r_side ADD PRIMARY KEY (id);
		ALTER INDEX app.r_pkey ATTACH PARTITION app.r_side_pkey;`
	// The foreign partition holds two rows with one value of the key, which
	// a match by the primary key of app.r would take for one.
	const stored = `INSERT INTO far.r_far VALUES (11, 'b'), (11, 'c');
		INSERT INTO far.r_mid_far VALUES (21, 'f');
		INSERT INTO app.r_local VALUES (1, 'a'), (2, 'x');
		INSERT INTO app.r_side VALUES (41, 's'), (42, 't');`
	const before = "[[1/a 2/x 11/b 11/c 21/f 41/s 42/t]]"
	const rows = `SELECT string_agg(id || '/' || v, ' ' ORDER BY id, v) FROM app.r`
	// noKey is the error of a table of the tree that can have no key, after
	// what precedes the reason, and step the advice for app.r, whose tree
	// holds local partitions besides, and for app.r_mid, which holds a
	// foreign table alone.
	const noKey = "the table holds a foreign table in its tree of partitions, and a foreign table can have no index, " +
		"so no primary key or unique key of the table can have a valid index: "
	const foreignRows = "the rows of the foreign tables of the tree where they are stored, if that is a database that kortopi can connect to"
	step := map[string]string{
		"app.r":     "declare in place of the table the partitions of its tree that neither are nor hold a foreign table, each with a key of its own, and " + foreignRows,
		"app.r_mid": "declare " + foreignRows,
	}
	planError := func(table string) string {
		return "kortopi: table " + table + " has no key that can match rows, and can have none: " + noKey + step[table] + "\n"
	}
	keyError := func(table string) string {
		return "kortopi: {settings}: key (\"id\") of table " + table + " cannot match rows, since the table has no key that can match rows, and can have none: " +
			noKey + step[table] + "\n"
	}
	note := func(table string) string {
		return "note: table " + table + " has no key that can match rows, and can have none, so its rows are sorted by all their columns, and a plan of it fails: " +
			noKey + step[table] + "\n"
	}
	const nothing = "kortopi: nothing was changed\n"
	// noPrimaryKey drops the primary key of app.r, with the keys of its
	// partitions that are attached to it, and onlyUnique gives the table a
	// unique index that ONLY makes in its place.
	const noPrimaryKey = `ALTER TABLE app.r DROP CONSTRAINT r_pkey;`
	const onlyUnique = noPrimaryKey + `CREATE UNIQUE INDEX r_id ON ONLY app.r (id);`
	const keyID = "[tables.\"app.r\"]\nkey = [\"id\"]\n"
	const declared = "id,v\n1,a\n2,x\n11,X\n21,f\n41,s\n42,t\n"
	const exported = "id,v\n1,a\n2,x\n11,b\n11,c\n21,f\n41,s\n42,t\n"
	wroteR := lines("wrote {dir}/app/r.csv (7 rows)", "Exported 1 table with 7 rows.")
	// touch is a trigger of an update of app.r_local that runs stmt.
	touch := func(stmt string) string {
		return `CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN ` + stmt + `; RETURN NULL; END $$;
			CREATE TRIGGER r_local_touch AFTER UPDATE ON app.r_local FOR EACH STATEMENT EXECUTE FUNCTION app.touch();`
	}
	updateOne := lines(
		"app.r_local (upsert, key: id)",
		"  ~ id=1  v: a -> A",
		"  0 to insert, 1 to update",
		"",
		"Plan: 0 to insert, 1 to update, 0 to delete in 1 table.",
		"The changes can fire these triggers, and the plan does not show what they do:",
		"  app.r_local: r_local_touch (UPDATE)",
	)
	// beyond is the error of counts beyond the plan, at the top of the tree.
	beyond := func(counts, causes string) string {
		return "kortopi: table app.r: the database counted " + counts + "\n" +
			"kortopi: the database deleted or updated rows beyond the plan, so the apply stops before its commit: " +
			"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger does that" + causes + ": " +
			"find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it, " +
			"or, if it changes the table on purpose, name it in allow_unplanned_changes of {settings}, as allow_unplanned_changes = [\"app.r\"]\n" +
			"kortopi: nothing was changed\n"
	}
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name, extra string
				files       map[string]string
				args        []string
				wantCode    int
				wantStdout  string
				wantStderr  string
				// wantRows holds the rows of the tree after the command,
				// which a command that stops leaves as they were, and
				// wantFiles the files that an export writes.
				wantRows  string
				wantFiles map[string]string
			}{
				{
					name:       "a plan of the partitioned table",
					files:      map[string]string{"app/r.csv": declared},
					args:       []string{"plan"},
					wantCode:   exitError,
					wantStderr: planError("app.r"),
					wantRows:   before,
				},
				{
					name:       "an apply of the partitioned table",
					files:      map[string]string{"app/r.csv": declared},
					args:       []string{"apply"},
					wantCode:   exitError,
					wantStderr: planError("app.r") + nothing,
					wantRows:   before,
				},
				{
					name:       "an export of the partitioned table",
					args:       []string{"export", "--table", "app.r"},
					wantCode:   exitOK,
					wantStdout: wroteR,
					wantStderr: note("app.r"),
					wantRows:   before,
					wantFiles:  map[string]string{"app/r.csv": exported},
				},
				{
					name:       "a plan of the partitioned table without a key",
					extra:      noPrimaryKey,
					files:      map[string]string{"app/r.csv": declared},
					args:       []string{"plan"},
					wantCode:   exitError,
					wantStderr: planError("app.r"),
					wantRows:   before,
				},
				{
					name:       "an apply of the partitioned table without a key",
					extra:      noPrimaryKey,
					files:      map[string]string{"app/r.csv": declared},
					args:       []string{"apply"},
					wantCode:   exitError,
					wantStderr: planError("app.r") + nothing,
					wantRows:   before,
				},
				{
					name:       "an export of the partitioned table without a key",
					extra:      noPrimaryKey,
					args:       []string{"export", "--table", "app.r"},
					wantCode:   exitOK,
					wantStdout: wroteR,
					wantStderr: note("app.r"),
					wantRows:   before,
					wantFiles:  map[string]string{"app/r.csv": exported},
				},
				{
					name:       "a plan of the partitioned table with a unique index of ONLY",
					extra:      onlyUnique,
					files:      map[string]string{"app/r.csv": declared},
					args:       []string{"plan"},
					wantCode:   exitError,
					wantStderr: planError("app.r"),
					wantRows:   before,
				},
				{
					name:       "an apply of the partitioned table with a unique index of ONLY",
					extra:      onlyUnique,
					files:      map[string]string{"app/r.csv": declared},
					args:       []string{"apply"},
					wantCode:   exitError,
					wantStderr: planError("app.r") + nothing,
					wantRows:   before,
				},
				{
					name:       "an export of the partitioned table with a unique index of ONLY",
					extra:      onlyUnique,
					args:       []string{"export", "--table", "app.r"},
					wantCode:   exitOK,
					wantStdout: wroteR,
					wantStderr: note("app.r"),
					wantRows:   before,
					wantFiles:  map[string]string{"app/r.csv": exported},
				},
				{
					name:       "a plan of the partitioned table with a key in the settings",
					files:      map[string]string{"app/r.csv": declared, "kortopi.toml": keyID},
					args:       []string{"plan"},
					wantCode:   exitError,
					wantStderr: keyError("app.r"),
					wantRows:   before,
				},
				{
					name:       "an apply of the partitioned table with a key in the settings",
					files:      map[string]string{"app/r.csv": declared, "kortopi.toml": keyID},
					args:       []string{"apply"},
					wantCode:   exitError,
					wantStderr: keyError("app.r") + nothing,
					wantRows:   before,
				},
				{
					// The export sorts the rows by the key, and says nothing. The order
					// of the two rows with one value of the key is open, so the file is
					// not compared.
					name:       "an export of the partitioned table with a key in the settings",
					files:      map[string]string{"kortopi.toml": keyID},
					args:       []string{"export", "--table", "app.r"},
					wantCode:   exitOK,
					wantStdout: wroteR,
					wantRows:   before,
				},
				{
					name:       "a plan of a partitioned partition that holds a foreign table alone",
					files:      map[string]string{"app/r_mid.csv": "id,v\n21,F\n"},
					args:       []string{"plan"},
					wantCode:   exitError,
					wantStderr: planError("app.r_mid"),
					wantRows:   before,
				},
				{
					name:       "an apply of a partitioned partition that holds a foreign table alone",
					files:      map[string]string{"app/r_mid.csv": "id,v\n21,F\n"},
					args:       []string{"apply"},
					wantCode:   exitError,
					wantStderr: planError("app.r_mid") + nothing,
					wantRows:   before,
				},
				{
					name:       "an export of a partitioned partition that holds a foreign table alone",
					args:       []string{"export", "--table", "app.r_mid"},
					wantCode:   exitOK,
					wantStdout: lines("wrote {dir}/app/r_mid.csv (1 row)", "Exported 1 table with 1 row."),
					wantStderr: note("app.r_mid"),
					wantRows:   before,
					wantFiles:  map[string]string{"app/r_mid.csv": "id,v\n21,f\n"},
				},
				{
					name:       "a declared foreign partition",
					files:      map[string]string{"app/r_far.csv": "id,v\n11,b\n"},
					args:       []string{"plan"},
					wantCode:   exitError,
					wantStderr: "kortopi: app.r_far is a foreign table, not a table: kortopi declares the rows of tables only, so remove its declaration\n",
					wantRows:   before,
				},
				{
					name:     "an insertion, an update, and a deletion of a local partition",
					files:    map[string]string{"app/r_local.csv": "id,v\n1,A\n3,c\n", "kortopi.toml": "[tables.\"app.r_local\"]\nmode = \"sync\"\n"},
					args:     []string{"apply", "--allow-delete"},
					wantCode: exitOK,
					wantStdout: lines(
						"app.r_local (sync, key: id)",
						"  + id=3  v=c",
						"  ~ id=1  v: a -> A",
						"  - id=2",
						"  1 to insert, 1 to update, 1 to delete",
						"",
						"Plan: 1 to insert, 1 to update, 1 to delete in 1 table.",
						"",
						"Applied: 1 inserted, 1 updated, 1 deleted.",
					),
					wantRows: "[[1/A 3/c 11/b 11/c 21/f 41/s 42/t]]",
				},
				{
					name:     "a partitioned partition that holds only local partitions",
					files:    map[string]string{"app/r_side.csv": "id,v\n41,S\n43,u\n", "kortopi.toml": "[tables.\"app.r_side\"]\nmode = \"sync\"\n"},
					args:     []string{"apply", "--allow-delete"},
					wantCode: exitOK,
					wantStdout: lines(
						"app.r_side (sync, key: id)",
						"  + id=43  v=u",
						"  ~ id=41  v: s -> S",
						"  - id=42",
						"  1 to insert, 1 to update, 1 to delete",
						"",
						"Plan: 1 to insert, 1 to update, 1 to delete in 1 table.",
						"",
						"Applied: 1 inserted, 1 updated, 1 deleted.",
					),
					wantRows: "[[1/a 2/x 11/b 11/c 21/f 41/S 43/u]]",
				},
				{
					name:       "an update beyond the plan in another local partition",
					extra:      touch(`UPDATE app.r_side_a SET v = v || '+' WHERE id = 41`),
					files:      map[string]string{"app/r_local.csv": "id,v\n1,A\n2,x\n"},
					args:       []string{"apply"},
					wantCode:   exitError,
					wantStdout: updateOne,
					wantStderr: beyond("2 updates in the transaction of the apply, and the plan has 1", ", or an action ON UPDATE of a foreign key"),
					wantRows:   before,
				},
				{
					name:       "a deletion beyond the plan in another local partition",
					extra:      touch(`DELETE FROM app.r_side_a WHERE id = 42`),
					files:      map[string]string{"app/r_local.csv": "id,v\n1,A\n2,x\n"},
					args:       []string{"apply"},
					wantCode:   exitError,
					wantStdout: updateOne,
					wantStderr: beyond("1 deletion in the transaction of the apply, and the plan has 0", ""),
					wantRows:   before,
				},
				{
					name:       "an update beyond the plan in the foreign partition",
					extra:      touch(`UPDATE app.r_far SET v = v || '+' WHERE id = 11`),
					files:      map[string]string{"app/r_local.csv": "id,v\n1,A\n2,x\n"},
					args:       []string{"apply"},
					wantCode:   exitOK,
					wantStdout: updateOne + lines("", "Applied: 0 inserted, 1 updated, 0 deleted."),
					wantRows:   "[[1/A 2/x 11/b+ 11/c+ 21/f 41/s 42/t]]",
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					// A foreign table reads its table in a session of its own,
					// which sees only what is committed.
					db.Exec(t, strings.NewReplacer("{db}", db.Name, "{user}", db.Config.User).Replace(schema)+tt.extra)
					db.Exec(t, stored)
					e := connect(t, db)
					dir := writeFiles(t, tt.files)
					code, stdout, stderr := e.command(t, append(tt.args, "--dir", dir)...)
					r := strings.NewReplacer("{settings}", filepath.Join(dir, "kortopi.toml"), "{dir}", dir)
					wantStdout, wantStderr := r.Replace(tt.wantStdout), r.Replace(tt.wantStderr)
					if code != tt.wantCode || stdout != wantStdout || stderr != wantStderr {
						t.Errorf("kortopi %s = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s",
							tt.args[0], code, stdout, stderr, tt.wantCode, wantStdout, wantStderr)
					}
					if got := fmt.Sprint(db.Query(t, rows)); got != tt.wantRows {
						t.Errorf("rows after the command: %s, want %s", got, tt.wantRows)
					}
					for name, want := range tt.wantFiles {
						if got := readFile(t, dir, name); got != want {
							t.Errorf("%s:\n%s\nwant\n%s", name, got, want)
						}
					}
				})
			}
		})
	}
}
