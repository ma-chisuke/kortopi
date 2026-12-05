package postgres

import (
	"slices"
	"strconv"
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
)

// Names of the functions whose calls a dump writes around the rows.
const (
	parseSetConfig = "pg_catalog.set_config"
	parseSetval    = "pg_catalog.setval"
)

// parseSkipped reports whether a statement is one that pg_dump writes around
// the rows, which the reader skips: SET, and SELECT of
// pg_catalog.set_config(...) or pg_catalog.setval(...). kortopi runs none of
// them: it pins its own settings, and it does not manage sequences. The
// reader still checks that a skipped statement does not change what the
// values of the file mean (checkSetting).
func parseSkipped(n *pg.Node) bool {
	switch s := n.GetNode().(type) {
	case *pg.Node_VariableSetStmt:
		kind := s.VariableSetStmt.GetKind()
		return kind != pg.VariableSetKind_VAR_RESET && kind != pg.VariableSetKind_VAR_RESET_ALL
	case *pg.Node_ConstraintsSetStmt:
		return true
	case *pg.Node_SelectStmt:
		_, name := parseDumpCall(s.SelectStmt)
		return name != ""
	default:
		return false
	}
}

// parseDumpCall returns the call and the name of the function when s is
// exactly SELECT pg_catalog.set_config(...) or SELECT
// pg_catalog.setval(...), with nothing else in the statement. Otherwise the
// name is empty.
func parseDumpCall(s *pg.SelectStmt) (*pg.FuncCall, string) {
	if len(s.GetTargetList()) != 1 || s.GetOp() != pg.SetOperation_SETOP_NONE ||
		len(s.GetDistinctClause()) > 0 || s.GetIntoClause() != nil || len(s.GetFromClause()) > 0 ||
		s.GetWhereClause() != nil || len(s.GetGroupClause()) > 0 || s.GetHavingClause() != nil ||
		len(s.GetWindowClause()) > 0 || len(s.GetValuesLists()) > 0 || len(s.GetSortClause()) > 0 ||
		s.GetLimitOffset() != nil || s.GetLimitCount() != nil || len(s.GetLockingClause()) > 0 ||
		s.GetWithClause() != nil {
		return nil, ""
	}
	target := s.GetTargetList()[0].GetResTarget()
	if target == nil || target.GetName() != "" || len(target.GetIndirection()) > 0 {
		return nil, ""
	}
	call := target.GetVal().GetFuncCall()
	if call == nil || len(call.GetAggOrder()) > 0 || call.GetAggFilter() != nil || call.GetOver() != nil ||
		call.GetAggWithinGroup() || call.GetAggStar() || call.GetAggDistinct() || call.GetFuncVariadic() {
		return nil, ""
	}
	if name := parseNames(call.GetFuncname()); name == parseSetConfig || name == parseSetval {
		return call, name
	}
	return nil, ""
}

// parseSetting is a setting that changes how PostgreSQL reads the values of
// the file. kortopi reads and loads every file with the pinned value, so a
// skipped statement may set the setting only to that value.
type parseSetting struct {
	// name is the name of the setting, as messages write it. PostgreSQL
	// matches names in any case.
	name string
	// pinned is the value that kortopi pins, as messages write it.
	pinned string
	// rule, when it is not empty, says what the value must be, in place of
	// "must stay" and pinned.
	rule string
	// sessionValue is true for a setting that a statement may give the value
	// of the session, with DEFAULT or FROM CURRENT. Such a statement names no
	// value of its own, and kortopi reads the file in place of the value of
	// the session whether or not the file holds the statement.
	sessionValue bool
	// names are the values of a setting whose values PostgreSQL takes as
	// written, as the names of files and locales: an unquoted word, which the
	// parser folds to lower case, does not name them.
	names []string
	// invalid, when it is not nil, says why the reader refuses the values of
	// a statement, such as why PostgreSQL refuses them, and what to do
	// instead, or returns "" for either: an empty todo keeps todo below.
	invalid func(values []*pg.Node, call bool) (why, todo string)
	// accepts reports whether the values of a statement mean the pinned value.
	// call is true for the values of pg_catalog.set_config, which writes the
	// value in one string, and false for those of SET.
	accepts func(values []*pg.Node, call bool) bool
	// todo says what the user can do instead.
	todo string
}

// parseSettings are the settings that a skipped statement must not change,
// because each can make a value of the file mean another value than kortopi
// reads: those that kortopi pins for reading the values (ADR-0023,
// ADR-0037), but extra_float_digits and bytea_output, which change how a
// value prints, not how it reads, row_security, which changes which rows a
// query sees, and xmloption, which can only make PostgreSQL refuse an xml
// value that kortopi reads as content (ADR-0058).
var parseSettings = []parseSetting{
	{
		name: "standard_conforming_strings", pinned: "on", accepts: parseOne(parseIsOn),
		todo: "write the strings in the standard form, where a backslash is an ordinary character and E'...' holds escapes, and remove the statement",
	},
	{
		name: "client_encoding", pinned: "UTF8", accepts: parseOne(parseIsUTF8),
		todo: "convert the file to UTF-8 and remove the statement",
	},
	{
		name: "TimeZone", pinned: "UTC", accepts: parseOne(parseIsUTC),
		todo: "write the offset in each value, as in '2026-04-01 09:00:00+09', and remove the statement",
	},
	{
		name: "DateStyle", pinned: "ISO, MDY", accepts: parseIsISODates, invalid: parseDateStyleProblem,
		rule: "must set no other output format than ISO and no other date order than MDY",
		todo: "write dates as YYYY-MM-DD and remove the statement",
	},
	{
		name: "IntervalStyle", pinned: "postgres", accepts: parseOne(parseIsPostgresIntervals),
		todo: "write intervals in the form of the postgres style, such as '1 day 02:00:00', and remove the statement",
	},
	{
		name: "array_nulls", pinned: "on", accepts: parseOne(parseIsOn),
		todo: `write an element that is the text NULL in double quotes, as in '{a,"NULL"}', and remove the statement`,
	},
	{
		name: "timezone_abbreviations", pinned: "Default", accepts: parseOne(parseIsDefaultAbbreviations), names: []string{"Default"},
		todo: "write the offset in each value instead of an abbreviation of a time zone, as in '2026-01-01 00:00:00+10', and remove the statement",
	},
	{
		name: "lc_monetary", pinned: "C", accepts: parseOne(parseIsCLocale), names: []string{"C", "POSIX"},
		todo: "write money in the form of the C locale, such as '1234.56', and remove the statement",
	},
	{
		name: "search_path", rule: "must name no schema before pg_catalog", accepts: parseNoSchemaBeforeCatalog, sessionValue: true,
		invalid: parseInvalidPath,
		todo: "remove the statement: kortopi reads the names of a SQL file with the search path set to pg_catalog, " +
			"where PostgreSQL would look for a type or an operator of the file in a schema before pg_catalog first, " +
			"so write a cast to a type of another schema with its schema",
	},
}

// checkSetting returns an error when a skipped statement sets one of
// parseSettings to another value than kortopi pins. Such a statement would
// change what the values of the file mean, and kortopi does not run it.
func (r *parseReader) checkSetting(raw *pg.RawStmt, limit int) error {
	var (
		name   string
		values []*pg.Node
		how    string // how the statement sets the setting when not to values
		inCall bool   // the statement calls pg_catalog.set_config
	)
	switch s := raw.GetStmt().GetNode().(type) {
	case *pg.Node_VariableSetStmt:
		set := s.VariableSetStmt
		name = set.GetName()
		switch set.GetKind() {
		case pg.VariableSetKind_VAR_SET_DEFAULT:
			how = "to DEFAULT"
		case pg.VariableSetKind_VAR_SET_CURRENT:
			how = "FROM CURRENT"
		case pg.VariableSetKind_VARIABLE_SET_KIND_UNDEFINED, pg.VariableSetKind_VAR_SET_VALUE,
			pg.VariableSetKind_VAR_SET_MULTI, pg.VariableSetKind_VAR_RESET, pg.VariableSetKind_VAR_RESET_ALL:
			values = set.GetArgs()
		}
	case *pg.Node_SelectStmt:
		call, fn := parseDumpCall(s.SelectStmt)
		args := call.GetArgs()
		if fn != parseSetConfig || len(args) < 2 {
			return nil
		}
		var ok bool
		if name, ok = parseStringConst(args[0]); !ok {
			st, err := r.statement(raw, limit)
			if err != nil {
				return err
			}
			return r.errorf(st.start,
				"the name of the setting in %s(...) is not a string constant: write the name as a constant, so that kortopi can tell that the statement does not change what the values mean",
				parseSetConfig)
		}
		values, inCall = args[1:2], true
		if args[1].GetAConst().GetIsnull() {
			how = "to NULL, which PostgreSQL takes as DEFAULT, the value of the session"
		}
	default:
		return nil
	}

	for _, setting := range parseSettings {
		if !strings.EqualFold(name, setting.name) || how == "" && setting.accepts(values, inCall) || how != "" && setting.sessionValue {
			continue
		}
		st, err := r.statement(raw, limit)
		if err != nil {
			return err
		}
		todo := setting.todo
		switch {
		case how == "to DEFAULT" && strings.EqualFold(setting.pinned, "DEFAULT"):
			// The value is a word that is also the keyword.
			how += ", which without quotes is the keyword for the value of the session, not the name " + setting.pinned
			todo = "write the name in quotes, as '" + setting.pinned + "', or remove the statement"
		case how == "":
			texts := make([]string, 0, len(values))
			for _, v := range values {
				text, name := r.settingText(&st, v), parseMisspelledName(setting.names, v)
				switch folded, _ := parseStringConst(v); {
				case setting.names != nil && r.unquotedWord(&st, v) && folded != text:
					// The parser folds the word, and PostgreSQL takes the
					// folded name as written.
					text += " without quotes, which PostgreSQL folds to " + folded
					if name != "" {
						text += " and refuses"
					}
				case name != "":
					text += ", which PostgreSQL refuses, as it takes the name as written"
				}
				if name != "" {
					todo = "write the name in quotes, as '" + name + "', or remove the statement"
				}
				texts = append(texts, text)
			}
			how = "to " + strings.Join(texts, ", ")
			if setting.invalid != nil {
				if why, instead := setting.invalid(values, inCall); why != "" {
					how += ", " + why
					if instead != "" {
						todo = instead
					}
				}
			}
		}
		rule := setting.rule
		if rule == "" {
			rule = "must stay " + setting.pinned
		}
		return r.errorf(st.start, "%s %s, but this statement sets it %s: %s", setting.name, rule, how, todo)
	}
	return nil
}

// parseMisspelledName returns the name of names that a value of a statement
// writes in another case, which PostgreSQL refuses because it takes the name
// as written, or "".
func parseMisspelledName(names []string, value *pg.Node) string {
	s, ok := parseStringConst(value)
	if !ok {
		return ""
	}
	for _, name := range names {
		if strings.EqualFold(name, s) && name != s {
			return name
		}
	}
	return ""
}

// unquotedWord reports whether a value of a statement is a word without
// quotes, which the parser folds to lower case, rather than a string or an
// identifier in double quotes.
func (r *parseReader) unquotedWord(st *parseStmt, value *pg.Node) bool {
	c := value.GetAConst()
	if c == nil || c.GetSval() == nil {
		return false
	}
	i := st.tokenAt(int(c.GetLocation()))
	if i < 0 {
		return false
	}
	t := st.tokens[i]
	return (t.token == pg.Token_IDENT || t.keyword) && r.text[t.start] != '"'
}

// settingText returns the value of a setting as the statement writes it.
func (r *parseReader) settingText(st *parseStmt, value *pg.Node) string {
	c := value.GetAConst()
	if c == nil {
		return "an expression"
	}
	// The parser folds a minus into a number, and the number starts at the
	// minus.
	switch v := c.GetVal().(type) {
	case *pg.A_Const_Ival:
		return strconv.Itoa(int(v.Ival.GetIval()))
	case *pg.A_Const_Fval:
		return v.Fval.GetFval()
	}
	return r.tokenText(st, int(c.GetLocation()), "another value")
}

// parseOne turns a check of one value into a check of the values of a
// statement, which must hold exactly that one value.
func parseOne(accepts func(*pg.Node) bool) func([]*pg.Node, bool) bool {
	return func(values []*pg.Node, _ bool) bool {
		return len(values) == 1 && accepts(values[0])
	}
}

// parseStringConst returns the string of a string constant.
func parseStringConst(n *pg.Node) (string, bool) {
	if s := n.GetAConst().GetSval(); s != nil {
		return s.GetSval(), true
	}
	return "", false
}

// parseIsOn reports whether a value of a boolean setting means on, as
// PostgreSQL reads it: true, yes, on, 1, or a prefix of true or yes, in any
// case.
func parseIsOn(value *pg.Node) bool {
	c := value.GetAConst()
	switch v := c.GetVal().(type) {
	case *pg.A_Const_Sval:
		s := strings.ToLower(v.Sval.GetSval())
		return parseStartOf(s, "true") || parseStartOf(s, "yes") || s == "on" || s == "1"
	case *pg.A_Const_Ival:
		return v.Ival.GetIval() == 1
	case *pg.A_Const_Boolval:
		return v.Boolval.GetBoolval()
	default:
		return false
	}
}

// parseStartOf reports whether s is a start of word that is not empty, as
// "t" and "ye" are of "true" and "yes".
func parseStartOf(s, word string) bool {
	return s != "" && len(s) <= len(word) && word[:len(s)] == s
}

// parseIsUTF8 reports whether a value of client_encoding names UTF8. Like
// PostgreSQL, it ignores case and every character that is not a letter or a
// digit, and accepts the alias unicode.
func parseIsUTF8(value *pg.Node) bool {
	s, ok := parseStringConst(value)
	if !ok {
		return false
	}
	clean := strings.Map(func(c rune) rune {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			return c
		case c >= 'A' && c <= 'Z':
			return c - 'A' + 'a'
		default:
			return -1
		}
	}, s)
	return clean == "utf8" || clean == "unicode"
}

// parseIsUTC reports whether a value of TimeZone means UTC: UTC or Etc/UTC
// in any case, or an offset of 0 hours, which PostgreSQL reads as a number.
func parseIsUTC(value *pg.Node) bool {
	c := value.GetAConst()
	switch v := c.GetVal().(type) {
	case *pg.A_Const_Sval:
		s := v.Sval.GetSval()
		return strings.EqualFold(s, "UTC") || strings.EqualFold(s, "Etc/UTC") || parseIsZero(s)
	case *pg.A_Const_Ival:
		return v.Ival.GetIval() == 0
	case *pg.A_Const_Fval:
		return parseIsZero(v.Fval.GetFval())
	default:
		return false
	}
}

// parseIsZero reports whether s is a number that equals 0.
func parseIsZero(s string) bool {
	f, err := strconv.ParseFloat(s, 64)
	return err == nil && f == 0
}

// parseIsISODates reports whether the values of DateStyle set no other
// output format than ISO and no other date order than MDY, as PostgreSQL
// reads them (parseReadDateStyle). The date order decides how a date such as
// 01/02/2026 reads, and the output format how a date that the file casts to
// text reads, as '2026-01-02'::date::text. A part that the values do not
// set stays as the session has it, as without the statement: a file that
// psql runs leaves it to the session either way, and kortopi reads the file
// in its own settings (ADR-0066). The part DEFAULT takes the value that the
// session started with, which the file does not show, so a value that holds
// it is refused, as TO DEFAULT is.
//
// It also accepts every value that parseWasISODates accepts, so that no file
// that a plan read before fails.
func parseIsISODates(values []*pg.Node, _ bool) bool {
	if parseWasISODates(values) {
		return true
	}
	s, ok := parseDateStyleText(values)
	if !ok {
		return false
	}
	d := parseReadDateStyle(s)
	return d.refused == "" && !d.defaulted && (d.format == "" || d.format == "ISO") && (d.order == "" || d.order == "MDY")
}

// parseDateStyleProblem says why the reader refuses the values of DateStyle
// that parseIsISODates does not accept, and what to do when that is not to
// write dates as YYYY-MM-DD.
func parseDateStyleProblem(values []*pg.Node, _ bool) (string, string) {
	s, ok := parseDateStyleText(values)
	if !ok {
		return "", ""
	}
	d := parseReadDateStyle(s)
	switch {
	case d.refused != "":
		return d.refused + ", so PostgreSQL refuses the statement", "write the value as 'ISO, MDY', or remove the statement"
	case d.defaulted:
		return "where DEFAULT stands for the value of the session, which the file does not show", ""
	}
	var sets []string
	if d.format != "" && d.format != "ISO" {
		sets = append(sets, "the output format "+d.format)
	}
	if d.order != "" && d.order != "MDY" {
		sets = append(sets, "the date order "+d.order)
	}
	if len(sets) == 0 {
		return "", ""
	}
	return "which sets " + strings.Join(sets, " and "), ""
}

// parseDateStyleText returns the value of DateStyle that the values of a
// statement give, as PostgreSQL makes it: SET joins its values with ", ",
// and set_config gives one string. It reports false when a value is not a
// constant.
func parseDateStyleText(values []*pg.Node) (string, bool) {
	texts := make([]string, 0, len(values))
	for _, v := range values {
		switch c := v.GetAConst().GetVal().(type) {
		case *pg.A_Const_Sval:
			texts = append(texts, c.Sval.GetSval())
		case *pg.A_Const_Ival:
			texts = append(texts, strconv.Itoa(int(c.Ival.GetIval())))
		case *pg.A_Const_Fval:
			texts = append(texts, c.Fval.GetFval())
		default:
			return "", false
		}
	}
	return strings.Join(texts, ", "), true
}

// parseDateStyle is what a value of DateStyle sets, as PostgreSQL reads it.
type parseDateStyle struct {
	// format is the output format, ISO, SQL, Postgres, or German, and order
	// the date order, MDY, DMY, or YMD, as SHOW DateStyle writes them. Each
	// is "" when the value leaves it as the session has it, and DEFAULT when
	// the value takes it from the value that the session started with.
	format, order string
	// defaulted is true when a part of the value is DEFAULT.
	defaulted bool
	// refused says why PostgreSQL refuses the value, or is "".
	refused string
}

// parseReadDateStyle reads a value of DateStyle as PostgreSQL 15 to 18 read
// it (check_datestyle). The value is a list of parts separated by commas,
// which PostgreSQL splits as a list of names (parseSplitNames); an empty
// value sets nothing. A part, compared in any case of ASCII, is one of these:
//
//   - an output format: ISO, SQL, a word that starts with POSTGRES, or
//     GERMAN, which also sets the date order DMY when no part sets one;
//   - a date order: YMD; DMY or a word that starts with EURO; MDY, US, or a
//     word that starts with NONEURO;
//   - DEFAULT, which takes each of the two that no part sets from the value
//     that the session started with.
//
// PostgreSQL refuses a value that is not such a list, a value with another
// part, and a value with two output formats or two date orders; a part
// twice is no conflict.
//
// PostgreSQL 17 and 18 read a vertical tab as white space between the
// parts, and 15 and 16 as a character of a part, which they do not know.
// The reader reads it as 17 does, so each version reads a value with a
// vertical tab as the reader does, or refuses it.
func parseReadDateStyle(s string) parseDateStyle {
	parts, ok := parseSplitNames(s)
	if !ok {
		return parseDateStyle{refused: "which is not a list that PostgreSQL reads"}
	}
	var (
		d                   parseDateStyle
		hasFormat, hasOrder bool
		unknown             bool
		conflicts           []string
	)
	set := func(part *string, has *bool, value, conflict string) {
		if *has && *part != value && !slices.Contains(conflicts, conflict) {
			conflicts = append(conflicts, conflict)
		}
		*part, *has = value, true
	}
	format := func(value string) { set(&d.format, &hasFormat, value, "two output formats") }
	order := func(value string) { set(&d.order, &hasOrder, value, "two date orders") }
	for _, p := range parts {
		switch p = parseASCIIFold(p); {
		case p == "iso":
			format("ISO")
		case p == "sql":
			format("SQL")
		case strings.HasPrefix(p, "postgres"):
			format("Postgres")
		case p == "german":
			format("German")
			if !hasOrder {
				d.order = "DMY"
			}
		case p == "ymd":
			order("YMD")
		case p == "dmy", strings.HasPrefix(p, "euro"):
			order("DMY")
		case p == "mdy", p == "us", strings.HasPrefix(p, "noneuro"):
			order("MDY")
		case p == "default":
			d.defaulted = true
			if !hasFormat {
				d.format = "DEFAULT"
			}
			if !hasOrder {
				d.order = "DEFAULT"
			}
		default:
			unknown = true
		}
	}
	switch {
	case unknown:
		return parseDateStyle{refused: "which holds a part that PostgreSQL does not know"}
	case conflicts != nil:
		return parseDateStyle{refused: "which sets " + strings.Join(conflicts, " and ")}
	}
	return d
}

// parseASCIIFold returns s with the capital letters of ASCII in lower case,
// as PostgreSQL folds a word that it compares in any case. Other letters
// stay, so a word with the capital I with a dot is not a word of ASCII.
func parseASCIIFold(s string) string {
	return strings.Map(func(c rune) rune {
		if c >= 'A' && c <= 'Z' {
			return c - 'A' + 'a'
		}
		return c
	}, s)
}

// parseWasISODates is the rule of ADR-0058 for DateStyle: ISO alone or with
// MDY, in any order and case, with the values joined and split at commas,
// and white space around each part. Its case and its white space are those
// of Unicode, so it also accepts values that PostgreSQL refuses, such as
// 'İSO' or 'ISO' with a no-break space after it: psql stops on the
// statement, or goes on with DateStyle as the session has it, as without
// the statement. parseIsISODates keeps accepting them, so that no file that
// a plan read before fails.
func parseWasISODates(values []*pg.Node) bool {
	iso := false
	for _, v := range values {
		s, ok := parseStringConst(v)
		if !ok {
			return false
		}
		for part := range strings.SplitSeq(s, ",") {
			switch strings.ToLower(strings.TrimSpace(part)) {
			case "iso":
				iso = true
			case "mdy":
			default:
				return false
			}
		}
	}
	return iso
}

// parseIsPostgresIntervals reports whether a value of IntervalStyle is
// postgres, in any case.
func parseIsPostgresIntervals(value *pg.Node) bool {
	s, ok := parseStringConst(value)
	return ok && strings.EqualFold(s, "postgres")
}

// parseIsDefaultAbbreviations reports whether a value of
// timezone_abbreviations names the set Default. PostgreSQL finds the file of
// a set by its name as written, so default in lower case names no set.
func parseIsDefaultAbbreviations(value *pg.Node) bool {
	s, ok := parseStringConst(value)
	return ok && s == "Default"
}

// parseIsCLocale reports whether a value of lc_monetary names the locale C,
// or POSIX, its other name. The names of locales are exact: the parser folds
// an unquoted C to c, which names no locale.
func parseIsCLocale(value *pg.Node) bool {
	s, ok := parseStringConst(value)
	return ok && (s == "C" || s == "POSIX")
}

// parseNoSchemaBeforeCatalog reports whether the values of search_path name
// no schema before pg_catalog. PostgreSQL looks for a type, a function, and
// an operator in pg_catalog before the schemas of the path, unless the path
// names pg_catalog after another schema. A path that names none before it
// therefore finds a name of the file where kortopi finds it, with the search
// path set to pg_catalog, or finds a type of another schema where kortopi
// finds none and fails. SET writes each schema as a value of its own, as SET
// SCHEMA does, and set_config writes them in one string, separated by commas.
func parseNoSchemaBeforeCatalog(values []*pg.Node, call bool) bool {
	var names []string
	for _, v := range values {
		s, ok := parseStringConst(v)
		if !ok {
			return false
		}
		if !call {
			names = append(names, s)
			continue
		}
		split, ok := parseSplitNames(s)
		if !ok {
			return false
		}
		names = append(names, split...)
	}
	return slices.Index(names, "pg_catalog") <= 0
}

// parseInvalidPath says why PostgreSQL refuses a value of search_path that
// set_config writes, when it is not a list of names that PostgreSQL reads.
func parseInvalidPath(values []*pg.Node, call bool) (string, string) {
	if !call || len(values) != 1 {
		return "", ""
	}
	s, ok := parseStringConst(values[0])
	if !ok {
		return "", ""
	}
	if _, ok := parseSplitNames(s); ok {
		return "", ""
	}
	return "which is not a list of names that PostgreSQL reads, so PostgreSQL refuses the statement",
		"write the schemas as names separated by commas, or remove the statement"
}

// parseSplitNames splits a list of names separated by commas, as PostgreSQL
// splits the value of search_path that set_config gives: white space around
// a name is ignored, a name in double quotes is exact, with "" for a double
// quote, and any other name is folded to lower case. It reports false for a
// list that PostgreSQL refuses, such as one with an empty name without
// quotes; "" in double quotes is a name.
func parseSplitNames(s string) ([]string, bool) {
	space := func(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v' }
	i := 0
	skip := func() {
		for i < len(s) && space(s[i]) {
			i++
		}
	}
	skip()
	if i == len(s) {
		return nil, true
	}
	var names []string
	for {
		var name strings.Builder
		if s[i] == '"' {
			for i++; ; i++ {
				if i == len(s) {
					return nil, false
				}
				if s[i] == '"' {
					if i+1 < len(s) && s[i+1] == '"' {
						i++
					} else {
						i++
						break
					}
				}
				name.WriteByte(s[i])
			}
		} else {
			for ; i < len(s) && s[i] != ',' && !space(s[i]); i++ {
				c := s[i]
				if c >= 'A' && c <= 'Z' {
					c += 'a' - 'A'
				}
				name.WriteByte(c)
			}
			if name.Len() == 0 {
				return nil, false
			}
		}
		names = append(names, name.String())
		skip()
		if i == len(s) {
			return names, true
		}
		if s[i] != ',' {
			return nil, false
		}
		i++
		skip()
		if i == len(s) {
			return nil, false
		}
	}
}

// parseNames joins the parts of a qualified name with dots.
func parseNames(parts []*pg.Node) string {
	names := make([]string, 0, len(parts))
	for _, p := range parts {
		switch v := p.GetNode().(type) {
		case *pg.Node_String_:
			names = append(names, v.String_.GetSval())
		case *pg.Node_AStar:
			names = append(names, "*")
		default:
			names = append(names, "?")
		}
	}
	return strings.Join(names, ".")
}

// rejectStatement returns the error for a statement that is neither an
// INSERT nor skipped.
func (r *parseReader) rejectStatement(st *parseStmt) error {
	if c := st.node.GetCopyStmt(); c != nil && c.GetIsFrom() && !c.GetIsProgram() && c.GetFilename() == "" {
		return r.errorf(st.start,
			"COPY ... FROM stdin is not accepted: write the rows as INSERT ... VALUES statements, as pg_dump --column-inserts writes them, or as a CSV file")
	}
	kind := r.statementKind(st)
	if st.node.GetSelectStmt() != nil {
		return r.errorf(st.start,
			"%s is not accepted: a SQL declaration holds only INSERT ... VALUES statements, and skips only the calls of pg_catalog.set_config and pg_catalog.setval that a dump writes",
			kind)
	}
	if word, _, _ := strings.Cut(kind, " "); schemaStatements[word] {
		// A dump of the schema and the rows writes the schema first.
		return r.errorf(st.start, "%s is not accepted: a SQL declaration holds only INSERT ... VALUES statements: "+
			"remove the statement, or, for a dump, dump the rows alone, with pg_dump --data-only --column-inserts", kind)
	}
	return r.errorf(st.start, "%s is not accepted: a SQL declaration holds only INSERT ... VALUES statements", kind)
}

// schemaStatements are the first words of the statements that change or
// describe the schema, which pg_dump writes when it dumps the schema with
// the rows, without --data-only.
var schemaStatements = map[string]bool{
	"CREATE": true, "ALTER": true, "DROP": true, "COMMENT": true, "GRANT": true, "REVOKE": true, "SECURITY": true,
}

// parseAlterKinds names an ALTER statement by the kind of object.
var parseAlterKinds = map[pg.ObjectType]string{
	pg.ObjectType_OBJECT_TABLE:         "ALTER TABLE",
	pg.ObjectType_OBJECT_FOREIGN_TABLE: "ALTER FOREIGN TABLE",
	pg.ObjectType_OBJECT_INDEX:         "ALTER INDEX",
	pg.ObjectType_OBJECT_MATVIEW:       "ALTER MATERIALIZED VIEW",
	pg.ObjectType_OBJECT_SEQUENCE:      "ALTER SEQUENCE",
	pg.ObjectType_OBJECT_TYPE:          "ALTER TYPE",
	pg.ObjectType_OBJECT_VIEW:          "ALTER VIEW",
}

// statementKind names the kind of a statement for an error, such as UPDATE
// or CREATE TABLE.
func (r *parseReader) statementKind(st *parseStmt) string {
	first := st.tokens[0]
	word := ""
	if first.keyword {
		word = strings.ToUpper(r.text[first.start:first.end])
	}
	switch s := st.node.GetNode().(type) {
	case *pg.Node_UpdateStmt:
		return "UPDATE"
	case *pg.Node_DeleteStmt:
		return "DELETE"
	case *pg.Node_MergeStmt:
		return "MERGE"
	case *pg.Node_CopyStmt:
		return "COPY"
	case *pg.Node_TruncateStmt:
		return "TRUNCATE"
	case *pg.Node_CreateStmt:
		return "CREATE TABLE"
	case *pg.Node_AlterTableStmt:
		if kind, ok := parseAlterKinds[s.AlterTableStmt.GetObjtype()]; ok {
			return kind
		}
	case *pg.Node_SelectStmt:
		if word == "VALUES" || word == "TABLE" {
			return word
		}
		return "SELECT"
	}
	if word == "" {
		return "this statement"
	}
	return word
}
