# Run kortopi from scripts

kortopi runs unattended in three places: at deploy time, in the check of a pull request, and in a scheduled job.
This page gives the shape of each run, and what a script can rely on.
The commands are those of [kortopi plan](plan.md), [kortopi apply](apply.md), and [kortopi export](export.md).

## What a script can rely on

- Standard output gets the plan, of `kortopi plan` and of `kortopi apply`, and the lines of what an apply wrote. Standard error gets the errors, one line each as `kortopi: <message>`, except a failed connection, which adds a line for each attempt to connect ([kortopi plan](plan.md#connect-to-the-database)), and a crash, whose stack follows its error ([A crash of kortopi](#a-crash-of-kortopi)). It also gets the notes as `note: <message>`, among them each warning that the server sends during the run, and three lines that start with `kortopi:` and are no errors: the line of an apply that waits for another apply, the line of a step of the opening of a run that has had no answer from the database for 5 seconds, `kortopi: still waiting for database ...` ([kortopi plan](plan.md#a-wait-for-the-database-and-an-error-that-did-not-come-from-postgresql)), and the line of an interrupt that comes after the commit has started.
- A write to standard output that fails, as on a device that is full, or into a pipe whose reader has gone, as after `| head` once `head` has exited, fails a plan, an apply, an export, `kortopi version`, or a help, with an error on standard error. `kortopi version` and `kortopi --version` then end with 1 and `kortopi: write the version: ...`, and `kortopi help`, `kortopi help <command>`, `kortopi --help`, `kortopi -h`, and `--help` or `-h` of a command, with 1 and `kortopi: write the help: ...`. A plan then ends with 1, also with `--exit-code`. An apply that committed nothing then ends with 1 and `kortopi: nothing was changed`: one whose plan could not be written, and one whose only differences are deletions that it left out and whose result could not be written. An apply ends with 0 and a line that says that it committed its changes when its result could not be written after its commit ([kortopi apply](apply.md#read-the-output)). An export moves every file into place, ends with 1, and names the files ([kortopi export](export.md#output-and-errors)). A plan that the pipe takes whole before its reader exits ends as before, and a write that comes after the reader has exited, or that the pipe has not taken whole by then, fails. When standard error has lost its reader too, as with `2>&1`, its lines are lost. The status still tells the outcome of a plan. An apply loses what only its last line says: a commit whose outcome is not known ends with 1, as a failure that changed nothing does, and so does a failure after the apply moved sequences. An export then ends with 1 when it moved every file, for the failed write to standard output, and when it failed before it wrote any file, so its status does not say which files it wrote: only the data directory does.
- A write to standard error that fails, as on a device that is full, or into a pipe whose reader has gone, as in `kortopi apply 2>&1 >out | true`, never fails a run: the line is lost, and the run goes on and ends with the status of its outcome. So an export whose note cannot be written, as for a table without a primary key, writes its files, and an apply whose note of a warning of the server cannot be written goes on to its commit.
- A plan never changes the database, so it can run as often as needed.
- An apply of a declaration that is applied already changes nothing, and prints the empty plan. A failed apply changed nothing, unless its error says that the outcome of the commit is not known: run `kortopi plan` to see the state then, once the session of the apply has ended its commit ([kortopi apply](apply.md#read-the-output)). After an error in the database or in the files, the last line of standard error is `kortopi: nothing was changed`, which goes on with `but the sequences that the apply had moved before its commit, ...` when a commit failed after the apply moved sequences, which a rollback does not move back ([kortopi apply](apply.md#sequences)); after a mistake in the flags, the usage of the command ends the output instead. An apply can therefore run again after any failure.
- The settings of the connection come from the environment variables of libpq ([kortopi plan](plan.md#connect-to-the-database)). There is no flag for the password: give it in `PGPASSWORD` from the secrets of the pipeline, or in a password file.

| Command | 0 | 1 | 2 |
|---|---|---|---|
| `kortopi plan` | the plan was made | the plan failed | never |
| `kortopi plan --exit-code` | there is nothing to apply | the plan failed | the plan is not empty |
| `kortopi apply` | the apply committed, or there was nothing to change | the apply failed | never |
| `kortopi export` | every file was written | the export failed | never |
| `kortopi version`, `kortopi --version` | the version was written | the version could not be written, or the command got a flag that it does not take, or an argument | never |
| `kortopi help`, `kortopi help <command>`, `kortopi --help`, `kortopi -h`, and `--help` or `-h` of a command | the help was written | the help could not be written, or the help named something that has no help | never |

These are the statuses that kortopi gives.
A crash that kortopi cannot report ends it with a status of the runtime of Go instead: 134 on Linux and macOS, and 2 on Windows, before kortopi starts, and on a system that refuses what kortopi sets up for such a crash ([A crash of kortopi](#a-crash-of-kortopi)).

A pipeline tells the outcomes apart by the status and the last line of standard error, and a commit whose outcome is not known by a line of its own:

- 2, from `kortopi plan --exit-code`: the plan is not empty. Show it for a review, or report the drift. A crash that kortopi cannot report can end it with 2 too, as on Windows: a plan that is not empty prints its summary line, which starts with `Plan:`, on standard output, and a crash never does ([A scheduled drift check](#a-scheduled-drift-check)).
- 1, with `kortopi: nothing was changed` last, or that line with the sequences that it names: fix what the error names, and run again.
- 1, with a line that starts with `kortopi: internal error:`: kortopi stopped on a bug of its own. The last line still says the outcome, as after any failure: `kortopi: nothing was changed` for an apply before its commit, and the message of the unknown outcome below, with its lines on the sequences, for one whose commit had started ([A crash of kortopi](#a-crash-of-kortopi)). Report the bug with all of standard error.
- 1, with a line that starts with `kortopi: commit the apply: the commit got no answer from the database`: the outcome of the commit is not known. Lines on the sequences can follow that line, the last of them a `note:`, so look for it among all the lines of standard error, not in the last one. Once the session of the apply has ended its commit, run `kortopi plan` to see whether the commit was made, and apply again if it was not ([kortopi apply](apply.md#read-the-output)). The message names that session by its pid in `pg_stat_activity`, and gives the query `SELECT pg_xact_status('<ID>')` that tells on that server what became of its transaction. Both hold only until the server restarts or fails over, after which only a plan tells, as the message says. An error message that answers the commit, as a connection pooler can send, gives this line only when the server does not confirm the outcome: a commit that the server confirms ends with 0 and a `note:` that names the error, and one that it aborted with `kortopi: nothing was changed`. A connection that closed after the message, or before the answer without one, leaves no connection to ask on, and gives this line. When the message adds that the server warned that the transaction had committed on it, a plan shows whether the changes are on that server, but not what a standby holds: check the standbys as the message says.
- 1, with the usage of the command last: correct the flags.
- 1, from `kortopi export`: the error names the files that the export wrote, or says that it wrote none, or is a mistake that the export found before it wrote anything. An export whose standard output cannot be written moves every file into place all the same, unless a move fails, and its error names the files in place, after the error of the write: standard output then stops at the write that failed, which can leave its line cut off, and lacks the summary ([kortopi export](export.md#output-and-errors)). A pipe whose reader has gone, as after `| true`, is such a write. An export whose connection closed with its transaction open before it began to write, as while it found its tables, ends with the line of a session that may still run on the server, after its error ([A run that breaks off](#a-run-that-breaks-off)). An error of the rollback alone, `roll back the transaction of the export: ...`, comes after every file was written ([kortopi export](export.md#output-and-errors)).
- A status above 128, as 137 for SIGKILL, or 134 for SIGABRT, which ends a crash that kortopi cannot report: a signal ended kortopi, maybe before it could end its session, which can stay on the server and hold its locks ([A run that breaks off](#a-run-that-breaks-off)). An apply that had sent its commit may have committed: run `kortopi plan` to see the state, once its session has ended. kortopi catches SIGINT and SIGTERM, and exits with 1 after them, but for an apply whose commit had started and was then made, which exits with 0 ([kortopi apply](apply.md#interrupt-an-apply)). After a second signal, it no longer catches them, and a third one ends it with such a status. kortopi ignores SIGPIPE, so a pipe whose reader has gone never ends it with 141: the write fails, and the run ends as after any failed write to standard output or standard error, above.

### The cause of a failure

The last line of standard error says the outcome of a run, not its cause.
The cause is the error, which kortopi prints when the run has stopped, after every warning of the server and the lines of a wait and of an interrupt during the commit: right before `kortopi: nothing was changed` in a failed apply, and last in a failed plan or export, where an export that failed as it wrote its files, or that an interrupt stopped, ends its error with the line that says which files were written, `kortopi: no file was written` after an interrupt.
The line of a session that may still run on the server, or whose end the server did not confirm after an interrupt, follows the error, and comes before the line of the outcome: before `kortopi: nothing was changed`, and before the line of an export that says which files were written; a plan, which has no line of the outcome, ends with it, as does an export that failed before it began to write, unless an interrupt stopped it ([A run that breaks off](#a-run-that-breaks-off)).
A crash that kortopi reports is the exception: the stack of the crash follows its error, and a line of the outcome ends a plan and an export too ([A crash of kortopi](#a-crash-of-kortopi)).
It can take several lines: a failed connection takes a line for each attempt, and an apply that lacks several privileges a line for each.
Every line of an error starts with `kortopi:`, also after a mistake in the flags, where the usage follows the error, and after a commit whose outcome is not known, where lines on the sequences can follow it ([kortopi apply](apply.md#read-the-output)).

An alert or a notification of a failed run that shows the last line alone shows `kortopi: nothing was changed`, and no cause.
Give it every line of standard error that starts with `kortopi:`, or all of standard error, which also holds the notes, such as the warnings of the server.
An apply with `PGHOST=127.0.0.1,127.0.0.1` and `PGPORT=5432,5433`, where no server listened, printed nothing on standard output, and this on standard error:

```text
kortopi: cannot connect to database "app" as user "app_owner":
kortopi:   127.0.0.1:5432 (127.0.0.1): dial error: dial tcp 127.0.0.1:5432: connect: connection refused
kortopi:   127.0.0.1:5433 (127.0.0.1): dial error: dial tcp 127.0.0.1:5433: connect: connection refused
kortopi: nothing was changed
```

### A crash of kortopi

A bug of kortopi can make it crash.
kortopi reports a panic of its own code, the way that most bugs of a program in Go end, and the runtime of Go ends the run on every other crash:

| Crash | Linux, macOS | Windows |
|---|---|---|
| a panic of kortopi, in any goroutine that kortopi starts, or in a function of kortopi that the driver of the database runs | 1, with the lines of kortopi | 1, with the lines of kortopi |
| a panic in a goroutine of a library, a fatal error of the runtime, or SIGQUIT, which Windows does not have | 134, for SIGABRT, with the report of the runtime; 2 on a system that refuses the setup below | 2, with the report of the runtime |
| a crash before kortopi starts, as the runtime and the packages of the binary set themselves up | 2, with the report of the runtime | 2, with the report of the runtime |

A plan with `--exit-code` whose session a test made panic, as a bug would, exited with 1 and printed this on standard error, here with the stack cut short:

```text
kortopi: internal error: a panic that a test staged: kortopi stopped on a bug of its own: report it, with the stack that follows
goroutine 1 [running]:
runtime/debug.Stack()
...
kortopi: the plan was stopped, and the database is as it was
```

- The first line is the error, with the value of the panic. The stack of the goroutine that panicked follows, and its lines do not start with `kortopi:`: an alert that takes those lines shows the error and the outcome, and the report of the bug needs all of standard error ([The cause of a failure](#the-cause-of-a-failure)).
- The last line says the outcome:
  - A plan: `kortopi: the plan was stopped, and the database is as it was`.
  - An apply before its commit: `kortopi: nothing was changed`, or that line with the sequences that the apply had moved or may have moved, which a rollback does not move back ([kortopi apply](apply.md#read-the-output)).
  - An apply once its commit has started: the message of a commit without an answer, with the cause `kortopi stopped on an internal error after the commit had started`, also when the answer had come, and the lines on the sequences that follow such a message: those that stay moved, and a note for each sequence that the apply left behind, which needs its move if the commit was made ([kortopi apply](apply.md#read-the-output)). Run `kortopi plan` to see whether the commit was made, once the session of the apply has ended its commit.
  - An export: `kortopi: the export was stopped: ...`, which says that it may have written files, and left temporary files whose names start with a dot and end with `.tmp` ([kortopi export](export.md#output-and-errors)).
- The line of the outcome is the last line of kortopi. Once the report has begun, the run writes no more lines, an apply neither commits nor moves a sequence, and the status is 1. Only the report of the runtime can follow it, when a crash that kortopi cannot report comes during the report.
- A second bug that stops the report as it writes the outcome gets an error and a stack of its own, and the report then ends with the outcome that kortopi knows without the names of the sequences: an apply says `kortopi: nothing was changed` only when it had neither moved a sequence nor started its commit.
- Once the command has its session, a panic of the goroutine that runs the command closes the session before the report, as an error does, and the server rolls back a transaction that had not committed. A commit that the panic cut off before its answer is not cancelled: the server finishes it. A panic of another goroutine of kortopi, or of a function of kortopi that the driver runs, ends the process at once, since the run may wait for the server, and leaves the session to the server, as SIGKILL does ([A run that breaks off](#a-run-that-breaks-off)). Either way, a transaction that had not committed rolls back.

On the other crashes, the runtime prints its report on standard error: the error, as `panic: ...`, `fatal error: ...`, or `SIGQUIT: quit`, and the stack of every goroutine. kortopi prints no line then, so no line of the outcome either, and the session of the run is left to the server.
On Linux and macOS, kortopi has the runtime end such a crash with SIGABRT, so that its status never reads as a drift. It first keeps the system from writing a core file, which would hold the memory of the process, the password and the rows among them, also where the system pipes core files to a program. macOS still writes a crash report to `~/Library/Logs/DiagnosticReports`, with the stacks of the threads and the registers of the thread that aborted, but not the memory of the process.
On Linux, this makes the process not dumpable: a debugger of the same user can no longer attach to it, and its files under `/proc`, its environment among them, belong to root, while kortopi still reads its own descriptors, such as a password file given as `/dev/fd/3`.
kortopi also raises the level of `GOTRACEBACK` to `crash`, so a lower level in the environment, such as `none` or `single`, does not shorten the report of such a crash.
When the system refuses to set the limit of a core file, or the attribute on Linux, as a filter of system calls of a container can, kortopi leaves the runtime as it is, and prints nothing about it: such a crash then ends with status 2, and still writes no core file once the limit is set.
On Windows, the runtime ends such a crash with status 2, as `kortopi plan --exit-code` ends a plan that is not empty; so does a crash in the start of the runtime, on every platform.

A script stays right on every platform when it reads 2 as a drift only with the summary line of the plan on standard output, as the [drift check](#a-scheduled-drift-check) does, and any other status but 0 as a failure.
After a status above 128 from an apply, run `kortopi plan` to see what the apply changed.

## At deploy time

Apply the rows after the schema, in the same deployment:

```sh
export PGHOST=db.example.test PGDATABASE=app PGUSER=app_owner
export PGPASSWORD="$APP_OWNER_PASSWORD"
kortopi apply --dir data --lock-timeout 10s
```

- Start the apply once the schema change of the deployment has committed. A change that rewrites, truncates, or replaces a declared table, or attaches or detaches one of its partitions, after the apply began stops the apply before it writes anything, with exit status 1: run it again then ([kortopi plan](plan.md#a-schema-change-during-a-run)).
- Run the apply as the role that owns the declared tables, or as a role that has [what an apply needs](apply.md#what-an-apply-needs). With one owner role for each schema, run one apply for each schema, with `--schema`. Two schemas whose tables reference each other in both directions then take new rows that need each other only in one apply, as a role that may write both, or in two deployments ([kortopi apply](apply.md#one-apply-for-each-schema)).
- Give the apply a lock timeout with `--lock-timeout`. Without one, an apply waits without limit while another session holds a lock on a declared table, or on the rows that it writes, and the deployment waits with it. With one, the apply stops with an error that says so, and changes nothing ([kortopi plan](plan.md#wait-for-a-lock)). Use the flag, not `PGOPTIONS`: behind a connection pooler in transaction mode, `PGOPTIONS` does not reach the server, and the run fails to connect or waits without the limit ([Connection settings](plan.md#connection-settings)).
- A runner that cancels a job sends kortopi SIGTERM, or SIGINT. Before the commit, kortopi asks the server to cancel its statement, rolls back, and exits with status 1 within 5 seconds, or within 10 seconds during the check after the deletions, which ends a second session too, with `kortopi: nothing was changed` last; when the server did not confirm the end of the session in that time, a line before it gives a statement that finds the session in `pg_stat_activity` and ends it, or, before kortopi has read the process ID of the session, as while it waits in a connection pooler, to end a session found by its name only when no other run with that name is in progress. Once the commit has started, kortopi says that it waits for the answer, and a second signal gives up the wait with the message of the unknown outcome: run `kortopi plan` once the session of the apply has ended its commit. A runner that kills the process before that leaves the outcome to the server ([kortopi apply](apply.md#interrupt-an-apply)), and the session too, until the server ends it ([A run that breaks off](#a-run-that-breaks-off)).
- Exit status 1 means that the apply changed nothing, unless its error says that the outcome of the commit is not known. The deployment can run the apply again after a fix. An apply that failed on a concurrent change passes on a later run only when the application does not update the rows that it changes meanwhile ([kortopi apply](apply.md#a-concurrent-change)).
- Decide about deletions for each pipeline. Without `--allow-delete`, an apply leaves the rows that tables of mode `sync` should lose, says so in a line `Not deleted: ...`, and exits with 0. With `--allow-delete`, it deletes them, within `--max-delete`, 100 rows by default, which counts the rows to delete and every row that foreign keys delete or change with them, at every depth ([kortopi apply](apply.md#the-guards-on-deletions)). Set the limit for what the deletions of the pipeline do to the tables that reference them, not only for the rows of the declaration. A trigger that deletes or changes rows of other tables when a row is deleted stops an apply that deletes, unless `allow_unplanned_changes` in `kortopi.toml` names the tables that it changes: the apply then counts the deletions that the database counts there against the limit, and gives the counts after `Applied:`, in lines that start with `Unplanned changes in` ([kortopi apply](apply.md#tables-that-may-change-beyond-the-plan)). To fail a deployment that leaves rows behind, run `kortopi plan --exit-code` after the apply. Either way, an apply whose plan has rows to delete in a table that is not partitioned needs `track_counts` on, as it is by default ([kortopi apply](apply.md#track_counts)). An apply that deletes opens a second connection after its deletions, to compare the schema of the tables that they reach with what it is now, and stops before its commit when another session changed it while the apply ran: it needs a free connection slot for that connection, and the schema change of the deployment has to commit before the apply starts ([kortopi apply](apply.md#the-schema-changed-while-the-apply-ran)).
- An apply compares every declared table of its run again before its commit, and fails without changing anything when the database holds other values or rows than the declaration after the writes, as a trigger that rewrites a declared value makes it hold ([kortopi apply](apply.md#the-check-before-the-commit)). Without `--allow-delete`, it also fails when its writes deleted a row that a table of mode `sync` holds and the declaration lacks, or added such a row, also when the one takes the place of the other. A table whose trigger rewrites a declared value fails every such apply until the declaration holds the value as the table stores it. A plan right after an apply that committed can still show:
  - the deletions that the apply left out without `--allow-delete`;
  - after an apply without deletions, what a constraint trigger deferred to the commit changed, which fires after the comparison there; an apply that deletes runs such triggers before its checks;
  - with `--schema`, the declared tables of the other schemas, which the run does not compare, also when its writes change them;
  - what other sessions wrote after the snapshot of the apply, while it ran or after its commit: the lock of kortopi keeps two applies apart, not the application.

  The values of a table of mode `insert` beyond its key are compared by neither the apply nor the plan.
- An apply that writes explicit values into an identity or `serial` column moves the sequence of the column beyond them, last before its commit, so that the application does not take one of them next, and says so after `Applied:` ([kortopi apply](apply.md#sequences)). `SELECT` and `UPDATE` on the sequence allow every move; without the privileges that a move needs, it writes the rows, leaves the sequence, and says what to grant in a note on standard error, with exit status 0. So it does when another session holds a lock on the sequence for more than 5 seconds. An apply that moves a sequence runs the constraints deferred to the commit right before its first move, so that one that fails stops it before any sequence moves.
- A declared table or column that the schema does not have stops the apply, which then changes nothing ([kortopi apply](apply.md#a-table-or-a-column-that-the-database-lacks)). A plan with `--no-pending` before the apply stops on the same names, with the files that declare them, but adds no check that the apply lacks.

## Take a change back

To take a change of the declaration back, revert its commit, and apply the files of the revert, with `--allow-delete` when the change added rows to a table of mode `sync`.
The apply brings the declared rows back to the earlier declaration, which is not the earlier database:

- A value that the change updated comes back.
- A row that the change deleted comes back as a new row: the database gives it a new generated ID and the defaults of the columns that the declaration does not name, such as the time of its creation, and the apply gives it the values of `on_insert` anew. A row that holds its old ID without a foreign key points at nothing ([kortopi export](export.md#a-natural-key-in-place-of-a-generated-id)).
- The rows of other tables that the deletion changed or deleted through foreign keys stay as it left them, such as a reference that `ON DELETE SET NULL` set to NULL: the plan of the revert does not show them.
- A row that the change inserted into a table of mode `upsert` or `insert` stays, and the plan counts it as a stored row that the declaration lacks ([kortopi plan](plan.md#stored-rows-that-the-declaration-lacks)).

In a test, a change renamed the policy `flexible`, deleted the policy `strict`, whose deletion set the references of two reservations to NULL, and added the amenity `spa` to a table of mode `upsert`. The apply of the revert printed:

```text
bk.policies (sync, key: code)
  + code=strict  name=Strict
  ~ code=flexible  name: "Flexible (no fee)" -> Flexible
  1 to insert, 1 to update, 0 to delete

bk.amenities: 1 stored row is not declared, which mode upsert does not delete

Plan: 1 to insert, 1 to update, 0 to delete in 2 tables.
Not declared: 1 stored row in 1 table, which mode upsert does not delete.

Applied: 1 inserted, 1 updated, 0 deleted.
```

`strict` came back with the ID 3 instead of 2 and a new `created_at`, both reservations kept NULL, and `spa` stayed.
kortopi brings back what the declaration holds, and nothing else.

## In a pull request

Never let the check of a pull request reach a real environment when the change comes from someone whom you would not give the credentials of that environment, such as the author of a pull request from a fork.
The change can alter the declaration, and the script of the check itself.

Check the declaration on a scratch database of the check instead, such as a PostgreSQL in a container, with the schema of the pull request:

```sh
# The schema of the pull request is applied to the scratch database first.
kortopi plan --dir data --no-pending
kortopi apply --dir data --allow-delete
kortopi plan --dir data --exit-code
```

- The first plan prints what the declaration holds, for the log of the check. The schema is applied, so nothing should wait for a schema change: with `--no-pending`, a declared table or column that the schema does not have, such as a misspelled name, fails the check here, with an error that names its file ([kortopi plan](plan.md#where-the-schema-is-applied)).
- The apply writes the rows, as a deployment would. It fails on what a plan does not check: a value that a constraint refuses, such as a `CHECK` constraint or a foreign key to a row that the declaration lacks, and a value or a row that a trigger makes other than the declaration says, which it finds when it compares the tables again before its commit.
- A scratch database with the schema alone holds no declared rows, so this apply only inserts: an update or a deletion that a trigger, a foreign key, or `--max-delete` would stop at deploy time passes here. To run them, apply the schema and the declaration of the base first, and then the schema change and the declaration of the pull request, as the deployment does. Rows that only a real environment holds, such as those of the application, are still missing.
- The last plan must exit with 0: anything else means that the apply did not bring the database to the declaration, as a constraint trigger deferred to the commit can make it in an apply without deletions, where it fires after that comparison. Run it without `--schema`, so that it reads every declared table.
- `--allow-delete` costs nothing here, since the scratch database holds nothing worth keeping.
- Run the check as the roles of the deployment, created on the scratch database with the privileges that the schema of the pull request grants them: the apply as the role that the deployment applies with, one for each schema with `--schema` where the deployment does so, and a plan as the role of the drift check. A check that runs as a superuser, or as the owner of every table, passes a declaration that the deployment refuses for a missing privilege:

  ```text
  kortopi: an apply needs SELECT on table billing.currencies, and the role "deployer" lacks it: grant the role SELECT on the table
  ```

- Check the result of the merge. Two pull requests that each add a row with the same key pass their checks, and Git merges them without a conflict when the rows stand apart in the file: the plan of the merge then stops on the key that two rows hold ([Declaration files](declaration.md#a-key-that-two-rows-hold)). Run the check on the merge of the pull request into its base, and again when the base has moved before the merge.

A plan against a real environment, to show a reviewer what the merge will change, belongs in a run that you trust, such as one that a maintainer starts, as a role that has [what the session of a plan needs](plan.md#what-the-session-needs) and no privilege to change the declared tables, such as `UPDATE`.
Its lines on sequences say what an apply by that role would do: the role needs none of the grants that they advise, since the apply of the deployment moves the sequences as its own role may ([kortopi plan](plan.md#sequences)).

## A scheduled drift check

A job compares the database with the declaration of the main branch, prints the plan to its log, and tells the three outcomes apart by the exit status:

```sh
status=0
kortopi plan --dir data --exit-code > plan.txt || status=$?
cat plan.txt
case "$status" in
  0) echo "there is nothing to apply" ;;
  2)
    if grep -q '^Plan: ' plan.txt; then
      echo "the database has drifted from the declaration"
    else
      echo "the check failed"
    fi
    ;;
  *) echo "the check failed" ;;
esac
if grep -q '^Not declared:' plan.txt; then
  echo "tables of mode upsert or insert hold stored rows that the declaration lacks"
fi
```

- Status 2 counts every row to insert, to update, or to delete, and every table or column that waits for a schema change: the plan is not empty.
- A plan that is not empty prints its summary line, which starts with `Plan:`, and a crash of kortopi never does. The job reads status 2 as a drift only with that line, because on Windows, in the start of the runtime of Go everywhere, and on a system that refuses what kortopi sets up for a crash, a crash that kortopi cannot report ends it with 2 too ([A crash of kortopi](#a-crash-of-kortopi)). On Linux and macOS, such a crash ends it with 134 otherwise, and a bug that kortopi reports with 1: the check failed. The job reads the plan as text, the default format. With `--format sql`, it looks for the first line of the script, `-- Written by kortopi`, in place of `Plan:` ([kortopi plan](plan.md#exit-status-and-drift)).
- A schema change that another team commits while the plan runs, and that rewrites, truncates, or replaces a declared table, or attaches or detaches one of its partitions, makes the plan fail with status 1, not report a drift: the plan cannot read the table as its snapshot holds it, and a rewritten table would look empty to it. The check failed, and passes on its next run ([kortopi plan](plan.md#a-schema-change-during-a-run)).
- A table of mode `insert` is compared by its keys only, so a changed value of one of its rows is no drift.
- The stored rows that a table of mode `upsert` or `insert` holds and the declaration lacks are no drift either: their mode deletes none of them, so they are no change of the plan. The plan counts them, in the line of each table and in a line that starts with `Not declared:`, which the job looks for, as above ([kortopi plan](plan.md#stored-rows-that-the-declaration-lacks)). To fail the check on them, give the table mode `sync`, whose rows to delete give status 2.
- The role needs [what the session of a plan needs](plan.md#what-the-session-needs), on the primary.
- `|| status=$?` keeps a shell with `set -e` from stopping on status 2, and a `grep` that finds no line does not stop it either, because it is the condition of an `if`.
- A plan that fails prints its error on standard error, which the job prints to its log as it comes.

## The plan as SQL for reviewed scripts

A team that changes its databases only through reviewed scripts takes the plan as SQL, reviews it, and runs it in one transaction:

```sh
kortopi plan --dir data --format sql > rows.sql
psql --single-transaction -v ON_ERROR_STOP=1 -f rows.sql
```

- The script is the difference from one database at one moment: run it against the database that the plan read, soon after the plan ([kortopi plan](plan.md#print-the-plan-as-sql)).
- Its deletions are comments, which run only when someone removes the comment marks.
- It ends with the sequences of the columns that it writes explicit values into: a statement that moves a sequence beyond them when the script runs, as an apply by the role of the plan does, and, for a sequence that this role may not read or move, the statement as a comment under the reason. Plan the script as the role that runs it, and it never fails on a sequence ([kortopi plan](plan.md#read-the-script)). A move that stays a comment leaves the sequence behind the values that the script writes, and a later plan or apply shows it only when it writes values into that column again: run the statement after the script, without its comment marks, as a role that may make the move, or the next insert of the application can fail on a duplicate key ([kortopi plan](plan.md#run-the-script)).
- `--exit-code` works with `--format sql` as with the text: status 2 when the plan is not empty.
- The script updates one row in each statement, where an apply updates the rows of a table in one. A change that holds only once every row of the table has changed, such as two rows that swap the values of a unique key, works in an apply and fails in the script ([kortopi plan](plan.md#what-the-script-does-not-do)).
- The script does not compare the tables again before the commit, as an apply does, so a trigger that rewrites a declared value commits what it wrote. After the script, `kortopi plan --exit-code` shows the deletions that stayed comments, and such values. It also counts again the stored rows that the declaration lacks, which give no status of their own.

## The job and the server

Besides the roles of its runs ([kortopi plan](plan.md#what-the-session-needs), [kortopi apply](apply.md#what-an-apply-needs)), a job that runs kortopi needs what this section says.

### The checkout

Check out the data directory with the bytes that were committed.
A conversion of the ends of lines, as Git makes it with `core.autocrlf=true`, changes every value that holds a line break: a plan from that checkout shows the change, and an apply from it writes the change.
Keep the files of the data directory out of the conversion with a `.gitattributes` ([Declaration files](declaration.md#line-ends-and-git)).

### Memory

A run that reads a SQL file starts the parser of SQL, which needs memory whatever the size of the file ([Declaration files](declaration.md#encoding-and-size)).
A plan of each declaration below ran in a container with the memory limit of the row, and no swap beyond it, with the Linux binary for arm64 of kortopi at commit c58064e, against PostgreSQL 18.7:

| Declaration | Memory limit | Result |
|---|---|---|
| one SQL file of three rows, 122 bytes | 272 MiB | killed, exit status 137 |
| one SQL file of three rows, 122 bytes | 280 MiB | the plan, exit status 0 |
| the same rows in one CSV file | 16 MiB | the plan, exit status 0 |
| one SQL file of 200,000 rows, 25 MB | 1.5 GiB | killed, exit status 137 |
| one SQL file of 200,000 rows, 25 MB | 4 GiB | the plan, exit status 0, with a peak of 1.8 GiB |

- Give a job that reads SQL files at least 300 MiB, and more for large SQL files, or declare the tables in CSV files, which kortopi never parses.
- A plan and an apply keep the rows of the plan in memory, so their memory grows with the number of rows that change. With the binary for macOS on arm64, against PostgreSQL 18.7, on a machine that other work loaded, a table whose rows were declared in a CSV file gave these largest resident sets:

  | Run | 100,000 rows | 1,000,000 rows |
  |---|---|---|
  | a plan, no row changed | 14 MiB | 13 MiB |
  | a plan, every row changed | 78 MiB | 375 MiB |
  | an apply, every row changed | 75 MiB | 455 MiB |

  Give a job that applies a large change memory for it, besides the parser.
- A run that the system kills for its memory prints nothing, because it gets no chance to, and a shell reports the exit status 137, which stands for the signal SIGKILL. Look at the memory of a job that ends so.

### Connections

- Set `PGCONNECT_TIMEOUT`, such as to 10 seconds. Without it, an attempt to a host that answers nothing waits as long as the operating system lets it, about 150 seconds in a test ([Connection settings](plan.md#connection-settings)). Behind a connection pooler, it bounds the connection to the pooler: when the server is down, a pooler that accepts the start of the session makes the run wait at its first statement, the start of its transaction, until the limit of the pooler on the wait for a server connection.
- With a list of hosts in `PGHOST`, set `PGTARGETSESSIONATTRS=read-write` for a plan and an apply, which need the primary ([Connection settings](plan.md#connection-settings)).
- An apply that deletes opens a second connection after its deletions, so count two connection slots for it, within `max_connections` and the connection limit of its role. In the pool of a connection pooler in transaction mode, count two server connections for the apply that runs, and one for each apply that waits for it: the second connection waits for a free one 10 seconds at most, or `connect_timeout` when that is shorter, and the apply then stops, and changes nothing ([kortopi apply](apply.md#what-an-apply-needs)).
- Behind a connection pooler, a run that waits for a server connection of the pool says so after 5 seconds, and goes on waiting ([kortopi plan](plan.md#a-wait-for-the-database-and-an-error-that-did-not-come-from-postgresql)).

### Time limits

- `--lock-timeout` limits each wait of a run for a lock that another session holds, the wait for another apply among them. Give it to every run that a deployment waits for ([Wait for a lock](plan.md#wait-for-a-lock)).
- `statement_timeout` of the session, of its role, or of the server ends a statement that runs too long, for whatever reason. kortopi has no flag for it, and its error says when it ended a statement ([Wait for a lock](plan.md#wait-for-a-lock)).
- `idle_in_transaction_session_timeout` ends a session that waits too long for its client inside a transaction, as the session of a run that broke off does ([A run that breaks off](#a-run-that-breaks-off)).
- A connection pooler can have limits of its own, on the time of a query and on the wait for a server connection of its pool. The error message of such a limit did not come from PostgreSQL, and kortopi says so, and names both limits. A pooler can close the connection right after such a message: one of severity `FATAL` says itself that the session ended, and when the connection closes after one of severity `ERROR`, kortopi says that the connection was lost ([kortopi plan](plan.md#a-wait-for-the-database-and-an-error-that-did-not-come-from-postgresql)). At its limit on the time of a query, a pooler can close its server connection without a cancel request, and the session on the server then goes on with its statement and its locks: kortopi says so after the error ([A run that breaks off](#a-run-that-breaks-off)).

### A run that breaks off

A run that kortopi stops itself, on an error, on an interrupt, or on a panic of the goroutine that runs the command once the command has its session, rolls its transaction back and ends its session on the server ([kortopi apply](apply.md#interrupt-an-apply)), as long as its connection is open.
When the connection has closed with the transaction open, before PostgreSQL said that the session ended, as when a connection pooler ends a query at its limit and closes its server connection without a cancel request, nothing is left to roll back on, and the session can go on on the server.
After an error, a line after it says that the session may still run, and gives the statement that ends it, before the line of the outcome ([kortopi apply](apply.md#a-session-that-may-still-run-on-the-server)); the line of an interrupt that the server did not confirm says the same.
After a panic, no line says so: the report of the crash comes instead, and the session may still run as after an error ([A crash of kortopi](#a-crash-of-kortopi)).
A run that stops otherwise leaves its session to the server: a job that is killed with SIGKILL, a crash of kortopi in another goroutine, in a function of kortopi that the driver runs, or one that kortopi cannot report ([A crash of kortopi](#a-crash-of-kortopi)), a machine that stops, or a network that is cut.
The session keeps its transaction, and with it the lock of kortopi that keeps two applies apart and the locks on the tables and the rows that the run read and wrote, until the server ends it.
A second apply waits for that lock, and stops at its lock timeout, with an error that says how to find and end the session ([Two applies at once](apply.md#two-applies-at-once)).

In a test against PostgreSQL 18.7 on Linux, with the settings of the server as they come, an apply waited for a row that another session held, and its client went away while it waited:

- When kortopi was killed with SIGKILL, on a machine that stayed up, the session went on waiting for the row, and ended once the other session committed and its statement had ended.
- When kortopi crashed on a panic in another goroutine than the one of the command, in a test against PostgreSQL 15 to 18, its session behaved the same: it went on waiting for the row, and ended without a commit once the other session let the row go. A session that waited for kortopi inside its transaction ended at once, and its transaction rolled back.
- When the network of the client was cut, the session finished its statement once the row was free, and then waited for its client, `idle in transaction`, with the lock of kortopi, for as long as the test watched, over a minute. A second apply waited for it, and stopped at its `--lock-timeout`.
- When a stand-in for a connection pooler in the tests ended the query at its limit, in a test against PostgreSQL 15 to 18, and closed the server connection without a cancel request, as a pooler did, the session went on waiting for the row, `active`, with the lock of kortopi, and was gone at once after the other session let the row go, as the test saw it, which looks every 20 milliseconds, with the rows unchanged. kortopi said that the session may still run, and the statement of its line, run as printed while the row was still held, ended the session at once; a second apply then ran.

These settings of the server end such a session sooner. The test set the first two for the role of the apply, with `ALTER ROLE ... IN DATABASE ... SET`, and the others for the server, with `ALTER SYSTEM`:

| Setting | What it ends | In the test |
|---|---|---|
| `idle_in_transaction_session_timeout` | a session that has waited for its client inside a transaction longer than the setting | `5s` ended the session behind the cut network 5 seconds after its statement, and the next apply ran. |
| `client_connection_check_interval` | a session whose client has closed its connection, which the server checks at this interval, in milliseconds, while a statement runs, a wait for a lock among them; behind a connection pooler, the client of the server is the pooler | `1s` ended the session of the killed kortopi while it waited for the row. Against PostgreSQL 15 to 18, `1s`, and the `5s` of the test now, ended the session whose server connection the stand-in for a pooler had closed within the interval after kortopi exited, while the other session still held the row. Alone, it did not notice the cut network. |
| `tcp_keepalives_idle`, `tcp_keepalives_interval`, `tcp_keepalives_count` | a connection whose client does not answer the probes that the server sends while none of its own data waits for an acknowledgment | `5`, `2`, and `3`, with `client_connection_check_interval` at `1s`, ended the statement behind the cut network while it waited for the row. Alone, they did not end the session behind the cut network that waited for its client after its statement, whose answer the client never acknowledged. |
| `tcp_user_timeout` | a connection whose data waits for an acknowledgment longer than the setting, in milliseconds | `10000` ended that session about 10 seconds after its statement. |

- `idle_in_transaction_session_timeout` ends the session of a client that went away in any of these ways once its statement has ended. It needs a margin over the pauses of a run between its own statements: the longest pause measured was 2.3 seconds in a plan and in an apply of 100,000 changed rows, 3.1 seconds in a plan and 5.0 seconds in an apply of 1,000,000 changed rows, on a machine that other work loaded. Give it a margin over the largest runs, for the role of the deployment.
- `client_connection_check_interval` ends, within its interval, a session whose statement runs on after its connection closed, as behind a connection pooler that ended a query at its limit, also while the statement waits for a lock. PostgreSQL accepts a value other than 0 only where its waits can tell that a socket was closed: on Linux, macOS, and the BSDs, and not on Windows, where setting it fails with `invalid value for parameter "client_connection_check_interval"`, SQLSTATE `22023`, and the detail `client_connection_check_interval must be set to 0 on this platform.` in PostgreSQL 15 and 16, or `"client_connection_check_interval" must be set to 0 on this platform.` from 17. Where the server accepts it, set it for the role of the deployment, as the test did. It looks for a closed connection, and a cut network closes none: the other settings above end the session behind a cut network.
- To end such a session by hand, find it in `pg_stat_activity`, where `application_name` is `kortopi` unless `PGAPPNAME` names another, and `state` is `active`, `idle in transaction`, or `idle in transaction (aborted)`, the state of a transaction whose statement an error or a cancel has ended, and end it with `pg_terminate_backend`, but only when no other run with that `application_name` is in progress, as another apply that runs with the same `PGAPPNAME`: while one is, nothing in `pg_stat_activity` tells its session from the one of the run that broke off, as its `state`, its `query`, and when it began can all be the same. A session `idle in transaction (aborted)` that shows no `xact_start` to a role that can see the column holds no lock: an error or a cancel ended its statement outside a savepoint.
  Behind a connection pooler in transaction mode, the server connections of the pool can keep the `application_name` of their last client while they are `idle`, and the pooler hands them to the next client, so a session with the name can be idle and serve another client by now. Such a server connection can also serve, in a transaction, a client that sets no `application_name` of its own, with the name still on it: look at its `query` too before you end it. A `PGAPPNAME` of its own for each run, such as one that holds the ID of the job, tells the sessions of two runs apart wherever the name reaches the server. A session whose `query` ends with `COMMIT` and whose `state` is `active` is in its commit: ending it does not undo a commit that the server has made, as while the commit waits for a synchronous standby, so run `kortopi plan` after you end it, before you apply again.
- kortopi itself notices a host that no longer answers, or a cut network, with probes of its own, and its error then says that the connection to the server was lost, but it does not notice a server or a connection pooler whose process hangs while its host answers the probes: a time limit of the job ends such a run ([Connection settings](plan.md#connection-settings)).
