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
- The tests start PostgreSQL and nothing else (ADR-0019): the stand-in for a connection pooler and the proxy in front of the commit stand for what is between.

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

Chosen options: "A watch of the messages of the server under the reader of the driver", because it tells which error message came last before the connection was lost, and so the one that held the answer in progress, with no change of the driver; and "The start of the transaction, read with the process ID, which `xact_start` must equal", because a session holds the locks of the transaction, or runs a statement of it, only while `pg_stat_activity` shows that start, as the experiments below found, and the start is read on the clock of the server.

The rules are as follows.

The watch:

- The driver builds its reader of the messages of the server on the connection that it reads (`BuildFrontend`). kortopi gives it a reader that passes the bytes on as they came and follows the messages in them: it keeps the last message when that message is an error message, until the first byte of another message comes.
- PostgreSQL ends each answer with a `ReadyForQuery`, so an error message that is the last message when the connection is lost is part of the answer that was in progress, and one that came with the end of its answer is not: the driver returned that one as the error of its statement.
- It keeps an error message of 64 KiB at most. An error message of PostgreSQL holds a few hundred bytes; a longer one is dropped, and counts as no message.
- The driver reads in a goroutine of its own during `COPY ... FROM`, so the reader recovers its panics (ADR-0068).
- kortopi takes the message once, so it goes with the error of one step alone.

The error of a lost connection:

- A step says that the connection to the server was lost when its error is no error message, nor the error of a bound of kortopi, of an interrupt, or of a commit given up, nor that of a statement that the driver did not send because the connection had closed before, and the driver has closed the connection. The words come before the error of the driver, which stays at the end of the line. After an error message, the advice of ADR-0070 follows a message that did not come from PostgreSQL:

  ```text
  kortopi: update table m.status: ERROR: query timeout (SQLSTATE 08P01): the error did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler: read it as an error of that thing, such as one of its limits on the time of a query or on the wait for a server connection of a pool: the connection to the server was lost after this error message, before the end of the answer: unexpected EOF
  ```

  Without one:

  ```text
  kortopi: update table m.status: the connection to the server was lost before the answer came, and no error message said why: look for the cause in the server, in the network, and in anything between kortopi and the server, such as a connection pooler: conn closed
  ```

- It holds for each step of a plan, an apply, and an export once the session has started: the read of the settings of the session of an apply, the start of a transaction, the steps that read and write the tables, the read before the commit, the commit, and the rollback, and the read of the check after the deletions. An attempt to start a session keeps its own line (ADR-0056).
- The message is not the answer of a statement for kortopi: no advice of its SQLSTATE follows it, as of a lock timeout.
- An apply before its commit still ends with `kortopi: nothing was changed`.

The commit:

- A message that the watch kept in answer to the commit is the answer of the commit, as a message that the driver returns is, and goes through the judgment of ADR-0069. The connection has closed, so the session cannot ask the server what became of the transaction, and the outcome is not known. The cause names the message, adds that it did not come from PostgreSQL when it did not, and ends with `and then the connection had closed, so the session could not ask the server what became of the transaction`.
- A commit whose connection was lost without a message has an outcome not known, and its cause is the error of a lost connection, above. After the warning that the wait of the commit for a synchronous standby ended, the cause stays the error of the driver alone, as ADR-0056 decided: the warning says why the connection closed.
- An error message with the SQLSTATE `25P02`, of a transaction that had failed before the commit, is a rollback of PostgreSQL, after which nothing was changed, only when it came from PostgreSQL. From something between, it goes through the question of ADR-0069 as any other error message of severity `ERROR`, since its SQLSTATE tells nothing of the transaction (ADR-0070). Before, kortopi took it for a rollback whatever sent it.

The write:

- A write whose batch fails with an error that is no error message of PostgreSQL names the write as a whole, such as `update table m.status`, as ADR-0070 decided for an error message that did not come from PostgreSQL: the server may hold the results of the statements of a batch until it has run them all, so the results that came do not tell which statement failed.

The line of a session not ended:

- The statement that reads the process ID of the session in its transaction reads `transaction_timestamp()` with it, the start of the transaction, which `pg_stat_activity` shows as `xact_start`. kortopi forgets both together as the transaction ends.
- The line keeps its first words, and adds after `if it does not end`:

  ```text
  , only while its xact_start is 2026-12-05 23:05:10.604455+00, when its transaction began: with another xact_start, or none, the session holds no lock of that transaction and runs none of its statements
  ```

- The start is in UTC, to the microsecond, as PostgreSQL prints a `timestamp with time zone` in the style `ISO` in the time zone UTC, so that a condition such as `xact_start = '2026-12-05 23:05:10.604455+00'` holds whatever the time zone of the session that reads `pg_stat_activity`.
- The line of a session whose process ID kortopi does not know stays as ADR-0070 decided.

Experiments:

- On PostgreSQL 15.20 and 18.7 in containers, `transaction_timestamp()` in a transaction equaled `now()`, and `xact_start` of the row of the session in `pg_stat_activity`, read in the session and from another one.
- A statement that an error or a cancel ended outside a savepoint left the session `idle in transaction (aborted)`, with no `xact_start`, no `backend_xid`, and no lock granted in `pg_locks`. Inside a savepoint, the session was in the same state, and kept its `xact_start`, its `backend_xid`, and its locks.
- A role with `pg_signal_backend` and without `pg_read_all_stats` saw neither `xact_start` nor `state` of a session of another role; with `pg_read_all_stats`, it saw both.
- By hand, the binary for Linux in a container, against PostgreSQL 18.7 in another, on a Docker network of their own: an apply waited for a row that another session held, and `docker network disconnect` cut the client off. Before this change, the apply printed `kortopi: pick the rows to update in table m.status: unexpected EOF` and `kortopi: nothing was changed`, and exited with status 1, 31 seconds after the cut. With it:

  ```text
  kortopi: update table m.status: the connection to the server was lost before the answer came, and no error message said why: look for the cause in the server, in the network, and in anything between kortopi and the server, such as a connection pooler: unexpected EOF
  kortopi: nothing was changed
  ```

  It exited with status 1, 31 seconds after the cut.
- Against a fake server that speaks the protocol, with the driver of kortopi v5.13.0, in tests written for the experiment: an error message of severity `ERROR` that the close of the connection followed reached kortopi in the answer to a statement with parameters, once the statement ran, and was lost in the simple protocol, in the parse of a statement, in a batch, and in `COPY ... TO`. The handler of the driver for each error message saw it in each case.

Not run: a real connection pooler; a cut of the network during the commit with this change; the watch on Windows; the experiments on `xact_start` by hand on PostgreSQL 16 and 17, which the integration tests of the line cover on 15 to 18.

This refines four records:

- ADR-0043: the line of a session whose end the server did not confirm, with the process ID, gives the start of the transaction, and says to end the session only while its `xact_start` is that start.
- ADR-0056: the cause of a commit whose connection closed with no error message is the error of a lost connection, except after the warning that the wait for a synchronous standby ended, where it stays as ADR-0056 decided.
- ADR-0069: an error message that the watch kept is an answer of the commit; an error message with `25P02` skips the question only when it came from PostgreSQL.
- ADR-0070: the bad consequence that an error message of `ERROR` that the close of the connection follows reaches kortopi as `unexpected EOF` no longer holds; the error of a write names the write as a whole for any error that is no error message of PostgreSQL; and the pages no longer take the time of the interrupt, nor `query_start`, for the session to end.

### Consequences

- Good, because the error message of a pooler that closes the connection after it reaches the operator, with the advice of ADR-0070, wherever kortopi runs a statement.
- Good, because a cut network, a server that went away, and a pooler that closed the connection without a word say that the connection was lost, and where to look, where they said `unexpected EOF` or `conn closed` alone. The error of the driver stays at the end of the line, so a script that looked for it still finds it.
- Good, because an error message with `25P02` from something between no longer reads as a commit after which nothing was changed.
- Good, because the line of a session not ended gives a condition that tells the session of the run from a later one on the same process, without the clock of the job, and that a session that holds nothing of the run fails.
- Bad, because the watch rests on the hook of the driver for its reader (`BuildFrontend`), which a later version of the driver could change; the tests of each step pin the result.
- Bad, because a message is kept only when it is the last message: a pooler that sent another message after its error message, such as a notice, gives the error without the message.
- Bad, because the watch looks at every byte that the server sends, and copies the bytes of each error message; the cost was not measured.
- Bad, because the line of a session not ended is longer.
- Bad, because a role without the privileges of `pg_read_all_stats`, or of the role of the run, sees no `xact_start` of the session, and cannot use the condition; the pages say so.
- Bad, because "look for the cause in the server, in the network, and in anything between kortopi and the server" is general: kortopi cannot tell them apart.

### Confirmation

- In `internal/postgres`, `TestMessageWatch` pins the watch over messages that come in pieces; `TestLostConnection` the error of a step after an error message of something between and of PostgreSQL, without one, after a message that came with the end of its answer, after a message that the driver returned, and its absence for an error that is not of the connection and after an interrupt; `TestLostWrite` the name of a write; `TestLostCommit` the cause of a commit after a message, without one, and after the warning of a standby; `TestCommitOutcome` the question after `25P02` from something between; `TestNotEnded` and `TestBeginForgetsTheProcessID` the line and the start.
- Against each version of PostgreSQL, `TestInterruptWithoutAnAnswer`, `TestInterruptDuringTheCheck`, and `TestInterruptAsTheCheckClosesItsSession` pin the line, and find the session in `pg_stat_activity` by the condition of the line; `TestApplyCommitWhoseStandbyWaitEnds` pins the cause after the warning.
- In `cmd/kortopi`, through the stand-in, `TestLimitsOfAPooler` pins the whole output after a limit on a query that ends it with `ERROR` and the close, and with the close alone; through the proxy, `TestCommitQuestionThroughAPooler` pins the outcome not known of a commit whose connection was lost after a message and without one; `TestApplyWhoseSessionEndsDuringTheWaitForAStandby` pins the cause after the warning; `TestEveryGoroutineRecovers` checks that the reader recovers its panics.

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
- Good, because a session that holds no lock of the transaction and runs none of its statements has another `xact_start`, or none.
- Bad, because a role that cannot see `xact_start` of the session cannot use it.

### The time of the interrupt, before which `xact_start` or `query_start` must be

- Good, because it needs nothing more from the server.
- Bad, because the time of the interrupt is on the clock of the job, not of the server, and kortopi does not print it.
- Bad, because it sends the operator to end a session `idle in transaction (aborted)`, which holds no lock of the run.

### The ID of the transaction, as `backend_xid` shows it

- Good, because it names one transaction on the run of the server.
- Bad, because a transaction gets an ID only at its first write, so a plan, an export, and an apply before its writes have none, and PostgreSQL clears it once a statement outside a savepoint fails.

## More Information

- Issues 161, item 2, 174, 175, and 176.
- ADR-0019, ADR-0043, ADR-0056, ADR-0068, ADR-0069, ADR-0070.
- The documentation of PostgreSQL on [`pg_stat_activity`](https://www.postgresql.org/docs/current/monitoring-stats.html#MONITORING-PG-STAT-ACTIVITY-VIEW) and on the [message flow](https://www.postgresql.org/docs/current/protocol-flow.html) of the protocol.
