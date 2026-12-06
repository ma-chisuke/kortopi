---
status: accepted
date: 2026-12-06
---

# ADR-0072: Send each statement outside a transaction in one round trip, and read the severity that a connection pooler sends

## Context and Problem Statement

ADR-0070 and ADR-0071 decided what kortopi says behind a connection pooler, and tested it through a stand-in for a pooler in transaction mode in the code of the tests; no real pooler was tested.
An experiment then ran kortopi, built from the commit of ADR-0071, by hand, through one real connection pooler in transaction mode, session mode, and statement mode, in front of PostgreSQL 18.7 and 15.20.
It found three defects that the stand-in did not show, and one difference between the stand-in and the pooler:

1. Behind the pooler in transaction mode, an apply failed now and then with `kortopi: read the settings of the session: ERROR: unnamed prepared statement does not exist (SQLSTATE 26000)`.
   The session describes each query in the unnamed statement in a round trip of its own, and binds and runs it in a second one (the mode `QueryExecModeDescribeExec` of the driver).
   Inside a transaction, the server connection stays with the client.
   Outside one, the pooler takes the server connection back at the `ReadyForQuery` of the first round trip, and before it passes the next message of a client on a server connection, it sets the `application_name` of that client there with a simple query, as the log of the server showed.
   A simple query drops the unnamed statement, so the second round trip found none.
   The read of the settings of the session, the first statement of every apply (ADR-0037), runs outside a transaction, and so do the question of what became of a commit (ADR-0069) and the reads of the catalogs after a failed write (ADR-0047, ADR-0055, ADR-0064).
2. The pooler sent its error messages of severity `FATAL`, at its limit on the time of a query and on the wait for a server connection, with the severity only in the field that PostgreSQL translates (`S` of the protocol), not in the field that it never translates (`V`), and then closed the connection.
   kortopi read `V` alone, so it took such a message for one after which the connection was lost.
   The line said `the connection to the server was lost after this error message`, after the `FATAL` that says why the session ended; the error of a write gave the advice of a message that did not come from PostgreSQL twice, once from the write and once from the lost connection; and the cause of a commit that the limit ended said `and then the connection had closed, so the session could not ask the server what became of the transaction`.
   The stand-in of ADR-0070 sent both fields.
3. The line of a session whose end the server did not confirm, after a second interrupt, read `kortopi: kortopi stopped waiting for the server to end the session of the apply`.
4. At its limit on the time of a query, the pooler closed the server connection, and the session on the server ran on with its statement and its locks until the server noticed; the stand-in of ADR-0070 sends the server a cancel request for the statement first.

Which statements of kortopi can something between kortopi and the server break by what it does between two round trips, what rule keeps them whole, and how does kortopi read the severity of a message?

## Decision Drivers

- A rule for a pooler holds for any pooler, and names none (ADR-0070).
- The tests start PostgreSQL servers in containers, and nothing else (ADR-0019); the stand-in of ADR-0070 is how they model a pooler, so a defect that a real pooler showed has a test only when the stand-in does what the pooler did.
- A rule that every new statement must follow is kept by code and a test, not by care: the read of the settings of the session was added outside a transaction after the session took its mode (ADR-0037).
- kortopi creates nothing in the database but temporary tables of the session (ADR-0010).
- What a pipeline reads stays: the exit statuses, the last line, and the first words of the line of a commit whose outcome is not known (ADR-0069).

## Considered Options

How to keep a statement outside a transaction whole:

- One round trip for each statement outside a transaction, through one function
- A transaction of its own for each statement outside a transaction
- The values written into the text of each statement outside a transaction, in the simple protocol
- One round trip for every statement of the session, in the mode `QueryExecModeExec` of the driver

How to read the severity of a message:

- The field that PostgreSQL never translates, and the other field when it is missing
- The field that PostgreSQL never translates, alone
- The field that PostgreSQL translates, alone, as the driver reads it to close the connection after `FATAL`

## Decision Outcome

Chosen options: "One round trip for each statement outside a transaction, through one function", because it keeps every statement whole whatever happens to the server connection between two round trips, changes neither the statements nor the mode of the session in its transactions, and gives a test one place to check; and "The field that PostgreSQL never translates, and the other field when it is missing", because PostgreSQL from 9.6 on sends that field in every message, in English, and a message that lacks it comes from something else, whose other field held the English word in the experiment.

Statements outside a transaction:

- No statement of kortopi depends on anything that the server keeps between two round trips while no transaction is open on its connection: at the end of each such round trip, something between kortopi and the server can hand the server connection to another client, and send statements of its own on it.
- Every statement that a session sends while no transaction is open goes through one function, `queryOutside`, which sends Parse, Bind, Describe, Execute, and Sync together, as `ExecParams` of the driver does: one round trip.
  The driver encodes each argument in text, as its mode `QueryExecModeExec` does, and the server takes the type of each parameter from the query, so each parameter has a cast, such as `$1::pg_catalog.text[]`.
  The server reads each parameter in text under the settings of the session, which kortopi does not pin outside a transaction: `DateStyle` reads a date, and a nil element of an array, which the driver writes as `NULL` without quotes, is the text `NULL` where `array_nulls` is off. No statement of today sends either.
  The rows come in binary, as inside a transaction, so a value does not depend on such a setting, such as `DateStyle` for the times that the question of a commit reads.
  The driver reads in binary only the types that it knows. It registers no type for some types of PostgreSQL, such as `regclass`, `pg_lsn`, and `oidvector`, and hands on the bytes of such a column as they came, without an error; `aclitem` has no binary output at all. A query casts such a column to text, and `queryOutside` refuses a column of a type that the driver does not know, with an error that says so.
- `BEGIN`, `COMMIT`, and `ROLLBACK` take no parameters, so the driver sends them in the simple protocol, in one round trip, as before.
- Inside a transaction, the session keeps the mode of the driver that describes each query in a round trip of its own: the server connection stays with the client until the transaction ends.
- These are the statements that a session sends while no transaction is open, and what each became:
  - the check of `target_session_attrs`, which the driver makes at the start of a session: a simple query, one round trip, unchanged;
  - the read of the settings of the session of an apply, before its transaction: two round trips, now one;
  - the start of each transaction, those of the wait for another apply and of the second connection of an apply among them: a simple query, one round trip, unchanged;
  - the commit of an apply, a simple query that sets the settings of the session again and commits, and each rollback: one round trip, unchanged;
  - the question of what became of a commit that got an error message (ADR-0069): two round trips, now one;
  - the reads of the catalogs after a failed write, a failed check of the constraints deferred to the commit, or a refused commit: the triggers of a table, a unique index, the action of a foreign key, and the storage of a table that a foreign key references: two round trips each, now one.
  A cancel request goes on a connection of its own, and the end of a session is a message, not a statement. Every other statement of a plan, an apply, an export, and the second connection runs inside a transaction.
- A test reads the source of the package, and fails on a statement sent on the connection of a session itself rather than through `queryOutside` or a transaction.
  It cannot see a statement sent through a transaction of the driver after the transaction ended, through a transaction of the driver while the server says that none is open, in a pipeline, or by a function that takes the connection, nor what `queryOutside` itself sends.
  So the tests also give each session a guard, a tracer of the driver that reads the messages that the connection sends and gets: it fails the test on a round trip that begins while the server says that no transaction is open and that describes a statement and runs none, or runs a statement that an earlier round trip parsed.
  The tests alone give a connection the guard, through its configuration, and the binary has none.
  The tests of the command cannot reach the configuration of its connection, so the stand-in for a pooler and the proxy of the tests of a commit check the same in what kortopi sends them.

What else a session keeps between two transactions, as checked for this decision:

- Every batch of kortopi, the writes of an apply and the check of the constraints deferred to the commit, runs inside a transaction, and ends with one Sync.
- kortopi sets each setting local to its transaction, takes advisory locks of the transaction alone, drops each temporary table at the commit, and prepares no named statement: nothing that it sets in a session outlives the transaction.
- The question of a commit can run on another server connection of the same server: the status of a transaction ID and what tells a run of the server apart hold for every session of that server, and the check of the run (ADR-0069) refuses the answer of another server. The reads after a failure read catalogs, which are the same in every session of the database.
- One weakness stays, which the second run below saw: the read of the settings of the session runs on whichever server connection serves it, and the values are those of that server connection, which another client of the pool can have changed with a `SET` of its session; the transaction of the apply can run on another server connection, and its writes then run with those values there.
  kortopi leaves no setting on a server connection, and takes none away.
  [kortopi apply](../reference/apply.md#the-settings-of-the-writes) says so, and what to do: no `SET` of a session through such a pool, or an apply on a connection that does not go through the pool.
  Reading the settings inside the transaction of the apply would change the order of ADR-0037 and the line of a wait of ADR-0070, and is left to a later decision.

The severity of a message:

- One function, `severity`, reads the severity of every error message and notice: the field `V`, which PostgreSQL sends from 9.6 on and never translates, and the field `S` when `V` is missing. Every reading of a severity in the package goes through it, and a test of the source finds any other.
- An error message of severity `FATAL` or `PANIC` from something between ends the session as one of PostgreSQL does (ADR-0071): its error is the message, with the advice of ADR-0070, and no word of a lost connection; a commit that it answers has an outcome that is not known, with the message for its cause, and the session asks the server nothing.
- A notice of severity `WARNING` without `V` is a warning as well. A warning that names no place in the source of PostgreSQL came from something between, as an error message does (ADR-0070), and its note says so, also during a commit that was made:

  ```text
  note: something between kortopi and the server, such as a connection pooler, warned: ...
  note: the commit was made, and something between kortopi and the server, such as a connection pooler, warned during it: ...
  ```

- A line gives an advice once: after an error message that did not come from PostgreSQL and a connection that was lost, the advice comes last, after the words of the loss. The error of a write gives the advice right after the message otherwise, and leaves it out when the error of the lost connection wraps it.

The line after a second interrupt:

- It says what ended the wait, as the cause of a commit after the second interrupt does: `a second interrupt gave up the wait for the server to end the session of the apply`, in place of the words that ADR-0043 gave, `kortopi stopped waiting for the server to end the session of the apply`.

The stand-in:

- Each time it gives a client a server connection, the stand-in for a pooler first sends a simple query of its own on it, `SET application_name` with the name of the client, and drops the answer, as the pooler did. The proxy of the tests of a commit (ADR-0069) does the same each time the server is idle outside a transaction. Run against the code before this decision, an apply through the stand-in failed with the error of the unnamed statement, as behind the pooler.
- Its error messages of severity `FATAL` carry the severity only in the field that PostgreSQL translates, as the pooler sent them. Its limit on a query can still end the query with an `ERROR` before the close, or with the close alone.
- It still differs from the pooler at its limit on the time of a query: it sends the server a cancel request for the statement, closes the server connection, and then answers the client, where the pooler only closed the server connection, and the session on the server ran on with its statement and its locks. That difference stays for now; a later change follows it. The stand-in also answers the start of a session itself, without TLS and without a password, and passes on no parameter of a session.

What the experiment observed:

By hand, through one connection pooler, against PostgreSQL 18.7 and 15.20, with kortopi built from the commit of ADR-0071:

- A plan, an apply with inserts, updates, deletions, and its second connection, and an export worked in transaction mode and in session mode, as long as no statement outside a transaction was disturbed. In statement mode, the pooler refused the start of the transaction with a `FATAL` of its own.
- `--lock-timeout` held in transaction mode.
- The pooler passed on a cancel request for a client that held a server connection, and not for one that waited for one.
- The error messages of PostgreSQL arrived with the file, the line, and the routine of their source, and those of the pooler had none, as ADR-0070 assumed.
- The line of a wait came after 5 seconds, and the second connection of an apply in a pool of one server connection stopped at its bound of 10 seconds. Two applies that waited for each other in a pool of two said so, as ADR-0070 decided.
- An idle server connection kept the `application_name` of its last client. `PGOPTIONS` was refused, or dropped without a word, as the settings of the pooler chose.
- The process ID and the start of the transaction on the line of an interrupt were those of `pg_stat_activity`, and the statement of the line ended the session, as the pages say.
- A commit that the limit of the pooler ended gave an outcome that is not known, and the server then answered `committed` for its transaction.
- A pooler that closed the connection without a message gave the line of a connection lost without one.
- With the server down: once the pooler held the parameters of the server from an earlier server connection, the start of a session succeeded, and the run waited at its first statement until the limit of the pooler on the wait for a server connection, 120 seconds by its default, with the line of a wait after 5 seconds; right after the server came back, the pooler could still refuse the run with the failure that it kept. A pooler without those parameters made the start of the session wait until the connect timeout ended it. So a connection that does not reach its server is the connect timeout's only when nothing between accepts it first.
- A limit of the pooler on the time of a transaction that waits for its client ended the connection of an apply itself while the apply waited for the server connection of its second connection in a pool of one.

A second run, by hand through the same pooler in transaction mode, against PostgreSQL 18.7 and 15.20, ran builds of the commit before this decision and of this decision in turns, under the same loads of other clients of the pool.
Under loads of 4 to 8 other clients of the pool, also in a pool of one server connection and with `--allow-delete`, the old build succeeded in 4 of 90 applies, and the new one in all 90; with no other client, but server connections that the pooler closed after a second, the old build succeeded in 18 of 20, and the new one in 20 of 20. Each failure of the old build was the error of the unnamed statement at the read of the settings of the session.
With another client of the same `application_name` whose statement in the unnamed statement took one `text[]` parameter, the second round trip of the old build ran that statement of the other client with the names of the settings: in 20 of 20 applies, the old build failed at the read and printed `kortopi: nothing was changed`, while the statement of the other client had inserted a row and kept it. The new build never ran a statement of another client.
After a write that a foreign key or a unique key refused, under three loads, the new build printed what a run without load printed in 20 of 20 applies of each case, and the old build in at most 7 of 20.
A commit that the limit of the pooler on a query ended named its session and its transaction in 10 of 10 applies of the new build, and the server answered `committed` for each. Under load, a commit that a trigger of PostgreSQL refused was told as refused in 20 of 20 applies of the new build; the old build failed at the read of the settings in 16 of 20, and in 3 of 20 called the outcome not known, as its question failed, although the server had aborted the transaction.
With another client that had set `extra_float_digits`, `bytea_output`, `search_path`, and `TimeZone` with a `SET` of its session, the apply of the new build ran its writes on one server connection with the `extra_float_digits` and the `bytea_output` of the other in 3 of 6 runs on PostgreSQL 18.7, and in 2 of 4 runs on 15.20 with its `search_path` too. PostgreSQL 18 reports `search_path` to its client, as every version reports `TimeZone`, and the pooler set the value of each client again for such a setting. Without load, the writes always ran with the values of the apply's own client. No apply left or lost a value of a session on any server connection.

What stays untested: any other pooler, a proxy that a provider of databases runs, every mode, setting, and version of the pooler not named above, and a repeat of the experiment, which ran once, by hand.

This refines four records:

- ADR-0043: the line after a second interrupt before the commit starts with what ended the wait, as above.
- ADR-0056: the note of a warning that names no place in the source of PostgreSQL says that something between warned, as above.
- ADR-0070: the stand-in hands the server connection over with a statement of its own, and sends its `FATAL` as the pooler did; the severity of a message is read as above; and a connection that does not reach its server is the connect timeout's only without a pooler that accepts it.
- ADR-0071: a message of severity `FATAL` or `PANIC` is one whose severity `severity` reads so, and a lost connection gives the advice of a message from something between once.

### Consequences

- Good, because an apply behind a pooler in transaction mode no longer fails at its first statement when the pooler hands the server connection over, and the question of a commit and the reads after a failure work there too.
- Good, because one function sends every statement outside a transaction, and a test finds one that does not, so the next such statement cannot take two round trips by accident.
- Good, because a `FATAL` of a pooler reads as a `FATAL`, as the operator sees it in the line, and each advice comes once.
- Good, because the stand-in and the proxy now do what the pooler did between two round trips, so the tests fail on a statement outside a transaction that takes two.
- Bad, because each parameter of a statement outside a transaction needs a cast, or an operator that gives it a type: the server cannot take its type from the driver, which sends none. A query whose parameter the server cannot type fails at once, in its tests.
- Bad, because the test of the source finds a statement only on a field named `conn` of a session, and the guard of the tests sees only what the tests run: a statement outside a transaction that no test reaches passes both.
- Bad, because the stand-in still cancels a query at its limit, where the pooler left the session running with its locks, so that case is not tested as it happens.
- Bad, because the read of the settings of the session can still come from another session than the one of the transaction of the apply, behind a pooler in transaction mode.

### Confirmation

- In `internal/postgres`, `TestStatementsOutsideATransaction` checks the source for statements outside a transaction; `TestQueryOutsideInOneRoundTrip` runs each statement outside a transaction against a fake server that drops the unnamed statement at the end of each round trip, and shows that a query in two round trips fails there; `TestTripWatch` and `TestTripGuardWatchesASession` show that the guard of the tests passes a statement in one round trip and reports both round trips of one in two, and every integration test of the package runs with the guard; `TestQueryOutsideRefusesATypeThatTheDriverDoesNotKnow` pins the refusal of a column of type `regclass`; `TestSeverity` and `TestSeverityReadInOnePlace` pin the severity and its one reading; `TestLostConnection`, `TestLostWriteGivesItsAdviceOnce`, `TestLostCommit`, `TestCommitOutcome`, and `TestServerNotes` pin the lines of a `FATAL` and an `ERROR` with and without `V`, and the notes of a warning from something between; `TestNotEnded` pins the line after a second interrupt.
- In `cmd/kortopi`, against each version of PostgreSQL, through the stand-in that hands the server connection over and fails a test on half of a statement in two round trips: `TestWaitInAPool` and `TestSecondConnectionInAPool` fail with the error of the unnamed statement on the code before this decision; `TestReadsAfterAFailedWriteInAPool` pins the advice of the reads after a failed write; `TestLimitsOfAPooler` and `TestLimitOfAPoolerInASavepoint` pin a `FATAL` without `V`; through the proxy, `TestCommitAnsweredByAPooler` and `TestCommitQuestionThroughAPooler` pin the question of a commit.

## Pros and Cons of the Options

### One round trip for each statement outside a transaction, through one function

- Good, because nothing that the server keeps between two round trips matters, whatever something between does there.
- Good, because the statements, their snapshot, and the mode of the session inside its transactions stay as they were.
- Bad, because the server types each parameter from the query alone.

### A transaction of its own for each statement outside a transaction

- Good, because the mode of the session stays one for every statement.
- Bad, because it adds a `BEGIN` and a `COMMIT` to each statement, two round trips more each, and a transaction to the wait of a pooler for a server connection.
- Bad, because the question of a commit and the reads after a failure would each start a transaction right after a failure, and each statement added later outside one would still need care.

### The values written into the text of each statement outside a transaction, in the simple protocol

- Good, because a simple query is one round trip, which no pooler splits.
- Bad, because kortopi would quote each value itself, and the rows would come in text, which depends on settings of the session that kortopi does not pin outside a transaction.

### One round trip for every statement of the session, in the mode `QueryExecModeExec` of the driver

- Good, because one mode holds for every statement.
- Bad, because every query of a plan, an apply, and an export would change how its parameters and its rows travel, inside transactions that keep the server connection already, for no gain there.
- Bad, because the default mode of the driver, `QueryExecModeCacheStatement`, would not do either: it prepares a named statement in a round trip of its own the first time a query runs, and another server connection of the pool does not have it.

### The field that PostgreSQL never translates, and the other field when it is missing

- Good, because it reads every message of PostgreSQL as before, in any language, and a message of something between as that thing wrote it.
- Bad, because a server before PostgreSQL 9.6 sends the other field alone, in its language; kortopi supports no such server.

### The field that PostgreSQL never translates, alone

- Good, because it is what kortopi did.
- Bad, because the pooler left that field out, and its `FATAL` then reads as no `FATAL`.

### The field that PostgreSQL translates, alone

- Good, because the driver reads it so to close the connection.
- Bad, because a server in another language writes a word of that language there, such as `FATALE` in Italian, and the rules of kortopi would no longer find `FATAL`.

## More Information

- ADR-0010, ADR-0019, ADR-0037, ADR-0043, ADR-0047, ADR-0055, ADR-0056, ADR-0064, ADR-0069, ADR-0070, ADR-0071.
- The protocol of PostgreSQL, "Extended Query": the unnamed statement lasts until the next Parse of the unnamed statement, and a simple query drops it too. "Error and Notice Message Fields": the field `V`, the severity that PostgreSQL never translates, from PostgreSQL 9.6 on.
