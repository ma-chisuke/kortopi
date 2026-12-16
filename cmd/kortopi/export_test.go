package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/dialect"
	"github.com/ma-chisuke/kortopi/internal/export"
)

func TestParseExport(t *testing.T) {
	t.Parallel()

	rooms := declaration.TableName{Schema: "facility", Name: "rooms"}
	plansTable := declaration.TableName{Schema: "billing", Name: "plans"}
	tests := []struct {
		name    string
		args    []string
		want    exportOptions
		wantErr string
	}{
		{name: "defaults", args: nil, want: exportOptions{common: common{dir: "."}, format: declaration.CSV}},
		{
			name: "every flag",
			args: []string{
				"--dir", "data", "--schema", "geo", "--table", "facility.rooms", "--table=billing.plans", "--format", "sql", "--overwrite",
				"--host", "db.example.test", "--port", "5433", "--user", "reader", "--dbname", "shop",
			},
			want: exportOptions{
				common: common{
					dir: "data", schemas: []string{"geo"},
					conn: connection{host: "db.example.test", port: "5433", user: "reader", dbname: "shop"},
				},
				tables: []declaration.TableName{rooms, plansTable}, format: declaration.SQL, formatGiven: true, overwrite: true,
			},
		},
		{name: "format csv", args: []string{"--format=sql", "--format=csv"}, want: exportOptions{common: common{dir: "."}, format: declaration.CSV, formatGiven: true}},
		{name: "table without a schema", args: []string{"--table", "rooms"}, wantErr: "invalid value for flag --table: write the table as <schema>.<table>, with one dot"},
		{name: "table with an empty schema", args: []string{"--table", ".rooms"}, wantErr: "invalid value for flag --table: write the table as <schema>.<table>, with one dot"},
		{name: "table with an empty name", args: []string{"--table", "facility."}, wantErr: "invalid value for flag --table: write the table as <schema>.<table>, with one dot"},
		{name: "table with two dots", args: []string{"--table", "a.b.c"}, wantErr: "invalid value for flag --table: write the table as <schema>.<table>, with one dot"},
		{name: "format of a plan", args: []string{"--format", "text"}, wantErr: "invalid value for flag --format: give csv or sql"},
		{name: "flag of plan", args: []string{"--exit-code"}, wantErr: "flag provided but not defined: --exit-code"},
		{name: "flag of apply", args: []string{"--allow-delete"}, wantErr: "flag provided but not defined: --allow-delete"},
		{name: "overwrite with a bad value", args: []string{"--overwrite=always"},
			wantErr: "invalid value for flag --overwrite: give the flag alone, or --overwrite=true or --overwrite=false"},
		{name: "positional argument", args: []string{"facility.rooms"}, wantErr: `export takes no arguments, but got "facility.rooms": give the data directory with --dir`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseExport(tt.args)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Errorf("parseExport(%q) error = %v, want %q", tt.args, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseExport(%q) error = %v", tt.args, err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseExport(%q) = %+v, want %+v", tt.args, got, tt.want)
			}
		})
	}
}

func TestRunExport(t *testing.T) {
	t.Parallel()

	rooms := declaration.TableName{Schema: "facility", Name: "rooms"}
	types := declaration.TableName{Schema: "facility", Name: "types"}
	exportable := []declaration.TableName{rooms, types}
	tests := []struct {
		name       string
		files      map[string]string
		args       []string
		session    *fakeSession
		connectErr error
		wantCode   int
		wantStdout string
		// wantStderr is the whole error output.
		wantStderr  string
		wantFiles   map[string]string
		wantConnect bool
	}{
		{
			name:       "nothing named",
			wantCode:   exitError,
			wantStderr: "kortopi: name the tables to export with --table <schema>.<table>, or every table of a schema with --schema <name>: an export never writes every table of a database\n",
		},
		{
			name:      "nothing named, in a directory that declares tables",
			files:     map[string]string{"facility/rooms.csv": "id,name\n"},
			wantFiles: map[string]string{"facility/rooms.csv": "id,name\n"},
			wantCode:  exitError,
			wantStderr: "kortopi: name the tables to export with --table <schema>.<table>, or every table of a schema with --schema <name>: " +
				"an export never writes every table of a database: to refresh the tables that the data directory DIR declares, add --overwrite, " +
				"and name them, as in --table facility.rooms, or name their schemas, as in --schema facility\n",
		},
		{
			name:        "a schema, in CSV",
			args:        []string{"--schema", "facility"},
			session:     &fakeSession{exportable: exportable},
			wantCode:    exitOK,
			wantStdout:  "wrote DIR/facility/rooms.csv (2 rows)\nwrote DIR/facility/types.csv (2 rows)\nExported 2 tables with 4 rows.\n",
			wantFiles:   map[string]string{"facility/rooms.csv": "rows of facility.rooms: id,name\n", "facility/types.csv": "rows of facility.types: id,name\n"},
			wantConnect: true,
		},
		{
			name:        "a table, in SQL",
			args:        []string{"--table", "facility.rooms", "--format", "sql"},
			session:     &fakeSession{exportable: exportable},
			wantCode:    exitOK,
			wantStdout:  "wrote DIR/facility/rooms.sql (2 rows)\nExported 1 table with 2 rows.\n",
			wantFiles:   map[string]string{"facility/rooms.sql": "rows of facility.rooms: id,name\n"},
			wantConnect: true,
		},
		{
			name:        "a declared table without --overwrite",
			files:       map[string]string{"facility/rooms.csv": "name,id\n"},
			args:        []string{"--table", "facility.rooms"},
			session:     &fakeSession{exportable: exportable},
			wantCode:    exitError,
			wantStderr:  "kortopi: DIR/facility/rooms.csv: table facility.rooms is declared in this file already: export with --overwrite to replace the file, or leave the table out\n",
			wantFiles:   map[string]string{"facility/rooms.csv": "name,id\n"},
			wantConnect: true,
		},
		{
			name:        "a declared table with --overwrite, in the columns of its file",
			files:       map[string]string{"facility/rooms.csv": "name,id\n"},
			args:        []string{"--table", "facility.rooms", "--overwrite", "--format", "sql"},
			session:     &fakeSession{exportable: exportable},
			wantCode:    exitOK,
			wantStdout:  "wrote DIR/facility/rooms.csv (2 rows)\nExported 1 table with 2 rows.\n",
			wantFiles:   map[string]string{"facility/rooms.csv": "rows of facility.rooms: name,id\n"},
			wantStderr:  "note: table facility.rooms is declared in DIR/facility/rooms.csv, so the export keeps the format of that file, CSV: --format applies to new files only\n",
			wantConnect: true,
		},
		{
			name:        "a table that does not exist",
			args:        []string{"--table", "facility.room"},
			session:     &fakeSession{missing: map[declaration.TableName]bool{{Schema: "facility", Name: "room"}: true}},
			wantCode:    exitError,
			wantStderr:  "kortopi: table facility.room does not exist: correct the name, or apply the schema first\n",
			wantConnect: true,
		},
		{
			name:        "the connection fails",
			args:        []string{"--schema", "facility"},
			connectErr:  errors.New("connect to the database: connection refused"),
			wantCode:    exitError,
			wantStderr:  "kortopi: connect to the database: connection refused\n",
			wantConnect: true,
		},
		{
			name:        "a write fails",
			args:        []string{"--schema", "facility"},
			session:     &fakeSession{exportable: exportable, fail: map[string]error{"Write facility.types": errors.New("connection reset")}},
			wantCode:    exitError,
			wantStderr:  "kortopi: export table facility.types into DIR/facility/types.csv: connection reset\nkortopi: no file was written\n",
			wantConnect: true,
		},
		{
			name:        "closing fails",
			args:        []string{"--table", "facility.rooms"},
			session:     &fakeSession{exportable: exportable, closeErr: errors.New("connection reset")},
			wantCode:    exitError,
			wantStdout:  "wrote DIR/facility/rooms.csv (2 rows)\nExported 1 table with 2 rows.\n",
			wantStderr:  "kortopi: connection reset\n",
			wantFiles:   map[string]string{"facility/rooms.csv": "rows of facility.rooms: id,name\n"},
			wantConnect: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := filepath.Join(t.TempDir(), "data")
			if tt.files != nil {
				dir = writeFiles(t, tt.files)
			}
			fd := &fakeDialect{session: tt.session, err: tt.connectErr}
			var stdout, stderr strings.Builder
			args := append([]string{"export", "--dir", dir}, tt.args...)
			code := run(t.Context(), args, env{stdout: &stdout, stderr: &stderr, dialects: fd.registry(t)})

			replace := func(s string) string {
				return strings.ReplaceAll(strings.ReplaceAll(s, "DIR/", dir+string(filepath.Separator)), "DIR", dir)
			}
			if code != tt.wantCode {
				t.Errorf("kortopi export exit status = %d, want %d (stderr %q)", code, tt.wantCode, stderr.String())
			}
			if want := filepath.FromSlash(replace(tt.wantStdout)); stdout.String() != want {
				t.Errorf("kortopi export stdout =\n%s\nwant\n%s", stdout.String(), want)
			}
			if want := replace(tt.wantStderr); stderr.String() != want {
				t.Errorf("kortopi export stderr =\n%s\nwant\n%s", stderr.String(), want)
			}
			if got := listFiles(t, dir); !reflect.DeepEqual(got, tt.wantFiles) && len(got)+len(tt.wantFiles) > 0 {
				t.Errorf("files = %v, want %v", got, tt.wantFiles)
			}
			if got := fd.calls > 0; got != tt.wantConnect {
				t.Errorf("kortopi export connected = %v, want %v", got, tt.wantConnect)
			}
			if fd.calls > 0 && (!fd.opts.Export || fd.opts.Apply || fd.opts.Dir != dir || gated(fd.opts.Notes) != &stderr) {
				t.Errorf("kortopi export connected to %+v, want a session for an export in %s that gives the warnings of the server on stderr", fd.opts, dir)
			}
			if tt.session != nil && fd.calls > 0 && !tt.session.closed && tt.session.closeErr == nil {
				t.Error("kortopi export left the session open")
			}
		})
	}
}

// After an interrupt, the error still says whether files were written.
func TestRunExportInterrupted(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "data")
	ctx, cancel := context.WithCancel(t.Context())
	s := &fakeSession{
		exportable: []declaration.TableName{{Schema: "facility", Name: "rooms"}, {Schema: "facility", Name: "types"}},
		fail:       map[string]error{"Write facility.types": context.Canceled},
		after: func(call string) {
			if call == "Write facility.types" {
				cancel()
			}
		},
	}
	fd := &fakeDialect{session: s}
	var stdout, stderr strings.Builder
	code := run(ctx, []string{"export", "--dir", dir, "--schema", "facility"}, env{stdout: &stdout, stderr: &stderr, dialects: fd.registry(t)})

	want := "kortopi: interrupted: the export was stopped\n" +
		"kortopi: export table facility.types into " + filepath.Join(dir, "facility", "types.csv") + ": context canceled\n" +
		"kortopi: no file was written\n"
	if code != exitError || stderr.String() != want {
		t.Errorf("kortopi export = %d, stderr\n%s\nwant %d, stderr\n%s", code, stderr.String(), exitError, want)
	}
	if !s.closed {
		t.Error("kortopi export did not close the session")
	}
}

// fullOutput is standard output on a device that is full: every write fails,
// with the error that a write of the system gives.
type fullOutput struct{}

func (fullOutput) Write([]byte) (int, error) {
	return 0, &fs.PathError{Op: "write", Path: "/dev/stdout", Err: errors.New("no space left on device")}
}

// An export whose standard output cannot be written moves every file into
// place all the same, and its error says so and names every file, last
// (ADR-0076).
func TestRunExportWhoseOutputFails(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "data")
	s := &fakeSession{exportable: []declaration.TableName{{Schema: "facility", Name: "rooms"}, {Schema: "facility", Name: "types"}}}
	fd := &fakeDialect{session: s}
	var stderr strings.Builder
	code := run(t.Context(), []string{"export", "--dir", dir, "--schema", "facility"}, env{stdout: fullOutput{}, stderr: &stderr, dialects: fd.registry(t)})

	want := "kortopi: write the lines of the export to standard output: no space left on device: the export wrote every file all the same\n" +
		"kortopi: these files were written, and they stay as written: " + filepath.Join(dir, "facility", "rooms.csv") + ", " + filepath.Join(dir, "facility", "types.csv") + "\n"
	if code != exitError || stderr.String() != want {
		t.Errorf("kortopi export = %d, stderr\n%s\nwant %d, stderr\n%s", code, stderr.String(), exitError, want)
	}
	wantFiles := map[string]string{"facility/rooms.csv": "rows of facility.rooms: id,name\n", "facility/types.csv": "rows of facility.types: id,name\n"}
	if got := listFiles(t, dir); !reflect.DeepEqual(got, wantFiles) {
		t.Errorf("files = %v, want %v and no temporary file", got, wantFiles)
	}
	if !s.closed {
		t.Error("kortopi export left the session open")
	}
}

// lostStderr is standard error on a device that is full: every write fails,
// and it counts them.
type lostStderr struct {
	writes int
}

func (w *lostStderr) Write(p []byte) (int, error) {
	w.writes++
	return fullOutput{}.Write(p)
}

// An export whose note cannot be written on standard error loses the note,
// and goes on: it writes its file and its lines on standard output, and ends
// with status 0, as when the note is written (ADR-0079).
func TestRunExportWhoseNotesFail(t *testing.T) {
	t.Parallel()

	dir := writeFiles(t, map[string]string{"facility/rooms.csv": "name,id\n"})
	s := &fakeSession{exportable: []declaration.TableName{{Schema: "facility", Name: "rooms"}}}
	fd := &fakeDialect{session: s}
	stderr := &lostStderr{}
	var stdout strings.Builder
	// --format sql for a table of a CSV file gives a note that the file keeps
	// its format.
	code := run(t.Context(), []string{"export", "--dir", dir, "--table", "facility.rooms", "--overwrite", "--format", "sql"},
		env{stdout: &stdout, stderr: stderr, dialects: fd.registry(t)})

	want := "wrote " + filepath.Join(dir, "facility", "rooms.csv") + " (2 rows)\nExported 1 table with 2 rows.\n"
	if code != exitOK || stdout.String() != want {
		t.Errorf("kortopi export = %d, stdout\n%s\nwant %d, stdout\n%s", code, stdout.String(), exitOK, want)
	}
	if stderr.writes != 1 {
		t.Errorf("kortopi export wrote %d times to stderr, want 1: the note", stderr.writes)
	}
	wantFiles := map[string]string{"facility/rooms.csv": "rows of facility.rooms: name,id\n"}
	if got := listFiles(t, dir); !reflect.DeepEqual(got, wantFiles) {
		t.Errorf("files = %v, want %v and no temporary file", got, wantFiles)
	}
	if !s.closed {
		t.Error("kortopi export left the session open")
	}
}

// afterReads is a standard output whose first write can come with an
// interrupt, as one that arrives after the last read of an export, and
// whose writes fail, as on a device that is full, or succeed.
type afterReads struct {
	interrupt context.CancelFunc
	fail      bool
	written   strings.Builder
}

func (w *afterReads) Write(p []byte) (int, error) {
	if w.interrupt != nil {
		w.interrupt()
	}
	if w.fail {
		return fullOutput{}.Write(p)
	}
	return w.written.Write(p)
}

// After a failed write to standard output, the lines that the command adds
// keep their places: the line of a session that may still run on the server
// comes between the error of the write and the last line, and the error of a
// rollback that failed is left out. An interrupt after the last read stops
// nothing, so a failed write to standard output, a failed move, and a close
// that fails after every file moved get no line of the interrupt (ADR-0076).
func TestRunExportAfterTheReads(t *testing.T) {
	t.Parallel()

	own := "the connection closed before PostgreSQL said that the session of the run ended: find it in pg_stat_activity"
	// unconfirmed is the line of a close after an interrupt that the server
	// did not confirm.
	unconfirmed := "the server did not confirm within 5s that the session of the export ended: find it in pg_stat_activity"
	rollback := "roll back the transaction of the export: FATAL: terminating connection due to idle-in-transaction timeout (SQLSTATE 25P03)"
	writeErr := "kortopi: write the lines of the export to standard output: no space left on device: the export wrote every file all the same\n"
	wroteAll := "kortopi: these files were written, and they stay as written: DIR/facility/rooms.csv, DIR/facility/types.csv\n"
	exported := "wrote DIR/facility/rooms.csv (2 rows)\nwrote DIR/facility/types.csv (2 rows)\nExported 2 tables with 4 rows.\n"
	tests := []struct {
		name     string
		closeErr error
		// interrupt cancels the run at the first write to standard output,
		// and fail makes every write to standard output fail.
		interrupt, fail bool
		// appears makes a file appear in the place of facility/types.csv, so
		// that its move fails.
		appears    bool
		wantStdout string
		wantStderr string
		wantFiles  map[string]string
	}{
		{
			name:       "a failed write and a session that may still run",
			closeErr:   errors.Join(errors.New("roll back: conn closed"), &dialect.NotEndedError{Message: own}),
			fail:       true,
			wantStderr: writeErr + "kortopi: " + own + "\n" + wroteAll,
		},
		{
			name:       "a failed write and a failed rollback",
			closeErr:   errors.New(rollback),
			fail:       true,
			wantStderr: writeErr + wroteAll,
		},
		{
			name:       "an interrupt and a failed rollback after every file moved",
			closeErr:   errors.New(rollback),
			interrupt:  true,
			wantStdout: exported,
			wantStderr: "kortopi: " + rollback + "\n",
		},
		{
			name:       "an interrupt and a session that may still run after every file moved",
			closeErr:   &dialect.NotEndedError{Message: unconfirmed},
			interrupt:  true,
			wantStdout: exported,
			wantStderr: "kortopi: " + unconfirmed + "\n",
		},
		{
			name:       "an interrupt and a failed write",
			interrupt:  true,
			fail:       true,
			wantStderr: writeErr + wroteAll,
		},
		{
			name:       "an interrupt and a failed move",
			interrupt:  true,
			appears:    true,
			wantStdout: "wrote DIR/facility/rooms.csv (2 rows)\n",
			wantStderr: "kortopi: DIR/facility/types.csv: a file appeared there while the export ran, and an export replaces only the file that declares a table: move the file, and export again\n" +
				"kortopi: these files were written before the error, and they stay as written: DIR/facility/rooms.csv\n",
			wantFiles: map[string]string{"facility/rooms.csv": "rows of facility.rooms: id,name\n", "facility/types.csv": "someone else's\n"},
		},
		{
			name:       "an interrupt, a failed write, and a session that may still run",
			closeErr:   &dialect.NotEndedError{Message: unconfirmed},
			interrupt:  true,
			fail:       true,
			wantStderr: writeErr + "kortopi: " + unconfirmed + "\n" + wroteAll,
		},
		{
			name:       "an interrupt, a failed move, and a session that may still run",
			closeErr:   &dialect.NotEndedError{Message: unconfirmed},
			interrupt:  true,
			appears:    true,
			wantStdout: "wrote DIR/facility/rooms.csv (2 rows)\n",
			wantStderr: "kortopi: DIR/facility/types.csv: a file appeared there while the export ran, and an export replaces only the file that declares a table: move the file, and export again\n" +
				"kortopi: " + unconfirmed + "\n" +
				"kortopi: these files were written before the error, and they stay as written: DIR/facility/rooms.csv\n",
			wantFiles: map[string]string{"facility/rooms.csv": "rows of facility.rooms: id,name\n", "facility/types.csv": "someone else's\n"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := filepath.Join(t.TempDir(), "data")
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			s := &fakeSession{exportable: []declaration.TableName{{Schema: "facility", Name: "rooms"}, {Schema: "facility", Name: "types"}}, closeErr: tt.closeErr}
			if tt.appears {
				s.after = func(call string) {
					if call == "Write facility.types" {
						if err := os.WriteFile(filepath.Join(dir, "facility", "types.csv"), []byte("someone else's\n"), 0o600); err != nil {
							t.Error(err)
						}
					}
				}
			}
			out := &afterReads{fail: tt.fail}
			if tt.interrupt {
				out.interrupt = cancel
			}
			fd := &fakeDialect{session: s}
			var stderr strings.Builder
			code := run(ctx, []string{"export", "--dir", dir, "--schema", "facility"}, env{stdout: out, stderr: &stderr, dialects: fd.registry(t)})

			replace := func(s string) string {
				return strings.ReplaceAll(s, "DIR/", dir+string(filepath.Separator))
			}
			if want := replace(tt.wantStderr); code != exitError || stderr.String() != want {
				t.Errorf("kortopi export = %d, stderr\n%s\nwant %d, stderr\n%s", code, stderr.String(), exitError, want)
			}
			if want := replace(tt.wantStdout); out.written.String() != want {
				t.Errorf("kortopi export stdout =\n%s\nwant\n%s", out.written.String(), want)
			}
			if tt.interrupt && ctx.Err() == nil {
				t.Error("the test did not interrupt the export")
			}
			wantFiles := tt.wantFiles
			if wantFiles == nil {
				wantFiles = map[string]string{"facility/rooms.csv": "rows of facility.rooms: id,name\n", "facility/types.csv": "rows of facility.types: id,name\n"}
			}
			if got := listFiles(t, dir); !reflect.DeepEqual(got, wantFiles) {
				t.Errorf("files = %v, want %v and no temporary file", got, wantFiles)
			}
		})
	}
}

// After an interrupt before the moves, the error leaves out a statement that
// the session did not send, which it marks (dialect.NotSentAfterInterruptError),
// keeps the cause that a statement or a mistake gave, and the line of a
// session not ended, and ends with the outcome: the line that says that no
// file was written, also for an interrupt before the writes (ADR-0077). Open
// stands for the connection and the opening of the session.
func TestRunExportInterruptedBeforeTheMoves(t *testing.T) {
	t.Parallel()

	const refused = ": timeout: context already done: context canceled"
	unsent := func(step string) error {
		return &dialect.NotSentAfterInterruptError{Err: errors.New(step + refused)}
	}
	notEnded := &dialect.NotEndedError{Message: "the server did not confirm within 5s that the session of the export ended: find it in pg_stat_activity"}
	cancelled := "ERROR: canceling statement due to user request (SQLSTATE 57014)"
	dial := "cannot connect to database \"app\" as user \"kortopi\":\n  127.0.0.1:5432 (127.0.0.1): dial error: dial tcp 127.0.0.1:5432: operation was canceled"
	types := declaration.TableName{Schema: "facility", Name: "types"}
	tests := []struct {
		name string
		// call is the call of the session after which the interrupt comes,
		// and cause its error, or Open and the error of the opening.
		call     string
		cause    error
		closeErr error
		missing  map[declaration.TableName]bool
		// want is what comes between the line of the interrupt and the
		// outcome, with PATH for the file of facility.types.
		want string
	}{
		{name: "during the connection", call: "Open", cause: errors.New(dial), want: "kortopi: " + strings.ReplaceAll(dial, "\n", "\nkortopi: ") + "\n"},
		{name: "before a statement of the opening", call: "Open", cause: unsent("set the settings of the session")},
		{
			name: "before a statement of the opening, with a session not ended", call: "Open",
			cause: errors.Join(unsent("set the settings of the session"), notEnded), want: "kortopi: " + notEnded.Message + "\n",
		},
		{name: "before the read of the tables", call: "Tables facility", cause: unsent("read the tables of the schemas")},
		{
			name: "before the read of the tables, with a session not ended", call: "Tables facility",
			cause: unsent("read the tables of the schemas"), closeErr: notEnded, want: "kortopi: " + notEnded.Message + "\n",
		},
		{
			name: "during the read of the tables", call: "Tables facility", cause: errors.New("read the tables of the schemas: " + cancelled),
			want: "kortopi: read the tables of the schemas: " + cancelled + "\n",
		},
		{
			name: "with a mistake of a table", call: "Tables facility", missing: map[declaration.TableName]bool{types: true},
			want: "kortopi: table facility.types does not exist: correct the name, or apply the schema first\n",
		},
		{name: "before a savepoint", call: "Write facility.types", cause: unsent("start a savepoint")},
		{
			name: "before the release of a savepoint", call: "Write facility.types", cause: unsent("release the savepoint"), closeErr: notEnded,
			want: "kortopi: " + notEnded.Message + "\n",
		},
		{name: "before the check after a read", call: "Write facility.types", cause: unsent("check that the tables that the export read are those of its snapshot")},
		{
			name: "during a read", call: "Write facility.types", cause: errors.New("read the rows of table facility.types: " + cancelled),
			want: "kortopi: export table facility.types into PATH: read the rows of table facility.types: " + cancelled + "\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "data")
			ctx, cancel := context.WithCancel(t.Context())
			s := &fakeSession{
				exportable: []declaration.TableName{{Schema: "facility", Name: "rooms"}, types},
				fail:       map[string]error{tt.call: tt.cause},
				closeErr:   tt.closeErr,
				missing:    tt.missing,
				after: func(call string) {
					if call == tt.call {
						cancel()
					}
				},
			}
			fd := &fakeDialect{session: s}
			if tt.call == "Open" {
				fd.err = tt.cause
				fd.opened = func(context.Context) { cancel() }
			}
			var stdout, stderr strings.Builder
			code := run(ctx, []string{"export", "--dir", dir, "--schema", "facility"}, env{stdout: &stdout, stderr: &stderr, dialects: fd.registry(t)})
			want := "kortopi: interrupted: the export was stopped\n" +
				strings.ReplaceAll(tt.want, "PATH", filepath.Join(dir, "facility", "types.csv")) +
				"kortopi: no file was written\n"
			if code != exitError || stderr.String() != want {
				t.Errorf("kortopi export = %d, stderr\n%s\nwant %d, stderr\n%s", code, stderr.String(), exitError, want)
			}
			if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the data directory: %v, want none", err)
			}
		})
	}
}

// withoutUnsent leaves out the error of a step that the session marked as a
// statement not sent, alone or in the cause of a failure of the export, and
// nothing else: not the line of a session not ended, not what a larger error
// joins to a failure, and not a mark that a step joins to another error. It
// takes apart the join at the top of the cause, which joins the line of a
// session not ended to it, and leaves out each part that is marked, whatever
// the other parts are.
func TestWithoutUnsent(t *testing.T) {
	t.Parallel()

	marked := func() error {
		return &dialect.NotSentAfterInterruptError{Err: errors.New("start a savepoint: timeout: context already done: context canceled")}
	}
	notEnded := &dialect.NotEndedError{Message: "the server did not confirm within 5s that the session of the export ended"}
	noFile := errors.New("no file was written")
	other := errors.New("read the rows of table s.t: ERROR: canceling statement due to user request (SQLSTATE 57014)")
	for _, tt := range []struct {
		name string
		err  error
		// want is the text that is left, and empty when nothing is.
		want string
	}{
		{"a marked error alone", marked(), ""},
		{"a marked error and a session not ended", errors.Join(marked(), notEnded), notEnded.Message},
		{"a marked error and another error", errors.Join(marked(), other), other.Error()},
		{"an error of a statement that ran", other, other.Error()},
		{"a failure whose cause is marked", &export.FailedError{Err: marked(), Outcome: noFile}, noFile.Error()},
		{
			"a failure whose cause is marked, and a session not ended", &export.FailedError{Err: errors.Join(marked(), notEnded), Outcome: noFile},
			notEnded.Message + "\n" + noFile.Error(),
		},
		{
			"a failure whose cause joins a marked error to another error", &export.FailedError{Err: errors.Join(marked(), other), Outcome: noFile},
			other.Error() + "\n" + noFile.Error(),
		},
		{"a failure in a larger error", errors.Join(&export.FailedError{Err: marked(), Outcome: noFile}, other), noFile.Error() + "\n" + other.Error()},
		{"a mark that a step joins to another error", fmt.Errorf("step: %w", errors.Join(marked(), other)), "step: " + marked().Error() + "\n" + other.Error()},
	} {
		got := withoutUnsent(tt.err)
		if got == nil && tt.want != "" || got != nil && got.Error() != tt.want {
			t.Errorf("%s: withoutUnsent =\n%v\nwant\n%s", tt.name, got, tt.want)
		}
	}
}

// listFiles lists every file under dir, by paths with forward slashes, with
// its content.
func listFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	fsys := os.DirFS(dir)
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		content, err := fs.ReadFile(fsys, p)
		files[p] = string(content)
		return err
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return files
}

// The plan as SQL goes to standard output whole, with the same exit
// statuses as the plan as text.
func TestRunPlanSQL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		args       []string
		session    *fakeSession
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{
			name:       "no changes",
			args:       []string{"--format", "sql", "--exit-code"},
			session:    &fakeSession{},
			wantCode:   exitOK,
			wantStdout: "-- No changes: the database matches the declaration, so there is nothing to do.\n",
		},
		{
			name:     "changes",
			args:     []string{"--format", "sql"},
			session:  &fakeSession{diffs: newPlan},
			wantCode: exitOK,
			wantStdout: "-- Written by kortopi from the data directory DIR, against the database shop.\n" +
				"-- It is the difference at the moment of the plan: 1 to insert, 0 to update, 0 to delete in 2 tables.\n" +
				"-- Run the statements in one transaction.\n" +
				"\n" +
				"-- These settings make the values below mean what they meant to the plan. SET LOCAL keeps them until the end of the transaction.\n" +
				"SETTINGS;\n" +
				"\n" +
				"-- app.plans: 1 to insert\n" +
				"STATEMENTS 3 app.plans;\n",
		},
		{
			name:     "changes with exit code",
			args:     []string{"--format", "sql", "--exit-code"},
			session:  &fakeSession{diffs: newPlan},
			wantCode: exitChanges,
			wantStdout: "-- Written by kortopi from the data directory DIR, against the database shop.\n" +
				"-- It is the difference at the moment of the plan: 1 to insert, 0 to update, 0 to delete in 2 tables.\n" +
				"-- Run the statements in one transaction.\n" +
				"\n" +
				"-- These settings make the values below mean what they meant to the plan. SET LOCAL keeps them until the end of the transaction.\n" +
				"SETTINGS;\n" +
				"\n" +
				"-- app.plans: 1 to insert\n" +
				"STATEMENTS 3 app.plans;\n",
		},
		{
			// The header names the triggers and the event triggers as
			// comments, with the session_replication_role for which the names
			// hold (ADR-0081).
			name:     "changes with triggers",
			args:     []string{"--format", "sql"},
			session:  &fakeSession{diffs: newPlan, triggers: plansTriggers},
			wantCode: exitOK,
			wantStdout: "-- Written by kortopi from the data directory DIR, against the database shop.\n" +
				"-- It is the difference at the moment of the plan: 1 to insert, 0 to update, 0 to delete in 2 tables.\n" +
				"-- The changes can fire these triggers, and the plan does not show what they do:\n" +
				"--   app.plans: plans_audit (INSERT)\n" +
				"-- The run can fire these event triggers, and the plan does not show what they do: record_ddl (ddl_command_end).\n" +
				"-- The names are those of a session whose session_replication_role is origin.\n" +
				"-- Run the statements in one transaction.\n" +
				"\n" +
				"-- These settings make the values below mean what they meant to the plan. SET LOCAL keeps them until the end of the transaction.\n" +
				"SETTINGS;\n" +
				"\n" +
				"-- app.plans: 1 to insert\n" +
				"STATEMENTS 3 app.plans;\n",
		},
		{
			name:       "the foreign keys fail",
			args:       []string{"--format", "sql"},
			session:    &fakeSession{diffs: newPlan, fail: map[string]error{"ForeignKeys": errors.New("permission denied")}},
			wantCode:   exitError,
			wantStderr: "kortopi: write the plan as SQL: permission denied\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := writeFiles(t, twoTables)
			fd := &fakeDialect{session: tt.session}
			code, stdout, stderr := runTest(t, append([]string{"plan", "--dir", dir}, tt.args...), fd.registry(t))
			if want := strings.ReplaceAll(tt.wantStdout, "DIR", dir); code != tt.wantCode || stdout != want || stderr != tt.wantStderr {
				t.Errorf("kortopi plan = %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nstderr\n%s", code, stdout, stderr, tt.wantCode, want, tt.wantStderr)
			}
			if fd.opts.Export || fd.opts.Apply {
				t.Errorf("kortopi plan connected to %+v, want a session for a plan", fd.opts)
			}
			if !tt.session.closed {
				t.Error("kortopi plan left the session open")
			}
		})
	}
}
