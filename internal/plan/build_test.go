package plan

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// fakeDB is a Database that answers from its fields and records each call.
type fakeDB struct {
	// infos holds the tables that exist. Describe reports every other name as
	// a table that does not exist, unless omit is true.
	infos       map[declaration.TableName]TableInfo
	omit        bool
	describeErr error
	diffs       map[declaration.TableName]TableDiff
	diffErr     error
	// diffErrs makes Diff fail for the tables that it names.
	diffErrs map[declaration.TableName]error
	counts   map[declaration.TableName]int
	countErr error
	// refused holds the values of on_insert that CheckValues refuses, and
	// checkErr makes it fail.
	refused  map[declaration.TableName][]RefusedValue
	checkErr error
	// effects holds the effect of the deletions of the tables that it
	// names, conflicts the conflicts that Effects reports, and effectsErr
	// makes it fail.
	effects    map[declaration.TableName]Effect
	conflicts  []Conflict
	effectsErr error
	// sequences holds what Sequences returns for the tables that it names,
	// and sequencesErr makes it fail.
	sequences    map[declaration.TableName][]Sequence
	sequencesErr error
	// unplanned holds what Unplanned reports for the tables that it names;
	// another table exists and is no partition. unplannedErr makes it fail.
	unplanned    map[declaration.TableName]UnplannedTable
	unplannedErr error
	// triggers is what Triggers returns, and triggersErr makes it fail.
	triggers    Triggers
	triggersErr error

	describes [][]declaration.TableName
	// unplannedCalls holds the names of each call of Unplanned, and
	// triggerCalls what each call of Triggers got.
	unplannedCalls [][]declaration.TableName
	triggerCalls   [][]TableWrites
	requests       []DiffRequest
	counted        []declaration.TableName
	// checked holds the values of each call of CheckValues.
	checked map[declaration.TableName][]config.InsertValue
	// effected holds the names of each call of Effects.
	effected [][]declaration.TableName
	// sequenced holds the columns of each call of Sequences, by table.
	sequenced map[declaration.TableName][]string
}

func (f *fakeDB) Sequences(_ context.Context, table declaration.TableName, columns []string) ([]Sequence, error) {
	if f.sequenced == nil {
		f.sequenced = make(map[declaration.TableName][]string)
	}
	f.sequenced[table] = slices.Clone(columns)
	return f.sequences[table], f.sequencesErr
}

func (f *fakeDB) Unplanned(_ context.Context, names []declaration.TableName) ([]UnplannedTable, error) {
	f.unplannedCalls = append(f.unplannedCalls, slices.Clone(names))
	if f.unplannedErr != nil {
		return nil, f.unplannedErr
	}
	out := make([]UnplannedTable, len(names))
	for i, n := range names {
		out[i] = UnplannedTable{Name: n}
		if u, ok := f.unplanned[n]; ok {
			out[i] = u
		}
	}
	return out, nil
}

func (f *fakeDB) Triggers(_ context.Context, writes []TableWrites) (Triggers, error) {
	f.triggerCalls = append(f.triggerCalls, slices.Clone(writes))
	return f.triggers, f.triggersErr
}

func (f *fakeDB) Effects(_ context.Context, names []declaration.TableName) (Effects, error) {
	f.effected = append(f.effected, slices.Clone(names))
	if f.effectsErr != nil {
		return Effects{}, f.effectsErr
	}
	e := Effects{Conflicts: f.conflicts}
	for _, n := range names {
		e.Tables = append(e.Tables, f.effects[n])
	}
	return e, nil
}

func (f *fakeDB) Describe(_ context.Context, names []declaration.TableName) (map[declaration.TableName]TableInfo, error) {
	f.describes = append(f.describes, slices.Clone(names))
	if f.describeErr != nil {
		return nil, f.describeErr
	}
	infos := make(map[declaration.TableName]TableInfo, len(names))
	for _, n := range names {
		info, ok := f.infos[n]
		if !ok && f.omit {
			continue
		}
		infos[n] = info
	}
	return infos, nil
}

func (f *fakeDB) Diff(_ context.Context, req DiffRequest) (TableDiff, error) {
	f.requests = append(f.requests, req)
	if f.diffErr != nil {
		return TableDiff{}, f.diffErr
	}
	return f.diffs[req.Table.Name], f.diffErrs[req.Table.Name]
}

func (f *fakeDB) CheckValues(_ context.Context, table declaration.TableName, values []config.InsertValue) ([]RefusedValue, error) {
	if f.checked == nil {
		f.checked = make(map[declaration.TableName][]config.InsertValue)
	}
	f.checked[table] = slices.Clone(values)
	if f.checkErr != nil {
		return nil, f.checkErr
	}
	return f.refused[table], nil
}

func (f *fakeDB) CountRows(_ context.Context, table declaration.Table) (int, error) {
	f.counted = append(f.counted, table.Name)
	if f.countErr != nil {
		return 0, f.countErr
	}
	return f.counts[table.Name], nil
}

var (
	tableT = declaration.TableName{Schema: "a", Name: "t"}
	tableU = declaration.TableName{Schema: "b", Name: "u"}
	tableV = declaration.TableName{Schema: "c", Name: "v"}
)

// csvTable returns the declaration of a table in a CSV file.
func csvTable(name declaration.TableName, cols ...string) declaration.Table {
	return declaration.Table{
		Name:    name,
		Columns: cols,
		Format:  declaration.CSV,
		File:    name.Schema + "/" + name.Name + ".csv",
	}
}

// inSeedSQL returns the declaration of t moved into the SQL file seed.sql.
func inSeedSQL(t declaration.Table) declaration.Table {
	t.Format, t.File = declaration.SQL, "seed.sql"
	return t
}

// existing returns a table that exists with the columns, all of them NOT
// NULL, and the primary key.
func existing(pk []string, cols ...string) TableInfo {
	info := TableInfo{Exists: true, PrimaryKey: pk}
	for _, c := range cols {
		info.Columns = append(info.Columns, ColumnInfo{Name: c, NotNull: true})
	}
	return info
}

// with returns info with the changes of change applied.
func with(info TableInfo, change func(*TableInfo)) TableInfo {
	info.Columns = slices.Clone(info.Columns)
	change(&info)
	return info
}

// invalidPrimaryKey gives info the primary key ("id"), set aside as one
// whose index is not valid (ADR-0085).
func invalidPrimaryKey(info *TableInfo) {
	info.SetAsideKeys = append(info.SetAsideKeys, SetAsideKey{
		Columns: []string{"id"}, Reason: "its index is not valid", Structural: true, Primary: true, Step: "make its index valid",
	})
}

// keyless makes info a table that can have no key, as one that holds a
// foreign table as a partition, with the reason and the step that say so
// (ADR-0085).
func keyless(info *TableInfo) {
	info.Keyless = &Keyless{Reason: "it holds a foreign table", Step: "declare its partitions"}
}

// nullable marks a column of info as one that may be NULL.
func nullable(name string) func(*TableInfo) {
	return func(info *TableInfo) {
		for i := range info.Columns {
			if info.Columns[i].Name == name {
				info.Columns[i].NotNull = false
			}
		}
	}
}

func TestBuildRequests(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		table    declaration.Table
		info     TableInfo
		settings config.Table
		want     DiffRequest
	}{
		{
			name:  "primary key",
			table: csvTable(tableT, "id", "name", "price"),
			info:  existing([]string{"id"}, "id", "name", "price", "created_at"),
			want:  DiffRequest{Key: []string{"id"}, Compare: []string{"name", "price"}, Updates: true},
		},
		{
			name:  "identity column in the key",
			table: csvTable(tableT, "id", "name"),
			info: with(existing([]string{"id"}, "id", "name"), func(i *TableInfo) {
				i.Columns[0].IdentityAlways = true
			}),
			want: DiffRequest{Key: []string{"id"}, Compare: []string{"name"}, Updates: true},
		},
		{
			name:  "compared columns that may be NULL",
			table: csvTable(tableT, "id", "name", "price"),
			info:  with(existing([]string{"id"}, "id", "name", "price"), nullable("price")),
			want:  DiffRequest{Key: []string{"id"}, Compare: []string{"name", "price"}, NotNull: []string{"name"}, Updates: true},
		},
		{
			name:  "primary key declared after other columns",
			table: csvTable(tableT, "name", "id"),
			info:  existing([]string{"id"}, "id", "name"),
			want:  DiffRequest{Key: []string{"id"}, Compare: []string{"name"}, Updates: true},
		},
		{
			name:  "composite primary key in the order of the key",
			table: csvTable(tableT, "version", "name", "code"),
			info:  existing([]string{"code", "version"}, "code", "version", "name"),
			want:  DiffRequest{Key: []string{"code", "version"}, Compare: []string{"name"}, Updates: true},
		},
		{
			name:     "chosen unique key",
			table:    csvTable(tableT, "code", "name"),
			info:     with(existing([]string{"id"}, "id", "code", "name"), func(i *TableInfo) { i.UniqueKeys = [][]string{{"name", "id"}, {"code"}} }),
			settings: config.Table{Key: []string{"code"}, Mode: config.ModeUpsert},
			want:     DiffRequest{Key: []string{"code"}, Compare: []string{"name"}, Updates: true},
		},
		{
			name:     "chosen key in another order than the unique key",
			table:    csvTable(tableT, "a", "b", "c"),
			info:     with(existing([]string{"id"}, "id", "a", "b", "c"), func(i *TableInfo) { i.UniqueKeys = [][]string{{"a", "b"}} }),
			settings: config.Table{Key: []string{"b", "a"}, Mode: config.ModeUpsert},
			want:     DiffRequest{Key: []string{"b", "a"}, Compare: []string{"c"}, Updates: true},
		},
		{
			name:     "chosen key that is the primary key",
			table:    csvTable(tableT, "id", "name"),
			info:     existing([]string{"id"}, "id", "name"),
			settings: config.Table{Key: []string{"id"}, Mode: config.ModeSync},
			want:     DiffRequest{Key: []string{"id"}, Compare: []string{"name"}, Updates: true, Deletes: true},
		},
		{
			name:  "pending columns",
			table: csvTable(tableT, "id", "floor", "name", "wing"),
			info:  existing([]string{"id"}, "id", "name"),
			want:  DiffRequest{Key: []string{"id"}, Compare: []string{"name"}, Pending: []string{"floor", "wing"}, Updates: true},
		},
		{
			name:  "only the key",
			table: csvTable(tableT, "id"),
			info:  existing([]string{"id"}, "id", "name"),
			want:  DiffRequest{Key: []string{"id"}, Updates: true},
		},
		{
			name:     "mode insert",
			table:    csvTable(tableT, "id", "name"),
			info:     existing([]string{"id"}, "id", "name"),
			settings: config.Table{Mode: config.ModeInsert},
			want:     DiffRequest{Key: []string{"id"}, Compare: []string{"name"}},
		},
		{
			name:     "mode upsert",
			table:    csvTable(tableT, "id", "name"),
			info:     existing([]string{"id"}, "id", "name"),
			settings: config.Table{Mode: config.ModeUpsert},
			want:     DiffRequest{Key: []string{"id"}, Compare: []string{"name"}, Updates: true},
		},
		{
			name:     "mode sync",
			table:    csvTable(tableT, "id", "name"),
			info:     existing([]string{"id"}, "id", "name"),
			settings: config.Table{Mode: config.ModeSync},
			want:     DiffRequest{Key: []string{"id"}, Compare: []string{"name"}, Updates: true, Deletes: true},
		},
		{
			name:  "no mode is upsert",
			table: csvTable(tableT, "id", "name"),
			info:  existing([]string{"id"}, "id", "name"),
			want:  DiffRequest{Key: []string{"id"}, Compare: []string{"name"}, Updates: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			db := &fakeDB{infos: map[declaration.TableName]TableInfo{tableT: tt.info}}
			decl := &declaration.Declaration{Tables: []declaration.Table{tt.table}}
			p, err := Build(t.Context(), decl, config.New(map[declaration.TableName]config.Table{tableT: tt.settings}), db, Options{})
			if err != nil {
				t.Fatalf("Build() error = %v", err)
			}

			want := tt.want
			want.Table = tt.table
			if want.NotNull == nil {
				// existing makes every column NOT NULL.
				want.NotNull = want.Compare
			}
			if len(db.requests) != 1 || !reflect.DeepEqual(db.requests[0], want) {
				t.Errorf("Diff requests = %+v, want [%+v]", db.requests, want)
			}
			if len(db.counted) != 0 {
				t.Errorf("CountRows calls = %v, want none", db.counted)
			}
			wantMode := tt.settings.Mode
			if wantMode == "" {
				wantMode = config.ModeUpsert
			}
			wantTable := Table{Name: tableT, Mode: wantMode, Key: want.Key, Compare: want.Compare, PendingColumns: want.Pending}
			if len(p.Tables) != 1 || !reflect.DeepEqual(p.Tables[0], wantTable) {
				t.Errorf("plan tables = %+v, want [%+v]", p.Tables, wantTable)
			}
		})
	}
}

func TestBuildTables(t *testing.T) {
	t.Parallel()

	diff := TableDiff{
		Inserts: []Row{{Key: []Value{{Text: "2"}}, Values: []Value{{Text: "b"}}}},
		Updates: []Update{{Key: []Value{{Text: "1"}}, Changes: []Change{{Column: "name", Old: Value{Text: "a"}, New: Value{Null: true}}}}},
	}
	db := &fakeDB{
		infos: map[declaration.TableName]TableInfo{
			tableT: existing([]string{"id"}, "id", "name"),
			tableV: existing([]string{"id"}, "id"),
		},
		diffs:  map[declaration.TableName]TableDiff{tableT: diff},
		counts: map[declaration.TableName]int{tableU: 12},
	}
	decl := &declaration.Declaration{Tables: []declaration.Table{
		csvTable(tableT, "id", "name"),
		csvTable(tableU, "id"),
		csvTable(tableV, "id"),
	}}
	settings := config.New(map[declaration.TableName]config.Table{tableU: {Mode: config.ModeSync}})

	p, err := Build(t.Context(), decl, settings, db, Options{})
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}

	wantNames := [][]declaration.TableName{{tableT, tableU, tableV}}
	if !reflect.DeepEqual(db.describes, wantNames) {
		t.Errorf("Describe calls = %v, want %v", db.describes, wantNames)
	}
	if !reflect.DeepEqual(db.counted, []declaration.TableName{tableU}) {
		t.Errorf("CountRows calls = %v, want [%v]", db.counted, tableU)
	}
	var diffed []declaration.TableName
	for _, r := range db.requests {
		diffed = append(diffed, r.Table.Name)
	}
	if !reflect.DeepEqual(diffed, []declaration.TableName{tableT, tableV}) {
		t.Errorf("Diff calls = %v, want [%v %v]", diffed, tableT, tableV)
	}
	want := &Plan{Tables: []Table{
		{Name: tableT, Mode: config.ModeUpsert, Key: []string{"id"}, Compare: []string{"name"}, Diff: diff},
		{Name: tableU, Mode: config.ModeSync, PendingTable: true, DeclaredRows: 12},
		{Name: tableV, Mode: config.ModeUpsert, Key: []string{"id"}},
	}}
	if !reflect.DeepEqual(p, want) {
		t.Errorf("Build() = %+v, want %+v", p, want)
	}
}

func TestBuildWithoutSettings(t *testing.T) {
	t.Parallel()

	db := &fakeDB{infos: map[declaration.TableName]TableInfo{tableT: existing([]string{"id"}, "id")}}
	decl := &declaration.Declaration{Tables: []declaration.Table{csvTable(tableT, "id")}}
	p, err := Build(t.Context(), decl, nil, db, Options{})
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	if len(p.Tables) != 1 || p.Tables[0].Mode != config.ModeUpsert {
		t.Errorf("Build() = %+v, want one table in mode upsert", p)
	}
	if len(db.requests) != 1 || !db.requests[0].Updates || db.requests[0].Deletes {
		t.Errorf("Diff requests = %+v, want one with updates and without deletes", db.requests)
	}
}

func TestBuildNoTables(t *testing.T) {
	t.Parallel()

	db := &fakeDB{}
	p, err := Build(t.Context(), &declaration.Declaration{}, nil, db, Options{})
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	if len(p.Tables) != 0 || len(db.describes) != 0 {
		t.Errorf("Build() = %+v with %d calls of Describe, want no tables and no call", p, len(db.describes))
	}
}

func TestBuildErrors(t *testing.T) {
	t.Parallel()

	pk := []string{"id"}
	unique := func(keys ...[]string) func(*TableInfo) {
		return func(i *TableInfo) { i.UniqueKeys = keys }
	}
	tests := []struct {
		name     string
		table    declaration.Table
		info     TableInfo
		settings config.Table
		want     string
	}{
		{
			name:  "no primary key, no unique key, and no chosen key",
			table: csvTable(tableT, "id"),
			info:  existing(nil, "id"),
			want: `table a.t has neither a primary key nor a unique key, and a match key must be one of them: ` +
				`give the table a primary key in the schema, or a unique key that you name with key in [tables."a.t"] of data/kortopi.toml`,
		},
		{
			name:  "no primary key, a unique key, and no chosen key",
			table: csvTable(tableT, "id", "code"),
			info:  with(existing(nil, "id", "code"), unique([]string{"code"})),
			want:  `table a.t has no primary key: name its unique key ("code") with key in [tables."a.t"] of data/kortopi.toml`,
		},
		{
			name:  "no primary key, two unique keys, and no chosen key",
			table: csvTable(tableT, "id", "code"),
			info:  with(existing(nil, "id", "code"), unique([]string{"code"}, []string{"id"})),
			want:  `table a.t has no primary key: name one of its unique keys, ("code") or ("id"), with key in [tables."a.t"] of data/kortopi.toml`,
		},
		{
			// A plan refuses a key that may be NULL, so the advice names
			// only a key that can match rows.
			name:  "no primary key, and a unique key with a column that may be NULL",
			table: csvTable(tableT, "a", "b"),
			info:  with(with(existing(nil, "a", "b"), unique([]string{"a", "b"})), nullable("b")),
			want: `table a.t has no primary key, and its unique key ("a", "b") cannot match rows while column "b" may be NULL: ` +
				`make the column NOT NULL in the schema, and name the key with key in [tables."a.t"] of data/kortopi.toml, or give the table a primary key`,
		},
		{
			name:  "no primary key, and a unique key with two columns that may be NULL",
			table: csvTable(tableT, "a", "b"),
			info:  with(with(with(existing(nil, "a", "b"), unique([]string{"a", "b"})), nullable("a")), nullable("b")),
			want: `table a.t has no primary key, and its unique key ("a", "b") cannot match rows while columns "a" and "b" may be NULL: ` +
				`make the columns NOT NULL in the schema, and name the key with key in [tables."a.t"] of data/kortopi.toml, or give the table a primary key`,
		},
		{
			name:  "no primary key, and two unique keys with columns that may be NULL",
			table: csvTable(tableT, "a", "b", "c"),
			info:  with(with(with(existing(nil, "a", "b", "c"), unique([]string{"a", "b"}, []string{"c"})), nullable("b")), nullable("c")),
			want: `table a.t has no primary key, and its unique key ("a", "b") cannot match rows while column "b" may be NULL, ` +
				`and its unique key ("c") cannot match rows while column "c" may be NULL: ` +
				`make the columns of one of them NOT NULL in the schema, and name that key with key in [tables."a.t"] of data/kortopi.toml, or give the table a primary key`,
		},
		{
			name:  "no primary key, a unique key that may be NULL, and one that cannot",
			table: csvTable(tableT, "a", "b"),
			info:  with(with(existing(nil, "a", "b"), unique([]string{"a", "b"}, []string{"a"})), nullable("b")),
			want:  `table a.t has no primary key: name its unique key ("a") with key in [tables."a.t"] of data/kortopi.toml`,
		},
		{
			name:     "chosen key of a table without keys",
			table:    csvTable(tableT, "label"),
			info:     existing(nil, "label"),
			settings: config.Table{Key: []string{"label"}},
			want: `data/kortopi.toml: key ("label") of table a.t is neither the primary key nor a unique key of the table, and the table has neither: ` +
				`a match key must be one of them, so give the table a primary key or a unique key in the schema`,
		},
		{
			name:  "no primary key, and keys that cannot match rows",
			table: csvTable(tableT, "id", "code"),
			info: with(existing(nil, "id", "code"), func(i *TableInfo) {
				i.SetAsideKeys = []SetAsideKey{
					{Columns: []string{"id"}, Reason: "its index uses another collation than the column"},
					{Columns: []string{"code", "id"}, Reason: "its index is partial"},
				}
			}),
			want: `table a.t has no key that can match rows: the unique key ("id") cannot, because its index uses another collation than the column, ` +
				`and the unique key ("code", "id") cannot, because its index is partial: ` +
				`give the table a primary key or a unique key whose columns are NOT NULL and whose index uses the collation of each column and its default operator class, ` +
				`and name it with key in [tables."a.t"] of data/kortopi.toml if it is a unique key`,
		},
		{
			name:  "no primary key, a unique key, and a key that cannot match rows",
			table: csvTable(tableT, "id", "code"),
			info: with(with(existing(nil, "id", "code"), unique([]string{"id"})), func(i *TableInfo) {
				i.SetAsideKeys = []SetAsideKey{{Columns: []string{"code"}, Reason: "its index is partial"}}
			}),
			want: `table a.t has no primary key: name its unique key ("id") with key in [tables."a.t"] of data/kortopi.toml`,
		},
		{
			name:  "chosen key of a table whose keys cannot match rows",
			table: csvTable(tableT, "label", "code"),
			info: with(existing(nil, "label", "code"), func(i *TableInfo) {
				i.SetAsideKeys = []SetAsideKey{{Columns: []string{"code"}, Reason: "its index uses an operator class that is not the default for column \"code\""}}
			}),
			settings: config.Table{Key: []string{"label"}},
			want: `data/kortopi.toml: key ("label") of table a.t is neither the primary key nor a unique key of the table, and the table has no key that can match rows: ` +
				`the unique key ("code") cannot, because its index uses an operator class that is not the default for column "code": ` +
				`give the table a primary key or a unique key whose columns are NOT NULL and whose index uses the collation of each column and its default operator class`,
		},
		{
			// A partial index holds a part of the rows.
			name:  "no primary key, and a partial unique index",
			table: csvTable(tableT, "code"),
			info: with(existing(nil, "code"), func(i *TableInfo) {
				i.SetAsideKeys = []SetAsideKey{{Columns: []string{"code"}, Reason: "its index is partial", Structural: true}}
			}),
			want: `table a.t has no key that can match rows: the unique key ("code") cannot, because its index is partial: ` +
				`give the table a primary key, or a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, ` +
				`or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class, ` +
				`and name it with key in [tables."a.t"] of data/kortopi.toml if it is a unique key`,
		},
		{
			name:  "chosen key that a partial unique index holds",
			table: csvTable(tableT, "code"),
			info: with(existing(nil, "code"), func(i *TableInfo) {
				i.SetAsideKeys = []SetAsideKey{{Columns: []string{"code"}, Reason: "its index is partial", Structural: true}}
			}),
			settings: config.Table{Key: []string{"code"}},
			want: `data/kortopi.toml: key ("code") of table a.t is a unique key that cannot match rows, because its index is partial, and the table has no other key: ` +
				`give the table a primary key, or a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, ` +
				`or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class, ` +
				`and name it with key in [tables."a.t"] of data/kortopi.toml if it is a unique key`,
		},
		{
			// A primary key whose index is not valid is no match key, and
			// the table has it: the error names it as the primary key, and
			// the advice gives the step that makes it match rows, not a
			// primary key to add (ADR-0085).
			name:  "a primary key that cannot match rows",
			table: csvTable(tableT, "id", "name"),
			info:  with(existing(nil, "id", "name"), invalidPrimaryKey),
			want: `table a.t has no key that can match rows: the primary key ("id") cannot, because its index is not valid: ` +
				`make its index valid, or give the table a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, ` +
				`or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class, ` +
				`and name it with key in [tables."a.t"] of data/kortopi.toml`,
		},
		{
			name:  "a primary key and a unique key that cannot match rows",
			table: csvTable(tableT, "id", "code"),
			info: with(with(existing(nil, "id", "code"), invalidPrimaryKey), func(i *TableInfo) {
				i.SetAsideKeys = append(i.SetAsideKeys, SetAsideKey{Columns: []string{"code"}, Reason: "its index uses another collation than column \"code\""})
			}),
			want: `table a.t has no key that can match rows: the primary key ("id") cannot, because its index is not valid, ` +
				`and the unique key ("code") cannot, because its index uses another collation than column "code": ` +
				`make its index valid, or give the table a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, ` +
				`or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class, ` +
				`and name it with key in [tables."a.t"] of data/kortopi.toml`,
		},
		{
			name:  "a primary key that cannot match rows, and a unique key",
			table: csvTable(tableT, "id", "code"),
			info:  with(with(existing(nil, "id", "code"), invalidPrimaryKey), unique([]string{"code"})),
			want: `table a.t has no primary key that can match rows: the primary key ("id") cannot, because its index is not valid: ` +
				`name its unique key ("code") with key in [tables."a.t"] of data/kortopi.toml, or make its index valid`,
		},
		{
			name:  "a primary key that cannot match rows, and a unique key with a column that may be NULL",
			table: csvTable(tableT, "id", "code"),
			info:  with(with(with(existing(nil, "id", "code"), invalidPrimaryKey), unique([]string{"code"})), nullable("code")),
			want: `table a.t has no primary key that can match rows: the primary key ("id") cannot, because its index is not valid, ` +
				`and its unique key ("code") cannot match rows while column "code" may be NULL: ` +
				`make the column NOT NULL in the schema, and name the key with key in [tables."a.t"] of data/kortopi.toml, or make its index valid`,
		},
		{
			name:     "chosen key that is a primary key that cannot match rows",
			table:    csvTable(tableT, "id", "name"),
			info:     with(existing(nil, "id", "name"), invalidPrimaryKey),
			settings: config.Table{Key: []string{"id"}},
			want: `data/kortopi.toml: key ("id") of table a.t is the primary key, which cannot match rows, because its index is not valid, and the table has no other key: ` +
				`make its index valid, or give the table a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, ` +
				`or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class, ` +
				`and name it with key in [tables."a.t"] of data/kortopi.toml`,
		},
		{
			name:     "chosen key that is a primary key that cannot match rows, of a table with a unique key",
			table:    csvTable(tableT, "id", "code"),
			info:     with(with(existing(nil, "id", "code"), invalidPrimaryKey), unique([]string{"code"})),
			settings: config.Table{Key: []string{"id"}},
			want: `data/kortopi.toml: key ("id") of table a.t is the primary key, which cannot match rows, because its index is not valid: ` +
				`name the columns of one of its keys, ("code"), or make its index valid`,
		},
		{
			name:     "chosen key that is no key, of a table whose primary key cannot match rows",
			table:    csvTable(tableT, "id", "name"),
			info:     with(existing(nil, "id", "name"), invalidPrimaryKey),
			settings: config.Table{Key: []string{"name"}},
			want: `data/kortopi.toml: key ("name") of table a.t is neither the primary key nor a unique key of the table, and the table has no key that can match rows: ` +
				`the primary key ("id") cannot, because its index is not valid: ` +
				`make its index valid, or give the table a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, ` +
				`or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class`,
		},
		{
			name:     "chosen key that is no key, of a table whose primary key cannot match rows, with a unique key",
			table:    csvTable(tableT, "id", "name", "code"),
			info:     with(with(existing(nil, "id", "name", "code"), invalidPrimaryKey), unique([]string{"code"})),
			settings: config.Table{Key: []string{"name"}},
			want: `data/kortopi.toml: key ("name") of table a.t is neither the primary key nor a unique key of the table, so a match could be ambiguous, ` +
				`and the primary key ("id") cannot match rows, because its index is not valid: name the columns of one of its keys, ("code")`,
		},
		{
			// A table that can have no key, as one that holds a foreign
			// table as a partition: the error gives the reason and the step
			// of the table alone, whatever keys it has, and no key to give
			// the table or to name (ADR-0085).
			name:  "a table that can have no key, and has none",
			table: csvTable(tableT, "id", "name"),
			info:  with(existing(nil, "id", "name"), keyless),
			want:  `table a.t has no key that can match rows, and can have none: it holds a foreign table: declare its partitions`,
		},
		{
			name:  "a table that can have no key, with a primary key and a unique key that cannot match rows",
			table: csvTable(tableT, "id", "name"),
			info: with(with(with(existing(nil, "id", "name"), keyless), invalidPrimaryKey), func(i *TableInfo) {
				i.SetAsideKeys = append(i.SetAsideKeys, SetAsideKey{Columns: []string{"name"}, Reason: "its index is not valid", Structural: true})
			}),
			want: `table a.t has no key that can match rows, and can have none: it holds a foreign table: declare its partitions`,
		},
		{
			name:     "chosen key that is the primary key of a table that can have no key",
			table:    csvTable(tableT, "id", "name"),
			info:     with(with(existing(nil, "id", "name"), keyless), invalidPrimaryKey),
			settings: config.Table{Key: []string{"id"}},
			want: `data/kortopi.toml: key ("id") of table a.t cannot match rows, since the table has no key that can match rows, and can have none: ` +
				`it holds a foreign table: declare its partitions`,
		},
		{
			// The key names a column twice, which matters no more than any
			// other key would.
			name:     "chosen key that is no key, of a table that can have no key",
			table:    csvTable(tableT, "id", "name"),
			info:     with(existing(nil, "id", "name"), keyless),
			settings: config.Table{Key: []string{"name", "name"}},
			want: `data/kortopi.toml: key ("name", "name") of table a.t cannot match rows, since the table has no key that can match rows, and can have none: ` +
				`it holds a foreign table: declare its partitions`,
		},
		{
			// An index of an expression holds no column of its own, so the
			// error names the index.
			name:  "chosen key of a table with a unique index of an expression",
			table: csvTable(tableT, "id", "code"),
			info: with(existing(pk, "id", "code"), func(i *TableInfo) {
				i.SetAsideKeys = []SetAsideKey{{Index: "t_lower_code", Expression: "lower(code)", Reason: "it holds an expression", Structural: true}}
			}),
			settings: config.Table{Key: []string{"code"}},
			want: `data/kortopi.toml: key ("code") of table a.t is neither the primary key nor a unique key of the table, so a match could be ambiguous, ` +
				`and the unique index "t_lower_code" on (lower(code)) cannot match rows, because it holds an expression: ` +
				`name the columns of one of its keys, ("id")`,
		},
		{
			name:  "chosen key of a table whose only unique index holds an expression",
			table: csvTable(tableT, "code"),
			info: with(existing(nil, "code"), func(i *TableInfo) {
				i.SetAsideKeys = []SetAsideKey{{Index: "t_lower_code", Expression: "lower(code)", Reason: "it holds an expression", Structural: true}}
			}),
			settings: config.Table{Key: []string{"code"}},
			want: `data/kortopi.toml: key ("code") of table a.t is neither the primary key nor a unique key of the table, and the table has no key that can match rows: ` +
				`the unique index "t_lower_code" on (lower(code)) cannot, because it holds an expression: ` +
				`give the table a primary key, or a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, ` +
				`or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class`,
		},
		{
			name:     "chosen key column in another case than the table",
			table:    csvTable(tableT, "id", "Code"),
			info:     with(existing(pk, "id", "code"), unique([]string{"code"})),
			settings: config.Table{Key: []string{"Code"}},
			want:     `data/a/t.csv: column "Code" is not a column of table a.t, but column "code" is, whose name differs only in white space or case: write the name as the table has it`,
		},
		{
			name:     "chosen key as the table names it, declared in another case",
			table:    csvTable(tableT, "id", "Code"),
			info:     with(existing(pk, "id", "code"), unique([]string{"code"})),
			settings: config.Table{Key: []string{"code"}},
			want:     `data/a/t.csv: column "Code" is not a column of table a.t, but column "code" is, whose name differs only in white space or case: write the name as the table has it`,
		},
		{
			name:  "primary key column declared in another case",
			table: csvTable(tableT, "ID", "name"),
			info:  existing(pk, "id", "name"),
			want:  `data/a/t.csv: column "ID" is not a column of table a.t, but column "id" is, whose name differs only in white space or case: write the name as the table has it`,
		},
		{
			name:  "primary key column not declared",
			table: csvTable(tableT, "name"),
			info:  existing(pk, "id", "name"),
			want:  `data/a/t.csv: column "id" of the primary key of table a.t is not declared, so no row can be matched: add the column to the file, or name another key with key in data/kortopi.toml`,
		},
		{
			// A file that another program wrote with semicolons, or with
			// tabs, has a header of one column that holds them.
			name:  "a header of one column that holds semicolons",
			table: csvTable(tableT, "id;name"),
			info:  existing(pk, "id", "name"),
			want: `data/a/t.csv: column "id" of the primary key of table a.t is not declared, so no row can be matched: ` +
				`the header names one column, "id;name", which holds semicolons, and a CSV file separates its fields with commas: ` +
				`write the file with commas, add the column to the file, or name another key with key in data/kortopi.toml`,
		},
		{
			name:     "a header of one column that holds tabs, and a chosen key",
			table:    csvTable(tableT, "code\tname"),
			info:     with(existing(pk, "id", "code", "name"), unique([]string{"code"})),
			settings: config.Table{Key: []string{"code"}},
			want: `data/a/t.csv: key column "code" of table a.t is not declared, so no row can be matched: ` +
				`the header names one column, "code\tname", which holds tabs, and a CSV file separates its fields with commas: ` +
				`write the file with commas, add the column to the file, or name another key with key in data/kortopi.toml`,
		},
		{
			name:  "columns of a composite primary key not declared",
			table: csvTable(tableT, "name"),
			info:  existing([]string{"code", "version"}, "code", "version", "name"),
			want: `data/a/t.csv: column "code" of the primary key of table a.t is not declared, so no row can be matched: add the column to the file, or name another key with key in data/kortopi.toml` + "\n" +
				`data/a/t.csv: column "version" of the primary key of table a.t is not declared, so no row can be matched: add the column to the file, or name another key with key in data/kortopi.toml`,
		},
		{
			name:     "chosen key that is not unique",
			table:    csvTable(tableT, "id", "name"),
			info:     with(existing(pk, "id", "name", "code"), unique([]string{"code"})),
			settings: config.Table{Key: []string{"name"}},
			want:     `data/kortopi.toml: key ("name") of table a.t is neither the primary key nor a unique key of the table, so a match could be ambiguous: name the columns of one of its keys, ("id") or ("code")`,
		},
		{
			name:  "chosen key that is a unique key that cannot match rows",
			table: csvTable(tableT, "id", "name", "code"),
			info: with(existing(pk, "id", "name", "code"), func(i *TableInfo) {
				i.SetAsideKeys = []SetAsideKey{
					{Columns: []string{"name"}, Reason: "its index is partial"},
					{Columns: []string{"name", "code"}, Reason: "its index uses another collation than the column"},
				}
			}),
			settings: config.Table{Key: []string{"code", "name"}},
			want:     `data/kortopi.toml: key ("code", "name") of table a.t is a unique key that cannot match rows, because its index uses another collation than the column: name the columns of one of its keys, ("id")`,
		},
		{
			name:     "chosen key that is part of a unique key",
			table:    csvTable(tableT, "a", "b"),
			info:     with(existing(pk, "id", "a", "b"), unique([]string{"a", "b"})),
			settings: config.Table{Key: []string{"a"}},
			want:     `data/kortopi.toml: key ("a") of table a.t is neither the primary key nor a unique key`,
		},
		{
			name:     "chosen key that holds a unique key and more",
			table:    csvTable(tableT, "a", "b"),
			info:     with(existing(pk, "id", "a", "b"), unique([]string{"a"})),
			settings: config.Table{Key: []string{"a", "b"}},
			want:     `data/kortopi.toml: key ("a", "b") of table a.t is neither the primary key nor a unique key`,
		},
		{
			name:     "chosen key column that may be NULL",
			table:    csvTable(tableT, "code", "name"),
			info:     with(with(existing(pk, "id", "code", "name"), unique([]string{"code"})), nullable("code")),
			settings: config.Table{Key: []string{"code"}},
			want:     `data/kortopi.toml: key column "code" of table a.t may be NULL, so a match could be ambiguous: make the column NOT NULL, or name another key`,
		},
		{
			name:     "chosen key column not declared",
			table:    csvTable(tableT, "name"),
			info:     with(existing(pk, "id", "code", "name"), unique([]string{"code"})),
			settings: config.Table{Key: []string{"code"}},
			want:     `data/a/t.csv: key column "code" of table a.t is not declared, so no row can be matched: add the column to the file, or name another key with key in data/kortopi.toml`,
		},
		{
			name:     "chosen key column that waits for the schema change",
			table:    csvTable(tableT, "code", "name"),
			info:     existing(pk, "id", "name"),
			settings: config.Table{Key: []string{"code"}},
			want:     `table a.t has no column "code" yet, and no row can be matched by a key column that waits for the schema change: apply the schema first, or name another key with key in data/kortopi.toml`,
		},
		{
			// The key column that the file declares in another case has its
			// error, and the key column before it keeps its own.
			name:     "chosen key with an unknown column and a column in another case",
			table:    csvTable(tableT, "id", "Code"),
			info:     with(existing(pk, "id", "code"), unique([]string{"code"})),
			settings: config.Table{Key: []string{"zone", "Code"}},
			want: `data/a/t.csv: column "Code" is not a column of table a.t, but column "code" is, whose name differs only in white space or case: write the name as the table has it` + "\n" +
				`data/kortopi.toml: key of table a.t names column "zone", which the table does not have: correct the key`,
		},
		{
			name:     "chosen key column that the table does not have",
			table:    csvTable(tableT, "code", "name"),
			info:     with(existing(pk, "id", "code", "name"), unique([]string{"code"})),
			settings: config.Table{Key: []string{"cod"}},
			want:     `data/kortopi.toml: key of table a.t names column "cod", which the table does not have: correct the key`,
		},
		{
			name:     "chosen key that names a column twice",
			table:    csvTable(tableT, "code"),
			info:     with(existing(pk, "id", "code"), unique([]string{"code"})),
			settings: config.Table{Key: []string{"code", "code"}},
			want:     `data/kortopi.toml: key of table a.t names column "code" twice: name each column once`,
		},
		{
			name:  "generated column",
			table: csvTable(tableT, "id", "total"),
			info: with(existing(pk, "id", "total"), func(i *TableInfo) {
				i.Columns[1].Generated = true
			}),
			want: `data/a/t.csv: column "total" of table a.t is generated, so the database computes its value: remove the column from the file`,
		},
		{
			name:  "identity column outside the key",
			table: csvTable(tableT, "id", "serial"),
			info: with(existing(pk, "id", "serial"), func(i *TableInfo) {
				i.Columns[1].IdentityAlways = true
			}),
			want: `data/a/t.csv: column "serial" of table a.t is an identity column that the database always generates, so an update cannot change it: remove the column from the file, or make it part of the match key`,
		},
		{
			name:  "a column with a space before its name",
			table: csvTable(tableT, "id", " name", "floor"),
			info:  existing(pk, "id", "name"),
			want:  `data/a/t.csv: column " name" is not a column of table a.t, but column "name" is, whose name differs only in white space or case: write the name as the table has it`,
		},
		{
			name:  "a column in another case",
			table: csvTable(tableT, "id", "NAME"),
			info:  existing(pk, "id", "name", "Name"),
			want:  `data/a/t.csv: column "NAME" is not a column of table a.t, but column "name" or column "Name" is, whose name differs only in white space or case: write the name as the table has it`,
		},
		{
			name:     "unknown mode",
			table:    csvTable(tableT, "id"),
			info:     existing(pk, "id"),
			settings: config.Table{Mode: "merge"},
			want:     `data/kortopi.toml: mode "merge" of table a.t is unknown: use insert, upsert, or sync`,
		},
		{
			name:  "every mistake of one table",
			table: csvTable(tableT, "total", "name"),
			info: with(with(existing(pk, "id", "code", "name", "total"), unique([]string{"code"})), func(i *TableInfo) {
				nullable("code")(i)
				i.Columns[3].Generated = true
			}),
			settings: config.Table{Key: []string{"code"}, Mode: "merge"},
			want: `data/kortopi.toml: mode "merge" of table a.t is unknown: use insert, upsert, or sync` + "\n" +
				`data/a/t.csv: column "total" of table a.t is generated, so the database computes its value: remove the column from the file` + "\n" +
				`data/kortopi.toml: key column "code" of table a.t may be NULL, so a match could be ambiguous: make the column NOT NULL, or name another key` + "\n" +
				`data/a/t.csv: key column "code" of table a.t is not declared, so no row can be matched: add the column to the file, or name another key with key in data/kortopi.toml`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			db := &fakeDB{infos: map[declaration.TableName]TableInfo{tableT: tt.info}}
			decl := &declaration.Declaration{Dir: "data", Tables: []declaration.Table{tt.table}}
			p, err := Build(t.Context(), decl, config.New(map[declaration.TableName]config.Table{tableT: tt.settings}), db, Options{})
			if err == nil {
				t.Fatalf("Build() = %+v, want an error", p)
			}
			if want := filepath.FromSlash(tt.want); !strings.HasPrefix(err.Error(), want) || strings.Count(err.Error(), "\n") != strings.Count(want, "\n") {
				t.Errorf("Build() error =\n%v\nwant\n%v", err, tt.want)
			}
			if len(db.requests) != 0 || len(db.counted) != 0 {
				t.Errorf("Build() called Diff %d times and CountRows %d times, want no call", len(db.requests), len(db.counted))
			}
		})
	}
}

// A rule on a kind of statement that the mode of a table writes is a
// mistake of the table, reported with its other mistakes before any row is
// compared (ADR-0038). A rule on a kind that the mode never writes is not.
func TestBuildRules(t *testing.T) {
	t.Parallel()

	rules := []Rule{{Name: "a_log", Event: RuleOnInsert}, {Name: "b_keep", Event: RuleOnUpdate}, {Name: "c_soft", Event: RuleOnDelete}}
	onInsert := `table a.t has rule "a_log" ON INSERT, and kortopi does not write through rules, ` +
		`because a rule makes the statements of an apply write other rows than the plan shows: ` +
		`replace the rule with a trigger, or leave the table out of the declaration`
	onUpdate := `table a.t has rule "b_keep" ON UPDATE, and kortopi does not write through rules, ` +
		`because a rule makes the statements of an apply write other rows than the plan shows: ` +
		`replace the rule with a trigger, give the table mode insert in [tables."a.t"] of data/kortopi.toml, which updates no row, ` +
		`or leave the table out of the declaration`
	onDelete := `table a.t has rule "c_soft" ON DELETE, and kortopi does not write through rules, ` +
		`because a rule makes the statements of an apply write other rows than the plan shows: ` +
		`replace the rule with a trigger, give the table mode upsert in [tables."a.t"] of data/kortopi.toml, which deletes no row, ` +
		`or leave the table out of the declaration`
	tests := []struct {
		name  string
		mode  config.Mode
		rules []Rule
		want  []string
	}{
		{name: "every rule in mode sync", mode: config.ModeSync, rules: rules, want: []string{onInsert, onUpdate, onDelete}},
		{name: "inserts and updates in mode upsert", mode: config.ModeUpsert, rules: rules, want: []string{onInsert, onUpdate}},
		{name: "inserts in mode insert", mode: config.ModeInsert, rules: rules, want: []string{onInsert}},
		{name: "a rule on a kind that the mode does not write", mode: config.ModeInsert, rules: rules[1:]},
		{name: "no rule", mode: config.ModeSync},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			info := with(existing([]string{"id"}, "id", "name"), func(i *TableInfo) { i.Rules = tt.rules })
			db := &fakeDB{infos: map[declaration.TableName]TableInfo{tableT: info}}
			decl := &declaration.Declaration{Dir: "data", Tables: []declaration.Table{csvTable(tableT, "id", "name")}}
			settings := config.New(map[declaration.TableName]config.Table{tableT: {Mode: tt.mode}})
			_, err := Build(t.Context(), decl, settings, db, Options{})
			if len(tt.want) == 0 {
				if err != nil || len(db.requests) != 1 {
					t.Errorf("Build() = %v with %d calls of Diff, want a plan", err, len(db.requests))
				}
				return
			}
			want := filepath.FromSlash(strings.Join(tt.want, "\n"))
			if err == nil || err.Error() != want {
				t.Errorf("Build() error =\n%v\nwant\n%v", err, want)
			}
			if len(db.requests) != 0 {
				t.Errorf("Build() called Diff %d times, want no call", len(db.requests))
			}
		})
	}

	// The rules come with the other mistakes of the table.
	info := with(existing([]string{"id"}, "id", "name"), func(i *TableInfo) { i.Rules = rules[:1] })
	db := &fakeDB{infos: map[declaration.TableName]TableInfo{tableT: info}}
	decl := &declaration.Declaration{Dir: "data", Tables: []declaration.Table{csvTable(tableT, "name")}}
	_, err := Build(t.Context(), decl, nil, db, Options{})
	want := filepath.FromSlash(onInsert + "\n" +
		`data/a/t.csv: column "id" of the primary key of table a.t is not declared, so no row can be matched: add the column to the file, or name another key with key in data/kortopi.toml`)
	if err == nil || err.Error() != want {
		t.Errorf("Build() error =\n%v\nwant\n%v", err, want)
	}
}

func TestBuildErrorsOfSeveralTables(t *testing.T) {
	t.Parallel()

	db := &fakeDB{infos: map[declaration.TableName]TableInfo{
		tableT: existing(nil, "id"),
		tableV: existing(nil, "id"),
	}}
	decl := &declaration.Declaration{Tables: []declaration.Table{
		csvTable(tableT, "id"),
		csvTable(tableU, "id"),
		csvTable(tableV, "id"),
	}}
	_, err := Build(t.Context(), decl, nil, db, Options{})

	want := `table a.t has neither a primary key nor a unique key, and a match key must be one of them: give the table a primary key in the schema, or a unique key that you name with key in [tables."a.t"] of kortopi.toml` + "\n" +
		`table c.v has neither a primary key nor a unique key, and a match key must be one of them: give the table a primary key in the schema, or a unique key that you name with key in [tables."c.v"] of kortopi.toml`
	if err == nil || err.Error() != want {
		t.Errorf("Build() error =\n%v\nwant\n%v", err, want)
	}
	if len(db.requests) != 0 || len(db.counted) != 0 {
		t.Errorf("Build() called Diff %d times and CountRows %d times, want no call", len(db.requests), len(db.counted))
	}
}

func TestBuildDatabaseErrors(t *testing.T) {
	t.Parallel()

	errDB := errors.New("connection reset")
	decl := &declaration.Declaration{Tables: []declaration.Table{
		csvTable(tableT, "id"),
		csvTable(tableU, "id"),
		csvTable(tableV, "id"),
	}}
	infos := map[declaration.TableName]TableInfo{
		tableT: existing([]string{"id"}, "id"),
		tableV: existing([]string{"id"}, "id"),
	}
	tests := []struct {
		name        string
		db          *fakeDB
		want        string
		wantDiffs   int
		wantCounted int
	}{
		{
			name: "describe",
			db:   &fakeDB{infos: infos, describeErr: errDB},
			want: errDB.Error(),
		},
		{
			name: "diff stops at the first table",
			db:   &fakeDB{infos: infos, diffErr: errDB},
			want: errDB.Error(), wantDiffs: 1,
		},
		{
			name: "count stops before the next table",
			db:   &fakeDB{infos: infos, countErr: errDB},
			want: errDB.Error(), wantDiffs: 1, wantCounted: 1,
		},
		{
			name: "a table that describe leaves out",
			db:   &fakeDB{infos: infos, omit: true},
			want: "the database reported nothing about table b.u",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			p, err := Build(t.Context(), decl, nil, tt.db, Options{})
			if err == nil || err.Error() != tt.want {
				t.Fatalf("Build() = %+v, %v, want error %q", p, err, tt.want)
			}
			if len(tt.db.describes) != 1 || len(tt.db.requests) != tt.wantDiffs || len(tt.db.counted) != tt.wantCounted {
				t.Errorf("Build() called Describe %d, Diff %d, and CountRows %d times, want 1, %d, and %d",
					len(tt.db.describes), len(tt.db.requests), len(tt.db.counted), tt.wantDiffs, tt.wantCounted)
			}
		})
	}
}

// A NOT NULL column without a default that the declaration does not name is
// a mistake of a table with rows to insert, and only of such a table.
func TestBuildMissingValues(t *testing.T) {
	t.Parallel()

	// The table has a column for each case: declared, nullable, with a
	// default, and the one that every new row would lack.
	info := TableInfo{Exists: true, PrimaryKey: []string{"id"}, Columns: []ColumnInfo{
		{Name: "id", NotNull: true},
		{Name: "created_by", NotNull: true},
		{Name: "note"},
		{Name: "created_at", NotNull: true, HasDefault: true},
		{Name: "owner", NotNull: true},
	}}
	inserts := func(n int) TableDiff {
		rows := make([]Row, n)
		for i := range rows {
			rows[i] = Row{Key: []Value{{Text: strconv.Itoa(i)}}}
		}
		return TableDiff{Inserts: rows}
	}
	errDB := errors.New("connection reset")
	mistake := func(table, column, rows string) string {
		return filepath.FromSlash("data/"+table[:1]+"/"+table[2:]+".csv") + `: column "` + column + `" of table ` + table +
			" is NOT NULL and has no default, and the declaration does not name it, so " + rows +
			` to insert would get no value for it: declare the column, give it a value in on_insert of [tables."` + table + `"] in ` +
			filepath.FromSlash("data/kortopi.toml") + ", or give it a default in the schema"
	}
	tests := []struct {
		name      string
		diffs     map[declaration.TableName]TableDiff
		diffErrs  map[declaration.TableName]error
		settings  map[declaration.TableName]config.Table
		want      string
		wantDiffs int
	}{
		{name: "no rows to insert", diffs: map[declaration.TableName]TableDiff{tableT: {Deletes: []Row{{}}}}, wantDiffs: 2},
		{
			name:  "one row to insert",
			diffs: map[declaration.TableName]TableDiff{tableT: inserts(1)},
			want:  mistake("a.t", "created_by", "the row") + "\n" + mistake("a.t", "owner", "the row"),
			// The other table is compared all the same, to find its
			// mistakes in the same run.
			wantDiffs: 2,
		},
		{
			name:  "rows to insert in both tables",
			diffs: map[declaration.TableName]TableDiff{tableT: inserts(2), tableU: inserts(3)},
			want: mistake("a.t", "created_by", "the 2 rows") + "\n" + mistake("a.t", "owner", "the 2 rows") + "\n" +
				mistake("b.u", "created_by", "the 3 rows") + "\n" + mistake("b.u", "owner", "the 3 rows"),
			wantDiffs: 2,
		},
		{
			name:      "an error of the database after a mistake",
			diffs:     map[declaration.TableName]TableDiff{tableT: inserts(1)},
			diffErrs:  map[declaration.TableName]error{tableU: errDB},
			want:      mistake("a.t", "created_by", "the row") + "\n" + mistake("a.t", "owner", "the row") + "\n" + errDB.Error(),
			wantDiffs: 2,
		},
		{
			// A column that on_insert gives a value gets one in every new
			// row: only the other column is a mistake, and only of the
			// table whose settings name the column.
			name:  "a column with a value in on_insert",
			diffs: map[declaration.TableName]TableDiff{tableT: inserts(1), tableU: inserts(1)},
			settings: map[declaration.TableName]config.Table{
				tableT: {OnInsert: []config.InsertValue{{Column: "created_by", Value: "kortopi"}}},
			},
			want:      mistake("a.t", "owner", "the row") + "\n" + mistake("b.u", "created_by", "the row") + "\n" + mistake("b.u", "owner", "the row"),
			wantDiffs: 2,
		},
		{
			name:  "every such column with a value in on_insert",
			diffs: map[declaration.TableName]TableDiff{tableT: inserts(1)},
			settings: map[declaration.TableName]config.Table{
				tableT: {OnInsert: []config.InsertValue{{Column: "created_by", Value: "kortopi"}, {Column: "owner", Value: ""}}},
			},
			wantDiffs: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			db := &fakeDB{infos: map[declaration.TableName]TableInfo{tableT: info, tableU: info}, diffs: tt.diffs, diffErrs: tt.diffErrs}
			decl := &declaration.Declaration{Dir: "data", Tables: []declaration.Table{csvTable(tableT, "id", "note"), csvTable(tableU, "id")}}
			p, err := Build(t.Context(), decl, config.New(tt.settings), db, Options{})
			if tt.want == "" {
				if err != nil {
					t.Errorf("Build() error = %v", err)
				}
			} else if err == nil || err.Error() != tt.want {
				t.Errorf("Build() = %+v, %v, want the error\n%s", p, err, tt.want)
			}
			if len(db.requests) != tt.wantDiffs {
				t.Errorf("Build() called Diff %d times, want %d", len(db.requests), tt.wantDiffs)
			}
			if tt.diffErrs != nil && !errors.Is(err, errDB) {
				t.Errorf("Build() error = %v, want it to hold %v", err, errDB)
			}
		})
	}
}

// A declared table that the database does not have, while it has a table or
// a schema whose name differs only in white space or case, is a mistake that
// Build reports with the other mistakes, before any row is loaded. Without
// such a name, the table waits for the schema change.
func TestBuildNearNames(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		info TableInfo
		want string
	}{
		{
			name: "a table in another case",
			info: TableInfo{NearNames: []declaration.TableName{{Schema: "a", Name: "T"}, {Schema: "A", Name: "t"}}},
			want: `data/a/t.csv: table a.t does not exist, but table a.T or table A.t does, whose name differs only in white space or case: write the name as the database has it`,
		},
		{
			name: "a schema in another case",
			info: TableInfo{NearSchemas: []string{"A"}},
			want: `data/a/t.csv: schema "a" of table a.t does not exist, but schema "A" does, whose name differs only in white space or case: write the name as the database has it`,
		},
		{name: "a table that waits for the schema change", info: TableInfo{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			db := &fakeDB{infos: map[declaration.TableName]TableInfo{tableT: tt.info, tableU: existing([]string{"id"}, "id", "NAME")}}
			decl := &declaration.Declaration{Dir: "data", Tables: []declaration.Table{csvTable(tableT, "id"), csvTable(tableU, "id", "name")}}
			if tt.want == "" {
				decl.Tables = decl.Tables[:1]
			}
			p, err := Build(t.Context(), decl, nil, db, Options{})
			if tt.want == "" {
				if err != nil || !p.Tables[0].PendingTable {
					t.Errorf("Build() = %+v, %v, want table a.t pending", p, err)
				}
				return
			}
			// The column of b.u in another case is reported in the same run.
			want := filepath.FromSlash(tt.want) + "\n" + filepath.FromSlash(`data/b/u.csv: column "name" is not a column of table b.u, but column "NAME" is`)
			if err == nil || !strings.HasPrefix(err.Error(), want) {
				t.Errorf("Build() = %+v, %v, want the error\n%s", p, err, want)
			}
			if len(db.requests) != 0 || len(db.counted) != 0 {
				t.Errorf("Build() called Diff %d times and CountRows %d times, want no call", len(db.requests), len(db.counted))
			}
		})
	}
}

// The names of the tests in two Unicode normalization forms: ガス is U+30AC
// U+30B9 in NFC, and U+30AB U+3099 U+30B9 in NFD; デ is U+30C7 in NFC, and
// U+30C6 U+3099 in NFD; ガ is U+30AC in NFC, and U+30AB U+3099 in NFD. A
// name in NFD prints with the escape of U+3099.
const (
	gasNFC     = "\u30ac\u30b9"
	gasNFD     = "\u30ab\u3099\u30b9"
	gasPrinted = `"` + "\u30ab" + `\u3099` + "\u30b9" + `"`
	deNFC      = "\u30c7"
	deNFD      = "\u30c6\u3099"
	dePrinted  = `"` + "\u30c6" + `\u3099"`
	gaNFC      = "\u30ac"
	gaNFD      = "\u30ab\u3099"
	gaPrinted  = `"` + "\u30ab" + `\u3099"`
)

// A declared name that differs from a name of the database only in its
// Unicode normalization form is a mistake too, not a name that waits for a
// schema change, for a table, a schema, and a column alike: the two print
// the same, so the error shows the escapes of the name that is not in NFC,
// says in which forms the two are, and, for a CSV file, what to rename
// (ADR-0059).
func TestBuildNearNamesInAnotherForm(t *testing.T) {
	t.Parallel()

	tbl := func(schema, name string) declaration.TableName {
		return declaration.TableName{Schema: schema, Name: name}
	}
	rename := ": rename the file, or, on a file system that stores names in another form, declare the rows in a SQL file"
	tests := []struct {
		name     string
		table    declaration.Table
		info     TableInfo
		settings map[declaration.TableName]config.Table
		want     string
	}{
		{
			name:  "a file name in NFD",
			table: csvTable(tbl(deNFC, gasNFD), "id"),
			info:  TableInfo{NearNames: []declaration.TableName{tbl(deNFC, gasNFC)}},
			want: `"data/` + deNFC + `/` + "\u30ab" + `\u3099` + "\u30b9" + `.csv": table ` + deNFC + `.` + gasPrinted + ` does not exist, but table ` + deNFC + `.` + gasNFC + ` does, ` +
				`whose name differs only in its Unicode normalization form (NFD in the path of the file, NFC in the database): write the name as the database has it` + rename,
		},
		{
			name:  "a file name in NFC, and the table in NFD",
			table: csvTable(tbl(deNFC, gasNFC), "id"),
			info:  TableInfo{NearNames: []declaration.TableName{tbl(deNFC, gasNFD)}},
			want: `data/` + deNFC + `/` + gasNFC + `.csv: table ` + deNFC + `.` + gasNFC + ` does not exist, but table ` + deNFC + `.` + gasPrinted + ` does, ` +
				`whose name differs only in its Unicode normalization form (NFC in the path of the file, NFD in the database): write the name as the database has it` + rename,
		},
		{
			name:  "the directory of the schema in NFD",
			table: csvTable(tbl(deNFD, gasNFC), "id"),
			info:  TableInfo{NearNames: []declaration.TableName{tbl(deNFC, gasNFC)}},
			want: `"data/` + "\u30c6" + `\u3099/` + gasNFC + `.csv": table ` + dePrinted + `.` + gasNFC + ` does not exist, but table ` + deNFC + `.` + gasNFC + ` does, ` +
				`whose name differs only in its Unicode normalization form (NFD in the path of the file, NFC in the database): write the name as the database has it: ` +
				`rename the directory of the schema, or, on a file system that stores names in another form, declare the rows in a SQL file`,
		},
		{
			name:  "both in NFD",
			table: csvTable(tbl(deNFD, gasNFD), "id"),
			info:  TableInfo{NearNames: []declaration.TableName{tbl(deNFC, gasNFC)}},
			want: `"data/` + "\u30c6" + `\u3099/` + "\u30ab" + `\u3099` + "\u30b9" + `.csv": table ` + dePrinted + `.` + gasPrinted + ` does not exist, but table ` + deNFC + `.` + gasNFC + ` does, ` +
				`whose name differs only in its Unicode normalization form (NFD in the path of the file, NFC in the database): write the name as the database has it: ` +
				`rename the directory of the schema and the file, or, on a file system that stores names in another form, declare the rows in a SQL file`,
		},
		{
			name:  "a schema alone in NFD",
			table: csvTable(tbl(deNFD, "t"), "id"),
			info:  TableInfo{NearSchemas: []string{deNFC}},
			want: `"data/` + "\u30c6" + `\u3099/t.csv": schema ` + dePrinted + ` of table ` + dePrinted + `.t does not exist, but schema "` + deNFC + `" does, ` +
				`whose name differs only in its Unicode normalization form (NFD in the path of the file, NFC in the database): write the name as the database has it: ` +
				`rename the directory of the schema, or, on a file system that stores names in another form, declare the rows in a SQL file`,
		},
		{
			// The statements of a SQL file name the table, so there is no
			// file to rename.
			name:  "a SQL file",
			table: inSeedSQL(csvTable(tbl(deNFC, gasNFD), "id")),
			info:  TableInfo{NearNames: []declaration.TableName{tbl(deNFC, gasNFC)}},
			want: `data/seed.sql: table ` + deNFC + `.` + gasPrinted + ` does not exist, but table ` + deNFC + `.` + gasNFC + ` does, ` +
				`whose name differs only in its Unicode normalization form (NFD in the file, NFC in the database): write the name as the database has it`,
		},
		{
			// Café: e followed by U+0301 in NFD, U+00E9 in NFC.
			name:  "a name in another case and form",
			table: csvTable(tbl("a", "Cafe\u0301"), "id"),
			info:  TableInfo{NearNames: []declaration.TableName{tbl("a", "café")}},
			want: `"data/a/Cafe\u0301.csv": table a."Cafe\u0301" does not exist, but table a.` + "café" + ` does, ` +
				`whose name differs only in white space or case and in its Unicode normalization form (NFD in the path of the file, NFC in the database): ` +
				`write the name as the database has it` + rename,
		},
		{
			name:  "a column of the file in NFD",
			table: csvTable(tbl(deNFC, gasNFC), "id", gaNFD),
			info:  existing([]string{"id"}, "id", gaNFC),
			want: `data/` + deNFC + `/` + gasNFC + `.csv: column ` + gaPrinted + ` is not a column of table ` + deNFC + `.` + gasNFC + `, but column "` + gaNFC + `" is, ` +
				`whose name differs only in its Unicode normalization form (NFD in the file, NFC in the table): write the name as the table has it`,
		},
		{
			name:     "a column of on_insert in NFD",
			table:    csvTable(tbl(deNFC, gasNFC), "id"),
			info:     existing([]string{"id"}, "id", gaNFC),
			settings: map[declaration.TableName]config.Table{tbl(deNFC, gasNFC): {OnInsert: []config.InsertValue{{Column: gaNFD, Value: "x"}}}},
			want: `data/kortopi.toml: on_insert of table ` + deNFC + `.` + gasNFC + ` names column ` + gaPrinted + `, which is not a column of the table, but column "` + gaNFC + `" is, ` +
				`whose name differs only in its Unicode normalization form (NFD in kortopi.toml, NFC in the table): write the name as the table has it`,
		},
		{
			name:     "a column of the key in NFD",
			table:    csvTable(tbl(deNFC, gasNFC), "id", gaNFC),
			info:     with(existing([]string{"id"}, "id", gaNFC), func(i *TableInfo) { i.UniqueKeys = [][]string{{gaNFC}} }),
			settings: map[declaration.TableName]config.Table{tbl(deNFC, gasNFC): {Key: []string{gaNFD}}},
			want: `data/kortopi.toml: key of table ` + deNFC + `.` + gasNFC + ` names column ` + gaPrinted + `, which is not a column of the table, but column "` + gaNFC + `" is, ` +
				`whose name differs only in its Unicode normalization form (NFD in kortopi.toml, NFC in the table): write the name as the table has it`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			db := &fakeDB{infos: map[declaration.TableName]TableInfo{tt.table.Name: tt.info}}
			decl := &declaration.Declaration{Dir: "data", Tables: []declaration.Table{tt.table}}
			// With and without --no-pending, the error is the same.
			for _, opts := range []Options{{}, {NoPending: true}} {
				p, err := Build(t.Context(), decl, config.New(tt.settings), db, opts)
				if want := filepath.FromSlash(tt.want); err == nil || err.Error() != want {
					t.Errorf("Build(%+v) = %+v, %v, want the error\n%s", opts, p, err, want)
				}
			}
			if len(db.requests) != 0 || len(db.counted) != 0 {
				t.Errorf("Build() called Diff %d times and CountRows %d times, want no call", len(db.requests), len(db.counted))
			}
		})
	}
}

// A file whose name differs from that of a table only in its form, next to
// the file of the table itself, cannot be renamed to that name: the error
// says to declare the rows of both in the file of the table (ADR-0059).
func TestBuildNearNameDeclaredToo(t *testing.T) {
	t.Parallel()

	nfc, nfd := declaration.TableName{Schema: deNFC, Name: gasNFC}, declaration.TableName{Schema: deNFC, Name: gasNFD}
	db := &fakeDB{infos: map[declaration.TableName]TableInfo{nfc: existing([]string{"id"}, "id"), nfd: {NearNames: []declaration.TableName{nfc}}}}
	decl := &declaration.Declaration{Dir: "data", Tables: []declaration.Table{csvTable(nfd, "id"), csvTable(nfc, "id")}}
	_, err := Build(t.Context(), decl, nil, db, Options{})
	want := filepath.FromSlash(`"data/` + deNFC + `/` + "\u30ab" + `\u3099` + "\u30b9" + `.csv": table ` + deNFC + `.` + gasPrinted + ` does not exist, but table ` + deNFC + `.` + gasNFC + ` does, ` +
		`whose name differs only in its Unicode normalization form (NFD in the path of the file, NFC in the database): write the name as the database has it: ` +
		`data/` + deNFC + `/` + gasNFC + `.csv declares table ` + deNFC + `.` + gasNFC + ` already, so declare the rows of both in that file`)
	if err == nil || err.Error() != want {
		t.Errorf("Build() = %v, want\n%s", err, want)
	}

	// One SQL file that names both: the rows are in that file already.
	decl.Tables = []declaration.Table{inSeedSQL(csvTable(nfd, "id")), inSeedSQL(csvTable(nfc, "id"))}
	_, err = Build(t.Context(), decl, nil, db, Options{})
	want = filepath.FromSlash(`data/seed.sql: table `+deNFC+`.`+gasPrinted+` does not exist, but table `+deNFC+`.`+gasNFC+` does, `) +
		`whose name differs only in its Unicode normalization form (NFD in the file, NFC in the database): write the name as the database has it`
	if err == nil || err.Error() != want {
		t.Errorf("Build() of one SQL file = %v, want\n%s", err, want)
	}
}

// With NoPending, every declared table and column that the database does not
// have is a mistake, one error for each, reported with the other mistakes
// before any row is loaded. A name that differs from a name of the database
// only in white space or case keeps its own error.
func TestBuildNoPending(t *testing.T) {
	t.Parallel()

	missingTable := func(table string) string {
		return filepath.FromSlash("data/"+table[:1]+"/"+table[2:]+".csv") + ": table " + table +
			" does not exist in the database, and without --no-pending it would wait for the schema change: " +
			"correct the name, or apply the schema change that adds the table"
	}
	missingColumn := func(table, column string) string {
		return filepath.FromSlash("data/"+table[:1]+"/"+table[2:]+".csv") + ": column " + strconv.Quote(column) + " of table " + table +
			" does not exist in the database, and without --no-pending it would wait for the schema change: " +
			"correct the name, or apply the schema change that adds the column"
	}
	// a.t has the columns id, name, and sort_order; b.u and c.v do not exist.
	infos := map[declaration.TableName]TableInfo{tableT: existing([]string{"id"}, "id", "name", "sort_order")}
	tableWithSpace := declaration.TableName{Schema: "a", Name: "t v"}
	tests := []struct {
		name     string
		tables   []declaration.Table
		infos    map[declaration.TableName]TableInfo
		settings map[declaration.TableName]config.Table
		want     string
	}{
		{
			name:   "a table that the database lacks",
			tables: []declaration.Table{csvTable(tableT, "id", "name"), csvTable(tableU, "id")},
			want:   missingTable("b.u"),
		},
		{
			name:   "a misspelled column",
			tables: []declaration.Table{csvTable(tableT, "id", "name", "sortorder")},
			want:   missingColumn("a.t", "sortorder"),
		},
		{
			name:   "a column with a space inside its name",
			tables: []declaration.Table{csvTable(tableT, "id", "sort order")},
			want:   missingColumn("a.t", "sort order"),
		},
		{
			// The table is named as in the other errors of its columns.
			name:   "a column of a table whose name holds a space",
			tables: []declaration.Table{csvTable(tableWithSpace, "id", "floor", "total")},
			infos: map[declaration.TableName]TableInfo{
				tableWithSpace: with(existing([]string{"id"}, "id", "total"), func(i *TableInfo) { i.Columns[1].Generated = true }),
			},
			want: missingColumn("a.t v", "floor") + "\n" +
				filepath.FromSlash(`data/a/t v.csv: column "total" of table a.t v is generated, so the database computes its value: remove the column from the file`),
		},
		{
			name:   "columns and a table",
			tables: []declaration.Table{csvTable(tableT, "id", "floor", "name", "wing"), csvTable(tableU, "id")},
			want:   missingColumn("a.t", "floor") + "\n" + missingColumn("a.t", "wing") + "\n" + missingTable("b.u"),
		},
		{
			name:   "several tables",
			tables: []declaration.Table{csvTable(tableT, "id"), csvTable(tableU, "id"), csvTable(tableV, "code")},
			want:   missingTable("b.u") + "\n" + missingTable("c.v"),
		},
		{
			name:   "with names in another case",
			tables: []declaration.Table{csvTable(tableT, "id", "Name", "floor"), csvTable(tableU, "id"), csvTable(tableV, "id")},
			infos: map[declaration.TableName]TableInfo{
				tableT: infos[tableT],
				tableU: {NearNames: []declaration.TableName{{Schema: "b", Name: "U"}}},
			},
			want: filepath.FromSlash(`data/a/t.csv: column "Name" is not a column of table a.t, but column "name" is, whose name differs only in white space or case: write the name as the table has it`) + "\n" +
				missingColumn("a.t", "floor") + "\n" +
				filepath.FromSlash(`data/b/u.csv: table b.u does not exist, but table b.U does, whose name differs only in white space or case: write the name as the database has it`) + "\n" +
				missingTable("c.v"),
		},
		{
			// A schema in another case gets its own error, and no error
			// of --no-pending.
			name:   "with a schema in another case",
			tables: []declaration.Table{csvTable(tableU, "id"), csvTable(tableV, "id")},
			infos:  map[declaration.TableName]TableInfo{tableU: {NearSchemas: []string{"B"}}},
			want: filepath.FromSlash(`data/b/u.csv: schema "b" of table b.u does not exist, but schema "B" does, whose name differs only in white space or case: write the name as the database has it`) + "\n" +
				missingTable("c.v"),
		},
		{
			// Both errors name the SQL file, which declares both tables.
			name:   "a SQL file that declares a table that the database lacks and a missing column",
			tables: []declaration.Table{inSeedSQL(csvTable(tableT, "id", "floor")), inSeedSQL(csvTable(tableU, "id"))},
			want: filepath.FromSlash("data/seed.sql") + `: column "floor" of table a.t does not exist in the database, and without --no-pending it would wait for the schema change: ` +
				"correct the name, or apply the schema change that adds the column\n" +
				filepath.FromSlash("data/seed.sql") + ": table b.u does not exist in the database, and without --no-pending it would wait for the schema change: " +
				"correct the name, or apply the schema change that adds the table",
		},
		{
			name:   "with the other mistakes of a table",
			tables: []declaration.Table{csvTable(tableT, "name", "floor"), csvTable(tableU, "id")},
			settings: map[declaration.TableName]config.Table{
				tableT: {Mode: "merge"},
				tableU: {Mode: "merge"},
			},
			want: filepath.FromSlash(`data/kortopi.toml: mode "merge" of table a.t is unknown: use insert, upsert, or sync`) + "\n" +
				missingColumn("a.t", "floor") + "\n" +
				filepath.FromSlash(`data/a/t.csv: column "id" of the primary key of table a.t is not declared, so no row can be matched: add the column to the file, or name another key with key in data/kortopi.toml`) + "\n" +
				filepath.FromSlash(`data/kortopi.toml: mode "merge" of table b.u is unknown: use insert, upsert, or sync`) + "\n" +
				missingTable("b.u"),
		},
		{
			// The column is the mistake, not the key that names it.
			name:   "a key column that the table lacks",
			tables: []declaration.Table{csvTable(tableT, "code", "name")},
			infos: map[declaration.TableName]TableInfo{
				tableT: with(infos[tableT], func(i *TableInfo) { i.UniqueKeys = [][]string{{"name"}} }),
			},
			settings: map[declaration.TableName]config.Table{tableT: {Key: []string{"code"}}},
			want:     missingColumn("a.t", "code"),
		},
		{
			// The key column before the one that the table lacks keeps its
			// error.
			name:   "a key with an unknown column and a column that the table lacks",
			tables: []declaration.Table{csvTable(tableT, "code", "name")},
			infos: map[declaration.TableName]TableInfo{
				tableT: with(infos[tableT], func(i *TableInfo) { i.UniqueKeys = [][]string{{"name"}} }),
			},
			settings: map[declaration.TableName]config.Table{tableT: {Key: []string{"zone", "code"}}},
			want: missingColumn("a.t", "code") + "\n" +
				filepath.FromSlash(`data/kortopi.toml: key of table a.t names column "zone", which the table does not have: correct the key`),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			db := &fakeDB{infos: infos}
			if tt.infos != nil {
				db.infos = tt.infos
			}
			decl := &declaration.Declaration{Dir: "data", Tables: tt.tables}
			p, err := Build(t.Context(), decl, config.New(tt.settings), db, Options{NoPending: true})
			if err == nil || err.Error() != tt.want {
				t.Errorf("Build() = %+v, %v, want the error\n%s", p, err, tt.want)
			}
			if len(db.requests) != 0 || len(db.counted) != 0 {
				t.Errorf("Build() called Diff %d times and CountRows %d times, want no call", len(db.requests), len(db.counted))
			}
		})
	}
}

// Without a table or a column that the database lacks, NoPending changes
// nothing: the plan, and the calls of the database, are those without it.
func TestBuildNoPendingWithoutPendingNames(t *testing.T) {
	t.Parallel()

	diff := TableDiff{Inserts: []Row{{Key: []Value{{Text: "2"}}, Values: []Value{{Text: "b"}}}}}
	decl := &declaration.Declaration{Dir: "data", Tables: []declaration.Table{csvTable(tableT, "id", "name"), csvTable(tableV, "id")}}
	newDB := func() *fakeDB {
		return &fakeDB{
			infos: map[declaration.TableName]TableInfo{
				tableT: existing([]string{"id"}, "id", "name"),
				tableV: existing([]string{"id"}, "id"),
			},
			diffs: map[declaration.TableName]TableDiff{tableT: diff},
		}
	}
	without, noPending := newDB(), newDB()
	want, err := Build(t.Context(), decl, nil, without, Options{})
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	got, err := Build(t.Context(), decl, nil, noPending, Options{NoPending: true})
	if err != nil {
		t.Fatalf("Build() with NoPending error = %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Build() with NoPending = %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(noPending.describes, without.describes) || !reflect.DeepEqual(noPending.requests, without.requests) || len(noPending.counted) != 0 {
		t.Errorf("Build() with NoPending called Describe %v, Diff %+v, and CountRows %v, want %v, %+v, and none",
			noPending.describes, noPending.requests, noPending.counted, without.describes, without.requests)
	}
}

// --schema narrows the declaration before Build, so NoPending sees only the
// declared tables of the named schemas.
func TestBuildNoPendingNarrowedBySchema(t *testing.T) {
	t.Parallel()

	full := &declaration.Declaration{Dir: "data", Tables: []declaration.Table{csvTable(tableT, "id"), csvTable(tableU, "id")}}
	tests := []struct {
		schema string
		want   string
	}{
		{schema: "a"},
		{
			schema: "b",
			want: filepath.FromSlash("data/b/u.csv") + ": table b.u does not exist in the database, and without --no-pending it would wait for the schema change: " +
				"correct the name, or apply the schema change that adds the table",
		},
	}
	for _, tt := range tests {
		t.Run(tt.schema, func(t *testing.T) {
			t.Parallel()

			decl, err := full.OnlySchemas([]string{tt.schema})
			if err != nil {
				t.Fatal(err)
			}
			db := &fakeDB{infos: map[declaration.TableName]TableInfo{tableT: existing([]string{"id"}, "id")}}
			p, err := Build(t.Context(), decl, nil, db, Options{NoPending: true})
			if tt.want == "" {
				if err != nil || len(p.Tables) != 1 || p.Tables[0].Name != tableT {
					t.Errorf("Build() = %+v, %v, want the plan of a.t alone", p, err)
				}
				return
			}
			if err == nil || err.Error() != tt.want {
				t.Errorf("Build() = %+v, %v, want the error\n%s", p, err, tt.want)
			}
		})
	}
}

// A partition declared together with a partitioned table above it declares
// its rows twice, at any depth of partitioning: Build stops before any row is
// loaded, and names both tables and both files. A partition alone, or a
// partitioned table alone, is planned, and the plan marks the partition as
// one (ADR-0084).
func TestBuildPartitionDeclaredWithItsParent(t *testing.T) {
	t.Parallel()

	root := declaration.TableName{Schema: "s", Name: "events"}
	child := declaration.TableName{Schema: "s", Name: "events_2026"}
	grandchild := declaration.TableName{Schema: "s", Name: "events_2026_06"}
	infos := map[declaration.TableName]TableInfo{
		root:       existing([]string{"id"}, "id"),
		child:      with(existing([]string{"id"}, "id"), func(i *TableInfo) { i.PartitionOf = []declaration.TableName{root} }),
		grandchild: with(existing([]string{"id"}, "id"), func(i *TableInfo) { i.PartitionOf = []declaration.TableName{child, root} }),
	}
	twice := func(table, phrase, files string) string {
		return "table " + table + " is " + phrase + ", and both tables are declared, " + filepath.FromSlash(files) + ": " +
			"the rows of a partition are rows of its partitioned table too, so these rows would be declared twice: declare only one of the two tables"
	}
	inSQL := func(name declaration.TableName) declaration.Table {
		table := csvTable(name, "id")
		table.Format, table.File = declaration.SQL, "seed.sql"
		return table
	}
	tests := []struct {
		name      string
		tables    []declaration.Table
		want      string
		partition bool
	}{
		{name: "a partition alone", tables: []declaration.Table{csvTable(child, "id")}, partition: true},
		{name: "a partitioned table alone", tables: []declaration.Table{csvTable(root, "id")}},
		{
			name:   "a partition and its parent",
			tables: []declaration.Table{csvTable(root, "id"), csvTable(child, "id")},
			want:   twice("s.events_2026", "a partition of table s.events", "in data/s/events_2026.csv and data/s/events.csv"),
		},
		{
			name:   "a partition of a partition and the root",
			tables: []declaration.Table{csvTable(root, "id"), csvTable(grandchild, "id")},
			want: twice("s.events_2026_06", "a partition of table s.events, through table s.events_2026",
				"in data/s/events_2026_06.csv and data/s/events.csv"),
		},
		{
			name:   "three levels",
			tables: []declaration.Table{csvTable(root, "id"), csvTable(child, "id"), csvTable(grandchild, "id")},
			want: twice("s.events_2026", "a partition of table s.events", "in data/s/events_2026.csv and data/s/events.csv") + "\n" +
				twice("s.events_2026_06", "a partition of table s.events_2026", "in data/s/events_2026_06.csv and data/s/events_2026.csv") + "\n" +
				twice("s.events_2026_06", "a partition of table s.events, through table s.events_2026", "in data/s/events_2026_06.csv and data/s/events.csv"),
		},
		{
			name:   "both in one SQL file",
			tables: []declaration.Table{inSQL(root), inSQL(child)},
			want:   twice("s.events_2026", "a partition of table s.events", "both in data/seed.sql"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			db := &fakeDB{infos: infos}
			decl := &declaration.Declaration{Dir: "data", Tables: tt.tables}
			p, err := Build(t.Context(), decl, nil, db, Options{})
			if tt.want == "" {
				if err != nil {
					t.Errorf("Build() error = %v", err)
				}
				if len(db.requests) != len(tt.tables) {
					t.Errorf("Build() called Diff %d times, want %d", len(db.requests), len(tt.tables))
				}
				if p != nil && p.Tables[0].Partition != tt.partition {
					t.Errorf("Build() Partition = %v, want %v", p.Tables[0].Partition, tt.partition)
				}
				return
			}
			if err == nil || err.Error() != tt.want {
				t.Errorf("Build() = %+v, %v, want the error\n%s", p, err, tt.want)
			}
			if len(db.requests) != 0 {
				t.Errorf("Build() called Diff %d times, want no call", len(db.requests))
			}
		})
	}
}
