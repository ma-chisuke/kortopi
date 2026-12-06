//go:build integration

package postgres

import (
	"context"
	"strings"
	"sync"
	"testing"
)

// The guard of the tests watches each session that connects with the
// configuration of a test database: the read of the settings of an apply
// and a read in one round trip after its transaction pass, and a query in
// the mode of the session after the transaction is reported, both of its
// round trips, though the server answers it without a connection pooler
// between (ADR-0072).
func TestTripGuardWatchesASession(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			var mu sync.Mutex
			var reported []string
			cfg := db.Config.Copy()
			cfg.Tracer = tripGuard{report: func(trip string) {
				mu.Lock()
				defer mu.Unlock()
				reported = append(reported, trip)
			}}
			ctx := runContext(t)
			s, err := ConnectConfig(ctx, cfg, Options{Dir: t.TempDir(), Apply: true})
			if err != nil {
				t.Fatal(err)
			}
			// The transaction ends here, so the close finds none to roll back.
			defer func() { _ = s.Close(context.Background()) }()
			if err := s.tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			var n int64
			if err := s.queryRowOutside(ctx, "SELECT $1::pg_catalog.int8", 7).Scan(&n); err != nil || n != 7 {
				t.Fatalf("queryRowOutside = %d, %v, want 7", n, err)
			}
			mu.Lock()
			if len(reported) != 0 {
				t.Errorf("the guard reported %q, want nothing before the query in two round trips", reported)
			}
			mu.Unlock()
			if err := s.conn.QueryRow(ctx, "SELECT $1::pg_catalog.int8", 7).Scan(&n); err != nil || n != 7 {
				t.Fatalf("a query in two round trips = %d, %v, want 7", n, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(reported) != 2 || !strings.Contains(reported[0], "the first of two") || !strings.Contains(reported[1], "the second of two") {
				t.Errorf("the guard reported %q, want both round trips of the query", reported)
			}
		})
	}
}
