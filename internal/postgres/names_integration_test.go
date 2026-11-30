//go:build integration

package postgres

import (
	"context"
	"reflect"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// The names of the tests in two Unicode normalization forms: ガス is U+30AC
// U+30B9 in NFC, and U+30AB U+3099 U+30B9 in NFD; デ is U+30C7 in NFC, and
// U+30C6 U+3099 in NFD.
const (
	gasNFC = "\u30ac\u30b9"
	gasNFD = "\u30ab\u3099\u30b9"
	deNFC  = "\u30c7"
	deNFD  = "\u30c6\u3099"
	gaNFC  = "\u30ac"
	gaNFD  = "\u30ab\u3099"
)

// A name that the database lacks, but that equals a name of the database
// once both are in NFC, names that table or schema, for Describe, the
// schemas of an export, and the tables of allow_unplanned_changes, in both
// directions: a name in NFD for a name in NFC, and the other way round
// (ADR-0059). Neither name is taken for the other.
func TestNamesInAnotherForm(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, `CREATE SCHEMA "`+deNFC+`";
				CREATE TABLE "`+deNFC+`"."`+gasNFC+`" (id integer);
				CREATE SCHEMA s;
				CREATE TABLE s."`+gasNFD+`" (id integer);
				CREATE SCHEMA "`+gaNFC+`"; CREATE TABLE "`+gaNFC+`".t (id integer); CREATE SCHEMA "`+gaNFD+`";`)
			s := db.session(t, t.TempDir())
			name := func(schema, table string) declaration.TableName {
				return declaration.TableName{Schema: schema, Name: table}
			}
			want := map[declaration.TableName]plan.TableInfo{
				name(deNFC, gasNFD):     {NearNames: []declaration.TableName{name(deNFC, gasNFC)}},
				name(deNFD, gasNFC):     {NearNames: []declaration.TableName{name(deNFC, gasNFC)}},
				name(deNFD, gasNFD):     {NearNames: []declaration.TableName{name(deNFC, gasNFC)}},
				name(deNFD, "nothing"):  {NearSchemas: []string{deNFC}},
				name("s", gasNFC):       {NearNames: []declaration.TableName{name("s", gasNFD)}},
				name("S", gasNFC):       {NearNames: []declaration.TableName{name("s", gasNFD)}},
				name(deNFC, "new"):      {},
				name("s", gasNFD):       {Exists: true, Columns: []plan.ColumnInfo{{Name: "id"}}},
				name(deNFC, gasNFC+"x"): {},
				// Both forms of a schema exist, and the one that is named lacks
				// the table that the other has: a mistake, not a table that waits.
				name(gaNFD, "t"):   {NearNames: []declaration.TableName{name(gaNFC, "t")}},
				name(gaNFD, "new"): {},
			}
			names := make([]declaration.TableName, 0, len(want))
			for n := range want {
				names = append(names, n)
			}
			got, err := s.Describe(t.Context(), names)
			if err != nil {
				t.Fatal(err)
			}
			for n, w := range want {
				if g := got[n]; !reflect.DeepEqual(g, w) {
					t.Errorf("Describe(%+q):\ngot  %+v\nwant %+v", n, g, w)
				}
			}

			_, err = s.Tables(t.Context(), []string{deNFD})
			wantErr := `schema "` + "\u30c6" + `\u3099" does not exist in database "` + db.Name + `", but schema "` + deNFC + `" does, ` +
				`whose name differs only in its Unicode normalization form (NFD in --schema, NFC in the database): name the schema as the database has it`
			if err == nil || err.Error() != wantErr {
				t.Errorf("Tables(%+q) = %v, want\n%s", deNFD, err, wantErr)
			}

			// A name that exists comes first, so that the index of a missing name
			// among the missing names differs from its index among all names.
			unplanned, err := s.Unplanned(t.Context(), []declaration.TableName{name("s", gasNFD), name(deNFC, gasNFD), name("s", gasNFC), name("s", "nothing")})
			if err != nil {
				t.Fatal(err)
			}
			wantUnplanned := []plan.UnplannedTable{
				{Name: name("s", gasNFD)},
				{Name: name(deNFC, gasNFD), Missing: true, Near: []declaration.TableName{name(deNFC, gasNFC)}},
				{Name: name("s", gasNFC), Missing: true, Near: []declaration.TableName{name("s", gasNFD)}},
				{Name: name("s", "nothing"), Missing: true},
			}
			if !reflect.DeepEqual(unplanned, wantUnplanned) {
				t.Errorf("Unplanned() =\n%+v\nwant\n%+v", unplanned, wantUnplanned)
			}
		})
	}
}

// PostgreSQL normalizes text only in a database in UTF8. In another
// encoding, such as SQL_ASCII, the names are compared as they are, and the
// lookups of names in another form find nothing, without an error: a name in
// another case is still found.
func TestNamesInAnotherFormInSQLASCII(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			db := testDB{srv.DatabaseWith(t, "ENCODING 'SQL_ASCII' LC_COLLATE 'C' LC_CTYPE 'C' TEMPLATE template0")}
			db.Exec(t, `CREATE SCHEMA s; CREATE TABLE s."`+gasNFC+`" (id integer); CREATE TABLE s.plan (id integer);`)
			s, err := ConnectConfig(t.Context(), db.Config, Options{Dir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close(context.Background()) }()
			name := func(schema, table string) declaration.TableName {
				return declaration.TableName{Schema: schema, Name: table}
			}
			got, err := s.Describe(t.Context(), []declaration.TableName{name("s", gasNFD), name("s", "Plan")})
			if err != nil {
				t.Fatal(err)
			}
			want := map[declaration.TableName]plan.TableInfo{
				name("s", gasNFD): {},
				name("s", "Plan"): {NearNames: []declaration.TableName{name("s", "plan")}},
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Describe() =\n%+v\nwant\n%+v", got, want)
			}
			if _, err := s.Tables(t.Context(), []string{deNFD}); err == nil || err.Error() != `schema "`+"\u30c6"+`\u3099" does not exist in database "`+db.Name+`"` {
				t.Errorf("Tables(%+q) = %v", deNFD, err)
			}
			if u, err := s.Unplanned(t.Context(), []declaration.TableName{name("s", gasNFD)}); err != nil || !reflect.DeepEqual(u, []plan.UnplannedTable{{Name: name("s", gasNFD), Missing: true}}) {
				t.Errorf("Unplanned() = %+v, %v", u, err)
			}
		})
	}
}
