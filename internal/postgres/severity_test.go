package postgres

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// The severity of an error message is the field that PostgreSQL never
// translates, and the other field when the message lacks it, as one of a
// connection pooler can: FATAL ends the session either way, and a message
// of PostgreSQL in another language has its severity in English (ADR-0072).
func TestSeverity(t *testing.T) {
	for _, tt := range []struct {
		name  string
		err   *pgconn.PgError
		want  string
		fatal bool
	}{
		{"an ERROR of PostgreSQL", &pgconn.PgError{Severity: "ERROR", SeverityUnlocalized: "ERROR"}, "ERROR", false},
		{"an ERROR without the field that PostgreSQL never translates", &pgconn.PgError{Severity: "ERROR"}, "ERROR", false},
		{"an ERROR of PostgreSQL in French", &pgconn.PgError{Severity: "ERREUR", SeverityUnlocalized: "ERROR"}, "ERROR", false},
		{"a FATAL of PostgreSQL", &pgconn.PgError{Severity: "FATAL", SeverityUnlocalized: "FATAL"}, "FATAL", true},
		{"a FATAL without the field that PostgreSQL never translates", &pgconn.PgError{Severity: "FATAL"}, "FATAL", true},
		{"a FATAL of PostgreSQL in Italian", &pgconn.PgError{Severity: "FATALE", SeverityUnlocalized: "FATAL"}, "FATAL", true},
		{"a PANIC of PostgreSQL", &pgconn.PgError{Severity: "PANIC", SeverityUnlocalized: "PANIC"}, "PANIC", true},
		{"a PANIC without the field that PostgreSQL never translates", &pgconn.PgError{Severity: "PANIC"}, "PANIC", true},
		{"a WARNING without the field that PostgreSQL never translates", &pgconn.PgError{Severity: "WARNING"}, "WARNING", false},
	} {
		if got := severity(tt.err); got != tt.want {
			t.Errorf("%s: severity = %q, want %q", tt.name, got, tt.want)
		}
		if got := fatal(tt.err); got != tt.fatal {
			t.Errorf("%s: fatal = %v, want %v", tt.name, got, tt.fatal)
		}
	}
}

// severityReads returns where file reads the severity of an error message
// or a notice, other than in the function severity.
func severityReads(file *ast.File) []token.Pos {
	var found []token.Pos
	for _, decl := range file.Decls {
		if f, ok := decl.(*ast.FuncDecl); ok && f.Name.Name == "severity" && f.Recv == nil {
			continue
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Severity" || sel.Sel.Name == "SeverityUnlocalized") {
				found = append(found, sel.Pos())
			}
			return true
		})
	}
	return found
}

// Every reading of a severity in the package goes through severity, so that
// one rule reads each message (ADR-0072). The check finds a reading of
// either field, and passes the fields of a message that a test writes.
func TestSeverityReadInOnePlace(t *testing.T) {
	fset := token.NewFileSet()
	sample, err := parser.ParseFile(fset, "sample.go", `package p
func f() {
	_ = pgErr.SeverityUnlocalized == "FATAL"
	_ = notice.Severity
	_ = &pgconn.PgError{Severity: "FATAL", SeverityUnlocalized: "FATAL"}
}
func severity(err *pgconn.PgError) string { return err.SeverityUnlocalized }`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(severityReads(sample)); got != 2 {
		t.Fatalf("the check found %d readings of a severity in the sample, want 2", got)
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, pos := range severityReads(file) {
			t.Errorf("%s: a reading of the severity of a message: read it with severity, or fatal (ADR-0072)", fset.Position(pos))
		}
	}
}
