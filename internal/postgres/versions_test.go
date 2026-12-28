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
