package apply

import (
	"fmt"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// The kinds of write of an apply, as CheckCount takes them.
const (
	KindInsert = "insert"
	KindUpdate = "update"
	KindDelete = "delete"
)

// CheckCount returns an error when a write of an apply, of kind on table t,
// picked or wrote other rows than the plan allows (ADR-0042, ADR-0084):
//
//   - every write must write the rows that its pick took;
//   - no write may pick more rows than the plan shows;
//   - a write may pick fewer, since another write of the apply can have done
//     its work already: a deletion whose rows another write deleted, which
//     the check of the counts holds, an update whose rows hold their declared
//     values already, and an insert into a table of mode sync or upsert
//     without values of on_insert, whose rows the comparison before the
//     commit reads whole. An insert into a table of mode insert, or with
//     values of on_insert, that picks fewer stops the apply: the comparison
//     does not read those values. So does a deletion in a declared
//     partition: the counts of its tree cannot tell a row that another write
//     deleted from one that an update moved to another partition.
//
// An apply writes only the rows that its plan shows, with the values that it
// shows, so every other count stops it.
func CheckCount(t *plan.Table, kind string, c Count) error {
	table := t.Name
	what, verb, when, planned := "the update of table "+table.String(), "updated", "UPDATE", len(t.Diff.Updates)
	switch kind {
	case KindInsert:
		what, verb, when, planned = "the insert into table "+table.String(), "inserted", "INSERT", len(t.Diff.Inserts)
	case KindDelete:
		what, verb, when, planned = "the deletion from table "+table.String(), "deleted", "DELETE", len(t.Diff.Deletes)
	}
	switch {
	case c.Wrote != c.Picked:
		return fmt.Errorf("%s %s %s, but its pick took %s: a trigger BEFORE %s that returns NULL, a policy of row-level security, "+
			"or a rule created after the plan changed what the statement did, and an apply writes exactly the rows that it picks, so it stops: "+
			"change the trigger, the policy, or the rule of table %s, or leave the table out of the declaration",
			what, verb, rows(c.Wrote), rows(c.Picked), when, table)
	case c.Picked > planned && kind == KindDelete:
		return fmt.Errorf("%s found %s to delete, but the plan has %d: another write of the apply added rows that the declaration lacks to the table after the plan, "+
			"through a trigger, a rule, or the action of a foreign key, and an apply deletes only the rows that its plan shows, so it stops: "+
			"declare the rows that those writes add, or change the trigger, the rule, or the foreign key that adds them",
			what, rows(c.Picked), planned)
	case c.Picked > planned && kind == KindInsert:
		return fmt.Errorf("%s found %s to insert, but the plan has %d: another write of the apply deleted declared rows of the table after the plan, "+
			"through a trigger or a rule, and an apply writes only the rows that its plan shows, so it stops: "+
			"change the trigger or the rule that deletes rows of table %s while the apply writes other tables",
			what, rows(c.Picked), planned, table)
	case c.Picked > planned:
		return fmt.Errorf("%s found %s that differ from the declaration, but the plan has %d: another write of the apply changed declared rows of the table after the plan, "+
			"through a trigger of this table or of another, or a cascade or another action of a foreign key, "+
			"and an apply writes only the rows that its plan shows, so it stops: declare the values that those writes give, or change the trigger or the foreign key",
			what, rows(c.Picked), planned)
	case c.Picked < planned && kind == KindDelete && t.Partition:
		return fmt.Errorf("%s found %s to delete, but the plan has %d: another write of the apply had deleted rows that the plan deletes before the deletion, "+
			"or moved them to another partition, through a trigger, a rule, an event trigger, or an action of a foreign key, "+
			"and the table is a partition, whose counts cannot tell a row that another write deleted from one that an update moved to another partition, "+
			"so the apply stops: delete those rows first, in an apply with --allow-delete whose declaration changes nothing else, "+
			"or find what deletes or moves them, among the triggers, the rules, and the event triggers that the plan names, and change it",
			what, rows(c.Picked), planned)
	case c.Picked < planned && kind == KindInsert && (t.Mode == config.ModeInsert || len(t.OnInsert) > 0):
		return fmt.Errorf("%s found %s to insert, but the plan has %d: another write of the apply had written declared rows of the table before the insert, "+
			"and the comparison before the commit cannot tell whether they hold the values that the insert would give, since %s, so the apply stops: "+
			"change the trigger or the rule that writes rows of table %s while the apply writes, "+
			"or, where an action ON UPDATE of a foreign key wrote them by changing a column of the match key, "+
			"change the referenced key with an UPDATE of your own before the apply, which the action follows, "+
			"or leave the table out of the declaration",
			what, rows(c.Picked), planned, insertsWhat(t), table)
	}
	return nil
}

// insertsWhat says why the comparison before the commit cannot tell what
// the insert into t would have written: the mode of the table, whose rows
// the comparison reads by their key alone, or its values of on_insert, which
// the comparison does not read (ADR-0035, ADR-0042).
func insertsWhat(t *plan.Table) string {
	if t.Mode == config.ModeInsert {
		return "the table has mode insert, whose values beyond the key the comparison does not read"
	}
	return "the insert gives its rows values of on_insert, which the comparison does not read"
}
