package declaration

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// A name that is not in Unicode normalization form NFC, such as カ followed
// by the combining mark U+3099, prints in a terminal as the name in NFC does,
// ガ, although the two are other names to PostgreSQL. A file system or an
// archive that stores names in the decomposed form makes such names. kortopi
// never takes two names that differ only so for one (ADR-0059): it says that
// they differ, and prints them so that the difference shows.

// NotNFC reports whether s is valid UTF-8 and not in NFC.
func NotNFC(s string) bool {
	return utf8.ValidString(s) && !norm.NFC.IsNormalString(s)
}

// SameNFC reports whether a and b differ, and are equal once both are in
// NFC: whether they differ only in their Unicode normalization form.
func SameNFC(a, b string) bool {
	return a != b && norm.NFC.String(a) == norm.NFC.String(b)
}

// SameNFC reports whether n and o differ, and are equal once the schema and
// the name of each are in NFC.
func (n TableName) SameNFC(o TableName) bool {
	return n != o && norm.NFC.String(n.Schema) == norm.NFC.String(o.Schema) && norm.NFC.String(n.Name) == norm.NFC.String(o.Name)
}

// QuoteName returns a name in double quotes with the escapes of Go, as
// strconv.Quote does, and, for a name that is not in NFC, with each
// character that NFC would replace as an escape too (QuoteNFC).
func QuoteName(s string) string {
	if NotNFC(s) {
		return QuoteNFC(s)
	}
	return strconv.Quote(s)
}

// QuoteNFC returns s in double quotes, as strconv.Quote does, but for each
// character that NFC would replace, which it writes as an escape, \u and four
// hexadecimal digits, or \U and eight: a character that combines with the
// one before it, and one that is not in NFC by itself, such as U+212B, which
// NFC replaces with U+00C5. A string is in NFC when it holds neither, so a
// string that is not shows at least one escape.
func QuoteNFC(s string) string {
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

// Form names the Unicode normalization form of s, for a message: NFC, NFD,
// or "neither NFC nor NFD". A string that is in both, as one of ASCII
// letters is, is in NFC.
func Form(s string) string {
	switch {
	case norm.NFC.IsNormalString(s):
		return "NFC"
	case norm.NFD.IsNormalString(s):
		return "NFD"
	}
	return "neither NFC nor NFD"
}

// Forms says in which forms two names that differ only in their Unicode
// normalization form are written, for a message: "NFD in the file, NFC in
// the database", where in and nearIn say where name and the names of near
// come from. Names of near in several forms are joined with "or".
func Forms(name, in string, near []string, nearIn string) string {
	var forms []string
	for _, n := range near {
		if f := Form(n); !slices.Contains(forms, f) {
			forms = append(forms, f)
		}
	}
	return Form(name) + " in " + in + ", " + strings.Join(forms, " or ") + " in " + nearIn
}

// TableForms says, as Forms does, in which forms the names of tables are
// written that differ from name only in white space, case, or Unicode
// normalization form: the forms of the parts that differ, the name of the
// table, the name of the schema, or both together. A schema in NFC and a
// table in NFD would otherwise make a name in neither form.
func TableForms(name TableName, in string, near []TableName, nearIn string) string {
	schemaDiffers := slices.ContainsFunc(near, func(n TableName) bool { return n.Schema != name.Schema })
	nameDiffers := slices.ContainsFunc(near, func(n TableName) bool { return n.Name != name.Name })
	part := func(n TableName) string {
		switch {
		case !schemaDiffers:
			return n.Name
		case !nameDiffers:
			return n.Schema
		}
		return n.String()
	}
	parts := make([]string, len(near))
	for i, n := range near {
		parts[i] = part(n)
	}
	return Forms(part(name), in, parts, nearIn)
}
