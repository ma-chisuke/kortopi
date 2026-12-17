package postgres

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
)

// unqualifiedOperators returns each operator of the statements of sql that
// PostgreSQL finds in the search path of the session: one written without
// the schema pg_catalog, and those that a construct compares with and that
// no schema can be given, as the operator = of an IN list or of a CASE with
// an operand, and those of BETWEEN. A statement that runs outside the
// transaction of a session, in the settings of the session, which kortopi
// does not pin there, names none of them (ADR-0055), so that an operator of
// a schema before pg_catalog in the search path of the role does not take
// its place. The guard of the tests checks each statement that a session
// sends outside a transaction (guardTrips).
//
// It reads the parse tree that the parser of PostgreSQL gives, so a word in
// a literal or a comment is no operator.
func unqualifiedOperators(sql string) ([]string, error) {
	tree, err := pgquery.Parse(sql)
	if err != nil {
		return nil, err
	}
	var found []string
	walkParseTree(reflect.ValueOf(tree), func(node any) {
		switch n := node.(type) {
		case *pg.A_Expr:
			if !catalogOperator(n.GetName()) {
				found = append(found, fmt.Sprintf("%s (%s)", operatorName(n.GetName()), strings.TrimPrefix(n.GetKind().String(), "AEXPR_")))
			}
		case *pg.CaseExpr:
			if n.GetArg() != nil {
				found = append(found, "= (CASE with an operand)")
			}
		case *pg.SubLink:
			// A subquery compares its rows only after ANY, ALL, IN, or a
			// row.
			kind := n.GetSubLinkType()
			compares := kind == pg.SubLinkType_ANY_SUBLINK || kind == pg.SubLinkType_ALL_SUBLINK || kind == pg.SubLinkType_ROWCOMPARE_SUBLINK
			switch {
			case !compares:
			case len(n.GetOperName()) == 0:
				found = append(found, "= (IN with a subquery)")
			case !catalogOperator(n.GetOperName()):
				found = append(found, fmt.Sprintf("%s (with a subquery)", operatorName(n.GetOperName())))
			}
		case *pg.SortBy:
			if len(n.GetUseOp()) > 0 && !catalogOperator(n.GetUseOp()) {
				found = append(found, fmt.Sprintf("%s (ORDER BY ... USING)", operatorName(n.GetUseOp())))
			}
		}
	})
	return found, nil
}

// catalogOperator reports whether name, the name of an operator in a parse
// tree, names its schema, pg_catalog.
func catalogOperator(name []*pg.Node) bool {
	return len(name) == 2 && name[0].GetString_().GetSval() == "pg_catalog"
}

// operatorName returns name, the name of an operator in a parse tree, as
// SQL writes it.
func operatorName(name []*pg.Node) string {
	parts := make([]string, len(name))
	for i, n := range name {
		parts[i] = n.GetString_().GetSval()
	}
	return strings.Join(parts, ".")
}

// walkParseTree calls visit with each node of the parse tree v, a pointer to
// a struct of pg_query_go, by the exported fields of the structs.
func walkParseTree(v reflect.Value, visit func(any)) {
	kind := v.Kind()
	switch {
	case kind == reflect.Interface && !v.IsNil():
		walkParseTree(v.Elem(), visit)
	case kind == reflect.Pointer && !v.IsNil() && v.Elem().Kind() == reflect.Struct:
		visit(v.Interface())
		walkParseTree(v.Elem(), visit)
	case kind == reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				walkParseTree(v.Field(i), visit)
			}
		}
	case kind == reflect.Slice:
		for i := range v.Len() {
			walkParseTree(v.Index(i), visit)
		}
	}
}

// The check finds each operator that the search path would resolve, and
// passes one that names pg_catalog.
func TestUnqualifiedOperators(t *testing.T) {
	t.Parallel()
	tests := []struct {
		sql  string
		want []string
	}{
		{"SELECT 1 OPERATOR(pg_catalog.=) 1, 'a' OPERATOR(pg_catalog.<>) 'b' -- a = b", nil},
		{"SELECT 'a = b', pg_catalog.current_setting('x') OPERATOR(pg_catalog.=) ANY ('{a}'::pg_catalog.text[])", nil},
		{"SELECT 1 = 1", []string{"= (OP)"}},
		{"SELECT 'O' IN ('O', 'A')", []string{"= (IN)"}},
		{"SELECT 'O' NOT IN ('O', 'A')", []string{"<> (IN)"}},
		{"SELECT 'a' <> 'b'", []string{"<> (OP)"}},
		{"SELECT 1 OPERATOR(public.=) 1", []string{"public.= (OP)"}},
		{"SELECT 1 = ANY ('{1}'::pg_catalog.int4[])", []string{"= (OP_ANY)"}},
		{"SELECT 1 BETWEEN 0 AND 2", []string{"BETWEEN (BETWEEN)"}},
		{"SELECT 'a' LIKE 'b'", []string{"~~ (LIKE)"}},
		{"SELECT 1 IS DISTINCT FROM 2, NULLIF(1, 2)", []string{"= (DISTINCT)", "= (NULLIF)"}},
		{"SELECT CASE 1 WHEN 1 THEN true END", []string{"= (CASE with an operand)"}},
		{"SELECT 1 IN (SELECT 1)", []string{"= (IN with a subquery)"}},
		{"SELECT 1 OPERATOR(pg_catalog.=) ANY (SELECT 1), 1 OPERATOR(pg_catalog.<) ALL (SELECT 2)", nil},
		{"SELECT 1 FROM pg_catalog.pg_class ORDER BY 1 USING <", []string{"< (ORDER BY ... USING)"}},
		{"BEGIN; SHOW search_path", nil},
	}
	for _, tt := range tests {
		got, err := unqualifiedOperators(tt.sql)
		if err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("unqualifiedOperators(%q) = %q, %v, want %q", tt.sql, got, err, tt.want)
		}
	}
}

// Each statement of a read that runs outside the transaction of a session,
// after a failed write or after a commit, names pg_catalog with each of its
// operators. The guard of the tests checks those that the integration tests
// send (guardTrips); this test checks them all without a server.
func TestReadsOutsideATransactionQualifyTheirOperators(t *testing.T) {
	t.Parallel()
	for name, sql := range map[string]string{
		"triggersSQL":         triggersSQL,
		"uniqueIndexSQL":      uniqueIndexSQL,
		"foreignKeyActionSQL": foreignKeyActionSQL,
		"selfNullKeysSQL":     selfNullKeysSQL,
		"currentStorageSQL":   currentStorageSQL,
		"statusSQL":           statusSQL,
		"eventTriggersSQL":    eventTriggersSQL,
	} {
		got, err := unqualifiedOperators(sql)
		if err != nil || len(got) > 0 {
			t.Errorf("%s names operators that the search path finds: %q, %v: write each as OPERATOR(pg_catalog.op) (ADR-0055)", name, got, err)
		}
	}
}
