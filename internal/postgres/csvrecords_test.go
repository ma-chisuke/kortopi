package postgres

import (
	"fmt"
	"strings"
	"testing"
)

// The records of a CSV file start and end on lines of the file: a quoted
// line break is part of a field, a doubled quote is a quote, and a field that
// holds a quote is no NULL, also when it is empty. COPY counts the lines
// otherwise in a file of CRLF that holds an LF alone inside quotes: it counts
// only the line breaks of the kind that ends the first line.
func TestScanCSVRecords(t *testing.T) {
	tests := []struct {
		name, file string
		want       []string
	}{
		{"rows", "a,b\n1,x\n2,y\n", []string{`2-2/2: "1" "x"`, `3-3/3: "2" "y"`}},
		{"no line break at the end", "a,b\n1,x\n2,y", []string{`2-2/2: "1" "x"`, `3-3/3: "2" "y"`}},
		{"CRLF", "a,b\r\n1,x\r\n2,y\r\n", []string{`2-2/2: "1" "x"`, `3-3/3: "2" "y"`}},
		{"a quoted line break", "a,b\n1,\"two\nlines\"\n2,y\n", []string{`2-3/3: "1" "two\nlines"!`, `4-4/4: "2" "y"`}},
		{"a quoted CRLF", "a,b\r\n1,\"two\r\nlines\"\r\n2,y\r\n", []string{`2-3/3: "1" "two\r\nlines"!`, `4-4/4: "2" "y"`}},
		{
			// COPY counts no line for the LF alone, nor for the blank line
			// that it makes inside the quotes.
			"an LF alone inside quotes in a file of CRLF", "code,name,capacity\r\n\"a\",\"x\n\ny\",1\r\nb,B\r\n",
			[]string{`2-4/2: "a"! "x\n\ny"! "1"`, `5-5/3: "b" "B"`},
		},
		{"a doubled quote", "a,b\n1,\"say \"\"hi\"\"\"\n", []string{`2-2/2: "1" "say \"hi\""!`}},
		{"NULL and the empty string", "a,b\n,\"\"\n", []string{`2-2/2: NULL ""!`}},
		{"empty lines", "a\nx\n\n\ny\n\n", []string{`2-2/2: "x"`, `3-3/3: NULL`, `4-4/4: NULL`, `5-5/5: "y"`, `6-6/6: NULL`}},
		{"a quote inside a field", "a,b\n1,x\"y,z\"w\n", []string{`2-2/2: "1" "xy,zw"!`}},
		{"header only", "a,b\n", nil},
		// A quoted field that the file does not close ends at the last line
		// of the file, also after the line break of that line.
		{"a quote that the file does not close", "a,b\n1,x\n2,\"y\n", []string{`2-2/2: "1" "x"`, `3-3/4: "2" "y\n"!`}},
		{"a quote that a file of CRLF does not close", "a,b\r\n1,x\r\n2,\"y\r\n", []string{`2-2/2: "1" "x"`, `3-3/4: "2" "y\r\n"!`}},
		{"a quote that the last line does not close", "a,b\n1,\"x\ny", []string{`2-3/3: "1" "x\ny"!`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			err := scanCSVRecords(strings.NewReader(tt.file), func(r csvRecord) {
				if r.header {
					if r.line != 1 || r.copyLine != 1 {
						t.Errorf("header on line %d, %d for COPY, want 1", r.line, r.copyLine)
					}
					return
				}
				fields := make([]string, len(r.fields))
				for i, f := range r.fields {
					switch {
					case f.null():
						fields[i] = "NULL"
					case f.quoted:
						fields[i] = fmt.Sprintf("%q!", f.text)
					default:
						fields[i] = fmt.Sprintf("%q", f.text)
					}
				}
				got = append(got, fmt.Sprintf("%d-%d/%d: %s", r.line, r.end, r.copyLine, strings.Join(fields, " ")))
			})
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(got) != fmt.Sprint(tt.want) {
				t.Errorf("records =\n%q\nwant\n%q", got, tt.want)
			}
		})
	}
}

func TestLinesPhrase(t *testing.T) {
	for _, tt := range []struct {
		lines []int
		total int
		want  string
	}{
		{[]int{3}, 1, "line 3"},
		{[]int{2, 4}, 2, "lines 2 and 4"},
		{[]int{2, 4, 6, 8, 10, 12}, 6, "lines 2, 4, 6, 8, 10, and 1 more"},
		{[]int{2, 4, 6, 8, 10}, 9, "lines 2, 4, 6, 8, 10, and 4 more"},
	} {
		if got := linesPhrase(tt.lines, tt.total); got != tt.want {
			t.Errorf("linesPhrase(%v, %d) = %q, want %q", tt.lines, tt.total, got, tt.want)
		}
	}
}
