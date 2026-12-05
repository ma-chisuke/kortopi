---
status: accepted
date: 2026-12-04
---

# ADR-0064: Read a referenced table after a failure without a lock, and stop on a partition pending detach

## Context and Problem Statement

ADR-0047 checks, after a foreign key refused a write of an apply, whether another session changed the table that the key references after the snapshot of the apply.
The transaction can read nothing once a statement of it failed, so the apply rolls it back and reads how the server stores the table now.
That read called `pg_partition_tree`, which takes `ACCESS SHARE` on each partition, and `pg_relation_filenode`.
ADR-0055 set the rules of the reads after a failure later: they run after the rollback, without the `lock_timeout` of `--lock-timeout`, so they read the catalogs alone, the partitions by `pg_inherits`, with no function that takes a lock on a table, within a bound of 2 seconds, and an interrupt ends them at once; when an interrupt comes after the failure, the error of the write stays the error of the apply.
ADR-0055 left the read of ADR-0047 out of these rules: "After an interrupt, a reference that a foreign key refused, whose referenced table the check of its storage reads, is reported as the interrupt, as on main, since its advice depends on that check."

A report shows what that costs.
Another session holds `ACCESS EXCLUSIVE` on a partition of the referenced table, as a long schema change or `VACUUM FULL` does, and a foreign key refuses an insert of the apply, whose check locks no partition.
The read after the failure waits for that session without bound, beyond `--lock-timeout`, which no longer holds after the rollback.
An interrupt then ends the apply as an interrupt, and the error of the insert is lost.
For a key deferred to the commit, the read ran under the context of the commit, which no interrupt cancels (ADR-0043), so an interrupt did not end it either.

A second report concerns partitions.
`DETACH PARTITION ... CONCURRENTLY` marks the partition pending detach in `pg_inherits` (`inhdetachpending`) and commits, then waits for the transactions that hold a lock on the partitioned table, then for those that hold one on the partition, then removes the partition.
It does not wait for a transaction that holds neither lock, whatever its snapshot.
When it is cancelled or interrupted while it waits, the partition stays pending until `ALTER TABLE ... DETACH PARTITION ... FINALIZE`.
PostgreSQL leaves such a partition out of the table in a snapshot that sees the mark, and so does `pg_partition_tree`, while `pg_inherits` still holds it and `pg_class` still calls it a partition.
The check of ADR-0047 read the partitions of the snapshot from `pg_inherits`, and those that the server uses now from `pg_partition_tree`, so every plan, apply, and export of the table stopped with `another session detached or dropped a partition of table ... after the plan began`.
No session did, and running again repeats it.

How do the reads after a refused reference follow the rules of ADR-0055, and what does a run do with a table whose partition is pending detach?

## Decision Drivers

- Every read after a failed statement follows the rules of ADR-0055: no function that takes a lock on a table, a bound for what can still wait, an end at an interrupt, and the error of the write as the error of the apply.
- A message names what happened, as far as kortopi knows it, and claims no more (ADR-0055): it does not say that another session changed a table during the run when the state was there before the run began.
- What a run reads is what its snapshot holds; when it cannot be, the run says so, and changes nothing (ADR-0047).
- A small change, on the safe side.

## Considered Options

- Read the referenced table by the rules of the reads after a failure, and stop on a partition pending detach
- Keep `pg_partition_tree`, and give the read after the failure a `lock_timeout` of its own
- Run on a table with a partition pending detach, as PostgreSQL shows the table, without the partition

## Decision Outcome

Chosen option: "Read the referenced table by the rules of the reads after a failure, and stop on a partition pending detach", because the read then needs no lock that another session can hold for long, ends within the bound and at an interrupt as the other reads after a failure do, and a table in the middle of a change of its partitions stops the run with an error that names the change and its way out, instead of a change that no session made.

The rules are as follows.

The read of a referenced table after a failure:

- The read of the table that a foreign key references, after the key refused a write, the check of the constraints deferred to the commit, or the commit of an apply, is a read after a failure, with no exception. It reads the table and its partitions at every depth by `pg_inherits` and `pg_class`, with the `relfilenode` of `pg_class`, of which only an ordinary table has storage. It calls no function that takes a lock on a table, and it qualifies every operator. It ends within the bound of 2 seconds of ADR-0055, the rollback before it included, and an interrupt ends it at once.
- After a commit that PostgreSQL refused, no commit runs, so the read after it ends at an interrupt too, with a cancel request, as a read after a failed write does. While the commit runs, no cancel request leaves kortopi, as ADR-0043 decided; once PostgreSQL has answered that it refused the commit, the read may be cancelled. Without an answer, nothing reads after the commit. This refines ADR-0043, whose commit sends no cancel request: the read after a refused commit is not part of the commit. The session tells the command when PostgreSQL has answered (`dialect.CommitAnswered`), and an interrupt after the answer gets no line that the commit waits for its answer.
- When the read cannot tell, because an interrupt or the bound ended it, or it failed, the error of the write stays, with its advice, and the advice adds the change of the referenced table as a cause that kortopi could not rule out:

  ```text
  ; or another session rewrote, truncated, or replaced table app.regions, which the key references, or changed its partitions, after the apply began, so the check of the key may not have seen its rows, which kortopi could not rule out, as it could not read the table after the failure: if so, run the apply again, and make schema changes before a run of kortopi, not during one
  ```

  A key that the snapshot shows `NOT ENFORCED` gives the error of ADR-0049, without a change of the table.
- An interrupt after the failure leaves the error of the write the error of the apply, also for a reference that a foreign key refused, in a write and in the check of the constraints deferred to the commit. This replaces the sentence of ADR-0055 quoted above, the exception for a refused reference, which no longer holds.

A partition pending detach:

- The check of ADR-0047 reads, in the snapshot, whether `pg_inherits` shows a partition of the table, at any depth, pending detach. Such a partition, and the partitions below it, are not relations of the table in the snapshot, as PostgreSQL leaves them out, and the run stops with an error of its own:

  ```text
  kortopi: partition app.regions_us of table app.regions is pending detach: a DETACH PARTITION ... CONCURRENTLY was cancelled or failed, or has not finished yet, and PostgreSQL leaves the rows of the partition out of table app.regions, while the catalogs still hold it as a partition: nothing was changed: finish the detach with ALTER TABLE "app"."regions" DETACH PARTITION "app"."regions_us" FINALIZE, unless it still runs, and run the plan again
  ```

  The error names the first such partition by name, its partitioned table, the table that the run read when that is another, below which the partition is, and how many more partitions are pending detach. An apply leaves `nothing was changed` to its last line, an export adds `no file was written`, and the error of the walk of the deletions starts with `follow the foreign keys that reference the rows to delete:`, as in ADR-0047.
- The check runs where the check of ADR-0047 runs: on the declared tables of a plan and an apply, on the tables that an export reads, and on the tables that the walk of the deletions reads, which the declaration need not hold. A table that another session replaced after the snapshot gets the error of ADR-0047 instead.
- The snapshot shows the partition pending only when the first transaction of the detach committed before the snapshot. A detach that begins after the snapshot waits for the run only when the run holds a lock on the partitioned table or on the partition. A run holds a lock on a table from its first read of it until it ends, and on the partitions of a declared table from its read of the catalogs, which reads them with `pg_partition_tree`.
  - When the detach begins once the run holds such a lock, it waits for the run, and PostgreSQL keeps the partition in the table for the snapshot of the run, as `pg_partition_tree` does in the transaction: the run reads the table as its snapshot holds it, the check passes, and the detach finishes once the run has ended, as a test of a plan shows.
  - When it begins before, it does not wait: it removes the partition, the run reads the table without it, and the check stops the run with `detached or dropped a partition of table ...` of ADR-0047, as a test of a session shows. A plain `DETACH PARTITION` after the snapshot gives the same error.
- A partition pending detach that the declaration names itself is a table of its own: a run reads and writes it by its name, its rows are its own, and the run does not stop.
- The table that a foreign key references is no table that the run reads, and the run does not stop on a partition of it pending detach. The reading of the snapshot before the first write of an apply leaves such a partition out, as the read after a failure does, so a key that refuses a write does not report a detach that came before the snapshot. The check of the key leaves the rows of the partition out too, as PostgreSQL leaves it out of the table, so the key refuses a reference to one of its rows, and the error gives the advice of a row that does not exist.

What remains:

- A row of a partition of the referenced table pending detach is not named: the advice says to declare the referenced row, or to correct the reference, while the row is in that partition.
- A step that fails keeps its error when the snapshot shows a partition pending detach, as the check after a failed step keeps the error of the step for anything but a change of ADR-0047; when the step fails on every run, the pending detach is not named.
- A partition whose detach another session finalized after the snapshot of the run, which showed it pending, gets the error above, whose way out has been done; running again passes.
- The reads of the check of ADR-0047 after a failed step of a plan, an apply, or an export run inside the transaction, after the rollback to the savepoint of the step, with the `lock_timeout` of `--lock-timeout`; they are not reads after a failure in the sense of ADR-0055, and this record does not change them.

This refines ADR-0047, whose check stops on a partition pending detach with an error of its own, and whose read of a referenced table after a failure reads the catalogs alone; ADR-0055, whose exception for a refused reference after an interrupt no longer holds; and ADR-0043, as above.
ADR-0048 says that the second transaction of the detach waits for every transaction older than the mark. It waits for those that hold a lock on the partitioned table or on the partition, as the apply there does once its walk of the deletions has read the table, so what ADR-0048 decided holds.

### Consequences

- Good, because a lock that another session holds on a partition of a referenced table no longer holds up an apply after a refused write: the apply ends with the error of the write. A lock on a system catalog holds up each read after the failure for 2 seconds at most, the rollback before it included: 2 seconds for a refused insert or update, and 4 seconds for a deletion that a foreign key of a declared table refuses, which reads the action of the key and then the referenced table.
- Good, because the error of the write stays after an interrupt, also for a refused reference, so the user sees why the apply failed.
- Good, because a `DETACH PARTITION ... CONCURRENTLY` that did not finish gets an error that names it and the statement that finishes it, where every run said that another session changed the table.
- Bad, because when the read after a refused reference cannot tell, the advice is longer, and names a cause that is not the one in most runs.
- Bad, because a run stops on a table with a partition pending detach, which PostgreSQL could read without the partition: the detach must be finished before kortopi runs on the table, and while it still runs, the run stops rather than wait for it.
- Bad, because runs that passed before stop now: a table whose partition pending detach has no storage of its own, as a partitioned partition without partitions or a foreign table, passed the check of ADR-0047, which compared the relations with storage alone, while PostgreSQL left the partition out of the table then as now. Such a run stops with the error above, as on any partition pending detach, which is the side that this record takes: the catalogs still hold the partition, with its constraints, and a foreign table can hold rows that PostgreSQL leaves out of the table.

### Confirmation

- The unit tests `TestReferencedChangeNotKnown` and `TestPendingError` in `internal/postgres` pin the advice of a read that cannot tell, and the error of a partition pending detach for a plan, an apply, an export, and partitions below a partition.
- The integration test `TestReadOfAReferencedTableAfterAFailure` in `internal/postgres` pins, for an insert and for a key deferred to the commit, against each version: a lock that another session holds on a partition of the referenced table, which the read does not wait for, as `pgtest.WatchLockWaits` measures on the server; a lock on `pg_catalog.pg_inherits`, which holds the read up until `failureReadWait`, after which the advice adds the change as not known; the same lock with an interrupt, which ends the read at once, and leaves the error of the insert as a `dialect.FailedBeforeInterruptError`; and an interrupt right after the failure. It times the waits on the server, with bounds far from the outcomes that they rule out, and checks that the process of the session on the server stops waiting once the read has ended, which only the cancel request does: with the cancel request after a refused commit taken out, the check fails for each case of a commit. `TestReferencedTableWithAPendingDetach` pins that a referenced table with a partition pending detach gives no detach in the error.
- The integration test `TestDetachConcurrentlyBeforeTheFirstLock` in `internal/postgres` pins, against each version, that a detach that begins after the snapshot of a session, before the session holds a lock on the table, ends without waiting for it, and that the plan then stops with the error of ADR-0047.
- `TestReferencedPartitionLockedDuringAFailedApplyCommand` in `cmd/kortopi` pins the first report: the apply ends with the error of the insert, without a wait for the lock on the partition.
- The unit test `TestInterruptAfterTheAnswerOfTheCommit` in `cmd/kortopi` pins that an interrupt after the answer of a refused commit gets no line that the commit waits for its answer. `TestReadOfAReferencedTableAfterAFailure` pins that the session says so before it reads after a refused commit, `TestDeferredTriggersOfAnApplyThatDeletes` after a commit that it made, and `TestCommitWithoutAnAnswer` that it does not say so without an answer.
- These tests in `cmd/kortopi` pin the second report against each version. `pgtest.LeaveDetachPending` leaves a partition pending as a cancelled detach does, with three sessions and `pg_cancel_backend`.
  - `TestPendingDetachCommand`: a plan, an apply, and an export of a table with a partition that a cancelled detach left pending stop with the error, change nothing, and pass once the detach is finished.
  - `TestPendingDetachOfAPartitionWithoutStorageCommand`: a plan of a table whose partition pending detach is a partitioned partition without partitions, and an export of one whose partition pending detach is a foreign table, stop with the error.
  - `TestPendingDetachOfAReferencingTableCommand`: the walk of the deletions stops on a referencing table with such a partition, whether the key is `CASCADE`, `NO ACTION`, or `RESTRICT`.
  - `TestPendingDetachOfADeclaredPartitionCommand`: a declared partition pending detach runs as a table.
  - `TestDetachBegunDuringARunCommand`: a detach that begins after the snapshot of a plan, while the plan holds a lock on the partition, waits for the plan, which reads the table as its snapshot shows it.
- `TestChecksReference`, which ADR-0055 names, is gone with the exception that it pinned.
- The tests do not interrupt the read after the check of the constraints deferred to the commit, which shares the code of the other reads; review covers it.

## Pros and Cons of the Options

### Read the referenced table by the rules of the reads after a failure, and stop on a partition pending detach

- Good, because every read after a failure follows one set of rules.
- Good, because a pending detach is named as what it is, with its way out.
- Bad, because a run stops on a state that PostgreSQL can read.

### Keep `pg_partition_tree`, and give the read after the failure a `lock_timeout` of its own

- Good, because the read keeps the function that the check of ADR-0047 calls in the transaction.
- Bad, because the read still waits for a lock on a partition, up to the timeout, and a setting of its own is one more statement after the failure.
- Bad, because the interrupt and the error of the write need the same changes as in the chosen option, and the pending detach is not addressed.

### Run on a table with a partition pending detach, as PostgreSQL shows the table, without the partition

- Good, because a run passes on a table that PostgreSQL reads without the partition.
- Bad, because the run then plans against a table in the middle of a change of its partitions, whose catalogs still hold the partition, with its constraints: an apply could insert rows that the partition holds, and a plan shows its rows as missing, which a drift check reports as a drift.
- Bad, because it is a larger change: what PostgreSQL does with the partition in writes and in the checks of foreign keys is not covered by a test of kortopi.

## More Information

- [`ALTER TABLE ... DETACH PARTITION ... CONCURRENTLY`](https://www.postgresql.org/docs/current/sql-altertable.html#SQL-ALTERTABLE-DETACH-PARTITION) and [`pg_inherits`](https://www.postgresql.org/docs/current/catalog-pg-inherits.html) in the documentation of PostgreSQL
