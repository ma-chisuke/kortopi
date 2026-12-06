---
status: accepted
date: 2026-12-07
---

# ADR-0075: Say that a session may go on on the server after its connection closed with its transaction open

## Context and Problem Statement

Issue 182: through a connection pooler in transaction mode, the update of an apply waited for a row that another session held.
At its limit on the time of a query, the pooler sent kortopi an error message of severity `FATAL` and closed the connection of kortopi, and closed the server connection without a cancel request.
The session of the apply went on on the server, `active`, still waiting for the row, with the lock of kortopi and the locks of its transaction, until its statement ended.
kortopi printed the error of the limit and `kortopi: nothing was changed`, and nothing more: no word said that the session went on, nor how to end it, and a second apply waited for the lock of kortopi.

ADR-0043 gives a line for a session whose end the server did not confirm, and ADR-0071 gives it the one statement that finds the session by its process ID and the start of its transaction and ends it, but only after an interrupt.
Without an interrupt, kortopi stops the run on its error, and the close of the session rolls back.
On a connection that has closed, nothing can be rolled back, and the reference for automation still said that a run that kortopi stops itself, on an error, rolls its transaction back and ends its session on the server.

The tests did not show the case.
The stand-in for a pooler of the tests (ADR-0070) sent the server a cancel request at its limit on a query before it closed the server connection; ADR-0072 recorded that difference from the pooler, and left it for a later change.

What does kortopi say, and do, when a run ends because its connection closed while the session may still run on the server?

## Decision Drivers

- A message names the cause that kortopi can see, and claims no more (ADR-0056): once the connection has closed, kortopi cannot see whether the session runs on.
- What a pipeline reads stays: the exit statuses, the last line of a failure, which says its outcome, as `kortopi: nothing was changed` before the commit of an apply, and the first words of the line of a session not ended ([the reference for automation](../reference/automation.md)).
- No ending of a run prints two lines that say the same thing.
- A rule for something between kortopi and the server holds for any such thing, and names none (ADR-0070).
- kortopi connects where the settings of the run say, and creates nothing on the server but the temporary tables of its session (ADR-0010).
- The tests start PostgreSQL and nothing else (ADR-0019): the stand-in for a pooler stands for what is between, so a case that a pooler showed has a test only when the stand-in does what the pooler did.

## Considered Options

- Tell: say that the session may go on, with the statement that ends it
- End the session over a new connection
- Set `client_connection_check_interval` in the transaction of each session
- Leave the reference as the only word

## Decision Outcome

Chosen option: "Tell: say that the session may go on, with the statement that ends it", because the operator, not kortopi, can see the session once the connection has closed, and the line gives the operator the one statement that ends the session of the run and no later transaction of its process, as after an interrupt, while kortopi does nothing on the server on its own.

When the line comes:

- The close of a session, without an interrupt, finds the connection closed, or the rollback of the close gets no answer of PostgreSQL, as one that the connection loses or one that a deadline of kortopi ends.
- A transaction was open as the connection closed: the status of the transaction that the last answer of the server gave, which the driver keeps after the close, is not idle.
- No commit of the apply was sent: the error of that commit names the session itself, and says that its outcome is not known (ADR-0069).
- The session may still run something of the run, or hold the lock of kortopi.
  The transaction that waits for another apply holds the lock of kortopi from the moment that `pg_advisory_xact_lock` returns until its commit.
  When the connection closes as that commit gets no answer, the session may stay idle in that transaction, with the lock, until the server notices that the connection has closed, and the next apply waits for it: the line names that session, with words of its own (below).
  The close of the second session of an apply gives no line once its read had the answer of the server with its connection open: no error, an error message of PostgreSQL, or an error of kortopi's own side.
  That session then runs nothing, idle in its read-only transaction, and the server ends it as the close of the connection reaches it.
  Under a network that was cut, it stays, idle with its locks on the system catalogs, until the server notices, as before this decision, when the close of the second session said nothing there either.
  After an error message of the read that did not come from PostgreSQL, from something between that may have closed its server connection without a cancel request, or after a deadline of kortopi, the query may run on, and the line comes.
- PostgreSQL did not say that the session ended.
  An error message of PostgreSQL of severity `FATAL` or `PANIC` says so, and so does the warning that a server process sends to its client alone as it exits at once, in a crash of another server process or an immediate shutdown, with no error message after it (`quickdie` in the source of PostgreSQL, the name that the warning carries as its routine).
  The watch of the messages of the server (ADR-0071) keeps whether such a message came.
  A message that did not come from PostgreSQL, as the `FATAL` of a pooler, says nothing of the session on the server (ADR-0070).
- The driver did not close the connection itself after an error of kortopi's own side, as a writer of `COPY ... TO` that failed under an export: the driver sends a cancel request then, and the server, which was sending rows, finds the connection closed at the latest as it sends the next ones.

The endings of a run, and what kortopi says:

| The connection closed | The line of this decision | Other lines |
|---|---|---|
| after an error message of severity `FATAL` that did not come from PostgreSQL, as at the limit of a pooler on a query | yes | the error, with the advice of ADR-0070 |
| after an error message of severity `ERROR` that did not come from PostgreSQL | yes | the error, and that the connection was lost after it (ADR-0071) |
| without an error message: a close or a reset, a failed write, or the probes of the keepalive of kortopi | yes | the error, and that the connection was lost (ADR-0071) |
| at a deadline of kortopi on a statement that the server did not answer within the wait after its cancel request | yes | the error |
| as the rollback of the close got no answer | yes | the error of the run; after a run that succeeded, the error of the rollback |
| after an error message of PostgreSQL of severity `FATAL` or `PANIC`, or the warning of `quickdie` | no | the error |
| after an error of kortopi's own side, as a writer of `COPY ... TO` | no | the error |
| with no transaction open, as before the answer of the start of the transaction, or after the rollback of a failed write | no | the error |
| after an interrupt | no | the line of the interrupt, when the server did not confirm the end (ADR-0043) |
| during the commit | no | the outcome that is not known, which names the session (ADR-0069) |
| before the commit, which the driver then did not send | yes | the error of the commit, which says that it was not sent (ADR-0071) |
| as the commit of the transaction that waits for another apply, which holds the lock of kortopi, got no answer | yes, with what that session may still do | the error of that commit |
| for the second session of an apply, before or during its read, also after an error message of the read that did not come from PostgreSQL, or a deadline of kortopi | yes | the error of the check |
| for the second session of an apply, after its read had the answer of the server with its connection open: no error, an error message of PostgreSQL, or an error of kortopi's own side | no | none of the close: the error of the read, if it failed, or else the check goes on, and the apply can commit |

The line:

- It reads, for an apply:

  ```text
  kortopi: the connection closed before PostgreSQL said that the session of the apply ended: its statement may still run on the server, and hold its locks, until it ends and the server notices that the connection has closed, although its transaction can no longer commit: find the session in pg_stat_activity, where application_name is "kortopi" and pid is 4242, and end it with SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid = 4242 AND xact_start = '2026-12-06 01:02:03.456789+00': the condition on xact_start, when the transaction of the session began, keeps the statement from ending a later transaction of the process, and a statement that returns no row ended nothing
  ```

- It names the session by its work: the session of the plan, of the export, or of the apply, or the read-only session of the check after the deletions, whose query "may still run on the server, and hold or wait for a lock on a system catalog, until it ends and the server notices that the connection has closed".
- After the commit of the transaction that waits for another apply got no answer, it says what that session may still do, and not that its transaction can no longer commit: that commit was sent, and whether it ran or not, nothing of the declaration is in that transaction.

  ```text
  the commit of its transaction that waited for another apply, which had taken the lock of kortopi, got no answer: the session may still hold that lock on the server until the server notices that the connection has closed, and if the commit ran, the session holds nothing, and the statement returns no row
  ```

- Everything after what the session may still do is the line of ADR-0071, from the same code: the process ID, the start of the transaction, the statement that ends the session, and what a statement that returns no row means.
- The statement is `pg_terminate_backend` alone, with the same conditions on the process ID and `xact_start`.
  The client of the session has gone, so `pg_cancel_backend` has nothing gentler to offer: it ends the statement alone, and to a session that is idle in its transaction, as one whose server connection something between keeps open, it does nothing, and still returns `true`, next to "a statement that returns no row ended nothing".
  A parameter of the same code chooses the statement; the line of an interrupt keeps its text (ADR-0071).
  The line of an interrupt also comes only once the connection has closed, so the same reason would hold for it; it keeps the order that ADR-0043 and ADR-0071 decided, `pg_cancel_backend` first, and this record does not reopen it.
- When the transaction began before kortopi read the process ID, it says that kortopi does not know the process ID, and gives the words of ADR-0070 for a session found by its `application_name` alone, without "may never have reached the server": the transaction began on the server, as its answer said.
  The statement that takes the lock of kortopi reads the process ID, so a session whose connection closed at that statement may hold the lock.
  The line of an interrupt without the process ID leaves those words out in the same case: the close tells both lines what the last answer of the server said of the transaction.
- Without an open transaction, it says nothing: no transaction holds a lock of the run.
- It comes after the error of the run, and before the line of the outcome, which stays the last line: `kortopi: nothing was changed` after an apply, and the line that says which files were written after an export that failed in its writes or its moves.
  A plan has no line of the outcome, and ends with the line, as does an export that failed before it wrote.
  The line of an interrupt that the server did not confirm moves before the line of the outcome of an export too, where ADR-0043 placed it, before the last line; it came after that line.
- The line of the second session of an apply comes in a line of its own, before the line of the outcome: after the error of the check, when the connection of the second session closed before or during its read, and after the line of the session of the apply when both connections closed.
  The error of a check whose second session could not begin its transaction does not hold it.
- The exit status stays 1.

`kortopi: nothing was changed` stays true.
The transaction of a run is explicit, and PostgreSQL commits it only at `COMMIT`.
The one message of kortopi that holds `COMMIT` is the commit of an apply, which sets the settings of the session again and commits (ADR-0074), and the session marks the commit as sent before it sends it.
The batch of a write holds the picks of its rows, the settings of the session, and the write, and no `COMMIT`; the wait for another apply commits a transaction that only takes the lock of kortopi and lets it go, so whether that commit ran or not, nothing of the declaration is in it.
A session whose connection closed before its commit gets no `COMMIT` from kortopi, and PostgreSQL rolls its transaction back as the session ends, however it ends: at the end of its statement, by the statement of the line, or by `client_connection_check_interval`.

The stand-in for a pooler:

- At its limit on the time of a query, it closes the server connection without a cancel request, sends its error message, if it has one, and closes the connection of the client, as the pooler of issue 182 and of ADR-0072 did.
  The session on the server runs on with its statement until the statement ends.
- The driver sends a cancel request as it drops a connection that closed without an error message; the stand-in does not pass it on, as the client has no server connection any more, and a pooler does the same.
- The difference that ADR-0072 recorded is gone.

What the experiments observed, through the stand-in, against PostgreSQL 15 to 18 of the tests, on Linux, with a limit of 1 second on a query, while the update of an apply waited for a row that another session held:

- kortopi printed the error of the limit, the line, and `kortopi: nothing was changed`, and exited with status 1.
- The session that the line named was `active`, waited for a lock, and held the lock of kortopi.
- The statement of the line, run as printed, returned one row, `true`, and the session was gone at once, while the other session still held the row; a second apply then ran. The test looks for the session every 20 milliseconds.
- Without the statement, the session was gone at once after the other session let the row go, and the rows were unchanged.
- With `client_connection_check_interval` set for the role in the database, with `ALTER ROLE ... IN DATABASE ... SET`, the session was gone within the interval after kortopi exited, while the other session still held the row, and the rows were unchanged: within the interval of 1 second in the first runs, and within the 5 seconds that the test now sets, which leave it the time to see the session before the check ends it.
  The server counts the interval from a statement of the session, not from the close of the connection, so the end comes at any moment within it.
- An export whose read of the rows waited for a table that another session had locked printed the error of the limit, the line, and `kortopi: no file was written`, in that order; its session was `active`, waited for the lock on the table, and held no lock of kortopi.

What a first run through a connection pooler observed, in transaction mode unless a point says otherwise, against PostgreSQL 18.7 and 15.20, with the builds before and after this decision.
These runs printed the statement with `pg_cancel_backend`, before the line gave `pg_terminate_backend` alone; a second run, below, repeated them.

- The limit of the pooler on the time of a query, 3 seconds, ended the update of an apply that waited for a row that a direct session held.
  The new build printed the line in 20 of 20 runs on the two versions, and the old build in none of 10.
  In all 30, the session was `active` at the exit, waiting, with one granted advisory lock; in the 20 runs of the new build its process ID and `xact_start` were those of the line.
  The statement, run as printed as the role of the apply, through the pooler and directly, returned one row, `t`, in 10 of 10, and the session was gone at the next look, 0.1 to 0.2 seconds later, while the row was still held.
  Left alone, in 20 runs, 10 of each build, the session was still there 5 seconds later, and was gone 0.1 to 0.2 seconds after the row was released.
  In every run the rows were unchanged, and a second apply then applied.
- The commands of the pooler that end a client or the connections of a database, which send a `FATAL` of the pooler with SQLSTATE `08P01` and without the unlocalized severity, the file, the line, or the routine; and a shutdown of the pooler and the pooler killed, both of which closed the connection with no message: the new build printed the line in 24 of 24, and the old build in none of 16.
  The session on the server was as above, and the statement returned `t` in 16 of 16.
- A plan and an export whose read waited for a table that another session had locked: the line for the session of the plan and of the export in 12 of 12, the session `active`, waiting for the lock on the table, with no advisory lock; the statement ended it in 8 of 8.
  The line of the export came after `kortopi: no file was written`, in 6 of 6; this decision then moved it before that line.
- No line, in the old build and in the new:
  - a server process ended by `pg_terminate_backend` or by a fast shutdown, whose `FATAL` with SQLSTATE `57P01` came through the pooler with the unlocalized severity, the file, the line, and the routine, followed by a `FATAL` of the pooler;
  - an immediate shutdown, whose `WARNING` with SQLSTATE `57P01` and the routine `quickdie` came through the pooler, followed by the `FATAL` of the pooler;
  - an interrupt while the apply waited for the row, which left no session;
  - the limit of the pooler during a commit that took longer, which gave the error of an outcome not known alone, while the commit completed on the server about 3 seconds after kortopi exited;
  - the limit of the pooler on the wait for a server connection, with no transaction on the server;
  - statement mode.
- In session mode, the same as in transaction mode: the line in 6 of 6.
- With `client_connection_check_interval` set to `1s` for the role of the apply, with `ALTER ROLE ... SET`, and the row still held: the session was gone 0.7 to 1.1 seconds after kortopi exited, in 10 of 10, with `FATAL: connection to client lost` in the log of the server.
  The line still came, in 6 of 6, and its statement, run after the session had ended, returned no row, in 6 of 6.
- Behind a pooler whose limit on the time of a query is shorter than the wait, a second apply run without `--lock-timeout` waited for the lock of kortopi, which the session of the first apply still held, until the pooler ended it too.
  It left a second session queued for that lock on the server, `active`, waiting for the advisory lock, in 2 of 2, and the new build named that session with a line of its own after `kortopi: wait for another apply on database "app": FATAL: query timeout (SQLSTATE 08P01): …`.
  Both sessions were gone at once when the row was released.
  With `--lock-timeout 2s`, the second apply stopped at its lock timeout with its advice, in 4 of 4.
- With no other client, a plan, an apply with deletions, a plan again, and an export, in transaction and session mode on both versions, gave the same exit status, standard error, and exported files with the old build and the new, and the same standard output but for the path of the export directory, in 32 runs.

What a second run through the same connection pooler observed, in transaction mode, against PostgreSQL 18.7 and 15.20, with a build whose line gave `pg_terminate_backend` alone:

- The limit of the pooler on the time of a query, 3 seconds, ended the update of an apply that waited for a row that a direct session held.
  The line came in 16 of 16 runs, each with `pg_terminate_backend` alone.
  In 16 of 16, the session was `active` at the exit of kortopi, waiting, with one granted advisory lock, and the process ID and `xact_start` of the line.
- The statement, run as printed as the role of the apply, through the pooler in 6 runs and directly in 4, returned one row, `t`, in 10 of 10.
  The session was gone at the next look, within 0.1 seconds, while the row was still held, and the server logged `FATAL: terminating connection due to administrator command`.
- Left alone, the session was still there 5 seconds later, and was gone within 0.1 seconds after the row was released, in 6 of 6.
  In all 16 runs the rows were unchanged, and a second apply applied.
- The command of the pooler that ends the connections of a database, and the pooler killed: the line in 8 of 8, and the statement ended the session in 8 of 8.
- A plan and an export whose read waited for a table that another session had locked: the line in 8 of 8, and the statement ended the session in 8 of 8.
  The export printed the error, the line, and `kortopi: no file was written` last, in 4 of 4.
- A second apply without `--lock-timeout`, which the limit ended while it waited for the lock of kortopi, printed a line of its own, in 4 of 4.
  The statement of each line ended its own session and not the other.
  Run first, the statement of the second left the first session holding the lock, in 2 of 2.
  Run first, the statement of the first let the second session end by itself, after which the statement of the second returned no row, in 2 of 2.
- No line of this decision, in 20 runs:
  - `pg_terminate_backend` by an administrator;
  - an immediate shutdown;
  - an interrupt while the apply waited for the row;
  - the limit of the pooler during a commit that took longer;
  - the limit of the pooler on the wait for a server connection;
  - statement mode;
  - two applies at once, with no limit reached.
- Exports that were interrupted while they waited, 2 at the lock of the table and 2 in the pool, gave no line of this decision either.
- With no other client, 32 runs were the same as with the build before this decision, but for the path of the export directory.

Neither run covered a network that was cut or reset, a failed write, a deadline of kortopi, a rollback without an answer, a `PANIC`, a crash of another server process, an error of kortopi's own side, the line of the check after the deletions, an unknown process ID, the order of the line of an interrupt against the outcome of an export, an interrupt with the process ID unknown after the begin, the commit of the wait for another apply, or a pooler that sends a cancel request.
The tests of this decision cover, against the fake server of the unit tests, a close of the connection without a message, a failed write, a deadline of kortopi, a rollback without an answer, a `PANIC`, the warning of a crash of another server process, an error of the writer of `COPY ... TO`, and an unknown process ID, after a closed connection and after an interrupt, also after the begin; the commit of the wait for another apply, the read of the second session after each kind of answer, and the order of the line of an interrupt before the outcome of an export; and, against each version of PostgreSQL, the line of the check after the deletions.
None covers a reset, a network that was cut, or a pooler that sends a cancel request.

What the source of PostgreSQL 15 to 18 says of `client_connection_check_interval`:

- Any role can set it for its own session with `SET` (`PGC_USERSET`), and for itself, also in one database, with `ALTER ROLE ... SET`. `ALTER DATABASE ... SET` needs the ownership of the database, and `ALTER ROLE ... SET` for another role the rights on that role.
  It is in milliseconds; 0, the default, turns the check off.
- A value other than 0 is accepted only where the server can learn from its waits that a socket was closed: with `epoll`, on Linux, with `kqueue`, on macOS and the BSDs, or with `poll` and `POLLRDHUP` (`WaitEventSetCanReportClosed`).
  Elsewhere, as on Windows, setting it fails with `ERROR: invalid value for parameter "client_connection_check_interval": 1000` and SQLSTATE `22023`.
  Its detail is `client_connection_check_interval must be set to 0 on this platform.` in 15 and 16, and `"client_connection_check_interval" must be set to 0 on this platform.` from 17.
- While a statement runs, the server checks the connection at the interval, and a connection that its client has closed ends the session with `FATAL: connection to client lost`, which the client does not get.
  A wait for a lock checks for interrupts each time it wakes (`ProcSleep`), so the check ends a session that waits for a lock, as the experiment showed.
  The check looks for a close: a network that was cut closes nothing, and the reference for automation records that the check alone did not notice it.
- Behind a connection pooler, the client of the server is the pooler, and the check notices a server connection that the pooler closed.

This refines four records:

- ADR-0043: a session whose end the server did not confirm gets a line without an interrupt too, when its connection closed with its transaction open; `NotEndedError` covers both. An export puts either line before the line of its outcome, as an apply does.
- ADR-0070: the stand-in ends a query at its limit without a cancel request, and the line of an interrupt without the process ID says that the session may never have reached the server only when its transaction had not begun.
- ADR-0071: the line of a session not ended gives its statement, from the same code, after a closed connection too, with `pg_terminate_backend` alone.
- ADR-0072: the difference between the stand-in and the pooler at the limit on a query is gone.

And it corrects the reference for automation: a run that kortopi stops on an error rolls its transaction back and ends its session on the server unless its connection has closed; when it has, the line says that the session may go on.

### Consequences

- Good, because the operator learns at once that the session of the run may still hold the lock of kortopi and the locks of its transaction, and gets the statement that ends it, where only the lock timeout of the next apply said so, also when the connection closes at the commit of the wait for another apply.
- Good, because the line reuses the words of ADR-0071 and the conditions of its statement, and the tests run the statement of the line against PostgreSQL 15 to 18.
- Good, because a `FATAL` of PostgreSQL, an error of kortopi's own side, a run with no transaction open, and a session that holds nothing of the run and runs nothing add no line, and an interrupt and a commit keep their own lines.
- Good, because the stand-in now does what the pooler did at its limit, so the tests pin the session that goes on.
- Good, because the last line of a failed export says its outcome, as the reference for automation says of every run, also after the line of an interrupt.
- Bad, because the line says "may": a session that the server has already ended, as behind a pooler that sent a cancel request, after a network reset that the server noticed, or by `client_connection_check_interval`, gets the line too, and its statement returns no row.
- Bad, because the line also comes, with "may", where the session holds nothing of the run: a connection that closes between the two messages that begin the transaction of an apply (ADR-0074) leaves a session that has run nothing in it, and one that closes during `COPY ... FROM` leaves a session that the server ends at its next read of the connection.
  The same holds for the commit of the wait for another apply when that commit ran, and for the rollback of the transaction that tried to take the lock of kortopi and did not get it: that transaction holds nothing, and its rollback that gets no answer gives the line all the same.
- Bad, because the line is long, and a pipeline that compares the whole standard error of a failure before the commit finds a new line before `kortopi: nothing was changed`.
- Bad, because a pipeline that took the line of an interrupt that the server did not confirm as the last line of a failed export finds it before the line of the outcome now.
- Bad, because the session goes on until the operator acts, its statement ends, or a setting of the server ends it: kortopi itself ends nothing.
- Bad, because a role that cannot see `xact_start` of the session, or cannot signal it, cannot use the statement; issue 186 tracks that case, which this decision does not change.
- Bad, because kortopi tells the warning of `quickdie` by the routine that the warning names, which a later version of PostgreSQL could rename; the tests pin it.
- Bad, because `kortopi: nothing was changed` rests on the pooler: one that handed a server connection with an open transaction to another client would let that client commit it. A pooler in transaction mode closes such a server connection, as the pooler of the experiments did, and no test can show otherwise without a real pooler.

### Confirmation

- In `internal/postgres`, `TestSessionThatMayGoOn` pins the line after a `FATAL` and an `ERROR` of something between, a close without a message, also after a warning of PostgreSQL, a failed write, a deadline of kortopi, and a rollback that got no answer; `TestSessionThatEnded` its absence after a `FATAL` and a `PANIC` of PostgreSQL, the warnings of a crash and of an immediate shutdown, an error of the writer of `COPY ... TO`, a read after the rollback of a failed write, and a rollback that the server answered; `TestSecondSessionAfterItsRead` no line at the close of a second session whose read had the answer of the server, without an error, with an error message of PostgreSQL, or with an error of kortopi's own side, and the line after an error message that did not come from PostgreSQL and after a deadline of kortopi; `TestWaitForAnotherApply` the line with the words of the commit of the wait for another apply after that commit got no answer, and the line of the transaction of the apply after a wait that succeeded; `TestGoneOnNamesTheSession` the words for each work, and without the process ID; `TestGoneOnAfterAnInterruptOrACommit` the line of the interrupt alone, its words without the process ID before and after the start of the transaction, and no line after a commit that got no answer; `TestCommitNotSent` the line after a commit that the driver did not send; `TestMessageWatch` what the watch keeps of the end of the session.
- Against each version of PostgreSQL, `TestCheckWhoseConnectionClosesAfterItsBegin` pins the line of a second session whose connection closed after its begin, out of the error of the check, `TestCheckWhoseConnectionClosesDuringItsRead` the error of the check and the line of the second session, with its process ID, when its connection closed during its read, and `TestCheckWhoseConnectionClosesAfterItsRead` no line, and the commit, when the connection of the second session closes after its read.
- In `cmd/kortopi`, `TestGoneOnLineBeforeTheOutcome` pins the order of the lines of a plan, of an apply with one line and with two, of an apply whose commit was not sent, of an export that failed in its writes, and of one that failed before; `TestInterruptedSessionNotEnded` the line of an interrupt before the outcome of an export.
- In `cmd/kortopi`, through the stand-in, against each version of PostgreSQL: `TestSessionAfterTheLimitOfAPooler` pins the whole output and the exit status of the case of issue 182, the session that goes on, `active`, waiting, with the lock of kortopi, its end by the statement of the line while the row is still held and the second apply after it, its end once the row is free with the rows unchanged, and its end by `client_connection_check_interval` within a bound of the interval; `TestLimitsOfAPooler` and `TestLimitOfAPoolerInASavepoint` pin the line, and the session that goes on, after each end of a query at the limit, and no line after a limit on the wait for a server connection; `TestExportAfterTheLimitOfAPooler` the order of the lines of an export and its session that goes on; `TestWaitForAnotherApplyAfterTheLimitOfAPooler` the line of a second apply that the limit ends as it waits for the lock of kortopi, its session, `active`, waiting for the advisory lock, without it, and the statement of each line, which ends its own session alone.

## Pros and Cons of the Options

### Tell: say that the session may go on, with the statement that ends it

- Good, because it claims only what kortopi knows, and leaves the act to the operator, who can see the session and its locks.
- Good, because it needs no connection, no privilege, and no setting beyond those of the run.
- Bad, because the session holds its locks until someone acts or its statement ends.

### End the session over a new connection

- Good, because the locks would go at once, with nobody to act.
- Bad, because kortopi would open a connection that the run did not need, after an error, through the same pooler, whose pool at its limit may have no server connection to give, and as a role that may have no connection left, nor the right to signal the session (issue 186).
- Bad, because it acts on the server on its own, after an error that the operator has not read yet, on a process that may by then serve another client; the condition on `xact_start` keeps it from a later transaction, but not from a session that the operator wanted to keep.
- Bad, because the cancel request of the driver, which goes through the same pooler, reaches no server connection once the pooler has closed it, so only a statement over a new session could end it.

### Set `client_connection_check_interval` in the transaction of each session

- Good, because the server ends the session within the interval once the connection has closed, also while it waits for a lock, as the experiment showed.
- Bad, because a server that cannot learn from its waits that a socket was closed, as on Windows, refuses any value but 0, and the run would fail there, or need a fallback.
- Bad, because it does not notice a network that was cut, which closes nothing.
- Bad, because kortopi would choose an interval for every server and every role, where the reference leaves the settings of the server to the operator, who can set it for the role of the deployment.

### Leave the reference as the only word

- Good, because nothing changes.
- Bad, because the operator learns of the session only when the next apply waits for the lock of kortopi, and the reference said that such a run ends its session.

## More Information

- Issue 182; issue 186 for a role that cannot see or end the session.
- ADR-0010, ADR-0019, ADR-0043, ADR-0056, ADR-0069, ADR-0070, ADR-0071, ADR-0072, ADR-0074.
- The documentation of PostgreSQL on [`client_connection_check_interval`](https://www.postgresql.org/docs/current/runtime-config-connection.html#GUC-CLIENT-CONNECTION-CHECK-INTERVAL), and on [`pg_cancel_backend` and `pg_terminate_backend`](https://www.postgresql.org/docs/current/functions-admin.html#FUNCTIONS-ADMIN-SIGNAL).
- These functions of the source of PostgreSQL 15 to 18:
  - `ProcessInterrupts` and `quickdie` in `src/backend/tcop/postgres.c`
  - `check_client_connection_check_interval` in `src/backend/utils/misc/guc.c` in 15, and in `src/backend/tcop/postgres.c` from 16
  - `WaitEventSetCanReportClosed` in `src/backend/storage/ipc/latch.c`, or `waiteventset.c` from 18
  - `ProcSleep` in `src/backend/storage/lmgr/proc.c`
