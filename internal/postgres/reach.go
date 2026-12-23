package postgres

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// The allowance of the actions ON UPDATE (ADR-0084, ADR-0088, ADR-0089): the
// updates that the actions ON UPDATE CASCADE, SET NULL, and SET DEFAULT of
// foreign keys make in the rows of declared tables that the plan writes,
// which the bounds of the updates of the check of the counts hold beyond the
// rows to update of the plan. The first write of an apply records, before
// its statement, the rows that the actions reach (reachRecord), and the
// update of each declared table notes, before its statement, which columns
// of the keys changed in those rows since (noteSQL). The check joins them
// with the rows that the statements of the apply wrote, which the pick of
// each write recorded, so that the allowance counts what the apply observed
// of its own writes rather than what it predicted.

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
// row of the declared table of the pair; for each key of keys in its
// order, "e1", "e2", and so on, whether the declaration holds, in each
// column of the key that it names, the value that the row stores, so that
// the update of the table leaves the columns of the key as they are; for
// each key of a group of two keys or more, "c1", "c2", and so on, by the
// number of the key in keys, whether its action changes in the row a column
// that another key of the group holds too (changesShared); and, in a table
// whose rows the plan updates and whose match key no key holds (keyMoves),
// for each key with columns of its own (own), the values that those columns
// stored, in "o1", "o2", and so on (ownNames), and "n1", "n2", and so on, by
// the number of the key in keys, false until the update of the table notes
// whether one of them holds another value right before its statement
// (noteSQL, ADR-0089).
type reachRecord struct {
	table declaration.TableName
	temp  string
	// create is the statement that creates temp from the rows, and note the
	// statement that notes the columns of own that changed, or "" where no
	// key has a column of its own.
	create, note string
	pairs        []reachPair
	// keys holds the keys of pairs, each once, in the order of their first
	// pair.
	keys []int
	// groups holds the keys that share columns, by their numbers in keys,
	// in the order of their first key: two keys of a group share a column,
	// or each shares one with a third key of the group. A key that shares
	// no column with another one is a group of its own.
	groups [][]int
	// own holds, for each key of keys, the columns of the key that no other
	// key whose rows can be rows of the table holds (ownColumns), or none
	// where the table gets no note.
	own [][]string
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
		noting := updates && !lt.keyMoves(keys)
		var reaches, keeps []string
		for i := range keys {
			k := &keys[i]
			if len(k.ops) == 0 || !lt.within(k.relName) || !lt.meta.readable(k.columns) {
				continue
			}
			reached := false
			for _, ref := range names {
				if cond := s.reachOne(k, ref, nil); cond != "" {
					r.pairs = append(r.pairs, reachPair{key: i, ref: ref})
					reaches = append(reaches, cond)
					reached = true
				}
			}
			if reached {
				r.keys = append(r.keys, i)
				keeps = append(keeps, lt.keepsKey(k))
				var own []string
				if noting {
					own = lt.ownColumns(keys, i)
				}
				r.own = append(r.own, own)
			}
		}
		if len(r.pairs) == 0 {
			continue
		}
		r.groups = keyGroups(keys, r.keys)
		changes := make([]string, len(r.keys))
		for _, g := range r.groups {
			if len(g) < 2 {
				continue
			}
			for _, e := range g {
				changes[e] = s.changesShared(keys, r, g, e)
			}
		}
		r.temp = s.nextTemp()
		r.create = lt.reachSQL(r.temp, updates, deletes, reaches, keeps, changes, r.own)
		if noting {
			r.note = lt.noteSQL(r.temp, r.own)
		}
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
// action finds the referencing rows. With of, only the referenced columns
// that pair with the columns of of in the key count as changed.
func (s *Session) reachOne(k *updateKey, ref declaration.TableName, of []string) string {
	rt := s.loaded[ref]
	if !rt.within(k.refName) || rt.updates == 0 || !rt.meta.readable(k.refColumns) {
		return ""
	}
	var differs []string
	for _, col := range rt.c.compare {
		j := slices.Index(k.refColumns, col.name)
		if j >= 0 && (of == nil || slices.Contains(of, k.columns[j])) {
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

// keyGroups returns the keys of a reachRecord, by their numbers in held,
// which holds their numbers in keys, grouped by the columns that they share:
// the keys of a group are linked by keys that share a column of the table,
// and a key that shares none is a group of its own. The groups come in the
// order of their first key, and the keys of each in their order in held.
func keyGroups(keys []updateKey, held []int) [][]int {
	group := make([]int, len(held))
	for e := range held {
		group[e] = e
	}
	root := func(e int) int {
		for group[e] != e {
			e = group[e]
		}
		return e
	}
	for e := range held {
		for f := e + 1; f < len(held); f++ {
			if slices.ContainsFunc(keys[held[e]].columns, func(c string) bool { return slices.Contains(keys[held[f]].columns, c) }) {
				a, b := root(e), root(f)
				group[max(a, b)] = min(a, b)
			}
		}
	}
	var out [][]int
	at := make(map[int]int)
	for e := range held {
		r := root(e)
		if i, ok := at[r]; ok {
			out[i] = append(out[i], e)
			continue
		}
		at[r] = len(out)
		out = append(out, []int{e})
	}
	return out
}

// changesShared returns the condition that the action of the key e of the
// group g of the record r, by its number in r.keys, changes in the stored
// row s a column of the key that another key of the group holds too: the
// action of the other key, which finds the row by the value that the column
// held before, then no longer finds it. SET NULL changes every column of the
// key. SET DEFAULT writes every column of the key, and is taken to change
// each, since the apply does not read the default, which can be volatile:
// one that writes the value that a shared column holds leaves the other
// action its row, and the row has more updates than the group counts.
// CASCADE is taken to change a column where the plan changes the referenced
// column that pairs with it, in a row that s references, through a declared
// table of the pairs of the key, and "false" is returned where no such table
// compares a referenced column that pairs with a shared column: a trigger of
// the referenced table that changes a referenced column that the plan does
// not change makes the cascade change the column all the same, which the
// condition does not see.
func (s *Session) changesShared(keys []updateKey, r reachRecord, g []int, e int) string {
	k := &keys[r.keys[e]]
	if k.action != "CASCADE" {
		return "true"
	}
	var shared []string
	for _, f := range g {
		if f == e {
			continue
		}
		for _, c := range keys[r.keys[f]].columns {
			if slices.Contains(k.columns, c) && !slices.Contains(shared, c) {
				shared = append(shared, c)
			}
		}
	}
	var parts []string
	for _, p := range r.pairs {
		if p.key != r.keys[e] {
			continue
		}
		if cond := s.reachOne(k, p.ref, shared); cond != "" {
			parts = append(parts, cond)
		}
	}
	if len(parts) == 0 {
		return "false"
	}
	return strings.Join(parts, " OR ")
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

// ownColumns returns the columns of the key keys[i] that no other key of
// keys whose rows can be rows of the table holds: a key of the table, of a
// partitioned table above it, or of a partition below it (sharesRows),
// whether or not it reaches a row of a record. keys holds the keys whose
// actions ON UPDATE the updates of the plan can fire, directly or through
// other actions (Session.updateKeys); a key whose referenced column only a
// trigger changes is not among them. Each action writes the columns of its
// key alone, so, where no other writer changes the row, as a trigger, a
// rule, an event trigger, or a function with a side effect that a statement
// evaluates, as a default of a column, a column of the result that holds
// another value right before the update of the apply was written by the
// action of keys[i] (ADR-0089).
func (lt *loadedTable) ownColumns(keys []updateKey, i int) []string {
	var out []string
	for _, c := range keys[i].columns {
		shared := false
		for j := range keys {
			if j != i && lt.sharesRows(keys[j].relName) && slices.Contains(keys[j].columns, c) {
				shared = true
				break
			}
		}
		if !shared {
			out = append(out, c)
		}
	}
	return out
}

// sharesRows reports whether a row of the relation name can be a row of the
// table: name is the table, a partitioned table above it, or a partition
// below it.
func (lt *loadedTable) sharesRows(name declaration.TableName) bool {
	return lt.within(name) || slices.Contains(lt.meta.partitions, name)
}

// keyMoves reports whether a key of keys whose rows can be rows of the table
// (sharesRows) holds a column of the match key of the table: its action can
// then change the key by which the note of the update finds a recorded row,
// and the insert of the apply can put another row at the key that the row
// held, so the table gets no note (noteSQL, ADR-0089).
func (lt *loadedTable) keyMoves(keys []updateKey) bool {
	for _, k := range keys {
		if !lt.sharesRows(k.relName) {
			continue
		}
		for _, c := range lt.c.key {
			if slices.Contains(k.columns, c.name) {
				return true
			}
		}
	}
	return false
}

// ownNames returns, for the columns own of each key of a reachRecord, the
// columns of the record that hold their values before the first write: "o1",
// "o2", and so on, in the order of the keys and then of their columns.
func ownNames(own [][]string) [][]string {
	out := make([][]string, len(own))
	n := 0
	for e, columns := range own {
		for range columns {
			n++
			out[e] = append(out[e], quoteIdent("o"+strconv.Itoa(n)))
		}
	}
	return out
}

// noteSQL returns the statement that notes, in the temporary table temp of
// a reachRecord of the table, whose keys have the columns own of their own,
// for each recorded row to update that the table still holds by its match
// key, which no action holds (keyMoves), and for each key with columns of
// its own, whether one of them holds another value than the record: "n1",
// "n2", and so on, by the number of the key. It runs in the batch of the
// update of the table, after its pick and before its statement
// (Session.noteReach). It compares the images of the values, as the
// operator *<> of records does, and not by an equality of their types: a
// column of a key need not be declared, and the question is whether a write
// wrote another value. Both sides are cast to pg_catalog.record: without
// the casts, PostgreSQL compares the rows column by column, and finds no
// operator *<> of the types of the columns. NULL equals NULL there, and a
// type modifier makes no difference. It returns "" where no key has a
// column of its own.
func (lt *loadedTable) noteSQL(temp string, own [][]string) string {
	var sets []string
	for e, names := range ownNames(own) {
		if len(names) == 0 {
			continue
		}
		stored := make([]string, len(names))
		recorded := make([]string, len(names))
		for m, name := range names {
			stored[m] = storedAlias + "." + quoteIdent(own[e][m])
			recorded[m] = reachAlias + "." + name
		}
		sets = append(sets, quoteIdent("n"+strconv.Itoa(e+1))+" = ROW("+strings.Join(stored, ", ")+")::pg_catalog.record OPERATOR(pg_catalog.*<>) ROW("+
			strings.Join(recorded, ", ")+")::pg_catalog.record")
	}
	if len(sets) == 0 {
		return ""
	}
	keys := make([]string, len(lt.c.key))
	for i, k := range lt.c.key {
		keys[i] = equalExpr(k.eq, reachAlias+"."+pickedKey(i), storedAlias+"."+quoteIdent(k.name))
	}
	return "UPDATE " + temp + " AS " + reachAlias + " SET " + strings.Join(sets, ", ") + " FROM " + lt.c.stored + " AS " + storedAlias +
		" WHERE NOT " + reachAlias + "." + quoteIdent("deleted") + " AND " + strings.Join(keys, " AND ")
}

// reachSQL returns the statement that creates the temporary table temp of a
// reachRecord of the table: the stored rows that reaches, the conditions of
// its pairs, holds for at least one pair, among the rows that the plan
// updates, with updates, and those that it deletes, with deletes, with the
// conditions keeps of its keys, the conditions changes of the keys of its
// groups of two keys or more, "" for the others, and the values of the
// columns own of each key, with its note, false.
func (lt *loadedTable) reachSQL(temp string, updates, deletes bool, reaches, keeps, changes []string, own [][]string) string {
	c := lt.c
	columns := []string{c.pickKeys(), declaredAlias + ".ctid IS NULL AS " + quoteIdent("deleted")}
	for j, r := range reaches {
		columns = append(columns, r+" AS "+quoteIdent("r"+strconv.Itoa(j+1)))
	}
	for j, e := range keeps {
		columns = append(columns, e+" AS "+quoteIdent("e"+strconv.Itoa(j+1)))
	}
	for j, ch := range changes {
		if ch != "" {
			columns = append(columns, ch+" AS "+quoteIdent("c"+strconv.Itoa(j+1)))
		}
	}
	for e, names := range ownNames(own) {
		for m, name := range names {
			columns = append(columns, storedAlias+"."+quoteIdent(own[e][m])+" AS "+name)
		}
		if len(names) > 0 {
			columns = append(columns, "false AS "+quoteIdent("n"+strconv.Itoa(e+1)))
		}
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
	if len(s.records()) == 0 {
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

// records returns the records of the rows that the actions ON UPDATE reach,
// which it builds at its first call (reachRecords): the first write of the
// apply queues them (recordReach), and an update builds its note from them
// before that, where it is the first write (noteReach).
func (s *Session) records() []reachRecord {
	if !s.reachBuilt {
		s.reachBuilt = true
		s.reach = s.reachRecords(s.updateKeys)
	}
	return s.reach
}

// noteReach returns the statement of the batch of the update of the table
// that notes, after its pick and before its statement, which columns of
// their own of the keys of the actions ON UPDATE changed in the rows of its
// record since the first write (noteSQL, ADR-0089), and false where the
// table has no record, no key with a column of its own, or a key that holds
// a column of its match key (keyMoves). The update puts it after its pick,
// and the first write puts the records between the two (recordReach), so it
// reads the record of the batch.
//
// The statement reads columns of keys that the declaration need not name,
// which an event trigger that fires for a DDL command of the apply, as the
// creation of a pick, can rename or drop: its error then says so, and names
// the event triggers that can have fired for the creation of a temporary
// table from a query (nameCommandTriggers).
func (s *Session) noteReach(lt *loadedTable) (batchStatement, bool) {
	for _, r := range s.records() {
		if r.table == lt.meta.name && r.note != "" {
			what := "note which columns of the keys of the actions ON UPDATE of foreign keys changed in the rows of table " + r.table.String() +
				" before its update"
			return batchStatement{
				what: what, sql: r.note, after: createTableAs,
				explain: func(err *pgconn.PgError) error {
					if err.Code != undefinedColumn {
						return nil
					}
					return &writeError{statement: what, err: err, advice: "a column of a foreign key of the table changed after the apply read it, " +
						"as an event trigger that fires for a command of the apply can do: find what changes the table, and change it"}
				},
			}, true
		}
	}
	return batchStatement{}, false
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
// row still. Each action writes the row once, but where two keys share a
// column of the row, the action of one can change it, and the action of the
// other, which finds the row by the value that the column held before, then
// writes nothing: the keys of a group (keyGroups) give 1 where a key that
// counts changes such a column in the row (changesShared), and the number of
// their keys that count otherwise. Where every group gives 0, the row gives
// 1 where a key that reaches it has columns of its own that held another
// value right before the update of the table (noteSQL, ADR-0089): the row
// was written before that update, as by an action whose referenced row
// another action changed in a statement of its own, which the order of the
// updates does not show. That 1 is all the row gives the actions then, so
// one write of the row, by whatever wrote it, takes it, and no room is left
// for a write of another row. Where the update of the apply then finds the
// row as declared and writes nothing, one of those writes stands for the
// update that the plan shows; where it writes the row, all of them come on
// top. So a row to update gives the number of the keys that count for it,
// less 1, plus 1 where the update of the apply wrote the row, and never less
// than 0.
//
// A row to delete gives the number of the keys that reach it, grouped in
// the same way, but only where the deletion of the apply deleted the row
// itself (deletedRow): every deletion runs after every update, so the
// actions have run by then, and a row that another write deleted first may
// have gone before an action could write it.
func (s *Session) allowanceSQL() string {
	plus, minus := " OPERATOR(pg_catalog.+) ", " OPERATOR(pg_catalog.-) "
	parts := make([]string, 0, len(s.reach))
	for i, r := range s.reach {
		lt := s.loaded[r.table]
		counts := make([]string, len(r.keys))
		reaches := make([]string, len(r.keys))
		var deleting []string
		for e, key := range r.keys {
			var count, reach []string
			for j, p := range r.pairs {
				if p.key != key {
					continue
				}
				col := reachAlias + "." + quoteIdent("r"+strconv.Itoa(j+1))
				reach = append(reach, col)
				if s.updatedBefore(p.ref, r.table) {
					count = append(count, col)
				} else {
					count = append(count, "("+col+" AND "+reachAlias+"."+quoteIdent("e"+strconv.Itoa(e+1))+")")
				}
			}
			counts[e] = strings.Join(count, " OR ")
			reaches[e] = strings.Join(reach, " OR ")
			deleting = append(deleting, "CASE WHEN pg_catalog.bool_or("+reachAlias+".deleted AND ("+reaches[e]+")) THEN '"+strconv.Itoa(key)+"' END")
		}
		counted := "(" + strings.Join(groupCounts(r.groups, counts), plus) + ")"
		if noted := r.noted(reaches); noted != "" {
			counted += plus + "(CASE WHEN " + counted + " OPERATOR(pg_catalog.=) 0 AND (" + noted + ") THEN 1 ELSE 0 END)"
		}
		reached := groupCounts(r.groups, reaches)
		written := "(CASE WHEN " + lt.pickedRow(s.updatePicks[r.table]) + " THEN 1 ELSE 0 END)"
		updates := "CASE WHEN NOT " + reachAlias + ".deleted THEN GREATEST(" + counted + plus + written + minus + "1, 0) END"
		deletes := "CASE WHEN " + reachAlias + ".deleted AND " + lt.deletedRow(s.deletePicks[r.table]) + " THEN " + strings.Join(reached, plus) + " END"
		parts = append(parts, "SELECT "+strconv.Itoa(i)+", COALESCE(pg_catalog.sum("+updates+"), 0), COALESCE(pg_catalog.sum("+deletes+"), 0), "+
			"pg_catalog.concat_ws(',', "+strings.Join(deleting, ", ")+") FROM "+r.temp+" AS "+reachAlias)
	}
	return strings.Join(parts, " UNION ALL ")
}

// groupCounts returns, for each group of groups, the number of its keys
// whose conditions of conds, by their numbers in the record, hold for the
// row x of a reachRecord: 1 or 0 for a group of one key, and, for a group of
// two keys or more, 1 where a key whose condition holds changes a column
// that another key of the group holds ("c1", "c2", and so on).
func groupCounts(groups [][]int, conds []string) []string {
	out := make([]string, len(groups))
	for i, g := range groups {
		ones := make([]string, len(g))
		changes := make([]string, len(g))
		for j, e := range g {
			ones[j] = "(CASE WHEN " + conds[e] + " THEN 1 ELSE 0 END)"
			changes[j] = "((" + conds[e] + ") AND " + reachAlias + "." + quoteIdent("c"+strconv.Itoa(e+1)) + ")"
		}
		if len(g) == 1 {
			out[i] = ones[0]
			continue
		}
		out[i] = "(CASE WHEN " + strings.Join(changes, " OR ") + " THEN 1 ELSE " + strings.Join(ones, " OPERATOR(pg_catalog.+) ") + " END)"
	}
	return out
}

// noted returns the condition that a key of the record whose condition of
// reaches, by its number in r.keys, holds for the row x has a note that
// holds ("n1", "n2", and so on, noteSQL), or "" where no key of the record
// has a column of its own.
func (r reachRecord) noted(reaches []string) string {
	var conds []string
	for e := range r.keys {
		if len(r.own[e]) > 0 {
			conds = append(conds, "(("+reaches[e]+") AND "+reachAlias+"."+quoteIdent("n"+strconv.Itoa(e+1))+")")
		}
	}
	return strings.Join(conds, " OR ")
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
