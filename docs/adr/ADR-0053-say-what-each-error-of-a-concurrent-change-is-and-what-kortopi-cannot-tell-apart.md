---
status: accepted
date: 2026-11-28
---

# ADR-0053: Say what each error of a concurrent change is, and what kortopi cannot tell apart

## Context and Problem Statement

An apply runs in one transaction at `REPEATABLE READ` (ADR-0026).
ADR-0026 decided: "When another transaction changes a row that the apply writes after the apply's snapshot, PostgreSQL reports a serialization failure, a deadlock, or, for a concurrent insert of a declared key, a violation of the index of the match key. Each of these is one error that says that another transaction changed the rows and that the apply should run again."
All three ended with the same advice: `another transaction changed the rows while the apply ran, so nothing was written: run the apply again`.

Issue 35 shows a table whose trigger `BEFORE INSERT` writes the code in capitals.
Once the table holds `ABC`, every plan of the declared `abc` shows a row to insert, and every apply fails on the index of the match key with that advice, although no other transaction runs, and running again fails the same way.
Issue 49 shows a deadlock with the application, reported with the same advice, and its detail, which names each process on a line of its own, printed on two lines that each start with `kortopi:`, so a reader of the last lines saw half of it.

kortopi cannot tell the two causes of a violation of the match key apart: the transaction has failed, so it can no longer read its snapshot, and the key that the error names is in the detail of PostgreSQL, whose words depend on the language of the server.
What should each error say, so that it is true in every case that leads to it?

## Decision Drivers

- A message names what happened, as far as kortopi knows it, and claims no more.
- Where kortopi cannot tell causes apart, the message names each, and the step that tells them apart.
- An error of a statement stays on one line, so that the last lines of standard error hold it whole.
- The callers that ask whether an error is a concurrent change (`ErrConflict`) still get the same answer.

## Considered Options

- Say what each error is, and name both causes of a violation of the match key
- Find the cause of a violation of the match key before the transaction fails
- Keep one advice for the three errors

## Decision Outcome

Chosen option: "Say what each error is, and name both causes of a violation of the match key", because each message is then true, the trigger that fails every run is named, and a second run, which the advice gives first, tells the two causes apart without any work before the writes.

The rules are as follows.

- A serialization failure keeps its advice: another transaction changed the rows while the apply ran, so nothing was written: run the apply again.
- A deadlock says that the apply and another transaction waited for each other's locks, directly or through other transactions, a deadlock, which PostgreSQL broke by ending the apply, and that the apply should run again.
- A violation of the index of the match key in an insert says that another transaction inserted a row with the key of a row to insert after the apply read the table, or that a trigger of the insert changed the key of a row to insert to the key of a row that the table holds, and to run the apply again, and to check the triggers of the table if it fails again. An apply inserts the rows whose keys the table lacked in its snapshot, so these are the two ways in which the key can be there. In another statement, which writes no key of its own, the trigger comes first.
- The error of a statement of an apply prints the detail and the hint of PostgreSQL on one line: each line break becomes a space.
- All three still unwrap to `ErrConflict`.

This refines the rule of ADR-0026 quoted above: each of these is one error that says what happened and that the apply should run again, and the error of the match key names a trigger of the write besides another transaction.

### Consequences

- Good, because a trigger that rewrites a key, which fails every run, is named in the first error, with what to check.
- Good, because a deadlock is called a deadlock, and its detail stays in the line of the error.
- Bad, because the error of the match key is longer, and names a cause that is not the one in most runs.
- Bad, because kortopi still does not know which cause it was: the second run tells.

### Confirmation

- `TestWriteError`, `TestWriteFailure`, and `TestDeferredError` in `internal/postgres` pin the advice of each error, the error of a deadlock on one line, and the error of the match key in an insert and in an update.
- `TestApplyConcurrentChange` in `internal/postgres` pins the error of the match key for a row that another transaction inserts and for a key that a trigger `BEFORE INSERT` changes, on each version, in `make check-all`.

## Pros and Cons of the Options

### Say what each error is, and name both causes of a violation of the match key

- Good, because no work is added before or during the writes.
- Bad, because the user, not kortopi, tells the causes apart, with a second run.

### Find the cause of a violation of the match key before the transaction fails

The write could run in a savepoint, and after the error, kortopi could look up the key that the error names in the snapshot: a key that the snapshot holds came from a trigger.

- Good, because the error would name the one cause.
- Bad, because the key is only in the detail of PostgreSQL, whose words differ with the language of the server.
- Bad, because a savepoint around every write costs each apply a subtransaction, for an error that most applies never meet.

### Keep one advice for the three errors

- Good, because nothing changes.
- Bad, because the advice is untrue for a trigger, and the user runs the apply again without end.
- Bad, because a deadlock looks like a change of rows, and the operator looks for the wrong thing.

## More Information

- [Transaction isolation](https://www.postgresql.org/docs/current/transaction-iso.html) and [deadlocks](https://www.postgresql.org/docs/current/explicit-locking.html#LOCKING-DEADLOCKS) in the documentation of PostgreSQL
