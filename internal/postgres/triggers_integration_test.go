//go:build integration

package postgres

import (
	"context"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// triggersSchema has the declared tables t.plans, which the plan inserts
// into, updates, and deletes from, and the partitioned t.events, which it
// inserts into and updates, with a trigger of each kind: row and statement
// triggers, triggers UPDATE OF a column that an update changes, of a
// compared column that it leaves as it is, of a column that the
// declaration does not name, and of a generated column that reads a changed
// one, a trigger with a condition, a disabled trigger, one that fires only
// in a session of replica, one that fires always, a constraint trigger, a
// trigger of TRUNCATE, and the triggers of a partitioned table and of its
// partitions. The foreign keys that reference t.plans have each action ON
// DELETE, with and without referencing rows, at two levels, and ON UPDATE
// CASCADE on a column that an update changes, into a table partitioned by
// that column, and on one that it leaves as it is. Referencing tables have
// rules. The event triggers of the database fire on each event, with and
// without tags.
const triggersSchema = `
CREATE SCHEMA t;
CREATE TABLE t.log (what text);
CREATE FUNCTION t.noop() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;
CREATE FUNCTION t.keep() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
CREATE FUNCTION t.ev() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN END $$;

CREATE TABLE t.plans (id int PRIMARY KEY, name text NOT NULL UNIQUE, price int UNIQUE, note text,
	label text GENERATED ALWAYS AS (upper(name)) STORED);
INSERT INTO t.plans (id, name, price) VALUES (1, 'one', 10), (2, 'two', 20), (3, 'three', 30);
CREATE TRIGGER plans_stmt AFTER INSERT OR UPDATE OR DELETE ON t.plans FOR EACH STATEMENT EXECUTE FUNCTION t.noop();
CREATE TRIGGER plans_before BEFORE INSERT ON t.plans FOR EACH ROW EXECUTE FUNCTION t.keep();
CREATE TRIGGER plans_name AFTER UPDATE OF name ON t.plans FOR EACH ROW EXECUTE FUNCTION t.noop();
CREATE TRIGGER plans_price AFTER UPDATE OF price ON t.plans FOR EACH ROW EXECUTE FUNCTION t.noop();
CREATE TRIGGER plans_note AFTER UPDATE OF note ON t.plans FOR EACH STATEMENT EXECUTE FUNCTION t.noop();
CREATE TRIGGER plans_label AFTER UPDATE OF label ON t.plans FOR EACH ROW EXECUTE FUNCTION t.noop();
CREATE TRIGGER plans_when AFTER DELETE ON t.plans FOR EACH ROW WHEN (OLD.price > 0) EXECUTE FUNCTION t.noop();
CREATE TRIGGER plans_off AFTER INSERT ON t.plans FOR EACH ROW EXECUTE FUNCTION t.noop();
ALTER TABLE t.plans DISABLE TRIGGER plans_off;
CREATE TRIGGER plans_replica AFTER INSERT ON t.plans FOR EACH ROW EXECUTE FUNCTION t.noop();
ALTER TABLE t.plans ENABLE REPLICA TRIGGER plans_replica;
CREATE TRIGGER plans_always AFTER INSERT ON t.plans FOR EACH ROW EXECUTE FUNCTION t.noop();
ALTER TABLE t.plans ENABLE ALWAYS TRIGGER plans_always;
CREATE CONSTRAINT TRIGGER plans_check AFTER UPDATE ON t.plans DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION t.noop();
CREATE TRIGGER plans_truncate AFTER TRUNCATE ON t.plans FOR EACH STATEMENT EXECUTE FUNCTION t.noop();

CREATE TABLE t.events (id int, at int, name text, PRIMARY KEY (id, at)) PARTITION BY RANGE (at);
CREATE TABLE t.events_1 PARTITION OF t.events FOR VALUES FROM (0) TO (10);
CREATE TABLE t.events_2 PARTITION OF t.events FOR VALUES FROM (10) TO (20) PARTITION BY RANGE (id);
CREATE TABLE t.events_2a PARTITION OF t.events_2 FOR VALUES FROM (0) TO (100);
CREATE TABLE t.events_2b PARTITION OF t.events_2 DEFAULT;
INSERT INTO t.events VALUES (1, 5, 'a'), (2, 15, 'b');
CREATE TRIGGER events_row AFTER INSERT OR UPDATE ON t.events FOR EACH ROW EXECUTE FUNCTION t.noop();
CREATE TRIGGER events_stmt AFTER INSERT ON t.events FOR EACH STATEMENT EXECUTE FUNCTION t.noop();
CREATE TRIGGER events_1_own AFTER INSERT ON t.events_1 FOR EACH ROW EXECUTE FUNCTION t.noop();
CREATE TRIGGER events_1_stmt AFTER INSERT ON t.events_1 FOR EACH STATEMENT EXECUTE FUNCTION t.noop();
CREATE TRIGGER events_2_row AFTER DELETE ON t.events_2 FOR EACH ROW EXECUTE FUNCTION t.noop();
CREATE TRIGGER events_2a_own AFTER UPDATE ON t.events_2a FOR EACH ROW EXECUTE FUNCTION t.noop();
ALTER TABLE t.events_2b DISABLE TRIGGER events_row;

CREATE TABLE t.subs (id int PRIMARY KEY, plan_id int REFERENCES t.plans ON DELETE CASCADE);
INSERT INTO t.subs VALUES (1, 3), (2, 1);
CREATE TRIGGER subs_row AFTER DELETE ON t.subs FOR EACH ROW EXECUTE FUNCTION t.noop();
CREATE TRIGGER subs_stmt AFTER DELETE ON t.subs FOR EACH STATEMENT EXECUTE FUNCTION t.noop();
CREATE TRIGGER subs_upd AFTER UPDATE ON t.subs FOR EACH ROW EXECUTE FUNCTION t.noop();
CREATE RULE subs_log AS ON DELETE TO t.subs DO ALSO INSERT INTO t.log VALUES ('subs_log');
CREATE RULE subs_off AS ON DELETE TO t.subs DO ALSO INSERT INTO t.log VALUES ('subs_off');
ALTER TABLE t.subs DISABLE RULE subs_off;
CREATE TABLE t.items (id int PRIMARY KEY, sub_id int REFERENCES t.subs ON DELETE SET NULL, qty int);
INSERT INTO t.items VALUES (1, 1, 5), (2, 2, 5);
CREATE TRIGGER items_set AFTER UPDATE OF sub_id ON t.items FOR EACH ROW EXECUTE FUNCTION t.noop();
CREATE TRIGGER items_qty AFTER UPDATE OF qty ON t.items FOR EACH ROW EXECUTE FUNCTION t.noop();
CREATE TRIGGER items_stmt AFTER UPDATE ON t.items FOR EACH STATEMENT EXECUTE FUNCTION t.noop();
CREATE RULE items_insert AS ON INSERT TO t.items DO ALSO INSERT INTO t.log VALUES ('items_insert');
CREATE TABLE t.notes (id int PRIMARY KEY, plan_id int DEFAULT 1 REFERENCES t.plans ON DELETE SET DEFAULT);
CREATE TRIGGER notes_stmt BEFORE UPDATE ON t.notes FOR EACH STATEMENT EXECUTE FUNCTION t.noop();
CREATE TRIGGER notes_row AFTER UPDATE ON t.notes FOR EACH ROW EXECUTE FUNCTION t.noop();
CREATE TABLE t.refs (id int PRIMARY KEY, plan_id int REFERENCES t.plans);
CREATE TRIGGER refs_stmt AFTER UPDATE OR DELETE ON t.refs FOR EACH STATEMENT EXECUTE FUNCTION t.noop();
CREATE TABLE t.codes (id int PRIMARY KEY, plan_name text REFERENCES t.plans (name) ON UPDATE CASCADE);
INSERT INTO t.codes VALUES (1, 'two');
CREATE TRIGGER codes_row AFTER UPDATE OF plan_name ON t.codes FOR EACH ROW EXECUTE FUNCTION t.noop();
CREATE TRIGGER codes_stmt AFTER UPDATE ON t.codes FOR EACH STATEMENT EXECUTE FUNCTION t.noop();
CREATE TRIGGER codes_delete AFTER DELETE ON t.codes FOR EACH STATEMENT EXECUTE FUNCTION t.noop();
CREATE RULE codes_log AS ON UPDATE TO t.codes DO ALSO INSERT INTO t.log VALUES ('codes_log');
CREATE TABLE t.marks (id int, plan_name text REFERENCES t.plans (name) ON UPDATE CASCADE) PARTITION BY LIST (plan_name);
CREATE TABLE t.marks_two PARTITION OF t.marks FOR VALUES IN ('two');
CREATE TABLE t.marks_other PARTITION OF t.marks DEFAULT;
INSERT INTO t.marks VALUES (1, 'two');
CREATE TRIGGER marks_insert AFTER INSERT ON t.marks FOR EACH ROW EXECUTE FUNCTION t.noop();
CREATE TRIGGER marks_insert_stmt AFTER INSERT ON t.marks FOR EACH STATEMENT EXECUTE FUNCTION t.noop();
CREATE TRIGGER marks_update AFTER UPDATE ON t.marks FOR EACH STATEMENT EXECUTE FUNCTION t.noop();
CREATE TRIGGER marks_delete AFTER DELETE ON t.marks_two FOR EACH ROW EXECUTE FUNCTION t.noop();
CREATE TABLE t.prices (id int PRIMARY KEY, plan_price int REFERENCES t.plans (price) ON UPDATE CASCADE);
INSERT INTO t.prices VALUES (1, 20);
CREATE TRIGGER prices_row AFTER UPDATE ON t.prices FOR EACH ROW EXECUTE FUNCTION t.noop();
CREATE TABLE t.tags (id int PRIMARY KEY, plan_id int REFERENCES t.plans ON DELETE CASCADE);
INSERT INTO t.tags VALUES (1, 3), (2, 1);
CREATE RULE tags_log AS ON DELETE TO t.tags DO ALSO INSERT INTO t.log VALUES ('tags_log');

CREATE EVENT TRIGGER ev_start ON ddl_command_start EXECUTE FUNCTION t.ev();
CREATE EVENT TRIGGER ev_end_tags ON ddl_command_end WHEN TAG IN ('CREATE TABLE') EXECUTE FUNCTION t.ev();
CREATE EVENT TRIGGER ev_end_other ON ddl_command_end WHEN TAG IN ('CREATE FUNCTION') EXECUTE FUNCTION t.ev();
CREATE EVENT TRIGGER ev_drop ON sql_drop EXECUTE FUNCTION t.ev();
CREATE EVENT TRIGGER ev_drop_other ON sql_drop WHEN TAG IN ('DROP FUNCTION') EXECUTE FUNCTION t.ev();
CREATE EVENT TRIGGER ev_rewrite ON table_rewrite EXECUTE FUNCTION t.ev();
CREATE EVENT TRIGGER ev_off ON ddl_command_end EXECUTE FUNCTION t.ev();
ALTER EVENT TRIGGER ev_off DISABLE;
CREATE EVENT TRIGGER ev_replica ON ddl_command_end EXECUTE FUNCTION t.ev();
ALTER EVENT TRIGGER ev_replica ENABLE REPLICA;
CREATE EVENT TRIGGER ev_always ON ddl_command_end EXECUTE FUNCTION t.ev();
ALTER EVENT TRIGGER ev_always ENABLE ALWAYS;
`

// loginTrigger is an event trigger on login, which PostgreSQL 17 and later
// have. It fires for every connection to the database, so its function does
// nothing.
const loginTrigger = `
CREATE FUNCTION t.hello() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN END $$;
CREATE EVENT TRIGGER ev_login ON login EXECUTE FUNCTION t.hello();
`

// loginSince is the first major version of PostgreSQL with event triggers
// on login.
const loginSince = 17

// lockWatch is the session of a plan, which reads the locks on relations
// outside pg_catalog that its transaction holds before and after its read of
// the names.
type lockWatch struct {
	*Session
	read          bool
	before, after []string
}

// Triggers reads the names between two reads of the locks.
func (w *lockWatch) Triggers(ctx context.Context, writes []plan.TableWrites) (plan.Triggers, error) {
	before, err := w.locks(ctx)
	if err != nil {
		return plan.Triggers{}, err
	}
	names, err := w.Session.Triggers(ctx, writes)
	if err != nil {
		return names, err
	}
	w.read, w.before = true, before
	w.after, err = w.locks(ctx)
	return names, err
}

// locks returns each lock on a relation outside pg_catalog that the
// transaction of the session holds, as "relation mode".
func (w *lockWatch) locks(ctx context.Context) ([]string, error) {
	rows, err := w.tx.Query(ctx, `SELECT l.relation::regclass::text || ' ' || l.mode
		FROM pg_locks AS l JOIN pg_class AS c ON c.oid = l.relation
		WHERE l.locktype = 'relation' AND l.pid = pg_backend_pid() AND c.relnamespace <> 'pg_catalog'::regnamespace
		ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// triggersPlan builds the plan of the tables of files, with the modes of
// modes, in a session of cfg, and returns its lines of the names as text
// and as SQL. It fails the test when the read of the names takes a lock on
// a relation outside pg_catalog (ADR-0081).
func triggersPlan(t *testing.T, db testDB, cfg *pgx.ConnConfig, files map[string]string, modes map[declaration.TableName]config.Mode,
	tables ...declaration.Table) (text, sql []string) {
	t.Helper()
	dir := writeFiles(t, files)
	settings := make(map[declaration.TableName]config.Table, len(modes))
	for name, mode := range modes {
		settings[name] = config.Table{Mode: mode}
	}
	decl := &declaration.Declaration{Dir: dir, Tables: tables}
	watch := &lockWatch{Session: db.sessionWith(t, cfg, dir)}
	p, err := plan.Build(t.Context(), decl, config.New(settings), watch, plan.Options{})
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case watch.read && len(watch.before) == 0:
		t.Error("the session held no lock on a relation before the read of the names, so the watch of the locks sees nothing")
	case !slices.Equal(watch.before, watch.after):
		t.Errorf("the read of the names took locks: before\n  %s\nafter\n  %s", strings.Join(watch.before, "\n  "), strings.Join(watch.after, "\n  "))
	}
	return p.TriggerLines(false), p.TriggerLines(true)
}

// The read names the triggers, the rules, and the event triggers that the
// run of a plan can fire (ADR-0081): those of each kind of write of the
// declared tables and of their partitions, with the triggers UPDATE OF
// certain columns of each form, a trigger of a partitioned table once with
// that table, and the statement triggers of a partition not at all; those
// of the actions of the foreign keys that the deletions fire, at two
// levels, with the statement triggers of a key without referencing rows;
// those of an action ON UPDATE CASCADE, with the row triggers of a move to
// another partition; and the event triggers whose events a run raises. A
// declared table of mode upsert that a cascade reaches has its rule ON
// DELETE named, which its own writes never fire. A disabled trigger or rule,
// one of replica, a trigger of TRUNCATE, and a trigger of a kind of write
// that the run does not make are not named. Where the setting event_triggers
// is off, no event trigger is named. A second plan of the session, without
// deletions, names none of the foreign keys that the walk of the first met.
func TestTriggers(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, triggersSchema)
			login := ""
			if srv.Major >= loginSince {
				db.Exec(t, loginTrigger)
				login = ", ev_login (login)"
			}
			files := map[string]string{
				"t/events.csv": "id,at,name\n1,5,A\n2,15,b\n3,15,c\n",
				"t/plans.csv":  "id,name,price\n1,one,10\n2,TWO,20\n4,four,40\n",
				"t/tags.csv":   "id,plan_id\n2,1\n",
			}
			modes := map[declaration.TableName]config.Mode{
				tn("t", "events"): config.ModeUpsert, tn("t", "plans"): config.ModeSync, tn("t", "tags"): config.ModeUpsert,
			}
			tables := []declaration.Table{
				csvTable("t", "events", "id", "at", "name"), csvTable("t", "plans", "id", "name", "price"), csvTable("t", "tags", "id", "plan_id"),
			}
			text, sql := triggersPlan(t, db, db.Config, files, modes, tables...)
			lines := func(plans string, events bool) []string {
				lines := []string{
					"The changes can fire these triggers and rules, and the plan does not show what they do:",
					"  t.events: events_row (INSERT, UPDATE), events_stmt (INSERT)",
					"  t.events_1: events_1_own (INSERT)",
					"  t.events_2a: events_2a_own (UPDATE)",
					"  t.plans: " + plans,
					"  t.codes, through a foreign key: codes_row (UPDATE), codes_stmt (UPDATE), rule codes_log (UPDATE)",
					"  t.items, through a foreign key: items_set (UPDATE), items_stmt (UPDATE)",
					"  t.marks, through a foreign key: marks_insert (INSERT), marks_update (UPDATE)",
					"  t.marks_two, through a foreign key: marks_delete (DELETE)",
					"  t.notes, through a foreign key: notes_stmt (UPDATE)",
					"  t.subs, through a foreign key: subs_row (DELETE), subs_stmt (DELETE), rule subs_log (DELETE)",
					"  t.tags, through a foreign key: rule tags_log (DELETE)",
				}
				if !events {
					return lines
				}
				return append(lines, "The run can fire these event triggers, and the plan does not show what they do: "+
					"ev_always (ddl_command_end), ev_drop (sql_drop), ev_end_tags (ddl_command_end)"+login+", ev_start (ddl_command_start).")
			}
			checkLines(t, "the names of a plan", text, lines("plans_always (INSERT), plans_before (INSERT), plans_check (UPDATE), "+
				"plans_label (UPDATE), plans_name (UPDATE), plans_price (UPDATE), plans_stmt (INSERT, UPDATE, DELETE), plans_when (DELETE)", true))
			// The plan as SQL names no event trigger: its statements are no DDL
			// commands.
			checkLines(t, "the names of the plan as SQL", sql, lines("plans_always (INSERT), plans_before (INSERT), plans_check (UPDATE), "+
				"plans_label (UPDATE), plans_name (UPDATE), plans_stmt (INSERT, UPDATE, DELETE), plans_when (DELETE)", false))

			if srv.Major >= loginSince {
				// A session whose setting event_triggers is off fires no event
				// trigger.
				off := db.Config.Copy()
				off.RuntimeParams["event_triggers"] = "off"
				text, _ := triggersPlan(t, db, off, files, modes, tables...)
				if last := text[len(text)-1]; strings.Contains(last, "event triggers") {
					t.Errorf("the names of a plan with event_triggers off end with %q, want no event trigger", last)
				}
			}

			// A second plan of one session, which inserts and deletes nothing,
			// names the triggers of its own writes alone, and none of the keys
			// that the walk of the deletions of the first plan met.
			dir := writeFiles(t, files)
			settings := make(map[declaration.TableName]config.Table, len(modes))
			for name, mode := range modes {
				settings[name] = config.Table{Mode: mode}
			}
			session := db.sessionWith(t, db.Config, dir)
			first, err := plan.Build(t.Context(), &declaration.Declaration{Dir: dir, Tables: tables}, config.New(settings), session, plan.Options{})
			if err != nil {
				t.Fatal(err)
			}
			if subs := "  t.subs, through a foreign key: subs_row (DELETE), subs_stmt (DELETE), rule subs_log (DELETE)"; !slices.Contains(first.TriggerLines(true), subs) {
				t.Fatalf("the first plan of the session does not name %q: %q", subs, first.TriggerLines(true))
			}
			second, err := plan.Build(t.Context(), &declaration.Declaration{Dir: dir, Tables: tables[:1]}, config.New(settings), session, plan.Options{})
			if err != nil {
				t.Fatal(err)
			}
			checkLines(t, "the names of the second plan of a session", second.TriggerLines(true), []string{
				"The changes can fire these triggers, and the plan does not show what they do:",
				"  t.events: events_row (INSERT, UPDATE), events_stmt (INSERT)",
				"  t.events_1: events_1_own (INSERT)",
				"  t.events_2a: events_2a_own (UPDATE)",
			})
		})
	}
}

// Where the walk of the deletions cannot count the rows of a foreign key,
// the triggers of its referencing table are named, row and statement
// triggers, and nothing behind it, with the line that says so, which stands
// alone where there is no name. A key whose triggers of the deletion are
// disabled runs no action: nothing is named for it, and the line is not
// printed for it.
func TestTriggersStopWhereTheWalkStops(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA s;
				CREATE FUNCTION s.noop() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;
				CREATE TABLE s.plans (id int PRIMARY KEY);
				INSERT INTO s.plans VALUES (1), (2);
				CREATE TABLE s.hidden (id int PRIMARY KEY, plan_id int REFERENCES s.plans ON DELETE CASCADE);
				INSERT INTO s.hidden VALUES (1, 2);
				CREATE TRIGGER hidden_row AFTER DELETE ON s.hidden FOR EACH ROW EXECUTE FUNCTION s.noop();
				CREATE TRIGGER hidden_stmt AFTER DELETE ON s.hidden FOR EACH STATEMENT EXECUTE FUNCTION s.noop();
				CREATE TABLE s.behind (id int PRIMARY KEY, hidden_id int REFERENCES s.hidden ON DELETE CASCADE);
				INSERT INTO s.behind VALUES (1, 1);
				CREATE TRIGGER behind_row AFTER DELETE ON s.behind FOR EACH ROW EXECUTE FUNCTION s.noop();
				CREATE TRIGGER behind_stmt AFTER DELETE ON s.behind FOR EACH STATEMENT EXECUTE FUNCTION s.noop();
				CREATE TABLE s.groups (id int PRIMARY KEY);
				INSERT INTO s.groups VALUES (1), (2);
				CREATE TABLE s.members (id int PRIMARY KEY, group_id int REFERENCES s.groups ON DELETE CASCADE);
				INSERT INTO s.members VALUES (1, 2);
				CREATE TABLE s.kinds (id int PRIMARY KEY);
				INSERT INTO s.kinds VALUES (1), (2);
				CREATE TABLE s.off (id int PRIMARY KEY, kind_id int REFERENCES s.kinds ON DELETE CASCADE);
				INSERT INTO s.off VALUES (1, 2);
				CREATE TRIGGER off_row AFTER DELETE ON s.off FOR EACH ROW EXECUTE FUNCTION s.noop();
				CREATE TRIGGER off_stmt AFTER DELETE ON s.off FOR EACH STATEMENT EXECUTE FUNCTION s.noop();
				ALTER TABLE s.kinds DISABLE TRIGGER ALL;
			`)
			reader := db.Role(t, "reader")
			db.Exec(t, `GRANT USAGE ON SCHEMA s TO `+quoteIdent(reader.User)+`; GRANT SELECT, DELETE ON s.plans, s.kinds, s.groups TO `+quoteIdent(reader.User))
			files := map[string]string{"s/plans.csv": "id\n1\n", "s/kinds.csv": "id\n1\n"}
			modes := map[declaration.TableName]config.Mode{tn("s", "plans"): config.ModeSync, tn("s", "kinds"): config.ModeSync}

			text, _ := triggersPlan(t, db, reader, files, modes, csvTable("s", "kinds", "id"), csvTable("s", "plans", "id"))
			checkLines(t, "the names where the role may not read a referencing table", text, []string{
				"The changes can fire these triggers, and the plan does not show what they do:",
				"  s.hidden, through a foreign key: hidden_row (DELETE), hidden_stmt (DELETE)",
				"Where the plan cannot tell what a foreign key reaches, the names of the triggers and the rules stop there.",
			})
			text, _ = triggersPlan(t, db, db.Config, files, modes, csvTable("s", "kinds", "id"))
			checkLines(t, "the names of a key whose triggers are disabled", text, nil)

			// A referencing table without a trigger, which the role may not
			// read, gives the line of the stop alone, in both forms.
			stop := []string{"Where the plan cannot tell what a foreign key reaches, the names of the triggers and the rules stop there."}
			files["s/groups.csv"] = "id\n1\n"
			modes[tn("s", "groups")] = config.ModeSync
			text, sql := triggersPlan(t, db, reader, files, modes, csvTable("s", "groups", "id"))
			checkLines(t, "the names where the role may not read a referencing table without triggers", text, stop)
			checkLines(t, "the names of the plan as SQL where the role may not read a referencing table without triggers", sql, stop)
		})
	}
}

// coverSchema gives every trigger, rule, and event trigger a function that
// records its name and its kind of write, or EVENT, into c.fired when it
// fires. The declared table c.plans has a column of a date type, so that a
// run drops a temporary table (checkRelativeTimes), and its rows to delete
// are referenced through each action ON DELETE, at two levels, with and
// without referencing rows, and into a partitioned table whose key holds
// the column that SET NULL sets. Its update changes a column that keys ON
// UPDATE CASCADE reference, one into a table partitioned by the key, and
// leaves a compared column that another key references as it is. The
// partitioned c.events has a trigger of its own, one that its partitions
// have from it, one of a single partition, and a statement trigger of a
// partition.
const coverSchema = `
CREATE SCHEMA c;
CREATE TABLE c.fired (name text, op text);
CREATE FUNCTION c.rec() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	INSERT INTO c.fired VALUES (TG_NAME, TG_OP);
	IF TG_LEVEL = 'ROW' AND TG_WHEN = 'BEFORE' THEN
		IF TG_OP = 'DELETE' THEN
			RETURN OLD;
		END IF;
		RETURN NEW;
	END IF;
	RETURN NULL;
END $$;

CREATE TABLE c.plans (id int PRIMARY KEY, name text NOT NULL UNIQUE, price int UNIQUE, starts date, note text);
INSERT INTO c.plans VALUES (1, 'one', 10, '2026-01-01'), (2, 'two', 20, '2026-01-01'), (3, 'three', 30, '2026-01-01'), (5, 'five', 50, '2026-01-01');
CREATE TRIGGER plans_bs BEFORE INSERT OR UPDATE OR DELETE ON c.plans FOR EACH STATEMENT EXECUTE FUNCTION c.rec();
CREATE TRIGGER plans_as AFTER INSERT OR UPDATE OR DELETE ON c.plans FOR EACH STATEMENT EXECUTE FUNCTION c.rec();
CREATE TRIGGER plans_br BEFORE INSERT OR UPDATE OR DELETE ON c.plans FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TRIGGER plans_ar AFTER INSERT OR UPDATE OR DELETE ON c.plans FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TRIGGER plans_price AFTER UPDATE OF price ON c.plans FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TRIGGER plans_note AFTER UPDATE OF note ON c.plans FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TRIGGER plans_when AFTER DELETE ON c.plans FOR EACH ROW WHEN (OLD.price > 0) EXECUTE FUNCTION c.rec();
CREATE TRIGGER plans_off AFTER INSERT OR UPDATE OR DELETE ON c.plans FOR EACH ROW EXECUTE FUNCTION c.rec();
ALTER TABLE c.plans DISABLE TRIGGER plans_off;
CREATE TRIGGER plans_replica AFTER INSERT OR UPDATE OR DELETE ON c.plans FOR EACH ROW EXECUTE FUNCTION c.rec();
ALTER TABLE c.plans ENABLE REPLICA TRIGGER plans_replica;
CREATE TRIGGER plans_always AFTER INSERT ON c.plans FOR EACH ROW EXECUTE FUNCTION c.rec();
ALTER TABLE c.plans ENABLE ALWAYS TRIGGER plans_always;
CREATE CONSTRAINT TRIGGER plans_check AFTER UPDATE ON c.plans DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TRIGGER plans_truncate AFTER TRUNCATE ON c.plans FOR EACH STATEMENT EXECUTE FUNCTION c.rec();

CREATE TABLE c.events (id int, at int, name text, PRIMARY KEY (id, at)) PARTITION BY RANGE (at);
CREATE TABLE c.events_1 PARTITION OF c.events FOR VALUES FROM (0) TO (10);
CREATE TABLE c.events_2 PARTITION OF c.events FOR VALUES FROM (10) TO (20) PARTITION BY RANGE (id);
CREATE TABLE c.events_2a PARTITION OF c.events_2 FOR VALUES FROM (0) TO (100);
CREATE TABLE c.events_2b PARTITION OF c.events_2 DEFAULT;
INSERT INTO c.events VALUES (1, 5, 'a'), (2, 15, 'b'), (200, 15, 'z');
CREATE TRIGGER events_ar AFTER INSERT OR UPDATE ON c.events FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TRIGGER events_as AFTER INSERT OR UPDATE ON c.events FOR EACH STATEMENT EXECUTE FUNCTION c.rec();
CREATE TRIGGER events_1_own AFTER UPDATE ON c.events_1 FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TRIGGER events_1_stmt AFTER INSERT OR UPDATE ON c.events_1 FOR EACH STATEMENT EXECUTE FUNCTION c.rec();
CREATE TRIGGER events_2a_own AFTER INSERT ON c.events_2a FOR EACH ROW EXECUTE FUNCTION c.rec();
ALTER TABLE c.events_2b DISABLE TRIGGER events_ar;

CREATE TABLE c.subs (id int PRIMARY KEY, plan_id int REFERENCES c.plans ON DELETE CASCADE);
INSERT INTO c.subs VALUES (1, 3), (2, 1);
CREATE TRIGGER subs_br BEFORE DELETE ON c.subs FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TRIGGER subs_ar AFTER DELETE ON c.subs FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TRIGGER subs_as AFTER DELETE ON c.subs FOR EACH STATEMENT EXECUTE FUNCTION c.rec();
CREATE TRIGGER subs_update AFTER UPDATE ON c.subs FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE RULE subs_log AS ON DELETE TO c.subs DO ALSO INSERT INTO c.fired VALUES ('subs_log', 'DELETE');
CREATE RULE subs_off AS ON DELETE TO c.subs DO ALSO INSERT INTO c.fired VALUES ('subs_off', 'DELETE');
ALTER TABLE c.subs DISABLE RULE subs_off;
CREATE TABLE c.lines (id int PRIMARY KEY, sub_id int REFERENCES c.subs ON DELETE CASCADE);
INSERT INTO c.lines VALUES (1, 1), (2, 2);
CREATE TRIGGER lines_ar AFTER DELETE ON c.lines FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TRIGGER lines_as AFTER DELETE ON c.lines FOR EACH STATEMENT EXECUTE FUNCTION c.rec();
CREATE TABLE c.items (id int PRIMARY KEY, sub_id int REFERENCES c.subs ON DELETE SET NULL, qty int);
INSERT INTO c.items VALUES (1, 1, 5), (2, 2, 5);
CREATE TRIGGER items_set AFTER UPDATE OF sub_id ON c.items FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TRIGGER items_qty AFTER UPDATE OF qty ON c.items FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TRIGGER items_as AFTER UPDATE ON c.items FOR EACH STATEMENT EXECUTE FUNCTION c.rec();
CREATE TABLE c.notes (id int PRIMARY KEY, plan_id int DEFAULT 1 REFERENCES c.plans ON DELETE SET DEFAULT);
INSERT INTO c.notes VALUES (1, 5);
CREATE TRIGGER notes_ar AFTER UPDATE ON c.notes FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TRIGGER notes_as AFTER UPDATE ON c.notes FOR EACH STATEMENT EXECUTE FUNCTION c.rec();
CREATE TABLE c.empty (id int PRIMARY KEY, plan_id int REFERENCES c.plans ON DELETE CASCADE);
CREATE TRIGGER empty_ar AFTER DELETE ON c.empty FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TRIGGER empty_as AFTER DELETE ON c.empty FOR EACH STATEMENT EXECUTE FUNCTION c.rec();
CREATE TABLE c.nulls (id int PRIMARY KEY, plan_id int REFERENCES c.plans ON DELETE SET NULL);
CREATE TRIGGER nulls_ar AFTER UPDATE ON c.nulls FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TRIGGER nulls_bs BEFORE UPDATE ON c.nulls FOR EACH STATEMENT EXECUTE FUNCTION c.rec();
CREATE TABLE c.moves (id int, plan_id int REFERENCES c.plans ON DELETE SET NULL) PARTITION BY LIST (plan_id);
CREATE TABLE c.moves_5 PARTITION OF c.moves FOR VALUES IN (5);
CREATE TABLE c.moves_rest PARTITION OF c.moves DEFAULT;
INSERT INTO c.moves VALUES (1, 5);
CREATE TRIGGER moves_insert AFTER INSERT ON c.moves FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TRIGGER moves_update AFTER UPDATE ON c.moves FOR EACH STATEMENT EXECUTE FUNCTION c.rec();
CREATE TRIGGER moves_delete AFTER DELETE ON c.moves_5 FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TABLE c.codes (id int PRIMARY KEY, plan_name text REFERENCES c.plans (name) ON UPDATE CASCADE);
INSERT INTO c.codes VALUES (1, 'two');
CREATE TRIGGER codes_ar AFTER UPDATE OF plan_name ON c.codes FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TRIGGER codes_as AFTER UPDATE ON c.codes FOR EACH STATEMENT EXECUTE FUNCTION c.rec();
CREATE RULE codes_log AS ON UPDATE TO c.codes DO ALSO INSERT INTO c.fired VALUES ('codes_log', 'UPDATE');
CREATE TABLE c.marks (id int, plan_name text REFERENCES c.plans (name) ON UPDATE CASCADE) PARTITION BY LIST (plan_name);
CREATE TABLE c.marks_two PARTITION OF c.marks FOR VALUES IN ('two');
CREATE TABLE c.marks_rest PARTITION OF c.marks DEFAULT;
INSERT INTO c.marks VALUES (1, 'two');
CREATE TRIGGER marks_insert AFTER INSERT ON c.marks FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TRIGGER marks_insert_stmt AFTER INSERT ON c.marks FOR EACH STATEMENT EXECUTE FUNCTION c.rec();
CREATE TRIGGER marks_update AFTER UPDATE ON c.marks FOR EACH STATEMENT EXECUTE FUNCTION c.rec();
CREATE TRIGGER marks_delete AFTER DELETE ON c.marks_two FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TABLE c.prices (id int PRIMARY KEY, plan_price int REFERENCES c.plans (price) ON UPDATE CASCADE);
INSERT INTO c.prices VALUES (1, 20);
CREATE TRIGGER prices_ar AFTER UPDATE ON c.prices FOR EACH ROW EXECUTE FUNCTION c.rec();
CREATE TABLE c.tags (id int PRIMARY KEY, plan_id int REFERENCES c.plans ON DELETE CASCADE);
INSERT INTO c.tags VALUES (1, 3), (2, 1);
CREATE RULE tags_log AS ON DELETE TO c.tags DO ALSO INSERT INTO c.fired VALUES ('tags_log', 'DELETE');

CREATE FUNCTION c.ev_start() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO c.fired VALUES ('ev_start', 'EVENT'); END $$;
CREATE FUNCTION c.ev_end() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO c.fired VALUES ('ev_end', 'EVENT'); END $$;
CREATE FUNCTION c.ev_end_other() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO c.fired VALUES ('ev_end_other', 'EVENT'); END $$;
CREATE FUNCTION c.ev_drop() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO c.fired VALUES ('ev_drop', 'EVENT'); END $$;
CREATE FUNCTION c.ev_drop_table() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO c.fired VALUES ('ev_drop_table', 'EVENT'); END $$;
CREATE FUNCTION c.ev_off() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO c.fired VALUES ('ev_off', 'EVENT'); END $$;
CREATE FUNCTION c.ev_replica() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO c.fired VALUES ('ev_replica', 'EVENT'); END $$;
CREATE EVENT TRIGGER ev_start ON ddl_command_start EXECUTE FUNCTION c.ev_start();
CREATE EVENT TRIGGER ev_end ON ddl_command_end WHEN TAG IN ('CREATE TABLE AS') EXECUTE FUNCTION c.ev_end();
CREATE EVENT TRIGGER ev_end_other ON ddl_command_end WHEN TAG IN ('CREATE FUNCTION') EXECUTE FUNCTION c.ev_end_other();
CREATE EVENT TRIGGER ev_drop ON sql_drop EXECUTE FUNCTION c.ev_drop();
CREATE EVENT TRIGGER ev_drop_table ON sql_drop WHEN TAG IN ('DROP TABLE') EXECUTE FUNCTION c.ev_drop_table();
CREATE EVENT TRIGGER ev_off ON ddl_command_start EXECUTE FUNCTION c.ev_off();
ALTER EVENT TRIGGER ev_off DISABLE;
CREATE EVENT TRIGGER ev_replica ON ddl_command_start EXECUTE FUNCTION c.ev_replica();
ALTER EVENT TRIGGER ev_replica ENABLE REPLICA;
`

// coverLogin is an event trigger on login that records its name, for
// PostgreSQL 17 and later.
const coverLogin = `
CREATE FUNCTION c.ev_login() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO c.fired VALUES ('ev_login', 'EVENT'); END $$;
CREATE EVENT TRIGGER ev_login ON login EXECUTE FUNCTION c.ev_login();
`

// firedField is a name of a line of the names, with its kinds: a trigger
// or a rule of a relation, as in "plans_ar (INSERT, UPDATE)" or "rule
// subs_log (DELETE)", or an event trigger, as in "ev_drop (sql_drop)".
var firedField = regexp.MustCompile(`(?:rule )?(\w+) \(([\w, ]+)\)`)

// printedNames returns the names of the lines of the names, each with the
// kinds of write that the lines give it, or EVENT for an event trigger.
func printedNames(t *testing.T, lines []string) map[string][]string {
	t.Helper()
	printed := make(map[string][]string)
	for _, line := range lines {
		event := strings.HasPrefix(line, "The run can fire these event triggers")
		if !event && !strings.HasPrefix(line, "  ") {
			continue
		}
		_, fields, ok := strings.Cut(line, ": ")
		if !ok {
			t.Fatalf("line %q names nothing", line)
		}
		for _, m := range firedField.FindAllStringSubmatch(fields, -1) {
			if event {
				printed[m[1]] = append(printed[m[1]], "EVENT")
				continue
			}
			printed[m[1]] = append(printed[m[1]], strings.Split(m[2], ", ")...)
		}
	}
	return printed
}

// Every trigger, rule, and event trigger that fires in a real apply with
// --allow-delete is named by the plan that the apply prints, with the kind
// of write that fired it (ADR-0081): the statement triggers of a foreign
// key without referencing rows, the row triggers of DELETE and INSERT of a
// row that moves to another partition, a trigger UPDATE OF a compared
// column whose value stays the same, and the rule ON DELETE of a declared
// table of mode upsert that a cascade reaches, among them. A disabled
// trigger or rule, one of replica, a trigger of TRUNCATE, a trigger UPDATE
// OF a column that no update sets, and the statement trigger of a
// partition, whose partitioned table the statement names, fire nothing and
// are not named.
// This schema holds none of the cases where the names are more than fires,
// so every name that the plan prints fired too.
// The actions ON UPDATE of c.codes and c.marks update rows that the plan
// does not update, so the counts stop the apply before its commit
// (ADR-0084), and the test reads what fired in its transaction, right after
// the counts.
func TestNamedTriggersCoverThoseThatFire(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, coverSchema)
			if srv.Major >= loginSince {
				db.Exec(t, coverLogin)
			}
			db.Exec(t, "TRUNCATE c.fired")
			dir := writeFiles(t, map[string]string{
				"c/events.csv": "id,at,name\n1,5,A\n2,15,b\n3,15,c\n200,15,z\n201,15,y\n",
				"c/plans.csv":  "id,name,price,starts\n1,one,10,2026-01-01\n2,TWO,20,2026-01-01\n4,four,40,2026-01-01\n",
				"c/tags.csv":   "id,plan_id\n2,1\n",
			})
			decl := &declaration.Declaration{Dir: dir, Tables: []declaration.Table{
				csvTable("c", "events", "id", "at", "name"), csvTable("c", "plans", "id", "name", "price", "starts"), csvTable("c", "tags", "id", "plan_id"),
			}}
			settings := config.New(map[declaration.TableName]config.Table{
				tn("c", "events"): {Mode: config.ModeUpsert}, tn("c", "plans"): {Mode: config.ModeSync}, tn("c", "tags"): {Mode: config.ModeUpsert},
			})
			s, p, r, err := applyReading(t, db, decl, settings, apply.Options{AllowDelete: true, MaxDelete: 100}, "SELECT DISTINCT name, op FROM c.fired ORDER BY name, op")
			want := `table c.codes: the database counted 1 update in the transaction of the apply, which foreign key "codes_plan_name_fkey" (ON UPDATE CASCADE) can make, and the plan has 0` + "\n" +
				`table c.marks: the database counted 1 update or move to another partition in the transaction of the apply, which foreign key "marks_plan_name_fkey" (ON UPDATE CASCADE) can make, ` +
				"and the plan has 0, and naming the table in allow_unplanned_changes does not help, since an update can move its rows to another partition, " +
				"which its counts cannot tell from a row that a trigger deletes and another that it inserts\n" +
				countsBeyond + countsCauses + countsOnUpdate + findTables + countsKeyStep +
				", or, if it changes them on purpose, name the one that naming lets through in allow_unplanned_changes of " + filepath.Join(dir, "kortopi.toml") +
				`, as allow_unplanned_changes = ["c.codes"]`
			if r != nil || err == nil || err.Error() != want {
				t.Fatalf("apply = %+v, %v, want the error of the counts:\n%s", r, err, want)
			}
			if p == nil {
				t.Fatal("the apply gave no plan")
			}
			lines := p.TriggerLines(false)
			printed := printedNames(t, lines)
			fired := make(map[string][]string)
			for _, row := range s.rows {
				fired[row[0]] = append(fired[row[0]], row[1])
			}
			for name, ops := range fired {
				for _, op := range ops {
					if !slices.Contains(printed[name], op) {
						t.Errorf("%s fired on %s, and the plan does not name it so", name, op)
					}
				}
			}
			for name, kinds := range printed {
				for _, kind := range kinds {
					if !slices.Contains(fired[name], kind) {
						t.Errorf("the plan names %s on %s, which did not fire", name, kind)
					}
				}
			}
			// The rule of the declared table of mode upsert, which its own
			// writes never fire, is named, and the cascade fires it.
			if !slices.Contains(printed["tags_log"], "DELETE") || !slices.Contains(fired["tags_log"], "DELETE") {
				t.Errorf("the rule tags_log: named on %v, fired on %v, want DELETE in both", printed["tags_log"], fired["tags_log"])
			}
			if t.Failed() {
				t.Logf("the names of the plan:\n%s", strings.Join(lines, "\n"))
			}
		})
	}
}

// What an event trigger writes for the temporary tables of a run ends with
// the transaction of the run, and what a login trigger writes does not
// (ADR-0081). A plan, which ends with a rollback, and a plan and an apply
// without a row to write, which name no trigger and end with a rollback
// too, leave no row of the trigger on ddl_command_end, which fired in each
// of them: the sequence that it moves, which no rollback takes back, says
// so. The trigger on login, which PostgreSQL 17 and later have, runs for
// each connection of the run in a transaction of its own, before the run:
// its rows stay, one for each connection, two for an apply that deletes.
func TestEventTriggersOfARunThatRollsBack(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `
				CREATE SCHEMA e;
				CREATE TABLE e.fired (name text);
				CREATE SEQUENCE e.calls;
				CREATE TABLE e.plans (id int PRIMARY KEY, name text);
				INSERT INTO e.plans VALUES (1, 'one');
				CREATE FUNCTION e.ev_end() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO e.fired VALUES ('ev_end'); PERFORM nextval('e.calls'); END $$;
				CREATE EVENT TRIGGER ev_end ON ddl_command_end EXECUTE FUNCTION e.ev_end();
			`)
			if srv.Major >= loginSince {
				db.Exec(t, `
					CREATE FUNCTION e.ev_login() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO e.fired VALUES ('ev_login'); END $$;
					CREATE EVENT TRIGGER ev_login ON login EXECUTE FUNCTION e.ev_login();
				`)
			}
			// The trigger on ddl_command_end fired for the function of the
			// trigger on login.
			db.Exec(t, "TRUNCATE e.fired")
			table := csvTable("e", "plans", "id", "name")
			modes := map[declaration.TableName]config.Mode{table.Name: config.ModeSync}
			// fired counts the rows of each event trigger, from the
			// connection of the test, which began before the trigger on
			// login.
			fired := func() map[string]string {
				out := make(map[string]string)
				for _, row := range db.Query(t, "SELECT name, count(*) FROM e.fired GROUP BY name") {
					out[row[0]] = row[1]
				}
				return out
			}
			// calls counts the fires of the trigger on ddl_command_end.
			calls := func() int {
				n, err := strconv.Atoi(db.Query(t, "SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM e.calls")[0][0])
				if err != nil {
					t.Fatal(err)
				}
				return n
			}
			before := calls()

			// A plan that writes names the event triggers, and its rollback
			// takes the rows of the trigger on ddl_command_end away.
			text, _ := triggersPlan(t, db, db.Config, map[string]string{"e/plans.csv": "id,name\n1,ONE\n"}, modes, table)
			want := "The run can fire these event triggers, and the plan does not show what they do: ev_end (ddl_command_end)."
			if srv.Major >= loginSince {
				want = "The run can fire these event triggers, and the plan does not show what they do: ev_end (ddl_command_end), ev_login (login)."
			}
			checkLines(t, "the names of a plan that writes", text, []string{want})
			wantFired := map[string]string{}
			if srv.Major >= loginSince {
				wantFired["ev_login"] = "1"
			}
			if got := fired(); !maps.Equal(got, wantFired) {
				t.Errorf("rows of the event triggers after a plan that writes = %v, want %v", got, wantFired)
			}
			if after := calls(); after <= before {
				t.Errorf("the trigger on ddl_command_end did not fire in the plan that writes")
			} else {
				before = after
			}

			// A plan and an apply without a row to write name nothing.
			files := map[string]string{"e/plans.csv": "id,name\n1,one\n"}
			if text, sql := triggersPlan(t, db, db.Config, files, modes, table); text != nil || sql != nil {
				t.Errorf("the names of a plan without a row to write = %q and %q, want none", text, sql)
			}
			dir := writeFiles(t, files)
			r, err := applyWith(t, db, &declaration.Declaration{Dir: dir, Tables: []declaration.Table{table}},
				config.New(map[declaration.TableName]config.Table{table.Name: {Mode: config.ModeSync}}), apply.Options{AllowDelete: true, MaxDelete: 100})
			if err != nil || r.Committed || r.Plan.TriggerLines(false) != nil {
				t.Errorf("apply without a row to write = %+v, %v, want no commit and no names", r, err)
			}
			if srv.Major >= loginSince {
				wantFired["ev_login"] = "3"
			}
			if got := fired(); !maps.Equal(got, wantFired) {
				t.Errorf("rows of the event triggers after a plan and an apply without a row to write = %v, want %v", got, wantFired)
			}
			if calls() <= before {
				t.Errorf("the trigger on ddl_command_end did not fire in the plan and the apply without a row to write")
			}

			// An apply that deletes opens a second connection for its check of
			// the deletions, and the trigger on login writes once for each of
			// its two connections. What the trigger on ddl_command_end wrote
			// commits with the apply.
			dir = writeFiles(t, map[string]string{"e/plans.csv": "id,name\n"})
			r, err = applyWith(t, db, &declaration.Declaration{Dir: dir, Tables: []declaration.Table{table}},
				config.New(map[declaration.TableName]config.Table{table.Name: {Mode: config.ModeSync}}), apply.Options{AllowDelete: true, MaxDelete: 100})
			if err != nil || !r.Committed {
				t.Fatalf("apply that deletes = %+v, %v, want a commit", r, err)
			}
			got := fired()
			if got["ev_end"] == "" {
				t.Errorf("rows of the event triggers after an apply that deletes = %v, want rows of ev_end, which commit with the apply", got)
			}
			delete(got, "ev_end")
			if srv.Major >= loginSince {
				wantFired["ev_login"] = "5"
			}
			if !maps.Equal(got, wantFired) {
				t.Errorf("rows of the event triggers after an apply that deletes = %v, want %v and rows of ev_end", got, wantFired)
			}
		})
	}
}

// onUpdateSchema has the declared table u.plans, whose plan inserts,
// updates the column code, and deletes, and which foreign keys of its own
// reach: ON DELETE SET NULL through parent_id and ON UPDATE CASCADE through
// parent_code. Other tables reference its column code with ON UPDATE SET
// NULL, ON UPDATE SET DEFAULT, ON UPDATE CASCADE into a table partitioned
// by an expression of the key, which moves the row, ON UPDATE SET NULL into
// a table partitioned by an expression of another column, which moves no
// row, and ON UPDATE CASCADE through a key whose trigger of the action is
// disabled.
// Every trigger records its name and its kind of write into u.fired.
const onUpdateSchema = `
CREATE SCHEMA u;
CREATE TABLE u.fired (name text, op text);
CREATE FUNCTION u.rec() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	INSERT INTO u.fired VALUES (TG_NAME, TG_OP);
	IF TG_LEVEL = 'ROW' AND TG_WHEN = 'BEFORE' THEN
		RETURN NEW;
	END IF;
	RETURN NULL;
END $$;

CREATE TABLE u.plans (id int PRIMARY KEY, code text NOT NULL UNIQUE,
	parent_id int REFERENCES u.plans ON DELETE SET NULL,
	parent_code text REFERENCES u.plans (code) ON UPDATE CASCADE);
INSERT INTO u.plans VALUES (1, 'one', NULL, NULL), (2, 'two', NULL, NULL), (3, 'three', NULL, NULL), (5, 'five', 3, 'two');
CREATE TRIGGER plans_ins AFTER INSERT ON u.plans FOR EACH ROW EXECUTE FUNCTION u.rec();
CREATE TRIGGER plans_del AFTER DELETE ON u.plans FOR EACH ROW EXECUTE FUNCTION u.rec();
CREATE TRIGGER plans_stmt AFTER INSERT OR UPDATE OR DELETE ON u.plans FOR EACH STATEMENT EXECUTE FUNCTION u.rec();
CREATE TRIGGER plans_upd_code AFTER UPDATE OF code ON u.plans FOR EACH ROW EXECUTE FUNCTION u.rec();
CREATE TRIGGER plans_upd_parent AFTER UPDATE OF parent_id ON u.plans FOR EACH ROW EXECUTE FUNCTION u.rec();
CREATE TRIGGER plans_upd_pcode AFTER UPDATE OF parent_code ON u.plans FOR EACH ROW EXECUTE FUNCTION u.rec();

CREATE TABLE u.nulls (id int PRIMARY KEY, plan_code text REFERENCES u.plans (code) ON UPDATE SET NULL);
INSERT INTO u.nulls VALUES (1, 'two');
CREATE TRIGGER nulls_set AFTER UPDATE OF plan_code ON u.nulls FOR EACH ROW EXECUTE FUNCTION u.rec();
CREATE TRIGGER nulls_id AFTER UPDATE OF id ON u.nulls FOR EACH ROW EXECUTE FUNCTION u.rec();

CREATE TABLE u.defaults (id int PRIMARY KEY, plan_code text DEFAULT 'one' REFERENCES u.plans (code) ON UPDATE SET DEFAULT);
INSERT INTO u.defaults VALUES (1, 'two');
CREATE TRIGGER defaults_set AFTER UPDATE OF plan_code ON u.defaults FOR EACH ROW EXECUTE FUNCTION u.rec();
CREATE TRIGGER defaults_stmt BEFORE UPDATE ON u.defaults FOR EACH STATEMENT EXECUTE FUNCTION u.rec();

CREATE TABLE u.off (id int PRIMARY KEY, plan_code text CONSTRAINT off_plan_code_fkey REFERENCES u.plans (code) ON UPDATE CASCADE);
INSERT INTO u.off VALUES (1, 'two');
CREATE TRIGGER off_row AFTER UPDATE ON u.off FOR EACH ROW EXECUTE FUNCTION u.rec();
CREATE TRIGGER off_stmt AFTER UPDATE ON u.off FOR EACH STATEMENT EXECUTE FUNCTION u.rec();
DO $$
DECLARE
	action name;
BEGIN
	SELECT t.tgname INTO STRICT action
	FROM pg_catalog.pg_trigger AS t
	JOIN pg_catalog.pg_constraint AS c ON c.oid = t.tgconstraint
	JOIN pg_catalog.pg_proc AS p ON p.oid = t.tgfoid
	WHERE c.conname = 'off_plan_code_fkey' AND p.proname = 'RI_FKey_cascade_upd';
	EXECUTE format('ALTER TABLE u.plans DISABLE TRIGGER %I', action);
END $$;

CREATE TABLE u.parts (id int, plan_code text REFERENCES u.plans (code) ON UPDATE CASCADE) PARTITION BY LIST ((plan_code || ''));
CREATE TABLE u.parts_two PARTITION OF u.parts FOR VALUES IN ('two');
CREATE TABLE u.parts_rest PARTITION OF u.parts DEFAULT;
INSERT INTO u.parts VALUES (1, 'two');
CREATE TRIGGER parts_ins AFTER INSERT ON u.parts FOR EACH ROW EXECUTE FUNCTION u.rec();
CREATE TRIGGER parts_bupd BEFORE UPDATE ON u.parts FOR EACH ROW EXECUTE FUNCTION u.rec();
CREATE TRIGGER parts_aupd AFTER UPDATE ON u.parts FOR EACH ROW EXECUTE FUNCTION u.rec();
CREATE TRIGGER parts_upd AFTER UPDATE ON u.parts FOR EACH STATEMENT EXECUTE FUNCTION u.rec();
CREATE TRIGGER parts_del AFTER DELETE ON u.parts_two FOR EACH ROW EXECUTE FUNCTION u.rec();
CREATE TRIGGER parts_rest_stmt AFTER INSERT ON u.parts_rest FOR EACH STATEMENT EXECUTE FUNCTION u.rec();

CREATE TABLE u.spread (id int, plan_code text REFERENCES u.plans (code) ON UPDATE SET NULL) PARTITION BY LIST ((id % 2));
CREATE TABLE u.spread_even PARTITION OF u.spread FOR VALUES IN (0);
CREATE TABLE u.spread_odd PARTITION OF u.spread FOR VALUES IN (1);
INSERT INTO u.spread VALUES (1, 'two');
CREATE TRIGGER spread_set AFTER UPDATE OF plan_code ON u.spread FOR EACH ROW EXECUTE FUNCTION u.rec();
CREATE TRIGGER spread_del AFTER DELETE ON u.spread FOR EACH ROW EXECUTE FUNCTION u.rec();
`

// looseKey is a foreign key NOT ENFORCED with ON UPDATE CASCADE, which
// PostgreSQL 18 and later allow.
const looseKey = `
CREATE TABLE u.loose (id int PRIMARY KEY, plan_code text REFERENCES u.plans (code) ON UPDATE CASCADE NOT ENFORCED);
INSERT INTO u.loose VALUES (1, 'two');
CREATE TRIGGER loose_row AFTER UPDATE ON u.loose FOR EACH ROW EXECUTE FUNCTION u.rec();
CREATE TRIGGER loose_stmt AFTER UPDATE ON u.loose FOR EACH STATEMENT EXECUTE FUNCTION u.rec();
`

// The names of the actions ON UPDATE, and of a table that the plan writes
// and that foreign keys reach too (ADR-0081), from a plan and from a real
// apply with --allow-delete, whose triggers record what fired:
//
//   - u.plans has one line, among the first, with the kinds of its own
//     writes and those of its keys: the trigger UPDATE OF parent_id, which
//     SET NULL of a deletion sets, and the trigger UPDATE OF parent_code,
//     which ON UPDATE CASCADE of its own key sets;
//   - ON UPDATE SET NULL and SET DEFAULT name the triggers UPDATE OF the
//     columns of their keys, and the statement triggers;
//   - an action into a table partitioned by an expression names the row
//     triggers of DELETE and INSERT of the partitions, since a key that is
//     an expression counts as changed by every update: the row of u.parts
//     moves, and that of u.spread does not;
//   - a key whose trigger of the action is disabled, or that is NOT ENFORCED,
//     names nothing, and nothing of its table fires;
//   - behind an action, a second key, of any action, that references a
//     column that the action sets, or a stored generated column that reads
//     one, stops the names: the line says so, and the trigger of the table
//     of the second key, which the plan does not name, fires. Without such a
//     key, no line says so.
//
// Every name that fired is named with the kind of write that fired it, and
// every name is recorded, but for the trigger AFTER UPDATE of the row that
// moves between partitions, since PostgreSQL turns such an update into a
// deletion and an insertion, and for the trigger AFTER DELETE of the row
// that does not move.
//
// The actions update rows that the plan does not update, so the counts stop
// the first apply before its commit (ADR-0084), and the test reads what
// fired and what the actions did in its transaction, right after the
// counts. The second apply, whose settings name the tables of the actions in
// allow_unplanned_changes, commits.
func TestTriggersOfActionsOnUpdate(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, onUpdateSchema)
			if srv.Major >= enforcedSince {
				db.Exec(t, looseKey)
			}
			files := map[string]string{"u/plans.csv": "id,code\n1,one\n2,TWO\n4,four\n5,five\n"}
			table := csvTable("u", "plans", "id", "code")
			modes := map[declaration.TableName]config.Mode{table.Name: config.ModeSync}
			want := []string{
				"The changes can fire these triggers, and the plan does not show what they do:",
				"  u.plans: plans_del (DELETE), plans_ins (INSERT), plans_stmt (INSERT, UPDATE, DELETE), " +
					"plans_upd_code (UPDATE), plans_upd_parent (UPDATE), plans_upd_pcode (UPDATE)",
				"  u.defaults, through a foreign key: defaults_set (UPDATE), defaults_stmt (UPDATE)",
				"  u.nulls, through a foreign key: nulls_set (UPDATE)",
				"  u.parts, through a foreign key: parts_aupd (UPDATE), parts_bupd (UPDATE), parts_ins (INSERT), parts_upd (UPDATE)",
				"  u.parts_two, through a foreign key: parts_del (DELETE)",
				"  u.spread, through a foreign key: spread_del (DELETE), spread_set (UPDATE)",
			}
			text, sql := triggersPlan(t, db, db.Config, files, modes, table)
			checkLines(t, "the names of a plan", text, want)
			checkLines(t, "the names of the plan as SQL", sql, want)

			db.Exec(t, "TRUNCATE u.fired")
			dir := writeFiles(t, files)
			// What fired, and then what the actions did, in one query.
			s, p, r, err := applyReading(t, db, &declaration.Declaration{Dir: dir, Tables: []declaration.Table{table}},
				config.New(map[declaration.TableName]config.Table{table.Name: {Mode: config.ModeSync}}), apply.Options{AllowDelete: true, MaxDelete: 100},
				`SELECT * FROM (SELECT DISTINCT 'fired', name, op FROM u.fired) f
				UNION ALL SELECT 'spread', tableoid::regclass::text, coalesce(plan_code, 'NULL') FROM u.spread
				UNION ALL SELECT 'parts', tableoid::regclass::text, plan_code FROM u.parts
				UNION ALL SELECT 'nulls', '', coalesce(plan_code, 'NULL') FROM u.nulls
				UNION ALL SELECT 'defaults', '', plan_code FROM u.defaults
				UNION ALL SELECT 'off', '', plan_code FROM u.off
				UNION ALL SELECT 'plans', coalesce(parent_id::text, 'NULL'), parent_code FROM u.plans WHERE id = 5`+
					map[bool]string{true: ` UNION ALL SELECT 'loose', '', plan_code FROM u.loose`}[srv.Major >= enforcedSince])
			wantErr := `table u.defaults: the database counted 1 update in the transaction of the apply, which foreign key "defaults_plan_code_fkey" (ON UPDATE SET DEFAULT) can make, and the plan has 0` + "\n" +
				`table u.nulls: the database counted 1 update in the transaction of the apply, which foreign key "nulls_plan_code_fkey" (ON UPDATE SET NULL) can make, and the plan has 0` + "\n" +
				`table u.parts: the database counted 1 update or move to another partition in the transaction of the apply, which foreign key "parts_plan_code_fkey" (ON UPDATE CASCADE) can make, ` +
				"and the plan has 0, and naming the table in allow_unplanned_changes does not help, since an update can move its rows to another partition, " +
				"which its counts cannot tell from a row that a trigger deletes and another that it inserts\n" +
				`table u.plans: the database counted 3 updates in the transaction of the apply, which foreign key "plans_parent_code_fkey" (ON UPDATE CASCADE) can make, and the plan has 2` + "\n" +
				`table u.spread: the database counted 1 update or move to another partition in the transaction of the apply, which foreign key "spread_plan_code_fkey" (ON UPDATE SET NULL) can make, ` +
				"and the plan has 0, and naming the table in allow_unplanned_changes does not help, since an update can move its rows to another partition, " +
				"which its counts cannot tell from a row that a trigger deletes and another that it inserts\n" +
				countsBeyond + countsCauses + countsOnUpdate + findTables + countsKeyStep +
				", or, if it changes them on purpose, name those that naming lets through in allow_unplanned_changes of " + filepath.Join(dir, "kortopi.toml") +
				`, as allow_unplanned_changes = ["u.defaults", "u.nulls", "u.plans"]`
			if r != nil || err == nil || err.Error() != wantErr {
				t.Fatalf("apply = %+v, %v, want the error of the counts:\n%s", r, err, wantErr)
			}
			if p == nil {
				t.Fatal("the apply gave no plan")
			}
			checkLines(t, "the names of the plan of the apply", p.TriggerLines(false), want)
			printed := printedNames(t, want)
			fired := make(map[string][]string)
			done := make(map[string]string)
			for _, row := range s.rows {
				if row[0] == "fired" {
					fired[row[1]] = append(fired[row[1]], row[2])
					continue
				}
				done[row[0]] = strings.TrimSpace(row[1] + " " + row[2])
			}
			for name, ops := range fired {
				for _, op := range ops {
					if !slices.Contains(printed[name], op) {
						t.Errorf("%s fired on %s, and the plan does not name it so", name, op)
					}
				}
			}
			// The row of u.parts moves to another partition, so PostgreSQL
			// fires parts_del and parts_ins in place of parts_aupd. The row of
			// u.spread stays in its partition.
			notFired := map[string]bool{"parts_aupd": true, "spread_del": true}
			for name, kinds := range printed {
				for _, kind := range kinds {
					if got := slices.Contains(fired[name], kind); got == notFired[name] {
						t.Errorf("the plan names %s on %s, which fired: %v, want %v", name, kind, got, !notFired[name])
					}
				}
			}
			// What the actions did: the disabled one and the one NOT ENFORCED
			// nothing.
			rows := map[string]string{
				"spread":   "u.spread_odd NULL",
				"parts":    "u.parts_rest TWO",
				"nulls":    "NULL",
				"defaults": "one",
				"off":      "two",
				"plans":    "NULL TWO",
			}
			if srv.Major >= enforcedSince {
				rows["loose"] = "two"
			}
			if !maps.Equal(done, rows) {
				t.Errorf("the rows that the actions wrote, before the rollback: %v, want %v", done, rows)
			}

			// A second key behind an action ON UPDATE: the names stop at the
			// referencing table of the action, and the line says so. Without
			// such a key, no line.
			db.Exec(t, `
				CREATE SCHEMA k;
				CREATE TABLE k.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
				INSERT INTO k.a VALUES (1, 'one');
				CREATE TABLE k.b (id int PRIMARY KEY, a_code text UNIQUE REFERENCES k.a (code) ON UPDATE CASCADE,
					upper_code text GENERATED ALWAYS AS (upper(a_code)) STORED UNIQUE);
				INSERT INTO k.b (id, a_code) VALUES (1, 'one');
				CREATE TRIGGER b_row AFTER UPDATE ON k.b FOR EACH ROW EXECUTE FUNCTION u.rec();
				CREATE TABLE k.c (id int PRIMARY KEY, b_code text);
				INSERT INTO k.c VALUES (1, 'one');
				CREATE TRIGGER c_row AFTER UPDATE ON k.c FOR EACH ROW EXECUTE FUNCTION u.rec();
			`)
			files = map[string]string{"k/a.csv": "id,code\n1,uno\n"}
			table = csvTable("k", "a", "id", "code")
			modes = map[declaration.TableName]config.Mode{table.Name: config.ModeSync}
			names := []string{
				"The changes can fire these triggers, and the plan does not show what they do:",
				"  k.b, through a foreign key: b_row (UPDATE)",
			}
			stopped := append(slices.Clone(names), "Where the plan cannot tell what a foreign key reaches, the names of the triggers and the rules stop there.")
			text, sql = triggersPlan(t, db, db.Config, files, modes, table)
			checkLines(t, "the names of an action without a key behind it", text, names)
			checkLines(t, "the names of an action without a key behind it, as SQL", sql, names)

			// A key of any action, here NO ACTION, that references a stored
			// generated column that reads a column that the action sets.
			db.Exec(t, `CREATE TABLE k.d (id int PRIMARY KEY, b_upper text REFERENCES k.b (upper_code))`)
			text, sql = triggersPlan(t, db, db.Config, files, modes, table)
			checkLines(t, "the names of an action with a key behind its generated column", text, stopped)
			checkLines(t, "the names of an action with a key behind its generated column, as SQL", sql, stopped)
			db.Exec(t, `DROP TABLE k.d`)

			// A key ON UPDATE CASCADE behind the action: the plan names nothing
			// of k.c, whose trigger fires.
			db.Exec(t, `ALTER TABLE k.c ADD FOREIGN KEY (b_code) REFERENCES k.b (a_code) ON UPDATE CASCADE`)
			text, sql = triggersPlan(t, db, db.Config, files, modes, table)
			checkLines(t, "the names of an action with a key behind it", text, stopped)
			checkLines(t, "the names of an action with a key behind it, as SQL", sql, stopped)
			db.Exec(t, "TRUNCATE u.fired")
			dir = writeFiles(t, files)
			r, err = applyWith(t, db, &declaration.Declaration{Dir: dir, Tables: []declaration.Table{table}},
				config.New(map[declaration.TableName]config.Table{table.Name: {Mode: config.ModeSync}}, tn("k", "b"), tn("k", "c")), apply.Options{})
			if err != nil {
				t.Fatalf("apply: %v", err)
			}
			if !r.Committed {
				t.Fatalf("the apply did not commit: %+v", r)
			}
			checkLines(t, "the names of the plan of the apply with a key behind an action", r.Plan.TriggerLines(false), stopped)
			if got, want := db.Query(t, "SELECT string_agg(name || ' ' || op, ', ' ORDER BY name) FROM u.fired")[0][0], "b_row UPDATE, c_row UPDATE"; got != want {
				t.Errorf("the triggers that fired behind the action: %s, want %s", got, want)
			}
			if got, want := db.Query(t, "SELECT b_code FROM k.c")[0][0], "uno"; got != want {
				t.Errorf("the row of k.c after the apply: %s, want %s", got, want)
			}
		})
	}
}
