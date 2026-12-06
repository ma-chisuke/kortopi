//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/dialect"
)

// detachSchema is a plan that a partitioned table of orders references, with
// an order of the plan to delete in its first partition, and the action
// ON DELETE of the key appended (ADR-0048).
func detachSchema(action string) string {
	return `
CREATE SCHEMA app;
CREATE TABLE app.plans (code text PRIMARY KEY, name text NOT NULL);
INSERT INTO app.plans VALUES ('basic', 'Basic'), ('legacy', 'Legacy');
CREATE TABLE app.orders (id int PRIMARY KEY, plan_code text CONSTRAINT orders_plan_code_fkey REFERENCES app.plans ` + action + `) PARTITION BY RANGE (id);
CREATE TABLE app.orders_1 PARTITION OF app.orders FOR VALUES FROM (1) TO (11);
CREATE TABLE app.orders_2 PARTITION OF app.orders FOR VALUES FROM (11) TO (21);
INSERT INTO app.orders VALUES (1, 'legacy'), (11, 'basic');
`
}

// detachRows prints the plans and the orders, wherever they are.
const detachRows = `SELECT (SELECT string_agg(code, ' ' ORDER BY code) FROM app.plans)
	|| ' / ' || (SELECT string_agg(id || ':' || plan_code, ' ' ORDER BY id) FROM app.orders_1)
	|| ' / ' || (SELECT string_agg(id || ':' || plan_code, ' ' ORDER BY id) FROM app.orders_2)`

// detachConcurrently starts DETACH PARTITION ... CONCURRENTLY of app.orders_1
// in a session of its own, waits until its first phase has committed, and
// returns a channel that gets its end: its second phase waits for the
// transactions that hold a lock on app.orders or on the partition, the apply
// among them, which read the table in the walk of the deletions.
func detachConcurrently(t *testing.T, db testDB) <-chan error {
	t.Helper()
	conn, err := pgx.ConnectConfig(t.Context(), db.Config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	done := make(chan error, 1)
	go func() {
		_, err := conn.Exec(t.Context(), "ALTER TABLE app.orders DETACH PARTITION app.orders_1 CONCURRENTLY")
		done <- err
	}()
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if got := db.Query(t, "SELECT inhdetachpending FROM pg_inherits WHERE inhrelid = 'app.orders_1'::regclass"); len(got) == 1 && got[0][0] == "t" {
			return done
		}
	}
	t.Fatal("the first phase of the detach did not commit")
	return nil
}

// waitDone waits for the end of a statement that another session runs, and
// fails the test when it failed or did not end within a minute.
func waitDone(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the other session: %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the other session did not end")
	}
}

// waitNoSecondSession fails the test unless the database has no session of
// kortopi but the session of the apply s within a minute: the second session
// of the check after the deletions has gone (ADR-0048).
func waitNoSecondSession(t *testing.T, db testDB, s *Session) {
	t.Helper()
	query := fmt.Sprintf("SELECT pid, state, query FROM pg_stat_activity WHERE datname = current_database() AND application_name = 'kortopi' AND pid <> %d", s.pid)
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if len(db.Query(t, query)) == 0 {
			return
		}
	}
	t.Errorf("the second session of the check is still there: %v", db.Query(t, query))
}

// A partition that another session begins to detach with DETACH PARTITION
// ... CONCURRENTLY, between the walk and the deletions, is left out of the
// check of a foreign key NO ACTION at once, so the deletion of a plan that a
// row of the partition references succeeds, where the plan said that it
// fails. The first phase of the detach takes no lock that the apply keeps
// out, but the comparison of the schema after the deletions sees the detach
// that it began, and the apply stops (ADR-0048).
func TestApplyAfterADetachConcurrently(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, detachSchema(""))
			s := db.applySession(t, db.Config, writeFiles(t, map[string]string{"app/plans.csv": "code,name\nbasic,Basic\n"}))
			req := request(t, s, csvTable("app", "plans", "code", "name"), nil, config.ModeSync)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			e, err := s.Effects(t.Context(), []declaration.TableName{req.Table.Name})
			if err != nil {
				t.Fatal(err)
			}
			if steps := e.Tables[0].Steps; len(steps) != 1 || steps[0].Rows != 1 || steps[0].OnDelete != "NO ACTION" {
				t.Fatalf("steps = %+v, want 1 row of NO ACTION", steps)
			}
			before := db.Query(t, detachRows)
			done := detachConcurrently(t, db)
			_, err = s.Delete(t.Context(), req)
			if err == nil {
				err = s.checkEffect(t.Context())
			}
			if err == nil {
				err = s.PrepareCommit(t.Context())
			}
			if err == nil {
				err = s.Commit(t.Context())
			}
			want := "another session changed the schema while the apply ran: it began to detach partition app.orders_1 of table app.orders after the apply began, " +
				"so the deletions may have done other than the plan shows: the apply stops before its commit, and nothing was changed: " +
				"run the apply again, and make schema changes before an apply, not while it runs"
			if err == nil || err.Error() != want {
				t.Errorf("apply: %v\nwant %s", err, want)
			}
			if err := s.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			waitDone(t, done)
			if got := db.Query(t, detachRows); !slices.EqualFunc(got, before, slices.Equal) {
				t.Errorf("rows after the failed apply: %v, want %v", got, before)
			}
		})
	}
}

// A foreign key deferred to the commit is checked at the commit with the
// partitions of the newest catalogs, so a detach that begins after the
// check of the deletions would make the commit leave a row that references
// a plan that is gone. The check after the deletions runs the constraints
// deferred to the commit first, before it compares the schema, so the key
// fails there, and nothing changes (ADR-0048).
func TestDeferredKeyBeforeADetach(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, detachSchema("DEFERRABLE INITIALLY DEFERRED"))
			s := db.applySession(t, db.Config, writeFiles(t, map[string]string{"app/plans.csv": "code,name\nbasic,Basic\n"}))
			req := request(t, s, csvTable("app", "plans", "code", "name"), nil, config.ModeSync)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Effects(t.Context(), []declaration.TableName{req.Table.Name}); err != nil {
				t.Fatal(err)
			}
			before := db.Query(t, detachRows)
			if _, err := s.Delete(t.Context(), req); err != nil {
				t.Fatalf("delete: %v", err)
			}
			err := s.checkEffect(t.Context())
			if err == nil {
				// What the check let through: a detach after it, and a commit
				// that skips the partition.
				done := detachConcurrently(t, db)
				err = s.Commit(t.Context())
				_ = s.Close(t.Context())
				waitDone(t, done)
				t.Fatalf("the check after the deletions passed, and the commit returned %v: rows %v, want %v",
					err, db.Query(t, detachRows), before)
			}
			want := `run the constraints deferred to the commit: update or delete on table "plans" violates foreign key constraint "orders_plan_code_fkey" on table "orders" ` +
				`(detail: Key (code)=(legacy) is still referenced from table "orders".) (constraint: orders_plan_code_fkey): ` +
				"a foreign key deferred to the commit failed when the apply checked it after every write, its deletions among them: " +
				"a row refers to a row that does not exist, or a row that the apply deleted is still referenced: " +
				"declare the referenced row, or keep in the declaration a row that other rows reference"
			if err.Error() != want {
				t.Errorf("check: %v\nwant %s", err, want)
			}
			if err := s.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := db.Query(t, detachRows); !slices.EqualFunc(got, before, slices.Equal) {
				t.Errorf("rows after the failed apply: %v, want %v", got, before)
			}
		})
	}
}

// A unique key deferred to the commit that two declared rows break fails
// when the check after the deletions runs the constraints deferred to the
// commit, with advice that holds once every write of the apply has run, its
// deletions among them, and nothing changes (ADR-0048).
func TestDeferredUniqueKeyAfterTheDeletions(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA m;
				CREATE TABLE m.plan (id int PRIMARY KEY, code text NOT NULL CONSTRAINT plan_code_key UNIQUE DEFERRABLE INITIALLY DEFERRED);
				INSERT INTO m.plan VALUES (1, 'basic'), (2, 'legacy');
			`)
			dir := writeFiles(t, map[string]string{"m/plan.csv": "id,code\n1,basic\n3,extra\n4,extra\n", "kortopi.toml": "[tables.\"m.plan\"]\nmode = \"sync\"\n"})
			decl, err := declaration.Load(dir, Parser{})
			if err != nil {
				t.Fatal(err)
			}
			settings, err := config.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			before := db.Query(t, "SELECT string_agg(id || ':' || code, ' ' ORDER BY id) FROM m.plan")
			_, err = applyThrough(t, db.Config, decl, settings, true)
			want := `run the constraints deferred to the commit: duplicate key value violates unique constraint "plan_code_key" ` +
				`(detail: Key (code)=(extra) already exists.) (constraint: plan_code_key): a unique key or a primary key deferred to the commit failed ` +
				"when the apply checked it after every write, its deletions among them: two rows hold the same value of the key: " +
				"change the declared value, or the row of the database that holds it"
			if err == nil || err.Error() != want {
				t.Errorf("apply = %v\nwant %s", err, want)
			}
			if got := db.Query(t, "SELECT string_agg(id || ':' || code, ' ' ORDER BY id) FROM m.plan"); !slices.EqualFunc(got, before, slices.Equal) {
				t.Errorf("rows after the failed apply: %v, want %v", got, before)
			}
		})
	}
}

// VACUUM FULL of a system catalog that another session starts while an
// apply runs waits for the lock that the apply holds on the catalog, and the
// read of the catalog by the second session of the check waits behind it: a
// cycle through kortopi that PostgreSQL cannot see. The read of the second
// session has a lock timeout of its own, 5 seconds, or --lock-timeout when
// that is shorter, so the apply stops before its commit, nothing changes,
// and the second session is gone (ADR-0048).
func TestCheckThatWaitsForACatalog(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name        string
				lockTimeout time.Duration
				bound       string
			}{
				{name: "without --lock-timeout", bound: "5s, the most that the check waits"},
				{name: "with a shorter --lock-timeout", lockTimeout: 300 * time.Millisecond, bound: "300ms, as --lock-timeout allows"},
			} {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, schemaCheckSchema)
					s, err := ConnectConfig(t.Context(), db.Config, Options{
						Dir: writeFiles(t, map[string]string{"m/plan.csv": "id,code\n1,basic\n"}), Apply: true, LockTimeout: tt.lockTimeout,
					})
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = s.Close(context.Background()) })
					req := request(t, s, csvTable("m", "plan", "id", "code"), []string{"code"}, config.ModeSync)
					if _, err := s.Diff(t.Context(), req); err != nil {
						t.Fatal(err)
					}
					if _, err := s.Effects(t.Context(), []declaration.TableName{req.Table.Name}); err != nil {
						t.Fatal(err)
					}
					if _, err := s.Delete(t.Context(), req); err != nil {
						t.Fatal(err)
					}
					before := db.Query(t, schemaCheckRows)

					// The walk read pg_trigger in the transaction of the apply,
					// which holds its lock until the end.
					conn, err := pgx.ConnectConfig(t.Context(), db.Config)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = conn.Close(context.Background()) })
					done := make(chan error, 1)
					go func() {
						_, err := conn.Exec(t.Context(), "VACUUM FULL pg_catalog.pg_trigger")
						done <- err
					}()
					waitForQuery(t, db, "VACUUM FULL pg_catalog.pg_trigger", "wait_event_type = 'Lock'")

					ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
					defer cancel()
					err = s.checkEffect(ctx)
					// The whole error: the advice of a wait of the apply itself,
					// which --lock-timeout governs, is not added to it.
					want := "the check after the deletions reads the schema of the tables that they reach through a second connection, " +
						"and its read waited " + tt.bound + ", for a lock on a system catalog, so the apply stops before its commit, and nothing was changed: " +
						"another session holds such a lock, or waits for one behind the apply itself, as VACUUM FULL of a catalog waits for the lock of the apply on it: " +
						"run the apply again once that session has ended: ERROR: canceling statement due to lock timeout (SQLSTATE 55P03)"
					if err == nil || ctx.Err() != nil || err.Error() != want {
						t.Errorf("check: %v\nwant %s", err, want)
					}
					waitNoSecondSession(t, db, s)
					if err := s.Close(context.Background()); err != nil {
						t.Fatal(err)
					}
					waitDone(t, done)
					if got := db.Query(t, schemaCheckRows); !slices.EqualFunc(got, before, slices.Equal) {
						t.Errorf("rows after the failed apply: %v, want %v", got, before)
					}
				})
			}
		})
	}
}

// waitForQuery waits until a session of the database runs query in the
// state that cond says, as a condition on pg_stat_activity, and fails the
// test after a minute.
func waitForQuery(t *testing.T, db testDB, query, cond string) {
	t.Helper()
	sql := "SELECT pid FROM pg_stat_activity WHERE datname = current_database() AND query = " + quoteLiteral(query) + " AND " + cond
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if len(db.Query(t, sql)) > 0 {
			return
		}
	}
	t.Fatalf("no session runs %q with %s", query, cond)
}

// quoteLiteral quotes s as a standard string literal of SQL.
func quoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// stubbornCheck is a function that the cancel requests of kortopi do not
// stop (stubbornBody).
var stubbornCheck = `
CREATE FUNCTION t.stubborn() RETURNS void LANGUAGE plpgsql AS $$` + stubbornBody("") + ` $$;
`

// An interrupt that comes while the second session of the check reads the
// catalogs ends the session of the apply first, with a wait of its own,
// while the cancel request of the interrupt has not ended the read of the
// second session yet: the apply rolls back and its process goes. The second
// session closes after its read has ended, and, as the server did not end
// it, is named in a line of its own, as the read-only session of the check,
// with its process ID (ADR-0043, ADR-0048). The wait of the second session is
// an hour long, as the function sleeps, so that a machine however slow sees
// the order: the second interrupt ends it.
func TestInterruptDuringTheCheck(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, schemaCheckSchema+stubbornCheck)
			ctx, interrupt := context.WithCancel(t.Context())
			defer interrupt()
			giveUp := make(chan struct{})
			s, err := ConnectConfig(ctx, db.Config, Options{
				Dir: writeFiles(t, map[string]string{"m/plan.csv": "id,code\n1,basic\n"}), Apply: true, cancelWait: time.Hour, GiveUp: giveUp,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close(context.Background()) })
			req := request(t, s, csvTable("m", "plan", "id", "code"), []string{"code"}, config.ModeSync)
			if _, err := s.Diff(ctx, req); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Effects(ctx, []declaration.TableName{req.Table.Name}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Delete(ctx, req); err != nil {
				t.Fatal(err)
			}
			before := db.Query(t, schemaCheckRows)
			applyPID := s.pid
			s.beforeNewestRead = "SELECT t.stubborn()"
			checked := make(chan error, 1)
			go func() { checked <- s.checkEffect(ctx) }()
			checkPID := waitForBackend(t, db, "wait_event = 'PgSleep'")
			interrupt()
			select {
			case err := <-checked:
				if err == nil {
					t.Fatal("the check went on after the interrupt")
				}
			case <-time.After(time.Minute):
				t.Fatal("the check did not stop")
			}
			// The check returned at the interrupt, and handed the read of the
			// second session, which the cancel request has not ended, to the
			// close of the session.
			if s.peek == nil || s.peek.reading == nil {
				t.Fatal("the check waited for the read of the second session to end before it returned")
			}
			closed := make(chan error, 1)
			go func() { closed <- s.Close(context.Background()) }()
			// The session of the apply ends first: its process, and its locks
			// with it, go while the close still waits for the read of the
			// second session.
			waitGone(t, db, applyPID)
			select {
			case err := <-closed:
				t.Fatalf("Close returned without waiting for the read of the second session: %v", err)
			default:
			}
			// The second interrupt ends the wait for the second session.
			close(giveUp)
			select {
			case err = <-closed:
			case <-time.After(time.Minute):
				t.Fatal("Close did not return")
			}
			want := fmt.Sprintf("a second interrupt gave up the wait for the server to end the read-only session of the check after the deletions: "+
				"its query may still run on the server, and hold or wait for a lock on a system catalog, until the server notices that kortopi has gone: "+
				`find the session in pg_stat_activity, where application_name is "kortopi" and pid is %d, `+
				"and end it with SELECT pg_cancel_backend(pid) FROM pg_stat_activity WHERE pid = %d AND xact_start = '",
				checkPID, checkPID)
			var notEnded *dialect.NotEndedError
			if !errors.As(err, &notEnded) || !strings.HasPrefix(notEnded.Message, want) || !strings.HasSuffix(notEnded.Message, "', "+
				"or, if it does not end, with the same statement with pg_terminate_backend in place of pg_cancel_backend: "+
				"the condition on xact_start, when the transaction of the session began, keeps the statement from ending a later transaction of the process, "+
				"and a statement that returns no row ended nothing") {
				t.Errorf("Close = %v\nwant %s...", err, want)
			}
			if got := db.Query(t, schemaCheckRows); !slices.EqualFunc(got, before, slices.Equal) {
				t.Errorf("rows after the interrupt: %v, want %v", got, before)
			}
			// The second session still runs, as the error says, until someone
			// ends it, in the transaction that the error names.
			waitForBackend(t, db, fmt.Sprintf("pid = %d AND state = 'active'", checkPID))
			endAsTheLineSays(t, db, checkPID, err.Error())
		})
	}
}

// An interrupt that comes as the second session of the check closes after
// its read, and a second interrupt that gives up the wait, leave that session
// for the server to end: the close of the apply names it, as the read-only
// session of the check, in a line of its own after the line of the session
// of the apply, which the second interrupt gave up too (ADR-0043, ADR-0048).
func TestInterruptAsTheCheckClosesItsSession(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, schemaCheckSchema)
			ctx, interrupt := context.WithCancel(t.Context())
			defer interrupt()
			giveUp := make(chan struct{})
			s, err := ConnectConfig(ctx, db.Config, Options{
				Dir: writeFiles(t, map[string]string{"m/plan.csv": "id,code\n1,basic\n"}), Apply: true, GiveUp: giveUp,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close(context.Background()) })
			req := request(t, s, csvTable("m", "plan", "id", "code"), []string{"code"}, config.ModeSync)
			if _, err := s.Diff(ctx, req); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Effects(ctx, []declaration.TableName{req.Table.Name}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Delete(ctx, req); err != nil {
				t.Fatal(err)
			}
			before := db.Query(t, schemaCheckRows)
			applyPID := s.pid
			var checkPID int32
			var checkStart time.Time
			s.beforeNewestClose = func(peek *Session) {
				checkPID, checkStart = peek.pid, peek.xactStart
				// The start that the line gives is the xact_start of the
				// process while its transaction is open, before it closes.
				wantSession(t, db, checkPID, fmt.Sprintf("pid = %d AND xact_start = '%s'", checkPID, serverTime(checkStart)))
				interrupt()
				close(giveUp)
				// Both sessions notice the second interrupt in the background.
				for deadline := time.Now().Add(time.Minute); !peek.gaveUp() || !s.gaveUp(); time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Error("the sessions did not notice the second interrupt")
						return
					}
				}
			}
			if err := s.checkEffect(ctx); err == nil {
				t.Fatal("the check went on after the interrupt")
			}
			err = s.Close(context.Background())
			check := fmt.Sprintf("a second interrupt gave up the wait for the server to end the read-only session of the check after the deletions: "+
				"its query may still run on the server, and hold or wait for a lock on a system catalog, until the server notices that kortopi has gone: "+
				`find the session in pg_stat_activity, where application_name is "kortopi" and pid is %d, `+
				"and end it with SELECT pg_cancel_backend(pid) FROM pg_stat_activity WHERE pid = %d AND xact_start = '%s', "+
				"or, if it does not end, with the same statement with pg_terminate_backend in place of pg_cancel_backend: "+
				"the condition on xact_start, when the transaction of the session began, keeps the statement from ending a later transaction of the process, "+
				"and a statement that returns no row ended nothing", checkPID, checkPID, serverTime(checkStart))
			var notEnded *dialect.NotEndedError
			if !errors.As(err, &notEnded) || !strings.HasPrefix(notEnded.Message, "a second interrupt gave up the wait for the server to end the session of the apply: ") ||
				!strings.HasSuffix(notEnded.Message, "\n"+check) {
				t.Errorf("Close = %v\nwant the line of the apply, then\n%s", err, check)
			}
			waitGone(t, db, applyPID)
			waitGone(t, db, checkPID)
			if got := db.Query(t, schemaCheckRows); !slices.EqualFunc(got, before, slices.Equal) {
				t.Errorf("rows after the interrupt: %v, want %v", got, before)
			}
		})
	}
}

// The second session of the check names the server and the database that it
// reached, and they must be those of the apply: a second session that
// reaches another database of the same server, as a proxy or a connection
// pooler can send it, stops the apply before its commit, and nothing
// changes (ADR-0048).
func TestCheckThatReachesAnotherDatabase(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, schemaCheckSchema)
			s := db.applySession(t, db.Config, writeFiles(t, map[string]string{"m/plan.csv": "id,code\n1,basic\n"}))
			s.adjustNewest = func(cfg *pgx.ConnConfig, pinned string) string {
				cfg.Database = "postgres"
				return pinned
			}
			req := request(t, s, csvTable("m", "plan", "id", "code"), []string{"code"}, config.ModeSync)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Effects(t.Context(), []declaration.TableName{req.Table.Name}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Delete(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			before := db.Query(t, schemaCheckRows)
			if err := s.checkEffect(t.Context()); !errors.Is(err, errOtherServer) {
				t.Errorf("check: %v\nwant %v", err, errOtherServer)
			}
			if err := s.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := db.Query(t, schemaCheckRows); !slices.EqualFunc(got, before, slices.Equal) {
				t.Errorf("rows after the failed apply: %v, want %v", got, before)
			}
		})
	}
}

// A second session of the check whose connection closes once its transaction
// has begun, here at a server that answers the start of the transaction and
// closes the connection at the next statement, before kortopi read its
// process ID, stops the apply; the session may go on on the server, so the
// close of the apply names it in a line of its own after the error of the
// check, and not in that error (ADR-0075).
func TestCheckWhoseConnectionClosesAfterItsBegin(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, schemaCheckSchema)
			closes := startFake(t, endAt(func(m pgproto3.FrontendMessage) bool {
				_, ok := m.(*pgproto3.Parse)
				return ok
			}, nil))
			s, err := ConnectConfig(t.Context(), db.Config, Options{Dir: writeFiles(t, map[string]string{"m/plan.csv": "id,code\n1,basic\n"}), Apply: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close(context.Background()) })
			s.adjustNewest = func(*pgx.ConnConfig, string) string { return closes }
			req := request(t, s, csvTable("m", "plan", "id", "code"), []string{"code"}, config.ModeSync)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Effects(t.Context(), []declaration.TableName{req.Table.Name}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Delete(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			err = s.checkEffect(t.Context())
			const start = "the check after the deletions, which reads the schema of the tables that they reach through a second connection, " +
				"could not open it, so the apply stops, and nothing was changed: set the settings of the session: "
			if err == nil || !strings.HasPrefix(err.Error(), start) || strings.Contains(err.Error(), "\n") || errors.As(err, new(*dialect.NotEndedError)) {
				t.Errorf("check = %v\nwant one line that starts with\n%s", err, start)
			}
			want := "the connection closed before PostgreSQL said that the read-only session of the check after the deletions ended: " +
				"kortopi does not know the process ID of the session: its query may still run on the server, and hold or wait for a lock on a system catalog, " +
				"until it ends and the server notices that the connection has closed: " +
				`a session in pg_stat_activity where application_name is "kortopi" may also be of another run: `
			var notEnded *dialect.NotEndedError
			if err := s.Close(t.Context()); !errors.As(err, &notEnded) || !strings.HasPrefix(notEnded.Message, want) || strings.Contains(notEnded.Message, "\n") {
				t.Errorf("Close = %v\nwant the line of the second session alone, which starts with\n%s", err, want)
			}
		})
	}
}

// A second session of the check whose connection closes during its read,
// here as the test closes its socket while the read waits in pg_sleep, stops
// the apply with the error of the check, and its query may run on: the close
// of the apply names the second session in a line of its own, with its
// process ID. Without something between, the cancel request that the driver
// sends as it drops the connection ends the query, and the server then ends
// the session (ADR-0075).
func TestCheckWhoseConnectionClosesDuringItsRead(t *testing.T) {
	const sleep = "SELECT pg_catalog.pg_sleep(60)"
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, schemaCheckSchema)
			s, err := ConnectConfig(t.Context(), db.Config, Options{Dir: writeFiles(t, map[string]string{"m/plan.csv": "id,code\n1,basic\n"}), Apply: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close(context.Background()) })
			conns := make(chan net.Conn, 1)
			s.adjustNewest = func(cfg *pgx.ConnConfig, pinned string) string {
				cfg.AfterNetConnect = func(_ context.Context, _ *pgconn.Config, conn net.Conn) (net.Conn, error) {
					conns <- conn
					return conn, nil
				}
				return pinned
			}
			s.beforeNewestRead = sleep
			req := request(t, s, csvTable("m", "plan", "id", "code"), []string{"code"}, config.ModeSync)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Effects(t.Context(), []declaration.TableName{req.Table.Name}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Delete(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			checked := make(chan error, 1)
			go func() { checked <- s.checkEffect(t.Context()) }()
			pid := waitForBackend(t, db, "state = 'active' AND query = '"+sleep+"'")
			if err := (<-conns).Close(); err != nil {
				t.Fatal(err)
			}
			const start = "the check after the deletions, which reads the schema of the tables that they reach through a second connection, failed"
			if err := <-checked; err == nil || !strings.HasPrefix(err.Error(), start) || errors.As(err, new(*dialect.NotEndedError)) {
				t.Errorf("check = %v\nwant an error that starts with\n%s", err, start)
			}
			want := "the connection closed before PostgreSQL said that the read-only session of the check after the deletions ended: " +
				"its query may still run on the server, and hold or wait for a lock on a system catalog, until it ends and the server notices that the connection has closed: " +
				fmt.Sprintf(`find the session in pg_stat_activity, where application_name is "kortopi" and pid is %d, and end it with `, pid) +
				"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE "
			var notEnded *dialect.NotEndedError
			if err := s.Close(t.Context()); !errors.As(err, &notEnded) || !strings.HasPrefix(notEnded.Message, want) || strings.Contains(notEnded.Message, "\n") {
				t.Fatalf("Close = %v\nwant the line of the second session alone, which starts with\n%s", err, want)
			}
			waitGone(t, db, pid)
		})
	}
}

// A second session of the check whose connection closes after its read had
// its answer, here as kortopi closes the socket before the close of the
// session, runs nothing on the server, idle in its read-only transaction,
// which the server ends as it reads the closed connection: the check passes,
// the apply commits, and its close says nothing of the second session
// (ADR-0075).
func TestCheckWhoseConnectionClosesAfterItsRead(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, schemaCheckSchema)
			s := db.applySession(t, db.Config, writeFiles(t, map[string]string{"m/plan.csv": "id,code\n1,basic\n"}))
			var checkPID int32
			s.beforeNewestClose = func(peek *Session) {
				checkPID = peek.pid
				if err := peek.conn.PgConn().Conn().Close(); err != nil {
					t.Error(err)
				}
			}
			req := request(t, s, csvTable("m", "plan", "id", "code"), []string{"code"}, config.ModeSync)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Effects(t.Context(), []declaration.TableName{req.Table.Name}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Delete(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			before := db.Query(t, schemaCheckRows)
			if err := s.checkEffect(t.Context()); err != nil {
				t.Fatalf("check: %v", err)
			}
			if checkPID == 0 {
				t.Fatal("the second session did not read its process ID")
			}
			if err := s.Commit(t.Context()); err != nil {
				t.Fatalf("commit: %v", err)
			}
			if err := s.Close(t.Context()); err != nil {
				t.Errorf("Close = %v, want nothing of the second session", err)
			}
			if got := db.Query(t, schemaCheckRows); slices.EqualFunc(got, before, slices.Equal) {
				t.Errorf("rows after the commit: %v, want the deletion", got)
			}
			waitGone(t, db, checkPID)
		})
	}
}

// A second session of the check that a server, here one that never answers,
// does not let start within its bound stops the apply, with an error that
// names the bound; the line of its attempt names no setting, since the bound
// is not the connect_timeout of the settings alone.
func TestCheckConnectTimeout(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, schemaCheckSchema)
			ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ln.Close() })
			go func() {
				var held []net.Conn
				defer func() {
					for _, c := range held {
						_ = c.Close()
					}
				}()
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					held = append(held, c)
				}
			}()
			cfg := db.Config.Copy()
			cfg.ConnectTimeout = time.Second
			s, err := ConnectConfig(t.Context(), cfg, Options{Dir: writeFiles(t, map[string]string{"m/plan.csv": "id,code\n1,basic\n"}), Apply: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close(context.Background()) })
			s.adjustNewest = func(*pgx.ConnConfig, string) string { return ln.Addr().String() }
			req := request(t, s, csvTable("m", "plan", "id", "code"), []string{"code"}, config.ModeSync)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Effects(t.Context(), []declaration.TableName{req.Table.Name}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Delete(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			err = s.checkEffect(t.Context())
			start := "the check after the deletions could not open its second connection within 1s, as connect_timeout allows, so the apply stops before its commit, " +
				"and nothing was changed: the server, or a connection pooler in front of it, did not accept a new connection in time, as a pooler whose pool is full holds one back: " +
				"run the apply again when the server accepts a connection, or apply without deleting rows: " +
				"cannot connect to database " + strconv.Quote(cfg.Database) + " as user " + strconv.Quote(cfg.User) + ":\n  "
			end := ": failed to receive message: timeout: context deadline exceeded"
			if err == nil || !strings.HasPrefix(err.Error(), start) || !strings.HasSuffix(err.Error(), end) || strings.Count(err.Error(), "\n") != 1 {
				t.Errorf("check = %v\nwant two lines, the first\n%s\nand the second ending with\n%s", err, start, end)
			}
		})
	}
}

// A warning that the server sends to the second session of the check is a
// note of the run, as one that it sends to the session of the apply, and
// the end of the run says how many the run did not show, once.
func TestCheckNotesTheWarningsOfTheServer(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, schemaCheckSchema)
			var notes strings.Builder
			s, err := ConnectConfig(runContext(t), db.Config, Options{Dir: writeFiles(t, map[string]string{"m/plan.csv": "id,code\n1,basic\n"}), Apply: true, Notes: &notes})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close(context.Background()) })
			req := request(t, s, csvTable("m", "plan", "id", "code"), []string{"code"}, config.ModeSync)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Effects(t.Context(), []declaration.TableName{req.Table.Name}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Delete(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			s.beforeNewestRead = "DO $$ BEGIN RAISE WARNING 'the check reads'; RAISE WARNING 'the check reads'; END $$"
			if err := s.checkEffect(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			want := "note: the server warned: the check reads\n" +
				"note: the server sent 1 more warning that repeated a warning above, which kortopi did not show\n"
			if notes.String() != want {
				t.Errorf("notes =\n%s\nwant\n%s", notes.String(), want)
			}
		})
	}
}

// An interrupt while the second session of the check connects, here to a
// server that never answers, ends the connection, and the session of the
// apply then rolls back and goes; no session of the check is left to name,
// and nothing changes (ADR-0043, ADR-0048).
func TestInterruptAsTheCheckConnects(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, schemaCheckSchema)
			ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ln.Close() })
			accepted := make(chan net.Conn, 1)
			go func() {
				if c, err := ln.Accept(); err == nil {
					accepted <- c
				}
			}()
			ctx, interrupt := context.WithCancel(t.Context())
			defer interrupt()
			s, err := ConnectConfig(ctx, db.Config, Options{Dir: writeFiles(t, map[string]string{"m/plan.csv": "id,code\n1,basic\n"}), Apply: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close(context.Background()) })
			s.adjustNewest = func(*pgx.ConnConfig, string) string { return ln.Addr().String() }
			req := request(t, s, csvTable("m", "plan", "id", "code"), []string{"code"}, config.ModeSync)
			if _, err := s.Diff(ctx, req); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Effects(ctx, []declaration.TableName{req.Table.Name}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Delete(ctx, req); err != nil {
				t.Fatal(err)
			}
			before := db.Query(t, schemaCheckRows)
			applyPID := s.pid
			checked := make(chan error, 1)
			go func() { checked <- s.checkEffect(ctx) }()
			select {
			case c := <-accepted:
				t.Cleanup(func() { _ = c.Close() })
			case <-time.After(time.Minute):
				t.Fatal("the second session did not connect")
			}
			interrupt()
			select {
			case err := <-checked:
				want := "the check after the deletions could not open its second connection: context canceled"
				if err == nil || err.Error() != want {
					t.Errorf("check: %v\nwant %s", err, want)
				}
			case <-time.After(time.Minute):
				t.Fatal("the check did not stop")
			}
			if err := s.Close(context.Background()); err != nil {
				t.Errorf("Close = %v, want nil", err)
			}
			checkEnded(t, db, applyPID)
			if got := db.Query(t, schemaCheckRows); !slices.EqualFunc(got, before, slices.Equal) {
				t.Errorf("rows after the interrupt: %v, want %v", got, before)
			}
		})
	}
}

// The check after the deletions runs the constraint triggers that the
// writes deferred to the commit before it compares anything, with the
// settings of the session, as the commit would run them (ADR-0037,
// ADR-0048).
func TestDeferredTriggersOfAnApplyThatDeletes(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, schemaCheckSchema+`
				CREATE TABLE public.at_commit (seen text NOT NULL);
				CREATE FUNCTION public.record_at_commit() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					INSERT INTO public.at_commit VALUES (current_setting('TimeZone') || ' | ' || current_setting('search_path'));
					RETURN NULL;
				END $$;
				CREATE CONSTRAINT TRIGGER orders_at_commit AFTER DELETE ON t.orders
					DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.record_at_commit();
			`)
			cfg := db.Config.Copy()
			cfg.RuntimeParams["options"] = "-c TimeZone=Asia/Tokyo -c search_path=t,public"
			s := db.applySession(t, cfg, writeFiles(t, map[string]string{"m/plan.csv": "id,code\n1,basic\n"}))
			req := request(t, s, csvTable("m", "plan", "id", "code"), []string{"code"}, config.ModeSync)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Effects(t.Context(), []declaration.TableName{req.Table.Name}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Delete(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			read := func() []string {
				rows, err := s.tx.Query(t.Context(), "SELECT seen FROM public.at_commit ORDER BY 1")
				if err != nil {
					t.Fatal(err)
				}
				got, err := pgx.CollectRows(rows, pgx.RowTo[string])
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			if seen := read(); len(seen) != 0 {
				t.Fatalf("before the check, the deferred trigger saw %v", seen)
			}
			if err := s.checkEffect(t.Context()); err != nil {
				t.Fatalf("check: %v", err)
			}
			// The cascade deleted order 2, of the plan legacy.
			if seen := read(); !slices.Equal(seen, []string{"Asia/Tokyo | t,public"}) {
				t.Errorf("after the check, the deferred trigger saw %v, want the settings of the session", seen)
			}
			answered := false
			if err := s.Commit(dialect.WithCommitAnswered(t.Context(), func() { answered = true })); err != nil {
				t.Fatal(err)
			}
			if !answered {
				t.Error("the session did not say that PostgreSQL answered the commit")
			}
			if got := db.Query(t, "SELECT count(*) FROM public.at_commit"); got[0][0] != "1" {
				t.Errorf("after the commit, the trigger ran %s times, want once", got[0][0])
			}
		})
	}
}

// A constraint trigger deferred to the commit, of the table whose rows the
// apply deletes, that updates a table that the deletions do not reach runs
// before the counts, and the error of the counts names the table that it
// changed, with advice that holds whichever table the trigger belongs to
// (ADR-0039, ADR-0048).
func TestDeferredTriggerThatChangesAnotherTable(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, schemaCheckSchema+`
				CREATE TABLE public.summary (plans int NOT NULL);
				INSERT INTO public.summary VALUES (2);
				CREATE FUNCTION public.count_plans() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					UPDATE public.summary SET plans = plans - 1;
					RETURN NULL;
				END $$;
				CREATE CONSTRAINT TRIGGER plan_summary AFTER DELETE ON m.plan
					DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.count_plans();
			`)
			dir := writeFiles(t, map[string]string{"m/plan.csv": "id,code\n1,basic\n", "kortopi.toml": "[tables.\"m.plan\"]\nkey = [\"code\"]\nmode = \"sync\"\n"})
			decl, err := declaration.Load(dir, Parser{})
			if err != nil {
				t.Fatal(err)
			}
			settings, err := config.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			before := db.Query(t, schemaCheckRows)
			_, err = applyThrough(t, db.Config, decl, settings, true)
			want := "after its first deletion, the database counted 1 update in table public.summary for the transaction, which the plan did not count: " +
				"a trigger or a rule of a table that the deletions reach, or a constraint trigger deferred to the commit, which the apply runs before this check, " +
				"did other than the plan shows, so nothing was written: check the triggers and the rules of the tables that the deletions reach, " +
				"and the constraint triggers of the tables that the apply writes, for one that changes table public.summary, " +
				"or, if it changes table public.summary on purpose, name the table in allow_unplanned_changes of " + filepath.Join(dir, "kortopi.toml")
			if err == nil || err.Error() != want {
				t.Errorf("apply = %v\nwant %s", err, want)
			}
			if got := db.Query(t, schemaCheckRows); !slices.EqualFunc(got, before, slices.Equal) {
				t.Errorf("rows after the failed apply: %v, want %v", got, before)
			}
		})
	}
}

// An apply whose settings name several hosts on one port reaches its server
// through one of them, and the second session of its check reaches the same
// address, with the settings of that host (ADR-0048). The first host, on the
// address ::1, refuses the connection of the apply, which reaches the second,
// on 127.0.0.1; it then passes every connection to another database of the
// server, as a proxy that sends a new connection elsewhere would, so a second
// session that followed the list of hosts would stop the apply.
func TestCheckThroughSeveralHosts(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, schemaCheckSchema)
			target := net.JoinHostPort(db.Config.Host, strconv.Itoa(int(db.Config.Port)))
			first, second := listenTwice(t)
			relayTo(t, first, target, true, "postgres")
			relayTo(t, second, target, false, "")
			_, port, err := net.SplitHostPort(second.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := pgx.ParseConfig(fmt.Sprintf("host=::1,127.0.0.1 port=%s user=%s password=%s dbname=%s sslmode=disable target_session_attrs=any",
				port, db.Config.User, db.Config.Password, db.Config.Database))
			if err != nil {
				t.Fatal(err)
			}
			dir := writeFiles(t, map[string]string{"m/plan.csv": "id,code\n1,basic\n", "kortopi.toml": "[tables.\"m.plan\"]\nkey = [\"code\"]\nmode = \"sync\"\n"})
			decl, err := declaration.Load(dir, Parser{})
			if err != nil {
				t.Fatal(err)
			}
			settings, err := config.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := applyThrough(t, cfg, decl, settings, true); err != nil {
				t.Fatalf("apply: %v", err)
			}
			if got := db.Query(t, schemaCheckRows); got[0][0] != "basic / 1:1:NULL 3:1:2" {
				t.Errorf("rows after the apply: %v", got)
			}
		})
	}
}

// listenTwice listens on one port of 127.0.0.1 and of ::1, and closes both
// listeners when the test ends.
func listenTwice(t *testing.T) (onIPv6, onIPv4 net.Listener) {
	t.Helper()
	var lc net.ListenConfig
	for range 20 {
		v4, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		_, port, err := net.SplitHostPort(v4.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		v6, err := lc.Listen(t.Context(), "tcp", net.JoinHostPort("::1", port))
		if err != nil {
			_ = v4.Close()
			continue
		}
		t.Cleanup(func() { _ = v4.Close(); _ = v6.Close() })
		return v6, v4
	}
	t.Fatal("no port of 127.0.0.1 is free on ::1 too")
	return nil, nil
}

// relayTo passes each connection that ln accepts to target. With refuseFirst,
// it closes the first one at once. With database, it names that database in
// the startup message of each connection instead of the one that the client
// names.
func relayTo(t *testing.T, ln net.Listener, target string, refuseFirst bool, database string) {
	t.Helper()
	go func() {
		for n := 0; ; n++ {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if n == 0 && refuseFirst {
				_ = c.Close()
				continue
			}
			go relay(c, target, database)
		}
	}()
}

// relay passes the bytes between c and a connection to target, until either
// side closes, after the startup message of c, which names database when it
// is not empty.
func relay(c net.Conn, target, database string) {
	defer func() { _ = c.Close() }()
	up, err := new(net.Dialer).DialContext(context.Background(), "tcp", target)
	if err != nil {
		return
	}
	defer func() { _ = up.Close() }()
	if database != "" {
		msg, err := readStartup(c)
		if err != nil {
			return
		}
		if _, err := up.Write(startupWithDatabase(msg, database)); err != nil {
			return
		}
	}
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(up, c)
		close(done)
	}()
	_, _ = io.Copy(c, up)
	_ = c.Close()
	<-done
}

// readStartup reads the startup message of the protocol of PostgreSQL from
// c: its length, which counts itself, and the rest.
func readStartup(c net.Conn) ([]byte, error) {
	head := make([]byte, 4)
	if _, err := io.ReadFull(c, head); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(head)
	if n < 8 || n > 1<<16 {
		return nil, fmt.Errorf("a startup message of %d bytes", n)
	}
	msg := make([]byte, n)
	copy(msg, head)
	if _, err := io.ReadFull(c, msg[4:]); err != nil {
		return nil, err
	}
	return msg, nil
}

// startupWithDatabase returns the startup message msg with the parameter
// database set to database: after the length and the version of the
// protocol, the parameters are pairs of strings that end with a zero byte,
// and a zero byte ends the list.
func startupWithDatabase(msg []byte, database string) []byte {
	fields := bytes.Split(bytes.TrimSuffix(msg[8:], []byte{0, 0}), []byte{0})
	out := slices.Clone(msg[4:8])
	for i := 0; i+1 < len(fields); i += 2 {
		value := fields[i+1]
		if string(fields[i]) == "database" {
			value = []byte(database)
		}
		out = append(out, fields[i]...)
		out = append(out, 0)
		out = append(out, value...)
		out = append(out, 0)
	}
	out = append(out, 0)
	n := len(out) + 4
	if n > 1<<16 {
		return msg
	}
	return append(binary.BigEndian.AppendUint32(nil, uint32(n)), out...)
}
