package postgres

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/dialect"
)

// This file reads the settings that decide how the TLS of a connection
// verifies the server, as libpq 16 and later reads them, so that they mean
// in kortopi what they mean in the programs of PostgreSQL (ADR-0062). The
// driver reads some of them too, but trusts the authorities of the system
// when sslmode verify-ca or verify-full finds no root certificate, where
// libpq refuses to connect, and turns sslrootcert system with any sslmode
// into verify-full, where libpq refuses every sslmode but verify-full; it
// does not read the others. kortopi refuses what libpq refuses, before the
// driver sends anything, gives the driver the root certificate file that
// libpq would read, and checks that what the driver built verifies the
// server as kortopi decided.

// rootCertSystem is the value of sslrootcert that trusts the authorities of
// the system instead of those of a file.
const rootCertSystem = "system"

// sslModes are the values of sslmode that libpq knows.
var sslModes = []string{"disable", "allow", "prefer", "require", "verify-ca", "verify-full"}

// tlsVersions are the values of ssl_min_protocol_version and
// ssl_max_protocol_version that libpq knows, in any case.
var tlsVersions = map[string]uint16{
	"tlsv1":   tls.VersionTLS10,
	"tlsv1.1": tls.VersionTLS11,
	"tlsv1.2": tls.VersionTLS12,
	"tlsv1.3": tls.VersionTLS13,
}

// fromRequireSSL names the sslmode that PGREQUIRESSL gives, for messages.
const fromRequireSSL = "the sslmode that PGREQUIRESSL gives"

// libpqOnly are the keywords of the settings of TLS that kortopi reads and
// the driver does not: it would send them to the server as settings of the
// session, which the server refuses.
var libpqOnly = []string{"sslcrl", "sslcrldir", "ssl_min_protocol_version", "ssl_max_protocol_version"}

// sslSetting is the value of a setting of TLS, and where it is set.
type sslSetting struct {
	// value is the value, and set is true when a setting gives one, even an
	// empty one, as a service file can.
	value string
	set   bool
	// from names the setting, for messages: the variable of libpq, such as
	// PGSSLMODE, or the keyword in the service, such as sslmode in service
	// "deploy". When no setting gives a value, it names the variable.
	from string
	// change names the setting to change for another value: from, but
	// PGSSLMODE for the sslmode that PGREQUIRESSL gives.
	change string
}

// tlsSettings are the settings that decide how the TLS of a connection
// verifies the server.
type tlsSettings struct {
	mode, root sslSetting
	// crl and crlDir are sslcrl and sslcrldir, minVersion and maxVersion
	// ssl_min_protocol_version and ssl_max_protocol_version, and negotiation
	// sslnegotiation.
	crl, crlDir, minVersion, maxVersion, negotiation sslSetting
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
	// defaultCRL is the certificate revocation list that libpq reads with a
	// root certificate file when neither sslcrl nor sslcrldir is set, in the
	// directory of the default root certificate file, when there is a file
	// there, or "".
	defaultCRL string
}

// readTLSSettings returns the settings of TLS as libpq reads them: from
// settings, the settings of the dialect, then from service, the service of
// the connection (readService), then from the variables of libpq, such as
// PGSSLMODE and PGSSLROOTCERT. A service gives no empty value
// (libpqSettings), and kortopi takes a variable that is set but empty as
// unset, where libpq takes the empty value. Without sslmode, a value of
// PGREQUIRESSL that starts with 1 gives require, as in libpq. Without a
// setting that names a root certificate file, the file is the default one of
// libpq (libpqDirectory). It returns an error when kortopi could not read the
// service.
func readTLSSettings(settings map[string]string, service libpqService, p platform) (tlsSettings, error) {
	if service.unread != nil {
		return tlsSettings{}, fmt.Errorf("read the connection settings: read service %q of the service file %s: %w", service.name, quoteFile(service.file), service.unread)
	}
	lookup := func(keyword, variable string) sslSetting {
		if v, ok := settings[keyword]; ok {
			return sslSetting{value: v, set: true, from: variable, change: variable}
		}
		if v, ok := service.settings[keyword]; ok {
			from := fmt.Sprintf("%s in service %q", keyword, service.name)
			return sslSetting{value: v, set: true, from: from, change: from}
		}
		if v := p.getenv(variable); v != "" {
			return sslSetting{value: v, set: true, from: variable, change: variable}
		}
		return sslSetting{from: variable, change: variable}
	}
	s := tlsSettings{
		mode: lookup("sslmode", "PGSSLMODE"), root: lookup("sslrootcert", "PGSSLROOTCERT"),
		crl: lookup("sslcrl", "PGSSLCRL"), crlDir: lookup("sslcrldir", "PGSSLCRLDIR"),
		minVersion:  lookup("ssl_min_protocol_version", "PGSSLMINPROTOCOLVERSION"),
		maxVersion:  lookup("ssl_max_protocol_version", "PGSSLMAXPROTOCOLVERSION"),
		negotiation: lookup("sslnegotiation", "PGSSLNEGOTIATION"),
	}
	if !s.mode.set && strings.HasPrefix(p.getenv("PGREQUIRESSL"), "1") {
		s.mode = sslSetting{value: "require", set: true, from: fromRequireSSL, change: "PGSSLMODE"}
	}
	dir, noDir, name, sep := libpqDirectory(p)
	if s.root.value == "" {
		s.defaultName, s.noDefault = name+sep+"root.crt", noDir
		if dir != "" {
			s.defaultRoot = dir + sep + "root.crt"
			s.defaultFound = p.exists(s.defaultRoot)
		}
	}
	if dir != "" && s.crl.value == "" && s.crlDir.value == "" && p.exists(dir+sep+"root.crl") {
		s.defaultCRL = dir + sep + "root.crl"
	}
	return s, nil
}

// libpqDirectory returns the directory in which libpq looks for the root
// certificate file and the certificate revocation list when no setting names
// them, or why it has none, with how a message names it and the separator of
// its paths. libpq looks in .postgresql in the home directory, which is
// HOME, or, when HOME is not set or empty, the home directory that the user
// database gives the user; on Windows, it looks in the directory postgresql
// of the application data of the user. libpq asks Windows for that
// directory, which APPDATA names unless the environment of the process
// changed it; kortopi reads APPDATA, as the driver does for its other files
// there. libpq writes the path with a slash on Windows too; kortopi writes
// the separator of the system.
func libpqDirectory(p platform) (dir, noDir, name, sep string) {
	if p.goos == "windows" {
		name, sep = `%APPDATA%\postgresql`, `\`
		appData := p.getenv("APPDATA")
		if appData == "" {
			return "", "APPDATA is not set", name, sep
		}
		return appData + `\postgresql`, "", name, sep
	}
	name, sep = "~/.postgresql", "/"
	home := p.getenv("HOME")
	if home == "" {
		if h, err := p.userHome(); err == nil {
			home = h
		}
	}
	if home == "" {
		return "", "HOME is not set, and the user database gives no home directory", name, sep
	}
	return home + "/.postgresql", "", name, sep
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

// verifies reports whether the connection verifies the certificate of the
// server: with verify-ca or verify-full, and with require and a root
// certificate file, as in libpq.
func (s tlsSettings) verifies() bool {
	mode := s.sslMode()
	return mode == "verify-ca" || mode == "verify-full" || (mode == "require" && s.rootFile() != "")
}

// driverSettings returns the settings of TLS that kortopi gives the driver,
// as keywords and values after those of the connection: the root
// certificate file and the sslmode that kortopi decided, so that the driver
// takes neither from a reading of its own of the settings, as of the
// service file, nor from defaults of its own.
func (s tlsSettings) driverSettings() string {
	return keywordValue("sslrootcert", s.rootFile()) + " " + keywordValue("sslmode", s.sslMode())
}

// tlsVersionRange returns the lowest and the highest version of TLS of the
// connection: TLS 1.2 when no setting gives the lowest, as libpq takes it
// when the setting is unset, and 0 when none gives the highest, which leaves
// it to Go. kortopi takes TLS 1.2 also for a variable that is set but empty,
// where libpq sets no lowest; a service cannot give an empty one.
func (s tlsSettings) tlsVersionRange() (lowest, highest uint16) {
	lowest = tls.VersionTLS12
	if v, ok := tlsVersions[strings.ToLower(s.minVersion.value)]; ok {
		lowest = v
	}
	return lowest, tlsVersions[strings.ToLower(s.maxVersion.value)]
}

// checkSettings returns the error of the settings that libpq refuses as it
// reads them, before it connects, over a Unix socket too: a minimum or a
// maximum version of TLS that libpq does not know, in any case, or a minimum
// above the maximum, where the minimum is TLS 1.2 when no setting gives one
// (tlsVersionRange); an sslnegotiation other than postgres and direct, which
// libpq 17 and later compare exactly, and which the driver would take for
// postgres; sslnegotiation direct with an sslmode other than require,
// verify-ca, or verify-full, as libpq 17 and later refuse it; and sslrootcert
// system with an sslmode other than verify-full, which the driver would turn
// into verify-full. It is the error of an sslmode that libpq does not know,
// when there is one with system, as in libpq.
func (s tlsSettings) checkSettings() error {
	for _, v := range []sslSetting{s.minVersion, s.maxVersion} {
		if _, ok := tlsVersions[strings.ToLower(v.value)]; v.value != "" && !ok {
			return fmt.Errorf("read the connection settings: the version of TLS in %s is not one that libpq knows: set it to TLSv1, TLSv1.1, TLSv1.2, or TLSv1.3", v.from)
		}
	}
	switch lowest, highest := s.tlsVersionRange(); {
	case highest != 0 && lowest > highest && s.minVersion.value != "":
		return fmt.Errorf("read the connection settings: the version of TLS in %s is above the one in %s: correct one of them", s.minVersion.from, s.maxVersion.from)
	case highest != 0 && lowest > highest:
		return fmt.Errorf("read the connection settings: the version of TLS in %s is below TLSv1.2, the lowest that libpq takes when no setting gives one: "+
			"raise it, or set the lowest in PGSSLMINPROTOCOLVERSION too", s.maxVersion.from)
	}
	mode := s.sslMode()
	if v := s.negotiation.value; v != "" && v != "postgres" && v != "direct" {
		return fmt.Errorf("read the connection settings: %s is neither postgres nor direct, the values that libpq 17 and later know and compare exactly: "+
			"set it to postgres or direct, in lower case", s.negotiation.from)
	}
	if s.negotiation.value == "direct" && mode != "require" && mode != "verify-ca" && mode != "verify-full" {
		return fmt.Errorf("read the connection settings: %s is direct, which libpq 17 and later allow only with sslmode require, verify-ca, or verify-full, but sslmode is %q: "+
			"set %s to require, verify-ca, or verify-full", s.negotiation.from, mode, s.mode.change)
	}
	switch {
	case s.root.value != rootCertSystem || mode == "verify-full":
		return nil
	case !slices.Contains(sslModes, mode):
		return errInvalidSSLMode
	}
	return fmt.Errorf("read the connection settings: %s is system, which trusts the authorities of the system, and libpq allows that only with sslmode verify-full, but %s is %q: "+
		"set %s to verify-full, or name the certificate of the authority that signed the certificate of the server in %s instead",
		s.root.from, s.mode.from, s.mode.value, s.mode.change, s.root.from)
}

// checkRoot returns the error of sslmode verify-ca or verify-full without a
// root certificate file, when tls is true, as for a connection to a host
// over TCP. libpq looks for the file as it starts TLS: over a Unix socket,
// which has no TLS, it reads none. kortopi decides before it tries any
// host, so it refuses a list of hosts that holds a Unix socket and a host
// over TCP, where libpq can connect over the socket.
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
		mode, missing, s.root.from, s.root.from, s.mode.change)
}

// checkCRL returns the error of a certificate revocation list that libpq
// would check the certificate of the server against, which kortopi cannot,
// when tls is true: one that sslcrl or sslcrldir names, or the default one,
// with a root certificate file. libpq reads the list with the file, and not
// with sslrootcert system.
func (s tlsSettings) checkCRL(tls bool) error {
	if root := s.rootFile(); !tls || root == "" || root == rootCertSystem {
		return nil
	}
	for _, v := range []sslSetting{s.crl, s.crlDir} {
		if v.value != "" {
			return fmt.Errorf("read the connection settings: %s names a certificate revocation list, against which libpq checks the certificate of the server, "+
				"and kortopi cannot check one: unset %s to connect without that check", v.from, v.change)
		}
	}
	if s.defaultCRL != "" {
		return fmt.Errorf("read the connection settings: certificate revocation list %s exists, which libpq reads with the root certificate file "+
			"and checks the certificate of the server against, and kortopi cannot check one: move the file away to connect without that check", quoteFile(s.defaultCRL))
	}
	return nil
}

// applyToDriver gives the configuration of the driver, cfg, the versions of
// TLS of the settings (tlsVersionRange), which the driver does not read, for
// each host that it tries with TLS, and with sslnegotiation direct the check
// that the server selected the protocol postgresql
// (requirePostgresqlProtocol), which reports a panic with crash. It takes out
// of the settings of the session those that the driver took for settings of
// the server (libpqOnly).
func (s tlsSettings) applyToDriver(cfg *pgx.ConnConfig, crash dialect.Crash) {
	for _, h := range driverHosts(cfg) {
		if h.TLSConfig == nil {
			continue
		}
		h.TLSConfig.MinVersion, h.TLSConfig.MaxVersion = s.tlsVersionRange()
		if s.negotiation.value == "direct" {
			h.TLSConfig.VerifyConnection = requirePostgresqlProtocol(h.TLSConfig.VerifyConnection, crash)
		}
	}
	for _, keyword := range libpqOnly {
		delete(cfg.RuntimeParams, keyword)
	}
}

// errNoPostgresqlProtocol is the error of a server that did not select the
// protocol postgresql in a direct handshake of TLS.
var errNoPostgresqlProtocol = errors.New("the server did not select the protocol postgresql in the handshake of TLS, which libpq 17 and later require with sslnegotiation direct")

// requirePostgresqlProtocol returns the check of a handshake of TLS that, as
// libpq 17 and later with sslnegotiation direct, refuses a server that did
// not select the protocol postgresql, which the driver offers and does not
// check, before verify, the check that the driver set, if any. The driver
// also runs the check in a goroutine of its own, for the connection of a
// cancel request, so it reports a panic with crash (ADR-0068).
func requirePostgresqlProtocol(verify func(tls.ConnectionState) error, crash dialect.Crash) func(tls.ConnectionState) error {
	return func(cs tls.ConnectionState) error {
		defer dialect.Recover(crash)
		if cs.NegotiatedProtocol != "postgresql" {
			return errNoPostgresqlProtocol
		}
		if verify != nil {
			return verify(cs)
		}
		return nil
	}
}

// driverHosts returns the host of cfg and those of its fallbacks, each with
// its TLS configuration: those of cfg itself for the first.
func driverHosts(cfg *pgx.ConnConfig) []*pgconn.FallbackConfig {
	first := &pgconn.FallbackConfig{Host: cfg.Host, Port: cfg.Port, TLSConfig: cfg.TLSConfig}
	return append([]*pgconn.FallbackConfig{first}, cfg.Fallbacks...)
}

// checkDriver returns an error when the TLS configuration that the driver
// built, cfg, does not match what kortopi decided for a host over TCP. When
// kortopi verifies the server, the configuration must use TLS and verify the
// chain of the certificate of the server; with verify-full, it must also
// check the name of the host. A configuration that verifies the server, when
// kortopi does or not, must hold authorities of its own, unless sslrootcert
// is system: with none, Go would take those of the system. It does not
// compare the authorities with those of the root certificate file. kortopi
// gives the driver its sslmode and its root certificate file, so this holds;
// the check makes a later difference between them, as after a change of the
// driver, stop the run.
func (s tlsSettings) checkDriver(cfg *pgx.ConnConfig) error {
	mode := s.sslMode()
	for _, h := range driverHosts(cfg) {
		if network, _ := pgconn.NetworkAddress(h.Host, h.Port); network == "unix" {
			continue
		}
		tc := h.TLSConfig
		driverVerifies := tc != nil && (!tc.InsecureSkipVerify || tc.VerifyPeerCertificate != nil)
		var would string
		switch {
		case s.verifies() && tc == nil:
			would = "connect without TLS"
		case s.verifies() && !driverVerifies:
			would = "connect without verifying the server"
		case mode == "verify-full" && (tc.InsecureSkipVerify || tc.ServerName != h.Host):
			would = "verify the server without checking its name"
		case (s.verifies() || driverVerifies) && tc.RootCAs == nil && s.root.value != rootCertSystem:
			would = "verify the server against the authorities of the system, which no setting names"
		default:
			continue
		}
		verb := "verifies"
		if !s.verifies() {
			verb = "does not verify"
		}
		return fmt.Errorf("read the connection settings: kortopi and its driver read the settings of TLS differently: for host %q, with sslmode %s, kortopi %s the server, "+
			"and the driver would %s, so kortopi stops: kortopi does not read these settings as its driver does", h.Host, mode, verb, would)
	}
	return nil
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
	return slices.ContainsFunc(driverHosts(cfg), func(f *pgconn.FallbackConfig) bool { return f.TLSConfig != nil })
}
