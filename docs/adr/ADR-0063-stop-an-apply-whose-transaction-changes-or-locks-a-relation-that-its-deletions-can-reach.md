---
status: accepted
date: 2026-12-04
---

# ADR-0063: Stop an apply whose transaction changes or locks a relation that its deletions can reach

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

A trigger of the deletions can change such a relation in other ways that neither check sees, as a review on PostgreSQL 18 showed:

- A `TRUNCATE` of `app.orders_us` commits with `1 deleted`, and the two rows are gone: the counts of a partition that the transaction had not written stay at zero, and a `TRUNCATE` counts no deleted row. A `TRUNCATE` of `app.orders` by a trigger of the deletion of a plan that its foreign key references commits too, and the order is gone.
- `ALTER TABLE app.orders DROP COLUMN note`, and `ALTER COLUMN amount TYPE integer USING 0`, commit: no count shows a value that a change of a column takes away or rewrites.
- A partition that a trigger detaches keeps its name and its rows: beside the declared partition, the apply commits. A table with a row that a trigger attaches to the tree of `app.orders` commits too, and its row shows in `app.orders`. The declared partition itself, detached by a constraint trigger deferred to the commit, stops the apply with an error of the counts of `app.orders`, which names no detach.
- A declared table that the deletions do not reach, renamed or dropped by a trigger of the deletions, stops the apply in the comparison before the commit with `relation "app.regions" does not exist`.
- A rename of the schema `app` changes the name of every table of the schema, which, by the names alone, looks like a move of each.

And two reads of the catalogs in the transaction of the apply do not see its snapshot alone.
A row that the transaction writes is a new version of the newest version of the row, which another session may have committed after the snapshot: a `GRANT` of the transaction on a table that another session renamed shows the new name, beside the version of the snapshot, which stays visible.
A drop of a table by the transaction, after another session replaced its row, as a `GRANT` does, leaves the version of the snapshot visible: the table is gone, and the catalogs of the snapshot still show it.
So the names of two reads can differ by a change of another session, and stay the same after a drop of the transaction.

How does an apply find, after its deletions, a relation that they can reach, or a declared table, that its own transaction dropped, renamed, moved, or changed in another way that the counts do not show, whether or not the transaction had written it, and tell it from a change of another session?

## Decision Drivers

- An apply never commits a state that its output did not announce (ADR-0039): rows that no plan showed do not go, and neither does the name of a table that the deletions reach.
- When in doubt, the apply stops before its commit. A stop on a change that a trigger makes in vain costs less than a commit of one that no plan showed.
- The guards count the whole effect of the deletions, however deep it spreads (ADR-0039), and a tree of partitions counts whole (ADR-0053).
- A change that another session made after the snapshot stays a change of another session, and its error says so (ADR-0048). A change that the transaction of the apply made itself is named as such, with the trigger to look for. Where the apply cannot tell which, its error says that too, and names neither.
- No new privilege, and no object in the database (ADR-0010).

## Considered Options

- Read the relations that the deletions can reach and the declared tables, with the versions of their rows in the catalogs, and the locks in `ACCESS EXCLUSIVE` mode of the transaction, before the first deletion and again after the deletions
- Read the names of the relations that the deletions can reach, before the first deletion and again after the deletions, in the transaction of the apply
- Widen the comparison of the schema to the whole trees and the tables of `allow_unplanned_changes`, and compare the names of the tables there
- Count every relation of the trees from the first deletion, with counts of zero for a relation that has none
- Keep the known limit, and say in the reference that a trigger of the deletions must not drop, rename, or move such a relation

## Decision Outcome

Chosen option: "Read the relations that the deletions can reach and the declared tables, with the versions of their rows in the catalogs, and the locks in `ACCESS EXCLUSIVE` mode of the transaction, before the first deletion and again after the deletions", because the rows of the catalogs that a transaction sees change between two reads only where it wrote them, and its locks show where it changed or locked a relation while the deletions ran, as `TRUNCATE` and most changes of the definition of a table do, also where the rows and the counts show nothing.
It refines ADR-0048 and ADR-0053, and corrects a sentence of ADR-0048, as the last rules say.

The rules are as follows.

The relations, the set of this record:

- the tables of the walk: the tables with rows to delete, and the referencing table of every foreign key that the last walk of the deletions met, at every level and under every action (ADR-0048);
- every relation of the tree of partitions of each, from the partitioned table at the top of the tree down to the partitions at every depth: also the partitions that the deletions do not touch, and those that the transaction had not written before the first deletion;
- every table and materialized view that `allow_unplanned_changes` names and that the plan found, with its partitions at every depth;
- every declared table of the run, with its partitions at every depth, which the comparison before the commit reads by their names.

A partition pending detach (ADR-0064) is a relation of its tree here, as the catalogs still hold it, although PostgreSQL leaves its rows out of the partitioned table. The check of ADR-0064 stops a run on such a partition below a declared table or a table that the walk reads, before the first deletion, but not on one that this set holds beside them: another partition of the tree of a table of the walk that is itself a partition, such as a declared partition with rows to delete, or a partition of a table of `allow_unplanned_changes` that is neither declared nor of the walk. The reads of this record follow `pg_inherits` whatever `inhdetachpending` says, and see such a partition alike before the first deletion and after the deletions, so it stops nothing by itself. A trigger cannot begin a detach with `CONCURRENTLY`, which runs in no transaction block; a trigger that finishes one with `ALTER TABLE ... DETACH PARTITION ... FINALIZE` removes the row of `pg_inherits`, and the apply stops as on a detach.

When:

- Before the first deletion, after the inserts, the updates, and the second walk of the effect (ADR-0039), the apply reads the set in its transaction, from `pg_inherits`, `pg_class`, and `pg_namespace`: the OID, the schema, and the name of each relation, the OID of its schema, the partitioned table above it, and the versions of the rows of the relation in `pg_class` and of its schema in `pg_namespace`, by `ctid` and `xmin`. It reads from `pg_locks` the relations and the schemas that its transaction holds a lock in `ACCESS EXCLUSIVE` mode on.
- After the deletions, and after the constraints deferred to the commit have run (ADR-0048), it reads the relations of the set again by their OIDs, the partitions of these relations that are not in the set, and the locks of its transaction. This check comes first among the checks after the deletions: before the comparison of the schema, the check of the rows, and the counts.
- The reads are queries of the catalogs and of `pg_locks`, which every role may read. Two functions read the system cache: `pg_table_is_visible`, which gives `NULL` for a relation that is gone, and `pg_identify_object_as_address`, which names a schema or a partitioned table whose row the snapshot does not show, both below. The apply creates nothing for them.

What the reads see:

- Both reads see the snapshot of the apply and what its transaction wrote. Another session can neither take away a version of a row that the snapshot shows nor add one, so the rows of the catalogs that the reads see differ between them only where the transaction wrote: a version of a row that the first read saw and the second does not is one that the transaction deleted or replaced, and a row of `pg_inherits` that only one read sees is one that it deleted or inserted.
- A row that the transaction writes can point to a row that the snapshot does not show at all, one that another session committed after the snapshot: a trigger moves a relation of the set into a schema that another session created, attaches a table of such a schema to a tree of the set, or attaches a relation of the set to a partitioned table that another session created. The reads keep such a relation, and take the name of the schema or of the partitioned table from the system cache, which holds the newest catalogs and what the transaction wrote. The partitioned table above a relation is read where the row of the relation says that it is a partition, `relispartition`, and not by the row of the partitioned table. A schema whose row the first read did not see has no version to compare in the second: its row counts as kept, so where its name differs between the reads, as the system cache can show a name that another session gave, the lock on the schema alone tells whose change it is, by the fifth and the sixth rules.
- Where another session replaced a row after the snapshot, and the transaction then replaced the version of the other session, the transaction sees two versions of the row: the one of the snapshot, and its own, which holds what the other session changed. The reads take the newest: the own version has no `xmax`, while the version of the snapshot holds the other session there, and the age of `xmin`, the transaction that wrote the version, comes next, for an own version that a block of the transaction replaced again and then rolled back.
- So a name that differs while the version of the first read is still there may come from another session. A rename and a move of a relation take a lock in `ACCESS EXCLUSIVE` mode on it, and a rename of a schema takes that lock on the schema, so such a name without that lock is one that another session gave.
- `pg_locks` does not go through the snapshot: it shows the locks of the backend of the apply as they are. kortopi takes no lock in `ACCESS EXCLUSIVE` mode on a relation of the set: it reads and writes them, which takes `ACCESS SHARE`, `ROW SHARE`, and `ROW EXCLUSIVE`, and its temporary tables and its advisory locks are not relations of the set. PostgreSQL takes no lock in that mode for a deletion, an action of a foreign key, or `SET CONSTRAINTS`: the integration tests of the apply pass with this rule. So a lock in that mode that the transaction did not hold at the first deletion is one that a trigger, a rule, or a constraint trigger deferred to the commit took while the deletions ran, or an event trigger: the apply creates a temporary table for the rows of each deletion, with `CREATE TEMPORARY TABLE ... AS`, which fires an event trigger on DDL commands. The errors name a trigger, a rule, or a constraint trigger alone, also where an event trigger locked or changed the relation, a known limit. A block of a trigger that rolls back, with `EXCEPTION`, gives up the locks that it took. The reads take the locks of the backend of the apply alone, so a lock that another session takes for a trigger of the apply is not seen, a known limit below.
- On PostgreSQL 15 to 18, as tests by hand showed, in the transaction that runs them: `DROP TABLE`, `TRUNCATE`, `ALTER TABLE ... RENAME`, `SET SCHEMA`, `DROP COLUMN`, `ALTER COLUMN ... TYPE`, `LOCK TABLE` without a mode, and `REFRESH MATERIALIZED VIEW` without `CONCURRENTLY` take `ACCESS EXCLUSIVE` on their relation, and on every partition of a partitioned table that they drop or empty; `DROP TABLE` of a partition, `DETACH PARTITION`, and `CREATE TABLE ... PARTITION OF` take it on the partitioned table too, and `DROP TABLE` of a referencing table on the referenced table; `ATTACH PARTITION` takes it on the table that it attaches, not on the partitioned table; `ALTER SCHEMA ... RENAME` takes it on the schema; `CREATE INDEX` takes it on the new index alone, and `LOCK TABLE ... IN SHARE MODE`, `ANALYZE`, `GRANT`, and `CREATE TRIGGER` take none.

What stops the apply, in this order, the relations of each by their names before the first deletion:

1. A relation that the transaction dropped: either no version of its row is left, or both the transaction holds a lock in `ACCESS EXCLUSIVE` mode on it, which a drop takes, and the system cache, which holds the newest catalogs and what the transaction wrote, does not find it. No other session can drop a relation that the transaction holds that lock on. When a dropped partitioned table takes its partitions with it, the error names the highest relation of the tree that is gone. A table of the walk, or a partition below one, gets the error that ADR-0053 gives a dropped table:

   ```text
   kortopi: table app.orders, whose schema decides what the deletions do, is gone from the transaction of the apply: a trigger, a rule, or a constraint trigger deferred to the commit dropped it while the apply ran, so nothing was written: find the trigger, the rule, or the constraint trigger that drops table app.orders, on that table or on another, and change it
   kortopi: nothing was changed
   ```

   Any other relation of the set gets the error that ADR-0053 gives a dropped relation whose counts the apply reads, with the words that say why the apply holds it:

   ```text
   kortopi: table app.orders_us, whose counts the apply reads after the deletions, is gone from the transaction of the apply: a trigger, a rule, or a constraint trigger deferred to the commit dropped it while the apply ran, so the apply cannot tell what the transaction did there, and nothing was written: find the trigger, the rule, or the constraint trigger that drops table app.orders_us, on that table or on another, and change it
   kortopi: nothing was changed
   ```

2. A relation that the transaction renamed, moved to another schema, detached, or attached to another partitioned table, or whose schema it renamed: the version of the row of the first read is gone, or a row of `pg_inherits` came or went. The error gives the name after, says what the trigger, the rule, or the constraint trigger did, and what to look for:

   ```text
   kortopi: table app.orders, whose schema decides what the deletions do, is named app.orders_old in the transaction of the apply: a trigger, a rule, or a constraint trigger deferred to the commit renamed it while the apply ran, so nothing was written: find the trigger, the rule, or the constraint trigger that renames table app.orders, on that table or on another, and change it
   kortopi: nothing was changed
   ```

   A move says `moved it to another schema` and `moves table app.orders to another schema`, and both say `renamed it and moved it to another schema` and `renames table app.orders and moves it to another schema`. A rename of the schema says `is named app2.orders` and `renamed schema app to app2`, and to find what `renames schema app, on a table of that schema or of another`. A detach says `is no longer a partition of table app.orders`, `detached it`, and `detaches table app.orders_us from table app.orders`; an attach says `is a partition of table app.orders in the transaction of the apply, which it was not before the first deletion`, `attached it`, and `attaches table app.regions to table app.orders`.
   A table that inherits from another without being a partition of it has no partitioned table above it, so `ALTER TABLE ... NO INHERIT` detaches nothing: the lock that it takes stops the apply by the fourth rule.

3. A partition of a relation of the set that is not in the set: the first read walked down from every relation of the set, so the transaction attached it or created it as a partition since. A relation that comes into a tree above a relation of the set comes with a relation of the set that has another partitioned table above it, which the second rule names first.

   ```text
   kortopi: table app.orders_asia is a partition of table app.orders in the transaction of the apply, which it was not before the first deletion: a trigger, a rule, or a constraint trigger deferred to the commit attached it, or created it as a partition, while the apply ran, so the commit would keep a partition of table app.orders that no plan showed, and nothing was written: find the trigger, the rule, or the constraint trigger that attaches table app.orders_asia to table app.orders, or creates it, on that table or on another, and change it
   kortopi: nothing was changed
   ```

4. A relation that the transaction holds a lock in `ACCESS EXCLUSIVE` mode on, and did not at the first deletion, and that nothing above names, but a relation of `allow_unplanned_changes` (below). The lock says that the transaction changed the relation, or locked it, while the deletions ran, in a way that the counts may not show, so the error says what is known and no more:

   ```text
   kortopi: table app.orders_us, whose counts the apply reads after the deletions, is locked in ACCESS EXCLUSIVE mode by the transaction of the apply, which did not hold that lock before the first deletion: a trigger, a rule, or a constraint trigger deferred to the commit took it while the apply ran, as TRUNCATE, LOCK TABLE in its default mode, and many changes of the definition of a table do, so the apply cannot tell what the transaction did to the table, and nothing was written: find the trigger, the rule, or the constraint trigger that truncates, changes, or locks table app.orders_us, on that table or on another, and change it
   kortopi: nothing was changed
   ```

5. A relation, or a schema, whose name differs while the version of the first read is still there, so that another session replaced the row after the snapshot, and that the transaction holds a lock in `ACCESS EXCLUSIVE` mode on: the transaction or the other session changed the name, and the error says that the apply cannot tell which. This comes first for the relation, before the lock alone:

   ```text
   kortopi: table app.orders_us, whose counts the apply reads after the deletions, is named app.orders_us_x in the transaction of the apply, which holds a lock in ACCESS EXCLUSIVE mode on it, and another session changed the table after the apply began, so the apply cannot tell whether a trigger, a rule, or a constraint trigger deferred to the commit or the other session renamed it, and nothing was written: run the apply again, and make schema changes before an apply, not while it runs; if it stops again, find the trigger, the rule, or the constraint trigger that renames table app.orders_us, on that table or on another, and change it
   kortopi: nothing was changed
   ```

   Both happen: a trigger that renames the partition after another session granted on it, and a trigger that empties a partition that another session renamed, leave the same rows and the same lock.
   For a schema, the error says `which holds a lock in ACCESS EXCLUSIVE mode on its schema`, `another session changed the schema after the apply began`, and `renamed schema app to app2`.

6. The same without that lock: another session changed the name after the snapshot, which the transaction shows because it wrote the row since, as a `GRANT` does. The error is one of a change of another session, as those of ADR-0048:

   ```text
   kortopi: another session changed the schema while the apply ran: it renamed table app.orders_us to app.orders_us_x after the apply began, which the plan does not show: the apply stops before its commit, and nothing was changed: run the apply again, and make schema changes before an apply, not while it runs
   kortopi: nothing was changed
   ```

   A move says `it moved table app.orders_us to schema archive`, and a rename of the schema `it renamed schema app to app2`.

The words after the name say why the apply holds the relation: `whose schema decides what the deletions do` for a table of the walk or a partition below one, whose schema the comparison reads; `whose rows the apply compares with the declaration after the deletions` for any other declared table or partition below one; and `whose counts the apply reads after the deletions` for any other relation of the set. The error calls a materialized view `materialized view`, not `table`.
Among several relations of one rule, the error names the first by schema and name.
A declared table with rows to delete is a table of the walk, so a trigger of its deletion that renames it or moves it stops the apply here, before the comparison before the commit, which would not find it by its name; so does a trigger that renames or drops a declared table that the deletions do not reach. A declared table with rows to delete that a trigger of an earlier deletion of the same apply renames, moves to another schema, or drops, or whose schema it renames, does not come to this check: the apply picks the rows to delete of each table by its name, so it stops there, before it deletes from that table, with the bare error of PostgreSQL, such as `relation "app.a" does not exist`, and nothing is changed.
`--max-delete` changes nothing of this: the check stops the apply whatever the limit.

The relations of `allow_unplanned_changes`:

- The fourth rule leaves them out, also where such a relation is a table of the walk or a declared table as well: a table or a view is named there so that a trigger may empty or refresh it, and the lock of a `TRUNCATE` or a refresh cannot be told from that of another change. The rules of their counts stay as before (ADR-0053): they see the rows that the deletions and their triggers delete, update, and insert, and a `TRUNCATE` of a named table, or a `REFRESH MATERIALIZED VIEW` without `CONCURRENTLY` of a named view, that sets the counts below those of the first deletion stops the apply with the error of the counts; one that does not, such as a `TRUNCATE` of a named table that the transaction had not written before the first deletion, passes, as before.
- The counts do not see a change of the definition of such a relation: a trigger of the deletions that drops a column of a named table, with `DROP COLUMN`, or rewrites its values, with `ALTER COLUMN ... TYPE`, lets the apply commit, and the apply says nothing of it, as before this record. That is a known limit.
- The other rules hold them: a trigger that drops, renames, moves, detaches, or attaches such a relation stops the apply.

Constraint triggers deferred to the commit:

- They run before the second read, as they run before the comparison of the schema (ADR-0048): those of the deletions, and those of the inserts and the updates of the apply. What such a trigger does is found as what a trigger does during the deletions.
- A constraint trigger that runs `SET CONSTRAINTS ... DEFERRED`, and then writes a table with another constraint trigger deferred to the commit, leaves that trigger to the commit, after every check: what it does is not seen, a known limit. On PostgreSQL 15 to 18, such a trigger that drops `app.orders_us` at the commit lets the apply commit with exit status 0.

What still gets through:

- A relation outside the set: outside the trees of the tables of the walk, not named by `allow_unplanned_changes`, and not declared, such as a log of the deletions. A trigger may drop, rename, move, empty, or change it, and the apply commits.
- A change that takes no lock in `ACCESS EXCLUSIVE` mode on a relation of the set, and keeps its name, its schema, and its partitions, passes this check. `CREATE INDEX`, `ANALYZE`, `GRANT`, and `LOCK TABLE` in a weaker mode change no row, but a change of another object can change the values of the rows without a lock on the relation: `ALTER TYPE ... RENAME VALUE` of an enum that a column of the relation uses locks the type alone, and every row that holds the label reads the new one. The comparison before the commit reads a declared table through the same type, so it passes too, and the apply commits. A trigger or a foreign key that a trigger adds to a table of the walk, or a trigger that it enables or disables, takes no such lock either: the comparison of the schema (ADR-0048) stops the apply on what it compares, and its error names the change as one of another session, such as `it dropped or renamed trigger "noop" of table app.orders` for a trigger that a trigger created, since the second connection of the comparison does not see what the transaction did.
- A relation that the transaction locked in `ACCESS EXCLUSIVE` mode before the first deletion, as a trigger of an insert or an update of the apply can: the fourth rule does not see a later change that takes the same lock. The other rules still see a drop, a rename, a move, a detach, and an attach, and the counts the rows that a trigger deletes, updates, or inserts, but a change of the definition passes, and so does a `TRUNCATE` that leaves no counts below those of the first deletion. A trigger of the insert that locks `app.orders_us`, and a trigger of the deletion that empties it, let the apply commit with the rows of `app.orders_us` gone.
- What a trigger of an insert or an update of the apply, not deferred to the commit, does before the first deletion: the first read sees the relations as it left them.
- A constraint trigger left to the commit, as above.
- A change of another session to a relation of the set that the transaction does not write after it: the snapshot of the apply does not show it, and the comparison of the schema holds it for the tables of the walk, as before (ADR-0048).
- A table that inherits from a table of the set without being a partition of it is no relation of a tree, as for the counts (ADR-0053).
- A change of the definition of a relation of `allow_unplanned_changes`, as above.
- Work that a trigger hands to another session that commits with the apply, such as a statement on a foreign table of `postgres_fdw` that points back to the same database, whose transaction in the other session commits when the apply commits. The locks, the changes of the catalogs, and the counts of that work belong to the backend of the other session, and no check after the deletions sees them: a `TRUNCATE` or a `DELETE` of another partition of the tree of a declared partition through such a foreign table lets the apply commit with the rows of the partition gone. Such work is a change of another session, which the guards of ADR-0039 do not count either.
- An apply without `--allow-delete`, or without rows to delete, runs no check after deletions, as before.

This refines ADR-0053:

- In its rules: "That holds for the tables of the walk alone, a known limit. A partition of such a table, which the comparison finds through its partitioned table, is not told apart: a trigger that drops or detaches it stops the apply with the error that names another session, as before." A partition of a table of the walk that a trigger drops or detaches is now named as dropped or detached by the transaction of the apply.
- "A relation of a tree that the deletions reach, or a table of the setting or one of its partitions, that the transaction wrote before the first deletion and that a trigger drops, and that the comparison does not name, has no counts left. The apply stops with an error of its own, which says what is true of every such relation": the apply stops with the same error whether or not the transaction wrote the relation, at the check of this record, before the comparison of the schema.
- "A relation that the transaction had not written before the first deletion leaves no counts to miss, a known limit: a trigger that drops a partition outside the comparison, such as another partition of the tree of a declared partition, drops its rows without a word, as before, and so does one that drops a table of the setting." The known limit ends: such a drop stops the apply.
- "So a relation of a tree that the deletions reach, or of a table or a materialized view that the setting names, whose counts the apply reports, of which the database counts fewer deletions, updates, or insertions at the check than at the first deletion stops the apply, with an error of its own": a `TRUNCATE` during the deletions of a relation of such a tree that the setting does not name takes a lock in `ACCESS EXCLUSIVE` mode, and stops the apply first with the error of the lock. The error of the counts stays for the relations of the setting, and for a relation that the transaction had locked so before the first deletion.
- "A `TRUNCATE` or a refresh after which the counts come out at or above those of the first deletion, and within the plan, is not seen, a known limit": this now holds for the relations of the setting, and for a relation that the transaction had locked in `ACCESS EXCLUSIVE` mode before the first deletion, alone.
- In its refinement of ADR-0048, "A table of the comparison that the transaction of the apply dropped itself is named first, as such": the check of this record names it, before the comparison, with the same error.

This refines ADR-0048:

- In "When": "It then compares the schema, and the rows and the counts of ADR-0039 after it". After the deferred constraints, the check of this record comes first, then the comparison of the schema. A partition of a table of the walk that the transaction of the apply detaches or attaches, which the comparison would name as a change of another session, is named by this check first.

This corrects ADR-0048:

- In "When": "The constraints stay immediate for the rest of the transaction, and the apply writes nothing after it, so the commit has no deferred check and no deferred trigger left to run", and, below it, "the commit runs no deferred trigger, as the first rule says". A constraint trigger that runs `SET CONSTRAINTS ... DEFERRED` during `SET CONSTRAINTS ALL IMMEDIATE`, and then writes a table with another constraint trigger deferred to the commit, leaves that one for the commit. That is a known limit of this record, as above.

### Consequences

- Good, because an apply no longer commits when a trigger of its deletions, in the transaction of the apply, drops or empties a relation of a tree that they reach, or a declared table, that the transaction had not written, detaches such a relation, changes its columns, or attaches a table to such a tree: such a change took or brought rows or values that no plan showed, and that `--max-delete` did not count. The known limits above stay, among them a change of the definition of a relation of `allow_unplanned_changes`, a change of another object that changes the values of the rows, and work that a trigger hands to another session.
- Good, because a rename or a move of a relation of the set, or of its schema, which no plan shows, stops the apply, and the error gives both names and the trigger to look for, also for a declared table that the deletions do not reach, or that a trigger of its own deletion renames or moves, where the comparison before the commit gave the bare error of PostgreSQL. A declared table with rows to delete that a trigger of an earlier deletion renames, moves, or drops keeps that error, where the apply picks its rows.
- Good, because a partition of a table of the walk that a trigger drops or detaches is named as a change of the transaction of the apply, no longer as a partition that another session attached, and a declared partition that a constraint trigger detaches is named as detached, no longer by its counts.
- Good, because a name that another session changed is not named as a change of the transaction, and where the apply cannot tell which, the error says so.
- Good, because the check needs no second connection, no new privilege, and no object.
- Bad, because this is a breaking change. An apply with `--allow-delete` that committed before now stops before its commit, and changes nothing, when a trigger, a rule, or a constraint trigger deferred to the commit, while the deletions run:
  - drops a relation of a tree that the deletions reach and that the transaction had not written before the first deletion, such as another partition of the tree of a declared partition;
  - drops a table or a materialized view that `allow_unplanned_changes` names, or a partition of such a table, that the transaction had not written before the first deletion;
  - renames a relation of the set, or its schema, or moves it to another schema;
  - detaches a partition of a tree of the set, or attaches a table to one, or creates a partition in one;
  - takes a lock in `ACCESS EXCLUSIVE` mode on a relation of the set that `allow_unplanned_changes` does not name, as `TRUNCATE`, `LOCK TABLE` without a mode, `ALTER TABLE ... ADD COLUMN`, `DROP TRIGGER`, `CREATE RULE`, and a drop of a table whose foreign key references the relation do, also when the change keeps every row, or changes nothing.

  An apply that stopped before stops with another error: when a trigger drops or detaches a partition of a table of the walk, which the error named as a partition that another session attached; when a trigger renames a declared table, moves it, or renames its schema, or drops a declared table that the deletions do not reach, where the comparison before the commit failed with the bare error of PostgreSQL, such as `relation "app.regions" does not exist`, but for a declared table with rows to delete that a trigger of an earlier deletion renames, moves, or drops, which fails where the apply picks its rows, as before; when a trigger empties a declared table that the deletions do not reach and that holds a declared row, which the comparison before the commit named as a row to insert; when a constraint trigger detaches the declared partition, which the error of the counts named; and when a trigger empties a table of the walk after the transaction wrote it, where the error of the counts came.
  What existing users do: change the trigger, the rule, or the constraint trigger, so that it makes no such change to a relation of the set, and takes no such lock on one, while the deletions of an apply run, or make that change in a statement of its own, before or after the apply. For a table or a view that a trigger empties or refreshes on purpose, name it in `allow_unplanned_changes`: the lock does not stop the apply there, and the counts stop it where they fall below those of the first deletion, but a change of the definition of such a relation passes without a word.
- Bad, because a trigger that takes a lock in `ACCESS EXCLUSIVE` mode on a relation of the set and changes nothing, such as `LOCK TABLE` without a mode, stops the apply all the same: the lock cannot tell it from a change.
- Bad, because an apply that deletes reads more: before its first deletion, the set and the locks, and after its deletions, the set again, the partitions of its relations, and the locks. For a tree of 4000 partitions, in the tests of this repository on PostgreSQL 15 to 18, the reads before the first deletion took 35 to 190 milliseconds, and those after the deletions 80 to 290. The reads look each relation up by the indexes of the catalogs: a query that joins the catalogs whole, or that checks the kind of each partitioned table with a subquery, took several times as long.
- Bad, because the rules leave the known limits above: a lock that the transaction held before the first deletion, a constraint trigger left to the commit, a change of the definition of a relation of `allow_unplanned_changes`, a change of another object that changes the values of the rows without a lock on the relation, such as `ALTER TYPE ... RENAME VALUE`, work that a trigger hands to another session, and the advice of the errors, which does not name an event trigger.

### Confirmation

- Integration tests against PostgreSQL 15 to 18 in `make check-all`, in `internal/postgres`:
  - `TestApplyStopsOnRelationsThatTheDeletionsDropOrRename`, which compares every error whole, and the rows after each stop. A declared partition beside another, without a trigger, commits. Another partition of its tree stops the apply when a trigger drops it, also with `--max-delete 1`, when a constraint trigger deferred to the commit drops it, of the deletion and of the insert of the apply, and when a trigger renames it, moves it, detaches it, empties it, locks it, or empties it in a block that keeps the change; a block that empties it or drops it and rolls back, and a trigger that locks it in `SHARE` mode, indexes it, analyzes it, and grants on it, let the apply commit. The declared partition that a constraint trigger deferred to the commit detaches, a table with a row that a trigger attaches to the tree, a partition that a trigger creates in it, the partitioned table above the declared partition that a trigger renames, and the schema that a trigger renames, stop the apply. The two known limits commit: a trigger of the insert that locks the other partition before a trigger of the deletion empties it, and a constraint trigger that the one run before the check leaves to the commit, which drops it. A partition of a table of the walk that a trigger drops or detaches; a table of the walk that a trigger drops, empties, drops a column of, changes the type of a column of, renames, moves, and both renames and moves, and one on which a trigger creates a trigger, which the comparison of the schema names; the declared table, which a trigger of its deletion renames and moves; a declared table that the deletions do not reach, which a trigger renames, drops, and empties, and one that inherits from another table, which a trigger takes out of the inheritance and so locks; a table of `allow_unplanned_changes` that a trigger drops before the transaction writes it, renames, and empties, which commits, a partition of such a table that a trigger drops before the transaction writes it, and a materialized view of the setting that a trigger drops, and that a trigger refreshes without `CONCURRENTLY`, which commits; and a table that the deletions cannot reach, which a trigger renames, and the apply commits. A partition pending detach beside the declared partition, and one below a table of `allow_unplanned_changes`, let the apply commit, and a trigger that finishes the detach of the first with `FINALIZE` stops it.
  - `TestApplyTellsItsTransactionFromAnotherSessionOnTheRelationsThatTheDeletionsReach`, where a trigger of the deletion waits for an advisory lock that the test holds while another session changes the partition beside the declared one, or the schema, and commits: a trigger that then drops the partition, whose row the other session replaced with a `GRANT`, stops the apply as a drop of the transaction; a trigger that renames it after the `GRANT`, one that empties it after the other session renamed it, and one that renames the schema after the other session granted on the schema, stop the apply with the error that cannot tell which renamed it; and a trigger that grants after the other session renamed the partition, or the schema, stops the apply with the error of a change of another session. Where the other session creates a schema or a partitioned table, which the snapshot does not show: a trigger that attaches a table with a row of such a schema to the tree, and one that moves the partition into such a schema, stop the apply with the error of the attach and of the move; a trigger of the insert of the apply that moves the partition into such a schema before the first deletion, and a trigger of the deletion that drops it there, stop the apply with the error of the drop, which names the partition in that schema; and a trigger that attaches a table of `allow_unplanned_changes` to such a partitioned table stops the apply with the error of the attach. The rows after each stop are those of before.
  - `TestApplyEffectOfInsertionsWhereTheDeletionsReach` keeps its cases, among them the drops of relations that the transaction had written before the first deletion, with the same errors; the `TRUNCATE` of a table that the deletions reach now stops on the lock, and the same `TRUNCATE` with the table named in the setting keeps the error of the counts.
- In `cmd/kortopi`, `TestApplyRelationsThatTheDeletionsDropOrRenameCommand` runs, against each version, the trigger that drops another partition of the tree of a declared partition, without and with `--max-delete 1`, the triggers that rename and move a referencing table and the declared table, with the plan, the whole error, and the rows and names after each stop, and a trigger that renames a table that the deletions cannot reach, which commits.
- `TestReachableChange`, a unit test in `make check`, holds the order of the errors and their words.

## Pros and Cons of the Options

### Read the relations that the deletions can reach and the declared tables, with the versions of their rows in the catalogs, and the locks in `ACCESS EXCLUSIVE` mode of the transaction, before the first deletion and again after the deletions

- Good, because it covers a relation whether or not the transaction wrote it, and finds a rename, a move, a detach, and an attach, which keep the OID, and a `TRUNCATE` or a change of a column, which keep the name.
- Good, because the versions of the rows tell a change of the transaction from one of another session where the names alone cannot, and say where the apply cannot tell.
- Bad, because it adds five queries to an apply that deletes.
- Bad, because a lock cannot tell a change from a `LOCK TABLE` that changes nothing, which stops the apply all the same.
- Bad, because a lock that the transaction held before the first deletion hides a later change of the same relation from it.

### Read the names of the relations that the deletions can reach, before the first deletion and again after the deletions, in the transaction of the apply

- Good, because it finds a drop, a rename, and a move with two small queries.
- Bad, because a `TRUNCATE`, a change of a column, and a detach keep the name, and the rows go without a word.
- Bad, because a name that another session changed shows in the transaction once the transaction writes the row, and a drop of the transaction after another session replaced the row leaves the name in place: the names alone would blame the transaction for the first and let the second pass.

### Widen the comparison of the schema to the whole trees and the tables of `allow_unplanned_changes`, and compare the names of the tables there

- Good, because the comparison of the schema would hold every relation in one place.
- Bad, because the comparison reads the newest catalogs through the second connection, where a table that another session renamed after the snapshot differs too, so it would still need the names before the first deletion to tell whose change it is.
- Bad, because it would compare the foreign keys, the triggers, and the rules of every partition of the trees and of every table of the setting, which do not decide what the deletions do: a change that another session makes there would stop the apply.

### Count every relation of the trees from the first deletion, with counts of zero for a relation that has none

- Good, because it reuses the counts.
- Bad, because a rename and a move keep the counts, and a `TRUNCATE` of a relation that the transaction had not written leaves them at zero, so it would find a drop alone.

### Keep the known limit, and say in the reference that a trigger of the deletions must not drop, rename, or move such a relation

- Good, because no apply that commits now would stop.
- Bad, because rows that no plan showed would still go without a word, and a declared table renamed by a trigger of its deletion would still give the bare error of PostgreSQL.

## More Information

- [pg_class](https://www.postgresql.org/docs/current/catalog-pg-class.html), [pg_inherits](https://www.postgresql.org/docs/current/catalog-pg-inherits.html), and [pg_locks](https://www.postgresql.org/docs/current/view-pg-locks.html), which the reads query
- [Explicit Locking](https://www.postgresql.org/docs/current/explicit-locking.html), for the modes that the statements take
- [Transaction Isolation](https://www.postgresql.org/docs/current/transaction-iso.html), for the snapshot of `REPEATABLE READ`
- The reference for users: [docs/reference/apply.md](../reference/apply.md#the-schema-changed-while-the-apply-ran)
