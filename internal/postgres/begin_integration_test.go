//go:build integration

package postgres

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// simple runs sql, one or more statements, in a simple query on conn, and
// returns the first column of the first row of the result of each statement
// that returned rows.
func simple(ctx context.Context, conn *pgconn.PgConn, sql string) ([]string, error) {
	results, err := conn.Exec(ctx, sql).ReadAll()
	var values []string
	for _, r := range results {
		if len(r.Rows) > 0 {
			values = append(values, string(r.Rows[0][0]))
		}
	}
	return values, err
}

// The experiment on which the read of the settings of an apply rests
// (ADR-0074): SHOW, in the message that begins a transaction, takes no
// snapshot. A row that another session commits after the SHOW is visible to
// the first query of a REPEATABLE READ transaction, and SET TRANSACTION can
// still set the isolation level after it, so the first query of the
// transaction takes the snapshot, as with BEGIN alone. A SELECT in its place
// takes the snapshot: it hides the row, and SET TRANSACTION fails after it.
func TestShowTakesNoSnapshot(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, "CREATE TABLE public.marks (n int)")
			ctx := t.Context()
			conn, err := pgconn.ConnectConfig(ctx, &db.Config.Config)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close(context.Background()) }()
			count := func() string {
				got, err := simple(ctx, conn, "SELECT count(*) FROM public.marks")
				if err != nil {
					t.Fatal(err)
				}
				return got[0]
			}
			for _, tt := range []struct {
				name, read string
				// sees is the count of rows that the first query of the
				// transaction sees after the commit of one more by another
				// session.
				sees string
			}{
				{name: "SHOW", read: "SHOW search_path; SHOW TimeZone", sees: "1"},
				{name: "a SELECT", read: "SELECT pg_catalog.current_setting('search_path')", sees: "0"},
			} {
				db.Exec(t, "TRUNCATE public.marks")
				if _, err := simple(ctx, conn, "BEGIN ISOLATION LEVEL REPEATABLE READ; "+tt.read); err != nil {
					t.Fatal(err)
				}
				db.Exec(t, "INSERT INTO public.marks VALUES (1)")
				if got := count(); got != tt.sees {
					t.Errorf("after %s, the first query of the transaction saw %s rows of another session, want %s", tt.name, got, tt.sees)
				}
				// The snapshot holds: what commits later stays hidden.
				db.Exec(t, "INSERT INTO public.marks VALUES (2)")
				if got := count(); got != tt.sees {
					t.Errorf("after %s, the second query of the transaction saw %s rows, want %s, those of its snapshot", tt.name, got, tt.sees)
				}
				if _, err := simple(ctx, conn, "ROLLBACK"); err != nil {
					t.Fatal(err)
				}
			}

			got, err := simple(ctx, conn, "BEGIN; SHOW search_path; SET TRANSACTION ISOLATION LEVEL REPEATABLE READ; SHOW transaction_isolation")
			if err != nil || len(got) != 2 || got[1] != "repeatable read" {
				t.Errorf("SET TRANSACTION after SHOW = %v, %v, want the isolation level repeatable read", got, err)
			}
			if _, err := simple(ctx, conn, "ROLLBACK"); err != nil {
				t.Fatal(err)
			}
			_, err = simple(ctx, conn, "BEGIN; SELECT 1; SET TRANSACTION ISOLATION LEVEL REPEATABLE READ")
			if pgErr := (*pgconn.PgError)(nil); !errors.As(err, &pgErr) || pgErr.Code != "25001" {
				t.Errorf("SET TRANSACTION after a SELECT = %v, want the error that a query ran before it (25001)", err)
			}
			if _, err := simple(ctx, conn, "ROLLBACK"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The experiment on which the check of the status after each message of a
// begin rests (ADR-0074): the second message of the begin of an apply, on
// a server connection that has no transaction, and BEGIN in a transaction,
// fail with no error. SET TRANSACTION alone warns, and with SET LOCAL after
// it in the message, nothing warns: the two run in the transaction of the
// message alone. Only the status at the end of the answer tells that the
// server connection that answered the second message did not run the
// first.
func TestBeginOutOfPlaceFailsWithNoError(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			ctx := t.Context()
			cfg := db.Config.Config.Copy()
			var codes []string
			cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { codes = append(codes, n.SeverityUnlocalized+" "+n.Code) }
			conn, err := pgconn.ConnectConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close(context.Background()) }()
			for _, tt := range []struct {
				name, sql string
				status    byte
				codes     []string
			}{
				{name: "SET TRANSACTION without a transaction", sql: "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ", status: 'I', codes: []string{"WARNING 25P01"}},
				{
					name: "SET TRANSACTION and SET LOCAL without a transaction", sql: "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ; SET LOCAL lock_timeout = 2000",
					status: 'I',
				},
				{name: "BEGIN in a transaction", sql: "BEGIN; BEGIN; SHOW search_path", status: 'T', codes: []string{"WARNING 25001"}},
			} {
				codes = nil
				if _, err := simple(ctx, conn, tt.sql); err != nil {
					t.Errorf("%s = %v, want no error", tt.name, err)
				}
				if got := conn.TxStatus(); got != tt.status {
					t.Errorf("after %s, the status is %c, want %c", tt.name, got, tt.status)
				}
				if !slices.Equal(codes, tt.codes) {
					t.Errorf("%s warned %q, want %q", tt.name, codes, tt.codes)
				}
				if _, err := simple(ctx, conn, "ROLLBACK"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// beginTracer adds to the guard of the tests a step at the start of each
// statement that the driver sends: at, with the statement.
type beginTracer struct {
	tripGuard
	at func(sql string)
}

func (b beginTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	b.at(data.SQL)
	return b.tripGuard.TraceQueryStart(ctx, conn, data)
}

// The message that begins the transaction of an apply and reads the
// settings of its session takes no snapshot: a row that another session
// commits after it, as the driver sends the mode of the transaction, is
// visible to the apply, whose first query takes the snapshot, as it was
// before the read moved into the transaction (ADR-0026, ADR-0074). The
// transaction has the isolation level REPEATABLE READ and the lock_timeout
// of the flag, and holds the lock of kortopi.
func TestBeginOfAnApplyTakesNoSnapshot(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, "CREATE TABLE public.marks (n int)")
			cfg := db.Config.Copy()
			guard, ok := cfg.Tracer.(tripGuard)
			if !ok {
				t.Fatalf("the configuration of the database has the tracer %T, want the guard of the tests", cfg.Tracer)
			}
			var sent []string
			cfg.Tracer = beginTracer{tripGuard: guard, at: func(sql string) {
				if len(sent) == 0 {
					db.Exec(t, "INSERT INTO public.marks VALUES (1)")
				}
				sent = append(sent, sql)
			}}
			s, err := ConnectConfig(runContext(t), cfg, Options{Dir: t.TempDir(), Apply: true, LockTimeout: 2 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close(context.Background()) }()
			if want := "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ; SET LOCAL lock_timeout = 2000"; len(sent) == 0 || sent[0] != want {
				t.Errorf("the driver sent %q first, want %q", sent, want)
			}
			db.Exec(t, "INSERT INTO public.marks VALUES (2)")
			var rows int
			var isolation, lockTimeout string
			if err := s.tx.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM public.marks), pg_catalog.current_setting('transaction_isolation'),
				pg_catalog.current_setting('lock_timeout')`).Scan(&rows, &isolation, &lockTimeout); err != nil {
				t.Fatal(err)
			}
			if rows != 1 || isolation != "repeatable read" || lockTimeout != "2s" {
				t.Errorf("the transaction saw %d rows of another session, at the isolation level %q with the lock_timeout %q, "+
					"want the row that committed before its first query, repeatable read, and 2s", rows, isolation, lockTimeout)
			}
			held := db.Query(t, `SELECT count(*) FROM pg_catalog.pg_locks WHERE locktype = 'advisory' AND granted
				AND database = (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())`)
			if held[0][0] != "1" {
				t.Errorf("the database holds %s advisory locks, want the lock of kortopi", held[0][0])
			}
		})
	}
}

// The settings of the writes of an apply are read as the session has them
// before kortopi sets anything in its transaction, as a session that only
// connects shows them, and set back exactly: by the statement of each write
// (queueSettings), and by the commit (commitSQL). A list, as search_path,
// keeps its quotes, its commas within a name, and its empty name, and a
// value with a comma or a quote reads the same. Each setting that a session
// pins is known on every server that kortopi supports: SHOW of one that the
// server does not know would fail the start of the apply, as its pin would.
func TestSettingsOfTheSessionReadBack(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			pinned := pinnedForWrites()
			names := make([]string, len(pinned))
			for i, p := range pinned {
				names[i] = p[0]
			}
			show := "SHOW " + strings.Join(names, "; SHOW ")
			for _, tt := range []struct {
				name   string
				params map[string]string
			}{
				{name: "the settings of the server"},
				{name: "an empty search_path", params: map[string]string{"search_path": ""}},
				{name: "a search_path of an empty name", params: map[string]string{"search_path": `""`}},
				{name: "names with a comma and quotes", params: map[string]string{"search_path": `"a,b", "it's", "x""y", public`}},
				{name: "other values with a comma or a quote", params: map[string]string{
					"DateStyle": "SQL, DMY", "TimeZone": "<+09>-09", "IntervalStyle": "iso_8601", "extra_float_digits": "3",
					"bytea_output": "escape", "xmloption": "document", "row_security": "off", "array_nulls": "off",
					"timezone_abbreviations": "India", "enable_tidscan": "off",
				}},
			} {
				t.Run(tt.name, func(t *testing.T) {
					ctx := t.Context()
					cfg := db.Config.Copy()
					for k, v := range tt.params {
						cfg.RuntimeParams[k] = v
					}
					plain, err := pgconn.ConnectConfig(ctx, &cfg.Config)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = plain.Close(context.Background()) }()
					own, err := simple(ctx, plain, show)
					if err != nil {
						t.Fatalf("SHOW of the pinned settings: %v", err)
					}
					for name, value := range tt.params {
						if i := slices.Index(names, name); own[i] != value {
							t.Errorf("the session shows %s = %q, want %q", name, own[i], value)
						}
					}

					s := db.applySession(t, cfg, t.TempDir())
					read := make([]string, len(s.sessionSettings))
					for i, setting := range s.sessionSettings {
						if setting[0] != names[i] {
							t.Fatalf("the session read %v, want the settings %v", s.sessionSettings, names)
						}
						read[i] = setting[1]
					}
					if !slices.Equal(read, own) {
						t.Errorf("the apply read the settings of its session\n%q\nwant those that the session shows\n%q", read, own)
					}
					conn := s.tx.Conn().PgConn()
					b := &pgconn.Batch{}
					queueSettings(b, s.sessionSettings)
					if _, err := conn.ExecBatch(ctx, b).ReadAll(); err != nil {
						t.Fatal(err)
					}
					if got, err := simple(ctx, conn, show); err != nil || !slices.Equal(got, own) {
						t.Errorf("set by the statement of a write, the settings are\n%q, %v\nwant\n%q", got, err, own)
					}
					b = &pgconn.Batch{}
					queueSettings(b, pinned)
					if _, err := conn.ExecBatch(ctx, b).ReadAll(); err != nil {
						t.Fatal(err)
					}
					commit, err := commitSQL(s.sessionSettings)
					if err != nil {
						t.Fatal(err)
					}
					if got, err := simple(ctx, conn, strings.TrimSuffix(commit, "; COMMIT")+"; "+show); err != nil || !slices.Equal(got[1:], own) {
						t.Errorf("set by the commit, the settings are\n%q, %v\nwant\n%q", got, err, own)
					}
				})
			}
		})
	}
}
