package postgres

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// The check of the rows that the plan does not show (ADR-0090, ADR-0091).
// The allowance of the actions ON UPDATE gives the bounds of the counts
// room, and a write of a row that the plan does not show can take that room
// as well as the action that it was made for. So the first write of an
// apply saves, in its round trip, before its statement and before the
// records of the allowance, the version of every row of the roots of each
// checked tree that the plan does not show: its tableoid, its ctid, and its
// xmin. The roots are the declared tables of the tree that the role may read
// as a whole, and the scanned part of the tree is the roots with the
// partitions below them. After the last write, in the round trip that reads
// the allowance, the check counts the saved rows that the transaction
// deleted or updated: a saved row that the roots no longer hold at its
// tableoid and ctid with its xmin. In the heap, a deletion, an update, and a
// move to another partition leave no version of the row there that the
// transaction sees, while a lock of the row and a write that a
// subtransaction rolled back leave it. The rest of the tree is held to no
// update and no deletion at all, by the counts of the database
// (countCheck.run), so the save reads, and locks, no relation that the plan
// does not read itself: the declared tables, and the partitions of a
// declared partitioned table, are those that the plan reads.
//
// A command that rewrites a relation, as CLUSTER and ALTER TABLE ... SET
// TABLESPACE do, keeps the xmin of each row, and can put another row of the
// same xmin at the place of a saved row, so the save also holds the file
// node of each relation of the tree, and a relation of the scanned part
// whose file node changed counts every saved row of it as written, while a
// relation of the rest whose file node changed stops the apply, whether it
// held rows or not. The read finds the saved rows in the roots alone, so a
// partition that the transaction attaches after the save, with its rows, is
// no part of it, and one that it detaches or drops takes its saved rows
// away: the read also compares the relations of the whole tree, as the
// transaction sees them, with those that the save holds. The scan of a
// partitioned root reads it as the newest catalogs hold it, with a partition
// that another session attached after the snapshot, so the save also holds
// the relations that the newest catalogs hold below each partitioned root
// right before it, and the read compares those of the newest catalogs then
// with both lists of the save: a partition that another session attached
// after the statement before the save is one that neither list holds, whose
// rows the save may not hold, and one that only the newest catalogs held at
// the save and no longer hold is one that the transaction detached or
// dropped. The read finds each root by its name, and stops where the name
// finds no table or another one. A write of the transaction before the save
// changes the rows that the save sees, which no version tells, so the save
// also holds the updates and the deletions that the database counted in
// each relation of the scanned part up to its scan, in the same statement,
// after any event trigger that fires for it at its start.
//
// A tree is checked where a declared table of it has a record of the
// allowance, the settings do not name its top in allow_unplanned_changes,
// and the role may read as a whole every declared table of it whose rows the
// plan writes, by whose system columns the save leaves those rows out
// (wholeReadable). Where the effect of the deletions (ADR-0039), which the
// plan shows, can reach a relation of the tree outside the roots
// (effectOutside), the tree has one root, its top, as under ADR-0090: it is
// then checked where, in addition, the tree holds no foreign table
// (foreignTop), and the role may read the top as a whole, by its name
// (topReadable). Any other tree is held to its counts alone, as before
// ADR-0090.

// treeAlias is the alias of a row of the roots of a checked tree in the
// statements of the check of the versions.
const treeAlias = "t"

// versionRoot is a root of a checked tree, a table whose rows the save
// reads: its OID, its name, and whether it is partitioned, so that the save
// reads its partitions too.
type versionRoot struct {
	oid         uint32
	name        declaration.TableName
	partitioned bool
}

// from returns the relation through which the statements read the rows of
// the root: the partitioned table, or the table alone.
func (r versionRoot) from() string {
	if r.partitioned {
		return quoteTable(r.name)
	}
	return "ONLY " + quoteTable(r.name)
}

// versionSave is the temporary table in which the first write of an apply
// saves the versions of the rows of the roots of a checked tree that the
// plan does not show, by the partitioned table at the top of the tree, or
// the table that is no partition: top, its OID, name, its name, and
// partitioned, whether it is partitioned; roots holds the roots, in the
// order of their names.
//
// A row of a saved version holds "rel", "tid", and "xm", the tableoid, the
// ctid, and the xmin of the row, and NULL in the other columns. A row of a
// relation of the tree holds "rel", its OID, "node", its file node, NULL for
// a relation without storage, "upd" and "del", the updates and the
// deletions that the database counted in it for the transaction up to the
// save, beyond those at the beginning of the transaction (readStart),
// "seen", true for a relation that the transaction sees in the tree
// (treeRelationsSQL), and false for one that only the newest catalogs hold
// below a partitioned root, "scanned", true for a relation of the scanned
// part, and NULL in "tid" and "xm".
//
// newest is the temporary table in which the statement newestCreate, right
// before the save, keeps the relations below the partitioned roots that the
// newest catalogs hold (newestRelationsSQL), and "" for a tree without a
// partitioned root.
type versionSave struct {
	top          uint32
	name         declaration.TableName
	partitioned  bool
	roots        []versionRoot
	temp         string
	create       string
	newest       string
	newestCreate string
}

// lookup reports whether the read finds the saved rows by their place, one
// at a time: where the scanned part is one table that is not partitioned,
// whose rows a scan by ctid finds without a join (ADR-0091).
func (v versionSave) lookup() bool {
	return len(v.roots) == 1 && !v.roots[0].partitioned
}

// partitionedRoots returns the roots of v that are partitioned, below which
// the newest catalogs can hold a partition that the transaction does not
// see.
func (v versionSave) partitionedRoots() []versionRoot {
	var out []versionRoot
	for _, r := range v.roots {
		if r.partitioned {
			out = append(out, r)
		}
	}
	return out
}

// rootNames returns the names of the roots of v.
func (v versionSave) rootNames() []string {
	out := make([]string, len(v.roots))
	for i, r := range v.roots {
		out[i] = r.name.String()
	}
	return out
}

// rootsSQL returns the rows of the roots of v, as a relation of the FROM
// list with the alias treeAlias and the columns rel, tid, and xm: the
// tableoid, the ctid, and the xmin of each row.
func (v versionSave) rootsSQL() string {
	scans := make([]string, len(v.roots))
	for i, r := range v.roots {
		scans[i] = "SELECT u.tableoid, u.ctid, u.xmin FROM " + r.from() + " AS u"
	}
	return "(" + strings.Join(scans, " UNION ALL ") + ") AS " + treeAlias + "(rel, tid, xm)"
}

// rootsArray returns the OIDs of the roots of v as an array literal.
func (v versionSave) rootsArray() string {
	oids := make([]string, len(v.roots))
	for i, r := range v.roots {
		oids[i] = oidLiteral(r.oid)
	}
	return "ARRAY[" + strings.Join(oids, ", ") + "]"
}

// versionSaves returns the saves of the versions of the checked trees, in
// the order of the names of their tops. It runs at the first write of an
// apply, once the records of the allowance are built.
func (s *Session) versionSaves() []versionSave {
	trees := make(map[uint32]versionSave)
	for _, r := range s.reach {
		lt := s.loaded[r.table]
		if lt.top == 0 {
			continue
		}
		if _, named := s.unplannedTops[lt.top]; named {
			continue
		}
		v := versionSave{top: lt.top, name: lt.meta.name, partitioned: lt.meta.partitioned}
		if n := len(lt.meta.partitionOf); n > 0 {
			v.name, v.partitioned = lt.meta.partitionOf[n-1], true
		}
		trees[lt.top] = v
	}
	tops := slices.SortedFunc(maps.Keys(trees), func(a, b uint32) int {
		return strings.Compare(trees[a].name.String(), trees[b].name.String())
	})
	out := make([]versionSave, 0, len(tops))
	for _, top := range tops {
		v := trees[top]
		roots, ok := s.versionRoots(v)
		if !ok {
			continue
		}
		v.roots = roots
		if len(v.partitionedRoots()) > 0 {
			v.newest = s.nextTemp()
			v.newestCreate = "CREATE TEMPORARY TABLE " + v.newest + " ON COMMIT DROP AS " + newestRelationsSQL(v)
		}
		v.temp = s.nextTemp()
		v.create = s.saveSQL(v, s.shownRows(v))
		out = append(out, v)
	}
	return out
}

// versionRoots returns the roots of the tree of v, in the order of their
// names, and false where the tree is not checked: the declared tables of the
// tree that the role may read as a whole. A declared table of the tree that
// the role may not read so leaves the tree unchecked where the plan writes
// its rows, whose versions the save leaves out by their system columns, and
// is held as the rest of the tree otherwise. No root holds a foreign table:
// a plan of a declared table that holds one stops before any write. Where
// the effect of the deletions can reach a relation outside the roots
// (effectOutside), the one root is the top, which the role must then be
// able to read as a whole, by its name, in a tree without a foreign table.
func (s *Session) versionRoots(v versionSave) ([]versionRoot, bool) {
	var roots []versionRoot
	inside := make(map[uint32]bool)
	readable, foreign := true, false
	for _, name := range sortedNames(s.loaded) {
		lt := s.loaded[name]
		if lt.top != v.top {
			continue
		}
		readable = readable && lt.meta.topReadable
		foreign = foreign || lt.meta.foreignTop
		if !lt.meta.wholeReadable {
			if s.planKinds(lt) != "" {
				return nil, false
			}
			continue
		}
		roots = append(roots, versionRoot{oid: lt.meta.oid, name: lt.meta.name, partitioned: lt.meta.partitioned})
		inside[lt.meta.oid] = true
		for _, rel := range lt.tree {
			inside[rel] = true
		}
	}
	if len(roots) == 0 {
		return nil, false
	}
	if s.effectOutside(v.top, inside) {
		if !readable || foreign {
			return nil, false
		}
		return []versionRoot{{oid: v.top, name: v.name, partitioned: v.partitioned}}, true
	}
	return roots, true
}

// effectOutside reports whether the effect of the deletions of an apply that
// deletes (ADR-0039), whose rows the plan shows and the database counts, can
// reach a relation of the tree of top outside the relations of inside: a
// foreign key ON DELETE that the walk of Effects met, whose triggers fire,
// that reaches rows or whose rows the walk could not tell, and whose
// referencing relation lies in the tree and not in inside. The action of a
// key on a partitioned table writes through that table, into any partition
// below it, so a key on a table above a root counts as one outside the roots
// even where the rows that the walk counted all lie in a root: the rows that
// the walk counted are on the server, and the first write reads nothing
// before the save to tell their relations.
func (s *Session) effectOutside(top uint32, inside map[uint32]bool) bool {
	if !s.writesDeletes || s.effect == "" {
		return false
	}
	for _, k := range s.effectMet {
		if k.disabled || k.top != top || inside[k.fromOID] {
			continue
		}
		if k.rows || k.unknown != plan.Known {
			return true
		}
	}
	return false
}

// planKinds returns the condition of the rows of lt that the plan writes
// (writtenKinds): with its updates, and with its deletions in an apply that
// deletes, or "" where the plan writes none of its rows.
func (s *Session) planKinds(lt *loadedTable) string {
	return lt.writtenKinds(lt.updates > 0 && len(lt.c.compare) > 0, s.writesDeletes && lt.sync && lt.deletes > 0)
}

// shownRows returns the queries of the rows of the tree of v that the plan
// shows as written, by their tableoid and ctid in the snapshot: those that
// the updates of the plan write, and those that the deletions of an apply
// that deletes delete, in each declared table of the tree, and the rows of
// the relations of the tree that the effect of those deletions deletes or
// changes (ADR-0039). The role may read each such declared table as a whole
// (versionRoots).
func (s *Session) shownRows(v versionSave) []string {
	var out []string
	for _, name := range sortedNames(s.loaded) {
		lt := s.loaded[name]
		if lt.top != v.top {
			continue
		}
		kinds := s.planKinds(lt)
		if kinds == "" {
			continue
		}
		out = append(out, "SELECT "+storedAlias+".tableoid, "+storedAlias+".ctid FROM "+lt.c.stored+" AS "+storedAlias+
			" LEFT JOIN "+lt.c.declared+" AS "+declaredAlias+" ON "+lt.c.match()+" WHERE "+kinds)
	}
	if s.writesDeletes && s.effect != "" {
		out = append(out, "SELECT e.rel, e.tid FROM "+s.effect+" AS e WHERE (e.kind OPERATOR(pg_catalog.=) '"+kindDeleted+
			"' OR e.kind OPERATOR(pg_catalog.=) '"+kindChanged+"') AND e.rel OPERATOR(pg_catalog.=) ANY (ARRAY(SELECT n.rel FROM ("+
			treeRelationsSQL(v)+") AS n(rel, scanned)))")
	}
	return out
}

// writtenKinds returns the condition that the stored row s, with its
// declared row d of a left join by the match key, is one that the plan
// writes: with updates, a declared row whose compared columns differ, which
// the update of the table writes, and, with deletes, a row that the
// declaration lacks, which its deletion deletes. It returns "" where neither
// holds.
func (lt *loadedTable) writtenKinds(updates, deletes bool) string {
	var kinds []string
	if updates {
		differs := make([]string, len(lt.c.compare))
		for i, col := range lt.c.compare {
			differs[i] = lt.c.differs(col)
		}
		kinds = append(kinds, declaredAlias+".ctid IS NOT NULL AND ("+strings.Join(differs, " OR ")+")")
	}
	if deletes {
		kinds = append(kinds, declaredAlias+".ctid IS NULL")
	}
	if len(kinds) == 0 {
		return ""
	}
	return "(" + strings.Join(kinds, " OR ") + ")"
}

// saveSQL returns the statement that creates the temporary table of v: the
// versions of the rows of the roots, but the rows of excluded, and a row for
// each relation of the tree, as the transaction sees it and as the newest
// catalogs held it below the partitioned roots right before the save, with
// whether it lies in the scanned part, its file node, and what the database
// counted in it for the transaction so far. The counts at the beginning of
// the transaction (readStart) are taken from them in the statement, by their
// numbers, for each relation whatever its tree was then, so that a relation
// that moved to the tree since keeps its start.
//
// The scan of a partitioned root finds the partitions as PostgreSQL does
// for a statement, in the newest catalogs, so it reads the rows of a
// partition that another session attached after the snapshot of the
// transaction, which the transaction does not see in the tree. The list of
// the newest catalogs comes from the statement before the save, not from the
// save itself: PostgreSQL fixes the partitions of the scan when it plans the
// statement, and another session can attach a partition before the statement
// then reads pg_partition_tree, so a list of the save could hold a partition
// whose rows the scan did not read. The plan holds ACCESS SHARE on each
// partition of a declared partitioned table since it read the stored rows,
// which holds off a DETACH PARTITION without CONCURRENTLY and a DROP TABLE of
// it, so the scan reads each of them, and a partition that another session
// attaches between the two statements is one that neither list holds, which
// stops the apply.
//
// The file node of a relation of the scanned part, which the plan holds in
// ACCESS SHARE mode, comes from pg_relation_filenode, which reads the newest
// catalogs: no other session can rewrite such a relation, and the scan of a
// partition that another session attached reads its newest file node. That
// of a relation of the rest of the tree, which the apply does not lock,
// comes from pg_class as the transaction sees it, so that a rewrite of
// another session, which VACUUM FULL can make while the apply runs, is no
// change, and one of the transaction is.
func (s *Session) saveSQL(v versionSave, excluded []string) string {
	minus := " OPERATOR(pg_catalog.-) "
	rows := "SELECT " + treeAlias + ".rel, " + treeAlias + ".tid, " + treeAlias + ".xm, NULL::pg_catalog.oid AS node, NULL::pg_catalog.int8 AS upd, " +
		"NULL::pg_catalog.int8 AS del, NULL::pg_catalog.bool AS seen, NULL::pg_catalog.bool AS scanned FROM " + v.rootsSQL()
	if len(excluded) > 0 {
		rows += " WHERE NOT EXISTS (SELECT FROM (" + strings.Join(excluded, " UNION ALL ") + ") AS o(rel, tid) WHERE o.rel OPERATOR(pg_catalog.=) " +
			treeAlias + ".rel AND o.tid OPERATOR(pg_catalog.=) " + treeAlias + ".tid)"
	}
	updated, deleted := "pg_catalog.pg_stat_get_xact_tuples_updated(r.rel)", "pg_catalog.pg_stat_get_xact_tuples_deleted(r.rel)"
	relations := " FROM (" + savedRelationsSQL(v) + ") AS r(rel, seen, scanned)"
	var starts []string
	for _, rel := range slices.Sorted(maps.Keys(s.writtenStart)) {
		if n := s.writtenStart[rel]; n.updated != 0 || n.deleted != 0 {
			starts = append(starts, fmt.Sprintf("(%d::pg_catalog.oid, %d::pg_catalog.int8, %d::pg_catalog.int8)", rel, n.updated, n.deleted))
		}
	}
	if len(starts) > 0 {
		relations += " LEFT JOIN (VALUES " + strings.Join(starts, ", ") + ") AS st(rel, upd, del) ON st.rel OPERATOR(pg_catalog.=) r.rel"
		updated += minus + "COALESCE(st.upd, 0)"
		deleted += minus + "COALESCE(st.del, 0)"
	}
	return "CREATE TEMPORARY TABLE " + v.temp + " ON COMMIT DROP AS " + rows +
		" UNION ALL SELECT r.rel, NULL, NULL, " + nodeSQL("r") + ", " + updated + ", " + deleted + ", r.seen, r.scanned" + relations
}

// nodeSQL returns the file node of the relation of the row alias of a save,
// or of the relations of savedRelationsSQL, by its columns rel and scanned,
// as saveSQL takes it: from pg_relation_filenode for a relation of the
// scanned part, and from pg_class, as the transaction sees it, for any
// other, NULL for a relation without storage.
func nodeSQL(alias string) string {
	return "CASE WHEN " + alias + ".scanned THEN pg_catalog.pg_relation_filenode(" + alias + ".rel) ELSE (SELECT c.relfilenode FROM pg_catalog.pg_class AS c " +
		"WHERE c.oid OPERATOR(pg_catalog.=) " + alias + ".rel AND c.relfilenode OPERATOR(pg_catalog.<>) 0::pg_catalog.oid) END"
}

// savedRelationsSQL returns the query of the relations of the tree of v that
// the save holds, by their OIDs, with whether the transaction sees each in
// the tree and whether each lies in the scanned part: those that it sees
// (treeRelationsSQL), and, below a partitioned root, those that the newest
// catalogs held right before the save, in the temporary table of v.newest.
func savedRelationsSQL(v versionSave) string {
	seen := "SELECT n.rel, true, n.scanned FROM (" + treeRelationsSQL(v) + ") AS n(rel, scanned)"
	if v.newest == "" {
		return seen
	}
	return "SELECT u.rel, pg_catalog.bool_or(u.seen), pg_catalog.bool_or(u.scanned) FROM (" + seen + " UNION ALL SELECT w.rel, false, true FROM " + v.newest +
		" AS w) AS u(rel, seen, scanned) GROUP BY u.rel"
}

// treeRelationsSQL returns the query of the relations of the tree of v, by
// their OIDs, with whether each lies in the scanned part, a root or below
// one, in two columns, as the transaction sees them: the top itself, and,
// below a partitioned table, every partition at any depth, by a recursive
// read of pg_inherits, but a partition pending detach, which a query of the
// tree leaves out. An ordinary read of the catalogs sees the snapshot of the
// transaction and what the transaction itself changed since, and no
// partition that another session attached after the snapshot, so a
// difference between two such reads is a change of the transaction itself
// (newestRelationsSQL). It reads pg_inherits and no relation of the tree,
// so it takes no lock.
func treeRelationsSQL(v versionSave) string {
	oid, roots := oidLiteral(v.top), v.rootsArray()
	if !v.partitioned {
		return "SELECT " + oid + " AS rel, " + oid + " OPERATOR(pg_catalog.=) ANY (" + roots + ") AS scanned"
	}
	return "WITH RECURSIVE tr(rel, scanned) AS (SELECT " + oid + ", " + oid + " OPERATOR(pg_catalog.=) ANY (" + roots + ") UNION SELECT i.inhrelid, " +
		"tr.scanned OR i.inhrelid OPERATOR(pg_catalog.=) ANY (" + roots + ") FROM pg_catalog.pg_inherits AS i JOIN tr " +
		"ON i.inhparent OPERATOR(pg_catalog.=) tr.rel WHERE NOT i.inhdetachpending) SELECT tr.rel, tr.scanned FROM tr"
}

// newestRelationsSQL returns the query of the relations below the
// partitioned roots of v in the newest catalogs, the roots with them, by
// their OIDs, in one column: pg_partition_tree looks the partitions up as
// PostgreSQL does for a statement, not in the snapshot of the transaction,
// so it also finds a partition that another session attached after the
// snapshot, and takes ACCESS SHARE on each partition, which the plan holds
// already on each partition that it read. ATTACH PARTITION takes SHARE
// UPDATE EXCLUSIVE on the partitioned table, which the ACCESS SHARE of the
// plan does not hold off where the tree has no default partition. It gives
// no row for a relation that no longer exists.
func newestRelationsSQL(v versionSave) string {
	var parts []string
	for _, r := range v.partitionedRoots() {
		oid := oidLiteral(r.oid)
		parts = append(parts, "SELECT "+oid+" AS rel UNION SELECT pt.relid::pg_catalog.oid FROM pg_catalog.pg_partition_tree("+oid+"::pg_catalog.regclass) AS pt")
	}
	return strings.Join(parts, " UNION ")
}

// nameLiteral returns the qualified, quoted name of a table as a literal of
// text, which to_regclass looks up as a statement does, whatever the search
// path is.
func nameLiteral(name declaration.TableName) string {
	text := quoteTable(name)
	if lit, err := literal(plan.Value{Text: text}); err == nil {
		return lit
	}
	// A name of the catalogs is valid UTF-8 in a database whose encoding is
	// UTF-8, which kortopi asks for, and the session pins
	// standard_conforming_strings on.
	return "'" + strings.ReplaceAll(text, "'", "''") + "'"
}

// oidLiteral returns oid as a literal of the type oid.
func oidLiteral(oid uint32) string {
	return strconv.FormatUint(uint64(oid), 10) + "::pg_catalog.oid"
}

// saveWhat says what the save of v does, in its errors.
func (v versionSave) saveWhat() string {
	if len(v.roots) == 1 {
		return "save the versions of the rows of table " + v.roots[0].name.String() + " that the plan does not show"
	}
	return "save the versions of the rows of the tables " + joinAnd(v.rootNames()) + " that the plan does not show"
}

// versionsWhat says what the read of versionsSQL does, in its errors.
const versionsWhat = "read the rows that the plan does not show and the transaction of the apply wrote"

// versionsSQL returns the read, after the writes of an apply, of what the
// saves of the session found, for each save, by its number: the saved rows
// that the roots no longer hold at their tableoid and ctid with their xmin,
// in relations that kept their file node; the relations of saved rows whose
// file node changed, with the relations outside the scanned part whose file
// node changed; the updates and the deletions that the database counted in
// the scanned part before the save; the relations that the transaction sees
// in the tree now and the save does not hold as such, or that the save holds
// as such and the transaction no longer sees there, with those that the
// save holds as only the newest catalogs held them and that the newest
// catalogs no longer hold there; the relations that the newest catalogs hold
// below the partitioned roots and the save does not hold at all, which
// another session attached after the statement before the save; the numbers
// of the roots whose names now find another table than the root, joined by
// commas; and the OIDs of the relations of the scanned part, joined by
// commas, by which the check holds the rest of the tree to no update and no
// deletion (countCheck.run). It returns "" where the session holds no save.
//
// Where the scanned part is one table that is not partitioned (lookup), the
// read finds each saved row by its ctid, with a scan of the table by ctid
// for each, which a subquery that OFFSET 0 keeps from being flattened into a
// join holds to: the read then needs no memory and no temporary file for the
// rows, however many the table holds. That scan is a TID scan whatever the
// database, the role, or the connection sets: the read runs in the pinned
// settings, which hold enable_tidscan on (settings), as a write and the
// commit give it back the value of the session. The settings of the costs
// are not pinned, so a random_page_cost, of the session or of the
// tablespace of the table, at which a scan of the whole table costs less
// than a TID scan still makes the planner scan the table for each saved
// row. Any other scanned part is joined with the saved rows, whose room
// grows with them (ADR-0091).
//
// A relation that the save holds as only the newest catalogs held it is a
// partition that another session attached after the snapshot of the
// transaction, below a partitioned root, and before the statement before the
// save, which takes ACCESS SHARE on it until the commit: no other session
// can then detach it without CONCURRENTLY or drop it, and the newest
// catalogs still hold a partition whose detach another session began with
// CONCURRENTLY after the snapshot. Where the newest catalogs no longer hold
// it, the transaction of the apply detached or dropped it.
func (s *Session) versionsSQL() string {
	parts := make([]string, 0, len(s.versions))
	for i, v := range s.versions {
		x, y, z := reachAlias, "y", "z"
		relations := v.temp + " AS " + y + " WHERE " + y + ".tid IS NULL"
		changed := func(alias string) string {
			return alias + ".node IS NOT NULL AND (" + alias + ".node OPERATOR(pg_catalog.=) " + nodeSQL(alias) + ") IS NOT TRUE"
		}
		var written string
		if v.lookup() {
			root := v.roots[0]
			written = "(SELECT pg_catalog.count(*) FROM " + v.temp + " AS " + x + " LEFT JOIN LATERAL (SELECT " + treeAlias + ".xmin OPERATOR(pg_catalog.=) " + x +
				".xm AS kept FROM " + root.from() + " AS " + treeAlias + " WHERE " + treeAlias + ".ctid OPERATOR(pg_catalog.=) " + x + ".tid OFFSET 0) AS k ON true " +
				"WHERE " + x + ".tid IS NOT NULL AND k.kept IS NOT TRUE AND NOT EXISTS (SELECT FROM " + relations + " AND " + y +
				".rel OPERATOR(pg_catalog.=) " + oidLiteral(root.oid) + " AND " + changed(y) + "))"
		} else {
			written = "(SELECT pg_catalog.count(*) FROM " + v.temp + " AS " + x + " LEFT JOIN " + v.rootsSQL() + " ON " + treeAlias + ".rel OPERATOR(pg_catalog.=) " +
				x + ".rel AND " + treeAlias + ".tid OPERATOR(pg_catalog.=) " + x + ".tid WHERE " + x + ".tid IS NOT NULL AND (" + treeAlias +
				".xm OPERATOR(pg_catalog.=) " + x + ".xm) IS NOT TRUE AND NOT EXISTS (SELECT FROM " + relations + " AND " + y +
				".rel OPERATOR(pg_catalog.=) " + x + ".rel AND " + changed(y) + "))"
		}
		rewritten := "(SELECT pg_catalog.count(*) FROM " + relations + " AND " + changed(y) + " AND (NOT " + y + ".scanned OR EXISTS (SELECT FROM " +
			v.temp + " AS " + z + " WHERE " + z + ".tid IS NOT NULL AND " + z + ".rel OPERATOR(pg_catalog.=) " + y + ".rel)))"
		counted := func(column string) string {
			return "(SELECT COALESCE(pg_catalog.sum(" + y + "." + column + "), 0) FROM " + relations + " AND " + y + ".scanned)"
		}
		moved := "(SELECT pg_catalog.count(*) FROM (SELECT n.rel FROM (" + treeRelationsSQL(v) + ") AS n(rel, scanned)) AS n(rel) FULL JOIN (SELECT " + y +
			".rel FROM " + relations + " AND " + y + ".seen) AS m(rel) ON m.rel OPERATOR(pg_catalog.=) n.rel WHERE n.rel IS NULL OR m.rel IS NULL)"
		attached := "0"
		if v.newest != "" {
			moved = "(" + moved + " OPERATOR(pg_catalog.+) (SELECT pg_catalog.count(*) FROM " + relations + " AND NOT " + y + ".seen AND NOT EXISTS (SELECT FROM (" +
				newestRelationsSQL(v) + ") AS w(rel) WHERE w.rel OPERATOR(pg_catalog.=) " + y + ".rel)))"
			attached = "(SELECT pg_catalog.count(*) FROM (" + newestRelationsSQL(v) + ") AS w(rel) WHERE NOT EXISTS (SELECT FROM " + relations + " AND " + y +
				".rel OPERATOR(pg_catalog.=) w.rel))"
		}
		replaced := make([]string, len(v.roots))
		for j, r := range v.roots {
			replaced[j] = "CASE WHEN (pg_catalog.to_regclass(" + nameLiteral(r.name) + ")::pg_catalog.oid OPERATOR(pg_catalog.=) " + oidLiteral(r.oid) +
				") IS NOT TRUE THEN '" + strconv.Itoa(j) + "' END"
		}
		scanned := "(SELECT pg_catalog.string_agg(" + y + ".rel::pg_catalog.text, ',') FROM " + relations + " AND " + y + ".scanned)"
		parts = append(parts, "SELECT "+strconv.Itoa(i)+", "+written+", "+rewritten+", "+counted("upd")+", "+counted("del")+", "+moved+", "+attached+
			", pg_catalog.concat_ws(',', "+strings.Join(replaced, ", ")+"), "+scanned)
	}
	return strings.Join(parts, " UNION ALL ")
}

// versionsGoneAdvice returns the advice of an error of the read of
// versionsSQL that finds none of the roots of gone, or another table by its
// name. The read names each root of a checked tree by its name, and finds
// none, or another, where the transaction of the apply renamed it, moved it
// to another schema, or dropped it after the save, as an event trigger can:
// the plan holds ACCESS SHARE on each declared table until the commit, and
// the save on the top that it reads, so no other session can. A rename of
// the schema of a root takes no lock on the root, so it can come from
// another session too. The error of PostgreSQL for a relation that does not
// exist does not tell which of the roots it is, other than in its message,
// whose words follow lc_messages, so the read that fails names every root of
// the session.
func versionsGoneAdvice(gone []versionRoot) string {
	if len(gone) == 1 {
		name := gone[0].name
		return "the read finds table " + name.String() + ", a table whose rows the apply checks, by its name, " +
			"and the transaction of the apply renamed the table, moved it to another schema, or dropped it after its first write, as " + byTransaction +
			" can, or it or another session renamed the schema of the table, so nothing was written: " +
			findWhat("renames, moves, or drops table "+name.String()+", or renames schema "+name.Schema)
	}
	names := make([]string, len(gone))
	for i, r := range gone {
		names[i] = r.name.String()
	}
	return "the read finds the tables " + joinAnd(names) + ", tables whose rows the apply checks, by their names, " +
		"and the transaction of the apply renamed one of them, moved it to another schema, or dropped it after its first write, as " + byTransaction +
		" can, or it or another session renamed the schema of one of them, so nothing was written: " +
		findWhat("renames, moves, or drops one of the tables "+joinAnd(names)+", or renames its schema")
}

// allRoots returns the roots of saves, in their order.
func allRoots(saves []versionSave) []versionRoot {
	var out []versionRoot
	for _, v := range saves {
		out = append(out, v.roots...)
	}
	return out
}

// The SQLSTATE of the errors of a resource of the server: its class, and
// two of its codes.
const (
	insufficientResources = "53"
	diskFull              = "53100"
	outOfMemory           = "53200"
)

// versionsAdvice returns the advice of err, an error of the save of the
// versions of the trees of saves, or of their read (versionsSQL) where read
// is true, that has no advice of its own.
//
// The save holds a row for each row of the roots that the plan does not
// show, and the read joins those rows with the roots, but where it finds
// them by their place (lookup), so the room that each needs on the server
// grows with the roots, and an error of a resource of the server
// (insufficientResources), as where the read writes more temporary files
// than temp_file_limit allows, comes back in the next apply: the advice says
// so, and gives the steps that give the statement its room or leave the
// tree out (resourceAdvice).
//
// Any other error names no cause that the apply can tell. Each statement
// reads the roots by their names, and the transaction of the apply or
// another session can have changed a root or its partitions since the apply
// began in a way that the statement does not stand, as where another session
// attached a foreign table below a partitioned root, whose server the
// statement then reaches, or the transaction put a view under the name of a
// root. A change of another session does not come back in the next apply,
// which reads the tree as it is then, and one of the transaction does
// (ADR-0082). Naming the top of the tree in allow_unplanned_changes leaves
// the tree out of the check, but where the name holds a dot, which the
// setting cannot name (dotted).
func (s *Session) versionsAdvice(saves []versionSave, read bool, err *pgconn.PgError) string {
	roots := allRoots(saves)
	names := make([]string, len(roots))
	for i, r := range roots {
		names[i] = r.name.String()
	}
	var tops, nameable []string
	for _, v := range saves {
		tops = append(tops, v.name.String())
		if !dotted(v.name) {
			nameable = append(nameable, v.name.String())
		}
	}
	settings := " in " + config.UnplannedKey + " of " + filepath.Join(s.dir, config.FileName)
	// same is true where the roots are the tops, one for each tree, so that
	// the advice names the tables that it lists in the setting.
	same := slices.Equal(names, tops)
	if strings.HasPrefix(err.Code, insufficientResources) {
		return resourceAdvice(names, nameable, len(saves), same, settings, read, err)
	}
	advice := "it reads table " + names[0] + ", by its name, for the check of the rows that the plan does not show, " +
		"and the transaction of the apply or another session can have changed the table or its partitions since the apply began: " + runAgain +
		findWhat("changes table "+names[0]+" or its partitions")
	if len(names) > 1 {
		advice = "it reads the tables " + joinAnd(names) + ", by their names, for the check of the rows that the plan does not show, " +
			"and the transaction of the apply or another session can have changed one of the tables or its partitions since the apply began: " + runAgain +
			findWhat("changes one of the tables "+joinAnd(names)+" or their partitions")
	}
	var name string
	switch {
	case len(nameable) == 0:
		return advice
	case same && len(saves) == 1:
		name = "the table"
	case same && len(nameable) == len(saves):
		name = "one of them"
	case len(nameable) == 1:
		name = "table " + nameable[0]
	default:
		name = "one of the tables " + joinAnd(nameable)
	}
	return advice + ", or name " + name + settings + ", which leaves its tree out of the check"
}

// resourceAdvice is the advice of versionsAdvice for err, an error of a
// resource of the server, of the save of the roots of names, or of the read
// of the roots of names where read is true. It says what the statement
// holds, and gives the step that gives the server what the message of err
// names: free disk space for a full disk; for a lack of memory, the setting
// that the hint names, as max_locks_per_transaction for a lack of shared
// memory, or else more memory; and for any other, the limit that the message
// names, as temp_file_limit. The last step names in the setting, which
// settings gives, the tops of nameable, whose names the setting can hold,
// and of several trees, which trees gives, those of the large ones, which
// need the room; same is true where the roots of names are the tops of the
// trees.
func resourceAdvice(names, nameable []string, trees int, same bool, settings string, read bool, err *pgconn.PgError) string {
	tables, grows := "table "+names[0], "the table"
	if len(names) > 1 {
		tables, grows = "the tables "+joinAnd(names), "those tables"
	}
	advice := "it holds a row for each row of " + tables + " that the plan does not show, for the check of those rows, " +
		"so the room that it needs on the server grows with " + grows
	if read {
		advice = "it reads " + tables + " with the saved rows, a row for each row of " + grows + " that the plan does not show, " +
			"for the check of those rows, so the room that it needs on the server grows with " + grows
	}
	switch {
	case err.Code == diskFull:
		advice += ": free disk space on the server"
	case err.Code == outOfMemory && err.Hint != "":
		advice += ": raise the setting that the hint names"
	case err.Code == outOfMemory:
		advice += ": give the server more memory"
	default:
		advice += ": raise the limit that the message names"
	}
	switch {
	case len(nameable) == 0:
		return advice
	case trees == 1 && same:
		return advice + ", or name the table" + settings + ", which leaves its tree out of the check"
	case trees == 1:
		return advice + ", or name table " + nameable[0] + settings + ", which leaves its tree out of the check"
	case len(nameable) == 1:
		return advice + ", or name table " + nameable[0] + settings + " where its tree is large, which leaves its tree out of the check"
	case same && len(nameable) == trees:
		return advice + ", or name the tables of the large trees among them" + settings + ", which leaves those trees out of the check"
	}
	return advice + ", or name the tables of the large trees among " + joinAnd(nameable) + settings + ", which leaves those trees out of the check"
}

// adviseSave gives failure, the error of a write whose statement that
// failed, which failed names, is one of a save of the versions
// (versionSaves), the advice of versionsAdvice, where it has no advice of
// its own: a lock timeout and a cancel get theirs from explainWait.
func (s *Session) adviseSave(failed string, failure error) {
	var we *writeError
	if !errors.As(failure, &we) || we.advice != "" || we.err.Code == lockNotAvailable || we.err.Code == queryCanceled {
		return
	}
	for _, v := range s.versions {
		if v.saveWhat() == failed {
			we.advice = s.versionsAdvice([]versionSave{v}, false, we.err)
			return
		}
	}
}

// versionsReadAdvice returns the advice of err, the error of the read of
// versionsSQL: for a root that the read does not find by its name, that of
// versionsGoneAdvice; for a serialization failure, a deadlock, and a
// missing privilege, that of its kind; for a lock timeout and a cancel,
// none, since explainWait gives theirs; and for any other, that of
// versionsAdvice.
func (s *Session) versionsReadAdvice(err *pgconn.PgError) string {
	switch err.Code {
	case undefinedTable:
		return versionsGoneAdvice(allRoots(s.versions))
	case lockNotAvailable, queryCanceled:
		return ""
	case "40001", deadlockDetected, insufficientPrivilege:
		return adviceFor(err, "", declaration.TableName{})
	}
	return s.versionsAdvice(s.versions, true, err)
}

// versionsReplacedError is the error of the read of versionsSQL where the
// names of the roots of replaced find other tables than those roots, as
// where the transaction of the apply renamed a root after the save and
// created another table under its name: the read then read that table.
func versionsReplacedError(replaced []versionRoot) error {
	names := make([]string, len(replaced))
	for i, r := range replaced {
		names[i] = r.name.String()
	}
	what := "the name " + names[0] + " finds another table than the one whose rows the save read"
	if len(names) > 1 {
		what = "the names " + joinAnd(names) + " find other tables than those whose rows the save read"
	}
	return fmt.Errorf("%s: %s: %s", versionsWhat, what, versionsGoneAdvice(replaced))
}

// versionCount is what the check of the versions found in a checked tree:
// written, the saved rows that the transaction deleted or updated, in
// relations that kept their file node; rewritten, the relations of saved
// rows that a command rewrote, with the relations outside the scanned part
// that a command rewrote; updated and deleted, the updates and the deletions
// that the database counted in the scanned part before the save; relations,
// the relations that the transaction added to the tree or took from it after
// the save, as by an ATTACH, a DETACH, a CREATE, or a DROP of a partition;
// and attached, the partitions that another session attached below a
// partitioned root after the statement before the save, whose rows the save
// may not hold. A tree that is partitioned gets the error of a rewrite that
// names its partitions.
//
// scanned holds the relations of the scanned part, and outside, which
// countCheck.run fills, the relations of the rest of the tree whose counts
// show updates or deletions in the transaction, in the order of their names
// (ADR-0091).
type versionCount struct {
	written, rewritten, updated, deleted, relations, attached int64
	partitioned                                               bool
	scanned                                                   map[uint32]bool
	outside                                                   []outsideCount
}

// outsideCount is what the database counted in a relation of a checked tree
// outside its scanned part, since the beginning of the transaction.
type outsideCount struct {
	name             declaration.TableName
	updated, deleted int64
}

// fails reports whether the check of the versions stops the apply.
func (v versionCount) fails() bool {
	return v.written > 0 || v.rewritten > 0 || v.updated > 0 || v.deleted > 0 || v.relations > 0 || v.attached > 0 || len(v.outside) > 0
}

// The kinds of what the check of the versions found in a tree, in the
// order of their precedence: a tree gets the line of the first that holds.
// What the transaction did comes before a partition that another session
// attached: a cause of the transaction comes back in the next apply, and
// such a partition does not.
const (
	versionsEarly      = iota + 1 // a write of the scanned part before the save
	versionsPartitions            // a relation more or less in the tree
	versionsRewrite               // a rewrite of a relation of saved rows, or outside them
	versionsRows                  // saved rows that the transaction wrote
	versionsOutside               // a write outside the scanned part
	versionsAttached              // a partition of another session
)

// kind returns the kind of the line of the tree, by the precedence of the
// kinds.
func (v versionCount) kind() int {
	switch {
	case v.updated > 0 || v.deleted > 0:
		return versionsEarly
	case v.relations > 0:
		return versionsPartitions
	case v.rewritten > 0:
		return versionsRewrite
	case v.written > 0:
		return versionsRows
	case len(v.outside) > 0:
		return versionsOutside
	}
	return versionsAttached
}

// versionsReading reads the rows of versionsSQL as a statement of a batch of
// execWrite returns them, in text, for the saves of the session, by the OID
// of the top of each tree, and the roots whose names no longer find them in
// replaced.
type versionsReading struct {
	saves    []versionSave
	out      map[uint32]versionCount
	replaced []versionRoot
	err      error
}

// read reads the result of versionsSQL.
func (r *versionsReading) read(res *pgconn.Result) {
	r.out = make(map[uint32]versionCount, len(r.saves))
	for _, row := range res.Rows {
		if len(row) != 9 {
			r.err = fmt.Errorf("the statement returned %d columns, not 9", len(row))
			return
		}
		i, err := strconv.Atoi(string(row[0]))
		if err == nil && (i < 0 || i >= len(r.saves)) {
			err = fmt.Errorf("the read returned the save number %d of %d", i, len(r.saves))
		}
		var n [6]int64
		for j := range n {
			if err == nil {
				n[j], err = strconv.ParseInt(string(row[1+j]), 10, 64)
			}
		}
		if err != nil {
			r.err = err
			return
		}
		v := r.saves[i]
		var replaced []versionRoot
		for _, f := range strings.FieldsFunc(string(row[7]), isComma) {
			j, err := strconv.Atoi(f)
			if err != nil || j < 0 || j >= len(v.roots) {
				r.err = fmt.Errorf("the read returned the root number %q of %d", f, len(v.roots))
				return
			}
			replaced = append(replaced, v.roots[j])
		}
		scanned := make(map[uint32]bool)
		for _, f := range strings.FieldsFunc(string(row[8]), isComma) {
			oid, err := strconv.ParseUint(f, 10, 32)
			if err != nil {
				r.err = fmt.Errorf("the read returned the relation %q: %w", f, err)
				return
			}
			scanned[uint32(oid)] = true
		}
		r.out[v.top] = versionCount{
			written: n[0], rewritten: n[1], updated: n[2], deleted: n[3], relations: n[4], attached: n[5], partitioned: v.partitioned, scanned: scanned,
		}
		r.replaced = append(r.replaced, replaced...)
	}
}

// isComma reports whether r is a comma, which joins the numbers of a column
// of versionsSQL.
func isComma(r rune) bool {
	return r == ','
}
