//go:build integration

package main

import (
	"slices"
	"testing"
)

// TestDateOfASQLFileInASessionOfPsql plans the three versions of a SQL file
// that writes a date as 01/02/2026, and runs each with psql in a session
// whose date order is DMY, as a database or a role in a country that writes
// the day first may set it (ADR-0066). kortopi reads every version in its
// own settings, as January 2, whatever the session of kortopi sets. psql
// reads the file in the settings of its session, unless the file sets them:
// a file without a SET, or with SET DateStyle = 'ISO', which sets the output
// format alone, means February 1 to it, and the plan does not show that; a
// file that sets the date order MDY means to it what the plan shows, and
// the reader accepts it.
func TestDateOfASQLFileInASessionOfPsql(t *testing.T) {
	const insert = "INSERT INTO hr.holidays (code, day) VALUES ('founding', '01/02/2026');\n"
	plan := lines(
		"hr.holidays (upsert, key: code)",
		"  + code=founding  day=2026-01-02",
		"  1 to insert, 0 to update",
		"",
		"Plan: 1 to insert, 0 to update, 0 to delete in 1 table.",
	)
	tests := []struct {
		name string
		file string
		psql string // the day that psql stores
	}{
		{name: "the output format ISO", file: "SET DateStyle = 'ISO';\n" + insert, psql: "2026-02-01"},
		{name: "no SET", file: insert, psql: "2026-02-01"},
		{name: "the date order MDY", file: "SET DateStyle = 'MDY';\n" + insert, psql: "2026-01-02"},
		{name: "ISO and MDY", file: "SET DateStyle = 'ISO, MDY';\n" + insert, psql: "2026-01-02"},
	}
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			db := srv.Database(t)
			db.Exec(t, "CREATE SCHEMA hr; CREATE TABLE hr.holidays (code text PRIMARY KEY, day date NOT NULL);")
			e := connect(t, db).withOptions("-c DateStyle=ISO,DMY")
			for _, tt := range tests {
				dir := writeFiles(t, map[string]string{"hr/holidays.sql": tt.file})
				code, stdout, stderr := e.command(t, "plan", "--dir", dir)
				checkRun(t, code, stdout, stderr, exitOK, plan)
				if got := db.Query(t, "SELECT count(*) FROM hr.holidays"); got[0][0] != "0" {
					t.Fatalf("%s: the plan left %s rows", tt.name, got[0][0])
				}

				db.Psql(t, tt.file, "PGOPTIONS=-c DateStyle=ISO,DMY")
				if got, want := db.Query(t, "SELECT day::text FROM hr.holidays"), [][]string{{tt.psql}}; !slices.EqualFunc(got, want, slices.Equal) {
					t.Errorf("%s: psql stores %v, want %v", tt.name, got, want)
				}
				db.Exec(t, "TRUNCATE hr.holidays")
			}
		})
	}
}
