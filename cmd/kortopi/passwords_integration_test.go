//go:build integration

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/postgres/pgtest"
)

// TestPasswordOfEachHostInAnApply applies deletions through a list of hosts
// whose first one, a socket that does not exist, has a line of the password
// file with a wrong password, as the binary does from the environment. The
// host that answers connects with the password of its own line, and so does
// the second connection of the apply, which the check after the deletions
// opens to that host (ADR-0048, ADR-0060). It sets the environment, so it
// does not run in parallel with other tests (ADR-0052).
func TestPasswordOfEachHostInAnApply(t *testing.T) {
	for _, srv := range pgtest.Servers() {
		t.Run(srv.Name, func(t *testing.T) {
			db := srv.Database(t)
			db.Exec(t, `CREATE SCHEMA app; CREATE TABLE app.plans (code text PRIMARY KEY); INSERT INTO app.plans VALUES ('old'), ('kept');`)
			port := strconv.Itoa(int(db.Config.Port))
			passfile := filepath.Join(t.TempDir(), "pgpass")
			content := "localhost:*:*:*:wrong\n127.0.0.1:" + port + ":" + db.Name + ":" + db.Config.User + ":" + db.Config.Password + "\n"
			if err := os.WriteFile(passfile, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, kv := range os.Environ() {
				if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "PG") {
					t.Setenv(name, "")
				}
			}
			t.Setenv("PGHOST", "/nonexistent-kortopi,127.0.0.1")
			t.Setenv("PGPORT", port)
			t.Setenv("PGUSER", db.Config.User)
			t.Setenv("PGPASSFILE", passfile)
			t.Setenv("PGSSLMODE", "disable")
			t.Setenv("PGCONNECT_TIMEOUT", "10")
			// The flags name the database alone: the hosts come from the
			// environment.
			e := &e2e{db: db, conn: []string{"--dbname", db.Name}}
			dir := writeFiles(t, map[string]string{"app/plans.csv": "code\nkept\nnew\n", "kortopi.toml": "[tables.\"app.plans\"]\nmode = \"sync\"\n"})

			code, stdout, stderr := e.command(t, "apply", "--dir", dir, "--allow-delete")
			want := lines(
				"app.plans (sync, key: code)",
				"  + code=new",
				"  - code=old",
				"  1 to insert, 0 to update, 1 to delete",
				"",
				"Plan: 1 to insert, 0 to update, 1 to delete in 1 table.",
				"",
				"Applied: 1 inserted, 0 updated, 1 deleted.",
			)
			if code != exitOK || stdout != want || stderr != "" {
				t.Errorf("kortopi apply: status %d, stdout:\n%s\nstderr:\n%s\nwant status %d and\n%s", code, stdout, stderr, exitOK, want)
			}
			if rows := db.Query(t, `SELECT string_agg(code, ',' ORDER BY code) FROM app.plans`); rows[0][0] != "kept,new" {
				t.Errorf("stored rows %v, want kept,new", rows)
			}
		})
	}
}
