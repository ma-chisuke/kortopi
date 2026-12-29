---
status: accepted
date: 2026-12-28
---

# ADR-0091: Save the rows of the declared tables alone, and find them by their place

## Context and Problem Statement

ADR-0090 checks the versions of the rows that the plan does not show in each tree whose bounds leave room.
At the first write, a save holds the `tableoid`, the `ctid`, and the `xmin` of every row of the tree, read through its top, with the file node of each relation of the tree.
After the writes, a read joins those rows with the tree, and finds the rows that the transaction deleted or updated.
Two costs of that check came back as issues.

Issue 250: the save, and the statement before it that lists the partitions by `pg_partition_tree`, take `ACCESS SHARE` on every relation of the tree, also on the partitions that the declaration does not name, and hold it until the commit.
In the tree below, the declaration names `app.b_one`, whose keys reach `app.a`, and not `app.b_two`.

```sql
CREATE SCHEMA app;
CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
CREATE TABLE app.b (id int, part text, first text, second text, note text, PRIMARY KEY (id, part)) PARTITION BY LIST (part);
CREATE TABLE app.b_one PARTITION OF app.b FOR VALUES IN ('one');
CREATE TABLE app.b_two PARTITION OF app.b FOR VALUES IN ('two');
ALTER TABLE app.b_one ADD FOREIGN KEY (first) REFERENCES app.a (code) ON UPDATE CASCADE,
  ADD FOREIGN KEY (second) REFERENCES app.a (code) ON UPDATE CASCADE;
INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
INSERT INTO app.b VALUES (1, 'one', 'x', 'x', 'n'), (99, 'two', 'z', 'z', 'n');
```

Where another session holds `app.b_two` in `ACCESS EXCLUSIVE` mode, the first write waits for it, and the apply ends on `--lock-timeout` (item 1).
Where that session then asks for `ACCESS EXCLUSIVE` on `app.b_one`, which the apply holds, PostgreSQL ends the apply with a deadlock (item 2).
Both applies committed before ADR-0090, since the apply neither reads nor writes `app.b_two`.

Issue 251: the read joins the saved rows with the tree, and that join needs memory that grows with the rows of the tree.
In a table that is no partition, with 15,000 rows that the declaration does not name, `work_mem` at `64kB`, and `temp_file_limit` at `0`, which lets no temporary file be written, the read fails on the limit (case 1).
So does the read of 100,000 rows at the default `work_mem` (case 2), and of 30,000 rows at `64kB` with the limit at `64kB` (case 3).
Each apply committed before ADR-0090.

Issue 247 reports trees that ADR-0090 leaves out of the check, where a write of a row that the plan does not show within the room still commits.
The items are the following.

1. A role with privileges on the columns of a table that is no partition.
2. A role without `USAGE` on the schema of the top of the tree.
3. A role for which row-level security is in effect on the top.
4. A tree with a foreign partition.
5. A role with privileges on the columns of a declared partition.

How can the check hold the rows that the plan does not show without locks and room on the server that grow with the parts of a tree that the declaration does not name?

## Decision Drivers

- An apply deletes and updates the rows that its plan shows alone (ADR-0080), and the check of the versions holds that where the allowance leaves room (ADR-0090). A write of a row that the plan does not show that ADR-0090 stops still stops.
- The check takes no lock that the apply does not take for its plan and its writes.
- The room that the check needs on the server grows with the declared tables, not with the rest of the tree.
- kortopi creates temporary tables of the session and nothing else (ADR-0010), and the check adds no round trip.
- An apply that does what its plan shows commits.

## Considered Options

- Save the rows of the declared tables alone, hold the rest of the tree to no update and no deletion, and find the saved rows by their place
- Lock the partitions that the declaration does not name with `NOWAIT`, and leave the tree unchecked where a lock is not granted
- Keep the join of the read, and advise a higher limit
- Leave the costs as consequences of ADR-0090

## Decision Outcome

Chosen option: "Save the rows of the declared tables alone, hold the rest of the tree to no update and no deletion, and find the saved rows by their place", because the plan shows no row outside the declared tables whose rows it writes but those that the effect of the deletions writes, so the counts of the database can hold the rest of a tree to no update and no deletion without a lock on it or a scan of it, and a lookup of each saved row by its `ctid` in a declared table that is no partitioned table needs no memory that grows with its rows.
Items 1 and 2 of issue 250 commit, and so do cases 1 to 3 of issue 251.
Items 2 and 3 of issue 247 are checked now.
The new stops are an update or a deletion that the counts show outside the scanned part of a checked tree, also one that a subtransaction rolled back, and a rewrite of a relation there, also of one that holds no row.
A tree that ADR-0090 left out and that is checked now gets every stop of ADR-0090 too.
The driver "A write of a row that the plan does not show that ADR-0090 stops still stops" holds for the writes that the database counts alone.
Outside the scanned part, the check sees a write by the counts alone, so a write that no count holds commits there, where ADR-0090 stopped it by the versions:

- a write of a statement that runs with `track_counts` off, as in a function with `SET track_counts = off`, which a superuser can make `SECURITY DEFINER` for any role;
- a write of a partition in the schema `information_schema`, which `pg_stat_xact_user_tables`, where kortopi reads the counts, leaves out.

The same write of a row of a root still stops, by its versions.

The rules are as follows. Each refines a rule of ADR-0090, which stays where this record says nothing.

- The roots. The roots of a checked tree are its declared tables that the role may read as a whole: `USAGE` on the schema, `SELECT` on the table, and no row-level security in effect for it (ADR-0089). A declared table of the tree whose rows the plan writes and that the role may not read so leaves the tree unchecked, as before. A declared table that the plan does not write and that the role may not read so is no root, and is held as the rest of the tree. A tree without a root is not checked. The declaration cannot name a table beside its parent or its partition, so the roots do not nest. The scanned part of the tree is its roots with the partitions below them. No root holds a foreign table, since a plan of a declared table that holds one stops before any write, so a foreign table of the tree lies outside the roots, where it does not keep the tree from being checked. The role needs no privilege on the top.
- The save reads the roots alone: `FROM ONLY` a root that is no partitioned table, and `FROM` a partitioned root, which reads its partitions. It leaves out the rows that the plan shows as written, as before. The statement before the save, which lists the partitions by `pg_partition_tree`, runs only for a tree with a partitioned root, and lists the partitions below each partitioned root. Neither statement takes a lock on a relation outside the roots. The plan read each root with its partitions already, so the one lock that they can add is on a partition that another session attached below a partitioned root after the plan read it.
- The relations of the whole tree stay in the save, read from `pg_inherits` from the top down, as the transaction sees them, each with its file node and a mark of whether it is in the scanned part. The file node of a relation of the scanned part is `pg_relation_filenode`, as before. That of a relation outside it is `relfilenode` of `pg_class` as the transaction sees it, which shows a rewrite of the transaction itself and not one that another session commits while the apply runs, as `VACUUM FULL`: the apply holds no lock on such a relation. Neither read takes a lock. The counts that the save stores before its scan are those of the scanned part.
- The read finds each saved row by its place. Where the scanned part is one relation that is no partitioned table, it looks the row up by `ctid` in that relation, `FROM ONLY` it, in a lateral subquery, and compares `xmin`: PostgreSQL plans it as a TID scan, which holds no row in memory. The read runs in the pinned settings, which hold `enable_tidscan` on now, whatever the database, the role, or the connection sets: with it off, the planner scans the table for each saved row, and the read of 20,000 saved rows took about 10 s on PostgreSQL 15 and 8 s on 18. The writes and the commit run with the value of the session, as for every pinned setting but `client_encoding` (ADR-0037), so the triggers and the deferred checks see the value of the application. A `SET LOCAL` in the batch of the read would have lasted into the deferred triggers of the commit, which gets back the pinned settings alone. The settings of the costs are not pinned, since they move every read of kortopi: a `random_page_cost` of the session or of the tablespace of the table at which a scan of the whole table costs less than a TID scan still makes the planner scan the table for each saved row. Where the scanned part has several relations, a partitioned root or several roots, it keeps the join of ADR-0090, whose room grows with the scanned part. The read finds each root by its name, as it found the top, and its error names the roots. For item 1 of issue 240, it reads, with the other columns cut:

  ```sql
  SELECT pg_catalog.count(*) FROM pg_temp."kortopi_5" AS x
  LEFT JOIN LATERAL (SELECT t.xmin OPERATOR(pg_catalog.=) x.xm AS kept FROM ONLY "app"."b" AS t
    WHERE t.ctid OPERATOR(pg_catalog.=) x.tid OFFSET 0) AS k ON true
  WHERE x.tid IS NOT NULL AND k.kept IS NOT TRUE AND NOT EXISTS (/* the file node of app.b changed */)
  ```

- The comparison of the relations of the tree, as the transaction sees them at the save and at the read, stays for the whole tree, so a partition that the transaction attaches, detaches, creates, or drops anywhere in the tree after the save stops the apply, as before. The line of another session, for a partition that it attached or created after the statement before the save, stays below a partitioned root alone, where the save can miss rows that the scan read.
- A relation outside the scanned part whose file node changed stops the apply as a rewrite, whether it held rows or not: the save holds no row of it, so the read cannot tell whether a row changed.
- The rest of the tree. For a checked tree within its bounds, every relation of the tree, by the counts of the transaction, that is not in the scanned part must show no update and no deletion since the beginning of the transaction. The plan shows no row there: the declared tables that it writes are roots, and an apply whose effect of the deletions can reach outside the roots checks the tree through its top, below. The counts follow the newest catalogs, so a partition that another session attached outside the roots after the snapshot has its counts in the tree too, and a write of it stops the apply. A relation that shows any gets a line of its own, after the line of written rows and before that of another session:

  ```text
  kortopi: table app.b: the database counted 1 update in partition app.b_two in the transaction of the apply, where the plan shows no row, within the updates that foreign keys "b_one_first_fkey" (ON UPDATE CASCADE) and "b_one_second_fkey" (ON UPDATE CASCADE) can make: the database counted 2 updates, and the plan allows from 0 to 2
  ```

  It names each relation with its updates and deletions, in the order of their names. Its last line is that of written rows: the database deleted or updated rows beyond the plan, with the action `ON UPDATE` of a foreign key among the causes where the line names keys, and the advice to name the table in `allow_unplanned_changes`.
- The effect of the deletions. An apply that deletes changes the rows that the effect of its deletions reaches (ADR-0039), which the plan shows, and the counts cannot tell those writes from others. Where a foreign key `ON DELETE` whose triggers fire, and that reaches rows or whose rows the plan could not tell, is one of a relation of the tree outside the roots, the tree has one root, its top, as under ADR-0090: it is checked where the role may read the top as a whole and by its name, and the tree holds no foreign table, and is left out otherwise. A key of a partitioned table above a root counts as one outside the roots, even where the rows that the plan counted all lie in a root: its action writes through the partitioned table, and the first write reads nothing before the save to tell the relations of those rows.
- Nothing else counts, outside the scanned part, an update or a deletion that the plan shows: the updates and the deletions of the plan write the roots, and an update cannot move a row out of a declared partition, whose constraint the new row must meet; the actions `ON UPDATE` write rows that the plan does not show, which the allowance counts; and the effect of the deletions is the case above.

| Case | Before | Now |
|---|---|---|
| issue 250, item 1, another session holds the partition `app.b_two`, which the declaration does not name, in `ACCESS EXCLUSIVE` mode, with `--lock-timeout 3s` | stops on the lock timeout | commits |
| issue 250, item 2, that session then asks for `ACCESS EXCLUSIVE` on the declared partition `app.b_one` | stops on a deadlock | commits |
| issue 251, case 1, a table of 15,000 rows that the plan does not show, `work_mem` at `64kB`, `temp_file_limit` at `0` | stops on `temp_file_limit` | commits |
| issue 251, case 2, 100,000 rows, the default `work_mem`, `temp_file_limit` at `0` | stops on `temp_file_limit` | commits |
| issue 251, case 3, 30,000 rows, `work_mem` at `64kB`, `temp_file_limit` at `64kB` | stops on `temp_file_limit` | commits |
| issue 247, item 1, a role with privileges on the columns of a table that is no partition | commits | commits |
| issue 247, item 2, a role without `USAGE` on the schema of the top | commits | stops: `counted 1 update in partition app.b_two ...` |
| issue 247, item 3, a role for which row-level security is in effect on the top | commits | stops: `counted 1 update in partition app.b_two ...` |
| issue 247, item 4, a tree with a foreign partition, whose row a trigger updates through the foreign table | commits | commits |
| issue 247, item 5, a role with privileges on the columns of a declared partition | commits | commits |
| the function of a trigger of `app.b_one`, `SECURITY DEFINER` of a superuser with `SET track_counts = off`, updates row 99 of `app.b_two` | stops: `deleted or updated 1 row that the plan does not show, ...` | commits |
| that function updates a row of `app.b_one` that the plan does not show | stops: `deleted or updated 1 row that the plan does not show, ...` | stops: `deleted or updated 1 row that the plan does not show, ...` |
| `app.b_two` lies in the schema `information_schema`, and a trigger updates its row 99 | stops: `deleted or updated 1 row that the plan does not show, ...` | commits |
| the database, the role, or the connection sets `enable_tidscan` off, for a table that is no partition with 20,000 rows that the plan does not show | commits: the join of the read took about 0.15 s | commits: the lookup took about 0.04 s, and 8 to 10 s before the pin |

In the lines that stop, `...` stands for the rest of the line above, or of the line of written rows.
Item 1 of issue 247 stays a commit: the table is its own tree, and a declared table whose rows the plan writes and that the role may not read as a whole leaves the tree unchecked, as before.
So does item 5, for the declared partition.
Item 4 is checked now, as a foreign table outside the roots no longer leaves the tree out, but its write goes through the foreign table, in a session of its own on the foreign server, so no count of the transaction holds it, and the apply still commits.
A write of a local partition outside the roots in such a tree stops.

This refines ADR-0037 too, whose pinned settings gain `enable_tidscan` `on`, and ADR-0074, whose message that begins the transaction holds a `SHOW` for each of 13 settings now, so its error counts 14 statements.
This refines ADR-0090, and rewrites none of it:

- ADR-0090: "the save takes `ACCESS SHARE` on every relation of the tree at the first write, also on the partitions that the declaration does not name". The save reads the roots alone, and takes no lock that the plan does not hold.
- ADR-0090: "The read of a tree of 200,000 rows fails so on PostgreSQL 15 to 18 with `work_mem` at `64kB` and `temp_file_limit` at `256kB`". The read of one root that is no partitioned table looks the saved rows up by their place, and needs no temporary file. The limit of issue 251 stays for a partitioned root and for several roots, whose read keeps the join.
- ADR-0090: "The role must be able to read the top as a whole and by its name", and "A tree that holds a foreign table, at any depth, is not checked". Both hold now only where the effect of the deletions reaches outside the roots.
- ADR-0090: "That statement takes `ACCESS SHARE` on each partition that it lists, [...] and no lock on the top, so a partition that another session attaches or creates between the two statements is in neither list". The statement runs below a partitioned root alone, which the plan holds in `ACCESS SHARE` mode with its partitions, so a `CREATE TABLE ... PARTITION OF` of another session waits for the commit; an `ATTACH PARTITION` can still come in between.
- ADR-0090, the consequence of a partition that another session attaches or creates during or after the first write: outside the roots, such a partition no longer stops the apply, and a write of it stops by the counts; below a partitioned root, it stops as before.

### Consequences

- Good, because the save and the read take no lock on a relation outside the roots, so another session that holds a partition that the declaration does not name no longer makes the apply wait or end on a deadlock (issue 250), and a `DETACH PARTITION ... CONCURRENTLY` of another session of such a partition ends while the apply runs, where it comes before the first write of the apply. PostgreSQL itself still takes `ACCESS SHARE` on the partitioned table above a declared partition at the first insertion or update of the partition on a server connection, so from that write on a `CREATE TABLE ... PARTITION OF`, a `DETACH PARTITION`, also with `CONCURRENTLY`, and a `DROP TABLE` of another partition by another session wait for the commit, as before ADR-0090.
- Good, because the read of a root that is no partitioned table finds its saved rows by a TID scan, which writes no temporary file: the apply of a table of 200,000 rows that the plan does not show commits with `work_mem` at `64kB` and `temp_file_limit` at `0` on PostgreSQL 15 to 18, where the join failed, and the save writes no temporary file either (issue 251).
- Good, because the save scans the declared tables alone, so its cost grows with them, not with the rest of the tree.
- Good, because a tree whose top the role may not read, or that holds a foreign table outside the roots, is checked now: items 2 and 3 of issue 247 stop, and so does a write of a local partition outside the roots in a tree with a foreign partition.
- Good, because a write of a row that the plan does not show that ADR-0090 stopped and that the database counts still stops: in the roots by the versions, and outside them by the counts.
- Bad, because outside the scanned part, a write that no count holds commits, where ADR-0090 stopped it by the versions: one of a statement that runs with `track_counts` off, as in a function with `SET track_counts = off`, and one of a partition in the schema `information_schema`, which `pg_stat_xact_user_tables` leaves out. The bounds miss such writes in every table, as they did before ADR-0090.
- Bad, because a tree that ADR-0090 left out, as one whose top the role may not read or that holds a foreign table outside the roots, now gets every stop of ADR-0090 too, not only those of the counts: a rewrite of a relation of the roots, a partition that the transaction attaches, detaches, creates, or drops in the tree after the save, a partition that another session attaches below a partitioned root during or after the first write, and an update or a deletion in the roots before the save, as an event trigger makes. Such an apply committed under ADR-0090.
- Bad, because an update or a deletion outside the roots that a subtransaction rolled back stops the apply too, where ADR-0090 let it commit: the counts hold it, and cannot tell it from one that stands.
- Bad, because a rewrite of a relation outside the roots by the transaction stops the apply also where the relation held no row, where ADR-0090 stopped only for a relation that held saved rows: the save holds no row of it, so the read cannot tell that it lost none.
- Bad, because the read of a partitioned root, and of several roots in a tree, keeps the join of ADR-0090, whose room grows with the scanned part: the limit of issue 251 stays there, and the error advises raising the limit or naming the table in `allow_unplanned_changes`, as before.
- Bad, because where the effect of the deletions can reach outside the roots, the tree is checked through its top, as under ADR-0090, with its locks, its room, and its limits: the rows that the effect writes are known only on the server, so the client decides by the keys that the plan met, and a key of a partitioned table above a root makes the top the one root even where the rows lie in the root.
- Bad, because a `TRUNCATE` by the transaction of a partition that another session attached outside the roots after the snapshot is not seen: the transaction does not see that partition in the tree, so the save holds no file node of it, and a `TRUNCATE` is no deletion that the database counts.
- Bad, because a write through a foreign table outside the roots is not counted in the transaction, so item 4 of issue 247 still commits, as it did when ADR-0090 left the tree out.
- Bad, because the lookup still depends on the settings of the costs: the read of 20,000 saved rows of a table of 109 pages took 9 to 11 s on PostgreSQL 15 and 18 at a `random_page_cost` of 1000 of the session, and 12 to 14 s at 1,000,000 of the tablespace of the table, against 0.04 to 0.05 s at the default, as the planner scanned the table for each saved row; at 100, it kept the TID scan.
- Bad, because the time of the read moves with the plan of PostgreSQL: against PostgreSQL 15 to 18 in containers, four at once on a laptop at a load of 3 to 4, the lookup of 150,000 saved rows took 97 to 102 ms against 80 to 95 ms for the join, 1.03 to 1.28 times as long, and that of 2,000,000 rows took 1.24 to 1.35 s against 1.49 to 1.74 s for the join.

### Confirmation

Tests hold the rules, and `make check-all` runs them against PostgreSQL 15 to 18:

- `TestApplyCommitsBesideALockOfAnUndeclaredPartitionCommand` in `cmd/kortopi` holds items 1 and 2 of issue 250, which commit, with the rows after them.
- `TestApplyCountsTheReportedCasesCommand` in `cmd/kortopi` holds cases 1 to 3 of issue 251, which commit, with the rows after them.
- `TestApplyStopsWhereTheCheckOfTheVersionsLacksRoom` in `internal/postgres` holds an apply of a declared partition beside 200,000 rows of another partition, which commits at `temp_file_limit` `0`, and one of the declared partitioned table, whose read fails on the limit with the advice of an error of a resource.
- `TestApplyChecksATreeByItsDeclaredTables` in `internal/postgres` holds items 2 to 5 of issue 247: a write of a partition outside the declared one stops for a role that may read the top, one without `USAGE` on its schema, one without `SELECT` on it, one for which row-level security is in effect on it, and in a tree with a foreign partition whose server cannot be reached; a role that may read the declared partition by its columns alone, and a write through a foreign partition, commit. A write of the partition outside the declared one by a function with `SET track_counts = off` commits, as the named limit, and the same write of a row of the declared partition stops. Where the effect of the deletions writes the partition outside the declared one, the apply stops for a role that may read the top, and commits for a role without `SELECT` on the top and in a tree with a foreign partition, which the check leaves out.
- `TestApplyCountsTheActionsOnUpdate` in `internal/postgres` holds a write of a partition outside the declared one, which stops with the new line, also where a block of the trigger rolls it back; a `TRUNCATE` of such a partition after the save, which stops as a rewrite, also where it holds no row; a row of such a partition that `ON DELETE SET NULL` writes, which commits, and beside it a write of another row of that partition, which stops with the line of written rows; and an event trigger that renames, replaces, or puts a view under the name of a declared partition that the plan does not write, which the error of the read explains. A rename of the top commits, and a replacement of the top that moves the partitions to the new table stops with the line of the partitions, where the read failed on the name of the top before, beside a line of the new table, whose counts hold the updates of the declared partition.
- `TestApplyChecksAPartitionThatAnotherSessionAdds` in `internal/postgres` holds a partition that another session attaches or creates outside the declared partition before or after the save, which commits, and stops with the new line where a trigger writes its row; and one that it attaches below the declared partitioned table, between the statement that lists the partitions and the save, or after the save, which stops with the line of the other session.
- `TestApplyCommitsBesideAConcurrentDetachOfAnotherSession` in `internal/postgres` holds a `DETACH PARTITION ... CONCURRENTLY` of another session of a partition outside the declared one, whose two transactions end while the apply runs, and the apply commits.
- `TestTheReadOfTheVersionsLooksRowsUpWhateverTheDatabaseSets` in `internal/postgres` holds the plan of the read, by `EXPLAIN`, where the database or the role sets `enable_tidscan` off: a TID scan in the read, and a scan of the table for each saved row in the same statement with the setting off. `TestSettingsOfTheSessionReadBack` holds that the writes get the value of the session back.
- `TestTheRelationsOfATreeInTheTransaction` in `internal/postgres` holds the relations of the scanned part and the list of the partitions below a partitioned root.
- `TestBoundsErrorOfTheVersions`, `TestVersionsAdvice`, `TestVersionsGoneAdvice`, and `TestVersionsReading` in `internal/postgres` hold the new line, its last line, the advice that names the roots, and the reading of the result of the read.

## Pros and Cons of the Options

### Save the rows of the declared tables alone, hold the rest of the tree to no update and no deletion, and find the saved rows by their place

- Good, because it takes no lock beyond those of the plan, and its room grows with the declared tables.
- Good, because it checks trees that ADR-0090 left out for the privileges on the top and for a foreign table outside the roots.
- Bad, because the counts cannot tell a write that a subtransaction rolled back, nor a write of the effect of the deletions, from another: the first stops the apply, and the second needs the read through the top of ADR-0090.

### Lock the partitions that the declaration does not name with `NOWAIT`, and leave the tree unchecked where a lock is not granted

- Good, because the save would read the tree as ADR-0090 does, and never wait for another session.
- Bad, because a tree left unchecked commits a write of a row that the plan does not show within the room, as issue 247 reports for the trees that ADR-0090 leaves out: whether the check runs would depend on what another session holds at that moment, and the apply would commit such a write silently.
- Bad, because the locks would still be held until the commit, so another session that asks for one later still waits for the apply, and the room of the read still grows with the tree.

### Keep the join of the read, and advise a higher limit

- Good, because nothing in the read changes.
- Bad, because the room grows with the rows that the plan does not show, so an apply that committed before ADR-0090 fails on a limit that the server sets for other reasons, and the way out, naming the table, gives up the check of its tree.

### Leave the costs as consequences of ADR-0090

- Good, because nothing changes.
- Bad, because an apply that neither reads nor writes a partition waits for it, or ends on a deadlock, and an apply of a table that holds many rows that the declaration does not name fails on the limit, where both committed before.

## More Information

- This refines [ADR-0090](ADR-0090-check-the-versions-of-the-rows-that-the-plan-does-not-show-where-the-allowance-leaves-room.md).
- [System Columns](https://www.postgresql.org/docs/current/ddl-system-columns.html), for `tableoid`, `ctid`, and `xmin`
- [Explicit Locking](https://www.postgresql.org/docs/current/explicit-locking.html), for the modes of the locks
- [Viewing Statistics](https://www.postgresql.org/docs/current/monitoring-stats.html), for the counts of the transaction and `pg_stat_xact_user_tables`
- [Query Planning](https://www.postgresql.org/docs/current/runtime-config-query.html), for `enable_tidscan` and `random_page_cost`
- The reference for users: [docs/reference/apply.md](../reference/apply.md#the-counts-of-the-transaction)
