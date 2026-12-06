package postgres

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
)

// showAnswer returns the answer of a fake server to simple queries, which
// it records in sent: a SHOW of a setting with its value in values, and any
// other statement with its command tag. At the first SHOW of a setting that
// values lacks, it sends the error message fail, when it is not nil, and
// ends the answer, as a server ends a simple query at an error.
func showAnswer(values map[string]string, fail *pgproto3.ErrorResponse, sent *queries) fakeAnswer {
	return func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
		q, ok := m.(*pgproto3.Query)
		if !ok {
			sent.add("a message of the extended protocol")
			return true
		}
		sent.add(q.String)
		status := byte('T')
		for stmt := range strings.SplitSeq(q.String, "; ") {
			name, show := strings.CutPrefix(stmt, "SHOW ")
			if !show {
				be.Send(&pgproto3.CommandComplete{CommandTag: []byte(strings.Fields(stmt)[0])})
				continue
			}
			value, ok := values[name]
			if !ok {
				if fail != nil {
					be.Send(fail)
					status = 'E'
				}
				break
			}
			be.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte(name), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1}}})
			be.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(value)}})
			be.Send(&pgproto3.CommandComplete{CommandTag: []byte("SHOW")})
		}
		be.Send(&pgproto3.ReadyForQuery{TxStatus: status})
		_ = be.Flush()
		return true
	}
}

// queries are the queries that a fake server received.
type queries struct {
	mu   sync.Mutex
	sent []string
}

func (q *queries) add(sql string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sent = append(q.sent, sql)
}

func (q *queries) get() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.sent)
}

// connectFake connects to the fake server at addr, as a session does, and
// begins nothing.
func connectFake(t *testing.T, addr string) *pgx.Conn {
	t.Helper()
	cfg, err := pgx.ParseConfig("postgres://kortopi@" + addr + "/app?sslmode=disable&connect_timeout=10")
	if err != nil {
		t.Fatal(err)
	}
	cfg.DefaultQueryExecMode = pgx.QueryExecModeDescribeExec
	conn, err := pgx.ConnectConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// The transaction of an apply begins in two messages: kortopi's, one simple
// query of BEGIN and of SHOW for each setting of the writes, and the
// driver's, which sets the mode of the transaction. The transaction of the
// driver commits with the values that SHOW gave, as they were, with COMMIT
// in the same message (ADR-0037, ADR-0074).
func TestBeginOfAnApply(t *testing.T) {
	t.Parallel()

	values := map[string]string{}
	var names []string
	for _, p := range pinnedForWrites() {
		names = append(names, p[0])
		values[p[0]] = "v-" + p[0]
	}
	values["search_path"] = `"a,b", "it's", ""`
	var sent queries
	s := &Session{conn: connectFake(t, startFake(t, showAnswer(values, nil, &sent))), apply: true}
	tx, err := s.beginTx(t.Context(), "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	sets := make([][2]string, len(names))
	for i, name := range names {
		sets[i] = [2]string{name, values[name]}
	}
	commit, err := commitSQL(sets)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"BEGIN; SHOW " + strings.Join(names, "; SHOW "), "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ", commit}
	if got := sent.get(); !slices.Equal(got, want) {
		t.Errorf("the session sent\n%q\nwant\n%q", got, want)
	}
	if !slices.Equal(s.sessionSettings, sets) {
		t.Errorf("the settings of the session = %q, want %q", s.sessionSettings, sets)
	}
	if !strings.Contains(commit, `'"a,b", "it''s", ""'`) {
		t.Errorf("the commit %s does not set search_path to the value that SHOW gave", commit)
	}
}

// A begin that fails ends the session as the driver ends it when its own
// begin fails: when no error message came, or one that ends the session,
// also with its severity only in the field that PostgreSQL does not
// localize. After another error message, the connection stays open, as
// after a begin of the driver, and Close closes it. An answer without a
// value for each setting is an error, which says so. No transaction of the
// driver begins after an error.
func TestBeginOfAnApplyFails(t *testing.T) {
	t.Parallel()

	panicked := &pgproto3.ErrorResponse{Severity: "PANIK", SeverityUnlocalized: "PANIC", Code: "XX000", Message: "an error that ends the session"}
	unknown := &pgproto3.ErrorResponse{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "42704", Message: `unrecognized configuration parameter "xmloption"`}
	for _, tt := range []struct {
		name   string
		answer fakeAnswer
		closed bool
		want   string
	}{
		{
			name: "a connection that ends", closed: true, want: "conn closed",
			answer: endAt(func(pgproto3.FrontendMessage) bool { return true }, nil),
		},
		{name: "an error message that ends the session", answer: showAnswer(nil, panicked, &queries{}), closed: true, want: "PANIK: an error that ends the session (SQLSTATE XX000)"},
		{name: "an error message", answer: showAnswer(nil, unknown, &queries{}), want: `ERROR: unrecognized configuration parameter "xmloption" (SQLSTATE 42704)`},
		{name: "an answer without the values", answer: showAnswer(nil, nil, &queries{}), want: "read the settings of the session: 0 answers for 12 settings"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := &Session{conn: connectFake(t, startFake(t, tt.answer)), apply: true}
			_, err := s.beginTx(t.Context(), "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ", true)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("beginTx = %v, want %s", err, tt.want)
			}
			var pgErr *pgconn.PgError
			if strings.Contains(tt.want, "SQLSTATE") && !errors.As(err, &pgErr) {
				t.Errorf("beginTx = %v, which lost the error message", err)
			}
			if s.conn.IsClosed() != tt.closed {
				t.Errorf("after the error, the connection is closed: %t, want %t", s.conn.IsClosed(), tt.closed)
			}
			if s.tx != nil {
				t.Errorf("after the error, the session has a transaction of the driver")
			}
		})
	}
}
