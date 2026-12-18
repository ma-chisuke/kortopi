---
status: accepted
date: 2026-12-18
---

# ADR-0085: Refuse a primary key whose index is not valid as a match key

## Context and Problem Statement

A match key pairs each declared row with at most one stored row (ADR-0012).
ADR-0023 made precise what counts as a key: a unique index counts only when it is valid, not partial, not deferrable, and holds no expression, and an index, the one of the primary key included, only when it uses the collation of each column and its default operator class.
It gives the reason: "Otherwise the index could hold two rows that the plan takes for one".
It requires validity of a unique index, and says nothing of the validity of the index of the primary key.
The read of the keys took the primary key before it looked at the validity of its index.

`ALTER TABLE ONLY` adds a primary key to a partitioned table with partitions, and gives no partition an index:

```sql
CREATE TABLE app.r (id int NOT NULL, v text) PARTITION BY RANGE (id);
CREATE TABLE app.r_a PARTITION OF app.r DEFAULT;
ALTER TABLE ONLY app.r ADD PRIMARY KEY (id);
INSERT INTO app.r VALUES (1, 'a'), (1, 'b');
```

The index of the key is not valid (`pg_index.indisvalid` is false), and the table holds two rows with one value of the key.
Issue 218 reports what kortopi did with it.
A plan of the declared row `1,c` matched it with both stored rows, and showed two updates. An apply wrote the declared row into both, and committed with exit status 0.
With the declared row `1,a`, which one stored row holds already, the plan showed one update, and the apply stopped on the check of its counts (ADR-0084) with an error that named a trigger, a policy, or a rule, none of which was there.

PostgreSQL 15 to 18 do the following with such a key, as the tests of this record find:

- `ALTER TABLE ONLY` on a partitioned table without partitions gives a valid index.
- The index becomes valid when `ALTER INDEX ... ATTACH PARTITION` attaches to it the index of a partition, even one that is attached already, and every partition has its index attached. The index of a partition must belong to a constraint: that of a primary key or of a `UNIQUE` constraint works, and a unique index that is no constraint is refused.
- A partition that `CREATE TABLE ... PARTITION OF` or `ALTER TABLE ... ATTACH PARTITION` adds gets an index attached, which makes nothing valid. A partitioned table that a detach leaves without partitions keeps its index as it is, and has no index of a partition to attach to it. A partition created then does not make it valid either. Adding the key again without `ONLY` makes it valid.
- `REINDEX` does not make the index of a partitioned table valid. On a table that is not partitioned, only an edit of the catalogs makes such a key, and `REINDEX INDEX` makes its index valid.

A tree can also hold a foreign table as a partition, as one of `postgres_fdw`.
ADR-0084 decided how the counts of an apply hold such a tree, and its test applied through a declared partitioned table whose only key was a primary key that `ALTER TABLE ONLY` gave it.
The same fault happens there: with two rows of one key in the foreign partition, an apply wrote one declared row into both and committed with exit status 0, and the counts saw nothing, since the database counts no write in a foreign table.
PostgreSQL 15 to 18 do the following with such a tree, as the tests of this record find:

- A table that holds a foreign table as a partition, at any depth, can have no valid unique index. `CREATE UNIQUE INDEX` on it and `ADD PRIMARY KEY` without `ONLY` fail with `cannot create unique index on partitioned table`, and `CREATE INDEX` on the foreign table fails with `cannot create index on relation`. So the index of a primary key that `ALTER TABLE ONLY` gives it never becomes valid, nor that of a unique index that `CREATE UNIQUE INDEX ... ON ONLY` gives it.
- A table with a valid primary key or unique index takes no foreign table as a partition: `CREATE FOREIGN TABLE ... PARTITION OF` fails with `cannot create foreign partition of partitioned table`, and `ATTACH PARTITION` with `cannot attach foreign table ... as partition of partitioned table`.
- No foreign key reaches a foreign table: one on a foreign table, on a table that holds one, or on a table that is to take one as a partition fails with `foreign key constraints are not supported on foreign tables`.
- A partition that neither is nor holds a foreign table can have a valid key: a table that is not partitioned, and a partitioned partition that holds only such partitions.
- A foreign partition that is pending detach does not count: `ALTER INDEX ... ATTACH PARTITION` makes valid the index of a primary key that `ALTER TABLE ONLY` added while the foreign table was there. `pg_partition_tree` leaves such a partition out too.

Does a primary key whose index is not valid match rows?

## Decision Drivers

- A match pairs a declared row with at most one stored row (ADR-0012, ADR-0023).
- An apply writes the rows that its plan shows, and nothing else (ADR-0080).
- An error names the cause that acted, and advice names only steps that can help (ADR-0082, ADR-0083).
- A key counts or does not count alike for a plan, an apply, and an export.

## Considered Options

- Refuse it as a key, as a unique index that is not valid is refused
- Accept it, and refuse a plan that finds two stored rows for one key
- Exempt a tree that holds a foreign partition
- Leave it

## Decision Outcome

Chosen option: "Refuse it as a key, as a unique index that is not valid is refused", because such an index keeps no two rows apart, which is the reason that ADR-0023 gives for a unique index, and a check of the stored rows would hold only for the rows that the plan read.
A tree that holds a foreign partition is no exception, because the fault would stay there, and nothing else would see it: the database counts no write in a foreign table.

The rules are as follows.

- A primary key whose index is not valid is no match key, also where its index cannot become valid. A plan, an apply, and an export set it aside with its reason, as a unique index that is not valid is set aside. A plan and an apply stop before any write.
- An error and a note name it as the primary key, not as a unique key. The advice gives the step that makes it match rows, and never says to give the table a primary key, which it has. For the table above, a plan and an apply print:

  ```text
  kortopi: table app.r has no key that can match rows: the primary key ("id") cannot, because its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions is: give each partition a primary key of the same columns, and attach the index of each to the index of the primary key with ALTER INDEX ATTACH PARTITION, or drop the primary key and add it again without ONLY, or give the table a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class, and name it with key in [tables."app.r"] of data/kortopi.toml
  ```

  On a partitioned table that a detach left without partitions, the reason and the step are those that hold there:

  ```text
  kortopi: table app.r has no key that can match rows: the primary key ("id") cannot, because its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions stays after they are all detached: drop the primary key and add it again without ONLY, or give the table a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class, and name it with key in [tables."app.r"] of data/kortopi.toml
  ```

  On a table that is not partitioned, the reason is `its index is not valid`, and the step `rebuild the index of the primary key with REINDEX INDEX`.
- A table that holds a foreign table as a partition, at any depth, has no key that can match rows, can have none, and cannot be declared as a whole. A plan and an apply of it stop before any write. kortopi tells such a table from its tree of partitions, not from its keys, so the rule holds whatever keys the table has: a primary key or a unique index that `ONLY` gave it, or none. No step on the table makes a key match rows, so its errors and its note name none of its keys, and no key to give it or to name with `key`. They say why the table can have none, and what works instead, and they are the same with `key` in `kortopi.toml`, and for a partitioned partition that holds the foreign table. Where the tree holds partitions that neither are nor hold a foreign table, the advice gives them, and the rows of the foreign tables, which they leave out:

  ```text
  kortopi: table app.r has no key that can match rows, and can have none: the table holds a foreign table in its tree of partitions, and a foreign table can have no index, so no primary key or unique key of the table can have a valid index: declare in place of the table the partitions of its tree that neither are nor hold a foreign table, each with a key of its own, and the rows of the foreign tables of the tree where they are stored, if that is a database that kortopi can connect to
  ```

  Where every partition is a foreign table or holds one, as for the partition `app.r_mid` that holds a foreign table alone, the advice gives the one way that is left:

  ```text
  kortopi: table app.r_mid has no key that can match rows, and can have none: the table holds a foreign table in its tree of partitions, and a foreign table can have no index, so no primary key or unique key of the table can have a valid index: declare the rows of the foreign tables of the tree where they are stored, if that is a database that kortopi can connect to
  ```

  The advice says where the rows of a foreign table can be declared, and does not say that kortopi reaches that place: a foreign table can read a database that kortopi cannot connect to, or something that is no database.

  A partition that neither is nor holds a foreign table is declared, matched, and counted as a partition of any tree: its counts add up at the top of the tree, where the foreign partitions count nothing.
- A table with such a primary key and a unique key that can match rows is matched by that key once `key` in `kortopi.toml` names it. Without `key`, the error names the unique key, and the step for the primary key after it:

  ```text
  kortopi: table app.r has no primary key that can match rows: the primary key ("id") cannot, because its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions is: name its unique key ("code", "id") with key in [tables."app.r"] of data/kortopi.toml, or give each partition a primary key of the same columns, and attach the index of each to the index of the primary key with ALTER INDEX ATTACH PARTITION, or drop the primary key and add it again without ONLY
  ```

- `key` that names the columns of such a primary key is an error that says so: `key ("id") of table app.r is the primary key, which cannot match rows, because its index is not valid, ...`, with the same advice.
- An export of such a table works. It sorts the rows by all their columns, as for a table without a key, and its note names the primary key, its reason, and the advice. An export of a table that can have no key works too, and its note gives the reason and the advice of the error.
- Nothing else about keys changes. A primary key whose index is valid is the match key, also on a partitioned table whose partitions have their indexes attached, and so is the valid primary key of a partition whose partitioned table has one that is not valid.
- This record decides nothing about a primary key that is `DEFERRABLE`, and leaves it as it is.

This makes ADR-0023 precise:

- "A unique key is a `UNIQUE` constraint, or a unique index that is valid, not partial, not deferrable, and has no expression among its key columns." The primary key counts only when its index is valid too.

This refines ADR-0084, whose sentences on a tree where a declared table holds a foreign table as a partition lose their case, since no declared table holds one:

- "In a tree where a declared table holds a foreign table as a partition, at any depth, the lower bounds do not hold: the deletions must be at most the number of the first rule, and the updates at most their upper bound." No case. The lower bounds hold in every tree. The code that dropped them for such a tree, a flag that the apply read from the catalogs for each declared table before its first write, can no longer run, and is removed with its unit test.
- "The database counts no write of the transaction in a foreign table, so the rows that the apply deletes or updates there by its plan are in no count. The upper bounds still hold those rows, so they are loose by that number. The apply prints nothing more for such a tree." No case: a plan deletes and updates no row of a foreign table, so no bound is loose by such rows.
- "A write in a foreign table, as one of `postgres_fdw`, of which the database counts none." Still a case: a trigger of the apply that writes in a foreign table, also in a foreign partition of the tree of a declared partition. The apply commits what the trigger writes there, and no count sees it.
- "In a tree where a declared table holds a foreign table as a partition, a deletion or an update beyond the plan in the foreign partition is not seen, nor a `TRUNCATE` or a changed key in the tree that takes rows that the plan deletes or updates." No case as written. What it says of the foreign partition holds of a write there by a trigger, as in the sentence above.
- "A deletion or an update beyond the plan in a local partition of the tree stops the apply only beyond the number of rows that the plan deletes or updates in the foreign partition, which the bounds hold and the database does not count." No case: such a number is 0, and a deletion or an update beyond the plan in another local partition of the tree of a declared partition stops the apply.
- In its refinement of ADR-0039: "A tree that holds a foreign table as a partition has no lower bounds, so a deletion of a row of a foreign partition, which that rule stopped, goes on." No case: no plan deletes such a row.
- In its difference from ADR-0080: "The first stay, but in a tree that holds a foreign table as a partition, where no lower bound holds." No case: the lower bounds of the foreign keys of the deletions hold in every tree.
- "Good, because an apply that updates a row of a partition that is a foreign table commits as before: the lower bounds would have stopped it." No case: such an apply stops at its plan now.
- "Bad, because a tree with a foreign table as a partition has no lower bounds, what happens in the foreign partition is in no count, and its upper bounds are loose by the rows that the plan writes there. An apply that deletes a row of a foreign partition, which stopped before, commits now." No case for the bounds and for the deletion. That what happens in a foreign partition is in no count still holds of a write by a trigger.
- "`TestApplyThroughAForeignPartitionCommand` holds an update, a deletion, and an insert of a row of a foreign partition, which commit, a deletion beyond the plan in a local partition of the same tree, which stops, and an update beyond the plan in a local partition beside an update of the plan in the foreign partition, which commits." The test now holds what is true: the cases below.

This refines ADR-0080:

- "The lower bounds of the deletions and the updates that the foreign keys of the deletions must make stay as they are (ADR-0039), but in a tree that holds a foreign table as a partition, where no lower bound holds (ADR-0084)." The exception has no case: no declared table holds a foreign table, and no foreign key reaches one, so the deletions reach no foreign partition either.
- Outside the guarantee: "a write in a foreign table, of which the database counts none, also where the foreign table is a partition of a declared table". A write in a foreign table is still a case, as by a trigger. A foreign table that is a partition of a declared table is not; the like case that remains is a foreign partition in the tree of a declared partition.
- Its sentences on work in another session, as a statement on a foreign table that points back to the same database, speak of no tree, and stay as they are.

### Consequences

- Good, because a plan never matches one declared row with two stored rows through such a key, and an apply never writes one declared row into two stored rows.
- Good, because the error says why the primary key is not used, and gives the steps that make it, or another key, match rows, and, for a table that can have no key, what to declare instead.
- Good, because an export of such a table still works, and its note says what a plan needs.
- Good, because the counts of every tree that an apply writes hold their lower bounds, and the code of the exception for a foreign partition is gone.
- Bad, because a table whose only key is such a primary key cannot be planned until its index is valid. The user gives each partition its index and attaches it, adds the key again without `ONLY`, or gives the table a unique key that can match rows and names it with `key`. While the table holds two rows with one value of the key, both steps for the primary key fail, and the user first makes the rows unique.
- Bad, because a plan of such a table, which passed before, now fails, also where the table holds no two rows with one value of the key.
- Bad, because a tree that holds a foreign partition, which could be planned and applied as a whole before, through a primary key that `ALTER TABLE ONLY` gave it, cannot be any more. The user declares in its place its partitions that neither are nor hold a foreign table, each with a key of its own. The rows of a foreign partition can then be declared only where they are stored, as the rows of the table that the foreign table reads, and only by a run that can connect to that database.
- Bad, because the advice is long: it gives two steps for the primary key, and all that a unique key needs.

### Confirmation

- Integration tests against PostgreSQL 15 to 18 in `make check-all`:
  - `TestDescribePrimaryKeyWhoseIndexIsNotValid` in `internal/postgres` holds the keys that the catalogs give: such a primary key, set aside with its reason and step, on a partitioned table with partitions, on one that a detach left without partitions, and on a table that is not partitioned, with a unique key besides; a partition without an index, and one with a key of its own; a partitioned table whose partitions have their indexes, also attached after `ALTER TABLE ONLY`, or whose key was added again without `ONLY`; and a `DEFERRABLE` primary key. It holds too the trees that hold a foreign table, which the read tells from the tree: with a primary key that `ONLY` gave the table, with a unique index of `ON ONLY`, and without a key, with local partitions and without them, whose tables at the top and partitioned partitions that hold a foreign table can have no key, while the other partitions keep theirs, and a table whose foreign partition is pending detach, which keeps its key. It pins the facts of PostgreSQL in the context above, each by the key that the catalogs give after the statements, or by the refusal of a statement.
  - `TestPrimaryKeyWhoseIndexIsNotValidCommand` in `cmd/kortopi` compares the whole output of a plan and of an apply of issue 218, of `key` that names the primary key, of a table with a unique key besides, without `key` and with it, of a table that a detach left without partitions, before and after the step of its advice, of a primary key whose partitions have their indexes attached, and of a partition with a key of its own, and checks the stored rows. `TestExportPrimaryKeyWhoseIndexIsNotValid` holds the note and the order of the rows of an export of issue 218 and of the table without partitions.
  - `TestApplyThroughAForeignPartitionCommand` in `cmd/kortopi` holds, on a tree with foreign partitions: a plan, an apply, and an export of the partitioned table with a primary key that `ONLY` gave it, with a unique index of `ON ONLY` in its place, without a key, and with `key` in `kortopi.toml`, with two rows of one key in the foreign partition, and of a partitioned partition that holds a foreign table alone, whose plans and applies stop before any write and whose exports print the note, but the export with `key`, which sorts by it and prints none; a plan of a declared foreign partition, which is refused; an insertion, an update, and a deletion of a local partition, and of a partitioned partition that holds only local partitions, which commit; a deletion and an update beyond the plan in another local partition, which stop; and an update that a trigger makes in the foreign partition, which commits, in no count.
- Unit tests: `TestBuildErrors` in `internal/plan` holds the errors of a plan, those of a table that can have no key among them, with keys and without, and with `key`, and `TestRun` in `internal/export` the notes of an export.

## Pros and Cons of the Options

### Refuse it as a key, as a unique index that is not valid is refused

- Good, because one rule holds for the index of every key, the primary key included.
- Good, because no match rests on an index that keeps no two rows apart, whatever another session writes after the plan.
- Bad, because a table whose rows are unique today, and whose only key is such a primary key, cannot be planned.

### Accept it, and refuse a plan that finds two stored rows for one key

- Good, because a table whose stored rows are unique can be planned.
- Bad, because the check holds only for the rows that the plan read: the index keeps no two rows apart, so another session can insert a second row with the same key before the apply writes, and the apply would write one declared row into both or stop on its counts.
- Bad, because it makes the primary key an exception to the rule that ADR-0023 gives for a unique index.

### Exempt a tree that holds a foreign partition

- Good, because a tree with a foreign partition can be planned and applied as a whole, as before, and ADR-0084 keeps its cases.
- Bad, because the fault stays there: an apply writes one declared row into two rows of the foreign partition, and commits with exit status 0.
- Bad, because nothing else sees the fault: the database counts no write in a foreign table, so the counts of ADR-0084 let it through.
- Bad, because the index of such a key never becomes valid, so the exemption holds for good, not until a step is taken.

### Leave it

- Good, because nothing changes.
- Bad, because an apply goes on writing one declared row into two stored rows, and commits.

## More Information

- [ALTER TABLE](https://www.postgresql.org/docs/current/sql-altertable.html) and [ALTER INDEX](https://www.postgresql.org/docs/current/sql-alterindex.html), for `ONLY` and `ATTACH PARTITION`
- [Partition maintenance](https://www.postgresql.org/docs/current/ddl-partitioning.html#DDL-PARTITIONING-DECLARATIVE-MAINTENANCE), for an index that `ON ONLY` creates and the partitions attach to
- [pg_index](https://www.postgresql.org/docs/current/catalog-pg-index.html), for `indisvalid`
- The reference for users: [docs/reference/declaration.md](../reference/declaration.md#a-key-that-cannot-match-rows), [docs/reference/export.md](../reference/export.md#a-table-without-a-primary-key), and [docs/reference/apply.md](../reference/apply.md#known-limits)
