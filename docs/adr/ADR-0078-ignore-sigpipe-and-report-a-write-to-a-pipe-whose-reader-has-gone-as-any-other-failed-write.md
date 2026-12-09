---
status: accepted
date: 2026-12-10
---

# ADR-0078: Ignore SIGPIPE, and report a write to a pipe whose reader has gone as any other failed write

## Context and Problem Statement

Issue 196: kortopi, piped into a reader that exits, such as `head` or `true`, ended with status 141 and nothing on standard error:

```text
$ kortopi export --dir out --schema app | true; echo "status ${PIPESTATUS[0]}"
status 141
$ ls -A1 out/app
.b.csv.GDZI2EXZJGXIDR473FLOEMCLPT.tmp
a.csv
$ kortopi apply --dir data | head -n 1; echo "status ${PIPESTATUS[0]}"
app.a (upsert, key: code)
status 141
```

The export ended between two moves: one file in place, and the temporary file of the next left in the data directory, with no line that named either.
The apply ended as it wrote its result, after its commit.
`kortopi apply | true` ended as it wrote its plan, before it changed anything, and `kortopi plan | true` ended the same way, with or without `--exit-code`.
Each time, the status alone was left to tell what had happened, and 141 is none of the statuses that the reference documents.

On Linux and macOS, the runtime of Go ends a process with SIGPIPE when a write to standard output or standard error meets a pipe that has no reader, unless the process asked for the signal or ignores it.
In Go 1.27.4, which `mise.toml` pins, the write gets `EPIPE` from the system, and `epipecheck` in `src/os/file_unix.go` then calls `sigpipe` of the runtime for file descriptors 1 and 2.
`sigpipe` in `src/runtime/signal_unix.go` returns when the signal is ignored or asked for, and ends the process with SIGPIPE otherwise.
A write to another descriptor gets the error, and no signal.
kortopi asked for SIGINT and SIGTERM alone (ADR-0043), so such a write never returned.

ADR-0076 made an export whose standard output cannot be written move every file into place and name them, and left this case out: the rule of ADR-0028 that only a failed move can leave some files replaced "does not hold for a pipe whose reader has gone", which "needs a decision of its own".

Every other failed write to standard output has a path already:

- A plan prints `kortopi: write the plan: ...`, and ends with status 1.
- An apply before its changes prints that line and `kortopi: nothing was changed`, and ends with status 1.
- An apply that committed prints `kortopi: the apply committed its changes, but its result could not be written: ...`, and ends with status 0, the status of an apply that committed.
- An export moves every file into place, and ends with status 1, the error of the write, and a line that names every file (ADR-0076).

What does kortopi do when the reader of its standard output, or of its standard error, has gone?

## Decision Drivers

- A pipeline tells the outcomes apart by the status and the last line of standard error (ADR-0065). A run that ends without a line leaves the outcome to the status alone, and the statuses of kortopi are 0, 1, and 2 (ADR-0021).
- An apply that committed, and an export that moved some of its files, leave changes that last. What they report must not depend on whether the reader of their output stayed to the end.
- All files of one export are read in one snapshot (ADR-0028), and ADR-0076 moves every one of them into place after a failed write to standard output. A pipe whose reader has gone should not be the exception.
- One behavior for every command is simpler to document and to rely on than one for each command.
- `kortopi plan --exit-code | grep -q ...` in CI must not fail without a line.
- Programs in a pipeline usually end quietly when the reader goes, so a plan that prints an error after `| head` is a change that people notice.

## Considered Options

- Ignore SIGPIPE in every command, so that the write fails with an error
- Leave the signal alone, and document 141
- Ignore SIGPIPE only in the commands that change something, apply and export
- Ignore SIGPIPE, and end a plan whose write meets such a pipe silently with status 1

## Decision Outcome

Chosen option: "Ignore SIGPIPE in every command, so that the write fails with an error", because a pipe whose reader has gone then takes the path that every other failed write takes already, in every command: a status of the documented set, and a last line on standard error that tells the outcome.

The rules are as follows.

- `start` in `cmd/kortopi/main.go`, which `main` calls, calls `signal.Ignore(syscall.SIGPIPE)` before anything else.
  A write to standard output or standard error whose pipe has no reader then returns `EPIPE`, as a write to any other descriptor does, and the error of the system reads `write /dev/stdout: broken pipe`.
- `kortopi plan` prints `kortopi: write the plan: write /dev/stdout: broken pipe`, and ends with status 1, also with `--exit-code`, where a plan that is not empty gives 2.
- `kortopi apply` whose plan cannot be written prints that line and `kortopi: nothing was changed`, and ends with status 1.
  An apply whose result cannot be written after its commit prints this line, and ends with status 0, as after any failed write of its result:

  ```text
  kortopi: the apply committed its changes, but its result could not be written: write /dev/stdout: broken pipe
  ```

- `kortopi export` follows ADR-0076 as written: it moves every file into place, leaves no temporary file, and ends with status 1, the error of the write, and the line that names every file:

  ```text
  kortopi: write the lines of the export to standard output: broken pipe: the export wrote every file all the same
  kortopi: these files were written, and they stay as written: out/app/a.csv, out/app/b.csv
  ```

- When standard error has lost its reader too, as with `kortopi apply 2>&1 | head -n 1`, the writes to it fail, and kortopi drops their errors, as it does for any failed write to standard error. The status still tells the outcome.
  The notes of an export are the exception, as before this decision: an export fails when it cannot write a note (Consequences).
- Whether a write fails depends on whether the reader is still there when the write comes: what a pipe holds before its reader exits is written without an error, and only a later write fails.
  The plan of a plan or of an apply is one write, and the result of an apply another.
- No message changes. Each command keeps the words that it prints for a failed write.
- The signal is ignored for the whole process.
  The writes of kortopi to its connections, which are not descriptors 1 or 2, got an error and no signal before, and nothing changes for them.
  kortopi starts no other process, which would inherit the ignored signal.

This refines ADR-0076, and replaces these sentences of it:

- In its refinement of the third rule of ADR-0028: "It does not hold for a pipe whose reader has gone, below." That rule now holds for such a pipe too.
- In its consequences: "A pipe whose reader has gone is not such a write, below." A pipe whose reader has gone is now such a write.
- The consequence that begins "Bad, because a pipe whose reader has gone is not a write that fails, and this decision does not reach it", up to "Issue 196 tracks that case, which needs a decision of its own." This record is that decision. The write returns the error, and the export ends as after any failed write to standard output.

ADR-0021 holds as it is: a run that fails so exits with 1, and an apply that committed with 0.
ADR-0068 holds too: kortopi itself ends with a status above 128 only on a crash that it cannot report, and a signal from outside, such as SIGKILL, can end it with one.
ADR-0043 holds: SIGINT and SIGTERM stay the signals that kortopi catches.

### Consequences

- Good, because an apply that committed says so, with status 0, also when the reader of its output has gone, where status 141 left the outcome to a plan.
- Good, because an export never stops between two moves for a reader that went: every file of the snapshot moves into place, no temporary file stays, and the last line names every file.
- Good, because every command ends with a status of the documented set, and with a line on standard error that says what failed, as long as standard error can be written. A pipeline under `set -o pipefail` sees 1 where it saw 141.
- Good, because `kortopi plan --exit-code` into a pipe whose reader has gone gives 1, a failed check, and never 141, nor 2, which a drift check reads as a drift.
- Bad, because `kortopi plan | head`, with a plan larger than the pipe holds, now ends with status 1 and the line `kortopi: write the plan: write /dev/stdout: broken pipe` on standard error, where it ended silently on the signal before. A plan that fits in the pipe before the reader exits is written without an error, as before.
- Bad, because the error of the system names the path of standard output, `/dev/stdout`, in the lines of a plan and an apply, as it does for any failed write; the export keeps the cause alone (ADR-0076).
- Bad, because `kortopi version`, `kortopi help`, and `--help` drop the error of a failed write, as they do for any failed write, and end with 0 where they ended with 141.
- Bad, because a note of an export that cannot be written fails the export, before it writes any file, also when standard output can be written: such an export, as of a table without a primary key, ends with status 1 and writes no file when standard error has lost its reader. `TestRunOutputErrors` in `internal/export` pins that failure for any failed write of a note. The export ended at the same place on SIGPIPE before.

### Confirmation

- In `cmd/kortopi`, `TestPlanWhoseReaderHasGone`, in `make check`, runs `kortopi plan` as the binary runs, in a process of its own, whose standard output is a pipe whose read end is closed.
  It runs a plan, a plan with `--exit-code` whose plan is not empty, and that plan with standard error on the same pipe.
  Each ends with status 1, and standard error gets the line of the failed write when it is not on the pipe.
- In `cmd/kortopi`, against PostgreSQL 15 to 18, in `make check-all`:
  - `TestExportWhoseReaderHasGone` exports two tables into such a pipe, into a new directory, as a refresh of files of old rows, and with standard error on the same pipe. Each ends with status 1, both files in place, and no temporary file, and with the error of the write and the line that names both files when standard error is not on the pipe. A plan of the directory then finds no difference.
  - `TestApplyWhoseReaderHasGone` runs an apply whose reader has gone before the plan, which ends with status 1, `kortopi: nothing was changed` last, and no row changed. It runs one whose reader reads the plan and then closes its end before the apply commits, which ends with status 0, the line of a result that could not be written, and the row changed. Another session holds the row that the apply updates until the reader has gone, so the order does not depend on timing. Each runs with standard error on the same pipe too, and ends with the same status and rows.
- Each of these tests fails without the call to `signal.Ignore`: the process ends with SIGPIPE.
- The release builds `start` for each of its platforms. On Windows, which has no SIGPIPE, `syscall.SIGPIPE` is a number of its own, `signal.Ignore` only marks it as ignored in the runtime, which sets no handler there, and `epipecheck` does nothing: a write to a pipe whose reader has gone fails with the error of the system, as before.

## Pros and Cons of the Options

### Ignore SIGPIPE in every command, so that the write fails with an error

- Good, because a pipe whose reader has gone takes the path of every other failed write: a line on standard error, a status of the documented set, and, for an export, every file moved into place.
- Good, because one call at the start of the process covers every command and every write.
- Bad, because `kortopi plan | head`, with a plan that does not fit in the pipe, prints an error and ends with 1, where programs in a pipeline usually end quietly.

### Leave the signal alone, and document 141

- Good, because nothing changes, and kortopi ends as most programs in a pipeline do.
- Bad, because an apply that committed ends without saying so, and an export can end between two moves, with files of two snapshots, a temporary file left behind, and nothing on standard error.
- Bad, because a status outside 0, 1, and 2 then comes from a write that kortopi could report, and the reference has to give it for every command.

### Ignore SIGPIPE only in the commands that change something, apply and export

- Good, because an apply and an export, whose outcomes last, report them, and a plan, which changes nothing, ends quietly on the signal, as programs in a pipeline usually do.
- Bad, because two commands of one program then end in two ways on the same pipe, and the reference has to say which does what.
- Bad, because a plan keeps a status outside the documented set, and `kortopi plan --exit-code | grep -q ...` in CI can fail without a line.

### Ignore SIGPIPE, and end a plan whose write meets such a pipe silently with status 1

- Good, because the status stays in the documented set, and `kortopi plan | head` prints nothing more than before.
- Bad, because a failure without a line breaks the promise that the status and the last line of standard error tell the outcomes apart: status 1 and no line says nothing about what failed.
- Bad, because a plan would then treat a pipe whose reader has gone apart from any other failed write, such as on a device that is full, and print the line for one and not the other.

## More Information

- Issue 196.
- ADR-0021, ADR-0028, ADR-0043, ADR-0065, ADR-0068, ADR-0076.
- The documentation of the package `os/signal` of Go, in its section on SIGPIPE.
- The reference for automation: [What a script can rely on](../reference/automation.md#what-a-script-can-rely-on); the references of [kortopi plan](../reference/plan.md#errors), [kortopi apply](../reference/apply.md#read-the-output), and [kortopi export](../reference/export.md#output-and-errors).
