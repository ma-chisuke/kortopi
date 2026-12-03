package postgres

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// This file holds the check that every relation that the deletions of an
// apply can reach is still there after them, under the name that it had
// before the first deletion (ADR-0063).
//
// The relations are the tables of the walk, with rows to delete or the
// referencing table of a foreign key that the walk met, every relation of
// the partition trees of those tables, from the partitioned table at the top
// down, also the partitions that the deletions do not touch, and the tables
// of allow_unplanned_changes with their partitions. The transaction of the
// apply reads them, by their OIDs, with their names, before the first
// deletion and again after the deletions and the constraints deferred to
// the commit. Both reads see the snapshot of the apply, with what the
// transaction itself did: the snapshot keeps a table that another session
// drops, renames, or moves after it, as the comparison of the schema has it
// (ADR-0053). So a relation that the second read does not find is one that
// the transaction dropped, and one whose name or schema differs is one that
// it renamed or moved, by a trigger, a rule, or a constraint trigger deferred
// to the commit.

// reachableRelation is a relation that the deletions of an apply can reach,
// as the transaction saw it before the first deletion.
type reachableRelation struct {
	oid uint32
	// parent is the partitioned table above the relation, or 0.
	parent uint32
	name   declaration.TableName
	// view is true for a materialized view, which allow_unplanned_changes
	// can name.
	view bool
	// compared is true for a relation whose schema the comparison after the
	// deletions compares (ADR-0048): a table of the walk, or a partition of
	// one at any depth.
	compared bool
}

// noun names the kind of the relation in an error.
func (r reachableRelation) noun() string {
	if r.view {
		return "materialized view"
	}
	return "table"
}

// reachableSQL reads the relations that the deletions can reach, from the
// tables of the walk, $1, and the tables of allow_unplanned_changes, $2: up
// from each table of the walk to the partitioned table at the top of its
// tree, then down from every relation found so far, and from each table of
// the setting, to the partitions at every depth, by pg_inherits, which the
// snapshot shows, and no function that reads the system cache. A relation
// below a table of the walk is compared.
const reachableSQL = `WITH RECURSIVE up(relid) AS (
		SELECT g.oid FROM pg_catalog.unnest($1::pg_catalog.oid[]) AS g(oid)
		UNION
		SELECT h.inhparent FROM up
		JOIN pg_catalog.pg_class AS c ON c.oid = up.relid AND c.relispartition
		JOIN pg_catalog.pg_inherits AS h ON h.inhrelid = up.relid
	), tree(relid) AS (
		SELECT s.relid FROM (SELECT relid FROM up UNION SELECT g.oid FROM pg_catalog.unnest($2::pg_catalog.oid[]) AS g(oid)) AS s
		UNION
		SELECT h.inhrelid FROM tree
		JOIN pg_catalog.pg_class AS p ON p.oid = tree.relid AND p.relkind = 'p'
		JOIN pg_catalog.pg_inherits AS h ON h.inhparent = tree.relid
	), compared(relid) AS (
		SELECT g.oid FROM pg_catalog.unnest($1::pg_catalog.oid[]) AS g(oid)
		UNION
		SELECT h.inhrelid FROM compared
		JOIN pg_catalog.pg_class AS p ON p.oid = compared.relid AND p.relkind = 'p'
		JOIN pg_catalog.pg_inherits AS h ON h.inhparent = compared.relid
	)
	SELECT c.oid, COALESCE(h.inhparent, 0::pg_catalog.oid), n.nspname::pg_catalog.text, c.relname::pg_catalog.text, c.relkind = 'm',
		EXISTS (SELECT FROM compared WHERE compared.relid = c.oid)
	FROM tree
	JOIN pg_catalog.pg_class AS c ON c.oid = tree.relid
	JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
	LEFT JOIN pg_catalog.pg_inherits AS h ON c.relispartition AND h.inhrelid = c.oid`

// readReachable reads, before the first deletion, the relations that the
// deletions can reach, which checkReachable reads again after them: the
// tables of the last walk of Effects and their trees, and the tables of
// allow_unplanned_changes that Unplanned found, and their partitions.
func (s *Session) readReachable(ctx context.Context) ([]reachableRelation, error) {
	rows, err := s.tx.Query(ctx, reachableSQL, s.effectRelations, s.unplannedOIDs)
	if err != nil {
		return nil, fmt.Errorf("read the tables that the deletions can reach: %w", err)
	}
	defer rows.Close()
	var out []reachableRelation
	for rows.Next() {
		var r reachableRelation
		if err := rows.Scan(&r.oid, &r.parent, &r.name.Schema, &r.name.Name, &r.view, &r.compared); err != nil {
			return nil, fmt.Errorf("read the tables that the deletions can reach: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the tables that the deletions can reach: %w", err)
	}
	return out, nil
}

// checkReachable returns an error, after the deletions and the constraints
// deferred to the commit, when a relation that the deletions can reach, as
// readReachable read them before the first deletion, is gone from the
// transaction of the apply, or has another name or schema there. A relation
// that is gone comes first, the highest of its tree that is gone, as DROP
// TABLE of a partitioned table drops its partitions with it; then a relation
// that has another name. Each comes by its name before the first deletion.
func (s *Session) checkReachable(ctx context.Context) error {
	if len(s.reachable) == 0 {
		return nil
	}
	oids := make([]uint32, len(s.reachable))
	for i, r := range s.reachable {
		oids[i] = r.oid
	}
	rows, err := s.tx.Query(ctx, `SELECT g.oid, COALESCE(n.nspname::pg_catalog.text, ''), COALESCE(c.relname::pg_catalog.text, '')
		FROM pg_catalog.unnest($1::pg_catalog.oid[]) AS g(oid)
		LEFT JOIN pg_catalog.pg_class AS c ON c.oid = g.oid
		LEFT JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace`, oids)
	if err != nil {
		return fmt.Errorf("read the tables that the deletions can reach again: %w", err)
	}
	now := make(map[uint32]declaration.TableName, len(oids))
	for rows.Next() {
		var oid uint32
		var name declaration.TableName
		if err := rows.Scan(&oid, &name.Schema, &name.Name); err != nil {
			rows.Close()
			return fmt.Errorf("read the tables that the deletions can reach again: %w", err)
		}
		if name.Name != "" {
			now[oid] = name
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the tables that the deletions can reach again: %w", err)
	}
	return reachableChange(s.reachable, now)
}

// reachableChange returns the error of the first relation of before that
// now, the names of the relations that the transaction sees after the
// deletions by their OIDs, lacks, or names otherwise, or nil.
func reachableChange(before []reachableRelation, now map[uint32]declaration.TableName) error {
	byName := func(a, b reachableRelation) int {
		return cmp.Or(cmp.Compare(a.name.Schema, b.name.Schema), cmp.Compare(a.name.Name, b.name.Name))
	}
	var gone, renamed []reachableRelation
	for _, r := range before {
		switch name, ok := now[r.oid]; {
		case !ok:
			gone = append(gone, r)
		case name != r.name:
			renamed = append(renamed, r)
		}
	}
	// A partition of a relation that is gone went with it.
	top := slices.DeleteFunc(slices.Clone(gone), func(r reachableRelation) bool {
		return r.parent != 0 && slices.ContainsFunc(gone, func(p reachableRelation) bool { return p.oid == r.parent })
	})
	if len(top) > 0 {
		r := slices.MinFunc(top, byName)
		if r.compared {
			return droppedError(r.name)
		}
		return goneCountsError(r.noun(), r.name)
	}
	if len(renamed) > 0 {
		r := slices.MinFunc(renamed, byName)
		return renamedError(r, now[r.oid])
	}
	return nil
}

// goneCountsError is the error of a relation whose counts the apply reads
// after the deletions, and that the transaction of the apply dropped while
// the apply ran: a relation of a tree that the deletions reach, or a table
// of allow_unplanned_changes or one of its partitions.
func goneCountsError(noun string, name declaration.TableName) error {
	return fmt.Errorf("%s %s, whose counts the apply reads after the deletions, is gone from the transaction of the apply: "+
		"a trigger, a rule, or a constraint trigger deferred to the commit dropped it while the apply ran, "+
		"so the apply cannot tell what the transaction did there, and nothing was written: "+
		"find the trigger, the rule, or the constraint trigger that drops %s %s, on that table or on another, and change it", noun, name, noun, name)
}

// renamedError is the error of a relation r that the deletions can reach,
// and that the transaction of the apply renamed, moved to another schema,
// or both, while the apply ran, so that it is now there. The commit would
// keep a change of the schema that no plan showed.
func renamedError(r reachableRelation, now declaration.TableName) error {
	why := "whose counts the apply reads after the deletions"
	if r.compared {
		why = "whose schema decides what the deletions do"
	}
	did, does := "renamed it", "renames "+r.noun()+" "+r.name.String()
	switch {
	case r.name.Name == now.Name:
		did, does = "moved it to another schema", "moves "+r.noun()+" "+r.name.String()+" to another schema"
	case r.name.Schema != now.Schema:
		did, does = "renamed it and moved it to another schema", "renames "+r.noun()+" "+r.name.String()+" and moves it to another schema"
	}
	return fmt.Errorf("%s %s, %s, is named %s in the transaction of the apply: "+
		"a trigger, a rule, or a constraint trigger deferred to the commit %s while the apply ran, so nothing was written: "+
		"find the trigger, the rule, or the constraint trigger that %s, on that table or on another, and change it", r.noun(), r.name, why, now, did, does)
}
