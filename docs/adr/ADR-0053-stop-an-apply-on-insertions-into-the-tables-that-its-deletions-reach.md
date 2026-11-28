---
status: accepted
date: 2026-11-28
---

# ADR-0053: Stop an apply on insertions into the tables that its deletions reach, beyond those that its plan explains

## Context and Problem Statement

An apply that deletes rows checks, after its deletions and before its commit, what its transaction did in each table, by the counts that PostgreSQL keeps for the transaction in `pg_stat_xact_user_tables` (ADR-0039, ADR-0048, ADR-0051).
Each table must have lost the rows that the plan deletes from it and the effect counted, and must have been updated within the bounds that the actions `SET NULL` and `SET DEFAULT` of the deletions allow.
The check reads the insertions only in a table where such an action can move a row to another partition, where each further deletion must come with one insertion.
ADR-0039 lists "a row that a trigger or a rule inserts during the deletions" among what stays out of sight.

Issue 70 shows what that costs.
`app.orders` references `app.plans` with `ON DELETE CASCADE`, and a trigger `AFTER DELETE` of `app.orders` inserts each deleted order again, with `plan_code` set to NULL:

```sql
CREATE FUNCTION app.keep_order() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO app.orders VALUES (OLD.id, NULL, 'kept');
  RETURN NULL;
END
$$;
CREATE TRIGGER keep_order AFTER DELETE ON app.orders
  FOR EACH ROW EXECUTE FUNCTION app.keep_order();
```

The declaration of `app.plans`, of mode `sync`, no longer holds `legacy`.
The apply commits, and its output says that the deletion also deleted one row of `app.orders`, which still holds as many rows as before:

```text
Applied: 0 inserted, 0 updated, 1 deleted.
Through foreign keys, the deletion also deleted 1 row.
```

ADR-0039 promises that an apply never commits a state that its output did not announce, and this output announces an order that is gone, while nothing announces the row that took its place.
The comparison before the commit (ADR-0042) sees such a row only in a declared table of mode `sync`.
A trigger that writes a log of the deletions into a table that no deletion reaches, on the other hand, is common, and has nothing to do with the rows that the output announces.

How does the check after the deletions see the rows that a trigger or a rule inserts into the tables that the deletions reach, and leave the triggers that write elsewhere alone?

## Decision Drivers

- An apply never commits a state that its output did not announce (ADR-0039): a row that the output shows as deleted is gone at the commit.
- A trigger that inserts rows into a table that the deletions do not reach, such as a log of the deletions, keeps working.
- A team whose trigger inserts rows into such a table on purpose can let it, with the setting that ADR-0051 made for the other counts.
- The numbers are what the database counted, never rows (ADR-0051), and the errors say so.
- No new privilege, no new query, and no object in the database (ADR-0010).

## Considered Options

- Hold the insertions into every table that the deletions reach to those that the plan explains
- Hold the insertions into every table to those that the plan explains
- Look up each row that the plan shows as deleted by its key after the deletions, and stop when one is there
- Keep the insertions out of the check, and say so in the reference

## Decision Outcome

Chosen option: "Hold the insertions into every table that the deletions reach to those that the plan explains", because it stops the apply of issue 70 with the counts that the check reads already, leaves a log of the deletions in another table as it is, and lets a team name a table where the insertions are meant.
It refines ADR-0039, ADR-0042, and ADR-0051, as the last rules say.

The rules are as follows.

The tables that the deletions reach:

- They are taken, as the check takes every table, by the partitioned table at the top of each relation (ADR-0039): a table with rows to delete, and a table of which a step of the walk deletes rows, through `CASCADE`, or changes rows, through `SET NULL` or `SET DEFAULT`.
- So the whole tree of such a partitioned table counts, also the partitions of it that the deletions do not touch: a trigger that writes a log of the deletions of a declared partition into another partition of its tree stops the apply, unless the setting names the partitioned table at the top.
- A table that a step reaches only through `NO ACTION` or `RESTRICT` is not one: the deletion fails while such a row stays, and the plan shows no row of it as deleted or changed.

The insertions that the plan explains:

- In a table that the deletions reach, the insertions that the database counts for the transaction from the first deletion to the check must be those that the plan explains: one for each row that `SET NULL` or `SET DEFAULT` moves to another partition, as the check counts them already (ADR-0039), and none in a table where no such move can happen.
- An apply inserts and updates before it deletes (ADR-0026), and the counts start at its first deletion, so the inserts of the apply, into a declared table, are not among them. They need no place in the rule. A trigger of an insert or an update of the apply fires before the first deletion too, so what it inserts is not counted either, unless it is a constraint trigger deferred to the commit, as below.
- More insertions stop the apply before its commit, and nothing is changed:

  ```text
  kortopi: after its first deletion, the database counted 1 insertion in table app.orders for the transaction, and the plan counted 0: a trigger, a rule, or a constraint trigger deferred to the commit inserted rows into the table, which the deletions reach, or attempted to in a block that it rolled back, which the count holds too, so nothing was written: find the trigger, the rule, or the constraint trigger that inserts rows into table app.orders, on that table or on another, and change it, or, if it inserts rows into table app.orders on purpose, name the table in allow_unplanned_changes of data/kortopi.toml
  kortopi: nothing was changed
  ```

- The error names the table and the counts in the words that ADR-0051 set for the errors of the counts, gives the cause, and says what to do: change the trigger, the rule, or the constraint trigger, or name the table in `allow_unplanned_changes` when the insertions are meant. What inserts can sit anywhere: on the table, on another table that the deletions reach, as a trigger `AFTER DELETE` of the table whose rows the plan deletes, or on a table that they do not reach, which another trigger writes. So the advice is to find what inserts into the table, on that table or on another.
- The advice to name the table says when naming it lets the apply pass. The counts of each partition are its own in `pg_stat_xact_user_tables`, and the apply reads them by relation, so it tells insertions into a declared table of mode `sync`, a declared partition of mode `sync`, or a partition below one, from insertions into the other partitions of the tree. A row that stays in the first is a row that the declaration lacks, so the comparison before the commit stops the apply on it, named or not (ADR-0042). Naming the table lets the apply pass there only when no inserted row stays, as when a block of the trigger rolls the insertion back, and the advice says so:

  ```text
  ..., and change it, or, if no row that it inserts into table app.plans stays, as when a block rolls the insertion back, name the table in allow_unplanned_changes of data/kortopi.toml: a row that stays in a declared table or partition of mode sync is one that the declaration lacks, which the comparison before the commit stops on, named or not
  ```

- For a table whose name holds a dot, the error says instead that `allow_unplanned_changes` cannot name it, as ADR-0051 does for the other counts.
- The deletions and the updates of a table are checked first: when they too go beyond the plan, the error of the deletions or the updates comes, as before. In a table where a row can move to another partition, the insertions stay checked with the moves, and the error stays that of the moves.

The counts:

- The counts hold what a block of a trigger attempted and then rolled back (ADR-0051), so the check errs on the side of stopping: a trigger that attempts an insertion into such a table in a block with `EXCEPTION`, which rolls it back, stops the apply, although no row came back. The error says so, with "or attempted to in a block that it rolled back, which the count holds too".
- The constraint triggers deferred to the commit run before the check (ADR-0048), so their insertions count: those of a trigger of a deletion, and those of a constraint trigger of an insert or an update of the apply, which fires after the deletions.
- A `TRUNCATE` of a table in the transaction sets the counts of the table back, as if the transaction had not written the table, and a `REFRESH MATERIALIZED VIEW` without `CONCURRENTLY` sets those of the view back the same way, before it counts the rows that it inserts. Taken from the counts of the first deletion, what the transaction did there after it would no longer show: a trigger that empties the orders, inserts them again, and lets the trigger of issue 70 put the deleted order back leaves fewer insertions than the inserts of the apply had left, and the apply would commit with the order back.
- So a relation of a tree that the deletions reach, or of a table or a materialized view that the setting names, whose counts the apply reports, of which the database counts fewer deletions, updates, or insertions at the check than at the first deletion stops the apply, with an error of its own:

  ```text
  kortopi: after its first deletion, the database counted fewer deletions, updates, or insertions in table app.orders for the transaction than before it, which a TRUNCATE of the table in the transaction does, so the apply cannot check what its deletions did there, and nothing was written: find the trigger, the rule, or the constraint trigger that empties table app.orders, on that table or on another, and change it
  kortopi: nothing was changed
  ```

- A named materialized view gets an error that names the refresh. The deletions never reach a view, which no foreign key references, and the database counts only insertions for a refresh without `CONCURRENTLY`, so such a refresh needs no name in the setting, while one with `CONCURRENTLY` counts its deletions and insertions, which the apply reads. Such a refresh needs a unique index of the view on its columns, without `WHERE`, and a view that a refresh has filled already, which the reference says next to the error. The error says to do either:

  ```text
  kortopi: after its first deletion, the database counted fewer deletions, updates, or insertions in materialized view app.plan_list for the transaction than before it, which a REFRESH MATERIALIZED VIEW without CONCURRENTLY in the transaction does, so the apply cannot return what the transaction did there, as allow_unplanned_changes of data/kortopi.toml asks by naming the view, and nothing was written: take the view out of allow_unplanned_changes, which a refresh without CONCURRENTLY does not need, since the deletions do not reach a view and the database counts only insertions for such a refresh, or refresh the view with CONCURRENTLY, whose counts the apply reads
  ```

- Any other relation is out of sight of this rule, as ADR-0039 has the rows that a `TRUNCATE` empties from a table that the effect does not reach: the check holds it only to deleting and changing no row, so its counts are taken from zero when they go back, the counts since they did, and a relation that the transaction dropped is left out. A log of the deletions that a trigger empties or drops after the transaction wrote it, or a materialized view that a trigger refreshes without `CONCURRENTLY`, does not stop the apply.
- A table of the walk, with rows to delete or the referencing table of a foreign key that the walk met, that a trigger drops is gone from the transaction of the apply. The comparison of the schema after the deletions (ADR-0048), which comes before the counts, finds it there, and says so, rather than name its foreign keys as changes of another session: the snapshot of the apply keeps a table that another session drops, so a table of the walk that the transaction no longer sees is one that it dropped itself.
- That holds for the tables of the walk alone, a known limit. A partition of such a table, which the comparison finds through its partitioned table, is not told apart: a trigger that drops or detaches it stops the apply with the error that names another session, as before.
- A relation of a tree that the deletions reach, or a table of the setting or one of its partitions, that the transaction wrote before the first deletion and that a trigger drops, and that the comparison does not name, has no counts left. The apply stops with an error of its own, which says what is true of every such relation. A named table is found by its name at the first deletion, since the transaction no longer resolves it:

  ```text
  kortopi: table app.log, whose counts the apply reads after the deletions, is gone from the transaction of the apply: a trigger, a rule, or a constraint trigger deferred to the commit dropped it while the apply ran, so the apply cannot tell what the transaction did there, and nothing was written: find the trigger, the rule, or the constraint trigger that drops table app.log, on that table or on another, and change it
  ```

- A relation that the transaction had not written before the first deletion leaves no counts to miss, a known limit: a trigger that drops a partition outside the comparison, such as another partition of the tree of a declared partition, drops its rows without a word, as before, and so does one that drops a table of the setting.

  ```text
  kortopi: table app.orders, whose schema decides what the deletions do, is gone from the transaction of the apply: a trigger, a rule, or a constraint trigger deferred to the commit dropped it while the apply ran, so nothing was written: find the trigger, the rule, or the constraint trigger that drops table app.orders, on that table or on another, and change it
  ```

- A `TRUNCATE` or a refresh after which the counts come out at or above those of the first deletion, and within the plan, is not seen, a known limit: a trigger that empties a table that the deletions reach, and then inserts and deletes there as many rows as the plan counts, passes, and so does a refresh of a named view that leaves at least as many rows as the database had counted insertions into the view at the first deletion. The line after the commit then gives the insertions of the refresh less those, which is no count of the database. A table that the transaction had not written before the first deletion has counts of zero then, so a `TRUNCATE` of it never sets them back.

What stays as it is:

- A table that the deletions do not reach, outside the trees of the tables that they reach: its insertions are not read, so a trigger that writes a log of the deletions into such a table still works.
- A table that inherits from a table that the deletions reach, without being a partition of it, is a table of its own, outside the tree, as kortopi reads each table with `ONLY` ([Declaration files](../reference/declaration.md)). A trigger that puts a deleted row into such a table passes, a known limit, although a query of the table that it inherits from without `ONLY` returns the row again.
- A table of `allow_unplanned_changes` is lifted from this rule as from the other counts (ADR-0051): its insertions are returned, and after the commit the line `Unplanned changes in <table>, by the counts of the database: ...` gives them, as before. A named table in which `SET NULL` or `SET DEFAULT` of the deletions can move a row to another partition stays held to the plan.
- Without `--allow-delete`, the check of the tables whose rows to delete an apply leaves in place (ADR-0042) stays as it is. It counts from the first write, and compares the insertions with those of the insert of the apply, because it guards what the writes do to the rows that the run leaves in place, where this rule guards what the deletions do, and counts from the first deletion. The two read the same counts, `pg_stat_xact_user_tables` without the temporary tables of the session, and take the counts before from the counts after in the same way, and differ in the rest with what each guards.

What this refines:

- ADR-0039, in "After the fact": "It reads the rows inserted too, for the tables where a change can move a row to another partition, as below." It reads them for every table that the deletions reach. "Every other table is checked exactly as above, and its insertions are not read": a table that the deletions reach gains no insertion. Among what stays out of sight, "a row that a trigger or a rule inserts during the deletions, but into a table where a change of the deletions can move a row to another partition": only a row that it inserts into a table that the deletions do not reach.
- ADR-0039, in its Consequences: "Good, because the output of an apply names the rows that the deletions removed and changed in other tables, and the apply checked them before the commit": a trigger or a rule that inserts rows into a table that the deletions reach now stops it too.
- ADR-0042, in "What this refines": "a row that a trigger or a rule inserts during the deletions ... stay out of sight of the check after the deletions, but the comparison before the commit sees them". The check after the deletions sees such a row in a table that the deletions reach, and comes first. In its Consequences, "a row that a trigger of a deletion inserts into a declared table of mode `sync`, which the check after the deletions does not see, now stops the apply": the check after the deletions stops it, when the deletions reach the table, and the comparison still does when `allow_unplanned_changes` names the table.
- ADR-0051, in "What naming a table gives up": "A table that the setting does not name keeps the checks of ADR-0039, with what that record lists as out of sight: there too, a counted row can stay ... where a trigger inserts the row again." A trigger that inserts the row again now stops the apply, in a table that the setting does not name. In "This refines ADR-0039", "Among what stays out of sight, 'a row that a trigger or a rule inserts during the deletions': in a named table, such insertions are counted and reported": in a table that the deletions reach and the setting does not name, they stop the apply.
- ADR-0051, in "The check after the deletions": the advice to name the table "gives no such advice where naming would not help: when the counts fall below the plan, and in a table whose rows the deletions can move between partitions": for insertions into a declared table or partition of mode `sync`, it advises the setting only for rows that do not stay.
- ADR-0039, among what stays out of sight: "the rows that a trigger empties from a table with `TRUNCATE`, which PostgreSQL does not count as deleted rows, in a table that the effect does not reach". It still holds there, and the counts of such a table are now taken from zero when a `TRUNCATE` sets them back. A `TRUNCATE` that sets the counts of a table that the deletions reach, or that the setting names, below those of the first deletion now stops the apply; one that leaves them at or above stays out of sight.
- ADR-0048, in its rules: "It stops before its commit with an error that names the first change, what another session did to which object of which table". A table of the comparison that the transaction of the apply dropped itself is named first, as such, and not as a change of another session.

### Consequences

- Good, because an apply no longer commits when a trigger or a rule puts back a row that its output shows as deleted, also in a table that the declaration does not hold, which the comparison before the commit does not read, unless a `TRUNCATE` of the table during the deletions leaves its counts where they fit the plan, or the row goes into a table that inherits from it.
- Good, because the check reads the counts that it read already, in the same single query, now by relation: no new query, privilege, or object.
- Good, because a log of the deletions in a table that they do not reach still works, and a team whose trigger inserts on purpose names the table, and reads after the commit how many insertions the database counted there.
- Bad, because this is a breaking change. An apply with `--allow-delete` that committed before now stops before its commit, and changes nothing, when the database counts insertions into a table that the deletions reach:
  - a trigger or a rule that inserts rows into such a table when rows of it, or of another table, are deleted or changed: a row that puts a deleted row back, a row in place of a deleted one, or a row of history in the table whose rows `SET NULL` changes;
  - a constraint trigger deferred to the commit that inserts rows into such a table, also a constraint trigger of an insert or an update of the apply, since it runs after the deletions;
  - a trigger that attempts such an insertion in a block that rolls it back;
  - a trigger that writes a log of the deletions of a declared partition into another partition of its tree;
  - a `TRUNCATE` of a table that the deletions reach, or that the setting names, after the transaction had written the table, which sets its counts below those of the first deletion;
  - a `REFRESH MATERIALIZED VIEW` without `CONCURRENTLY` of a view that the setting names, after the transaction had written the view, which sets its counts below those of the first deletion, as a refresh that leaves fewer rows than the database had counted insertions into the view then does;
  - a trigger that drops a table that the setting names, or a partition of one, after the transaction had written it;
  - a trigger that drops a partition of a tree that the deletions reach, which the comparison of the schema does not compare, after the transaction had written it, such as another partition of the tree of a declared partition.

  What existing users do: change the trigger, so that it inserts into a table that the deletions do not reach, or name the table in `allow_unplanned_changes` at the top of `kortopi.toml` (ADR-0051), when the insertions are meant: the apply then commits, and reports the insertions after its commit. A declared table or partition of mode `sync` holds no row that the declaration lacks, so naming its tree helps for insertions into it only when no inserted row stays, as when a block rolls the insertion back: a trigger whose row stays has to change. A `TRUNCATE` of such a table during the deletions has to go, and so does a trigger that drops a named table then. A named view that a trigger refreshes without `CONCURRENTLY` comes out of the setting, or the trigger refreshes it with `CONCURRENTLY`. A trigger of the deletion that inserts rows into a table that the deletions do not reach, such as a log, needs nothing, and neither does one that empties it, drops it, or refreshes a view that the setting does not name.
- Bad, because the number is a count of the database: an insertion that a block of a trigger rolled back stops the apply, although no row came back.
- Bad, because the check cannot tell a row that puts a deleted row back from any other row that a trigger inserts into the table, such as a row of history: both stop the apply, unless the setting names the table.
- Bad, because in a table where `SET NULL` or `SET DEFAULT` can move a row to another partition, an insertion is told from a move by its number alone: a trigger that deletes a row and inserts another there passes where the bounds of the updates leave room, as ADR-0039 says.
- Bad, because a `TRUNCATE` that leaves the counts at or above those of the first deletion, within the plan, still hides what the deletions did to the table, as above.
- Bad, because a table that inherits from a table that the deletions reach is not in its tree: a trigger that puts a deleted row there passes, and a query of the reached table without `ONLY` returns the row.

### Confirmation

- Integration tests against PostgreSQL 15 to 18 in `make check-all`, in `internal/postgres`:
  - `TestApplyEffectOfInsertionsWhereTheDeletionsReach`, which compares every error whole: the trigger of issue 70, without and with the setting; a trigger and a statement trigger, with the deleted rows, of the table whose rows the plan deletes, a trigger of a log that a trigger of the deletion writes, and a rule `DO ALSO INSERT`, which insert into a table that the cascade reaches; a trigger that inserts into another partition of a tree that the deletions reach, without and with the tree named; a declared partition of mode `sync` whose deleted row a trigger puts back, whose error advises the setting only for rows that do not stay, and which the comparison stops with the tree named; a declared partition whose trigger logs into another partition, without and with the tree named; logs of the deletions in tables that `SET NULL` and `SET DEFAULT` reach, and rows that `SET DEFAULT` changes; a `TRUNCATE` that sets the counts of a table that the deletions reach back and hides a row that the trigger of issue 70 puts back, which commits without the rule; a log that a trigger empties or drops after the transaction wrote it; a table that the setting names and that a trigger empties after the transaction wrote it, and one that it drops, and a partition of one that it drops; a declared partition beside which a trigger drops another partition of the tree that the transaction wrote; a table that the deletions reach and that a trigger drops; a materialized view that a trigger refreshes, without `CONCURRENTLY`, and named, and with `CONCURRENTLY`, named; a trigger that puts the row back into a table that inherits from the orders, which commits; a log of the deletions in a table that they do not reach; a declared table with inserts and deletions in one apply, and a trigger of its insert that inserts into a table that the deletions reach; a constraint trigger deferred to the commit, of the insert of the apply and of the deletion; an insertion in a block that rolls back; a trigger of a change of `SET NULL` that inserts into the changed table; rows that `SET NULL` moves to another partition, alone and with a trigger that inserts one more; a table whose name holds a dot; and a declared table of mode `sync` whose deleted row a trigger puts back, and one whose block puts it back and rolls it back, without and with the setting, which then commits;
  - `TestApplyChecksTheResult`: a row that a trigger of a deletion adds to a declared table of mode `sync`, which the check after the deletions stops, and, when the setting names the table, the comparison before the commit;
  - `TestApplyEffectThatMovesRowsBetweenPartitions` and `TestApplyUnplannedChanges` keep their cases.
- In `cmd/kortopi`, `TestApplyInsertionsWhereTheDeletionsReachCommand` runs issue 70 through the command against each version: the error and the rows without the setting, and with it the line of the plan, the line after the commit, and the rows that the database holds.

## Pros and Cons of the Options

### Hold the insertions into every table that the deletions reach to those that the plan explains

- Good, because it stops the apply of issue 70 with the counts that the check reads already.
- Good, because a trigger that writes into a table that the deletions do not reach keeps working.
- Bad, because a table that the deletions reach can no longer gain a row of history or any other row from a trigger of the deletions, unless the setting names it.
- Bad, because the counts hold what a block rolled back.

### Hold the insertions into every table to those that the plan explains

- Good, because no trigger of the deletions could insert a row out of sight.
- Bad, because a log of the deletions, a common use of a trigger of a deletion, would stop every apply that deletes, and a team would name every table of a log, which lifts the checks of its deletions and updates too.

### Look up each row that the plan shows as deleted by its key after the deletions, and stop when one is there

- Good, because it would find a row put back, by its key, and not by a count.
- Bad, because the walk keeps a row by its identity, `tableoid` and `ctid`, which a new row does not share: the check would have to read each table that the deletions reach once more, with its primary key or a unique key from the catalogs, and a table without either has no key to look up.
- Bad, because a trigger that inserts a row under another key, in place of the deleted one, would pass.

### Keep the insertions out of the check, and say so in the reference

- Good, because no apply that commits now would stop.
- Bad, because the output of an apply would stay false where a trigger puts a row back: the reference could warn of it, but nothing would stop it.

## More Information

- [The Cumulative Statistics System](https://www.postgresql.org/docs/current/monitoring-stats.html), for `pg_stat_xact_user_tables`, whose counts of the transaction hold what a subtransaction rolled back
- [Overview of trigger behavior](https://www.postgresql.org/docs/current/trigger-definition.html), for a trigger `AFTER DELETE` that writes rows
- The reference for users: [docs/reference/apply.md](../reference/apply.md#rows-that-a-trigger-inserts-where-the-deletions-reach)
