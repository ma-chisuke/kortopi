//go:build integration

package main

import (
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ma-chisuke/kortopi/internal/dialect"
	"github.com/ma-chisuke/kortopi/internal/postgres"
	"github.com/ma-chisuke/kortopi/internal/postgres/pgtest"
)

// crashSource returns the dialect of PostgreSQL of a process of a test of a
// crash, with the settings and the home directory of its e2e
// (e2e.crashed).
func crashSource() (dialect.Dialect, error) {
	var settings map[string]string
	if err := json.Unmarshal([]byte(os.Getenv(crashSettings)), &settings); err != nil {
		return nil, err
	}
	return postgres.WithSettings(settings).WithHome(os.Getenv(crashHome)), nil
}

// crashed runs kortopi with args and the flags of the connection in a
// process of its own, as the binary runs, whose session ends the run as how
// says (panicking). The process takes the settings of the connection of e
// through its dialect, as a run in the process of the test does
// (ADR-0052).
func (e *e2e) crashed(t *testing.T, how string, args ...string) *crashProcess {
	t.Helper()
	settings, err := json.Marshal(e.settings)
	if err != nil {
		t.Fatal(err)
	}
	env := []string{crashSettings + "=" + string(settings), crashHome + "=" + t.TempDir()}
	return startCrashProcess(t, how, env, append(args, e.conn...)...)
}

// waitForNoSession waits until the database has no session of kortopi, and
// fails the test after a minute.
func waitForNoSession(t *testing.T, db *pgtest.DB) {
	t.Helper()
	query := "SELECT pid, state FROM pg_stat_activity WHERE datname = current_database() AND application_name = 'kortopi'"
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if len(db.Query(t, query)) == 0 {
			return
		}
	}
	t.Errorf("after kortopi exited, its sessions stay: %v", db.Query(t, query))
}

// TestCrashCommand runs kortopi in a process of its own, as the binary runs,
// and stops the run with a panic of its session at the steps that decide
// what a crash may have changed (ADR-0068). The process exits with status 1,
// never 2, also for a plan with --exit-code whose plan is not empty, and
// standard error ends with the line of the outcome: nothing was changed
// before the commit, and the outcome is not known once the commit has
// started.
//
// A panic of the goroutine of the run ends the session before the process
// ends. A panic of another goroutine ends the process, and the server ends
// the session once it notices that the connection closed: at once when the
// session waits for kortopi, and only after its statement when one runs,
// which goes on to its end. A transaction that had not committed is rolled
// back then; a commit that had started is made.
func TestCrashCommand(t *testing.T) {
	planned := lines(
		"m.status (upsert, key: code)",
		`  ~ code=paid  label: Paid -> "Paid in full"`,
		"  0 to insert, 1 to update",
		"",
		"Plan: 0 to insert, 1 to update, 0 to delete in 1 table.",
	)
	nothing := "kortopi: nothing was changed\n"
	unknown := "kortopi: " + errCommitCrashed.Error() + "\n"
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name, command, how, schema string
				// lock is what another session holds, and state the state of
				// the session of kortopi in which the test ends the run, in
				// mode input.
				lock, state          string
				wantStdout, wantTail string
				// committed is true when the commit is made.
				committed bool
			}{
				{name: "a plan with --exit-code", command: "plan", how: "panic Diff", wantTail: "kortopi: " + errPlanCrashed.Error() + "\n"},
				{name: "an apply, after a write", command: "apply", how: "panic Update", wantStdout: planned, wantTail: nothing},
				// The process ends while its session waits for it inside the
				// transaction.
				{name: "an apply, after a write, in a goroutine", command: "apply", how: "goroutine Update", wantStdout: planned, wantTail: nothing},
				{
					name: "an apply, while its write waits for a row", command: "apply", how: "input Update",
					lock: "SELECT 1 FROM m.status WHERE code = 'paid' FOR UPDATE", state: "wait_event_type = 'Lock'",
					wantStdout: planned, wantTail: nothing,
				},
				{name: "an apply, after its commit", command: "apply", how: "panic Commit", wantStdout: planned, wantTail: unknown, committed: true},
				{
					name: "an apply, while its commit waits", command: "apply", how: "input Commit", schema: atCommitTrigger,
					lock: "SELECT pg_advisory_xact_lock(4242)", state: "wait_event = 'advisory'",
					wantStdout: planned, wantTail: unknown, committed: true,
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, statusSchema+tt.schema)
					e := connect(t, db)
					dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
					var holder pgx.Tx
					if tt.lock != "" {
						holder = lockHolder(t, db, tt.lock)
					}
					args := []string{tt.command, "--dir", dir}
					if tt.command == "plan" {
						args = append(args, "--exit-code")
					}
					p := e.crashed(t, tt.how, args...)
					var pid string
					if tt.state != "" {
						pid = waitForKortopi(t, db, tt.state)
						if _, err := io.WriteString(p.stdin, "\n"); err != nil {
							t.Fatal(err)
						}
					}
					got := ended(p.wait(t))
					stderr := p.stderr.String()
					if got != "status 1" || p.stdout.String() != tt.wantStdout {
						t.Errorf("kortopi %s ended with %s, stdout\n%s\nwant status 1, stdout\n%s", tt.command, got, p.stdout.String(), tt.wantStdout)
					}
					head, stack, tail := crashReport(t, stderr)
					if head != internalError || tail != tt.wantTail || !strings.Contains(stack, "(*panickingSession).") {
						t.Errorf("stderr:\n%s\nwant\n%s<the stack of the panic>\n%s", stderr, internalError, tt.wantTail)
					}
					if pid != "" {
						// The statement goes on without kortopi, until the other
						// session lets it end.
						if rows := db.Query(t, "SELECT state FROM pg_stat_activity WHERE pid = "+pid); len(rows) != 1 || rows[0][0] != "active" {
							t.Errorf("after kortopi exited, its session %s is %v, want it active", pid, rows)
						}
						if err := holder.Rollback(t.Context()); err != nil {
							t.Fatal(err)
						}
					}
					waitForNoSession(t, db)
					want := "open=Open paid=Paid"
					if tt.committed {
						want = "open=Open paid=Paid in full"
					}
					if got := db.Query(t, "SELECT string_agg(code || '=' || label, ' ' ORDER BY code) FROM m.status"); got[0][0] != want {
						t.Errorf("rows after the crash: %v, want %s", got, want)
					}
				})
			}
		})
	}
}
