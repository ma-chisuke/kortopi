//go:build integration

package postgres

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// countsSchema has the tables of TestCountsOfATransaction: c.log, c.t,
// with an index on id alone, c.p, partitioned by region, c.parent and the tables
// whose foreign keys reference it with each action ON UPDATE, among them
// c.cp, partitioned by the referencing column, and c.two, with two keys to
// it, and the materialized view c.mv of c.t.
const countsSchema = `CREATE SCHEMA c;
CREATE TABLE c.log (id int);
CREATE TABLE c.t (id int PRIMARY KEY, v text);
INSERT INTO c.t VALUES (1, 'a'), (2, 'b');
CREATE TABLE c.p (id int, region text, PRIMARY KEY (id, region)) PARTITION BY LIST (region);
CREATE TABLE c.p_eu PARTITION OF c.p FOR VALUES IN ('eu');
CREATE TABLE c.p_us PARTITION OF c.p FOR VALUES IN ('us');
INSERT INTO c.p VALUES (1, 'eu');
CREATE TABLE c.parent (code text PRIMARY KEY);
INSERT INTO c.parent VALUES ('a'), ('b');
CREATE TABLE c.cascade (id int PRIMARY KEY, code text REFERENCES c.parent ON UPDATE CASCADE);
CREATE TABLE c.null (id int PRIMARY KEY, code text REFERENCES c.parent ON UPDATE SET NULL);
CREATE TABLE c.default (id int PRIMARY KEY, code text DEFAULT 'b' REFERENCES c.parent ON UPDATE SET DEFAULT);
CREATE TABLE c.cp (id int, code text REFERENCES c.parent ON UPDATE CASCADE, PRIMARY KEY (id, code)) PARTITION BY LIST (code);
CREATE TABLE c.cp_a PARTITION OF c.cp FOR VALUES IN ('a');
CREATE TABLE c.cp_z PARTITION OF c.cp FOR VALUES IN ('z');
CREATE TABLE c.two (id int PRIMARY KEY, first text REFERENCES c.parent ON UPDATE CASCADE, second text REFERENCES c.parent ON UPDATE CASCADE);
INSERT INTO c.cascade VALUES (1, 'a'), (2, 'a'); INSERT INTO c.null VALUES (1, 'a'); INSERT INTO c.default VALUES (1, 'a');
INSERT INTO c.cp VALUES (1, 'a'); INSERT INTO c.two VALUES (1, 'a', 'a');
CREATE MATERIALIZED VIEW c.mv AS SELECT id FROM c.t;
CREATE UNIQUE INDEX ON c.mv (id);
`

// countsOf returns the counts of the current transaction of conn, as
// pg_stat_xact_user_tables gives them, of every relation of schema c with
// one that is not zero, as "c.t ins=1 upd=0 del=1 hot=0", in the order of
// the names.
func countsOf(t *testing.T, conn *pgx.Conn) []string {
	t.Helper()
	rows, err := conn.Query(t.Context(), `SELECT schemaname || '.' || relname, n_tup_ins, n_tup_upd, n_tup_del, n_tup_hot_upd
		FROM pg_catalog.pg_stat_xact_user_tables
		WHERE schemaname = 'c' AND n_tup_ins + n_tup_upd + n_tup_del > 0 ORDER BY relname COLLATE "C"`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var name string
		var ins, upd, del, hot int64
		if err := rows.Scan(&name, &ins, &upd, &del, &hot); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%s ins=%d upd=%d del=%d hot=%d", name, ins, upd, del, hot))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

// The counts that the check of an apply reads, as PostgreSQL 15 to 18 keep
// them (ADR-0084), on a connection of its own, without the session of
// kortopi:
//
//   - a new transaction starts at the counts that the connection counted in
//     earlier transactions, committed or rolled back, and has not reported
//     to the statistics of the server yet, which it does only between
//     transactions, not even when pg_stat_force_next_flush asks for it;
//   - an update that moves a row to another partition counts one deletion
//     in the source and one insertion in the target, and no update;
//   - an action ON UPDATE CASCADE, SET NULL, or SET DEFAULT counts one
//     update for each referencing row and key, and a deletion with an
//     insertion where it moves the row;
//   - n_tup_upd counts an update that changes no value, and HOT updates;
//   - a TRUNCATE sets the counts of the transaction of the table back to
//     zero, also in a block with EXCEPTION, and never counts what it
//     removed, but leaves what a block that rolled back counted;
//   - a REFRESH MATERIALIZED VIEW without CONCURRENTLY sets the counts of
//     the view back, and counts an insertion for each row; with
//     CONCURRENTLY, it counts a deletion and an insertion for each row that
//     changed.
//
// Each step ends with a rollback after pg_stat_force_next_flush, so that
// the next one starts at zero.
func TestCountsOfATransaction(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, countsSchema)
			cfg := db.Config.Copy()
			cfg.Tracer = nil
			conn, err := pgx.ConnectConfig(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close(context.Background()) }()
			exec := func(sql string) {
				t.Helper()
				if _, err := conn.Exec(t.Context(), sql); err != nil {
					t.Fatalf("%s: %v", sql, err)
				}
			}
			check := func(what string, want ...string) {
				t.Helper()
				if got := countsOf(t, conn); !slices.Equal(got, want) {
					t.Errorf("counts %s:\n%s\nwant\n%s", what, strings.Join(got, "\n"), strings.Join(want, "\n"))
				}
			}
			// step runs statements in a transaction, and checks the counts
			// after each against want, one line of want for each statement,
			// its counts joined by "; ".
			step := func(name string, statements []string, want []string) {
				t.Helper()
				exec("BEGIN")
				check(name + " at the beginning")
				for i, sql := range statements {
					exec(sql)
					var lines []string
					if want[i] != "" {
						lines = strings.Split(want[i], "; ")
					}
					check(name+" after "+sql, lines...)
				}
				exec("SELECT pg_catalog.pg_stat_force_next_flush()")
				exec("ROLLBACK")
			}

			// Two transactions, and the beginning of a third, in one message,
			// with no moment between transactions where the connection waits
			// for a query, and so no report to the server.
			if err := conn.PgConn().Exec(t.Context(),
				"BEGIN; INSERT INTO c.log VALUES (1); COMMIT; BEGIN; DELETE FROM c.log; ROLLBACK; BEGIN").Close(); err != nil {
				t.Fatal(err)
			}
			check("of a transaction that wrote nothing, after a committed one and a rolled back one", "c.log ins=1 upd=0 del=1 hot=0")
			exec("SELECT pg_catalog.pg_stat_force_next_flush()")
			check("after pg_stat_force_next_flush in the transaction", "c.log ins=1 upd=0 del=1 hot=0")
			exec("COMMIT")
			exec("BEGIN")
			check("of a transaction after a report to the server")
			exec("COMMIT")

			step("of a move between partitions", []string{"UPDATE c.p SET region = 'us' WHERE id = 1"},
				[]string{"c.p_eu ins=0 upd=0 del=1 hot=0; c.p_us ins=1 upd=0 del=0 hot=0"})
			step("of the actions ON UPDATE", []string{"UPDATE c.parent SET code = 'z' WHERE code = 'a'"}, []string{
				// No index holds the referencing columns, so the updates of
				// the actions are HOT.
				"c.cascade ins=0 upd=2 del=0 hot=2; c.cp_a ins=0 upd=0 del=1 hot=0; c.cp_z ins=1 upd=0 del=0 hot=0; " +
					"c.default ins=0 upd=1 del=0 hot=1; c.null ins=0 upd=1 del=0 hot=1; c.parent ins=0 upd=1 del=0 hot=0; c.two ins=0 upd=2 del=0 hot=2",
			})
			step("of updates", []string{"UPDATE c.t SET v = v WHERE id = 1", "UPDATE c.t SET id = 3 WHERE id = 2"},
				[]string{"c.t ins=0 upd=1 del=0 hot=1", "c.t ins=0 upd=2 del=0 hot=1"})
			step("around a TRUNCATE", []string{
				"DELETE FROM c.t WHERE id = 1", "INSERT INTO c.t VALUES (20, 'q')", "TRUNCATE c.t", "INSERT INTO c.t VALUES (21, 'q')",
			}, []string{"c.t ins=0 upd=0 del=1 hot=0", "c.t ins=1 upd=0 del=1 hot=0", "", "c.t ins=1 upd=0 del=0 hot=0"})
			step("around a TRUNCATE in a block with EXCEPTION", []string{
				"DELETE FROM c.t WHERE id = 1",
				"DO $$ BEGIN BEGIN TRUNCATE c.t; INSERT INTO c.t VALUES (30, 'q'); EXCEPTION WHEN division_by_zero THEN NULL; END; END $$",
			}, []string{"c.t ins=0 upd=0 del=1 hot=0", "c.t ins=1 upd=0 del=0 hot=0"})
			step("around a TRUNCATE after a block that rolled back", []string{
				"DO $$ BEGIN BEGIN DELETE FROM c.t WHERE id = 2; RAISE EXCEPTION 'undo'; EXCEPTION WHEN raise_exception THEN NULL; END; END $$",
				"TRUNCATE c.t",
			}, []string{"c.t ins=0 upd=0 del=1 hot=0", "c.t ins=0 upd=0 del=1 hot=0"})
			step("of the refreshes of a materialized view", []string{
				"UPDATE c.t SET id = 5 WHERE id = 1", "REFRESH MATERIALIZED VIEW CONCURRENTLY c.mv", "REFRESH MATERIALIZED VIEW c.mv",
			}, []string{
				"c.t ins=0 upd=1 del=0 hot=0",
				"c.mv ins=1 upd=0 del=1 hot=0; c.t ins=0 upd=1 del=0 hot=0",
				"c.mv ins=2 upd=0 del=0 hot=0; c.t ins=0 upd=1 del=0 hot=0",
			})
		})
	}
}
