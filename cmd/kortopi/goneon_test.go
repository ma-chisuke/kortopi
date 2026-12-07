package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/dialect"
)

// A run whose connection closed with its transaction open, with no interrupt,
// prints the line of a session that may still run on the server after its
// error. An apply and an export print it before the line of their outcome,
// which stays the last line; a plan, which has no such line, ends with it.
// The line of the second session of an apply follows the one of the session
// of the apply (ADR-0075).
func TestGoneOnLineBeforeTheOutcome(t *testing.T) {
	t.Parallel()

	own := "the connection closed before PostgreSQL said that the session of the run ended: find it in pg_stat_activity"
	check := "the connection closed before PostgreSQL said that the read-only session of the check after the deletions ended: find it in pg_stat_activity"
	lost := errors.New("unexpected EOF")
	tests := []struct {
		name string
		args func(dir string) []string
		// fail is the call that fails as the connection closes, as the
		// session returns its error, and lines the lines of the sessions
		// that may go on, as Close says them.
		fail       string
		lines      string
		missing    bool
		wantStderr func(dir string) string
	}{
		{
			name: "plan", args: func(dir string) []string { return []string{"plan", "--dir", dir} },
			fail: "Diff", lines: own,
			wantStderr: func(string) string {
				return "kortopi: unexpected EOF\n" +
					"kortopi: " + own + "\n"
			},
		},
		{
			name: "apply", args: func(dir string) []string { return []string{"apply", "--dir", dir} },
			fail: "Insert app.plans", lines: own,
			wantStderr: func(string) string {
				return "kortopi: unexpected EOF\n" +
					"kortopi: " + own + "\n" +
					"kortopi: nothing was changed\n"
			},
		},
		{
			name: "apply with the line of the second session", args: func(dir string) []string { return []string{"apply", "--dir", dir} },
			fail: "Insert app.plans", lines: own + "\n" + check,
			wantStderr: func(string) string {
				return "kortopi: unexpected EOF\n" +
					"kortopi: " + own + "\n" +
					"kortopi: " + check + "\n" +
					"kortopi: nothing was changed\n"
			},
		},
		{
			name: "apply whose commit was not sent", args: func(dir string) []string { return []string{"apply", "--dir", dir} },
			fail: "Commit", lines: own,
			wantStderr: func(string) string {
				return "kortopi: unexpected EOF\n" +
					"kortopi: " + own + "\n" +
					"kortopi: nothing was changed\n"
			},
		},
		{
			name: "export whose write failed", args: func(dir string) []string {
				return []string{"export", "--dir", filepath.Join(dir, "out"), "--table", "app.plans"}
			},
			fail: "Write app.plans", lines: own,
			wantStderr: func(dir string) string {
				return "kortopi: export table app.plans into " + filepath.Join(dir, "out", "app", "plans.csv") + ": unexpected EOF\n" +
					"kortopi: " + own + "\n" +
					"kortopi: no file was written\n"
			},
		},
		{
			// A mistake that the export finds before it writes has no line of
			// the outcome: the line of the session ends the output.
			name: "export of a table that the database lacks", args: func(dir string) []string {
				return []string{"export", "--dir", filepath.Join(dir, "out"), "--table", "app.plans"}
			},
			missing: true, lines: own,
			wantStderr: func(string) string {
				return "kortopi: table app.plans does not exist: correct the name, or apply the schema first\n" +
					"kortopi: " + own + "\n"
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := writeFiles(t, twoTables)
			s := &fakeSession{
				diffs: newPlan, exportable: []declaration.TableName{plans},
				closeErr: errors.Join(errors.New("roll back: conn closed"), &dialect.NotEndedError{Message: tt.lines}),
			}
			switch tt.fail {
			case "":
			case "Diff":
				s.diffErr = lost
			default:
				s.fail = map[string]error{tt.fail: lost}
			}
			if tt.missing {
				s.exportable = nil
				s.missing = map[declaration.TableName]bool{plans: true}
			}
			fd := &fakeDialect{session: s}
			var stdout, stderr strings.Builder
			code := run(t.Context(), tt.args(dir), env{stdout: &stdout, stderr: &stderr, dialects: fd.registry(t)})
			if code != exitError || stderr.String() != tt.wantStderr(dir) {
				t.Errorf("kortopi %s = %d, stderr\n%s\nwant %d, stderr\n%s", tt.name, code, stderr.String(), exitError, tt.wantStderr(dir))
			}
		})
	}
}
