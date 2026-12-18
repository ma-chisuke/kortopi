---
status: accepted
date: 2026-12-17
---

# ADR-0084: Check the counts of the deletions and the updates in every apply that writes, and go on where a write finds its rows written already

## Context and Problem Statement

ADR-0080 proposes what an apply guarantees: in every table, the database counted for the transaction no deletion and no update beyond what the output announced.
It leaves the check that holds this sentence to this record: its reads, its bounds, its errors, and how the error of `--max-delete` reads in an apply whose plan deletes nothing.

Today the check runs only in an apply with `--allow-delete` that deletes rows, and it counts from the first deletion (ADR-0039).
A trigger of an insert or an update of an apply that deletes or updates rows of another table commits with exit status 0, while the same trigger of a deletion stops the apply.

Four reports belong to the same check, and to the counts of the writes beside it (ADR-0026, ADR-0042):

- A write of the apply that finds fewer rows than its plan stops the apply, also when the result would be as declared. A trigger of the insert of `m.plans` that inserts the declared row of `m.plan_features` stops every apply that adds a plan. A trigger of the deletion of `a.cat` that deletes the row that the plan deletes from `a.aa_label` stops the apply, and the same trigger commits when the table is named `a.zz_label`, since the names decide the order of the deletions.
- A table that `allow_unplanned_changes` names, and that a trigger rebuilds with `TRUNCATE`, stops an apply that deletes, and the same apply commits when the settings do not name the table. The setting that allows what a trigger does to a table makes the apply stop.
- The error of the check names one table. A database whose trigger writes three tables takes three failed applies until the settings name all three.
- The error advises to name a table in `allow_unplanned_changes` also where naming it cannot help: a declared table of mode `sync` that lost a declared row fails the comparison before the commit all the same.

The lower bounds of the writes cannot be lifted before the check counts from the beginning of the transaction.
In a table of mode `upsert`, the cascade of a foreign key into a column of the match key turns a stored row that the declaration lacks into a declared row to insert. The insert then finds its row written, and only the strict count of the insert stops the apply today. The update that the cascade made is one that the plan does not show, and a check that counts every update of the transaction finds it.

How does every apply that writes check the counts, which bounds hold for each table, what happens where a write of the apply finds its rows written already, and what does the error say?

## Decision Drivers

- The same trigger gets the same answer whichever write of the apply fires it, and whatever the names of the tables are.
- An apply whose rows end as its output announced does not stop.
- The counts of the transaction are the one signal. Where they cannot tell, the apply goes on, and the record says where.
- A table that the settings name may change beyond the plan, and naming it never makes an apply stop that would commit without the name.
- One error names every table that differs, and its advice is a step that works.
- No read is added where one that exists serves.

## Considered Options

- Count from the beginning of the transaction in one check before the commit, and let a write that finds fewer rows go on where the counts and the comparison hold the result
- Count from the beginning of the transaction, and keep the strict counts of the writes
- Let a write that finds fewer rows go on first, and widen the check in a later release
- Allow each table as many more updates as the plan writes rows there

## Decision Outcome

Chosen option: "Count from the beginning of the transaction in one check before the commit, and let a write that finds fewer rows go on where the counts and the comparison hold the result", because a count over the whole transaction sees what a trigger did before the write that it ran ahead of, so the write no longer has to stop to keep the result safe. The stops in vain end with the same change that closes the gap, the writes of a trigger of an insert or an update that no check counted.
It carries out the second sentence of the guarantee of ADR-0080, with the differences that the last rules list, and refines ADR-0026, ADR-0027, ADR-0039, ADR-0042, ADR-0045, ADR-0046, ADR-0048, ADR-0051, ADR-0053, ADR-0063, and ADR-0082.

The reads:

- Every apply reads the counts of `pg_stat_xact_user_tables` once at the beginning of its transaction: after the lock of ADR-0026, and before its first statement that creates a temporary table, which is the first that can fire an event trigger. It reads them, and the setting `track_counts` with them, in a round trip that it makes already. A plan does not read them.
- An apply that would write a row reads them once more at the check, and takes the first read from the second. Every bound below, the check of the rows left in place (ADR-0042), the count of `--max-delete`, and the lines `Unplanned changes in` use this one read.
- An apply that deletes keeps the read at its first deletion, for the insertions of ADR-0053, for the counts that fall, and for the reads of ADR-0063. No other bound counts from it.
- The reads leave out the temporary tables of the session, and sum the counts by the partitioned table at the top of each tree, as before (ADR-0039).
- An apply that would write a row refuses a session whose `track_counts` is off, before its first write:

  ```text
  kortopi: an apply that writes rows needs track_counts = on, but the session has "off": the apply checks before its commit that the database counted no deletion and no update beyond its plan, and PostgreSQL keeps those counts only with track_counts on: apply in a session that leaves track_counts on, as it is by default
  ```

  An apply that writes nothing passes with any setting.

The order, after the last write of the apply:

1. The constraints and the constraint triggers that wait for the commit run, with `SET CONSTRAINTS ALL IMMEDIATE`.
2. An apply that deleted runs the checks of ADR-0063, ADR-0048, and the rows that the effect counted (ADR-0039), as before.
3. The counts are read and checked against the bounds below, then against `--max-delete`.
4. The comparison before the commit and the check of the rows left in place follow (ADR-0042), and then the moves of the sequences (ADR-0045), which no longer run the constraints themselves.

The bounds, for each table at the top of its tree, counted from the beginning of the transaction:

- The deletions must equal the rows that the apply deletes from the table by its plan, plus the rows that the effect of the foreign keys counts as deleted there (ADR-0039). The number of the plan is the number that the plan shows, not what the statement of the apply deleted. An apply that leaves its rows to delete in place has none of the plan.
- The updates must be at least the rows that the updates of the apply wrote, plus the lower bound of the effect. They must be at most the rows to update that the plan shows for the table, plus the upper bound of the effect, plus the allowance of the actions `ON UPDATE` below.
- The allowance: for each foreign key with an action `ON UPDATE CASCADE`, `SET NULL`, or `SET DEFAULT` whose referencing table lies in the tree, the rows of that table that the action reaches and that the plan writes. The action reaches a row that references, by the values that it holds before the apply, a row of the referenced table whose referenced columns the plan changes. The apply finds such a row by the operators of the key, and, where the two columns of a key have different collations, by the collation by which the action of PostgreSQL finds its rows. Such a row counts when the plan deletes it with `--allow-delete`, or when the plan updates it and the action does not leave it as declared. The update of the apply finds a row that the action leaves as declared holding its declared values, and writes nothing, so the one update of the action stands for the update that the plan shows. `CASCADE` leaves a row so when it writes the declared value into each column of the key that the declaration holds, and no other column that the declaration holds differs. `SET NULL` leaves it so when each column of the key that the declaration holds is NULL there, and no other column differs. `SET DEFAULT` writes a default that the apply does not read, so its rows count. For a key of a table to itself, a row that the plan updates counts only where the row that it references lies in another declared table, as in another declared partition: one statement of the apply writes both rows of one declared table, and the action, which runs after the statement, finds the referencing row changed already. The apply reads these rows before its first write, in a round trip that it makes already. A row that it cannot tell reached does not count, as where the role may not read a column of the key, and a row that it cannot tell left as declared counts. A key that is not enforced, or whose triggers are disabled, gives none. So an action that updates a row that the plan deletes, or that the plan updates again after it, is within the plan, and an action on any other row has no room of its own.
- In a tree where an update can move a row to another partition, each deletion beyond the first rule must come with an insertion beyond the rows to insert that the plan shows, and counts as one update, as ADR-0039 decides for the effect.
- A table that no write of the plan and no foreign key of its writes reaches has 0 for each number, so it must show no deletion and no update.
- In a tree where a declared table holds a foreign table as a partition, at any depth, the lower bounds do not hold: the deletions must be at most the number of the first rule, and the updates at most their upper bound. The database counts no write of the transaction in a foreign table, so the rows that the apply deletes or updates there by its plan are in no count. The upper bounds still hold those rows, so they are loose by that number. The apply prints nothing more for such a tree.
- Insertions are bounded as before, and by nothing else: from the first deletion in the tables that the deletions reach (ADR-0053), by the check of the rows left in place, and by the comparison before the commit.

What the counts cannot tell:

- An update within the bounds, with which the apply goes on. The allowance counts a reached row also where the apply cannot tell that the action leaves it as declared, and such a row may need no second write: a row that `SET DEFAULT` sets to its declared value, a row that the actions of two keys reach, where each finds the column of the other differing from the declaration, and a row whose column of the key rounds the new referenced value to the declared one, as a column of `numeric` with a scale does. The allowance also counts a reached row that another write of the transaction changes or removes before the action runs, which the action then does not write: a trigger `BEFORE UPDATE` of the referenced table can do that, and so can an update of the apply that comes before the update of the referenced table, in a cycle of deferrable foreign keys. An action or a trigger that changes a row that the plan does not show then stays within the bounds.
- The values that an update writes in a table that is not declared, and in a column that the declaration does not name. The apply goes on with them.
- A deletion or an update that a block of a trigger rolled back, which the database counts all the same, can stop an apply whose rows are unchanged (ADR-0039).
- What a `TRUNCATE` removes is not counted (ADR-0053), and the apply goes on where no other rule stops it. ADR-0080 holds it outside the guarantee.
- A write in a foreign table, as one of `postgres_fdw`, of which the database counts none. In a tree where a declared table holds a foreign table as a partition, a deletion or an update beyond the plan in the foreign partition is not seen, nor a `TRUNCATE` or a changed key in the tree that takes rows that the plan deletes or updates. A deletion or an update beyond the plan in a local partition of the tree stops the apply only beyond the number of rows that the plan deletes or updates in the foreign partition, which the bounds hold and the database does not count.

A table that `allow_unplanned_changes` names:

- In every apply, the upper bounds do not hold for it, and the lower ones do: it may show more deletions and more updates than the plan, and any insertions. A tree where an update can move a row to another partition is held to the plan all the same, as ADR-0051 decides for the actions of the deletions: its counts cannot tell such a move from a row that a trigger deletes and another that it inserts.
- Its deletions beyond the plan count against `--max-delete` in every apply, and the lines `Unplanned changes in` report its counts after the commit, also in an apply without `--allow-delete`. The line counts the updates only where they exceed the most that the bound allows, and says whose that most is: `7 updates, at most 5 of them by the plan`, `by foreign keys`, or `by the plan and its foreign keys`.
- The check of the rows left in place and the comparison before the commit stay strict for it.
- When its counts fall below those of the first deletion, as after a `TRUNCATE` or a refresh of a materialized view without `CONCURRENTLY`, and the deletions do not reach its tree, the apply no longer stops. Its bounds hold all the same: the lower ones, and the upper ones where an update can move its rows. The line after the commit says so, and gives what the database counted since:

  ```text
  Unplanned changes in app.tier_stats: the transaction set its counts back, as a TRUNCATE does, and the database counted 2 insertions since.
  ```

- A tree that the deletions reach keeps that stop, named or not (ADR-0053), since its lower bounds need the counts. For a named table, its error gives the ways out: `have the trigger delete the rows, which the database counts, rather than truncate the table, or write and delete in two applies, first without --allow-delete`.
- An apply without deletions has no read to compare with, so a `TRUNCATE` there shows only in what the database counted after it.

A write that finds fewer rows than the plan shows:

- A statement must still write the rows that its pick took (ADR-0026, ADR-0037): a trigger that skips a row, or a policy that hides one, stops the apply as before.
- A deletion whose pick takes fewer rows than the plan shows goes on. Another write of the transaction took the rows first. If it deleted them, the database counted them, and the bound of the deletions holds. If a `TRUNCATE` took them, the count falls short of the plan, or the check of ADR-0063 finds the lock, and the apply stops there with the error of that check. In a declared partition, a deletion whose pick takes fewer rows still stops the apply, as before: the counts of its tree cannot tell a row that another write deleted from one that an update moved to another partition, nor from a deletion in another partition of the tree. Its error names every cause that is left (ADR-0083), a write that deleted the rows or moved them to another partition, `through a trigger, a rule, an event trigger, or an action of a foreign key`, and gives two steps: `delete those rows first, in an apply with --allow-delete whose declaration changes nothing else`, and the advice of the errors of the counts.
- An insert whose pick takes fewer rows goes on in a table of mode `sync` or `upsert` without values of `on_insert`: the comparison before the commit reads every declared value of the rows. The columns that the declaration does not name hold what the other write gave them.
- In a table of mode `insert`, or with values of `on_insert`, an insert that finds fewer rows stops the apply, as before: the comparison does not see those values (ADR-0042). The check of the counts does not run before that stop, so the error names every cause that is left (ADR-0083): a trigger or a rule that writes rows of the table, with the step to change it, and an action `ON UPDATE` of a foreign key that wrote them by changing a column of the match key, with the step `change the referenced key with an UPDATE of your own before the apply, which the action follows`. It no longer advises an apply of the schema of the referenced table alone, which now stops at the counts of the referencing table.
- An update that finds fewer rows goes on, as before (ADR-0042).
- The check of the rows left in place compares the insertions with the rows to insert that the plan shows, not with what the insert wrote.
- After the commit, one line gives every write that found fewer rows, after the lines `Unplanned changes in`:

  ```text
  Fewer than planned: 1 row to insert into m.plan_features was there already, 1 row to delete from a.aa_label was gone already, and 1 row to update of shop.prices held its declared values already, after the other writes of the apply.
  ```

  The line `Applied:` gives what the statements of the apply wrote, as before.

The errors:

- One error names every table whose counts differ, in the order of their schemas and names, without a cut: a line for each table, and a last line with the causes and the step.

  ```text
  kortopi: table shop.category_labels: the database counted 1 deletion in the transaction of the apply, and the plan has 0
  kortopi: table shop.totals: the database counted 1 update in the transaction of the apply, and the plan has 0
  kortopi: the database deleted or updated rows beyond the plan, so the apply stops before its commit: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger does that, or an action ON UPDATE of a foreign key: find what changes these tables, among the triggers, the rules, and the event triggers that the plan names, and change it, or, if it changes them on purpose, name them in allow_unplanned_changes of data/kortopi.toml, as allow_unplanned_changes = ["shop.category_labels", "shop.totals"]
  kortopi: nothing was changed
  ```

- The line of a table gives the numbers as the bound reads: `and the plan has 2` for the deletions, `and the plan allows from 2 to 4` for the updates.
- Where a foreign key with an action `ON UPDATE` references a column that the plan changes, the line of its referencing table names the key: `, which foreign key "labels_category_fkey" (ON UPDATE CASCADE) can make`.
- A table whose counts are below the bound gets its own words. For the deletions they name both causes that are left: `fewer than the plan has, as when an update changes the key of a row that the plan deletes, or a TRUNCATE takes it, which the database does not count`. For the updates they read `fewer than the plan has, as when a TRUNCATE takes rows that the plan updates, which the database does not count`. Where both are below, one phrase names them: `fewer than the plan has, as when an update changes the key of a row that the plan deletes, or a TRUNCATE takes rows that the plan deletes or updates, which the database does not count`. Where an action `ON UPDATE` reaches rows that the apply deletes, the words of the deletions name its key, as `, and foreign key "price_currency_iso_fkey" (ON UPDATE CASCADE) can make such an update`, and the last line then has the action among its causes. For a named table the line adds that the setting allows more, not fewer (ADR-0051).
- Where a line names a key, for its updates or for its deletions, the last line gives the step for it, before the advice to name the tables: `or, where an action ON UPDATE of a foreign key that a line names made the updates, change the referenced key with an UPDATE of your own before the apply, which the action follows`. It is the step that works where the action changes a column of the match key of a declared row, which no declaration can show as the one change that it is (ADR-0042).
- The example of the last line names only the tables that naming lets through. A declared table of mode `sync` with deletions beyond the plan is not among them: a deletion there takes a declared row, or a row that the apply leaves in place, and the comparison or the check of the rows left in place stops the apply all the same. Its line says so, with the steps that can help. In an apply that leaves rows to delete of the table in place: `naming the table does not help, since the row is declared or left in place: remove from the declaration the rows that the trigger deletes, or, where it deletes rows that the apply leaves in place, apply with --allow-delete, or change the trigger`. In any other apply: `naming the table does not help, since the row is declared: remove from the declaration the rows that the trigger deletes, or change the trigger`. The same holds for a tree with a declared partition of mode `sync` whose own counts show deletions beyond the plan.
- The insertions of ADR-0053, and the counts that fall in a tree that the deletions reach, keep errors of their own. The second names what can run the `TRUNCATE`, in the phrase of ADR-0082: `which a TRUNCATE of the table in the transaction does, run by a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger`.
- The advice of every error of the counts, also of those two and of the check of the rows left in place, points to the lines of the plan that name what its run can fire (ADR-0081): `find what <does>, among the triggers, the rules, and the event triggers that the plan names, and change it`.
- Every error of the counts, also that of the counts that fall, names the causes in the phrase of ADR-0082, `a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger`, and an action `ON UPDATE` of a foreign key after it where a table shows more updates than its bound: such an update can be the action of a key whose referenced row a trigger changed, which the apply cannot rule out. The constraint triggers deferred to the commit have run before the check, as the order above says.
- No error of the counts holds a semicolon outside the form of ADR-0083. The error of an insert that finds fewer rows, which joined the advice for the cascade and the advice for a trigger with a semicolon, joins its steps with `or`, and so holds none.

The limit of `--max-delete`:

- The deletions beyond the plan that the database counts in the tables of the setting count against the limit in every apply. The rows of the plan count only with `--allow-delete`, as before.
- `--max-delete` without `--allow-delete` is valid when the settings file names a table in `allow_unplanned_changes`. Without such a table the error of the flags stays (ADR-0027), and names the setting too.
- In an apply whose plan deletes nothing, the error of the limit leaves out the rows of the plan:

  ```text
  kortopi: the deletions of the apply come to 150, more than the limit of 100: 150 deletions beyond the plan in tables that allow_unplanned_changes names, by the counts of the database (150 in app.tier_stats), so the apply stops before its commit: a count of the database can exceed the rows that are gone, since it holds what a block of a trigger rolled back and both halves of a move between partitions: check the triggers and the rules that delete rows of these tables, and if the deletions are right, raise the limit with --max-delete 150
  ```

The plan:

- A plan with a row to insert, to update, or to delete reads the setting and prints its lines (ADR-0051), since the setting matters for every apply that writes. The first line reads `The writes may also delete, update, or insert rows of shop.category_labels and shop.totals beyond what the plan shows, which allow_unplanned_changes in kortopi.toml allows.`
- The comment of the plan as SQL reads `The script does not check or report what its writes change beyond the plan; an apply reports it, and counts its deletions against --max-delete.`
- A plan without a row to write prints none of these lines.

This refines ADR-0026:

- "After each statement, the number of rows that it changed must equal the number that the plan shows for that table and kind." A statement must change the rows that its pick took. The pick of a deletion or of an insert may take fewer rows than the plan shows, where the rules above let it.

This refines ADR-0027:

- "`--max-delete` without `--allow-delete` is a mistake in the flags. A limit without the permission has no effect". It has an effect where the settings name a table, and is valid there.
- "an update of a column that other tables reference fires their `ON UPDATE` actions, which no count shows." The counts show them now, and an action beyond its allowance stops the apply.

This refines ADR-0039:

- "An apply without deletions needs no counts." Every apply that writes needs them.
- "Each table must have lost the rows that the plan deletes from it and the effect counted, and must have been updated between the bounds below, which are 0 and 0 for a table that the effect did not reach." The bounds count from the beginning of the transaction, and hold the updates of the plan and the allowance of the actions `ON UPDATE` too. A tree that holds a foreign table as a partition has no lower bounds, so a deletion of a row of a foreign partition, which that rule stopped, goes on.
- "the batch of their table would pick fewer rows, and its statement, which must delete as many rows as the plan shows (ADR-0026, ADR-0037), would fail." The order of the deletions stays. A pick that takes fewer rows no longer fails, but in a declared partition.

This refines ADR-0042:

- "An insert and a deletion must pick as many rows as the plan shows." A deletion may pick fewer, but in a declared partition, and so may an insert into a table of mode `sync` or `upsert` without values of `on_insert`.
- "A deletion keeps its strict count". Its statement must delete the rows that its pick took. The pick may take fewer rows than the plan shows, but in a declared partition.
- "since just before its first write. The table must have lost no row, and the rows inserted into it must be those that the insert of the apply wrote." The counts run from the beginning of the transaction, and the insertions must be the rows to insert that the plan shows.
- "An apply without such a table needs no counts, as before." Every apply that writes needs them.
- "Tables of mode `upsert` and `insert` may hold rows that the declaration lacks by their nature, and triggers may add or remove such rows; their counts are not read." Their counts are read. A trigger may still add such rows. A deletion or an update of one beyond the plan stops the apply, unless the settings name the table.
- "The cascade writes the row first, so the insert finds no row to insert and stops the apply, as it did before this record." In mode `sync` or `upsert` without values of `on_insert` the insert goes on, and the update of the cascade, which the plan does not show, stops the apply at the check of the counts. In mode `insert`, or with values of `on_insert`, the insert still stops it.
- "With the two tables in two schemas, an apply of the schema of the referenced table alone, with `--schema`, makes the change, and an apply of all then finds nothing to change." That apply now stops at the counts of the referencing table, unless the settings name it. The `UPDATE` of one's own is the way for both cases.
- "A constraint trigger that is deferred to the commit fires after the comparison: what it changes is not compared." It fires after the last write of every apply that writes, before the checks, and the comparison sees what it changed.
- "When an update writes as many rows as the plan shows, but one planned row no longer needed the write and one other declared row did, kortopi writes that other row back to its declared values". The write that changed the other row is an update that the database counts, and the apply stops where the updates then exceed the bound.

This refines ADR-0045:

- "Right before its first move, the apply runs those with `SET CONSTRAINTS ALL IMMEDIATE`" and "This comes after every other check". Every apply that writes runs them after its last write, before its checks, and the moves run nothing more. The error of a constraint that fails there no longer names the moves of the sequences.

This refines ADR-0046:

- "An apply adds no check of its own for them." The check of the counts is one: a deletion or an update of such a row beyond the plan stops the apply, where the database counts it.

This refines ADR-0048:

- "An apply without deletions runs no check after its deletions, and its deferred triggers fire at the commit, as before." Its deferred triggers fire after its last write, before the check of the counts.
- "What a constraint trigger deferred to the commit does stays out of sight in an apply without deletions alone", "holds for an apply without deletions alone", and "This holds for an apply without deletions." None of the three holds for an apply that writes: each runs such triggers before its checks, and counts what they delete and update.

This refines ADR-0051:

- "A plan with rows to delete, after the lines that sum up the effect of the deletions, says in up to three lines", and "A plan without rows to delete has none of these lines: no check that the setting lifts runs then." A plan with a row to write has them, and the first line says "The writes".
- "The script does not check or report what the deletions change beyond the plan": the comment says "its writes".
- "For a named table, the counts since the first deletion may go beyond what the plan counted": the counts run from the beginning of the transaction.
- "the counts of the writes of the apply stay strict (ADR-0042), so a trigger that deletes a row that a later deletion of the apply picks still stops it": it no longer stops it, but in a declared partition.
- The error that says to take a refreshed view out of `allow_unplanned_changes` goes: the apply reports the view as set back.
- "The error of the counts now ends, where naming the table would let the apply pass, with `or, if it changes table <table> on purpose, name the table in allow_unplanned_changes of <dir>/kortopi.toml`." One error names every table, and its last line ends with `or, if it changes them on purpose, name them in allow_unplanned_changes of <dir>/kortopi.toml, as allow_unplanned_changes = [...]`.
- "a plan without rows to delete, or whose settings name no table, reads nothing more." A plan with a row to write, whose settings name tables, makes that read.
- "`7 updates, at most 5 of them by foreign keys`". The most holds the rows to update of the plan too, and the line says whose it is, as above.
- "The setting lets the deletions of an apply change other tables": it lets every write of an apply change them. The rows that the run leaves in place stay as that record protects them.
- "An apply without deletions runs no check of the counts, so the setting has nothing to lift there, and its plan prints no line about it." It runs the check, the setting lifts its upper bounds, and its plan prints the lines.

This refines ADR-0053:

- "So a relation of a tree that the deletions reach, or of a table or a materialized view that the setting names, whose counts the apply reports, of which the database counts fewer deletions, updates, or insertions at the check than at the first deletion stops the apply". A named relation whose tree the deletions do not reach no longer stops it.
- "find the trigger, the rule, or the constraint trigger that inserts rows into table app.orders, on that table or on another, and change it": the advice points to the lines of the plan, as above.

This refines ADR-0063:

- "What a trigger of an insert or an update of the apply, not deferred to the commit, does before the first deletion: the first read sees the relations as it left them." The rows that it deletes and updates are counted now, from the beginning of the transaction. The rest of what it does stays as that record and ADR-0082 leave it.

This refines ADR-0082:

- "The errors of the counts, such as `after its first deletion, the database counted 1 insertion in table app.orders for the transaction`, keep their words." They name an event trigger among the causes now, in the phrase of that record, and their advice points to the lines of the plan, as above.
- "Bad, because the errors of the counts of ADR-0053 still name a trigger, a rule, or a constraint trigger, and no event trigger, a known limit." The known limit ends.

This differs from ADR-0080, which is `proposed`, in these sentences, and ADR-0080 takes them in before it is accepted:

- "The lower bounds stay as they are: the deletions and the updates that the foreign keys of the deletions must make (ADR-0039), and a write of the apply that finds its rows written already (ADR-0042)." The first stay, but in a tree that holds a foreign table as a partition, where no lower bound holds. A write that finds its rows written already goes on, as above.
- "in a declared table whose rows to delete the apply leaves in place, from the first write (ADR-0042)": from the beginning of the transaction, with the read that every bound uses.
- "the error ends with the same advice: change the trigger, or name the table in `allow_unplanned_changes`": the advice names only the tables that naming lets through.
- "A trigger of its writes may delete rows of a table that the setting names." It may also empty such a table with `TRUNCATE`, which the apply reports where it can see it.
- "The checks of ADR-0048, ADR-0053, and ADR-0063 stay, in an apply that deletes, as they are, from the first deletion." and "ADR-0053 stays as it is: its rules count from the first deletion, as before." They still count from the first deletion. A named relation whose tree the deletions do not reach no longer stops the apply, and the errors of ADR-0053 name the causes and the advice as above.

### Consequences

- Good, because a trigger that deletes or updates a row that the plan does not show stops the apply whichever write fires it, in an apply with or without `--allow-delete`.
- Good, because a trigger that does a write of the plan before the apply does it no longer stops the apply, and the names of the tables no longer decide whether an apply commits.
- Good, because naming a table in the settings never makes an apply stop that would commit without the name, where the deletions do not reach the table.
- Good, because one failed apply names every table that changed beyond the plan, and the setting that lets it through.
- Good, because the cascade of a foreign key into a column of the match key of a table of mode `upsert`, which only the count of the insert stopped, is found as the update that it is.
- Good, because the check costs an apply without deletions one round trip more than before, and an apply that deletes none.
- Good, because an apply that updates a row of a partition that is a foreign table commits as before: the lower bounds would have stopped it.
- Bad, because it is a breaking change, as ADR-0080 says: an apply that commits today stops when a trigger of its inserts or updates deletes or updates a row beyond the plan, until the settings name the table.
- Bad, because an update of a column that a foreign key with an action `ON UPDATE` references stops the apply where the action changes rows of a table that the plan does not update, such as a table that is not declared, until the settings name that table. The apply of the schema of the referenced table alone, which ADR-0042 gave as the way for two schemas, stops too.
- Bad, because a trigger `AFTER INSERT` or `AFTER UPDATE` that updates the row that fired it, as one that fills a column with an `UPDATE` does, makes an update beyond the plan, and stops the apply although the row ends as declared. The team names the table, which lifts every upper bound for it, or moves the work into a trigger `BEFORE`.
- Bad, because every apply that writes needs `track_counts` on, and runs the constraints that wait for the commit before its checks, so a constraint trigger deferred to the commit fires earlier than it did.
- Bad, because a deletion in a declared partition still stops where a trigger deleted its row first.
- Bad, because a row that another write inserted first commits with the values that this write gave to the columns that the declaration does not name, where the insert of the apply would have given them their defaults.
- Bad, because the line after the commit cannot tell a `TRUNCATE` in an apply without deletions, and gives only what the database counted after it.
- Bad, because the bounds of the updates stay loose in four cases where an action `ON UPDATE` reaches a declared table, which the rules name: a default that the apply does not read, a row that two keys reach, a column of the key that rounds, and a row that another write changes before the action. A row that the plan does not show can change within them.
- Bad, because a key of a table to itself whose referenced row another action changes, in a statement of its own, writes a row that the allowance does not count, and stops an apply that did what its plan shows, until the settings name the table.
- Bad, because a tree with a foreign table as a partition has no lower bounds, what happens in the foreign partition is in no count, and its upper bounds are loose by the rows that the plan writes there. An apply that deletes a row of a foreign partition, which stopped before, commits now.
- Bad, because the errors of the check of the counts, the error of `track_counts`, and the lines of the setting in a plan change their words, which a script that reads them must follow.

### Confirmation

Tests hold the rules, and `make check-all` runs them against PostgreSQL 15 to 18:

- `TestApplyStopsOnRowsThatATriggerOfAWriteChanges` runs, for each kind of write of an apply with and without `--allow-delete`, a trigger that deletes and one that updates a row of another table, of its own table, and a row that the declaration lacks in a table of mode `upsert`, and expects the stop and the whole error. It names the same tables in the settings, and expects the commit and the lines after it.
- `TestApplyGoesOnWhereAWriteFindsItsRowsWritten` holds both cases of issue 145 with both names of the table, the cases where the insert still stops (mode `insert`, values of `on_insert`), the cascade into a column of the match key in each mode, the line `Fewer than planned`, and a declared partition whose row to delete a trigger moves to another partition, which stops.
- `TestApplyCountsTheActionsOnUpdate` holds an action between two declared tables that change together, which commits, and one that changes a row that the plan does not show, in a declared table and in one that is not declared, which stops with the key named. It holds rows that the plan points to another referenced row beside rows that the action changes, which stops, and a row that the plan deletes and the action updates first, which commits. It holds rows that an action `CASCADE` or `SET NULL` leaves as declared beside a trigger that writes as many rows that the plan does not show, which stops, with keys of two columns and of another type than the referenced column, rows that the action writes and the update of the apply writes again, which commit, and the same trigger beside an action `SET DEFAULT`, which commits. It holds a reached row whose column of the key the declaration does not hold and that the plan updates in another column, and keys whose columns have different collations, one of them nondeterministic on the versions that allow such a key, which commit, or stop beside the trigger.
- `TestApplyReportsATableOfTheSettingThatATriggerEmpties` holds the case of issue 144 and its variants, a refreshed view, and a tree that the deletions reach, which still stops.
- `TestApplyNamesEveryTableBeyondThePlan` holds an error of three tables, one of them a declared table of mode `sync` that naming does not help.
- `TestApplyLimitsTheDeletionsBeyondThePlan` holds the limit in an apply without `--allow-delete`, and the flags.
- `TestApplyCountsTheReportedCasesCommand` holds the output and the exit status of the command for the three cases of issue 208, the `TRUNCATE` of issue 142, and the deletion of a declared row of issue 159.
- `TestApplyThroughAForeignPartitionCommand` holds an update, a deletion, and an insert of a row of a foreign partition, which commit, a deletion beyond the plan in a local partition of the same tree, which stops, and an update beyond the plan in a local partition beside an update of the plan in the foreign partition, which commits.
- `TestApplyNeedsTrackCounts`, `TestDeferredConstraintsRunBeforeTheChecks`, and the tests of the lines of the setting in a plan hold the rest.
- A test reads the counts at the beginning in a connection that has counted rows before the transaction, and shows that they do not enter the check.

## Pros and Cons of the Options

### Count from the beginning of the transaction in one check before the commit, and let a write that finds fewer rows go on where the counts and the comparison hold the result

- Good, because one read serves every bound, and the bound of a table is one sum.
- Good, because the stops in vain of the strict counts end where another check holds the result.
- Bad, because the insert keeps two rules, by the mode and by `on_insert`.

### Count from the beginning of the transaction, and keep the strict counts of the writes

- Good, because the rules of ADR-0042 stay.
- Bad, because the wider check adds applies that stop, and the stops in vain stay beside them: a trigger that does what the plan shows stops the apply, and the names of the tables decide.

### Let a write that finds fewer rows go on first, and widen the check in a later release

- Good, because the first release breaks nothing.
- Bad, because between the two releases a cascade into a column of the match key of a table of mode `upsert` commits an update that the plan does not show.

### Allow each table as many more updates as the plan writes rows there

- Good, because a trigger that updates the row that fired it commits without a setting.
- Bad, because a trigger could then update a stored row that the plan does not show whenever the plan writes a row of the table, which is what the check is for.

## More Information

- ADR-0080 proposes the guarantee that this check holds, and ADR-0081 the names of the triggers that the last line of the error points to.
- ADR-0082 put the read of the schema of the tables that the deletions reach into the round trip that read `track_counts` before the first write. The setting is now read with the counts at the beginning of the transaction, and the round trip before the first write is made only where the apply needs that schema, or the table at the top of a declared partition.
- ADR-0039 and ADR-0053 decide the bounds of the effect of the deletions, and ADR-0042 the comparison before the commit and the check of the rows left in place.
- [The cumulative statistics views of PostgreSQL](https://www.postgresql.org/docs/current/monitoring-stats.html) describe `pg_stat_xact_user_tables`.
