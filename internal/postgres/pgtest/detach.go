//go:build integration

package pgtest

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// LeaveDetachPending leaves partition of the partitioned table parent, both
// names as SQL names them, pending detach, as a DETACH PARTITION ...
// CONCURRENTLY does when it is cancelled while it waits: a first session
// reads parent and keeps its transaction open, a second one runs the detach,
// whose first transaction marks the partition pending in pg_inherits and
// commits, and whose second transaction waits for the transactions that hold
// a lock on parent, the first session's, and a third session cancels the
// detach with pg_cancel_backend. The first session then commits.
// pg_inherits.inhdetachpending stays true until ALTER TABLE ... DETACH
// PARTITION ... FINALIZE. The first session reads parent with ONLY, which
// locks none of its partitions, so that a partition that no session can
// read, as a foreign table whose wrapper has no handler, can be left pending
// too.
func (db *DB) LeaveDetachPending(t *testing.T, parent, partition string) {
	t.Helper()
	reader := db.connect(t)
	defer func() { _ = reader.Close(context.Background()) }()
	if _, err := reader.Exec(t.Context(), "BEGIN; SELECT count(*) FROM ONLY "+parent); err != nil {
		t.Fatal(err)
	}
	detacher := db.connect(t)
	defer func() { _ = detacher.Close(context.Background()) }()
	var pid uint32
	if err := detacher.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	detached := make(chan error, 1)
	go func() {
		_, err := detacher.Exec(context.Background(), "ALTER TABLE "+parent+" DETACH PARTITION "+partition+" CONCURRENTLY")
		detached <- err
	}()
	// The second transaction of the detach waits for the first session once
	// the first transaction has committed.
	pending := "SELECT 1 FROM pg_inherits WHERE inhrelid = '" + strings.ReplaceAll(partition, "'", "''") + "'::regclass AND inhdetachpending"
	waits := "SELECT 1 FROM pg_stat_activity WHERE pid = " + strconv.FormatUint(uint64(pid), 10) + " AND wait_event_type = 'Lock'"
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		if len(db.Query(t, pending)) == 1 && len(db.Query(t, waits)) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the detach of %s did not wait for the first session", partition)
		}
	}
	db.Exec(t, "SELECT pg_cancel_backend("+strconv.FormatUint(uint64(pid), 10)+")")
	var pgErr *pgconn.PgError
	select {
	case err := <-detached:
		if !errors.As(err, &pgErr) || pgErr.Code != "57014" {
			t.Fatalf("the detach of %s ended with %v, want it cancelled", partition, err)
		}
	case <-time.After(time.Minute):
		t.Fatalf("the detach of %s did not end after its cancel", partition)
	}
	if _, err := reader.Exec(t.Context(), "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if len(db.Query(t, pending)) != 1 {
		t.Fatalf("partition %s is not pending detach", partition)
	}
}

// connect opens a connection to the database as the superuser.
func (db *DB) connect(t *testing.T) *pgx.Conn {
	t.Helper()
	conn, err := pgx.ConnectConfig(t.Context(), db.Config)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}
