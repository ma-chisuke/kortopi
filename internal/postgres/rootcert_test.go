package postgres

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeSystem is a platform of a test: its operating system, environment,
// home directory of the user database, files that exist, the content of
// some of them by their paths, and pipes.
type fakeSystem struct {
	goos     string
	env      map[string]string
	userHome string
	files    []string
	services map[string]string
	pipes    []string
}

func (f fakeSystem) platform() platform {
	return platform{
		goos:   f.goos,
		getenv: func(key string) string { return f.env[key] },
		userHome: func() (string, error) {
			if f.userHome == "" {
				return "", errors.New("unknown userid")
			}
			return f.userHome, nil
		},
		stat: func(name string) (fs.FileMode, error) {
			_, content := f.services[name]
			switch {
			case slices.Contains(f.pipes, name):
				return fs.ModeNamedPipe, nil
			case content || slices.Contains(f.files, name):
				return 0, nil
			}
			return 0, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
		},
		readFile: func(name string) ([]byte, error) {
			content, ok := f.services[name]
			if !ok {
				return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
			}
			return []byte(content), nil
		},
	}
}

// linux returns a system of Linux whose user has the home directory
// /home/app, with the variables of env.
func linux(env map[string]string, files ...string) fakeSystem {
	all := map[string]string{"HOME": "/home/app"}
	for k, v := range env {
		all[k] = v
	}
	return fakeSystem{goos: "linux", env: all, userHome: "/home/app", files: files}
}

// withServices returns f with the service file at /etc/kortopi/services,
// which PGSERVICEFILE names, holding content, and PGSERVICE naming service.
func (f fakeSystem) withServices(service, content string) fakeSystem {
	f.env["PGSERVICEFILE"] = "/etc/kortopi/services"
	f.env["PGSERVICE"] = service
	f.services = map[string]string{"/etc/kortopi/services": content}
	return f
}

const (
	defaultRootOfApp = "/home/app/.postgresql/root.crt"
	authorityFile    = "/etc/kortopi/ca.crt"
)

// missingRoot is the error of sslmode verify-ca or verify-full without a root
// certificate file, when the default file, at path, does not exist, and
// PGSSLROOTCERT names none: modeFrom names the setting of the sslmode.
func missingRoot(mode, path, modeFrom string) string {
	return "read the connection settings: sslmode " + mode + " verifies the certificate of the server against a root certificate, and " +
		"root certificate file \"" + path + "\" does not exist, nor does PGSSLROOTCERT name another: " +
		"name the certificate of the authority that signed the certificate of the server in PGSSLROOTCERT, " +
		"or set PGSSLROOTCERT to system to trust the authorities of the system, which needs sslmode verify-full, " +
		"or set " + modeFrom + " to a mode that does not verify the server"
}

// weakSystem is the error of sslrootcert system with an sslmode other than
// verify-full.
func weakSystem(rootFrom, modeFrom, mode string) string {
	return "read the connection settings: " + rootFrom + " is system, which trusts the authorities of the system, " +
		"and libpq allows that only with sslmode verify-full, but " + modeFrom + " is \"" + mode + "\": " +
		"set " + modeFrom + " to verify-full, or name the certificate of the authority that signed the certificate of the server in " + rootFrom + " instead"
}

// check returns the error of the settings that kortopi refuses, as
// readConnection checks them, when tls is true for a connection to a host
// over TCP.
func (s tlsSettings) check(tls bool) error {
	if err := s.checkSettings(); err != nil {
		return err
	}
	if err := s.checkRoot(tls); err != nil {
		return err
	}
	return s.checkCRL(tls)
}

// readSettings reads the service and the settings of TLS, as readConnection
// does.
func readSettings(settings map[string]string, p platform) (tlsSettings, error) {
	service, err := readService(settings, p)
	if err != nil {
		return tlsSettings{}, err
	}
	return readTLSSettings(settings, service, p)
}

// The settings of TLS, as libpq 16 to 18 reads them, each row as the source
// of libpq decides it (connectOptions2, conninfo_add_defaults,
// parseServiceFile, and initialize_SSL), and as psql did in a container:
// whether kortopi refuses them, and else the sslmode and the root
// certificate file of the connection. Where the driver reads a setting that
// libpq does not, or reads it otherwise, as the service file in the home
// directory on Windows, kortopi refuses. unix is true for a connection over
// a Unix socket, which has no TLS.
func TestTLSSettings(t *testing.T) {
	t.Parallel()
	// The service files of Windows, as the driver joins their paths.
	winHome, winAppData := `C:\Users\app`, `C:\Users\app\AppData\Roaming`
	winAppService, winHomeService := filepath.Join(winAppData, "postgresql", ".pg_service.conf"), filepath.Join(winHome, ".pg_service.conf")
	// The errors of a service file, for a line n of it, or of the service
	// deploy in it.
	line := func(n int, rest string) string {
		return fmt.Sprintf(`read the connection settings: line %d of the service file "/etc/kortopi/services" %s`, n, rest)
	}
	inService := func(n int, rest string) string {
		return fmt.Sprintf(`read the connection settings: line %d of service "deploy" in the service file "/etc/kortopi/services" %s`, n, rest)
	}
	const (
		bracket  = "starts with [ and is not [name] alone, which libpq and the driver of kortopi read differently: write the name of the section between [ and ], and nothing after the ]"
		nonASCII = "starts with a byte that is not ASCII, which libpq in some locales, or the driver of kortopi, may take for white space: start the line with an ASCII character"
		control  = "holds a control byte other than tab, line feed, and carriage return, such as a NUL byte, at which libpq ends the line, or 0x1A, at which libpq ends the file on Windows: remove the byte"
		before   = "has white space before the =, which libpq takes for part of the keyword: write it as keyword=value, without white space before the ="
		unknown  = "sets a keyword that libpq 18 does not know, which libpq refuses: write a keyword of libpq, which libpq compares exactly, in lower case, or remove the line"
	)
	unsupported := func(keyword string) string {
		return "sets " + keyword + ", a setting of libpq that kortopi does not support in a service: remove the line"
	}
	empty := func(keyword string) string {
		return "gives " + keyword + " no value, and libpq takes the empty value over the environment: give it a value, or remove the line"
	}
	differ := func(keywords string) string {
		return "read the connection settings: libpq and the driver of kortopi read the value of " + keywords + ` in service "deploy" of the service file "/etc/kortopi/services" differently: ` +
			"set each keyword once, and write its value right after the =, without white space around it"
	}
	tests := []struct {
		name     string
		system   fakeSystem
		settings map[string]string
		unix     bool
		wantMode string
		wantRoot string
		wantErr  string
	}{
		// Without verify-ca or verify-full, a missing root certificate is
		// no error: the connection verifies nothing.
		{name: "nothing set", system: linux(nil), wantMode: "prefer"},
		{name: "nothing set, with the default file", system: linux(nil, defaultRootOfApp), wantMode: "prefer", wantRoot: defaultRootOfApp},
		{name: "disable", system: linux(map[string]string{"PGSSLMODE": "disable"}), wantMode: "disable"},
		{name: "allow", system: linux(map[string]string{"PGSSLMODE": "allow"}), wantMode: "allow"},
		{name: "prefer", system: linux(map[string]string{"PGSSLMODE": "prefer"}), wantMode: "prefer"},
		{name: "require", system: linux(map[string]string{"PGSSLMODE": "require"}), wantMode: "require"},
		// With a root certificate file, sslmode require verifies the
		// authority, as verify-ca does, in libpq and the driver alike.
		{name: "require, with the default file", system: linux(map[string]string{"PGSSLMODE": "require"}, defaultRootOfApp), wantMode: "require", wantRoot: defaultRootOfApp},
		{name: "require, with a named file", system: linux(map[string]string{"PGSSLMODE": "require", "PGSSLROOTCERT": authorityFile}), wantMode: "require", wantRoot: authorityFile},

		// verify-ca and verify-full need a root certificate file: without
		// one, libpq refuses, naming the default file that it looked for.
		{
			name: "verify-ca without a root certificate", system: linux(map[string]string{"PGSSLMODE": "verify-ca"}),
			wantErr: missingRoot("verify-ca", defaultRootOfApp, "PGSSLMODE"),
		},
		{
			name: "verify-full without a root certificate", system: linux(map[string]string{"PGSSLMODE": "verify-full"}),
			wantErr: "read the connection settings: sslmode verify-full verifies the certificate of the server against a root certificate, and " +
				`root certificate file "/home/app/.postgresql/root.crt" does not exist, nor does PGSSLROOTCERT name another: ` +
				"name the certificate of the authority that signed the certificate of the server in PGSSLROOTCERT, " +
				"or set PGSSLROOTCERT to system to trust the authorities of the system, which needs sslmode verify-full, " +
				"or set PGSSLMODE to a mode that does not verify the server",
		},
		{
			name: "verify-full, PGSSLROOTCERT empty", system: linux(map[string]string{"PGSSLMODE": "verify-full", "PGSSLROOTCERT": ""}),
			wantErr: missingRoot("verify-full", defaultRootOfApp, "PGSSLMODE"),
		},
		{name: "verify-full without a root certificate, over a Unix socket", system: linux(map[string]string{"PGSSLMODE": "verify-full"}), unix: true, wantMode: "verify-full"},
		{name: "verify-ca, with the default file", system: linux(map[string]string{"PGSSLMODE": "verify-ca"}, defaultRootOfApp), wantMode: "verify-ca", wantRoot: defaultRootOfApp},
		{name: "verify-full, with the default file", system: linux(map[string]string{"PGSSLMODE": "verify-full"}, defaultRootOfApp), wantMode: "verify-full", wantRoot: defaultRootOfApp},
		// A named file goes to the driver, which reads it, also when it
		// does not exist: it is not the default file.
		{name: "verify-ca, with a named file", system: linux(map[string]string{"PGSSLMODE": "verify-ca", "PGSSLROOTCERT": authorityFile}), wantMode: "verify-ca", wantRoot: authorityFile},
		{name: "verify-full, with a named file", system: linux(map[string]string{"PGSSLMODE": "verify-full", "PGSSLROOTCERT": authorityFile}, defaultRootOfApp), wantMode: "verify-full", wantRoot: authorityFile},

		// sslrootcert system trusts the authorities of the system, only
		// with verify-full, which it makes the default; libpq refuses every
		// other sslmode, over a Unix socket too.
		{name: "system", system: linux(map[string]string{"PGSSLROOTCERT": "system"}), wantMode: "verify-full", wantRoot: "system"},
		{name: "system, verify-full", system: linux(map[string]string{"PGSSLROOTCERT": "system", "PGSSLMODE": "verify-full"}), wantMode: "verify-full", wantRoot: "system"},
		{name: "system, disable", system: linux(map[string]string{"PGSSLROOTCERT": "system", "PGSSLMODE": "disable"}), wantErr: weakSystem("PGSSLROOTCERT", "PGSSLMODE", "disable")},
		{name: "system, allow", system: linux(map[string]string{"PGSSLROOTCERT": "system", "PGSSLMODE": "allow"}), wantErr: weakSystem("PGSSLROOTCERT", "PGSSLMODE", "allow")},
		{name: "system, prefer", system: linux(map[string]string{"PGSSLROOTCERT": "system", "PGSSLMODE": "prefer"}), wantErr: weakSystem("PGSSLROOTCERT", "PGSSLMODE", "prefer")},
		{
			name: "system, require", system: linux(map[string]string{"PGSSLROOTCERT": "system", "PGSSLMODE": "require"}),
			wantErr: "read the connection settings: PGSSLROOTCERT is system, which trusts the authorities of the system, " +
				`and libpq allows that only with sslmode verify-full, but PGSSLMODE is "require": ` +
				"set PGSSLMODE to verify-full, or name the certificate of the authority that signed the certificate of the server in PGSSLROOTCERT instead",
		},
		{name: "system, verify-ca", system: linux(map[string]string{"PGSSLROOTCERT": "system", "PGSSLMODE": "verify-ca"}), wantErr: weakSystem("PGSSLROOTCERT", "PGSSLMODE", "verify-ca")},
		{name: "system, require, over a Unix socket", system: linux(map[string]string{"PGSSLROOTCERT": "system", "PGSSLMODE": "require"}), unix: true, wantErr: weakSystem("PGSSLROOTCERT", "PGSSLMODE", "require")},

		// The service wins over the environment, and the settings of the
		// dialect win over the service.
		{
			name:   "system in the service, require in the environment",
			system: linux(map[string]string{"PGSSLMODE": "require"}).withServices("deploy", "[deploy]\nsslrootcert=system\n"),
			wantErr: "read the connection settings: sslrootcert in service \"deploy\" is system, which trusts the authorities of the system, " +
				`and libpq allows that only with sslmode verify-full, but PGSSLMODE is "require": ` +
				"set PGSSLMODE to verify-full, or name the certificate of the authority that signed the certificate of the server in sslrootcert in service \"deploy\" instead",
		},
		{
			name:    "system and verify-ca in the service",
			system:  linux(map[string]string{"PGSSLMODE": "verify-full"}).withServices("deploy", "[deploy]\nsslrootcert=system\nsslmode=verify-ca\n"),
			wantErr: weakSystem(`sslrootcert in service "deploy"`, `sslmode in service "deploy"`, "verify-ca"),
		},
		{name: "system in the service", system: linux(nil).withServices("deploy", "[deploy]\nsslrootcert=system\n"), wantMode: "verify-full", wantRoot: "system"},
		{name: "system in the service over a file of the environment", system: linux(map[string]string{"PGSSLROOTCERT": authorityFile}).withServices("deploy", "[deploy]\nsslrootcert=system\n"), wantMode: "verify-full", wantRoot: "system"},
		{
			name:    "verify-full in the service, disable in the environment",
			system:  linux(map[string]string{"PGSSLMODE": "disable"}).withServices("deploy", "[deploy]\nsslmode=verify-full\n"),
			wantErr: missingRoot("verify-full", defaultRootOfApp, `sslmode in service "deploy"`),
		},
		// libpq takes an empty value of a service over the environment, and
		// stops on an empty sslmode; kortopi refuses every empty value.
		{
			name:    "an empty sslrootcert in the service",
			system:  linux(map[string]string{"PGSSLMODE": "verify-full", "PGSSLROOTCERT": authorityFile}).withServices("deploy", "[deploy]\nsslrootcert=  \n"),
			wantErr: inService(2, empty("sslrootcert")),
		},
		{
			name:    "an empty sslmode in the service",
			system:  linux(map[string]string{"PGSSLMODE": "verify-full", "PGSSLROOTCERT": authorityFile}).withServices("deploy", "[deploy]\nsslmode=\n"),
			wantErr: inService(2, empty("sslmode")),
		},
		{
			name:    "an empty lowest version of TLS in the service",
			system:  linux(map[string]string{"PGSSLMAXPROTOCOLVERSION": "TLSv1.1"}).withServices("deploy", "[deploy]\nssl_min_protocol_version=\n"),
			wantErr: inService(2, empty("ssl_min_protocol_version")),
		},
		{
			name:     "the settings of the dialect over the service",
			system:   linux(nil).withServices("deploy", "[deploy]\nsslrootcert=system\nsslmode=require\n"),
			settings: map[string]string{"sslrootcert": authorityFile, "sslmode": "verify-ca"}, wantMode: "verify-ca", wantRoot: authorityFile,
		},
		{
			name:     "the service that the settings name, in their service file",
			system:   fakeSystem{goos: "linux", env: map[string]string{"HOME": "/home/app"}, services: map[string]string{"/srv/services": "[sys]\nsslrootcert=system\n"}},
			settings: map[string]string{"service": "sys", "servicefile": "/srv/services"}, wantMode: "verify-full", wantRoot: "system",
		},
		{
			name:     "the service file in the home directory",
			system:   fakeSystem{goos: "linux", env: map[string]string{"HOME": "/home/app", "PGSERVICE": "sys"}, services: map[string]string{"/home/app/.pg_service.conf": "[sys]\nsslrootcert=system\n"}},
			wantMode: "verify-full", wantRoot: "system",
		},

		// libpq looks for the default file in HOME, and, when HOME is not
		// set, in the home directory that the user database gives.
		{
			name:     "HOME not set",
			system:   fakeSystem{goos: "linux", env: map[string]string{"PGSSLMODE": "verify-full"}, userHome: "/var/lib/kortopi", files: []string{"/var/lib/kortopi/.postgresql/root.crt"}},
			wantMode: "verify-full", wantRoot: "/var/lib/kortopi/.postgresql/root.crt",
		},
		{
			name:    "HOME not set, without the default file",
			system:  fakeSystem{goos: "darwin", env: map[string]string{"PGSSLMODE": "verify-ca"}, userHome: "/Users/app"},
			wantErr: missingRoot("verify-ca", "/Users/app/.postgresql/root.crt", "PGSSLMODE"),
		},
		{
			name:   "no home directory",
			system: fakeSystem{goos: "linux", env: map[string]string{"PGSSLMODE": "verify-full"}},
			wantErr: "read the connection settings: sslmode verify-full verifies the certificate of the server against a root certificate, and " +
				"PGSSLROOTCERT names none, and kortopi cannot look for the default file, ~/.postgresql/root.crt, because HOME is not set, and the user database gives no home directory: " +
				"name the certificate of the authority that signed the certificate of the server in PGSSLROOTCERT, " +
				"or set PGSSLROOTCERT to system to trust the authorities of the system, which needs sslmode verify-full, " +
				"or set PGSSLMODE to a mode that does not verify the server",
		},
		{name: "no home directory, require", system: fakeSystem{goos: "linux", env: map[string]string{"PGSSLMODE": "require"}}, wantMode: "require"},

		// On Windows, libpq looks in postgresql in the application data of
		// the user, which APPDATA names, and not in HOME.
		{
			name:    "Windows",
			system:  fakeSystem{goos: "windows", env: map[string]string{"PGSSLMODE": "verify-full", "HOME": "/home/app", "APPDATA": `C:\Users\app\AppData\Roaming`}, files: []string{defaultRootOfApp}},
			wantErr: missingRoot("verify-full", `C:\Users\app\AppData\Roaming\postgresql\root.crt`, "PGSSLMODE"),
		},
		{
			name:     "Windows, with the default file",
			system:   fakeSystem{goos: "windows", env: map[string]string{"PGSSLMODE": "verify-ca", "APPDATA": `C:\Users\app\AppData\Roaming`}, files: []string{`C:\Users\app\AppData\Roaming\postgresql\root.crt`}},
			wantMode: "verify-ca", wantRoot: `C:\Users\app\AppData\Roaming\postgresql\root.crt`,
		},
		{
			name:   "Windows, APPDATA not set",
			system: fakeSystem{goos: "windows", env: map[string]string{"PGSSLMODE": "verify-full", "USERPROFILE": `C:\Users\app`}, userHome: `C:\Users\app`},
			wantErr: "read the connection settings: sslmode verify-full verifies the certificate of the server against a root certificate, and " +
				`PGSSLROOTCERT names none, and kortopi cannot look for the default file, %APPDATA%\postgresql\root.crt, because APPDATA is not set: ` +
				"name the certificate of the authority that signed the certificate of the server in PGSSLROOTCERT, " +
				"or set PGSSLROOTCERT to system to trust the authorities of the system, which needs sslmode verify-full, " +
				"or set PGSSLMODE to a mode that does not verify the server",
		},
		{
			name: "Windows, the service file in APPDATA",
			system: fakeSystem{goos: "windows", env: map[string]string{"APPDATA": winAppData, "USERPROFILE": winHome, "PGSERVICE": "sys"},
				services: map[string]string{winAppService: "[sys]\nsslrootcert=system\n", winHomeService: "[sys]\nsslmode=require\n"}},
			wantMode: "verify-full", wantRoot: "system",
		},
		{
			name:   "Windows, the service file in the home directory only",
			system: fakeSystem{goos: "windows", env: map[string]string{"APPDATA": winAppData, "USERPROFILE": winHome, "PGSERVICE": "sys"}, services: map[string]string{winHomeService: "[sys]\nsslrootcert=system\n"}},
			wantErr: `read the connection settings: the service file "` + winHomeService + `" is the one that the driver of kortopi reads on Windows when there is none in the application data of the user, ` +
				`and libpq never reads it: move it to %APPDATA%\postgresql\.pg_service.conf, where libpq looks for it, or name it in PGSERVICEFILE`,
		},
		{
			name:   "Windows without APPDATA, the service file in the home directory",
			system: fakeSystem{goos: "windows", env: map[string]string{"USERPROFILE": winHome, "PGSERVICE": "sys"}, services: map[string]string{winHomeService: "[sys]\nsslmode=require\n"}},
			wantErr: `read the connection settings: the service file "` + winHomeService + `" is the one that the driver of kortopi reads on Windows when there is none in the application data of the user, ` +
				`and libpq never reads it: move it to %APPDATA%\postgresql\.pg_service.conf, where libpq looks for it, or name it in PGSERVICEFILE`,
		},
		{
			name:     "Windows, the service file in the home directory, named",
			system:   fakeSystem{goos: "windows", env: map[string]string{"APPDATA": winAppData, "USERPROFILE": winHome, "PGSERVICE": "sys", "PGSERVICEFILE": winHomeService}, services: map[string]string{winHomeService: "[sys]\nsslrootcert=system\n"}},
			wantMode: "verify-full", wantRoot: "system",
		},

		// The driver reads the service file with another module than libpq,
		// whose rules differ. kortopi accepts only a plain file, which the two
		// read alike, and stops where it is not plain: anywhere in the file, a
		// NUL byte, a line that starts with a byte that is not ASCII, and a
		// line that starts with [ and is not [name] alone.
		{name: "a NUL byte", system: linux(nil).withServices("deploy", "[deploy]\nsslmode=verify-full\x00 disable\n"), wantErr: line(2, control)},
		{name: "a NUL byte in another service", system: linux(nil).withServices("deploy", "[other]\nhost=db\x00\n[deploy]\nsslmode=require\n"), wantErr: line(2, control)},
		{name: "0x1A, the end of the file on Windows", system: linux(nil).withServices("deploy", "[deploy]\nsslmode=verify-full\n#\x1a\r\nsslmode=disable\n"), wantErr: line(3, control)},
		{name: "a vertical tab", system: linux(nil).withServices("deploy", "[deploy]\n\vsslmode=verify-full\n"), wantErr: line(2, control)},
		{name: "a byte 0x7F", system: linux(nil).withServices("deploy", "[other]\nhost=db\x7f\n[deploy]\n"), wantErr: line(2, control)},
		{name: "a byte 0xA0 before [", system: linux(nil).withServices("deploy", "[deploy]\nsslmode=verify-full\n\xa0[deploy]x=y\nsslmode=disable\n"), wantErr: line(3, nonASCII)},
		{
			name:    "white space of Unicode before the section of the service",
			system:  linux(nil).withServices("deploy", "[staging]\nhost=staging.example.test\n　[deploy]\n[local]\nhost=localhost\n"),
			wantErr: line(3, nonASCII),
		},
		{name: "white space of Unicode before a comment", system: linux(nil).withServices("deploy", "[deploy]\nsslmode=require\n # for the laptop\n"), wantErr: line(3, nonASCII)},
		{
			name:    "a line that starts with [ and does not end with ]",
			system:  linux(nil).withServices("deploy", "[deploy]\nhost=db.example.test\ndbname=app\n[local] # sslmode=disable, for the laptop\nsslmode=disable\n"),
			wantErr: line(4, bracket),
		},
		{name: "a section whose ] another follows", system: linux(nil).withServices("deploy", "[other]\nhost=db\n[deploy]]\nsslmode=disable\n"), wantErr: line(3, bracket)},
		{
			name:     "white space before [",
			system:   linux(map[string]string{"PGSSLROOTCERT": authorityFile}).withServices("deploy", "  [deploy]\nsslmode=verify-ca\n\t[other]\nsslmode=disable\n"),
			wantMode: "verify-ca", wantRoot: authorityFile,
		},
		// A second section of the service, which the module reads in place of
		// the first.
		{
			name:   "a section that repeats",
			system: linux(nil).withServices("deploy", "[deploy]\nsslmode=verify-full\n[other]\nhost=db\n[deploy]\nsslmode=disable\n"),
			wantErr: `read the connection settings: line 5 of the service file "/etc/kortopi/services" starts a second section of service "deploy", ` +
				"which libpq does not read and the driver of kortopi reads in place of the first: write the service in one section",
		},
		{
			name:     "repeats in another service",
			system:   linux(nil).withServices("deploy", "[deploy]\nsslmode=verify-ca\nsslrootcert="+authorityFile+"\n[other]\nsslmode=disable\nsslmode=require\n[other]\n"),
			wantMode: "verify-ca", wantRoot: authorityFile,
		},
		// In the section of the service, where libpq stops on a line, kortopi
		// stops too, and names the line: a line without =, the keyword
		// service, and a keyword that libpq does not know, which it compares
		// exactly. kortopi also stops on a line of LDAP, and on an empty
		// value.
		{
			name:    "a line without =",
			system:  linux(nil).withServices("deploy", "[other]\nhost=db\n[deploy]\nsslmode verify-full\n"),
			wantErr: inService(4, `has no "=", which libpq refuses: write it as keyword=value`),
		},
		{name: "a service in a service", system: linux(nil).withServices("deploy", "[deploy]\nservice=other\n"), wantErr: inService(2, "sets service, which libpq does not allow in a service: remove the line")},
		{name: "a keyword in capitals", system: linux(nil).withServices("deploy", "[deploy]\nSSLMODE=verify-full\n"), wantErr: inService(2, unknown)},
		{name: "white space around =", system: linux(nil).withServices("deploy", "[deploy]\nsslmode = verify-full\n"), wantErr: inService(2, before)},
		{name: "white space before =, as in an INI file", system: linux(nil).withServices("deploy", "[deploy]\nhost\t= db.example.test\n"), wantErr: inService(2, before)},
		{name: "a setting of the server", system: linux(nil).withServices("deploy", "[deploy]\nsearch_path=app\n"), wantErr: inService(2, unknown)},
		{name: "database, which the driver takes for dbname", system: linux(nil).withServices("deploy", "[deploy]\ndatabase=app\n"), wantErr: inService(2, unknown)},
		{name: "servicefile, which libpq 18 does not know", system: linux(nil).withServices("deploy", "[deploy]\nservicefile=/etc/kortopi/other\n"), wantErr: inService(2, unknown)},
		// A keyword of libpq that neither kortopi nor its driver uses, and that
		// the server takes for no setting of its own.
		{name: "hostaddr in a service", system: linux(nil).withServices("deploy", "[deploy]\nhostaddr=10.0.0.5\n"), wantErr: inService(2, unsupported("hostaddr"))},
		{name: "requirepeer in a service", system: linux(nil).withServices("deploy", "[deploy]\nrequirepeer=postgres\n"), wantErr: inService(2, unsupported("requirepeer"))},
		{name: "gssencmode disable in a service", system: linux(nil).withServices("deploy", "[deploy]\ngssencmode=disable\n"), wantErr: inService(2, unsupported("gssencmode"))},
		{name: "a setting of the server that libpq knows", system: linux(nil).withServices("deploy", "[deploy]\noptions=-c search_path=app\ntcp_user_timeout=1000\n"), wantMode: "prefer"},
		{name: "a keyword of libpq 18", system: linux(nil).withServices("deploy", "[deploy]\napplication_name=kortopi\nsslnegotiation=postgres\n"), wantMode: "prefer"},
		{
			name:    "a line of LDAP",
			system:  linux(nil).withServices("deploy", "[deploy]\nldap://ldap.example.test/dc=example,dc=test?uniqueMember?one?(cn=deploy)\nsslmode=require\n"),
			wantErr: inService(2, "starts with ldap, which libpq takes for a lookup of the settings in LDAP, and kortopi cannot do one: write the settings in the service file instead"),
		},
		// Where libpq stops reading the file, the module reads on.
		{
			name:    "a line before any section",
			system:  linux(nil).withServices("deploy", "host=db.example.test\n[deploy]\nsslmode=verify-full\n"),
			wantErr: `read the connection settings: the driver of kortopi cannot read the service file "/etc/kortopi/services": line 1 is not in a section: correct the line`,
		},
		{
			name:    "a line without = in another service",
			system:  linux(nil).withServices("deploy", "[other]\nhost db\n[deploy]\nsslmode=verify-full\n"),
			wantErr: `read the connection settings: the driver of kortopi cannot read the service file "/etc/kortopi/services": unable to parse line 2: correct the line`,
		},
		{
			name:    "a line that is too long",
			system:  linux(nil).withServices("deploy", "[deploy]\n# "+strings.Repeat("x", 1020)+"\nsslmode=verify-full\n"),
			wantErr: line(2, "is 1023 bytes or longer, counting its end of line, which libpq refuses: shorten the line"),
		},
		{name: "the longest line that libpq reads", system: linux(nil).withServices("deploy", "[deploy]\n# "+strings.Repeat("x", 1019)+"\n"), wantMode: "prefer"},
		{name: "a long line after the service", system: linux(nil).withServices("deploy", "[deploy]\nsslmode=require\n[other]\n# "+strings.Repeat("x", 2000)+"\n"), wantMode: "require"},
		// What can still differ on a plain file: the value of a keyword.
		{name: "a keyword that repeats with another value", system: linux(nil).withServices("deploy", "# deploy\n[deploy]\nsslmode=verify-full\nsslmode=disable\n"), wantErr: differ("sslmode")},
		{name: "a password that repeats with another value", system: linux(nil).withServices("deploy", "[deploy]\npassword=one\npassword=two\n"), wantErr: differ("password")},
		{
			name:     "a keyword that repeats with the same value",
			system:   linux(map[string]string{"PGSSLROOTCERT": authorityFile}).withServices("deploy", "[deploy]\nsslmode=verify-full\nsslmode=verify-full\n"),
			wantMode: "verify-full", wantRoot: authorityFile,
		},
		{name: "white space after =", system: linux(nil).withServices("deploy", "[deploy]\nsslmode= verify-full\n"), wantErr: differ("sslmode")},
		{name: "white space of Unicode after a value", system: linux(nil).withServices("deploy", "[deploy]\nsslmode=verify-full　\nhost=db\n"), wantErr: differ("sslmode")},
		// kortopi reads a service file before the driver does, and reads a
		// pipe neither twice nor at all.
		{
			name:   "a service file that is a pipe",
			system: fakeSystem{goos: "linux", env: map[string]string{"HOME": "/home/app", "PGSERVICE": "deploy", "PGSERVICEFILE": "/dev/fd/63"}, pipes: []string{"/dev/fd/63"}},
			wantErr: `read the connection settings: the service file "/dev/fd/63", which PGSERVICEFILE names, is not a regular file: ` +
				"kortopi reads the settings of TLS and the passwords of a service itself, before its driver, and so reads only a regular file, which reads the same twice unless something changes it in between: " +
				"give the service in a regular file",
		},
		{
			name: "a default service file that is a pipe", system: fakeSystem{goos: "linux", env: map[string]string{"HOME": "/home/app", "PGSERVICE": "deploy"}, pipes: []string{"/home/app/.pg_service.conf"}},
			wantErr: `read the connection settings: the service file "/home/app/.pg_service.conf", the default one, is not a regular file: ` +
				"kortopi reads the settings of TLS and the passwords of a service itself, before its driver, and so reads only a regular file, which reads the same twice unless something changes it in between: " +
				"give the service in a regular file",
		},

		// A value of PGREQUIRESSL that starts with 1 is require when neither
		// PGSSLMODE nor the service sets an sslmode.
		{name: "PGREQUIRESSL", system: linux(map[string]string{"PGREQUIRESSL": "1"}), wantMode: "require"},
		{name: "PGREQUIRESSL that starts with 1", system: linux(map[string]string{"PGREQUIRESSL": "1yes"}), wantMode: "require"},
		{name: "PGREQUIRESSL other than 1", system: linux(map[string]string{"PGREQUIRESSL": "0"}), wantMode: "prefer"},
		{name: "PGREQUIRESSL with PGSSLMODE", system: linux(map[string]string{"PGREQUIRESSL": "1", "PGSSLMODE": "disable"}), wantMode: "disable"},
		{name: "PGREQUIRESSL with an sslmode of the service", system: linux(map[string]string{"PGREQUIRESSL": "1"}).withServices("deploy", "[deploy]\nsslmode=allow\n"), wantMode: "allow"},
		{
			name: "PGREQUIRESSL with system", system: linux(map[string]string{"PGREQUIRESSL": "1", "PGSSLROOTCERT": "system"}),
			wantErr: "read the connection settings: PGSSLROOTCERT is system, which trusts the authorities of the system, " +
				`and libpq allows that only with sslmode verify-full, but the sslmode that PGREQUIRESSL gives is "require": ` +
				"set PGSSLMODE to verify-full, or name the certificate of the authority that signed the certificate of the server in PGSSLROOTCERT instead",
		},

		// libpq checks the certificate of the server against a certificate
		// revocation list with a root certificate file; kortopi cannot.
		{
			name: "a revocation list", system: linux(map[string]string{"PGSSLMODE": "verify-full", "PGSSLROOTCERT": authorityFile, "PGSSLCRL": "/etc/kortopi/root.crl"}),
			wantErr: "read the connection settings: PGSSLCRL names a certificate revocation list, against which libpq checks the certificate of the server, " +
				"and kortopi cannot check one: unset PGSSLCRL to connect without that check",
		},
		{
			name: "a directory of revocation lists in the service", system: linux(map[string]string{"PGSSLROOTCERT": authorityFile}).withServices("deploy", "[deploy]\nsslcrldir=/etc/kortopi/crl\n"),
			wantErr: `read the connection settings: sslcrldir in service "deploy" names a certificate revocation list, against which libpq checks the certificate of the server, ` +
				`and kortopi cannot check one: unset sslcrldir in service "deploy" to connect without that check`,
		},
		{
			name: "the default revocation list", system: linux(map[string]string{"PGSSLMODE": "require"}, defaultRootOfApp, "/home/app/.postgresql/root.crl"),
			wantErr: `read the connection settings: certificate revocation list "/home/app/.postgresql/root.crl" exists, which libpq reads with the root certificate file ` +
				"and checks the certificate of the server against, and kortopi cannot check one: move the file away to connect without that check",
		},
		{name: "a revocation list without a root certificate file", system: linux(map[string]string{"PGSSLMODE": "require", "PGSSLCRL": "/etc/kortopi/root.crl"}), wantMode: "require"},
		{name: "a revocation list with system", system: linux(map[string]string{"PGSSLROOTCERT": "system", "PGSSLCRL": "/etc/kortopi/root.crl"}), wantMode: "verify-full", wantRoot: "system"},
		{name: "a revocation list over a Unix socket", system: linux(map[string]string{"PGSSLROOTCERT": authorityFile, "PGSSLCRL": "/etc/kortopi/root.crl"}), unix: true, wantMode: "prefer", wantRoot: authorityFile},
		{
			name: "the default revocation list with a named file", system: linux(map[string]string{"PGSSLROOTCERT": authorityFile}, "/home/app/.postgresql/root.crl"),
			wantErr: `read the connection settings: certificate revocation list "/home/app/.postgresql/root.crl" exists, which libpq reads with the root certificate file ` +
				"and checks the certificate of the server against, and kortopi cannot check one: move the file away to connect without that check",
		},
		{name: "the default revocation list without a root certificate file", system: linux(map[string]string{"PGSSLMODE": "require"}, "/home/app/.postgresql/root.crl"), wantMode: "require"},

		// The versions of TLS, which libpq checks before it connects.
		{name: "versions of TLS", system: linux(map[string]string{"PGSSLMINPROTOCOLVERSION": "tlsv1.3", "PGSSLMAXPROTOCOLVERSION": "TLSv1.3"}), wantMode: "prefer"},
		{
			name: "a version of TLS that libpq does not know", system: linux(map[string]string{"PGSSLMINPROTOCOLVERSION": "TLSv1.4"}),
			wantErr: "read the connection settings: the version of TLS in PGSSLMINPROTOCOLVERSION is not one that libpq knows: set it to TLSv1, TLSv1.1, TLSv1.2, or TLSv1.3",
		},
		{
			name: "a minimum version of TLS above the maximum", system: linux(map[string]string{"PGSSLMINPROTOCOLVERSION": "TLSv1.3"}).withServices("deploy", "[deploy]\nssl_max_protocol_version=TLSv1.2\n"),
			wantErr: `read the connection settings: the version of TLS in PGSSLMINPROTOCOLVERSION is above the one in ssl_max_protocol_version in service "deploy": correct one of them`,
		},
		// libpq takes TLSv1.2 for the minimum that no setting gives.
		{
			name: "a maximum version of TLS below the default minimum", system: linux(map[string]string{"PGSSLMAXPROTOCOLVERSION": "TLSv1.1"}),
			wantErr: "read the connection settings: the version of TLS in PGSSLMAXPROTOCOLVERSION is below TLSv1.2, the lowest that libpq takes when no setting gives one: " +
				"raise it, or set the lowest in PGSSLMINPROTOCOLVERSION too",
		},
		{
			name:     "a maximum version of TLS with a minimum below the default",
			system:   linux(map[string]string{"PGSSLMINPROTOCOLVERSION": "TLSv1", "PGSSLMAXPROTOCOLVERSION": "TLSv1.1"}),
			wantMode: "prefer",
		},

		// sslnegotiation direct, which libpq 17 and later allow only with an
		// sslmode that requires TLS, over a Unix socket too.
		{name: "direct with require", system: linux(map[string]string{"PGSSLNEGOTIATION": "direct", "PGSSLMODE": "require"}), wantMode: "require"},
		{
			name: "direct without an sslmode", system: linux(map[string]string{"PGSSLNEGOTIATION": "direct"}),
			wantErr: `read the connection settings: PGSSLNEGOTIATION is direct, which libpq 17 and later allow only with sslmode require, verify-ca, or verify-full, but sslmode is "prefer": ` +
				"set PGSSLMODE to require, verify-ca, or verify-full",
		},
		{
			name: "direct in the service, with allow", system: linux(map[string]string{"PGSSLMODE": "allow"}).withServices("deploy", "[deploy]\nsslnegotiation=direct\n"),
			wantErr: `read the connection settings: sslnegotiation in service "deploy" is direct, which libpq 17 and later allow only with sslmode require, verify-ca, or verify-full, but sslmode is "allow": ` +
				"set PGSSLMODE to require, verify-ca, or verify-full",
		},
		{
			name: "direct with disable, over a Unix socket", system: linux(map[string]string{"PGSSLNEGOTIATION": "direct", "PGSSLMODE": "disable"}), unix: true,
			wantErr: `read the connection settings: PGSSLNEGOTIATION is direct, which libpq 17 and later allow only with sslmode require, verify-ca, or verify-full, but sslmode is "disable": ` +
				"set PGSSLMODE to require, verify-ca, or verify-full",
		},

		// libpq 17 and later know sslnegotiation postgres and direct alone,
		// which they compare exactly; the driver takes any other for postgres.
		{name: "sslnegotiation postgres", system: linux(map[string]string{"PGSSLNEGOTIATION": "postgres"}), wantMode: "prefer"},
		{
			name: "sslnegotiation Direct in the service, with prefer", system: linux(nil).withServices("deploy", "[deploy]\nsslnegotiation=Direct\n"),
			wantErr: `read the connection settings: sslnegotiation in service "deploy" is neither postgres nor direct, the values that libpq 17 and later know and compare exactly: ` +
				"set it to postgres or direct, in lower case",
		},
		{
			name: "PGSSLNEGOTIATION Direct, over a Unix socket", system: linux(map[string]string{"PGSSLNEGOTIATION": "Direct", "PGSSLMODE": "require"}), unix: true,
			wantErr: "read the connection settings: PGSSLNEGOTIATION is neither postgres nor direct, the values that libpq 17 and later know and compare exactly: " +
				"set it to postgres or direct, in lower case",
		},

		// The driver refuses an sslmode that it does not know, as libpq
		// does; libpq says so before it looks at sslrootcert system.
		{name: "an sslmode that libpq does not know", system: linux(map[string]string{"PGSSLMODE": "verify"}), wantMode: "verify"},
		{name: "an sslmode in capitals in the service", system: linux(nil).withServices("deploy", "[deploy]\nsslmode=Require\n"), wantMode: "Require"},
		{name: "an sslmode that libpq does not know, with system", system: linux(map[string]string{"PGSSLMODE": "verify", "PGSSLROOTCERT": "system"}), wantErr: errInvalidSSLMode.Error()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, err := readSettings(tt.settings, tt.system.platform())
			if err == nil {
				err = s.check(!tt.unix)
			}
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Errorf("check() = %v\nwant %s", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("check() = %v", err)
			}
			if s.sslMode() != tt.wantMode || s.rootFile() != tt.wantRoot {
				t.Errorf("sslmode %q, root certificate %q; want %q, %q", s.sslMode(), s.rootFile(), tt.wantMode, tt.wantRoot)
			}
		})
	}
}

// A service that the service file lacks, or a service file that cannot be
// read, is an error of its own; the driver names it first.
func TestTLSSettingsOfAServiceThatIsMissing(t *testing.T) {
	t.Parallel()
	if _, err := readSettings(nil, linux(nil).withServices("other", "[deploy]\n").platform()); err == nil {
		t.Error("readTLSSettings with a service that the file lacks = nil")
	}
	sys := linux(map[string]string{"PGSERVICE": "deploy", "PGSERVICEFILE": "/nowhere"})
	if _, err := readSettings(nil, sys.platform()); err == nil {
		t.Error("readTLSSettings with a service file that does not exist = nil")
	}
}

// authorityPEM returns the certificate of a new authority, in PEM.
func authorityPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "kortopi test authority"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// writeFile writes content to name, making its directory.
func writeFile(t *testing.T, name string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

// isolateHome gives the test a home directory of its own, empty, so that
// neither kortopi nor the driver reads a file of the home directory of this
// machine, and hides the variables of libpq. It sets the environment, so a
// test that calls it does not run in parallel.
func isolateHome(t *testing.T) string {
	t.Helper()
	clearLibpqEnvironment(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", home)
	return home
}

// The settings of TLS through the driver, with the files of a home directory
// of the test: the root certificate file that the connection reads, and the
// errors of one that it cannot read. Nothing connects.
func TestConnConfigTLS(t *testing.T) {
	home := isolateHome(t)
	t.Setenv("PGHOST", "db.example.test")
	t.Setenv("PGDATABASE", "app")
	t.Setenv("PGUSER", "app")
	authority := authorityPEM(t)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(authority)
	dir := t.TempDir()
	named := filepath.Join(dir, "ca.crt")
	writeFile(t, named, authority)
	missing := filepath.Join(dir, "missing.crt")
	notPEM := filepath.Join(dir, "not-pem.crt")
	writeFile(t, notPEM, []byte("not a certificate\n"))
	defaultFile := filepath.Join(home, ".postgresql", "root.crt")
	if runtime.GOOS == "windows" {
		defaultFile = filepath.Join(home, "postgresql", "root.crt")
	}

	t.Run("a named file", func(t *testing.T) {
		for _, mode := range []string{"require", "verify-ca", "verify-full"} {
			cfg, err := Options{settings: map[string]string{"sslmode": mode, "sslrootcert": named}}.connConfig()
			if err != nil {
				t.Fatalf("%s: %v", mode, err)
			}
			if cfg.TLSConfig == nil || !cfg.TLSConfig.RootCAs.Equal(pool) {
				t.Errorf("%s: the connection does not trust the authority of the file alone", mode)
			}
		}
	})
	t.Run("a named file that does not exist", func(t *testing.T) {
		// The driver reads the file for every sslmode, and stops, where
		// libpq goes on without it, or reads none, as with disable.
		for _, mode := range []string{"disable", "require", "verify-full"} {
			_, err := Options{settings: map[string]string{"sslmode": mode, "sslrootcert": missing}}.connConfig()
			want := `read the connection settings: root certificate file "` + missing + `", which PGSSLROOTCERT names, does not exist: ` +
				"correct PGSSLROOTCERT, or set it to system to trust the authorities of the system, which needs sslmode verify-full"
			if err == nil || err.Error() != want {
				t.Errorf("%s: connConfig() = %v\nwant %s", mode, err, want)
			}
		}
	})
	t.Run("a named file that is not PEM", func(t *testing.T) {
		_, err := Options{settings: map[string]string{"sslmode": "verify-full", "sslrootcert": notPEM}}.connConfig()
		want := `read the connection settings: root certificate file "` + notPEM + `", which PGSSLROOTCERT names, holds no certificate in PEM: ` +
			"correct PGSSLROOTCERT, or set it to system to trust the authorities of the system, which needs sslmode verify-full"
		if err == nil || err.Error() != want {
			t.Errorf("connConfig() = %v\nwant %s", err, want)
		}
	})
	t.Run("a named directory", func(t *testing.T) {
		_, err := Options{settings: map[string]string{"sslmode": "verify-full", "sslrootcert": dir}}.connConfig()
		want := `read the connection settings: cannot read root certificate file "` + dir + `", which PGSSLROOTCERT names: `
		if err == nil || !strings.HasPrefix(err.Error(), want) || !strings.HasSuffix(err.Error(), ": let kortopi read the file, or correct PGSSLROOTCERT, or set it to system to trust the authorities of the system, which needs sslmode verify-full") {
			t.Errorf("connConfig() = %v\nwant it to start with %s", err, want)
		}
	})
	t.Run("a named file that cannot be read", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("the mode of a file keeps neither Windows nor root from reading it")
		}
		unreadable := filepath.Join(dir, "unreadable.crt")
		writeFile(t, unreadable, authority)
		if err := os.Chmod(unreadable, 0); err != nil {
			t.Fatal(err)
		}
		_, err := Options{settings: map[string]string{"sslmode": "verify-full", "sslrootcert": unreadable}}.connConfig()
		want := `read the connection settings: cannot read root certificate file "` + unreadable + `", which PGSSLROOTCERT names: permission denied: ` +
			"let kortopi read the file, or correct PGSSLROOTCERT, or set it to system to trust the authorities of the system, which needs sslmode verify-full"
		if err == nil || err.Error() != want {
			t.Errorf("connConfig() = %v\nwant %s", err, want)
		}
	})
	t.Run("no root certificate", func(t *testing.T) {
		for _, mode := range []string{"verify-ca", "verify-full"} {
			_, err := Options{settings: map[string]string{"sslmode": mode}}.connConfig()
			if want := missingRoot(mode, defaultFile, "PGSSLMODE"); err == nil || err.Error() != want {
				t.Errorf("%s: connConfig() = %v\nwant %s", mode, err, want)
			}
		}
		// Over a Unix socket, there is no TLS, and nothing to verify.
		if runtime.GOOS != "windows" {
			if _, err := (Options{Host: dir, settings: map[string]string{"sslmode": "verify-full"}}).connConfig(); err != nil {
				t.Errorf("over a Unix socket: %v", err)
			}
		}
	})
	t.Run("system", func(t *testing.T) {
		// kortopi refuses before the driver reads the settings, and so
		// before it reads the authorities of the system, which Go reads once
		// in a process: TestTLS reads them on Linux from a file of its own.
		_, err := Options{settings: map[string]string{"sslrootcert": "system", "sslmode": "require"}}.connConfig()
		if want := weakSystem("PGSSLROOTCERT", "PGSSLMODE", "require"); err == nil || err.Error() != want {
			t.Errorf("connConfig() = %v\nwant %s", err, want)
		}
	})
	t.Run("the default file", func(t *testing.T) {
		writeFile(t, defaultFile, authority)
		t.Cleanup(func() { _ = os.Remove(defaultFile) })
		cfg, err := Options{settings: map[string]string{"sslmode": "verify-full"}}.connConfig()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.TLSConfig == nil || !cfg.TLSConfig.RootCAs.Equal(pool) {
			t.Error("the connection does not trust the authority of the default file alone")
		}
		writeFile(t, defaultFile, []byte("not a certificate\n"))
		_, err = Options{settings: map[string]string{"sslmode": "require"}}.connConfig()
		want := `read the connection settings: root certificate file "` + defaultFile + `", which libpq reads when PGSSLROOTCERT names none, holds no certificate in PEM: ` +
			"correct the file, or name another in PGSSLROOTCERT"
		if err == nil || err.Error() != want {
			t.Errorf("connConfig() = %v\nwant %s", err, want)
		}
	})
	t.Run("the default file of the user database", func(t *testing.T) {
		// Without HOME, the driver finds no default file of its own: it
		// reads the one that kortopi gives it.
		users := t.TempDir()
		writeFile(t, filepath.Join(users, ".postgresql", "root.crt"), authority)
		p := hostPlatform()
		p.goos = "linux"
		p.getenv = func(key string) string {
			if key == "HOME" {
				return ""
			}
			return os.Getenv(key)
		}
		p.userHome = func() (string, error) { return users, nil }
		cfg, _, err := Options{settings: map[string]string{"sslmode": "verify-ca"}}.readConnection(p)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.TLSConfig == nil || !cfg.TLSConfig.RootCAs.Equal(pool) {
			t.Error("the connection does not trust the authority of the default file of the user database")
		}
	})
}

// Settings of TLS that libpq refuses stop the run before anything is sent:
// the server, here a listener of the test, sees no connection.
func TestRefusedTLSSendsNothing(t *testing.T) {
	isolateHome(t)
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	// The listener counts each connection before it closes it, so a run has
	// been counted by the time its error comes back.
	accepted := make(chan struct{}, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- struct{}{}
			_ = c.Close()
		}
	}()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	for _, settings := range []map[string]string{
		{"sslmode": "verify-ca"},
		{"sslmode": "verify-full"},
		{"sslmode": "require", "sslrootcert": "system"},
	} {
		settings["host"], settings["port"], settings["user"], settings["dbname"], settings["connect_timeout"] = "127.0.0.1", port, "app", "app", "5"
		if _, err := Connect(t.Context(), Options{settings: settings}); err == nil || !strings.HasPrefix(err.Error(), "read the connection settings: ") {
			t.Errorf("Connect(%v) = %v, want an error of the settings", settings, err)
		}
	}
	// The listener sees a connection that kortopi makes, as a check that it
	// would have seen one of the refused settings: it accepts connections
	// in the order in which they came.
	settings := map[string]string{"host": "127.0.0.1", "port": port, "user": "app", "dbname": "app", "sslmode": "disable", "connect_timeout": "5"}
	if _, err := Connect(t.Context(), Options{settings: settings}); err == nil {
		t.Error("Connect to the listener did not fail")
	}
	if n := len(accepted); n != 1 {
		t.Errorf("the listener saw %d connections, want only the one without TLS", n)
	}
}
