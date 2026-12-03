---
status: accepted
date: 2026-12-04
---

# ADR-0063: Stop an apply whose deletions drop, rename, or move a relation that they can reach

## Context and Problem Statement

An apply that deletes rows checks, after its deletions and before its commit, what its transaction did: it compares the schema of the tables that the deletions reach with the newest catalogs (ADR-0048), and it reads the counts of the transaction by relation, with each tree of partitions taken whole (ADR-0039, ADR-0053).
Two reports show what a trigger of the deletions can do out of sight of both.

In the first, a declared partition `app.orders_eu` of mode `sync` loses its row, and a trigger of its deletion drops `app.orders_us`, another partition of the same tree:

```sql
CREATE TABLE app.orders (id integer, region text, PRIMARY KEY (id, region)) PARTITION BY LIST (region);
CREATE TABLE app.orders_eu PARTITION OF app.orders FOR VALUES IN ('eu');
CREATE TABLE app.orders_us PARTITION OF app.orders FOR VALUES IN ('us');
CREATE FUNCTION app.drop_us() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  DROP TABLE app.orders_us;
  RETURN NULL;
END $$;
CREATE TRIGGER orders_eu_drop_us AFTER DELETE ON app.orders_eu FOR EACH STATEMENT EXECUTE FUNCTION app.drop_us();
```

The apply commits with exit status 0 and says `1 deleted`, and the two rows of `app.orders_us` are gone with the partition. `--max-delete 1` lets it pass, since the limit counts the row of the plan alone.
When the transaction wrote `app.orders_us` before its first deletion, the same trigger stops the apply.
ADR-0053 names this a known limit: "A relation that the transaction had not written before the first deletion leaves no counts to miss".
Neither check sees the partition:

- The comparison of the schema reads the tables of the walk, with rows to delete or the referencing table of a foreign key that the walk met, and their partitions below them. A declared partition has none below it, and its partitioned table is not a table of the walk, so `app.orders_us` is not among the tables that it reads.
- The counts take the tree of `app.orders` whole, but they hold only the relations that the transaction has counts for in `pg_stat_xact_user_tables`. `app.orders_us` had none at the first deletion, a `DROP` counts no deleted row, and after the drop the query of the counts, which joins `pg_class`, no longer finds the relation. So nothing compares it.

In the second, a trigger of the deletions renames a table that they reach, or moves it to another schema.
For `app.orders`, the referencing table of a foreign key to the declared table `app.plans` whose rows the deletion does not reach, the apply commits with exit status 0, and the commit keeps the rename: after it, no table is named `app.orders`, as after a `DROP`, which stops the apply.
The comparison of the schema and the counts identify a table by its OID, which a rename and a move keep, so neither sees it.
For the declared table `app.plans` itself, the comparison before the commit (ADR-0042) reads the table by its name, and fails with `relation "app.plans" does not exist`, which names neither the rename nor the trigger.

How does an apply find, after its deletions, a relation that they can reach and that its own transaction dropped, renamed, or moved, whether or not the transaction had written it?

## Decision Drivers

- An apply never commits a state that its output did not announce (ADR-0039): rows that no plan showed do not go, and neither does the name of a table that the deletions reach.
- When in doubt, the apply stops before its commit.
- The guards count the whole effect of the deletions, however deep it spreads (ADR-0039), and a tree of partitions counts whole (ADR-0053).
- A change that another session made after the snapshot stays the error of the comparison of the schema (ADR-0048). A change that the transaction of the apply made itself is named as such, with the trigger to look for.
- No new privilege, and no object in the database (ADR-0010).

## Considered Options

- Read the relations that the deletions can reach, with their names, before the first deletion, and again after the deletions, in the transaction of the apply
- Widen the comparison of the schema to the whole trees and the tables of `allow_unplanned_changes`, and compare the names of the tables there
- Count every relation of the trees from the first deletion, with counts of zero for a relation that has none
- Keep the known limit, and say in the reference that a trigger of the deletions must not drop, rename, or move such a relation

## Decision Outcome

Chosen option: "Read the relations that the deletions can reach, with their names, before the first deletion, and again after the deletions, in the transaction of the apply", because two reads of the catalogs in the snapshot of the apply find every drop, rename, and move that its own transaction made among those relations, whether or not it had written them, and tell it from a change of another session in the way that ADR-0053 does for a dropped table of the walk.
It refines ADR-0048 and ADR-0053, as the last rules say.

The rules are as follows.

The relations that the deletions can reach:

- the tables of the walk: the tables with rows to delete, and the referencing table of every foreign key that the last walk of the deletions met, at every level and under every action (ADR-0048);
- every relation of the tree of partitions of each, from the partitioned table at the top of the tree down to the partitions at every depth: also the partitions that the deletions do not touch, and those that the transaction had not written before the first deletion;
- every table and materialized view that `allow_unplanned_changes` names and that the plan found, with its partitions at every depth.

When:

- Before the first deletion, after the inserts, the updates, and the second walk of the effect (ADR-0039), the apply reads these relations in its transaction: their OIDs, schemas, and names, and the partitioned table above each, from `pg_inherits`, `pg_class`, and `pg_namespace`.
- After the deletions, and after the constraints deferred to the commit have run (ADR-0048), it reads them again by their OIDs, in its transaction. This check comes first among the checks after the deletions: before the comparison of the schema, the check of the rows, and the counts.
- Both reads are queries of the catalogs, which every role may read, with no function that reads the system cache. The apply creates nothing for them.

How the apply tells its own transaction from another session:

- Both reads see the snapshot of the apply, with what its transaction did itself. The snapshot keeps the row of `pg_class` that another session drops or changes after it, as ADR-0053 has it for a table of the walk that another session drops.
- So a relation that the second read does not find is one that the transaction of the apply dropped, and a relation whose schema or name differs between the reads is one that it renamed or moved.
- This is the method of ADR-0053, without the second connection: the first read gives the name before the drop, which ADR-0053 takes from the newest catalogs.

What stops the apply:

- A relation that is gone stops the apply before its commit, with the error that ADR-0053 gives a dropped relation. A table of the walk, or a partition below one, is a table whose schema the comparison reads:

  ```text
  kortopi: table app.orders, whose schema decides what the deletions do, is gone from the transaction of the apply: a trigger, a rule, or a constraint trigger deferred to the commit dropped it while the apply ran, so nothing was written: find the trigger, the rule, or the constraint trigger that drops table app.orders, on that table or on another, and change it
  kortopi: nothing was changed
  ```

  Any other relation of the set is one whose counts the apply reads, by the partitioned table at the top of its tree, or for the setting:

  ```text
  kortopi: table app.orders_us, whose counts the apply reads after the deletions, is gone from the transaction of the apply: a trigger, a rule, or a constraint trigger deferred to the commit dropped it while the apply ran, so the apply cannot tell what the transaction did there, and nothing was written: find the trigger, the rule, or the constraint trigger that drops table app.orders_us, on that table or on another, and change it
  kortopi: nothing was changed
  ```

  A materialized view is named as one: `materialized view app.plan_list, whose counts ...`.
- A relation whose schema or name differs stops the apply before its commit, with an error that gives both names, says what the trigger, the rule, or the constraint trigger did, and says what to look for:

  ```text
  kortopi: table app.orders, whose schema decides what the deletions do, is named app.orders_old in the transaction of the apply: a trigger, a rule, or a constraint trigger deferred to the commit renamed it while the apply ran, so nothing was written: find the trigger, the rule, or the constraint trigger that renames table app.orders, on that table or on another, and change it
  kortopi: nothing was changed
  ```

  A move says `moved it to another schema` and `moves table app.orders to another schema`, and a rename together with a move says `renamed it and moved it to another schema` and `renames table app.orders and moves it to another schema`.
  The words before `is named` are those of a drop: `whose schema decides what the deletions do` for a table of the walk or a partition below one, `whose counts the apply reads after the deletions` for any other relation.
- A relation that is gone comes before one that has another name. When a dropped partitioned table takes its partitions with it, the error names the highest relation of the tree that is gone. Among several, it names the first by schema and name, and every relation by its name before the first deletion.
- A declared table with rows to delete is a table of the walk, so a trigger of its deletion that renames it or moves it stops the apply here, before the comparison before the commit, which would not find it by its name.
- `--max-delete` changes nothing of this: the check stops the apply whatever the limit.

Constraint triggers deferred to the commit:

- They run before the second read, as they run before the comparison of the schema (ADR-0048): those of the deletions, and those of the inserts and the updates of the apply. A drop, a rename, or a move that such a trigger makes is found as one that a trigger makes during the deletions. No deferred constraint and no deferred trigger is left for the commit, as ADR-0048 has it, so nothing that runs after the check can make one.

What still gets through:

- A relation that the deletions cannot reach: outside the trees of the tables of the walk, and not named by `allow_unplanned_changes`, such as a log of the deletions. A trigger may drop, rename, or move it, and the apply commits.
- A partition that a trigger of the deletions detaches: it keeps its name and its rows, so this check does not see it. Beside a declared partition, the apply commits. Below a table of the walk, the comparison of the schema names the detach as a change of another session, as before.
- A relation that the transaction creates or attaches during the deletions: the first read does not hold it.
- A drop, a rename, or a move before the first deletion, by a trigger of an insert or an update of the apply that is not deferred to the commit: the first read already sees the relation as that trigger left it.
- An apply without `--allow-delete`, or without rows to delete, runs no check after deletions, as before.
- This record does not change how the comparison of the schema names other changes that the transaction of the apply makes to the tables of the walk, such as the detach above.

This refines ADR-0053:

- In its rules: "That holds for the tables of the walk alone, a known limit. A partition of such a table, which the comparison finds through its partitioned table, is not told apart: a trigger that drops or detaches it stops the apply with the error that names another session, as before." A partition of a table of the walk that a trigger drops is now named as gone from the transaction of the apply. One that a trigger detaches still gets the error that names another session.
- "A relation of a tree that the deletions reach, or a table of the setting or one of its partitions, that the transaction wrote before the first deletion and that a trigger drops, and that the comparison does not name, has no counts left. The apply stops with an error of its own": the apply stops with the same error whether or not the transaction wrote the relation, at the check of this record, before the comparison of the schema.
- "A relation that the transaction had not written before the first deletion leaves no counts to miss, a known limit: a trigger that drops a partition outside the comparison, such as another partition of the tree of a declared partition, drops its rows without a word, as before, and so does one that drops a table of the setting." The known limit ends: such a drop stops the apply.
- In its refinement of ADR-0048, "A table of the comparison that the transaction of the apply dropped itself is named first, as such": the check of this record names it, before the comparison, with the same error.

This refines ADR-0048:

- In "When": "It then compares the schema, and the rows and the counts of ADR-0039 after it". After the deferred constraints, the check of this record comes first, then the comparison of the schema.

### Consequences

- Good, because an apply no longer commits when a trigger of its deletions drops a partition of a tree that they reach, or a table of `allow_unplanned_changes`, that the transaction had not written: such a drop took rows that no plan showed, and that `--max-delete` did not count.
- Good, because a rename or a move of a relation that the deletions can reach, which no plan shows, stops the apply, and the error gives both names and the trigger to look for, also for the declared table, where the comparison before the commit gave the bare error of PostgreSQL.
- Good, because a partition of a table of the walk that a trigger drops is named as a drop of the transaction of the apply, no longer as a partition that another session attached.
- Good, because the check needs no second connection, no new privilege, and no object.
- Bad, because this is a breaking change. An apply with `--allow-delete` that committed before now stops before its commit, and changes nothing, when a trigger, a rule, or a constraint trigger deferred to the commit, while the deletions run:
  - drops a relation of a tree that the deletions reach and that the transaction had not written before the first deletion, such as another partition of the tree of a declared partition;
  - drops a table or a materialized view that `allow_unplanned_changes` names, or a partition of such a table, that the transaction had not written before the first deletion;
  - renames a table of the walk, a relation of their trees, or a table or a materialized view of the setting or one of its partitions, or moves it to another schema.

  An apply that stopped before stops with another error: when a trigger drops a partition of a table of the walk, which the error named as a partition that another session attached, and when a trigger of the deletion of a declared table renames it or moves it, where the comparison before the commit failed.
  What existing users do: change the trigger, the rule, or the constraint trigger, so that it drops, renames, and moves no such relation while the deletions of an apply run, or make that change in a statement of its own, before or after the apply.
- Bad, because an apply that deletes reads the catalogs twice more, once before its first deletion and once after its deletions: two queries over the relations of the trees and of the setting.
- Bad, because a partition that a trigger detaches is still not seen as a change of the transaction of the apply, as above.

### Confirmation

- Integration tests against PostgreSQL 15 to 18 in `make check-all`, in `internal/postgres`:
  - `TestApplyStopsOnRelationsThatTheDeletionsDropOrRename`, which compares every error whole, and the rows after each stop: a declared partition beside another partition, without a trigger, which commits; another partition of its tree that a trigger drops, also with `--max-delete 1`, that a constraint trigger deferred to the commit drops, of the deletion and of the insert of the apply, that a trigger renames, and that a trigger moves to another schema; the partitioned table above the declared partition, which a trigger renames; another partition that a trigger detaches, which commits; a partition of a table of the walk that a trigger drops, and one that a trigger detaches, which the comparison names as a change of another session; a table of the walk that a trigger drops, renames, moves, and both renames and moves; the declared table, which a trigger of its deletion renames, and moves; a table of `allow_unplanned_changes` that a trigger drops before the transaction writes it, and that a trigger renames; a partition of such a table that a trigger drops before the transaction writes it; a materialized view of the setting that a trigger drops; and a table that the deletions cannot reach, which a trigger renames, and the apply commits;
  - `TestApplyEffectOfInsertionsWhereTheDeletionsReach` keeps its cases, among them the drops of relations that the transaction had written before the first deletion, with the same errors.
- In `cmd/kortopi`, `TestApplyRelationsThatTheDeletionsDropOrRenameCommand` runs, against each version, the trigger that drops another partition of the tree of a declared partition, without and with `--max-delete 1`, the triggers that rename and move a referencing table and the declared table, with the plan, the whole error, and the rows and names after each stop, and a trigger that renames a table that the deletions cannot reach, which commits.
- `TestReachableChange`, a unit test in `make check`, holds the order of the errors and their words.

## Pros and Cons of the Options

### Read the relations that the deletions can reach, with their names, before the first deletion, and again after the deletions, in the transaction of the apply

- Good, because it covers a relation whether or not the transaction wrote it, and finds a rename and a move, which keep the OID.
- Good, because both reads see the snapshot of the apply, so a difference is a change of its own transaction, without the second connection.
- Bad, because it adds two queries to an apply that deletes.
- Bad, because a detach keeps the name, and stays out of its sight.

### Widen the comparison of the schema to the whole trees and the tables of `allow_unplanned_changes`, and compare the names of the tables there

- Good, because the comparison of the schema would hold every relation in one place.
- Bad, because the comparison reads the newest catalogs through the second connection, where a table that another session renamed after the snapshot differs too, so it would still need the names before the first deletion to tell whose change it is.
- Bad, because it would compare the foreign keys, the triggers, and the rules of every partition of the trees and of every table of the setting, which do not decide what the deletions do: a change that another session makes there would stop the apply.

### Count every relation of the trees from the first deletion, with counts of zero for a relation that has none

- Good, because it reuses the counts.
- Bad, because a rename and a move keep the counts, so it would find a drop alone.

### Keep the known limit, and say in the reference that a trigger of the deletions must not drop, rename, or move such a relation

- Good, because no apply that commits now would stop.
- Bad, because rows that no plan showed would still go without a word, and a declared table renamed by a trigger of its deletion would still give the bare error of PostgreSQL.

## More Information

- [pg_class](https://www.postgresql.org/docs/current/catalog-pg-class.html) and [pg_inherits](https://www.postgresql.org/docs/current/catalog-pg-inherits.html), which the reads query
- [Transaction Isolation](https://www.postgresql.org/docs/current/transaction-iso.html), for the snapshot of `REPEATABLE READ`
- The reference for users: [docs/reference/apply.md](../reference/apply.md#the-schema-changed-while-the-apply-ran)
