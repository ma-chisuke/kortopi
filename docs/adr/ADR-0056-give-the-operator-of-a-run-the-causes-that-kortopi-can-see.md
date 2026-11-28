---
status: accepted
date: 2026-11-28
---

# ADR-0056: Give the operator of a run the causes that kortopi can see

## Context and Problem Statement

Issue 49 lists messages that an operator reads after a failed deployment, often only in the last lines of an alert, and that sent them to the wrong place or told them nothing.
This record covers four of them:

- A commit whose wait for a synchronous standby another session cancelled is made on the server, which sends a warning that the standby may not have it. kortopi dropped the warning, printed `Applied:`, and exited with 0. An end of the session during that wait, as `pg_terminate_backend` or a fast shutdown of the server makes it, sends a warning too, and closes the connection: kortopi said that the outcome is not known, and to run `kortopi plan`, which does not show what a standby holds.
- A statement timeout during the load of a CSV file, and a full disk of the server, named the line and the column that the load had reached, as `items_1m.csv:641008`, which are not the cause.
- A declared column that another session dropped while a plan waited for the lock of the change gave `column s.kana does not exist` alone. ADR-0047 decided: "A column that another session drops after the snapshot makes the read fail with the error of PostgreSQL, such as `column s.lat does not exist`", and accepted as a consequence that it "does not say that another session changed the schema". A column dropped before the run read the catalogs was reported as a dropped table.
- An attempt to connect that `PGCONNECT_TIMEOUT` ended read `dial error: timeout: context deadline exceeded`, which names neither the setting nor the time.

It leaves the others:

- The deadlock that was reported as another transaction that changed the rows, on two lines, is the subject of ADR-0055.
- The items of a connection pooler, its own time limit on a query, a full pool, and a second apply that waits inside the pooler without a line, were not reproduced for this change, which therefore changes nothing for them.
- Two need a decision of their own, since they change what a script reads: the cause in the last line of a failed run, which ends with `kortopi: nothing was changed`, and a line after a time without an answer of the server, which a wait inside a pooler would print.
- An interrupt during the commit prints its line since ADR-0043.

Each of the four is a fact that kortopi has, or can read, when it writes the message. What should the messages say?

## Decision Drivers

- A message names the cause that kortopi can see, and claims no more.
- What a script relies on stays: the exit statuses, the form of the lines on standard error (`kortopi: <message>` and `note: <message>`), and the last line of a failed run (`kortopi: nothing was changed`).
- No check is added, and no run stops where it did not stop.

## Considered Options

- Say what kortopi can see in the messages, and give the warnings of the server as notes
- Also end an apply with another status when the replication of its commit is not confirmed
- Also put the cause into the last line of a failed run

## Decision Outcome

Chosen option: "Say what kortopi can see in the messages, and give the warnings of the server as notes", because each message then tells the operator where to look, and nothing that a script relies on changes.

The rules are as follows.

The warnings of the server:

- Each warning that the server sends to a session of a plan, an apply, or an export, or to the second session of the check of an apply (ADR-0048), is a note on standard error, `note: the server warned: <message>`, with its detail and its hint on the same line. A notice below WARNING is left out.
- A run shows the text of a warning once, and the first 10 different warnings as they come. A trigger that warns for each row of a large table would otherwise fill standard error, and a warning that repeats one above tells nothing new; ten show every warning of a run that meets a few. When the session of the run closes, before an apply prints what it wrote, one note says how many it did not show:

  ```text
  note: the server sent 16 more warnings, which kortopi did not show: 10 that repeated a warning above, and 6 after the first 10 different ones
  ```

- A warning that comes during the commit of an apply waits until the outcome of the commit is known. The warnings of the commit have a bound of their own, the first ten different ones, beyond which they are counted, and the commit holds no more of them than it shows; the warning of the wait for a synchronous standby is always shown. When the commit was made, each is a note that says so, also with a text that came before the commit, since that note tells what came of the commit. When it was not, the rule of the other warnings applies, and a text shown before is counted, not shown again. Its note comes after the line of an interrupt that came during the commit.
- kortopi knows a warning that the wait of the commit for a synchronous standby ended by the function of PostgreSQL that sends it, `SyncRepWaitForLSN`, which the server names with every message in any language, and not by its words, which are in the language of the server: the warning of a cancel has no SQLSTATE of its own, and that of an end of the session has the one of an end by an administrator, `57P01`, which other messages share. A server that names no function gets the note of the warning in its own words, without the advice.
- When the server answers the commit after such a warning, as after a cancel by `pg_cancel_backend`, the commit was made, and the apply exits with 0, as before. The note says that the changes may not be on a synchronous standby yet, and where to check them.
- When the connection ends after such a warning with no answer to the commit, as after `pg_terminate_backend` or a fast shutdown of the server, kortopi has no answer, only the word of the warning. The error is that of a commit whose outcome is not known, in its words, `the commit got no answer from the database, so it is not known whether the changes were made`, which the help of the command, the reference pages, and a script read. It adds that the server warned that the transaction had committed on it, and to check the standbys, since a plan does not show what a standby holds. The apply exits with 1, and the lines of the sequences that it had moved before the commit, which hold whether or not the commit was made, follow, as after any commit without an answer: one rule for exit status 1, that nothing was changed unless the error says that the outcome of the commit is not known, holds for it as written.
- Any error of the commit after such a warning is taken as no answer, since PostgreSQL refuses no commit after it made it: an ERROR that something between kortopi and the server sends would otherwise read as a refused commit, and so as nothing changed.

The errors of a load:

- An error of a load that no value of a row causes names the file and the table, as `<file>: load the rows of table <table>: <error>`, and not the line and the column that the load had reached.
- Such an error is one whose SQLSTATE is of a class that no value causes: a connection (08), the state of the transaction, such as its end by `transaction_timeout` from PostgreSQL 17 (25), the authorization (28), a serialization failure or a deadlock (40), insufficient resources (53), an object in the wrong state, such as a lock that is not available (55), an end of the statement by `statement_timeout`, another session, or a shutdown (57), the system (58), a snapshot too old, in PostgreSQL 15 and 16 (72), the configuration file (F0), and a foreign data wrapper (HV).
- A value can cause an error of any other class, and the error keeps its line and its column: a data exception (22), a constraint of a domain (23), a value too long for a `tsvector` (54), and an internal error (XX), which the input function of a type of an extension gives for a value that it refuses.
- The check of the values of `on_insert` keeps the classes that stop it as they did: these, a missing privilege (42501), a limit of the program (54), and an internal error (XX). It reports a value that PostgreSQL refuses as one to write again, without the SQLSTATE, which would be false for an error that does not come from the value: a missing privilege there is one that every value needs, and the server too can give the other two, as for a lookup in a cache that failed. The load keeps the error of PostgreSQL, and the line of the row that met it is true either way.

The columns that change during a run:

- A column of a declared table, declared or not, that another session dropped after the snapshot and before the run reads the catalogs stops the run as it reads them: the functions of the privileges, which read the newest catalogs, no longer find it. The error names the column, not a dropped table.
- A column that a statement of the run names, dropped or renamed after the run read the catalogs, as while the run waits for the lock of the change at its first read of the table, makes the statement fail. The error of the plan, the apply, or the export adds to the error of PostgreSQL that another session changed a column of the table after the run began, and to run again. A column that the run does not name changes nothing.
- When the check of the storage after that read finds that another session replaced the table, its error takes the place of the text of the column, since the new table may lack the column, and each is said once.

The attempts to connect:

- The line of an attempt that the connect timeout of the settings ended names the time and the setting that gave it, as the environment tells it. The driver reads `connect_timeout` from `PGCONNECT_TIMEOUT`, and from the service that `PGSERVICE` names, which wins over the environment, and keeps no record of which it took. Without a service, the line names `PGCONNECT_TIMEOUT`; with one, `connect_timeout` of the service when `PGCONNECT_TIMEOUT` is not set or holds another time, and either when they agree.
- An attempt counts as ended by the connect timeout when its error is that of the deadline of its context, `context deadline exceeded`, which the dialer of kortopi gives once the deadline has passed. A timeout of another kind, as of the system when it gives up a TCP connect that gets no answer, says no more than the error of the driver.
- The line tells an attempt that did not reach the server, which the driver reports as a `dial error`, from one that reached it and did not see the session start, which the driver reports by the step that it waited for, such as `failed to receive message`. It says what to check for each: the server, the host and the port, and the network for the first; the host and the port, the load of the server or of a connection pooler in front of it, and the authentication for the second.
- An attempt shares the connect timeout of the attempt just before it when it goes to the same address, and gets one of its own otherwise, as the driver does: with `sslmode` `prefer`, the attempt without TLS that follows the one with TLS to a host of one address shares its time, while the driver tries each address of a host of several with TLS, and then each without it, each attempt with the whole time. An attempt after one that used up the time that they share had no time left, and fails at once; its line says that an earlier attempt to the address used the time up, and not that it took the whole time.
- The second connection of the check after the deletions has a bound of its own (ADR-0048), which its error names; the line of its attempt names no setting.

This refines ADR-0047: a column that another session drops after the snapshot makes the read fail with the error of PostgreSQL, and the error now says that another session changed the column; the consequence that it does not say so no longer holds.

### Consequences

- Good, because a commit that a standby may not have is no longer a silent success, and the error of a commit whose connection ended after the warning, one whose outcome is not known, says what the warning tells.
- Good, because the error of a load that a timeout or the disk ended points at the table and the setting, not at a row that is fine.
- Good, because a change of a column during the run is named as one, and a dropped column as a column.
- Good, because the line of a connect timeout names the setting to change, also when a service sets it, and only a timeout that the setting ended gets it.
- Good, because a script that looks for the words of a commit without an answer finds them after a wait for a standby too.
- Bad, because a server that sends warnings for its own reasons adds notes to every run, which a script that treats every line of standard error as a failure would count.
- Bad, because a warning after the first ten different ones, of the run or of the commit, is not shown; the note that the session writes as it closes counts it, and the log of the server holds it.
- Bad, because the fallback attempt of `target_session_attrs` `prefer-standby`, which the driver gives a time of its own, would be said to have no time left if it went to the address of the attempt before it after that one used its time up; the case is not reproduced.
- Bad, because the exit status of an apply whose standby may lack its changes is still 0; a script that must know reads the notes.
- Bad, because the advice of the wait for a standby depends on the name of a function of PostgreSQL, which a later version may change; the tests of each version show it.

### Confirmation

- `TestServerNotes`, `TestServerNotesBound`, and `TestServerNotesOfTheCommit` in `internal/postgres` pin the notes, their bound, the bound of the warnings of the commit and those of a commit that was not made, the note of the warnings that the run did not show, and the warning of the wait for a standby from a server in another language. `TestCommitErrorAfterAStandbyWarning` pins the error of a commit after that warning, also after an ERROR.
- `TestApplyCommitWhoseStandbyWaitEnds` starts a server of its own for each version, with `synchronous_standby_names` naming a standby that does not exist, and pins the note after `pg_cancel_backend` and the error after `pg_terminate_backend`, in `make check-all`. `TestApplyNotesTheWarningsOfTheServer` pins the notes of a write and of a deferred trigger that warns at the commit with the words of that warning, and gets no advice. `TestCheckNotesTheWarningsOfTheServer` pins a warning of the second session of the check.
- `TestCommitNoteAfterTheInterrupt` in `cmd/kortopi` pins the order of the line of an interrupt and the note of the commit. `TestApplyWhoseSessionEndsDuringTheWaitForAStandby` pins the whole standard error and the exit status of an apply that moved a sequence and whose session `pg_terminate_backend` ended during the wait, on a server of its own for each version.
- `TestLoadErrorOfTheSession`, `TestRefusedValue`, and `TestLoadEndedByStatementTimeout` pin the errors of the session and of a value.
- `TestPlanOfATableChangedAfterTheSnapshot` pins the errors of a column, declared or not, dropped before and after the run read the catalogs, and of a table replaced with one that lacks a declared column. `TestApplyAndExportOfATableRewrittenAfterTheSnapshot` pins the error of an export of a dropped column, in CSV and in SQL.
- `TestConnectErrorOfATimeout` pins the line of an attempt that the connect timeout ended, from `PGCONNECT_TIMEOUT`, from a service, and from either, and the two lines of `sslmode` `prefer`; `TestTimeoutText` pins the line of a `dial error`; `TestConnectTimedOut` pins which timeouts count, a dial that the poller ended at the deadline among them; `TestCheckConnectTimeout` pins the error of the second connection of the check.

## Pros and Cons of the Options

### Say what kortopi can see in the messages, and give the warnings of the server as notes

- Good, because no status, no check, and no form of a line changes.
- Bad, because the operator of a commit whose standby may lack it has to read the notes.

### Also end an apply with another status when the replication of its commit is not confirmed

- Good, because a pipeline would stop on it.
- Bad, because the commit was made: a status of failure would say that nothing was changed, which is untrue, and a new status changes the contract of the statuses. It needs a decision of its own.

### Also put the cause into the last line of a failed run

- Good, because an alert that shows the last line would show the cause.
- Bad, because a pipeline tells the outcomes apart by that line, `kortopi: nothing was changed`, as the reference for scripts says. A change of it needs a decision of its own.

## More Information

- [Synchronous replication](https://www.postgresql.org/docs/current/warm-standby.html#SYNCHRONOUS-REPLICATION), the [codes of the errors](https://www.postgresql.org/docs/current/errcodes-appendix.html), and the [fields of a message](https://www.postgresql.org/docs/current/protocol-error-fields.html) in the documentation of PostgreSQL
