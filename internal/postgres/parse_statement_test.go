package postgres

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	pg "github.com/pganalyze/pg_query_go/v6"
)

func TestParseInsertsSkipsSettings(t *testing.T) {
	t.Parallel()
	for _, stmt := range []string{
		"SET standard_conforming_strings = on;",
		"SET standard_conforming_strings TO 'on';",
		"SET standard_conforming_strings = ON;",
		"SET standard_conforming_strings = true;",
		"SET standard_conforming_strings = 'TRUE';",
		"SET standard_conforming_strings = 't';",
		"SET standard_conforming_strings = yes;",
		"SET standard_conforming_strings = 'y';",
		"SET standard_conforming_strings = 1;",
		"SET standard_conforming_strings = '1';",
		"SET LOCAL standard_conforming_strings = on;",
		`SET "Standard_Conforming_Strings" = on;`,
		"SET client_encoding = 'UTF8';",
		"SET client_encoding TO utf8;",
		"SET client_encoding = 'UTF-8';",
		"SET client_encoding = 'utf_8';",
		"SET client_encoding = unicode;",
		"SET CLIENT_ENCODING = 'Unicode';",
		"SET NAMES 'UTF8';",
		"SET NAMES 'utf-8';",
		"SELECT pg_catalog.set_config('standard_conforming_strings', 'on', false);",
		"SELECT pg_catalog.set_config('client_encoding', 'UTF8', false);",
		"SELECT pg_catalog.set_config('search_path', '', false);",
		"SELECT pg_catalog.setval('s.q', 1, true);",
		"SET search_path = s;",
		`SET search_path TO "$user", public;`,
		"SET search_path = pg_catalog, s;",
		"SET search_path = 'public, pg_catalog';",
		"SET SCHEMA 'app';",
		"SET search_path TO DEFAULT;",
		"SET search_path FROM CURRENT;",
		"SET LOCAL search_path = s, t;",
		"SELECT pg_catalog.set_config('search_path', 's', false);",
		`SELECT pg_catalog.set_config('search_path', ' PG_CATALOG , "A,""b" ', false);`,
		`SELECT pg_catalog.set_config('search_path', '"public, pg_catalog"', false);`,
		"SET array_nulls = on;",
		"SET array_nulls TO true;",
		"SET LOCAL array_nulls = 'yes';",
		"SELECT pg_catalog.set_config('array_nulls', 'on', false);",
		"SET timezone_abbreviations = 'Default';",
		"SET SESSION timezone_abbreviations TO 'Default';",
		"SELECT pg_catalog.set_config('timezone_abbreviations', 'Default', true);",
		"SET lc_monetary = 'C';",
		"SET lc_monetary TO 'POSIX';",
		"SELECT pg_catalog.set_config('lc_monetary', 'C', false);",
		"SET xmloption = content;",
		"SET xmloption TO 'CONTENT';",
		"SET XML OPTION CONTENT;",
		"SELECT pg_catalog.set_config('xmloption', 'content', false);",
		// xmloption can only make PostgreSQL refuse an xml value that kortopi
		// reads as content, so the reader skips it, as it skips
		// backslash_quote.
		"SET xmloption = document;",
		"SET XML OPTION DOCUMENT;",
		"SET LOCAL xmloption TO DEFAULT;",
		"SELECT pg_catalog.set_config('xmloption', 'document', false);",
		"SELECT pg_catalog.set_config('search_path', NULL, false);",
		`SELECT pg_catalog.set_config('search_path', '""', false);`,
		// Settings that do not change what a value of the file means.
		"SET statement_timeout = 0;",
		"SET lock_timeout = 0;",
		"SET idle_in_transaction_session_timeout = 0;",
		"SET transaction_timeout = 0;",
		"SET check_function_bodies = false;",
		"SET client_min_messages = warning;",
		"SET row_security = off;",
		"SET default_tablespace = '';",
		"SET default_table_access_method = heap;",
		"SET session_replication_role = replica;",
		"SET SESSION AUTHORIZATION 'app';",
		"SET ROLE app;",
		"SET TRANSACTION ISOLATION LEVEL SERIALIZABLE;",
		"SET bytea_output = escape;",
		"SET extra_float_digits = 3;",
		"SET backslash_quote = off;",
		"SET escape_string_warning = off;",
		"SET lc_numeric = 'de_DE.utf8';",
		"SET lc_time = 'de_DE.utf8';",
		"SET default_text_search_config = 'pg_catalog.german';",
		"SET transform_null_equals = on;",
		"SET xmlbinary = hex;",
		"SET quote_all_identifiers = on;",
		"SET TIME ZONE 'UTC';",
		"SET TIME ZONE utc;",
		"SET TIME ZONE 'Etc/UTC';",
		"SET TIME ZONE 0;",
		"SET TIME ZONE 0.0;",
		"SET timezone = 'etc/utc';",
		"SET LOCAL TimeZone TO 'UTC';",
		"SET SESSION timezone = '0';",
		"SELECT pg_catalog.set_config('TimeZone', 'UTC', false);",
		"SET IntervalStyle = postgres;",
		"SET intervalstyle TO 'POSTGRES';",
		"SET SESSION IntervalStyle = 'postgres';",
		"SELECT pg_catalog.set_config('IntervalStyle', 'postgres', false);",
	} {
		got, err := parseRun(t, stmt+"\nINSERT INTO s.t (a) VALUES (1);\n")
		if err != nil || len(got) != 1 {
			t.Errorf("%s: got %d statements and the error %v; want 1 statement", stmt, len(got), err)
		}
	}
}

func TestParseInsertsRejectsSettings(t *testing.T) {
	t.Parallel()
	const standard = "seed.sql:2: standard_conforming_strings must stay on, but this statement sets it %s: write the strings in the standard form, where a backslash is an ordinary character and E'...' holds escapes, and remove the statement"
	const encoding = "seed.sql:2: client_encoding must stay UTF8, but this statement sets it %s: convert the file to UTF-8 and remove the statement"
	const zone = "seed.sql:2: TimeZone must stay UTC, but this statement sets it %s: write the offset in each value, as in '2026-04-01 09:00:00+09', and remove the statement"
	const dates = "seed.sql:2: DateStyle must set no other output format than ISO and no other date order than MDY, but this statement sets it %s: write dates as YYYY-MM-DD and remove the statement"
	const intervals = "seed.sql:2: IntervalStyle must stay postgres, but this statement sets it %s: write intervals in the form of the postgres style, such as '1 day 02:00:00', and remove the statement"
	const arrays = `seed.sql:2: array_nulls must stay on, but this statement sets it %s: write an element that is the text NULL in double quotes, as in '{a,"NULL"}', and remove the statement`
	const abbreviations = "seed.sql:2: timezone_abbreviations must stay Default, but this statement sets it %s: write the offset in each value instead of an abbreviation of a time zone, as in '2026-01-01 00:00:00+10', and remove the statement"
	const money = "seed.sql:2: lc_monetary must stay C, but this statement sets it %s: write money in the form of the C locale, such as '1234.56', and remove the statement"
	const moneyName = "seed.sql:2: lc_monetary must stay C, but this statement sets it %s: write the name in quotes, as 'C', or remove the statement"
	const posixName = "seed.sql:2: lc_monetary must stay C, but this statement sets it %s: write the name in quotes, as 'POSIX', or remove the statement"
	const setName = "seed.sql:2: timezone_abbreviations must stay Default, but this statement sets it %s: write the name in quotes, as 'Default', or remove the statement"
	const list = "seed.sql:2: search_path must name no schema before pg_catalog, but this statement sets it %s, which is not a list of names that PostgreSQL reads, " +
		"so PostgreSQL refuses the statement: write the schemas as names separated by commas, or remove the statement"
	const path = "seed.sql:2: search_path must name no schema before pg_catalog, but this statement sets it %s: remove the statement: " +
		"kortopi reads the names of a SQL file with the search path set to pg_catalog, where PostgreSQL would look for a type or an operator of the file in a schema before pg_catalog first, " +
		"so write a cast to a type of another schema with its schema"
	tests := []struct {
		stmt string
		want string
		how  string
	}{
		{"SET standard_conforming_strings = off;", standard, "to off"},
		{"SET standard_conforming_strings TO 'false';", standard, "to 'false'"},
		{"SET standard_conforming_strings = 0;", standard, "to 0"},
		{"SET standard_conforming_strings = no;", standard, "to no"},
		{"SET standard_conforming_strings = o;", standard, "to o"},
		{"SET standard_conforming_strings = onx;", standard, "to onx"},
		{"SET standard_conforming_strings = '';", standard, "to ''"},
		{"SET standard_conforming_strings = 2;", standard, "to 2"},
		{"SET standard_conforming_strings = 1.0;", standard, "to 1.0"},
		{"SET SESSION standard_conforming_strings = off;", standard, "to off"},
		{"SET standard_conforming_strings TO DEFAULT;", standard, "to DEFAULT"},
		{"SET standard_conforming_strings FROM CURRENT;", standard, "FROM CURRENT"},
		{"SET standard_conforming_strings = on, off;", standard, "to on, off"},
		{"SELECT pg_catalog.set_config('standard_conforming_strings', 'off', false);", standard, "to 'off'"},
		{"SELECT pg_catalog.set_config('Standard_Conforming_Strings', 'off', true);", standard, "to 'off'"},
		{"SET client_encoding = 'LATIN1';", encoding, "to 'LATIN1'"},
		{"SET client_encoding TO sql_ascii;", encoding, "to sql_ascii"},
		{"SET client_encoding = 'UTF16';", encoding, "to 'UTF16'"},
		{"SET client_encoding = 6;", encoding, "to 6"},
		{"SET client_encoding TO DEFAULT;", encoding, "to DEFAULT"},
		{"SET NAMES 'LATIN1';", encoding, "to 'LATIN1'"},
		{"SET NAMES;", encoding, "to DEFAULT"},
		{"SELECT pg_catalog.set_config('client_encoding', 'LATIN1', false);", encoding, "to 'LATIN1'"},
		{"SELECT pg_catalog.set_config('client_encoding', NULL, false);", encoding, "to NULL, which PostgreSQL takes as DEFAULT, the value of the session"},
		{"SELECT pg_catalog.set_config('client_encoding', 'UT' || 'F8', false);", encoding, "to an expression"},
		{"SET TIME ZONE 'Asia/Tokyo';", zone, "to 'Asia/Tokyo'"},
		{"SET TIME ZONE 9;", zone, "to 9"},
		{"SET TIME ZONE -0.5;", zone, "to -0.5"},
		{"SET TIME ZONE LOCAL;", zone, "to DEFAULT"},
		{"SET TIME ZONE DEFAULT;", zone, "to DEFAULT"},
		{"SET TIME ZONE INTERVAL '+00:00' HOUR TO MINUTE;", zone, "to an expression"},
		{"SET timezone = 'GMT';", zone, "to 'GMT'"},
		{"SET LOCAL TimeZone TO 'UTC+1';", zone, "to 'UTC+1'"},
		{"SET SESSION timezone = 'utc ';", zone, "to 'utc '"},
		{"SELECT pg_catalog.set_config('timezone', 'America/New_York', false);", zone, "to 'America/New_York'"},
		// The values of DateStyle are the cases of TestParseInsertsDateStyle.
		{"SET DateStyle TO DEFAULT;", dates, "to DEFAULT"},
		{"SET LOCAL DateStyle = DEFAULT;", dates, "to DEFAULT"},
		{"SET DateStyle FROM CURRENT;", dates, "FROM CURRENT"},
		{"SELECT pg_catalog.set_config('DateStyle', NULL, false);", dates, "to NULL, which PostgreSQL takes as DEFAULT, the value of the session"},
		{"SELECT pg_catalog.set_config('DateStyle', 'IS' || 'O', false);", dates, "to an expression"},
		{"SET IntervalStyle = sql_standard;", intervals, "to sql_standard"},
		{"SET intervalstyle TO 'iso_8601';", intervals, "to 'iso_8601'"},
		{"SET SESSION IntervalStyle = postgres_verbose;", intervals, "to postgres_verbose"},
		{"SET IntervalStyle FROM CURRENT;", intervals, "FROM CURRENT"},
		{"SELECT pg_catalog.set_config('intervalstyle', 'sql_standard', true);", intervals, "to 'sql_standard'"},
		{"SET array_nulls = off;", arrays, "to off"},
		{"SET LOCAL array_nulls TO false;", arrays, "to false"},
		{"SET SESSION array_nulls = 0;", arrays, "to 0"},
		{"SET array_nulls TO DEFAULT;", arrays, "to DEFAULT"},
		{"SET array_nulls FROM CURRENT;", arrays, "FROM CURRENT"},
		{"SELECT pg_catalog.set_config('array_nulls', 'off', false);", arrays, "to 'off'"},
		{"SELECT pg_catalog.set_config('array_nulls', NULL, false);", arrays, "to NULL, which PostgreSQL takes as DEFAULT, the value of the session"},
		{"SET timezone_abbreviations = 'Australia';", abbreviations, "to 'Australia'"},
		{"SET LOCAL timezone_abbreviations TO India;", abbreviations, "to India without quotes, which PostgreSQL folds to india"},
		{"SET timezone_abbreviations = 'default';", setName, "to 'default', which PostgreSQL refuses, as it takes the name as written"},
		{"SELECT pg_catalog.set_config('timezone_abbreviations', 'DEFAULT', false);", setName, "to 'DEFAULT', which PostgreSQL refuses, as it takes the name as written"},
		{"SET timezone_abbreviations = Default;", setName, "to DEFAULT, which without quotes is the keyword for the value of the session, not the name Default"},
		{"SET timezone_abbreviations TO DEFAULT;", setName, "to DEFAULT, which without quotes is the keyword for the value of the session, not the name Default"},
		{"SET timezone_abbreviations FROM CURRENT;", abbreviations, "FROM CURRENT"},
		{"SELECT pg_catalog.set_config('timezone_abbreviations', 'Australia', true);", abbreviations, "to 'Australia'"},
		{"SET lc_monetary = 'de_DE.utf8';", money, "to 'de_DE.utf8'"},
		{"SET lc_monetary TO C;", moneyName, "to C without quotes, which PostgreSQL folds to c and refuses"},
		{"SET lc_monetary = POSIX;", posixName, "to POSIX without quotes, which PostgreSQL folds to posix and refuses"},
		{"SET lc_monetary = c;", moneyName, "to c, which PostgreSQL refuses, as it takes the name as written"},
		{"SET lc_monetary = 'c';", moneyName, "to 'c', which PostgreSQL refuses, as it takes the name as written"},
		{`SET lc_monetary = "c";`, moneyName, `to "c", which PostgreSQL refuses, as it takes the name as written`},
		{"SET lc_monetary TO de_DE;", money, "to de_DE without quotes, which PostgreSQL folds to de_de"},
		{"SET SESSION lc_monetary = '';", money, "to ''"},
		{"SELECT pg_catalog.set_config('lc_monetary', 'en_US.utf8', false);", money, "to 'en_US.utf8'"},
		{"SET search_path = public, pg_catalog;", path, "to public, pg_catalog"},
		{`SET LOCAL search_path TO "$user", "PG_CATALOG", pg_catalog;`, path, `to "$user", "PG_CATALOG", pg_catalog`},
		{"SELECT pg_catalog.set_config('search_path', 'public, pg_catalog', false);", path, "to 'public, pg_catalog'"},
		{`SELECT pg_catalog.set_config('search_path', '"Public",PG_Catalog', false);`, path, `to '"Public",PG_Catalog'`},
		{"SELECT pg_catalog.set_config('search_path', 'a,', false);", list, "to 'a,'"},
		{"SELECT pg_catalog.set_config('search_path', 'a b', false);", list, "to 'a b'"},
		{`SELECT pg_catalog.set_config('search_path', '"a', false);`, list, `to '"a'`},
		{`SELECT pg_catalog.set_config('search_path', 'a,,pg_catalog', false);`, list, `to 'a,,pg_catalog'`},
		{"SELECT pg_catalog.set_config('search_path', 'a' || 'b', false);", path, "to an expression"},
	}
	for _, tt := range tests {
		// The statement comes after an INSERT, so the error names line 2.
		_, err := parseRun(t, "INSERT INTO s.t (a) VALUES (1);\n"+tt.stmt+"\nINSERT INTO s.t (a) VALUES (2);\n")
		want := fmt.Sprintf(tt.want, tt.how)
		if err == nil || err.Error() != want {
			t.Errorf("%s: got the error\n%v\nwant\n%s", tt.stmt, err, want)
		}
	}
}

// The reasons for which the reader refuses a value of DateStyle, after the
// value in the error.
const (
	dateStyleDefault  = ", where DEFAULT stands for the value of the session, which the file does not show"
	dateStyleNoList   = ", which is not a list that PostgreSQL reads, so PostgreSQL refuses the statement"
	dateStyleUnknown  = ", which holds a part that PostgreSQL does not know, so PostgreSQL refuses the statement"
	dateStyleFormats  = ", which sets two output formats, so PostgreSQL refuses the statement"
	dateStyleOrders   = ", which sets two date orders, so PostgreSQL refuses the statement"
	dateStyleRefused  = "so PostgreSQL refuses the statement"
	dateStyleTodo     = "write dates as YYYY-MM-DD and remove the statement"
	dateStyleRefTodo  = "write the value as 'ISO, MDY', or remove the statement"
	dateStyleErrorFmt = "seed.sql:2: DateStyle must set no other output format than ISO and no other date order than MDY, but this statement sets it to %s: %s"
)

// dateStyleCases are values of DateStyle, as SET writes them, with the
// reason for which the reader refuses each, or "" when it accepts it. list
// marks a value that is not one string, which set_config could not take.
// TestDateStyleAsTheServerReadsIt runs each of them on every server.
var dateStyleCases = []struct {
	value string
	list  bool
	why   string
}{
	// An output format ISO, or none.
	{value: "'ISO'"},
	{value: "'iso'"},
	{value: "ISO", list: true},
	{value: `"ISO"`, list: true},
	{value: `'"Iso"'`},
	// A date order MDY, in each of its spellings, or none.
	{value: "'MDY'"},
	{value: "mdy", list: true},
	{value: "'US'"},
	{value: "'NonEuropean'"},
	{value: "'noneuro'"},
	// Both.
	{value: "'ISO, MDY'"},
	{value: "ISO, MDY", list: true},
	{value: "'MDY,ISO'"},
	{value: "mdy, 'ISO'", list: true},
	{value: "'ISO, US'"},
	{value: "'US, NonEuropean, MDY'"},
	{value: "'ISO, ISO'"},
	{value: `"ISO, MDY"`, list: true},
	{value: `'"ISO", "MDY"'`},
	{value: `E' ISO ,\tMDY\n'`},
	{value: `E'\fISO\r'`},
	// PostgreSQL 15 and 16 refuse a vertical tab, which 17 and 18 read as
	// white space.
	{value: `E'\vISO'`},
	{value: `E'\vMDY'`},
	// Nothing at all.
	{value: "''"},
	{value: "'   '"},
	// Values that PostgreSQL refuses, but that the rule of ADR-0058 accepted.
	{value: "'İSO'"},
	{value: "'ISO '"},
	{value: "'ISO,　MDY'"},
	// Another date order.
	{value: "'DMY'", why: ", which sets the date order DMY"},
	{value: "'ISO, DMY'", why: ", which sets the date order DMY"},
	{value: "ISO, DMY", list: true, why: ", which sets the date order DMY"},
	{value: "'European'", why: ", which sets the date order DMY"},
	{value: "'Euro'", why: ", which sets the date order DMY"},
	{value: "'YMD'", why: ", which sets the date order YMD"},
	{value: "'ISO, YMD'", why: ", which sets the date order YMD"},
	{value: `E'\vDMY'`, why: ", which sets the date order DMY"},
	// Another output format, which changes a date that the file casts to
	// text.
	{value: "'SQL'", why: ", which sets the output format SQL"},
	{value: "'SQL, MDY'", why: ", which sets the output format SQL"},
	{value: "'Postgres'", why: ", which sets the output format Postgres"},
	{value: "'PostgreSQL, US'", why: ", which sets the output format Postgres"},
	{value: "'postgres_verbose'", why: ", which sets the output format Postgres"},
	{value: "'German, MDY'", why: ", which sets the output format German"},
	{value: "'MDY, German'", why: ", which sets the output format German"},
	// Both. German sets the date order DMY when no part sets one.
	{value: "'German'", why: ", which sets the output format German and the date order DMY"},
	{value: "'Postgres, DMY'", why: ", which sets the output format Postgres and the date order DMY"},
	{value: "'SQL, DMY'", why: ", which sets the output format SQL and the date order DMY"},
	// DEFAULT, as the value or as a part.
	{value: "'DEFAULT'", why: dateStyleDefault},
	{value: "'default'", why: dateStyleDefault},
	{value: `'"DEFAULT"'`, why: dateStyleDefault},
	{value: "'ISO, DEFAULT'", why: dateStyleDefault},
	{value: "'DEFAULT, MDY'", why: dateStyleDefault},
	{value: "'ISO, MDY, DEFAULT'", why: dateStyleDefault},
	{value: "'German, DEFAULT'", why: dateStyleDefault},
	{value: "'DEFAULT, German'", why: dateStyleDefault},
	// Values that PostgreSQL refuses.
	{value: "'ISO,'", why: dateStyleNoList},
	{value: "',ISO'", why: dateStyleNoList},
	{value: "'ISO,,MDY'", why: dateStyleNoList},
	{value: "'ISO MDY'", why: dateStyleNoList},
	{value: `'"ISO'`, why: dateStyleNoList},
	{value: `'"ISO"MDY'`, why: dateStyleNoList},
	{value: "'ISO,', 'MDY'", list: true, why: dateStyleNoList},
	{value: "'XYZ'", why: dateStyleUnknown},
	{value: "'ISO, MYD'", why: dateStyleUnknown},
	{value: "'ISO;MDY'", why: dateStyleUnknown},
	{value: `'"ISO, MDY"'`, why: dateStyleUnknown},
	{value: `'""'`, why: dateStyleUnknown},
	{value: "'Post'", why: dateStyleUnknown},
	{value: "'Eur'", why: dateStyleUnknown},
	{value: "'İSO, DMY'", why: dateStyleUnknown},
	{value: "'ISO, SQL, XYZ'", why: dateStyleUnknown},
	{value: "1", list: true, why: dateStyleUnknown},
	{value: "true", list: true, why: dateStyleUnknown},
	{value: "on", list: true, why: dateStyleUnknown},
	{value: "'ISO, SQL'", why: dateStyleFormats},
	{value: "ISO, 'SQL'", list: true, why: dateStyleFormats},
	{value: "'German, ISO'", why: dateStyleFormats},
	{value: "'DMY, MDY'", why: dateStyleOrders},
	{value: "'US, Euro'", why: dateStyleOrders},
	{value: "'ISO, MDY', 'DMY'", list: true, why: dateStyleOrders},
	{value: "'ISO, SQL, DMY, MDY'", why: ", which sets two output formats and two date orders, so PostgreSQL refuses the statement"},
}

// dateStyleStatements returns the statements that give DateStyle the value
// of a case: SET, SET LOCAL, SET SESSION, and set_config, for a value that
// is one string.
func dateStyleStatements(value string, list bool) []string {
	stmts := []string{
		"SET DateStyle = " + value + ";",
		"SET LOCAL datestyle TO " + value + ";",
		"SET SESSION DATESTYLE = " + value + ";",
	}
	if !list {
		stmts = append(stmts,
			"SELECT pg_catalog.set_config('DateStyle', "+value+", false);",
			"SELECT pg_catalog.set_config('datestyle', "+value+", true);")
	}
	return stmts
}

// The reader accepts a SET of DateStyle that sets no other output format
// than ISO and no other date order than MDY, and refuses every other with
// the reason, the same way through SET, SET LOCAL, SET SESSION, and
// set_config (ADR-0066).
func TestParseInsertsDateStyle(t *testing.T) {
	t.Parallel()
	for _, tt := range dateStyleCases {
		for _, stmt := range dateStyleStatements(tt.value, tt.list) {
			_, err := parseRun(t, "INSERT INTO s.t (a) VALUES (1);\n"+stmt+"\nINSERT INTO s.t (a) VALUES (2);\n")
			if tt.why == "" {
				if err != nil {
					t.Errorf("%s: got the error\n%v\nwant none", stmt, err)
				}
				continue
			}
			todo := dateStyleTodo
			if strings.HasSuffix(tt.why, dateStyleRefused) {
				todo = dateStyleRefTodo
			}
			if want := fmt.Sprintf(dateStyleErrorFmt, tt.value+tt.why, todo); err == nil || err.Error() != want {
				t.Errorf("%s: got the error\n%v\nwant\n%s", stmt, err, want)
			}
		}
	}
}

func TestParseInsertsRejectsSettingName(t *testing.T) {
	t.Parallel()
	parseCheckErrors(t, []parseErrorCase{{
		name: "a name that is not a constant",
		src:  "SET a = 1;\nSELECT pg_catalog.set_config('standard_' || 'conforming_strings', 'off', false);\n",
		want: "seed.sql:2: the name of the setting in pg_catalog.set_config(...) is not a string constant: write the name as a constant, so that kortopi can tell that the statement does not change what the values mean",
	}})
}

func TestParseInsertsRecoversPanic(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		panic any
		want  string
	}{
		{
			name:  "a string",
			panic: "out of memory",
			want:  "seed.sql: the SQL reader could not hold the file (panic: out of memory): declare large tables in CSV files, which kortopi loads with COPY without parsing them",
		},
		{
			name:  "an error",
			panic: errors.New("wasm error: unreachable"),
			want:  "seed.sql: the SQL reader could not hold the file (panic: wasm error: unreachable): declare large tables in CSV files, which kortopi loads with COPY without parsing them",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := Parser{parse: func(string) (*pg.ParseResult, error) { panic(tt.panic) }}
			got, err := p.ParseInserts(parseFile, []byte("INSERT INTO s.t (a) VALUES (1);\n"))
			if got != nil {
				t.Errorf("got the statements %+v, want none", got)
			}
			if err == nil || err.Error() != tt.want {
				t.Errorf("got the error\n%v\nwant\n%s", err, tt.want)
			}
		})
	}
}
