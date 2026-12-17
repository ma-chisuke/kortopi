---
status: accepted
date: 2026-12-17
---

# ADR-0082: Name the cause in the errors where the transaction of an apply, or an event trigger, acts

## Context and Problem Statement

Four errors named the wrong cause, or no cause, where the transaction of an apply changed the schema, or where an event trigger acted.

- A schema change that a trigger of the deletions makes in the transaction of the apply reached the comparison of ADR-0048. That comparison reads the newest catalogs through a second connection, which does not see what the transaction did. So the error named the opposite change, made by another session, and said to run the apply again, which cannot help: a trigger that drops itself, as a trigger meant to run once does, was named as one that another session created. ADR-0063 stops the apply earlier where the change takes a lock in `ACCESS EXCLUSIVE` mode, or renames, drops, detaches, or attaches a relation. A trigger, a rule, or a foreign key that a trigger creates, adds, enables, disables, or renames takes no such lock, and still came to the comparison. A trigger that drops itself takes the lock, and the error named the lock alone: `truncates, changes, or locks table app.plans`.
- A declared table with rows to delete that a trigger of an earlier deletion renames, moves, or drops does not come to the check of ADR-0063. The apply picks the rows of each table by its name, so it stopped there with the bare error of PostgreSQL, `relation "app.a" does not exist`.
- The errors of the check of ADR-0063 named a trigger, a rule, or a constraint trigger as the cause, and no event trigger. The apply creates a temporary table for the rows of each deletion, with `CREATE TEMPORARY TABLE ... AS`, in its transaction, and that command fires the event triggers on DDL commands (ADR-0081).
- A DDL command of kortopi, the creation or the drop of a temporary table, that failed in the function of an event trigger gave an error that named a table that the run never touches, such as `permission denied for table ddl_log`, and not the event trigger.

How does an error tell a change of the transaction of the apply from one of another session? How can the apply explain a pick that finds no relation? How do the errors name an event trigger?

## Decision Drivers

- An error names no cause that was not established. Where two causes cannot be told apart, it names both and the step that tells them apart (ADR-0055).
- A change that another session made stays a change of another session, as ADR-0048 and ADR-0063 name it.
- An apply that commits sends no more round trips, and kortopi needs no new privilege and creates no object (ADR-0010).
- One phrase names the causes, and one phrase gives the advice, in every error of the check after the deletions ([guide](../guides/messages.md)).
- A read that explains an error never hides the error when the read fails.

## Considered Options

- Read the schema of the tables that the deletions reach in the transaction before the first write too, and compare the versions of its rows with those of the read after the deletions
- Tell a change of the transaction from one of another session by the locks of the transaction alone
- Keep the errors, and list the cases as known limits

## Decision Outcome

Chosen option: "Read the schema of the tables that the deletions reach in the transaction before the first write too, and compare the versions of its rows with those of the read after the deletions", because both reads see the snapshot and what the transaction wrote, so a row that differs between them is one that the transaction wrote, and the first read rides in a batch that the apply sends anyway.

A change that the transaction made:

- Before its first write, the apply runs the query of ADR-0048 in its transaction, over the tables that the deletions reach. It goes in the batch that reads the setting `track_counts` before the first write (ADR-0039), so it costs no round trip. The inserts and the updates of the apply come after it (ADR-0026), so a change that a trigger of an insert or of an update makes to the schema of those tables is named as a change of the transaction too. The query now also gives the OID of each object, and holds the state of a trigger or a rule, whether it is enabled, apart from its definition.
- After the deletions, the check of ADR-0063 runs the query again, over the same tables. The comparison of ADR-0048 compares this second read with the newest catalogs, and does not run the query a third time.
- The two reads compare the objects by their OIDs, and a partition by its table and its partitioned table. An object that only the second read holds is one that the transaction created or added. One that only the first read holds is one that the transaction dropped. One whose row differs is one that the transaction changed or renamed. A table of the walk that the second read no longer names is one that the transaction dropped.
- Another session cannot add or take away a version of a row that the snapshot shows. Where another session changed the row of an object after the snapshot, and the transaction then changed it again, the transaction sees two versions of the row, as in ADR-0063. The reads compare what the versions of each object hold: its name, its definition, its state, and its tables. Where that differs between the two reads, and either read sees more than one version, the transaction and another session both changed the object. Where both reads see versions that hold the same, as one version before the first write and two alike after the deletions, they show no change of the transaction: the version that it wrote holds what the snapshot shows, so the object holds what it held at the first read, and what another session did is left to the comparison of ADR-0048, which reads the newest catalogs.
- A change that the transaction alone made stops the apply before its commit. It ranks after the rules of ADR-0063 that name a relation dropped, renamed, moved, detached, or attached, and before the rule of a lock: a change such as `DROP TRIGGER` takes that lock, and the change says more than the lock does. The error names the first change, as it was made, and counts the others:

  ```text
  kortopi: the transaction of the apply changed the schema of the tables that the deletions reach: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger dropped trigger "plans_once" of table app.plans while the apply ran, so the deletions may have done other than the plan shows: the apply stops before its commit, and nothing was changed: find what drops trigger "plans_once" of table app.plans, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
  kortopi: nothing was changed
  ```

  The change says one of these, and the advice says the same in the present tense, such as `drops`, `creates`, or `renames`:

  - `dropped trigger "<name>" of table <table>`, and the same for a rule, a foreign key, and a constraint;
  - `created trigger` or `rule "<name>" of table <table>`;
  - `added foreign key "<name>" of table <table>, which references table <table>,`, and `added constraint "<name>" of table <table>`;
  - `renamed trigger "<name>" of table <table> to "<name>"`, with `, and changed it` when the definition or the state changed too;
  - `disabled trigger "<name>" of table <table>`, `enabled trigger "<name>" of table <table>`, or `enabled trigger "<name>" of table <table> for other values of session_replication_role`, and the same for a rule;
  - `changed trigger "<name>" of table <table>`, with `, and disabled it` and so on when the state changed too;
  - `changed foreign key` or `constraint "<name>" of table <table>, or enabled or disabled its triggers,`;
  - `attached or created partition <partition> of table <table>`, or `detached or dropped partition <partition> of table <table>`.

  The order is that of ADR-0048: a partition before its objects, and an object before those that PostgreSQL made from it, such as the triggers that it clones on partitions. An object that the transaction dropped comes before one of the same name that it created. When there are more changes, `, and made <n> more changes to that schema` follows `while the apply ran`.
- An object that the transaction and another session both changed stops the apply with an error that names both, and says to run the apply again first: a change of another session does not come back, and one of a trigger does. It ranks with the rule of ADR-0063 for a name that the check cannot tell apart:

  ```text
  kortopi: another session changed trigger "orders_audit" of table app.orders after the apply began, and a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger changed it again in the transaction of the apply, so the apply cannot tell what either did to it: the apply stops before its commit, and nothing was changed: run the apply again, and make schema changes before an apply, not while it runs; if it stops again, find what changes trigger "orders_audit" of table app.orders, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
  kortopi: nothing was changed
  ```

- A change that another session alone made keeps the error of ADR-0048. Where another session changes one object and the transaction another, the change of the transaction comes first, with its own error.

A declared table that an earlier deletion renamed, moved, or dropped:

- For each deletion after the first, of a table that the first read of ADR-0063 saw, the batch of the deletion sends two reads before its pick. One reads the row of the relation and of its schema, as the second read of ADR-0063 does. The other reads the locks in `ACCESS EXCLUSIVE` mode of the transaction on the relation and on its schema. They see the relation after the earlier deletions and their triggers, and before the pick, in the same round trip.
- A pick that fails with SQLSTATE `42P01`, `undefined_table`, gets the error of the rules of ADR-0063 for that relation, from those reads: dropped, renamed, moved to another schema, or its schema renamed. PostgreSQL gives `42P01` for a schema that was renamed too, as `relation "app.a" does not exist`, and not `3F000`:

  ```text
  kortopi: table app.a, whose schema decides what the deletions do, is named app.a_old in the transaction of the apply: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger renamed it while the apply ran, so nothing was written: find what renames table app.a, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
  kortopi: nothing was changed
  ```

- Where the reads find none of these four, as a lock alone, a partition detached or attached, or nothing, the pick keeps its own error. Such a finding leaves the name of the table to the relation, so it does not explain a relation that a statement did not find, and such an error can come from another relation, such as one that an event trigger reads.
- The reads cannot come after the failure. The transaction whose statement failed can read nothing. A rollback takes the rename back. A second connection does not see what the transaction did.

The causes and the advice:

- The errors of the check of ADR-0063, the error of a dropped table of ADR-0053, and the two errors above name the cause in one phrase: `a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger`.
- Their advice says, in one phrase: `find what <does>, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it`.
- An error that cannot tell another session from the transaction names the other session first: `the apply cannot tell whether the other session renamed it, or <the causes> did`. Its advice begins with `run the apply again, and make schema changes before an apply, not while it runs; if it stops again,`.
- The errors of the counts, such as `after its first deletion, the database counted 1 insertion in table app.orders for the transaction`, keep their words.

A DDL command of kortopi that fails:

- kortopi sends these DDL commands for its temporary tables: `CREATE TEMPORARY TABLE ... AS`, with the command tag `CREATE TABLE AS`, for the declared rows of a table, for the picks of an apply, and for the values of `on_insert`; `CREATE TEMPORARY TABLE`, with the tag `CREATE TABLE`, for the text of the declared rows whose relative times it checks, and for the table of the effect of the deletions; and `DROP TABLE` for that table of text.
- When one fails, a hint after the error of PostgreSQL names the event triggers that can fire for its command tag. They are those that ADR-0081 names, held to the one command: enabled for a session of `origin`; on `ddl_command_start` or `ddl_command_end`, or on `sql_drop` for `DROP TABLE`; without tags, or with the tag of the command. The hint names them in the order of their names, each with its event, as a plan prints names:

  ```text
  kortopi: create the temporary table of table app.plans: ERROR: permission denied for table ddl_log (SQLSTATE 42501) (hint: the event triggers on DDL commands fire for the temporary tables of a run, and these can fire for CREATE TABLE AS: log_ddl (ddl_command_end))
  ```

- The hint says `can fire`: kortopi does not know whether an event trigger made the command fail. A failure where none can fire keeps its error as it was. So does a failure where the read of the event triggers fails.
- A plan reads them after the rollback to the savepoint of the command, in a savepoint of its own. An apply, whose pick fails in the batch of a write, reads them after the rollback of its transaction, outside it, with every operator qualified, within the bound of the reads of a failed write (ADR-0055). There the hint comes after the constraint of the error and before its advice. An interrupt after the failure ends the read, and the error stays as it was.

This refines ADR-0048:

- "It stops before its commit with an error that names the first change, what another session did to which object of which table, and counts the others". This holds where the transaction of the apply did not change the schema of the tables that the deletions reach. A change that it made stops the apply before the comparison, with the error of a change of the transaction, or with the error of an object that both changed.
- "The apply runs the same query in its own transaction, and `SET CONSTRAINTS ALL IMMEDIATE` before it, which costs a round trip and the deferred checks that the commit would have run anyway." The apply runs the query twice in its transaction: before its first write, in the batch that reads `track_counts`, without a round trip of its own; and after the deletions, in the check of ADR-0063, whose result the comparison takes.

This refines ADR-0053:

- In the rules, the error of a relation that the transaction dropped, whose counts the apply reads, says "a trigger, a rule, or a constraint trigger deferred to the commit dropped it while the apply ran ... find the trigger, the rule, or the constraint trigger that drops table app.log, on that table or on another, and change it". It now names the causes and gives the advice in the phrases above.
- The same holds for the error of a table of the walk that the transaction dropped, which says "find the trigger, the rule, or the constraint trigger that drops table app.orders, on that table or on another, and change it".

This refines ADR-0063:

- The errors of rules 1 to 5 say "a trigger, a rule, or a constraint trigger deferred to the commit", and "find the trigger, the rule, or the constraint trigger that ..., on that table or on another, and change it". They now name the causes and give the advice in the phrases above. The error of rule 5 says "the apply cannot tell whether a trigger, a rule, or a constraint trigger deferred to the commit or the other session renamed it": it now names the other session first.
- "The errors name a trigger, a rule, or a constraint trigger alone, also where an event trigger locked or changed the relation, a known limit." The errors name an event trigger among the causes, and the event triggers on DDL commands in their advice. The known limit ends.
- "What stops the apply, in this order": a change that the transaction made to the schema of the tables of the walk, which takes no lock or one that a rule names, now ranks after the third rule and before the fourth, the rule of a lock. Rule 4 holds for "a relation ... that nothing above names", and a trigger that drops itself is named by that change, no longer by its lock.
- "A declared table with rows to delete that a trigger of an earlier deletion of the same apply renames, moves to another schema, or drops, or whose schema it renames, does not come to this check: the apply picks the rows to delete of each table by its name, so it stops there, before it deletes from that table, with the bare error of PostgreSQL, such as `relation "app.a" does not exist`, and nothing is changed." Such a table now gets the error of these rules where its pick finds no relation, as above. A table whose pick fails while the reads find none of those four changes, as only a lock, or a partition detached or attached, keeps the error of the pick.
- In "What still gets through": "A trigger or a foreign key that a trigger adds to a table of the walk, or a trigger that it enables or disables, takes no such lock either: the comparison of the schema (ADR-0048) stops the apply on what it compares, and its error names the change as one of another session, such as `it dropped or renamed trigger "noop" of table app.orders` for a trigger that a trigger created, since the second connection of the comparison does not see what the transaction did." Such a change still takes no lock in `ACCESS EXCLUSIVE` mode. It now stops the apply with the error of a change of the transaction, which names it as it was made, such as `created trigger "noop" of table app.orders`.
- In the consequences: "A declared table with rows to delete that a trigger of an earlier deletion renames, moves, or drops keeps that error, where the apply picks its rows.", and "but for a declared table with rows to delete that a trigger of an earlier deletion renames, moves, or drops, which fails where the apply picks its rows, as before". Such a table now gets the error of the rules of that record.
- In the consequences, the last known limit, "and the advice of the errors, which does not name an event trigger", ends.

### Consequences

- Good, because a schema change that a trigger of the deletions makes is named as the doing of the transaction of the apply, as it was made, with the trigger to look for, and the advice no longer says to run the apply again where that cannot help.
- Good, because a change that another session made stays named as such, and where the apply cannot tell the two apart, the error names both and says what to do first.
- Good, because a declared table that an earlier deletion renamed, moved, or dropped gets the error of the check, with the name after and the trigger to look for, in place of the bare error of PostgreSQL.
- Good, because the errors of the check name an event trigger among the causes, and a failed DDL command of kortopi names the event triggers that can fire for it.
- Good, because an apply that commits sends no more round trips: the read before the first write rides in the batch that reads `track_counts`, the read after the deletions replaces the one of the comparison in the transaction, and the reads of each later deletion ride in its batch.
- Bad, because an apply that deletes runs the query of ADR-0048 once more, before its first write, and each later deletion runs two more statements of the catalogs. ADR-0048 measured the query in the transaction of the apply at 2.1 to 2.5 milliseconds in its tests, before this record added two columns to it. Each later statement looks up one relation, its schema, and its locks.
- Bad, because the error of a change of the transaction names the change and not the trigger that made it: kortopi cannot read which trigger ran a statement.
- Bad, because the hint of a failed DDL command names every event trigger that can fire for the command, also where the command failed before any of them fired, such as on a column that does not exist.
- Bad, because the errors of the counts of ADR-0053 still name a trigger, a rule, or a constraint trigger, and no event trigger, a known limit.
- Bad, because a pick that finds no relation for another cause, while an earlier deletion took a lock in `ACCESS EXCLUSIVE` mode on the table, or detached or attached it, keeps the error of PostgreSQL, and the check after the deletions does not run.
- Bad, because the output changes: an apply that stopped with the error of a change of another session, or with the error of a lock, for a change of its own transaction, now stops with another error, and the advice of every error of the check is longer.

### Confirmation

- Unit tests in `internal/postgres`:
  - `TestTransactionFindings` holds the changes of the transaction and their words: a trigger created, dropped, renamed, changed, enabled, and disabled, a rule disabled, a foreign key added, dropped, renamed, and with its triggers disabled, a deferrable unique key added, a partition attached and detached, a dropped table, objects that both changed, two versions alike, the order of a drop before a create of the same name, and the count of the others.
  - `TestReachableChange` holds the rank of these findings among those of ADR-0063.
  - `TestReachableExplain` holds the findings that explain a pick that finds no relation, those of the four changes, and those that do not: a lock alone, and a partition detached or attached.
  - `TestCommandTags` and `TestDDLError` hold the events of each DDL command and the hint.
- Integration tests against PostgreSQL 15 to 18 in `make check-all`, in `internal/postgres`, which compare the whole text of each error, and check that nothing was changed:
  - `TestApplyNamesTheSchemaChangesOfItsTransaction` holds the cases of the report: a trigger that drops itself, a trigger of a referencing table that a trigger drops, a referencing table that a trigger renames and creates again, and a partition that a trigger detaches or drops. It also holds a trigger created, a foreign key added, a trigger disabled and enabled always, a rule created, a trigger renamed, and a trigger created on a partitioned table, which PostgreSQL clones on its partitions, and a trigger that a trigger of an insert drops, before the first deletion.
  - `TestApplyTellsTheSchemaChangesOfItsTransactionFromThoseOfAnotherSession` holds an object that both changed, a change of the transaction while another session changes another object, and a change of another session alone, which keeps the error of ADR-0048.
  - `TestApplyNamesWhatAnEarlierDeletionDidToADeclaredTable` holds a declared table that a trigger of an earlier deletion renames, moves to another schema, or drops, or whose schema it renames, and a pick that keeps its error where the reads find a lock alone.
  - `TestApplyStopsOnRelationsThatTheDeletionsDropOrRename`, `TestApplyTellsItsTransactionFromAnotherSessionOnTheRelationsThatTheDeletionsReach`, and `TestApplyEffectOfInsertionsWhereTheDeletionsReach` hold the errors of ADR-0063 and ADR-0053 in the new phrases, and `TestApplyNamesTheEventTriggersAmongTheCausesOfALock` the lock that an event trigger of a deletion takes.
  - `TestDDLErrorsNameTheEventTriggersThatCanFire` holds the hint of a plan for each kind of DDL command, among event triggers that cannot fire, and the error as it was where none can fire, or where the read fails. `TestApplyNamesTheEventTriggersOfAFailedPick` holds the hint of a failed pick of an apply, and, after an interrupt, the error as it was and a close that confirms the end of the session.
- `TestApplyRelationsThatTheDeletionsDropOrRenameCommand` in `cmd/kortopi` holds the output of the command.
- The tests of ADR-0048 and ADR-0063 for changes of another session pass as they were.

## Pros and Cons of the Options

### Read the schema of the tables that the deletions reach in the transaction before the first write too, and compare the versions of its rows with those of the read after the deletions

- Good, because a row that differs between two reads of one snapshot is one that the transaction wrote, which holds for every object that the comparison of ADR-0048 compares, whatever lock its change takes.
- Good, because the versions of a row show where another session changed it too.
- Good, because the reads ride in batches that the apply sends anyway.
- Bad, because the apply reads the schema once more before its first write.

### Tell a change of the transaction from one of another session by the locks of the transaction alone

- Good, because the check of ADR-0063 reads the locks already.
- Bad, because `CREATE TRIGGER`, `ALTER TABLE ... ENABLE TRIGGER`, and `ADD FOREIGN KEY` take no lock in `ACCESS EXCLUSIVE` mode, so their changes would stay those of another session.
- Bad, because a lock does not say which object changed, or how.

### Keep the errors, and list the cases as known limits

- Good, because nothing changes.
- Bad, because the error names a cause that did not happen, and its advice to run the apply again cannot help, which ADR-0055 rules out.

## More Information

- [pg_trigger](https://www.postgresql.org/docs/current/catalog-pg-trigger.html), [pg_rewrite](https://www.postgresql.org/docs/current/catalog-pg-rewrite.html), and [pg_constraint](https://www.postgresql.org/docs/current/catalog-pg-constraint.html), whose rows the reads compare
- [Overview of Event Trigger Behavior](https://www.postgresql.org/docs/current/event-trigger-definition.html), for the events that each command raises
- [PostgreSQL Error Codes](https://www.postgresql.org/docs/current/errcodes-appendix.html), for `42P01`
- The reference for users: [docs/reference/apply.md](../reference/apply.md#the-schema-changed-while-the-apply-ran)
