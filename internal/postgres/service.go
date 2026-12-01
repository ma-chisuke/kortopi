package postgres

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/jackc/pgservicefile"
)

// kortopi reads some settings of a connection itself, besides the driver:
// the root certificate (ADR-0062) and the passwords of the hosts (ADR-0060).
// It reads them as libpq does, with the precedence that the driver gives
// them: a setting of the dialect, then of the service, then of the
// environment, then the default. It reads the service file once for a
// connection, before the driver does, and only when it is a regular file.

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
	// stat returns the mode of the file at name, through a symbolic link, or
	// an error when kortopi cannot stat it, as when there is none.
	stat func(name string) (fs.FileMode, error)
	// readFile returns the content of the file at name.
	readFile func(name string) ([]byte, error)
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
		// stat and readFile take name as libpq and the driver open it. Outside
		// Windows, the system follows a symbolic link before the .. after it,
		// where a clean of the path alone would drop the link and the ..
		// together; Windows resolves .. in the text of the path, as a clean
		// does, before it follows a link.
		stat: func(name string) (fs.FileMode, error) {
			if name == "" {
				return 0, fs.ErrNotExist
			}
			info, err := os.Stat(name)
			if err != nil {
				return 0, err
			}
			return info.Mode(), nil
		},
		readFile: func(name string) ([]byte, error) {
			path := name
			if runtime.GOOS != "windows" {
				var err error
				if path, err = filepath.EvalSymlinks(name); err != nil {
					return nil, err
				}
			}
			return os.ReadFile(filepath.Clean(path))
		},
	}
}

// platform returns the platform of the connection that o names: that of
// the process, with the home directory of a test in place of HOME,
// USERPROFILE, and APPDATA when o has one.
func (o Options) platform() platform {
	p := hostPlatform()
	if o.home != "" {
		getenv := p.getenv
		p.getenv = func(key string) string {
			if key == "HOME" || key == "USERPROFILE" || key == "APPDATA" {
				return o.home
			}
			return getenv(key)
		}
	}
	return p
}

// exists reports whether there is a file at name.
func (p platform) exists(name string) bool {
	_, err := p.stat(name)
	return err == nil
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

// defaultFiles returns the files of defaultFiles on p, with the home
// directory that the driver takes: HOME, or USERPROFILE on Windows.
func (p platform) defaultFiles() libpqFiles {
	home := p.getenv("HOME")
	if p.goos == "windows" {
		home = p.getenv("USERPROFILE")
	}
	return defaultFiles(p.goos, p.getenv("APPDATA"), home, p.exists)
}

// libpqService is the service of a connection, as kortopi reads it.
type libpqService struct {
	// name is the service that the settings or PGSERVICE name, or "" for
	// none.
	name string
	// file is the service file that the driver reads, and from names it for
	// messages.
	file, from string
	// settings are the settings of the service, or none without one.
	settings map[string]string
	// unread says why kortopi could not read the service: the service file
	// does not exist or cannot be read, does not parse, or lacks the
	// service. The driver then stops on it, with its own error.
	unread error
}

// readService reads the service of a connection: the one that settings, the
// settings of the dialect, or PGSERVICE name, from the service file that the
// settings or PGSERVICEFILE name, or from the default one of the driver.
//
// It stops, before the driver reads anything, on a service file that is not
// a regular file, such as a pipe of PGSERVICEFILE=<(...): the driver would
// read it again, and find it empty, or wait for a writer, so that kortopi
// cannot know the settings with which the driver connects. It stops too on
// the service file that the driver reads on Windows in the home directory,
// which libpq never reads, on a file that is not plain (libpqSettings), and
// on a service that libpq and the driver read differently (read).
func readService(settings map[string]string, p platform) (libpqService, error) {
	s := libpqService{name: cmp.Or(settings["service"], p.getenv("PGSERVICE"))}
	if s.name == "" {
		return s, nil
	}
	switch {
	case settings["servicefile"] != "":
		s.file, s.from = settings["servicefile"], "which PGSERVICEFILE names"
	case p.getenv("PGSERVICEFILE") != "":
		s.file, s.from = p.getenv("PGSERVICEFILE"), "which PGSERVICEFILE names"
	default:
		s.file, s.from = p.defaultFiles().servicefile, "the default one"
		if home := p.getenv("USERPROFILE"); p.goos == "windows" && home != "" && s.file == filepath.Join(home, ".pg_service.conf") && p.exists(s.file) {
			return s, refuseService(`the service file %s is the one that the driver of kortopi reads on Windows when there is none in the application data of the user, and libpq never reads it: `+
				`move it to %%APPDATA%%\postgresql\.pg_service.conf, where libpq looks for it, or name it in PGSERVICEFILE`, quoteFile(s.file))
		}
	}
	settings, err := s.read(p)
	if refusal := (*serviceRefusal)(nil); errors.As(err, &refusal) {
		return s, err
	}
	// A service file that kortopi cannot read is no refusal: the driver
	// reads it too, and stops on it with its own error.
	s.settings, s.unread = settings, err
	return s, nil
}

// serviceRefusal is the error of a service file that kortopi refuses to
// read: one that is not a regular file, that libpq does not read, or that
// libpq and the driver read differently.
type serviceRefusal struct {
	msg string
}

func (e *serviceRefusal) Error() string {
	return e.msg
}

// refuseService returns a *serviceRefusal with the message of format and args.
func refuseService(format string, args ...any) error {
	return &serviceRefusal{msg: "read the connection settings: " + fmt.Sprintf(format, args...)}
}

// read returns the settings of the service s from its file, as kortopi reads
// them (libpqSettings), or the error that kept kortopi from reading them: a
// *serviceRefusal, or the error of a file that does not exist, cannot be
// read, or lacks the service. The driver reads the file with another module,
// whose rules differ from those of libpq, so read parses it with that module
// too, and refuses a service for which the two give different settings. On
// a file that libpqSettings accepts, they can differ only in the value of a
// keyword: one that is set twice, or whose value starts with white space,
// or ends with white space of Unicode that the C locale does not hold.
func (s libpqService) read(p platform) (map[string]string, error) {
	mode, err := p.stat(s.file)
	if err != nil {
		return nil, err
	}
	if !mode.IsRegular() {
		return nil, refuseService("the service file %s, %s, is not a regular file: "+
			"kortopi reads the settings of TLS and the passwords of a service itself, before its driver, and so reads only a regular file, which reads the same twice unless something changes it in between: "+
			"give the service in a regular file", quoteFile(s.file), s.from)
	}
	src, err := p.readFile(s.file)
	if err != nil {
		return nil, err
	}
	settings, err := s.libpqSettings(src)
	if err != nil {
		return nil, err
	}
	if settings == nil {
		return nil, fmt.Errorf("service %q is not in the service file %s", s.name, quoteFile(s.file))
	}
	file, err := pgservicefile.ParseServicefile(bytes.NewReader(src))
	if err != nil {
		return nil, refuseService("the driver of kortopi cannot read the service file %s: %v: correct the line", quoteFile(s.file), err)
	}
	var driver map[string]string
	if found, err := file.GetService(s.name); err == nil {
		driver = found.Settings
	}
	keywords := append(slices.Collect(maps.Keys(settings)), slices.Collect(maps.Keys(driver))...)
	slices.Sort(keywords)
	var differ []string
	for _, keyword := range slices.Compact(keywords) {
		v, ok := settings[keyword]
		w, same := driver[keyword]
		if ok != same || v != w {
			differ = append(differ, keyword)
		}
	}
	if len(differ) > 0 {
		return nil, refuseService("libpq and the driver of kortopi read the value of %s in service %q of the service file %s differently: "+
			"set each keyword once, and write its value right after the =, without white space around it",
			strings.Join(differ, ", "), s.name, quoteFile(s.file))
	}
	return settings, nil
}

// libpqKeywords are the keywords of a connection that libpq 18 knows, those
// of PQconninfoOptions, which hold those of libpq 15 to 17. libpq compares
// the keyword of a line of a service with them exactly.
var libpqKeywords = []string{
	"service", "user", "password", "passfile", "channel_binding", "connect_timeout", "dbname", "host", "hostaddr", "port",
	"client_encoding", "options", "application_name", "fallback_application_name", "keepalives", "keepalives_idle",
	"keepalives_interval", "keepalives_count", "tcp_user_timeout", "sslmode", "sslnegotiation", "sslcompression", "sslcert",
	"sslkey", "sslcertmode", "sslpassword", "sslrootcert", "sslcrl", "sslcrldir", "sslsni", "requirepeer", "require_auth",
	"min_protocol_version", "max_protocol_version", "ssl_min_protocol_version", "ssl_max_protocol_version", "gssencmode",
	"krbsrvname", "gsslib", "gssdelegation", "replication", "target_session_attrs", "load_balance_hosts",
	"scram_client_key", "scram_server_key", "oauth_issuer", "oauth_client_id", "oauth_client_secret", "oauth_scope", "sslkeylogfile",
}

// isControl reports whether r is a control byte that a service file may not
// hold: one of 0x00 to 0x1F, other than tab, line feed, and carriage return,
// or 0x7F.
func isControl(r rune) bool {
	return (r < 0x20 && r != '\t' && r != '\n' && r != '\r') || r == 0x7f
}

// libpqSettings returns the settings of the service s in the service file
// src, or nil when the file lacks the service. kortopi reads the file line
// by line, as libpq does, without the white space of the C locale at both
// ends of a line; it skips an empty line and one that starts with #, and
// takes the first value of a keyword, as libpq does. It accepts only a plain
// file, for which kortopi knows no difference between libpq and the module
// of the driver, and refuses:
//   - anywhere in the file, a control byte other than tab, line feed, and
//     carriage return, such as a NUL byte, at which libpq ends the line and
//     the module does not, or 0x1A, at which libpq ends the file on Windows;
//     a line that starts with a byte of 0x80 or above, which libpq in some
//     locales, or the module, may take for white space; and a line that
//     starts with [ and is not [name] alone, which the two read as sections
//     of different names, or as a section and a setting;
//   - up to the end of the first section of the service, where libpq stops
//     reading, a line of 1023 bytes or more, counting its end of line, which
//     libpq refuses;
//   - a second section of the service, which the module reads in place of
//     the first;
//   - in the section of the service: a line that starts with ldap, which
//     libpq built with LDAP takes for a lookup of the settings; a line without
//     =; white space before the =, which libpq takes for part of the keyword,
//     and the module drops; the keyword service; a keyword that libpq 18 does
//     not know (libpqKeywords), which libpq refuses; a keyword that kortopi
//     does not support in a service (unsupportedKeywords); and a keyword
//     without a value, which libpq takes over the environment.
func (s libpqService) libpqSettings(src []byte) (map[string]string, error) {
	const space = " \t\n\v\f\r"
	file := quoteFile(s.file)
	var settings map[string]string
	// in is true in the section of the service, and reading while libpq
	// reads the file.
	in, reading := false, true
	for i, raw := range strings.SplitAfter(string(src), "\n") {
		n, line := i+1, strings.Trim(raw, space)
		switch {
		case strings.IndexFunc(raw, isControl) >= 0:
			return nil, refuseService("line %d of the service file %s holds a control byte other than tab, line feed, and carriage return, "+
				"such as a NUL byte, at which libpq ends the line, or 0x1A, at which libpq ends the file on Windows: remove the byte", n, file)
		case reading && len(raw) >= 1023:
			return nil, refuseService("line %d of the service file %s is 1023 bytes or longer, counting its end of line, which libpq refuses: shorten the line", n, file)
		case line != "" && line[0] >= 0x80:
			return nil, refuseService("line %d of the service file %s starts with a byte that is not ASCII, which libpq in some locales, or the driver of kortopi, may take for white space: "+
				"start the line with an ASCII character", n, file)
		case line == "" || line[0] == '#':
			continue
		case line[0] == '[' && strings.IndexByte(line, ']') != len(line)-1:
			return nil, refuseService("line %d of the service file %s starts with [ and is not [name] alone, which libpq and the driver of kortopi read differently: "+
				"write the name of the section between [ and ], and nothing after the ]", n, file)
		case line[0] == '[':
			reading = reading && !in
			in = line[1:len(line)-1] == s.name
			if in && settings != nil {
				return nil, refuseService("line %d of the service file %s starts a second section of service %q, which libpq does not read and the driver of kortopi reads in place of the first: "+
					"write the service in one section", n, file, s.name)
			}
			if in {
				settings = map[string]string{}
			}
			continue
		case !in:
			continue
		}
		keyword, value, ok := strings.Cut(line, "=")
		switch {
		case strings.HasPrefix(line, "ldap"):
			return nil, refuseService("line %d of service %q in the service file %s starts with ldap, which libpq takes for a lookup of the settings in LDAP, and kortopi cannot do one: "+
				"write the settings in the service file instead", n, s.name, file)
		case !ok:
			return nil, refuseService(`line %d of service %q in the service file %s has no "=", which libpq refuses: write it as keyword=value`, n, s.name, file)
		case strings.TrimRight(keyword, " \t") != keyword:
			return nil, refuseService("line %d of service %q in the service file %s has white space before the =, which libpq takes for part of the keyword: "+
				"write it as keyword=value, without white space before the =", n, s.name, file)
		case keyword == "service":
			return nil, refuseService("line %d of service %q in the service file %s sets service, which libpq does not allow in a service: remove the line", n, s.name, file)
		case !slices.Contains(libpqKeywords, keyword):
			return nil, refuseService("line %d of service %q in the service file %s sets a keyword that libpq 18 does not know, which libpq refuses: "+
				"write a keyword of libpq, which libpq compares exactly, in lower case, or remove the line", n, s.name, file)
		case slices.Contains(unsupportedKeywords, keyword):
			return nil, refuseService("line %d of service %q in the service file %s sets %s, a setting of libpq that kortopi does not support in a service: remove the line",
				n, s.name, file, keyword)
		case value == "":
			return nil, refuseService("line %d of service %q in the service file %s gives %s no value, and libpq takes the empty value over the environment: "+
				"give it a value, or remove the line", n, s.name, file, keyword)
		}
		if _, set := settings[keyword]; !set {
			settings[keyword] = value
		}
	}
	return settings, nil
}
