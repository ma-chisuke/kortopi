package postgres

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
)

// This file holds a fake server for the tests of a session, which speaks the
// protocol with the packages of the driver, and ends the connection where a
// test says, with or without an error message before (ADR-0071).

// poolerTimeout is an error message of something between kortopi and the
// server, which names no place in the source of PostgreSQL (ADR-0070), and
// serverTimeout one of PostgreSQL, which does. adminShutdown is the FATAL
// message of PostgreSQL that ends a session. poolerFatal is the message with
// which a connection pooler ended a query at its limit, before it closed
// the connection: FATAL, with its severity only in the field that
// PostgreSQL localizes (ADR-0072).
var (
	poolerTimeout = &pgproto3.ErrorResponse{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "08P01", Message: "query timeout"}
	poolerFatal   = &pgproto3.ErrorResponse{Severity: "FATAL", Code: "08P01", Message: "query timeout"}
	serverTimeout = &pgproto3.ErrorResponse{
		Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "57014", Message: "canceling statement due to statement timeout",
		File: "postgres.c", Line: 3370, Routine: "ProcessInterrupts",
	}
	adminShutdown = &pgproto3.ErrorResponse{
		Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "57P01", Message: "terminating connection due to administrator command",
		File: "postgres.c", Line: 3300, Routine: "ProcessInterrupts",
	}
)

// fakeAnswer answers a message of the client on be, and reports whether the
// fake server goes on, or closes the connection.
type fakeAnswer func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool

// endAt returns the answer that ends the connection at the first message of
// the client for which at is true: with the error message end before, when
// it is not nil. Before, it answers a simple query with its command tag,
// and the status of a transaction that is open.
func endAt(at func(m pgproto3.FrontendMessage) bool, end *pgproto3.ErrorResponse) fakeAnswer {
	return func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
		if at(m) {
			if end != nil {
				be.Send(end)
				_ = be.Flush()
			}
			return false
		}
		if q, ok := m.(*pgproto3.Query); ok {
			be.Send(&pgproto3.CommandComplete{CommandTag: []byte(strings.ToUpper(strings.Fields(q.String)[0]))})
			be.Send(&pgproto3.ReadyForQuery{TxStatus: 'T'})
			_ = be.Flush()
		}
		return true
	}
}

// isQuery reports whether m is the simple query sql.
func isQuery(sql string) func(m pgproto3.FrontendMessage) bool {
	return func(m pgproto3.FrontendMessage) bool {
		q, ok := m.(*pgproto3.Query)
		return ok && q.String == sql
	}
}

// isSync reports whether m is a Sync, which ends a batch.
func isSync(m pgproto3.FrontendMessage) bool {
	_, ok := m.(*pgproto3.Sync)
	return ok
}

// copyIn returns the answer that takes a COPY FROM STDIN: it answers the
// statement with CopyInResponse, sends the error message end, when it is
// not nil, after the first row, and ends the connection at the end of the
// rows, CopyDone or CopyFail, without the rest of the answer. Before, it
// answers as endAt does.
func copyIn(end *pgproto3.ErrorResponse) fakeAnswer {
	sent := false
	before := endAt(func(pgproto3.FrontendMessage) bool { return false }, nil)
	return func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
		switch m := m.(type) {
		case *pgproto3.Query:
			if !strings.HasPrefix(m.String, "COPY ") {
				return before(be, m)
			}
			be.Send(&pgproto3.CopyInResponse{})
			_ = be.Flush()
		case *pgproto3.CopyData:
			if end != nil && !sent {
				sent = true
				be.Send(end)
				_ = be.Flush()
			}
		case *pgproto3.CopyDone, *pgproto3.CopyFail:
			return false
		}
		return true
	}
}

// copyOut returns the answer that takes a COPY TO STDOUT: it sends each row
// of rows in a message of its own, and the whole answer. Before, it answers
// as endAt does.
func copyOut(rows ...string) fakeAnswer {
	before := endAt(func(pgproto3.FrontendMessage) bool { return false }, nil)
	return func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
		q, ok := m.(*pgproto3.Query)
		if !ok || !strings.HasPrefix(q.String, "COPY ") {
			return before(be, m)
		}
		be.Send(&pgproto3.CopyOutResponse{})
		for _, row := range rows {
			be.Send(&pgproto3.CopyData{Data: []byte(row)})
		}
		be.Send(&pgproto3.CopyDone{})
		be.Send(&pgproto3.CommandComplete{CommandTag: []byte("COPY " + strconv.Itoa(len(rows)))})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: 'T'})
		_ = be.Flush()
		return true
	}
}

// execEnd is how extended answers an Execute: with the error message err,
// and with the end of the connection after it when close is true; without a
// message, with the end of the connection alone when close is true, or with
// no row when empty is true.
type execEnd struct {
	err          *pgproto3.ErrorResponse
	close, empty bool
}

// extended returns the answer that serves statements of the extended
// protocol, as a query of a session sends them: it describes each statement
// with a parameter for each $1, $2, and so on of its text, of the type of its
// cast (paramType), and with columns columns of type bigint, in the formats of the last Bind when
// it describes a portal, as PostgreSQL does, and answers each Execute with a
// row whose values are 1, but the Execute that ends names, counted from 1, as
// its execEnd says. After an error message that does not end the connection, it
// skips the messages until the Sync, which it answers with the status of a
// failed transaction. It answers a simple query with simple, when it is
// given, and as endAt does otherwise.
func extended(columns int, ends map[int]execEnd, simple ...fakeAnswer) fakeAnswer {
	if len(simple) == 0 {
		simple = append(simple, endAt(func(pgproto3.FrontendMessage) bool { return false }, nil))
	}
	fields := make([]pgproto3.FieldDescription, columns)
	for i := range fields {
		fields[i] = pgproto3.FieldDescription{Name: []byte("c" + strconv.Itoa(i)), DataTypeOID: 20, DataTypeSize: 8, TypeModifier: -1}
	}
	// values is the row in the formats that the Bind asked for, and formats
	// are those formats.
	var values [][]byte
	formats := make([]int16, columns)
	executes, failed, params, query := 0, false, 0, ""
	return func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
		switch m := m.(type) {
		case *pgproto3.Query:
			return simple[0](be, m)
		case *pgproto3.Sync:
			status := byte('T')
			if failed {
				status = 'E'
			}
			failed = false
			be.Send(&pgproto3.ReadyForQuery{TxStatus: status})
			_ = be.Flush()
			return true
		}
		if failed {
			return true
		}
		switch m := m.(type) {
		case *pgproto3.Parse:
			params, query = 0, m.Query
			for strings.Contains(m.Query, "$"+strconv.Itoa(params+1)) {
				params++
			}
			be.Send(&pgproto3.ParseComplete{})
		case *pgproto3.Describe:
			if m.ObjectType == 'S' {
				oids := make([]uint32, params)
				for i := range oids {
					oids[i] = paramType(query, i+1)
				}
				be.Send(&pgproto3.ParameterDescription{ParameterOIDs: oids})
			}
			described := slices.Clone(fields)
			for i := range described {
				if m.ObjectType == 'P' {
					described[i].Format = formats[i]
				}
			}
			be.Send(&pgproto3.RowDescription{Fields: described})
		case *pgproto3.Bind:
			values = make([][]byte, columns)
			for i := range values {
				values[i], formats[i] = []byte("1"), 0
				if f := m.ResultFormatCodes; len(f) == 1 && f[0] == 1 || len(f) == columns && f[i] == 1 {
					values[i], formats[i] = binary.BigEndian.AppendUint64(nil, 1), 1
				}
			}
			be.Send(&pgproto3.BindComplete{})
		case *pgproto3.Execute:
			executes++
			end := ends[executes]
			switch {
			case end.err != nil:
				be.Send(end.err)
				_ = be.Flush()
				failed = true
				return !end.close
			case end.close:
				return false
			case end.empty:
				be.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
			default:
				be.Send(&pgproto3.DataRow{Values: values})
				be.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
			}
		}
		return true
	}
}

// paramType returns the OID of the type of the parameter $n of query, as
// PostgreSQL takes it from a cast of the parameter to a type of pg_catalog,
// or int8, the type of the column of extended, without one.
func paramType(query string, n int) uint32 {
	cast := "$" + strconv.Itoa(n) + "::pg_catalog."
	at := strings.Index(query, cast)
	if at < 0 {
		return 20
	}
	name := query[at+len(cast):]
	for _, t := range []struct {
		name string
		oid  uint32
	}{{"text[]", 1009}, {"text", 25}, {"oid", 26}, {"int4", 23}} {
		if strings.HasPrefix(name, t.name) {
			return t.oid
		}
	}
	return 20
}

// unnamedDropped is the error message of PostgreSQL for a Bind of the
// unnamed statement when there is none.
var unnamedDropped = &pgproto3.ErrorResponse{
	Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "26000", Message: "unnamed prepared statement does not exist",
	File: "postgres.c", Line: 1600, Routine: "exec_bind_message",
}

// roundTrips counts the statements that dropsUnnamed passed on, and those
// whose Bind it refused.
type roundTrips struct {
	executed, refused atomic.Int32
}

// dropsUnnamed returns answer behind something that drops the unnamed
// statement at the end of each round trip, at its Sync, as a connection
// pooler in transaction mode can when the server is idle outside a
// transaction (ADR-0072): a Bind of the unnamed statement that no Parse of
// its own round trip prepared gets the error message of PostgreSQL for it,
// and the messages until the Sync are dropped. Each Sync gets a
// ReadyForQuery that says that no transaction is open, as outside one. It
// counts in counts the statements that it passed on to answer, by their
// Execute, and the Binds that it refused.
func dropsUnnamed(answer fakeAnswer, counts *roundTrips) fakeAnswer {
	parsed, refusing := false, false
	return func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
		switch m := m.(type) {
		case *pgproto3.Sync:
			parsed, refusing = false, false
			be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			_ = be.Flush()
			return true
		case *pgproto3.Parse:
			parsed = parsed || m.Name == ""
		case *pgproto3.Bind:
			if m.PreparedStatement == "" && !parsed && !refusing {
				counts.refused.Add(1)
				refusing = true
				be.Send(unnamedDropped)
				_ = be.Flush()
			}
		case *pgproto3.Execute:
			if !refusing {
				counts.executed.Add(1)
			}
		}
		if refusing {
			return true
		}
		return answer(be, m)
	}
}

// failedWriter is a writer whose every write fails with err.
type failedWriter struct {
	err error
}

func (w failedWriter) Write([]byte) (int, error) {
	return 0, w.err
}

// breakWrites returns an option of fakeSession whose connection fails every
// write from the first one that begins with the byte kind, the kind of a
// message, as when the network breaks then: the write fails before any of
// its bytes leave. The socket stays open until the test ends, so that the
// driver finds the break in a write, not in a read.
func breakWrites(t *testing.T, kind byte) func(*pgx.ConnConfig) {
	t.Helper()
	return func(cfg *pgx.ConnConfig) {
		cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			t.Cleanup(func() { _ = conn.Close() })
			return &brokenWrites{Conn: conn, kind: kind}, nil
		}
	}
}

// errBrokenWrite is the error of a write of brokenWrites.
var errBrokenWrite = errors.New("the network broke")

// brokenWrites is a connection whose writes fail from the first one that
// begins with kind (breakWrites).
type brokenWrites struct {
	net.Conn
	kind   byte
	broken atomic.Bool
}

func (c *brokenWrites) Write(p []byte) (int, error) {
	if len(p) > 0 && p[0] == c.kind {
		c.broken.Store(true)
	}
	if c.broken.Load() {
		return 0, errBrokenWrite
	}
	return c.Conn.Write(p)
}

// Close leaves the socket open, so that a read of the driver goes on
// waiting.
func (c *brokenWrites) Close() error {
	return nil
}

// startFake starts a fake server, which serves each client: it starts the
// session, and hands each message to answer. It stops when the test ends.
func startFake(t *testing.T, answer fakeAnswer) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveFake(conn, answer)
		}
	}()
	return ln.Addr().String()
}

func serveFake(conn net.Conn, answer fakeAnswer) {
	defer func() { _ = conn.Close() }()
	be := pgproto3.NewBackend(conn, conn)
	for {
		m, err := be.ReceiveStartupMessage()
		if err != nil {
			return
		}
		if _, ok := m.(*pgproto3.StartupMessage); ok {
			break
		}
		if _, err := conn.Write([]byte("N")); err != nil {
			return
		}
	}
	be.Send(&pgproto3.AuthenticationOk{})
	be.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if be.Flush() != nil {
		return
	}
	for {
		m, err := be.Receive()
		if err != nil || !answer(be, m) {
			return
		}
	}
}

// fakeSession connects a session of an apply to the fake server at addr,
// as Connect does, in the mode of its queries and with the notes of the
// warnings of the server, which it drops, and begins its transaction. Each
// option changes the configuration of the connection first.
func fakeSession(t *testing.T, addr string, options ...func(*pgx.ConnConfig)) *Session {
	t.Helper()
	cfg, err := pgx.ParseConfig("postgres://kortopi@" + addr + "/app?sslmode=disable&connect_timeout=10")
	if err != nil {
		t.Fatal(err)
	}
	// A query is described in an unnamed statement, as in a session that
	// ConnectConfig connects.
	cfg.DefaultQueryExecMode = pgx.QueryExecModeDescribeExec
	for _, o := range options {
		o(cfg)
	}
	g := &guard{wait: time.Second}
	cfg.BuildFrontend = g.frontend()
	notes := &serverNotes{w: io.Discard}
	cfg.OnNotice = notes.receive
	conn, err := pgx.ConnectConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	s := &Session{conn: conn, guard: g, apply: true, notes: notes}
	if s.tx, err = conn.BeginTx(t.Context(), pgx.TxOptions{BeginQuery: "BEGIN", CommitQuery: "COMMIT"}); err != nil {
		t.Fatal(err)
	}
	return s
}
