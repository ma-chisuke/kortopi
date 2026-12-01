package postgres

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The settings of TLS through readConnection, the path that Connect takes,
// with files of a home directory of the test: what kortopi gives the driver
// (the sslmode and the versions of TLS), what it refuses before the driver
// connects, among them each rule of a plain service file, and the check of
// what the driver built. Nothing connects. The driver reads the environment,
// so the test sets it, and does not run in parallel. The service file of the
// home directory on Windows is in TestTLSSettings, on a platform of the test.
func TestReadConnection(t *testing.T) {
	home := isolateHome(t)
	authority := filepath.Join(home, "ca.crt")
	writeFile(t, authority, authorityPEM(t))
	services := filepath.Join(home, "services")
	writeFile(t, services, []byte("[deploy]\nssl_min_protocol_version=TLSv1.3\n[twice]\nsslmode=verify-full\nsslmode=disable\n"))
	// crlHome is a home directory with the default root certificate file and
	// the default certificate revocation list.
	crlHome := t.TempDir()
	writeFile(t, filepath.Join(crlHome, ".postgresql", "root.crt"), authorityPEM(t))
	writeFile(t, filepath.Join(crlHome, ".postgresql", "root.crl"), []byte("a list\n"))
	for i, tt := range []struct {
		name string
		env  map[string]string
		// service, when it is not empty, is the content of the service file
		// of service deploy.
		service string
		// adjust changes what the driver built, before kortopi checks it.
		adjust func(cfg *pgx.ConnConfig)
		// check fails the test unless the configuration is right, or, with
		// wantErr, the error holds wantErr.
		check   func(t *testing.T, cfg *pgx.ConnConfig)
		wantErr string
	}{
		{
			// The driver does not read PGREQUIRESSL: without the sslmode
			// that kortopi gives it, it would try without TLS too.
			name: "PGREQUIRESSL", env: map[string]string{"PGREQUIRESSL": "1"},
			check: func(t *testing.T, cfg *pgx.ConnConfig) {
				t.Helper()
				if cfg.TLSConfig == nil || len(cfg.Fallbacks) != 0 {
					t.Errorf("TLS %v, %d fallbacks, want TLS alone", cfg.TLSConfig != nil, len(cfg.Fallbacks))
				}
			},
		},
		{
			name: "the default lowest version of TLS", env: map[string]string{"PGSSLMODE": "require"},
			check: func(t *testing.T, cfg *pgx.ConnConfig) {
				t.Helper()
				if cfg.TLSConfig.MinVersion != tls.VersionTLS12 || cfg.TLSConfig.MaxVersion != 0 {
					t.Errorf("versions %x to %x, want TLS 1.2 and later", cfg.TLSConfig.MinVersion, cfg.TLSConfig.MaxVersion)
				}
			},
		},
		{
			name: "a version of TLS in the service", env: map[string]string{"PGSSLMODE": "require", "PGSERVICEFILE": services, "PGSERVICE": "deploy"},
			check: func(t *testing.T, cfg *pgx.ConnConfig) {
				t.Helper()
				if _, sent := cfg.RuntimeParams["ssl_min_protocol_version"]; cfg.TLSConfig.MinVersion != tls.VersionTLS13 || sent {
					t.Errorf("lowest version %x, and a setting of the session: %v; want TLS 1.3, and no setting", cfg.TLSConfig.MinVersion, sent)
				}
			},
		},
		{
			name: "a revocation list", env: map[string]string{"PGSSLMODE": "verify-full", "PGSSLROOTCERT": authority, "PGSSLCRL": filepath.Join(home, "root.crl")},
			wantErr: "read the connection settings: PGSSLCRL names a certificate revocation list",
		},
		{
			name: "direct with prefer", env: map[string]string{"PGSSLNEGOTIATION": "direct"},
			wantErr: "read the connection settings: PGSSLNEGOTIATION is direct",
		},
		{
			name: "a service that libpq and the driver read differently", env: map[string]string{"PGSERVICEFILE": services, "PGSERVICE": "twice"},
			wantErr: `read the connection settings: libpq and the driver of kortopi read the value of sslmode in service "twice"`,
		},
		// Each rule of a plain service file, as a reviewer probed it.
		{name: "a NUL byte", service: "[deploy]\nsslmode=verify-full\x00 disable\n", wantErr: "line 2 of the service file"},
		{
			name: "a byte 0xA0 before [, with a second section", env: map[string]string{"PGSSLROOTCERT": authority},
			service: "[deploy]\nsslmode=verify-full\n\xa0[deploy]x=y\nsslmode=disable\n", wantErr: "line 3 of the service file",
		},
		{name: "white space of Unicode before the section of the service", service: "[staging]\nhost=staging.example.test\n　[deploy]\n[local]\nhost=localhost\n", wantErr: "line 3 of the service file"},
		{name: "a line that is not [name] alone", service: "[deploy]\nhost=db\n[local] # sslmode=disable\nsslmode=disable\n", wantErr: "line 3 of the service file"},
		{name: "a second section of the service", service: "[deploy]\nsslmode=verify-full\n[deploy]\nsslmode=disable\n", wantErr: "line 3 of the service file"},
		{name: "a keyword in capitals", service: "[deploy]\nSSLMODE=verify-full\n", wantErr: "sets a keyword that libpq 18 does not know"},
		{name: "database in a service", service: "[deploy]\ndatabase=app\n", wantErr: "sets a keyword that libpq 18 does not know"},
		{name: "a line of LDAP", service: "[deploy]\nldap://ldap.example.test/dc=example,dc=test?uniqueMember?one?(cn=deploy)\n", wantErr: "starts with ldap"},
		{
			name: "an empty sslmode in the service, verify-full in the environment", env: map[string]string{"PGSSLMODE": "verify-full", "PGSSLROOTCERT": authority},
			service: "[deploy]\nsslmode=\n", wantErr: "gives sslmode no value",
		},
		{name: "sslnegotiation Direct, with prefer", service: "[deploy]\nsslnegotiation=Direct\n", wantErr: `sslnegotiation in service "deploy" is neither postgres nor direct`},
		{name: "0x1A, the end of the file on Windows", service: "[deploy]\nsslmode=verify-full\n#\x1a\r\nsslmode=disable\n", wantErr: "line 3 of the service file"},
		{name: "white space before =, as in an INI file", service: "[deploy]\nhost = db.example.test\n", wantErr: "has white space before the ="},
		{name: "a line that is too long", service: "[deploy]\n# " + strings.Repeat("x", 1020) + "\nsslmode=verify-full\n", wantErr: "is 1023 bytes or longer"},
		{name: "a line without =", service: "[deploy]\nsslmode verify-full\n", wantErr: `has no "="`},
		{name: "a service in a service", service: "[deploy]\nservice=other\n", wantErr: "sets service"},
		{name: "a version of TLS that libpq does not know", env: map[string]string{"PGSSLMINPROTOCOLVERSION": "TLSv1.4"}, wantErr: "is not one that libpq knows"},
		{name: "a lowest version of TLS above the highest", env: map[string]string{"PGSSLMINPROTOCOLVERSION": "TLSv1.3", "PGSSLMAXPROTOCOLVERSION": "TLSv1.2"}, wantErr: "is above the one in"},
		{name: "a highest version of TLS below the default lowest", env: map[string]string{"PGSSLMAXPROTOCOLVERSION": "TLSv1.1"}, wantErr: "is below TLSv1.2"},
		{name: "the default revocation list", env: map[string]string{"HOME": crlHome, "PGSSLMODE": "require"}, wantErr: "certificate revocation list"},
		{name: "PGHOSTADDR", env: map[string]string{"PGHOSTADDR": "10.0.0.5", "PGSSLMODE": "require"}, wantErr: "PGHOSTADDR names the address of the server"},
		{name: "PGREQUIREPEER", env: map[string]string{"PGREQUIREPEER": "postgres"}, wantErr: "PGREQUIREPEER names the user of the operating system"},
		{name: "PGGSSENCMODE require", env: map[string]string{"PGGSSENCMODE": "require"}, wantErr: "PGGSSENCMODE is neither disable nor prefer"},
		{name: "PGGSSENCMODE prefer", env: map[string]string{"PGGSSENCMODE": "prefer"}, check: func(*testing.T, *pgx.ConnConfig) {}},
		{name: "PGGSSENCMODE disable", env: map[string]string{"PGGSSENCMODE": "disable"}, check: func(*testing.T, *pgx.ConnConfig) {}},
		{name: "requirepeer in a service", service: "[deploy]\nrequirepeer=postgres\n", wantErr: "sets requirepeer, a setting of libpq that kortopi does not support in a service"},
		{name: "a service that the file lacks", service: "[other]\nsslmode=require\n", wantErr: "the service that PGSERVICE names is not in the service file"},
		{
			name: "a driver that verifies against the authorities of the system", env: map[string]string{"PGSSLMODE": "verify-full", "PGSSLROOTCERT": authority},
			adjust:  func(cfg *pgx.ConnConfig) { cfg.TLSConfig.RootCAs = nil },
			wantErr: "read the connection settings: kortopi and its driver read the settings of TLS differently",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			if tt.service != "" {
				file := filepath.Join(home, "service-"+strconv.Itoa(i))
				writeFile(t, file, []byte(tt.service))
				t.Setenv("PGSERVICEFILE", file)
				t.Setenv("PGSERVICE", "deploy")
			}
			o := Options{Host: "db.example.test", Database: "app", adjustDriver: tt.adjust}
			cfg, _, err := o.readConnection(o.platform())
			switch {
			case tt.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("readConnection() = %v, want an error with %s", err, tt.wantErr)
				}
			case err != nil:
				t.Fatal(err)
			default:
				tt.check(t, cfg)
			}
		})
	}
}

// kortopi reads the files that the system opens for their paths as given, as
// libpq and the driver do. Outside Windows, a symbolic link before .. leads
// to the parent of its target, and not to the directory of the link, which a
// clean of the path alone would name; Windows resolves .. in the text of the
// path, as a clean does. The test makes a real link, and does not run where
// it cannot make one.
func TestReadConnectionThroughALink(t *testing.T) {
	home := isolateHome(t)
	authority := filepath.Join(home, "ca.crt")
	writeFile(t, authority, authorityPEM(t))
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "real", "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "real", "sub"), filepath.Join(dir, "link")); err != nil {
		t.Skipf("cannot make a symbolic link here: %v", err)
	}
	// through returns the path of name through link/.., which the system
	// opens in opened, and not in other.
	through := func(name string) string {
		sep := string(filepath.Separator)
		return filepath.Join(dir, "link") + sep + ".." + sep + name
	}
	opened, other := filepath.Join(dir, "real"), dir
	if runtime.GOOS == "windows" {
		opened, other = dir, filepath.Join(dir, "real")
	}
	writeFile(t, filepath.Join(other, "services"), []byte("[deploy]\nsslmode=disable\n"))
	writeFile(t, filepath.Join(opened, "services"), []byte("[deploy]\nsslmode=verify-full\n"))
	writeFile(t, filepath.Join(other, "passwords"), []byte("*:*:*:*:of-another-file\n"))
	writeFile(t, filepath.Join(opened, "passwords"), []byte("*:*:*:*:of-the-system\n"))
	writeFile(t, filepath.Join(dir, "real", ".postgresql", "root.crt"), authorityPEM(t))
	read := func(t *testing.T) (*pgx.ConnConfig, *hostPasswords) {
		t.Helper()
		o := Options{Host: "db.example.test", Database: "app"}
		cfg, passwords, err := o.readConnection(o.platform())
		if err != nil {
			t.Fatal(err)
		}
		return cfg, passwords
	}

	t.Run("the service file", func(t *testing.T) {
		t.Setenv("PGSERVICEFILE", through("services"))
		t.Setenv("PGSERVICE", "deploy")
		t.Setenv("PGSSLROOTCERT", authority)
		if cfg, _ := read(t); cfg.TLSConfig == nil || cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != "db.example.test" {
			t.Error("the connection does not verify the server, as the sslmode of the service file of the system wants")
		}
	})
	t.Run("the default root certificate file", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("the default root certificate file of Windows is in APPDATA")
		}
		t.Setenv("HOME", through(""))
		t.Setenv("PGSSLMODE", "verify-full")
		if cfg, _ := read(t); cfg.TLSConfig == nil || cfg.TLSConfig.RootCAs == nil {
			t.Error("the connection does not verify the server against the default root certificate file")
		}
	})
	t.Run("the password file", func(t *testing.T) {
		t.Setenv("PGPASSFILE", through("passwords"))
		if _, passwords := read(t); passwords == nil || passwords.of("db.example.test", 5432) != "of-the-system" {
			t.Error("the host does not get the password of the password file of the system")
		}
	})
}

// With sslnegotiation direct, kortopi refuses a server that does not select
// the protocol postgresql in the handshake of TLS, as libpq 17 and later do,
// before it sends anything, and sends its startup message to one that
// selects it. The servers are local listeners of TLS.
func TestDirectNegotiationProtocol(t *testing.T) {
	isolateHome(t)
	t.Setenv("PGSSLNEGOTIATION", "direct")
	t.Setenv("PGSSLMODE", "require")
	certificate := localCertificate(t)
	for _, tt := range []struct {
		name      string
		protocols []string
		wantErr   string
		wantSent  bool
	}{
		{name: "a server that selects no protocol", wantErr: "the server did not select the protocol postgresql in the handshake of TLS"},
		{name: "a server that selects postgresql", protocols: []string{"postgresql"}, wantSent: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}, NextProtos: tt.protocols, MinVersion: tls.VersionTLS12})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			received := make(chan int, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					received <- 0
					return
				}
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				n, _ := conn.Read(make([]byte, 8))
				received <- n
			}()
			_, port, err := net.SplitHostPort(listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			o := Options{Host: "127.0.0.1", Port: port, Database: "app", User: "app"}
			cfg, _, err := o.readConnection(o.platform())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, err := pgconn.ConnectConfig(ctx, &cfg.Config)
			if err == nil {
				_ = conn.Close(ctx)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Errorf("connect = %v, want an error with %s", err, tt.wantErr)
			}
			if n := <-received; (n > 0) != tt.wantSent {
				t.Errorf("the server received %d bytes, want some: %v", n, tt.wantSent)
			}
		})
	}
}

// localCertificate returns a certificate of the server 127.0.0.1 that signs
// itself.
func localCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}
