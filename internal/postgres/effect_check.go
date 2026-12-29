package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// written counts the rows of a relation that the transaction deleted,
// updated, and inserted.
type written struct {
	deleted  int64
	updated  int64
	inserted int64
}

// since returns what the transaction wrote after the counts before: the
// check of the counts from the beginning of the transaction (ADR-0084), and
// the checks of the insertions and of the counts that fall from the first
// deletion (ADR-0053).
func (w written) since(before written) written {
	return written{deleted: w.deleted - before.deleted, updated: w.updated - before.updated, inserted: w.inserted - before.inserted}
}

// relationCount is what the transaction wrote in one relation, with top,
// the partitioned table at the top of the tree of the relation, or the
// relation itself, and its name, topName, its own name, and whether it is a
// materialized view.
type relationCount struct {
	written
	top           uint32
	topName, name declaration.TableName
	view          bool
}

// relationCounts holds the counts of relations by their OIDs.
type relationCounts map[uint32]relationCount

// writtenRows returns the rows that the transaction deleted, updated, and
// inserted so far in each relation that is not temporary, by relation, so
// that a partition has its own counts, each with the partitioned table at
// the top of its tree, the names of both, and its kind. A relation of no
// count is left out.
func (s *Session) writtenRows(ctx context.Context) (relationCounts, error) {
	rows, err := s.tx.Query(ctx, writtenSQL)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", writtenWhat, err)
	}
	return scanWritten(rows)
}

// writtenWhat says what writtenSQL reads, in its errors.
const writtenWhat = "read the rows that the transaction deleted, updated, and inserted"

// writtenSQL reads the counts of writtenRows. The counts of
// pg_stat_xact_user_tables hold, besides those of the transaction, what the
// connection counted in earlier transactions and has not reported to the
// statistics of the server yet, committed or rolled back, so a check never
// reads them as they stand: it takes the counts of a first reading from
// those of a later one (ADR-0084).
const writtenSQL = `SELECT t.relid, r.oid, t.n_tup_del, t.n_tup_upd, t.n_tup_ins,
		rn.nspname::pg_catalog.text, r.relname::pg_catalog.text, n.nspname::pg_catalog.text, c.relname::pg_catalog.text, c.relkind = 'm'
	FROM pg_catalog.pg_stat_xact_user_tables AS t
	JOIN pg_catalog.pg_class AS c ON c.oid = t.relid
	JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
	JOIN pg_catalog.pg_class AS r ON r.oid = COALESCE(pg_catalog.pg_partition_root(t.relid)::pg_catalog.oid, t.relid)
	JOIN pg_catalog.pg_namespace AS rn ON rn.oid = r.relnamespace
	WHERE c.relpersistence <> 't' AND (t.n_tup_del > 0 OR t.n_tup_upd > 0 OR t.n_tup_ins > 0)`

// scanWritten reads the rows of writtenSQL, and closes them.
func scanWritten(rows pgx.Rows) (relationCounts, error) {
	defer rows.Close()
	out := make(relationCounts)
	for rows.Next() {
		var oid uint32
		var r relationCount
		if err := rows.Scan(&oid, &r.top, &r.deleted, &r.updated, &r.inserted,
			&r.topName.Schema, &r.topName.Name, &r.name.Schema, &r.name.Name, &r.view); err != nil {
			return nil, fmt.Errorf("%s: %w", writtenWhat, err)
		}
		out[oid] = r
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", writtenWhat, err)
	}
	return out, nil
}

// deferredWhat says what the statement of runDeferred does, in its errors.
const deferredWhat = "run the constraints deferred to the commit"

// runDeferred runs, after the last write of an apply, the constraints and
// the constraint triggers that the writes deferred to the commit, with SET
// CONSTRAINTS ALL IMMEDIATE, as a write runs: with the settings of the
// session, as the commit would run them, and the pinned settings again after
// it (ADR-0037, ADR-0084). An apply writes nothing after it, so nothing is
// left to defer to the commit. A constraint that fails is the error of a
// write, with its advice, and nothing was changed; a foreign key that fails
// is held to what another session changed after the snapshot, as at the
// commit (referencedChange), and stays the error of the apply when an
// interrupt comes during that read (failedBefore). With count, it reads the
// counts of the transaction after them, in the same round trip, and returns
// them: the check of an apply that deleted nothing reads them next. In the
// same round trip, it reads what the records of the rows that the actions
// ON UPDATE reach give the bounds of the counts, by declared table, where
// the first write recorded them (allowanceSQL, ADR-0088), and what the saves
// of the versions of the rows that the plan does not show found, by tree,
// where the first write saved them (versionsSQL, ADR-0090, ADR-0091): a
// name of a root that finds another table than the root stops the apply
// there, as a read that finds no table by that name does, and an error of
// that read gets the advice of versionsReadAdvice.
func (s *Session) runDeferred(ctx context.Context, count bool) (afterWrites, error) {
	var after []batchStatement
	var reading countsReading
	if count {
		after = append(after, batchStatement{what: writtenWhat, sql: writtenSQL, read: reading.read})
	}
	allowance := allowanceReading{records: s.reach}
	if len(s.reach) > 0 {
		after = append(after, batchStatement{what: allowanceWhat, sql: s.allowanceSQL(), read: allowance.read})
	}
	versions := versionsReading{saves: s.versions}
	if len(s.versions) > 0 {
		after = append(after, batchStatement{what: versionsWhat, sql: s.versionsSQL(), read: versions.read})
	}
	if s.beforeDeferred != nil {
		if err := s.beforeDeferred(ctx, s.tx); err != nil {
			return afterWrites{}, err
		}
	}
	_, _, failed, _, err := s.execWrite(ctx, nil, batchStatement{what: deferredWhat, sql: "SET CONSTRAINTS ALL IMMEDIATE"}, after...)
	if err == nil {
		if count && reading.err != nil {
			return afterWrites{}, fmt.Errorf("%s: %w", writtenWhat, reading.err)
		}
		if allowance.err != nil {
			return afterWrites{}, fmt.Errorf("%s: %w", allowanceWhat, allowance.err)
		}
		if versions.err != nil {
			return afterWrites{}, fmt.Errorf("%s: %w", versionsWhat, versions.err)
		}
		if len(versions.replaced) > 0 {
			return afterWrites{}, versionsReplacedError(versions.replaced)
		}
		return afterWrites{counts: reading.counts, allowed: allowance.out, versions: versions.out}, nil
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return afterWrites{}, fmt.Errorf("%s: %w", failed, err)
	}
	first := ctx.Err() == nil
	failure := deferredError(failed, pgErr, s.deletesChecked)
	if failed == versionsWhat {
		failure = &writeError{statement: failed, err: pgErr, advice: s.versionsReadAdvice(pgErr)}
	}
	return afterWrites{}, failedBefore(ctx, first, s.referencedChange(ctx, failure, false))
}

// afterWrites is what runDeferred read after the writes of an apply: the
// counts of the transaction, where it read them, the allowance of the
// actions ON UPDATE by declared table, and what the check of the versions
// found by tree.
type afterWrites struct {
	counts   relationCounts
	allowed  map[declaration.TableName]actionAllowance
	versions map[uint32]versionCount
}

// countsReading reads the rows of writtenSQL as a statement of a batch of
// execWrite returns them, in text.
type countsReading struct {
	counts relationCounts
	err    error
}

// read reads the result of writtenSQL.
func (c *countsReading) read(res *pgconn.Result) {
	c.counts = make(relationCounts, len(res.Rows))
	for _, row := range res.Rows {
		if len(row) != 10 {
			c.err = fmt.Errorf("the statement returned %d columns, not 10", len(row))
			return
		}
		var r relationCount
		var oid uint32
		var err error
		oids := []*uint32{&oid, &r.top}
		for i, dst := range oids {
			var n uint64
			if n, err = strconv.ParseUint(string(row[i]), 10, 32); err != nil {
				c.err = err
				return
			}
			*dst = uint32(n)
		}
		for i, dst := range []*int64{&r.deleted, &r.updated, &r.inserted} {
			if *dst, err = strconv.ParseInt(string(row[2+i]), 10, 64); err != nil {
				c.err = err
				return
			}
		}
		r.topName = declaration.TableName{Schema: string(row[5]), Name: string(row[6])}
		r.name = declaration.TableName{Schema: string(row[7]), Name: string(row[8])}
		r.view = string(row[9]) == "t"
		c.counts[oid] = r
	}
}

// deferredError is the error of the statement failed of the batch of
// runDeferred. A constraint that fails at SET CONSTRAINTS gets advice that
// holds there, where every write of the apply has run, its deletions among
// them when deleted says that it deleted, and the advice of a write, which
// can assume that a later write of the apply changes the rows, would not: a
// foreign key, a unique key or a primary key, an exclusion constraint, and a
// constraint trigger, which raises any error. A lock timeout, a statement
// timeout, and a cancel get no advice here: they end a wait as in any other
// statement of an apply, and explainWait says so (ADR-0044). The other
// statements of the batch set the settings, or read the counts.
func deferredError(failed string, pgErr *pgconn.PgError, deleted bool) error {
	if failed != deferredWhat || pgErr.Code == lockNotAvailable || pgErr.Code == queryCanceled {
		return &writeError{statement: failed, err: pgErr}
	}
	every := "after every write"
	if deleted {
		every += ", its deletions among them"
	}
	after := "deferred to the commit failed when the apply checked it " + every + ": "
	var advice string
	switch pgErr.Code {
	case "40001":
		advice = ErrConflict.Error()
	case deadlockDetected:
		advice = deadlockAdvice
	case foreignKeyViolation:
		advice = "a foreign key " + after + "a row refers to a row that does not exist, or a row that the apply deleted is still referenced: " +
			"declare the referenced row, or keep in the declaration a row that other rows reference"
	case uniqueViolation:
		advice = "a unique key or a primary key " + after + "two rows hold the same value of the key: change the declared value, or the row of the database that holds it"
	case exclusionViolation:
		advice = "an exclusion constraint " + after + "two rows conflict on it: change the declared values, or the row of the database that conflicts with them"
	default:
		// Also the refusal of a key RESTRICT, which is never deferred: a
		// constraint trigger deleted or changed a row that it refuses.
		advice = "a constraint trigger deferred to the commit failed when the apply ran it " + every + ": " +
			"check the constraint triggers of the tables that the apply writes, and what their functions read and write"
	}
	return &writeError{statement: failed, err: pgErr, advice: advice}
}

// The SQLSTATE of PostgreSQL for a foreign key, a unique key, and an
// exclusion constraint that a statement breaks. A foreign key ON DELETE
// RESTRICT or ON UPDATE RESTRICT refuses the deletion or the update of a row
// that rows still reference with restrictViolation from PostgreSQL 18, and
// with foreignKeyViolation before it, as NO ACTION does on every version.
// undefinedTable is that of a relation that a statement names and that does
// not exist, also where its schema does not exist.
const (
	foreignKeyViolation = "23503"
	restrictViolation   = "23001"
	uniqueViolation     = "23505"
	exclusionViolation  = "23P01"
	undefinedTable      = "42P01"
)

// refusedByKey reports whether err is the error of a foreign key that
// refused a write: a reference to a row that does not exist, or a row that
// rows still reference, which a key RESTRICT reports with a SQLSTATE of its
// own from PostgreSQL 18.
func refusedByKey(err *pgconn.PgError) bool {
	return err.Code == foreignKeyViolation || err.Code == restrictViolation
}

// trackCountsSQL reads the setting track_counts of the session: with it off,
// PostgreSQL counts none of the rows that the transaction writes, which
// writtenRows reads.
const trackCountsSQL = "SELECT pg_catalog.current_setting('track_counts')"

// readBeforeWrites reads, in one batch, where they are needed: with deletes,
// the schema of the tables of the last walk of Effects as the transaction
// sees it, which it keeps in s.schemaBefore (ADR-0082); and the partitioned
// table at the top of the tree of each loaded table that is a partition and
// whose top Effects did not read, which it keeps in the table (ADR-0084).
// It reads nothing where neither is needed.
func (s *Session) readBeforeWrites(ctx context.Context, deletes bool) error {
	var parts []uint32
	for _, name := range sortedNames(s.loaded) {
		lt := s.loaded[name]
		switch {
		case lt.top != 0:
		case len(lt.meta.partitionOf) == 0:
			lt.top = lt.meta.oid
		default:
			parts = append(parts, lt.meta.oid)
		}
	}
	var relations []uint32
	if deletes {
		relations = slices.Clone(s.effectRelations)
	}
	if len(relations) == 0 && len(parts) == 0 {
		return nil
	}
	b := &pgx.Batch{}
	if len(relations) > 0 {
		b.Queue(schemaSQL(s.major), relations)
	}
	if len(parts) > 0 {
		b.Queue(`SELECT g.oid, COALESCE(pg_catalog.pg_partition_root(g.oid::pg_catalog.regclass)::pg_catalog.oid, g.oid)
			FROM pg_catalog.unnest($1::pg_catalog.oid[]) AS g(oid)`, parts)
	}
	br := s.tx.SendBatch(ctx, b)
	defer func() { _ = br.Close() }()
	if len(relations) > 0 {
		rows, err := br.Query()
		if err == nil {
			var before schemaReading
			if before, err = scanSchema(rows, relations); err == nil {
				s.schemaBefore = &before
			}
		}
		if err != nil {
			return fmt.Errorf("read the foreign keys, the triggers, the rules, and the partitions of the tables that the deletions reach, before the first write: %w", err)
		}
	}
	if len(parts) > 0 {
		if err := s.scanTops(br); err != nil {
			return fmt.Errorf("read the partitioned tables at the top of the declared partitions: %w", err)
		}
	}
	if err := br.Close(); err != nil {
		return fmt.Errorf("read before the first write: %w", err)
	}
	return nil
}

// scanTops reads the partitioned table at the top of the tree of each
// declared partition, as the last query of br returns them, into its loaded
// table.
func (s *Session) scanTops(br pgx.BatchResults) error {
	rows, err := br.Query()
	if err != nil {
		return err
	}
	defer rows.Close()
	tops := make(map[uint32]uint32)
	for rows.Next() {
		var oid, top uint32
		if err := rows.Scan(&oid, &top); err != nil {
			return err
		}
		tops[oid] = top
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, lt := range s.loaded {
		if top, ok := tops[lt.meta.oid]; ok && lt.top == 0 {
			lt.top = top
		}
	}
	return nil
}

// reachedTable is a relation through which Effects reached rows.
type reachedTable struct {
	oid         uint32
	name        declaration.TableName
	partitioned bool
}

// checkReachedRows checks that every row that Effects counted as deleted
// or changed is gone from the snapshot of the transaction.
func (s *Session) checkReachedRows(ctx context.Context) error {
	rows, err := s.tx.Query(ctx, `SELECT DISTINCT x.via, n.nspname::pg_catalog.text, c.relname::pg_catalog.text, c.relkind = 'p'
		FROM `+s.effect+` AS x
		JOIN pg_catalog.pg_class AS c ON c.oid = x.via
		JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
		WHERE x.kind OPERATOR(pg_catalog.<>) '`+kindBlocking+`'
		ORDER BY 2, 3`)
	if err != nil {
		return fmt.Errorf("read the rows that the deletions reached: %w", err)
	}
	var tables []reachedTable
	for rows.Next() {
		var r reachedTable
		if err := rows.Scan(&r.oid, &r.name.Schema, &r.name.Name, &r.partitioned); err != nil {
			rows.Close()
			return fmt.Errorf("read the rows that the deletions reached: %w", err)
		}
		tables = append(tables, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the rows that the deletions reached: %w", err)
	}
	for _, t := range tables {
		from := quoteTable(t.name)
		if !t.partitioned {
			from = "ONLY " + from
		}
		var left int64
		// The array of identities makes PostgreSQL look the rows up by them.
		if err := s.tx.QueryRow(ctx, "SELECT pg_catalog.count(*) FROM "+from+" AS "+walkRowAlias+" JOIN "+s.effect+" AS x ON x.rel OPERATOR(pg_catalog.=) "+
			walkRowAlias+".tableoid AND x.tid OPERATOR(pg_catalog.=) "+walkRowAlias+".ctid AND x.kind OPERATOR(pg_catalog.<>) '"+kindBlocking+"' "+
			"WHERE "+walkRowAlias+".ctid OPERATOR(pg_catalog.=) ANY (ARRAY(SELECT y.tid FROM "+s.effect+" AS y WHERE y.via OPERATOR(pg_catalog.=) $1 "+
			"AND y.kind OPERATOR(pg_catalog.<>) '"+kindBlocking+"'))", t.oid).Scan(&left); err != nil {
			return fmt.Errorf("check the rows of table %s that the deletions reached: %w", t.name, err)
		}
		if left > 0 {
			return fmt.Errorf("the deletions did not delete or change %d %s of table %s that the plan counted: "+
				"another transaction deleted %s or pointed %s at another row while the apply ran, or a trigger BEFORE DELETE or BEFORE UPDATE "+
				"that returns NULL or a rule of a table that the deletions reach kept %s, so nothing was written: "+
				"run the apply again, and if this happens again, check the triggers and the rules of table %s",
				left, plural(left, "row", "rows"), t.name, plural(left, "it", "them"), plural(left, "it", "them"), plural(left, "it", "them"), t.name)
		}
	}
	return nil
}

// relationName returns the name of the relation oid, and pgx.ErrNoRows,
// wrapped, when the transaction no longer sees it.
func (s *Session) relationName(ctx context.Context, oid uint32) (declaration.TableName, error) {
	var name declaration.TableName
	if err := s.tx.QueryRow(ctx, `SELECT n.nspname::pg_catalog.text, c.relname::pg_catalog.text
		FROM pg_catalog.pg_class AS c JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
		WHERE c.oid = $1`, oid).Scan(&name.Schema, &name.Name); err != nil {
		return declaration.TableName{}, fmt.Errorf("read the name of a table that the deletions changed: %w", err)
	}
	return name, nil
}

// insertedIntoSync reports whether the transaction inserted rows since its
// first deletion, by now, its counts by relation, into a declared table of
// mode sync in the tree of the table oid, the partitioned table at the top of
// a relation or a table that is no partition: the declared table itself, a
// declared partition, or a partition below one. The counts of each relation
// are its own, so insertions into the other partitions of the tree do not
// count.
func (s *Session) insertedIntoSync(oid uint32, now relationCounts) bool {
	for _, lt := range s.loaded {
		if !lt.sync || lt.top != oid {
			continue
		}
		for _, rel := range lt.tree {
			if now[rel].inserted > s.writtenBefore[rel].inserted {
				return true
			}
		}
	}
	return false
}

// counted returns n with the singular or the plural noun, as in "2
// deletions".
func counted(n int64, one, many string) string {
	return strconv.FormatInt(n, 10) + " " + plural(n, one, many)
}
