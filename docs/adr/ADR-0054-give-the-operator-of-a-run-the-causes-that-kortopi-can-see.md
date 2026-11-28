---
status: accepted
date: 2026-11-28
---

# ADR-0054: Give the operator of a run the causes that kortopi can see

## Context and Problem Statement

Issue 49 lists messages that an operator reads after a failed deployment, often only in the last lines of an alert, and that sent them to the wrong place or told them nothing:

- A commit whose wait for a synchronous standby another session cancelled is made on the server, which sends a warning that the standby may not have it. kortopi dropped the warning, printed `Applied:`, and exited with 0.
- A statement timeout during the load of a CSV file, and a full disk of the server, named the line and the column that the load had reached, as `items_1m.csv:641008`, which are not the cause.
- A declared column that another session dropped while a plan waited for the lock of the change gave `column s.kana does not exist` alone. ADR-0047 decided: "A column that another session drops after the snapshot makes the read fail with the error of PostgreSQL, such as `column s.lat does not exist`", and accepted as a consequence that it "does not say that another session changed the schema". A column dropped before the run read the catalogs was reported as a dropped table.
- An attempt to connect that `PGCONNECT_TIMEOUT` ended read `dial error: timeout: context deadline exceeded`, which names neither the setting nor the time.

Each of these is a fact that kortopi has, or can read, when it writes the message. What should the messages say, and what is left for decisions that change more than the words?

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

- Each warning that the server sends to a session of a plan, an apply, or an export is a note on standard error, `note: the server warned: <message>`, with its detail and its hint on the same line. A notice below WARNING is left out.
- A warning that comes during the commit of an apply waits until the outcome of the commit is known, and the note of a commit that was made says that it was made. PostgreSQL sends the warning of a wait for a synchronous standby that another session cancelled without a SQLSTATE of its own, so a warning of such a commit whose message speaks of synchronous replication, on a server whose messages are in English, also says that the standby may not have the changes yet, and where to check them. The apply exits with 0, as before.
- An error of a load that no row causes names the file and the table, as `<file>: load the rows of table <table>: <error>`, and not the line and the column that the load had reached. Such an error is one whose SQLSTATE is of the classes of a connection, a conflict with another transaction, a lack of resources, an object in the wrong state, an operator, the system, or an internal error: 08, 40, 53, 55, 57, 58, and XX. Every other error of a load keeps its line and its column.
- A column that another session dropped or renamed after the run read the catalogs, which the first read of the rows does not find, adds to the error of PostgreSQL that another session changed a column of the table after the run began, and to run again. A column dropped before the run read the catalogs, which the functions of the privileges no longer find, is named as a dropped column, not as a dropped table.
- The line of an attempt to connect that ended with a deadline, when the settings hold a connect timeout, names the timeout, the settings that give it, and what to check.

This refines ADR-0047: a column that another session drops after the snapshot makes the read fail with the error of PostgreSQL, and the error now says that another session changed the column; the consequence that it does not say so no longer holds.

### Consequences

- Good, because a commit that a standby may not have is no longer a silent success.
- Good, because the error of a load that a timeout or the disk ended points at the table and the setting, not at a row that is fine.
- Good, because a change of a column during the run is named as one, and a dropped column as a column.
- Bad, because a server that sends warnings for its own reasons adds notes to every run, which a script that treats every line of standard error as a failure would count.
- Bad, because the exit status of an apply whose standby may lack its changes is still 0; a script that must know reads the notes.

### Confirmation

- `TestServerNotes` in `internal/postgres` pins the notes, and `TestApplyNotesTheWarningsOfTheServer` pins the note of a warning of a write and of the warning of a cancelled wait for a synchronous standby at the commit, which a deferred trigger raises, on each version, in `make check-all`.
- `TestLoadErrorNotOfARow` and `TestLoadEndedByStatementTimeout` pin the error of a load that no row stopped.
- `TestPlanOfATableChangedAfterTheSnapshot` pins the errors of a column dropped before and after the run read the catalogs.
- `TestConnectErrorOfATimeout` pins the line of an attempt that the connect timeout ended.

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

- [Synchronous replication](https://www.postgresql.org/docs/current/warm-standby.html#SYNCHRONOUS-REPLICATION) and the [codes of the errors](https://www.postgresql.org/docs/current/errcodes-appendix.html) in the documentation of PostgreSQL
