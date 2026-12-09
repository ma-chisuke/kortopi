---
status: accepted
date: 2026-12-10
---

# ADR-0077: Leave out the error of a statement that kortopi did not send after an interrupt, and end an interrupted export with its outcome

## Context and Problem Statement

Issue 191: an export that an interrupt stopped while its read of a table waited for a lock printed a line more than the interrupt, the error of the read, and the outcome:

```text
kortopi: interrupted: the export was stopped
kortopi: export table m.status into data/m/status.csv: read the rows of table m.status: ERROR: canceling statement due to user request (SQLSTATE 57014)
kortopi: roll back to the savepoint: timeout: context already done: context canceled
kortopi: no file was written
```

The read runs in a savepoint.
After the read failed, the session rolled back to the savepoint under the context of the run, which the interrupt had cancelled.
The driver did not send the rollback: it checks the context of a call as it takes the connection, before it sends the messages of the call, and refuses a call under a context that is done.
Its refusal joined the error of the read, and said nothing that the line of the interrupt does not, in words that read as a timeout of their own.

ADR-0071 left out that rollback when the driver refuses it on a connection that had closed: "A step in a savepoint, as each step of a comparison, the read of an export, and the read before the commit, says it once: the rollback to the savepoint, which the driver does not send on the closed connection, adds no second error."
It tells that refusal by the shape of the error: "kortopi tells that refusal by the error alone: the driver says that it is safe to retry, and it wraps the error of a closed connection with nothing between."
Nothing did the same for a context that an interrupt cancelled.

The same refusal was the whole error of an export when the interrupt came between two requests of kortopi to the server, before the next one: the start of a savepoint, the read, the release of the savepoint, or the check of the tables after the read, in step 3; the read of the tables of a schema and the reads of the catalogs that describe the tables, in step 2; and the statements that begin the transaction of the session and set its settings, as it opens.
The export then printed the refusal as its cause:

```text
kortopi: interrupted: the export was stopped
kortopi: export table m.nokey into data/m/nokey.csv: start a savepoint: timeout: context already done: context canceled
kortopi: no file was written
```

An export interrupted before its writes ended with its cause, with the line of a session that the server did not confirm ended, or with that refusal; the line that says which files were written, the outcome, came only after a failure in the writes or the moves.
ADR-0043 keeps "the lines of a plan and of an export as before" after an interrupt, and ADR-0076 gives the line of an interrupt only to a failure before step 4, in which the files move into place.
After an interrupt, a plan and an apply replace their cause with their own line, and keep the line of a session not ended (ADR-0043); the error of a step that failed before the interrupt came stays (ADR-0055), and so does, in an apply, the error of a commit that had started, which an interrupt does not stop (ADR-0043).

What does an export print after an interrupt that came before a statement that kortopi then did not send, and what is its last line?

## Decision Drivers

- A message says what happened, and claims no more than kortopi knows (ADR-0056). A line that only repeats another is noise, and one that says `timeout` where no timeout came misleads.
- The error of a statement that ran, and that the cancel of the interrupt ended, says where the export stopped: which read waited for a lock. It stays (ADR-0043). The error of a step that failed before the interrupt came stays its own (ADR-0055).
- The last line of a failed run says its outcome (ADR-0065). After the line of an interrupt, a reader looks there for what the export left.
- kortopi tells a refusal of the driver by the shape of its error, not by its text (ADR-0071).
- A plan and an apply keep their lines: this decision is about an export.

## Considered Options

- Replace the cause with the line of the interrupt, as a plan and an apply do
- Reword the refusal
- Leave out the error of a statement not sent
- Keep printing the refusal

## Decision Outcome

Chosen option: "Leave out the error of a statement not sent", because that error says only that the run stopped, which the line of the interrupt says, while the error of a statement that ran says where the export stopped, and a mistake that the export found says what to correct.

The rules are as follows.

What "not sent" means:

- The driver checks the context of each call as it takes the connection, before it sends the messages of the call. Under a context that an interrupt cancelled, it refuses the call with an error that says that it is safe to retry, and whose chain holds an error that wraps `context.Canceled` itself, with nothing between.
  kortopi tells such a refusal by that shape alone, following the chain of the error and not the errors that it joins, which are of other statements, as ADR-0071 tells a refusal on a connection that had closed.
- What the driver did not send is the call that the error is of: a statement, or, for a query of the session, which the driver prepares in a round trip of its own first and executes in a second, the execution. The preparation, which can take a lock on a table, can have run, and so can the statements of the step before the call. Nothing of the call reached the server, and no cancel ended it.
- The begin of a transaction that finds the context done sends nothing, and kortopi gives its error the same shape, so that the same test finds it.
  The bound of the opening of the second connection of an apply (ADR-0070), which is not an interrupt, can also leave that context done just after the connection, before the begin, which then sends nothing either. Its error is not marked, and the error of that connection now says that the connection took the whole bound, so the start of its transaction was not sent, as when the driver refuses the begin, where it said that the start got no answer.
- Being safe to retry is not enough: the driver also says it of errors after it sent a statement, as ADR-0071 says of the last write of `COPY ... FROM`. And a statement that was sent, and whose wait for its answer the interrupt ended, fails with `context.Canceled` and no error that says that it is safe to retry.
- A context whose deadline passed is not an interrupt: it is a bound of kortopi, after which a run can go on. When such a bound kept the rollback to a savepoint from being sent, the transaction stays inside the savepoint of the failed step, and the error of the rollback says why the next statement fails. Only a context that was cancelled counts.

The rollback to a savepoint:

- After a step in a savepoint that failed, a rollback to the savepoint that the driver refused under a context that an interrupt cancelled adds no second error: the error of the step alone is the error, as after a connection that had closed (ADR-0071).
  The run stops, the session sends nothing more under that context, and the close rolls the whole transaction back under a context of its own (ADR-0043), so the savepoint that stays leaves nothing behind.
- After a step that succeeded, the refusal is the error of the step, as it is: the caller must not go on as if the rollback had run.

The error of a step:

- After an interrupt, the session marks the error of a step that ended at a call that it did not send: a step of a plan, an apply, or an export, and the opening of a session, which marks it before it joins the line of a session that the server did not confirm ended. The mark leaves the text of the error as it is.
- The error of a step that failed before the interrupt came is not marked (ADR-0055).
- An interrupt during the connection to the server gives the error of the connection, which names each attempt and what stopped it, as `dial error: ... operation was canceled`. It is the error of an attempt that the interrupt stopped, not of a statement, and it stays.

What an export prints after the line of an interrupt:

- It leaves out a marked error. It takes apart the join at the top of the cause, by which the opening or the close of the session adds the line of a session not ended to the cause, and leaves out each part that is marked, whatever the other parts are. A part whose own chain joins the mark to other errors, as the error of a step that wraps a join of errors, stays whole.
- The error of a statement that the cancel ended stays, and so do a mistake that the export found, the error of the connection, and the error of a step that failed before the interrupt.
- The last line is always the outcome. The line of an interrupt comes only for a failure before step 4, before any file is in place, so the last line is then `kortopi: no file was written`, also when the interrupt came before the export began to write: as it read `kortopi.toml` and the files of the data directory, or in step 2.
- The order is: the line of the interrupt; the cause, when one is left; the line of a session that the server did not confirm ended, when it did not; the outcome.

| The interrupt came | Standard error, after the notes |
|---|---|
| during a statement, which the cancel ended | `kortopi: interrupted: the export was stopped`, the error of the statement, and `kortopi: no file was written` |
| between two requests to the server, in step 2 or 3, or as the session opened | `kortopi: interrupted: the export was stopped` and `kortopi: no file was written` |
| as kortopi connected | `kortopi: interrupted: the export was stopped`, the error of the connection, and `kortopi: no file was written` |
| in step 1 or 2, which found a mistake in `kortopi.toml`, the files, or the tables | `kortopi: interrupted: the export was stopped`, the mistake, and `kortopi: no file was written` |
| in any of these, and the server did not confirm the end of the session | the line of the session not ended before `kortopi: no file was written` |
| in step 4, where a move or a write to standard output failed | no line of an interrupt: the error and the line that says which files were written (ADR-0076) |
| in step 4, after which every file moved, and the close failed | no line of an interrupt: the error of the close alone (ADR-0076) |
| in step 4, after which every file moved, and the close succeeded | nothing, and status 0 |

An export that fails in step 1 or 2 without an interrupt keeps its lines: its error, and no line of the outcome.
A plan and an apply do not change: after an interrupt they replace their cause with their own line, but for the error of a step that failed before the interrupt and that of a commit of an apply that had started, and keep the line of a session not ended (ADR-0043, ADR-0055).

This refines three records:

- ADR-0043, in "and the lines of a plan and of an export as before": after an interrupt, the lines of an export leave out the error of a statement not sent, and end with the outcome also before its writes.
- ADR-0071, in "kortopi tells that refusal by the error alone: the driver says that it is safe to retry, and it wraps the error of a closed connection with nothing between": the twin refusal, under a context that an interrupt cancelled, wraps `context.Canceled` instead, and kortopi tells it the same way.
- ADR-0071, in "the rollback to the savepoint, which the driver does not send on the closed connection, adds no second error": nor does a rollback that the driver does not send under a context that an interrupt cancelled.

ADR-0065 holds: the last line says the outcome, and an export that an interrupt stopped, which prints the line of the interrupt, now has one in every case.
ADR-0076 holds as it is.

### Consequences

- Good, because an export that an interrupt stopped prints the line of the interrupt, what the interrupt met, and the outcome, and no line that only repeats the interrupt or says that a timeout came.
- Good, because the last line of an export that an interrupt stopped, one that prints the line of the interrupt, always says what it left, whatever step before step 4 the interrupt came in.
- Good, because kortopi tells a call that the driver did not send the same way on a connection that had closed and under a context that an interrupt cancelled.
- Bad, because the test reads the shape of errors of the driver, which the driver does not promise: a driver that wraps them otherwise brings the line back. The tests pin the shape with the errors of the driver itself.
- Bad, because the error no longer says which step the interrupt came before, when no statement ran into it.
- Bad, because the last line after a mistake in `kortopi.toml`, the files, or the tables depends on whether an interrupt came: `kortopi: no file was written` after one, and the mistake without one.

### Confirmation

- In `internal/postgres`, `TestCancelledBefore` pins the shape: the refusal, alone and in the error of a step, and errors that are not one: `context.Canceled` alone, an error that is not safe to retry, an error between, a join, an error that only matches `context.Canceled`, and a passed deadline.
  `TestRollbackAfterAnInterrupt` pins the rollback to a savepoint with the refusals of the driver itself, under a cancelled context and a passed deadline, a rollback that was sent, and a refusal joined to other errors, and that the error after a step that succeeded is the refusal itself.
  `TestExportStepNotSentAfterAnInterrupt` pins, against a fake server, the windows of the reads of an export.
  In step 3, it pins the window before each statement of the read of a table, in CSV and in SQL, the preparation that was answered and the execution that was not sent among them.
  In step 2, it pins the windows before the read of the tables of a schema and before the first read of the catalogs that describe the tables, and at the preparation of each.
  It also pins a read that the cancel ended, in each of these, which is not marked.
  `TestInterruptDuringTheOpening` pins the windows of the opening of a session of an export, with and without the line of a session not ended, a read that the cancel ended, and the connection.
- In `cmd/kortopi`, `TestWithoutUnsent` pins what the export leaves out, and what stays. `TestRunExportInterruptedBeforeTheMoves` pins standard error for an interrupt at each place before step 4: the connection, the opening, the read of the tables, a mistake, and the steps of a read, with and without the line of a session not ended. `TestRunExportAfterTheReads` pins the cases of step 4 (ADR-0076).
- Against PostgreSQL 15 to 18, `TestInterruptedExportCommand` pins the three lines of an export in CSV and in SQL that an interrupt stopped while its read waited for a lock, and `TestExportInterruptedBeforeAStatementCommand` pins the note of a table without a key, the line of the interrupt, and `kortopi: no file was written`, for an interrupt before the first statement of the read.

## Pros and Cons of the Options

### Replace the cause with the line of the interrupt, as a plan and an apply do

- Good, because one rule would hold for every command.
- Bad, because it drops the error of a statement that ran, which says which read waited, and the mistake that the export found, which ADR-0043 keeps for an export.

### Reword the refusal

Such as `start a savepoint: not sent: the export was interrupted`.

- Good, because the error would still say which step the interrupt came before.
- Bad, because the line still says nothing that the line of the interrupt does not, and each step that can meet the refusal would need its words.

### Leave out the error of a statement not sent

- Good, because what is left says what happened, once.
- Bad, because it depends on the shape of errors of the driver, above.

### Keep printing the refusal

- Good, because nothing changes.
- Bad, because the refusal reads as a timeout, and after a statement that ran it is a second line about the same interrupt (issue 191).

## More Information

- Issue 191.
- ADR-0043, ADR-0055, ADR-0056, ADR-0065, ADR-0071, ADR-0076.
- The reference of `kortopi export`: [Output and errors](../reference/export.md#output-and-errors); the reference for automation: [The cause of a failure](../reference/automation.md#the-cause-of-a-failure).
