//go:build integration

package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// The names of the tests in two Unicode normalization forms: ガス is U+30AC
// U+30B9 in NFC, and U+30AB U+3099 U+30B9 in NFD; デ is U+30C7 in NFC; ガ is
// U+30AC in NFC, and U+30AB U+3099 in NFD. A name in NFD prints with the
// escape of U+3099.
const (
	gasNFC     = "\u30ac\u30b9"
	gasNFD     = "\u30ab\u3099\u30b9"
	gasPrinted = `"` + "\u30ab" + `\u3099` + "\u30b9" + `"`
	deNFC      = "\u30c7"
	gaNFC      = "\u30ac"
	gaNFD      = "\u30ab\u3099"
	gaPrinted  = `"` + "\u30ab" + `\u3099"`
)

// TestNamesInAnotherForm runs the commands against each version on a file
// name, a column of a header, and a name of --table, whose names differ from
// those of the database only in their Unicode normalization form, as a file
// system or an archive that stores names in the decomposed form writes them:
// each is an error that shows the difference, not a name that waits for a
// schema change, and nothing is written (ADR-0059). An export of a table
// whose name is in NFD writes the file name in NFD, which a plan reads back
// as the table on a file system that keeps names as they are written.
func TestNamesInAnotherForm(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			db := srv.Database(t)
			db.Exec(t, `CREATE SCHEMA "`+deNFC+`";
				CREATE TABLE "`+deNFC+`"."`+gasNFC+`" (id integer PRIMARY KEY, "`+gaNFC+`" text);
				CREATE SCHEMA app;
				CREATE TABLE app."`+gasNFD+`" (id integer PRIMARY KEY, v text);
				INSERT INTO app."`+gasNFD+`" VALUES (1, 'a');`)
			e := connect(t, db)

			file := writeFiles(t, map[string]string{deNFC + "/" + gasNFD + ".csv": "id\n1\n"})
			// The path, which is not in NFC, prints with its escapes, as the name does.
			fileErr := "kortopi: " + `"` + filepath.Join(file, deNFC, strings.Trim(gasPrinted, `"`)+".csv") + `"` + ": table " + deNFC + "." + gasPrinted + " does not exist, but table " + deNFC + "." + gasNFC + " does, " +
				"whose name differs only in its Unicode normalization form (NFD in the path of the file, NFC in the database): write the name as the database has it: " +
				"rename the file, or, on a file system that stores names in another form, declare the rows in a SQL file\n"
			for _, args := range [][]string{{"plan"}, {"plan", "--no-pending"}} {
				code, stdout, stderr := e.command(t, append(args, "--dir", file)...)
				if code != exitError || stdout != "" || stderr != fileErr {
					t.Errorf("kortopi %v: status %d, stdout:\n%s\nstderr:\n%s\nwant status %d and the error\n%s", args, code, stdout, stderr, exitError, fileErr)
				}
			}
			code, stdout, stderr := e.command(t, "apply", "--dir", file)
			if want := fileErr + "kortopi: nothing was changed\n"; code != exitError || stdout != "" || stderr != want {
				t.Errorf("kortopi apply: status %d, stdout:\n%s\nstderr:\n%s\nwant status %d and the error\n%s", code, stdout, stderr, exitError, want)
			}
			if rows := db.Query(t, `SELECT count(*) FROM "`+deNFC+`"."`+gasNFC+`"`); rows[0][0] != "0" {
				t.Errorf("the apply wrote %s rows, want none", rows[0][0])
			}

			header := writeFiles(t, map[string]string{deNFC + "/" + gasNFC + ".csv": "id," + gaNFD + "\n1,a\n"})
			code, stdout, stderr = e.command(t, "plan", "--dir", header)
			want := "kortopi: " + filepath.Join(header, deNFC, gasNFC+".csv") + ": column " + gaPrinted + " is not a column of table " + deNFC + "." + gasNFC + `, but column "` + gaNFC + `" is, ` +
				"whose name differs only in its Unicode normalization form (NFD in the file, NFC in the table): write the name as the table has it\n"
			if code != exitError || stdout != "" || stderr != want {
				t.Errorf("kortopi plan of a header in NFD: status %d, stdout:\n%s\nstderr:\n%s\nwant status %d and the error\n%s", code, stdout, stderr, exitError, want)
			}

			exported := t.TempDir()
			code, stdout, stderr = e.command(t, "export", "--dir", exported, "--table", deNFC+"."+gasNFD)
			want = "kortopi: table " + deNFC + "." + gasPrinted + " does not exist, but table " + deNFC + "." + gasNFC + " does, " +
				"whose name differs only in its Unicode normalization form (NFD in --table, NFC in the database): write the name as the database has it\n"
			if code != exitError || stdout != "" || stderr != want {
				t.Errorf("kortopi export --table in NFD: status %d, stdout:\n%s\nstderr:\n%s\nwant status %d and the error\n%s", code, stdout, stderr, exitError, want)
			}

			code, stdout, stderr = e.command(t, "export", "--dir", exported, "--table", "app."+gasNFD)
			want = lines("wrote "+filepath.Join(exported, "app", gasNFD+".csv")+" (1 row)", "Exported 1 table with 1 row.")
			if code != exitOK || stdout != want || stderr != "" {
				t.Errorf("kortopi export of a table in NFD: status %d, stdout:\n%s\nstderr:\n%s\nwant status %d and\n%s", code, stdout, stderr, exitOK, want)
			}
			if got := readFile(t, exported, "app/"+gasNFD+".csv"); got != "id,v\n1,a\n" {
				t.Errorf("the exported file holds\n%s", got)
			}
			code, stdout, stderr = e.command(t, "plan", "--dir", exported)
			if want := "No changes. The database matches the declaration.\n"; code != exitOK || stdout != want || stderr != "" {
				t.Errorf("kortopi plan of the export: status %d, stdout:\n%s\nstderr:\n%s\nwant status %d and\n%s", code, stdout, stderr, exitOK, want)
			}
		})
	}
}
