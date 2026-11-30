package postgres

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"runtime"
	"slices"
	"strings"

	"github.com/jackc/pgservicefile"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// This file reads the settings that decide which authorities the TLS of a
// connection trusts, sslmode and sslrootcert, as libpq 16 and later reads
// them, so that they mean in kortopi what they mean in the programs of
// PostgreSQL (ADR-0062). The driver reads them too, but trusts the
// authorities of the system when sslmode verify-ca or verify-full finds no
// root certificate, where libpq refuses to connect, and turns sslrootcert
// system with any sslmode into verify-full, where libpq refuses every sslmode
// but verify-full. kortopi refuses what libpq refuses, before the driver
// sends anything, and gives the driver the root certificate file that libpq
// would read.

// rootCertSystem is the value of sslrootcert that trusts the authorities of
// the system instead of those of a file.
const rootCertSystem = "system"

// sslModes are the values of sslmode that libpq knows.
var sslModes = []string{"disable", "allow", "prefer", "require", "verify-ca", "verify-full"}

// platform is what the defaults of libpq and the driver depend on: the
// operating system, the environment, the user database, and the files. A
// connection reads those of the process (hostPlatform); a test gives one of
// its own.
type platform struct {
	// goos is the operating system, as runtime.GOOS names it.
	goos string
	// getenv returns the value of an environment variable, or "" when it is
	// not set.
	getenv func(key string) string
	// userHome returns the home directory that the user database gives the
	// user of the process, which libpq takes on a system other than Windows
	// when HOME is not set.
	userHome func() (string, error)
	// stat returns an error when there is no file at name.
	stat func(name string) error
	// services reads the service file at name.
	services func(name string) (*pgservicefile.Servicefile, error)
}

// hostPlatform returns the platform of the process.
func hostPlatform() platform {
	return platform{
		goos:   runtime.GOOS,
		getenv: os.Getenv,
		userHome: func() (string, error) {
			u, err := user.Current()
			if err != nil {
				return "", err
			}
			return u.HomeDir, nil
		},
		stat: func(name string) error {
			_, err := os.Stat(name)
			return err
		},
		services: pgservicefile.ReadServicefile,
	}
}

// sslSetting is the value of sslmode or sslrootcert, and where it is set.
type sslSetting struct {
	// value is the value, and set is true when a setting gives one, even an
	// empty one, as a service file can.
	value string
	set   bool
	// from names the setting, for messages: the variable of libpq, such as
	// PGSSLMODE, or the keyword in the service, such as sslmode in service
	// "deploy". When no setting gives a value, it names the variable.
	from string
}

// tlsSettings are the settings that decide which authorities the TLS of a
// connection trusts.
type tlsSettings struct {
	mode, root sslSetting
	// defaultRoot is the root certificate file that libpq reads when no
	// setting names one, and defaultFound is true when there is a file
	// there. When the directory of the file is not known, defaultRoot is
	// empty, and noDefault says why. They are empty when a setting names a
	// file.
	defaultRoot  string
	defaultFound bool
	noDefault    string
	// defaultName names the default file in a message, as the reference
	// does: ~/.postgresql/root.crt, or %APPDATA%\postgresql\root.crt on
	// Windows.
	defaultName string
}

// readTLSSettings returns sslmode and sslrootcert as libpq reads them: from
// settings, the settings of the dialect, then from the service that the
// settings or PGSERVICE name, then from PGSSLMODE and PGSSLROOTCERT. An
// empty value of the settings or of a variable is unset, as the driver reads
// it; a keyword of the service with an empty value is set, and hides the
// variable, as in libpq and the driver. The service file is the one that the
// driver reads (defaultServiceFile). Without a setting that names a root
// certificate file, the file is the default one of libpq
// (defaultRootCert).
func readTLSSettings(settings map[string]string, p platform) (tlsSettings, error) {
	var service map[string]string
	name := settings["service"]
	if name == "" {
		name = p.getenv("PGSERVICE")
	}
	if name != "" {
		file := settings["servicefile"]
		if file == "" {
			file = p.getenv("PGSERVICEFILE")
		}
		if file == "" {
			file = defaultServiceFile(p)
		}
		services, err := p.services(file)
		if err != nil {
			return tlsSettings{}, fmt.Errorf("read the connection settings: read the service file %s: %w", file, err)
		}
		found, err := services.GetService(name)
		if err != nil {
			return tlsSettings{}, fmt.Errorf("read the connection settings: the service that PGSERVICE names is not in the service file %s: correct the name of the service", file)
		}
		service = found.Settings
	}
	lookup := func(keyword, variable string) sslSetting {
		if v := settings[keyword]; v != "" {
			return sslSetting{value: v, set: true, from: variable}
		}
		if v, ok := service[keyword]; ok {
			return sslSetting{value: v, set: true, from: fmt.Sprintf("%s in service %q", keyword, name)}
		}
		if v := p.getenv(variable); v != "" {
			return sslSetting{value: v, set: true, from: variable}
		}
		return sslSetting{from: variable}
	}
	s := tlsSettings{mode: lookup("sslmode", "PGSSLMODE"), root: lookup("sslrootcert", "PGSSLROOTCERT")}
	if s.root.value == "" {
		s.defaultRoot, s.noDefault, s.defaultName = defaultRootCert(p)
		s.defaultFound = s.defaultRoot != "" && p.stat(s.defaultRoot) == nil
	}
	return s, nil
}

// defaultRootCert returns the root certificate file that libpq reads when no
// setting names one, or why it has none, and how a message names it. libpq
// looks in the home directory, which is HOME, or, when HOME is not set or
// empty, the home directory that the user database gives the user; on
// Windows, it looks in the directory postgresql of the application data of
// the user. libpq asks Windows for that directory, which APPDATA names
// unless the environment of the process changed it; kortopi reads APPDATA,
// as the driver does for its other files there. libpq writes the path with
// a slash on Windows too; kortopi writes the separator of the system.
func defaultRootCert(p platform) (file, noDefault, name string) {
	if p.goos == "windows" {
		name = `%APPDATA%\postgresql\root.crt`
		appData := p.getenv("APPDATA")
		if appData == "" {
			return "", "APPDATA is not set", name
		}
		return appData + `\postgresql\root.crt`, "", name
	}
	name = "~/.postgresql/root.crt"
	home := p.getenv("HOME")
	if home == "" {
		if h, err := p.userHome(); err == nil {
			home = h
		}
	}
	if home == "" {
		return "", "HOME is not set, and the user database gives no home directory", name
	}
	return home + "/.postgresql/root.crt", "", name
}

// defaultServiceFile returns the service file that the driver reads when
// neither the settings nor PGSERVICEFILE name one: .pg_service.conf in the
// home directory, HOME, or USERPROFILE on Windows, where the driver prefers
// postgresql\.pg_service.conf in APPDATA, as libpq does, unless only the one
// in the home directory exists. It returns "" when there is none to read.
func defaultServiceFile(p platform) string {
	sep, homeVariable := "/", "HOME"
	if p.goos == "windows" {
		sep, homeVariable = `\`, "USERPROFILE"
	}
	inHome := ""
	if home := p.getenv(homeVariable); home != "" {
		inHome = home + sep + ".pg_service.conf"
	}
	appData := p.getenv("APPDATA")
	if p.goos != "windows" || appData == "" {
		return inHome
	}
	file := appData + `\postgresql\.pg_service.conf`
	if err := p.stat(file); inHome != "" && errors.Is(err, fs.ErrNotExist) && p.stat(inHome) == nil {
		return inHome
	}
	return file
}

// sslMode returns the sslmode of the connection: the one that a setting
// gives, prefer for an empty one, as the driver reads it, and without one,
// verify-full when sslrootcert is system, as in libpq, and otherwise prefer.
func (s tlsSettings) sslMode() string {
	switch {
	case s.mode.value != "":
		return s.mode.value
	case !s.mode.set && s.root.value == rootCertSystem:
		return "verify-full"
	}
	return "prefer"
}

// rootFile returns the root certificate file of the connection, as the
// driver takes it in sslrootcert: the one that a setting names, system, or
// the default file of libpq when there is one, or "" for none.
func (s tlsSettings) rootFile() string {
	switch {
	case s.root.value != "":
		return s.root.value
	case s.defaultFound:
		return s.defaultRoot
	}
	return ""
}

// checkSystem returns the error of sslrootcert system with an sslmode other
// than verify-full, which libpq refuses as it reads the settings, before it
// connects, over a Unix socket too. It is the error of an sslmode that libpq
// does not know, when there is one, as in libpq. It needs nothing of the
// driver, which turns such an sslmode into verify-full.
func (s tlsSettings) checkSystem() error {
	mode := s.sslMode()
	switch {
	case s.root.value != rootCertSystem || mode == "verify-full":
		return nil
	case !slices.Contains(sslModes, mode):
		return errInvalidSSLMode
	}
	return fmt.Errorf("read the connection settings: %s is system, which trusts the authorities of the system, and libpq allows that only with sslmode verify-full, but %s is %q: "+
		"set %s to verify-full, or name the certificate of the authority that signed the certificate of the server in %s instead",
		s.root.from, s.mode.from, s.mode.value, s.mode.from, s.root.from)
}

// checkRoot returns the error of sslmode verify-ca or verify-full without a
// root certificate file, when tls is true, as for a connection to a host
// over TCP. libpq looks for the file as it starts TLS: over a Unix socket,
// which has no TLS, it reads none.
func (s tlsSettings) checkRoot(tls bool) error {
	mode := s.sslMode()
	if !tls || (mode != "verify-ca" && mode != "verify-full") || s.rootFile() != "" {
		return nil
	}
	missing := fmt.Sprintf("root certificate file %s does not exist, nor does %s name another", quoteFile(s.defaultRoot), s.root.from)
	if s.defaultRoot == "" {
		missing = fmt.Sprintf("%s names none, and kortopi cannot look for the default file, %s, because %s", s.root.from, s.defaultName, s.noDefault)
	}
	return fmt.Errorf("read the connection settings: sslmode %s verifies the certificate of the server against a root certificate, and %s: "+
		"name the certificate of the authority that signed the certificate of the server in %s, "+
		"or set %s to system to trust the authorities of the system, which needs sslmode verify-full, "+
		"or set %s to a mode that does not verify the server",
		mode, missing, s.root.from, s.root.from, s.mode.from)
}

// rootFileError returns the error of the root certificate file of the
// connection that the driver could not read, from the error of the driver,
// or nil when err is about something else. The driver reads the file for
// every sslmode, for a host over TCP, and stops on a file that it cannot
// read, also where libpq reads none, as with sslmode disable, or goes on
// without it, as with sslmode require.
func (s tlsSettings) rootFileError(err error) error {
	file := s.rootFile()
	if file == "" || file == rootCertSystem {
		return nil
	}
	which := fmt.Sprintf("which %s names", s.root.from)
	correct := fmt.Sprintf("correct %s, or set it to system to trust the authorities of the system, which needs sslmode verify-full", s.root.from)
	if s.root.value == "" {
		which = fmt.Sprintf("which libpq reads when %s names none", s.root.from)
		correct = fmt.Sprintf("correct the file, or name another in %s", s.root.from)
	}
	msg := err.Error()
	var pathErr *fs.PathError
	switch {
	case strings.Contains(msg, "unable to read CA file") && errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("read the connection settings: root certificate file %s, %s, does not exist: %s", quoteFile(file), which, correct)
	case strings.Contains(msg, "unable to read CA file") && errors.As(err, &pathErr):
		return fmt.Errorf("read the connection settings: cannot read root certificate file %s, %s: %w: let kortopi read the file, or %s", quoteFile(file), which, pathErr.Err, correct)
	case strings.Contains(msg, "unable to add CA to cert pool"):
		return fmt.Errorf("read the connection settings: root certificate file %s, %s, holds no certificate in PEM: %s", quoteFile(file), which, correct)
	}
	return nil
}

// quoteFile returns the path of a file in double quotes, as libpq writes it,
// or, for a path that looks like a connection string, which may hold a
// password, words that say so in its place.
func quoteFile(path string) string {
	if strings.Contains(path, "://") || strings.Contains(path, "=") {
		return "(a path that looks like a connection string, not shown)"
	}
	return `"` + path + `"`
}

// usesTLS reports whether a host of cfg is tried with TLS: a host over TCP,
// unless sslmode is disable. The driver, as libpq, reaches a Unix socket
// without TLS.
func usesTLS(cfg *pgx.ConnConfig) bool {
	return cfg.TLSConfig != nil || slices.ContainsFunc(cfg.Fallbacks, func(f *pgconn.FallbackConfig) bool { return f.TLSConfig != nil })
}
