---
status: accepted
date: 2026-11-29
---

# ADR-0057: Pin in the plan as SQL every setting that changes how its literals read and that no literal can carry

## Context and Problem Statement

ADR-0029 writes every value of the plan as SQL as a literal in a form that reads the same in any session, and pins with `SET LOCAL` three settings that no literal can carry: `client_encoding`, `lc_monetary`, and `xmloption`.
It leaves every other setting that changes how a value reads alone, "because the literals below do not depend on it".
ADR-0037 then pins two more settings for the reading of a plan and an apply, `array_nulls` and `timezone_abbreviations`, and leaves the script as it was.

The literals do depend on `array_nulls`.
A plan prints an array with a NULL element as `{a,NULL}`, and with `array_nulls` off, PostgreSQL reads the unquoted `NULL` as the text `NULL`.
Run in a session whose role or database sets `array_nulls` off, as an application written for an old version of PostgreSQL may need, the script writes `{a,"NULL"}` into a `text[]` column where the plan showed a NULL element, without an error, and fails on an `integer[]` column (issue 54).
No form of a literal avoids this: in that setting, the text of an array has no way to write a NULL element, also inside a composite type or a domain over an array.

Which settings of a session can change what a literal of the script means, and which of them does the script pin?

## Decision Drivers

- A value of the script means what it meant to the plan, whatever the settings of the session that runs it (ADR-0029).
- The script changes as little as it can of how the rest of a migration in the same transaction reads its own SQL (ADR-0029), so it pins a setting only when a literal cannot do without it.
- The script and an apply write the same rows (ADR-0029), while the writes of an apply run with the settings of the session (ADR-0037).

## Considered Options

- Pin `array_nulls` and `timezone_abbreviations` too, as a plan reads them
- Pin `array_nulls` alone
- Write an array with a NULL element in a form that does not depend on `array_nulls`
- Pin every setting that a plan pins

## Decision Outcome

Chosen option: "Pin `array_nulls` and `timezone_abbreviations` too, as a plan reads them", because each of the two can make a literal of the script mean another value than the plan read, no form of a literal avoids either, and every other setting of PostgreSQL that changes how a value reads leaves the literals of the script as they are.

What each setting does to a literal of the script, as PostgreSQL 15 to 18 read it:

| Setting | What it does to a literal of the script | In the script |
|---|---|---|
| `client_encoding` | It decides how text that is not ASCII reads. | Pinned to `UTF8` (ADR-0029). |
| `lc_monetary` | It decides how `money` reads: under `de_DE.utf8`, the text `'$1,234.56'` that a plan prints fails, and `'1234.56'` reads as 123456.00, without an error. | Pinned to `C` (ADR-0029). |
| `xmloption` | It decides whether an `xml` fragment reads as content or fails as a document. | Pinned to `content` (ADR-0029). |
| `array_nulls` | Off, `'{a,NULL}'` reads as an array of `a` and the text `NULL`, also inside a composite type or a domain, and fails in an `integer[]`. | Pinned to `on`, by this record. |
| `timezone_abbreviations` | PostgreSQL looks a word of a date or a time up among the abbreviations of the set before its own words. The sets that PostgreSQL ships, `Default`, `Australia`, and `India`, name none of the words that a plan prints, but a set that the server holds in its directory of sets can name `BC` or `infinity`. Under a set that names `BC`, `'0044-03-15 BC'` reads as a date of the year 44 of the Christian era, without an error. On PostgreSQL 18, the abbreviations of the zone that `TimeZone` names come before the set, as in the row below. | Pinned to `Default`, by this record. |
| `DateStyle` | No change: a date prints as `YYYY-MM-DD`, which every style reads the same. | Left alone (ADR-0029). |
| `IntervalStyle` | No change: an interval has a sign on every field that needs one, which `sql_standard` reads the same. | Left alone (ADR-0029). |
| `TimeZone` | No change: a `timestamptz` and a `timetz` carry their offset. On PostgreSQL 18, `TimeZone` also decides how an abbreviation reads: an abbreviation of the zone that it names comes before those of `timezone_abbreviations`, so under `Asia/Shanghai`, `'2026-01-01 00:00:00 CST'` reads as China Standard Time, 16:00 UTC of the day before, where it reads as the Central Standard Time of America, 06:00 UTC, under `UTC` and on PostgreSQL 15 to 17. A literal that a plan prints holds no abbreviation; a value of `on_insert` can (below). | Left alone (ADR-0029). |
| `standard_conforming_strings` | No change: a literal is a standard string without a backslash, or an escape string. | Left alone (ADR-0029). |
| `backslash_quote` | No change: a literal writes `'` as `''`, never as `\'`. | Left alone. |
| `escape_string_warning` | No change: it only warns, and only of a backslash in a standard string, which a literal never holds. | Left alone. |
| `bytea_output`, `extra_float_digits`, `quote_all_identifiers` | No change: they decide how values and names print, not how they read. | Left alone (ADR-0029). |
| `lc_numeric`, `lc_time` | No change: they decide what `to_char` and `to_number` do. Under `de_DE.utf8`, `'1234.5'` reads as a number and `'2026-03-15'` as a date, as under `C`. | Left alone. |
| `xmlbinary` | No change: it decides how the functions of `xml` write a `bytea`. | Left alone. |
| `default_text_search_config` | No change: the input of `tsvector` and `tsquery` uses no configuration; only functions such as `to_tsvector` do. | Left alone. |
| `transform_null_equals` | No change: it turns `= NULL` written in a statement into `IS NULL`, and the script compares only keys, which are never NULL, with `OPERATOR("pg_catalog".=)`. | Left alone. |
| `search_path` | It decides how a value of a type that names an object of the database reads: `regclass`, `regtype`, `regproc`, `regprocedure`, `regoper`, `regoperator`, `regconfig`, `regdictionary`, and `regcollation`, also inside an array, a domain, or a composite type. A plan reads with the search path set to `pg_catalog`, so it prints an object of `pg_catalog` without its schema, and a session whose path names a schema before `pg_catalog` reads such a name as an object of that schema. Every other name of the script has its schema, and every other literal takes the type of the column that receives it. | Left alone (ADR-0029), a limit (below). |

The settings of the session that decide which rows a statement sees, or what triggers and foreign keys do, such as `row_security` and `session_replication_role`, change no literal: the statements of the script run with them, as ADR-0029 and ADR-0037 say.
A setting of an extension can change how a type of the extension reads; this record covers the settings of PostgreSQL itself.

The rules are as follows.

- After the three statements of ADR-0029, the script pins two more until the end of its transaction, with the values that a plan reads in: `SET LOCAL array_nulls = on;` and `SET LOCAL timezone_abbreviations = 'Default';`.
- The comment before them stays as it is: the settings make the values mean what they meant to the plan, but those of `on_insert` when the script holds them (ADR-0035). A value of `on_insert` now reads an array as an apply reads it, and still reads in the `TimeZone` and the `DateStyle` of the session. It reads an abbreviation with the set `Default`, as an apply does, on PostgreSQL 15 to 17; on PostgreSQL 18, an abbreviation of the zone of the session's `TimeZone` comes first, so with `on_insert = { at = "2026-01-01 00:00:00 CST" }` under `TimeZone` `Asia/Shanghai`, the script stores `2025-12-31 16:00:00` UTC, where an apply, which reads in `UTC`, stores `2026-01-01 06:00:00` UTC. The script writes a value of `on_insert` as the text of the settings, so that `now` is the time of the transaction that runs it (ADR-0035), and does not pin `TimeZone`, which the triggers of the script would see. Write such a value with its offset.

The script does not pin `search_path` either, for the same reason: the defaults and triggers that its statements fire run in the path of the session, as the writes of an apply do (ADR-0037). So a value of a type that names an object, such as `regtype` or `regclass`, can read as an object of another schema. Under `PGOPTIONS='-c search_path=s,pg_catalog'`, with `s.text`, `s.pg_class`, `s.english`, and `s.now()` in schema `s` and the declared values `text`, `pg_class`, `english`, and `now` in columns of `regtype`, `regclass`, `regconfig`, and `regproc`, the script stores `s.text`, `s.pg_class`, `s.english`, and `s.now`, an apply with the same options stores the objects of `pg_catalog`, and the next plan shows the difference. Writing these values with their schemas would mean taking apart the text of arrays, domains, composite types, and the argument types of `regprocedure` and `regoperator`, by rules of kortopi's own (ADR-0009), so the script writes them as a plan prints them, and the reference says to run a script that holds such values in a search path that names no schema before `pg_catalog`.

An apply has no such gap. Its writes take the declared rows from temporary tables in the types of the columns, read in the pinned settings, and hold no literal (ADR-0037), so `array_nulls` and `timezone_abbreviations` of the session change nothing that it writes. `TestSettingsThatChangeHowValuesRead` shows it for both, and an apply with `PGOPTIONS='-c array_nulls=off'` writes the NULL element of `{a,NULL}`. Its values of `on_insert` read in the pinned settings too (ADR-0037).

This refines ADR-0029, whose script pins three settings and leaves every other setting that changes how a value reads alone. It also refines the remark of ADR-0037 that the script and the writes of an apply differ in `lc_monetary` and `xmloption`: they differ in `array_nulls` and `timezone_abbreviations` too, so a trigger that the script fires sees `on` and `Default`, and a trigger that an apply fires sees the values of the session.

### Consequences

- Good, because the script writes the rows that the plan shows also in a session with `array_nulls` off, or with a set of abbreviations that names a word of a printed date.
- Good, because each pinned setting is one that a literal cannot do without, so the rule of ADR-0029 holds as it was meant: the script pins what no literal can carry, and nothing else.
- Good, because a value of `on_insert` in the script now reads an array as an apply reads it, and an abbreviation too on PostgreSQL 15 to 17.
- Bad, because the two settings hold until the end of the transaction, so the SQL that a migration runs after the script in the same transaction reads its arrays with `array_nulls` on and its abbreviations with the set `Default`, after those of the zone of `TimeZone` on PostgreSQL 18. A migration that relies on other values sets them again after the script.
- Bad, because a trigger that the script fires sees `array_nulls` on and the set `Default`, where the same trigger under an apply sees the values of the session.
- Bad, because no set that PostgreSQL ships shows the case of `timezone_abbreviations`: the tests install a set of their own on their servers to show it.
- Bad, because a value of a type that names an object, such as `regtype` or `regclass`, reads in the search path of the session that runs the script, so a path that names a schema before `pg_catalog`, with an object of the same name as one of `pg_catalog`, makes the script write another object than an apply.
- Bad, because on PostgreSQL 18 a value of `on_insert` written with an abbreviation of a time zone reads by the `TimeZone` of the session that runs the script, which the script does not pin, where an apply reads it in `UTC`.
- Bad, because the servers of the tests have no locale whose `money` differs from `C`, so they show only that pinning `lc_monetary` does no harm there, as ADR-0029 says. What `lc_monetary`, `lc_numeric`, and `lc_time` do in the table above was read on a throwaway server with the locale `de_DE.utf8` added.

### Confirmation

- The unit test `TestScriptStatements` in `internal/postgres` fixes the five statements of the settings.
- Integration tests against PostgreSQL 15 to 18 in `make check-all`, in `internal/postgres`, run the script and the literals in a session that adds two settings to the other settings of ADR-0029: `array_nulls` off, and `timezone_abbreviations` set to a set that the tests install on the server, which names `BC` as a zone ten hours ahead of UTC.
  - `TestScriptLikeAnApply` compares the rows after the script with the rows after an apply, with a type case that changes a `text[]` to an array with a NULL element and one that changes a date to a date BC. Without `array_nulls` in the script, the script fails on an `integer[]` with `invalid input syntax for type integer: "NULL"`; without `timezone_abbreviations`, it writes `0044-03-15` where the apply writes `0044-03-15 BC`.
  - `TestLiteralsInOtherSessions` reads every literal back as the same value, the date `0044-03-15 BC` and the timestamp `0001-01-01 00:00:00 BC` among them.
  - `TestSettingsThatChangeHowValuesRead` (ADR-0037) shows that an apply writes the same rows whatever the session sets for the two.

## Pros and Cons of the Options

### Pin `array_nulls` and `timezone_abbreviations` too, as a plan reads them

- Good, because the script reads every literal as the plan read it, for every setting of PostgreSQL that changes how a literal reads.
- Bad, because two more settings hold for the rest of the transaction.

### Pin `array_nulls` alone

- Good, because it fixes the case that the settings of a role or a database can make, and leaves the abbreviations of the transaction alone.
- Bad, because a set of abbreviations that the server holds turns a date BC into a date of the Christian era without an error, which the script promises not to do.

### Write an array with a NULL element in a form that does not depend on `array_nulls`

- Good, because the script would pin no more settings.
- Bad, because no literal can: with `array_nulls` off, the text of an array has no way to write a NULL element. An `ARRAY[...]` constructor is not a literal: it needs the type of each element, also of an array inside a composite type, which kortopi would have to take apart by rules of its own (ADR-0009).
- Bad, because no form of a date BC does without the word `BC`, so `timezone_abbreviations` would still need a pin.

### Pin every setting that a plan pins

- Good, because the script would read everything as the plan did.
- Bad, because ADR-0029 rejected it: `TimeZone`, `DateStyle`, `standard_conforming_strings`, and `search_path` would change how the rest of a migration reads its own SQL, for literals that do not need them.

## More Information

- [`array_nulls`](https://www.postgresql.org/docs/current/runtime-config-compatible.html#GUC-ARRAY-NULLS), and the [input of arrays](https://www.postgresql.org/docs/current/arrays.html#ARRAYS-IO)
- [`timezone_abbreviations`](https://www.postgresql.org/docs/current/runtime-config-client.html#GUC-TIMEZONE-ABBREVIATIONS), and [the configuration files of the abbreviations](https://www.postgresql.org/docs/current/datetime-config-files.html)
- [The interpretation of date and time input](https://www.postgresql.org/docs/current/datetime-input-rules.html), which looks a word up among the abbreviations before the words of PostgreSQL
- The reference for users: [docs/reference/plan.md](../reference/plan.md#values-in-the-script)
