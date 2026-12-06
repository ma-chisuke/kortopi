---
status: accepted
date: 2026-12-06
---

# ADR-0074: Read the settings of the session of an apply in the message that begins its transaction

## Context and Problem Statement

The inserts, updates, and deletions of an apply, and its commit, run with the settings that the session had before kortopi pinned them (ADR-0037).
ADR-0037 reads them with "one query that kortopi sends right after it connects, outside any transaction", and says that "behind a connection pooler in transaction mode, that query and the transaction of the apply can run on two different server connections".
ADR-0072 kept this as a weakness: the read "runs on whichever server connection serves it", and "the transaction of the apply can run on another server connection, and its writes then run with those values there".

Issue 187 saw it by hand, through a connection pooler in transaction mode with a pool of two server connections, one of which another client had left with `SET search_path`, `SET bytea_output`, and `SET extra_float_digits` of its session.
On PostgreSQL 15.20, in 2 applies of 4 with other clients at work, the transaction of the apply ran on the server connection with the defaults, and a trigger of the write and a constraint trigger deferred to the commit saw the three values of the other server connection.
On PostgreSQL 18.7, in 3 of 6, they saw its `extra_float_digits` and `bytea_output`; that server reports `search_path` to its client, and the pooler set the value of each client again on the server connection that it handed over.
Every apply exited with status 0, and no apply left or took a value on a server connection.
The page of `kortopi apply` promises that the writes "see what the statements of your application see"; behind such a pool, they could see what another client set for its own session elsewhere.

Where and when does an apply read the settings of its session, so that they are those of the server connection that runs its transaction, without changing how the transaction takes its snapshot and its lock, or how it commits?

## Decision Drivers

- The writes and the commit see what the statements of the application see on the server connection where they run (ADR-0037).
- The commit stays one message that sets the settings of the session and commits, so that a commit without an answer is one request whose outcome is not known (ADR-0026, ADR-0037). What ADR-0068 and ADR-0069 decided about the commit holds: the words of a crash once the commit has started, and the question to the server after an error.
- The first query of the transaction takes the snapshot of `REPEATABLE READ`, right before the lock of kortopi; a wait for another apply begins again with a new snapshot; the first read of a table comes after both (ADR-0026, ADR-0047).
- Whatever runs outside a transaction takes one round trip (ADR-0072).
- kortopi creates nothing in the database but temporary tables of the session (ADR-0010), and leaves no setting on a server connection (ADR-0037).
- kortopi uses the transaction object of its driver, which fixes the statements of the commit when the transaction begins. That object must not believe in a state that is not the server's.
- A rule for a pooler holds for any pooler, and names none (ADR-0070).

## Considered Options

- Read in the transaction, in the message that begins it
- Read in the transaction, in a statement of its own after the driver's `BEGIN`
- Read outside the transaction, and compare inside
- Leave it as it is, and say so on the pages

## Decision Outcome

Chosen option: "Read in the transaction, in the message that begins it", because the server connection that answers the message that begins a transaction is the one that runs the transaction, the read then comes before anything that kortopi sets, and the driver's transaction, with its commit, begins after the read as before.

The begin of the transaction of an apply:

- kortopi begins the transaction itself, with one simple query: `BEGIN`, and `SHOW` of each of the 12 settings that ADR-0037 gives the writes, in that order: `BEGIN; SHOW search_path; SHOW TimeZone; ...`.
  The value of each is the text that `SHOW` prints, which is the text that `current_setting` returns and that `set_config` takes back as it is: a list such as `search_path` keeps its quotes, an empty `search_path` reads as itself, and a value with a comma or a quote reads the same.
- The driver of kortopi then begins its transaction object with `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ`, with `SET LOCAL lock_timeout` of `--lock-timeout` in the same message (ADR-0044), and with the statements of the commit built from the values: `set_config` of each setting to its value and `COMMIT`, in one message, as before.
  The object then holds a transaction that the server holds, and commits and rolls back as before.
- The two messages are two round trips, as the read and `BEGIN` were. The first begins the transaction, so behind a connection pooler in transaction mode, the server connection that answers it stays with the session until the transaction ends; the second runs in the transaction.
- After each of the two messages, kortopi checks that the answer ends with a transaction in progress, as the server reports it in the message that ends each answer.
  PostgreSQL ends its answer to `BEGIN` with one, and to `SET TRANSACTION` in a transaction. On a server connection without a transaction, `SET TRANSACTION` alone succeeds with a warning, and with `SET LOCAL` after it in the same message, nothing warns, as the two run in a transaction of that message alone.
  So without the check, a second message that reached another server connection than the first would go unnoticed: the driver's object would hold a transaction that the server lacks, and the lock of kortopi would last for one statement.
  Every begin of a session checks it, that of a plan too.
- The rest of the transaction is unchanged: the lock query `pg_try_advisory_xact_lock` is its first query, which takes the snapshot, and the pins, the read of the role, and the check of `session_replication_role` follow. When another apply holds the lock, the apply rolls back, waits in a transaction of its own, and begins again with a read of its own, so the values are those of the server connection of the new transaction.
- `SHOW` takes no snapshot, and `SET TRANSACTION ISOLATION LEVEL` fails once a query of the transaction has taken one (SQLSTATE `25001`). So the message of the driver confirms, at each apply, that the read took no snapshot: a read that took one would fail every apply, rather than move its snapshot.
- A plan, an export, the second connection of an apply, and the transaction that waits for another apply read no setting, and begin with the driver's `BEGIN` as before.

What the writes see:

- The values that the session has on the server connection of the transaction, as the transaction begins: what the server, `ALTER DATABASE ... SET`, `ALTER ROLE ... SET`, and the options of the connection set, and what a client of a pool left on that server connection with a `SET` of its session, which the statements of the application that run there see too.
  A pooler that sets the parameters of its client on the server connection that it hands over, as the pooler of ADR-0072 did, sends them before the message of kortopi, so the read sees them.
- kortopi still leaves no setting on a server connection, and takes none away: everything that it sets is local to the transaction.
- Each of the 12 settings is known to every version of PostgreSQL that kortopi supports. `SHOW` of a setting that the server does not know fails the start of the apply with the error of the server, as `current_setting` did before and as its pin would.

Errors and lines:

- An error of the first message is an error of the start of the transaction, as for a plan: `kortopi: begin the transaction of the apply: ...`.
  The message is one request that begins the transaction, and what fails there in practice is the start: the limit of a pooler on the wait for a server connection, a lost connection, or an interrupt. `SHOW` of these settings does not fail on a supported server.
- What kortopi finds wrong in the answer keeps the name of the step. Each of these follows `begin the transaction of the apply:`:

  ```text
  read the settings of the session: the server answered N of the 13 statements, BEGIN and a SHOW for each setting
  read the settings of the session: the answer to SHOW <setting> has N rows instead of one
  read the settings of the session: the row of the answer to SHOW <setting> has N values instead of one
  read the settings of the session: the value of setting <setting> is not valid UTF-8
  ```

- An answer that does not end with a transaction in progress stops the start of any transaction of a session with one of these errors, after the words of the step, such as `begin the transaction of the apply:`:

  ```text
  the answer to BEGIN reported no transaction in progress, which PostgreSQL never does after BEGIN: something between kortopi and the server, such as a connection pooler, may have changed it: look at that thing, or run kortopi on a connection that does not go through it
  the answer to SET TRANSACTION reported no transaction in progress, so the server connection that answered it did not run the BEGIN before it: something between kortopi and the server, such as a connection pooler, may have sent the two to different server connections: check that it keeps a server connection with one client until the transaction ends, or run kortopi on a connection that does not go through it
  ```

  The session then drops the driver's object, so its close sends no rollback, which would only warn, and closes the connection, which ends any transaction that the session began.
- The line of a wait of the first statement of an apply is the line of the start of its transaction, in place of `... to answer the read of the settings of the session of the apply ...`:

  ```text
  kortopi: still waiting for database "app" to answer the start of the transaction of the apply, after 5s: ...
  ```

- On an error without an error message, or with one of severity `FATAL` or `PANIC` as `severity` reads it (ADR-0072), kortopi closes the connection at once, as the driver does after a begin that fails so. After another error message, the connection stays, and the close of the session ends it.
- After an interrupt that comes between the two messages, kortopi sends nothing more, and the close of the session closes the connection, which ends the transaction on the server. The driver, given the context that the interrupt ended, would close the connection at once instead, and the run would then report a session whose end the server did not confirm, without its process ID, for an apply that held nothing.

The rule of ADR-0072:

- The first message is a simple query, one round trip, as the driver sends `BEGIN`. It is sent from `outside.go`, the one file that sends statements outside a transaction, which the test of the source does not search; the guard of the tests sees a simple query, which it passes.
- The read no longer goes through `queryOutside`, which stays for the question of a commit and the reads after a failure.

What the experiments showed, on PostgreSQL 15, 16, 17, and 18 in the containers of the tests:

- After `BEGIN ISOLATION LEVEL REPEATABLE READ; SHOW search_path; SHOW TimeZone`, a row that another session commits is visible to the first query of the transaction, and a row committed after that query is not. With `SELECT current_setting('search_path')` in place of the `SHOW`, the row committed after it is not visible.
- `BEGIN; SHOW search_path; SET TRANSACTION ISOLATION LEVEL REPEATABLE READ` succeeds, and `transaction_isolation` is then `repeatable read`; `BEGIN; SELECT 1; SET TRANSACTION ISOLATION LEVEL REPEATABLE READ` fails with SQLSTATE `25001`.
- In a session of an apply, a row that another session commits as the driver sends its message is visible to the transaction, which holds the lock of kortopi, at `repeatable read`, with the `lock_timeout` of the flag.
- The source of PostgreSQL agrees: a utility statement sets a snapshot before it runs unless it is one of a few that need none, and `SHOW` is one of them.
- On a session without a transaction, `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ` succeeds with a warning (SQLSTATE `25P01`), and with `; SET LOCAL lock_timeout = 2000` after it in the same message, with no warning; the session then reports no transaction in progress. `BEGIN` in a transaction succeeds with a warning (SQLSTATE `25001`).
- Through the stand-in for a pooler of ADR-0070, with a pool of two server connections that it hands out in turn, one of them left with `SET extra_float_digits = 3`, `SET bytea_output = escape`, and `SET search_path = marker, public` by another client, the code before this decision failed on every version, whichever server connection came first: the trigger of the write and the constraint trigger at the commit saw the values of the other server connection, such as `["3" "escape" "marker, public"]` on the server connection whose values were `["1" "hex" "\"$user\", public"]`. With this decision, both saw the values of their own server connection, also after a wait for another apply that moved the transaction to a third server connection, and each server connection kept its values.

A run by hand through a real connection pooler in transaction mode, against PostgreSQL 18.7 and 15.20, ran the build of this decision and that of the commit before it, with another client that had left `SET` values of its session on a server connection of the pool:

- With this decision, the trigger of the write and the constraint trigger at the commit saw the values of their own server connection in 80 applies of 80, with and without other clients at work. The build before it saw the values of another server connection in 13 applies of 40 with other clients at work.
- In the log of the server, read on PostgreSQL 18.7, the server process that answered `BEGIN; SHOW ...` ran every statement of the apply up to the commit, with no statement of another client between, in 20 applies of 20 with other clients at work.
- Under the loads of other clients that ADR-0072 describes, under which applies failed before that record, every apply of this decision succeeded, 140 of 140.
- The pooler set `TimeZone` and `DateStyle` again for each client, and `search_path` on PostgreSQL 18, which reports it to the client. `extra_float_digits` and `bytea_output` stayed on the server connection for every later client, and so did a `SET search_path` of a session on PostgreSQL 15. A new client of the application on the same server connection saw exactly what the apply had seen.
- `PGTZ`, and `TimeZone`, `DateStyle`, and `search_path` in `PGOPTIONS`, reached the writes through the pooler, which set them again for each client; it refused `extra_float_digits` in `PGOPTIONS`, and the run could not connect. `PGDATESTYLE` changed nothing, as the driver of kortopi does not read it.

What stays untested: a pooler that hands the server connection over between the two messages, which a pooler in transaction mode does not do inside a transaction, and which the check of the status after each message would stop.

This refines four records:

- ADR-0026: the first statement of the transaction of an apply is the message that begins it and reads the settings of the session; the lock query is the first query, which takes the snapshot, as before.
- ADR-0037: the value of each setting is the answer to `SHOW` in the message that begins the transaction of the apply, on the server connection of the transaction, before kortopi sets anything in it, not the answer to a query right after the connection, outside any transaction. Behind a connection pooler in transaction mode, the values are those of the server connection of the transaction.
- ADR-0070: an apply has no wait of its own before its transaction; its first wait line is that of the start of the transaction of the apply, and the limit of a pooler on the wait for a server connection ends the start of that transaction.
- ADR-0072: the weakness that it kept is gone; in its list of the statements outside a transaction, the read of the settings of the session is now part of the start of the transaction of an apply, one round trip, followed by a statement inside the transaction.

### Consequences

- Good, because the writes and the commit of an apply run with the settings of the server connection where they run, also behind a connection pooler in transaction mode.
- Good, because the commit is the same one message, from the same object of the driver, so what ADR-0068 and ADR-0069 decided about it holds without a change.
- Good, because the snapshot is taken where it was, and every apply checks that it is: a read that took a snapshot would fail every apply at once.
- Good, because the start of an apply takes the same two round trips as before.
- Good, because a begin whose messages reached different server connections stops, instead of an apply whose lock lasts one statement.
- Bad, because the start of the transaction of an apply is two messages, the first of kortopi's own, so kortopi does for it what the driver does after a begin that fails, and checks what the server reports after each.
- Bad, because an error of the start no longer tells the read from `BEGIN` by its first words; both are the start of the transaction.
- Bad, because a setting that another client left on a server connection with a `SET` of its session is what the writes see there, as the statements of the application see it; kortopi cannot tell which values a client meant for its own session.
- Bad, because a setting that a supported version of PostgreSQL does not know could not be added to the settings of the writes without a way to read it that takes no snapshot.

### Confirmation

- In `internal/postgres`, against each version of PostgreSQL: `TestShowTakesNoSnapshot` and `TestBeginOutOfPlaceFailsWithNoError` run the experiments above; `TestBeginOfAnApplyTakesNoSnapshot` commits a row between the two messages and checks the snapshot, the lock, the isolation level, and the `lock_timeout`; `TestSettingsOfTheSessionReadBack` reads the settings with an empty `search_path`, an empty name in it, names with a comma and quotes, and other values with a comma or a quote, as a session that only connects shows them, and sets them back exactly by a write and by the commit; `TestSettingsAroundTheWrites` and `TestCommitWithTheSettingsOfTheSession` pin the settings of the writes and of the commit, as before.
- In `internal/postgres`, against a fake server: `TestBeginOfAnApply` pins the two messages and the commit built from the values, and `TestBeginOfAnApplyFails` pins which errors close the connection and the errors of an answer of another shape; `TestBeginWithoutATransaction` pins the errors of an answer without a transaction in progress, after each message of an apply and after the message of a plan, and that nothing follows them; `TestInterruptBetweenTheMessagesOfTheBegin` pins that an interrupt between the two messages ends the start with the interrupt alone, without a session whose end the server did not confirm; `TestBeginSQL` pins the statements of the driver's message.
- In `cmd/kortopi`, against each version of PostgreSQL, through the stand-in: `TestSettingsOfTheWritesInAPool` checks that the writes and the commit see the values of the server connection on which they run, whichever of the pool that is; it fails on the code before this decision, and on a read that is not made again after a wait, and passes on this decision. `TestWaitInAPool` and `TestLimitsOfAPooler` pin the line of the wait and the error of the start of the transaction of an apply.
- `TestStatementsOutsideATransaction` and the guard of the tests keep the rule of ADR-0072.

## Pros and Cons of the Options

### Read in the transaction, in the message that begins it

- Good, because the values come from the server connection of the transaction, before kortopi sets anything.
- Good, because the driver's transaction object begins after the read, with the statements of the commit, and commits as before.
- Good, because the number of round trips stays.
- Bad, because the start of the transaction is two messages, and kortopi sends the first itself.

### Read in the transaction, in a statement of its own after the driver's `BEGIN`

- Good, because the driver begins the transaction alone, as for a plan.
- Bad, because the driver fixes the statements of the commit when the transaction begins, before the read. The commit would need a transaction object of kortopi's own in place of the driver's, which would copy the driver and its savepoints, and cannot build all that the driver's interface asks for; or an object that commits around the driver's, which would leave the driver's believing that a transaction is still open; or the settings in a statement before `COMMIT`, which makes the commit two requests (ADR-0037).
- Bad, because a `SELECT` there would take the snapshot before the lock query; a `SHOW` would not, but nothing would check it.

### Read outside the transaction, and compare inside

- Good, because the read before the transaction stays as ADR-0037 made it.
- Bad, because the comparison has to read the values inside the transaction anyway, and those alone are the right values; on a difference, the apply could only fail for what another client did, or begin again.
- Bad, because it adds a read.

### Leave it as it is, and say so on the pages

- Good, because nothing changes.
- Bad, because the writes and the commit keep running, without a word, with the settings that another client set for its own session on another server connection, as issue 187 saw.
- Bad, because the operator can only avoid it by what every other client of the pool does.

A narrower variant was also weighed and dropped: setting each setting `TO DEFAULT` local to the write instead of reading it. The default of a setting is the value that the session had before any `SET`, so it would drop the parameters that a pooler sets for its client, and a `SET` of the application's own session on a direct connection, which ADR-0037 keeps.
