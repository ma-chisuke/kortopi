//go:build integration

package postgres

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/plan"
	"github.com/ma-chisuke/kortopi/internal/script"
)

// Before it deletes, an apply follows the foreign keys again, after its
// inserts and updates: a row that it wrote and that a deletion would change
// is a declared row in the way, which stops it. A plan reports such a
// declared row too, so here the deletions come without the plan, as from a
// declaration that a plan did not check. A row that it moved away from a
// row to delete is fine.
func TestApplyEffectAgainAfterTheWrites(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA f;
				CREATE TABLE f.room_types (code text PRIMARY KEY);
				CREATE TABLE f.rooms (id integer PRIMARY KEY, room_type text REFERENCES f.room_types ON DELETE SET NULL);
				INSERT INTO f.room_types VALUES ('old'), ('twin');
				INSERT INTO f.rooms VALUES (1, 'twin');
			`)
			before := dump(t, db, "f.room_types", "f.rooms")
			// A new room refers to the room type that the apply deletes.
			dir := writeFiles(t, map[string]string{
				"f/room_types.csv": "code\ntwin\n",
				"f/rooms.csv":      "id,room_type\n1,twin\n2,old\n",
			})
			s := db.applySession(t, db.Config, dir)
			reqs := []plan.DiffRequest{
				request(t, s, csvTable("f", "room_types", "code"), nil, config.ModeSync),
				request(t, s, csvTable("f", "rooms", "id", "room_type"), nil, config.ModeUpsert),
			}
			_, err := applyAll(t.Context(), s, reqs, true)
			want := "after the inserts and updates, 1 foreign keys reach declared rows: [{Table:f.rooms Columns:[room_type] Constraint:rooms_room_type_fkey"
			if err == nil || !strings.HasPrefix(err.Error(), want) {
				t.Errorf("apply: %v\nwant %s", err, want)
			}
			if err := s.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := dump(t, db, "f.room_types", "f.rooms"); !slices.Equal(got, before) {
				t.Errorf("rows: %v, want %v", got, before)
			}

			// A room moves from the room type to delete to a new one.
			db.Exec(t, `UPDATE f.rooms SET room_type = 'old' WHERE id = 1`)
			dir = writeFiles(t, map[string]string{
				"f/room_types.csv": "code\nnew\ntwin\n",
				"f/rooms.csv":      "id,room_type\n1,new\n",
			})
			s = db.applySession(t, db.Config, dir)
			reqs = []plan.DiffRequest{
				request(t, s, csvTable("f", "room_types", "code"), nil, config.ModeSync),
				request(t, s, csvTable("f", "rooms", "id", "room_type"), nil, config.ModeUpsert),
			}
			if _, err := applyAll(t.Context(), s, reqs, true); err != nil {
				t.Fatalf("apply: %v", err)
			}
			if got := dump(t, db, "f.room_types", "f.rooms"); !slices.Equal(got, []string{
				"f.room_types (new)", "f.room_types (twin)", "f.rooms (1,new)",
			}) {
				t.Errorf("rows: %v", got)
			}
		})
	}
}

// A foreign key whose referenced columns the role may not read is not
// known, also when the role may read the declared columns, and so is a
// referencing table of which the role may read only some columns, since the
// walk reads the identities of its rows, and a referencing table with
// row-level security, each with its reason.
func TestEffectsOfColumnsThatTheRoleMayNotRead(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA cg;
				CREATE TABLE cg.types (id integer PRIMARY KEY, code text NOT NULL UNIQUE);
				CREATE TABLE cg.items (id integer PRIMARY KEY, type_id integer REFERENCES cg.types);
				CREATE TABLE cg.notes (id integer PRIMARY KEY, type_code text REFERENCES cg.types (code), body text);
				CREATE TABLE cg.guarded (id integer PRIMARY KEY, type_code text REFERENCES cg.types (code) ON DELETE CASCADE);
				ALTER TABLE cg.guarded ENABLE ROW LEVEL SECURITY;
				CREATE POLICY guarded_all ON cg.guarded USING (true);
				INSERT INTO cg.types VALUES (1, 'a'), (2, 'b');
				INSERT INTO cg.items VALUES (1, 2);
				INSERT INTO cg.notes VALUES (1, 'b', 'x');
				INSERT INTO cg.guarded VALUES (1, 'b');
			`)
			reader := db.Role(t, "reader")
			role := quoteIdent(reader.User)
			db.Exec(t, `GRANT USAGE ON SCHEMA cg TO `+role+`; GRANT SELECT (code) ON cg.types TO `+role+`;
				GRANT SELECT ON cg.items, cg.guarded TO `+role+`; GRANT SELECT (id, type_code) ON cg.notes TO `+role)
			s := db.sessionWith(t, reader, writeFiles(t, map[string]string{"cg/types.csv": "code\na\n"}))
			steps, _ := effectOf(t, s, []plan.DiffRequest{{Table: csvTable("cg", "types", "code"), Key: []string{"code"}, Deletes: true}})
			checkLines(t, "steps", steps, []string{
				"cg.types 1 CASCADE cg.guarded.guarded_type_code_fkey(type_code) -> cg.types: row security",
				"cg.types 1 NO ACTION cg.items.items_type_id_fkey(type_id) -> cg.types: referenced unreadable",
				"cg.types 1 NO ACTION cg.notes.notes_type_code_fkey(type_code) -> cg.types: no select",
			})
		})
	}
}

// A foreign key between columns of two collations, and a foreign key that
// points directly at a partition, are counted.
func TestReferencesAcrossCollationsAndPartitions(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA x;
				CREATE TABLE x.codes (code text COLLATE "C" PRIMARY KEY);
				CREATE TABLE x.uses (id integer PRIMARY KEY, code text COLLATE "POSIX" REFERENCES x.codes);
				INSERT INTO x.codes VALUES ('a'), ('b');
				INSERT INTO x.uses VALUES (1, 'b');
				CREATE TABLE x.zones (country text, code text, PRIMARY KEY (country, code)) PARTITION BY LIST (country);
				CREATE TABLE x.zones_jp PARTITION OF x.zones FOR VALUES IN ('jp');
				CREATE TABLE x.offices (id integer PRIMARY KEY, country text, zone text,
					FOREIGN KEY (country, zone) REFERENCES x.zones_jp (country, code));
				INSERT INTO x.zones VALUES ('jp', 'a'), ('jp', 'b');
				INSERT INTO x.offices VALUES (1, 'jp', 'b');
			`)
			s := db.session(t, writeFiles(t, map[string]string{"x/codes.csv": "code\na\n", "x/zones.csv": "country,code\njp,a\n"}))
			steps, _ := effectOf(t, s, []plan.DiffRequest{
				{Table: csvTable("x", "codes", "code"), Key: []string{"code"}, Deletes: true},
				{Table: csvTable("x", "zones", "country", "code"), Key: []string{"country", "code"}, Deletes: true},
			})
			checkLines(t, "steps", steps, []string{
				"x.codes 1 NO ACTION x.uses.uses_code_fkey(code) -> x.codes: 1",
				"x.zones 1 NO ACTION x.offices.offices_country_zone_fkey(country,zone) -> x.zones_jp: 1",
			})
		})
	}
}

// SET CONSTRAINTS acts on every constraint of a name in a schema, so Defer
// refuses a foreign key whose name a constraint of another table that is not
// deferrable shares.
func TestDeferWithAConstraintOfTheSameName(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA app;
				CREATE TABLE app.x (id integer PRIMARY KEY, y_id integer);
				CREATE TABLE app.y (id integer PRIMARY KEY, x_id integer);
				ALTER TABLE app.x ADD CONSTRAINT link FOREIGN KEY (y_id) REFERENCES app.y DEFERRABLE;
				ALTER TABLE app.y ADD CONSTRAINT y_x FOREIGN KEY (x_id) REFERENCES app.x DEFERRABLE;
				CREATE TABLE app.k (id integer PRIMARY KEY);
				CREATE TABLE app.other (id integer);
				ALTER TABLE app.other ADD CONSTRAINT link FOREIGN KEY (id) REFERENCES app.k;
			`)
			// PostgreSQL itself refuses.
			conn, err := ConnectConfig(t.Context(), db.Config, Options{Dir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := conn.tx.Exec(t.Context(), `SET CONSTRAINTS "app"."link" DEFERRED`); err == nil ||
				!strings.Contains(err.Error(), `constraint "link" is not deferrable`) {
				t.Errorf("SET CONSTRAINTS: %v", err)
			}
			_ = conn.Close(context.Background())

			s := db.applySession(t, db.Config, t.TempDir())
			x := declaration.TableName{Schema: "app", Name: "x"}
			y := declaration.TableName{Schema: "app", Name: "y"}
			err = s.Defer(t.Context(), []apply.ForeignKey{
				{Name: "y_x", Table: y, References: x, Deferrable: true},
				{Name: "link", Table: x, References: y, Deferrable: true},
			})
			want := `foreign key "link" of table app.x cannot be deferred: table app.other has a constraint of the same name in schema "app" ` +
				`that is not DEFERRABLE, and SET CONSTRAINTS names a constraint by its schema and name only: rename one of the two constraints`
			if err == nil || err.Error() != want {
				t.Errorf("Defer: %v\nwant %s", err, want)
			}
			if err := s.Defer(t.Context(), []apply.ForeignKey{{Name: "y_x", Table: y, References: x, Deferrable: true}}); err != nil {
				t.Errorf("Defer of a name of its own: %v", err)
			}
			// The statement of a script checks the names in the same way.
			p := db.session(t, t.TempDir())
			err = p.WriteStatements(t.Context(), &strings.Builder{}, script.Step{Kind: script.Defer, Keys: []apply.ForeignKey{
				{Name: "y_x", Table: y, References: x, Deferrable: true},
				{Name: "link", Table: x, References: y, Deferrable: true},
			}})
			if err == nil || err.Error() != want {
				t.Errorf("WriteStatements of Defer: %v\nwant %s", err, want)
			}
		})
	}
}

// On a partitioned table, a row with a declared key that another
// transaction adds names the index of the partition, which is the key too.
func TestApplyConcurrentInsertIntoAPartition(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA app;
				CREATE TABLE app.pz (country text, zip text, PRIMARY KEY (country, zip)) PARTITION BY LIST (country);
				CREATE TABLE app.pz_jp PARTITION OF app.pz FOR VALUES IN ('jp');
			`)
			s := db.applySession(t, db.Config, writeFiles(t, map[string]string{"app/pz.csv": "country,zip\njp,100\n"}))
			req := request(t, s, csvTable("app", "pz", "country", "zip"), nil, config.ModeSync)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			db.Exec(t, `INSERT INTO app.pz VALUES ('jp', '100')`)
			_, err := s.Insert(t.Context(), req)
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("Insert: %v, want ErrConflict", err)
			}
			want := `insert into table app.pz: duplicate key value violates unique constraint "pz_jp_pkey" (detail: Key (country, zip)=(jp, 100) already exists.) ` +
				"(constraint: pz_jp_pkey): another transaction inserted a row with the key of a row to insert after the apply read table app.pz, " +
				"or a trigger of the insert changed the key of a row to insert to the key of a row that the table holds, so nothing was written: " +
				"run the apply again, and if it fails again, check the triggers of table app.pz"
			if err.Error() != want {
				t.Errorf("Insert:\n%v\nwant\n%s", err, want)
			}
		})
	}
}

// An apply refuses a session whose session_replication_role is not origin;
// a plan is not affected.
func TestApplyNeedsTheOriginReplicationRole(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `CREATE SCHEMA app; CREATE TABLE app.t (id integer PRIMARY KEY);`)
			cfg := db.Config.Copy()
			cfg.RuntimeParams["session_replication_role"] = "replica"
			dir := writeFiles(t, map[string]string{"app/t.csv": "id\n1\n"})
			_, err := ConnectConfig(t.Context(), cfg, Options{Dir: dir, Apply: true})
			want := `an apply needs session_replication_role = origin, but the session has "replica": ` +
				`the triggers of foreign keys do not fire then, and the apply could commit rows that break them: ` +
				`apply in a session that leaves session_replication_role at origin`
			if err == nil || err.Error() != want {
				t.Errorf("ConnectConfig: %v\nwant %s", err, want)
			}
			s := db.sessionWith(t, cfg, dir)
			checkDiff(t, s, plan.DiffRequest{Table: csvTable("app", "t", "id"), Key: []string{"id"}}, `+ "1" |`)
		})
	}
}

// The errors of what a session needs say "an apply" in an apply.
func TestApplyNeedsMessages(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `CREATE SCHEMA app; CREATE TABLE app.t (id integer PRIMARY KEY);`)
			dir := writeFiles(t, map[string]string{"app/t.csv": "id\n1\n"})
			req := plan.DiffRequest{Table: csvTable("app", "t", "id"), Key: []string{"id"}}

			outsider := db.Role(t, "outsider")
			s := db.applySession(t, outsider, dir)
			err := diffError(t, s, req)
			wantError(t, err, `an apply needs USAGE on schema "app" and SELECT on table app.t`)
			// The next apply waits for the lock that this one holds.
			if err := s.Close(t.Context()); err != nil {
				t.Fatal(err)
			}

			readOnly := db.Config.Copy()
			readOnly.RuntimeParams["default_transaction_read_only"] = "on"
			s = db.applySession(t, readOnly, dir)
			err = diffError(t, s, req)
			if !errors.Is(err, ErrTemporaryTables) {
				t.Errorf("Diff: %v, want ErrTemporaryTables", err)
			}
			wantError(t, err, "because the transaction is read-only: an apply needs a session that can write, on the primary, "+
				"with the TEMPORARY privilege on the database")
		})
	}
}
