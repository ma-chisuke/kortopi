//go:build integration

package postgres

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// How PostgreSQL treats the statements that the reader skips: a plain
// session that runs a file after such a statement stores the values that a
// plan loads, which kortopi reads in its pinned settings whatever the file
// sets. The statements set the settings that change what a value means to
// the values that kortopi reads in, and search_path to paths that name no
// schema before pg_catalog, so a cast without a schema finds the type of
// pg_catalog, as kortopi finds it, also where schema s has a type of the
// same name. A path that names s before pg_catalog finds the type of s,
// which rounds 1.5 to 2, as the last check shows.
//
// The test runs only statements that the reader accepts, so it passes
// without the refusals too: the refusals themselves are the cases of
// TestParseInsertsRejectsSettings and TestRunPlanSettingOfTheValuesInASQLFile.
func TestSkippedSettingsKeepTheValues(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA s;
				CREATE DOMAIN s.float8 AS pg_catalog.numeric(10, 0);
				CREATE SCHEMA app;
				CREATE TABLE app.values (id integer PRIMARY KEY, n numeric, tags text[], at timestamptz, body xml, amount money);
			`)
			const rows = "INSERT INTO app.values (id, n, tags, at, body, amount) VALUES " +
				"(1, '1.5'::float8, '{a,NULL}', '2026-01-01 00:00:00 EST', 'text <a/>', '1.234');\n"
			// The values in the form of the pinned settings, as a plan prints them.
			const read = `SET LOCAL TimeZone = 'UTC'; SET LOCAL lc_monetary = 'C';
				SELECT n::pg_catalog.text, tags::pg_catalog.text, at::pg_catalog.text, body::pg_catalog.text, amount::pg_catalog.text FROM app.values`
			conn, err := pgx.ConnectConfig(t.Context(), db.Config)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close(context.Background()) }()
			psql := func(file string) string {
				t.Helper()
				results, err := conn.PgConn().Exec(t.Context(), "BEGIN;\n"+file+read).ReadAll()
				if _, rollback := conn.PgConn().Exec(t.Context(), "ROLLBACK").ReadAll(); err == nil {
					err = rollback
				}
				if err != nil {
					t.Fatalf("run the file in a plain session: %v\n%s", err, file)
				}
				last := results[len(results)-1].Rows
				if len(last) != 1 {
					t.Fatalf("the file stored %d rows, want 1", len(last))
				}
				values := make([]string, len(last[0]))
				for i, v := range last[0] {
					values[i] = `"` + string(v) + `"`
				}
				return `+ "1" | ` + strings.Join(values, " ")
			}

			const want = `+ "1" | "1.5" "{a,NULL}" "2026-01-01 05:00:00+00" "text <a/>" "$1.23"`
			for _, head := range []string{
				"SET search_path = s;",
				"SET search_path = pg_catalog, s;",
				"SET SCHEMA 's';",
				"SELECT pg_catalog.set_config('search_path', 's', false);",
				"SELECT pg_catalog.set_config('search_path', '', false);",
				"SET search_path TO DEFAULT;",
				"SET array_nulls = on;\nSET timezone_abbreviations = 'Default';\nSET xmloption = content;\nSET lc_monetary = 'C';",
				"SELECT pg_catalog.set_config('array_nulls', 'true', false);\nSET XML OPTION CONTENT;\nSET lc_monetary TO 'POSIX';",
			} {
				t.Run(head, func(t *testing.T) {
					file := head + "\n" + rows
					if got := psql(file); got != want {
						t.Errorf("a plain session stores %s, want %s", got, want)
					}
					dir := writeFiles(t, map[string]string{"values.sql": file})
					decl, err := declaration.Load(dir, Parser{})
					if err != nil {
						t.Fatal(err)
					}
					s := db.session(t, dir)
					checkDiff(t, s, request(t, s, decl.Tables[0], nil, config.ModeUpsert), want)
				})
			}

			// The path that the reader refuses.
			if got, want := psql("SET search_path = s, pg_catalog;\n"+rows), `+ "1" | "2" "{a,NULL}" "2026-01-01 05:00:00+00" "text <a/>" "$1.23"`; got != want {
				t.Errorf("with s before pg_catalog, a plain session stores %s, want %s", got, want)
			}
		})
	}
}
