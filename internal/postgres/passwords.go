package postgres

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/jackc/pgservicefile"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// libpq takes the password of each host of a list from the line of the
// password file that matches that host. The driver looks up the line of the
// first host alone, and sends that password, or none, to every host (issue
// 81). kortopi reads the password file itself, as libpq does, and gives each
// attempt of the driver the password of its host (ADR-0060).

// socketDirectories are the directories in which the driver looks for the
// socket of a server when no host is given, and takes the first that exists.
// libpq matches a Unix socket in its default directory to the host name
// localhost of the password file, and kortopi takes each of these for that
// directory.
var socketDirectories = []string{"/var/run/postgresql", "/private/tmp", "/tmp"}

// passfileHost returns the host name that the lines of the password file
// match for the host of a connection, as libpq matches it: localhost for no
// host and for a Unix socket in a default directory (socketDirectories), and
// the host as it is otherwise, also the directory of another Unix socket.
func passfileHost(host string) string {
	if host == "" || slices.Contains(socketDirectories, host) {
		return "localhost"
	}
	return host
}

// passwordFromFile returns the password of the first line of the password
// file src that matches host, port, database, and user, and whether a line
// matches, as libpq reads the file:
//
//   - Each line is host:port:database:user:password. A line that starts with
//     # is a comment, and the carriage returns and the line feed at the end
//     of a line are not part of it.
//   - Each of the first four fields matches its value exactly, or anything
//     when the field is * alone. A backslash makes the character after it
//     part of the field, such as a colon or a backslash.
//   - The password is the rest of the line up to a colon that no backslash
//     escapes, without its backslashes. An empty password is no password.
//
// Without a database or a user, no line matches. host is the host name that
// passfileHost returns.
func passwordFromFile(src []byte, host, port, database, user string) (string, bool) {
	if database == "" || user == "" {
		return "", false
	}
	for line := range strings.SplitSeq(string(src), "\n") {
		line = strings.TrimRight(line, "\r\n")
		if line == "" || line[0] == '#' {
			continue
		}
		rest, ok := line, true
		for _, value := range [...]string{host, port, database, user} {
			if rest, ok = matchField(rest, value); !ok {
				break
			}
		}
		if ok {
			return unescapePassword(rest), true
		}
	}
	return "", false
}

// matchField matches the field at the start of line against value, as
// pwdfMatchesString of libpq does, and returns the rest of the line after the
// colon that ends the field.
func matchField(line, value string) (string, bool) {
	if strings.HasPrefix(line, "*:") {
		return line[2:], true
	}
	v := 0
	for i := 0; i < len(line); i++ {
		escaped := false
		if line[i] == '\\' {
			if i++; i == len(line) {
				return "", false
			}
			escaped = true
		}
		if line[i] == ':' && !escaped && v == len(value) {
			return line[i+1:], true
		}
		if v == len(value) || line[i] != value[v] {
			return "", false
		}
		v++
	}
	return "", false
}

// unescapePassword returns the password at the start of s, up to a colon
// that no backslash escapes, without its backslashes, as libpq reads it.
func unescapePassword(s string) string {
	var b strings.Builder
	for i := 0; i < len(s) && s[i] != ':'; i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// hostPasswords is where the hosts of a connection take their passwords
// from, as libpq takes them: a password that the settings give goes to every
// host, and the password file is then not read; otherwise each host gets
// the password of the line of the password file that matches it.
type hostPasswords struct {
	// given is the password of the settings, or "" for none.
	given string
	// file is the content of the password file, or nil when the settings
	// give a password or the file cannot be read, which gives no password.
	file []byte
	// database and user are those of the connection, which the lines of the
	// password file match.
	database, user string
}

// of returns the password of host and port.
func (p *hostPasswords) of(host string, port uint16) string {
	if p.given != "" || p.file == nil {
		return p.given
	}
	password, _ := passwordFromFile(p.file, passfileHost(host), strconv.Itoa(int(port)), p.database, p.user)
	return password
}

// libpqFiles are the paths that the driver takes by default for the password
// file and the service file.
type libpqFiles struct {
	passfile, servicefile string
}

// defaultFiles returns the password file and the service file that the
// driver takes by default on the system goos, as its defaultSettings does,
// with the value of the environment variable APPDATA, the home directory
// home, "" when there is none, and exists, which tells whether a file is
// there. On Windows, the files are in the directory postgresql of APPDATA,
// and the service file is ~/.pg_service.conf when APPDATA is not set, or
// when the file of APPDATA does not exist and that one does. Elsewhere,
// they are ~/.pgpass and ~/.pg_service.conf.
func defaultFiles(goos, appData, home string, exists func(string) bool) libpqFiles {
	var f libpqFiles
	if goos != "windows" {
		if home != "" {
			f.passfile, f.servicefile = filepath.Join(home, ".pgpass"), filepath.Join(home, ".pg_service.conf")
		}
		return f
	}
	if appData != "" {
		f.passfile, f.servicefile = filepath.Join(appData, "postgresql", "pgpass.conf"), filepath.Join(appData, "postgresql", ".pg_service.conf")
	}
	if home != "" {
		homeService := filepath.Join(home, ".pg_service.conf")
		if f.servicefile == "" || (!exists(f.servicefile) && exists(homeService)) {
			f.servicefile = homeService
		}
	}
	return f
}

// systemDefaultFiles returns the files of defaultFiles for this process.
func systemDefaultFiles() libpqFiles {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	return defaultFiles(runtime.GOOS, os.Getenv("APPDATA"), home, func(path string) bool {
		_, err := fs.Stat(os.DirFS(filepath.Dir(path)), filepath.Base(path))
		return err == nil
	})
}

// hostPasswords returns where the hosts of the connection that o names, whose
// configuration is cfg, take their passwords from, by the settings that the
// driver reads and with the precedence that it gives them: a setting of o,
// then of the service that the settings name, then of the environment, then
// the default of the driver. A password comes from password of the settings
// or the service, or from PGPASSWORD; the password file from passfile of the
// settings or the service, from PGPASSFILE, or from the default.
//
// It returns nil, so that every host gets the one password that the driver
// found, as before (ADR-0060), when kortopi cannot read the files as the
// driver did: when the service file or the password file is not a regular
// file, such as a pipe, which the driver has read already and which another
// read would find empty or wait on, and libpq reads only a regular file; and
// when kortopi cannot stat or read one of them, as when it is gone since the
// driver read it.
func (o Options) hostPasswords(cfg *pgx.ConnConfig) *hostPasswords {
	defaults := systemDefaultFiles()
	service, ok := o.service(defaults)
	if !ok {
		return nil
	}
	setting := func(keyword, env, fallback string) string {
		if v, ok := o.settings[keyword]; ok {
			return v
		}
		if v, ok := service[keyword]; ok {
			return v
		}
		return cmp.Or(os.Getenv(env), fallback)
	}
	p := &hostPasswords{database: cfg.Database, user: cfg.User}
	if p.given = setting("password", "PGPASSWORD", ""); p.given != "" {
		return p
	}
	path := setting("passfile", "PGPASSFILE", defaults.passfile)
	if !isRegularFile(path) {
		return nil
	}
	src, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil
	}
	p.file = src
	return p
}

// isRegularFile reports whether path names a regular file, also through a
// symbolic link, which kortopi can stat.
func isRegularFile(path string) bool {
	if path == "" {
		return false
	}
	info, err := fs.Stat(os.DirFS(filepath.Dir(path)), filepath.Base(path))
	return err == nil && info.Mode().IsRegular()
}

// service returns the settings of the service that the settings of o, or
// PGSERVICE, name, from the service file of the settings, of
// PGSERVICEFILE, or of defaults, as the driver reads them, no setting
// without a service, and false when it cannot read them, also when the
// service file is not a regular file, which it does not open.
func (o Options) service(defaults libpqFiles) (map[string]string, bool) {
	name := cmp.Or(o.settings["service"], os.Getenv("PGSERVICE"))
	if name == "" {
		return map[string]string{}, true
	}
	path := cmp.Or(o.settings["servicefile"], os.Getenv("PGSERVICEFILE"), defaults.servicefile)
	if !isRegularFile(path) {
		return nil, false
	}
	file, err := pgservicefile.ReadServicefile(filepath.Clean(path))
	if err != nil {
		return nil, false
	}
	s, err := file.GetService(name)
	if err != nil {
		return nil, false
	}
	return s.Settings, true
}

// hostEntry is a host of a configuration or of its fallbacks, with its port
// and its password.
type hostEntry struct {
	host     string
	port     uint16
	password string
}

// attempt is one attempt of the driver to connect: the network and the
// address that it dials, and the host of the settings whose attempt it is,
// with its port and its password.
type attempt struct {
	network, address string
	hostEntry
}

// sentPassword is the password that an attempt to an address sent, and the
// host of the attempt, or "" when kortopi could not place the attempt.
type sentPassword struct {
	address, host, password string
}

// hostAttempts gives each attempt of the driver to connect through a
// configuration the password of its host, which it holds for each host of
// the list, and no other line of the password file. The driver makes the
// attempts one after the other: for each host of the configuration and of
// its fallbacks, in their order, the socket of a Unix socket, or each
// address that the lookup of a host name gives. With target_session_attrs
// prefer-standby, it makes again, at the end, the last attempt whose server
// was not of the preferred kind.
//
// kortopi records the addresses of each lookup by the host name that it
// looks up, takes each dial for the next attempt of that list with its
// address, and sets the password of the attempt once its connection is made,
// before the server asks for it. A dial that it cannot place among the
// attempts gets no password. The driver dials an attempt with the context of
// the connect, which carries the attempts (attemptsContext), and a cancel
// request with a context of its own, also from another goroutine while the
// next attempt dials: a dial without the attempts in its context is no
// attempt. It is safe for concurrent use.
type hostAttempts struct {
	hosts []hostEntry
	// hooked is true when the hosts get different passwords, so that the
	// functions of the driver are wrapped.
	hooked bool

	mu sync.Mutex
	// lookups are the addresses of each lookup, by the host name that the
	// driver looked up, in the order of its calls, and list the attempts,
	// which the first dial lists.
	lookups map[string][][]string
	list    []attempt
	// next is the attempt after the last one placed, current the attempt
	// that dialed last, or -1 when kortopi could not place it, and
	// notPreferred the last attempt whose server was not of the preferred
	// kind, or -1. dialed is the address that the last attempt dialed.
	next, current, notPreferred int
	dialed                      string
	// sent holds the password that each attempt whose connection was made
	// sent, in the order of the attempts, and authenticated the last of them:
	// once the driver connects, that of the attempt that connected.
	sent          []sentPassword
	authenticated string
	// done is true once the driver has connected or given up: a later dial
	// is a cancel request of the session.
	done bool
}

// attemptsKey is the key of the attempts of a connect in its context.
type attemptsKey struct{}

// attemptsContext returns the context of the connect of the attempts a: the
// driver dials each attempt with a context derived from it.
func attemptsContext(ctx context.Context, a *hostAttempts) context.Context {
	return context.WithValue(ctx, attemptsKey{}, a)
}

// attempts sets cfg up to give each attempt of the driver the password of
// its host, and returns the attempts, whose connect runs with the context of
// attemptsContext. When every host gets the same password, cfg simply holds
// it. The passwords of the hosts are taken from p once: the attempts hold no
// other line of the password file.
func (p *hostPasswords) attempts(cfg *pgx.ConnConfig) *hostAttempts {
	a := &hostAttempts{current: -1, notPreferred: -1, lookups: make(map[string][][]string)}
	for _, h := range append([]*pgconn.FallbackConfig{{Host: cfg.Host, Port: cfg.Port}}, cfg.Fallbacks...) {
		a.hosts = append(a.hosts, hostEntry{host: h.Host, port: h.Port, password: p.of(h.Host, h.Port)})
	}
	cfg.Password = a.hosts[0].password
	a.authenticated = cfg.Password
	if !slices.ContainsFunc(a.hosts, func(h hostEntry) bool { return h.password != cfg.Password }) {
		return a
	}
	a.hooked = true
	lookup, dial, after, validate := cfg.LookupFunc, cfg.DialFunc, cfg.AfterNetConnect, cfg.ValidateConnect
	cfg.LookupFunc = func(ctx context.Context, host string) ([]string, error) {
		addrs, err := lookup(ctx, host)
		a.mu.Lock()
		a.lookups[host] = append(a.lookups[host], addrs)
		a.mu.Unlock()
		return addrs, err
	}
	cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		if ctx.Value(attemptsKey{}) == a {
			a.dialing(network, address)
		}
		return dial(ctx, network, address)
	}
	cfg.AfterNetConnect = func(ctx context.Context, config *pgconn.Config, conn net.Conn) (net.Conn, error) {
		config.Password = a.password()
		if after != nil {
			return after(ctx, config, conn)
		}
		return conn, nil
	}
	if validate != nil {
		cfg.ValidateConnect = func(ctx context.Context, conn *pgconn.PgConn) error {
			err := validate(ctx, conn)
			if notPreferred := (*pgconn.NotPreferredError)(nil); errors.As(err, &notPreferred) {
				a.mu.Lock()
				a.notPreferred = a.current
				a.mu.Unlock()
			}
			return err
		}
	}
	return a
}

// dialing places a dial among the attempts: the next attempt of the list
// with its network and address, or, past the list, the attempt that the
// driver makes again. A dial that it cannot place is the current attempt
// with no password. A dial after the driver connected or gave up is no
// attempt.
func (a *hostAttempts) dialing(network, address string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.done {
		return
	}
	if a.list == nil {
		a.list = a.listAttempts()
	}
	a.dialed = address
	is := func(t attempt) bool { return t.network == network && t.address == address }
	switch i := slices.IndexFunc(a.list[a.next:], is); {
	case i >= 0:
		a.current, a.next = a.next+i, a.next+i+1
	case a.notPreferred >= 0 && is(a.list[a.notPreferred]):
		a.current = a.notPreferred
	default:
		a.current = -1
	}
}

// listAttempts lists the attempts of the driver, as it lists them before its
// first dial: a host that is an absolute path is a Unix socket, and each
// other host has the addresses that the lookup of its name gave, each with
// the port of the host unless the lookup gives one. The driver looks up each
// host of the list, so the nth host of a name takes the nth lookup of that
// name, or the last when there are fewer; a host whose name the driver did
// not look up, or whose lookup failed, has no attempt.
func (a *hostAttempts) listAttempts() []attempt {
	list := []attempt{}
	seen := make(map[string]int)
	for _, h := range a.hosts {
		if network, address := pgconn.NetworkAddress(h.host, h.port); network == "unix" {
			list = append(list, attempt{network: network, address: address, hostEntry: h})
			continue
		}
		lookups := a.lookups[h.host]
		n := seen[h.host]
		seen[h.host]++
		if len(lookups) == 0 {
			continue
		}
		for _, ip := range lookups[min(n, len(lookups)-1)] {
			port := h.port
			if host, p, err := net.SplitHostPort(ip); err == nil {
				if parsed, err := strconv.ParseUint(p, 10, 16); err == nil {
					ip, port = host, uint16(parsed)
				}
			}
			network, address := pgconn.NetworkAddress(ip, port)
			list = append(list, attempt{network: network, address: address, hostEntry: h})
		}
	}
	return list
}

// password returns the password of the attempt that dialed last, none for an
// attempt that kortopi could not place, and records it as the password that
// the attempt sends.
func (a *hostAttempts) password() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := sentPassword{address: a.dialed}
	if a.current >= 0 {
		s.host, s.password = a.list[a.current].host, a.list[a.current].password
	}
	a.sent = append(a.sent, s)
	a.authenticated = s.password
	return s.password
}

// finish marks the end of the attempts of the driver, after it connected or
// gave up.
func (a *hostAttempts) finish() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.done = true
}

// connected returns the password with which the connection authenticated,
// after the driver connected.
func (a *hostAttempts) connected() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.authenticated
}

// given reports whether the attempt whose error is text sent a password: the
// last attempt to the address that the error names, of the host that it
// names, as the driver writes them (attemptAddress, attemptHost), or one
// that kortopi could not place. An attempt that sent nothing, as one whose
// connection was not made, sent no password.
func (a *hostAttempts) given(text string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.hooked {
		return a.hosts[0].password != ""
	}
	address, host := attemptAddress(text), attemptHost(text)
	for _, s := range slices.Backward(a.sent) {
		if s.address == address && (s.host == host || s.host == "") {
			return s.password != ""
		}
	}
	return false
}
