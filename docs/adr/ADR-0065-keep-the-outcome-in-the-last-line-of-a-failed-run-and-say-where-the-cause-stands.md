---
status: accepted
date: 2026-12-05
---

# ADR-0065: Keep the outcome in the last line of a failed run, and say where the cause stands and what an alert must carry

## Context and Problem Statement

Issue 49 lists messages of a failed run that do not let the operator act.
ADR-0056 answered four of them, and left this one to a decision of its own: an alert that shows only the last line of standard error shows `kortopi: nothing was changed`, and never the cause, which stands in the line or lines before it.

The last line is a promise to scripts.
ADR-0026 made `kortopi: nothing was changed` the last line of a failed apply, ADR-0043 put before it the line of a session whose end the server did not confirm, and ADR-0045 lets it name the sequences that the apply had moved.
The reference for automation tells a pipeline to tell the outcomes of a run apart by the exit status (ADR-0021) and by the last line of standard error.

kortopi prints a failure as follows today:

- Every line of an error starts with `kortopi:`. kortopi prints each line of the message of an error with the prefix, so each of several errors that kortopi reports together, each attempt of a failed connection, and each line of a detail of PostgreSQL that holds a line break gets a line of its own with the prefix (ADR-0024).
- The error comes after every line that the run printed on standard error while it ran: the notes, `note: <message>`, among them the warnings of the server (ADR-0056); the line of an apply that waits for another apply (ADR-0026); and the line of an interrupt after the commit has started (ADR-0043). kortopi prints the error once the session of the run has closed, which writes the last note, and an apply prints its last line right after the error, so no line comes between them or after them.
- The plan of an apply goes to standard output, before the first write.
- Only an apply prints a line of the outcome. A plan and an export end with their error. The error of an export that failed while it wrote its files ends with the files that it wrote, or with `no file was written`. After a mistake in the flags, the error is the first line, and the usage of the command follows it. After a commit whose outcome is not known, a line of the sequences that the apply had moved, and notes on those sequences, can follow the error.
- A cause can take several lines: a failed connection takes a line for each attempt, an apply that lacks several privileges a line for each, and a detail of PostgreSQL with a line break two.

How does the operator who reads an alert get the cause, while a pipeline keeps what it relies on?

## Decision Drivers

- A pipeline keeps what it relies on: the exit statuses, and the last line of a failed run, as ADR-0056 kept them.
- The operator sees the whole cause, also a cause of several lines, with the step to take at its end.
- One rule holds for every command and every failure.

## Considered Options

- Keep the last line, and say in the reference where the cause stands and what an alert must carry
- Print the outcome first and the cause last
- Put the cause into the line of the outcome

## Decision Outcome

Chosen option: "Keep the last line, and say in the reference where the cause stands and what an alert must carry", because kortopi prints the whole cause already, in one place, right before the last line: what an alert lacks is in what it takes from standard error, and the reference can say what to take without a change of the output.

The rules are as follows.

- The output of kortopi does not change. A failed apply ends with `kortopi: nothing was changed`, or with that line and the sequences that it names, as ADR-0026, ADR-0043, and ADR-0045 decided, and the other failures end as they do.
- The reference for automation says, where it tells a pipeline how to read the outcome of a run, that the last line says the outcome and not the cause, and that the cause stands in the lines before it, on one line or several. An alert or a notification of a failed run carries every line of standard error that starts with `kortopi:`, or all of standard error, and not the last line alone. The reference shows a failed apply whose connection failed: the error on three lines, and the last line.
- The rule holds for every failure of a command, since every line of an error starts with `kortopi:`: the error of a plan and of an export, the error before the usage after a mistake in the flags, and the error of a commit whose outcome is not known, with the line of the sequences that can follow it.
- The lines that start with `kortopi:` also hold two lines that are no errors: the line of an apply that waits for another apply, and the line of an interrupt after the commit has started. Both come before the error. The reference for automation named them among the notes, which start with `note:`, and now says that they start with `kortopi:`.
- All of standard error also holds the notes, such as the warnings of the server, which come before the error.
- The reference of `kortopi apply` points to that passage where it says that the last line of a failure is `kortopi: nothing was changed`.

### Consequences

- Good, because nothing that a pipeline or a script reads changes: no exit status, no line, and no order of the lines.
- Good, because an alert that follows the reference shows the whole cause, also one of several lines, with the step to take at its end.
- Good, because one rule, the prefix `kortopi:`, finds the error of every failure of every command.
- Bad, because an alert that shows the last line alone still shows `kortopi: nothing was changed` and no cause, until its operator changes what it takes: kortopi cannot see what an alert shows.
- Bad, because the lines that start with `kortopi:` hold the line of a wait for another apply and the line of an interrupt during the commit, which are no errors, so an alert that takes them shows them too.
- Bad, because a cause of several lines makes an alert of several lines: a failed connection to a list of hosts gives a line for each attempt.

### Confirmation

- Unit tests in `cmd/kortopi` pin the lines that the reference describes: `TestPrintError` the prefix on each of several errors reported together; `TestConnectionFailureWithSeveralAttempts` the lines of a failed connection, each with the prefix; `TestRunApply` the whole standard error of a failed apply, the error before `kortopi: nothing was changed`; and `TestCommitRejectedAfterAnInterrupt` the line of an interrupt during the commit before the error.
- Integration tests in `make check-all`: `TestInterruptedApplyCommand` in `cmd/kortopi` pins the line of a wait for another apply, the error, and the last line, in this order; `TestApplyWhoseSessionEndsDuringTheWaitForAStandby` pins a note of a warning of the server before the error of a commit whose outcome is not known.
- Review keeps the passage of the reference in step with these lines.

## Pros and Cons of the Options

### Keep the last line, and say in the reference where the cause stands and what an alert must carry

- Good, because no exit status, no line, and no order changes, and the rule covers every failure.
- Bad, because the cause reaches an alert only when its operator follows the reference.

### Print the outcome first and the cause last

- Good, because an alert that shows the last line would show the last line of the cause.
- Bad, because it breaks the promise of the reference for automation about the last line: a pipeline that reads the outcome there would read a cause instead, a breaking change.
- Bad, because a cause of several lines still does not fit in the last line: a failed connection would show its last attempt alone.

### Put the cause into the line of the outcome

- Good, because the last line would hold both.
- Bad, because the line would no longer match a fixed text, which a pipeline looks for, and would differ for every cause.
- Bad, because the line would grow very long: a cause of several lines would have to be joined into it, and the step to take of each error with it.

## More Information

- [Run kortopi from scripts](../reference/automation.md#the-cause-of-a-failure), the passage that this record adds
- [kortopi apply](../reference/apply.md#read-the-output), the lines of a failed apply
