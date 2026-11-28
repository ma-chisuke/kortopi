---
status: accepted
date: 2026-11-28
---

# ADR-0055: Tell the cause of an error from what kortopi can read after it

## Context and Problem Statement

An apply runs in one transaction at `REPEATABLE READ` (ADR-0026).
ADR-0026 decided: "When another transaction changes a row that the apply writes after the apply's snapshot, PostgreSQL reports a serialization failure, a deadlock, or, for a concurrent insert of a declared key, a violation of the index of the match key. Each of these is one error that says that another transaction changed the rows and that the apply should run again."
All three ended with the same advice: `another transaction changed the rows while the apply ran, so nothing was written: run the apply again`.

Issue 35 shows a table whose trigger `BEFORE INSERT` writes the code in capitals.
Once the table holds `ABC`, every plan of the declared `abc` shows a row to insert, and every apply fails on the index of the match key with that advice, although no other transaction runs, and running again fails the same way.
Issue 49 shows a deadlock with the application, reported with the same advice, and its detail, which names each process on a line of its own, printed on two lines that each start with `kortopi:`.

Other errors of issue 35 gave advice that a review found untrue in some cases: the advice of a unique key told the user to make it `DEFERRABLE` when it was already, or when a foreign key references it, and to delete with `--allow-delete` in mode `upsert`, which deletes nothing; a refused deletion through `ON DELETE SET DEFAULT` was called a row that is still referenced.
The errors of repeated keys and of NULL in a key named no lines, and the line of a load error was the line that COPY counts, which is not the line of the file in a file of CRLF whose quoted value holds an LF alone.

When a statement of an apply fails, its transaction can read nothing more, and the key that the error names is in the detail of PostgreSQL, whose words depend on the language of the server.
What can kortopi read to tell the causes apart, and what should each error say, so that it is true in every case that leads to it?

## Decision Drivers

- A message names what happened, as far as kortopi knows it, and claims no more.
- Where kortopi cannot tell causes apart, the message names each, with "or", and the step that tells them apart.
- A way out that the message offers is one that the kind of the case allows, and does not contradict another part of the message.
- Nothing is added to a run that does not fail.
- An error of a statement stays on one line.
- The callers that ask whether an error is a concurrent change (`ErrConflict`) still get the same answer.

## Considered Options

- Read what tells the cause after the failure, and read the file again for its lines
- Run each write in a savepoint, and look up the key of the error in the snapshot
- Keep one advice for each kind of error

## Decision Outcome

Chosen option: "Read what tells the cause after the failure, and read the file again for its lines", because the catalogs and the file tell most of what the advice needs, the reads cost nothing in a run that does not fail, and what they cannot tell is named as a cause that kortopi does not rule out.

The rules are as follows.

The errors of a concurrent change:

- A serialization failure keeps its advice: another transaction changed the rows while the apply ran, so nothing was written: run the apply again.
- A deadlock says that the apply and another transaction waited for each other's locks, directly or through other transactions, a deadlock, which PostgreSQL broke by ending the apply, and that the apply should run again.
- After a violation of the index of the match key in an insert, the apply reads whether the table, or a partition of it, has a trigger that fires on the insert. Without one, the error says that another transaction inserted a row with the key of a row to insert after the apply read the table, and to run again. With one, or when the read fails, it also names a trigger of the insert that changed the key of a row to insert to the key of a row that the table holds, and says to check the triggers of the table if a second run fails too: the key is only in the detail of PostgreSQL, so kortopi does not tell the two apart then. In another statement, which writes no key of its own, a trigger comes first, and without one the error is that of a serialization failure.
- All three still unwrap to `ErrConflict`.

The reads after a failure:

- The transaction of a failed statement can read nothing more, and the apply stops on the error, so the apply rolls the transaction back once, and reads the newest catalogs on its connection, as the check of a referenced table after a refused write does (ADR-0047). It reads only what the error needs; when the read fails, the advice names every cause that it cannot rule out.
- The reads run after the rollback, without the settings that the session pins, the `lock_timeout` of `--lock-timeout` among them. So they read the catalogs alone, the partitions of a table by `pg_inherits`, with no function that takes a lock on a table, as `pg_partition_tree` does, and they qualify every operator: a lock that another session holds on the table or a partition of it does not hold them up. A lock on a system catalog can, until their bound of 2 seconds, well under the 5 seconds that the close of an interrupted apply waits (ADR-0043). They run under the context of the apply, so an interrupt ends them at once. When a read is interrupted, fails, or ends at its bound, the advice is that of facts not known, which names every cause that the read would have told apart, and when the interrupt came after the failure, the error of the write is the error of the apply, not the interrupt.
- For a unique key other than the match key, or an exclusion constraint, it reads whether the index is `DEFERRABLE`, and whether a foreign key references it. The advice names, with "or", another declared row that holds the value, a swap of the values of declared rows only for a key that is not `DEFERRABLE`, a row that a later update of the apply changes only when the plan has rows to update, since any update can change a value of a key, also of a column that it does not write, through a generated column, a trigger, or `ON UPDATE CASCADE`, a row that a later deletion deletes only when the plan has rows to delete, a stored row that the mode of the table leaves in place only when the plan counted one, or could not count them, and always a row that another transaction wrote after the apply read the table, with running the apply again as its way out. A value of the key that the declaration does not give is named by where it comes from: `on_insert`, which gives every row to insert the same value; a generated column, whose declared values are the way out; an identity column `GENERATED ALWAYS`, whose sequence is the way out, since a row cannot give it a value; or the default of the column, a constant, or a sequence that is behind the values of the table.
- It offers the ways out that the kind of the key and the mode allow: to match the rows by the key only for a key that can match rows, as the catalogs of the plan hold it, whose columns the declaration names and that are `NOT NULL`; to create the key again as `DEFERRABLE` only for a key that can match rows, which no partial index and no index of an expression is, when no foreign key references it; and `--allow-delete` only in mode `sync`. Whether one fits the rows at hand is for the operator to judge. Of an index of another kind, kortopi does not know the columns, and the advice says to change the value that the rows give the key.
- The violation of a unique key is one of the match key only on the table or a partition of it: an index of another table, which `ON DELETE SET DEFAULT` can write into, can have its name.
- For a foreign key that refuses a deletion, it reads the action `ON DELETE` of the key: with `SET DEFAULT`, the error says that the default refers to a row that does not exist. When the read of the action fails, the advice names both a row that is still referenced and `SET DEFAULT`. NULL that a statement writes into a column of another table than its own, or that a deletion writes, comes from an action of a foreign key, `SET NULL`, or `SET DEFAULT` with a default that is NULL or missing, `ON DELETE` or `ON UPDATE`, or from a trigger: the error says so, and never advises declaring the column or giving it a default. PostgreSQL names no table in the error of a domain that is `NOT NULL`, so in an insert or an update the advice names both a column of the table with the domain, or with a domain over it, and an action of a foreign key or a trigger that wrote NULL into a column of the domain in another table, this one first when no column of the table has the domain. After an interrupt, a reference that a foreign key refused, whose referenced table the check of its storage reads, is reported as the interrupt, as on main, since its advice depends on that check. An update that a foreign key of another table refuses is named as a change of the values that the key references, of a row that is declared.
- The error of a statement of an apply prints the detail and the hint of PostgreSQL on one line: each line break becomes a space.

The lines of the file:

- For an error of the load of a CSV file that names a line, kortopi reads the file again, as COPY reads its records, and names the line of the file on which the record that COPY named ends. A row with fewer fields than the header gets the hint of an empty line only when that record is an empty line outside quotes. LF, CRLF, and a CR alone each end a line, also for the line `\.` before PostgreSQL 18, and a quoted field that the file does not close ends at the last line of the file. When kortopi cannot tell the line of the file, the error names the line that COPY counted, and says so.
- The errors of repeated keys and of NULL in a key name the lines of the rows, from one read of the file for all the keys of the error, only where the file writes each key as the database prints it, and only when the read finds every row that the database counted. A SQL file gets no lines.
- The run keeps the size and the time of modification of each CSV file as the load read it. A file that differs in either when kortopi reads it again gets the line that COPY counted, said to be one, and no lines of keys, since its lines may not be those that the load read. A change that keeps both is not seen, and the lines are those of the new file.

This refines the rule of ADR-0026 quoted above: each of these is one error that says what happened and that the apply should run again, and the error of the match key names a trigger of the write besides another transaction when the table has one.

### Consequences

- Good, because a trigger that rewrites a key, which fails every run, is named in the first error, with what to check, and a table without triggers gets no such advice.
- Good, because a deadlock is called a deadlock, and its detail stays in the line of the error.
- Good, because the ways out that the advice of a unique key offers are those that the kind of the key and the mode allow, and none that they rule out; whether one fits the rows at hand is for the operator to judge.
- Good, because the errors of a load and of the keys name lines of the file, which an editor shows.
- Bad, because a failed write costs a rollback and a query before the error, and a failed load of a CSV file a second read of the file.
- Bad, because the error of the match key on a table with triggers still names a cause that is not the one in most runs, and kortopi does not know which: the second run tells.
- Bad, because a file that another program rewrites with the same size within the same time of modification between the two reads gets the lines of the new file.

### Confirmation

- The unit tests `TestWriteError`, `TestWriteFailure`, `TestUniqueAndExclusionAdvice`, `TestWriteFailureOfACheck`, and `TestDeferredError` in `internal/postgres` pin the advice of each error for each mode and set of facts, and the error of a deadlock on one line.
- The integration tests `TestApplyConcurrentChange`, `TestApplyConcurrentInsertIntoAPartition`, `TestApplyErrors`, and `TestApplyErrorsOfAReference` in `internal/postgres` pin the errors against each version, in `make check-all`: a key that another transaction inserts, with and without a trigger, swaps, declared rows that share a value, a key that is `DEFERRABLE`, mode `upsert`, deletions through `ON DELETE SET DEFAULT`, and references of an update and of a partition.
- `TestApplyErrors` also pins a partial index and an index of an expression, a value of `on_insert` and a default, a key that a foreign key references, `ON DELETE SET NULL` into a column that is `NOT NULL`, an update of a key that a partitioned table references, and an index of another table with the name of the match key. `TestApplyErrors` pins a generated column of a key that a later update changes, a domain that is `NOT NULL` set to NULL by `ON UPDATE SET NULL`, and an identity column `GENERATED ALWAYS` behind the stored values too.
- `TestApplyReadsAfterAFailure` pins five cases: a table whose only trigger is on a partition, which the read finds; a lock that another session holds on the partition, which does not hold the read up; a lock on `pg_catalog.pg_trigger`, which holds it up until `failureReadWait`, after which the advice is that of facts not known, and the same lock with an interrupt during the held read, which ends it at once with the error of the write; and an interrupt before the read. `TestRunApplyFailedBeforeAnInterrupt` in `cmd/kortopi` pins that the error then stays, and `TestChecksReference` which errors wait for the check of a referenced table.
- `TestScanCSVRecords`, `TestCSVErrorEmptyLine`, `TestLoadErrorsCSV`, `TestEndMarkerGuard`, `TestEndMarkerLine`, `TestDiffDuplicateKeys`, and `TestDiffNullKey` pin the lines, among them a file of CRLF with an LF alone inside quotes, a CR alone inside quotes before a line `\.`, a quote that the file does not close, and a file that changed since the load.

## Pros and Cons of the Options

### Read what tells the cause after the failure, and read the file again for its lines

- Good, because no work is added to a run that does not fail.
- Bad, because some causes stay ones that kortopi cannot rule out, and the user tells them apart with a second run.

### Run each write in a savepoint, and look up the key of the error in the snapshot

A write in a savepoint leaves the transaction usable after its error, so kortopi could look up in the snapshot the key that the error names: a key that the snapshot holds came from a trigger.

- Good, because the error of the match key would name the one cause.
- Bad, because the key is only in the detail of PostgreSQL, whose words differ with the language of the server.
- Bad, because a savepoint around every write costs each apply a subtransaction, for an error that most applies never meet.

### Keep one advice for each kind of error

- Good, because nothing changes.
- Bad, because the advice is untrue for a trigger, a key that is `DEFERRABLE`, a mode that deletes nothing, and a default that refers to nothing, and the user acts on it in vain.

## More Information

- [Transaction isolation](https://www.postgresql.org/docs/current/transaction-iso.html), [deadlocks](https://www.postgresql.org/docs/current/explicit-locking.html#LOCKING-DEADLOCKS), and [`COPY`](https://www.postgresql.org/docs/current/sql-copy.html) in the documentation of PostgreSQL
