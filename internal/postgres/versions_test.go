package postgres

import (
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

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
// of the check of the versions that has no advice of its own (ADR-0090). An
// error of a resource of the server says what the statement holds, and
// advises giving the server what the message names, or naming the top in
// allow_unplanned_changes. Any other error says what the statement reads,
// and advises running the apply again, then finding what changes the table,
// or naming the top. The setting cannot name a top whose name holds a dot.
func TestVersionsAdvice(t *testing.T) {
	t.Parallel()

	b := versionSave{name: declaration.TableName{Schema: "app", Name: "b"}}
	c := versionSave{name: declaration.TableName{Schema: "shop", Name: "c"}}
	dot := versionSave{name: declaration.TableName{Schema: "app", Name: "d.e"}}
	other := &pgconn.PgError{Code: "42703", Message: "column t.tableoid does not exist"}
	tempFiles := &pgconn.PgError{Code: "53400", Message: `temporary file size exceeds "temp_file_limit" (256kB)`}
	disk := &pgconn.PgError{Code: "53100", Message: `could not write to file "base/pgsql_tmp/pgsql_tmp1.0": No space left on device`}
	memory := &pgconn.PgError{Code: "53200", Message: "out of memory"}
	locks := &pgconn.PgError{Code: "53200", Message: "out of shared memory", Hint: `You might need to increase "max_locks_per_transaction".`}
	const changed = ", for the check of the rows that the plan does not show, and the transaction of the apply or another session can have changed "
	const again = " since the apply began: run the apply again, and make schema changes before an apply, not while it runs; if it stops again, "
	const find = ", among the triggers, the rules, and the constraint triggers of that table and of others, " +
		"and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it"
	const one = "it reads the tree of table app.b through the table, by its name" + changed + "the table or its partitions" + again +
		"find what changes table app.b or its partitions" + find
	const several = " through those tables, by their names" + changed + "one of the tables or its partitions" + again
	const setting = " in allow_unplanned_changes of data/kortopi.toml"
	const its = ", which leaves its tree out of the check"
	const those = ", which leaves those trees out of the check"
	const saved = "it holds a row for each row of the tree of table app.b that the plan does not show, for the check of those rows, " +
		"so the room that it needs on the server grows with the tree: "
	const joined = " with the saved rows, a row for each row of the trees that the plan does not show, for the check of those rows, " +
		"so the room that it needs on the server grows with the trees: raise the limit that the message names"
	s := &Session{dir: "data"}
	for _, tt := range []struct {
		name  string
		saves []versionSave
		read  bool
		err   *pgconn.PgError
		want  string
	}{
		{name: "the save of a tree", saves: []versionSave{b}, err: other, want: one + ", or name the table" + setting + its},
		{name: "the read of a tree", saves: []versionSave{b}, read: true, err: other, want: one + ", or name the table" + setting + its},
		{
			name: "a tree whose name holds a dot", saves: []versionSave{dot}, err: other,
			want: "it reads the tree of table app.d.e through the table, by its name" + changed + "the table or its partitions" + again +
				"find what changes table app.d.e or its partitions" + find,
		},
		{
			name: "two trees", saves: []versionSave{b, c}, read: true, err: other,
			want: "it reads the trees of the tables app.b and shop.c" + several + "find what changes one of the tables app.b and shop.c or their partitions" + find +
				", or name one of them" + setting + its,
		},
		{
			name: "two trees, one of whose names holds a dot", saves: []versionSave{dot, c}, read: true, err: other,
			want: "it reads the trees of the tables app.d.e and shop.c" + several + "find what changes one of the tables app.d.e and shop.c or their partitions" + find +
				", or name table shop.c" + setting + its,
		},
		{
			name: "three trees, one of whose names holds a dot", saves: []versionSave{b, dot, c}, read: true, err: other,
			want: "it reads the trees of the tables app.b, app.d.e, and shop.c" + several +
				"find what changes one of the tables app.b, app.d.e, and shop.c or their partitions" + find + ", or name one of the tables app.b and shop.c" + setting + its,
		},
		{
			name: "the save of a tree, past temp_file_limit", saves: []versionSave{b}, err: tempFiles,
			want: saved + "raise the limit that the message names, or name the table" + setting + its,
		},
		{
			name: "the save of a tree, on a full disk", saves: []versionSave{b}, err: disk,
			want: saved + "free disk space on the server, or name the table" + setting + its,
		},
		{
			name: "the save of a tree, out of memory", saves: []versionSave{b}, err: memory,
			want: saved + "give the server more memory, or name the table" + setting + its,
		},
		{
			name: "the save of a tree, out of shared memory", saves: []versionSave{b}, err: locks,
			want: saved + "raise the setting that the hint names, or name the table" + setting + its,
		},
		{
			name: "the read of a tree, past temp_file_limit", saves: []versionSave{b}, read: true, err: tempFiles,
			want: "it joins the tree of table app.b with the saved rows, a row for each row of the tree that the plan does not show, for the check of those rows, " +
				"so the room that it needs on the server grows with the tree: raise the limit that the message names, or name the table" + setting + its,
		},
		{
			name: "the read of a tree whose name holds a dot, past temp_file_limit", saves: []versionSave{dot}, read: true, err: tempFiles,
			want: "it joins the tree of table app.d.e with the saved rows, a row for each row of the tree that the plan does not show, for the check of those rows, " +
				"so the room that it needs on the server grows with the tree: raise the limit that the message names",
		},
		{
			name: "the read of two trees, past temp_file_limit", saves: []versionSave{b, c}, read: true, err: tempFiles,
			want: "it joins the trees of the tables app.b and shop.c" + joined + ", or name the tables of the large trees among them" + setting + those,
		},
		{
			name: "the read of two trees, one of whose names holds a dot, past temp_file_limit", saves: []versionSave{dot, c}, read: true, err: tempFiles,
			want: "it joins the trees of the tables app.d.e and shop.c" + joined + ", or name table shop.c" + setting + " where its tree is large" + its,
		},
		{
			name: "the read of three trees, one of whose names holds a dot, past temp_file_limit", saves: []versionSave{b, dot, c}, read: true, err: tempFiles,
			want: "it joins the trees of the tables app.b, app.d.e, and shop.c" + joined + ", or name the tables of the large trees among app.b and shop.c" + setting + those,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := s.versionsAdvice(tt.saves, tt.read, tt.err); got != tt.want {
				t.Errorf("versionsAdvice() =\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}
