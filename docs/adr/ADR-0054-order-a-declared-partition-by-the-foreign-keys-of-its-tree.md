---
status: accepted
date: 2026-11-28
---

# ADR-0054: Order a declared partition by the foreign keys of its tree

## Context and Problem Statement

An apply writes the tables of a run in the order of the foreign keys between them, which it reads from the catalogs: a referenced table comes before the tables that reference it, and deletions run the other way (ADR-0017, ADR-0026).
It defers the keys of a cycle that are `DEFERRABLE`, by their names, with `SET CONSTRAINTS` (ADR-0026), and leaves out the keys `NOT ENFORCED` (ADR-0049).

A declared table can be a partition, or a partitioned table, and the rows of a partition are rows of the partitioned tables above it.
A declaration holds a partition, or a partitioned table above it, but not both (ADR-0031).
PostgreSQL defines a foreign key on one table, and makes copies of it, rows of `pg_constraint` with a parent constraint, for the partitions on either side: one for each partition of the referencing table, which checks its rows, and one for each partition of the referenced table, which holds the action of the key there.
The query of the order read only the keys that a table defines itself, without a parent constraint.

Issue 71 shows the result.
`app.rates` is partitioned, its partition `app.rates_low` is declared, and the key of `app.rates` references the declared `app.regions`:

```sql
CREATE TABLE app.regions (id integer PRIMARY KEY);
CREATE TABLE app.rates (id integer PRIMARY KEY, region_id integer) PARTITION BY RANGE (id);
CREATE TABLE app.rates_low PARTITION OF app.rates FOR VALUES FROM (0) TO (100);
ALTER TABLE app.rates ADD CONSTRAINT rates_region_id_fkey FOREIGN KEY (region_id) REFERENCES app.regions;
```

The apply found no key between the two declared tables, wrote them in the order of their names, inserted the rate before its region, and stopped on the key, with the advice to declare a row that the declaration holds:

```text
kortopi: insert into table app.rates_low: insert or update on table "rates_low" violates foreign key constraint "rates_region_id_fkey" (detail: Key (region_id)=(7) is not present in table "regions".) (constraint: rates_region_id_fkey): a row refers to a row that does not exist: declare the referenced row too, or correct the reference
kortopi: nothing was changed
```

A key to a partitioned table whose partition is declared, a key that a partition defines with its partitioned table declared, and a partitioned table that references itself, with two of its partitions declared, were left out in the same way.
The walk of the deletions follows the keys through the trees of partitions on either side already (ADR-0039), and the errors of the writes read every copy of a key (ADR-0047).

Which foreign keys order a declared partition, and which name does an apply defer, check, and print for such a key?

## Decision Drivers

- The order exists because PostgreSQL checks the keys (ADR-0017): a key that PostgreSQL checks on the rows of a declared table orders that table, whatever table defines it.
- Each key counts once, however many copies PostgreSQL made of it.
- A deferral defers everything that PostgreSQL checks for the key, on either side, and the check of the names before it looks where `SET CONSTRAINTS` looks.
- A message names a key by what the user can change.
- The plan as SQL writes in the order of an apply, and defers what an apply defers (ADR-0029).
- For tables without partitions, nothing changes.

## Considered Options

- Read each key where it is defined, and link the declared tables of the trees on either side
- Read every row of `pg_constraint` between the declared tables, the copies too
- Refuse a declared partition whose tree has foreign keys, and ask to declare the partitioned table
- Keep the order, and say in the reference that a declared partition is not ordered by the keys of its partitioned table

## Decision Outcome

Chosen option: "Read each key where it is defined, and link the declared tables of the trees on either side", because it orders a declared table by every key that PostgreSQL checks on its rows, in both directions of every tree, counts each key once, and names the constraint that the user can change and that `SET CONSTRAINTS` defers as a whole.
It refines ADR-0017 and ADR-0026, as the last rules say.

The rules are as follows.

The keys of the declared tables:

- A foreign key links two declared tables when the table that defines it is the first table, a partitioned table above it, or a partition below it, at any depth, and the table that it references is the second table, a partitioned table above it, or a partition below it. The rows of each such pair can be checked against each other, so the pair is one key of the order.
- Each key is read once, where it is defined, without a parent constraint, and gives one key of the order for each pair of declared tables that it links. The copies that PostgreSQL makes for the partitions are not read for the order: a copy on a partition of the referencing table references the table that the key references, not its partitions, so a declared partition on each side would have no copy that links them, and a key that a partition defines would not link its declared partitioned table.
- So a declared partition is ordered by the keys of its partitioned tables at every depth, in any schema, and by those of its own partitions; a declared partitioned table by those of its partitions; and a table that references a partitioned table comes after each declared partition of it.
- A partition that held a key of its own before it was attached, which PostgreSQL then took as its copy of an equal key of the partitioned table, keeps the name of its key. That copy is not read either: the key of the partitioned table orders the partition, and a write that it refuses names the copy, as PostgreSQL does.
- A table that inherits from another, without being a partition, links only itself: PostgreSQL does not pass a foreign key on through inheritance.
- A key `NOT ENFORCED` is one by its definition, and orders nothing (ADR-0049). PostgreSQL 18 makes the copies of such a key `NOT ENFORCED` too, and refuses a key of a partitioned table whose enforcement differs from that of an equal key that a partition holds, which it would take as its copy. A key `NOT VALID` orders as any key, also on a partitioned table, which PostgreSQL 18 allows and PostgreSQL 15 to 17 refuse.

A partitioned table that references itself:

- Its key links each pair of its declared partitions, both ways, since a row of one partition can reference a row of another. Two such partitions with rows to write are a cycle: the key is deferred when it is `DEFERRABLE`, and the apply stops before any write when it is not, as for any cycle (ADR-0026).
- Declared as a whole, the partitioned table references itself, and needs nothing, as before (ADR-0026).

The deferral and the names:

- `SET CONSTRAINTS` names a key by its name in the schema of the table that defines it. PostgreSQL defers with it every constraint that it made from it, for the partitions on either side, at every depth, also in another schema: `TestDeferTheKeyOfAPartitionedTable` shows it on PostgreSQL 15 to 18, for a partition two levels down, a partition in another schema, a copy that a partition held before it was attached, and the check of a deletion on a partition of the referenced table.
- A key that links several pairs of declared tables is deferred once, and once it is deferred, it orders the deletions of none of its pairs.
- The check of the names before `SET CONSTRAINTS` looks in the schema of the table that defines the key, where `SET CONSTRAINTS` looks. A constraint of the same name in the schema of a declared partition, which `SET CONSTRAINTS` does not look in, is no obstacle.
- The messages name a key by the table that defines it, and, when that is not the declared table, say for the rows of which declared table, as in `"rates_region_id_fkey" of app.rates (for the rows of app.rates_low)`. PostgreSQL refuses `ALTER TABLE ... ALTER CONSTRAINT` on the copy that a partition holds, and makes the key `DEFERRABLE` for every partition when it alters the partitioned table, as `TestAlterTheKeyOfAPartitionedTable` shows on PostgreSQL 15 to 18, so the advice of the error of a cycle points at the key that can change.

What stays as it is:

- The plan as SQL follows the apply: the same order, the same `SET CONSTRAINTS`, and the same comments of a cycle (ADR-0029, ADR-0049).
- The error of a write that a key refuses is that of PostgreSQL, which names the partition that holds the row and its copy of the key. Before its first write, an apply reads every copy of every key that the declared tables and their partitions hold, by that table and that name, for the error of a write after another session rewrote the referenced table (ADR-0047), and for a key that another session made enforced (ADR-0049); nothing of that changes. With the order right, the advice of a row that refers to a row that does not exist, to declare the referenced row, is true again.
- The walk of the deletions and the check after them follow the trees of partitions as before (ADR-0039, ADR-0048).

What this refines:

- ADR-0017: "kortopi reads the foreign keys between the tables from the catalog of the target database." Those are the keys that link the declared tables through their trees of partitions, as above.
- ADR-0026: "A foreign key from a table to itself does not order the tables, and it is not deferred." It holds for a table declared as a whole; the key of a partitioned table to itself links its declared partitions, each a table of the run. "SET CONSTRAINTS ... can fail on an unrelated constraint of the same name": in the schema of the table that defines the key.

### Consequences

- Good, because the apply of issue 71 commits, and the deletions of a declared partition come before those of the table that it references.
- Good, because a key to a partitioned table orders its declared partitions, and a key that a partition defines orders its declared partitioned table, which the walk of the deletions already followed.
- Good, because a cycle through a key of a partitioned table is deferred, or refused before any write with an error that names the key that can change, where an apply failed on the key in the middle of its writes, with advice that did not hold.
- Bad, because an apply that committed can now stop before any write: two declared partitions of a partitioned table that references itself through a key that is not deferrable, and a declared partition and a table that reference each other through keys that are not deferrable, when two of their tables have rows to write. The order of the names wrote them before, and committed when the rows happened to fit it. Make the key `DEFERRABLE`, on the partitioned table, or declare the partitioned table as a whole, which references itself.
- Bad, because a key links every declared partition of a tree, also one that holds no row that it reaches, so the order and its cycles can be stricter than the rows need.
- Bad, because the query of the order walks the trees of partitions of the declared tables in the catalogs, up and down, which costs a little more than one lookup of the keys.

### Confirmation

- Unit tests in `internal/apply`: `TestOrderOfKeysOfPartitions`, for the order of a partition by the key of its partitioned table, a key deferred once for every pair of partitions that it links, and the names of the error of a cycle; `TestDeletionOrder`, for a key of a partition and a deferred key that orders no pair of its tables.
- Integration tests against PostgreSQL 15 to 18 in `make check-all`, in `internal/postgres`:
  - `TestForeignKeysThroughPartitions`: the keys of a partition two levels down, of one in another schema, and of one that held its key before it was attached; a key to a partitioned table whose partitions are declared, on either side and in another schema; a key that a partition defines, with its partitioned table declared; a partitioned table that references itself; the partitioned tables themselves, whose keys are as before; and a key `NOT VALID` of a partition, and, on PostgreSQL 18, keys `NOT ENFORCED` and `NOT VALID` of a partitioned table, whose copies are `NOT ENFORCED` too;
  - `TestApplyOrderOfDeclaredPartitions`: issue 71, with a partition in another schema too; a cycle through the key of the partitioned table, deferred and not deferrable; a constraint of the same name in the schema of the partitioned table, which stops the apply and the plan as SQL, and in the schema of the partition, which does not; a key to a partitioned table whose partition is declared, with inserts and deletions; a partitioned table that references itself, deferred, not deferrable, and with one partition to write; and, on PostgreSQL 18, a cycle through a key `NOT ENFORCED`. Each case checks the plan as SQL too;
  - `TestDeferTheKeyOfAPartitionedTable`: `SET CONSTRAINTS` of the name of the key in the schema of the table that defines it defers its copies, which the writes of each case would break at the end of each statement without it;
  - `TestAlterTheKeyOfAPartitionedTable`: `ALTER CONSTRAINT` refused on the copy of a partition, and on the partitioned table making every copy `DEFERRABLE`;
  - `TestWriteThatTheKeyOfAPartitionedTableRefuses`: the error of a write that the key refuses on a declared partition, with its advice, and after another session rewrote the referenced table.
- In `cmd/kortopi`, `TestApplyOrderOfADeclaredPartitionCommand` runs issue 71 through the command against each version: the plan as SQL, the apply, and an apply that deletes the rows again.

## Pros and Cons of the Options

### Read each key where it is defined, and link the declared tables of the trees on either side

- Good, because every key that PostgreSQL checks on the rows of a declared table orders it, in both directions of every tree, each key once.
- Good, because the name that it gives a key is the one that `SET CONSTRAINTS` defers as a whole and that `ALTER CONSTRAINT` can change.
- Bad, because it links whole trees, and not the partitions that the rows reach.

### Read every row of `pg_constraint` between the declared tables, the copies too

- Good, because it is the query of the order without its filter.
- Bad, because a declared partition on each side has no copy that links them: PostgreSQL makes the copy of a referencing partition reference the partitioned table, and the copies of the referenced partitions for the referencing table that defines the key.
- Bad, because a key that a partition defines would not order its declared partitioned table.
- Bad, because a key would come once for each copy, the copies of the referenced partitions under names of their own that differ between versions, such as `sites_zone_id_fkey1` or `sites_zone_id_fkey_1`, and deferring such a copy alone leaves the check of the referencing rows at the end of each statement, since the copy holds only the action of the key on its partition.

### Refuse a declared partition whose tree has foreign keys, and ask to declare the partitioned table

- Good, because the order would stay as simple as it is.
- Bad, because a team that keeps the rows of one partition apart, as a declaration may (ADR-0031), could not apply them at all.

### Keep the order, and say in the reference that a declared partition is not ordered by the keys of its partitioned table

- Good, because nothing would change.
- Bad, because the apply of issue 71 would keep failing, with advice that does not hold, where an order exists.

## More Information

- [Partitioning](https://www.postgresql.org/docs/current/ddl-partitioning.html), for the foreign keys of partitioned tables
- [`SET CONSTRAINTS`](https://www.postgresql.org/docs/current/sql-set-constraints.html), which names a constraint by its schema and its name
- The reference for users: [docs/reference/apply.md](../reference/apply.md#foreign-keys-and-cycles)
