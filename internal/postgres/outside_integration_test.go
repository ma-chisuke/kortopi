//go:build integration

package postgres

import (
	"testing"
)

// A query in one round trip refuses a column of a type that the driver does
// not read, such as regclass, whose bytes the driver would hand on as they
// came, and reads the same column cast to text; the connection takes the
// next statement after the refusal (ADR-0072).
func TestQueryOutsideRefusesATypeThatTheDriverDoesNotKnow(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			s := db.session(t, t.TempDir())
			ctx := t.Context()
			var name string
			err := s.queryRowOutside(ctx, "SELECT 'pg_catalog.pg_class'::pg_catalog.regclass AS relation").Scan(&name)
			want := "column relation of the query is of a type that the driver of kortopi does not read, with OID 2205: cast it to text in the query"
			if err == nil || err.Error() != want {
				t.Errorf("a column of type regclass = %q, %v, want the error %q", name, err, want)
			}
			if err := s.queryRowOutside(ctx, "SELECT 'pg_catalog.pg_class'::pg_catalog.regclass::pg_catalog.text").Scan(&name); err != nil || name != "pg_class" {
				t.Errorf("the column cast to text = %q, %v, want pg_class", name, err)
			}
		})
	}
}
