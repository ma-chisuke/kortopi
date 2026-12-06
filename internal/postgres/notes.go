package postgres

import (
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgconn"
)

// serverNotes writes the warnings that the server sends to the sessions of a
// run as notes: PostgreSQL sends them as notices, which a run would otherwise
// drop, such as the warning of a commit whose wait for a synchronous standby
// ended early, after which the commit is made but the standby may not have
// the changes. Notices below WARNING are left out. The sessions of a run, an
// apply and the second session of its check, share one (ADR-0056).
//
// A run shows the text of a warning once, and the first maxNotes different
// texts as they come: a trigger that warns for each row would otherwise fill
// standard error. It counts the warnings that it does not show, and says how
// many when its session closes (finish). A warning that comes during the
// commit waits for the outcome of the commit, so that the note can say that
// the commit was made. The warnings of the commit have a bound of their own,
// the first maxNotes different texts, beyond which they are counted, and a
// warning of the wait for a synchronous standby is always shown. When the
// commit was made, each that the bound keeps is shown as a note of the
// commit, also with a text that came before it, since that note says what
// came of the commit; when it was not, the rule of the other warnings
// applies.
type serverNotes struct {
	w io.Writer

	mu         sync.Mutex
	committing bool
	// held holds the warnings of the commit that the bound of the commit
	// keeps, and heldTexts their texts.
	held      []*pgconn.Notice
	heldTexts map[string]bool
	// shown holds the texts of the warnings that the run showed. repeated
	// counts the warnings not shown because their text was, and beyond those
	// not shown because maxNotes different ones were.
	shown            map[string]bool
	repeated, beyond int
}

// maxNotes is the number of different warnings that a run shows.
const maxNotes = 10

// receive takes a notice of the server, as pgconn.Config.OnNotice gives it.
// A warning of the commit is held, also without a writer, since the error of
// a commit that got no answer depends on it (endCommit).
func (n *serverNotes) receive(_ *pgconn.PgConn, notice *pgconn.Notice) {
	if n == nil || severity((*pgconn.PgError)(notice)) != "WARNING" {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.committing {
		n.hold(notice)
		return
	}
	n.show(notice, warningNote(notice), false)
}

// hold keeps a warning of the commit until endCommit, unless the commit has
// sent one of the same text, or maxNotes different ones and the warning is
// not one of the wait for a synchronous standby: it counts such a warning
// instead.
func (n *serverNotes) hold(notice *pgconn.Notice) {
	text := noticeText(notice)
	switch {
	case standbyWarning(notice):
	case n.heldTexts[text]:
		n.repeated++
		return
	case len(n.heldTexts) >= maxNotes:
		n.beyond++
		return
	}
	if n.heldTexts == nil {
		n.heldTexts = make(map[string]bool)
	}
	n.heldTexts[text] = true
	n.held = append(n.held, notice)
}

// startCommit holds the warnings that come from now on until endCommit.
func (n *serverNotes) startCommit() {
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.committing = true
}

// endCommit writes the warnings of the commit, now that its outcome is
// known: committed is true when the commit was made. It reports whether one
// of them was a warning of the wait for a synchronous standby
// (standbyWarning), which says that the server made the commit.
func (n *serverNotes) endCommit(committed bool) (standby bool) {
	if n == nil {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.committing = false
	for _, notice := range n.held {
		waited := standbyWarning(notice)
		standby = standby || waited
		if !committed {
			n.show(notice, warningNote(notice), waited)
			continue
		}
		line := "note: the commit was made, and " + warner(notice) + " warned during it: " + noticeText(notice)
		if waited {
			line += ": the changes may not be on a synchronous standby yet: " +
				"check the standbys that synchronous_standby_names names, as pg_stat_replication shows them, before you rely on the changes there"
		}
		if n.w != nil {
			n.write(line)
		}
	}
	n.held, n.heldTexts = nil, nil
	return standby
}

// note writes line, a note of the session itself, such as of a commit that
// the server confirms although its answer was an error (ADR-0069).
func (n *serverNotes) note(line string) {
	if n == nil || n.w == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.write(line)
}

// standbyWarning reports whether notice is a warning that the wait of a
// commit for a synchronous standby ended before the standby confirmed the
// commit: a cancel of the statement, an end of the session, or a fast
// shutdown of the server, after the server made the commit. PostgreSQL
// sends a warning without a SQLSTATE of its own for the cancel, and with
// that of an end of the session by an administrator (57P01) for the others,
// in the language of the server, so the name of the function that sent it,
// which PostgreSQL sends in every language, tells it: SyncRepWaitForLSN, from
// PostgreSQL 15 to 18.
func standbyWarning(notice *pgconn.Notice) bool {
	return notice.Routine == "SyncRepWaitForLSN"
}

// show writes line, the note of notice, unless the run has shown a warning
// of the same text, or maxNotes different ones and always is false: it
// counts such a warning instead.
func (n *serverNotes) show(notice *pgconn.Notice, line string, always bool) {
	if n.w == nil {
		return
	}
	text := noticeText(notice)
	switch {
	case n.shown[text]:
		n.repeated++
		return
	case len(n.shown) >= maxNotes && !always:
		n.beyond++
		return
	}
	if n.shown == nil {
		n.shown = make(map[string]bool)
	}
	n.shown[text] = true
	n.write(line)
}

// finish writes, as the session of the run closes, how many warnings the
// run did not show, if any.
func (n *serverNotes) finish() {
	if n == nil || n.w == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if line := notShownNote(n.repeated, n.beyond); line != "" {
		n.write(line)
	}
	n.repeated, n.beyond = 0, 0
}

// notShownNote says how many warnings a run did not show: repeated that
// repeated a warning that it showed, and beyond that came after maxNotes
// different ones.
func notShownNote(repeated, beyond int) string {
	first := fmt.Sprintf("after the first %d different ones", maxNotes)
	switch {
	case repeated > 0 && beyond > 0:
		return fmt.Sprintf("note: the server sent %d more warnings, which kortopi did not show: %d that repeated a warning above, and %d %s",
			repeated+beyond, repeated, beyond, first)
	case repeated > 0:
		return fmt.Sprintf("note: the server sent %d more %s that repeated a warning above, which kortopi did not show",
			repeated, plural(int64(repeated), "warning", "warnings"))
	case beyond > 0:
		return fmt.Sprintf("note: the server sent %d more %s %s, which kortopi did not show", beyond, plural(int64(beyond), "warning", "warnings"), first)
	}
	return ""
}

// write writes one line, and drops an error of the writer: a note is not
// worth failing a run for.
func (n *serverNotes) write(line string) {
	_, _ = fmt.Fprintln(n.w, line)
}

// warningNote is the note of a warning, which names where it came from
// (warner).
func warningNote(notice *pgconn.Notice) string {
	return "note: " + warner(notice) + " warned: " + noticeText(notice)
}

// warner names what sent the warning notice: the server, or, for a notice
// that names no place in the source of PostgreSQL, something between
// kortopi and the server, as for an error message (fromPostgreSQL,
// ADR-0070).
func warner(notice *pgconn.Notice) string {
	if fromPostgreSQL((*pgconn.PgError)(notice)) {
		return "the server"
	}
	return "something between kortopi and the server, such as a connection pooler,"
}

// noticeText is the message of a notice with its detail and its hint, on
// one line.
func noticeText(notice *pgconn.Notice) string {
	var b strings.Builder
	b.WriteString(noticeLine(notice.Message))
	if notice.Detail != "" {
		b.WriteString(" (detail: " + noticeLine(notice.Detail) + ")")
	}
	if notice.Hint != "" {
		b.WriteString(" (hint: " + noticeLine(notice.Hint) + ")")
	}
	return b.String()
}

// noticeLine returns s with each of its line breaks replaced by a space.
func noticeLine(s string) string {
	return strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(s)
}
