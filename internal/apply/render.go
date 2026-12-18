package apply

import (
	"bytes"
	"fmt"
	"io"

	"github.com/ma-chisuke/kortopi/internal/plan"
)

// RenderSummary writes what an apply wrote, for the lines after its plan,
// which Options.Planned shows: a blank line and the count of the rows
// inserted, updated, and deleted, and a line of the rows that the deletions
// also deleted and changed through foreign keys (ADR-0039), and a line for
// each table of allow_unplanned_changes that the transaction changed beyond
// the plan, with what it did there (ADR-0051, ADR-0084). When writes found
// fewer rows than the plan shows, a line says which, and that the other
// writes of the apply had done their work already, as the check of the
// counts and the check before the commit confirmed (ADR-0042, ADR-0084). A line follows for each sequence
// of the plan: where the apply moved it, as the database read it after the
// move, or why it left it, without the advice, which SequenceNotes gives
// (ADR-0045). When
// deletions were left out, a line counts them, with what they would also
// do, and names the flag that allows them (ADR-0018); when the plan held
// nothing else to write, that line stands alone and says that nothing was
// written. An
// apply that found nothing to change writes nothing more than its plan,
// which says so.
func RenderSummary(w io.Writer, r *Result) error {
	if r.Plan.Empty() {
		return nil
	}
	var b bytes.Buffer
	b.WriteString("\n")
	wrote := r.Committed || r.Inserted+r.Updated+r.Deleted > 0
	totals := r.Plan.Totals()
	if wrote || r.SkippedDeletes == 0 {
		fmt.Fprintf(&b, "Applied: %d inserted, %d updated, %d deleted.\n", r.Inserted, r.Updated, r.Deleted)
		if reach := plan.Reach(totals, "deleted", "changed"); r.Deleted > 0 && reach != "" {
			deletions := "deletions"
			if r.Deleted == 1 {
				deletions = "deletion"
			}
			fmt.Fprintf(&b, "Through foreign keys, the %s also %s.\n", deletions, reach)
		}
		for _, u := range r.Unplanned {
			b.WriteString(unplannedLine(u) + "\n")
		}
		for _, line := range unevenLines(r.Uneven) {
			b.WriteString(line + "\n")
		}
		for _, s := range r.Sequences {
			fmt.Fprintf(&b, "Sequence %s of %s (%s): %s.\n",
				plan.FormatSequence(s.Name), plan.FormatTable(s.Table), plan.FormatName(s.Column), plan.SequenceState(&s.Sequence))
		}
	}
	if r.SkippedDeletes > 0 {
		var tables int
		for i := range r.Plan.Tables {
			if len(r.Plan.Tables[i].Diff.Deletes) > 0 {
				tables++
			}
		}
		them, their := "them", "their"
		if r.SkippedDeletes == 1 {
			them, their = "it", "its"
		}
		fmt.Fprintf(&b, "Not deleted: %s of %s.", rows(r.SkippedDeletes), plural(tables, "table", "tables"))
		if !wrote {
			// The plan can hold more than the deletions, such as stored rows
			// that a mode deletes none of (ADR-0046), but nothing else that
			// an apply writes.
			b.WriteString(" The plan holds nothing else to write, so nothing was written.")
		}
		if reach := plan.Reach(totals, "delete", "change"); reach != "" {
			fmt.Fprintf(&b, " Through foreign keys, %s deletion would also %s.", their, reach)
		}
		fmt.Fprintf(&b, " Run apply with --allow-delete to delete %s.\n", them)
	}
	_, err := w.Write(b.Bytes())
	return err
}

// SequenceNotes returns a note for each sequence of an apply that its
// column still calls to move, after the apply, or that the apply could not
// read (ADR-0045): where the sequence stands, as the apply read it after its
// move, why it stays there, and what to do, with the statement that moves
// it by hand, as in "note: sequence billing.fees_id_seq of column id of
// table billing.fees: next value 3, not moved to 4: the role may not take
// values from the sequence: grant ..., or take 1 value from it as a role
// that may, with SELECT ...". A sequence that moved, or that stays for
// good, as one that cycles, gets none. kortopi prints the notes on standard
// error after the summary, as an export prints its notes.
func SequenceNotes(r *Result) []string {
	return NotesOf(r.Sequences)
}

// NotesOf returns the notes of SequenceNotes for sequences, as for the
// sequences that a commit whose outcome is not known may have left behind
// (SequencesMovedError.Left).
func NotesOf(sequences []SequenceMove) []string {
	var notes []string
	for _, s := range sequences {
		if !noted(&s.Sequence) {
			continue
		}
		notes = append(notes, fmt.Sprintf("note: sequence %s of column %s of table %s: %s",
			plan.FormatSequence(s.Name), plan.FormatName(s.Column), plan.FormatTable(s.Table), plan.SequenceText(&s.Sequence)))
	}
	return notes
}

// noted reports whether a sequence of the result of an apply gets a note:
// one with advice, which a sequence left behind the values of its column
// has, and one whose position the apply does not know.
func noted(s *plan.Sequence) bool {
	return s.Advice != "" || s.Unread || s.Unknown
}

// unplannedLine returns the line of what the transaction did beyond the
// plan to a table of allow_unplanned_changes (ADR-0051), as in "Unplanned
// changes in shop.category_labels, by the counts of the database: 2
// deletions." It claims no more than the counts show, which are counts of
// the database for the transaction and not rows that the table lost or
// gained: the deletions beyond those that the plan counted, the insertions
// beyond those of the plan, and the updates. The database counts what a
// block of a trigger rolled back too, and a row that moves to another
// partition as a deletion and an insertion. In a table where the plan can
// update rows too, by its own updates or by its foreign keys, only the
// updates beyond the most that it allows are beyond the plan for certain.
// A table whose counts the transaction set back, as a TRUNCATE does, gets a
// line that says so, with what the database counted since (ADR-0084).
func unplannedLine(u Unplanned) string {
	var parts []string
	if u.Deleted > 0 {
		parts = append(parts, plural(u.Deleted, "deletion", "deletions"))
	}
	if u.Inserted > 0 {
		parts = append(parts, plural(u.Inserted, "insertion", "insertions"))
	}
	if u.SetBack {
		if u.Updates > 0 {
			parts = append(parts, plural(u.Updates, "update", "updates"))
		}
		since := "no deletion, update, or insertion"
		if len(parts) > 0 {
			since = joinAnd(parts)
		}
		return "Unplanned changes in " + plan.FormatTable(u.Table) + ": the transaction set its counts back, as a TRUNCATE does, and the database counted " +
			since + " since."
	}
	if u.Updates > u.MostUpdates {
		updates := plural(u.Updates, "update", "updates")
		if u.MostUpdates > 0 {
			by := "foreign keys"
			switch {
			case u.PlannedUpdates >= u.MostUpdates:
				by = "the plan"
			case u.PlannedUpdates > 0:
				by = "the plan and its foreign keys"
			}
			updates += fmt.Sprintf(", at most %d of them by %s", u.MostUpdates, by)
		}
		parts = append(parts, updates)
	}
	return "Unplanned changes in " + plan.FormatTable(u.Table) + ", by the counts of the database: " + joinAnd(parts) + "."
}

// unevenLines returns the line of the writes that found fewer rows than the
// plan shows, whose work the other writes of the apply had done already, or
// nothing: rows to insert that were there already, rows to delete that were
// gone already, and rows to update that held their declared values already.
func unevenLines(uneven []Uneven) []string {
	if len(uneven) == 0 {
		return nil
	}
	fewer := make([]string, len(uneven))
	for i, u := range uneven {
		n := u.Planned - u.Wrote
		switch u.Kind {
		case KindInsert:
			fewer[i] = rowsTo(n, KindInsert) + " into " + u.Table.String() + " " + word(n, "was", "were") + " there already"
		case KindDelete:
			fewer[i] = rowsTo(n, KindDelete) + " from " + u.Table.String() + " " + word(n, "was", "were") + " gone already"
		default:
			fewer[i] = rowsTo(n, KindUpdate) + " of " + u.Table.String() + " held " + word(n, "its", "their") + " declared values already"
		}
	}
	return []string{"Fewer than planned: " + joinAnd(fewer) + ", after the other writes of the apply."}
}
