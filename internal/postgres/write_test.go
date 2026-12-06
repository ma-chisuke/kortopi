package postgres

import (
	"testing"

	"github.com/jackc/pgx/v5/pgproto3"
)

// A write whose connection is lost names the write as a whole, and not the
// statement of its batch after the results that came (ADR-0070).
func TestLostWrite(t *testing.T) {
	for _, end := range []*pgproto3.ErrorResponse{nil, poolerTimeout} {
		s := fakeSession(t, startFake(t, endAt(isSync, end)))
		prepare := []batchStatement{{what: "pick the rows to update in table s.t", sql: "SELECT 1"}}
		_, _, failed, isWrite, err := s.execWrite(t.Context(), prepare, batchStatement{what: "update table s.t", sql: "SELECT 2"})
		if err == nil || failed != "update table s.t" || isWrite {
			t.Errorf("execWrite with %v before the end = %v, failed %q, isWrite %v, want the write as a whole", end, err, failed, isWrite)
		}
	}
}
