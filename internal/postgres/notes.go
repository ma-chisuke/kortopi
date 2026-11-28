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
// such as the warning of a commit whose wait for a synchronous standby was
// cancelled, after which the commit is made but the standby may not have the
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
func (n *serverNotes) receive(_ *pgconn.PgConn, notice *pgconn.Notice) {
	if n == nil || n.w == nil || notice.SeverityUnlocalized != "WARNING" {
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
// known: committed is true when the commit was made.
func (n *serverNotes) endCommit(committed bool) {
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.committing = false
	for _, notice := range n.held {
		if !committed {
			n.write(warningNote(notice))
			continue
		}
		line := "note: the commit was made, and the server warned during it: " + noticeText(notice)
		if strings.Contains(notice.Message, "synchronous replication") {
			// The warning of a wait for a synchronous standby that another
			// session cancelled, which PostgreSQL sends without a SQLSTATE of
			// its own, after the commit was made. The message is that of a
			// server whose messages are in English.
			line += ": the changes may not be on a synchronous standby yet: " +
				"check the standbys that synchronous_standby_names names, as pg_stat_replication shows them, before you rely on the changes there"
		}
		n.write(line)
	}
	n.held = nil
}

// write writes one line, and drops an error of the writer: a note is not
// worth failing a run for.
func (n *serverNotes) write(line string) {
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
