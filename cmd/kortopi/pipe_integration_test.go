//go:build integration

package main

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// piped runs kortopi with args and the flags of the connection in a process
// of its own, as the binary runs (startPipedProcess), with stdout and stderr
// as its standard output and standard error. The process takes the settings
// of the connection of e through its dialect, as a run in the process of the
// test does (ADR-0052).
func (e *e2e) piped(t *testing.T, stdout, stderr *os.File, args ...string) *pipedProcess {
	t.Helper()
	return startPipedProcess(t, e.processEnv(t), stdout, stderr, append(args, e.conn...)...)
}

// planOfStatus is the plan of an apply of m/status.csv of interruptFiles to
// the rows of statusSchema.
var planOfStatus = lines(
	"m.status (upsert, key: code)",
	`  ~ code=paid  label: Paid -> "Paid in full"`,
	"  0 to insert, 1 to update",
	"",
	"Plan: 0 to insert, 1 to update, 0 to delete in 1 table.",
)

// rowsOfStatus reads the rows of m.status of statusSchema, as
// "open=Open paid=Paid".
const rowsOfStatus = "SELECT string_agg(code || '=' || label, ' ' ORDER BY code) FROM m.status"

// readUntil reads r, line by line, up to the end of the first line that
// starts with prefix, and returns what it read: all of r, when no such line
// comes before its end. It fails the test after a minute.
func readUntil(t *testing.T, r io.Reader, prefix string) string {
	t.Helper()
	read := make(chan string, 1)
	go func() {
		var b strings.Builder
		lines := bufio.NewReader(r)
		for {
			line, err := lines.ReadString('\n')
			b.WriteString(line)
			if err != nil || strings.HasPrefix(line, prefix) {
				read <- b.String()
				return
			}
		}
	}()
	select {
	case s := <-read:
		return s
	case <-time.After(time.Minute):
		t.Fatalf("no line that starts with %q within a minute", prefix)
		return ""
	}
}

// TestExportWhoseReaderHasGone exports two tables, into a new directory and
// as a refresh of files that hold old rows, as the binary runs, with a
// standard output whose reader has gone, as in kortopi export | true. The
// export moves every file into place, leaves no temporary file, and ends with
// status 1, the error of the write, and the line that names every file, as
// after any failed write to standard output (ADR-0076): it never ends with
// SIGPIPE between two moves (ADR-0078). With standard error on the same pipe,
// as with 2>&1, its lines are lost, and the files and the status stay the
// same. A plan of the directory finds no difference.
func TestExportWhoseReaderHasGone(t *testing.T) {
	skipWithoutSIGPIPE(t)
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			db := srv.Database(t)
			db.Exec(t, `CREATE SCHEMA app;
				CREATE TABLE app.a (code text PRIMARY KEY);
				INSERT INTO app.a VALUES ('new');
				CREATE TABLE app.b (code text PRIMARY KEY);
				INSERT INTO app.b VALUES ('new');`)
			e := connect(t, db)
			for _, tt := range []struct {
				name  string
				files map[string]string
				args  []string
				// sameStderr gives the process the pipe as its standard
				// error too.
				sameStderr bool
			}{
				{name: "new files", args: []string{"--schema", "app"}},
				{
					name:  "a refresh",
					files: map[string]string{"app/a.csv": "code\nold\n", "app/b.csv": "code\nold\n"},
					args:  []string{"--schema", "app", "--overwrite"},
				},
				{name: "new files, with standard error on the pipe", args: []string{"--schema", "app"}, sameStderr: true},
			} {
				// The cases share the database, so they run one after the
				// other, as only a subtest that has a database of its own runs
				// in parallel (ADR-0052): the plan of each case also reads the
				// catalogs before and after its run, through the one
				// connection of the database (e2e.command).
				t.Run(tt.name, func(t *testing.T) {
					dir := filepath.Join(t.TempDir(), "data")
					if tt.files != nil {
						dir = writeFiles(t, tt.files)
					}
					stdout := gonePipe(t)
					var stderr *os.File
					want := "kortopi: write the lines of the export to standard output: broken pipe: the export wrote every file all the same\n" +
						"kortopi: these files were written, and they stay as written: " + filepath.Join(dir, "app", "a.csv") + ", " + filepath.Join(dir, "app", "b.csv") + "\n"
					if tt.sameStderr {
						stderr, want = stdout, ""
					}
					p := e.piped(t, stdout, stderr, append([]string{"export", "--dir", dir}, tt.args...)...)
					if got := p.wait(t); got != "status 1" || p.stderrOf() != want {
						t.Errorf("kortopi export %v ended with %s, stderr\n%s\nwant status 1, stderr\n%s", tt.args, got, p.stderrOf(), want)
					}
					wantFiles := map[string]string{"app/a.csv": "code\nnew\n", "app/b.csv": "code\nnew\n"}
					if got := listFiles(t, dir); !reflect.DeepEqual(got, wantFiles) {
						t.Errorf("files = %v, want %v and no temporary file", got, wantFiles)
					}
					code, out, errOut := e.command(t, "plan", "--dir", dir, "--exit-code")
					checkRun(t, code, out, errOut, exitOK, "No changes. The database matches the declaration.\n")
				})
			}
		})
	}
}

// TestExportWhoseStandardErrorReaderHasGone exports a table without a primary
// key, which gets a note on standard error, as the binary runs, with a
// standard error whose reader has gone, as in kortopi export 2>&1 >out | true.
// The note is lost, as any line that cannot be written to standard error, and
// the export goes on (ADR-0079): with a standard output that can be written,
// it writes its file and its lines, and ends with status 0. With standard
// output on the same pipe, it moves its file into place all the same, and ends
// with status 1 for the failed write to standard output (ADR-0076). The same
// export with a standard error that the test reads shows that the export has
// the note to write.
func TestExportWhoseStandardErrorReaderHasGone(t *testing.T) {
	skipWithoutSIGPIPE(t)
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			db := srv.Database(t)
			db.Exec(t, `CREATE SCHEMA app;
				CREATE TABLE app.a (code text);
				INSERT INTO app.a VALUES ('new');`)
			e := connect(t, db)
			for _, tt := range []struct {
				name string
				// goneStderr gives the process a standard error whose reader
				// has gone; otherwise the test reads it.
				goneStderr bool
				// sameStdout gives the process the pipe of its standard error
				// as its standard output too; otherwise standard output is a
				// file.
				sameStdout bool
				wantStatus string
				wantStderr string
			}{
				{
					name: "standard error that can be read", wantStatus: "status 0",
					wantStderr: "note: table app.a has neither a primary key nor a unique key, so its rows are sorted by all their columns, and a plan of it fails: " +
						"a match key must be a primary key or a unique key of the table, so give the table one in the schema\n",
				},
				{name: "standard error alone", goneStderr: true, wantStatus: "status 0"},
				{name: "with standard output on the pipe", goneStderr: true, sameStdout: true, wantStatus: "status 1"},
			} {
				// The cases share the database, so they run one after the
				// other (ADR-0052).
				t.Run(tt.name, func(t *testing.T) {
					dir := filepath.Join(t.TempDir(), "data")
					var stdout, stderr *os.File
					if tt.goneStderr {
						stderr = gonePipe(t)
					}
					if tt.sameStdout {
						stdout = stderr
					} else {
						var err error
						if stdout, err = os.Create(filepath.Join(t.TempDir(), "stdout")); err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { _ = stdout.Close() })
					}
					p := e.piped(t, stdout, stderr, "export", "--dir", dir, "--table", "app.a")
					if got := p.wait(t); got != tt.wantStatus || p.stderrOf() != tt.wantStderr {
						t.Errorf("kortopi export ended with %s, stderr\n%s\nwant %s, stderr\n%s", got, p.stderrOf(), tt.wantStatus, tt.wantStderr)
					}
					if !tt.sameStdout {
						out, err := os.ReadFile(stdout.Name())
						if err != nil {
							t.Fatal(err)
						}
						if want := "wrote " + filepath.Join(dir, "app", "a.csv") + " (1 row)\nExported 1 table with 1 row.\n"; string(out) != want {
							t.Errorf("stdout =\n%s\nwant\n%s", out, want)
						}
					}
					wantFiles := map[string]string{"app/a.csv": "code\nnew\n"}
					if got := listFiles(t, dir); !reflect.DeepEqual(got, wantFiles) {
						t.Errorf("files = %v, want %v and no temporary file", got, wantFiles)
					}
				})
			}
		})
	}
}

// TestApplyWhoseReaderHasGone runs kortopi apply as the binary runs, with a
// standard output whose reader has gone, as in kortopi apply | true, or goes
// after the first lines, as with head. A reader that has gone before the plan
// fails the write of the plan: the apply changes nothing, and says so, with
// status 1. A reader that goes after the plan, before the commit, fails the
// write of the result: the apply has committed, says that its result could
// not be written, and ends with status 0, the status of an apply that
// committed. It never ends with SIGPIPE, which left the outcome to a plan
// (ADR-0078). With standard error on the same pipe, as with 2>&1, its lines
// are lost, and the status still tells the outcome.
//
// The order does not depend on timing: another session holds the row that
// the apply updates until the test has read the plan and closed the read end
// of the pipe, so the apply commits, and writes its result, only after the
// reader has gone.
func TestApplyWhoseReaderHasGone(t *testing.T) {
	skipWithoutSIGPIPE(t)
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name string
				// afterPlan lets the reader go once it has read the plan;
				// otherwise it has gone before the apply starts.
				afterPlan bool
				// sameStderr gives the process the pipe as its standard
				// error too.
				sameStderr bool
				wantStatus string
				wantStderr string
				wantRows   string
			}{
				{
					name: "before the plan", wantStatus: "status 1",
					wantStderr: writePlanFailed + "kortopi: nothing was changed\n", wantRows: "open=Open paid=Paid",
				},
				{name: "before the plan, with standard error on the pipe", sameStderr: true, wantStatus: "status 1", wantRows: "open=Open paid=Paid"},
				{
					name: "after the plan", afterPlan: true, wantStatus: "status 0",
					wantStderr: "kortopi: the apply committed its changes, but its result could not be written: write /dev/stdout: broken pipe\n",
					wantRows:   "open=Open paid=Paid in full",
				},
				{name: "after the plan, with standard error on the pipe", afterPlan: true, sameStderr: true, wantStatus: "status 0", wantRows: "open=Open paid=Paid in full"},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, statusSchema)
					e := connect(t, db)
					dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})

					var p *pipedProcess
					if !tt.afterPlan {
						stdout := gonePipe(t)
						var stderr *os.File
						if tt.sameStderr {
							stderr = stdout
						}
						p = e.piped(t, stdout, stderr, "apply", "--dir", dir)
					} else {
						holder := lockHolder(t, db, "SELECT 1 FROM m.status WHERE code = 'paid' FOR UPDATE")
						r, w, err := os.Pipe()
						if err != nil {
							t.Fatal(err)
						}
						var stderr *os.File
						if tt.sameStderr {
							stderr = w
						}
						p = e.piped(t, w, stderr, "apply", "--dir", dir)
						// The process holds its own copy of the write end.
						if err := w.Close(); err != nil {
							t.Fatal(err)
						}
						got := readUntil(t, r, "Plan: ")
						if err := r.Close(); err != nil {
							t.Fatal(err)
						}
						if got != planOfStatus {
							t.Errorf("the reader read\n%s\nwant the plan\n%s", got, planOfStatus)
						}
						if err := holder.Rollback(t.Context()); err != nil {
							t.Fatal(err)
						}
					}
					if got := p.wait(t); got != tt.wantStatus || p.stderrOf() != tt.wantStderr {
						t.Errorf("kortopi apply ended with %s, stderr\n%s\nwant %s, stderr\n%s", got, p.stderrOf(), tt.wantStatus, tt.wantStderr)
					}
					if got := db.Query(t, rowsOfStatus); got[0][0] != tt.wantRows {
						t.Errorf("rows after the apply: %v, want %s", got, tt.wantRows)
					}
					waitForNoSession(t, db)
				})
			}
		})
	}
}

// TestApplyWhoseStandardErrorReaderHasGone runs kortopi apply as the binary
// runs, with a standard error whose reader has gone, as in
// kortopi apply 2>&1 >out | true, and a standard output that can be written.
// A trigger warns as the apply updates a row, so the apply writes a note on
// standard error before its commit. The write fails, and kortopi drops its
// error, as for any failed write to standard error: the apply commits, writes
// its result, and ends with status 0. It never ends with SIGPIPE at its first
// line on standard error, which stopped it before its commit (ADR-0078).
func TestApplyWhoseStandardErrorReaderHasGone(t *testing.T) {
	skipWithoutSIGPIPE(t)
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			db := srv.Database(t)
			db.Exec(t, statusSchema+`
				CREATE FUNCTION m.warn() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					RAISE WARNING 'row % updated', NEW.code;
					RETURN NEW;
				END$$;
				CREATE TRIGGER warn BEFORE UPDATE ON m.status FOR EACH ROW EXECUTE FUNCTION m.warn();`)
			e := connect(t, db)
			dir := writeFiles(t, map[string]string{"m/status.csv": interruptFiles["m/status.csv"]})
			stdout, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = stdout.Close() })

			p := e.piped(t, stdout, gonePipe(t), "apply", "--dir", dir)
			if got := p.wait(t); got != "status 0" {
				t.Errorf("kortopi apply ended with %s, want status 0", got)
			}
			out, err := os.ReadFile(stdout.Name())
			if err != nil {
				t.Fatal(err)
			}
			names := lines(
				"The changes can fire these triggers, and the plan does not show what they do:",
				"  m.status: warn (UPDATE)",
			)
			if want := planOfStatus + names + "\nApplied: 0 inserted, 1 updated, 0 deleted.\n"; string(out) != want {
				t.Errorf("stdout =\n%s\nwant\n%s", out, want)
			}
			if got, want := db.Query(t, rowsOfStatus)[0][0], "open=Open paid=Paid in full"; got != want {
				t.Errorf("rows after the apply: %v, want %s", got, want)
			}
			waitForNoSession(t, db)
		})
	}
}
