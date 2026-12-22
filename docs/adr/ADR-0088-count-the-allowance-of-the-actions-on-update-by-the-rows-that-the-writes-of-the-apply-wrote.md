---
status: accepted
date: 2026-12-22
---

# ADR-0088: Count the allowance of the actions ON UPDATE by the rows that the writes of the apply wrote

## Context and Problem Statement

ADR-0084 holds the updates that the database counted in each table, in the transaction of an apply, to an upper bound: the rows to update that the plan shows, the upper bound of the effect of the deletions, and an allowance for the actions `ON UPDATE CASCADE`, `SET NULL`, and `SET DEFAULT` of foreign keys.
The allowance is the room for an action that writes a row that the plan writes too: a row that the plan deletes, or a row that the update of the apply writes again after the action.
The apply predicts it before its first write.
It counts each row that an action reaches, by the values that the row holds before the apply, where the plan deletes the row, or where the plan updates it "and the action does not leave it as declared".

The prediction counts rows that are not written twice.
ADR-0084 accepts this: "Bad, because the bounds of the updates stay loose in four cases where an action `ON UPDATE` reaches a declared table, which the rules name: a default that the apply does not read, a row that two keys reach, a column of the key that rounds, and a row that another write changes before the action."
Issue 220 reports these cases as its items 1, 2, 4, 5, and 6, and the tests of this record reproduce each on PostgreSQL 15 to 18:

1. `SET DEFAULT` sets a reached row to its declared value. The apply does not read the default, so the row counts, and the update of the apply finds it as declared.
2. A trigger `BEFORE UPDATE` of the referenced table deletes a reached row that the plan deletes. The row counts, and the action does not find it.
3. The actions of two keys reach one row, and each writes one column. For each key, the apply finds the column of the other one differing from the declaration, so the row counts twice, and the update of the apply finds it as declared after both.
4. The cascade writes 2.04 into a column of `numeric(10,1)`, which stores 2.0, the declared value. The apply compares 2.04 with 2.0, so the row counts, and the update of the apply finds it as declared.
5. In a cycle of deferrable foreign keys, the apply updates the referencing table first, by its name, and gives the reached row its declared key. The action of the update of the referenced table, after it, finds no row that holds the old key, and the row counts.

In each case a write beyond the plan takes the room, and the apply commits it with exit status 0.
For the third case, with a trigger that updates once a row that the declaration does not hold:

```sql
CREATE SCHEMA app;
CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
CREATE TABLE app.b (id int PRIMARY KEY, first text REFERENCES app.a (code) ON UPDATE CASCADE,
  second text REFERENCES app.a (code) ON UPDATE CASCADE, note text);
INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
INSERT INTO app.b VALUES (1, 'x', 'x', 'n'), (99, 'z', 'z', 'n');
CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$
  BEGIN UPDATE app.b SET note = note || '+' WHERE id = 99; RETURN NULL; END $$;
CREATE TRIGGER b_touch AFTER UPDATE OF first ON app.b FOR EACH ROW
  WHEN (OLD.first IS DISTINCT FROM NEW.first) EXECUTE FUNCTION app.touch();
```

The declaration gives row 1 of `app.a` the code `y`, and row 1 of `app.b` the values `y`, `y`, and `n`.
The plan shows 1 update of each table.
The database counts 3 updates of `app.b`: one for each action, and one for row 99, which the plan does not show.
The allowance is 2, so the bound is 3, and the apply commits row 99 changed.

Item 3 of the issue, a tree with a foreign table as a partition, is not part of this record: such a tree has no key that can match rows (ADR-0085).

How does the apply count the allowance of the actions `ON UPDATE`, so that only an action that writes a row that the plan writes too has room?

## Decision Drivers

- An apply deletes and updates only the rows that its plan shows (ADR-0080), and the check of the counts holds that sentence (ADR-0084).
- An apply that does what its plan shows commits.
- The apply does not predict what the database does where it can observe it.
- kortopi creates temporary tables of the session and nothing else (ADR-0010).
- The check costs no round trip more than it does now.

## Considered Options

- Keep the prediction, and read the default
- Observe the writes of the apply
- Count a row to delete whatever deleted it

## Decision Outcome

Chosen option: "Observe the writes of the apply", because the picks of the writes already hold the rows that each statement of the apply wrote, so the apply can tell, after its last write, which rows that an action reached were written twice, whatever the action wrote into them, and the five cases of issue 220 stop.

The rules are as follows.

- The first write of the apply records the rows that the actions reach, in its round trip, after its pick and before its statement, so by the values that they hold before the first write. For each declared table, one temporary table of the session holds the stored rows that an action reaches and that the plan updates, in whatever column, or, in a table of mode `sync`, deletes. A row is reached as ADR-0084 decides: it references, by the operators of the key and by the collation by which the action finds its rows, a row of a declared table of the referenced relation whose referenced columns the plan changes. A row that the apply cannot tell reached is not recorded, as where the role may not read a column of the key. A key that is not enforced, or whose triggers are disabled, records none. A DDL command of kortopi creates each temporary table, and its error names the event triggers that can have fired for it (ADR-0082).
- Each recorded row holds its match key as the picks of the writes hold it, whether the plan deletes it, for each key and each declared table of the referenced relation whether the action reaches the row through a row of that table, and for each key whether the declaration keeps the columns of the key in the row: each column of the key that the declaration names holds its stored value there. For each key of a group of keys that share columns, as below, it holds whether the action changes in the row a column that another key of the group holds.
- Each update of the apply notes its place among the updates. Each update and each deletion keeps its pick, which holds the rows that its statement wrote, since every write must write the rows that its pick took.
- After its last write, in the round trip of the constraints that wait for the commit, the apply reads the allowance of each declared table from these tables.
- A row to update gives the number of the keys whose action writes it, less 1, plus 1 where the update of the apply wrote it, its pick holding the row, and never less than 0. Each action that finds the row writes it once. Where the update of the apply then finds the row as declared, one of those writes stands for the update that the plan shows; where it writes the row, all of them come on top.
- A key writes a row to update where the update of the declared table of the referenced row ran before the update of the table of the row: the action, which runs at the end of that statement, finds the row by the values that it held before the first write. Where the update of the referenced table ran after the update of the table of the row, or in the same statement, as for a key of a table to itself, the key writes the row only where the declaration keeps the columns of the key: the update of the table then leaves them as they are, and the action finds the row after it.
- Where two keys of the table share a column, the action of one can change it, and the action of the other, which finds the row by the value that the column held before, then finds no row. So the keys of a table make groups: two keys of a group share a column, or each shares one with a third key of the group. A group of two keys or more gives 1 for a row where a key of the group that writes the row changes there a column that another key of the group holds, and the number of its keys that write the row otherwise. The apply tells from the plan, and not from what the database writes, whether an action changes such a column. It takes `CASCADE` to change a column of the key where the plan changes the referenced column that pairs with it, in the row that the row references. `SET NULL` changes every column of the key. `SET DEFAULT` writes every column of the key, and the apply, which does not read the default, takes it to change each. So keys that share a column that no action changes each count, as two keys of a region and a code whose plan changes the codes and not the region. The groups count the keys that reach a row to delete in the same way. The apply builds this part of the read only for a table that has such a group.
- A row to delete gives the number of the keys that reach it, but only where the deletion of the apply deleted it: its pick holds the row, or the deletion deleted as many rows as the plan deletes from the table. The second holds a row whose match key the action changed, which the pick holds by its new key. Where another write deleted the row first, the second holds only where the deletion of the apply deleted another row in its place, which the plan does not show. The bound of the deletions stops that, unless an update can move a row of the tree to another partition: there that deletion beyond the plan, with an insertion beyond the plan, counts as one update (ADR-0084), and takes 1 of the room of the row. Where the row gives 1, as where one group reaches it, no further write fits in that room; where it gives more, as where several groups reach it, the rest is room in which a write beyond the plan commits. The check before the commit holds the tables to the declaration, and the row deleted in its place is one that a write inserted in the transaction, a limit that the consequences name, with the rest of the room. Every deletion runs after every update, so the actions have run by then.
- The rest of the bounds, and the words of the errors, stay as ADR-0084 decides. The line of a table whose deletions are below the plan names a key whose action reaches a row that the plan deletes, as before.

For the five cases of issue 220, a row gives this room, and the write beyond the plan stops the apply, which changes nothing:

| Case | Room | Error of the counts |
|---|---|---|
| `SET DEFAULT` to the declared value | 0 for each row | `4 updates ..., which foreign key "b_a_code_fkey" (ON UPDATE SET DEFAULT) can make, and the plan allows from 0 to 2` |
| a row to delete that a trigger deletes before the action | 0, the deletion of the apply did not delete it | `2 updates ..., which foreign key "price_currency_iso_fkey" (ON UPDATE CASCADE) can make, and the plan allows from 0 to 1` |
| a row that two keys reach | 1, for 2 keys | `3 updates ..., which foreign keys "b_first_fkey" (ON UPDATE CASCADE) and "b_second_fkey" (ON UPDATE CASCADE) can make, and the plan allows from 0 to 2` |
| a column of the key that rounds | 0 | `2 updates ..., which foreign key "b_a_v_fkey" (ON UPDATE CASCADE) can make, and the plan allows from 0 to 1` |
| a cycle whose referencing table the apply updates first | 0, the key does not write the row | `2 updates ..., which foreign key "a_b_code_fkey" (ON UPDATE CASCADE) can make, and the plan has 1` |

Each error is one line of the error of the counts of ADR-0084, after `table <name>: the database counted`, where `...` stands for `in the transaction of the apply`.

This refines ADR-0084:

- "Such a row counts when the plan deletes it with `--allow-delete`, or when the plan updates it and the action does not leave it as declared." A row counts by the rules above, by what the update and the deletion of the apply did to it, and not by whether the action leaves it as declared.
- "`CASCADE` leaves a row so when it writes the declared value into each column of the key that the declaration holds, and no other column that the declaration holds differs. `SET NULL` leaves it so when each column of the key that the declaration holds is NULL there, and no other column differs. `SET DEFAULT` writes a default that the apply does not read, so its rows count." The apply no longer predicts what an action writes: the pick of the update tells whether the row was left as declared.
- "For a key of a table to itself, a row that the plan updates counts only where the row that it references lies in another declared table, as in another declared partition: one statement of the apply writes both rows of one declared table, and the action, which runs after the statement, finds the referencing row changed already." The order of the updates decides, for every key, and a key of a table to itself writes a row where the declaration keeps the columns of the key in it.
- "The apply reads these rows before its first write, in a round trip that it makes already." It records them in the round trip of its first write, and reads the allowance after its last write, in the round trip of the constraints that wait for the commit.
- "and a row that it cannot tell left as declared counts." No such row is left.
- "The allowance counts a reached row also where the apply cannot tell that the action leaves it as declared, and such a row may need no second write ... An action or a trigger that changes a row that the plan does not show then stays within the bounds." These cases give no room now. Four others do, which the consequences name: two of a trigger `BEFORE UPDATE` of the referencing table, one of a trigger of the referenced table that changes a referenced column that the plan does not change, and one of a tree whose rows an update can move, where several groups reach a row to delete.
- "Bad, because the bounds of the updates stay loose in four cases where an action `ON UPDATE` reaches a declared table ..." In those four cases, the room of a reached row now goes to the writes of that row. Another write of the row can take it, as a trigger that writes the row before the action, which then finds no row. A write of another row cannot, except in the limits that the consequences name.
- Its confirmation says that `TestApplyCountsTheActionsOnUpdate` holds "the same trigger beside an action `SET DEFAULT`, which commits". That case stops now.

### Consequences

- Good, because the five cases of issue 220 stop before the commit, and change nothing: the room of a reached row goes to the writes of that row, those of the actions and of the apply, or another one, and a write of another row cannot take it, except in the limits below.
- Good, because the apply no longer predicts the values that an action writes, so the default of `SET DEFAULT`, the type, the scale, and the collation of a column of the key, and the order of the writes need no rule of their own.
- Good, because a row of a key of a table to itself whose columns of the key the declaration keeps now gives room for the action that writes it after the update of the apply, so such an apply, which did what its plan shows and stopped, commits.
- Good, because the check makes no round trip more: the records go in the round trip of the first write, and the read in the round trip of the constraints that wait for the commit.
- Bad, because it is a breaking change: an apply that commits today in these cases stops, until the settings name the table (ADR-0084) or the trigger changes.
- Bad, because a reached row to delete that the action updated, and that another write deleted before the deletion of the apply, as a trigger `AFTER UPDATE` of the referencing table, now gives no room, so such an apply stops also where nothing went beyond the plan. The way out is `allow_unplanned_changes`, or a trigger that does not delete the row.
- Bad, because a trigger `BEFORE UPDATE` of the referencing table can change what an action writes without a count, and the allowance does not see it. Where it writes the column of a second key with the first action, the second action finds no row, and a row of 2 keys has 1 update where the allowance counts 2, so the room is up to the number of the keys less 1. Where it returns NULL for the update of the action, and not for the update of the apply, the action writes nothing, and the room is 1. A write beyond the plan within that room commits.
- Bad, because a key whose referenced row another action changes, in a statement of its own, still writes a row that the allowance does not count, and stops an apply that did what its plan shows. ADR-0084 says so of a key of a table to itself. In a cycle of deferrable keys, it holds also for a key whose referenced table the cascade of a key from a third table changes: the cascade into the row runs in the update of that third table. Where the apply updates the referencing table before the referenced one, by their names, and writes the row again, the key counts only where the declaration keeps its columns, so such an apply, which committed before, now stops. The way out is `allow_unplanned_changes`, or two applies: the first holds the rest of the row as stored, and finds the row as the cascade wrote it, and the second changes the rest.
- Bad, because a group of keys counts once where the apply takes one of its keys to change a shared column, whatever the order of the actions, and some rows have more updates. Where the action of a key that leaves the shared columns as they are runs first, the action of the other still finds the row, and the row has an update of each. A `SET DEFAULT` whose default is the value that a shared column holds writes the column without changing it, and the other action finds the row too. In a group of three keys, where the middle one shares a column with each of the others, the first action can change the column that it shares with the middle key, which then finds no row, while the third key still finds it, and the row has 2 updates. Such an apply, which did what its plan shows, stops until the settings name the table. It committed before.
- Bad, because the apply tells from the plan whether a `CASCADE` changes a shared column, by what the plan changes in the referenced columns, and not from what the database writes. A trigger of the referenced table that changes a referenced column that the plan does not change, in a column that the declaration does not name, makes the action change a shared column all the same: the other key of the group finds no row, and the group counts its keys where 1 action writes the row. So the room is up to the number of the keys of the group less 1, and a write beyond the plan within it commits.
- Bad, because in a tree whose rows an update can move to another partition, a reached row to delete that another write deletes, beside a row that a write inserts there in the transaction, gives 1 of its room to the deletion of the apply of the inserted row: the counts take the pair for a move. The tables end as declared, but the apply commits a deletion of a row that the plan does not show. Where the row gives 1, as where one group reaches it, no other write fits in the room; where it gives more, as where two keys of separate groups reach it, a write beyond the plan commits in the rest.
- Bad, because the first write of an apply where an action reaches declared rows creates one more temporary table for each such declared table, which fires the event triggers on DDL commands, and holds a lock until the commit.
- Bad, because the error of an apply whose cascade gives a row that the plan deletes a declared match key, in mode `sync` with `--allow-delete`, now names the update of the action beyond the plan too: the deletion of the apply finds no row to delete, so the row gives no room. The apply stopped before, and still stops.

### Confirmation

Tests hold the rules, and `make check-all` runs them against PostgreSQL 15 to 18:

- `TestApplyCountsTheActionsOnUpdate` in `internal/postgres` holds the five cases of issue 220, each beside a trigger that writes beyond the plan, which stop with the errors above and leave the rows as they were. It holds the cases that commit: two declared tables that change together, rows that the action writes as declared, rows that `SET NULL` and `SET DEFAULT` write and the update of the apply writes again, a row that two keys reach, as declared and written again, a row to delete that the action updates first, partitioned tables and declared partitions on both sides of the key, a cycle of deferrable keys whose tables the apply changes as declared and one whose declaration leaves out the column of the key, a key of a table to itself whose column the declaration does not hold, two keys of one column, two keys that share a column that no action changes, a reached row that a trigger writes before the action, and a reached row to delete that a trigger deletes in a tree whose rows an update can move, beside a row that it inserts. It holds the stops of the groups beside a trigger that writes once: two keys of one column, two keys that share a column through a table that the plan changes too, for a row as declared, a row written again, and a row to delete, and two keys that share a column that no action changes. So do the reached row that a trigger writes first, and the reached row to delete in a tree whose rows an update can move, each beside one more write. It holds the new stop of a reached row to delete that a trigger deletes after the action updates it, and the limits that commit: the two of the triggers `BEFORE UPDATE` of the referencing table, two keys that share a column that a trigger of the referenced table changes, beside a write of another row, which stops without that change, and a reached row to delete of two keys of separate groups in a tree whose rows an update can move, beside a row that a trigger inserts and an update of another row. It holds the limits that stop: a key of a table to itself whose referenced row another action changes, two keys whose action that leaves the shared column as it is runs first, three keys of which one shares a column with each of the others, two keys that share a column whose `SET DEFAULT` writes the value that the column holds, and a cycle of deferrable keys whose cascade comes through a third table, which commits with the rest of the row as stored.
- `TestApplyChecksTheResult` holds a row to delete whose match key the cascade changes, which the deletion deletes by its new key, and which commits. `TestApplyGoesOnWhereAWriteFindsItsRowsWritten` holds the cascade that gives a row to delete a declared match key, which stops, and whose line names the update.
- `TestApplyCountsTheReportedCasesCommand` in `cmd/kortopi` holds the output and the exit status of the command for the row that two keys reach, beside the trigger above.

## Pros and Cons of the Options

### Keep the prediction, and read the default

The apply reads the default of each column of a key `ON UPDATE SET DEFAULT`, and predicts the other cases with more rules.

- Good, because no temporary table is added.
- Bad, because a default can be volatile, as `now()`, or take a value of a sequence, which a read would move, so the apply cannot read what the action will write.
- Bad, because every other case needs a rule of its own: the keys of a row compared together, the value of the action cast to the type of the column, and the order of the writes.
- Bad, because no read before the first write can see a row that a trigger deletes before the action, as in the second case.

### Observe the writes of the apply

- Good, because the picks already hold the rows that each statement wrote, so the apply tells a row written twice from one written once, whatever the action wrote.
- Good, because the five cases of issue 220 stop.
- Bad, because a reached row to delete that another write deleted gives no room, and an apply that did what its plan shows stops.
- Bad, because a trigger `BEFORE UPDATE` of the referencing table can still change what an action writes, without a count.
- Bad, because keys that share a column count once where the apply takes an action to change one, whatever the order of the actions and whatever a `SET DEFAULT` writes, and an action that comes through a third table runs where the order of the updates does not show it, so some applies that did what their plans show stop.
- Bad, because the apply takes from the plan what a cascade changes in a shared column, so a trigger of the referenced table that changes another referenced column can still make room.

### Count a row to delete whatever deleted it

The apply observes the updates, as in the chosen option, and counts each reached row to delete for each key that reaches it, whether the deletion of the apply deleted it or not.

- Good, because a reached row to delete that a trigger deletes after the action updates it gives room, as before, so no apply that did what its plan shows stops for it.
- Bad, because the second case of issue 220 stays: a row to delete that a trigger deletes before the action gives room that the action does not take, and a write beyond the plan commits in it.

## More Information

- [CREATE TABLE](https://www.postgresql.org/docs/current/sql-createtable.html), for the actions `ON UPDATE` of a foreign key
- [Overview of Trigger Behavior](https://www.postgresql.org/docs/current/trigger-definition.html), for a trigger `BEFORE` that returns NULL
- [The Cumulative Statistics System](https://www.postgresql.org/docs/current/monitoring-stats.html), for `pg_stat_xact_user_tables`
- The reference for users: [docs/reference/apply.md](../reference/apply.md#the-counts-of-the-transaction)
