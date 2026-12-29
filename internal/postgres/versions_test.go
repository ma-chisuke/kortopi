package postgres

import (
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// TestVersionsGoneAdvice holds the advice of a read of the check of the
// versions that finds no root by its name (ADR-0090, ADR-0091): the error
// of PostgreSQL does not tell which root it is, so the advice names the one
// root of the session, or every root as one of the tables.
func TestVersionsGoneAdvice(t *testing.T) {
	t.Parallel()

	b := versionRoot{name: declaration.TableName{Schema: "app", Name: "b_one"}}
	c := versionRoot{name: declaration.TableName{Schema: "shop", Name: "c"}}
	const find = ", among the triggers, the rules, and the constraint triggers of that table and of others, " +
		"and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it"
	for _, tt := range []struct {
		name string
		gone []versionRoot
		want string
	}{
		{
			name: "one root", gone: []versionRoot{b},
			want: "the read finds table app.b_one, a table whose rows the apply checks, by its name, and the transaction of the apply renamed the table, " +
				"moved it to another schema, or dropped it after its first write, as " + byTransaction + " can, " +
				"or it or another session renamed the schema of the table, so nothing was written: find what renames, moves, or drops table app.b_one, or renames schema app" + find,
		},
		{
			name: "two roots", gone: []versionRoot{b, c},
			want: "the read finds the tables app.b_one and shop.c, tables whose rows the apply checks, by their names, " +
				"and the transaction of the apply renamed one of them, moved it to another schema, or dropped it after its first write, as " + byTransaction + " can, " +
				"or it or another session renamed the schema of one of them, so nothing was written: " +
				"find what renames, moves, or drops one of the tables app.b_one and shop.c, or renames its schema" + find,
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
// of the check of the versions that has no advice of its own (ADR-0090,
// ADR-0091). An error of a resource of the server says what the statement
// holds, and advises giving the server what the message names, or naming the
// top of the tree in allow_unplanned_changes. Any other error says which
// roots the statement reads, and advises running the apply again, then
// finding what changes them, or naming the top. The setting cannot name a
// top whose name holds a dot. A tree whose one root is its top names it as
// "the table".
func TestVersionsAdvice(t *testing.T) {
	t.Parallel()

	tree := func(schema, name string, roots ...string) versionSave {
		top := declaration.TableName{Schema: schema, Name: name}
		v := versionSave{name: top}
		if len(roots) == 0 {
			roots = []string{name}
		}
		for _, r := range roots {
			v.roots = append(v.roots, versionRoot{name: declaration.TableName{Schema: schema, Name: r}})
		}
		return v
	}
	b, c, dot := tree("app", "b"), tree("shop", "c"), tree("app", "d.e")
	parts := tree("app", "b", "b_one", "b_three")
	other := &pgconn.PgError{Code: "42703", Message: "column t.tableoid does not exist"}
	tempFiles := &pgconn.PgError{Code: "53400", Message: `temporary file size exceeds "temp_file_limit" (256kB)`}
	disk := &pgconn.PgError{Code: "53100", Message: `could not write to file "base/pgsql_tmp/pgsql_tmp1.0": No space left on device`}
	memory := &pgconn.PgError{Code: "53200", Message: "out of memory"}
	locks := &pgconn.PgError{Code: "53200", Message: "out of shared memory", Hint: `You might need to increase "max_locks_per_transaction".`}
	const changed = ", for the check of the rows that the plan does not show, and the transaction of the apply or another session can have changed "
	const again = " since the apply began: run the apply again, and make schema changes before an apply, not while it runs; if it stops again, "
	const find = ", among the triggers, the rules, and the constraint triggers of that table and of others, " +
		"and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it"
	const one = "it reads table app.b, by its name" + changed + "the table or its partitions" + again + "find what changes table app.b or its partitions" + find
	const several = ", by their names" + changed + "one of the tables or its partitions" + again
	const setting = " in allow_unplanned_changes of data/kortopi.toml"
	const its = ", which leaves its tree out of the check"
	const those = ", which leaves those trees out of the check"
	const saved = "it holds a row for each row of table app.b that the plan does not show, for the check of those rows, " +
		"so the room that it needs on the server grows with the table: "
	const read = " with the saved rows, a row for each row of those tables that the plan does not show, for the check of those rows, " +
		"so the room that it needs on the server grows with those tables: raise the limit that the message names"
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
			name: "the read of a tree whose roots are two of its partitions", saves: []versionSave{parts}, read: true, err: other,
			want: "it reads the tables app.b_one and app.b_three" + several + "find what changes one of the tables app.b_one and app.b_three or their partitions" + find +
				", or name table app.b" + setting + its,
		},
		{
			name: "a tree whose name holds a dot", saves: []versionSave{dot}, err: other,
			want: "it reads table app.d.e, by its name" + changed + "the table or its partitions" + again + "find what changes table app.d.e or its partitions" + find,
		},
		{
			name: "two trees", saves: []versionSave{b, c}, read: true, err: other,
			want: "it reads the tables app.b and shop.c" + several + "find what changes one of the tables app.b and shop.c or their partitions" + find +
				", or name one of them" + setting + its,
		},
		{
			name: "two trees, one of which has two roots", saves: []versionSave{parts, c}, read: true, err: other,
			want: "it reads the tables app.b_one, app.b_three, and shop.c" + several +
				"find what changes one of the tables app.b_one, app.b_three, and shop.c or their partitions" + find + ", or name one of the tables app.b and shop.c" + setting + its,
		},
		{
			name: "two trees, one of whose names holds a dot", saves: []versionSave{dot, c}, read: true, err: other,
			want: "it reads the tables app.d.e and shop.c" + several + "find what changes one of the tables app.d.e and shop.c or their partitions" + find +
				", or name table shop.c" + setting + its,
		},
		{
			name: "three trees, one of whose names holds a dot", saves: []versionSave{b, dot, c}, read: true, err: other,
			want: "it reads the tables app.b, app.d.e, and shop.c" + several +
				"find what changes one of the tables app.b, app.d.e, and shop.c or their partitions" + find + ", or name one of the tables app.b and shop.c" + setting + its,
		},
		{
			name: "the save of a tree, past temp_file_limit", saves: []versionSave{b}, err: tempFiles,
			want: saved + "raise the limit that the message names, or name the table" + setting + its,
		},
		{
			name: "the save of a tree whose roots are two of its partitions, past temp_file_limit", saves: []versionSave{parts}, err: tempFiles,
			want: "it holds a row for each row of the tables app.b_one and app.b_three that the plan does not show, for the check of those rows, " +
				"so the room that it needs on the server grows with those tables: raise the limit that the message names, or name table app.b" + setting + its,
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
			want: "it reads table app.b with the saved rows, a row for each row of the table that the plan does not show, for the check of those rows, " +
				"so the room that it needs on the server grows with the table: raise the limit that the message names, or name the table" + setting + its,
		},
		{
			name: "the read of a tree whose name holds a dot, past temp_file_limit", saves: []versionSave{dot}, read: true, err: tempFiles,
			want: "it reads table app.d.e with the saved rows, a row for each row of the table that the plan does not show, for the check of those rows, " +
				"so the room that it needs on the server grows with the table: raise the limit that the message names",
		},
		{
			name: "the read of two trees, past temp_file_limit", saves: []versionSave{b, c}, read: true, err: tempFiles,
			want: "it reads the tables app.b and shop.c" + read + ", or name the tables of the large trees among them" + setting + those,
		},
		{
			name: "the read of two trees, one of which has two roots, past temp_file_limit", saves: []versionSave{parts, c}, read: true, err: tempFiles,
			want: "it reads the tables app.b_one, app.b_three, and shop.c" + read + ", or name the tables of the large trees among app.b and shop.c" + setting + those,
		},
		{
			name: "the read of two trees, one of whose names holds a dot, past temp_file_limit", saves: []versionSave{dot, c}, read: true, err: tempFiles,
			want: "it reads the tables app.d.e and shop.c" + read + ", or name table shop.c" + setting + " where its tree is large" + its,
		},
		{
			name: "the read of three trees, one of whose names holds a dot, past temp_file_limit", saves: []versionSave{b, dot, c}, read: true, err: tempFiles,
			want: "it reads the tables app.b, app.d.e, and shop.c" + read + ", or name the tables of the large trees among app.b and shop.c" + setting + those,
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

// TestVersionsReading holds the read of the result of versionsSQL: the six
// numbers of each save, the roots whose names find other tables, by their
// numbers, and the relations of the scanned part, by their OIDs, each joined
// by commas, and an error for a row of another shape.
func TestVersionsReading(t *testing.T) {
	t.Parallel()

	one := versionRoot{oid: 11, name: declaration.TableName{Schema: "app", Name: "b_one"}}
	three := versionRoot{oid: 13, name: declaration.TableName{Schema: "app", Name: "b_three"}}
	saves := []versionSave{{top: 10, partitioned: true, roots: []versionRoot{one, three}}, {top: 20, roots: []versionRoot{{oid: 20}}}}
	row := func(fields ...string) [][]byte {
		out := make([][]byte, len(fields))
		for i, f := range fields {
			if f != "NULL" {
				out[i] = []byte(f)
			}
		}
		return out
	}
	r := versionsReading{saves: saves}
	r.read(&pgconn.Result{Rows: [][][]byte{
		row("0", "1", "2", "3", "4", "5", "6", "1", "11,13,14"),
		row("1", "0", "0", "0", "0", "0", "0", "", "NULL"),
	}})
	if r.err != nil {
		t.Fatal(r.err)
	}
	got := r.out[10]
	if got.written != 1 || got.rewritten != 2 || got.updated != 3 || got.deleted != 4 || got.relations != 5 || got.attached != 6 || !got.partitioned ||
		len(got.scanned) != 3 || !got.scanned[11] || !got.scanned[13] || !got.scanned[14] {
		t.Errorf("the count of the first save = %+v", got)
	}
	if got := r.out[20]; got.fails() || len(got.scanned) != 0 || got.partitioned {
		t.Errorf("the count of the second save = %+v, want nothing", got)
	}
	if len(r.replaced) != 1 || r.replaced[0] != three {
		t.Errorf("replaced = %+v, want app.b_three", r.replaced)
	}
	for _, bad := range [][][]byte{
		row("0", "1", "2", "3", "4", "5", "6", ""),
		row("2", "0", "0", "0", "0", "0", "0", "", ""),
		row("0", "0", "0", "0", "0", "0", "0", "2", ""),
		row("0", "0", "0", "0", "0", "0", "0", "", "x"),
	} {
		r := versionsReading{saves: saves}
		r.read(&pgconn.Result{Rows: [][][]byte{bad}})
		if r.err == nil {
			t.Errorf("read(%q) gave no error", bad)
		}
	}
}
