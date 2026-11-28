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
)

// failureSchema is a partitioned table whose only trigger, on its partition,
// writes the code in capitals after a sleep of %s seconds, so that the
// declared abc meets the stored ABC on the index of the match key.
const failureSchema = `CREATE SCHEMA m;
	CREATE TABLE m.pt (code text, region integer, PRIMARY KEY (code, region)) PARTITION BY LIST (region);
	CREATE TABLE m.pt1 PARTITION OF m.pt FOR VALUES IN (1);
	INSERT INTO m.pt VALUES ('ABC', 1);
	CREATE FUNCTION m.upper_code() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN
		NEW.code := upper(NEW.code);
		PERFORM pg_sleep(%s);
		RETURN NEW;
	END$$;
	CREATE TRIGGER upper_code BEFORE INSERT ON m.pt1 FOR EACH ROW EXECUTE FUNCTION m.upper_code();`

// failureError is the error of the insert into failureSchema: the read after
// the failure found the trigger of the partition.
const failureError = `insert into table m.pt: duplicate key value violates unique constraint "pt1_pkey" (detail: Key (code, region)=(ABC, 1) already exists.) ` +
	"(constraint: pt1_pkey): another transaction inserted a row with the key of a row to insert after the apply read table m.pt, " +
	"or a trigger of the insert changed the key of a row to insert to the key of a row that the table holds, so nothing was written: " +
	"run the apply again, and if it fails again, check the triggers of table m.pt"

// The reads that tell the cause of a failed write read the catalogs alone,
// after the rollback that drops the lock_timeout of --lock-timeout: another
// session that holds a lock on a partition, which it got as the rollback
// released the locks of the apply, does not hold them up. An interrupt that
// comes after the failure does not stop them, and the error of the write is
// the error of the apply, not the interrupt (ADR-0055).
func TestApplyReadsAfterAFailure(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			t.Run("a lock that another session holds", func(t *testing.T) {
				db := database(t, srv)
				db.Exec(t, fmt.Sprintf(failureSchema, "1"))
				dir := writeFiles(t, map[string]string{"m/pt.csv": "code,region\nabc,1\n"})
				s, err := ConnectConfig(runContext(t), db.Config, Options{Dir: dir, Apply: true, LockTimeout: 2 * time.Second})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Close(context.Background()) })
				req := request(t, s, csvTable("m", "pt", "code", "region"), nil, config.ModeSync)
				if _, err := s.Diff(t.Context(), req); err != nil {
					t.Fatal(err)
				}
				inserted := make(chan error, 1)
				go func() {
					_, err := s.Insert(t.Context(), req)
					inserted <- err
				}()
				waitForBackend(t, db, "wait_event = 'PgSleep'")
				// Another session waits for the lock of the partition behind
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
				for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
					rows := db.Query(t, fmt.Sprintf("SELECT 1 FROM pg_stat_activity WHERE pid = %d AND wait_event_type = 'Lock'", lockerPID))
					if len(rows) == 1 {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("the other session did not wait for the lock")
					}
				}
				// The insert fails after the sleep of a second; a read that
				// waited for the lock would end only at its bound,
				// closeTimeout, with no facts.
				select {
				case err = <-inserted:
				case <-time.After(closeTimeout - 2*time.Second):
					t.Fatal("the error of the insert waited for the lock of the other session")
				}
				if err == nil || err.Error() != failureError {
					t.Errorf("insert:\n%v\nwant\n%s", err, failureError)
				}
				if err := <-locked; err != nil {
					t.Errorf("lock: %v", err)
				}
			})
			t.Run("an interrupt after the failure", func(t *testing.T) {
				db := database(t, srv)
				db.Exec(t, fmt.Sprintf(failureSchema, "0"))
				dir := writeFiles(t, map[string]string{"m/pt.csv": "code,region\nabc,1\n"})
				ctx, interrupt := context.WithCancel(runContext(t))
				defer interrupt()
				s, err := ConnectConfig(ctx, db.Config, Options{Dir: dir, Apply: true})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Close(context.Background()) })
				req := request(t, s, csvTable("m", "pt", "code", "region"), nil, config.ModeSync)
				if _, err := s.Diff(ctx, req); err != nil {
					t.Fatal(err)
				}
				s.afterFailedWrite = interrupt
				_, err = s.Insert(ctx, req)
				var first *dialect.FailedBeforeInterruptError
				if err == nil || err.Error() != failureError || !errors.As(err, &first) {
					t.Errorf("insert:\n%v\nwant the error of the write\n%s", err, failureError)
				}
			})
		})
	}
}
