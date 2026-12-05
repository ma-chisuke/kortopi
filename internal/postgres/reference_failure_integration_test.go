//go:build integration

package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/dialect"
	"github.com/ma-chisuke/kortopi/internal/plan"
	"github.com/ma-chisuke/kortopi/internal/postgres/pgtest"
)

// regionSchema is a declared table of shops that references a partitioned
// table of regions, which the apply does not declare, and whose one
// partition holds the region us, with the options of the foreign key
// appended. The declared shop refers to the region eu, which no partition
// holds, so the key refuses it, and its check locks no partition.
func regionSchema(options string) string {
	return `
CREATE SCHEMA app;
CREATE TABLE app.regions (code text PRIMARY KEY) PARTITION BY LIST (code);
CREATE TABLE app.regions_us PARTITION OF app.regions FOR VALUES IN ('us');
CREATE TABLE app.shops (id integer PRIMARY KEY, region_code text NOT NULL CONSTRAINT shops_region_code_fkey REFERENCES app.regions (code) ` + options + `);
`
}

// The error of the insert into regionSchema, and its advice: when the read
// of the table of regions after the failure found it as the snapshot holds
// it, and when it could not tell.
const (
	regionRefused = `insert or update on table "shops" violates foreign key constraint "shops_region_code_fkey" ` +
		`(detail: Key (region_code)=(eu) is not present in table "regions".) (constraint: shops_region_code_fkey)`
	regionMissing  = "a row refers to a row that does not exist: declare the referenced row too, or correct the reference"
	regionNotKnown = "; or another session rewrote, truncated, or replaced table app.regions, which the key references, or changed its partitions, after the apply began, " +
		"so the check of the key may not have seen its rows, which kortopi could not rule out, as it could not read the table after the failure: " +
		"if so, run the apply again, and make schema changes before a run of kortopi, not during one"
	regionDeferred = "a deferred foreign key failed at the commit: a row refers to a row that does not exist, or a deleted row is still referenced"
)

// regionSession connects a session of an apply to the database of db
// through connect, which gives it the context of its run, and loads the
// declared shop of regionSchema, as a plan does. The session has a
// lock_timeout of 20 seconds of its own, which --lock-timeout does not
// replace after the transaction of the apply has ended, so that a read after
// the failure that waits for a lock on a table ends in the end, and a watch
// of the waits sees it pass pgtest.LockWaitLimit.
func regionSession(t *testing.T, db testDB, connect func(cfg *pgx.ConnConfig, opts Options) (*Session, error)) (*Session, plan.DiffRequest) {
	t.Helper()
	cfg := db.Config.Copy()
	cfg.RuntimeParams["lock_timeout"] = "20s"
	dir := writeFiles(t, map[string]string{"app/shops.csv": "id,region_code\n1,eu\n"})
	s, err := connect(cfg, Options{Dir: dir, Apply: true, LockTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	req := request(t, s, csvTable("app", "shops", "id", "region_code"), nil, config.ModeUpsert)
	if _, err := s.Diff(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	return s, req
}

// holdLock runs sql, which takes a lock, in a transaction of its own
// session, and keeps the transaction open until the test ends. It returns
// the session.
func holdLock(t *testing.T, db testDB, sql string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.ConnectConfig(t.Context(), db.Config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(t.Context(), "BEGIN; "+sql); err != nil {
		t.Fatal(err)
	}
	return conn
}

// connectIn returns the function that connects a session with ctx as the
// context of its run, for regionSession.
func connectIn(ctx context.Context) func(cfg *pgx.ConnConfig, opts Options) (*Session, error) {
	return func(cfg *pgx.ConnConfig, opts Options) (*Session, error) {
		return ConnectConfig(ctx, cfg, opts)
	}
}

// lockCatalog connects a session that locks the system catalog pg_inherits
// in ACCESS EXCLUSIVE mode, in a transaction of its own, and returns the
// function that starts it. That function returns once the session holds the
// lock, or waits for it behind the transaction of the apply, which read the
// catalog in its snapshot and holds a lock on it until it ends: a
// transaction whose statement failed holds none any more. The session holds
// the lock until the test ends. The function can run in another goroutine
// than the test, as a hook of the session does, so it returns its error.
func lockCatalog(t *testing.T, db testDB) func() error {
	t.Helper()
	conn, err := pgx.ConnectConfig(t.Context(), db.Config)
	if err != nil {
		t.Fatal(err)
	}
	watch, err := pgx.ConnectConfig(t.Context(), db.Config)
	if err != nil {
		t.Fatal(err)
	}
	var pid int32
	if err := conn.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	locked := make(chan error, 1)
	var started atomic.Bool
	t.Cleanup(func() {
		// The lock comes as the transaction of the apply ends, or a cancel
		// ends the wait for it.
		if started.Load() {
			// The error of the lock, as a cancel ends it, does not
			// matter once the test has ended.
			select {
			case err := <-locked:
				_ = err
			case <-time.After(10 * time.Second):
				_, _ = watch.Exec(context.Background(), "SELECT pg_cancel_backend($1)", pid)
				err := <-locked
				_ = err
			}
		}
		_ = conn.Close(context.Background())
		_ = watch.Close(context.Background())
	})
	return func() error {
		started.Store(true)
		go func() {
			_, err := conn.Exec(context.Background(), "BEGIN; LOCK TABLE pg_catalog.pg_inherits IN ACCESS EXCLUSIVE MODE")
			locked <- err
		}()
		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			var asked bool
			if err := watch.QueryRow(context.Background(), `SELECT EXISTS (SELECT FROM pg_locks
				WHERE pid = $1 AND relation = 'pg_catalog.pg_inherits'::regclass AND mode = 'AccessExclusiveLock')`, pid).Scan(&asked); err != nil {
				return err
			}
			if asked {
				return nil
			}
		}
		return errors.New("the session did not ask for the lock on pg_inherits")
	}
}

// checkNoLockWait fails the test unless the server process pid, the session
// of kortopi, has stopped waiting for a lock within 10 seconds, once its read
// after a failure ended on the client. A cancel request ends the wait on the
// server at once; a connection that kortopi broke without one leaves it
// waiting until the lock_timeout of the session, 20 seconds (regionSession),
// ends it, since the server does not see the broken connection while it
// waits.
func checkNoLockWait(t *testing.T, db testDB, pid uint32) {
	t.Helper()
	query := fmt.Sprintf("SELECT wait_event FROM pg_stat_activity WHERE pid = %d AND wait_event_type = 'Lock'", pid)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if len(db.Query(t, query)) == 0 {
			return
		}
	}
	t.Errorf("the read of kortopi ended, and its process %d still waits for a lock on the server: %v", pid, db.Query(t, query))
}

// The read of the table that a foreign key references, after the key refused
// a write of an apply, is a read after a failure (ADR-0055, ADR-0064): it runs
// after the rollback, without the lock_timeout of --lock-timeout, so it reads
// the partitions of the table by pg_inherits, with no function that takes a
// lock on a table, and a lock that another session holds on a partition does
// not hold it up; a lock on a system catalog holds it up until
// failureReadWait at most, and an interrupt ends it at once. Either ends the
// read on the server too, with a cancel request. When it cannot tell, the
// error of the write stays, with an advice that names the change of the table
// as a cause that kortopi could not rule out, also after an interrupt. The
// same holds for a key deferred to the commit, whose read comes after the
// commit that PostgreSQL refused.
//
// The waits are timed on the server (pgtest.WatchLockWaits), and the bounds
// are far from the outcome that they rule out: the session has a
// lock_timeout of 20 seconds of its own (regionSession), so a read that
// nothing else ends waits for the lock on the catalog for 20 seconds.
func TestReadOfAReferencedTableAfterAFailure(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, deferred := range []bool{false, true} {
				name, options, want := "insert", "", "insert into table app.shops: "+regionRefused+": "+regionMissing
				if deferred {
					name, options, want = "commit", "DEFERRABLE INITIALLY DEFERRED", "commit: "+regionRefused+": "+regionDeferred
				}
				// write runs the insert and, for a key deferred to the
				// commit, the commit, under ctx, and returns the error.
				write := func(ctx context.Context, s *Session, req plan.DiffRequest) error {
					if _, err := s.Insert(ctx, req); err != nil || !deferred {
						return err
					}
					if err := s.PrepareCommit(ctx); err != nil {
						return err
					}
					// The commit runs under a context that no interrupt
					// cancels, as an apply runs it.
					return s.Commit(context.WithoutCancel(ctx))
				}
				t.Run(name+", a lock on a partition of the referenced table", func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, regionSchema(options))
					holdLock(t, db, "LOCK TABLE app.regions_us IN ACCESS EXCLUSIVE MODE")
					s, req := regionSession(t, db, connectIn(runContext(t)))
					waits := db.WatchLockWaits(t)
					err := write(t.Context(), s, req)
					if longest := waits(); longest.Took > pgtest.LockWaitLimit {
						t.Errorf("the apply waited %v for a lock (%s), want no wait for the lock on the partition", longest.Took, longest.Lock)
					}
					if err == nil || err.Error() != want {
						t.Errorf("apply:\n%v\nwant\n%s", err, want)
					}
				})
				for _, interrupted := range []bool{false, true} {
					label := ", a lock on a system catalog"
					if interrupted {
						label += ", and an interrupt"
					}
					t.Run(name+label, func(t *testing.T) {
						db := database(t, srv)
						db.Exec(t, regionSchema(options))
						ctx, interrupt := context.WithCancel(runContext(t))
						defer interrupt()
						s, req := regionSession(t, db, connectIn(ctx))
						if interrupted {
							// The bound of the read is longer than the
							// lock_timeout of the session, so that only the
							// interrupt ends the read in time.
							s.failureWait = time.Minute
						}
						pid := s.conn.PgConn().PID()
						// Another session locks pg_inherits once the write
						// failed, or waits for it behind the transaction of
						// the apply until the commit that PostgreSQL refuses.
						lock := lockCatalog(t, db)
						run := func() error { return write(ctx, s, req) }
						var lockErr error
						var answered atomic.Bool
						if deferred {
							if _, err := s.Insert(ctx, req); err != nil {
								t.Fatal(err)
							}
							if err := s.PrepareCommit(ctx); err != nil {
								t.Fatal(err)
							}
							if err := lock(); err != nil {
								t.Fatal(err)
							}
							// The session says that PostgreSQL answered the
							// commit before it reads after the refusal, so
							// that the command does not say that the commit
							// waits for its answer at the interrupt.
							run = func() error {
								return s.Commit(dialect.WithCommitAnswered(context.WithoutCancel(ctx), func() {
									if !answered.CompareAndSwap(false, true) {
										t.Error("the session said twice that PostgreSQL answered the commit")
									}
								}))
							}
						} else {
							s.afterFailedWrite = func() { lockErr = lock() }
						}
						waits := db.WatchLockWaits(t)
						ended := make(chan error, 1)
						go func() { ended <- run() }()
						var interruptedAt time.Time
						if interrupted {
							waitForBackend(t, db, "wait_event = 'relation'")
							if deferred && !answered.Load() {
								t.Error("the session reads after the refused commit, and has not said that PostgreSQL answered it")
							}
							interruptedAt = time.Now()
							interrupt()
						}
						var err error
						select {
						case err = <-ended:
						case <-time.After(time.Minute):
							t.Fatal("the apply did not end")
						}
						if deferred && !answered.Load() {
							t.Error("the session did not say that PostgreSQL answered the commit")
						}
						// The interrupt ends the read with a cancel request,
						// which takes a new connection, so the apply ends
						// within a second or two of it, also on a busy
						// machine; a read that the interrupt did not end would
						// wait 20 seconds.
						if after := time.Since(interruptedAt); interrupted && after > 10*time.Second {
							t.Errorf("the apply ended %s after the interrupt, want it to end the read at once", after)
						}
						if lockErr != nil {
							t.Fatal(lockErr)
						}
						var first *dialect.FailedBeforeInterruptError
						if err == nil || err.Error() != want+regionNotKnown || !deferred && errors.As(err, &first) != interrupted {
							t.Errorf("apply:\n%v\nwant the error of the write, with the advice of facts not known\n%s", err, want+regionNotKnown)
						}
						checkNoLockWait(t, db, pid)
						// The bound of the read ends its wait after 2 seconds,
						// and the interrupt at once, where a wait that nothing
						// ends lasts 20 seconds.
						if longest := waits(); longest.Took > pgtest.LockWaitLimit {
							t.Errorf("the read after the failure waited %v for a lock (%s), want the bound of the read, %s, or the interrupt, to end it",
								longest.Took, longest.Lock, failureReadWait)
						}
					})
				}
				if deferred {
					continue
				}
				t.Run(name+", an interrupt after the failure", func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, regionSchema(options))
					ctx, interrupt := context.WithCancel(runContext(t))
					defer interrupt()
					s, req := regionSession(t, db, connectIn(ctx))
					s.afterFailedWrite = interrupt
					// Nothing holds the reads up here, so a read that ran
					// would find the table of regions as the snapshot shows
					// it, and the advice would not name its change: the
					// advice of facts not known shows that none ran.
					err := write(ctx, s, req)
					var first *dialect.FailedBeforeInterruptError
					if err == nil || err.Error() != want+regionNotKnown || !errors.As(err, &first) {
						t.Errorf("apply:\n%v\nwant the error of the write, with the advice of facts not known\n%s", err, want+regionNotKnown)
					}
				})
			}
		})
	}
}

// The table that a foreign key references holds a partition that a DETACH
// PARTITION ... CONCURRENTLY that was cancelled left pending detach.
// PostgreSQL leaves the partition out of the table, so the read of the table
// after a write that the key refused leaves it out, and so does the reading
// of the snapshot that it compares with: the error of the write does not say
// that another session detached or dropped a partition after the apply
// began, which it used to (ADR-0064). The check of the key leaves the rows
// of the partition out too, so a row that refers to one of them is refused.
func TestReferencedTableWithAPendingDetach(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			for _, tt := range []struct {
				name, code string
			}{
				{name: "a row that no partition holds", code: "eu"},
				{name: "a row of the partition pending detach", code: "us"},
			} {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, regionSchema("")+`
						CREATE TABLE app.regions_jp PARTITION OF app.regions FOR VALUES IN ('jp');
						INSERT INTO app.regions VALUES ('us'), ('jp');
					`)
					db.LeaveDetachPending(t, "app.regions", "app.regions_us")
					dir := writeFiles(t, map[string]string{"app/shops.csv": "id,region_code\n1," + tt.code + "\n"})
					s, err := ConnectConfig(runContext(t), db.Config, Options{Dir: dir, Apply: true, LockTimeout: 2 * time.Second})
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = s.Close(context.Background()) })
					req := request(t, s, csvTable("app", "shops", "id", "region_code"), nil, config.ModeUpsert)
					if _, err := s.Diff(t.Context(), req); err != nil {
						t.Fatal(err)
					}
					_, err = s.Insert(t.Context(), req)
					want := `insert into table app.shops: insert or update on table "shops" violates foreign key constraint "shops_region_code_fkey" ` +
						`(detail: Key (region_code)=(` + tt.code + `) is not present in table "regions".) (constraint: shops_region_code_fkey): ` + regionMissing
					if err == nil || err.Error() != want {
						t.Errorf("apply:\n%v\nwant\n%s", err, want)
					}
				})
			}
		})
	}
}
