//go:build integration

package postgres

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// A date whose month or day is out of range in the date order MDY, as a date
// written day first can be, gets the hint of kortopi, which says to write
// dates as YYYY-MM-DD, in place of the hint of PostgreSQL to change
// DateStyle, which kortopi refuses: in a CSV file, in a SQL file, and in a
// value of on_insert. A date that is out of range in every order, as
// February 30, gets no hint from PostgreSQL, and none from kortopi.
func TestDateInAnotherOrderGetsTheHintOfKortopi(t *testing.T) {
	const hint = " (hint: kortopi reads dates in the date order MDY, as 11/19/2026 for November 19, " +
		"and a file cannot set another order: write dates as YYYY-MM-DD)"
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA ref;
				CREATE TABLE ref.holidays (day date PRIMARY KEY, name text NOT NULL, observed date);
			`)
			name := declaration.TableName{Schema: "ref", Name: "holidays"}

			for _, tt := range []struct {
				day, want string
			}{
				{"14/07/2026", `:2: column "day": date/time field value out of range: "14/07/2026"` + hint},
				{"2026-02-30", `:2: column "day": date/time field value out of range: "2026-02-30"`},
			} {
				dir := writeFiles(t, map[string]string{"ref/holidays.csv": "day,name\n" + tt.day + ",Summer day\n"})
				s := db.session(t, dir)
				err := diffError(t, s, plan.DiffRequest{Table: csvTable("ref", "holidays", "day", "name"), Key: []string{"day"}, Compare: []string{"name"}})
				if want := filepath.Join(dir, "ref", "holidays.csv") + tt.want; err.Error() != want {
					t.Errorf("the error of a CSV file =\n%s\nwant\n%s", err, want)
				}
			}

			dir := t.TempDir()
			s := db.session(t, dir)
			table := sqlTable(t, "ref", "holidays", []string{"day", "name"},
				sqlStatement{sql: "INSERT INTO ref.holidays (day, name) VALUES ('14/07/2026', 'Summer day')", table: "ref.holidays", rows: 1})
			err := diffError(t, s, plan.DiffRequest{Table: table, Key: []string{"day"}, Compare: []string{"name"}})
			if want := filepath.Join(dir, "data.sql") + `:1: date/time field value out of range: "14/07/2026"` + hint; err.Error() != want {
				t.Errorf("the error of a SQL file =\n%s\nwant\n%s", err, want)
			}

			s = db.session(t, t.TempDir())
			if _, err := s.Describe(t.Context(), []declaration.TableName{name}); err != nil {
				t.Fatal(err)
			}
			refused, err := s.CheckValues(t.Context(), name, []config.InsertValue{{Column: "observed", Value: "14/07/2026"}})
			if err != nil {
				t.Fatalf("CheckValues: %v", err)
			}
			want := []plan.RefusedValue{{Column: "observed", Reason: `date/time field value out of range: "14/07/2026"` + hint}}
			if !slices.Equal(refused, want) {
				t.Errorf("CheckValues =\n%+v\nwant\n%+v", refused, want)
			}
		})
	}
}
