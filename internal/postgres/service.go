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
	"strconv"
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
		stat: func(name string) (fs.FileMode, error) {
			if name == "" {
				return 0, fs.ErrNotExist
			}
			info, err := fs.Stat(os.DirFS(filepath.Dir(name)), filepath.Base(name))
			if err != nil {
				return 0, err
			}
			return info.Mode(), nil
		},
		readFile: func(name string) ([]byte, error) {
			return os.ReadFile(filepath.Clean(name))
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
// cannot know the settings with which the driver connects. It stops too on a
// service that libpq and the driver read differently (read).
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

// read returns the settings of the service s from its file, as libpq reads
// them (libpqService), or the error that kept kortopi from reading them: a
// *serviceRefusal, or the error of a file that does not exist, cannot be
// read, or lacks the service. The driver reads the file with another module,
// whose rules differ from those of libpq, so read parses it with that module
// too, and refuses a service for which the two give different settings.
func (s libpqService) read(p platform) (map[string]string, error) {
	mode, err := p.stat(s.file)
	if err != nil {
		return nil, err
	}
	if !mode.IsRegular() {
		return nil, refuseService("the service file %s, %s, is not a regular file: "+
			"kortopi reads the settings of TLS and the passwords of a service itself, before its driver, and so reads only a regular file, which reads the same twice: "+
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
	file, err := pgservicefile.ParseServicefile(bytes.NewReader(src))
	if err != nil {
		return nil, refuseService("the driver of kortopi cannot read the service file %s: %v: correct the line", quoteFile(s.file), err)
	}
	var driver map[string]string
	if found, err := file.GetService(s.name); err == nil {
		driver = found.Settings
	}
	if settings == nil && driver == nil {
		return nil, fmt.Errorf("service %q is not in the service file %s", s.name, quoteFile(s.file))
	}
	keywords := append(slices.Collect(maps.Keys(settings)), slices.Collect(maps.Keys(driver))...)
	slices.Sort(keywords)
	var differ []string
	for _, keyword := range slices.Compact(keywords) {
		v, ok := settings[keyword]
		w, same := driver[keyword]
		if ok != same || v != w {
			differ = append(differ, strconv.Quote(keyword))
		}
	}
	if len(differ) > 0 {
		return nil, refuseService("libpq and the driver of kortopi read service %q of the service file %s differently, for %s: "+
			"write the service in one section, set each keyword once, as keyword=value without spaces around the =, and start each section with a line that holds [name] alone",
			s.name, quoteFile(s.file), strings.Join(differ, ", "))
	}
	return settings, nil
}

// libpqSettings returns the settings of the service s in the service file
// src, as parseServiceFile of libpq 15 to 18 reads them, or nil when the file
// lacks the service. libpq reads the file line by line: a line of 1023 bytes
// or more is an error; white space at both ends of a line is not part of it;
// an empty line and one that starts with # are skipped. A line that starts
// with [ starts a section, which is that of the service when the name of the
// service follows the [ and a ] follows the name, and ends the section of
// the service, after which libpq reads no more. In the section of the
// service, a line is keyword=value, split at the first =, with the white
// space around the = kept; a line without = is an error, and so is the
// keyword service. The first value of a keyword wins. libpq also refuses a
// keyword that it does not know, which kortopi does not check: the driver
// sends such a keyword to the server.
func (s libpqService) libpqSettings(src []byte) (map[string]string, error) {
	const space = " \t\n\v\f\r"
	var settings map[string]string
	for i, raw := range strings.SplitAfter(string(src), "\n") {
		if len(raw) >= 1023 {
			return nil, refuseService("line %d of the service file %s is 1023 bytes or longer, which libpq does not read: shorten the line", i+1, quoteFile(s.file))
		}
		line := strings.Trim(raw, space)
		switch {
		case line == "" || line[0] == '#':
			continue
		case line[0] == '[' && settings != nil:
			return settings, nil
		case line[0] == '[':
			if rest, ok := strings.CutPrefix(line[1:], s.name); ok && strings.HasPrefix(rest, "]") {
				settings = map[string]string{}
			}
			continue
		case settings == nil:
			continue
		}
		keyword, value, ok := strings.Cut(line, "=")
		switch {
		case !ok:
			return nil, refuseService(`line %d of service %q in the service file %s has no "=", which libpq does not read: write it as keyword=value`, i+1, s.name, quoteFile(s.file))
		case keyword == "service":
			return nil, refuseService("line %d of service %q in the service file %s sets service, which libpq does not allow in a service: remove the line", i+1, s.name, quoteFile(s.file))
		}
		if _, set := settings[keyword]; !set {
			settings[keyword] = value
		}
	}
	return settings, nil
}
