# Declaration files

A declaration is the set of files that state the rows that your master tables should hold.
kortopi reads it from a data directory: `kortopi plan --dir data`, or the current directory when you leave out `--dir`.

This page says what kortopi accepts in those files, and which error it reports for each common mistake.
How kortopi compares the declared values with the database is in [How values are compared](comparison.md), and the command is in [kortopi plan](plan.md).
To start from the rows that a database holds, let [kortopi export](export.md) write these files.
The examples run `kortopi plan --dir data`, so the paths in the messages start with `data/`.

## The data directory

```text
data/
├── kortopi.toml              # settings for some tables (optional)
├── facility/
│   ├── room_types.csv        # the rows of facility.room_types
│   └── rooms.csv             # the rows of facility.rooms
└── dumps/
    └── billing.sql           # INSERT statements for one or more tables
```

- A CSV file declares the table that its path names, and sits at exactly `<schema>/<table>.csv`: `facility/room_types.csv` declares `facility.room_types`.
- A SQL file ends in `.sql` and may sit anywhere under the data directory, at any depth. Its name means nothing: each `INSERT` names its table, and one file may declare several tables.
- `kortopi.toml` at the root holds the settings of the tables. It is optional.
- Each table is declared in one file. A table in a CSV file and in a SQL file, or in two SQL files, is an error. One SQL file may hold several `INSERT` statements for the same table.
- The extensions are lower case: `rooms.CSV` and `dump.Sql` are errors.
- Every other file is ignored, such as a `README.md`. Files and directories whose names start with a dot are skipped.
- A symbolic link to a directory is an error, because kortopi does not follow it.
- A schema or a table whose name contains a dot cannot be declared in this version.

A name in a CSV path is exact, with its case.
PostgreSQL folds an unquoted name to lower case, so a table created as `CREATE TABLE Facility.Rooms` is `facility.rooms`, and its file is `facility/rooms.csv`.
A table, a schema, or a column whose name differs from a name of the database only in white space or case is an error ([A name in another case](#a-name-in-another-case)), and so is one whose name differs only in its Unicode normalization form ([A name in another Unicode form](#a-name-in-another-unicode-form)).
Any other name that the database lacks waits for a schema change, unless the plan runs with `--no-pending` ([A misspelled name](#a-misspelled-name)).

A partition and a partitioned table above it hold the same rows: a plan reads a partitioned table with the rows of its partitions.
Declare one of the two, never both ([A partition and its partitioned table](#a-partition-and-its-partitioned-table)).
A table that inherits from another is no partition: kortopi reads and writes each of the two with `ONLY`, so both may be declared, each with its own rows.

The columns that a file names are the columns that kortopi manages: it compares and updates them, and leaves the other columns of the table alone.
A new row gets the default of every column that the file does not name, or the value that `kortopi.toml` gives the column in `on_insert` ([kortopi.toml](#kortopitoml)).

kortopi reads the files in the sorted order of their paths and stops at the first mistake.
Fix it, and run the plan again.

### Line ends and Git

A line break inside a CSV value in quotes, or inside a SQL string constant, is part of the value, with the bytes that the file holds there: LF, or CRLF.
Git can convert the ends of lines as it checks files out, as it does with `core.autocrlf=true`, and it then converts those line breaks too.
A checkout of a file that was committed with LF then declares CRLF in such a value, and its plan shows a change of the value:

```text
catalog.notices (upsert, key: code)
  ~ code=shipping  body: "Orders ship within 2 days.\nHolidays excluded." -> "Orders ship within 2 days.\r\nHolidays excluded."
  0 to insert, 1 to update
```

The `\r` is easy to miss in a long value, and an apply from that checkout writes it into the database.
Keep the files of the data directory out of the conversion, with these lines in a `.gitattributes` at the root of the repository:

```text
*.csv -text
*.sql -text
```

Git then checks out each such file with the bytes that were committed, whatever the settings of the checkout, and commits it with the bytes that it holds, so a value holds the line breaks that its file was committed with.

The lines do not change a file that was committed before them under a conversion, such as `* text=auto`: that commit holds LF where the file held CRLF, also inside a value.
After the lines, `git add --renormalize .` and a commit store such a file again with the bytes of the working tree, so run them where the files hold the bytes to declare, such as the working tree where they were written: a checkout of the old commit holds the converted bytes, and `--renormalize` finds nothing to change there.

## CSV files

```csv
code,name,capacity
single,Single,1
twin,Twin,2
suite,"Suite, with a view",4
```

### The header

- The first line is the header. It names the declared columns, separated by commas.
- A name is the exact name of a column, with its case. The order of the columns is free.
- Name only the columns that kortopi should manage.

### The rows

Each following line is one row, in the CSV format of PostgreSQL's COPY:

- Fields are separated by commas.
- A field in double quotes may hold commas and line breaks. A double quote inside it is written twice: `"say ""hi"""`.
- White space is part of the value: in `1, one`, the second value starts with a space, and differs from the value in `1,one`.
- Lines may end in LF or in CRLF, and the last line needs no line break.
- A line break inside a value in quotes is part of the value, with the bytes that the file holds there, so a conversion of the ends of lines changes the value ([Line ends and Git](#line-ends-and-git)).
- On PostgreSQL before 18, a line that is exactly `\.` is an error. COPY on those versions takes it for the end of the data and drops the rest of the file without an error. Write the value in quotes, as `"\."`, which is data on every version. On PostgreSQL 18 the line is data, so a check against 18 passes a file that a server before 18 refuses: quote the value wherever a server before 18 may read the file.

### NULL and the empty string

| In the file | The value |
|---|---|
| `1,,x` (nothing between two commas) | NULL |
| `1,"",x` | the empty string |
| `1,NULL,x` | the text `NULL` |
| `1,\N,x` | the text `\N` |

A spreadsheet saved as CSV writes an empty cell as nothing, so an empty cell is NULL.
Write `""` where a column needs the empty string.

A spreadsheet that writes every field in quotes writes an empty cell as `""`, the empty string.
A column of text takes it, and a plan shows a stored NULL there as the change `NULL -> ""`; a column of another type rejects it, and the error says how to write NULL:

```text
kortopi: data/facility/room_types.csv:2: column "capacity": invalid input syntax for type integer: "" (hint: "" in a CSV file is the empty string, which the type does not take, and a field with nothing in it is NULL: leave the field empty for NULL, or write a value)
```

### Values and encoding

Write each value as PostgreSQL reads it for the type of its column: `2026-11-19` for a date, `true` or `t` for a boolean, `"{1,2,3}"` for an array, and `"{""a"": 1}"` for a JSON document.
[How values are compared](comparison.md) lists what is equal for each type.

A CSV file is UTF-8.
A byte order mark at its start is accepted.
A file in another encoding fails when PostgreSQL reads it, with the error `invalid byte sequence for encoding "UTF8"`.

kortopi itself reads only the header.
PostgreSQL reads the rows when a plan loads them, and a value that the column rejects stops the plan with the file, the line, and the column:

```text
kortopi: data/facility/room_types.csv:3: column "capacity": invalid input syntax for type integer: "many"
```

The line is the line of the file on which the row ends, also after a quoted value that holds a line break.
COPY counts the lines otherwise in a file of CRLF whose quoted value holds an LF alone, so kortopi reads the file again to name the line of the file, where LF, CRLF, and a CR alone each end a line, as for the line `\.` before PostgreSQL 18.
A quoted value that the file does not close ends at the last line of the file.
When kortopi cannot tell the line of the file, as when the size or the time of modification of the file changed since the load, it names the line that COPY counted, and says so: `data/facility/room_types.csv:3: (the line as COPY counts the lines) column "capacity": ...`.
A value that an enum does not have gets a hint, because the schema change of the pull request may add it:

```text
kortopi: data/facility/rooms.csv:2: column "mood": invalid input value for enum facility.mood: "happy" (hint: if the schema change adds the value to the enum, apply the schema first, or correct the value)
```

An error that no value of a row causes, such as the end of the load by `statement_timeout` or `transaction_timeout`, a disk of the server that is full, or a broken connection, names the table instead of the line that the load had reached when it came:

```text
kortopi: data/m/item.csv: load the rows of table m.item: canceling statement due to statement timeout: the statement was cancelled, by statement_timeout or by another session, often while it waited for a lock that another session holds: nothing was changed: run the plan again once that session has released the lock, or allow the statement more time
```

An error that a value can cause keeps its line and its column, also an internal error, which the input function of a type of an extension gives for a value that it refuses.

## SQL files

```sql
INSERT INTO billing.plans (code, name, price) VALUES
  ('basic', 'Basic', 10.00),
  ('pro', 'Pro', 25.00);

INSERT INTO billing.discounts (code, percent) VALUES ('spring', 10);
```

### Start from pg_dump

The output of `pg_dump` with `--data-only` and `--column-inserts` is a declaration as it is:

```sh
pg_dump --data-only --column-inserts --schema billing app > data/dumps/billing.sql
```

Every `INSERT` in the file declares its table, so dump only the master tables that kortopi should manage.
Without `--column-inserts`, `pg_dump` writes `COPY ... FROM stdin`, which kortopi does not accept.

[kortopi export](export.md) writes a declaration from the database too, in CSV, or with `--format sql` in such statements: one table to a file, with the rows sorted by the match key, so that a second export of the same rows gives the same file.

### What a statement may hold

kortopi accepts `INSERT INTO <schema>.<table> (<columns>) VALUES (...), (...)`, and nothing else:

- The table name has its schema: `billing.plans`, not `plans`.
- The column list is required. It names whole columns, each once, and each row has one value for each of them.
- Every `INSERT` of one table names the same columns, in any order.
- `OVERRIDING SYSTEM VALUE` is accepted, because `pg_dump` writes it for an identity column that is `GENERATED ALWAYS`.
- `WITH`, a table alias, `DEFAULT VALUES`, `INSERT ... SELECT`, `UNION`, `INTERSECT`, `EXCEPT`, `ORDER BY`, `LIMIT`, `OFFSET`, `FOR UPDATE`, `ON CONFLICT`, `RETURNING`, and `OVERRIDING USER VALUE` are errors.

Unquoted names are folded to lower case and quoted names are exact, as PostgreSQL reads them.

### Values

A value is one of these:

- a constant or `NULL`: `'twin'`, `4`, `-1.5`, `TRUE`, `E'line\nbreak'`, `$$it's$$`;
- a constant with one or more casts: `'2026-11-19'::date`, `CAST('ok' AS facility.mood)`, `date '2026-11-19'`;
- a sign before a number: `-1`, `+2`;
- an `ARRAY[...]` or a `ROW(...)` of such values: `ARRAY[1, 2, 3]`, `ROW(1, 'a')`.

A string constant that spans lines holds the line breaks of the file, LF or CRLF, as the file holds them ([Line ends and Git](#line-ends-and-git)).

Without a cast, PostgreSQL reads a constant as the type of its column, so a cast is rarely needed.
A cast to a type outside `pg_catalog` names the schema of the type, as `pg_dump` writes it: `'ok'::facility.mood` works, and `'ok'::mood` does not.
Built-in types such as `text`, `integer`, `date`, and `numeric(10,2)` need no schema.
kortopi reads the files with the search path set to `pg_catalog` (see [How values are compared](comparison.md#the-settings-of-the-session)).
A cast without the schema of a type that another schema has gets a hint that names that schema, and the type of the column when the column has a type of that name; when several schemas have one and no column does, it names the schemas and picks none:

```text
kortopi: data/seed.sql:1: type "mood" does not exist (hint: kortopi reads a SQL file with the search path set to pg_catalog, so a cast to a type of another schema names its schema, and schema "facility" has a type of that name, the type of column "mood": write the cast as ::facility.mood, or remove the cast)
```

Everything else is an error, because a plan must not change the database and must give the same result each time:

- function calls, such as `now()`, `gen_random_uuid()`, and `nextval('...')`;
- operators, such as `'a' || 'b'` and `1 + 2`;
- subqueries, column references, parameters, `COLLATE`, `CASE`, and `DEFAULT`.

To let the database fill a column, such as a generated ID or a timestamp with a default, leave the column out of the file. [kortopi export](export.md#what-to-edit-after-a-first-export) says when that suits a column: not for an ID that other rows hold without a foreign key.
A column that is `NOT NULL` without a default needs a value in a new row: declare it, or give it a value with `on_insert` in `kortopi.toml` ([kortopi.toml](#kortopitoml)).

The words `now`, `today`, `tomorrow`, and `yesterday`, in any case, are errors in a date or time value, because PostgreSQL reads them as the moment of reading, and the value would change from one plan to the next.
Write the date or time itself.
A value of `on_insert` in `kortopi.toml` may hold them, because kortopi never compares it ([kortopi.toml](#kortopitoml)).
kortopi finds them in two places:

- In a SQL file, the reader finds them in a string under a cast to a date or time type, such as `'now'::timestamptz`, `date 'today'`, or `'{2026-04-01,tomorrow}'::date[]`.
- In a CSV file, and in a SQL value without such a cast, a plan finds them after it connects, in every declared column whose type is a date or time type: the type itself, a domain over it, an array of it, or a range or a multirange of it.

A column of another type, such as `text`, may hold the words.
The check does not look into the fields of a composite type, and it does not see a word in a SQL value cast to a domain, such as `'today'::facility.day`, because the cast has already made a date of it.

### What kortopi skips

kortopi skips, and never runs, what a dump writes around the rows:

- `SET` statements, also `SET LOCAL` and `SET SESSION`, and `SET CONSTRAINTS`;
- `SELECT pg_catalog.set_config(...)`;
- `SELECT pg_catalog.setval(...)`: kortopi runs no `setval` of a file; an apply moves the sequence of a column that it writes values into by its own rules ([kortopi apply](apply.md#sequences));
- the lines of the psql meta-commands `\restrict` and `\unrestrict`;
- comments.

kortopi reads every value of a file in the settings that a plan pins ([How values are compared](comparison.md#the-settings-of-the-session)), whatever the file sets.
`psql` reads the same file in the settings of its session, which a `SET` of the file changes for the statements after it ([A file that psql runs too](#a-file-that-psql-runs-too)).
So a `SET` of a setting that changes what a value of the file means is an error when it sets another value than kortopi reads in, because the values of the file would then mean something other than what kortopi loads.
The error names the file, the line of the statement, the setting and the value that the statement gives it, and what to do instead:

| Setting | Accepted values |
|---|---|
| `standard_conforming_strings` | `on`, and the other spellings of true |
| `client_encoding`, also through `SET NAMES` | `UTF8`, `UTF-8`, `utf_8`, `unicode`, in any case |
| `TimeZone`, also through `SET TIME ZONE` | `UTC` or `Etc/UTC` in any case, or an offset of `0` |
| `DateStyle` | no other output format than `ISO` and no other date order than `MDY`, as `ISO`, `MDY`, `US`, or `ISO, MDY`, in any order and case |
| `IntervalStyle` | `postgres`, in any case |
| `array_nulls` | `on`, and the other spellings of true |
| `timezone_abbreviations` | `Default`, as written |
| `lc_monetary` | `C` or `POSIX`, as written |
| `search_path`, also through `SET SCHEMA` | a path that names no schema before `pg_catalog`, `DEFAULT`, and `FROM CURRENT` |

This holds also for `SET LOCAL`, `SET SESSION`, and `pg_catalog.set_config`.
`TO DEFAULT`, `FROM CURRENT`, and `set_config` with NULL give a setting the value of the session, which the file does not show, so they are errors for every setting of the table but `search_path`.
Where PostgreSQL itself reads the statement otherwise than it looks, the error says so: a name of `timezone_abbreviations` or `lc_monetary` without quotes, which PostgreSQL folds to lower case, or in another case, which it refuses; `Default` without quotes, which is the keyword `DEFAULT`; NULL; and a string of `set_config` that is not a list of schemas that PostgreSQL reads.
Write the values so that they need no setting instead: a timestamp with its offset, as `'2026-04-01 09:00:00+09'`, not an abbreviation of a time zone, a date as `YYYY-MM-DD`, an interval as `'1 day 02:00:00'`, an element of an array that is the text NULL as `"NULL"`, and `money` in the form of the C locale, as `'1234.56'`.

`DateStyle` has two parts, which a statement sets together or one at a time: the output format, `ISO`, `SQL`, `Postgres`, or `German`, and the date order, `MDY`, `DMY`, or `YMD`.
The date order decides how a date such as `01/02/2026` reads, and the output format decides the text of a date that the file casts to text, as `'2026-01-02'::date::text`, which is `01/02/2026` under `SQL, MDY`.
A statement may set either part to the value that kortopi reads in, and leave the other as the session has it, so `SET DateStyle = 'ISO'` and `SET DateStyle = 'MDY'` are accepted.
kortopi reads the parts as PostgreSQL does: in any case, `US` and a word that starts with `NonEuro` for `MDY`, and `European` for `DMY`.
`German` sets the date order `DMY` too, unless another part sets one, and `DEFAULT` as a part takes the value that the session started with, so both are errors:

```text
kortopi: data/hr/holidays.sql:1: DateStyle must set no other output format than ISO and no other date order than MDY, but this statement sets it to 'German', which sets the output format German and the date order DMY: write dates as YYYY-MM-DD and remove the statement
```

A value that PostgreSQL refuses is an error that says so: one with a part that PostgreSQL does not know, with two output formats or two date orders, as `'ISO, SQL'`, or that is not a list, as `'ISO,'`.
Some values that PostgreSQL refuses are accepted, because earlier versions of kortopi accepted them: `ISO` with white space beyond ASCII around it, such as a no-break space, and `İSO`.
`psql` stops on such a statement with `ON_ERROR_STOP`, and without it goes on with `DateStyle` as its session has it.

PostgreSQL looks for a type and an operator in `pg_catalog` before the schemas of the search path, unless the path names `pg_catalog` after another schema.
kortopi reads a file with the search path set to `pg_catalog` alone ([Values](#values)), so a path that names no schema before `pg_catalog` finds a cast of the file where kortopi finds it, or finds a type that kortopi does not find, which is an error of the plan.
A path that names a schema before `pg_catalog`, as `public, pg_catalog`, would find a type of that schema before the type of `pg_catalog` of the same name, so it is an error.

kortopi decides on the statement alone and does not look into the values of the file, so it also refuses some statements under which the file would mean the same: `TO DEFAULT` when the value of the session is the one that kortopi reads in, `lc_monetary` set to a locale that reads `money` as C does, such as `en_US.utf8`, and a path with a schema before `pg_catalog` in a file that holds no cast without a schema and no sign before a number.
Remove such a statement: the file means the same without it.

A setting that can only make PostgreSQL refuse a value that kortopi reads, or warn about it, is skipped, because under such a statement `psql` reads each value of the file as without it, or fails:

- `xmloption`, also through `SET XML OPTION`: under `document`, PostgreSQL refuses an `xml` value that is a fragment, and under `content`, which kortopi reads in, it accepts a whole document as well, with a `DOCTYPE` too; both store the text as written;
- `backslash_quote`, which refuses `\'` in a string when it is off, and `escape_string_warning`, which only warns.

Every other setting is skipped, because it does not change what a value of the file means:

- the settings that `pg_dump` writes at the head of a dump: `statement_timeout`, `lock_timeout`, `idle_in_transaction_session_timeout`, `transaction_timeout`, `check_function_bodies`, `client_min_messages`, and `row_security`, which decides which rows a query sees, and, in a dump of the schema too, `default_tablespace` and `default_table_access_method`;
- the settings that decide how a value prints, not how it reads: `bytea_output`, `extra_float_digits`, and `quote_all_identifiers`; they do change the text of a value that the file casts to text, as `'0.30000000000000004'::float8::text`, which kortopi reads in its own settings, so write such a value as the text itself;
- the settings that only functions read, which a value of a declaration cannot call: `lc_numeric` and `lc_time`, for `to_char` and `to_number`, `default_text_search_config`, for `to_tsvector` and the other functions of text search, and `xmlbinary`, for the functions of `xml`;
- `transform_null_equals`, which changes only a comparison with `= NULL`, which a value cannot hold;
- the settings of the session and of the transaction, such as `session_replication_role`, `SET ROLE`, `SET SESSION AUTHORIZATION`, and `SET TRANSACTION`.

`RESET` is an error ([Statements that are errors](#statements-that-are-errors)).

### A file that psql runs too

kortopi reads every value of a file in the settings that a plan pins, in a plan and in an apply alike, whatever the session, the role, or the database sets ([How values are compared](comparison.md#the-settings-of-the-session)).
`psql` reads the same file in the settings of its session, and a `SET` of the file changes them for the statements after it.
So a SQL declaration means to `psql` what the plan shows when the session of `psql` has the settings that a plan reads in, or when the file sets them itself, and not otherwise.
A file without a `SET` leaves the meaning of a date such as `01/02/2026`, of a `timestamptz` without an offset, and of the other values that a setting changes, to the session that runs it, and kortopi does not refuse such values.
In a session whose `DateStyle` is `ISO, DMY`, as a database or a role in a country that writes the day first may set it, `psql` stores `'01/02/2026'` as February 1, where a plan shows January 2; so it does after `SET DateStyle = 'ISO'`, which sets the output format alone.

A file that `psql` runs too can mean the same to both in two ways:

- Write values that need no setting: a date as `YYYY-MM-DD`, a timestamp with its offset, as `'2026-04-01 09:00:00+09'`, not an abbreviation of a time zone, an interval as `'1 day 02:00:00'`, an element of an array that is the text NULL as `"NULL"`, `money` in the form of the C locale, as `'1234.56'`, a cast to a type outside `pg_catalog` with its schema, and no cast of a date, a time, a number, or bytes to text.
- Put these statements at the top of the file. They set the values that kortopi reads in, and kortopi accepts each of them:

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

  They hold for the rest of the session of `psql`.
  Write them with `SET`, not `SET LOCAL`, which acts only inside a transaction block.
  `extra_float_digits` and `bytea_output` change only how a value prints, and so the text of a value that the file casts to text.

### Statements that are errors

Every other statement is an error that names its kind: `UPDATE`, `DELETE`, `MERGE`, `TRUNCATE`, `CREATE`, `ALTER`, `DROP`, `GRANT`, `BEGIN`, `RESET`, `COPY`, a `SELECT` of anything else, and every other psql meta-command, such as `\connect`.
A statement of the schema, which `pg_dump` writes without `--data-only`, such as `CREATE`, `ALTER`, `DROP`, `COMMENT`, `GRANT`, or `REVOKE`, says to dump the rows alone:

```text
kortopi: data/dumps/countries.sql:30: CREATE TABLE is not accepted: a SQL declaration holds only INSERT ... VALUES statements: remove the statement, or, for a dump, dump the rows alone, with pg_dump --data-only --column-inserts
```

### Encoding and size

A SQL file is UTF-8 and holds no NUL byte.
A byte order mark at its start is accepted.

kortopi reads SQL with the parser of PostgreSQL, compiled to WebAssembly, which it starts at the first SQL file of a run.
The start takes up to about a second, and memory whatever the size of the file: in a measurement, a plan of a SQL file of three rows needed about 280 MiB, where a plan of the same rows in a CSV file passed in 16 MiB.
The memory grows with the SQL files: a plan of a SQL file of 25 MB, 200,000 rows as `pg_dump --column-inserts` writes them, took 1.8 GiB at its peak.
A run that reads no SQL file does not start the parser.
Declare large tables in CSV files: PostgreSQL reads them with COPY, and kortopi never parses them.
[Run kortopi from scripts](automation.md#memory) gives the conditions of the measurement, and says what memory to give a job.

## kortopi.toml

```toml
[tables."catalog.plans"]
key = ["code"]
mode = "sync"

[tables."facility.rooms"]
mode = "insert"
```

A table that the file does not name uses mode `upsert` and matches rows by its primary key.

- A table has a section `[tables."<schema>.<table>"]`. The quotes are required: `[tables.facility.rooms]` would be two nested sections.
- `mode` says which changes the plan computes:

  | Mode | Rows to insert | Rows to update | Rows to delete |
  |---|---|---|---|
  | `insert` | yes | no | no |
  | `upsert` (the default) | yes | yes | no |
  | `sync` | yes | yes | yes |

  In mode `insert`, a plan compares the declared rows with the stored rows by their keys only: a changed value of a row that exists is not shown, and an empty plan names the tables of mode `insert` instead of saying that the database matches the declaration ([kortopi plan](plan.md#read-the-output)).
  Every apply inserts each declared row that the table lacks, also a row that someone deleted from the table on purpose: to keep a row deleted, remove it from the declaration too.

  Modes `insert` and `upsert` delete none of the stored rows that the declaration lacks, and a plan counts them on a line of the table ([kortopi plan](plan.md#stored-rows-that-the-declaration-lacks)). Mode `sync` shows each of them as a row to delete.

  A mode that writes more kinds of statements can bring out the mistake of a rule on the table: a rule `ON UPDATE` stops the plan of a table in mode `upsert` or `sync`, and a rule `ON DELETE` one in mode `sync` ([A table with a rule](#a-table-with-a-rule)).

- `key` names the columns that match a declared row with a stored row. Without it, the match key is the primary key. The columns of `key`
  - are exactly the columns of the primary key or of one unique key of the table: a `UNIQUE` constraint, or a unique index that is valid, neither partial nor deferrable, and holds no expression;
  - are all `NOT NULL`;
  - are all named by the file of the table;
  - have types with an equality and a B-tree ordering, so that the plan can match and sort the rows by them.

  A unique index, the one of the primary key included, counts as a key only when it uses, for every key column, the collation of the column and the default operator class of the type of the column: the class that PostgreSQL gives the column when an index names none. An index on `code COLLATE "C"` for a column with another collation, on `slug text_pattern_ops`, or on `code text_ops` for a column of `citext` is not a key, because it could tell apart two values that the plan takes for one, or the other way round. `text_ops` is the default class of `text`, not of `citext`, and keeps apart `a` and `A`, which `citext` takes for one value.

  The primary key counts only when its index is valid too. `ALTER TABLE ONLY` adds to a partitioned table with partitions a primary key whose index is not valid, and the table can then hold two rows with one value of the key ([A key that cannot match rows](#a-key-that-cannot-match-rows)). A table that holds a foreign table as a partition, at any depth, can have no key at all.

  Their order decides the order in which the plan prints the key and sorts the rows.
  A changed value of the key is a deletion and an insertion, not an update: [kortopi export](export.md#a-natural-key-in-place-of-a-generated-id) says what follows for an ID that the database generates.
- `on_insert` gives columns of the table values that kortopi sets when it inserts a row, and at no other time. It suits a column that a new row needs a value for and that the declaration should not manage, such as the time a row was created, which is `NOT NULL` without a default when the application writes it:

  ```toml
  [tables."facility.rooms"]
  on_insert = { created_at = "now", created_by = "kortopi", sort_order = "0", note = "" }
  ```

  A section `[tables."facility.rooms".on_insert]` with a line for each column is the same.

  - A value is a string, which PostgreSQL reads by the type of its column, as it reads a field of a CSV file: `"now"` is the time of the transaction that inserts the row, `"0"` in an integer column is 0, and `""` is the empty string, not NULL. A value of another kind, such as `sort_order = 0`, is an error. NULL cannot be written, and a value is never SQL.
  - A plan and an apply read a value in the settings that they pin ([How values are compared](comparison.md#the-settings-of-the-session)), not in the time zone of your team: `"today"` is the date in UTC, and `"now"` in a `timestamp` column without a time zone is the time of the clock in UTC.
  - The words `now`, `today`, `tomorrow`, and `yesterday`, which a declaration refuses, are allowed.
  - Every row that kortopi inserts into the table gets the values. kortopi never compares or updates such a column: a row that exists keeps what it holds, and a plan shows no change in the column.
  - A column is named exactly as the table has it. The file of the table must not declare it, and it must not be a column of the match key, a generated column, or an identity column that is `GENERATED ALWAYS`.
  - A column that the table lacks waits for the schema change, as a declared column does ([kortopi plan](plan.md#tables-and-columns-that-wait-for-a-schema-change)).
  - A plan reads every value of a table that exists by the type of its column before it loads any row, also when there is no row to insert, and stops on a value that the column does not read ([A value of on_insert](#a-value-of-on_insert)). The values of a table that waits for the schema change are checked once the table exists.

  Where you can change the schema, a default of the column serves better: it applies to every insert, not only to those of kortopi.
- Any other setting is an error, and so is `key = []`.
- Settings for a table that no file declares are an error, so that a misspelled name does not leave the table on the defaults. [kortopi export](export.md) does not check this, so that a `key` can sort the rows of a table at its first export.

### Tables that may change beyond the plan

`allow_unplanned_changes` names the tables whose rows the writes of an apply may delete, update, or insert beyond what its plan shows, through a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger, which a plan cannot follow:

```toml
allow_unplanned_changes = ["shop.category_labels", "shop.totals"]

[tables."shop.categories"]
mode = "sync"
```

An apply stops before its commit when the database counted for its transaction a deletion or an update that its plan did not count in a table, or when a table that its deletions reach gained rows ([kortopi apply](apply.md#the-counts-of-the-transaction)), so a table whose trigger keeps other tables in step, as one that deletes the labels of a category and counts the categories, could never be written.
For a table of the setting, the apply does not stop on what the database counts beyond the plan, counts the deletions there against `--max-delete`, and says after its commit what the database counted ([Tables that may change beyond the plan](apply.md#tables-that-may-change-beyond-the-plan)).
Nor does it stop on a lock in `ACCESS EXCLUSIVE` mode that a trigger of the deletions takes on such a table, as a `TRUNCATE` takes it: a change of the definition of the table, such as `DROP COLUMN` or `ALTER COLUMN ... TYPE`, which no count shows, then commits, and the apply says nothing of it ([Known limits](apply.md#known-limits)).
Every other table is held to the plan.
A `TRUNCATE` of a named table stops the apply only where the deletions reach its tree, whose checks need its counts ([kortopi apply](apply.md#rows-that-a-trigger-inserts-where-the-deletions-reach)). Elsewhere, as for a table of totals that a trigger of a declared table rebuilds on every statement, the apply goes on, and the line after its commit says that the transaction set the counts of the table back, with what the database counted since.
A table that the deletions do not reach, and that is not declared, needs no name for a `TRUNCATE` and the insertions after it, which are not checked there.

- The key stands at the top of the file, before the first section: a key after a section belongs to that section, and is an unknown setting of the table there.
- Each name is `<schema>.<table>`, with the case of the database, once. An array names no table when it is empty.
- A table of the setting needs no file that declares it, and no section of its own. A declared table may be named too: the apply still compares it again before its commit, so it must still end as declared.
- A name may be an ordinary table, a partitioned table, or a materialized view, whose rows a trigger that refreshes it changes.
- A partitioned table covers its partitions at every depth. A partition named alone covers nothing, since the apply counts the rows of a partition with its partitioned table at the top of the tree; a plan says so, and names the table to name instead.
- A name that the database has no table of is no error, so the setting can name a table that a schema change will add, or that one environment lacks. A plan with rows to delete says so. A name that differs from a table of the database only in its Unicode normalization form is an error of such a plan, since the setting would not cover that table ([A name in another Unicode form](#a-name-in-another-unicode-form)).
- A table whose schema or name holds a dot cannot be named, as it cannot be declared.

Naming a table gives up a check for it: the apply can no longer tell a row that the plan shows as deleted, and that a trigger kept with an update, from other work of the trigger, so the output can say more than happened there ([Tables that may change beyond the plan](apply.md#tables-that-may-change-beyond-the-plan)). Name only the tables that a trigger changes on purpose.

A plan with rows to delete names the tables of the setting ([kortopi plan](plan.md#what-the-deletions-also-do)). The setting changes nothing in an apply without `--allow-delete`, or without rows to delete.

## Common mistakes

### A CSV file in the wrong place

```text
kortopi: data/room_types.csv: a CSV file must be at <schema>/<table>.csv in the data directory, as in facility/room_types.csv: move the file, or declare its rows in a .sql file
```

Move the file into the directory of its schema.

A run without `--dir` reads the current directory. Run there from the root of a repository whose declaration is in `data/`, and every file is one directory too deep, so the error names the directory below:

```text
kortopi: data/facility/room_types.csv: a CSV file must be at <schema>/<table>.csv in the data directory, as in facility/room_types.csv, and the data directory is the current directory: if data holds the directories of the schemas, give it with --dir data; otherwise move the file, or declare its rows in a .sql file
```

### An extension in capitals

```text
kortopi: data/facility/room_types.CSV: the extension .CSV is not lower case: rename the file to room_types.csv
```

### A header with a column twice, or without a name

```text
kortopi: data/facility/room_types.csv:1: the header names the column "code" twice, as columns 1 and 3: name each column once
kortopi: data/facility/room_types.csv:1: column 2 of the header has no name: name every column
```

A comma at the end of the header adds a column without a name.

### A row with more or fewer fields than the header

```text
kortopi: data/facility/rooms.csv:2: extra data after last expected column (hint: the row has more fields than the header, which names 6 columns: remove the extra fields, or write a value that holds a comma in double quotes)
kortopi: data/facility/room_types.csv:3: missing data for column "sort_order" (hint: the row has fewer fields than the header, which names 3 columns: give the row a field for every column, an empty one for NULL)
```

PostgreSQL reads the rows and names the line; kortopi adds the hint.
An empty line, such as one after the last row, is a row without fields, and the hint says so:

```text
kortopi: data/facility/room_types.csv:4: missing data for column "name" (hint: the line is empty, and COPY reads an empty line as a row: remove the line)
```

In a file of one column, an empty line is a row that holds NULL instead.
A column removed from the header but not from the rows gives the first error: remove its field from every row too, or let [kortopi export](export.md#drop-columns-after-an-export) write the rows again with `--overwrite`.
A server whose messages are in another language than English gets the error without the hint.

### A table in two files

```text
kortopi: table facility.room_types is declared in two files, data/facility/room_types.csv and data/seed.sql: declare each table in one file
```

### A table name without its schema

```text
kortopi: data/seed.sql:1: the table name room_types has no schema: write it with its schema, as <schema>.room_types
```

### An INSERT without a column list

```text
kortopi: data/seed.sql:1: facility.room_types: the INSERT has no column list: name the columns, as pg_dump --column-inserts writes them
```

### A function call as a value

```text
kortopi: data/seed.sql:2: facility.room_types, column created_at: the function call now() is not accepted as a value: write a constant, because a plan must not change the database and must give the same result each time
```

Write the value itself, or leave the column out of the file so that a new row gets its default.

### INSERT statements of one table with other columns

```text
kortopi: data/seed.sql:2: facility.room_types: the INSERT names the columns (code, capacity), but the INSERT on line 1 names (code, name): every INSERT of one table must name the same columns
```

### A dump without --column-inserts

```text
kortopi: data/seed.sql:3: COPY ... FROM stdin is not accepted: write the rows as INSERT ... VALUES statements, as pg_dump --column-inserts writes them, or as a CSV file
```

### A word for the current time in a SQL value

```text
kortopi: data/seed.sql:1: facility.events, column starts_at: the word now, which PostgreSQL reads as the current date or time, is not accepted in a value: write the date or time itself, because a plan must not change the database and must give the same result each time
```

### A SET of the time zone

```text
kortopi: data/seed.sql:1: TimeZone must stay UTC, but this statement sets it to 'Asia/Tokyo': write the offset in each value, as in '2026-04-01 09:00:00+09', and remove the statement
```

### A SET of array_nulls

```text
kortopi: data/seed.sql:1: array_nulls must stay on, but this statement sets it to off: write an element that is the text NULL in double quotes, as in '{a,"NULL"}', and remove the statement
```

### A search path with a schema before pg_catalog

```text
kortopi: data/seed.sql:1: search_path must name no schema before pg_catalog, but this statement sets it to public, pg_catalog: remove the statement: kortopi reads the names of a SQL file with the search path set to pg_catalog, where PostgreSQL would look for a type or an operator of the file in a schema before pg_catalog first, so write a cast to a type of another schema with its schema
```

### A column named twice in an INSERT

```text
kortopi: data/seed.sql:1: facility.room_types: the column list names column "code" twice: name each column once
```

### Settings of a table that no file declares

```text
kortopi: data/kortopi.toml: table "facility.room_type" has settings, but no file declares it: correct the name, or remove its settings
```

### A table name in kortopi.toml without quotes

```text
kortopi: data/kortopi.toml:1: unknown setting tables.facility.room_types: write the name of the table in quotes, as in [tables."facility.room_types"]
```

### An unknown mode or setting

```text
kortopi: data/kortopi.toml: table "facility.room_types": unknown mode "synk": write "insert", "upsert", or "sync"
kortopi: data/kortopi.toml:2: unknown setting tables."facility.room_types".mood: the settings of a table are key, mode, and on_insert
```

### A table of allow_unplanned_changes that is written wrong

```text
kortopi: data/kortopi.toml: allow_unplanned_changes: table "category_labels": write the name of the table with its schema, as <schema>.<table>
kortopi: data/kortopi.toml: allow_unplanned_changes names table "shop.totals" twice: name each table once
kortopi: data/kortopi.toml:4: unknown setting tables."shop.categories".allow_unplanned_changes: allow_unplanned_changes names tables for the whole file, so write it at the top of the file, before the first section
```

Write each name with its schema, once, and the key at the top of the file ([Tables that may change beyond the plan](#tables-that-may-change-beyond-the-plan)).

### A value of on_insert that is not a string

```text
kortopi: data/kortopi.toml: table "facility.rooms": on_insert gives column "sort_order" an integer, not a string: write the value as a string, which the database reads by the type of the column, as in sort_order = "0"
```

### A file without the columns of the key

```text
kortopi: data/app/plans.csv: column "id" of the primary key of table app.plans is not declared, so no row can be matched: add the column to the file, or name another key with key in data/kortopi.toml
```

Add the key columns to the file, or name a unique key whose columns the file has with `key`.

A program that writes a CSV file with semicolons or tabs between the fields gives a header of one column, whose name holds them all, and the error says so:

```text
kortopi: data/facility/rooms.csv: column "code" of the primary key of table facility.rooms is not declared, so no row can be matched: the header names one column, "code;name;capacity", which holds semicolons, and a CSV file separates its fields with commas: write the file with commas, add the column to the file, or name another key with key in data/kortopi.toml
```

### A name in another case

```text
kortopi: data/facility/room_types.csv: column " name" is not a column of table facility.room_types, but column "name" is, whose name differs only in white space or case: write the name as the table has it
kortopi: data/facility/Rooms.csv: table facility.Rooms does not exist, but table facility.rooms does, whose name differs only in white space or case: write the name as the database has it
kortopi: data/Facility/rooms.csv: schema "Facility" of table Facility.rooms does not exist, but schema "facility" does, whose name differs only in white space or case: write the name as the database has it
```

A space after a comma in the header is part of the name of the column, and a name is exact, with its case.
A column, a table, or a schema that the database lacks is such a mistake, not a name that waits for a schema change, when its name, with the white space around it trimmed, equals a name of the database once case is folded.
Only the declared name is trimmed.
The names of tables and schemas fold ASCII letters only, and the names of columns fold every letter.
A table of a schema that exists as it is written is compared with the tables of that schema alone: a new table there still waits for the schema change, also when another schema whose name differs only in case has a table of that name.

### A name in another Unicode form

```text
kortopi: data/shop/ガス.csv: table shop."カ\u3099ス" does not exist, but table shop.ガス does, whose name differs only in its Unicode normalization form (NFD in the path of the file, NFC in the database): write the name as the database has it: rename the file, or, on a file system that stores names in another form, declare the rows in a SQL file
kortopi: data/shop/rates.csv: column "カ\u3099ス" is not a column of table shop.rates, but column "ガス" is, whose name differs only in its Unicode normalization form (NFD in the file, NFC in the table): write the name as the table has it
```

A file system or an archive that stores names in the decomposed form, NFD, writes ガス as カ, the voiced sound mark `U+3099`, and ス, while a schema change writes it in the composed form, NFC, as ガ and ス.
The two print the same in a terminal, but PostgreSQL holds them as two names, so kortopi takes neither for the other.
A table, a schema, or a column that the database lacks is a mistake, not a name that waits for a schema change, when its name equals a name of the database once both are in NFC, alone or together with the white space and the case of [A name in another case](#a-name-in-another-case).
The error prints the name or the path that is not in NFC in double quotes, with each character that NFC would replace as an escape, as a plan prints such a value ([kortopi plan](plan.md#values-and-names)), and says in which form each name is written.

- Rename the file, or the directory of its schema, so that its name is that of the database. `ls | od -c` shows the bytes of a name. When a file of that name declares the table already, the error names it: declare the rows of both in that file.
- A file system that stores every name in one form cannot hold a file whose name is in the other: declare the rows of such a table in a SQL file, whose `INSERT` names the table. A table without rows cannot be declared in a file there.
- The same holds for a name in an `INSERT` of a SQL file, and for the columns of `key` and `on_insert` in `kortopi.toml`.
- A table of a schema that exists as it is written waits for the schema change, as above, unless the schema whose name differs from it only in its form holds a table of its name: the two schemas print the same, so that is the same mistake.
- Settings for a table that no file declares, the schemas of `--schema`, and the tables of `allow_unplanned_changes` name the table or the schema of the declaration or of the database whose name differs from them only in their form.
- PostgreSQL normalizes the names of tables and schemas only in a database in the encoding `UTF8`. In `SQL_ASCII`, and in an encoding that has the combining marks of a decomposed name, such as `WIN1258` for `U+0301`, a table or a schema in another form still waits for the schema change. In an encoding that lacks a character of a declared name, such as `LATIN1` or `EUC_JP` for a combining mark, the plan stops with the error of PostgreSQL, which names no file: `character with byte sequence 0xcc 0x81 in encoding "UTF8" has no equivalent in encoding "LATIN1"`. The names of columns are compared in NFC in every encoding.
- The server normalizes with the Unicode of its version: 14.0 for PostgreSQL 15, 15.0 for 16, 15.1 for 17, and 16.0 for 18. A name with a character that a later version added may not be found on an older server, and then waits for the schema change. It is never taken for another name.

### A misspelled name

```text
kortopi: data/billing/discounts.csv: table billing.discounts does not exist in the database, and without --no-pending it would wait for the schema change: correct the name, or apply the schema change that adds the table
kortopi: data/facility/room_types.csv: column "capacty" of table facility.room_types does not exist in the database, and without --no-pending it would wait for the schema change: correct the name, or apply the schema change that adds the column
```

A name that differs from every name of the database in more than white space or case, such as `capacty` for `capacity`, looks the same to a plan as a name that waits for a schema change: the plan marks it as known after the schema is applied, and passes.
Where the schema is applied already, `kortopi plan --no-pending` makes every declared table and column that the database lacks an error, as above ([kortopi plan](plan.md#where-the-schema-is-applied)).
An apply always stops on such a name.

### A partition and its partitioned table

```text
kortopi: table facility.events_2026 is a partition of table facility.events, and both tables are declared, in data/facility/events_2026.csv and data/facility/events.csv: the rows of a partition are rows of its partitioned table too, so these rows would be declared twice: declare only one of the two tables
```

The check covers every depth of partitioning: a partition of a partition and the partitioned table at the root are the same mistake.

### A key that cannot match rows

```text
kortopi: table facility.room_types has no key that can match rows: the unique key ("code") cannot, because its index uses another collation than column "code": give the table a primary key or a unique key whose columns are NOT NULL and whose index uses the collation of each column and its default operator class, and name it with key in [tables."facility.room_types"] of data/kortopi.toml if it is a unique key
kortopi: data/kortopi.toml: key ("code") of table facility.rooms is a unique key that cannot match rows, because its index uses an operator class that is not the default for column "code": name the columns of one of its keys, ("id")
```

A unique index that uses another collation than its column, or an operator class that is not the default class of the type of the column, cannot match rows as a plan compares them. The default class of another type is no exception: a unique index on `code text_ops` for a column of `citext` keeps apart `a` and `A`, which a plan takes for one key, so the table can hold both. A plan and an apply of such a table stop before any write, also with `key`:

```text
kortopi: data/kortopi.toml: key ("code") of table app.labels is a unique key that cannot match rows, because its index uses an operator class that is not the default for column "code", and the table has no other key: give the table a primary key or a unique key whose columns are NOT NULL and whose index uses the collation of each column and its default operator class, and name it with key in [tables."app.labels"] of data/kortopi.toml if it is a unique key
```

Create a unique index on the column itself, which names no collation and no operator class, or name another key. While the table holds two rows that the default class takes for one, as `a` and `A` in a column of `citext`, that index cannot be created, so make the rows unique first.

A unique index that is partial, holds an expression, or is not valid, and a `UNIQUE` constraint that is `DEFERRABLE`, are no key either, and the error says which one the table has, and why:

```text
kortopi: data/kortopi.toml: key ("code") of table facility.rooms is a unique key that cannot match rows, because its index is partial, so it holds only the rows that its WHERE clause selects: name the columns of one of its keys, ("id")
kortopi: data/kortopi.toml: key ("code") of table facility.rooms is a unique key that cannot match rows, because it is DEFERRABLE, so PostgreSQL can let two rows hold the same key until it checks the key: name the columns of one of its keys, ("id")
kortopi: data/kortopi.toml: key ("code") of table facility.rooms is neither the primary key nor a unique key of the table, so a match could be ambiguous, and the unique index "rooms_lower_code" on (lower(code)) cannot match rows, because it holds an expression, where a match key holds columns alone: name the columns of one of its keys, ("id")
```

Without a primary key or another key that can match rows, the advice lists all that a unique key needs: columns that are `NOT NULL`, and a `UNIQUE` constraint that is not `DEFERRABLE`, or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class.

A primary key whose index is not valid is no key either, because the table can hold two rows with one value of the key, which a plan would take for one row. `ALTER TABLE ONLY` adds such a key to a partitioned table with partitions, and gives no partition an index. A plan and an apply stop before any write, and the error names the primary key and what makes it match rows:

```text
kortopi: table app.r has no key that can match rows: the primary key ("id") cannot, because its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions is: give each partition a primary key of the same columns, and attach the index of each to the index of the primary key with ALTER INDEX ATTACH PARTITION, or drop the primary key and add it again without ONLY, or give the table a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class, and name it with key in [tables."app.r"] of data/kortopi.toml
```

The index of the primary key becomes valid when each partition has an index of the same columns attached to it, and `ALTER INDEX ... ATTACH PARTITION` attaches the last one, or one that is attached already. The index of a partition must belong to a primary key or a `UNIQUE` constraint: a unique index alone cannot be attached to it. A partition that `CREATE TABLE ... PARTITION OF` or `ALTER TABLE ... ATTACH PARTITION` adds gets its index attached, which does not make the index of the primary key valid. Dropping the primary key and adding it again without `ONLY` makes it valid too. While the table holds two rows with one value of the key, both steps fail, so make the rows unique first.

A detach that leaves the table without partitions leaves the index as it is, and a partition created after it gets its index attached, which makes nothing valid either. For such a table, the error gives the step of adding the key again:

```text
kortopi: table app.r has no key that can match rows: the primary key ("id") cannot, because its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions stays after they are all detached: drop the primary key and add it again without ONLY, or give the table a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class, and name it with key in [tables."app.r"] of data/kortopi.toml
```

A table with such a primary key and a unique key that can match rows is matched by the unique key once `key` names it. Without `key`, the error names the unique key. `key` that names the columns of the primary key is an error, here for the table of the first error, which has no other key:

```text
kortopi: table app.r has no primary key that can match rows: the primary key ("id") cannot, because its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions is: name its unique key ("code", "id") with key in [tables."app.r"] of data/kortopi.toml, or give each partition a primary key of the same columns, and attach the index of each to the index of the primary key with ALTER INDEX ATTACH PARTITION, or drop the primary key and add it again without ONLY
kortopi: data/kortopi.toml: key ("id") of table app.r is the primary key, which cannot match rows, because its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions is, and the table has no other key: give each partition a primary key of the same columns, and attach the index of each to the index of the primary key with ALTER INDEX ATTACH PARTITION, or drop the primary key and add it again without ONLY, or give the table a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class, and name it with key in [tables."app.r"] of data/kortopi.toml
```

A partition whose own primary key is valid is matched by it, also when the primary key of its partitioned table is not valid.

A table that holds a foreign table as a partition, at any depth, can have no key, and cannot be declared as a whole.
PostgreSQL makes no index on a foreign table, and so makes a unique index on a partitioned table that holds one only with `ONLY`, and such an index never becomes valid: no step on the table helps.
Nor does PostgreSQL take a foreign table as a partition of a table with a valid primary key or unique index.
A plan and an apply of such a table stop before any write, whatever keys it has, also with `key`, and so do they for a partitioned partition that holds the foreign table.
The error names no key of the table, says why it can have none, and gives what works: declare in place of the table its partitions that neither are nor hold a foreign table, each with a key of its own, as a partitioned partition that holds only local partitions can have, and the rows of the foreign tables where they are stored.
A foreign table can read a database that kortopi cannot connect to, or something that is no database, so the advice gives that way only for rows stored in a database that kortopi can connect to.

```text
kortopi: table app.r has no key that can match rows, and can have none: the table holds a foreign table in its tree of partitions, and a foreign table can have no index, so no primary key or unique key of the table can have a valid index: declare in place of the table the partitions of its tree that neither are nor hold a foreign table, each with a key of its own, and the rows of the foreign tables of the tree where they are stored, if that is a database that kortopi can connect to
```

Where every partition is a foreign table or holds one, as for the partition `app.r_mid` that holds a foreign table alone, the error gives the second way alone. With `key`, the error is about the key, with the same reason and advice:

```text
kortopi: table app.r_mid has no key that can match rows, and can have none: the table holds a foreign table in its tree of partitions, and a foreign table can have no index, so no primary key or unique key of the table can have a valid index: declare the rows of the foreign tables of the tree where they are stored, if that is a database that kortopi can connect to
kortopi: data/kortopi.toml: key ("id") of table app.r cannot match rows, since the table has no key that can match rows, and can have none: the table holds a foreign table in its tree of partitions, and a foreign table can have no index, so no primary key or unique key of the table can have a valid index: declare in place of the table the partitions of its tree that neither are nor hold a foreign table, each with a key of its own, and the rows of the foreign tables of the tree where they are stored, if that is a database that kortopi can connect to
```

### A table with a rule

```text
kortopi: table facility.rooms has rule "rooms_log" ON INSERT, and kortopi does not write through rules, because a rule makes the statements of an apply write other rows than the plan shows: replace the rule with a trigger, or leave the table out of the declaration
kortopi: table facility.rooms has rule "rooms_soft_delete" ON DELETE, and kortopi does not write through rules, because a rule makes the statements of an apply write other rows than the plan shows: replace the rule with a trigger, give the table mode upsert in [tables."facility.rooms"] of data/kortopi.toml, which deletes no row, or leave the table out of the declaration
```

A rule of PostgreSQL rewrites a statement into others before it runs, and kortopi does not write through it.
A rule `DO INSTEAD` can report the number of rows that the plan expects while the table stays as it was, a conditional rule takes rows away from the write, and a rule `DO ALSO` evaluates the values of `NEW` again, such as the next value of a `serial` column, so an apply could not tell what it wrote.
A trigger fires for each row that kortopi writes, as for the rows of your application.

- A rule counts when its table is declared, it rewrites a kind of statement that the mode of the table writes, and it is enabled: `INSERT` in every mode, `UPDATE` in `upsert` and `sync`, and `DELETE` in `sync`, also without `--allow-delete`.
- A rule that is disabled, with `ALTER TABLE ... DISABLE RULE`, or that fires only on a replica, with `ENABLE REPLICA RULE`, does not count, and neither does a rule of a partition of a declared partitioned table, or of a view over a declared table.
- An export of a table with a rule works as for any table.

### A value of on_insert

```text
kortopi: data/kortopi.toml: on_insert of table facility.rooms gives column "created_at" the value "soon", which the type of the column does not read: invalid input syntax for type timestamp with time zone: "soon": write the value as a CSV file writes a value of the column
kortopi: data/kortopi.toml: on_insert of table facility.rooms gives a value to column "created_at", which data/facility/rooms.csv declares too: a declared column is compared and updated, and a column of on_insert is set only when a row is inserted: remove the column from one of the two
kortopi: data/kortopi.toml: on_insert of table facility.rooms gives a value to column "name", which is a column of the match key: each declared row holds its key, so the key cannot come from on_insert: remove the column from on_insert
kortopi: data/kortopi.toml: on_insert of table facility.rooms names column "Sort_Order", which is not a column of the table, but column "sort_order" is, whose name differs only in white space or case: write the name as the table has it
```

PostgreSQL reads each value of `on_insert` of a table that exists when a plan runs, also when there is no row to insert, so a value that the column does not read stops the plan of the pull request that writes it. The values of a table that waits for the schema change are checked once the table exists.
A generated column and an identity column that is `GENERATED ALWAYS` are errors too, because they take no value in an insert.
A column that the table lacks waits for the schema change; with `--no-pending`, it is an error:

```text
kortopi: data/kortopi.toml: on_insert of table facility.rooms names column "floor", which does not exist in the database, and without --no-pending it would wait for the schema change: correct the name, or apply the schema change that adds the column
```

### A key that two rows hold

```text
kortopi: data/facility/room_types.csv: declared rows repeat a key, so they would match the same row: (code)=(twin) 2 times, on lines 2 and 4: declare each key once
```

In a CSV file, the error names the lines of the rows that hold a key, where the file writes the key as the database prints it, as `twin`.
A key written in another way, as `1` and `01` in a column of integers, which the database reads as one value, gets no lines, and a SQL file gets none.
kortopi finds the lines in a second read of the file, once for all the keys of the error, and names none when the size or the time of modification of the file changed since the load.

A key column that a row leaves empty holds NULL, and no row can be matched by it:

```text
kortopi: data/facility/room_types.csv: 2 declared rows hold NULL in the key (code), on lines 2 and 4: give every row a value in each key column
kortopi: data/facility/tags.csv: 1 declared row holds NULL in the key (tag), on line 3: the line is empty, and in a file of one column, COPY reads an empty line as a row that holds NULL: remove the line
```

In a file of one column, an empty line, such as one after the last row, is such a row.

### NULL in a NOT NULL column

```text
kortopi: data/facility/room_types.csv: column "name" of table facility.room_types is NOT NULL, but 1 declared row holds NULL in it: (code)=(single): give each row a value, and write "" for the empty string, because in a CSV file an unquoted empty field is NULL
```

### A column that the rows to insert would lack

```text
kortopi: data/facility/rooms.csv: column "room_type" of table facility.rooms is NOT NULL and has no default, and the declaration does not name it, so the row to insert would get no value for it: declare the column, give it a value in on_insert of [tables."facility.rooms"] in data/kortopi.toml, or give it a default in the schema
```

Declare the column with a value for every row, give it a value with `on_insert` in `kortopi.toml` ([kortopi.toml](#kortopitoml)), or give it a default with the tool that changes your schema.

### A declared row that the deletions would delete or change

```text
kortopi: data/m/plan_feature.csv: declared rows of table m.plan_feature reference rows that the deletions remove, through foreign key "plan_feature_plan_id_fkey" (plan_id) to table m.plan, so ON DELETE CASCADE would delete them too, and the declaration contradicts itself: id=2 references code=legacy and id=3 references code=legacy: remove these rows from the declaration too, or point them at rows that stay
```

The declaration deletes a row that rows of its own still need, through a foreign key whose action would delete them or set their declared columns ([kortopi apply](apply.md#declared-rows-in-the-way)).
The error names the declared rows behind a declared row in the way too, at every level, so one plan names them all.

### A date in another date order

```text
kortopi: data/ref/holidays.csv:2: column "day": date/time field value out of range: "14/07/2026" (hint: kortopi reads dates in the date order MDY, as 11/19/2026 for November 19, and a file cannot set another order: write dates as YYYY-MM-DD)
```

kortopi reads every value in the date order `MDY` ([How values are compared](comparison.md#the-settings-of-the-session)), so `14/07/2026` has 14 as its month.
PostgreSQL gives such an error the hint to change `DateStyle`, which a file cannot do, so kortopi gives its own hint in its place: in a CSV file, in a SQL file, and in a value of `on_insert`.
Write dates as `YYYY-MM-DD`, which reads the same in every date order.

### A word for the current time in a CSV file

```text
kortopi: data/facility/events.csv: column "starts_at" of table facility.events holds a word that PostgreSQL reads as the current date or time, so the plan would differ on every run: (code)=(a) "now": write the date or time itself
```

### A line of the CSV file that reads `\.`

```text
kortopi: data/facility/room_types.csv:3: the line \. ends the data of COPY on PostgreSQL before 18, so the rows after it would be lost: write the value in quotes, as "\."
```

The last thirteen mistakes need the database, so kortopi reports them after it connects:

- A file without the columns of the key, a name in another case, a misspelled name with `--no-pending`, a partition and its partitioned table, a key that cannot match rows, a table with a rule, and a value of `on_insert`, are reported for every table at once, before any row is loaded.
- A key that two rows hold, NULL in a NOT NULL column, a word for the current time, and a line `\.` stop the plan at the first table that has them, as a value that the column rejects does.
- A column that the rows to insert would lack, and a declared row that the deletions would delete or change, are reported for every table at once, after the tables are compared.
