//go:build integration

package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/dialect"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// failureSchema is a partitioned table of one partition, and another table
// with a trigger of its updates, which a read of the triggers of the
// partitioned table meets and leaves out. With trigger true, the only
// trigger of the partitioned table, on its partition, writes the code in
// capitals, so that the declared abc meets the stored ABC on the index of
// the match key.
func failureSchema(trigger bool) string {
	sql := `CREATE SCHEMA m;
		CREATE TABLE m.pt (code text, region integer, PRIMARY KEY (code, region)) PARTITION BY LIST (region);
		CREATE TABLE m.pt1 PARTITION OF m.pt FOR VALUES IN (1);
		CREATE TABLE m.other (id integer);
		CREATE FUNCTION m.noop() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END$$;
		CREATE TRIGGER noop BEFORE UPDATE ON m.other FOR EACH ROW EXECUTE FUNCTION m.noop();`
	if trigger {
		sql += `INSERT INTO m.pt VALUES ('ABC', 1);
		CREATE FUNCTION m.upper_code() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			NEW.code := upper(NEW.code);
			RETURN NEW;
		END$$;
		CREATE TRIGGER upper_code BEFORE INSERT ON m.pt1 FOR EACH ROW EXECUTE FUNCTION m.upper_code();`
	}
	return sql
}

// The errors of the insert into failureSchema: with the trigger of the
// partition, which the read after the failure finds, or with facts not
// known; and without a trigger, which the read tells.
const (
	failureStart = `insert into table m.pt: duplicate key value violates unique constraint "pt1_pkey" (detail: Key (code, region)=(%s, 1) already exists.) ` +
		"(constraint: pt1_pkey): another transaction inserted a row with the key of a row to insert after the apply read table m.pt"
	withTrigger = ", or a trigger of the insert changed the key of a row to insert to the key of a row that the table holds, so nothing was written: " +
		"run the apply again, and if it fails again, check the triggers of table m.pt"
	withoutTrigger = ", so nothing was written: run the apply again"
)

// failureSession connects a session of an apply to the database of db
// through connect, which gives it the context of its run, and loads the
// declared row abc of failureSchema, as a plan does.
func failureSession(t *testing.T, db testDB, connect func(cfg *pgx.ConnConfig, opts Options) (*Session, error)) (*Session, plan.DiffRequest) {
	t.Helper()
	dir := writeFiles(t, map[string]string{"m/pt.csv": "code,region\nabc,1\n"})
	s, err := connect(db.Config, Options{Dir: dir, Apply: true, LockTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	req := request(t, s, csvTable("m", "pt", "code", "region"), nil, config.ModeSync)
	if _, err := s.Diff(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	return s, req
}

// The reads that tell the cause of a failed write read the catalogs alone,
// after the rollback that drops the lock_timeout of --lock-timeout: they
// find a trigger that only a partition has, and a lock that another session
// holds on a partition, which it got as the rollback released the locks of
// the apply, does not hold them up. An interrupt that comes after the
// failure ends them at once, and the error of the write is the error of the
// apply, with the advice of facts not known (ADR-0055).
func TestApplyReadsAfterAFailure(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			t.Run("a trigger only on a partition", func(t *testing.T) {
				db := database(t, srv)
				db.Exec(t, failureSchema(true))
				s, req := failureSession(t, db, func(cfg *pgx.ConnConfig, opts Options) (*Session, error) {
					return ConnectConfig(runContext(t), cfg, opts)
				})
				_, err := s.Insert(t.Context(), req)
				if want := fmt.Sprintf(failureStart, "ABC") + withTrigger; err == nil || err.Error() != want {
					t.Errorf("insert:\n%v\nwant\n%s", err, want)
				}
			})
			t.Run("a lock that another session holds", func(t *testing.T) {
				db := database(t, srv)
				db.Exec(t, failureSchema(false))
				s, req := failureSession(t, db, func(cfg *pgx.ConnConfig, opts Options) (*Session, error) {
					return ConnectConfig(runContext(t), cfg, opts)
				})
				// Another transaction inserts the key, and the insert of the
				// apply waits for it.
				other, err := pgx.ConnectConfig(t.Context(), db.Config)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = other.Close(context.Background()) })
				if _, err := other.Exec(t.Context(), "BEGIN; INSERT INTO m.pt VALUES ('abc', 1)"); err != nil {
					t.Fatal(err)
				}
				inserted := make(chan error, 1)
				go func() {
					_, err := s.Insert(t.Context(), req)
					inserted <- err
				}()
				waitForBackend(t, db, "wait_event_type = 'Lock'")
				// A third session waits for the lock of the partition behind
				// the insert, and holds it from the rollback on.
				locker, err := pgx.ConnectConfig(t.Context(), db.Config)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = locker.Close(context.Background()) })
				var lockerPID int32
				if err := locker.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&lockerPID); err != nil {
					t.Fatal(err)
				}
				locked := make(chan error, 1)
				go func() {
					_, err := locker.Exec(context.Background(), "BEGIN; LOCK TABLE m.pt1 IN ACCESS EXCLUSIVE MODE")
					locked <- err
				}()
				waitForLock(t, db, lockerPID)
				if _, err := other.Exec(t.Context(), "COMMIT"); err != nil {
					t.Fatal(err)
				}
				select {
				case err = <-inserted:
				case <-time.After(time.Minute):
					t.Fatal("the insert did not end")
				}
				// A read that waited for the lock would end at its bound,
				// with facts not known, and name a trigger.
				if want := fmt.Sprintf(failureStart, "abc") + withoutTrigger; err == nil || err.Error() != want {
					t.Errorf("insert:\n%v\nwant\n%s", err, want)
				}
				if err := <-locked; err != nil {
					t.Errorf("lock: %v", err)
				}
			})
			// A lock on a system catalog holds the reads up until their
			// bound, or until an interrupt, which ends them at once.
			for _, interrupted := range []bool{false, true} {
				t.Run(fmt.Sprintf("a lock on a system catalog, interrupt %v", interrupted), func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, failureSchema(false))
					ctx, interrupt := context.WithCancel(runContext(t))
					defer interrupt()
					s, req := failureSession(t, db, func(cfg *pgx.ConnConfig, opts Options) (*Session, error) {
						return ConnectConfig(ctx, cfg, opts)
					})
					other, err := pgx.ConnectConfig(t.Context(), db.Config)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = other.Close(context.Background()) })
					if _, err := other.Exec(t.Context(), "BEGIN; INSERT INTO m.pt VALUES ('abc', 1)"); err != nil {
						t.Fatal(err)
					}
					inserted := make(chan error, 1)
					go func() {
						_, err := s.Insert(ctx, req)
						inserted <- err
					}()
					waitForBackend(t, db, "wait_event = 'transactionid'")
					locker, err := pgx.ConnectConfig(t.Context(), db.Config)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = locker.Close(context.Background()) })
					if _, err := locker.Exec(t.Context(), "BEGIN; LOCK TABLE pg_catalog.pg_trigger IN ACCESS EXCLUSIVE MODE"); err != nil {
						t.Fatal(err)
					}
					if _, err := other.Exec(t.Context(), "COMMIT"); err != nil {
						t.Fatal(err)
					}
					failed := time.Now()
					if interrupted {
						waitForBackend(t, db, "wait_event = 'relation'")
						failed = time.Now()
						interrupt()
					}
					select {
					case err = <-inserted:
					case <-time.After(time.Minute):
						t.Fatal("the insert did not end")
					}
					elapsed := time.Since(failed)
					if _, err := locker.Exec(context.Background(), "ROLLBACK"); err != nil {
						t.Fatal(err)
					}
					var first *dialect.FailedBeforeInterruptError
					if want := fmt.Sprintf(failureStart, "abc") + withTrigger; err == nil || err.Error() != want || errors.As(err, &first) != interrupted {
						t.Errorf("insert:\n%v\nwant the error of the write, with the advice of facts not known\n%s", err, want)
					}
					switch {
					case interrupted && elapsed > time.Second:
						t.Errorf("the insert ended %s after the interrupt", elapsed)
					case !interrupted && (elapsed < failureReadWait-time.Second || elapsed > failureReadWait+5*time.Second):
						t.Errorf("the insert ended %s after the failure, want about the bound of the reads, %s", elapsed, failureReadWait)
					}
				})
			}
			t.Run("an interrupt after the failure", func(t *testing.T) {
				db := database(t, srv)
				db.Exec(t, failureSchema(false))
				ctx, interrupt := context.WithCancel(runContext(t))
				defer interrupt()
				s, req := failureSession(t, db, func(cfg *pgx.ConnConfig, opts Options) (*Session, error) {
					return ConnectConfig(ctx, cfg, opts)
				})
				// Another transaction inserts the key after the snapshot of
				// the apply: without a trigger, the reads would say that it
				// alone wrote the key.
				db.Exec(t, "INSERT INTO m.pt VALUES ('abc', 1)")
				var interrupted time.Time
				s.afterFailedWrite = func() {
					interrupted = time.Now()
					interrupt()
				}
				_, err := s.Insert(ctx, req)
				elapsed := time.Since(interrupted)
				var first *dialect.FailedBeforeInterruptError
				if want := fmt.Sprintf(failureStart, "abc") + withTrigger; err == nil || err.Error() != want || !errors.As(err, &first) {
					t.Errorf("insert:\n%v\nwant the error of the write, with the advice of facts not known\n%s", err, want)
				}
				if elapsed > failureReadWait {
					t.Errorf("the insert ended %s after the interrupt, more than the bound of the reads, %s", elapsed, failureReadWait)
				}
			})
		})
	}
}

// waitForLock waits until the session pid waits for a lock, and fails the
// test after a minute.
func waitForLock(t *testing.T, db testDB, pid int32) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if len(db.Query(t, fmt.Sprintf("SELECT 1 FROM pg_stat_activity WHERE pid = %d AND wait_event_type = 'Lock'", pid))) == 1 {
			return
		}
	}
	t.Fatal("the session did not wait for the lock")
}
