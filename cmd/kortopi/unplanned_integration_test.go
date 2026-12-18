//go:build integration

package main

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestApplyUnplannedChangesCommand runs the case of issue 51 as the binary
// does, against each version: a trigger of the deletion of a category
// deletes its labels, which no foreign key links, and updates a count of
// categories (ADR-0051).
//
//   - Without allow_unplanned_changes, the apply stops on the labels, with an
//     error that names the table and the setting, and nothing changes.
//   - With it, a plan says which tables may change beyond it, also as SQL,
//     whose status with --exit-code stays that of a plan with changes; an
//     apply whose limit the labels pass stops before its commit; and an
//     apply within the limit commits, says what the trigger did, and the
//     database holds what it said.
func TestApplyUnplannedChangesCommand(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			db := srv.Database(t)
			db.Exec(t, `CREATE SCHEMA shop;
				CREATE TABLE shop.categories (code text PRIMARY KEY, name text NOT NULL);
				CREATE TABLE shop.category_labels (code text NOT NULL, lang text NOT NULL, label text NOT NULL, PRIMARY KEY (code, lang));
				CREATE TABLE shop.totals (id integer PRIMARY KEY, categories integer NOT NULL);
				INSERT INTO shop.categories VALUES ('books', 'Books'), ('games', 'Games');
				INSERT INTO shop.category_labels VALUES ('books', 'en', 'Books'), ('games', 'en', 'Games'), ('games', 'fr', 'Jeux');
				INSERT INTO shop.totals VALUES (1, 2);
				CREATE FUNCTION shop.forget_category() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					DELETE FROM shop.category_labels WHERE code = OLD.code;
					UPDATE shop.totals SET categories = categories - 1 WHERE id = 1;
					RETURN OLD;
				END
				$$;
				CREATE TRIGGER forget_category AFTER DELETE ON shop.categories
					FOR EACH ROW EXECUTE FUNCTION shop.forget_category();`)
			e := connect(t, db)
			rows := func() []string {
				var got []string
				for _, r := range db.Query(t, `SELECT 'categories ' || string_agg(code, ' ' ORDER BY code) FROM shop.categories
					UNION ALL SELECT 'labels ' || string_agg(code || '/' || lang, ' ' ORDER BY code, lang) FROM shop.category_labels
					UNION ALL SELECT 'totals ' || string_agg(categories::text, ' ') FROM shop.totals`) {
					got = append(got, r[0])
				}
				return got
			}
			before := []string{"categories books games", "labels books/en games/en games/fr", "totals 2"}
			if got := rows(); !slices.Equal(got, before) {
				t.Fatalf("rows before the apply: %v", got)
			}
			declared := map[string]string{"shop/categories.csv": "code,name\nbooks,Books\n"}
			sync := "[tables.\"shop.categories\"]\nmode = \"sync\"\n"
			planText := lines(
				"shop.categories (sync, key: code)",
				"  - code=games",
				"  0 to insert, 0 to update, 1 to delete",
				"",
				"Plan: 0 to insert, 0 to update, 1 to delete in 1 table.",
			)
			// The plan names the trigger that changes the other tables
			// (ADR-0081).
			names := lines(
				"The changes can fire these triggers, and the plan does not show what they do:",
				"  shop.categories: forget_category (DELETE)",
			)

			without := writeFiles(t, with(declared, map[string]string{"kortopi.toml": sync}))
			code, stdout, stderr := runTest(t, append([]string{"apply", "--dir", without, "--allow-delete"}, e.conn...), e.dialects(t))
			checkRun(t, code, stdout, stderr, exitError, planText+names,
				"kortopi: table shop.category_labels: the database counted 2 deletions in the transaction of the apply, and the plan has 0\n"+
					"kortopi: table shop.totals: the database counted 1 update in the transaction of the apply, and the plan has 0\n"+
					"kortopi: the database deleted or updated rows beyond the plan, so the apply stops before its commit: "+
					"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger does that, or an action ON UPDATE of a foreign key: "+
					"find what changes these tables, among the triggers, the rules, and the event triggers that the plan names, and change it, "+
					"or, if it changes them on purpose, name them in allow_unplanned_changes of "+filepath.Join(without, "kortopi.toml")+
					`, as allow_unplanned_changes = ["shop.category_labels", "shop.totals"]`+"\n"+
					"kortopi: nothing was changed\n")
			if got := rows(); !slices.Equal(got, before) {
				t.Errorf("rows after the apply without the setting: %v, want %v", got, before)
			}

			dir := writeFiles(t, with(declared, map[string]string{
				"kortopi.toml": "allow_unplanned_changes = [\"shop.category_labels\", \"shop.totals\", \"shop.archive\"]\n\n" + sync,
			}))
			planWith := planText + lines(
				"The writes may also delete, update, or insert rows of shop.category_labels and shop.totals beyond what the plan shows, "+
					"which allow_unplanned_changes in kortopi.toml allows.",
				"The database has no table shop.archive, which allow_unplanned_changes in kortopi.toml names.",
			) + names
			code, stdout, stderr = runTest(t, append([]string{"plan", "--dir", dir, "--exit-code"}, e.conn...), e.dialects(t))
			checkRun(t, code, stdout, stderr, exitChanges, planWith)
			code, stdout, stderr = runTest(t, append([]string{"plan", "--dir", dir, "--format", "sql"}, e.conn...), e.dialects(t))
			checkRun(t, code, stdout, stderr, exitOK, stdout)
			if want := "-- It is the difference at the moment of the plan: 0 to insert, 0 to update, 1 to delete in 1 table.\n" +
				"-- The writes may also delete, update, or insert rows of shop.category_labels and shop.totals beyond what the plan shows, " +
				"which allow_unplanned_changes in kortopi.toml allows.\n" +
				"-- The database has no table shop.archive, which allow_unplanned_changes in kortopi.toml names.\n" +
				"-- The script does not check or report what its writes change beyond the plan; an apply reports it, and counts its deletions against --max-delete.\n" +
				"-- The changes can fire these triggers, and the plan does not show what they do:\n" +
				"--   shop.categories: forget_category (DELETE)\n" +
				"-- The names are those of a session whose session_replication_role is origin.\n" +
				"-- Run the statements in one transaction.\n"; !strings.Contains(stdout, want) {
				t.Errorf("plan as SQL:\n%s\nwant it to hold\n%s", stdout, want)
			}

			code, stdout, stderr = runTest(t, append([]string{"apply", "--dir", dir, "--allow-delete", "--max-delete", "2"}, e.conn...), e.dialects(t))
			checkRun(t, code, stdout, stderr, exitError, planWith,
				"kortopi: the deletions of the apply come to 3, more than the limit of 2: 1 row of shop.categories to delete, "+
					"and 2 deletions beyond the plan in tables that allow_unplanned_changes names, by the counts of the database (2 in shop.category_labels), "+
					"so the apply stops before its commit: a count of the database can exceed the rows that are gone, "+
					"since it holds what a block of a trigger rolled back and both halves of a move between partitions: "+
					"check the triggers and the rules that delete rows of these tables, and if the deletions are right, raise the limit with --max-delete 3\n"+
					"kortopi: nothing was changed\n")
			if got := rows(); !slices.Equal(got, before) {
				t.Errorf("rows after the apply beyond its limit: %v, want %v", got, before)
			}

			code, stdout, stderr = runTest(t, append([]string{"apply", "--dir", dir, "--allow-delete"}, e.conn...), e.dialects(t))
			checkRun(t, code, stdout, stderr, exitOK, planWith+lines(
				"",
				"Applied: 0 inserted, 0 updated, 1 deleted.",
				"Unplanned changes in shop.category_labels, by the counts of the database: 2 deletions.",
				"Unplanned changes in shop.totals, by the counts of the database: 1 update.",
			))
			if got, want := rows(), []string{"categories books", "labels books/en", "totals 1"}; !slices.Equal(got, want) {
				t.Errorf("rows after the apply: %v, want %v", got, want)
			}
			code, stdout, stderr = runTest(t, append([]string{"plan", "--dir", dir, "--exit-code"}, e.conn...), e.dialects(t))
			checkRun(t, code, stdout, stderr, exitOK, "No changes. The database matches the declaration.\n")
		})
	}
}

// TestApplyLimitsTheDeletionsBeyondThePlan runs, as the binary does,
// applies without --allow-delete whose insert fires a trigger that deletes
// the labels of a category, in a table that allow_unplanned_changes names
// (ADR-0084). The deletions beyond the plan that the database counts there
// count against --max-delete: a limit below them stops the apply before its
// commit, and nothing changes, and a limit that holds them, or the default
// one, lets it commit. --max-delete without --allow-delete is valid where
// the settings name a table, and an error of the flags where they do not,
// which the apply reports before it connects.
func TestApplyLimitsTheDeletionsBeyondThePlan(t *testing.T) {
	const schema = `CREATE SCHEMA shop;
		CREATE TABLE shop.categories (code text PRIMARY KEY, name text NOT NULL);
		CREATE TABLE shop.category_labels (code text NOT NULL, lang text NOT NULL, label text NOT NULL, PRIMARY KEY (code, lang));
		INSERT INTO shop.categories VALUES ('books', 'Books');
		INSERT INTO shop.category_labels VALUES ('games', 'en', 'Games'), ('games', 'fr', 'Jeux');
		CREATE FUNCTION shop.relabel() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN DELETE FROM shop.category_labels WHERE code = NEW.code; RETURN NULL; END $$;
		CREATE TRIGGER relabel AFTER INSERT ON shop.categories FOR EACH ROW EXECUTE FUNCTION shop.relabel();`
	const rows = `SELECT (SELECT string_agg(code, ' ' ORDER BY code) FROM shop.categories),
		(SELECT string_agg(code || '/' || lang, ' ' ORDER BY code, lang) FROM shop.category_labels)`
	planned := lines(
		"shop.categories (upsert, key: code)",
		"  + code=games  name=Games",
		"  1 to insert, 0 to update",
		"",
		"Plan: 1 to insert, 0 to update, 0 to delete in 1 table.",
		"The writes may also delete, update, or insert rows of shop.category_labels beyond what the plan shows, which allow_unplanned_changes in kortopi.toml allows.",
		"The changes can fire these triggers, and the plan does not show what they do:",
		"  shop.categories: relabel (INSERT)",
	)
	committed := planned + lines(
		"",
		"Applied: 1 inserted, 0 updated, 0 deleted.",
		"Unplanned changes in shop.category_labels, by the counts of the database: 2 deletions.",
	)
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name                   string
				named                  bool
				args                   []string
				wantCode               int
				wantStdout, wantStderr string
			}{
				{
					name: "a limit below the deletions beyond the plan", named: true, args: []string{"--max-delete", "1"},
					wantCode: exitError, wantStdout: planned,
					wantStderr: "kortopi: the deletions of the apply come to 2, more than the limit of 1: " +
						"2 deletions beyond the plan in tables that allow_unplanned_changes names, by the counts of the database (2 in shop.category_labels), " +
						"so the apply stops before its commit: a count of the database can exceed the rows that are gone, " +
						"since it holds what a block of a trigger rolled back and both halves of a move between partitions: " +
						"check the triggers and the rules that delete rows of these tables, and if the deletions are right, raise the limit with --max-delete 2\n" +
						"kortopi: nothing was changed\n",
				},
				{name: "a limit that holds them", named: true, args: []string{"--max-delete", "2"}, wantCode: exitOK, wantStdout: committed},
				{name: "the default limit", named: true, wantCode: exitOK, wantStdout: committed},
				{
					name: "a limit without a table of the setting", args: []string{"--max-delete", "2"}, wantCode: exitError,
					wantStderr: "kortopi: flag --max-delete needs --allow-delete, or a table that allow_unplanned_changes of {settings} names, " +
						"without either of which the limit has no effect: an apply without --allow-delete deletes no row of its plan, " +
						"and counts against the limit only the deletions beyond the plan in the tables of the setting: " +
						"add --allow-delete, or remove --max-delete\n\n" + applyUsage,
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, schema)
					e := connect(t, db)
					settings := ""
					if tt.named {
						settings = `allow_unplanned_changes = ["shop.category_labels"]` + "\n"
					}
					dir := writeFiles(t, map[string]string{"shop/categories.csv": "code,name\nbooks,Books\ngames,Games\n", "kortopi.toml": settings})
					before := fmt.Sprint(db.Query(t, rows))
					code, stdout, stderr := e.command(t, append([]string{"apply", "--dir", dir}, tt.args...)...)
					wantStderr := strings.ReplaceAll(tt.wantStderr, "{settings}", filepath.Join(dir, "kortopi.toml"))
					if code != tt.wantCode || stdout != tt.wantStdout || stderr != wantStderr {
						t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, stdout, stderr, tt.wantCode, tt.wantStdout, wantStderr)
					}
					want := before
					if tt.wantCode == exitOK {
						want = "[[books games NULL]]"
					}
					if got := fmt.Sprint(db.Query(t, rows)); got != want {
						t.Errorf("rows after the apply: %s, want %s", got, want)
					}
				})
			}
		})
	}
}
