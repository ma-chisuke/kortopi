package postgres

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// This file holds the comparison of the schema that decides what the
// deletions of an apply do, as the transaction of the apply saw it before
// its first write, and as it sees it after the deletions (ADR-0082).
//
// Both readings run schemaSQL in the transaction, from the same tables, so
// they see the same snapshot, and the writes of the transaction on top of
// it: what differs between them is what the transaction itself did, through
// a trigger, a rule, or a constraint trigger of its writes, or an event
// trigger of its temporary tables. The comparison with the newest catalogs
// (ADR-0048), whose second connection does not see the writes of the
// transaction, would name such a change as the opposite change of another
// session. The objects are told apart by the OIDs of their rows, so a
// rename is a rename, and not a drop and a create.
//
// The transaction sees two versions of the row of an object that another
// session replaced after the snapshot, and that the transaction then wrote
// again: the version of the snapshot, whose replacement the snapshot does
// not see, and its own. Both made a change, and the readings cannot tell
// what the other session did, so the error says so (againError).

// transactionChange is an object that the transaction of the apply created,
// dropped, renamed, or changed between its first write and the end of its
// deletions, or that another session and the transaction both changed.
type transactionChange struct {
	schemaChange
	// was is the object before the first write, where it was there then.
	was schemaObject
}

// transactionChanges returns what the transaction changed of the schema
// between before, read before its first write, and after, read after its
// deletions, from the same tables: a table that it dropped, by its name in
// before, the changes that it alone made, in the order of schemaChanges, and
// the objects that another session and the transaction both changed, in
// the same order.
func transactionChanges(before, after schemaReading) (dropped []declaration.TableName, made, again []transactionChange) {
	for relid := range after.tables {
		if _, ok := after.names[relid]; ok {
			continue
		}
		if name, ok := before.names[relid]; ok {
			dropped = append(dropped, name)
		}
	}
	slices.SortFunc(dropped, func(a, b declaration.TableName) int {
		return cmp.Or(cmp.Compare(a.Schema, b.Schema), cmp.Compare(a.Name, b.Name))
	})
	versions := func(r schemaReading) map[string][]schemaObject {
		m := make(map[string][]schemaObject)
		for _, o := range r.rows {
			m[o.identity()] = append(m[o.identity()], o)
		}
		return m
	}
	was, now := versions(before), versions(after)
	for id, os := range now {
		ws, ok := was[id]
		switch {
		case !ok:
			made = append(made, transactionChange{schemaChange: schemaChange{object: os[0], added: true}})
		case sameVersions(ws, os):
		case len(ws) > 1 || len(os) > 1:
			again = append(again, transactionChange{schemaChange: schemaChange{object: ws[0]}, was: ws[0]})
		default:
			made = append(made, transactionChange{schemaChange: schemaChange{object: os[0]}, was: ws[0]})
		}
	}
	for id, ws := range was {
		if _, ok := now[id]; !ok {
			made = append(made, transactionChange{schemaChange: schemaChange{object: ws[0], removed: true}, was: ws[0]})
		}
	}
	// An object that the transaction dropped comes before one of the same
	// name that it created, as it did them.
	order := changeOrder(before, after)
	state := func(c transactionChange) int {
		switch {
		case c.removed:
			return 0
		case c.added:
			return 2
		}
		return 1
	}
	sort := func(cs []transactionChange) {
		slices.SortFunc(cs, func(a, b transactionChange) int {
			return cmp.Or(order(a.object, b.object), cmp.Compare(state(a), state(b)), cmp.Compare(a.object.oid, b.object.oid))
		})
	}
	sort(made)
	sort(again)
	return dropped, made, again
}

// sameVersions reports whether two readings saw the same versions of the
// row of an object, by what they hold of it.
func sameVersions(a, b []schemaObject) bool {
	set := func(os []schemaObject) []string {
		out := make([]string, len(os))
		for i, o := range os {
			out[i] = o.version()
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	return slices.Equal(set(a), set(b))
}

// transactionFindings returns what the transaction changed of the schema
// between before and after as findings of reachableChange: a table that it
// dropped, with the rank of a relation gone; the first change that it alone
// made, which counts the others, with a rank of its own; and the first
// object that another session and the transaction both changed, with the
// rank of a name that the check cannot tell apart.
func transactionFindings(before, after schemaReading) []reachableFinding {
	dropped, made, again := transactionChanges(before, after)
	var found []reachableFinding
	if len(dropped) > 0 {
		found = append(found, reachableFinding{rank: rankGone, name: dropped[0], err: droppedError(dropped[0])})
	}
	if len(made) > 0 {
		found = append(found, reachableFinding{rank: rankObject, name: made[0].object.table, err: madeError(made)})
	}
	if len(again) > 0 {
		found = append(found, reachableFinding{rank: rankUnclear, name: again[0].object.table, err: againError(again[0].object)})
	}
	return found
}

// madeError is the error of the changes that the transaction of the apply
// made to the schema of the tables that the deletions reach: it names the
// first, as it was made, and counts the others.
func madeError(made []transactionChange) error {
	did, does := made[0].texts()
	more := ""
	if n := len(made) - 1; n > 0 {
		more = fmt.Sprintf(", and made %d more %s to that schema", n, plural(int64(n), "change", "changes"))
	}
	return fmt.Errorf("the transaction of the apply changed the schema of the tables that the deletions reach: %s %s while the apply ran%s, "+
		"so the deletions may have done other than the plan shows: the apply stops before its commit, and nothing was changed: %s",
		byTransaction, did, more, findWhat(does))
}

// againError is the error of an object that another session changed after
// the snapshot of the apply, and that the transaction of the apply changed
// again: the transaction sees both versions of its row, and cannot tell
// what the other session did.
func againError(o schemaObject) error {
	what := o.what()
	return fmt.Errorf("another session changed %s after the apply began, and %s changed it again in the transaction of the apply, "+
		"so the apply cannot tell what either did to it: the apply stops before its commit, and nothing was changed: %s%s",
		what, byTransaction, runAgain, findWhat("changes "+trimComma(what)))
}

// what names the object, with its table, and for a foreign key the table
// that it references.
func (o schemaObject) what() string {
	switch o.kind {
	case schemaPartition:
		return fmt.Sprintf("partition %s of table %s", o.otherTable, o.table)
	case schemaForeignKey:
		return fmt.Sprintf("foreign key %q of table %s, which references table %s,", o.name, o.table, o.otherTable)
	case schemaConstraint:
		return fmt.Sprintf("constraint %q of table %s", o.name, o.table)
	case schemaTrigger:
		return fmt.Sprintf("trigger %q of table %s", o.name, o.table)
	}
	return fmt.Sprintf("rule %q of table %s", o.name, o.table)
}

// texts says what the transaction did to the object, in the past, and what
// does it, in the present, for the advice. The clause of a foreign key that
// names the referenced table ends with a comma in the past, before "while
// the apply ran", and findWhat gives the present its own.
func (c transactionChange) texts() (did, does string) {
	o, w := c.object, c.was
	what := o.what()
	switch {
	case o.kind == schemaPartition && c.added:
		return fmt.Sprintf("attached or created partition %s of table %s", o.otherTable, o.table),
			fmt.Sprintf("attaches table %s to table %s, or creates it", o.otherTable, o.table)
	case o.kind == schemaPartition && c.removed:
		return fmt.Sprintf("detached or dropped partition %s of table %s", o.otherTable, o.table),
			fmt.Sprintf("detaches table %s from table %s, or drops it", o.otherTable, o.table)
	case c.removed:
		return "dropped " + what, "drops " + trimComma(what)
	case c.added && (o.kind == schemaForeignKey || o.kind == schemaConstraint):
		return "added " + what, "adds " + trimComma(what)
	case c.added:
		return "created " + what, "creates " + trimComma(what)
	case w.name != o.name:
		did, does = fmt.Sprintf("renamed %s to %q", w.what(), o.name), "renames "+trimComma(w.what())
		if w.def != o.def || w.enabled != o.enabled {
			did, does = did+", and changed it", does+", and changes it"
		}
		return did, does
	case o.kind == schemaForeignKey || o.kind == schemaConstraint:
		return "changed " + trimComma(what) + ", or enabled or disabled its triggers,", "changes " + trimComma(what) + ", or enables or disables its triggers"
	case w.def == o.def && (o.kind == schemaTrigger || o.kind == schemaRule):
		return enabledTexts(what, w.enabled, o.enabled)
	}
	did, does = "changed "+what, "changes "+what
	if w.enabled != o.enabled {
		d, ds := enabledTexts("it", w.enabled, o.enabled)
		did, does = did+", and "+d, does+", and "+ds
	}
	return did, does
}

// enabledTexts says how a trigger or a rule, what, went from firing as was
// says to firing as now says (tgenabled, ev_enabled): disabled, enabled, or
// enabled for other values of session_replication_role.
func enabledTexts(what, was, now string) (did, does string) {
	switch {
	case now == "D":
		return "disabled " + what, "disables " + what
	case was == "D":
		return "enabled " + what, "enables " + what
	}
	return "enabled " + what + " for other values of session_replication_role", "enables " + what + " for other values of session_replication_role"
}

// trimComma leaves out the comma that ends the clause of a referenced table.
func trimComma(what string) string {
	if what != "" && what[len(what)-1] == ',' {
		return what[:len(what)-1]
	}
	return what
}
