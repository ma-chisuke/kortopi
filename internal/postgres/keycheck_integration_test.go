//go:build integration

package postgres

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/plan"
	"github.com/ma-chisuke/kortopi/internal/postgres/pgtest"
)

// labelsSchema is the reproduction of issue 226: a table whose only key is
// its primary key, with one row, and a declaration that holds that row and
// one more.
const labelsSchema = `CREATE SCHEMA app;
	CREATE TABLE app.labels (code text PRIMARY KEY, name text);
	INSERT INTO app.labels VALUES ('a', 'Alpha');`

// labelsGone is the error of the insert of the row b into app.labels after
// another session dropped or replaced its primary key.
const labelsGone = `insert into table app.labels: the table has no valid unique index on the columns of its match key ("code") any more: ` +
	"another session dropped or replaced its primary key after the apply began, which the catalogs that the apply read still show, " +
	"so nothing would keep the insert from writing a row with the key of a row that the table holds: " +
	"run the apply again, and make schema changes before a run of kortopi, not during one"

// keyCase is an apply of the rows of files into table, between whose read
// of the catalogs (Describe) and first read of the table (Diff) another
// session runs between. want is the error of the insert, or "" when the
// apply commits, and gone says that it is the error of the check of the
// match key; rows are the rows of the tables of dump after the apply. An
// empty schema leaves the database as it is.
type keyCase struct {
	name    string
	schema  string
	files   map[string]string
	table   declaration.Table
	key     []string
	mode    config.Mode
	between string
	want    string
	gone    bool
	dump    []string
	rows    []string
	// since is the first major version of PostgreSQL that runs the case.
	since int
}

// run runs the case against db, a database of srv.
func (tt keyCase) run(t *testing.T, srv *pgtest.Server, db testDB) {
	t.Helper()
	if srv.Major < tt.since {
		t.Skipf("PostgreSQL %d has no such schema", srv.Major)
	}
	if tt.schema != "" {
		db.Exec(t, tt.schema)
	}
	s := db.applySession(t, db.Config, writeFiles(t, tt.files))
	mode := tt.mode
	if mode == "" {
		mode = config.ModeUpsert
	}
	req := request(t, s, tt.table, tt.key, mode)
	if tt.between != "" {
		db.Exec(t, tt.between)
	}
	if _, err := s.Diff(t.Context(), req); err != nil {
		t.Fatalf("Diff: %v", err)
	}
	n, err := s.Insert(t.Context(), req)
	var gone *keyGoneError
	var pgErr *pgconn.PgError
	switch {
	case tt.want == "" && err != nil:
		t.Fatalf("Insert: %v, want no error", err)
	case tt.want == "":
		if n.Picked != 1 || n.Wrote != 1 {
			t.Errorf("Insert = %+v, want one row picked and written", n)
		}
		if err := s.Commit(t.Context()); err != nil {
			t.Fatalf("Commit: %v", err)
		}
	case err == nil:
		t.Fatalf("Insert = %+v, want the error\n%s", n, tt.want)
	case err.Error() != tt.want || errors.As(err, &gone) != tt.gone:
		t.Errorf("Insert:\n%v\nwant (the error of the check of the match key: %v)\n%s", err, tt.gone, tt.want)
	case tt.gone && (!errors.As(err, &pgErr) || pgErr.Code != invalidColumnReference || errors.Is(err, ErrConflict)):
		t.Errorf("Insert: %v, want the error of PostgreSQL %s in it, and no ErrConflict", err, invalidColumnReference)
	}
	if err := s.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := dump(t, db, tt.dump...); !slices.Equal(got, tt.rows) {
		t.Errorf("rows after the apply:\n%v\nwant\n%v", got, tt.rows)
	}
}

// TestInsertAfterTheMatchKeyChanged runs an apply whose match key another
// session drops or replaces after the apply read the keys of the table and
// before it read the table, as issue 226 does. The insert of a row whose key
// that session inserted then stops with the error of the check of the match
// key, and the table keeps what the other session wrote, where it used to
// hold two rows with one key. A unique index on the same columns keeps the
// insert from writing the row, which fails on the key as it does without the
// change. A key that is as the snapshot shows it, also a deferrable primary
// key, one with INCLUDE, a key of several columns, a unique key that key
// names, one with NULLS NOT DISTINCT, a partitioned table, and a declared
// partition, passes, and so do the tables on which
// PostgreSQL refuses the check, whose keys the apply does not check
// (ADR-0086).
func TestInsertAfterTheMatchKeyChanged(t *testing.T) {
	labels := csvTable("app", "labels", "code", "name")
	labelsFiles := map[string]string{"app/labels.csv": "code,name\na,Alpha\nb,Beta\n"}
	dropped := `ALTER TABLE app.labels DROP CONSTRAINT labels_pkey; `
	other := `INSERT INTO app.labels VALUES ('b', 'Other');`
	added := []string{"app.labels (a,Alpha)", "app.labels (b,Beta)"}
	theirs := []string{"app.labels (a,Alpha)", "app.labels (b,Other)"}
	ciFiles := map[string]string{"app/labels.csv": "code,name\na,Alpha\nB,Beta\n"}
	ciSchema := `CREATE SCHEMA app;
		CREATE COLLATION app.ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false);
		CREATE TABLE app.labels (code text COLLATE app.ci PRIMARY KEY, name text);
		INSERT INTO app.labels VALUES ('a', 'Alpha');`
	citextSchema := `CREATE SCHEMA app; CREATE EXTENSION citext SCHEMA app;
		CREATE TABLE app.labels (code app.citext PRIMARY KEY, name text);
		INSERT INTO app.labels VALUES ('a', 'Alpha');`
	partitioned := `CREATE SCHEMA app;
		CREATE TABLE app.labels (code text, name text, CONSTRAINT labels_pkey PRIMARY KEY (code)) PARTITION BY LIST (code);
		CREATE TABLE app.labels_1 PARTITION OF app.labels DEFAULT;
		INSERT INTO app.labels VALUES ('a', 'Alpha');`
	regions := csvTable("app", "labels", "region", "code", "name")
	regionsSchema := `CREATE SCHEMA app;
		CREATE TABLE app.labels (region text, code text, name text, PRIMARY KEY (region, code));
		INSERT INTO app.labels VALUES ('jp', 'a', 'Alpha');`
	regionsFiles := map[string]string{"app/labels.csv": "region,code,name\njp,a,Alpha\njp,b,Beta\n"}
	// The primary key is an identity column that the declaration leaves
	// out, the match key is a unique key that key names, and a trigger of
	// each statement logs that it fired: the insert fires it once, and the
	// check, which runs nothing, does not.
	codesSchema := `CREATE SCHEMA app;
		CREATE TABLE app.labels (id integer GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, code text NOT NULL UNIQUE, name text);
		INSERT INTO app.labels (code, name) VALUES ('a', 'Alpha');
		CREATE TABLE app.log (n serial, what text);
		CREATE FUNCTION app.log() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN INSERT INTO app.log (what) VALUES (TG_OP); RETURN NULL; END$$;
		CREATE TRIGGER log BEFORE INSERT ON app.labels FOR EACH STATEMENT EXECUTE FUNCTION app.log();`
	cases := []keyCase{
		{name: "unchanged", schema: labelsSchema, files: labelsFiles, table: labels, dump: []string{"app.labels"}, rows: added},
		{
			name: "primary key dropped", schema: labelsSchema, files: labelsFiles, table: labels, between: dropped + other,
			want: labelsGone, gone: true, dump: []string{"app.labels"}, rows: theirs,
		},
		{
			name: "replaced by a partial unique index", schema: labelsSchema, files: labelsFiles, table: labels,
			between: dropped + `CREATE UNIQUE INDEX labels_pkey ON app.labels (code) WHERE name <> 'Other'; ` + other,
			want:    labelsGone, gone: true, dump: []string{"app.labels"}, rows: theirs,
		},
		{
			name: "replaced by a wider unique index", schema: labelsSchema, files: labelsFiles, table: labels,
			between: dropped + `CREATE UNIQUE INDEX labels_pkey ON app.labels (code, name); ` + other,
			want:    labelsGone, gone: true, dump: []string{"app.labels"}, rows: theirs,
		},
		{
			// The snapshot shows the index valid, and PostgreSQL takes no
			// index that is not valid as an arbiter. A DROP INDEX
			// CONCURRENTLY leaves the index so while it waits for the apply
			// (TestInsertAfterTheIndexOfTheMatchKeyBeganToDrop); an edit of
			// the catalogs stands for it here.
			name: "index not valid", schema: labelsSchema, files: labelsFiles, table: labels,
			between: `UPDATE pg_catalog.pg_index SET indisvalid = false WHERE indexrelid = 'app.labels_pkey'::regclass;`,
			want:    labelsGone, gone: true, dump: []string{"app.labels"}, rows: []string{"app.labels (a,Alpha)"},
		},
		{
			// The new index refuses the row b, as the key did: the insert
			// fails as it does without the change, and names the index by
			// the name of the key.
			name: "replaced by a unique index on the same column", schema: labelsSchema, files: labelsFiles, table: labels,
			between: dropped + `CREATE UNIQUE INDEX labels_pkey ON app.labels (code); ` + other,
			want: `insert into table app.labels: duplicate key value violates unique constraint "labels_pkey" (detail: Key (code)=(b) already exists.) ` +
				"(constraint: labels_pkey): another transaction inserted a row with the key of a row to insert after the apply read table app.labels, " +
				"so nothing was written: run the apply again",
			dump: []string{"app.labels"}, rows: theirs,
		},
		{
			// An index of another name refuses the row b too, but the error
			// of the insert looks the name up in the keys that the snapshot
			// shows, and takes it for another unique key.
			name: "replaced by a unique index of another name on the same column", schema: labelsSchema, files: labelsFiles, table: labels,
			between: dropped + `CREATE UNIQUE INDEX labels_code ON app.labels (code); ` + other,
			want: `insert into table app.labels: duplicate key value violates unique constraint "labels_code" (detail: Key (code)=(b) already exists.) ` +
				"(constraint: labels_code): another row already holds the value of a unique key other than the match key: " +
				"the row may be another declared row, another row to insert, with a declared value, a value of on_insert, " +
				"or the default of a column that the declaration does not name, or a row that another transaction wrote after the apply read the table: " +
				"change the value that the rows give the key, change or delete that row first " +
				"(declare its new value in an earlier apply, or delete it with a statement of your own), and then declare the new row, " +
				"or run the apply again, if another transaction wrote it",
			dump: []string{"app.labels"}, rows: theirs,
		},
		{
			name:   "deferrable primary key",
			schema: `CREATE SCHEMA app; CREATE TABLE app.labels (code text PRIMARY KEY DEFERRABLE, name text); INSERT INTO app.labels VALUES ('a', 'Alpha');`,
			files:  labelsFiles, table: labels, dump: []string{"app.labels"}, rows: added,
		},
		{
			// PostgreSQL takes as an arbiter an index whose INCLUDE holds
			// more columns, and one with NULLS NOT DISTINCT.
			name: "primary key with include",
			schema: `CREATE SCHEMA app;
				CREATE TABLE app.labels (code text, name text, note text, CONSTRAINT labels_pkey PRIMARY KEY (code) INCLUDE (note));
				INSERT INTO app.labels VALUES ('a', 'Alpha');`,
			files: labelsFiles, table: labels, dump: []string{"app.labels"},
			rows: []string{"app.labels (a,Alpha,)", "app.labels (b,Beta,)"},
		},
		{
			name: "unique key with nulls not distinct",
			schema: `CREATE SCHEMA app;
				CREATE TABLE app.labels (id integer GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, code text NOT NULL, name text,
					CONSTRAINT labels_code UNIQUE NULLS NOT DISTINCT (code));
				INSERT INTO app.labels (code, name) VALUES ('a', 'Alpha');`,
			files: labelsFiles, table: labels, key: []string{"code"}, dump: []string{"app.labels"},
			rows: []string{"app.labels (1,a,Alpha)", "app.labels (2,b,Beta)"},
		},
		{
			name: "key of several columns unchanged", schema: regionsSchema, files: regionsFiles, table: regions,
			dump: []string{"app.labels"}, rows: []string{"app.labels (jp,a,Alpha)", "app.labels (jp,b,Beta)"},
		},
		{
			name: "key of several columns dropped", schema: regionsSchema, files: regionsFiles, table: regions,
			between: dropped + `INSERT INTO app.labels VALUES ('jp', 'b', 'Other');`,
			want: `insert into table app.labels: the table has no valid unique index on the columns of its match key ("region", "code") any more: ` +
				"another session dropped or replaced its primary key after the apply began, which the catalogs that the apply read still show, " +
				"so nothing would keep the insert from writing a row with the key of a row that the table holds: " +
				"run the apply again, and make schema changes before a run of kortopi, not during one",
			gone: true, dump: []string{"app.labels"}, rows: []string{"app.labels (jp,a,Alpha)", "app.labels (jp,b,Other)"},
		},
		{
			name: "unique key unchanged", schema: codesSchema, files: labelsFiles, table: labels, key: []string{"code"},
			dump: []string{"app.labels", "app.log"}, rows: []string{"app.labels (1,a,Alpha)", "app.labels (2,b,Beta)", "app.log (1,INSERT)"},
		},
		{
			name: "unique key dropped", schema: codesSchema, files: labelsFiles, table: labels, key: []string{"code"},
			between: `ALTER TABLE app.labels DROP CONSTRAINT labels_code_key; INSERT INTO app.labels (code, name) VALUES ('b', 'Other');`,
			want: `insert into table app.labels: the table has no valid unique index on the columns of its match key ("code") any more: ` +
				"another session dropped or replaced its unique key after the apply began, which the catalogs that the apply read still show, " +
				"so nothing would keep the insert from writing a row with the key of a row that the table holds: " +
				"run the apply again, and make schema changes before a run of kortopi, not during one",
			gone: true, dump: []string{"app.labels", "app.log"},
			rows: []string{"app.labels (1,a,Alpha)", "app.labels (2,b,Other)", "app.log (1,INSERT)"},
		},
		{
			// The index of the key uses a collation that tells apart what
			// the column takes for one key. An index of "C" keeps apart b
			// and B, which the plan matches, so the check, which names the
			// collation of the key, takes it for none.
			name: "key of a nondeterministic collation replaced by a unique index of C", schema: ciSchema, files: ciFiles, table: labels,
			between: dropped + `CREATE UNIQUE INDEX labels_c ON app.labels (code COLLATE "C"); ` + other,
			want:    labelsGone, gone: true, dump: []string{"app.labels"}, rows: theirs,
		},
		{
			name: "key of a nondeterministic collation unchanged", schema: ciSchema, files: ciFiles, table: labels,
			dump: []string{"app.labels"}, rows: []string{"app.labels (a,Alpha)", "app.labels (B,Beta)"},
		},
		{
			// citext_ops keeps apart no two keys that differ in case, and
			// text_ops does: the check names the class of the key.
			name: "citext key replaced by a unique index of text_ops", schema: citextSchema, files: ciFiles, table: labels,
			between: dropped + `CREATE UNIQUE INDEX labels_t ON app.labels (code text_ops); ` + other,
			want:    labelsGone, gone: true, dump: []string{"app.labels"}, rows: theirs,
		},
		{
			name: "citext key unchanged", schema: citextSchema, files: ciFiles, table: labels,
			dump: []string{"app.labels"}, rows: []string{"app.labels (a,Alpha)", "app.labels (B,Beta)"},
		},
		{
			// readKeys takes a unique index of text_ops on a column of
			// citext as a key, and the check names the class of that index,
			// not the default class of citext, which would find no index.
			name: "citext column whose key is a unique index of text_ops", schema: `CREATE SCHEMA app; CREATE EXTENSION citext SCHEMA app;
				CREATE TABLE app.labels (id integer GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, code app.citext NOT NULL, name text);
				CREATE UNIQUE INDEX labels_code ON app.labels (code text_ops);
				INSERT INTO app.labels (code, name) VALUES ('a', 'Alpha');`,
			files: labelsFiles, table: labels, key: []string{"code"}, dump: []string{"app.labels"},
			rows: []string{"app.labels (1,a,Alpha)", "app.labels (2,b,Beta)"},
		},
		{
			name: "domain over text", schema: `CREATE SCHEMA app; CREATE DOMAIN app.code AS text;
				CREATE TABLE app.labels (code app.code PRIMARY KEY, name text); INSERT INTO app.labels VALUES ('a', 'Alpha');`,
			files: labelsFiles, table: labels, dump: []string{"app.labels"}, rows: added,
		},
		{
			name: "integer key", schema: `CREATE SCHEMA app; CREATE TABLE app.labels (code integer PRIMARY KEY, name text);
				INSERT INTO app.labels VALUES (1, 'Alpha');`,
			files: map[string]string{"app/labels.csv": "code,name\n1,Alpha\n2,Beta\n"}, table: labels, dump: []string{"app.labels"},
			rows: []string{"app.labels (1,Alpha)", "app.labels (2,Beta)"},
		},
		{
			// PostgreSQL 18 does not take the index of a key WITHOUT
			// OVERLAPS, which is an exclusion index too, as an arbiter by
			// its columns, so the apply does not check such a key, and
			// inserts as before the check.
			name: "key without overlaps", since: 18, schema: `CREATE SCHEMA app; CREATE EXTENSION btree_gist SCHEMA app;
				CREATE TABLE app.labels (code text, during daterange, name text, PRIMARY KEY (code, during WITHOUT OVERLAPS));
				INSERT INTO app.labels VALUES ('a', '[2026-01-01,2026-02-01)', 'Alpha');`,
			files: map[string]string{"app/labels.csv": "code,during,name\na,\"[2026-01-01,2026-02-01)\",Alpha\nb,\"[2026-01-01,2026-02-01)\",Beta\n"},
			table: csvTable("app", "labels", "code", "during", "name"), dump: []string{"app.labels"},
			rows: []string{`app.labels (a,"[2026-01-01,2026-02-01)",Alpha)`, `app.labels (b,"[2026-01-01,2026-02-01)",Beta)`},
		},
		{
			// The exemption goes by the match key: a unique key that key
			// names beside a key WITHOUT OVERLAPS is checked.
			name: "unique key beside a key without overlaps dropped", since: 18, schema: `CREATE SCHEMA app; CREATE EXTENSION btree_gist SCHEMA app;
				CREATE TABLE app.labels (code text NOT NULL UNIQUE, during daterange, name text, PRIMARY KEY (name, during WITHOUT OVERLAPS));
				INSERT INTO app.labels VALUES ('a', '[2026-01-01,2026-02-01)', 'Alpha');`,
			files: map[string]string{"app/labels.csv": "code,during,name\na,\"[2026-01-01,2026-02-01)\",Alpha\nb,\"[2026-03-01,2026-04-01)\",Beta\n"},
			table: csvTable("app", "labels", "code", "during", "name"), key: []string{"code"},
			between: `ALTER TABLE app.labels DROP CONSTRAINT labels_code_key; INSERT INTO app.labels VALUES ('b', '[2026-05-01,2026-06-01)', 'Other');`,
			want: `insert into table app.labels: the table has no valid unique index on the columns of its match key ("code") any more: ` +
				"another session dropped or replaced its unique key after the apply began, which the catalogs that the apply read still show, " +
				"so nothing would keep the insert from writing a row with the key of a row that the table holds: " +
				"run the apply again, and make schema changes before a run of kortopi, not during one",
			gone: true, dump: []string{"app.labels"},
			rows: []string{`app.labels (a,"[2026-01-01,2026-02-01)",Alpha)`, `app.labels (b,"[2026-05-01,2026-06-01)",Other)`},
		},
		{name: "partitioned table", schema: partitioned, files: labelsFiles, table: labels, dump: []string{"app.labels"}, rows: added},
		{
			name: "declared partition", schema: partitioned, files: map[string]string{"app/labels_1.csv": "code,name\na,Alpha\nb,Beta\n"},
			table: csvTable("app", "labels_1", "code", "name"), dump: []string{"app.labels_1"},
			rows: []string{"app.labels_1 (a,Alpha)", "app.labels_1 (b,Beta)"},
		},
		{
			// The run holds no lock on the partitioned table above a
			// declared partition, nor on the partition, until it reads the
			// partition, so the key of the partitioned table can be dropped
			// in between, and the partition loses its own with it. The
			// statements have a lock_timeout, so that a lock of the run
			// fails the test instead of holding it up.
			name: "primary key of the partitioned table above a declared partition dropped", schema: partitioned,
			files: map[string]string{"app/labels_1.csv": "code,name\na,Alpha\nb,Beta\n"},
			table: csvTable("app", "labels_1", "code", "name"),
			between: `BEGIN; SET LOCAL lock_timeout = '10s'; ALTER TABLE app.labels DROP CONSTRAINT labels_pkey;
				INSERT INTO app.labels VALUES ('b', 'Other'); COMMIT;`,
			want: `insert into table app.labels_1: the table has no valid unique index on the columns of its match key ("code") any more: ` +
				"another session dropped or replaced its primary key after the apply began, which the catalogs that the apply read still show, " +
				"so nothing would keep the insert from writing a row with the key of a row that the table holds: " +
				"run the apply again, and make schema changes before a run of kortopi, not during one",
			gone: true, dump: []string{"app.labels_1"}, rows: []string{"app.labels_1 (a,Alpha)", "app.labels_1 (b,Other)"},
		},
		{
			// PostgreSQL refuses ON CONFLICT on a table with a rule ON
			// UPDATE, whatever its state, and on a catalog table of logical
			// decoding: the apply inserts there without the check, as it
			// did before it.
			name: "disabled rule on update", schema: labelsSchema + `CREATE RULE keep AS ON UPDATE TO app.labels DO INSTEAD NOTHING;
				ALTER TABLE app.labels DISABLE RULE keep;`,
			files: labelsFiles, table: labels, dump: []string{"app.labels"}, rows: added,
		},
		{
			name: "rule on update in mode insert", schema: labelsSchema + `CREATE RULE keep AS ON UPDATE TO app.labels DO INSTEAD NOTHING;`,
			files: labelsFiles, table: labels, mode: config.ModeInsert, dump: []string{"app.labels"}, rows: added,
		},
		{
			name: "catalog table of logical decoding", schema: labelsSchema + `ALTER TABLE app.labels SET (user_catalog_table = on);`,
			files: labelsFiles, table: labels, dump: []string{"app.labels"}, rows: added,
		},
		{
			// A rule ON INSERT that is disabled rewrites nothing, and
			// PostgreSQL plans the check.
			name: "disabled rule on insert", schema: labelsSchema + `CREATE RULE skip AS ON INSERT TO app.labels DO INSTEAD NOTHING;
				ALTER TABLE app.labels DISABLE RULE skip;`,
			files: labelsFiles, table: labels, between: dropped + other,
			want: labelsGone, gone: true, dump: []string{"app.labels"}, rows: theirs,
		},
	}
	for _, srv := range eachServer(t) {
		for _, tt := range cases {
			t.Run(srv.Name+"/"+tt.name, func(t *testing.T) {
				tt.run(t, srv, database(t, srv))
			})
		}
	}
}

// TestInsertAfterTheTransactionChangedTheMatchKey runs an apply whose own
// transaction drops or replaces the primary key of the table before the
// insert: an event trigger that the temporary table of the comparison fires
// changes it. The transaction does not show the key either, also where a
// unique index of another collation replaces it, so the error names the
// trigger, and not another session, and the advice says to find it, since
// running the apply again meets it again (ADR-0082, ADR-0086).
func TestInsertAfterTheTransactionChangedTheMatchKey(t *testing.T) {
	cases := []struct{ name, schema, change, files, row string }{
		{
			name: "dropped", schema: labelsSchema, change: "ALTER TABLE app.labels DROP CONSTRAINT IF EXISTS labels_pkey;",
			files: "code,name\na,Alpha\nb,Beta\n", row: "app.labels (a,Alpha)",
		},
		{
			name: "replaced by a unique index of another collation",
			schema: `CREATE SCHEMA app;
				CREATE COLLATION app.ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false);
				CREATE TABLE app.labels (code text COLLATE app.ci PRIMARY KEY, name text);
				INSERT INTO app.labels VALUES ('a', 'Alpha');`,
			change: `ALTER TABLE app.labels DROP CONSTRAINT IF EXISTS labels_pkey;
				CREATE UNIQUE INDEX IF NOT EXISTS labels_c ON app.labels (code COLLATE "C");`,
			files: "code,name\na,Alpha\nB,Beta\n", row: "app.labels (a,Alpha)",
		},
	}
	for _, srv := range eachServer(t) {
		for _, c := range cases {
			t.Run(srv.Name+"/"+c.name, func(t *testing.T) {
				db := database(t, srv)
				db.Exec(t, c.schema+`
					CREATE FUNCTION app.change_key() RETURNS event_trigger LANGUAGE plpgsql AS
						$$BEGIN `+c.change+` END$$;
					CREATE EVENT TRIGGER change_key ON ddl_command_end WHEN TAG IN ('CREATE TABLE AS') EXECUTE FUNCTION app.change_key();`)
				tt := keyCase{
					files: map[string]string{"app/labels.csv": c.files},
					table: csvTable("app", "labels", "code", "name"),
					want: `insert into table app.labels: the table has no valid unique index on the columns of its match key ("code") any more: ` +
						"a trigger, a rule, or an event trigger dropped or replaced its primary key while the apply ran, " +
						"so nothing would keep the insert from writing a row with the key of a row that the table holds: " +
						"find what drops or replaces the primary key of table app.labels, among the triggers, the rules, and the constraint triggers of that table and of others, " +
						"and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it",
					gone: true, dump: []string{"app.labels"}, rows: []string{c.row},
				}
				tt.run(t, srv, db)
				if got := db.Query(t, `SELECT conname FROM pg_constraint WHERE conrelid = 'app.labels'::regclass AND contype = 'p'`); len(got) != 1 {
					t.Errorf("constraints after the apply: %v, want the primary key, which the rollback keeps", got)
				}
			})
		}
	}
}

// TestInsertAfterARowTriggerChangedTheMatchKey runs an apply whose own
// transaction drops the primary key of a table before its insert, through
// a trigger of each row of an earlier insert of the apply, into another
// table. The error names the transaction, as for an event trigger, and the
// rollback keeps the rows and the key (ADR-0082, ADR-0086).
func TestInsertAfterARowTriggerChangedTheMatchKey(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, labelsSchema+`
				CREATE TABLE app.first (id integer PRIMARY KEY);
				CREATE FUNCTION app.drop_key() RETURNS trigger LANGUAGE plpgsql AS
					$$BEGIN ALTER TABLE app.labels DROP CONSTRAINT IF EXISTS labels_pkey; RETURN NULL; END$$;
				CREATE TRIGGER drop_key AFTER INSERT ON app.first FOR EACH ROW EXECUTE FUNCTION app.drop_key();`)
			s := db.applySession(t, db.Config, writeFiles(t, map[string]string{
				"app/first.csv":  "id\n1\n",
				"app/labels.csv": "code,name\na,Alpha\nb,Beta\n",
			}))
			first := request(t, s, csvTable("app", "first", "id"), nil, config.ModeUpsert)
			labels := request(t, s, csvTable("app", "labels", "code", "name"), nil, config.ModeUpsert)
			for _, req := range []plan.DiffRequest{first, labels} {
				if _, err := s.Diff(t.Context(), req); err != nil {
					t.Fatalf("Diff: %v", err)
				}
			}
			if _, err := s.Insert(t.Context(), first); err != nil {
				t.Fatalf("Insert into app.first: %v", err)
			}
			_, err := s.Insert(t.Context(), labels)
			want := `insert into table app.labels: the table has no valid unique index on the columns of its match key ("code") any more: ` +
				"a trigger, a rule, or an event trigger dropped or replaced its primary key while the apply ran, " +
				"so nothing would keep the insert from writing a row with the key of a row that the table holds: " +
				"find what drops or replaces the primary key of table app.labels, among the triggers, the rules, and the constraint triggers of that table and of others, " +
				"and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it"
			var gone *keyGoneError
			if !errors.As(err, &gone) || err.Error() != want {
				t.Errorf("Insert into app.labels:\n%v\nwant the error of the check of the match key:\n%s", err, want)
			}
			if err := s.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := dump(t, db, "app.first", "app.labels"); !slices.Equal(got, []string{"app.labels (a,Alpha)"}) {
				t.Errorf("rows after the apply: %v", got)
			}
			if got := db.Query(t, `SELECT conname FROM pg_constraint WHERE conrelid = 'app.labels'::regclass AND contype = 'p'`); len(got) != 1 {
				t.Errorf("primary keys after the apply: %v, want the one that the rollback keeps", got)
			}
		})
	}
}

// TestInsertAfterTheIndexOfTheMatchKeyBeganToDrop runs an apply whose match
// key is a unique index that another session drops with DROP INDEX
// CONCURRENTLY after the apply read the table. The drop marks the index not
// valid, commits, and waits for the apply, which holds a lock on the table:
// the index is still there and still refuses a row with a key that the
// table holds, and the snapshot shows it valid, but PostgreSQL no longer
// takes it as an arbiter, so the check stops the insert. A check that the
// index of the snapshot is still there would not (ADR-0086).
func TestInsertAfterTheIndexOfTheMatchKeyBeganToDrop(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `CREATE SCHEMA app;
				CREATE TABLE app.labels (code text NOT NULL, name text);
				CREATE UNIQUE INDEX labels_code ON app.labels (code);
				INSERT INTO app.labels VALUES ('a', 'Alpha');`)
			s := db.applySession(t, db.Config, writeFiles(t, map[string]string{"app/labels.csv": "code,name\na,Alpha\nb,Beta\n"}))
			req := request(t, s, csvTable("app", "labels", "code", "name"), []string{"code"}, config.ModeUpsert)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatalf("Diff: %v", err)
			}
			conn, err := pgx.ConnectConfig(t.Context(), db.Config)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close(context.Background()) }()
			pid := conn.PgConn().PID()
			dropped := make(chan error, 1)
			go func() {
				_, err := conn.Exec(context.Background(), `DROP INDEX CONCURRENTLY app.labels_code`)
				dropped <- err
			}()
			waitForWait(t, db, pid)
			// While the drop waits, the index still refuses a row with a key
			// that the table holds.
			other, err := pgx.ConnectConfig(t.Context(), db.Config)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = other.Close(context.Background()) }()
			var pgErr *pgconn.PgError
			if _, err := other.Exec(t.Context(), `INSERT INTO app.labels VALUES ('a', 'Again')`); !errors.As(err, &pgErr) || pgErr.Code != "23505" {
				t.Errorf("insert of a row with a key that the table holds while the drop waits: %v, want a unique violation", err)
			}
			_, err = s.Insert(t.Context(), req)
			want := `insert into table app.labels: the table has no valid unique index on the columns of its match key ("code") any more: ` +
				"another session dropped or replaced its unique key after the apply began, which the catalogs that the apply read still show, " +
				"so nothing would keep the insert from writing a row with the key of a row that the table holds: " +
				"run the apply again, and make schema changes before a run of kortopi, not during one"
			var gone *keyGoneError
			if !errors.As(err, &gone) || err.Error() != want {
				t.Errorf("Insert:\n%v\nwant the error of the check of the match key:\n%s", err, want)
			}
			if err := s.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := <-dropped; err != nil {
				t.Errorf("DROP INDEX CONCURRENTLY: %v", err)
			}
			if got := dump(t, db, "app.labels"); !slices.Equal(got, []string{"app.labels (a,Alpha)"}) {
				t.Errorf("rows after the apply: %v", got)
			}
		})
	}
}

// waitForWait waits until the session pid waits for a lock, and fails the
// test after a minute.
func waitForWait(t *testing.T, db testDB, pid uint32) {
	t.Helper()
	query := "SELECT 1 FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND pid = " + strconv.FormatUint(uint64(pid), 10)
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if len(db.Query(t, query)) == 1 {
			return
		}
	}
	t.Fatalf("the session %d waits for no lock", pid)
}

// TestInsertWaitsAtTheCheckOfTheMatchKey runs an apply whose insert waits
// for a lock that another session took on the table after the apply read
// it. The check of the match key, which takes the lock of the insert, waits
// in its place, and its error is that of the insert, as before the check:
// an error of the check other than a key that it does not find is one that
// the insert meets too (ADR-0086).
func TestInsertWaitsAtTheCheckOfTheMatchKey(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, labelsSchema)
			dir := writeFiles(t, map[string]string{"app/labels.csv": "code,name\na,Alpha\nb,Beta\n"})
			s, err := ConnectConfig(t.Context(), db.Config, Options{Dir: dir, Apply: true, LockTimeout: 200 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close(context.Background()) }()
			req := request(t, s, csvTable("app", "labels", "code", "name"), nil, config.ModeUpsert)
			if _, err := s.Diff(t.Context(), req); err != nil {
				t.Fatalf("Diff: %v", err)
			}
			conn, err := pgx.ConnectConfig(t.Context(), db.Config)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close(context.Background()) }()
			tx, err := conn.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(t.Context(), "LOCK TABLE app.labels IN SHARE MODE"); err != nil {
				t.Fatal(err)
			}
			_, err = s.Insert(t.Context(), req)
			want := "insert into table app.labels: canceling statement due to lock timeout: " +
				"another session holds a lock on a table or on rows that the apply needs, and the apply waited for it as long as --lock-timeout 200ms allows: " +
				"run the apply again once that session has released the lock"
			var gone *keyGoneError
			if err == nil || err.Error() != want || errors.As(err, &gone) {
				t.Errorf("Insert:\n%v\nwant\n%s", err, want)
			}
			if err := tx.Rollback(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
