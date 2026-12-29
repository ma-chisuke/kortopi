//go:build integration

package postgres

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// TestTheRelationsOfATreeInTheTransaction holds the premises of the
// comparison of the relations of a checked tree (ADR-0090), in a transaction
// at REPEATABLE READ, as an apply runs. The read of the relations as the
// transaction sees them (treeRelationsSQL) shows no partition that another
// session attached after the snapshot, at the top or deeper, while the read
// of the newest catalogs below the partitioned roots (newestRelationsSQL)
// shows it. Both show what the transaction itself attached, detached,
// created, and dropped since, and both leave out a partition pending detach.
// The read of the relations marks those of the scanned part, the roots and
// the partitions below them (ADR-0091), and the read of the newest catalogs
// lists the partitioned roots and the partitions below them alone.
func TestTheRelationsOfATreeInTheTransaction(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `CREATE SCHEMA app;
				CREATE TABLE app.b (id int, part text) PARTITION BY LIST (part);
				CREATE TABLE app.b_one PARTITION OF app.b FOR VALUES IN ('one');
				CREATE TABLE app.b_sub PARTITION OF app.b FOR VALUES IN ('s1', 's2') PARTITION BY LIST (part);
				CREATE TABLE app.b_s1 PARTITION OF app.b_sub FOR VALUES IN ('s1');
				CREATE TABLE app.b_old PARTITION OF app.b FOR VALUES IN ('old');
				CREATE TABLE app.b_gone PARTITION OF app.b FOR VALUES IN ('gone');
				CREATE TABLE app.b_other (id int, part text);
				CREATE TABLE app.b_s2 (id int, part text);
				CREATE TABLE app.b_mine (id int, part text);
				CREATE TABLE app.p (id int, part text) PARTITION BY LIST (part);
				CREATE TABLE app.p_one PARTITION OF app.p FOR VALUES IN ('one');
				CREATE TABLE app.p_pending PARTITION OF app.p FOR VALUES IN ('pending');`)
			db.LeaveDetachPending(t, "app.p", "app.p_pending")
			oid := func(name string) uint32 {
				n, err := strconv.ParseUint(db.Query(t, "SELECT '"+name+"'::regclass::oid")[0][0], 10, 32)
				if err != nil {
					t.Fatal(err)
				}
				return uint32(n)
			}
			tree := func(name string, roots ...string) versionSave {
				v := versionSave{top: oid("app." + name), name: declaration.TableName{Schema: "app", Name: name}, partitioned: true}
				for _, r := range roots {
					v.roots = append(v.roots, versionRoot{oid: oid("app." + r), name: declaration.TableName{Schema: "app", Name: r}, partitioned: r == name || r == "b_sub"})
				}
				return v
			}
			b, p := tree("b", "b"), tree("p", "p")
			// sub is the tree of app.b with the roots app.b_one and app.b_sub,
			// two of its partitions, of which app.b_sub is partitioned.
			sub := tree("b", "b_one", "b_sub")
			conn, err := pgx.ConnectConfig(t.Context(), db.Config)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close(context.Background()) })
			tx, err := conn.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			relations := func(sql string) string {
				t.Helper()
				var names string
				if err := tx.QueryRow(t.Context(), "SELECT string_agg(r.rel::regclass::text, ' ' ORDER BY r.rel::regclass::text) FROM ("+sql+") AS r(rel)").
					Scan(&names); err != nil {
					t.Fatal(err)
				}
				return names
			}
			check := func(when string, v versionSave, tree, newest string) {
				t.Helper()
				if got := relations("SELECT n.rel FROM (" + treeRelationsSQL(v) + ") AS n(rel, scanned)"); got != tree {
					t.Errorf("%s: the relations of %s in the transaction are %s, want %s", when, v.name, got, tree)
				}
				if got := relations(newestRelationsSQL(v)); got != newest {
					t.Errorf("%s: the relations of %s in the newest catalogs are %s, want %s", when, v.name, got, newest)
				}
			}
			scanned := func(when string, v versionSave, want string) {
				t.Helper()
				if got := relations("SELECT n.rel FROM (" + treeRelationsSQL(v) + ") AS n(rel, scanned) WHERE n.scanned"); got != want {
					t.Errorf("%s: the scanned part of %s in the transaction is %s, want %s", when, v.name, got, want)
				}
			}
			// The first read takes the snapshot of the transaction.
			const before = "app.b app.b_gone app.b_old app.b_one app.b_s1 app.b_sub"
			check("at the snapshot", b, before, before)
			check("at the snapshot", p, "app.p app.p_one", "app.p app.p_one")
			check("at the snapshot", sub, before, "app.b_s1 app.b_sub")
			scanned("at the snapshot", sub, "app.b_one app.b_s1 app.b_sub")
			scanned("at the snapshot", b, before)
			db.Exec(t, `ALTER TABLE app.b ATTACH PARTITION app.b_other FOR VALUES IN ('other');
				ALTER TABLE app.b_sub ATTACH PARTITION app.b_s2 FOR VALUES IN ('s2');`)
			check("after the attaches of another session", b, before, "app.b app.b_gone app.b_old app.b_one app.b_other app.b_s1 app.b_s2 app.b_sub")
			check("after the attaches of another session", sub, before, "app.b_s1 app.b_s2 app.b_sub")
			if _, err := tx.Exec(t.Context(), `ALTER TABLE app.b ATTACH PARTITION app.b_mine FOR VALUES IN ('mine');
				ALTER TABLE app.b DETACH PARTITION app.b_old;
				CREATE TABLE app.b_new PARTITION OF app.b FOR VALUES IN ('new');
				DROP TABLE app.b_gone;`); err != nil {
				t.Fatal(err)
			}
			const after = "app.b app.b_mine app.b_new app.b_one app.b_s1 app.b_sub"
			check("after the changes of the transaction", b, after, "app.b app.b_mine app.b_new app.b_one app.b_other app.b_s1 app.b_s2 app.b_sub")
			check("after the changes of the transaction", p, "app.p app.p_one", "app.p app.p_one")
			scanned("after the changes of the transaction", sub, "app.b_one app.b_s1 app.b_sub")
		})
	}
}

// TestTheReadOfTheVersionsLooksRowsUpWhateverTheDatabaseSets holds the plan
// of the read of the versions of the rows that the plan does not show in a
// table that is no partition, where the database or the role sets
// enable_tidscan off (ADR-0091). The read finds each of the 20,000 saved
// rows of app.c by its ctid, and in the settings of the database the planner
// would scan the table for each, in time that grows with the square of its
// rows: the plan of the same statement shows that scan once the test sets
// enable_tidscan off in the transaction. The read runs in the pinned
// settings, which hold enable_tidscan on, so its plan finds the rows with a
// TID scan, and the apply commits.
func TestTheReadOfTheVersionsLooksRowsUpWhateverTheDatabaseSets(t *testing.T) {
	const schema = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.c (id int PRIMARY KEY, first text, second text, note text);
		ALTER TABLE app.c ADD FOREIGN KEY (first) REFERENCES app.a (code) ON UPDATE CASCADE,
			ADD FOREIGN KEY (second) REFERENCES app.a (code) ON UPDATE CASCADE;
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO app.c VALUES (1, 'x', 'x', 'n');
		INSERT INTO app.c SELECT g, 'z', 'z', 'n' FROM pg_catalog.generate_series(1000, 20999) AS g;
		ANALYZE app.c;`
	const lookup, scan = "Tid Scan on c t", "Seq Scan on c t"
	files := map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/c.csv": "id,first,second,note\n1,y,y,n\n"}
	tables := []declaration.Table{csvTable("app", "a", "id", "code"), csvTable("app", "c", "id", "first", "second", "note")}
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			for _, by := range []string{"database", "role"} {
				t.Run(by, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, schema)
					cfg := db.Config
					if by == "database" {
						db.Exec(t, "DO $$ BEGIN EXECUTE pg_catalog.format('ALTER DATABASE %I SET enable_tidscan = off', pg_catalog.current_database()); END $$;")
					} else {
						cfg = db.Role(t, "applier")
						db.Exec(t, strings.ReplaceAll(`GRANT USAGE ON SCHEMA app TO {role}; GRANT SELECT, INSERT, UPDATE, DELETE ON app.a, app.c TO {role};
							ALTER ROLE {role} SET enable_tidscan = off;`, "{role}", quoteIdent(cfg.User)))
					}
					dir := writeFiles(t, files)
					s := db.applySession(t, cfg, dir)
					var setting, pinned, unpinned string
					s.beforeDeferred = func(ctx context.Context, tx pgx.Tx) error {
						if len(s.versions) != 1 || !s.versions[0].lookup() {
							t.Errorf("the saves of the versions are %+v, want one of app.c alone", s.versions)
							return nil
						}
						if err := tx.QueryRow(ctx, "SHOW enable_tidscan").Scan(&setting); err != nil {
							return err
						}
						var err error
						if pinned, err = explain(ctx, tx, s.versionsSQL()); err != nil {
							return err
						}
						if _, err := tx.Exec(ctx, "SET LOCAL enable_tidscan = off"); err != nil {
							return err
						}
						if unpinned, err = explain(ctx, tx, s.versionsSQL()); err != nil {
							return err
						}
						_, err = tx.Exec(ctx, "SET LOCAL enable_tidscan = on")
						return err
					}
					r, err := apply.Run(t.Context(), &declaration.Declaration{Dir: dir, Tables: tables}, nil, s, apply.Options{MaxDelete: apply.DefaultMaxDelete})
					if err != nil || !r.Committed {
						t.Fatalf("apply = %+v, %v, want a commit", r, err)
					}
					if setting != "on" {
						t.Errorf("the read runs with enable_tidscan = %q, want on", setting)
					}
					if !strings.Contains(pinned, lookup) || strings.Contains(pinned, scan) {
						t.Errorf("the plan of the read finds the saved rows without %q:\n%s", lookup, pinned)
					}
					if !strings.Contains(unpinned, scan) {
						t.Errorf("with enable_tidscan off, the plan of the read does not scan the table for each saved row:\n%s", unpinned)
					}
				})
			}
		})
	}
}

// explain returns the plan of the statement sql, without its costs, one
// line of the plan for each line.
func explain(ctx context.Context, tx pgx.Tx, sql string) (string, error) {
	rows, err := tx.Query(ctx, "EXPLAIN (COSTS OFF) "+sql)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return "", err
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n"), rows.Err()
}
