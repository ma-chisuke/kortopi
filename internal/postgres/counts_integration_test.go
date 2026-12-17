//go:build integration

package postgres

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// The parts of the errors of the check of the counts of an apply (ADR-0084),
// which the tests of the applies that it stops compare whole: a line for
// each table whose counts differ, and a last line with what the database
// counted, the causes, and the step.
const (
	countsBeyond   = "the database deleted or updated rows beyond the plan, so the apply stops before its commit: "
	countsFewer    = "the database counted fewer deletions or updates than the plan has, so the apply stops before its commit: "
	countsOther    = "the database counted other deletions or updates than the plan has, so the apply stops before its commit: "
	countsCauses   = "a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger does that"
	countsOnUpdate = ", or an action ON UPDATE of a foreign key"
	findTable      = ": find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it"
	findTables     = ": find what changes these tables, among the triggers, the rules, and the event triggers that the plan names, and change it"
)

// nameIt is the advice of the last line of an error of the counts to name
// table, the one table of the error, in allow_unplanned_changes of the
// settings file settings.
func nameIt(settings, table string) string {
	return ", or, if it changes the table on purpose, name it in allow_unplanned_changes of " + settings +
		`, as allow_unplanned_changes = ["` + table + `"]`
}

// insertionsError is the error of the insertions that the database counted
// since the first deletion in a tree that the deletions reach (ADR-0053):
// what it counted, as "2 insertions in table shop.shelves for the
// transaction, and the plan counted 1", the table, and what the error says
// of the setting after the step.
func insertionsError(what, table, after string) string {
	return "after its first deletion, the database counted " + what + ": " +
		"a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger inserted rows into the table, which the deletions reach, " +
		"or attempted to in a block that it rolled back, which the count holds too, so nothing was written: " +
		"find what inserts rows into table " + table + ", among the triggers, the rules, and the event triggers that the plan names, and change it" + after
}

// readingSession is a session of an apply that reads the rows of query in
// the transaction of the apply right after its check of the counts, which
// runs the constraint triggers deferred to the commit first (ADR-0084): a
// test of what the triggers of an apply wrote sees it so also when the
// counts stop the apply, which rolls it back.
type readingSession struct {
	*Session
	query string
	rows  [][]string
}

func (s *readingSession) CheckCounts(ctx context.Context, tables []apply.TableWrites, unplanned []declaration.TableName) (apply.Counted, error) {
	counted, err := s.Session.CheckCounts(ctx, tables, unplanned)
	rows, qErr := s.tx.Query(ctx, s.query)
	if qErr != nil {
		return counted, errors.Join(err, qErr)
	}
	defer rows.Close()
	for rows.Next() {
		values, vErr := rows.Values()
		if vErr != nil {
			return counted, errors.Join(err, vErr)
		}
		row := make([]string, len(values))
		for i, v := range values {
			row[i] = fmt.Sprint(v)
		}
		s.rows = append(s.rows, row)
	}
	return counted, errors.Join(err, rows.Err())
}

// applyReading runs an apply of decl through a readingSession of query, and
// returns its plan, from Planned, its result, and its error.
func applyReading(t *testing.T, db testDB, decl *declaration.Declaration, settings *config.Settings, opts apply.Options, query string) (*readingSession, *plan.Plan, *apply.Result, error) {
	t.Helper()
	s, err := ConnectConfig(t.Context(), db.Config, Options{Dir: decl.Dir, Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	var p *plan.Plan
	opts.Planned = func(planned *plan.Plan) error {
		p = planned
		return nil
	}
	reading := &readingSession{Session: s, query: query}
	r, err := apply.Run(t.Context(), decl, settings, reading, opts)
	return reading, p, r, err
}

// startCounts returns the counts that the session read at the beginning of
// the transaction of its apply for relation name, as "upd=1 del=1".
func startCounts(s *Session, name declaration.TableName) string {
	for _, r := range s.writtenStart {
		if r.name == name {
			return fmt.Sprintf("upd=%d del=%d", r.updated, r.deleted)
		}
	}
	return ""
}

// The counts that an apply reads at the beginning of its transaction hold
// what its connection counted before it and has not reported to the server
// yet, and the check of the counts takes them away (ADR-0084): a connection
// that updated and deleted rows of a table that the plan does not write, in
// a transaction that it rolled back right after it connected, has those
// counts in the transaction of the apply, which updates a declared row and
// commits all the same. A connection reports its counts at most once a
// second, so the test tries again when the counts of the beginning lack
// them, as after a report.
//
// A login event trigger, of PostgreSQL 17 and later, which updates and
// deletes rows in a transaction of its own at every connection, before the
// session of the apply runs a statement, does not stop the apply either.
func TestApplyTakesTheCountsFromTheBeginningOfItsTransaction(t *testing.T) {
	const schema = `CREATE SCHEMA c;
		CREATE TABLE c.t (id int PRIMARY KEY, v text);
		CREATE TABLE c.other (id int PRIMARY KEY, n int NOT NULL);
		INSERT INTO c.other VALUES (1, 0), (2, 0);`
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Run("writes of the connection before the transaction", func(t *testing.T) {
				db := database(t, srv)
				db.Exec(t, schema)
				dir := writeFiles(t, map[string]string{"c/t.csv": "id,v\n1,b\n"})
				decl := &declaration.Declaration{Dir: dir, Tables: []declaration.Table{csvTable("c", "t", "id", "v")}}
				cfg := db.Config.Copy()
				cfg.AfterConnect = func(ctx context.Context, conn *pgconn.PgConn) error {
					return conn.Exec(ctx, "BEGIN; UPDATE c.other SET n = n + 1; DELETE FROM c.other WHERE id = 2; ROLLBACK").Close()
				}
				for attempt := 1; ; attempt++ {
					db.Exec(t, "DELETE FROM c.t; INSERT INTO c.t VALUES (1, 'a')")
					s, err := ConnectConfig(t.Context(), cfg, Options{Dir: dir, Apply: true})
					if err != nil {
						t.Fatal(err)
					}
					r, err := apply.Run(t.Context(), decl, nil, s, apply.Options{})
					start := startCounts(s, tn("c", "other"))
					if err := s.Close(context.Background()); err != nil {
						t.Fatal(err)
					}
					if err != nil || r.Updated != 1 || len(r.Unplanned) != 0 {
						t.Fatalf("apply = %+v, %v, want 1 updated and nothing unplanned", r, err)
					}
					if start == "upd=2 del=1" {
						break
					}
					if attempt == 3 {
						t.Fatalf("the counts at the beginning of the transaction of each of %d applies lack what the connection counted before: %q, want upd=2 del=1", attempt, start)
					}
				}
				if got := db.Query(t, "SELECT string_agg(id || '=' || v, ' ') FROM c.t UNION ALL SELECT string_agg(id || '=' || n, ' ' ORDER BY id) FROM c.other"); fmt.Sprint(got) != "[[1=b] [1=0 2=0]]" {
					t.Errorf("rows after the apply: %v", got)
				}
			})
			t.Run("a login event trigger", func(t *testing.T) {
				if srv.Major < loginSince {
					t.Skip("event triggers on login came in PostgreSQL 17")
				}
				db := database(t, srv)
				db.Exec(t, schema+`
					CREATE FUNCTION c.on_login() RETURNS event_trigger LANGUAGE plpgsql AS $$
					BEGIN
						UPDATE c.other SET n = n + 1 WHERE id = 1;
						DELETE FROM c.other WHERE id = 2;
						INSERT INTO c.other VALUES (2, 0);
					END $$;
					CREATE EVENT TRIGGER on_login ON login EXECUTE FUNCTION c.on_login();`)
				dir := writeFiles(t, map[string]string{"c/t.csv": "id,v\n1,b\n"})
				decl := &declaration.Declaration{Dir: dir, Tables: []declaration.Table{csvTable("c", "t", "id", "v")}}
				db.Exec(t, "INSERT INTO c.t VALUES (1, 'a')")
				r, err := applyWith(t, db, decl, nil, apply.Options{})
				if err != nil || r.Updated != 1 || len(r.Unplanned) != 0 {
					t.Fatalf("apply = %+v, %v, want 1 updated and nothing unplanned", r, err)
				}
				if got := db.Query(t, "SELECT string_agg(id || '=' || v, ' ') FROM c.t"); got[0][0] != "1=b" {
					t.Errorf("rows after the apply: %v", got)
				}
			})
		})
	}
}

// The check of the counts allows an action ON UPDATE of a foreign key that
// references a column that an update of the plan changes as many updates as
// the plan updates rows of the referencing table whose change touches a
// column of the key (ADR-0084). Two declared tables that change together
// commit: the cascade updates the referencing row, and the update of the
// plan writes it again for its other column, two updates where the plan
// shows one. A row that the plan does not show, in a declared table and in
// one that is not declared, stops the apply, and the line of the table
// names the key.
func TestApplyCountsTheActionsOnUpdate(t *testing.T) {
	const schema = `CREATE SCHEMA m; CREATE SCHEMA sales;
		CREATE TABLE m.currency (id int PRIMARY KEY, iso text NOT NULL UNIQUE);
		CREATE TABLE sales.price (id int PRIMARY KEY, currency_iso text REFERENCES m.currency (iso) ON UPDATE CASCADE, amount int);
		INSERT INTO m.currency VALUES (1, 'JPY'), (2, 'USD');
		INSERT INTO sales.price VALUES (1, 'JPY', 100);`
	const rows = `SELECT string_agg(iso, ' ' ORDER BY id) FROM m.currency
		UNION ALL SELECT string_agg(id || '/' || currency_iso || '/' || amount, ' ' ORDER BY id) FROM sales.price`
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			for _, tt := range []struct {
				name, setUp string
				wantErr     string
			}{
				{name: "two declared tables that change together"},
				{
					name:  "a row of a declared table that the plan does not show",
					setUp: "INSERT INTO sales.price VALUES (2, 'JPY', 5);",
					wantErr: `table sales.price: the database counted 3 updates in the transaction of the apply, which foreign key "price_currency_iso_fkey" (ON UPDATE CASCADE) can make, ` +
						"and the plan allows from 1 to 2\n" + countsBeyond + countsCauses + countsOnUpdate + findTable + nameIt("{settings}", "sales.price"),
				},
				{
					name: "a row of a table that is not declared",
					setUp: `CREATE TABLE sales.note (id int PRIMARY KEY, currency_iso text REFERENCES m.currency (iso) ON UPDATE CASCADE);
						INSERT INTO sales.note VALUES (1, 'JPY');`,
					wantErr: `table sales.note: the database counted 1 update in the transaction of the apply, which foreign key "note_currency_iso_fkey" (ON UPDATE CASCADE) can make, ` +
						"and the plan has 0\n" + countsBeyond + countsCauses + countsOnUpdate + findTable + nameIt("{settings}", "sales.note"),
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, schema+tt.setUp)
					dir := writeFiles(t, map[string]string{
						"m/currency.csv":  "id,iso\n1,JPN\n2,USD\n",
						"sales/price.csv": "id,currency_iso,amount\n1,JPN,200\n",
					})
					decl := &declaration.Declaration{Dir: dir, Tables: []declaration.Table{
						csvTable("m", "currency", "id", "iso"), csvTable("sales", "price", "id", "currency_iso", "amount"),
					}}
					before := fmt.Sprint(db.Query(t, rows))
					r, err := applyWith(t, db, decl, nil, apply.Options{})
					if tt.wantErr == "" {
						if err != nil || r.Updated != 2 || len(r.Unplanned) != 0 || len(r.Uneven) != 0 {
							t.Fatalf("apply = %+v, %v, want 2 updated, and nothing unplanned or uneven", r, err)
						}
						if got := fmt.Sprint(db.Query(t, rows)); got != "[[JPN USD] [1/JPN/200]]" {
							t.Errorf("rows after the apply: %s", got)
						}
						return
					}
					want := strings.ReplaceAll(tt.wantErr, "{settings}", filepath.Join(dir, config.FileName))
					if err == nil || err.Error() != want {
						t.Fatalf("apply = %+v, %v, want the error:\n%s", r, err, want)
					}
					if got := fmt.Sprint(db.Query(t, rows)); got != before {
						t.Errorf("rows after the failed apply: %s, want %s", got, before)
					}
				})
			}
		})
	}
}

// A write of an apply that finds its rows written already by a trigger goes
// on, whatever the names of the tables, where the counts and the comparison
// before the commit hold the result (ADR-0084), as the two cases of issue
// 145 have it: a trigger of the deletion of a.cat that deletes the label
// that the plan deletes, with the label table named so that its deletion
// comes after the one of a.cat or before it, and a trigger of the insert of
// m.plans that inserts the declared row of m.plan_features. An insert into
// a table of mode insert still stops, since the comparison does not read
// the values beyond its key, and so does a deletion in a declared partition
// whose row a trigger moved to another partition.
func TestApplyGoesOnWhereAWriteFindsItsRowsWritten(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			for _, label := range []string{"aa_label", "zz_label"} {
				t.Run("a deletion, with table a."+label, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, strings.ReplaceAll(`CREATE SCHEMA a;
						CREATE TABLE a.cat (code text PRIMARY KEY);
						CREATE TABLE a.{label} (cat_code text, lang text, label text NOT NULL, PRIMARY KEY (cat_code, lang));
						INSERT INTO a.cat VALUES ('x'), ('y');
						INSERT INTO a.{label} VALUES ('x', 'ja', 'X ja'), ('y', 'ja', 'Y ja');
						CREATE FUNCTION a.cleanup() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN DELETE FROM a.{label} WHERE cat_code = OLD.code; RETURN OLD; END $$;
						CREATE TRIGGER cat_cleanup AFTER DELETE ON a.cat FOR EACH ROW EXECUTE FUNCTION a.cleanup();`, "{label}", label))
					dir := writeFiles(t, map[string]string{"a/cat.csv": "code\nx\n", "a/" + label + ".csv": "cat_code,lang,label\nx,ja,X ja\n"})
					decl := &declaration.Declaration{Dir: dir, Tables: []declaration.Table{
						csvTable("a", "cat", "code"), csvTable("a", label, "cat_code", "lang", "label"),
					}}
					settings := config.New(map[declaration.TableName]config.Table{
						tn("a", "cat"): {Mode: config.ModeSync}, tn("a", label): {Mode: config.ModeSync},
					})
					r, err := applyWith(t, db, decl, settings, apply.Options{AllowDelete: true, MaxDelete: apply.DefaultMaxDelete})
					// The deletions run in the reverse order of the names: the
					// one of a.cat comes first, and its trigger deletes the
					// label first, unless the label table sorts after a.cat.
					wantDeleted, wantUneven := 1, []apply.Uneven{{Table: tn("a", label), Kind: apply.KindDelete, Wrote: 0, Planned: 1}}
					if label == "zz_label" {
						wantDeleted, wantUneven = 2, nil
					}
					if err != nil || r.Deleted != wantDeleted || len(r.Unplanned) != 0 || fmt.Sprint(r.Uneven) != fmt.Sprint(wantUneven) {
						t.Fatalf("apply = %+v, %v, want %d deleted, and uneven %v", r, err, wantDeleted, wantUneven)
					}
					if got := fmt.Sprint(db.Query(t, "SELECT string_agg(code, ' ') FROM a.cat UNION ALL SELECT string_agg(cat_code, ' ') FROM a."+label)); got != "[[x] [x]]" {
						t.Errorf("rows after the apply: %s", got)
					}
				})
			}
			// A trigger of the insert into app.x moves the row that the plan
			// deletes from the partition app.t_eu to app.t_us: the tree counts
			// one deletion, as the plan has, and one insertion. A deletion in a
			// declared partition keeps its strict count, and stops the apply;
			// with the partitioned table declared, the moved row is one to
			// delete that the comparison before the commit finds.
			for _, declared := range []string{"t_eu", "t"} {
				t.Run("a deletion in a partition, with table app."+declared+" declared", func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, `CREATE SCHEMA app;
						CREATE TABLE app.t (id int, region text, v text, PRIMARY KEY (id, region)) PARTITION BY LIST (region);
						CREATE TABLE app.t_eu PARTITION OF app.t FOR VALUES IN ('eu');
						CREATE TABLE app.t_us PARTITION OF app.t FOR VALUES IN ('us');
						INSERT INTO app.t VALUES (1, 'eu', 'a'), (9, 'eu', 'old');
						CREATE TABLE app.x (id int PRIMARY KEY);
						CREATE FUNCTION app.move_old() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN UPDATE app.t SET region = 'us' WHERE id = 9; RETURN NEW; END $$;
						CREATE TRIGGER x_insert AFTER INSERT ON app.x FOR EACH ROW EXECUTE FUNCTION app.move_old();`)
					dir := writeFiles(t, map[string]string{"app/x.csv": "id\n1\n", "app/" + declared + ".csv": "id,region,v\n1,eu,a\n"})
					decl := &declaration.Declaration{Dir: dir, Tables: []declaration.Table{
						csvTable("app", declared, "id", "region", "v"), csvTable("app", "x", "id"),
					}}
					settings := config.New(map[declaration.TableName]config.Table{tn("app", declared): {Mode: config.ModeSync}})
					r, err := applyWith(t, db, decl, settings, apply.Options{AllowDelete: true, MaxDelete: apply.DefaultMaxDelete})
					want := "the deletion from table app.t_eu found 0 rows to delete, but the plan has 1: " +
						"another write of the apply had deleted rows that the plan deletes before the deletion, or moved them to another partition, " +
						"through a trigger, a rule, an event trigger, or an action of a foreign key, " +
						"and the table is a partition, whose counts cannot tell a row that another write deleted from one that an update moved to another partition, " +
						"so the apply stops: delete those rows first, in an apply with --allow-delete whose declaration changes nothing else, " +
						"or find what deletes or moves them, among the triggers, the rules, and the event triggers that the plan names, and change it"
					if declared == "t" {
						// The deletion of app.t picks the moved row, which no
						// declared row matches, so the tree counts two deletions.
						want = "table app.t: the database counted 2 deletions in the transaction of the apply, and the plan has 1, " +
							"and naming the table does not help, since the row is declared or left in place: " +
							"remove from the declaration the rows that the trigger deletes, or change the trigger\n" + countsBeyond + countsCauses + findTable
					}
					if err == nil || err.Error() != want {
						t.Fatalf("apply = %+v, %v, want the error:\n%s", r, err, want)
					}
					rows := "SELECT string_agg(tableoid::regclass || ':' || id || '/' || region || '/' || v, ' ' ORDER BY id) FROM app.t UNION ALL SELECT count(*)::text FROM app.x"
					if got := fmt.Sprint(db.Query(t, rows)); got != "[[app.t_eu:1/eu/a app.t_eu:9/eu/old] [0]]" {
						t.Errorf("rows after the failed apply: %s", got)
					}
				})
			}
			for _, mode := range []config.Mode{config.ModeSync, config.ModeInsert} {
				t.Run("an insert, in mode "+string(mode), func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, `CREATE SCHEMA m;
						CREATE TABLE m.plans (code text PRIMARY KEY);
						CREATE TABLE m.plan_features (plan_code text REFERENCES m.plans (code), feature text, PRIMARY KEY (plan_code, feature));
						CREATE FUNCTION m.add_basic() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN INSERT INTO m.plan_features VALUES (NEW.code, 'basic'); RETURN NEW; END $$;
						CREATE TRIGGER plans_basic AFTER INSERT ON m.plans FOR EACH ROW EXECUTE FUNCTION m.add_basic();`)
					dir := writeFiles(t, map[string]string{"m/plans.csv": "code\npro\n", "m/plan_features.csv": "plan_code,feature\npro,basic\n"})
					decl := &declaration.Declaration{Dir: dir, Tables: []declaration.Table{
						csvTable("m", "plans", "code"), csvTable("m", "plan_features", "plan_code", "feature"),
					}}
					settings := config.New(map[declaration.TableName]config.Table{
						tn("m", "plans"): {Mode: config.ModeSync}, tn("m", "plan_features"): {Mode: mode},
					})
					r, err := applyWith(t, db, decl, settings, apply.Options{})
					rows := fmt.Sprint(db.Query(t, "SELECT string_agg(code, ' ') FROM m.plans UNION ALL SELECT string_agg(plan_code || '/' || feature, ' ') FROM m.plan_features"))
					if mode == config.ModeInsert {
						want := writtenBefore("m.plan_features", "the table has mode insert, whose stored rows the comparison does not read")
						if err == nil || err.Error() != want {
							t.Fatalf("apply = %+v, %v, want the error:\n%s", r, err, want)
						}
						if rows != "[[NULL] [NULL]]" {
							t.Errorf("rows after the failed apply: %s", rows)
						}
						return
					}
					wantUneven := []apply.Uneven{{Table: tn("m", "plan_features"), Kind: apply.KindInsert, Wrote: 0, Planned: 1}}
					if err != nil || r.Inserted != 1 || len(r.Unplanned) != 0 || fmt.Sprint(r.Uneven) != fmt.Sprint(wantUneven) {
						t.Fatalf("apply = %+v, %v, want 1 inserted, and uneven %v", r, err, wantUneven)
					}
					if rows != "[[pro] [pro/basic]]" {
						t.Errorf("rows after the apply: %s", rows)
					}
				})
			}
		})
	}
}

// A trigger of an insert that deletes a row of one table and updates a row
// of another stops an apply without --allow-delete, with one error that
// names both tables (ADR-0084). With both named in allow_unplanned_changes,
// the apply commits, and reports what the database counted there.
func TestApplyStopsOnRowsThatATriggerOfAWriteChanges(t *testing.T) {
	const schema = `CREATE SCHEMA app;
		CREATE TABLE app.t (id int PRIMARY KEY);
		CREATE TABLE app.log (id int PRIMARY KEY);
		CREATE TABLE app.stat (id int PRIMARY KEY, n int NOT NULL);
		INSERT INTO app.log VALUES (1), (2); INSERT INTO app.stat VALUES (1, 0);
		CREATE FUNCTION app.on_insert() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN DELETE FROM app.log WHERE id = 1; UPDATE app.stat SET n = n + 1; RETURN NEW; END $$;
		CREATE TRIGGER t_insert AFTER INSERT ON app.t FOR EACH ROW EXECUTE FUNCTION app.on_insert();`
	const rows = `SELECT string_agg(id::text, ' ') FROM app.t UNION ALL SELECT string_agg(id::text, ' ' ORDER BY id) FROM app.log
		UNION ALL SELECT string_agg(n::text, ' ') FROM app.stat`
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			for _, named := range []bool{false, true} {
				t.Run(fmt.Sprint("named ", named), func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, schema)
					dir := writeFiles(t, map[string]string{"app/t.csv": "id\n1\n"})
					decl := &declaration.Declaration{Dir: dir, Tables: []declaration.Table{csvTable("app", "t", "id")}}
					var settings *config.Settings
					if named {
						settings = config.New(nil, tn("app", "log"), tn("app", "stat"))
					}
					r, err := applyWith(t, db, decl, settings, apply.Options{MaxDelete: apply.DefaultMaxDelete})
					if named {
						want := []apply.Unplanned{{Table: tn("app", "log"), Deleted: 1}, {Table: tn("app", "stat"), Updates: 1}}
						if err != nil || r.Inserted != 1 || fmt.Sprint(r.Unplanned) != fmt.Sprint(want) {
							t.Fatalf("apply = %+v, %v, want 1 inserted, and unplanned %v", r, err, want)
						}
						if got := fmt.Sprint(db.Query(t, rows)); got != "[[1] [2] [1]]" {
							t.Errorf("rows after the apply: %s", got)
						}
						return
					}
					want := "table app.log: the database counted 1 deletion in the transaction of the apply, and the plan has 0\n" +
						"table app.stat: the database counted 1 update in the transaction of the apply, and the plan has 0\n" +
						countsBeyond + countsCauses + countsOnUpdate + findTables +
						", or, if it changes them on purpose, name them in allow_unplanned_changes of " + filepath.Join(dir, config.FileName) +
						`, as allow_unplanned_changes = ["app.log", "app.stat"]`
					if err == nil || err.Error() != want {
						t.Fatalf("apply = %+v, %v, want the error:\n%s", r, err, want)
					}
					if got := fmt.Sprint(db.Query(t, rows)); got != "[[NULL] [1 2] [0]]" {
						t.Errorf("rows after the failed apply: %s", got)
					}
				})
			}
		})
	}
}
