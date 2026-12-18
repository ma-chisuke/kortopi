//go:build integration

package postgres

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/dialect"
	"github.com/ma-chisuke/kortopi/internal/plan"
	"github.com/ma-chisuke/kortopi/internal/postgres/pgtest"
)

// applySession connects a session of an apply with cfg, and closes it when
// the test ends.
func (db testDB) applySession(t *testing.T, cfg *pgx.ConnConfig, dir string) *Session {
	t.Helper()
	s, err := ConnectConfig(runContext(t), cfg, Options{Dir: dir, Apply: true})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(context.Background()); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return s
}

// request returns the request of a table, as plan.Build makes it: the
// chosen key or the primary key, the other declared columns that the table
// has as the compared columns, those of them that are NOT NULL, and the
// kinds of change of mode.
func request(t *testing.T, s *Session, table declaration.Table, key []string, mode config.Mode) plan.DiffRequest {
	t.Helper()
	infos, err := s.Describe(t.Context(), []declaration.TableName{table.Name})
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	info := infos[table.Name]
	if key == nil {
		key = info.PrimaryKey
	}
	req := plan.DiffRequest{Table: table, Key: key, Updates: mode != config.ModeInsert, Deletes: mode == config.ModeSync}
	for _, name := range table.Columns {
		i := slices.IndexFunc(info.Columns, func(c plan.ColumnInfo) bool { return c.Name == name })
		switch {
		case i < 0:
			req.Pending = append(req.Pending, name)
		case !slices.Contains(key, name):
			req.Compare = append(req.Compare, name)
			if info.Columns[i].NotNull {
				req.NotNull = append(req.NotNull, name)
			}
		}
	}
	return req
}

// applyResult counts the rows that an apply wrote.
type applyResult struct {
	inserted, updated, deleted int
}

// applyAll applies reqs as the package apply does: it compares every table,
// computes the effect of the deletions, reads the triggers that the writes
// can fire, stops when there is nothing to write, prepares the writes, defers the deferrable foreign keys, inserts
// and updates from referenced to referencing tables, and, when allowDelete is
// true, computes the effect again, stops on a declared row in the way, and
// deletes the other way. It holds the count of every write to the plan with
// apply.CheckCount, as the package apply does, and then checks the counts of
// the transaction with CheckCounts, without tables of
// allow_unplanned_changes. It then compares every table again, stops when a
// difference is left but as many rows to delete as it left out, and, without
// allowDelete, when the transaction deleted rows of a table with rows to
// delete or inserted other rows into it than its plan shows, and commits. It
// does not compare the two effects, which the package apply does.
func applyAll(ctx context.Context, s *Session, reqs []plan.DiffRequest, allowDelete bool) (applyResult, error) {
	var r applyResult
	byName := make(map[declaration.TableName]plan.DiffRequest, len(reqs))
	tables := make(map[declaration.TableName]*plan.Table, len(reqs))
	var planned []plan.Table
	names := make([]declaration.TableName, 0, len(reqs))
	var deleting []declaration.TableName
	for _, req := range reqs {
		d, err := s.Diff(ctx, req)
		if err != nil {
			return r, err
		}
		mode := config.ModeUpsert
		switch {
		case req.Deletes:
			mode = config.ModeSync
		case !req.Updates:
			mode = config.ModeInsert
		}
		byName[req.Table.Name] = req
		planned = append(planned, plan.Table{Name: req.Table.Name, Mode: mode, Key: req.Key, Compare: req.Compare, OnInsert: req.OnInsert, Diff: d})
		names = append(names, req.Table.Name)
		if len(d.Deletes) > 0 {
			deleting = append(deleting, req.Table.Name)
		}
	}
	for i := range planned {
		tables[planned[i].Name] = &planned[i]
	}
	// write runs a write of the table name, and holds its count to the plan.
	write := func(name declaration.TableName, kind string, statement func(context.Context, plan.DiffRequest) (apply.Count, error)) (int, error) {
		c, err := statement(ctx, byName[name])
		if err != nil {
			return 0, err
		}
		return c.Wrote, apply.CheckCount(tables[name], kind, c)
	}
	// As plan.Build does; the conflicts are left to the deletions.
	if _, err := s.Effects(ctx, deleting); err != nil {
		return r, err
	}
	if writes := plan.Writing(planned); len(writes) > 0 {
		if _, err := s.Triggers(ctx, writes); err != nil {
			return r, err
		}
	}
	// As apply.Run does, an apply with nothing to write writes nothing,
	// and checks and commits nothing.
	if len(apply.Writes(&plan.Plan{Tables: planned}, allowDelete)) == 0 {
		return r, nil
	}
	deletes := allowDelete && len(deleting) > 0
	if err := s.PrepareWrites(ctx, deletes); err != nil {
		return r, err
	}
	keys, err := s.ForeignKeys(ctx, names)
	if err != nil {
		return r, err
	}
	var deferrable []apply.ForeignKey
	for _, k := range keys {
		if k.Deferrable {
			deferrable = append(deferrable, k)
		}
	}
	if err := s.Defer(ctx, deferrable); err != nil {
		return r, err
	}
	order, err := sortByReferences(names, keys)
	if err != nil {
		return r, err
	}
	updated := make(map[declaration.TableName]int)
	for _, name := range order {
		n, err := write(name, apply.KindInsert, s.Insert)
		if err != nil {
			return r, err
		}
		r.inserted += n
		if n, err = write(name, apply.KindUpdate, s.Update); err != nil {
			return r, err
		}
		r.updated += n
		updated[name] = n
	}
	if deletes {
		again, err := s.Effects(ctx, deleting)
		if err != nil {
			return r, err
		}
		if len(again.Conflicts) > 0 {
			return r, fmt.Errorf("after the inserts and updates, %d foreign keys reach declared rows: %+v", len(again.Conflicts), again.Conflicts)
		}
		for _, name := range slices.Backward(order) {
			n, err := write(name, apply.KindDelete, s.Delete)
			if err != nil {
				return r, err
			}
			r.deleted += n
		}
	}
	written := make([]apply.TableWrites, 0, len(planned))
	for i := range planned {
		written = append(written, apply.TableWrites{Plan: &planned[i], Deletes: allowDelete, Updated: updated[planned[i].Name]})
	}
	counted, err := s.CheckCounts(ctx, written, nil)
	if err != nil {
		return r, err
	}
	for _, req := range reqs {
		left, err := s.DiffAgain(ctx, req)
		if err != nil {
			return r, err
		}
		skipped := 0
		if !allowDelete {
			skipped = len(tables[req.Table.Name].Diff.Deletes)
		}
		if len(left.Inserts)+len(left.Updates) > 0 || len(left.Deletes) != skipped {
			return r, fmt.Errorf("after the writes, table %s differs: %v", req.Table.Name, diffLines(left))
		}
	}
	if !allowDelete {
		for name, w := range counted.LeftOut {
			if want := len(tables[name].Diff.Inserts); w.Deleted != 0 || w.Inserted != want {
				return r, fmt.Errorf("after the writes, table %s lost %d rows and gained %d, and its plan inserts %d", name, w.Deleted, w.Inserted, want)
			}
		}
	}
	// The read before the commit, as apply.Run makes it, so that the
	// session can tell a commit that PostgreSQL refuses.
	if err := s.PrepareCommit(ctx); err != nil {
		return r, err
	}
	return r, s.Commit(ctx)
}

// sortByReferences sorts the tables so that a referenced table comes before
// the tables that reference it, ignoring the deferrable foreign keys and
// those from a table to itself. Ties go by schema and name.
func sortByReferences(names []declaration.TableName, keys []apply.ForeignKey) ([]declaration.TableName, error) {
	before := make(map[declaration.TableName][]declaration.TableName)
	for _, k := range keys {
		if !k.Deferrable && k.Table != k.References {
			before[k.Table] = append(before[k.Table], k.References)
		}
	}
	rest := slices.Clone(names)
	slices.SortFunc(rest, func(a, b declaration.TableName) int {
		return cmp.Or(cmp.Compare(a.Schema, b.Schema), cmp.Compare(a.Name, b.Name))
	})
	var order []declaration.TableName
	for len(rest) > 0 {
		i := slices.IndexFunc(rest, func(n declaration.TableName) bool {
			for _, ref := range before[n] {
				if slices.Contains(rest, ref) {
					return false
				}
			}
			return true
		})
		if i < 0 {
			return nil, fmt.Errorf("the tables %v form a cycle", rest)
		}
		order = append(order, rest[i])
		rest = slices.Delete(rest, i, i+1)
	}
	return order, nil
}

// checkEmpty plans reqs in a new session of a plan, and fails unless no
// table shows a change. The stored rows that a table of mode upsert or insert
// holds and the declaration lacks are no change, so it does not look at their
// count; a test that keeps such a row checks the row itself.
func checkEmpty(t *testing.T, db testDB, dir string, reqs []plan.DiffRequest) {
	t.Helper()
	s := db.session(t, dir)
	for _, req := range reqs {
		got, err := s.Diff(t.Context(), req)
		if err != nil {
			t.Fatalf("Diff(%s) after the apply: %v", req.Table.Name, err)
		}
		if lines := changeLines(got); len(lines) > 0 {
			t.Errorf("Diff(%s) after the apply:\n  %s", req.Table.Name, strings.Join(lines, "\n  "))
		}
	}
}

// dump returns every row of the tables as text, to show what changed.
func dump(t *testing.T, db testDB, tables ...string) []string {
	t.Helper()
	var out []string
	for _, table := range tables {
		for _, r := range db.Query(t, "SELECT x::text FROM "+table+" AS x ORDER BY 1") {
			out = append(out, table+" "+r[0])
		}
	}
	return out
}

const applySchema = `
CREATE SCHEMA app;
CREATE TYPE app.mood AS ENUM ('sad', 'ok', 'happy');
CREATE TABLE app.items (
	code text PRIMARY KEY,
	price numeric(10, 2) NOT NULL,
	at timestamptz,
	doc jsonb,
	raw json,
	tags integer[],
	mood app.mood,
	note text,
	kept text DEFAULT 'default',
	created_at timestamptz NOT NULL DEFAULT '2000-01-01 00:00:00+00'
);
INSERT INTO app.items (code, price, at, doc, raw, tags, mood, note, kept, created_at) VALUES
	('a', 1.0, '2026-11-19 09:00:00+09', '{"x": 1, "y": [1, 2]}', '{"x": 1}', '{1,2}', 'ok', NULL, 'by hand', '2020-01-01 00:00:00+00'),
	('b', 2, '2026-11-19 00:00:00+00', '{"x": 1}', '{"x": 1}', '{1,2}', 'sad', 'old', 'by hand', '2020-01-01 00:00:00+00'),
	('gone', 3, NULL, NULL, NULL, NULL, NULL, NULL, 'by hand', '2020-01-01 00:00:00+00');
CREATE TABLE app.cities (country text, code integer, name text NOT NULL, PRIMARY KEY (country, code));
INSERT INTO app.cities VALUES ('jp', 13, 'Tokio'), ('us', 1, 'Seattle');
CREATE TABLE app.plans (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), code text NOT NULL UNIQUE, price numeric NOT NULL);
INSERT INTO app.plans (code, price) VALUES ('basic', 10);
CREATE TABLE app.levels (id integer GENERATED ALWAYS AS IDENTITY PRIMARY KEY, name text NOT NULL);
INSERT INTO app.levels (name) VALUES ('one');
`

// An apply brings the database to the declared state, in CSV and SQL, in
// the three modes, by a composite key, a chosen key, and an identity key,
// for values of many types; a second plan then shows nothing. Columns that
// the declaration does not name keep their values, and get their defaults
// in new rows.
func TestApplyBringsTheDeclaredState(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, applySchema)
			dir := writeFiles(t, map[string]string{
				"app/items.csv": "code,price,at,doc,raw,tags,mood,note\n" +
					"a,1.00,2026-11-19 00:00:00+00,\"{\"\"y\"\": [1,2], \"\"x\"\": 1}\",\"{\"\"x\"\":1}\",\"{1, 2}\",ok,\n" +
					"b,2.5,2026-11-19 00:00:00+00,\"{\"\"x\"\": 2}\",\"{\"\"x\"\":1}\",\"{2,1}\",happy,\"\"\n" +
					"c,3,2026-11-20T00:00:00Z,{},[],{},sad,new\n",
				"app/plans.csv": "code,price\nbasic,99\npro,20\n",
			})
			s := db.applySession(t, db.Config, dir)
			reqs := []plan.DiffRequest{
				request(t, s, csvTable("app", "items", "code", "price", "at", "doc", "raw", "tags", "mood", "note"), nil, config.ModeSync),
				request(t, s, sqlTable(t, "app", "cities", []string{"country", "code", "name"}, sqlStatement{
					sql: "INSERT INTO app.cities (country, code, name) VALUES ('jp', 13, 'Tokyo'), ('jp', 27, 'Osaka')", table: "app.cities", rows: 2,
				}), nil, config.ModeUpsert),
				request(t, s, csvTable("app", "plans", "code", "price"), []string{"code"}, config.ModeInsert),
				request(t, s, sqlTable(t, "app", "levels", []string{"id", "name"}, sqlStatement{
					sql: "INSERT INTO app.levels (id, name) VALUES (1, 'one'), (5, 'five')", table: "app.levels", rows: 2,
				}), nil, config.ModeUpsert),
			}
			got, err := applyAll(t.Context(), s, reqs, true)
			if err != nil {
				t.Fatalf("apply: %v", err)
			}
			if want := (applyResult{inserted: 4, updated: 2, deleted: 1}); got != want {
				t.Errorf("apply = %+v, want %+v", got, want)
			}
			checkEmpty(t, db, dir, reqs)

			want := []string{
				`app.items (a,1.00,"2026-11-19 00:00:00+00","{""x"": 1, ""y"": [1, 2]}","{""x"": 1}","{1,2}",ok,,"by hand","2020-01-01 00:00:00+00")`,
				// Only the columns that differ change: raw keeps its text.
				`app.items (b,2.50,"2026-11-19 00:00:00+00","{""x"": 2}","{""x"": 1}","{2,1}",happy,"","by hand","2020-01-01 00:00:00+00")`,
				// A new row gets the defaults of the undeclared columns.
				`app.items (c,3.00,"2026-11-20 00:00:00+00",{},[],{},sad,new,default,"2000-01-01 00:00:00+00")`,
			}
			if got := dump(t, db, "app.items"); !slices.Equal(got, want) {
				t.Errorf("rows:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			if got := dump(t, db, "app.cities", "app.levels"); !slices.Equal(got, []string{
				"app.cities (jp,13,Tokyo)", "app.cities (jp,27,Osaka)", "app.cities (us,1,Seattle)",
				"app.levels (1,one)", "app.levels (5,five)",
			}) {
				t.Errorf("rows: %v", got)
			}
			if got := db.Query(t, "SELECT code, price FROM app.plans ORDER BY code"); fmt.Sprint(got) != "[[basic 10] [pro 20]]" {
				t.Errorf("plans: %v", got)
			}
		})
	}
}

// A statement that fails rolls back the whole apply: every table is as it
// was, also the tables written before the failing one.
func TestApplyFailureChangesNothing(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA app;
				CREATE TABLE app.a (id integer PRIMARY KEY, v text);
				CREATE TABLE app.b (id integer PRIMARY KEY, n integer CHECK (n > 0));
				INSERT INTO app.a VALUES (1, 'one');
				INSERT INTO app.b VALUES (1, 1);
			`)
			before := dump(t, db, "app.a", "app.b")
			dir := writeFiles(t, map[string]string{"app/a.csv": "id,v\n1,uno\n2,two\n", "app/b.csv": "id,n\n1,1\n2,-5\n"})
			s := db.applySession(t, db.Config, dir)
			reqs := []plan.DiffRequest{
				request(t, s, csvTable("app", "a", "id", "v"), nil, config.ModeSync),
				request(t, s, csvTable("app", "b", "id", "n"), nil, config.ModeSync),
			}
			_, err := applyAll(t.Context(), s, reqs, true)
			want := `insert into table app.b: new row for relation "b" violates check constraint "b_n_check" ` +
				`(detail: Failing row contains (2, -5).) (constraint: b_n_check): a row to insert breaks a CHECK constraint of the table with a declared value, ` +
				`the default of a column that the declaration does not name, or a value that a trigger writes: change the value that breaks it`
			if err == nil || err.Error() != want {
				t.Errorf("apply: %v\nwant %s", err, want)
			}
			if err := s.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := dump(t, db, "app.a", "app.b"); !slices.Equal(got, before) {
				t.Errorf("rows after the failure:\n%v\nwant\n%v", got, before)
			}
		})
	}
}

// Inserts and updates go from referenced to referencing tables, across
// schemas, and deletions the other way.
func TestApplyOrderOfForeignKeys(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA geo;
				CREATE SCHEMA app;
				CREATE TABLE geo.countries (code text PRIMARY KEY, name text NOT NULL);
				CREATE TABLE app.offices (id integer PRIMARY KEY, country text NOT NULL REFERENCES geo.countries);
				CREATE TABLE app.desks (id integer PRIMARY KEY, office integer NOT NULL REFERENCES app.offices);
				INSERT INTO geo.countries VALUES ('jp', 'Japan'), ('xx', 'Old');
				INSERT INTO app.offices VALUES (1, 'jp'), (9, 'xx');
				INSERT INTO app.desks VALUES (10, 1), (90, 9);
			`)
			dir := writeFiles(t, map[string]string{
				"geo/countries.csv": "code,name\njp,Japan\nus,United States\n",
				"app/offices.csv":   "id,country\n1,jp\n2,us\n",
				"app/desks.csv":     "id,office\n10,1\n20,2\n",
			})
			s := db.applySession(t, db.Config, dir)
			reqs := []plan.DiffRequest{
				request(t, s, csvTable("app", "desks", "id", "office"), nil, config.ModeSync),
				request(t, s, csvTable("app", "offices", "id", "country"), nil, config.ModeSync),
				request(t, s, csvTable("geo", "countries", "code", "name"), nil, config.ModeSync),
			}
			names := []declaration.TableName{reqs[0].Table.Name, reqs[1].Table.Name, reqs[2].Table.Name}
			keys, err := s.ForeignKeys(t.Context(), names)
			if err != nil {
				t.Fatal(err)
			}
			wantKeys := []apply.ForeignKey{
				{Name: "desks_office_fkey", Table: names[0], References: names[1]},
				{Name: "offices_country_fkey", Table: names[1], References: names[2]},
			}
			if !slices.Equal(keys, wantKeys) {
				t.Errorf("ForeignKeys = %+v, want %+v", keys, wantKeys)
			}
			got, err := applyAll(t.Context(), s, reqs, true)
			if err != nil {
				t.Fatalf("apply: %v", err)
			}
			if want := (applyResult{inserted: 3, deleted: 3}); got != want {
				t.Errorf("apply = %+v, want %+v", got, want)
			}
			checkEmpty(t, db, dir, reqs)
		})
	}
}

// A table that references itself needs nothing special for one statement,
// with or without a deferrable foreign key, and a cycle of two tables works
// with deferrable foreign keys, which the commit checks.
func TestApplySelfReferenceAndCycle(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA app;
				CREATE TABLE app.nodes (id integer PRIMARY KEY, parent integer REFERENCES app.nodes);
				CREATE TABLE app.dnodes (id integer PRIMARY KEY, parent integer REFERENCES app.dnodes DEFERRABLE);
				INSERT INTO app.nodes VALUES (1, NULL), (2, 1), (3, 2);
				INSERT INTO app.dnodes VALUES (1, NULL), (2, 1), (3, 2);
				CREATE TABLE app.x (id integer PRIMARY KEY, y_id integer);
				CREATE TABLE app.y (id integer PRIMARY KEY, x_id integer REFERENCES app.x DEFERRABLE);
				ALTER TABLE app.x ADD CONSTRAINT x_y FOREIGN KEY (y_id) REFERENCES app.y DEFERRABLE;
			`)
			// New rows refer to each other, an updated row refers to a new
			// row, and a row and the row that it refers to are deleted.
			nodes := "id,parent\n1,\n2,4\n4,5\n5,1\n"
			dir := writeFiles(t, map[string]string{
				"app/nodes.csv": nodes, "app/dnodes.csv": nodes,
				"app/x.csv": "id,y_id\n1,1\n", "app/y.csv": "id,x_id\n1,1\n",
			})
			s := db.applySession(t, db.Config, dir)
			var reqs []plan.DiffRequest
			for _, name := range []string{"nodes", "dnodes"} {
				reqs = append(reqs, request(t, s, csvTable("app", name, "id", "parent"), nil, config.ModeSync))
			}
			reqs = append(reqs,
				request(t, s, csvTable("app", "x", "id", "y_id"), nil, config.ModeSync),
				request(t, s, csvTable("app", "y", "id", "x_id"), nil, config.ModeSync))
			got, err := applyAll(t.Context(), s, reqs, true)
			if err != nil {
				t.Fatalf("apply: %v", err)
			}
			if want := (applyResult{inserted: 6, updated: 2, deleted: 2}); got != want {
				t.Errorf("apply = %+v, want %+v", got, want)
			}
			checkEmpty(t, db, dir, reqs)

			// A deferred foreign key that fails when the apply runs the
			// constraints deferred to the commit after its writes (ADR-0084).
			bad := writeFiles(t, map[string]string{"app/x.csv": "id,y_id\n1,1\n2,7\n", "app/y.csv": "id,x_id\n1,1\n"})
			s = db.applySession(t, db.Config, bad)
			_, err = applyAll(t.Context(), s, []plan.DiffRequest{
				request(t, s, csvTable("app", "x", "id", "y_id"), nil, config.ModeSync),
				request(t, s, csvTable("app", "y", "id", "x_id"), nil, config.ModeSync),
			}, true)
			wantError(t, err, `run the constraints deferred to the commit: insert or update on table "x" violates foreign key constraint "x_y"`,
				"(constraint: x_y): a foreign key deferred to the commit failed when the apply checked it after every write: ")
		})
	}
}

// For the rows to delete, Diff counts the rows of every table that refer to
// them, on the columns of each foreign key, with its action ON DELETE; a
// table that the role may not read is unreadable.
func TestReferences(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA ref;
				CREATE TABLE ref.types (id integer PRIMARY KEY, code text NOT NULL UNIQUE, parent integer REFERENCES ref.types, UNIQUE (id, code));
				INSERT INTO ref.types VALUES (1, 'one', NULL), (2, 'two', 1), (3, 'three', 2), (4, 'four', 2);
				CREATE TABLE ref.na (id integer PRIMARY KEY, type_id integer REFERENCES ref.types);
				CREATE TABLE ref.cas (id integer PRIMARY KEY, type_id integer REFERENCES ref.types ON DELETE CASCADE);
				CREATE TABLE ref.sn (id integer PRIMARY KEY, type_id integer REFERENCES ref.types ON DELETE SET NULL);
				CREATE TABLE ref.comp (id integer PRIMARY KEY, type_id integer, type_code text,
					FOREIGN KEY (type_id, type_code) REFERENCES ref.types (id, code));
				CREATE TABLE ref.by_code (id integer PRIMARY KEY, type_code text REFERENCES ref.types (code) ON DELETE RESTRICT);
				CREATE TABLE ref.none (id integer PRIMARY KEY, type_id integer REFERENCES ref.types);
				CREATE SCHEMA hidden;
				CREATE TABLE hidden.secret (id integer PRIMARY KEY, type_id integer REFERENCES ref.types);
				INSERT INTO ref.na VALUES (1, 2), (2, 2), (3, 1);
				INSERT INTO ref.cas VALUES (1, 3);
				INSERT INTO ref.sn VALUES (1, 2), (2, NULL);
				INSERT INTO ref.comp VALUES (1, 2, 'two'), (2, 1, 'one');
				INSERT INTO ref.by_code VALUES (1, 'three');
				INSERT INTO ref.none VALUES (1, 1);
				INSERT INTO hidden.secret VALUES (1, 2);
			`)
			reader := db.Role(t, "reader")
			db.Exec(t, `GRANT USAGE ON SCHEMA ref TO `+quoteIdent(reader.User)+`;
				GRANT SELECT ON ALL TABLES IN SCHEMA ref TO `+quoteIdent(reader.User))
			// Rows 2 and 3 go. Row 4 stays and refers to row 2; row 3 refers
			// to row 2 too, but is deleted itself.
			dir := writeFiles(t, map[string]string{"ref/types.csv": "id,code,parent\n1,one,\n4,four,2\n"})
			want := []string{
				"ref.types 1 NO ACTION hidden.secret.secret_type_id_fkey(type_id) -> ref.types: 1",
				"ref.types 1 RESTRICT ref.by_code.by_code_type_code_fkey(type_code) -> ref.types: 1",
				"ref.types 1 CASCADE ref.cas.cas_type_id_fkey(type_id) -> ref.types: 1",
				"ref.types 1 NO ACTION ref.comp.comp_type_id_type_code_fkey(type_id,type_code) -> ref.types: 1",
				"ref.types 1 NO ACTION ref.na.na_type_id_fkey(type_id) -> ref.types: 2",
				"ref.types 1 SET NULL ref.sn.sn_type_id_fkey(type_id) -> ref.types set type_id: 1",
				"ref.types 1 NO ACTION ref.types.types_parent_fkey(parent) -> ref.types: 1",
			}
			for _, tt := range []struct {
				name string
				cfg  *pgx.ConnConfig
				want []string
			}{
				{"superuser", db.Config, want},
				{"role that may not read a table", reader, append([]string{
					"ref.types 1 NO ACTION hidden.secret.secret_type_id_fkey(type_id) -> ref.types: no usage",
				}, want[1:]...)},
			} {
				t.Run(tt.name, func(t *testing.T) {
					s := db.sessionWith(t, tt.cfg, dir)
					req := plan.DiffRequest{Table: csvTable("ref", "types", "id", "code", "parent"), Key: []string{"id"},
						Compare: []string{"code", "parent"}, Updates: true, Deletes: true}
					steps, conflicts := effectOf(t, s, []plan.DiffRequest{req})
					checkLines(t, "steps", steps, tt.want)
					checkLines(t, "conflicts", conflicts, nil)
				})
			}
		})
	}
}

// A write returns the number of rows that its statement changed, which the
// package apply compares with the plan: a trigger that skips a row makes the
// insert write 2 of the 3 rows of the plan. The comparison after the writes
// finds the row that the table lacks, and a session of a plan has none
// (ADR-0042).
func TestApplyRowCount(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA app;
				CREATE TABLE app.t (id integer PRIMARY KEY, v text);
				CREATE FUNCTION app.skip() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN IF NEW.id = 2 THEN RETURN NULL; END IF; RETURN NEW; END $$;
				CREATE TRIGGER skip BEFORE INSERT ON app.t FOR EACH ROW EXECUTE FUNCTION app.skip();
			`)
			dir := writeFiles(t, map[string]string{"app/t.csv": "id,v\n1,a\n2,b\n3,c\n"})
			s := db.applySession(t, db.Config, dir)
			req := request(t, s, csvTable("app", "t", "id", "v"), nil, config.ModeUpsert)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			// The pick takes the 3 rows of the plan, and the trigger keeps one
			// of them out of the statement.
			if c, err := s.Insert(t.Context(), req); c != (apply.Count{Picked: 3, Wrote: 2}) || err != nil {
				t.Errorf("Insert = %+v, %v, want 3 rows picked and 2 written", c, err)
			}
			left, err := s.DiffAgain(t.Context(), req)
			if lines := diffLines(left); err != nil || !slices.Equal(lines, []string{`+ "2" | "b"`}) {
				t.Errorf("DiffAgain = %v, %v, want the row that the trigger skipped", lines, err)
			}

			plain := db.session(t, dir)
			if _, err := plain.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if _, err := plain.DiffAgain(t.Context(), req); !errors.Is(err, errNotApply) {
				t.Errorf("DiffAgain on a session of a plan: %v, want %v", err, errNotApply)
			}
		})
	}
}

// Each privilege that an apply needs and the role lacks is an error before
// the statements of that kind.
func TestApplyPrivileges(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA app;
				CREATE TABLE app.t (id integer PRIMARY KEY, v text);
				INSERT INTO app.t VALUES (1, 'a'), (2, 'b');
			`)
			writer := db.Role(t, "writer")
			role := quoteIdent(writer.User)
			db.Exec(t, `GRANT USAGE ON SCHEMA app TO `+role+`; GRANT SELECT ON app.t TO `+role)
			dir := writeFiles(t, map[string]string{"app/t.csv": "id,v\n1,z\n3,c\n"})
			// Each run closes its session, which lets go of the lock of the
			// apply.
			run := func() error {
				s, err := ConnectConfig(t.Context(), writer, Options{Dir: dir, Apply: true})
				if err != nil {
					return err
				}
				defer func() { _ = s.Close(context.Background()) }()
				_, err = applyAll(t.Context(), s, []plan.DiffRequest{request(t, s, csvTable("app", "t", "id", "v"), nil, config.ModeSync)}, true)
				return err
			}
			for _, step := range []struct {
				want  string
				grant string
			}{
				{`an apply needs INSERT on table app.t, and the role "` + writer.User + `" may not insert into its column "id": grant the role INSERT on the table`,
					`GRANT INSERT ON app.t TO ` + role},
				{`an apply needs UPDATE on table app.t, and the role "` + writer.User + `" may not update its column "v": grant the role UPDATE on the table`,
					`GRANT UPDATE ON app.t TO ` + role},
				{`an apply needs DELETE on table app.t, and the role "` + writer.User + `" lacks it: grant the role DELETE on the table, or apply without deleting rows`,
					`GRANT DELETE ON app.t TO ` + role},
			} {
				if err := run(); err == nil || err.Error() != step.want {
					t.Errorf("apply: %v\nwant %s", err, step.want)
				}
				db.Exec(t, step.grant)
			}
			if err := run(); err != nil {
				t.Errorf("apply with every privilege: %v", err)
			}
			if got := dump(t, db, "app.t"); !slices.Equal(got, []string{"app.t (1,z)", "app.t (3,c)"}) {
				t.Errorf("rows: %v", got)
			}
		})
	}
}

// waitWriter passes the first line that it gets to a channel.
type waitWriter chan string

func (w waitWriter) Write(p []byte) (int, error) {
	w <- string(p)
	return len(p), nil
}

// A second apply on the same database waits for the first, says so, and
// then finds nothing left to do.
func TestApplyWaitsForAnotherApply(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `CREATE SCHEMA app; CREATE TABLE app.t (id integer PRIMARY KEY, v text);`)
			dir := writeFiles(t, map[string]string{"app/t.csv": "id,v\n1,a\n"})
			first := db.applySession(t, db.Config, dir)
			req := request(t, first, csvTable("app", "t", "id", "v"), nil, config.ModeSync)
			if _, err := first.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}

			wait := make(waitWriter, 1)
			type connected struct {
				s   *Session
				err error
			}
			second := make(chan connected, 1)
			go func() {
				s, err := ConnectConfig(t.Context(), db.Config, Options{Dir: dir, Apply: true, Wait: wait})
				second <- connected{s, err}
			}()
			select {
			case line := <-wait:
				if want := fmt.Sprintf("kortopi: waiting for another apply on database %q to finish\n", db.Name); line != want {
					t.Errorf("wait line %q, want %q", line, want)
				}
			case c := <-second:
				t.Fatalf("the second apply did not wait: %v", c.err)
			case <-time.After(time.Minute):
				t.Fatal("the second apply neither waited nor connected")
			}
			// The first holds the lock, and the second waits for it, in a
			// transaction: neither holds a lock of its session.
			waitForLocks(t, db, 1, 1)
			if c, err := first.Insert(t.Context(), req); err != nil || c.Wrote != 1 {
				t.Fatalf("Insert = %+v, %v", c, err)
			}
			if err := first.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			c := <-second
			if c.err != nil {
				t.Fatal(c.err)
			}
			defer func() { _ = c.s.Close(context.Background()) }()
			got, err := c.s.Diff(t.Context(), req)
			if err != nil || len(diffLines(got)) > 0 {
				t.Errorf("the second apply found %v, %v; want nothing to do", diffLines(got), err)
			}
			if err := c.s.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			// Both connections are open, and both transactions have ended:
			// a lock of a session would show now.
			waitForLocks(t, db, 0, 0)
		})
	}
}

// waitForLocks waits until the database has granted advisory locks and
// waiting ones, and fails the test after a minute.
func waitForLocks(t *testing.T, db testDB, granted, waiting int) {
	t.Helper()
	want := fmt.Sprintf("[[%d %d]]", granted, waiting)
	var got string
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		got = fmt.Sprint(db.Query(t, `SELECT count(*) FILTER (WHERE granted), count(*) FILTER (WHERE NOT granted)
			FROM pg_locks WHERE locktype = 'advisory' AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`))
		if got == want {
			return
		}
	}
	t.Fatalf("advisory locks (granted, waiting) = %s, want %s", got, want)
}

// A row that another transaction changes after the apply read it makes the
// apply fail with the advice to run it again, and the apply changes
// nothing.
func TestApplyConcurrentChange(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `CREATE SCHEMA app; CREATE TABLE app.t (id integer PRIMARY KEY, v text); INSERT INTO app.t VALUES (1, 'a');`)
			dir := writeFiles(t, map[string]string{"app/t.csv": "id,v\n1,b\n"})
			s := db.applySession(t, db.Config, dir)
			req := request(t, s, csvTable("app", "t", "id", "v"), nil, config.ModeSync)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			db.Exec(t, `UPDATE app.t SET v = 'other' WHERE id = 1`)
			_, err := s.Update(t.Context(), req)
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("Update: %v, want ErrConflict", err)
			}
			wantError(t, err, "update table app.t: could not serialize access due to concurrent update: "+
				"another transaction changed the rows while the apply ran, so nothing was written: run the apply again")
			if err := s.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := dump(t, db, "app.t"); !slices.Equal(got, []string{"app.t (1,other)"}) {
				t.Errorf("rows: %v", got)
			}

			// A row with a declared key that another transaction adds after
			// the apply read the table.
			dir = writeFiles(t, map[string]string{"app/t.csv": "id,v\n1,other\n2,new\n"})
			s = db.applySession(t, db.Config, dir)
			req = request(t, s, csvTable("app", "t", "id", "v"), nil, config.ModeSync)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			db.Exec(t, `INSERT INTO app.t VALUES (2, 'theirs')`)
			_, err = s.Insert(t.Context(), req)
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("Insert: %v, want ErrConflict", err)
			}
			wantKeyConflict := func(t *testing.T, err error, key, advice string) {
				t.Helper()
				want := `insert into table app.t: duplicate key value violates unique constraint "t_pkey" (detail: Key (id)=(` + key + `) already exists.) ` +
					"(constraint: t_pkey): another transaction inserted a row with the key of a row to insert after the apply read table app.t, " + advice
				if !errors.Is(err, ErrConflict) || err.Error() != want {
					t.Errorf("Insert:\n%v\nwant ErrConflict and\n%s", err, want)
				}
			}
			// The table has no trigger, so another transaction inserted it.
			wantKeyConflict(t, err, "2", "so nothing was written: run the apply again")
			if err := s.Close(t.Context()); err != nil {
				t.Fatal(err)
			}

			// A trigger that gives a row to insert the key of a stored row
			// fails the insert alike, on every run.
			db.Exec(t, `CREATE FUNCTION app.shift() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN NEW.id := NEW.id - 1; RETURN NEW; END$$;
				CREATE TRIGGER shift BEFORE INSERT ON app.t FOR EACH ROW EXECUTE FUNCTION app.shift();`)
			dir = writeFiles(t, map[string]string{"app/t.csv": "id,v\n1,other\n2,theirs\n3,new\n"})
			s = db.applySession(t, db.Config, dir)
			req = request(t, s, csvTable("app", "t", "id", "v"), nil, config.ModeSync)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			_, err = s.Insert(t.Context(), req)
			wantKeyConflict(t, err, "2", "or a trigger of the insert changed the key of a row to insert to the key of a row that the table holds, so nothing was written: "+
				"run the apply again, and if it fails again, check the triggers of table app.t")
		})
	}
}

// An apply leaves no object behind, after a commit and after a rollback,
// and a session closed without Commit changes nothing.
func TestApplyLeavesNothingBehind(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `CREATE SCHEMA app; CREATE TABLE app.t (id integer PRIMARY KEY, at timestamptz); INSERT INTO app.t VALUES (1, NULL);`)
			before := db.Objects(t)
			rows := dump(t, db, "app.t")
			dir := writeFiles(t, map[string]string{"app/t.csv": "id,at\n2,2026-11-20 00:00:00+00\n"})

			// Closed without Commit.
			s, err := ConnectConfig(t.Context(), db.Config, Options{Dir: dir, Apply: true})
			if err != nil {
				t.Fatal(err)
			}
			req := request(t, s, csvTable("app", "t", "id", "at"), nil, config.ModeSync)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Insert(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := dump(t, db, "app.t"); !slices.Equal(got, rows) {
				t.Errorf("rows after a close without Commit: %v, want %v", got, rows)
			}
			if got := db.Objects(t); !slices.Equal(got, before) {
				t.Errorf("after a rollback, the catalogs differ:\n%s", pgtest.Difference(before, got))
			}

			// Committed.
			s, err = ConnectConfig(t.Context(), db.Config, Options{Dir: dir, Apply: true})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := applyAll(t.Context(), s, []plan.DiffRequest{req}, true); err != nil {
				t.Fatal(err)
			}
			if err := s.Commit(t.Context()); err == nil {
				t.Error("a second Commit succeeded")
			}
			if _, err := s.Insert(t.Context(), req); err == nil {
				t.Error("Insert after Commit succeeded")
			}
			if err := s.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := dump(t, db, "app.t"); !slices.Equal(got, []string{`app.t (2,"2026-11-20 00:00:00+00")`}) {
				t.Errorf("rows after the commit: %v", got)
			}
			if got := db.Objects(t); !slices.Equal(got, before) {
				t.Errorf("after a commit, the catalogs differ:\n%s", pgtest.Difference(before, got))
			}
		})
	}
}

// A session of a plan writes nothing.
func TestPlanSessionWritesNothing(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `CREATE SCHEMA app; CREATE TABLE app.t (id integer PRIMARY KEY);`)
			dir := writeFiles(t, map[string]string{"app/t.csv": "id\n1\n"})
			s := db.session(t, dir)
			req := request(t, s, csvTable("app", "t", "id"), nil, config.ModeSync)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			for name, f := range map[string]func() error{
				"Insert": func() error { _, err := s.Insert(t.Context(), req); return err },
				"Update": func() error { _, err := s.Update(t.Context(), req); return err },
				"Delete": func() error { _, err := s.Delete(t.Context(), req); return err },
				"Defer":  func() error { return s.Defer(t.Context(), []apply.ForeignKey{{Name: "x", Deferrable: true}}) },
				"Commit": func() error { return s.Commit(t.Context()) },
			} {
				if err := f(); !errors.Is(err, errNotApply) {
					t.Errorf("%s on a session of a plan: %v", name, err)
				}
			}
		})
	}
}

// A load error of one table leaves the session of an apply usable, and the
// declared rows of the other tables stay loaded.
func TestApplyLoadErrorKeepsTheSession(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `CREATE SCHEMA app; CREATE TABLE app.a (id integer PRIMARY KEY); CREATE TABLE app.b (id integer PRIMARY KEY);`)
			dir := writeFiles(t, map[string]string{"app/a.csv": "id\n1\n", "app/b.csv": "id\nx\n"})
			s := db.applySession(t, db.Config, dir)
			a := request(t, s, csvTable("app", "a", "id"), nil, config.ModeSync)
			b := request(t, s, csvTable("app", "b", "id"), nil, config.ModeSync)
			if _, err := s.Diff(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Diff(t.Context(), b); err == nil {
				t.Fatal("Diff of a bad value succeeded")
			}
			if c, err := s.Insert(t.Context(), a); err != nil || c.Wrote != 1 {
				t.Fatalf("Insert = %+v, %v", c, err)
			}
			if _, err := s.Insert(t.Context(), b); err == nil {
				t.Error("Insert of a table that did not load succeeded")
			}
			if err := s.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := dump(t, db, "app.a"); !slices.Equal(got, []string{"app.a (1)"}) {
				t.Errorf("rows: %v", got)
			}
		})
	}
}

// The errors of PostgreSQL in a write name the table and the constraint,
// and say what to do.
func TestApplyErrors(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA app;
				CREATE TABLE app.parent (id integer PRIMARY KEY);
				INSERT INTO app.parent VALUES (1);
				CREATE TABLE app.child (id integer PRIMARY KEY, parent integer REFERENCES app.parent);
				INSERT INTO app.child VALUES (1, 1);
				CREATE TABLE app.u (id integer PRIMARY KEY, code text UNIQUE);
				INSERT INTO app.u VALUES (1, 'a');
				CREATE TABLE app.nn (id integer PRIMARY KEY, v text, must text NOT NULL);
				CREATE DOMAIN app.note_text AS text NOT NULL;
				CREATE TABLE app.dom (id integer PRIMARY KEY, note app.note_text);
				CREATE TABLE app.swap (id integer PRIMARY KEY, code text NOT NULL UNIQUE);
				INSERT INTO app.swap VALUES (1, 'a'), (2, 'b');
				CREATE TABLE app.dswap (id integer PRIMARY KEY, code text NOT NULL UNIQUE DEFERRABLE);
				INSERT INTO app.dswap VALUES (1, 'a'), (2, 'b');
				CREATE TABLE app.slot (id integer PRIMARY KEY, during int4range NOT NULL, EXCLUDE USING gist (during WITH &&));
				INSERT INTO app.slot VALUES (1, '[1,5)'), (2, '[5,10)');
				CREATE TABLE app.item (code text PRIMARY KEY, weight integer NOT NULL CHECK (weight <= 10));
				CREATE TABLE app.method (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), code text NOT NULL UNIQUE);
				INSERT INTO app.method (id, code) VALUES ('56583e77-12aa-4a9a-bfd7-a4d7cd5e3977', 'qr_test'), (DEFAULT, 'card');
				CREATE TABLE app.reservation (id integer PRIMARY KEY, method_id uuid REFERENCES app.method);
				INSERT INTO app.reservation VALUES (1, '56583e77-12aa-4a9a-bfd7-a4d7cd5e3977');
				CREATE TABLE app.dup (id integer PRIMARY KEY, code text NOT NULL UNIQUE);
				INSERT INTO app.dup VALUES (1, 'a'), (2, 'b');
				CREATE TABLE app.dkey (id integer PRIMARY KEY, code text NOT NULL UNIQUE DEFERRABLE);
				INSERT INTO app.dkey VALUES (1, 'a'), (2, 'b'), (3, 'c');
				CREATE TABLE app.sdp (id integer PRIMARY KEY);
				INSERT INTO app.sdp VALUES (0), (1);
				CREATE TABLE app.sdc (id integer PRIMARY KEY, p integer UNIQUE DEFAULT 0 REFERENCES app.sdp ON DELETE SET DEFAULT);
				INSERT INTO app.sdc VALUES (1, 1), (10, 0);
				CREATE TABLE app.edp (r int4range PRIMARY KEY);
				INSERT INTO app.edp VALUES ('[0,1)'), ('[5,6)');
				CREATE TABLE app.edc (id integer PRIMARY KEY, r int4range DEFAULT '[0,1)' REFERENCES app.edp ON DELETE SET DEFAULT, EXCLUDE USING gist (r WITH &&));
				INSERT INTO app.edc VALUES (1, '[5,6)'), (2, '[0,1)');
				CREATE TABLE app.fdp (id integer PRIMARY KEY);
				INSERT INTO app.fdp VALUES (1), (2);
				CREATE TABLE app.fdc (id integer PRIMARY KEY, p integer DEFAULT 99 REFERENCES app.fdp ON DELETE SET DEFAULT);
				INSERT INTO app.fdc VALUES (1, 1);
				CREATE TABLE app.pu (id integer PRIMARY KEY, code text NOT NULL);
				CREATE UNIQUE INDEX pu_code_live ON app.pu (code) WHERE id > 0;
				INSERT INTO app.pu VALUES (1, 'a');
				CREATE TABLE app.eu (id integer PRIMARY KEY, code text NOT NULL);
				CREATE UNIQUE INDEX eu_lower_code ON app.eu (lower(code));
				INSERT INTO app.eu VALUES (1, 'a'), (2, 'b');
				CREATE TABLE app.ou (id integer PRIMARY KEY, slug text NOT NULL UNIQUE);
				CREATE TABLE app.du (id integer PRIMARY KEY, slug text NOT NULL UNIQUE DEFAULT 'x');
				CREATE TABLE app.rk (id integer PRIMARY KEY, code text NOT NULL UNIQUE);
				INSERT INTO app.rk VALUES (1, 'a'), (2, 'b');
				CREATE TABLE app.rkc (id integer PRIMARY KEY, code text REFERENCES app.rk (code) ON UPDATE CASCADE);
				CREATE TABLE app.snp (id integer PRIMARY KEY);
				INSERT INTO app.snp VALUES (1), (2);
				CREATE TABLE app.snc (id integer PRIMARY KEY, p integer NOT NULL REFERENCES app.snp ON DELETE SET NULL);
				INSERT INTO app.snc VALUES (1, 2);
				CREATE TABLE app.rp (id integer PRIMARY KEY, code text NOT NULL UNIQUE);
				INSERT INTO app.rp VALUES (1, 'a');
				CREATE TABLE app.rpc (code text REFERENCES app.rp (code), region integer) PARTITION BY LIST (region);
				CREATE TABLE app.rpc_1 PARTITION OF app.rpc FOR VALUES IN (1);
				INSERT INTO app.rpc VALUES ('a', 1);
				CREATE TABLE app.gc (id integer PRIMARY KEY, code text NOT NULL, lc text GENERATED ALWAYS AS (lower(code)) STORED UNIQUE);
				INSERT INTO app.gc (id, code) VALUES (1, 'A');
				CREATE TABLE app.sq (id serial PRIMARY KEY, code text NOT NULL UNIQUE);
				INSERT INTO app.sq VALUES (1, 'a');
				CREATE TABLE app.dfp (id integer PRIMARY KEY);
				INSERT INTO app.dfp VALUES (1), (2);
				CREATE TABLE app.dfc (id integer PRIMARY KEY, p integer NOT NULL REFERENCES app.dfp ON DELETE SET DEFAULT);
				INSERT INTO app.dfc VALUES (1, 2);
				CREATE DOMAIN app.req_int AS integer NOT NULL;
				CREATE TABLE app.dnp (id integer PRIMARY KEY);
				INSERT INTO app.dnp VALUES (1), (2);
				CREATE TABLE app.dnc (id integer PRIMARY KEY, p app.req_int REFERENCES app.dnp ON DELETE SET NULL);
				INSERT INTO app.dnc VALUES (1, 2);
				CREATE TABLE app.unp (id integer PRIMARY KEY, code text NOT NULL UNIQUE);
				INSERT INTO app.unp VALUES (1, 'a');
				CREATE TABLE app.unc (id integer PRIMARY KEY, code text NOT NULL REFERENCES app.unp (code) ON UPDATE SET NULL);
				INSERT INTO app.unc VALUES (1, 'a');
				CREATE TABLE app.gu (id integer PRIMARY KEY, a integer NOT NULL, g integer GENERATED ALWAYS AS (a * 10) STORED UNIQUE);
				INSERT INTO app.gu (id, a) VALUES (1, 1);
				CREATE DOMAIN app.req_text AS text NOT NULL;
				CREATE TABLE app.dmp (id integer PRIMARY KEY, code text NOT NULL UNIQUE);
				INSERT INTO app.dmp VALUES (1, 'a');
				CREATE TABLE app.dmc (id integer PRIMARY KEY, pcode app.req_text REFERENCES app.dmp (code) ON UPDATE SET NULL);
				INSERT INTO app.dmc VALUES (1, 'a');
				CREATE TABLE app.ia (id integer GENERATED ALWAYS AS IDENTITY PRIMARY KEY, code text NOT NULL UNIQUE);
				INSERT INTO app.ia OVERRIDING SYSTEM VALUE VALUES (1, 'a');
				CREATE SCHEMA x;
				CREATE TABLE x.t (id integer PRIMARY KEY);
				INSERT INTO x.t VALUES (1), (2);
				CREATE SCHEMA y;
				CREATE TABLE y.t (ref integer PRIMARY KEY DEFAULT 1 REFERENCES x.t ON DELETE SET DEFAULT);
				INSERT INTO y.t VALUES (1), (2);
			`)
			tests := []struct {
				name  string
				files map[string]string
				table declaration.Table
				// want is the whole error, with {dir} for the data directory and
				// {key} for one of keys, which PostgreSQL may meet in either
				// order; part is a part of it, for an error whose detail
				// differs between the versions of PostgreSQL. With neither,
				// the apply succeeds.
				want, part string
				keys       []string
				onInsert   []config.InsertValue
				// key is the match key, the primary key when it is nil.
				key []string
				// mode is the mode of the table, sync when it is empty.
				mode config.Mode
			}{
				{
					name:  "missing referenced row",
					files: map[string]string{"app/child.csv": "id,parent\n1,1\n2,9\n"},
					table: csvTable("app", "child", "id", "parent"),
					want: `insert into table app.child: insert or update on table "child" violates foreign key constraint "child_parent_fkey" ` +
						`(detail: Key (parent)=(9) is not present in table "parent".) (constraint: child_parent_fkey): ` +
						`a row refers to a row that does not exist: declare the referenced row too, or correct the reference`,
				},
				{
					name:  "row to delete that is still referenced",
					files: map[string]string{"app/parent.csv": "id\n2\n"},
					table: csvTable("app", "parent", "id"),
					want: `delete from table app.parent: update or delete on table "parent" violates foreign key constraint "child_parent_fkey" on table "child" ` +
						`(detail: Key (id)=(1) is still referenced from table "child".) (constraint: child_parent_fkey): ` +
						"the row is still referenced by other rows: it is id=1, the row to delete of table app.parent, " +
						"or a row that the deletion deletes with it, through ON DELETE CASCADE or a trigger: " +
						"change or remove the rows that reference it first, or keep id=1 in the declaration",
				},
				{
					// PostgreSQL names the row by the ID that the key
					// references, and the advice by the match key.
					name:  "row to delete with a generated ID that is still referenced",
					files: map[string]string{"app/method.csv": "code\ncard\n"},
					table: csvTable("app", "method", "code"),
					key:   []string{"code"},
					want: `delete from table app.method: update or delete on table "method" violates foreign key constraint "reservation_method_id_fkey" ` +
						`on table "reservation" (detail: Key (id)=(56583e77-12aa-4a9a-bfd7-a4d7cd5e3977) is still referenced from table "reservation".) ` +
						"(constraint: reservation_method_id_fkey): the row is still referenced by other rows: it is code=qr_test, the row to delete of table app.method, " +
						"or a row that the deletion deletes with it, through ON DELETE CASCADE or a trigger: " +
						"change or remove the rows that reference it first, or keep code=qr_test in the declaration",
				},
				{
					// The plan has no row to update or to delete, and the
					// column of the key may be NULL, so rows cannot match by
					// the key.
					name:  "unique key other than the match key",
					files: map[string]string{"app/u.csv": "id,code\n1,a\n2,a\n"},
					table: csvTable("app", "u", "id", "code"),
					want:  `insert into table app.u: duplicate key value violates unique constraint "u_code_key" (detail: Key (code)=(a) already exists.) (constraint: u_code_key): another row already holds the value of a unique key other than the match key: the row may be another declared row or a row that another transaction wrote after the apply read the table: change the declared value, change or delete that row in an earlier apply (declare its new value, or remove it from the declaration and apply with --allow-delete), and then declare the new row, or run the apply again, if another transaction wrote it`,
				},
				{
					// Mode upsert leaves the stored row in place, also with
					// --allow-delete.
					name:  "unique key other than the match key, in mode upsert",
					files: map[string]string{"app/u.csv": "id,code\n2,a\n"},
					table: csvTable("app", "u", "id", "code"),
					mode:  config.ModeUpsert,
					want:  `insert into table app.u: duplicate key value violates unique constraint "u_code_key" (detail: Key (code)=(a) already exists.) (constraint: u_code_key): another row already holds the value of a unique key other than the match key: the row may be a stored row that the declaration lacks, which mode upsert leaves in place, another declared row, or a row that another transaction wrote after the apply read the table: change the declared value, change or delete that row first (declare its new value in an earlier apply, or delete it with a statement of your own), and then declare the new row, or run the apply again, if another transaction wrote it`,
				},
				{
					// Two declared rows that hold one value of a key.
					name:  "two declared rows with the same value of a unique key",
					files: map[string]string{"app/dup.csv": "id,code\n1,x\n2,x\n"},
					table: csvTable("app", "dup", "id", "code"),
					want:  `update table app.dup: duplicate key value violates unique constraint "dup_code_key" (detail: Key (code)=(x) already exists.) (constraint: dup_code_key): another row already holds the value of a unique key other than the match key: the row may be another declared row that holds the same value, a declared row whose value of the key the update changes too, as when declared rows swap their values or pass them on, which fails because the key is not DEFERRABLE, so PostgreSQL checks it for each row as the update writes it, or a row that another transaction wrote after the apply read the table: give each declared row a value of its own, change rows that swap or pass on their values in two applies, the first of which gives them values that no row holds, create the key again as DEFERRABLE, which PostgreSQL then checks at the end of the statement, change or delete that row in an earlier apply (declare its new value, or remove it from the declaration and apply with --allow-delete), or run the apply again, if another transaction wrote it`,
				},
				{
					// A key that is DEFERRABLE already: the other row is one
					// that the update does not change.
					name:  "a value of a unique key that is DEFERRABLE, held by a row that stays",
					files: map[string]string{"app/dkey.csv": "id,code\n1,c\n2,a\n"},
					table: csvTable("app", "dkey", "id", "code"),
					mode:  config.ModeUpsert,
					want:  `update table app.dkey: duplicate key value violates unique constraint "dkey_code_key" (detail: Key (code)=(c) already exists.) (constraint: dkey_code_key): another row already holds the value of a unique key other than the match key: the row may be another declared row that holds the same value, a stored row that the declaration lacks, which mode upsert leaves in place, or a row that another transaction wrote after the apply read the table: give each declared row a value of its own, change or delete that row first (declare its new value in an earlier apply, or delete it with a statement of your own), or run the apply again, if another transaction wrote it`,
				},
				{
					name:  "a value of a unique key that ON DELETE SET DEFAULT gives",
					files: map[string]string{"app/sdp.csv": "id\n0\n"},
					table: csvTable("app", "sdp", "id"),
					want: `delete from table app.sdp: duplicate key value violates unique constraint "sdc_p_key" (detail: Key (p)=(0) already exists.) ` +
						"(constraint: sdc_p_key): the deletion wrote a value of a unique key that another row holds: ON DELETE SET NULL or SET DEFAULT of a foreign key " +
						"set a column of the key in a row that references a row to delete, or a trigger of the deletion wrote the row: " +
						"change the rows that reference the rows to delete first, or the default of the column, or keep the rows to delete in the declaration",
				},
				{
					name:  "values of an exclusion constraint that ON DELETE SET DEFAULT gives",
					files: map[string]string{"app/edp.csv": "r\n\"[0,1)\"\n"},
					table: csvTable("app", "edp", "r"),
					want: `delete from table app.edp: conflicting key value violates exclusion constraint "edc_r_excl" ` +
						"(detail: Key (r)=([0,1)) conflicts with existing key (r)=([0,1)).) (constraint: edc_r_excl): " +
						"the deletion wrote values that conflict with another row under an exclusion constraint: ON DELETE SET NULL or SET DEFAULT of a foreign key " +
						"set a column of the constraint in a row that references a row to delete, or a trigger of the deletion wrote the row: " +
						"change the rows that reference the rows to delete first, or the default of the column, or keep the rows to delete in the declaration",
				},
				{
					// The default refers to a row that does not exist.
					name:  "a reference that ON DELETE SET DEFAULT gives",
					files: map[string]string{"app/fdp.csv": "id\n2\n"},
					table: csvTable("app", "fdp", "id"),
					want: `delete from table app.fdp: insert or update on table "fdc" violates foreign key constraint "fdc_p_fkey" ` +
						`(detail: Key (p)=(99) is not present in table "fdp".) (constraint: fdc_p_fkey): ` +
						`the deletion set the columns of foreign key "fdc_p_fkey" in rows of table app.fdc that reference a row that it deletes to their defaults, ` +
						"through ON DELETE SET DEFAULT, and the defaults refer to a row that does not exist: give those columns defaults that refer to a row that stays, " +
						"change or remove the rows that reference the rows to delete first, or keep the rows to delete in the declaration",
				},
				{
					// The update meets the other row of the swap first, in
					// either order.
					name:  "two rows that swap the values of a unique key",
					files: map[string]string{"app/swap.csv": "id,code\n1,b\n2,a\n"},
					table: csvTable("app", "swap", "id", "code"),
					want:  `update table app.swap: duplicate key value violates unique constraint "swap_code_key" (detail: Key (code)=({key}) already exists.) (constraint: swap_code_key): another row already holds the value of a unique key other than the match key: the row may be another declared row that holds the same value, a declared row whose value of the key the update changes too, as when declared rows swap their values or pass them on, which fails because the key is not DEFERRABLE, so PostgreSQL checks it for each row as the update writes it, or a row that another transaction wrote after the apply read the table: give each declared row a value of its own, change rows that swap or pass on their values in two applies, the first of which gives them values that no row holds, create the key again as DEFERRABLE, which PostgreSQL then checks at the end of the statement, change or delete that row in an earlier apply (declare its new value, or remove it from the declaration and apply with --allow-delete), or run the apply again, if another transaction wrote it`,
					keys:  []string{"a", "b"},
				},
				{
					name:     "a value of on_insert that breaks a CHECK constraint",
					files:    map[string]string{"app/item.csv": "code\nheavy\n"},
					table:    csvTable("app", "item", "code"),
					onInsert: []config.InsertValue{{Column: "weight", Value: "11"}},
					want: `insert into table app.item: new row for relation "item" violates check constraint "item_weight_check" ` +
						`(detail: Failing row contains (heavy, 11).) (constraint: item_weight_check): ` +
						`a row to insert breaks a CHECK constraint of the table with a declared value, a value of on_insert of [tables."app.item"] in {dir}kortopi.toml, ` +
						"the default of a column that the declaration does not name, or a value that a trigger writes: change the value that breaks it",
				},
				{
					// The way out that the advice gives.
					name:  "two rows that swap the values of a unique key that is DEFERRABLE",
					files: map[string]string{"app/dswap.csv": "id,code\n1,b\n2,a\n"},
					table: csvTable("app", "dswap", "id", "code"),
				},
				{
					name:  "two rows that swap their values under an exclusion constraint",
					files: map[string]string{"app/slot.csv": "id,during\n1,\"[5,10)\"\n2,\"[1,5)\"\n"},
					table: csvTable("app", "slot", "id", "during"),
					want:  `update table app.slot: conflicting key value violates exclusion constraint "slot_during_excl" (detail: Key (during)=({key}) conflicts with existing key (during)=({key}).) (constraint: slot_during_excl): another row already holds values that conflict with the row under the exclusion constraint: the row may be another declared row whose values conflict with it, a declared row whose values the update changes too, as when declared rows swap their values or pass them on, which fails because the constraint is not DEFERRABLE, so PostgreSQL checks it for each row as the update writes it, or a row that another transaction wrote after the apply read the table: give the declared rows values that do not conflict, change rows that swap or pass on their values in two applies, the first of which gives them values that conflict with no row, create the constraint again as DEFERRABLE, which PostgreSQL then checks at the end of the statement, change or delete that row in an earlier apply (declare its new values, or remove it from the declaration and apply with --allow-delete), or run the apply again, if another transaction wrote it`,
					keys:  []string{"[1,5)", "[5,10)"},
				},
				{
					// A partial index can neither match rows nor be a
					// constraint, and kortopi does not know its columns.
					name:  "a partial unique index",
					files: map[string]string{"app/pu.csv": "id,code\n1,a\n2,a\n"},
					table: csvTable("app", "pu", "id", "code"),
					want:  `insert into table app.pu: duplicate key value violates unique constraint "pu_code_live" (detail: Key (code)=(a) already exists.) (constraint: pu_code_live): another row already holds the value of a unique key other than the match key: the row may be another declared row, another row to insert, with a declared value, a value of on_insert, or the default of a column that the declaration does not name, or a row that another transaction wrote after the apply read the table: change the value that the rows give the key, change or delete that row in an earlier apply (declare its new value, or remove it from the declaration and apply with --allow-delete), and then declare the new row, or run the apply again, if another transaction wrote it`,
				},
				{
					// Nor can an index of an expression, also in an update.
					name:  "rows that swap the values of an index of an expression",
					files: map[string]string{"app/eu.csv": "id,code\n1,b\n2,a\n"},
					table: csvTable("app", "eu", "id", "code"),
					keys:  []string{"a", "b"},
					want:  `update table app.eu: duplicate key value violates unique constraint "eu_lower_code" (detail: Key (lower(code))=({key}) already exists.) (constraint: eu_lower_code): another row already holds the value of a unique key other than the match key: the row may be another declared row that holds the same value, a declared row whose value of the key the update changes too, as when declared rows swap their values or pass them on, which fails because the key is not DEFERRABLE, so PostgreSQL checks it for each row as the update writes it, or a row that another transaction wrote after the apply read the table: give each declared row a value of its own, change rows that swap or pass on their values in two applies, the first of which gives them values that no row holds, change or delete that row in an earlier apply (declare its new value, or remove it from the declaration and apply with --allow-delete), or run the apply again, if another transaction wrote it`,
				},
				{
					// Every row to insert gets the one value of on_insert.
					name:     "a value of on_insert of a unique key",
					files:    map[string]string{"app/ou.csv": "id\n1\n2\n"},
					table:    csvTable("app", "ou", "id"),
					onInsert: []config.InsertValue{{Column: "slug", Value: "x"}},
					want:     `insert into table app.ou: duplicate key value violates unique constraint "ou_slug_key" (detail: Key (slug)=(x) already exists.) (constraint: ou_slug_key): another row already holds the value of a unique key other than the match key: the row may be another declared row, another row to insert, which gets the same value of on_insert of [tables."app.ou"] in {dir}kortopi.toml for column "slug", or a row that another transaction wrote after the apply read the table: declare column "slug" with a value of its own in each row, change or delete that row in an earlier apply (declare its new value, or remove it from the declaration and apply with --allow-delete), and then declare the new row, or run the apply again, if another transaction wrote it`,
				},
				{
					// And the one default of a column that it does not name.
					name:  "a default of a unique key",
					files: map[string]string{"app/du.csv": "id\n1\n2\n"},
					table: csvTable("app", "du", "id"),
					want:  `insert into table app.du: duplicate key value violates unique constraint "du_slug_key" (detail: Key (slug)=(x) already exists.) (constraint: du_slug_key): another row already holds the value of a unique key other than the match key: the row may be another declared row, a row that holds the value that the default of column "slug", which the declaration does not name, gives: another row to insert, when the default gives every row the same value, or a stored row, when it takes the value from a sequence that is behind the values that the table holds, or a row that another transaction wrote after the apply read the table: declare column "slug" with a value of its own in each row, or move the sequence beyond the values that the table holds, change or delete that row in an earlier apply (declare its new value, or remove it from the declaration and apply with --allow-delete), and then declare the new row, or run the apply again, if another transaction wrote it`,
				},
				{
					// A key that a foreign key references cannot become
					// DEFERRABLE (uniqueIndexSQL).
					name:  "rows that swap the values of a key that a foreign key references",
					files: map[string]string{"app/rk.csv": "id,code\n1,b\n2,a\n"},
					table: csvTable("app", "rk", "id", "code"),
					keys:  []string{"a", "b"},
					want:  `update table app.rk: duplicate key value violates unique constraint "rk_code_key" (detail: Key (code)=({key}) already exists.) (constraint: rk_code_key): another row already holds the value of a unique key other than the match key: the row may be another declared row that holds the same value, a declared row whose value of the key the update changes too, as when declared rows swap their values or pass them on, which fails because the key is not DEFERRABLE, so PostgreSQL checks it for each row as the update writes it, or a row that another transaction wrote after the apply read the table: give each declared row a value of its own, change rows that swap or pass on their values in two applies, the first of which gives them values that no row holds, change or delete that row in an earlier apply (declare its new value, or remove it from the declaration and apply with --allow-delete), or run the apply again, if another transaction wrote it`,
				},
				{
					// ON DELETE SET NULL writes NULL into a column of another
					// table, which is NOT NULL.
					name:  "a NULL that ON DELETE SET NULL gives",
					files: map[string]string{"app/snp.csv": "id\n1\n"},
					table: csvTable("app", "snp", "id"),
					want:  `delete from table app.snp: null value in column "p" of relation "snc" violates not-null constraint (detail: Failing row contains (1, null).): the deletion wrote NULL into column "p" of table app.snc, which does not allow it, through an action of a foreign key that references a row to delete, ON DELETE SET NULL, or SET DEFAULT with a default that is NULL or missing, or through a trigger: change or remove the rows that reference the rows to delete first, or keep the rows to delete in the declaration`,
				},
				{
					// The row to update is declared: the update changes what
					// a partitioned table references.
					name:  "an update of a key that a partitioned table references",
					files: map[string]string{"app/rp.csv": "id,code\n1,b\n"},
					table: csvTable("app", "rp", "id", "code"),
					want: `update table app.rp: update or delete on table "rp" violates foreign key constraint "rpc_code_fkey" on table "rpc" ` +
						`(detail: Key (code)=(a) is still referenced from table "rpc".) (constraint: rpc_code_fkey): ` +
						`the update changes the values of a row that rows of table app.rpc still reference through foreign key "rpc_code_fkey": ` +
						"change or remove those rows first, or declare the row with the values that they reference",
				},
				{
					// The primary key of y.t has the name of the one of x.t:
					// it is not the match key.
					name:  "a value of a unique key of another table whose index has the name of the match key",
					files: map[string]string{"x/t.csv": "id\n1\n"},
					table: csvTable("x", "t", "id"),
					want: `delete from table x.t: duplicate key value violates unique constraint "t_pkey" (detail: Key (ref)=(1) already exists.) ` +
						"(constraint: t_pkey): the deletion wrote a value of a unique key that another row holds: ON DELETE SET NULL or SET DEFAULT of a foreign key " +
						"set a column of the key in a row that references a row to delete, or a trigger of the deletion wrote the row: " +
						"change the rows that reference the rows to delete first, or the default of the column, or keep the rows to delete in the declaration",
				},
				{
					// A generated column is computed from the declared values.
					name:  "a generated column of a unique key",
					files: map[string]string{"app/gc.csv": "id,code\n1,A\n2,a\n"},
					table: csvTable("app", "gc", "id", "code"),
					want:  `insert into table app.gc: duplicate key value violates unique constraint "gc_lc_key" (detail: Key (lc)=(a) already exists.) (constraint: gc_lc_key): another row already holds the value of a unique key other than the match key: the row may be another declared row, another row whose declared values give generated column "lc" the same value, or a row that another transaction wrote after the apply read the table: change the declared values that generated column "lc" is computed from, change or delete that row in an earlier apply (declare its new value, or remove it from the declaration and apply with --allow-delete), and then declare the new row, or run the apply again, if another transaction wrote it`,
				},
				{
					// A sequence behind the stored IDs gives one of them.
					name:  "a sequence behind the values of a unique key",
					files: map[string]string{"app/sq.csv": "code\na\nb\n"},
					table: csvTable("app", "sq", "code"),
					key:   []string{"code"},
					want:  `insert into table app.sq: duplicate key value violates unique constraint "sq_pkey" (detail: Key (id)=(1) already exists.) (constraint: sq_pkey): another row already holds the value of a unique key other than the match key: the row may be another declared row, a row that holds the value that the default of column "id", which the declaration does not name, gives: another row to insert, when the default gives every row the same value, or a stored row, when it takes the value from a sequence that is behind the values that the table holds, or a row that another transaction wrote after the apply read the table: declare column "id" with a value of its own in each row, or move the sequence beyond the values that the table holds, change or delete that row in an earlier apply (declare its new value, or remove it from the declaration and apply with --allow-delete), and then declare the new row, or run the apply again, if another transaction wrote it`,
				},
				{
					// SET DEFAULT into a column that is NOT NULL and has no
					// default writes NULL.
					name:  "a NULL that ON DELETE SET DEFAULT gives",
					files: map[string]string{"app/dfp.csv": "id\n1\n"},
					table: csvTable("app", "dfp", "id"),
					want:  `delete from table app.dfp: null value in column "p" of relation "dfc" violates not-null constraint (detail: Failing row contains (1, null).): the deletion wrote NULL into column "p" of table app.dfc, which does not allow it, through an action of a foreign key that references a row to delete, ON DELETE SET NULL, or SET DEFAULT with a default that is NULL or missing, or through a trigger: change or remove the rows that reference the rows to delete first, or keep the rows to delete in the declaration`,
				},
				{
					name:  "a NULL that ON DELETE SET NULL gives to a domain that is NOT NULL",
					files: map[string]string{"app/dnp.csv": "id\n1\n"},
					table: csvTable("app", "dnp", "id"),
					want:  `delete from table app.dnp: domain app.req_int does not allow null values: the deletion wrote NULL into a column of domain app.req_int, which does not allow it, through an action of a foreign key that references a row to delete, ON DELETE SET NULL, or SET DEFAULT with a default that is NULL or missing, or through a trigger: change or remove the rows that reference the rows to delete first, or keep the rows to delete in the declaration`,
				},
				{
					name:  "a NULL that ON UPDATE SET NULL gives",
					files: map[string]string{"app/unp.csv": "id,code\n1,b\n"},
					table: csvTable("app", "unp", "id", "code"),
					want:  `update table app.unp: null value in column "code" of relation "unc" violates not-null constraint (detail: Failing row contains (1, null).): the update wrote NULL into column "code" of table app.unc, which does not allow it, through an action of a foreign key that references a row to update, ON UPDATE SET NULL, or SET DEFAULT with a default that is NULL or missing, or through a trigger: change or remove the rows that reference the rows to update first, or declare those rows with the values that they reference`,
				},
				{
					// The insert of id 2 meets the value of row 1, which the
					// later update changes, through a generated column that
					// no change of the plan names.
					name:  "a generated column of a unique key that a later update changes",
					files: map[string]string{"app/gu.csv": "id,a\n1,2\n2,1\n"},
					table: csvTable("app", "gu", "id", "a"),
					want:  `insert into table app.gu: duplicate key value violates unique constraint "gu_g_key" (detail: Key (g)=(10) already exists.) (constraint: gu_g_key): another row already holds the value of a unique key other than the match key: the row may be one that this apply updates later, since an apply inserts before it updates, another declared row, another row whose declared values give generated column "g" the same value, or a row that another transaction wrote after the apply read the table: change the declared values that generated column "g" is computed from, change or delete that row in an earlier apply (declare its new value, or remove it from the declaration and apply with --allow-delete), and then declare the new row, or run the apply again, if another transaction wrote it`,
				},
				{
					// No column of app.dmp has the domain: the action of the
					// key wrote NULL into app.dmc, which PostgreSQL does not
					// name.
					name:  "a NULL that ON UPDATE SET NULL gives to a domain that is NOT NULL",
					files: map[string]string{"app/dmp.csv": "id,code\n1,b\n"},
					table: csvTable("app", "dmp", "id", "code"),
					want:  `update table app.dmp: domain app.req_text does not allow null values: an action of a foreign key that references a row to update, as ON UPDATE SET NULL, or a trigger, wrote NULL into a column of this domain in another table, or a column of table app.dmp has a domain over this domain, and a row that the update writes holds NULL in it: change or remove the rows that reference the rows to update first, or declare those rows with the values that they reference, or declare a value of the column in every row`,
				},
				{
					// The sequence of an identity column GENERATED ALWAYS is
					// behind the stored ID.
					name:  "an identity column GENERATED ALWAYS behind the values of a unique key",
					files: map[string]string{"app/ia.csv": "code\na\nb\n"},
					table: csvTable("app", "ia", "code"),
					key:   []string{"code"},
					want:  `insert into table app.ia: duplicate key value violates unique constraint "ia_pkey" (detail: Key (id)=(1) already exists.) (constraint: ia_pkey): another row already holds the value of a unique key other than the match key: the row may be another declared row, a stored row that holds the value that the sequence of identity column "id", which is GENERATED ALWAYS, gives, as it does when it is behind the values that the table holds, or a row that another transaction wrote after the apply read the table: move the sequence beyond the values that the table holds, change or delete that row in an earlier apply (declare its new value, or remove it from the declaration and apply with --allow-delete), and then declare the new row, or run the apply again, if another transaction wrote it`,
				},
				{
					// PostgreSQL 18 names the constraint NOT NULL in the error.
					name:  "undeclared column without a default",
					files: map[string]string{"app/nn.csv": "id,v\n1,a\n"},
					table: csvTable("app", "nn", "id", "v"),
					part:  `column "must" gets no value: declare the column, or give it a default`,
				},
				{
					// A domain names no column, and the advice finds it.
					name:  "undeclared column of a domain that is NOT NULL",
					files: map[string]string{"app/dom.csv": "id\n1\n"},
					table: csvTable("app", "dom", "id"),
					want:  `insert into table app.dom: domain app.note_text does not allow null values: column "note" of table app.dom has this domain, and a row that the insert writes holds NULL in it, or a trigger wrote NULL into a column of this domain in another table: declare the column with a value in every row, give it a value in on_insert of [tables."app.dom"] in {dir}kortopi.toml, or give it a default in the schema, or change the trigger`,
				},
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					dir := writeFiles(t, tt.files)
					s := db.applySession(t, db.Config, dir)
					req := request(t, s, tt.table, tt.key, cmp.Or(tt.mode, config.ModeSync))
					req.OnInsert = tt.onInsert
					_, err := applyAll(t.Context(), s, []plan.DiffRequest{req}, true)
					switch {
					case tt.part != "":
						wantError(t, err, tt.part)
						return
					case tt.want == "":
						if err != nil {
							t.Errorf("apply: %v", err)
						}
						return
					}
					want := strings.ReplaceAll(tt.want, "{dir}", dir+string(filepath.Separator))
					wants := []string{want}
					if len(tt.keys) > 0 {
						wants = nil
						for _, k := range tt.keys {
							wants = append(wants, strings.ReplaceAll(want, "{key}", k))
						}
					}
					if err == nil || !slices.Contains(wants, err.Error()) {
						t.Errorf("apply:\n%v\nwant one of\n%s", err, strings.Join(wants, "\n"))
					}
				})
			}
		})
	}
}

// A foreign key RESTRICT refuses a deletion, or an update of the values that
// it references, of a row that rows of another table still reference, with
// the advice that NO ACTION gets, on every version: PostgreSQL 18 reports the
// refusal of RESTRICT with SQLSTATE 23001 and words of its own, and the
// versions before it as NO ACTION, with 23503. Nothing is changed.
func TestApplyErrorsOfNoActionAndRestrict(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			for _, tt := range []struct {
				name string
				// schema creates the tables, with %s for the action of the key.
				schema string
				files  map[string]string
				table  declaration.Table
				advice string
			}{
				{
					name: "a row to delete",
					schema: `CREATE SCHEMA billing;
						CREATE TABLE billing.methods (code text PRIMARY KEY);
						INSERT INTO billing.methods VALUES ('card'), ('qr_test');
						CREATE TABLE billing.payments (id integer PRIMARY KEY, method text NOT NULL REFERENCES billing.methods ON DELETE %s);
						INSERT INTO billing.payments VALUES (1, 'qr_test');`,
					files: map[string]string{"billing/methods.csv": "code\ncard\n"},
					table: csvTable("billing", "methods", "code"),
					advice: "the row is still referenced by other rows: it is code=qr_test, the row to delete of table billing.methods, " +
						"or a row that the deletion deletes with it, through ON DELETE CASCADE or a trigger: " +
						"change or remove the rows that reference it first, or keep code=qr_test in the declaration",
				},
				{
					name: "an update of a referenced value",
					schema: `CREATE SCHEMA billing;
						CREATE TABLE billing.methods (id integer PRIMARY KEY, code text NOT NULL UNIQUE);
						INSERT INTO billing.methods VALUES (1, 'card'), (2, 'qr_test');
						CREATE TABLE billing.payments (id integer PRIMARY KEY, method text NOT NULL REFERENCES billing.methods (code) ON UPDATE %s);
						INSERT INTO billing.payments VALUES (1, 'qr_test');`,
					files: map[string]string{"billing/methods.csv": "id,code\n1,card\n2,qr\n"},
					table: csvTable("billing", "methods", "id", "code"),
					advice: `the update changes the values of a row that rows of table billing.payments still reference through foreign key "payments_method_fkey": ` +
						"change or remove those rows first, or declare the row with the values that they reference",
				},
			} {
				for _, action := range []string{"NO ACTION", "RESTRICT"} {
					t.Run(tt.name+", "+action, func(t *testing.T) {
						db := database(t, srv)
						db.Exec(t, fmt.Sprintf(tt.schema, action))
						before := dump(t, db, "billing.methods", "billing.payments")
						s := db.applySession(t, db.Config, writeFiles(t, tt.files))
						_, err := applyAll(t.Context(), s, []plan.DiffRequest{request(t, s, tt.table, nil, config.ModeSync)}, true)
						code := foreignKeyViolation
						if action == "RESTRICT" && srv.Major >= 18 {
							code = restrictViolation
						}
						var pgErr *pgconn.PgError
						if !errors.As(err, &pgErr) || pgErr.Code != code {
							t.Fatalf("apply: %v, want an error of SQLSTATE %s", err, code)
						}
						if want := "(constraint: payments_method_fkey): " + tt.advice; !strings.HasSuffix(err.Error(), want) {
							t.Errorf("apply:\n%v\nwant it to end with\n%s", err, want)
						}
						if got := dump(t, db, "billing.methods", "billing.payments"); !slices.Equal(got, before) {
							t.Errorf("rows after the failed apply = %v, want %v", got, before)
						}
					})
				}
			}
		})
	}
}

// A reference that a foreign key refuses gets advice from what the key and
// the declaration tell: a key MATCH FULL refuses a reference with NULL in a
// part of its columns, and a key to a column that the declaration of the
// referenced table leaves to the database, such as a generated ID, finds
// other values in each database.
func TestApplyErrorsOfAReference(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA app;
				CREATE TABLE app.room_type (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), code text NOT NULL UNIQUE);
				INSERT INTO app.room_type (code) VALUES ('twin');
				CREATE TABLE app.rate (code text PRIMARY KEY, room_type_id uuid REFERENCES app.room_type (id));
				INSERT INTO app.rate SELECT 'upd', id FROM app.room_type;
				CREATE TABLE app.prate (code text, region integer, room_type_id uuid REFERENCES app.room_type (id), PRIMARY KEY (code, region))
					PARTITION BY LIST (region);
				CREATE TABLE app.prate_1 PARTITION OF app.prate FOR VALUES IN (1);
				INSERT INTO app.prate SELECT 'p', 1, id FROM app.room_type;
				CREATE TABLE app.region (country text, code text, PRIMARY KEY (country, code));
				INSERT INTO app.region VALUES ('JP', 'kanto');
				CREATE TABLE app.city (id integer PRIMARY KEY, country text, region_code text,
					FOREIGN KEY (country, region_code) REFERENCES app.region (country, code) MATCH FULL);
				INSERT INTO app.city VALUES (2, 'JP', 'kanto');
			`)
			for _, tt := range []struct {
				name   string
				files  map[string]string
				tables []declaration.Table
				keys   [][]string
				want   string
			}{
				{
					name: "an ID of another database",
					files: map[string]string{
						"app/room_type.csv": "code\ntwin\n",
						"app/rate.csv":      "code,room_type_id\nstd,0b9d3c62-5b1e-4f1a-9a57-3c1f0e2d7a10\n",
					},
					tables: []declaration.Table{csvTable("app", "room_type", "code"), csvTable("app", "rate", "code", "room_type_id")},
					keys:   [][]string{{"code"}, nil},
					want: `insert into table app.rate: insert or update on table "rate" violates foreign key constraint "rate_room_type_id_fkey" ` +
						`(detail: Key (room_type_id)=(0b9d3c62-5b1e-4f1a-9a57-3c1f0e2d7a10) is not present in table "room_type".) (constraint: rate_room_type_id_fkey): ` +
						`a row refers to a row that does not exist: table app.room_type, which foreign key "rate_room_type_id_fkey" references, is declared, ` +
						`but not its column "id", which the key references, so the declaration does not decide the values that a reference finds, ` +
						"and they can differ between databases: declare the referenced row too, if it is missing, declare column \"id\" for table app.room_type, " +
						"with the values that the references hold, make the key reference the match key of table app.room_type, which the declaration holds, " +
						"or correct the reference",
				},
				{
					name: "an ID of another database, in an update",
					files: map[string]string{
						"app/room_type.csv": "code\ntwin\n",
						"app/rate.csv":      "code,room_type_id\nupd,0b9d3c62-5b1e-4f1a-9a57-3c1f0e2d7a10\n",
					},
					tables: []declaration.Table{csvTable("app", "room_type", "code"), csvTable("app", "rate", "code", "room_type_id")},
					keys:   [][]string{{"code"}, nil},
					want: `update table app.rate: insert or update on table "rate" violates foreign key constraint "rate_room_type_id_fkey" ` +
						`(detail: Key (room_type_id)=(0b9d3c62-5b1e-4f1a-9a57-3c1f0e2d7a10) is not present in table "room_type".) (constraint: rate_room_type_id_fkey): ` +
						`a row refers to a row that does not exist: table app.room_type, which foreign key "rate_room_type_id_fkey" references, is declared, ` +
						`but not its column "id", which the key references, so the declaration does not decide the values that a reference finds, ` +
						"and they can differ between databases: declare the referenced row too, if it is missing, declare column \"id\" for table app.room_type, " +
						"with the values that the references hold, make the key reference the match key of table app.room_type, which the declaration holds, " +
						"or correct the reference",
				},
				{
					// PostgreSQL names the partition, which is a table of the
					// declared partitioned table.
					name:   "an update of a partitioned table that refers to a row that does not exist",
					files:  map[string]string{"app/prate.csv": "code,region,room_type_id\np,1,0b9d3c62-5b1e-4f1a-9a57-3c1f0e2d7a10\n"},
					tables: []declaration.Table{csvTable("app", "prate", "code", "region", "room_type_id")},
					keys:   [][]string{nil},
					want: `update table app.prate: insert or update on table "prate_1" violates foreign key constraint "prate_room_type_id_fkey" ` +
						`(detail: Key (room_type_id)=(0b9d3c62-5b1e-4f1a-9a57-3c1f0e2d7a10) is not present in table "room_type".) (constraint: prate_room_type_id_fkey): ` +
						"a row refers to a row that does not exist: declare the referenced row too, or correct the reference",
				},
				{
					// The referenced table is not declared: the referenced row
					// may be missing.
					name:   "a referenced table that is not declared",
					files:  map[string]string{"app/rate.csv": "code,room_type_id\nstd,0b9d3c62-5b1e-4f1a-9a57-3c1f0e2d7a10\n"},
					tables: []declaration.Table{csvTable("app", "rate", "code", "room_type_id")},
					keys:   [][]string{nil},
					want: `insert into table app.rate: insert or update on table "rate" violates foreign key constraint "rate_room_type_id_fkey" ` +
						`(detail: Key (room_type_id)=(0b9d3c62-5b1e-4f1a-9a57-3c1f0e2d7a10) is not present in table "room_type".) (constraint: rate_room_type_id_fkey): ` +
						"a row refers to a row that does not exist: declare the referenced row too, or correct the reference",
				},
				{
					name:   "a key MATCH FULL with NULL in a part of its columns",
					files:  map[string]string{"app/city.csv": "id,country,region_code\n1,JP,\n"},
					tables: []declaration.Table{csvTable("app", "city", "id", "country", "region_code")},
					keys:   [][]string{nil},
					want: `insert into table app.city: insert or update on table "city" violates foreign key constraint "city_country_region_code_fkey" ` +
						"(detail: MATCH FULL does not allow mixing of null and nonnull key values.) (constraint: city_country_region_code_fkey): " +
						`a row refers to a row that does not exist, or holds NULL in some of the columns of foreign key "city_country_region_code_fkey" but not in all of them, ` +
						"which MATCH FULL does not allow: declare the referenced row too, correct the reference, " +
						"or give the row a value in every column of the key, or NULL in each",
				},
				{
					name:   "a key MATCH FULL with NULL in a part of its columns, in an update",
					files:  map[string]string{"app/city.csv": "id,country,region_code\n2,JP,\n"},
					tables: []declaration.Table{csvTable("app", "city", "id", "country", "region_code")},
					keys:   [][]string{nil},
					want: `update table app.city: insert or update on table "city" violates foreign key constraint "city_country_region_code_fkey" ` +
						"(detail: MATCH FULL does not allow mixing of null and nonnull key values.) (constraint: city_country_region_code_fkey): " +
						`a row refers to a row that does not exist, or holds NULL in some of the columns of foreign key "city_country_region_code_fkey" but not in all of them, ` +
						"which MATCH FULL does not allow: declare the referenced row too, correct the reference, " +
						"or give the row a value in every column of the key, or NULL in each",
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					s := db.applySession(t, db.Config, writeFiles(t, tt.files))
					reqs := make([]plan.DiffRequest, len(tt.tables))
					for i, table := range tt.tables {
						reqs[i] = request(t, s, table, tt.keys[i], config.ModeUpsert)
					}
					_, err := applyAll(t.Context(), s, reqs, false)
					if err == nil || err.Error() != tt.want {
						t.Errorf("apply:\n%v\nwant\n%s", err, tt.want)
					}
				})
			}
		})
	}
}

// The warnings that the server sends are notes: a warning of a write at once,
// and one of the commit once the commit was made. A deferred constraint
// trigger that warns at the commit with the words of the warning of a wait
// for a synchronous standby gets no advice: the advice goes by the function
// of PostgreSQL that sent the warning (TestApplyCommitWhoseStandbyWaitEnds).
func TestApplyNotesTheWarningsOfTheServer(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `CREATE SCHEMA app;
				CREATE TABLE app.t (id integer PRIMARY KEY, v text);
				CREATE FUNCTION app.warn() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					RAISE WARNING 'row % written', NEW.id USING DETAIL = E'two\nlines';
					RETURN NEW;
				END$$;
				CREATE TRIGGER warn BEFORE INSERT ON app.t FOR EACH ROW EXECUTE FUNCTION app.warn();
				CREATE FUNCTION app.at_commit() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					RAISE WARNING 'canceling wait for synchronous replication due to user request'
						USING DETAIL = 'The transaction has already committed locally, but might not have been replicated to the standby.';
					RETURN NULL;
				END$$;
				CREATE CONSTRAINT TRIGGER at_commit AFTER INSERT ON app.t DEFERRABLE INITIALLY DEFERRED
					FOR EACH ROW EXECUTE FUNCTION app.at_commit();`)
			dir := writeFiles(t, map[string]string{"app/t.csv": "id,v\n1,a\n"})
			var notes strings.Builder
			s, err := ConnectConfig(runContext(t), db.Config, Options{Dir: dir, Apply: true, Notes: &notes})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close(context.Background()) })
			req := request(t, s, csvTable("app", "t", "id", "v"), nil, config.ModeSync)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Insert(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if want := "note: the server warned: row 1 written (detail: two lines)\n"; notes.String() != want {
				t.Errorf("notes of the insert =\n%s\nwant\n%s", notes.String(), want)
			}
			notes.Reset()
			if err := s.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			want := "note: the commit was made, and the server warned during it: canceling wait for synchronous replication due to user request " +
				"(detail: The transaction has already committed locally, but might not have been replicated to the standby.)\n"
			if notes.String() != want {
				t.Errorf("notes of the commit =\n%s\nwant\n%s", notes.String(), want)
			}
		})
	}
}

// A commit waits for a synchronous standby that synchronous_standby_names
// names, here one that does not exist, after it made the commit on the
// server. When another session cancels the wait, the server warns and
// answers the commit: the apply has committed, and the note says that the
// standby may lack the changes. When another session ends the session, as
// a fast shutdown of the server does too, the server warns and closes the
// connection: the error is that of a commit whose outcome is not known, and
// adds what the warning says, how to learn the outcome on that server, by
// the process ID of the session and the ID of its transaction, and what a
// plan does not show (ADR-0069). The setting is one of the whole server, so
// the test starts a server of its own for each version.
func TestApplyCommitWhoseStandbyWaitEnds(t *testing.T) {
	for _, base := range eachServer(t) {
		t.Run(base.Name, func(t *testing.T) {
			t.Parallel()
			srv := base.Start(t, "-c", "synchronous_standby_names=nobody")
			detail := "(detail: The transaction has already committed locally, but might not have been replicated to the standby.)"
			for _, tt := range []struct {
				name, end string
				// notes and wantErr are what the apply says: wantErr is
				// empty for a commit that was made, and its verbs are the
				// process ID of the session and the ID of its transaction.
				notes, wantErr string
			}{
				{
					name: "a cancel", end: "pg_cancel_backend",
					notes: "note: the commit was made, and the server warned during it: canceling wait for synchronous replication due to user request " + detail + ": " +
						"the changes may not be on a synchronous standby yet: " +
						"check the standbys that synchronous_standby_names names, as pg_stat_replication shows them, before you rely on the changes there\n",
				},
				{
					name: "an end of the session", end: "pg_terminate_backend",
					notes: "note: the server warned: canceling the wait for synchronous replication and terminating connection due to administrator command " + detail + "\n",
					wantErr: "commit the apply: the commit got no answer from the database, so it is not known whether the changes were made, " +
						"although the server warned during the commit that the transaction had committed on it, as it does when its wait for a synchronous standby ends early: " +
						"run kortopi plan to see whether the changes are on that server once the session of the apply has ended its commit there, as a plan does not see the changes before: " +
						"the session is pid %d in pg_stat_activity, and SELECT pg_xact_status('%s') on that server tells what became of its transaction: committed, aborted, or in progress, " +
						"unless the server has restarted or failed over since: the pid and the ID can then name another session and another transaction, and only a plan tells; " +
						"and check the standbys that synchronous_standby_names names, " +
						"as pg_stat_replication on that server shows them, since a plan does not show what a standby holds (cause: conn closed)",
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db := newDatabase(t, srv)
					db.Exec(t, `CREATE SCHEMA m;
						CREATE TABLE m.status (code text PRIMARY KEY, label text NOT NULL);
						INSERT INTO m.status VALUES ('paid', 'Paid')`)
					dir := writeFiles(t, map[string]string{"m/status.csv": "code,label\npaid,Paid in full\n"})
					// The session asks for the wait, which the servers of the
					// tests leave off.
					cfg := db.Config.Copy()
					cfg.RuntimeParams["synchronous_commit"] = "on"
					var notes strings.Builder
					s, err := ConnectConfig(runContext(t), cfg, Options{Dir: dir, Apply: true, Notes: &notes})
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = s.Close(context.Background()) })
					req := request(t, s, csvTable("m", "status", "code", "label"), nil, config.ModeSync)
					if _, err := s.Diff(t.Context(), req); err != nil {
						t.Fatal(err)
					}
					if _, err := s.Update(t.Context(), req); err != nil {
						t.Fatal(err)
					}
					if err := s.PrepareCommit(t.Context()); err != nil {
						t.Fatal(err)
					}
					committed := make(chan error, 1)
					go func() { committed <- s.Commit(context.Background()) }()
					pid := waitForBackend(t, db, "wait_event = 'SyncRep'")
					xid := db.Query(t, fmt.Sprintf("SELECT backend_xid FROM pg_stat_activity WHERE pid = %d", pid))[0][0]
					db.Exec(t, fmt.Sprintf("SELECT %s(%d)", tt.end, pid))
					select {
					case err = <-committed:
					case <-time.After(time.Minute):
						t.Fatal("the commit did not end")
					}
					wantErr := tt.wantErr
					if wantErr != "" {
						wantErr = fmt.Sprintf(wantErr, pid, xid)
					}
					if wantErr == "" && err != nil || wantErr != "" && (err == nil || err.Error() != wantErr || !errors.Is(err, apply.ErrUnknownOutcome)) {
						t.Errorf("commit = %v\nwant %s", err, cmp.Or(wantErr, "nil"))
					}
					if notes.String() != tt.notes {
						t.Errorf("notes =\n%s\nwant\n%s", notes.String(), tt.notes)
					}
					// The server made the commit either way.
					if got := db.Query(t, "SELECT label FROM m.status"); len(got) != 1 || got[0][0] != "Paid in full" {
						t.Errorf("rows after the commit: %v, want the declared label", got)
					}
				})
			}
		})
	}
}

// A session that the server ends during the commit gets no answer to
// COMMIT, only the FATAL error of the end, so Commit reports that the
// outcome is not known, and names the session and the transaction, with no
// question to the server. Here the outcome is in fact "not committed": the
// server ended the session while a deferred trigger waited for a lock, before
// it made the commit. So it is for a commit sent on a connection that the
// server had ended after the read of the identity, which kortopi cannot tell
// from one that the server ended during the commit. A session that the
// server ended before the read of the identity fails on that read, which is
// a step before the commit, and the commit does not start (ADR-0069).
func TestCommitWithoutAnAnswer(t *testing.T) {
	unknown := "commit the apply: the commit got no answer from the database, so it is not known whether the changes were made: " +
		"run kortopi plan to see the state of the database once the session of the apply has ended its commit on the server, as a plan does not see the changes before: " +
		"the session is pid %d in pg_stat_activity, and SELECT pg_xact_status('%s') on that server tells what became of its transaction: committed, aborted, or in progress, " +
		"unless the server has restarted or failed over since: the pid and the ID can then name another session and another transaction, and only a plan tells (cause: "
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, end := range []string{"during the commit", "after the read", "before the read"} {
				t.Run(end, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, `CREATE SCHEMA app; CREATE TABLE app.t (id integer PRIMARY KEY);
						CREATE FUNCTION app.at_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_advisory_xact_lock(4242); RETURN NULL; END $$;
						CREATE CONSTRAINT TRIGGER at_commit AFTER INSERT ON app.t DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION app.at_commit();`)
					dir := writeFiles(t, map[string]string{"app/t.csv": "id\n1\n"})
					s, err := ConnectConfig(t.Context(), db.Config, Options{Dir: dir, Apply: true})
					if err != nil {
						t.Fatal(err)
					}
					// The connection is broken, so closing it reports nothing useful.
					defer func() { _ = s.Close(context.Background()) }()
					req := request(t, s, csvTable("app", "t", "id"), nil, config.ModeSync)
					if _, err := s.Diff(t.Context(), req); err != nil {
						t.Fatal(err)
					}
					if _, err := s.Insert(t.Context(), req); err != nil {
						t.Fatal(err)
					}
					var pid int32
					if err := s.tx.QueryRow(t.Context(), "SELECT pg_catalog.pg_backend_pid()").Scan(&pid); err != nil {
						t.Fatal(err)
					}
					// terminate ends the session, and waits until the backend
					// has gone, so that the session meets a closed connection
					// every time.
					terminate := func() {
						t.Helper()
						if got := db.Query(t, fmt.Sprintf("SELECT pg_terminate_backend(%d, 30000)", pid)); fmt.Sprint(got) != "[[t]]" {
							t.Fatalf("pg_terminate_backend = %v", got)
						}
					}
					if end == "before the read" {
						terminate()
						err := s.PrepareCommit(t.Context())
						if err == nil || errors.Is(err, apply.ErrUnknownOutcome) || s.commitSent || s.guard.committing.Load() {
							t.Errorf("PrepareCommit = %v, sent %v, want the error of the read, and no commit started", err, s.commitSent)
						}
						wantError(t, err, "commit the apply: read the ID of the transaction before the commit: ")
						if got := dump(t, db, "app.t"); len(got) != 0 {
							t.Errorf("rows after the read: %v, want none", got)
						}
						return
					}
					if err := s.PrepareCommit(t.Context()); err != nil {
						t.Fatal(err)
					}
					xid := s.commitID.xid
					if s.commitID.pid != pid || xid == "" {
						t.Fatalf("PrepareCommit read pid %d and transaction %q, want pid %d and an ID", s.commitID.pid, xid, pid)
					}
					answered := false
					ctx := dialect.WithCommitAnswered(t.Context(), func() { answered = true })
					var lock pgx.Tx
					if end == "after the read" {
						terminate()
						err = s.Commit(ctx)
					} else {
						lock = holder(t, db, "SELECT pg_advisory_xact_lock(4242)")
						committed := make(chan error, 1)
						go func() { committed <- s.Commit(ctx) }()
						waitForBackend(t, db, fmt.Sprintf("pid = %d AND wait_event = 'advisory'", pid))
						db.Exec(t, fmt.Sprintf("SELECT pg_terminate_backend(%d)", pid))
						select {
						case err = <-committed:
						case <-time.After(time.Minute):
							t.Fatal("the commit did not end")
						}
					}
					// A connection that the server closed before the commit
					// gives the error of the end of the session, or the error
					// of the socket, by what the session reads first.
					want := fmt.Sprintf(unknown, pid, xid)
					if err == nil || !strings.HasPrefix(err.Error(), want) || !errors.Is(err, apply.ErrUnknownOutcome) {
						t.Errorf("Commit =\n%v\nwant\n%s...)", err, want)
					}
					if end == "during the commit" && err != nil && err.Error() != want+"FATAL: terminating connection due to administrator command (SQLSTATE 57P01))" {
						t.Errorf("Commit during the commit =\n%v\nwant the cause FATAL", err)
					}
					if answered || !s.commitSent {
						t.Errorf("Commit answered %v, sent %v, want a commit sent, and no answer", answered, s.commitSent)
					}
					if lock != nil {
						if err := lock.Rollback(t.Context()); err != nil {
							t.Fatal(err)
						}
					}
					if got := dump(t, db, "app.t"); len(got) != 0 {
						t.Errorf("rows after the broken commit: %v, want none", got)
					}
					if got := db.Query(t, fmt.Sprintf("SELECT pg_xact_status('%s')", xid)); got[0][0] != "aborted" {
						t.Errorf("pg_xact_status of the transaction = %v, want aborted", got)
					}
				})
			}
		})
	}
}

// A role that lacks EXECUTE on a function of the read of the identity of the
// commit still commits: the read fails in a savepoint, which keeps the
// transaction. A second read, in a savepoint too, gets the transaction and
// the session without the run of the server, and the commit goes on with
// them, or without them when that read fails too (ADR-0069). The privileges
// of the functions of pg_catalog are those of each database.
func TestCommitWhoseIdentityCannotBeRead(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				revoked string
				// named is true when the session reads the transaction and
				// the session all the same.
				named bool
			}{
				{revoked: "pg_stat_get_archiver()", named: true},
				{revoked: "pg_current_xact_id_if_assigned()"},
			} {
				t.Run(tt.revoked, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, `CREATE SCHEMA app; CREATE TABLE app.t (id integer PRIMARY KEY);
						REVOKE EXECUTE ON FUNCTION pg_catalog.`+tt.revoked+` FROM PUBLIC`)
					cfg := db.Role(t, "applier")
					db.Exec(t, `GRANT USAGE ON SCHEMA app TO `+quoteIdent(cfg.User)+`; GRANT SELECT, INSERT, UPDATE, DELETE ON app.t TO `+quoteIdent(cfg.User))
					dir := writeFiles(t, map[string]string{"app/t.csv": "id\n1\n"})
					s, err := ConnectConfig(runContext(t), cfg, Options{Dir: dir, Apply: true})
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = s.Close(context.Background()) })
					req := request(t, s, csvTable("app", "t", "id"), nil, config.ModeSync)
					if _, err := s.Diff(t.Context(), req); err != nil {
						t.Fatal(err)
					}
					if _, err := s.Insert(t.Context(), req); err != nil {
						t.Fatal(err)
					}
					var pid int32
					if err := s.tx.QueryRow(t.Context(), "SELECT pg_catalog.pg_backend_pid()").Scan(&pid); err != nil {
						t.Fatal(err)
					}
					if err := s.PrepareCommit(t.Context()); err != nil {
						t.Fatal(err)
					}
					id := s.commitID
					if tt.named && (id.xid == "" || id.pid != pid || id.knowsServer()) || !tt.named && id != (commitIdentity{}) {
						t.Errorf("PrepareCommit read %+v, want the transaction and pid %d alone %v", id, pid, tt.named)
					}
					if err := s.Commit(t.Context()); err != nil {
						t.Fatal(err)
					}
					if got := dump(t, db, "app.t"); len(got) != 1 {
						t.Errorf("rows after the commit: %v, want the declared row", got)
					}
				})
			}
		})
	}
}
