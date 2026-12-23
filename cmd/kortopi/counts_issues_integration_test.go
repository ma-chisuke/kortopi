//go:build integration

package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestApplyCountsTheReportedCasesCommand runs, as the binary does, the cases
// of the issues that the check of the counts in every apply answers
// (ADR-0084), and compares the whole output and the exit status:
//
//   - issue 208: a trigger of an insert deletes the rows of another table, a
//     trigger of an update changes them, and the trigger of the insert fires
//     in an apply that also deletes a row. Each stops, and names the table.
//   - issue 142: the trigger of an earlier deletion empties a table with
//     TRUNCATE, whose rows to delete the deletion of that table then does
//     not find. The apply stops on the lock that the TRUNCATE takes.
//   - issue 159: a trigger deletes the declared rows of a table of mode
//     sync. The apply stops, and its error does not advise naming the table,
//     which would not help.
//   - issue 220: two keys ON UPDATE CASCADE reach a row, whose actions write
//     it as declared, and a trigger of the first action updates a row beyond
//     the plan once. The allowance of the actions holds the second update of
//     the row and not the one beyond the plan, so the apply stops, and names
//     the keys (ADR-0088).
//   - issue 221: the cascade of a key writes a row of a table, and the cascade
//     of a key of that table to itself then writes another row, which the
//     update of the plan writes again. The order of the updates gives that
//     row nothing, and the column of its key held another value right before
//     the update of the table, so the row gives 1 for the action, and the
//     apply, which did what its plan shows, commits (ADR-0089).
func TestApplyCountsTheReportedCasesCommand(t *testing.T) {
	const shop = `CREATE SCHEMA shop;
		CREATE TABLE shop.categories (id integer PRIMARY KEY, name text NOT NULL);
		CREATE TABLE shop.notes (id integer PRIMARY KEY, body text NOT NULL);
		INSERT INTO shop.notes VALUES (1, 'a'), (2, 'b');`
	const deleteNotes = `CREATE FUNCTION shop.fn() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN DELETE FROM shop.notes; RETURN NULL; END $$;
		CREATE TRIGGER t AFTER INSERT ON shop.categories FOR EACH ROW EXECUTE FUNCTION shop.fn();`
	const shopRows = `SELECT (SELECT string_agg(id || ':' || name, ' ' ORDER BY id) FROM shop.categories),
		(SELECT string_agg(id || ':' || body, ' ' ORDER BY id) FROM shop.notes)`
	const issue142 = `CREATE SCHEMA app;
		CREATE TABLE app.a (id integer PRIMARY KEY);
		CREATE TABLE app.b (id integer PRIMARY KEY);
		INSERT INTO app.a VALUES (1), (2);
		INSERT INTO app.b VALUES (1), (2);
		CREATE FUNCTION app.b_change_a() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN TRUNCATE app.a; RETURN NULL; END $$;
		CREATE TRIGGER b_change_a AFTER DELETE ON app.b FOR EACH STATEMENT EXECUTE FUNCTION app.b_change_a();`
	const rows142 = `SELECT (SELECT string_agg(id::text, ' ' ORDER BY id) FROM app.a), (SELECT string_agg(id::text, ' ' ORDER BY id) FROM app.b)`
	const issue159 = `CREATE SCHEMA ref;
		CREATE TABLE ref.category (code text PRIMARY KEY);
		CREATE TABLE ref.category_label (category_code text NOT NULL, lang text NOT NULL, label text NOT NULL, PRIMARY KEY (category_code, lang));
		INSERT INTO ref.category VALUES ('tea'), ('coffee');
		INSERT INTO ref.category_label VALUES ('tea', 'en', 'Tea'), ('tea', 'ja', 'お茶'), ('coffee', 'en', 'Coffee'), ('coffee', 'ja', 'コーヒー');
		CREATE FUNCTION ref.drop_labels() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN DELETE FROM ref.category_label WHERE category_code = OLD.code; RETURN OLD; END $$;
		CREATE TRIGGER category_drop_labels AFTER DELETE ON ref.category FOR EACH ROW EXECUTE FUNCTION ref.drop_labels();`
	const rows159 = `SELECT (SELECT string_agg(code, ' ' ORDER BY code) FROM ref.category),
		(SELECT string_agg(category_code || '/' || lang, ' ' ORDER BY category_code, lang) FROM ref.category_label)`
	const issue220 = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int PRIMARY KEY, first text REFERENCES app.a (code) ON UPDATE CASCADE,
			second text REFERENCES app.a (code) ON UPDATE CASCADE, note text);
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO app.b VALUES (1, 'x', 'x', 'n'), (99, 'z', 'z', 'n');
		CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN UPDATE app.b SET note = note || '+' WHERE id = 99; RETURN NULL; END $$;
		CREATE TRIGGER b_touch AFTER UPDATE OF first ON app.b FOR EACH ROW
			WHEN (OLD.first IS DISTINCT FROM NEW.first) EXECUTE FUNCTION app.touch();`
	const rows220 = `SELECT (SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a),
		(SELECT string_agg(id || '/' || first || '/' || second || '/' || note, ' ' ORDER BY id) FROM app.b)`
	const issue221 = `CREATE SCHEMA e;
		CREATE TABLE e.p (id int PRIMARY KEY, x text NOT NULL UNIQUE);
		CREATE TABLE e.r (id int PRIMARY KEY, code text UNIQUE REFERENCES e.p (x) ON UPDATE CASCADE,
			parent_code text REFERENCES e.r (code) ON UPDATE CASCADE, note text);
		INSERT INTO e.p VALUES (1, 'a');
		INSERT INTO e.r VALUES (1, 'a', NULL, 'n'), (2, NULL, 'a', 'n');`
	const rows221 = `SELECT (SELECT string_agg(id || '/' || x, ' ' ORDER BY id) FROM e.p),
		(SELECT string_agg(id || '/' || COALESCE(code, 'NULL') || '/' || COALESCE(parent_code, 'NULL') || '/' || note, ' ' ORDER BY id) FROM e.r)`
	// nameNotes is the last line of the error for shop.notes, with the
	// causes for {beyond}.
	const nameNotes = "kortopi: the database deleted or updated rows beyond the plan, so the apply stops before its commit: " +
		"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger does that{beyond}: " +
		"find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it, " +
		"or, if it changes the table on purpose, name it in allow_unplanned_changes of {settings}, as allow_unplanned_changes = [\"shop.notes\"]\n"
	deletionsBeyond := strings.ReplaceAll(nameNotes, "{beyond}", "")
	updatesBeyond := strings.ReplaceAll(nameNotes, "{beyond}", ", or an action ON UPDATE of a foreign key")
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name, schema, rows string
				files              map[string]string
				args               []string
				wantStdout         string
				wantStderr         string
				// wantRows, when it is set, holds the rows after an apply that
				// commits, with exit status 0.
				wantRows string
			}{
				{
					name:   "issue 208, a trigger of an insert that deletes the rows of another table",
					schema: shop + "INSERT INTO shop.categories VALUES (1, 'Books');" + deleteNotes, rows: shopRows,
					files: map[string]string{"shop/categories.csv": "id,name\n1,Books\n2,Games\n", "kortopi.toml": ""},
					wantStdout: lines(
						"shop.categories (upsert, key: id)",
						"  + id=2  name=Games",
						"  1 to insert, 0 to update",
						"",
						"Plan: 1 to insert, 0 to update, 0 to delete in 1 table.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  shop.categories: t (INSERT)",
					),
					wantStderr: "kortopi: table shop.notes: the database counted 2 deletions in the transaction of the apply, and the plan has 0\n" +
						deletionsBeyond + "kortopi: nothing was changed\n",
				},
				{
					name: "issue 208, a trigger of an update that changes the rows of another table",
					schema: shop + `INSERT INTO shop.categories VALUES (1, 'Old');
						CREATE FUNCTION shop.fn() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN UPDATE shop.notes SET body = 'changed'; RETURN NULL; END $$;
						CREATE TRIGGER t AFTER UPDATE ON shop.categories FOR EACH ROW EXECUTE FUNCTION shop.fn();`,
					rows:  shopRows,
					files: map[string]string{"shop/categories.csv": "id,name\n1,Books\n", "kortopi.toml": ""},
					wantStdout: lines(
						"shop.categories (upsert, key: id)",
						"  ~ id=1  name: Old -> Books",
						"  0 to insert, 1 to update",
						"",
						"Plan: 0 to insert, 1 to update, 0 to delete in 1 table.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  shop.categories: t (UPDATE)",
					),
					wantStderr: "kortopi: table shop.notes: the database counted 2 updates in the transaction of the apply, and the plan has 0\n" +
						updatesBeyond + "kortopi: nothing was changed\n",
				},
				{
					name:   "issue 208, the trigger of the insert in an apply that also deletes a row",
					schema: shop + "INSERT INTO shop.categories VALUES (1, 'Books'), (9, 'Old');" + deleteNotes, rows: shopRows,
					files: map[string]string{"shop/categories.csv": "id,name\n1,Books\n2,Games\n", "kortopi.toml": "[tables.\"shop.categories\"]\nmode = \"sync\"\n"},
					args:  []string{"--allow-delete"},
					wantStdout: lines(
						"shop.categories (sync, key: id)",
						"  + id=2  name=Games",
						"  - id=9",
						"  1 to insert, 0 to update, 1 to delete",
						"",
						"Plan: 1 to insert, 0 to update, 1 to delete in 1 table.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  shop.categories: t (INSERT)",
					),
					wantStderr: "kortopi: table shop.notes: the database counted 2 deletions in the transaction of the apply, and the plan has 0\n" +
						deletionsBeyond + "kortopi: nothing was changed\n",
				},
				{
					name: "issue 142, a TRUNCATE in the trigger of an earlier deletion", schema: issue142, rows: rows142,
					files: map[string]string{
						"app/a.csv": "id\n1\n", "app/b.csv": "id\n1\n",
						"kortopi.toml": "[tables.\"app.a\"]\nmode = \"sync\"\n\n[tables.\"app.b\"]\nmode = \"sync\"\n",
					},
					args: []string{"--allow-delete"},
					wantStdout: lines(
						"app.a (sync, key: id)",
						"  - id=2",
						"  0 to insert, 0 to update, 1 to delete",
						"",
						"app.b (sync, key: id)",
						"  - id=2",
						"  0 to insert, 0 to update, 1 to delete",
						"",
						"Plan: 0 to insert, 0 to update, 2 to delete in 2 tables.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  app.b: b_change_a (DELETE)",
					),
					// The deletion of app.a, after that of app.b, finds its row
					// gone, and goes on (ADR-0084), and the check of the relations
					// that the deletions reach finds the lock of the TRUNCATE
					// (ADR-0063).
					wantStderr: "kortopi: table app.a, whose schema decides what the deletions do, is locked in ACCESS EXCLUSIVE mode by the transaction of the apply, " +
						"which did not hold that lock before the first deletion: " +
						"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger took it while the apply ran, " +
						"as TRUNCATE, LOCK TABLE in its default mode, and many changes of the definition of a table do, " +
						"so the apply cannot tell what the transaction did to the table, and nothing was written: " +
						"find what truncates, changes, or locks table app.a, among the triggers, the rules, and the constraint triggers of that table and of others, " +
						"and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it\n" +
						"kortopi: nothing was changed\n",
				},
				{
					name: "issue 159, declared rows of a table of mode sync that a trigger deletes", schema: issue159, rows: rows159,
					files: map[string]string{
						"ref/category.csv":       "code\ntea\n",
						"ref/category_label.csv": "category_code,lang,label\ntea,en,Tea\ntea,ja,お茶\ncoffee,en,Coffee\ncoffee,ja,コーヒー\n",
						"kortopi.toml":           "[tables.\"ref.category\"]\nmode = \"sync\"\n\n[tables.\"ref.category_label\"]\nmode = \"sync\"\n",
					},
					args: []string{"--allow-delete"},
					wantStdout: lines(
						"ref.category (sync, key: code)",
						"  - code=coffee",
						"  0 to insert, 0 to update, 1 to delete",
						"",
						"Plan: 0 to insert, 0 to update, 1 to delete in 2 tables.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  ref.category: category_drop_labels (DELETE)",
						"1 table without changes is not shown.",
					),
					wantStderr: "kortopi: table ref.category_label: the database counted 2 deletions in the transaction of the apply, and the plan has 0, " +
						"and naming the table does not help, since the row is declared: remove from the declaration the rows that the trigger deletes, or change the trigger\n" +
						"kortopi: the database deleted or updated rows beyond the plan, so the apply stops before its commit: " +
						"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger does that: " +
						"find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it\n" +
						"kortopi: nothing was changed\n",
				},
				{
					name: "issue 220, a row that two keys reach, beside a trigger that writes once", schema: issue220, rows: rows220,
					files: map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/b.csv": "id,first,second,note\n1,y,y,n\n", "kortopi.toml": ""},
					wantStdout: lines(
						"app.a (upsert, key: id)",
						"  ~ id=1  code: x -> y",
						"  0 to insert, 1 to update",
						"",
						"app.b (upsert, key: id)",
						"  ~ id=1  first: x -> y  second: x -> y",
						"  0 to insert, 1 to update",
						"  1 stored row is not declared, which mode upsert does not delete",
						"",
						"Plan: 0 to insert, 2 to update, 0 to delete in 2 tables.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  app.b: b_touch (UPDATE)",
						"Not declared: 1 stored row in 1 table, which mode upsert does not delete.",
					),
					wantStderr: "kortopi: table app.b: the database counted 3 updates in the transaction of the apply, " +
						`which foreign keys "b_first_fkey" (ON UPDATE CASCADE) and "b_second_fkey" (ON UPDATE CASCADE) can make, and the plan allows from 0 to 2` + "\n" +
						"kortopi: the database deleted or updated rows beyond the plan, so the apply stops before its commit: " +
						"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger does that, or an action ON UPDATE of a foreign key: " +
						"find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it, " +
						"or, where an action ON UPDATE of a foreign key that a line names made the updates, " +
						"change the referenced key with an UPDATE of your own before the apply, which the action follows, " +
						"or, if it changes the table on purpose, name it in allow_unplanned_changes of {settings}, as allow_unplanned_changes = [\"app.b\"]\n" +
						"kortopi: nothing was changed\n",
				},
				{
					name: "issue 221, a key of the table to itself whose referenced row another action changes", schema: issue221, rows: rows221,
					files: map[string]string{"e/p.csv": "id,x\n1,b\n", "e/r.csv": "id,code,parent_code,note\n1,b,,n\n2,,b,m\n", "kortopi.toml": ""},
					wantStdout: lines(
						"e.p (upsert, key: id)",
						"  ~ id=1  x: a -> b",
						"  0 to insert, 1 to update",
						"",
						"e.r (upsert, key: id)",
						"  ~ id=1  code: a -> b",
						"  ~ id=2  parent_code: a -> b  note: n -> m",
						"  0 to insert, 2 to update",
						"",
						"Plan: 0 to insert, 3 to update, 0 to delete in 2 tables.",
						"Where the plan cannot tell what a foreign key reaches, the names of the triggers and the rules stop there.",
						"",
						"Applied: 0 inserted, 2 updated, 0 deleted.",
						"Fewer than planned: 1 row to update of e.r held its declared values already, after the other writes of the apply.",
					),
					wantRows: "[[1/b 1/b/NULL/n 2/NULL/b/m]]",
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, tt.schema)
					e := connect(t, db)
					dir := writeFiles(t, tt.files)
					before := fmt.Sprint(db.Query(t, tt.rows))
					code, stdout, stderr := e.command(t, append([]string{"apply", "--dir", dir}, tt.args...)...)
					wantStderr := strings.ReplaceAll(tt.wantStderr, "{settings}", filepath.Join(dir, "kortopi.toml"))
					wantCode, wantRows := exitError, before
					if tt.wantRows != "" {
						wantCode, wantRows = exitOK, tt.wantRows
					}
					if code != wantCode || stdout != tt.wantStdout || stderr != wantStderr {
						t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, stdout, stderr, wantCode, tt.wantStdout, wantStderr)
					}
					if got := fmt.Sprint(db.Query(t, tt.rows)); got != wantRows {
						t.Errorf("rows after the apply: %s, want %s", got, wantRows)
					}
				})
			}
		})
	}
}
