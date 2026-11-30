---
status: accepted
date: 2026-11-29
---

# ADR-0058: Refuse a SET of a SQL declaration that changes what its values mean, unless it sets the value that kortopi reads in

## Context and Problem Statement

A SQL declaration may hold `SET` statements, as a dump does, and kortopi runs none of them: it reads every value of the file in the settings that a plan pins (ADR-0015, ADR-0022, ADR-0023).
ADR-0022 lists five settings that change what a value of the file means, and makes a statement that sets one of them to another value than a plan pins an error: `standard_conforming_strings`, `client_encoding`, `TimeZone`, `DateStyle`, and `IntervalStyle`.
Every other `SET` is skipped without a word.

The list is short of settings that change what a value means just as much.
ADR-0037 pins `array_nulls` and `timezone_abbreviations` for reading, and ADR-0023 pins `lc_monetary`, but the reader skips a `SET` of each (issue 55).
A file that sets `array_nulls` off and holds `'{a,NULL}'` means an array of `a` and the text `NULL` to `psql`, and kortopi plans a NULL element.
A file that sets `timezone_abbreviations` to `Australia` and holds `'2026-01-01 00:00:00 EST'` means a time ten hours ahead of UTC, and kortopi plans one five hours behind.
A file that sets `lc_monetary` to `de_DE.utf8` and holds `'1.234'` means 1234.00, and kortopi plans 1.23.
ADR-0023 pins `xmloption` too, and a file that sets it to `document` and holds a fragment fails in `psql`, where kortopi plans the fragment. That is another kind of difference: `psql` refuses a value that kortopi reads, and no value reads as another.

`search_path` is a case of its own.
kortopi reads the names of a file with the search path set to `pg_catalog` alone, so a table needs its schema, and a cast to a type outside `pg_catalog` needs one too, or the plan fails with an error (ADR-0023).
PostgreSQL looks for a type and an operator in `pg_catalog` before the schemas of the path, unless the path names `pg_catalog` after another schema.
A file that sets the path to `s, pg_catalog`, where schema `s` has a domain `float8` over `numeric(10,0)`, means 2 by `'1.5'::float8` to `psql`, and kortopi plans 1.5.

How does the reader treat each `SET`, `SET LOCAL`, `SET SESSION`, `RESET`, and `SELECT pg_catalog.set_config(...)`, and which settings does it honor, refuse, or skip?

## Decision Drivers

- A declaration has one meaning, and the plan shows it (ADR-0022): no statement that changes what a value of the file means is skipped without a word.
- The output of `pg_dump` with `--data-only` and `--column-inserts` reads as it is (ADR-0015).
- An error names the file, the line, the setting and its value, and what to do, before kortopi connects.
- The rule is simple to keep true, also for a setting that a later record pins.

## Considered Options

- Refuse a `SET` of every setting that changes what a value means, unless it sets the value that kortopi reads in
- Honor such a `SET`: read the values after it in the settings that it gives
- Skip such a `SET` with a warning
- Keep the five settings of ADR-0022

## Decision Outcome

Chosen option: "Refuse a `SET` of every setting that changes what a value means, unless it sets the value that kortopi reads in", because the reader already decides the five settings of ADR-0022 this way before it connects, the same check covers the others, and a file that passes then means to `psql` what the plan shows.

The rules are as follows.

Which settings change what a value of the file means:

- Every setting that a plan pins for reading the values (ADR-0023, ADR-0037), but `extra_float_digits` and `bytea_output`, which change how a value prints and not how it reads, `row_security`, which changes which rows a query sees, and `xmloption`, which can only make PostgreSQL refuse a value, as below.
- A statement that sets one of them is accepted when it sets the value that kortopi reads in:

  | Setting | Accepted values |
  |---|---|
  | `standard_conforming_strings` | `on`, and the other spellings of true (ADR-0022) |
  | `client_encoding`, also through `SET NAMES` | `UTF8`, `UTF-8`, `utf_8`, `unicode`, in any case (ADR-0022) |
  | `TimeZone`, also through `SET TIME ZONE` | `UTC` or `Etc/UTC` in any case, or an offset of `0` (ADR-0022) |
  | `DateStyle` | `ISO`, alone or with `MDY`, in any order and case (ADR-0022) |
  | `IntervalStyle` | `postgres`, in any case (ADR-0022) |
  | `array_nulls` | `on`, and the other spellings of true |
  | `timezone_abbreviations` | `Default`, as written: PostgreSQL finds the file of a set by its name as written |
  | `lc_monetary` | `C` or `POSIX`, as written: the parser folds an unquoted `C` to `c`, which names no locale |
  | `search_path`, also through `SET SCHEMA` | a path that names no schema before `pg_catalog`, `DEFAULT`, and `FROM CURRENT` |

- A path that names no schema before `pg_catalog` finds a type and an operator of the file where kortopi finds them, or finds a type that kortopi does not find, which fails the plan. `SET` writes each schema of the path as a value of its own, and `set_config` writes them in one string, which the reader splits as PostgreSQL does: names separated by commas, a name in double quotes exact, and any other name in lower case. A string that PostgreSQL refuses, or a value that is not a constant, is an error.
- `TO DEFAULT` and `FROM CURRENT` give a setting the value of the session, which the file does not show, and so does `set_config` with the value NULL, so they are errors for every setting of the table but `search_path`. For `search_path`, they name no schema: the path of the session is the one that kortopi replaces with `pg_catalog`, whether the file holds the statement or not.
- The rule holds for `SET`, `SET LOCAL`, `SET SESSION`, and `SELECT pg_catalog.set_config(...)` alike. `SET LOCAL` and `set_config` with `true` act only inside a transaction block, so whether `psql` runs them depends on how it runs the file; the reader refuses them either way.
- The error is the error of ADR-0022: `<file>:<line>: <setting> must stay <value>, but this statement sets it to <value>: <what to do>`. For `search_path`, it says `search_path must name no schema before pg_catalog`, and says to remove the statement and to write a cast to a type of another schema with its schema.
- Where PostgreSQL itself would read the statement otherwise than its text suggests, the error says what PostgreSQL does with it:
  - A word without quotes, which the parser folds to lower case, in a value of `timezone_abbreviations` or `lc_monetary`: `to C without quotes, which PostgreSQL folds to c and refuses`, and to write the name in quotes, as `'C'`. A name in another case, quoted or not: `to 'default', which PostgreSQL refuses, as it takes the name as written`.
  - `Default` without quotes, in any case, is the keyword `DEFAULT`: `to DEFAULT, which without quotes is the keyword for the value of the session, not the name Default`, and to write `'Default'` in quotes.
  - `set_config` with NULL: `to NULL, which PostgreSQL takes as DEFAULT, the value of the session`.
  - A string of `set_config` that is not a list that PostgreSQL reads: `to 'a,', which is not a list of names that PostgreSQL reads, so PostgreSQL refuses the statement`, and to write the schemas as names separated by commas.

What the reader skips:

- A setting that can only make PostgreSQL refuse a value that kortopi reads, or warn about it, and never read a value as another: `xmloption`, `backslash_quote`, and `escape_string_warning`. Under `document`, PostgreSQL refuses an `xml` value that is a fragment; under `content`, which kortopi reads in, it accepts a whole document as well, with a `DOCTYPE` too, and in both it stores the text as written, as PostgreSQL 15 to 18 show for documents with a `DOCTYPE`, a declaration, a comment before the `DOCTYPE`, and white space around them. `backslash_quote` off refuses `\'` in a string, and `escape_string_warning` only warns. A file with such a statement means to `psql` what the plan shows, or fails there.
- Every other setting, because none changes what a value of the file means: the settings that `pg_dump` writes at the head of a dump (`statement_timeout`, `lock_timeout`, `idle_in_transaction_session_timeout`, `transaction_timeout`, `check_function_bodies`, `client_min_messages`, and `row_security`, and in a dump of the schema too `default_tablespace` and `default_table_access_method`); the settings that decide how a value prints (`bytea_output`, `extra_float_digits`, `quote_all_identifiers`); the settings that only functions read, which a value of a declaration cannot call (`lc_numeric`, `lc_time`, `default_text_search_config`, `xmlbinary`); `transform_null_equals`, which changes only a comparison with `= NULL`; and the settings of the session and the transaction, such as `session_replication_role`, `SET ROLE`, `SET SESSION AUTHORIZATION`, and `SET TRANSACTION`.
- `SET CONSTRAINTS` and `SELECT pg_catalog.setval(...)`, as before (ADR-0022).

What stays an error:

- `RESET`, as every statement that ADR-0022 does not skip: `RESET is not accepted: a SQL declaration holds only INSERT ... VALUES statements`.
- A `set_config` whose name is not a string constant (ADR-0022).

What the reader refuses although the file would mean the same:

- The reader decides on the statement alone and does not look into the values of the file, which keeps the rule simple and decides everything before kortopi connects. So it refuses some statements under which the file means the same as without them:
  - `TO DEFAULT`, `FROM CURRENT`, and `set_config` with NULL, of every setting of the table but `search_path`, when the value of the session is the one that kortopi reads in. ADR-0022 refuses `TO DEFAULT` of its five settings already.
  - `lc_monetary` set to a locale that reads `money` as `C` does, such as `en_US.utf8`.
  - A path that names a schema before `pg_catalog`, such as `pg_temp`, `"$user"`, or `public`, in a file that holds no name that the path could find: no cast without a schema, and no sign, which PostgreSQL reads as an operator.
- Such a file means the same without the statement, so its author removes the statement.

This refines ADR-0022, whose list of settings had five, and which skipped a `SET` of `search_path` whatever its path.

### Consequences

- Good, because no statement of a file that changes what its values mean is skipped without a word: the plan shows what the file means to `psql`, or stops before it connects with the file, the line, the setting, and what to do.
- Good, because the head of a dump of `pg_dump` 15 to 18 sets only accepted values, so a dump reads as before.
- Good, because a setting that a later record pins for reading belongs on the list by the same rule.
- Bad, because a file that a plan read before can now fail: one that sets `array_nulls` off, another set of abbreviations, `lc_monetary` to another locale, or a path with a schema before `pg_catalog`. Its author removes the statement and writes the values in a form that needs no setting. The path costs hand-written files that set one: old versions of `pg_dump` wrote `SET search_path = public, pg_catalog;`, but such a dump also writes `INSERT INTO t` without a schema, which kortopi refused already, so its first error only moves from the insert to the `SET`.
- Bad, because the reader refuses some statements under which the file would mean the same, as listed above, since it does not look into the values.
- Bad, because an extension can define a setting that changes how a type of the extension reads, and the reader skips it: the list covers the settings of PostgreSQL itself.

### Confirmation

- Unit tests in `internal/postgres`: `TestParseInsertsSkipsSettings` holds the accepted spellings of every setting of the table, the paths that name no schema before `pg_catalog`, and the skipped settings, and `TestParseInsertsRejectsSettings` the whole error of every other value, of `TO DEFAULT` and `FROM CURRENT`, of `SET LOCAL` and `SET SESSION`, and of `set_config`, with the strings of a path that PostgreSQL refuses.
- `TestRunPlanSettingOfTheValuesInASQLFile` in `cmd/kortopi` runs `kortopi plan` on the two files of issue 55 and checks the whole error, and that the plan does not connect.
- Integration tests against PostgreSQL 15 to 18 in `make check-all`, in `internal/postgres`: `TestSkippedSettingsKeepTheValues` shows how PostgreSQL treats the statements that the reader skips. It runs a file after each accepted statement in a plain session and shows that it stores the values that a plan loads, also with a type of the same name in a schema of the path, and that a path that names that schema before `pg_catalog` stores another value. It runs no refused statement, so it does not test the refusals, which the unit tests above do. `TestDumpRoundTrip` reads the output of `pg_dump` of each version.

## Pros and Cons of the Options

### Refuse a `SET` of every setting that changes what a value means, unless it sets the value that kortopi reads in

- Good, because it is the rule of ADR-0022, checked by the reader before kortopi connects.
- Good, because a file that passes means to `psql` what the plan shows.
- Bad, because files that set such a setting need an edit.

### Honor such a `SET`: read the values after it in the settings that it gives

- Good, because a file that sets `array_nulls` off would read as `psql` reads it, without an edit.
- Bad, because what `psql` makes of `SET LOCAL` and of `set_config` with `true` depends on whether it runs the file in a transaction block, which the file does not say.
- Bad, because kortopi would have to load the rows of each statement in the settings of the statements before it, and pin its own settings again for every comparison, where the reader now decides everything before kortopi connects.
- Bad, because `search_path` cannot be honored: a plan reads names in `pg_catalog` alone so that no object of a schema of the role can change it (ADR-0023, ADR-0037).

### Skip such a `SET` with a warning

- Good, because no file that a plan read before would fail.
- Bad, because the plan would still show other values than the file means, and an apply would write them, which a line in a log does not prevent.

### Keep the five settings of ADR-0022

- Good, because nothing changes.
- Bad, because a `SET` of `array_nulls`, `timezone_abbreviations`, `lc_monetary`, or `search_path` makes the plan show another value than the file means, without a word (issue 55).

## More Information

- [SET](https://www.postgresql.org/docs/current/sql-set.html), for `SET LOCAL`, `SET SESSION`, `SET SCHEMA`, and `SET XML OPTION`, and [`set_config`](https://www.postgresql.org/docs/current/functions-admin.html#FUNCTIONS-ADMIN-SET)
- [The schema search path](https://www.postgresql.org/docs/current/ddl-schemas.html#DDL-SCHEMAS-PATH), for `pg_catalog` before the schemas of the path
- [`array_nulls`](https://www.postgresql.org/docs/current/runtime-config-compatible.html#GUC-ARRAY-NULLS), [`timezone_abbreviations`](https://www.postgresql.org/docs/current/runtime-config-client.html#GUC-TIMEZONE-ABBREVIATIONS), [`lc_monetary`](https://www.postgresql.org/docs/current/runtime-config-client.html#GUC-LC-MONETARY), and [`xmloption`](https://www.postgresql.org/docs/current/runtime-config-client.html#GUC-XMLOPTION)
- The reference for users: [docs/reference/declaration.md](../reference/declaration.md#what-kortopi-skips)
