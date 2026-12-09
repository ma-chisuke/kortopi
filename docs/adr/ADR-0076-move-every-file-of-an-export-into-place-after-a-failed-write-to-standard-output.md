---
status: accepted
date: 2026-12-10
---

# ADR-0076: Move every file of an export into place after a failed write to standard output, and name them in its error

## Context and Problem Statement

Issue 195: an export whose standard output could not be written, `>/dev/full` on Linux, or `1</dev/null` on macOS, where every write fails, moved its first file into place, failed to write the line `wrote <file> (...)`, removed the temporary files of the other tables, and exited with status 1 and the error of the write alone:

```text
kortopi: write /dev/stdout: no space left on device
```

Nothing named the file that was in place.
A refresh with `--overwrite` left the first file with the new rows and the other with the old ones.

ADR-0028 moves the files into place one after the other once every table is written, and says that only a failure while they move can leave some of them replaced, with an error that names those.
The reference of `kortopi export` and the reference for automation say the same of status 1.
The line of a file came after the move of the file, and a failed write of it stopped the moves, with an error that named no file.
A failed write of the summary, `Exported ...`, after the last move, gave the error of the write alone too.

What does an export do when a write to its standard output fails while it moves its files into place?

## Decision Drivers

- All files of one export are read in one snapshot (ADR-0028), so a whole export holds the rows of one moment in every table. A data directory with some files new and some old holds a state that never was, and an apply of it would move the database toward that state.
- The reference promises that only a failure of a move can leave some files replaced, and that the error then names the files that are in place.
- The last line of a failed export says its outcome: the files that were written, or that none was (ADR-0065). The exit statuses stay (ADR-0021).
- A message says what failed, and claims no more than kortopi knows (ADR-0056).
- When standard output is lost, standard error is the one place left that can name the files.

## Considered Options

- Stop at the failed write, and name the files in place
- Go on with the moves, then fail with the error of the write and every file named
- Write every line only after all moves
- Probe standard output before the first move

## Decision Outcome

Chosen option: "Go on with the moves, then fail with the error of the write and every file named", because a failed move cannot be helped, and a failed line of the report can: when the write fails, every file is whole and checked, so moving all of them leaves a data directory that holds one snapshot, and the error says what failed and names every file.

The rules are as follows.

- Standard output gets the line of a file once the file is in place, and the summary after the last line, as before.
- When a write to standard output fails, the export keeps the first error, writes nothing more to standard output, neither the line of a later file nor the summary, and goes on to move the other files into place. A write that fails part of the way can leave its line cut off on standard output.
- Once every file is in place, the export fails with status 1. Its error is the error of the write, and a last line that names every file:

  ```text
  kortopi: write the lines of the export to standard output: no space left on device: the export wrote every file all the same
  kortopi: these files were written, and they stay as written: data/app/a.csv, data/app/b.csv
  ```

  The same holds when the summary alone fails, after the line of every file.
- The error of a write of the system names standard output by its path, as in `write /dev/stdout: no space left on device`. The error of the export keeps the cause of that error alone, since its own words name standard output.
- When a move fails after a failed write, the moves stop there, as after any failed move, and the temporary files of the other tables are removed.
  The error gives the error of the write first, which then says that the export went on moving its files, and the error of the move after it, in the order in which they came, so that the advice of the move ends the cause (ADR-0065).
  The last line names the files that are in place:

  ```text
  kortopi: write the lines of the export to standard output: no space left on device: the export went on moving its files
  kortopi: data/facility/types.csv: a file appeared there while the export ran, and an export replaces only the file that declares a table: move the file, and export again
  kortopi: these files were written, and they stay as written: data/billing/plans.csv, data/facility/room_types.csv
  ```

- After a failed write to standard output, the last line is `these files were written, and they stay as written: ...`, without "before the error".
  A file that moved after the failed write was written after that error, and with a failed move as well, "the error" could name either of two errors.
  After the other failures in the writes or the moves, the line stays `these files were written before the error, and they stay as written: ...`.
  Both lines start with `these files were written`.
- The line of a session that may still run on the server comes between the cause and the last line, as after any failure in the writes or the moves (ADR-0075).
- A session that the server ends after the last read, while standard output can be written, still lets every file move, and the export still ends with the lines of standard output and the error of its rollback alone.
  When standard output fails as well, the export ends with the error of the write and its last line, and leaves out the error of the rollback, as it leaves out that error after any failure in the writes or the moves.
- An interrupt after the last read stops nothing: the moves and the lines of standard output look at no context, and the moves go on, as they did before this decision.
  So the error of a failed write to standard output, or of a failed move, no longer starts with `kortopi: interrupted: the export was stopped` when an interrupt came during the moves: that line said that the interrupt stopped the export, which it did not.
  The export carries this in its error (`FailedError.InMoves`), and the command prints the line of an interrupt only for a failure before the moves.
  A failed move after an interrupt so loses that first line, and keeps its other lines.

This refines ADR-0028 in three of its rules:

- "The exit status is 0 when every file was written, and 1 otherwise": an export whose standard output fails ends with status 1 although every file was written.
- "Standard output gets one line for each file, `wrote <path> (<n> rows)`, and then a summary": after a failed write, standard output lacks the summary and the lines after the failed write, and the line that failed can be cut off.
- "Only a failure while the files are moved into place can leave some of them replaced, and the error names those": it holds for a write to standard output that fails with an error, which no longer stops the moves. It does not hold for a pipe whose reader has gone, below.

It refines ADR-0043, which keeps the line of an interrupt of an export: that line now comes only for a failure before the moves.
ADR-0021 holds as it is: the export that fails so exits with status 1.
ADR-0065 holds too: the line that names the files is the last line.

### Consequences

- Good, because the data directory after a failed write to standard output holds every file of one snapshot, so an apply of it moves the database toward a state that was.
- Good, because the error says what failed, and its last line names every file, where the error named none.
- Good, because the references hold again for a write to standard output that fails with an error: only a failed move can then leave some files new and others old, and the error names the files in place. A pipe whose reader has gone is not such a write, below.
- Good, because the line of an interrupt no longer says that an interrupt stopped an export that it did not stop.
- Bad, because the export goes on after an error, and replaces the file of every table that it exports, where it stopped after the first. The status, 1, does not say that the files are whole; the error does.
- Bad, because standard output then ends at the line that failed, which can be left cut off: the lines after it and the summary are missing, so a reader of standard output alone may not see every file.
- Bad, because a pipeline that looks for the whole text `these files were written before the error` does not find the last line after a failed write to standard output. One that looks for `these files were written` finds both.
- Bad, because a pipe whose reader has gone is not a write that fails, and this decision does not reach it.
  On Linux and macOS, the runtime of Go ends a process with SIGPIPE when a write to standard output meets a pipe that has no reader, unless the process asks for the signal or ignores it, which kortopi does not, so the write returns no error.
  kortopi then ends at its next write to standard output after the reader has gone: after the first move when the reader was gone from the start, later otherwise.
  Standard error gets nothing, the status is 141, which a pipeline returns only under `set -o pipefail`, the files moved so far stay in place, and the temporary files of the others stay in the data directory.
  So a device that is full and a pipe whose reader has gone end differently for now: the first moves every file and names them, the second can move only some, and names none on standard error.
  Issue 196 tracks that case, which needs a decision of its own.

### Confirmation

- In `internal/export`, `TestRunOutputFails` pins a write that fails at the line of the first file, at the line of the second, and at the summary alone, and a write that fails at the line of the first file before a move that fails. Each pins the error, that it is a `*FailedError`, what the output got, that the output got no write after the one that failed, and the files: each one in place, and no temporary file.
- In `internal/export`, `TestRunWriteErrors` pins that a failed read is not a failure in the moves, and `TestRunFileAppears` and `TestRunOutputFails` that a failed move and a failed write to standard output are.
- In `cmd/kortopi`, `TestRunExportWhoseOutputFails` pins the status, standard error, and the files of the command.
  `TestRunExportAfterTheReads` pins standard error after a failed write to standard output: with the line of a session that may still run on the server, which comes between the error of the write and the last line; with a rollback that failed, whose error is left out; and with an interrupt at the first write, which adds no line of an interrupt. It pins the same absence after an interrupt and a failed move, whose other lines stay, and after an interrupt in an export that moved every file and whose close then failed, with the error of a rollback and with the line of a session that may still run, which stay.
  With an interrupt, a failed write or a failed move, and a session that may still run, it pins that line between the cause and the last line, and no line of an interrupt.
  Against PostgreSQL 15 to 18, `TestExportWhoseStandardOutputFails` exports into a new directory, and refreshes files of old rows with `--overwrite`, with a standard output whose every write fails as on a device that is full, and pins the status, standard error, the files, and a plan of the directory that finds no difference.

## Pros and Cons of the Options

### Stop at the failed write, and name the files in place

- Good, because it is the smallest change: the error gets the line that names the files, as the issue expected.
- Good, because the export stops at its first error, as after every other failure.
- Bad, because it leaves some files new and some old, which hold no snapshot, for a reason that is not about the files, which were whole and checked.
- Bad, because a refresh then needs another run to make the files one snapshot again.

### Go on with the moves, then fail with the error of the write and every file named

- Good, because the data directory holds one snapshot, and the error names every file.
- Bad, because the export goes on after an error, and the lines of standard output stop.

### Write every line only after all moves

- Good, because a failed write could no longer come between two moves.
- Bad, because the lines would come only at the end, where a reader now sees each file as it moves into place.
- Bad, because a failed move would still have to print the lines of the files in place, and a failed write after the moves would end the export with every file in place, as the chosen option does: it changes when the lines come, and still needs the rules above.

### Probe standard output before the first move

- Good, because a standard output that cannot be written would stop the export before any file moved.
- Bad, because a write of nothing proves nothing: POSIX leaves the result of a write of zero bytes to anything but a regular file unspecified.
- Bad, because a write of something, such as a line before the first move, changes the output that pipelines read, and standard output can still fail later, when a device fills up or the reader of a pipe goes.

## More Information

- Issue 195, and issue 196, for a pipe whose reader has gone.
- ADR-0021, ADR-0028, ADR-0043, ADR-0056, ADR-0065, ADR-0075.
- The documentation of the package `os/signal` of Go, in its section on SIGPIPE: a write to a broken pipe on standard output or standard error ends a program with SIGPIPE, unless it asked for the signal.
- The reference of `kortopi export`: [Output and errors](../reference/export.md#output-and-errors); the reference for automation: [What a script can rely on](../reference/automation.md#what-a-script-can-rely-on).
