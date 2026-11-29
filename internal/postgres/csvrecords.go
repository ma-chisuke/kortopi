package postgres

import (
	"bufio"
	"errors"
	"io"
	"os"
	"slices"
	"strconv"
	"time"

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

// csvRecord is a record of a CSV file, the header among them: the lines of
// the file on which it starts and ends, from 1, the line that COPY names in
// an error of the record, and its fields.
type csvRecord struct {
	line, end int
	copyLine  int
	header    bool
	fields    []csvField
}

// empty reports whether the record is an empty line outside quotes, which
// COPY reads as a row of one field that is NULL.
func (r csvRecord) empty() bool {
	return len(r.fields) == 1 && r.fields[0].null()
}

// scanCSVRecords reads the records of a CSV file from r, after the byte
// order mark, as COPY reads them in the CSV format of kortopi (copySQL):
// fields that commas separate, with double quotes around a value that may
// hold commas and line breaks, and a doubled double quote inside them for
// one. A record ends at a line break outside quotes: LF, CRLF, or a CR
// alone. It calls f for each record, the header first, with the lines of the
// file on which it starts and ends, which LF and a CR alone end, and with the
// line that COPY names in its errors: COPY counts a line for each record, and
// one for each line break inside quotes of the kind that ends the first line
// of the file, so in a file of CRLF, an LF alone inside quotes is no line for
// it. It is for the errors of a plan, which name lines: PostgreSQL reads the
// rows of a plan (ADR-0009). A file whose load failed need not be valid CSV:
// a quoted field that the file does not close ends at the last line of the
// file, as the end of the file ends it.
func scanCSVRecords(r io.Reader, f func(csvRecord)) error {
	br := bufio.NewReader(r)
	line, copyLine := 1, 1
	// eol is the character that ends the lines of the file for COPY: LF, or
	// CR for a file of CRLF or of CR, which the end of the header tells.
	var eol byte
	rec := csvRecord{line: line, copyLine: copyLine, header: true}
	var field []byte
	// broke is true after a line break inside quotes, until the next byte.
	var quoted, inQuotes, pending, broke bool
	endField := func() {
		rec.fields = append(rec.fields, csvField{text: string(field), quoted: quoted})
		field, quoted = field[:0], false
	}
	endRecord := func() {
		endField()
		rec.end = line
		f(rec)
		line++
		copyLine++
		pending = false
		rec = csvRecord{line: line, copyLine: copyLine}
	}
	next := func(c byte) bool {
		b, err := br.Peek(1)
		return err == nil && b[0] == c
	}
	for {
		c, err := br.ReadByte()
		if errors.Is(err, io.EOF) {
			if pending {
				rec.copyLine = copyLine
				endField()
				rec.end = line
				if broke {
					// The file ends with the line break of its last line.
					rec.end--
				}
				f(rec)
			}
			return nil
		}
		if err != nil {
			return err
		}
		broke = false
		switch {
		case inQuotes && c == '"' && next('"'):
			_, _ = br.ReadByte()
			field = append(field, '"')
		case inQuotes && c == '"':
			inQuotes = false
		case inQuotes:
			if c == '\n' || c == '\r' && !next('\n') {
				line++
				broke = true
			}
			if c == eol {
				copyLine++
			}
			field = append(field, c)
		case c == '"':
			inQuotes, quoted, pending = true, true, true
		case c == ',':
			endField()
			pending = true
		case c == '\r' && next('\n'):
			// The LF that follows ends the record.
			if eol == 0 {
				eol = '\r'
			}
		case c == '\n' || c == '\r':
			if eol == 0 {
				eol = c
			}
			rec.copyLine = copyLine
			endRecord()
		default:
			field = append(field, c)
			pending = true
		}
	}
}

// fileStamp is the size and the time of modification of a file, as a run
// first read it.
type fileStamp struct {
	size    int64
	modTime time.Time
}

// stampCSV keeps the stamp of the CSV file of table, before the load reads
// it, so that an error that reads the file again can tell that it changed
// in between.
func (s *Session) stampCSV(table declaration.Table) {
	info, err := os.Stat(table.Path(s.dir))
	if err != nil {
		return
	}
	if s.csvStamps == nil {
		s.csvStamps = make(map[string]fileStamp)
	}
	s.csvStamps[table.File] = fileStamp{size: info.Size(), modTime: info.ModTime()}
}

// readCSVAgain reads the CSV file of table again, for an error, and calls f
// for each of its records, the header among them. It reports false when it
// cannot read the file, or when the file has another size or time of
// modification than when the load read it: its lines may then not be those
// that the load read, so an error names none.
func (s *Session) readCSVAgain(table declaration.Table, f func(csvRecord)) bool {
	stamp, ok := s.csvStamps[table.File]
	info, err := os.Stat(table.Path(s.dir))
	if !ok || err != nil || info.Size() != stamp.size || !info.ModTime().Equal(stamp.modTime) {
		return false
	}
	file, err := declaration.OpenCSV(s.dir, table)
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	return scanCSVRecords(file, f) == nil
}

// csvKeyLines returns, for the CSV file of table and for each of matches,
// the lines of the file on which the rows start for which it holds, given
// the fields of the columns of key, in its order, and whether every such row
// is an empty line. It reads the file once for all of matches. It returns nil
// when it cannot read the file, when the file changed since the load read it
// (readCSVAgain), or when a record lacks a field of the key, which a file that
// COPY loaded does not.
func (s *Session) csvKeyLines(table declaration.Table, key []column, matches []func([]csvField) bool) (lines [][]int, empty []bool) {
	indexes := make([]int, len(key))
	for i, k := range key {
		if indexes[i] = slices.Index(table.Columns, k.name); indexes[i] < 0 {
			return nil, nil
		}
	}
	lines, empty = make([][]int, len(matches)), make([]bool, len(matches))
	for i := range empty {
		empty[i] = true
	}
	short := false
	fields := make([]csvField, len(key))
	ok := s.readCSVAgain(table, func(r csvRecord) {
		if r.header {
			return
		}
		for i, index := range indexes {
			if index >= len(r.fields) {
				short = true
				return
			}
			fields[i] = r.fields[index]
		}
		for i, match := range matches {
			if match(fields) {
				lines[i] = append(lines[i], r.line)
				empty[i] = empty[i] && r.empty()
			}
		}
	})
	if !ok || short {
		return nil, nil
	}
	for i := range empty {
		empty[i] = empty[i] && len(lines[i]) > 0
	}
	return lines, empty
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
