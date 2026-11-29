package postgres

import (
	"cmp"
	"context"
	"errors"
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

// hostPasswords returns where the hosts of the connection that o names, whose
// configuration is cfg, take their passwords from, by the settings that the
// driver reads and with the precedence that it gives them: a setting of o,
// then of the service that the settings name, then of the environment. A
// password comes from password of the settings or the service, or from
// PGPASSWORD; the password file from passfile of the settings or the
// service, from PGPASSFILE, or from the home directory.
func (o Options) hostPasswords(cfg *pgx.ConnConfig) (*hostPasswords, error) {
	p := &hostPasswords{database: cfg.Database, user: cfg.User}
	service, err := o.service()
	if err != nil {
		return nil, err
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
	if p.given = setting("password", "PGPASSWORD", ""); p.given != "" {
		return p, nil
	}
	if path := setting("passfile", "PGPASSFILE", homeFile(".pgpass", "pgpass.conf")); path != "" {
		if src, err := os.ReadFile(filepath.Clean(path)); err == nil {
			p.file = src
		}
	}
	return p, nil
}

// service returns the settings of the service that the settings of o, or
// PGSERVICE, name, from the service file of the settings, of
// PGSERVICEFILE, or of the home directory, as the driver reads them, or no
// setting without a service.
func (o Options) service() (map[string]string, error) {
	name := cmp.Or(o.settings["service"], os.Getenv("PGSERVICE"))
	if name == "" {
		return map[string]string{}, nil
	}
	file, err := pgservicefile.ReadServicefile(cmp.Or(o.settings["servicefile"], os.Getenv("PGSERVICEFILE"), homeFile(".pg_service.conf", ".pg_service.conf")))
	if err != nil {
		return nil, errors.New("read the connection settings: the service file, PGSERVICEFILE or ~/.pg_service.conf, cannot be read")
	}
	s, err := file.GetService(name)
	if err != nil {
		return nil, errors.New("read the connection settings: the service that PGSERVICE names is not in the service file, PGSERVICEFILE or ~/.pg_service.conf: correct the name of the service")
	}
	return s.Settings, nil
}

// homeFile returns the path of a file of libpq in the home directory of the
// user, as the driver finds it: unix in the home directory, or windows in
// the directory postgresql of APPDATA on Windows. It is "" when there is no
// such directory.
func homeFile(unix, windows string) string {
	if runtime.GOOS == "windows" {
		if dir := os.Getenv("APPDATA"); dir != "" {
			return filepath.Join(dir, "postgresql", windows)
		}
		return ""
	}
	if dir, err := os.UserHomeDir(); err == nil {
		return filepath.Join(dir, unix)
	}
	return ""
}

// attempt is one attempt of the driver to connect: the network and the
// address that it dials, and the host and the port of the settings whose
// attempt it is.
type attempt struct {
	network, address string
	host             string
	port             uint16
}

// hostAttempts gives each attempt of the driver to connect through a
// configuration the password of its host. The driver makes the attempts one
// after the other: for each host of the configuration and of its fallbacks,
// in their order, the socket of a Unix socket, or each address that the
// lookup of a host name gives. With target_session_attrs prefer-standby, it
// makes again, at the end, the last attempt whose server was not of the
// preferred kind. kortopi records the lookups, takes each dial for the next
// attempt of that list with its address, and sets the password of the
// attempt once its connection is made, before the server asks for it. It is
// safe for concurrent use: a cancel request of the connection dials too.
type hostAttempts struct {
	passwords *hostPasswords
	hosts     []*pgconn.FallbackConfig

	mu sync.Mutex
	// lookups are the addresses of each lookup of a host name, in the order
	// of the calls, and list the attempts, which the first dial lists.
	lookups [][]string
	list    []attempt
	// next is the attempt after the last one dialed, current the attempt
	// that dialed last, and notPreferred the last attempt whose server was
	// not of the preferred kind, or -1.
	next, current, notPreferred int
	// authenticated is the password of the last attempt whose connection was
	// made: once the driver connects, that of the attempt that connected.
	authenticated string
}

// attempts sets cfg up to give each attempt of the driver the password of
// its host, and returns the attempts. When every host gets the same
// password, cfg simply holds it.
func (p *hostPasswords) attempts(cfg *pgx.ConnConfig) *hostAttempts {
	a := &hostAttempts{
		passwords: p,
		hosts:     append([]*pgconn.FallbackConfig{{Host: cfg.Host, Port: cfg.Port, TLSConfig: cfg.TLSConfig}}, cfg.Fallbacks...),
		current:   -1, notPreferred: -1,
	}
	cfg.Password = p.of(cfg.Host, cfg.Port)
	a.authenticated = cfg.Password
	if !slices.ContainsFunc(a.hosts, func(h *pgconn.FallbackConfig) bool { return p.of(h.Host, h.Port) != cfg.Password }) {
		return a
	}
	lookup, dial, after, validate := cfg.LookupFunc, cfg.DialFunc, cfg.AfterNetConnect, cfg.ValidateConnect
	cfg.LookupFunc = func(ctx context.Context, host string) ([]string, error) {
		addrs, err := lookup(ctx, host)
		a.mu.Lock()
		a.lookups = append(a.lookups, addrs)
		a.mu.Unlock()
		return addrs, err
	}
	cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		a.dialing(network, address)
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

// dialing takes a dial for the next attempt of the list with its network and
// address, or, past the list, for the attempt that the driver makes again,
// or for a cancel request, which dials the address of the connection.
func (a *hostAttempts) dialing(network, address string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.list == nil {
		a.list = a.listAttempts()
	}
	is := func(t attempt) bool { return t.network == network && t.address == address }
	if i := slices.IndexFunc(a.list[a.next:], is); i >= 0 {
		a.current, a.next = a.next+i, a.next+i+1
		return
	}
	if a.notPreferred >= 0 && is(a.list[a.notPreferred]) {
		a.current = a.notPreferred
		return
	}
	a.current = slices.IndexFunc(a.list, is)
}

// listAttempts lists the attempts of the driver, as it lists them before its
// first dial: a host that is an absolute path is a Unix socket, and each
// other host has the addresses of its lookup, each with the port of the host
// unless the lookup gives one.
func (a *hostAttempts) listAttempts() []attempt {
	list := []attempt{}
	lookups := a.lookups
	for _, h := range a.hosts {
		if network, address := pgconn.NetworkAddress(h.Host, h.Port); network == "unix" {
			list = append(list, attempt{network: network, address: address, host: h.Host, port: h.Port})
			continue
		}
		if len(lookups) == 0 {
			break
		}
		for _, ip := range lookups[0] {
			port := h.Port
			if host, p, err := net.SplitHostPort(ip); err == nil {
				if n, err := strconv.ParseUint(p, 10, 16); err == nil {
					ip, port = host, uint16(n)
				}
			}
			network, address := pgconn.NetworkAddress(ip, port)
			list = append(list, attempt{network: network, address: address, host: h.Host, port: h.Port})
		}
		lookups = lookups[1:]
	}
	return list
}

// password returns the password of the attempt that dialed last, and keeps it
// as the password of the last attempt whose connection was made.
func (a *hostAttempts) password() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	host, port := a.hosts[0].Host, a.hosts[0].Port
	if a.current >= 0 {
		host, port = a.list[a.current].host, a.list[a.current].port
	}
	a.authenticated = a.passwords.of(host, port)
	return a.authenticated
}

// connected returns the password with which the connection authenticated,
// after the driver connected.
func (a *hostAttempts) connected() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.authenticated
}

// given reports whether the attempt whose error is text had a password: the
// attempt to the address and of the host that the error names, as the driver
// writes them (attemptAddress, attemptHost), or else the first host.
func (a *hostAttempts) given(text string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	address, host := attemptAddress(text), attemptHost(text)
	for _, t := range a.list {
		if t.address == address && t.host == host {
			return a.passwords.of(t.host, t.port) != ""
		}
	}
	return a.passwords.of(a.hosts[0].Host, a.hosts[0].Port) != ""
}
