package export

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// fakeDB is a Database whose tables are its infos. Write writes one line that
// names the request, and records it.
type fakeDB struct {
	infos map[declaration.TableName]plan.TableInfo
	// empty names schemas that exist and hold no table.
	empty []string
	// failWrite makes Write fail for this table, after it wrote a part.
	failWrite declaration.TableName
	// rows overrides the number of rows of a table, which is otherwise the
	// number of its columns.
	rows map[declaration.TableName]int
	// onWrite runs before Write writes a table.
	onWrite func(Request)

	requests []Request
}

func (f *fakeDB) Tables(_ context.Context, schemas []string) ([]declaration.TableName, error) {
	var names []declaration.TableName
	for _, s := range schemas {
		found := slices.Contains(f.empty, s)
		for n := range f.infos {
			if n.Schema == s {
				names = append(names, n)
				found = true
			}
		}
		if !found {
			return nil, fmt.Errorf("schema %q does not exist", s)
		}
	}
	slices.SortFunc(names, func(a, b declaration.TableName) int { return strings.Compare(a.String(), b.String()) })
	return names, nil
}

func (f *fakeDB) Describe(_ context.Context, names []declaration.TableName) (map[declaration.TableName]plan.TableInfo, error) {
	infos := make(map[declaration.TableName]plan.TableInfo, len(names))
	for _, n := range names {
		infos[n] = f.infos[n]
	}
	return infos, nil
}

func (f *fakeDB) Write(_ context.Context, w io.Writer, req Request) (int, error) {
	f.requests = append(f.requests, req)
	if f.onWrite != nil {
		f.onWrite(req)
	}
	if _, err := fmt.Fprintf(w, "%s format %d columns %s order %s\n", req.Table, req.Format, strings.Join(req.Columns, ","), strings.Join(req.OrderBy, ",")); err != nil {
		return 0, err
	}
	if req.Table == f.failWrite {
		return 0, errors.New("connection reset")
	}
	if n, ok := f.rows[req.Table]; ok {
		return n, nil
	}
	return len(req.Columns), nil
}

func tn(s string) declaration.TableName {
	schema, name, _ := strings.Cut(s, ".")
	return declaration.TableName{Schema: schema, Name: name}
}

// table returns a table that exists with the columns, the first of them
// the primary key. A column named gen is generated.
func table(cols ...string) plan.TableInfo {
	info := plan.TableInfo{Exists: true, PrimaryKey: cols[:1]}
	for _, c := range cols {
		info.Columns = append(info.Columns, plan.ColumnInfo{Name: c, NotNull: true, Generated: c == "gen"})
	}
	return info
}

// database is the database of most cases: two tables in facility, one in
// billing, one without a primary key, one with a generated column, and a
// partitioned table in part with a partition that has a partition of its
// own.
func database() *fakeDB {
	noKey := table("code", "name")
	noKey.PrimaryKey = nil
	uniqueKey := table("label", "note")
	uniqueKey.PrimaryKey, uniqueKey.UniqueKeys = nil, [][]string{{"label"}}
	pairs := table("a", "b")
	pairs.PrimaryKey, pairs.UniqueKeys = nil, [][]string{{"a", "b"}}
	pairs.Columns[1].NotNull = false
	setAside := table("slug", "note")
	setAside.PrimaryKey, setAside.SetAsideKeys = nil, []plan.SetAsideKey{{Columns: []string{"slug"}, Reason: "its index uses another collation than column \"slug\""}}
	// Tables whose primary key cannot match rows, alone, with a unique key,
	// and with a unique key that may be NULL (ADR-0085).
	invalidPrimaryKey := []plan.SetAsideKey{{Columns: []string{"id"}, Reason: "its index is not valid", Structural: true, Primary: true, Step: "make its index valid"}}
	invalidPK := table("id", "note")
	invalidPK.PrimaryKey, invalidPK.SetAsideKeys = nil, invalidPrimaryKey
	invalidPKLabels := table("id", "label")
	invalidPKLabels.PrimaryKey, invalidPKLabels.UniqueKeys, invalidPKLabels.SetAsideKeys = nil, [][]string{{"label"}}, invalidPrimaryKey
	invalidPKPairs := table("id", "label")
	invalidPKPairs.PrimaryKey, invalidPKPairs.UniqueKeys, invalidPKPairs.SetAsideKeys = nil, [][]string{{"label"}}, invalidPrimaryKey
	invalidPKPairs.Columns[1].NotNull = false
	// A table that can have no key, with a primary key that cannot match
	// rows, as one that holds a foreign table as a partition (ADR-0085).
	keyless := table("id", "note")
	keyless.PrimaryKey, keyless.SetAsideKeys = nil, invalidPrimaryKey
	keyless.Keyless = &plan.Keyless{Reason: "it holds a foreign table", Step: "declare its partitions"}
	partition := table("id", "day")
	partition.PartitionOf = []declaration.TableName{tn("part.events")}
	subPartition := table("id", "day")
	subPartition.PartitionOf = []declaration.TableName{tn("part.events_2026"), tn("part.events")}
	parted := table("id", "day")
	parted.Partitions = []declaration.TableName{tn("part.events_2026"), tn("part.events_2026_06")}
	return &fakeDB{infos: map[declaration.TableName]plan.TableInfo{
		tn("facility.room_types"):    table("code", "name", "gen", "capacity"),
		tn("facility.rooms"):         table("id", "room_type", "note"),
		tn("billing.plans"):          table("id", "code", "name"),
		tn("misc.tags"):              noKey,
		tn("misc.labels"):            uniqueKey,
		tn("misc.slugs"):             setAside,
		tn("misc.pairs"):             pairs,
		tn("misc.invalid_pk"):        invalidPK,
		tn("misc.invalid_pk_labels"): invalidPKLabels,
		tn("misc.invalid_pk_pairs"):  invalidPKPairs,
		tn("misc.keyless"):           keyless,
		tn("misc.only_generated"):    {Exists: true, Columns: []plan.ColumnInfo{{Name: "gen", Generated: true}}},
		tn("part.events"):            parted,
		tn("part.events_2026"):       partition,
		tn("part.events_2026_06"):    subPartition,
		// A name that does not exist, in another case than a table that does.
		tn("Billing.plans"): {NearNames: []declaration.TableName{tn("billing.plans")}},
		// The table ガス with the column ガ, in NFC, and a name of ガス in NFD
		// that does not exist (ADR-0059).
		tn("misc.\u30ac\u30b9"):       table("id", "\u30ac"),
		tn("misc.\u30ab\u3099\u30b9"): {NearNames: []declaration.TableName{tn("misc.\u30ac\u30b9")}},
	}, empty: []string{"nothing"}}
}

// writeFiles writes files under dir, by paths with forward slashes.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// listFiles lists every file under dir, by paths with forward slashes,
// with its content.
func listFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	fsys := os.DirFS(dir)
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		content, err := fs.ReadFile(fsys, p)
		files[p] = string(content)
		return err
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return files
}

// line returns what the fake writes for a request.
func line(table string, format declaration.Format, columns, order string) string {
	return fmt.Sprintf("%s format %d columns %s order %s\n", table, format, columns, order)
}

func TestRun(t *testing.T) {
	t.Parallel()

	csv, sql := declaration.CSV, declaration.SQL
	tests := []struct {
		name string
		// files are written into the data directory first, and decl
		// declares the tables of them.
		files    map[string]string
		decl     []declaration.Table
		settings *config.Settings
		opts     Options
		// missing makes the data directory one that does not exist yet.
		missing   bool
		wantFiles map[string]string
		wantOut   string
		wantNotes string
	}{
		{
			name: "every table of a schema",
			opts: Options{Schemas: []string{"facility"}, Format: csv},
			wantFiles: map[string]string{
				"facility/room_types.csv": line("facility.room_types", csv, "code,name,capacity", "code"),
				"facility/rooms.csv":      line("facility.rooms", csv, "id,room_type,note", "id"),
			},
			wantOut: "wrote DIR/facility/room_types.csv (3 rows)\nwrote DIR/facility/rooms.csv (3 rows)\nExported 2 tables with 6 rows.\n",
		},
		{
			name:    "named tables and a schema, each table once, in SQL, into a new directory",
			opts:    Options{Tables: []declaration.TableName{tn("facility.rooms"), tn("billing.plans")}, Schemas: []string{"billing"}, Format: sql},
			missing: true,
			wantFiles: map[string]string{
				"billing/plans.sql":  line("billing.plans", sql, "id,code,name", "id"),
				"facility/rooms.sql": line("facility.rooms", sql, "id,room_type,note", "id"),
			},
			wantOut: "wrote DIR/billing/plans.sql (3 rows)\nwrote DIR/facility/rooms.sql (3 rows)\nExported 2 tables with 6 rows.\n",
		},
		{
			name:     "the key of the settings",
			settings: config.New(map[declaration.TableName]config.Table{tn("billing.plans"): {Key: []string{"code"}}}),
			opts:     Options{Tables: []declaration.TableName{tn("billing.plans")}, Format: csv},
			wantFiles: map[string]string{
				"billing/plans.csv": line("billing.plans", csv, "id,code,name", "code"),
			},
			wantOut: "wrote DIR/billing/plans.csv (3 rows)\nExported 1 table with 3 rows.\n",
		},
		{
			// A new file leaves out the columns that on_insert names, next to
			// the generated ones; a refresh keeps the columns of its file.
			name:  "the columns of on_insert",
			files: map[string]string{"facility/rooms.csv": "id,note\n"},
			decl: []declaration.Table{
				{Name: tn("facility.rooms"), Columns: []string{"id", "note"}, Format: csv, File: "facility/rooms.csv"},
			},
			settings: config.New(map[declaration.TableName]config.Table{
				tn("facility.room_types"): {OnInsert: []config.InsertValue{{Column: "name", Value: "new"}, {Column: "absent", Value: "x"}}},
				tn("facility.rooms"):      {OnInsert: []config.InsertValue{{Column: "note", Value: ""}}},
			}),
			opts: Options{Schemas: []string{"facility"}, Format: csv, Overwrite: true},
			wantFiles: map[string]string{
				"facility/room_types.csv": line("facility.room_types", csv, "code,capacity", "code"),
				"facility/rooms.csv":      line("facility.rooms", csv, "id,note", "id"),
			},
			wantOut: "wrote DIR/facility/room_types.csv (2 rows)\nwrote DIR/facility/rooms.csv (2 rows)\nExported 2 tables with 4 rows.\n",
		},
		{
			name: "a table without a key",
			opts: Options{Tables: []declaration.TableName{tn("misc.tags")}, Format: csv},
			wantFiles: map[string]string{
				"misc/tags.csv": line("misc.tags", csv, "code,name", "code,name"),
			},
			wantOut: "wrote DIR/misc/tags.csv (2 rows)\nExported 1 table with 2 rows.\n",
			wantNotes: `note: table misc.tags has neither a primary key nor a unique key, so its rows are sorted by all their columns, and a plan of it fails: ` +
				`a match key must be a primary key or a unique key of the table, so give the table one in the schema` + "\n",
		},
		{
			name: "a table whose keys cannot match rows",
			opts: Options{Tables: []declaration.TableName{tn("misc.slugs")}, Format: csv},
			wantFiles: map[string]string{
				"misc/slugs.csv": line("misc.slugs", csv, "slug,note", "slug,note"),
			},
			wantOut: "wrote DIR/misc/slugs.csv (2 rows)\nExported 1 table with 2 rows.\n",
			wantNotes: `note: table misc.slugs has no key that can match rows, so its rows are sorted by all their columns, and a plan of it fails: ` +
				`the unique key ("slug") cannot, because its index uses another collation than column "slug": ` +
				`give the table a primary key or a unique key whose columns are NOT NULL and whose index uses the collation of each column and its default operator class` + "\n",
		},
		{
			name: "a table with a unique key and without a primary key",
			opts: Options{Tables: []declaration.TableName{tn("misc.labels")}, Format: csv},
			wantFiles: map[string]string{
				"misc/labels.csv": line("misc.labels", csv, "label,note", "label,note"),
			},
			wantOut: "wrote DIR/misc/labels.csv (2 rows)\nExported 1 table with 2 rows.\n",
			wantNotes: `note: table misc.labels has no primary key, so its rows are sorted by all their columns, and a plan of it needs a key: ` +
				`name its unique key ("label") with key in [tables."misc.labels"] of DIR/kortopi.toml` + "\n",
		},
		{
			// A plan refuses a key that may be NULL, so the note names it with
			// what the table needs.
			name: "a table with a unique key that may be NULL and without a primary key",
			opts: Options{Tables: []declaration.TableName{tn("misc.pairs")}, Format: csv},
			wantFiles: map[string]string{
				"misc/pairs.csv": line("misc.pairs", csv, "a,b", "a,b"),
			},
			wantOut: "wrote DIR/misc/pairs.csv (2 rows)\nExported 1 table with 2 rows.\n",
			wantNotes: `note: table misc.pairs has no primary key, so its rows are sorted by all their columns, and a plan of it fails: ` +
				`its unique key ("a", "b") cannot match rows while column "b" may be NULL: ` +
				`make the column NOT NULL in the schema, and name the key with key in [tables."misc.pairs"] of DIR/kortopi.toml, or give the table a primary key` + "\n",
		},
		{
			// The note says that the table has a primary key, and why a plan
			// does not use it, and the rows are sorted as for a table
			// without a key (ADR-0085).
			name: "a table whose primary key cannot match rows",
			opts: Options{Tables: []declaration.TableName{tn("misc.invalid_pk")}, Format: csv},
			wantFiles: map[string]string{
				"misc/invalid_pk.csv": line("misc.invalid_pk", csv, "id,note", "id,note"),
			},
			wantOut: "wrote DIR/misc/invalid_pk.csv (2 rows)\nExported 1 table with 2 rows.\n",
			wantNotes: `note: table misc.invalid_pk has no key that can match rows, so its rows are sorted by all their columns, and a plan of it fails: ` +
				`the primary key ("id") cannot, because its index is not valid: ` +
				`make its index valid, or give the table a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, ` +
				`or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class` + "\n",
		},
		{
			name: "a table whose primary key cannot match rows, with a unique key",
			opts: Options{Tables: []declaration.TableName{tn("misc.invalid_pk_labels")}, Format: csv},
			wantFiles: map[string]string{
				"misc/invalid_pk_labels.csv": line("misc.invalid_pk_labels", csv, "id,label", "id,label"),
			},
			wantOut: "wrote DIR/misc/invalid_pk_labels.csv (2 rows)\nExported 1 table with 2 rows.\n",
			wantNotes: `note: table misc.invalid_pk_labels has no primary key that can match rows, so its rows are sorted by all their columns, and a plan of it needs a key: ` +
				`the primary key ("id") cannot, because its index is not valid: ` +
				`name its unique key ("label") with key in [tables."misc.invalid_pk_labels"] of DIR/kortopi.toml, or make its index valid` + "\n",
		},
		{
			name: "a table whose primary key cannot match rows, with a unique key that may be NULL",
			opts: Options{Tables: []declaration.TableName{tn("misc.invalid_pk_pairs")}, Format: csv},
			wantFiles: map[string]string{
				"misc/invalid_pk_pairs.csv": line("misc.invalid_pk_pairs", csv, "id,label", "id,label"),
			},
			wantOut: "wrote DIR/misc/invalid_pk_pairs.csv (2 rows)\nExported 1 table with 2 rows.\n",
			wantNotes: `note: table misc.invalid_pk_pairs has no primary key that can match rows, so its rows are sorted by all their columns, and a plan of it fails: ` +
				`the primary key ("id") cannot, because its index is not valid, and its unique key ("label") cannot match rows while column "label" may be NULL: ` +
				`make the column NOT NULL in the schema, and name the key with key in [tables."misc.invalid_pk_pairs"] of DIR/kortopi.toml, or make its index valid` + "\n",
		},
		{
			// The note gives the reason and the step of the table alone, and
			// names none of its keys.
			name: "a table that can have no key",
			opts: Options{Tables: []declaration.TableName{tn("misc.keyless")}, Format: csv},
			wantFiles: map[string]string{
				"misc/keyless.csv": line("misc.keyless", csv, "id,note", "id,note"),
			},
			wantOut: "wrote DIR/misc/keyless.csv (2 rows)\nExported 1 table with 2 rows.\n",
			wantNotes: `note: table misc.keyless has no key that can match rows, and can have none, so its rows are sorted by all their columns, and a plan of it fails: ` +
				`it holds a foreign table: declare its partitions` + "\n",
		},
		{
			name:  "a declared table, replaced in the format and with the columns of its file",
			files: map[string]string{"facility/room_types.csv": "name,code\nSingle,single\n", "seed/rooms.sql": "old\n"},
			decl: []declaration.Table{
				{Name: tn("facility.room_types"), Columns: []string{"name", "code"}, Format: csv, File: "facility/room_types.csv"},
				{Name: tn("facility.rooms"), Columns: []string{"id", "note"}, Format: sql, File: "seed/rooms.sql"},
			},
			opts: Options{Schemas: []string{"facility"}, Format: sql, Overwrite: true},
			wantFiles: map[string]string{
				"facility/room_types.csv": line("facility.room_types", csv, "name,code", "code"),
				"seed/rooms.sql":          line("facility.rooms", sql, "id,note", "id"),
			},
			wantOut: "wrote DIR/facility/room_types.csv (2 rows)\nwrote DIR/seed/rooms.sql (2 rows)\nExported 2 tables with 4 rows.\n",
		},
		{
			name:  "a table of a SQL file, refreshed with --format csv",
			files: map[string]string{"facility/room_types.csv": "name,code\nSingle,single\n", "seed/rooms.sql": "old\n"},
			decl: []declaration.Table{
				{Name: tn("facility.room_types"), Columns: []string{"name", "code"}, Format: csv, File: "facility/room_types.csv"},
				{Name: tn("facility.rooms"), Columns: []string{"id", "note"}, Format: sql, File: "seed/rooms.sql"},
			},
			opts: Options{Schemas: []string{"facility"}, Format: csv, FormatGiven: true, Overwrite: true},
			wantFiles: map[string]string{
				"facility/room_types.csv": line("facility.room_types", csv, "name,code", "code"),
				"seed/rooms.sql":          line("facility.rooms", sql, "id,note", "id"),
			},
			wantOut:   "wrote DIR/facility/room_types.csv (2 rows)\nwrote DIR/seed/rooms.sql (2 rows)\nExported 2 tables with 4 rows.\n",
			wantNotes: "note: table facility.rooms is declared in DIR/seed/rooms.sql, so the export keeps the format of that file, SQL: --format applies to new files only\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if tt.missing {
				dir = filepath.Join(dir, "new", "data")
			}
			writeFiles(t, dir, tt.files)
			decl := &declaration.Declaration{Dir: dir, Tables: tt.decl}
			var out, notes bytes.Buffer
			opts := tt.opts
			opts.Notes = &notes
			r, err := Run(t.Context(), decl, tt.settings, database(), opts, &out)
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}

			if got := listFiles(t, dir); !reflect.DeepEqual(got, tt.wantFiles) {
				t.Errorf("files =\n%v\nwant\n%v", got, tt.wantFiles)
			}
			if want := strings.ReplaceAll(tt.wantOut, "DIR/", dir+string(filepath.Separator)); out.String() != filepath.FromSlash(want) {
				t.Errorf("output =\n%s\nwant\n%s", out.String(), want)
			}
			if want := strings.ReplaceAll(tt.wantNotes, "DIR/", dir+string(filepath.Separator)); notes.String() != filepath.FromSlash(want) {
				t.Errorf("notes =\n%s\nwant\n%s", notes.String(), want)
			}
			if len(r.Files) != len(tt.wantFiles) {
				t.Errorf("Run() = %+v, want %d files", r, len(tt.wantFiles))
			}
		})
	}
}

// A replaced file keeps its mode, and a new file gets the mode that the umask
// of the user gives, as any file that the user creates.
func TestRunModes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"facility/rooms.csv": "id\n", "billing/plans.csv": "id\n"})
	rooms := filepath.Join(dir, "facility", "rooms.csv")
	if err := os.Chmod(rooms, 0o600); err != nil {
		t.Fatal(err)
	}
	// A declared file that its owner may not write is replaced all the
	// same, and keeps its mode.
	plans := filepath.Join(dir, "billing", "plans.csv")
	if err := os.Chmod(plans, 0o400); err != nil {
		t.Fatal(err)
	}
	decl := &declaration.Declaration{Dir: dir, Tables: []declaration.Table{
		{Name: tn("billing.plans"), Columns: []string{"id"}, Format: declaration.CSV, File: "billing/plans.csv"},
		{Name: tn("facility.rooms"), Columns: []string{"id"}, Format: declaration.CSV, File: "facility/rooms.csv"},
	}}
	opts := Options{Schemas: []string{"facility"}, Tables: []declaration.TableName{tn("billing.plans")}, Format: declaration.CSV, Overwrite: true}
	if _, err := Run(t.Context(), decl, nil, database(), opts, io.Discard); err != nil {
		t.Fatal(err)
	}
	probe, err := os.OpenFile(filepath.Join(t.TempDir(), "probe"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, newFile)
	if err != nil {
		t.Fatal(err)
	}
	umasked, err := probe.Stat()
	if err != nil {
		t.Fatal(err)
	}
	_ = probe.Close()
	for path, want := range map[string]fs.FileMode{rooms: 0o600, plans: 0o400, filepath.Join(dir, "facility", "room_types.csv"): umasked.Mode().Perm()} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Errorf("mode of %s = %v, want %v", path, got, want)
		}
	}
}

// A failed check writes nothing, for any table, and the errors of all
// tables come together.
func TestRunErrors(t *testing.T) {
	t.Parallel()

	csv, sql := declaration.CSV, declaration.SQL
	rooms := declaration.Table{Name: tn("facility.rooms"), Columns: []string{"id", "room_type"}, Format: csv, File: "facility/rooms.csv"}
	files := map[string]string{"facility/rooms.csv": "id,room_type\n", "facility/room_types.csv": "code,gen,floor\n", "seed.sql": "rows\n",
		"misc/\u30ac\u30b9.csv": "ID,\u30ab\u3099\n",
	}
	tests := []struct {
		name     string
		decl     []declaration.Table
		settings *config.Settings
		opts     Options
		want     string
	}{
		{
			name: "nothing named",
			opts: Options{Format: csv},
			want: "name the tables to export with --table <schema>.<table>, or every table of a schema with --schema <name>: an export never writes every table of a database",
		},
		{
			name: "nothing named, with tables declared",
			decl: []declaration.Table{rooms, {Name: tn("billing.plans"), Columns: []string{"id"}, Format: sql, File: "seed.sql"}},
			opts: Options{Format: csv},
			want: "name the tables to export with --table <schema>.<table>, or every table of a schema with --schema <name>: an export never writes every table of a database: " +
				"to refresh the tables that the data directory DIR declares, add --overwrite, and name them, as in --table facility.rooms --table billing.plans, " +
				"or name their schemas, as in --schema facility --schema billing",
		},
		{
			name: "a schema that does not exist",
			opts: Options{Schemas: []string{"facility", "nope"}, Format: csv},
			want: `schema "nope" does not exist`,
		},
		{
			name: "a schema without tables",
			opts: Options{Schemas: []string{"nothing"}, Format: csv},
			want: `schema "nothing" has no table whose rows can be declared: name another schema, or tables with --table`,
		},
		{
			name: "a table that does not exist, and one with a dot",
			opts: Options{Tables: []declaration.TableName{tn("facility.room"), {Schema: "a", Name: "b.c"}}, Format: csv},
			want: `table a."b.c" has a dot in the name of its schema or its table, which a declaration cannot name in this version`,
		},
		{
			name: "a table that does not exist",
			opts: Options{Tables: []declaration.TableName{tn("facility.room")}, Format: csv},
			want: "table facility.room does not exist: correct the name, or apply the schema first",
		},
		{
			name: "a table in another case than a table that exists",
			opts: Options{Tables: []declaration.TableName{tn("Billing.plans")}, Format: csv},
			want: "table Billing.plans does not exist, but table billing.plans does, whose name differs only in white space or case: write the name as the database has it",
		},
		{
			name: "a declared table without --overwrite",
			decl: []declaration.Table{rooms},
			opts: Options{Tables: []declaration.TableName{tn("facility.rooms")}, Format: csv},
			want: "DIR/facility/rooms.csv: table facility.rooms is declared in this file already: export with --overwrite to replace the file, or leave the table out",
		},
		{
			name: "a SQL file that declares other tables too",
			decl: []declaration.Table{
				{Name: tn("billing.plans"), Columns: []string{"id"}, Format: sql, File: "seed.sql"},
				{Name: tn("facility.rooms"), Columns: []string{"id"}, Format: sql, File: "seed.sql"},
				{Name: tn("facility.room_types"), Columns: []string{"code"}, Format: sql, File: "seed.sql"},
			},
			opts: Options{Tables: []declaration.TableName{tn("billing.plans")}, Format: csv, Overwrite: true},
			want: "DIR/seed.sql: the file declares tables facility.rooms, facility.room_types besides table billing.plans, " +
				"and an export writes one table to a file: move them to files of their own first",
		},
		{
			name: "a SQL file that declares one other table",
			decl: []declaration.Table{
				{Name: tn("billing.plans"), Columns: []string{"id"}, Format: sql, File: "seed.sql"},
				{Name: tn("facility.rooms"), Columns: []string{"id"}, Format: sql, File: "seed.sql"},
			},
			opts: Options{Tables: []declaration.TableName{tn("billing.plans")}, Format: csv, Overwrite: true},
			want: "DIR/seed.sql: the file declares table facility.rooms besides table billing.plans",
		},
		{
			name: "declared columns that the table does not have, or that are generated",
			decl: []declaration.Table{{Name: tn("facility.room_types"), Columns: []string{"code", "gen", "floor"}, Format: csv, File: "facility/room_types.csv"}},
			opts: Options{Tables: []declaration.TableName{tn("facility.room_types")}, Format: csv, Overwrite: true},
			want: `DIR/facility/room_types.csv: column "gen" of table facility.room_types is generated, so a declaration cannot set it: remove it from the file` + "\n" +
				`DIR/facility/room_types.csv: column "floor" is not a column of table facility.room_types: remove it from the file, or apply the schema first`,
		},
		{
			name: "a file in the place of a new table that it does not declare",
			opts: Options{Tables: []declaration.TableName{tn("facility.rooms")}, Format: csv},
			want: "DIR/facility/rooms.csv: the file exists, and it does not declare table facility.rooms: move the file, or name it in the export of the tables that it declares",
		},
		{
			// The two names print the same, so the one in NFD shows its
			// escape (ADR-0059).
			name: "a table in another Unicode normalization form than a table that exists",
			opts: Options{Tables: []declaration.TableName{tn("misc.\u30ab\u3099\u30b9")}, Format: csv},
			want: `table misc."` + "\u30ab" + `\u3099` + "\u30b9" + `" does not exist, but table misc.` + "\u30ac\u30b9" + ` does, ` +
				`whose name differs only in its Unicode normalization form (NFD in --table, NFC in the database): write the name as the database has it`,
		},
		{
			name: "declared columns in another case or form than columns of the table",
			decl: []declaration.Table{{Name: tn("misc.\u30ac\u30b9"), Columns: []string{"ID", "\u30ab\u3099"}, Format: csv, File: "misc/\u30ac\u30b9.csv"}},
			opts: Options{Tables: []declaration.TableName{tn("misc.\u30ac\u30b9")}, Format: csv, Overwrite: true},
			want: `DIR/misc/` + "\u30ac\u30b9" + `.csv: column "ID" is not a column of table misc.` + "\u30ac\u30b9" + `, but column "id" is, ` +
				`whose name differs only in white space or case: write the name as the table has it` + "\n" +
				`DIR/misc/` + "\u30ac\u30b9" + `.csv: column "` + "\u30ab" + `\u3099" is not a column of table misc.` + "\u30ac\u30b9" + `, but column "` + "\u30ac" + `" is, ` +
				`whose name differs only in its Unicode normalization form (NFD in the file, NFC in the table): write the name as the table has it`,
		},
		{
			name:     "a key of the settings in another form than a column of the table",
			settings: config.New(map[declaration.TableName]config.Table{tn("misc.\u30ac\u30b9"): {Key: []string{"\u30ab\u3099"}}}),
			opts:     Options{Tables: []declaration.TableName{tn("misc.\u30ac\u30b9")}, Format: csv},
			want: `DIR/kortopi.toml: key of table misc.` + "\u30ac\u30b9" + ` names column "` + "\u30ab" + `\u3099", which is not a column of the table, but column "` + "\u30ac" + `" is, ` +
				`whose name differs only in its Unicode normalization form (NFD in kortopi.toml, NFC in the table): write the name as the table has it`,
		},
		{
			name:     "a key of the settings that the table does not have",
			settings: config.New(map[declaration.TableName]config.Table{tn("billing.plans"): {Key: []string{"kode"}}}),
			opts:     Options{Tables: []declaration.TableName{tn("billing.plans")}, Format: csv},
			want:     `DIR/kortopi.toml: key of table billing.plans names column "kode", which the table does not have: correct the key`,
		},
		{
			// The file would lack its key, and a plan of it would stop.
			name: "a key column that on_insert names, of the primary key and of the settings",
			settings: config.New(map[declaration.TableName]config.Table{
				tn("facility.rooms"): {OnInsert: []config.InsertValue{{Column: "id", Value: "1"}}},
				tn("billing.plans"):  {Key: []string{"code"}, OnInsert: []config.InsertValue{{Column: "code", Value: "x"}, {Column: "name", Value: "y"}}},
			}),
			opts: Options{Tables: []declaration.TableName{tn("facility.rooms"), tn("billing.plans")}, Format: csv},
			want: `DIR/kortopi.toml: on_insert of table billing.plans gives a value to column "code", which is a column of the match key: ` +
				"each declared row holds its key, so the key cannot come from on_insert: remove the column from on_insert\n" +
				`DIR/kortopi.toml: on_insert of table facility.rooms gives a value to column "id", which is a column of the match key: ` +
				"each declared row holds its key, so the key cannot come from on_insert: remove the column from on_insert",
		},
		{
			name: "a table of generated columns only",
			opts: Options{Tables: []declaration.TableName{tn("misc.only_generated")}, Format: csv},
			want: "table misc.only_generated has no column that a declaration can set",
		},
		{
			name: "a partition and its partitioned table",
			opts: Options{Tables: []declaration.TableName{tn("part.events"), tn("part.events_2026")}, Format: csv},
			want: "table part.events_2026 is a partition of table part.events, and the export names both: " +
				"the rows of a partition are rows of its partitioned table too, so a declaration of both would hold these rows twice: export only one of the two tables",
		},
		{
			name: "a partition of a partition whose root a file declares",
			decl: []declaration.Table{{Name: tn("part.events"), Columns: []string{"id", "day"}, Format: csv, File: "part/events.csv"}},
			opts: Options{Tables: []declaration.TableName{tn("part.events_2026_06")}, Format: csv},
			want: "table part.events_2026_06 is a partition of table part.events, through table part.events_2026, which DIR/part/events.csv declares already: " +
				"the rows of a partition are rows of its partitioned table too, so a declaration of both would hold these rows twice: " +
				"leave table part.events_2026_06 out, or remove the declaration of table part.events first",
		},
		{
			name: "a partitioned table whose partition a file declares",
			decl: []declaration.Table{{Name: tn("part.events_2026_06"), Columns: []string{"id", "day"}, Format: csv, File: "part/events_2026_06.csv"}},
			opts: Options{Tables: []declaration.TableName{tn("part.events")}, Format: csv},
			want: "table part.events has a partition, table part.events_2026_06, which DIR/part/events_2026_06.csv declares already: " +
				"the rows of a partition are rows of its partitioned table too, so a declaration of both would hold these rows twice: " +
				"leave table part.events out, or remove the declaration of table part.events_2026_06 first",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			writeFiles(t, dir, files)
			before := listFiles(t, dir)
			db := database()
			r, err := Run(t.Context(), &declaration.Declaration{Dir: dir, Tables: tt.decl}, tt.settings, db, tt.opts, io.Discard)

			want := strings.ReplaceAll(tt.want, "DIR/", dir+string(filepath.Separator))
			want = strings.ReplaceAll(want, "DIR", dir)
			if err == nil || !strings.HasPrefix(err.Error(), want) || r != nil {
				t.Errorf("Run() = %+v, %v, want the error\n%s", r, err, want)
			}
			if len(db.requests) != 0 {
				t.Errorf("Run() wrote %d tables, want none", len(db.requests))
			}
			if got := listFiles(t, dir); !reflect.DeepEqual(got, before) {
				t.Errorf("files =\n%v\nwant them unchanged:\n%v", got, before)
			}
		})
	}
}

// An export that names nothing, in the current directory that declares many
// tables, says how to refresh them with the flags that it takes, and counts
// the tables after the first few.
func TestCheckNamesTheDeclaredTables(t *testing.T) {
	t.Parallel()

	var tables []declaration.Table
	for _, name := range []string{"a.t1", "a.t2", "a.t3", "b.t4", "b.t5", "c.t6", "d.t7", "e.t8"} {
		tables = append(tables, declaration.Table{Name: tn(name), Columns: []string{"id"}, Format: declaration.CSV, File: strings.Replace(name, ".", "/", 1) + ".csv"})
	}
	err := Check(&declaration.Declaration{Dir: ".", Tables: tables}, Options{Format: declaration.CSV})
	want := "name the tables to export with --table <schema>.<table>, or every table of a schema with --schema <name>: an export never writes every table of a database: " +
		"to refresh the tables that the current directory declares, add --overwrite, and name them, as in --table a.t1 --table a.t2 --table a.t3 --table b.t4, and 4 more tables, " +
		"or name their schemas, as in --schema a --schema b --schema c --schema d, and 1 more schema"
	if err == nil || err.Error() != want {
		t.Errorf("Check() = %v, want\n%s", err, want)
	}
}

// A failed write leaves the directory as it was: every table is written to
// a temporary file before any file moves into place.
func TestRunWriteErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		fail      string
		want      string
		wantFiles []string
	}{
		{
			name: "the second table",
			fail: "facility.rooms",
			want: "export table facility.rooms into DIR/facility/rooms.csv: connection reset\nno file was written",
		},
		{
			name: "the first table",
			fail: "facility.room_types",
			want: "export table facility.room_types into DIR/facility/room_types.csv: connection reset\nno file was written",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := filepath.Join(t.TempDir(), "data")
			db := database()
			db.failWrite = tn(tt.fail)
			_, err := Run(t.Context(), &declaration.Declaration{Dir: dir}, nil, db, Options{Schemas: []string{"facility"}, Format: declaration.CSV}, io.Discard)
			if _, statErr := os.Stat(dir); !errors.Is(statErr, fs.ErrNotExist) {
				t.Errorf("the data directory exists after the failure: %v; want the directories that the export created removed", statErr)
			}

			want := strings.ReplaceAll(tt.want, "DIR/", dir+string(filepath.Separator))
			var failed *FailedError
			if err == nil || err.Error() != filepath.FromSlash(want) || !errors.As(err, &failed) || failed.InMoves {
				t.Errorf("Run() error =\n%v\nwant a *FailedError of a read\n%s", err, want)
			}
			var got []string
			for p := range listFiles(t, dir) {
				got = append(got, p)
			}
			if slices.Sort(got); !slices.Equal(got, tt.wantFiles) {
				t.Errorf("files = %v, want %v and no temporary file", got, tt.wantFiles)
			}
		})
	}
}

// failingWriter fails every write.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("broken pipe")
}

// A failed write to the output fails the export (TestRunOutputFails). A
// failed write of a note does not: the note is lost, as any line that cannot
// be written to standard error, and the export writes every note that it
// has, every file, and the lines of the output, as when the note is written
// (ADR-0079).
func TestRunOutputErrors(t *testing.T) {
	t.Parallel()

	opts := Options{Tables: []declaration.TableName{tn("misc.tags"), tn("misc.labels")}, Format: declaration.CSV}
	if _, err := Run(t.Context(), &declaration.Declaration{Dir: t.TempDir()}, nil, database(), opts, failingWriter{}); err == nil {
		t.Error("Run() with a failing output succeeded")
	}

	dir := t.TempDir()
	notes := &failingAt{n: 1}
	opts.Notes = notes
	var out bytes.Buffer
	r, err := Run(t.Context(), &declaration.Declaration{Dir: dir}, nil, database(), opts, &out)
	if err != nil || r == nil || len(r.Files) != 2 {
		t.Fatalf("Run() with failing notes = %+v, %v, want two files and no error", r, err)
	}
	if notes.writes != 2 {
		t.Errorf("Run() wrote %d times to the notes, want 2: one for each note", notes.writes)
	}
	wantFiles := map[string]string{
		"misc/labels.csv": line("misc.labels", declaration.CSV, "label,note", "label,note"),
		"misc/tags.csv":   line("misc.tags", declaration.CSV, "code,name", "code,name"),
	}
	if got := listFiles(t, dir); !reflect.DeepEqual(got, wantFiles) {
		t.Errorf("files =\n%v\nwant\n%v", got, wantFiles)
	}
	want := filepath.FromSlash(strings.ReplaceAll("wrote DIR/misc/labels.csv (2 rows)\nwrote DIR/misc/tags.csv (2 rows)\nExported 2 tables with 4 rows.\n",
		"DIR/", filepath.ToSlash(dir)+"/"))
	if out.String() != want {
		t.Errorf("output =\n%s\nwant\n%s", out.String(), want)
	}
}

// failingAt is an output whose write number n fails, as standard output on
// a device that is full, and every write after it. It keeps what the writes
// before it wrote, and counts every write.
type failingAt struct {
	n       int
	writes  int
	written strings.Builder
}

func (w *failingAt) Write(p []byte) (int, error) {
	w.writes++
	if w.writes >= w.n {
		return 0, &fs.PathError{Op: "write", Path: "/dev/stdout", Err: errors.New("no space left on device")}
	}
	return w.written.Write(p)
}

// A failed write to the output stops neither the moves nor the export: every
// file moves into place, the output gets nothing more, and the export fails
// with the error of the write and a last line that names every file. A move
// that fails after the write stops the moves, and the error holds both.
func TestRunOutputFails(t *testing.T) {
	t.Parallel()

	plans := line("billing.plans", declaration.CSV, "id,code,name", "id")
	types := line("facility.room_types", declaration.CSV, "code,name,capacity", "code")
	rooms := line("facility.rooms", declaration.CSV, "id,room_type,note", "id")
	tests := []struct {
		name string
		// fail is the number of the write that fails: the line of the first
		// file is write 1, and the summary write 4.
		fail int
		// appears makes a file appear in the place of facility/rooms.csv, so
		// that its move fails.
		appears    bool
		wantOutput string
		want       string
		wantFiles  map[string]string
	}{
		{
			name: "the line of the first file",
			fail: 1,
			want: "write the lines of the export to standard output: no space left on device: the export wrote every file all the same\n" +
				"these files were written, and they stay as written: DIR/billing/plans.csv, DIR/facility/room_types.csv, DIR/facility/rooms.csv",
			wantFiles: map[string]string{"billing/plans.csv": plans, "facility/room_types.csv": types, "facility/rooms.csv": rooms},
		},
		{
			name:       "the line of the second file",
			fail:       2,
			wantOutput: "wrote DIR/billing/plans.csv (3 rows)\n",
			want: "write the lines of the export to standard output: no space left on device: the export wrote every file all the same\n" +
				"these files were written, and they stay as written: DIR/billing/plans.csv, DIR/facility/room_types.csv, DIR/facility/rooms.csv",
			wantFiles: map[string]string{"billing/plans.csv": plans, "facility/room_types.csv": types, "facility/rooms.csv": rooms},
		},
		{
			name:       "the summary",
			fail:       4,
			wantOutput: "wrote DIR/billing/plans.csv (3 rows)\nwrote DIR/facility/room_types.csv (3 rows)\nwrote DIR/facility/rooms.csv (3 rows)\n",
			want: "write the lines of the export to standard output: no space left on device: the export wrote every file all the same\n" +
				"these files were written, and they stay as written: DIR/billing/plans.csv, DIR/facility/room_types.csv, DIR/facility/rooms.csv",
			wantFiles: map[string]string{"billing/plans.csv": plans, "facility/room_types.csv": types, "facility/rooms.csv": rooms},
		},
		{
			name:    "the line of the first file, and then a move",
			fail:    1,
			appears: true,
			want: "write the lines of the export to standard output: no space left on device: the export went on moving its files\n" +
				"DIR/facility/rooms.csv: a file appeared there while the export ran, and an export replaces only the file that declares a table: move the file, and export again\n" +
				"these files were written, and they stay as written: DIR/billing/plans.csv, DIR/facility/room_types.csv",
			wantFiles: map[string]string{"billing/plans.csv": plans, "facility/room_types.csv": types, "facility/rooms.csv": "someone else's\n"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			db := database()
			if tt.appears {
				db.onWrite = func(req Request) {
					if req.Table == tn("facility.rooms") {
						writeFiles(t, dir, map[string]string{"facility/rooms.csv": "someone else's\n"})
					}
				}
			}
			out := &failingAt{n: tt.fail}
			r, err := Run(t.Context(), &declaration.Declaration{Dir: dir}, nil, db, Options{Schemas: []string{"billing", "facility"}, Format: declaration.CSV}, out)

			replace := func(s string) string {
				return filepath.FromSlash(strings.ReplaceAll(s, "DIR/", filepath.ToSlash(dir)+"/"))
			}
			var failed *FailedError
			if want := replace(tt.want); err == nil || err.Error() != want || !errors.As(err, &failed) || !failed.InMoves || r != nil {
				t.Errorf("Run() = %+v, %v, want a *FailedError in the moves\n%s", r, err, want)
			}
			if got, want := out.written.String(), replace(tt.wantOutput); got != want {
				t.Errorf("output =\n%s\nwant\n%s", got, want)
			}
			if out.writes != tt.fail {
				t.Errorf("Run() wrote %d times to the output, want %d: nothing after the write that failed", out.writes, tt.fail)
			}
			if got := listFiles(t, dir); !reflect.DeepEqual(got, tt.wantFiles) {
				t.Errorf("files =\n%v\nwant\n%v, and no temporary file", got, tt.wantFiles)
			}
		})
	}
}

// A data directory in the place of a file cannot be written into.
func TestRunDirectoryError(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"facility": "a file, not a directory\n"})
	_, err := Run(t.Context(), &declaration.Declaration{Dir: dir}, nil, database(),
		Options{Tables: []declaration.TableName{tn("facility.rooms")}, Format: declaration.CSV}, io.Discard)
	if want := filepath.Join(dir, "facility") + " is not a directory, and table facility.rooms would be written into it: move the file, or export into another directory"; err == nil || err.Error() != want {
		t.Errorf("Run() error = %v, want an error of the directory", err)
	}
}

// The names and the files of a run: every rule refuses before anything is
// in place, and leaves the directory as it was.
func TestRunFileRules(t *testing.T) {
	t.Parallel()

	csv, sql := declaration.CSV, declaration.SQL
	name := func(schema, table string) declaration.TableName {
		return declaration.TableName{Schema: schema, Name: table}
	}
	tests := []struct {
		name   string
		tables map[declaration.TableName]plan.TableInfo
		files  map[string]string
		decl   []declaration.Table
		rows   map[declaration.TableName]int
		opts   Options
		want   string
	}{
		{
			name:   "two schemas in two cases",
			tables: map[declaration.TableName]plan.TableInfo{name("App", "t"): table("id"), name("app", "t"): table("id")},
			opts:   Options{Schemas: []string{"App", "app"}, Format: csv},
			want: "tables App.t and app.t would be written to DIR/App/t.csv and DIR/app/t.csv, which are one file on a file system that ignores case or the form of Unicode characters: " +
				"export them into two directories, or rename one of them",
		},
		{
			// Names in NFC print as they are, also with a space.
			name:   "two tables with spaces in two cases",
			tables: map[declaration.TableName]plan.TableInfo{name("Has Space", "T b"): table("id"), name("Has Space", "t B"): table("id")},
			opts:   Options{Schemas: []string{"Has Space"}, Format: csv},
			want: "tables Has Space.T b and Has Space.t B would be written to DIR/Has Space/T b.csv and DIR/Has Space/t B.csv, " +
				"which are one file on a file system that ignores case or the form of Unicode characters: export them into two directories, or rename one of them",
		},
		{
			name:   "two tables in two cases",
			tables: map[declaration.TableName]plan.TableInfo{name("s", "Rooms"): table("id"), name("s", "rooms"): table("id")},
			opts:   Options{Schemas: []string{"s"}, Format: sql},
			want:   "tables s.Rooms and s.rooms would be written to DIR/s/Rooms.sql and DIR/s/rooms.sql, which are one file",
		},
		{
			// The name in NFD shows its escape (ADR-0059).
			name:   "two forms of one name",
			tables: map[declaration.TableName]plan.TableInfo{name("s", "café"): table("id"), name("s", "cafe\u0301"): table("id")},
			opts:   Options{Schemas: []string{"s"}, Format: csv},
			want: `tables s."cafe\u0301" and s.` + "café" + ` would be written to "DIR/s/cafe\u0301.csv" and DIR/s/` + "café" + `.csv, ` +
				"whose names differ only in their Unicode normalization form, and which are one file on a file system that normalizes names: export them into two directories, or rename one of them",
		},
		{
			// The two files differ, and so do their directories, which a file
			// system that ignores case makes one.
			name:   "two schemas in two cases with tables of two names",
			tables: map[declaration.TableName]plan.TableInfo{name("Foo", "a"): table("id"), name("foo", "b"): table("id")},
			opts:   Options{Schemas: []string{"Foo", "foo"}, Format: csv},
			want: "tables Foo.a and foo.b would be written to DIR/Foo/a.csv and DIR/foo/b.csv, whose directories DIR/Foo and DIR/foo " +
				"are one directory on a file system that ignores case or the form of Unicode characters: export them into two data directories, or rename one of them",
		},
		{
			name:   "two tables of two schemas in two cases, in SQL",
			tables: map[declaration.TableName]plan.TableInfo{name("Foo", "a"): table("id"), name("foo", "b"): table("id")},
			opts:   Options{Tables: []declaration.TableName{name("Foo", "a"), name("foo", "b")}, Format: sql},
			want: "tables Foo.a and foo.b would be written to DIR/Foo/a.sql and DIR/foo/b.sql, whose directories DIR/Foo and DIR/foo " +
				"are one directory on a file system that ignores case or the form of Unicode characters: export them into two data directories, or rename one of them",
		},
		{
			// The check of the directories comes before that of the names that
			// the file system stores, which would name another cause.
			name:   "two schemas in two forms",
			tables: map[declaration.TableName]plan.TableInfo{name("\u30ac\u30b9", "a"): table("id"), name("\u30ab\u3099\u30b9", "b"): table("id")},
			opts:   Options{Schemas: []string{"\u30ac\u30b9", "\u30ab\u3099\u30b9"}, Format: csv},
			want: `tables "` + "\u30ab" + `\u3099` + "\u30b9" + `".b and ` + "\u30ac\u30b9" + `.a would be written to "DIR/` + "\u30ab" + `\u3099` + "\u30b9" + `/b.csv" and DIR/` + "\u30ac\u30b9" + "/a.csv, " +
				`whose directories "DIR/` + "\u30ab" + `\u3099` + "\u30b9" + `" and DIR/` + "\u30ac\u30b9" + " differ only in their Unicode normalization form, " +
				"and are one directory on a file system that normalizes names: export them into two data directories, or rename one of them",
		},
		{
			name:   "a file of the data directory in another form",
			tables: map[declaration.TableName]plan.TableInfo{name("s", "\u30ac\u30b9"): table("id")},
			files:  map[string]string{"s/\u30ab\u3099\u30b9.csv": "id\n"},
			opts:   Options{Schemas: []string{"s"}, Format: csv},
			want: "table s.\u30ac\u30b9 would be written to DIR/s/\u30ac\u30b9.csv, but " + `"DIR/s/` + "\u30ab" + `\u3099` + "\u30b9" + `.csv" exists, ` +
				"whose name differs from it only in its Unicode normalization form (NFD in the directory, NFC in the database), " +
				"and which is the same name on a file system that normalizes names: rename one of them, or export into another directory; " +
				"where the file system stores every name in one form, no rename helps: export the table with --format sql, whose INSERT statements name the table; " +
				"a table without rows cannot be declared in a file there",
		},
		{
			// A directory of the path, which a SQL file needs too.
			name:   "a directory of the data directory in another form",
			tables: map[declaration.TableName]plan.TableInfo{name("\u30c7", "t"): table("id")},
			files:  map[string]string{"\u30c6\u3099/other.csv": "id\n"},
			opts:   Options{Schemas: []string{"\u30c7"}, Format: sql},
			want: "table \u30c7.t would be written to DIR/\u30c7/t.sql, but " + `"DIR/` + "\u30c6" + `\u3099" exists, ` +
				"whose name differs from it only in its Unicode normalization form (NFD in the directory, NFC in the database), " +
				"and which is the same name on a file system that normalizes names: rename one of them, or export into another directory; " +
				"where the file system stores every name in one form, no rename helps: no format helps either, since every file of the table goes into this directory: " +
				"export into a directory on a file system that keeps names as they are written",
		},
		{
			name:   "a directory of the data directory in another case",
			tables: map[declaration.TableName]plan.TableInfo{name("s", "rooms"): table("id")},
			files:  map[string]string{"S/other.csv": "id\n"},
			opts:   Options{Schemas: []string{"s"}, Format: csv},
			want: "table s.rooms would be written to DIR/s/rooms.csv, but DIR/S exists, which is the same name on a file system that ignores case or the form of Unicode characters: " +
				"rename one of them, or export into another directory",
		},
		{
			name:   "a file of the data directory in another case",
			tables: map[declaration.TableName]plan.TableInfo{name("s", "rooms"): table("id")},
			files:  map[string]string{"s/ROOMS.csv": "id\n"},
			opts:   Options{Schemas: []string{"s"}, Format: csv},
			want:   "table s.rooms would be written to DIR/s/rooms.csv, but DIR/s/ROOMS.csv exists",
		},
		{
			name:   "a new table without rows, in SQL",
			tables: map[declaration.TableName]plan.TableInfo{name("s", "rooms"): table("id"), name("s", "types"): table("id")},
			rows:   map[declaration.TableName]int{name("s", "rooms"): 0},
			opts:   Options{Schemas: []string{"s"}, Format: sql},
			want: "table s.rooms has no rows, and a SQL file without INSERT statements declares nothing: export it with --format csv, whose header declares a table without rows\n" +
				"no file was written",
		},
		{
			name:   "a declared table without rows, in SQL",
			tables: map[declaration.TableName]plan.TableInfo{name("s", "rooms"): table("id")},
			files:  map[string]string{"seed.sql": "rows\n"},
			decl:   []declaration.Table{{Name: name("s", "rooms"), Columns: []string{"id"}, Format: sql, File: "seed.sql"}},
			rows:   map[declaration.TableName]int{name("s", "rooms"): 0},
			opts:   Options{Schemas: []string{"s"}, Format: csv, Overwrite: true},
			want: "DIR/seed.sql: table s.rooms has no rows, and a SQL file without INSERT statements declares nothing: " +
				"declare the table in a CSV file, whose header declares a table without rows: remove this file, and export the table with --format csv",
		},
		{
			name:   "a declared file that is a symbolic link",
			tables: map[declaration.TableName]plan.TableInfo{name("s", "rooms"): table("id")},
			files:  map[string]string{"elsewhere/rooms.csv": "id\n"},
			decl:   []declaration.Table{{Name: name("s", "rooms"), Columns: []string{"id"}, Format: csv, File: "s/rooms.csv"}},
			opts:   Options{Schemas: []string{"s"}, Format: csv, Overwrite: true},
			want: "DIR/s/rooms.csv: the file is a symbolic link, and an export replaces only a file of its own: " +
				"replace the link with the file that it points to, or export the table into another directory",
		},
		{
			name: "names that cannot be a file",
			tables: map[declaration.TableName]plan.TableInfo{
				name("a/b", "t"): table("id"), name(`a\b`, "t"): table("id"), name("s", "x:y"): table("id"),
				name("s", "bell\a"): table("id"), name("s", "space "): table("id"),
			},
			opts: Options{Schemas: []string{"a/b", `a\b`, "s"}, Format: sql},
			want: `table "a/b"."t" cannot get a file of its own: the name of its schema holds a path separator` + `, which a file name cannot: declare the table in a SQL file of another name, with one INSERT of the table that names the columns to declare, and export the table with --overwrite to write its rows into that file, or rename the schema` + "\n" +
				`table "a\\b"."t" cannot get a file of its own: the name of its schema holds a path separator` + `, which a file name cannot: declare the table in a SQL file of another name, with one INSERT of the table that names the columns to declare, and export the table with --overwrite to write its rows into that file, or rename the schema` + "\n" +
				`table "s"."bell\a" cannot get a file of its own: the name of its table holds a control character` + `, which a file name cannot: declare the table in a SQL file of another name, with one INSERT of the table that names the columns to declare, and export the table with --overwrite to write its rows into that file, or rename the table` + "\n" +
				`table "s"."space " cannot get a file of its own: the name of its table ends with a space or a dot` + `, which a file name cannot: declare the table in a SQL file of another name, with one INSERT of the table that names the columns to declare, and export the table with --overwrite to write its rows into that file, or rename the table` + "\n" +
				`table "s"."x:y" cannot get a file of its own: the name of its table holds a colon` + `, which a file name cannot: declare the table in a SQL file of another name, with one INSERT of the table that names the columns to declare, and export the table with --overwrite to write its rows into that file, or rename the table`,
		},
		{
			name: "a column with a line break, in CSV",
			tables: map[declaration.TableName]plan.TableInfo{name("s", "rooms"): {Exists: true, PrimaryKey: []string{"id"}, Columns: []plan.ColumnInfo{
				{Name: "id"}, {Name: "two\nlines"},
			}}},
			opts: Options{Schemas: []string{"s"}, Format: csv},
			want: "table s.rooms: column \"two\\nlines\" has a line break in its name, which the header of a CSV file cannot hold: export the table as SQL",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			writeFiles(t, dir, tt.files)
			if tt.name == "a declared file that is a symbolic link" {
				if err := os.MkdirAll(filepath.Join(dir, "s"), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(dir, "elsewhere", "rooms.csv"), filepath.Join(dir, "s", "rooms.csv")); err != nil {
					t.Fatal(err)
				}
			}
			before := listFiles(t, dir)
			db := &fakeDB{infos: tt.tables, rows: tt.rows}
			r, err := Run(t.Context(), &declaration.Declaration{Dir: dir, Tables: tt.decl}, nil, db, tt.opts, io.Discard)

			want := strings.ReplaceAll(tt.want, "DIR/", dir+string(filepath.Separator))
			want = strings.ReplaceAll(want, "DIR", dir)
			if err == nil || !strings.HasPrefix(err.Error(), want) || r != nil {
				t.Errorf("Run() = %+v, %v, want the error\n%s", r, err, want)
			}
			if got := listFiles(t, dir); !reflect.DeepEqual(got, before) {
				t.Errorf("files =\n%v\nwant them unchanged:\n%v", got, before)
			}
		})
	}
}

// A file that appears in the place of a new file after the checks is not
// replaced, and the error names the files that are in place.
func TestRunFileAppears(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	db := database()
	types := filepath.Join(dir, "facility", "types.csv")
	db.infos[tn("facility.types")] = table("id")
	db.onWrite = func(req Request) {
		if req.Table == tn("facility.types") {
			writeFiles(t, dir, map[string]string{"facility/types.csv": "someone else's\n"})
		}
	}
	_, err := Run(t.Context(), &declaration.Declaration{Dir: dir}, nil, db, Options{Schemas: []string{"facility"}, Format: declaration.CSV}, io.Discard)

	want := types + ": a file appeared there while the export ran, and an export replaces only the file that declares a table: move the file, and export again\n" +
		"these files were written before the error, and they stay as written: " + filepath.Join(dir, "facility", "room_types.csv") + ", " + filepath.Join(dir, "facility", "rooms.csv")
	var failed *FailedError
	if err == nil || err.Error() != want || !errors.As(err, &failed) || !failed.InMoves {
		t.Errorf("Run() error =\n%v\nwant a *FailedError in the moves\n%s", err, want)
	}
	files := listFiles(t, dir)
	if files["facility/types.csv"] != "someone else's\n" || len(files) != 3 {
		t.Errorf("files = %v, want the file that appeared kept, two files written, and no temporary file", files)
	}
}
