# kortopi apply

`kortopi apply` changes the rows of the database to match the declaration: it inserts, updates, and deletes the rows that `kortopi plan` shows, in one transaction.
When any check or statement fails, nothing is changed.

The files that it reads are described in [Declaration files](declaration.md), and the plan that it prints in [kortopi plan](plan.md).

## Usage

`kortopi help apply`, `kortopi apply --help`, and `kortopi apply -h` print this help on standard output:

```text
usage: kortopi apply [flags]

Change the rows of the database to match the declaration: insert, update,
and delete the rows that a plan shows, in one transaction. The plan is
printed before the first change, and what was written after the commit.
When any check or statement fails, nothing is changed. Rows are deleted
only in tables of mode sync, and only with --allow-delete. Last before the
commit, the sequence of a column that the apply writes values into moves
beyond them; a commit that fails then leaves it moved.

flags:
  --dir <path>      the data directory, which holds the declaration and
                    kortopi.toml (default: the current directory)
  --schema <name>   apply only the tables of this schema; repeat the flag for
                    more schemas
  --allow-delete    delete the rows that the declaration lacks, in tables
                    of mode sync
  --max-delete <n>  change nothing when the deletions would delete or
                    change more than n rows: with --allow-delete, the rows
                    to delete, with the rows that foreign keys delete or
                    change with them, at every depth; in every apply, the
                    deletions beyond the plan that the database counts in
                    the tables of allow_unplanned_changes (default: 100)
  --lock-timeout <duration>
                    stop when a statement waits longer than this for a lock
                    that another session holds, such as 10s, 500ms, or
                    1m30s (default: the lock_timeout of the session)
  --host <host>     the host of the database server
  --port <port>     the port of the database server
  --user <user>     the user to connect as
  --dbname <name>   the database to connect to

The connection comes from the environment variables of libpq, such as
PGHOST, PGPORT, PGUSER, PGDATABASE, PGPASSWORD, PGSSLMODE, and PGSERVICE,
and from the password file. The flags --host, --port, --user, and --dbname
override them. There is no flag for the password.

exit status:
  0   the apply committed its changes, or there was nothing to change
  1   the apply failed: nothing was changed, unless the error says that
      the outcome of the commit is not known
```

`--dir`, `--schema`, `--lock-timeout`, and the flags of the connection work as in [kortopi plan](plan.md#connect-to-the-database).
`--lock-timeout` holds for every wait of an apply for a lock: the wait for another apply, the reads, the writes and the triggers that they fire, and the commit ([Wait for a lock](plan.md#wait-for-a-lock)).
The reads that tell the cause of a failed statement come after the rollback, where it no longer holds, and take no lock on a table.
`--max-delete` takes a whole number from 0, and is a mistake without `--allow-delete`, unless `allow_unplanned_changes` of `kortopi.toml` names a table, whose deletions beyond the plan count against the limit in every apply ([Tables that may change beyond the plan](#tables-that-may-change-beyond-the-plan)).
An apply asks no question: review its plan with `kortopi plan` before you run it.

## What an apply needs

An apply needs everything that a plan needs ([kortopi plan](plan.md#what-the-session-needs)): a session on the primary that can write, `TEMPORARY` on the database, `USAGE` on the schemas, `SELECT` on the declared columns and on the columns of `on_insert`, and no row-level security that hides rows from the role.
It also needs a privilege for each kind of change that a table has:

| A table with rows to | Privilege | Checked |
|---|---|---|
| insert | `INSERT` on the declared columns and on the columns of `on_insert` | before the first write |
| update | `UPDATE` on every compared column, the declared columns outside the key | before the first write |
| delete | `DELETE` on the table | just before the first deletion, only with `--allow-delete` |

An update names every compared column, also those whose value does not change, so the role needs `UPDATE` on all of them.
An apply without `--allow-delete` needs no `DELETE`.

To count what the deletions do to other tables, an apply reads those tables as a plan does ([kortopi plan](plan.md#what-the-deletions-also-do)): it needs `USAGE` on their schemas and `SELECT` on each table as a whole, which a privilege on columns does not replace, and no row-level security on them.
This holds for a declared table that references rows to delete too, such as a table that references itself, although the role needs only its declared columns otherwise. A table whose rows to delete other rows reference needs `SELECT` on the referenced columns as well.
With `--allow-delete`, a table that the role may not read stops the apply when the deletions would delete or change its rows ([The guards on deletions](#the-guards-on-deletions)).

To defer the foreign keys of a cycle, an apply names each key with `SET CONSTRAINTS` in the schema of the table that defines it, which needs `USAGE` on that schema: for a key that a declared partition holds through its partitioned table, the schema of the partitioned table, which can differ from that of the partition ([Foreign keys and cycles](#foreign-keys-and-cycles)).
An apply checks it before the first write, and stops without it.

An apply with `--allow-delete` that has rows to delete opens a second connection to the database after its deletions, to the address that its own connection reached and with the same settings, to compare the schema of the tables that the deletions reach with what it is now ([The guards on deletions](#the-guards-on-deletions)).
It needs a free connection slot for it, within `max_connections`, the connection limit of the role, and the pool of a connection pooler, and the connection must reach the same server and database.
The second connection waits 10 seconds at most to connect and to begin its transaction, together, or `connect_timeout` when that is shorter, and 5 seconds at most for a lock on a system catalog, or `--lock-timeout` when that is shorter, whatever the settings of the session say.
Behind a connection pooler in transaction mode, the second connection reaches the pooler at once, and waits for a server connection of the pool as it begins its transaction, a wait that the first bound covers, unless a limit of the pooler on the wait ends it first.
In the pool, an apply holds a server connection while it runs, and so does each apply that waits for it, and the second connection needs one more: with a pool of one server connection, every apply that deletes stops at that bound, at the limit of the pooler on the wait, or at a limit of the pooler on a transaction that waits for its client, as one tried by hand had, which ends the connection of the apply itself while the apply waits for its second connection.
A connection that cannot be made, a wait that reaches its bound or that such a limit ends, and another server stop the apply before its commit, and nothing is changed ([The schema changed while the apply ran](#the-schema-changed-while-the-apply-ran)).

```sql
GRANT CONNECT, TEMPORARY ON DATABASE app TO deployer;
GRANT USAGE ON SCHEMA catalog TO deployer;
GRANT SELECT, INSERT, UPDATE, DELETE ON catalog.plans TO deployer;
-- To count what the deletions of catalog.plans do to the tables that reference it:
GRANT USAGE ON SCHEMA billing TO deployer;
GRANT SELECT ON billing.subscriptions TO deployer;
```

To move the sequence of an identity or `serial` column that it writes values into, an apply reads it, which needs `SELECT` on the sequence and `USAGE` on its schema, and then takes values from it with `nextval`, which needs `USAGE` or `UPDATE` on the sequence, or, for a move of more than 100,000 values, sets it with `setval`, which needs `UPDATE` ([Sequences](#sequences)).
Without them, it applies the rows all the same, leaves the sequence where it is, and says what to grant.
The owner of a table owns the sequences of its identity and `serial` columns, and has these privileges.
`SELECT` and `UPDATE` allow every move:

```sql
GRANT SELECT, UPDATE ON SEQUENCE catalog.plans_id_seq TO deployer;
```

To check the rows that the plan does not show where the allowance of the actions `ON UPDATE` leaves room in the counts, an apply reads, in each tree that holds a declared table whose rows those actions reach, the declared tables that the role may read as a whole, by their names ([The counts of the transaction](#the-counts-of-the-transaction)): `USAGE` on the schema of the table, `SELECT` on it, which a privilege on columns does not replace, and no row-level security in effect for it.
The check of a tree needs them for each declared table of the tree whose rows the plan writes, and for one declared table of the tree at least. Where the effect of the deletions reaches outside the tables that it reads so, it reads the tree through the table at its top instead, and needs them for that table too.
Without them, the apply does not check that tree, rather than stop: the counts alone hold it, as they hold a tree that `allow_unplanned_changes` names.

An apply refuses a session whose `session_replication_role` is not `origin`, because the triggers of foreign keys do not fire then.
An apply that would write a row also refuses a session whose `track_counts` is off, before its first write: it checks before its commit, by the counts of the rows that its transaction deleted, updated, and inserted, that the database counted no deletion and no update beyond its plan, and PostgreSQL keeps those counts only with `track_counts` on, as it is by default ([The counts of the transaction](#the-counts-of-the-transaction)).
An apply that writes nothing passes with any setting.

## What an apply does

1. It reads the files and the settings, and connects, as a plan does. A mistake in a file is reported before it connects. A step of the connection that has had no answer for 5 seconds says so in a line, and the apply goes on ([kortopi plan](plan.md#a-wait-for-the-database-and-an-error-that-did-not-come-from-postgresql)).
2. It takes the lock of kortopi for its transaction, so that two applies on one database run one after the other. If another apply holds it, the apply prints `kortopi: waiting for another apply on database "app" to finish` on standard error, waits, and starts again. With the lock, it reads the counts of the rows that the connection deleted, updated, and inserted, from which the check of the counts starts ([The counts of the transaction](#the-counts-of-the-transaction)).
3. In one transaction at the isolation level `REPEATABLE READ`, it computes the plan with the code of `kortopi plan`: it checks every table, loads the declared rows into temporary tables, and compares them.
4. A table or a column that the database does not have yet is an error: apply the schema change first, or remove from the declaration a column that the schema dropped. So is a `NOT NULL` column without a default that neither the declaration nor `on_insert` names, in a table with rows to insert: those rows would get no value for it. So is a declared row that the deletions would delete, or whose declared column they would set, also without `--allow-delete` ([Declared rows in the way](#declared-rows-in-the-way)).
5. It prints the plan on standard output.
6. It checks the guards on deletions and the cycles of the foreign keys, and, when the plan has a row to write, that the session has `track_counts` on.
7. From referenced tables to referencing ones, it inserts the missing rows of each table and then updates the rows that differ. Right before each insert, it checks that the table still has a unique index on the columns of the match key, which keeps the insert from writing a row with the key of a row that the table holds, but on the few tables and keys where PostgreSQL refuses the check ([A match key that another session dropped or replaced](#a-match-key-that-another-session-dropped-or-replaced)).
8. With `--allow-delete`, it follows the foreign keys of the deletions again, after its inserts and updates, and stops when they reach other rows than the plan counted. It then deletes the rows that the declaration lacks, from referencing tables to referenced ones, and a table whose rows to delete a cascade from another table reaches before that table.
9. It runs the constraints and the constraint triggers that wait for the commit, as the commit would, and stops when one fails. After deletions, it checks what they did ([The guards on deletions](#the-guards-on-deletions)).
10. It checks the counts of the rows that its transaction deleted and updated against the plan, but beyond the plan in the tables that `allow_unplanned_changes` names, and checks `--max-delete` again with the deletions beyond the plan that the database counted there ([The counts of the transaction](#the-counts-of-the-transaction)).
11. It compares every declared table of the run with the database again, as the plan compared it, and stops when a difference is left but the deletions that it left out. Without `--allow-delete`, it also stops when the writes deleted rows of a table whose rows to delete it leaves in place, or inserted other rows into it than the rows to insert of the plan ([The check before the commit](#the-check-before-the-commit)).
12. It moves the sequence of each identity or `serial` column that it wrote explicit values into, beyond those values, and reads it again ([Sequences](#sequences)).
13. It commits, and prints what it wrote and where the sequences stand, with a note on standard error for each sequence that it left behind.

Each write picks its rows when it runs, with the conditions of the plan, and then writes them, and the apply holds both numbers to the plan, because an apply writes only the rows that its plan shows, with the values that it shows ([The counts of the writes](#the-counts-of-the-writes)):

- Every write must write the rows that its pick took.
- No write may pick more rows than the plan shows.
- A write that picks fewer rows found the others written already by the other writes of the apply, such as a trigger or the cascade of a foreign key `ON UPDATE CASCADE`, and goes on: a deletion found them gone, an update holding their declared values, and an insert there with their declared keys. The check of the counts and the check before the commit decide. An insert into a table of mode `insert`, or with values of `on_insert`, stops instead, since the check before the commit does not read every value that it would give ([An insert that finds other rows to insert than the plan shows](#an-insert-that-finds-other-rows-to-insert-than-the-plan-shows)).

A rule that would rewrite the statements of an apply stops the plan before that ([Declaration files](declaration.md#a-table-with-a-rule)).
Because the plan and the writes come from one snapshot, the printed plan is what the apply writes.
When another transaction changes the same rows in the meantime, the apply fails and asks you to run it again ([A concurrent change](#a-concurrent-change)).

An insert names the declared columns and the columns of `on_insert` in `kortopi.toml`, which get their values in every row that it inserts ([Declaration files](declaration.md#kortopitoml)), so every other column gets its default.
kortopi never updates a column of `on_insert`: a row that exists keeps what it holds.
An update gives a column whose value does not differ its stored value back, so a value that compares equal keeps its stored text.
After explicit values in an identity or `serial` column, an apply moves the sequence of the column beyond them, last before its commit ([Sequences](#sequences)).

### The check before the commit

After its writes, and after the check of the deletions, an apply compares every declared table of its run with the database again, in its transaction, with the comparison of the plan: the same keys, the same equality of each type, and the same settings ([How values are compared](comparison.md)).
It compares the tables without changes too, because a trigger of one table can write the rows of another.
With `--schema`, the tables of the run are those of its schemas: a declared table of another schema that a write of the run changes is not compared again, because the role of such a run may not read the other schemas. Its own run compares it.
It reads the declared columns, as a plan does, and writes nothing.
It commits only when what is left is what its output reports:

- no row to insert and no row to update, in any table;
- with `--allow-delete`, no row to delete;
- without `--allow-delete`, as many rows to delete in each table as the plan shows and the line `Not deleted:` counts. They are counted, not matched by their keys, because a cascade into a column of the match key can give a stored row that the declaration lacks another key. More rows mean that the writes added rows that the declaration lacks, and fewer that they deleted rows or moved them out of the table, as a change of a partition key does, which an apply without `--allow-delete` never does: both stop the apply.

A row that the writes delete together with another that they add leaves that number as it was.
So, without `--allow-delete`, the apply also reads what its transaction did to each table whose rows to delete it leaves in place, from the counts of the transaction ([The counts of the transaction](#the-counts-of-the-transaction)): the table must have lost no row, and gained none but the rows to insert of the plan ([Rows that the writes delete or add where the deletions are left out](#rows-that-the-writes-delete-or-add-where-the-deletions-are-left-out)).
A change of a key through `ON UPDATE CASCADE` is an update, and passes.
The counts need `track_counts` on ([`track_counts`](#track_counts)).
A partitioned table is checked by the number of its rows that the declaration lacks alone: PostgreSQL counts a row that moves from one of its partitions to another as a deletion and an insertion, which its counts cannot tell from a row deleted and another added, and such a move keeps the row in the table.
A declared partition has counts of its own, in which a row that moves out of it counts as deleted.
The check of the rows left in place leaves out tables of mode `upsert` and `insert`: they may hold rows that the declaration lacks, and the writes may add such rows.
A deletion or an update of such a row beyond the plan still stops every apply that writes, at the bounds of the counts, unless `allow_unplanned_changes` names the table ([The counts of the transaction](#the-counts-of-the-transaction)).

A table of mode `insert` is compared by its key alone, as in a plan, so its declared keys must all be there, and its other values are not checked.

So an apply stops before its commit when the database does something else with its writes than the declaration says: a trigger that changes the values that a write gives, skips a row, or writes rows of another declared table, the cascade or another action of a foreign key, or a rule created after the plan ([A difference that is left after the writes](#a-difference-that-is-left-after-the-writes)).
It commits when the tables are as declared, also when the other writes of the apply did the work of an update: two declared tables that a foreign key `ON UPDATE CASCADE` links change together, and the update of the referencing table finds its rows as declared already.
That holds when the cascaded column is not in the match key of the referencing table. When it is, the plan shows an insert of the row with the new key, and in mode `sync` a deletion of the row with the old one, for what the cascade does as one change of the key.
The cascade updates the row, which the plan does not show, so the check of the counts stops the apply, and names the foreign key ([Deletions or updates beyond the plan](#deletions-or-updates-beyond-the-plan)).
So does an apply of the schema of the referenced table alone, with `--schema`: the cascade updates a table outside its run.
In mode `upsert`, naming the referencing table in `allow_unplanned_changes` lets the update through: the insert finds its row written by the cascade, and goes on, and the check before the commit finds the tables as declared.
In mode `sync`, the row with the old key is gone. With `--allow-delete`, the cascade updates a row that the plan deletes, and the deletion then finds no row to delete: the counts of the deletions fall short of the plan, the update of the cascade goes beyond it, since the deletion did not delete the row, and the line names the foreign key. Without it, the check of the rows left in place does not let the change pass.
Or change the referenced key with a statement of your own first, an `UPDATE` of the referenced row, which the cascade follows, and then apply, which finds the rows as declared.

A table whose trigger rewrites a declared value, such as one that writes every label in lower case, makes every apply that writes such a value fail. Declare the value as the table stores it after the trigger, or leave the column out of the file, and give it a value in `on_insert` of `kortopi.toml` if new rows need one ([Declaration files](declaration.md#kortopitoml)): `on_insert` sets a column in new rows only and never compares it.
A trigger that rewrites a declared key, such as one that writes every code in capitals, leaves the table without the declared key after the insert, so the row to insert is left, and the advice says to declare each row with its key as the table stores it.
Once the table holds the key that the trigger writes, the insert itself fails on the match key ([A concurrent change](#a-concurrent-change)).

An apply that writes nothing, because nothing differs or only deletions that it leaves out differ, compares nothing again.
Ctrl-C during the comparison rolls the apply back, and an error of one of its queries, such as a `statement_timeout`, says that it came from the check before the commit, that the apply stops, and that nothing was changed:

```text
kortopi: the check before the commit, which compares table app.t again, failed, so the apply stops, and nothing was changed: find the rows to insert into table app.t: ...
kortopi: nothing was changed
```

The comparison reads the tables that the plan read and locked already, so a `statement_timeout` ends it while it works, not while it waits for a lock: allow the statement more time.

### The counts of the writes

The database reports how many rows the pick of a write took and how many its statement wrote, and the apply holds both to the plan:

| The write | Stops the apply when | Because |
|---|---|---|
| any | it writes other rows than its pick took | a trigger `BEFORE INSERT`, `BEFORE UPDATE`, or `BEFORE DELETE` that returns `NULL`, also one that writes the row itself, a policy of row-level security, or a rule created after the plan changed the statement |
| insert | its pick takes fewer rows than the plan shows, in a table of mode `insert` or with values of `on_insert` | another write of the apply inserted those declared rows first, with values that the check before the commit does not compare: in mode `insert`, beyond the key, and in the columns of `on_insert` |
| insert | its pick takes more rows than the plan shows | another write of the apply deleted declared rows after the plan |
| update | its pick takes more rows than the plan shows | another write of the apply took declared rows away from their declared values after the plan, and writing them back would write rows that no plan showed |
| deletion | its pick takes more rows than the plan shows | another write of the apply added rows that the declaration lacks after the plan |
| deletion | its pick takes fewer rows than the plan shows, in a declared partition | another write of the apply deleted those rows first, or moved them to another partition, which the counts of the tree cannot tell apart |

Any other write whose pick takes fewer rows than the plan shows goes on: a deletion in a table that is not a declared partition, an update, and an insert into a table of mode `sync` or `upsert` without values of `on_insert`.
The other rows were gone, held their declared values, or were there with their declared keys already.
The check of the counts finds a deletion or an update that the plan does not show ([The counts of the transaction](#the-counts-of-the-transaction)), and the check before the commit compares every declared value of the rows.
The columns that the declaration does not name hold what the other write gave them.
After the commit, one line names every such write ([Read the output](#read-the-output)).

### The counts of the transaction

PostgreSQL counts the rows that a transaction deletes, updates, and inserts in each table, in `pg_stat_xact_user_tables`.
Every apply reads these counts at the beginning of its transaction, after the lock of kortopi and before its first statement that creates a temporary table, which is the first that can fire an event trigger.
An apply that wrote a row reads them again after its last write, and takes the first read from the second, so that what the connection counted before the transaction does not count.
Both reads leave out the temporary tables of the session, and sum the counts of each tree of partitions by the partitioned table at its top.
So the check sees a deletion or an update that a trigger, a rule, a constraint trigger deferred to the commit, an event trigger, or an action of a foreign key made, whichever write of the apply fired it.

After its last write, the apply runs the constraints and the constraint triggers that wait for the commit, with `SET CONSTRAINTS ALL IMMEDIATE`, so that what they do is counted too, and a constraint that fails stops it there ([A deferred foreign key that fails at the commit](#a-deferred-foreign-key-that-fails-at-the-commit)).
After deletions, it then checks what they did ([The guards on deletions](#the-guards-on-deletions)).
It then reads the counts, and holds each table at the top of its tree to these bounds:

- The deletions must equal the rows that the apply deletes from the table by its plan, plus the rows that the foreign keys of its deletions delete there, as the plan counted them. The number of the plan is the one that the plan shows, not what the statement deleted. An apply without `--allow-delete` deletes no row by its plan.
- The updates must be at least the rows that the updates of the apply wrote, plus the rows that `SET NULL` and `SET DEFAULT` of its deletions change. They must be at most the rows to update that the plan shows for the table, plus the updates that the actions of its deletions can make, plus an allowance for the actions `ON UPDATE`.
- The allowance: for each foreign key with an action `ON UPDATE CASCADE`, `SET NULL`, or `SET DEFAULT` whose referencing table lies in the tree, the updates that the action makes in the rows of that table that the writes of the apply write too. The action reaches a row that references, by the values that it holds before the apply, a row of the referenced table whose referenced columns the plan changes. The first write of the apply records, in its round trip and before its statement, the reached rows that the plan updates, in whatever column, or deletes, in one temporary table for each declared table. After its last write, the apply holds them to the rows that each of its updates and deletions wrote, which the pick of the write holds ([The counts of the writes](#the-counts-of-the-writes)). A row to update gives 1 for each key whose action writes it, less 1, plus 1 where the update of the apply wrote it, and never less than 0: where the update of the apply finds the row as declared and writes nothing, one update of an action stands for the update of the plan. A key writes a row to update where the update of the declared table of the referenced row ran before the update of the table of the row, since the action runs at the end of the statement that changes the referenced row. Where that update ran after the update of the table of the row, or in the same statement, as for a key of a table to itself, the key writes the row only where the declaration holds, in each column of the key that it names, the value that the row stores: the update of the apply then leaves the key as it is, and the action finds the row after it. Where two keys of the table share a column, the action of one can change it, and the action of the other, which finds the row by the value that the column held before, then finds no row. So keys that share columns, directly or through another key, give 1 for a row where one of them that writes the row changes there a column that another holds, and 1 for each of them that writes the row otherwise. The apply tells this from the plan, and not from what the database writes: it takes `CASCADE` to change a column of the key where the plan changes the referenced column that pairs with it. `SET NULL` changes every column of the key, and `SET DEFAULT` writes every column, which the apply, since it does not read the default, takes to change each ([Known limits](#known-limits)). The order of the updates does not show an action whose referenced row another action changes, in a statement of its own. To see it, the first write records the version of each recorded row to update too, its `tableoid` and `ctid`, and the update of each declared table that has such rows first notes, in its round trip and before its statement, which of them the table holds by the match key in another version: in the heap, the storage of tables of PostgreSQL by default, every update of a row makes a new version of it in another place, so a write that stands wrote such a row before the update of its table. These system columns need `SELECT` on the table, the partition or the partitioned parent that the declaration names, which a privilege on each column does not give: a table that the role may not read so gets no versions and no note, and its rows give what the rules above give. A row to update to which every group of its keys gives 0 by the rules above gives 1 where it was written so. That 1 is all that the row gives the actions then, so one write of the row takes it, whatever made the write: an action, a trigger, a rule, an event trigger, or a function that a statement evaluates, as the default of a column ([Known limits](#known-limits)). A row to delete gives 1 for each key that reaches it, grouped in the same way, where the deletion of the apply deleted it with `--allow-delete`: its pick holds the row, or the deletion deleted as many rows as the plan deletes from the table, as where the action changed the match key of the row. A row that another write deleted first gives none, unless the deletion deleted another row in its place, which the plan does not show. The bound of the deletions stops that, except in a tree where an update can move a row to another partition: there that deletion, with an insertion beyond the plan, counts as an update, and takes 1 of the room of the row ([Known limits](#known-limits)). Another write of a reached row can take the room of an action, as a trigger that writes the row before the action, which then finds no row. A row that the apply cannot tell reached does not count, as where the role may not read a column of the key. A key whose triggers are disabled, or that is not enforced, gives none. So an action that updates a row that the deletion of the apply deletes, or that the update of the apply writes again after it, is within the plan, and an action on any other row has no room of its own, but in the limits that [Known limits](#known-limits) names.
- In a tree where an update can move a row to another partition, each deletion beyond the first bound must come with an insertion beyond the rows to insert that the plan shows, and counts as one update: PostgreSQL counts such a move as a deletion and an insertion.
- A table that no write of the plan and no foreign key of its writes reaches must show no deletion and no update.

Insertions are held elsewhere: in the tables that the deletions reach, from the first deletion ([Rows that a trigger inserts where the deletions reach](#rows-that-a-trigger-inserts-where-the-deletions-reach)), in the tables whose rows to delete an apply without `--allow-delete` leaves in place ([The check before the commit](#the-check-before-the-commit)), and by the comparison before the commit.
In the tables that `allow_unplanned_changes` names, the upper bounds do not hold, and the deletions beyond the plan count against `--max-delete` ([Tables that may change beyond the plan](#tables-that-may-change-beyond-the-plan)).
No declared table holds a foreign table as a partition, at any depth, since such a table has no key that can match rows ([Declaration files](declaration.md#a-key-that-cannot-match-rows)). A declared partition of a tree that holds one is held at the top of its tree, as every partition is, and the plan writes nothing in the foreign table, so the bounds hold there as in any tree ([Known limits](#known-limits)).

A table whose counts break a bound stops the apply before its commit, and one error names every such table ([Deletions or updates beyond the plan](#deletions-or-updates-beyond-the-plan)).
So a trigger of an insert or an update that deletes or updates a row that the plan does not show stops the apply as a trigger of a deletion does, with or without `--allow-delete`.
A trigger that does a write of the plan before the apply does it lets the apply go on, whatever the names of the tables: the write finds its rows written, and the counts hold what the trigger did.
The counts cannot tell everything ([Known limits](#known-limits)).

The bounds leave room where an action that the allowance counts does not write its row, as where a trigger wrote the row first, and a write of another row fits in that room.
So in each tree that holds a declared table whose reached rows the first write records, the apply also checks the rows that the plan does not show (ADR-0090, ADR-0091).
The check reads the declared tables of the tree that the role may read as a whole, its roots, with their partitions: the scanned part of the tree.
The first write saves, in its round trip, right after its pick and before the records of the allowance, the version of each row of the roots that the plan does not show: its `tableoid`, `ctid`, and `xmin`, in one more temporary table for each tree.
The save leaves out the rows that the plan shows as written: the rows that the updates of the declared tables of the tree write, and, in an apply that deletes, the rows that their deletions delete and the rows of the tree that the foreign keys of the deletions delete or change.
The same statement keeps each relation of the whole tree, with its file node, and, for the scanned part, the updates and the deletions that the database counted there since the beginning of the transaction. It reads the relations of the tree from `pg_inherits` in the transaction, which shows the snapshot of the apply and what its own transaction changed since.
Where a root is a partitioned table, the save keeps beside them the partitions that the newest catalogs hold below it, which a statement right before it reads with `pg_partition_tree` into one more temporary table: the scan of the root finds the partitions there, so the save also holds the rows of a partition that another session attached below the root after the apply began and before that statement, and the read checks it as the rest of the scanned part.
The save and that statement take no lock on a relation outside the roots: the apply holds the roots and their partitions from its plan on.
After the last write, in the round trip that reads the counts, the apply reads the scanned part again. Where it is one table that is no partitioned table, the read looks each saved row up by its place, which needs no room on the server that grows with the table; otherwise it joins the scanned part with the saved rows.
The lookup runs with `enable_tidscan` on, whatever the database, the role, or the connection sets. A `random_page_cost` of the session or of the tablespace of the table at which a scan of the whole table costs less than the lookup still makes PostgreSQL scan the table for each saved row, in time that grows with the square of its rows, while the apply holds its locks.
A tree within its bounds stops the apply where the read finds one of these, with a line for the tree in the one error ([Deletions or updates beyond the plan](#deletions-or-updates-beyond-the-plan)):

- A saved row that the scanned part no longer holds at its place with its `xmin`. In the heap, the storage of tables of PostgreSQL by default, an update, a deletion, and a move to another partition leave no version of the row at its place that the transaction sees, whatever made them: an action, a trigger, a rule, an event trigger, or a function that a statement evaluates.
- A relation of the scanned part with saved rows whose file node changed, or a relation outside the scanned part whose file node changed, whether it holds rows or not. A command that rewrites a relation after the first write places its rows anew, so their versions tell nothing there, whether the command changed a value or not: an `ALTER TABLE` that rewrites the table, as a change of the type of a column can, `CLUSTER`, also of a table in the order of its index, `ALTER TABLE ... SET TABLESPACE`, and a `TRUNCATE` of a relation that the transaction did not give a new file node before. The save holds no row of a relation outside the scanned part, so the read cannot tell that such a relation lost none. The file node of a relation outside the scanned part is the one that the transaction sees, so a command of another session that rewrites it, as `VACUUM FULL`, is no change.
- A relation that the transaction sees in the tree now and did not see there at the save, or that it saw there at the save and no longer sees: a partition that the transaction attached, detached, created, or dropped after the first write, anywhere in the tree. The read reads the saved rows alone, so it would not see the rows of an attached partition. So does a partition that only the newest catalogs held below a partitioned root at the save, as one that another session attached before it, and that they no longer hold: the transaction detached or dropped it, since no other session can while the apply holds `ACCESS SHARE` on it, and one that begins a `DETACH PARTITION ... CONCURRENTLY` leaves it in the newest catalogs until the apply ends.
- A partition that the newest catalogs hold below a partitioned root and neither list of the save holds: a partition that another session attached during or after the first write of the apply. Between the statement that lists the partitions and the save, `ATTACH PARTITION` can come in, as it takes no more than `SHARE UPDATE EXCLUSIVE` on the partitioned table where the tree has no default partition, and the scan of the save may then read the rows of the partition, though neither list holds it. After the save, `ATTACH PARTITION` can too, and the save holds no row of that partition, so a write of the transaction to one would pass within the room. Either way, the apply cannot tell whether its transaction changed rows of that partition. The line names the other session, and advises running the apply again, which saves the rows of the partition. A partition that another session attached before the statement that lists the partitions is one that the save holds.
- An update or a deletion that the database counted in the scanned part before the save, as an event trigger that fires for a temporary table of the apply makes, also one that a block of the event trigger rolled back. The save cannot tell which rows such a write wrote.
- An update or a deletion that the database counted outside the scanned part since the beginning of the transaction, where the plan shows no row, also one that a block of a trigger rolled back: the counts cannot tell it from one that stands. The counts follow the newest catalogs, so they hold a partition that another session attached outside the roots after the apply began too.

A lock of a row keeps its version, and so does a write of a row of the scanned part that a block of a trigger rolled back after the save.
A row that a trigger inserts is no row of the save, so the insertion passes, and so does an update of the inserted row in the scanned part.
A `TRUNCATE` and an insertion are no deletion and no update that the database counts, so the save takes the rows that they leave before it, and a `TRUNCATE` of a relation of the scanned part that the transaction gave a new file node before, as an earlier `TRUNCATE` does, empties it in place: rows that an insertion puts back at the saved places with the same `xmin` read as saved ([Known limits](#known-limits)).
The effect of the deletions changes rows that the plan shows, which the counts cannot tell from others. So where a foreign key `ON DELETE` of a relation of the tree outside the roots can reach rows, or rows that the plan could not tell, the check reads the tree through the table at its top, as its one root, and needs then `USAGE` on the schema of that table, `SELECT` on it, and no row-level security in effect for it, in a tree that holds no foreign table. A key of a partitioned table above a declared partition counts so, also where the rows that it reaches lie in the declared partition.
The check leaves out these trees:

- a tree that `allow_unplanned_changes` names
- a tree with a declared table whose rows the plan writes and that the role may not read as a whole
- a tree without a declared table that the role may read as a whole
- where the effect of the deletions reaches outside the roots, a tree whose table at the top the role may not read as a whole and by its name, and a tree that holds a foreign table

A declared table that the plan does not write and that the role may not read as a whole is held as the rest of the tree.
Such a tree is held to its bounds alone, and no apply stops for a privilege that the check lacks ([What an apply needs](#what-an-apply-needs), [Known limits](#known-limits)).
The save scans the roots, and holds a row for each row of them that the plan does not show.
Where the read joins the scanned part with those rows, for a partitioned root or several roots, the room that it needs on the server grows with the scanned part, not with the plan: on a large table, it can fail on a limit of the server, as `temp_file_limit`, where an apply without the check commits. So can the save, for a lack of disk or memory.
The error then says what the statement holds, and advises raising the limit that the message names, or naming the table in `allow_unplanned_changes`, which leaves its tree out of the check ([Deletions or updates beyond the plan](#deletions-or-updates-beyond-the-plan)).
Below a partitioned root, a command of another session that needs `ACCESS EXCLUSIVE` on a partition, as `ALTER TABLE ... DETACH PARTITION` without `CONCURRENTLY` and `DROP TABLE` of a partition do, or on the root, as `CREATE TABLE ... PARTITION OF` does, waits for the commit of the apply, which holds the root and its partitions from its plan on, as any apply that reads a partitioned table does.
Outside the roots, the check takes no lock: a partition that another session holds there in `ACCESS EXCLUSIVE` mode does not make the first write wait, and one that another session attaches, creates, detaches, or drops there while the apply runs does not stop it, as before ADR-0090. A write of the transaction to such a partition is held by the counts.
PostgreSQL itself takes `ACCESS SHARE` on the partitioned table above a declared partition at the first insertion or update of the partition on a server connection, as it reads the bounds of the partition to check the new rows, and holds it until the commit; a deletion takes none.
From that write on, a `CREATE TABLE ... PARTITION OF` of that partitioned table, a `DETACH PARTITION` from it, also with `CONCURRENTLY`, and a `DROP TABLE` of another partition of it by another session wait for the commit of the apply; an `ATTACH PARTITION` does not.
On a server connection whose earlier transaction inserted or updated rows of the partition, as can happen behind a connection pooler, PostgreSQL does not take that lock again.

### Sequences

A table with an identity or `serial` key is often declared with its IDs, while the application inserts rows with IDs from the sequence of the key.
After an apply that inserts the declared rows with their IDs, the sequence would give one of those IDs next, and the next insert of the application would fail on the key.
So an apply moves the sequence, last before its commit, until the value that it gives next lies beyond the values of the column:

```text
$ kortopi apply --dir data
billing.fees (upsert, key: id)
  + id=3  name=express  amount=900
  1 to insert, 0 to update
  sequence billing.fees_id_seq of column id: next value 3 -> 4

Plan: 1 to insert, 0 to update, 0 to delete in 1 table.

Applied: 1 inserted, 0 updated, 0 deleted.
Sequence billing.fees_id_seq of billing.fees (id): next value 3 -> 4.
```

Which sequences:

- The sequence of an identity column, `GENERATED BY DEFAULT` or `ALWAYS`, and the sequence that a column of type `smallint`, `integer`, or `bigint` owns, as `serial`, `smallserial`, and `bigserial` make it, when the default of the column is the next value of that sequence and nothing else.
- Only when the apply writes explicit values into the column in this run: it inserts rows, and the column is declared or named by `on_insert`, or it updates rows, and an update changes the column.

Where it moves:

- The goal is the first value of the sequence beyond the largest value of the column, as the apply sees the table after its writes, or below the smallest for a sequence that counts down. The move keeps the values of the sequence at its increment: with `INCREMENT 10` and a next value of 25, a largest value of 41 makes the goal 45.
- A sequence whose next value lies beyond the values of the column already is left alone, and the plan shows no line for it. So is a column that holds no value, and a sequence that gives no more values.
- A sequence that cycles has no next value beyond the values of the column for good, and is left as it is. So is a sequence whose `MAXVALUE`, or `MINVALUE` for one that counts down, comes before the goal; the plan says which limit to raise or lower, or, when the limit is the largest or smallest value of the type of the sequence, that no value of the type lies beyond it.
- A plan computes the goal from the stored rows and the declared values. A stored row that the apply updates or deletes counts there with its stored value, so the apply, which computes the goal again after its writes, can move the sequence less far than the plan shows.
- The number of values of a move is exact at the limits of `bigint`: with `INCREMENT 2` and a next value of 3, a largest value of 9223372036854775806 makes the goal 9223372036854775807.

How it moves, and what can still happen:

- Before its first move, the apply has run the constraints that wait for the commit, after its last write, with `SET CONSTRAINTS ALL IMMEDIATE`, as the commit would: the foreign keys that it deferred, and those that are `INITIALLY DEFERRED`. One that fails stops the apply before any sequence moves, and nothing is changed ([A deferred foreign key that fails at the commit](#a-deferred-foreign-key-that-fails-at-the-commit)).
- For a move of at most 100,000 values, the apply takes them with `nextval`, which never moves a sequence back, also while other sessions take values from it: a value that another session takes is a value that the move no longer needs. The walk goes on until the value that `nextval` returns lies beyond the column, also when the first values come from the cache of the session of the apply, as an insert of the apply into a column whose default takes a value of the sequence fills it; it calls `nextval` at most as many times as the move takes plus the `CACHE` of the sequence. A move takes about half a millisecond for each thousand values.
- A longer move sets the sequence with `setval`, in the one statement that read where the sequence stood, after it read the column. It moves the sequence back only if other sessions take more than 100,000 values from it between that read and the `setval`, within the one statement.
- Each move reads the sequence, moves it, and reads it again, each statement in a savepoint of its own. What the line after the commit says comes from the read after the move: a sequence beyond the column moved, to the value that it gives next to every session; one still behind it stays behind, with how to move it the rest of the way; one that another session set back while the apply moved it is said to be set back. When the read after a move fails, the line says that the sequence moved to a value that is not known.
- A sequence with `CACHE` above 1 hands each session a block of values. The walk of the apply takes a whole block from it, so it skips up to a block of values more than the goal: with `CACHE 20`, the plan says `next value 3 -> 4`, and the apply says `next value 3 -> 23`. A session that took its block before the move hands those values out after it, and they can be values that the apply wrote.
- A move is not rolled back with the transaction. When the commit then fails, or an interrupt comes after the moves, the rows are not written and the sequences stay moved, which only skips values, and the last line says so:

  ```text
  kortopi: nothing was changed but the sequences that the apply had moved before its commit, which a rollback does not move back, so they only skip values: billing.fees_id_seq to next value 4
  ```

  An interrupt during a move, or during the read after it, or a connection that breaks, stops the apply before it can read the sequence again, and the line names that sequence as one that may have moved forward: `billing.fees_id_seq, which may have moved forward`. When the outcome of the commit is not known ([Read the output](#read-the-output)), a line after the error names the sequences that moved all the same, and a note for each sequence that the apply left behind gives its move, for the case that the commit was made.
- An interrupt before the moves leaves every sequence where it was.
- A statement of a move that PostgreSQL ends, as `lock_timeout` does on a lock that another session holds on the sequence, or `statement_timeout` during a long walk, does not stop the apply. `nextval` never gives back the values that it took, so the sequence can stay where it was or stand part way to its goal. The apply reads it again, commits the rows, and says where the sequence stands, why, and how to move it the rest of the way:

  ```text
  Sequence billing.fees_id_seq of billing.fees (id): next value 2 -> 40002, not to 100001: the statement that moves it failed: ERROR: canceling statement due to statement timeout (SQLSTATE 57014): statement_timeout of the session, or another session, cancelled the statement.
  ```

- Between the write of an explicit value and the end of the move, a session that takes a value from the sequence can get a value that the apply wrote: its insert waits for the commit of the apply and then fails on the key. During a walk with `nextval`, this lasts up to about 50 milliseconds.

A lock that another session holds on a sequence holds each statement on that sequence up for 5 seconds at most, or for `--lock-timeout` when it is shorter: a plan reads each sequence once, and an apply runs three statements on each sequence that it moves, so a run waits up to that long for each such statement on each locked sequence. Each statement runs with that `lock_timeout`, in its savepoint, which it rolls back and releases, and which gives `lock_timeout` its value again afterwards. A plan whose read PostgreSQL ends says that it could not read the sequence and goes on, and the apply then tries the move all the same ([kortopi plan](plan.md#sequences)). Once the apply has taken a value with `nextval`, it holds the lock of `nextval` on the sequence until its commit.

A sequence that another session dropped, or renamed and replaced with another under its name, after the run began, stops neither: the statements name the sequence by its name, which then names another sequence, or none. The plan says that it could not read the sequence, and the apply leaves it, with a note that says how to find the sequence that the column owns now, with `pg_get_serial_sequence`, and gives the statement that moves it.

Privileges:

- A read of the sequence needs `SELECT` on it and `USAGE` on its schema. A walk with `nextval` needs `USAGE` or `UPDATE` on the sequence, and a `setval` needs `UPDATE`.
- The plan decides by the move that the position of the sequence calls for. A role that may not read the sequence, or may not make that move, applies the rows all the same, and the plan says why the sequence stays and what to grant. The exit status does not change:

  ```text
    sequence billing.fees_id_seq of column id: next value 3, not moved to 4: the role may not take values from the sequence: grant the role USAGE on sequence billing.fees_id_seq, or take 1 value from it as a role that may, with SELECT pg_catalog.nextval('"billing"."fees_id_seq"'::pg_catalog.regclass) FROM pg_catalog.generate_series(1, 1)
  ```

- A role that may take values and faces a move of more than 100,000 values gets the advice to be granted `UPDATE`, or the `setval` for a role that may. When the writes of the apply turn the walk of the plan into such a move, the statement of the move fails in its savepoint for want of `UPDATE`, the rows commit, and the line says so.
- When the writes of the apply turn a `setval` of the plan, which the role may not make, into a walk, which it may, the apply leaves the sequence as its plan shows, and says `the plan showed a move that the role may not make, and an apply makes only the moves that its plan shows`, with the walk to take.
- The advice names the sequence and its schema as identifiers of SQL, quoted where PostgreSQL needs it. Its statement takes as many values as the move would, which never moves the sequence back; for a move of more than 100,000 values, it is a `setval`, to run while nothing else takes values from the sequence.

After the commit, each sequence that the apply left behind the values of its column, or whose position it does not know, also gets a note on standard error, with what to do from where the apply read the sequence after its writes:

```text
note: sequence billing.fees_id_seq of column id of table billing.fees: next value 3, not moved to 4: the role may not take values from the sequence: grant the role USAGE on sequence billing.fees_id_seq, or take 1 value from it as a role that may, with SELECT pg_catalog.nextval('"billing"."fees_id_seq"'::pg_catalog.regclass) FROM pg_catalog.generate_series(1, 1)
```

A sequence whose position the apply does not know, because a read failed before or after the move, or because the role may not read it, gets the statement that the plan as SQL writes for it, on one line, after `move it once it can be read, as a role that may read and update it, with`. It reads the column and the sequence when it runs, and moves the sequence no further than the column needs, so it is the statement to run whatever the position is.

A sequence whose limit comes before the goal says which: its `MAXVALUE` or `MINVALUE`, which a team can raise or lower, or the largest or smallest value of its type, beyond which no value lies. The advice then gives the sequence the type of its column, with `ALTER SEQUENCE ... AS bigint`, when the column takes larger values already, as a `serial` column that became `bigint` does, or gives the column and its sequence the type `bigint`; there is none for `bigint`.

What an apply does not move:

- a sequence that a column uses without owning it, such as a sequence that several tables share, or the sequence of a partitioned table that a declared partition uses;
- the sequence of a column whose default does more than take the next value, such as `nextval(...) * 10`, or of a column of another type or of a domain;
- the sequence of a column that the apply writes no explicit value into in this run, even when it is behind, as after an apply of an earlier version of kortopi: the next apply that writes the column moves it;
- the sequences of tables that the declaration does not hold.

### The settings of the writes

An apply reads and compares in the settings that a plan pins ([How values are compared](comparison.md#the-settings-of-the-session)), so the declared values and the values of `on_insert` mean the same in every environment.
Its inserts, updates, and deletions, and its commit, run with the settings that the session had before kortopi pinned them, but `client_encoding`: what the server, `ALTER DATABASE ... SET`, `ALTER ROLE ... SET`, `PGOPTIONS`, and `PGTZ` set.
With `--lock-timeout`, `lock_timeout` is the value of the flag there too.
So the defaults, the triggers, the actions of the foreign keys, and the deferred checks that the writes fire see what the statements of your application see on the same server connection:

- A default `now()` into a `timestamp` column, or `current_date`, gives the time and the date of the database's `TimeZone`, and a default that turns a value into text gives the form of its `DateStyle` and `IntervalStyle`.
- A trigger that names a table without its schema finds it through the search path of the role.
- A trigger that writes a table with row-level security is held to its policies as your application's statement is.

Which rows to write, and which columns of a row to update, is decided just before each write, in the pinned settings, with the comparisons of the plan; the write then takes those rows, the stored ones by their match key, and compares no other value.
Each setting is local to the transaction, so the connection has its own settings again after the apply, also through a connection pooler.
An apply reads these settings in the message that begins its transaction, before it sets anything there, so they are the values that the session has on the server connection that runs the transaction ([ADR-0074](../adr/ADR-0074-read-the-settings-of-the-session-of-an-apply-in-the-message-that-begins-its-transaction.md)).
Behind a connection pooler in transaction mode, a session holds a server connection only during a transaction, and a `SET` that another client of the pool ran for its session can stay on that server connection for the clients after it. The writes of an apply that runs on such a server connection see that value, as the statements of your application that run there see it.
A pooler can set some parameters again for each client. Through one pooler, on PostgreSQL 18 and 15, `TimeZone` and `DateStyle` were set again for each client, and `search_path` too on PostgreSQL 18, which reports it to the client. `extra_float_digits` and `bytea_output` stayed on the server connection for every later client, and so did a `SET search_path` on PostgreSQL 15. A new client of the application on the same server connection saw exactly what the apply saw.
kortopi leaves no setting on a server connection. Through such a pool, give a setting that the writes need to the role or the database rather than to a session with `SET`: each session on a server connection starts with it, but a `SET` of another client on that server connection overrides it, and can stay. Or run the apply on a connection that does not go through the pool, so that its writes see the settings of its own session, whatever the other clients set.
A trigger that fails in the settings of your application fails the apply too, with the error of PostgreSQL, and nothing is changed.

### In the database

In the database, an apply does the following and nothing else, in this order:

1. It begins one transaction, and in the same message reads the settings of the session that its writes use, with `SHOW`.
2. It sets the isolation level of the transaction to `REPEATABLE READ`, with the `lock_timeout` of `--lock-timeout` when it is given, takes the lock of kortopi with `pg_try_advisory_xact_lock`, and pins the settings that change how values are read. In one round trip, it reads `session_replication_role`, `track_counts`, and the counts of the rows that the connection deleted, updated, and inserted, in `pg_stat_xact_user_tables`.
3. It reads the catalogs, and checks each value of `on_insert` in a temporary table of its column alone, inside a savepoint that it rolls back, as a plan does.
4. For each declared table, it creates a temporary table, loads the declared rows into it, and compares them with the table, as a plan does, and keeps the temporary table until the commit. When rows are to be deleted, it follows the foreign keys of the deletions with queries, and keeps the rows that they reach in one more temporary table ([The guards on deletions](#the-guards-on-deletions)). When it has a row to write, it then reads from the catalogs the triggers, the rules, and the event triggers that its run can fire, without a lock, as a plan does ([kortopi plan](plan.md#the-triggers-that-a-run-can-fire)).
5. When a cycle of foreign keys needs it, it defers their checks with `SET CONSTRAINTS`.
6. For each write, in one round trip: a statement in the pinned settings picks the rows into one more temporary table, and an insert with values of `on_insert` reads them into another, typed like their columns; `set_config` sets the settings of the session; the insert, the update, or the deletion takes the picked rows; and `set_config` pins the settings again. At the first write, right after the pick and in the pinned settings, it creates a temporary table for each tree whose rows it checks, which saves the versions of the rows that the plan does not show, and one for each declared table whose rows the actions `ON UPDATE` reach ([The counts of the transaction](#the-counts-of-the-transaction)). Before the first deletion, in the pinned settings, it follows the foreign keys of the deletions again.
   After the last write, in one round trip, `set_config` sets the settings of the session, `SET CONSTRAINTS ALL IMMEDIATE` runs the constraints that wait for the commit, `set_config` pins the settings again, and queries read the counts of the rows that the transaction deleted, updated, and inserted, in `pg_stat_xact_user_tables`, what the writes did to the rows that the actions `ON UPDATE` reach, and the saved rows that the transaction wrote. After deletions, it then reads the rows that the walk reached.
7. In the pinned settings, it runs the queries of the comparison of each declared table of the run again.
8. For each sequence to move, three statements, each in a savepoint of its own that it rolls back and releases, after `set_config` gives `lock_timeout` the bound of a statement on a sequence: one reads the column and the sequence; one reads them again and moves the sequence, with `nextval` or `setval`; and one reads them again after the move. The rollback gives `lock_timeout` its value again, and keeps what `nextval` and `setval` did. A sequence that the plan shows staying for want of a privilege is read once, for the advice ([Sequences](#sequences)).
9. It sends the settings of the session and `COMMIT` in one message.

Every temporary table is dropped at the commit, and every setting ends with the transaction.
A move of a sequence lasts: PostgreSQL rolls back neither `nextval` nor `setval`.

### Foreign keys and cycles

The order of the tables comes from the foreign keys in the catalogs, so a new foreign key changes it on the next run.

- A table that references itself needs nothing: PostgreSQL checks the key at the end of each statement.
- A declared partition is ordered by the foreign keys of its tree: the keys that its partitioned tables define, at every depth, which PostgreSQL copies to each partition, and the keys of its own partitions. A declared partitioned table is ordered by the keys that its partitions define too. A key that references a partitioned table orders each of its declared partitions as the referenced table. A partition that holds a key equal to that of its partitioned table before it is attached keeps the name of that key for its copy, and the key of the partitioned table orders it; a key that differs stays a key of its own, beside the copy, and orders it too. Each key counts once for each pair of declared tables that it links, and the error of a cycle names each key once, by the table that defines it, with the declared tables whose rows it checks, as in `"rates_region_id_fkey" of app.rates (for the rows of app.rates_low)`.
- A partitioned table that references itself links its declared partitions with each other, both ways, where a row of one can reference a row of another: when two of them have rows to write, the key is deferred if it is `DEFERRABLE`, and the apply stops before any write if it is not, as for any cycle. Declare the partitioned table as a whole, or make the key `DEFERRABLE`. Declared as a whole, the table references itself, and needs nothing.
- A key keeps two partitions apart, and links them not, when it maps each column of the partition key to itself at the partitioned table where the trees of the two partitions part, and the partition key has the default operator class of its type and a deterministic collation: a row and the row that it references then have equal values in that key, which that class compares as the key does, so PostgreSQL routes them to the same partition. A table of each tenant whose key holds the tenant is such a table: its partitions are written in the order of their names, and nothing is deferred. The apply keeps the link where this is not certain: a partition key that is an expression, a column of it that the key does not map to itself, a collation of the partition key that differs from that of the column or that is not deterministic, an operator class that is not the default one, and an operator family of the partition key that lacks the equality of the key. Another class can place equal values in two partitions: `text_pattern_ops` compares bytes, while `=` of the key compares by the collation, which can hold `'A'` and `'a'` equal.
- When two or more tables reference each other in a cycle, and two or more of them have rows to write, kortopi defers the cycle's foreign keys that are `DEFERRABLE` until the commit. A cycle with no deferrable key is then an error before any write, which names the tables and the keys and says to declare one of them `DEFERRABLE`.
- `SET CONSTRAINTS`, which defers the keys, names a constraint by its schema and name. When another table in that schema has a constraint of the same name that is not deferrable, the apply stops and asks you to rename one of them. A constraint `NOT ENFORCED` that is not deferrable counts too: `SET CONSTRAINTS` refuses it as well. A key that a declared partition holds through its partitioned table is deferred by the name and the schema of the partitioned table that defines it: PostgreSQL defers with it the copies that it made of it for the partitions on either side, also in another schema, so a constraint of the same name in the schema of the partition is no obstacle.
- A foreign key `NOT ENFORCED`, which PostgreSQL 18 allows, has no triggers: PostgreSQL neither checks it nor runs its action. So it does not order the tables, it is never deferred, also when it is `DEFERRABLE`, and it closes no cycle. Two tables that reference each other, through a key that PostgreSQL enforces one way and a key `NOT ENFORCED` the other way, are written in the order of the first key, and need nothing.
- When another session makes such a key enforced while an apply runs, a change that has not committed when the apply reads the referencing table waits for the apply, and then checks the rows that the apply committed. A change that commits between the snapshot of the apply and that read leaves the catalogs of the snapshot showing the key `NOT ENFORCED`, while PostgreSQL checks it on the writes: so does a change that holds its lock when the apply begins, since the apply waits for it at that read. A write that the key then refuses stops the apply with an error that names the change ([A key made enforced during the apply](#a-key-made-enforced-during-the-apply)), and nothing is changed. The next apply orders the tables by the key, or refuses the cycle. Make such changes before an apply, not while it runs ([In a deployment](#in-a-deployment)).
- With `--schema`, a table outside the run does not change the order of its own, but a partitioned table outside the run whose key a declared partition of the run holds orders the partition through that key, which is deferred in the schema of the partitioned table. If a row breaks a foreign key to a table outside the run, the error of PostgreSQL names the table and the constraint.

## The guards on deletions

Rows are deleted only when all of these hold:

1. The table has the mode `sync` in `kortopi.toml`.
2. The apply runs with `--allow-delete`.
3. The rows that the deletions of the whole run delete or change are no more than `--max-delete`, 100 by default: the rows to delete of every table, the rows that foreign keys `ON DELETE CASCADE` delete with them at every depth, and the rows that `ON DELETE SET NULL` and `SET DEFAULT` change, each row once.

The plan counts these rows before the apply writes anything ([kortopi plan](plan.md#what-the-deletions-also-do)).
In the tables that `allow_unplanned_changes` of `kortopi.toml` names, the deletions beyond the plan that the database counts count too, and the apply counts them after its last write ([Tables that may change beyond the plan](#tables-that-may-change-beyond-the-plan)).
With `--allow-delete`, the apply also stops before any write in these cases:

- The deletions would delete or change rows of a table that the role may not read, at any depth, so those rows cannot be counted.
- `SET NULL` or `SET DEFAULT` would change a column that another foreign key references, whose action `ON UPDATE` kortopi does not follow.
- A foreign key that the deletions reach has its triggers disabled, under any action, `NO ACTION` and `RESTRICT` too: PostgreSQL would neither run its action nor check it.

A declared row that the deletions would delete, or whose declared column they would set to NULL or to its default, is a mistake of the declaration: a plan and an apply, with or without `--allow-delete`, report it before any write ([Declared rows in the way](#declared-rows-in-the-way)).

What stops an apply with `--allow-delete`, and what to do:

| The deletions reach a table | Grant or change |
|---|---|
| in a schema that the role may not use | `USAGE` on the schema and `SELECT` on the table |
| that the role may read only in some columns, or not at all | `SELECT` on the table, not only on columns |
| with row-level security for the role | apply as a role with `BYPASSRLS`, or as the owner of the table if it does not force row-level security |
| whose referenced columns the role may not read | `SELECT` on the referenced table |
| through a foreign key whose triggers are disabled | enable the triggers of the referenced table |
| whose columns SET NULL or SET DEFAULT changes, and another key references | change or remove the referencing rows first |

After its inserts and updates, just before the first deletion, the apply follows the foreign keys again and compares what they reach with the plan, step by step.
A row that it wrote and that the plan could not see, because a default of a column, a value of `on_insert`, a trigger, or a rule created after the plan gave it a reference, stops it then ([The deletions reach other rows after the inserts and updates](#the-deletions-reach-other-rows-after-the-inserts-and-updates)).
After the deletions, it first runs the constraints and the constraint triggers that its writes deferred to the commit, with the settings of the session, as the commit would run them and as every apply that writes does, so that every check of a foreign key has run ([The counts of the transaction](#the-counts-of-the-transaction)).
It then reads again, in its transaction, the relations that the deletions can reach and the declared tables, which it read before its first deletion, and the locks in `ACCESS EXCLUSIVE` mode that its transaction holds: the tables with rows to delete and the tables that the deletions reach, with the whole trees of partitions that hold them, the tables and materialized views that `allow_unplanned_changes` names, and the declared tables, with their partitions.
One that a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger dropped, renamed, moved to another schema, detached, or attached to another table, or whose schema it renamed, a partition that it attached to one or created in one, and one that it locked in `ACCESS EXCLUSIVE` mode, as `TRUNCATE` and many changes of the definition of a table do, stop the apply, but for such a lock on a relation that `allow_unplanned_changes` names ([The schema changed while the apply ran](#the-schema-changed-while-the-apply-ran)).
It also reads again, in its transaction, the schema of the tables that the deletions reach, which it read before its first write: a foreign key, a trigger, a rule, or a constraint that its transaction added, created, dropped, renamed, changed, enabled, or disabled, also through a trigger of an insert or an update, stops the apply, with an error that names the change as it was made ([The schema changed while the apply ran](#the-schema-changed-while-the-apply-ran)).
It then compares the schema that decides what the deletions do, as its snapshot saw it, with what it is now, which a second connection reads: the foreign keys that reference or that are held by the tables with rows to delete and the tables that the deletions reach, the partitions of these tables, and whether a detach of one has begun, their triggers, their rules, and their unique keys, primary keys, and exclusion constraints that are deferrable.
A foreign key, a trigger, a rule, or a partition that another session added, dropped, or changed after the apply began, a partition that it began to detach with `DETACH PARTITION ... CONCURRENTLY`, which the checks of foreign keys leave out at once, or the triggers of a foreign key that it enabled or disabled, stops the apply, with an error that names it ([The schema changed while the apply ran](#the-schema-changed-while-the-apply-ran)).
From then on, no check of a foreign key and no write of the apply is left, so a schema change that commits after the comparison cannot act on what the deletions did.
Apply schema changes before kortopi, not while an apply runs ([In a deployment](#in-a-deployment)).
It then checks that every row that the plan counted is gone or changed ([Rows that the deletions did not delete, or other rows that they deleted](#rows-that-the-deletions-did-not-delete-or-other-rows-that-they-deleted)).
The check of the counts follows, as in every apply that writes: from the beginning of the transaction, every table must have lost the rows that the plan deletes and its foreign keys delete, and its rows must have been updated no fewer times than the updates of the apply wrote rows and the plan counted rows that the actions of the deletions change, and no more than the plan and those actions can update. A table that the plan did not reach must have lost or changed none ([The counts of the transaction](#the-counts-of-the-transaction)).
A table whose rows the deletions delete or change, with the whole tree of partitions that holds it, must have gained no insertion since the first deletion but one for each row that `SET NULL` or `SET DEFAULT` moves to another partition, and no such tree may have fewer counts than at the first deletion, named or not, as a `TRUNCATE` in the transaction leaves it, whose lock stops the apply before that on a relation that the setting does not name ([Rows that a trigger inserts where the deletions reach](#rows-that-a-trigger-inserts-where-the-deletions-reach)).
That finds a trigger or a rule that deletes rows of other tables, updates more rows than the plan allows, or inserts rows into a table that the deletions reach, as a row that puts back one that the plan shows as deleted does ([Known limits](#known-limits)), but in the tables that `allow_unplanned_changes` names, which may change beyond the plan ([Tables that may change beyond the plan](#tables-that-may-change-beyond-the-plan)).
The check before the commit then compares the declared tables, and finds a declared value that a trigger of a deletion changes, or a row that it adds to a declared table of mode `sync` that the deletions do not reach ([The check before the commit](#the-check-before-the-commit)).
A plan stops on a rule of a declared table that the apply would fire ([Declaration files](declaration.md#a-table-with-a-rule)), but a cascade also fires the rules of the tables that it reaches, those of tables that the declaration does not hold among them.

### An example

The table `catalog.plans` has the mode `sync` and the match key `code`, and `billing.subscriptions` references it through `plan_id`.
The declaration renames a plan, adds a plan and room types, and drops the plan `legacy`, which one subscription still uses.

Without `--allow-delete`, the apply writes everything but the deletion:

```text
$ kortopi apply --dir data
catalog.plans (sync, key: code)
  + code=team  name=Team  price=40.00
  ~ code=pro  name: Pro -> "Pro Plan"  price: 20.00 -> 25.00
  - code=legacy
  1 to insert, 1 to update, 1 to delete
  Through foreign keys, the deletion of this row also reaches other rows:
    1 row of billing.subscriptions (plan_id) references it through subscriptions_plan_id_fkey, ON DELETE NO ACTION, so the deletion fails while this row references it.

facility.room_types (upsert, key: code)
  + code=suite  name="Suite Room"  capacity=4
  ~ code=twin  capacity: 2 -> 3
  1 to insert, 1 to update

facility.rooms (upsert, key: id)
  + id=103  room_type=suite  note=NULL
  1 to insert, 0 to update

Plan: 3 to insert, 2 to update, 1 to delete in 3 tables.
Through foreign keys ON DELETE NO ACTION or RESTRICT, 1 row makes the deletion fail.

Applied: 3 inserted, 2 updated, 0 deleted.
Not deleted: 1 row of 1 table. Run apply with --allow-delete to delete it.
```

The exit status is 0, and `kortopi plan --exit-code` now shows the row `legacy` as the remaining difference.
The block after the counts of the table says that the deletion would fail while the subscription refers to the plan.
With `--allow-delete`, the deletion fails on that foreign key, and nothing is changed.

When the foreign key is `ON DELETE CASCADE` instead, the subscription would be deleted with the plan, and it counts toward the limit:

```text
$ kortopi apply --dir data --allow-delete --max-delete 1
catalog.plans (sync, key: code)
  - code=legacy
  0 to insert, 0 to update, 1 to delete
  Through foreign keys, the deletion of this row also reaches other rows:
    1 row of billing.subscriptions (plan_id) references it through subscriptions_plan_id_fkey, ON DELETE CASCADE, so the deletion deletes this row too.

Plan: 0 to insert, 0 to update, 1 to delete in 3 tables.
Through foreign keys, the deletion also deletes 1 row.
2 tables without changes are not shown.
kortopi: the apply would delete 2 rows, more than the limit of 1: 1 row of catalog.plans to delete, and 1 row that ON DELETE CASCADE deletes with them (1 row of billing.subscriptions): check the rows to delete with kortopi plan, and if they are right, raise the limit with --max-delete 2
kortopi: nothing was changed
```

The limit counts every level of a cascade, and the rows that `SET NULL` and `SET DEFAULT` change, as the plan shows them: a deletion of a plan whose order has 50,000 lines, with 2,000 notes on them, counts each of those rows, and stops at the default limit.
A line of the plan that sums up the levels of one foreign key counts at all of them: the deletion of a row whose cascade runs along a chain of 300 rows of a table that references itself counts 301 rows, as the plan shows them on two lines and the row to delete ([kortopi plan](plan.md#what-the-deletions-also-do)).

The plan goes to standard output and the errors to standard error, so the lines come in this order on a terminal.
When the subscription no longer refers to the plan, the apply deletes it:

```text
$ kortopi apply --dir data --allow-delete
catalog.plans (sync, key: code)
  - code=legacy
  0 to insert, 0 to update, 1 to delete

Plan: 0 to insert, 0 to update, 1 to delete in 3 tables.
2 tables without changes are not shown.

Applied: 0 inserted, 0 updated, 1 deleted.
```

### Tables that may change beyond the plan

A trigger, a rule, a constraint trigger deferred to the commit, or an event trigger can delete, change, or insert rows of other tables when a row is written, and a plan cannot follow it.
The check of the counts then stops the apply, also when the trigger does what the team wants ([The counts of the transaction](#the-counts-of-the-transaction)).
`allow_unplanned_changes` in `kortopi.toml` names the tables where that is allowed ([Declaration files](declaration.md#tables-that-may-change-beyond-the-plan)).

A trigger `AFTER DELETE` of `shop.categories` deletes the labels of the category from `shop.category_labels`, which no foreign key links, and takes 1 off the count of categories in `shop.totals`:

```toml
allow_unplanned_changes = ["shop.category_labels", "shop.totals"]

[tables."shop.categories"]
mode = "sync"
```

```text
$ kortopi apply --dir data --allow-delete
shop.categories (sync, key: code)
  - code=games
  0 to insert, 0 to update, 1 to delete

Plan: 0 to insert, 0 to update, 1 to delete in 1 table.
The writes may also delete, update, or insert rows of shop.category_labels and shop.totals beyond what the plan shows, which allow_unplanned_changes in kortopi.toml allows.

Applied: 0 inserted, 0 updated, 1 deleted.
Unplanned changes in shop.category_labels, by the counts of the database: 2 deletions.
Unplanned changes in shop.totals, by the counts of the database: 1 update.
```

Without the setting, the same apply stops with one error that names both tables, and nothing is changed ([Deletions or updates beyond the plan](#deletions-or-updates-beyond-the-plan)).
A trigger of an insert or an update gets the same answer, in an apply with or without `--allow-delete`.

The numbers are the counts that PostgreSQL keeps for the transaction, `pg_stat_xact_user_tables`: deletions, insertions, and updates, not rows that a table lost or gained.
They hold what a block of a trigger attempted and then rolled back, as a block with `EXCEPTION` does when a deletion in it fails, and they count a row that moves to another partition as a deletion and an insertion.
So the lines and the errors give them as counts of the database, and a line can count deletions that left every row in place.

For a table of the setting, a partitioned table with its partitions, or a materialized view that a trigger refreshes:

- In every apply, the apply does not stop on the deletions, updates, and insertions that the database counts beyond what the plan counted, from the beginning of the transaction to the check, the work of the constraint triggers deferred to the commit among them.
- It still stops when the counts fall below the plan: fewer deletions than the rows that the plan deletes from the table and its foreign keys delete, or fewer updates than the updates of the apply wrote rows there and `SET NULL` and `SET DEFAULT` change. The line of the table says that the setting allows more deletions and updates than the plan has, not fewer. A row that the plan counted and that is still there unchanged stops the apply too.
- The deletions beyond the plan that the database counts there count against `--max-delete`, in every apply, with the rows that the plan counted when the apply runs with `--allow-delete`. The plan cannot know them, so the apply checks the limit again after its last write, and stops before its commit when they pass it ([More deletions than the limit](#more-deletions-than-the-limit)). Since the count can exceed the rows that are gone, this check errs on the side of stopping. Updates do not count: the database counts updates, not the rows that they change, and one row can be updated more than once. With a table of the setting, `--max-delete` is valid without `--allow-delete`.
- After the commit, a line for each such table where the counts show something beyond the plan gives them, also in an apply without `--allow-delete`: the deletions beyond the plan, the insertions, and the updates. In a table where the plan, `SET NULL` and `SET DEFAULT` of the deletions, or the actions `ON UPDATE` update rows too, the line counts the updates only when they are more than the bound allows, and names that most and whose it is: `at most 5 of them by the plan` where the plan alone updates rows there, `by foreign keys` where the foreign keys alone do, and `by the plan and its foreign keys` where both do, as in `Unplanned changes in t.events, by the counts of the database: 7 updates, at most 5 of them by foreign keys.` A table without anything beyond the plan gets no line.
- A table in whose tree an update can move a row to another partition is held to the plan all the same, as when an update of the plan, an action `ON UPDATE`, or `SET NULL` or `SET DEFAULT` of the deletions sets a column of a partition key: PostgreSQL counts such a move as a deletion and an insertion, which the counts cannot tell from a row that a trigger deletes and another that it inserts. The error says so.
- The counts of a named table can go back, as a `TRUNCATE` sets them back, and those of a named materialized view as a `REFRESH MATERIALIZED VIEW` without `CONCURRENTLY` does. Where the deletions do not reach its tree, the apply goes on, and the line after the commit says that the transaction set the counts back, with what the database counted since: `Unplanned changes in app.tier_stats: the transaction set its counts back, as a TRUNCATE does, and the database counted 2 insertions since.` Its bounds hold all the same: the lower ones, and the upper ones where an update can move its rows. So a named table that the plan updates, and whose updates a `TRUNCATE` then takes, stops the apply with counts below the plan. In a tree that the deletions reach, the apply stops, named or not, since its bounds need the counts ([Rows that a trigger inserts where the deletions reach](#rows-that-a-trigger-inserts-where-the-deletions-reach)). An apply without deletions has no counts of a first deletion to compare with, so there a `TRUNCATE` shows only in what the database counted after it. The lock in `ACCESS EXCLUSIVE` mode that a `TRUNCATE` takes, which stops the apply on the other relations that the deletions can reach, does not on a named table or view, nor on a partition of a named table. So a change of the definition of a named table, such as `DROP COLUMN` or `ALTER COLUMN ... TYPE`, which no count shows, passes too, and the apply says nothing of it ([Known limits](#known-limits)). Nor may a trigger drop a named table or view, or a partition of a named table, rename it, move it to another schema, rename its schema, detach a partition from it, or attach a table to it, whether or not the transaction wrote it before: the apply stops ([The schema changed while the apply ran](#the-schema-changed-while-the-apply-ran)). A view needs a name only for a refresh with `CONCURRENTLY`, whose deletions and insertions the database counts.

What naming a table gives up: the apply can no longer tell a counted row that a trigger kept from the other work of the trigger.
The check finds a counted row by its identity, so a row that a trigger `BEFORE DELETE` updates and keeps, by returning `NULL`, no longer counts as there, and only the count of the deletions shows that it stayed.
In a named table, any other deletion that the database counts, a real one or one that a block of the trigger rolled back, makes up for it.
So, for a named table, the line `Through foreign keys, ...` and the plan can say more than happened there: a row that they show as deleted may still be there, changed.
What holds is that the counts of deletions and of updates are not below what the plan counted, and that a counted row that is still there unchanged stops the apply.
For a named table, the block of the plan and its lines say what the foreign keys alone would do ([kortopi plan](plan.md#what-the-deletions-also-do)).

What stays as strict as it is:

- Every table that the setting does not name is held to the bounds, with what [Known limits](#known-limits) says that they do not see. The last line of the error gives an example of the setting that names only the tables that naming lets through: not a table whose counts fall below the plan, one whose rows an update can move between partitions, one whose name holds a dot, which the setting cannot name, nor a declared table of mode `sync` with deletions beyond the plan, since such a deletion takes a declared row or a row that the apply leaves in place, and the line of the table says that naming it does not help. For insertions into a declared table or partition of mode `sync` where the deletions reach, the error advises the setting only for rows that do not stay.
- The checks of the schema after the deletions stop the apply on a foreign key, a trigger, a rule, or a partition that another session, or the transaction of the apply, changed while it ran ([The schema changed while the apply ran](#the-schema-changed-while-the-apply-ran)).
- The counts of the writes of the apply: a write must write the rows that its pick took, and pick no more rows than the plan shows ([The counts of the writes](#the-counts-of-the-writes)).
- The check before the commit compares every declared table, a declared table of the setting among them, so such a table must still end as declared ([The check before the commit](#the-check-before-the-commit)).
- Without `--allow-delete`, a table of mode `sync` whose rows to delete the apply leaves in place must lose no row and gain none but the rows to insert of the plan, also when the setting names it.

The setting needs nothing that an apply does not need already: a plan reads which of its tables the database has from `pg_class` and `pg_namespace`, which every role may read, and the counts are those that the check reads anyway.
It changes no exit status.

## Read the output

- The plan comes first, on standard output, as `kortopi plan` prints it. It is printed before the first write, also when the apply then fails. A failure before the plan exists, in a file, in the settings, in the connection, in a table, a table that waits for a schema change, a column that rows to insert would lack, or a declared row that the deletions would delete or change, prints nothing on standard output.
- The plan names the triggers, the rules, and the event triggers that the run can fire, as a plan does ([kortopi plan](plan.md#the-triggers-that-a-run-can-fire)). An update of an apply sets every compared column, so a trigger `UPDATE OF` a compared column is named, also where the value stays the same. Without `--allow-delete`, the triggers of the deletions that the apply leaves out are named with the rest.
- After a commit, a blank line and `Applied: <n> inserted, <n> updated, <n> deleted.` follow.
- When the deletions also deleted or changed rows through foreign keys, a line says how many, as the plan counted them and as the apply checked before the commit:

  ```text
  Applied: 0 inserted, 0 updated, 1 deleted.
  Through foreign keys, the deletion also changed 30 rows.
  ```

- A line follows for each table of `allow_unplanned_changes` where the counts of the database show something beyond the plan, sorted by schema and then by name, with the deletions beyond the plan, the insertions, and the updates that the database counted for the transaction, which are not rows that the table lost or gained ([Tables that may change beyond the plan](#tables-that-may-change-beyond-the-plan)). A table whose counts the transaction set back, as a `TRUNCATE` does, gets a line that says so, with what the database counted since:

  ```text
  Unplanned changes in app.tier_stats: the transaction set its counts back, as a TRUNCATE does, and the database counted 2 insertions since.
  Unplanned changes in shop.category_labels, by the counts of the database: 2 deletions.
  Unplanned changes in shop.totals, by the counts of the database: 1 update.
  ```

- A line for each sequence of the plan follows: where the apply moved it, from where it stood when the move came to where the read after the move found it, or why it left it, without the advice, which a note on standard error gives ([Sequences](#sequences)):

  ```text
  Applied: 2 inserted, 0 updated, 0 deleted.
  Sequence billing.fees_id_seq of billing.fees (id): next value 3 -> 4.
  Sequence billing.tax_rates_id_seq of billing.tax_rates (id): next value 5, not moved: its next value lies beyond the values of the column already.
  ```

- `Applied:` counts the rows that the statements of kortopi wrote, as PostgreSQL reported them. When writes found fewer rows than the plan shows, because the other writes of the apply, such as the cascade of a foreign key `ON UPDATE CASCADE` or a trigger, had written them already, one line after the lines of `allow_unplanned_changes` names every such write, and the checks before the commit confirmed the rest ([The counts of the writes](#the-counts-of-the-writes)):

  ```text
  Applied: 1 inserted, 1 updated, 1 deleted.
  Fewer than planned: 1 row to insert into m.plan_features was there already, 1 row to delete from a.aa_label was gone already, and 1 row to update of shop.prices held its declared values already, after the other writes of the apply.
  ```

- When deletions were left out, `Not deleted: <n> rows of <n> tables. Run apply with --allow-delete to delete them.` follows. When those deletions would also delete or change rows through foreign keys, the line says so before the flag: `Through foreign keys, their deletion would also delete 2 rows and change 1 row.`
- When the only differences are deletions, the apply writes and commits nothing, and the `Not deleted` line stands alone and says so. The plan can still count stored rows that the declaration lacks, which are no change to write:

  ```text
  Not deleted: 1 row of 1 table. The plan holds nothing else to write, so nothing was written. Run apply with --allow-delete to delete it.
  ```

- When nothing differs, the apply prints the lines of an empty plan and nothing else: `No changes. The database matches the declaration.`, or, when a table has mode `insert`, holds stored rows that the declaration lacks, or could not have them counted, `No changes. There is nothing to apply.` and the lines that name such tables ([kortopi plan](plan.md#read-the-output)).
- The plan of an apply counts the stored rows that tables of mode `upsert` and `insert` hold and the declaration lacks, as a plan does, and its lines say only that the mode of the table deletes none of them. The writes of the apply can still delete or change such a row: the cascade of a foreign key from a table whose rows the apply deletes, which the plan shows under that table ([What the deletions also do](plan.md#what-the-deletions-also-do)), the action `ON UPDATE` of a foreign key whose referenced key the apply updates, or a trigger ([kortopi plan](plan.md#stored-rows-that-the-declaration-lacks)). A count that PostgreSQL ends with an error leaves that table without a count, and the apply goes on.
- After a failure, the errors go to standard error, and the last line is `kortopi: nothing was changed`. The errors stand right before that line, so an alert that shows the last line alone shows none of them ([Run kortopi from scripts](automation.md#the-cause-of-a-failure)). When the apply had moved sequences before its commit failed, the line goes on with `but the sequences that the apply had moved before its commit, ...`, and names them, with a sequence whose move an interrupt stopped as one that may have moved forward. When the connection had closed with the transaction open, a line before it says that the session may still run on the server ([A session that may still run on the server](#a-session-that-may-still-run-on-the-server)).
- When standard output cannot be written, as on a device that is full, or into a pipe whose reader has gone, as in `kortopi apply | head -n 1` once `head` has exited, the error of the write goes to standard error. The words after `write /dev/stdout:` are those of the system: `broken pipe` on Linux and macOS, and others on Windows. When the plan could not be written, the apply changes nothing, and ends with status 1:

  ```text
  kortopi: write the plan: write /dev/stdout: broken pipe
  kortopi: nothing was changed
  ```

  When the result could not be written after the commit, the changes are made, and the apply ends with status 0:

  ```text
  kortopi: the apply committed its changes, but its result could not be written: write /dev/stdout: broken pipe
  ```

  When the only differences are deletions that the apply left out, it commits nothing, and its result is the `Not deleted` line alone. When that line could not be written, the apply ends with status 1, as when its plan could not be written:

  ```text
  kortopi: write the result of the apply: write /dev/stdout: broken pipe
  kortopi: nothing was changed
  ```

  The plan is one write, and the result another: a write that the pipe takes whole before its reader exits succeeds, and a write that comes after the reader has exited, or that the pipe has not taken whole by then, fails.
- When the answer of the commit does not arrive, the apply cannot know whether the changes were made, and does not say that nothing was changed. So it is when the connection breaks, a timeout passes, the server ends the session, or a second interrupt gives up the wait, and when an error message answers the commit and the server does not confirm what became of it (below):

  ```text
  kortopi: commit the apply: the commit got no answer from the database, so it is not known whether the changes were made: run kortopi plan to see the state of the database once the session of the apply has ended its commit on the server, as a plan does not see the changes before: the session is pid 412 in pg_stat_activity, and SELECT pg_xact_status('1157') on that server tells what became of its transaction: committed, aborted, or in progress, unless the server has restarted or failed over since: the pid and the ID can then name another session and another transaction, and only a plan tells (cause: ...)
  ```

  The message names the session of the apply by its process ID, and its transaction by its ID, which the session reads right before its commit. When the session could not read the ID, as when its role may not call `pg_current_xact_id_if_assigned()`, the message names the session alone.
  The names hold only on the run of the server that ran the transaction. A restart after a crash, or a failover, can give the ID to another transaction, and the process ID to another process. The query of the message then answers for them: it can say `committed` while a plan still shows the change, or fail with `transaction ID ... is in the future` until another transaction takes the ID. So after a restart or a failover, only a plan tells, as the message says.
  Behind a connection pooler in transaction mode, the process ID names the session of the apply only while its `query` in `pg_stat_activity` is the `COMMIT` of the apply: once the commit has ended, the pooler can give that server connection to another client.
  Run `kortopi plan` against the database to see which state it is in, and apply again if needed: an apply of a declaration that is already applied changes nothing.
  A plan tells only once the session of the apply has ended its commit on the server: until then, a plan does not see the changes, and another apply waits for that session.
  Find it in `pg_stat_activity` by the pid of the message, or where `application_name` is `kortopi`, unless `PGAPPNAME` names another, and `query` ends with `COMMIT`: its `state` is `active` while the server runs the commit, and its `wait_event` is `SyncRep` while the commit waits for a synchronous standby.
  The query of the message, on the same server, answers `in progress` while the session runs the commit, and then `committed` or `aborted`.
  Ending the session with `pg_terminate_backend` during the wait for a standby does not undo the commit: the transaction stays committed on that server, although the standby may not have it.
  When the apply had moved sequences before the commit, a line after the error names them, since they stay moved whether or not the commit was made:

  ```text
  kortopi: whether or not the commit was made, the sequences that the apply had moved before it stay moved, which only skips values: billing.fees_id_seq to next value 4
  ```

  Each sequence that the apply left behind then gets a note that gives its move, for the case that the commit was made: `note: if the commit was made, sequence ...`.

- An error message that answers the commit does not say by itself that PostgreSQL sent it: a connection pooler between kortopi and the server can send one, as when its own limit on the time of a query passes, while the server goes on with the commit. So after an error message that is neither `FATAL` nor `PANIC`, the apply asks the server, on the same connection, what became of its transaction, and believes the answer only from the run of the server that ran the transaction, not from another server, the same one after a restart, or a standby. While the server says that the transaction is in progress, the apply asks again, for up to 2 seconds.
  An error message of PostgreSQL with the SQLSTATE `25P02`, which says that the transaction had failed before the commit, is a rollback, and the apply does not ask: the error says that PostgreSQL rolled the transaction back, and the last line is `kortopi: nothing was changed`. The same SQLSTATE from something between kortopi and the server tells nothing of the transaction, and the apply asks.
  - The server says that the transaction aborted: PostgreSQL refused the commit, as a deferred foreign key or a serialization failure makes it do, or the pooler ended it. The error is that of the commit, and the last line is `kortopi: nothing was changed`. An error message that did not come from PostgreSQL says so, and names the limits of a pooler to look at ([kortopi plan](plan.md#a-wait-for-the-database-and-an-error-that-did-not-come-from-postgresql)).
  - The server says that the transaction committed: the commit was made. The apply prints what it wrote and exits with 0, and a note says what answered the commit:

    ```text
    note: the commit was made, although its answer was an error that did not come from the commit of PostgreSQL, such as one of a connection pooler between kortopi and the server: ERROR: query timeout (SQLSTATE 08P01): the server confirms that the transaction committed
    ```

  - Anything else gives the message of a commit without an answer, above, whose cause says what the question found: a transaction still in progress after 2 seconds, as a commit that waits for a synchronous standby, a server that no longer knows the transaction, another run of the server, a standby, a server that did not answer within 2 seconds, a second interrupt, or a question that failed:

    ```text
    (cause: ERROR: query timeout (SQLSTATE 08P01), which did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler, and then the server said that the transaction was still in progress)
    (cause: ERROR: query timeout (SQLSTATE 08P01), which did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler, and then the server did not answer the question of what became of the transaction within 2s)
    ```

    An error message that names no source in PostgreSQL, as one that a pooler makes up, gets the words after its SQLSTATE in the cause ([kortopi plan](plan.md#a-wait-for-the-database-and-an-error-that-did-not-come-from-postgresql)).

  - A pooler whose `ReadyForQuery` after its error message does not say that no transaction is open, which PostgreSQL never sends after `COMMIT`, makes the driver close the connection. The apply cannot ask then, and the cause says `and then the connection had closed, so the session could not ask the server what became of the transaction`.
  - A pooler whose error message has the severity `FATAL`, as one sent at its limit on the time of a query, says that the session ended, as a `FATAL` of PostgreSQL does, and the apply does not ask: the cause is that message, with the words after its SQLSTATE, and nothing after them. A message that lacks the field of the severity that PostgreSQL never translates has its severity read in the other field ([kortopi plan](plan.md#a-wait-for-the-database-and-an-error-that-did-not-come-from-postgresql)).
  - A pooler that closes the connection after its error message, before the end of the answer, leaves no connection to ask on either. The driver of kortopi loses such a message of severity `ERROR`, and kortopi keeps it ([kortopi plan](plan.md#a-wait-for-the-database-and-an-error-that-did-not-come-from-postgresql)): the cause names it, and ends with the same words. A connection that closes with no error message gives the cause `the connection to the server was lost before the answer came, and no error message said why: ...`, except after the warning that the wait of the commit for a synchronous standby ended, below, which says why the connection closed.

  The session reads what it asks with right before its commit, in a savepoint: the ID of its transaction, its process ID, and what tells a run of the server from another. This read is a step before the commit, which an interrupt stops with `kortopi: interrupted: the apply was stopped` and `kortopi: nothing was changed`. A read that the server refuses, as for a role that may not call one of its functions, is read again in a savepoint of its own, for the ID of the transaction and the process ID alone. Without what tells the run of the server, the apply does not ask: an error message of the commit gives the message of a commit without an answer, which names the session and the transaction it could read. A read that fails otherwise, as on a connection that breaks, also after an error message that refuses the read, stops the apply before its commit, with `kortopi: commit the apply: read the ID of the transaction before the commit: ...` and `kortopi: nothing was changed`.

- When kortopi crashes on a bug of its own, the error starts with `kortopi: internal error:`, and the stack of the crash follows it, for the report of the bug. The last lines still say the outcome: before the commit, `kortopi: nothing was changed`, with the sequences that the apply had moved or may have moved; once the commit has started, the message of a commit without an answer, with the session and the transaction when the apply had read them, and the cause `kortopi stopped on an internal error after the commit had started`, and the lines on the sequences as above: the line of the sequences that stay moved when the apply had moved some, and a note for each sequence that the apply left behind. After the report, the apply neither commits nor moves a sequence. A crash that kortopi cannot report prints the report of the runtime of Go alone ([Run kortopi from scripts](automation.md#a-crash-of-kortopi)).

- After a commit, each sequence that the apply left behind the values of its column, or whose position it does not know, gets a note on standard error, after the lines on standard output: `note: sequence ...` with where it stands, why, and what to do ([Sequences](#sequences)).
- Each warning that the server sends during the run, as a trigger can with `RAISE WARNING`, gets a note on standard error as it comes: `note: the server warned: ...`, with its detail and its hint.
  A run shows the text of a warning once, and the first 10 different warnings. When its session closes, before the apply prints what it wrote, a note then says how many more the server sent: `note: the server sent 16 more warnings, which kortopi did not show: 10 that repeated a warning above, and 6 after the first 10 different ones`.
  A warning of the commit waits until the outcome of the commit is known. The warnings of the commit have a bound of their own, the first 10 different ones, and the warning of the wait for a synchronous standby is always shown. When the commit was made, each is a note that says so, also with a text that came before the commit; when it was not, it is shown as the other warnings are. It comes after the line of an interrupt that came during the commit.

  A warning that names no place in the source of PostgreSQL, as one of a connection pooler, did not come from the server, and its note says so, also during a commit that was made:

  ```text
  note: something between kortopi and the server, such as a connection pooler, warned: ...
  note: the commit was made, and something between kortopi and the server, such as a connection pooler, warned during it: ...
  ```

- When the wait of the commit for a synchronous standby ends before the standby confirms the commit, the server has made the commit, and warns. kortopi tells this warning by the function of PostgreSQL that sends it, which the server names in any language, and always shows it.
  When another session cancels the wait, as `pg_cancel_backend` does, the server answers the commit, and the apply exits with 0, but the standby may not have the changes, and the note says what to check:

  ```text
  note: the commit was made, and the server warned during it: canceling wait for synchronous replication due to user request (detail: The transaction has already committed locally, but might not have been replicated to the standby.): the changes may not be on a synchronous standby yet: check the standbys that synchronous_standby_names names, as pg_stat_replication shows them, before you rely on the changes there
  ```

  When another session ends the session during the wait, as `pg_terminate_backend` does, or the server shuts down fast, the connection closes after the warning with no answer to the commit.
  The error is that of a commit whose outcome is not known, and adds what the warning says and what a plan does not show. The apply exits with 1, and the sequences that it had moved before the commit stay moved, as after any such commit:

  ```text
  note: the server warned: canceling the wait for synchronous replication and terminating connection due to administrator command (detail: The transaction has already committed locally, but might not have been replicated to the standby.)
  kortopi: commit the apply: the commit got no answer from the database, so it is not known whether the changes were made, although the server warned during the commit that the transaction had committed on it, as it does when its wait for a synchronous standby ends early: run kortopi plan to see whether the changes are on that server once the session of the apply has ended its commit there, as a plan does not see the changes before: the session is pid 412 in pg_stat_activity, and SELECT pg_xact_status('1157') on that server tells what became of its transaction: committed, aborted, or in progress, unless the server has restarted or failed over since: the pid and the ID can then name another session and another transaction, and only a plan tells; and check the standbys that synchronous_standby_names names, as pg_stat_replication on that server shows them, since a plan does not show what a standby holds (cause: conn closed)
  kortopi: whether or not the commit was made, the sequences that the apply had moved before it stay moved, which only skips values: billing.fees_id_seq to next value 4
  ```

  When an error message answers the commit after the warning, the apply asks the server as above: a commit that the server confirms was made, with the note of the warning and the note of the error, and otherwise the error is this one.

### A session that may still run on the server

A connection can close while the transaction of the apply is open, before PostgreSQL has said that the session ended.
A connection pooler does so at its limit on the time of a query: it sends its error message, closes the connection of kortopi, and closes its server connection without a cancel request.
The session of the apply then goes on on the server, with its statement and its locks, the lock that keeps two applies apart among them, until its statement ends and the server notices that the connection has closed.
kortopi cannot see the session any more, and a line after the error says that it may still run, and how to end it:

```text
kortopi: update table m.status: query timeout: the error did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler: read it as an error of that thing, such as one of its limits on the time of a query or on the wait for a server connection of a pool
kortopi: the connection closed before PostgreSQL said that the session of the apply ended: its statement may still run on the server, and hold its locks, until it ends and the server notices that the connection has closed, although its transaction can no longer commit: find the session in pg_stat_activity, where application_name is "kortopi" and pid is 386, and end it with SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid = 386 AND xact_start = '2026-12-05 14:05:10.604455+00': the condition on xact_start, when the transaction of the session began, keeps the statement from ending a later transaction of the process, and a statement that returns no row ended nothing
kortopi: nothing was changed
```

Nothing was changed all the same: kortopi sends no commit on a connection that has closed, and the server rolls the transaction back when the session ends, however it ends.
The statement of the line has the conditions of the one of an interrupt that the server did not confirm ([Interrupt an apply](#interrupt-an-apply)), and a statement that returns no row means the same.
It ends the session with `pg_terminate_backend` alone: the client of the session has gone, and `pg_cancel_backend` would end the statement alone, and do nothing to a session that is idle in its transaction, although it returns `true` then too.
Until the session ends, another apply waits for it, and stops at its lock timeout.
Behind a pooler whose limit on the time of a query is shorter than that wait, a second apply without `--lock-timeout` is ended by the pooler too as it waits, and leaves a session of its own queued for the lock on the server, which a line of its own names; with a `--lock-timeout` shorter than the limit, it stops at its lock timeout instead, with its advice.
`client_connection_check_interval` makes the server end such a session sooner ([Run kortopi from scripts](automation.md#a-run-that-breaks-off)).

- The line comes when the connection closed with the transaction open after an error message that did not come from PostgreSQL, or with no error message, as at a reset or a cut network that the probes of kortopi notice, on a failed write, at a bound of kortopi on a statement that the server did not answer, when the rollback of a failed run gets no answer, and before the commit, which kortopi then does not send, and whose error says so.
- The transaction with which an apply waits for another holds the lock that keeps two applies apart from the moment that it gets it until its commit.
  When the connection closes as that commit gets no answer, the session may stay idle in that transaction, with the lock, until the server notices that the connection has closed, and the next apply waits for it.
  The line then says so, in place of what the statement may still do, and does not say that the transaction can no longer commit: its commit was sent, and whether it ran or not, nothing of the declaration is in that transaction.

  ```text
  the commit of its transaction that waited for another apply, which had taken the lock of kortopi, got no answer: the session may still hold that lock on the server until the server notices that the connection has closed, and if the commit ran, the session holds nothing, and the statement returns no row
  ```

- It does not come when PostgreSQL said that the session ended: after its error message of severity `FATAL` or `PANIC`, or the warning that a server process sends as it exits at once, in a crash of another server process or an immediate shutdown. Nor does it come after an error of kortopi's own side, as a write of `kortopi export` to a disk that is full, when no transaction was open, as before the answer to the start of the transaction, after an interrupt, whose own line says the same, nor once the commit of the apply has started, whose outcome is not known ([Read the output](#read-the-output)).
- It says "may": the session may have ended already, as behind a pooler that sends a cancel request as it closes the server connection, and the statement then returns no row.
- It comes before `kortopi: nothing was changed`, which stays the last line.
- The second connection of the check after the deletions gets a line of its own, which says that its query may hold or wait for a lock on a system catalog. It comes when that connection closed before or during the read of the check, also after an error message of the read that did not come from PostgreSQL, or a deadline of kortopi: after the error of the check while the connection of the apply is open, and after the line of the session of the apply when both closed. Once the read has had the answer of the server with that connection open, without an error, or with an error message of PostgreSQL or an error of kortopi's own side, the session runs nothing, and its close gives no line; without an error, the apply goes on. The server ends that session as the close of the connection reaches it, and under a network that was cut, the session stays, idle with its locks on the system catalogs, until the server notices, as before.
- kortopi reads the process ID with the first statements of the transaction, as with the one that takes the lock that keeps two applies apart. When the connection closed after the start of the transaction and before that read, the line says that kortopi does not know the process ID, and how to find the session by its `application_name`, as the line of an interrupt does then, without saying that the apply may never have reached the server: its transaction began there.
- A plan and an export give the same line, for the session of the plan or of the export. An export that failed as it wrote or moved its files prints it before the line that says which files were written, which stays its last line. A plan, which has no such line, ends with it, and so does an export that failed before it began to write, as while it found and checked its tables ([kortopi export](export.md#output-and-errors)).

## Interrupt an apply

Ctrl-C, or SIGTERM, as a job runner sends it when it cancels a job, stops an apply before its commit.
kortopi asks the server to cancel the statement that runs, with the cancel request of the protocol, as `psql` does, rolls the transaction back, and closes the connection.
The server ends the statement within milliseconds, and with the transaction go its locks, the lock that keeps two applies apart among them:

```text
kortopi: interrupted: the apply was stopped
kortopi: nothing was changed
```

kortopi waits up to 5 seconds after the interrupt for the server to confirm this.
When the server does not, because it is out of reach or the statement does not stop, kortopi says what may still run and how to end it, and exits with status 1:

```text
kortopi: interrupted: the apply was stopped
kortopi: the server did not confirm within 5s that the session of the apply ended: its statement may still run on the server and hold its locks until the server notices that kortopi has gone, although its transaction can no longer commit: find the session in pg_stat_activity, where application_name is "kortopi" and pid is 386, and end it with SELECT pg_cancel_backend(pid) FROM pg_stat_activity WHERE pid = 386 AND xact_start = '2026-12-05 23:05:10.604455+00', or, if it does not end, with the same statement with pg_terminate_backend in place of pg_cancel_backend: the condition on xact_start, when the transaction of the session began, keeps the statement from ending a later transaction of the process, and a statement that returns no row ended nothing
kortopi: nothing was changed
```

Nothing was changed all the same: the transaction never committed, and the server rolls it back when the session ends.
The line gives a statement that finds the session and ends it at once.
Its condition names the pid, and the time at which the transaction of the session began, `xact_start` in `pg_stat_activity`, which kortopi reads with the pid. kortopi writes the time in UTC, with its offset, so the condition holds whatever `TimeZone` and `DateStyle` your session has ([ADR-0071](../adr/ADR-0071-say-that-the-connection-was-lost-with-the-error-message-before-and-give-the-start-of-the-transaction-with-the-pid.md)).
After the transaction, the pid can name another session, or, behind a connection pooler in transaction mode, the server connection that the apply had, in a transaction of another client, which began later and keeps the `application_name` of the apply: the condition keeps the statement from ending either.
`pg_cancel_backend` ends the statement that runs, and leaves a session that is `idle in transaction` with its locks; `pg_terminate_backend` ends the session.
A row with `t` from `pg_cancel_backend` says only that the signal went out: for a session that is `idle in transaction`, it ended nothing, and the session keeps its locks until `pg_terminate_backend` ends it.

A statement that returns no row ended nothing. No row means one of these:

- The session holds no lock of the transaction of the apply: it has ended, it serves another transaction, or an error or a cancel ended its statement outside a savepoint, which leaves it `idle in transaction (aborted)` with no `xact_start` and no lock. Inside a savepoint, such a session keeps both, and the statement ends it.
- The role that asks cannot see `xact_start` of the session. A role sees `xact_start` and `state` of a session of another role only with the privileges of `pg_read_all_stats`, or of that role: ask as such a role, which also needs the privileges of `pg_signal_backend`, or of that role, to end the session.
- `track_activities` is off for the session. `pg_stat_activity` then shows its `state` as `disabled`, and no `xact_start`, while the session holds its locks, and only the pid names it.

A second interrupt ends the wait at once, and the line then starts with `kortopi: a second interrupt gave up the wait for the server to end the session of the apply`.

kortopi reads the process ID of its session once its transaction has begun.
Before the server has answered the start of the transaction, as while an apply waits in a connection pooler for a server connection, the line says that the apply may never have reached the server, and that a session with its `application_name` may be of another run, such as another apply of the same deployment that has a server connection of the pool:

```text
kortopi: the server did not confirm within 5s that the session of the apply ended: kortopi does not know the process ID of the session, and the apply may never have reached the server, as when it waits in a connection pooler for a server connection: if it did, its statement may still run on the server and hold its locks until the server notices that kortopi has gone, although its transaction can no longer commit: a session in pg_stat_activity where application_name is "kortopi" may also be of another run: end one only when no other run with that application_name is in progress, and its state is active, idle in transaction, or idle in transaction (aborted), with pg_cancel_backend(pid), or with pg_terminate_backend(pid) if it does not end: one idle in transaction (aborted) that shows no xact_start holds no lock, and while another run with that application_name is in progress, pg_stat_activity cannot tell the session of that run from the one of the apply
```

Once the server has answered the start of the transaction, and before kortopi has read the process ID, the line does not say that the apply may never have reached the server, as the transaction began there. It starts so, and goes on as above:

```text
kortopi: the server did not confirm within 5s that the session of the apply ended: kortopi does not know the process ID of the session: its statement may still run on the server
```

While another run with the same `application_name` is in progress, nothing in `pg_stat_activity` tells its session from the one of the apply: its `state`, its `query`, and when it began can all be those of the apply. End a session found by the name only when no other run with that name is in progress, and only while its `state` is `active`, `idle in transaction`, or `idle in transaction (aborted)`: an `idle` server connection of the pool can keep the `application_name` of its last client. Such a server connection can also serve, in a transaction, a client that sets no `application_name` of its own, with the name still on it: look at its `query` too before you end it. A `PGAPPNAME` of its own for each run, such as one that holds the ID of the job, tells the sessions of two runs apart wherever the name reaches the server. A session `idle in transaction (aborted)` that shows no `xact_start` to a role that can see the column holds no lock: an error or a cancel ended its statement outside a savepoint.

An interrupt that comes while the second connection of the check after the deletions reads the catalogs ([The guards on deletions](#the-guards-on-deletions)) asks the server to cancel that read, and ends the session of the apply first, which holds the locks and the deleted rows.
The second session ends after it, once its read has ended, each with a wait of its own of up to 5 seconds, so kortopi exits within 10 seconds when the server answers neither.
The session of the apply is named first when the server did not confirm its end, and the second session in a line of its own after it, also when the interrupt comes as the second session closes after its read:

```text
kortopi: interrupted: the apply was stopped
kortopi: the server did not confirm within 5s that the read-only session of the check after the deletions ended: its query may still run on the server, and hold or wait for a lock on a system catalog, until the server notices that kortopi has gone: find the session in pg_stat_activity, where application_name is "kortopi" and pid is 391, and end it with SELECT pg_cancel_backend(pid) FROM pg_stat_activity WHERE pid = 391 AND xact_start = '2026-12-05 23:05:11.018734+00', or, if it does not end, with the same statement with pg_terminate_backend in place of pg_cancel_backend: the condition on xact_start, when the transaction of the session began, keeps the statement from ending a later transaction of the process, and a statement that returns no row ended nothing
kortopi: nothing was changed
```

An interrupt while the second connection connects, or begins its transaction, ends that connection first, with a wait of its own when the server started a session for it, and the session of the apply after it; the lines still name the session of the apply first, and the line of the second connection, which has no process ID yet, is the line above for the check after the deletions.

It does not keep the cancel request from going out: kortopi waits up to 1 second for the driver to send it before it exits.
The same holds while an apply waits for another apply.

The read right before the commit, of the session and the transaction of the apply ([Read the output](#read-the-output)), is still a step before the commit, which an interrupt stops in the same way.
Once the commit has started, an interrupt does not stop it, so that its outcome is known, and kortopi says so at once:

```text
kortopi: the commit has started, so the interrupt does not stop it: waiting for the answer of the database, so that the outcome is known: interrupt again to give up the wait
```

When the answer comes, the apply ends as it would have without the interrupt: with what it wrote, or, when the database rejected the commit, as a deferred constraint or a lock timeout in a deferred trigger can make it, with the error of the commit and `kortopi: nothing was changed`.
After a deferred foreign key that rejected the commit, the interrupt ends the read of the referenced table that follows ([A row that refers to a row that does not exist](#a-row-that-refers-to-a-row-that-does-not-exist)), and the advice names a change of that table as a cause that kortopi could not rule out.
An interrupt that comes during that read, once the answer has come, gets no line of its own.
When the answer is an error message, the wait for the answer goes on while the apply asks the server what became of the commit ([Read the output](#read-the-output)), and an interrupt during that question does not stop it either.
A second interrupt gives up the wait for the answer, and that question with it, and kortopi exits with status 1 and the message of a commit without an answer:

```text
kortopi: commit the apply: the commit got no answer from the database, so it is not known whether the changes were made: run kortopi plan to see the state of the database once the session of the apply has ended its commit on the server, as a plan does not see the changes before: the session is pid 412 in pg_stat_activity, and SELECT pg_xact_status('1157') on that server tells what became of its transaction: committed, aborted, or in progress, unless the server has restarted or failed over since: the pid and the ID can then name another session and another transaction, and only a plan tells (cause: a second interrupt gave up the wait for the answer)
```

When the second interrupt comes during the question, the cause says so, after the error message of the commit:

```text
(cause: ERROR: query timeout (SQLSTATE 08P01), which did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler, and then, as the session asked the server what became of the transaction, a second interrupt gave up the wait for the answer)
```

kortopi does not cancel a commit, so the server finishes it, or rolls it back when a deferred constraint fails: run `kortopi plan` to see which, once the session of the apply has ended its commit ([Read the output](#read-the-output)).
After the second interrupt, kortopi no longer catches the signals, and a third one ends it at once.

A connection that no longer reaches the server ends every wait of kortopi, the wait for the answer of the commit among them: kortopi probes an idle connection after 10 seconds, every 5 seconds, and gives up after 4 probes without an answer, so after about 30 seconds of silence ([Connection settings](plan.md#connection-settings)).
The error then says that the connection to the server was lost before the answer came; for the commit, that is the cause of an outcome that is not known.
The probes go only on a connection with no data that waits for the server to acknowledge it: when the cut comes just after kortopi sent a statement or `COMMIT`, before the server acknowledged it, the wait is left to the retransmissions of TCP, which can take many minutes. The second interrupt ends that wait too.
The host of the server answers the probes, so a server or a connection pooler whose process hangs while its host runs keeps the connection answering.
A commit that is slow on a connection that answers, as when it waits for a synchronous standby, or on such a process, has no limit: the second interrupt is the way out.

kortopi sends no commit on a connection that has closed: the read right before the commit stops the apply on such a connection, with the error of a lost connection. Only a step before it that missed the close could take an apply to the commit then; the commit is not sent, and nothing was changed.

## Exit status

| Status | Meaning |
|---|---|
| 0 | The apply committed its changes, or there was nothing to change. Deletions that it left out without `--allow-delete` do not change the status. |
| 1 | The apply failed, and nothing was changed, unless the error says that the outcome of the commit is not known. A standard output that could not be written fails an apply that has not committed ([Read the output](#read-the-output)). |

kortopi itself never ends an apply with 2: only a crash that it cannot report does: on Windows, before kortopi starts, and on a system that refuses what kortopi sets up for such a crash. Such a crash ends it with 134 on Linux and macOS otherwise ([Run kortopi from scripts](automation.md#a-crash-of-kortopi)). An apply that committed checked before its commit that the declared tables are as declared, but for the deletions that it left out ([The check before the commit](#the-check-before-the-commit)). To check that nothing is left, those deletions included, and, after an apply without deletions, to see what a constraint trigger deferred to the commit changed, run `kortopi plan --exit-code` after it ([kortopi plan](plan.md#exit-status-and-drift)).

## Two applies at once

Two applies on one database run one after the other: the second one prints the line that it waits, and starts once the first one has ended.
It then compares the declaration with the rows that the first one wrote.

The lock belongs to the transaction, not to the connection, so it also works through a connection pooler in transaction mode, and it ends with the transaction.
Behind such a pooler, an apply that finds every server connection of the pool in use waits for one before it reaches the lock, and prints the line of a wait for the database after 5 seconds instead ([kortopi plan](plan.md#a-wait-for-the-database-and-an-error-that-did-not-come-from-postgresql)).
An interrupted apply ends its transaction before it exits ([Interrupt an apply](#interrupt-an-apply)).
When kortopi is killed, or its connection is cut, the transaction ends once the server notices that kortopi is gone, which can take long: a statement that runs, such as a wait for a row, runs to its end first unless the server checks the connection while it runs, and a session behind a cut network then waits for its client until a setting of the server ends it ([Run kortopi from scripts](automation.md#a-run-that-breaks-off)).
It is a lock of the server, not an object in the database.

When the wait for another apply reaches the limit of `--lock-timeout`, or of `lock_timeout` of the session, the apply stops.
Behind a connection pooler, the other apply may have waited all that time for a server connection of the pool that the waiting apply held, as the second connection of an apply that deletes does ([What an apply needs](#what-an-apply-needs)), and the error says so:

```text
kortopi: wait for another apply on database "app": ERROR: canceling statement due to lock timeout (SQLSTATE 55P03): the other apply held the lock of kortopi longer than --lock-timeout 10s allows, and behind a connection pooler, the other apply may have waited all that time for a server connection of the pool that this apply held: run the apply again once the other apply has ended, or, when no other apply runs, find the session that holds the lock in pg_stat_activity, as an apply that was stopped may leave it, and end it with pg_terminate_backend; ending a session in its commit does not undo a commit that the server has made, as for a session that waits for a synchronous standby: the commit stays on that server, and a synchronous standby may lack it, so run kortopi plan after you end the session, before you apply again
kortopi: nothing was changed
```

When `statement_timeout` of the session, or another session, cancels the wait instead, the error says so, and names no flag:

```text
the wait for the lock of kortopi, which the other apply held, was cancelled, by statement_timeout of the session or by another session, and behind a connection pooler, the other apply may have waited all that time for a server connection of the pool that this apply held
```

## In a deployment

Apply the schema first, with the tool that changes your schema, and the rows second.

- A table or a column that the declaration names and the database lacks is an error of an apply, so an apply never runs ahead of its schema change.
- Start the apply once the schema change has committed, not while it runs. A change that rewrites or replaces a declared table, or a table that the deletions reach, after the apply began, stops the apply before it writes anything, with an error that says so. A drop or a replacement of the match key of a table with rows to insert stops the apply before the insert of that table ([A match key that another session dropped or replaced](#a-match-key-that-another-session-dropped-or-replaced)). A rewrite of a table that a foreign key of a declared table references makes the key refuse the writes that reference its rows, and the error then names the rewrite too. In each case, the apply changes nothing ([A schema change during a run](plan.md#a-schema-change-during-a-run)).
- A change that needs both, such as a new `NOT NULL` column with a value for every row, takes two deployments, as the [README](../../README.md#use-it-with-a-schema-tool) describes: first add the column as nullable and let kortopi fill it, then make it `NOT NULL`.
- Run `kortopi plan` in the pull request, and `kortopi apply` after the merge, against the same declaration.
- Pass `--allow-delete` only to the runs that should delete, and keep `--max-delete` as low as your deletions allow.
- Start an apply that deletes once the schema change has committed. A foreign key, a trigger, a rule, or a partition that another session adds or changes, on a table that the deletions reach, while the apply runs stops the apply before its commit ([The schema changed while the apply ran](#the-schema-changed-while-the-apply-ran)).
- Give the apply a lock timeout with `--lock-timeout`, such as `--lock-timeout 10s`, so that it does not wait without limit for a lock that another session holds ([Wait for a lock](plan.md#wait-for-a-lock)). kortopi sets it in each of its transactions, so it holds behind a connection pooler in transaction mode too, where `PGOPTIONS` does not reach the server.
- A failed apply changes nothing. Fix the declaration or the database, and run it again.

### One apply for each schema

With one owner role for each schema and no role that may write every schema, run one apply for each schema, as the owner of that schema, with `--schema` ([kortopi plan](plan.md#one-role-for-each-schema)):

```sh
PGUSER=facility_owner PGPASSWORD="$FACILITY_OWNER_PASSWORD" kortopi apply --dir data --schema facility
PGUSER=notification_owner PGPASSWORD="$NOTIFICATION_OWNER_PASSWORD" kortopi apply --dir data --schema notification
```

- Each apply is a transaction of its own: when the second fails, the first stays committed. Run them again after a fix; an apply of rows that are applied already changes nothing.
- When a table of one schema references a table of another, apply the referenced schema first. A row that breaks a foreign key to a table outside the run fails with the error of PostgreSQL ([Foreign keys and cycles](#foreign-keys-and-cycles)).
- Two schemas whose tables reference each other in both directions have no such order. When `inv.room_types` references `bill.tax_rates`, and `bill.rate_plans` references `inv.room_types`, a declaration that adds a tax rate, a room type that uses it, and a rate plan that uses the room type fails in the run of either schema first, on the foreign key to the rows that the other run would insert:

  ```text
  kortopi: insert into table inv.room_types: insert or update on table "room_types" violates foreign key constraint "room_types_tax_rate_name_fkey" (detail: Key (tax_rate_name)=(standard) is not present in table "tax_rates".) (constraint: room_types_tax_rate_name_fkey): a row refers to a row that does not exist: declare the referenced row too, or correct the reference
  kortopi: nothing was changed
  ```

  Apply such a change in one run without `--schema`, as a role that may write both schemas, or in two deployments: the first adds the tax rate, and the second the room type and the rate plan, with the run of `inv` before the run of `bill`.
- Deletions run in the reverse order: delete the referencing rows in the run of their schema before the run that deletes the rows that they reference.

## What an apply guarantees

At its commit, an apply guarantees three things (ADR-0080):

1. Every declared table of the run holds the rows of the declaration, as the check before the commit reads them, but for the deletions that the apply left out ([The check before the commit](#the-check-before-the-commit)).
2. In every table, declared or not, the database counted for the transaction no deletion and no update beyond what the output announced: the writes of the plan, and what the foreign keys do with them, within the bounds of the counts ([The counts of the transaction](#the-counts-of-the-transaction)). The tables that `allow_unplanned_changes` names are the exception: they may change beyond the plan, and the output gives their counts after the commit ([Tables that may change beyond the plan](#tables-that-may-change-beyond-the-plan)).
3. An apply that fails changes no row. The sequences that it moved stay moved ([Sequences](#sequences)), and an apply that cannot learn what became of its commit says so ([Read the output](#read-the-output)).

The second holds in every apply that writes a row, with or without `--allow-delete`.
The plan as SQL carries none of the three, since a script checks nothing ([kortopi plan](plan.md#what-the-script-does-not-do)).

A trigger, a rule, an event trigger, or any other code that the database runs for a statement of an apply can act in another way than by a deletion or an update that the database counts.
What it does so is outside the guarantee:

- a change of a definition: a drop, a rename, a move to another schema, a change of a column, a detach or an attach of a partition, or a rename of the label of an enum;
- a `TRUNCATE`, or a refresh of a materialized view;
- a write in a foreign table, of which the database counts none, also where the foreign table is a partition in the tree of a declared partition;
- a lock;
- an insertion into a table that the deletions do not reach;
- a move of a sequence;
- work in another session, such as a statement on a foreign table that points back to the same database;
- work that is left to the commit, after the checks, as by a constraint trigger that defers another one;
- anything outside the database.

An apply can commit these with exit status 0.
The checks after the deletions stop some of them, where they touch a relation that the deletions can reach or a declared table ([The guards on deletions](#the-guards-on-deletions)). They are no part of the guarantee: what gets through them is a known limit, below, and not a defect.
So a `TRUNCATE` in a trigger of a deletion can stop an apply where the same `TRUNCATE` in a trigger of an insert commits.

The second sentence is about the numbers that the database counts, and nothing wider (ADR-0092).
It does not say which rows, or which columns of a row, the writes within the bounds wrote. A deletion or an update of a row that the plan does not show commits where the counts hold it within their bounds, as where an action `ON UPDATE` leaves room, and so does a write that the database does not count.
The check of the versions of the rows that the plan does not show stops such a write where it sees it ([The counts of the transaction](#the-counts-of-the-transaction)). It is no part of the guarantee either: what gets through it is a known limit, below, and not a defect.

An apply that does what its plan shows must commit: one whose rows are as its output announced, and whose transaction made no deletion and no update but those of the plan and those that the foreign keys make with them.
Where such an apply stops on a bound of the counts, fails in a statement of a check on a limit of the server for the rows that the plan does not show, or waits for a lock that a check alone takes on a relation that its plan does not reach, that is a defect. Report it.

A plan, and the plan that an apply prints before its writes, name the triggers, the rules, and the event triggers that the run can fire ([kortopi plan](plan.md#the-triggers-that-a-run-can-fire)).
The plan does not show what they do. Read the functions of the triggers that it names: they are where to look for what no check sees.

## Known limits

Some of these limits are ways that the guarantee leaves out ([What an apply guarantees](#what-an-apply-guarantees)), and some are bounds of the checks that hold it.

- A changed value of the match key is a deletion and an insertion (ADR-0012): the row gets a new ID, a row that holds the old ID without a foreign key is left pointing at nothing, and in mode `upsert` the old row stays next to the new one ([kortopi export](export.md#a-natural-key-in-place-of-a-generated-id)). Inserts run before deletions. When the old row holds a value of another unique key that the new row also has, the insert fails on that key. Delete the old row in an earlier apply: remove it from the declaration and apply with `--allow-delete`, then declare the new row. Or match the rows by that other key.
- An update of a declared column that other tables reference fires those foreign keys' `ON UPDATE` actions. A plan shows what foreign keys do only for deletions, and does not follow an action `ON UPDATE` that a `SET NULL` or `SET DEFAULT` of a deletion fires: an apply with `--allow-delete` stops on it. The check of the counts allows an action `ON UPDATE` of an update of the plan the rows that it reaches and that the writes of the apply write too: a row that the deletion of the apply deletes, or that the update of the apply writes again after the action, and nothing else ([The counts of the transaction](#the-counts-of-the-transaction)). So an update of a referenced column stops the apply where the action changes rows of a table that the plan does not update, or rows that the plan does not show, and the error names the foreign key, until `allow_unplanned_changes` names that table. A row whose referenced rows other actions change, in statements of their own, before the update of its table gives 1 for those actions only where the order of the updates gives the row nothing. So where two actions wrote the row so, as for two keys of a table to itself, or where the order of the updates counts another key for the row, an apply that did what its plan shows stops there too, until the setting names the table. So does such a row in a table that the role may read only by its columns, without `SELECT` on the table, since the apply cannot note its versions, and a row whose version a rewrite of the table in the transaction put back at its place. Keys that share a column count once for a row where the apply takes the action of one to change a shared column, whatever the order of the actions, and a write of the row before the update of its table adds nothing to them. Where the action of a key that leaves the shared columns as they are runs first, where a `SET DEFAULT` writes the value that a shared column holds, or in a group of three keys, where the middle one shares a column with each of the others, more actions write the row, and an apply that did what its plan shows stops, until the setting names the table. So does a reached row to delete that the action updates and that another write, as a trigger, deletes before the deletion of the apply: the deletion does not delete it, so the row gives no room, until the setting names the table or the trigger leaves the row to the deletion. The other way is an `UPDATE` of the referenced key of your own before the apply, which the action follows: the apply then finds the referencing rows as declared.
- The counts cannot tell an update within the bounds, and the room that the allowance of the actions `ON UPDATE` leaves comes from writes that the counts do not show. A trigger `BEFORE UPDATE` of the referencing table can change what an action `ON UPDATE` writes, which no count shows, and the allowance counts the action all the same. A trigger that writes the column of a second key with the update of the first action leaves the second action no row to write, so a row that the actions of several keys reach can give room up to the number of the keys less 1. A trigger that changes, in one write of a reached row, the columns of several keys that count, as two keys that share no column, leaves each action no row, so the row gives room up to the number of those keys less 1. A trigger that returns NULL for the update of the action, and not for the update of the apply, gives room of 1. The apply tells from the plan, and not from what the database writes, whether a `CASCADE` changes a column that two keys share: a trigger of the referenced table that changes a referenced column that the plan does not change, in a column that the declaration does not name, makes the action change the shared column all the same, and the other key finds no row, so such a row can give room up to the number of the keys of its group less 1. Where the order of the updates gives a reached row nothing, another writer that writes the row before the update of the apply, in whatever column, counts as the action of a key that reaches the row, which then finds no row: a trigger, a rule, an event trigger, or a function that a statement evaluates, as the default of a column. The row gives 1, which that write takes. A command that rewrites or replaces the rows of the table without an update that the counts show can give such a row another version, as an event trigger that runs `ALTER TABLE ... ALTER COLUMN ... TYPE ... USING` or `CLUSTER`, or a `TRUNCATE` and an insertion of the rows, so that the row gives 1 that no write took. In a tree where an update can move a row to another partition, a reached row to delete that another write deletes, beside a row that a write inserts there in the transaction, gives 1 of its room to the deletion of the apply of the inserted row, which the counts take for a move. In a tree that the check of the versions leaves out ([The counts of the transaction](#the-counts-of-the-transaction)), an action `ON UPDATE` or a trigger that changes a row that the plan does not show within that room stays within the bounds, and the apply goes on with it; so does a rewrite of such a row. In a tree that the check of the versions holds, such a deletion or update stops the apply, and so does a rewrite after the first write, but some writes still pass. The save leaves out the rows that the plan shows as written, so the check of the versions does not read them. The write of another writer can take the room of a row that the plan updates, and the check before the commit reads only the declared columns of that row: the apply commits a change of a column that the declaration does not name. Another writer can change, within the room, a row that the foreign keys of the deletions change, as `SET NULL` does, in any column, also in a column that the declaration names, where the declaration does not hold the row: the check before the commit reads the declared rows alone. And the deletion of the apply of a row that a write inserted in the transaction, in a tree where an update can move a row, deletes a row that no save holds: the tables end as declared, but the apply commits a deletion of a row that the plan does not show.
- Nor can they tell the values that an update writes in a table that is not declared, or in a column that the declaration does not name: the apply goes on with them.
- The database counts no write of the transaction in a foreign table, as one of `postgres_fdw`, so a deletion or an update that a trigger makes there is not seen, also where the foreign table is a partition in the tree of a declared partition, and the apply commits it. No declared table holds a foreign table as a partition ([Declaration files](declaration.md#a-key-that-cannot-match-rows)), so the plan writes nothing in one, and a deletion or an update beyond the plan in another partition of the tree that the database counts stops the apply. The check of the versions holds such a tree, as the foreign table lies outside its roots, and stops a write of a local partition outside the roots within the room of the allowance of the actions `ON UPDATE`, but a write through the foreign table, within that room, commits. Where the effect of the deletions reaches outside the roots, it leaves out a tree that holds a foreign table, since its read through the table at the top would read the foreign table: a write of a row that the plan does not show within the room commits there, as in any tree that the check leaves out.
- The database counts no write of a statement that runs with `track_counts` off, as in a function with `SET track_counts = off`, which a superuser can make `SECURITY DEFINER` for any role. Every count misses such a write, the bounds of a table and the counts of the rest of a tree alike, so a deletion or an update beyond the plan that such a function makes commits. In the scanned part of a tree that the check of the versions holds, the versions still stop it. The counts that kortopi reads, from `pg_stat_xact_user_tables`, leave out the relations of the schema `information_schema` too, so a write of a partition there is missed the same way.
- The database counts a deletion or an update that a block of a trigger rolled back, as a block with `EXCEPTION` does, so such a block can stop an apply whose rows are unchanged.
- In a tree that the check of the versions holds ([The counts of the transaction](#the-counts-of-the-transaction)), a command of the transaction that rewrites a relation of the tree after the first write of the apply stops it, whether it changes a value or not: an `ALTER TABLE` that rewrites the table, `CLUSTER`, also of a table in the order of its index, `ALTER TABLE ... SET TABLESPACE`, and a `TRUNCATE`. Outside the scanned part, it stops the apply also where the relation holds no row. So does a command that attaches, detaches, creates, or drops a partition of the tree after the first write, and an update or a deletion in the declared tables before the first write, as an event trigger that fires for a temporary table of the apply makes, also one that a block of the event trigger rolled back. An update or a deletion outside the scanned part, where the plan shows no row, stops the apply whenever it comes in the transaction, also one that a block of a trigger rolled back. Run such a command before or after the apply, rather than in its transaction, or name the table in `allow_unplanned_changes`, which leaves its tree out of the check. A partition that another session attaches below a declared partitioned table during or after the first write of the apply, from the statement that lists the partitions on, stops the apply too, with the advice to run it again: neither list of the save holds it. On a large declared partitioned table, or several declared tables of a tree, the read can fail on a limit of the server, as `temp_file_limit`, where an apply without the check commits: it joins a row for each row of them that the plan does not show. The read after the writes finds each declared table that it checks by its name, so a rename, a move to another schema, or a drop of such a table by the transaction after the first write stops the apply with the error of the read, and so does a rename of its schema, by the transaction or by another session, and another table that takes the name.
- What a `TRUNCATE` removes is not counted, and the apply goes on where no other check stops it. In an apply without deletions, the line after the commit of a table of `allow_unplanned_changes` that a `TRUNCATE` emptied gives only what the database counted after it, and in a table that the setting does not name, a `TRUNCATE` is not seen.
  In a tree that the check of the versions holds, a `TRUNCATE` and an insertion before the first write are not seen either: the save takes the rows that they leave. A `TRUNCATE` after the first write of a relation that the transaction gave a new file node before, as an earlier `TRUNCATE` in the transaction does, empties the relation in place and keeps its file node, and an insertion then puts rows at the saved places with the `xmin` of the transaction: the check takes them for the saved rows, so a changed row that comes back so commits within the room. A `TRUNCATE` of a partition that another session attached outside the roots after the apply began is not seen at all: the transaction does not see that partition in the tree.
- A trigger `AFTER INSERT` or `AFTER UPDATE` that updates the row that fired it, as one that fills a column with an `UPDATE` does, makes an update beyond the plan, and stops the apply although the row ends as declared. Name the table in `allow_unplanned_changes`, which lifts every upper bound for it, or move the work into a trigger `BEFORE`.
- A declared row that another write of the apply inserted first, such as a trigger, keeps the values that that write gave to the columns that the declaration does not name, where the insert of the apply would have given them their defaults: the apply goes on, since the check before the commit reads the declared values alone.
- To count what the deletions do to a table, the role needs `SELECT` on the whole table, not only on the columns of the foreign key.
- The plan and the apply read every table that the deletions reach, to the end of every cascade, on the database that serves the application. A foreign key without an index on its referencing columns costs a scan of the referencing table at each level where the walk follows it, and PostgreSQL's own deletion scans such a table once for each deleted row: index the referencing columns of the foreign keys of the tables that lose rows. The walk runs its queries at each level, so a chain of rows of a table that references itself costs one level for each row of the chain, also where the plan sums the levels up in one line.
- A plan keeps its temporary tables and the locks on the declared tables until it ends, as an apply does. A declaration of very many tables can need a higher `max_locks_per_transaction` on the server.
- Triggers, and the rules of the tables that the deletions reach, act out of sight of the plan, which names them and does not show what they do ([kortopi plan](plan.md#the-triggers-that-a-run-can-fire)). A row that a trigger or a rule inserts during the deletions into a table that they do not reach, outside the trees of partitions of the tables that they reach, such as a log of the deletions, is not counted. In a table whose rows they delete or change, the apply stops on every insertion but one for each row that `SET NULL` or `SET DEFAULT` moves to another partition. It cannot tell a row that puts back one that the plan shows as deleted from another row, such as a row of history, and the counts hold an insertion that a block of a trigger rolled back, so each of these stops it ([Rows that a trigger inserts where the deletions reach](#rows-that-a-trigger-inserts-where-the-deletions-reach)). Where a row can move to another partition, an insertion is told from a move by their numbers alone, so a trigger that deletes a row there and inserts another passes where the bounds of the updates, below, leave room. The apply checks the updates of every table against what its updates and the actions of its deletions can update: at least once for each row that the plan shows as changed, and at most once for each row and foreign key whose action can reach it, also of a row that a cascade deletes too, which PostgreSQL may update first. A row that `SET NULL` or `SET DEFAULT` moves to another partition, when the action sets a column of the partition key, counts as one such update; PostgreSQL deletes and inserts it, and each further deletion must come with an insertion. An update by a trigger or a rule beyond that stops the apply. PostgreSQL never updates a row to delete that the same statement deletes, or that an earlier statement of the apply deleted, so such a row leaves no room. Updates within the bounds that a trigger or a rule makes are not seen: there is room only where a row that an action would change is also deleted, by a cascade or by the plan in a later statement, with PostgreSQL's order deciding whether the action runs first, and where two keys set a column in common. The values that an update writes are not seen either. A `TRUNCATE` in the transaction sets the counts of a table back. In a relation that the deletions can reach, or a declared table, it takes a lock in `ACCESS EXCLUSIVE` mode, which stops the apply ([The schema changed while the apply ran](#the-schema-changed-while-the-apply-ran)), unless `allow_unplanned_changes` names the table, or the transaction held that lock before the first deletion, as a `LOCK TABLE` in a trigger of an insert or an update of the apply takes it. Where the lock does not stop it, a `TRUNCATE` in a table that the deletions reach that sets the counts below those of the first deletion stops the apply, but one after which they come out at or above them, within the plan, is not seen, as when a trigger empties the table and then inserts and deletes there as many rows as the plan counts. In a table of the setting that the deletions do not reach, the line after the commit says that the transaction set the counts back, and a `REFRESH MATERIALIZED VIEW` without `CONCURRENTLY` of a named view is the same. In any other table, a `TRUNCATE` is not seen, and what it removed is not counted. A table that inherits from a table that the deletions reach, without being a partition of it, is a table of its own, which they do not reach, since kortopi reads each table with `ONLY` ([Declaration files](declaration.md)): a trigger that puts a deleted row into it passes, and a query of the table that it inherits from without `ONLY` returns the row. The constraint triggers deferred to the commit run before the check, and what they delete, change, or insert is counted with the rest. In the declared tables, the check before the commit sees what the counts cannot: the values that an update writes, and, in a table of mode `sync`, the rows that a trigger inserts, by the number of the rows to delete.
- After the deletions, the apply finds what its own transaction did to a relation that they can reach, or to a declared table, with their partitions: a drop, a rename, a move to another schema, a rename of the schema, a detach, an attach, a new partition, and a lock in `ACCESS EXCLUSIVE` mode that it took while the deletions ran ([The schema changed while the apply ran](#the-schema-changed-while-the-apply-ran)). It does not see a relation outside these, such as a log of the deletions, which a trigger may drop, rename, move, empty, or change. It does not see a change that takes no lock in `ACCESS EXCLUSIVE` mode on the relation and keeps its name, its schema, and its partitions: `CREATE INDEX`, `ANALYZE`, `GRANT`, and `LOCK TABLE` in a weaker mode, which change no row, but also `ALTER TYPE ... RENAME VALUE` of an enum that a column of the relation uses, which locks the type alone and changes the value of every row that holds the label; the check before the commit reads a declared table through the same type, and the apply commits. A trigger, a rule, a foreign key, or a constraint of a table of the walk that a trigger adds, creates, drops, renames, changes, enables, or disables stops the apply with an error that names the change, but not the trigger that made it. It does not see a later change of a relation that the transaction had locked in `ACCESS EXCLUSIVE` mode before the first deletion, as a `LOCK TABLE` in a trigger of an insert of the apply locks it: a trigger of the insert that locks another partition of the tree of a declared partition, and a trigger of the deletion that empties that partition, let the apply commit with its rows gone. Nor does it stop on the lock on a relation that `allow_unplanned_changes` names, below. It does not see what a trigger of an insert or an update of the apply, not deferred to the commit, does to these relations before the first deletion, since the apply reads the relations before its first deletion. The schema of the tables that the deletions reach is the exception, which the apply reads before its first write: a foreign key, a trigger, a rule, or a constraint of such a table that such a trigger adds, drops, or changes, or a partition that it attaches, detaches, or drops, stops the apply as a change of its transaction. Nor does it see a `TRUNCATE` that an event trigger on DDL commands runs when the apply creates a temporary table before its first deletion, as it creates those of the declared rows: one of another partition of the tree of a declared partition commits with the apply, with and without `--allow-delete`. The plan names such an event trigger ([kortopi plan](plan.md#the-triggers-that-a-run-can-fire)). And it does not see what a constraint trigger does at the commit: the apply runs the constraint triggers deferred to the commit before its checks, but one of them that runs `SET CONSTRAINTS ... DEFERRED`, and then fires another one, leaves that one to the commit, after every check, where a drop of a relation commits. It does not see work that a trigger hands to another session that commits with the apply, such as a statement on a foreign table of `postgres_fdw` that points back to the same database: the locks, the changes of the catalogs, and the counts of that work belong to the other session, so no check after the deletions sees them, and a `TRUNCATE` or a `DELETE` of another partition of the tree of a declared partition through such a foreign table lets the apply commit with the rows of the partition gone. A lock in `ACCESS EXCLUSIVE` mode stops the apply also where the trigger kept every row, as `LOCK TABLE` without a mode, `ALTER TABLE ... ADD COLUMN`, and a drop of a table whose foreign key references the relation do: the lock cannot tell what the trigger did.
- A creation or a drop of a temporary table that fails names the event triggers that can fire for its command, also where none of them fired, as when the command fails on a column that does not exist ([kortopi plan](plan.md#what-the-session-needs)).
- A table of `allow_unplanned_changes` lets every trigger, rule, and deferred constraint trigger delete, update, and insert its rows beyond the plan, not only the one that the team had in mind ([Tables that may change beyond the plan](#tables-that-may-change-beyond-the-plan)). It lets them change the definition of the table as well: a lock in `ACCESS EXCLUSIVE` mode on a named table or view, or on a partition of a named table, does not stop the apply, and the counts see the rows that they delete, update, and insert, and a `TRUNCATE` or a refresh that sets the counts below those of the first deletion, but not `DROP COLUMN`, `ALTER COLUMN ... TYPE`, and the like, which commit without a word. A plan names the table, not the rows: the numbers come after the commit, and they are counts of the database, which hold what a block of a trigger rolled back and both halves of a move between partitions. Where the transaction set the counts of such a table back, as a `TRUNCATE` does, the line says so and gives only what the database counted since. For such a table, the apply cannot tell a counted row that a trigger kept with an update from other work of the trigger, so the line `Through foreign keys, ...` and the plan can say more than happened there. Updates beyond the plan count against no limit, since the database counts updates and not rows. A partition is covered only through the partitioned table at the top of its tree, which covers every partition of the tree, a table whose name holds a dot cannot be named, and a table whose rows an update can move between partitions is held to the plan all the same.
- The check before the commit compares what the declaration of the run holds, and nothing else: not a column that the declaration does not name, a value of `on_insert`, a table that it does not declare, a declared table outside the schemas of a run with `--schema`, a value of a table of mode `insert` beyond its key, or a stored row that it does not hold, but the rows to delete of a table of mode `sync`, which it counts, and, without `--allow-delete`, checks by the counts of the transaction. A constraint trigger deferred to the commit runs before the check, so the comparison sees what it did.
- Without `--allow-delete`, a partitioned table of mode `sync` whose rows to delete the apply leaves in place is checked by the number of those rows, and by the bounds of the counts, but not for its insertions: PostgreSQL counts a row that moves between the partitions of the table as a deletion and an insertion, so where an update can move a row there, a trigger that deletes such a row and adds another passes within the bound of the updates. A declared partition has counts of its own, and is checked by them.
- Two declared tables that a foreign key `ON UPDATE CASCADE` links change together only when the cascaded column is not in the match key of the referencing table. When it is, the update of the cascade stops the apply. Name the referencing table in `allow_unplanned_changes`, in mode `upsert`, or change the referenced key first with an `UPDATE` of your own ([The check before the commit](#the-check-before-the-commit)).
- The check before the commit reads every declared table of the run a second time, also the tables without changes. It costs less than the comparison of the plan, which loads and checks the declared rows too; [ADR-0042](../adr/ADR-0042-compare-every-declared-table-again-before-the-commit-of-an-apply.md) records a measurement.
- The count of an update sees only the number of rows. When an update writes as many rows as the plan shows, but one planned row no longer needed the write and one other declared row did, because another write of the apply changed it, kortopi writes that other row back to its declared values, although the plan did not show it. The write that changed the other row is an update that the database counts, and the apply stops where the updates then exceed their bound; within it, as for an action `ON UPDATE`, the check before the commit still makes sure that the database is as declared.
- An insert into a table of mode `insert`, or with values of `on_insert`, must pick as many rows as the plan shows: a trigger or a rule that inserts a declared row there before the insert of the apply stops the apply, also with the values that the declaration holds, since the check before the commit does not read every value that the insert would give ([An insert that finds other rows to insert than the plan shows](#an-insert-that-finds-other-rows-to-insert-than-the-plan-shows)). The apply inserts into referenced tables before referencing ones, and between tables that neither orders, in the order of their schemas and names, so whether a trigger writes before such an insert can depend on the names of the tables.
- The check of the match key before an insert skips a table that has a rule `ON UPDATE`, in any state, or that `user_catalog_table` marks as a catalog table of logical decoding, since PostgreSQL refuses its statement there. It skips too a match key whose index is an exclusion index, as a key `WITHOUT OVERLAPS`, which PostgreSQL does not take as the arbiter. There, a key that another session drops or replaces after the apply began still lets the insert write a row with the key of a row that the table holds ([A match key that another session dropped or replaced](#a-match-key-that-another-session-dropped-or-replaced)). The check also stops an insert where a unique index that PostgreSQL does not take as the arbiter would still keep the keys apart: an index on fewer columns than the key, one of another collation that compares as the collation of the column does, or the index of the key while `DROP INDEX CONCURRENTLY` waits for the apply.
- An apply moves the sequence of a column only when it writes explicit values into the column in that run, and only a sequence that the column owns ([Sequences](#sequences)). A sequence that an earlier apply left behind, a sequence that several tables share, and the sequences of tables that the declaration does not hold stay where they are.
- A move is not rolled back: an apply whose commit fails after it leaves the sequences moved, and their values skipped. So does a move that PostgreSQL ends part way, as `statement_timeout` can end a walk.
- A move of more than 100,000 values sets the sequence with `setval`, which moves it back if other sessions take more than 100,000 values from it within that one statement. Values that another session took between the writes and the move, or holds in its cache of a sequence with `CACHE` above 1, can still be values that the apply wrote. The walk of a sequence with `CACHE` above 1 skips up to a block of values more than the goal.
- A lock that another session holds on a sequence for longer than 5 seconds, or than `--lock-timeout` when it is shorter, leaves the sequence where it is, with a note: the apply moves it no later, also when the lock is gone before the commit. Each statement on each locked sequence waits that long.
- Every apply that writes runs the constraints and the constraint triggers deferred to the commit after its last write, before its checks, in its transaction, rather than at the commit, so such a trigger fires earlier than the commit.
- An update fires `UPDATE OF` triggers for every compared column, also those whose value stays the same. The plan names such triggers.
- An apply keeps the declared rows loaded and the changed rows locked until it commits. Each write also keeps a temporary table of the rows that it picked, and an insert with values of `on_insert` one of those values, until the commit. Each of these tables holds a lock until the commit, so an apply that writes hundreds of tables may need more locks than `max_locks_per_transaction` allows by default: it then fails with `out of shared memory` and a hint to raise the setting, and nothing is changed.
- After a commit, PostgreSQL's own temporary schemas, `pg_temp_N` and `pg_toast_temp_N`, stay in the catalogs, empty. They are not objects of kortopi.
- An error message that answers the commit is a refused commit only when the server says that the transaction aborted. When the apply cannot get an answer, the outcome is not known, also of a commit that PostgreSQL refused. So it is after a second interrupt, on a connection that closes after the message, after a `ReadyForQuery` that does not say idle, after the late answer of the commit that a pooler relays after its own message, and without the ID of the transaction or what tells the run of the server. A reset of the statistics of the archiver of the server, by `pg_stat_reset_shared`, between the commit and the question makes the server look like another run of it, with the same outcome.
- The process ID and the transaction ID that the message of an outcome not known names hold only on the run of the server that ran the transaction: after a restart or a failover, they can name another session and another transaction. Behind a connection pooler in transaction mode, the process ID names the session of the apply only while its `query` is the `COMMIT` of the apply ([Read the output](#read-the-output)).
- Not tested: a standby, Aurora PostgreSQL, and a real connection pooler. A proxy in the tests that speaks the protocol of PostgreSQL answers a commit with an error message, as a pooler can, and stands in for one there. Another stand-in in the tests gives a pool of server connections in transaction mode, with a limit on the time of a query and one on the wait for a server connection ([ADR-0070](../adr/ADR-0070-tell-an-error-that-did-not-come-from-postgresql-and-say-when-a-run-waits-behind-a-connection-pooler.md)). Both send a statement of their own on a server connection that is idle outside a transaction before they pass the next message of a client, as a pooler does, and the stand-in sends its `FATAL` with the severity only in the field that PostgreSQL translates, as a pooler did. By hand, one connection pooler was tried in transaction mode, session mode, and statement mode, in front of PostgreSQL 18.7 and 15.20; [ADR-0072](../adr/ADR-0072-send-each-statement-outside-a-transaction-in-one-round-trip-and-read-the-severity-that-a-pooler-sends.md) records what kortopi did through it. Through it, `--lock-timeout` held in transaction mode, and a cancel request reached the server for a run that held a server connection. No other pooler, and no proxy that a provider of databases runs, was tried. At its limit on the time of a query, the stand-in closes the server connection without a cancel request, as the pooler tried by hand did, which left the session on the server running its statement, with its locks ([A session that may still run on the server](#a-session-that-may-still-run-on-the-server)). A real pooler can still differ from the stand-ins in what they do not model: TLS, authentication, and the parameters of a session. No test cuts the network either; [ADR-0071](../adr/ADR-0071-say-that-the-connection-was-lost-with-the-error-message-before-and-give-the-start-of-the-transaction-with-the-pid.md) records a cut by hand.
- kortopi keeps the error message that came before a connection was lost only when no other message began after it: a pooler that sent a notice after its error message, and then closed the connection, gives the error of a connection lost without an error message. A message longer than 64 KiB is not kept either.
- By hand, against PostgreSQL 18.7 and its streaming standby, a plan and an apply on the standby stopped with the error that the server is a standby, and an export read it ([kortopi export](export.md#export-from-a-standby)).

## Common errors

The errors of a plan, in files, keys, privileges, and values, are those of [kortopi plan](plan.md#errors) and [Declaration files](declaration.md#common-mistakes), with "an apply needs" in place of "a plan needs".
The examples below come from the tests of kortopi, so their table and role names vary.
After every error but a mistake in the flags and an unknown outcome of the commit, the last line is `kortopi: nothing was changed`.

### A table or a column that the database lacks

```text
kortopi: table billing.discounts does not exist in the database yet: apply the schema change first, and then the rows
kortopi: nothing was changed
```

A declared column that the table lacks gets an error that names its file.
kortopi cannot tell a column that a schema change will add from one that the schema dropped, so the error names both ways out:

```text
kortopi: data/catalog/plans.csv: table catalog.plans has no column "legacy_flag": apply the schema change that adds the column first, and then the rows, or remove the column from the file, if the schema dropped it
kortopi: nothing was changed
```

A plan shows such a column as `column legacy_flag: known after the schema is applied`, and does not compare it.
A column that `on_insert` names and the table lacks gets an error that names the settings file:

```text
kortopi: data/kortopi.toml: on_insert of table facility.rooms names column "floor", which the table does not have: apply the schema change that adds the column first, and then the rows, or remove the column from on_insert, if the schema dropped it
kortopi: nothing was changed
```

### More deletions than the limit

```text
kortopi: the apply would delete 1 row, more than the limit of 0: 1 row of catalog.plans to delete: check the rows to delete with kortopi plan, and if they are right, raise the limit with --max-delete 1
kortopi: nothing was changed
```

When the deletions also delete or change rows through foreign keys, each kind counts once, with its tables:

```text
kortopi: the apply would delete or change 31 rows, more than the limit of 1: 1 row of m.kind to delete, and 30 rows that ON DELETE SET NULL or SET DEFAULT changes (30 rows of b.facts): check the rows to delete with kortopi plan, and if they are right, raise the limit with --max-delete 31
kortopi: nothing was changed
```

The deletions beyond the plan that the database counts in the tables of `allow_unplanned_changes` count after the deletions, and an apply whose plan was within the limit then stops before its commit ([Tables that may change beyond the plan](#tables-that-may-change-beyond-the-plan)):

```text
kortopi: the deletions of the apply come to 3, more than the limit of 2: 1 row of shop.categories to delete, and 2 deletions beyond the plan in tables that allow_unplanned_changes names, by the counts of the database (2 in shop.category_labels), so the apply stops before its commit: a count of the database can exceed the rows that are gone, since it holds what a block of a trigger rolled back and both halves of a move between partitions: check the triggers and the rules that delete rows of these tables, and if the deletions are right, raise the limit with --max-delete 3
kortopi: nothing was changed
```

An apply whose plan deletes nothing, as one without `--allow-delete`, counts the deletions beyond the plan alone:

```text
kortopi: the deletions of the apply come to 2, more than the limit of 1: 2 deletions beyond the plan in tables that allow_unplanned_changes names, by the counts of the database (2 in shop.labels), so the apply stops before its commit: a count of the database can exceed the rows that are gone, since it holds what a block of a trigger rolled back and both halves of a move between partitions: check the triggers and the rules that delete rows of these tables, and if the deletions are right, raise the limit with --max-delete 2
kortopi: nothing was changed
```

### Deletions that reach a table that the role may not read

```text
kortopi: the deletion of rows of m.kind reaches rows of b.facts through foreign key "facts_kind_fkey", ON DELETE SET NULL, and the role may not use schema "b", so what the deletion does to them cannot be counted for the limit on deletions: grant the role USAGE on schema "b" and SELECT on table b.facts, or remove those rows first
kortopi: nothing was changed
```

Beyond the first level, the error also names the table whose rows a cascade deletes and the foreign key references, as in `ON DELETE CASCADE, from rows of b.orders that ON DELETE CASCADE deletes, and the role may not read b.lines as a whole`.
A foreign key that the walk meets at several levels beyond the first, through a cycle of foreign keys, gives this line once.
Each reason has its own step to take, as the table in [The guards on deletions](#the-guards-on-deletions) gives them.

### Declared rows in the way

```text
kortopi: data/m/plan_feature.csv: declared rows of table m.plan_feature reference rows that the deletions remove, through foreign key "plan_feature_plan_id_fkey" (plan_id) to table m.plan, so ON DELETE CASCADE would delete them too, and the declaration contradicts itself: id=2 references code=legacy and id=3 references code=legacy: remove these rows from the declaration too, or point them at rows that stay
kortopi: nothing was changed
```

The declaration deletes a row that rows of its own still need, so no apply could bring the database to it.
Remove those rows from the declaration too, or point them at a row that stays.
A plan reports the same mistake, and so does an apply without `--allow-delete`.
The plan follows the cascade beyond a declared row in the way too, so one error names the declared rows in the way through a foreign key, below a row to delete and below each other, at every level: up to five rows, and the count of the others.
A row that references a declared row in the way says so:

```text
kortopi: data/m/node.csv: declared rows of table m.node reference rows that the deletions remove, through foreign key "node_parent_id_fkey" (parent_id) to table m.node, so ON DELETE CASCADE would delete them too, and the declaration contradicts itself: id=3 references id=2 and id=4 references id=3 (a declared row that ON DELETE CASCADE deletes): remove these rows from the declaration too, or point them at rows that stay
kortopi: nothing was changed
```

For `SET NULL` and `SET DEFAULT`, the error names the declared columns that the deletion would set, as in `so ON DELETE SET NULL would set its declared column "t_code" to NULL`.
A table of mode `insert` compares a stored row by its key alone, so there a stored row is in the way only when the deletion would set a column of its key; a change of another column is counted and shown as any other change. A row to insert is in the way in every mode.

### `--max-delete` without `--allow-delete`

```text
kortopi: flag --max-delete needs --allow-delete, or a table that allow_unplanned_changes of data/kortopi.toml names, without either of which the limit has no effect: an apply without --allow-delete deletes no row of its plan, and counts against the limit only the deletions beyond the plan in the tables of the setting: add --allow-delete, or remove --max-delete
```

With a table of `allow_unplanned_changes`, `--max-delete` without `--allow-delete` is valid, and limits the deletions beyond the plan that the database counts there ([Tables that may change beyond the plan](#tables-that-may-change-beyond-the-plan)).

### A missing privilege

```text
kortopi: an apply needs INSERT on table app.t, and the role "deployer" may not insert into its column "id": grant the role INSERT on the table
kortopi: an apply needs INSERT on table facility.rooms, and the role "deployer" may not insert into its column "created_by": grant the role INSERT on the table
kortopi: an apply needs UPDATE on table app.t, and the role "deployer" may not update its column "v": grant the role UPDATE on the table
kortopi: an apply needs DELETE on table app.t, and the role "deployer" lacks it: grant the role DELETE on the table, or apply without deleting rows
```

### A row that refers to a row that does not exist

```text
kortopi: insert into table app.child: insert or update on table "child" violates foreign key constraint "child_parent_fkey" (detail: Key (parent)=(9) is not present in table "parent".) (constraint: child_parent_fkey): a row refers to a row that does not exist: declare the referenced row too, or correct the reference
```

When the referenced table is declared, matched by another key, and the declaration does not hold the columns that the foreign key references, such as an ID that the database generates, the error says that a declared reference can hold the value of another database ([kortopi export](export.md#a-natural-key-in-place-of-a-generated-id)):

```text
kortopi: insert into table app.rate: insert or update on table "rate" violates foreign key constraint "rate_room_type_id_fkey" (detail: Key (room_type_id)=(0b9d3c62-5b1e-4f1a-9a57-3c1f0e2d7a10) is not present in table "room_type".) (constraint: rate_room_type_id_fkey): a row refers to a row that does not exist: table app.room_type, which foreign key "rate_room_type_id_fkey" references, is declared, but not its column "id", which the key references, so the declaration does not decide the values that a reference finds, and they can differ between databases: declare the referenced row too, if it is missing, declare column "id" for table app.room_type, with the values that the references hold, make the key reference the match key of table app.room_type, which the declaration holds, or correct the reference
```

A foreign key `MATCH FULL` also refuses a row that holds NULL in some of its columns and not in all of them, and its error names that too:

```text
kortopi: insert into table app.city: insert or update on table "city" violates foreign key constraint "city_country_region_code_fkey" (detail: MATCH FULL does not allow mixing of null and nonnull key values.) (constraint: city_country_region_code_fkey): a row refers to a row that does not exist, or holds NULL in some of the columns of foreign key "city_country_region_code_fkey" but not in all of them, which MATCH FULL does not allow: declare the referenced row too, correct the reference, or give the row a value in every column of the key, or NULL in each
```

After the failure, the apply reads whether another session changed the referenced table after the apply began, which makes the key miss rows that the table holds, and says so in the place of this advice ([A schema change during a run](plan.md#a-schema-change-during-a-run)).
That read takes no lock on a table, so a lock that another session holds on the referenced table or a partition of it does not hold it up; a lock on a system catalog can, for 2 seconds at most, the rollback before it included, and an interrupt ends it at once.
When it cannot read the table, the advice adds the change as a cause that kortopi could not rule out, and an interrupt that comes after the failure leaves the error of the write as the error of the apply.

A partition of the referenced table pending detach, which a `DETACH PARTITION ... CONCURRENTLY` that did not finish leaves, is out of the table for PostgreSQL ([A schema change during a run](plan.md#a-schema-change-during-a-run)), so the key refuses a reference to one of its rows, with the error above, although the row is in that partition.
Finish the detach, and attach the partition again if the table should keep its rows.

### A row to delete that is still referenced

```text
kortopi: delete from table app.method: update or delete on table "method" violates foreign key constraint "reservation_method_id_fkey" on table "reservation" (detail: Key (id)=(56583e77-12aa-4a9a-bfd7-a4d7cd5e3977) is still referenced from table "reservation".) (constraint: reservation_method_id_fkey): the row is still referenced by other rows: it is code=qr_test, the row to delete of table app.method, or a row that the deletion deletes with it, through ON DELETE CASCADE or a trigger: change or remove the rows that reference it first, or keep code=qr_test in the declaration
```

The plan shows such references after the counts of the table, before the apply runs.
PostgreSQL names the row by the columns that the foreign key references, such as a generated ID, and the plan names it by the match key, so the error names the rows to delete of the table as the plan does: the row, or, for a table with several rows to delete, each of the first five and the number of the others.
The row that is still referenced can also be one that the deletion deletes in turn, through `ON DELETE CASCADE`, or that a trigger of the deletion deletes.

A foreign key `ON DELETE SET DEFAULT` sets the columns of the rows that reference a row to delete to their defaults, and the key refuses a default that refers to a row that does not exist. The apply reads the action of the key after the failure, and the error says so; when it cannot read it, the error names both causes, a row that is still referenced and a default of `ON DELETE SET DEFAULT` that refers to a row that does not exist:

```text
kortopi: delete from table app.fdp: insert or update on table "fdc" violates foreign key constraint "fdc_p_fkey" (detail: Key (p)=(99) is not present in table "fdp".) (constraint: fdc_p_fkey): the deletion set the columns of foreign key "fdc_p_fkey" in rows of table app.fdc that reference a row that it deletes to their defaults, through ON DELETE SET DEFAULT, and the defaults refer to a row that does not exist: give those columns defaults that refer to a row that stays, change or remove the rows that reference the rows to delete first, or keep the rows to delete in the declaration
```

The read of the action is a read after a failure, as the read of the referenced table is ([A row that refers to a row that does not exist](#a-row-that-refers-to-a-row-that-does-not-exist)), which follows it when the referencing table is declared.
A lock on a system catalog can hold up each read for 2 seconds at most, so it can hold up the apply for 4 seconds then.

A foreign key `RESTRICT` refuses a deletion, and an update of the values that it references, as `NO ACTION` does, and its error gets the same advice.
From PostgreSQL 18, PostgreSQL gives that error words of its own, `violates RESTRICT setting of foreign key constraint`, and a SQLSTATE of its own, which tells that the key sets no default: the apply then reads no action of the key, and the advice does not name `ON DELETE SET DEFAULT`.

### A value of another unique key

```text
kortopi: insert into table app.u: duplicate key value violates unique constraint "u_code_key" (detail: Key (code)=(a) already exists.) (constraint: u_code_key): another row already holds the value of a unique key other than the match key: the row may be another declared row or a row that another transaction wrote after the apply read the table: change the declared value, change or delete that row in an earlier apply (declare its new value, or remove it from the declaration and apply with --allow-delete), and then declare the new row, or run the apply again, if another transaction wrote it
```

An apply inserts the rows of a table before it updates them, and deletes last, so the row that holds the value can be one that a later statement of the apply would change.
The advice names such a row only when the plan has one: a row that the apply updates later when it has rows to update, since any update can change a value of the key, also through a generated column, a trigger, or `ON UPDATE CASCADE`, one that it deletes later when it has rows to delete, and a stored row that the declaration lacks when it counted one, or could not count them.
A row that another transaction wrote after the apply read the table is always a cause, and running the apply again its way out.
The advice offers to match the rows by the key only for a key that can match rows ([Declaration files](declaration.md#a-key-that-cannot-match-rows)) whose columns the declaration names and are `NOT NULL`, and, for an update, to create the key again as `DEFERRABLE` only for a key that can match rows and that no foreign key references: a partial index or an index of an expression cannot be a constraint.
These are the ways out that the kind of the key and the mode allow; whether one fits the rows at hand is for you to judge.
A value of the key that the declaration does not give comes from `on_insert`, which gives every row to insert the same value, from a generated column, which PostgreSQL computes from the declared values, from an identity column `GENERATED ALWAYS`, which a row cannot give a value, so that its sequence is the way out, or from the default of the column, which gives every row the same value when it is a constant, or a value that a stored row holds when it takes it from a sequence that is behind the values of the table, and the advice names it:

```text
kortopi: insert into table app.ou: duplicate key value violates unique constraint "ou_slug_key" (detail: Key (slug)=(x) already exists.) (constraint: ou_slug_key): another row already holds the value of a unique key other than the match key: the row may be another declared row, another row to insert, which gets the same value of on_insert of [tables."app.ou"] in data/kortopi.toml for column "slug", or a row that another transaction wrote after the apply read the table: declare column "slug" with a value of its own in each row, change or delete that row in an earlier apply (declare its new value, or remove it from the declaration and apply with --allow-delete), and then declare the new row, or run the apply again, if another transaction wrote it
```

The advice depends on the mode of the table: only mode `sync` deletes, and only with `--allow-delete`, so in modes `upsert` and `insert` the other row stays, and is changed or deleted by an earlier apply or by a statement of your own:

```text
kortopi: insert into table app.u: duplicate key value violates unique constraint "u_code_key" (detail: Key (code)=(a) already exists.) (constraint: u_code_key): another row already holds the value of a unique key other than the match key: the row may be a stored row that the declaration lacks, which mode upsert leaves in place, another declared row, or a row that another transaction wrote after the apply read the table: change the declared value, change or delete that row first (declare its new value in an earlier apply, or delete it with a statement of your own), and then declare the new row, or run the apply again, if another transaction wrote it
```

Two rows that swap the values of a unique key in an update fail too, as `id` 1 and 2 swap the codes `a` and `b` here:

```text
kortopi: update table app.plan: duplicate key value violates unique constraint "plan_code_key" (detail: Key (code)=(b) already exists.) (constraint: plan_code_key): another row already holds the value of a unique key other than the match key: the row may be another declared row that holds the same value, a declared row whose value of the key the update changes too, as when declared rows swap their values or pass them on, which fails because the key is not DEFERRABLE, so PostgreSQL checks it for each row as the update writes it, or a row that another transaction wrote after the apply read the table: give each declared row a value of its own, change rows that swap or pass on their values in two applies, the first of which gives them values that no row holds, create the key again as DEFERRABLE, which PostgreSQL then checks at the end of the statement, change or delete that row in an earlier apply (declare its new value, or remove it from the declaration and apply with --allow-delete), or run the apply again, if another transaction wrote it
```

PostgreSQL checks a unique key that is not `DEFERRABLE` as it writes each row, and one that is `DEFERRABLE` at the end of the statement, which an apply writes in one statement for each table.
After the failure, the apply reads whether the key is `DEFERRABLE`, and whether a foreign key references it, which keeps it from being `DEFERRABLE`.
Such a read after a failure takes no lock on a table, so a lock that another session holds on the table does not hold it up; a lock on a system catalog can, for 2 seconds at most, and an interrupt ends it at once.
What it cannot read, the advice names as not known, and an interrupt that comes after the failure leaves the error of the write as the error of the apply.
Create the key again as `DEFERRABLE`, as `ALTER CONSTRAINT` cannot change a unique key, when no foreign key references it, or swap the values in two applies: the first gives one of the rows a value that no row holds, as `b_old`, and the second declares the values that you want.
A key that is `DEFERRABLE` cannot match rows ([Declaration files](declaration.md#a-key-that-cannot-match-rows)), so the advice of an update does not offer to match the rows by it.
For a key that is `DEFERRABLE` already, a swap is no cause, and the advice names the other causes alone:

```text
kortopi: update table app.dkey: duplicate key value violates unique constraint "dkey_code_key" (detail: Key (code)=(c) already exists.) (constraint: dkey_code_key): another row already holds the value of a unique key other than the match key: the row may be another declared row that holds the same value, a stored row that the declaration lacks, which mode upsert leaves in place, or a row that another transaction wrote after the apply read the table: give each declared row a value of its own, change or delete that row first (declare its new value in an earlier apply, or delete it with a statement of your own), or run the apply again, if another transaction wrote it
```

An exclusion constraint is checked in the same way, and its error says so:

```text
kortopi: update table app.slot: conflicting key value violates exclusion constraint "slot_during_excl" (detail: Key (during)=([5,10)) conflicts with existing key (during)=([5,10)).) (constraint: slot_during_excl): another row already holds values that conflict with the row under the exclusion constraint: the row may be another declared row whose values conflict with it, a declared row whose values the update changes too, as when declared rows swap their values or pass them on, which fails because the constraint is not DEFERRABLE, so PostgreSQL checks it for each row as the update writes it, or a row that another transaction wrote after the apply read the table: give the declared rows values that do not conflict, change rows that swap or pass on their values in two applies, the first of which gives them values that conflict with no row, create the constraint again as DEFERRABLE, which PostgreSQL then checks at the end of the statement, change or delete that row in an earlier apply (declare its new values, or remove it from the declaration and apply with --allow-delete), or run the apply again, if another transaction wrote it
```

A deletion writes no value of its own, but `ON DELETE SET NULL` or `SET DEFAULT` of a foreign key, or a trigger of the deletion, can write one:

```text
kortopi: delete from table app.sdp: duplicate key value violates unique constraint "sdc_p_key" (detail: Key (p)=(0) already exists.) (constraint: sdc_p_key): the deletion wrote a value of a unique key that another row holds: ON DELETE SET NULL or SET DEFAULT of a foreign key set a column of the key in a row that references a row to delete, or a trigger of the deletion wrote the row: change the rows that reference the rows to delete first, or the default of the column, or keep the rows to delete in the declaration
```

NULL that a statement writes into a column of another table, or that a deletion writes, comes from an action of a foreign key, `SET NULL`, or `SET DEFAULT` with a default that is NULL or missing, or from a trigger, and the advice says so, and names neither the declaration of the column nor its default:

```text
kortopi: delete from table app.snp: null value in column "p" of relation "snc" violates not-null constraint (detail: Failing row contains (1, null).): the deletion wrote NULL into column "p" of table app.snc, which does not allow it, through an action of a foreign key that references a row to delete, ON DELETE SET NULL, or SET DEFAULT with a default that is NULL or missing, or through a trigger: change or remove the rows that reference the rows to delete first, or keep the rows to delete in the declaration
```

NULL in a column of the table that the statement writes comes from what a plan does not check: a plan stops on a declared NULL in a `NOT NULL` column, and on a `NOT NULL` column without a default that neither the declaration nor `on_insert` names.
So the advice names the causes that are left.
In an insert whose rows give the column a value, declared or from `on_insert`, the cause is a trigger of the insert:

```text
kortopi: insert into table app.rooms: null value in column "label" of relation "rooms" violates not-null constraint (detail: Failing row contains (1, null).): the insert wrote NULL into column "label" of table app.rooms, which does not allow it, through a trigger of the insert, since each row to insert gives the column a value: find the trigger among those that the plan names, and change it
```

In an insert that names the column nowhere, the cause is the default of the column or of its domain, or a trigger of the insert.
In an update, it is a trigger of the update, or `ON UPDATE SET NULL` or `SET DEFAULT` of a foreign key of the table to itself, in a row that references a row to update.
After the failure, the apply reads the foreign keys of the table to itself that set the column, and names each:

```text
kortopi: update table app.categories: null value in column "parent_code" of relation "categories" violates not-null constraint (detail: Failing row contains (2, novels, null).): the update wrote NULL into column "parent_code" of table app.categories, which does not allow it, through ON UPDATE SET NULL of foreign key "categories_parent_code_fkey" of the table to itself, in a row that references a row to update, or through a trigger of the update: change or remove the rows that reference the rows to update first, or declare those rows with the values that they reference; if it stops again, find the trigger among those that the plan names, and change it
```

When that read finds no such key, the cause is a trigger of the update alone, and when the read fails, the advice names such a key as a cause that kortopi could not rule out.
kortopi cannot read which trigger wrote the NULL: look for it among the triggers that the plan names ([kortopi plan](plan.md#the-triggers-that-a-run-can-fire)).

An update of the values of a row that rows of another table reference, which a foreign key without `ON UPDATE CASCADE` refuses, names that table, also when it is partitioned:

```text
kortopi: update table app.rp: update or delete on table "rp" violates foreign key constraint "rpc_code_fkey" on table "rpc" (detail: Key (code)=(a) is still referenced from table "rpc".) (constraint: rpc_code_fkey): the update changes the values of a row that rows of table app.rpc still reference through foreign key "rpc_code_fkey": change or remove those rows first, or declare the row with the values that they reference
```

### A `CHECK` constraint

```text
kortopi: insert into table app.b: new row for relation "b" violates check constraint "b_n_check" (detail: Failing row contains (2, -5).) (constraint: b_n_check): a row to insert breaks a CHECK constraint of the table with a declared value, the default of a column that the declaration does not name, or a value that a trigger writes: change the value that breaks it
```

When the settings of the table give columns values in `on_insert`, a row to insert holds those values too, and the error of an insert names them:

```text
kortopi: insert into table facility.items: new row for relation "items" violates check constraint "items_weight_check" (detail: Failing row contains (heavy, 11).) (constraint: items_weight_check): a row to insert breaks a CHECK constraint of the table with a declared value, a value of on_insert of [tables."facility.items"] in data/kortopi.toml, the default of a column that the declaration does not name, or a value that a trigger writes: change the value that breaks it
```

The detail of PostgreSQL shows the row, and the definition of the constraint names the columns that it checks.
The error of an update names a declared value and a trigger, and that of another statement, such as a deletion through `ON DELETE SET DEFAULT`, says that a row that the apply writes breaks the constraint.

### A column that the rows to insert would lack

```text
kortopi: data/facility/rooms.csv: column "room_type" of table facility.rooms is NOT NULL and has no default, and the declaration does not name it, so the row to insert would get no value for it: declare the column, give it a value in on_insert of [tables."facility.rooms"] in data/kortopi.toml, or give it a default in the schema
kortopi: nothing was changed
```

An apply reports this mistake before it prints its plan, and `kortopi plan` reports it too.
Declare the column, give it a value with `on_insert` ([Declaration files](declaration.md#kortopitoml)), or give it a default in the schema.

### A column of a domain that does not allow NULL

```text
kortopi: insert into table facility.rooms: domain facility.note_text does not allow null values: column "note" of table facility.rooms has this domain, and a row that the insert writes holds NULL in it, or a trigger wrote NULL into a column of this domain in another table: declare the column with a value in every row, give it a value in on_insert of [tables."facility.rooms"] in data/kortopi.toml, or give it a default in the schema, or change the trigger
kortopi: nothing was changed
```

A plan checks the columns that are `NOT NULL` themselves, not a domain that is `NOT NULL`, so the insert of the apply fails on such a column.
PostgreSQL names the domain and not the column, nor its table, so kortopi names the columns of the table that have the domain, or, when none has it, a column of a domain over it, and, as a cause too, an action of a foreign key, as `ON UPDATE SET NULL`, or a trigger that wrote NULL into a column of the domain in another table: the latter first when no column of the table has the domain.
An update writes the declared values alone, so for a column of the table its error says to declare a value of the column in every row.

### A cycle without a deferrable foreign key

```text
kortopi: tables a.a and a.b reference each other through foreign keys that are not deferrable, "a_b" of a.a and "b_a" of a.b, and tables a.a and a.b have rows to write, so their rows can need each other in turn, which no order of these tables can serve: declare one of these foreign keys DEFERRABLE
```

The apply does not look at the rows to see whether they need each other in turn: rows that some order could write are refused too.
The keys of the error are keys that PostgreSQL enforces: a foreign key `NOT ENFORCED` closes no cycle ([Foreign keys and cycles](#foreign-keys-and-cycles)).
A key that a declared partition holds through its partitioned table is named once, by the partitioned table, which defines it, with the partitions whose rows it checks. PostgreSQL refuses `ALTER TABLE ... ALTER CONSTRAINT` on the copy of the key that the partition holds, and on the partitioned table it makes the key `DEFERRABLE` for every partition:

```text
kortopi: tables app.rates_low and app.regions reference each other through foreign keys that are not deferrable, "rates_region_id_fkey" of app.rates (for the rows of app.rates_low) and "regions_rate_id_fkey" of app.regions, and tables app.rates_low and app.regions have rows to write, so their rows can need each other in turn, which no order of these tables can serve: declare one of these foreign keys DEFERRABLE
kortopi: tables app.nodes_1 and app.nodes_2 reference each other through a foreign key that is not deferrable, "nodes_parent_id_fkey" of app.nodes (for the rows of app.nodes_1 and app.nodes_2), and tables app.nodes_1 and app.nodes_2 have rows to write, so their rows can need each other in turn, which no order of these tables can serve: declare this foreign key DEFERRABLE
```

The second is a partitioned table that references itself, by a key that does not keep its partitions apart.

### A deferred foreign key that fails at the commit

```text
kortopi: run the constraints deferred to the commit: insert or update on table "t" violates foreign key constraint "t_p_fkey" (detail: Key (p)=(9) is not present in table "p".) (constraint: t_p_fkey): a foreign key deferred to the commit failed when the apply checked it after every write: a row refers to a row that does not exist, or a row that the apply deleted is still referenced: declare the referenced row, or keep in the declaration a row that other rows reference
kortopi: nothing was changed
```

Every apply that writes runs the constraints that wait for the commit after its last write, before its checks and the moves of the sequences, as the commit would ([The counts of the transaction](#the-counts-of-the-transaction)), so a deferred foreign key that fails stops it there, and no sequence has moved.
A constraint that a constraint trigger defers again, with `SET CONSTRAINTS ... DEFERRED`, is left to the commit, and can still fail there:

```text
kortopi: commit: insert or update on table "x" violates foreign key constraint "x_y" (detail: ...) (constraint: x_y): a deferred foreign key failed at the commit: a row refers to a row that does not exist, or a deleted row is still referenced
kortopi: nothing was changed
```

The apply then reads the table that the key references, as after a write that a key refused ([A row that refers to a row that does not exist](#a-row-that-refers-to-a-row-that-does-not-exist)): no commit runs any more, so an interrupt ends that read too, and the error of the commit stays.

### A constraint of the same name

```text
kortopi: foreign key "link" of table app.x cannot be deferred: table app.other has a constraint of the same name in schema "app" that is not DEFERRABLE, and SET CONSTRAINTS names a constraint by its schema and name only: rename one of the two constraints
```

A key that a declared partition holds through its partitioned table is named, and looked for, in the schema of the partitioned table: `foreign key "rates_region_id_fkey" of table app.rates (for the rows of app.rates_low) cannot be deferred: ...`.

`SET CONSTRAINTS` needs `USAGE` on that schema, which the apply checks before the first write:

```text
kortopi: foreign key "rates_region_id_fkey" of table hidden.rates (for the rows of app.rates_low) cannot be deferred: SET CONSTRAINTS names it in schema "hidden", of the table that defines it, and the role "deployer" may not use that schema: grant the role USAGE on schema "hidden"
kortopi: nothing was changed
```

### A key made enforced during the apply

```text
kortopi: another session made foreign key "teams_lead_id_fkey" of table app.teams, which references table app.members, enforced after the apply began, or replaced it with a key of the same name that PostgreSQL enforces, and the apply planned its writes without the key, which its snapshot shows NOT ENFORCED: run the apply again, and make schema changes before a run of kortopi, not during one: insert into table app.teams: insert or update on table "teams" violates foreign key constraint "teams_lead_id_fkey" (detail: Key (lead_id)=(10) is not present in table "members".) (constraint: teams_lead_id_fkey)
kortopi: nothing was changed
```

A foreign key that the snapshot of the apply shows `NOT ENFORCED` refused a write, the check of the constraints deferred to the commit, or the commit: another session made it enforced after the snapshot, so the apply ordered its writes without it ([Foreign keys and cycles](#foreign-keys-and-cycles)).
The declaration need not be wrong, so the error gives no advice to change it: run the apply again, which orders the tables by the key, or reports the cycle that it closes.
When another session also rewrote the table that the key references, the error names that too, after `NOT ENFORCED`.

### A concurrent change

```text
kortopi: update table app.t: could not serialize access due to concurrent update: another transaction changed the rows while the apply ran, so nothing was written: run the apply again
```

The apply reads in one snapshot, at the isolation level `REPEATABLE READ`, and its update or deletion of a row fails when another transaction updated or deleted the row and committed after that snapshot: in any column, also one that the declaration does not name, and also with the value that the row held.
A transaction that only locks the row, as `SELECT ... FOR UPDATE` does, or that rolls its change back, makes the apply wait, not fail, and a change of a row that the apply does not write does neither.
An application that keeps updating the rows that an apply changes fails every such apply: apply while the application pauses those writes.

A deadlock says so, and the lines of its detail stay on one line:

```text
kortopi: update table m.status: deadlock detected (detail: Process 6365 waits for ShareLock on transaction 1394; blocked by process 6364. Process 6364 waits for ShareLock on transaction 1395; blocked by process 6365.) (hint: See server log for query details.): the apply and another transaction waited for each other's locks, directly or through other transactions, a deadlock, which PostgreSQL broke by ending the apply, so nothing was written: run the apply again
```

A row to insert whose key the table holds when the insert runs fails on the match key:

```text
kortopi: insert into table s.ucode: duplicate key value violates unique constraint "ucode_pkey" (detail: Key (code)=(ABC) already exists.) (constraint: ucode_pkey): another transaction inserted a row with the key of a row to insert after the apply read table s.ucode, or a trigger of the insert changed the key of a row to insert to the key of a row that the table holds, so nothing was written: run the apply again, and if it fails again, check the triggers of table s.ucode
```

The apply inserts the declared rows whose keys the table lacked in its snapshot, so the row with the key came after the snapshot, or a trigger gave it the key.
After the failure, the apply reads whether the table, or a partition of it, has a trigger of the insert. Without one, the error names another transaction alone:

```text
kortopi: insert into table app.t: duplicate key value violates unique constraint "t_pkey" (detail: Key (id)=(2) already exists.) (constraint: t_pkey): another transaction inserted a row with the key of a row to insert after the apply read table app.t, so nothing was written: run the apply again
```

A row of another transaction is in the snapshot of the next apply, which then finds nothing to insert.
The insert fails so on the unique index of the match key, which the apply checks right before the insert: when another session dropped or replaced it, the apply stops at the check instead ([A match key that another session dropped or replaced](#a-match-key-that-another-session-dropped-or-replaced)).
A trigger comes back every time: above, a trigger `BEFORE INSERT` writes the code `abc` in capitals, so the insert of the declared `abc` meets the stored `ABC`.
Declare the key as the table stores it, `ABC`.

### A match key that another session dropped or replaced

```text
kortopi: insert into table app.labels: the table has no valid unique index on the columns of its match key ("code") any more: another session dropped or replaced its primary key after the apply began, which the catalogs that the apply read still show, so nothing would keep the insert from writing a row with the key of a row that the table holds: run the apply again, and make schema changes before a run of kortopi, not during one
kortopi: nothing was changed
```

The apply reads the keys of each table from its snapshot, and holds no lock on the table until it reads its rows.
Another session dropped the primary key in between, or replaced it, and committed, while the snapshot still shows the key.
Without a unique index on the columns of the match key, nothing would keep the insert from writing a declared row beside a row with the same key that the other session wrote after the snapshot, and the apply would commit two rows with one key.

So right before each insert, the apply has PostgreSQL plan the insert with the match key as the arbiter of a conflict: `EXPLAIN` of the insert with `ON CONFLICT` on the columns of the key.
PostgreSQL plans it from the newest catalogs, and only when the table has a unique index that is valid, not partial, holds no expression, and has exactly the columns of the key.
Each column of the conflict names the collation and the operator class of the index of the key, as the snapshot shows it, so the index must compare the column in the same way: a unique index of `"C"` on a column of a nondeterministic collation keeps `b` and `B` apart, which the plan matches as one key, and does not pass.
`EXPLAIN` runs nothing: it writes no row and fires no trigger.
It needs the privileges of the insert, and `SELECT` on the columns of the key, which the plan read already.

The apply stops when the key is gone, when another session replaced it with a partial unique index, with a unique index on other columns, or with one of another collation or operator class, and when its index is not valid.
`DROP INDEX CONCURRENTLY` makes the index not valid before it waits for the apply, which stops then although the index still refuses a row with a key that the table holds.
A unique index on the same columns, with the same collations and operator classes, passes, whatever its name, and the insert then fails on a row with a key that the table holds.
The apply looks the name of that index up among the keys of its snapshot: under the name of the key, the error is the one of another transaction in [A concurrent change](#a-concurrent-change), and under another name, the apply takes the index for a unique key other than the match key, and the error is the one of [A value of another unique key](#a-value-of-another-unique-key).
The error says `unique key` for a match key that `key` names, and the apply changes nothing: run it again, and it plans with the keys that the table has then.

A key that the transaction of the apply dropped or replaced itself is missing from what the transaction reads too, and the error names the transaction: a trigger or a rule of an earlier write of the apply, or an event trigger on DDL commands, which the temporary tables of the apply fire:

```text
kortopi: insert into table app.labels: the table has no valid unique index on the columns of its match key ("code") any more: a trigger, a rule, or an event trigger dropped or replaced its primary key while the apply ran, so nothing would keep the insert from writing a row with the key of a row that the table holds: find what drops or replaces the primary key of table app.labels, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
kortopi: nothing was changed
```

Such a change comes back in every apply. Find it, and make the schema change in a statement of its own.

Any other error of the check is the error of the insert, which meets it too, such as a wait for a lock that ends at `--lock-timeout`.
The check is part of the insert of an apply alone: updates and deletions act on rows that the snapshot shows, a plan writes nothing, and the plan as SQL checks nothing ([kortopi plan](plan.md#what-the-script-does-not-do)).
PostgreSQL refuses `ON CONFLICT` on a table with a rule `ON UPDATE`, in any state, and on a table that `user_catalog_table` marks, so the apply checks no key there ([Known limits](#known-limits)).
Nor does it check a match key whose index is an exclusion index too, as that of a key `WITHOUT OVERLAPS` of PostgreSQL 18, which PostgreSQL does not take as the arbiter: the insert then runs as it did before the check.
On a table with such a key and another key that `key` names, the insert by the other key is checked.

### A difference that is left after the writes

```text
kortopi: data/o/label.csv: after the writes of the apply, table o.label still differs from the declaration in 1 row to update: ~ code=greeting  label: "hello world" -> "Hello World": declare each value as the table stores it after the writes, or leave its column out of data/o/label.csv, and give the column a value in on_insert of [tables."o.label"] in data/kortopi.toml if new rows need one
kortopi: the database did something else with the writes of the apply than the declaration says, so the apply stops before its commit: a trigger that changes the values that a write gives, skips a row, or writes rows of a declared table, the cascade or another action of a foreign key, or a rule created after the plan can do that
kortopi: nothing was changed
```

A trigger of `o.label` writes every label in lower case, so the table holds `hello world` where the declaration says `Hello World`, and the check before the commit stops the apply ([The check before the commit](#the-check-before-the-commit)).
Declare the value as the table stores it, `hello world`, or leave the column out of the file.
A line for each table shows its rows as a plan does, a changed column as stored value -> declared value, up to five rows with the number of the others.
When a write found fewer rows than the plan shows, the last line names it, which points at the table where it happened. The last line then ends so:

```text
..., and the updates that found fewer rows to update than the plan shows are the place to look first: the update of table b.y wrote 0 rows, and the plan has 1
```

A row that the writes add to a table of mode `sync` is left as a row to delete. With `--allow-delete`, the line of the table lists it, with the advice to declare it, or to give the table mode `upsert`, which deletes no row. Without `--allow-delete`, the rows to delete are counted, and a table that holds more or fewer of them than the run leaves out gets a line of its own:

```text
kortopi: data/app/t.csv: after the writes of the apply, table app.t holds 2 rows that the declaration lacks, 1 more than the plan shows to delete, which an apply without --allow-delete leaves in place: - id=9 and - id=10: the writes added rows that the declaration lacks: declare the rows that the writes add to the table, or give the table mode upsert in [tables."app.t"] of data/kortopi.toml, which deletes no row
kortopi: data/app/t.csv: after the writes of the apply, table app.t holds 0 rows that the declaration lacks, 1 fewer than the plan shows to delete, which an apply without --allow-delete leaves in place, so the writes deleted rows of the table or moved them out of it, as a change of a partition key does, which such an apply never does: change the trigger, the rule, or the foreign key that deletes or moves rows of table app.t while the apply writes, delete those rows first, in an apply with --allow-delete whose declaration changes nothing else, or, when the rows should move, make the change that moves them first, with a statement of your own
```

A row that a cascade moves to another partition leaves a declared partition, as a change of `currency_iso` moves a row of `sales.price_a` to `sales.price_b`, and counts as a row that the writes took away.

### Rows that the writes delete or add where the deletions are left out

```text
kortopi: data/app/t.csv: after the writes of the apply, table app.t holds as many rows that the declaration lacks as the plan shows, but the transaction deleted 1 row of the table and inserted 1 row into it, by the counts of the database, and the plan inserts 0: an apply without --allow-delete deletes no row of a table of mode sync and inserts into it only the rows that its plan shows, so a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger deleted or inserted rows of the table, and the apply stops before its commit: find what deletes or inserts rows of table app.t, among the triggers, the rules, and the event triggers that the plan names, and change it, or give the table mode upsert in [tables."app.t"] of data/kortopi.toml, which leaves the rows that the declaration lacks to other writes
kortopi: nothing was changed
```

A trigger of the update of `app.t` deleted its row `id=9`, which the declaration lacks and the apply leaves in place, and inserted a row `id=10`.
The table holds one row that the declaration lacks, as the plan shows, so the number alone would pass, but the counts of the transaction show the row deleted and the row inserted ([The check before the commit](#the-check-before-the-commit)).
Without a name in `allow_unplanned_changes`, the check of the counts stops on the deletion first, and says that naming the table does not help ([Deletions or updates beyond the plan](#deletions-or-updates-beyond-the-plan)); with the name, this check stops the apply all the same.
Change the trigger, or give the table mode `upsert`, which keeps no count of the rows that the declaration lacks.

### A write that writes other rows than its pick took

```text
kortopi: the insert into table app.t inserted 2 rows, but its pick took 3 rows: a trigger BEFORE INSERT that returns NULL, a policy of row-level security, or a rule created after the plan changed what the statement did, and an apply writes exactly the rows that it picks, so it stops: change the trigger, the policy, or the rule of table app.t, or leave the table out of the declaration
kortopi: nothing was changed
```

A trigger `BEFORE INSERT` returned `NULL` for one row, so the statement did not insert it. The trigger may have inserted the row itself, which an apply cannot tell from a row that something else wrote.
An update and a deletion get the same error for a trigger `BEFORE UPDATE` and `BEFORE DELETE`.

### An insert that finds other rows to insert than the plan shows

```text
kortopi: the insert into table m.plan_features found 0 rows to insert, but the plan has 1: another write of the apply had written declared rows of the table before the insert, and the comparison before the commit cannot tell whether they hold the values that the insert would give, since the insert gives its rows values of on_insert, which the comparison does not read, so the apply stops: change the trigger or the rule that writes rows of table m.plan_features while the apply writes, or, where an action ON UPDATE of a foreign key wrote them by changing a column of the match key, change the referenced key with an UPDATE of your own before the apply, which the action follows, or leave the table out of the declaration
kortopi: nothing was changed
```

A trigger of the insert of `m.plans` inserted the declared row of `m.plan_features` before the insert of the apply, which gives the row a value of `on_insert`.
The insert picks the declared rows whose match key the table lacks when it runs, so it leaves that row out.
In a table of mode `sync` or `upsert` without values of `on_insert`, the insert goes on: the check before the commit compares every declared value of the row, and a line after the commit says that the row was there already ([The counts of the writes](#the-counts-of-the-writes)).
With values of `on_insert`, or in mode `insert`, whose stored values beyond the key the comparison does not read either, the check before the commit cannot tell what the other write gave, so the apply stops.
Change the trigger or the rule, or leave the table out of the declaration.
The cascade of a foreign key `ON UPDATE CASCADE` into a column of the match key does the same: the plan shows the row with the new key as a row to insert, and the cascade writes it first. Change the referenced key with an `UPDATE` of your own before the apply, which the cascade follows, so that the plan finds the row as declared.
An insert that finds more rows to insert than the plan shows found declared rows that another write deleted after the plan:

```text
kortopi: the insert into table app.t found 2 rows to insert, but the plan has 1: another write of the apply deleted declared rows of the table after the plan, through a trigger or a rule, and an apply writes only the rows that its plan shows, so it stops: change the trigger or the rule that deletes rows of table app.t while the apply writes other tables
```

### An update that finds more rows to update than the plan shows

```text
kortopi: the update of table b.y found 2 rows that differ from the declaration, but the plan has 1: another write of the apply changed declared rows of the table after the plan, through a trigger of this table or of another, or a cascade or another action of a foreign key, and an apply writes only the rows that its plan shows, so it stops: declare the values that those writes give, or change the trigger or the foreign key
kortopi: nothing was changed
```

A trigger of another declared table, which the apply wrote first, set a declared row of `b.y` to other values than the declaration holds, so the update of `b.y` found that row too, besides the row that the plan shows.
kortopi does not write it back, because no plan showed it. When the plan has no row to update in `b.y`, no update runs, and the check before the commit stops the apply on the same row instead.
Declare the values that the trigger writes, or change the trigger.

### A deletion that finds other rows to delete than the plan shows

A deletion that finds fewer rows to delete than the plan shows goes on: another write of the apply, such as a trigger of an update, took the rows first, and the check of the counts holds what it did ([The counts of the transaction](#the-counts-of-the-transaction)).
In a declared partition, it stops, since the counts of the tree cannot tell a row that another write deleted from one that an update moved to another partition:

```text
kortopi: the deletion from table app.t_eu found 0 rows to delete, but the plan has 1: another write of the apply had deleted rows that the plan deletes before the deletion, or moved them to another partition, through a trigger, a rule, an event trigger, or an action of a foreign key, and the table is a partition, whose counts cannot tell a row that another write deleted from one that an update moved to another partition, so the apply stops: delete those rows first, in an apply with --allow-delete whose declaration changes nothing else, or find what deletes or moves them, among the triggers, the rules, and the event triggers that the plan names, and change it
kortopi: nothing was changed
```

A deletion that finds more rows to delete found rows that the declaration lacks and that another write added after the plan:

```text
kortopi: the deletion from table app.t found 2 rows to delete, but the plan has 1: another write of the apply added rows that the declaration lacks to the table after the plan, through a trigger, a rule, or the action of a foreign key, and an apply deletes only the rows that its plan shows, so it stops: declare the rows that those writes add, or change the trigger, the rule, or the foreign key that adds them
```

### Deletions or updates beyond the plan

```text
kortopi: table shop.category_labels: the database counted 2 deletions in the transaction of the apply, and the plan has 0
kortopi: table shop.totals: the database counted 1 update in the transaction of the apply, and the plan has 0
kortopi: the database deleted or updated rows beyond the plan, so the apply stops before its commit: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger does that, or an action ON UPDATE of a foreign key: find what changes these tables, among the triggers, the rules, and the event triggers that the plan names, and change it, or, if it changes them on purpose, name them in allow_unplanned_changes of data/kortopi.toml, as allow_unplanned_changes = ["shop.category_labels", "shop.totals"]
kortopi: nothing was changed
```

A trigger `AFTER DELETE` of `shop.categories` deleted the labels of the category and took 1 off a count of `shop.totals`, which the plan does not show ([The counts of the transaction](#the-counts-of-the-transaction)).
The same error comes from a trigger of an insert or an update, with or without `--allow-delete`.
One error names every table whose counts break their bounds, a line for each, in the order of their schemas and names, and a last line with the causes and the step.
The trigger, the rule, or the event trigger that changed a table can belong to another table, so the step points at the ones that the plan names ([kortopi plan](plan.md#the-triggers-that-a-run-can-fire)).
The counts are counts, not rows: they hold what a block of a trigger rolled back, and count a row that moves to another partition as a deletion and an insertion.
The words `or an action ON UPDATE of a foreign key` come where the database counted updates beyond the plan, or where a line names a foreign key whose action reaches rows that the plan deletes.

A line gives the numbers of the plan as the bound reads them: `and the plan has 2` for the deletions, and `and the plan allows from 2 to 4` for updates that the actions of the foreign keys can make or not.
Where a foreign key with an action `ON UPDATE` can make the updates, the line names it:

```text
kortopi: table sales.price: the database counted 1 update in the transaction of the apply, which foreign key "price_currency_iso_fkey" (ON UPDATE CASCADE) can make, and the plan has 0
```

Where a line names a foreign key, the last line gives the step for it after `and change it`: `or, where an action ON UPDATE of a foreign key that a line names made the updates, change the referenced key with an UPDATE of your own before the apply, which the action follows`.

A tree within its bounds whose check of the versions finds a write gets a line of another form ([The counts of the transaction](#the-counts-of-the-transaction)). A saved row that the transaction deleted or updated:

```text
kortopi: table app.b: the transaction of the apply deleted or updated 1 row that the plan does not show, within the updates that foreign keys "b_first_fkey" (ON UPDATE CASCADE) and "b_second_fkey" (ON UPDATE CASCADE) can make: the database counted 2 updates, and the plan allows from 0 to 2
```

A trigger wrote row 99 of `app.b`, which the plan does not show, in the room that the actions of the two keys left, as where a trigger before the first action writes the column of the second key, which then finds no row. The bounds hold, so the line says what the check found, and names the keys whose allowance left the room. An update or a deletion that the database counted outside the scanned part of the tree, where the plan shows no row, names each relation, with the same counts and bounds:

```text
kortopi: table app.b: the database counted 1 update in partition app.b_two in the transaction of the apply, where the plan shows no row, within the updates that foreign keys "b_one_first_fkey" (ON UPDATE CASCADE) and "b_one_second_fkey" (ON UPDATE CASCADE) can make: the database counted 2 updates, and the plan allows from 0 to 2
```

The declaration named the partition `app.b_one`, whose keys left the room, and a trigger wrote a row of the partition `app.b_two`, which it does not name. The counts hold a write that a block of a trigger rolled back too, so such a write stops the apply as well. For several relations, the line names each, in the order of their names, as `1 deletion in partition app.b_three, and 2 updates and 1 deletion in partition app.b_two`. Its last line is that of written rows. A rewrite of a relation of the tree after the first write, a change of its partitions after the first write, and a write in the declared tables before it, have lines of their own:

```text
kortopi: table e.r: the transaction of the apply rewrote the table after its first write, as CLUSTER, TRUNCATE, ALTER TABLE ... SET TABLESPACE, and an ALTER TABLE that changes the type of a column can, so the apply cannot tell whether it changed rows that the plan does not show
kortopi: table app.b: the transaction of the apply attached, detached, created, or dropped a partition in the tree of the table after its first write, so the apply cannot tell whether it changed rows that the plan does not show
kortopi: table app.c: the database counted 1 update in the transaction of the apply before its first write, which an event trigger that fires for a temporary table of the apply can make, also in a block that it rolls back, so the apply cannot tell which rows were written
```

The line of a rewrite of a partitioned table says `rewrote the table, or a partition of it,`. A tree gets one such line: for a write before the first write where the save counted one, else for a change of its partitions, else for a rewrite, else for the rows, else for the writes outside the scanned part, else for a partition that another session attached or created. The last line names the causes, with `or an action ON UPDATE of a foreign key` where a line names keys, and the example of the setting names the table: naming it leaves its tree out of the check, and lets the writes through within the bounds.
These three lines cannot tell whether a row changed, so the last line does not say that the database deleted or updated rows beyond the plan, and a line of a rewrite or of a change of the partitions adds a step:

```text
kortopi: the transaction of the apply changed the table in a way that keeps the apply from telling whether it deleted or updated rows that the plan does not show, so the apply stops before its commit: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger does that: find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it, or run the command that rewrites the table before or after the apply, rather than in its transaction, or, if it changes the table on purpose, name it in allow_unplanned_changes of data/kortopi.toml, as allow_unplanned_changes = ["e.r"]
```

Beside lines of other kinds, the last line says first what they hold, and then adds these, as for one such table, and `other tables` for more:

```text
the database deleted or updated rows beyond the plan, and the transaction of the apply changed another table in a way that keeps the apply from telling whether it deleted or updated rows that the plan does not show
```

A partition that another session attached to the tree or created in it during or after the first write of the apply has a line of its own, and the last line advises running the apply again, not naming the table, since the next apply saves the rows of the partition:

```text
kortopi: table app.b: another session attached or created a partition in the tree of the table during or after the first write of the apply, so the apply cannot tell whether its transaction changed rows of that partition
kortopi: another session attached or created a partition in the tree of the table during or after the first write of the apply, so the apply stops before its commit: run the apply again, and make schema changes before an apply, not while it runs
```

For several such tables, the last line says `partitions in the trees of these tables`. Beside lines of other kinds, it adds `and another session attached or created a partition in the tree of another table during or after the first write of the apply` after what they hold, or `partitions in the trees of other tables` for several, and gives their steps.

The read finds each declared table whose rows it checks by its name. Where the transaction renamed, moved, or dropped such a table after the first write, as an event trigger can, or it or another session renamed the schema of the table, the read fails, and its error says so. Where the apply checks several tables, the error names every one of them, as `one of them`, since the error of PostgreSQL does not tell which:

```text
kortopi: read the rows that the plan does not show and the transaction of the apply wrote: relation "app.b" does not exist: the read finds table app.b, a table whose rows the apply checks, by its name, and the transaction of the apply renamed the table, moved it to another schema, or dropped it after its first write, as a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger can, or it or another session renamed the schema of the table, so nothing was written: find what renames, moves, or drops table app.b, or renames schema app, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
```

Where another table then took the name, the read finds that table, and the apply stops with the same advice, after `the name app.b finds another table than the one whose rows the save read`. The read finds the table at the top of the tree by its name only where it reads the tree through that table, for the effect of the deletions.

An error of a resource of the server in the save or in the read, of SQLSTATE class 53, as where the read writes more temporary files than `temp_file_limit` allows, says what the statement holds, a row for each row of the declared tables that the plan does not show. It comes back in the next apply, so the error advises giving the server what the message names, or naming the table at the top of the tree in `allow_unplanned_changes`, which leaves its tree out of the check: raising the limit that the message names, freeing disk space for a full disk, and, for a lack of memory, raising the setting that the hint names, as `max_locks_per_transaction`, or else giving the server more memory. Where the read of several trees fails so, the error names the tables of the large trees among them. The read of a declared partitioned table:

```text
kortopi: read the rows that the plan does not show and the transaction of the apply wrote: temporary file size exceeds "temp_file_limit" (0kB): it reads table app.b with the saved rows, a row for each row of the table that the plan does not show, for the check of those rows, so the room that it needs on the server grows with the table: raise the limit that the message names, or name the table in allow_unplanned_changes of data/kortopi.toml, which leaves its tree out of the check
```

Any other error of the save or of the read that has no advice of its own, as where the transaction put a view under the name of a declared table, or another session attached a foreign table below a declared partitioned table, whose server the statement then reaches, says what the statement reads. It cannot tell a change of the transaction from one of another session, so it advises running the apply again, whose plan stops on such a foreign table before any write, and, if the apply stops again, finding what changes the tables, or naming the table at the top of the tree in `allow_unplanned_changes`. For a view under the name of the declared partition `app.b_old`, beside the declared partition `app.b_one`:

```text
kortopi: read the rows that the plan does not show and the transaction of the apply wrote: column u.tableoid does not exist: it reads the tables app.b_old and app.b_one, by their names, for the check of the rows that the plan does not show, and the transaction of the apply or another session can have changed one of the tables or its partitions since the apply began: run the apply again, and make schema changes before an apply, not while it runs; if it stops again, find what changes one of the tables app.b_old and app.b_one or their partitions, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it, or name table app.b in allow_unplanned_changes of data/kortopi.toml, which leaves its tree out of the check
```

Counts below the bound have words of their own, which name the causes that are left, and the last line then says that the database counted fewer, or other, deletions or updates than the plan has. For a table of the setting, the line adds that the setting allows more, not fewer:

```text
kortopi: table shop.items: the database counted 0 deletions in the transaction of the apply, fewer than the plan has, as when an update changes the key of a row that the plan deletes, or a TRUNCATE takes it, which the database does not count, and the plan has 1, and allow_unplanned_changes of data/kortopi.toml names the table, which allows more deletions and updates than the plan has, not fewer
kortopi: the database counted fewer deletions or updates than the plan has, so the apply stops before its commit: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger does that: find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it
```

A line whose deletions and updates are both below the plan names both causes in one phrase: `fewer than the plan has, as when an update changes the key of a row that the plan deletes, or a TRUNCATE takes rows that the plan deletes or updates, which the database does not count`.
Where a foreign key with an action `ON UPDATE` reaches rows that the plan deletes, its update can change the key of such a row, and the deletion then misses it: the line names the key, as in `and foreign key "price_currency_iso_fkey" (ON UPDATE CASCADE) can make such an update`, and the last line names the action among the causes and gives the step for the key.

The example of the setting in the last line names only the tables that naming lets through ([Tables that may change beyond the plan](#tables-that-may-change-beyond-the-plan)).
A declared table of mode `sync` with deletions beyond the plan is not among them: such a deletion takes a declared row, or a row that the apply leaves in place, and the comparison before the commit, or the check of the rows left in place, stops the apply all the same. Its line says so, and says what helps:

```text
kortopi: table app.t: the database counted 1 deletion in the transaction of the apply, and the plan has 0, and naming the table does not help, since the row is declared or left in place: remove from the declaration the rows that the trigger deletes, or, where it deletes rows that the apply leaves in place, apply with --allow-delete, or change the trigger
```

The words `or left in place` and the step of `--allow-delete` come where the apply leaves rows to delete of the table in place, as without `--allow-delete`: with the flag, the deletion of the plan finds such a row gone, and goes on. Elsewhere, the row is declared, and the line ends `since the row is declared: remove from the declaration the rows that the trigger deletes, or change the trigger`.

A table whose rows an update can move between partitions is held to the plan, named or not, and its line counts `updates or moves to another partition` and says why naming it does not help. A table whose name holds a dot gets the words `and allow_unplanned_changes cannot name the table, since its name holds a dot`.

### The deletions reach other rows after the inserts and updates

```text
kortopi: data/m/item.csv: after the inserts and updates of the apply, the declared row of table m.item references a row that the deletions remove, through foreign key "item_bucket_id_fkey" (bucket_id) to table t.bucket, so ON DELETE CASCADE would delete it too, which the plan did not count: id=1 references id=7 (a row that ON DELETE CASCADE deletes): the apply wrote the reference through a default of a column, a value of on_insert, a trigger, or a rule created after the plan, which the plan cannot see: declare the columns of the foreign key with a row that stays, or delete the rows in a run of their own
kortopi: nothing was changed
```

The row to insert got its reference from a default of its column, which the declaration does not show.
Declare the column with a row that stays, or delete the rows in a run of their own, before the declaration gains the new row.
When the second walk counts other rows than the plan, the error names the first foreign key that differs, with both counts:

```text
kortopi: after the inserts and updates, the deletion of rows of z.parent reaches 3 rows of b.orders through foreign key "orders_parent", ON DELETE CASCADE, at level 1, and the plan counted 2: a row that this apply wrote through a default of a column, a value of on_insert, a trigger, or a rule created after the plan is now reached, or another transaction changed the rows: declare the rows so that the deletions do not reach them, or delete the rows in a run of their own, and apply again
```

### The schema changed while the apply ran

```text
kortopi: another session changed the schema while the apply ran: it added or renamed foreign key "orders_next_plan_code_fkey" of table app.orders, which references table app.plans, after the apply began, so the deletions may have done other than the plan shows: the apply stops before its commit, and nothing was changed: run the apply again, and make schema changes before an apply, not while it runs
kortopi: nothing was changed
```

Another session added the foreign key after the snapshot of the apply, and before its deletions, so the plan did not show what it does, while PostgreSQL ran it with the deletions.
The error names the first change that the apply found among the foreign keys, the partitions, the triggers, the rules, and the deferrable unique keys, primary keys, and exclusion constraints of the tables that the deletions reach, and counts the others.
An attach or a detach of a partition comes before the objects that the partition brings or takes away, its own partitions among them, which are counted, not named.
The apply compares these objects by their names, so one that another session renamed shows as one that it dropped and one that it added: the error says `added or renamed`, `created or renamed`, or `dropped or renamed`.
A deferrable unique key, primary key, or exclusion constraint is named as a constraint, by its own name, not by the triggers that check it.
Run the apply again once the schema change has committed: the next apply plans with the new schema.

A change of these objects that the transaction of the apply made itself, through a trigger, a rule, or a constraint trigger of its writes, or an event trigger that the temporary table of a write fires, stops the apply before this comparison, with an error that names it as the change of the transaction:

```text
kortopi: the transaction of the apply changed the schema of the tables that the deletions reach: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger dropped trigger "plans_once" of table app.plans while the apply ran, so the deletions may have done other than the plan shows: the apply stops before its commit, and nothing was changed: find what drops trigger "plans_once" of table app.plans, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
kortopi: nothing was changed
```

The apply reads these objects in its transaction before its first write, and again after its deletions. Both reads see the snapshot of the apply and what its own transaction changed since, so an object that differs between them is one that the transaction changed, also through a trigger of an insert or an update of the apply.
The error names the change as it was made, such as `dropped trigger`, `created rule`, `added foreign key`, `renamed trigger "orders_audit" of table app.orders to "orders_audit_old"`, `disabled trigger`, or `enabled trigger ... for other values of session_replication_role` for `ENABLE ALWAYS` or `ENABLE REPLICA`, and counts the others, as `, and made 2 more changes to that schema` after `while the apply ran`.
It cannot name the trigger that made the change: look for it among the triggers, the rules, and the constraint triggers of the tables that the deletions reach and of other tables, and among the event triggers on DDL commands.
Make such a change in a statement of its own, before or after the apply.

Where another session changed an object after the apply began, and the transaction then changed it again, the apply cannot tell what either did, and the error names both:

```text
kortopi: another session changed trigger "orders_audit" of table app.orders after the apply began, and a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger changed it again in the transaction of the apply, so the apply cannot tell what either did to it: the apply stops before its commit, and nothing was changed: run the apply again, and make schema changes before an apply, not while it runs; if it stops again, find what changes trigger "orders_audit" of table app.orders, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
kortopi: nothing was changed
```

A change of another session does not come back in the next apply, and a change of a trigger does: if the apply stops again, the trigger is the cause.
A change that another session made alone keeps the error above, and where another session changes one object and the transaction another, the error names the change of the transaction.

What a trigger of the apply does in the transaction of the apply to a relation that the deletions can reach, or to a declared table, stops the apply before the comparison of the schema, when it takes the relation away, gives it another name or another place in a tree of partitions, or takes a lock in `ACCESS EXCLUSIVE` mode on it.
These relations are the tables of the walk, one with rows to delete or the referencing table of a foreign key that the walk met, every relation of the trees of partitions that hold them, from the partitioned table at the top down, also the partitions that the deletions do not touch, every table and materialized view of `allow_unplanned_changes`, and every declared table, with their partitions.
A partition pending detach ([A schema change during a run](plan.md#a-schema-change-during-a-run)) is a partition of its tree here, as the catalogs hold it. Beside a table of the walk that is itself a partition, such as a declared partition with rows to delete, or below a table of `allow_unplanned_changes` that is neither declared nor of the walk, the run reads no table that it is a partition of, so it does not stop on it, and the apply runs; a trigger that finishes its detach with `ALTER TABLE ... DETACH PARTITION ... FINALIZE` stops the apply as a detach does.
The apply reads them in its transaction before its first deletion, with the locks in `ACCESS EXCLUSIVE` mode that the transaction holds, and again after its deletions, once the constraints deferred to the commit have run.
Its snapshot shows the catalogs as they were when the apply began, with what its own transaction changed since, so a relation that is gone from the transaction, or that it detached or attached, is one that the transaction changed itself, whether or not it had written it, and the error says so:

```text
kortopi: table app.orders, whose schema decides what the deletions do, is gone from the transaction of the apply: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger dropped it while the apply ran, so nothing was written: find what drops table app.orders, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
kortopi: nothing was changed
```

```text
kortopi: table app.orders_us, whose counts the apply reads after the deletions, is gone from the transaction of the apply: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger dropped it while the apply ran, so the apply cannot tell what the transaction did there, and nothing was written: find what drops table app.orders_us, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
kortopi: nothing was changed
```

```text
kortopi: table app.plans, whose schema decides what the deletions do, is named archive.plans in the transaction of the apply: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger moved it to another schema while the apply ran, so nothing was written: find what moves table app.plans to another schema, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
kortopi: nothing was changed
```

```text
kortopi: table app.orders_us, whose counts the apply reads after the deletions, is no longer a partition of table app.orders in the transaction of the apply: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger detached it while the apply ran, so nothing was written: find what detaches table app.orders_us from table app.orders, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
kortopi: nothing was changed
```

```text
kortopi: table app.orders_asia is a partition of table app.orders in the transaction of the apply, which it was not before the first deletion: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger attached it, or created it as a partition, while the apply ran, so the commit would keep a partition of table app.orders that no plan showed, and nothing was written: find what attaches table app.orders_asia to table app.orders, or creates it, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
kortopi: nothing was changed
```

The words after the name say why the apply holds the relation: `whose schema decides what the deletions do` for a table of the walk or a partition below one, whose schema the comparison reads; `whose rows the apply compares with the declaration after the deletions` for any other declared table or a partition below one, which the check before the commit reads by its name; and `whose counts the apply reads after the deletions` for any other relation, such as `app.orders_us`, another partition of the tree of the declared partition `app.orders_eu`, which a trigger of the deletion from `app.orders_eu` dropped.
The error calls a materialized view `materialized view`, not `table`.
A rename says `renamed it`, a move `moved it to another schema`, and both `renamed it and moved it to another schema`; a rename of the schema says `is named app2.orders` and `renamed schema app to app2`, and a table that a trigger detached from one partitioned table and attached to another says both.
A schema or a partitioned table that another session created after the apply began is not in the snapshot, but a trigger can move a relation into that schema, or attach a table to that partitioned table, or a table of that schema to a tree: the apply names them as PostgreSQL names them now, such as `is named staging.orders_us` or `table staging.orders_asia is a partition of table app.orders`, and stops in the same way.

A trigger that takes a lock in `ACCESS EXCLUSIVE` mode on such a relation stops the apply too, as `TRUNCATE`, `LOCK TABLE` without a mode, `REFRESH MATERIALIZED VIEW` without `CONCURRENTLY`, and most forms of `ALTER TABLE` do, such as `DROP COLUMN`, `ALTER COLUMN ... TYPE`, and `NO INHERIT`, which no count shows:

```text
kortopi: table app.orders_us, whose counts the apply reads after the deletions, is locked in ACCESS EXCLUSIVE mode by the transaction of the apply, which did not hold that lock before the first deletion: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger took it while the apply ran, as TRUNCATE, LOCK TABLE in its default mode, and many changes of the definition of a table do, so the apply cannot tell what the transaction did to the table, and nothing was written: find what truncates, changes, or locks table app.orders_us, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
kortopi: nothing was changed
```

kortopi takes no such lock on these relations itself, and PostgreSQL takes none for a deletion or an action of a foreign key, so the lock is one that the transaction took while the deletions ran, through a trigger, a rule, or a constraint trigger, or through an event trigger on DDL commands, which the temporary table that the apply creates for the rows of each deletion fires ([kortopi plan](plan.md#what-the-session-needs)).
So the errors name an event trigger among the causes, and their advice says to look among the event triggers on DDL commands too.
The apply reads the locks of its own session alone: a lock that another session holds is not seen, also where that session works for a trigger of the apply and commits with it, as a foreign table of `postgres_fdw` that points back to the same database does ([Known limits](#known-limits)).
A block of a trigger that rolls back, with `EXCEPTION`, gives up the locks that it took, and passes.
The lock cannot tell a change from a trigger that keeps every row, so `LOCK TABLE` without a mode, `ALTER TABLE ... ADD COLUMN`, and a drop of a table whose foreign key references the relation stop the apply all the same.
`CREATE INDEX`, `ANALYZE`, `GRANT`, and `LOCK TABLE` in a weaker mode take no such lock on the relation, and pass.
A lock on a table or a view that `allow_unplanned_changes` names, or on a partition of such a table, does not stop the apply, since a `TRUNCATE` or a refresh that a trigger makes there on purpose takes it too: the counts then stop the apply where they fall below those of the first deletion ([Rows that a trigger inserts where the deletions reach](#rows-that-a-trigger-inserts-where-the-deletions-reach)), but a change of the definition of such a table, such as `DROP COLUMN` or `ALTER COLUMN ... TYPE`, which no count shows, commits without a word ([Known limits](#known-limits)).
Nor does a lock that the transaction held before the first deletion, as a trigger of an insert of the apply can take it with `LOCK TABLE`, and a later change that takes the same lock is not seen then ([Known limits](#known-limits)).

A name can also change through another session: a row of the catalogs that the transaction writes, as a `GRANT` does, holds what another session committed after the snapshot of the apply, also a new name.
A rename takes a lock in `ACCESS EXCLUSIVE` mode on the relation, or on the schema, so a name that differs while the transaction holds no such lock is one that another session gave:

```text
kortopi: another session changed the schema while the apply ran: it renamed table app.orders_us to app.orders_us_x after the apply began, which the plan does not show: the apply stops before its commit, and nothing was changed: run the apply again, and make schema changes before an apply, not while it runs
kortopi: nothing was changed
```

Where another session changed the relation after the snapshot and the transaction holds that lock as well, either may have renamed it, and the error says that the apply cannot tell which:

```text
kortopi: table app.orders_us, whose counts the apply reads after the deletions, is named app.orders_us_x in the transaction of the apply, which holds a lock in ACCESS EXCLUSIVE mode on it, and another session changed the table after the apply began, so the apply cannot tell whether the other session renamed it, or a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger did, and nothing was written: run the apply again, and make schema changes before an apply, not while it runs; if it stops again, find what renames table app.orders_us, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
kortopi: nothing was changed
```

For a schema, the error says `which holds a lock in ACCESS EXCLUSIVE mode on its schema`, `another session changed the schema after the apply began`, and `renamed schema app to app2`.

A relation that is gone comes first, a partitioned table that is gone with its partitions is named alone, then a rename, a move, a detach, or an attach, then a new partition, then a change of an object that the transaction made, then a lock, then a name or an object that the apply cannot tell, and last a name that another session gave. A change of an object comes before a lock, since a change such as `DROP TRIGGER` takes that lock: a trigger that drops itself is named by its drop. Among several of one kind, the error names the first by schema and name, each by its name before the first deletion.
`--max-delete` changes nothing of this: the limit counts the rows of the plan, not those of a dropped partition, and the apply stops whatever the limit, also with `--max-delete 1` when the plan deletes one row.
A declared table with rows to delete that a trigger of an earlier deletion of the same apply renames, moves to another schema, or drops, or whose schema it renames, stops the apply where it picks the rows to delete of that table, by its name, before it deletes from that table. The apply reads the table again in the same round trip as the pick, and the error is the one of this check, such as:

```text
kortopi: table app.a, whose schema decides what the deletions do, is named app.a_old in the transaction of the apply: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger renamed it while the apply ran, so nothing was written: find what renames table app.a, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
kortopi: nothing was changed
```

Where that read finds the table with its name, as with only a lock in `ACCESS EXCLUSIVE` mode on it, or with a partition detached or attached, a pick that finds no relation keeps the error of PostgreSQL, such as `relation "public.gone" does not exist` from an event trigger that reads a table that does not exist: the name still finds the table, so neither the lock nor the change of the partitions explains it. Nothing is changed.
A relation outside these, such as a log of the deletions, may be dropped, renamed, moved, or emptied ([Known limits](#known-limits)).

A partition that `DETACH PARTITION ... CONCURRENTLY` began to detach stops the apply as well, since the checks of foreign keys leave it out at once, and a deletion that its rows should make fail succeeds:

```text
kortopi: another session changed the schema while the apply ran: it began to detach partition app.orders_1 of table app.orders after the apply began, so the deletions may have done other than the plan shows: the apply stops before its commit, and nothing was changed: run the apply again, and make schema changes before an apply, not while it runs
```

A constraint deferred to the commit that fails when the apply runs it, after its deletions, stops the apply as a write that fails does, with advice that holds once every write of the apply has run, its deletions among them:

```text
kortopi: run the constraints deferred to the commit: update or delete on table "plans" violates foreign key constraint "orders_plan_code_fkey" on table "orders" (detail: Key (code)=(legacy) is still referenced from table "orders".) (constraint: orders_plan_code_fkey): a foreign key deferred to the commit failed when the apply checked it after every write, its deletions among them: a row refers to a row that does not exist, or a row that the apply deleted is still referenced: declare the referenced row, or keep in the declaration a row that other rows reference
kortopi: nothing was changed
```

A unique key or a primary key says `two rows hold the same value of the key: change the declared value, or the row of the database that holds it`, an exclusion constraint `two rows conflict on it: change the declared values, or the row of the database that conflicts with them`, and a constraint trigger, which can raise any error, `check the constraint triggers of the tables that the apply writes, and what their functions read and write`.

The comparison reads the schema as it is now through a second connection, with the settings of the apply, to the address that its own connection reached. When that connection cannot be made, when its query fails, when a wait of it reaches its bound, or when it reaches another server or database than the apply, as a proxy or a connection pooler can send it, the apply stops too, before its commit, with an error that says so:

```text
kortopi: the check after the deletions, which reads the schema of the tables that they reach through a second connection, could not open it, so the apply stops, and nothing was changed: cannot connect to database "app" as user "deployer":
kortopi:   10.0.0.5:5432 (db.example.test): server error: FATAL: too many connections for role "deployer" (SQLSTATE 53300)
kortopi: nothing was changed
```

```text
kortopi: the check after the deletions reads the schema of the tables that they reach through a second connection, and its read waited 5s, the most that the check waits, for a lock on a system catalog, so the apply stops before its commit, and nothing was changed: another session holds such a lock, or waits for one behind the apply itself, as VACUUM FULL of a catalog waits for the lock of the apply on it: run the apply again once that session has ended: ERROR: canceling statement due to lock timeout (SQLSTATE 55P03)
kortopi: nothing was changed
```

The read of the second connection waits 5 seconds at most, or as long as `--lock-timeout` allows when that is shorter, and its connection and the start of its transaction 10 seconds at most together, or as long as `connect_timeout` allows when that is shorter: a session that waits for a lock on a system catalog behind the apply itself, which holds its locks until it ends, would otherwise make both wait for each other without end, which PostgreSQL cannot see, since the cycle goes through kortopi.
A connection that the bound ends says `could not open its second connection within 10s, the most that the check waits`, and that the server, or a connection pooler whose pool is full, did not accept a new connection in time.
A connection that took the whole bound says so, and that the start of its transaction was not sent.
A start of the transaction that the bound ends, after a connection that was made, as behind a connection pooler whose pool has no free server connection, says what the apply needs of the pool. An error message that did not come from PostgreSQL in answer to the start, as at the limit of a pooler on the wait for a server connection, says it only for the case that the error ended such a wait, as a pooler sends other errors too:

```text
kortopi: the check after the deletions could not open its second connection within 10s, the most that the check waits, so the apply stops before its commit, and nothing was changed: the connection was made, but the start of its transaction got no answer: behind a connection pooler, the start of a transaction waits for a server connection of the pool, and an apply that deletes rows needs two server connections of the pool at once, and one more for each apply that waits for it: give the pool enough server connections, or apply without deleting rows: begin the transaction of the check: timeout: context deadline exceeded
kortopi: nothing was changed
```

```text
kortopi: the check after the deletions could not start the transaction of its second connection, so the apply stops before its commit, and nothing was changed: if the error that follows ended a wait for a server connection of a connection pooler, an apply that deletes rows needs two server connections of the pool at once, and one more for each apply that waits for it: give the pool enough server connections, or apply without deleting rows: begin the transaction of the check: FATAL: query_wait_timeout (SQLSTATE 08P01): the error did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler: read it as an error of that thing, such as one of its limits on the time of a query or on the wait for a server connection of a pool
kortopi: nothing was changed
```

Another server or database says to connect kortopi to the server itself, with one host rather than a list of hosts, and not through a proxy or a connection pooler that may send a new connection to another server, or to apply without deleting rows.
These errors are those of the second connection, so they do not advise `--lock-timeout`, as an error of a wait of the apply itself does: the flag can only make the bound of the second connection shorter.

### Rows that the deletions did not delete, or other rows that they deleted

```text
kortopi: the deletions did not delete or change 1 row of table t.lines that the plan counted: another transaction deleted it or pointed it at another row while the apply ran, or a trigger BEFORE DELETE or BEFORE UPDATE that returns NULL or a rule of a table that the deletions reach kept it, so nothing was written: run the apply again, and if this happens again, check the triggers and the rules of table t.lines
```

The rows that the plan counted are checked by their identities, before the counts.
A row that the deletions deleted or changed beyond the plan, and one that a trigger deleted or updated in a table that the plan does not reach, show in the counts ([Deletions or updates beyond the plan](#deletions-or-updates-beyond-the-plan)).
A table of the setting stops the apply when its counts fall below the plan, as when a trigger of `shop.categories` deletes the review that `SET NULL` was to change, before the action of the foreign key runs.

A cause that another transaction made goes away when the apply runs again; a trigger or a rule comes back every time.
A foreign key, a partition, or disabled triggers of a foreign key that another session added after the apply began stop the apply before these checks ([The schema changed while the apply ran](#the-schema-changed-while-the-apply-ran)).
A referencing row that another transaction inserted while the apply ran makes the deletion fail with the error of a concurrent change instead, and PostgreSQL itself stops a cascade whose query a rule turns into nothing, as `DO INSTEAD NOTHING` does.

### Rows that a trigger inserts where the deletions reach

```text
kortopi: after its first deletion, the database counted 1 insertion in table app.orders for the transaction, and the plan counted 0: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger inserted rows into the table, which the deletions reach, or attempted to in a block that it rolled back, which the count holds too, so nothing was written: find what inserts rows into table app.orders, among the triggers, the rules, and the event triggers that the plan names, and change it, or, if it inserts rows into table app.orders on purpose, name the table in allow_unplanned_changes of data/kortopi.toml
kortopi: nothing was changed
```

The deletion of the row `legacy` of `app.plans` cascaded into an order, and a trigger `AFTER DELETE` of `app.orders` inserted the order again, with `plan_code` set to NULL: the apply would have said that the order was deleted, and the table would have held as many rows as before.

The tables that the deletions reach are those with rows to delete, and those whose rows the plan shows the foreign keys `ON DELETE CASCADE` deleting, or `SET NULL` and `SET DEFAULT` changing.
They are taken by the partitioned table at the top of their tree, as the error names them: the whole tree counts, also the partitions of it that the deletions do not touch.
So a trigger that writes a log of the deletions of a declared partition into another partition of its tree stops the apply, unless `allow_unplanned_changes` names the partitioned table at the top.
In such a table, the database must count no insertion from the first deletion to the check, but one for each row that `SET NULL` or `SET DEFAULT` moves to another partition.
The apply inserts and updates before it deletes, so its own inserts, and what the triggers of its inserts and updates insert then, are not counted.
A constraint trigger deferred to the commit runs before the check, so its insertions count, also those of a constraint trigger of an insert or an update of the apply.
The count holds an insertion that a block of a trigger attempted and rolled back, as a block with `EXCEPTION` does, so the apply stops then too, although no row came back.
A table that the deletions do not reach, outside those trees, is not checked for insertions: a trigger that writes a log of the deletions into such a table needs nothing.

What inserts the rows can sit on any table: on the table itself, on the table whose rows the plan deletes, as a trigger `AFTER DELETE` of it, or on a table that the deletions do not reach, whose own trigger another trigger fires, as a log does when its trigger writes into the table. A rule `DO ALSO INSERT` and a constraint trigger deferred to the commit insert in the same way.
When the rows are inserted on purpose, name the table in `allow_unplanned_changes` ([Tables that may change beyond the plan](#tables-that-may-change-beyond-the-plan)): the apply then commits, and a line after the commit gives the insertions that the database counted there.
The advice says so where the setting would let the apply pass.
The insertions can go into a declared table or a declared partition of mode `sync`, or into a partition below one, which the apply tells by the counts of each partition. A row that stays there is one that the declaration lacks, and the check before the commit stops on it, named or not ([A difference that is left after the writes](#a-difference-that-is-left-after-the-writes)).
So the advice says that naming the table helps only when no inserted row stays, as when a block of the trigger rolls the insertion back:

```text
..., and change it, or, if no row that it inserts into table app.plans stays, as when a block rolls the insertion back, name the table in allow_unplanned_changes of data/kortopi.toml: a row that stays in a declared table or partition of mode sync is one that the declaration lacks, which the comparison before the commit stops on, named or not
```

In a table whose rows an update can move between partitions, the insertions are checked with the moves, and the error is the one of the counts ([Deletions or updates beyond the plan](#deletions-or-updates-beyond-the-plan)).

A `TRUNCATE` of a table in the transaction sets its counts back, so that they can no longer show what the transaction did there: a trigger that empties the orders, inserts them again, and lets another trigger put the deleted order back would leave fewer insertions than the inserts of the apply had, and the order would come back unseen.
On a relation that the deletions can reach, the lock in `ACCESS EXCLUSIVE` mode that a `TRUNCATE` takes stops the apply first ([The schema changed while the apply ran](#the-schema-changed-while-the-apply-ran)), but where `allow_unplanned_changes` names the table, or the transaction held that lock before the first deletion.
There, when a table that the deletions reach, with its whole tree, has fewer deletions, updates, or insertions in its counts than at the first deletion, the apply stops:

```text
kortopi: after its first deletion, the database counted fewer deletions, updates, or insertions in table app.orders for the transaction than before it, which a TRUNCATE of the table in the transaction does, run by a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger, so the apply cannot check what its deletions did there, and nothing was written: find what empties table app.orders, among the triggers, the rules, and the event triggers that the plan names, and change it
kortopi: nothing was changed
```

A table that `allow_unplanned_changes` names stops the apply here too, since its bounds need the counts, and the error gives the ways out:

```text
kortopi: after its first deletion, the database counted fewer deletions, updates, or insertions in table app.orders for the transaction than before it, which a TRUNCATE of the table in the transaction does, run by a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger, so the apply cannot check what its deletions did there, and nothing was written: allow_unplanned_changes of data/kortopi.toml names the table, which lets it change beyond the plan but leaves the counts that the check needs, so have the trigger delete the rows, which the database counts, rather than truncate the table, or write and delete in two applies, first without --allow-delete
kortopi: nothing was changed
```

A table or a materialized view of the setting that the deletions do not reach does not stop the apply: a trigger may rebuild a table of totals with `TRUNCATE`, or refresh a view without `CONCURRENTLY`, and the line after the commit says that the transaction set the counts back ([Read the output](#read-the-output)).
The deletions never reach a view, and the database counts only insertions for a refresh without `CONCURRENTLY`, so the view needs no name for it; a refresh with `CONCURRENTLY` counts deletions and insertions, which need the name.
A refresh with `CONCURRENTLY` needs a unique index of the view on its columns, without `WHERE`, and a view that a refresh has filled already.

A relation of a tree that the deletions reach, or a table of `allow_unplanned_changes` or one of its partitions, that a trigger drops has no counts left, whether or not the transaction wrote it before the first deletion, and the apply stops before it reads the counts ([The schema changed while the apply ran](#the-schema-changed-while-the-apply-ran)):

```text
kortopi: table app.log, whose counts the apply reads after the deletions, is gone from the transaction of the apply: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger dropped it while the apply ran, so the apply cannot tell what the transaction did there, and nothing was written: find what drops table app.log, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
kortopi: nothing was changed
```

In a table that the deletions cannot reach, that the setting does not name, and that is not declared, such as a log of the deletions, a trigger may empty the table, or drop it, after the transaction wrote it: the counts of such a table are taken from zero, and a dropped one is left out.
Where the lock does not stop the apply, a `TRUNCATE` or a refresh after which the counts come out at or above those of the first deletion is not seen ([Known limits](#known-limits)).

### `track_counts`

```text
kortopi: an apply that writes rows needs track_counts = on, but the session has "off": the apply checks before its commit that the database counted no deletion and no update beyond its plan, and PostgreSQL keeps those counts only with track_counts on: apply in a session that leaves track_counts on, as it is by default
kortopi: nothing was changed
```

The server, the database, the role, or the options of the connection turned `track_counts` off; only a superuser can.
Apply as a role and with options that leave it on.
An apply that writes nothing needs no counts, and passes with any setting.

### `session_replication_role`

```text
kortopi: an apply needs session_replication_role = origin, but the session has "replica": the triggers of foreign keys do not fire then, and the apply could commit rows that break them: apply in a session that leaves session_replication_role at origin
```

The reasons for this behavior are in [ADR-0017](../adr/ADR-0017-apply-in-one-transaction-in-foreign-key-order.md), [ADR-0018](../adr/ADR-0018-guard-deletions.md), [ADR-0026](../adr/ADR-0026-run-an-apply-in-one-snapshot-under-a-lock-of-the-transaction.md), [ADR-0027](../adr/ADR-0027-allow-deletions-with-a-flag-and-a-limit-of-the-run.md), [ADR-0037](../adr/ADR-0037-write-with-the-settings-of-the-session-and-decide-in-the-pinned-settings.md), [ADR-0038](../adr/ADR-0038-stop-on-a-rule-of-a-table-that-an-apply-would-write-through.md), and [ADR-0039](../adr/ADR-0039-plan-and-guard-the-whole-effect-of-deletions.md). The later decisions about it are in [ADR-0042](../adr/ADR-0042-compare-every-declared-table-again-before-the-commit-of-an-apply.md), [ADR-0043](../adr/ADR-0043-cancel-the-statement-of-an-interrupted-run-and-give-up-a-commit-only-on-a-second-interrupt.md), [ADR-0044](../adr/ADR-0044-set-the-lock-timeout-of-a-run-with-a-flag-local-to-each-transaction.md), [ADR-0049](../adr/ADR-0049-leave-foreign-keys-not-enforced-out-of-the-order-of-an-apply.md), [ADR-0050](../adr/ADR-0050-sum-up-the-levels-that-repeat-a-foreign-key-in-one-line-of-the-plan.md), [ADR-0051](../adr/ADR-0051-let-the-settings-name-the-tables-that-the-deletions-of-an-apply-may-change-beyond-its-plan.md), [ADR-0053](../adr/ADR-0053-stop-an-apply-on-insertions-into-the-tables-that-its-deletions-reach.md), [ADR-0054](../adr/ADR-0054-order-a-declared-partition-by-the-foreign-keys-of-its-tree.md), [ADR-0063](../adr/ADR-0063-stop-an-apply-whose-transaction-changes-or-locks-a-relation-that-its-deletions-can-reach.md), [ADR-0068](../adr/ADR-0068-report-a-crash-with-status-1-and-its-outcome-and-end-the-others-with-sigabrt-and-no-core-file.md), [ADR-0069](../adr/ADR-0069-ask-the-server-what-became-of-a-commit-that-got-an-error-and-name-its-session-and-transaction.md), and [ADR-0084](../adr/ADR-0084-check-the-counts-of-the-deletions-and-the-updates-in-every-apply-that-writes.md).
