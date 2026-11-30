//go:build unix

package postgres

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// pipeOnce makes a named pipe at path, which one writer writes content into
// once, as a shell gives with <(...): the driver reads what it writes.
func pipeOnce(t *testing.T, path, content string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	go func() {
		f, err := os.OpenFile(filepath.Clean(path), os.O_WRONLY, 0)
		if err != nil {
			return
		}
		_, _ = f.WriteString(content)
		_ = f.Close()
	}()
}

// driverPasswordAlone reads the configuration of the environment as Connect
// does, and fails the test unless the driver found password and every host
// keeps it, which kortopi learns without opening a file a second time.
func driverPasswordAlone(t *testing.T, password string) {
	t.Helper()
	type result struct {
		password string
		p        *hostPasswords
		err      error
	}
	done := make(chan result, 1)
	go func() {
		cfg, err := (Options{}).connConfig()
		if err != nil {
			done <- result{err: err}
			return
		}
		done <- result{password: cfg.Password, p: (Options{}).hostPasswords(cfg)}
	}()
	select {
	case r := <-done:
		if r.err != nil || r.password != password || r.p != nil {
			t.Errorf("connConfig() password %q, error %v; hostPasswords() = %+v, want the password %q of the driver for every host", r.password, r.err, r.p, password)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a file was opened again, and the open waits for a writer")
	}
}

// A password file or a service file that is a pipe, as PGPASSFILE=<(...) of
// a shell gives, is read by the driver alone, which takes the password of the
// first host, as before: another read would find it empty, or wait for a
// writer that never comes. Every host then gets that password. It sets the
// environment, so it does not run in parallel with other tests.
func TestHostPasswordsOfAPipe(t *testing.T) {
	dir := isolatedEnvironment(t)
	t.Setenv("PGUSER", "alice")
	t.Setenv("PGDATABASE", "app")
	t.Setenv("PGSSLMODE", "disable")

	t.Run("the password file", func(t *testing.T) {
		pipe := filepath.Join(dir, "pgpass")
		pipeOnce(t, pipe, "db1:*:app:alice:one\ndb2:*:app:alice:two\n")
		t.Setenv("PGPASSFILE", pipe)
		t.Setenv("PGHOST", "db1,db2")
		driverPasswordAlone(t, "one")
	})
	t.Run("the service file", func(t *testing.T) {
		passfile := filepath.Join(dir, "regular")
		if err := os.WriteFile(passfile, []byte("db1:*:app:alice:one\ndb2:*:app:alice:two\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		pipe := filepath.Join(dir, "services")
		pipeOnce(t, pipe, "[svc]\nhost=db1,db2\npassfile="+passfile+"\n")
		t.Setenv("PGPASSFILE", "")
		t.Setenv("PGHOST", "")
		t.Setenv("PGSERVICEFILE", pipe)
		t.Setenv("PGSERVICE", "svc")
		driverPasswordAlone(t, "one")
	})
}
