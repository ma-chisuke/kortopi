package postgres

import (
	"bufio"
	"errors"
	"io"
	"slices"
	"strconv"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// csvField is a field of a record of a CSV file, as COPY reads it in the CSV
// format: its text, without the quotes, and whether it held a quote, which
// keeps an empty field from being NULL.
type csvField struct {
	text   string
	quoted bool
}

// null reports whether COPY reads the field as NULL: it is empty, and holds
// no quote.
func (f csvField) null() bool {
	return f.text == "" && !f.quoted
}

// csvRecord is a record of a CSV file: the line of the file on which it
// starts, from 1, and its fields.
type csvRecord struct {
	line   int
	fields []csvField
}

// empty reports whether the record is an empty line, which COPY reads as a
// row of one field that is NULL.
func (r csvRecord) empty() bool {
	return len(r.fields) == 1 && r.fields[0].null()
}

// scanCSVRecords reads the records of a CSV file after its header, from r,
// after the byte order mark, as COPY reads them in the CSV format of kortopi
// (copySQL): fields that commas separate, with double quotes around a value
// that may hold commas and line breaks, and a doubled double quote inside
// them for one. A record ends at a line break outside quotes: LF, CRLF, or a
// CR alone. It calls f for each record, with the line on which it starts, as
// COPY counts the lines of the file. It is for the errors of a plan, which
// name lines: PostgreSQL reads the rows of a plan (ADR-0009), and a file
// that it loaded is valid CSV.
func scanCSVRecords(r io.Reader, f func(csvRecord)) error {
	br := bufio.NewReader(r)
	line, header := 1, true
	rec := csvRecord{line: line}
	var field []byte
	var quoted, inQuotes, pending bool
	endField := func() {
		rec.fields = append(rec.fields, csvField{text: string(field), quoted: quoted})
		field, quoted = field[:0], false
	}
	endRecord := func() {
		endField()
		if !header {
			f(rec)
		}
		header, pending = false, false
		rec = csvRecord{line: line}
	}
	next := func(c byte) bool {
		b, err := br.Peek(1)
		return err == nil && b[0] == c
	}
	for {
		c, err := br.ReadByte()
		if errors.Is(err, io.EOF) {
			if pending {
				endRecord()
			}
			return nil
		}
		if err != nil {
			return err
		}
		switch {
		case inQuotes && c == '"' && next('"'):
			_, _ = br.ReadByte()
			field = append(field, '"')
		case inQuotes && c == '"':
			inQuotes = false
		case inQuotes:
			if c == '\n' || c == '\r' && !next('\n') {
				line++
			}
			field = append(field, c)
		case c == '"':
			inQuotes, quoted, pending = true, true, true
		case c == ',':
			endField()
			pending = true
		case c == '\r' && next('\n'):
			// The LF that follows ends the record.
		case c == '\n' || c == '\r':
			line++
			endRecord()
		default:
			field = append(field, c)
			pending = true
		}
	}
}

// csvKeyLines returns, for the CSV file of table, the lines of the records
// for which match holds, given the fields of the columns of key, in its
// order, and whether every such record is an empty line. It returns nil when
// the file cannot be read, or a record lacks a field of the key, which a
// file that COPY loaded does not.
func (s *Session) csvKeyLines(table declaration.Table, key []column, match func([]csvField) bool) (lines []int, empty bool) {
	indexes := make([]int, len(key))
	for i, k := range key {
		if indexes[i] = slices.Index(table.Columns, k.name); indexes[i] < 0 {
			return nil, false
		}
	}
	f, err := declaration.OpenCSV(s.dir, table)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	empty, short := true, false
	fields := make([]csvField, len(key))
	err = scanCSVRecords(f, func(r csvRecord) {
		for i, index := range indexes {
			if index >= len(r.fields) {
				short = true
				return
			}
			fields[i] = r.fields[index]
		}
		if match(fields) {
			lines = append(lines, r.line)
			empty = empty && r.empty()
		}
	})
	if err != nil || short {
		return nil, false
	}
	return lines, empty && len(lines) > 0
}

// linesPhrase names the lines of total rows, of which lines holds the
// first: "line 3", "lines 2 and 4", or the first maxNamedRows and the
// number of the others.
func linesPhrase(lines []int, total int) string {
	listed := lines[:min(len(lines), maxNamedRows)]
	words := make([]string, len(listed))
	for i, n := range listed {
		words[i] = strconv.Itoa(n)
	}
	if more := total - len(listed); more > 0 {
		words = append(words, strconv.Itoa(more)+" more")
	}
	if len(words) == 1 {
		return "line " + words[0]
	}
	return "lines " + joinAnd(words)
}

// textsMatch reports whether fields hold texts, none of them NULL.
func textsMatch(texts []string) func([]csvField) bool {
	return func(fields []csvField) bool {
		for i, f := range fields {
			if f.null() || f.text != texts[i] {
				return false
			}
		}
		return true
	}
}

// anyNull reports whether a field of fields is NULL.
func anyNull(fields []csvField) bool {
	return slices.ContainsFunc(fields, csvField.null)
}
