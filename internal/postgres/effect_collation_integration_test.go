//go:build integration

package postgres

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// A deletion follows a foreign key whose two columns have different
// collations by the collation by which the action ON DELETE of PostgreSQL
// finds the referencing rows, every action alike (issue 219): by the
// collation of the referenced column where that collation is
// nondeterministic, and by the one of the referencing column otherwise.
//
// The plan deletes the row a, or e, of k.cat. Row 1 of each referencing
// table holds the same value, which each collation takes for equal to it,
// and row 2 a value that only one of the two collations takes for equal to
// it: A beside a, or é beside e. The collation k.ci2 takes A for a, and
// k.ci1 takes é for e too. The tables of CASCADE, SET NULL, and SET DEFAULT
// hold both rows, and an apply deletes, checks its counts against the plan,
// and commits. The tables of NO ACTION and RESTRICT hold row 2 alone: the
// deletion fails where the plan counts the row, and commits where it does
// not. PostgreSQL 15 to 17 take a key whose columns have different
// collations where one is nondeterministic, and 18 refuses it; two
// deterministic collations, which every version takes, take the same values
// for equal.
func TestEffectsByTheCollationOfTheAction(t *testing.T) {
	const collations = `CREATE SCHEMA k;
		CREATE COLLATION k.ci1 (provider = icu, locale = 'und-u-ks-level1', deterministic = false);
		CREATE COLLATION k.ci2 (provider = icu, locale = 'und-u-ks-level2', deterministic = false);`
	type mix struct {
		name string
		// cat is the collation of k.cat.code, whose rows are cats, of which
		// the declaration holds keep; label is the collation of the
		// referencing columns.
		cat, label string
		cats, keep []string
		// rows are the values of rows 1 and 2 of a referencing table, of
		// which the action finds found.
		rows  [2]string
		found int
		// refusedSince is the first major version of PostgreSQL that refuses
		// the keys, or 0.
		refusedSince int
	}
	mixes := []mix{
		{
			name: "a referencing column with a nondeterministic collation, as in issue 219", cat: `"C"`, label: "k.ci2",
			cats: []string{"a", "A", "z"}, keep: []string{"A", "z"}, rows: [2]string{"a", "A"}, found: 2, refusedSince: 18,
		},
		{
			name: "a referenced column with a nondeterministic collation", cat: "k.ci2", label: `"C"`,
			cats: []string{"a", "z"}, keep: []string{"z"}, rows: [2]string{"a", "A"}, found: 2, refusedSince: 18,
		},
		{
			name: "a referenced column whose collation takes more values for equal", cat: "k.ci1", label: "k.ci2",
			cats: []string{"e", "z"}, keep: []string{"z"}, rows: [2]string{"e", "é"}, found: 2, refusedSince: 18,
		},
		{
			name: "a referencing column whose collation takes more values for equal", cat: "k.ci2", label: "k.ci1",
			cats: []string{"e", "é", "z"}, keep: []string{"é", "z"}, rows: [2]string{"e", "é"}, found: 1, refusedSince: 18,
		},
		{
			name: "two deterministic collations", cat: `"C"`, label: `"POSIX"`,
			cats: []string{"a", "A", "z"}, keep: []string{"A", "z"}, rows: [2]string{"a", "A"}, found: 1,
		},
	}
	// referencing returns a table of k.label with the column cat_code of the
	// collation of m, whose action ON DELETE is action, and its rows.
	referencing := func(m mix, name, action string, rows ...int) string {
		sql := "CREATE TABLE k." + name + " (id int PRIMARY KEY, cat_code text COLLATE " + m.label +
			" DEFAULT 'z' REFERENCES k.cat ON DELETE " + action + ");"
		for _, r := range rows {
			sql += fmt.Sprintf("INSERT INTO k.%s VALUES (%d, '%s');", name, r, m.rows[r-1])
		}
		return sql
	}
	values := func(vs []string) string {
		return "('" + strings.Join(vs, "'), ('") + "')"
	}
	files := func(m mix) map[string]string {
		return map[string]string{"k/cat.csv": "code\n" + strings.Join(m.keep, "\n") + "\n"}
	}
	const step = "k.cat 1 %s k.%s.%s_cat_code_fkey(cat_code) -> k.cat%s: %d"
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, m := range mixes {
				t.Run(m.name, func(t *testing.T) {
					if m.refusedSince != 0 && srv.Major >= m.refusedSince {
						t.Skipf("PostgreSQL %d refuses the keys", srv.Major)
					}
					cat := "CREATE TABLE k.cat (code text COLLATE " + m.cat + " PRIMARY KEY); INSERT INTO k.cat VALUES " + values(m.cats) + ";"
					t.Run("CASCADE, SET NULL, and SET DEFAULT", func(t *testing.T) {
						db := database(t, srv)
						db.Exec(t, collations+cat+referencing(m, "l_cascade", "CASCADE", 1, 2)+
							referencing(m, "l_set_null", "SET NULL", 1, 2)+referencing(m, "l_set_default", "SET DEFAULT", 1, 2))
						s := db.applySession(t, db.Config, writeFiles(t, files(m)))
						steps, conflicts := effectAndApply(t, db, s, []plan.DiffRequest{request(t, s, csvTable("k", "cat", "code"), nil, config.ModeSync)})
						checkLines(t, "steps", steps, []string{
							fmt.Sprintf(step, "CASCADE", "l_cascade", "l_cascade", "", m.found),
							fmt.Sprintf(step, "SET DEFAULT", "l_set_default", "l_set_default", " set cat_code", m.found),
							fmt.Sprintf(step, "SET NULL", "l_set_null", "l_set_null", " set cat_code", m.found),
						})
						checkLines(t, "conflicts", conflicts, nil)
						// The rows that the action finds are the first found.
						var cascaded, nulled, defaulted []string
						for r, v := range m.rows {
							id := r + 1
							if id > m.found {
								cascaded = append(cascaded, fmt.Sprintf("%d/%s", id, v))
								nulled = append(nulled, fmt.Sprintf("%d/%s", id, v))
								defaulted = append(defaulted, fmt.Sprintf("%d/%s", id, v))
								continue
							}
							nulled = append(nulled, fmt.Sprintf("%d/NULL", id))
							defaulted = append(defaulted, fmt.Sprintf("%d/z", id))
						}
						got := db.Query(t, `SELECT 'cascade ' || coalesce(string_agg(id || '/' || cat_code, ' ' ORDER BY id), '') FROM k.l_cascade
							UNION ALL SELECT 'set null ' || string_agg(id || '/' || coalesce(cat_code, 'NULL'), ' ' ORDER BY id) FROM k.l_set_null
							UNION ALL SELECT 'set default ' || string_agg(id || '/' || cat_code, ' ' ORDER BY id) FROM k.l_set_default`)
						want := [][]string{
							{"cascade " + strings.Join(cascaded, " ")},
							{"set null " + strings.Join(nulled, " ")}, {"set default " + strings.Join(defaulted, " ")},
						}
						if fmt.Sprint(got) != fmt.Sprint(want) {
							t.Errorf("rows after the apply: %v, want %v", got, want)
						}
					})
					for _, action := range []string{"NO ACTION", "RESTRICT"} {
						t.Run(action, func(t *testing.T) {
							db := database(t, srv)
							name := "l_" + strings.ToLower(strings.ReplaceAll(action, " ", "_"))
							db.Exec(t, collations+cat+referencing(m, name, action, 2))
							s := db.applySession(t, db.Config, writeFiles(t, files(m)))
							req := request(t, s, csvTable("k", "cat", "code"), nil, config.ModeSync)
							if m.found < 2 {
								// The action does not find row 2, and the deletion commits.
								steps, conflicts := effectAndApply(t, db, s, []plan.DiffRequest{req})
								checkLines(t, "steps", steps, nil)
								checkLines(t, "conflicts", conflicts, nil)
								return
							}
							before := dump(t, db, "k.cat", "k."+name)
							steps, conflicts := effectOf(t, s, []plan.DiffRequest{req})
							checkLines(t, "steps", steps, []string{fmt.Sprintf(step, action, name, name, "", 1)})
							checkLines(t, "conflicts", conflicts, nil)
							_, err := s.Delete(t.Context(), req)
							if err == nil {
								err = s.checkEffect(t.Context())
							}
							if err == nil {
								err = s.Commit(t.Context())
							}
							if err == nil || !strings.Contains(err.Error(), name+"_cat_code_fkey") {
								t.Errorf("apply: %v, want the error of the foreign key", err)
							}
							if err := s.Close(t.Context()); err != nil {
								t.Fatal(err)
							}
							if got := dump(t, db, "k.cat", "k."+name); !slices.Equal(got, before) {
								t.Errorf("rows: %v, want %v", got, before)
							}
						})
					}
				})
			}
		})
	}
}
