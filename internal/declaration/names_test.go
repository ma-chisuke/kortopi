package declaration_test

import (
	"testing"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// The names of the tests in their two forms: ガス is U+30AC U+30B9 in NFC,
// and U+30AB U+3099 U+30B9 in NFD; デ is U+30C7 in NFC and U+30C6 U+3099 in
// NFD.
const (
	gasNFC = "\u30ac\u30b9"
	gasNFD = "\u30ab\u3099\u30b9"
	deNFC  = "\u30c7"
	deNFD  = "\u30c6\u3099"
)

// A name that is not in NFC is quoted with an escape for each character that
// NFC would replace; a name in NFC is quoted as strconv.Quote quotes it.
func TestQuoteName(t *testing.T) {
	t.Parallel()

	tests := []struct{ name, want string }{
		{gasNFC, `"` + gasNFC + `"`},
		{gasNFD, `"` + "\u30ab" + `\u3099` + "\u30b9" + `"`},
		{"\u212b", `"\u212b"`},
		{"a\"b", `"a\"b"`},
		{"e\u0301\"y", `"e\u0301\"y"`},
		// A combining mark that composes with nothing is in NFC.
		{"x\u0301", `"` + "x\u0301" + `"`},
		{"\xff", `"\xff"`},
	}
	for _, tt := range tests {
		if got := declaration.QuoteName(tt.name); got != tt.want {
			t.Errorf("QuoteName(%+q) = %s, want %s", tt.name, got, tt.want)
		}
	}
}

func TestSameNFC(t *testing.T) {
	t.Parallel()

	tests := []struct {
		a, b string
		want bool
	}{
		{gasNFD, gasNFC, true},
		{gasNFC, gasNFD, true},
		{gasNFC, gasNFC, false},
		{"\u212b", "\u00c5", true},
		{"Plan", "plan", false},
		{" " + gasNFD, gasNFC, false},
	}
	for _, tt := range tests {
		if got := declaration.SameNFC(tt.a, tt.b); got != tt.want {
			t.Errorf("SameNFC(%+q, %+q) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
	a, b := declaration.TableName{Schema: deNFD, Name: gasNFC}, declaration.TableName{Schema: deNFC, Name: gasNFC}
	if !a.SameNFC(b) || a.SameNFC(a) || a.SameNFC(declaration.TableName{Schema: deNFC, Name: "x"}) {
		t.Errorf("TableName.SameNFC() does not compare the schema and the name in NFC")
	}
}

// The forms of a message are those of the part of a table name that differs,
// so that a schema in NFC and a table in NFD do not make a name in neither
// form.
func TestTableForms(t *testing.T) {
	t.Parallel()

	name := func(schema, table string) declaration.TableName {
		return declaration.TableName{Schema: schema, Name: table}
	}
	tests := []struct {
		table declaration.TableName
		near  []declaration.TableName
		want  string
	}{
		{name(deNFC, gasNFD), []declaration.TableName{name(deNFC, gasNFC)}, "NFD in the file, NFC in the database"},
		{name(deNFD, gasNFC), []declaration.TableName{name(deNFC, gasNFC)}, "NFD in the file, NFC in the database"},
		{name(deNFD, gasNFD), []declaration.TableName{name(deNFC, gasNFC)}, "NFD in the file, NFC in the database"},
		{name(deNFC, gasNFD), []declaration.TableName{name(deNFD, gasNFC)}, "neither NFC nor NFD in the file, neither NFC nor NFD in the database"},
		{name("a", "\u212b"), []declaration.TableName{name("a", "\u00c5"), name("a", "A\u030a")}, "neither NFC nor NFD in the file, NFC or NFD in the database"},
	}
	for _, tt := range tests {
		if got := declaration.TableForms(tt.table, "the file", tt.near, "the database"); got != tt.want {
			t.Errorf("TableForms(%+q, %+q) = %q, want %q", tt.table, tt.near, got, tt.want)
		}
	}
}
