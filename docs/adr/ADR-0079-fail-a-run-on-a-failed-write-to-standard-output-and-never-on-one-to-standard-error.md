---
status: accepted
date: 2026-12-10
---

# ADR-0079: Fail a run on a failed write to standard output, and never on one to standard error

## Context and Problem Statement

ADR-0078 made a write to a pipe whose reader has gone fail with an error, as any other failed write, and left two cases in which kortopi treats a failed write apart from the other commands.

Issue 201: `kortopi version`, `kortopi --version`, `kortopi help`, `kortopi help <command>`, `kortopi --help`, `kortopi -h`, and `<command> --help` or `-h` dropped the error of a failed write to standard output, and ended with status 0 and nothing on standard error, while a plan said what it could not write and ended with 1:

```text
$ kortopi version 1</dev/null; echo "status $?"
status 0
$ kortopi plan --dir data 1</dev/null; echo "status $?"
kortopi: write the plan: write /dev/stdout: bad file descriptor
status 1
```

The version and the help are all that these commands print, so status 0 said that they did what they did not.
A script that keeps the version, as `kortopi version > version.txt`, got an empty file and status 0 on a device that was full.

Issue 200: an export that had a note to print on standard error, as for a table without a primary key, ended with the error of the write of the note when that write failed: with status 1, before it wrote any file, and with its error lost, since standard error was what had failed:

```text
$ kortopi export --dir out --table app.a 2</dev/null; echo "status $?"
status 1
$ ls -A out
ls: out: No such file or directory
```

The same export of a table with a primary key, which has no note, wrote its file and ended with 0 under the same standard error.
Every other write of kortopi to standard error drops its error: the errors, the warnings of the server and the other notes of a plan and an apply, the lines of a wait and of an interrupt, and the report of a crash.

What does a failed write do to a run, on standard output and on standard error, in every command?

## Decision Drivers

- Standard output carries what a command was asked for: the plan, the result of an apply, the lines of the files of an export, the version, the help. A command that could not write it did not do what it was asked, and status 0 says that a command succeeded (ADR-0021).
- Standard error carries what kortopi says about the run: errors, notes, warnings, and the lines of a wait. When it cannot be written, no line can tell anyone why a run failed.
- A pipeline tells the outcomes apart by the status and the last line of standard error (ADR-0065).
- An apply that committed and an export that moved its files leave changes that last. What they do, and the status that tells it, should not turn on whether a line about the run could be written.
- One behavior for every command is simpler to document and to rely on than one for each command (ADR-0078).

## Considered Options

- One rule for every command: a failed write to standard output fails the run, and a failed write to standard error never does
- Leave both cases as they are, and document them
- Fail every run whose standard error cannot be written
- Keep the exception of the notes of an export: fail it before any file when a note cannot be written

## Decision Outcome

Chosen option: "One rule for every command: a failed write to standard output fails the run, and a failed write to standard error never does", because standard output carries what a command was asked for, so a command that could not write it did not do it, while standard error carries what kortopi says about the run, whose outcome a lost line does not change.

The rules are as follows.

- `kortopi version` and `kortopi --version`, when the version cannot be written, print `kortopi: write the version: <error>` on standard error, and end with status 1.
  The help, of `kortopi help`, `kortopi help <command>`, `kortopi --help`, `kortopi -h`, `<command> --help`, and `<command> -h`, prints `kortopi: write the help: <error>`, and ends with 1.
  The error is that of the system, as for a plan, which names standard output by its path:

  ```text
  kortopi: write the version: write /dev/stdout: broken pipe
  kortopi: write the help: write /dev/stdout: no space left on device
  ```

- The usage and the help that kortopi prints on standard error after a wrong command, flag, or argument are lines on standard error. Such a run ends with 1, as before, whether or not they can be written.
- The other commands keep the paths that ADR-0076 and ADR-0078 give for a failed write to standard output.
  A plan, and an apply that committed nothing, end with 1 and a line that says what could not be written.
  An export moves every file into place, and ends with 1, the error of the write, and the line that names every file.
  An apply whose result cannot be written after its commit ends with 0, the status of an apply that committed, and with a line that says so: the changes that it was asked for were made.
- A write to standard error that fails is lost, and the run goes on, and ends with the status of its outcome, in every command.
  So it is for the errors, the notes, among them the warnings of the server and the notes on sequences, the lines of a wait and of an interrupt, and the report of a crash.
- An export whose note cannot be written, as for a table without a primary key, drops the error of that write, writes its files, and ends as it would have: with 0 when nothing else fails.
- When both streams have lost their reader, as with `kortopi export ... 2>&1 | true`, an export moves every file into place, and ends with 1 for the failed write to standard output. It no longer fails at a note.
  Its status does not tell which files were written: an export that failed before it wrote any file, as at a read, ends with 1 too, both errors are lost, and only the data directory tells the two apart. Status 1 never said that the files are whole; the error did (ADR-0076).
- No message changes but for the two new lines.

This refines ADR-0078, and replaces these sentences of it:

- In its decision outcome: "a status of the documented set, and, but for `version`, `help`, and `--help`, a last line on standard error that tells the outcome." Every command, `version` and the help among them, now ends a run whose standard output cannot be written with such a line, as long as standard error can be written.
- In its rules: "The notes of an export are the exception, as before this decision: an export that cannot write a note fails before it writes any file (Consequences)." There is no exception: a note that cannot be written is lost, as any line on standard error.
- In its rules: "The status of an export does not tell which files were written: when standard output has lost its reader too, an export that moved every file ends with 1, as one that failed at a note before any file does, their errors lost, and only the data directory tells them apart." An export whose standard output and standard error have both lost their reader moves every file, and ends with 1 for the failed write to standard output; one that failed before it wrote any file, as at a read, ends with 1 too, and only the data directory tells them apart. The sentence after it, "Status 1 never said that the files are whole; the error did (ADR-0076).", holds.
- In its consequences: "and every command but `version`, `help`, and `--help` with a line on standard error that says what failed, as long as standard error can be written (below). A pipeline under `set -o pipefail` sees 1 where it saw 141, or 0 for an apply that committed and for those three." Every command now gives that line, and a pipeline sees 1 for `version` and the help, where it saw 141, and 0 only for an apply that committed.
- The consequence that begins "Bad, because `kortopi version`, `kortopi help`, and `--help` drop the error of a failed write", up to "Issue 201 tracks this case." This record decides that case.
- The consequence that begins "Bad, because a note of an export that cannot be written fails the export", up to "Issue 200 tracks this case." This record decides that case.

This refines ADR-0024 too, and replaces this sentence of it:

- In its rules of the output: "Help that the user asks for, with `kortopi help plan`, `kortopi plan --help`, or `-h`, goes to standard output and exits with 0." Such help goes to standard output, and exits with 0 when the help was written, and with 1 and `kortopi: write the help: <error>` when it could not be. The sentences after it, on a wrong flag, hold.

ADR-0021 holds as it is: a command that failed exits with 1.
ADR-0065 holds too: the last line of standard error tells the outcome of a failed run, as long as standard error can be written.
ADR-0076 holds as written.

### Consequences

- Good, because status 0 of `kortopi version` and of the help says that the text was written: `kortopi version > version.txt` on a device that is full ends with 1 and a line, not with 0 and an empty file.
- Good, because every command treats a failed write to standard output in one way, and a failed write to standard error in another, and the reference gives one rule for each.
- Good, because an export whose note cannot be written writes its files, as the same export without a note does, and as a plan and an apply go on after a note that they cannot write.
- Bad, because `kortopi version` and the help, into a pipe whose reader has exited before the pipe took the text, now end with 1 and a line on standard error, where they ended with 0, as a plan does (ADR-0078). The text is one write, so a text that the pipe takes whole before its reader exits ends as before.
- Bad, because a note that cannot be written is lost without a trace: an export of a table without a primary key can end with 0 and nothing that says that a plan of the table needs a key, which the first plan of its file then says in its own error. A table that a file declares is exported in the format of that file, whatever `--format` says, and the export ends with 0: when the note of that is lost, the name of the file, in its line on standard output, is what is left to show that the file kept its format.

### Confirmation

- In `cmd/kortopi`, in `make check`:
  - `TestRunWhoseOutputFails` runs `version`, `--version`, and each form of the help in the process of the test, with a standard output whose every write fails as on a device that is full. Each ends with status 1, and with the line of the version or of the help, and nothing else, on standard error.
  - `TestVersionAndHelpWhoseReaderHasGone` runs `kortopi version`, `kortopi help`, and `kortopi plan --help` as the binary runs, with a standard output whose reader has gone. Each ends with status 1, and with the line on standard error. `kortopi --version` with standard error on the same pipe ends with status 1 and no line.
  - `TestRunExportWhoseNotesFail` runs an export that has a note, with a standard error whose every write fails. It writes its file and its lines on standard output, and ends with status 0.
  - `TestRunApplyWhoseNotesFail` runs an apply that leaves a sequence behind, which gets a note, with a standard error whose every write fails. It commits, writes its result, and ends with status 0.
  - `TestRunWhoseUsageCannotBeWritten` runs no command, an unknown command, `kortopi help`, `--help`, and `-h` with something that has no help, and wrong flags and arguments, with a standard error whose every write fails. Each ends with status 1, and writes nothing on standard output.
- In `internal/export`, in `make check`, `TestRunOutputErrors` runs an export of two tables that have a note each, with notes whose every write fails: the export writes both notes, both files, and its lines, and succeeds. A failing output still fails it.
- In `cmd/kortopi`, against PostgreSQL 15 to 18, in `make check-all`, `TestExportWhoseStandardErrorReaderHasGone` exports a table without a primary key as the binary runs. With a standard error that the test reads, the export prints the note of the table, so the export has a note to lose. With a standard error whose reader has gone, and standard output in a file, it ends with status 0, the lines on standard output, and the file. With standard output on the same pipe, it ends with status 1, and the file is in place.
- Without this change, the version and the help end with 0 and no line, and the export ends with 1 and no file, so these tests fail. Only the parts that pin what this change keeps pass: the failing output of `TestRunOutputErrors`, the export whose standard error the test reads, `TestRunApplyWhoseNotesFail`, and `TestRunWhoseUsageCannotBeWritten`.
- Review checks that a new write to standard output returns its error to the command, which reports it, and that a new write to standard error drops its error, as `_, _ =` does; no check can tell the two streams apart.

## Pros and Cons of the Options

### One rule for every command: a failed write to standard output fails the run, and a failed write to standard error never does

- Good, because status 0 says, in every command, that what the command was asked for was written.
- Good, because what a run does to the database and to the files does not turn on whether a line about the run could be written.
- Bad, because a note or a warning that cannot be written leaves no trace, and the status alone tells the outcome.

### Leave both cases as they are, and document them

- Good, because nothing changes in the code.
- Bad, because `kortopi version` and the help keep a status 0 for a text that they did not write, which a script that keeps the version cannot tell from success.
- Bad, because an export writes no file for a note that it could not write, while the same export without the note succeeds, and the reference has to give both exceptions.

### Fail every run whose standard error cannot be written

- Good, because it is consistent the other way: no line is lost without the status saying so.
- Bad, because an apply would then have to stop before its commit at a warning of the server that it cannot write, or fail after a commit that it made, and its status would no longer tell whether it committed (ADR-0078).
- Bad, because the error of such a failure cannot be told to anyone, since standard error is what failed: the run ends with 1 and no line.

### Keep the exception of the notes of an export: fail it before any file when a note cannot be written

- Good, because a note that says something that matters, as that a plan of a table without a key fails, is not lost while the export succeeds.
- Bad, because the same export without a note succeeds under the same standard error, so whether the export writes its files turns on a line about one table, and a plan and an apply drop their notes.
- Bad, because the export then fails with its error lost, and status 1 and no file are all that it leaves.

## More Information

- Issue 200 and issue 201.
- ADR-0021, ADR-0024, ADR-0065, ADR-0076, ADR-0078.
- The reference for automation: [What a script can rely on](../reference/automation.md#what-a-script-can-rely-on); the reference of [kortopi export](../reference/export.md#output-and-errors).
