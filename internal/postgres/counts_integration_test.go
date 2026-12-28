//go:build integration

package postgres

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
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
	// countsUnclear starts the last line of an error whose one line is one
	// of the check of the versions that cannot tell whether rows changed: a
	// write before the save, a change of the partitions, or a rewrite
	// (ADR-0090). countsRewriteStep and countsPartitionsStep are the step of
	// the last line where the line is of a rewrite or of a change of the
	// partitions.
	countsUnclear = "the transaction of the apply changed the table in a way that keeps the apply from telling whether it deleted or updated rows " +
		"that the plan does not show, so the apply stops before its commit: "
	countsRewriteStep    = ", or run the command that rewrites the table before or after the apply, rather than in its transaction"
	countsPartitionsStep = ", or run the command that changes the partitions of the table before or after the apply, rather than in its transaction"
	findTable            = ": find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it"
	findTables           = ": find what changes these tables, among the triggers, the rules, and the event triggers that the plan names, and change it"
	// countsKeyStep is the step of the last line where a line names a
	// foreign key with an action ON UPDATE.
	countsKeyStep = ", or, where an action ON UPDATE of a foreign key that a line names made the updates, " +
		"change the referenced key with an UPDATE of your own before the apply, which the action follows"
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
//
// An event trigger on DDL commands that deletes and updates a row when the
// apply creates its first temporary table writes in the transaction of the
// apply: the counts of the beginning, which the apply reads before that
// statement, hold it, and the apply stops on the table.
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
			// The function writes once, whatever the number of the temporary
			// tables of the apply.
			t.Run("an event trigger on DDL commands", func(t *testing.T) {
				db := database(t, srv)
				db.Exec(t, schema+`
					CREATE FUNCTION c.on_ddl() RETURNS event_trigger LANGUAGE plpgsql AS $$
					BEGIN
						UPDATE c.other SET n = 1 WHERE id = 1 AND n = 0;
						DELETE FROM c.other WHERE id = 2;
					END $$;
					CREATE EVENT TRIGGER on_ddl ON ddl_command_start WHEN TAG IN ('CREATE TABLE', 'CREATE TABLE AS') EXECUTE FUNCTION c.on_ddl();
					INSERT INTO c.t VALUES (1, 'a');`)
				dir := writeFiles(t, map[string]string{"c/t.csv": "id,v\n1,b\n"})
				decl := &declaration.Declaration{Dir: dir, Tables: []declaration.Table{csvTable("c", "t", "id", "v")}}
				r, err := applyWith(t, db, decl, nil, apply.Options{})
				want := "table c.other: the database counted 1 deletion and 1 update in the transaction of the apply, and the plan has 0 deletions and 0 updates\n" +
					countsBeyond + countsCauses + countsOnUpdate + findTable + nameIt(filepath.Join(dir, config.FileName), "c.other")
				if err == nil || err.Error() != want {
					t.Fatalf("apply = %+v, %v, want the error:\n%s", r, err, want)
				}
				if got := db.Query(t, "SELECT string_agg(id || '=' || v, ' ') FROM c.t UNION ALL SELECT string_agg(id || '=' || n, ' ' ORDER BY id) FROM c.other"); fmt.Sprint(got) != "[[1=a] [1=0 2=0]]" {
					t.Errorf("rows after the failed apply: %v", got)
				}
			})
		})
	}
}

// onUpdateError is the error of the counts of an apply that stops on the
// updates of table, whose line is line, where an action ON UPDATE of a
// foreign key can make them (ADR-0084), with the advice to name table in
// the settings file {settings}.
func onUpdateError(table, line string) string {
	return "table " + table + ": the database counted " + line + "\n" + countsBeyond + countsCauses + countsOnUpdate + findTable + countsKeyStep + nameIt("{settings}", table)
}

// unshownError is the error of the check of the versions of the rows that
// the plan does not show (ADR-0090) for table, the top of a tree within its
// bounds whose transaction deleted or updated such rows, with line after
// "deleted or updated": the rows, the keys that gave the room, and the
// counts of the updates with their bounds.
func unshownError(table, line string) string {
	return "table " + table + ": the transaction of the apply deleted or updated " + line + "\n" +
		countsBeyond + countsCauses + countsOnUpdate + findTable + nameIt("{settings}", table)
}

// outsideError is the error of the check of the versions (ADR-0091) for
// table, the top of a tree within its bounds whose counts show updates or
// deletions outside the scanned part, with line after "counted": the counts
// of each relation, where the plan shows no row, the keys that gave the
// room, and the counts of the updates with their bounds.
func outsideError(table, line string) string {
	return "table " + table + ": the database counted " + line + "\n" +
		countsBeyond + countsCauses + countsOnUpdate + findTable + nameIt("{settings}", table)
}

// earlyError is the error of the check of the versions for table, whose
// tree shows the updates or the deletions of counts before the first write
// of the apply.
func earlyError(table, counts string) string {
	return "table " + table + ": the database counted " + counts + " in the transaction of the apply before its first write, " +
		"which an event trigger that fires for a temporary table of the apply can make, also in a block that it rolls back, " +
		"so the apply cannot tell which rows were written\n" + countsUnclear + countsCauses + findTable + nameIt("{settings}", table)
}

// rewriteError is the error of the check of the versions for e.r, a table
// that is no partition and that a command rewrote after the first write of
// the apply.
func rewriteError() string {
	return "table e.r: the transaction of the apply rewrote the table after its first write, " +
		"as CLUSTER, TRUNCATE, ALTER TABLE ... SET TABLESPACE, and an ALTER TABLE that changes the type of a column can, " +
		"so the apply cannot tell whether it changed rows that the plan does not show\n" + countsUnclear + countsCauses + findTable + countsRewriteStep + nameIt("{settings}", "e.r")
}

// inPlaceTablespace creates the tablespace name in the directory of the
// server, which allow_in_place_tablespaces lets the superuser do without a
// directory of its own, for a test of ALTER TABLE ... SET TABLESPACE. The
// tablespace stays on the server of the tests, and the drop of the database
// takes its files.
func inPlaceTablespace(t *testing.T, db testDB, name string) error {
	t.Helper()
	cfg := db.Config.Copy()
	cfg.Tracer = nil
	cfg.RuntimeParams["allow_in_place_tablespaces"] = "on"
	conn, err := pgx.ConnectConfig(t.Context(), cfg)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.Background()) }()
	_, err = conn.PgConn().Exec(t.Context(), "CREATE TABLESPACE "+quoteIdent(name)+" LOCATION ''").ReadAll()
	return err
}

// partitionsError is the error of the check of the versions for table
// app.b, the top of a tree whose partitions the transaction changed after
// the first write of the apply.
func partitionsError() string {
	const table = "app.b"
	return "table " + table + ": the transaction of the apply attached, detached, created, or dropped a partition in the tree of the table after its first write, " +
		"so the apply cannot tell whether it changed rows that the plan does not show\n" + countsUnclear + countsCauses + findTable + countsPartitionsStep + nameIt("{settings}", table)
}

// The check of the counts allows an action ON UPDATE of a foreign key that
// references a column that an update of the plan changes the rows of the
// referencing table that it reaches and that the plan writes, by what the
// writes of the apply did to them (ADR-0084, ADR-0088, ADR-0089): a row to
// update gives each key whose action writes it, less 1, plus 1 where the
// update of the apply wrote it, and a row to delete gives each key that
// reaches it, where the deletion of the apply deleted it. Keys that share a
// column count once for a row where the action of one changes a shared
// column there. A row to update to which no key counts gives 1 where the
// table holds it in another version right before the update of the table
// than at the first write: something wrote the row before that update, and
// that write takes the 1.
//
// Two declared tables that change together commit: the cascade updates the
// referencing row, and the update of the plan writes it again for its other
// column, two updates where the plan shows one. So do keys of several
// columns, keys whose columns have other types than the referenced columns,
// a chain of two keys whose middle rows the plan updates, a row that two
// keys reach, partitioned tables and declared partitions on both sides of
// the key, and a cycle of deferrable keys whose tables the apply changes as
// declared. A row that the plan deletes, which the action updates first,
// commits too. A row that the plan does not show, in a declared table and in
// one that is not declared, stops the apply, and the line of the table names
// the key; so do rows that the plan points at another referenced row beside
// rows that the action changes, a row with NULL in a column of the key,
// which references no row, and a row of a key of the table to itself, which
// one statement writes before its action runs. Such a row whose column of
// the key the declaration does not hold commits, since the action finds it
// after that statement still, and so does one whose referenced row another
// action changes in a statement of its own, before the update of the table,
// as in issue 221: the column of the key changed before that update. Without
// --allow-delete, the row to delete that the action updates is left in
// place and gives no room, and the apply stops.
//
// The cases of issue 220 stop, each beside a write beyond the plan, and
// leave the rows as they were: rows that SET DEFAULT writes as declared, a
// reached row that a trigger before the update of the referenced table
// deletes, a row that two keys reach, a column of the key that rounds the
// new value to the declared one, and a row that the update of the plan
// writes before the action, in a cycle of deferrable keys. Without the
// column of the key in the declaration, the update of the plan leaves the
// key as it is in that cycle, and the cascade writes the row again after it:
// the apply commits. A reached row to delete that a trigger deletes after
// the action updates it gives no room, as the deletion of the apply does not
// delete it, so the apply stops, beside nothing beyond the plan (issue 241,
// item 1): by the counts, it cannot be told from a row that a trigger
// deletes before the action, beside another write beyond the plan.
//
// Two keys of one column, and two keys that share a column through a table
// whose cascade comes into the row by the second key, count once, as the
// action of the second key finds no row, for a row as declared, a row
// written again, and a row to delete: each stops beside a trigger that
// writes once, and the first commits without it. Two keys that share a
// column that no action changes each count: the apply commits, and stops
// beside a trigger that writes once. In a cycle of deferrable keys, a
// cascade that comes into the row through a third table, before the update
// of the table of the row, which writes the row again, wrote the row before
// that update, so the row gives 1, and the apply commits (issue 241, item
// 5), as it does with the rest of the row as stored. Two keys of the table
// to itself, whose columns another key of the table writes in one update,
// through a referenced row that only an action changes, so that it reaches
// no row that the apply can tell, give the row 1 for that write: the apply
// commits, and stops beside a trigger that writes once. One write of a
// trigger that changes the columns of two keys of the table to itself gives
// the row 1, and stops beside a write of another row; one that changes the
// columns of two keys that share a column, which the order counts once,
// gives nothing, and stops so too. So do one write of a trigger, and one of
// a volatile default that the insert of the apply evaluates, that change the
// column of a key that the order counts and a column of a key of the table
// to itself: the order gives the row 1, and the note nothing. A row that the
// order counts a key for, and that the action of a key of the table to
// itself writes early too, gets nothing from the note, and stops an apply
// that does what its plan shows. A key that holds the match key of the
// table, whose cascade moves a row that the insert of the apply puts back at
// its key, counts for the row by the order, and stops beside a write of
// another row. The note reads the match key and the version of the row
// alone: an event trigger that renames a column of a key, or changes its
// type, when the apply creates the pick of the update leaves it as it is,
// and the apply commits. Beside a row that the plan does not show, the
// change of type rewrites the table after the save of the versions, and the
// apply stops (ADR-0090), while a change to a type that needs no rewrite
// commits. An update of a reached row that an exception block
// of an event trigger rolls back counts, and leaves the row in its version:
// the row gives nothing, and the apply stops.
// A trigger that deletes a reached row and inserts it again gives it another
// version without an update: the row gives 1, but the deletion beyond the
// plan stops the apply. A trigger before the update of the referenced table
// that writes the reached row first takes the room of the action, which then
// finds no row, and the apply commits, but stops beside a write of another
// row. In a tree whose rows an update can move, a reached row to delete that
// a trigger deletes, beside a row that it inserts and the deletion of the
// apply deletes in its place, gives its room to that pair, which counts as
// an update: the apply commits, with the tables as declared, and stops
// beside one more update.
//
// These limits of the bounds hold, and the check of the versions of the
// rows that the plan does not show (ADR-0090) stops the apply where such a
// row takes the room that they leave. A row that two keys reach, whose
// column of the second key a trigger before the update of the first action
// writes, has 1 update, and the allowance counts 2 keys: a write of another
// row takes the room, and the check stops the apply (issue 240, item 1), as
// it does where that row is in a partition that the declaration does not
// name. Where the settings name the table, the check leaves its tree out,
// and the apply commits. A row that a trigger inserts, and updates in the
// room, is no row of the save, and the apply commits; so does an update of
// another row that an exception block rolls back, which takes the room and
// leaves the row in its version, and a row that ON DELETE SET NULL writes as
// the plan shows. An update of another row by an event trigger before the
// first write, also one that an exception block rolls back, and one at the
// start of the save itself, is in the counts that the save stores, and the
// apply stops. Where the second key is a key of the table to itself, which
// the order does not count, or shares a column with the first, the apply
// stops by the bounds. A write beyond the plan beside a reached row whose
// update of the action a trigger before it skips (item 2), and beside one
// write of a trigger that changes the columns of two keys of separate groups
// that the order counts, before their actions (item 5), stops by the check.
// Two keys that
// share a column, whose action that leaves the column as it is runs first,
// and two whose SET DEFAULT writes the value that the shared column holds,
// write the row twice, and the keys count once: the note adds nothing to a
// row that the order counts, so an apply that does what its plan shows stops
// (issue 241, items 2 and 4). So does an apply whose two keys of the table
// to itself both had an action write the row before the update of the table:
// the note gives the row 1. Three keys, of which one shares a column with
// each of the others, write the row twice where the first action changes the
// column of the second: the keys count once, the note adds nothing, and an
// apply that does what its plan shows stops. A trigger that writes, before
// the update of the table, a reached row that the order of the updates gives
// nothing, as a row of a key of the table to itself, or of a key of a cycle
// whose referencing table the apply updates first, takes the 1 of the row,
// in a column of the key or in another column: the apply commits where it
// stopped before, and stops beside a write of another row. Where the row is
// one that the plan updates, the check does not read it, and the write of a
// column that the declaration does not name commits (issue 243, item 1). An
// event trigger that rewrites the table, as ALTER TABLE ... TYPE ... USING
// does, can give a reached row another version without an update that the
// counts show: the row gives 1, and an update of another row beyond the plan
// fits in it (issue 243, item 2), but the check finds the table rewritten
// after the save, and the apply stops. It stops without that update too, as
// for any rewrite after the save, also one that changes no value, and
// CLUSTER of a table in the order that it has, while a change of type that
// needs no rewrite commits. Where no version that no one sees stands before
// the row, the rewrite puts it back at its place, and the apply stops by the
// bounds. In a tree whose rows an update can move, a reached row to delete
// of two keys of separate groups gives room 2, and the pair of a deletion
// and an insertion that a trigger makes takes 1: an update of another row
// fits in the rest, and so does a deletion of another row that the trigger
// inserts again, but the check stops the apply (item 4). So does one beside
// two keys that share a column, whose referenced column a trigger of the
// referenced table changes, which the declaration does not name: the plan
// does not show that the cascade changes the shared column, and the keys
// count twice, where without that change the apply stops by the bounds (item
// 3).
//
// A reached row that the action leaves as declared gives no room either:
// its one update, the action, stands for the update of the plan, which
// finds the row so. A trigger that writes beyond the plan as many rows as
// the action writes stops the apply, with CASCADE, with SET NULL where the
// declaration holds NULL in the key, with SET DEFAULT where it holds the
// default, and with a key of two columns. Without the trigger, the apply
// commits, and prints the updates that found their rows written. A row that
// the action writes and the update of the plan writes again for another
// column, or after SET NULL or SET DEFAULT for a declared value, gives
// room, and so does one whose column of the key the declaration does not
// hold.
//
// A key whose columns have different collations commits. Where one of them
// is nondeterministic, which PostgreSQL 18 refuses, the read finds the rows
// that the action reaches by the collation by which the action finds them:
// that of the column of the key for CASCADE, and that of the referenced
// column for SET NULL. A row that the cascade writes as declared in the
// collation of the column of the key gives no room.
func TestApplyCountsTheActionsOnUpdate(t *testing.T) {
	const currency = `CREATE SCHEMA m; CREATE SCHEMA sales;
		CREATE TABLE m.currency (id int PRIMARY KEY, iso text NOT NULL UNIQUE);
		CREATE TABLE sales.price (id int PRIMARY KEY, currency_iso text REFERENCES m.currency (iso) ON UPDATE {action}, amount int);
		INSERT INTO m.currency VALUES (1, 'JPY'), (2, 'USD');`
	const prices = `SELECT string_agg(iso, ' ' ORDER BY id) FROM m.currency
		UNION ALL SELECT string_agg(id || '/' || COALESCE(currency_iso, 'NULL') || '/' || amount, ' ' ORDER BY id) FROM sales.price`
	currencyTables := []declaration.Table{csvTable("m", "currency", "id", "iso"), csvTable("sales", "price", "id", "currency_iso", "amount")}
	sync := map[declaration.TableName]config.Table{tn("sales", "price"): {Mode: config.ModeSync}}
	type actionCase struct {
		name, schema, rows string
		files              map[string]string
		tables             []declaration.Table
		settings           map[declaration.TableName]config.Table
		// unplanned holds the tables of allow_unplanned_changes.
		unplanned   []declaration.TableName
		allowDelete bool
		// refusedSince is the first major version of PostgreSQL that refuses
		// the schema, or 0.
		refusedSince int
		// wantErr is the error of an apply that stops, and wantRows the rows
		// after an apply that commits, with wantUpdated rows updated and
		// wantUneven the writes that found fewer rows, and wantPrinted, when
		// it is set, what the apply prints after the commit.
		wantErr, wantRows, wantUneven, wantPrinted string
		wantUpdated                                int
	}
	// replacedError is the error of the read of the check of the versions
	// where the name app.b_old finds another table than the root that the
	// save read.
	const replacedError = "read the rows that the plan does not show and the transaction of the apply wrote: " +
		"the name app.b_old finds another table than the one whose rows the save read: " +
		"the read finds table app.b_old, a table whose rows the apply checks, by its name, and the transaction of the apply renamed the table, " +
		"moved it to another schema, or dropped it after its first write, as a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger can, " +
		"or it or another session renamed the schema of the table, so nothing was written: find what renames, moves, or drops table app.b_old, or renames schema app, " +
		"among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, " +
		"which the temporary tables of the apply fire, and change it"
	// twoKeysUnshown is the line of the check of the versions for row 99 of
	// app.b, which a trigger writes in the room that b_second leaves.
	const twoKeysUnshown = `1 row that the plan does not show, within the updates that foreign keys "b_first_fkey" (ON UPDATE CASCADE) and ` +
		`"b_second_fkey" (ON UPDATE CASCADE) can make: the database counted 2 updates, and the plan allows from 0 to 2`
	cases := []actionCase{
		{
			name: "two declared tables that change together", schema: currency + "INSERT INTO sales.price VALUES (1, 'JPY', 100);", rows: prices,
			files:  map[string]string{"m/currency.csv": "id,iso\n1,JPN\n2,USD\n", "sales/price.csv": "id,currency_iso,amount\n1,JPN,200\n"},
			tables: currencyTables, wantRows: "[[JPN USD] [1/JPN/200]]", wantUpdated: 2, wantUneven: "[]",
		},
		{
			name: "a row of a declared table that the plan does not show", rows: prices,
			schema: currency + "INSERT INTO sales.price VALUES (1, 'JPY', 100), (2, 'JPY', 5);",
			files:  map[string]string{"m/currency.csv": "id,iso\n1,JPN\n2,USD\n", "sales/price.csv": "id,currency_iso,amount\n1,JPN,200\n"},
			tables: currencyTables,
			wantErr: onUpdateError("sales.price", `3 updates in the transaction of the apply, which foreign key "price_currency_iso_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 1 to 2"),
		},
		{
			name: "a row of a table that is not declared", rows: prices,
			schema: currency + `INSERT INTO sales.price VALUES (1, 'JPY', 100);
				CREATE TABLE sales.note (id int PRIMARY KEY, currency_iso text REFERENCES m.currency (iso) ON UPDATE CASCADE);
				INSERT INTO sales.note VALUES (1, 'JPY');`,
			files:  map[string]string{"m/currency.csv": "id,iso\n1,JPN\n2,USD\n", "sales/price.csv": "id,currency_iso,amount\n1,JPN,200\n"},
			tables: currencyTables,
			wantErr: onUpdateError("sales.note", `1 update in the transaction of the apply, which foreign key "note_currency_iso_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan has 0"),
		},
	}
	for _, action := range []string{"CASCADE", "SET NULL"} {
		// The plan points rows 1 to 3 at another currency, and the action
		// changes rows 4 to 6, which it does not show: the rows that the plan
		// updates reference no row that it changes.
		cases = append(cases, actionCase{
			name: "rows that the plan points at another referenced row, beside rows of " + action, rows: prices,
			schema: strings.ReplaceAll(currency, "{action}", action) + `INSERT INTO m.currency VALUES (3, 'EUR');
				INSERT INTO sales.price VALUES (1, 'EUR', 100), (2, 'EUR', 100), (3, 'EUR', 100), (4, 'JPY', 5), (5, 'JPY', 6), (6, 'JPY', 7);`,
			files: map[string]string{
				"m/currency.csv":  "id,iso\n1,JPN\n2,USD\n3,EUR\n",
				"sales/price.csv": "id,currency_iso,amount\n1,USD,100\n2,USD,100\n3,USD,100\n",
			},
			tables: currencyTables,
			wantErr: onUpdateError("sales.price", `6 updates in the transaction of the apply, which foreign key "price_currency_iso_fkey" (ON UPDATE `+action+`) can make, `+
				"and the plan has 3"),
		})
	}
	for _, amount := range []string{"200", "100"} {
		// Row 2 is a row to delete that references the currency that the
		// plan changes: the cascade updates it before the deletion.
		schema := currency + "INSERT INTO sales.price VALUES (1, 'JPY', 100), (2, 'JPY', 5);"
		files := map[string]string{"m/currency.csv": "id,iso\n1,JPN\n2,USD\n", "sales/price.csv": "id,currency_iso,amount\n1,JPN," + amount + "\n"}
		uneven, updated := "[]", 2
		if amount == "100" {
			uneven, updated = "[{sales.price update 0 1}]", 1
		}
		cases = append(cases, actionCase{
			name: "a row that the plan deletes and the action updates first, with the amount " + amount, schema: schema, rows: prices,
			files: files, tables: currencyTables, settings: sync, allowDelete: true,
			wantRows: "[[JPN USD] [1/JPN/" + amount + "]]", wantUpdated: updated, wantUneven: uneven,
		})
		// Left in place, row 2 gives no room. With the amount 200, the
		// cascade and the update of the plan write row 1, and the cascade
		// writes row 2. With the amount 100, the cascade writes row 1 as
		// declared, which gives no room either, and row 2.
		line := `3 updates in the transaction of the apply, which foreign key "price_currency_iso_fkey" (ON UPDATE CASCADE) can make, ` +
			"and the plan allows from 1 to 2"
		if amount == "100" {
			line = `2 updates in the transaction of the apply, which foreign key "price_currency_iso_fkey" (ON UPDATE CASCADE) can make, ` +
				"and the plan allows from 0 to 1"
		}
		cases = append(cases, actionCase{
			name: "a row to delete that the action updates, left in place, with the amount " + amount, schema: schema, rows: prices,
			files: files, tables: currencyTables, settings: sync, wantErr: onUpdateError("sales.price", line),
		})
	}
	// The collation k.ci takes A for a. The trigger cat_touch updates row 99
	// of k.label, which the declaration does not hold, once, a write beyond
	// the plan.
	const nondeterministic = `CREATE SCHEMA k;
		CREATE COLLATION k.ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false);`
	const touchLabel = `CREATE FUNCTION k.touch() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN UPDATE k.label SET label = label WHERE id = 99; RETURN NULL; END $$;
		CREATE TRIGGER cat_touch AFTER UPDATE ON k.cat FOR EACH ROW EXECUTE FUNCTION k.touch();`
	const labels = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM k.cat
		UNION ALL SELECT string_agg(id || '/' || COALESCE(cat_code, 'NULL') || '/' || label, ' ' ORDER BY id) FROM k.label`
	labelTables := []declaration.Table{csvTable("k", "cat", "id", "code"), csvTable("k", "label", "id", "cat_code", "label")}
	cases = append(cases,
		actionCase{
			name: "a key of two columns",
			schema: `CREATE SCHEMA m; CREATE SCHEMA sales;
				CREATE TABLE m.region (id int PRIMARY KEY, country text NOT NULL, code text NOT NULL, UNIQUE (country, code));
				CREATE TABLE sales.shop (id int PRIMARY KEY, country text, code text, name text,
					FOREIGN KEY (country, code) REFERENCES m.region (country, code) ON UPDATE CASCADE);
				INSERT INTO m.region VALUES (1, 'JP', 'K1'), (2, 'US', 'K1');
				INSERT INTO sales.shop VALUES (1, 'JP', 'K1', 'a'), (2, 'US', 'K1', 'b');`,
			rows: `SELECT string_agg(country || code, ' ' ORDER BY id) FROM m.region
				UNION ALL SELECT string_agg(id || '/' || country || code || '/' || name, ' ' ORDER BY id) FROM sales.shop`,
			files: map[string]string{
				"m/region.csv":   "id,country,code\n1,JP,K2\n2,US,K1\n",
				"sales/shop.csv": "id,country,code,name\n1,JP,K2,A\n2,US,K1,b\n",
			},
			tables:   []declaration.Table{csvTable("m", "region", "id", "country", "code"), csvTable("sales", "shop", "id", "country", "code", "name")},
			wantRows: "[[JPK2 USK1] [1/JPK2/A 2/USK1/b]]", wantUpdated: 2, wantUneven: "[]",
		},
		actionCase{
			// Row 2 holds NULL in a column of the key, so it references no
			// row, and its update is no row that the action reaches.
			name: "a row with NULL in a column of the key",
			schema: `CREATE SCHEMA m; CREATE SCHEMA sales;
				CREATE TABLE m.region (id int PRIMARY KEY, country text NOT NULL, code text NOT NULL, UNIQUE (country, code));
				CREATE TABLE sales.shop (id int PRIMARY KEY, country text, code text,
					FOREIGN KEY (country, code) REFERENCES m.region (country, code) ON UPDATE CASCADE);
				INSERT INTO m.region VALUES (1, 'JP', 'K1');
				INSERT INTO sales.shop VALUES (1, 'JP', 'K1'), (2, 'JP', NULL);`,
			rows: `SELECT string_agg(country || code, ' ' ORDER BY id) FROM m.region
				UNION ALL SELECT string_agg(id || '/' || country || COALESCE(code, 'NULL'), ' ' ORDER BY id) FROM sales.shop`,
			files:  map[string]string{"m/region.csv": "id,country,code\n1,JP,K2\n", "sales/shop.csv": "id,country,code\n2,JP,K2\n"},
			tables: []declaration.Table{csvTable("m", "region", "id", "country", "code"), csvTable("sales", "shop", "id", "country", "code")},
			wantErr: onUpdateError("sales.shop", `2 updates in the transaction of the apply, which foreign key "shop_country_code_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan has 1"),
		},
		actionCase{
			name: "keys whose columns have other types than the referenced columns",
			schema: `CREATE SCHEMA m; CREATE SCHEMA sales;
				CREATE TABLE m.category (id int PRIMARY KEY, no int NOT NULL UNIQUE, code text NOT NULL UNIQUE);
				CREATE TABLE sales.item (id int PRIMARY KEY, category_no bigint REFERENCES m.category (no) ON UPDATE CASCADE,
					category_code varchar(10) REFERENCES m.category (code) ON UPDATE CASCADE, name text);
				INSERT INTO m.category VALUES (1, 1, 'a');
				INSERT INTO sales.item VALUES (1, 1, 'a', 'x');`,
			rows: `SELECT string_agg(no || '/' || code, ' ' ORDER BY id) FROM m.category
				UNION ALL SELECT string_agg(id || '/' || category_no || '/' || category_code || '/' || name, ' ' ORDER BY id) FROM sales.item`,
			files: map[string]string{"m/category.csv": "id,no,code\n1,10,b\n", "sales/item.csv": "id,category_no,category_code,name\n1,10,b,y\n"},
			tables: []declaration.Table{
				csvTable("m", "category", "id", "no", "code"), csvTable("sales", "item", "id", "category_no", "category_code", "name"),
			},
			wantRows: "[[10/b] [1/10/b/y]]", wantUpdated: 2, wantUneven: "[]",
		},
		actionCase{
			// The middle rows of m.rate reference m.currency, and the rows of
			// sales.quote reference them in turn: the plan updates each.
			name: "a chain of two keys whose middle rows the plan updates",
			schema: `CREATE SCHEMA m; CREATE SCHEMA sales;
				CREATE TABLE m.currency (id int PRIMARY KEY, iso text NOT NULL UNIQUE);
				CREATE TABLE m.rate (id int PRIMARY KEY, currency_iso text UNIQUE REFERENCES m.currency (iso) ON UPDATE CASCADE, rate int);
				CREATE TABLE sales.quote (id int PRIMARY KEY, rate_iso text REFERENCES m.rate (currency_iso) ON UPDATE CASCADE, amount int);
				INSERT INTO m.currency VALUES (1, 'JPY');
				INSERT INTO m.rate VALUES (1, 'JPY', 1);
				INSERT INTO sales.quote VALUES (1, 'JPY', 100);`,
			rows: `SELECT string_agg(iso, ' ') FROM m.currency UNION ALL SELECT string_agg(currency_iso || '/' || rate, ' ') FROM m.rate
				UNION ALL SELECT string_agg(rate_iso || '/' || amount, ' ') FROM sales.quote`,
			files: map[string]string{
				"m/currency.csv": "id,iso\n1,JPN\n", "m/rate.csv": "id,currency_iso,rate\n1,JPN,2\n", "sales/quote.csv": "id,rate_iso,amount\n1,JPN,200\n",
			},
			tables: []declaration.Table{
				csvTable("m", "currency", "id", "iso"), csvTable("m", "rate", "id", "currency_iso", "rate"), csvTable("sales", "quote", "id", "rate_iso", "amount"),
			},
			wantRows: "[[JPN] [JPN/2] [JPN/200]]", wantUpdated: 3, wantUneven: "[]",
		},
		actionCase{
			// One statement updates rows 1 and 2, and the cascade, which runs
			// after it, finds row 2 holding its declared parent already: row 2
			// gives no room for the cascade into row 3, which the plan does
			// not show.
			name: "a key of the table to itself",
			schema: `CREATE SCHEMA m;
				CREATE TABLE m.category (id int PRIMARY KEY, code text NOT NULL UNIQUE, parent_code text REFERENCES m.category (code) ON UPDATE CASCADE, label text);
				INSERT INTO m.category VALUES (1, 'a', NULL, 'A'), (2, 'b', 'a', 'B'), (3, 'c', 'a', 'C');`,
			rows:   `SELECT string_agg(id || '/' || code || '/' || COALESCE(parent_code, 'NULL') || '/' || label, ' ' ORDER BY id) FROM m.category`,
			files:  map[string]string{"m/category.csv": "id,code,parent_code,label\n1,x,,A\n2,b,x,B2\n"},
			tables: []declaration.Table{csvTable("m", "category", "id", "code", "parent_code", "label")},
			wantErr: onUpdateError("m.category", `3 updates in the transaction of the apply, which foreign key "category_parent_code_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan has 2"),
		},
		actionCase{
			// Issue 221: the cascade from e.p writes row 1 of e.r in a
			// statement of its own, and the cascade of the key of e.r to
			// itself then writes row 2, which the update of the plan writes
			// again for its note. The order of the updates gives the row
			// nothing, and right before that update, the table holds row 2 in
			// another version than at the first write: the row gives 1, and
			// the apply commits.
			name: "a key of the table to itself whose referenced row another action changes",
			schema: `CREATE SCHEMA e;
				CREATE TABLE e.p (id int PRIMARY KEY, x text NOT NULL UNIQUE);
				CREATE TABLE e.r (id int PRIMARY KEY, code text UNIQUE REFERENCES e.p (x) ON UPDATE CASCADE,
					parent_code text REFERENCES e.r (code) ON UPDATE CASCADE, note text);
				INSERT INTO e.p VALUES (1, 'a');
				INSERT INTO e.r VALUES (1, 'a', NULL, 'n'), (2, NULL, 'a', 'n');`,
			rows: `SELECT string_agg(id || '/' || x, ' ' ORDER BY id) FROM e.p
				UNION ALL SELECT string_agg(id || '/' || COALESCE(code, 'NULL') || '/' || COALESCE(parent_code, 'NULL') || '/' || note, ' ' ORDER BY id) FROM e.r`,
			files:    map[string]string{"e/p.csv": "id,x\n1,b\n", "e/r.csv": "id,code,parent_code,note\n1,b,,n\n2,,b,m\n"},
			tables:   []declaration.Table{csvTable("e", "p", "id", "x"), csvTable("e", "r", "id", "code", "parent_code", "note")},
			wantRows: "[[1/b] [1/b/NULL/n 2/NULL/b/m]]", wantUpdated: 2, wantUneven: "[{e.r update 1 2}]",
		},
		actionCase{
			// A trigger before the update of m.currency deletes row 1, a row
			// to delete that the action reaches, and updates row 3, which the
			// plan does not show. The deletion of the apply does not delete
			// row 1, so the row gives no room, and the update of row 3 stops
			// the apply.
			name: "a reached row that a trigger deletes before the action runs, beside a write beyond the plan",
			schema: currency + `INSERT INTO sales.price VALUES (1, 'JPY', 100), (2, 'JPY', 5), (3, 'USD', 7);
				CREATE FUNCTION m.drop_one() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN DELETE FROM sales.price WHERE id = 1; UPDATE sales.price SET amount = amount WHERE id = 3; RETURN NEW; END $$;
				CREATE TRIGGER currency_drop_one BEFORE UPDATE ON m.currency FOR EACH ROW EXECUTE FUNCTION m.drop_one();`,
			rows:     prices,
			files:    map[string]string{"m/currency.csv": "id,iso\n1,JPN\n2,USD\n", "sales/price.csv": "id,currency_iso,amount\n2,JPN,5\n3,USD,7\n"},
			tables:   currencyTables,
			settings: sync, allowDelete: true,
			wantErr: onUpdateError("sales.price", `2 updates in the transaction of the apply, which foreign key "price_currency_iso_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 0 to 1"),
		},
		actionCase{
			// The two collations take the same values for equal, and a
			// comparison of a value of one column with a value of the other
			// needs one of them.
			name: "a key whose columns have different collations",
			schema: `CREATE SCHEMA k;
				CREATE TABLE k.cat (id int PRIMARY KEY, code text COLLATE "C" UNIQUE);
				CREATE TABLE k.label (id int PRIMARY KEY, cat_code text COLLATE "POSIX" REFERENCES k.cat (code) ON UPDATE CASCADE, label text);
				INSERT INTO k.cat VALUES (1, 'a');
				INSERT INTO k.label VALUES (1, 'a', 'x');`,
			rows:     labels,
			files:    map[string]string{"k/cat.csv": "id,code\n1,b\n", "k/label.csv": "id,cat_code,label\n1,b,x\n"},
			tables:   labelTables,
			wantRows: "[[1/b] [1/b/x]]", wantUpdated: 1, wantUneven: "[{k.label update 0 1}]",
		},
		actionCase{
			// PostgreSQL 15 to 17 take a key whose columns have different
			// collations where one is nondeterministic, and 18 refuses it.
			// CASCADE finds the referencing rows by the collation of the
			// column of the key, which tells A from a: it does not write row
			// 1, which the update of the plan writes, so the row gives no
			// room, and the trigger, which writes row 99 beyond the plan,
			// stops the apply.
			name: "a key whose referenced column has a nondeterministic collation, beside a trigger",
			schema: nondeterministic + `CREATE TABLE k.cat (id int PRIMARY KEY, code text COLLATE k.ci UNIQUE);
				CREATE TABLE k.label (id int PRIMARY KEY, cat_code text COLLATE "C" REFERENCES k.cat (code) ON UPDATE CASCADE, label text);
				INSERT INTO k.cat VALUES (1, 'a');
				INSERT INTO k.label VALUES (1, 'A', 'x'), (2, 'a', 'x'), (99, NULL, 'z');` + touchLabel,
			rows:         labels,
			files:        map[string]string{"k/cat.csv": "id,code\n1,b\n", "k/label.csv": "id,cat_code,label\n1,b,y\n2,b,x\n"},
			tables:       labelTables,
			refusedSince: 18,
			wantErr: onUpdateError("k.label", `3 updates in the transaction of the apply, which foreign key "label_cat_code_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 1 to 2"),
		},
		actionCase{
			// SET NULL finds the referencing rows by the collation of the
			// referenced column where that collation is nondeterministic, so
			// it writes row 1, which holds A, and the update of the plan
			// writes the row again for its label: the row gives room.
			name: "a key whose referenced column has a nondeterministic collation, with SET NULL",
			schema: nondeterministic + `CREATE TABLE k.cat (id int PRIMARY KEY, code text COLLATE k.ci UNIQUE);
				CREATE TABLE k.label (id int PRIMARY KEY, cat_code text COLLATE "C" REFERENCES k.cat (code) ON UPDATE SET NULL, label text);
				INSERT INTO k.cat VALUES (1, 'a');
				INSERT INTO k.label VALUES (1, 'A', 'x'), (2, 'a', 'x');`,
			rows:         labels,
			files:        map[string]string{"k/cat.csv": "id,code\n1,b\n", "k/label.csv": "id,cat_code,label\n1,,y\n2,,x\n"},
			tables:       labelTables,
			refusedSince: 18,
			wantRows:     "[[1/b] [1/NULL/y 2/NULL/x]]", wantUpdated: 2, wantUneven: "[{k.label update 1 2}]",
		},
		actionCase{
			// CASCADE finds row 1, which holds A and references row 2 of
			// k.cat, by the collation of the column of the key, which takes A
			// for a, and writes b into it. The plan updates the row for its
			// label, and the update writes A back with it: the row gives room.
			name: "a key whose column has a nondeterministic collation",
			schema: nondeterministic + `CREATE TABLE k.cat (id int PRIMARY KEY, code text COLLATE "C" UNIQUE);
				CREATE TABLE k.label (id int PRIMARY KEY, cat_code text COLLATE k.ci REFERENCES k.cat (code) ON UPDATE CASCADE, label text);
				INSERT INTO k.cat VALUES (1, 'a'), (2, 'A');
				INSERT INTO k.label VALUES (1, 'A', 'x'), (2, 'a', 'x');`,
			rows:         labels,
			files:        map[string]string{"k/cat.csv": "id,code\n1,b\n2,A\n", "k/label.csv": "id,cat_code,label\n1,A,y\n2,b,x\n"},
			tables:       labelTables,
			refusedSince: 18,
			wantRows:     "[[1/b 2/A] [1/A/y 2/b/x]]", wantUpdated: 2, wantUneven: "[{k.label update 1 2}]",
		},
		actionCase{
			// The cascade writes b into row 1 of k.label, which the collation
			// of k.label.cat_code takes for the declared B: the update of the
			// plan finds the row as declared, so it gives no room, and the
			// trigger stops the apply.
			name: "a key whose column has a nondeterministic collation, beside a trigger",
			schema: nondeterministic + `CREATE TABLE k.cat (id int PRIMARY KEY, code text COLLATE "C" UNIQUE);
				CREATE TABLE k.label (id int PRIMARY KEY, cat_code text COLLATE k.ci REFERENCES k.cat (code) ON UPDATE CASCADE, label text);
				INSERT INTO k.cat VALUES (1, 'a');
				INSERT INTO k.label VALUES (1, 'a', 'x'), (99, NULL, 'z');` + touchLabel,
			rows:         labels,
			files:        map[string]string{"k/cat.csv": "id,code\n1,b\n", "k/label.csv": "id,cat_code,label\n1,B,x\n"},
			tables:       labelTables,
			refusedSince: 18,
			wantErr: onUpdateError("k.label", `2 updates in the transaction of the apply, which foreign key "label_cat_code_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 0 to 1"),
		},
		actionCase{
			// The declaration of f.label leaves out the column of the key: the
			// cascade writes row 1, and the update of the plan writes it again
			// for its label.
			name: "a reached row whose column of the key the declaration does not hold",
			schema: `CREATE SCHEMA f;
				CREATE TABLE f.cat (id int PRIMARY KEY, code text UNIQUE);
				CREATE TABLE f.label (id int PRIMARY KEY, cat_code text REFERENCES f.cat (code) ON UPDATE CASCADE, label text);
				INSERT INTO f.cat VALUES (1, 'a');
				INSERT INTO f.label VALUES (1, 'a', 'x');`,
			rows: `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM f.cat
				UNION ALL SELECT string_agg(id || '/' || cat_code || '/' || label, ' ' ORDER BY id) FROM f.label`,
			files:    map[string]string{"f/cat.csv": "id,code\n1,b\n", "f/label.csv": "id,label\n1,y\n"},
			tables:   []declaration.Table{csvTable("f", "cat", "id", "code"), csvTable("f", "label", "id", "label")},
			wantRows: "[[1/b] [1/b/y]]", wantUpdated: 2, wantUneven: "[]",
		},
	)
	// The declaration gives row 1 of app.a the code y, and rows 1 and 2 of
	// app.b, which reference it, the code y too. The trigger b_touch updates
	// row 99 of app.b, which the declaration does not hold, once for each
	// update that leaves the note as it is, as each update of the action
	// does: a write beyond the plan as large as the writes of the action.
	const slack = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int PRIMARY KEY, a_code text DEFAULT 'z' REFERENCES app.a (code) ON UPDATE {action}, note text);
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO app.b VALUES (1, 'x', 'n'), (2, 'x', 'n'), (99, 'z', 'n');`
	const touch = `CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN UPDATE app.b SET note = note || '+' WHERE id = 99; RETURN NULL; END $$;
		CREATE TRIGGER b_touch AFTER UPDATE ON app.b FOR EACH ROW
			WHEN (OLD.note IS NOT DISTINCT FROM NEW.note) EXECUTE FUNCTION app.touch();`
	const slackRows = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(id || '/' || COALESCE(a_code, 'NULL') || '/' || note, ' ' ORDER BY id) FROM app.b`
	slackTables := []declaration.Table{csvTable("app", "a", "id", "code"), csvTable("app", "b", "id", "a_code", "note")}
	slackFiles := func(b string) map[string]string {
		return map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/b.csv": "id,a_code,note\n" + b}
	}
	const wroteAsDeclared = "\nApplied: 0 inserted, 1 updated, 0 deleted.\n" +
		"Fewer than planned: 2 rows to update of app.b held their declared values already, after the other writes of the apply.\n"
	// Row 1 of app.b references row 1 of app.a through two keys, and the
	// declaration gives row 1 of app.a the code y. The trigger b_touch,
	// which the action of the first key fires, updates row 99 once.
	const twoKeys = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int PRIMARY KEY, first text REFERENCES app.a (code) ON UPDATE CASCADE,
			second text REFERENCES app.a (code) ON UPDATE CASCADE, note text);
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO app.b VALUES (1, 'x', 'x', 'n'), (99, 'z', 'z', 'n');`
	const twoKeysTouch = `CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN UPDATE app.b SET note = note || '+' WHERE id = 99; RETURN NULL; END $$;
		CREATE TRIGGER b_touch AFTER UPDATE OF first ON app.b FOR EACH ROW
			WHEN (OLD.first IS DISTINCT FROM NEW.first) EXECUTE FUNCTION app.touch();`
	// The trigger b_second, before the update of the action of the first
	// key, writes the new code into the column of the second key too, so the
	// action of the second key finds no row: row 1 has 1 update, where the
	// allowance counts 2, which leaves room 1. touchWith is a trigger, like
	// b_touch, that runs body once, in the update of the first action.
	const twoKeysSecond = `CREATE FUNCTION app.second() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN NEW.second := NEW.first; RETURN NEW; END $$;
		CREATE TRIGGER b_second BEFORE UPDATE OF first ON app.b FOR EACH ROW
			WHEN (OLD.first IS DISTINCT FROM NEW.first) EXECUTE FUNCTION app.second();`
	touchWith := func(body string) string {
		return `CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN ` + body + ` RETURN NULL; END $$;
			CREATE TRIGGER b_touch AFTER UPDATE OF first ON app.b FOR EACH ROW
				WHEN (OLD.first IS DISTINCT FROM NEW.first) EXECUTE FUNCTION app.touch();`
	}
	// eventWith is an event trigger that runs body once, at event of the
	// first creation of a table from a query in the apply for which
	// condition holds: before the first write where the event is
	// ddl_command_end and the condition holds for any such table, as for the
	// temporary tables of the declared rows, and after the save of the
	// versions where it holds for a record (atRecord). It sets a setting of
	// the transaction, so that body runs once also where it rolls its write
	// back. A setting that a transaction set before reads as empty, not as
	// NULL.
	eventWith := func(event, condition, body string) string {
		return `CREATE FUNCTION public.early() RETURNS event_trigger LANGUAGE plpgsql AS $$
			BEGIN IF COALESCE(current_setting('test.early', true), '') = '' AND ` + condition + ` THEN
				PERFORM set_config('test.early', 'done', true); ` + body + ` END IF; END $$;
			CREATE EVENT TRIGGER early ON ` + event + ` WHEN TAG IN ('CREATE TABLE AS') EXECUTE FUNCTION public.early();`
	}
	// atRecord holds at the end of the creation of a record of the allowance,
	// the temporary table with a column "deleted", after the save.
	const atRecord = `EXISTS (SELECT FROM pg_catalog.pg_event_trigger_ddl_commands() AS c JOIN pg_catalog.pg_attribute AS a ON a.attrelid = c.objid
		WHERE a.attname = 'deleted' AND NOT a.attisdropped)`
	// twoKeysParts is app.b of twoKeys, partitioned, of which the
	// declaration names the partition app.b_one, with the rows of
	// twoKeysPartsRows and the files of twoKeysPartsFiles.
	const twoKeysParts = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int, part text, first text REFERENCES app.a (code) ON UPDATE CASCADE,
			second text REFERENCES app.a (code) ON UPDATE CASCADE, note text, PRIMARY KEY (id, part)) PARTITION BY LIST (part);
		CREATE TABLE app.b_one PARTITION OF app.b FOR VALUES IN ('one');
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO app.b VALUES (1, 'one', 'x', 'x', 'n');`
	const twoKeysPartsRows = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(concat_ws('/', id, part, first, second, note), ' ' ORDER BY id) FROM app.b`
	twoKeysPartsFiles := map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/b_one.csv": "id,part,first,second,note\n1,one,y,y,n\n"}
	twoKeysPartsTables := []declaration.Table{csvTable("app", "a", "id", "code"), csvTable("app", "b_one", "id", "part", "first", "second", "note")}
	// twoKeysTwo is app.b of twoKeys, partitioned, with row 99 in the
	// partition app.b_two, which the declaration does not name, and the files
	// of twoKeysPartsFiles: the check of the versions reads app.b_one alone,
	// and holds app.b_two to no update and no deletion (ADR-0091).
	const twoKeysTwo = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int, part text, first text REFERENCES app.a (code) ON UPDATE CASCADE,
			second text REFERENCES app.a (code) ON UPDATE CASCADE, note text, PRIMARY KEY (id, part)) PARTITION BY LIST (part);
		CREATE TABLE app.b_one PARTITION OF app.b FOR VALUES IN ('one');
		CREATE TABLE app.b_two PARTITION OF app.b FOR VALUES IN ('two');
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO app.b VALUES (1, 'one', 'x', 'x', 'n'), (99, 'two', 'z', 'z', 'n');`
	// twoKeysOld is twoKeysParts with the partition app.b_old, whose row 99
	// the declaration of twoKeysOldFiles holds as it is stored, so that
	// app.b_old is a root of the check that the plan does not write, which
	// the read finds by its name (ADR-0091). twoKeysOldRows reads the rows by
	// the partitions, not by the top.
	const twoKeysOld = twoKeysParts + `CREATE TABLE app.b_old PARTITION OF app.b FOR VALUES IN ('old');
		INSERT INTO app.b_old VALUES (99, 'old', 'z', 'z', 'n');`
	const twoKeysOldRows = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(concat_ws('/', id, part, first, second, note), ' ' ORDER BY id) FROM (SELECT * FROM app.b_one UNION ALL SELECT * FROM app.b_old) AS b`
	twoKeysOldFiles := map[string]string{
		"app/a.csv": "id,code\n1,y\n2,z\n", "app/b_one.csv": "id,part,first,second,note\n1,one,y,y,n\n", "app/b_old.csv": "id,part,first,second,note\n99,old,z,z,n\n",
	}
	twoKeysOldTables := []declaration.Table{
		csvTable("app", "a", "id", "code"), csvTable("app", "b_old", "id", "part", "first", "second", "note"), csvTable("app", "b_one", "id", "part", "first", "second", "note"),
	}
	// twoKeysOwner is twoKeysTwo with a column owner, whose foreign key of
	// app.b_two to app.a sets row 77 of app.b_two to NULL where an apply of
	// mode sync deletes row 3 of app.a. twoKeysOwnerRows reads the owners
	// too.
	const twoKeysOwner = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int, part text, first text REFERENCES app.a (code) ON UPDATE CASCADE,
			second text REFERENCES app.a (code) ON UPDATE CASCADE, note text, owner int, PRIMARY KEY (id, part)) PARTITION BY LIST (part);
		CREATE TABLE app.b_one PARTITION OF app.b FOR VALUES IN ('one');
		CREATE TABLE app.b_two PARTITION OF app.b FOR VALUES IN ('two');
		ALTER TABLE app.b_two ADD FOREIGN KEY (owner) REFERENCES app.a (id) ON DELETE SET NULL;
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z'), (3, 'w');
		INSERT INTO app.b VALUES (1, 'one', 'x', 'x', 'n', NULL), (77, 'two', 'z', 'z', 'n', 3), (99, 'two', 'z', 'z', 'n', NULL);`
	const twoKeysOwnerRows = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(concat_ws('/', id, part, first, second, note, owner), ' ' ORDER BY id) FROM app.b`
	// rewriteTwoError is the error of the check of the versions for app.b of
	// twoKeysTwo, a partition of which a command rewrote after the first
	// write of the apply.
	rewriteTwoError := "table app.b: the transaction of the apply rewrote the table, or a partition of it, after its first write, " +
		"as CLUSTER, TRUNCATE, ALTER TABLE ... SET TABLESPACE, and an ALTER TABLE that changes the type of a column can, " +
		"so the apply cannot tell whether it changed rows that the plan does not show\n" + countsUnclear + countsCauses + findTable + countsRewriteStep + nameIt("{settings}", "app.b")
	// twoKeysOutside is the line of the check of the versions for row 99 of
	// app.b_two, which a trigger writes in the room that b_second leaves.
	const twoKeysOutside = `1 update in partition app.b_two in the transaction of the apply, where the plan shows no row, within the updates that foreign keys ` +
		`"b_first_fkey" (ON UPDATE CASCADE) and "b_second_fkey" (ON UPDATE CASCADE) can make: the database counted 2 updates, and the plan allows from 0 to 2`
	const twoKeysRows = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(id || '/' || first || '/' || second || '/' || note, ' ' ORDER BY id) FROM app.b`
	twoKeysTables := []declaration.Table{csvTable("app", "a", "id", "code"), csvTable("app", "b", "id", "first", "second", "note")}
	twoKeysFiles := func(note string) map[string]string {
		return map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/b.csv": "id,first,second,note\n1,y,y," + note + "\n"}
	}
	// app.a and app.b reference each other through deferrable keys, and the
	// declaration gives row 1 of each the code y, and row 1 of app.a the
	// note m.
	const cycle = `CREATE SCHEMA app;
		CREATE TABLE app.b (id int PRIMARY KEY, code text NOT NULL UNIQUE, a_id int);
		CREATE TABLE app.a (id int PRIMARY KEY, b_code text REFERENCES app.b (code) ON UPDATE CASCADE DEFERRABLE, note text, v text);
		ALTER TABLE app.b ADD FOREIGN KEY (a_id) REFERENCES app.a (id) DEFERRABLE;
		INSERT INTO app.b VALUES (1, 'x', NULL), (2, 'z', NULL);
		INSERT INTO app.a VALUES (1, 'x', 'n', ''), (99, 'z', 'n', '');`
	const cycleRows = `SELECT string_agg(id || '/' || COALESCE(b_code, 'NULL') || '/' || note || '/' || v, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.b`
	cycleFiles := map[string]string{"app/a.csv": "id,b_code,note\n1,y,m\n", "app/b.csv": "id,code\n1,y\n2,z\n"}
	cycleTables := []declaration.Table{csvTable("app", "a", "id", "b_code", "note"), csvTable("app", "b", "id", "code")}
	// m.cat and s.item are partitioned, and the key references a unique key
	// of m.cat that holds the column by which it is partitioned. The
	// declaration gives row 1 of m.cat the code y, and leaves out row 4 of
	// s.item.
	const partitioned = `CREATE SCHEMA m; CREATE SCHEMA s;
		CREATE TABLE m.cat (id int, grp text, code text NOT NULL, PRIMARY KEY (id, grp), UNIQUE (grp, code)) PARTITION BY LIST (grp);
		CREATE TABLE m.cat_a PARTITION OF m.cat FOR VALUES IN ('a');
		CREATE TABLE m.cat_b PARTITION OF m.cat FOR VALUES IN ('b');
		CREATE TABLE s.item (id int, region text, grp text, code text, note text, PRIMARY KEY (id, region),
			FOREIGN KEY (grp, code) REFERENCES m.cat (grp, code) ON UPDATE CASCADE) PARTITION BY LIST (region);
		CREATE TABLE s.item_eu PARTITION OF s.item FOR VALUES IN ('eu');
		CREATE TABLE s.item_us PARTITION OF s.item FOR VALUES IN ('us');
		INSERT INTO m.cat VALUES (1, 'a', 'x'), (2, 'b', 'x');
		INSERT INTO s.item VALUES (1, 'eu', 'a', 'x', 'n'), (2, 'us', 'a', 'x', 'n'), (3, 'eu', 'b', 'x', 'n'), (4, 'us', 'b', 'x', 'n');`
	const partitionedRows = `SELECT string_agg(id || '/' || grp || '/' || code, ' ' ORDER BY id) FROM m.cat
		UNION ALL SELECT string_agg(id || '/' || region || '/' || grp || '/' || code || '/' || note, ' ' ORDER BY id) FROM s.item`
	// The deferrable keys of app.b and app.c make a cycle, and the code of
	// app.c references app.a.
	const chain = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.c (id int PRIMARY KEY, code text NOT NULL UNIQUE REFERENCES app.a (code) ON UPDATE CASCADE, b_id int);
		CREATE TABLE app.b (id int PRIMARY KEY, c_code text REFERENCES app.c (code) ON UPDATE CASCADE DEFERRABLE, note text);
		ALTER TABLE app.c ADD FOREIGN KEY (b_id) REFERENCES app.b (id) DEFERRABLE;
		INSERT INTO app.a VALUES (1, 'x');
		INSERT INTO app.c VALUES (1, 'x', NULL);
		INSERT INTO app.b VALUES (1, 'x', 'n');`
	const chainRows = `SELECT string_agg(id || '/' || code, ' ') FROM app.a UNION ALL SELECT string_agg(id || '/' || code, ' ') FROM app.c
		UNION ALL SELECT string_agg(id || '/' || c_code || '/' || note, ' ') FROM app.b`
	chainFiles := func(b string) map[string]string {
		return map[string]string{"app/a.csv": "id,code\n1,y\n", "app/c.csv": "id,code\n1,y\n", "app/b.csv": "id,c_code,note\n" + b}
	}
	chainTables := []declaration.Table{csvTable("app", "a", "id", "code"), csvTable("app", "c", "id", "code"), csvTable("app", "b", "id", "c_code", "note")}
	// The trigger a_first, which the update of row 1 of app.a fires, writes
	// row 1 of app.b before the action of its key runs.
	const firstWrite = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int PRIMARY KEY, a_code text REFERENCES app.a (code) ON UPDATE CASCADE, note text, v text DEFAULT '');
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO app.b VALUES (1, 'x', 'n'), (99, 'z', 'n');
		CREATE FUNCTION app.first() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN UPDATE app.b SET a_code = 'z' WHERE id = 1; RETURN NEW; END $$;
		CREATE TRIGGER a_first BEFORE UPDATE ON app.a FOR EACH ROW WHEN (OLD.code = 'x') EXECUTE FUNCTION app.first();`
	const firstWriteRows = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(id || '/' || a_code || '/' || note || '/' || v, ' ' ORDER BY id) FROM app.b`
	firstWriteFiles := map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/b.csv": "id,a_code,note\n1,y,n\n"}
	// The partitions of app.b split it by a_code, which the key holds, so an
	// update can move a row between them. The trigger a_swap, which the
	// update of row 1 of app.a fires, deletes row 2 of app.b and inserts row
	// 50.
	const moved = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int NOT NULL, a_code text NOT NULL REFERENCES app.a (code) ON UPDATE CASCADE, note text,
			PRIMARY KEY (id, a_code)) PARTITION BY LIST (a_code);
		CREATE TABLE app.b_x PARTITION OF app.b FOR VALUES IN ('x');
		CREATE TABLE app.b_rest PARTITION OF app.b DEFAULT;
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO app.b VALUES (1, 'z', 'n'), (2, 'x', 'n'), (99, 'z', 'n');
		CREATE FUNCTION app.swap() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN DELETE FROM app.b WHERE id = 2; INSERT INTO app.b VALUES (50, 'z', 'n'); RETURN NEW; END $$;
		CREATE TRIGGER a_swap BEFORE UPDATE ON app.a FOR EACH ROW WHEN (OLD.code = 'x') EXECUTE FUNCTION app.swap();`
	const movedRows = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(id || '/' || a_code || '/' || note, ' ' ORDER BY id) FROM app.b`
	movedFiles := map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/b.csv": "id,a_code,note\n1,z,m\n99,z,n\n"}
	movedTables := []declaration.Table{csvTable("app", "a", "id", "code"), csvTable("app", "b", "id", "a_code", "note")}
	// The same tree, whose rows also reference app.c through a key of its
	// own, which shares no column with the other one. The trigger a_swap
	// also updates row 99 once.
	const movedTwo = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.c (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int NOT NULL, a_code text NOT NULL REFERENCES app.a (code) ON UPDATE CASCADE,
			c_code text REFERENCES app.c (code) ON UPDATE CASCADE, note text, v text DEFAULT '', PRIMARY KEY (id, a_code)) PARTITION BY LIST (a_code);
		CREATE TABLE app.b_x PARTITION OF app.b FOR VALUES IN ('x');
		CREATE TABLE app.b_rest PARTITION OF app.b DEFAULT;
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO app.c VALUES (1, 'u'), (2, 'w');
		INSERT INTO app.b (id, a_code, c_code, note) VALUES (1, 'z', 'w', 'n'), (2, 'x', 'u', 'n'), (99, 'z', 'w', 'n');
		CREATE FUNCTION app.swap() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN DELETE FROM app.b WHERE id = 2; INSERT INTO app.b (id, a_code, c_code, note) VALUES (50, 'z', 'w', 'n');
				UPDATE app.b SET v = v || '+' WHERE id = 99; RETURN NEW; END $$;
		CREATE TRIGGER a_swap BEFORE UPDATE ON app.a FOR EACH ROW WHEN (OLD.code = 'x') EXECUTE FUNCTION app.swap();`
	const movedTwoRows = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.c
		UNION ALL SELECT string_agg(concat_ws('/', id, a_code, c_code, note, v), ' ' ORDER BY id) FROM app.b`
	movedTwoFiles := map[string]string{
		"app/a.csv": "id,code\n1,y\n2,z\n", "app/c.csv": "id,code\n1,u2\n2,w\n", "app/b.csv": "id,a_code,c_code,note\n1,z,w,m\n99,z,w,n\n",
	}
	movedTwoTables := []declaration.Table{csvTable("app", "a", "id", "code"), csvTable("app", "c", "id", "code"), csvTable("app", "b", "id", "a_code", "c_code", "note")}
	// Two keys of app.b share a_code. The declaration of app.ab does not
	// name its code, and changes its sub; that of app.at changes t, and not
	// the code. The trigger ab_recode, which the update of app.ab fires,
	// runs body.
	recode := func(body string) string {
		return `CREATE SCHEMA app;
		CREATE TABLE app.ab (id int PRIMARY KEY, code text NOT NULL, sub text NOT NULL, UNIQUE (code, sub));
		CREATE TABLE app.at (id int PRIMARY KEY, code text NOT NULL, t text NOT NULL, UNIQUE (code, t));
		CREATE TABLE app.b (id int PRIMARY KEY, a_code text, sub text, t text, note text, v text DEFAULT '',
			CONSTRAINT b_ab FOREIGN KEY (a_code, sub) REFERENCES app.ab (code, sub) ON UPDATE CASCADE,
			CONSTRAINT b_at FOREIGN KEY (a_code, t) REFERENCES app.at (code, t) ON UPDATE CASCADE);
		INSERT INTO app.ab VALUES (1, 'x', 's');
		INSERT INTO app.at VALUES (1, 'x', 'u'), (2, 'y', 'u');
		INSERT INTO app.b VALUES (1, 'x', 's', 'u', 'n'), (99, NULL, NULL, NULL, 'n');
		CREATE FUNCTION app.recode() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN ` + body + ` RETURN NEW; END $$;
		CREATE TRIGGER ab_recode BEFORE UPDATE ON app.ab FOR EACH ROW WHEN (OLD.code = 'x') EXECUTE FUNCTION app.recode();`
	}
	const recodeRows = `SELECT string_agg(id || '/' || code || '/' || sub, ' ' ORDER BY id) FROM app.ab
		UNION ALL SELECT string_agg(id || '/' || code || '/' || t, ' ' ORDER BY id) FROM app.at
		UNION ALL SELECT string_agg(concat_ws('/', id, a_code, sub, t, note, v), ' ' ORDER BY id) FROM app.b`
	recodeFiles := map[string]string{"app/ab.csv": "id,sub\n1,s2\n", "app/at.csv": "id,code,t\n1,x,u2\n2,y,u\n", "app/b.csv": "id,note\n1,m\n"}
	recodeTables := []declaration.Table{csvTable("app", "ab", "id", "sub"), csvTable("app", "at", "id", "code", "t"), csvTable("app", "b", "id", "note")}
	// Two keys of app.b hold a_code. The declaration gives row 1 of app.a
	// the code y. The trigger b_touch, which an update of row 1 that changes
	// a_code fires, updates row 99 once.
	const sharedKeys = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int PRIMARY KEY, a_code text, note text, v text DEFAULT '',
			CONSTRAINT b_first FOREIGN KEY (a_code) REFERENCES app.a (code) ON UPDATE CASCADE,
			CONSTRAINT b_second FOREIGN KEY (a_code) REFERENCES app.a (code) ON UPDATE CASCADE);
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO app.b VALUES (1, 'x', 'n'), (99, 'z', 'n');`
	const sharedTouch = `CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN UPDATE app.b SET v = v || '+' WHERE id = 99; RETURN NULL; END $$;
		CREATE TRIGGER b_touch AFTER UPDATE OF a_code ON app.b FOR EACH ROW
			WHEN (OLD.a_code IS DISTINCT FROM NEW.a_code AND NEW.id <> 99) EXECUTE FUNCTION app.touch();`
	const sharedKeysRows = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(id || '/' || a_code || '/' || note || '/' || v, ' ' ORDER BY id) FROM app.b`
	sharedKeysFiles := map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/b.csv": "id,a_code,note\n1,y,n\n"}
	sharedKeysTables := []declaration.Table{csvTable("app", "a", "id", "code"), csvTable("app", "b", "id", "a_code", "note")}
	// b_one references app.a, and b_two references app.ab, whose code
	// references app.a in turn: the two keys share a_code.
	const throughKeys = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.ab (id int PRIMARY KEY, code text NOT NULL REFERENCES app.a (code) ON UPDATE CASCADE, sub text NOT NULL, UNIQUE (code, sub));
		CREATE TABLE app.b (id int PRIMARY KEY, a_code text, sub text, note text, v text DEFAULT '',
			CONSTRAINT b_one FOREIGN KEY (a_code) REFERENCES app.a (code) ON UPDATE CASCADE,
			CONSTRAINT b_two FOREIGN KEY (a_code, sub) REFERENCES app.ab (code, sub) ON UPDATE CASCADE);
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO app.ab VALUES (1, 'x', 's'), (2, 'z', 's');
		INSERT INTO app.b VALUES (1, 'x', 's', 'n'), (99, 'z', 's', 'n');`
	const throughKeysRows = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(id || '/' || code || '/' || sub, ' ' ORDER BY id) FROM app.ab
		UNION ALL SELECT string_agg(id || '/' || a_code || '/' || sub || '/' || note || '/' || v, ' ' ORDER BY id) FROM app.b`
	throughKeysFiles := func(b string) map[string]string {
		return map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/ab.csv": "id,code,sub\n1,y,s\n2,z,s\n", "app/b.csv": "id,a_code,sub,note\n" + b}
	}
	throughKeysTables := []declaration.Table{
		csvTable("app", "a", "id", "code"), csvTable("app", "ab", "id", "code", "sub"), csvTable("app", "b", "id", "a_code", "sub", "note"),
	}
	// Two keys of app.b share region, and the declaration changes the code
	// of a product and of a store that row 1 references.
	const regionKeys = `CREATE SCHEMA app;
		CREATE TABLE app.product (id int PRIMARY KEY, region text NOT NULL, code text NOT NULL, UNIQUE (region, code));
		CREATE TABLE app.store (id int PRIMARY KEY, region text NOT NULL, code text NOT NULL, UNIQUE (region, code));
		CREATE TABLE app.b (id int PRIMARY KEY, region text, product_code text, store_code text, note text, v text DEFAULT '',
			CONSTRAINT b_product FOREIGN KEY (region, product_code) REFERENCES app.product (region, code) ON UPDATE CASCADE,
			CONSTRAINT b_store FOREIGN KEY (region, store_code) REFERENCES app.store (region, code) ON UPDATE CASCADE);
		INSERT INTO app.product VALUES (1, 'jp', 'p'), (2, 'jp', 'q');
		INSERT INTO app.store VALUES (1, 'jp', 's'), (2, 'jp', 't');
		INSERT INTO app.b VALUES (1, 'jp', 'p', 's', 'n'), (99, 'jp', 'q', 't', 'n');`
	const regionKeysRows = `SELECT string_agg(id || '/' || region || '/' || code, ' ' ORDER BY id) FROM app.product
		UNION ALL SELECT string_agg(id || '/' || region || '/' || code, ' ' ORDER BY id) FROM app.store
		UNION ALL SELECT string_agg(id || '/' || region || '/' || product_code || '/' || store_code || '/' || note || '/' || v, ' ' ORDER BY id) FROM app.b`
	regionKeysFiles := map[string]string{
		"app/product.csv": "id,region,code\n1,jp,p2\n2,jp,q\n", "app/store.csv": "id,region,code\n1,jp,s2\n2,jp,t\n",
		"app/b.csv": "id,region,product_code,store_code,note\n1,jp,p2,s2,n\n",
	}
	regionKeysTables := []declaration.Table{
		csvTable("app", "product", "id", "region", "code"), csvTable("app", "store", "id", "region", "code"),
		csvTable("app", "b", "id", "region", "product_code", "store_code", "note"),
	}
	// Two keys of app.b share s. The declaration gives row 1 of app.p the y
	// y1, row 1 of app.q the s s1 and the x x1, and row 1 of app.b all three.
	const pq = `CREATE SCHEMA app;
		CREATE TABLE app.p (id int PRIMARY KEY, s text NOT NULL, y text NOT NULL, UNIQUE (s, y));
		CREATE TABLE app.q (id int PRIMARY KEY, s text NOT NULL, x text NOT NULL, UNIQUE (s, x));
		CREATE TABLE app.b (id int PRIMARY KEY, s text, x text, y text, note text,
			CONSTRAINT b_p FOREIGN KEY (s, y) REFERENCES app.p (s, y) ON UPDATE CASCADE,
			CONSTRAINT b_q FOREIGN KEY (s, x) REFERENCES app.q (s, x) ON UPDATE CASCADE);
		INSERT INTO app.p VALUES (1, 's0', 'y0');
		INSERT INTO app.q VALUES (1, 's0', 'x0');
		INSERT INTO app.b VALUES (1, 's0', 'x0', 'y0', 'n');`
	const pqRows = `SELECT string_agg(id || '/' || s || '/' || y, ' ' ORDER BY id) FROM app.p UNION ALL SELECT string_agg(id || '/' || s || '/' || x, ' ') FROM app.q
		UNION ALL SELECT string_agg(id || '/' || s || '/' || x || '/' || y || '/' || note, ' ') FROM app.b`
	pqFiles := map[string]string{
		"app/p.csv": "id,s,y\n1,s0,y1\n2,s1,y1\n", "app/q.csv": "id,s,x\n1,s1,x1\n", "app/b.csv": "id,s,x,y,note\n1,s1,x1,y1,n\n",
	}
	pqTables := []declaration.Table{csvTable("app", "p", "id", "s", "y"), csvTable("app", "q", "id", "s", "x"), csvTable("app", "b", "id", "s", "x", "y", "note")}
	// Row 2 of m.category references row 1, whose code the declaration
	// changes. The trigger category_repoint, which an insert into m.category
	// fires, points row 2 at row 3, which the declaration adds.
	const repoint = `CREATE SCHEMA m;
		CREATE TABLE m.category (id int PRIMARY KEY, code text NOT NULL UNIQUE, parent_code text REFERENCES m.category (code) ON UPDATE CASCADE, label text);
		INSERT INTO m.category VALUES (1, 'a', NULL, 'A'), (2, 'b', 'a', 'B'), (9, 'z', NULL, 'Z');
		CREATE FUNCTION m.repoint() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN UPDATE m.category SET parent_code = 'c' WHERE id = 2; RETURN NULL; END $$;
		CREATE TRIGGER category_repoint AFTER INSERT ON m.category FOR EACH ROW EXECUTE FUNCTION m.repoint();`
	const repointRows = `SELECT string_agg(id || '/' || code || '/' || COALESCE(parent_code, 'NULL') || '/' || label, ' ' ORDER BY id) FROM m.category`
	repointFiles := map[string]string{"m/category.csv": "id,code,parent_code,label\n1,x,,A\n2,b,x,B2\n3,c,,C\n"}
	repointTables := []declaration.Table{csvTable("m", "category", "id", "code", "parent_code", "label")}
	// The function app.first, which the trigger a_first runs before the
	// update of row 1 of app.a, makes the write {write}. Row 2 of app.b
	// references row 1 of app.a by b_a, which the order of the updates
	// counts, and row 1 of app.b by b_self, the key of the table to itself.
	const bothColumns = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int PRIMARY KEY, code text UNIQUE,
			a_code text CONSTRAINT b_a REFERENCES app.a (code) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED,
			parent text CONSTRAINT b_self REFERENCES app.b (code) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED, note text, v text DEFAULT '');
		INSERT INTO app.a VALUES (1, 'x');
		INSERT INTO app.b (id, code, a_code, parent, note) VALUES (1, 'k', NULL, NULL, 'n'), (2, NULL, 'x', 'k', 'n'), (99, NULL, NULL, NULL, 'n');
		CREATE FUNCTION app.first() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN {write} RETURN NEW; END $$;
		CREATE TRIGGER a_first BEFORE UPDATE ON app.a FOR EACH ROW WHEN (OLD.code = 'x') EXECUTE FUNCTION app.first();`
	const bothColumnsRows = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(concat_ws('/', id, code, a_code, parent, note, v), ' ' ORDER BY id) FROM app.b`
	bothColumnsFiles := map[string]string{"app/a.csv": "id,code\n1,y\n", "app/b.csv": "id,code,a_code,parent,note\n1,k2,,,n\n2,,y,k2,m\n"}
	bothColumnsTables := []declaration.Table{csvTable("app", "a", "id", "code"), csvTable("app", "b", "id", "code", "a_code", "parent", "note")}
	// app.b and app.c make a cycle of deferrable keys, so the apply writes
	// them by their names. The trigger b_repoint, which the insert of row 2
	// of app.b fires, points row 1 at row 2 of app.c, and makes the write
	// {write}.
	const repointCycle = `CREATE SCHEMA app;
		CREATE TABLE app.c (id int PRIMARY KEY, code text NOT NULL UNIQUE, b_id int);
		CREATE TABLE app.b (id int PRIMARY KEY, c_code text REFERENCES app.c (code) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED, note text, v text DEFAULT '');
		ALTER TABLE app.c ADD FOREIGN KEY (b_id) REFERENCES app.b (id) DEFERRABLE;
		INSERT INTO app.c VALUES (1, 'x', NULL), (2, 'w', NULL);
		INSERT INTO app.b (id, c_code, note) VALUES (1, 'x', 'n'), (99, NULL, 'n');
		CREATE FUNCTION app.repoint() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN UPDATE app.b SET c_code = 'w' WHERE id = 1; {write} RETURN NULL; END $$;
		CREATE TRIGGER b_repoint AFTER INSERT ON app.b FOR EACH ROW EXECUTE FUNCTION app.repoint();`
	const repointCycleRows = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.c
		UNION ALL SELECT string_agg(concat_ws('/', id, c_code, note, v), ' ' ORDER BY id) FROM app.b`
	repointCycleFiles := map[string]string{"app/c.csv": "id,code\n1,y\n2,w\n", "app/b.csv": "id,c_code,note\n1,y,m\n2,,n\n"}
	repointCycleTables := []declaration.Table{csvTable("app", "c", "id", "code"), csvTable("app", "b", "id", "c_code", "note")}
	// The schema of issue 221, and event triggers that rename parent_code
	// of e.r, and that change its type, at the first creation of a temporary
	// table from a query after the update of e.p.
	const issue221Schema = `CREATE SCHEMA e;
		CREATE TABLE e.p (id int PRIMARY KEY, x text NOT NULL UNIQUE);
		CREATE TABLE e.r (id int PRIMARY KEY, code text UNIQUE REFERENCES e.p (x) ON UPDATE CASCADE,
			parent_code text REFERENCES e.r (code) ON UPDATE CASCADE, note text);
		INSERT INTO e.p VALUES (1, 'a');
		INSERT INTO e.r VALUES (1, 'a', NULL, 'n'), (2, NULL, 'a', 'n');`
	const renamer = `CREATE FUNCTION public.ren() RETURNS event_trigger LANGUAGE plpgsql AS $$
		BEGIN IF EXISTS (SELECT FROM e.p WHERE x = 'b') AND EXISTS (SELECT FROM information_schema.columns
			WHERE table_schema = 'e' AND table_name = 'r' AND column_name = 'parent_code')
		THEN ALTER TABLE e.r RENAME COLUMN parent_code TO pc; END IF; END $$;
		CREATE EVENT TRIGGER ren ON ddl_command_end WHEN TAG IN ('CREATE TABLE AS') EXECUTE FUNCTION public.ren();`
	const retyper = `CREATE FUNCTION public.ret() RETURNS event_trigger LANGUAGE plpgsql AS $$
		BEGIN IF EXISTS (SELECT FROM e.p WHERE x = 'b') AND EXISTS (SELECT FROM information_schema.columns
			WHERE table_schema = 'e' AND table_name = 'r' AND column_name = 'parent_code' AND data_type = 'text')
		THEN ALTER TABLE e.r ALTER COLUMN parent_code TYPE varchar(50); END IF; END $$;
		CREATE EVENT TRIGGER ret ON ddl_command_end WHEN TAG IN ('CREATE TABLE AS') EXECUTE FUNCTION public.ret();`
	// Row 2 of e.r references row 1 by the key of e.r to itself. Row 1 was
	// updated once (deadVersion), so a version of it that no one sees stands
	// before row 2. The event trigger rw, at the creation of the record of
	// e.r, the first temporary table with a column "deleted", runs {rewrite}.
	const rewrite = `CREATE SCHEMA e;
		CREATE TABLE e.r (id int PRIMARY KEY, code text UNIQUE,
			parent_code text CONSTRAINT r_self REFERENCES e.r (code) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED, note text);
		INSERT INTO e.r VALUES (1, 'a', NULL, 'n'), (2, NULL, 'a', 'n'), (99, NULL, NULL, 'n');
		{deadVersion}
		CREATE FUNCTION public.rw() RETURNS event_trigger LANGUAGE plpgsql AS $$
		DECLARE o oid;
		BEGIN
			SELECT objid INTO o FROM pg_event_trigger_ddl_commands() LIMIT 1;
			IF o IS NOT NULL AND EXISTS (SELECT FROM pg_catalog.pg_attribute WHERE attrelid = o AND attname = 'deleted' AND NOT attisdropped)
				AND NOT EXISTS (SELECT FROM e.r WHERE id = 99 AND note <> 'n') THEN
				{rewrite}
			END IF;
		END $$;
		CREATE EVENT TRIGGER rw ON ddl_command_end WHEN TAG IN ('CREATE TABLE AS') EXECUTE FUNCTION public.rw();`
	const deadVersion = "UPDATE e.r SET note = note WHERE id = 1;"
	const retypeParent = "ALTER TABLE e.r ALTER COLUMN parent_code TYPE text USING NULLIF(parent_code, 'a');"
	const touch99 = "UPDATE e.r SET note = note || '+' WHERE id = 99;"
	const rewriteRows = `SELECT string_agg(concat_ws('/', id, code, parent_code, note), ' ' ORDER BY id) FROM e.r`
	rewriteFiles := map[string]string{"e/r.csv": "id,code,parent_code,note\n1,b,,n\n2,,b,m\n"}
	rewriteTables := []declaration.Table{csvTable("e", "r", "id", "code", "parent_code", "note")}
	// b_mid, whose referenced columns only the cascade from app.pair
	// changes, writes c1 and c2 of row 2 of app.b in one update, which b_one
	// and b_two, keys of app.b to itself, hold. The trigger mid_touch
	// (midTouch), which the update of app.mid fires, writes row 99 of app.b.
	const mid = `CREATE SCHEMA app;
		CREATE TABLE app.pair (id int PRIMARY KEY, p1 text NOT NULL, p2 text NOT NULL, UNIQUE (p1, p2));
		CREATE TABLE app.mid (id int PRIMARY KEY, m1 text, m2 text, note text, UNIQUE (m1, m2),
			FOREIGN KEY (m1, m2) REFERENCES app.pair (p1, p2) ON UPDATE CASCADE);
		CREATE TABLE app.b (id int PRIMARY KEY, code text UNIQUE, code2 text UNIQUE, c1 text, c2 text, note text, v text DEFAULT '',
			CONSTRAINT b_one FOREIGN KEY (c1) REFERENCES app.b (code) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED,
			CONSTRAINT b_two FOREIGN KEY (c2) REFERENCES app.b (code2) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED,
			CONSTRAINT b_mid FOREIGN KEY (c1, c2) REFERENCES app.mid (m1, m2) ON UPDATE CASCADE);
		INSERT INTO app.pair VALUES (1, 'x', 'u');
		INSERT INTO app.mid VALUES (1, 'x', 'u', 'n');
		INSERT INTO app.b (id, code, code2, c1, c2, note) VALUES (1, 'x', 'u', NULL, NULL, 'n'), (2, NULL, NULL, 'x', 'u', 'n'), (99, NULL, NULL, NULL, NULL, 'n');
		CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN UPDATE app.b SET v = v || '+' WHERE id = 99; RETURN NULL; END $$;`
	const midTouch = `CREATE TRIGGER mid_touch AFTER UPDATE ON app.mid FOR EACH ROW
		WHEN (OLD.note IS DISTINCT FROM NEW.note) EXECUTE FUNCTION app.touch();`
	const midRows = `SELECT string_agg(id || '/' || p1 || '/' || p2, ' ') FROM app.pair
		UNION ALL SELECT string_agg(concat_ws('/', id, m1, m2, note), ' ') FROM app.mid
		UNION ALL SELECT string_agg(concat_ws('/', id, code, code2, c1, c2, note, v), ' ' ORDER BY id) FROM app.b`
	midFiles := map[string]string{
		"app/pair.csv": "id,p1,p2\n1,y,w\n", "app/mid.csv": "id,note\n1,m\n", "app/b.csv": "id,code,code2,c1,c2,note\n1,y,w,,,n\n2,,,y,w,m\n",
	}
	midTables := []declaration.Table{
		csvTable("app", "pair", "id", "p1", "p2"), csvTable("app", "mid", "id", "note"), csvTable("app", "b", "id", "code", "code2", "c1", "c2", "note"),
	}
	cases = append(cases,
		actionCase{
			// The action writes rows 1 and 2 as declared, and the update of
			// the plan finds them so: the 2 updates of the action stand for
			// the 2 of the plan, and the 2 of the trigger are beyond it.
			name: "rows that the action writes as declared, beside a trigger that writes as many", rows: slackRows,
			schema: slack + touch, files: slackFiles("1,y,n\n2,y,n\n"), tables: slackTables,
			wantErr: onUpdateError("app.b", `4 updates in the transaction of the apply, which foreign key "b_a_code_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 0 to 2"),
		},
		actionCase{
			name: "rows that the action writes as declared", rows: slackRows,
			schema: slack, files: slackFiles("1,y,n\n2,y,n\n"), tables: slackTables,
			wantRows: "[[1/y 2/z] [1/y/n 2/y/n 99/z/n]]", wantUpdated: 1, wantUneven: "[{app.b update 0 2}]", wantPrinted: wroteAsDeclared,
		},
		actionCase{
			// The action writes rows 1 and 2, and the update of the plan
			// writes them again for their note: 4 updates where the plan
			// shows 2.
			name: "rows that the action writes, and the update of the plan writes again", rows: slackRows,
			schema: slack, files: slackFiles("1,y,m\n2,y,m\n"), tables: slackTables,
			wantRows: "[[1/y 2/z] [1/y/m 2/y/m 99/z/n]]", wantUpdated: 3, wantUneven: "[]",
		},
		actionCase{
			name: "rows that SET NULL writes as declared, beside a trigger that writes as many", rows: slackRows,
			schema: strings.ReplaceAll(slack, "{action}", "SET NULL") + touch, files: slackFiles("1,,n\n2,,n\n"), tables: slackTables,
			wantErr: onUpdateError("app.b", `4 updates in the transaction of the apply, which foreign key "b_a_code_fkey" (ON UPDATE SET NULL) can make, `+
				"and the plan allows from 0 to 2"),
		},
		actionCase{
			// SET NULL writes NULL, and the update of the plan writes the
			// declared code: 4 updates where the plan shows 2.
			name: "rows that SET NULL writes, and the update of the plan writes again", rows: slackRows,
			schema: strings.ReplaceAll(slack, "{action}", "SET NULL"), files: slackFiles("1,y,n\n2,y,n\n"), tables: slackTables,
			wantRows: "[[1/y 2/z] [1/y/n 2/y/n 99/z/n]]", wantUpdated: 3, wantUneven: "[]",
		},
		actionCase{
			name: "rows that SET DEFAULT writes as declared, beside a trigger that writes as many", rows: slackRows,
			schema: strings.ReplaceAll(slack, "{action}", "SET DEFAULT") + touch, files: slackFiles("1,z,n\n2,z,n\n"), tables: slackTables,
			wantErr: onUpdateError("app.b", `4 updates in the transaction of the apply, which foreign key "b_a_code_fkey" (ON UPDATE SET DEFAULT) can make, `+
				"and the plan allows from 0 to 2"),
		},
		actionCase{
			// SET DEFAULT writes the default z, and the update of the plan
			// writes the declared code: 4 updates where the plan shows 2.
			name: "rows that SET DEFAULT writes, and the update of the plan writes again", rows: slackRows,
			schema: strings.ReplaceAll(slack, "{action}", "SET DEFAULT"), files: slackFiles("1,y,n\n2,y,n\n"), tables: slackTables,
			wantRows: "[[1/y 2/z] [1/y/n 2/y/n 99/z/n]]", wantUpdated: 3, wantUneven: "[]",
		},
		actionCase{
			// The action converts the text of the referenced column to
			// varchar.
			name: "rows that the action writes as declared by a key of another type, beside a trigger that writes as many", rows: slackRows,
			schema: strings.Replace(slack, "a_code text", "a_code varchar(10)", 1) + touch, files: slackFiles("1,y,n\n2,y,n\n"), tables: slackTables,
			wantErr: onUpdateError("app.b", `4 updates in the transaction of the apply, which foreign key "b_a_code_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 0 to 2"),
		},
		actionCase{
			name: "rows that the action writes as declared by a key of bigint that references int, beside a trigger that writes as many",
			schema: `CREATE SCHEMA app;
				CREATE TABLE app.a (id int PRIMARY KEY, no int NOT NULL UNIQUE);
				CREATE TABLE app.b (id int PRIMARY KEY, a_no bigint REFERENCES app.a (no) ON UPDATE CASCADE, note text);
				INSERT INTO app.a VALUES (1, 1), (2, 3);
				INSERT INTO app.b VALUES (1, 1, 'n'), (2, 1, 'n'), (99, 3, 'n');` + touch,
			rows: `SELECT string_agg(id || '/' || no, ' ' ORDER BY id) FROM app.a
				UNION ALL SELECT string_agg(id || '/' || a_no || '/' || note, ' ' ORDER BY id) FROM app.b`,
			files:  map[string]string{"app/a.csv": "id,no\n1,2\n2,3\n", "app/b.csv": "id,a_no,note\n1,2,n\n2,2,n\n"},
			tables: []declaration.Table{csvTable("app", "a", "id", "no"), csvTable("app", "b", "id", "a_no", "note")},
			wantErr: onUpdateError("app.b", `4 updates in the transaction of the apply, which foreign key "b_a_no_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 0 to 2"),
		},
		actionCase{
			// The operator of the key takes 1 mon for 30 days, and the plan
			// compares intervals by their text (ADR-0040): the cascade writes
			// 1 mon, and the update of the plan writes 30 days after it, so
			// the row gives room.
			name: "a row that the action writes with an interval that the update of the plan writes again",
			schema: `CREATE SCHEMA app;
				CREATE TABLE app.a (id int PRIMARY KEY, span interval NOT NULL UNIQUE);
				CREATE TABLE app.b (id int PRIMARY KEY, a_span interval REFERENCES app.a (span) ON UPDATE CASCADE);
				INSERT INTO app.a VALUES (1, '2 mons');
				INSERT INTO app.b VALUES (1, '2 mons');`,
			rows: `SELECT string_agg(id || '/' || span, ' ' ORDER BY id) FROM app.a
				UNION ALL SELECT string_agg(id || '/' || a_span, ' ' ORDER BY id) FROM app.b`,
			files:    map[string]string{"app/a.csv": "id,span\n1,1 mon\n", "app/b.csv": "id,a_span\n1,30 days\n"},
			tables:   []declaration.Table{csvTable("app", "a", "id", "span"), csvTable("app", "b", "id", "a_span")},
			wantRows: "[[1/1 mon] [1/30 days]]", wantUpdated: 2, wantUneven: "[]",
		},
		actionCase{
			// The declaration changes one of the two referenced columns.
			name: "rows that the action writes as declared by a key of two columns, beside a trigger that writes as many",
			schema: `CREATE SCHEMA app;
				CREATE TABLE app.region (id int PRIMARY KEY, country text NOT NULL, code text NOT NULL, UNIQUE (country, code));
				CREATE TABLE app.shop (id int PRIMARY KEY, country text, code text, note text,
					FOREIGN KEY (country, code) REFERENCES app.region (country, code) ON UPDATE CASCADE);
				INSERT INTO app.region VALUES (1, 'JP', 'K1'), (2, 'US', 'K1');
				INSERT INTO app.shop VALUES (1, 'JP', 'K1', 'n'), (2, 'JP', 'K1', 'n'), (99, 'US', 'K1', 'n');
				CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN UPDATE app.shop SET note = note || '+' WHERE id = 99; RETURN NULL; END $$;
				CREATE TRIGGER shop_touch AFTER UPDATE OF code ON app.shop FOR EACH ROW
					WHEN (OLD.code IS DISTINCT FROM NEW.code) EXECUTE FUNCTION app.touch();`,
			rows: `SELECT string_agg(country || code, ' ' ORDER BY id) FROM app.region
				UNION ALL SELECT string_agg(id || '/' || country || code || '/' || note, ' ' ORDER BY id) FROM app.shop`,
			files: map[string]string{
				"app/region.csv": "id,country,code\n1,JP,K2\n2,US,K1\n",
				"app/shop.csv":   "id,country,code,note\n1,JP,K2,n\n2,JP,K2,n\n",
			},
			tables: []declaration.Table{csvTable("app", "region", "id", "country", "code"), csvTable("app", "shop", "id", "country", "code", "note")},
			wantErr: onUpdateError("app.shop", `4 updates in the transaction of the apply, which foreign key "shop_country_code_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 0 to 2"),
		},
		actionCase{
			// Each action writes one column of row 1, and the update of the
			// plan finds the row as declared: 2 updates where the plan shows
			// 1, which the allowance holds.
			name: "a row that two keys reach, which the actions write as declared", schema: twoKeys, rows: twoKeysRows,
			files: twoKeysFiles("n"), tables: twoKeysTables,
			wantRows: "[[1/y 2/z] [1/y/y/n 99/z/z/n]]", wantUpdated: 1, wantUneven: "[{app.b update 0 1}]",
		},
		actionCase{
			name: "a row that two keys reach, which the update of the plan writes again", schema: twoKeys, rows: twoKeysRows,
			files: twoKeysFiles("m"), tables: twoKeysTables,
			wantRows: "[[1/y 2/z] [1/y/y/m 99/z/z/n]]", wantUpdated: 2, wantUneven: "[]",
		},
		actionCase{
			// The trigger b_touch, which the action of the first key fires
			// once, updates row 99 beyond the plan.
			name: "a row that two keys reach, beside a trigger that writes once", schema: twoKeys + twoKeysTouch, rows: twoKeysRows,
			files: twoKeysFiles("n"), tables: twoKeysTables,
			wantErr: onUpdateError("app.b", `3 updates in the transaction of the apply, which foreign keys "b_first_fkey" (ON UPDATE CASCADE) and "b_second_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 0 to 2"),
		},
		actionCase{
			// Issue 240, item 1: the trigger b_second, before the update of
			// the action of the first key, writes the new code into the column
			// of the second key too, so the action of the second key finds no
			// row, and the row has 1 update, not 2. The allowance counts both
			// keys, and the update of row 99 beyond the plan stays within it,
			// but the check of the versions finds row 99, which the plan does
			// not show, written, and the apply stops.
			name:   "a row that two keys reach, whose second column a trigger before the first action writes, beside a trigger that writes once",
			schema: twoKeys + twoKeysTouch + twoKeysSecond,
			rows:   twoKeysRows, files: twoKeysFiles("n"), tables: twoKeysTables,
			wantErr: unshownError("app.b", twoKeysUnshown),
		},
		actionCase{
			// The settings name app.b, so the check of the versions leaves its
			// tree out, and the update of row 99 commits in the room, as it
			// did before ADR-0090.
			name:   "a row that two keys reach, whose second column a trigger before the first action writes, beside a trigger that writes once, named in the settings",
			schema: twoKeys + twoKeysTouch + twoKeysSecond,
			rows:   twoKeysRows, files: twoKeysFiles("n"), tables: twoKeysTables, unplanned: []declaration.TableName{tn("app", "b")},
			wantRows: "[[1/y 2/z] [1/y/y/n 99/z/z/n+]]", wantUpdated: 1, wantUneven: "[{app.b update 0 1}]",
		},
		actionCase{
			// A row that a trigger inserts is no row of the save, and an
			// insertion is in no bound of the updates: the apply commits.
			name:   "a row that two keys reach, whose second column a trigger before the first action writes, beside a trigger that inserts a row",
			schema: twoKeys + twoKeysSecond + touchWith("INSERT INTO app.b VALUES (50, 'z', 'z', 'n');"),
			rows:   twoKeysRows, files: twoKeysFiles("n"), tables: twoKeysTables,
			wantRows: "[[1/y 2/z] [1/y/y/n 50/z/z/n 99/z/z/n]]", wantUpdated: 1, wantUneven: "[{app.b update 0 1}]",
		},
		actionCase{
			// The update of the row that the trigger inserted takes the room,
			// and the row is no row of the save, so the apply commits it.
			name: "a row that two keys reach, whose second column a trigger before the first action writes, beside a trigger that inserts a row and updates it",
			schema: twoKeys + twoKeysSecond +
				touchWith("INSERT INTO app.b VALUES (50, 'z', 'z', 'n'); UPDATE app.b SET note = note || '+' WHERE id = 50;"),
			rows: twoKeysRows, files: twoKeysFiles("n"), tables: twoKeysTables,
			wantRows: "[[1/y 2/z] [1/y/y/n 50/z/z/n+ 99/z/z/n]]", wantUpdated: 1, wantUneven: "[{app.b update 0 1}]",
		},
		actionCase{
			// An update of row 99 that a block of the trigger rolls back counts,
			// and takes the room, as before ADR-0090, and leaves the row in its
			// version: the check of the versions finds nothing written, and the
			// apply commits.
			name: "a row that two keys reach, whose second column a trigger before the first action writes, beside a trigger that writes once in a block that it rolls back",
			schema: twoKeys + twoKeysSecond +
				touchWith("BEGIN UPDATE app.b SET note = note || '+' WHERE id = 99; RAISE EXCEPTION 'undo'; EXCEPTION WHEN OTHERS THEN NULL; END;"),
			rows: twoKeysRows, files: twoKeysFiles("n"), tables: twoKeysTables,
			wantRows: "[[1/y 2/z] [1/y/y/n 99/z/z/n]]", wantUpdated: 1, wantUneven: "[{app.b update 0 1}]",
		},
		actionCase{
			// An event trigger updates row 99 once, at the end of the first
			// creation of a temporary table from a query, before the first
			// write: the save sees the row as it wrote it, but holds the
			// update that the database counted, and the apply stops.
			name:   "a row that two keys reach, whose second column a trigger before the first action writes, beside an event trigger that writes once before the first write",
			schema: twoKeys + twoKeysSecond + eventWith("ddl_command_end", "true", "UPDATE app.b SET note = note || '+' WHERE id = 99;"),
			rows:   twoKeysRows, files: twoKeysFiles("n"), tables: twoKeysTables,
			wantErr: earlyError("app.b", "1 update"),
		},
		actionCase{
			// An event trigger at the start of the save itself runs before
			// its scan, and the save reads the counts after it, in the same
			// statement: the apply stops.
			name: "a row that two keys reach, whose second column a trigger before the first action writes, beside an event trigger that writes once at the start of the save",
			schema: twoKeys + twoKeysSecond +
				eventWith("ddl_command_start", "current_query() LIKE '%pg_relation_filenode%'", "UPDATE app.b SET note = note || '+' WHERE id = 99;"),
			rows: twoKeysRows, files: twoKeysFiles("n"), tables: twoKeysTables,
			wantErr: earlyError("app.b", "1 update"),
		},
		actionCase{
			// A write before the first write that a block of the event
			// trigger rolls back is counted too, which the save cannot tell
			// from one that stands: the apply stops.
			name: "a row that two keys reach, whose second column a trigger before the first action writes, beside an event trigger that writes once before the first write in a block that it rolls back",
			schema: twoKeys + twoKeysSecond + eventWith("ddl_command_end", "true",
				"BEGIN UPDATE app.b SET note = note || '+' WHERE id = 99; RAISE EXCEPTION 'undo'; EXCEPTION WHEN OTHERS THEN NULL; END;"),
			rows: twoKeysRows, files: twoKeysFiles("n"), tables: twoKeysTables,
			wantErr: earlyError("app.b", "1 update"),
		},
		actionCase{
			// The same keys in a partitioned app.b, of which the declaration
			// names the partition app.b_one: the trigger writes row 99 of the
			// partition app.b_two, which it does not name, in the room. The
			// save reads app.b_one alone, and the counts of app.b_two show the
			// update, where the plan shows no row, so the apply stops
			// (ADR-0091).
			name:    "a row of a declared partition that two keys reach, whose second column a trigger before the first action writes, beside a trigger that writes a row of another partition",
			schema:  twoKeysTwo + twoKeysSecond + twoKeysTouch,
			rows:    twoKeysPartsRows,
			files:   twoKeysPartsFiles,
			tables:  twoKeysPartsTables,
			wantErr: outsideError("app.b", twoKeysOutside),
		},
		actionCase{
			// So does the same write where a block of the trigger rolls it
			// back: the counts hold it, and cannot tell it from one that
			// stands, where the check of the versions of ADR-0090 let it
			// through.
			name: "a row of a declared partition that two keys reach, whose second column a trigger before the first action writes, " +
				"beside a trigger that writes a row of another partition in a block that it rolls back",
			schema: twoKeysTwo + twoKeysSecond +
				touchWith("BEGIN UPDATE app.b SET note = note || '+' WHERE id = 99; RAISE EXCEPTION 'undo'; EXCEPTION WHEN OTHERS THEN NULL; END;"),
			rows:    twoKeysPartsRows,
			files:   twoKeysPartsFiles,
			tables:  twoKeysPartsTables,
			wantErr: outsideError("app.b", twoKeysOutside),
		},
		actionCase{
			// An event trigger at the record, after the save, empties the
			// partition app.b_two with TRUNCATE, which no count shows: the
			// check finds the partition rewritten, and the apply stops, as it
			// did where the save read the whole tree.
			name:   "a row of a declared partition that two keys reach, beside an event trigger that empties another partition after the save",
			schema: twoKeysTwo + eventWith("ddl_command_end", atRecord, "TRUNCATE app.b_two;"),
			rows:   twoKeysPartsRows, files: twoKeysPartsFiles, tables: twoKeysPartsTables,
			wantErr: rewriteTwoError,
		},
		actionCase{
			// So does one that empties app.b_three, a partition that holds no
			// row: the check reads no row outside the declared partition, so
			// it cannot tell that the partition lost none, where under
			// ADR-0090 the apply committed (ADR-0091).
			name: "a row of a declared partition that two keys reach, beside an event trigger that empties another partition that holds no row after the save",
			schema: twoKeysTwo + "CREATE TABLE app.b_three PARTITION OF app.b FOR VALUES IN ('three');" +
				eventWith("ddl_command_end", atRecord, "TRUNCATE app.b_three;"),
			rows: twoKeysPartsRows, files: twoKeysPartsFiles, tables: twoKeysPartsTables,
			wantErr: rewriteTwoError,
		},
		actionCase{
			// The deletion of row 3 of app.a sets owner of row 77 of app.b_two,
			// a partition that the declaration does not name, to NULL, as the
			// plan shows: the counts of app.b_two cannot tell that update from
			// one beyond the plan, so the check reads the tree through its
			// top, as under ADR-0090, leaves row 77 out of the save, and the
			// apply commits (ADR-0091).
			name: "a row of a declared partition that two keys reach, whose second column a trigger before the first action writes, " +
				"beside a row of another partition that ON DELETE SET NULL writes",
			schema: twoKeysOwner + twoKeysSecond, rows: twoKeysOwnerRows, files: twoKeysPartsFiles, tables: twoKeysPartsTables,
			settings: map[declaration.TableName]config.Table{tn("app", "a"): {Mode: config.ModeSync}}, allowDelete: true,
			wantRows: "[[1/y 2/z] [1/one/y/y/n 77/two/z/z/n 99/two/z/z/n]]", wantUpdated: 1, wantUneven: "[{app.b_one update 0 1}]",
		},
		actionCase{
			// So, beside the same row, a trigger that updates row 99 of
			// app.b_two in the room writes a row of the save, and the apply
			// stops.
			name: "a row of a declared partition that two keys reach, whose second column a trigger before the first action writes, " +
				"beside a row of another partition that ON DELETE SET NULL writes, and a trigger that writes another row of that partition",
			schema: twoKeysOwner + twoKeysSecond + twoKeysTouch, rows: twoKeysOwnerRows, files: twoKeysPartsFiles, tables: twoKeysPartsTables,
			settings: map[declaration.TableName]config.Table{tn("app", "a"): {Mode: config.ModeSync}}, allowDelete: true,
			wantErr: unshownError("app.b", `1 row that the plan does not show, within the updates that foreign keys "b_first_fkey" (ON UPDATE CASCADE) and `+
				`"b_second_fkey" (ON UPDATE CASCADE) can make: the database counted 3 updates, and the plan allows from 1 to 3`),
		},
		actionCase{
			// An event trigger at the record of app.b_one, after the save,
			// attaches app.b_old, with row 99, to the tree, and updates row
			// 99 in the room that b_second leaves. The save does not hold the
			// row, but the tree holds a relation that the save does not, and
			// the apply stops.
			name: "a row of a declared partition that two keys reach, whose second column a trigger before the first action writes, beside a partition that an event trigger attaches after the save and a write of its row",
			schema: twoKeysParts + `CREATE TABLE app.b_old (id int NOT NULL, part text NOT NULL, first text, second text, note text);
				INSERT INTO app.b_old VALUES (99, 'old', 'z', 'z', 'n');` + twoKeysSecond +
				eventWith("ddl_command_end", atRecord, "ALTER TABLE app.b ATTACH PARTITION app.b_old FOR VALUES IN ('old'); UPDATE app.b SET note = note || '+' WHERE id = 99;"),
			rows: twoKeysPartsRows, files: twoKeysPartsFiles, tables: twoKeysPartsTables,
			wantErr: partitionsError(),
		},
		actionCase{
			// An event trigger at the record detaches app.b_old, a partition
			// outside the declared one: the tree no longer holds a relation
			// that the save holds. The line names the change of the
			// partitions.
			name: "a row of a declared partition that two keys reach, beside a partition that an event trigger detaches after the save",
			schema: twoKeysParts + `CREATE TABLE app.b_old PARTITION OF app.b FOR VALUES IN ('old');
				INSERT INTO app.b_old VALUES (99, 'old', 'z', 'z', 'n');` +
				eventWith("ddl_command_end", atRecord, "ALTER TABLE app.b DETACH PARTITION app.b_old;"),
			rows: twoKeysPartsRows, files: twoKeysPartsFiles, tables: twoKeysPartsTables,
			wantErr: partitionsError(),
		},
		actionCase{
			// So does one that drops app.b_old, which the line does not take
			// for a rewrite.
			name: "a row of a declared partition that two keys reach, beside a partition that an event trigger drops after the save",
			schema: twoKeysParts + `CREATE TABLE app.b_old PARTITION OF app.b FOR VALUES IN ('old');
				INSERT INTO app.b_old VALUES (99, 'old', 'z', 'z', 'n');` +
				eventWith("ddl_command_end", atRecord, "DROP TABLE app.b_old;"),
			rows: twoKeysPartsRows, files: twoKeysPartsFiles, tables: twoKeysPartsTables,
			wantErr: partitionsError(),
		},
		actionCase{
			// An event trigger at the record renames app.b, the top of the
			// tree, after the save: the read finds the declared partition by
			// its name, and the top by its OID alone, so the apply commits
			// (ADR-0091).
			name: "a row of a declared partition that two keys reach, beside an event trigger that renames the top after the save",
			schema: twoKeysParts + `CREATE TABLE app.b_old PARTITION OF app.b FOR VALUES IN ('old');
				INSERT INTO app.b_old VALUES (99, 'old', 'z', 'z', 'n');` +
				eventWith("ddl_command_end", atRecord, "ALTER TABLE app.b RENAME TO b_renamed;"),
			rows: twoKeysOldRows, files: twoKeysPartsFiles, tables: twoKeysPartsTables,
			wantRows: "[[1/y 2/z] [1/one/y/y/n 99/old/z/z/n]]", wantUpdated: 1, wantUneven: "[{app.b_one update 0 1}]",
		},
		actionCase{
			// An event trigger at the record renames app.b_old, a declared
			// partition that the plan does not write, and so a root of the
			// check, after the save: the read after the writes finds the roots
			// by their names, and fails, and the error says why.
			name:   "a row of a declared partition that two keys reach, beside an event trigger that renames another declared partition after the save",
			schema: twoKeysOld + eventWith("ddl_command_end", atRecord, "ALTER TABLE app.b_old RENAME TO b_renamed;"),
			rows:   twoKeysOldRows, files: twoKeysOldFiles, tables: twoKeysOldTables,
			wantErr: `read the rows that the plan does not show and the transaction of the apply wrote: relation "app.b_old" does not exist: ` +
				"the read finds the tables app.b_old and app.b_one, tables whose rows the apply checks, by their names, and the transaction of the apply renamed one of them, " +
				"moved it to another schema, or dropped it after its first write, as a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger can, " +
				"or it or another session renamed the schema of one of them, so nothing was written: find what renames, moves, or drops one of the tables app.b_old and app.b_one, " +
				"or renames its schema, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, " +
				"which the temporary tables of the apply fire, and change it",
		},
		actionCase{
			// An event trigger at the record renames app.b_old after the save
			// and creates another table under its name: the read then finds
			// that table by the name, which the check compares with the root
			// that the save read.
			name: "a row of a declared partition that two keys reach, beside an event trigger that replaces another declared partition under its name after the save",
			schema: twoKeysOld + eventWith("ddl_command_end", atRecord,
				"ALTER TABLE app.b_old RENAME TO b_renamed; CREATE TABLE app.b_old (LIKE app.b_renamed);"),
			rows: twoKeysOldRows, files: twoKeysOldFiles, tables: twoKeysOldTables,
			wantErr: replacedError,
		},
		actionCase{
			// One that puts a view under the name of app.b_old makes the read
			// fail before it compares what the name finds, since a view has
			// no tableoid: the error says what the read does, and advises
			// running the apply again, then finding what changes the tables,
			// or naming the top in the settings.
			name: "a row of a declared partition that two keys reach, beside an event trigger that puts a view under the name of another declared partition after the save",
			schema: twoKeysOld + eventWith("ddl_command_end", atRecord,
				"ALTER TABLE app.b_old RENAME TO b_renamed; CREATE VIEW app.b_old AS SELECT * FROM app.b_renamed;"),
			rows: twoKeysOldRows, files: twoKeysOldFiles, tables: twoKeysOldTables,
			wantErr: "read the rows that the plan does not show and the transaction of the apply wrote: column u.tableoid does not exist: " +
				"it reads the tables app.b_old and app.b_one, by their names, for the check of the rows that the plan does not show, " +
				"and the transaction of the apply or another session can have changed one of the tables or its partitions since the apply began: " +
				"run the apply again, and make schema changes before an apply, not while it runs; if it stops again, " +
				"find what changes one of the tables app.b_old and app.b_one or their partitions, " +
				"among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, " +
				"which the temporary tables of the apply fire, and change it, or name table app.b in allow_unplanned_changes of {settings}, which leaves its tree out of the check",
		},
		actionCase{
			// An event trigger at the record replaces the top with another
			// partitioned table under its name, and moves the partitions to
			// it, after the save: the read finds the declared partition by
			// its name, and the tree of the top that the save read no longer
			// holds the partitions, so the apply stops with the line of the
			// partitions, where under ADR-0090 the read failed on the name of
			// the top. The updates of app.b_one count in the tree of the new
			// table, which the plan does not write, so it gets a line of its
			// own, and the example of the setting names app.b once for each
			// line.
			name: "a row of a declared partition that two keys reach, beside an event trigger that replaces the top with its partitions after the save",
			schema: twoKeysParts + `CREATE TABLE app.b_old PARTITION OF app.b FOR VALUES IN ('old');
				INSERT INTO app.b_old VALUES (99, 'old', 'z', 'z', 'n');` +
				eventWith("ddl_command_end", atRecord, `ALTER TABLE app.b DETACH PARTITION app.b_one; ALTER TABLE app.b DETACH PARTITION app.b_old;
					ALTER TABLE app.b RENAME TO b_renamed; CREATE TABLE app.b (LIKE app.b_renamed) PARTITION BY LIST (part);
					ALTER TABLE app.b ATTACH PARTITION app.b_one FOR VALUES IN ('one'); ALTER TABLE app.b ATTACH PARTITION app.b_old FOR VALUES IN ('old');`),
			rows: twoKeysPartsRows, files: twoKeysPartsFiles, tables: twoKeysPartsTables,
			wantErr: "table app.b: the transaction of the apply attached, detached, created, or dropped a partition in the tree of the table after its first write, " +
				"so the apply cannot tell whether it changed rows that the plan does not show\n" +
				"table app.b: the database counted 2 updates in the transaction of the apply, and the plan has 0\n" +
				"the database deleted or updated rows beyond the plan, and the transaction of the apply changed another table in a way that keeps the apply " +
				"from telling whether it deleted or updated rows that the plan does not show, so the apply stops before its commit: " + countsCauses + countsOnUpdate + findTables +
				", or run a command that changes the partitions of a table before or after the apply, rather than in its transaction" +
				`, or, if it changes them on purpose, name them in allow_unplanned_changes of {settings}, as allow_unplanned_changes = ["app.b", "app.b"]`,
		},
		actionCase{
			// Two checked trees: a trigger writes row 99 of app.b in the room
			// of the two keys, and an event trigger at the record detaches
			// app.c_old from the tree of the declared partition app.c_one.
			// The last line names the one other table in the singular.
			name: "a row that two keys reach, whose second column a trigger before the first action writes, beside a partition of another tree that an event trigger detaches",
			schema: twoKeys + twoKeysTouch + twoKeysSecond + `
				CREATE TABLE app.c (id int, part text, a_code text REFERENCES app.a (code) ON UPDATE CASCADE, note text, PRIMARY KEY (id, part)) PARTITION BY LIST (part);
				CREATE TABLE app.c_one PARTITION OF app.c FOR VALUES IN ('one');
				CREATE TABLE app.c_old PARTITION OF app.c FOR VALUES IN ('old');
				INSERT INTO app.c VALUES (1, 'one', 'x', 'n'), (97, 'old', 'z', 'n');` +
				eventWith("ddl_command_end", atRecord, "ALTER TABLE app.c DETACH PARTITION app.c_old;"),
			rows: twoKeysRows + " UNION ALL SELECT string_agg(concat_ws('/', id, part, a_code, note), ' ' ORDER BY id) FROM app.c",
			files: map[string]string{
				"app/a.csv": "id,code\n1,y\n2,z\n", "app/b.csv": "id,first,second,note\n1,y,y,n\n", "app/c_one.csv": "id,part,a_code,note\n1,one,y,n\n",
			},
			tables: []declaration.Table{
				csvTable("app", "a", "id", "code"), csvTable("app", "b", "id", "first", "second", "note"), csvTable("app", "c_one", "id", "part", "a_code", "note"),
			},
			wantErr: "table app.b: the transaction of the apply deleted or updated " + twoKeysUnshown + "\n" +
				"table app.c: the transaction of the apply attached, detached, created, or dropped a partition in the tree of the table after its first write, " +
				"so the apply cannot tell whether it changed rows that the plan does not show\n" +
				"the database deleted or updated rows beyond the plan, and the transaction of the apply changed another table in a way that keeps the apply " +
				"from telling whether it deleted or updated rows that the plan does not show, so the apply stops before its commit: " + countsCauses + countsOnUpdate + findTables +
				", or run a command that changes the partitions of a table before or after the apply, rather than in its transaction" +
				`, or, if it changes them on purpose, name them in allow_unplanned_changes of {settings}, as allow_unplanned_changes = ["app.b", "app.c"]`,
		},
		actionCase{
			// The deletion of row 3 of app.a sets owner of row 77 of app.b,
			// which the declaration does not hold, to NULL, as the plan
			// shows: the save leaves the row out, and the apply commits, as
			// it did before ADR-0090.
			name: "a row that two keys reach, whose second column a trigger before the first action writes, beside a row that ON DELETE SET NULL writes",
			schema: strings.Replace(twoKeys, "note text);", "note text, owner int REFERENCES app.a (id) ON DELETE SET NULL);", 1) +
				"INSERT INTO app.a VALUES (3, 'w'); INSERT INTO app.b VALUES (77, 'z', 'z', 'n', 3);" + twoKeysSecond,
			rows: `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
				UNION ALL SELECT string_agg(concat_ws('/', id, first, second, note, owner), ' ' ORDER BY id) FROM app.b`,
			files: twoKeysFiles("n"), tables: twoKeysTables,
			settings: map[declaration.TableName]config.Table{tn("app", "a"): {Mode: config.ModeSync}}, allowDelete: true,
			wantRows: "[[1/y 2/z] [1/y/y/n 77/z/z/n 99/z/z/n]]", wantUpdated: 1, wantUneven: "[{app.b update 0 1}]",
		},
		actionCase{
			// The cascade writes 2.04 into a column of numeric(10,1), which
			// stores 2.0, the declared value, so the update of the plan finds
			// the row as declared: the update of the action stands for the
			// one of the plan, and the trigger updates row 99 beyond it.
			name: "a column of the key that rounds the new value to the declared one, beside a trigger that writes once",
			schema: `CREATE SCHEMA app;
				CREATE TABLE app.a (id int PRIMARY KEY, v numeric NOT NULL UNIQUE);
				CREATE TABLE app.b (id int PRIMARY KEY, a_v numeric(10,1) REFERENCES app.a (v) ON UPDATE CASCADE, note text);
				INSERT INTO app.a VALUES (1, 1.0), (2, 2.0), (3, 9.0);
				INSERT INTO app.b VALUES (1, 1.0, 'n'), (99, 9.0, 'n');` + touch,
			rows: `SELECT string_agg(id || '/' || v, ' ' ORDER BY id) FROM app.a
				UNION ALL SELECT string_agg(id || '/' || a_v || '/' || note, ' ' ORDER BY id) FROM app.b`,
			files:  map[string]string{"app/a.csv": "id,v\n1,2.04\n2,2.0\n3,9.0\n", "app/b.csv": "id,a_v,note\n1,2.0,n\n"},
			tables: []declaration.Table{csvTable("app", "a", "id", "v"), csvTable("app", "b", "id", "a_v", "note")},
			wantErr: onUpdateError("app.b", `2 updates in the transaction of the apply, which foreign key "b_a_v_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 0 to 1"),
		},
		actionCase{
			// app.a and app.b reference each other through deferrable keys, so
			// the apply defers them, and writes app.a first, by its name. Its
			// update gives row 1 the declared code y, and the cascade of the
			// update of app.b, after it, finds no row that holds x: the row
			// gives no room, and the trigger a_touch, which the update of the
			// plan fires, updates row 99 beyond the plan.
			name: "a cycle of deferrable keys whose referencing table the apply updates first, beside a trigger that writes once",
			schema: cycle + `CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN UPDATE app.a SET v = v || '+' WHERE id = 99; RETURN NULL; END $$;
				CREATE TRIGGER a_touch AFTER UPDATE ON app.a FOR EACH ROW
					WHEN (OLD.note IS DISTINCT FROM NEW.note) EXECUTE FUNCTION app.touch();`,
			rows: cycleRows, files: cycleFiles, tables: cycleTables,
			wantErr: onUpdateError("app.a", `2 updates in the transaction of the apply, which foreign key "a_b_code_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan has 1"),
		},
		actionCase{
			name: "a cycle of deferrable keys whose tables the apply changes as declared", schema: cycle, rows: cycleRows, files: cycleFiles, tables: cycleTables,
			wantRows: "[[1/y/m/ 99/z/n/] [1/y 2/z]]", wantUpdated: 2, wantUneven: "[]",
		},
		actionCase{
			// The declaration of app.a leaves out the column of the key, so
			// the update of app.a leaves it as it is, and the cascade, after
			// it, writes row 1 again: the row gives room.
			name:   "a cycle of deferrable keys whose referencing table the apply updates first, without the column of the key",
			schema: cycle, rows: cycleRows,
			files:    map[string]string{"app/a.csv": "id,note\n1,m\n", "app/b.csv": "id,code\n1,y\n2,z\n"},
			tables:   []declaration.Table{csvTable("app", "a", "id", "note"), csvTable("app", "b", "id", "code")},
			wantRows: "[[1/y/m/ 99/z/n/] [1/y 2/z]]", wantUpdated: 2, wantUneven: "[]",
		},
		actionCase{
			// One statement updates rows 1 and 2, and the cascade, which runs
			// after it, finds row 2, whose parent the declaration leaves as it
			// is, and writes it again: the row gives room.
			name: "a key of the table to itself, whose column the declaration does not hold",
			schema: `CREATE SCHEMA m;
				CREATE TABLE m.category (id int PRIMARY KEY, code text NOT NULL UNIQUE, parent_code text REFERENCES m.category (code) ON UPDATE CASCADE, label text);
				INSERT INTO m.category VALUES (1, 'a', NULL, 'A'), (2, 'b', 'a', 'B');`,
			rows:     `SELECT string_agg(id || '/' || code || '/' || COALESCE(parent_code, 'NULL') || '/' || label, ' ' ORDER BY id) FROM m.category`,
			files:    map[string]string{"m/category.csv": "id,code,label\n1,x,A\n2,b,B2\n"},
			tables:   []declaration.Table{csvTable("m", "category", "id", "code", "label")},
			wantRows: "[[1/x/NULL/A 2/b/x/B2]]", wantUpdated: 2, wantUneven: "[]",
		},
		actionCase{
			// The cascade writes rows 1 and 2 of s.item, in two partitions,
			// and the update of the plan writes row 1 again for its note.
			name: "partitioned tables on both sides of the key", schema: partitioned, rows: partitionedRows,
			files: map[string]string{
				"m/cat.csv":  "id,grp,code\n1,a,y\n2,b,x\n",
				"s/item.csv": "id,region,grp,code,note\n1,eu,a,y,m\n2,us,a,y,n\n3,eu,b,x,n\n",
			},
			tables:   []declaration.Table{csvTable("m", "cat", "id", "grp", "code"), csvTable("s", "item", "id", "region", "grp", "code", "note")},
			wantRows: "[[1/a/y 2/b/x] [1/eu/a/y/m 2/us/a/y/n 3/eu/b/x/n 4/us/b/x/n]]", wantUpdated: 2, wantUneven: "[{s.item update 1 2}]",
		},
		actionCase{
			name: "declared partitions on both sides of the key", schema: partitioned, rows: partitionedRows,
			files: map[string]string{
				"m/cat_a.csv":   "id,grp,code\n1,a,y\n",
				"s/item_eu.csv": "id,region,grp,code,note\n1,eu,a,y,m\n3,eu,b,x,n\n",
				"s/item_us.csv": "id,region,grp,code,note\n2,us,a,y,n\n",
			},
			tables: []declaration.Table{
				csvTable("m", "cat_a", "id", "grp", "code"),
				csvTable("s", "item_eu", "id", "region", "grp", "code", "note"), csvTable("s", "item_us", "id", "region", "grp", "code", "note"),
			},
			wantRows: "[[1/a/y 2/b/x] [1/eu/a/y/m 2/us/a/y/n 3/eu/b/x/n 4/us/b/x/n]]", wantUpdated: 2, wantUneven: "[{s.item_us update 0 1}]",
		},
		actionCase{
			// The cascade writes rows 1 and 2 of s.item, in two partitions, as
			// declared, and the trigger touches row 4 beyond the plan.
			name: "partitioned tables on both sides of the key, beside a trigger that writes once",
			schema: partitioned + `CREATE FUNCTION s.touch() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN UPDATE s.item SET note = note || '+' WHERE id = 4; RETURN NULL; END $$;
				CREATE TRIGGER item_touch AFTER UPDATE ON s.item FOR EACH ROW
					WHEN (NEW.id = 1 AND OLD.code IS DISTINCT FROM NEW.code) EXECUTE FUNCTION s.touch();`,
			rows: partitionedRows,
			files: map[string]string{
				"m/cat.csv":  "id,grp,code\n1,a,y\n2,b,x\n",
				"s/item.csv": "id,region,grp,code,note\n1,eu,a,y,n\n2,us,a,y,n\n3,eu,b,x,n\n",
			},
			tables: []declaration.Table{csvTable("m", "cat", "id", "grp", "code"), csvTable("s", "item", "id", "region", "grp", "code", "note")},
			wantErr: onUpdateError("s.item", `3 updates in the transaction of the apply, which foreign key "item_grp_code_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 0 to 2"),
		},
		actionCase{
			// The cascade writes rows 1 and 2, and the trigger price_drop,
			// after the update of row 2, deletes the row, which the plan
			// deletes: the deletion of the apply does not delete it, so the
			// row gives no room, and the apply stops.
			name: "a reached row to delete that a trigger deletes after the action updates it",
			schema: currency + `INSERT INTO sales.price VALUES (1, 'JPY', 100), (2, 'JPY', 5);
				CREATE FUNCTION sales.drop_two() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN DELETE FROM sales.price WHERE id = 2; RETURN NULL; END $$;
				CREATE TRIGGER price_drop AFTER UPDATE ON sales.price FOR EACH ROW
					WHEN (OLD.id = 2 AND OLD.currency_iso IS DISTINCT FROM NEW.currency_iso) EXECUTE FUNCTION sales.drop_two();`,
			rows:     prices,
			files:    map[string]string{"m/currency.csv": "id,iso\n1,JPN\n2,USD\n", "sales/price.csv": "id,currency_iso,amount\n1,JPN,100\n"},
			tables:   currencyTables,
			settings: sync, allowDelete: true,
			wantErr: onUpdateError("sales.price", `2 updates in the transaction of the apply, which foreign key "price_currency_iso_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 0 to 1"),
		},
		actionCase{
			// Issue 240, item 2: the trigger b_skip, before an update of
			// app.b that changes the key and leaves the note, skips the row,
			// so the cascade writes nothing, and the update of the plan writes
			// row 1. The allowance counts the row, and the update of row 99
			// beyond the plan, by the trigger b_touch, stays within it, but
			// the check of the versions finds row 99 written, and the apply
			// stops.
			name: "a reached row whose update of the action a trigger skips, beside a trigger that writes once",
			schema: `CREATE SCHEMA app;
				CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
				CREATE TABLE app.b (id int PRIMARY KEY, a_code text REFERENCES app.a (code) ON UPDATE CASCADE, note text, v text);
				INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
				INSERT INTO app.b VALUES (1, 'x', 'n', ''), (99, 'z', 'n', '');
				CREATE FUNCTION app.skip() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN IF NEW.note IS NOT DISTINCT FROM OLD.note THEN RETURN NULL; END IF; RETURN NEW; END $$;
				CREATE TRIGGER b_skip BEFORE UPDATE OF a_code ON app.b FOR EACH ROW
					WHEN (OLD.a_code IS DISTINCT FROM NEW.a_code) EXECUTE FUNCTION app.skip();
				CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN UPDATE app.b SET v = v || '+' WHERE id = 99; RETURN NULL; END $$;
				CREATE TRIGGER b_touch AFTER UPDATE ON app.b FOR EACH ROW
					WHEN (OLD.note IS DISTINCT FROM NEW.note) EXECUTE FUNCTION app.touch();`,
			rows: `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
				UNION ALL SELECT string_agg(id || '/' || a_code || '/' || note || '/' || v, ' ' ORDER BY id) FROM app.b`,
			files:  map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/b.csv": "id,a_code,note\n1,y,m\n"},
			tables: []declaration.Table{csvTable("app", "a", "id", "code"), csvTable("app", "b", "id", "a_code", "note")},
			wantErr: unshownError("app.b", `1 row that the plan does not show, within the updates that foreign key "b_a_code_fkey" (ON UPDATE CASCADE) can make: `+
				"the database counted 2 updates, and the plan allows from 1 to 2"),
		},
		actionCase{
			// The action of the first key writes y into row 1, and the action
			// of the second, which looks for x, finds no row: the row has 1
			// update, and the two keys count once.
			name: "two keys of one column", schema: sharedKeys, rows: sharedKeysRows,
			files: sharedKeysFiles, tables: sharedKeysTables,
			wantRows: "[[1/y 2/z] [1/y/n/ 99/z/n/]]", wantUpdated: 1, wantUneven: "[{app.b update 0 1}]",
		},
		actionCase{
			name: "two keys of one column, beside a trigger that writes once", schema: sharedKeys + sharedTouch, rows: sharedKeysRows,
			files: sharedKeysFiles, tables: sharedKeysTables,
			wantErr: onUpdateError("app.b", `2 updates in the transaction of the apply, which foreign keys "b_first" (ON UPDATE CASCADE) and "b_second" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 0 to 1"),
		},
		actionCase{
			// The cascade from app.a into app.ab cascades into row 1 of app.b
			// through b_two, and b_one then finds no row that holds x: the
			// row has 1 update, and the two keys, which share a_code, count
			// once.
			name:   "two keys that share a column, through a table that the plan changes too, beside a trigger that writes once",
			schema: throughKeys + sharedTouch, rows: throughKeysRows, files: throughKeysFiles("1,y,s,n\n"), tables: throughKeysTables,
			wantErr: onUpdateError("app.b", `2 updates in the transaction of the apply, which foreign keys "b_one" (ON UPDATE CASCADE) and "b_two" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 0 to 1"),
		},
		actionCase{
			name:   "two keys that share a column, through a table that the plan changes too, written again, beside a trigger that writes once",
			schema: throughKeys + sharedTouch, rows: throughKeysRows, files: throughKeysFiles("1,y,s,m\n"), tables: throughKeysTables,
			wantErr: onUpdateError("app.b", `3 updates in the transaction of the apply, which foreign keys "b_one" (ON UPDATE CASCADE) and "b_two" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 1 to 2"),
		},
		actionCase{
			name:   "two keys that share a column, through a table that the plan changes too, with a row to delete, beside a trigger that writes once",
			schema: throughKeys + sharedTouch, rows: throughKeysRows, files: throughKeysFiles("99,z,s,n\n"), tables: throughKeysTables,
			settings: map[declaration.TableName]config.Table{tn("app", "b"): {Mode: config.ModeSync}}, allowDelete: true,
			wantErr: onUpdateError("app.b", `2 updates in the transaction of the apply, which foreign keys "b_one" (ON UPDATE CASCADE) and "b_two" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 0 to 1"),
		},
		actionCase{
			// The two keys share region, which the plan does not change: each
			// action writes one column of row 1, so the row has 2 updates.
			name: "two keys that share a column that no action changes", schema: regionKeys, rows: regionKeysRows,
			files: regionKeysFiles, tables: regionKeysTables,
			wantRows: "[[1/jp/p2 2/jp/q] [1/jp/s2 2/jp/t] [1/jp/p2/s2/n/ 99/jp/q/t/n/]]", wantUpdated: 2, wantUneven: "[{app.b update 0 1}]",
		},
		actionCase{
			name: "two keys that share a column that no action changes, beside a trigger that writes once",
			schema: regionKeys + `CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN UPDATE app.b SET v = v || '+' WHERE id = 99; RETURN NULL; END $$;
				CREATE TRIGGER b_touch AFTER UPDATE OF product_code ON app.b FOR EACH ROW
					WHEN (OLD.product_code IS DISTINCT FROM NEW.product_code AND NEW.id <> 99) EXECUTE FUNCTION app.touch();`,
			rows: regionKeysRows, files: regionKeysFiles, tables: regionKeysTables,
			wantErr: onUpdateError("app.b", `3 updates in the transaction of the apply, which foreign keys "b_product" (ON UPDATE CASCADE) and "b_store" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 0 to 2"),
		},
		actionCase{
			// A limit (issue 241, item 2): the action of b_p, which runs
			// first, since the apply updates app.p before app.q, writes y and
			// leaves s as it is, so the action of b_q finds the row still, and
			// changes s: the row has 2 updates, but the keys count once, since
			// b_q changes s, which b_p holds too, so an apply that does what
			// its plan shows stops. The order of the updates gives the group 1,
			// so the note that the row was written before the update of app.b
			// adds nothing: one write of a trigger that changes y and x leaves
			// the same row, and counted twice, it would leave room for a write
			// of another row.
			name: "two keys that share a column, whose action that leaves the column as it is runs first", schema: pq, rows: pqRows,
			files: pqFiles, tables: pqTables,
			wantErr: onUpdateError("app.b", `2 updates in the transaction of the apply, which foreign keys "b_p" (ON UPDATE CASCADE) and "b_q" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 0 to 1"),
		},
		actionCase{
			// The trigger b_second, before the update of the action of b_p,
			// writes into x, which only b_q holds, the value that the action
			// of b_q would write, and b_q, whose check waits for the commit,
			// then finds no row. The row has 1 update of an action and the
			// update of the plan. The order of the updates gives the group 1,
			// and the note adds nothing to it, so the update of row 99 beyond
			// the plan, by the trigger b_touch, stops the apply.
			name: "two keys that share a column, whose column of the second key a trigger before the first action writes, beside a trigger that writes once",
			schema: strings.NewReplacer(
				"note text,", "note text, v text DEFAULT '',",
				"REFERENCES app.q (s, x) ON UPDATE CASCADE", "REFERENCES app.q (s, x) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED",
				"(1, 's0', 'x0', 'y0', 'n');", "(1, 's0', 'x0', 'y0', 'n'), (99, NULL, NULL, NULL, 'n');",
			).Replace(pq) +
				`CREATE FUNCTION app.second() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.x := 'x1'; RETURN NEW; END $$;
				CREATE TRIGGER b_second BEFORE UPDATE OF y ON app.b FOR EACH ROW
					WHEN (OLD.y IS DISTINCT FROM NEW.y) EXECUTE FUNCTION app.second();
				CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN UPDATE app.b SET v = v || '+' WHERE id = 99; RETURN NULL; END $$;
				CREATE TRIGGER b_touch AFTER UPDATE OF y ON app.b FOR EACH ROW
					WHEN (OLD.y IS DISTINCT FROM NEW.y) EXECUTE FUNCTION app.touch();`,
			rows: `SELECT string_agg(id || '/' || s || '/' || y, ' ' ORDER BY id) FROM app.p UNION ALL SELECT string_agg(id || '/' || s || '/' || x, ' ') FROM app.q
				UNION ALL SELECT string_agg(concat_ws('/', id, s, x, y, note, v), ' ' ORDER BY id) FROM app.b`,
			files: pqFiles, tables: pqTables,
			wantErr: onUpdateError("app.b", `3 updates in the transaction of the apply, which foreign keys "b_p" (ON UPDATE CASCADE) and "b_q" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 1 to 2"),
		},
		actionCase{
			// A limit: b_one and b_two share no column, and b_both shares one
			// with each, so the three keys are one group. b_one writes c1,
			// and b_two writes c2, but
			// b_both, whose check waits for the commit, finds no row, since
			// b_one changed c1 first: the row has 2 updates, and the group
			// counts once. The row would end with the same values whichever
			// actions wrote it, and only their order tells, so an apply that
			// does what its plan shows stops.
			name: "three keys, of which one shares a column with each of the others",
			schema: `CREATE SCHEMA app;
				CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
				CREATE TABLE app.ab (id int PRIMARY KEY, code1 text NOT NULL, code2 text NOT NULL, UNIQUE (code1, code2));
				CREATE TABLE app.t (id int PRIMARY KEY, code text NOT NULL UNIQUE);
				CREATE TABLE app.b (id int PRIMARY KEY, c1 text, c2 text, note text,
					CONSTRAINT b_one FOREIGN KEY (c1) REFERENCES app.a (code) ON UPDATE CASCADE,
					CONSTRAINT b_both FOREIGN KEY (c1, c2) REFERENCES app.ab (code1, code2) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED,
					CONSTRAINT b_two FOREIGN KEY (c2) REFERENCES app.t (code) ON UPDATE CASCADE);
				INSERT INTO app.a VALUES (1, 'x');
				INSERT INTO app.ab VALUES (1, 'x', 'u');
				INSERT INTO app.t VALUES (1, 'u');
				INSERT INTO app.b VALUES (1, 'x', 'u', 'n');`,
			rows: `SELECT string_agg(code, ' ') FROM app.a UNION ALL SELECT string_agg(code1 || '/' || code2, ' ') FROM app.ab
				UNION ALL SELECT string_agg(code, ' ') FROM app.t UNION ALL SELECT string_agg(id || '/' || c1 || '/' || c2 || '/' || note, ' ') FROM app.b`,
			files: map[string]string{
				"app/a.csv": "id,code\n1,y\n", "app/ab.csv": "id,code1,code2\n1,y,w\n", "app/t.csv": "id,code\n1,w\n", "app/b.csv": "id,c1,c2,note\n1,y,w,n\n",
			},
			tables: []declaration.Table{
				csvTable("app", "a", "id", "code"), csvTable("app", "ab", "id", "code1", "code2"), csvTable("app", "t", "id", "code"),
				csvTable("app", "b", "id", "c1", "c2", "note"),
			},
			wantErr: onUpdateError("app.b", `2 updates in the transaction of the apply, which foreign keys "b_one" (ON UPDATE CASCADE), "b_both" (ON UPDATE CASCADE), and "b_two" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 0 to 1"),
		},
		actionCase{
			// Issue 241, item 5: the deferrable keys of app.b and app.c make a
			// cycle, so the apply writes the tables by name, and updates app.b
			// before app.c. The cascade from app.a into app.c cascades into
			// row 1 of app.b, before the update of app.b, which writes the row
			// again for its note: the row has 2 updates. The order of the
			// updates gives the key nothing, but the table holds the row in
			// another version right before the update of app.b than at the
			// first write, so the row gives 1, and the apply commits.
			name: "a cycle of deferrable keys, whose action comes through a third table", schema: chain, rows: chainRows,
			files: chainFiles("1,y,m\n"), tables: chainTables,
			wantRows: "[[1/y] [1/y] [1/y/m]]", wantUpdated: 2, wantUneven: "[{app.c update 0 1}]",
		},
		actionCase{
			// A declaration that holds the rest of the row as stored finds the
			// row as the cascade wrote it.
			name: "a cycle of deferrable keys, whose action comes through a third table, with the rest of the row as stored", schema: chain, rows: chainRows,
			files: chainFiles("1,y,n\n"), tables: chainTables,
			wantRows: "[[1/y] [1/y] [1/y/n]]", wantUpdated: 1, wantUneven: "[{app.b update 0 1} {app.c update 0 1}]",
		},
		actionCase{
			// A trigger of the update of app.a writes row 1 of app.b before
			// the action, which then finds no row, and the update of the plan
			// writes the row again: the row has 2 updates, as the action and
			// the update would have made, so its room takes the write of the
			// trigger.
			name: "a reached row that a trigger writes before the action", schema: firstWrite, rows: firstWriteRows,
			files: firstWriteFiles, tables: slackTables,
			wantRows: "[[1/y 2/z] [1/y/n/ 99/z/n/]]", wantUpdated: 2, wantUneven: "[]",
		},
		actionCase{
			name:   "a reached row that a trigger writes before the action, beside a trigger that writes once",
			schema: strings.Replace(firstWrite, "WHERE id = 1;", "WHERE id = 1; UPDATE app.b SET v = v || '+' WHERE id = 99;", 1),
			rows:   firstWriteRows, files: firstWriteFiles, tables: slackTables,
			wantErr: onUpdateError("app.b", `3 updates in the transaction of the apply, which foreign key "b_a_code_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 1 to 2"),
		},
		actionCase{
			// A trigger of the update of app.a deletes row 2 of app.b, which
			// the plan deletes and the action would have updated, and inserts
			// row 50, which the plan does not show. The deletion of the apply
			// then deletes row 50 in its place. The tree counts 2 deletions
			// and 1 insertion, which count as 1 deletion and 1 update, since
			// an update can move a row between its partitions, and the room
			// of row 2 takes that update: the tables end as declared.
			name:   "a reached row to delete that a trigger deletes, beside a row that it inserts",
			schema: moved, rows: movedRows, files: movedFiles, tables: movedTables,
			settings: map[declaration.TableName]config.Table{tn("app", "b"): {Mode: config.ModeSync}}, allowDelete: true,
			wantRows: "[[1/y 2/z] [1/z/m 99/z/n]]", wantUpdated: 2, wantUneven: "[]",
		},
		actionCase{
			name:   "a reached row to delete that a trigger deletes, beside a row that it inserts and a row that it updates",
			schema: strings.Replace(moved, "RETURN NEW;", "UPDATE app.b SET note = note WHERE id = 99; RETURN NEW;", 1),
			rows:   movedRows, files: movedFiles, tables: movedTables,
			settings: map[declaration.TableName]config.Table{tn("app", "b"): {Mode: config.ModeSync}}, allowDelete: true,
			wantErr: "table app.b: the database counted 3 updates or moves to another partition in the transaction of the apply, " +
				`which foreign key "b_a_code_fkey" (ON UPDATE CASCADE) can make, and the plan allows from 1 to 2, ` +
				"and naming the table in allow_unplanned_changes does not help, since an update can move its rows to another partition, " +
				"which its counts cannot tell from a row that a trigger deletes and another that it inserts\n" +
				countsBeyond + countsCauses + countsOnUpdate + findTable + countsKeyStep,
		},
		actionCase{
			// Issue 240, item 4: two keys of separate groups reach row 2, so
			// it gives room 2, and the pair of the deletion of row 50 and its
			// insertion takes 1: the update of row 99 fits in the rest, but
			// the check of the versions finds row 99, a declared row whose
			// update the plan does not show, written, and the apply stops.
			name:   "a reached row to delete of two keys that a trigger deletes, beside a row that it inserts and a row that it updates",
			schema: movedTwo, rows: movedTwoRows, files: movedTwoFiles, tables: movedTwoTables,
			settings: map[declaration.TableName]config.Table{tn("app", "b"): {Mode: config.ModeSync}}, allowDelete: true,
			wantErr: unshownError("app.b", `1 row that the plan does not show, within the updates that foreign keys "b_a_code_fkey" (ON UPDATE CASCADE) and `+
				`"b_c_code_fkey" (ON UPDATE CASCADE) can make: the database counted 3 updates or moves to another partition, and the plan allows from 1 to 3`),
		},
		actionCase{
			// The trigger deletes row 99, which the declaration holds as it
			// is, and inserts it again, in the place of the update: the pair
			// counts as a move, which fits in the room of row 2, and the
			// tables end as declared, but the check of the versions finds the
			// version of row 99 deleted, and the apply stops.
			name: "a reached row to delete of two keys that a trigger deletes, beside a row that it inserts and a row that it deletes and inserts again",
			schema: strings.Replace(movedTwo, "UPDATE app.b SET v = v || '+' WHERE id = 99;",
				"DELETE FROM app.b WHERE id = 99; INSERT INTO app.b (id, a_code, c_code, note) VALUES (99, 'z', 'w', 'n');", 1),
			rows: movedTwoRows, files: movedTwoFiles, tables: movedTwoTables,
			settings: map[declaration.TableName]config.Table{tn("app", "b"): {Mode: config.ModeSync}}, allowDelete: true,
			wantErr: unshownError("app.b", `1 row that the plan does not show, within the updates that foreign keys "b_a_code_fkey" (ON UPDATE CASCADE) and `+
				`"b_c_code_fkey" (ON UPDATE CASCADE) can make: the database counted 3 updates or moves to another partition, and the plan allows from 1 to 3`),
		},
		actionCase{
			// Issue 240, item 3: the trigger ab_recode changes the code of the
			// row of app.ab, which the declaration does not name, so the
			// cascade of b_ab changes a_code, and the action of b_at then finds
			// no row. The plan changes neither referenced column that pairs
			// with a_code, so the keys count twice: the room of the action of
			// b_at takes the update of row 99, but the check of the versions
			// finds row 99 written, and the apply stops.
			name:   "two keys that share a column that a trigger of the referenced table changes, beside a write of another row",
			schema: recode("NEW.code := 'y'; UPDATE app.b SET v = v || '+' WHERE id = 99;"), rows: recodeRows, files: recodeFiles, tables: recodeTables,
			wantErr: unshownError("app.b", `1 row that the plan does not show, within the updates that foreign keys "b_ab" (ON UPDATE CASCADE) and `+
				`"b_at" (ON UPDATE CASCADE) can make: the database counted 3 updates, and the plan allows from 1 to 3`),
		},
		actionCase{
			// Without the change of the code, both actions write row 1.
			name:   "two keys that share a column that no action changes, beside a trigger of the referenced table that writes another row",
			schema: recode("UPDATE app.b SET v = v || '+' WHERE id = 99;"), rows: recodeRows, files: recodeFiles, tables: recodeTables,
			wantErr: onUpdateError("app.b", `4 updates in the transaction of the apply, which foreign keys "b_ab" (ON UPDATE CASCADE) and "b_at" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 1 to 3"),
		},
		actionCase{
			// A limit (issue 241, item 4): SET DEFAULT writes region jp, the
			// value that row 1 holds, so the action of b_store still finds the
			// row, and both actions write it. The apply does not read the
			// default, and takes SET DEFAULT to change each column of the key,
			// so the keys count once, and an apply that does what its plan
			// shows stops. The order of the updates gives the group 1, so the
			// note adds nothing.
			name: "two keys that share a column, whose SET DEFAULT writes the value that the column holds",
			schema: `CREATE SCHEMA app;
				CREATE TABLE app.product (id int PRIMARY KEY, region text NOT NULL, code text NOT NULL, UNIQUE (region, code));
				CREATE TABLE app.store (id int PRIMARY KEY, region text NOT NULL, code text NOT NULL, UNIQUE (region, code));
				CREATE TABLE app.b (id int PRIMARY KEY, region text DEFAULT 'jp', product_code text DEFAULT 'p0', store_code text, note text,
					CONSTRAINT b_product FOREIGN KEY (region, product_code) REFERENCES app.product (region, code) ON UPDATE SET DEFAULT,
					CONSTRAINT b_store FOREIGN KEY (region, store_code) REFERENCES app.store (region, code) ON UPDATE CASCADE);
				INSERT INTO app.product VALUES (1, 'jp', 'p'), (2, 'jp', 'p0');
				INSERT INTO app.store VALUES (1, 'jp', 's'), (2, 'jp', 't');
				INSERT INTO app.b VALUES (1, 'jp', 'p', 's', 'n');`,
			rows: `SELECT string_agg(id || '/' || region || '/' || code, ' ' ORDER BY id) FROM app.product
				UNION ALL SELECT string_agg(id || '/' || region || '/' || code, ' ' ORDER BY id) FROM app.store
				UNION ALL SELECT string_agg(id || '/' || region || '/' || product_code || '/' || store_code || '/' || note, ' ' ORDER BY id) FROM app.b`,
			files: map[string]string{
				"app/product.csv": "id,region,code\n1,jp,p2\n2,jp,p0\n", "app/store.csv": "id,region,code\n1,jp,s2\n2,jp,t\n",
				"app/b.csv": "id,region,product_code,store_code,note\n1,jp,p0,s2,n\n",
			},
			tables: []declaration.Table{
				csvTable("app", "product", "id", "region", "code"), csvTable("app", "store", "id", "region", "code"),
				csvTable("app", "b", "id", "region", "product_code", "store_code", "note"),
			},
			wantErr: onUpdateError("app.b", `2 updates in the transaction of the apply, which foreign keys "b_product" (ON UPDATE SET DEFAULT) and "b_store" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 0 to 1"),
		},
		actionCase{
			// A limit: the trigger category_repoint, which the insert of row
			// 3 fires, points row 2 at row 3 before the update of
			// m.category, which writes the row again. The key of the table to
			// itself gets nothing by the order of the updates, as one
			// statement writes rows 1 and 2, and its cascade then finds no row.
			// But the row was written before that update, so the write of the
			// trigger counts as the action of the key, and takes the room of
			// that action: the apply commits, where it stopped without the
			// note of the rows written before the update of their table.
			name: "a key of the table to itself whose column a trigger changes before the update", schema: repoint, rows: repointRows,
			files: repointFiles, tables: repointTables,
			wantRows: "[[1/x/NULL/A 2/b/x/B2 3/c/NULL/C 9/z/NULL/Z]]", wantUpdated: 2, wantUneven: "[]",
		},
		actionCase{
			// That room goes to the write of the trigger alone, so one more
			// write of another row stops the apply.
			name:   "a key of the table to itself whose column a trigger changes before the update, beside a write of another row",
			schema: strings.Replace(repoint, "WHERE id = 2;", "WHERE id = 2; UPDATE m.category SET label = label WHERE id = 9;", 1),
			rows:   repointRows, files: repointFiles, tables: repointTables,
			wantErr: onUpdateError("m.category", `4 updates in the transaction of the apply, which foreign key "category_parent_code_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 2 to 3"),
		},
		actionCase{
			// b_mid reaches no row that the apply can tell, so no record holds
			// it, but its action writes row 2 of app.b in one update before
			// the update of app.b, and the cascades of b_one and b_two then
			// find no row. The order of the updates gives the row nothing,
			// and the row was written before the update of app.b, so it gives
			// 1, which the write of b_mid takes, and the apply commits, where
			// it stopped without the note: "3 updates ..., and the plan has
			// 2". The note counts a write of an action that the record does
			// not show, as it counts any other write of the row.
			name:   "two keys of the table to itself whose columns a key that reaches no row writes",
			schema: mid, rows: midRows, files: midFiles, tables: midTables,
			wantRows: "[[1/y/w] [1/y/w/m] [1/y/w/n/ 2/y/w/m/ 99/n/]]", wantUpdated: 4, wantUneven: "[]",
		},
		actionCase{
			// The 1 goes to the write of b_mid, so the update of row 99 beyond
			// the plan, by the trigger mid_touch, stops the apply.
			name:   "two keys of the table to itself whose columns a key that reaches no row writes, beside a trigger that writes once",
			schema: mid + midTouch, rows: midRows, files: midFiles, tables: midTables,
			wantErr: onUpdateError("app.b", `4 updates in the transaction of the apply, which foreign keys "b_one" (ON UPDATE CASCADE), "b_two" (ON UPDATE CASCADE), and "b_mid" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 2 to 3"),
		},
		actionCase{
			// The trigger category_repoint points row 2 at row 3 by both keys
			// of the table to itself in one write, and writes row 9 beyond
			// the plan. The order of the updates gives each key nothing, and
			// the note gives the row 1, however many keys it holds: the write
			// of the trigger takes it, and the write of row 9 stops the apply.
			name: "two keys of the table to itself whose columns one write of a trigger changes, beside a write of another row",
			schema: `CREATE SCHEMA m;
				CREATE TABLE m.category (id int PRIMARY KEY, code text NOT NULL UNIQUE, code2 text NOT NULL UNIQUE,
					parent_code text REFERENCES m.category (code) ON UPDATE CASCADE, parent_code2 text REFERENCES m.category (code2) ON UPDATE CASCADE, label text);
				INSERT INTO m.category VALUES (1, 'a', 'A', NULL, NULL, 'A'), (2, 'b', 'B', 'a', 'A', 'B'), (9, 'z', 'Z', NULL, NULL, 'Z');
				CREATE FUNCTION m.repoint() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN UPDATE m.category SET parent_code = 'c', parent_code2 = 'C' WHERE id = 2; UPDATE m.category SET label = label || '+' WHERE id = 9; RETURN NULL; END $$;
				CREATE TRIGGER category_repoint AFTER INSERT ON m.category FOR EACH ROW EXECUTE FUNCTION m.repoint();`,
			rows:   `SELECT string_agg(concat_ws('/', id, code, code2, parent_code, parent_code2, label), ' ' ORDER BY id) FROM m.category`,
			files:  map[string]string{"m/category.csv": "id,code,code2,parent_code,parent_code2,label\n1,x,X,,,A\n2,b,B,x,X,B2\n3,c,C,,,C\n"},
			tables: []declaration.Table{csvTable("m", "category", "id", "code", "code2", "parent_code", "parent_code2", "label")},
			wantErr: onUpdateError("m.category", `4 updates in the transaction of the apply, which foreign keys "category_parent_code_fkey" (ON UPDATE CASCADE) and "category_parent_code2_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 2 to 3"),
		},
		actionCase{
			// The trigger p_early, which the insert into app.p fires, writes y
			// and x of row 1 of app.b in one update, before the actions,
			// which then find no row, and writes row 99 beyond the plan. The
			// row holds what the actions of item 2 would have left, but the
			// order of the updates gives the group 1, so the note adds
			// nothing, and the write of row 99 stops the apply.
			name: "two keys that share a column, whose columns one write of a trigger changes before the actions, beside a write of another row",
			schema: `CREATE SCHEMA app;
				CREATE TABLE app.p (id int PRIMARY KEY, s text NOT NULL, y text NOT NULL, UNIQUE (s, y));
				CREATE TABLE app.q (id int PRIMARY KEY, s text NOT NULL, x text NOT NULL, UNIQUE (s, x));
				CREATE TABLE app.b (id int PRIMARY KEY, s text, x text, y text, note text,
					CONSTRAINT b_p FOREIGN KEY (s, y) REFERENCES app.p (s, y) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED,
					CONSTRAINT b_q FOREIGN KEY (s, x) REFERENCES app.q (s, x) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED);
				INSERT INTO app.p VALUES (1, 's0', 'y0');
				INSERT INTO app.q VALUES (1, 's0', 'x0');
				INSERT INTO app.b VALUES (1, 's0', 'x0', 'y0', 'n'), (99, NULL, NULL, NULL, 'n');
				CREATE FUNCTION app.early() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN UPDATE app.b SET x = 'x9', y = 'y9' WHERE id = 1; UPDATE app.b SET note = note || '+' WHERE id = 99; RETURN NULL; END $$;
				CREATE TRIGGER p_early AFTER INSERT ON app.p FOR EACH ROW EXECUTE FUNCTION app.early();`,
			rows: `SELECT string_agg(id || '/' || s || '/' || y, ' ' ORDER BY id) FROM app.p
				UNION ALL SELECT string_agg(id || '/' || s || '/' || x, ' ') FROM app.q
				UNION ALL SELECT string_agg(concat_ws('/', id, s, x, y, note), ' ' ORDER BY id) FROM app.b`,
			files: pqFiles, tables: pqTables,
			wantErr: onUpdateError("app.b", `3 updates in the transaction of the apply, which foreign keys "b_p" (ON UPDATE CASCADE) and "b_q" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 1 to 2"),
		},
		actionCase{
			// Issue 240, item 5: the trigger a_early, which the insert into
			// app.a fires, writes c1 and c2 of row 1 of app.b in one update,
			// before the actions of b_one and b_two, which then find no row,
			// and writes row 99 beyond the plan. The order of the updates
			// counts both keys, which share no column, so the row gives room
			// for 2 actions where 1 write came: the write of row 99 fits in
			// the rest, but the check of the versions finds row 99 written,
			// and the apply stops.
			name: "two keys of separate groups whose columns one write of a trigger changes before the actions, beside a write of another row",
			schema: `CREATE SCHEMA app;
				CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
				CREATE TABLE app.a2 (id int PRIMARY KEY, code text NOT NULL UNIQUE);
				CREATE TABLE app.b (id int PRIMARY KEY, c1 text, c2 text, note text,
					CONSTRAINT b_one FOREIGN KEY (c1) REFERENCES app.a (code) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED,
					CONSTRAINT b_two FOREIGN KEY (c2) REFERENCES app.a2 (code) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED);
				INSERT INTO app.a VALUES (1, 'x'); INSERT INTO app.a2 VALUES (1, 'u');
				INSERT INTO app.b VALUES (1, 'x', 'u', 'n'), (99, NULL, NULL, 'n');
				CREATE FUNCTION app.early() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN UPDATE app.b SET c1 = 'q', c2 = 'r' WHERE id = 1; UPDATE app.b SET note = note || '+' WHERE id = 99; RETURN NULL; END $$;
				CREATE TRIGGER a_early AFTER INSERT ON app.a FOR EACH ROW EXECUTE FUNCTION app.early();`,
			rows: `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
				UNION ALL SELECT string_agg(id || '/' || code, ' ') FROM app.a2
				UNION ALL SELECT string_agg(concat_ws('/', id, c1, c2, note), ' ' ORDER BY id) FROM app.b`,
			files:  map[string]string{"app/a.csv": "id,code\n1,y\n2,t\n", "app/a2.csv": "id,code\n1,w\n", "app/b.csv": "id,c1,c2,note\n1,y,w,n\n"},
			tables: []declaration.Table{csvTable("app", "a", "id", "code"), csvTable("app", "a2", "id", "code"), csvTable("app", "b", "id", "c1", "c2", "note")},
			wantErr: unshownError("app.b", `1 row that the plan does not show, within the updates that foreign keys "b_one" (ON UPDATE CASCADE) and `+
				`"b_two" (ON UPDATE CASCADE) can make: the database counted 3 updates, and the plan allows from 1 to 3`),
		},
		actionCase{
			// The action of b_c1, which the order of the updates counts,
			// writes c1 of row 2, and the trigger b_second, before that
			// update, writes into c2, which only b_self, the key of the table
			// to itself, holds. b_self finds no row after the update of
			// app.b. The row was written before that update, but the order of
			// the updates gives it 1 already, so the note gives nothing, and
			// the update of row 99 beyond the plan, by the trigger b_touch,
			// stops the apply.
			name: "a key that the order counts, whose update a trigger before it joins with the column of a key of the table to itself, beside a trigger that writes once",
			schema: `CREATE SCHEMA app;
				CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
				CREATE TABLE app.b (id int PRIMARY KEY, code text UNIQUE, c1 text, c2 text, note text, v text DEFAULT '',
					CONSTRAINT b_c1 FOREIGN KEY (c1) REFERENCES app.a (code) ON UPDATE CASCADE,
					CONSTRAINT b_self FOREIGN KEY (c2) REFERENCES app.b (code) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED);
				INSERT INTO app.a VALUES (1, 'x');
				INSERT INTO app.b (id, code, c1, c2, note) VALUES (1, 'k', NULL, NULL, 'n'), (2, NULL, 'x', 'k', 'n'), (99, NULL, NULL, NULL, 'n');
				CREATE FUNCTION app.second() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.c2 := 'k2'; RETURN NEW; END $$;
				CREATE TRIGGER b_second BEFORE UPDATE OF c1 ON app.b FOR EACH ROW
					WHEN (OLD.c1 IS DISTINCT FROM NEW.c1) EXECUTE FUNCTION app.second();
				CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN UPDATE app.b SET v = v || '+' WHERE id = 99; RETURN NULL; END $$;
				CREATE TRIGGER b_touch AFTER UPDATE OF c1 ON app.b FOR EACH ROW
					WHEN (OLD.c1 IS DISTINCT FROM NEW.c1) EXECUTE FUNCTION app.touch();`,
			rows: `SELECT string_agg(id || '/' || code, ' ') FROM app.a
				UNION ALL SELECT string_agg(concat_ws('/', id, code, c1, c2, note, v), ' ' ORDER BY id) FROM app.b`,
			files:  map[string]string{"app/a.csv": "id,code\n1,y\n", "app/b.csv": "id,code,c1,c2,note\n1,k2,,,n\n2,,y,k2,m\n"},
			tables: []declaration.Table{csvTable("app", "a", "id", "code"), csvTable("app", "b", "id", "code", "c1", "c2", "note")},
			wantErr: onUpdateError("app.b", `4 updates in the transaction of the apply, which foreign keys "b_c1" (ON UPDATE CASCADE) and "b_self" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 2 to 3"),
		},
		actionCase{
			// A limit: the cascades from e.p write row 1 of e.r twice, once
			// for each key, and each cascades into row 2 by a key of e.r to
			// itself, in statements of their own, before the update of e.r,
			// which writes row 2 again for its note. The order of the updates
			// gives the two keys of row 2 nothing, and the note gives the row
			// 1 for both actions, so an apply that does what its plan shows
			// stops.
			name: "two keys of the table to itself whose referenced rows other actions change",
			schema: `CREATE SCHEMA e;
				CREATE TABLE e.p (id int PRIMARY KEY, x text NOT NULL UNIQUE, x2 text NOT NULL UNIQUE);
				CREATE TABLE e.r (id int PRIMARY KEY, code text UNIQUE REFERENCES e.p (x) ON UPDATE CASCADE,
					code2 text UNIQUE REFERENCES e.p (x2) ON UPDATE CASCADE,
					parent_code text REFERENCES e.r (code) ON UPDATE CASCADE,
					parent_code2 text REFERENCES e.r (code2) ON UPDATE CASCADE, note text);
				INSERT INTO e.p VALUES (1, 'a', 'A');
				INSERT INTO e.r VALUES (1, 'a', 'A', NULL, NULL, 'n'), (2, NULL, NULL, 'a', 'A', 'n');`,
			rows: `SELECT string_agg(id || '/' || x || '/' || x2, ' ') FROM e.p
				UNION ALL SELECT string_agg(concat_ws('/', id, code, code2, parent_code, parent_code2, note), ' ' ORDER BY id) FROM e.r`,
			files: map[string]string{
				"e/p.csv": "id,x,x2\n1,b,B\n", "e/r.csv": "id,code,code2,parent_code,parent_code2,note\n1,b,B,,,n\n2,,,b,B,m\n",
			},
			tables: []declaration.Table{
				csvTable("e", "p", "id", "x", "x2"), csvTable("e", "r", "id", "code", "code2", "parent_code", "parent_code2", "note"),
			},
			wantErr: onUpdateError("e.r", `5 updates in the transaction of the apply, which foreign keys "r_code_fkey" (ON UPDATE CASCADE), "r_code2_fkey" (ON UPDATE CASCADE), `+
				`"r_parent_code_fkey" (ON UPDATE CASCADE), and "r_parent_code2_fkey" (ON UPDATE CASCADE) can make, and the plan allows from 1 to 4`),
		},
		actionCase{
			// The trigger a_first, before the update of app.a, writes a_code
			// of row 2 of app.b, so the action of b_a, which the order of the
			// updates counts, finds no row, and in the same write parent,
			// which only b_self, the key of the table to itself, holds. The
			// order gives the row 1, which that write takes, so the note gives
			// nothing, and the write of row 99 stops the apply.
			name:   "a key that the order counts and a key of the table to itself, whose columns one write of a trigger changes, beside a write of another row",
			schema: strings.Replace(bothColumns, "{write}", "UPDATE app.b SET a_code = 'y', parent = 'k2' WHERE id = 2; UPDATE app.b SET v = v || '+' WHERE id = 99;", 1),
			rows:   bothColumnsRows, files: bothColumnsFiles, tables: bothColumnsTables,
			wantErr: onUpdateError("app.b", `4 updates in the transaction of the apply, which foreign keys "b_a" (ON UPDATE CASCADE) and "b_self" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 2 to 3"),
		},
		actionCase{
			// The same write comes from a volatile default of a column of
			// app.a, which the insert of row 2 of app.a evaluates, without a
			// trigger or a rule, and stops the apply so too.
			name: "a key that the order counts and a key of the table to itself, whose columns one write of a default changes, beside a write of another row",
			schema: `CREATE SCHEMA app;
				CREATE TABLE app.b (id int PRIMARY KEY, code text UNIQUE, a_code text, parent text, note text, v text DEFAULT '');
				CREATE FUNCTION app.early() RETURNS text LANGUAGE plpgsql AS $$
				BEGIN UPDATE app.b SET a_code = 'y', parent = 'k2' WHERE id = 2; UPDATE app.b SET v = v || '+' WHERE id = 99; RETURN 'w'; END $$;
				CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE, w text DEFAULT app.early());
				ALTER TABLE app.b ADD CONSTRAINT b_a FOREIGN KEY (a_code) REFERENCES app.a (code) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED,
					ADD CONSTRAINT b_self FOREIGN KEY (parent) REFERENCES app.b (code) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED;
				INSERT INTO app.a (id, code, w) VALUES (1, 'x', '');
				INSERT INTO app.b (id, code, a_code, parent, note) VALUES (1, 'k', NULL, NULL, 'n'), (2, NULL, 'x', 'k', 'n'), (99, NULL, NULL, NULL, 'n');`,
			rows:   bothColumnsRows,
			files:  map[string]string{"app/a.csv": "id,code\n1,y\n2,t\n", "app/b.csv": "id,code,a_code,parent,note\n1,k2,,,n\n2,,y,k2,m\n"},
			tables: bothColumnsTables,
			wantErr: onUpdateError("app.b", `4 updates in the transaction of the apply, which foreign keys "b_a" (ON UPDATE CASCADE) and "b_self" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 2 to 3"),
		},
		actionCase{
			// The cascade of t_q changes id, the match key of app.t, of row 1
			// to 9, and the insert of the apply puts the declared row 1 in its
			// place, another row at the key. The order of the updates counts
			// t_q for row 1, so the note gives nothing, and the write of row
			// 99, by the trigger t_touch, stops the apply.
			name: "a key that holds the match key, whose cascade moves a row that the insert puts back, beside a write of another row",
			schema: `CREATE SCHEMA app;
				CREATE TABLE app.q (id int PRIMARY KEY, y int NOT NULL, g text NOT NULL, UNIQUE (y, g));
				CREATE TABLE app.t (id int PRIMARY KEY, g text, code text UNIQUE, parent text, note text, v text DEFAULT '',
					CONSTRAINT t_q FOREIGN KEY (id, g) REFERENCES app.q (y, g) ON UPDATE CASCADE,
					CONSTRAINT t_self FOREIGN KEY (parent) REFERENCES app.t (code) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED);
				INSERT INTO app.q VALUES (1, 1, 'x'), (2, 1, 'o');
				INSERT INTO app.t (id, g, code, parent, note) VALUES (1, 'x', 'c', 'c', 'n'), (99, NULL, NULL, NULL, 'n');
				CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN UPDATE app.t SET v = v || '+' WHERE id = 99; RETURN NULL; END $$;
				CREATE TRIGGER t_touch AFTER INSERT ON app.t FOR EACH ROW EXECUTE FUNCTION app.touch();`,
			rows: `SELECT string_agg(concat_ws('/', id, y, g), ' ' ORDER BY id) FROM app.q
				UNION ALL SELECT string_agg(concat_ws('/', id, g, code, parent, note, v), ' ' ORDER BY id) FROM app.t`,
			files:  map[string]string{"app/q.csv": "id,y,g\n1,9,x\n2,1,o\n", "app/t.csv": "id,g,code,parent,note\n1,o,c2,c2,n\n9,x,c,c,n\n"},
			tables: []declaration.Table{csvTable("app", "q", "id", "y", "g"), csvTable("app", "t", "id", "g", "code", "parent", "note")},
			wantErr: onUpdateError("app.t", `2 updates in the transaction of the apply, which foreign keys "t_q" (ON UPDATE CASCADE) and "t_self" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 0 to 1"),
		},
		actionCase{
			// The order of the updates counts r_code for row 2 of e.r, and the
			// action of the key of e.r to itself writes the row too, in a
			// statement of its own: the row has 2 updates of actions, and the
			// note gives nothing to a row that the order counts, so an apply
			// that does what its plan shows stops.
			name: "a key that the order counts, beside a key of the table to itself whose referenced row another action changes",
			schema: `CREATE SCHEMA e;
				CREATE TABLE e.p (id int PRIMARY KEY, x text NOT NULL UNIQUE);
				CREATE TABLE e.r (id int PRIMARY KEY, code text UNIQUE REFERENCES e.p (x) ON UPDATE CASCADE,
					parent_code text REFERENCES e.r (code) ON UPDATE CASCADE, note text);
				INSERT INTO e.p VALUES (1, 'a'), (2, 'a2');
				INSERT INTO e.r VALUES (1, 'a', NULL, 'n'), (2, 'a2', 'a', 'n');`,
			rows: `SELECT string_agg(id || '/' || x, ' ' ORDER BY id) FROM e.p
				UNION ALL SELECT string_agg(concat_ws('/', id, code, parent_code, note), ' ' ORDER BY id) FROM e.r`,
			files:  map[string]string{"e/p.csv": "id,x\n1,b\n2,b2\n", "e/r.csv": "id,code,parent_code,note\n1,b,,n\n2,b2,b,m\n"},
			tables: []declaration.Table{csvTable("e", "p", "id", "x"), csvTable("e", "r", "id", "code", "parent_code", "note")},
			wantErr: onUpdateError("e.r", `4 updates in the transaction of the apply, which foreign keys "r_code_fkey" (ON UPDATE CASCADE) and "r_parent_code_fkey" (ON UPDATE CASCADE) can make, `+
				"and the plan allows from 1 to 3"),
		},
		actionCase{
			// A limit: in the cycle of app.b and app.c, the apply updates app.b
			// first, by the names of the tables, so the order of the updates
			// gives b_c_code_fkey nothing. The trigger b_repoint, which the
			// insert of row 2 of app.b fires, points row 1 at row 2 of app.c
			// before the update of app.b, which writes the row again, and the
			// cascade then finds no row. The row was written before that
			// update, so the write of the trigger counts as the action of the
			// key, and takes the 1 of the row: the apply commits, where it
			// stopped without the note.
			name: "a key of a cycle whose column a trigger changes before the update", schema: strings.Replace(repointCycle, "{write}", "", 1),
			rows: repointCycleRows, files: repointCycleFiles, tables: repointCycleTables,
			wantRows: "[[1/y 2/w] [1/y/m/ 2/n/ 99/n/]]", wantUpdated: 2, wantUneven: "[]",
		},
		actionCase{
			// The 1 goes to the write of the trigger, so a write of another
			// row stops the apply.
			name:   "a key of a cycle whose column a trigger changes before the update, beside a write of another row",
			schema: strings.Replace(repointCycle, "{write}", "UPDATE app.b SET v = v || '+' WHERE id = 99;", 1),
			rows:   repointCycleRows, files: repointCycleFiles, tables: repointCycleTables,
			wantErr: onUpdateError("app.b", `3 updates in the transaction of the apply, which foreign key "b_c_code_fkey" (ON UPDATE CASCADE) can make, and the plan allows from 1 to 2`),
		},
		actionCase{
			// A limit (issue 243, item 1): the trigger b_repoint writes v of
			// row 1 of app.b, a column of no key, before the update of app.b,
			// which writes the row again, and the cascade then finds no row,
			// since that update changed c_code first. The order of the updates
			// gives the row nothing, and the write of the trigger takes the 1
			// that the row gives as it was written before that update: the
			// apply commits, where it stopped without the note. The plan
			// updates row 1, so the check of the versions (ADR-0090) does not
			// read it, and the write stays a commit.
			name: "a key of a cycle whose row a trigger writes in another column before the update",
			schema: strings.NewReplacer("UPDATE app.b SET c_code = 'w' WHERE id = 1;", "UPDATE app.b SET v = v || '!' WHERE id = 1;", "{write}", "").
				Replace(repointCycle),
			rows: repointCycleRows, files: repointCycleFiles, tables: repointCycleTables,
			wantRows: "[[1/y 2/w] [1/y/m/! 2/n/ 99/n/]]", wantUpdated: 2, wantUneven: "[]",
		},
		actionCase{
			// The 1 goes to the write of the trigger, so a write of another
			// row stops the apply.
			name: "a key of a cycle whose row a trigger writes in another column before the update, beside a write of another row",
			schema: strings.NewReplacer("UPDATE app.b SET c_code = 'w' WHERE id = 1;", "UPDATE app.b SET v = v || '!' WHERE id = 1;",
				"{write}", "UPDATE app.b SET v = v || '+' WHERE id = 99;").Replace(repointCycle),
			rows: repointCycleRows, files: repointCycleFiles, tables: repointCycleTables,
			wantErr: onUpdateError("app.b", `3 updates in the transaction of the apply, which foreign key "b_c_code_fkey" (ON UPDATE CASCADE) can make, and the plan allows from 1 to 2`),
		},
		actionCase{
			// An event trigger renames parent_code, a column of the key of
			// e.r to itself that the declaration does not name, when the
			// apply creates the pick of the update of e.r. The note reads the
			// match key and the version of the row alone, and the apply
			// commits.
			name:     "an event trigger that renames a column of a key at the pick of the update",
			schema:   issue221Schema + renamer,
			rows:     `SELECT string_agg(id || '/' || x, ' ' ORDER BY id) FROM e.p UNION ALL SELECT string_agg(concat_ws('/', id, code, note), ' ' ORDER BY id) FROM e.r`,
			files:    map[string]string{"e/p.csv": "id,x\n1,b\n", "e/r.csv": "id,code,note\n1,b,n\n2,,m\n"},
			tables:   []declaration.Table{csvTable("e", "p", "id", "x"), csvTable("e", "r", "id", "code", "note")},
			wantRows: "[[1/b] [1/b/n 2/m]]", wantUpdated: 2, wantUneven: "[{e.r update 1 2}]",
		},
		actionCase{
			// So does one that changes the type of parent_code there, which
			// rewrites e.r after the save of the versions, at the pick of the
			// second write: the plan updates every row of e.r, so the save
			// holds none of them, and the rewrite changes nothing that the
			// check of the versions reads.
			name:     "an event trigger that changes the type of a column of a key at the pick of the update",
			schema:   issue221Schema + retyper,
			rows:     `SELECT string_agg(id || '/' || x, ' ' ORDER BY id) FROM e.p UNION ALL SELECT string_agg(concat_ws('/', id, code, note), ' ' ORDER BY id) FROM e.r`,
			files:    map[string]string{"e/p.csv": "id,x\n1,b\n", "e/r.csv": "id,code,note\n1,b,n\n2,,m\n"},
			tables:   []declaration.Table{csvTable("e", "p", "id", "x"), csvTable("e", "r", "id", "code", "note")},
			wantRows: "[[1/b] [1/b/n 2/m]]", wantUpdated: 2, wantUneven: "[{e.r update 1 2}]",
		},
		actionCase{
			// A new stop of ADR-0090: beside row 99, which the plan does not
			// show and the save holds, the rewrite, after the save, changes
			// the file node of e.r, and the apply stops, though it changes no
			// value of row 99.
			name:    "an event trigger that changes the type of a column of a key at the pick of the update, beside a row that the plan does not show",
			schema:  issue221Schema + "INSERT INTO e.r VALUES (99, NULL, NULL, 'n');" + retyper,
			rows:    `SELECT string_agg(id || '/' || x, ' ' ORDER BY id) FROM e.p UNION ALL SELECT string_agg(concat_ws('/', id, code, note), ' ' ORDER BY id) FROM e.r`,
			files:   map[string]string{"e/p.csv": "id,x\n1,b\n", "e/r.csv": "id,code,note\n1,b,n\n2,,m\n"},
			tables:  []declaration.Table{csvTable("e", "p", "id", "x"), csvTable("e", "r", "id", "code", "note")},
			wantErr: rewriteError(),
		},
		actionCase{
			// A change of type from text to varchar without a length needs no
			// rewrite, and the apply commits.
			name:     "an event trigger that changes the type of a column of a key without a rewrite, beside a row that the plan does not show",
			schema:   issue221Schema + "INSERT INTO e.r VALUES (99, NULL, NULL, 'n');" + strings.Replace(retyper, "TYPE varchar(50)", "TYPE varchar", 1),
			rows:     `SELECT string_agg(id || '/' || x, ' ' ORDER BY id) FROM e.p UNION ALL SELECT string_agg(concat_ws('/', id, code, note), ' ' ORDER BY id) FROM e.r`,
			files:    map[string]string{"e/p.csv": "id,x\n1,b\n", "e/r.csv": "id,code,note\n1,b,n\n2,,m\n"},
			tables:   []declaration.Table{csvTable("e", "p", "id", "x"), csvTable("e", "r", "id", "code", "note")},
			wantRows: "[[1/b] [1/b/n 2/m 99/n]]", wantUpdated: 2, wantUneven: "[{e.r update 1 2}]",
		},
		actionCase{
			// A new stop of ADR-0090: an event trigger that changes
			// parent_code of row 2 by a rewrite of e.r, which no count shows,
			// leaves the cascade of r_self no row, and the counts cannot tell.
			// The rewrite comes at the record of e.r, after the save of the
			// versions, and changes the file node of e.r, which holds row 99,
			// a row of the save: the apply stops, where it committed before.
			name:   "an event trigger that rewrites a column of a key of a reached row",
			schema: strings.NewReplacer("{deadVersion}", deadVersion, "{rewrite}", retypeParent).Replace(rewrite),
			rows:   rewriteRows, files: rewriteFiles, tables: rewriteTables,
			wantErr: rewriteError(),
		},
		actionCase{
			// Issue 243, item 2: the rewrite puts row 2 in another place,
			// since the version of row 1 that no one sees stands before it, so
			// the table holds the row in another version, without an update
			// that the counts show. The order of the updates gives the row
			// nothing, so it gives 1, and the update of row 99 beyond the plan
			// fits in it, but the check of the storage finds e.r rewritten
			// after the save, and the apply stops.
			name:   "an event trigger that rewrites a column of a key of a reached row, beside a write of another row",
			schema: strings.NewReplacer("{deadVersion}", deadVersion, "{rewrite}", retypeParent+" "+touch99).Replace(rewrite),
			rows:   rewriteRows, files: rewriteFiles, tables: rewriteTables,
			wantErr: rewriteError(),
		},
		actionCase{
			// A new stop of ADR-0090: a rewrite that changes no value, as a
			// change of the type of note from text to varchar(50), after the
			// save, stops the apply all the same.
			name:   "an event trigger that rewrites a column of no key, changing no value",
			schema: strings.NewReplacer("{deadVersion}", "", "{rewrite}", "ALTER TABLE e.r ALTER COLUMN note TYPE varchar(50);").Replace(rewrite),
			rows:   rewriteRows, files: rewriteFiles, tables: rewriteTables,
			wantErr: rewriteError(),
		},
		actionCase{
			// A change of type from text to varchar without a length needs no
			// rewrite, and the apply commits.
			name:   "an event trigger that changes the type of a column of no key without a rewrite",
			schema: strings.NewReplacer("{deadVersion}", "", "{rewrite}", "ALTER TABLE e.r ALTER COLUMN note TYPE varchar;").Replace(rewrite),
			rows:   rewriteRows, files: rewriteFiles, tables: rewriteTables,
			wantRows: "[[1/b/n 2/b/m 99/n]]", wantUpdated: 2, wantUneven: "[]",
		},
		actionCase{
			// A new stop of ADR-0090: CLUSTER keeps the xmin of each row, and
			// on a table in the order of its index it can leave every row in
			// its place, but it changes the file node of the table, and the
			// apply stops.
			name:   "an event trigger that clusters the table in the order that it has",
			schema: strings.NewReplacer("{deadVersion}", "", "{rewrite}", "CLUSTER e.r USING r_pkey;").Replace(rewrite),
			rows:   rewriteRows, files: rewriteFiles, tables: rewriteTables,
			wantErr: rewriteError(),
		},
		actionCase{
			// A new stop of ADR-0090: a TRUNCATE of e.r after the save, with
			// an insertion of its rows as they were, gives e.r a new file
			// node, and the apply stops.
			name: "an event trigger that truncates the table and inserts its rows again",
			schema: strings.NewReplacer("{deadVersion}", "",
				"{rewrite}", "TRUNCATE e.r; INSERT INTO e.r VALUES (1, 'a', NULL, 'n'), (2, NULL, 'a', 'n'), (99, NULL, NULL, 'n');").Replace(rewrite),
			rows: rewriteRows, files: rewriteFiles, tables: rewriteTables,
			wantErr: rewriteError(),
		},
		actionCase{
			// So does a move of e.r to another tablespace, which changes no
			// value. The test needs a tablespace, which an in-place one gives.
			name:   "an event trigger that moves the table to another tablespace",
			schema: strings.NewReplacer("{deadVersion}", "", "{rewrite}", "ALTER TABLE e.r SET TABLESPACE {tablespace};").Replace(rewrite),
			rows:   rewriteRows, files: rewriteFiles, tables: rewriteTables,
			wantErr: rewriteError(),
		},
		actionCase{
			// Without the version of row 1 that no one sees, the rewrite puts
			// row 2 back at its place: the note does not hold, the row gives
			// nothing, and the update of row 99 stops the apply, as it did
			// without the note.
			name:   "an event trigger that rewrites a column of a key of a reached row in its place, beside a write of another row",
			schema: strings.NewReplacer("{deadVersion}", "", "{rewrite}", retypeParent+" "+touch99).Replace(rewrite),
			rows:   rewriteRows, files: rewriteFiles, tables: rewriteTables,
			wantErr: onUpdateError("e.r", `3 updates in the transaction of the apply, which foreign key "r_self" (ON UPDATE CASCADE) can make, and the plan has 2`),
		},
		actionCase{
			// An update of row 2 that an exception block rolls back counts,
			// and leaves the row in its version: the note does not hold, and
			// the apply stops, as it did without the note.
			name: "an event trigger that updates a reached row in a subtransaction that it rolls back",
			schema: strings.NewReplacer("{deadVersion}", "",
				"{rewrite}", "BEGIN UPDATE e.r SET note = 'z' WHERE id = 2; RAISE EXCEPTION 'undo'; EXCEPTION WHEN OTHERS THEN NULL; END;").Replace(rewrite),
			rows: rewriteRows, files: rewriteFiles, tables: rewriteTables,
			wantErr: onUpdateError("e.r", `3 updates in the transaction of the apply, which foreign key "r_self" (ON UPDATE CASCADE) can make, and the plan has 2`),
		},
		actionCase{
			// The trigger p_again, before the update of e.p, deletes row 2 of
			// e.r and inserts it again, with the parent code that the cascade
			// would write, so the row has another version without an update,
			// and the cascade finds no row; it writes row 99 beyond the plan.
			// The row gives 1, in which the update of row 99 fits, but the
			// deletion beyond the plan stops the apply: e.r is no tree whose
			// rows an update can move, where the pair would count as an update
			// and take the 1.
			name: "a trigger that deletes a reached row and inserts it again, beside a write of another row",
			schema: `CREATE SCHEMA e;
				CREATE TABLE e.p (id int PRIMARY KEY, x text NOT NULL UNIQUE);
				CREATE TABLE e.r (id int PRIMARY KEY, code text UNIQUE REFERENCES e.p (x) ON UPDATE CASCADE,
					parent_code text REFERENCES e.r (code) ON UPDATE CASCADE DEFERRABLE INITIALLY DEFERRED, note text, v text DEFAULT '');
				INSERT INTO e.p VALUES (1, 'a');
				INSERT INTO e.r (id, code, parent_code, note) VALUES (1, 'a', NULL, 'n'), (2, NULL, 'a', 'n'), (99, NULL, NULL, 'n');
				CREATE FUNCTION e.again() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN DELETE FROM e.r WHERE id = 2; INSERT INTO e.r (id, code, parent_code, note) VALUES (2, NULL, 'b', 'n');
					UPDATE e.r SET v = v || '+' WHERE id = 99; RETURN NEW; END $$;
				CREATE TRIGGER p_again BEFORE UPDATE ON e.p FOR EACH ROW EXECUTE FUNCTION e.again();`,
			rows: `SELECT string_agg(id || '/' || x, ' ' ORDER BY id) FROM e.p
				UNION ALL SELECT string_agg(concat_ws('/', id, code, parent_code, note, v), ' ' ORDER BY id) FROM e.r`,
			files:  map[string]string{"e/p.csv": "id,x\n1,b\n", "e/r.csv": "id,code,parent_code,note\n1,b,,n\n2,,b,m\n99,,,n\n"},
			tables: []declaration.Table{csvTable("e", "p", "id", "x"), csvTable("e", "r", "id", "code", "parent_code", "note")},
			wantErr: "table e.r: the database counted 1 deletion in the transaction of the apply, and the plan has 0\n" +
				countsBeyond + countsCauses + findTable + nameIt("{settings}", "e.r"),
		},
	)
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			for _, tt := range cases {
				t.Run(tt.name, func(t *testing.T) {
					if tt.refusedSince != 0 && srv.Major >= tt.refusedSince {
						t.Skipf("PostgreSQL %d refuses the schema", srv.Major)
					}
					db := database(t, srv)
					schema := strings.ReplaceAll(tt.schema, "{action}", "CASCADE")
					if strings.Contains(schema, "{tablespace}") {
						space := db.Name + "_space"
						if err := inPlaceTablespace(t, db, space); err != nil {
							t.Skipf("the server gives the test no tablespace: %v", err)
						}
						schema = strings.ReplaceAll(schema, "{tablespace}", quoteIdent(space))
					}
					db.Exec(t, schema)
					dir := writeFiles(t, tt.files)
					decl := &declaration.Declaration{Dir: dir, Tables: tt.tables}
					var settings *config.Settings
					if tt.settings != nil || tt.unplanned != nil {
						settings = config.New(tt.settings, tt.unplanned...)
					}
					before := fmt.Sprint(db.Query(t, tt.rows))
					r, err := applyWith(t, db, decl, settings, apply.Options{AllowDelete: tt.allowDelete, MaxDelete: apply.DefaultMaxDelete})
					if tt.wantErr == "" {
						if err != nil || r.Updated != tt.wantUpdated || len(r.Unplanned) != 0 || fmt.Sprint(r.Uneven) != tt.wantUneven {
							t.Fatalf("apply = %+v, %v, want %d updated, nothing unplanned, and uneven %s", r, err, tt.wantUpdated, tt.wantUneven)
						}
						if got := fmt.Sprint(db.Query(t, tt.rows)); got != tt.wantRows {
							t.Errorf("rows after the apply: %s, want %s", got, tt.wantRows)
						}
						if got := printed(t, r); tt.wantPrinted != "" && got != tt.wantPrinted {
							t.Errorf("the apply printed:\n%s\nwant:\n%s", got, tt.wantPrinted)
						}
						return
					}
					want := strings.ReplaceAll(tt.wantErr, "{settings}", filepath.Join(dir, config.FileName))
					if err == nil || err.Error() != want {
						t.Fatalf("apply = %+v, %v, want the error:\n%s", r, err, want)
					}
					if got := fmt.Sprint(db.Query(t, tt.rows)); got != before {
						t.Errorf("rows after the failed apply: %s, want %s", got, before)
					}
				})
			}
		})
	}
}

// The note of the rows that were written before the update of their table
// reads the match key and the version of the row alone (ADR-0089). A role
// that may not use the type of a column of a key, which the declaration does
// not name, applies the rows of issue 221 without that column: the apply
// commits without the note too, and the case guards against a record that
// copies the values of the columns of the keys. A role that holds its
// privileges on the columns of e.r alone may not read the version, a system
// column, which needs SELECT on the table: e.r gets no note, the same rows
// commit as without the note, and the case of issue 221, which declares the
// column of the key of e.r to itself, stops as it did before ADR-0089.
//
// The check of the versions of the rows that the plan does not show
// (ADR-0090) reads the tree through its top, which needs SELECT on the
// table too. A case of issue 240, item 2, where a trigger skips the update
// of the cascade of row 1 and another trigger updates row 99, which the
// plan does not show, in the room that it leaves, stops for a role with
// privileges on the tables, and commits, as before ADR-0090, for one with
// privileges on the columns alone.
func TestApplyCountsTheActionsOnUpdateForALimitedRole(t *testing.T) {
	const onTables = "GRANT USAGE ON SCHEMA e TO {role}; GRANT SELECT, INSERT, UPDATE, DELETE ON e.p, e.r TO {role};"
	const onColumns = "GRANT USAGE ON SCHEMA e TO {role}; GRANT SELECT, INSERT, UPDATE, DELETE ON e.p TO {role}; " +
		"GRANT SELECT (id, code, parent_code, note), INSERT (id, code, parent_code, note), UPDATE (code, parent_code, note) ON e.r TO {role};"
	withoutParent := map[string]string{"e/p.csv": "id,x\n1,b\n", "e/r.csv": "id,code,note\n1,b,n\n2,,m\n"}
	withoutParentTables := []declaration.Table{csvTable("e", "p", "id", "x"), csvTable("e", "r", "id", "code", "note")}
	// skipAndTouch adds row 99 to e.r, and the triggers of issue 240, item
	// 2: r_skip skips an update of the code that leaves the note, as the
	// cascade of row 1 is, and r_touch updates row 99 once, at the update of
	// the plan that changes the note of row 1.
	const skipAndTouch = `INSERT INTO e.r VALUES (99, NULL, NULL, 'n');
		CREATE FUNCTION e.skip() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.note IS NOT DISTINCT FROM OLD.note THEN RETURN NULL; END IF; RETURN NEW; END $$;
		CREATE TRIGGER r_skip BEFORE UPDATE OF code ON e.r FOR EACH ROW
			WHEN (OLD.code IS DISTINCT FROM NEW.code) EXECUTE FUNCTION e.skip();
		CREATE FUNCTION e.touch() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN UPDATE e.r SET note = note || '+' WHERE id = 99; RETURN NULL; END $$;
		CREATE TRIGGER r_touch AFTER UPDATE ON e.r FOR EACH ROW
			WHEN (NEW.id = 1 AND OLD.note IS DISTINCT FROM NEW.note) EXECUTE FUNCTION e.touch();`
	skipAndTouchFiles := map[string]string{"e/p.csv": "id,x\n1,b\n", "e/r.csv": "id,code,note\n1,b,m\n2,,m\n"}
	tests := []struct {
		name, grant string
		revokeType  bool
		// schema is added to the schema of the test.
		schema  string
		files   map[string]string
		tables  []declaration.Table
		wantErr string
		// wantRows, wantUpdated and wantUneven are the result of an apply
		// that commits, where they differ from the rows of issue 221.
		wantRows, wantUneven string
		wantUpdated          int
	}{
		{name: "without the type of a key", grant: onTables, revokeType: true, files: withoutParent, tables: withoutParentTables},
		{name: "with privileges on the columns", grant: onColumns, files: withoutParent, tables: withoutParentTables},
		{
			name: "with privileges on the columns, the case of issue 221", grant: onColumns,
			files:  map[string]string{"e/p.csv": "id,x\n1,b\n", "e/r.csv": "id,code,parent_code,note\n1,b,,n\n2,,b,m\n"},
			tables: []declaration.Table{csvTable("e", "p", "id", "x"), csvTable("e", "r", "id", "code", "parent_code", "note")},
			wantErr: onUpdateError("e.r", `3 updates in the transaction of the apply, which foreign keys "r_code_fkey" (ON UPDATE CASCADE) and `+
				`"r_parent_code_fkey" (ON UPDATE CASCADE) can make, and the plan allows from 1 to 2`),
		},
		{
			name: "with privileges on the tables, a case of issue 240", grant: onTables, schema: skipAndTouch,
			files: skipAndTouchFiles, tables: withoutParentTables,
			wantErr: unshownError("e.r", `1 row that the plan does not show, within the updates that foreign keys "r_code_fkey" (ON UPDATE CASCADE) and `+
				`"r_parent_code_fkey" (ON UPDATE CASCADE) can make: the database counted 4 updates, and the plan allows from 2 to 4`),
		},
		{
			name: "with privileges on the columns, a case of issue 240", grant: onColumns, schema: skipAndTouch,
			files: skipAndTouchFiles, tables: withoutParentTables,
			wantRows: "[[1/b/m 2/b/m 99/n+]]", wantUpdated: 3, wantUneven: "[]",
		},
	}
	const rows = `SELECT string_agg(concat_ws('/', id, code, parent_code, note), ' ' ORDER BY id) FROM e.r`
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					schema := `CREATE SCHEMA e;
						CREATE DOMAIN e.code_t AS text;
						CREATE TABLE e.p (id int PRIMARY KEY, x text NOT NULL UNIQUE);
						CREATE TABLE e.r (id int PRIMARY KEY, code text UNIQUE REFERENCES e.p (x) ON UPDATE CASCADE,
							parent_code e.code_t REFERENCES e.r (code) ON UPDATE CASCADE, note text);
						INSERT INTO e.p VALUES (1, 'a');
						INSERT INTO e.r VALUES (1, 'a', NULL, 'n'), (2, NULL, 'a', 'n');`
					schema += tt.schema
					if tt.revokeType {
						schema += "REVOKE USAGE ON TYPE e.code_t FROM PUBLIC;"
					}
					db.Exec(t, schema)
					cfg := db.Role(t, "applier")
					db.Exec(t, strings.ReplaceAll(tt.grant, "{role}", quoteIdent(cfg.User)))
					dir := writeFiles(t, tt.files)
					before := fmt.Sprint(db.Query(t, rows))
					s, err := ConnectConfig(runContext(t), cfg, Options{Dir: dir, Apply: true})
					if err != nil {
						t.Fatal(err)
					}
					r, err := apply.Run(t.Context(), &declaration.Declaration{Dir: dir, Tables: tt.tables}, nil, s, apply.Options{MaxDelete: apply.DefaultMaxDelete})
					if err := s.Close(context.Background()); err != nil {
						t.Error(err)
					}
					if tt.wantErr != "" {
						want := strings.ReplaceAll(tt.wantErr, "{settings}", filepath.Join(dir, config.FileName))
						if err == nil || err.Error() != want {
							t.Fatalf("apply = %+v, %v, want the error:\n%s", r, err, want)
						}
						if got := fmt.Sprint(db.Query(t, rows)); got != before {
							t.Errorf("rows after the failed apply: %s, want %s", got, before)
						}
						return
					}
					want, updated, uneven := "[[1/b/n 2/b/m]]", 2, "[{e.r update 1 2}]"
					if tt.wantRows != "" {
						want, updated, uneven = tt.wantRows, tt.wantUpdated, tt.wantUneven
					}
					if err != nil || r.Updated != updated || fmt.Sprint(r.Uneven) != uneven {
						t.Fatalf("apply = %+v, %v, want %d updated and uneven %s", r, err, updated, uneven)
					}
					if got := fmt.Sprint(db.Query(t, rows)); got != want {
						t.Errorf("rows after the apply: %s, want %s", got, want)
					}
				})
			}
		})
	}
}

// The check of the versions of the rows that the plan does not show reads
// the declared tables of a tree that the role may read as a whole, and holds
// the rest of the tree to no update and no deletion by the counts of the
// database (ADR-0091), so it needs no privilege on the top of the tree, and
// reads no foreign partition. The keys of app.b_one, a declared partition,
// reach row 1, and the trigger b_second, before the first action, writes the
// column of the second key, which leaves room 1, in which the trigger
// b_touch updates row 99 of app.b_two, which the plan does not show. The
// apply stops for a role that may read the top, and, where the check of
// ADR-0090 left the tree out and the apply committed, for a role without
// USAGE on the schema of the top (issue 247, item 2), one without SELECT on
// it, one for which row-level security is in effect on it (issue 247, item
// 3), and in a tree with a foreign partition whose server cannot be reached.
// A role that may read app.b_one by its columns alone leaves the tree out,
// as before (issue 247, item 5), and so does an update of a foreign row
// through postgres_fdw, which no count of the transaction holds (issue 247,
// item 4): both commit. Where the deletion of row 3 of app.a sets owner of
// row 77 of app.b_two to NULL, as the plan shows, the check reads the tree
// through its top, as under ADR-0090: the apply stops for a role that may
// read the top, and the tree is left out, and the apply commits, for a role
// without SELECT on the top and in a tree with a foreign partition.
//
// The rest of the tree is held by the counts of the transaction alone, and
// the database counts no write of a statement that runs with track_counts
// off, as in a function with SET track_counts = off, which a superuser can
// make SECURITY DEFINER for any role: such an update of row 99 of app.b_two
// commits. That is a limit of ADR-0091, where ADR-0090 stopped the apply by
// the versions, and no count of an apply holds such a write, in any table.
// The same update of row 77 of the declared partition still stops the
// apply, by its versions.
func TestApplyChecksATreeByItsDeclaredTables(t *testing.T) {
	// The keys and the triggers are those of the partition, and b_touch,
	// SECURITY DEFINER, runs {touch} whatever the role of the apply, with the
	// options {options}. {top} is the schema of the top, and {pk} its primary
	// key, which a tree with a foreign partition cannot have: app.b_one then
	// gets one of its own ({onePk}).
	const schema = `CREATE SCHEMA app; CREATE SCHEMA hidden;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE {top}.b (id int, part text, first text, second text, note text, owner int{pk}) PARTITION BY LIST (part);
		CREATE TABLE app.b_one PARTITION OF {top}.b FOR VALUES IN ('one');
		CREATE TABLE app.b_two PARTITION OF {top}.b FOR VALUES IN ('two');
		ALTER TABLE app.b_one {onePk}ADD FOREIGN KEY (first) REFERENCES app.a (code) ON UPDATE CASCADE,
			ADD FOREIGN KEY (second) REFERENCES app.a (code) ON UPDATE CASCADE;
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO {top}.b VALUES (1, 'one', 'x', 'x', 'n'), (99, 'two', 'z', 'z', 'n');
		CREATE FUNCTION app.second() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN NEW.second := NEW.first; RETURN NEW; END $$;
		CREATE TRIGGER b_second BEFORE UPDATE OF first ON app.b_one FOR EACH ROW
			WHEN (OLD.first IS DISTINCT FROM NEW.first) EXECUTE FUNCTION app.second();
		CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER{options} AS $$
			BEGIN {touch} RETURN NULL; END $$;
		CREATE TRIGGER b_touch AFTER UPDATE OF first ON app.b_one FOR EACH ROW
			WHEN (OLD.first IS DISTINCT FROM NEW.first) EXECUTE FUNCTION app.touch();`
	const touchTwo = "UPDATE app.b_two SET note = note || '+' WHERE id = 99;"
	// uncounted is the option of b_touch that takes its writes out of every
	// count of the transaction.
	const uncounted = " SET track_counts = off"
	const writes = "GRANT USAGE ON SCHEMA app TO {role}; GRANT SELECT, INSERT, UPDATE, DELETE ON app.a, app.b_one TO {role};"
	// owner is the foreign key of app.b_two whose action ON DELETE SET NULL
	// writes row 77 where the apply deletes row 3 of app.a.
	const owner = `ALTER TABLE app.b_two ADD FOREIGN KEY (owner) REFERENCES app.a (id) ON DELETE SET NULL;
		INSERT INTO app.a VALUES (3, 'w'); INSERT INTO app.b_two VALUES (77, 'two', 'z', 'z', 'n', 3);`
	// unshown is the error of the check of the versions that reads the tree
	// through its top, for row 99 of app.b_two.
	unshown := unshownError("app.b", `1 row that the plan does not show, within the updates that foreign keys "b_one_first_fkey" (ON UPDATE CASCADE) and `+
		`"b_one_second_fkey" (ON UPDATE CASCADE) can make: the database counted 3 updates, and the plan allows from 1 to 3`)
	stop := func(top string) string {
		return outsideError(top+".b", `1 update in partition app.b_two in the transaction of the apply, where the plan shows no row, within the updates that foreign keys `+
			`"b_one_first_fkey" (ON UPDATE CASCADE) and "b_one_second_fkey" (ON UPDATE CASCADE) can make: the database counted 2 updates, and the plan allows from 0 to 2`)
	}
	// The foreign partition of item 4 of issue 247 reaches app.far_store of
	// the same database through the server of the test, as the superuser.
	far := func(db testDB) string {
		return fmt.Sprintf(`CREATE EXTENSION postgres_fdw;
			CREATE TABLE app.far_store (id int, part text, first text, second text, note text, owner int);
			INSERT INTO app.far_store VALUES (99, 'far', 'z', 'z', 'n');
			CREATE SERVER far FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port '5432', dbname %s);
			CREATE USER MAPPING FOR CURRENT_USER SERVER far OPTIONS (user %s, password %s);
			CREATE FOREIGN TABLE app.b_far PARTITION OF app.b FOR VALUES IN ('far') SERVER far OPTIONS (schema_name 'app', table_name 'far_store');`,
			quoteLiteral(db.Name), quoteLiteral(db.Config.User), quoteLiteral(db.Config.Password))
	}
	tests := []struct {
		// options are the options of app.touch, after SECURITY DEFINER.
		name, top, grant, extra, touch, options string
		// far adds the foreign partition app.b_far, whose server is the one
		// of the test, noKey leaves the top without its primary key, and
		// deletes adds owner, and applies app.a in mode sync, which deletes
		// row 3.
		far, noKey, deletes bool
		// wantErr is the error of the apply, and wantRows the rows after an
		// apply that commits.
		wantErr, wantRows string
	}{
		{name: "a role that may read the top", top: "app", grant: writes + " GRANT SELECT ON app.b TO {role};", wantErr: stop("app")},
		{name: "a role without USAGE on the schema of the top", top: "hidden", grant: writes + " GRANT SELECT ON hidden.b TO {role};", wantErr: stop("hidden")},
		{name: "a role without SELECT on the top", top: "app", grant: writes, wantErr: stop("app")},
		{
			name: "a role for which row-level security is in effect on the top", top: "app", grant: writes + " GRANT SELECT ON app.b TO {role};",
			extra: "ALTER TABLE app.b ENABLE ROW LEVEL SECURITY; CREATE POLICY every ON app.b USING (true);", wantErr: stop("app"),
		},
		{
			// The server of the foreign table cannot be reached, and the check
			// reads no relation outside the declared partition.
			name: "a tree with a foreign partition whose server cannot be reached", top: "app", noKey: true,
			extra: `CREATE EXTENSION postgres_fdw;
				CREATE SERVER far FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port '1', dbname 'none');
				CREATE FOREIGN TABLE app.b_far PARTITION OF app.b FOR VALUES IN ('far') SERVER far;`,
			wantErr: stop("app"),
		},
		{
			name: "a role that may read the declared partition by its columns alone", top: "app",
			grant: "GRANT USAGE ON SCHEMA app TO {role}; GRANT SELECT, INSERT, UPDATE, DELETE ON app.a TO {role}; GRANT SELECT ON app.b TO {role}; " +
				"GRANT SELECT (id, part, first, second, note), INSERT (id, part, first, second, note), UPDATE (first, second, note) ON app.b_one TO {role};",
			wantRows: "[[1/y 2/z] [1/one/y/y/n 99/two/z/z/n+] [99/far/z/z/n]]",
		},
		{
			// The update of the foreign row goes through postgres_fdw, in
			// another session of the server, so no count of the transaction of
			// the apply holds it.
			name: "a tree with a foreign partition whose row a trigger updates through the foreign table", top: "app", noKey: true, far: true,
			touch: "UPDATE app.b_far SET note = note || '+' WHERE id = 99;", wantRows: "[[1/y 2/z] [1/one/y/y/n 99/two/z/z/n] [99/far/z/z/n+]]",
		},
		{
			// The named limit: no count holds the update of row 99 of app.b_two
			// by b_touch, and the check of the versions reads no row outside
			// the declared partition, so the apply commits.
			name: "a role that may read the top, and a write of another partition by a function that turns track_counts off", top: "app",
			grant: writes + " GRANT SELECT ON app.b TO {role};", options: uncounted, wantRows: "[[1/y 2/z] [1/one/y/y/n 99/two/z/z/n+] [99/far/z/z/n]]",
		},
		{
			// No count holds the update of row 77 either, but the check of the
			// versions finds it.
			name: "a role that may read the top, and a write of the declared partition by a function that turns track_counts off", top: "app",
			grant: writes + " GRANT SELECT ON app.b TO {role};", options: uncounted,
			extra: "INSERT INTO app.b_one VALUES (77, 'one', 'z', 'z', 'n');", touch: "UPDATE app.b_one SET note = note || '+' WHERE id = 77;",
			wantErr: unshownError("app.b", `1 row that the plan does not show, within the updates that foreign keys "b_one_first_fkey" (ON UPDATE CASCADE) and `+
				`"b_one_second_fkey" (ON UPDATE CASCADE) can make: the database counted 1 update, and the plan allows from 0 to 2`),
		},
		{
			name: "a role that may read the top, where a deletion writes another partition", top: "app", deletes: true,
			grant: writes + " GRANT SELECT ON app.b, app.b_two TO {role};", wantErr: unshown,
		},
		{
			name: "a role without SELECT on the top, where a deletion writes another partition", top: "app", deletes: true,
			grant: writes + " GRANT SELECT ON app.b_two TO {role};", wantRows: "[[1/y 2/z] [1/one/y/y/n 77/two/z/z/n 99/two/z/z/n+] [99/far/z/z/n]]",
		},
		{
			name: "a tree with a foreign partition whose server cannot be reached, where a deletion writes another partition", top: "app", noKey: true, deletes: true,
			extra: `CREATE EXTENSION postgres_fdw;
				CREATE SERVER far FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port '1', dbname 'none');
				CREATE FOREIGN TABLE app.b_far PARTITION OF app.b FOR VALUES IN ('far') SERVER far;`,
			wantRows: "[[1/y 2/z] [1/one/y/y/n 77/two/z/z/n 99/two/z/z/n+] [99/far/z/z/n]]",
		},
	}
	files := map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/b_one.csv": "id,part,first,second,note\n1,one,y,y,n\n"}
	tables := []declaration.Table{csvTable("app", "a", "id", "code"), csvTable("app", "b_one", "id", "part", "first", "second", "note")}
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					pk, onePk := ", PRIMARY KEY (id, part)", ""
					if tt.noKey {
						pk, onePk = "", "ADD PRIMARY KEY (id, part), "
					}
					touch := tt.touch
					if touch == "" {
						touch = touchTwo
					}
					extra := tt.extra
					if tt.far {
						extra += far(db)
					} else {
						extra += "CREATE TABLE app.far_store (id int, part text, first text, second text, note text, owner int); INSERT INTO app.far_store VALUES (99, 'far', 'z', 'z', 'n');"
					}
					var settings *config.Settings
					if tt.deletes {
						extra += owner
						settings = config.New(map[declaration.TableName]config.Table{tn("app", "a"): {Mode: config.ModeSync}})
					}
					db.Exec(t, strings.NewReplacer("{top}", tt.top, "{pk}", pk, "{onePk}", onePk, "{touch}", touch, "{options}", tt.options).Replace(schema)+extra)
					rows := `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
						UNION ALL SELECT string_agg(concat_ws('/', id, part, first, second, note, owner), ' ' ORDER BY id)
						FROM (SELECT * FROM app.b_one UNION ALL SELECT * FROM app.b_two) AS b
						UNION ALL SELECT string_agg(concat_ws('/', id, part, first, second, note), ' ' ORDER BY id) FROM app.far_store`
					cfg := db.Config
					if tt.grant != "" {
						cfg = db.Role(t, "applier")
						db.Exec(t, strings.ReplaceAll(tt.grant, "{role}", quoteIdent(cfg.User)))
					}
					dir := writeFiles(t, files)
					before := fmt.Sprint(db.Query(t, rows))
					s, err := ConnectConfig(runContext(t), cfg, Options{Dir: dir, Apply: true})
					if err != nil {
						t.Fatal(err)
					}
					r, err := apply.Run(t.Context(), &declaration.Declaration{Dir: dir, Tables: tables}, settings, s,
						apply.Options{AllowDelete: tt.deletes, MaxDelete: apply.DefaultMaxDelete})
					if err := s.Close(context.Background()); err != nil {
						t.Error(err)
					}
					if tt.wantErr != "" {
						want := strings.ReplaceAll(tt.wantErr, "{settings}", filepath.Join(dir, config.FileName))
						if err == nil || err.Error() != want {
							t.Fatalf("apply = %+v, %v, want the error:\n%s", r, err, want)
						}
						if got := fmt.Sprint(db.Query(t, rows)); got != before {
							t.Errorf("rows after the failed apply: %s, want %s", got, before)
						}
						return
					}
					if err != nil || r.Updated != 1 || len(r.Unplanned) != 0 || fmt.Sprint(r.Uneven) != "[{app.b_one update 0 1}]" {
						t.Fatalf("apply = %+v, %v, want 1 updated, nothing unplanned, and uneven [{app.b_one update 0 1}]", r, err)
					}
					if got := fmt.Sprint(db.Query(t, rows)); got != tt.wantRows {
						t.Errorf("rows after the apply: %s, want %s", got, tt.wantRows)
					}
				})
			}
		})
	}
}

// TestApplyChecksAPartitionThatAnotherSessionAdds runs an apply whose tree
// the check of the versions holds (ADR-0090, ADR-0091) while another session
// adds a partition to the tree, of a declared partition, app.b_one, or of
// the declared partitioned table at the top, app.b.
//
// Before the save, the other session holds app.a in ACCESS EXCLUSIVE mode,
// so the apply waits for its first lock on app.a, after its snapshot, and
// before it holds a lock on app.b: the other session then attaches or
// creates a partition, also in a tree with a default partition, which needs
// a lock on that partition too. The partition lies outside the declared
// partition, whose rows alone the save holds, and the counts follow the
// newest catalogs, so the apply commits, unless a trigger updates a row of
// it in the room of the actions, which stops the apply with the line of the
// writes outside the declared tables. The transaction does not see such a
// partition in the tree, so an event trigger that detaches or drops it after
// the save changes no relation of the tree that the transaction sees, and
// the apply commits, where under ADR-0090 it stopped with the line of the
// partitions.
//
// Below a declared partitioned table, the statement before the save lists
// the partitions of the tree as the newest catalogs hold them. Between it
// and the save, an event trigger at the end of that statement waits for a
// lock that the other session holds, which then attaches a partition, as it
// can there: the plan holds ACCESS SHARE on app.b, which holds off a CREATE
// TABLE ... PARTITION OF, and not an ATTACH PARTITION. The scan of the save
// can read the rows of that partition, but neither list of the save holds
// it, so the apply stops before its commit with the line of another session,
// and the next apply commits.
//
// After the save, the other session holds app.b_one in SHARE mode, so the
// apply waits in its first write, after the save, and then attaches a
// partition, at the top or below a partition of a partition, which needs no
// more than SHARE UPDATE EXCLUSIVE on the partitioned table. Outside a
// declared partition, the apply commits, unless a trigger updates a row of
// the partition in the room, which stops it with the line of the writes
// outside the declared tables. Below a declared partitioned table, whose
// foreign keys make an attach take a lock on the referenced table, which the
// first write holds off, the other session attaches it while an event
// trigger at the end of the creation of a record of the allowance, after the
// save and before the first write, waits for a lock that the session holds.
// The save holds no row of that partition, so the apply stops before its
// commit, with a line that names the other session, and the advice to run
// the apply again; the next apply saves the rows of the partition, and
// commits.
func TestApplyChecksAPartitionThatAnotherSessionAdds(t *testing.T) {
	const schema = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int, part text, first text, second text, note text, PRIMARY KEY (id, part)) PARTITION BY LIST (part);
		CREATE TABLE app.b_one PARTITION OF app.b FOR VALUES IN ('one');
		CREATE TABLE app.b_two PARTITION OF app.b FOR VALUES IN ('two');
		ALTER TABLE app.b_one ADD FOREIGN KEY (first) REFERENCES app.a (code) ON UPDATE CASCADE,
			ADD FOREIGN KEY (second) REFERENCES app.a (code) ON UPDATE CASCADE;
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO app.b VALUES (1, 'one', 'x', 'x', 'n'), (99, 'two', 'z', 'z', 'n');`
	const newTable = `CREATE TABLE app.b_new (id int NOT NULL, part text NOT NULL, first text, second text, note text);
		INSERT INTO app.b_new VALUES (500, 'new', 'z', 'z', 'n');`
	// The trigger before the update of app.b_one writes the column of the
	// second key with the first action, so the second action finds no row,
	// and the trigger after it updates a row of app.b_new in that room.
	const touchNew = `CREATE FUNCTION app.second() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN NEW.second := NEW.first; RETURN NEW; END $$;
		CREATE TRIGGER b_second BEFORE UPDATE OF first ON app.b_one FOR EACH ROW
			WHEN (OLD.first IS DISTINCT FROM NEW.first) EXECUTE FUNCTION app.second();
		CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN UPDATE app.b_new SET note = note || '+' WHERE id = 500; RETURN NULL; END $$;
		CREATE TRIGGER b_touch AFTER UPDATE OF first ON app.b_one FOR EACH ROW
			WHEN (OLD.first IS DISTINCT FROM NEW.first) EXECUTE FUNCTION app.touch();`
	const subpartition = `CREATE TABLE app.b_sub PARTITION OF app.b FOR VALUES IN ('s1', 's2') PARTITION BY LIST (part);
		CREATE TABLE app.b_sub1 PARTITION OF app.b_sub FOR VALUES IN ('s1');
		CREATE TABLE app.b_s2 (id int NOT NULL, part text NOT NULL, first text, second text, note text);
		INSERT INTO app.b_s2 VALUES (600, 's2', 'z', 'z', 'n');`
	const rows = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(concat_ws('/', id, part, first, second, note), ' ' ORDER BY id) FROM app.b_one`
	const attached = "table app.b: another session attached or created a partition in the tree of the table during or after the first write of the apply, " +
		"so the apply cannot tell whether its transaction changed rows of that partition\n" +
		"another session attached or created a partition in the tree of the table during or after the first write of the apply, so the apply stops before its commit: " +
		"run the apply again, and make schema changes before an apply, not while it runs"
	const attach = "ALTER TABLE app.b ATTACH PARTITION app.b_new FOR VALUES IN ('new')"
	const beforeSave, afterSave = "LOCK TABLE app.a IN ACCESS EXCLUSIVE MODE", "LOCK TABLE app.b_one IN SHARE MODE"
	// atList is an event trigger that waits, once, at the end of the
	// statement before the save, which creates a temporary table whose one
	// column is "rel", for a lock on public.gate, which inWindow holds.
	const atList = `CREATE TABLE public.gate ();
		CREATE FUNCTION public.at_list() RETURNS event_trigger LANGUAGE plpgsql AS $$
		BEGIN IF COALESCE(current_setting('test.at_list', true), '') = '' AND EXISTS (SELECT FROM pg_catalog.pg_event_trigger_ddl_commands() AS c
			WHERE (SELECT pg_catalog.array_agg(a.attname::text) FROM pg_catalog.pg_attribute AS a
				WHERE a.attrelid = c.objid AND a.attnum > 0 AND NOT a.attisdropped) = ARRAY['rel']) THEN
			PERFORM set_config('test.at_list', 'done', true); LOCK TABLE public.gate IN ACCESS SHARE MODE; END IF; END $$;
		CREATE EVENT TRIGGER at_list ON ddl_command_end WHEN TAG IN ('CREATE TABLE AS') EXECUTE FUNCTION public.at_list();`
	const inWindow = "LOCK TABLE public.gate IN ACCESS EXCLUSIVE MODE"
	// atRecord is an event trigger that runs body once, at the end of the
	// creation of a record of the allowance, the temporary table with a
	// column "deleted", after the save.
	atRecord := func(body string) string {
		return `CREATE FUNCTION public.at_record() RETURNS event_trigger LANGUAGE plpgsql AS $$
			BEGIN IF COALESCE(current_setting('test.at_record', true), '') = '' AND EXISTS (SELECT FROM pg_catalog.pg_event_trigger_ddl_commands() AS c
				JOIN pg_catalog.pg_attribute AS a ON a.attrelid = c.objid WHERE a.attname = 'deleted' AND NOT a.attisdropped) THEN
				PERFORM set_config('test.at_record', 'done', true); ` + body + ` END IF; END $$;
			CREATE EVENT TRIGGER at_record ON ddl_command_end WHEN TAG IN ('CREATE TABLE AS') EXECUTE FUNCTION public.at_record();`
	}
	// atRecordGate waits at the record, after the save and before the first
	// write, for a lock on public.gate, which inWindow holds: the foreign
	// keys of app.b, which the declared top has, make an attach take a lock
	// on app.a, which the first write holds off until the commit.
	atRecordGate := "CREATE TABLE public.gate ();" + atRecord("LOCK TABLE public.gate IN ACCESS SHARE MODE;")
	// outside is the error of a write of row 500 of app.b_new, outside the
	// declared partition.
	outside := outsideError("app.b", `1 update in partition app.b_new in the transaction of the apply, where the plan shows no row, `+
		`within the updates that foreign keys "b_one_first_fkey" (ON UPDATE CASCADE) and "b_one_second_fkey" (ON UPDATE CASCADE) can make: `+
		`the database counted 2 updates, and the plan allows from 0 to 2`)
	// The declaration names app.b_one, or, with top, app.b, with its rows as
	// they are stored but for row 1, and the keys are those of app.b: the
	// actions of keys of a partition do not give the declared partitioned
	// table the room that the check holds.
	files := func(top bool) map[string]string {
		if top {
			return map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/b.csv": "id,part,first,second,note\n1,one,y,y,n\n99,two,z,z,n\n"}
		}
		return map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/b_one.csv": "id,part,first,second,note\n1,one,y,y,n\n"}
	}
	decl := func(dir string, top bool) *declaration.Declaration {
		name := "b_one"
		if top {
			name = "b"
		}
		return &declaration.Declaration{Dir: dir, Tables: []declaration.Table{
			csvTable("app", "a", "id", "code"), csvTable("app", name, "id", "part", "first", "second", "note"),
		}}
	}
	tests := []struct {
		name, extra, lock, change string
		// top declares app.b in place of app.b_one.
		top bool
		// wantErr is the error of the apply, and next whether the next
		// apply commits.
		wantErr string
		next    bool
	}{
		{name: "an attach before the save", extra: newTable, lock: beforeSave, change: attach},
		{name: "a partition created before the save", lock: beforeSave, change: "CREATE TABLE app.b_new PARTITION OF app.b FOR VALUES IN ('new')"},
		{
			name: "an attach before the save, in a tree with a default partition", extra: "CREATE TABLE app.b_rest PARTITION OF app.b DEFAULT;" + newTable,
			lock: beforeSave, change: attach,
		},
		{
			name: "an attach before the save, and a row of the partition that a trigger updates in the room", extra: newTable + touchNew,
			lock: beforeSave, change: attach, wantErr: outside,
		},
		{
			name: "an attach before the save, and a detach of that partition after the save", extra: newTable + atRecord("ALTER TABLE app.b DETACH PARTITION app.b_new;"),
			lock: beforeSave, change: attach,
		},
		{
			name: "an attach before the save, and a drop of that partition after the save", extra: newTable + atRecord("DROP TABLE app.b_new;"),
			lock: beforeSave, change: attach,
		},
		{
			name: "an attach between the list of the partitions and the save, of the declared top", extra: newTable + atList, lock: inWindow, change: attach, top: true,
			wantErr: attached, next: true,
		},
		{name: "an attach after the save", extra: newTable, lock: afterSave, change: attach},
		{
			name: "an attach after the save, and a row of the partition that a trigger updates in the room", extra: newTable + touchNew,
			lock: afterSave, change: attach, wantErr: outside,
		},
		{name: "an attach after the save, of the declared top", extra: newTable + atRecordGate, lock: inWindow, change: attach, top: true, wantErr: attached, next: true},
		{
			name: "an attach below a partition of a partition after the save", extra: subpartition, lock: afterSave,
			change: "ALTER TABLE app.b_sub ATTACH PARTITION app.b_s2 FOR VALUES IN ('s2')",
		},
		{
			name: "an attach below a partition of a partition after the save, of the declared top", extra: subpartition + atRecordGate, lock: inWindow,
			change: "ALTER TABLE app.b_sub ATTACH PARTITION app.b_s2 FOR VALUES IN ('s2')", top: true, wantErr: attached, next: true,
		},
	}
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					keys := schema
					if tt.top {
						keys = strings.Replace(schema, "ALTER TABLE app.b_one ADD FOREIGN KEY", "ALTER TABLE app.b ADD FOREIGN KEY", 1)
					}
					db.Exec(t, keys+tt.extra)
					dir := writeFiles(t, files(tt.top))
					before := fmt.Sprint(db.Query(t, rows))
					locker := holder(t, db, tt.lock)
					s, err := ConnectConfig(runContext(t), db.Config, Options{Dir: dir, Apply: true})
					if err != nil {
						t.Fatal(err)
					}
					type result struct {
						r   *apply.Result
						err error
					}
					uneven := "[{app.b_one update 0 1}]"
					if tt.top {
						uneven = "[{app.b update 0 1}]"
					}
					done := make(chan result, 1)
					go func() {
						r, err := apply.Run(t.Context(), decl(dir, tt.top), nil, s, apply.Options{MaxDelete: apply.DefaultMaxDelete})
						done <- result{r, err}
					}()
					waitForBackend(t, db, "wait_event_type = 'Lock'")
					if _, err := locker.Exec(t.Context(), tt.change); err != nil {
						t.Fatal(err)
					}
					if err := locker.Commit(t.Context()); err != nil {
						t.Fatal(err)
					}
					got := <-done
					if err := s.Close(context.Background()); err != nil {
						t.Error(err)
					}
					if tt.wantErr == "" {
						if got.err != nil || got.r.Updated != 1 || fmt.Sprint(got.r.Uneven) != uneven {
							t.Fatalf("apply = %+v, %v, want 1 updated, and uneven %s", got.r, got.err, uneven)
						}
						if after, want := fmt.Sprint(db.Query(t, rows)), "[[1/y 2/z] [1/one/y/y/n]]"; after != want {
							t.Errorf("rows after the apply: %s, want %s", after, want)
						}
						return
					}
					want := strings.ReplaceAll(tt.wantErr, "{settings}", filepath.Join(dir, config.FileName))
					if got.err == nil || got.err.Error() != want {
						t.Fatalf("apply = %+v, %v, want the error:\n%s", got.r, got.err, want)
					}
					if after := fmt.Sprint(db.Query(t, rows)); after != before {
						t.Errorf("rows after the failed apply: %s, want %s", after, before)
					}
					if !tt.next {
						return
					}
					r, err := applyWith(t, db, decl(dir, tt.top), nil, apply.Options{MaxDelete: apply.DefaultMaxDelete})
					if err != nil || r.Updated != 1 || fmt.Sprint(r.Uneven) != uneven {
						t.Fatalf("the next apply = %+v, %v, want 1 updated, and uneven %s", r, err, uneven)
					}
					if after, want := fmt.Sprint(db.Query(t, rows)), "[[1/y 2/z] [1/one/y/y/n]]"; after != want {
						t.Errorf("rows after the next apply: %s, want %s", after, want)
					}
				})
			}
		})
	}
}

// TestApplyCommitsBesideAConcurrentDetachOfAnotherSession runs an apply of a
// declared partition whose tree the check of the versions holds (ADR-0090),
// in which another session attaches a partition before the save, as in
// TestApplyChecksAPartitionThatAnotherSessionAdds, and runs a DETACH
// PARTITION ... CONCURRENTLY of that partition, or of a partition that the
// transaction sees, after the save, while an event trigger at the end of the
// creation of a record of the allowance waits for a lock that the test
// holds. The apply holds no lock on the partitioned table or on the other
// partitions by then: the save reads the declared partition alone, and the
// lists of the relations of the tree take no lock (ADR-0091). So both
// transactions of the detach end before the apply goes on, and the apply,
// whose transaction still sees the partition in the tree, as before its
// first write, commits.
func TestApplyCommitsBesideAConcurrentDetachOfAnotherSession(t *testing.T) {
	const schema = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int, part text, first text, second text, note text, PRIMARY KEY (id, part)) PARTITION BY LIST (part);
		CREATE TABLE app.b_one PARTITION OF app.b FOR VALUES IN ('one');
		CREATE TABLE app.b_two PARTITION OF app.b FOR VALUES IN ('two');
		ALTER TABLE app.b_one ADD FOREIGN KEY (first) REFERENCES app.a (code) ON UPDATE CASCADE,
			ADD FOREIGN KEY (second) REFERENCES app.a (code) ON UPDATE CASCADE;
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO app.b VALUES (1, 'one', 'x', 'x', 'n'), (99, 'two', 'z', 'z', 'n');
		CREATE TABLE app.b_new (id int NOT NULL, part text NOT NULL, first text, second text, note text);
		INSERT INTO app.b_new VALUES (500, 'new', 'z', 'z', 'n');
		CREATE TABLE public.gate ();
		CREATE FUNCTION public.at_record() RETURNS event_trigger LANGUAGE plpgsql AS $$
			BEGIN IF COALESCE(current_setting('test.at_record', true), '') = '' AND EXISTS (SELECT FROM pg_catalog.pg_event_trigger_ddl_commands() AS c
				JOIN pg_catalog.pg_attribute AS a ON a.attrelid = c.objid WHERE a.attname = 'deleted' AND NOT a.attisdropped) THEN
				PERFORM set_config('test.at_record', 'done', true); LOCK TABLE public.gate IN ACCESS SHARE MODE; END IF; END $$;
		CREATE EVENT TRIGGER at_record ON ddl_command_end WHEN TAG IN ('CREATE TABLE AS') EXECUTE FUNCTION public.at_record();`
	const rows = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(concat_ws('/', id, part, first, second, note), ' ' ORDER BY id) FROM app.b_one`
	files := map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/b_one.csv": "id,part,first,second,note\n1,one,y,y,n\n"}
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			for _, partition := range []string{"app.b_new", "app.b_two"} {
				t.Run(partition, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, schema)
					dir := writeFiles(t, files)
					decl := &declaration.Declaration{Dir: dir, Tables: []declaration.Table{
						csvTable("app", "a", "id", "code"), csvTable("app", "b_one", "id", "part", "first", "second", "note"),
					}}
					beforeSave := holder(t, db, "LOCK TABLE app.a IN ACCESS EXCLUSIVE MODE")
					gate := holder(t, db, "LOCK TABLE public.gate IN ACCESS EXCLUSIVE MODE")
					s, err := ConnectConfig(runContext(t), db.Config, Options{Dir: dir, Apply: true})
					if err != nil {
						t.Fatal(err)
					}
					type result struct {
						r   *apply.Result
						err error
					}
					done := make(chan result, 1)
					go func() {
						r, err := apply.Run(t.Context(), decl, nil, s, apply.Options{MaxDelete: apply.DefaultMaxDelete})
						done <- result{r, err}
					}()
					waitForBackend(t, db, "wait_event_type = 'Lock'")
					if _, err := beforeSave.Exec(t.Context(), "ALTER TABLE app.b ATTACH PARTITION app.b_new FOR VALUES IN ('new')"); err != nil {
						t.Fatal(err)
					}
					if err := beforeSave.Commit(t.Context()); err != nil {
						t.Fatal(err)
					}
					waitForBackend(t, db, "pid IN (SELECT pid FROM pg_catalog.pg_locks WHERE NOT granted AND relation = 'public.gate'::regclass)")
					detached := make(chan error, 1)
					go func() {
						conn, err := pgx.ConnectConfig(context.Background(), db.Config)
						if err != nil {
							detached <- err
							return
						}
						defer func() { _ = conn.Close(context.Background()) }()
						_, err = conn.Exec(context.Background(), "ALTER TABLE app.b DETACH PARTITION "+partition+" CONCURRENTLY")
						detached <- err
					}()
					select {
					case err := <-detached:
						if err != nil {
							t.Fatalf("the detach of %s: %v", partition, err)
						}
					case <-time.After(time.Minute):
						t.Fatalf("the detach of %s did not end before the apply went on", partition)
					}
					inherits := "SELECT count(*) FROM pg_catalog.pg_inherits WHERE inhrelid = '" + partition + "'::regclass"
					if got := fmt.Sprint(db.Query(t, inherits)); got != "[[0]]" {
						t.Errorf("%s is still a partition after its detach: %s", partition, got)
					}
					if err := gate.Commit(t.Context()); err != nil {
						t.Fatal(err)
					}
					got := <-done
					if err := s.Close(context.Background()); err != nil {
						t.Error(err)
					}
					if got.err != nil || got.r.Updated != 1 || fmt.Sprint(got.r.Uneven) != "[{app.b_one update 0 1}]" {
						t.Fatalf("apply = %+v, %v, want 1 updated, and uneven [{app.b_one update 0 1}]", got.r, got.err)
					}
					if after, want := fmt.Sprint(db.Query(t, rows)), "[[1/y 2/z] [1/one/y/y/n]]"; after != want {
						t.Errorf("rows after the apply: %s, want %s", after, want)
					}
				})
			}
		})
	}
}

// TestApplyStopsWhereTheCheckOfTheVersionsLacksRoom runs applies whose
// check of the versions (ADR-0090, ADR-0091) holds 200,000 rows that the
// plan does not show, in the partition app.b_two, on a database whose
// work_mem is 64kB and whose temp_file_limit lets no temporary file be
// written. Where the declaration names the partition app.b_one, the save
// reads that partition alone, and the read finds its saved rows by their
// place, so neither writes a temporary file, and the apply commits (issue
// 251). Where it names the partitioned table app.b, whose partitions the
// read joins with the saved rows, the read writes temporary files, so the
// apply stops, and the error says what the read holds and advises raising
// the limit or naming the table in allow_unplanned_changes. The next apply,
// with the table named there, leaves the tree out of the check, and
// commits. The keys are those of the declared table, since those of a
// partition do not give its declared partitioned table the room that the
// check holds.
func TestApplyStopsWhereTheCheckOfTheVersionsLacksRoom(t *testing.T) {
	const schema = `CREATE SCHEMA app;
		CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
		CREATE TABLE app.b (id int, part text, first text, second text, note text, PRIMARY KEY (id, part)) PARTITION BY LIST (part);
		CREATE TABLE app.b_one PARTITION OF app.b FOR VALUES IN ('one');
		CREATE TABLE app.b_two PARTITION OF app.b FOR VALUES IN ('two');
		ALTER TABLE {keys} ADD FOREIGN KEY (first) REFERENCES app.a (code) ON UPDATE CASCADE,
			ADD FOREIGN KEY (second) REFERENCES app.a (code) ON UPDATE CASCADE;
		INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
		INSERT INTO app.b VALUES (1, 'one', 'x', 'x', 'n');
		INSERT INTO app.b SELECT g, 'two', 'z', 'z', 'n' FROM generate_series(1000, 200999) AS g;
		ANALYZE app.b;
		DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET work_mem = %L', current_database(), '64kB');
			EXECUTE format('ALTER DATABASE %I SET temp_file_limit = %L', current_database(), '0'); END $$;`
	const rows = `SELECT string_agg(id || '/' || code, ' ' ORDER BY id) FROM app.a
		UNION ALL SELECT string_agg(concat_ws('/', id, part, first, second, note), ' ' ORDER BY id) FROM app.b_one
		UNION ALL SELECT concat_ws('/', count(*), sum(id)) FROM app.b_two`
	const after = "[[1/y 2/z] [1/one/y/y/n] [200000/20199900000]]"
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			for _, table := range []string{"b_one", "b"} {
				t.Run(table, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, strings.ReplaceAll(schema, "{keys}", "app."+table))
					dir := writeFiles(t, map[string]string{"app/a.csv": "id,code\n1,y\n2,z\n", "app/" + table + ".csv": "id,part,first,second,note\n1,one,y,y,n\n"})
					decl := &declaration.Declaration{Dir: dir, Tables: []declaration.Table{
						csvTable("app", "a", "id", "code"), csvTable("app", table, "id", "part", "first", "second", "note"),
					}}
					uneven := "[{app." + table + " update 0 1}]"
					before := fmt.Sprint(db.Query(t, rows))
					if table == "b_one" {
						r, err := applyWith(t, db, decl, nil, apply.Options{MaxDelete: apply.DefaultMaxDelete})
						if err != nil || r.Updated != 1 || fmt.Sprint(r.Uneven) != uneven {
							t.Fatalf("apply = %+v, %v, want 1 updated, and uneven %s", r, err, uneven)
						}
						if got := fmt.Sprint(db.Query(t, rows)); got != after {
							t.Errorf("rows after the apply: %s, want %s", got, after)
						}
						return
					}
					limit := "temp_file_limit"
					if srv.Major >= 18 {
						limit = strconv.Quote(limit)
					}
					want := "read the rows that the plan does not show and the transaction of the apply wrote: temporary file size exceeds " + limit + " (0kB): " +
						"it reads table app.b with the saved rows, a row for each row of the table that the plan does not show, for the check of those rows, " +
						"so the room that it needs on the server grows with the table: raise the limit that the message names, " +
						"or name the table in allow_unplanned_changes of " + filepath.Join(dir, config.FileName) + ", which leaves its tree out of the check"
					r, err := applyWith(t, db, decl, nil, apply.Options{MaxDelete: apply.DefaultMaxDelete})
					if err == nil || err.Error() != want {
						t.Fatalf("apply = %+v, %v, want the error:\n%s", r, err, want)
					}
					if got := fmt.Sprint(db.Query(t, rows)); got != before {
						t.Errorf("rows after the failed apply: %s, want %s", got, before)
					}
					r, err = applyWith(t, db, decl, config.New(nil, declaration.TableName{Schema: "app", Name: "b"}), apply.Options{MaxDelete: apply.DefaultMaxDelete})
					if err != nil || r.Updated != 1 {
						t.Fatalf("the apply with app.b in allow_unplanned_changes = %+v, %v, want 1 updated", r, err)
					}
					if got := fmt.Sprint(db.Query(t, rows)); got != after {
						t.Errorf("rows after the apply: %s, want %s", got, after)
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
// the values beyond its key, and so does one with values of on_insert, which
// the comparison does not read either, and a deletion in a declared
// partition whose row a trigger moved to another partition. The line
// "Fewer than planned" names the writes that found their rows written. The
// cascade of an update into a column of the match key holds the same in
// each mode.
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
					wantPrinted := "\nApplied: 0 inserted, 0 updated, 1 deleted.\n" +
						"Fewer than planned: 1 row to delete from a.aa_label was gone already, after the other writes of the apply.\n"
					if label == "zz_label" {
						wantDeleted, wantUneven = 2, nil
						wantPrinted = "\nApplied: 0 inserted, 0 updated, 2 deleted.\n"
					}
					if err != nil || r.Deleted != wantDeleted || len(r.Unplanned) != 0 || fmt.Sprint(r.Uneven) != fmt.Sprint(wantUneven) {
						t.Fatalf("apply = %+v, %v, want %d deleted, and uneven %v", r, err, wantDeleted, wantUneven)
					}
					if got := printed(t, r); got != wantPrinted {
						t.Errorf("apply printed:\n%q\nwant:\n%q", got, wantPrinted)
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
							"and naming the table does not help, since the row is declared: " +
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
			// The cascade of the update of m.currency into a column of the
			// match key of sales.price (issue 26), which the plan shows as a
			// row to insert and a row to delete: in mode sync or upsert, the
			// insert finds the row there and goes on, and the counts find the
			// cascade as the update that it is, which the plan does not show.
			// In mode insert, and with values of on_insert, the insert stops.
			priceTables := []declaration.Table{csvTable("m", "currency", "id", "iso", "name"), csvTable("sales", "price", "currency_iso", "product", "amount")}
			for _, tt := range []struct {
				name     string
				table    config.Table
				price    declaration.Table
				priceCSV string
				delete   bool
				wantErr  string
			}{
				{
					name: "mode upsert", table: config.Table{Mode: config.ModeUpsert}, price: priceTables[1], priceCSV: "currency_iso,product,amount\nJPN,p1,100\nUSD,p2,1.50\n",
					wantErr: keyCascadeCounts(`1 update in the transaction of the apply, which foreign key "price_currency_iso_fkey" (ON UPDATE CASCADE) can make, and the plan has 0`) +
						nameIt("{settings}", "sales.price"),
				},
				{
					// The cascade updates the row to delete, which the action
					// reaches, and changes its key to the declared one, so the
					// deletion misses the row and deletes nothing: the row gives
					// no room, and the line names the update beyond the plan
					// with the deletion below it, the key, and the last line its
					// step (ADR-0088).
					name: "mode sync, with --allow-delete", table: config.Table{Mode: config.ModeSync}, price: priceTables[1], delete: true,
					priceCSV: "currency_iso,product,amount\nJPN,p1,100\nUSD,p2,1.50\n",
					wantErr: "table sales.price: the database counted 0 deletions in the transaction of the apply, " +
						"fewer than the plan has, as when an update changes the key of a row that the plan deletes, or a TRUNCATE takes it, which the database does not count, " +
						`and foreign key "price_currency_iso_fkey" (ON UPDATE CASCADE) can make such an update, ` +
						`and 1 update, which foreign key "price_currency_iso_fkey" (ON UPDATE CASCADE) can make, and the plan has 1 deletion and 0 updates` + "\n" +
						countsOther + countsCauses + countsOnUpdate + findTable + countsKeyStep,
				},
				{
					name: "mode sync, without --allow-delete", table: config.Table{Mode: config.ModeSync}, price: priceTables[1],
					priceCSV: "currency_iso,product,amount\nJPN,p1,100\nUSD,p2,1.50\n",
					wantErr: keyCascadeCounts(`1 update in the transaction of the apply, which foreign key "price_currency_iso_fkey" (ON UPDATE CASCADE) can make, and the plan has 0`) +
						nameIt("{settings}", "sales.price"),
				},
				{
					name: "mode insert", table: config.Table{Mode: config.ModeInsert}, price: priceTables[1], priceCSV: "currency_iso,product,amount\nJPN,p1,100\nUSD,p2,1.50\n",
					wantErr: writtenBefore("sales.price", "the table has mode insert, whose values beyond the key the comparison does not read"),
				},
				{
					name:  "values of on_insert",
					table: config.Table{Mode: config.ModeUpsert, OnInsert: []config.InsertValue{{Column: "amount", Value: "0"}}},
					price: csvTable("sales", "price", "currency_iso", "product"), priceCSV: "currency_iso,product\nJPN,p1\nUSD,p2\n",
					wantErr: writtenBefore("sales.price", "the insert gives its rows values of on_insert, which the comparison does not read"),
				},
			} {
				t.Run("a cascade into a column of the match key, in "+tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, keyCascade+`INSERT INTO sales.price VALUES ('USD', 'p2', 1.50), ('JPY', 'p1', 100);`)
					dir := writeFiles(t, map[string]string{"m/currency.csv": "id,iso,name\n1,JPN,Yen\n2,USD,Dollar\n", "sales/price.csv": tt.priceCSV})
					decl := &declaration.Declaration{Dir: dir, Tables: []declaration.Table{priceTables[0], tt.price}}
					settings := config.New(map[declaration.TableName]config.Table{tn("sales", "price"): tt.table})
					before := fmt.Sprint(db.Query(t, keyCascadeRows))
					r, err := applyWith(t, db, decl, settings, apply.Options{AllowDelete: tt.delete, MaxDelete: apply.DefaultMaxDelete})
					want := strings.ReplaceAll(tt.wantErr, "{settings}", filepath.Join(dir, config.FileName))
					if err == nil || err.Error() != want {
						t.Fatalf("apply = %+v, %v, want the error:\n%s", r, err, want)
					}
					if got := fmt.Sprint(db.Query(t, keyCascadeRows)); got != before {
						t.Errorf("rows after the failed apply: %s, want %s", got, before)
					}
				})
			}
			for _, tt := range []struct {
				name  string
				table config.Table
				// stops is the cause of the insert that stops, or "".
				stops string
			}{
				{name: "in mode sync", table: config.Table{Mode: config.ModeSync}},
				{name: "in mode insert", table: config.Table{Mode: config.ModeInsert}, stops: "the table has mode insert, whose values beyond the key the comparison does not read"},
				{
					name:  "with values of on_insert",
					table: config.Table{Mode: config.ModeUpsert, OnInsert: []config.InsertValue{{Column: "note", Value: "from on_insert"}}},
					stops: "the insert gives its rows values of on_insert, which the comparison does not read",
				},
			} {
				t.Run("an insert, "+tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, `CREATE SCHEMA m;
						CREATE TABLE m.plans (code text PRIMARY KEY);
						CREATE TABLE m.plan_features (plan_code text REFERENCES m.plans (code), feature text, note text, PRIMARY KEY (plan_code, feature));
						CREATE FUNCTION m.add_basic() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN INSERT INTO m.plan_features VALUES (NEW.code, 'basic'); RETURN NEW; END $$;
						CREATE TRIGGER plans_basic AFTER INSERT ON m.plans FOR EACH ROW EXECUTE FUNCTION m.add_basic();`)
					dir := writeFiles(t, map[string]string{"m/plans.csv": "code\npro\n", "m/plan_features.csv": "plan_code,feature\npro,basic\n"})
					decl := &declaration.Declaration{Dir: dir, Tables: []declaration.Table{
						csvTable("m", "plans", "code"), csvTable("m", "plan_features", "plan_code", "feature"),
					}}
					settings := config.New(map[declaration.TableName]config.Table{
						tn("m", "plans"): {Mode: config.ModeSync}, tn("m", "plan_features"): tt.table,
					})
					r, err := applyWith(t, db, decl, settings, apply.Options{})
					rows := fmt.Sprint(db.Query(t, "SELECT string_agg(code, ' ') FROM m.plans UNION ALL SELECT string_agg(plan_code || '/' || feature, ' ') FROM m.plan_features"))
					if tt.stops != "" {
						want := writtenBefore("m.plan_features", tt.stops)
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
					want := "\nApplied: 1 inserted, 0 updated, 0 deleted.\n" +
						"Fewer than planned: 1 row to insert into m.plan_features was there already, after the other writes of the apply.\n"
					if got := printed(t, r); got != want {
						t.Errorf("apply printed:\n%q\nwant:\n%q", got, want)
					}
				})
			}
		})
	}
}

// A trigger of each kind of write of an apply, an insert, an update, and a
// deletion, with and without --allow-delete, that deletes or updates a row
// of another table, a row of its own table that the declaration lacks, or
// a row that the declaration lacks in another declared table of mode
// upsert, stops the apply with one error that names the table (ADR-0084).
// With the table named in allow_unplanned_changes, the apply commits, and
// reports what the database counted there. A deletion, which runs only
// with --allow-delete, writes a table of mode sync, whose rows that the
// declaration lacks the plan deletes, so its trigger has no row of its own
// table to change beyond the plan.
func TestApplyStopsOnRowsThatATriggerOfAWriteChanges(t *testing.T) {
	const schema = `CREATE SCHEMA app;
		CREATE TABLE app.t (id int PRIMARY KEY, v text);
		CREATE TABLE app.d (id int PRIMARY KEY, v text);
		CREATE TABLE app.other (id int PRIMARY KEY, v text);
		CREATE TABLE app.u (id int PRIMARY KEY, v text);
		INSERT INTO app.t VALUES (2, 'old'), (9, 'lacked');
		INSERT INTO app.d VALUES (1, 'a'), (8, 'gone');
		INSERT INTO app.other VALUES (1, 'a');
		INSERT INTO app.u VALUES (1, 'a'), (9, 'lacked');
		CREATE FUNCTION app.act() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF pg_catalog.pg_trigger_depth() > 1 THEN RETURN NULL; END IF;
			{action};
			RETURN NULL;
		END $$;
		CREATE TRIGGER act AFTER {event} ON app.{table} FOR EACH ROW EXECUTE FUNCTION app.act();`
	type write struct {
		name, event, table string
		files              map[string]string
		tables             []declaration.Table
		modes              map[declaration.TableName]config.Table
		allowDelete        bool
		// applied is the line of what the statements of the apply wrote.
		applied string
		// own is the table of the trigger, whose row that the declaration
		// lacks the trigger can change, or "" for a table of mode sync.
		own string
		// updates is the number of updates of the plan in own.
		updates int
	}
	u := csvTable("app", "u", "id", "v")
	var writes []write
	for _, allowDelete := range []bool{false, true} {
		writes = append(writes,
			write{
				name: fmt.Sprint("an insert, allow delete ", allowDelete), event: "INSERT", table: "t", allowDelete: allowDelete,
				files:  map[string]string{"app/t.csv": "id,v\n1,new\n2,old\n", "app/u.csv": "id,v\n1,a\n"},
				tables: []declaration.Table{csvTable("app", "t", "id", "v"), u}, applied: "Applied: 1 inserted, 0 updated, 0 deleted.", own: "app.t",
			},
			write{
				name: fmt.Sprint("an update, allow delete ", allowDelete), event: "UPDATE", table: "t", allowDelete: allowDelete,
				files:  map[string]string{"app/t.csv": "id,v\n2,new\n", "app/u.csv": "id,v\n1,a\n"},
				tables: []declaration.Table{csvTable("app", "t", "id", "v"), u}, applied: "Applied: 0 inserted, 1 updated, 0 deleted.", own: "app.t", updates: 1,
			})
	}
	writes = append(writes, write{
		name: "a deletion", event: "DELETE", table: "d", allowDelete: true,
		files:   map[string]string{"app/d.csv": "id,v\n1,a\n", "app/u.csv": "id,v\n1,a\n"},
		tables:  []declaration.Table{csvTable("app", "d", "id", "v"), u},
		modes:   map[declaration.TableName]config.Table{tn("app", "d"): {Mode: config.ModeSync}},
		applied: "Applied: 0 inserted, 0 updated, 1 deleted.",
	})
	type target struct {
		name, table string
		id          int
	}
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			for _, w := range writes {
				targets := []target{{"a row of another table", "app.other", 1}, {"a row that the declaration lacks in a table of mode upsert", "app.u", 9}}
				if w.own != "" {
					targets = append(targets, target{"a row of its own table that the declaration lacks", w.own, 9})
				}
				for _, tg := range targets {
					for _, deletes := range []bool{true, false} {
						action, verb := fmt.Sprintf("UPDATE %s SET v = 'changed' WHERE id = %d", tg.table, tg.id), "updates"
						if deletes {
							action, verb = fmt.Sprintf("DELETE FROM %s WHERE id = %d", tg.table, tg.id), "deletes"
						}
						for _, named := range []bool{false, true} {
							t.Run(fmt.Sprintf("%s, a trigger that %s %s, named %v", w.name, verb, tg.name, named), func(t *testing.T) {
								db := database(t, srv)
								db.Exec(t, strings.NewReplacer("{action}", action, "{event}", w.event, "{table}", w.table).Replace(schema))
								dir := writeFiles(t, w.files)
								decl := &declaration.Declaration{Dir: dir, Tables: w.tables}
								name := declaration.TableName{Schema: "app", Name: strings.TrimPrefix(tg.table, "app.")}
								var unplanned []declaration.TableName
								if named {
									unplanned = append(unplanned, name)
								}
								settings := config.New(w.modes, unplanned...)
								target := fmt.Sprintf("SELECT coalesce((SELECT v FROM %s WHERE id = %d), 'gone')", tg.table, tg.id)
								r, err := applyWith(t, db, decl, settings, apply.Options{AllowDelete: w.allowDelete, MaxDelete: apply.DefaultMaxDelete})
								// The counts of the table: the change of the
								// trigger, beside the updates of the plan in
								// its own table.
								counted, beyond, line := "1 update", countsOnUpdate, "1 update"
								if deletes {
									counted, beyond, line = "1 deletion", "", "1 deletion"
								}
								has := "0"
								if !deletes && tg.table == w.own && w.updates > 0 {
									counted, has = "2 updates", "1"
									line = "2 updates, at most 1 of them by the plan"
								}
								if !named {
									want := "table " + tg.table + ": the database counted " + counted + " in the transaction of the apply, and the plan has " + has + "\n" +
										countsBeyond + countsCauses + beyond + findTable + nameIt(filepath.Join(dir, config.FileName), tg.table)
									if err == nil || err.Error() != want {
										t.Fatalf("apply = %+v, %v, want the error:\n%s", r, err, want)
									}
									if got := db.Query(t, target)[0][0]; got != "lacked" && got != "a" {
										t.Errorf("the row of %s after the failed apply: %s", tg.table, got)
									}
									return
								}
								if err != nil {
									t.Fatalf("apply error = %v", err)
								}
								want := "\n" + w.applied + "\nUnplanned changes in " + tg.table + ", by the counts of the database: " + line + ".\n"
								if got := printed(t, r); got != want {
									t.Errorf("apply printed:\n%q\nwant:\n%q", got, want)
								}
								wantRow := "changed"
								if deletes {
									wantRow = "gone"
								}
								if got := db.Query(t, target)[0][0]; got != wantRow {
									t.Errorf("the row of %s after the apply: %s, want %s", tg.table, got, wantRow)
								}
							})
						}
					}
				}
			}
		})
	}
}
