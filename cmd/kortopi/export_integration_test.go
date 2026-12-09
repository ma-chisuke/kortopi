//go:build integration

package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/postgres/pgtest"
)

// command runs kortopi with args and the flags of the connection, and fails
// the test when the run left an object in the catalogs (ADR-0010).
func (e *e2e) command(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	before := e.db.Objects(t)
	args = append(args, e.conn...)
	code, stdout, stderr = runTest(t, args, e.dialects(t))
	if got := e.db.Objects(t); !slices.Equal(got, before) {
		t.Errorf("kortopi %s left the catalogs changed:\n%s", strings.Join(args, " "), pgtest.Difference(before, got))
	}
	return code, stdout, stderr
}

// readFile returns the content of a file that the test wrote, or fails.
func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := fs.ReadFile(os.DirFS(dir), name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestExportCommand exports the tables of a database into an empty
// directory, in each format, and a plan of that directory finds no
// difference. A refresh needs --overwrite, keeps the declared columns, and
// follows a change of the rows.
func TestExportCommand(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			db := srv.Database(t)
			db.Exec(t, e2eSchema)
			e := connect(t, db)

			for _, format := range []string{"csv", "sql"} {
				dir := filepath.Join(t.TempDir(), "data")
				code, stdout, stderr := e.command(t, "export", "--dir", dir, "--schema", "catalog", "--table", "facility.room_types",
					"--table", "facility.rooms", "--format", format)
				checkRun(t, code, stdout, stderr, exitOK, lines(
					"wrote "+filepath.Join(dir, "catalog", "plans."+format)+" (3 rows)",
					"wrote "+filepath.Join(dir, "facility", "room_types."+format)+" (2 rows)",
					"wrote "+filepath.Join(dir, "facility", "rooms."+format)+" (2 rows)",
					"Exported 3 tables with 7 rows.",
				))
				code, stdout, stderr = e.command(t, "plan", "--dir", dir, "--exit-code")
				checkRun(t, code, stdout, stderr, exitOK, "No changes. The database matches the declaration.\n")
			}

			dir := filepath.Join(t.TempDir(), "data")
			code, stdout, stderr := e.command(t, "export", "--dir", dir, "--schema", "facility")
			checkRun(t, code, stdout, stderr, exitOK, lines(
				"wrote "+filepath.Join(dir, "facility", "room_types.csv")+" (2 rows)",
				"wrote "+filepath.Join(dir, "facility", "rooms.csv")+" (2 rows)",
				"Exported 2 tables with 4 rows.",
			))
			if got, want := readFile(t, dir, "facility/rooms.csv"), "id,room_type,note\n101,single,\n102,twin,corner\n"; got != want {
				t.Errorf("rooms.csv =\n%s\nwant\n%s", got, want)
			}

			// A refresh: the declared columns stay, and the rows follow the
			// database.
			if err := os.WriteFile(filepath.Join(dir, "facility", "room_types.csv"), []byte("code,capacity\nsingle,1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			db.Exec(t, "UPDATE facility.room_types SET capacity = 3 WHERE code = 'twin'")
			code, stdout, stderr = e.command(t, "export", "--dir", dir, "--table", "facility.room_types")
			checkRun(t, code, stdout, stderr, exitError, "",
				"kortopi: "+filepath.Join(dir, "facility", "room_types.csv")+": table facility.room_types is declared in this file already: export with --overwrite")
			code, stdout, stderr = e.command(t, "export", "--dir", dir, "--table", "facility.room_types", "--overwrite")
			checkRun(t, code, stdout, stderr, exitOK, lines(
				"wrote "+filepath.Join(dir, "facility", "room_types.csv")+" (2 rows)",
				"Exported 1 table with 2 rows.",
			))
			if got, want := readFile(t, dir, "facility/room_types.csv"), "code,capacity\nsingle,1\ntwin,3\n"; got != want {
				t.Errorf("room_types.csv after the refresh =\n%s\nwant\n%s", got, want)
			}
			code, stdout, stderr = e.command(t, "plan", "--dir", dir, "--exit-code")
			checkRun(t, code, stdout, stderr, exitOK, "No changes. The database matches the declaration.\n")

			// Columns dropped from the header alone: the rows keep their
			// fields, so a plan stops on them, and a refresh writes the rows
			// in the columns of the header.
			if err := os.WriteFile(filepath.Join(dir, "facility", "rooms.csv"), []byte("id,room_type\n101,single,\n102,twin,corner\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			code, stdout, stderr = e.command(t, "plan", "--dir", dir)
			checkRun(t, code, stdout, stderr, exitError, "", "kortopi: "+filepath.Join(dir, "facility", "rooms.csv")+
				":2: extra data after last expected column (hint: the row has more fields than the header, which names 2 columns")
			code, stdout, stderr = e.command(t, "export", "--dir", dir, "--table", "facility.rooms", "--overwrite")
			checkRun(t, code, stdout, stderr, exitOK, lines(
				"wrote "+filepath.Join(dir, "facility", "rooms.csv")+" (2 rows)",
				"Exported 1 table with 2 rows.",
			))
			if got, want := readFile(t, dir, "facility/rooms.csv"), "id,room_type\n101,single\n102,twin\n"; got != want {
				t.Errorf("rooms.csv after dropping a column =\n%s\nwant\n%s", got, want)
			}
			code, stdout, stderr = e.command(t, "plan", "--dir", dir, "--exit-code")
			checkRun(t, code, stdout, stderr, exitOK, "No changes. The database matches the declaration.\n")

			// In a SQL file, one INSERT that names the columns to keep is
			// enough: a refresh writes every row in its columns.
			sqlDir := filepath.Join(t.TempDir(), "data")
			if err := os.MkdirAll(filepath.Join(sqlDir, "facility"), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(sqlDir, "facility", "rooms.sql"), []byte(`INSERT INTO "facility"."rooms" ("id", "room_type") VALUES ('101', 'single');`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			code, stdout, stderr = e.command(t, "export", "--dir", sqlDir, "--table", "facility.rooms", "--overwrite")
			checkRun(t, code, stdout, stderr, exitOK, lines(
				"wrote "+filepath.Join(sqlDir, "facility", "rooms.sql")+" (2 rows)",
				"Exported 1 table with 2 rows.",
			))
			if got, want := readFile(t, sqlDir, "facility/rooms.sql"), `INSERT INTO "facility"."rooms" ("id", "room_type") VALUES ('101', 'single');`+"\n"+
				`INSERT INTO "facility"."rooms" ("id", "room_type") VALUES ('102', 'twin');`+"\n"; got != want {
				t.Errorf("rooms.sql after a refresh =\n%s\nwant\n%s", got, want)
			}
			code, stdout, stderr = e.command(t, "plan", "--dir", sqlDir, "--exit-code")
			checkRun(t, code, stdout, stderr, exitOK, "No changes. The database matches the declaration.\n")

			// The refusals.
			code, stdout, stderr = e.command(t, "export", "--dir", dir)
			checkRun(t, code, stdout, stderr, exitError, "",
				"add --overwrite, and name them, as in --table facility.room_types --table facility.rooms, or name their schemas, as in --schema facility")
			code, stdout, stderr = e.command(t, "export", "--dir", t.TempDir(), "--schema", "nowhere")
			checkRun(t, code, stdout, stderr, exitError, "", "kortopi: ", "nowhere")
			code, stdout, stderr = e.command(t, "export", "--dir", t.TempDir(), "--table", "facility.nothing")
			checkRun(t, code, stdout, stderr, exitError, "", "kortopi: ", "facility.nothing")
		})
	}
}

// TestExportWhoseStandardOutputFails exports two tables, into a new directory
// and as a refresh of files that hold old rows, with a standard output that
// cannot be written, as one on a device that is full. Every file moves into
// place all the same, no temporary file stays, standard error says so and
// names every file, and a plan of the directory finds no difference
// (ADR-0076).
func TestExportWhoseStandardOutputFails(t *testing.T) {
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
			}{
				{name: "new files", args: []string{"--schema", "app"}},
				{
					name:  "a refresh",
					files: map[string]string{"app/a.csv": "code\nold\n", "app/b.csv": "code\nold\n"},
					args:  []string{"--schema", "app", "--overwrite"},
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					dir := filepath.Join(t.TempDir(), "data")
					if tt.files != nil {
						dir = writeFiles(t, tt.files)
					}
					before := e.db.Objects(t)
					var stderr strings.Builder
					args := append(append([]string{"export", "--dir", dir}, tt.args...), e.conn...)
					code := run(t.Context(), args, env{stdout: fullOutput{}, stderr: &stderr, dialects: e.dialects(t)})
					if got := e.db.Objects(t); !slices.Equal(got, before) {
						t.Errorf("kortopi %s left the catalogs changed:\n%s", strings.Join(args, " "), pgtest.Difference(before, got))
					}

					want := "kortopi: write the lines of the export to standard output: no space left on device: the export wrote every file all the same\n" +
						"kortopi: these files were written, and they stay as written: " + filepath.Join(dir, "app", "a.csv") + ", " + filepath.Join(dir, "app", "b.csv") + "\n"
					if code != exitError || stderr.String() != want {
						t.Errorf("kortopi export %v: status %d, stderr:\n%s\nwant status %d and\n%s", tt.args, code, stderr.String(), exitError, want)
					}
					wantFiles := map[string]string{"app/a.csv": "code\nnew\n", "app/b.csv": "code\nnew\n"}
					if got := listFiles(t, dir); !reflect.DeepEqual(got, wantFiles) {
						t.Errorf("files = %v, want %v and no temporary file", got, wantFiles)
					}
					code, stdout, stderrOut := e.command(t, "plan", "--dir", dir, "--exit-code")
					checkRun(t, code, stdout, stderrOut, exitOK, "No changes. The database matches the declaration.\n")
				})
			}
		})
	}
}

// TestExportOfDirectoriesThatAreOne exports, in one run, two tables whose
// directories differ only in the case of their letters, or only in their
// Unicode normalization form: a file system that ignores case, or that
// normalizes names, would make the two directories one, and a plan would
// then read the file of one table as a table of the other schema. The export
// stops before it creates any file or directory, whether --schema or --table
// names the tables, and on every file system (ADR-0028). ガス is in NFC in one
// schema and in NFD in the other (names_integration_test.go).
func TestExportOfDirectoriesThatAreOne(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			db := srv.Database(t)
			db.Exec(t, `CREATE SCHEMA "Foo";
				CREATE SCHEMA foo;
				CREATE TABLE "Foo".a (id integer PRIMARY KEY, v text);
				CREATE TABLE foo.b (id integer PRIMARY KEY, v text);
				INSERT INTO "Foo".a VALUES (1, 'one');
				INSERT INTO foo.b VALUES (2, 'two');
				CREATE SCHEMA "`+gasNFC+`";
				CREATE SCHEMA "`+gasNFD+`";
				CREATE TABLE "`+gasNFC+`".a (id integer PRIMARY KEY);
				CREATE TABLE "`+gasNFD+`".b (id integer PRIMARY KEY);`)
			e := connect(t, db)
			byCase := "tables Foo.a and foo.b would be written to DIR/Foo/a.csv and DIR/foo/b.csv, whose directories DIR/Foo and DIR/foo " +
				"are one directory on a file system that ignores case or the form of Unicode characters: export them into two data directories, or rename one of them"
			for _, tt := range []struct {
				name string
				args []string
				want string
			}{
				{name: "two schemas", args: []string{"--schema", "Foo", "--schema", "foo"}, want: byCase},
				{name: "two tables", args: []string{"--table", "Foo.a", "--table", "foo.b"}, want: byCase},
				{
					// The name in NFD sorts first, and shows its escape.
					name: "two forms of a schema", args: []string{"--schema", gasNFC, "--schema", gasNFD},
					want: "tables " + gasPrinted + ".b and " + gasNFC + `.a would be written to "DIR/` + strings.Trim(gasPrinted, `"`) + `/b.csv" and DIR/` + gasNFC + "/a.csv, " +
						`whose directories "DIR/` + strings.Trim(gasPrinted, `"`) + `" and DIR/` + gasNFC + " differ only in their Unicode normalization form, " +
						"and are one directory on a file system that normalizes names: export them into two data directories, or rename one of them",
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					dir := filepath.Join(t.TempDir(), "data")
					code, stdout, stderr := e.command(t, append([]string{"export", "--dir", dir}, tt.args...)...)
					want := "kortopi: " + strings.ReplaceAll(tt.want, "DIR", dir) + "\n"
					if code != exitError || stdout != "" || stderr != want {
						t.Errorf("kortopi export %v: status %d, stdout:\n%s\nstderr:\n%s\nwant status %d and the error\n%s", tt.args, code, stdout, stderr, exitError, want)
					}
					if entries, err := os.ReadDir(filepath.Dir(dir)); err != nil || len(entries) != 0 {
						t.Errorf("the export left %v, %v, want nothing", entries, err)
					}
				})
			}
		})
	}
}

// TestPlanSQLCommand runs the plan as SQL through a plain connection of the
// test, without kortopi: the deletions stay as comments, so a plan after it
// shows them alone, and with them uncommented the database matches the
// declaration.
func TestPlanSQLCommand(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			dir := writeFiles(t, e2eFiles)
			var script string
			for _, uncomment := range []bool{false, true} {
				db := srv.Database(t)
				db.Exec(t, e2eSchema)
				e := connect(t, db)

				code, stdout, stderr := e.command(t, "plan", "--dir", dir, "--format", "sql", "--exit-code")
				header := "-- Written by kortopi from the data directory " + dir + ", against the database " + db.Name + ".\n"
				if code != exitChanges || stderr != "" || !strings.HasPrefix(stdout, header) {
					t.Fatalf("kortopi plan --format sql = %d, stdout\n%s\nstderr\n%s\nwant the header %q", code, stdout, stderr, header)
				}
				// Two copies of the database differ only in the name that
				// the header gives.
				if body := strings.TrimPrefix(stdout, header); script != "" && body != script {
					t.Errorf("the script differs between two copies of the database:\n%s\nand\n%s", script, body)
				}
				script = strings.TrimPrefix(stdout, header)
				for line := range strings.Lines(script) {
					if strings.HasPrefix(line, "BEGIN") || strings.HasPrefix(line, "COMMIT") {
						t.Errorf("the script holds %q, want no transaction control", line)
					}
				}

				run := script
				if uncomment {
					// Remove the "-- " before every line of each commented
					// statement, as the comment of the script says.
					var b strings.Builder
					inStatement := false
					for line := range strings.Lines(script) {
						if body, ok := strings.CutPrefix(line, "-- "); ok && (inStatement || strings.HasPrefix(body, "DELETE ")) {
							line = body
							inStatement = !strings.HasSuffix(strings.TrimSuffix(body, "\n"), ";")
						}
						b.WriteString(line)
					}
					run = b.String()
				}
				db.Exec(t, "BEGIN;\n"+run+"COMMIT;\n")

				code, stdout, stderr = e.command(t, "plan", "--dir", dir, "--exit-code")
				if uncomment {
					checkRun(t, code, stdout, stderr, exitOK, "No changes. The database matches the declaration.\n")
				} else {
					checkRun(t, code, stdout, stderr, exitChanges, lines(
						"catalog.plans (sync, key: code)",
						"  - code=legacy",
						"  0 to insert, 0 to update, 1 to delete",
						"",
						"Plan: 0 to insert, 0 to update, 1 to delete in 3 tables.",
						"2 tables without changes are not shown.",
					))
				}
			}
		})
	}
}
