package postgres

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// LoadError is an error that PostgreSQL gave while it loaded the declared
// rows of a file into a temporary table: a value that the type of its column
// rejects, a row with too many fields, and the like.
type LoadError struct {
	// File is the path of the file, as messages name it.
	File string
	// Line is the line of the file that the error is about, from 1. It is 0
	// when PostgreSQL named no place in the file.
	Line int
	// Column is the column that PostgreSQL named, if it named one.
	Column string
	// Err is the error of PostgreSQL, with its message, detail, hint, and
	// position.
	Err *pgconn.PgError
	// context is the context of the error, when it could not be turned into
	// a line and a column.
	context string
	// hint is a hint of kortopi's own. replacesHint is true when it takes
	// the place of the hint of PostgreSQL, which gives a step that kortopi
	// refuses (dateOrderHinted).
	hint         string
	replacesHint bool
	// copyCounted is true when Line is the line that COPY counted, which
	// kortopi could not turn into the line of the file (fileLine), and the
	// error says so.
	copyCounted bool
	// table is the table that the load was for, when the error is one that
	// no value of a row causes (ofTheSession), and the error names it in the
	// place of the line and the column.
	table declaration.TableName
}

// sessionClasses are the classes of SQLSTATE of the errors that no value of
// a row causes, but the session, the server, or another session: a
// connection (08), the state of the transaction, such as its end by
// transaction_timeout from PostgreSQL 17 (25), the authorization (28), a
// serialization failure or a deadlock (40), insufficient resources, such as
// a full disk or memory (53), an object in the wrong state, such as a lock
// that lock_timeout ended the wait for (55), a statement that
// statement_timeout, another session, or a shutdown ended (57), an error of
// the system, such as one of input or output (58), a snapshot too old, in
// PostgreSQL 15 and 16 (72), the configuration file (F0), and a foreign data
// wrapper (HV).
//
// A value can cause an error of any other class: the input function of a
// type gives a data exception (22), a domain a constraint violation (23), a
// value too long for a tsvector or an array of too many dimensions a limit
// of the program (54), and the input function of a type of an extension an
// internal error (XX) for a value that it refuses; a function that the
// constraint of a domain calls can raise any error, such as one of PL/pgSQL
// (P0). The load of a file tells the errors apart by these classes, and the
// check of the values of on_insert too, which adds three of its own
// (refusesValue).
var sessionClasses = []string{"08", "25", "28", "40", "53", "55", "57", "58", "72", "F0", "HV"}

// ofTheSession reports whether no value of a row causes err, by the class of
// its SQLSTATE (sessionClasses). COPY names the line that it had reached
// when such an error came, which is not the cause.
func ofTheSession(err *pgconn.PgError) bool {
	return slices.Contains(sessionClasses, err.Code[:min(len(err.Code), 2)])
}

// Error returns the file and the line, then the message of PostgreSQL with
// its detail and hint.
func (e *LoadError) Error() string {
	var b strings.Builder
	b.WriteString(e.File)
	if e.Line > 0 {
		b.WriteString(":" + strconv.Itoa(e.Line))
	}
	b.WriteString(": ")
	if e.copyCounted {
		b.WriteString("(the line as COPY counts the lines) ")
	}
	if e.table != (declaration.TableName{}) {
		b.WriteString("load the rows of table " + e.table.String() + ": ")
	}
	if e.Column != "" {
		b.WriteString("column " + strconv.Quote(e.Column) + ": ")
	}
	b.WriteString(e.Err.Message)
	if e.Err.Detail != "" {
		b.WriteString(" (detail: " + e.Err.Detail + ")")
	}
	if e.Err.Hint != "" && !e.replacesHint {
		b.WriteString(" (hint: " + e.Err.Hint + ")")
	}
	if e.context != "" {
		b.WriteString(" (context: " + e.context + ")")
	}
	if e.hint != "" {
		b.WriteString(" (hint: " + e.hint + ")")
	}
	return b.String()
}

// Unwrap returns the error of PostgreSQL.
func (e *LoadError) Unwrap() error {
	return e.Err
}

// copyContext matches the line of the context that COPY gives to an error in
// a row: the table, the line, and the column, as in
// `COPY t, line 3, column code: "x"`. COPY counts the lines of the file, also
// those that a quoted line break starts.
var copyContext = regexp.MustCompile(`^COPY \S+, line (\d+)(?:, column ([^:]+))?`)

// csvError turns an error of COPY into an error that names the file, the
// line, and the column. The other lines of the context, such as where in a
// JSON document the error is, stay in the message.
func (s *Session) csvError(table declaration.Table, err error) error {
	file := table.Path(s.dir)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return fmt.Errorf("%s: load the rows of table %s: %w", file, table.Name, err)
	}
	e := &LoadError{File: file, Err: pgErr}
	var context []string
	for _, line := range strings.Split(pgErr.Where, "\n") {
		if m := copyContext.FindStringSubmatch(line); m != nil && e.Line == 0 {
			if n, convErr := strconv.Atoi(m[1]); convErr == nil {
				e.Line, e.Column = n, m[2]
				continue
			}
		}
		if line != "" {
			context = append(context, line)
		}
	}
	e.context = strings.Join(context, "; ")
	e.hint = cmp.Or(fieldCountHint(pgErr, len(table.Columns)), valueHint(pgErr, csvEmptyString))
	if dateOrderHinted(pgErr) {
		e.hint, e.replacesHint = dateOrderHint, true
	}
	if ofTheSession(pgErr) {
		e.Line, e.Column, e.table = 0, "", table.Name
	}
	if e.Line > 0 {
		s.fileLine(table, pgErr, e)
	}
	return e
}

// fileLine turns the line that COPY named in e, an error of the load of the
// CSV file of table, into the line of the file on which the record ends, and
// gives a row with fewer fields than the header that is an empty line the
// hint that says so. COPY counts a line for each record, and one for each
// line break inside quotes of the kind that ends the first line of the file,
// so in a file of CRLF it does not count an LF alone inside quotes, which is
// a line of the file. It reads the file again (readCSVAgain), and leaves e as
// it is when it cannot, or when the file changed since the load.
//
// When it cannot, e keeps the line that COPY counted, and says so: in a file
// of LF alone, which most files are, it is the line of the file, and in
// another it may be an earlier one.
func (s *Session) fileLine(table declaration.Table, pgErr *pgconn.PgError, e *LoadError) {
	var found *csvRecord
	s.readCSVAgain(table, func(r csvRecord) {
		if found == nil && r.copyLine == e.Line {
			found = &r
		}
	})
	if found == nil {
		e.copyCounted = true
		return
	}
	e.Line = found.end
	if e.hint != "" && strings.HasPrefix(pgErr.Message, "missing data for column ") && found.empty() {
		e.hint = "the line is empty, and COPY reads an empty line as a row: remove the line"
	}
}

// The empty strings of a CSV file and of a SQL file, for valueHint.
const (
	csvEmptyString = `"" in a CSV file is the empty string, which the type does not take, and a field with nothing in it is NULL: ` +
		"leave the field empty for NULL, or write a value"
	sqlEmptyString = "'' is the empty string, which the type does not take: write NULL for NULL, or write a value"
)

// enumHint follows the error of a value that an enum does not have: the
// schema change may add it.
const enumHint = "if the schema change adds the value to the enum, apply the schema first, or correct the value"

// valueHint says what a user needs to know about a value that its type
// rejects, when the message of PostgreSQL tells more: the empty string, which
// a file writes as "" or ” where NULL may be meant, gets empty, and a value
// that an enum does not have, which a schema change may add, gets enumHint.
// The messages are those of a server whose messages are in English; for
// another language, or another error, it returns "".
func valueHint(err *pgconn.PgError, empty string) string {
	syntax := strings.HasPrefix(err.Message, "invalid input syntax for type ")
	enum := strings.HasPrefix(err.Message, "invalid input value for enum ")
	switch {
	case (syntax || enum) && strings.HasSuffix(err.Message, `: ""`):
		return empty
	case enum:
		return enumHint
	}
	return ""
}

// badCopyFileFormat is the SQLSTATE of PostgreSQL for a line of COPY that
// the format does not allow, such as a row with more or fewer fields than
// the columns.
const badCopyFileFormat = "22P04"

// fieldCountHint says what a user needs to know about an error of COPY for a
// row with more or fewer fields than the header names: the header has
// columns columns. COPY names neither count, and its messages say "data" and
// "column" for what a CSV file calls a field. The messages are those of a
// server whose messages are in English; for another language, or another
// error, it returns "".
func fieldCountHint(err *pgconn.PgError, columns int) string {
	if err.Code != badCopyFileFormat {
		return ""
	}
	header := strconv.Itoa(columns) + " " + plural(int64(columns), "column", "columns")
	switch {
	case err.Message == "extra data after last expected column":
		return "the row has more fields than the header, which names " + header +
			": remove the extra fields, or write a value that holds a comma in double quotes"
	case strings.HasPrefix(err.Message, "missing data for column "):
		return "the row has fewer fields than the header, which names " + header +
			": give the row a field for every column, an empty one for NULL"
	}
	return ""
}

// sqlError turns an error of a retargeted INSERT statement into an error
// that names the file and the line. The line is that of the position that
// PostgreSQL gave, or else that of the statement.
func sqlError(file string, ins declaration.Insert, temp string, err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return fmt.Errorf("%s:%d: %w", file, ins.Line, err)
	}
	e := &LoadError{File: file, Line: statementLine(ins, temp, int(pgErr.Position)), Err: pgErr, context: pgErr.Where}
	switch {
	case pgErr.Code == undefinedObject:
		e.hint = missingTypeHint
	case ofTheSession(pgErr):
		e.Line, e.table = 0, ins.Table
	case dateOrderHinted(pgErr):
		e.hint, e.replacesHint = dateOrderHint, true
	default:
		e.hint = valueHint(pgErr, sqlEmptyString)
	}
	return e
}

// datetimeFieldOverflow is the SQLSTATE of PostgreSQL for a field of a date
// or a time that is out of range.
const datetimeFieldOverflow = "22008"

// dateOrderHinted reports whether err is the error of a date whose month or
// day is out of range in the date order of the session, which PostgreSQL
// gives with the hint to change DateStyle, as in `Perhaps you need a
// different "DateStyle" setting.` kortopi reads dates in the date order MDY,
// and refuses a file that sets another (ADR-0066), so that hint cannot help
// (dateOrderHint takes its place). It knows the error by what PostgreSQL 15
// to 18 send in every language: the SQLSTATE datetime_field_overflow, the
// function that raises it, DateTimeParseError, whose name the server sends
// with every error, and a hint, which that function gives to this case
// alone. Its other errors of the SQLSTATE, as for February 30, have no hint.
func dateOrderHinted(err *pgconn.PgError) bool {
	return err.Code == datetimeFieldOverflow && err.Routine == "DateTimeParseError" && err.Hint != ""
}

// dateOrderHint takes the place of the hint of PostgreSQL to change
// DateStyle (dateOrderHinted).
const dateOrderHint = "kortopi reads dates in the date order MDY, as 11/19/2026 for November 19, and a file cannot set another order: " +
	"write dates as YYYY-MM-DD"

// undefinedObject is the SQLSTATE of PostgreSQL for an object that does not
// exist, such as the type of a cast.
const undefinedObject = "42704"

// missingTypeHint follows the error of a cast to a type that does not exist:
// the value may belong to a pending column whose type the schema change
// adds.
const missingTypeHint = "if the schema change adds the type, apply the schema first, or remove the cast"

// endMarkerIsDataSince is the first major version of PostgreSQL that reads a
// line \. of a CSV file as data. Before it, COPY ends at such a line and
// drops the rest of the file without an error.
const endMarkerIsDataSince = 18

// errEndMarker is the error of a line \. in a CSV file, for a server before
// version 18.
var errEndMarker = errors.New(`the line \. ends the data of COPY on PostgreSQL before 18, ` +
	`so the rows after it would be lost: write the value in quotes, as "\."`)

// endMarkerGuard reads a CSV file for COPY, and stops with an error at a
// record that is \. alone, which PostgreSQL before 18 takes for the end of
// the data. Such a record is a line \. outside quotes, ended by a line
// break or by the end of the file. Returning an error makes pgx cancel the
// COPY instead of finishing it.
type endMarkerGuard struct {
	r io.Reader
	// line is the line of the file at the current byte, from 1, as
	// scanCSVRecords counts the lines: LF, CRLF, and a CR alone each end
	// one. afterCR is true after a CR, whose LF ends no other line.
	line    int
	afterCR bool
	// recordStart is true at the first byte of a record, and quoted inside
	// quotes.
	recordStart bool
	quoted      bool
	// marker counts the bytes of \. read at the start of a record.
	marker int
	// found is the line of the end marker, or 0.
	found int
}

// Read passes the bytes of the file on, and fails at an end marker.
func (g *endMarkerGuard) Read(p []byte) (int, error) {
	n, err := g.r.Read(p)
	for _, c := range p[:n] {
		if g.scan(c) {
			g.found = g.line
			return 0, errEndMarker
		}
	}
	if errors.Is(err, io.EOF) && g.marker == 2 {
		g.found = g.line
		return 0, errEndMarker
	}
	return n, err
}

// scan takes the next byte of the file, and reports whether it completes an
// end marker.
func (g *endMarkerGuard) scan(c byte) bool {
	switch {
	case g.marker == 0 && g.recordStart && !g.quoted && c == '\\':
		g.marker = 1
		g.recordStart = false
		return false
	case g.marker == 1 && c == '.':
		g.marker = 2
		return false
	case g.marker == 2 && (c == '\n' || c == '\r'):
		return true
	}
	g.marker = 0
	afterCR := g.afterCR
	g.afterCR = c == '\r'
	switch c {
	case '"':
		g.quoted = !g.quoted
		g.recordStart = false
	case '\n':
		if !afterCR {
			g.line++
		}
		g.recordStart = !g.quoted
	case '\r':
		g.line++
		g.recordStart = !g.quoted
	default:
		g.recordStart = false
	}
	return false
}

// statementLine returns the line of the file at position pos of the
// statement ins after its table was replaced by temp. pos counts characters
// from 1, as PostgreSQL does; 0 means no position.
func statementLine(ins declaration.Insert, temp string, pos int) int {
	if pos <= 0 {
		return ins.Line
	}
	replacement := tableReplacement(temp)
	sent := ins.SQL[:ins.TableStart] + replacement + ins.SQL[ins.TableEnd:]
	// The byte offset of the character at pos. Ranging over a string visits
	// the first byte of each character.
	offset := len(sent)
	for i := range sent {
		pos--
		if pos == 0 {
			offset = i
			break
		}
	}
	// The same offset in the statement as the file holds it.
	end := ins.TableStart + len(replacement)
	switch {
	case offset >= end:
		offset = offset - end + ins.TableEnd
	case offset >= ins.TableStart:
		offset = ins.TableStart
	}
	offset = min(offset, len(ins.SQL))
	return ins.Line + strings.Count(ins.SQL[:offset], "\n")
}
