//go:build integration

package pgtest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// LockWaitLimit is how long a session of kortopi may wait for a lock, by the
// clock of the server, in the tests of --lock-timeout, which give the flag
// 200ms and the session a lock_timeout of 20s of its own (ADR-0044). A
// timer of the server ends a wait that the flag bounds, and on a busy
// machine the end of a wait has come up to 2.3s after its timer. A wait
// that the flag does not bound lasts until the lock_timeout of the session
// ends it, and WatchLockWaits, which looks every 100ms, sees it pass the
// limit in the 5 seconds before that.
const LockWaitLimit = 15 * time.Second

// longestWaitSQL selects how long the session of kortopi in the database
// that has waited longest for a lock has waited so far, in milliseconds by
// the clock of the server, and the type and the mode of the lock, or no row
// when no session of kortopi waits. pg_locks.waitstart is when the wait
// began, so the time before it does not count.
const longestWaitSQL = `SELECT (extract(epoch FROM clock_timestamp() - l.waitstart) * 1000)::bigint, l.locktype || ' ' || l.mode
	FROM pg_locks AS l JOIN pg_stat_activity AS a ON a.pid = l.pid
	WHERE NOT l.granted AND l.waitstart IS NOT NULL AND a.datname = current_database() AND a.application_name = 'kortopi'
	ORDER BY l.waitstart LIMIT 1`

// LockWait is a wait of kortopi for a lock: how long it lasted, and the type
// and the mode of the lock, such as "relation AccessShareLock".
type LockWait struct {
	Took time.Duration
	Lock string
}

// WatchLockWaits watches the sessions of kortopi in the database, those
// with the application_name kortopi, while they wait for a lock, on a
// connection of its own, until the function that it returns is called.
// That function returns the longest wait that it saw. It times each wait on
// the server, from its start, and not the run around it: on a busy machine,
// the connection and the reads of the catalogs before the wait take many
// seconds.
func (db *DB) WatchLockWaits(t *testing.T) func() LockWait {
	t.Helper()
	conn, err := pgx.ConnectConfig(t.Context(), db.Config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	var longest LockWait
	go func() {
		// The watch ends with ctx, and the close takes a context that has
		// not ended.
		defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
		for {
			var ms int64
			var lock string
			err := conn.QueryRow(ctx, longestWaitSQL).Scan(&ms, &lock)
			switch {
			case ctx.Err() != nil:
				done <- nil
				return
			case errors.Is(err, pgx.ErrNoRows):
			case err != nil:
				done <- err
				return
			case time.Duration(ms)*time.Millisecond > longest.Took:
				longest = LockWait{Took: time.Duration(ms) * time.Millisecond, Lock: lock}
			}
			select {
			case <-ctx.Done():
				done <- nil
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	return func() LockWait {
		t.Helper()
		stop()
		if err := <-done; err != nil {
			t.Fatalf("watch the waits of kortopi for locks: %v", err)
		}
		return longest
	}
}
