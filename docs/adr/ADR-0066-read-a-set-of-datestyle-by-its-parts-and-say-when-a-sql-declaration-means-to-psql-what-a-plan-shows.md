---
status: accepted
date: 2026-12-04
---

# ADR-0066: Read a SET of DateStyle by its output format and its date order, and say when a SQL declaration means to psql what a plan shows

## Context and Problem Statement

ADR-0058 accepts a `SET` of `DateStyle` in a SQL declaration when it sets "`ISO`, alone or with `MDY`, in any order and case", as ADR-0022 did, and refuses every other value.
It gives as the reason for its rule that "a file that passes then means to `psql` what the plan shows".

`DateStyle` has two parts, which PostgreSQL sets separately or together: the output format, `ISO`, `SQL`, `Postgres`, or `German`, and the date order, `MDY`, `DMY`, or `YMD`, which decides how a date such as `01/02/2026` reads.
`SET DateStyle = 'ISO'` sets the output format alone and leaves the date order as the session has it.
So the reader accepted the statement that leaves the date order to the session, and refused `SET DateStyle = 'MDY'`, which sets the date order that kortopi reads in.

A file that writes the date `'01/02/2026'`, planned by kortopi and run with `psql` in a session whose `DateStyle` is `ISO, DMY`, as a database or a role in a country that writes the day first may set it, gives this on PostgreSQL 15 to 18:

| The file | kortopi | `psql` stores |
|---|---|---|
| `SET DateStyle = 'ISO'` | accepted, plans `2026-01-02` | `2026-02-01` |
| no `SET` | accepted, plans `2026-01-02` | `2026-02-01` |
| `SET DateStyle = 'MDY'` | refused | `2026-01-02` |

The statement is not the whole problem.
A file without a `SET` leaves the meaning of `01/02/2026` to the session that runs it, and so it does for a `timestamptz` without an offset, which `psql` reads in the `TimeZone` of its session, and for each value that another setting changes.
kortopi reads a file the same way in a plan and in an apply, in the settings that it pins (ADR-0023, ADR-0037), so nothing that differs from the plan is written through kortopi.
But the sentence of ADR-0058 is stronger than what holds, and the reference does not say that `psql` can read the same file otherwise.

How does the reader read a `SET` of `DateStyle`, and what does a SQL declaration mean to `psql`?

## Decision Drivers

- A declaration has one meaning to kortopi, in every plan and every apply (ADR-0022).
- No file that a plan read before fails.
- A statement that the reader accepts sets nothing that makes the file read otherwise than kortopi reads it; a statement that it refuses gets an error that says why, as PostgreSQL reads the statement.
- The reader decides on the statements before kortopi connects (ADR-0058).
- The records and the reference say no more than the tests show.

## Considered Options

- Read a `SET` of `DateStyle` by its output format and its date order, and say when a declaration means to `psql` what a plan shows
- Refuse every value whose meaning depends on a setting of the session
- Keep the rule of ADR-0058, and say when a declaration means to `psql` what a plan shows

## Decision Outcome

Chosen option: "Read a `SET` of `DateStyle` by its output format and its date order, and say when a declaration means to `psql` what a plan shows", because the reader then refuses a statement for the part that changes what a value means, accepts the statements that set what kortopi reads in, stops no file that a plan read before, and the records and the reference say what holds.

The rules are as follows.

How the reader reads a value of `DateStyle`, as PostgreSQL 15 to 18 read it (`check_datestyle`):

- `SET` joins its values with a comma and a space, and `set_config` gives one string.
  The value is a list of parts separated by commas, which PostgreSQL splits as a list of names: white space around a part is ignored, a part in double quotes is exact, `""` in it is a double quote, and an empty value sets nothing.
- A part, compared in any case of ASCII, is one of these:
  - an output format: `ISO`, `SQL`, a word that starts with `POSTGRES`, such as `postgres_verbose`, or `GERMAN`, which also sets the date order `DMY` when no part sets one;
  - a date order: `YMD`; `DMY` or a word that starts with `EURO`, such as `European`; `MDY`, `US`, or a word that starts with `NONEURO`, such as `NonEuropean`;
  - `DEFAULT`, which takes each of the two that no other part sets from the value that the session started with.
- PostgreSQL refuses a value that is not such a list, as `'ISO,'` or `'ISO MDY'`, a value with a part that it does not know, as `'ISO, MYD'`, and a value with two output formats, as `'ISO, SQL'`, or two date orders, as `'DMY, MDY'`. A part twice is no conflict.
- PostgreSQL 17 and 18 read a vertical tab between the parts as white space, and PostgreSQL 15 and 16 refuse a value that holds one outside double quotes. The reader reads it as 17 and 18 do, so each version reads such a value as the reader does, or refuses it.

What the reader accepts:

- A statement that sets no other output format than `ISO` and no other date order than `MDY`, such as `'ISO'`, `'MDY'`, `'US'`, `'ISO, MDY'`, or `'MDY, ISO'`, in any case.
  A part that the statement does not set stays as the session has it, as without the statement: `psql` reads a file in the settings of its session in either case, and kortopi in its own settings (below).
- The output format counts, as the date order does: a date that the file casts to text, as `'2026-01-02'::date::text`, is the text `01/02/2026` under `SQL, MDY` and `02.01.2026` under `German, MDY`, where kortopi reads `2026-01-02`. So a statement that sets another output format is refused, as before.
- Every value that the rule of ADR-0058 accepted stays accepted, so that no file that a plan read before fails. Some of them PostgreSQL refuses: the rule of ADR-0058 took white space and case as Unicode has them, so it accepted a part with white space beyond ASCII around it, such as a no-break space, and `'İSO'`. `psql` stops on such a statement, or, without `ON_ERROR_STOP`, goes on with `DateStyle` as the session has it, as without the statement.

What the reader refuses, with the error of ADR-0058, whose rule for `DateStyle` is now "must set no other output format than ISO and no other date order than MDY":

- Another date order or another output format, as `'ISO, DMY'`, `'SQL'`, or `'German'`:

  ```text
  kortopi: data/hr/holidays.sql:1: DateStyle must set no other output format than ISO and no other date order than MDY, but this statement sets it to 'ISO, DMY', which sets the date order DMY: write dates as YYYY-MM-DD and remove the statement
  ```

  The error says which part the value sets: "which sets the output format SQL", or "which sets the output format German and the date order DMY" for `'German'`.
- `DEFAULT` as a part, or as the whole value in a string: "where DEFAULT stands for the value of the session, which the file does not show", as ADR-0058 refuses `TO DEFAULT`, `FROM CURRENT`, and `set_config` with NULL. The reader refuses it also when the other parts set both, as in `'ISO, MDY, DEFAULT'`, which PostgreSQL reads as `ISO, MDY`.
- A value that PostgreSQL refuses: "which is not a list that PostgreSQL reads", "which holds a part that PostgreSQL does not know", "which sets two output formats", or "which sets two date orders", each with "so PostgreSQL refuses the statement", and "write the value as 'ISO, MDY', or remove the statement".
- The rules hold for `SET`, `SET LOCAL`, `SET SESSION`, and `SELECT pg_catalog.set_config(...)` alike, as the rules of ADR-0058 do.

What a SQL declaration means to `psql`:

- kortopi reads every value of a file in the settings that a plan pins, in a plan and in an apply alike, whatever the session, the role, or the database sets (ADR-0023, ADR-0037). To kortopi, a file has one meaning.
- `psql` reads a file in the settings of its session, and a `SET` of the file changes them for the statements after it. A SQL declaration means to `psql` what the plan shows when the session of `psql` has the settings that a plan reads in, or when the file sets them itself, and not otherwise. A file without a `SET` leaves the meaning of a date such as `01/02/2026`, of a `timestamptz` without an offset, and of the other values that a setting changes, to the session that runs it. The reader does not refuse such values.
- A file that `psql` runs too has two ways out, which the reference gives:
  - Write values that need no setting: a date as `YYYY-MM-DD`, an offset in each timestamp, an interval in the form of the `postgres` style, an element of an array that is the text NULL in double quotes, `money` in the form of the C locale, a cast to a type outside `pg_catalog` with its schema, and no cast of a date, a time, a number, or bytes to text.
  - Put the statements that set the values that kortopi reads in at the top of the file. The reader accepts each of them, and with them `psql` stores what a plan reads, in a session with other values of all of them:

    ```sql
    SET client_encoding = 'UTF8';
    SET standard_conforming_strings = on;
    SET search_path = pg_catalog;
    SET TimeZone = 'UTC';
    SET DateStyle = 'ISO, MDY';
    SET IntervalStyle = 'postgres';
    SET array_nulls = on;
    SET timezone_abbreviations = 'Default';
    SET lc_monetary = 'C';
    SET xmloption = content;
    SET extra_float_digits = 1;
    SET bytea_output = 'hex';
    ```

    `extra_float_digits` and `bytea_output` change how a value prints, and so the text of a value that the file casts to text, as `'0.30000000000000004'::float8::text`. They are plain `SET` statements: `SET LOCAL` acts only inside a transaction block.

What this refines:

- ADR-0058:
  - Its row of `DateStyle`, "`ISO`, alone or with `MDY`, in any order and case (ADR-0022)", gives way to the rules above.
  - Its reason, "a file that passes then means to `psql` what the plan shows", the same words in its Pros and Cons, and its consequence that "the plan shows what the file means to `psql`" hold for a session of `psql` with the settings that a plan reads in, or for a file that sets them itself. So does "A file with such a statement means to `psql` what the plan shows, or fails there", of the settings that it skips.
  - Its error "`<setting> must stay <value>`" has, for `DateStyle`, the rule "must set no other output format than ISO and no other date order than MDY", as `search_path` has a rule of its own.
  - It skips "the settings that decide how a value prints (`bytea_output`, `extra_float_digits`, `quote_all_identifiers`)", because "none changes what a value of the file means". The reader still skips them, but `bytea_output` and `extra_float_digits` change the text of a value that the file casts to text, as the confirmation below shows, and the reference now says so.
- ADR-0022: its rule that a skipped statement that sets `DateStyle` to anything but "ISO, alone or with MDY" is an error gives way to the rules above. Its reason, that "only a file that leaves nothing to the session means the same in all of them", holds for kortopi, which reads every file in its own settings; to `psql`, a file without a `SET` leaves its dates and times to the session.

### Consequences

- Good, because the reader refuses a `SET` of `DateStyle` for the part that changes what a value means, and accepts `SET DateStyle = 'MDY'` and `'ISO, MDY'`, with which `psql` reads the dates of the file as kortopi does.
- Good, because no file that a plan read before fails: every value that the rule of ADR-0058 accepted is accepted still.
- Good, because the records and the reference say what a declaration means to `psql`, and how a file that `psql` runs too can mean the same to both.
- Bad, because a file without a `SET`, or with `SET DateStyle = 'ISO'`, still gives a session of `psql` with another date order other dates than the plan shows, and kortopi does not stop it: only the reference says so.
- Bad, because the reader keeps accepting the values of the rule of ADR-0058 that PostgreSQL refuses, such as `'İSO'`, and refuses `'ISO, MDY, DEFAULT'`, which PostgreSQL reads as `ISO, MDY`.
- Bad, because a value with a vertical tab that the reader refuses for the part that it sets, such as `E'\vDMY'`, is one that PostgreSQL 15 and 16 refuse instead: the error names the part that PostgreSQL 17 and 18 read.

### Confirmation

- Unit tests in `internal/postgres`: `TestParseInsertsDateStyle` holds the spellings of the parts, of `DEFAULT`, of the lists that PostgreSQL refuses, and of the values of the rule of ADR-0058, each through `SET`, `SET LOCAL`, `SET SESSION`, and `set_config` when the value is one string, with the whole error of each refused one. `TestParseInsertsRejectsSettings` holds `TO DEFAULT`, `FROM CURRENT`, `set_config` with NULL, and a value that is not a constant.
- `TestRunPlanSettingOfTheValuesInASQLFile` in `cmd/kortopi` runs `kortopi plan` on a file that sets `'ISO, DMY'` and checks the whole error, and that the plan does not connect.
- Integration tests against PostgreSQL 15 to 18, in `make check-all`:
  - `TestDateStyleAsTheServerReadsIt` in `internal/postgres` runs each value of `TestParseInsertsDateStyle` through `SET`, and through `set_config` when it is one string, in two sessions that start with other values of `DateStyle` than they hold, so that a part that a statement leaves, a part that it sets, and a part that `DEFAULT` takes show apart. It checks that the reading of the reader is what the server shows, except where PostgreSQL 15 and 16 refuse a vertical tab; that the reader accepts a statement only when the server refuses it or sets no other output format than `ISO` and no other date order than `MDY`; that, of the statements under which the server sets only those, the reader refuses only the values that hold `DEFAULT`; and that the server refuses each statement for which the error says so, and sets the part that the error names. It checks that PostgreSQL 15 and 16 refuse each value of the table with a vertical tab, and that 17 and 18 accept it. It also reads `'2026-01-02'::date::text` in each output format, in a session whose date order is `MDY`: `2026-01-02` under `ISO`, `01/02/2026` under `SQL`, `01-02-2026` under `Postgres`, and `02.01.2026` under `German`.
  - `TestSettingsAtTheTopMakePsqlReadAsAPlan` in `internal/postgres` runs a file with the `psql` of each image, in a session whose settings differ from those of a plan in everything above but `xmloption`, with a date in the form `01/02/2026`, a date cast to text, a `timestamptz` without an offset and one with an abbreviation, an interval with a sign, an array with `NULL`, a cast to `float8` that a domain of a schema of the path shadows, a string with a backslash and characters beyond ASCII, a fragment of `xml`, `money`, and a number and bytes cast to text. Without the statements above, a plan after it finds other values in each column but the `xml` and the `money`, which the locale of that session, `en_US.utf8`, reads as C does. With them at its top, in that session with `xmloption` set to `document` too, a plan after it finds nothing to change.
  - `TestDateOfASQLFileInASessionOfPsql` in `cmd/kortopi` runs `kortopi plan` and `psql` on the file of `01/02/2026` with `SET DateStyle = 'ISO'`, without a `SET`, with `SET DateStyle = 'MDY'`, and with `SET DateStyle = 'ISO, MDY'`, each in a session whose `DateStyle` is `ISO, DMY`. Each plan shows `2026-01-02`; `psql` stores `2026-02-01` from the first two, and `2026-01-02` from the others.

## Pros and Cons of the Options

### Read a `SET` of `DateStyle` by its output format and its date order, and say when a declaration means to `psql` what a plan shows

- Good, because the reader decides on the statement alone before kortopi connects, as for the other settings (ADR-0058).
- Good, because nothing that a plan accepted before is refused.
- Bad, because a file without a `SET` still leaves its dates and times to the session of `psql`, and only the reference says so.

### Refuse every value whose meaning depends on a setting of the session

- Good, because a file that a plan accepts would mean the same to `psql` in any session, as far as its dates and times go.
- Bad, because it would stop files that are accepted today: every `timestamptz` without an offset, and every date in another form than `YYYY-MM-DD`.
- Bad, because the reader cannot tell such a value from the text of the file: whether `'01/02/2026'` is a date depends on the type of its column, which the reader does not know before kortopi connects. Each file would have to be read twice, in the settings of a plan and in other settings, and the values compared.
- Bad, because it would still leave the settings that are not about dates and times, such as `standard_conforming_strings`, `array_nulls`, and `search_path`, whose values a session of `psql` can set too.

### Keep the rule of ADR-0058, and say when a declaration means to `psql` what a plan shows

- Good, because the reader does not change.
- Bad, because the reader would keep accepting `'ISO'`, which leaves the date order to the session, and refusing `'MDY'`, which sets the date order that kortopi reads in, so a file could not set for `psql` the date order in which kortopi reads it.

## More Information

- [`DateStyle`](https://www.postgresql.org/docs/current/runtime-config-client.html#GUC-DATESTYLE), and [Date/Time Input](https://www.postgresql.org/docs/current/datatype-datetime.html#DATATYPE-DATETIME-INPUT), for the date order and the output formats
- The reference for users: [docs/reference/declaration.md](../reference/declaration.md#a-file-that-psql-runs-too) and [docs/reference/comparison.md](../reference/comparison.md#the-settings-of-the-session)
