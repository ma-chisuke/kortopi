//go:build integration

package postgres

import (
	"cmp"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// NULL that the statement of an apply writes into a NOT NULL column of the
// table itself names each cause that is left, with the step that tells them
// apart, and never says to declare a column that the declaration names
// (ADR-0083): the cases of issue 92, a trigger BEFORE INSERT OR UPDATE that
// writes NULL into a declared column, on an insert and on an update, and
// ON UPDATE SET NULL of a foreign key of the table to itself, which writes
// NULL into a stored row that references a row to update, also on a
// partitioned table; and the default of a column that the declaration does
// not name, which gives NULL. Nothing is changed.
func TestApplyNamesTheCausesOfNullInItsOwnTable(t *testing.T) {
	const (
		find        = "find the trigger among those that the plan names, and change it"
		referencing = "change or remove the rows that reference the rows to update first, or declare those rows with the values that they reference; " +
			"if it stops again, " + find
	)
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA app;
				CREATE FUNCTION app.dash_to_null() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					NEW.label := NULLIF(NEW.label, '-');
					RETURN NEW;
				END $$;
				CREATE TABLE app.rooms (id integer PRIMARY KEY, label text NOT NULL);
				CREATE TRIGGER rooms_dash BEFORE INSERT OR UPDATE ON app.rooms FOR EACH ROW EXECUTE FUNCTION app.dash_to_null();
				CREATE TABLE app.halls (id integer PRIMARY KEY, label text NOT NULL);
				INSERT INTO app.halls VALUES (1, 'Hall 1');
				CREATE TRIGGER halls_dash BEFORE INSERT OR UPDATE ON app.halls FOR EACH ROW EXECUTE FUNCTION app.dash_to_null();
				CREATE TABLE app.categories (
					id integer PRIMARY KEY,
					code text NOT NULL UNIQUE,
					parent_code text NOT NULL REFERENCES app.categories (code) ON UPDATE SET NULL
				);
				INSERT INTO app.categories VALUES (1, 'books', 'books'), (2, 'novels', 'books');
				CREATE TABLE app.areas (
					id integer, region integer, code text NOT NULL, parent_region integer, parent_code text NOT NULL,
					PRIMARY KEY (id, region), UNIQUE (region, code),
					FOREIGN KEY (parent_region, parent_code) REFERENCES app.areas (region, code) ON UPDATE SET NULL
				) PARTITION BY LIST (region);
				CREATE TABLE app.areas_1 PARTITION OF app.areas FOR VALUES IN (1);
				INSERT INTO app.areas VALUES (1, 1, 'top', 1, 'top'), (2, 1, 'sub', 1, 'top');
				CREATE TABLE app.notes (id integer PRIMARY KEY, body text NOT NULL DEFAULT NULLIF('x', 'x'));
			`)
			tests := []struct {
				name  string
				files map[string]string
				table declaration.Table
				mode  config.Mode
				want  string
			}{
				{
					name:  "a trigger that writes NULL on an insert",
					files: map[string]string{"app/rooms.csv": "id,label\n1,-\n"},
					table: csvTable("app", "rooms", "id", "label"),
					want: `insert into table app.rooms: null value in column "label" of relation "rooms" violates not-null constraint ` +
						"(detail: Failing row contains (1, null).)" + `: the insert wrote NULL into column "label" of table app.rooms, ` +
						"which does not allow it, through a trigger of the insert, since each row to insert gives the column a value: " + find,
				},
				{
					name:  "a trigger that writes NULL on an update",
					files: map[string]string{"app/halls.csv": "id,label\n1,-\n"},
					table: csvTable("app", "halls", "id", "label"),
					want: `update table app.halls: null value in column "label" of relation "halls" violates not-null constraint ` +
						"(detail: Failing row contains (1, null).)" + `: the update wrote NULL into column "label" of table app.halls, ` +
						"which does not allow it, through a trigger of the update, since the update writes no NULL itself, " +
						"and no foreign key of the table to itself sets the column ON UPDATE: " + find,
				},
				{
					name:  "ON UPDATE SET NULL of a foreign key of the table to itself",
					files: map[string]string{"app/categories.csv": "id,code,parent_code\n1,book,book\n"},
					table: csvTable("app", "categories", "id", "code", "parent_code"),
					mode:  config.ModeUpsert,
					want: `update table app.categories: null value in column "parent_code" of relation "categories" violates not-null constraint ` +
						"(detail: Failing row contains (2, novels, null).)" +
						`: the update wrote NULL into column "parent_code" of table app.categories, which does not allow it, ` +
						`through ON UPDATE SET NULL of foreign key "categories_parent_code_fkey" of the table to itself, in a row that references a row to update, ` +
						"or through a trigger of the update: " + referencing,
				},
				{
					name:  "ON UPDATE SET NULL of a foreign key of a partitioned table to itself",
					files: map[string]string{"app/areas.csv": "id,region,code,parent_region,parent_code\n1,1,tops,1,tops\n"},
					table: csvTable("app", "areas", "id", "region", "code", "parent_region", "parent_code"),
					mode:  config.ModeUpsert,
					want: `update table app.areas: null value in column "parent_code" of relation "areas_1" violates not-null constraint ` +
						"(detail: Failing row contains (2, 1, sub, null, null).)" +
						`: the update wrote NULL into column "parent_code" of table app.areas, which does not allow it, ` +
						`through ON UPDATE SET NULL of foreign key "areas_parent_region_parent_code_fkey" of the table to itself, in a row that references a row to update, ` +
						"or through a trigger of the update: " + referencing,
				},
				{
					name:  "a default that gives NULL",
					files: map[string]string{"app/notes.csv": "id\n1\n"},
					table: csvTable("app", "notes", "id"),
					want: `insert into table app.notes: null value in column "body" of relation "notes" violates not-null constraint ` +
						"(detail: Failing row contains (1, null).)" + `: the insert wrote NULL into column "body" of table app.notes, ` +
						"which does not allow it, through the default of the column or of its domain, since neither the declaration nor on_insert names the column, " +
						"or through a trigger of the insert: " +
						`declare the column, give it a value in on_insert of [tables."app.notes"] in {dir}kortopi.toml, or give it a default that is not NULL in the schema; ` +
						"if it stops again, " + find,
				},
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					dir := writeFiles(t, tt.files)
					s := db.applySession(t, db.Config, dir)
					req := request(t, s, tt.table, nil, cmp.Or(tt.mode, config.ModeSync))
					_, err := applyAll(t.Context(), s, []plan.DiffRequest{req}, true)
					if err == nil {
						t.Fatal("the apply succeeded, want an error")
					}
					if want := strings.ReplaceAll(tt.want, "{dir}", dir+string(filepath.Separator)); err.Error() != want {
						t.Errorf("error =\n%s\nwant\n%s", err, want)
					}
				})
			}
			got := fmt.Sprint(db.Query(t, `SELECT (SELECT count(*) FROM app.rooms), (SELECT count(*) FROM app.notes),
				(SELECT label FROM app.halls), (SELECT string_agg(code || '>' || parent_code, ' ' ORDER BY id) FROM app.categories),
				(SELECT string_agg(code || '>' || parent_code, ' ' ORDER BY id) FROM app.areas)`))
			if want := "[[0 0 Hall 1 books>books novels>books top>top sub>top]]"; got != want {
				t.Errorf("the tables after the applies = %s, want %s", got, want)
			}
		})
	}
}
