package postgres

import (
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// raised is the routine of PostgreSQL that sends a warning of RAISE in
// PL/pgSQL, which names it, as each notice of PostgreSQL names where in its
// source it was raised.
const raised = "exec_stmt_raise"

// The two warnings of a wait for a synchronous standby that ends early, as
// PostgreSQL sends them: after a cancel, and after an end of the session or
// a fast shutdown, which closes the connection next.
var (
	standbyCancelled = &pgconn.Notice{
		SeverityUnlocalized: "WARNING", Code: "01000", Message: "canceling wait for synchronous replication due to user request",
		Detail: "The transaction has already committed locally, but might not have been replicated to the standby.", File: "syncrep.c", Routine: "SyncRepWaitForLSN",
	}
	standbyTerminated = &pgconn.Notice{
		SeverityUnlocalized: "WARNING", Code: "57P01", Message: "canceling the wait for synchronous replication and terminating connection due to administrator command",
		Detail: "The transaction has already committed locally, but might not have been replicated to the standby.", File: "syncrep.c", Routine: "SyncRepWaitForLSN",
	}
)

// A warning of the server is a note, at once, or, during the commit, once
// the outcome of the commit is known, which a commit that was made names; a
// warning of the wait for a synchronous standby says what to check, by the
// function that sent it, in any language. A notice below WARNING is left out.
// A notice without the field of its severity that PostgreSQL never
// translates, as something between kortopi and the server can send, has its
// severity in the other field (severity, ADR-0072), and a warning that names
// no place in the source of PostgreSQL says that it came from something
// between, also during a commit (warner, ADR-0070).
func TestServerNotes(t *testing.T) {
	var b strings.Builder
	n := &serverNotes{w: &b}
	n.receive(nil, &pgconn.Notice{SeverityUnlocalized: "NOTICE", Message: "relation exists, skipping"})
	n.receive(nil, &pgconn.Notice{SeverityUnlocalized: "WARNING", Code: "01000", Message: "the trigger warns", Detail: "two\nlines", Hint: "h", Routine: raised})
	n.receive(nil, &pgconn.Notice{Severity: "NOTICE", Message: "a notice from something between"})
	n.receive(nil, &pgconn.Notice{Severity: "WARNING", Message: "a warning from something between"})
	if want := "note: the server warned: the trigger warns (detail: two lines) (hint: h)\n" +
		"note: something between kortopi and the server, such as a connection pooler, warned: a warning from something between\n"; b.String() != want {
		t.Errorf("notes =\n%s\nwant\n%s", b.String(), want)
	}
	b.Reset()
	n.startCommit()
	n.receive(nil, standbyCancelled)
	if b.Len() != 0 {
		t.Errorf("a warning of the commit was written before its outcome: %s", b.String())
	}
	if !n.endCommit(true) {
		t.Error("endCommit did not report the warning of the wait for a synchronous standby")
	}
	want := "note: the commit was made, and the server warned during it: canceling wait for synchronous replication due to user request " +
		"(detail: The transaction has already committed locally, but might not have been replicated to the standby.): " +
		"the changes may not be on a synchronous standby yet: " +
		"check the standbys that synchronous_standby_names names, as pg_stat_replication shows them, before you rely on the changes there\n"
	if b.String() != want {
		t.Errorf("notes of the commit =\n%s\nwant\n%s", b.String(), want)
	}
	// The same warning from a server in another language.
	b.Reset()
	n = &serverNotes{w: &b}
	n.startCommit()
	n.receive(nil, &pgconn.Notice{
		SeverityUnlocalized: "WARNING", Code: "01000", Message: "annulation de l'attente pour la réplication synchrone",
		File: "syncrep.c", Routine: "SyncRepWaitForLSN",
	})
	n.endCommit(true)
	want = "note: the commit was made, and the server warned during it: annulation de l'attente pour la réplication synchrone: " +
		"the changes may not be on a synchronous standby yet: " +
		"check the standbys that synchronous_standby_names names, as pg_stat_replication shows them, before you rely on the changes there\n"
	if b.String() != want {
		t.Errorf("notes of the commit, in French =\n%s\nwant\n%s", b.String(), want)
	}
	// Another warning of a commit that was made says so, with no more, also
	// with the words of the warning of the wait.
	b.Reset()
	n.startCommit()
	n.receive(nil, &pgconn.Notice{SeverityUnlocalized: "WARNING", Code: "01000", Message: "canceling wait for synchronous replication, says a trigger", Routine: raised})
	if n.endCommit(true) {
		t.Error("endCommit reported a warning of a trigger as one of the wait for a synchronous standby")
	}
	if want := "note: the commit was made, and the server warned during it: canceling wait for synchronous replication, says a trigger\n"; b.String() != want {
		t.Errorf("notes of another warning of the commit =\n%s\nwant\n%s", b.String(), want)
	}
	// A warning of the commit from something between says so, whether the
	// commit was made or not.
	between := &pgconn.Notice{Severity: "WARNING", Message: "the pool pauses"}
	for _, committed := range []bool{true, false} {
		b.Reset()
		n = &serverNotes{w: &b}
		n.startCommit()
		n.receive(nil, between)
		n.endCommit(committed)
		want := "note: something between kortopi and the server, such as a connection pooler, warned: the pool pauses\n"
		if committed {
			want = "note: the commit was made, and something between kortopi and the server, such as a connection pooler, warned during it: the pool pauses\n"
		}
		if b.String() != want {
			t.Errorf("notes of a warning from something between during a commit, made %v =\n%s\nwant\n%s", committed, b.String(), want)
		}
	}
	// A commit that got no answer says no more than the warning, and reports
	// it, for the error of the commit.
	b.Reset()
	n = &serverNotes{w: &b}
	n.startCommit()
	n.receive(nil, standbyTerminated)
	if !n.endCommit(false) {
		t.Error("endCommit did not report the warning of the wait of a commit that got no answer")
	}
	if want := "note: the server warned: " + noticeText(standbyTerminated) + "\n"; b.String() != want {
		t.Errorf("notes of a commit without an answer =\n%s\nwant\n%s", b.String(), want)
	}
	// Without a writer, the warning of the commit still counts.
	quiet := &serverNotes{}
	quiet.startCommit()
	quiet.receive(nil, standbyTerminated)
	if !quiet.endCommit(false) {
		t.Error("endCommit without a writer did not report the warning of the wait")
	}
	quiet.finish()
	// Without notes, nothing happens.
	var none *serverNotes
	none.receive(nil, standbyCancelled)
	none.startCommit()
	none.endCommit(true)
	none.finish()
}

// A run shows each text of a warning once, and the first maxNotes different
// ones, and says when its session closes how many it did not show; a warning
// of a commit that was made is shown beyond them, also when its text came
// before the commit.
func TestServerNotesBound(t *testing.T) {
	var b strings.Builder
	n := &serverNotes{w: &b}
	var want strings.Builder
	for i := range maxNotes + 3 {
		warning := &pgconn.Notice{SeverityUnlocalized: "WARNING", Message: fmt.Sprintf("row %d written", i), Routine: raised}
		n.receive(nil, warning)
		n.receive(nil, warning)
		if i < maxNotes {
			fmt.Fprintf(&want, "note: the server warned: row %d written\n", i)
		}
	}
	// A warning of the commit is shown, once for each text, also with a
	// text that was shown before the commit, or after the first maxNotes.
	n.startCommit()
	for _, text := range []string{"row 0 written", "row 12 written", "row 12 written"} {
		n.receive(nil, &pgconn.Notice{SeverityUnlocalized: "WARNING", Message: text, Routine: raised})
	}
	n.receive(nil, standbyCancelled)
	n.endCommit(true)
	n.finish()
	want.WriteString("note: the commit was made, and the server warned during it: row 0 written\n" +
		"note: the commit was made, and the server warned during it: row 12 written\n")
	want.WriteString("note: the commit was made, and the server warned during it: " + noticeText(standbyCancelled) + ": " +
		"the changes may not be on a synchronous standby yet: " +
		"check the standbys that synchronous_standby_names names, as pg_stat_replication shows them, before you rely on the changes there\n")
	want.WriteString("note: the server sent 17 more warnings, which kortopi did not show: 11 that repeated a warning above, and 6 after the first 10 different ones\n")
	if b.String() != want.String() {
		t.Errorf("notes =\n%s\nwant\n%s", b.String(), want.String())
	}
	// The count is written once.
	b.Reset()
	n.finish()
	if b.Len() != 0 {
		t.Errorf("a second finish wrote %q", b.String())
	}
	for _, tt := range []struct {
		repeated, beyond int
		want             string
	}{
		{0, 0, ""},
		{1, 0, "note: the server sent 1 more warning that repeated a warning above, which kortopi did not show"},
		{2, 0, "note: the server sent 2 more warnings that repeated a warning above, which kortopi did not show"},
		{0, 1, "note: the server sent 1 more warning after the first 10 different ones, which kortopi did not show"},
		{0, 4, "note: the server sent 4 more warnings after the first 10 different ones, which kortopi did not show"},
		{1, 1, "note: the server sent 2 more warnings, which kortopi did not show: 1 that repeated a warning above, and 1 after the first 10 different ones"},
	} {
		if got := notShownNote(tt.repeated, tt.beyond); got != tt.want {
			t.Errorf("notShownNote(%d, %d) = %q, want %q", tt.repeated, tt.beyond, got, tt.want)
		}
	}
}

// The warnings of the commit have a bound of their own, and are counted
// beyond it, as a deferred trigger that warns for each row makes them; the
// warning of the wait for a synchronous standby is shown beyond it. The
// notice of the commit holds no more of them than it shows. A commit that
// was not made shows its warnings by the rule of the other warnings, so a
// text shown before the commit is not shown again.
func TestServerNotesOfTheCommit(t *testing.T) {
	var b strings.Builder
	n := &serverNotes{w: &b}
	n.startCommit()
	for i := range 2000 {
		n.receive(nil, &pgconn.Notice{SeverityUnlocalized: "WARNING", Message: fmt.Sprintf("row %d checked", i), Routine: raised})
	}
	n.receive(nil, standbyCancelled)
	if len(n.held) != maxNotes+1 {
		t.Errorf("the commit holds %d warnings, want %d", len(n.held), maxNotes+1)
	}
	n.endCommit(true)
	n.finish()
	var want strings.Builder
	for i := range maxNotes {
		fmt.Fprintf(&want, "note: the commit was made, and the server warned during it: row %d checked\n", i)
	}
	want.WriteString("note: the commit was made, and the server warned during it: " + noticeText(standbyCancelled) + ": " +
		"the changes may not be on a synchronous standby yet: " +
		"check the standbys that synchronous_standby_names names, as pg_stat_replication shows them, before you rely on the changes there\n")
	want.WriteString("note: the server sent 1990 more warnings after the first 10 different ones, which kortopi did not show\n")
	if b.String() != want.String() {
		t.Errorf("notes =\n%s\nwant\n%s", b.String(), want.String())
	}

	b.Reset()
	n = &serverNotes{w: &b}
	audited := &pgconn.Notice{SeverityUnlocalized: "WARNING", Message: "box rows are audited", Routine: raised}
	n.receive(nil, audited)
	n.startCommit()
	n.receive(nil, audited)
	n.endCommit(false)
	n.finish()
	want.Reset()
	want.WriteString("note: the server warned: box rows are audited\n" +
		"note: the server sent 1 more warning that repeated a warning above, which kortopi did not show\n")
	if b.String() != want.String() {
		t.Errorf("notes of a commit that was not made =\n%s\nwant\n%s", b.String(), want.String())
	}
}
