---
status: accepted
date: 2026-12-05
---

# ADR-0068: Report a crash with status 1 and the line of its outcome, and end the crashes that kortopi cannot report with SIGABRT and no core file

## Context and Problem Statement

Issue 135: a crash of kortopi exits with status 2, the status that `kortopi plan --exit-code` gives to a plan that is not empty (ADR-0021), and prints no line that starts with `kortopi:`.
A scheduled drift check then reports a drift for a bug of kortopi, and an alert that takes the lines that start with `kortopi:` (ADR-0065) shows nothing.

The runtime of Go decides the status of a crash. In Go 1.27.4, which `mise.toml` pins:

- A panic that no function recovers, and a fatal error of the runtime, such as concurrent writes to a map, print the error and the stack, and call `exit(2)` (`src/runtime/panic.go`, `fatalpanic` and `fatalthrow`). The documentation of `GOTRACEBACK` in the package `runtime` says that a failure "exits with exit code 2".
- SIGQUIT, and the other signals on which the runtime throws, end the process the same way: SIGILL, SIGTRAP, SIGABRT, SIGSYS, SIGSTKFLT on Linux, and SIGBUS, SIGFPE, and SIGSEGV when another process sends them (`sighandler` in `src/runtime/signal_unix.go`, and the table of the signals of each system, such as `src/runtime/sigtab_linux_generic.go`). The signals that end a process without a crash do not: SIGHUP, and SIGINT and SIGTERM where kortopi does not catch them, end it by the signal itself (`dieFromSignal`), and so does SIGPIPE on a write to a standard output or error whose reader has gone. A shell reports each as 128 and the number of the signal.
- With `GOTRACEBACK=crash`, or `debug.SetTraceback("crash")`, the runtime "crashes in an operating system-specific manner instead of exiting. For example, on Unix systems, the crash raises SIGABRT to trigger a core dump." Its `crash` calls `dieFromSignal(SIGABRT)`, which falls back to `exit(128+6)` when the signal does not end the process, as for the process 1 of a container (`src/runtime/signal_unix.go`). `SetTraceback` cannot set a level below that of `GOTRACEBACK` in the environment, and raises a level below its own.
- On Windows, `crash` raises the exception of the crash through `RaiseFailFastException`: the exception of the system that caused it, such as an access violation, with its code, and for any other crash, a panic or a fatal error among them, an exception whose code is 2, "the expected exit status" (`dieFromException` in `src/runtime/signal_windows.go`). At its start, the runtime sets the error mode of the process so that Windows Error Reporting does not run for its faults, and only the level `wer` turns it back on (`preventErrorDialogs` and `enableWER` in the same file). The documentation says that `wer` "is like crash but doesn't disable Windows Error Reporting".
- A function that one goroutine defers cannot recover the panic of another goroutine.

kortopi starts goroutines of its own: the one that watches the signals of an interrupt, the read of the newest schema in the check after the deletions, the commit of an apply, which the run waits for, and the functions of `context.AfterFunc`, which the runtime runs in goroutines of their own.
The driver of PostgreSQL starts more, and runs functions of kortopi in some of them: it runs the watcher of the contexts of a session with `context.AfterFunc`, and it dials, and checks the handshake of TLS, to send a cancel request, from that watcher and from the goroutine in which it closes a broken connection.

Before this record, with the binary of origin/main for SIGQUIT, and with a program that sets up its process as that `main` does for the other cases, on macOS arm64 and on Linux arm64 and amd64 in containers:

| Case | macOS arm64, Linux arm64, Linux amd64 |
|---|---|
| a panic in the goroutine of the run | status 2, first line `panic: ...`, no line that starts with `kortopi:` |
| a panic in another goroutine | status 2, first line `panic: ...`, no line that starts with `kortopi:` |
| a fatal error | status 2, first line `fatal error: concurrent map writes` |
| SIGQUIT during `kortopi plan --exit-code` | status 2, first line `SIGQUIT: quit`, 220 to 233 lines, none of them with `kortopi:` |

How does a crash get a status other than 2, and lines that a pipeline and an alert can read, while kortopi says no more about the database than it knows?

## Decision Drivers

- Status 2 means that the plan is not empty, and nothing else, wherever the runtime lets kortopi decide the status.
- A crash that kortopi can report prints lines that start with `kortopi:`, and its last line is a line of the outcome that a pipeline can match (ADR-0065).
- kortopi never says `nothing was changed` when it cannot know, and nothing that kortopi does after that line makes it untrue. A crash of an apply once its commit may have gone to the database says that the outcome is not known, in the words of the message of ADR-0043. A crash before that still ends the session, so that the transaction rolls back.
- No file that could hold the password or the rows of the declaration is written because of a crash: no core file on any platform of a release.
- The stack of a crash stays on standard error, for the report of the bug.
- What kortopi cannot cover is documented, with what a script does about it.
- The code that ships holds no way to make a crash.

## Considered Options

- Recover the panics of kortopi, and end the other crashes with SIGABRT where no core file can be written
- Recover the panics of kortopi, and leave the other crashes to the runtime
- Let the runtime end every crash with SIGABRT, and recover nothing
- Run kortopi under a parent process that gives every crash a status of its own
- Give a plan that is not empty another status than 2

## Decision Outcome

Chosen option: "Recover the panics of kortopi, and end the other crashes with SIGABRT where no core file can be written", because a panic of kortopi, the crash that a bug of kortopi makes most often, then ends with status 1 and the lines of a failure, the line of the outcome last, and every other crash after the start of `main` on Linux and macOS ends with a status above 128, which a pipeline already reads as a run that a signal ended. Windows, a crash before `main`, and a crash on a system that refuses the limit of a core file or the attribute of the process keep status 2, and the reference says how a script tells it from a drift.

The rules are as follows.

**A panic that kortopi recovers.**

- `main` defers a recover around all that it does, and `run` around the command, so that a panic of the goroutine of the run ends the run with status 1.
- Once a command has its session, a panic of the goroutine of the run closes the session before the report, in a function that the command defers: the server ends the session at once, and rolls back a transaction that had not committed. A commit that the panic cut off before its answer keeps the connection busy: the close then sends no rollback, and no cancel request during a commit (ADR-0043), so the server finishes the commit, as when the process ends. A panic while the command opens its session leaves the connection to the end of the process.
- Every goroutine that kortopi starts, with `go`, with `context.AfterFunc`, or with `Go` of a group, defers `dialect.Recover` first. So does every function of kortopi that the driver runs in a goroutine of its own: the watcher of the contexts of a session (`HandleCancel` and `HandleUnwatchAfterCancel`), the dialers, the hook after a dial, and the check of the protocol of TLS. `dialect.Recover` reports the panic with the stack of that goroutine, and ends the process with status 1 at once, since nothing else can stop the goroutine of the run, which may wait for the server. The process closes its connections as it ends, and the server rolls back a transaction that had not committed once it notices: at once for a session that waits for kortopi, and only after its statement for a session that runs one, as for a run that SIGKILL ends. When the driver runs one of those functions in the goroutine of the run, as it runs `HandleUnwatchAfterCancel`, its panic takes the same way, without the close of the session.
- The report is the error, the stack as `runtime/debug.Stack` gives it, and the line of the outcome:

  ```text
  kortopi: internal error: <the value of the panic>: kortopi stopped on a bug of its own: report it, with the stack that follows
  goroutine 1 [running]:
  ...
  kortopi: nothing was changed
  ```

  One panic is reported. A panic of another goroutine after it waits for the end of the process, without a report of its own.
- The line of the outcome is that of the command:
  - A plan: `kortopi: the plan was stopped, and the database is as it was`.
  - An export: an export moves each file into place once it is whole, and a panic leaves the temporary files of the others; the export may still move a file into place, without naming it, until the process ends.

    ```text
    kortopi: the export was stopped: it may have written files of the tables, and left temporary files, whose names start with a dot and end with .tmp, in the data directory: remove the temporary files, and export again
    ```

  - An apply before it calls the commit of its session: `kortopi: nothing was changed`, or that line with the sequences that the apply had moved or may have moved, as ADR-0045 gives it. kortopi records the sequences of a table before their moves, each as one that may have moved forward, and then the moves that the session returns.
  - An apply once it has called the commit: the message of a commit without an answer, with a cause of its own, and the lines of the sequences, as after such a commit: those that stay moved, and a note for each sequence that the apply left behind, which needs its move if the commit was made (ADR-0045). The apply hands kortopi both, last before its commit.

    ```text
    kortopi: commit the apply: the commit got no answer from the database, so it is not known whether the changes were made: run kortopi plan to see the state of the database (cause: kortopi stopped on an internal error after the commit had started)
    ```

    It says so also when the answer had come before the panic: kortopi does not tell the two apart there, and a plan does.
  - `version` and the usage: no line of an outcome, since they touch no database.
- A panic of the report itself, as it writes the line of the outcome, is reported after it: its error, which calls it a second bug, its stack, and then the line of the outcome that the state of the run makes true by itself, without the names of sequences. An apply then says `kortopi: nothing was changed` only when it had neither moved a sequence nor called its commit. When it had moved one, it says:

  ```text
  kortopi: nothing was changed but the sequences that the apply had moved before its commit, which a rollback does not move back, so they only skip values
  ```

  Once it had called its commit, it gives the message of a commit without an answer.
- The report is whole, and its line of the outcome is the last line of kortopi. A lock orders the report with each step of the run that the outcome speaks of (the moves of the sequences, the record of them before the commit, and the call of the commit), with each line that the run writes, and with the exit of `main`. The report of a goroutine other than the one of the run keeps the lock until the process is gone: the run goes on until the exit takes effect, but it then neither moves a sequence nor commits, its lines wait, and `main` does not exit with the status of the run. This cannot hold up the exit, since the goroutine of the report needs the lock for nothing after it, and `os.Exit` runs no deferred function. After the report of the goroutine of the run, the lines of the run are dropped, and `main` exits with status 1. What can still follow the last line of kortopi is the report of the runtime for a crash that kortopi does not recover, such as a panic of a goroutine of a library while kortopi reports, which then ends the process with SIGABRT.

**A crash that kortopi cannot recover.**

- On Linux and macOS, `main` first sets the limit of a core file, `RLIMIT_CORE`, to 0, and on Linux makes the process not dumpable, with `prctl(PR_SET_DUMPABLE, 0)`. Only when both succeed does it call `debug.SetTraceback("crash")`. A panic of a goroutine that a library started, a fatal error, SIGQUIT, and the other signals on which the runtime throws then end kortopi with SIGABRT, which a shell reports as status 134, after the runtime has printed the error and the stacks of every goroutine, those of the runtime among them.
- `debug.SetTraceback("crash")` raises the level of `GOTRACEBACK` that the user set: with `none`, `single`, or `all`, a crash that kortopi does not recover still prints the stacks of every goroutine and ends with SIGABRT. kortopi keeps that: a lower level would give back status 2, and a crash prints its stacks on standard error only.
- The limit alone does not keep a core file from being written on Linux. The manual page core(5) says that the limit is not enforced for a core that the kernel pipes to a program, as the setting `core_pattern` of the system can make it. A process that is not dumpable gets no core file, piped or not (the manual page PR_SET_DUMPABLE(2const)). On macOS, the limit decides whether the kernel writes a core file.
- On Linux, the files of a process that is not dumpable under `/proc` belong to root, and only a process with the capability `CAP_SYS_PTRACE` may trace it. The process still reads its own descriptors through `/dev/fd`, as a password file that a pipeline hands it as `/dev/fd/3`.
- When the system refuses either call, as a filter of system calls of a container can, kortopi leaves the level of `GOTRACEBACK` as it is: a crash that kortopi does not recover then ends with status 2, as before this record, and writes no core file when the limit was set. kortopi prints no line about it: such a system refuses the calls on every run, and a line on every healthy run would be noise in the logs, and would set off an alert that matches it.
- On Windows, kortopi keeps the default of the runtime. `crash` would end a panic of a goroutine of a library and a fatal error with status 2 all the same, and only a crash that an exception of the system caused with the code of that exception, so it would not free status 2. The documentation and the source say that `crash` keeps Windows Error Reporting off, so it would not write a dump either; this was read in the source of Go 1.27.4, not run on Windows, and kortopi does not change how a process ends where no test can observe it.
- SIGQUIT stays with the runtime: its dump of every goroutine shows where a run that hangs waits.
- A crash before `main`, in the start of the runtime or of a package, ends with status 2 on every platform.

**The reference.**
The reference for scripts says which statuses a crash gives: 1 with the report for a panic that kortopi recovers, 134 on Linux and macOS for the other crashes, and 2 on Windows, before `main`, and where the system refuses the limit or the attribute.
Its drift check reads status 2 as a drift only when the plan on standard output holds its summary line, which starts with `Plan:`, and as a failed check otherwise: a crash never prints that line, and a plan that is not empty always does.
With `--format sql`, the check looks for the first line of a script, `-- Written by kortopi`, which only a plan that is not empty writes.
The references of `kortopi plan`, `kortopi apply`, and `kortopi export` give their lines.

This record keeps the statuses of ADR-0021: 1 now also stands for a bug that kortopi reports, and a status above 128 also for a crash that it cannot report.

After this record, with the test binary of `cmd/kortopi` run as kortopi, which stages the panics and the fatal error, and with the binary for SIGQUIT, on the same platforms, with `ulimit -c unlimited` in the containers and `core` in `core_pattern`:

| Case | macOS arm64, Linux arm64, Linux amd64 |
|---|---|
| a panic in the goroutine of the run | status 1, first line `kortopi: internal error: ...`, last line `kortopi: the plan was stopped, and the database is as it was` |
| a panic in a goroutine of kortopi | the same |
| a panic in a goroutine of a library | status 134, first line `panic: ...`, no line that starts with `kortopi:`, no core file |
| a fatal error | status 134, first line `fatal error: sync: unlock of unlocked mutex`, no core file |
| SIGQUIT during `kortopi plan --exit-code` | status 134, first line `SIGQUIT: quit`, 482 to 571 lines, no core file |

With `GOTRACEBACK=crash` alone, without the limit and the attribute, each of the four cases wrote a core file on Linux arm64 and amd64, and each core file held a marker that the process kept in memory.
In a container on Linux arm64 whose filter of system calls refused `prctl(PR_SET_DUMPABLE, 0)`, the fatal error ended with status 2, and the process had a limit of a core file of 0 and stayed dumpable.

### Consequences

- Good, because status 2 of a run on Linux and macOS means a plan that is not empty, for every crash after the start of `main` on a system that lets kortopi set the limit and the attribute.
- Good, because a panic of kortopi, in any goroutine that kortopi starts and in any function of kortopi that the driver runs, ends with the lines of a failure, the stack for the report of the bug, and the line of the outcome last, which a pipeline matches as it matches that of any failure.
- Good, because the line of the outcome of an apply says no more than kortopi knows, and stays true: nothing was changed before the commit, no commit or move of a sequence follows it, and the outcome is not known after the commit started.
- Good, because no core file is written on Linux and macOS, also where `core_pattern` pipes a core to a program, and Windows does what it did.
- Bad, because a panic of a goroutine of a library, a fatal error, and SIGQUIT print no line that starts with `kortopi:` and no line of an outcome: the runtime prints their report, and kortopi does not run after it.
- Bad, because Windows, a crash before `main` everywhere, and a crash on a system that refuses the limit or the attribute keep status 2: a drift check has to look for the summary line of the plan too, as the reference shows.
- Bad, because a panic in a goroutine of kortopi ends the process without the steps of an interrupt: kortopi neither cancels the statement nor waits for the end of the session, so the session can hold its locks until its statement ends, as after SIGKILL.
- Bad, because a crash once the commit has started says that the outcome is not known also when the answer had come, which costs a plan.
- Bad, because a debugger of the same user cannot attach to kortopi on Linux, as the process is not dumpable, and the files of the process under `/proc` belong to root.
- Bad, because the level of `GOTRACEBACK` that a user sets to print less is raised: a crash that kortopi cannot recover prints every stack.
- Bad, because macOS writes a report of a crash that ends with SIGABRT in the logs of the user, `~/Library/Logs/DiagnosticReports`, where an exit with status 2 left none. In the tests, it held the stacks of the threads, the registers of the thread that aborted, the bytes of the code around the address of the fault, and the paths of the binary and of its libraries, but neither the arguments nor the environment of the process, nor the marker that the process kept in memory.
- Bad, because the runtime prints more on SIGQUIT and on a crash that kortopi cannot recover: the stacks of the goroutines of the runtime, and the registers.

### Confirmation

- Unit tests in `cmd/kortopi`, in `make check`:
  - `TestCrashOfARun` stops a plan with `--exit-code`, an apply at a write, while it moves a sequence, and once its commit has started, with a sequence that moved and with one that stayed behind, and an export, with a panic of their session. It compares the status, standard output, and standard error, all but the stack, and checks that the session closed.
  - `TestPanicOfAReport` makes the report of a panic of an apply panic as it writes the line of the outcome, before the commit, after a sequence moved, and once the commit has started, and checks the second report and the line that ends it.
  - `TestCrashOfAGoroutine` checks the report of a panic of a goroutine, the exit with status 1, that a second panic adds no report, and that the moves of the sequences, their record before the commit, and the call of the commit wait after the report.
  - `TestNothingAfterTheReportOfAGoroutine` lets an apply go on after the report of a panic of a goroutine, with an exit that does not end the process, and fails as soon as the commit or the move of a sequence comes after the line `kortopi: nothing was changed`. It failed in each of 20 runs when the report released its lock before the exit.
  - `TestReportBeforeTheExit` holds the report of a goroutine while the run writes a line and `main` exits, and checks that both wait for good, that the status is 1, and that the lines of the run after a report are dropped.
  - `TestEveryGoroutineRecovers` reads the code of the binary, and fails when one of these functions does not defer `dialect.Recover` first:
    - the function of a `go` statement, and of `AfterFunc`;
    - the function of `Go` or `TryGo`, as of `sync.WaitGroup` or a group of errgroup;
    - the methods `HandleCancel` and `HandleUnwatchAfterCancel`;
    - a function literal that dials or checks a handshake of TLS.

    It also fails on such a call whose function is not a literal, and on a dialer or a check of TLS of the configuration of the driver that is neither a literal nor the result of a call. It cannot see a function of kortopi that a library runs in a goroutine of its own through another interface or field, nor a panic in the code of a library.
  - `TestCrashOfTheProcess` runs the test binary as kortopi in a process of its own, for a panic before the run, a panic of the run, of a goroutine of kortopi, and of a goroutine of a library, a fatal error, and SIGQUIT, and checks how the process ended and its lines. On macOS, the cases that end with SIGABRT run only with `KORTOPI_TEST_SIGABRT=1`, since macOS writes a report of each to the logs of the user; on Linux, as in CI, they run always.
  - `TestCoreFileOfACrash` runs the test binary as kortopi through `start`, as the binary runs, from a process whose limit of a core file is raised to the hard limit, and checks that the run starts with a limit of 0 and, on Linux, not dumpable.
  - `TestDescriptorOfAProcessThatIsNotDumpable`, on Linux, runs a plan on a data directory that it gets as `/dev/fd/3`, and compares it with a plan on the path.
- `TestRunCommitting` in `internal/apply` checks that the apply hands the sequences that it moved and those that it left behind last before its commit.
- `TestDriverFunctionsRecover` in `internal/postgres` makes each function of kortopi that the driver runs in a goroutine of its own panic, and checks that the panic reaches the reporter.
- `TestRecover` in `internal/dialect` checks `dialect.Recover`.
- The integration test `TestCrashCommand` in `cmd/kortopi`, in `make check-all`, runs kortopi in a process of its own against PostgreSQL 15 to 18, and stops with a panic a plan with `--exit-code`, an apply after a write, in the goroutine of the run and in a goroutine of kortopi, an apply while its write waits for a row, after its commit, and while its commit waits. The process holds as it exits, and the test checks on the server meanwhile that a panic of the goroutine of the run had closed the session, and that one of another goroutine had not. It then checks the status, the lines, the session, and the rows: an apply that crashed before its commit changed nothing, its session ended at once when it waited for kortopi, and went on while its statement ran and ended after it; an apply that crashed once its commit had started committed. Without the close, the session of an apply that crashed after a write stayed idle in its transaction while the process held.
- The tests of the process ran on Linux arm64 and amd64 in containers as a user other than root, the cases that end with SIGABRT among them.
- The tests stage their panics themselves: a dialect of the tests wraps the sessions, and the test binary runs as kortopi when a variable of the environment of the tests says so.

## Pros and Cons of the Options

### Recover the panics of kortopi, and end the other crashes with SIGABRT where no core file can be written

- Good, because every crash after the start of `main` on Linux and macOS ends with 1 or a status above 128, where the system lets kortopi set the limit and the attribute.
- Good, because a panic of kortopi says what kortopi knows of the database.
- Bad, because it changes the limits and an attribute of the process on Linux and macOS, and Windows still gives 2.

### Recover the panics of kortopi, and leave the other crashes to the runtime

- Good, because no setting of the process changes, and macOS writes no report of a crash.
- Bad, because a fatal error, a panic of a goroutine of a library, and SIGQUIT keep status 2 on every platform, and a drift check reads them as a drift unless it looks for the summary line.

### Let the runtime end every crash with SIGABRT, and recover nothing

- Good, because it is one call, and no goroutine needs a recover.
- Bad, because no crash prints a line of kortopi or of the outcome: an apply that crashed once its commit had started would not say that the outcome is not known.
- Bad, because Windows keeps status 2.

### Run kortopi under a parent process that gives every crash a status of its own

A parent process, or `debug.SetCrashOutput` with a process that reads the output, could read the report of every crash and choose the status, on every platform.

- Good, because it would cover a fatal error and Windows too.
- Bad, because two processes stand where one stood: the signals of an interrupt (ADR-0043) reach the parent, which has to pass them on, and a signal that ends the parent alone leaves the child running.
- Bad, because it is much more code than the problem needs, for crashes that the runtime still describes on standard error.

### Give a plan that is not empty another status than 2

- Good, because status 2 would mean a crash on every platform.
- Bad, because every drift check that reads 2 as a drift, as the reference has shown since ADR-0021, would read a drift as a failed check: a breaking change for every user of `--exit-code`.

### Other choices within the chosen option

- Catch SIGQUIT, as an interrupt or as a crash with a report of kortopi: not taken. As an interrupt, it would lose the dump of every goroutine, which shows where a run that hangs waits. As a crash, kortopi would print less than the runtime does, while the status above 128 already says that a signal ended the run.
- `GOTRACEBACK=crash` on Windows: not taken. A panic and a fatal error would still end with status 2, and kortopi does not change how a process ends where no test runs.
- Hand the panic of another goroutine to the goroutine of the run, so that the deferred functions of the run end its session: not taken. The goroutine of the run can wait for the server without a bound, and each goroutine would need a way of its own to hand its panic over.
- Release the lock after the report of a goroutine, before the exit: not taken. The exit takes effect a moment later, and the run could commit or move a sequence in between, after a line that says that nothing was changed.
- Recover in the goroutines of the driver: kortopi cannot defer a function in a goroutine that it does not start. Each function of kortopi that the driver runs recovers its own panics instead; a panic in the code of the driver stays a crash that kortopi does not recover.
- Print a line at the start when the system refuses the limit or the attribute: not taken, for the noise that it would make on every run of such a system.
- Say the outcome that the answer of the commit gave, when the answer had come before the panic: not taken. kortopi would have to record the answer before anything else runs, and a panic between the answer and the record would still leave the outcome unknown to it. The message of the unknown outcome is right in either case, and a plan tells which.

## More Information

- [Run kortopi from scripts](../reference/automation.md#a-crash-of-kortopi), the statuses of a crash, and the drift check
- [kortopi apply](../reference/apply.md#read-the-output), the lines of an apply that crashed
- The documentation of `GOTRACEBACK` in the package `runtime` of Go, and of `SetTraceback` in `runtime/debug`; the manual pages core(5) and PR_SET_DUMPABLE(2const) of Linux
