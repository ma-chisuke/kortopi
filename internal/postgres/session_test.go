package postgres

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

func TestOptionsConnString(t *testing.T) {
	tests := []struct {
		opts Options
		want string
	}{
		{Options{}, ""},
		{Options{Dir: "data"}, ""},
		{Options{Host: "db.example"}, "host='db.example'"},
		{
			Options{Host: "h", Port: "5433", User: "u", Database: "app"},
			"host='h' port='5433' user='u' dbname='app'",
		},
		{Options{User: `o'brien`, Database: `back\slash and space`}, `user='o\'brien' dbname='back\\slash and space'`},
		// The settings of the dialect come first, so that the fields
		// override them.
		{Options{settings: map[string]string{"sslmode": "disable", "password": "pw"}}, "password='pw' sslmode='disable'"},
		{Options{Host: "h", settings: map[string]string{"password": "pw", "host": "other"}}, "host='other' password='pw' host='h'"},
	}
	for _, tt := range tests {
		if got := tt.opts.connString(); got != tt.want {
			t.Errorf("connString(%+v) = %s, want %s", tt.opts, got, tt.want)
		}
	}
}

// clearLibpqEnvironment hides the variables of libpq of this machine from a
// test, so that only what the test sets is read.
func clearLibpqEnvironment(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "PG") {
			t.Setenv(name, "")
		}
	}
	// pgx reads the password file from the home directory by default, and
	// kortopi reads the default root certificate file and the default
	// certificate revocation list there: the test has a home of its own.
	t.Setenv("PGPASSFILE", filepath.Join(t.TempDir(), "none"))
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", home)
}

// The fields of Options override the variables of libpq, and the password
// comes from the password file for the final host, port, database, and
// user. Nothing connects.
func TestOptionsConnConfig(t *testing.T) {
	clearLibpqEnvironment(t)
	passfile := filepath.Join(t.TempDir(), "pgpass")
	if err := os.WriteFile(passfile, []byte("envhost:5432:envdb:envuser:envpassword\nflaghost:6000:flagdb:o'brien:flagpassword\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGPASSFILE", passfile)
	t.Setenv("PGHOST", "envhost")
	t.Setenv("PGPORT", "5432")
	t.Setenv("PGUSER", "envuser")
	t.Setenv("PGDATABASE", "envdb")
	t.Setenv("PGSSLMODE", "disable")

	cfg, err := Options{}.connConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "envhost" || cfg.Port != 5432 || cfg.User != "envuser" || cfg.Database != "envdb" || cfg.Password != "envpassword" {
		t.Errorf("from the environment: %s:%d %s %s %s", cfg.Host, cfg.Port, cfg.User, cfg.Database, cfg.Password)
	}

	cfg, err = Options{Host: "flaghost", Port: "6000", User: "o'brien", Database: "flagdb"}.connConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "flaghost" || cfg.Port != 6000 || cfg.User != "o'brien" || cfg.Database != "flagdb" || cfg.Password != "flagpassword" {
		t.Errorf("from the options: %s:%d %s %s %s", cfg.Host, cfg.Port, cfg.User, cfg.Database, cfg.Password)
	}

	// The settings of the dialect override the environment, and the fields
	// override the settings.
	cfg, err = Options{Host: "flaghost", settings: map[string]string{"host": "sethost", "dbname": "setdb", "password": "setpassword", "options": "-c lock_timeout=2s"}}.connConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "flaghost" || cfg.Port != 5432 || cfg.User != "envuser" || cfg.Database != "setdb" || cfg.Password != "setpassword" ||
		cfg.RuntimeParams["options"] != "-c lock_timeout=2s" {
		t.Errorf("from the settings: %s:%d %s %s %s %q", cfg.Host, cfg.Port, cfg.User, cfg.Database, cfg.Password, cfg.RuntimeParams["options"])
	}

	if _, err := (Options{Port: "not a port"}).connConfig(); err == nil || !strings.Contains(err.Error(), "read the connection settings") {
		t.Errorf("connConfig with a bad port = %v", err)
	}
	// A connection string where a name belongs is refused, and not repeated.
	for _, env := range []string{"PGHOST", "PGUSER", "PGDATABASE"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, "postgresql://app:leaked-secret@db/prod")
			_, err := Options{}.connConfig()
			if err == nil || !strings.Contains(err.Error(), "looks like a connection string") || strings.Contains(err.Error(), "leaked-secret") {
				t.Errorf("connConfig with %s = %v", env, err)
			}
		})
	}
	if _, err := (Options{Database: "dbname=prod password=leaked-secret"}).connConfig(); err == nil || strings.Contains(err.Error(), "leaked-secret") {
		t.Errorf("connConfig with keywords in the database = %v", err)
	}
	t.Setenv("PGPASSWORD", "leaked-secret")
	if _, err := (Options{Port: "not a port"}).connConfig(); err == nil || strings.Contains(err.Error(), "leaked-secret") {
		t.Errorf("connConfig with a bad port = %v", err)
	}

	// Connect stops at the settings, before it connects.
	if _, err := Connect(t.Context(), Options{Port: "not a port"}); err == nil || !strings.Contains(err.Error(), "read the connection settings") {
		t.Errorf("Connect with a bad port = %v", err)
	}
}

// The variables of libpq that the reference names beyond the host, the port,
// the user, the database, and the password reach the settings of the
// connection: PGCONNECT_TIMEOUT, PGOPTIONS, PGAPPNAME, PGSERVICE with
// PGSERVICEFILE, PGSSLMODE, and the files of the certificates. Nothing
// connects.
func TestLibpqVariables(t *testing.T) {
	clearLibpqEnvironment(t)
	t.Setenv("PGHOST", "envhost")
	t.Setenv("PGDATABASE", "app")
	t.Setenv("PGUSER", "deployer")
	t.Setenv("PGSSLMODE", "disable")

	t.Setenv("PGCONNECT_TIMEOUT", "3")
	t.Setenv("PGOPTIONS", "-c lock_timeout=10s -c statement_timeout=60s")
	t.Setenv("PGAPPNAME", "deploy-rows")
	cfg, err := Options{}.connConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConnectTimeout.Seconds() != 3 {
		t.Errorf("PGCONNECT_TIMEOUT: ConnectTimeout = %v", cfg.ConnectTimeout)
	}
	if got := cfg.RuntimeParams["options"]; got != "-c lock_timeout=10s -c statement_timeout=60s" {
		t.Errorf("PGOPTIONS: options = %q", got)
	}
	if got := cfg.RuntimeParams["application_name"]; got != "deploy-rows" {
		t.Errorf("PGAPPNAME: application_name = %q", got)
	}
	if cfg.TLSConfig != nil || len(cfg.Fallbacks) != 0 {
		t.Errorf("PGSSLMODE=disable: TLS %v, %d fallbacks", cfg.TLSConfig != nil, len(cfg.Fallbacks))
	}

	t.Setenv("PGSSLMODE", "require")
	if cfg, err := (Options{}).connConfig(); err != nil || cfg.TLSConfig == nil || len(cfg.Fallbacks) != 0 {
		t.Errorf("PGSSLMODE=require: %v", err)
	}
	t.Setenv("PGSSLMODE", "verify-full")
	t.Setenv("PGSSLROOTCERT", filepath.Join(t.TempDir(), "no-root.crt"))
	if _, err := (Options{}).connConfig(); err == nil || !strings.Contains(err.Error(), "no-root.crt") {
		t.Errorf("PGSSLROOTCERT that does not exist: %v", err)
	}
	t.Setenv("PGSSLROOTCERT", "")
	t.Setenv("PGSSLMODE", "require")
	t.Setenv("PGSSLCERT", filepath.Join(t.TempDir(), "no-client.crt"))
	t.Setenv("PGSSLKEY", filepath.Join(t.TempDir(), "no-client.key"))
	if _, err := (Options{}).connConfig(); err == nil || !strings.Contains(err.Error(), "no-client.") {
		t.Errorf("PGSSLCERT and PGSSLKEY that do not exist: %v", err)
	}
	t.Setenv("PGSSLCERT", "")
	t.Setenv("PGSSLKEY", "")
	t.Setenv("PGSSLMODE", "disable")

	services := filepath.Join(t.TempDir(), "pg_service.conf")
	if err := os.WriteFile(services, []byte("[facility]\nhost=servicehost\nport=6543\nuser=facility_owner\ndbname=servicedb\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGHOST", "")
	t.Setenv("PGDATABASE", "")
	t.Setenv("PGUSER", "")
	t.Setenv("PGSERVICEFILE", services)
	t.Setenv("PGSERVICE", "facility")
	cfg, err = Options{}.connConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "servicehost" || cfg.Port != 6543 || cfg.User != "facility_owner" || cfg.Database != "servicedb" {
		t.Errorf("PGSERVICE: %s:%d %s %s", cfg.Host, cfg.Port, cfg.User, cfg.Database)
	}
}

// A wrong setting of the environment is named as such, without the
// connection string that kortopi builds and the user never wrote, and a
// connection without the name of a database stops before it connects.
func TestConnectionSettingErrors(t *testing.T) {
	clearLibpqEnvironment(t)
	t.Setenv("PGPASSWORD", "leaked-secret")
	t.Setenv("PGHOST", "envhost")
	t.Setenv("PGUSER", "deployer")
	t.Setenv("PGDATABASE", "app")
	services := filepath.Join(t.TempDir(), "pg_service.conf")
	if err := os.WriteFile(services, []byte("[other]\nhost=otherhost\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGSERVICEFILE", services)
	tests := []struct {
		env, value string
		want       string
	}{
		{"PGPORT", "abc", "read the connection settings: the port is not a number from 1 to 65535: correct PGPORT, or the port of the service that PGSERVICE names"},
		{"PGPORT", "postgresql://app:leaked-secret@db/prod", "read the connection settings: the port is not a number from 1 to 65535"},
		{"PGSSLMODE", "bogus", "read the connection settings: the SSL mode is not one that libpq knows: " +
			"set PGSSLMODE, or sslmode in the service that PGSERVICE names, to disable, allow, prefer, require, verify-ca, or verify-full"},
		{"PGCONNECT_TIMEOUT", "soon", "read the connection settings: the connection timeout is not a whole number of seconds"},
		{"PGSERVICE", "no-such-service", "read the connection settings: the service that PGSERVICE names is not in the service file"},
		{"PGSERVICE", "postgresql://app:leaked-secret@db/prod", "read the connection settings: the service that PGSERVICE names is not in the service file"},
		{"PGTARGETSESSIONATTRS", "password=leaked-secret", "read the connection settings: a variable of libpq, or the service file, holds a value that the driver cannot read"},
		{"PGDATABASE", "", "the name of the database is missing: give it with --dbname or in PGDATABASE, or as dbname in the service that PGSERVICE names"},
	}
	for _, tt := range tests {
		t.Run(tt.env+"="+tt.value, func(t *testing.T) {
			t.Setenv(tt.env, tt.value)
			_, err := Options{Host: "flaghost", User: "flaguser"}.connConfig()
			if err == nil || !strings.HasPrefix(err.Error(), tt.want) {
				t.Fatalf("connConfig() = %v, want %s", err, tt.want)
			}
			for _, leak := range []string{"leaked-secret", "host='", "flaghost", "`"} {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("connConfig() = %v, which holds %q", err, leak)
				}
			}
		})
	}
	// The flag gives the name of the database as well.
	if _, err := (Options{Database: "app"}).connConfig(); err != nil {
		t.Errorf("connConfig() with --dbname = %v", err)
	}
}

// Of the attempts of one connection, those that say why it failed remain,
// each once: a refusal of TLS that the attempt without TLS to the same
// address followed is not the cause, but a refusal of TLS by one host before
// an attempt to another host is. A refused password, when none was given,
// says so on its own line.
func TestAttemptCauses(t *testing.T) {
	refused := errors.New("127.0.0.1:5432 (127.0.0.1): tls error: server refused TLS connection")
	refused2 := errors.New("10.0.0.2:5432 (db2.example.test): tls error: server refused TLS connection")
	pgErr := &pgconn.PgError{Routine: serverRoutine, Severity: "FATAL", Code: invalidPassword, Message: `password authentication failed for user "app"`}
	password := fmt.Errorf("127.0.0.1:5432 (127.0.0.1): failed SASL auth: %w", pgErr)
	dial := errors.New("127.0.0.1:1 (127.0.0.1): dial error: dial tcp 127.0.0.1:1: connect: connection refused")
	dialSame := errors.New("127.0.0.1:5432 (127.0.0.1): dial error: dial tcp 127.0.0.1:5432: connect: connection refused")
	refusedV6 := errors.New("[::1]:5432 (127.0.0.1): tls error: server refused TLS connection")
	passwordV6 := fmt.Errorf("[::1]:5432 (127.0.0.1): failed SASL auth: %w", pgErr)
	tests := []struct {
		name     string
		attempts []error
		password bool
		plain    bool
		want     []string
	}{
		{"a refusal of TLS before the cause", []error{refused, password}, true, true, []string{password.Error()}},
		{"the same cause twice", []error{dial, dial}, true, true, []string{dial.Error()}},
		{"a refusal of TLS alone, as with sslmode require", []error{refused}, true, false, []string{refused.Error()}},
		{"two hosts", []error{dial, password}, true, true, []string{dial.Error(), password.Error()}},
		{"two hosts with sslmode require", []error{refused2, refused}, true, false, []string{refused2.Error(), refused.Error()}},
		{"a refusal of TLS by another host, with sslmode prefer", []error{refused2, password}, true, true, []string{refused2.Error(), password.Error()}},
		{"two addresses of one host, and the retry without TLS", []error{refusedV6, refused, passwordV6}, true, true, []string{passwordV6.Error()}},
		{"a refusal of TLS before a dial error, with sslmode require", []error{refused, dialSame}, true, false, []string{refused.Error(), dialSame.Error()}},
		{"no password given", []error{refused, password}, false, true, []string{password.Error() + ": " + missingPassword}},
		{"no password given, and another host", []error{dial, password}, false, true, []string{dial.Error(), password.Error() + ": " + missingPassword}},
	}
	for _, tt := range tests {
		given := func(string) bool { return tt.password }
		if got := attemptCauses(tt.attempts, given, tt.plain); !slices.Equal(got, tt.want) {
			t.Errorf("%s: attemptCauses =\n%q\nwant\n%q", tt.name, got, tt.want)
		}
	}

	// Each host of a list has a password of its own (ADR-0060): of two hosts
	// whose passwords the servers refuse, only the one that had none says
	// that no password was given.
	other := fmt.Errorf("10.0.0.2:5432 (db2.example.test): failed SASL auth: %w", pgErr)
	given := func(attempt string) bool { return attemptHost(attempt) == "db2.example.test" }
	got := attemptCauses([]error{other, password}, given, true)
	if want := []string{other.Error(), password.Error() + ": " + missingPassword}; !slices.Equal(got, want) {
		t.Errorf("attemptCauses of two hosts, one with a password =\n%q\nwant\n%q", got, want)
	}

	// The driver may wrap all attempts in a message of its own, which then
	// stands before each of them.
	wrapped := fmt.Errorf("hostname resolving error: %w", errors.Join(errors.New("lookup a.test: no such host"), errors.New("lookup b.test: no such host")))
	got = attemptCauses(attemptsOf(wrapped), func(string) bool { return true }, true)
	want := []string{"hostname resolving error: lookup a.test: no such host", "hostname resolving error: lookup b.test: no such host"}
	if !slices.Equal(got, want) {
		t.Errorf("attempts of a wrapped error = %q, want %q", got, want)
	}
}

// A connection to a port where nothing listens fails with a line that names
// the database and the user, and one line for the attempt, though sslmode
// prefer tries it twice.
func TestConnectErrorOfAPortWithoutAServer(t *testing.T) {
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgx.ParseConfig("host=127.0.0.1 port=" + port + " user=app dbname=app sslmode=prefer connect_timeout=5")
	if err != nil {
		t.Fatal(err)
	}
	_, err = ConnectConfig(t.Context(), cfg, Options{})
	want := "cannot connect to database \"app\" as user \"app\":\n  127.0.0.1:" + port + " (127.0.0.1): dial error: "
	if err == nil || !strings.HasPrefix(err.Error(), want) || strings.Count(err.Error(), "\n") != 1 {
		t.Errorf("ConnectConfig() = %v, want two lines that start with %s", err, want)
	}
	var connectErr *pgconn.ConnectError
	if !errors.As(err, &connectErr) {
		t.Errorf("ConnectConfig() = %v, which lost the error of the driver", err)
	}
}

// silentServer listens on an address of TCP that accepts connections and
// never answers, and returns its port.
func silentServer(t *testing.T) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		var held []net.Conn
		defer func() {
			for _, c := range held {
				_ = c.Close()
			}
		}()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			held = append(held, c)
		}
	}()
	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// An attempt that the connect timeout ended after the connection was made
// says so, with the time and the settings that gave it, as the environment
// tells them: PGCONNECT_TIMEOUT, or the service, which wins over it. With
// sslmode prefer, the default, the attempt with TLS uses up the time that it
// shares with the attempt without TLS to the same address, which then has
// none, and says so. The test sets the environment, so it does not run in
// parallel.
func TestConnectErrorOfATimeout(t *testing.T) {
	port := silentServer(t)
	services := filepath.Join(t.TempDir(), "services")
	service := "[deploy]\nhost=127.0.0.1\nport=" + port + "\nuser=app\ndbname=app\nsslmode=disable\nconnect_timeout=1\n"
	if err := os.WriteFile(services, []byte(service), 0o600); err != nil {
		t.Fatal(err)
	}
	start := "cannot connect to database \"app\" as user \"app\":\n  127.0.0.1:" + port + " (127.0.0.1): failed to receive message: timeout: context deadline exceeded: " +
		"a connection was made, but the server did not finish the start of the session within 1s, the time that "
	check := " allows: check that this host and port are those of the server, that the server, or a connection pooler in front of it, " +
		"is not too busy to take a new connection, and that its authentication answers, or allow more time with "
	for _, tt := range []struct {
		name                 string
		service, environment string
		opts                 Options
		want                 string
	}{
		{
			name: "PGCONNECT_TIMEOUT",
			opts: Options{settings: map[string]string{"host": "127.0.0.1", "port": port, "user": "app", "dbname": "app", "sslmode": "disable", "connect_timeout": "1"}},
			want: start + "PGCONNECT_TIMEOUT" + check + "PGCONNECT_TIMEOUT",
		},
		{
			name: "sslmode prefer",
			opts: Options{settings: map[string]string{"host": "127.0.0.1", "port": port, "user": "app", "dbname": "app", "sslmode": "prefer", "connect_timeout": "1"}},
			want: "cannot connect to database \"app\" as user \"app\":\n  127.0.0.1:" + port + " (127.0.0.1): tls error: timeout: context deadline exceeded: " +
				"a connection was made, but the server did not finish the start of the session within 1s, the time that PGCONNECT_TIMEOUT" + check + "PGCONNECT_TIMEOUT\n" +
				"  127.0.0.1:" + port + " (127.0.0.1): dial error: timeout: context deadline exceeded: " +
				"the attempts to this address share the 1s that PGCONNECT_TIMEOUT allows, and an earlier attempt to this address used them up, so this one had no time left",
		},
		{
			name: "the service", service: "deploy", environment: "5",
			want: start + `connect_timeout of service "deploy"` + check + `connect_timeout in service "deploy"`,
		},
		{
			name: "either", service: "deploy", environment: "1",
			want: start + `PGCONNECT_TIMEOUT, or connect_timeout of service "deploy", which wins over it,` + check +
				`connect_timeout in service "deploy", or with PGCONNECT_TIMEOUT if the service sets none`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PGSERVICEFILE", services)
			t.Setenv("PGSERVICE", tt.service)
			t.Setenv("PGCONNECT_TIMEOUT", tt.environment)
			_, err := Connect(t.Context(), tt.opts)
			if err == nil || err.Error() != tt.want {
				t.Errorf("Connect() =\n%v\nwant\n%s", err, tt.want)
			}
		})
	}
}

// The second session of an apply bounds its connection itself, and its
// error says so (readNewestSchema): its attempt names no setting. So does a
// connection without a connect timeout.
func TestConnectErrorOfATimeoutWithoutTheSettings(t *testing.T) {
	t.Parallel()
	port := silentServer(t)
	cfg, err := pgx.ParseConfig("host=127.0.0.1 port=" + port + " user=app dbname=app sslmode=disable connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = ConnectConfig(t.Context(), cfg, Options{newest: true})
	want := "cannot connect to database \"app\" as user \"app\":\n  127.0.0.1:" + port + " (127.0.0.1): failed to receive message: timeout: context deadline exceeded"
	if err == nil || err.Error() != want {
		t.Errorf("ConnectConfig() =\n%v\nwant\n%s", err, want)
	}
}

// The driver says "dial error" for an attempt that did not reach the
// server, and names the step that it waited for after it.
func TestTimeoutText(t *testing.T) {
	t.Parallel()
	source := timeoutSource{gave: "PGCONNECT_TIMEOUT", more: "allow more time with PGCONNECT_TIMEOUT"}
	line := "192.0.2.1:5432 (192.0.2.1): dial error: timeout: context deadline exceeded"
	want := ": the attempt to reach the server did not end within 3s, the time that PGCONNECT_TIMEOUT allows: " +
		"check that the server runs at this host and port, and that the network lets kortopi reach it, or allow more time with PGCONNECT_TIMEOUT"
	if got := source.text(3*time.Second, line, false); got != want {
		t.Errorf("text(%q) =\n%s\nwant\n%s", line, got, want)
	}
	line = "192.0.2.1:5432 (192.0.2.1): tls error: timeout: context deadline exceeded"
	if got := source.text(3*time.Second, line, false); !strings.HasPrefix(got, ": a connection was made, but the server did not finish the start of the session within 3s") {
		t.Errorf("text(%q) = %s", line, got)
	}
	if got := (timeoutSource{}).text(3*time.Second, line, false); got != "" {
		t.Errorf("text without the settings = %q", got)
	}
	if got := source.text(0, line, false); got != "" {
		t.Errorf("text without a timeout = %q", got)
	}
}

// lateContext is a context whose deadline has passed and whose Done is not
// closed yet, as for a dial that the poller of Go ended at the deadline
// before the timer of the context fired.
type lateContext struct {
	context.Context
	deadline time.Time
}

func (c lateContext) Deadline() (time.Time, bool) { return c.deadline, true }
func (lateContext) Done() <-chan struct{}         { return nil }
func (lateContext) Err() error                    { return nil }

// Only the deadline of the context of an attempt is its connect timeout,
// and another timeout, as that of the system for a TCP connect, is not one.
// A dial that the poller ended at the deadline, with "i/o timeout", before
// the context said that its deadline passed, gets the error of the deadline
// (deadlineError): Go's dialer gives it by itself only once the context
// says so, or when the deadline had passed before the dial began.
func TestConnectTimedOut(t *testing.T) {
	t.Parallel()
	if !connectTimedOut(fmt.Errorf("dial error: %w", context.DeadlineExceeded)) {
		t.Error("connectTimedOut(the deadline of the context) = false")
	}
	if connectTimedOut(fmt.Errorf("dial error: %w", &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded})) {
		t.Error("connectTimedOut(a timeout of the system) = true")
	}
	poller := &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}
	late := lateContext{Context: t.Context(), deadline: time.Now().Add(-time.Millisecond)}
	if errors.Is(poller, context.DeadlineExceeded) || !errors.Is(deadlineError(late, poller), context.DeadlineExceeded) {
		t.Errorf("deadlineError(the deadline of the poller) = %v, want the deadline of the context", deadlineError(late, poller))
	}
	if early := (lateContext{Context: t.Context(), deadline: time.Now().Add(time.Minute)}); !errors.Is(deadlineError(early, poller), os.ErrDeadlineExceeded) ||
		errors.Is(deadlineError(early, poller), context.DeadlineExceeded) {
		t.Errorf("deadlineError(a timeout before the deadline) = %v, want it as it is", deadlineError(early, poller))
	}
	dial := (&guard{}).dial(time.Minute)
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := dial(expired, "tcp", "127.0.0.1:1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("dial after the deadline = %v, want the deadline of the context", err)
	}
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().String()
	_ = l.Close()
	open, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if _, err := dial(open, "tcp", closed); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("dial to a closed port = %v, want its own error", err)
	}
}

func TestTemporaryError(t *testing.T) {
	for _, tt := range []struct {
		apply bool
		needs string
	}{{false, "a plan"}, {true, "an apply"}} {
		s := &Session{databaseName: "app", apply: tt.apply}
		err := s.temporaryError("the transaction is read-only")
		if !errors.Is(err, ErrTemporaryTables) {
			t.Errorf("%v is not ErrTemporaryTables", err)
		}
		want := `cannot create temporary tables in database "app", because the transaction is read-only: ` +
			tt.needs + ` needs a session that can write, on the primary, with the TEMPORARY privilege on the database`
		if err.Error() != want {
			t.Errorf("temporaryError = %s, want %s", err, want)
		}
	}
	if s := (&Session{apply: true}); s.work() != "apply" || (&Session{}).work() != "plan" {
		t.Error("work")
	}
}

// A role that may not use the schema of a table learns both ways out: the
// privileges, or, for a plan and an apply, --schema, which narrows the run
// to the schemas of the role, as with one role for each schema.
func TestCheckPrivilegesWithoutUsage(t *testing.T) {
	table := declaration.TableName{Schema: "notification", Name: "mail_templates"}
	meta := &tableMeta{name: table, exists: true}
	for _, tt := range []struct {
		s    *Session
		want string
	}{
		{&Session{role: "facility_owner"}, `a plan needs USAGE on schema "notification" and SELECT on table notification.mail_templates, ` +
			`and the role "facility_owner" lacks USAGE on the schema: grant the role USAGE on the schema and SELECT on the table, ` +
			`or narrow the plan with --schema to the schemas that the role may use`},
		{&Session{role: "facility_owner", apply: true}, `an apply needs USAGE on schema "notification" and SELECT on table notification.mail_templates, ` +
			`and the role "facility_owner" lacks USAGE on the schema: grant the role USAGE on the schema and SELECT on the table, ` +
			`or narrow the apply with --schema to the schemas that the role may use`},
		{&Session{role: "reader", export: true}, `an export needs USAGE on schema "notification" and SELECT on table notification.mail_templates, ` +
			`and the role "reader" lacks USAGE on the schema: grant the role USAGE on the schema and SELECT on the table, ` +
			`or leave the tables of the schema out of the export`},
	} {
		if err := tt.s.checkPrivileges(meta, table, []string{"event_type"}); err == nil || err.Error() != tt.want {
			t.Errorf("checkPrivileges() = %v, want\n%s", err, tt.want)
		}
	}
}

func TestRepeated(t *testing.T) {
	if name, ok := repeated([]string{"a", "b", "a"}); !ok || name != "a" {
		t.Errorf("repeated = %q, %v", name, ok)
	}
	if _, ok := repeated([]string{"a", "b"}); ok {
		t.Error("repeated found a name twice in a, b")
	}
	if plural(1, "row", "rows") != "row" || plural(2, "row", "rows") != "rows" {
		t.Error("plural")
	}
}
