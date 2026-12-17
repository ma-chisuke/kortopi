package postgres

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/dialect"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// A write takes the rows that a pick statement chose with the conditions of
// the plan: a declared row by its identifier in the temporary table, a stored
// row by its key, with the equality of the key, named with its schema. It
// reads no system column of the table (ADR-0037).
func TestWriteStatements(t *testing.T) {
	c := testComparison()
	c.table = `"s"."t"`
	match := c.match()
	const picked = `pg_temp."kortopi_2"`

	pickInserts := `CREATE TEMPORARY TABLE pg_temp."kortopi_2" ON COMMIT DROP AS SELECT d.ctid AS "row" FROM pg_temp."kortopi_1" AS d ` +
		`WHERE NOT EXISTS (SELECT FROM ONLY "s"."t" AS s WHERE ` + match + `)`
	if got := c.pickInsertsSQL(picked); got != pickInserts {
		t.Errorf("pickInsertsSQL =\n%s\nwant\n%s", got, pickInserts)
	}
	insert := `INSERT INTO "s"."t" ("a", "b", "x", "j") SELECT d."a", d."b", d."x", d."j" ` +
		`FROM pg_temp."kortopi_2" AS w JOIN pg_temp."kortopi_1" AS d ON d.ctid OPERATOR(pg_catalog.=) w."row"`
	if got := c.insertSQL(picked, ""); got != insert {
		t.Errorf("insertSQL =\n%s\nwant\n%s", got, insert)
	}
	c.overriding = true
	if got := c.insertSQL(picked, ""); !strings.Contains(got, `("a", "b", "x", "j") OVERRIDING SYSTEM VALUE SELECT`) {
		t.Errorf("insertSQL with an identity key =\n%s", got)
	}
	// The columns of on_insert follow, each from the one row of the values,
	// which the literals fill in the pinned settings.
	c.overriding = false
	c.onInsert = []insertColumn{{name: "created at", literal: "'now'"}, {name: `n"`, literal: `E'a\\b'`}}
	withValues := `INSERT INTO "s"."t" ("a", "b", "x", "j", "created at", "n""") SELECT d."a", d."b", d."x", d."j", v."created at", v."n""" ` +
		`FROM pg_temp."kortopi_2" AS w JOIN pg_temp."kortopi_1" AS d ON d.ctid OPERATOR(pg_catalog.=) w."row" CROSS JOIN pg_temp."kortopi_3" AS v`
	if got := c.insertSQL(picked, `pg_temp."kortopi_3"`); got != withValues {
		t.Errorf("insertSQL with values of on_insert =\n%s\nwant\n%s", got, withValues)
	}
	values := `INSERT INTO pg_temp."kortopi_3" ("created at", "n""") VALUES ('now', E'a\\b')`
	if got := c.insertValuesSQL(`pg_temp."kortopi_3"`); got != values {
		t.Errorf("insertValuesSQL =\n%s\nwant\n%s", got, values)
	}
	c.onInsert = nil

	pickUpdates := `CREATE TEMPORARY TABLE pg_temp."kortopi_2" ON COMMIT DROP AS SELECT d.ctid AS "declared", s."a" AS "k1", s."b" AS "k2", ` +
		c.differs(c.compare[0]) + ` AS "c1", ` + c.differs(c.compare[1]) + ` AS "c2" ` +
		`FROM pg_temp."kortopi_1" AS d JOIN ONLY "s"."t" AS s ON ` + match + ` WHERE ` + c.differs(c.compare[0]) + ` OR ` + c.differs(c.compare[1])
	if got := c.pickUpdatesSQL(picked); got != pickUpdates {
		t.Errorf("pickUpdatesSQL =\n%s\nwant\n%s", got, pickUpdates)
	}
	update := `UPDATE ONLY "s"."t" AS s SET "x" = CASE WHEN w."c1" THEN d."x" ELSE s."x" END, "j" = CASE WHEN w."c2" THEN d."j" ELSE s."j" END ` +
		`FROM pg_temp."kortopi_2" AS w JOIN pg_temp."kortopi_1" AS d ON d.ctid OPERATOR(pg_catalog.=) w."declared" ` +
		`WHERE w."k1" OPERATOR("pg_catalog".=) s."a" AND w."k2" OPERATOR("pg_catalog".=) s."b"`
	if got := c.updateSQL(picked); got != update {
		t.Errorf("updateSQL =\n%s\nwant\n%s", got, update)
	}

	pickDeletes := `CREATE TEMPORARY TABLE pg_temp."kortopi_2" ON COMMIT DROP AS SELECT s."a" AS "k1", s."b" AS "k2" ` +
		`FROM ONLY "s"."t" AS s WHERE NOT EXISTS (SELECT FROM pg_temp."kortopi_1" AS d WHERE ` + match + `)`
	if got := c.pickDeletesSQL(picked); got != pickDeletes {
		t.Errorf("pickDeletesSQL =\n%s\nwant\n%s", got, pickDeletes)
	}
	del := `DELETE FROM ONLY "s"."t" AS s USING pg_temp."kortopi_2" AS w ` +
		`WHERE w."k1" OPERATOR("pg_catalog".=) s."a" AND w."k2" OPERATOR("pg_catalog".=) s."b"`
	if got := c.deleteSQL(picked); got != del {
		t.Errorf("deleteSQL =\n%s\nwant\n%s", got, del)
	}
	if got := c.matchWith("r"); !strings.Contains(got, `d."a" OPERATOR("pg_catalog".=) r."a"`) {
		t.Errorf("matchWith = %s", got)
	}
}

// The settings of a write are every pinned setting but client_encoding, set
// with set_config, named with its schema, until the end of the transaction.
func TestSettingsOfWrites(t *testing.T) {
	pinned := pinnedForWrites()
	if len(pinned) != len(settings)-1 {
		t.Errorf("pinnedForWrites = %v", pinned)
	}
	for _, p := range pinned {
		if p[0] == "client_encoding" {
			t.Errorf("pinnedForWrites holds %v", p)
		}
	}
	want := "SELECT pg_catalog.set_config($1, $2, true), pg_catalog.set_config($3, $4, true)"
	if got := setSQL(2); got != want {
		t.Errorf("setSQL(2) = %s, want %s", got, want)
	}
	params, oids := setParams([][2]string{{"TimeZone", "Asia/Tokyo"}, {"search_path", `"$user", public`}})
	if len(params) != 4 || string(params[1]) != "Asia/Tokyo" || string(params[3]) != `"$user", public` || len(oids) != 4 || oids[0] != 25 {
		t.Errorf("setParams = %q, %v", params, oids)
	}
	// The commit sets them in the same message, with literals.
	got, err := commitSQL([][2]string{{"TimeZone", "Asia/Tokyo"}, {"search_path", `"$user", it's`}, {"x", `a\b`}})
	want = `SELECT pg_catalog.set_config('TimeZone', 'Asia/Tokyo', true), pg_catalog.set_config('search_path', '"$user", it''s', true), ` +
		`pg_catalog.set_config('x', E'a\\b', true); COMMIT`
	if err != nil || got != want {
		t.Errorf("commitSQL = %s, %v, want %s", got, err, want)
	}
}

// The statement of a batch that failed is the first with an error, or the
// one after the last result.
func TestFailedStatement(t *testing.T) {
	ok, failed := &pgconn.Result{}, &pgconn.Result{Err: errors.New("x")}
	for _, tt := range []struct {
		results []*pgconn.Result
		want    int
	}{
		{nil, 0},
		{[]*pgconn.Result{ok}, 1},
		{[]*pgconn.Result{ok, failed}, 1},
		{[]*pgconn.Result{ok, ok, ok}, 3},
	} {
		if got := failedStatement(tt.results); got != tt.want {
			t.Errorf("failedStatement(%d results) = %d, want %d", len(tt.results), got, tt.want)
		}
	}
}

func TestWriteError(t *testing.T) {
	table := declaration.TableName{Schema: "s", Name: "t"}
	tests := []struct {
		name   string
		err    *pgconn.PgError
		verb   string
		advice string
	}{
		{"missing referenced row", &pgconn.PgError{Routine: serverRoutine, Code: "23503", TableName: "t"}, "insert into", "a row refers to a row that does not exist"},
		{"update of a row that refers", &pgconn.PgError{Routine: serverRoutine, Code: "23503", TableName: "t"}, "update", "a row refers to a row that does not exist"},
		{
			"update of a referenced row", &pgconn.PgError{Routine: serverRoutine, Code: "23503", SchemaName: "s", TableName: "other", ConstraintName: "other_t_fkey"}, "update",
			`the update changes the values of a row that rows of table s.other still reference through foreign key "other_t_fkey": ` +
				"change or remove those rows first, or declare the row with the values that they reference",
		},
		{"row to delete", &pgconn.PgError{Routine: serverRoutine, Code: "23503", TableName: "other"}, "delete from", "the row is still referenced"},
		// A key RESTRICT refuses a row that rows still reference, with an
		// error of its own from PostgreSQL 18, also when the key is one of
		// the table itself, and never waits for the commit.
		{"row to delete under RESTRICT", &pgconn.PgError{Routine: serverRoutine, Code: "23001", TableName: "other"}, "delete from", stillReferencedRow},
		{
			"update of a referenced row under RESTRICT", &pgconn.PgError{Routine: serverRoutine, Code: "23001", SchemaName: "s", TableName: "other", ConstraintName: "other_t_fkey"}, "update",
			`the update changes the values of a row that rows of table s.other still reference through foreign key "other_t_fkey": ` +
				"change or remove those rows first, or declare the row with the values that they reference",
		},
		{
			"update of a row that its own table references under RESTRICT", &pgconn.PgError{Routine: serverRoutine, Code: "23001", SchemaName: "s", TableName: "t", ConstraintName: "t_parent_fkey"}, "update",
			`the update changes the values of a row that rows of table s.t still reference through foreign key "t_parent_fkey"`,
		},
		{"RESTRICT at the commit", &pgconn.PgError{Routine: serverRoutine, Code: "23001"}, "commit", ""},
		{"RESTRICT before the moves", &pgconn.PgError{Routine: serverRoutine, Code: "23001"}, checkDeferredVerb, ""},
		{"RESTRICT in an insert", &pgconn.PgError{Routine: serverRoutine, Code: "23001"}, "insert into", ""},
		{"deferred at the commit", &pgconn.PgError{Routine: serverRoutine, Code: "23503"}, "commit", "a deferred foreign key failed at the commit"},
		{"deferred before the moves", &pgconn.PgError{Routine: serverRoutine, Code: "23503"}, checkDeferredVerb, "a deferred foreign key failed before the moves of the sequences, as it would at the commit"},
		{"check", &pgconn.PgError{Routine: serverRoutine, Code: "23514"}, "commit", "a row that the apply writes breaks a CHECK constraint of the table: change the value that breaks it"},
		{"not null", &pgconn.PgError{Routine: serverRoutine, Code: "23502", ColumnName: "c"}, "insert into", `column "c" gets no value`},
		{"privilege", &pgconn.PgError{Routine: serverRoutine, Code: "42501"}, "insert into", "grant it to the role"},
		{"other", &pgconn.PgError{Routine: serverRoutine, Code: "22012"}, "update", ""},
	}
	for _, tt := range tests {
		got := adviceFor(tt.err, tt.verb, table)
		if tt.advice == "" && got != "" || !strings.Contains(got, tt.advice) {
			t.Errorf("%s: adviceFor = %q, want %q in it", tt.name, got, tt.advice)
		}
	}
	// A constraint deferred to the commit fails after every write.
	for _, tt := range []struct {
		code, verb, want string
	}{
		{
			code: "23505", verb: "commit",
			want: "two rows hold the same value of a unique key that is deferred to the commit, after the writes of the apply: " +
				"change the declared value, or the row of the database that holds it",
		},
		{
			code: "23P01", verb: checkDeferredVerb,
			want: "two rows conflict under an exclusion constraint that is deferred to the commit, after the writes of the apply: " +
				"change the declared values, or the row of the database that conflicts with them",
		},
	} {
		if got := adviceFor(&pgconn.PgError{Routine: serverRoutine, Code: tt.code}, tt.verb, table); got != tt.want {
			t.Errorf("adviceFor(%s, %s) =\n%s\nwant\n%s", tt.code, tt.verb, got, tt.want)
		}
	}
	// A serialization failure and a deadlock each say what happened.
	for code, want := range map[string]string{
		"40001": "another transaction changed the rows while the apply ran, so nothing was written: run the apply again",
		"40P01": "the apply and another transaction waited for each other's locks, directly or through other transactions, " +
			"a deadlock, which PostgreSQL broke by ending the apply, so nothing was written: run the apply again",
	} {
		if got := adviceFor(&pgconn.PgError{Routine: serverRoutine, Code: code}, "delete from", table); got != want {
			t.Errorf("adviceFor(%s) =\n%s\nwant\n%s", code, got, want)
		}
	}

	e := &writeError{statement: "update table s.t", err: &pgconn.PgError{Routine: serverRoutine,
		Code: "40001", Message: "could not serialize access", Detail: "d", Hint: "h", ConstraintName: "c",
	}, advice: "a"}
	if want := "update table s.t: could not serialize access (detail: d) (hint: h) (constraint: c): a"; e.Error() != want {
		t.Errorf("Error = %s, want %s", e, want)
	}
	// A detail on several lines, as a deadlock gives it, stays on one line.
	deadlock := &writeError{statement: "update table m.status", err: &pgconn.PgError{Routine: serverRoutine,
		Code: "40P01", Message: "deadlock detected",
		Detail: "Process 6365 waits for ShareLock on transaction 1394; blocked by process 6364.\n" +
			"Process 6364 waits for ShareLock on transaction 1395; blocked by process 6365.",
		Hint: "See server log for query details.",
	}, advice: deadlockAdvice}
	want := "update table m.status: deadlock detected (detail: Process 6365 waits for ShareLock on transaction 1394; blocked by process 6364. " +
		"Process 6364 waits for ShareLock on transaction 1395; blocked by process 6365.) (hint: See server log for query details.): " +
		"the apply and another transaction waited for each other's locks, directly or through other transactions, " +
		"a deadlock, which PostgreSQL broke by ending the apply, so nothing was written: run the apply again"
	if deadlock.Error() != want || !errors.Is(deadlock, ErrConflict) {
		t.Errorf("Error of a deadlock =\n%s\nwant\n%s", deadlock, want)
	}
	var pgErr *pgconn.PgError
	if !errors.Is(e, ErrConflict) || !errors.As(e, &pgErr) {
		t.Errorf("%v is not ErrConflict and a *pgconn.PgError", e)
	}
	plain := &writeError{statement: "insert into table s.t", err: &pgconn.PgError{Routine: serverRoutine, Code: "23505", Message: "m"}}
	if errors.Is(plain, ErrConflict) || plain.Error() != "insert into table s.t: m" {
		t.Errorf("writeError = %v", plain)
	}
}

// An error of any statement of the batch of a write names that statement,
// keeps what PostgreSQL said, and gets the advice of its kind; only the
// write itself turns a violation of the match key into a conflict.
func TestWriteFailure(t *testing.T) {
	meta := testMeta()
	meta.keyIndexes = map[string][]string{"t_pkey": {"id"}}
	op := equality{kind: compareOperator, schema: "pg_catalog", op: "="}
	lt := &loadedTable{meta: meta, c: &comparison{key: []column{{name: "id", eq: op}}}}
	rls := &pgconn.PgError{Routine: serverRoutine, Code: "42501", Message: `query would be affected by row-level security policy for table "t"`, Detail: "d", Hint: "h", ConstraintName: "c"}
	err := lt.writeFailure("pick the rows to update in table s.t", false, "update", rls, writeFacts{})
	want := `pick the rows to update in table s.t: query would be affected by row-level security policy for table "t" (detail: d) (hint: h) (constraint: c): ` +
		"the role lacks a privilege that the statement needs: grant it to the role"
	if err == nil || err.Error() != want {
		t.Errorf("writeFailure of a pick =\n%v\nwant\n%s", err, want)
	}
	serialization := &pgconn.PgError{Routine: serverRoutine, Code: "40001", Message: "could not serialize access"}
	err = lt.writeFailure("pick the rows to delete from table s.t", false, "delete from", serialization, writeFacts{})
	if !errors.Is(err, ErrConflict) || !strings.HasPrefix(err.Error(), "pick the rows to delete from table s.t: could not serialize access: ") {
		t.Errorf("writeFailure of a serialization failure in a pick = %v, want ErrConflict", err)
	}
	key := &pgconn.PgError{Routine: serverRoutine, Code: "23505", Message: "duplicate key value", SchemaName: "s", TableName: "t", ConstraintName: "t_pkey"}
	// The row that holds the key came from another transaction, or from a
	// trigger of the write, which kortopi cannot tell apart.
	err = lt.writeFailure("insert into table s.t", true, "insert into", key, writeFacts{})
	want = "insert into table s.t: duplicate key value (constraint: t_pkey): " +
		"another transaction inserted a row with the key of a row to insert after the apply read table s.t, " +
		"or a trigger of the insert changed the key of a row to insert to the key of a row that the table holds, so nothing was written: " +
		"run the apply again, and if it fails again, check the triggers of table s.t"
	if !errors.Is(err, ErrConflict) || err.Error() != want {
		t.Errorf("writeFailure of the match key in the write =\n%v\nwant ErrConflict and\n%s", err, want)
	}
	err = lt.writeFailure("update table s.t", true, "update", key, writeFacts{})
	want = "update table s.t: duplicate key value (constraint: t_pkey): " +
		"a trigger of the update changed the key of a row to the key of another row of table s.t, " +
		"or another transaction changed the rows while the apply ran, so nothing was written: " +
		"run the apply again, and if it fails again, check the triggers of table s.t"
	if !errors.Is(err, ErrConflict) || err.Error() != want {
		t.Errorf("writeFailure of the match key in an update =\n%v\nwant ErrConflict and\n%s", err, want)
	}
	// A table without a trigger of the statement cannot have given a row the
	// key: another transaction did.
	err = lt.writeFailure("insert into table s.t", true, "insert into", key, writeFacts{known: true})
	want = "insert into table s.t: duplicate key value (constraint: t_pkey): " +
		"another transaction inserted a row with the key of a row to insert after the apply read table s.t, so nothing was written: run the apply again"
	if !errors.Is(err, ErrConflict) || err.Error() != want {
		t.Errorf("writeFailure of the match key without triggers =\n%v\nwant ErrConflict and\n%s", err, want)
	}
	err = lt.writeFailure("update table s.t", true, "update", key, writeFacts{known: true})
	want = "update table s.t: duplicate key value (constraint: t_pkey): " + ErrConflict.Error()
	if !errors.Is(err, ErrConflict) || err.Error() != want {
		t.Errorf("writeFailure of the match key in an update without triggers =\n%v\nwant ErrConflict and\n%s", err, want)
	}
	err = lt.writeFailure("insert into table s.t", true, "insert into", key, writeFacts{known: true, triggers: true})
	if err == nil || !strings.HasSuffix(err.Error(), "run the apply again, and if it fails again, check the triggers of table s.t") {
		t.Errorf("writeFailure of the match key with triggers = %v, want the advice to check the triggers", err)
	}
	if err := lt.writeFailure("read the values of on_insert of table s.t", false, "insert into", key, writeFacts{}); errors.Is(err, ErrConflict) {
		t.Errorf("writeFailure of the match key around the write = %v, want no ErrConflict", err)
	}
	// An index of another table with the name of the index of the match key,
	// as the primary key of a table of another schema, into which ON DELETE
	// SET DEFAULT writes, is not the match key.
	other := &pgconn.PgError{Routine: serverRoutine, Code: "23505", Message: "duplicate key value", SchemaName: "y", TableName: "t", ConstraintName: "t_pkey"}
	if err := lt.writeFailure("delete from table s.t", true, "delete from", other, writeFacts{known: true}); errors.Is(err, ErrConflict) ||
		!strings.Contains(err.Error(), "the deletion wrote a value of a unique key that another row holds") {
		t.Errorf("writeFailure of an index of another table with the name of the match key = %v, want the advice of a unique key", err)
	}
	broken := lt.writeFailure("set the settings of the session to update table s.t", false, "update", io.ErrUnexpectedEOF, writeFacts{})
	if !errors.Is(broken, io.ErrUnexpectedEOF) || broken.Error() != "set the settings of the session to update table s.t: unexpected EOF" {
		t.Errorf("writeFailure of a broken connection = %v", broken)
	}
}

func TestWritesOnASessionOfAPlan(t *testing.T) {
	ctx := t.Context()
	table := declaration.Table{Name: declaration.TableName{Schema: "s", Name: "t"}}
	req := plan.DiffRequest{Table: table}
	s := &Session{}
	if _, err := s.Insert(ctx, req); !errors.Is(err, errNotApply) {
		t.Errorf("Insert: %v", err)
	}
	if err := s.Commit(ctx); !errors.Is(err, errNotApply) {
		t.Errorf("Commit: %v", err)
	}

	s = &Session{apply: true, loaded: map[declaration.TableName]*loadedTable{}}
	if err := s.Defer(ctx, nil); err != nil {
		t.Errorf("Defer of nothing: %v", err)
	}
	err := s.Defer(ctx, []apply.ForeignKey{{Name: "f", Table: table.Name}})
	if err == nil || err.Error() != `foreign key "f" of table s.t is not DEFERRABLE, so its check cannot wait for the commit` {
		t.Errorf("Defer of a key that is not deferrable: %v", err)
	}
	if _, err := s.Update(ctx, req); err == nil || !strings.Contains(err.Error(), "Diff has not loaded its declared rows") {
		t.Errorf("Update of a table that Diff did not load: %v", err)
	}
	pending := req
	pending.Pending = []string{"floor"}
	if _, err := s.Delete(ctx, pending); err == nil || err.Error() != `table s.t: column "floor" does not exist yet: apply the schema first` {
		t.Errorf("Delete with a pending column: %v", err)
	}
	s.committed = true
	if _, err := s.Insert(ctx, req); err == nil {
		t.Error("Insert after the commit succeeded")
	}
	if err := s.Commit(ctx); err == nil {
		t.Error("a second Commit succeeded")
	}
}

func TestCheckWrites(t *testing.T) {
	meta := testMeta()
	for i := range meta.columns {
		meta.columns[i].insertable = true
		meta.columns[i].updatable = true
	}
	op := equality{kind: compareOperator, schema: "pg_catalog", op: "="}
	c := &comparison{key: []column{{name: "id", eq: op}}, compare: []column{{name: "name", eq: op}}}
	table := declaration.Table{Name: meta.name}
	s := &Session{role: "w"}
	lt := &loadedTable{meta: meta, c: c, inserts: 1, updates: 1}
	if err := s.checkWrites(lt, table); err != nil {
		t.Errorf("checkWrites with every privilege: %v", err)
	}
	meta.columns[1].updatable = false
	want := `an apply needs UPDATE on table s.t, and the role "w" may not update its column "name": grant the role UPDATE on the table`
	if err := s.checkWrites(lt, table); err == nil || err.Error() != want {
		t.Errorf("checkWrites = %v, want %s", err, want)
	}
	lt.updates = 0
	if err := s.checkWrites(lt, table); err != nil {
		t.Errorf("checkWrites without updates: %v", err)
	}
	// A column of on_insert needs INSERT too, and only for rows to insert.
	c.onInsert = []insertColumn{{name: "name", literal: "'x'"}}
	meta.columns[1].insertable = false
	want = `an apply needs INSERT on table s.t, and the role "w" may not insert into its column "name": grant the role INSERT on the table`
	if err := s.checkWrites(lt, table); err == nil || err.Error() != want {
		t.Errorf("checkWrites of a column of on_insert = %v, want %s", err, want)
	}
	lt.inserts = 0
	if err := s.checkWrites(lt, table); err != nil {
		t.Errorf("checkWrites without inserts: %v", err)
	}
	lt.inserts = 1
	meta.columns[1].insertable = true
	meta.columns[0].insertable = false
	want = `an apply needs INSERT on table s.t, and the role "w" may not insert into its column "id": grant the role INSERT on the table`
	if err := s.checkWrites(lt, table); err == nil || err.Error() != want {
		t.Errorf("checkWrites = %v, want %s", err, want)
	}

	other := &tableMeta{name: declaration.TableName{Schema: "a", Name: "b"}}
	s.loaded = map[declaration.TableName]*loadedTable{
		meta.name:  {meta: meta, deletes: 1},
		other.name: {meta: other, deletes: 2},
	}
	meta.deletable = true
	want = `an apply needs DELETE on table a.b, and the role "w" lacks it: grant the role DELETE on the table, or apply without deleting rows`
	if err := s.checkDeletes(t.Context()); err == nil || err.Error() != want {
		t.Errorf("checkDeletes = %v, want %s", err, want)
	}
	other.deletable = true
	// The deletions need their effect, which Effects computes.
	want = "the effect of the deletions is not known: compute it with Effects before the first deletion"
	if err := s.checkDeletes(t.Context()); err == nil || err.Error() != want {
		t.Errorf("checkDeletes without the effect = %v, want %s", err, want)
	}
	// With the effect, it reads the rows that the transaction wrote, which
	// the integration tests show.
}

func TestMatchKeyIndex(t *testing.T) {
	meta := testMeta()
	meta.keyIndexes = map[string][]string{"t_pkey": {"id"}, "t_name_key": {"name"}, "t_pair": {"name", "id"}}
	op := equality{kind: compareOperator, schema: "pg_catalog", op: "="}
	lt := &loadedTable{meta: meta, c: &comparison{key: []column{{name: "id", eq: op}}}}
	for index, want := range map[string]bool{"t_pkey": true, "t_name_key": false, "t_pair": false, "other": false, "": false} {
		if got := lt.matchKeyIndex(index); got != want {
			t.Errorf("matchKeyIndex(%q) = %v, want %v", index, got, want)
		}
	}
	lt.c.key = append(lt.c.key, column{name: "name", eq: op})
	if !lt.matchKeyIndex("t_pair") {
		t.Error("matchKeyIndex of a composite key in another order = false")
	}
}

// A domain that does not allow NULL names no column in its error, so the
// advice names the columns of the table that have the domain.
func TestWriteFailureOfADomain(t *testing.T) {
	meta := testMeta()
	meta.columns = append(meta.columns,
		columnMeta{name: "note", typeName: `"s"."note_text"`}, columnMeta{name: "memo", typeName: `"s"."note_text"`},
		columnMeta{name: "other", typeName: `"s"."other_text"`})
	all := meta.columns
	op := equality{kind: compareOperator, schema: "pg_catalog", op: "="}
	lt := &loadedTable{meta: meta, c: &comparison{key: []column{{name: "id", eq: op}}}, settingsFile: "d2/kortopi.toml"}
	domainErr := func(schema, name string) *pgconn.PgError {
		return &pgconn.PgError{Routine: serverRoutine, Code: "23502", Message: "domain " + schema + "." + name + " does not allow null values", SchemaName: schema, DataTypeName: name}
	}
	for _, tt := range []struct {
		name, verb string
		err        *pgconn.PgError
		columns    []columnMeta
		want       string
	}{
		{
			name: "one column", verb: "insert into", err: domainErr("s", "note_text"), columns: all[:7],
			want: `insert into table s.t: domain s.note_text does not allow null values: column "note" of table s.t has this domain, ` +
				"and a row that the insert writes holds NULL in it, or a trigger wrote NULL into a column of this domain in another table: declare the column with a value in every row, " +
				`give it a value in on_insert of [tables."s.t"] in d2/kortopi.toml, or give it a default in the schema, or change the trigger`,
		},
		{
			name: "two columns", verb: "insert into", err: domainErr("s", "note_text"),
			want: `insert into table s.t: domain s.note_text does not allow null values: columns "note" and "memo" of table s.t have this domain, ` +
				"and a row that the insert writes holds NULL in one of them, or a trigger wrote NULL into a column of this domain in another table: declare each of them with a value in every row, " +
				`give it a value in on_insert of [tables."s.t"] in d2/kortopi.toml, or give it a default in the schema, or change the trigger`,
		},
		{
			// A column of a domain over the domain of the error.
			name: "no column", verb: "insert into", err: domainErr("s", "base_text"),
			want: `insert into table s.t: domain s.base_text does not allow null values: a trigger wrote NULL into a column of this domain in another table, ` +
				"or a column of table s.t has a domain over this domain, and a row that the insert writes holds NULL in it: change the trigger, " +
				`or declare the column with a value in every row, give it a value in on_insert of [tables."s.t"] in d2/kortopi.toml, or give it a default in the schema`,
		},
		{
			// An update writes only declared values, and an action of a
			// foreign key can write NULL into another table, which
			// PostgreSQL does not name.
			name: "update", verb: "update", err: domainErr("s", "note_text"), columns: all[:7],
			want: `update table s.t: domain s.note_text does not allow null values: column "note" of table s.t has this domain, ` +
				"and a row that the update writes holds NULL in it, or an action of a foreign key that references a row to update, as ON UPDATE SET NULL, or a trigger, wrote NULL into a column of this domain in another table: " +
				"declare a value of the column in every row, or change or remove the rows that reference the rows to update first, or declare those rows with the values that they reference",
		},
		{
			// No column of the table has the domain: an action of a foreign
			// key comes first.
			name: "update, no column", verb: "update", err: domainErr("s", "base_text"),
			want: `update table s.t: domain s.base_text does not allow null values: an action of a foreign key that references a row to update, as ON UPDATE SET NULL, or a trigger, wrote NULL into a column of this domain in another table, ` +
				"or a column of table s.t has a domain over this domain, and a row that the update writes holds NULL in it: " +
				"change or remove the rows that reference the rows to update first, or declare those rows with the values that they reference, or declare a value of the column in every row",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lt.meta.columns = all
			if tt.columns != nil {
				lt.meta.columns = tt.columns
			}
			err := lt.writeFailure(tt.verb+" table s.t", true, tt.verb, tt.err, writeFacts{})
			if err == nil || err.Error() != tt.want {
				t.Errorf("writeFailure =\n%v\nwant\n%s", err, tt.want)
			}
		})
	}
}

// A CHECK constraint that an insert breaks may come from a declared value, a
// value of on_insert, which the advice names when the table has such values,
// a default, or a trigger; one that an update breaks from a declared value or
// a trigger.
func TestWriteFailureOfACheck(t *testing.T) {
	op := equality{kind: compareOperator, schema: "pg_catalog", op: "="}
	lt := &loadedTable{meta: testMeta(), c: &comparison{key: []column{{name: "id", eq: op}}}, settingsFile: "d14/kortopi.toml"}
	check := &pgconn.PgError{Routine: serverRoutine, Code: "23514", Message: `new row for relation "t" violates check constraint "t_x_check"`, ConstraintName: "t_x_check"}
	start := `new row for relation "t" violates check constraint "t_x_check" (constraint: t_x_check): `
	want := "insert into table s.t: " + start + "a row to insert breaks a CHECK constraint of the table with a declared value, " +
		"the default of a column that the declaration does not name, or a value that a trigger writes: change the value that breaks it"
	if err := lt.writeFailure("insert into table s.t", true, "insert into", check, writeFacts{}); err == nil || err.Error() != want {
		t.Errorf("writeFailure without on_insert =\n%v\nwant\n%s", err, want)
	}
	lt.c.onInsert = []insertColumn{{name: "x", literal: "'11'"}}
	want = "insert into table s.t: " + start + "a row to insert breaks a CHECK constraint of the table with a declared value, " +
		`a value of on_insert of [tables."s.t"] in d14/kortopi.toml, the default of a column that the declaration does not name, ` +
		"or a value that a trigger writes: change the value that breaks it"
	if err := lt.writeFailure("insert into table s.t", true, "insert into", check, writeFacts{}); err == nil || err.Error() != want {
		t.Errorf("writeFailure with on_insert =\n%v\nwant\n%s", err, want)
	}
	// An update writes no value of on_insert, and no default.
	want = "update table s.t: " + start +
		"a row to update breaks a CHECK constraint of the table with a declared value, or a value that a trigger writes: change the value that breaks it"
	if err := lt.writeFailure("update table s.t", true, "update", check, writeFacts{}); err == nil || err.Error() != want {
		t.Errorf("writeFailure of an update =\n%v\nwant\n%s", err, want)
	}
}

// The advice of a unique key or an exclusion constraint names the causes
// that the plan and the catalogs leave, and the ways out that the kind of
// the key and the mode allow: an insert runs before the updates and the
// deletions, the rows to update, the rows to delete, and the stored rows
// that the declaration lacks, are those that the plan counted, mode sync deletes with --allow-delete and the other
// modes delete nothing, and an update checks a constraint that is not
// DEFERRABLE row by row, so that rows cannot swap their values. Rows match
// by a unique key whose columns are declared and NOT NULL, of an index that
// can match rows; such a key can become DEFERRABLE when no foreign key
// references it. A value that the declaration does not give comes from
// on_insert, from a generated column, or from a default. A row that another
// transaction wrote is always a cause.
func TestUniqueAndExclusionAdvice(t *testing.T) {
	op := equality{kind: compareOperator, schema: "pg_catalog", op: "="}
	meta := testMeta()
	meta.columns = append(meta.columns, columnMeta{name: "slug", notNull: true, typ: 25, eq: op}, columnMeta{name: "tag", notNull: true, typ: 25, eq: op})
	// t_name_key holds a column that may be NULL, t_slug_key a declared one
	// that is NOT NULL, and t_tag_key, t_ident_key, and t_gen_key columns
	// that the declaration does not name, of on_insert, of a default, and
	// generated; t_expr_key is set aside, as an index of an expression is.
	meta.keyIndexes = map[string][]string{"t_name_key": {"name"}, "t_slug_key": {"slug"}, "t_tag_key": {"tag"}, "t_ident_key": {"ident"}, "t_gen_key": {"gen"}, "t_x_key": {"x"}}
	c := &comparison{
		key: []column{{name: "id", eq: op}}, compare: []column{{name: "name", eq: op}, {name: "slug", eq: op}},
		onInsert: []insertColumn{{name: "tag", literal: "'x'"}},
	}
	table := func(lt loadedTable) *loadedTable {
		lt.meta, lt.c, lt.settingsFile = meta, c, "data/kortopi.toml"
		return &lt
	}
	sync := table(loadedTable{updating: true, sync: true, updates: 1, deletes: 1})
	syncUpdates := table(loadedTable{updating: true, sync: true, updates: 1})
	syncNone := table(loadedTable{updating: true, sync: true})
	upsert := table(loadedTable{updating: true, updates: 1, undeclared: true})
	upsertNone := table(loadedTable{updating: true})
	insert := table(loadedTable{undeclared: true})
	plain := writeFacts{known: true}
	deferrable := writeFacts{known: true, deferrable: true}
	referenced := writeFacts{known: true, referenced: true}
	const unique = "another row already holds the value of a unique key other than the match key: the row may be "
	const exclusion = "another row already holds values that conflict with the row under the exclusion constraint: the row may be "
	const updateLater = "one that this apply updates later, since an apply inserts before it updates, "
	const deleteSync = "one that this apply deletes later, with --allow-delete, or leaves in place, without it"
	const another = "a row that another transaction wrote after the apply read the table"
	const again = "run the apply again, if another transaction wrote it"
	const changeSync = "change or delete that row in an earlier apply (declare its new value, or remove it from the declaration and apply with --allow-delete)"
	const changeUpsert = "change or delete that row first (declare its new value in an earlier apply, or delete it with a statement of your own)"
	const swap = "a declared row whose value of the key the update changes too, as when declared rows swap their values or pass them on, "
	const twoApplies = "change rows that swap or pass on their values in two applies, the first of which gives them values that no row holds"
	const deferNow = "create the key again as DEFERRABLE, which PostgreSQL then checks at the end of the statement"
	for _, tt := range []struct {
		name  string
		lt    *loadedTable
		code  string
		index string
		verb  string
		facts writeFacts
		want  string
	}{
		{
			name: "insert, sync, a declared key that is NOT NULL", lt: sync, code: uniqueViolation, index: "t_slug_key", verb: "insert into", facts: plain,
			want: unique + updateLater + deleteSync + ", another declared row, or " + another + ": " +
				"change the declared value, match the rows by that key, " + changeSync + ", and then declare the new row, or " + again,
		},
		{
			// Any update can change a value of the key, also through a
			// generated column, a trigger, or ON UPDATE CASCADE.
			name: "insert, sync, rows to update and none to delete", lt: syncUpdates, code: uniqueViolation, index: "t_slug_key", verb: "insert into", facts: plain,
			want: unique + updateLater + "another declared row, or " + another + ": " +
				"change the declared value, match the rows by that key, " + changeSync + ", and then declare the new row, or " + again,
		},
		{
			name: "insert, sync, nothing to update or to delete", lt: syncNone, code: uniqueViolation, index: "t_slug_key", verb: "insert into", facts: plain,
			want: unique + "another declared row or " + another + ": " +
				"change the declared value, match the rows by that key, " + changeSync + ", and then declare the new row, or " + again,
		},
		{
			name: "insert, upsert, a key whose column may be NULL", lt: upsert, code: uniqueViolation, index: "t_name_key", verb: "insert into", facts: plain,
			want: unique + updateLater + "a stored row that the declaration lacks, which mode upsert leaves in place, another declared row, or " + another + ": " +
				"change the declared value, " + changeUpsert + ", and then declare the new row, or " + again,
		},
		{
			name: "insert, upsert, every stored row declared", lt: upsertNone, code: uniqueViolation, index: "t_slug_key", verb: "insert into", facts: plain,
			want: unique + "another declared row or " + another + ": " +
				"change the declared value, match the rows by that key, " + changeUpsert + ", and then declare the new row, or " + again,
		},
		{
			name: "insert, a value of on_insert", lt: insert, code: uniqueViolation, index: "t_tag_key", verb: "insert into", facts: plain,
			want: unique + "a stored row that the declaration lacks, which mode insert leaves in place, another declared row, " +
				`another row to insert, which gets the same value of on_insert of [tables."s.t"] in data/kortopi.toml for column "tag", or ` + another + ": " +
				`declare column "tag" with a value of its own in each row, change or delete that row first, with a statement of your own, ` +
				"and then declare the new row, or " + again,
		},
		{
			name: "insert, a default or a sequence", lt: syncNone, code: uniqueViolation, index: "t_x_key", verb: "insert into", facts: plain,
			want: unique + `another declared row, a row that holds the value that the default of column "x", which the declaration does not name, gives: ` +
				"another row to insert, when the default gives every row the same value, or a stored row, when it takes the value from a sequence " +
				"that is behind the values that the table holds, or " + another + ": " +
				`declare column "x" with a value of its own in each row, or move the sequence beyond the values that the table holds, ` +
				changeSync + ", and then declare the new row, or " + again,
		},
		{
			// A row cannot give an identity column GENERATED ALWAYS a value.
			name: "insert, an identity column GENERATED ALWAYS", lt: syncNone, code: uniqueViolation, index: "t_ident_key", verb: "insert into", facts: plain,
			want: unique + `another declared row, a stored row that holds the value that the sequence of identity column "ident", which is GENERATED ALWAYS, gives, ` +
				"as it does when it is behind the values that the table holds, or " + another + ": " +
				"move the sequence beyond the values that the table holds, " + changeSync + ", and then declare the new row, or " + again,
		},
		{
			name: "insert, a generated column", lt: syncNone, code: uniqueViolation, index: "t_gen_key", verb: "insert into", facts: plain,
			want: unique + `another declared row, another row whose declared values give generated column "gen" the same value, or ` + another + ": " +
				`change the declared values that generated column "gen" is computed from, ` + changeSync + ", and then declare the new row, or " + again,
		},
		{
			name: "insert, an index that cannot match rows", lt: syncNone, code: uniqueViolation, index: "t_expr_key", verb: "insert into", facts: plain,
			want: unique + "another declared row, another row to insert, with a declared value, a value of on_insert, or the default of a column " +
				"that the declaration does not name, or " + another + ": " +
				"change the value that the rows give the key, " + changeSync + ", and then declare the new row, or " + again,
		},
		{
			name: "update, sync, a key that is not DEFERRABLE", lt: sync, code: uniqueViolation, index: "t_slug_key", verb: "update", facts: plain,
			want: unique + "another declared row that holds the same value, " + swap +
				"which fails because the key is not DEFERRABLE, so PostgreSQL checks it for each row as the update writes it, " + deleteSync + ", or " + another + ": " +
				"give each declared row a value of its own, " + twoApplies + ", " + deferNow + ", " + changeSync + ", or " + again,
		},
		{
			name: "update, an index that cannot be a constraint", lt: syncNone, code: uniqueViolation, index: "t_expr_key", verb: "update", facts: plain,
			want: unique + "another declared row that holds the same value, " + swap +
				"which fails because the key is not DEFERRABLE, so PostgreSQL checks it for each row as the update writes it, or " + another + ": " +
				"give each declared row a value of its own, " + twoApplies + ", " + changeSync + ", or " + again,
		},
		{
			name: "update, upsert, a key that a foreign key references", lt: upsert, code: uniqueViolation, index: "t_slug_key", verb: "update", facts: referenced,
			want: unique + "another declared row that holds the same value, " + swap +
				"which fails because the key is not DEFERRABLE, so PostgreSQL checks it for each row as the update writes it, " +
				"a stored row that the declaration lacks, which mode upsert leaves in place, or " + another + ": " +
				"give each declared row a value of its own, " + twoApplies + ", " + changeUpsert + ", or " + again,
		},
		{
			name: "update, a key that is DEFERRABLE", lt: sync, code: uniqueViolation, index: "t_slug_key", verb: "update", facts: deferrable,
			want: unique + "another declared row that holds the same value, " + deleteSync + ", or " + another + ": " +
				"give each declared row a value of its own, " + changeSync + ", or " + again,
		},
		{
			name: "update, facts not known", lt: sync, code: uniqueViolation, index: "t_slug_key", verb: "update", facts: writeFacts{},
			want: unique + "another declared row that holds the same value, " + swap +
				"which fails when the key is not DEFERRABLE, as PostgreSQL then checks it for each row as the update writes it, " + deleteSync + ", or " + another + ": " +
				"give each declared row a value of its own, " + twoApplies + ", " + changeSync + ", or " + again,
		},
		{
			name: "deletion", lt: sync, code: uniqueViolation, index: "t_slug_key", verb: "delete from", facts: plain,
			want: "the deletion wrote a value of a unique key that another row holds: ON DELETE SET NULL or SET DEFAULT of a foreign key " +
				"set a column of the key in a row that references a row to delete, or a trigger of the deletion wrote the row: " +
				"change the rows that reference the rows to delete first, or the default of the column, or keep the rows to delete in the declaration",
		},
		{
			name: "exclusion, insert, sync", lt: sync, code: exclusionViolation, verb: "insert into", facts: plain,
			want: exclusion + updateLater + deleteSync + ", another declared row, or " + another + ": " +
				"change the declared values, change or delete that row in an earlier apply (declare its new values, or remove it from the declaration " +
				"and apply with --allow-delete), and then declare the new row, or " + again,
		},
		{
			name: "exclusion, update, upsert", lt: upsert, code: exclusionViolation, verb: "update", facts: plain,
			want: exclusion + "another declared row whose values conflict with it, a declared row whose values the update changes too, " +
				"as when declared rows swap their values or pass them on, which fails because the constraint is not DEFERRABLE, " +
				"so PostgreSQL checks it for each row as the update writes it, a stored row that the declaration lacks, which mode upsert leaves in place, or " +
				another + ": give the declared rows values that do not conflict, change rows that swap or pass on their values in two applies, " +
				"the first of which gives them values that conflict with no row, create the constraint again as DEFERRABLE, " +
				"which PostgreSQL then checks at the end of the statement, change or delete that row first " +
				"(declare its new values in an earlier apply, or delete it with a statement of your own), or " + again,
		},
		{
			name: "exclusion, deletion", lt: upsert, code: exclusionViolation, verb: "delete from", facts: writeFacts{},
			want: "the deletion wrote values that conflict with another row under an exclusion constraint: ON DELETE SET NULL or SET DEFAULT of a foreign key " +
				"set a column of the constraint in a row that references a row to delete, or a trigger of the deletion wrote the row: " +
				"change the rows that reference the rows to delete first, or the default of the column, or keep the rows to delete in the declaration",
		},
	} {
		if got := tt.lt.advice(&pgconn.PgError{Routine: serverRoutine, Code: tt.code, ConstraintName: tt.index}, tt.verb, tt.facts); got != tt.want {
			t.Errorf("%s: advice =\n%s\nwant\n%s", tt.name, got, tt.want)
		}
	}
}

// A row that a deletion fails on is named by PostgreSQL with its own columns,
// such as a generated ID; the advice names the rows to delete by the match
// key, as the plan shows them.
func TestWriteFailureOfADeletion(t *testing.T) {
	op := equality{kind: compareOperator, schema: "pg_catalog", op: "="}
	refused := &pgconn.PgError{Routine: serverRoutine,
		Code: "23503", Message: `update or delete on table "t" violates foreign key constraint "r_t_fkey" on table "r"`,
		Detail: `Key (id)=(56583e77-12aa-4a9a-bfd7-a4d7cd5e3977) is still referenced from table "r".`, SchemaName: "s", TableName: "r", ConstraintName: "r_t_fkey",
	}
	start := `delete from table s.t: update or delete on table "t" violates foreign key constraint "r_t_fkey" on table "r" ` +
		`(detail: Key (id)=(56583e77-12aa-4a9a-bfd7-a4d7cd5e3977) is still referenced from table "r".) (constraint: r_t_fkey): ` +
		"the row is still referenced by other rows: "
	// PostgreSQL 18 refuses the deletion of a key RESTRICT with an error of
	// its own.
	restricted := &pgconn.PgError{Routine: serverRoutine,
		Code: "23001", Message: `update or delete on table "t" violates RESTRICT setting of foreign key constraint "r_t_fkey" on table "r"`,
		Detail: `Key (id)=(56583e77-12aa-4a9a-bfd7-a4d7cd5e3977) is referenced from table "r".`, SchemaName: "s", TableName: "r", ConstraintName: "r_t_fkey",
	}
	restrictStart := `delete from table s.t: update or delete on table "t" violates RESTRICT setting of foreign key constraint "r_t_fkey" on table "r" ` +
		`(detail: Key (id)=(56583e77-12aa-4a9a-bfd7-a4d7cd5e3977) is referenced from table "r".) (constraint: r_t_fkey): ` +
		"the row is still referenced by other rows: "
	for _, tt := range []struct {
		name    string
		deletes int
		keys    []string
		want    string
	}{
		{
			name: "one row", deletes: 1, keys: []string{"code=qr_test"},
			want: "it is code=qr_test, the row to delete of table s.t, or a row that the deletion deletes with it, through ON DELETE CASCADE or a trigger: " +
				"change or remove the rows that reference it first, or keep code=qr_test in the declaration",
		},
		{
			name: "three rows", deletes: 3, keys: []string{"code=a", "code=b", "code=c"},
			want: "it is one of the 3 rows to delete of table s.t, code=a, code=b, and code=c, or a row that the deletion deletes with them, " +
				"through ON DELETE CASCADE or a trigger: change or remove the rows that reference it first, or keep the row to delete in the declaration",
		},
		{
			name: "more rows than are named", deletes: 12, keys: []string{"code=a", "code=b", "code=c", "code=d", "code=e"},
			want: "it is one of the 12 rows to delete of table s.t, code=a, code=b, code=c, code=d, code=e, and 7 more, or a row that the deletion deletes with them, " +
				"through ON DELETE CASCADE or a trigger: change or remove the rows that reference it first, or keep the row to delete in the declaration",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lt := &loadedTable{meta: testMeta(), c: &comparison{key: []column{{name: "code", eq: op}}}, deletes: tt.deletes, deleteKeys: tt.keys}
			err := lt.writeFailure("delete from table s.t", true, "delete from", refused, writeFacts{known: true})
			if want := start + tt.want; err == nil || err.Error() != want {
				t.Errorf("writeFailure =\n%v\nwant\n%s", err, want)
			}
			// When the read of the action of the key failed, the key may
			// also have set defaults that refer to no row.
			err = lt.writeFailure("delete from table s.t", true, "delete from", refused, writeFacts{})
			want := start + tt.want + `; or the deletion set the columns of foreign key "r_t_fkey" in rows of table s.r that reference a row that it deletes ` +
				"to their defaults, through ON DELETE SET DEFAULT, and the defaults refer to a row that does not exist: give those columns defaults that refer " +
				"to a row that stays, change or remove the rows that reference the rows to delete first, or keep the rows to delete in the declaration"
			if err == nil || err.Error() != want {
				t.Errorf("writeFailure without the facts =\n%v\nwant\n%s", err, want)
			}
			// RESTRICT sets no default, so its advice names the row alone,
			// without the facts, which the apply does not read for it.
			err = lt.writeFailure("delete from table s.t", true, "delete from", restricted, writeFacts{})
			if want := restrictStart + tt.want; err == nil || err.Error() != want {
				t.Errorf("writeFailure of RESTRICT =\n%v\nwant\n%s", err, want)
			}
		})
	}
	// No rows to delete are known: the advice names the row.
	lt := &loadedTable{meta: testMeta(), c: &comparison{key: []column{{name: "code", eq: op}}}}
	if err := lt.writeFailure("delete from table s.t", true, "delete from", restricted, writeFacts{}); err == nil || err.Error() != restrictStart+
		"change or remove those rows first, or keep the row in the declaration" {
		t.Errorf("writeFailure of RESTRICT without the rows to delete = %v", err)
	}
	// A key RESTRICT never refuses a reference to a row that does not exist,
	// and the apply reads nothing after it: a read would roll back the
	// transaction of the session, which has none here.
	if lt.refersToMissing(restricted, "update") || lt.refersToMissing(restricted, "insert into") {
		t.Error("refersToMissing(RESTRICT) = true")
	}
	if facts := (&Session{}).failureFacts(t.Context(), lt, "delete from", true, restricted); facts.known {
		t.Errorf("failureFacts(RESTRICT) = %+v, want no facts", facts)
	}
}

// commitTx is a transaction whose Commit returns err.
type commitTx struct {
	pgx.Tx
	err error
}

func (tx commitTx) Commit(context.Context) error {
	return tx.err
}

// testStart is the run of the server of the tests of a commit without a
// server.
var testStart = serverStart{
	postmaster: time.Date(2026, 12, 5, 9, 59, 11, 839829000, time.UTC),
	reset:      pgtype.Timestamptz{Time: time.Date(2026, 12, 5, 9, 59, 8, 461840000, time.UTC), Valid: true},
}

// testIdentity is the identity of a commit in the tests without a server.
var testIdentity = commitIdentity{xid: "1234", pid: 567, server: testStart}

// testAdvice is the advice of the error of a commit of testIdentity whose
// outcome is not known.
const testAdvice = "run kortopi plan to see the state of the database once the session of the apply has ended its commit on the server, " +
	"as a plan does not see the changes before: the session is pid 567 in pg_stat_activity, " +
	"and SELECT pg_xact_status('1234') on that server tells what became of its transaction: committed, aborted, or in progress" + testUnless

// testUnless is the condition of the advice of testIdentity: the names hold
// only on the run of the server that ran the transaction.
const testUnless = ", unless the server has restarted or failed over since: " +
	"the pid and the ID can then name another session and another transaction, and only a plan tells"

// commitSession returns a session of an apply whose commit returns err, with
// the identity testIdentity, as PrepareCommit reads it, and whose server
// answers the question of what became of the transaction with status from
// the run testStart; it fails the test when the session asks while ask is
// false.
func commitSession(t *testing.T, err error, status string, ask bool) *Session {
	t.Helper()
	return &Session{
		apply: true, tx: commitTx{err: err}, guard: &guard{}, commitID: testIdentity,
		statusHook: func(_ context.Context, xid string) (askedStatus, error) {
			if !ask || xid != testIdentity.xid {
				t.Errorf("the session asked what became of transaction %q, want no question", xid)
			}
			return askedStatus{status: pgtype.Text{String: status, Valid: status != ""}, server: testStart}, nil
		},
	}
}

// After the second interrupt, a commit without an answer is one whose answer
// kortopi stopped waiting for, and its error says so; an answer that came is
// still the answer when PostgreSQL sends only it, ROLLBACK, and an error
// message is not known, since kortopi does not ask the server any more
// (ADR-0043, ADR-0069).
func TestCommitGivenUp(t *testing.T) {
	s := commitSession(t, io.ErrUnexpectedEOF, "", false)
	s.interrupt.gaveUp = true
	err := s.Commit(t.Context())
	want := "commit the apply: the commit got no answer from the database, so it is not known whether the changes were made: " + testAdvice +
		" (cause: a second interrupt gave up the wait for the answer)"
	if err == nil || err.Error() != want || !errors.Is(err, apply.ErrUnknownOutcome) {
		t.Errorf("Commit after the second interrupt = %v, want %s", err, want)
	}
	if !s.guard.committing.Load() || !s.guard.noCancel.Load() || !s.commitSent {
		t.Error("Commit did not mark the commit as started, so a cancel request could stop it")
	}

	s = commitSession(t, pgx.ErrTxCommitRollback, "", false)
	s.interrupt.gaveUp = true
	if err := s.Commit(t.Context()); err == nil || errors.Is(err, apply.ErrUnknownOutcome) || !errors.Is(err, pgx.ErrTxCommitRollback) {
		t.Errorf("Commit rolled back after the second interrupt = %v, want the answer of PostgreSQL", err)
	}

	rejected := &pgconn.PgError{Routine: serverRoutine, Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "23503", Message: "m"}
	s = commitSession(t, rejected, "", false)
	s.interrupt.gaveUp = true
	if err := s.Commit(t.Context()); err == nil || !errors.Is(err, apply.ErrUnknownOutcome) || !errors.Is(err, rejected) {
		t.Errorf("Commit with an error message after the second interrupt = %v, want an outcome not known, caused by the message", err)
	}
}

// The outcome of a commit, by the answer of COMMIT and by what the server
// says then of the transaction, when kortopi asks it (ADR-0069).
func TestCommitOutcome(t *testing.T) {
	cause := io.ErrUnexpectedEOF
	timeout := &pgconn.PgError{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "08P01", Message: "query timeout"}
	unknown := "commit the apply: the commit got no answer from the database, so it is not known whether the changes were made: " + testAdvice
	tests := []struct {
		name string
		err  error
		// status is what the server says of the transaction, when the
		// session asks.
		status  string
		ask     bool
		unknown bool
		want    string
	}{
		{name: "committed"},
		{
			name: "rejected by a deferred foreign key",
			err:  &pgconn.PgError{Routine: serverRoutine, Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "23503", Message: "m"}, status: "aborted", ask: true,
			want: "commit: m: a deferred foreign key failed at the commit",
		},
		{
			name: "rejected by a serialization failure",
			err:  &pgconn.PgError{Routine: serverRoutine, Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "40001", Message: "m"}, status: "aborted", ask: true,
			want: "commit: m: another transaction changed the rows",
		},
		{
			name: "an error message of a commit that the server made", err: timeout, status: "committed", ask: true,
		},
		{
			name: "an error message of a commit that is in progress", err: timeout, status: "in progress", ask: true, unknown: true,
			want: unknown + " (cause: ERROR: query timeout (SQLSTATE 08P01), which did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler, and then the server said that the transaction was still in progress)",
		},
		{
			name: "an error message of a transaction that the server no longer knows", err: timeout, ask: true, unknown: true,
			want: unknown + " (cause: ERROR: query timeout (SQLSTATE 08P01), which did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler, and then the server no longer knew what became of the transaction)",
		},
		{
			name: "rolled back by PostgreSQL",
			err:  pgx.ErrTxCommitRollback,
			want: "commit the apply: PostgreSQL rolled the transaction back, so nothing was changed",
		},
		{
			name: "a transaction that had failed",
			err:  &pgconn.PgError{Routine: serverRoutine, Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "25P02", Message: "current transaction is aborted"},
			want: "commit the apply: PostgreSQL rolled the transaction back, so nothing was changed",
		},
		{
			// The SQLSTATE of an error message that did not come from
			// PostgreSQL tells nothing of the transaction (ADR-0070,
			// ADR-0071).
			name: "an error message of something between with the SQLSTATE of a transaction that had failed",
			err:  &pgconn.PgError{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "25P02", Message: "current transaction is aborted"}, status: "in progress", ask: true, unknown: true,
			want: unknown + " (cause: ERROR: current transaction is aborted (SQLSTATE 25P02), which did not come from PostgreSQL but from something between kortopi and the server, " +
				"such as a connection pooler, and then the server said that the transaction was still in progress)",
		},
		{
			name:    "connection broken",
			err:     cause,
			unknown: true,
			want:    unknown + " (cause: unexpected EOF)",
		},
		{
			name:    "session ended by the server",
			err:     &pgconn.PgError{Routine: serverRoutine, Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "57P01", Message: "terminating connection"},
			unknown: true,
			want:    unknown + " (cause: FATAL: terminating connection (SQLSTATE 57P01))",
		},
		{
			// The severity is FATAL without the field that PostgreSQL never
			// translates, as a pooler sends it before it closes the
			// connection: the session asks nothing (ADR-0072).
			name:    "session ended by something between",
			err:     &pgconn.PgError{Severity: "FATAL", Code: "08P01", Message: "query timeout"},
			unknown: true,
			want: unknown + " (cause: FATAL: query timeout (SQLSTATE 08P01), which did not come from PostgreSQL but from something between kortopi and the server, " +
				"such as a connection pooler)",
		},
		{name: "timeout", err: context.DeadlineExceeded, unknown: true, want: unknown + " (cause: context deadline exceeded)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := commitSession(t, tt.err, tt.status, tt.ask)
			s.statusWait = 50 * time.Millisecond
			var notes strings.Builder
			s.notes = &serverNotes{w: &notes}
			err := s.Commit(t.Context())
			if tt.want == "" {
				if err != nil || !s.committed {
					t.Fatalf("Commit = %v, committed %v", err, s.committed)
				}
				want := ""
				if tt.err != nil {
					want = "note: the commit was made, although its answer was an error that did not come from the commit of PostgreSQL, " +
						"such as one of a connection pooler between kortopi and the server: ERROR: query timeout (SQLSTATE 08P01): " +
						"the server confirms that the transaction committed\n"
				}
				if notes.String() != want {
					t.Errorf("notes:\n%s\nwant:\n%s", notes.String(), want)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Commit = %v, want %q in it", err, tt.want)
			}
			if got := errors.Is(err, apply.ErrUnknownOutcome); got != tt.unknown {
				t.Errorf("errors.Is(%v, ErrUnknownOutcome) = %v, want %v", err, got, tt.unknown)
			}
			if !errors.Is(err, tt.err) {
				t.Errorf("Commit = %v, which does not keep the cause %v", err, tt.err)
			}
			if s.committed {
				t.Error("a failed Commit marked the session committed")
			}
			if notes.Len() > 0 {
				t.Errorf("a failed Commit wrote notes:\n%s", notes.String())
			}
		})
	}
}

// The server tells what became of the transaction of a commit only when it
// is the run of the server that ran the transaction, and not in recovery: a
// restart after a crash keeps the start of the postmaster, and changes the
// time of the reset of the statistics, which a NULL matches only as a NULL
// (ADR-0069).
func TestCommitIdentityJudge(t *testing.T) {
	t.Parallel()
	committed := pgtype.Text{String: "committed", Valid: true}
	restarted := testStart
	restarted.postmaster = restarted.postmaster.Add(time.Minute)
	crashed := testStart
	crashed.reset.Time = crashed.reset.Time.Add(time.Minute)
	neverReset := testStart
	neverReset.reset = pgtype.Timestamptz{}
	for _, tt := range []struct {
		name   string
		id     serverStart
		answer askedStatus
		want   commitStatus
	}{
		{name: "the same run", id: testStart, answer: askedStatus{status: committed, server: testStart}, want: commitStatus{committed: true}},
		{
			name: "the same run, aborted", id: testStart,
			answer: askedStatus{status: pgtype.Text{String: "aborted", Valid: true}, server: testStart}, want: commitStatus{aborted: true},
		},
		{
			name: "the same time of the reset in another zone", id: testStart,
			answer: askedStatus{status: committed, server: serverStart{
				postmaster: testStart.postmaster.In(time.FixedZone("JST", 9*3600)),
				reset:      pgtype.Timestamptz{Time: testStart.reset.Time.In(time.FixedZone("JST", 9*3600)), Valid: true},
			}},
			want: commitStatus{committed: true},
		},
		{name: "no reset on either", id: neverReset, answer: askedStatus{status: committed, server: neverReset}, want: commitStatus{committed: true}},
		{
			name: "in recovery", id: testStart, answer: askedStatus{status: committed, recovery: true, server: testStart},
			want: commitStatus{found: "and then the server that answered the question of what became of the transaction was in recovery, as a standby is"},
		},
		{name: "another start", id: testStart, answer: askedStatus{status: committed, server: restarted}, want: commitStatus{found: anotherRun}},
		{name: "a restart after a crash", id: testStart, answer: askedStatus{status: committed, server: crashed}, want: commitStatus{found: anotherRun}},
		{name: "a reset where there was none", id: neverReset, answer: askedStatus{status: committed, server: testStart}, want: commitStatus{found: anotherRun}},
		{name: "no reset where there was one", id: testStart, answer: askedStatus{status: committed, server: neverReset}, want: commitStatus{found: anotherRun}},
		{
			name: "in progress", id: testStart, answer: askedStatus{status: pgtype.Text{String: "in progress", Valid: true}, server: testStart},
			want: commitStatus{pending: true, found: "and then the server said that the transaction was still in progress"},
		},
		{
			name: "too old", id: testStart, answer: askedStatus{server: testStart},
			want: commitStatus{found: "and then the server no longer knew what became of the transaction"},
		},
	} {
		if got := (commitIdentity{xid: "1234", pid: 567, server: tt.id}).judge(tt.answer); got != tt.want {
			t.Errorf("%s: judge = %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

// anotherRun is what the question finds when the server that answers is not
// the run of the server that ran the transaction.
const anotherRun = "and then the server that answered the question of what became of the transaction was not the run of the server " +
	"that ran it, as after a restart or behind a connection pooler that reaches another server"

// The session asks what became of a commit only after an error message that
// may not come from PostgreSQL, with the ID of the transaction, and asks
// again while the transaction is in progress, until it ends or the wait
// ends; a question that fails leaves the outcome not known (ADR-0069).
func TestAskCommit(t *testing.T) {
	timeout := &pgconn.PgError{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "08P01", Message: "query timeout"}
	for _, tt := range []struct {
		name string
		id   commitIdentity
		err  error
		// answers are the statuses that the server gives, one for each
		// question, the last one again for the questions after.
		answers []string
		failed  error
		want    commitStatus
		asked   int
	}{
		{name: "no ID of the transaction", id: commitIdentity{pid: 567}, err: timeout},
		{name: "no run of the server", id: commitIdentity{xid: "1234", pid: 567}, err: timeout},
		{name: "FATAL", id: testIdentity, err: &pgconn.PgError{Routine: serverRoutine, Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "57P01"}},
		{name: "PANIC", id: testIdentity, err: &pgconn.PgError{Routine: serverRoutine, Severity: "PANIC", SeverityUnlocalized: "PANIC", Code: "XX000"}},
		{name: "a transaction that had failed", id: testIdentity, err: &pgconn.PgError{Routine: serverRoutine, Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: inFailedTransaction}},
		{name: "a broken connection", id: testIdentity, err: io.ErrUnexpectedEOF},
		{name: "committed at once", id: testIdentity, err: timeout, answers: []string{"committed"}, want: commitStatus{committed: true}, asked: 1},
		{
			name: "aborted after a while", id: testIdentity, err: timeout, answers: []string{"in progress", "in progress", "aborted"},
			want: commitStatus{aborted: true}, asked: 3,
		},
		{
			name: "the question fails", id: testIdentity, err: timeout, failed: errors.New("conn closed"),
			want:  commitStatus{found: "and then the question of what became of the transaction failed: conn closed"},
			asked: 1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			asked := 0
			s := &Session{statusHook: func(_ context.Context, xid string) (askedStatus, error) {
				asked++
				if xid != tt.id.xid {
					t.Errorf("the session asked of transaction %q, want %q", xid, tt.id.xid)
				}
				if tt.failed != nil {
					return askedStatus{}, tt.failed
				}
				status := tt.answers[min(asked, len(tt.answers))-1]
				return askedStatus{status: pgtype.Text{String: status, Valid: true}, server: testStart}, nil
			}}
			if got := s.askCommit(t.Context(), tt.id, tt.err); got != tt.want || asked != tt.asked {
				t.Errorf("askCommit = %+v after %d questions, want %+v after %d", got, asked, tt.want, tt.asked)
			}
		})
	}

	// A transaction that stays in progress leaves the outcome not known once
	// the wait has ended.
	asked := 0
	s := &Session{statusWait: 250 * time.Millisecond, statusHook: func(context.Context, string) (askedStatus, error) {
		asked++
		return askedStatus{status: pgtype.Text{String: "in progress", Valid: true}, server: testStart}, nil
	}}
	start := time.Now()
	got := s.askCommit(t.Context(), testIdentity, timeout)
	want := commitStatus{pending: true, found: "and then the server said that the transaction was still in progress"}
	if got != want || asked < 2 || time.Since(start) > 2*time.Second {
		t.Errorf("askCommit of a transaction in progress = %+v after %d questions in %v, want %+v after several questions within the wait",
			got, asked, time.Since(start), want)
	}

	// A question that fails after the server said that the transaction was
	// in progress, as when the wait ends during it, leaves that answer.
	asked = 0
	s = &Session{statusHook: func(context.Context, string) (askedStatus, error) {
		asked++
		if asked > 1 {
			return askedStatus{}, context.DeadlineExceeded
		}
		return askedStatus{status: pgtype.Text{String: "in progress", Valid: true}, server: testStart}, nil
	}}
	if got := s.askCommit(t.Context(), testIdentity, timeout); got != want || asked != 2 {
		t.Errorf("askCommit whose second question fails = %+v after %d questions, want %+v after 2", got, asked, want)
	}
}

// What the session found says why the question of what became of a commit
// ended without an answer that tells: the second interrupt gave up the wait,
// or the server did not answer within the bound; an answer that the
// transaction was in progress stands (ADR-0069).
func TestAskCommitEnded(t *testing.T) {
	timeout := &pgconn.PgError{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "08P01", Message: "query timeout"}
	inProgress := askedStatus{status: pgtype.Text{String: "in progress", Valid: true}, server: testStart}
	gaveUp := "and then, as the session asked the server what became of the transaction, a second interrupt gave up the wait for the answer"
	stillGaveUp := "and then the server said that the transaction was still in progress, until a second interrupt gave up the wait for the answer"
	for _, tt := range []struct {
		name string
		// wait, when it is not 0, is the bound of the question, 1s otherwise.
		wait time.Duration
		// answer answers question n, from 1, of session s.
		answer func(ctx context.Context, s *Session, n int) (askedStatus, error)
		want   commitStatus
		asked  int
	}{
		{
			name: "the second interrupt during the first question",
			answer: func(_ context.Context, s *Session, _ int) (askedStatus, error) {
				s.interrupt.gaveUp = true
				return askedStatus{}, os.ErrDeadlineExceeded
			},
			want: commitStatus{found: gaveUp}, asked: 1,
		},
		{
			name: "the second interrupt during a question after an answer in progress",
			answer: func(_ context.Context, s *Session, n int) (askedStatus, error) {
				if n == 1 {
					return inProgress, nil
				}
				s.interrupt.gaveUp = true
				return askedStatus{}, os.ErrDeadlineExceeded
			},
			want: commitStatus{pending: true, found: stillGaveUp}, asked: 2,
		},
		{
			name: "the second interrupt between two questions",
			answer: func(_ context.Context, s *Session, _ int) (askedStatus, error) {
				s.interrupt.gaveUp = true
				return inProgress, nil
			},
			want: commitStatus{pending: true, found: stillGaveUp}, asked: 1,
		},
		{
			name: "no answer within the bound",
			wait: 100 * time.Millisecond,
			answer: func(ctx context.Context, _ *Session, _ int) (askedStatus, error) {
				<-ctx.Done()
				return askedStatus{}, ctx.Err()
			},
			want:  commitStatus{found: "and then the server did not answer the question of what became of the transaction within 100ms"},
			asked: 1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			asked := 0
			s := &Session{statusWait: time.Second}
			if tt.wait != 0 {
				s.statusWait = tt.wait
			}
			s.statusHook = func(ctx context.Context, _ string) (askedStatus, error) {
				asked++
				return tt.answer(ctx, s, asked)
			}
			start := time.Now()
			if got := s.askCommit(t.Context(), testIdentity, timeout); got != tt.want || asked != tt.asked || time.Since(start) > 2*time.Second {
				t.Errorf("askCommit = %+v after %d questions in %v, want %+v after %d", got, asked, time.Since(start), tt.want, tt.asked)
			}
		})
	}
}

// pidUnless is the condition of the advice that names the session alone.
const pidUnless = ", unless the server has restarted or failed over since: the pid can then name another session, and only a plan tells"

// The advice of a commit whose outcome is not known names the session and
// the transaction that the session read, and leaves out what it could not.
// The names hold only until the server restarts or fails over, and the
// advice says so (ADR-0069).
func TestIdentityAdvice(t *testing.T) {
	t.Parallel()
	xact := "SELECT pg_xact_status('1234') on that server tells what became of its transaction: committed, aborted, or in progress"
	for _, tt := range []struct {
		pid  int32
		xid  string
		want string
	}{
		{567, "1234", ": the session is pid 567 in pg_stat_activity, and " + xact + testUnless},
		{567, "", ": the session is pid 567 in pg_stat_activity" + pidUnless},
		{0, "1234", ": " + xact + ", unless the server has restarted or failed over since: the ID can then name another transaction, and only a plan tells"},
		{0, "", ""},
	} {
		if got := identityAdvice(tt.pid, tt.xid); got != tt.want {
			t.Errorf("identityAdvice(%d, %q) = %q, want %q", tt.pid, tt.xid, got, tt.want)
		}
	}
	// Without the identity, the session names its process as it began.
	s := &Session{pid: 890}
	if got, want := s.unknownAdvice(commitIdentity{}), apply.UnknownOutcomeAdvice+": the session is pid 890 in pg_stat_activity"+pidUnless; got != want {
		t.Errorf("unknownAdvice without the identity = %q, want %q", got, want)
	}
}

// NULL in a column of another table than the one that the statement writes,
// or that a deletion writes, comes from an action of a foreign key or from
// a trigger, never from a declared value: the advice names neither the
// declaration of the column nor its default.
func TestWriteFailureOfAWrittenNull(t *testing.T) {
	lt := &loadedTable{meta: testMeta()}
	other := &pgconn.PgError{Routine: serverRoutine, Code: notNullViolation, SchemaName: "s", TableName: "c", ColumnName: "p"}
	domain := &pgconn.PgError{Routine: serverRoutine, Code: notNullViolation, SchemaName: "s", DataTypeName: "note_text"}
	for _, tt := range []struct {
		err  *pgconn.PgError
		verb string
		want string
	}{
		{
			other, "delete from",
			`the deletion wrote NULL into column "p" of table s.c, which does not allow it, through an action of a foreign key that references a row to delete, ` +
				"ON DELETE SET NULL, or SET DEFAULT with a default that is NULL or missing, or through a trigger: " +
				"change or remove the rows that reference the rows to delete first, or keep the rows to delete in the declaration",
		},
		{
			domain, "delete from",
			`the deletion wrote NULL into a column of domain s.note_text, which does not allow it, through an action of a foreign key that references a row to delete, ` +
				"ON DELETE SET NULL, or SET DEFAULT with a default that is NULL or missing, or through a trigger: " +
				"change or remove the rows that reference the rows to delete first, or keep the rows to delete in the declaration",
		},
		{
			other, "update",
			`the update wrote NULL into column "p" of table s.c, which does not allow it, through an action of a foreign key that references a row to update, ` +
				"ON UPDATE SET NULL, or SET DEFAULT with a default that is NULL or missing, or through a trigger: " +
				"change or remove the rows that reference the rows to update first, or declare those rows with the values that they reference",
		},
		{
			other, "insert into",
			`the insert wrote NULL into column "p" of table s.c, which does not allow it, through a trigger: change the trigger`,
		},
	} {
		if got := lt.advice(tt.err, tt.verb, writeFacts{known: true}); got != tt.want {
			t.Errorf("advice of %s in %s =\n%s\nwant\n%s", tt.err.ColumnName+tt.err.DataTypeName, tt.verb, got, tt.want)
		}
	}
}

// NULL in a column of the table itself names each cause that is left: a
// trigger of the statement, always; in an insert, the default of a column
// that neither the declaration nor on_insert names; in an update, the
// actions ON UPDATE SET NULL and SET DEFAULT of the foreign keys of the
// table to itself that the read after the failure found, or any such key
// when the read failed; and the expression of a generated column. A column
// without a default that nothing names, which a plan stops on, keeps the
// advice to give it a value.
func TestOwnNullAdvice(t *testing.T) {
	op := equality{kind: compareOperator, schema: "pg_catalog", op: "="}
	meta := &tableMeta{
		name: declaration.TableName{Schema: "app", Name: "rooms"},
		columns: []columnMeta{
			{name: "id", notNull: true}, {name: "label", notNull: true}, {name: "note", notNull: true, hasDefault: true},
			{name: "made", notNull: true}, {name: "g", notNull: true, generated: true, hasDefault: true}, {name: "floor", notNull: true},
		},
		partitions: []declaration.TableName{{Schema: "app", Name: "rooms_1"}},
	}
	lt := &loadedTable{
		meta: meta, settingsFile: "data/kortopi.toml",
		c: &comparison{key: []column{{name: "id", eq: op}}, compare: []column{{name: "label", eq: op}}, onInsert: []insertColumn{{name: "floor", literal: "'1'"}}},
	}
	null := func(table, column string) *pgconn.PgError {
		return &pgconn.PgError{Routine: serverRoutine, Code: notNullViolation, SchemaName: "app", TableName: table, ColumnName: column}
	}
	const (
		find        = "find the trigger among those that the plan names, and change it"
		referencing = "change or remove the rows that reference the rows to update first, or declare those rows with the values that they reference; if it stops again, " + find
	)
	selfKeys := writeFacts{known: true, selfKeys: []string{"rooms_parent_fkey", "rooms_twin_fkey"}, selfActions: []string{"n", "d"}}
	for _, tt := range []struct {
		name  string
		err   *pgconn.PgError
		verb  string
		facts writeFacts
		want  string
	}{
		{
			"a declared column in an insert", null("rooms", "label"), "insert into", writeFacts{},
			`the insert wrote NULL into column "label" of table app.rooms, which does not allow it, through a trigger of the insert, ` +
				"since each row to insert gives the column a value: " + find,
		},
		{
			"a column of on_insert in a partition", null("rooms_1", "floor"), "insert into", writeFacts{},
			`the insert wrote NULL into column "floor" of table app.rooms, which does not allow it, through a trigger of the insert, ` +
				"since each row to insert gives the column a value: " + find,
		},
		{
			"an undeclared column with a default", null("rooms", "note"), "insert into", writeFacts{},
			`the insert wrote NULL into column "note" of table app.rooms, which does not allow it, through the default of the column or of its domain, ` +
				"since neither the declaration nor on_insert names the column, or through a trigger of the insert: " +
				`declare the column, give it a value in on_insert of [tables."app.rooms"] in data/kortopi.toml, or give it a default that is not NULL in the schema; ` +
				"if it stops again, " + find,
		},
		{
			"an undeclared column without a default", null("rooms", "made"), "insert into", writeFacts{},
			`column "made" gets no value: declare the column, or give it a default`,
		},
		{
			"a generated column", null("rooms", "g"), "update", writeFacts{known: true},
			`the update wrote NULL into column "g" of table app.rooms, which does not allow it, through the expression of the generated column, ` +
				"from the other values of the row: change the declared values that the expression reads, or the expression; " +
				"if it stops again, find what writes those values, such as a trigger that the plan names, and change it",
		},
		{
			"foreign keys of the table to itself", null("rooms", "label"), "update", selfKeys,
			`the update wrote NULL into column "label" of table app.rooms, which does not allow it, through ` +
				`ON UPDATE SET NULL of foreign key "rooms_parent_fkey" of the table to itself, or ` +
				`ON UPDATE SET DEFAULT of foreign key "rooms_twin_fkey" of the table to itself, with a default that is NULL or missing, ` +
				"in a row that references a row to update, or through a trigger of the update: " + referencing,
		},
		{
			"no foreign key of the table to itself", null("rooms", "note"), "update", writeFacts{known: true},
			`the update wrote NULL into column "note" of table app.rooms, which does not allow it, through a trigger of the update, ` +
				"since the update writes no NULL itself, and no foreign key of the table to itself sets the column ON UPDATE: " + find,
		},
		{
			"a read that failed", null("rooms", "label"), "update", writeFacts{},
			`the update wrote NULL into column "label" of table app.rooms, which does not allow it, through an action of a foreign key of the table to itself ` +
				"that references a row to update, ON UPDATE SET NULL, or SET DEFAULT with a default that is NULL or missing, or through a trigger of the update: " + referencing,
		},
	} {
		if got := lt.advice(tt.err, tt.verb, tt.facts); got != tt.want {
			t.Errorf("%s:\n%s\nwant\n%s", tt.name, got, tt.want)
		}
	}
}

// When the read of the referenced table after a write that a foreign key
// refused cannot tell whether another session changed that table, as after
// an interrupt, the write keeps its error and its advice, and the advice
// names that change as a cause that kortopi could not rule out, with its way
// out. A key that the snapshot shows NOT ENFORCED gives its own error, which
// names the change of the table only when the read found one (ADR-0064).
func TestReferencedChangeNotKnown(t *testing.T) {
	t.Parallel()
	key := constraintKey{schema: "m", table: "city", name: "city_country_fkey"}
	country := declaration.TableName{Schema: "m", Name: "country"}
	refused := func() *writeError {
		pgErr := &pgconn.PgError{Routine: serverRoutine,
			Code: foreignKeyViolation, SchemaName: "m", TableName: "city", ConstraintName: "city_country_fkey",
			Message: `insert or update on table "city" violates foreign key constraint "city_country_fkey"`,
			Detail:  `Key (country)=(FR) is not present in table "country".`,
		}
		return &writeError{statement: "insert into table m.city", err: pgErr, advice: adviceFor(pgErr, "insert into", declaration.TableName{Schema: "m", Name: "city"}), refers: true}
	}
	// The read does not run once the context has ended.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	write := `insert into table m.city: insert or update on table "city" violates foreign key constraint "city_country_fkey" ` +
		`(detail: Key (country)=(FR) is not present in table "country".) (constraint: city_country_fkey)`
	for _, tt := range []struct {
		name        string
		notEnforced bool
		want        string
	}{
		{
			name: "an enforced key",
			want: write + ": a row refers to a row that does not exist: declare the referenced row too, or correct the reference; " +
				"or another session rewrote, truncated, or replaced table m.country, which the key references, or changed its partitions, after the apply began, " +
				"so the check of the key may not have seen its rows, which kortopi could not rule out, as it could not read the table after the failure: " +
				"if so, run the apply again, and make schema changes before a run of kortopi, not during one",
		},
		{
			name: "a key NOT ENFORCED in the snapshot", notEnforced: true,
			want: `another session made foreign key "city_country_fkey" of table m.city, which references table m.country, enforced after the apply began, ` +
				"or replaced it with a key of the same name that PostgreSQL enforces, and the apply planned its writes without the key, " +
				"which its snapshot shows NOT ENFORCED: run the apply again, and make schema changes before a run of kortopi, not during one: " + write,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := &Session{references: map[constraintKey]readTable{key: {oid: 1, name: country, notEnforced: tt.notEnforced}}}
			we := refused()
			err := s.referencedChange(ctx, we, true)
			if err == nil || err.Error() != tt.want {
				t.Errorf("error:\n%v\nwant:\n%s", err, tt.want)
			}
			var got *writeError
			if !errors.As(err, &got) || got != we {
				t.Error("the error of the write is lost")
			}
		})
	}
}

// warnedTx is a transaction whose Commit gets the warning notice from the
// server, and then returns err.
type warnedTx struct {
	pgx.Tx
	notes  *serverNotes
	notice *pgconn.Notice
	err    error
}

func (tx warnedTx) Commit(context.Context) error {
	tx.notes.receive(nil, tx.notice)
	return tx.err
}

// After a warning that the wait of the commit for a synchronous standby
// ended, which PostgreSQL sends only after it made the commit, an error of
// the commit is one whose outcome is not known, unless the server confirms
// the commit: also an error message that a connection pooler between kortopi
// and the server sends, or one that the server says aborted, which
// contradicts the warning. The error says what the error of such a commit
// says, that it is not known whether the changes were made, and how to
// learn it, by the session and the transaction (ADR-0056, ADR-0069).
func TestCommitErrorAfterAStandbyWarning(t *testing.T) {
	want := "commit the apply: the commit got no answer from the database, so it is not known whether the changes were made, " +
		"although the server warned during the commit that the transaction had committed on it, as it does when its wait for a synchronous standby ends early: " +
		"run kortopi plan to see whether the changes are on that server once the session of the apply has ended its commit there, as a plan does not see the changes before: " +
		"the session is pid 567 in pg_stat_activity, and SELECT pg_xact_status('1234') on that server tells what became of its transaction: committed, aborted, or in progress" +
		testUnless + "; " +
		"and check the standbys that synchronous_standby_names names, " +
		"as pg_stat_replication on that server shows them, since a plan does not show what a standby holds (cause: "
	note := "note: the server warned: canceling the wait for synchronous replication and terminating connection due to administrator command " +
		"(detail: The transaction has already committed locally, but might not have been replicated to the standby.)\n"
	timeout := &pgconn.PgError{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "08P01", Message: "query timeout"}
	for _, tt := range []struct {
		err    error
		status string
		cause  string
	}{
		{err: errors.New("conn closed"), cause: "conn closed"},
		{err: timeout, status: "in progress", cause: "ERROR: query timeout (SQLSTATE 08P01), which did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler, and then the server said that the transaction was still in progress"},
		{err: timeout, status: "aborted", cause: "ERROR: query timeout (SQLSTATE 08P01), which did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler"},
		{err: pgx.ErrTxCommitRollback, cause: pgx.ErrTxCommitRollback.Error()},
	} {
		s := commitSession(t, nil, tt.status, tt.status != "")
		var notes strings.Builder
		s.notes = &serverNotes{w: &notes}
		s.tx = warnedTx{notes: s.notes, notice: standbyTerminated, err: tt.err}
		s.statusWait = 50 * time.Millisecond
		err := s.Commit(t.Context())
		if err == nil || err.Error() != want+tt.cause+")" || !errors.Is(err, apply.ErrUnknownOutcome) || !errors.Is(err, tt.err) {
			t.Errorf("Commit with %v after the warning =\n%v\nwant\n%s%s)", tt.err, err, want, tt.cause)
		}
		if notes.String() != note {
			t.Errorf("notes after %v:\n%s\nwant\n%s", tt.err, notes.String(), note)
		}
	}
	if !strings.HasPrefix(want, "commit the apply: "+apply.UnknownOutcome+",") {
		t.Errorf("the error after the warning does not say what apply.ErrUnknownOutcome says: %q", apply.UnknownOutcome)
	}

	// The server confirms the commit: the warning is a note of the commit,
	// and so is the error message that answered it.
	s := commitSession(t, nil, "committed", true)
	var notes strings.Builder
	s.notes = &serverNotes{w: &notes}
	s.tx = warnedTx{notes: s.notes, notice: standbyCancelled, err: timeout}
	if err := s.Commit(t.Context()); err != nil || !s.committed {
		t.Errorf("Commit with an error message that the server confirms = %v, committed %v, want the commit made", err, s.committed)
	}
	wantNotes := "note: the commit was made, and the server warned during it: canceling wait for synchronous replication due to user request " +
		"(detail: The transaction has already committed locally, but might not have been replicated to the standby.): " +
		"the changes may not be on a synchronous standby yet: " +
		"check the standbys that synchronous_standby_names names, as pg_stat_replication shows them, before you rely on the changes there\n" +
		"note: the commit was made, although its answer was an error that did not come from the commit of PostgreSQL, " +
		"such as one of a connection pooler between kortopi and the server: ERROR: query timeout (SQLSTATE 08P01): " +
		"the server confirms that the transaction committed\n"
	if notes.String() != wantNotes {
		t.Errorf("notes of the confirmed commit:\n%s\nwant\n%s", notes.String(), wantNotes)
	}
}

// A commit goes on with what PrepareCommit could read of its identity: without
// it, its error of an outcome not known names the process of the session as
// it began; without the run of the server, it names the session and the
// transaction, and the session does not ask what became of the transaction,
// as it could not believe the answer (ADR-0069).
func TestCommitWithoutTheIdentity(t *testing.T) {
	timeout := &pgconn.PgError{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "08P01", Message: "query timeout"}
	s := commitSession(t, timeout, "", false)
	s.pid = 890
	s.commitID = commitIdentity{}
	err := s.Commit(t.Context())
	want := "commit the apply: the commit got no answer from the database, so it is not known whether the changes were made: " +
		apply.UnknownOutcomeAdvice + ": the session is pid 890 in pg_stat_activity" + pidUnless + " (cause: ERROR: query timeout (SQLSTATE 08P01), which did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler)"
	if err == nil || err.Error() != want {
		t.Errorf("Commit without the identity = %v, want %s", err, want)
	}

	s = commitSession(t, timeout, "", false)
	s.commitID = commitIdentity{xid: testIdentity.xid, pid: testIdentity.pid}
	err = s.Commit(t.Context())
	want = "commit the apply: the commit got no answer from the database, so it is not known whether the changes were made: " +
		testAdvice + " (cause: ERROR: query timeout (SQLSTATE 08P01), which did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler)"
	if err == nil || err.Error() != want || !errors.Is(err, apply.ErrUnknownOutcome) {
		t.Errorf("Commit without the run of the server = %v, want %s", err, want)
	}
}

// PrepareCommit reads the identity of the commit for Commit, and its error,
// as of a connection that broke or of an interrupt, is that of a step before
// the commit: nothing starts the commit, which the apply does not call then
// (ADR-0069).
func TestPrepareCommit(t *testing.T) {
	s := &Session{apply: true, guard: &guard{}, identityHook: func(context.Context) (commitIdentity, error) { return testIdentity, nil }}
	ctx := dialect.WithCommitStarting(t.Context(), func(string) { t.Error("the commit started in PrepareCommit") })
	if err := s.PrepareCommit(ctx); err != nil || s.commitID != testIdentity || s.commitSent {
		t.Errorf("PrepareCommit = %v, identity %+v, sent %v, want the identity %+v and nothing sent", err, s.commitID, s.commitSent, testIdentity)
	}

	broken := errors.New("commit the apply: read the ID of the transaction before the commit: conn closed")
	s = &Session{apply: true, guard: &guard{}, identityHook: func(context.Context) (commitIdentity, error) { return commitIdentity{}, broken }}
	if err := s.PrepareCommit(ctx); !errors.Is(err, broken) || errors.Is(err, apply.ErrUnknownOutcome) || s.commitSent || s.guard.committing.Load() {
		t.Errorf("PrepareCommit whose read failed = %v, sent %v, committing %v, want the error of the read, and no commit started",
			err, s.commitSent, s.guard.committing.Load())
	}
	if err := (&Session{}).PrepareCommit(ctx); !errors.Is(err, errNotApply) {
		t.Errorf("PrepareCommit of a session of a plan = %v, want %v", err, errNotApply)
	}
}

// The read before the commit takes the SQLSTATE 25P02 for a transaction that
// had failed before only from PostgreSQL: from something between kortopi and
// the server, it is an error message that the savepoint of the read
// contained, after which the transaction can still commit (ADR-0069,
// ADR-0070).
func TestReadBeforeTheCommitAfter25P02(t *testing.T) {
	for _, tt := range []struct {
		name    string
		routine string
		want    func(error) bool
	}{
		{"from PostgreSQL", serverRoutine, func(err error) bool { return errors.Is(err, errFailedTransaction) }},
		{"from something between", "", func(err error) bool { return errors.As(err, new(*refusedReadError)) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			failed := &pgproto3.ErrorResponse{
				Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: inFailedTransaction,
				Message: "current transaction is aborted, commands ignored until end of transaction block", Routine: tt.routine,
			}
			// The server refuses the read, a statement of the extended
			// protocol, with the error message, and answers the savepoint and
			// the rollback to it.
			before := endAt(func(pgproto3.FrontendMessage) bool { return false }, nil)
			s := fakeSession(t, startFake(t, func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
				switch m.(type) {
				case *pgproto3.Parse:
					be.Send(failed)
				case *pgproto3.Sync:
					be.Send(&pgproto3.ReadyForQuery{TxStatus: 'E'})
					_ = be.Flush()
				default:
					return before(be, m)
				}
				return true
			}))
			var one int
			if err := s.readInSavepoint(t.Context(), "SELECT 1", &one); !tt.want(err) {
				t.Errorf("readInSavepoint after 25P02 %s = %v (%T)", tt.name, err, err)
			}
		})
	}
}

// The session hands the advice of a commit whose outcome is not known to
// the command right before it sends the commit, so that the report of a
// crash names the session and the transaction (ADR-0068, ADR-0069).
func TestCommitStartingAdvice(t *testing.T) {
	s := commitSession(t, nil, "", false)
	var advice string
	if err := s.Commit(dialect.WithCommitStarting(t.Context(), func(a string) { advice = a })); err != nil {
		t.Fatal(err)
	}
	if advice != testAdvice {
		t.Errorf("CommitStarting got %q, want %q", advice, testAdvice)
	}
}
