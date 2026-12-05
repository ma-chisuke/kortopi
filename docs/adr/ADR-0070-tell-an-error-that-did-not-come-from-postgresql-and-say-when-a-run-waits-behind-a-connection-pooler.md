---
status: accepted
date: 2026-12-05
---

# ADR-0070: Tell an error message that did not come from PostgreSQL, bound the whole opening of the second connection, and say when a run waits behind a connection pooler

## Context and Problem Statement

Two issues report what a run of kortopi says through a connection pooler in transaction mode, which gives a client a server connection of its pool for each transaction, and makes the client wait for one while every server connection of the pool is in use.

Issue 125, recorded with `kortopi v0.2.0` in front of PostgreSQL 18.7:

1. The limit of the pooler on the time of a query ended an update of an apply, which printed `kortopi: update table m.status: query timeout`. Nothing said that the limit was one of the pooler, not `statement_timeout` or `lock_timeout` of the server, where the operator looks first.
2. The limit of the pooler on the wait of a client for a server connection ended the start of the transaction, `kortopi: begin the transaction of the apply: FATAL: query_wait_timeout (SQLSTATE 08P01)`, or the connection, with the same error on the line of its attempt. Nothing said that the pool had no free server connection in time.
3. An apply that waited for a server connection printed nothing for 20 seconds. Directly on the server, an apply that waits for another one says so; behind the pooler, it waits before its transaction begins, and never reaches the lock that this line announces.

Since v0.3.0, an apply reads the settings of its session before its transaction begins (ADR-0037). That read is now its first statement, so behind a full pool the apply waits there, and the limit of case 2 ends the read.

A comment on the issue adds a fourth case: an interrupt of an apply that waited in the pool printed the advice to find the session in `pg_stat_activity` by its `application_name`, and to end it with `pg_cancel_backend(pid)`. The apply had no session on the server; the one with that name is a server connection of the pool, which may serve another run of the same command.

Issue 155, recorded with a release candidate before v0.3.0: the second connection of an apply that deletes, which reads the newest schema of the tables that the deletions reach (ADR-0048), connects to the pooler at once, and then waits for a server connection as it begins its transaction, while the apply holds one in its own transaction. With a pool of one server connection:

1. a limit of the pooler on that wait ended it, and the error named the start of the transaction of the check and the error message of the pooler, but not the wait, nor that an apply that deletes needs two server connections at once;
2. without such a limit, the apply waited until `idle_in_transaction_session_timeout` ended its own first session, 32 seconds later; without that setting, nothing would have ended it, since the bounds of the second connection, 10 seconds for its connection and 5 for a lock on a catalog, cover neither;
3. with two server connections and a second apply B that waited for the lock of kortopi of the first apply A, A waited for the server connection that B held, until the lock timeout of B ended its wait. The error of B said that A held the lock longer than `--lock-timeout` allows, while A waited for B.

How does kortopi tell an error message that did not come from PostgreSQL, what does it say of a wait that it cannot see, and how are both tested when the tests start nothing but PostgreSQL (ADR-0019)?

## Decision Drivers

- The tests start PostgreSQL servers in containers, and nothing else (ADR-0019).
- A rule for the errors of a pooler holds for any pooler, and names none: an advice that depends on the words of one pooler would not hold for another.
- What a pipeline reads stays: the exit statuses, the last line, `kortopi: nothing was changed` after a failure before the commit, and the line of a commit whose outcome is not known ([the reference for automation](../reference/automation.md), ADR-0065, ADR-0069).
- kortopi creates nothing in the database but temporary tables of the session (ADR-0010).
- Every wait of the second connection of an apply has a bound of kortopi, since the apply holds its locks and its deleted rows meanwhile (ADR-0048).
- An interrupt asks the server to cancel what runs, and kortopi waits 5 seconds for it to end (ADR-0043).
- A line that kortopi prints never comes after the last line of the run, and a crash report stays whole (ADR-0068).

## Considered Options

How to test the behavior behind a connection pooler:

- A stand-in for a connection pooler in transaction mode in the code of the tests
- A real connection pooler in a container of the tests
- No test of the behavior behind a pooler

How to tell an error message that did not come from PostgreSQL:

- An error message without the fields of the source of PostgreSQL
- The words or the SQLSTATE of the errors of known poolers
- No rule, with a general advice for every error

## Decision Outcome

Chosen options: "A stand-in for a connection pooler in transaction mode in the code of the tests", because it tests every case of the issues on each version of PostgreSQL that kortopi supports without a container other than PostgreSQL, and "An error message without the fields of the source of PostgreSQL", because PostgreSQL added these fields to every error message that it sent in the experiments below. The rule assumes that something between kortopi and the server leaves them out of an error message that it makes up, as the stand-in does; what a real pooler sends was not observed.

The rules are as follows.

The stand-in:

- The tests of `cmd/kortopi` start a stand-in for a connection pooler in transaction mode, in Go, with the packages of the driver, in front of a database of the tests. It answers the start of a session itself, without a password, and gives a client a server connection of its pool from the first message that the client sends outside a transaction until the end of the transaction, or of the statement outside one, as `ReadyForQuery` says; while every server connection of the pool is in use, the client waits.
- It has a limit on the wait of a client for a server connection, which answers with `FATAL: query_wait_timeout (SQLSTATE 08P01)` and closes the client, and a limit on the time of a query, which cancels the query on the server, closes that server connection, answers with `FATAL: query timeout (SQLSTATE 08P01)`, and closes the client. Its error messages carry a severity, a SQLSTATE, and a message, and no other field. The start of a session can wait for a server connection too, as at a pooler that checks the password with one. It passes on a cancel request only for a client that has a server connection.
- The issue recorded the message of the limit on a query, not its severity. Its apply ran the update as a statement of the simple protocol, and the driver keeps the message there only when the message is `FATAL`, or when the connection stays open after it: an `ERROR` that the close of the connection follows is lost, and the driver says `unexpected EOF` in its place, as the stand-in showed for a batch of the writes of an apply. The stand-in closes the client, so its message is `FATAL`.
- It stands in for a pooler, and is not one: a real pooler is still not tested ([kortopi apply](../reference/apply.md#known-limits)). What stays untested: the error messages and the codes of each real pooler, its handling of TLS and of authentication, of the statements that the driver prepares outside a transaction, of cancel requests, and of the parameters of a session, and a pool shared by several roles or databases.

The rule:

- PostgreSQL names in each error message the file, the line, and the routine of its source where it raised it (`F`, `L`, and `R` of the protocol). kortopi takes an error message that names none of the three for one that did not come from PostgreSQL, and one that names any for one of PostgreSQL. A message of PostgreSQL that something between relays whole keeps the three; something that relayed the messages of PostgreSQL without them would make every error of PostgreSQL look like its own, as a bad point below says.
- Experiments, with the driver of kortopi, against PostgreSQL 15.20 and 18.7 in containers, with `log_error_verbosity` at its default, at `terse`, and at `verbose`, and `client_min_messages` at its default and at `error`, set for the server and for the session: every error message carried all three, among them a division by zero, an unknown table, `RAISE` in a function and in a trigger, with the SQLSTATE `P0001`, `P9999`, `XX123`, and `08P01` with the message `query_wait_timeout`, a lock timeout (`55P03`), `statement_timeout`, a cancel request, and `pg_cancel_backend` (`57014`), `pg_terminate_backend` of a session that ran a statement and of an idle one (`57P01`), `idle_in_transaction_session_timeout` (`25P03`), and, at the start of a session, a wrong password and an unknown role (`28P01`), an unknown database (`3D000`), an unknown setting in the options (`42704`), and the limits of connections of a role, of the reserved slots, and of the server (`53300`). The settings change what the server writes in its log, not the fields that it sends.
- An error message that did not come from PostgreSQL gets, after the whole error, in place of the advice that its SQLSTATE would give:

  ```text
  the error did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler: read it as an error of that thing, such as one of its limits on the time of a query or on the wait for a server connection of a pool
  ```

  The two limits are examples: a pooler also sends errors of its own when it refuses options of the start of a session, checks a password itself, does not know a database or a user, pauses or shuts down, or says that the server ended a server connection.

- It holds wherever kortopi prints an error message of the connection: on the line of an attempt of a connection that failed, the start of a transaction, a statement of a plan, an apply, or an export, the rollback, the read before the commit, the second connection of an apply, and the cause of a commit whose outcome is not known, which adds `, which did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler` after the error message and before what the question found (ADR-0069). A lock timeout or a cancel that something else made up gets no advice of a wait for a lock. A rollback that such a message answered does not tell kortopi that the work of the server ended.
- Such a message that ends the batch of a write of an apply names the write, such as `update table m.status`, and not a statement of the batch: the server may hold the results of the statements of a batch until it has run them all, so the results that came do not tell which statement the message ended.
- The note of a commit that the server confirms, and the first words of the line of an outcome not known, stay as ADR-0069 decided.

The second connection:

- Its bound for the connection, 10 seconds or a shorter `connect_timeout` (ADR-0048), covers its whole opening: the connection, and the start of its transaction until its answer. What the connection used of it, the start of the transaction does not get.
- When the bound ends the start of the transaction, kortopi ends the wait at once with the deadline of the connection, and does not first send a cancel request and wait 5 seconds for it, as an interrupt does: the start of a transaction has no work on the server to cancel, and a pooler does not pass on the cancel request of a client that waits for a server connection, so the wait would last until the deadline after it. The driver still sends a cancel request as it drops the connection, which the pooler gets for a client that waits. An interrupt sends one, and waits as ADR-0043 decided; the line of a session whose end the server did not confirm then follows, as below.
- The error of that bound says what the second connection needs behind a pooler, and that nothing was changed, which the last line repeats. The error of an error message that did not come from PostgreSQL in answer to the start says what it needs only for the case that the message ended a wait for a server connection, as a pooler sends other errors too. A connection that used the whole bound leaves the start unsent, and its error says so, and that the server or a pooler was slow to accept the connection, in place of what a pool needs:

  ```text
  kortopi: the check after the deletions could not open its second connection within 10s, the most that the check waits, so the apply stops before its commit, and nothing was changed: the connection was made, but the start of its transaction got no answer: behind a connection pooler, the start of a transaction waits for a server connection of the pool, and an apply that deletes rows needs two server connections of the pool at once, and one more for each apply that waits for it: give the pool enough server connections, or apply without deleting rows: begin the transaction of the check: timeout: context deadline exceeded
  kortopi: nothing was changed
  ```

- The error of an apply whose wait for the lock of kortopi reached a lock timeout or a cancel adds that behind a connection pooler, the other apply may have waited all that time for a server connection of the pool that this apply held. kortopi cannot see a pooler, so the sentence says "may".

The line of a wait:

- A step that waits for the database to answer gets one line on standard error once it has had no answer for 5 seconds: the start of the session, from the first connection that the dialer made; the read of the settings of the session of an apply, its first statement, outside its transaction; the start of each transaction as the session opens, the transaction that waits for another apply among them; and the start of the session and of the transaction of the second connection. The line names the database, the step, and what the wait is behind a pooler:

  ```text
  kortopi: still waiting for database "app" to answer the start of the transaction of the plan, after 5s: behind a connection pooler, this is the wait for a server connection of its pool
  kortopi: still waiting for database "app" to answer the start of the session of the plan, after 5s: behind a connection pooler, this can be the wait for a server connection of its pool
  ```

- Plan, apply, and export print it. It starts with `kortopi:`, and is no error: the run goes on, and the line changes neither the exit status nor the last line. It is the third such line, with the line of an apply that waits for another apply and the line of an interrupt that comes after the commit has started (ADR-0065).
- 5 seconds: the server answers the start of a transaction within milliseconds, and the start of a session within the round trips of its authentication and of TLS, so a step without an answer for 5 seconds waits for something else, and an operator learns of it before a job looks stalled. A connection that does not reach its server at all is the connect timeout's (ADR-0056).
- Once for each wait: a wait can last as long as the pool stays full, and a line every few seconds would bury the cause, which comes at the end.
- The line never comes after the step has its answer or has failed, nor after an interrupt, so it never follows what the run prints after the step, its last line among them. Its timer recovers a panic with the crash of the run, as every goroutine of kortopi does, so a crash report stays whole (ADR-0068).

The advice after an interrupt:

- When the server did not confirm the end of a session whose process ID kortopi had not read, which it reads once the transaction has begun, the line says that kortopi does not know the process ID, that the run may never have reached the server, as when it waits in a connection pooler for a server connection, and that a session in `pg_stat_activity` with its `application_name` may be of another run. It says to end such a session only when no other run with that `application_name` is in progress, and only while it is `active`, `idle in transaction`, or `idle in transaction (aborted)`, as an `idle` server connection of a pool can keep the `application_name` of its last client. While another run with the name is in progress, as another apply of the same deployment through a pool, its session can be in the same state, run the same statements, and have begun later than this one, so nothing in `pg_stat_activity` tells the two apart; the line says so. The pages add that a `PGAPPNAME` of its own for each run, such as one that holds the ID of the job, tells the sessions of two runs apart wherever the name reaches the server.
- With the process ID, the line stays as ADR-0043 decided. Behind a pooler, the server connection with that process ID can serve another client once kortopi has gone, so the pages say to end the session only while its `xact_start` is before the interrupt, since the transaction of the run began before it. A session in `idle in transaction (aborted)`, the state after the cancel of a statement, shows no `xact_start`, as an experiment on PostgreSQL 15.20 and 18.7 found, so for it the pages take `query_start`, the start of the statement that the cancel ended.

This refines five records:

- ADR-0019: the tests start PostgreSQL servers and nothing else; a stand-in in the code of the tests puts something between kortopi and the server without another container.
- ADR-0043: the advice after an interrupt without the process ID no longer names a session to end; and the bound of the opening of the second connection ends the start of its transaction at once, without the cancel request and the wait of an interrupt.
- ADR-0048: every wait of the second connection has a bound, "its connection 10 seconds at most, or `connect_timeout` when that is shorter". That bound now covers the start of its first transaction too, behind a pooler the wait for a server connection.
- ADR-0065: standard error gets a third line that starts with `kortopi:` and is no error, the line of a wait for the database.
- ADR-0069: the cause of a commit whose outcome is not known adds, after an error message that did not come from PostgreSQL and before what the question found, that it came from something between kortopi and the server. The first words of the line, and the note of a commit that the server confirms, stay as ADR-0069 decided.

### Consequences

- Good, because the limits of a pooler are named as limits of something between kortopi and the server, with what to look at there, whatever the pooler, and the advice of a lock timeout of the server no longer misleads.
- Good, because the second connection of an apply has a bound for every wait, also behind a pooler, and its error says that an apply that deletes needs two server connections of the pool.
- Good, because an operator learns within seconds that a run waits for the database, and what the wait is behind a pooler.
- Good, because the advice after an interrupt no longer sends the operator to end a session of another run.
- Good, because every case of the issues has a test against each version of PostgreSQL that kortopi supports.
- Bad, because the stand-in is not a pooler: a real pooler that behaves otherwise, as one that keeps the fields of the source on an error message of its own, or one that answers a client that waits otherwise, is not covered.
- Bad, because a server that sends an error message without these fields, as a fork of PostgreSQL or a future version might, would get the advice of something between; the experiments covered PostgreSQL 15 and 18. A server out of memory in a fork of a process answers with a message in an older form, which the driver does not read as an error message of the server, so it gets no advice either way.
- Bad, because the line of a wait also comes when the server itself is slow to answer, as on a machine that is overloaded, where the sentence on the pooler does not apply; it says "behind a connection pooler" for that reason.
- Bad, because a pipeline that takes every line of standard error that starts with `kortopi:` for an error sees one more such line, as with the line of an apply that waits for another apply.
- Bad, because an apply that deletes behind a pool without a free server connection now fails within 10 seconds, where it waited for one as long as no limit ended the wait.
- Bad, because an error message of `ERROR` that a pooler follows with the close of the connection still reaches kortopi as `unexpected EOF`, which the driver says in its place, and gets no advice, unless it answers a query or a statement with parameters once the statement runs. The driver loses it in the answer to every statement without parameters, which it sends in the simple protocol, to a batch, to `COPY`, and to the parse of a statement ([kortopi plan](../reference/plan.md#a-wait-for-the-database-and-an-error-that-did-not-come-from-postgresql)).
- Bad, because something between kortopi and the server that relayed the error messages of PostgreSQL without the fields of their source, which was not observed, would make every error of PostgreSQL look like one of its own. Each would get this advice in place of its own; the error of an apply whose wait for another apply ended would lose its explanation (`waitForLockError`); a lock timeout of the read of the check after the deletions would get the general error of that read (`readNewestSchema`); and a rollback that PostgreSQL answered with an error would count as not answered.

### Confirmation

- In `internal/postgres`, `TestFromPostgreSQL` and `TestFromBetween` pin the rule and the advice, the line of a connection, and the error of a write; `TestExplainWaitOfAnErrorFromBetween` pins that a lock timeout or a cancel that did not come from PostgreSQL gets no advice of a wait; `TestCommitOutcome`, `TestCommitErrorAfterAStandbyWarning`, and `TestCommitWithoutTheIdentity` pin the cause of an outcome not known; `TestExplainWait` pins the sentence of the wait for another apply; `TestNotEnded` the advice without the process ID; `TestWaitLine` and `TestWaitLineRecovers` the line of a wait; `TestOpeningBound` and `TestOpeningBoundEndsTheWaitAtOnce` the bound of the opening; `TestNewestOpenFailure` the errors of an opening that failed. The other unit tests mark the error messages that stand for those of PostgreSQL with a field of the source.
- In `cmd/kortopi`, against each version of PostgreSQL through the stand-in, `TestLimitsOfAPooler` pins the whole output, the exit status, and the rows after a query that the limit of the pooler ended, a wait for a server connection that its limit ended in an apply and in a plan, and a start of a session that it ended; `TestWaitInAPool` the line of a wait of an apply, a plan, an export, and a start of a session, no line for a wait shorter than 5 seconds, and an interrupt of an apply that waits; `TestSecondConnectionInAPool` the limit of the pooler, the bound of the opening, an interrupt during the opening, and two applies that wait for each other. `TestCommitAnsweredByAPooler` and `TestCommitQuestionThroughAPooler` pin the cause and the advice of the error messages of the proxy of ADR-0069.
- `TestEveryGoroutineRecovers` checks that the timer of the line recovers its panics (ADR-0068).

## Pros and Cons of the Options

### A stand-in for a connection pooler in transaction mode in the code of the tests

- Good, because the tests keep to PostgreSQL in containers, and run every case on each supported version.
- Good, because the tests decide the size of the pool, the limits, and when a server connection comes free, which a real pooler sets in its configuration and its own timing.
- Bad, because it is a model of a pooler, written from what the issues recorded: a real pooler differs in what it does not model.

### A real connection pooler in a container of the tests

- Good, because it tests a real pooler, as a user runs one.
- Bad, because it changes ADR-0019, and adds an image to pin, to update, and to pull in every run of the tests.
- Bad, because it tests one pooler, whose words and codes are its own, and its timing would make the cases of a full pool slow or fragile.

### No test of the behavior behind a pooler

- Good, because it costs nothing.
- Bad, because the messages and the bound would go untested, and a change could break them unseen.

### An error message without the fields of the source of PostgreSQL

- Good, because it holds for any pooler, and for any other thing between kortopi and the server that makes up an error message.
- Good, because it names no product, and needs no list to keep up.
- Bad, because it rests on PostgreSQL sending these fields, which the protocol does not promise; the experiments found no exception.

### The words or the SQLSTATE of the errors of known poolers

- Good, because a known message gets an advice that fits it exactly.
- Bad, because it holds only for the poolers and the versions on the list, and a pooler can use a SQLSTATE that PostgreSQL also sends, as `57014` of a cancel.
- Bad, because the list would name products, which the public repository does not.

### No rule, with a general advice for every error

- Good, because it never says what is false of one error.
- Bad, because the advice would follow every error of PostgreSQL too, and the operator could still not tell where a limit is.

## More Information

- Issues 125, with its comment, and 155.
- ADR-0019, ADR-0043, ADR-0048, ADR-0056, ADR-0065, ADR-0068, ADR-0069.
- The protocol of PostgreSQL, "Error and Notice Message Fields": the fields `F`, `L`, and `R`.
