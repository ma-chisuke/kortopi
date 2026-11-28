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
- Two tables whose rows can never reference each other through a key, as two partitions that the key keeps apart, are not linked by it.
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
- A partition that held a key of its own before it was attached, which PostgreSQL then took as its copy of an equal key of the partitioned table, keeps the name of its key. That copy is not read either: the key of the partitioned table orders the partition, and a write that it refuses names the copy, as PostgreSQL does. A key of the partition that differs, as in its deferrability, stays a key of its own, beside a copy that PostgreSQL makes under another name, and orders the partition as any key does. Two such keys can have one name, between the same two tables: the keys are sorted by the table that defines them too, last, so that their order does not depend on the order in which the catalogs return them.
- A table that inherits from another, without being a partition, links only itself: PostgreSQL does not pass a foreign key on through inheritance.
- A key `NOT ENFORCED` is one by its definition, and orders nothing (ADR-0049). PostgreSQL 18 makes the copies of such a key `NOT ENFORCED` too, and refuses a key of a partitioned table whose enforcement differs from that of an equal key that a partition holds, which it would take as its copy. A key `NOT VALID` orders as any key, also on a partitioned table, which PostgreSQL 18 allows and PostgreSQL 15 to 17 refuse.

A partitioned table that references itself:

- Its key links each pair of its declared partitions, both ways, where a row of one partition can reference a row of another. Two such partitions with rows to write are a cycle: the key is deferred when it is `DEFERRABLE`, and the apply stops before any write when it is not, as for any cycle (ADR-0026).
- A key keeps two declared partitions apart when, at the partitioned table where their trees part, the lowest that holds both, it maps each column of the partition key to itself: the referencing column and the referenced column have the name of the column of the partition key, at the same place of the key. A row and the row that it references then have equal values there, by the equality of the key. PostgreSQL places the rows by the comparison of the operator class of the partition key, of B-tree for a list or a range, or by its hash for a hash. Where that comparison or hash agrees with the equality, as for the default operator class of the type under a deterministic collation, it routes both rows to the same partition below that table, and a row of one of the two partitions never references a row of the other. The apply leaves such a pair out: a table of each tenant, whose key holds the tenant, writes its declared partitions in the order of their names, and defers nothing.
- Equal values by the equality of the key need not go to the same partition otherwise. The family of `text_pattern_ops` holds `=` of `text` at the strategy of equality, which compares by the collation, while its comparison compares bytes: under a collation that holds `'A'` and `'a'` equal, a partition for `'A'` and one for `'a'` hold rows that reference each other, as `TestApplyOrderOfDeclaredPartitions` shows on PostgreSQL 15 to 18. `bpchar_pattern_ops` and `varchar_pattern_ops` are the same.
- Only that table decides: below it, the two partitions are in different trees already, and above it, they are in the same. The kinds of partitioning do not matter, a list, a range, or a hash, with or without a default partition, since equal values by that comparison go to the same partition under each, and neither do the partition keys of the levels below, by other columns.
- The pair is kept wherever the inference is not certain:
  - a column of the partition key that is an expression;
  - a column of the partition key that the key does not map to itself;
  - a collation of the partition key that differs from that of the column, or a column on either side of the key with another collation: the key compares with the collation of the column, and PostgreSQL routes with that of the partition key, so two values that the key holds equal could go to different partitions;
  - an operator class of the partition key that is not the default one of its type for its method, whose comparison may differ from the equality of its family, as above;
  - a collation of the partition key that is not deterministic. The default classes compare by the collation, as their equality does, so this guard is likely redundant, but the apply cannot show that for every type, and keeps the pair;
  - an equality of the key that is not the equality of the operator family of the partition key, by which PostgreSQL routes the rows: of B-tree for a list or a range, of hash for a hash.
- PostgreSQL refuses a unique key on a partitioned table whose partition key is an expression, or has another collation than its column, which probes on PostgreSQL 15 to 18 showed, and no committed test holds. It asks such a key to hold every column of the partition key, with the equality of its operator family. So a partition key that is an expression, one of another collation than its column, and an equality of the key that the operator family lacks come only from a key between partitions that have unique keys of their own, under a partitioned table without one. A column that the key does not map to itself, an operator class that is not the default one, and a collation that is not deterministic come under a unique key of the partitioned table too. `TestForeignKeysOfATreeToItself` has a case of each.
- Declared as a whole, the partitioned table references itself, and needs nothing, as before (ADR-0026).

The deferral and the names:

- `SET CONSTRAINTS` names a key by its name in the schema of the table that defines it. PostgreSQL defers with it every constraint that it made from it, for the partitions on either side, at every depth, also in another schema: `TestDeferTheKeyOfAPartitionedTable` shows it on PostgreSQL 15 to 18, for a partition two levels down, a partition in another schema, a copy that a partition held before it was attached, and the check of a deletion on a partition of the referenced table.
- A key that links several pairs of declared tables is deferred once, and once it is deferred, it orders the deletions of none of its pairs.
- The check of the names before `SET CONSTRAINTS` looks in the schema of the table that defines the key, where `SET CONSTRAINTS` looks. A constraint of the same name in the schema of a declared partition, which `SET CONSTRAINTS` does not look in, is no obstacle.
- `SET CONSTRAINTS` needs `USAGE` on that schema, which can be another schema than that of the declared partition. The apply checks it with the names, before its first write, and stops without it:

  ```text
  kortopi: foreign key "rates_region_id_fkey" of table hidden.rates (for the rows of app.rates_low) cannot be deferred: SET CONSTRAINTS names it in schema "hidden", of the table that defines it, and the role "deployer" may not use that schema: grant the role USAGE on schema "hidden"
  kortopi: nothing was changed
  ```

  The plan as SQL names the key in the same schema, and does not check the privilege of the role that will run it.
- The messages name each key once, by the table that defines it, and, when that is not the declared table, say for the rows of which declared tables, each once, as in `"rates_region_id_fkey" of app.rates (for the rows of app.rates_low)`, or `"nodes_parent_id_fkey" of app.nodes (for the rows of app.nodes_1 and app.nodes_2)`. A cycle of one key says so: `through a foreign key that is not deferrable, ...: declare this foreign key DEFERRABLE`. PostgreSQL refuses `ALTER TABLE ... ALTER CONSTRAINT` on the copy that a partition holds, and makes the key `DEFERRABLE` for every partition when it alters the partitioned table, as `TestAlterTheKeyOfAPartitionedTable` shows on PostgreSQL 15 to 18, so the advice of the error of a cycle points at the key that can change.
- The error of a cycle, and the comment of the plan as SQL, said that no order of the tables can write their changes, and that some statements may fail whatever the order. Neither holds for rows that do not need each other, which the apply does not look at. They now say that the rows can need each other in turn, which no order of the tables can serve, and that some statements fail, whatever the order, when they do:

  ```text
  kortopi: tables app.rates_low and app.regions reference each other through foreign keys that are not deferrable, "rates_region_id_fkey" of app.rates (for the rows of app.rates_low) and "regions_rate_id_fkey" of app.regions, and tables app.rates_low and app.regions have rows to write, so their rows can need each other in turn, which no order of these tables can serve: declare one of these foreign keys DEFERRABLE
  ```

What stays as it is:

- The plan as SQL follows the apply: the same order, the same `SET CONSTRAINTS`, and the same comments of a cycle (ADR-0029, ADR-0049).
- The error of a write that a key refuses is that of PostgreSQL, which names the partition that holds the row and its copy of the key. Before its first write, an apply reads every copy of every key that the declared tables and their partitions hold, by that table and that name, for the error of a write after another session rewrote the referenced table (ADR-0047), and for a key that another session made enforced (ADR-0049); nothing of that changes. With the order right, the advice of a row that refers to a row that does not exist, to declare the referenced row, is true again.
- The walk of the deletions and the check after them follow the trees of partitions as before (ADR-0039, ADR-0048).

What this refines:

- ADR-0017: "kortopi reads the foreign keys between the tables from the catalog of the target database." Those are the keys that link the declared tables through their trees of partitions, as above.
- ADR-0026: "A foreign key from a table to itself does not order the tables, and it is not deferred." It holds for a table declared as a whole; the key of a partitioned table to itself links its declared partitions, each a table of the run, but those that it keeps apart. "SET CONSTRAINTS ... can fail on an unrelated constraint of the same name": in the schema of the table that defines the key. "`--schema` narrows the run ... A foreign key to a table outside the run does not affect the order": a partitioned table outside the run whose key a declared partition of the run holds orders the partition through that key.
- ADR-0029, on a cycle that an apply refuses: the comment "says that some statements may fail on those keys whatever the order". It says that they fail, whatever the order, when the rows of the tables need each other in turn, and names each key once.
- ADR-0049 quotes the error of a cycle as it was; the error now reads as above.

### Consequences

- Good, because the apply of issue 71 commits.
- Good, because a key to a partitioned table orders the inserts and updates of its declared partitions, and a key that a partition defines those of its declared partitioned table. The deletions of such tables came in the right order already, through the walk of the deletions (ADR-0039), which followed these keys; `TestApplyOrderOfADeclaredPartitionCommand` keeps a deletion of issue 71 as a guard of that.
- Good, because a cycle through a key of a partitioned table is deferred, or refused before any write with an error that names the key that can change, where an apply failed on the key in the middle of its writes, with advice that did not hold.
- Good, because a table of each tenant, whose key keeps its partitions apart, needs neither a deferral nor a change.
- Bad, because an apply that committed can now stop before any write, and changes nothing:
  - two declared partitions of a partitioned table that references itself through a key that is not deferrable, and that does not keep them apart, when both have rows to write;
  - a declared partition and a table that reference each other through keys that are not deferrable, when both have rows to write;
  - a declared partitioned table and a table that reference each other, one way through a key that a partition of the partitioned table defines, both not deferrable, when both have rows to write;
  - a cycle through a deferrable key of a partitioned table, when the role may not use the schema of the partitioned table, which `SET CONSTRAINTS` names;
  - a cycle through a deferrable key of a partitioned table, when another table in the schema of the partitioned table has a constraint of the same name that is not deferrable.

  The order of the names wrote the first three before, and committed when the rows happened to fit it, and the last two deferred nothing then. Make the key `DEFERRABLE`, on the partitioned table, declare the partitioned table as a whole, grant the role `USAGE` on the schema of the partitioned table, or rename one of the two constraints.
- Bad, because the error of a cycle reads otherwise, also for tables without partitions, which a tool that matches its text sees.
- Bad, because a key links every declared partition of a tree, also one that holds no row that it reaches, but where it keeps two partitions apart by their partition key as above, so the order and its cycles can be stricter than the rows need: a key of a tree to another tree, or one that maps the partition key otherwise, links all the declared partitions of both.
- Bad, because the query of the order walks the trees of partitions of the declared tables in the catalogs, up and down, and reads the partition keys where two declared partitions of one tree meet, which costs a little more than one lookup of the keys.

### Confirmation

- Unit tests in `internal/apply`: `TestOrderOfKeysOfPartitions`, for the order of a partition by the key of its partitioned table, a key deferred once for every pair of partitions that it links, the names of the error of a cycle, each key once, of one key and of several, and two keys of one name that two tables define, in one order whatever the order of the input; `TestDeletionOrder`, for a key of a partition, which orders deletions that the reverse of the writes would not, and a deferred key that orders no pair of its tables; `TestWrite` in `internal/script`, for the comment of a cycle, of several keys and of one.
- Integration tests against PostgreSQL 15 to 18 in `make check-all`, in `internal/postgres`:
  - `TestForeignKeysThroughPartitions`: the keys of a partition two levels down, of one in another schema, and of one that held its key before it was attached; a key to a partitioned table whose partitions are declared, on either side and in another schema; a key that a partition defines, with its partitioned table declared; a partitioned table that references itself; the partitioned tables themselves, whose keys are as before; tables that inherit and tables that others inherit from, on either side, which link nothing; and a key `NOT VALID` of a partition, and, on PostgreSQL 18, keys `NOT ENFORCED` and `NOT VALID` of a partitioned table, whose copies are `NOT ENFORCED` too;
  - `TestApplyOrderOfDeclaredPartitions`: issue 71, with a partition in another schema too; a cycle through the key of the partitioned table, deferred and not deferrable; a constraint of the same name in the schema of the partitioned table, which stops the apply and the plan as SQL, and in the schema of the partition, which does not; a key to a partitioned table whose partition is declared, with inserts and deletions; a partitioned table that references itself, deferred, not deferrable, and with one partition to write; a table of each tenant whose key keeps its partitions apart, also with a deferrable key, written in the order of the names and with no `SET CONSTRAINTS`; two partitions by `text_pattern_ops` under a collation that is not deterministic, whose rows reference each other, written against the order of the names; and, on PostgreSQL 18, a cycle through a key `NOT ENFORCED`. Each case checks the plan as SQL too;
  - `TestForeignKeysOfATreeToItself`: the pairs of partitions that a key keeps apart, under a list with a default partition and a level below by another column, and under a hash; and the pairs that it keeps, for two partitions below the lowest partitioned table above both, whose partition key the key does not map to itself, which a rule that read a higher table would leave out, a key that maps another column to a column of the partition key, one that swaps that column with another, a partition key that is an expression, one of another collation than its column, one of the default class of the records whose operator family lacks the equality `*=` of a unique index of `record_image_ops`, one of `text_pattern_ops` under a deterministic collation, one of the default class under a collation that is not deterministic, and ones of `text_pattern_ops` and `bpchar_pattern_ops` under such a collation;
  - `TestDeferTheKeyOfAPartitionedTable`: `SET CONSTRAINTS` of the name of the key in the schema of the table that defines it defers its copies, which the writes of each case would break at the end of each statement without it, also for a partition in another schema that held its key under its own name, where naming the key in the schema of the partition finds no constraint;
  - `TestDeferNeedsUsageOnTheSchemaOfTheKey`: a deferral of the key of a partitioned table in a schema that the role may not use, which stops before any write, and with `USAGE`, which commits;
  - `TestAlterTheKeyOfAPartitionedTable`: `ALTER CONSTRAINT` refused on the copy of a partition, and on the partitioned table making every copy `DEFERRABLE`;
  - `TestWriteThatTheKeyOfAPartitionedTableRefuses`: the error of a write that the key refuses on a declared partition, with its advice, and after another session rewrote the referenced table.
- In `cmd/kortopi`, `TestApplyOrderOfADeclaredPartitionCommand` runs issue 71 through the command against each version: the plan as SQL, the apply, and an apply that deletes the rows again, which the walk of the deletions orders, as a guard.

## Pros and Cons of the Options

### Read each key where it is defined, and link the declared tables of the trees on either side

- Good, because every key that PostgreSQL checks on the rows of a declared table orders it, in both directions of every tree, each key once.
- Good, because the name that it gives a key is the one that `SET CONSTRAINTS` defers as a whole and that `ALTER CONSTRAINT` can change.
- Bad, because it links whole trees, and not the partitions that the rows reach, but the pairs that a key keeps apart by the partition key.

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
