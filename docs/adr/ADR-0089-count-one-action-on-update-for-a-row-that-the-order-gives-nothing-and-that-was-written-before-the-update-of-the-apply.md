---
status: accepted
date: 2026-12-24
---

# ADR-0089: Count one action `ON UPDATE` for a row that the order gives nothing and that was written before the update of the apply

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
- The check costs no round trip more than it does now, and stops no apply that commits now for a privilege that the role lacks.

## Considered Options

- Leave the stops, with `allow_unplanned_changes` as the way out
- Predict when a referenced row changes, one action deep
- Count every key whose columns of its own changed before the update of the apply
- Count one action more for a row, for the groups that the order gives nothing
- Note the values of the columns of the keys, and count one action for a row that the order gives nothing
- Note the versions of the rows, and count one action for a row that the order gives nothing
- Replay the actions in their order

## Decision Outcome

Chosen option: "Note the versions of the rows, and count one action for a row that the order gives nothing", because every update of a row makes a new version of it in the heap, so a row that the table holds in another version right before the update of the apply than at the first write was written since, and, where the order of the updates gives the row nothing, 1 for the row is all that the row gives the actions, so one write of the row that the counts show takes it, whatever made it. Issue 221 and issue 241, item 5, commit. Every apply that stops for a write beyond the plan that the counts show still stops, but in the limit of another writer that writes such a row before the update. A command that rewrites a table without an update that the counts show is a limit beside it. A role that may not read a table as a whole gets no note for it, so the case of issue 221 still stops for such a role.

The rules are as follows.

- The record of a declared table whose rows the plan updates (ADR-0088), and that the role may read as a whole, holds, for each recorded row, the `tableoid` and the `ctid` of the stored row at the first write of the apply, which name its version, and a note, false.
- A read of the system columns needs `SELECT` on the relation that the statement names, which a privilege on each column does not give. The statements of the apply name the declared table: a partition, with `ONLY`, or a partitioned parent, whose partitions the read reaches by the privilege of the parent. The read of the columns of the declared tables, which the apply makes now, learns it, in the same round trip, by `pg_catalog.has_table_privilege(c.oid, 'SELECT')` of that relation. A table that the role may not read so gets no version and no note, and its rows give what ADR-0088 decides.
- In the batch of the update of the table, after its pick and before its statement, one more statement sets the note of each recorded row to update that the table holds by its match key in another version than the record. The statement updates the temporary table of the record: it is no DDL command, creates no temporary table, fires no event trigger, and makes no round trip more. It reads the match key and the system columns of the table alone, so it reads no column that the declaration does not name, and needs no privilege on the type of a column of a key. The system columns need `SELECT` on the table, as above. For the example above, it reads:

  ```sql
  UPDATE pg_temp."kortopi_4" AS x SET "early" = true FROM ONLY "e"."r" AS s WHERE NOT x."deleted" AND x."k1" OPERATOR("pg_catalog".=) s."id" AND NOT (s.tableoid OPERATOR(pg_catalog.=) x."rel" AND s.ctid OPERATOR(pg_catalog.=) x."tid")
  ```

- In the heap, the access method of tables of PostgreSQL by default, every update of a row makes a new version of it in another place, and the version that it replaced keeps its place until the commit. So the table holds the row in another version where a write that stands wrote it since the first write: an action, a trigger, a rule, an event trigger, or a function with a side effect that a statement evaluates, as a default of a column that the insert of the apply or a `SET DEFAULT` evaluates. It holds another row at the key where a write deleted the row and inserted another with its key: outside a tree where an update can move a row to another partition, the bound of the deletions stops that, and inside, the pair counts as an update, which takes the 1 of the row. A command that rewrites the table can give the rows other versions without an update that the counts show, as below.
- Two writes leave a written row in its recorded version, and both only stop an apply. A write that a subtransaction rolled back, as in an `EXCEPTION` block of a trigger, is counted, but the row is back in its old version: it is no write that stands. A rewrite of the table in the same transaction drops the versions that no one sees and places the rows anew, so it can put a written row back at its recorded place. The note does not hold for such a row, which gives what ADR-0088 decides, so the apply stops where it stopped before.
- The reasoning holds for the heap. No other table access method was checked.
- The note sees what the statements before the update of the table did. It does not see a trigger `BEFORE` of the update itself, which runs in that statement.
- After the last write, a row to update to which every group of its keys gives 0 by ADR-0088 gives 1 where its note holds. A row to which a group gives 1 or more gains nothing. The rest stays: plus 1 where the update of the apply wrote the row, less 1, and never less than 0.
- A row to delete gives what ADR-0088 decides.

The rule holds for two reasons. First, where every group gives 0, the row gives the actions that 1 alone, so one write of the row before the update of the apply that the counts show takes it, whatever made the write, and no room is left for a write of another row. Second, without another writer, the 1 never exceeds the writes of the row. The table holds the row in another version only where something wrote it, or where the row left its key. Where an action moved the row to another key, the table holds at its key no row, which the note does not mark, or the declared row that the insert of the apply put there, which the update of the apply finds as declared, so that the row gives 1 less 1. The writes of other declared tables hold no row of this one, since a declaration never holds a partition and its parent both, and every deletion runs after every update. So a row in another version shows an action that wrote it, which ADR-0088 did not count.

| Case | Before | Now |
|---|---|---|
| issue 221, a key of a table to itself whose referenced row another action changes | stops: `3 updates ..., which foreign keys "r_code_fkey" (ON UPDATE CASCADE) and "r_parent_code_fkey" (ON UPDATE CASCADE) can make, and the plan allows from 1 to 2` | commits |
| issue 241, item 5, a cycle of deferrable keys whose cascade comes through a third table | stops: `2 updates ..., which foreign key "b_c_code_fkey" (ON UPDATE CASCADE) can make, and the plan has 1` | commits |
| issue 241, items 1 to 4 | stop | stop, with the same errors |
| issue 220, the five cases of ADR-0088 | stop | stop, with the same errors |

Each error is one line of the error of the counts of ADR-0084, after `table <name>: the database counted`, where `...` stands for `in the transaction of the apply`.

This refines ADR-0088:

- "A row to update gives the number of the keys whose action writes it, less 1, plus 1 where the update of the apply wrote it, its pick holding the row, and never less than 0." A row to update to which ADR-0088 gives nothing can give 1 by the rule above.
- "Bad, because a key whose referenced row another action changes, in a statement of its own, still writes a row that the allowance does not count, and stops an apply that did what its plan shows." Such a key now counts for the row where the order of the updates gives the row nothing. A row that the order counts another key for, and a row that two actions wrote early, still stop, as the consequences say. The same holds for the cycle of deferrable keys whose cascade comes through a third table, which ADR-0088 names in the same consequence.

### Consequences

- Good, because the case of issue 221 and the cycle whose cascade comes through a third table, of issue 241, commit: the apply does what its plan shows. So does a row that the action of a key that reaches no recorded row wrote before the update of its table: the note counts that write too.
- Good, because every apply that stops for a write beyond the plan that the counts show still stops, but in the limit of another writer below: the note gives 1 only to a row to which ADR-0088 gives nothing, so one write of that row takes it.
- Good, because the note reads the match key and the system columns alone: a role without `USAGE` on the type of a column of a key, and an event trigger that renames a column of a key or changes its type when the apply creates a temporary table, leave the apply as it was before.
- Bad, because a role that holds its privileges on the columns of a table alone, without `SELECT` on the table, gets no note for it: the case of issue 221 still stops for such a role, as it did before.
- Bad, because a write of a reached row that a subtransaction rolled back, and a rewrite of the table that puts a written row back at its place, leave the note false: such an apply stops, as it did before.
- Good, because the check makes no round trip more and creates no temporary table more: the note is an `UPDATE` of the record, in the batch of the update.
- Bad, because issue 241, items 1 to 4, still stop an apply that does what its plan shows. Item 1 is beyond the note: a row to delete gives no room unless the deletion of the apply deleted it. In items 2 to 4, the order counts the group of the keys once, so the row gets nothing from the note. One write of a trigger that changes the columns of both keys of item 2 before the actions leaves the same row, and the actions then find no row. Counted twice, that write would leave room for a write of another row, which the check stops now.
- Bad, because a row that the order counts a key for, and that the action of another key wrote before the update of its table too, gets nothing from the note, so such an apply stops. It stopped before.
- Bad, because a row that two actions wrote before the update of its table, of two groups or of two keys of one group that the order gives nothing, gets 1, not 2, so such an apply still stops, until the settings name the table.
- Bad, because, where the order of the updates gives a row nothing, another writer that writes the row before the update of the apply, in whatever column, counts as the action of a key that reaches the row, which then finds no row: a trigger, a rule, an event trigger, or a function with a side effect that a statement evaluates, as a default of a column. A cycle whose referencing table the apply updates first, and a key of a table to itself, are such cases. The apply commits that write where it stopped before. The row gives 1, and that write takes it, so no other row changes by that room, as far as the counts show.
- Bad, because a command that rewrites a table without an update that the counts show can give a reached row another version, as an event trigger that fires for a command of the apply and runs `ALTER TABLE ... ALTER COLUMN ... TYPE ... USING` does where the rewrite puts the row in another place. The row then gives 1, and a counted update of another row beyond the plan commits in it, where it stopped before. Other commands that rewrite or replace rows without an update that the counts show, as `CLUSTER`, or a `TRUNCATE` and an insertion of the rows, can do the same. The counts have this blind spot already: such a rewrite of the other row itself commits without the note.
- Bad, because ADR-0088 has a limit that it did not name, which stays: a trigger that changes, in one write of a reached row, the columns of several keys that count, as two keys that share no column, leaves each action no row, so the row gives room up to the number of those keys less 1, in which a write beyond the plan commits.
- Bad, because the update of each declared table that has a record and rows to update, and that the role may read as a whole, runs one statement more, and the record holds three columns more.

### Confirmation

Tests hold the rules, and `make check-all` runs them against PostgreSQL 15 to 18:

- `TestApplyCountsTheActionsOnUpdate` in `internal/postgres` holds the case of issue 221 and the cycle of issue 241, item 5, which commit. It holds issue 241, items 1 to 4, which stop with the errors of ADR-0088, and these stops:
  - two keys of a table to itself whose referenced rows other actions change
  - a key that the order counts, beside a key of the table to itself whose referenced row another action changes
  - one write of a trigger that changes the columns of two keys of a table to itself, beside a write of another row
  - one write of a trigger that changes the columns of two keys that share a column, beside a write of another row
  - one write of a trigger, and one of a volatile default that the insert of the apply evaluates, that change the columns of a key that the order counts and of a key of the table to itself, beside a write of another row
  - a trigger `BEFORE UPDATE` of the referencing table that writes the column of a second key, of one group with the first or a key of the table to itself, beside a write of another row
  - a key that holds the match key, whose cascade moves a row that the insert of the apply puts back at its key, beside a write of another row
  - a trigger that deletes a reached row and inserts it again, beside a write of another row, which the bound of the deletions stops
  - an event trigger that updates a reached row in a subtransaction that it rolls back
  - an event trigger that rewrites the table and puts a reached row back at its place, beside a write of another row

  It holds the commits of an event trigger that renames a column of a key, or changes its type, when the apply creates the pick of the update, and of two keys of a table to itself whose columns the action of a key that reaches no row writes, which stops beside a write of another row. It holds the limits that commit: a key of a table to itself, and a key of a cycle whose referencing table the apply updates first, whose row a trigger writes before the update, in a column of the key or in another column, each of which stops beside a write of another row; an event trigger that rewrites the table beside a write of another row; and two keys of separate groups whose columns one write of a trigger changes before the actions. The cases of ADR-0088 hold as before.
- `TestApplyCountsTheActionsOnUpdateForALimitedRole` in `internal/postgres` holds the commit of the rows of issue 221, without the column of the key of the table to itself, by a role without `USAGE` on the type of that column and by a role that holds its privileges on the columns of the table alone. It holds the stop of the case of issue 221 for the second role.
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

A column of a key that no other key of the table holds is a column of its own. Each group gives the greater of what ADR-0088 gives and the number of its keys whose columns of their own hold other values right before the update of the apply than at the first write.

- Good, because issue 241, items 2 and 4, commit too.
- Bad, because one write of a trigger that changes the columns of their own of n keys counts as n actions, and leaves room for n − 1 writes of other rows, which the check stops now. Two keys of a table to itself whose columns one write of a trigger changes, and two keys that share a column whose columns of their own one write of a trigger changes before the actions, commit a write of another row this way. The row of the second holds what the two actions of item 2 leave, so no reading of the values tells them apart.

### Count one action more for a row, for the groups that the order gives nothing

The row gives what ADR-0088 gives, plus 1 where a group that gives 0 holds a key that reaches the row and whose columns of their own changed so.

- Good, because the cases of issue 221 and issue 241, item 5, commit, and one write of a trigger that changes the columns of several keys of groups that give 0 takes the 1 itself.
- Bad, because one write can take the 1 of a key that the order counts and make another key give 1. A trigger `BEFORE UPDATE` of `app.a` that writes, in one update of a row of `app.b`, the column of a key to `app.a`, which the order counts and whose action then finds no row, and the column of the key of `app.b` to itself, gets 2 for that one write, and a write of another row commits in the rest. A volatile default of a column of `app.a` that the insert of the apply evaluates makes the same write without a trigger. The check stops both now.

### Note the values of the columns of the keys, and count one action for a row that the order gives nothing

The record holds the values of the columns of their own of the keys, and the note compares them with the table right before the update. A row to which every group gives 0 gives 1 where such a column of a key that reaches it changed.

- Good, because the cases of issue 221 and issue 241, item 5, commit.
- Bad, because the record copies the values into a temporary table, which needs `USAGE` on the type of each column, so a role without it stops where it committed.
- Bad, because the note reads columns that the declaration need not name, so an event trigger that renames such a column or changes its type when the apply creates a temporary table makes it fail.
- Bad, because it adds nothing to the bound: where the row gives 1 at most, one write of the row takes it, whichever column the write changed.

### Note the versions of the rows, and count one action for a row that the order gives nothing

- Good, because the cases of issue 221 and issue 241, item 5, commit.
- Good, because the 1 is all that the row gives, so one write of the row that the counts show takes it, whatever made it.
- Good, because the note reads the match key and the system columns alone.
- Bad, because the system columns need `SELECT` on the table, so a role that holds privileges on its columns alone gets no note.
- Bad, because issue 241, items 2 and 4, stay stops, and so do a row that the order counts a key for and that another action wrote early, and a row that two actions wrote early.
- Bad, because a command that rewrites a table without an update that the counts show can give a row another version.

### Replay the actions in their order

The apply copies the reached rows into temporary tables before its first write, and replays there, after each statement, the actions that the statement fires, in the order in which PostgreSQL fires them.

- Good, because it is exact for the order of the actions, also for issue 241, items 2 to 4.
- Bad, because it repeats the work of the server for each statement, and must follow the order in which PostgreSQL fires the triggers of the keys, which goes by their names.
- Bad, because it does not see a trigger either, so its limits of triggers stay.

## More Information

- This refines [ADR-0088](ADR-0088-count-the-allowance-of-the-actions-on-update-by-the-rows-that-the-writes-of-the-apply-wrote.md).
- [System Columns](https://www.postgresql.org/docs/current/ddl-system-columns.html), for `tableoid` and `ctid`
- [CREATE TABLE](https://www.postgresql.org/docs/current/sql-createtable.html), for the actions `ON UPDATE` of a foreign key
- [Overview of Trigger Behavior](https://www.postgresql.org/docs/current/trigger-definition.html), for a trigger `BEFORE`
- The reference for users: [docs/reference/apply.md](../reference/apply.md#the-counts-of-the-transaction)
