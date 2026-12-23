---
status: accepted
date: 2026-12-24
---

# ADR-0089: Count one action `ON UPDATE` more for a row whose columns of a key changed before the update of the apply

## Context and Problem Statement

ADR-0088 counts the allowance of the actions `ON UPDATE CASCADE`, `SET NULL`, and `SET DEFAULT` by the rows that the writes of the apply wrote.
A row to update gives the number of the keys whose action writes it, less 1, plus 1 where the update of the apply wrote it.
The order of the updates decides whether a key writes the row: it does where the update of the declared table of the referenced row ran before the update of the table of the row, or where the declaration keeps the columns of the key.
Keys that share columns make a group, which counts once where the apply takes one of its keys to change a shared column.

The order of the updates does not show an action whose referenced row another action changes, in a statement of its own.
ADR-0088 names this as a consequence that it accepts, for a key of a table to itself and for a cycle of deferrable keys whose cascade comes through a third table.
Issue 221 reports the first, and issue 241 reports the second as its item 5.
In both, the apply does what its plan shows, and the check of the counts stops it.

```sql
CREATE SCHEMA e;
CREATE TABLE e.p (id int PRIMARY KEY, x text NOT NULL UNIQUE);
CREATE TABLE e.r (id int PRIMARY KEY, code text UNIQUE REFERENCES e.p (x) ON UPDATE CASCADE,
  parent_code text REFERENCES e.r (code) ON UPDATE CASCADE, note text);
INSERT INTO e.p VALUES (1, 'a');
INSERT INTO e.r VALUES (1, 'a', NULL, 'n'), (2, NULL, 'a', 'n');
```

The declaration gives row 1 of `e.p` the value `b`, row 1 of `e.r` the code `b`, and row 2 of `e.r` the parent code `b` and the note `m`.
The update of `e.p` cascades into row 1 of `e.r`, and that update cascades into row 2 by the key of `e.r` to itself, before the update of `e.r`, which writes row 2 again for its note.
The database counts 3 updates of `e.r` where the plan shows 2.
The key of `e.r` to itself gets nothing by the order of the updates, since one statement writes both rows of `e.r`, and the declaration changes the column of the key, so the apply stops:

```text
kortopi: table e.r: the database counted 3 updates in the transaction of the apply, which foreign keys "r_code_fkey" (ON UPDATE CASCADE) and "r_parent_code_fkey" (ON UPDATE CASCADE) can make, and the plan allows from 1 to 2
```

Issue 241 reports four more limits of ADR-0088, as items 1 to 4: a reached row to delete that a trigger deletes after the action updates it, two keys that share a column whose action that leaves the column as it is runs first, three keys of which one shares a column with each of the others, and two keys that share a column whose `SET DEFAULT` writes the value that the column holds.

How can the apply count an action that wrote a row to update where the order of the updates does not show it, without room for a write beyond the plan?

## Decision Drivers

- An apply that does what its plan shows commits.
- An apply deletes and updates only the rows that its plan shows (ADR-0080), and the check of the counts holds that sentence (ADR-0084): no change gives a write of another row room that it does not have now.
- The apply does not predict what the database does where it can observe it.
- kortopi creates temporary tables of the session and nothing else (ADR-0010).
- The check costs no round trip more than it does now.

## Considered Options

- Leave the stops, with `allow_unplanned_changes` as the way out
- Predict when a referenced row changes, one action deep
- Count every key whose columns of its own changed before the update of the apply
- Count one action more for a row, for the groups that the order gives nothing
- Replay the actions in their order

## Decision Outcome

Chosen option: "Count one action more for a row, for the groups that the order gives nothing", because, where no trigger or rule writes a row, only the action of a key changes the columns that no other key holds before the update of the apply, so such a column that holds another value shows an action that wrote the row, and 1 for the row, at most, leaves a trigger that changes the columns of several keys in one write no room beyond that write. Issue 221 and issue 241, item 5, commit, and every apply that stops for a write beyond the plan still stops, but in the limits below.

The rules are as follows.

- A column of a key is a column of its own where no other key whose action `ON UPDATE` can run in the apply holds it: no key of the table, of a partitioned table above it, or of a partition below it, whether or not that key reaches a row that the apply can tell. A key whose referenced row only an action changes reaches no row that the apply records (ADR-0088), but its action writes its columns, so it takes them from the keys that it shares them with. A key that shares no column has every column of its own.
- The record of a declared table whose rows the plan updates (ADR-0088) holds, for each key with columns of its own, the values that those columns held before the first write of the apply, and a note, false.
- In the batch of the update of the table, after its pick and before its statement, one more statement notes, for each recorded row to update that the table still holds by its match key, and for each such key, whether one of its columns of its own holds another value than the record. The statement updates the temporary table of the record: it is no DDL command, creates no temporary table, fires no event trigger, and makes no round trip more. Its error is that of a statement of the write. For the example above, it reads:

  ```sql
  UPDATE pg_temp."kortopi_4" AS x SET "n1" = ROW(s."code")::pg_catalog.record OPERATOR(pg_catalog.*<>) ROW(x."o1")::pg_catalog.record, "n2" = ROW(s."parent_code")::pg_catalog.record OPERATOR(pg_catalog.*<>) ROW(x."o2")::pg_catalog.record FROM ONLY "e"."r" AS s WHERE NOT x."deleted" AND x."k1" OPERATOR("pg_catalog".=) s."id"
  ```

- The note compares the images of the values, as the operator `*<>` of records does, and not by the equality of their types: the question is whether a write wrote another value, and a column of a key need not be declared. Both sides are cast to `pg_catalog.record`. Without the casts, PostgreSQL compares the two rows column by column, and looks for an operator `*<>` of the type of each column, which does not exist. In the images, NULL equals NULL, and a type modifier makes no difference.
- The note sees what the statements before the update of the table did: the actions, which run at the end of each statement, and the triggers and the rules. It does not see a trigger `BEFORE` of the update itself, which runs in that statement.
- After the last write, a row to update gives the sum, over the groups of its keys, of what ADR-0088 gives each group, plus 1 where a group that gives 0 holds a key that reaches the row and whose note holds. That 1 is 1 for the row, however many keys and groups it holds for, and a group to which ADR-0088 gives 1 or more gains nothing. The rest stays: plus 1 where the update of the apply wrote the row, less 1, and never less than 0.
- A row to delete gives what ADR-0088 decides.

The rule holds because of what writes a row before the update of the apply of its table. The writes of the apply that come first are the insert of the table, which writes only new rows, and the writes of other declared tables, which hold no row of this one, since a declaration never holds a partition and its parent both. Every deletion runs after every update. So, where no trigger or rule writes the row, only the actions `ON UPDATE` change it, and each writes the columns of its key alone. A column of its own that changed was written by the action of its key, and where the group of that key gives 0, ADR-0088 did not count that action. So the 1 never exceeds the writes of the row. Where a trigger or a rule changes such columns, one write of the row adds at most 1, which that write itself takes.

| Case | Before | Now |
|---|---|---|
| issue 221, a key of a table to itself whose referenced row another action changes | stops: `3 updates ..., which foreign keys "r_code_fkey" (ON UPDATE CASCADE) and "r_parent_code_fkey" (ON UPDATE CASCADE) can make, and the plan allows from 1 to 2` | commits |
| issue 241, item 5, a cycle of deferrable keys whose cascade comes through a third table | stops: `2 updates ..., which foreign key "b_c_code_fkey" (ON UPDATE CASCADE) can make, and the plan has 1` | commits |
| issue 241, items 1 to 4 | stop | stop, with the same errors |
| issue 220, the five cases of ADR-0088 | stop | stop, with the same errors |

Each error is one line of the error of the counts of ADR-0084, after `table <name>: the database counted`, where `...` stands for `in the transaction of the apply`.

This refines ADR-0088:

- "A row to update gives the number of the keys whose action writes it, less 1, plus 1 where the update of the apply wrote it, its pick holding the row, and never less than 0." A row to update also gives 1 more by the rule above.
- "Bad, because a key whose referenced row another action changes, in a statement of its own, still writes a row that the allowance does not count, and stops an apply that did what its plan shows." Such a key now counts for the row, by the note, unless the row has another group that the order gives nothing and that an action wrote early too, as the consequences say. That holds also for the cycle of deferrable keys whose cascade comes through a third table, which ADR-0088 names in the same consequence.

### Consequences

- Good, because the case of issue 221 and the cycle whose cascade comes through a third table, of issue 241, commit: the apply does what its plan shows.
- Good, because every apply that stops for a write beyond the plan still stops, but in the limits below: the note adds 1 for a row at most, and a write of a trigger that makes it hold takes it.
- Good, because the check makes no round trip more and creates no temporary table more: the note is an `UPDATE` of the record, in the batch of the update, and the record holds two columns more for each key with columns of its own.
- Bad, because issue 241, items 1 to 4, still stop an apply that does what its plan shows. Items 1 and 3 are beyond the note: a row to delete gives no room unless the deletion of the apply deleted it, and the three keys hold no column of their own. In items 2 and 4, two actions write the columns of their own of two keys of one group, which the order counts once. One write of a trigger that changes both columns before the actions leaves the same row, and the actions then find no row. Counted twice, that write would leave room for a write of another row, which the check stops now.
- Bad, because a row where two groups that the order gives nothing each had an action write it before the update of its table gets 1, not 2, so such an apply still stops, until the settings name the table.
- Bad, because, where the order of the updates gives a key nothing, a trigger or a rule that changes a column of its own of the key in a reached row before the update of the apply counts as the action of the key, which then finds no row: a cycle whose referencing table the apply updates first, or a key of a table to itself. The apply commits that write of the trigger where it stopped before. The room is 1 for the row, and that write takes it, so no other row changes by that room.
- Bad, because a trigger `BEFORE UPDATE` of the referencing table that, with the update of the action of a key that the order counts, writes a column of its own of a second key, of another group that the order gives nothing, as a key of the table to itself, leaves 1 update of an action where the allowance counts 2: the action of the second key finds no row after the update of the table. A write beyond the plan within that room commits. It stopped before. This extends the limit of ADR-0088 for such a trigger, issue 240, item 1, to a second key that the order does not count.
- Bad, because ADR-0088 has a limit that it did not name, which stays: a trigger that changes, in one write of a reached row, the columns of several keys that count, as two keys that share no column, leaves each action no row, so the row gives room up to the number of those keys less 1, in which a write beyond the plan commits.
- Bad, because the update of each declared table that has a record runs one statement more, and the record holds the values of the columns of their own of its keys.

### Confirmation

Tests hold the rules, and `make check-all` runs them against PostgreSQL 15 to 18:

- `TestApplyCountsTheActionsOnUpdate` in `internal/postgres` holds the case of issue 221 and the cycle of issue 241, item 5, which commit. It holds issue 241, items 1 to 4, which stop with the errors of ADR-0088, and two keys of a table to itself whose referenced rows other actions change, which stop. It holds the stops that the note must not lift, each beside a write of another row beyond the plan: one write of a trigger that changes the columns of two keys of a table to itself, one that changes the columns of their own of two keys that share a column, a trigger `BEFORE UPDATE` of the referencing table that writes the column of the second key of two that share a column, and two keys of a table to itself whose columns a key that reaches no row writes. It holds the limits that commit: a key of a table to itself whose column a trigger changes before the update, which stops beside a write of another row, a key that the order counts whose update a trigger before it joins with the column of a key of the table to itself, and two keys of separate groups whose columns one write of a trigger changes before the actions. The cases of ADR-0088 hold as before.
- `TestApplyCountsTheReportedCasesCommand` in `cmd/kortopi` holds the output, the exit status 0, and the rows of the command for the case of issue 221.

## Pros and Cons of the Options

### Leave the stops, with `allow_unplanned_changes` as the way out

- Good, because nothing changes, and no room is added.
- Bad, because the cases of issue 221 and issue 241, item 5, stop an apply that does what its plan shows, and the way out lifts every upper bound of the table.

### Predict when a referenced row changes, one action deep

Before its first write, the apply finds the referenced rows whose referenced columns are the columns of another key whose action reaches them, and counts the key as if the table of that action were updated first.

- Good, because the record needs no note.
- Bad, because it goes one action deep, and a chain of actions needs the next level, to the end of the chain.
- Bad, because it predicts again whether an action finds a row, which ADR-0088 gave up: what `SET DEFAULT` writes, a column that rounds the value, and the order of the actions in a statement.
- Bad, because a trigger that writes the row before the action is not seen.

### Count every key whose columns of its own changed before the update of the apply

Each group gives the greater of what ADR-0088 gives and the number of its keys whose note holds.

- Good, because issue 241, items 2 and 4, commit too.
- Bad, because one write of a trigger that changes the columns of their own of n keys counts as n actions, and leaves room for n − 1 writes of other rows, which the check stops now. Two keys of a table to itself whose columns one write of a trigger changes, and two keys that share a column whose columns of their own one write of a trigger changes before the actions, commit a write of another row this way. The row of the second holds what the two actions of item 2 leave, so no reading of the values tells them apart.

### Count one action more for a row, for the groups that the order gives nothing

- Good, because the cases of issue 221 and issue 241, item 5, commit.
- Good, because one write of a trigger takes the 1 that it adds, so no write of another row gains room, but in the limit of a trigger `BEFORE UPDATE` of the referencing table.
- Bad, because issue 241, items 2 and 4, stay stops, and so does a row where two groups that the order gives nothing had actions write early.

### Replay the actions in their order

The apply copies the reached rows into temporary tables before its first write, and replays there, after each statement, the actions that the statement fires, in the order in which PostgreSQL fires them.

- Good, because it is exact for the order of the actions, also for issue 241, items 2 to 4.
- Bad, because it repeats the work of the server for each statement, and must follow the order in which PostgreSQL fires the triggers of the keys, which goes by their names.
- Bad, because it does not see a trigger either, so its limits of triggers stay.

## More Information

- This refines [ADR-0088](ADR-0088-count-the-allowance-of-the-actions-on-update-by-the-rows-that-the-writes-of-the-apply-wrote.md).
- [Row and Array Comparisons](https://www.postgresql.org/docs/current/functions-comparisons.html), for the operator `*<>` of records
- [CREATE TABLE](https://www.postgresql.org/docs/current/sql-createtable.html), for the actions `ON UPDATE` of a foreign key
- [Overview of Trigger Behavior](https://www.postgresql.org/docs/current/trigger-definition.html), for a trigger `BEFORE`
- The reference for users: [docs/reference/apply.md](../reference/apply.md#the-counts-of-the-transaction)
