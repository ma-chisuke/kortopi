//go:build integration

package main

import (
	"fmt"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/ma-chisuke/kortopi/internal/postgres/pgtest"
)

// The tests of this file run kortopi through the stand-in for a connection
// pooler in transaction mode (poolStandIn): its limits, which end a query or
// the wait of a client for a server connection of the pool with error
// messages that did not come from PostgreSQL; a run that waits in the pool,
// and says so; and the second connection of an apply that deletes, which
// needs a second server connection of the pool (ADR-0070).

// fromBetween is what kortopi says after an error message that did not come
// from PostgreSQL.
const fromBetween = "the error did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler: " +
	"read it as an error of that thing, such as one of its limits on the time of a query or on the wait for a server connection of a pool"

// lostAfter and lostWithout are what kortopi says of a connection that was
// lost before the answer came, after an error message, which fromBetween
// follows when it did not come from PostgreSQL, or without one (ADR-0071).
const (
	lostAfter   = "the connection to the server was lost after this error message, before the end of the answer"
	lostWithout = "the connection to the server was lost before the answer came, and no error message said why: " +
		"look for the cause in the server, in the network, and in anything between kortopi and the server, such as a connection pooler"
)

// goneOnLine is the line of a session of work, as apply, whose connection
// closed with its transaction open before PostgreSQL said that the session
// ended, for the process pid whose transaction began at start, as the line
// prints them (ADR-0075).
func goneOnLine(work, pid, start string) string {
	return lines("kortopi: the connection closed before PostgreSQL said that the session of the " + work + " ended: " +
		"its statement may still run on the server, and hold its locks, until it ends and the server notices that the connection has closed, " +
		"although its transaction can no longer commit: " +
		`find the session in pg_stat_activity, where application_name is "kortopi" and pid is ` + pid + ", and end it with " + endStatement(pid, start) + ": " +
		"the condition on xact_start, when the transaction of the session began, keeps the statement from ending a later transaction of the process, " +
		"and a statement that returns no row ended nothing")
}

// endStatement is the statement that the line of a session that may go on
// gives to end the process pid, whose transaction began at start.
func endStatement(pid, start string) string {
	return "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid = " + pid + " AND xact_start = '" + start + "'"
}

// endStatementPattern finds the statement of endStatement in what kortopi
// printed.
var endStatementPattern = regexp.MustCompile(`SELECT pg_terminate_backend\(pid\) FROM pg_stat_activity WHERE pid = (\d+) AND xact_start = '([^']+)'`)

// printedSession returns the process ID and the start of the transaction of
// the session that the line in stderr names, and fails the test unless
// stderr names one session to end.
func printedSession(t *testing.T, stderr string) (pid, start string) {
	t.Helper()
	found := endStatementPattern.FindAllStringSubmatch(stderr, -1)
	if len(found) != 1 {
		t.Fatalf("kortopi names %d sessions to end, want one; stderr:\n%s", len(found), stderr)
	}
	return found[0][1], found[0][2]
}

// goneOnState returns the state of the process pid of the server, whose
// transaction began at start, as its state and the type of the event that
// it waits for, and whether it holds the lock of kortopi, or "gone" when no
// such process is there.
func goneOnState(t *testing.T, db *pgtest.DB, pid, start string) string {
	t.Helper()
	rows := db.Query(t, fmt.Sprintf(`SELECT a.state, a.wait_event_type, EXISTS (SELECT FROM pg_locks AS l WHERE l.pid = a.pid AND l.granted
		AND l.locktype = 'advisory' AND ((l.classid::bigint << 32) | l.objid::bigint) = %d AND l.objsubid = 1)
		FROM pg_stat_activity AS a WHERE a.pid = %s AND a.xact_start = '%s'`, kortopiLock, pid, start))
	if len(rows) == 0 {
		return "gone"
	}
	return fmt.Sprint(rows[0])
}

// waitForGone waits until the process pid of the server has gone, and
// returns how long it took, or fails the test after a minute.
func waitForGone(t *testing.T, db *pgtest.DB, pid string) time.Duration {
	t.Helper()
	start := time.Now()
	for deadline := start.Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if len(db.Query(t, "SELECT 1 FROM pg_stat_activity WHERE pid = "+pid)) == 0 {
			return time.Since(start)
		}
	}
	t.Fatalf("the process %s of the server is still there after a minute", pid)
	return 0
}

// stillWaiting is the line of a step of a run on db that has waited 5s for
// the database to do what, behind a connection pooler for a server
// connection of its pool; login says that the step is the start of the
// session, whose wait can be another.
func stillWaiting(db *pgtest.DB, what string, login bool) string {
	is := "is"
	if login {
		is = "can be"
	}
	return fmt.Sprintf("kortopi: still waiting for database %q to %s, after 5s: behind a connection pooler, this %s the wait for a server connection of its pool\n",
		db.Name, what, is)
}

// The schema and the declaration of an apply that deletes a row, and so
// opens the second connection of the check after its deletions.
const deletingSchema = `CREATE SCHEMA app; CREATE TABLE app.plans (code text PRIMARY KEY); INSERT INTO app.plans VALUES ('old'), ('kept');`

var deletingFiles = map[string]string{"app/plans.csv": "code\nkept\nnew\n", "kortopi.toml": "[tables.\"app.plans\"]\nmode = \"sync\"\n"}

const plansRows = "SELECT string_agg(code, ' ' ORDER BY code) FROM app.plans"

// The plan of the apply of statusSchema with interruptFiles["m/status.csv"],
// and of the apply of deletingSchema with deletingFiles.
var (
	statusPlan = lines(
		"m.status (upsert, key: code)",
		`  ~ code=paid  label: Paid -> "Paid in full"`,
		"  0 to insert, 1 to update",
		"",
		"Plan: 0 to insert, 1 to update, 0 to delete in 1 table.",
	)
	statusApplied = statusPlan + lines("", "Applied: 0 inserted, 1 updated, 0 deleted.")
	deletingPlan  = lines(
		"app.plans (sync, key: code)",
		"  + code=new",
		"  - code=old",
		"  1 to insert, 0 to update, 1 to delete",
		"",
		"Plan: 1 to insert, 0 to update, 1 to delete in 1 table.",
	)
	deletingApplied = deletingPlan + lines("", "Applied: 1 inserted, 0 updated, 1 deleted.")
)

// TestLimitsOfAPooler runs kortopi through a pool whose limits end a query,
// and the wait of a client for a server connection, as the statement of a
// run, as the start of its transaction, and as the start of its session.
// The error of each says that it did not come from PostgreSQL, and names the
// two limits; the apply changes nothing. A limit on a query that ends it
// with an ERROR, which the driver loses as the close follows, or with the
// close alone, says that the connection was lost, with the message that came
// before, and names the write as a whole (ADR-0071). The limit on a query
// closes the server connection with no cancel request, and the session on
// the server goes on waiting for the row, with the lock of kortopi: kortopi
// says so, and names it by the process ID and the start of its transaction.
// A limit on the wait, before the transaction began, leaves no session, and
// kortopi names none (ADR-0075).
func TestLimitsOfAPooler(t *testing.T) {
	const statusRows = "SELECT string_agg(code || '=' || label, ' ' ORDER BY code) FROM m.status"
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name string
				end  *pgproto3.ErrorResponse
				want string
			}{
				{name: "a query longer than the limit", end: queryTimedOut, want: "kortopi: update table m.status: query timeout: " + fromBetween},
				{
					name: "a query longer than the limit, which it ends with an ERROR",
					end:  &pgproto3.ErrorResponse{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "08P01", Message: "query timeout"},
					want: "kortopi: update table m.status: ERROR: query timeout (SQLSTATE 08P01): " + lostAfter + ": " + fromBetween,
				},
				{name: "a query longer than the limit, which it ends without a message", want: "kortopi: update table m.status: conn closed: " + lostWithout},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, statusSchema)
					// The update waits for the row that another session holds
					// on the server, until the limit of the pooler ends it. The
					// limit holds from the batch of the update on, which no
					// earlier statement of the apply sends.
					lockHolder(t, db, "SELECT 1 FROM m.status WHERE code = 'paid' FOR UPDATE")
					p := startPool(t, db, 2, queryLimit("UPDATE "), queryEndsWith(tt.end))
					dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
					code, stdout, stderr := connect(t, db).through(p).command(t, "apply", "--dir", dir)
					pid, start := printedSession(t, stderr)
					want := lines(tt.want) + goneOnLine("apply", pid, start) + lines("kortopi: nothing was changed")
					if code != exitError || stdout != statusPlan || stderr != want {
						t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, stdout, stderr, exitError, statusPlan, want)
					}
					if got := goneOnState(t, db, pid, start); got != "[active Lock t]" {
						t.Errorf("the session that kortopi names: %s, want it active, waiting for the row, with the lock of kortopi", got)
					}
					if got := db.Query(t, statusRows); got[0][0] != "open=Open paid=Paid" {
						t.Errorf("rows after the apply: %v, want them unchanged", got)
					}
				})
			}
			t.Run("a wait for a server connection longer than the limit", func(t *testing.T) {
				t.Parallel()
				db := srv.Database(t)
				db.Exec(t, statusSchema)
				p := startPool(t, db, 1, waitLimit(time.Second))
				p.hold(t)
				e := connect(t, db).through(p)
				dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
				// The first statement of an apply begins its transaction, and
				// reads the settings of its session in it.
				code, stdout, stderr := e.command(t, "apply", "--dir", dir)
				want := lines("kortopi: begin the transaction of the apply: FATAL: query_wait_timeout (SQLSTATE 08P01): "+fromBetween, "kortopi: nothing was changed")
				if code != exitError || stdout != "" || stderr != want {
					t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stderr\n%s", code, stdout, stderr, exitError, want)
				}
				code, stdout, stderr = e.command(t, "plan", "--dir", dir)
				want = lines("kortopi: begin the transaction of the plan: FATAL: query_wait_timeout (SQLSTATE 08P01): " + fromBetween)
				if code != exitError || stdout != "" || stderr != want {
					t.Errorf("kortopi plan = %d, stdout\n%s\nstderr\n%s\nwant %d, stderr\n%s", code, stdout, stderr, exitError, want)
				}
				if got := db.Query(t, statusRows); got[0][0] != "open=Open paid=Paid" {
					t.Errorf("rows after the apply: %v, want them unchanged", got)
				}
			})
			t.Run("a start of a session that waits longer than the limit", func(t *testing.T) {
				t.Parallel()
				db := srv.Database(t)
				db.Exec(t, statusSchema)
				p := startPool(t, db, 1, waitLimit(time.Second), loginWaits)
				p.hold(t)
				dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
				code, stdout, stderr := connect(t, db).through(p).command(t, "plan", "--dir", dir)
				addr := p.address()
				want := lines(
					fmt.Sprintf("kortopi: cannot connect to database %q as user %q:", db.Name, db.Config.User),
					fmt.Sprintf("kortopi:   %s (%s): server error: FATAL: query_wait_timeout (SQLSTATE 08P01): %s", addr, addr.IP, fromBetween),
				)
				if code != exitError || stdout != "" || stderr != want {
					t.Errorf("kortopi plan = %d, stdout\n%s\nstderr\n%s\nwant %d, stderr\n%s", code, stdout, stderr, exitError, want)
				}
			})
		})
	}
}

// TestLimitOfAPoolerInASavepoint runs a plan and an apply through a pool
// whose limit on a query ends the first step of the comparison, which runs
// in a savepoint, while another session holds a lock on the table: with a
// FATAL, which says why the session ended; with an ERROR, which the driver
// loses as the close follows; or with the close alone. The error says once
// that the connection was lost, with the message that came before, after an
// ERROR or nothing, and says nothing of the rollback to the savepoint, which
// found the connection closed (ADR-0071, ADR-0072). The session goes on
// waiting for the lock on the server, as the line after the error says
// (ADR-0075).
func TestLimitOfAPoolerInASavepoint(t *testing.T) {
	const step = "kortopi: create the temporary table of table m.status: "
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name string
				end  *pgproto3.ErrorResponse
				want string
			}{
				{name: "a FATAL", end: queryTimedOut, want: step + "FATAL: query timeout (SQLSTATE 08P01): " + fromBetween},
				{
					name: "an ERROR",
					end:  &pgproto3.ErrorResponse{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "08P01", Message: "query timeout"},
					want: step + "ERROR: query timeout (SQLSTATE 08P01): " + lostAfter + ": " + fromBetween,
				},
				{name: "no message", want: step + "conn closed: " + lostWithout},
			} {
				for _, command := range []string{"plan", "apply"} {
					t.Run(command+", with "+tt.name, func(t *testing.T) {
						t.Parallel()
						db := srv.Database(t)
						db.Exec(t, statusSchema)
						// The temporary table names the columns of the table,
						// and waits for the lock, until the limit of the pooler
						// ends it. The limit holds from that statement on.
						lockHolder(t, db, "LOCK TABLE m.status IN ACCESS EXCLUSIVE MODE")
						p := startPool(t, db, 2, queryLimit("CREATE TEMPORARY TABLE"), queryEndsWith(tt.end))
						dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
						code, stdout, stderr := connect(t, db).through(p).command(t, command, "--dir", dir)
						pid, start := printedSession(t, stderr)
						want := lines(tt.want) + goneOnLine(command, pid, start)
						if command == "apply" {
							want += lines("kortopi: nothing was changed")
						}
						if code != exitError || stdout != "" || stderr != want {
							t.Errorf("kortopi %s = %d, stdout\n%s\nstderr\n%s\nwant %d, stderr\n%s", command, code, stdout, stderr, exitError, want)
						}
						wantState := "[active Lock f]"
						if command == "apply" {
							wantState = "[active Lock t]"
						}
						if got := goneOnState(t, db, pid, start); got != wantState {
							t.Errorf("the session that kortopi names: %s, want %s", got, wantState)
						}
					})
				}
			}
		})
	}
}

// TestExportAfterTheLimitOfAPooler runs an export through a pool whose limit
// on the time of a query ends the read of the rows while it waits for a lock
// on the table that another session holds. The session of the export goes on
// waiting on the server, as the line after the error says, and the line
// that says that no file was written stays the last line, as the outcome of
// an apply does (ADR-0075).
func TestExportAfterTheLimitOfAPooler(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			db := srv.Database(t)
			db.Exec(t, statusSchema)
			lockHolder(t, db, "LOCK TABLE m.status IN ACCESS EXCLUSIVE MODE")
			p := startPool(t, db, 2, queryLimit("COPY "))
			out := filepath.Join(t.TempDir(), "out")
			code, stdout, stderr := connect(t, db).through(p).command(t, "export", "--dir", out, "--table", "m.status")
			pid, start := printedSession(t, stderr)
			want := lines("kortopi: export table m.status into "+filepath.Join(out, "m", "status.csv")+": read the rows of table m.status: FATAL: query timeout (SQLSTATE 08P01): "+fromBetween) +
				goneOnLine("export", pid, start) + lines("kortopi: no file was written")
			if code != exitError || stdout != "" || stderr != want {
				t.Errorf("kortopi export = %d, stdout\n%s\nstderr\n%s\nwant %d, stderr\n%s", code, stdout, stderr, exitError, want)
			}
			if got := goneOnState(t, db, pid, start); got != "[active Lock f]" {
				t.Errorf("the session that kortopi names: %s, want it active, waiting for the lock on the table, without the lock of kortopi", got)
			}
		})
	}
}

// TestSessionAfterTheLimitOfAPooler runs an apply through a pool whose limit
// on the time of a query ends the update while it waits for a row that
// another session holds. The pooler closes the server connection with no
// cancel request, and the session of the apply runs on on the server, still
// waiting, with the lock of kortopi. kortopi says that nothing was changed,
// and that the session may go on, with the statement that ends it. The
// statement, run as printed, ends the session while the row is still held,
// and a second apply then runs. Without it, the session ends by itself once
// the row is free, and changed nothing. With client_connection_check_interval
// for the role of the apply, the server ends the session while the row is
// still held, within the interval (ADR-0075).
func TestSessionAfterTheLimitOfAPooler(t *testing.T) {
	const statusRows = "SELECT string_agg(code || '=' || label, ' ' ORDER BY code) FROM m.status"
	const (
		byStatement = "the printed statement"
		byItself    = "the end of its statement"
		byInterval  = "client_connection_check_interval"
	)
	// interval is the check interval of the case of the setting. The server
	// starts the clock of the check as an earlier statement of the apply
	// starts, and checks at that interval while its statements run, so the
	// check after the limit can come at any moment within it: an
	// interval of seconds leaves the test the time to see the session before
	// the check ends it, also on a slow machine. A session that the check
	// never ends goes on until the row is free, after the test.
	const interval = 5 * time.Second
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, ending := range []string{byStatement, byItself, byInterval} {
				t.Run(ending, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, statusSchema)
					if ending == byInterval {
						// The server connections of the pool are sessions of the
						// role in the database, which take the setting as they
						// start.
						db.Exec(t, fmt.Sprintf("ALTER ROLE CURRENT_USER IN DATABASE %s SET client_connection_check_interval = '%dms'",
							pgx.Identifier{db.Name}.Sanitize(), interval.Milliseconds()))
					}
					holder := lockHolder(t, db, "SELECT 1 FROM m.status WHERE code = 'paid' FOR UPDATE")
					p := startPool(t, db, 2, queryLimit("UPDATE "))
					dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
					code, stdout, stderr := connect(t, db).through(p).command(t, "apply", "--dir", dir)
					pid, start := printedSession(t, stderr)
					want := lines("kortopi: update table m.status: query timeout: "+fromBetween) + goneOnLine("apply", pid, start) + lines("kortopi: nothing was changed")
					if code != exitError || stdout != statusPlan || stderr != want {
						t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, stdout, stderr, exitError, statusPlan, want)
					}
					if got := goneOnState(t, db, pid, start); got != "[active Lock t]" {
						t.Fatalf("the session that kortopi names: %s, want it active, waiting for the row, with the lock of kortopi", got)
					}
					switch ending {
					case byStatement:
						if got := db.Query(t, endStatement(pid, start)); fmt.Sprint(got) != "[[t]]" {
							t.Errorf("the printed statement returned %v, want one row, true", got)
						}
						took := waitForGone(t, db, pid)
						t.Logf("the session ended %v after the printed statement, with the row still held", took)
					case byItself:
						if err := holder.Rollback(t.Context()); err != nil {
							t.Fatal(err)
						}
						took := waitForGone(t, db, pid)
						t.Logf("the session ended %v after the row was free", took)
					case byInterval:
						took := waitForGone(t, db, pid)
						t.Logf("the session ended %v after kortopi exited, with the row still held", took)
						if took > 6*interval {
							t.Errorf("the session ended %v after kortopi exited, want it within the check interval of %v, with a margin for a slow machine", took, interval)
						}
					}
					// The session ended without a commit: the rows are as they
					// were, with the row still held or not.
					if got := db.Query(t, statusRows); got[0][0] != "open=Open paid=Paid" {
						t.Errorf("rows after the session ended: %v, want them unchanged", got)
					}
					if ending == byItself {
						return
					}
					// The lock of kortopi is free: a second apply runs once the
					// row is free.
					if err := holder.Rollback(t.Context()); err != nil {
						t.Fatal(err)
					}
					if code, stdout, stderr := connect(t, db).command(t, "apply", "--dir", dir, "--lock-timeout", "10s"); code != exitOK || stdout != statusApplied || stderr != "" {
						t.Errorf("the second kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nand no stderr", code, stdout, stderr, exitOK, statusApplied)
					}
				})
			}
		})
	}
}

// TestWaitForAnotherApplyAfterTheLimitOfAPooler runs two applies through
// pools whose limit on the time of a query ends them: the first while its
// update waits for a row that another session holds, which leaves its session
// on the server with the lock of kortopi, and the second, without
// --lock-timeout, while it waits for that lock. Each prints a line of its
// own: the session of the second is active on the server, waiting for the
// advisory lock, without it. The statement of the line of the second ends
// the second session alone, and the first still holds the lock of kortopi
// until the statement of its own line ends it (ADR-0075).
func TestWaitForAnotherApplyAfterTheLimitOfAPooler(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			db := srv.Database(t)
			db.Exec(t, statusSchema)
			lockHolder(t, db, "SELECT 1 FROM m.status WHERE code = 'paid' FOR UPDATE")
			dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
			_, _, stderr := connect(t, db).through(startPool(t, db, 2, queryLimit("UPDATE "))).command(t, "apply", "--dir", dir)
			firstPID, firstStart := printedSession(t, stderr)
			if got := goneOnState(t, db, firstPID, firstStart); got != "[active Lock t]" {
				t.Fatalf("the session of the first apply: %s, want it active, waiting for the row, with the lock of kortopi", got)
			}
			code, stdout, stderr := connect(t, db).through(startPool(t, db, 2, queryLimit("pg_catalog.pg_advisory_xact_lock"))).command(t, "apply", "--dir", dir)
			pid, start := printedSession(t, stderr)
			want := lines(
				fmt.Sprintf("kortopi: waiting for another apply on database %q to finish", db.Name),
				fmt.Sprintf("kortopi: wait for another apply on database %q: FATAL: query timeout (SQLSTATE 08P01): %s", db.Name, fromBetween),
			) +
				goneOnLine("apply", pid, start) + lines("kortopi: nothing was changed")
			if code != exitError || stdout != "" || stderr != want {
				t.Errorf("the second kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, no stdout, stderr\n%s", code, stdout, stderr, exitError, want)
			}
			if pid == firstPID {
				t.Fatalf("the second apply names the session %s of the first", pid)
			}
			waits := fmt.Sprintf("SELECT wait_event FROM pg_stat_activity WHERE pid = %s AND xact_start = '%s'", pid, start)
			if got, event := goneOnState(t, db, pid, start), db.Query(t, waits); got != "[active Lock f]" || fmt.Sprint(event) != "[[advisory]]" {
				t.Errorf("the session of the second apply: %s, waiting for %v, want it active, waiting for the advisory lock, without it", got, event)
			}
			if got := db.Query(t, endStatement(pid, start)); fmt.Sprint(got) != "[[t]]" {
				t.Errorf("the statement of the line of the second apply returned %v, want one row, true", got)
			}
			waitForGone(t, db, pid)
			if got := goneOnState(t, db, firstPID, firstStart); got != "[active Lock t]" {
				t.Errorf("after the statement of the line of the second apply, the session of the first: %s, want it active, waiting for the row, with the lock of kortopi", got)
			}
			if got := db.Query(t, endStatement(firstPID, firstStart)); fmt.Sprint(got) != "[[t]]" {
				t.Errorf("the statement of the line of the first apply returned %v, want one row, true", got)
			}
			waitForGone(t, db, firstPID)
		})
	}
}

// TestWaitInAPool runs kortopi through a pool whose one server connection
// another client holds. A step that has had no answer for 5s, the start of
// a session, or the start of the transaction of an apply, a plan, or an
// export, says once that it waits, and the run goes on when the server
// connection comes free; a run that waits less says nothing. An interrupt
// of an apply that waits, which never reached the server, does not send the
// operator to end a session of another run, and the cancel request that it
// sends stays in the pool (ADR-0043, ADR-0070).
func TestWaitInAPool(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name    string
				args    []string
				login   bool
				what    string
				stdout  func(dir string) string
				options []func(*poolStandIn)
			}{
				{
					name: "an apply", args: []string{"apply"}, what: "answer the start of the transaction of the apply",
					stdout: func(string) string { return statusApplied },
				},
				{
					name: "a plan", args: []string{"plan"}, what: "answer the start of the transaction of the plan",
					stdout: func(string) string { return statusPlan },
				},
				{
					name: "an export", args: []string{"export", "--schema", "m"}, what: "answer the start of the transaction of the export",
					stdout: func(dir string) string {
						return lines("wrote "+filepath.Join(dir, "m", "status.csv")+" (2 rows)", "Exported 1 table with 2 rows.")
					},
				},
				{
					name: "the start of the session of a plan", args: []string{"plan"}, login: true, what: "answer the start of the session of the plan",
					stdout: func(string) string { return statusPlan }, options: []func(*poolStandIn){loginWaits},
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, statusSchema)
					p := startPool(t, db, 1, tt.options...)
					release := p.hold(t)
					dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
					if tt.args[0] == "export" {
						dir = filepath.Join(t.TempDir(), "data")
					}
					r, _ := connect(t, db).through(p).start(t, nil, append(tt.args, "--dir", dir)...)
					want := stillWaiting(db, tt.what, tt.login)
					start := time.Now()
					r.stderr.waitFor(t, want)
					if waited := time.Since(start); waited < 4*time.Second {
						t.Errorf("the line came %v after the run started, want 5s", waited)
					}
					release()
					code := r.wait(t)
					if code != exitOK || r.stdout.String() != tt.stdout(dir) || r.stderr.String() != want {
						t.Errorf("kortopi %s = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s",
							tt.args[0], code, r.stdout.String(), r.stderr.String(), exitOK, tt.stdout(dir), want)
					}
				})
			}
			t.Run("a wait shorter than 5s", func(t *testing.T) {
				t.Parallel()
				db := srv.Database(t)
				db.Exec(t, statusSchema)
				p := startPool(t, db, 1)
				release := p.hold(t)
				dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
				r, _ := connect(t, db).through(p).start(t, nil, "apply", "--dir", dir)
				p.waitForWaiting(t)
				time.Sleep(2 * time.Second)
				release()
				code := r.wait(t)
				if code != exitOK || r.stdout.String() != statusApplied || r.stderr.String() != "" {
					t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nand no stderr", code, r.stdout.String(), r.stderr.String(), exitOK, statusApplied)
				}
			})
			t.Run("an interrupt of an apply that waits", func(t *testing.T) {
				t.Parallel()
				db := srv.Database(t)
				db.Exec(t, statusSchema)
				p := startPool(t, db, 1)
				p.hold(t)
				dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
				e := connect(t, db).through(p)
				e.settings["application_name"] = "kortopi-deploy"
				r, interrupt := e.start(t, nil, "apply", "--dir", dir)
				waiting := stillWaiting(db, "answer the start of the transaction of the apply", false)
				r.stderr.waitFor(t, waiting)
				interrupt()
				code := r.wait(t)
				want := waiting + lines(
					"kortopi: interrupted: the apply was stopped",
					"kortopi: the server did not confirm within 5s that the session of the apply ended: kortopi does not know the process ID of the session, "+
						"and the apply may never have reached the server, as when it waits in a connection pooler for a server connection: "+
						"if it did, its statement may still run on the server and hold its locks until the server notices that kortopi has gone, "+
						"although its transaction can no longer commit: "+
						`a session in pg_stat_activity where application_name is "kortopi-deploy" may also be of another run: `+
						"end one only when no other run with that application_name is in progress, and its state is active, idle in transaction, or idle in transaction (aborted), "+
						"with pg_cancel_backend(pid), or with pg_terminate_backend(pid) if it does not end: "+
						"one idle in transaction (aborted) that shows no xact_start holds no lock, "+
						"and while another run with that application_name is in progress, pg_stat_activity cannot tell the session of that run from the one of the apply",
					"kortopi: nothing was changed",
				)
				if code != exitError || r.stdout.String() != "" || r.stderr.String() != want {
					t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stderr\n%s", code, r.stdout.String(), r.stderr.String(), exitError, want)
				}
				noCancelPassed(t, p)
			})
		})
	}
}

// TestSecondConnectionInAPool applies deletions through a pool. The check
// after the deletions opens a second connection, whose transaction needs a
// second server connection of the pool while the apply holds one: with one
// server connection, the limit of the pooler, or else the bound of the
// opening of kortopi, ends its wait, with an error that says so; an
// interrupt ends it as it ends any wait. With two server connections and a
// second apply that waits for the first, the first waits for the server
// connection that the second holds, until the lock timeout of the second
// ends its wait, whose error says so (ADR-0048, ADR-0070).
func TestSecondConnectionInAPool(t *testing.T) {
	const notStarted = "the check after the deletions could not start the transaction of its second connection, so the apply stops before its commit, and nothing was changed: "
	const poolNeeds = "an apply that deletes rows needs two server connections of the pool at once, and one more for each apply that waits for it: " +
		"give the pool enough server connections, or apply without deleting rows"
	const twoConnections = "behind a connection pooler, the start of a transaction waits for a server connection of the pool, and " + poolNeeds
	const ifTwoConnections = "if the error that follows ended a wait for a server connection of a connection pooler, " + poolNeeds
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			setUp := func(t *testing.T, size int, options ...func(*poolStandIn)) (*pgtest.DB, *poolStandIn, *e2e, string) {
				t.Helper()
				db := srv.Database(t)
				db.Exec(t, deletingSchema)
				p := startPool(t, db, size, options...)
				return db, p, connect(t, db).through(p), writeFiles(t, deletingFiles)
			}
			unchanged := func(t *testing.T, db *pgtest.DB) {
				t.Helper()
				if got := db.Query(t, plansRows); got[0][0] != "kept old" {
					t.Errorf("rows after the apply: %v, want them unchanged", got)
				}
			}
			t.Run("the limit of the wait", func(t *testing.T) {
				t.Parallel()
				db, _, e, dir := setUp(t, 1, waitLimit(2*time.Second))
				code, stdout, stderr := e.command(t, "apply", "--dir", dir, "--allow-delete")
				want := lines("kortopi: "+notStarted+ifTwoConnections+": begin the transaction of the check: FATAL: query_wait_timeout (SQLSTATE 08P01): "+fromBetween,
					"kortopi: nothing was changed")
				if code != exitError || stdout != deletingPlan || stderr != want {
					t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, stdout, stderr, exitError, deletingPlan, want)
				}
				unchanged(t, db)
			})
			t.Run("the bound of the opening", func(t *testing.T) {
				t.Parallel()
				db, p, e, dir := setUp(t, 1)
				r, _ := e.start(t, nil, "apply", "--dir", dir, "--allow-delete")
				p.waitForWaiting(t)
				start := time.Now()
				code := r.wait(t)
				elapsed := time.Since(start)
				want := stillWaiting(db, "answer the start of the transaction of the check after the deletions", false) + lines(
					"kortopi: the check after the deletions could not open its second connection within 10s, the most that the check waits, "+
						"so the apply stops before its commit, and nothing was changed: the connection was made, but the start of its transaction got no answer: "+
						twoConnections+": begin the transaction of the check: timeout: context deadline exceeded",
					"kortopi: nothing was changed")
				if code != exitError || r.stdout.String() != deletingPlan || r.stderr.String() != want {
					t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, r.stdout.String(), r.stderr.String(), exitError, deletingPlan, want)
				}
				// The bound runs from the start of the connection, a little
				// before the wait, so the apply ends a little under 10s after
				// the wait began. Had the bound sent a cancel request and
				// waited for it as an interrupt does, the apply would end 5s
				// later, at 15s: the limit of 12.5s lies halfway, so that a
				// slow machine has room, and such a run fails clearly.
				if elapsed < 9*time.Second || elapsed > 12500*time.Millisecond {
					t.Errorf("the apply ended %v after its second connection began to wait, want about 10s", elapsed)
				}
				if n := p.passed.Load(); n != 0 {
					t.Errorf("%d cancel requests reached a server connection, want none", n)
				}
				unchanged(t, db)
			})
			t.Run("an interrupt during the opening", func(t *testing.T) {
				t.Parallel()
				db, p, e, dir := setUp(t, 1)
				r, interrupt := e.start(t, nil, "apply", "--dir", dir, "--allow-delete")
				p.waitForWaiting(t)
				interrupt()
				code := r.wait(t)
				want := lines(
					"kortopi: interrupted: the apply was stopped",
					"kortopi: the server did not confirm within 5s that the read-only session of the check after the deletions ended: "+
						"kortopi does not know the process ID of the session, "+
						"and the check after the deletions may never have reached the server, as when it waits in a connection pooler for a server connection: "+
						"if it did, its query may still run on the server, and hold or wait for a lock on a system catalog, until the server notices that kortopi has gone: "+
						`a session in pg_stat_activity where application_name is "kortopi" may also be of another run: `+
						"end one only when no other run with that application_name is in progress, and its state is active, idle in transaction, or idle in transaction (aborted), "+
						"with pg_cancel_backend(pid), or with pg_terminate_backend(pid) if it does not end: "+
						"one idle in transaction (aborted) that shows no xact_start holds no lock, "+
						"and while another run with that application_name is in progress, pg_stat_activity cannot tell the session of that run from the one of the check after the deletions",
					"kortopi: nothing was changed")
				if code != exitError || r.stdout.String() != deletingPlan || r.stderr.String() != want {
					t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, r.stdout.String(), r.stderr.String(), exitError, deletingPlan, want)
				}
				noCancelPassed(t, p)
				unchanged(t, db)
			})
			t.Run("a second apply that waits for the first", func(t *testing.T) {
				t.Parallel()
				db, p, e, dir := setUp(t, 2)
				// The first apply waits in its deletion for the row that
				// another session holds on the server, after it took the lock
				// of kortopi.
				holder := lockHolder(t, db, "SELECT 1 FROM app.plans WHERE code = 'old' FOR UPDATE")
				first, _ := e.start(t, nil, "apply", "--dir", dir, "--allow-delete")
				waitForSession(t, db, "wait_event_type = 'Lock' AND query LIKE 'DELETE%'")
				// The stand-in holds back the statement with which the
				// second apply waits for the lock of kortopi, in a
				// transaction that holds the other server connection, until
				// the second connection of the first apply waits for that
				// server connection: the lock timeout of the second apply
				// starts only then, however long the first apply takes to
				// reach its check. The wait of the first apply, about 2s,
				// stays below the 5s of the line of a wait and the 10s of the
				// bound of its opening.
				locking, release := p.holdBack("pg_catalog.pg_advisory_xact_lock(")
				second, _ := e.start(t, nil, "apply", "--dir", dir, "--allow-delete", "--lock-timeout", "2s")
				waiting := fmt.Sprintf("kortopi: waiting for another apply on database %q to finish\n", db.Name)
				second.stderr.waitFor(t, waiting)
				select {
				case <-locking:
				case <-time.After(time.Minute):
					t.Fatal("the second apply did not wait for the lock of kortopi within a minute")
				}
				if err := holder.Rollback(t.Context()); err != nil {
					t.Fatal(err)
				}
				p.waitForWaiting(t)
				release()
				code := second.wait(t)
				want := waiting + lines(
					fmt.Sprintf("kortopi: wait for another apply on database %q: ERROR: canceling statement due to lock timeout (SQLSTATE 55P03): ", db.Name)+
						"the other apply held the lock of kortopi longer than --lock-timeout 2s allows, "+
						"and behind a connection pooler, the other apply may have waited all that time for a server connection of the pool that this apply held: "+
						"run the apply again once the other apply has ended, or, when no other apply runs, find the session that holds the lock in pg_stat_activity, "+
						"as an apply that was stopped may leave it, and end it with pg_terminate_backend; "+
						"ending a session in its commit does not undo a commit that the server has made, as for a session that waits for a synchronous standby: "+
						"the commit stays on that server, and a synchronous standby may lack it, so run kortopi plan after you end the session, before you apply again",
					"kortopi: nothing was changed")
				if code != exitError || second.stdout.String() != "" || second.stderr.String() != want {
					t.Errorf("the second kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stderr\n%s", code, second.stdout.String(), second.stderr.String(), exitError, want)
				}
				code = first.wait(t)
				if code != exitOK || first.stdout.String() != deletingApplied || first.stderr.String() != "" {
					t.Errorf("the first kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nand no stderr",
						code, first.stdout.String(), first.stderr.String(), exitOK, deletingApplied)
				}
				if n := p.waited.Load(); n != 1 {
					t.Errorf("%d waits for a server connection, want the one of the second connection of the first apply", n)
				}
				if got := db.Query(t, plansRows); got[0][0] != "kept new" {
					t.Errorf("rows after the applies: %v, want the declared rows", got)
				}
			})
		})
	}
}

// noCancelPassed checks that the cancel request of an interrupt of a client
// that waited for a server connection reached the stand-in, which did not
// pass it on. The driver may send another as it drops the connection.
func noCancelPassed(t *testing.T, p *poolStandIn) {
	t.Helper()
	if n := p.ignored.Load(); n < 1 {
		t.Errorf("%d cancel requests of a client that waited reached the stand-in, want the one of the interrupt", n)
	}
	if n := p.passed.Load(); n != 0 {
		t.Errorf("%d cancel requests reached a server connection, want none", n)
	}
}

// waitForSession waits until a session of the database is in the state that
// cond says, as a condition on pg_stat_activity, and fails the test after a
// minute.
func waitForSession(t *testing.T, db *pgtest.DB, cond string) {
	t.Helper()
	query := "SELECT pid FROM pg_stat_activity WHERE datname = current_database() AND " + cond
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if rows := db.Query(t, query); len(rows) == 1 {
			return
		}
	}
	t.Fatalf("no session with %s", cond)
}
