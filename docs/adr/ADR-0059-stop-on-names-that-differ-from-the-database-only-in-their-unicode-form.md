---
status: accepted
date: 2026-11-29
---

# ADR-0059: Stop on names that differ from a name of the database only in their Unicode normalization form

## Context and Problem Statement

A file system or an archive that stores names in the decomposed form writes a name such as ガス in the Unicode normalization form NFD, as カ followed by the combining mark U+3099 and ス, while a schema change that creates the table writes it in NFC, as ガ and ス.
The two print the same in a terminal, and PostgreSQL takes them for two names, because it compares names byte for byte.
Issue 41 reports what kortopi did with such a file:

- A CSV file whose name spells the name of a table in NFD, while the database holds it in NFC, was taken for a table that does not exist yet. The plan counted it among the tables that wait for a schema change (ADR-0016) and passed, and the apply said that a table, whose name looked exactly like the existing one, does not exist.
- The same held the other way round, for a schema directory, for a column of a header, for a name in an `INSERT` of a SQL file, for the names of `kortopi.toml`, and for the names of `--schema` and `--table`: each was a name that the database lacks, and the message showed two names that look the same.
- An export writes the names of the database into the paths of its files. On a file system that stores names in another form than the database holds, a plan right after the export read the file as a table that the database does not have, against the first driver of ADR-0028.

ADR-0031 made a declared name that differs from a name of the database only in white space or case an error, and left every other name that the database lacks to wait for a schema change.
ADR-0022 says that a header names the columns exactly as the database names them, and ADR-0028 refuses two files whose names differ only in case or in their Unicode form.
ADR-0055 made a value that is not in NFC print with escapes, so that two values that differ only in their form show apart.

What does kortopi do with a name that the database lacks, but that equals a name of the database once both are in NFC?

## Decision Drivers

- kortopi never takes two names that differ in their bytes for one without a word, and never writes to a table whose name it was not given.
- kortopi never reports a name as missing, or as one that waits for a schema change, when the database has a name that is the same once both are in NFC.
- The message shows the two names so that the difference can be seen, and says what to do.
- The rule holds for schemas, tables, and columns, in the files, the settings, and the flags, and for an export.
- No new privilege, and no query unless a name is missing.

## Considered Options

- Stop on such a name with an error that shows both names, as on a name in another case
- Match names by their form NFC
- Keep the behavior, and document it

## Decision Outcome

Chosen option: "Stop on such a name with an error that shows both names, as on a name in another case", because it keeps the names exact, as PostgreSQL and ADR-0022 have them, turns the mistake of the issue into an error of the plan of the pull request, and extends a rule that ADR-0031 already made for names in another case.

The rules are as follows.

Declared names:

- The rule of ADR-0031 compares the names in NFC too. A declared table, schema, or column that the database lacks is an error, not a name that waits for a schema change, when its name, with the white space around it trimmed, equals a name of the database once both are in NFC and case is folded.
- For tables and schemas, PostgreSQL normalizes both sides with `normalize(..., 'NFC')` in the one query of ADR-0031. It normalizes only in a database whose encoding is `UTF8`: in another one, such as `SQL_ASCII`, the names are compared as before. kortopi normalizes the names of columns itself, in every encoding.
- The error says how the names differ: `white space or case`, `its Unicode normalization form`, or both. For a difference of form, it says in which form each name is written, NFC, NFD, or neither, for the part that differs: the schema, the table, or both.
- For a CSV file whose name differs in its form, the error names what to rename, the file, the directory of the schema, or both, and the way out on a file system that stores names in another form: a SQL file, whose statements name the table. For a SQL file, it says to write the name as the database has it.
- A column of `on_insert` and a column of `key` in `kortopi.toml` get the same error. A column of `key` in another case gets it too, where it said that the table does not have the column.
- With `--no-pending`, such a name gets this error alone, as a name in another case does (ADR-0034).

Other names that the database or the declaration lacks:

- Settings for a table that no file declares are an error (ADR-0022). When a file declares a table whose name differs from it only in its form, the error names that table too, and says to write the name alike in both, as the database has it.
- A schema of `--schema` of a plan or an apply that the declaration lacks gets an error that names a declared schema whose name differs from it only in its form.
- A table of `--table` of an export gets the error of a declared table, and a schema of `--schema` of an export that the database lacks names a schema of the database whose name differs from it only in its form.
- A table of `allow_unplanned_changes` that the database lacks is no error (ADR-0051), but one that differs from a table or a materialized view of the database only in its form is: the setting would not cover that table. Its error is one of a plan with rows to delete, which alone reads the setting. This refines ADR-0051.
- In these places, a name in another case keeps its error, which shows the difference already.

Printing:

- A name that is not in NFC prints in double quotes, with each character that NFC would replace as an escape, as a value does since ADR-0055: in the plan, in the plan as SQL, and in the errors of this record. A name in NFC prints as before.

An export:

- An export writes the names of the database byte for byte, also a name in NFD, and a plan reads the file back as the table on a file system that keeps names as they are written.
- Before it writes a row, an export reads the names that the directories list for the path of each new CSV file whose path is not ASCII alone, with its temporary file, whose name holds the name of the file. When the file system stores a name in another form, the export stops and writes nothing: the error says which table a plan would read, and to export the table with `--format sql`. The name of a SQL file means nothing, and is not checked.
- An existing file or directory whose name differs only in its form from that of a new file, and two tables of one export whose files differ so, are errors as ADR-0028 decided. Their errors now show the escapes of the name that is not in NFC, and say that the names differ only in their form.

This refines ADR-0031, whose rule compares names after white space is trimmed and case is folded: names are now compared in NFC too. It refines ADR-0028, whose rules for the files of an export gain the check of the stored names, and ADR-0051, as above.

### Consequences

- Good, because a file name, a header, or a statement in another form stops the plan of the pull request that adds it, with both names on the screen, instead of a plan that passes and an apply that names a table that looks like an existing one.
- Good, because kortopi writes only to a table whose name it was given: two tables whose names differ only in their form stay two tables.
- Good, because an export never writes a CSV file that a plan reads as another table.
- Bad, because a new table whose name differs from an existing one only in its form cannot be declared until the schema change has created it, unless its schema exists as it is written, as for a name in another case (ADR-0031).
- Bad, because in a database whose encoding is not `UTF8`, such as `SQL_ASCII`, a table or a schema in another form is not found, and still waits for the schema change.
- Bad, because on a file system that stores names in another form than the database holds, a table whose name has such characters can be declared only in a SQL file, and a table without rows not at all, since a SQL file without an `INSERT` declares nothing.
- Bad, because a name that is not in NFC now prints with escapes, also where the database holds it so and nothing is wrong, and a script that reads a plan by the name of a table sees the change.
- Bad, because the lookup of a missing table normalizes the names of the schemas, and of the tables of the schemas that match, and the lookup of a missing table of `allow_unplanned_changes` the names of every table, which is more work for the database when a name is missing.

### Confirmation

- Unit tests in `internal/declaration` confirm the quoting and the forms (`TestQuoteName`, `TestSameNFC`, `TestTableForms`) and the error of `--schema` (`TestOnlySchemasErrors`); in `internal/config`, `TestCheckDeclared` the error of the settings.
- Unit tests in `internal/plan` confirm the errors of a file name, a schema directory, both, a SQL file, a name in another case and form, a column of a header, of `on_insert`, and of `key`, with and without `--no-pending` (`TestBuildNearNamesInAnotherForm`), the error of `allow_unplanned_changes` (`TestBuildUnplanned`), and the printing of names (`TestRender`, `names_not_in_nfc.golden`).
- Unit tests in `internal/export` confirm the errors of `--table`, of declared columns and of a key (`TestRunErrors`), of files whose names differ in their form (`TestRunFileRules`), and of a file system that stores names in the decomposed form (`TestKeptAsWritten`).
- Integration tests against PostgreSQL 15 to 18 in `make check-all`: in `internal/postgres`, `TestNamesInAnotherForm` reads the names in both directions for a table, a schema, both, the schemas of an export, and `allow_unplanned_changes`, and `TestNamesInAnotherFormInSQLASCII` a database in `SQL_ASCII`; in `cmd/kortopi`, `TestNamesInAnotherForm` runs plan, plan with `--no-pending`, apply, and export on a file name, a header, and `--table` in NFD, and plans the export of a table whose name is in NFD.

## Pros and Cons of the Options

### Stop on such a name with an error that shows both names, as on a name in another case

- Good, because the names stay exact, and the error says what to rename.
- Bad, because a file system that stores names in another form cannot hold a CSV file of such a table.

### Match names by their form NFC

- Good, because a CSV file would work on every file system without a rename.
- Bad, because PostgreSQL holds two tables whose names differ only in their form as two tables: a file would write to a table whose name kortopi was not given, and to one of the two when both exist.
- Bad, because two files whose names differ only in their form would declare one table twice.
- Bad, because a header would no longer name the columns exactly as the database does (ADR-0022), and the plan would print a name that neither the file nor the database holds.

### Keep the behavior, and document it

- Good, because nothing changes.
- Bad, because the plan of a pull request passes, and the apply fails on a table that looks like one that exists, with two names on the screen that look the same.

## More Information

- [Unicode Normalization Forms](https://unicode.org/reports/tr15/), for NFC and NFD
- [String functions of PostgreSQL](https://www.postgresql.org/docs/current/functions-string.html), for `normalize`
- The reference for users: [docs/reference/declaration.md](../reference/declaration.md#a-name-in-another-unicode-form), [docs/reference/plan.md](../reference/plan.md), and [docs/reference/export.md](../reference/export.md#the-files)
