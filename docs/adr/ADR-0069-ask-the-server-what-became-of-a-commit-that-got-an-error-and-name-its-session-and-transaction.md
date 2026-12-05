---
status: accepted
date: 2026-12-05
---

# ADR-0069: Ask the server what became of a commit that got an error message, and name its session and its transaction when the outcome is not known

## Context and Problem Statement

Two issues concern what an apply says after its commit.

Issue 131. Every error message on the connection reaches kortopi as an error of PostgreSQL, whoever sent it.
kortopi took any error message of the commit whose severity is not `FATAL` or `PANIC` for a commit that PostgreSQL refused, and said `kortopi: nothing was changed`.
A connection pooler between kortopi and the server can send such a message, as when its own limit on the time of a query passes, while the server goes on with the commit that it has received.
ADR-0056 made one exception, after the warning that the wait of the commit for a synchronous standby ended: "an ERROR that something between kortopi and the server sends would otherwise read as a refused commit, and so as nothing changed".
Without that warning, the apply said that nothing was changed, with exit status 1, while the server may have made the commit; a deployment that trusts the status may then fix the declaration and apply it again, or roll back around rows that are in the database.

Issue 153. The error of a commit whose outcome is not known told the operator to run `kortopi plan` to see the state of the database.
A commit can still run on the server after kortopi has stopped waiting for it, as one that waits for a synchronous standby after the second interrupt (ADR-0043).
A plan does not see its changes until it ends, so it shows the change still to make. An apply run again then waits for the lock of kortopi, which that session holds, and the advice of that wait was to end the session with `pg_terminate_backend`, which does not undo a commit that the server has made, while a synchronous standby may lack it.

How does an apply tell a commit that PostgreSQL refused from an error message that did not come from it, and what does the error of an outcome that is not known say, so that the operator can learn the outcome?

## Decision Drivers

- An apply says that nothing was changed only when it is true (ADR-0026).
- What a pipeline reads stays: the exit statuses, and the line of an outcome that is not known, which starts with `kortopi: commit the apply: the commit got no answer from the database` ([the reference for automation](../reference/automation.md), ADR-0065).
- Once the commit has started, no cancel request leaves kortopi, the first interrupt does not end the wait for its answer, and the second ends it at once (ADR-0043).
- kortopi creates nothing in the database but temporary tables of the session (ADR-0010), and an apply needs no privilege that it did not need.
- The words of the server are believed only from the run of the server that ran the transaction.

## Considered Options

- Ask the server on the same connection what became of the transaction, by its ID
- Take an error message of the class of connection exceptions (08) for an outcome not known
- Ask the server on a new connection what became of the transaction
- Take every error message of the commit for an outcome not known

## Decision Outcome

Chosen option: "Ask the server on the same connection what became of the transaction, by its ID", because the server that ran the transaction knows its outcome, as `pg_xact_status` tells it, the connection is already open and passes where the commit passed, and a commit that PostgreSQL refused stays a refused commit.

The rules are as follows.

The identity of the commit:

- After every other step of the apply, and before the commit starts, the session reads in its transaction the ID of the transaction (`pg_current_xact_id_if_assigned()`), the process ID of the session (`pg_backend_pid()`), and the run of the server: the start of its postmaster (`pg_postmaster_start_time()`), and the time of the last reset of the statistics of its archiver (`stats_reset` of `pg_stat_get_archiver()`). Any role may call these functions.
- The read is a step before the commit, which an interrupt stops as it stops every other step. An interrupt during it stops the apply with a cancel request, as before any step of the commit: kortopi prints `kortopi: interrupted: the apply was stopped` and `kortopi: nothing was changed`. The line that the commit has started comes only once the commit starts, and a crash during the read is a crash before the commit (ADR-0068).
- The read runs in a savepoint. A transaction that had failed before refuses it; the commit then goes on as before, and PostgreSQL rolls the transaction back. A read that fails with an error message that is not `FATAL`, as for a role that lacks `EXECUTE` on one of the functions, rolls the transaction back to the savepoint. The session then reads the ID of the transaction and the process ID alone, in a savepoint of their own, and the commit goes on with them, or without the identity when that read fails too. Any other error, as of a connection that broke, stops the apply before it sends the commit, with the error `commit the apply: read the ID of the transaction before the commit: ...`, and nothing was changed.
- The start of the postmaster tells another server, or the same server after a restart, but not the restart that follows a crash of one of its processes, which keeps the postmaster. After such a crash, recovery can give the ID of a transaction whose records were lost to a new transaction, as the experiments below found on PostgreSQL 18, and the server would then answer for that transaction. The restart after a crash resets the statistics of the server, and so the time of the last reset of those of the archiver, which a clean restart keeps; with the start of the postmaster, it tells the run of a server.

The question:

- The session asks only when the answer of the commit is an error message that is neither `FATAL` nor `PANIC`, nor the error of a transaction that had failed before (`25P02`), when it read the ID of the transaction and the run of the server, and when the second interrupt has not come.
- It asks on the connection of the commit, outside the transaction, in one query: `pg_xact_status` of the ID, `pg_is_in_recovery()`, and the run of the server. It believes the answer only when the run is the one that it read before the commit, and the server is not in recovery, as a standby is.
- While the server says that the transaction is in progress, the session asks again every 100 milliseconds, up to 2 seconds after the answer of the commit. A connection pooler that ends a query may cancel it on the server, and a cancel settles a commit within milliseconds, as the experiments found: committed during the wait for a standby, aborted during a deferred trigger. A commit that waits for a standby or for a lock can take any time, and kortopi does not wait for it: 2 seconds is the bound of the reads after a failure (ADR-0055), well under the 5 seconds of an interrupt (ADR-0043).
- No cancel request leaves kortopi during the question, as during the commit. The bound and the second interrupt end the wait for an answer with a deadline that has passed, which closes the connection, and the last answer stands. The cause says which of them ended the wait:

  ```text
  and then the server did not answer the question of what became of the transaction within 2s
  and then, as the session asked the server what became of the transaction, a second interrupt gave up the wait for the answer
  and then the server said that the transaction was still in progress, until a second interrupt gave up the wait for the answer
  ```

- The first interrupt does not end the question: its line said that kortopi waits for the answer of the database, so that the outcome is known.
- The driver closes the connection itself after an error message whose `ReadyForQuery` does not say that no transaction is open, which PostgreSQL never sends after `COMMIT`. The session cannot ask then, and the cause says `and then the connection had closed, so the session could not ask the server what became of the transaction`.
- A pooler that relays the late answer of the server to the commit after its own error message leaves that answer before the answer of the question. The driver reads it as the description of the question, which then fails, and the outcome is not known. A status comes only from the answer to the question, so kortopi never reads a status that the server did not send.
- The server says that the transaction aborted: the commit was refused, as before. The error is the error message with its advice, and the last line says that nothing was changed.
- The server says that the transaction committed: the commit was made. The apply goes on as after any commit, with exit status 0, and a note says what came instead of the answer:

  ```text
  note: the commit was made, although its answer was an error that did not come from the commit of PostgreSQL, such as one of a connection pooler between kortopi and the server: ERROR: query timeout (SQLSTATE 08P01): the server confirms that the transaction committed
  ```

- Anything else is an outcome not known: the transaction in progress when the wait ends, a server that no longer knows the transaction, another run of the server, a server in recovery, and a question that failed. Its cause is the error message, and what the question found, as:

  ```text
  (cause: ERROR: query timeout (SQLSTATE 08P01), and then the server said that the transaction was still in progress)
  ```

- After the warning that the wait for a synchronous standby ended (ADR-0056), a commit that the server confirms is a commit made, with the note of the warning and the note above. Otherwise the error is that of ADR-0056, with the session and the transaction as below.
- A `FATAL` or `PANIC` error, a connection that broke, a timeout, and the second interrupt give an outcome not known, with no question and no new connection. So does an error message when the session could not read the run of the server, as it could not tell whether the server that answers ran the transaction.

The error of an outcome not known:

- It keeps its first words, and says when a plan can tell the outcome, which session runs the commit, and how to ask the server:

  ```text
  kortopi: commit the apply: the commit got no answer from the database, so it is not known whether the changes were made: run kortopi plan to see the state of the database once the session of the apply has ended its commit on the server, as a plan does not see the changes before: the session is pid 567 in pg_stat_activity, and SELECT pg_xact_status('1234') on that server tells what became of its transaction: committed, aborted, or in progress, unless the server has restarted or failed over since: the pid and the ID can then name another session and another transaction, and only a plan tells (cause: a second interrupt gave up the wait for the answer)
  ```

- The names hold only on the run of the server that ran the transaction. After a restart that follows a crash, or a failover, the server can give the ID to another transaction, and the process ID to another process, and the question then answers for them. kortopi cannot see such a restart when it writes the error, so the advice says it, and that only a plan tells then. Before another transaction takes the ID, the question can also fail with `transaction ID ... is in the future`.
- Every such error says it: of a connection that broke, of a `FATAL` error, of the second interrupt, of an error message that the question could not place, and of a crash once the commit has started (ADR-0068), for which the session hands the words to the command right before it sends the commit. The error after the warning of the wait for a standby (ADR-0056) says the same, after its own first words.
- Without the run of the server, it names the session and the transaction all the same. Without the ID of the transaction and the process ID, it names the process of the session as the session read it when its transaction began, which is the same in the same transaction; without either, it says the first part alone.

The wait for another apply:

- The advice of an apply whose wait for the lock of kortopi ended adds that ending a session in its commit does not undo a commit that the server has made, as for a session that waits for a synchronous standby: the commit stays on that server, and a synchronous standby may lack it, so run `kortopi plan` after ending the session, before applying again.

This refines three records:

- ADR-0026: "When PostgreSQL rejects the commit, for example because a deferred foreign key fails, nothing was changed either." kortopi now takes an error message for a rejection only when the server says that the transaction aborted. "It says so, does not say that nothing was changed, and tells the user to run `kortopi plan` to see the state." The error now says to run it once the session has ended its commit, and names the session and the question to the server.
- ADR-0043: the message of the second interrupt that it quotes now names the session and the transaction, and the wait for the answer of the commit includes the question, which the second interrupt ends too, without a cancel request. The read before the commit is a step before the commit, which an interrupt stops with a cancel request.
- ADR-0056: "Any error of the commit after such a warning is taken as no answer", since an ERROR that something between kortopi and the server sends would otherwise read as a refused commit. Such an error is no longer read as a refused commit without the warning either, unless the server says that the transaction aborted; after the warning, a commit that the server confirms is a commit made.

### Consequences

- Good, because a commit that a connection pooler answered with an error message, and that the server made, is reported as made, with exit status 0 and a note of the error.
- Good, because `kortopi: nothing was changed` after an error message of the commit holds: the server that ran the transaction said that it aborted.
- Good, because the error of an outcome not known names the session and the transaction, so the operator can ask the server, and knows that a plan tells the outcome only once the session has ended its commit.
- Good, because the words that a pipeline looks for, and the exit statuses, do not change.
- Good, because an interrupt during the read before the commit stops the apply, which changed nothing, as during any step before the commit.
- Bad, because every commit takes four more round trips before it: the savepoint, two for the read, as the session describes each query before it runs it, and the release of the savepoint. Each question after an error message of the commit takes two more, so a commit that PostgreSQL refuses takes two more after it. A role that lacks `EXECUTE` on one of the functions takes four more for the second read.
- Bad, because an error message of PostgreSQL that refuses the commit gives an outcome not known when the question cannot be asked: after the second interrupt, when the connection breaks after the message, when the read before the commit failed, and when the session could not read the run of the server. The error then says to look, which is true.
- Bad, because the names in the error hold only until the server restarts or fails over; after that, only a plan tells, as the error says.
- Bad, because a reset of the statistics of the archiver, by `pg_stat_reset_shared`, between the commit and the question gives an outcome not known for a commit that the server knows.
- Bad, because a later version of PostgreSQL that kept the statistics across the restart after a crash would let the check of the run miss that restart; the experiments covered PostgreSQL 15 and 18, and no test can make the crash.
- Bad, because a commit still in progress after 2 seconds, as one that waits for a standby, is an outcome not known.

### Confirmation

- In `internal/apply`, `TestUnknownOutcomeError` pins the error of an outcome not known, its first words, and its causes. `TestRunPrepareCommit` pins that the read before the commit runs after the moves of the sequences, that an interrupt reaches it, and that the interrupt or an error of the read stops the apply before the commit.
- In `internal/postgres`, `TestCommitOutcome` pins the outcome of each answer of the commit and of each answer of the server, `TestCommitIdentityJudge` the check of the run of the server, the restart after a crash among them, `TestAskCommit` when the session asks and how often, `TestAskCommitEnded` what the cause says when the bound or the second interrupt ended the question, `TestIdentityAdvice` the names in the advice and their condition, `TestCommitWithoutTheIdentity` the commit without the identity and without the run of the server, `TestPrepareCommit` the read before the commit, `TestCommitStartingAdvice` the words that the session hands to the command, `TestCommitGivenUp` the second interrupt, and `TestCommitErrorAfterAStandbyWarning` the error and the notes after the warning of a standby. `TestCommitWithoutAnAnswer` ends the session during the commit, between the read and the commit, and before the read. `TestCommitWhoseIdentityCannotBeRead` commits as a role without `EXECUTE` on the function of the archiver, which reads the transaction and the session alone, and on `pg_current_xact_id_if_assigned()`, which reads nothing. `TestApplyCommitWhoseStandbyWaitEnds` pins the error with the session and the transaction. These three run on each version, in `make check-all`. `TestExplainWait` pins the advice of the wait for another apply.
- In `cmd/kortopi`, `TestCommitAnsweredByAPooler` puts a proxy that speaks the protocol of PostgreSQL between kortopi and each version, and pins the whole output, the exit status, and the rows: a commit that the proxy passes and answers with an error message, one that it rolls back instead, and one that waits for a synchronous standby while the proxy answers and gives the client a new connection, as a pooler in transaction mode does; and, without the proxy, a deferred foreign key that refuses the commit, whose output is what it was. With the question taken out, the first case printed `kortopi: commit: query timeout` and `kortopi: nothing was changed` with exit status 1, while the rows were committed. `TestInterruptedCommitCommand` pins the error after the second interrupt with the session and the transaction, that the session then runs its commit and the transaction is in progress, the plan that still shows the change, and the advice of the next apply. `TestApplyWhoseSessionEndsDuringTheWaitForAStandby` and `TestCrashCommand` pin the error of a standby and of a crash with the session and the transaction, and `TestCrashOfARun` the words that the session hands to the report of a crash, and a crash during the read before the commit.
- In `cmd/kortopi`, `TestCommitQuestionThroughAPooler` puts the proxy in front of each version again, and pins what kortopi says when the proxy holds the question until its bound, when the second interrupt comes during the question, which ends at once, and when the first interrupt comes during it, after which the server answers. No cancel request reaches the proxy in these cases. It pins an interrupt during the read before the commit, which the proxy holds until the cancel request reaches it: the apply stops, and no `COMMIT` comes. It also pins an error whose `ReadyForQuery` is not idle, and the late answer of the commit after the error of the proxy, which give an outcome not known. `TestInterruptBeforeTheCommit` pins the lines of an interrupt during the read.

## Pros and Cons of the Options

### Ask the server on the same connection what became of the transaction, by its ID

- Good, because the server that ran the transaction answers, and the answer of a commit that PostgreSQL refused stays a refused commit.
- Good, because the connection passed the commit, so it reaches the server without a new connection, a password, or a place in the pool.
- Bad, because some poolers leave the question without an answer, and the outcome not known: one that closes the connection after its error message; one whose `ReadyForQuery` after the message does not say idle, which makes the driver close the connection; and one that relays the late answer of the server on it after the message.

### Take an error message of the class of connection exceptions (08) for an outcome not known

- Good, because it needs no question: PostgreSQL does not refuse a commit with such an error while it keeps the session.
- Bad, because nothing tells the class that a pooler uses: issue 125 did not record the code of the limit on the time of a query, and a pooler can send another class, as of a cancel (57014), which PostgreSQL also sends for a commit that it refused.
- Bad, because a commit that the server made is still an outcome not known, and the error does not say how to learn it.

### Ask the server on a new connection what became of the transaction

- Good, because it can ask also after a pooler closed the connection of the commit, or after a `FATAL` error.
- Bad, because the new connection goes through the same pooler, can wait in its queue when the pool is full, needs the password and the settings again, and is a connection that the user did not ask for, all after the commit.
- Bad, because after a `FATAL` error or a connection that broke, the server may not have finished the commit yet, so the answer is often in progress, and the error says how to ask anyway.

### Take every error message of the commit for an outcome not known

- Good, because it is never wrong.
- Bad, because a commit that a deferred foreign key or a serialization failure refused, the common case, would no longer say that nothing was changed, and a pipeline could not run the apply again after a fix.

## More Information

The experiments, by hand on PostgreSQL 15.20 and 18.7 in containers, with a role without privileges for the questions:

- A commit that waits for a synchronous standby that does not exist has `pg_xact_status` `in progress`, from another session. After `pg_terminate_backend` of its session, it is `committed`, and its row is visible; the session got the warning of the wait, and then lost its connection.
- A commit that a deferred foreign key refuses: on the same connection, after the error, `pg_xact_status` is `aborted`.
- `pg_cancel_backend` during the wait for a synchronous standby: the warning, and `committed`. A cancel during a deferred trigger that sleeps: `in progress` during the trigger, and `aborted` after the cancel.
- A role without privileges may call `pg_xact_status`, `pg_postmaster_start_time`, `pg_is_in_recovery`, `pg_current_xact_id_if_assigned`, and `pg_stat_get_archiver`.
- A crash of a backend (`kill -9`), after which the server ends every process and recovers, keeps `pg_postmaster_start_time()`. On PostgreSQL 18, a transaction that had written a row and waited, whose records were not flushed, had ID 776; after recovery, `pg_xact_status('776')` said that the ID is in the future, and the next transaction got 776. On PostgreSQL 15, whose records were flushed, the ID was `aborted`, and the next transaction got the next ID. The position of insertion of the WAL after recovery was beyond the one before the crash, so it cannot tell the crash.
- The restart after that crash set `stats_reset` of `pg_stat_archiver` and `pg_stat_get_bgwriter_stat_reset_time()` to the time of recovery; a clean restart kept both, and changed the start of the postmaster.
- A review of this record reproduced a wrong answer to the question that the advice gives, by hand on PostgreSQL 18.7. The session had process ID 823 and transaction ID 803. After a crash and recovery, `SELECT pg_xact_status('803')` said that the ID is in the future. An `INSERT` then got 803, and the question answered `committed`, while a plan still showed the change.

What still gets through:

- A process ID and a transaction ID that a restart or a failover gave to another process and another transaction, when the operator runs the question that the advice gives: the question answers for them. The advice says so.
- A question that a pooler routes to another server whose postmaster started at the same microsecond, with the same time of the last reset.
- A server whose statistics a version of PostgreSQL keeps across the restart after a crash, as above.
- A transaction without an ID, which wrote nothing: the session cannot ask, and an error message of its commit gives an outcome not known. An apply writes temporary tables before its commit, which gives its transaction an ID.
- A transaction so old that the server no longer knows it, for which `pg_xact_status` answers NULL: an outcome not known.
