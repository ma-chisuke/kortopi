package postgres

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/ma-chisuke/kortopi/internal/dialect"
)

// showAnswer returns the answer of a fake server to simple queries, which
// it records in sent: a SHOW of a setting with its value in values, and any
// other statement with its command tag. At the first SHOW of a setting that
// values lacks, it sends the error message fail, when it is not nil, and
// ends the answer, as a server ends a simple query at an error. The answer
// to a query that starts with idle, when idle is not empty, ends with no
// transaction in progress; any other, with one. It ends the connection at
// the Terminate of the client.
func showAnswer(values map[string]string, fail *pgproto3.ErrorResponse, idle string, sent *queries) fakeAnswer {
	return func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
		if _, ok := m.(*pgproto3.Terminate); ok {
			return false
		}
		q, ok := m.(*pgproto3.Query)
		if !ok {
			sent.add("a message of the extended protocol")
			return true
		}
		sent.add(q.String)
		status := byte('T')
		if idle != "" && strings.HasPrefix(q.String, idle) {
			status = 'I'
		}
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

// fakeValues returns a value for each setting that the writes pin, and the
// first message of the begin of an apply, which reads them (beginReading).
func fakeValues() (map[string]string, []string, string) {
	values := map[string]string{}
	var names []string
	for _, p := range pinnedForWrites() {
		names = append(names, p[0])
		values[p[0]] = "v-" + p[0]
	}
	return values, names, "BEGIN; SHOW " + strings.Join(names, "; SHOW ")
}

// The transaction of an apply begins in two messages: kortopi's, one simple
// query of BEGIN and of SHOW for each setting of the writes, and the
// driver's, which sets the mode of the transaction. The transaction of the
// driver commits with the values that SHOW gave, as they were, with COMMIT
// in the same message (ADR-0037, ADR-0074).
func TestBeginOfAnApply(t *testing.T) {
	t.Parallel()

	values, names, read := fakeValues()
	values["search_path"] = `"a,b", "it's", ""`
	var sent queries
	s := &Session{conn: connectFake(t, startFake(t, showAnswer(values, nil, "", &sent))), apply: true}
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
	want := []string{read, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ", commit}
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

// answerRows returns the answer of a fake server that answers the first n
// statements of a simple query, BEGIN with its command tag and each SHOW
// with one row of the values row, and ends the answer with a transaction
// in progress.
func answerRows(n int, row ...string) fakeAnswer {
	return func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
		q, ok := m.(*pgproto3.Query)
		if !ok {
			return false
		}
		for i, stmt := range strings.Split(q.String, "; ") {
			if i == n {
				break
			}
			if !strings.HasPrefix(stmt, "SHOW ") {
				be.Send(&pgproto3.CommandComplete{CommandTag: []byte(stmt)})
				continue
			}
			fields := make([]pgproto3.FieldDescription, len(row))
			values := make([][]byte, len(row))
			for j, v := range row {
				fields[j] = pgproto3.FieldDescription{Name: []byte("v"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1}
				values[j] = []byte(v)
			}
			be.Send(&pgproto3.RowDescription{Fields: fields})
			be.Send(&pgproto3.DataRow{Values: values})
			be.Send(&pgproto3.CommandComplete{CommandTag: []byte("SHOW")})
		}
		be.Send(&pgproto3.ReadyForQuery{TxStatus: 'T'})
		_ = be.Flush()
		return true
	}
}

// A begin that fails ends the session as the driver ends it when its own
// begin fails: when no error message came, or one that ends the session,
// also with its severity only in the field that PostgreSQL does not
// localize. After another error message, the connection stays open, as
// after a begin of the driver, and Close closes it. An answer without a
// value for each setting is an error, which says so, as is an answer of
// another shape. No transaction of the driver begins after an error.
func TestBeginOfAnApplyFails(t *testing.T) {
	t.Parallel()

	_, names, _ := fakeValues()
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
		{name: "an error message that ends the session", answer: showAnswer(nil, panicked, "", &queries{}), closed: true, want: "PANIK: an error that ends the session (SQLSTATE XX000)"},
		{name: "an error message", answer: showAnswer(nil, unknown, "", &queries{}), want: `ERROR: unrecognized configuration parameter "xmloption" (SQLSTATE 42704)`},
		{
			name: "an answer without the values", answer: showAnswer(nil, nil, "", &queries{}),
			want: "read the settings of the session: the server answered 1 of the 13 statements, BEGIN and a SHOW for each setting",
		},
		{
			name: "an empty answer", answer: answerRows(0),
			want: "read the settings of the session: the server answered 0 of the 13 statements, BEGIN and a SHOW for each setting",
		},
		{
			name: "a row of two values", answer: answerRows(len(names)+1, "on", "off"),
			want: "read the settings of the session: the row of the answer to SHOW " + names[0] + " has 2 values instead of one",
		},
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

// The answer to each message that begins a transaction must end with a
// transaction in progress, or the begin fails and says why: something
// between kortopi and the server may have sent the second message of an
// apply to a server connection that did not run the first, which answers
// SET TRANSACTION and SET LOCAL with no error. The session then
// sends nothing more and holds no transaction of the driver, so that Close
// sends no rollback and closes the connection (ADR-0074).
func TestBeginWithoutATransaction(t *testing.T) {
	t.Parallel()

	values, _, read := fakeValues()
	set := "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ; SET LOCAL lock_timeout = 2000"
	plan := "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY"
	advice := "run kortopi on a connection that does not go through it"
	afterBegin := "the answer to BEGIN reported no transaction in progress, which PostgreSQL never does after BEGIN: " +
		"something between kortopi and the server, such as a connection pooler, may have changed it: look at that thing, or " + advice
	for _, tt := range []struct {
		name, begin string
		read        bool
		idle        string
		sent        []string
		want        string
	}{
		{name: "the first message of an apply", begin: set, read: true, idle: "BEGIN", sent: []string{read}, want: afterBegin},
		{
			name: "the second message of an apply", begin: set, read: true, idle: "SET TRANSACTION", sent: []string{read, set},
			want: "the answer to SET TRANSACTION reported no transaction in progress, so the server connection that answered it did not run the BEGIN before it: " +
				"something between kortopi and the server, such as a connection pooler, may have sent the two to different server connections: " +
				"check that it keeps a server connection with one client until the transaction ends, or " + advice,
		},
		{name: "the message of a plan", begin: plan, idle: "BEGIN", sent: []string{plan}, want: afterBegin},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var sent queries
			s := &Session{conn: connectFake(t, startFake(t, showAnswer(values, nil, tt.idle, &sent))), apply: tt.read}
			_, err := s.beginTx(t.Context(), tt.begin, tt.read)
			if err == nil || err.Error() != tt.want {
				t.Errorf("beginTx =\n%v\nwant\n%s", err, tt.want)
			}
			if got := sent.get(); !slices.Equal(got, tt.sent) {
				t.Errorf("the session sent\n%q\nwant\n%q", got, tt.sent)
			}
			if s.tx != nil {
				t.Errorf("after the error, the session has a transaction of the driver")
			}
			if s.conn.IsClosed() {
				t.Errorf("after the error, the connection is closed, and Close cannot end it")
			}
		})
	}
}

// An interrupt that comes while the server answers the first message of
// the begin of an apply leaves the answer whole, and the begin stops before
// the second message. The transaction that began holds nothing, and Close
// ends it as it closes the connection. The driver would break the
// connection at the done context instead, and Close would report a session
// whose end the server did not confirm, without its process ID, for an
// apply that held nothing.
func TestInterruptBetweenTheMessagesOfTheBegin(t *testing.T) {
	t.Parallel()

	values, _, read := fakeValues()
	ctx, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	var sent queries
	answer := showAnswer(values, nil, "", &sent)
	addr := startFake(t, func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
		if q, ok := m.(*pgproto3.Query); ok && q.String == read {
			interrupt()
		}
		return answer(be, m)
	})
	cfg, err := pgx.ParseConfig("postgres://kortopi@" + addr + "/app?sslmode=disable&connect_timeout=10")
	if err != nil {
		t.Fatal(err)
	}
	_, err = ConnectConfig(ctx, cfg, Options{Apply: true, Wait: io.Discard, Notes: io.Discard})
	if want := "begin the transaction of the apply: context canceled"; err == nil || err.Error() != want {
		t.Errorf("ConnectConfig() =\n%v\nwant\n%s", err, want)
	}
	if notEnded := (*dialect.NotEndedError)(nil); errors.As(err, &notEnded) {
		t.Errorf("ConnectConfig() = %v, which says that the server did not confirm the end of the session", err)
	}
	if got, want := sent.get(), []string{read}; !slices.Equal(got, want) {
		t.Errorf("the session sent\n%q\nwant\n%q", got, want)
	}
}
