---
status: accepted
date: 2026-12-18
---

# ADR-0080: Guarantee the rows that an apply deletes and updates, in every apply, and name the triggers that can act beyond them

## Context and Problem Statement

ADR-0039 takes from ADR-0026, as a driver: "An apply never commits a state that its output did not announce, and a failed apply changes nothing".
A plan follows foreign keys, and cannot follow a trigger, a rule, or an event trigger, so five records built checks that hold the sentence against them:

- the counts of the deletions and the updates that the database keeps for the transaction, read after the deletions (ADR-0039);
- the comparison of every declared table before the commit, and, in an apply without `--allow-delete`, the counts of the declared tables whose rows to delete it leaves in place (ADR-0042);
- the comparison of the schema that decides what the deletions do (ADR-0048);
- the insertions into the tables that the deletions reach (ADR-0053);
- the relations and the locks of the transaction (ADR-0063).

Each record names what its check does not see, and reports followed from those limits.

Two things are now plain.

First, no check reads what the inserts and the updates of an apply do to another table. The check of ADR-0039 runs in an apply with `--allow-delete` whose plan has rows to delete, and it counts from the first deletion. The check of ADR-0042 reads the counts of the declared tables of mode `sync` whose rows to delete the apply leaves in place, and of no other table.
A table `shop.notes` that is not declared, and that no foreign key links to the declared table `shop.categories`, loses its rows to a trigger of the insert:

```sql
CREATE TABLE shop.categories (id integer PRIMARY KEY, name text NOT NULL);
CREATE TABLE shop.notes (id integer PRIMARY KEY, body text NOT NULL);
INSERT INTO shop.notes VALUES (1, 'a'), (2, 'b');
CREATE FUNCTION shop.fn() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN DELETE FROM shop.notes; RETURN NULL; END $$;
CREATE TRIGGER t AFTER INSERT ON shop.categories FOR EACH ROW EXECUTE FUNCTION shop.fn();
```

On PostgreSQL 15 to 18, an apply that inserts one row into `shop.categories`, without `--allow-delete`, ends its output with these lines, and exits with status 0:

```text
Plan: 1 to insert, 0 to update, 0 to delete in 1 table.

Applied: 1 inserted, 0 updated, 0 deleted.
```

`shop.notes` is empty after it.
A trigger of an update that updates the rows of `shop.notes` commits in the same way, and so does the trigger of the insert in an apply with `--allow-delete` that also deletes a row, since the insert comes before the first deletion.
The same function in a trigger `AFTER DELETE` stops the apply before its commit, and nothing is changed.
So the same statement of the same function stops an apply or commits with it by the write that fires it, and an apply that was not allowed to delete deletes rows.

Second, a trigger is code. Its function does whatever its role may do, and what it does need not be a deletion or an update of a row.
ADR-0063 lists the ways that it leaves open as known limits, and a report followed for each:

- a change of another object that changes the values of the rows, such as a rename of the label of an enum;
- work that the trigger hands to another session, such as a statement on a foreign table of `postgres_fdw` that points back to the same database;
- a constraint trigger that defers another one to the commit, after every check;
- a lock that the transaction held before the first deletion, which hides a later `TRUNCATE` of the same relation;
- a `TRUNCATE` or a drop of a relation outside the set that the check reads;
- a change of the definition of a table that `allow_unplanned_changes` names.

One more report shows an event trigger that fires for a temporary table of the apply and empties a table. Of event triggers, ADR-0063 says only that its errors do not name them.

Two of these ways leave nothing that the transaction of an apply can read before its commit: the work of another session belongs to that session, and what is left to the commit runs after the last check.
Meanwhile each check that was added stops some applies in vain: a `LOCK TABLE` that changes nothing stops an apply, and so does a trigger whose result is exactly what the plan shows.

No record says how far the sentence of ADR-0039 reaches. It reads as a promise about the whole database, and no set of checks can hold that against code that the database runs.
No record decides what an apply answers for when an event trigger fires. The reference says that what its function writes commits with an apply, and that the errors of an apply do not name it.

What does an apply guarantee about the rows and the tables that its plan does not show, which of its applies check that, and what does a team learn about the triggers whose work kortopi cannot see?

## Decision Drivers

- kortopi guarantees only what its checks can hold. A sentence that says more than the checks hold misleads the team that relies on it.
- A deletion or an update of a row that the output did not announce stops the apply, and only what the settings file names passes (ADR-0051). The permission is written in a file that the team reviews, not given with a flag of one run.
- The same deletion or update gets the same answer, whichever write of the apply fires it.
- Without `--allow-delete`, an apply takes no row away, but where the settings file names the table.
- Every check costs queries, code, and applies that stop in vain, and a list of checks against code is never complete.
- A team can read a trigger that it knows of. What it cannot do is learn from a plan that a trigger will fire.
- No new privilege, and no object in the database (ADR-0010).

## Considered Options

- Guarantee the deletions and the updates that the database counts for the transaction, check them in every apply that writes, leave what a trigger does in any other way outside the guarantee, and name the triggers that can fire
- Go on adding a check for each way in which a trigger changes the database out of sight
- Guarantee the counted deletions and updates in every apply, and say what is outside the guarantee, without naming the triggers
- Keep the check of the counts for the deletions alone, say what is outside the guarantee, and name the triggers
- Stop an apply whose writes can fire a trigger that the settings file does not name
- Run the writes of an apply with the triggers off

## Decision Outcome

Chosen option: "Guarantee the deletions and the updates that the database counts for the transaction, check them in every apply that writes, leave what a trigger does in any other way outside the guarantee, and name the triggers that can fire", because the counts of the transaction are the one signal that holds for every table and every write, so a guarantee drawn along them can be held in every apply, and the names of the triggers tell a team where to look for what no check can see.
It bounds the sentence of ADR-0039, and refines ADR-0027, ADR-0039, ADR-0042, ADR-0045, ADR-0046, ADR-0051, and ADR-0063, as the last rules say. The checks of ADR-0048, ADR-0053, and ADR-0063 stay, with the changes that ADR-0084 lists.
ADR-0081 carries out the names of the triggers, and ADR-0084 the check of the counts.

What an apply guarantees, at its commit:

1. Every declared table of the run holds the rows of the declaration, as the comparison before the commit reads them, but for the deletions that the apply left out (ADR-0042).
2. In every table, declared or not, the database counted for the transaction no deletion and no update beyond what the output announced: the writes of the plan, and what the foreign keys do with them, within the bounds of ADR-0039, ADR-0042, and ADR-0084. The tables that `allow_unplanned_changes` names are the exception (ADR-0051): they may change beyond the plan, and the output gives their counts after the commit.
3. An apply that fails changes no row (ADR-0026). The sequences that it moved stay moved (ADR-0045), and an apply that cannot learn what became of its commit says so (ADR-0069).

The words "never commits a state that its output did not announce", in ADR-0039, ADR-0040, ADR-0042, ADR-0048, ADR-0053, and ADR-0063, mean these three sentences, and nothing wider.
ADR-0063 adds to them "and neither does the name of a table that the deletions reach": its check stays, and stops such a rename where it finds one, but the name of a table is no part of the guarantee.
The plan as SQL carries none of the three: a script checks nothing (ADR-0029).

The second sentence holds in every apply:

- Every apply that writes a row checks the counts before its commit: with or without `--allow-delete`, and with or without rows to delete.
- It reads the counts once at the beginning of its transaction, before its first statement that can fire a trigger or an event trigger, and takes them from the counts at the check, as the checks of ADR-0039 and ADR-0042 take theirs. It never reads the counts as they stand, so nothing that the connection counted before the transaction enters the check.
- Before the check, the apply runs the constraints and the constraint triggers that wait for the commit, with `SET CONSTRAINTS ALL IMMEDIATE`, as an apply that deletes does today (ADR-0048). What they delete or update is counted, and the comparison before the commit comes after them.
- A table that the plan does not write, and that the foreign keys of its writes do not reach, must show no deletion and no update. A trigger of an insert or an update of the apply that deletes or updates a row of another table therefore stops the apply before its commit, as a trigger of a deletion does today, and the error ends with the advice to change the trigger, or to name the table in `allow_unplanned_changes` where naming it lets the apply through (ADR-0084).
- A table that the plan writes, or that the foreign keys of its writes reach, must show no deletion and no update beyond those of the plan and of those foreign keys. So a trigger that deletes or updates a stored row that the plan does not show stops the apply, also a row of the table of the trigger itself, and also a row that the declaration lacks in a table of mode `upsert` or `insert`.
- An update of the apply to a column that other tables reference fires the action `ON UPDATE` of their foreign keys, which a plan does not show (ADR-0027). Where the action makes an update that the plan shows, as between two declared tables that change together (ADR-0042), it is within the plan. Where it updates or deletes a row that the plan does not show, the row is beyond the plan, and stops the apply. The error says that such a foreign key can be the cause. ADR-0084 gives the bounds: the rows that an action reaches and that the apply deletes, or writes again after it. A plan that follows the actions `ON UPDATE` would be a record of its own.
- The lower bounds of the deletions and the updates that the foreign keys of the deletions must make stay as they are (ADR-0039), but in a tree that holds a foreign table as a partition, where no lower bound holds (ADR-0084). A write of the apply that finds its rows written already goes on where the counts and the comparison before the commit hold the result, and stops elsewhere, as ADR-0084 decides.
- In every apply, a table that `allow_unplanned_changes` names may change beyond the plan, also in an apply without `--allow-delete`. Naming the table is the permission for that table, and `--allow-delete` stays the permission for the rows of the plan. The deletions beyond the plan that the database counts there count against `--max-delete` in every apply. The check of the declared tables whose rows to delete an apply leaves in place stays strict for a named table too (ADR-0042, ADR-0051).
- Insertions are checked as before, each check from its own start: in the tables whose rows the deletions delete or change, from the first deletion (ADR-0053); in a declared table whose rows to delete the apply leaves in place, from the beginning of the transaction (ADR-0084); and, in a declared table of mode `sync`, by the comparison before the commit. A row that a trigger inserts into any other table, such as a row of a log, does not stop the apply.
- The counts need `track_counts` on. An apply that would write a row refuses a session whose `track_counts` is off, before any write, as an apply that deletes, and one that leaves rows to delete in place, do today.
- An apply that writes nothing checks nothing, as before.
- What the counts cannot tell stays as ADR-0039 and ADR-0051 say: an update within the bounds, the values that an update writes in a table that is not declared, and a deletion or an update that a block of a trigger rolled back, which the database counts all the same. ADR-0084 names the cases in which the bounds of the updates stay loose.

What is outside the guarantee:

- What a trigger, a rule, an event trigger, or any other code that the database runs for a statement of an apply does in another way than by a deletion or an update that the database counts for the transaction. That is, among others:
  - a change of a definition: a drop, a rename, a move to another schema, a change of a column, a detach or an attach of a partition, or a rename of the label of an enum;
  - a `TRUNCATE`, or a refresh of a materialized view;
  - a write in a foreign table, of which the database counts none, also where the foreign table is a partition of a declared table;
  - a lock;
  - an insertion into a table that the deletions do not reach;
  - a move of a sequence;
  - work in another session, such as a statement on a foreign table that points back to the same database;
  - work that is left to the commit, after the checks, as by a constraint trigger that defers another one;
  - anything outside the database.
- Of these, kortopi guarantees nothing. An apply can commit them with exit status 0, and its output then holds no more about them than the names of the triggers, below.
- The checks of ADR-0048, ADR-0053, and ADR-0063 stay, in an apply that deletes, from the first deletion, as ADR-0084 carries them: a relation that `allow_unplanned_changes` names, and whose tree the deletions do not reach, no longer stops the apply. They stop some of what this list holds, where it touches a relation that the deletions can reach or a declared table, and they stop what they find. They are no part of the guarantee: what gets through them is a known limit of the reference, not a defect, and no check is added for a way that this list holds. So a `TRUNCATE` in a trigger of a deletion can stop an apply where the same `TRUNCATE` in a trigger of an insert commits.
- A check that stops an apply in vain, or an error that names the wrong cause, stays a defect of that check. This record decides nothing about them.

The names of the triggers:

- A plan, and the plan that an apply prints before its writes, name the triggers and the event triggers that the run can fire, and say in a line that the plan does not show what they do. The plan as SQL names no event trigger, and a plan without a row to write names none (ADR-0081).
- A trigger is named when the database can fire it directly for a write that the plan shows, or for an action of a foreign key that such a write fires. That is a trigger that is not internal and that fires in a session whose `session_replication_role` is `origin`, which an apply requires:
  - of a table with rows to insert, to update, or to delete, a trigger of that kind of write, and, where an update can move a row to another partition, the triggers of the deletion and the insertion that PostgreSQL makes of it;
  - of a table that the foreign keys of the deletions reach, a trigger of `DELETE` where they delete rows, and a trigger of `UPDATE` where `SET NULL` or `SET DEFAULT` changes them: a statement trigger also where the key has no referencing row, since PostgreSQL runs the statement of the action all the same, and a row trigger also where the walk cannot count the rows;
  - of the referencing table of a foreign key with an action `ON UPDATE` on a column whose value an update of the plan changes, a trigger of the write that the action makes;
  - for a partitioned table, also the row triggers of every partition, since a plan does not know which partitions hold the rows, and no statement trigger of a partition, since PostgreSQL fires none.
- A rule of a table that the foreign keys reach is named with its triggers. A rule of a declared table that a write of the plan would fire stops the plan already (ADR-0038).
- A trigger with a condition is named: it can fire. A trigger of an update of certain columns is named when the statement sets one of them.
- Where a plan cannot tell what a foreign key reaches, the line says that the names stop there.
- An event trigger is named when it is enabled for such a session and its event is one that the run raises: a DDL command of kortopi, such as the creation of a temporary table, and, where the server has such triggers, the login of a connection of the run.
- The names come from `pg_trigger`, `pg_rewrite`, and `pg_event_trigger`, which every role may read. No privilege and no object is added.
- The lines do not follow a trigger further: a trigger of another table that a named trigger writes is not named.
- The lines change no exit status, and they are no error: most triggers do what the team wants.

How a report is weighed, once this record is accepted:

- An apply that commits a deletion or an update of a row beyond what its output announced, in a table that the settings file does not name, breaks the guarantee. That is a defect.
- A trigger, a rule, or an event trigger that the rules above name, and that the output did not name, is a defect.
- An apply that commits what the list above holds is no defect of kortopi. Such a report is closed with this record, and where the reference does not name the way, the page is completed.
- An apply that stops although its rows are as the output announced, and an error that misleads, are defects, as before.

This record leaves to the records that carry it out:

- the lines that name the triggers: their words, their place in the plan, how a long list is cut, the queries that read them, and what the plan as SQL says;
- the check of the counts in every apply: the bounds where an update of the apply moves a row to another partition and where an action `ON UPDATE` changes a row that the plan updates too, the errors, whether one read of the counts serves this check and those of ADR-0039, ADR-0042, and ADR-0053, and how the error of `--max-delete` reads in an apply whose plan deletes nothing;
- one section of the reference that states the three sentences and the list of what is outside the guarantee, which the known limits of the pages then refer to.

ADR-0081 carries out the first, and ADR-0084 the second. The third is the section "What an apply guarantees" of the reference of `kortopi apply`.
Both records list the sentences of this record that their tests and their writing changed, and this record holds them as changed.

This refines ADR-0027:

- "an update of a column that other tables reference fires their `ON UPDATE` actions, which no count shows": the counts show them now, and an action that changes a row that the plan does not show stops the apply.

This refines ADR-0039:

- Its sentence is bounded, as above.
- "The check therefore also reads how many rows the transaction deleted and updated in each table since its first deletion, from `pg_stat_xact_user_tables`": every apply that writes reads the counts of the whole transaction too.
- "the action `ON UPDATE` of an update of the apply is still not shown (ADR-0027)": it is still not shown, and it now stops the apply where it changes a row that the plan does not show.

This refines ADR-0042:

- "Tables of mode `upsert` and `insert` may hold rows that the declaration lacks by their nature, and triggers may add or remove such rows; their counts are not read." Their counts are read: a trigger may still add such a row, and one that deletes or updates such a row stops the apply.
- "A constraint trigger that is deferred to the commit fires after the comparison: what it changes is not compared." Every apply that writes runs it before the check of the counts and the comparison.

This refines ADR-0045:

- "an apply that moves no sequence leaves the constraints to the commit": an apply that writes runs them before its checks, whether a sequence moves or not.

This refines ADR-0046:

- "An apply adds no check of its own for them." The check of the counts stops an apply whose trigger, or whose action `ON UPDATE`, deletes or updates a stored row that the declaration lacks and that the plan does not show.

This refines ADR-0051:

- "An apply without deletions runs no check of the counts, so the setting has nothing to lift there, and its plan prints no line about it." The check runs in every apply that writes, the setting lifts it there for the tables that it names, and the record that carries the check out decides when a plan prints the lines.
- "a plan without rows to delete, or whose settings name no table, reads nothing more": a plan that writes, and whose settings name tables, reads them.
- "An apply without `--allow-delete` deletes no row": it deletes no row of the plan. A trigger of its writes may delete rows of a table that the setting names, and may empty such a table with `TRUNCATE`, which the apply reports where it can see it (ADR-0084). The rest of that rule stays: the rows that the run leaves in place are held as before.

This refines ADR-0063:

- "An apply without `--allow-delete`, or without rows to delete, runs no check after deletions, as before": it runs the check of the counts. The reads of the relations and of the locks stay with an apply that deletes.
- "What a trigger of an insert or an update of the apply, not deferred to the commit, does before the first deletion": the rows that it deletes or updates are counted. What it does in another way is outside the guarantee.
- The other entries of its list "What still gets through" are no longer limits to close: they are outside the guarantee.

ADR-0053 stays: its rules count from the first deletion, as before. A relation that the setting names, and whose tree the deletions do not reach, no longer stops the apply, and its errors name the causes and the advice as ADR-0084 says.

### Consequences

- Good, because what an apply guarantees is three sentences that the checks hold in every apply, and a team can tell from one section what kortopi answers for and what it does not.
- Good, because a trigger that deletes or updates a row that the plan does not show stops the apply whichever write fires it, and an apply without `--allow-delete` commits no deletion that its output did not announce, but in a table that the settings file names.
- Good, because an event trigger that deletes or updates rows when kortopi creates a temporary table is found by the same counts, since they cover the whole transaction.
- Good, because a constraint trigger deferred to the commit is checked in every apply, where an apply without deletions left it to the commit.
- Good, because a team sees in the plan, before any write, the triggers and the event triggers that the run can fire, and can read their functions.
- Good, because the checks stop growing: a new way through them needs no new check, no new query, and no new case that stops in vain.
- Bad, because it is a breaking change. An apply that commits today stops, until the settings file names the table, when a trigger of its inserts or its updates deletes or updates a row that the plan does not show: of another table, of its own table, or a row that the declaration lacks in a table of mode `upsert` or `insert`. It stops too when an update fires an action `ON UPDATE` that changes such a row.
- Bad, because naming a table lifts every bound on it, also for a trigger that the team did not have in mind (ADR-0051), and an apply without `--allow-delete` can then delete rows of that table.
- Bad, because rows can still go without a word: a trigger that empties a table with `TRUNCATE`, drops it, or reaches it through another session commits with the apply wherever the checks of ADR-0063 do not see it. The output names the trigger, not what it did.
- Bad, because the checks of ADR-0063 stay with the deletions, so what is outside the guarantee still stops an apply or commits with it by the write that fires it.
- Bad, because every apply that writes now needs `track_counts` on, reads the counts at its beginning and before its commit, and runs the constraints that wait for the commit before its checks.
- Bad, because the lines of the names add to the output of every plan of a database with triggers, most of which do what the team wants.
- Bad, because the names stop at the first trigger: what a named trigger fires in turn is not named.

### Confirmation

- No check can enforce where a guarantee ends. Review enforces it: of the records that follow, and of the triage of the reports, by the four rules above.
- The check of the counts in every apply has the tests that ADR-0084 names, against PostgreSQL 15 to 18 in `make check-all`. They compare the whole error, or the commit and the lines after it, and the rows, in each of these cases:
  - the three applies of the context, which stop before their commit with the rows of `shop.notes` in place, in `TestApplyCountsTheReportedCasesCommand` of `cmd/kortopi`;
  - a trigger of each kind of write that deletes or updates a row of another table, of its own table, and a row that the declaration lacks in a table of mode `upsert`, and the same applies with the table named in `allow_unplanned_changes`, which commit and report the counts, in `TestApplyStopsOnRowsThatATriggerOfAWriteChanges`;
  - two declared tables that change together through `ON UPDATE CASCADE`, which commit, and an action `ON UPDATE` that changes a row that the plan does not show, which stops, in `TestApplyCountsTheActionsOnUpdate`;
  - a constraint trigger deferred to the commit, in an apply without deletions, in `TestDeferredConstraintsRunBeforeTheChecks`;
  - an event trigger that deletes rows when a temporary table is created, and a connection that wrote rows in an earlier transaction, whose counts do not enter the check, in `TestApplyTakesTheCountsFromTheBeginningOfItsTransaction`.
- The names have `TestPlanNamesTheTriggersThatCanFire` in `cmd/kortopi`, which compares the whole output of `plan`, `plan --format sql`, and `apply`, and the tests of `internal/postgres` that ADR-0081 names, which hold a trigger of each kind of write, a trigger of a table that the foreign keys of the deletions reach, a trigger of a partition and of a row that moves between partitions, a rule, a disabled trigger and one that fires only in a session of `replica`, which are not named, and an event trigger.
- ADR-0081 and ADR-0084 are accepted and carried out, and the reference states the guarantee in the section "What an apply guarantees", so this record is accepted.

## Pros and Cons of the Options

### Guarantee the deletions and the updates that the database counts for the transaction, check them in every apply that writes, leave what a trigger does in any other way outside the guarantee, and name the triggers that can fire

- Good, because the line follows the one signal that the database gives for every table without a new privilege: the counts of the transaction.
- Good, because it uses the check that exists, from the beginning of the transaction instead of from the first deletion.
- Good, because it keeps the rule of ADR-0051: what the output did not announce stops, and the settings file names what may pass.
- Bad, because applies that commit today stop.
- Bad, because what is outside the guarantee can still commit without a word of what happened, and still stops or commits by the write that fires it.

### Go on adding a check for each way in which a trigger changes the database out of sight

- Good, because each check closes a way that a report showed.
- Bad, because the list of ways is not finite: a function can change a type, call another session, or defer its work to the commit, and two of the known ways have no check that closes them.
- Bad, because each check so far stops applies that changed nothing, and each record so far ended with a list that the next reports came from.
- Bad, because the sentence of ADR-0039 would go on saying more than the checks hold.

### Guarantee the counted deletions and updates in every apply, and say what is outside the guarantee, without naming the triggers

- Good, because the guarantee is the same, and the output of a plan stays as short as it is.
- Bad, because a team learns what kortopi does not answer for only from a page, and nothing in a plan says that a trigger will fire in this run.
- Bad, because an event trigger, which belongs to no table, stays out of sight of whoever reads the tables of the plan.

### Keep the check of the counts for the deletions alone, say what is outside the guarantee, and name the triggers

- Good, because no apply that commits today stops.
- Bad, because the same deletion of the same function still stops an apply or commits with it by the write that fires it, a line that only the history of the checks explains.
- Bad, because an apply without `--allow-delete` still commits the deletions of a trigger of its inserts.

### Stop an apply whose writes can fire a trigger that the settings file does not name

- Good, because it asks for the permission where the code is, and needs no count.
- Bad, because every team with a trigger that stamps a time or writes a log names it before its first apply, and again for each new trigger.
- Bad, because a name says nothing about what the function does, which can change under the same name, so the permission would stand for a review that kortopi cannot hold anyone to.
- Bad, because it still does not reach the triggers that a named trigger fires in turn.

### Run the writes of an apply with the triggers off

- Good, because no trigger would act out of sight.
- Bad, because the setting that turns triggers off, `session_replication_role`, needs a privilege that the role of an apply seldom has, and turns off the triggers that enforce the foreign keys with it.
- Bad, because the triggers of a team are part of its schema: a table written without them is not in the state that the application expects.

## More Information

- [Triggers](https://www.postgresql.org/docs/current/triggers.html) and [Event Triggers](https://www.postgresql.org/docs/current/event-triggers.html), for what fires them and what their functions may do
- [pg_trigger](https://www.postgresql.org/docs/current/catalog-pg-trigger.html) and [pg_event_trigger](https://www.postgresql.org/docs/current/catalog-pg-event-trigger.html), which the names come from
- [The Cumulative Statistics System](https://www.postgresql.org/docs/current/monitoring-stats.html), for `pg_stat_xact_user_tables` and `track_counts`
- The reference for users: [docs/reference/apply.md](../reference/apply.md#known-limits)
