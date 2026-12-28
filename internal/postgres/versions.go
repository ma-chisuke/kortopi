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

// The check of the rows that the plan does not show (ADR-0090). The
// allowance of the actions ON UPDATE gives the bounds of the counts room,
// and a write of a row that the plan does not show can take that room as
// well as the action that it was made for. So the first write of an apply
// saves, in its round trip, before its statement and before the records of
// the allowance, the version of every row of each checked tree that the
// plan does not show: its tableoid, its ctid, and its xmin. After the last
// write, in the round trip that reads the allowance, the check counts the
// saved rows that the transaction deleted or updated: a saved row that the
// tree no longer holds at its tableoid and ctid with its xmin. In the heap,
// a deletion, an update, and a move to another partition leave no version
// of the row there that the transaction sees, while a lock of the row and a
// write that a subtransaction rolled back leave it.
//
// A command that rewrites a relation, as CLUSTER and ALTER TABLE ... SET
// TABLESPACE do, keeps the xmin of each row, and can put another row of the
// same xmin at the place of a saved row, so the save also holds the file
// node of each relation of the tree, and a relation whose file node changed
// counts every saved row of it as written. The read joins the tree with the
// saved rows alone, so a partition that the transaction attaches after the
// save, with its rows, is no part of it, and one that it detaches or drops
// takes its saved rows away: the read also compares the relations of the
// tree, as the transaction sees them, with those that the save holds. The
// scan of the save reads the tree as the newest catalogs hold it, with a
// partition that another session attached after the snapshot, so the save
// also holds the relations that the newest catalogs hold in the tree right
// before it, and the read compares those of the newest catalogs then with
// both lists of the save: a partition that another session attached or
// created after the statement before the save is one that neither list
// holds, whose rows the save may not hold, and one that only the newest
// catalogs held at the save and no longer hold is one that the transaction
// detached or dropped. The read finds the top by its name, and stops where
// the name finds no table or another one. A write of the transaction before
// the save changes the rows that the save sees, which no version tells, so
// the save also holds the updates and the deletions that the database
// counted in each relation of the tree up to its scan, in the same
// statement, after any event trigger that fires for it at its start.
//
// A tree is checked where a declared table of it has a record of the
// allowance, the settings do not name its top in allow_unplanned_changes,
// the tree holds no foreign table (foreignTop), and the role may read as a
// whole its top, by its name (topReadable), and every declared table of it
// whose rows the plan writes, by whose system columns the save leaves those
// rows out (wholeReadable). Any other tree is held to its counts alone, as
// before ADR-0090.

// treeAlias is the alias of a row of a checked tree, read through its top,
// in the statements of the check of the versions.
const treeAlias = "t"

// versionSave is the temporary table in which the first write of an apply
// saves the versions of the rows of a checked tree that the plan does not
// show, by the partitioned table at the top of the tree, or the table that
// is no partition: top, its OID, and name, its name.
//
// A row of a saved version holds "rel", "tid", and "xm", the tableoid, the
// ctid, and the xmin of the row, and NULL in the other columns. A row of a
// relation of the tree holds "rel", its OID, "node", its file node, NULL for
// a relation without storage, "upd" and "del", the updates and the
// deletions that the database counted in it for the transaction up to the
// save, beyond those at the beginning of the transaction (readStart),
// "seen", true for a relation that the transaction sees in the tree
// (treeRelationsSQL), and false for one that only the newest catalogs hold
// there, and NULL in "tid" and "xm".
//
// newest is the temporary table in which the statement newestCreate, right
// before the save, keeps the relations of a partitioned tree that the newest
// catalogs hold (newestRelationsSQL), and "" for a top that is not
// partitioned.
type versionSave struct {
	top          uint32
	name         declaration.TableName
	partitioned  bool
	temp         string
	create       string
	newest       string
	newestCreate string
}

// from returns the relation through which the statements read the rows of
// the tree: the partitioned table at the top, or the table alone.
func (v versionSave) from() string {
	if v.partitioned {
		return quoteTable(v.name)
	}
	return "ONLY " + quoteTable(v.name)
}

// versionSaves returns the saves of the versions of the checked trees, in
// the order of the names of their tops. It runs at the first write of an
// apply, once the records of the allowance are built.
func (s *Session) versionSaves() []versionSave {
	trees := make(map[uint32]versionSave)
	for _, r := range s.reach {
		lt := s.loaded[r.table]
		if lt.top == 0 || !lt.meta.topReadable || lt.meta.foreignTop {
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
		excluded, ok := s.shownRows(v)
		if !ok {
			continue
		}
		if v.partitioned {
			v.newest = s.nextTemp()
			v.newestCreate = "CREATE TEMPORARY TABLE " + v.newest + " ON COMMIT DROP AS " + newestRelationsSQL(v)
		}
		v.temp = s.nextTemp()
		v.create = s.saveSQL(v, excluded)
		out = append(out, v)
	}
	return out
}

// shownRows returns the queries of the rows of the tree of v that the plan
// shows as written, by their tableoid and ctid in the snapshot: those that
// the updates of the plan write, and those that the deletions of an apply
// that deletes delete, in each declared table of the tree, and the rows of
// the relations of the tree that the effect of those deletions deletes or
// changes (ADR-0039). It returns
// false where the role may not read the system columns of such a declared
// table, which a privilege on each column does not give (wholeReadable): the
// tree is then not checked.
func (s *Session) shownRows(v versionSave) ([]string, bool) {
	var out []string
	for _, name := range sortedNames(s.loaded) {
		lt := s.loaded[name]
		if lt.top != v.top {
			continue
		}
		kinds := lt.writtenKinds(lt.updates > 0 && len(lt.c.compare) > 0, s.writesDeletes && lt.sync && lt.deletes > 0)
		if kinds == "" {
			continue
		}
		if !lt.meta.wholeReadable {
			return nil, false
		}
		out = append(out, "SELECT "+storedAlias+".tableoid, "+storedAlias+".ctid FROM "+lt.c.stored+" AS "+storedAlias+
			" LEFT JOIN "+lt.c.declared+" AS "+declaredAlias+" ON "+lt.c.match()+" WHERE "+kinds)
	}
	if s.writesDeletes && s.effect != "" {
		out = append(out, "SELECT e.rel, e.tid FROM "+s.effect+" AS e WHERE (e.kind OPERATOR(pg_catalog.=) '"+kindDeleted+
			"' OR e.kind OPERATOR(pg_catalog.=) '"+kindChanged+"') AND e.rel OPERATOR(pg_catalog.=) ANY (ARRAY("+treeRelationsSQL(v)+"))")
	}
	return out, true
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
// versions of the rows of the tree, read through its top, but the rows of
// excluded, and a row for each relation of the tree, as the transaction sees
// it and as the newest catalogs held it right before the save, with its file
// node and what the database counted in it for the transaction so far. The
// counts at the beginning of the transaction (readStart) are taken from them
// in the statement, by their numbers, for each relation whatever its tree
// was then, so that a relation that moved to the tree since keeps its start.
//
// The scan of the tree through its top finds the partitions as PostgreSQL
// does for a statement, in the newest catalogs, so it reads the rows of a
// partition that another session attached after the snapshot of the
// transaction, which the transaction does not see in the tree. The list of
// the newest catalogs comes from the statement before the save, not from the
// save itself: PostgreSQL fixes the partitions of the scan when it plans the
// statement, and another session can attach a partition before the statement
// then reads pg_partition_tree, so a list of the save could hold a partition
// whose rows the scan did not read. The statement before takes ACCESS SHARE
// on each partition that it lists, which holds off a DETACH PARTITION
// without CONCURRENTLY and a DROP TABLE of it, so the scan reads each of
// them, and a partition that another session adds between the two
// statements is one that neither list holds, which stops the apply.
func (s *Session) saveSQL(v versionSave, excluded []string) string {
	minus := " OPERATOR(pg_catalog.-) "
	rows := "SELECT " + treeAlias + ".tableoid AS rel, " + treeAlias + ".ctid AS tid, " + treeAlias + ".xmin AS xm, " +
		"NULL::pg_catalog.oid AS node, NULL::pg_catalog.int8 AS upd, NULL::pg_catalog.int8 AS del, NULL::pg_catalog.bool AS seen FROM " +
		v.from() + " AS " + treeAlias
	if len(excluded) > 0 {
		rows += " WHERE NOT EXISTS (SELECT FROM (" + strings.Join(excluded, " UNION ALL ") + ") AS o(rel, tid) WHERE o.rel OPERATOR(pg_catalog.=) " +
			treeAlias + ".tableoid AND o.tid OPERATOR(pg_catalog.=) " + treeAlias + ".ctid)"
	}
	updated, deleted := "pg_catalog.pg_stat_get_xact_tuples_updated(r.rel)", "pg_catalog.pg_stat_get_xact_tuples_deleted(r.rel)"
	relations := " FROM (" + savedRelationsSQL(v) + ") AS r(rel, seen)"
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
		" UNION ALL SELECT r.rel, NULL, NULL, pg_catalog.pg_relation_filenode(r.rel), " + updated + ", " + deleted + ", r.seen" + relations
}

// savedRelationsSQL returns the query of the relations of the tree of v that
// the save holds, by their OIDs, with whether the transaction sees each in
// the tree: those that it sees (treeRelationsSQL), and, below a partitioned
// top, those that the newest catalogs held right before the save, in the
// temporary table of v.newest.
func savedRelationsSQL(v versionSave) string {
	seen := "SELECT n.rel, true FROM (" + treeRelationsSQL(v) + ") AS n(rel)"
	if v.newest == "" {
		return seen
	}
	return "SELECT u.rel, pg_catalog.bool_or(u.seen) FROM (" + seen + " UNION ALL SELECT w.rel, false FROM " + v.newest +
		" AS w) AS u(rel, seen) GROUP BY u.rel"
}

// treeRelationsSQL returns the query of the relations of the tree of v, by
// their OIDs, in one column, as the transaction sees them: the top itself,
// and, below a partitioned table, every partition at any depth, by a
// recursive read of pg_inherits, but a partition pending detach, which a
// query of the tree leaves out. An ordinary read of the catalogs sees the
// snapshot of the transaction and what the transaction itself changed since,
// and no partition that another session attached after the snapshot, so a
// difference between two such reads is a change of the transaction itself
// (newestRelationsSQL).
func treeRelationsSQL(v versionSave) string {
	oid := oidLiteral(v.top)
	if !v.partitioned {
		return "SELECT " + oid + " AS rel"
	}
	return "WITH RECURSIVE tr(rel) AS (SELECT " + oid + " UNION SELECT i.inhrelid FROM pg_catalog.pg_inherits AS i JOIN tr " +
		"ON i.inhparent OPERATOR(pg_catalog.=) tr.rel WHERE NOT i.inhdetachpending) SELECT tr.rel FROM tr"
}

// newestRelationsSQL returns the query of the relations of the tree of v in
// the newest catalogs, by their OIDs, in one column: pg_partition_tree looks
// the partitions up as PostgreSQL does for a statement, not in the snapshot
// of the transaction, so it also finds a partition that another session
// attached after the snapshot, and takes ACCESS SHARE on each partition.
// ATTACH PARTITION takes SHARE UPDATE EXCLUSIVE on the partitioned table,
// which the ACCESS SHARE of the save does not hold off where the tree has no
// default partition. It gives no row for a relation that no longer exists.
func newestRelationsSQL(v versionSave) string {
	oid := oidLiteral(v.top)
	return "SELECT " + oid + " AS rel UNION SELECT pt.relid::pg_catalog.oid FROM pg_catalog.pg_partition_tree(" + oid + "::pg_catalog.regclass) AS pt"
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
	return "save the versions of the rows of table " + v.name.String() + " that the plan does not show"
}

// versionsWhat says what the read of versionsSQL does, in its errors.
const versionsWhat = "read the rows that the plan does not show and the transaction of the apply wrote"

// versionsSQL returns the read, after the writes of an apply, of what the
// saves of the session found, for each save, by its number: the saved rows
// that the tree no longer holds at their tableoid and ctid with their xmin,
// in relations that kept their file node; the relations of saved rows whose
// file node changed; the updates and the deletions that the database
// counted in the tree before the save; the relations that the transaction
// sees in the tree now and the save does not hold as such, or that the save
// holds as such and the transaction no longer sees there, with those that
// the save holds as only the newest catalogs held them and that the newest
// catalogs no longer hold there; the relations that the newest catalogs hold
// in the tree and the save does not hold at all, which another session
// attached or created after the statement before the save; and whether the
// name of the top now finds another table than the top. It returns "" where
// the session holds no save.
//
// A relation that the save holds as only the newest catalogs held it is a
// partition that another session attached or created after the snapshot of
// the transaction, and before the statement before the save, which takes
// ACCESS SHARE on it until the commit: no other session can then detach it
// without CONCURRENTLY or drop it, and the newest catalogs still hold a
// partition whose detach another session began with CONCURRENTLY after the
// snapshot. Where the newest catalogs no longer hold it, the transaction of
// the apply detached or dropped it.
func (s *Session) versionsSQL() string {
	parts := make([]string, 0, len(s.versions))
	for i, v := range s.versions {
		x, y := reachAlias, "y"
		rewritten := "SELECT " + y + ".rel, " + y + ".node IS NOT NULL AND (" + y + ".node OPERATOR(pg_catalog.=) pg_catalog.pg_relation_filenode(" + y +
			".rel)) IS NOT TRUE FROM " + v.temp + " AS " + y + " WHERE " + y + ".tid IS NULL"
		counted := func(column string) string {
			return "(SELECT COALESCE(pg_catalog.sum(" + y + "." + column + "), 0) FROM " + v.temp + " AS " + y + " WHERE " + y + ".tid IS NULL)"
		}
		changed := "(SELECT pg_catalog.count(*) FROM (" + treeRelationsSQL(v) + ") AS n(rel) FULL JOIN (SELECT " + y + ".rel FROM " + v.temp + " AS " + y +
			" WHERE " + y + ".tid IS NULL AND " + y + ".seen) AS z(rel) ON z.rel OPERATOR(pg_catalog.=) n.rel WHERE n.rel IS NULL OR z.rel IS NULL)"
		if v.newest != "" {
			changed = "(" + changed + " OPERATOR(pg_catalog.+) (SELECT pg_catalog.count(*) FROM " + v.temp + " AS " + y + " WHERE " + y + ".tid IS NULL AND NOT " +
				y + ".seen AND NOT EXISTS (SELECT FROM (" + newestRelationsSQL(v) + ") AS w(rel) WHERE w.rel OPERATOR(pg_catalog.=) " + y + ".rel)))"
		}
		attached := "(SELECT pg_catalog.count(*) FROM (" + newestRelationsSQL(v) + ") AS w(rel) WHERE NOT EXISTS (SELECT FROM " + v.temp + " AS " + y +
			" WHERE " + y + ".tid IS NULL AND " + y + ".rel OPERATOR(pg_catalog.=) w.rel))"
		replaced := "(pg_catalog.to_regclass(" + nameLiteral(v.name) + ")::pg_catalog.oid OPERATOR(pg_catalog.=) " + oidLiteral(v.top) + ") IS NOT TRUE"
		parts = append(parts, "SELECT "+strconv.Itoa(i)+
			", pg_catalog.count(*) FILTER (WHERE r.rewritten IS NOT TRUE AND ("+treeAlias+".xmin OPERATOR(pg_catalog.=) "+x+".xm) IS NOT TRUE)"+
			", pg_catalog.count(DISTINCT "+x+".rel) FILTER (WHERE r.rewritten), "+counted("upd")+", "+counted("del")+", "+changed+", "+attached+", "+replaced+
			" FROM "+v.temp+" AS "+x+" LEFT JOIN ("+rewritten+") AS r(rel, rewritten) ON r.rel OPERATOR(pg_catalog.=) "+x+".rel"+
			" LEFT JOIN "+v.from()+" AS "+treeAlias+" ON "+treeAlias+".tableoid OPERATOR(pg_catalog.=) "+x+".rel AND "+
			treeAlias+".ctid OPERATOR(pg_catalog.=) "+x+".tid WHERE "+x+".tid IS NOT NULL")
	}
	return strings.Join(parts, " UNION ALL ")
}

// versionsGoneAdvice returns the advice of an error of the read of
// versionsSQL that finds none of the tops of gone, or another table by its
// name. The read names the top of each checked tree by its name, and finds
// none, or another, where the transaction of the apply renamed it, moved it
// to another schema, or dropped it after the save, as an event trigger can:
// the save holds ACCESS SHARE on the top until the commit, so no other
// session can. A rename of the schema of the top takes no lock on the top,
// so it can come from another session too. The error of PostgreSQL for a
// relation that does not exist does not tell which of the tops it is, other
// than in its message, whose words follow lc_messages, so the read that
// fails names every top of the session.
func versionsGoneAdvice(gone []versionSave) string {
	if len(gone) == 1 {
		name := gone[0].name
		return "the read finds table " + name.String() + ", the top of a tree whose rows the apply checks, by its name, " +
			"and the transaction of the apply renamed the table, moved it to another schema, or dropped it after its first write, as " + byTransaction +
			" can, or it or another session renamed the schema of the table, so nothing was written: " +
			findWhat("renames, moves, or drops table "+name.String()+", or renames schema "+name.Schema)
	}
	names := make([]string, len(gone))
	for i, v := range gone {
		names[i] = v.name.String()
	}
	return "the read finds the tables " + joinAnd(names) + ", the tops of the trees whose rows the apply checks, by their names, " +
		"and the transaction of the apply renamed one of them, moved it to another schema, or dropped it after its first write, as " + byTransaction +
		" can, or it or another session renamed the schema of one of them, so nothing was written: " +
		findWhat("renames, moves, or drops one of the tables "+joinAnd(names)+", or renames its schema")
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
// The save holds a row for each row of a tree that the plan does not show,
// and the read joins those rows with the tree, so the room that each needs
// on the server grows with the tree, and an error of a resource of the
// server (insufficientResources), as where the read writes more temporary
// files than temp_file_limit allows, comes back in the next apply: the
// advice says so, and gives the steps that give the statement its room or
// leave the tree out (resourceAdvice).
//
// Any other error names no cause that the apply can tell. Each statement
// reads a tree through its top, by its name, and the transaction of the
// apply or another session can have changed the top or its partitions since
// the apply began in a way that the statement does not stand, as where
// another session attached a foreign table, whose server the statement then
// reaches, or the transaction put a view under the name of the top. A
// change of another session does not come back in the next apply, which
// reads the tree as it is then, and leaves out a tree that holds a foreign
// table, and one of the transaction does (ADR-0082). Naming the top in
// allow_unplanned_changes leaves its tree out of the check, but where the
// name holds a dot, which the setting cannot name (dotted).
func (s *Session) versionsAdvice(saves []versionSave, read bool, err *pgconn.PgError) string {
	names := make([]string, len(saves))
	var nameable []string
	for i, v := range saves {
		names[i] = v.name.String()
		if !dotted(v.name) {
			nameable = append(nameable, names[i])
		}
	}
	settings := " in " + config.UnplannedKey + " of " + filepath.Join(s.dir, config.FileName)
	if strings.HasPrefix(err.Code, insufficientResources) {
		return resourceAdvice(names, nameable, settings, read, err)
	}
	advice := "it reads the tree of table " + names[0] + " through the table, by its name, for the check of the rows that the plan does not show, " +
		"and the transaction of the apply or another session can have changed the table or its partitions since the apply began: " + runAgain +
		findWhat("changes table "+names[0]+" or its partitions")
	if len(saves) > 1 {
		advice = "it reads the trees of the tables " + joinAnd(names) + " through those tables, by their names, for the check of the rows that the plan does not show, " +
			"and the transaction of the apply or another session can have changed one of the tables or its partitions since the apply began: " + runAgain +
			findWhat("changes one of the tables "+joinAnd(names)+" or their partitions")
	}
	var name string
	switch {
	case len(nameable) == 0:
		return advice
	case len(saves) == 1:
		name = "the table"
	case len(nameable) == len(saves):
		name = "one of them"
	case len(nameable) == 1:
		name = "table " + nameable[0]
	default:
		name = "one of the tables " + joinAnd(nameable)
	}
	return advice + ", or name " + name + settings + ", which leaves its tree out of the check"
}

// resourceAdvice is the advice of versionsAdvice for err, an error of a
// resource of the server, of the save of the tree of the table of names, or
// of the read of the trees of the tables of names where read is true. It
// says what the statement holds, and gives the step that gives the server
// what the message of err names: free disk space for a full disk; for a lack
// of memory, the setting that the hint names, as max_locks_per_transaction
// for a lack of shared memory, or else more memory; and for any other, the
// limit that the message names, as temp_file_limit. The last step names in
// the setting, which settings gives, the tables of nameable, whose names
// the setting can hold, and of several trees, those of the large ones, which
// need the room.
func resourceAdvice(names, nameable []string, settings string, read bool, err *pgconn.PgError) string {
	var advice string
	switch {
	case !read:
		advice = "it holds a row for each row of the tree of table " + names[0] + " that the plan does not show, for the check of those rows, " +
			"so the room that it needs on the server grows with the tree"
	case len(names) == 1:
		advice = "it joins the tree of table " + names[0] + " with the saved rows, a row for each row of the tree that the plan does not show, " +
			"for the check of those rows, so the room that it needs on the server grows with the tree"
	default:
		advice = "it joins the trees of the tables " + joinAnd(names) + " with the saved rows, a row for each row of the trees that the plan does not show, " +
			"for the check of those rows, so the room that it needs on the server grows with the trees"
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
	case len(names) == 1:
		return advice + ", or name the table" + settings + ", which leaves its tree out of the check"
	case len(nameable) == 1:
		return advice + ", or name table " + nameable[0] + settings + " where its tree is large, which leaves its tree out of the check"
	case len(nameable) == len(names):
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
// versionsSQL: for a top that the read does not find by its name, that of
// versionsGoneAdvice; for a serialization failure, a deadlock, and a
// missing privilege, that of its kind; for a lock timeout and a cancel,
// none, since explainWait gives theirs; and for any other, that of
// versionsAdvice.
func (s *Session) versionsReadAdvice(err *pgconn.PgError) string {
	switch err.Code {
	case undefinedTable:
		return versionsGoneAdvice(s.versions)
	case lockNotAvailable, queryCanceled:
		return ""
	case "40001", deadlockDetected, insufficientPrivilege:
		return adviceFor(err, "", declaration.TableName{})
	}
	return s.versionsAdvice(s.versions, true, err)
}

// versionsReplacedError is the error of the read of versionsSQL where the
// names of the tops of replaced find other tables than those tops, as where
// the transaction of the apply renamed a top after the save and created
// another table under its name: the read then read that table.
func versionsReplacedError(replaced []versionSave) error {
	names := make([]string, len(replaced))
	for i, v := range replaced {
		names[i] = v.name.String()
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
// rows that a command rewrote; updated and deleted, the updates and the
// deletions that the database counted in the tree before the save;
// relations, the relations that the transaction added to the tree or took
// from it after the save, as by an ATTACH, a DETACH, a CREATE, or a DROP of
// a partition; and attached, the partitions that another session attached
// to the tree, or created in it, after the statement before the save, whose
// rows the save may not hold. A tree
// that is partitioned gets the error of a rewrite that names its
// partitions.
type versionCount struct {
	written, rewritten, updated, deleted, relations, attached int64
	partitioned                                               bool
}

// fails reports whether the check of the versions stops the apply.
func (v versionCount) fails() bool {
	return v.written > 0 || v.rewritten > 0 || v.updated > 0 || v.deleted > 0 || v.relations > 0 || v.attached > 0
}

// The kinds of what the check of the versions found in a tree, in the
// order of their precedence: a tree gets the line of the first that holds.
// What the transaction did comes before a partition that another session
// attached or created: a cause of the transaction comes back in the next
// apply, and such a partition does not.
const (
	versionsEarly      = iota + 1 // a write of the tree before the save
	versionsPartitions            // a relation more or less in the tree
	versionsRewrite               // a rewrite of a relation of saved rows
	versionsRows                  // saved rows that the transaction wrote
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
	}
	return versionsAttached
}

// versionsReading reads the rows of versionsSQL as a statement of a batch of
// execWrite returns them, in text, for the saves of the session, by the OID
// of the top of each tree, and the saves whose top the name no longer finds
// in replaced.
type versionsReading struct {
	saves    []versionSave
	out      map[uint32]versionCount
	replaced []versionSave
	err      error
}

// read reads the result of versionsSQL.
func (r *versionsReading) read(res *pgconn.Result) {
	r.out = make(map[uint32]versionCount, len(r.saves))
	for _, row := range res.Rows {
		if len(row) != 8 {
			r.err = fmt.Errorf("the statement returned %d columns, not 8", len(row))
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
		r.out[r.saves[i].top] = versionCount{
			written: n[0], rewritten: n[1], updated: n[2], deleted: n[3], relations: n[4], attached: n[5], partitioned: r.saves[i].partitioned,
		}
		if string(row[7]) == "t" {
			r.replaced = append(r.replaced, r.saves[i])
		}
	}
}
