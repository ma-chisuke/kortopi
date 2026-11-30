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
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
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
// names, in the order of the attempts of the driver, as host=password, or
// nil when every host keeps the password that the driver found.
func passwordsOf(t *testing.T, o Options) []string {
	t.Helper()
	cfg, p, err := o.readConnection(hostPlatform())
	if err != nil {
		t.Fatal(err)
	}
	if p == nil {
		return nil
	}
	var got []string
	for _, h := range append([]*pgconn.FallbackConfig{{Host: cfg.Host, Port: cfg.Port}}, cfg.Fallbacks...) {
		got = append(got, h.Host+":"+strconv.Itoa(int(h.Port))+"="+p.of(h.Host, h.Port))
	}
	return got
}

// isolatedEnvironment hides the variables of libpq and the home directory of
// this machine from a test, which does not run in parallel with other tests,
// so that only what the test sets is read. It returns a directory for the
// files of the test.
func isolatedEnvironment(t *testing.T) string {
	t.Helper()
	clearLibpqEnvironment(t)
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("APPDATA", dir)
	return dir
}

// Each host of a list, and each port, gets the password of its own line of
// the password file, from the environment, from a service that names
// several hosts, or from the settings, with the precedence of the driver. A
// password that the settings give goes to every host. It sets the
// environment, so it does not run in parallel with other tests.
func TestHostPasswords(t *testing.T) {
	dir := isolatedEnvironment(t)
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
	// A service file that kortopi cannot read leaves every host the
	// password of the driver, which stops on it.
	t.Setenv("PGSERVICEFILE", filepath.Join(dir, "missing"))
	if s, err := readService(nil, hostPlatform()); err != nil || s.unread == nil {
		t.Errorf("readService() of a missing file = %+v, %v, want it unread", s, err)
	} else if p := (Options{}).hostPasswords(&pgx.ConnConfig{}, s, hostPlatform()); p != nil {
		t.Errorf("hostPasswords() of a missing service file = %+v, want the password of the driver", p)
	}
	t.Setenv("PGSERVICEFILE", "")
	t.Setenv("PGSERVICE", "")
	t.Setenv("PGPASSWORD", "")

	// The service file of the home directory is the default.
	write(".pg_service.conf", "[home]\nhost=db2\nport=5433\npassfile="+passfile+"\n")
	t.Setenv("PGSERVICE", "home")
	if got, want := passwordsOf(t, Options{}), []string{"db2:5433=two"}; !slices.Equal(got, want) {
		t.Errorf("from the service file of the home directory: %q, want %q", got, want)
	}
	t.Setenv("PGSERVICE", "")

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

	// A password file that kortopi cannot stat or read, as one that is gone
	// since the driver read it, and a directory, which is no regular file,
	// leave every host the password of the driver.
	t.Setenv("PGPASSFILE", filepath.Join(dir, "missing"))
	t.Setenv("PGHOST", "db1,db2")
	t.Setenv("PGPORT", "5432,5433")
	if got := passwordsOf(t, Options{}); got != nil {
		t.Errorf("without a password file: %q, want the password of the driver", got)
	}
	t.Setenv("PGPASSFILE", dir)
	if got := passwordsOf(t, Options{}); got != nil {
		t.Errorf("with a directory for the password file: %q, want the password of the driver", got)
	}
	unreadable := write("unreadable", "db1:*:*:*:one\n")
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGPASSFILE", unreadable)
	if _, err := os.ReadFile(filepath.Clean(unreadable)); err != nil {
		if got := passwordsOf(t, Options{}); got != nil {
			t.Errorf("with a password file that cannot be read: %q, want the password of the driver", got)
		}
	}
	// A service file that is not a regular file, here a directory, stops
	// the run before the driver reads it (ADR-0062).
	t.Setenv("PGPASSFILE", passfile)
	t.Setenv("PGSERVICE", "two")
	t.Setenv("PGSERVICEFILE", dir)
	if _, err := readService(nil, hostPlatform()); err == nil || !strings.Contains(err.Error(), "is not a regular file") {
		t.Errorf("readService() of a directory = %v, want the error of a file that is not a regular file", err)
	}
	t.Setenv("PGSERVICEFILE", "")
	t.Setenv("PGSERVICE", "")
}

// The driver takes its default files on Windows from APPDATA, and the
// service file from the home directory when APPDATA is not set or holds
// none; elsewhere from the home directory.
func TestDefaultFiles(t *testing.T) {
	t.Parallel()

	appData, home := filepath.Join("C:", "AppData"), filepath.Join("C:", "Users", "alice")
	appFiles := libpqFiles{passfile: filepath.Join(appData, "postgresql", "pgpass.conf"), servicefile: filepath.Join(appData, "postgresql", ".pg_service.conf")}
	homeService := filepath.Join(home, ".pg_service.conf")
	exists := func(files ...string) func(string) bool {
		return func(path string) bool { return slices.Contains(files, path) }
	}
	tests := []struct {
		name                string
		goos, appData, home string
		exists              func(string) bool
		want                libpqFiles
	}{
		{"unix", "linux", appData, home, exists(), libpqFiles{passfile: filepath.Join(home, ".pgpass"), servicefile: homeService}},
		{"unix without a home", "darwin", "", "", exists(), libpqFiles{}},
		{"windows, both service files", "windows", appData, home, exists(appFiles.servicefile, homeService), appFiles},
		{"windows, the service file of APPDATA alone", "windows", appData, home, exists(appFiles.servicefile), appFiles},
		{"windows, the service file of the home directory alone", "windows", appData, home, exists(homeService), libpqFiles{passfile: appFiles.passfile, servicefile: homeService}},
		{"windows, no service file", "windows", appData, home, exists(), appFiles},
		{"windows without APPDATA", "windows", "", home, exists(), libpqFiles{servicefile: homeService}},
		{"windows without either", "windows", "", "", exists(), libpqFiles{}},
	}
	for _, tt := range tests {
		if got := defaultFiles(tt.goos, tt.appData, tt.home, tt.exists); got != tt.want {
			t.Errorf("%s: defaultFiles() = %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

// fakeServer is a server of the protocol of PostgreSQL that asks each
// connection for its password in clear text and records it. Then it refuses
// the connection with an error that lets the driver try the next host, or,
// for the modes that let it in, answers the query of target_session_attrs.
type fakeServer struct {
	l net.Listener
	// mode returns what the server does with its nth connection that sent a
	// password, from 0.
	mode func(n int) fakeMode

	mu        sync.Mutex
	passwords []string
	cancels   int
}

// fakeMode is what a fake server does with a connection after its password.
type fakeMode int

const (
	// refuse ends the connection with an error that is not about the
	// password, as a server that is starting up does.
	refuse fakeMode = iota
	// primary lets the connection in, and is no standby and writable.
	primary
	// hang lets the connection in, and never answers its query.
	hang
)

// newFakeServer starts a fake server on network and address, which it closes
// when the test ends.
func newFakeServer(t *testing.T, network, address string, mode func(n int) fakeMode) *fakeServer {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), network, address)
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeServer{l: l, mode: mode}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

// port returns the port of a server of TCP.
func (s *fakeServer) port() string {
	_, port, _ := net.SplitHostPort(s.l.Addr().String())
	return port
}

// got returns the passwords that the connections sent, and the number of
// cancel requests.
func (s *fakeServer) got() ([]string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.passwords), s.cancels
}

func (s *fakeServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	b := pgproto3.NewBackend(conn, conn)
	for {
		msg, err := b.ReceiveStartupMessage()
		if err != nil {
			return
		}
		switch msg.(type) {
		case *pgproto3.SSLRequest, *pgproto3.GSSEncRequest:
			if _, err := conn.Write([]byte{'N'}); err != nil {
				return
			}
			continue
		case *pgproto3.CancelRequest:
			s.mu.Lock()
			s.cancels++
			s.mu.Unlock()
			return
		}
		break
	}
	b.Send(&pgproto3.AuthenticationCleartextPassword{})
	if b.Flush() != nil || b.SetAuthType(pgproto3.AuthTypeCleartextPassword) != nil {
		return
	}
	msg, err := b.Receive()
	password, ok := msg.(*pgproto3.PasswordMessage)
	if err != nil || !ok {
		return
	}
	s.mu.Lock()
	n := len(s.passwords)
	s.passwords = append(s.passwords, password.Password)
	s.mu.Unlock()
	mode := s.mode(n)
	if mode == refuse {
		b.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: "57P03", Message: "the database system is starting up"})
		_ = b.Flush()
		return
	}
	b.Send(&pgproto3.AuthenticationOk{})
	b.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}})
	b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if b.Flush() != nil {
		return
	}
	for {
		msg, err := b.Receive()
		if err != nil {
			return
		}
		query, ok := msg.(*pgproto3.Query)
		if !ok {
			return
		}
		if mode == hang {
			continue
		}
		// pg_is_in_recovery is false, and transaction_read_only off.
		value := "f"
		if strings.Contains(query.String, "transaction_read_only") {
			value = "off"
		}
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("x"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1}}})
		b.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(value)}})
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		if b.Flush() != nil {
			return
		}
	}
}

// Each attempt of the driver sends the password of its host, with the
// driver itself dialing fake servers that record what each connection sent:
// hosts of several addresses, with sslmode prefer and allow, a failed
// lookup, an address as a host, two hosts of one address, the attempt again
// of a server that is not of the preferred kind, a socket, one host twice
// with two ports, and a cancel request during the check of
// target_session_attrs, which is no attempt. Two cases more call the
// functions of the configuration directly: a dial that kortopi cannot place,
// and one password for every host. It sets the environment, so it does not
// run in parallel with other tests.
func TestHostAttemptsThroughTheDriver(t *testing.T) {
	isolatedEnvironment(t)
	always := func(m fakeMode) func(int) fakeMode { return func(int) fakeMode { return m } }
	a1 := newFakeServer(t, "tcp", "127.0.0.1:0", always(refuse))
	a2 := newFakeServer(t, "tcp", "127.0.0.1:0", always(refuse))
	b1 := newFakeServer(t, "tcp", "127.0.0.1:0", always(refuse))
	sockets, err := os.MkdirTemp("", "kt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockets) })
	sock := newFakeServer(t, "unix", filepath.Join(sockets, ".s.PGSQL."+b1.port()), always(refuse))
	addresses := map[string][]string{
		"a": {"127.0.0.1:" + a1.port(), "127.0.0.1:" + a2.port()},
		"b": {"127.0.0.1:" + b1.port()},
		"c": {"127.0.0.1:" + a1.port()},
		"h": {"127.0.0.1"},
	}
	lookup := func(_ context.Context, host string) ([]string, error) {
		// The resolver of the driver gives an address for itself, as the
		// default one does.
		if net.ParseIP(host) != nil {
			return []string{host}, nil
		}
		if addrs, ok := addresses[host]; ok {
			return addrs, nil
		}
		return nil, errors.New("no such host")
	}
	passfile := []byte("a:*:app:alice:pa\nb:*:app:alice:pb\nc:*:app:alice:pc\n" + sockets + ":*:app:alice:psock\n" +
		"h:" + a1.port() + ":app:alice:ph1\nh:" + b1.port() + ":app:alice:ph2\nlocalhost:*:app:alice:plocal\n127.0.0.1:" + a2.port() + ":app:alice:pliteral\n")
	connect := func(t *testing.T, settings string) (*hostAttempts, error) {
		t.Helper()
		cfg, err := pgx.ParseConfig(settings + " user=alice dbname=app passfile=/nonexistent connect_timeout=5")
		if err != nil {
			t.Fatal(err)
		}
		cfg.LookupFunc = lookup
		a := (&hostPasswords{file: passfile, database: "app", user: "alice"}).attempts(cfg)
		conn, err := pgconn.ConnectConfig(attemptsContext(t.Context(), a), &cfg.Config)
		a.finish()
		if err == nil {
			_ = conn.Close(context.Background())
		}
		return a, err
	}
	check := func(t *testing.T, s *fakeServer, want ...string) {
		t.Helper()
		if got, _ := s.got(); !slices.Equal(got, want) {
			t.Errorf("passwords sent to %s: %q, want %q", s.l.Addr(), got, want)
		}
	}
	reset := func(servers ...*fakeServer) {
		for _, s := range servers {
			s.mu.Lock()
			s.passwords, s.cancels = nil, 0
			s.mu.Unlock()
		}
	}
	all := []*fakeServer{a1, a2, b1, sock}

	t.Run("several addresses with sslmode prefer", func(t *testing.T) {
		reset(all...)
		// The attempts with TLS end at the refusal of TLS, before the
		// password: only those without TLS send one.
		a, err := connect(t, "host=a,b sslmode=prefer")
		if err == nil {
			t.Fatal("connected to servers that refuse")
		}
		check(t, a1, "pa")
		check(t, a2, "pa")
		check(t, b1, "pb")
		if !a.given("127.0.0.1:"+b1.port()+" (b): failed to connect") || a.given("127.0.0.1:1 (b): dial error") {
			t.Errorf("given() does not tell the attempts that sent a password")
		}
	})
	t.Run("sslmode allow", func(t *testing.T) {
		reset(all...)
		if _, err := connect(t, "host=a,b sslmode=allow"); err == nil {
			t.Fatal("connected to servers that refuse")
		}
		check(t, a1, "pa")
		check(t, a2, "pa")
		check(t, b1, "pb")
	})
	t.Run("a failed lookup, an address as a host, and two hosts of one address", func(t *testing.T) {
		reset(all...)
		// The address is looked up too, and takes the line of the address.
		if _, err := connect(t, "host=nowhere,127.0.0.1,a,c port="+a2.port()+" sslmode=disable"); err == nil {
			t.Fatal("connected to servers that refuse")
		}
		check(t, a1, "pa", "pc")
		check(t, a2, "pliteral", "pa")
	})
	t.Run("a socket, and one host twice with two ports", func(t *testing.T) {
		reset(all...)
		if _, err := connect(t, "host="+sockets+",h,h port="+b1.port()+","+a1.port()+","+b1.port()+" sslmode=disable"); err == nil {
			t.Fatal("connected to servers that refuse")
		}
		check(t, sock, "psock")
		check(t, a1, "ph1")
		check(t, b1, "ph2")
	})
	t.Run("the attempt again of prefer-standby", func(t *testing.T) {
		p1 := newFakeServer(t, "tcp", "127.0.0.1:0", always(primary))
		p2 := newFakeServer(t, "tcp", "127.0.0.1:0", always(primary))
		addresses["p1"], addresses["p2"] = []string{"127.0.0.1:" + p1.port()}, []string{"127.0.0.1:" + p2.port()}
		passfile = append(passfile, "p1:*:app:alice:pp1\np2:*:app:alice:pp2\n"...)
		// Neither is a standby, so the driver connects again to the last
		// one, with its password.
		a, err := connect(t, "host=p1,p2 sslmode=disable target_session_attrs=prefer-standby")
		if err != nil {
			t.Fatal(err)
		}
		check(t, p1, "pp1")
		check(t, p2, "pp2", "pp2")
		if got := a.connected(); got != "pp2" {
			t.Errorf("connected() = %q, want the password of p2", got)
		}
	})
	t.Run("a cancel request", func(t *testing.T) {
		// x and y have one address. The check of read-write on x hangs,
		// and the watcher of kortopi sends a cancel request there when the
		// connect timeout ends the attempt, and the driver another as it closes
		// the connection, while z dials; y then connects to the same server
		// with its own password.
		shared := newFakeServer(t, "tcp", "127.0.0.1:0", func(n int) fakeMode {
			if n == 0 {
				return hang
			}
			return primary
		})
		addresses["x"], addresses["y"], addresses["z"] = []string{"127.0.0.1:" + shared.port()}, []string{"127.0.0.1:" + shared.port()}, []string{"127.0.0.1:" + b1.port()}
		passfile = append(passfile, "x:*:app:alice:px\ny:*:app:alice:py\nz:*:app:alice:pz\n"...)
		reset(b1)
		g := &guard{wait: 100 * time.Millisecond}
		cfg, err := pgx.ParseConfig("host=x,z,y user=alice dbname=app passfile=/nonexistent sslmode=disable target_session_attrs=read-write connect_timeout=1")
		if err != nil {
			t.Fatal(err)
		}
		cfg.LookupFunc = lookup
		cfg.DialFunc = g.dial(cfg.ConnectTimeout)
		cfg.BuildContextWatcherHandler = g.handler
		a := (&hostPasswords{file: passfile, database: "app", user: "alice"}).attempts(cfg)
		conn, err := pgconn.ConnectConfig(attemptsContext(t.Context(), a), &cfg.Config)
		a.finish()
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Close(context.Background())
		check(t, shared, "px", "py")
		check(t, b1, "pz")
		if _, cancels := shared.got(); cancels == 0 {
			t.Errorf("cancel requests = %d, want those of the watcher of kortopi and of the close of the driver", cancels)
		}
		if got := a.connected(); got != "py" {
			t.Errorf("connected() = %q, want the password of y", got)
		}
	})
	t.Run("a dial that kortopi cannot place", func(t *testing.T) {
		cfg, err := pgx.ParseConfig("host=a,b user=alice dbname=app passfile=/nonexistent sslmode=disable")
		if err != nil {
			t.Fatal(err)
		}
		cfg.LookupFunc = lookup
		cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("no server") }
		a := (&hostPasswords{file: passfile, database: "app", user: "alice"}).attempts(cfg)
		for _, host := range []string{"a", "b"} {
			if _, err := cfg.LookupFunc(t.Context(), host); err != nil {
				t.Fatal(err)
			}
		}
		connectCtx := attemptsContext(t.Context(), a)
		_, _ = cfg.DialFunc(connectCtx, "tcp", "10.9.9.9:5432")
		config := &pgconn.Config{Password: "stale"}
		if _, err := cfg.AfterNetConnect(connectCtx, config, nil); err != nil || config.Password != "" {
			t.Errorf("the password of an attempt that no host has = %q, %v, want none", config.Password, err)
		}
		if a.given("10.9.9.9:5432 (a): failed SASL auth") {
			t.Errorf("given() of an attempt that sent no password = true")
		}
		// A dial with a context of its own, as of a cancel request, is no
		// attempt: the next attempt is still that of a.
		_, _ = cfg.DialFunc(t.Context(), "tcp", "127.0.0.1:"+a1.port())
		_, _ = cfg.DialFunc(connectCtx, "tcp", "127.0.0.1:"+a1.port())
		if _, err := cfg.AfterNetConnect(connectCtx, config, nil); err != nil || config.Password != "pa" {
			t.Errorf("the password of the attempt after a cancel request = %q, %v, want that of a", config.Password, err)
		}
	})
	t.Run("one password for every host", func(t *testing.T) {
		cfg, err := pgx.ParseConfig("host=a,b user=alice dbname=app passfile=/nonexistent sslmode=disable")
		if err != nil {
			t.Fatal(err)
		}
		(&hostPasswords{given: "secret"}).attempts(cfg)
		if cfg.Password != "secret" || cfg.AfterNetConnect != nil {
			t.Errorf("with one password for every host: password %q, AfterNetConnect set %v", cfg.Password, cfg.AfterNetConnect != nil)
		}
	})
}
