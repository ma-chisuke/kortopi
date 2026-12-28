package postgres

import (
	"testing"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// TestVersionsGoneAdvice holds the advice of a read of the check of the
// versions that finds no top by its name (ADR-0090): the error of
// PostgreSQL does not tell which top it is, so the advice names the one top
// of the session, or every top as one of the tables.
func TestVersionsGoneAdvice(t *testing.T) {
	t.Parallel()

	b := versionSave{name: declaration.TableName{Schema: "app", Name: "b"}}
	c := versionSave{name: declaration.TableName{Schema: "shop", Name: "c"}}
	const find = ", among the triggers, the rules, and the constraint triggers of that table and of others, " +
		"and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it"
	for _, tt := range []struct {
		name string
		gone []versionSave
		want string
	}{
		{
			name: "one save", gone: []versionSave{b},
			want: "the read finds table app.b, the top of a tree whose rows the apply checks, by its name, and the transaction of the apply renamed the table, " +
				"moved it to another schema, or dropped it after its first write, as " + byTransaction + " can, " +
				"or it or another session renamed the schema of the table, so nothing was written: find what renames, moves, or drops table app.b, or renames schema app" + find,
		},
		{
			name: "two saves", gone: []versionSave{b, c},
			want: "the read finds the tables app.b and shop.c, the tops of the trees whose rows the apply checks, by their names, " +
				"and the transaction of the apply renamed one of them, moved it to another schema, or dropped it after its first write, as " + byTransaction + " can, " +
				"or it or another session renamed the schema of one of them, so nothing was written: " +
				"find what renames, moves, or drops one of the tables app.b and shop.c, or renames its schema" + find,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := versionsGoneAdvice(tt.gone); got != tt.want {
				t.Errorf("versionsGoneAdvice() =\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}

// TestVersionsAdvice holds the advice of an error of the save or of the read
// of the check of the versions that has no advice of its own (ADR-0090): it
// says what the statement reads, and advises running the apply again, or
// naming a top in allow_unplanned_changes, which cannot name one whose name
// holds a dot.
func TestVersionsAdvice(t *testing.T) {
	t.Parallel()

	b := versionSave{name: declaration.TableName{Schema: "app", Name: "b"}}
	c := versionSave{name: declaration.TableName{Schema: "shop", Name: "c"}}
	dot := versionSave{name: declaration.TableName{Schema: "app", Name: "d.e"}}
	const one = "it reads the tree of table app.b through the table, by its name, for the check of the rows that the plan does not show, " +
		"and the transaction of the apply or another session can have changed the table or its partitions since the apply began: run the apply again"
	const several = " through those tables, by their names, for the check of the rows that the plan does not show, " +
		"and the transaction of the apply or another session can have changed one of the tables or its partitions since the apply began: run the apply again"
	const setting = " in allow_unplanned_changes of data/kortopi.toml, which leaves its tree out of the check"
	s := &Session{dir: "data"}
	for _, tt := range []struct {
		name  string
		saves []versionSave
		want  string
	}{
		{name: "one save", saves: []versionSave{b}, want: one + ", or name the table" + setting},
		{
			name: "one save whose name holds a dot", saves: []versionSave{dot},
			want: "it reads the tree of table app.d.e through the table, by its name, for the check of the rows that the plan does not show, " +
				"and the transaction of the apply or another session can have changed the table or its partitions since the apply began: run the apply again",
		},
		{name: "two saves", saves: []versionSave{b, c}, want: "it reads the trees of the tables app.b and shop.c" + several + ", or name one of them" + setting},
		{
			name: "two saves, one of whose names holds a dot", saves: []versionSave{dot, c},
			want: "it reads the trees of the tables app.d.e and shop.c" + several + ", or name table shop.c" + setting,
		},
		{
			name: "three saves, one of whose names holds a dot", saves: []versionSave{b, dot, c},
			want: "it reads the trees of the tables app.b, app.d.e, and shop.c" + several + ", or name one of the tables app.b and shop.c" + setting,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := s.versionsAdvice(tt.saves); got != tt.want {
				t.Errorf("versionsAdvice() =\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}
