package plan

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// noChanges is the whole output of a plan that is empty, when no table of the
// plan has mode insert.
const noChanges = "No changes. The database matches the declaration.\n"

// noChangesInsert is the first line of a plan that is empty when a table of
// the plan has mode insert, or holds stored rows that the declaration lacks.
// A table of mode insert gets only its missing rows, so the values of its
// other rows were not compared (ADR-0031), and the stored rows that a mode
// leaves as they are differ from the declaration (ADR-0046): the plan
// cannot say that the database matches the declaration.
const noChangesInsert = "No changes. There is nothing to apply.\n"

// maxNamed is the number of tables that a line names before it counts the
// rest.
const maxNamed = 5

// EmptyLines returns the lines of a plan that is empty, without their line
// breaks: the sentence that says so; when tables of the plan have mode
// insert, a line that names them, because their values were not compared;
// and when tables hold stored rows that the declaration lacks, the line of
// each such table and the line that sums them up (ADR-0046). The plan as
// SQL writes the same lines as comments.
func (p *Plan) EmptyLines() []string {
	var insert []string
	if p != nil {
		for i := range p.Tables {
			if p.Tables[i].Mode == config.ModeInsert {
				insert = append(insert, FormatTable(p.Tables[i].Name))
			}
		}
	}
	undeclared := UndeclaredGroup(p.UndeclaredTables())
	if len(insert) == 0 && len(undeclared) == 0 {
		return []string{strings.TrimSuffix(noChanges, "\n")}
	}
	lines := []string{strings.TrimSuffix(noChangesInsert, "\n")}
	if len(insert) > 0 {
		note := "A table of mode insert is compared by its key only, not by its values: "
		if len(insert) > 1 {
			note = "Tables of mode insert are compared by their keys only, not by their values: "
		}
		if len(insert) > maxNamed {
			insert = append(insert[:maxNamed], fmt.Sprintf("and %d more", len(insert)-maxNamed))
		}
		lines = append(lines, note+strings.Join(insert, ", ")+".")
	}
	if len(undeclared) > 0 {
		lines = append(append(lines, undeclared...), p.UndeclaredSummary())
	}
	return lines
}

// pendingMark follows a table or a column that the database does not have yet
// (ADR-0016).
const pendingMark = "known after the schema is applied"

// Empty reports whether the plan has nothing to show: no row to insert,
// update, or delete, and no table or column that waits for a schema change.
func (p *Plan) Empty() bool {
	if p == nil {
		return true
	}
	for i := range p.Tables {
		if !p.Tables[i].unchanged() {
			return false
		}
	}
	return true
}

// unchanged reports whether a table has nothing to show.
func (t *Table) unchanged() bool {
	return !t.PendingTable && len(t.PendingColumns) == 0 && len(t.PendingOnInsert) == 0 && !t.Diff.changes()
}

// changes reports whether the difference has a row to insert, update, or
// delete.
func (d *TableDiff) changes() bool {
	return len(d.Inserts) > 0 || len(d.Updates) > 0 || len(d.Deletes) > 0
}

// Render writes the plan as text for people to read.
//
// Each table with something to show gets a block: a header with its mode and
// match key, a line for each pending column, a line of the values of
// on_insert when the table has rows to insert, a line for each row to insert
// (+), update (~), and delete (-), the counts of the table, and, after them,
// the lines of SequenceLines, the sequences that an apply would move beyond
// the values that it writes, and the lines of EffectLines: what the
// deletions of the table also do through foreign keys. A table whose mode
// deletes no row gets the line of UndeclaredLine after its counts, when it
// holds stored rows that the declaration lacks (ADR-0046). A table that the
// database does not have yet gets one line. The tables without changes that
// hold such rows get no block: the lines of UndeclaredGroup name at most five
// of them after the blocks, and count the others. Other tables without
// changes get no line, and the summary at the end counts them, with the lines
// of EffectSummary, UnplannedLines, and UndeclaredSummary. An empty plan
// prints the lines of EmptyLines.
//
// A value prints as the database prints it, and NULL as NULL. A value that
// could be misread prints in double quotes with the escapes of Go: an empty
// value, the text NULL, and a value with a space, an equals sign, a quote, or
// a character that does not print. A name prints in double quotes in the same
// way when it has a character that the layout uses.
//
// The output is plain text: no color, and no terminal is detected.
func Render(w io.Writer, p *Plan) error {
	if p.Empty() {
		_, err := io.WriteString(w, strings.Join(p.EmptyLines(), "\n")+"\n")
		return err
	}

	var b strings.Builder
	var inserts, updates, deletes, unchanged, pendingTables, pendingColumns int
	for i := range p.Tables {
		t := &p.Tables[i]
		inserts += len(t.Diff.Inserts)
		updates += len(t.Diff.Updates)
		deletes += len(t.Diff.Deletes)
		pendingColumns += len(t.PendingColumns) + len(t.PendingOnInsert)
		switch {
		case t.unchanged() && t.counts():
			// A table without a block still shows the stored rows that the
			// declaration lacks, in the group after the blocks (ADR-0046).
			continue
		case t.unchanged():
			unchanged++
			continue
		case t.PendingTable:
			pendingTables++
		}
		if err := writeTable(&b, t); err != nil {
			return err
		}
		b.WriteString("\n")
	}
	if group := UndeclaredGroup(p.undeclaredTables(true)); len(group) > 0 {
		b.WriteString(strings.Join(group, "\n") + "\n\n")
	}

	fmt.Fprintf(&b, "Plan: %d to insert, %d to update, %d to delete in %s.\n",
		inserts, updates, deletes, count(len(p.Tables), "table", "tables"))
	for _, line := range p.EffectSummary() {
		b.WriteString(line + "\n")
	}
	for _, line := range p.UnplannedLines() {
		b.WriteString(line + "\n")
	}
	if line := p.UndeclaredSummary(); line != "" {
		b.WriteString(line + "\n")
	}
	if pendingTables > 0 || pendingColumns > 0 {
		var parts []string
		if pendingTables > 0 {
			parts = append(parts, count(pendingTables, "table", "tables"))
		}
		if pendingColumns > 0 {
			parts = append(parts, count(pendingColumns, "column", "columns"))
		}
		fmt.Fprintf(&b, "Known after the schema is applied: %s.\n", strings.Join(parts, ", "))
	}
	switch {
	case unchanged == 1:
		b.WriteString("1 table without changes is not shown.\n")
	case unchanged > 1:
		fmt.Fprintf(&b, "%d tables without changes are not shown.\n", unchanged)
	}

	_, err := io.WriteString(w, b.String())
	return err
}

// writeTable writes the block of one table.
func writeTable(b *strings.Builder, t *Table) error {
	if t.PendingTable {
		fmt.Fprintf(b, "%s: %s (%s)\n", FormatTable(t.Name), pendingMark, count(t.DeclaredRows, "declared row", "declared rows"))
		return nil
	}

	b.WriteString(FormatTable(t.Name))
	b.WriteString(" (")
	b.WriteString(string(t.Mode))
	if len(t.Key) > 0 {
		b.WriteString(", key: ")
		for i, k := range t.Key {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(FormatName(k))
		}
	}
	b.WriteString(")\n")

	for _, c := range t.PendingColumns {
		fmt.Fprintf(b, "  column %s: %s\n", FormatName(c), pendingMark)
	}
	for _, c := range t.PendingOnInsert {
		fmt.Fprintf(b, "  column %s of on_insert in %s: %s\n", FormatName(c), config.FileName, pendingMark)
	}
	if len(t.Diff.Inserts) > 0 && len(t.OnInsert) > 0 {
		fmt.Fprintf(b, "  on insert: %s\n", FormatInsertValues(t.OnInsert))
	}
	rows, err := RowLines(t, t.Diff)
	if err != nil {
		return err
	}
	for _, line := range rows {
		b.WriteString("  " + line + "\n")
	}

	if !t.Diff.changes() {
		b.WriteString("  no changes\n")
		if line := UndeclaredLine(t); line != "" {
			b.WriteString("  " + line + "\n")
		}
		return nil
	}
	counts := []string{fmt.Sprintf("%d to insert", len(t.Diff.Inserts))}
	if t.Mode != config.ModeInsert {
		counts = append(counts, fmt.Sprintf("%d to update", len(t.Diff.Updates)))
	}
	if t.Mode == config.ModeSync {
		counts = append(counts, fmt.Sprintf("%d to delete", len(t.Diff.Deletes)))
	}
	fmt.Fprintf(b, "  %s\n", strings.Join(counts, ", "))
	if line := UndeclaredLine(t); line != "" {
		b.WriteString("  " + line + "\n")
	}
	for _, line := range SequenceLines(t) {
		b.WriteString("  " + line + "\n")
	}
	for _, line := range EffectLines(t) {
		b.WriteString("  " + line + "\n")
	}
	return nil
}

// FormatInsertValues returns the values of on_insert as a plan prints them
// in its line `on insert:`, and a script in its comment: column="value"
// pairs that two spaces separate (ADR-0035). A value is the text of the
// settings, not a value that the database read, so it always prints in
// double quotes, with the escapes of Go: the same settings print the same
// line on every run, also for a value such as now.
func FormatInsertValues(values []config.InsertValue) string {
	fields := make([]string, len(values))
	for i, v := range values {
		fields[i] = FormatName(v.Column) + "=" + strconv.Quote(v.Value)
	}
	return strings.Join(fields, "  ")
}

// RowLines returns the line of each row of d, a difference of table t, as
// the block of the table in a plan prints it, without its indent: a row to
// insert as + and its key and compared values, a row to update as ~ and its
// key and changed columns, each as stored value -> declared value, and a row
// to delete as - and its key, in this order. An apply shows with them what
// still differs after its writes (ADR-0042).
func RowLines(t *Table, d TableDiff) ([]string, error) {
	lines := make([]string, 0, len(d.Inserts)+len(d.Updates)+len(d.Deletes))
	for _, r := range d.Inserts {
		if len(r.Key) != len(t.Key) || len(r.Values) != len(t.Compare) {
			return nil, fmt.Errorf("plan of table %s: a row to insert has %d values for %d columns",
				t.Name, len(r.Key)+len(r.Values), len(t.Key)+len(t.Compare))
		}
		lines = append(lines, rowLine('+', append(pairs(t.Key, r.Key), pairs(t.Compare, r.Values)...)))
	}
	for _, u := range d.Updates {
		if len(u.Key) != len(t.Key) {
			return nil, keyError(t, "update", len(u.Key))
		}
		fields := pairs(t.Key, u.Key)
		for _, c := range u.Changes {
			fields = append(fields, FormatName(c.Column)+": "+formatValue(c.Old)+" -> "+formatValue(c.New))
		}
		lines = append(lines, rowLine('~', fields))
	}
	for _, r := range d.Deletes {
		if len(r.Key) != len(t.Key) {
			return nil, keyError(t, "delete", len(r.Key))
		}
		lines = append(lines, rowLine('-', pairs(t.Key, r.Key)))
	}
	return lines, nil
}

// keyError reports a row whose key does not fit the key of its table.
func keyError(t *Table, kind string, n int) error {
	return fmt.Errorf("plan of table %s: a row to %s has %d key values for %d key columns", t.Name, kind, n, len(t.Key))
}

// rowLine returns the line of one row: the mark of its kind of change, and
// its fields separated by two spaces. A value never holds a space that is not
// quoted, so the fields cannot run into each other.
func rowLine(mark byte, fields []string) string {
	return string(mark) + " " + strings.Join(fields, "  ")
}

// KeyText returns the key of a row as the line of the row in a plan prints
// it, without its mark: column=value pairs that two spaces separate, as in
// code=twin. A message names a row so, by the columns of the match key.
func KeyText(columns []string, key []Value) string {
	return strings.Join(pairs(columns, key), "  ")
}

// pairs returns each column with its value, as column=value.
func pairs(names []string, values []Value) []string {
	fields := make([]string, len(names))
	for i, n := range names {
		fields[i] = FormatName(n) + "=" + formatValue(values[i])
	}
	return fields
}

// count returns n with the singular or the plural noun.
func count(n int, singular, plural string) string {
	if n == 1 {
		return "1 " + singular
	}
	return strconv.Itoa(n) + " " + plural
}

// FormatTable returns the name of a table as a plan prints it: in double
// quotes with the escapes of Go, for each part that has a character that the
// layout uses or that does not print, so that the name never breaks a line.
func FormatTable(n declaration.TableName) string {
	return FormatName(n.Schema) + "." + FormatName(n.Name)
}

// formatValue returns a value as a plan prints it. A value that is not in
// Unicode normalization form NFC, such as カ followed by the combining mark
// U+3099, or the sign U+212B, prints in a terminal as the value in NFC does,
// ガ or U+00C5, although the two differ: it prints in double quotes, with
// each character that NFC would replace as an escape, so that the difference
// shows.
func formatValue(v Value) string {
	switch {
	case v.Null:
		return "NULL"
	case utf8.ValidString(v.Text) && !norm.NFC.IsNormalString(v.Text):
		return quoteCombining(v.Text)
	case v.Text == "" || v.Text == "NULL" || needsQuotes(v.Text, " =\"'"):
		return strconv.Quote(v.Text)
	}
	return v.Text
}

// quoteCombining returns s in double quotes, as strconv.Quote does, but for
// each character that NFC would replace, which it writes as an escape, \u
// and four hexadecimal digits, or \U and eight: a character that combines
// with the one before it, and one that is not in NFC by itself, such as
// U+212B, which NFC replaces with U+00C5. A string is in NFC when it holds
// neither, so a value that is not shows at least one escape.
func quoteCombining(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		if c := string(r); !norm.NFC.PropertiesString(c).BoundaryBefore() || !norm.NFC.IsNormalString(c) {
			if r > 0xFFFF {
				fmt.Fprintf(&b, `\U%08x`, r)
			} else {
				fmt.Fprintf(&b, `\u%04x`, r)
			}
			continue
		}
		q := strconv.Quote(string(r))
		b.WriteString(q[1 : len(q)-1])
	}
	b.WriteByte('"')
	return b.String()
}

// FormatName returns the name of a schema, a table, or a column as a plan
// prints it: in double quotes with the escapes of Go when it has a character
// that the layout uses or that does not print.
func FormatName(s string) string {
	if s == "" || needsQuotes(s, " =\"'.,:()") {
		return strconv.Quote(s)
	}
	return s
}

// needsQuotes reports whether s has a character of special, a character that
// does not print, or bytes that are not UTF-8.
func needsQuotes(s, special string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		if !unicode.IsPrint(r) || strings.ContainsRune(special, r) {
			return true
		}
	}
	return false
}
