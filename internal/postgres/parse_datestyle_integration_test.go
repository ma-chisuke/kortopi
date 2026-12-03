//go:build integration

package postgres

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	pg "github.com/pganalyze/pg_query_go/v6"
)

// dateStyleSessions are the two sessions in which the server reads each
// value of dateStyleCases. Each starts with one value of DateStyle and then
// sets another, so that the value after a statement tells apart a part that
// the statement leaves, a part that it sets, and a part that DEFAULT takes
// from the value that the session started with: the two sessions show a
// part that the statement leaves as their current values, which differ, a
// part that it sets as the same value, and a part of DEFAULT as each
// other's current value. Neither holds ISO or MDY.
var dateStyleSessions = [2]struct{ start, current string }{
	{start: "SQL, DMY", current: "Postgres, YMD"},
	{start: "Postgres, YMD", current: "SQL, DMY"},
}

// The server is the oracle of the rule for DateStyle (ADR-0066): for each
// value of dateStyleCases, through SET and set_config, the reading of the
// reader (parseReadDateStyle) is what the server shows after the statement,
// and the reader accepts a statement only when the server refuses it or
// sets no other output format than ISO and no other date order than MDY.
// The reader refuses a statement under which the server sets only those
// when the value holds DEFAULT, and no other. When the reader says why,
// the server agrees: it refuses the statement, or it sets the output format
// or the date order that the error names. PostgreSQL 15 and 16 refuse a
// value with a vertical tab, which 17 and 18 read as white space, as the
// reader does. Last, the output format decides the text of a date that a
// file casts to text, which is why the rule looks at it too.
func TestDateStyleAsTheServerReadsIt(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			var conns [2]*pgconn.PgConn
			for i, s := range dateStyleSessions {
				cfg := db.Config.Copy()
				cfg.RuntimeParams["DateStyle"] = s.start
				conn, err := pgx.ConnectConfig(t.Context(), cfg)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = conn.Close(context.Background()) })
				conns[i] = conn.PgConn()
				if _, err := conns[i].Exec(t.Context(), "SET DateStyle = '"+s.current+"'").ReadAll(); err != nil {
					t.Fatal(err)
				}
			}
			for _, tt := range dateStyleCases {
				stmts := []string{"SET DateStyle = " + tt.value}
				if !tt.list {
					stmts = append(stmts, "SELECT pg_catalog.set_config('DateStyle', "+tt.value+", false)")
				}
				for _, stmt := range stmts {
					format, order, refused := dateStyleOfServer(t, conns, stmt)
					model := dateStyleOfReader(t, stmt)
					_, err := parseRun(t, stmt+";\nINSERT INTO s.t (a) VALUES (1);\n")
					kept := (format == "" || format == "ISO") && (order == "" || order == "MDY")
					switch tab := strings.Contains(tt.value, `\v`); {
					case tab && (refused != nil) != (srv.Major < 17):
						t.Errorf("%s: the server refuses it: %v, want an error from PostgreSQL 15 and 16 alone", stmt, refused)
					case tab && refused != nil:
						// PostgreSQL 15 and 16 refuse a vertical tab, which the
						// reader reads as 17 does.
					case refused != nil && model.refused == "":
						t.Errorf("%s: the server refuses it (%v), the reader reads %+v", stmt, refused, model)
					case refused == nil && (model.refused != "" || model.format != format || model.order != order):
						t.Errorf("%s: the server sets the output format %q and the date order %q, the reader reads %+v", stmt, format, order, model)
					}
					switch {
					case err == nil && refused == nil && !kept:
						t.Errorf("%s: the reader accepts it, and the server sets the output format %q and the date order %q", stmt, format, order)
					case err != nil && refused == nil && kept && !strings.Contains(err.Error(), dateStyleDefault):
						t.Errorf("%s: the server sets only what kortopi reads in, and the reader refuses it: %v", stmt, err)
					case err != nil && strings.Contains(err.Error(), dateStyleRefused) && refused == nil:
						t.Errorf("%s: the reader says that PostgreSQL refuses it, and the server sets the output format %q and the date order %q: %v", stmt, format, order, err)
					case err != nil && refused == nil:
						for _, part := range []struct{ name, value string }{{"the output format ", format}, {"the date order ", order}} {
							if _, named, ok := strings.Cut(err.Error(), part.name); ok && !strings.HasPrefix(named, part.value+":") && !strings.HasPrefix(named, part.value+" ") {
								t.Errorf("%s: the server sets %s%q, and the reader says: %v", stmt, part.name, part.value, err)
							}
						}
					}
				}
			}

			// The output format decides the text of a date that a file casts
			// to text.
			for format, want := range map[string]string{"ISO": "2026-01-02", "SQL": "01/02/2026", "Postgres": "01-02-2026", "German": "02.01.2026"} {
				r, err := conns[0].Exec(t.Context(), "BEGIN; SET LOCAL DateStyle = '"+format+", MDY'; SELECT '2026-01-02'::date::text; ROLLBACK").ReadAll()
				if err != nil {
					t.Fatal(err)
				}
				if got := string(r[2].Rows[0][0]); got != want {
					t.Errorf("under %s, '2026-01-02'::date::text is %s, want %s", format, got, want)
				}
			}
		})
	}
}

// dateStyleOfServer runs stmt in each of the sessions of dateStyleSessions,
// in a transaction that it rolls back, and returns the output format and
// the date order that the statement gives, each "" when the statement
// leaves it and DEFAULT when it takes it from the value that the session
// started with, or the error of the server.
func dateStyleOfServer(t *testing.T, conns [2]*pgconn.PgConn, stmt string) (format, order string, refused error) {
	t.Helper()
	var shown [2][2]string
	var errs [2]error
	for i, conn := range conns {
		if _, err := conn.Exec(t.Context(), "BEGIN").ReadAll(); err != nil {
			t.Fatal(err)
		}
		if _, errs[i] = conn.Exec(t.Context(), stmt).ReadAll(); errs[i] == nil {
			r, err := conn.Exec(t.Context(), "SHOW DateStyle").ReadAll()
			if err != nil {
				t.Fatal(err)
			}
			f, o, _ := strings.Cut(string(r[0].Rows[0][0]), ", ")
			shown[i] = [2]string{f, o}
		}
		if _, err := conn.Exec(t.Context(), "ROLLBACK").ReadAll(); err != nil {
			t.Fatal(err)
		}
	}
	switch {
	case errs[0] != nil && errs[1] != nil:
		return "", "", errs[0]
	case errs[0] != nil || errs[1] != nil:
		t.Fatalf("%s: one session refuses it, the other does not: %v, %v", stmt, errs[0], errs[1])
	}
	part := func(i int) string {
		var current, start [2]string
		for j, s := range dateStyleSessions {
			current[j] = strings.Split(s.current, ", ")[i]
			start[j] = strings.Split(s.start, ", ")[i]
		}
		switch got := [2]string{shown[0][i], shown[1][i]}; got {
		case current:
			return ""
		case start:
			return "DEFAULT"
		default:
			if got[0] != got[1] {
				t.Fatalf("%s: the sessions show %v", stmt, shown)
			}
			return got[0]
		}
	}
	return part(0), part(1), nil
}

// dateStyleOfReader returns what the reader reads in the value of DateStyle
// that stmt sets.
func dateStyleOfReader(t *testing.T, stmt string) parseDateStyle {
	t.Helper()
	tree, err := pg.Parse(stmt)
	if err != nil {
		t.Fatal(err)
	}
	n := tree.GetStmts()[0].GetStmt()
	values := n.GetVariableSetStmt().GetArgs()
	if s := n.GetSelectStmt(); s != nil {
		call, _ := parseDumpCall(s)
		values = call.GetArgs()[1:2]
	}
	text, ok := parseDateStyleText(values)
	if !ok {
		t.Fatalf("%s: the value is not a constant", stmt)
	}
	return parseReadDateStyle(text)
}
