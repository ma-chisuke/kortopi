package postgres

import (
	"context"
	"errors"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ma-chisuke/kortopi/internal/dialect"
)

// The keepalive of a connection notices a silent server in about 30 seconds,
// and the settings of libpq for it, which a service file can hold, change it
// as they change the keepalive of libpq (ADR-0043).
func TestKeepAliveConfig(t *testing.T) {
	t.Parallel()

	ours := net.KeepAliveConfig{Enable: true, Idle: 10 * time.Second, Interval: 5 * time.Second, Count: 4}
	if got := ours.Idle + time.Duration(ours.Count)*ours.Interval; got != 30*time.Second {
		t.Errorf("a silent server is noticed after %v, want 30s", got)
	}
	tests := []struct {
		name    string
		params  map[string]string
		want    net.KeepAliveConfig
		wantErr string
	}{
		{name: "none", params: map[string]string{"application_name": "kortopi"}, want: ours},
		{
			name:   "all of them",
			params: map[string]string{"keepalives": "1", "keepalives_idle": "60", "keepalives_interval": "10", "keepalives_count": " 3 ", "application_name": "kortopi"},
			want:   net.KeepAliveConfig{Enable: true, Idle: time.Minute, Interval: 10 * time.Second, Count: 3},
		},
		{name: "off", params: map[string]string{"keepalives": "0"}, want: net.KeepAliveConfig{Interval: 5 * time.Second, Idle: 10 * time.Second, Count: 4}},
		{
			name:   "the values of the system",
			params: map[string]string{"keepalives_idle": "0", "keepalives_interval": "0", "keepalives_count": "0"},
			want:   net.KeepAliveConfig{Enable: true, Idle: -1, Interval: -1, Count: -1},
		},
		{
			name:   "below 0, which libpq takes for 0",
			params: map[string]string{"keepalives": "-1", "keepalives_idle": "-1", "keepalives_interval": "-5", "keepalives_count": "-2"},
			want:   net.KeepAliveConfig{Enable: true, Idle: -1, Interval: -1, Count: -1},
		},
		{
			name: "not a number", params: map[string]string{"keepalives_idle": "10s"},
			wantErr: "read the connection settings: keepalives_idle is not a whole number: correct keepalives_idle in the service that PGSERVICE names",
		},
		{
			name: "empty", params: map[string]string{"keepalives_count": ""},
			wantErr: "read the connection settings: keepalives_count is not a whole number: correct keepalives_count in the service that PGSERVICE names",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			params := maps.Clone(tt.params)
			got, err := keepAliveConfig(params)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Errorf("keepAliveConfig(%v) = %v, want the error %q", tt.params, err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("keepAliveConfig(%v) = %+v, %v, want %+v", tt.params, got, err, tt.want)
			}
			// The driver would send what is left to the server as settings
			// of the session.
			for name := range params {
				if name != "application_name" {
					t.Errorf("keepAliveConfig left %s among the parameters for the server", name)
				}
			}
		})
	}
}

// The settings of the keepalive in a service file reach the connection, and
// not the server, which would refuse them. Nothing connects. It sets the
// environment, so it does not run in parallel with other tests.
func TestKeepAliveFromTheServiceFile(t *testing.T) {
	clearLibpqEnvironment(t)
	services := filepath.Join(t.TempDir(), "pg_service.conf")
	if err := os.WriteFile(services, []byte("[deploy]\nhost=db.example.test\ndbname=app\nkeepalives_idle=20\nkeepalives_count=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGSERVICEFILE", services)
	t.Setenv("PGSERVICE", "deploy")
	cfg, err := Options{}.connConfig()
	if err != nil {
		t.Fatal(err)
	}
	got, err := keepAliveConfig(cfg.RuntimeParams)
	if want := (net.KeepAliveConfig{Enable: true, Idle: 20 * time.Second, Interval: 5 * time.Second, Count: 2}); err != nil || got != want {
		t.Errorf("keepalive of the service = %+v, %v, want %+v", got, err, want)
	}
	if _, ok := cfg.RuntimeParams["keepalives_idle"]; ok {
		t.Error("keepalives_idle stays among the settings that go to the server")
	}
}

// Each transaction starts with the lock timeout of --lock-timeout, in whole
// milliseconds, and none without the flag (ADR-0044). The transaction of an
// apply has begun in the message that read the settings of the session, and
// gets its mode with SET TRANSACTION (ADR-0074).
func TestBeginSQL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		timeout  time.Duration
		readOnly bool
		// newest is the second session of an apply (ADR-0048), and begun a
		// transaction that has begun.
		newest, begun bool
		want          string
	}{
		{want: "BEGIN ISOLATION LEVEL REPEATABLE READ"},
		{readOnly: true, want: "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY"},
		{timeout: 10 * time.Second, want: "BEGIN ISOLATION LEVEL REPEATABLE READ; SET LOCAL lock_timeout = 10000"},
		{timeout: 1500 * time.Millisecond, readOnly: true, want: "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY; SET LOCAL lock_timeout = 1500"},
		{timeout: 1999 * time.Microsecond, want: "BEGIN ISOLATION LEVEL REPEATABLE READ; SET LOCAL lock_timeout = 1"},
		{newest: true, readOnly: true, want: "BEGIN ISOLATION LEVEL READ COMMITTED READ ONLY"},
		{newest: true, readOnly: true, timeout: time.Second, want: "BEGIN ISOLATION LEVEL READ COMMITTED READ ONLY; SET LOCAL lock_timeout = 1000"},
		{begun: true, want: "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ"},
		{begun: true, timeout: 10 * time.Second, want: "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ; SET LOCAL lock_timeout = 10000"},
	}
	for _, tt := range tests {
		s := &Session{lockTimeout: tt.timeout, newest: tt.newest}
		if got := s.beginSQL(tt.readOnly, tt.begun); got != tt.want {
			t.Errorf("beginSQL(%v, %v) with --lock-timeout %v = %q, want %q", tt.readOnly, tt.begun, tt.timeout, got, tt.want)
		}
	}
}

// The process ID that the message of a session names is that of the
// transaction that the message is about: a begin that fails, also one that
// an interrupt keeps from going out, forgets the ID of the transaction
// before it, whose server process may serve another client by then, behind
// a connection pooler in transaction mode.
func TestBeginForgetsTheProcessID(t *testing.T) {
	t.Parallel()

	done, cancel := context.WithCancel(t.Context())
	cancel()
	s := &Session{pid: 386, xactStart: time.Now()}
	if _, err := s.beginTx(done, "BEGIN", false); err == nil {
		t.Fatal("beginTx with a done context = nil, want its error")
	}
	if s.pid != 0 || !s.xactStart.IsZero() {
		t.Errorf("after a begin that failed, the process ID is %d, and the start of the transaction %v, those of the transaction before it, want neither", s.pid, s.xactStart)
	}
}

// The error of a session whose end the server did not confirm says why, and
// names the session by what pg_stat_activity shows: with its process ID and
// the start of its transaction only when kortopi read them in the
// transaction, in a statement that ends the process only while its
// xact_start is that start, written as PostgreSQL prints it in UTC
// (ADR-0071). After the second interrupt, it says that the interrupt gave up
// the wait; the command prints it after "kortopi: ", so it does not start
// with the name of kortopi again (ADR-0072).
func TestNotEnded(t *testing.T) {
	t.Parallel()

	began := time.Date(2026, 12, 5, 23, 5, 10, 604455000, time.FixedZone("JST", 9*60*60))
	// ending is what the line says after the statement that ends the
	// session.
	ending := ", or, if it does not end, with the same statement with pg_terminate_backend in place of pg_cancel_backend: " +
		"the condition on xact_start, when the transaction of the session began, keeps the statement from ending a later transaction of the process, " +
		"and a statement that returns no row ended nothing"

	tail := ": its statement may still run on the server and hold its locks until the server notices that kortopi has gone, " +
		"although its transaction can no longer commit: find the session in pg_stat_activity, where "
	tests := []struct {
		name string
		s    *Session
		want string
	}{
		{
			name: "an apply with its process ID", s: &Session{apply: true, guard: &guard{wait: 5 * time.Second}, application: "kortopi", pid: 386, xactStart: began},
			want: "the server did not confirm within 5s that the session of the apply ended" + tail +
				`application_name is "kortopi" and pid is 386, and end it with ` +
				"SELECT pg_cancel_backend(pid) FROM pg_stat_activity WHERE pid = 386 AND xact_start = '2026-12-05 14:05:10.604455+00'" + ending,
		},
		{
			// The plan may never have reached the server, as while it waits
			// in a connection pooler for a server connection, and another
			// run may have the same application_name: the error names no
			// session to end (ADR-0070).
			name: "a plan before its process ID was read", s: &Session{guard: &guard{wait: 5 * time.Second}, application: "deploy-rows"},
			want: "the server did not confirm within 5s that the session of the plan ended: kortopi does not know the process ID of the session, " +
				"and the plan may never have reached the server, as when it waits in a connection pooler for a server connection: " +
				"if it did, its statement may still run on the server and hold its locks until the server notices that kortopi has gone, " +
				"although its transaction can no longer commit: " +
				`a session in pg_stat_activity where application_name is "deploy-rows" may also be of another run: ` +
				"end one only when no other run with that application_name is in progress, and its state is active, idle in transaction, or idle in transaction (aborted), " +
				"with pg_cancel_backend(pid), or with pg_terminate_backend(pid) if it does not end: " +
				"one idle in transaction (aborted) that shows no xact_start holds no lock, " +
				"and while another run with that application_name is in progress, pg_stat_activity cannot tell the session of that run from the one of the plan",
		},
		{
			name: "the second session of an apply before its process ID was read, after the second interrupt",
			s:    &Session{newest: true, guard: &guard{wait: 5 * time.Second}, application: "kortopi", interrupt: interruption{gaveUp: true}},
			want: "a second interrupt gave up the wait for the server to end the read-only session of the check after the deletions: " +
				"kortopi does not know the process ID of the session, " +
				"and the check after the deletions may never have reached the server, as when it waits in a connection pooler for a server connection: " +
				"if it did, its query may still run on the server, and hold or wait for a lock on a system catalog, until the server notices that kortopi has gone: " +
				`a session in pg_stat_activity where application_name is "kortopi" may also be of another run: ` +
				"end one only when no other run with that application_name is in progress, and its state is active, idle in transaction, or idle in transaction (aborted), " +
				"with pg_cancel_backend(pid), or with pg_terminate_backend(pid) if it does not end: " +
				"one idle in transaction (aborted) that shows no xact_start holds no lock, " +
				"and while another run with that application_name is in progress, pg_stat_activity cannot tell the session of that run from the one of the check after the deletions",
		},
	}
	for _, tt := range tests {
		err := tt.s.notEnded(false)
		var notEnded *dialect.NotEndedError
		if !errors.As(err, &notEnded) || err.Error() != tt.want {
			t.Errorf("%s: notEnded() =\n%v\nwant\n%s", tt.name, err, tt.want)
		}
		if strings.HasPrefix(err.Error(), "kortopi ") {
			t.Errorf("%s: notEnded() starts with the name of kortopi, which the command prints before it: %v", tt.name, err)
		}
	}
	s := &Session{export: true, guard: &guard{wait: time.Second}, application: "kortopi", pid: 7, xactStart: began.Add(-604455 * time.Microsecond)}
	s.interrupt.gaveUp = true
	if want := "a second interrupt gave up the wait for the server to end the session of the export" + tail +
		`application_name is "kortopi" and pid is 7, and end it with ` +
		"SELECT pg_cancel_backend(pid) FROM pg_stat_activity WHERE pid = 7 AND xact_start = '2026-12-05 14:05:10+00'" + ending; s.notEnded(false).Error() != want {
		t.Errorf("notEnded() after the second interrupt =\n%v\nwant\n%s", s.notEnded(false), want)
	}
}
