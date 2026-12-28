//go:build integration

package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
//     row nothing, and the table held it in another version right before the
//     update of the table, so the row gives 1 for the action, and the apply,
//     which did what its plan shows, commits (ADR-0089).
//   - issue 240, items 1 to 5: a trigger takes a write away from an action
//     ON UPDATE, so the allowance of the actions leaves room, and a trigger
//     updates row 99, which the plan does not show, within it. The check of
//     the versions of the rows that the plan does not show finds row 99
//     written, and the apply stops (ADR-0090).
//   - issue 243, item 2: an event trigger rewrites the table after the first
//     write of the apply, and updates row 99 in the room that the rewrite
//     gives. The check of the storage finds the table rewritten, and the
//     apply stops (ADR-0090).
//   - issue 251, cases 1 to 3: the check of the versions holds a table of
//     15,000 to 100,000 rows that the plan does not show, on a database
//     whose temp_file_limit lets few or no temporary files be written. The
//     read finds the saved rows by their place, which needs no temporary
//     file, so the apply commits, where it stopped on the limit (ADR-0091).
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
	// The schemas of issue 240, items 1 to 5, and of issue 243, item 2, as
	// the issues give them, and the queries of their rows.
	const issue240First = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int PRIMARY KEY, first text REFERENCES app.a (code) ON UPDATE CASCADE,
			second text REFERENCES app.a (code) ON UPDATE CASCADE, note text);
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO app.b VALUES (1, 'x', 'x', 'n'), (99, 'z', 'z', 'n');
		CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN UPDATE app.b SET note = note || '+' WHERE id = 99; RETURN NULL; END $$;
		CREATE TRIGGER b_touch AFTER UPDATE OF first ON app.b FOR EACH ROW
			WHEN (OLD.first IS DISTINCT FROM NEW.first) EXECUTE FUNCTION app.touch();
		CREATE FUNCTION app.second() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN NEW.second := NEW.first; RETURN NEW; END $$;
		CREATE TRIGGER b_second BEFORE UPDATE OF first ON app.b FOR EACH ROW
			WHEN (OLD.first IS DISTINCT FROM NEW.first) EXECUTE FUNCTION app.second();`
	const rows240First = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(id || '/' || first || '/' || second || '/' || note, ' ' ORDER BY id) FROM app.b`
	const issue240Second = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int PRIMARY KEY, a_code text REFERENCES app.a (code) ON UPDATE CASCADE, note text, v text);
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO app.b VALUES (1, 'x', 'n', ''), (99, 'z', 'n', '');
		CREATE FUNCTION app.skip() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN IF NEW.note IS NOT DISTINCT FROM OLD.note THEN RETURN NULL; END IF; RETURN NEW; END $$;
		CREATE TRIGGER b_skip BEFORE UPDATE OF a_code ON app.b FOR EACH ROW
			WHEN (OLD.a_code IS DISTINCT FROM NEW.a_code) EXECUTE FUNCTION app.skip();
		CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN UPDATE app.b SET v = v || '+' WHERE id = 99; RETURN NULL; END $$;
		CREATE TRIGGER b_touch AFTER UPDATE ON app.b FOR EACH ROW
			WHEN (OLD.note IS DISTINCT FROM NEW.note) EXECUTE FUNCTION app.touch();`
	const rows240Second = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(id || '/' || a_code || '/' || note || '/' || v, ' ' ORDER BY id) FROM app.b`
	const issue240Third = `CREATE SCHEMA app;
		CREATE TABLE app.ab (id int PRIMARY KEY, code text NOT NULL, sub text NOT NULL, UNIQUE (code, sub));
		CREATE TABLE app.at (id int PRIMARY KEY, code text NOT NULL, t text NOT NULL, UNIQUE (code, t));
		CREATE TABLE app.b (id int PRIMARY KEY, a_code text, sub text, t text, note text, v text DEFAULT '',
			CONSTRAINT b_ab FOREIGN KEY (a_code, sub) REFERENCES app.ab (code, sub) ON UPDATE CASCADE,
			CONSTRAINT b_at FOREIGN KEY (a_code, t) REFERENCES app.at (code, t) ON UPDATE CASCADE);
		INSERT INTO app.ab VALUES (1, 'x', 's');
		INSERT INTO app.at VALUES (1, 'x', 'u'), (2, 'y', 'u');
		INSERT INTO app.b VALUES (1, 'x', 's', 'u', 'n'), (99, NULL, NULL, NULL, 'n');
		CREATE FUNCTION app.recode() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN NEW.code := 'y'; UPDATE app.b SET v = v || '+' WHERE id = 99; RETURN NEW; END $$;
		CREATE TRIGGER ab_recode BEFORE UPDATE ON app.ab FOR EACH ROW
			WHEN (OLD.code = 'x') EXECUTE FUNCTION app.recode();`
	const rows240Third = `SELECT string_agg(id || '/' || code || '/' || sub, ' ' ORDER BY id) FROM app.ab
		UNION ALL SELECT string_agg(id || '/' || code || '/' || t, ' ' ORDER BY id) FROM app.at
		UNION ALL SELECT string_agg(concat_ws('/', id, a_code, sub, t, note, v), ' ' ORDER BY id) FROM app.b`
	const issue240Fourth = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.c (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int NOT NULL, a_code text NOT NULL REFERENCES app.a (code) ON UPDATE CASCADE,
			c_code text REFERENCES app.c (code) ON UPDATE CASCADE, note text, v text DEFAULT '',
			PRIMARY KEY (id, a_code)) PARTITION BY LIST (a_code);
		CREATE TABLE app.b_x PARTITION OF app.b FOR VALUES IN ('x');
		CREATE TABLE app.b_rest PARTITION OF app.b DEFAULT;
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO app.c VALUES (1, 'u'), (2, 'w');
		INSERT INTO app.b (id, a_code, c_code, note) VALUES (1, 'z', 'w', 'n'), (2, 'x', 'u', 'n'), (99, 'z', 'w', 'n');
		CREATE FUNCTION app.swap() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				DELETE FROM app.b WHERE id = 2;
				INSERT INTO app.b (id, a_code, c_code, note) VALUES (50, 'z', 'w', 'n');
				UPDATE app.b SET v = v || '+' WHERE id = 99;
				RETURN NEW;
			END $$;
		CREATE TRIGGER a_swap BEFORE UPDATE ON app.a FOR EACH ROW
			WHEN (OLD.code = 'x') EXECUTE FUNCTION app.swap();`
	const rows240Fourth = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.c
		UNION ALL SELECT string_agg(concat_ws('/', id, a_code, c_code, note, v), ' ' ORDER BY id) FROM app.b`
	const issue240Fifth = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.a2 (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int PRIMARY KEY, c1 text, c2 text, note text,
			CONSTRAINT b_one FOREIGN KEY (c1) REFERENCES app.a (code) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED,
			CONSTRAINT b_two FOREIGN KEY (c2) REFERENCES app.a2 (code) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED);
		INSERT INTO app.a VALUES (1, 'x');
		INSERT INTO app.a2 VALUES (1, 'u');
		INSERT INTO app.b VALUES (1, 'x', 'u', 'n'), (99, NULL, NULL, 'n');
		CREATE FUNCTION app.early() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				UPDATE app.b SET c1 = 'q', c2 = 'r' WHERE id = 1;
				UPDATE app.b SET note = note || '+' WHERE id = 99;
				RETURN NULL;
			END $$;
		CREATE TRIGGER a_early AFTER INSERT ON app.a FOR EACH ROW EXECUTE FUNCTION app.early();`
	const rows240Fifth = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a2
		UNION ALL SELECT string_agg(concat_ws('/', id, c1, c2, note), ' ' ORDER BY id) FROM app.b`
	const issue243Second = `CREATE SCHEMA e;
		CREATE TABLE e.r (id int PRIMARY KEY, code text UNIQUE,
			parent_code text CONSTRAINT r_self REFERENCES e.r (code) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED, note text);
		INSERT INTO e.r VALUES (1, 'a', NULL, 'n'), (2, NULL, 'a', 'n'), (99, NULL, NULL, 'n');
		UPDATE e.r SET note = note WHERE id = 1;
		CREATE FUNCTION public.rw() RETURNS event_trigger LANGUAGE plpgsql AS $$
		DECLARE o oid;
		BEGIN
			SELECT objid INTO o FROM pg_event_trigger_ddl_commands() LIMIT 1;
			IF o IS NOT NULL AND EXISTS (SELECT FROM pg_catalog.pg_attribute WHERE attrelid = o AND attname = 'deleted' AND NOT attisdropped)
				AND NOT EXISTS (SELECT FROM e.r WHERE id = 99 AND note <> 'n') THEN
				ALTER TABLE e.r ALTER COLUMN parent_code TYPE text USING NULLIF(parent_code, 'a');
				UPDATE e.r SET note = note || '+' WHERE id = 99;
			END IF;
		END $$;
		CREATE EVENT TRIGGER rw ON ddl_command_end WHEN TAG IN ('CREATE TABLE AS') EXECUTE FUNCTION public.rw();`
	const rows243Second = `SELECT string_agg(concat_ws('/', id, code, parent_code, note), ' ' ORDER BY id) FROM e.r`
	// issue251 is the schema of issue 251, whose series of rows that the
	// declaration does not name ends at end, with work_mem at mem and
	// temp_file_limit at limit for the sessions of the database.
	issue251 := func(end int, mem, limit string) string {
		return fmt.Sprintf(`CREATE SCHEMA app;
			CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
			CREATE TABLE app.b (id int PRIMARY KEY, first text REFERENCES app.a (code) ON UPDATE CASCADE, note text);
			INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
			INSERT INTO app.b VALUES (1, 'x', 'n');
			INSERT INTO app.b SELECT g, NULL, 'n' FROM generate_series(1000, %d) AS g;
			ANALYZE app.b;
			DO $$ BEGIN EXECUTE format('ALTER DATABASE %%I SET work_mem = %%L', current_database(), '%s');
				EXECUTE format('ALTER DATABASE %%I SET temp_file_limit = %%L', current_database(), '%s'); END $$;`, end, mem, limit)
	}
	const rows251 = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT (SELECT string_agg(id || '/' || first || '/' || note, ' ') FROM app.b WHERE id = 1)
		UNION ALL SELECT count(*) || '/' || sum(id) FROM app.b`
	files251 := map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/b.csv": "id,first,note\n1,y,m\n"}
	// stdout251 is the output of a committed apply of issue 251 for n rows
	// that the declaration does not name.
	stdout251 := func(n int) string {
		return lines(
			"app.a (upsert, key: id)",
			"  ~ id=1  code: x -> y",
			"  0 to insert, 1 to update",
			"",
			"app.b (upsert, key: id)",
			"  ~ id=1  first: x -> y  note: n -> m",
			"  0 to insert, 1 to update",
			fmt.Sprintf("  %d stored rows are not declared, which mode upsert does not delete", n),
			"",
			"Plan: 0 to insert, 2 to update, 0 to delete in 2 tables.",
			fmt.Sprintf("Not declared: %d stored rows in 1 table, which mode upsert does not delete.", n),
			"",
			"Applied: 0 inserted, 2 updated, 0 deleted.",
		)
	}
	// nameUnshown is the last line of the error of the check of the
	// versions for {table}, with the causes for {beyond}.
	const nameUnshown = "kortopi: the database deleted or updated rows beyond the plan, so the apply stops before its commit: " +
		"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger does that{beyond}: " +
		"find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it, " +
		"or, if it changes the table on purpose, name it in allow_unplanned_changes of {settings}, as allow_unplanned_changes = [\"{table}\"]\n"
	unshownB := strings.NewReplacer("{beyond}", ", or an action ON UPDATE of a foreign key", "{table}", "app.b").Replace(nameUnshown) +
		"kortopi: nothing was changed\n"
	// rewrittenR is the last line of the error of the check of the versions
	// for e.r, which a command rewrote after the first write: it cannot tell
	// whether rows changed, and adds the step of the command.
	rewrittenR := "kortopi: the transaction of the apply changed the table in a way that keeps the apply from telling whether it deleted or updated rows " +
		"that the plan does not show, so the apply stops before its commit: " +
		"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger does that: " +
		"find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it, " +
		"or run the command that rewrites the table before or after the apply, rather than in its transaction, " +
		"or, if it changes the table on purpose, name it in allow_unplanned_changes of {settings}, as allow_unplanned_changes = [\"e.r\"]\n" +
		"kortopi: nothing was changed\n"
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
				{
					name: "issue 240, item 1, a trigger that writes the column of the second key with the update of the first action", schema: issue240First, rows: rows240First,
					files: map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/b.csv": "id,first,second,note\n1,y,y,n\n"},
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
						"  app.b: b_second (UPDATE), b_touch (UPDATE)",
						"Not declared: 1 stored row in 1 table, which mode upsert does not delete.",
					),
					wantStderr: "kortopi: table app.b: the transaction of the apply deleted or updated 1 row that the plan does not show, " +
						`within the updates that foreign keys "b_first_fkey" (ON UPDATE CASCADE) and "b_second_fkey" (ON UPDATE CASCADE) can make: ` +
						"the database counted 2 updates, and the plan allows from 0 to 2\n" + unshownB,
				},
				{
					name: "issue 240, item 2, a trigger that skips the update of the action", schema: issue240Second, rows: rows240Second,
					files: map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/b.csv": "id,a_code,note\n1,y,m\n"},
					wantStdout: lines(
						"app.a (upsert, key: id)",
						"  ~ id=1  code: x -> y",
						"  0 to insert, 1 to update",
						"",
						"app.b (upsert, key: id)",
						"  ~ id=1  a_code: x -> y  note: n -> m",
						"  0 to insert, 1 to update",
						"  1 stored row is not declared, which mode upsert does not delete",
						"",
						"Plan: 0 to insert, 2 to update, 0 to delete in 2 tables.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  app.b: b_skip (UPDATE), b_touch (UPDATE)",
						"Not declared: 1 stored row in 1 table, which mode upsert does not delete.",
					),
					wantStderr: "kortopi: table app.b: the transaction of the apply deleted or updated 1 row that the plan does not show, " +
						`within the updates that foreign key "b_a_code_fkey" (ON UPDATE CASCADE) can make: ` +
						"the database counted 2 updates, and the plan allows from 1 to 2\n" + unshownB,
				},
				{
					name: "issue 240, item 3, two keys that share a column that a trigger of the referenced table changes", schema: issue240Third, rows: rows240Third,
					files: map[string]string{"app/ab.csv": "id,sub\n1,s2\n", "app/at.csv": "id,code,t\n1,x,u2\n2,y,u\n", "app/b.csv": "id,note\n1,m\n"},
					wantStdout: lines(
						"app.ab (upsert, key: id)",
						"  ~ id=1  sub: s -> s2",
						"  0 to insert, 1 to update",
						"",
						"app.at (upsert, key: id)",
						"  ~ id=1  t: u -> u2",
						"  0 to insert, 1 to update",
						"",
						"app.b (upsert, key: id)",
						"  ~ id=1  note: n -> m",
						"  0 to insert, 1 to update",
						"  1 stored row is not declared, which mode upsert does not delete",
						"",
						"Plan: 0 to insert, 3 to update, 0 to delete in 3 tables.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  app.ab: ab_recode (UPDATE)",
						"Not declared: 1 stored row in 1 table, which mode upsert does not delete.",
					),
					wantStderr: "kortopi: table app.b: the transaction of the apply deleted or updated 1 row that the plan does not show, " +
						`within the updates that foreign keys "b_ab" (ON UPDATE CASCADE) and "b_at" (ON UPDATE CASCADE) can make: ` +
						"the database counted 3 updates, and the plan allows from 1 to 3\n" + unshownB,
				},
				{
					name:   "issue 240, item 4, a reached row to delete of two keys that a trigger deletes, beside a row that it inserts and a row that it updates",
					schema: issue240Fourth, rows: rows240Fourth,
					files: map[string]string{
						"app/a.csv": "id,code\n1,y\n2,z\n", "app/c.csv": "id,code\n1,u2\n2,w\n", "app/b.csv": "id,a_code,c_code,note\n1,z,w,m\n99,z,w,n\n",
						"kortopi.toml": "[tables.\"app.b\"]\nmode = \"sync\"\n",
					},
					args: []string{"--allow-delete"},
					wantStdout: lines(
						"app.a (upsert, key: id)",
						"  ~ id=1  code: x -> y",
						"  0 to insert, 1 to update",
						"",
						"app.b (sync, key: id, a_code)",
						"  ~ id=1  a_code=z  note: n -> m",
						"  - id=2  a_code=x",
						"  0 to insert, 1 to update, 1 to delete",
						"",
						"app.c (upsert, key: id)",
						"  ~ id=1  code: u -> u2",
						"  0 to insert, 1 to update",
						"",
						"Plan: 0 to insert, 3 to update, 1 to delete in 3 tables.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  app.a: a_swap (UPDATE)",
					),
					wantStderr: "kortopi: table app.b: the transaction of the apply deleted or updated 1 row that the plan does not show, " +
						`within the updates that foreign keys "b_a_code_fkey" (ON UPDATE CASCADE) and "b_c_code_fkey" (ON UPDATE CASCADE) can make: ` +
						"the database counted 3 updates or moves to another partition, and the plan allows from 1 to 3\n" + unshownB,
				},
				{
					name: "issue 240, item 5, one write of a trigger that changes the columns of two keys of separate groups", schema: issue240Fifth, rows: rows240Fifth,
					files: map[string]string{"app/a.csv": "id,code\n1,y\n2,t\n", "app/a2.csv": "id,code\n1,w\n", "app/b.csv": "id,c1,c2,note\n1,y,w,n\n"},
					wantStdout: lines(
						"app.a (upsert, key: id)",
						"  + id=2  code=t",
						"  ~ id=1  code: x -> y",
						"  1 to insert, 1 to update",
						"",
						"app.a2 (upsert, key: id)",
						"  ~ id=1  code: u -> w",
						"  0 to insert, 1 to update",
						"",
						"app.b (upsert, key: id)",
						"  ~ id=1  c1: x -> y  c2: u -> w",
						"  0 to insert, 1 to update",
						"  1 stored row is not declared, which mode upsert does not delete",
						"",
						"Plan: 1 to insert, 3 to update, 0 to delete in 3 tables.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  app.a: a_early (INSERT)",
						"Not declared: 1 stored row in 1 table, which mode upsert does not delete.",
					),
					wantStderr: "kortopi: table app.b: the transaction of the apply deleted or updated 1 row that the plan does not show, " +
						`within the updates that foreign keys "b_one" (ON UPDATE CASCADE) and "b_two" (ON UPDATE CASCADE) can make: ` +
						"the database counted 3 updates, and the plan allows from 1 to 3\n" + unshownB,
				},
				{
					name: "issue 243, item 2, a rewrite of the table by an event trigger, beside a counted update of another row", schema: issue243Second, rows: rows243Second,
					files: map[string]string{"e/r.csv": "id,code,parent_code,note\n1,b,,n\n2,,b,m\n"},
					wantStdout: lines(
						"e.r (upsert, key: id)",
						"  ~ id=1  code: a -> b",
						"  ~ id=2  parent_code: a -> b  note: n -> m",
						"  0 to insert, 2 to update",
						"  1 stored row is not declared, which mode upsert does not delete",
						"",
						"Plan: 0 to insert, 2 to update, 0 to delete in 1 table.",
						"The run can fire these event triggers, and the plan does not show what they do: rw (ddl_command_end).",
						"Not declared: 1 stored row in 1 table, which mode upsert does not delete.",
					),
					wantStderr: "kortopi: table e.r: the transaction of the apply rewrote the table after its first write, " +
						"as CLUSTER, TRUNCATE, ALTER TABLE ... SET TABLESPACE, and an ALTER TABLE that changes the type of a column can, " +
						"so the apply cannot tell whether it changed rows that the plan does not show\n" + rewrittenR,
				},
				{
					name:   "issue 251, case 1, 15000 rows with work_mem at its least, and no temporary file",
					schema: issue251(15999, "64kB", "0"), rows: rows251, files: files251,
					wantStdout: stdout251(15000), wantRows: "[[1/y 2/z] [1/y/m] [15001/127492501]]",
				},
				{
					name:   "issue 251, case 2, 100000 rows with the default work_mem, and no temporary file",
					schema: issue251(100999, "4MB", "0"), rows: rows251, files: files251,
					wantStdout: stdout251(100000), wantRows: "[[1/y 2/z] [1/y/m] [100001/5099950001]]",
				},
				{
					name:   "issue 251, case 3, 30000 rows with work_mem at its least, and a limit above zero",
					schema: issue251(30999, "64kB", "64kB"), rows: rows251, files: files251,
					wantStdout: stdout251(30000), wantRows: "[[1/y 2/z] [1/y/m] [30001/479985001]]",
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

// TestApplyCommitsBesideALockOfAnUndeclaredPartitionCommand runs, as the
// binary does, the items of issue 250: an apply of the declared partition
// app.b_one, whose keys reach the declared table app.a, so that the check of
// the versions holds its tree (ADR-0090), while another session holds
// app.b_two, a partition that the declaration does not name, in ACCESS
// EXCLUSIVE mode. The check reads the declared partition alone, and takes no
// lock on app.b_two (ADR-0091), so the apply commits: with --lock-timeout
// 3s, where it waited for the lock until the timeout (item 1), and where the
// other session asks for ACCESS EXCLUSIVE on app.b_one after the save, while
// an event trigger at the end of the creation of a record of the allowance
// waits for a lock that the test holds, where PostgreSQL ended the apply
// with a deadlock (item 2): the request of the other session waits for the
// commit of the apply, which waits for nothing that the session holds.
func TestApplyCommitsBesideALockOfAnUndeclaredPartitionCommand(t *testing.T) {
	const schema = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int, part text, first text, second text, note text, PRIMARY KEY (id, part)) PARTITION BY LIST (part);
		CREATE TABLE app.b_one PARTITION OF app.b FOR VALUES IN ('one');
		CREATE TABLE app.b_two PARTITION OF app.b FOR VALUES IN ('two');
		ALTER TABLE app.b_one ADD FOREIGN KEY (first) REFERENCES app.a (code) ON UPDATE CASCADE,
			ADD FOREIGN KEY (second) REFERENCES app.a (code) ON UPDATE CASCADE;
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO app.b VALUES (1, 'one', 'x', 'x', 'n'), (99, 'two', 'z', 'z', 'n');`
	// gate is the event trigger of item 2, which waits, once, at the end of
	// the creation of the temporary table with a column "deleted", for a lock
	// on public.gate.
	const gate = `CREATE TABLE public.gate ();
		CREATE FUNCTION public.at_record() RETURNS event_trigger LANGUAGE plpgsql AS $$
			BEGIN IF COALESCE(current_setting('test.at_record', true), '') = '' AND EXISTS (SELECT FROM pg_catalog.pg_event_trigger_ddl_commands() AS c
				JOIN pg_catalog.pg_attribute AS a ON a.attrelid = c.objid WHERE a.attname = 'deleted' AND NOT a.attisdropped) THEN
				PERFORM set_config('test.at_record', 'done', true); LOCK TABLE public.gate IN ACCESS SHARE MODE; END IF; END $$;
		CREATE EVENT TRIGGER at_record ON ddl_command_end WHEN TAG IN ('CREATE TABLE AS') EXECUTE FUNCTION public.at_record();`
	const rows = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(concat_ws('/', tableoid::regclass, id, part, first, second, note), ' ' ORDER BY id)
		FROM (SELECT tableoid, * FROM app.b_one UNION ALL SELECT tableoid, * FROM app.b_two) AS u`
	files := map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/b_one.csv": "id,part,first,second,note\n1,one,y,y,n\n"}
	// plan is the output of the plan, with events for the line of the event
	// trigger, and applied that of the commit.
	plan := func(events ...string) string {
		return lines(append([]string{
			"app.a (upsert, key: id)",
			"  ~ id=1  code: x -> y",
			"  0 to insert, 1 to update",
			"",
			"app.b_one (upsert, key: id, part)",
			"  ~ id=1  part=one  first: x -> y  second: x -> y",
			"  0 to insert, 1 to update",
			"",
			"Plan: 0 to insert, 2 to update, 0 to delete in 2 tables.",
		}, events...)...)
	}
	applied := lines(
		"",
		"Applied: 0 inserted, 1 updated, 0 deleted.",
		"Fewer than planned: 1 row to update of app.b_one held its declared values already, after the other writes of the apply.",
	)
	const wantRows = "[[1/y 2/z] [app.b_one/1/one/y/y/n app.b_two/99/two/z/z/n]]"
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			t.Run("item 1, a lock of another session with --lock-timeout", func(t *testing.T) {
				t.Parallel()
				db := srv.Database(t)
				db.Exec(t, schema)
				e := connect(t, db)
				dir := writeFiles(t, files)
				other := lockHolder(t, db, "LOCK TABLE app.b_two IN ACCESS EXCLUSIVE MODE")
				code, stdout, stderr := e.command(t, "apply", "--dir", dir, "--lock-timeout", "3s")
				if err := other.Rollback(context.Background()); err != nil {
					t.Error(err)
				}
				if wantStdout := plan() + applied; code != exitOK || stdout != wantStdout || stderr != "" {
					t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr empty", code, stdout, stderr, exitOK, wantStdout)
				}
				if got := fmt.Sprint(db.Query(t, rows)); got != wantRows {
					t.Errorf("rows after the apply: %s, want %s", got, wantRows)
				}
			})
			t.Run("item 2, a lock of another session that then asks for a declared partition", func(t *testing.T) {
				t.Parallel()
				db := srv.Database(t)
				db.Exec(t, schema+gate)
				e := connect(t, db)
				dir := writeFiles(t, files)
				other := lockHolder(t, db, "LOCK TABLE app.b_two IN ACCESS EXCLUSIVE MODE")
				held := lockHolder(t, db, "LOCK TABLE public.gate IN ACCESS EXCLUSIVE MODE")
				r, _ := e.start(t, nil, "apply", "--dir", dir)
				waitForKortopi(t, db, "pid IN (SELECT pid FROM pg_catalog.pg_locks WHERE NOT granted AND relation = 'public.gate'::regclass)")
				locked := make(chan error, 1)
				go func() {
					_, err := other.Exec(context.Background(), "LOCK TABLE app.b_one IN ACCESS EXCLUSIVE MODE")
					locked <- err
				}()
				const waiting = "SELECT count(*) FROM pg_catalog.pg_locks WHERE NOT granted AND relation = 'app.b_one'::regclass AND mode = 'AccessExclusiveLock'"
				for deadline := time.Now().Add(time.Minute); fmt.Sprint(db.Query(t, waiting)) != "[[1]]"; time.Sleep(20 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal("the other session does not wait for app.b_one")
					}
				}
				if err := held.Commit(context.Background()); err != nil {
					t.Fatal(err)
				}
				code := r.wait(t)
				if err := <-locked; err != nil {
					t.Errorf("the lock of app.b_one by the other session: %v", err)
				}
				if err := other.Rollback(context.Background()); err != nil {
					t.Error(err)
				}
				wantStdout := plan("The run can fire these event triggers, and the plan does not show what they do: at_record (ddl_command_end).") + applied
				if code != exitOK || r.stdout.String() != wantStdout || r.stderr.String() != "" {
					t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr empty", code, r.stdout.String(), r.stderr.String(), exitOK, wantStdout)
				}
				if got := fmt.Sprint(db.Query(t, rows)); got != wantRows {
					t.Errorf("rows after the apply: %s, want %s", got, wantRows)
				}
			})
		})
	}
}
