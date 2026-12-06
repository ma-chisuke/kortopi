//go:build integration

package main

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/postgres/pgtest"
)

// seenSchema has a table whose write fires a trigger of each row, and a
// constraint trigger deferred to the commit, which both record the process
// ID of the server connection that runs them and the settings that they see
// there.
const seenSchema = `
	CREATE SCHEMA m;
	CREATE TABLE m.items (id int PRIMARY KEY, name text NOT NULL);
	INSERT INTO m.items VALUES (1, 'one');
	CREATE TABLE public.seen (at text NOT NULL, pid int NOT NULL, extra_float_digits text NOT NULL, bytea_output text NOT NULL, search_path text NOT NULL);
	CREATE FUNCTION public.see() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN
		INSERT INTO public.seen VALUES (TG_ARGV[0], pg_catalog.pg_backend_pid(), pg_catalog.current_setting('extra_float_digits'),
			pg_catalog.current_setting('bytea_output'), pg_catalog.current_setting('search_path'));
		RETURN NULL;
	END $$;
	CREATE TRIGGER items_write AFTER INSERT OR UPDATE ON m.items FOR EACH ROW EXECUTE FUNCTION public.see('write');
	CREATE CONSTRAINT TRIGGER items_commit AFTER INSERT OR UPDATE ON m.items
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.see('commit');
`

// seenSettings reads, in the transaction of a client, the process ID of its
// server connection and the settings that the triggers of seenSchema record.
const seenSettings = `SELECT pg_catalog.pg_backend_pid()::text, pg_catalog.current_setting('extra_float_digits'),
	pg_catalog.current_setting('bytea_output'), pg_catalog.current_setting('search_path')`

// changedSettings are the statements with which another client of the pool
// changes the settings of its session, which a pooler in transaction mode
// leaves on the server connection.
const changedSettings = "SET extra_float_digits = 3; SET bytea_output = escape; SET search_path = marker, public; "

// serverSettings are the settings that the server connections of a pool
// have for their sessions, as seenSettings reads them, by process ID.
type serverSettings map[string][3]string

// readPool makes a client of p for each of sets hold a server connection
// of the pool at once, after the statements of its set, and gives them back
// to the pool in their order. It returns the settings of each server
// connection, and their process IDs in the order in which they went back.
func readPool(t *testing.T, p *poolStandIn, sets ...string) (serverSettings, []string) {
	t.Helper()
	read := serverSettings{}
	clients := make([]*pgconn.PgConn, len(sets))
	pids := make([]string, len(sets))
	for i, set := range sets {
		clients[i] = p.client(t)
		results, err := clients[i].Exec(t.Context(), "BEGIN; "+set+seenSettings).ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		row := results[len(results)-1].Rows[0]
		pids[i] = string(row[0])
		read[pids[i]] = [3]string{string(row[1]), string(row[2]), string(row[3])}
	}
	for _, c := range clients {
		if _, err := c.Exec(t.Context(), "COMMIT").ReadAll(); err != nil {
			t.Fatal(err)
		}
	}
	if len(read) != len(sets) {
		t.Fatalf("the clients had the server connections %v, want %d", read, len(sets))
	}
	return read, pids
}

// checkSeen fails the test unless the triggers of seenSchema saw two writes
// and two checks at the commit, all on the server connection pid, with the
// settings that it has for its session, and unless every server connection
// of the pool still has the settings that it had before.
func checkSeen(t *testing.T, db *pgtest.DB, p *poolStandIn, before serverSettings, pid string) {
	t.Helper()
	seen := db.Query(t, "SELECT at, pid::text, extra_float_digits, bytea_output, search_path FROM public.seen ORDER BY at DESC")
	if len(seen) != 4 || seen[0][0] != "write" || seen[3][0] != "commit" {
		t.Fatalf("the triggers saw %v, want two writes and two checks at the commit", seen)
	}
	for _, row := range seen {
		if row[1] != pid {
			t.Errorf("the trigger of the %s ran on server connection %s, want %s (the server connections had %v)", row[0], row[1], pid, before)
		}
		if got, want := [3]string{row[2], row[3], row[4]}, before[row[1]]; got != want {
			t.Errorf("the trigger of the %s on server connection %s saw extra_float_digits, bytea_output, and search_path %q, "+
				"want those of that server connection %q (the server connections had %v)", row[0], row[1], got, want, before)
		}
	}
	if after, _ := readPool(t, p, make([]string, len(before))...); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("after the apply, the server connections had %v, want %v", after, before)
	}
}

// Behind a connection pooler in transaction mode, the writes of an apply and
// its commit run with the settings that the session has on the server
// connection of its transaction, whichever of the pool that is. The pool of
// the stand-in holds two server connections, which it hands out in turn: one
// has the settings that another client gave its session with SET, which a
// pooler in that mode leaves on the server connection, and the other has
// those of the role. Read outside the transaction, the settings came from
// one server connection while the transaction ran on the other; read in the
// message that begins the transaction, they come from the one of the
// transaction. The apply leaves each server connection with the settings
// that it had (ADR-0037, ADR-0074).
func TestSettingsOfTheWritesInAPool(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, changedFirst := range []bool{true, false} {
				t.Run(fmt.Sprintf("the server connection with the settings of another client first in turn: %t", changedFirst), func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, seenSchema)
					p := startPool(t, db, 2, inTurn)
					sets := []string{changedSettings, ""}
					if !changedFirst {
						sets = []string{"", changedSettings}
					}
					// The apply gets the server connection that went back to
					// the pool first.
					before, pids := readPool(t, p, sets...)
					dir := writeFiles(t, map[string]string{"m/items.csv": "id,name\n1,uno\n2,two\n"})
					code, _, stderr := connect(t, db).through(p).command(t, "apply", "--dir", dir)
					if code != exitOK || stderr != "" {
						t.Fatalf("kortopi apply = %d, stderr\n%s\nwant %d and no stderr", code, stderr, exitOK)
					}
					checkSeen(t, db, p, before, pids[0])
				})
			}
			// After a wait for another apply, the transaction of the apply
			// runs on another server connection of the pool than the one
			// before the wait, and reads the settings there again. The pool
			// holds three: the apply begins on the first, which has the
			// settings of another client, waits on the second, and begins
			// again on the third.
			t.Run("after a wait for another apply", func(t *testing.T) {
				t.Parallel()
				db := srv.Database(t)
				db.Exec(t, seenSchema)
				p := startPool(t, db, 3, inTurn)
				before, pids := readPool(t, p, changedSettings, "", "")
				lock := lockHolder(t, db, fmt.Sprintf("SELECT pg_advisory_xact_lock(%d)", kortopiLock))
				dir := writeFiles(t, map[string]string{"m/items.csv": "id,name\n1,uno\n2,two\n"})
				r, _ := connect(t, db).through(p).start(t, nil, "apply", "--dir", dir)
				waitForKortopi(t, db, "wait_event = 'advisory'")
				if err := lock.Rollback(context.Background()); err != nil {
					t.Fatal(err)
				}
				if code := r.wait(t); code != exitOK {
					t.Fatalf("kortopi apply = %d, stderr\n%s\nwant %d", code, r.stderr.String(), exitOK)
				}
				checkSeen(t, db, p, before, pids[2])
			})
		})
	}
}
