package postgres

import (
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgconn"
)

// serverNotes writes the warnings that the server sends to a session as
// notes: PostgreSQL sends them as notices, which a run would otherwise drop,
// such as the warning of a commit whose wait for a synchronous standby ended
// early, after which the commit is made but the standby may not have the
// changes. A warning that comes during the commit waits for its outcome, so
// that the note can say that the commit was made. Notices below WARNING are
// left out.
type serverNotes struct {
	w io.Writer

	mu         sync.Mutex
	committing bool
	held       []*pgconn.Notice
}

// receive takes a notice of the server, as pgconn.Config.OnNotice gives it.
// A warning of the commit is held, also without a writer, since the error of
// a commit that got no answer depends on it (endCommit).
func (n *serverNotes) receive(_ *pgconn.PgConn, notice *pgconn.Notice) {
	if n == nil || notice.SeverityUnlocalized != "WARNING" {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.committing {
		n.held = append(n.held, notice)
		return
	}
	n.write(warningNote(notice))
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
		line := warningNote(notice)
		if committed {
			line = "note: the commit was made, and the server warned during it: " + noticeText(notice)
			if waited {
				line += ": the changes may not be on a synchronous standby yet: " +
					"check the standbys that synchronous_standby_names names, as pg_stat_replication shows them, before you rely on the changes there"
			}
		}
		n.write(line)
	}
	n.held = nil
	return standby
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

// write writes one line, and drops an error of the writer: a note is not
// worth failing a run for. Without a writer, it writes nothing.
func (n *serverNotes) write(line string) {
	if n.w == nil {
		return
	}
	_, _ = fmt.Fprintln(n.w, line)
}

// warningNote is the note of a warning of the server.
func warningNote(notice *pgconn.Notice) string {
	return "note: the server warned: " + noticeText(notice)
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
