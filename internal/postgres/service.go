package postgres

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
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
// service whose section the file holds more than once, or that sets a
// keyword more than once: libpq takes the first, and the driver the last
// (repeatsInService).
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
// read: one that is not a regular file, or that libpq and the driver would
// read differently.
type serviceRefusal struct {
	msg string
}

func (e *serviceRefusal) Error() string {
	return e.msg
}

// read returns the settings of the service s from its file, or the error
// that kept kortopi from reading them: a *serviceRefusal, or the error of a
// file that does not exist, cannot be read, does not parse, or lacks the
// service.
func (s libpqService) read(p platform) (map[string]string, error) {
	mode, err := p.stat(s.file)
	if err != nil {
		return nil, err
	}
	if !mode.IsRegular() {
		return nil, &serviceRefusal{msg: fmt.Sprintf("read the connection settings: the service file %s, %s, is not a regular file: "+
			"kortopi reads the settings of TLS and the passwords of a service itself, before its driver, and so reads only a regular file, which reads the same twice: "+
			"give the service in a regular file", quoteFile(s.file), s.from)}
	}
	src, err := p.readFile(s.file)
	if err != nil {
		return nil, err
	}
	if err := repeatsInService(src, s.name, s.file); err != nil {
		return nil, err
	}
	file, err := pgservicefile.ParseServicefile(bytes.NewReader(src))
	if err != nil {
		return nil, err
	}
	found, err := file.GetService(s.name)
	if err != nil {
		return nil, err
	}
	return found.Settings, nil
}

// repeatsInService returns the error of a service file src that holds the
// section of service name more than once, or a section of it that sets a
// keyword more than once. libpq reads the first section of a name, and the
// first value of a keyword in it; the module with which the driver reads the
// file, and kortopi with it, merges the sections of a name, and keeps the
// last value. The two would then connect with different settings: one
// verify-full, the other disable, say. It reads the lines as the module
// does: trimmed of white space, without the empty ones and the comments, a
// section as [name], and a setting as keyword=value.
func repeatsInService(src []byte, name, file string) error {
	sections := 0
	in := false
	var keywords []string
	for line := range strings.SplitSeq(string(src), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
			continue
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			if in = line[1:len(line)-1] == name; in {
				if sections++; sections > 1 {
					return &serviceRefusal{msg: fmt.Sprintf("read the connection settings: the service file %s holds service %q more than once: "+
						"libpq reads the first section of a service, and kortopi, as its driver reads the file, all of them, the last value of each setting winning, "+
						"so the two would connect with different settings: keep one section of service %q", quoteFile(file), name, name)}
				}
			}
		case in:
			keyword, _, _ := strings.Cut(line, "=")
			keyword = strings.TrimSpace(keyword)
			if slices.Contains(keywords, keyword) {
				return &serviceRefusal{msg: fmt.Sprintf("read the connection settings: service %q of the service file %s sets %s more than once: "+
					"libpq takes the first value, and kortopi, as its driver reads the file, the last, "+
					"so the two would connect with different settings: keep one line of %s in the service", name, quoteFile(file), keyword, keyword)}
			}
			keywords = append(keywords, keyword)
		}
	}
	return nil
}
