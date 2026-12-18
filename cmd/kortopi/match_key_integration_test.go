//go:build integration

package main

import (
	"context"
	"testing"
)

// TestMatchKeyDroppedDuringAnApplyCommand runs the reproduction of issue
// 226 as the binary does: another session takes a lock on the declared
// table first, the apply takes its snapshot, reads the keys of the table,
// and waits at its first read of the table, and the session then drops the
// primary key, inserts a row with the key of a declared row that the table
// lacks, and commits. The apply prints its plan, and stops before its insert
// with exit status 1 and the error of the check of the match key, where it
// used to insert the declared row beside the row of the session, and commit
// two rows with one key. The table keeps the rows of the session, and the
// next apply stops on a table without a primary key (ADR-0086). Where the
// session puts a unique index of another name on the same column in place
// of the key, the check passes, and the insert fails on that index, which
// the error takes for a unique key other than the match key, since the
// catalogs of the apply do not show it.
func TestMatchKeyDroppedDuringAnApplyCommand(t *testing.T) {
	cases := []struct {
		name, index, stderr, second string
	}{
		{
			name: "dropped",
			stderr: `kortopi: insert into table app.labels: the table has no valid unique index on the columns of its match key ("code") any more: ` +
				"another session dropped or replaced its primary key after the apply began, which the catalogs that the apply read still show, " +
				"so nothing would keep the insert from writing a row with the key of a row that the table holds: " +
				"run the apply again, and make schema changes before a run of kortopi, not during one\n" +
				"kortopi: nothing was changed\n",
			second: "kortopi: table app.labels has neither a primary key nor a unique key, and a match key must be one of them: ",
		},
		{
			name: "replaced by a unique index of another name", index: "CREATE UNIQUE INDEX labels_code ON app.labels (code)",
			stderr: `kortopi: insert into table app.labels: duplicate key value violates unique constraint "labels_code" (detail: Key (code)=(b) already exists.) ` +
				"(constraint: labels_code): another row already holds the value of a unique key other than the match key: " +
				"the row may be another declared row, another row to insert, with a declared value, a value of on_insert, " +
				"or the default of a column that the declaration does not name, or a row that another transaction wrote after the apply read the table: " +
				"change the value that the rows give the key, change or delete that row first " +
				"(declare its new value in an earlier apply, or delete it with a statement of your own), and then declare the new row, " +
				"or run the apply again, if another transaction wrote it\n" +
				"kortopi: nothing was changed\n",
			second: `kortopi: table app.labels has no primary key: name its unique key ("code") with key in [tables."app.labels"] of `,
		},
	}
	for _, srv := range eachServer(t) {
		for _, c := range cases {
			t.Run(srv.Name+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				db := srv.Database(t)
				db.Exec(t, `CREATE SCHEMA app;
					CREATE TABLE app.labels (code text PRIMARY KEY, name text);
					INSERT INTO app.labels VALUES ('a', 'Alpha');`)
				e := connect(t, db)
				dir := writeFiles(t, map[string]string{"app/labels.csv": "code,name\na,Alpha\nb,Beta\n"})
				holder := lockHolder(t, db, "LOCK TABLE app.labels IN ACCESS EXCLUSIVE MODE")
				r, _ := e.start(t, nil, "apply", "--dir", dir)
				waitForKortopi(t, db, "wait_event_type = 'Lock'")
				for _, sql := range []string{"ALTER TABLE app.labels DROP CONSTRAINT labels_pkey", c.index, "INSERT INTO app.labels VALUES ('b', 'Other')"} {
					if sql == "" {
						continue
					}
					if _, err := holder.Exec(t.Context(), sql); err != nil {
						t.Fatal(err)
					}
				}
				if err := holder.Commit(context.Background()); err != nil {
					t.Fatal(err)
				}
				wantStdout := lines(
					"app.labels (upsert, key: code)",
					"  + code=b  name=Beta",
					"  1 to insert, 0 to update",
					"",
					"Plan: 1 to insert, 0 to update, 0 to delete in 1 table.",
				)
				if code := r.wait(t); code != exitError || r.stdout.String() != wantStdout || r.stderr.String() != c.stderr {
					t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s",
						code, r.stdout.String(), r.stderr.String(), exitError, wantStdout, c.stderr)
				}
				const rows = `SELECT string_agg(l::text, ' ' ORDER BY l) FROM app.labels AS l`
				if got := db.Query(t, rows); got[0][0] != "(a,Alpha) (b,Other)" {
					t.Errorf("rows after the apply: %v, want those of the other session", got)
				}
				code, stdout, stderr := e.command(t, "apply", "--dir", dir)
				checkRun(t, code, stdout, stderr, exitError, "", c.second, "kortopi: nothing was changed\n")
				if got := db.Query(t, rows); got[0][0] != "(a,Alpha) (b,Other)" {
					t.Errorf("rows after the second apply: %v, want those of the other session", got)
				}
			})
		}
	}
}

// TestMatchKeyDroppedByTheTransactionOfAnApplyCommand runs an apply whose own
// transaction drops the primary key of the declared table, through an event
// trigger that the temporary tables of the apply fire. The apply stops
// before its insert with the error that names the transaction, and says
// where to look, and the table keeps its rows and its key (ADR-0082,
// ADR-0086).
func TestMatchKeyDroppedByTheTransactionOfAnApplyCommand(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			db := srv.Database(t)
			db.Exec(t, `CREATE SCHEMA app;
				CREATE TABLE app.labels (code text PRIMARY KEY, name text);
				INSERT INTO app.labels VALUES ('a', 'Alpha');
				CREATE FUNCTION app.drop_key() RETURNS event_trigger LANGUAGE plpgsql AS
					$$BEGIN ALTER TABLE app.labels DROP CONSTRAINT IF EXISTS labels_pkey; END$$;
				CREATE EVENT TRIGGER drop_key ON ddl_command_end WHEN TAG IN ('CREATE TABLE AS') EXECUTE FUNCTION app.drop_key();`)
			dir := writeFiles(t, map[string]string{"app/labels.csv": "code,name\na,Alpha\nb,Beta\n"})
			code, stdout, stderr := connect(t, db).command(t, "apply", "--dir", dir)
			wantStdout := lines(
				"app.labels (upsert, key: code)",
				"  + code=b  name=Beta",
				"  1 to insert, 0 to update",
				"",
				"Plan: 1 to insert, 0 to update, 0 to delete in 1 table.",
				"The run can fire these event triggers, and the plan does not show what they do: drop_key (ddl_command_end).",
			)
			wantStderr := `kortopi: insert into table app.labels: the table has no valid unique index on the columns of its match key ("code") any more: ` +
				"a trigger, a rule, or an event trigger dropped or replaced its primary key while the apply ran, " +
				"so nothing would keep the insert from writing a row with the key of a row that the table holds: " +
				"find what drops or replaces the primary key of table app.labels, among the triggers, the rules, and the constraint triggers of that table and of others, " +
				"and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it\n" +
				"kortopi: nothing was changed\n"
			if code != exitError || stdout != wantStdout || stderr != wantStderr {
				t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s",
					code, stdout, stderr, exitError, wantStdout, wantStderr)
			}
			if got := db.Query(t, `SELECT string_agg(l::text, ' ' ORDER BY l) FROM app.labels AS l`); got[0][0] != "(a,Alpha)" {
				t.Errorf("rows after the apply: %v", got)
			}
			if got := db.Query(t, `SELECT conname FROM pg_constraint WHERE conrelid = 'app.labels'::regclass AND contype = 'p'`); len(got) != 1 {
				t.Errorf("primary keys after the apply: %v, want the one that the rollback keeps", got)
			}
		})
	}
}
