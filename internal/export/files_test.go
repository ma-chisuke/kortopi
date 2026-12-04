package export

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/text/unicode/norm"

	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// storedEntry is an entry of a directory as a file system that stores names
// in another form lists it.
type storedEntry struct{ name string }

func (e storedEntry) Name() string               { return e.name }
func (e storedEntry) IsDir() bool                { return false }
func (e storedEntry) Type() fs.FileMode          { return 0 }
func (e storedEntry) Info() (fs.FileInfo, error) { return nil, errors.New("no info") }

// An export stops before it writes a row when the file system stores the
// name of a new CSV file in another Unicode normalization form, as one that
// stores names in the decomposed form, or in the composed form, does: a plan
// would read the file as a table of another name (ADR-0059). The check lists
// each directory once, whatever the number of the files. ガス is U+30AC
// U+30B9 in NFC, and デ U+30C7.
func TestKeptAsWritten(t *testing.T) {
	t.Parallel()

	const schema, table = "\u30c7", "\u30ac\u30b9"
	// listed counts the directories that the check lists.
	var listed atomic.Int32
	storing := func(form norm.Form) func(string) ([]fs.DirEntry, error) {
		return func(dir string) ([]fs.DirEntry, error) {
			listed.Add(1)
			entries, err := os.ReadDir(dir)
			out := make([]fs.DirEntry, len(entries))
			for i, e := range entries {
				out[i] = storedEntry{form.String(e.Name())}
			}
			return out, err
		}
	}
	newJob := func(t *testing.T, dir, schema, table string, format declaration.Format) *job {
		t.Helper()
		rel := schema + "/" + table + ".csv"
		j := &job{req: Request{Table: declaration.TableName{Schema: schema, Name: table}, Format: format}, rel: rel, path: filepath.Join(dir, schema, table+".csv")}
		if err := os.MkdirAll(filepath.Dir(j.path), 0o750); err != nil {
			t.Fatal(err)
		}
		f, err := createTemp(filepath.Dir(j.path), filepath.Base(j.path), 0o600)
		if err != nil {
			t.Fatal(err)
		}
		j.tmp = f.Name()
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		return j
	}
	wantErr := func(dir, table, storedSchema, storedTable string) string {
		return "table " + schema + "." + table + " cannot get a CSV file of its own here: the file system stores the name of " +
			filepath.Join(dir, schema, table+".csv") + " in another Unicode normalization form, " +
			`as "` + dir + `/` + storedSchema + `/` + storedTable + `.csv", ` +
			`so a plan would read the file as table "` + storedSchema + `"."` + storedTable + `", another table: ` +
			"export the table with --format sql, whose INSERT statements name the table; " +
			"a table without rows cannot be declared in a file on this file system, since a SQL file without INSERT statements declares nothing"
	}

	// Three tables of one schema on a file system that stores names
	// decomposed: an error for each, and two listings in all.
	dir := t.TempDir()
	jobs := []*job{newJob(t, dir, schema, table, declaration.CSV), newJob(t, dir, schema, table+"2", declaration.CSV), newJob(t, dir, schema, table+"3", declaration.CSV)}
	listed.Store(0)
	err := (&staging{dir: dir, list: storing(norm.NFD)}).keptAsWritten(jobs)
	storedSchema, storedTable := "\u30c6"+`\u3099`, "\u30ab"+`\u3099`+"\u30b9"
	want := wantErr(dir, table, storedSchema, storedTable) + "\n" +
		wantErr(dir, table+"2", storedSchema, storedTable+"2") + "\n" +
		wantErr(dir, table+"3", storedSchema, storedTable+"3")
	if err == nil || err.Error() != filepath.FromSlash(want) {
		t.Errorf("keptAsWritten() = %v, want\n%s", err, want)
	}
	if n := listed.Load(); n != 2 {
		t.Errorf("keptAsWritten() listed %d directories, want each of the two once", n)
	}

	// A table whose name is in NFD, on a file system that stores names
	// composed.
	composed := t.TempDir()
	nfd := newJob(t, composed, "app", "\u30ab\u3099\u30b9", declaration.CSV)
	err = (&staging{dir: composed, list: storing(norm.NFC)}).keptAsWritten([]*job{nfd})
	want = `table app."` + "\u30ab" + `\u3099` + "\u30b9" + `" cannot get a CSV file of its own here: the file system stores the name of "` +
		composed + "/app/" + "\u30ab" + `\u3099` + "\u30b9" + `.csv" in another Unicode normalization form, as ` +
		filepath.Join(composed, "app", table+".csv") + ", so a plan would read the file as table app." + table + ", another table: " +
		"export the table with --format sql, whose INSERT statements name the table; " +
		"a table without rows cannot be declared in a file on this file system, since a SQL file without INSERT statements declares nothing"
	if err == nil || err.Error() != want {
		t.Errorf("keptAsWritten() of a name in NFD = %v, want\n%s", err, want)
	}

	// A file system that keeps the names as they are written, a SQL file,
	// whose name means nothing, a file that the export replaces, and a name
	// of ASCII alone pass.
	if err := (&staging{dir: dir}).keptAsWritten(jobs); err != nil {
		t.Errorf("keptAsWritten() where names are kept = %v, want nil", err)
	}
	listed.Store(0)
	sql := newJob(t, t.TempDir(), schema, table, declaration.SQL)
	replace := newJob(t, t.TempDir(), schema, table, declaration.CSV)
	replace.replace = true
	ascii := newJob(t, t.TempDir(), "app", "rooms", declaration.CSV)
	for _, j := range []*job{sql, replace, ascii} {
		if err := (&staging{dir: filepath.Dir(filepath.Dir(j.path)), list: storing(norm.NFD)}).keptAsWritten([]*job{j}); err != nil {
			t.Errorf("keptAsWritten(%s) = %v, want nil", j.rel, err)
		}
	}
	if n := listed.Load(); n != 0 {
		t.Errorf("keptAsWritten() listed %d directories for files that it need not check, want none", n)
	}
}

// Two new files whose directories differ only in the case of their letters,
// or only in the form of their Unicode characters, at any depth, are an error
// for the later of the two, which names both tables and both directories, on
// every file system: the check compares the names, and creates nothing.
// Directories that differ otherwise, and two files of one directory, pass. A
// declared file, which the export replaces, exists with its directories,
// which the check of the directory on disk compares (clash). ガス is U+30AC
// U+30B9 in NFC.
func TestCollisionsOfDirectories(t *testing.T) {
	t.Parallel()

	newJob := func(dir, rel string) *job {
		parts := strings.Split(rel, "/")
		name := declaration.TableName{Schema: parts[len(parts)-2], Name: strings.TrimSuffix(parts[len(parts)-1], ".csv")}
		return &job{req: Request{Table: name, Format: declaration.CSV}, rel: rel, path: filepath.Join(dir, filepath.FromSlash(rel))}
	}
	const byCase = "are one directory on a file system that ignores case or the form of Unicode characters: export them into two data directories, or rename one of them"
	tests := []struct {
		name string
		rels []string
		// want is the errors, with DIR for the data directory.
		want []string
	}{
		{
			name: "two schemas in two cases",
			rels: []string{"Foo/a.csv", "foo/b.csv"},
			want: []string{"tables Foo.a and foo.b would be written to DIR/Foo/a.csv and DIR/foo/b.csv, whose directories DIR/Foo and DIR/foo " + byCase},
		},
		{
			// Each later file names the first file of the directory.
			name: "three files in two cases",
			rels: []string{"Foo/a.csv", "foo/b.csv", "foo/c.csv"},
			want: []string{
				"tables Foo.a and foo.b would be written to DIR/Foo/a.csv and DIR/foo/b.csv, whose directories DIR/Foo and DIR/foo " + byCase,
				"tables Foo.a and foo.c would be written to DIR/Foo/a.csv and DIR/foo/c.csv, whose directories DIR/Foo and DIR/foo " + byCase,
			},
		},
		{
			// The name in NFD shows its escape (ADR-0059).
			name: "two forms of one name",
			rels: []string{"\u30ab\u3099\u30b9/b.csv", "\u30ac\u30b9/a.csv"},
			want: []string{`tables "` + "\u30ab" + `\u3099` + "\u30b9" + `".b and ` + "\u30ac\u30b9" + `.a would be written to "DIR/` + "\u30ab" + `\u3099` + "\u30b9" + `/b.csv" and DIR/` + "\u30ac\u30b9" + "/a.csv, " +
				`whose directories "DIR/` + "\u30ab" + `\u3099` + "\u30b9" + `" and DIR/` + "\u30ac\u30b9" + " differ only in their Unicode normalization form, " +
				"and are one directory on a file system that normalizes names: export them into two data directories, or rename one of them"},
		},
		{
			// Case and form at once are named as case.
			name: "two cases and two forms of one name",
			rels: []string{"Cafe\u0301/a.csv", "café/b.csv"},
			want: []string{`tables "Cafe\u0301".a and ` + "café.b" + ` would be written to "DIR/Cafe\u0301/a.csv" and ` + "DIR/café/b.csv" + `, ` +
				`whose directories "DIR/Cafe\u0301" and ` + "DIR/café " + byCase},
		},
		{
			// A directory below another, which no new file has today.
			name: "two directories in two cases below one",
			rels: []string{"s/Sub/a.csv", "s/sub/b.csv"},
			want: []string{"tables Sub.a and sub.b would be written to DIR/s/Sub/a.csv and DIR/s/sub/b.csv, whose directories DIR/s/Sub and DIR/s/sub " + byCase},
		},
		{name: "two files of one directory", rels: []string{"Foo/a.csv", "Foo/b.csv"}},
		{name: "two directories that differ otherwise", rels: []string{"foo/a.csv", "fob/b.csv", "foo\u0301/c.csv", "f\u00f6o/d.csv"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			jobs := make([]*job, len(tt.rels))
			for i, rel := range tt.rels {
				jobs[i] = newJob(dir, rel)
			}
			var got []string
			for _, err := range collisions(dir, jobs) {
				got = append(got, err.Error())
			}
			var want []string
			for _, w := range tt.want {
				want = append(want, strings.ReplaceAll(filepath.FromSlash(w), "DIR", dir))
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("collisions() =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
				t.Errorf("collisions() left %v, %v in the data directory, want nothing", entries, err)
			}
		})
	}

	// A declared file in one case and a new file whose directory is in
	// another: the directory exists, and the error is that of the directory.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "Foo"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Foo", "a.csv"), []byte("id\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	declared := newJob(dir, "Foo/a.csv")
	declared.replace = true
	errs := collisions(dir, []*job{declared, newJob(dir, "foo/b.csv")})
	want := "table foo.b would be written to " + filepath.Join(dir, "foo", "b.csv") + ", but " + filepath.Join(dir, "Foo") +
		" exists, which is the same name on a file system that ignores case or the form of Unicode characters: rename one of them, or export into another directory"
	if len(errs) != 1 || errs[0].Error() != want {
		t.Errorf("collisions() with a declared file = %v, want\n%s", errs, want)
	}
}

// An export onto a file system that stores names decomposed stops before it
// reads or writes a row of any table, also of a table whose name is ASCII
// alone, and leaves nothing behind: the check of the stored names comes
// after every temporary file exists and before the first row (ADR-0059).
// ガス is U+30AC U+30B9 in NFC.
func TestRunStopsOnANameStoredInAnotherForm(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"app/kept.csv": "id\n"})
	before := listFiles(t, dir)
	db := &fakeDB{infos: map[declaration.TableName]plan.TableInfo{tn("app.rooms"): table("id"), tn("s.\u30ac\u30b9"): table("id")}}
	decomposed := func(d string) ([]fs.DirEntry, error) {
		entries, err := os.ReadDir(d)
		out := make([]fs.DirEntry, len(entries))
		for i, e := range entries {
			out[i] = storedEntry{norm.NFD.String(e.Name())}
		}
		return out, err
	}
	opts := Options{Tables: []declaration.TableName{tn("app.rooms"), tn("s.\u30ac\u30b9")}, Format: declaration.CSV, list: decomposed}
	r, err := Run(t.Context(), &declaration.Declaration{Dir: dir}, nil, db, opts, io.Discard)
	want := "table s.\u30ac\u30b9 cannot get a CSV file of its own here"
	if err == nil || !strings.HasPrefix(err.Error(), want) || !strings.HasSuffix(err.Error(), "\nno file was written") || r != nil {
		t.Errorf("Run() = %+v, %v, want an error that starts with %q and ends with no file was written", r, err, want)
	}
	if len(db.requests) != 0 {
		t.Errorf("Run() read the rows of %d tables, want none", len(db.requests))
	}
	if got := listFiles(t, dir); !reflect.DeepEqual(got, before) {
		t.Errorf("files =\n%v\nwant them unchanged:\n%v", got, before)
	}
	for _, d := range []string{"s", "app"} {
		entries, err := os.ReadDir(filepath.Join(dir, d))
		if d == "s" && !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the directory s is left, with %v", entries)
		}
		if d == "app" && (err != nil || len(entries) != 1) {
			t.Errorf("the directory app holds %v, %v, want kept.csv alone", entries, err)
		}
	}
}
