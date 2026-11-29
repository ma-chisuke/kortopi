//go:build unix

package postgres

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A password file that is a pipe, as PGPASSFILE=<(...) of a shell gives, is
// read by the driver alone, which takes the password of the first host from
// it, as before: another read would find it empty, or wait for a writer
// that never comes. Every host then gets that password. It sets the
// environment, so it does not run in parallel with other tests.
func TestHostPasswordsOfAPipe(t *testing.T) {
	dir := isolatedEnvironment(t)
	pipe := filepath.Join(dir, "pgpass")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	// One writer, as a shell gives: the driver reads what it writes.
	go func() {
		f, err := os.OpenFile(filepath.Clean(pipe), os.O_WRONLY, 0)
		if err != nil {
			return
		}
		_, _ = f.WriteString("db1:*:app:alice:one\ndb2:*:app:alice:two\n")
		_ = f.Close()
	}()
	t.Setenv("PGPASSFILE", pipe)
	t.Setenv("PGHOST", "db1,db2")
	t.Setenv("PGUSER", "alice")
	t.Setenv("PGDATABASE", "app")
	t.Setenv("PGSSLMODE", "disable")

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
		if r.err != nil || r.password != "one" || r.p != nil {
			t.Errorf("connConfig() password %q, error %v; hostPasswords() = %+v, want the password of the driver for every host", r.password, r.err, r.p)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the password file was opened again, and the open waits for a writer")
	}
}
