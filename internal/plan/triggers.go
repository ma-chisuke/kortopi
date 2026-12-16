package plan

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// TableWrites is what a plan writes into one declared table, for
// Database.Triggers (ADR-0081).
type TableWrites struct {
	Name declaration.TableName
	// Inserts, Updates, and Deletes say whether the plan has rows of each
	// kind for the table.
	Inserts bool
	Updates bool
	Deletes bool
	// Set holds, for a table with rows to update, the columns that the
	// UPDATE of an apply sets: every compared column (ADR-0026). Changed holds
	// those whose values the updates change, in the same order: the columns
	// that the plan as SQL sets (ADR-0029).
	Set     []string
	Changed []string
}

// Triggers names the triggers, the rules, and the event triggers that a run
// of a plan can fire (ADR-0081): plain facts to print, which the database
// package reads by the rules of its database.
type Triggers struct {
	// Tables holds the relations whose triggers or rules the run can fire,
	// in the order of the lines of a plan: the tables that the plan writes,
	// in the order of the plan, each followed by its partitions, by schema
	// and then by name; then the relations that only foreign keys reach, in
	// the same way.
	Tables []TriggerTable
	// Events holds the event triggers that the run can fire.
	Events []EventTrigger
	// Stopped is true when the walk of the deletions met a step whose effect
	// is not known (ADR-0039), but for a foreign key whose triggers are
	// disabled, which runs no action: the names stop there.
	Stopped bool
}

// TriggerTable is a relation whose triggers or rules a run can fire.
type TriggerTable struct {
	Name declaration.TableName
	// Reached is true for a relation that only foreign keys reach: no table
	// of the plan writes it, and it is no partition of one.
	Reached bool
	Names   []Trigger
}

// Trigger is a trigger or a rule that a run can fire.
type Trigger struct {
	Name string
	Rule bool
	// Kinds holds the kinds of write that can fire it in an apply, and
	// SQLKinds those in a session that runs the plan as SQL. They differ only
	// for a trigger UPDATE OF certain columns of a table that the plan
	// updates: an apply sets every compared column (ADR-0026), and the plan
	// as SQL only those whose values differ (ADR-0029).
	Kinds    WriteKinds
	SQLKinds WriteKinds
}

// WriteKinds holds kinds of write.
type WriteKinds struct {
	Insert bool
	Update bool
	Delete bool
}

// Any reports whether k holds a kind.
func (k WriteKinds) Any() bool {
	return k.Insert || k.Update || k.Delete
}

// String returns the kinds as a plan prints them, in the order INSERT,
// UPDATE, DELETE, as in "INSERT, DELETE".
func (k WriteKinds) String() string {
	var kinds []string
	if k.Insert {
		kinds = append(kinds, "INSERT")
	}
	if k.Update {
		kinds = append(kinds, "UPDATE")
	}
	if k.Delete {
		kinds = append(kinds, "DELETE")
	}
	return strings.Join(kinds, ", ")
}

// EventTrigger is an event trigger that a run can fire, with its event, such
// as ddl_command_end.
type EventTrigger struct {
	Name  string
	Event string
}

// The lines of the names (ADR-0081).
const (
	triggersLine = "The changes can fire these %s, and the plan does not show what they do:"
	stoppedLine  = "Where the plan cannot tell what a foreign key reaches, it names no trigger."
	eventsLine   = "The run can fire these event triggers, and the plan does not show what they do: "
)

// TriggerLines returns the lines of a plan that name the triggers, the
// rules, and the event triggers that its run can fire (ADR-0081), for the
// plan as text and an apply, or, when sql is true, for the plan as SQL,
// whose updates fire other triggers UPDATE OF certain columns:
//
//   - a line that says "these triggers", "these rules", or "these triggers
//     and rules", after what the lines under it hold;
//   - a line for each relation, indented by two spaces, in the order of
//     Triggers.Tables, with ", through a foreign key" after a relation that
//     only foreign keys reach: its triggers by name, and then its rules by
//     name, each with the word rule, and each followed by the kinds of write
//     that can fire it;
//   - when the walk of the deletions stopped at a step whose effect is not
//     known, a line that says that the names stop there;
//   - a line of the event triggers, by name, each with its event.
//
// A name prints as FormatName prints it, by bytes in its order, which is the
// order in which PostgreSQL fires the triggers of one kind. No list is cut.
// A plan without a name prints none of these lines. A plan prints them after
// the lines of the tables of allow_unplanned_changes, and the plan as SQL
// writes them as comments in its header.
func (p *Plan) TriggerLines(sql bool) []string {
	if p == nil {
		return nil
	}
	var tables []string
	var triggers, rules bool
	for _, t := range p.Triggers.Tables {
		names := slices.Clone(t.Names)
		slices.SortStableFunc(names, func(a, b Trigger) int {
			if a.Rule != b.Rule {
				if a.Rule {
					return 1
				}
				return -1
			}
			return cmp.Compare(a.Name, b.Name)
		})
		var fields []string
		for _, n := range names {
			kinds := n.Kinds
			if sql {
				kinds = n.SQLKinds
			}
			if !kinds.Any() {
				continue
			}
			field := FormatName(n.Name)
			if n.Rule {
				field = "rule " + field
				rules = true
			} else {
				triggers = true
			}
			fields = append(fields, field+" ("+kinds.String()+")")
		}
		if len(fields) == 0 {
			continue
		}
		line := "  " + FormatTable(t.Name)
		if t.Reached {
			line += ", through a foreign key"
		}
		tables = append(tables, line+": "+strings.Join(fields, ", "))
	}
	events := slices.Clone(p.Triggers.Events)
	slices.SortStableFunc(events, func(a, b EventTrigger) int { return cmp.Compare(a.Name, b.Name) })
	if len(tables) == 0 && len(events) == 0 {
		return nil
	}

	var lines []string
	if len(tables) > 0 {
		what := "triggers"
		switch {
		case triggers && rules:
			what = "triggers and rules"
		case rules:
			what = "rules"
		}
		lines = append(append(lines, fmt.Sprintf(triggersLine, what)), tables...)
	}
	if p.Triggers.Stopped {
		lines = append(lines, stoppedLine)
	}
	if len(events) > 0 {
		fields := make([]string, len(events))
		for i, e := range events {
			fields[i] = FormatName(e.Name) + " (" + e.Event + ")"
		}
		lines = append(lines, eventsLine+strings.Join(fields, ", ")+".")
	}
	return lines
}

// Writing returns what the plan writes into each table with a row to
// insert, update, or delete, in the order of tables, for Database.Triggers.
func Writing(tables []Table) []TableWrites {
	var writes []TableWrites
	for i := range tables {
		t := &tables[i]
		if t.PendingTable || !t.Diff.changes() {
			continue
		}
		w := TableWrites{Name: t.Name, Inserts: len(t.Diff.Inserts) > 0, Updates: len(t.Diff.Updates) > 0, Deletes: len(t.Diff.Deletes) > 0}
		if w.Updates {
			w.Set = slices.Clone(t.Compare)
			for _, c := range t.Compare {
				if slices.ContainsFunc(t.Diff.Updates, func(u Update) bool {
					return slices.ContainsFunc(u.Changes, func(ch Change) bool { return ch.Column == c })
				}) {
					w.Changed = append(w.Changed, c)
				}
			}
		}
		writes = append(writes, w)
	}
	return writes
}
