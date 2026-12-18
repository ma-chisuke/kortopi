//go:build integration

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ma-chisuke/kortopi/internal/postgres/pgtest"
)

// The schemas of these tests: m.status, whose declaration changes one row;
// m.item, whose update sleeps a second for each row, and whose declaration
// changes all ten; and a constraint trigger of m.status deferred to the
// commit, which an apply runs after its last write (ADR-0084), and which
// waits for the advisory lock 4242.
const (
	statusSchema = `
CREATE SCHEMA m;
CREATE TABLE m.status (code text PRIMARY KEY, label text NOT NULL);
INSERT INTO m.status VALUES ('open', 'Open'), ('paid', 'Paid');
`
	slowItemSchema = `
CREATE TABLE m.item (id integer PRIMARY KEY, name text NOT NULL);
INSERT INTO m.item SELECT g, 'Item ' || g FROM generate_series(1, 10) AS g;
CREATE FUNCTION m.slow() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(1); RETURN NEW; END $$;
CREATE TRIGGER slow BEFORE UPDATE ON m.item FOR EACH ROW EXECUTE FUNCTION m.slow();
`
	atCommitTrigger = `
CREATE FUNCTION m.at_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_advisory_xact_lock(4242); RETURN NULL; END $$;
CREATE CONSTRAINT TRIGGER at_commit AFTER INSERT OR UPDATE ON m.status DEFERRABLE INITIALLY DEFERRED
	FOR EACH ROW EXECUTE FUNCTION m.at_commit();
`
	// changedRows prints the rows of m.status and counts the rows of m.item
	// that an apply changed.
	changedRows = `SELECT (SELECT string_agg(code || '=' || label, ' ' ORDER BY code) FROM m.status)
	|| ' ' || (SELECT count(*) FILTER (WHERE name LIKE 'Item no.%') FROM m.item)`
	unchanged = "open=Open paid=Paid 0"
)

// kortopiLock is the key of the lock of kortopi, which another apply holds.
const kortopiLock = int64(0x6b6f72746f7069)

var interruptFiles = map[string]string{
	"m/status.csv": "code,label\nopen,Open\npaid,Paid in full\n",
	"m/item.csv": "id,name\n1,Item no. 1\n2,Item no. 2\n3,Item no. 3\n4,Item no. 4\n5,Item no. 5\n" +
		"6,Item no. 6\n7,Item no. 7\n8,Item no. 8\n9,Item no. 9\n10,Item no. 10\n",
}

// lockHolder holds what sql locks, in a transaction of its own, until the
// test ends or it rolls back.
func lockHolder(t *testing.T, db *pgtest.DB, sql string) pgx.Tx {
	t.Helper()
	conn, err := pgx.ConnectConfig(t.Context(), db.Config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	tx, err := conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), sql); err != nil {
		t.Fatal(err)
	}
	return tx
}

// waitForKortopi waits until the session of kortopi in the database is in the
// state that cond says, as a condition on pg_stat_activity, and returns its
// process ID. It fails the test after a minute.
func waitForKortopi(t *testing.T, db *pgtest.DB, cond string) string {
	t.Helper()
	query := "SELECT pid FROM pg_stat_activity WHERE datname = current_database() AND application_name = 'kortopi' AND " + cond
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if rows := db.Query(t, query); len(rows) == 1 {
			return rows[0][0]
		}
	}
	t.Fatalf("no session of kortopi with %s", cond)
	return ""
}

// waitForNoKortopi fails the test unless the process pid of kortopi holds no
// lock and is gone within a minute.
func waitForNoKortopi(t *testing.T, db *pgtest.DB, pid string) {
	t.Helper()
	if got := db.Query(t, "SELECT locktype, mode FROM pg_locks WHERE granted AND pid = "+pid); len(got) > 0 {
		t.Errorf("after kortopi exited, its process %s holds the locks %v", pid, got)
	}
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if len(db.Query(t, "SELECT 1 FROM pg_stat_activity WHERE pid = "+pid)) == 0 {
			return
		}
	}
	t.Errorf("after kortopi exited, its process %s is still there", pid)
}

// started is a run of kortopi in the background.
type started struct {
	stdout, stderr lockedBuffer
	code           chan int
}

// start runs kortopi with args and the flags of the connection in the
// background. The function that it returns is the first interrupt, and
// closing again is the second.
func (e *e2e) start(t *testing.T, again <-chan struct{}, args ...string) (*started, context.CancelFunc) {
	t.Helper()
	ctx, interrupt := context.WithCancel(t.Context())
	r := &started{code: make(chan int, 1)}
	args = append(args, e.conn...)
	dialects := e.dialects(t)
	go func() {
		r.code <- run(ctx, args, env{stdout: &r.stdout, stderr: &r.stderr, dialects: dialects, again: again})
	}()
	return r, interrupt
}

// wait returns the exit status of the run, and fails the test after a
// minute.
func (r *started) wait(t *testing.T) int {
	t.Helper()
	select {
	case code := <-r.code:
		return code
	case <-time.After(time.Minute):
		t.Fatalf("kortopi did not exit; stderr:\n%s", r.stderr.String())
		return 0
	}
}

// TestInterruptedApplyCommand interrupts `kortopi apply` while its update
// runs, while it waits for a row that another session holds, and while it
// waits for another apply. kortopi says that nothing was changed, and it is
// true at once: its process on the server holds no lock and goes, and no row
// changed (ADR-0043).
func TestInterruptedApplyCommand(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name string
				// file is the one table that the declaration changes, lock
				// what another session holds, and state the state of kortopi
				// in which the interrupt comes.
				file, lock, state string
				wait              bool
			}{
				{name: "a long update", file: "m/item.csv", state: "wait_event = 'PgSleep'"},
				{name: "a wait for a row lock", file: "m/status.csv", lock: "SELECT 1 FROM m.status WHERE code = 'paid' FOR UPDATE", state: "wait_event_type = 'Lock'"},
				{name: "a wait for another apply", file: "m/status.csv", lock: fmt.Sprintf("SELECT pg_advisory_xact_lock(%d)", kortopiLock), state: "wait_event = 'advisory'", wait: true},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, statusSchema+slowItemSchema)
					e := connect(t, db)
					// Without the slow table, the wait for the row lock comes at
					// once.
					dir := writeFiles(t, map[string]string{tt.file: interruptFiles[tt.file]})
					if tt.lock != "" {
						lockHolder(t, db, tt.lock)
					}
					r, interrupt := e.start(t, nil, "apply", "--dir", dir)
					pid := waitForKortopi(t, db, tt.state)
					interrupt()
					code := r.wait(t)
					want := "kortopi: interrupted: the apply was stopped\nkortopi: nothing was changed\n"
					if tt.wait {
						want = fmt.Sprintf("kortopi: waiting for another apply on database %q to finish\n", db.Name) + want
					}
					if code != exitError || r.stderr.String() != want {
						t.Errorf("kortopi apply = %d, stderr\n%s\nwant %d, stderr\n%s", code, r.stderr.String(), exitError, want)
					}
					waitForNoKortopi(t, db, pid)
					if got := db.Query(t, changedRows); got[0][0] != unchanged {
						t.Errorf("rows after the interrupt: %v, want %s", got, unchanged)
					}
				})
			}
		})
	}
}

// TestInterruptedExportCommand interrupts `kortopi export` while it waits for
// a lock on the table that it reads, in each format. kortopi says that the
// export was stopped, the error of the read, and that no file was written,
// and nothing of the rollback to the savepoint of the read, which the driver
// does not send after the interrupt: the session ends, and holds no lock.
func TestInterruptedExportCommand(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, format := range []string{"csv", "sql"} {
				t.Run(format, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, statusSchema)
					e := connect(t, db)
					lockHolder(t, db, "LOCK TABLE m.status IN ACCESS EXCLUSIVE MODE")
					dir := filepath.Join(t.TempDir(), "data")
					r, interrupt := e.start(t, nil, "export", "--dir", dir, "--table", "m.status", "--format", format)
					pid := waitForKortopi(t, db, "wait_event_type = 'Lock'")
					interrupt()
					code := r.wait(t)
					want := "kortopi: interrupted: the export was stopped\n" +
						"kortopi: export table m.status into " + filepath.Join(dir, "m", "status."+format) +
						": read the rows of table m.status: ERROR: canceling statement due to user request (SQLSTATE 57014)\n" +
						"kortopi: no file was written\n"
					if code != exitError || r.stdout.String() != "" || r.stderr.String() != want {
						t.Errorf("kortopi export = %d, stdout\n%s\nstderr\n%s\nwant %d, no output, stderr\n%s", code, r.stdout.String(), r.stderr.String(), exitError, want)
					}
					waitForNoKortopi(t, db, pid)
					if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
						t.Errorf("the data directory after the interrupt: %v, want none", err)
					}
				})
			}
		})
	}
}

// interruptAt is the standard error of a run of kortopi, which interrupts the
// run as kortopi writes a line that begins with at.
type interruptAt struct {
	lockedBuffer
	at        string
	interrupt context.CancelFunc
}

func (w *interruptAt) Write(p []byte) (int, error) {
	n, err := w.lockedBuffer.Write(p)
	if strings.HasPrefix(string(p), w.at) {
		w.interrupt()
	}
	return n, err
}

// TestExportInterruptedBeforeAStatementCommand interrupts `kortopi export`
// as it writes the note of a table without a key, after it read the catalogs
// and before the first statement of the read of the rows, which the session
// then does not send. kortopi says that the export was stopped, and that no
// file was written, and nothing of that statement.
func TestExportInterruptedBeforeAStatementCommand(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			db := srv.Database(t)
			db.Exec(t, "CREATE SCHEMA m; CREATE TABLE m.nokey (code text, label text); INSERT INTO m.nokey VALUES ('open', 'Open');")
			e := connect(t, db)
			dir := filepath.Join(t.TempDir(), "data")
			ctx, interrupt := context.WithCancel(t.Context())
			stderr := &interruptAt{at: "note: ", interrupt: interrupt}
			var stdout lockedBuffer
			args := append([]string{"export", "--dir", dir, "--table", "m.nokey"}, e.conn...)
			code := run(ctx, args, env{stdout: &stdout, stderr: stderr, dialects: e.dialects(t)})
			want := "note: table m.nokey has neither a primary key nor a unique key, so its rows are sorted by all their columns, and a plan of it fails: " +
				"a match key must be a primary key or a unique key of the table, so give the table one in the schema\n" +
				"kortopi: interrupted: the export was stopped\n" +
				"kortopi: no file was written\n"
			if code != exitError || stdout.String() != "" || stderr.String() != want {
				t.Errorf("kortopi export = %d, stdout\n%s\nstderr\n%s\nwant %d, no output, stderr\n%s", code, stdout.String(), stderr.String(), exitError, want)
			}
			if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the data directory after the interrupt: %v, want none", err)
			}
		})
	}
}

// TestInterruptedCommitCommand interrupts `kortopi apply` while its commit
// waits. kortopi says at once that the commit goes on. Then either the commit
// gets its answer, and the apply succeeds, or the second interrupt gives up
// the wait, and the apply says that the outcome is not known, and how to learn
// it: by the session of the apply in pg_stat_activity, which still runs the
// commit, and by the question of what became of its transaction, which
// answers in progress then (ADR-0069). The next apply waits for that session,
// which holds the lock of kortopi, and its error says that ending a session
// in its commit does not undo a commit that the server has made. The server
// finishes the commit all the same (ADR-0043).
//
// The commit waits for a synchronous standby that does not exist, on a
// server of its own, until the test cancels the wait: a constraint trigger
// deferred to the commit, which made it wait before, runs before the checks
// of the apply (ADR-0084).
func TestInterruptedCommitCommand(t *testing.T) {
	notice := "kortopi: " + errCommitStarted.Error() + "\n"
	standbyNote := "note: the commit was made, and the server warned during it: canceling wait for synchronous replication due to user request " +
		"(detail: The transaction has already committed locally, but might not have been replicated to the standby.): " +
		"the changes may not be on a synchronous standby yet: " +
		"check the standbys that synchronous_standby_names names, as pg_stat_replication shows them, before you rely on the changes there\n"
	for _, base := range eachServer(t) {
		t.Run(base.Name, func(t *testing.T) {
			t.Parallel()
			// The setting is one of the whole server, so the test starts a
			// server of its own.
			srv := base.Start(t, "-c", "synchronous_standby_names=nobody")
			for _, gaveUp := range []bool{false, true} {
				t.Run(fmt.Sprintf("second interrupt %v", gaveUp), func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, statusSchema)
					// The session of the apply asks for the wait, which the
					// servers of the tests leave off.
					e := connect(t, db).withOptions("-c synchronous_commit=on")
					dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
					again := make(chan struct{})
					r, interrupt := e.start(t, again, "apply", "--dir", dir)
					pid := waitForKortopi(t, db, "wait_event = 'SyncRep'")
					xid := db.Query(t, "SELECT backend_xid FROM pg_stat_activity WHERE pid = "+pid)[0][0]
					interrupt()
					r.stderr.waitFor(t, notice)
					if gaveUp {
						close(again)
						code := r.wait(t)
						want := notice + unknownLine(pid, xid, "a second interrupt gave up the wait for the answer")
						if code != exitError || r.stderr.String() != want {
							t.Errorf("kortopi apply = %d, stderr\n%s\nwant %d, stderr\n%s", code, r.stderr.String(), exitError, want)
						}
						// What the error says is true: the session runs its
						// commit, which is in progress, and a plan does not see
						// the changes.
						if got := db.Query(t, "SELECT state, pg_xact_status('"+xid+"') FROM pg_stat_activity WHERE pid = "+pid); fmt.Sprint(got) != "[[active in progress]]" {
							t.Errorf("the session of the apply and its transaction: %v, want the session active and the transaction in progress", got)
						}
						if code, stdout, _ := e.command(t, "plan", "--dir", dir, "--exit-code"); code != exitChanges || !strings.Contains(stdout, `~ code=paid  label: Paid -> "Paid in full"`) {
							t.Errorf("kortopi plan during the commit = %d, stdout\n%s\nwant the change still to make", code, stdout)
						}
						// The next apply waits for the session, which holds the
						// lock of kortopi, and says what ending it does.
						code, _, stderr := e.command(t, "apply", "--dir", dir, "--lock-timeout", "200ms")
						wantNext := fmt.Sprintf("kortopi: waiting for another apply on database %q to finish\n", db.Name) +
							fmt.Sprintf("kortopi: wait for another apply on database %q: ERROR: canceling statement due to lock timeout (SQLSTATE 55P03): ", db.Name) +
							"the other apply held the lock of kortopi longer than --lock-timeout 200ms allows, " +
							"and behind a connection pooler, the other apply may have waited all that time for a server connection of the pool that this apply held: run the apply again once the other apply has ended, " +
							"or, when no other apply runs, find the session that holds the lock in pg_stat_activity, as an apply that was stopped may leave it, " +
							"and end it with pg_terminate_backend; ending a session in its commit does not undo a commit that the server has made, " +
							"as for a session that waits for a synchronous standby: the commit stays on that server, and a synchronous standby may lack it, " +
							"so run kortopi plan after you end the session, before you apply again\n" +
							"kortopi: nothing was changed\n"
						if code != exitError || stderr != wantNext {
							t.Errorf("the next kortopi apply = %d, stderr\n%s\nwant %d, stderr\n%s", code, stderr, exitError, wantNext)
						}
					}
					db.Exec(t, "SELECT pg_cancel_backend("+pid+")")
					if !gaveUp {
						code := r.wait(t)
						if code != exitOK || r.stderr.String() != notice+standbyNote || !strings.HasSuffix(r.stdout.String(), "\nApplied: 0 inserted, 1 updated, 0 deleted.\n") {
							t.Errorf("kortopi apply = %d, stdout\n%s\nstderr\n%s\nwant %d, the result, and the line of the interrupt",
								code, r.stdout.String(), r.stderr.String(), exitOK)
						}
					}
					// The commit ran to its end on the server, and the question
					// that the error names says so.
					for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
						if got := db.Query(t, "SELECT label, pg_xact_status('"+xid+"') FROM m.status WHERE code = 'paid'"); fmt.Sprint(got) == "[[Paid in full committed]]" {
							return
						}
					}
					t.Errorf("the commit did not change the row: %v", db.Query(t, "SELECT *, pg_xact_status('"+xid+"') FROM m.status"))
				})
			}
		})
	}
}

// TestCommitRejectedAfterAnInterruptCommand interrupts `kortopi apply` while
// its commit waits, through a stand-in for a connection pooler that holds
// the commit and then refuses it. The interrupt does not stop the commit,
// which the refusal then ends: kortopi prints that error, and not that the
// apply was stopped, and that nothing was changed.
//
// A constraint trigger deferred to the commit, which made the commit wait
// for a lock and then refused it on the lock timeout before, runs after the
// last write, before the checks of the apply (ADR-0084): an interrupt while
// it waits stops the apply, whose commit has not started.
func TestCommitRejectedAfterAnInterruptCommand(t *testing.T) {
	notice := "kortopi: " + errCommitStarted.Error() + "\n"
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			t.Run("a constraint trigger deferred to the commit", func(t *testing.T) {
				t.Parallel()
				db := srv.Database(t)
				db.Exec(t, statusSchema+atCommitTrigger)
				e := connect(t, db)
				dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
				lockHolder(t, db, "SELECT pg_advisory_xact_lock(4242)")
				r, interrupt := e.start(t, nil, "apply", "--dir", dir, "--lock-timeout", "2s")
				waitForKortopi(t, db, "wait_event = 'advisory'")
				interrupt()
				code := r.wait(t)
				want := "kortopi: interrupted: the apply was stopped\nkortopi: nothing was changed\n"
				if code != exitError || r.stderr.String() != want {
					t.Errorf("kortopi apply = %d, stderr\n%s\nwant %d, stderr\n%s", code, r.stderr.String(), exitError, want)
				}
				if got := db.Query(t, "SELECT label FROM m.status WHERE code = 'paid'"); got[0][0] != "Paid" {
					t.Errorf("the stopped apply changed the row: %v", got)
				}
			})
			t.Run("the commit", func(t *testing.T) {
				t.Parallel()
				db := srv.Database(t)
				db.Exec(t, statusSchema)
				p := startProxy(t, db, heldRefuseCommit)
				e := connect(t, db).through(p)
				dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
				r, interrupt := e.start(t, nil, "apply", "--dir", dir)
				select {
				case <-p.committing:
				case <-time.After(time.Minute):
					t.Fatal("the apply did not commit")
				}
				interrupt()
				r.stderr.waitFor(t, notice)
				close(p.release)
				code := r.wait(t)
				want := notice + "kortopi: commit: query timeout: " + fromBetween + "\nkortopi: nothing was changed\n"
				if code != exitError || r.stderr.String() != want {
					t.Errorf("kortopi apply = %d, stderr\n%s\nwant %d, stderr\n%s", code, r.stderr.String(), exitError, want)
				}
				if got := db.Query(t, "SELECT label FROM m.status WHERE code = 'paid'"); got[0][0] != "Paid" {
					t.Errorf("the refused commit changed the row: %v", got)
				}
			})
		})
	}
}

// TestDeferredConstraintsWaitCommand ends the wait of a constraint trigger
// deferred to the commit, which an apply runs after its last write with SET
// CONSTRAINTS ALL IMMEDIATE (ADR-0084), by statement_timeout of the session
// and by a cancel of another session. The error is the one of a wait that
// ends in any statement of an apply, with no advice about the constraint
// trigger, which did not fail.
func TestDeferredConstraintsWaitCommand(t *testing.T) {
	const wantErr = "kortopi: run the constraints deferred to the commit: canceling statement due to {cause}: " +
		"the statement was cancelled, by statement_timeout or by another session, often while it waited for a lock that another session holds: " +
		"run the apply again once that session has released the lock, or allow the statement more time\nkortopi: nothing was changed\n"
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, cancel := range []bool{false, true} {
				t.Run(fmt.Sprint("cancel ", cancel), func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, statusSchema+atCommitTrigger)
					e := connect(t, db).withOptions("-c lock_timeout=60s -c statement_timeout=2s")
					cause := "statement timeout"
					if cancel {
						e = connect(t, db).withOptions("-c lock_timeout=60s")
						cause = "user request"
					}
					dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
					holder := lockHolder(t, db, "SELECT pg_advisory_xact_lock(4242)")
					r, _ := e.start(t, nil, "apply", "--dir", dir)
					if cancel {
						pid := waitForKortopi(t, db, "wait_event = 'advisory'")
						db.Exec(t, "SELECT pg_cancel_backend("+pid+")")
					}
					code := r.wait(t)
					if err := holder.Rollback(t.Context()); err != nil {
						t.Fatal(err)
					}
					if want := strings.ReplaceAll(wantErr, "{cause}", cause); code != exitError || r.stderr.String() != want {
						t.Errorf("kortopi apply = %d, stderr\n%s\nwant %d, stderr\n%s", code, r.stderr.String(), exitError, want)
					}
					if got := db.Query(t, "SELECT string_agg(code || '=' || label, ' ' ORDER BY code) FROM m.status"); got[0][0] != "open=Open paid=Paid" {
						t.Errorf("rows after the failed apply: %v", got)
					}
				})
			}
		})
	}
}

// TestLockTimeoutCommand gives each command --lock-timeout 200ms, and the
// session a lock_timeout of 20s of its own in PGOPTIONS. In each phase where
// the run waits for a lock that another session holds, the wait ends after
// the time of the flag, and the run says so and names the flag (ADR-0044).
// The message names the flag for the lock_timeout of the session too, so the
// test times the wait itself on the server (pgtest.DB.WatchLockWaits), and
// not the run, whose time a busy machine stretches without any lock.
func TestLockTimeoutCommand(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			tableLock := "LOCK TABLE m.status IN ACCESS EXCLUSIVE MODE"
			for _, tt := range []struct {
				name     string
				lock     string
				schema   string
				command  string
				errParts []string
			}{
				{
					name: "the reads of a plan", lock: tableLock, command: "plan",
					errParts: []string{"another session holds a lock on a table or on rows that the plan needs, and the plan waited for it as long as --lock-timeout 200ms allows: " +
						"nothing was changed: run the plan again once that session has released the lock\n"},
				},
				{
					name: "the reads of an export", lock: tableLock, command: "export",
					errParts: []string{"another session holds a lock on a table or on rows that the export needs, and the export waited for it as long as --lock-timeout 200ms allows: " +
						"nothing was changed: run the export again once that session has released the lock\n"},
				},
				{
					name: "the reads of an apply", lock: tableLock, command: "apply",
					errParts: []string{"another session holds a lock on a table or on rows that the apply needs, and the apply waited for it as long as --lock-timeout 200ms allows: " +
						"run the apply again once that session has released the lock\nkortopi: nothing was changed\n"},
				},
				{
					name: "the wait for another apply", lock: fmt.Sprintf("SELECT pg_advisory_xact_lock(%d)", kortopiLock), command: "apply",
					errParts: []string{"(SQLSTATE 55P03): the other apply held the lock of kortopi longer than --lock-timeout 200ms allows, " +
						"and behind a connection pooler, the other apply may have waited all that time for a server connection of the pool that this apply held: run the apply again once the other apply has ended, or", "kortopi: nothing was changed\n"},
				},
				{
					name: "the writes", lock: "SELECT 1 FROM m.status WHERE code = 'paid' FOR UPDATE", command: "apply",
					errParts: []string{"kortopi: update table m.status: canceling statement due to lock timeout: another session holds a lock on a table or on rows that the apply needs, " +
						"and the apply waited for it as long as --lock-timeout 200ms allows: run the apply again once that session has released the lock\nkortopi: nothing was changed\n"},
				},
				{
					// A constraint trigger deferred to the commit runs after the
					// last write, before the checks of the apply (ADR-0084), and
					// no longer in the commit. Its wait ends as a write's does.
					name: "the constraints deferred to the commit", lock: "SELECT pg_advisory_xact_lock(4242)", schema: atCommitTrigger, command: "apply",
					errParts: []string{"kortopi: run the constraints deferred to the commit: canceling statement due to lock timeout: " +
						"another session holds a lock on a table or on rows that the apply needs, " +
						"and the apply waited for it as long as --lock-timeout 200ms allows: run the apply again once that session has released the lock\nkortopi: nothing was changed\n"},
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, statusSchema+tt.schema)
					e := connect(t, db).withOptions("-c lock_timeout=20s")
					dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
					args := []string{tt.command, "--dir", dir, "--lock-timeout", "200ms"}
					if tt.command == "export" {
						args = []string{"export", "--dir", t.TempDir(), "--table", "m.status", "--lock-timeout", "200ms"}
					}
					holder := lockHolder(t, db, tt.lock)
					waits := db.WatchLockWaits(t)
					code, _, stderr := e.command(t, args...)
					longest := waits()
					// The rows can be read once the lock is free.
					if err := holder.Rollback(t.Context()); err != nil {
						t.Fatal(err)
					}
					if longest.Took > pgtest.LockWaitLimit {
						t.Errorf("kortopi %s waited %v for a lock (%s), want the wait to end after --lock-timeout 200ms, not after the lock_timeout of the session",
							tt.command, longest.Took, longest.Lock)
					}
					if code != exitError {
						t.Errorf("kortopi %s exit status %d, want %d; stderr:\n%s", tt.command, code, exitError, stderr)
					}
					for _, p := range tt.errParts {
						if !strings.Contains(stderr, p) {
							t.Errorf("kortopi %s stderr:\n%s\nwant it to hold %q", tt.command, stderr, p)
						}
					}
					if got := db.Query(t, "SELECT string_agg(code || '=' || label, ' ' ORDER BY code) FROM m.status"); got[0][0] != "open=Open paid=Paid" {
						t.Errorf("rows after the lock timeout: %v", got)
					}
				})
			}
		})
	}
}
