---
status: accepted
date: 2026-12-17
---

# ADR-0083: Name in the advice of an error every cause that is left, and no step that kortopi refuses or that cannot help

## Context and Problem Statement

Four errors gave advice that left out the cause, named a step that kortopi refuses or that cannot help, or took a run for each part of a mistake.

- NULL that an insert or an update wrote into a `NOT NULL` column of its own table got this advice (issue 92):

  ```text
  column "label" gets no value: declare the column, or give it a default
  ```

  A plan stops before that on a declared NULL in a `NOT NULL` column, and on a `NOT NULL` column without a default that neither the declaration nor `on_insert` names (ADR-0026). So where the apply comes to the statement, the declared values are not the cause, and declaring the column cannot help. The NULL comes from a trigger, from `ON UPDATE SET NULL` or `SET DEFAULT` of a foreign key of the table to itself, or, in a column that nothing names, from a default that gives NULL. ADR-0055 says so for NULL in another table, and not for the table itself.
- A declared column that the table lacks stopped an apply with this error (issue 159):

  ```text
  table catalog.plans has no column "legacy_flag" yet: apply the schema change first, and then the rows
  ```

  kortopi cannot tell a column that a schema change will add from one that the schema dropped, and for a dropped column, there is no schema change to apply.
- A date that PostgreSQL could read in another date order, such as `14/07/2026`, gave this hint of PostgreSQL (issue 159):

  ```text
  Perhaps you need a different "DateStyle" setting.
  ```

  kortopi pins `DateStyle` to `ISO, MDY` (ADR-0023), refuses a `SET` of another date order in a SQL file (ADR-0058, ADR-0066), and a CSV file cannot set it. The hint named a step that kortopi refuses.
- Declared rows in the way of a cascade were reported one level per run (issue 159): the walk of ADR-0039 does not go on from a declared row in the way. For a declared subtree under a row to delete, such as categories that reference each other with `ON DELETE CASCADE`, each run named the next level, and the operator removed the rows one level per run.

How does an error find the causes that are left, and name only steps that can help?

## Decision Drivers

- An error names no cause that was not established. Where two causes cannot be told apart, it names both and the step that tells them apart (ADR-0055).
- Advice names no step that kortopi refuses, and none that cannot help.
- One run reports every mistake that it can find, all of them together (ADR-0026).
- The phrases of the causes and of the advice follow ADR-0082 and the [guide](../guides/messages.md).
- A read that explains an error never hides the error when the read fails, and an apply that commits sends no more round trips (ADR-0055, ADR-0082).
- An error of PostgreSQL is told by what PostgreSQL guarantees, its code and its routine, and not by its words, which the server translates (ADR-0056).

## Considered Options

- Rule out what the plan and the catalogs rule out, and name each cause that is left with its step
- Name every cause that can give each error, in one fixed text for the error
- Keep the errors, and list the cases as known limits

## Decision Outcome

Chosen option: "Rule out what the plan and the catalogs rule out, and name each cause that is left with its step", because the plan checks the declared values before any write, the catalogs say which foreign keys can write a column, and each cause that is left has a step of its own.

NULL in a column of the table itself:

- An insert or an update that fails with SQLSTATE `23502`, `not_null_violation`, on a column of the table that it writes, or with no table in the error, gets advice that names the causes that are left, with "or", and the step for each:

  ```text
  kortopi: insert into table app.rooms: null value in column "label" of relation "rooms" violates not-null constraint (detail: Failing row contains (1, null).): the insert wrote NULL into column "label" of table app.rooms, which does not allow it, through a trigger of the insert, since each row to insert gives the column a value: find the trigger among those that the plan names, and change it
  ```

- The causes come from what the apply knows:
  - A generated column: its expression, from the other values of the row. The advice says to change the declared values that the expression reads, or the expression, and then to find a trigger that writes those values.
  - An insert whose rows give the column a value, declared or from `on_insert`: a trigger of the insert, alone. A plan stops on a declared NULL, and a value of `on_insert` is never NULL (ADR-0035).
  - An insert that names the column nowhere:

    ```text
    the default of the column or of its domain, since neither the declaration nor on_insert names the column, or through a trigger of the insert
    ```

    A plan stops on such a column without a default (ADR-0026), so it has one. The advice says to declare the column, give it a value in `on_insert`, or give it a default that is not NULL in the schema; and if it stops again, to find the trigger.
  - An update: it sets the compared columns to the declared values, which the plan checks. After the failure, the apply reads the foreign keys of the table to itself, those of its partitions included, whose action `ON UPDATE SET NULL` or `SET DEFAULT` sets the column, and whose triggers fire for a session of `origin`. Each key that the read finds is named, with a trigger of the update after it:

    ```text
    kortopi: update table app.categories: null value in column "parent_code" of relation "categories" violates not-null constraint (detail: Failing row contains (2, novels, null).): the update wrote NULL into column "parent_code" of table app.categories, which does not allow it, through ON UPDATE SET NULL of foreign key "categories_parent_code_fkey" of the table to itself, in a row that references a row to update, or through a trigger of the update: change or remove the rows that reference the rows to update first, or declare those rows with the values that they reference; if it stops again, find the trigger among those that the plan names, and change it
    ```

    `SET DEFAULT` reads:

    ```text
    ON UPDATE SET DEFAULT of foreign key "<name>" of the table to itself, with a default that is NULL or missing
    ```

    Where the read finds no key, the cause is a trigger of the update, alone:

    ```text
    through a trigger of the update, since the update writes no NULL itself, and no foreign key of the table to itself sets the column ON UPDATE
    ```

- The read is a read after a failure of ADR-0055: after the rollback, outside the transaction, with every operator qualified, within its bound. Where it fails, or an interrupt ends it, the advice names a foreign key of the table to itself as a cause that kortopi could not rule out, as below. An insert reads nothing: what the plan holds tells its causes.

  ```text
  through an action of a foreign key of the table to itself that references a row to update, ON UPDATE SET NULL, or SET DEFAULT with a default that is NULL or missing, or through a trigger of the update
  ```

- The advice points at the trigger lines of the plan (ADR-0081): `find the trigger among those that the plan names, and change it`. kortopi cannot read which trigger wrote the NULL.

A declared column that the table lacks:

- An apply stops on it, as before. Its error names the file, and both ways out:

  ```text
  kortopi: data/catalog/plans.csv: table catalog.plans has no column "legacy_flag": apply the schema change that adds the column first, and then the rows, or remove the column from the file, if the schema dropped it
  kortopi: nothing was changed
  ```

- A column of `on_insert` that the table lacks gets the same, with `on_insert` as the place to remove it from:

  ```text
  kortopi: data/kortopi.toml: on_insert of table facility.rooms names column "floor", which the table does not have: apply the schema change that adds the column first, and then the rows, or remove the column from on_insert, if the schema dropped it
  ```

- The line of the plan stays `column <name>: known after the schema is applied`. ADR-0024 decides its words, and ADR-0016, ADR-0034, and ADR-0035 build on them: the plan passes, and the line marks a column that it does not compare. The error of the apply, which stops, gives the ways out.
- A table that the database lacks keeps its error. A SQL file can declare several tables, so the removal of a table is not a step that one sentence can give.

A date in another date order:

- An error of PostgreSQL with SQLSTATE `22008`, `datetime_field_overflow`, from the routine `DateTimeParseError`, that has a hint, gets the hint of kortopi in place of the hint of PostgreSQL. It does so for a CSV file, a SQL file, and a value of `on_insert`:

  ```text
  kortopi: data/ref/holidays.csv:2: column "day": date/time field value out of range: "14/07/2026" (hint: kortopi reads dates in the date order MDY, as 11/19/2026 for November 19, and a file cannot set another order: write dates as YYYY-MM-DD)
  ```

- PostgreSQL 15 to 18 give that routine a hint only for a month or a day out of range in the date order of the session, as a day after 12 in the place of the month, which the date order decides. The code and the routine are the same in every language of the messages, so the match does not read the translated words. A date that is out of range in any order, as `2026-02-30`, gets no hint from PostgreSQL, and its error stays as it is.

Declared rows in the way:

- The walk of the deletions goes on from a stored declared row that a cascade would delete, as it goes on from a row that the cascade deletes. A row that references such a row is in the way when it is declared, as below a row that the cascade deletes, through `ON DELETE CASCADE`, `SET NULL`, or `SET DEFAULT`; and so on, to the end of the tree.
- The rows in the way through one foreign key, in one declared table, make one error, from every level and from the deletions of every table. It names up to five rows and counts the others, as before. A row that references a declared row in the way says so:

  ```text
  kortopi: data/m/node.csv: declared rows of table m.node reference rows that the deletions remove, through foreign key "node_parent_id_fkey" (parent_id) to table m.node, so ON DELETE CASCADE would delete them too, and the declaration contradicts itself: id=3 references id=2 and id=4 references id=3 (a declared row that ON DELETE CASCADE deletes): remove these rows from the declaration too, or point them at rows that stay
  ```

- A declared row in the way stops a plan and an apply before any write (ADR-0039), so the rows that the walk reaches beyond it count in no total that a run prints or checks.
- The walk sends more statements only for a foreign key through which a stored declared row is in the way of a cascade: one statement that keeps those rows, and the statements of the levels beyond them. A walk that finds no such row sends what it sent before.

Advice of two steps in order:

- Where advice gives a step, and a second step for the case that the first does not help, the second follows the first after `; if it stops again,`, inside the last part of the message, as the advice of NULL in the table of an update above does:

  ```text
  change or remove the rows that reference the rows to update first, or declare those rows with the values that they reference; if it stops again, find the trigger among those that the plan names, and change it
  ```

- The errors of ADR-0063 and ADR-0082 that cannot tell another session from the transaction have this form too: `run the apply again, and make schema changes before an apply, not while it runs; if it stops again, find what ...`.
- A semicolon stands nowhere else in a message: colons separate the parts, and "or" or "and" joins the steps of one part, as the [guide](../guides/messages.md) says. The guide holds this rule, with an example.

This refines ADR-0025:

- In the consequences: "Good, because an error of PostgreSQL reaches the user with its detail, its hint, and a line of the file computed from its position." An error of a date in another date order reaches the user with the hint of kortopi in place of the hint of PostgreSQL, as above.

This refines ADR-0026:

- Rule 3: "A declared table or column that the database does not have yet is an error of the apply, for all of them at once: the schema change must be applied first (ADR-0016, ADR-0007)." This holds for a table. For a column, the error names both ways out: the schema change that adds the column, or the removal of the column from the file, or from `on_insert`, if the schema dropped it.

This refines ADR-0039:

- "The walk does not go on from such a row." The walk goes on from a stored declared row that a cascade would delete, as above. It still does not go on from a declared row whose declared column `SET NULL` or `SET DEFAULT` would set, as from no changed row, nor from a row to insert, which the deletions find in no table.

### Consequences

- Good, because NULL in a column of the table itself names the trigger, the foreign key of the table to itself, or the default, and no longer says to declare a column that the declaration names.
- Good, because the error of a declared column that the table lacks says what to do for a column that the schema dropped too.
- Good, because a date in another date order gets a step that kortopi accepts.
- Good, because one plan names every declared row in the way of a cascade, at every level, in one error for each foreign key and declared table.
- Good, because an apply that commits sends nothing more: the read of the foreign keys of the table to itself follows a failed update, and the walk sends more statements only where a declared row is in the way, which stops the run.
- Good, because advice of two steps in order reads alike in every error, and the second step begins where the semicolon stands.
- Bad, because the advice names the triggers of the plan as a group: kortopi cannot read which trigger wrote the NULL.
- Bad, because the advice of an identity column that nothing names still names its default among the causes, which never gives NULL: the catalogs that a run reads fold an identity column in with a default.
- Bad, because NULL that a constraint trigger deferred to the commit writes keeps the advice to declare the column or give it a default, at the commit and in the check of the deferred constraints before the moves of the sequences, a known limit.
- Bad, because a row to insert that references a row to insert in the way is not named in the same run: the deletions find no row to insert in a table. When the first is removed, the second gets the error of its foreign key.
- Bad, because the line of the plan for a column that the table lacks still says only that it is known after the schema is applied.
- Bad, because some messages from before this record hold a semicolon in another place, as the advice of a deletion whose foreign key may be `ON DELETE SET DEFAULT` joins its two causes with `; or`, and keep it until they change.
- Bad, because the output changes: the advice of NULL in a column of the table itself, the error of a column that the table lacks, the hint of a date in another date order, and the error of declared rows in the way read differently, and the last can hold more rows.

### Confirmation

- Unit tests in `internal/postgres`: `TestOwnNullAdvice` holds every branch of the causes of NULL in a column of the table itself, the read that failed included. `TestDateOrderHint` holds the hint of a CSV file, of a SQL file, and of a value of `on_insert`, with an English and a Japanese hint of PostgreSQL, and the error as it is without a hint, from another routine, and with another code.
- The unit tests `TestOwnNullAdvice`, `TestReachableChange`, and `TestTransactionFindings` in `internal/postgres` hold the advice of two steps in order, in the whole text of each error.
- Unit tests in `internal/apply` and `internal/plan`: `TestRun` holds the errors of a column that the table lacks, and `TestBuildConflicts` the words of a row that references a declared row in the way.
- Integration tests against PostgreSQL 15 to 18 in `make check-all`, which compare the whole text of each error:
  - `TestApplyNamesTheCausesOfNullInItsOwnTable` in `internal/postgres` holds the three cases of issue 92, a trigger of an insert, a trigger of an update, and `ON UPDATE SET NULL` of a foreign key of the table to itself, and the same key on a partitioned table, and a default that gives NULL, and checks that nothing was changed.
  - `TestDateInAnotherOrderGetsTheHintOfKortopi` in `internal/postgres` holds a CSV file, a SQL file, and a value of `on_insert`, and a date that no order reads.
  - `TestEffectsNameEveryDeclaredRowInTheWay` in `internal/postgres` holds the subtree of issue 159, a deeper one that the error cuts at five rows, and a subtree across tables with `SET NULL` at its end. `TestEffectsOfRowsThatThePlanChanges` holds a row in the way below another.
  - `TestApplyCommand`, `TestOnInsertMistakes`, and `TestDeclaredRowsInTheWay` in `cmd/kortopi` hold the output of the command.

## Pros and Cons of the Options

### Rule out what the plan and the catalogs rule out, and name each cause that is left with its step

- Good, because each cause that the error names is one that kortopi could not rule out, and each step can help.
- Good, because the checks of the plan and the catalogs that a run reads already tell most causes apart, and the one read more follows a failure.
- Bad, because the code of each error knows what the plan checks, and a change of the plan can make a branch wrong. The tests compare the whole text of each case.

### Name every cause that can give each error, in one fixed text for the error

- Good, because one text needs no read and no branch.
- Bad, because the text names causes that the plan rules out, such as a declared NULL, and steps that cannot help, which the guide and ADR-0055 rule out.
- Bad, because it gives no answer to the walk that stops at a declared row in the way.

### Keep the errors, and list the cases as known limits

- Good, because nothing changes.
- Bad, because the errors keep sending the operator to a step that kortopi refuses or that cannot help, and to one run for each level of a tree.

## More Information

- [PostgreSQL Error Codes](https://www.postgresql.org/docs/current/errcodes-appendix.html), for `23502` and `22008`
- [Date/Time Input Interpretation](https://www.postgresql.org/docs/current/datetime-input-rules.html), for the fields of a date and the date order
- [pg_constraint](https://www.postgresql.org/docs/current/catalog-pg-constraint.html) and [pg_trigger](https://www.postgresql.org/docs/current/catalog-pg-trigger.html), which the read of the foreign keys of the table to itself reads
- The reference for users: [docs/reference/apply.md](../reference/apply.md#common-errors) and [docs/reference/declaration.md](../reference/declaration.md#common-mistakes)
