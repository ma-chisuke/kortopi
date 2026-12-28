---
status: accepted
date: 2026-12-28
---

# ADR-0090: Check the versions of the rows that the plan does not show where the allowance leaves room

## Context and Problem Statement

ADR-0084 holds the updates that the database counted in each tree of an apply to an upper bound.
ADR-0088 counts, within that bound, an allowance for the actions `ON UPDATE CASCADE`, `SET NULL`, and `SET DEFAULT` of foreign keys, by the rows that the writes of the apply wrote.
ADR-0089 adds 1 for a row that the order of the updates gives nothing and that was written before the update of the apply.
The allowance counts an action for a row where the action is expected to write it, and a write can take that away from the action: a trigger `BEFORE UPDATE` that writes the column of a second key with the first action, or that skips the update of the action, a trigger of the referenced table that changes a shared column that the plan does not change, or one write of a trigger that changes the columns of several keys before their actions.
The action then finds no row, the bound has room, and a write of another row within it commits.
ADR-0084, ADR-0088, and ADR-0089 accept these as consequences.
Issue 240 reports five of them as its items 1 to 5, and issue 243 two more: another writer that writes a row to update before the update of the apply (item 1), and an event trigger that rewrites the table, which gives a reached row another version without an update that the counts show (item 2).
In each, the apply commits with exit status 0, and a row that the plan does not show changed.

Item 1 of issue 240:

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
CREATE FUNCTION app.second() RETURNS trigger LANGUAGE plpgsql AS $$
  BEGIN NEW.second := NEW.first; RETURN NEW; END $$;
CREATE TRIGGER b_second BEFORE UPDATE OF first ON app.b FOR EACH ROW
  WHEN (OLD.first IS DISTINCT FROM NEW.first) EXECUTE FUNCTION app.second();
```

The declaration gives row 1 of `app.a` the code `y`, and row 1 of `app.b` the values `y`, `y`, and `n`.
The trigger `b_second` writes the new code into `second` with the action of the first key, so the action of the second key finds no row.
Row 1 has 1 update where the allowance counts 2, and the update of row 99 by `b_touch` fits in the rest: the database counts 2 updates of `app.b`, and the plan allows from 0 to 2.

How can the apply stop a write of a row that the plan does not show within the room of the allowance, without stopping an apply that does what its plan shows?

## Decision Drivers

- An apply deletes and updates only the rows that its plan shows (ADR-0080), and the check of the counts holds that sentence (ADR-0084).
- An apply that does what its plan shows commits.
- The bounds of ADR-0084, ADR-0088, and ADR-0089 stay as they are, so that every apply that they stop still stops.
- kortopi creates temporary tables of the session and nothing else (ADR-0010).
- The check costs no round trip more, and stops no apply for a privilege that the role lacks.

## Considered Options

- Leave the limits as known limits
- Tighten the arithmetic of the allowance
- Save the versions of the rows that the plan does not show, and read them after the writes
- Tell a written row by `age(xmin)` alone
- Compare `xmin` with the transaction of the apply, without a save
- Save the match keys of all rows
- Check every tree, also where the bounds leave no room

## Decision Outcome

Chosen option: "Save the versions of the rows that the plan does not show, and read them after the writes", because in the heap a deletion, an update, and a move to another partition leave no version of the row at its place that the transaction sees, so the apply can tell, after its writes, every saved row that its transaction deleted or updated, whatever wrote it and whatever room the bounds had. Items 1 to 5 of issue 240 and item 2 of issue 243 stop. The bounds stay as they are. The new stops are a command that rewrites a relation of a checked tree after the first write, a command that changes its partitions after the first write, a write of a checked tree before the first write, and a partition that another session attaches to a checked tree after the first write of the apply.

The rules are as follows.

- A checked tree is a tree, by the partitioned table at its top or a table that is no partition, that holds a declared table with a record of the allowance (ADR-0088), and that `allow_unplanned_changes` does not name. The role must be able to read the top as a whole and by its name: `USAGE` on its schema, `SELECT` on it, and no row-level security in effect for it. Each declared table of the tree whose rows the plan writes must be readable as a whole too (ADR-0089), since the save tells those rows by their system columns. A tree that holds a foreign table, at any depth, is not checked: a read through the top reaches the foreign server, and a condition on `tableoid` does not keep it from reading there. Any other tree is held to its counts alone, as before.
- The save. At the first write of the apply, in its round trip, right after its pick and before the records of the allowance and its statement, one `CREATE TEMPORARY TABLE ... ON COMMIT DROP AS` for each checked tree saves the `tableoid`, the `ctid`, and the `xmin` of every row of the tree, read through the top, but the rows that the plan shows as written: in each declared table of the tree, the rows that its update writes, and, in an apply that deletes, the rows that its deletion deletes and the rows of the tree that the effect of the deletions deletes or changes (ADR-0039). Insertions are no part of the plan to leave out, since they add rows. The same statement stores a row for each relation of the tree, with its file node, `pg_relation_filenode`, and the updates and the deletions that the database counted in it for the transaction up to the save, less the counts at the beginning of the transaction, which it takes by the relation, whatever tree the relation was in then. It reads the relations of the tree from `pg_inherits`, from the top down, in the transaction, which sees the snapshot of the apply and what its own transaction changed since, and leaves out a partition pending detach, as a query of the tree does. Beside them, it stores, with their file nodes and counts too, the relations that the newest catalogs hold in the tree, and marks each relation by whether the transaction sees it: the scan through the top finds the partitions as the newest catalogs hold them, so it also reads the rows of a partition that another session attached or created after the snapshot. A statement of its own right before the save keeps those relations for a partitioned tree, one more `CREATE TEMPORARY TABLE ... ON COMMIT DROP AS`, by `pg_partition_tree` of the top: PostgreSQL fixes the partitions of a scan when it plans the statement, and another session can attach a partition before the statement reads `pg_partition_tree`, so a list of the save itself could hold a partition whose rows the scan did not read. That statement takes `ACCESS SHARE` on each partition that it lists, so the scan reads each of them, and a partition that another session adds between the two statements is in neither list. The save comes before the records, so that an event trigger that fires for the statement of a record runs after it, and its writes are writes of saved rows. For item 1 of issue 240, it reads, with the comparison of the columns cut:

  ```sql
  CREATE TEMPORARY TABLE pg_temp."kortopi_5" ON COMMIT DROP AS
  SELECT t.tableoid AS rel, t.ctid AS tid, t.xmin AS xm, NULL::pg_catalog.oid AS node, NULL::pg_catalog.int8 AS upd, NULL::pg_catalog.int8 AS del, NULL::pg_catalog.bool AS seen
  FROM ONLY "app"."b" AS t
  WHERE NOT EXISTS (SELECT FROM (SELECT s.tableoid, s.ctid FROM ONLY "app"."b" AS s LEFT JOIN pg_temp."kortopi_2" AS d ON d."id" OPERATOR("pg_catalog".=) s."id"
    WHERE (d.ctid IS NOT NULL AND (/* a compared column differs */))) AS o(rel, tid)
    WHERE o.rel OPERATOR(pg_catalog.=) t.tableoid AND o.tid OPERATOR(pg_catalog.=) t.ctid)
  UNION ALL
  SELECT r.rel, NULL, NULL, pg_catalog.pg_relation_filenode(r.rel), pg_catalog.pg_stat_get_xact_tuples_updated(r.rel), pg_catalog.pg_stat_get_xact_tuples_deleted(r.rel), r.seen
  FROM (SELECT n.rel, true FROM (SELECT 16397::pg_catalog.oid AS rel) AS n(rel)) AS r(rel, seen)
  ```

- The read. After the last write, in the round trip that reads the counts and the allowance, one query for each checked tree counts the saved rows that the tree no longer holds at their `tableoid` and `ctid` with their `xmin`, by a left join on `tableoid` and `ctid` with `xmin` compared as a filter, in a relation that kept its file node; the relations of saved rows whose file node changed, every saved row of which counts as written; the relations that the transaction sees in the tree and the save does not hold as ones that it saw, or that the save holds as such and the transaction no longer sees there, read from `pg_inherits` as the save reads them; the relations that the newest catalogs hold in the tree and neither list of the save holds, by `pg_partition_tree` of the top, which looks the partitions up as PostgreSQL does for a statement, not in the snapshot; whether the name of the top, by `to_regclass`, still finds the top; and the counts stored before the save.
- In the heap, the access method of tables of PostgreSQL by default, an update makes a new version of the row in another place, and a deletion leaves none. The version that a write of the transaction replaced is not visible to the transaction, and keeps its place until the commit, so no other version takes it. A move to another partition is a deletion and an insertion. So a saved row that the transaction deleted, updated, or moved leaves no version at its saved place that the read sees. A lock of the row, as `FOR UPDATE` or the `FOR KEY SHARE` of a foreign key, keeps the version, and so does a write that a subtransaction rolled back. A write of another session that commits while the apply runs is not visible to the snapshot of `REPEATABLE READ`, so the read does not take it for a write of the transaction.
- Why the version is not trusted without the file node: `CLUSTER` keeps the `xmin` of each row, and on a table in the order of its index it puts each row back at the place that it had. A command that rewrites a relation places the versions anew, also the versions that only the transaction saw, so another version of the same `xmin` can stand at a saved place: a row that the transaction itself inserted before the save, and updated after it, has the `xmin` of the transaction in both versions. A relation whose file node changed therefore counts every saved row of it as written: `ALTER TABLE` with a rewrite, `CLUSTER`, and `ALTER TABLE ... SET TABLESPACE` change it, whether they change a value or not. A `TRUNCATE` changes it too, unless the transaction gave the relation a new file node before, as an earlier `TRUNCATE` does: it then empties the relation in place and keeps its file node, and an insertion after it can put a row with the `xmin` of the transaction at a saved place, which the read takes for the saved row, a limit that the consequences name. An `ALTER TABLE` that needs no rewrite, as a change from `text` to `varchar` without a length, keeps the file node and every version.
- Why the relations are compared: the read joins the tree with the saved rows alone. A partition that the transaction attaches after the save brings rows that no save holds, and a write of them within the room would commit, and one that it detaches or drops takes its saved rows away, which the read would count as written or rewritten. So a relation more or less in the tree stops the apply, with a line that says what happened. Both reads of `pg_inherits` see the snapshot and the changes of the transaction alone, so a difference between them is a change of the transaction itself.
- Why the newest catalogs are compared too: another session can attach a partition to the tree while the apply runs, as `ATTACH PARTITION` takes no more than `SHARE UPDATE EXCLUSIVE` on the partitioned table, which the `ACCESS SHARE` of the save does not hold off, where the tree has no default partition. The transaction does not see that partition in `pg_inherits`, while its statements can find it. A partition that another session attaches or creates before the save is in the list of the newest catalogs that the save stores, and the save holds its rows, so it is checked as the rest of the tree. One that another session commits after the save is in neither list, and the save holds no row of it, so a write of the transaction to a row of it would pass within the room: such a partition stops the apply with a line that names the other session, and the advice to run the apply again, as the errors of ADR-0082 give for a change of another session, since the next apply saves its rows. The line says that the other session attached the partition, as a `CREATE TABLE ... PARTITION OF` of another session waits after the save, below.
- From the save on, every other change of the partitions of another session waits for the commit: a `CREATE TABLE ... PARTITION OF`, a `DETACH PARTITION` without `CONCURRENTLY`, a `DROP TABLE`, and an `ATTACH PARTITION` where the tree has a default partition need a lock that the `ACCESS SHARE` of the save holds off, and the second transaction of a `DETACH PARTITION ... CONCURRENTLY` waits for the snapshot of the apply. Before the save, the apply holds no lock on the top of a tree that it does not declare, or on the partitions that the declaration does not name, so another session can change them then: a partition that it detaches or drops leaves the tree before the save, and a write of the transaction to that relation is held by its own counts, while a partition that it creates or attaches is saved, as above.
- The window before the save. An update or a deletion of the transaction before the save changes the rows that the save sees, which no version tells: an event trigger that fires for a temporary table that the apply creates before its first write can make one. The counts that the save stores show it. They are read inside the statement of the save, so they also hold what an event trigger at `ddl_command_start` of that statement wrote before its scan; what runs after the scan changes saved rows, which the read finds. A count holds a write that a subtransaction rolled back too, so such a write stops the apply as well. A row that the transaction inserted before the save is saved, and passes while nothing writes it again. A `TRUNCATE` is no deletion that the database counts, so one before the save is not seen either: the save takes the rows that it and an insertion after it leave, as the counts of ADR-0084 do not see it.
- The stop. A tree that breaks its bounds keeps its line of the bounds, as before. A checked tree within its bounds whose read finds a write before the save, a change of the partitions, a rewrite, a written row, or a partition that another session attached gets a line of its own, in that order of precedence, in the one error of the counts. A cause of the transaction comes first, since it comes back in the next apply, and a partition of another session does not:

  ```text
  kortopi: table app.b: the database counted 1 update in the transaction of the apply before its first write, which an event trigger that fires for a temporary table of the apply can make, also in a block that it rolls back, so the apply cannot tell which rows were written
  kortopi: table app.b: the transaction of the apply attached, detached, created, or dropped a partition in the tree of the table after its first write, so the apply cannot tell whether it changed rows that the plan does not show
  kortopi: table e.r: the transaction of the apply rewrote the table after its first write, as CLUSTER, TRUNCATE, ALTER TABLE ... SET TABLESPACE, and an ALTER TABLE that changes the type of a column can, so the apply cannot tell whether it changed rows that the plan does not show
  kortopi: table app.b: the transaction of the apply deleted or updated 1 row that the plan does not show, within the updates that foreign keys "b_first_fkey" (ON UPDATE CASCADE) and "b_second_fkey" (ON UPDATE CASCADE) can make: the database counted 2 updates, and the plan allows from 0 to 2
  kortopi: table app.b: another session attached a partition to the tree of the table after the first write of the apply, and the apply did not save the rows of that partition, so it cannot tell whether its transaction changed them
  ```

  The line of a rewrite of a partitioned tree says `the table, or a partition of it,`. The last line of the error names the causes, adds the action `ON UPDATE` of a foreign key where a line of written rows names keys, and advises naming the table in `allow_unplanned_changes`, which leaves its tree out of the check. The first three lines cannot tell whether a row changed, so the last line does not say for them that the database deleted or updated rows beyond the plan: it says that the transaction of the apply changed the table in a way that keeps the apply from telling whether it deleted or updated rows that the plan does not show, after what the other lines hold, if any (ADR-0083). It says `another table` for one, and `other tables` for more. A line of a rewrite or of a change of the partitions adds the step of running the command before or after the apply, rather than in its transaction. Where every line is one of a partition of another session, the last line says that another session attached a partition to the table after the first write of the apply, and advises running the apply again, and making schema changes before an apply, not while it runs; beside lines of other kinds, it adds that after what they hold, and gives their steps.
- The read finds the top by its name. Where the transaction renames it, moves it to another schema, or drops it after the save, or it or another session renames its schema, the read fails, and its error says that and advises finding what does it, as the errors of ADR-0082 do. The error of PostgreSQL tells which name it did not find in its message alone, whose words follow `lc_messages`, so the advice names the top where the apply checks one tree, and every top, as one of the tables, otherwise. Where another table then took the name, the read would read that table: the read compares what the name finds with the top that the save read, and a difference stops the apply with the same advice. The save holds `ACCESS SHARE` on the top until the commit, so no other session can rename, move, or drop it then; another session can attach a partition to it, which stops the apply, as above.
- Any other error of the save or of the read that has no advice of its own, as where the transaction puts a view under the name of the top, which has no `tableoid`, or where another session attaches a foreign table to the tree, whose server the statement then reaches, says that the statement reads the tree of the table through the table, by its name, for the check of the rows that the plan does not show, and that the transaction of the apply or another session can have changed the table or its partitions since the apply began. It advises running the apply again, which reads the tree as it is then and leaves out a tree that holds a foreign table, or naming the table in `allow_unplanned_changes`, which leaves its tree out of the check. A missing privilege, a serialization failure, and a deadlock keep their advice, and so do a lock timeout and a cancel.

| Case | Before | Now |
|---|---|---|
| issue 240, item 1, a trigger that writes the column of the second key with the first action | commits | stops: `deleted or updated 1 row ..., within the updates that foreign keys "b_first_fkey" (ON UPDATE CASCADE) and "b_second_fkey" (ON UPDATE CASCADE) can make: the database counted 2 updates, and the plan allows from 0 to 2` |
| issue 240, item 2, a trigger that skips the update of the action | commits | stops: `deleted or updated 1 row ..., within the updates that foreign key "b_a_code_fkey" (ON UPDATE CASCADE) can make: the database counted 2 updates, and the plan allows from 1 to 2` |
| issue 240, item 3, two keys that share a column that a trigger of the referenced table changes | commits | stops: `deleted or updated 1 row ..., within the updates that foreign keys "b_ab" (ON UPDATE CASCADE) and "b_at" (ON UPDATE CASCADE) can make: the database counted 3 updates, and the plan allows from 1 to 3` |
| issue 240, item 4, a reached row to delete of two keys, beside a row that a trigger inserts and a row that it updates | commits | stops: `deleted or updated 1 row ..., within the updates that foreign keys "b_a_code_fkey" (ON UPDATE CASCADE) and "b_c_code_fkey" (ON UPDATE CASCADE) can make: the database counted 3 updates or moves to another partition, and the plan allows from 1 to 3` |
| issue 240, item 5, one write of a trigger that changes the columns of two keys of separate groups | commits | stops: `deleted or updated 1 row ..., within the updates that foreign keys "b_one" (ON UPDATE CASCADE) and "b_two" (ON UPDATE CASCADE) can make: the database counted 3 updates, and the plan allows from 1 to 3` |
| issue 243, item 1, another writer of a row to update, in a column that the declaration does not name | commits | commits |
| issue 243, item 2, an event trigger that rewrites the table, beside an update of another row | commits | stops: `rewrote the table after its first write, ...` |

Each error is one line of the error of the counts, after `table <name>: the transaction of the apply`. In the lines of written rows, `...` stands for `that the plan does not show`, and in the line of the rewrite, for the rest of the line above.

Item 1 of issue 243 stays a commit. The row that the trigger writes is row 1 of `app.b`, which the plan updates, so the save leaves it out, and the write changes the column `v`, which the declaration does not name and the check before the commit does not read. ADR-0080 holds the rows that an apply deletes and updates to those that its plan shows, and row 1 is one. A check of the columns of such a row would need the values of every column of every row that the plan updates, which is the option of the match keys below, and more.

This refines ADR-0084, ADR-0088, and ADR-0089, and rewrites none of them:

- ADR-0084: "Bad, because the bounds of the updates stay loose in four cases where an action `ON UPDATE` reaches a declared table, which the rules name [...]. A row that the plan does not show can change within them." The bounds stay loose, but in a checked tree a row that the plan does not show cannot change within them, except a row that the transaction inserted, and a row that a `TRUNCATE` of the transaction takes away and an insertion puts back, as the consequences name.
- ADR-0088: the consequences of a trigger `BEFORE UPDATE` of the referencing table, of a trigger of the referenced table that changes a shared column, and of a tree where an update can move a row, each of which lets "a write beyond the plan within that room" commit. In a checked tree, such a write of a row that the plan does not show stops.
- ADR-0089: the consequence of a command that rewrites a table, where "a counted update of another row beyond the plan commits in it", and the limit that it names of one write of a trigger that changes the columns of several keys. In a checked tree, both stop. Its consequence of another writer of a row to update stays: that row is one that the plan shows.

### Consequences

- Good, because items 1 to 5 of issue 240 and item 2 of issue 243 stop, and so does any write of a row that the plan does not show in a checked tree within its bounds, whatever made it: a trigger, a rule, an event trigger, or a function that a statement evaluates. A deletion of such a row stops too, also where the trigger inserts a row with its key again, and so does a write of a row of a partition that the declaration does not name, in the tree of a declared partition.
- Good, because the bounds of ADR-0084, ADR-0088, and ADR-0089 are unchanged, so every apply that they stopped still stops, with the same error.
- Good, because a row that a trigger inserts, and updates, within the room, a write that a block of a trigger rolls back after the save, and a row that the effect of the deletions writes as the plan shows commit, as before.
- Good, because a tree that the settings name commits as before: naming the table is the way out where the room is meant.
- Bad, because item 1 of issue 243 stays a commit: a write of a row that the plan updates, in a column that the declaration does not name, is no write of a saved row. So does a write of a row that the effect of the deletions changes, as `SET NULL` does, within the room, in any column, also in one that the declaration names, where the declaration does not hold the row: the save leaves the row out as one that the plan shows, and the check before the commit reads the declared rows alone.
- Bad, because the rows of a tree that the check leaves out stay within the limits of ADR-0088 and ADR-0089: a tree whose top the role may not read as a whole and by its name, as where the role holds its privileges on the columns alone, lacks `USAGE` on the schema of the top, or where row-level security is in effect for it, a tree with a declared table that the plan writes and that the role may not read as a whole, and a tree that holds a foreign table, whose rows in the foreign table no count holds either (ADR-0084).
- Bad, because a row that the transaction inserted after the save is not saved: in a tree where an update can move a row, the deletion of the apply of a row that a trigger inserted, in the place of a reached row to delete that the trigger deleted, still commits within the room (ADR-0088), and the tables end as declared.
- Bad, because a `TRUNCATE` is no deletion that the database counts. Before the save, a `TRUNCATE` and an insertion change the rows that the save takes, unseen. After the save, a `TRUNCATE` of a relation that the transaction gave a new file node before, as an earlier `TRUNCATE` does, empties it in place, so that an insertion can put a changed row back at a saved place with the same `xmin`, and the apply commits it within the room, as tests showed on PostgreSQL 15 to 18.
- Bad, because a command in the transaction that rewrites a relation of a checked tree after the save stops the apply, whether it changes a value or not: `ALTER TABLE` with a rewrite, `CLUSTER`, also of a table in the order of its index, and `ALTER TABLE ... SET TABLESPACE`. So does a `TRUNCATE`, and a command that attaches, detaches, creates, or drops a partition of the tree. An apply that does what its plan shows and committed before stops so, until the settings name the table, or the command runs before or after the apply. A rename, a move, or a drop of the top by the transaction after the save, and a rename of its schema, stop the apply with the error of the read, and so does another table that takes the name of the top.
- Bad, because a partition that another session attaches to a checked tree after the first write of the apply stops the apply, where it committed before: a write of the transaction to a row of that partition would otherwise pass within the room, since the save holds no row of it. The error advises running the apply again, which saves the rows of the partition. A partition that another session attaches or creates before the first write is saved and checked as the rest of the tree.
- Bad, because an update or a deletion in a checked tree before the first write stops the apply, as an event trigger that fires for a temporary table of the apply makes, also one that a block of the event trigger rolls back: the counts cannot tell it. Such a write took room before, or stopped the apply.
- Bad, because the first write runs one more `CREATE TABLE AS` for each checked tree, and one more again for a partitioned tree, each of which fires the event triggers on DDL commands, and the save scans the tree. The temporary table holds a row for each row of the tree that the plan does not show, and the read after the writes joins them with the tree. Against PostgreSQL 15 to 18 in containers, four at once on a laptop at a load of 3 to 4, the save of 150,000 of 200,000 rows took 101 to 120 ms in a table and 113 to 226 ms in a partitioned table, and the read took 54 to 70 ms and 65 to 228 ms. A second measurement, of an apply of a declared partition of 10 rows in a tree of 400,000 rows in 64 partitions, which an action `ON UPDATE` reaches, took 618 to 801 ms on PostgreSQL 15 and 18, against 162 and 251 ms without the check: 420 to 580 ms more. The cost grows with the rows of the tree, not with the rows of the plan.
- Bad, because the save takes `ACCESS SHARE` on every relation of the tree at the first write, also on the partitions that the declaration does not name, and holds it until the commit: the first write can wait there for a lock of another session in `ACCESS EXCLUSIVE` mode, within `--lock-timeout`. The other way around, a command of another session that needs `ACCESS EXCLUSIVE` on the top or on such a partition, as `CREATE TABLE ... PARTITION OF`, waits for the commit of the apply, also where the apply writes nothing in that relation, which it did not do before. Where one session waits so for the other while the other waits for it, as where that session holds a lock on a declared partition, PostgreSQL ends one of them: the apply then can end with the error of a deadlock, which advises running it again, as tests of the review showed, with a lock of the declared partition held in `SHARE` mode and an `ACCESS EXCLUSIVE` one asked for on the top.
- Good, because the check makes no round trip more and creates nothing but temporary tables of the session, and a tree that the role may not read as the check needs, with `USAGE` on the schema of the top, `SELECT` on the top, no row-level security in effect for it, and `SELECT` on each declared table of the tree whose rows the plan writes, is left out rather than refused, so no apply fails for a missing privilege.
- Bad, because the reasoning holds for the heap. No other table access method was checked.

### Confirmation

Tests hold the rules, and `make check-all` runs them against PostgreSQL 15 to 18:

- `TestApplyCountsTheActionsOnUpdate` in `internal/postgres` holds items 1 to 5 of issue 240 and item 2 of issue 243, which stop with the lines above, and item 1 of issue 243, which commits. It holds these stops:
  - a write of a row of a partition that the declaration does not name, in the room of a declared partition
  - a deletion of a declared row that the plan does not update, which a trigger inserts again, in the room of the pairs of a tree where an update can move a row
  - an event trigger that updates a row before the first write, at the end of an earlier temporary table, also in a block that it rolls back, and one at the start of the save itself
  - an event trigger that rewrites the table after the save, with and without a write of another row, also by a change of type that changes no value, `CLUSTER` of a table in the order of its index, a `TRUNCATE` with an insertion of the rows as they were, and `ALTER TABLE ... SET TABLESPACE` into a tablespace that the test creates in place, with an empty location, which `allow_in_place_tablespaces` allows
  - a change of the type of a column that rewrites the table, beside a row that the plan does not show
  - an event trigger that attaches a partition after the save and updates its row in the room, and one that detaches or drops a partition after the save
  - an event trigger that renames the top after the save, which the error of the read explains; one that creates another partitioned table under the name of the top, also one that then attaches the partitions of the top to that table; and one that puts a view under the name of the top, whose error of the read advises running the apply again
  - a write of a row that the plan does not show in one checked tree, beside a partition that an event trigger detaches in another, whose last line says `another table`

  It holds these commits: a trigger that inserts a row in the room, and one that inserts a row and updates it; an update of a row that the plan does not show that a block of a trigger rolls back; a tree that the settings name; a row that `ON DELETE SET NULL` writes in an apply with `--allow-delete`; a change of type that needs no rewrite; and a change of type that rewrites a table whose rows the plan all updates. Every other case commits or stops as before.
- `TestApplyCountsTheActionsOnUpdateForALimitedRole` in `internal/postgres` holds a case of item 2 of issue 240, which stops for a role with privileges on the tables and commits for a role that holds its privileges on the columns alone.
- `TestApplyChecksNoTreeThatItMayNotRead` in `internal/postgres` holds a write of a row of a partition that the declaration does not name, in the room of a declared partition, which stops for a role that may read the top, and commits for a role without `USAGE` on the schema of the top, one without `SELECT` on the top, one for which row-level security is in effect on the top, and in a tree with a foreign partition.
- `TestTheRelationsOfATreeInTheTransaction` in `internal/postgres` holds the premises of the comparison of the relations, in a transaction at `REPEATABLE READ`: the read of `pg_inherits` shows no partition that another session attached after the snapshot, at the top or deeper, while `pg_partition_tree` shows it; both show what the transaction itself attached, detached, created, and dropped; and both leave out a partition pending detach.
- `TestApplyChecksAPartitionThatAnotherSessionAdds` in `internal/postgres` runs an apply while another session adds a partition to its tree. An attach and a create before the save commit, also an attach in a tree with a default partition, and one whose row a trigger updates in the room stops with the line of the rows. An attach after the save, at the top or below a partition of a partition, stops the apply with the line of the other session, and the next apply commits.
- `TestBoundsErrorOfTheVersions` in `internal/postgres` holds the last line of the error for lines of several kinds, `TestVersionsGoneAdvice` the advice of a read that finds no top, for one tree and for two, and `TestVersionsAdvice` the advice of a save or a read that fails for another cause, also for a name that holds a dot.
- `TestApplyCountsTheReportedCasesCommand` in `cmd/kortopi` holds the output, the exit status 1, and the unchanged rows of the command for items 1 to 5 of issue 240 and item 2 of issue 243, as the issues give them.

## Pros and Cons of the Options

### Leave the limits as known limits

- Good, because nothing changes, and no apply stops that commits now.
- Bad, because a write of a row that the plan does not show commits, against ADR-0080, wherever an action leaves room.

### Tighten the arithmetic of the allowance

Count an action only where the database shows that it wrote the row, as by a trigger of the apply on each referencing table, or by subtracting the writes of triggers.

- Good, because no save is needed.
- Bad, because the counts do not tell who wrote a row, and a trigger of kortopi would be an object of its own in the database (ADR-0010).
- Bad, because a bound that leaves no room where a trigger takes a write away from an action also stops the applies where the action wrote the row as the plan shows, as the cases of issue 220 and issue 221 do, and each limit needs a rule of its own.

### Save the versions of the rows that the plan does not show, and read them after the writes

- Good, because it tells every row that the transaction deleted, updated, or moved, whatever wrote it, and leaves the bounds as they are.
- Good, because it reads system columns and functions of the server alone, and needs no privilege but `USAGE` on the schema of the top of the tree and `SELECT` on the top.
- Bad, because it costs a scan of each checked tree at the first write, and a join after the writes.
- Bad, because a rewrite of a relation, a change of the partitions, a write before the save, and a partition that another session attaches need checks of their own, which stop applies that do what their plans show.

### Tell a written row by `age(xmin)` alone

A row whose `xmin` is the transaction of the apply, which `age(xmin)` of 0 or less shows, was written by the transaction.

- Good, because it needs only the read after the writes.
- Bad, because freezing keeps the raw `xmin` of a row, and `age` is arithmetic of 32 bits: a frozen row whose `xmin` is more than 2^31 transactions old reads as written by the transaction, as the tests showed on PostgreSQL 15 to 18 (`age` of -2146435796).
- Bad, because a row that the transaction inserted before the first write has the `xmin` of the transaction too.

### Compare `xmin` with the transaction of the apply, without a save

The read after the writes compares the `xmin` of each row with `pg_current_xact_id()` and the subtransactions of the apply.

- Good, because no save is needed.
- Bad, because the subtransactions that the blocks of triggers open write with identifiers of their own, which `pg_current_xact_id()` does not give.
- Bad, because after the writes the rows that the plan writes cannot be told from the rest: the declared rows match the table then, and a row of another table of the tree has no declared row.
- Bad, because a row that the transaction inserted before the first write has the `xmin` of the transaction too.

### Save the match keys of all rows

The save holds the match key and the values of every column of every row of the tree, and the read compares them after the writes.

- Good, because it sees a change of a value also in a row that the plan updates, as item 1 of issue 243.
- Bad, because it copies every value into a temporary table, which needs `USAGE` on the type of each column and reads columns that the declaration does not name (ADR-0089), and its cost grows with the width of the rows.
- Bad, because a tree whose rows have no match key, as a partition that the declaration does not name, cannot be compared so.

### Check every tree, also where the bounds leave no room

- Good, because it would also see a write of a row that the plan does not show beside an update of the plan that no longer needed its write, which the counts take for each other.
- Bad, because every apply that writes would scan every tree that it writes, where the counts and the check before the commit already hold the trees without room.

## More Information

- This refines [ADR-0084](ADR-0084-check-the-counts-of-the-deletions-and-the-updates-in-every-apply-that-writes.md), [ADR-0088](ADR-0088-count-the-allowance-of-the-actions-on-update-by-the-rows-that-the-writes-of-the-apply-wrote.md), and [ADR-0089](ADR-0089-count-one-action-on-update-for-a-row-that-the-order-gives-nothing-and-that-was-written-before-the-update-of-the-apply.md).
- [System Columns](https://www.postgresql.org/docs/current/ddl-system-columns.html), for `tableoid`, `ctid`, and `xmin`
- [Database Object Management Functions](https://www.postgresql.org/docs/current/functions-admin.html#FUNCTIONS-ADMIN-DBOBJECT), for `pg_relation_filenode` and `pg_partition_tree`
- [Viewing Statistics](https://www.postgresql.org/docs/current/monitoring-stats.html), for the counts of the transaction
- [Preventing Transaction ID Wraparound Failures](https://www.postgresql.org/docs/current/routine-vacuuming.html#VACUUM-FOR-WRAPAROUND), for freezing
- The reference for users: [docs/reference/apply.md](../reference/apply.md#the-counts-of-the-transaction)
