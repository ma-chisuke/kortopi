package postgres

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The password file is read as libpq reads it: the first line that matches
// the host, the port, the database, and the user, with * for anything,
// backslash escapes, comments, and the line ends of either system.
func TestPasswordFromFile(t *testing.T) {
	t.Parallel()

	file := []byte("#db8:5432:app:alice:commented\n" +
		"db1:5432:app:alice:first\n" +
		"db1:5432:app:alice:second\n" +
		"db2:*:app:alice:any port\n" +
		"*:5433:*:bob:any host\r\n" +
		`db\:3:5432:app:alice:host with a colon` + "\n" +
		`db4:5432:app:alice:pass\:word\\x\y:rest` + "\n" +
		`db5:5432:app:alice:` + "\n" +
		`\*:5432:app:alice:star itself` + "\n" +
		"  db6:5432:app:alice:spaces count\n" +
		"db7:5432:app\n" +
		"localhost:5432:app:alice:local\n" +
		"/srv/sock:5432:app:alice:a socket")
	tests := []struct {
		name                       string
		host, port, database, user string
		want                       string
		ok                         bool
	}{
		{"the first line that matches", "db1", "5432", "app", "alice", "first", true},
		{"a star for any port", "db2", "6000", "app", "alice", "any port", true},
		{"a star for any host and database, and a CR before the LF", "db9", "5433", "other", "bob", "any host", true},
		{"an escaped colon in a field", "db:3", "5432", "app", "alice", "host with a colon", true},
		{"escapes in the password, which ends at a colon", "db4", "5432", "app", "alice", `pass:word\xy`, true},
		{"an empty password", "db5", "5432", "app", "alice", "", true},
		{"an escaped star matches a star alone", "*", "5432", "app", "alice", "star itself", true},
		{"white space is part of a field", "  db6", "5432", "app", "alice", "spaces count", true},
		{"without the white space", "db6", "5432", "app", "alice", "", false},
		{"a line of too few fields", "db7", "5432", "app", "alice", "", false},
		{"localhost", "localhost", "5432", "app", "alice", "local", true},
		{"the directory of a socket", "/srv/sock", "5432", "app", "alice", "a socket", true},
		{"another port", "db1", "5433", "app", "alice", "", false},
		{"another user", "db1", "5432", "app", "carol", "", false},
		{"no database", "db1", "5432", "", "alice", "", false},
		{"no user", "*", "5433", "app", "", "", false},
		{"a comment is no line", "#db8", "5432", "app", "alice", "", false},
	}
	for _, tt := range tests {
		got, ok := passwordFromFile(file, tt.host, tt.port, tt.database, tt.user)
		if got != tt.want || ok != tt.ok {
			t.Errorf("%s: passwordFromFile(%q, %q, %q, %q) = %q, %v, want %q, %v", tt.name, tt.host, tt.port, tt.database, tt.user, got, ok, tt.want, tt.ok)
		}
	}
}

// No host, and a Unix socket in a directory where the driver looks for one
// by default, match localhost, as libpq matches its default directory; a
// socket in another directory matches that directory.
func TestPassfileHost(t *testing.T) {
	t.Parallel()

	for host, want := range map[string]string{
		"":                    "localhost",
		"/tmp":                "localhost",
		"/private/tmp":        "localhost",
		"/var/run/postgresql": "localhost",
		"/srv/sock":           "/srv/sock",
		"/tmp/":               "/tmp/",
		"localhost":           "localhost",
		"db.example.test":     "db.example.test",
		"127.0.0.1":           "127.0.0.1",
	} {
		if got := passfileHost(host); got != want {
			t.Errorf("passfileHost(%q) = %q, want %q", host, got, want)
		}
	}
}

// passwordsOf returns the password of each host of the configuration that o
// names, in the order of the attempts of the driver, as host=password.
func passwordsOf(t *testing.T, o Options) []string {
	t.Helper()
	cfg, err := o.connConfig()
	if err != nil {
		t.Fatal(err)
	}
	p, err := o.hostPasswords(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, h := range append([]*pgconn.FallbackConfig{{Host: cfg.Host, Port: cfg.Port}}, cfg.Fallbacks...) {
		got = append(got, h.Host+":"+strconv.Itoa(int(h.Port))+"="+p.of(h.Host, h.Port))
	}
	return got
}

// Each host of a list, and each port, gets the password of its own line of
// the password file, from the environment, from a service that names
// several hosts, or from the settings, with the precedence of the driver. A
// password that the settings give goes to every host. It sets the
// environment, so it does not run in parallel with other tests.
func TestHostPasswords(t *testing.T) {
	clearLibpqEnvironment(t)
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	passfile := write("pgpass", "db1:5432:app:alice:one\ndb2:5433:app:alice:two\nlocalhost:5432:app:alice:local\n/srv/sock:5432:app:alice:sock\n")
	other := write("other", "*:*:*:*:other\n")
	t.Setenv("PGPASSFILE", passfile)
	t.Setenv("PGUSER", "alice")
	t.Setenv("PGDATABASE", "app")
	t.Setenv("PGSSLMODE", "disable")

	t.Setenv("PGHOST", "db1,db2,/tmp,/srv/sock,db3")
	t.Setenv("PGPORT", "5432,5433,5432,5432,5432")
	want := []string{"db1:5432=one", "db2:5433=two", "/tmp:5432=local", "/srv/sock:5432=sock", "db3:5432="}
	if got := passwordsOf(t, Options{}); !slices.Equal(got, want) {
		t.Errorf("from PGHOST and PGPORT: %q, want %q", got, want)
	}

	// One port for every host.
	t.Setenv("PGHOST", "db1,db2")
	t.Setenv("PGPORT", "5433")
	if got, want := passwordsOf(t, Options{}), []string{"db1:5433=", "db2:5433=two"}; !slices.Equal(got, want) {
		t.Errorf("one port: %q, want %q", got, want)
	}

	// PGPASSWORD goes to every host, and the password file is not read.
	t.Setenv("PGPASSWORD", "secret")
	if got, want := passwordsOf(t, Options{}), []string{"db1:5433=secret", "db2:5433=secret"}; !slices.Equal(got, want) {
		t.Errorf("with PGPASSWORD: %q, want %q", got, want)
	}
	t.Setenv("PGPASSWORD", "")

	// A service names the hosts and the password file, which wins over
	// PGPASSFILE; its password wins over PGPASSWORD.
	services := write("services", "[two]\nhost=db1,db2\nport=5432,5433\npassfile="+passfile+"\n[with_password]\nhost=db1,db2\npassword=given\n")
	t.Setenv("PGSERVICEFILE", services)
	t.Setenv("PGSERVICE", "two")
	t.Setenv("PGHOST", "")
	t.Setenv("PGPORT", "")
	t.Setenv("PGPASSFILE", other)
	if got, want := passwordsOf(t, Options{}), []string{"db1:5432=one", "db2:5433=two"}; !slices.Equal(got, want) {
		t.Errorf("from a service: %q, want %q", got, want)
	}
	t.Setenv("PGSERVICE", "with_password")
	t.Setenv("PGPASSWORD", "secret")
	if got, want := passwordsOf(t, Options{}), []string{"db1:5432=given", "db2:5432=given"}; !slices.Equal(got, want) {
		t.Errorf("a password of a service: %q, want %q", got, want)
	}
	t.Setenv("PGSERVICE", "")
	t.Setenv("PGPASSWORD", "")

	// The settings of the dialect win over the environment, and the flags
	// over the settings.
	opts := Options{Host: "db2", Port: "5433", settings: map[string]string{"host": "db1", "passfile": passfile}}
	if got, want := passwordsOf(t, opts), []string{"db2:5433=two"}; !slices.Equal(got, want) {
		t.Errorf("from the settings: %q, want %q", got, want)
	}
	opts.settings["password"] = "set"
	if got, want := passwordsOf(t, opts), []string{"db2:5433=set"}; !slices.Equal(got, want) {
		t.Errorf("a password of the settings: %q, want %q", got, want)
	}

	// A password file that cannot be read gives no password.
	t.Setenv("PGPASSFILE", filepath.Join(dir, "missing"))
	t.Setenv("PGHOST", "db1")
	t.Setenv("PGPORT", "5432")
	if got, want := passwordsOf(t, Options{}), []string{"db1:5432="}; !slices.Equal(got, want) {
		t.Errorf("without a password file: %q, want %q", got, want)
	}
}

// Each attempt of the driver gets the password of its host, in the order in
// which the driver dials: the hosts and their fallbacks, a Unix socket, and
// for a host name each address of its lookup, also an address that two hosts
// share, and the attempt that the driver makes again at the end for a server
// that is not of the preferred kind. The test makes the calls that the
// driver makes; the integration tests connect for real.
func TestHostAttempts(t *testing.T) {
	t.Parallel()

	// sslmode prefer gives each host of TCP two attempts, with TLS and
	// without it. db2 resolves to an address of db1, with the same port.
	cfg, err := pgx.ParseConfig("host=db1,/srv/sock,db2 port=5432,5433,5432 user=alice dbname=app sslmode=prefer target_session_attrs=prefer-standby passfile=/nonexistent")
	if err != nil {
		t.Fatal(err)
	}
	p := &hostPasswords{file: []byte("db1:5432:app:alice:one\n/srv/sock:5433:app:alice:sock\ndb2:5432:app:alice:two\n"), database: "app", user: "alice"}
	cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) {
		return map[string][]string{"db1": {"10.0.0.1", "10.0.0.2"}, "db2": {"10.0.0.1"}}[host], nil
	}
	var dialed []string
	cfg.DialFunc = func(_ context.Context, network, address string) (net.Conn, error) {
		dialed = append(dialed, network+" "+address)
		return nil, errors.New("no server")
	}
	notPreferred := false
	cfg.ValidateConnect = func(context.Context, *pgconn.PgConn) error {
		if notPreferred {
			return &pgconn.NotPreferredError{}
		}
		return nil
	}
	a := p.attempts(cfg)
	if cfg.Password != "one" {
		t.Errorf("the password of the configuration = %q, want that of the first host", cfg.Password)
	}

	// The driver looks up each host name of each fallback, and then dials
	// each attempt, which gets its password once the connection is made.
	for _, h := range append([]*pgconn.FallbackConfig{{Host: cfg.Host}}, cfg.Fallbacks...) {
		if network, _ := pgconn.NetworkAddress(h.Host, h.Port); network == "tcp" {
			if _, err := cfg.LookupFunc(t.Context(), h.Host); err != nil {
				t.Fatal(err)
			}
		}
	}
	var got []string
	connect := func(network, address string, notPreferredServer bool) {
		_, _ = cfg.DialFunc(t.Context(), network, address)
		config := &pgconn.Config{}
		if _, err := cfg.AfterNetConnect(t.Context(), config, nil); err != nil {
			t.Fatal(err)
		}
		got = append(got, address+"="+config.Password)
		notPreferred = notPreferredServer
		_ = cfg.ValidateConnect(t.Context(), nil)
	}
	for _, c := range []struct {
		address      string
		notPreferred bool
	}{
		{"10.0.0.1:5432", false}, {"10.0.0.2:5432", false}, // db1 with TLS
		{"10.0.0.1:5432", true}, {"10.0.0.2:5432", false}, // db1 without TLS
		{"/srv/sock/.s.PGSQL.5433", false},
		{"10.0.0.1:5432", false}, {"10.0.0.1:5432", false}, // db2 with and without TLS
		{"10.0.0.1:5432", false}, // db1 without TLS again, whose server was not a standby
	} {
		network := "tcp"
		if strings.HasPrefix(c.address, "/") {
			network = "unix"
		}
		connect(network, c.address, c.notPreferred)
	}
	want := []string{
		"10.0.0.1:5432=one", "10.0.0.2:5432=one", "10.0.0.1:5432=one", "10.0.0.2:5432=one",
		"/srv/sock/.s.PGSQL.5433=sock", "10.0.0.1:5432=two", "10.0.0.1:5432=two", "10.0.0.1:5432=one",
	}
	if !slices.Equal(got, want) {
		t.Errorf("passwords of the attempts:\n%q\nwant\n%q", got, want)
	}
	if len(dialed) != len(want) {
		t.Errorf("dialed %q, want each attempt once", dialed)
	}
	if got := a.connected(); got != "one" {
		t.Errorf("connected() = %q, want the password of the last attempt", got)
	}
	// An error names the host of its attempt.
	if !a.given("10.0.0.1:5432 (db2): failed SASL auth") || a.given("10.0.0.9:5432 (db3): x") != true {
		t.Errorf("given() does not tell the hosts of the attempts")
	}

	// Without a line for a host, its attempts get no password.
	q := &hostPasswords{file: []byte("db1:5432:app:alice:one\n"), database: "app", user: "alice"}
	cfg2, err := pgx.ParseConfig("host=db1,db2 port=5432 user=alice dbname=app sslmode=disable passfile=/nonexistent")
	if err != nil {
		t.Fatal(err)
	}
	cfg2.LookupFunc = func(_ context.Context, host string) ([]string, error) {
		return []string{map[string]string{"db1": "10.0.0.1", "db2": "10.0.0.2"}[host]}, nil
	}
	cfg2.DialFunc = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("no server") }
	b := q.attempts(cfg2)
	for _, host := range []string{"db1", "db2"} {
		if _, err := cfg2.LookupFunc(t.Context(), host); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = cfg2.DialFunc(t.Context(), "tcp", "10.0.0.2:5432")
	config := &pgconn.Config{Password: "stale"}
	if _, err := cfg2.AfterNetConnect(t.Context(), config, nil); err != nil || config.Password != "" {
		t.Errorf("the password of db2 = %q, %v, want none", config.Password, err)
	}
	if b.given("10.0.0.2:5432 (db2): failed SASL auth") || !b.given("10.0.0.1:5432 (db1): failed SASL auth") {
		t.Errorf("given() = db2 %v, db1 %v, want false and true", b.given("10.0.0.2:5432 (db2): x"), b.given("10.0.0.1:5432 (db1): x"))
	}

	// When every host gets the same password, the configuration holds it,
	// and the functions of the driver stay as they are.
	same := &hostPasswords{given: "secret"}
	cfg3, err := pgx.ParseConfig("host=db1,db2 user=alice dbname=app sslmode=disable passfile=/nonexistent")
	if err != nil {
		t.Fatal(err)
	}
	same.attempts(cfg3)
	if cfg3.Password != "secret" || cfg3.AfterNetConnect != nil {
		t.Errorf("with one password for every host: password %q, AfterNetConnect set %v", cfg3.Password, cfg3.AfterNetConnect != nil)
	}
}
