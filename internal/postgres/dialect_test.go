package postgres

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ma-chisuke/kortopi/internal/dialect"
)

// Open passes the options of the command to Connect, and returns no session
// when it fails. Every case fails before a connection is made. It sets the
// environment, so it does not run in parallel with other tests.
func TestDialectOpen(t *testing.T) {
	clearLibpqEnvironment(t)

	if got := (Dialect{}).Name(); got != "postgres" {
		t.Errorf("Name() = %q, want postgres", got)
	}
	if _, ok := (Dialect{}).Parser().(Parser); !ok {
		t.Errorf("Parser() = %T, want the parser of PostgreSQL", (Dialect{}).Parser())
	}
	tests := []struct {
		name    string
		dialect Dialect
		opts    dialect.Options
		wantErr string
	}{
		{name: "port", opts: dialect.Options{Port: "not a port", Database: "shop"}, wantErr: "read the connection settings: the port is not a number"},
		{name: "database", opts: dialect.Options{Host: "db.example.test"}, wantErr: "the name of the database is missing"},
		{name: "user", opts: dialect.Options{User: "app password=secret", Database: "shop"}, wantErr: "the user of the connection looks like a connection string"},
		{name: "apply and export", opts: dialect.Options{Database: "shop", Apply: true, Export: true}, wantErr: "a session is for an apply or for an export, not for both"},
		// The settings of the dialect reach the connection.
		{name: "settings", dialect: Dialect{settings: map[string]string{"port": "not a port"}}, opts: dialect.Options{Database: "shop"}, wantErr: "read the connection settings: the port is not a number"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := tt.dialect.Open(t.Context(), tt.opts)
			if s != nil || err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Open(%+v) = %v, %v, want no session and an error with %q", tt.opts, s, err, tt.wantErr)
			}
		})
	}
}

// options passes on every field of the options of the command, as it is.
func TestDialectOptions(t *testing.T) {
	t.Parallel()

	wait, notes := &bytes.Buffer{}, &bytes.Buffer{}
	giveUp := make(chan struct{})
	var crashed any
	got := options(dialect.Options{
		Host: "db.example.test", Port: "6543", User: "deployer", Database: "shop",
		Dir: "data", Apply: true, Export: true, Wait: wait, Notes: notes, LockTimeout: 1500 * time.Millisecond, GiveUp: giveUp,
		Crash: func(value any, _ []byte) { crashed = value },
	})
	// Functions are not comparable: the reporter of a crash is the one
	// passed in when it gets the panic.
	if got.Crash == nil {
		t.Error("options() dropped the reporter of a crash")
	} else if got.Crash("boom", nil); crashed != "boom" {
		t.Errorf("the reporter of a crash got %v, want boom", crashed)
	}
	got.Crash = nil
	want := Options{
		Host: "db.example.test", Port: "6543", User: "deployer", Database: "shop",
		Dir: "data", Apply: true, Export: true, Wait: wait, Notes: notes, LockTimeout: 1500 * time.Millisecond, GiveUp: giveUp,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("options() = %+v, want %+v", got, want)
	}
	// A new field of dialect.Options has to be passed on, and set above.
	if n := reflect.TypeFor[dialect.Options]().NumField(); n != 12 {
		t.Errorf("dialect.Options has %d fields, and this test sets 12: pass the new field on in options, and set it here", n)
	}
}
