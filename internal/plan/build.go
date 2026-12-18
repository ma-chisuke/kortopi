package plan

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/text/unicode/norm"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// Build computes the plan of decl against db, for the tables of decl in their
// order.
//
// Build asks the database once what it knows about the declared tables. It then
// settles the match key and the columns of each table (ADR-0011, ADR-0012,
// ADR-0016) and lets the database compare the rows of each table that exists,
// with the kinds of change that the mode of the table allows (ADR-0013).
//
// Mistakes in the declaration or the settings are reported together, one error
// for each, before the database loads any row. With opts.NoPending, a declared
// table or column that the database does not have is such a mistake. So is a
// value of on_insert that the database does not read by the type of its
// column, which the database checks for each table with such values before
// any row is loaded (ADR-0035). A column
// that the rows to insert of a table would lack, NOT NULL and without a
// default, shows only with the difference, and so does a declared row that
// the deletions of the plan would delete or change through a foreign key,
// which Build learns when it asks the database for the effect of the
// deletions, once every table is compared (ADR-0039); such mistakes of all
// tables are reported together after the comparison. For a table whose plan
// writes explicit values into columns that own a sequence, Build asks the
// database where the sequences stand and where an apply would move them
// (ADR-0045). For a plan with rows to delete, Build asks the database then
// about the tables that the settings name in allow_unplanned_changes
// (ADR-0051). For a plan with a row to insert, update, or delete, Build asks
// the database last for the names of the triggers, the rules, and the event
// triggers that its run can fire (ADR-0081); a plan without one asks
// nothing, since its run writes no row. An error of the database stops the
// build at once. The contract does not tie such an error to one table, so
// Build cannot tell an error in the rows of one table, after which the next
// table could still be compared, from an error of the session, such as a
// broken connection, which would repeat for every table that follows.
func Build(ctx context.Context, decl *declaration.Declaration, settings *config.Settings, db Database, opts Options) (*Plan, error) {
	if len(decl.Tables) == 0 {
		return &Plan{}, nil
	}
	infos, err := db.Describe(ctx, decl.Names())
	if err != nil {
		return nil, err
	}

	settingsFile := filepath.Join(decl.Dir, config.FileName)
	tables := make([]Table, len(decl.Tables))
	requests := make([]DiffRequest, len(decl.Tables))
	declared := make(map[declaration.TableName]*declaration.Table, len(decl.Tables))
	for i := range decl.Tables {
		declared[decl.Tables[i].Name] = &decl.Tables[i]
	}
	var errs []error
	for i := range decl.Tables {
		dt := &decl.Tables[i]
		info, ok := infos[dt.Name]
		if !ok {
			return nil, fmt.Errorf("the database reported nothing about table %s", dt.Name)
		}
		s := settings.Table(dt.Name)
		updates, deletes, err := kinds(settingsFile, dt.Name, s.Mode)
		if err != nil {
			errs = append(errs, err)
		}
		tables[i] = Table{Name: dt.Name, Mode: s.Mode}
		if !info.Exists {
			if err := nearTable(decl.Dir, dt.Path(decl.Dir), dt, info, declared); err != nil {
				errs = append(errs, err)
			} else if opts.NoPending {
				errs = append(errs, fmt.Errorf("%s: table %s does not exist in the database, and without --no-pending it would wait for the schema change: "+
					"correct the name, or apply the schema change that adds the table",
					dt.Path(decl.Dir), FormatTable(dt.Name)))
			}
			tables[i].PendingTable = true
			continue
		}
		errs = append(errs, declaredTwice(decl.Dir, dt, info.PartitionOf, declared)...)
		tables[i].Partition = len(info.PartitionOf) > 0
		errs = append(errs, ruleErrors(settingsFile, dt.Name, info.Rules, updates, deletes)...)
		c := &check{table: dt, file: dt.Path(decl.Dir), settingsFile: settingsFile, info: info, noPending: opts.NoPending}
		cols, tableErrs := c.settle(s.Key)
		values, pendingValues, valueErrs, err := c.onInsert(ctx, db, s)
		errs = append(append(errs, tableErrs...), valueErrs...)
		if err != nil {
			return nil, joinAfter(errs, err)
		}
		if len(tableErrs) > 0 || len(valueErrs) > 0 {
			continue
		}
		tables[i].Key = cols.key
		tables[i].Compare = cols.compare
		tables[i].PendingColumns = cols.pending
		tables[i].PendingOnInsert = pendingValues
		tables[i].OnInsert = values
		requests[i] = DiffRequest{
			Table:    *dt,
			Key:      cols.key,
			Compare:  cols.compare,
			NotNull:  c.notNull(cols.compare),
			Pending:  cols.pending,
			Updates:  updates,
			Deletes:  deletes,
			OnInsert: values,
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	// A table whose rows to insert lack a value that the table needs is a
	// mistake that only the difference shows. Such mistakes are collected,
	// and the error of the database that stops the build comes after them.
	for i := range tables {
		if tables[i].PendingTable {
			n, err := db.CountRows(ctx, decl.Tables[i])
			if err != nil {
				return nil, joinAfter(errs, err)
			}
			tables[i].DeclaredRows = n
			continue
		}
		diff, err := db.Diff(ctx, requests[i])
		if err != nil {
			return nil, joinAfter(errs, err)
		}
		tables[i].Diff = diff
		dt := &decl.Tables[i]
		if n := len(diff.Inserts); n > 0 {
			errs = append(errs, missingValues(dt, dt.Path(decl.Dir), settingsFile, infos[dt.Name], tables[i].OnInsert, n)...)
		}
		if columns := writtenColumns(&tables[i], infos[dt.Name]); len(columns) > 0 {
			if tables[i].Sequences, err = db.Sequences(ctx, dt.Name, columns); err != nil {
				return nil, joinAfter(errs, err)
			}
		}
	}
	conflicts, err := effects(ctx, db, decl, tables)
	if err != nil {
		return nil, joinAfter(errs, err)
	}
	if errs = append(errs, conflicts...); len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	p := &Plan{Tables: tables}
	if p.Unplanned, err = unplanned(ctx, db, settings, settingsFile, tables); err != nil {
		return nil, err
	}
	if writes := Writing(tables); len(writes) > 0 {
		if p.Triggers, err = db.Triggers(ctx, writes); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// unplanned asks the database about the tables that the settings name in
// allow_unplanned_changes, for a plan with a row to insert, to update, or to
// delete (ADR-0051, ADR-0084). A plan without one asks nothing: an apply of
// it writes nothing, and checks nothing that the setting lifts. A name that
// differs from a table of the database only in its Unicode normalization
// form is a mistake, whose error names settingsFile.
func unplanned(ctx context.Context, db Database, settings *config.Settings, settingsFile string, tables []Table) ([]UnplannedTable, error) {
	names := settings.UnplannedChanges()
	if len(names) == 0 || len(Writing(tables)) == 0 {
		return nil, nil
	}
	u, err := db.Unplanned(ctx, names)
	if err != nil {
		return nil, err
	}
	if len(u) != len(names) {
		return nil, fmt.Errorf("the database reported %d of the %d tables of %s", len(u), len(names), config.UnplannedKey)
	}
	// A name that the database lacks waits for a schema change, but one
	// that differs from a table of the database only in its Unicode
	// normalization form is a mistake: the two print the same, and the
	// setting would not cover the table (ADR-0059).
	var errs []error
	for _, t := range u {
		if t.Missing && len(t.Near) > 0 {
			errs = append(errs, fmt.Errorf("%s: %s names table %s, which does not exist, but %s: write the name as the database has it",
				settingsFile, config.UnplannedKey, FormatTable(t.Name), NearTables(t.Name, t.Near, config.FileName)))
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return u, nil
}

// effects asks the database for the effect of the deletions of the tables
// that have rows to delete, in the order of the plan, and sets the effect of
// each (ADR-0039). It returns a mistake for each conflict: declared rows
// that the deletions would delete or change, so that the declaration
// contradicts itself. err is an error of the database.
func effects(ctx context.Context, db Database, decl *declaration.Declaration, tables []Table) (mistakes []error, err error) {
	names := Deleting(tables)
	if len(names) == 0 {
		return nil, nil
	}
	e, err := db.Effects(ctx, names)
	if err != nil {
		return nil, err
	}
	if len(e.Tables) != len(names) {
		return nil, fmt.Errorf("the database reported the effect of the deletions of %d tables, not of %d", len(e.Tables), len(names))
	}
	for j, name := range names {
		tables[slices.IndexFunc(tables, func(t Table) bool { return t.Name == name })].Effect = e.Tables[j]
	}
	return ConflictMistakes(decl, tables, e.Conflicts, false)
}

// Deleting returns the names of the tables with rows to delete, in the order
// of tables: the tables whose effect Database.Effects computes.
func Deleting(tables []Table) []declaration.TableName {
	var names []declaration.TableName
	for i := range tables {
		if len(tables[i].Diff.Deletes) > 0 {
			names = append(names, tables[i].Name)
		}
	}
	return names
}

// ConflictMistakes returns a mistake for each conflict, with the file that
// declares its rows and the match key of its table. afterWrites marks
// conflicts that the walk found again after the inserts and updates of an
// apply. err is an error of the database: a conflict in a table that the plan
// does not compare.
func ConflictMistakes(decl *declaration.Declaration, tables []Table, conflicts []Conflict, afterWrites bool) (mistakes []error, err error) {
	for _, c := range conflicts {
		k := slices.IndexFunc(tables, func(t Table) bool { return t.Name == c.Table })
		if k < 0 {
			return nil, fmt.Errorf("the database reported a conflict in table %s, which the plan does not compare", c.Table)
		}
		file := decl.Tables[k].Path(decl.Dir)
		if afterWrites {
			mistakes = append(mistakes, ConflictAfterWrites(file, tables[k].Key, c))
		} else {
			mistakes = append(mistakes, ConflictError(file, tables[k].Key, c))
		}
	}
	return mistakes, nil
}

// declaredTwice returns an error for each table of partitionOf, the
// partitioned tables whose rows include the rows of the partition t, that
// the declaration declares too: the files of the two tables would declare the
// same rows twice, and an apply would insert them twice.
func declaredTwice(dir string, t *declaration.Table, partitionOf []declaration.TableName, declared map[declaration.TableName]*declaration.Table) []error {
	var errs []error
	for i, name := range partitionOf {
		parent, ok := declared[name]
		if !ok {
			continue
		}
		files := "in " + t.Path(dir) + " and " + parent.Path(dir)
		if t.File == parent.File {
			files = "both in " + t.Path(dir)
		}
		errs = append(errs, fmt.Errorf("table %s is %s, and both tables are declared, %s: "+
			"the rows of a partition are rows of its partitioned table too, so these rows would be declared twice: declare only one of the two tables",
			t.Name, PartitionPhrase(partitionOf, i), files))
	}
	return errs
}

// ruleErrors returns an error for each rule of a table that rewrites a kind
// of statement that the mode of the table writes: an insert in every mode,
// an update when updates is true, and a deletion when deletes is true
// (ADR-0038). Such a rule changes what the statements of an apply write, and
// a rule that adds statements, such as DO ALSO, does not change the number
// of rows that they report, so an apply could not tell. A rule on a kind of
// statement that the mode never writes cannot fire, and is no mistake.
func ruleErrors(settingsFile string, name declaration.TableName, rules []Rule, updates, deletes bool) []error {
	var errs []error
	for _, r := range rules {
		other := ""
		switch r.Event {
		case RuleOnInsert:
		case RuleOnUpdate:
			if !updates {
				continue
			}
			other = fmt.Sprintf(", give the table mode %s in [tables.%s] of %s, which updates no row",
				config.ModeInsert, strconv.Quote(name.String()), settingsFile)
		case RuleOnDelete:
			if !deletes {
				continue
			}
			other = fmt.Sprintf(", give the table mode %s in [tables.%s] of %s, which deletes no row",
				config.ModeUpsert, strconv.Quote(name.String()), settingsFile)
		default:
			continue
		}
		errs = append(errs, fmt.Errorf("table %s has rule %q ON %s, and kortopi does not write through rules, "+
			"because a rule makes the statements of an apply write other rows than the plan shows: "+
			"replace the rule with a trigger%s, or leave the table out of the declaration", name, r.Name, r.Event, other))
	}
	return errs
}

// PartitionPhrase says how a partition belongs to the partitioned table
// partitionOf[i], where partitionOf is TableInfo.PartitionOf of the
// partition: "a partition of table s.p", or "a partition of table s.root,
// through table s.p" for a partition of a partition.
func PartitionPhrase(partitionOf []declaration.TableName, i int) string {
	phrase := "a partition of table " + partitionOf[i].String()
	if i > 0 {
		through := make([]string, i)
		for j, name := range partitionOf[:i] {
			through[j] = name.String()
		}
		phrase += ", through table " + strings.Join(through, " and table ")
	}
	return phrase
}

// nearTable returns an error for a declared table that does not exist when
// the database has a table, or else a schema, whose name differs from the
// declared one only in white space, case, or Unicode normalization form:
// such a name is a mistake, not a table that waits for a schema change. file
// is the declaring file, dir the data directory, and declared the declared
// tables, by their names.
func nearTable(dir, file string, t *declaration.Table, info TableInfo, declared map[declaration.TableName]*declaration.Table) error {
	name := t.Name
	switch {
	case len(info.NearNames) > 0:
		near, kind, schemaDiffers, nameDiffers := nearTables(name, info.NearNames, declaredIn(t))
		advice := renameAdvice(t, kind, schemaDiffers, nameDiffers)
		// The table of the database is declared too, in a file of its
		// name, where a rename would collide: the rows of both belong there.
		for _, n := range info.NearNames {
			if d := declared[n]; d != nil && d.File != t.File {
				advice = "write the name as the database has it: " + pathText(d.Path(dir)) + " declares table " + FormatTable(n) + " already, so declare the rows of both in that file"
				break
			}
		}
		return fmt.Errorf("%s: table %s does not exist, but %s: %s", pathText(file), FormatTable(name), near, advice)
	case len(info.NearSchemas) > 0:
		kind := 0
		for _, s := range info.NearSchemas {
			kind |= difference(name.Schema, s)
		}
		return fmt.Errorf("%s: schema %s of table %s does not exist, but %s does, whose name differs only in %s: %s",
			pathText(file), declaration.QuoteName(name.Schema), FormatTable(name), alternatives("schema", info.NearSchemas),
			nearPhrase(kind, declaration.Forms(name.Schema, declaredIn(t), info.NearSchemas, "the database")), renameAdvice(t, kind, true, false))
	}
	return nil
}

// NearTables names the tables near, whose names differ from the name of
// table name, which the database does not have, only in white space, case,
// or Unicode normalization form, for its error: "table a.T or table A.t
// does, whose name differs only in white space or case". in says where name
// comes from, for a difference in form, as in "--table".
func NearTables(name declaration.TableName, near []declaration.TableName, in string) string {
	text, _, _, _ := nearTables(name, near, in)
	return text
}

// nearTables returns the text of NearTables, the ways in which name differs
// from the tables near, and whether a schema and a name of a table differ.
func nearTables(name declaration.TableName, near []declaration.TableName, in string) (text string, kind int, schemaDiffers, nameDiffers bool) {
	tables := make([]string, len(near))
	for i, n := range near {
		tables[i] = "table " + FormatTable(n)
		kind |= difference(name.Schema, n.Schema) | difference(name.Name, n.Name)
		schemaDiffers, nameDiffers = schemaDiffers || n.Schema != name.Schema, nameDiffers || n.Name != name.Name
	}
	text = strings.Join(tables, " or ") + " does, whose name differs only in " + nearPhrase(kind, declaration.TableForms(name, in, near, "the database"))
	return text, kind, schemaDiffers, nameDiffers
}

// pathText returns a path as such a message names it: as it is, or, when it
// is not in NFC, in double quotes with each character that NFC would replace
// as an escape, so that it shows apart from the path in NFC.
func pathText(p string) string {
	if declaration.NotNFC(p) {
		return declaration.QuoteNFC(p)
	}
	return p
}

// The ways in which a declared name differs from a name of the database that
// equals it once the white space around the declared name is trimmed, both
// are in Unicode normalization form NFC, and case is folded (ADR-0031,
// ADR-0059).
const (
	differsInCase = 1 << iota
	differsInForm
)

// difference returns how the declared name differs from near, a name of the
// database that equals it as above: in white space or case, in its Unicode
// normalization form, or in both. Equal names do not differ.
func difference(declared, near string) int {
	switch {
	case declared == near:
		return 0
	case declaration.SameNFC(declared, near):
		return differsInForm
	case strings.EqualFold(strings.TrimSpace(declared), near):
		return differsInCase
	}
	return differsInCase | differsInForm
}

// nearPhrase returns what follows "whose name differs only in" in the error
// of a declared name that differs from the names of the database in the ways
// of kind. forms says in which forms the names are written, as
// declaration.Forms writes it, for a difference in their form.
func nearPhrase(kind int, forms string) string {
	switch kind {
	case differsInForm:
		return "its Unicode normalization form (" + forms + ")"
	case differsInCase | differsInForm:
		return "white space or case and in its Unicode normalization form (" + forms + ")"
	}
	return "white space or case"
}

// declaredIn says where the declaration of t writes the name of its table,
// for a message: the path of a CSV file, or the statements of a SQL file.
func declaredIn(t *declaration.Table) string {
	if t.Format == declaration.CSV {
		return "the path of the file"
	}
	return "the file"
}

// renameAdvice says what to do about a declared table whose name differs
// from a name of the database in the ways of kind. A name in another
// Unicode normalization form looks the same as the right one, so for a CSV
// file the advice names what to rename, and the way out of a file system
// that stores names in another form, where no file can have the name of the
// table: a SQL file, whose statements hold the name.
func renameAdvice(t *declaration.Table, kind int, schemaDiffers, nameDiffers bool) string {
	const advice = "write the name as the database has it"
	if kind&differsInForm == 0 || t.Format != declaration.CSV {
		return advice
	}
	what := "file"
	switch {
	case schemaDiffers && nameDiffers:
		what = "directory of the schema and the file"
	case schemaDiffers:
		what = "directory of the schema"
	}
	return advice + ": rename the " + what + ", or, on a file system that stores names in another form, declare the rows in a SQL file"
}

// nearColumns returns the columns of the table whose names equal name once
// the white space around name is trimmed, both are in NFC, and case is
// folded.
func (c *check) nearColumns(name string) []string {
	return NearColumns(c.info.Columns, name)
}

// NearColumns returns the columns whose names equal name once the white
// space around name is trimmed, both are in NFC, and case is folded.
func NearColumns(columns []ColumnInfo, name string) []string {
	var near []string
	want := norm.NFC.String(strings.TrimSpace(name))
	for _, col := range columns {
		if col.Name != name && strings.EqualFold(norm.NFC.String(col.Name), want) {
			near = append(near, col.Name)
		}
	}
	return near
}

// NearColumnsText names the columns near of a table, whose names differ
// from name only in white space, case, or Unicode normalization form, for
// the error of a column name that the table does not have: `column "name"
// is, whose name differs only in white space or case`. in says where name
// comes from, for a difference in form.
func NearColumnsText(name, in string, near []string) string {
	return alternatives("column", near) + " is, whose name differs only in " + columnPhrase(name, in, near)
}

// columnPhrase returns what follows "whose name differs only in" in the error
// of a column name that differs from the columns near of the table, where in
// says where the name comes from.
func columnPhrase(name, in string, near []string) string {
	kind := 0
	for _, n := range near {
		kind |= difference(name, n)
	}
	return nearPhrase(kind, declaration.Forms(name, in, near, "the table"))
}

// KeyThatCanMatch says what a table needs whose keys cannot match rows, as
// keys show it: an index that uses the collation of each column and its
// default operator class, and, when a key is set aside for what its index
// holds or when it checks the rows, all that a unique key needs to match
// rows (ADR-0023), its columns NOT NULL among them. A table whose primary
// key is among keys has one: the advice gives first the step that makes it
// match rows, and then a unique key (ADR-0085).
func KeyThatCanMatch(keys []SetAsideKey) string {
	if pk, ok := setAsidePrimaryKey(keys); ok {
		// The primary key is set aside for its index, which is structural,
		// so the advice gives all that a unique key needs.
		return pk.Step + ", or give the table " + uniqueKeyThatCanMatch
	}
	if slices.ContainsFunc(keys, func(k SetAsideKey) bool { return k.Structural }) {
		return "give the table a primary key, or " + uniqueKeyThatCanMatch
	}
	return "give the table a primary key or a unique key whose columns are NOT NULL and whose index uses the collation of each column and its default operator class"
}

// uniqueKeyThatCanMatch says all that a unique key needs to match rows
// (ADR-0023).
const uniqueKeyThatCanMatch = "a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, " +
	"or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class"

// nameTheKey returns what follows the advice of KeyThatCanMatch in an error
// of a plan: to name the key with key in section, which a unique key needs,
// and the primary key does not.
func nameTheKey(keys []SetAsideKey, section string) string {
	if _, ok := setAsidePrimaryKey(keys); ok {
		// The advice offers a unique key alone.
		return ", and name it with key in " + section
	}
	return ", and name it with key in " + section + " if it is a unique key"
}

// setAsidePrimaryKey returns the primary key among keys, if it is there.
func setAsidePrimaryKey(keys []SetAsideKey) (SetAsideKey, bool) {
	i := slices.IndexFunc(keys, func(k SetAsideKey) bool { return k.Primary })
	if i < 0 {
		return SetAsideKey{}, false
	}
	return keys[i], true
}

// SetAsidePrimaryKey names the primary key of a table that cannot match
// rows, with the reason, as SetAsidePhrase does, or returns "" for a table
// whose primary key can, or that has none (ADR-0085).
func SetAsidePrimaryKey(info TableInfo) string {
	pk, ok := setAsidePrimaryKey(info.SetAsideKeys)
	if !ok {
		return ""
	}
	return SetAsidePhrase([]SetAsideKey{pk})
}

// SetAsidePhrase names the keys that cannot match rows, each with the
// reason, as in `the unique key ("code") cannot, because its index uses
// another collation than column "code"`.
func SetAsidePhrase(keys []SetAsideKey) string {
	return setAsidePhrase(keys, "cannot")
}

// setAsidePhrase names the keys that cannot match rows as SetAsidePhrase
// does, each with the words cannot, as in `the unique key ("code") cannot
// match rows, because ...`. An index that holds an expression is named by
// its name and what it holds, and the primary key as the primary key.
func setAsidePhrase(keys []SetAsideKey, cannot string) string {
	phrases := make([]string, len(keys))
	for i, k := range keys {
		switch {
		case k.Expression != "":
			phrases[i] = "the unique index " + strconv.Quote(k.Index) + " on (" + k.Expression + ") " + cannot + ", because " + k.Reason
		case k.Primary:
			phrases[i] = "the primary key (" + quoteAll(k.Columns) + ") " + cannot + ", because " + k.Reason
		default:
			phrases[i] = "the unique key (" + quoteAll(k.Columns) + ") " + cannot + ", because " + k.Reason
		}
	}
	return strings.Join(phrases, ", and ")
}

// UniqueKeyAdvice says which unique key of a table without a primary key to
// name with key in the settings file, for a plan, which refuses a key column
// that may be NULL, and for an export, whose note says what a plan needs. It
// returns the unique keys whose columns are all NOT NULL and the advice to
// name one of them, or, when every unique key has a column that may be NULL,
// no key and the advice that says so, or nothing for a table without unique
// keys. For a table whose primary key cannot match rows (SetAsidePrimaryKey),
// the advice gives the step that makes it match rows as the other way, in
// place of a primary key to add (ADR-0085).
func UniqueKeyAdvice(info TableInfo, table declaration.TableName, settingsFile string) ([][]string, string) {
	notNull := make(map[string]bool, len(info.Columns))
	for _, c := range info.Columns {
		notNull[c.Name] = c.NotNull
	}
	var keys [][]string
	var nullable []string
	nullColumns := 0
	for _, k := range info.UniqueKeys {
		var columns []string
		for _, name := range k {
			if !notNull[name] {
				columns = append(columns, strconv.Quote(name))
			}
		}
		if len(columns) == 0 {
			keys = append(keys, k)
			continue
		}
		which := "column " + columns[0] + " may"
		if len(columns) > 1 {
			which = "columns " + joinWords(columns) + " may"
		}
		nullable, nullColumns = append(nullable, fmt.Sprintf("its unique key (%s) cannot match rows while %s be NULL", quoteAll(k), which)), len(columns)
	}
	section := fmt.Sprintf("[tables.%s] of %s", strconv.Quote(table.String()), settingsFile)
	// other is the way that does not name a unique key: a primary key that
	// the table lacks, or the step that makes its primary key match rows.
	other, primary := "give the table a primary key", ""
	if pk, ok := setAsidePrimaryKey(info.SetAsideKeys); ok {
		other = pk.Step
		primary = ", or " + pk.Step
	}
	switch {
	case len(keys) == 1:
		return keys, fmt.Sprintf("name its unique key %s with key in %s%s", KeyChoices(keys), section, primary)
	case len(keys) > 1:
		return keys, fmt.Sprintf("name one of its unique keys, %s, with key in %s%s", KeyChoices(keys), section, primary)
	case len(nullable) == 1:
		columns := "the column"
		if nullColumns > 1 {
			columns = "the columns"
		}
		return nil, nullable[0] + fmt.Sprintf(": make %s NOT NULL in the schema, and name the key with key in %s, or %s",
			columns, section, other)
	case len(nullable) > 1:
		return nil, strings.Join(nullable, ", and ") +
			fmt.Sprintf(": make the columns of one of them NOT NULL in the schema, and name that key with key in %s, or %s", section, other)
	}
	return nil, ""
}

// KeyChoices returns keys as a message names them: the columns of each key
// in parentheses, as in ("code") or ("country", "zip").
func KeyChoices(keys [][]string) string {
	choices := make([]string, len(keys))
	for i, k := range keys {
		choices[i] = "(" + quoteAll(k) + ")"
	}
	return strings.Join(choices, " or ")
}

// alternatives returns the names, each quoted after the word what and
// separated by "or", as in `column "a" or column "A"`. A name that is not in
// NFC shows the characters that NFC would replace as escapes.
func alternatives(what string, names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = what + " " + declaration.QuoteName(n)
	}
	return strings.Join(quoted, " or ")
}

// joinAfter returns err after the mistakes in errs, or err alone.
func joinAfter(errs []error, err error) error {
	if len(errs) == 0 {
		return err
	}
	return errors.Join(append(errs, err)...)
}

// missingValues returns an error for each column that a new row of the table
// needs and gets no value for: NOT NULL, without a default, not named by the
// declaration, and without a value in onInsert. Each of the inserts rows to
// insert would fail on it.
func missingValues(t *declaration.Table, file, settingsFile string, info TableInfo, onInsert []config.InsertValue, inserts int) []error {
	rows := "the " + strconv.Itoa(inserts) + " rows"
	if inserts == 1 {
		rows = "the row"
	}
	var errs []error
	for _, c := range info.Columns {
		set := slices.ContainsFunc(onInsert, func(v config.InsertValue) bool { return v.Column == c.Name })
		if c.NotNull && !c.HasDefault && !set && !slices.Contains(t.Columns, c.Name) {
			errs = append(errs, fmt.Errorf("%s: column %q of table %s is NOT NULL and has no default, and the declaration does not name it, "+
				"so %s to insert would get no value for it: declare the column, give it a value in on_insert of [tables.%s] in %s, "+
				"or give it a default in the schema",
				file, c.Name, t.Name, rows, strconv.Quote(t.Name.String()), settingsFile))
		}
	}
	return errs
}

// onInsert checks the values of on_insert of the table (ADR-0035), after
// settle, and lets the database read the values whose columns pass, so that
// a value that an insert would refuse is a mistake of the plan, also when
// there is no row to insert. It returns the values whose columns the table
// has, the columns that the table does not have yet, and the mistakes, at
// most one for each column. err is an error of the database.
//
// A column of on_insert is set in a new row and never compared, so it cannot
// be declared too, nor be part of the match key, which each declared row
// holds; a generated column and an identity column that is GENERATED ALWAYS
// take no value. A column that the table does not have is treated as a
// declared column that it does not have: it waits for the schema change, or
// it is an error when its name differs from a column of the table only in
// white space or case, or with noPending.
func (c *check) onInsert(ctx context.Context, db Database, s config.Table) (values []config.InsertValue, pending []string, errs []error, err error) {
	if len(s.OnInsert) == 0 {
		return nil, nil, nil, nil
	}
	key := s.Key
	if len(key) == 0 {
		key = c.info.PrimaryKey
	}
	where := c.settingsFile + ": on_insert of table " + c.table.Name.String()
	for _, v := range s.OnInsert {
		col, ok := c.byName[v.Column]
		switch {
		case slices.Contains(key, v.Column):
			// Also for a key column that the file declares: the file must
			// keep it, so on_insert is where it goes.
			errs = append(errs, OnInsertKeyError(c.settingsFile, c.table.Name, v.Column))
		case c.declared[v.Column]:
			errs = append(errs, fmt.Errorf("%s gives a value to column %q, which %s declares too: "+
				"a declared column is compared and updated, and a column of on_insert is set only when a row is inserted: "+
				"remove the column from one of the two", where, v.Column, c.file))
		case !ok:
			if near := c.nearColumns(v.Column); len(near) > 0 {
				errs = append(errs, fmt.Errorf("%s names column %s, which is not a column of the table, but %s is, "+
					"whose name differs only in %s: write the name as the table has it",
					where, declaration.QuoteName(v.Column), alternatives("column", near), columnPhrase(v.Column, config.FileName, near)))
				continue
			}
			if c.noPending {
				errs = append(errs, fmt.Errorf("%s names column %q, which does not exist in the database, and without --no-pending it would wait for the schema change: "+
					"correct the name, or apply the schema change that adds the column", where, v.Column))
				continue
			}
			pending = append(pending, v.Column)
		case col.Generated:
			errs = append(errs, fmt.Errorf("%s gives a value to column %q, which is generated, so the database computes its value: "+
				"remove the column from on_insert", where, v.Column))
		case col.IdentityAlways:
			errs = append(errs, fmt.Errorf("%s gives a value to column %q, which is an identity column that the database always generates: "+
				"remove the column from on_insert", where, v.Column))
		default:
			values = append(values, v)
		}
	}
	if len(values) == 0 {
		return nil, pending, errs, nil
	}
	refused, err := db.CheckValues(ctx, c.table.Name, values)
	if err != nil {
		return nil, nil, errs, err
	}
	for _, r := range refused {
		i := slices.IndexFunc(values, func(v config.InsertValue) bool { return v.Column == r.Column })
		if i < 0 {
			return nil, nil, errs, fmt.Errorf("table %s: the database refused a value of column %q, which on_insert does not name", c.table.Name, r.Column)
		}
		errs = append(errs, fmt.Errorf("%s gives column %q the value %s, which the type of the column does not read: %s: "+
			"write the value as a CSV file writes a value of the column", where, r.Column, strconv.Quote(values[i].Value), r.Reason))
	}
	return values, pending, errs, nil
}

// OnInsertKeyError is the error of a column of the match key that the
// settings of the table name in on_insert (ADR-0035). An export gives it
// too, before it writes a file without the key.
func OnInsertKeyError(settingsFile string, table declaration.TableName, column string) error {
	return fmt.Errorf("%s: on_insert of table %s gives a value to column %q, which is a column of the match key: "+
		"each declared row holds its key, so the key cannot come from on_insert: remove the column from on_insert",
		settingsFile, table, column)
}

// kinds returns whether the mode of a table allows updates and deletes.
func kinds(settingsFile string, name declaration.TableName, mode config.Mode) (updates, deletes bool, err error) {
	switch mode {
	case config.ModeInsert:
		return false, false, nil
	case config.ModeUpsert:
		return true, false, nil
	case config.ModeSync:
		return true, true, nil
	}
	return false, false, fmt.Errorf("%s: mode %q of table %s is unknown: use %s, %s, or %s",
		settingsFile, string(mode), name, config.ModeInsert, config.ModeUpsert, config.ModeSync)
}

// columns are the settled columns of a table that exists.
type columns struct {
	key     []string
	compare []string
	pending []string
}

// check holds what the checks of one table that exists look at, and the
// files that their errors name.
type check struct {
	table        *declaration.Table
	file         string
	settingsFile string
	info         TableInfo
	// noPending makes a declared column that the table does not have a
	// mistake instead of a column that waits for the schema change.
	noPending bool
	// byName holds the columns of the table, and declared the declared
	// columns.
	byName   map[string]ColumnInfo
	declared map[string]bool
	// misnamed holds the declared columns whose names differ from a column
	// of the table only in white space or case, and misnamedAs those columns
	// of the table. Their error is reported once, not again as a key column
	// that is missing or that waits for the schema change.
	misnamed   map[string]bool
	misnamedAs map[string]bool
	// missing holds, with noPending, the other declared columns that the
	// table does not have. Their error too is reported once, not again as a
	// key column that waits for the schema change.
	missing map[string]bool
}

// settle decides the match key of the table and sorts its declared columns
// into the key, the columns to compare, and the pending columns. chosen is the
// key that the settings name, empty for the primary key. It returns every
// mistake that it finds.
func (c *check) settle(chosen []string) (columns, []error) {
	c.byName = make(map[string]ColumnInfo, len(c.info.Columns))
	for _, col := range c.info.Columns {
		c.byName[col.Name] = col
	}
	c.declared = make(map[string]bool, len(c.table.Columns))
	c.misnamed, c.misnamedAs, c.missing = make(map[string]bool), make(map[string]bool), make(map[string]bool)
	var errs []error
	var cols columns
	for _, name := range c.table.Columns {
		c.declared[name] = true
		col, ok := c.byName[name]
		switch {
		case !ok:
			// A name that differs from a column of the table only in white
			// space or case is a mistake, not a column that waits for the
			// schema change.
			if near := c.nearColumns(name); len(near) > 0 {
				c.misnamed[name] = true
				for _, n := range near {
					c.misnamedAs[n] = true
				}
				errs = append(errs, fmt.Errorf("%s: column %s is not a column of table %s, but %s is, whose name differs only in %s: write the name as the table has it",
					c.file, declaration.QuoteName(name), c.table.Name, alternatives("column", near), columnPhrase(name, "the file", near)))
				continue
			}
			if c.noPending {
				c.missing[name] = true
				errs = append(errs, fmt.Errorf("%s: column %s of table %s does not exist in the database, and without --no-pending it would wait for the schema change: "+
					"correct the name, or apply the schema change that adds the column",
					c.file, strconv.Quote(name), c.table.Name))
				continue
			}
			cols.pending = append(cols.pending, name)
		case col.Generated:
			errs = append(errs, fmt.Errorf("%s: column %q of table %s is generated, so the database computes its value: remove the column from the file",
				c.file, name, c.table.Name))
		}
	}

	var keyErrs []error
	if len(chosen) > 0 {
		cols.key, keyErrs = c.chosenKey(chosen)
	} else {
		cols.key, keyErrs = c.primaryKey()
	}
	errs = append(errs, keyErrs...)
	if len(errs) > 0 {
		return columns{}, errs
	}

	for _, name := range c.table.Columns {
		col, ok := c.byName[name]
		if !ok || slices.Contains(cols.key, name) {
			continue
		}
		if col.IdentityAlways {
			errs = append(errs, fmt.Errorf("%s: column %q of table %s is an identity column that the database always generates, so an update cannot change it: remove the column from the file, or make it part of the match key",
				c.file, name, c.table.Name))
			continue
		}
		cols.compare = append(cols.compare, name)
	}
	if len(errs) > 0 {
		return columns{}, errs
	}
	return cols, nil
}

// notNull returns the columns of compare that the table declares NOT NULL.
func (c *check) notNull(compare []string) []string {
	var cols []string
	for _, name := range compare {
		if c.byName[name].NotNull {
			cols = append(cols, name)
		}
	}
	return cols
}

// primaryKey returns the primary key of the table as its match key.
func (c *check) primaryKey() ([]string, []error) {
	if k := c.info.Keyless; k != nil {
		// No key of the table can match rows, nor any key that the table
		// could be given: the advice says what works instead (ADR-0085).
		return nil, []error{fmt.Errorf("table %s has no key that can match rows, and can have none: %s: %s", c.table.Name, k.Reason, k.Step)}
	}
	if len(c.info.PrimaryKey) == 0 {
		section := fmt.Sprintf("[tables.%s] of %s", strconv.Quote(c.table.Name.String()), c.settingsFile)
		if len(c.info.UniqueKeys) == 0 && len(c.info.SetAsideKeys) > 0 {
			// The table has keys, maybe its primary key, that the plan
			// cannot use: say which, and why.
			return nil, []error{fmt.Errorf("table %s has no key that can match rows: %s: %s%s",
				c.table.Name, SetAsidePhrase(c.info.SetAsideKeys), KeyThatCanMatch(c.info.SetAsideKeys), nameTheKey(c.info.SetAsideKeys, section))}
		}
		keys, advice := UniqueKeyAdvice(c.info, c.table.Name, c.settingsFile)
		if pk := SetAsidePrimaryKey(c.info); pk != "" {
			// The table has a primary key, and a unique key besides, which
			// the advice names (ADR-0085).
			if len(keys) > 0 {
				return nil, []error{fmt.Errorf("table %s has no primary key that can match rows: %s: %s", c.table.Name, pk, advice)}
			}
			return nil, []error{fmt.Errorf("table %s has no primary key that can match rows: %s, and %s", c.table.Name, pk, advice)}
		}
		if len(keys) > 0 {
			return nil, []error{fmt.Errorf("table %s has no primary key: %s", c.table.Name, advice)}
		} else if advice != "" {
			return nil, []error{fmt.Errorf("table %s has no primary key, and %s", c.table.Name, advice)}
		}
		return nil, []error{fmt.Errorf("table %s has neither a primary key nor a unique key, and a match key must be one of them: "+
			"give the table a primary key in the schema, or a unique key that you name with key in [tables.%s] of %s",
			c.table.Name, strconv.Quote(c.table.Name.String()), c.settingsFile)}
	}
	var errs []error
	for _, name := range c.info.PrimaryKey {
		if !c.declared[name] && !c.misnamedAs[name] {
			errs = append(errs, fmt.Errorf("%s: column %q of the primary key of table %s is not declared, so no row can be matched: %sadd the column to the file, or name another key with key in %s",
				c.file, name, c.table.Name, separatorHint(c.table), c.settingsFile))
		}
	}
	return c.info.PrimaryKey, errs
}

// chosenKey checks the key that the settings of the table name. The key must
// be the primary key or a unique key of the table, its columns must be NOT
// NULL, and the declaration must hold every one of them.
func (c *check) chosenKey(key []string) ([]string, []error) {
	if k := c.info.Keyless; k != nil {
		// No key that the settings name can match rows: the advice says
		// what works instead (ADR-0085).
		return nil, []error{fmt.Errorf("%s: key (%s) of table %s cannot match rows, since the table has no key that can match rows, and can have none: %s: %s",
			c.settingsFile, quoteAll(key), c.table.Name, k.Reason, k.Step)}
	}
	var errs []error
	seen := make(map[string]bool, len(key))
	for _, name := range key {
		if seen[name] {
			errs = append(errs, fmt.Errorf("%s: key of table %s names column %q twice: name each column once",
				c.settingsFile, c.table.Name, name))
		}
		seen[name] = true
	}
	if len(errs) > 0 {
		return nil, errs
	}

	// reported is true when the error of a declared column says what is
	// wrong with a key column: the key names the column as the file does.
	// The key gets no second error for it, and no check that needs all of
	// its columns.
	reported := false
	for _, name := range key {
		if _, ok := c.byName[name]; ok {
			continue
		}
		if c.misnamed[name] || c.missing[name] {
			reported = true
			continue
		}
		near := c.nearColumns(name)
		switch {
		case c.declared[name]:
			errs = append(errs, fmt.Errorf("table %s has no column %q yet, and no row can be matched by a key column that waits for the schema change: apply the schema first, or name another key with key in %s",
				c.table.Name, name, c.settingsFile))
		case len(near) > 0:
			errs = append(errs, fmt.Errorf("%s: key of table %s names column %s, which is not a column of the table, but %s is, whose name differs only in %s: write the name as the table has it",
				c.settingsFile, c.table.Name, declaration.QuoteName(name), alternatives("column", near), columnPhrase(name, config.FileName, near)))
		default:
			errs = append(errs, fmt.Errorf("%s: key of table %s names column %q, which the table does not have: correct the key",
				c.settingsFile, c.table.Name, name))
		}
	}
	if len(errs) > 0 || reported {
		return nil, errs
	}

	if !c.isKey(key) {
		keys := c.info.UniqueKeys
		if len(c.info.PrimaryKey) > 0 {
			keys = append([][]string{c.info.PrimaryKey}, keys...)
		}
		for _, k := range c.info.SetAsideKeys {
			if k.Expression == "" && sameColumns(key, k.Columns) {
				what, step := "a unique key that cannot match rows", ""
				if k.Primary {
					// The step that makes the primary key match rows is a
					// way too (ADR-0085).
					what, step = "the primary key, which cannot match rows", ", or "+k.Step
				}
				if len(keys) == 0 {
					// No key of the table can match rows: say what one needs.
					section := fmt.Sprintf("[tables.%s] of %s", strconv.Quote(c.table.Name.String()), c.settingsFile)
					return nil, []error{fmt.Errorf("%s: key (%s) of table %s is %s, because %s, and the table has no other key: %s%s",
						c.settingsFile, quoteAll(key), c.table.Name, what, k.Reason, KeyThatCanMatch(c.info.SetAsideKeys), nameTheKey(c.info.SetAsideKeys, section))}
				}
				return nil, []error{fmt.Errorf("%s: key (%s) of table %s is %s, because %s: name the columns of one of its keys, %s%s",
					c.settingsFile, quoteAll(key), c.table.Name, what, k.Reason, KeyChoices(keys), step)}
			}
		}
		if len(keys) == 0 && len(c.info.SetAsideKeys) > 0 {
			return nil, []error{fmt.Errorf("%s: key (%s) of table %s is neither the primary key nor a unique key of the table, and the table has no key that can match rows: %s: %s",
				c.settingsFile, quoteAll(key), c.table.Name, SetAsidePhrase(c.info.SetAsideKeys), KeyThatCanMatch(c.info.SetAsideKeys))}
		}
		if len(keys) == 0 {
			return nil, []error{fmt.Errorf("%s: key (%s) of table %s is neither the primary key nor a unique key of the table, and the table has neither: "+
				"a match key must be one of them, so give the table a primary key or a unique key in the schema",
				c.settingsFile, quoteAll(key), c.table.Name)}
		}
		aside := ""
		if len(c.info.SetAsideKeys) > 0 {
			// The unique indexes that the table has and a key cannot use,
			// such as a partial one or one of an expression.
			aside = ", and " + setAsidePhrase(c.info.SetAsideKeys, "cannot match rows")
		}
		return nil, []error{fmt.Errorf("%s: key (%s) of table %s is neither the primary key nor a unique key of the table, so a match could be ambiguous%s: name the columns of one of its keys, %s",
			c.settingsFile, quoteAll(key), c.table.Name, aside, KeyChoices(keys))}
	}
	for _, name := range key {
		if !c.byName[name].NotNull {
			errs = append(errs, fmt.Errorf("%s: key column %q of table %s may be NULL, so a match could be ambiguous: make the column NOT NULL, or name another key",
				c.settingsFile, name, c.table.Name))
		}
	}
	for _, name := range key {
		if !c.declared[name] && !c.misnamedAs[name] {
			errs = append(errs, fmt.Errorf("%s: key column %q of table %s is not declared, so no row can be matched: %sadd the column to the file, or name another key with key in %s",
				c.file, name, c.table.Name, separatorHint(c.table), c.settingsFile))
		}
	}
	return key, errs
}

// separatorHint says, for a CSV file whose header names one column that
// holds semicolons or tabs, that a CSV file separates its fields with commas,
// as the start of the advice of a key column that the file does not declare:
// another program wrote such a file with another separator, so its header is
// one column whose name holds them all. It returns "" for any other file.
func separatorHint(t *declaration.Table) string {
	if t.Format != declaration.CSV || len(t.Columns) != 1 {
		return ""
	}
	var holds string
	switch {
	case strings.Contains(t.Columns[0], ";"):
		holds = "semicolons"
	case strings.Contains(t.Columns[0], "\t"):
		holds = "tabs"
	default:
		return ""
	}
	return fmt.Sprintf("the header names one column, %s, which holds %s, and a CSV file separates its fields with commas: write the file with commas, ",
		strconv.Quote(t.Columns[0]), holds)
}

// isKey reports whether key has the columns of the primary key or of a unique
// key of the table, in any order.
func (c *check) isKey(key []string) bool {
	if sameColumns(key, c.info.PrimaryKey) {
		return true
	}
	return slices.ContainsFunc(c.info.UniqueKeys, func(unique []string) bool {
		return sameColumns(key, unique)
	})
}

// sameColumns reports whether a and b hold the same columns, in any order.
func sameColumns(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for _, name := range a {
		if !slices.Contains(b, name) {
			return false
		}
	}
	for _, name := range b {
		if !slices.Contains(a, name) {
			return false
		}
	}
	return true
}

// quoteAll returns the names quoted and separated by commas.
func quoteAll(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = strconv.Quote(name)
	}
	return strings.Join(quoted, ", ")
}
