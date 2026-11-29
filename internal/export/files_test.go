package export

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/text/unicode/norm"

	"github.com/ma-chisuke/kortopi/internal/declaration"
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
// stores names in the decomposed form does: a plan would read the file as a
// table that the database does not have (ADR-0059). ガス is U+30AC U+30B9 in
// NFC, and デ U+30C7.
func TestKeptAsWritten(t *testing.T) {
	t.Parallel()

	const schema, table = "\u30c7", "\u30ac\u30b9"
	// listed counts the directories that the check lists.
	listed := 0
	decomposed := func(dir string) ([]fs.DirEntry, error) {
		listed++
		entries, err := os.ReadDir(dir)
		out := make([]fs.DirEntry, len(entries))
		for i, e := range entries {
			out[i] = storedEntry{norm.NFD.String(e.Name())}
		}
		return out, err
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

	dir := t.TempDir()
	j := newJob(t, dir, schema, table, declaration.CSV)
	err := (&staging{dir: dir, list: decomposed}).keptAsWritten(j)
	want := "table " + schema + "." + table + " cannot get a CSV file of its own here: the file system stores the name of " + j.path + " in another Unicode normalization form, " +
		`as "` + dir + `/` + "\u30c6" + `\u3099/` + "\u30ab" + `\u3099` + "\u30b9" + `.csv", ` +
		`so a plan would read the file as table "` + "\u30c6" + `\u3099"."` + "\u30ab" + `\u3099` + "\u30b9" + `", which the database does not have: ` +
		"export the table with --format sql, whose INSERT statements name the table"
	if err == nil || err.Error() != filepath.FromSlash(want) {
		t.Errorf("keptAsWritten() = %v, want\n%s", err, want)
	}

	// A file system that keeps the names as they are written, a SQL file,
	// whose name means nothing, a file that the export replaces, and a name
	// of ASCII alone pass.
	if err := (&staging{dir: dir}).keptAsWritten(j); err != nil {
		t.Errorf("keptAsWritten() where names are kept = %v, want nil", err)
	}
	listed = 0
	sql := newJob(t, t.TempDir(), schema, table, declaration.SQL)
	replace := newJob(t, t.TempDir(), schema, table, declaration.CSV)
	replace.replace = true
	ascii := newJob(t, t.TempDir(), "app", "rooms", declaration.CSV)
	for _, j := range []*job{sql, replace, ascii} {
		if err := (&staging{dir: filepath.Dir(filepath.Dir(j.path)), list: decomposed}).keptAsWritten(j); err != nil {
			t.Errorf("keptAsWritten(%s) = %v, want nil", j.rel, err)
		}
	}
	if listed != 0 {
		t.Errorf("keptAsWritten() listed %d directories for files that it need not check, want none", listed)
	}
}
