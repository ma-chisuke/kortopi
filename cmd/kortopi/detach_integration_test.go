//go:build integration

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// regionsSchema is a partitioned table of regions with two partitions, one
// row in each.
const regionsSchema = `
CREATE SCHEMA app;
CREATE TABLE app.regions (code text PRIMARY KEY, name text NOT NULL) PARTITION BY LIST (code);
CREATE TABLE app.regions_us PARTITION OF app.regions FOR VALUES IN ('us');
CREATE TABLE app.regions_eu PARTITION OF app.regions FOR VALUES IN ('eu');
INSERT INTO app.regions VALUES ('us', 'United States'), ('eu', 'EU');
`

// pendingRegions is the error of a run of work on app.regions of
// regionsSchema, with partition app.regions_us pending detach, without its
// prefix, and unchanged, what it says that the run changed, if anything.
func pendingRegions(work, unchanged string) string {
	return pendingRegion("regions_us", work, unchanged)
}

// pendingRegion is pendingRegions for the partition app.<partition>.
func pendingRegion(partition, work, unchanged string) string {
	return "partition app." + partition + " of table app.regions is pending detach: a DETACH PARTITION ... CONCURRENTLY was cancelled or failed, or has not finished yet, " +
		"and PostgreSQL leaves the rows of the partition out of table app.regions, while the catalogs still hold it as a partition" + unchanged + ": " +
		`finish the detach with ALTER TABLE "app"."regions" DETACH PARTITION "app"."` + partition + `" FINALIZE, unless it still runs, and run the ` + work + " again"
}

// TestPendingDetachCommand runs a plan, an apply, and an export of a
// partitioned table whose partition a DETACH PARTITION ... CONCURRENTLY
// that was cancelled left pending detach. PostgreSQL leaves the partition
// out of the table, while the catalogs still hold it, and the run used to
// stop on an error that said that another session detached or dropped a
// partition after the run began. The run stops on an error that names the
// partition and the statement that finishes the detach, and changes
// nothing; once the detach is finished, the run passes (ADR-0064).
func TestPendingDetachCommand(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, command := range []string{"plan", "apply", "export"} {
				t.Run(command, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, regionsSchema)
					db.LeaveDetachPending(t, "app.regions", "app.regions_us")
					e := connect(t, db)
					dir := writeFiles(t, map[string]string{"app/regions.csv": "code,name\neu,Europe\n"})
					args := []string{command, "--dir", dir}
					var want, file string
					switch command {
					case "plan":
						want = "kortopi: " + pendingRegions("plan", ": nothing was changed") + "\n"
					case "apply":
						want = "kortopi: " + pendingRegions("apply", "") + "\nkortopi: nothing was changed\n"
					case "export":
						out := t.TempDir()
						file = filepath.Join(out, "app", "regions.csv")
						args = []string{"export", "--dir", out, "--table", "app.regions"}
						want = fmt.Sprintf("kortopi: export table app.regions into %s: %s\nkortopi: no file was written\n", file, pendingRegions("export", ": nothing was changed"))
					}
					code, stdout, stderr := e.command(t, args...)
					if code != exitError || stdout != "" || stderr != want {
						t.Errorf("kortopi %s = %d, stdout\n%s\nstderr\n%s\nwant %d, no stdout, stderr\n%s", command, code, stdout, stderr, exitError, want)
					}
					if got := db.Query(t, "SELECT name FROM app.regions_eu"); got[0][0] != "EU" {
						t.Errorf("rows after the run: %v, want EU", got)
					}
					if file != "" {
						if _, err := os.Stat(file); !os.IsNotExist(err) {
							t.Errorf("the export wrote its file: %v", err)
						}
					}

					db.Exec(t, "ALTER TABLE app.regions DETACH PARTITION app.regions_us FINALIZE")
					code, _, stderr = e.command(t, args...)
					if code != exitOK || stderr != "" {
						t.Errorf("kortopi %s after the detach finished = %d, stderr\n%s", command, code, stderr)
					}
					switch command {
					case "apply":
						if got := db.Query(t, "SELECT code, name FROM app.regions"); len(got) != 1 || got[0][1] != "Europe" {
							t.Errorf("rows after the apply: %v, want eu, Europe", got)
						}
					case "export":
						if got := readFile(t, args[2], "app/regions.csv"); got != "code,name\neu,EU\n" {
							t.Errorf("the export wrote %q, want the row eu", got)
						}
					}
				})
			}
		})
	}
}

// TestPendingDetachOfAPartitionWithoutStorageCommand runs a plan of a
// partitioned table whose partition pending detach has no storage of its
// own: a partitioned partition without partitions, or a foreign table, whose
// wrapper has no handler, so that no session can read it. Such a run passed
// before ADR-0064, whose check compared the relations with storage alone, and
// PostgreSQL left the partition out of the table then as now; it stops now,
// as a run on a table with any partition pending detach does, and changes
// nothing.
func TestPendingDetachOfAPartitionWithoutStorageCommand(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name, schema string
				// export is true for a run of an export, which needs no key:
				// a table with a foreign partition can have no unique index.
				export bool
			}{
				{
					name:   "a partitioned partition without partitions",
					schema: regionsSchema + "CREATE TABLE app.regions_as PARTITION OF app.regions FOR VALUES IN ('as', 'jp') PARTITION BY LIST (code);",
				},
				{
					name: "a foreign table",
					schema: `CREATE SCHEMA app;
						CREATE TABLE app.regions (code text NOT NULL, name text NOT NULL) PARTITION BY LIST (code);
						CREATE TABLE app.regions_us PARTITION OF app.regions FOR VALUES IN ('us');
						CREATE TABLE app.regions_eu PARTITION OF app.regions FOR VALUES IN ('eu');
						INSERT INTO app.regions VALUES ('us', 'United States'), ('eu', 'EU');
						CREATE FOREIGN DATA WRAPPER unreadable;
						CREATE SERVER nowhere FOREIGN DATA WRAPPER unreadable;
						CREATE FOREIGN TABLE app.regions_as PARTITION OF app.regions FOR VALUES IN ('as', 'jp') SERVER nowhere;`,
					export: true,
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, tt.schema)
					db.LeaveDetachPending(t, "app.regions", "app.regions_as")
					e := connect(t, db)
					dir := writeFiles(t, map[string]string{"app/regions.csv": "code,name\neu,EU\nus,United States\n"})
					args := []string{"plan", "--dir", dir, "--exit-code"}
					want := "kortopi: " + pendingRegion("regions_as", "plan", ": nothing was changed") + "\n"
					if tt.export {
						out := t.TempDir()
						file := filepath.Join(out, "app", "regions.csv")
						args = []string{"export", "--dir", out, "--table", "app.regions"}
						want = "note: table app.regions has neither a primary key nor a unique key, so its rows are sorted by all their columns, and a plan of it fails: " +
							"a match key must be a primary key or a unique key of the table, so give the table one in the schema\n" +
							fmt.Sprintf("kortopi: export table app.regions into %s: %s\nkortopi: no file was written\n", file, pendingRegion("regions_as", "export", ": nothing was changed"))
					}
					code, stdout, stderr := e.command(t, args...)
					if code != exitError || stdout != "" || stderr != want {
						t.Errorf("kortopi %s = %d, stdout\n%s\nstderr\n%s\nwant %d, no stdout, stderr\n%s", args[0], code, stdout, stderr, exitError, want)
					}
				})
			}
		})
	}
}

// TestPendingDetachOfADeclaredPartitionCommand runs a plan, an apply, and
// an export of a partition that a DETACH PARTITION ... CONCURRENTLY that was
// cancelled left pending detach, declared as a table of its own. The run
// reads and writes the partition itself, whose rows it holds, so it runs as
// on any table.
func TestPendingDetachOfADeclaredPartitionCommand(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			db := srv.Database(t)
			db.Exec(t, regionsSchema)
			db.LeaveDetachPending(t, "app.regions", "app.regions_us")
			e := connect(t, db)
			dir := writeFiles(t, map[string]string{"app/regions_us.csv": "code,name\nus,USA\n"})
			for _, command := range []string{"plan", "apply"} {
				code, stdout, stderr := e.command(t, command, "--dir", dir)
				if code != exitOK || stderr != "" || !strings.Contains(stdout, `~ code=us  name: "United States" -> USA`) {
					t.Errorf("kortopi %s = %d, stdout\n%s\nstderr\n%s\nwant %d, the update of the row us, no stderr", command, code, stdout, stderr, exitOK)
				}
			}
			if got := db.Query(t, "SELECT code, name FROM app.regions_us"); len(got) != 1 || got[0][1] != "USA" {
				t.Errorf("rows after the apply: %v, want us, USA", got)
			}
			out := t.TempDir()
			code, _, stderr := e.command(t, "export", "--dir", out, "--table", "app.regions_us")
			if code != exitOK || stderr != "" {
				t.Fatalf("kortopi export = %d, stderr\n%s", code, stderr)
			}
			if got := readFile(t, out, "app/regions_us.csv"); got != "code,name\nus,USA\n" {
				t.Errorf("the export wrote %q, want the row us", got)
			}
		})
	}
}

// TestPendingDetachOfAReferencingTableCommand runs a plan and an apply that
// delete a row that a partitioned table references, whose partition that
// holds the referencing row a DETACH PARTITION ... CONCURRENTLY that was
// cancelled left pending detach. The walk of the deletions reads the
// referencing table, which the declaration does not hold, and stops on the
// error of the pending detach, where it used to say that another session
// detached or dropped a partition after the run began (ADR-0064). It does so
// whatever the action ON DELETE of the key: a key that cascades, whose
// deletions the walk counts, and a key that refuses the deletion, whose
// references it counts.
func TestPendingDetachOfAReferencingTableCommand(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct{ command, action string }{
				{"plan", "CASCADE"}, {"apply", "CASCADE"},
				{"plan", "NO ACTION"}, {"apply", "NO ACTION"},
				{"plan", "RESTRICT"}, {"apply", "RESTRICT"},
			} {
				command := tt.command
				t.Run(command+", ON DELETE "+tt.action, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, `
						CREATE SCHEMA m;
						CREATE TABLE m.country (code text PRIMARY KEY);
						INSERT INTO m.country VALUES ('JP'), ('FR');
						CREATE TABLE m.city (id int, country text NOT NULL REFERENCES m.country ON DELETE `+tt.action+`, PRIMARY KEY (id, country)) PARTITION BY LIST (country);
						CREATE TABLE m.city_jp PARTITION OF m.city FOR VALUES IN ('JP');
						CREATE TABLE m.city_fr PARTITION OF m.city FOR VALUES IN ('FR');
						INSERT INTO m.city VALUES (1, 'JP'), (2, 'FR');
					`)
					db.LeaveDetachPending(t, "m.city", "m.city_fr")
					e := connect(t, db)
					dir := writeFiles(t, map[string]string{
						"m/country.csv": "code\nJP\n",
						"kortopi.toml":  "[tables.\"m.country\"]\nmode = \"sync\"\n",
					})
					args := []string{command, "--dir", dir}
					unchanged, last := ": nothing was changed", ""
					if command == "apply" {
						args = append(args, "--allow-delete")
						unchanged, last = "", "kortopi: nothing was changed\n"
					}
					want := "kortopi: follow the foreign keys that reference the rows to delete: partition m.city_fr of table m.city is pending detach: " +
						"a DETACH PARTITION ... CONCURRENTLY was cancelled or failed, or has not finished yet, " +
						"and PostgreSQL leaves the rows of the partition out of table m.city, while the catalogs still hold it as a partition" + unchanged + ": " +
						`finish the detach with ALTER TABLE "m"."city" DETACH PARTITION "m"."city_fr" FINALIZE, unless it still runs, and run the ` + command + " again\n" + last
					code, stdout, stderr := e.command(t, args...)
					if code != exitError || stdout != "" || stderr != want {
						t.Errorf("kortopi %s = %d, stdout\n%s\nstderr\n%s\nwant %d, no stdout, stderr\n%s", command, code, stdout, stderr, exitError, want)
					}
					if got := db.Query(t, "SELECT count(*) FROM m.country"); got[0][0] != "2" {
						t.Errorf("rows after the run: %v, want 2", got)
					}
				})
			}
		})
	}
}

// TestDetachBegunDuringARunCommand runs a plan that holds a lock on a
// partition of the declared table when a DETACH PARTITION ... CONCURRENTLY of
// that partition begins: the plan has taken its snapshot and, in its read of
// the catalogs, which reads the partitions of the table with
// pg_partition_tree, a lock on that partition, and waits for a lock on the
// other partition, which another session holds. The detach marks the
// partition pending, and waits for the transactions that hold a lock on the
// table, and then for those that hold one on the partition, the plan among
// them; the plan then reads the table. The snapshot of the plan does not show
// the partition pending, and PostgreSQL leaves it in the table for that
// snapshot, so the plan reads all the rows of the table, as its snapshot holds
// them, and finds no difference; the detach finishes once the plan has ended
// (ADR-0064). A detach that begins before the plan holds such a lock does not
// wait for it, and the plan stops (TestDetachConcurrentlyBeforeTheFirstLock in
// internal/postgres).
func TestDetachBegunDuringARunCommand(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			db := srv.Database(t)
			db.Exec(t, regionsSchema)
			e := connect(t, db)
			dir := writeFiles(t, map[string]string{"app/regions.csv": "code,name\neu,EU\nus,United States\n"})
			holder := lockHolder(t, db, "LOCK TABLE app.regions_eu IN ACCESS EXCLUSIVE MODE")
			r, _ := e.start(t, nil, "plan", "--dir", dir, "--exit-code", "--lock-timeout", "1m")
			waitForKortopi(t, db, "wait_event_type = 'Lock'")
			detacher, err := pgx.ConnectConfig(t.Context(), db.Config)
			if err != nil {
				t.Fatal(err)
			}
			// A test that fails before the detach ends cancels it, and closes
			// the connection once it has ended.
			ctx, stop := context.WithCancel(context.Background())
			ended := make(chan struct{})
			detached := make(chan error, 1)
			t.Cleanup(func() {
				stop()
				<-ended
				_ = detacher.Close(context.Background())
			})
			go func() {
				defer close(ended)
				_, err := detacher.Exec(ctx, "ALTER TABLE app.regions DETACH PARTITION app.regions_us CONCURRENTLY")
				detached <- err
			}()
			// The detach has marked the partition, and waits for a lock: for
			// the plan, which holds one on the partition.
			for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
				if len(db.Query(t, `SELECT 1 FROM pg_inherits WHERE inhrelid = 'app.regions_us'::regclass AND inhdetachpending
					AND EXISTS (SELECT FROM pg_stat_activity
						WHERE datname = current_database() AND query LIKE 'ALTER TABLE app.regions DETACH%' AND wait_event_type = 'Lock')`)) == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the detach did not mark the partition pending and wait")
				}
			}
			if got := db.Query(t, `SELECT l.mode FROM pg_locks AS l JOIN pg_stat_activity AS a ON a.pid = l.pid
				WHERE a.datname = current_database() AND a.application_name = 'kortopi' AND l.relation = 'app.regions_us'::regclass AND l.granted`); len(got) == 0 {
				t.Fatal("the plan holds no lock on app.regions_us while the detach waits")
			}
			if err := holder.Rollback(t.Context()); err != nil {
				t.Fatal(err)
			}
			code := r.wait(t)
			checkRun(t, code, r.stdout.String(), r.stderr.String(), exitOK, "No changes. The database matches the declaration.\n")
			select {
			case err := <-detached:
				if err != nil {
					t.Errorf("the detach: %v", err)
				}
			case <-time.After(time.Minute):
				t.Error("the detach did not finish after the plan")
			}
		})
	}
}
