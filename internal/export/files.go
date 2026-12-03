package export

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// staging holds the temporary files of a run, and the directories that it
// created, so that a failure can take them back.
type staging struct {
	dir string
	// created are the directories that the run created, in order.
	created []string
	// temps are the temporary files that have not moved into place.
	temps []string
	// list, when it is not nil, lists the entries of a directory in place of
	// os.ReadDir, so that a test can be a file system that stores names in
	// another form.
	list func(dir string) ([]fs.DirEntry, error)
}

// These modes are what a new file or directory asks for; the umask of the
// user takes its bits away, as for any file that the user creates.
var (
	newFile fs.FileMode = 0o666
	newDir  fs.FileMode = 0o777
)

// write writes the rows of every job to a temporary file in the directory
// of its file, and creates the directories that are missing. It creates
// every temporary file and checks the names that the file system stores
// (keptAsWritten) before it writes the rows of any table.
func (s *staging) write(ctx context.Context, db Database, jobs []*job) error {
	for _, j := range jobs {
		if err := s.mkdirs(filepath.Dir(j.path)); err != nil {
			return fmt.Errorf("create the directory of %s: %w", j.path, err)
		}
		if err := s.createTemp(j); err != nil {
			return err
		}
	}
	if err := s.keptAsWritten(jobs); err != nil {
		return err
	}
	for _, j := range jobs {
		if err := writeRows(ctx, db, j); err != nil {
			return err
		}
	}
	return nil
}

// mkdirs creates dir and its parents that are missing, and remembers each.
func (s *staging) mkdirs(dir string) error {
	var missing []string
	for d := dir; ; d = filepath.Dir(d) {
		fi, err := os.Stat(d)
		if err == nil {
			if !fi.IsDir() {
				return fmt.Errorf("%s is not a directory", d)
			}
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		missing = append(missing, d)
		if filepath.Dir(d) == d {
			break
		}
	}
	for _, d := range slices.Backward(missing) {
		if err := os.Mkdir(d, newDir); err != nil {
			return err
		}
		s.created = append(s.created, d)
	}
	return nil
}

// createTemp creates the temporary file of one job, empty, next to its file.
// The temporary file of a file that the export replaces is the owner's
// alone until its rows are written, when it takes the mode of that file
// (writeRows); a new one gets the mode that the umask gives.
func (s *staging) createTemp(j *job) (err error) {
	perm := newFile
	if j.replace {
		perm = 0o600
	}
	f, err := createTemp(filepath.Dir(j.path), filepath.Base(j.path), perm)
	if err != nil {
		return fmt.Errorf("write %s: %w", j.path, err)
	}
	j.tmp = f.Name()
	s.temps = append(s.temps, j.tmp)
	if err := f.Close(); err != nil {
		return fmt.Errorf("write %s: %w", j.path, err)
	}
	return nil
}

// writeRows writes the rows of one job into its temporary file. The
// temporary file of a file that the export replaces gets the mode of that
// file once its rows are written, so that a file that its owner may not
// write is replaced too, and keeps its mode.
func writeRows(ctx context.Context, db Database, j *job) (err error) {
	f, err := os.OpenFile(filepath.Clean(j.tmp), os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return fmt.Errorf("write %s: %w", j.path, err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("write %s: %w", j.path, closeErr)
		}
	}()
	j.rows, err = db.Write(ctx, f, j.req)
	if err != nil {
		return fmt.Errorf("export table %s into %s: %w", j.req.Table, j.path, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("write %s: %w", j.path, err)
	}
	if j.replace {
		if err := f.Chmod(j.mode); err != nil {
			return fmt.Errorf("write %s: %w", j.path, err)
		}
	}
	return nil
}

// keptAsWritten returns an error for each new CSV file of jobs whose path
// the file system stores in another Unicode normalization form than the
// export writes it, as a file system that stores names in the decomposed
// form does: a plan would read the file as a table of another name
// (ADR-0059). The name of a SQL file, which names its tables in its
// statements, means nothing. The check compares, with the names that each
// directory lists, the directories of each path and the temporary file of
// each job, whose name holds the name of the file. It lists each directory
// once, after every temporary file exists and before any row is written, so
// its cost grows with the number of the files, whatever the file system
// stores: names as they are written, in NFC, or in NFD.
func (s *staging) keptAsWritten(jobs []*job) error {
	listings := make(map[string]*listing)
	list := func(dir string) (*listing, error) {
		if l, ok := listings[dir]; ok {
			return l, nil
		}
		entries, err := s.readDir(dir)
		if err != nil {
			return nil, fmt.Errorf("read the directory %s: %w", dir, err)
		}
		l := &listing{names: make(map[string]bool, len(entries)), byFold: make(map[string]string, len(entries))}
		for _, e := range entries {
			l.names[e.Name()] = true
			l.byFold[fold(e.Name())] = e.Name()
		}
		listings[dir] = l
		return l, nil
	}
	var errs []error
	for _, j := range jobs {
		if j.replace || j.req.Format != declaration.CSV || isASCII(j.rel) {
			continue
		}
		parts := strings.Split(j.rel, "/")
		tmp := filepath.Base(j.tmp)
		prefix, suffix, _ := strings.Cut(tmp, parts[len(parts)-1])
		names := append(slices.Clone(parts[:len(parts)-1]), tmp)
		stored := make([]string, len(names))
		changed := false
		dir := s.dir
		for i, name := range names {
			l, err := list(dir)
			if err != nil {
				return err
			}
			stored[i] = name
			if other, ok := l.byFold[fold(name)]; ok && !l.names[name] {
				stored[i], changed = other, true
			}
			dir = filepath.Join(dir, name)
		}
		if !changed {
			continue
		}
		file := strings.TrimSuffix(strings.TrimPrefix(stored[len(stored)-1], prefix), suffix)
		stored[len(stored)-1] = file
		read := declaration.TableName{Schema: stored[0], Name: strings.TrimSuffix(file, ".csv")}
		errs = append(errs, fmt.Errorf("table %s cannot get a CSV file of its own here: the file system stores the name of %s in another Unicode normalization form, as %s, "+
			"so a plan would read the file as table %s, another table: export the table with --format sql, whose INSERT statements name the table; "+
			"a table without rows cannot be declared in a file on this file system, since a SQL file without INSERT statements declares nothing",
			plan.TableText(j.req.Table), quotePath(j.path), quotePath(filepath.Join(append([]string{s.dir}, stored...)...)), plan.TableText(read)))
	}
	return errors.Join(errs...)
}

// listing is the names that a directory lists, and each of them by its name
// as a file system that ignores case and the form of Unicode characters
// compares it (fold).
type listing struct {
	names  map[string]bool
	byFold map[string]string
}

// readDir lists the entries of dir, as os.ReadDir does, or as a test lists
// them.
func (s *staging) readDir(dir string) ([]fs.DirEntry, error) {
	if s.list != nil {
		return s.list(dir)
	}
	return os.ReadDir(dir)
}

// isASCII reports whether s holds ASCII characters alone, which every file
// system stores as they are written.
func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// createTemp creates a new file next to the file base in dir, with a name
// that starts with a dot, so that a plan never reads it.
func createTemp(dir, base string, perm fs.FileMode) (*os.File, error) {
	for range 10 {
		name := filepath.Join(dir, "."+base+"."+rand.Text()+".tmp")
		f, err := os.OpenFile(filepath.Clean(name), os.O_RDWR|os.O_CREATE|os.O_EXCL, perm)
		if !errors.Is(err, fs.ErrExist) {
			return f, err
		}
	}
	return nil, errors.New("no free name for a temporary file")
}

// move puts the temporary file of a job in place. The file that the
// declaration names is replaced by a rename. A new file is linked to its
// name, which fails when a file has appeared there since the checks: an
// export never replaces a file that the declaration does not name.
func (s *staging) move(j *job) error {
	if j.replace {
		if err := os.Rename(j.tmp, j.path); err != nil {
			return fmt.Errorf("write %s: %w", j.path, err)
		}
	} else {
		if err := os.Link(j.tmp, j.path); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("%s: a file appeared there while the export ran, and an export replaces only the file that declares a table: move the file, and export again", j.path)
			}
			return fmt.Errorf("write %s: %w", j.path, err)
		}
		// The rows are in place; the name that starts with a dot is left
		// only if it cannot be removed, and a plan never reads it.
		_ = os.Remove(j.tmp)
	}
	s.temps = slices.DeleteFunc(s.temps, func(t string) bool { return t == j.tmp })
	return nil
}

// discard removes the temporary files that have not moved into place, and
// the directories that the run created and left empty.
func (s *staging) discard() {
	for _, t := range s.temps {
		_ = os.Remove(t)
	}
	s.temps = nil
	for _, d := range slices.Backward(s.created) {
		// A directory that holds a file that moved into place stays.
		_ = os.Remove(d)
	}
}

// collisions returns an error for each pair of jobs whose files are one file
// on a file system that ignores case or the form of Unicode characters, for
// each pair of new files whose directories are one directory there, and for
// each new file whose path is such a file of the directory already. It
// compares names alone, so the result is the same on every file system: two
// directories that a file system that keeps such names apart holds become
// one once they are copied onto one that does not (ADR-0028).
func collisions(dir string, jobs []*job) []error {
	var errs []error
	seen := make(map[string]*job, len(jobs))
	dirs := make(map[string]firstInDir, len(jobs))
	for _, j := range jobs {
		k := fold(j.rel)
		if o, ok := seen[k]; ok {
			// Names in two forms print the same: the one that is not in NFC
			// shows its escapes, and the error says that they differ so.
			which := "which are one file on a file system that ignores case or the form of Unicode characters"
			if declaration.SameNFC(o.rel, j.rel) {
				which = "whose names differ only in their Unicode normalization form, and which are one file on a file system that normalizes names"
			}
			errs = append(errs, fmt.Errorf("tables %s and %s would be written to %s and %s, %s: export them into two directories, or rename one of them",
				plan.TableText(o.req.Table), plan.TableText(j.req.Table), quotePath(o.path), quotePath(j.path), which))
			continue
		}
		seen[k] = j
		if j.replace {
			// The file and its directories exist, and the directories of a new
			// file are compared with them (clash).
			continue
		}
		if err := sameDirectory(dir, dirs, j); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := clash(dir, j); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// firstInDir is a directory of the path of a new file, by its path relative to
// the data directory, with the job of the first new file that goes into it.
type firstInDir struct {
	rel string
	j   *job
}

// sameDirectory returns an error when a directory of the path of the new
// file of j, at any depth, differs from a directory of an earlier new file
// only in the case of its letters or in the form of its Unicode characters,
// which dirs holds by their names as a file system that ignores both compares
// them (fold). Such a file system makes the two directories one, so that a
// plan would read the file of one table as a table of the schema of the
// other. It records the directories of j that dirs lacks. The path of a new
// file is <schema>/<file>, so no new file stands where another new file has
// a directory, and the files are compared with each other alone
// (collisions).
func sameDirectory(dir string, dirs map[string]firstInDir, j *job) error {
	parts := strings.Split(j.rel, "/")
	for i := range len(parts) - 1 {
		rel := strings.Join(parts[:i+1], "/")
		k := fold(rel)
		o, ok := dirs[k]
		switch {
		case !ok:
			dirs[k] = firstInDir{rel: rel, j: j}
			continue
		case o.rel == rel:
			continue
		}
		which := "are one directory on a file system that ignores case or the form of Unicode characters"
		if declaration.SameNFC(o.rel, rel) {
			which = "differ only in their Unicode normalization form, and are one directory on a file system that normalizes names"
		}
		return fmt.Errorf("tables %s and %s would be written to %s and %s, whose directories %s and %s %s: export them into two data directories, or rename one of them",
			plan.TableText(o.j.req.Table), plan.TableText(j.req.Table), quotePath(o.j.path), quotePath(j.path),
			quotePath(filepath.Join(dir, filepath.FromSlash(o.rel))), quotePath(filepath.Join(dir, filepath.FromSlash(rel))), which)
	}
	return nil
}

// clash returns an error when the path of a new file names a file of the
// directory, or a part of it names an entry of the directory in another case
// or form. It compares the names that the directory lists, so the result is
// the same on every file system.
func clash(dir string, j *job) error {
	cur := dir
	parts := strings.Split(j.rel, "/")
	for i, part := range parts {
		entries, err := os.ReadDir(cur)
		if errors.Is(err, fs.ErrNotExist) {
			// Nothing of the path exists yet, so nothing can clash.
			return nil
		}
		if err != nil {
			return fmt.Errorf("read the directory %s: %w", cur, err)
		}
		exact := false
		for _, e := range entries {
			if e.Name() == part {
				exact = true
				if i < len(parts)-1 && !e.IsDir() {
					return fmt.Errorf("%s is not a directory, and table %s would be written into it: move the file, or export into another directory",
						filepath.Join(cur, part), j.req.Table)
				}
				continue
			}
			if declaration.SameNFC(e.Name(), part) {
				// The two names print the same: the one that is not in NFC
				// shows its escapes. Where the file system stores every name
				// in one form, no rename helps: for a file, a SQL file of the
				// table does, whose name means nothing; for a directory,
				// which a SQL file needs too, no format does.
				way := "export the table with --format sql, whose INSERT statements name the table; a table without rows cannot be declared in a file there"
				if i < len(parts)-1 {
					way = "no format helps either, since every file of the table goes into this directory: export into a directory on a file system that keeps names as they are written"
				}
				return fmt.Errorf("table %s would be written to %s, but %s exists, whose name differs from it only in its Unicode normalization form (%s), "+
					"and which is the same name on a file system that normalizes names: rename one of them, or export into another directory; "+
					"where the file system stores every name in one form, no rename helps: %s",
					plan.TableText(j.req.Table), quotePath(j.path), quotePath(filepath.Join(cur, e.Name())),
					declaration.Forms(e.Name(), "the directory", []string{part}, "the database"), way)
			}
			if fold(e.Name()) == fold(part) {
				return fmt.Errorf("table %s would be written to %s, but %s exists, which is the same name on a file system that ignores case or the form of Unicode characters: "+
					"rename one of them, or export into another directory", j.req.Table, j.path, filepath.Join(cur, e.Name()))
			}
		}
		switch {
		case !exact:
			return nil
		case i == len(parts)-1:
			return fmt.Errorf("%s: the file exists, and it does not declare table %s: move the file, or name it in the export of the tables that it declares", j.path, j.req.Table)
		}
		cur = filepath.Join(cur, part)
	}
	return nil
}

// quotePath returns a path as a message names it: as it is, or, when it is
// not in NFC, in double quotes with each character that NFC would replace as
// an escape, so that it shows apart from the path in NFC.
func quotePath(p string) string {
	if declaration.NotNFC(p) {
		return declaration.QuoteNFC(p)
	}
	return p
}

// fold returns s as a file system that ignores case and the form of Unicode
// characters compares it.
func fold(s string) string {
	return cases.Fold().String(norm.NFC.String(s))
}
