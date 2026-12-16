---
status: accepted
date: 2026-12-16
---

# ADR-0081: Name in a plan the triggers, the rules, and the event triggers that the run can fire

## Context and Problem Statement

A plan follows foreign keys, and cannot follow a trigger, a rule, or an event trigger: their functions are code.
ADR-0080 proposes that a plan name the ones that its run can fire, so that a team learns from the plan where to look, and leaves the lines to this record: their words, their place in the plan, how a long list is cut, the queries that read the names, and what the plan as SQL says.

Today nothing in a plan says that a trigger will fire. The declared table `catalog.plans` has a trigger `plans_audit` on every write, the table `billing.subscriptions` that references it has a trigger `subscriptions_log` on deletions, and the database has an event trigger `ddl_audit` on DDL commands. A plan that inserts, updates, and deletes rows of `catalog.plans` shows the rows, and what the foreign keys do with the deletion, and no word of the three.

kortopi reads triggers in three places already, each for one purpose: after a failed write, whether a trigger of the table could have caused it; in the walk of the deletions, whether the triggers of a foreign key are disabled (ADR-0039); and after the deletions, the triggers of the tables of the walk as text to compare (ADR-0048). It reads the rules of a declared table, and stops on one (ADR-0038). It reads no event trigger.

Which triggers, rules, and event triggers does a plan name, where and in which words, and how does it read them?

## Decision Drivers

- A name that the plan gives is one that the database can fire in this run, and a trigger that the database fires directly for a write of the plan is named. A list that names more than can fire is read past, and one that names less misleads.
- The lines grow with the plan, not with the schema: a table that the plan does not write adds no line.
- The plan as text and the plan as SQL name what their own statements fire, which differs for an update.
- No new privilege, no object in the database (ADR-0010), and no lock that a plan does not take today.
- The lines change no exit status, and no line that a script of a team reads today.

## Considered Options

- One group of lines after the summary: a line for each table whose triggers a change can fire, and a line for the event triggers
- A line in the block of each table, under its count line
- One sentence that says how many triggers can fire, and a flag that lists them
- Name the functions instead of the triggers

## Decision Outcome

Chosen option: "One group of lines after the summary: a line for each table whose triggers a change can fire, and a line for the event triggers", because the triggers of a table that a foreign key reaches belong to no block of the plan, the event triggers belong to no table, and one group holds all three in one place, which the plan as SQL can repeat in its header.
It carries out the rules of ADR-0080 for the names, with the differences that the last rules list, and refines ADR-0029.

The lines:

- After the lines that sum up the plan, the effect of the deletions, and the tables of `allow_unplanned_changes`, and before the line of the stored rows that the declaration lacks (ADR-0046), a plan that writes prints:

  ```text
  Plan: 1 to insert, 1 to update, 1 to delete in 1 table.
  Through foreign keys, the deletion also deletes 2 rows and changes 1 row.
  The changes can fire these triggers, and the plan does not show what they do:
    catalog.plans: plans_audit (INSERT, UPDATE, DELETE), plans_touch (UPDATE)
    billing.invoices, through a foreign key: invoices_stamp (UPDATE), rule invoices_redirect (UPDATE)
    billing.subscriptions, through a foreign key: subscriptions_log (DELETE)
  The run can fire these event triggers, and the plan does not show what they do: ddl_audit (ddl_command_end), greet (login).
  ```

- A line follows the first for each relation that carries a trigger or a rule to name, indented by two spaces: the tables that the plan writes first, in the order of the plan, each followed by its partitions that carry triggers of their own, by schema and then by name; then the relations that only a foreign key reaches, by schema and then by name, with the words `, through a foreign key`. A table that the plan writes and that a foreign key reaches too has one line, among the first, with the kinds of both.
- The first line says `these triggers`, `these rules`, or `these triggers and rules`, after what the lines under it hold.
- A line names the triggers of its relation in the order of their names, which is the order in which PostgreSQL fires those of one kind, and after them its rules, each with the word `rule`. After each name come, in parentheses, the kinds of write of this run that can fire it, in the order `INSERT`, `UPDATE`, `DELETE`.
- The line of the event triggers names them in the order of their names, each with its event.
- Where a step of the walk of the deletions has an effect that is not known (ADR-0039), the walk goes no further there, and the names stop with it: the triggers of the table of the step are named, and nothing behind it. One more line says so: `Where the plan cannot tell what a foreign key reaches, the names of the triggers and the rules stop there.` The same line is printed where the names stop behind an action `ON UPDATE`, as a rule below says.
- No list is cut. The lines name every trigger: a name that is left out is the one that a team would have needed.
- A name is printed as a plan prints the name of a constraint, with the same escapes.
- A plan without a trigger, a rule, or an event trigger to name prints none of these lines, but for the line of a step that is not known: it is printed wherever the names stop, also alone. A plan without a row to insert, update, or delete prints none either, and does not read the names: its run ends with a rollback, also as an apply, so what an event trigger wrote for its temporary tables is rolled back with it.
- The plan of an apply is the plan (ADR-0051): it prints the lines before its writes, also without `--allow-delete`, where the triggers of the deletions that it leaves out are named with the rest.
- The lines change no exit status. They begin with none of the words that the reference gives to scripts, `Plan:` and `Not declared:`.

A trigger of a table that the plan writes:

- For a table with rows to insert, a trigger of `INSERT`; with rows to update, a trigger of `UPDATE`; with rows to delete, a trigger of `DELETE`. An apply sends no statement of a kind without rows, so no trigger of that kind fires.
- The trigger is not internal, and fires in a session whose `session_replication_role` is `origin`, as an apply requires: `tgenabled` is `O` or `A`. A constraint trigger that a team created counts; the triggers that enforce a foreign key do not.
- A trigger `UPDATE OF` certain columns is named when the update sets one of them. An apply sets every compared column (ADR-0026), and the plan as SQL only the columns that differ (ADR-0029), so each form names its own. A stored generated column changes with the columns that it reads, so a trigger `UPDATE OF` such a column counts when the update sets one of those.
- For a declared partitioned table, the row triggers of its partitions at every depth are named too, since the plan does not know which partition holds a row. A statement trigger of a partition is not named: PostgreSQL fires the statement triggers of the table that the statement names, and not those of its partitions. A trigger that partitions have from a partitioned table is named once, with the highest table that has it among the table of the statement and its partitions.
- Where an update of the plan changes the value of a column of a partition key of the tree of a declared partitioned table, PostgreSQL can move the row to another partition with a deletion and an insertion: the row triggers of `DELETE` and of `INSERT` of the partitions are named too, with those kinds. A key that is an expression counts as changed by every update.
- A trigger with a condition is named: it can fire.

A trigger of a table that a foreign key reaches:

- The walk of the deletions (ADR-0039) meets the foreign keys that reference the rows to delete, at every level. For each key that it meets whose action writes, the triggers of its referencing table are named: of `DELETE` for `ON DELETE CASCADE`, and of `UPDATE` for `SET NULL` and `SET DEFAULT`, with `UPDATE OF` held to the columns that the action sets.
- PostgreSQL runs the action as a statement on the referencing table for each row that is deleted, also where no row references it. So a statement trigger of the referencing table is named for every such key that the walk meets, and a row trigger only where the walk counts rows.
- For a step whose rows the walk cannot count (ADR-0039), PostgreSQL runs the action all the same: the row triggers of its table are named with the statement triggers. For a key whose triggers are disabled, PostgreSQL runs no action, so nothing is named for it, and the line above is not printed for it.
- Where `SET NULL` or `SET DEFAULT` can move a row to another partition, as the walk knows (ADR-0053), the row triggers of `DELETE` and of `INSERT` of the partitions are named too.
- An update of the plan that changes the value of a column that a foreign key references, of another table or of the table itself, with the action `ON UPDATE CASCADE`, `SET NULL`, or `SET DEFAULT`, fires that action: the triggers of `UPDATE` of the referencing table are named, row triggers and statement triggers, since a plan does not count the rows of such an action, with `UPDATE OF` held to the columns of the key. Where a column of the key is in a partition key of the referencing table, the row triggers of `DELETE` and of `INSERT` of its partitions are named too. The names stop at that table: a plan does not follow the actions `ON UPDATE` (ADR-0027), and a key that references the columns that such an action changes is not followed. Where such a key exists, the line of a step that is not known is printed, as it is for a step of `SET NULL` or `SET DEFAULT` whose columns another key references. A key whose triggers of the action are disabled, or that is not enforced, runs no action, and nothing is named for it.
- The partitions of a referencing table count as those of a table that the plan writes.

Rules:

- A foreign key also fires the rules of the table that it reaches (ADR-0039). They are named with its triggers, for the kind of write of the action, when they fire in a session of `origin`, as ADR-0038 reads those of a declared table.
- A rule of a declared table that a write of its mode would fire stops the plan before any line (ADR-0038), so no line names such a rule. A declared table that a foreign key reaches can have a rule for a kind of write that its mode never makes, which stops no plan: that rule is named.

Event triggers:

- An event trigger is named when it is enabled for a session of `origin`, `evtenabled` is `O` or `A`, and its event is one that a run of kortopi raises:
  - `ddl_command_start` and `ddl_command_end`, when the trigger has no tags, or one of `CREATE TABLE`, `CREATE TABLE AS`, and `DROP TABLE`, the commands that kortopi sends for its temporary tables;
  - `sql_drop`, when the trigger has no tags, or the tag `DROP TABLE`;
  - `login`, which fires for each connection of the run, where the server has such triggers.
- Where the setting `event_triggers` of the session is `off`, which PostgreSQL 17 and later have, no event trigger fires, and none is named.
- The line says `can fire`: a run sends `DROP TABLE` only for a declared table with a column of a date or time type, and the lines do not tell such a run from another.
- A login trigger has fired by the time a plan can name it, and for the second connection of an apply that deletes (ADR-0048) it fires once more.

The queries:

- One new read of the session, after the walk of the deletions and before the plan is printed, gives the names: the triggers from `pg_trigger`, the partitions from `pg_inherits`, the keys of partitions from `pg_partitioned_table`, the foreign keys with an action `ON UPDATE` from `pg_constraint`, the rules from `pg_rewrite`, and the event triggers from `pg_event_trigger`, with the names of relations, columns, and functions from `pg_class`, `pg_namespace`, `pg_attribute`, and `pg_proc`, the columns that a generated column reads from `pg_attrdef` and `pg_depend`, and the setting `event_triggers`. Every role may read them, and the read takes no lock on a table.
- The read is in the snapshot of the plan. A trigger that another session creates after it is not named, as a foreign key that it adds is not walked; an apply that deletes compares the triggers of the tables of the walk after its deletions (ADR-0048), and no other apply does.
- A plan that writes nothing does not read them.

The plan as SQL:

- The header of the script holds the lines of the triggers and the rules as comments, after those of `allow_unplanned_changes`, with the triggers `UPDATE OF` that its own updates fire, and the line of a step that is not known.
- The header leaves out the line of the event triggers. The statements of the script are no DDL commands, so they raise none of those events, and a login is the doing of the session that runs the script.
- The header names the triggers of the deletions too, and of what the deletions do through foreign keys, though the script holds the deletions as comments, as its header sums up their effect (ADR-0039). They fire once a person runs those statements.
- The script fires what a session that runs it fires. A session with another `session_replication_role` fires other triggers, and the header says for which setting the names hold: `The names are those of a session whose session_replication_role is origin.`

This refines ADR-0029:

- "It says that the script is the difference at the moment of the plan, gives the counts, and says that the statements belong in one transaction": the header also names the triggers and the rules that its statements can fire, after the lines of `allow_unplanned_changes` (ADR-0051).

This differs from ADR-0080, which is `proposed`, in these sentences. The tests against PostgreSQL and the writing of the lines showed more than its rules say, and ADR-0080 takes these in before it is accepted:

- "say in a line that what these do beyond the deletions and the updates that the apply checks is not in the plan": the line says that the plan does not show what they do. The check of every apply that ADR-0080 proposes does not exist yet, and the line holds without it.
- "for a partitioned table, also the triggers of the partitions that hold these rows": the row triggers of every partition, since a plan does not know which partitions hold the rows, and no statement trigger of a partition, since PostgreSQL fires none.
- "a trigger of `DELETE` where they delete rows, and a trigger of `UPDATE` where `SET NULL` or `SET DEFAULT` changes them": a statement trigger also where the key has no referencing row, since PostgreSQL runs the statement of the action all the same, and a row trigger also where the walk cannot count the rows.
- "a foreign key with an action `ON UPDATE` on a column that the plan updates": on a column whose value an update of the plan changes, since PostgreSQL runs the action only then.
- "A plan, and the plan that an apply prints before its writes, name the triggers and the event triggers that the run can fire": the plan as SQL names no event trigger, and a plan without a row to write names none, as the rules above say. Such an event trigger that the output lacks is no defect by the rule of ADR-0080 for a name that the output did not give.
- The confirmation of ADR-0080 gives `TestPlanNamesTheTriggersThatCanFire` the cases of a partition, of a row that moves between partitions, and of a disabled trigger. The tests of `internal/postgres` that this record names hold them, and the test of the command holds the output of the three commands.

### Consequences

- Good, because a team sees in the plan, before any write, each trigger, rule, and event trigger that the run can fire directly, by the name under which the database shows it, with the write that fires it.
- Good, because the triggers of the tables that only a foreign key reaches are named, which no block of the plan shows today.
- Good, because an event trigger, which belongs to no table, shows in the plan of every run that writes.
- Good, because the lines grow with the tables that the plan writes and reaches, and a database without triggers sees no new line.
- Bad, because a plan of a table with triggers gains lines on every run, for triggers that mostly do what the team wants.
- Bad, because the lines name more than fires in these cases:
  - the row triggers of every partition of a declared partitioned table, where the rows go to some;
  - the event triggers on `sql_drop`, and those on DDL commands whose only tag is `DROP TABLE`, where a run drops no table;
  - the row triggers of a move between partitions, where no row moves;
  - the row triggers of a table that an action `ON UPDATE` or a step that is not known reaches, where no row references the values that change;
  - the triggers of the deletions, in the plan of an apply without `--allow-delete`, which leaves the deletions out, and in the header of the plan as SQL, which holds them as comments.
- Bad, because the names stop at the first trigger and at the first action `ON UPDATE`: what a named trigger fires in turn, and a second key behind an action `ON UPDATE`, are not named.
- Bad, because no list is cut: a declared partitioned table whose partitions each carry a trigger of their own gets a line for each.
- Bad, because a plan without a row to write names no event trigger, though the triggers on DDL commands ran for its temporary tables, and a login trigger ran for its connection, in a transaction of its own that the rollback of the plan does not undo.
- Bad, because a plan that writes reads the catalogs once more.
- Bad, because the output of a plan changes for every database with triggers, and a team that compares the text of plans sees a difference.

### Confirmation

- `TestRender` in `internal/plan` holds the lines in golden files: `triggers.golden`, with tables that the plan writes, partitions, relations that a foreign key reaches, rules, and event triggers, and `triggers_unknown.golden`, with the line of a step that is not known. `TestTriggerLines` holds the order, the kinds, and the triggers `UPDATE OF` of each form.
- `TestWrite` in `internal/script` holds the comments of the header in `triggers.golden`.
- Integration tests against PostgreSQL 15 to 18 in `make check-all`, in `internal/postgres`:
  - `TestTriggers` reads the names from a schema with a trigger of each kind, row and statement triggers, a trigger `UPDATE OF`, a trigger with a condition, a disabled trigger, one that fires only in a session of `replica`, and one that fires always, a constraint trigger, the triggers of a partitioned table and of its partitions, a foreign key of each action `ON DELETE` and `ON UPDATE`, a rule of a referencing table, also of a declared one for a kind of write that its mode never makes, and event triggers of each event, with and without tags.
  - `TestNamedTriggersCoverThoseThatFire` gives every trigger, rule, and event trigger of such a schema a function that records its name, runs an apply with `--allow-delete`, and fails when a name was recorded that the plan did not print, or when the plan printed a name that was not recorded. It holds the rule of the statement triggers of a key without referencing rows, of a row that moves between partitions, and of a rule of a declared table for a kind of write that its mode never makes.
  - `TestTriggersOfActionsOnUpdate` holds the names of the actions `ON UPDATE`: a key of the table itself, each action, a row that an action moves between partitions, a key that runs no action, and a second key behind an action, where the names stop.
  - `TestTriggers` also holds that the read takes no lock on a table.
  - `TestTriggersStopWhereTheWalkStops` holds the names at a step that is not known, and at a key whose triggers are disabled.
  - `TestEventTriggersOfARunThatRollsBack` holds that what an event trigger on DDL commands wrote is rolled back with a plan, and with a plan and an apply without a row to write, and that what a login trigger wrote stays, once for each connection of the run, also for the second connection of an apply that deletes.
- `TestPlanNamesTheTriggersThatCanFire` in `cmd/kortopi`, which ADR-0080 names, runs `plan`, `plan --format sql`, and `apply` against each version, also an apply without `--allow-delete`, and compares the whole output.

## Pros and Cons of the Options

### One group of lines after the summary: a line for each table whose triggers a change can fire, and a line for the event triggers

- Good, because one place holds the triggers of the declared tables, of the tables that foreign keys reach, and the event triggers.
- Good, because the header of the plan as SQL repeats the group as it is.
- Bad, because the triggers of a table stand apart from the block that shows its rows.

### A line in the block of each table, under its count line

- Good, because the triggers stand with the rows whose write fires them.
- Bad, because a table that only a foreign key reaches has no block, and an event trigger has no table, so two more places would hold the rest.
- Bad, because the block of a table is what a team reads row by row, and a line of names under each makes every block longer.

### One sentence that says how many triggers can fire, and a flag that lists them

- Good, because the output of a plan grows by one line.
- Bad, because a number names nothing: the team would run the plan again with the flag, each time, to see whether the triggers are those of the last run.
- Bad, because an apply prints its plan once, before its writes, and a flag that a pipeline does not pass leaves the names out of its log.

### Name the functions instead of the triggers

- Good, because the function is the code that a team reads.
- Bad, because one function serves many triggers, with arguments and conditions that differ, and the catalogs, `\d` of psql, and the errors of PostgreSQL show a trigger by its name and its table.

## More Information

- [Overview of Trigger Behavior](https://www.postgresql.org/docs/current/trigger-definition.html), for what fires a trigger, the order by name, and a row that moves between partitions
- [pg_trigger](https://www.postgresql.org/docs/current/catalog-pg-trigger.html), [pg_rewrite](https://www.postgresql.org/docs/current/catalog-pg-rewrite.html), and [pg_event_trigger](https://www.postgresql.org/docs/current/catalog-pg-event-trigger.html), which the read queries
- [Overview of Event Trigger Behavior](https://www.postgresql.org/docs/current/event-trigger-definition.html), for the events and the commands that raise them
- The reference for users: [docs/reference/plan.md](../reference/plan.md#the-triggers-that-a-run-can-fire)
