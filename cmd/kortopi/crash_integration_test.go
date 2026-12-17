//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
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
// says (panicking), and which holds as it exits (crashHold). The process
// takes the settings of the connection of e through its dialect, as a run in
// the process of the test does (ADR-0052).
func (e *e2e) crashed(t *testing.T, how string, args ...string) *crashProcess {
	t.Helper()
	env := append(e.processEnv(t), crashHold+"=1")
	return startCrashProcess(t, how, env, nil, append(args, e.conn...)...)
}

// processEnv returns the variables of the environment that give a process
// of the test binary that runs as kortopi the settings of the connection of
// e, and a home directory of the test (crashSource).
func (e *e2e) processEnv(t *testing.T) []string {
	t.Helper()
	settings, err := json.Marshal(e.settings)
	if err != nil {
		t.Fatal(err)
	}
	return []string{crashSettings + "=" + string(settings), crashHome + "=" + t.TempDir()}
}

// sessionsOfKortopi is the query of the sessions of kortopi on the database.
const sessionsOfKortopi = "SELECT pid, state FROM pg_stat_activity WHERE datname = current_database() AND application_name = 'kortopi'"

// waitForNoSession waits until the database has no session of kortopi, and
// fails the test after a minute.
func waitForNoSession(t *testing.T, db *pgtest.DB) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if len(db.Query(t, sessionsOfKortopi)) == 0 {
			return
		}
	}
	t.Errorf("the sessions of kortopi stay: %v", db.Query(t, sessionsOfKortopi))
}

// TestCrashCommand runs kortopi in a process of its own, as the binary runs,
// and stops the run with a panic of its session at the steps that decide
// what a crash may have changed (ADR-0068). The process exits with status 1,
// never 2, also for a plan with --exit-code whose plan is not empty, and
// standard error ends with the line of the outcome: nothing was changed
// before the commit, and the outcome is not known once the commit has
// started.
//
// The process holds as it exits, and the test looks at the server
// meanwhile. A panic of the goroutine of the run closes the session before
// the report, so the server has no session of kortopi by then. A panic of
// another goroutine ends the process with the session open, and the server
// ends it once it notices that the connection closed: at once when the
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
	// unknown names the session of the apply and its transaction, which the
	// session read right before it sent the commit (ADR-0069): the test
	// fills them in.
	unknown := "kortopi: commit the apply: the commit got no answer from the database, so it is not known whether the changes were made: " +
		"run kortopi plan to see the state of the database once the session of the apply has ended its commit on the server, as a plan does not see the changes before: " +
		"the session is pid %s in pg_stat_activity, and SELECT pg_xact_status('%s') on that server tells what became of its transaction: committed, aborted, or in progress, " +
		"unless the server has restarted or failed over since: the pid and the ID can then name another session and another transaction, and only a plan tells " +
		"(cause: kortopi stopped on an internal error after the commit had started)\n"
	named := regexp.MustCompile(`the session is pid (\d+) in pg_stat_activity, and SELECT pg_xact_status\('(\d+)'\)`)
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name, command, how, schema string
				// lock is what another session holds, and state the state of
				// the session of kortopi in which the test ends the run, in
				// mode input.
				lock, state string
				// standby makes the commit wait for a synchronous standby
				// that does not exist, on a server of its own, until the test
				// cancels the wait.
				standby              bool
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
					// A constraint trigger deferred to the commit runs before
					// the checks of the apply (ADR-0084), so the commit waits
					// for a synchronous standby instead.
					name: "an apply, while its commit waits", command: "apply", how: "input Commit", standby: true, state: "wait_event = 'SyncRep'",
					wantStdout: planned, wantTail: unknown, committed: true,
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					if tt.standby {
						// The setting is one of the whole server.
						db = srv.Start(t, "-c", "synchronous_standby_names=nobody").Database(t)
					}
					db.Exec(t, statusSchema+tt.schema)
					e := connect(t, db)
					if tt.standby {
						// The session of the apply asks for the wait, which the
						// servers of the tests leave off.
						e = e.withOptions("-c synchronous_commit=on")
					}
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
					var pid, xid string
					if tt.state != "" {
						pid = waitForKortopi(t, db, tt.state)
						xid = db.Query(t, "SELECT coalesce(backend_xid::text, '') FROM pg_stat_activity WHERE pid = "+pid)[0][0]
						if _, err := io.WriteString(p.stdin, "\n"); err != nil {
							t.Fatal(err)
						}
					}
					p.stdout.waitFor(t, "exiting\n")
					if strings.HasPrefix(tt.how, "panic ") {
						waitForNoSession(t, db)
					} else if rows := db.Query(t, sessionsOfKortopi); len(rows) == 0 {
						t.Error("the session of kortopi closed before the process ended")
					}
					if _, err := io.WriteString(p.stdin, "\n"); err != nil {
						t.Fatal(err)
					}
					got := ended(p.wait(t))
					stderr := p.stderr.String()
					if wantStdout := tt.wantStdout + "exiting\n"; got != "status 1" || p.stdout.String() != wantStdout {
						t.Errorf("kortopi %s ended with %s, stdout\n%s\nwant status 1, stdout\n%s", tt.command, got, p.stdout.String(), wantStdout)
					}
					head, stack, tail := crashReport(t, stderr)
					wantTail := tt.wantTail
					if wantTail == unknown {
						// A session that the test did not see waiting had
						// ended its commit by then, and has gone: the test
						// takes what the line names, and checks below that
						// the transaction committed.
						namedPID, namedXID := pid, xid
						if pid == "" {
							if m := named.FindStringSubmatch(tail); m != nil {
								namedPID, namedXID = m[1], m[2]
							}
						}
						xid = namedXID
						wantTail = fmt.Sprintf(unknown, namedPID, namedXID)
					}
					if head != internalError || tail != wantTail || !strings.Contains(stack, "(*panickingSession).") {
						t.Errorf("stderr:\n%s\nwant\n%s<the stack of the panic>\n%s", stderr, internalError, wantTail)
					}
					if pid != "" {
						// The statement goes on without kortopi, until the other
						// session lets it end.
						if rows := db.Query(t, "SELECT state FROM pg_stat_activity WHERE pid = "+pid); len(rows) != 1 || rows[0][0] != "active" {
							t.Errorf("after kortopi exited, its session %s is %v, want it active", pid, rows)
						}
						if tt.standby {
							db.Exec(t, "SELECT pg_cancel_backend("+pid+")")
						} else if err := holder.Rollback(t.Context()); err != nil {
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
					// The question that the line names tells the outcome.
					if xid != "" && tt.committed {
						if got := db.Query(t, "SELECT pg_xact_status('"+xid+"')"); got[0][0] != "committed" {
							t.Errorf("pg_xact_status of the transaction that the line names = %v, want committed", got)
						}
					}
				})
			}
		})
	}
}
