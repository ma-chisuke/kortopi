---
status: accepted
date: 2026-12-24
---

# ADR-0089: Count one action `ON UPDATE` for a row that the order gives nothing, where a column of a key changed before the update of the apply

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
- Count one action for a row that the order gives nothing
- Replay the actions in their order

## Decision Outcome

Chosen option: "Count one action for a row that the order gives nothing", because, where the order of the updates gives a row nothing, a column of a key that reaches the row that holds another value right before the update of the apply shows that something wrote the row, and 1 for the row is then all that the row gives the actions, so that write takes it, whatever made it, and a write of another row gains no room. Issue 221 and issue 241, item 5, commit, and every apply that stops for a write beyond the plan still stops, but in the limit of a writer other than an action that writes such a row before the update, below.

The rules are as follows.

- A column of a key is a column of its own where no other key holds it among the keys whose actions `ON UPDATE` the updates of the plan can fire, directly or through other actions, and whose rows can be rows of the table: keys of the table, of a partitioned table above it, or of a partition below it, whether or not they reach a row that the apply can tell. A key whose referenced column only a trigger changes is not among them. A key whose referenced row only an action changes reaches no row that the apply records (ADR-0088), but its action writes its columns, so it makes them columns that are not of their own for the keys that share them. A key that shares no column has every column of its own. So the note below holds where the action of a key that reaches the row is the only action that writes those columns; the bound of the rule does not rest on that, since the 1 is all that the row gives.
- A table gets no note where a key whose rows can be rows of the table holds a column of its match key. The action of such a key can change the key by which the note finds a recorded row, and the insert of the apply can then put another row at the key that the row held, which the note would compare with the record. Such a table counts as ADR-0088 decides.
- The record of a declared table whose rows the plan updates and that gets a note (ADR-0088) holds, for each column of its own of each key, the value that it held before the first write of the apply, and, for each such key, a note, false.
- In the batch of the update of the table, after its pick and before its statement, one more statement notes, for each recorded row to update that the table still holds by its match key, and for each such key, whether one of its columns of its own holds another value than the record. The statement updates the temporary table of the record: it is no DDL command, creates no temporary table, fires no event trigger, and makes no round trip more. For the example above, it reads:

  ```sql
  UPDATE pg_temp."kortopi_4" AS x SET "n1" = ROW(s."code")::pg_catalog.record OPERATOR(pg_catalog.*<>) ROW(x."o1")::pg_catalog.record, "n2" = ROW(s."parent_code")::pg_catalog.record OPERATOR(pg_catalog.*<>) ROW(x."o2")::pg_catalog.record FROM ONLY "e"."r" AS s WHERE NOT x."deleted" AND x."k1" OPERATOR("pg_catalog".=) s."id"
  ```

- The note compares the images of the values, as the operator `*<>` of records does, and not by the equality of their types: the question is whether a write wrote another value, and a column of a key need not be declared. Both sides are cast to `pg_catalog.record`. Without the casts, PostgreSQL compares the two rows column by column, and looks for an operator `*<>` of the type of each column, which does not exist. In the images, NULL equals NULL, and a type modifier makes no difference.
- The note sees what the statements before the update of the table did: the actions, which run at the end of each statement, the triggers, the rules, the event triggers, and the functions with a side effect that a statement evaluates, as a default of a column that the insert of the apply or a `SET DEFAULT` evaluates. It does not see a trigger `BEFORE` of the update itself, which runs in that statement.
- After the last write, a row to update to which every group of its keys gives 0 by ADR-0088 gives 1 where a key that reaches the row has a note that holds. A row to which a group gives 1 or more gains nothing. The rest stays: plus 1 where the update of the apply wrote the row, less 1, and never less than 0.
- A row to delete gives what ADR-0088 decides.
- The note reads columns of keys that the declaration need not name. Where it fails on a column that does not exist, as where an event trigger that fires for the creation of a temporary table of the apply renamed or dropped such a column, its error says that a column of a foreign key of the table changed after the apply read it, as such an event trigger can do, and names the event triggers that can fire for the creation of a temporary table from a query (ADR-0082).

The rule holds for two reasons. First, where every group gives 0, the row gives the actions that 1 alone, so one write of the row before the update of the apply takes it, whatever made the write: an action that the order of the updates does not show, a trigger, a rule, an event trigger, or a function that a statement evaluates. No room is left for a write of another row. Second, without such another writer, the 1 never exceeds the writes of the row. The note finds the recorded row by its match key. No action changes that key, since no key holds a column of it, so the row stays at the key, and the insert of the table, which runs before its update, cannot put another row there. The writes of other declared tables hold no row of this one, since a declaration never holds a partition and its parent both, and every deletion runs after every update. So a column that holds another value right before the update shows an action that wrote the row, which ADR-0088 did not count.

| Case | Before | Now |
|---|---|---|
| issue 221, a key of a table to itself whose referenced row another action changes | stops: `3 updates ..., which foreign keys "r_code_fkey" (ON UPDATE CASCADE) and "r_parent_code_fkey" (ON UPDATE CASCADE) can make, and the plan allows from 1 to 2` | commits |
| issue 241, item 5, a cycle of deferrable keys whose cascade comes through a third table | stops: `2 updates ..., which foreign key "b_c_code_fkey" (ON UPDATE CASCADE) can make, and the plan has 1` | commits |
| issue 241, items 1 to 4 | stop | stop, with the same errors |
| issue 220, the five cases of ADR-0088 | stop | stop, with the same errors |

Each error is one line of the error of the counts of ADR-0084, after `table <name>: the database counted`, where `...` stands for `in the transaction of the apply`.

This refines ADR-0088:

- "A row to update gives the number of the keys whose action writes it, less 1, plus 1 where the update of the apply wrote it, its pick holding the row, and never less than 0." A row to update to which ADR-0088 gives nothing can give 1 by the rule above.
- "Bad, because a key whose referenced row another action changes, in a statement of its own, still writes a row that the allowance does not count, and stops an apply that did what its plan shows." Such a key now counts for the row where the order gives the row nothing, the key has a column of its own that its action changes, and no key holds a column of the match key of the table. A key all of whose columns another key holds, a key whose action changes only shared columns, a row that the order counts another key for, and a row that two actions wrote early still stop, as the consequences say. The same holds for the cycle of deferrable keys whose cascade comes through a third table, which ADR-0088 names in the same consequence.

### Consequences

- Good, because the case of issue 221 and the cycle whose cascade comes through a third table, of issue 241, commit: the apply does what its plan shows.
- Good, because every apply that stops for a write beyond the plan still stops, but in the limit of another writer below: the note gives 1 only to a row to which ADR-0088 gives nothing, so one write of that row takes it.
- Good, because the check makes no round trip more and creates no temporary table more: the note is an `UPDATE` of the record, in the batch of the update, and the record holds one column for each column of its own of a key, and the note of each such key.
- Bad, because issue 241, items 1 to 4, still stop an apply that does what its plan shows. Items 1 and 3 are beyond the note: a row to delete gives no room unless the deletion of the apply deleted it, and the three keys hold no column of their own. In items 2 and 4, the order counts the group of the two keys once, so the row gets nothing from the note. One write of a trigger that changes the columns of their own of both keys before the actions leaves the same row, and the actions then find no row. Counted twice, that write would leave room for a write of another row, which the check stops now.
- Bad, because a row that the order counts a key for, and that the action of another key wrote before the update of its table too, gets nothing from the note, so such an apply stops. It stopped before.
- Bad, because a row that two actions wrote before the update of its table, of two groups or of two keys of one group that the order gives nothing, gets 1, not 2, so such an apply still stops, until the settings name the table.
- Bad, because a key all of whose columns another key holds, a key whose action changes only shared columns, and a table whose match key a key holds get nothing from the note, so such applies still stop.
- Bad, because, where the order of the updates gives a row nothing, another writer that changes a column of its own of a key that reaches the row before the update of the apply counts as the action of the key, which then finds no row: a trigger, a rule, an event trigger, or a function that a statement evaluates, as a default of a column. A cycle whose referencing table the apply updates first, and a key of a table to itself, are such cases. The apply commits that write where it stopped before. The row gives 1, and that write takes it, so no other row changes by that room.
- Bad, because ADR-0088 has a limit that it did not name, which stays: a trigger that changes, in one write of a reached row, the columns of several keys that count, as two keys that share no column, leaves each action no row, so the row gives room up to the number of those keys less 1, in which a write beyond the plan commits.
- Bad, because the note reads columns of keys that the declaration need not name, so an event trigger that renames or drops such a column when the apply creates a temporary table makes the note fail, and stops an apply that committed before. The error says what changed, and names the event triggers.
- Bad, because the update of a declared table runs one statement more where a key that reaches its rows has a column of its own and no key holds a column of its match key.

### Confirmation

Tests hold the rules, and `make check-all` runs them against PostgreSQL 15 to 18:

- `TestApplyCountsTheActionsOnUpdate` in `internal/postgres` holds the case of issue 221 and the cycle of issue 241, item 5, which commit. It holds issue 241, items 1 to 4, which stop with the errors of ADR-0088, and these stops:
  - two keys of a table to itself whose referenced rows other actions change
  - a key that the order counts, beside a key of the table to itself whose referenced row another action changes
  - one write of a trigger that changes the columns of two keys of a table to itself, beside a write of another row
  - one write of a trigger that changes the columns of their own of two keys that share a column, beside a write of another row
  - one write of a trigger, and one of a volatile default that the insert of the apply evaluates, that change the columns of a key that the order counts and of a key of the table to itself, beside a write of another row
  - a trigger `BEFORE UPDATE` of the referencing table that writes the column of a second key, of one group with the first or a key of the table to itself, beside a write of another row
  - two keys of a table to itself whose columns a key that reaches no row writes, beside a write of another row
  - a key that holds the match key, whose cascade moves a row that the insert of the apply puts back at its key, beside a write of another row
  - an event trigger that renames a column of a key when the apply creates the pick of the update, with the error of the note

  It holds the limits that commit: a key of a table to itself, and a key of a cycle whose referencing table the apply updates first, whose column a trigger changes before the update, each of which stops beside a write of another row, and two keys of separate groups whose columns one write of a trigger changes before the actions. The cases of ADR-0088 hold as before.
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

The row gives what ADR-0088 gives, plus 1 where a group that gives 0 holds a key that reaches the row and whose note holds.

- Good, because the cases of issue 221 and issue 241, item 5, commit, and one write of a trigger that changes the columns of several keys of groups that give 0 takes the 1 itself.
- Bad, because one write can take the 1 of a key that the order counts and make the note of another key hold. A trigger `BEFORE UPDATE` of `app.a` that writes, in one update of a row of `app.b`, the column of a key to `app.a`, which the order counts and whose action then finds no row, and the column of the key of `app.b` to itself, gets 2 for that one write, and a write of another row commits in the rest. A volatile default of a column of `app.a` that the insert of the apply evaluates makes the same write without a trigger. The check stops both now.

### Count one action for a row that the order gives nothing

- Good, because the cases of issue 221 and issue 241, item 5, commit.
- Good, because the 1 is all that the row gives, so one write of the row takes it, whatever made it, and no write of another row gains room.
- Bad, because issue 241, items 2 and 4, stay stops, and so do a row that the order counts a key for and that another action wrote early, and a row that two actions wrote early.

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
