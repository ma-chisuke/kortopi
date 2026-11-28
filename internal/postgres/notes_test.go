package postgres

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// A warning of the server is a note, at once, or, during the commit, once
// the outcome of the commit is known, which a commit that was made names; a
// cancelled wait for a synchronous standby says what to check. A notice below
// WARNING is left out.
func TestServerNotes(t *testing.T) {
	var b strings.Builder
	n := &serverNotes{w: &b}
	n.receive(nil, &pgconn.Notice{SeverityUnlocalized: "NOTICE", Message: "relation exists, skipping"})
	n.receive(nil, &pgconn.Notice{SeverityUnlocalized: "WARNING", Code: "01000", Message: "the trigger warns", Detail: "two\nlines", Hint: "h"})
	if want := "note: the server warned: the trigger warns (detail: two lines) (hint: h)\n"; b.String() != want {
		t.Errorf("notes =\n%s\nwant\n%s", b.String(), want)
	}
	b.Reset()
	cancelled := &pgconn.Notice{
		SeverityUnlocalized: "WARNING", Code: "01000", Message: "canceling wait for synchronous replication due to user request",
		Detail: "The transaction has already committed locally, but might not have been replicated to the standby.",
	}
	n.startCommit()
	n.receive(nil, cancelled)
	if b.Len() != 0 {
		t.Errorf("a warning of the commit was written before its outcome: %s", b.String())
	}
	n.endCommit(true)
	want := "note: the commit was made, and the server warned during it: canceling wait for synchronous replication due to user request " +
		"(detail: The transaction has already committed locally, but might not have been replicated to the standby.): " +
		"the changes may not be on a synchronous standby yet: " +
		"check the standbys that synchronous_standby_names names, as pg_stat_replication shows them, before you rely on the changes there\n"
	if b.String() != want {
		t.Errorf("notes of the commit =\n%s\nwant\n%s", b.String(), want)
	}
	// Another warning of a commit that was made says so, with no more.
	b.Reset()
	n.startCommit()
	n.receive(nil, &pgconn.Notice{SeverityUnlocalized: "WARNING", Code: "01000", Message: "a deferred trigger warns"})
	n.endCommit(true)
	if want := "note: the commit was made, and the server warned during it: a deferred trigger warns\n"; b.String() != want {
		t.Errorf("notes of another warning of the commit =\n%s\nwant\n%s", b.String(), want)
	}
	// A commit that was not made says no more than the warning.
	b.Reset()
	n.startCommit()
	n.receive(nil, cancelled)
	n.endCommit(false)
	if want := "note: the server warned: " + noticeText(cancelled) + "\n"; b.String() != want {
		t.Errorf("notes of a failed commit =\n%s\nwant\n%s", b.String(), want)
	}
	// Without a writer, or without notes, nothing happens.
	var none *serverNotes
	none.receive(nil, cancelled)
	none.startCommit()
	none.endCommit(true)
	(&serverNotes{}).receive(nil, cancelled)
}
