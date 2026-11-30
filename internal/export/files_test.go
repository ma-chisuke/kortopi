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
