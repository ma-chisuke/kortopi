//go:build integration

package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/postgres/pgtest"
)

// resultCauses is the line of the error of the check before the commit that
// says what can make the database do something else with the writes
// (ADR-0042).
const resultCauses = "kortopi: the database did something else with the writes of the apply than the declaration says, so the apply stops before its commit: " +
	"a trigger that changes the values that a write gives, skips a row, or writes rows of a declared table, " +
	"the cascade or another action of a foreign key, or a rule created after the plan can do that"

// labelTable is the table of issue 27, whose trigger rewrites the declared
// label of every row that a write gives it.
const labelTable = `CREATE SCHEMA o;
	CREATE FUNCTION o.normalize_label() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN NEW.label := lower(trim(NEW.label)); RETURN NEW; END $$;
	CREATE TABLE o.label (code text PRIMARY KEY, label text NOT NULL);
	CREATE TRIGGER label_norm BEFORE INSERT OR UPDATE ON o.label FOR EACH ROW EXECUTE FUNCTION o.normalize_label();
	INSERT INTO o.label VALUES ('greeting', 'hello');`

// currencyTables are the tables of issue 26, in the schemas of price and
// currency, which a foreign key ON UPDATE CASCADE links.
func currencyTables(price, currency string) string {
	return strings.NewReplacer("{p}", price, "{c}", currency).Replace(`
		CREATE SCHEMA IF NOT EXISTS {c}; CREATE SCHEMA IF NOT EXISTS {p};
		CREATE TABLE {c}.currency (id int PRIMARY KEY, iso text NOT NULL UNIQUE, name text);
		CREATE TABLE {p}.price (id int PRIMARY KEY,
			currency_iso text NOT NULL REFERENCES {c}.currency (iso) ON UPDATE CASCADE, amount numeric(10,2));
		INSERT INTO {c}.currency VALUES (1, 'JPY', 'Yen'), (2, 'USD', 'Dollar');
		INSERT INTO {p}.price VALUES (1, 'JPY', 100), (2, 'USD', 1.50);`)
}

// currencyPlan is the plan of the change of JPY to JPN in the tables of
// issue 26, with the referencing table in schema price.
func currencyPlan(price string) string {
	return lines(
		"m.currency (upsert, key: id)",
		"  ~ id=1  iso: JPY -> JPN",
		"  0 to insert, 1 to update",
		"",
		price+".price (upsert, key: id)",
		"  ~ id=1  currency_iso: JPY -> JPN",
		"  0 to insert, 1 to update",
		"",
		"Plan: 0 to insert, 2 to update, 0 to delete in 2 tables.",
		"",
		"Applied: 0 inserted, 1 updated, 0 deleted.",
		"Fewer than planned: 1 row to update of "+price+".price held its declared values already, after the other writes of the apply.",
	)
}

// tombstoneSchema is a table whose trigger inserts a row in place of each
// row that a deletion takes away.
const tombstoneSchema = `CREATE SCHEMA app; CREATE TABLE app.t (id int PRIMARY KEY, v text);
	INSERT INTO app.t VALUES (1, 'a'), (9, 'old');
	CREATE FUNCTION app.tombstone() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN INSERT INTO app.t VALUES (-OLD.id, 'deleted'); RETURN OLD; END $$;
	CREATE TRIGGER tombstone AFTER DELETE ON app.t FOR EACH ROW EXECUTE FUNCTION app.tombstone();`

// TestApplyChecksTheResultCommand runs apply as the binary does, against
// each version, where the database does something else with the writes than
// the declaration says, or where the other writes of the apply do the work of
// a write (ADR-0042). The apply compares every declared table before its
// commit: it fails and changes nothing when a difference is left, and it
// commits when the tables are as declared, also when a write wrote fewer rows
// than the plan shows. After each apply, a plain connection reads the tables.
func TestApplyChecksTheResultCommand(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name   string
				schema string
				files  map[string]string
				args   []string
				// role, when it is not empty, holds the grants of a role
				// that applies, in which {role} names it.
				role string
				// options are the options of the connection, as PGOPTIONS.
				options string
				// rows reads the tables through a plain connection.
				rows       string
				wantStdout string
				// wantErr is the whole error output, in which {dir} stands
				// for the data directory. Without it, the apply commits.
				wantErr string
				// wantRows are the rows after an apply that commits; after
				// one that fails, the rows are as before it.
				wantRows []string
				// planAfter is the output of a plan after an apply that
				// commits, when it is not empty.
				planAfter string
			}{
				{
					name:   "a trigger that rewrites a declared value (issue 27)",
					schema: labelTable,
					files:  map[string]string{"o/label.csv": "code,label\ngreeting,Hello World\n"},
					rows:   "SELECT string_agg(code || '=' || label, ' ' ORDER BY code) FROM o.label",
					wantStdout: lines(
						"o.label (upsert, key: code)",
						`  ~ code=greeting  label: hello -> "Hello World"`,
						"  0 to insert, 1 to update",
						"",
						"Plan: 0 to insert, 1 to update, 0 to delete in 1 table.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  o.label: label_norm (UPDATE)",
					),
					wantErr: lines(
						`kortopi: {dir}/o/label.csv: after the writes of the apply, table o.label still differs from the declaration in 1 row to update: `+
							`~ code=greeting  label: "hello world" -> "Hello World": declare each value as the table stores it after the writes, `+
							`or leave its column out of {dir}/o/label.csv, and give the column a value in on_insert of [tables."o.label"] in {dir}/kortopi.toml if new rows need one`,
						resultCauses,
						"kortopi: nothing was changed",
					),
				},
				{
					name:   "the value as the trigger stores it",
					schema: labelTable,
					files:  map[string]string{"o/label.csv": "code,label\ngreeting,hello world\n"},
					rows:   "SELECT string_agg(code || '=' || label, ' ' ORDER BY code) FROM o.label",
					wantStdout: lines(
						"o.label (upsert, key: code)",
						`  ~ code=greeting  label: hello -> "hello world"`,
						"  0 to insert, 1 to update",
						"",
						"Plan: 0 to insert, 1 to update, 0 to delete in 1 table.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  o.label: label_norm (UPDATE)",
						"",
						"Applied: 0 inserted, 1 updated, 0 deleted.",
					),
					wantRows: []string{"greeting=hello world"},
				},
				{
					name:   "two tables linked by ON UPDATE CASCADE, in one schema (issue 26)",
					schema: currencyTables("m", "m"),
					files: map[string]string{
						"m/currency.csv": "id,iso,name\n1,JPN,Yen\n2,USD,Dollar\n",
						"m/price.csv":    "id,currency_iso,amount\n1,JPN,100\n2,USD,1.50\n",
					},
					rows: `SELECT 'currency ' || string_agg(format('%s/%s', id, iso), ' ' ORDER BY id) FROM m.currency
						UNION ALL SELECT 'price ' || string_agg(format('%s/%s/%s', id, currency_iso, amount), ' ' ORDER BY id) FROM m.price`,
					wantStdout: currencyPlan("m"),
					wantRows:   []string{"currency 1/JPN 2/USD", "price 1/JPN/100.00 2/USD/1.50"},
				},
				{
					name:   "two tables linked by ON UPDATE CASCADE, in two schemas (issue 26)",
					schema: currencyTables("sales", "m"),
					files: map[string]string{
						"m/currency.csv":  "id,iso,name\n1,JPN,Yen\n2,USD,Dollar\n",
						"sales/price.csv": "id,currency_iso,amount\n1,JPN,100\n2,USD,1.50\n",
					},
					rows: `SELECT 'currency ' || string_agg(format('%s/%s', id, iso), ' ' ORDER BY id) FROM m.currency
						UNION ALL SELECT 'price ' || string_agg(format('%s/%s/%s', id, currency_iso, amount), ' ' ORDER BY id) FROM sales.price`,
					wantStdout: currencyPlan("sales"),
					wantRows:   []string{"currency 1/JPN 2/USD", "price 1/JPN/100.00 2/USD/1.50"},
				},
				{
					name: "a trigger BEFORE INSERT that returns NULL",
					schema: `CREATE SCHEMA app; CREATE TABLE app.t (id int PRIMARY KEY, v text);
						CREATE FUNCTION app.skip() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN IF NEW.id = 2 THEN RETURN NULL; END IF; RETURN NEW; END $$;
						CREATE TRIGGER skip BEFORE INSERT ON app.t FOR EACH ROW EXECUTE FUNCTION app.skip();`,
					files: map[string]string{"app/t.csv": "id,v\n1,a\n2,b\n3,c\n"},
					rows:  "SELECT 't ' || count(*) FROM app.t",
					wantStdout: lines(
						"app.t (upsert, key: id)",
						"  + id=1  v=a",
						"  + id=2  v=b",
						"  + id=3  v=c",
						"  3 to insert, 0 to update",
						"",
						"Plan: 3 to insert, 0 to update, 0 to delete in 1 table.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  app.t: skip (INSERT)",
					),
					wantErr: lines(
						"kortopi: the insert into table app.t inserted 2 rows, but its pick took 3 rows: a trigger BEFORE INSERT that returns NULL, "+
							"a policy of row-level security, or a rule created after the plan changed what the statement did, "+
							"and an apply writes exactly the rows that it picks, so it stops: change the trigger, the policy, or the rule of table app.t, "+
							"or leave the table out of the declaration",
						"kortopi: nothing was changed",
					),
				},
				{
					name: "a trigger that writes a declared row of another table to its declared values",
					schema: `CREATE SCHEMA a; CREATE SCHEMA b;
						CREATE TABLE a.x (id int PRIMARY KEY);
						CREATE TABLE b.y (id int PRIMARY KEY, v text);
						INSERT INTO b.y VALUES (1, 'old');
						CREATE FUNCTION a.touch() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN UPDATE b.y SET v = 'new' WHERE id = 1; RETURN NEW; END $$;
						CREATE TRIGGER touch AFTER INSERT ON a.x FOR EACH ROW EXECUTE FUNCTION a.touch();`,
					files: map[string]string{"a/x.csv": "id\n1\n", "b/y.csv": "id,v\n1,new\n"},
					rows:  "SELECT 'x ' || (SELECT count(*) FROM a.x) || ' y ' || (SELECT string_agg(id || '=' || v, ' ') FROM b.y)",
					wantStdout: lines(
						"a.x (upsert, key: id)",
						"  + id=1",
						"  1 to insert, 0 to update",
						"",
						"b.y (upsert, key: id)",
						"  ~ id=1  v: old -> new",
						"  0 to insert, 1 to update",
						"",
						"Plan: 1 to insert, 1 to update, 0 to delete in 2 tables.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  a.x: touch (INSERT)",
						"",
						"Applied: 1 inserted, 0 updated, 0 deleted.",
						"Fewer than planned: 1 row to update of b.y held its declared values already, after the other writes of the apply.",
					),
					wantRows: []string{"x 1 y 1=new"},
				},
				{
					// The plan updates no row of b.y, so no statement writes it.
					name: "a trigger that writes a declared row of another table to other values",
					schema: `CREATE SCHEMA a; CREATE SCHEMA b;
						CREATE TABLE a.x (id int PRIMARY KEY);
						CREATE TABLE b.y (id int PRIMARY KEY, v text);
						INSERT INTO b.y VALUES (1, 'old');
						CREATE FUNCTION a.touch() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN UPDATE b.y SET v = 'touched' WHERE id = 1; RETURN NEW; END $$;
						CREATE TRIGGER touch AFTER INSERT ON a.x FOR EACH ROW EXECUTE FUNCTION a.touch();`,
					files: map[string]string{"a/x.csv": "id\n1\n", "b/y.csv": "id,v\n1,old\n"},
					rows:  "SELECT 'x ' || (SELECT count(*) FROM a.x) || ' y ' || (SELECT string_agg(id || '=' || v, ' ') FROM b.y)",
					wantStdout: lines(
						"a.x (upsert, key: id)",
						"  + id=1",
						"  1 to insert, 0 to update",
						"",
						"Plan: 1 to insert, 0 to update, 0 to delete in 2 tables.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  a.x: touch (INSERT)",
						"1 table without changes is not shown.",
					),
					wantErr: lines(
						"kortopi: {dir}/b/y.csv: after the writes of the apply, table b.y still differs from the declaration in 1 row to update: ~ id=1  v: touched -> old: "+
							"declare each value as the table stores it after the writes, or leave its column out of {dir}/b/y.csv, "+
							`and give the column a value in on_insert of [tables."b.y"] in {dir}/kortopi.toml if new rows need one`,
						resultCauses,
						"kortopi: nothing was changed",
					),
				},
				{
					// The update of b.y would write the touched row back: an
					// apply writes only the rows that its plan shows, so it
					// stops before the comparison.
					name: "a trigger that writes a declared row of another table to other values, which the plan updates another row of",
					schema: `CREATE SCHEMA a; CREATE SCHEMA b;
						CREATE TABLE a.x (id int PRIMARY KEY);
						CREATE TABLE b.y (id int PRIMARY KEY, v text);
						INSERT INTO b.y VALUES (1, 'old'), (2, 'old');
						CREATE FUNCTION a.touch() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN UPDATE b.y SET v = 'touched' WHERE id = 1; RETURN NEW; END $$;
						CREATE TRIGGER touch AFTER INSERT ON a.x FOR EACH ROW EXECUTE FUNCTION a.touch();`,
					files: map[string]string{"a/x.csv": "id\n1\n", "b/y.csv": "id,v\n1,old\n2,new\n"},
					rows:  "SELECT 'x ' || (SELECT count(*) FROM a.x) || ' y ' || (SELECT string_agg(id || '=' || v, ' ' ORDER BY id) FROM b.y)",
					wantStdout: lines(
						"a.x (upsert, key: id)",
						"  + id=1",
						"  1 to insert, 0 to update",
						"",
						"b.y (upsert, key: id)",
						"  ~ id=2  v: old -> new",
						"  0 to insert, 1 to update",
						"",
						"Plan: 1 to insert, 1 to update, 0 to delete in 2 tables.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  a.x: touch (INSERT)",
					),
					wantErr: lines("kortopi: the update of table b.y found 2 rows that differ from the declaration, but the plan has 1: "+
						"another write of the apply changed declared rows of the table after the plan, through a trigger of this table or of another, "+
						"or a cascade or another action of a foreign key, and an apply writes only the rows that its plan shows, so it stops: "+
						"declare the values that those writes give, or change the trigger or the foreign key", "kortopi: nothing was changed"),
				},
				{
					name:   "a table of mode insert, compared by its key alone",
					schema: labelTable,
					files: map[string]string{
						"kortopi.toml": "[tables.\"o.label\"]\nmode = \"insert\"\n",
						"o/label.csv":  "code,label\ngreeting,Hello\nfarewell,Good Bye\n",
					},
					rows: "SELECT string_agg(code || '=' || label, ' ' ORDER BY code) FROM o.label",
					wantStdout: lines(
						"o.label (insert, key: code)",
						`  + code=farewell  label="Good Bye"`,
						"  1 to insert",
						"",
						"Plan: 1 to insert, 0 to update, 0 to delete in 1 table.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  o.label: label_norm (INSERT)",
						"",
						"Applied: 1 inserted, 0 updated, 0 deleted.",
					),
					wantRows: []string{"farewell=good bye greeting=hello"},
					planAfter: lines(
						"No changes. There is nothing to apply.",
						"A table of mode insert is compared by its key only, not by its values: o.label.",
					),
				},
				{
					name: "mode sync without --allow-delete",
					schema: `CREATE SCHEMA app; CREATE TABLE app.t (id int PRIMARY KEY, v text);
						INSERT INTO app.t VALUES (1, 'a'), (9, 'old');`,
					files: map[string]string{"kortopi.toml": "[tables.\"app.t\"]\nmode = \"sync\"\n", "app/t.csv": "id,v\n1,b\n2,c\n"},
					rows:  "SELECT string_agg(id || '=' || v, ' ' ORDER BY id) FROM app.t",
					wantStdout: lines(
						"app.t (sync, key: id)",
						"  + id=2  v=c",
						"  ~ id=1  v: a -> b",
						"  - id=9",
						"  1 to insert, 1 to update, 1 to delete",
						"",
						"Plan: 1 to insert, 1 to update, 1 to delete in 1 table.",
						"",
						"Applied: 1 inserted, 1 updated, 0 deleted.",
						"Not deleted: 1 row of 1 table. Run apply with --allow-delete to delete it.",
					),
					wantRows: []string{"1=b 2=c 9=old"},
					planAfter: lines(
						"app.t (sync, key: id)",
						"  - id=9",
						"  0 to insert, 0 to update, 1 to delete",
						"",
						"Plan: 0 to insert, 0 to update, 1 to delete in 1 table.",
					),
				},
				{
					// The trigger deletes the row that the declaration lacks and
					// adds another, which leaves the number of such rows as the
					// plan shows: the counts of the transaction show both.
					name: "mode sync without --allow-delete, and a trigger that replaces a left-out deletion with another row",
					schema: `CREATE SCHEMA app; CREATE TABLE app.t (id int PRIMARY KEY, v text);
						INSERT INTO app.t VALUES (1, 'a'), (9, 'old');
						CREATE FUNCTION app.swap() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN DELETE FROM app.t WHERE id = 9; INSERT INTO app.t VALUES (10, 'new'); RETURN NEW; END $$;
						CREATE TRIGGER swap AFTER UPDATE ON app.t FOR EACH ROW EXECUTE FUNCTION app.swap();`,
					files: map[string]string{"kortopi.toml": "[tables.\"app.t\"]\nmode = \"sync\"\n", "app/t.csv": "id,v\n1,b\n"},
					rows:  "SELECT string_agg(id || '=' || v, ' ' ORDER BY id) FROM app.t",
					wantStdout: lines(
						"app.t (sync, key: id)",
						"  ~ id=1  v: a -> b",
						"  - id=9",
						"  0 to insert, 1 to update, 1 to delete",
						"",
						"Plan: 0 to insert, 1 to update, 1 to delete in 1 table.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  app.t: swap (UPDATE)",
					),
					wantErr: lines(
						"kortopi: {dir}/app/t.csv: after the writes of the apply, table app.t holds as many rows that the declaration lacks as the plan shows, "+
							"but the writes deleted 1 row of the table and inserted 1 row into it, by the counts of the database, of which the insert of the apply wrote 0: "+
							"an apply without --allow-delete deletes no row of a table of mode sync and inserts into it only the rows of its insert, "+
							"so a trigger or a rule of a write deleted or inserted rows of the table, and the apply stops before its commit: "+
							"change the trigger or the rule that deletes or inserts rows of table app.t while the apply writes, "+
							`or give the table mode upsert in [tables."app.t"] of {dir}/kortopi.toml, which leaves the rows that the declaration lacks to other writes`,
						"kortopi: nothing was changed",
					),
				},
				{
					// The apply counts what its writes do to a table whose rows
					// to delete it leaves in place, which PostgreSQL does only
					// with track_counts on.
					name:    "mode sync without --allow-delete, in a session with track_counts off",
					options: "-c track_counts=off",
					schema: `CREATE SCHEMA app; CREATE TABLE app.t (id int PRIMARY KEY, v text);
						INSERT INTO app.t VALUES (1, 'a'), (9, 'old');`,
					files: map[string]string{"kortopi.toml": "[tables.\"app.t\"]\nmode = \"sync\"\n", "app/t.csv": "id,v\n1,b\n"},
					rows:  "SELECT string_agg(id || '=' || v, ' ' ORDER BY id) FROM app.t",
					wantStdout: lines(
						"app.t (sync, key: id)",
						"  ~ id=1  v: a -> b",
						"  - id=9",
						"  0 to insert, 1 to update, 1 to delete",
						"",
						"Plan: 0 to insert, 1 to update, 1 to delete in 1 table.",
					),
					wantErr: lines(
						`kortopi: an apply without --allow-delete that leaves rows to delete of table app.t in place needs track_counts = on, but the session has "off": `+
							"the apply checks before its commit that its writes deleted no row of such a table and inserted into it only the rows of its insert, "+
							"by the counts of the rows that its transaction deleted and inserted, which PostgreSQL keeps only with track_counts on: "+
							"apply in a session that leaves track_counts on, as it is by default, "+
							"or give such a table mode upsert, which leaves the rows that the declaration lacks to other writes",
						"kortopi: nothing was changed",
					),
				},
				{
					// A table of mode upsert has no rows to delete: an apply
					// needs no counts.
					name:    "mode upsert in a session with track_counts off",
					options: "-c track_counts=off",
					schema: `CREATE SCHEMA app; CREATE TABLE app.t (id int PRIMARY KEY, v text);
						INSERT INTO app.t VALUES (1, 'a'), (9, 'old');`,
					files: map[string]string{"app/t.csv": "id,v\n1,b\n"},
					rows:  "SELECT string_agg(id || '=' || v, ' ' ORDER BY id) FROM app.t",
					wantStdout: lines(
						"app.t (upsert, key: id)",
						"  ~ id=1  v: a -> b",
						"  0 to insert, 1 to update",
						"  1 stored row is not declared, which mode upsert does not delete",
						"",
						"Plan: 0 to insert, 1 to update, 0 to delete in 1 table.",
						"Not declared: 1 stored row in 1 table, which mode upsert does not delete.",
						"",
						"Applied: 0 inserted, 1 updated, 0 deleted.",
					),
					wantRows: []string{"1=b 9=old"},
					// The row 9, which the declaration lacks, stays and counts.
					planAfter: lines(
						"No changes. There is nothing to apply.",
						"app.t: 1 stored row is not declared, which mode upsert does not delete",
						"Not declared: 1 stored row in 1 table, which mode upsert does not delete.",
					),
				},
				{
					// The check after the deletions counts the insertion into a
					// table whose rows the deletions delete, and comes first
					// (ADR-0053).
					name:   "mode sync with --allow-delete, and a row that a trigger of the deletion adds",
					schema: tombstoneSchema,
					files:  map[string]string{"kortopi.toml": "[tables.\"app.t\"]\nmode = \"sync\"\n", "app/t.csv": "id,v\n1,a\n"},
					args:   []string{"--allow-delete"},
					rows:   "SELECT string_agg(id || '=' || v, ' ' ORDER BY id) FROM app.t",
					wantStdout: lines(
						"app.t (sync, key: id)",
						"  - id=9",
						"  0 to insert, 0 to update, 1 to delete",
						"",
						"Plan: 0 to insert, 0 to update, 1 to delete in 1 table.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  app.t: tombstone (DELETE)",
					),
					wantErr: lines(
						"kortopi: after its first deletion, the database counted 1 insertion in table app.t for the transaction, and the plan counted 0: "+
							"a trigger, a rule, or a constraint trigger deferred to the commit inserted rows into the table, which the deletions reach, "+
							"or attempted to in a block that it rolled back, which the count holds too, so nothing was written: "+
							"find the trigger, the rule, or the constraint trigger that inserts rows into table app.t, on that table or on another, and change it"+
							", or, if no row that it inserts into table app.t stays, as when a block rolls the insertion back, name the table in allow_unplanned_changes of {dir}/kortopi.toml: "+
							"a row that stays in a declared table or partition of mode sync is one that the declaration lacks, which the comparison before the commit stops on, named or not",
						"kortopi: nothing was changed",
					),
				},
				{
					// Naming the table lifts the check after the deletions, and
					// the comparison before the commit finds the row.
					name:   "mode sync with --allow-delete, and a row that a trigger of the deletion adds, in a table that allow_unplanned_changes names",
					schema: tombstoneSchema,
					files: map[string]string{
						"kortopi.toml": "allow_unplanned_changes = [\"app.t\"]\n\n[tables.\"app.t\"]\nmode = \"sync\"\n", "app/t.csv": "id,v\n1,a\n",
					},
					args: []string{"--allow-delete"},
					rows: "SELECT string_agg(id || '=' || v, ' ' ORDER BY id) FROM app.t",
					wantStdout: lines(
						"app.t (sync, key: id)",
						"  - id=9",
						"  0 to insert, 0 to update, 1 to delete",
						"",
						"Plan: 0 to insert, 0 to update, 1 to delete in 1 table.",
						"The deletion may also delete, update, or insert rows of app.t beyond what the plan shows, which allow_unplanned_changes in kortopi.toml allows.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  app.t: tombstone (DELETE)",
					),
					wantErr: lines(
						"kortopi: {dir}/app/t.csv: after the writes of the apply, table app.t still differs from the declaration in 1 row to delete: - id=-9: "+
							`declare the rows that the writes add to the table, or give the table mode upsert in [tables."app.t"] of {dir}/kortopi.toml, which deletes no row`,
						resultCauses,
						"kortopi: nothing was changed",
					),
				},
				{
					name: "mode sync with --allow-delete, as declared",
					schema: `CREATE SCHEMA app; CREATE TABLE app.t (id int PRIMARY KEY, v text);
						INSERT INTO app.t VALUES (1, 'a'), (9, 'old');`,
					files: map[string]string{"kortopi.toml": "[tables.\"app.t\"]\nmode = \"sync\"\n", "app/t.csv": "id,v\n1,b\n2,c\n"},
					args:  []string{"--allow-delete"},
					rows:  "SELECT string_agg(id || '=' || v, ' ' ORDER BY id) FROM app.t",
					wantStdout: lines(
						"app.t (sync, key: id)",
						"  + id=2  v=c",
						"  ~ id=1  v: a -> b",
						"  - id=9",
						"  1 to insert, 1 to update, 1 to delete",
						"",
						"Plan: 1 to insert, 1 to update, 1 to delete in 1 table.",
						"",
						"Applied: 1 inserted, 1 updated, 1 deleted.",
					),
					wantRows: []string{"1=b 2=c"},
				},
				{
					name: "an interval that a trigger turns into another of the same length",
					schema: `CREATE SCHEMA app; CREATE TABLE app.plan (id int PRIMARY KEY, span interval NOT NULL);
						INSERT INTO app.plan VALUES (1, '1 mon');
						CREATE FUNCTION app.justify() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN NEW.span := justify_days(NEW.span); RETURN NEW; END $$;
						CREATE TRIGGER justify BEFORE UPDATE ON app.plan FOR EACH ROW EXECUTE FUNCTION app.justify();`,
					files: map[string]string{"app/plan.csv": "id,span\n1,30 days\n"},
					rows:  "SELECT id || '=' || span FROM app.plan",
					wantStdout: lines(
						"app.plan (upsert, key: id)",
						`  ~ id=1  span: "1 mon" -> "30 days"`,
						"  0 to insert, 1 to update",
						"",
						"Plan: 0 to insert, 1 to update, 0 to delete in 1 table.",
						"The changes can fire these triggers, and the plan does not show what they do:",
						"  app.plan: justify (UPDATE)",
					),
					wantErr: lines(
						`kortopi: {dir}/app/plan.csv: after the writes of the apply, table app.plan still differs from the declaration in 1 row to update: ~ id=1  span: "1 mon" -> "30 days": `+
							"declare each value as the table stores it after the writes, or leave its column out of {dir}/app/plan.csv, "+
							`and give the column a value in on_insert of [tables."app.plan"] in {dir}/kortopi.toml if new rows need one`,
						resultCauses,
						"kortopi: nothing was changed",
					),
				},
				{
					name: "a role with SELECT on the declared columns alone",
					schema: `CREATE SCHEMA app; CREATE TABLE app.t (id int PRIMARY KEY, v text, secret text DEFAULT 's');
						INSERT INTO app.t VALUES (1, 'a', 's');`,
					role:  "GRANT USAGE ON SCHEMA app TO {role}; GRANT SELECT (id, v), INSERT (id, v), UPDATE (v) ON app.t TO {role}",
					files: map[string]string{"app/t.csv": "id,v\n1,b\n2,c\n"},
					rows:  "SELECT string_agg(id || '=' || v || '/' || secret, ' ' ORDER BY id) FROM app.t",
					wantStdout: lines(
						"app.t (upsert, key: id)",
						"  + id=2  v=c",
						"  ~ id=1  v: a -> b",
						"  1 to insert, 1 to update",
						"",
						"Plan: 1 to insert, 1 to update, 0 to delete in 1 table.",
						"",
						"Applied: 1 inserted, 1 updated, 0 deleted.",
					),
					wantRows: []string{"1=b/s 2=c/s"},
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, tt.schema)
					applier := db.Config
					if tt.role != "" {
						applier = db.Role(t, "applier")
						db.Exec(t, strings.ReplaceAll(tt.role, "{role}", applier.User)+"; GRANT TEMPORARY ON DATABASE "+db.Name+" TO "+applier.User)
					}
					e := connectAs(db, applier).withOptions(tt.options)
					read := func() []string {
						var got []string
						for _, r := range db.Query(t, tt.rows) {
							got = append(got, r[0])
						}
						return got
					}
					before, objects := read(), db.Objects(t)
					dir := writeFiles(t, tt.files)
					conn := slices.Concat([]string{"--dir", dir}, e.conn)
					code, stdout, stderr := runTest(t, slices.Concat([]string{"apply"}, tt.args, conn), e.dialects(t))
					if got := db.Objects(t); !slices.Equal(got, objects) {
						t.Errorf("the apply left the catalogs changed:\n%s", pgtest.Difference(objects, got))
					}
					wantCode, wantErr, wantRows := exitOK, strings.ReplaceAll(tt.wantErr, "{dir}/", dir+string(filepath.Separator)), tt.wantRows
					if wantErr != "" {
						wantCode, wantRows = exitError, before
					}
					if code != wantCode || stdout != tt.wantStdout || stderr != wantErr {
						t.Errorf("apply: exit status %d, stdout:\n%s\nstderr:\n%s\nwant %d, stdout:\n%s\nstderr:\n%s", code, stdout, stderr, wantCode, tt.wantStdout, wantErr)
					}
					if got := read(); !slices.Equal(got, wantRows) {
						t.Errorf("rows after the apply: %v, want %v", got, wantRows)
					}
					if wantErr != "" {
						return
					}
					// An apply that committed leaves nothing to apply but the
					// deletions that it left out.
					wantPlan, wantPlanCode := tt.planAfter, exitChanges
					if wantPlan == "" {
						wantPlan = "No changes. The database matches the declaration.\n"
					}
					if strings.HasPrefix(wantPlan, "No changes.") {
						wantPlanCode = exitOK
					}
					code, stdout, stderr = runTest(t, slices.Concat([]string{"plan", "--exit-code"}, conn), e.dialects(t))
					if code != wantPlanCode || stderr != "" || stdout != wantPlan {
						t.Errorf("plan after the apply: exit status %d, stdout:\n%s\nstderr:\n%s\nwant %d, stdout:\n%s", code, stdout, stderr, wantPlanCode, wantPlan)
					}
				})
			}
		})
	}
}

// keyCascadeError is the error of an apply whose insert into table found
// its one row to insert there already, as a cascade into a column of the
// match key writes it.
func keyCascadeError(table string) string {
	return "kortopi: the insert into table " + table + " found 0 rows to insert, but the plan has 1: " +
		"another write of the apply had written declared rows of the table before the insert, " +
		"and an apply writes only the rows that its plan shows, the way that it shows them, so it stops: " +
		"if the cascade of a foreign key into a column of the match key wrote them, change the referenced key first, and then apply: " +
		"with an apply of the schema of the referenced table alone, through --schema, when the referencing table is in another schema, " +
		"or else with an UPDATE of your own on the referenced row, which the cascade follows; " +
		"if a trigger or a rule wrote them, change it so that it does not write rows of table " + table + ", or leave the table out of the declaration\n" +
		"kortopi: nothing was changed\n"
}

// TestApplyCascadeIntoTheMatchKey runs apply as the binary does, against each
// version, on the tables of issue 26 with the cascaded column in the match
// key of the price table. The plan shows an insert and a deletion for what
// the cascade does as one change of the key, so the apply stops on the
// insert, which finds its row there already, and changes nothing (ADR-0042).
// The advice of the error works: with the tables in two schemas, an apply of
// the referenced schema alone, and then of all, brings the tables to the
// declaration; with both in one schema, where a declaration that changes the
// referenced key alone stops too, an UPDATE of the referenced row by hand
// does, after which an apply finds nothing to change.
func TestApplyCascadeIntoTheMatchKey(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, price := range []string{"sales", "m"} {
				t.Run("price in schema "+price, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, strings.ReplaceAll(`CREATE SCHEMA m; CREATE SCHEMA IF NOT EXISTS {p};
						CREATE TABLE m.currency (id int PRIMARY KEY, iso text NOT NULL UNIQUE, name text);
						CREATE TABLE {p}.price (currency_iso text NOT NULL REFERENCES m.currency (iso) ON UPDATE CASCADE,
							product text NOT NULL, amount numeric(10,2), PRIMARY KEY (currency_iso, product));
						INSERT INTO m.currency VALUES (1, 'JPY', 'Yen'), (2, 'USD', 'Dollar');
						INSERT INTO {p}.price VALUES ('USD', 'p2', 1.50), ('JPY', 'p1', 100);`, "{p}", price))
					e := connect(t, db)
					dir := writeFiles(t, map[string]string{
						"m/currency.csv":     "id,iso,name\n1,JPN,Yen\n2,USD,Dollar\n",
						price + "/price.csv": "currency_iso,product,amount\nJPN,p1,100\nUSD,p2,1.50\n",
					})
					conn := slices.Concat([]string{"--dir", dir}, e.conn)
					rows := func() []string {
						var got []string
						for _, r := range db.Query(t, `SELECT 'currency ' || string_agg(iso, ' ' ORDER BY id) FROM m.currency
							UNION ALL SELECT 'price ' || string_agg(currency_iso || '/' || product, ' ' ORDER BY product) FROM `+price+`.price`) {
							got = append(got, r[0])
						}
						return got
					}

					code, stdout, stderr := runTest(t, slices.Concat([]string{"apply"}, conn), e.dialects(t))
					checkRun(t, code, stdout, stderr, exitError, lines(
						"m.currency (upsert, key: id)",
						"  ~ id=1  iso: JPY -> JPN",
						"  0 to insert, 1 to update",
						"",
						price+".price (upsert, key: currency_iso, product)",
						"  + currency_iso=JPN  product=p1  amount=100.00",
						"  1 to insert, 0 to update",
						// The row JPY/p1, whose key the cascade would change.
						"  1 stored row is not declared, which mode upsert does not delete",
						"",
						"Plan: 1 to insert, 1 to update, 0 to delete in 2 tables.",
						"Not declared: 1 stored row in 1 table, which mode upsert does not delete.",
					), keyCascadeError(price+".price"))
					if got := rows(); !slices.Equal(got, []string{"currency JPY USD", "price JPY/p1 USD/p2"}) {
						t.Errorf("rows after the failed apply: %v", got)
					}

					if price == "m" {
						// One schema: a declaration that changes the referenced
						// key alone stops too, since the cascade changes the key
						// of a referencing row that it holds with the old key.
						first := writeFiles(t, map[string]string{
							"m/currency.csv": "id,iso,name\n1,JPN,Yen\n2,USD,Dollar\n",
							"m/price.csv":    "currency_iso,product,amount\nJPY,p1,100\nUSD,p2,1.50\n",
						})
						code, stdout, stderr = runTest(t, slices.Concat([]string{"apply", "--dir", first}, conn[2:]), e.dialects(t))
						checkRun(t, code, stdout, stderr, exitError, lines(
							"m.currency (upsert, key: id)",
							"  ~ id=1  iso: JPY -> JPN",
							"  0 to insert, 1 to update",
							"",
							"Plan: 0 to insert, 1 to update, 0 to delete in 2 tables.",
							"1 table without changes is not shown.",
						), filepath.Join(first, "m", "price.csv")+": after the writes of the apply, table m.price still differs from the declaration in 1 row to insert: "+
							"+ currency_iso=JPY  product=p1  amount=100.00: ", "\nkortopi: nothing was changed\n")
						if got := rows(); !slices.Equal(got, []string{"currency JPY USD", "price JPY/p1 USD/p2"}) {
							t.Errorf("rows after the failed apply of the referenced key alone: %v", got)
						}
						// The change of the referenced key by hand, which the
						// cascade follows.
						db.Exec(t, "UPDATE m.currency SET iso = 'JPN' WHERE id = 1")
					} else {
						code, stdout, stderr = runTest(t, slices.Concat([]string{"apply", "--schema", "m"}, conn), e.dialects(t))
						checkRun(t, code, stdout, stderr, exitOK, lines(
							"m.currency (upsert, key: id)",
							"  ~ id=1  iso: JPY -> JPN",
							"  0 to insert, 1 to update",
							"",
							"Plan: 0 to insert, 1 to update, 0 to delete in 1 table.",
							"",
							"Applied: 0 inserted, 1 updated, 0 deleted.",
						))
					}
					code, stdout, stderr = runTest(t, slices.Concat([]string{"apply"}, conn), e.dialects(t))
					checkRun(t, code, stdout, stderr, exitOK, "No changes. The database matches the declaration.\n")
					if got := rows(); !slices.Equal(got, []string{"currency JPN USD", "price JPN/p1 USD/p2"}) {
						t.Errorf("rows after the change of the key: %v", got)
					}
				})
			}
		})
	}
}
