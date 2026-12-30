---
status: accepted
date: 2026-12-30
---

# ADR-0092: Bound the guarantee by the counts, and put an apply that does what its plan shows first

## Context and Problem Statement

ADR-0080 states what an apply guarantees at its commit.
Its second sentence is about the counts of the transaction: "In every table, declared or not, the database counted for the transaction no deletion and no update beyond what the output announced: the writes of the plan, and what the foreign keys do with them, within the bounds of ADR-0039, ADR-0042, and ADR-0084."
Among what the counts cannot tell, the record names "an update within the bounds".
It also says how a report is weighed: "An apply that commits a deletion or an update of a row beyond what its output announced, in a table that the settings file does not name, breaks the guarantee. That is a defect."

For a write within the bounds, these sentences can be read in two ways.
The bounds of the updates hold an allowance for the actions `ON UPDATE` of the foreign keys (ADR-0084, ADR-0088, ADR-0089).
Where an action that the allowance counts does not write its row, as where a trigger wrote the row first, the bounds leave room, and a trigger can update a row that the plan does not show within that room.
By the first reading, such an update is what the counts cannot tell, a known limit.
By the second, it is a defect.

The records that followed took the second reading.
ADR-0090 says of leaving such an update: "a write of a row that the plan does not show commits, against ADR-0080, wherever an action leaves room".
It adds a check of the versions of the rows that the plan does not show, and ADR-0091 changes what that check saves and how it reads.

Three things followed.

- The check of ADR-0090 made applies that do what their plan shows wait for a lock on a partition that the declaration does not name, and fail on `temp_file_limit` (issues 250 and 251).
- ADR-0091 ended those. Its check stops an apply for a write that leaves nothing behind (issue 256), still fails on `temp_file_limit` where a declared table is partitioned or two declared tables share a tree (issue 255), takes time that grows with the square of the rows under a cost setting (issue 257), and waits for a lock where the effect of the deletions reaches outside the declared tables (issue 259).
- Each of the two records names writes that its check does not see (issues 247, 248, 249, and 254), and each review that looked for such writes found more.

So the check cannot be made complete, and each step that closed one way cost applies that do what their plan shows.
A write of a statement that runs with `track_counts` off leaves no count (issue 254), and a `TRUNCATE` and an insertion can put a changed row back at its saved place (issue 248).
The room needs three things at once: a plan that changes a referenced column, an action `ON UPDATE` that does not write a row that the allowance counts for it, and a trigger that writes another row of the same tree.

No record says which of the two comes first: that an apply which does what its plan shows commits, or that a write within the bounds stops.
ADR-0090 and ADR-0091 hold both as drivers.

Does the guarantee of ADR-0080 hold the rows that are written within the bounds, or the counts alone, and which gives way where a check and an apply that does what its plan shows are at odds?

## Decision Drivers

- kortopi guarantees only what its checks can hold (ADR-0080).
- An apply that does what its plan shows commits. An apply that stops, fails, or waits in vain costs a deployment of any team, while a write within the bounds needs a trigger of the kind above.
- "Every check costs queries, code, and applies that stop in vain, and a list of checks against code is never complete" (ADR-0080).
- A report can be weighed by a rule, without a discussion of how rare its case is.
- What the check of the versions stops today, it goes on stopping where that costs no apply that does what its plan shows.

## Considered Options

- Bound the guarantee by the counts, keep the check of the versions as a check beyond the guarantee, and put an apply that does what its plan shows before it
- Hold the rows within the bounds as part of the guarantee, and go on closing each way
- Remove the check of the versions
- Bound the guarantee by the counts, and keep the costs of the check of the versions as known limits

## Decision Outcome

Chosen option: "Bound the guarantee by the counts, keep the check of the versions as a check beyond the guarantee, and put an apply that does what its plan shows before it", because the counts are the one signal that holds for every table and every write (ADR-0080), a write within the bounds can be made in ways that nothing in the transaction shows, and each check that closed one of those ways stopped, slowed, or failed applies that do what their plan shows.
No apply behaves otherwise for this record: it decides how the guarantee reads, how a report is weighed, and what later changes to the checks may do.

The rules are as follows.

- **The guarantee.** The second sentence of the guarantee of ADR-0080 is about the numbers that the database counts, and nothing wider: in each table, the deletions and the updates that the database counted for the transaction lie within the bounds that the records give (ADR-0039, ADR-0042, ADR-0084, ADR-0088, ADR-0089). It does not say which rows, or which columns of a row, the writes within those bounds wrote. The first and the third sentence stay as they are.
- **A write within the bounds.** A deletion or an update of a row that the plan does not show, or of a column that the plan does not show for a row, is outside the guarantee where the counts hold it within their bounds. So is a write that the database does not count. An apply can commit them with exit status 0. That is a known limit of the reference, and not a defect.
- **The check of the versions.** The check of ADR-0090 and ADR-0091 stays, with what it stops today. It is a check beyond the guarantee, as the checks of ADR-0048, ADR-0053, and ADR-0063 are under ADR-0080: it stops what it finds, and what gets through it is a known limit, not a defect. No check, and no new part of this check, is added for a write within the bounds or for a write that the database does not count.
- **An apply that does what its plan shows.** An apply does what its plan shows where its rows are as its output announced, and where its transaction made no deletion and no update but those of the plan and those that the foreign keys make with them. Such an apply must commit. Each of these is a defect of the check that causes it, whether the check holds the guarantee or lies beyond it:
  - the apply stops on a bound of the counts;
  - the apply fails in a statement that a check runs, on a limit of the server, as `temp_file_limit`, where the room that the statement needs grows with the rows that the plan does not show;
  - the apply waits for a lock that a check alone takes, on a relation that the plan does not write and that the foreign keys of its writes do not reach.
- **A stop of a check beyond the guarantee.** Where the counts lie within their bounds and the rows are as the output announced, a stop by a check beyond the guarantee is a defect of that check, also where the transaction made a write that left nothing behind, as one that a block of a trigger rolled back. A stop by a bound of the counts for such a write stays what ADR-0080 names it, a known limit: the counts are the signal of the guarantee, and they cannot tell that write from one that stands.
- **How such a defect is fixed.** A fix of a bound may widen it, to what the plan and the foreign keys can do where the apply cannot tell the number. The room that the wider bound leaves is a known limit, by the second rule, and no check is added to hold it. A fix of a check beyond the guarantee narrows that check: it leaves a tree out, or drops a stop. Where no narrowing fixes the defect, a record weighs removing the check against keeping the defect.
- **A cost in time.** An apply that does what its plan shows and commits, in a time that a check makes long under a setting of the server that is not its default, is no defect. The reference names the setting.
- **How a report is weighed.** This is asked in order:
  1. Did the apply commit, with counts beyond their bounds, in a table that the settings file does not name? That breaks the guarantee, and is a defect.
  2. Did an apply that does what its plan shows stop, fail, or wait, as the rules above say? That is a defect.
  3. Did the apply commit a write within the bounds, or one that the database does not count? That is no defect. Where the reference does not name the way, the page is completed. An issue for it is a proposal, and takes the label `enhancement`.
- **Reviews.** A review of a change to the checks of the counts or of the versions asks whether an apply that does what its plan shows still commits, and whether the change does what its record says. It does not search for further writes within the bounds. One that it meets goes to the reference.

This refines ADR-0080:

- "An apply that commits a deletion or an update of a row beyond what its output announced, in a table that the settings file does not name, breaks the guarantee. That is a defect." It breaks the guarantee where the counts show it beyond their bounds. Within them, it is a known limit.
- "An apply that stops although its rows are as the output announced, and an error that misleads, are defects, as before." So is an apply that fails or waits, as the rules above say.

This refines ADR-0090:

- "a write of a row that the plan does not show commits, against ADR-0080, wherever an action leaves room": it commits outside the guarantee. The check of that record stays, beyond the guarantee.
- Its driver "The bounds of ADR-0084, ADR-0088, and ADR-0089 stay as they are, so that every apply that they stop still stops" no longer binds a fix of a bound that stops an apply which does what its plan shows.

This refines ADR-0091:

- Its driver "A write of a row that the plan does not show that ADR-0090 stops still stops" no longer binds a later change. A change that narrows the check for an apply that does what its plan shows may let such a write commit, and the reference then names it.

By these rules, the open issues fall as follows on the day of this record.
Issues 241, 253, 255, 256, 258, and 259 report defects.
Item 1 of issue 243 and issues 247, 248, 249, and 254 report known limits.
Issue 257 reports a cost in time.

### Consequences

- Good, because a report is weighed by three questions, and none of them asks how rare its case is.
- Good, because an apply that stops on a bound although it did what its plan shows can be fixed by a wider bound, without a new check for the room.
- Good, because the costs of the check of the versions can be fixed by narrowing it, and no later record has to keep every stop of ADR-0090.
- Good, because the reference says in one place what an apply answers for, and what a team has to read in its triggers.
- Bad, because a write of a row that the plan does not show commits within the bounds wherever the check of the versions does not see it, and a report of one is answered with the reference.
- Bad, because a wider bound adds room, and a narrower check sees less: an apply can commit a write that an earlier version stopped.
- Bad, because ADR-0090 and ADR-0091 read as if their check held a guarantee, and a reader has to come to this record to learn that it does not.
- Bad, because the three questions still need a judgment where a report does not say whether the rows are as the output announced.

### Confirmation

No check can enforce where the guarantee ends. Review enforces it: the review of the records and the changes that follow, and the triage of the reports by the three questions.
The section "What an apply guarantees" of the reference of `kortopi apply` states the rules for those who use kortopi.
The tests of ADR-0084 and ADR-0088 to ADR-0091 stay as they are, since no apply behaves otherwise.

## Pros and Cons of the Options

### Bound the guarantee by the counts, keep the check of the versions as a check beyond the guarantee, and put an apply that does what its plan shows before it

- Good, because the guarantee is what the counts can hold in every apply, as ADR-0080 chose.
- Good, because the check of the versions goes on stopping what it finds.
- Bad, because the check stays in the code, with its costs, until each is fixed.

### Hold the rows within the bounds as part of the guarantee, and go on closing each way

- Good, because every write of a row that the plan does not show that a check can see stops.
- Bad, because no check sees every such write, so the guarantee says more than the checks hold.
- Bad, because ADR-0090 and ADR-0091 each closed ways at the cost of applies that do what their plan shows, and each left a list of further ways.

### Remove the check of the versions

- Good, because the costs of the check end at once, and the code of two records goes.
- Bad, because the writes that the check stops today commit, where keeping the check costs nothing but the defects that the rules above name.
- Bad, because the defects of the bounds, as issues 241 and 258, stay.

### Bound the guarantee by the counts, and keep the costs of the check of the versions as known limits

- Good, because nothing changes in the code.
- Bad, because an apply that does what its plan shows goes on failing and waiting for a check that holds no guarantee.

## More Information

- This refines [ADR-0080](ADR-0080-guarantee-the-rows-that-an-apply-deletes-and-updates-in-every-apply-and-name-the-triggers-that-can-act-beyond-them.md), [ADR-0090](ADR-0090-check-the-versions-of-the-rows-that-the-plan-does-not-show-where-the-allowance-leaves-room.md), and [ADR-0091](ADR-0091-save-the-rows-of-the-declared-tables-alone-and-find-them-by-their-place.md).
- The guide for issues, for the labels: [docs/guides/issues.md](../guides/issues.md#labels)
- The reference for users: [docs/reference/apply.md](../reference/apply.md#what-an-apply-guarantees)
