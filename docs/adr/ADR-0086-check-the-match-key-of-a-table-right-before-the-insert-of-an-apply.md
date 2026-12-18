---
status: accepted
date: 2026-12-19
---

# ADR-0086: Check the match key of a table right before the insert of an apply

## Context and Problem Statement

An apply reads the keys of each declared table from the catalogs of its snapshot, before it holds a lock on the table (ADR-0024, ADR-0047).
Its insert picks the declared rows whose keys the snapshot lacks, and writes them.
A row with such a key that another transaction commits after the snapshot makes the insert fail on the unique index of the match key, and the apply writes nothing.
That holds while the index is there.

Issue 226 reports the case where it is not, on PostgreSQL 15 to 18:

```sql
CREATE TABLE app.labels (code text PRIMARY KEY, name text);
INSERT INTO app.labels VALUES ('a', 'Alpha');
```

The declaration holds the rows `a,Alpha` and `b,Beta`.
Another session takes a lock on `app.labels` in an open transaction.
An apply starts, takes its snapshot, reads the keys of the table, and waits for the lock at its first read of the table.
The session then drops the primary key, inserts the row `('b', 'Other')`, and commits.
The apply prints a plan with one row to insert, inserts `b,Beta`, and commits with exit status 0 and `Applied: 1 inserted, 0 updated, 0 deleted.`
The table holds two rows with the code `b`, and the next plan stops on a table without a key.

No check of an apply sees it:

- The check of ADR-0047 compares the storage of a table, which a drop of a key leaves as it is.
- The check of ADR-0048 compares the keys of the tables that the deletions reach, only in an apply that deletes, and after its deletions, which come after its inserts.
- The check before the commit (ADR-0042) compares by the match key of the snapshot, and finds the declared row there.

Once an apply has read a table, it holds `ACCESS SHARE` on it until it ends, which `ALTER TABLE ... DROP CONSTRAINT` and `DROP INDEX` wait for.
So a key can go between the read of the keys and the first read of the table.
`DROP INDEX CONCURRENTLY` of a unique index that is no constraint takes a weaker lock: it marks the index not valid, commits, and then waits for the apply, so it can act after the first read as well.
While it waits, the index is still there, and PostgreSQL still keeps two rows with one key out by it.

PostgreSQL 15 to 18 do the following, as the tests of this record find:

- `INSERT ... ON CONFLICT (<columns>) DO NOTHING` takes as its arbiter only a unique index that is valid, not partial, holds no expression, and has exactly these columns as its key columns, in any order. Without one, it fails with `there is no unique or exclusion constraint matching the ON CONFLICT specification` (SQLSTATE `42P10`). An index whose `INCLUDE` holds more columns and one with `NULLS NOT DISTINCT` serve. One that is `DEFERRABLE` serves only while the statement is planned, as by `EXPLAIN`: the insert itself fails when it runs, with `ON CONFLICT does not support deferrable unique constraints/exclusion constraints as arbiters` (SQLSTATE `55000`).
- Each column of the arbiter can name a collation and an operator class, as `"code" COLLATE "pg_catalog"."default" "pg_catalog"."text_ops"`. The index must then have that collation on the column, and an operator class of the same family and input type as the one named. Without them, a unique index on the columns of any collation or operator class serves: one of `"C"` on a column of a nondeterministic collation, or one of `text_ops` on a column of `citext`, which keep apart values that the column takes for equal.
- The planner reads the newest catalogs once the statement holds its lock on the table: a key that another session dropped after the snapshot is gone for the statement, while a query of the catalogs in the transaction still shows it.
- `EXPLAIN` without `ANALYZE` plans the statement, checks its privileges, and takes its locks, and runs nothing: it writes no row and fires no trigger. For an insert, the lock is `ROW EXCLUSIVE`, the lock of the insert. The arbiter needs `SELECT` on its columns.
- In PostgreSQL 18, the index of a key `WITHOUT OVERLAPS` is unique and an exclusion index too (`pg_index.indisexclusion`), and `ON CONFLICT (<its columns>)` fails with `42P10` on it.
- `ON CONFLICT` is refused on a table with a rule `ON UPDATE`, in any state, with `INSERT with ON CONFLICT clause cannot be used with table that has INSERT or UPDATE rules`, and on a table that `user_catalog_table` marks as a catalog table of logical decoding, with `ON CONFLICT is not supported on table ... used as a catalog table` (both `0A000`). A rule `ON INSERT` that is disabled, or that fires only on a replica, does not refuse it.

How does an apply keep its insert from writing a second row with a key that the table holds, when the key changed after the snapshot?

## Decision Drivers

- An apply writes the rows that its plan shows, and nothing else, and a failed apply changes nothing (ADR-0026, ADR-0080).
- A match pairs each declared row with at most one stored row (ADR-0012).
- No new privilege, no object in the database (ADR-0010), and the locks of an apply in the order that they have now.
- The plan as SQL stays the script of what an apply writes (ADR-0029).
- An error names the cause that acted, and gives advice that can help (ADR-0082, ADR-0083).
- The check costs little next to the insert, and nothing for an apply without rows to insert.

## Considered Options

- Right before each insert, plan the insert with the match key as the arbiter of a conflict, with `EXPLAIN`, and stop when PostgreSQL finds no index for it
- Lock the declared tables before the snapshot
- Check that the index of the key in the snapshot is still there, by its OID
- Read the keys of the table again through a second connection before the insert
- Write `ON CONFLICT (<key>) DO NOTHING` into the insert itself

## Decision Outcome

Chosen option: "Right before each insert, plan the insert with the match key as the arbiter of a conflict, with `EXPLAIN`, and stop when PostgreSQL finds no index for it", because PostgreSQL then answers the very question for the very statement, from the catalogs that the insert runs with, in the same round trip, with the locks and the privileges of the insert, and it writes nothing.

The rules are as follows.

What the apply runs:

- Before each insert that has rows to insert, in the batch of the insert, right before it, and with the same settings, the apply runs `EXPLAIN` of the insert with `ON CONFLICT (<the columns of the match key>) DO NOTHING` after it. It is the statement that the apply writes, with the same temporary tables of the picked rows and of the values of `on_insert`.
- Each column of the arbiter names the collation, for a collatable column, and the operator class of the index of the match key, as the snapshot shows it. A key counts only when its index uses the collation of each column and a default operator class (ADR-0023, ADR-0085), so these are how the plan compares the column. A unique index that compares a column otherwise, and could hold two rows that the plan matches as one, does not pass.
- A failure with `42P10` stops the apply before the insert, with an error that names the table, the columns of the key, and what happened.
- Any other error of the check is one that the insert would meet too, as a wait for a lock that ends with `lock_timeout`, a cancel, or a missing privilege, and is reported as the error of the insert, with the advice that the insert gets today.
- No check runs for a table on which PostgreSQL refuses `ON CONFLICT`, as the snapshot shows it: a table with a rule `ON UPDATE`, in any state, which ADR-0038 lets through when the rule is disabled, fires only on a replica, or belongs to a table of mode `insert`; and a table with `user_catalog_table`. Its insert runs as before.
- No check runs either for a match key whose index, as the snapshot shows it, is an exclusion index too, as that of a key `WITHOUT OVERLAPS`: PostgreSQL does not take such an index as the arbiter, so the check would stop every insert into the table. Whether the check runs depends on the key that the comparison uses, the primary key or the one that `key` names, not on the table alone. The insert runs as before.

What stops the apply, and what does not:

- A key that is gone; a key that another session replaced with a partial unique index, with a unique index on more columns, with one of another collation or of an operator class of another family, or with no index; and an index that is not valid, as one that `DROP INDEX CONCURRENTLY` began to drop, stop the apply.
- A unique index on the same columns, with the same collations and operator classes of the same families, does not stop it, whatever its name, nor does a primary key or a `UNIQUE` constraint in place of the other: the insert then fails on a row with a key that the table holds, and names that index. The error of the insert looks the name of the index up among the keys that the snapshot shows: under the name of the match key, it is the error of a row that another transaction inserted, and under another name, the error of a value of a unique key other than the match key.
- A key that the check covers and that is as the snapshot shows it passes, also a `DEFERRABLE` primary key, a key of several columns, a unique key that `key` names, a partitioned table, and a declared partition.

The error:

- Another session changed the key:

  ```text
  kortopi: insert into table app.labels: the table has no valid unique index on the columns of its match key ("code") any more: another session dropped or replaced its primary key after the apply began, which the catalogs that the apply read still show, so nothing would keep the insert from writing a row with the key of a row that the table holds: run the apply again, and make schema changes before a run of kortopi, not during one
  kortopi: nothing was changed
  ```

  It says `unique key` for a match key that is no primary key.
- The transaction of the apply changed the key itself, as a trigger of an earlier write or an event trigger of a temporary table of the apply can. To tell this from another session (ADR-0082), the apply reads in its transaction, last among the statements that prepare the insert and in the same batch, whether the table has such an index, by the rules with which PostgreSQL takes an arbiter: the key columns as a set, and the collation and the family and input type of the operator class of each. That read sees the snapshot and the changes of the transaction. When it finds none either, the error names the transaction, and says where to look, since the next apply meets the same change again:

  ```text
  kortopi: insert into table app.labels: the table has no valid unique index on the columns of its match key ("code") any more: a trigger, a rule, or an event trigger dropped or replaced its primary key while the apply ran, so nothing would keep the insert from writing a row with the key of a row that the table holds: find what drops or replaces the primary key of table app.labels, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
  kortopi: nothing was changed
  ```

  A constraint trigger deferred to the commit runs after the last write (ADR-0084), so it is not among the causes.
- In code, the error is a type of its own in the package of the dialect, which wraps the error of PostgreSQL, and is not `ErrConflict`.

What it costs:

- Two statements in the batch of each insert, and no round trip: a read of the catalogs and the plan of the insert. An apply without rows to insert runs neither.
- No privilege beyond those of the insert and the plan: the arbiter needs `SELECT` on the columns of the key, which the plan read already.
- No new lock and no new order of locks: the check takes the lock of the insert, right before the insert. A wait for that lock now happens at the check, and ends with the same error.

What it does not cover:

- The insert of a table that the check skips, and an insert by a match key whose index is an exclusion index, as above: there a key that another session drops or replaces after the apply began still lets the insert write a row with a key that the table holds.
- A change of the key after the check. The insert runs right after it in the same batch, and the lock that the check takes, which the apply holds until it ends, keeps out every change of the key but `DROP INDEX CONCURRENTLY`, which then waits for the apply while the index still refuses a row with a key that the table holds.
- Updates and deletions, which need no such check: they act on rows that the snapshot shows, which are unique by the key, and do not see a row that another session adds after it.
- A plan, which writes nothing, and the plan as SQL, which checks nothing (ADR-0029).
- A unique index that still keeps the keys apart, but that PostgreSQL does not take as an arbiter: one on fewer columns than the key, one of another collation that compares as the collation of the column does, or the index that `DROP INDEX CONCURRENTLY` marked not valid while it waits. The apply stops there although no duplicate could be written. Run again, it plans with the keys that the table has then.
- A rule `ON UPDATE` or `user_catalog_table` that another session adds after the snapshot makes the check fail with `0A000`, which is reported as the error of the insert, with the message of PostgreSQL about `ON CONFLICT`, although the insert has none.
- A privilege on the columns of the key that another session revokes after the plan read them makes the check fail with `42501`, which is reported as the error of the insert.

This stays within ADR-0080.
The check is added for a change that another session makes, which no trigger of the apply makes.
Where the transaction of the apply dropped or replaced the key itself, the check stops the apply as well, and names the transaction, as the checks of ADR-0048 stop some of what ADR-0080 leaves outside its guarantee: that stop is no part of the guarantee.
A change of a definition by a trigger stays outside the guarantee, also a change of a match key that the check skips, or one after an insert.

This refines ADR-0047:

- "A change that leaves the storage as it is changes nothing that the check sees." That still holds for the check of ADR-0047. A drop or a replacement of the match key of a table with rows to insert, which leaves the storage as it is, is now seen by the check of this record, before the insert of that table, where the insert used to commit a second row with one key.

### Consequences

- Good, because an apply no longer commits a second row with a key that the table holds when another session dropped or replaced the key while the apply waited, and the error says what happened and to run the apply again.
- Good, because PostgreSQL decides the question by the rules with which the insert would run, so the check holds the same for a partitioned table, a declared partition, an `INCLUDE`, `NULLS NOT DISTINCT`, and a `DEFERRABLE` key, as the tests show.
- Good, because the check needs no privilege, no lock, and no round trip beyond those of the insert, and an apply without rows to insert pays nothing.
- Good, because a change of the key by the transaction of the apply is named as such, with advice that finds it.
- Good, because the check names the collation and the operator class of the key, so a unique index that keeps apart values that the plan matches as one key, as one of `"C"` on a column of a nondeterministic collation, does not pass for the key.
- Bad, because a table with a rule `ON UPDATE` or with `user_catalog_table` is not checked, and keeps the defect.
- Bad, because a match key whose index is an exclusion index, as a key `WITHOUT OVERLAPS`, is not checked, and keeps the defect.
- Bad, because the check stops an apply where a unique index that PostgreSQL does not take as an arbiter would still have kept the keys apart.
- Bad, because where another session adds a rule `ON UPDATE` or `user_catalog_table` while the apply runs, the error of the insert carries the message of PostgreSQL about `ON CONFLICT`, which the insert does not hold.

### Confirmation

- Integration tests against PostgreSQL 15 to 18 in `make check-all`, in `internal/postgres`:
  - `TestInsertAfterTheMatchKeyChanged` changes the key from another connection between the read of the keys and the first read of the table: a primary key dropped, replaced by a partial unique index, by a unique index on more columns, and by a unique index on the same column, a primary key of a nondeterministic collation replaced by a unique index of `"C"`, a primary key of `citext` replaced by a unique index of `text_ops`, an index made not valid, a key of several columns dropped, a unique key that `key` names dropped, the primary key of a partitioned table above a declared partition dropped, and a table with a disabled rule `ON INSERT`. Each stops with the error, and the table keeps what the other session left, but the unique index on the same column, where the insert fails on the duplicate key, with the error of another transaction under the name of the primary key, and with the error of another unique key under another name. It holds too the cases that pass: the unchanged key, a `DEFERRABLE` primary key, a primary key with `INCLUDE`, a key of several columns, a unique key that `key` names, whose trigger of each statement fires once, a unique key with `NULLS NOT DISTINCT`, a key of a nondeterministic collation, a key of `citext`, a key of `text_ops` on a column of `citext`, a key of a domain over `text`, a key of `integer`, a partitioned table, a declared partition, and the tables that the check skips, with a disabled rule `ON UPDATE`, a rule `ON UPDATE` in mode `insert`, and `user_catalog_table`. On PostgreSQL 18, a key `WITHOUT OVERLAPS`, which the check skips, inserts a row and commits.
  - `TestInsertAfterTheTransactionChangedTheMatchKey` drops the primary key in the transaction of the apply, by an event trigger that its temporary table fires, and replaces a primary key of a nondeterministic collation with a unique index of `"C"` there, and holds the error that names the transaction for each.
  - `TestInsertAfterARowTriggerChangedTheMatchKey` drops the primary key in the transaction of the apply, by a trigger of each row of an earlier insert of the apply into another table, and holds the same error, and the rows and the key that the rollback keeps.
  - `TestInsertAfterTheIndexOfTheMatchKeyBeganToDrop` begins `DROP INDEX CONCURRENTLY` of the unique index of the key after the first read of the table, and holds the error. It checks too that the index still refuses a row with a key that the table holds while the drop waits.
  - `TestInsertWaitsAtTheCheckOfTheMatchKey` holds a lock that the insert needs, and holds the error of the insert at the end of `--lock-timeout`, the same as without the check.
- In `cmd/kortopi`, `TestMatchKeyDroppedDuringAnApplyCommand` runs the reproduction of issue 226 against each version: another session locks the table, the apply waits at its first read, and the session drops the primary key, inserts a row with the key of a declared row, and commits. The apply prints its plan, and exits with status 1 and the error; the table keeps the rows of the session, and the next apply stops on a table without a primary key. Where the session puts a unique index of another name in place of the key, the apply exits with status 1 and the error of another unique key. Without the check, the same test ends as the issue says. `TestMatchKeyDroppedByTheTransactionOfAnApplyCommand` holds the whole error that names the transaction, and the rows and the key that the rollback keeps.

## Pros and Cons of the Options

### Right before each insert, plan the insert with the match key as the arbiter of a conflict, with `EXPLAIN`, and stop when PostgreSQL finds no index for it

- Good, because the answer comes from the catalogs and the rules with which the insert runs, for every kind of table and index, with no reading of the catalogs by kortopi that could differ from PostgreSQL.
- Good, because it costs no round trip, no lock, and no privilege beyond those of the insert.
- Bad, because PostgreSQL refuses it on some tables and does not take some keys as the arbiter, which then go unchecked.
- Bad, because it stops on an index that is still there and not valid, and on a narrower unique index, which would still keep the keys apart.

### Lock the declared tables before the snapshot

- Good, because no other session could drop or replace the key while the apply runs.
- Bad, because `LOCK TABLE` needs a privilege on the whole table, where a plan and an apply need privileges on the declared columns alone (ADR-0024, ADR-0026).
- Bad, because it changes the order in which an apply takes its locks, and adds waits before the snapshot that ADR-0024 and ADR-0047 do not have.

### Check that the index of the key in the snapshot is still there, by its OID

- Good, because a function of the catalogs, as `pg_get_indexdef`, answers it in the batch of the insert.
- Bad, because it misses an index that is there and not valid, as one that `DROP INDEX CONCURRENTLY` began to drop.
- Bad, because it stops on an index that `REINDEX CONCURRENTLY` replaced with a new one of a new OID, which keeps the keys apart as before.

### Read the keys of the table again through a second connection before the insert

- Good, because it reads the newest catalogs, as ADR-0048 does after the deletions.
- Bad, because every apply that inserts would open a second connection, with every rule of ADR-0048 for it, also behind a connection pooler.
- Bad, because kortopi would read the keys by its own query, which can differ from what PostgreSQL takes as an arbiter.

### Write `ON CONFLICT (<key>) DO NOTHING` into the insert itself

- Good, because no row with a key that the table holds is written, whatever the key.
- Bad, because the plan as SQL would change, and a script would no longer stop on a duplicate key where the apply of the plan stops.
- Bad, because a row that another transaction inserts after the snapshot would be skipped without an error, where the apply fails and asks to run it again today, and the counts of the writes would decide what that means.
- Bad, because PostgreSQL refuses it on the same tables, which would then fail.
- Bad, because the insert would fail on every table whose match key is a `DEFERRABLE` primary key, which PostgreSQL takes as the arbiter when it plans the statement, and refuses when it runs it.

## More Information

- [INSERT](https://www.postgresql.org/docs/current/sql-insert.html), for `ON CONFLICT` and its arbiter indexes
- [EXPLAIN](https://www.postgresql.org/docs/current/sql-explain.html)
- [DROP INDEX](https://www.postgresql.org/docs/current/sql-dropindex.html), for `CONCURRENTLY`
- The reference for users: [docs/reference/apply.md](../reference/apply.md#a-match-key-that-another-session-dropped-or-replaced)
