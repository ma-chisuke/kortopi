package postgres

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// A statement outside a transaction takes one round trip, which a fake
// server that drops the unnamed statement at the end of each round trip, as
// a connection pooler in transaction mode can, answers: the read of the
// settings of the session, the question of what became of a commit, and the
// reads after a failed write. A query in the mode of the session in a
// transaction, which describes it in a round trip of its own, gets the error
// of PostgreSQL for the statement that is gone, and the guard of the tests
// reports both of its round trips (ADR-0072). The fake server describes each
// parameter by its cast, so that such a query fails for the statement that is
// gone, and not because its arguments do not fit the types.
func TestQueryOutsideInOneRoundTrip(t *testing.T) {
	var counts roundTrips
	var mu sync.Mutex
	var reported []string
	guard := func(cfg *pgx.ConnConfig) {
		cfg.Tracer = tripGuard{report: func(trip string) {
			mu.Lock()
			defer mu.Unlock()
			reported = append(reported, trip)
		}}
	}
	s := fakeSession(t, startFake(t, dropsUnnamed(extended(1, nil), &counts)), guard)
	// The table of a failed write whose match key, the primary key t_pkey,
	// refused it.
	table := &loadedTable{
		meta: &tableMeta{name: declaration.TableName{Schema: "s", Name: "t"}, oid: 16384, keyIndexes: map[string][]string{"t_pkey": {"id"}}},
		c:    &comparison{key: []column{{name: "id"}}},
	}
	var n int64
	if err := s.queryRowOutside(t.Context(), "SELECT $1::pg_catalog.int8", 1).Scan(&n); err != nil || n != 1 {
		t.Fatalf("queryRowOutside = %d, %v, want 1", n, err)
	}
	// Each read below scans the bigint of the fake server into what it
	// reads, which fails: what counts is that its statement ran.
	reads := []struct {
		name string
		read func()
	}{
		{"the read of the settings of the session", func() { _ = s.readSessionSettings(t.Context()) }},
		{"the question of what became of a commit", func() { _, _ = s.askStatus(t.Context(), "1") }},
		{"the read of the triggers after a write that the match key refused", func() {
			s.failureFacts(t.Context(), table, "update", true, &pgconn.PgError{Code: uniqueViolation, SchemaName: "s", TableName: "t", ConstraintName: "t_pkey"})
		}},
		{"the read of a unique key after a failed write", func() {
			s.failureFacts(t.Context(), &loadedTable{}, "update", false, &pgconn.PgError{Code: uniqueViolation})
		}},
		{"the read of a foreign key after a failed deletion", func() {
			s.failureFacts(t.Context(), &loadedTable{}, "delete from", false, &pgconn.PgError{Code: foreignKeyViolation})
		}},
		{"the read of a referenced table after a failure", func() { _, _ = s.referencedStorageChange(t.Context(), readTable{oid: 1}, true) }},
	}
	// The transaction has ended, as after a failed write.
	s.failedEnded = true
	for _, r := range reads {
		executed, refused := counts.executed.Load(), counts.refused.Load()
		r.read()
		if ran, gone := counts.executed.Load()-executed, counts.refused.Load()-refused; ran != 1 || gone != 0 {
			t.Errorf("%s: %d statements ran, and %d found the unnamed statement gone, want one statement in one round trip", r.name, ran, gone)
		}
	}
	mu.Lock()
	if len(reported) != 0 {
		t.Errorf("the guard reported %q, want nothing of a statement in one round trip", reported)
	}
	reported = nil
	mu.Unlock()
	refused := counts.refused.Load()
	err := s.conn.QueryRow(t.Context(), "SELECT $1::pg_catalog.int8", 1).Scan(&n)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "26000" || counts.refused.Load() != refused+1 {
		t.Errorf("a query in two round trips = %v, want the error of the unnamed statement that is gone", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reported) != 2 || !strings.Contains(reported[0], "the first of two") || !strings.Contains(reported[1], "the second of two") {
		t.Errorf("the guard reported %q, want both round trips of the query", reported)
	}
}

// statementMethods are the methods of the connection of the driver, and of
// its connection of the protocol, that send a statement.
var statementMethods = map[string]bool{
	"Query": true, "QueryRow": true, "Exec": true, "SendBatch": true, "Prepare": true, "CopyFrom": true, "CopyTo": true,
	"Ping": true, "Deallocate": true, "DeallocateAll": true, "LoadType": true, "LoadTypes": true,
	"ExecParams": true, "ExecPrepared": true, "ExecStatement": true, "ExecBatch": true,
}

// connStatements returns where file sends a statement on the connection of
// a session itself, as <session>.conn.QueryRow(...) or
// <session>.conn.PgConn().ExecParams(...), rather than in a transaction,
// through a pgx.Tx or the connection that it gives (tx.Conn()).
func connStatements(file *ast.File) []token.Pos {
	isConn := func(e ast.Expr) bool {
		sel, ok := e.(*ast.SelectorExpr)
		return ok && sel.Sel.Name == "conn"
	}
	var found []token.Pos
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !statementMethods[sel.Sel.Name] {
			return true
		}
		if isConn(sel.X) {
			found = append(found, call.Pos())
		}
		if inner, ok := sel.X.(*ast.CallExpr); ok {
			if pg, ok := inner.Fun.(*ast.SelectorExpr); ok && pg.Sel.Name == "PgConn" && isConn(pg.X) {
				found = append(found, call.Pos())
			}
		}
		return true
	})
	return found
}

// Every statement that a session sends on its connection outside a
// transaction goes through queryOutside, which takes one round trip; the
// others go through the transaction (ADR-0072). The check finds a statement
// sent on the connection itself, and passes one sent in a transaction.
func TestStatementsOutsideATransaction(t *testing.T) {
	fset := token.NewFileSet()
	sample, err := parser.ParseFile(fset, "sample.go", `package p
func f() {
	s.conn.QueryRow(ctx, "SELECT 1")
	s.conn.PgConn().ExecParams(ctx, "SELECT 1", nil, nil, nil, nil)
	s.tx.QueryRow(ctx, "SELECT 1")
	s.tx.Conn().PgConn().ExecBatch(ctx, b)
	s.conn.BeginTx(ctx, opts)
	s.conn.Close(ctx)
}`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(connStatements(sample)); got != 2 {
		t.Fatalf("the check found %d statements on the connection of a session in the sample, want 2", got)
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || name == "outside.go" {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, pos := range connStatements(file) {
			t.Errorf("%s: a statement on the connection of a session, outside its transaction: send it through queryOutside or queryRowOutside, which take one round trip (ADR-0072)", fset.Position(pos))
		}
	}
}
