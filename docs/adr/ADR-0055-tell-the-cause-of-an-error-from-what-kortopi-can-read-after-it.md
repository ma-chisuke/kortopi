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
- A way out that the message offers works in the case at hand, and does not contradict another part of the message.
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
- For a unique key other than the match key, or an exclusion constraint, it reads whether the index is `DEFERRABLE`, and whether a foreign key references it. The advice names, with "or", another declared row that holds the value, a swap of the values of declared rows only for a key that is not `DEFERRABLE`, the rows that a later statement of the apply changes, and the rows that the mode of the table leaves in place. It offers to create the key again as `DEFERRABLE` only when the key is not and no foreign key references it, never together with a match by that key in an update, and `--allow-delete` only in mode `sync`.
- For a foreign key that refuses a deletion, it reads the action `ON DELETE` of the key: with `SET DEFAULT`, the error says that the default refers to a row that does not exist.
- The error of a statement of an apply prints the detail and the hint of PostgreSQL on one line: each line break becomes a space.

The lines of the file:

- For an error of the load of a CSV file that names a line, kortopi reads the file again, as COPY reads its records, and names the line of the file on which the record that COPY named ends. A row with fewer fields than the header gets the hint of an empty line only when that record is an empty line outside quotes.
- The errors of repeated keys and of NULL in a key name the lines of the rows, from one read of the file for all the keys of the error, only where the file writes each key as the database prints it, and only when the read finds every row that the database counted. A SQL file gets no lines.
- The run keeps the size and the time of modification of each CSV file as the load read it. A file that differs in either when kortopi reads it again gets the line that COPY counted, and no lines of keys, since its lines may not be those that the load read. A change that keeps both is not seen, and the lines are those of the new file.

This refines the rule of ADR-0026 quoted above: each of these is one error that says what happened and that the apply should run again, and the error of the match key names a trigger of the write besides another transaction when the table has one.

### Consequences

- Good, because a trigger that rewrites a key, which fails every run, is named in the first error, with what to check, and a table without triggers gets no such advice.
- Good, because a deadlock is called a deadlock, and its detail stays in the line of the error.
- Good, because each way out that the advice of a unique key offers works for the key and the mode at hand.
- Good, because the errors of a load and of the keys name lines of the file, which an editor shows.
- Bad, because a failed write costs a rollback and a query before the error, and a failed load of a CSV file a second read of the file.
- Bad, because the error of the match key on a table with triggers still names a cause that is not the one in most runs, and kortopi does not know which: the second run tells.
- Bad, because a file that another program rewrites with the same size within the same time of modification between the two reads gets the lines of the new file.

### Confirmation

- The unit tests `TestWriteError`, `TestWriteFailure`, `TestUniqueAndExclusionAdvice`, `TestWriteFailureOfACheck`, and `TestDeferredError` in `internal/postgres` pin the advice of each error for each mode and set of facts, and the error of a deadlock on one line.
- The integration tests `TestApplyConcurrentChange`, `TestApplyConcurrentInsertIntoAPartition`, `TestApplyErrors`, and `TestApplyErrorsOfAReference` in `internal/postgres` pin the errors against each version, in `make check-all`: a key that another transaction inserts, with and without a trigger, swaps, declared rows that share a value, a key that is `DEFERRABLE`, mode `upsert`, deletions through `ON DELETE SET DEFAULT`, and references of an update and of a partition.
- `TestScanCSVRecords`, `TestCSVErrorEmptyLine`, `TestLoadErrorsCSV`, `TestDiffDuplicateKeys`, and `TestDiffNullKey` pin the lines, among them a file of CRLF with an LF alone inside quotes, and a file that changed since the load.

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
