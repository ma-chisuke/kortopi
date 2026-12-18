//go:build integration

package postgres

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// One error of the counts names every table whose counts differ, in the
// order of their schemas and names, and its last line names in the example
// of the setting only the tables that naming lets through (ADR-0084). A
// trigger of the insert into app.x deletes the row of app.log, updates the
// row of app.stat, and deletes a row of app.t, a declared table of mode
// sync: naming app.t does not help, and its line says what does. Where the
// apply leaves the row to delete of app.t in place, as without
// --allow-delete, the line says that --allow-delete helps, and it does: with
// the flag, and the two other tables named, the apply commits, and the row
// that the trigger deleted is one that the deletion found gone already.
func TestApplyNamesEveryTableBeyondThePlan(t *testing.T) {
	const schema = `CREATE SCHEMA app;
		CREATE TABLE app.t (id int PRIMARY KEY, v text);
		CREATE TABLE app.x (id int PRIMARY KEY);
		CREATE TABLE app.log (id int PRIMARY KEY);
		CREATE TABLE app.stat (id int PRIMARY KEY, n int NOT NULL);
		INSERT INTO app.t VALUES (1, 'a'), (2, 'b'), (3, 'c');
		INSERT INTO app.log VALUES (1); INSERT INTO app.stat VALUES (1, 0);
		CREATE FUNCTION app.on_insert() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN DELETE FROM app.t WHERE id = {victim}; DELETE FROM app.log; UPDATE app.stat SET n = n + 1; RETURN NEW; END $$;
		CREATE TRIGGER x_insert AFTER INSERT ON app.x FOR EACH ROW EXECUTE FUNCTION app.on_insert();`
	const rows = `SELECT string_agg(id::text, ' ' ORDER BY id) FROM app.t UNION ALL SELECT count(*)::text FROM app.x
		UNION ALL SELECT count(*)::text FROM app.log UNION ALL SELECT string_agg(n::text, ' ') FROM app.stat`
	others := "table app.log: the database counted 1 deletion in the transaction of the apply, and the plan has 0\n" +
		"table app.stat: the database counted 1 update in the transaction of the apply, and the plan has 0\n"
	last := countsBeyond + countsCauses + countsOnUpdate + findTables +
		`, or, if it changes them on purpose, name those that naming lets through in allow_unplanned_changes of {settings}, as allow_unplanned_changes = ["app.log", "app.stat"]`
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			for _, tt := range []struct {
				name   string
				victim string
				delete bool
				// named names app.log and app.stat in the settings.
				named bool
				// wantErr is the error of an apply that stops; wantRows the
				// rows after an apply that commits, and wantPrinted what it
				// prints after the commit.
				wantErr, wantRows, wantPrinted string
			}{
				{
					name: "a row that the apply leaves in place", victim: "3",
					wantErr: others + "table app.t: the database counted 1 deletion in the transaction of the apply, and the plan has 0, " +
						"and naming the table does not help, since the row is declared or left in place: remove from the declaration the rows that the trigger deletes, " +
						"or, where it deletes rows that the apply leaves in place, apply with --allow-delete, or change the trigger\n" + last,
				},
				{
					name: "a declared row, with --allow-delete", victim: "2", delete: true,
					wantErr: others + "table app.t: the database counted 2 deletions in the transaction of the apply, and the plan has 1, " +
						"and naming the table does not help, since the row is declared: remove from the declaration the rows that the trigger deletes, or change the trigger\n" + last,
				},
				{
					name: "a row that the plan deletes, with --allow-delete and the other tables named", victim: "3", delete: true, named: true,
					wantRows: "[[1 2] [1] [0] [1]]",
					wantPrinted: "\nApplied: 1 inserted, 0 updated, 0 deleted.\n" +
						"Unplanned changes in app.log, by the counts of the database: 1 deletion.\n" +
						"Unplanned changes in app.stat, by the counts of the database: 1 update.\n" +
						"Fewer than planned: 1 row to delete from app.t was gone already, after the other writes of the apply.\n",
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, strings.ReplaceAll(schema, "{victim}", tt.victim))
					dir := writeFiles(t, map[string]string{"app/t.csv": "id,v\n1,a\n2,b\n", "app/x.csv": "id\n1\n"})
					decl := &declaration.Declaration{Dir: dir, Tables: []declaration.Table{csvTable("app", "t", "id", "v"), csvTable("app", "x", "id")}}
					var unplanned []declaration.TableName
					if tt.named {
						unplanned = []declaration.TableName{tn("app", "log"), tn("app", "stat")}
					}
					settings := config.New(map[declaration.TableName]config.Table{tn("app", "t"): {Mode: config.ModeSync}}, unplanned...)
					before := fmt.Sprint(db.Query(t, rows))
					r, err := applyWith(t, db, decl, settings, apply.Options{AllowDelete: tt.delete, MaxDelete: apply.DefaultMaxDelete})
					if tt.wantErr != "" {
						want := strings.ReplaceAll(tt.wantErr, "{settings}", filepath.Join(dir, config.FileName))
						if err == nil || err.Error() != want {
							t.Fatalf("apply = %+v, %v, want the error:\n%s", r, err, want)
						}
						if got := fmt.Sprint(db.Query(t, rows)); got != before {
							t.Errorf("rows after the failed apply: %s, want %s", got, before)
						}
						return
					}
					if err != nil {
						t.Fatalf("apply error = %v", err)
					}
					var printed strings.Builder
					if err := apply.RenderSummary(&printed, r); err != nil {
						t.Fatal(err)
					}
					if printed.String() != tt.wantPrinted {
						t.Errorf("apply printed:\n%q\nwant:\n%q", printed.String(), tt.wantPrinted)
					}
					if got := fmt.Sprint(db.Query(t, rows)); got != tt.wantRows {
						t.Errorf("rows after the apply: %s, want %s", got, tt.wantRows)
					}
				})
			}
		})
	}
}
