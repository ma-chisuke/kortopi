//go:build integration

package postgres

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/postgres/pgtest"
)

// noSocket is a host of a list that the driver fails to reach at once: the
// directory of a Unix socket that does not exist.
const noSocket = "/nonexistent-kortopi"

// Each host of a list connects with the password of its own line of the
// password file, as with libpq (ADR-0060): after a socket that does not
// exist, whose line the driver used to take for localhost, and after a port
// where nothing listens; with PGPASSWORD, which goes to every host; through
// a service that names the hosts and the password file; and, without a line
// for the host that answers, with the error that no password was given,
// which an attempt whose host had a wrong password does not get. It sets the
// environment, so it does not run in parallel with other tests (ADR-0052).
func TestPasswordOfEachHost(t *testing.T) {
	for _, srv := range pgtest.Servers() {
		t.Run(srv.Name, func(t *testing.T) {
			db := srv.Database(t)
			port := strconv.Itoa(int(db.Config.Port))
			user, password := db.Config.User, db.Config.Password
			// A port where nothing listens refuses at once.
			l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			_, closed, err := net.SplitHostPort(l.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			if err := l.Close(); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			write := func(name, content string) string {
				path := filepath.Join(dir, name)
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				return path
			}
			lines := write("pgpass", "localhost:*:*:*:wrong\n"+
				"127.0.0.1:"+closed+":*:*:wrong\n"+
				"127.0.0.1:"+port+":"+db.Name+":"+user+":"+password+"\n")
			noLine := write("no-line", "localhost:*:*:*:wrong\n")
			wrongLine := write("wrong-line", "127.0.0.1:*:*:*:wrong\n")
			services := write("services", "[two]\nhost="+noSocket+",127.0.0.1\nport="+port+"\ndbname="+db.Name+"\nuser="+user+"\npassfile="+lines+"\n")

			clearLibpqEnvironment(t)
			t.Setenv("PGUSER", user)
			t.Setenv("PGDATABASE", db.Name)
			t.Setenv("PGSSLMODE", "disable")
			t.Setenv("PGCONNECT_TIMEOUT", "10")
			connects := func(name string, env map[string]string) {
				t.Helper()
				for k, v := range env {
					t.Setenv(k, v)
				}
				s, err := Connect(t.Context(), Options{Dir: t.TempDir()})
				if err != nil {
					t.Errorf("%s: %v", name, err)
					return
				}
				if err := s.Close(context.Background()); err != nil {
					t.Errorf("%s: close: %v", name, err)
				}
			}
			connects("two hosts", map[string]string{"PGHOST": noSocket + ",127.0.0.1", "PGPORT": port, "PGPASSFILE": lines})
			connects("two ports", map[string]string{"PGHOST": "127.0.0.1,127.0.0.1", "PGPORT": closed + "," + port, "PGPASSFILE": lines})
			connects("PGPASSWORD", map[string]string{"PGHOST": noSocket + ",127.0.0.1", "PGPORT": port, "PGPASSFILE": noLine, "PGPASSWORD": password})
			t.Setenv("PGPASSWORD", "")
			connects("a service", map[string]string{"PGHOST": "", "PGPORT": "", "PGPASSFILE": noLine, "PGSERVICEFILE": services, "PGSERVICE": "two"})
			t.Setenv("PGSERVICE", "")

			start := "cannot connect to database " + strconv.Quote(db.Name) + " as user " + strconv.Quote(user) + ":\n" +
				"  " + noSocket + "/.s.PGSQL." + port + " (" + noSocket + "): dial error: dial unix " + noSocket + "/.s.PGSQL." + port + ": connect: no such file or directory\n" +
				"  127.0.0.1:" + port + " (127.0.0.1): failed SASL auth: FATAL: password authentication failed for user " + strconv.Quote(user) + " (SQLSTATE 28P01)"
			for _, tt := range []struct {
				name, passfile, want string
			}{
				{"no line for the host that answers", noLine, start + ": " + missingPassword},
				{"a wrong line for the host that answers", wrongLine, start},
			} {
				t.Setenv("PGHOST", noSocket+",127.0.0.1")
				t.Setenv("PGPORT", port)
				t.Setenv("PGPASSFILE", tt.passfile)
				s, err := Connect(t.Context(), Options{Dir: t.TempDir()})
				if err == nil {
					_ = s.Close(context.Background())
				}
				if err == nil || err.Error() != tt.want {
					t.Errorf("%s: Connect() error =\n%v\nwant\n%s", tt.name, err, tt.want)
				}
			}
		})
	}
}
