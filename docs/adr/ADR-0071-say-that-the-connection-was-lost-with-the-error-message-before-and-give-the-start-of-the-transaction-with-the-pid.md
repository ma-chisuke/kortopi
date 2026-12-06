---
status: accepted
date: 2026-12-06
---

# ADR-0071: Say that the connection to the server was lost, with the error message that came before, and give the start of the transaction with the process ID of a session not ended

## Context and Problem Statement

Four issues report what kortopi says when its connection to the server ends before an answer, and when it names a session that may still run.

Issue 174: something between kortopi and the server, such as a connection pooler, can send an error message of severity `ERROR` and close the connection.
The driver of kortopi reads on after the message, for the `ReadyForQuery` that ends every answer, and returns the error of that read in place of the message, such as `unexpected EOF`.
ADR-0070 accepted this as a bad consequence: the message, and its advice, were lost in the answer to every statement without parameters, to a batch, to `COPY`, and to the parse of a statement.

Issue 175: a write of an apply runs as one batch, with the picks of its rows and the settings of the session around the write.
When the batch failed with an error that is no error message, kortopi named the statement after the last result that had come, which, for a batch that the server had not answered yet, was the first pick: `pick the rows to update in table m.status: unexpected EOF`.

Issue 161, item 2: a run whose connection breaks prints the error of the driver alone, as `unexpected EOF` or `conn closed`, and nothing says that the connection was lost, nor where to look.

Issue 176: after an interrupt whose end the server did not confirm, kortopi names the session by its process ID, and says to end it with `pg_cancel_backend` or `pg_terminate_backend` (ADR-0043).
Once the transaction of the run has ended, the process ID can name another session, or, behind a connection pooler in transaction mode, the same server connection in a transaction of another client.
The pages of ADR-0070 said to end the session only while its `xact_start` is before the interrupt, and, for a session `idle in transaction (aborted)`, which shows no `xact_start`, while its `query_start` is.
kortopi does not print the time of the interrupt, and the operator knows it only on the clock of the job, not of the server.

What does kortopi say of a connection that was lost before the answer came, and how does the line of a session not ended tell the session of the run from a later one?

## Decision Drivers

- A message names the cause that kortopi can see, and claims no more (ADR-0056).
- An outcome that is not known never reads as one that changed nothing (ADR-0069).
- What a pipeline reads stays: the exit statuses, the last line, `kortopi: nothing was changed` after a failure before the commit, the first words of the line of a commit whose outcome is not known, and the first words of the line of a session not ended ([the reference for automation](../reference/automation.md)).
- A rule for something between kortopi and the server holds for any such thing, and names none (ADR-0070).
- Every function of kortopi that the driver runs recovers its panics (ADR-0068).
- The tests start PostgreSQL and nothing else (ADR-0019): the stand-in for a connection pooler, and the proxy in front of the server in the tests of the commit, stand for what is between.

## Considered Options

How kortopi gets an error message that the driver lost:

- A watch of the messages of the server under the reader of the driver
- The handler of the driver for each error message
- No error message: say only that the connection was lost

How the line of a session not ended tells the session of the run:

- The start of the transaction, read with the process ID, which `xact_start` must equal
- The time of the interrupt, before which `xact_start` or `query_start` must be
- The ID of the transaction, as `backend_xid` shows it

## Decision Outcome

Chosen options: "A watch of the messages of the server under the reader of the driver", because it tells which error message came last before the connection was lost, and so the one that held the answer in progress, with no change of the driver; and "The start of the transaction, read with the process ID, which `xact_start` must equal", because the start names one transaction of the process, on the clock of the server, so that one statement can check the session and end it at once, and a later transaction of the process, which begins later, fails the check.

The rules are as follows.

The watch:

- The driver builds its reader of the messages of the server on the connection that it reads (`BuildFrontend`). kortopi gives it a reader that passes the bytes on as they came and follows the messages in them: it keeps the last message when that message is an error message, until the first byte of another message comes.
- PostgreSQL ends each answer with a `ReadyForQuery`, so an error message that is the last message when the connection is lost is part of the answer that was in progress, and one that came with the end of its answer is not: the driver returned that one as the error of its statement.
- It keeps an error message of 64 KiB at most. An error message of PostgreSQL holds a few hundred bytes; a longer one is dropped, and counts as no message.
- The driver reads in a goroutine of its own during `COPY ... FROM`, so the reader recovers its panics (ADR-0068).
- kortopi takes the message once, with the close of the connection, for the first error that it takes after the close, so the message goes with the error of one step alone.

The error of a lost connection:

- A step says that the connection to the server was lost when the driver has closed the connection, and the error of the step is the first error that the session takes after the close. That error is no error message of severity `FATAL` or `PANIC`, which says why the session ended; nor the error of a bound of kortopi, of an interrupt, or of a commit given up; nor the error with which the driver refuses a statement on a connection that it had closed before; nor an error of kortopi's own side after which the driver closes the connection itself, as the error of the write of the rows of `COPY ... TO` to the file of an export. The reader of the rows of `COPY ... FROM` needs no such rule: when it fails, the driver ends the copy and keeps the connection open.
- An error message of another severity that the driver returned is the message that came last before the loss when the watch kept the same message, as no byte of another message came after it. The driver returns it for a statement of the extended protocol once the connection has closed before the end of its answer, as its reader of the answer keeps the first error that it met. Every query of kortopi that returns rows runs in the extended protocol, with or without parameters. No step goes on from it as from an answer on a usable session: the read before the commit takes an error message for a refusal of the read, after which it reads again, and a statement on a sequence takes an error message for a failure that leaves the session usable, and a statement that found no row for one on a sequence that another session replaced, only while the connection is open.
- A message whose answer ended is the whole answer of its statement, with its own advice, also when a later statement of the step, whose error the step drops, as a read for the advice of a failed write, found the connection closed. The error of the step stays as it is, and says nothing of that loss: it is true and complete, and no statement of the step depended on the one that found the connection closed.
- kortopi tells that refusal by the error alone: the driver says that it is safe to retry, and it wraps the error of a closed connection with nothing between. The driver also says that some errors are safe to retry after it sent the statement, as the error of the last write of `COPY ... FROM`, so being safe to retry alone does not make an error one of a statement not sent.
- The error follows [the guide to messages](../guides/messages.md): the step, then the error message that came before the loss, in place of the error of the driver, or the error of the driver without a message; then that the connection was lost; and last, where to look. After a message that did not come from PostgreSQL, where to look is the advice of ADR-0070, once:

  ```text
  kortopi: update table m.status: ERROR: query timeout (SQLSTATE 08P01): the connection to the server was lost after this error message, before the end of the answer: the error did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler: read it as an error of that thing, such as one of its limits on the time of a query or on the wait for a server connection of a pool
  ```

  After a message of PostgreSQL, and without one, it is the server, the network, and anything between:

  ```text
  kortopi: update table m.status: conn closed: the connection to the server was lost before the answer came, and no error message said why: look for the cause in the server, in the network, and in anything between kortopi and the server, such as a connection pooler
  ```

- It holds for each step of a plan, an apply, and an export once the session has started: the read of the settings of the session of an apply, the start of a transaction, the steps that read and write the tables, the read before the commit, the commit, and the rollback, and the read of the check after the deletions. An attempt to start a session keeps its own line (ADR-0056).
- A step in a savepoint, as each step of a comparison, the read of an export, and the read before the commit, says it once: the rollback to the savepoint, which the driver does not send on the closed connection, adds no second error. The same holds after a step that ended with a message of severity `FATAL`, after which the driver closes the connection.
- The rollback to a savepoint that the driver sends, after a step that succeeded or failed with an error of its own, can be the statement whose connection was lost. Its error ends the line, after the error of the step, and the message takes the place of the error of the driver in it, so the line keeps the step and the rollback.
- The message is not the answer of a statement for kortopi, also when the driver returned it: no advice of its SQLSTATE follows it, as of a lock timeout.
- An apply before its commit still ends with `kortopi: nothing was changed`.

The commit:

- A message that the watch kept in answer to the commit is the answer of the commit, as a message that the driver returns is, and goes through the judgment of ADR-0069. The connection has closed, so the session cannot ask the server what became of the transaction, and the outcome is not known. The cause names the message, adds that it did not come from PostgreSQL when it did not, and ends with `and then the connection had closed, so the session could not ask the server what became of the transaction`.
- A commit whose connection was lost without a message has an outcome not known, and its cause is the error of a lost connection, above. After the warning that the wait of the commit for a synchronous standby ended, the cause stays the error of the driver alone, as ADR-0056 decided: the warning says why the connection closed.
- An error message with the SQLSTATE `25P02`, of a transaction that had failed before the commit, is a rollback of PostgreSQL, after which nothing was changed, only when it came from PostgreSQL. From something between, it goes through the question of ADR-0069 as any other error message of severity `ERROR`, since its SQLSTATE tells nothing of the transaction (ADR-0070). Before, kortopi took it for a rollback whatever sent it. The read of the ID of the transaction before the commit takes it the same way: from something between, it is an error message that the savepoint of the read contained, after which the read goes on as ADR-0069 decided, while the connection is open.
- A commit that the driver did not send, as it sends nothing on a connection that it had closed before, has an outcome that is known: no byte of it left kortopi, so the transaction cannot commit, and nothing was changed. kortopi tells it as any statement not sent, above. The read right before the commit stops the apply on a connection that has closed, and nothing between the two uses the connection, so no run reaches this commit unless a step before it missed the close: the rule is a guard, so that the outcome stays known then. No step before it said that the connection had closed, so its error says so, and where to look, and the apply ends with `kortopi: nothing was changed`:

  ```text
  kortopi: commit the apply: conn closed: the connection to the server had closed before the commit, so kortopi did not send it: look for the cause in the server, in the network, and in anything between kortopi and the server, such as a connection pooler
  ```

  A commit whose write to the connection failed may have left in part, and goes through the judgment of ADR-0069 as before.

The write:

- A write whose batch fails with an error that is no error message of PostgreSQL names the write as a whole, such as `update table m.status`, as ADR-0070 decided for an error message that did not come from PostgreSQL: the server may hold the results of the statements of a batch until it has run them all, so the results that came do not tell which statement failed.

The line of a session not ended:

- The statement that reads the process ID of the session in its transaction reads `transaction_timestamp()` with it, the start of the transaction, which `pg_stat_activity` shows as `xact_start`. kortopi forgets both together as the transaction ends.
- The line keeps its first words, up to `and end it with`, and gives after them one statement that checks the session and ends it at once, and the same statement with `pg_terminate_backend`:

  ```text
  SELECT pg_cancel_backend(pid) FROM pg_stat_activity WHERE pid = 386 AND xact_start = '2026-12-05 23:05:10.604455+00', or, if it does not end, with the same statement with pg_terminate_backend in place of pg_cancel_backend: the condition on xact_start, when the transaction of the session began, keeps the statement from ending a later transaction of the process, and a statement that returns no row ended nothing
  ```

- The start is in UTC, to the microsecond, with its offset, as PostgreSQL prints a `timestamp with time zone` in the style `ISO` in the time zone UTC, so that the condition holds whatever `TimeZone` and `DateStyle` the session that runs the statement has.
- More than one cause makes the statement return no row, so the line names none of them, and the pages name them all:

  - The session has ended, serves another transaction, or holds no lock after an error outside a savepoint.
  - The role that runs the statement cannot see `xact_start` without the privileges of `pg_read_all_stats`, or of the role of the session.
  - `track_activities` is off for the session. `pg_stat_activity` then shows the session with the `state` `disabled` and no `xact_start` while it holds its locks, so only the process ID names it.

- The line of a session whose process ID kortopi does not know keeps the advice of ADR-0070, and adds that a session `idle in transaction (aborted)` that shows no `xact_start` holds no lock.

Experiments:

- On PostgreSQL 15.20 and 18.7 in containers, `transaction_timestamp()` in a transaction equaled `now()`, and `xact_start` of the row of the session in `pg_stat_activity`, read in the session and from another one.
- A statement that an error or a cancel ended outside a savepoint left the session `idle in transaction (aborted)`, with no `xact_start`, no `backend_xid`, and no lock granted in `pg_locks`. Inside a savepoint, the session was in the same state, and kept its `xact_start`, its `backend_xid`, and its locks.
- A role with `pg_signal_backend` and without `pg_read_all_stats` saw neither `xact_start` nor `state` of a session of another role; with `pg_read_all_stats`, it saw both.
- On PostgreSQL 15.20 and 18.7, a role with `pg_signal_backend` and `pg_read_all_stats` ran the statement of the line, with the start that the session of another role had read with `transaction_timestamp()`, while that session held a lock `idle in transaction`. Between the two versions, the condition found that session under the `TimeZone` `Asia/Tokyo`, `America/Los_Angeles`, `America/St_Johns`, `Pacific/Chatham`, and `UTC`, and the `DateStyle` `SQL, DMY`, `German`, `Postgres, MDY`, `ISO, DMY`, and `ISO, MDY`; a start one microsecond off found none on 18.7. `pg_cancel_backend` returned true and left the session `idle in transaction`, with its lock on 18.7; `pg_terminate_backend` returned true and ended it, and the statement then returned no row. A role with `pg_signal_backend` alone got no row, by the NULL of `xact_start`, and ended nothing.
- With `track_activities` off for the role of the session, by `ALTER ROLE ... SET`, `pg_stat_activity` showed that session with the `state` `disabled` and no `xact_start` while it held its lock, on both versions.
- By hand, the binary for Linux in a container, against PostgreSQL 18.7 in another, on a Docker network of their own: an apply waited for a row that another session held, and `docker network disconnect` cut the client off. Before this change, the apply printed `kortopi: pick the rows to update in table m.status: unexpected EOF` and `kortopi: nothing was changed`, and exited with status 1, 31 seconds after the cut. With it:

  ```text
  kortopi: update table m.status: unexpected EOF: the connection to the server was lost before the answer came, and no error message said why: look for the cause in the server, in the network, and in anything between kortopi and the server, such as a connection pooler
  kortopi: nothing was changed
  ```

  It exited with status 1, 31 seconds after the cut.
- Against a fake server that speaks the protocol, with the driver of kortopi v5.13.0, in tests written for the experiment: an error message of severity `ERROR` that the close of the connection followed reached kortopi in the answer to a statement with parameters, once the statement ran, and was lost in the simple protocol, in the parse of a statement, in a batch, and in `COPY ... TO`. The handler of the driver for each error message saw it in each case.
- Against the fake server of the tests: after a step in a savepoint whose connection was lost, the driver refused the rollback to the savepoint with the error of a statement on a connection that it had closed before, which it says is safe to retry. A `COPY ... FROM` whose rows failed to leave after the statement was sent ended with an error of a write that the driver says is safe to retry too. A connection that closed without a message gave `conn closed`, which the driver says is not safe to retry, and one that closed after a message gave `unexpected EOF`.
- Against the fake server of the tests, in the mode in which kortopi runs the queries of a session, which describes a statement before it runs it: a read of rows without parameters, as the read before the commit, also got the error message after which the connection closed, on a closed connection, and the driver kept the status of the transaction from before the close. A writer of the rows of `COPY ... TO` whose write failed made the driver close the connection, and return the error of the write.
- Against PostgreSQL 15 to 18, an export in CSV, which writes the rows of `COPY ... TO` as they come, to a writer that failed with `no space left on device`, as a full disk does, ended with that error; before this change, the words of a lost connection followed it. An export in SQL ended with the error alone before the change too: the connection stayed open.

Not run: a real connection pooler; a cut of the network during the commit with this change; the watch on Windows; the experiments on `xact_start` by hand on PostgreSQL 16 and 17, which the integration tests of the line cover on 15 to 18.

This refines four records:

- ADR-0043: the line of a session whose end the server did not confirm, with the process ID, gives one statement that ends the session only while its `xact_start` is the start of its transaction.
- ADR-0056: the cause of a commit whose connection closed with no error message is the error of a lost connection, except after the warning that the wait for a synchronous standby ended, where it stays as ADR-0056 decided.
- ADR-0069: an error message that the watch kept is an answer of the commit; an error message with `25P02` skips the question only when it came from PostgreSQL, and the read before the commit takes it for a failed transaction only then; a commit that the driver did not send changed nothing.
- ADR-0070: the bad consequence that an error message of `ERROR` that the close of the connection follows reaches kortopi as `unexpected EOF` no longer holds; the error of a write names the write as a whole for any error that is no error message of PostgreSQL; and the pages no longer take the time of the interrupt, nor `query_start`, for the session to end.

### Consequences

- Good, because the error message of a pooler that closes the connection after it reaches the operator, with the advice of ADR-0070, in each step once the session has started, a step in a savepoint among them.
- Good, because a cut network, a server that went away, and a pooler that closed the connection without a word say that the connection was lost, and where to look, where they said `unexpected EOF` or `conn closed` alone.
- Good, because an error message with `25P02` from something between no longer reads as a commit after which nothing was changed.
- Good, because no step goes on from an error message after which the connection closed: the read before the commit and the statements on the sequences say the loss with the message, where they went on to a statement on the closed connection.
- Good, because an error of kortopi's own side, as a full disk under an export, reads as itself, and a commit that kortopi did not send as one that changed nothing.
- Good, because the line of a session not ended gives one statement that ends the session of the run and no later transaction of the same process, without the clock of the job, and says that a statement that returns no row ended nothing.
- Bad, because the error of the driver no longer ends the line: a script that looked for `unexpected EOF` or `conn closed` at the end finds the advice there, and after an error message, the line holds the message in place of the error of the driver.
- Bad, because the watch rests on the hook of the driver for its reader (`BuildFrontend`), which a later version of the driver could change; the tests of each step pin the result.
- Bad, because kortopi tells a statement that the driver did not send by the shape of an error of the driver, and an error message that answered a statement before the loss by the state of the connection after it, both of which a later version could change; the tests pin them.
- Bad, because a step whose statement got its whole error answer says nothing of a loss of the connection in a later statement of the step whose error it drops.
- Bad, because a message is kept only when it is the last message: a pooler that sent another message after its error message, such as a notice, gives the error without the message.
- Bad, because the watch looks at every byte that the server sends, and copies the bytes of each error message; the cost was not measured.
- Bad, because the line of a session not ended is longer.
- Bad, because a role without the privileges of `pg_read_all_stats`, or of the role of the run, sees no `xact_start` of the session, and a session whose activity the server does not track (`track_activities`) shows none to any role: the statement then returns no row, and only the process ID names the session. The pages say so.
- Bad, because "look for the cause in the server, in the network, and in anything between kortopi and the server" is general: kortopi cannot tell them apart.

### Confirmation

- In `internal/postgres`, `TestMessageWatch` pins the watch over messages that come in pieces, and that only the first step after the close takes the message; `TestLostConnection` the error of a step after an error message of something between and of PostgreSQL, without one, after a message that came with the end of its answer, after a message that the driver returned, of something between, of PostgreSQL, and of `FATAL`, in a savepoint, with and without a message and after `FATAL`, in a step whose error goes on after the message, in a rollback to a savepoint after a step that succeeded and after one that failed, in `COPY ... FROM`, after a last write that failed, and its absence for an error that is not of the connection, for an error of the writer of `COPY ... TO`, for an error message whose answer ended before a later statement lost the connection, with its advice, for an error after the step that lost the connection, and after an interrupt; `TestLostReadBeforeCommit` the read before the commit, also after an error message that answered it, of `25P02` among them; `TestLostSecondReadBeforeCommit` the second read after a refusal of the first; `TestCommitNotSent` a commit that the driver did not send, and the line of a session not ended after an interrupt; `TestCommitWhoseWriteFails` the outcome not known of a commit whose write failed, before any byte left and after some did; `TestSequenceErrorAfterTheConnectionClosed` the read of a sequence that found no row before the rollback to its savepoint lost the connection, and one that an error message and the close ended; `TestCountAfterTheConnectionClosed` the count of the rows that a declaration lacks; `TestLostWrite` the name of a write; `TestLostCommit` the cause of a commit after a message, without one, and after the warning of a standby; `TestCommitOutcome` the question after `25P02` from something between, and `TestReadBeforeTheCommitAfter25P02` the read before the commit after it; `TestNotEnded` and `TestBeginForgetsTheProcessID` the line and the start.
- Against each version of PostgreSQL, `TestInterruptWithoutAnAnswer`, `TestInterruptDuringTheCheck`, and `TestInterruptAsTheCheckClosesItsSession` pin the line; the first two end the session with the statement of the line, with `pg_terminate_backend`, and the third finds the session in `pg_stat_activity` by its condition while the transaction is open; `TestApplyCommitWhoseStandbyWaitEnds` pins the cause after the warning; `TestExportWhoseWriteFails` the error of an export whose write fails.
- In `cmd/kortopi`, through the stand-in, `TestLimitsOfAPooler` pins the whole output after a limit on a query that ends it with `ERROR` and the close, and with the close alone, and `TestLimitOfAPoolerInASavepoint` that of a plan and an apply whose first step in a savepoint the limit ends; through the proxy, `TestCommitQuestionThroughAPooler` pins the outcome not known of a commit whose connection was lost after a message and without one; `TestApplyWhoseSessionEndsDuringTheWaitForAStandby` pins the cause after the warning; `TestEveryGoroutineRecovers` checks that the reader recovers its panics.

## Pros and Cons of the Options

### A watch of the messages of the server under the reader of the driver

- Good, because it knows which message came last, and whether its answer had ended, as the protocol frames each message.
- Good, because it needs no change of the driver.
- Bad, because it follows the framing of the protocol a second time, beside the driver.

### The handler of the driver for each error message

- Good, because the driver calls it for every error message, in each case of the experiments.
- Bad, because it sees no other message, so it cannot tell a message whose answer ended from one that was lost, nor a message of an earlier statement from one of the statement that failed.
- Bad, because its default closes the connection after a `FATAL`, which a handler of kortopi would have to do again.

### No error message: say only that the connection was lost

- Good, because it is the simplest.
- Bad, because the message of a pooler, the cause that the operator needs, stays lost.

### The start of the transaction, read with the process ID, which `xact_start` must equal

- Good, because both come from the server, in one statement.
- Good, because it names one transaction of the process: a later transaction of the process, as behind a connection pooler, has a later start.
- Good, because one statement checks the session and ends it, with nothing between the check and the end.
- Bad, because a role that cannot see `xact_start` of the session cannot use it, nor anyone for a session whose activity the server does not track.

### The time of the interrupt, before which `xact_start` or `query_start` must be

- Good, because it needs nothing more from the server.
- Bad, because the time of the interrupt is on the clock of the job, not of the server, and kortopi does not print it.
- Bad, because the rule of the pages of ADR-0070 for a session `idle in transaction (aborted)` that shows no `xact_start`, by its `query_start`, sends the operator to end a session that holds no lock of the run: an error outside a savepoint leaves the session with no `xact_start` and no lock. An error inside a savepoint leaves it in the same state with its `xact_start` and its locks, so the rule by `xact_start` covers it. The equality with the start serves both cases with no rule on the state: it ends the session in the second, and finds nothing to end in the first.

### The ID of the transaction, as `backend_xid` shows it

- Good, because it names one transaction on the run of the server.
- Bad, because a transaction gets an ID only at its first write, so a plan, an export, and an apply before its writes have none, and PostgreSQL clears it once a statement outside a savepoint fails.

## More Information

- Issues 161, item 2, 174, 175, and 176.
- ADR-0019, ADR-0043, ADR-0056, ADR-0068, ADR-0069, ADR-0070.
- The documentation of PostgreSQL on [`pg_stat_activity`](https://www.postgresql.org/docs/current/monitoring-stats.html#MONITORING-PG-STAT-ACTIVITY-VIEW) and on the [message flow](https://www.postgresql.org/docs/current/protocol-flow.html) of the protocol.
