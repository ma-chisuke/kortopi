//go:build integration

package postgres

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/postgres/pgtest"
)

// countingProxy forwards each connection that it accepts to a server, and
// counts them, so that a test sees whether a run sent anything.
type countingProxy struct {
	port     string
	accepted atomic.Int64
	// addresses gets the address of the client of each connection, in the
	// order in which the proxy accepts them.
	addresses chan string
}

// startProxy starts a proxy on an address of the loopback to target, the
// address of a server, until the test ends. It counts a connection before
// it forwards anything of it, so a run has been counted by the time it ends.
func startProxy(t *testing.T, target string) *countingProxy {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	p := &countingProxy{port: port, addresses: make(chan string, 64)}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.accepted.Add(1)
			p.addresses <- c.RemoteAddr().String()
			go forward(c, target)
		}
	}()
	return p
}

// connectionsBefore makes a connection of its own to the proxy, and returns
// how many connections the proxy accepted before it. The proxy accepts them
// in the order in which they came, so a connection of a run that ended came
// before.
func (p *countingProxy) connectionsBefore(t *testing.T) int {
	t.Helper()
	c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", net.JoinHostPort("127.0.0.1", p.port))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	mine := c.LocalAddr().String()
	for n := 0; ; n++ {
		select {
		case a := <-p.addresses:
			if a == mine {
				return n
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the proxy did not accept the connection of the test")
		}
	}
}

// startImpostor starts a server on the loopback that answers the request for
// TLS of the protocol of PostgreSQL, and presents cert and key in the
// handshake, until the test ends. It returns its address.
func startImpostor(t *testing.T, cert, key []byte) string {
	t.Helper()
	pair, err := tls.X509KeyPair(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				request := make([]byte, 8)
				if _, err := io.ReadFull(c, request); err != nil {
					return
				}
				if _, err := c.Write([]byte("S")); err != nil {
					return
				}
				_ = tls.Server(c, &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}).HandshakeContext(context.Background())
			}()
		}
	}()
	return ln.Addr().String()
}

// forward copies the bytes of c to a new connection to target and back,
// until either side closes.
func forward(c net.Conn, target string) {
	defer func() { _ = c.Close() }()
	s, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", target)
	if err != nil {
		return
	}
	defer func() { _ = s.Close() }()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(s, c); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, s); done <- struct{}{} }()
	<-done
}

// The settings of TLS against a server with TLS of each version whose
// certificate an authority of the test signs for the name db.kortopi.test,
// as libpq 16 to 18 decides them (ADR-0062). The connections go by name, which the test
// resolves to a proxy in front of the server, which counts them: a
// connection that the settings refuse sends nothing. The test gives kortopi
// a home directory of its own and sets the environment, so it does not run
// in parallel.
func TestTLS(t *testing.T) {
	home := isolateHome(t)
	servers := pgtest.Servers()
	authority := pgtest.NewAuthority(t, "kortopi test authority")
	other := pgtest.NewAuthority(t, "another authority")
	cert, key := authority.Issue(t, "db.kortopi.test")
	// A service that sets sslmode twice, which libpq and the driver would
	// read differently, and a service file that is not a regular file.
	repeated := filepath.Join(home, "repeated")
	writeFile(t, repeated, []byte("[deploy]\nsslmode=verify-full\nsslmode=disable\n"))
	for _, base := range servers {
		t.Run(base.Name, func(t *testing.T) {
			srv := base.StartTLS(t, cert, key)
			db := testDB{srv.Database(t)}
			db.Exec(t, schemaCheckSchema)
			pool := x509.NewCertPool()
			pool.AppendCertsFromPEM(authority.PEM)

			// connect connects to the database through a new proxy, by host, with
			// the settings of TLS of ssl, and returns the session, which the test
			// closes, and the connections that the proxy saw.
			connect := func(t *testing.T, host string, ssl map[string]string, opts Options) (*Session, *countingProxy, error) {
				t.Helper()
				proxy := startProxy(t, net.JoinHostPort(db.Config.Host, strconv.Itoa(int(db.Config.Port))))
				opts.settings = map[string]string{
					"host": host, "port": proxy.port, "user": db.Config.User, "password": db.Config.Password, "dbname": db.Name, "connect_timeout": "10",
				}
				for k, v := range ssl {
					opts.settings[k] = v
				}
				cfg, err := opts.connConfig()
				if err != nil {
					return nil, proxy, err
				}
				cfg.LookupFunc = func(context.Context, string) ([]string, error) { return []string{"127.0.0.1"}, nil }
				s, err := ConnectConfig(runContext(t), cfg, opts)
				if err == nil {
					t.Cleanup(func() { _ = s.Close(context.Background()) })
				}
				return s, proxy, err
			}
			// overTLS fails the test unless the session runs over TLS.
			overTLS := func(t *testing.T, s *Session) {
				t.Helper()
				var ssl bool
				if err := s.tx.QueryRow(t.Context(), "SELECT ssl FROM pg_catalog.pg_stat_ssl WHERE pid = pg_catalog.pg_backend_pid()").Scan(&ssl); err != nil || !ssl {
					t.Errorf("the session runs over TLS: %v, %v", ssl, err)
				}
			}

			// sslrootcert system trusts the authorities of the system. Go reads
			// them once in a process, the first time that they are needed, so this
			// runs first, and the tests of the package refuse every other setting
			// of system before the driver reads them. On Linux, Go reads them from
			// the file that SSL_CERT_FILE names, which stands in for them here with
			// the authority of the test, as it does for libpq on Linux.
			// The test does not touch the authorities of the system itself.
			t.Run("system", func(t *testing.T) {
				if runtime.GOOS != "linux" {
					cfg, err := Options{settings: map[string]string{"host": "db.kortopi.test", "dbname": db.Name, "sslrootcert": "system"}}.connConfig()
					if err != nil {
						t.Fatal(err)
					}
					if cfg.TLSConfig == nil || cfg.TLSConfig.RootCAs == nil || cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != "db.kortopi.test" || len(cfg.Fallbacks) != 0 {
						t.Error("sslrootcert system without sslmode does not verify the server and its name")
					}
					t.Skip("Go reads SSL_CERT_FILE on Linux only, so the connection with the authorities of the system is not tried here")
				}
				t.Setenv("SSL_CERT_FILE", authority.File)
				t.Setenv("SSL_CERT_DIR", t.TempDir())
				roots, err := x509.SystemCertPool()
				if err != nil {
					t.Fatal(err)
				}
				block, _ := pem.Decode(cert)
				leaf, err := x509.ParseCertificate(block.Bytes)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "db.kortopi.test"}); err != nil {
					t.Fatalf("Go read the authorities of the system before the test set SSL_CERT_FILE, so a test that ran before it reads them: %v", err)
				}
				for _, ssl := range []map[string]string{
					{"sslrootcert": "system"},
					{"sslrootcert": "system", "sslmode": "verify-full"},
				} {
					s, _, err := connect(t, "db.kortopi.test", ssl, Options{})
					if err != nil {
						t.Fatalf("%v: %v", ssl, err)
					}
					overTLS(t, s)
				}
				if _, _, err := connect(t, "other.kortopi.test", map[string]string{"sslrootcert": "system"}, Options{}); err == nil ||
					!strings.Contains(err.Error(), "x509: certificate is valid for db.kortopi.test, not other.kortopi.test") {
					t.Errorf("system with a certificate for another name: %v", err)
				}
			})

			for _, tt := range []struct {
				name    string
				host    string
				ssl     map[string]string
				wantErr string
				// sent is false for settings that kortopi refuses before it
				// connects.
				sent bool
			}{
				{name: "verify-ca with the authority", ssl: map[string]string{"sslmode": "verify-ca", "sslrootcert": authority.File}, sent: true},
				{name: "verify-full with the authority", ssl: map[string]string{"sslmode": "verify-full", "sslrootcert": authority.File}, sent: true},
				{name: "require with the authority, which verifies it", ssl: map[string]string{"sslmode": "require", "sslrootcert": authority.File}, sent: true},
				{name: "verify-ca with another authority", ssl: map[string]string{"sslmode": "verify-ca", "sslrootcert": other.File}, wantErr: "x509: certificate signed by unknown authority", sent: true},
				{name: "verify-full with another authority", ssl: map[string]string{"sslmode": "verify-full", "sslrootcert": other.File}, wantErr: "x509: certificate signed by unknown authority", sent: true},
				{name: "require with another authority", ssl: map[string]string{"sslmode": "require", "sslrootcert": other.File}, wantErr: "x509: certificate signed by unknown authority", sent: true},
				{
					name: "verify-full with a certificate for another name", host: "other.kortopi.test", ssl: map[string]string{"sslmode": "verify-full", "sslrootcert": authority.File},
					wantErr: "x509: certificate is valid for db.kortopi.test, not other.kortopi.test", sent: true,
				},
				{name: "verify-ca with a certificate for another name", host: "other.kortopi.test", ssl: map[string]string{"sslmode": "verify-ca", "sslrootcert": authority.File}, sent: true},
				{name: "require without a root certificate", ssl: map[string]string{"sslmode": "require"}, sent: true},
				{
					name: "verify-ca without a root certificate", ssl: map[string]string{"sslmode": "verify-ca"},
					wantErr: missingRoot("verify-ca", filepath.Join(home, ".postgresql", "root.crt"), "PGSSLMODE"),
				},
				{
					name: "verify-full without a root certificate", ssl: map[string]string{"sslmode": "verify-full"},
					wantErr: missingRoot("verify-full", filepath.Join(home, ".postgresql", "root.crt"), "PGSSLMODE"),
				},
				{
					name: "verify-full with a root certificate file that does not exist", ssl: map[string]string{"sslmode": "verify-full", "sslrootcert": filepath.Join(home, "missing.crt")},
					wantErr: `root certificate file "` + filepath.Join(home, "missing.crt") + `", which PGSSLROOTCERT names, does not exist`,
				},
				{name: "system with require", ssl: map[string]string{"sslmode": "require", "sslrootcert": "system"}, wantErr: weakSystem("PGSSLROOTCERT", "PGSSLMODE", "require")},
				{name: "system with verify-ca", ssl: map[string]string{"sslmode": "verify-ca", "sslrootcert": "system"}, wantErr: weakSystem("PGSSLROOTCERT", "PGSSLMODE", "verify-ca")},
				{
					name: "a service that sets sslmode twice", ssl: map[string]string{"service": "deploy", "servicefile": repeated},
					wantErr: `libpq and the driver of kortopi read the value of sslmode in service "deploy" of the service file "` + repeated + `" differently`,
				},
				{
					name: "a service file that is not a regular file", ssl: map[string]string{"service": "deploy", "servicefile": home},
					wantErr: `the service file "` + home + `", which PGSERVICEFILE names, is not a regular file`,
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					s, proxy, err := connect(t, cmp.Or(tt.host, "db.kortopi.test"), tt.ssl, Options{})
					switch {
					case tt.wantErr == "" && err != nil:
						t.Fatalf("connect: %v", err)
					case tt.wantErr == "":
						overTLS(t, s)
					case err == nil || !strings.Contains(err.Error(), tt.wantErr):
						t.Errorf("connect = %v\nwant an error with %s", err, tt.wantErr)
					}
					if sent := proxy.connectionsBefore(t) > 0; sent != tt.sent {
						t.Errorf("the run sent something: %v, want %v", sent, tt.sent)
					}
				})
			}

			// sslnegotiation direct starts TLS at once, without the request of
			// PostgreSQL for it, and kortopi requires, as libpq 17 and later do,
			// that the server select the protocol postgresql. Servers of 17 and
			// later take it, with no setting of their own; one of 15 or 16 reads
			// the hello of TLS for a startup message, and closes the connection,
			// which fails in the handshake that the driver makes on its first
			// write, so that nothing goes without TLS.
			for _, tt := range []struct {
				name string
				ssl  map[string]string
			}{
				{name: "direct with verify-full", ssl: map[string]string{"sslnegotiation": "direct", "sslmode": "verify-full", "sslrootcert": authority.File}},
				{name: "direct with require", ssl: map[string]string{"sslnegotiation": "direct", "sslmode": "require"}},
			} {
				t.Run(tt.name, func(t *testing.T) {
					s, _, err := connect(t, "db.kortopi.test", tt.ssl, Options{})
					switch {
					case base.Major >= 17 && err != nil:
						t.Fatalf("connect: %v", err)
					case base.Major >= 17:
						overTLS(t, s)
					case err == nil || !strings.Contains(err.Error(), "failed to write startup message"):
						t.Errorf("connect to a server that does not know direct negotiation = %v, want the failure of the handshake", err)
					}
				})
			}

			t.Run("verify-full with the authority in the default file", func(t *testing.T) {
				defaultFile := filepath.Join(home, ".postgresql", "root.crt")
				writeFile(t, defaultFile, authority.PEM)
				t.Cleanup(func() { _ = os.Remove(defaultFile) })
				s, _, err := connect(t, "db.kortopi.test", map[string]string{"sslmode": "verify-full"}, Options{})
				if err != nil {
					t.Fatal(err)
				}
				overTLS(t, s)
			})

			// The read-only session of the check after the deletions of an apply
			// (ADR-0048) is made from the settings of the apply: it verifies the
			// server, its name too, against the same authority.
			t.Run("the second session of an apply", func(t *testing.T) {
				s, proxy, err := connect(t, "db.kortopi.test", map[string]string{"sslmode": "verify-full", "sslrootcert": authority.File},
					Options{Dir: writeFiles(t, map[string]string{"m/plan.csv": "id,code\n1,basic\n"}), Apply: true})
				if err != nil {
					t.Fatal(err)
				}
				var checked *pgx.ConnConfig
				s.adjustNewest = func(cfg *pgx.ConnConfig, pinned string) string {
					checked = cfg.Copy()
					return pinned
				}
				s.beforeNewestRead = "DO $$ BEGIN IF NOT (SELECT ssl FROM pg_catalog.pg_stat_ssl WHERE pid = pg_catalog.pg_backend_pid()) THEN " +
					"RAISE EXCEPTION 'the check reads without TLS'; END IF; END $$"
				req := request(t, s, csvTable("m", "plan", "id", "code"), []string{"code"}, config.ModeSync)
				if _, err := s.Diff(t.Context(), req); err != nil {
					t.Fatal(err)
				}
				if _, err := s.Effects(t.Context(), []declaration.TableName{req.Table.Name}); err != nil {
					t.Fatal(err)
				}
				if _, err := s.Delete(t.Context(), req); err != nil {
					t.Fatal(err)
				}
				if err := s.checkEffect(t.Context()); err != nil {
					t.Fatal(err)
				}
				if checked == nil || checked.TLSConfig == nil || checked.TLSConfig.InsecureSkipVerify || checked.TLSConfig.ServerName != "db.kortopi.test" ||
					!checked.TLSConfig.RootCAs.Equal(pool) {
					t.Error("the second session does not verify the server and its name against the authority")
				}
				if n := proxy.connectionsBefore(t); n != 2 {
					t.Errorf("the proxy saw %d connections, want those of the apply and of the check", n)
				}
			})

			// The second session verifies the server itself: one that another
			// authority signed, as at an address that is not that of the apply, is
			// refused, and the apply stops before its commit.
			t.Run("the second session of an apply, at a server of another authority", func(t *testing.T) {
				s, _, err := connect(t, "db.kortopi.test", map[string]string{"sslmode": "verify-full", "sslrootcert": authority.File},
					Options{Dir: writeFiles(t, map[string]string{"m/plan.csv": "id,code\n1,basic\n"}), Apply: true})
				if err != nil {
					t.Fatal(err)
				}
				impostorCert, impostorKey := other.Issue(t, "db.kortopi.test")
				impostor := startImpostor(t, impostorCert, impostorKey)
				s.adjustNewest = func(*pgx.ConnConfig, string) string { return impostor }
				req := request(t, s, csvTable("m", "plan", "id", "code"), []string{"code"}, config.ModeSync)
				if _, err := s.Diff(t.Context(), req); err != nil {
					t.Fatal(err)
				}
				if _, err := s.Effects(t.Context(), []declaration.TableName{req.Table.Name}); err != nil {
					t.Fatal(err)
				}
				if _, err := s.Delete(t.Context(), req); err != nil {
					t.Fatal(err)
				}
				if err := s.checkEffect(t.Context()); err == nil || !strings.Contains(err.Error(), "x509: certificate signed by unknown authority") {
					t.Errorf("check = %v, want the refusal of the certificate of the server", err)
				}
			})
		})
	}
}
