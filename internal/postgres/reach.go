package postgres

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// The allowance of the actions ON UPDATE (ADR-0084, ADR-0088): the updates
// that the actions ON UPDATE CASCADE, SET NULL, and SET DEFAULT of foreign
// keys make in the rows of declared tables that the plan writes, which the
// bounds of the updates of the check of the counts hold beyond the rows to
// update of the plan. The first write of an apply records, before its
// statement, the rows that the actions reach (reachRecord), and the check
// joins them with the rows that the statements of the apply wrote, which
// the pick of each write recorded, so that the allowance counts what the
// apply observed of its own writes rather than what it predicted.

// reachAlias is the alias of a row of the temporary table of a reachRecord.
const reachAlias = "x"

// reachPair is a foreign key of a reachRecord, by its number in
// Session.updateKeys, and a declared table of its referenced relation
// through whose rows the action of the key reaches rows of the declared
// table of the record.
type reachPair struct {
	key int
	ref declaration.TableName
}

// reachRecord is the temporary table in which the first write of an apply
// records, by the values that they hold before it, the stored rows of a
// declared table that the actions ON UPDATE of the foreign keys of
// Session.updateKeys reach, and that the plan updates, in whatever column,
// or, in a table of mode sync, deletes (ADR-0088).
//
// A row holds the key of the stored row in the columns "k1", "k2", and so
// on, typed as the columns of the match key, as the pick of a write holds it
// (pickKeys), so that the check finds the same row in the picks of the
// update and of the deletion of the table; "deleted", true for a row that
// the plan deletes; for each pair of pairs in its order, "r1", "r2", and so
// on, whether the action of the key of the pair reaches the row through a
// row of the declared table of the pair; and for each key of keys in its
// order, "e1", "e2", and so on, whether the declaration holds, in each
// column of the key that it names, the value that the row stores, so that
// the update of the table leaves the columns of the key as they are.
type reachRecord struct {
	table declaration.TableName
	temp  string
	// create is the statement that creates temp from the rows.
	create string
	pairs  []reachPair
	// keys holds the keys of pairs, each once, in the order of their first
	// pair.
	keys []int
}

// actionAllowance is what the records of one declared table give the
// bounds of the counts after the writes (Session.readAllowance): the
// updates that the actions ON UPDATE make beyond the rows to update of the
// plan, the updates that they make in rows that the deletion of the apply
// deleted, and the keys, by their numbers in Session.updateKeys, whose
// actions reach rows that the plan deletes.
type actionAllowance struct {
	updates, deletes int64
	deleteKeys       []int
}

// reachRecords returns the records of the rows that the actions of keys
// reach, one for each declared table whose rows a key with operators that
// can be named reaches, that the role may read the columns of the key of,
// and that has rows to update or, in mode sync, rows to delete.
//
// A row references a row by the values that it holds before the first
// write, by the operators of the key, and by the collation by which the
// action finds the rows (actionCollation), as the action finds it, so a row
// with NULL in a column of the key references none. The referenced row is a
// stored row of a declared table of the referenced relation whose
// referenced columns the plan changes (reachOne). Where the read cannot
// establish that a row is reached, the row is not recorded, and the check
// errs on the side of stopping: a column of the key that the role may not
// read, an operator that cannot be named, a declared table above the
// relation of the key, whose other rows the key does not hold, and a
// referenced row whose referenced columns only an action changes.
func (s *Session) reachRecords(keys []updateKey) []reachRecord {
	names := sortedNames(s.loaded)
	var out []reachRecord
	for _, name := range names {
		lt := s.loaded[name]
		updates := lt.updates > 0 && len(lt.c.compare) > 0
		deletes := lt.sync && lt.deletes > 0
		if !updates && !deletes {
			continue
		}
		r := reachRecord{table: name}
		var reaches, keeps []string
		for i := range keys {
			k := &keys[i]
			if len(k.ops) == 0 || !lt.within(k.relName) || !lt.meta.readable(k.columns) {
				continue
			}
			reached := false
			for _, ref := range names {
				if cond := s.reachOne(k, ref); cond != "" {
					r.pairs = append(r.pairs, reachPair{key: i, ref: ref})
					reaches = append(reaches, cond)
					reached = true
				}
			}
			if reached {
				r.keys = append(r.keys, i)
				keeps = append(keeps, lt.keepsKey(k))
			}
		}
		if len(r.pairs) == 0 {
			continue
		}
		r.temp = s.nextTemp()
		r.create = lt.reachSQL(r.temp, updates, deletes, reaches, keeps)
		out = append(out, r)
	}
	return out
}

// Aliases of a referenced row in the conditions of reachOne: p is the
// stored row, and q its declared row.
const (
	referencedAlias         = "p"
	referencedDeclaredAlias = "q"
)

// reachOne returns the condition that the stored row s references, through
// the key k, by the operators of the key, a stored row p of the declared
// table ref of the referenced relation of k whose referenced columns the
// plan changes, or "" where ref holds no such row that the read can
// establish: ref is not within the referenced relation, has no rows to
// update, or does not compare a referenced column, or the role may not read
// the referenced columns. The comparison takes the collation by which the
// action finds the referencing rows.
func (s *Session) reachOne(k *updateKey, ref declaration.TableName) string {
	rt := s.loaded[ref]
	if !rt.within(k.refName) || rt.updates == 0 || !rt.meta.readable(k.refColumns) {
		return ""
	}
	var differs []string
	for _, col := range rt.c.compare {
		if slices.Contains(k.refColumns, col.name) {
			differs = append(differs, differsExpr(col.eq, referencedAlias+"."+quoteIdent(col.name), referencedDeclaredAlias+"."+quoteIdent(col.name)))
		}
	}
	if len(differs) == 0 {
		return ""
	}
	refs := make([]string, len(k.columns))
	for j, column := range k.columns {
		refs[j] = equalExpr(k.ops[j], referencedAlias+"."+quoteIdent(k.refColumns[j]), collated(storedAlias+"."+quoteIdent(column), k.reachCollations[j]))
	}
	return "EXISTS (SELECT FROM " + rt.c.stored + " AS " + referencedAlias + " JOIN " + rt.c.declared + " AS " + referencedDeclaredAlias +
		" ON " + rt.c.matchWith(referencedDeclaredAlias, referencedAlias) + " WHERE (" + strings.Join(differs, " OR ") + ") AND " + strings.Join(refs, " AND ") + ")"
}

// keepsKey returns the condition that the declared row d holds, in each
// column of the key k that the declaration of the table names, the value
// that the stored row s holds, by the equality by which the update of the
// table compares it: the update then leaves those columns as they are, and
// an action that runs after it finds the row by them still.
func (lt *loadedTable) keepsKey(k *updateKey) string {
	var differs []string
	for _, col := range lt.c.compare {
		if slices.Contains(k.columns, col.name) {
			differs = append(differs, lt.c.differs(col))
		}
	}
	if len(differs) == 0 {
		return "true"
	}
	return "NOT (" + strings.Join(differs, " OR ") + ")"
}

// reachSQL returns the statement that creates the temporary table temp of a
// reachRecord of the table: the stored rows that reaches, the conditions of
// its pairs, holds for at least one pair, among the rows that the plan
// updates, with updates, and those that it deletes, with deletes, with the
// conditions keeps of its keys.
func (lt *loadedTable) reachSQL(temp string, updates, deletes bool, reaches, keeps []string) string {
	c := lt.c
	columns := []string{c.pickKeys(), declaredAlias + ".ctid IS NULL AS " + quoteIdent("deleted")}
	for j, r := range reaches {
		columns = append(columns, r+" AS "+quoteIdent("r"+strconv.Itoa(j+1)))
	}
	for j, e := range keeps {
		columns = append(columns, e+" AS "+quoteIdent("e"+strconv.Itoa(j+1)))
	}
	var kinds []string
	if updates {
		differs := make([]string, len(c.compare))
		for i, col := range c.compare {
			differs[i] = c.differs(col)
		}
		kinds = append(kinds, declaredAlias+".ctid IS NOT NULL AND ("+strings.Join(differs, " OR ")+")")
	}
	if deletes {
		kinds = append(kinds, declaredAlias+".ctid IS NULL")
	}
	return "CREATE TEMPORARY TABLE " + temp + " ON COMMIT DROP AS SELECT " + strings.Join(columns, ", ") +
		" FROM " + c.stored + " AS " + storedAlias + " LEFT JOIN " + c.declared + " AS " + declaredAlias + " ON " + c.match() +
		" WHERE (" + strings.Join(kinds, " OR ") + ") AND (" + strings.Join(reaches, " OR ") + ")"
}

// recordReach returns prepare, the statements of the batch of a write of an
// apply, with the statements that create the records of the rows that the
// actions ON UPDATE reach after the first of them that reads nothing, its
// pick, where the write is the first of the apply: the records hold the
// rows by the values that they hold before the first write, in the round
// trip of that write (ADR-0088). Each is a DDL command of kortopi, whose
// error names the event triggers that can have fired for it (ADR-0082).
func (s *Session) recordReach(prepare []batchStatement) []batchStatement {
	if s.reachRecorded {
		return prepare
	}
	s.reachRecorded = true
	s.reach = s.reachRecords(s.updateKeys)
	if len(s.reach) == 0 {
		return prepare
	}
	statements := make([]batchStatement, len(s.reach))
	for i, r := range s.reach {
		statements[i] = batchStatement{
			what: "record the rows of table " + r.table.String() + " that the actions ON UPDATE of foreign keys reach", sql: r.create, command: createTableAs,
		}
	}
	at := slices.IndexFunc(prepare, func(p batchStatement) bool { return p.read == nil }) + 1
	if at == 0 {
		at = len(prepare)
	}
	return slices.Insert(slices.Clone(prepare), at, statements...)
}

// updatedBefore reports whether the update of the declared table ref ran
// before the update of the declared table table, or ran where the update of
// table did not.
func (s *Session) updatedBefore(ref, table declaration.TableName) bool {
	first, ok := s.updated[ref]
	then, okThen := s.updated[table]
	return ok && (!okThen || first < then)
}

// allowanceWhat says what the read of allowanceSQL does, in its errors.
const allowanceWhat = "read the rows that the actions ON UPDATE of foreign keys reached and the apply wrote"

// allowanceSQL returns the read, after the writes of an apply, of what the
// records of the session give the bounds of the counts (ADR-0088): for each
// record, by its number, a row with the allowance of the rows to update,
// that of the rows to delete, and the numbers of the keys whose actions
// reach rows to delete, joined with commas. It returns "" where the session
// holds no record.
//
// A key counts for a row to update where its action writes the row: where
// the update of the declared table of its referenced row ran before the
// update of the table of the row, so that the action, which runs at the end
// of that statement, finds the row by the values that it held before the
// first write; or, where it ran after it, or in the same statement, as for a
// key of a table to itself, where the update of the table leaves the
// columns of the key in the row as they are, so that the action finds the
// row still. Each action writes the row once. Where the update of the apply
// then finds the row as declared and writes nothing, one of those writes
// stands for the update that the plan shows; where it writes the row, all of
// them come on top. So a row to update gives the number of the keys that
// count for it, less 1, plus 1 where the update of the apply wrote the row,
// and never less than 0.
//
// A row to delete gives the number of the keys that reach it, but only where
// the deletion of the apply deleted the row itself (deletedRow): every
// deletion runs after every update, so the actions have run by then, and a
// row that another write deleted first may have gone before an action could
// write it.
func (s *Session) allowanceSQL() string {
	plus, minus := " OPERATOR(pg_catalog.+) ", " OPERATOR(pg_catalog.-) "
	parts := make([]string, 0, len(s.reach))
	for i, r := range s.reach {
		lt := s.loaded[r.table]
		var counted, reached, deleting []string
		for e, key := range r.keys {
			var counts, reaches []string
			for j, p := range r.pairs {
				if p.key != key {
					continue
				}
				col := reachAlias + "." + quoteIdent("r"+strconv.Itoa(j+1))
				reaches = append(reaches, col)
				if s.updatedBefore(p.ref, r.table) {
					counts = append(counts, col)
				} else {
					counts = append(counts, "("+col+" AND "+reachAlias+"."+quoteIdent("e"+strconv.Itoa(e+1))+")")
				}
			}
			counted = append(counted, "(CASE WHEN "+strings.Join(counts, " OR ")+" THEN 1 ELSE 0 END)")
			reached = append(reached, "(CASE WHEN "+strings.Join(reaches, " OR ")+" THEN 1 ELSE 0 END)")
			deleting = append(deleting, "CASE WHEN pg_catalog.bool_or("+reachAlias+".deleted AND ("+strings.Join(reaches, " OR ")+")) THEN '"+strconv.Itoa(key)+"' END")
		}
		written := "(CASE WHEN " + lt.pickedRow(s.updatePicks[r.table]) + " THEN 1 ELSE 0 END)"
		updates := "CASE WHEN NOT " + reachAlias + ".deleted THEN GREATEST(" + strings.Join(counted, plus) + plus + written + minus + "1, 0) END"
		deletes := "CASE WHEN " + reachAlias + ".deleted AND " + lt.deletedRow(s.deletePicks[r.table]) + " THEN " + strings.Join(reached, plus) + " END"
		parts = append(parts, "SELECT "+strconv.Itoa(i)+", COALESCE(pg_catalog.sum("+updates+"), 0), COALESCE(pg_catalog.sum("+deletes+"), 0), "+
			"pg_catalog.concat_ws(',', "+strings.Join(deleting, ", ")+") FROM "+r.temp+" AS "+reachAlias)
	}
	return strings.Join(parts, " UNION ALL ")
}

// pickedRow returns the condition that the pick picked, the temporary table
// of the pick of a write of the table, holds the row of a reachRecord, by
// the key of the row, with the equality of the match key, as the write
// matches a picked row with a stored row (storedPicked), or false where the
// table had no such write.
func (lt *loadedTable) pickedRow(picked string) string {
	if picked == "" {
		return "false"
	}
	parts := make([]string, len(lt.c.key))
	for i, k := range lt.c.key {
		parts[i] = equalExpr(k.eq, pickedAlias+"."+pickedKey(i), reachAlias+"."+pickedKey(i))
	}
	return "EXISTS (SELECT FROM " + picked + " AS " + pickedAlias + " WHERE " + strings.Join(parts, " AND ") + ")"
}

// deletedRow returns the condition that the deletion of the table, whose
// pick is picked, deleted the row to delete of a reachRecord: the pick holds
// the row by its key (pickedRow), or the deletion deleted as many rows as the
// plan deletes from the table. The second holds a row whose match key an
// action changed, which the pick holds by its new key. A row that another
// write deleted first is then held to the bound of the deletions, which the
// deletion of another row in its place exceeds. It returns false where the
// table had no deletion.
func (lt *loadedTable) deletedRow(picked string) string {
	if picked == "" {
		return "false"
	}
	return "((SELECT pg_catalog.count(*) FROM " + picked + ") OPERATOR(pg_catalog.>=) " + strconv.Itoa(lt.deletes) + " OR " + lt.pickedRow(picked) + ")"
}

// allowanceReading reads the rows of allowanceSQL as a statement of a batch
// of execWrite returns them, in text, for the records of the session.
type allowanceReading struct {
	records []reachRecord
	out     map[declaration.TableName]actionAllowance
	err     error
}

// read reads the result of allowanceSQL.
func (a *allowanceReading) read(res *pgconn.Result) {
	a.out = make(map[declaration.TableName]actionAllowance, len(a.records))
	for _, row := range res.Rows {
		if len(row) != 4 {
			a.err = fmt.Errorf("the statement returned %d columns, not 4", len(row))
			return
		}
		i, err := strconv.Atoi(string(row[0]))
		if err == nil && (i < 0 || i >= len(a.records)) {
			err = fmt.Errorf("the read returned the record number %d of %d", i, len(a.records))
		}
		var al actionAllowance
		if err == nil {
			al.updates, err = strconv.ParseInt(string(row[1]), 10, 64)
		}
		if err == nil {
			al.deletes, err = strconv.ParseInt(string(row[2]), 10, 64)
		}
		for _, key := range strings.Split(string(row[3]), ",") {
			if err != nil || key == "" {
				continue
			}
			var n int
			if n, err = strconv.Atoi(key); err == nil {
				al.deleteKeys = append(al.deleteKeys, n)
			}
		}
		if err != nil {
			a.err = err
			return
		}
		a.out[a.records[i].table] = al
	}
}
