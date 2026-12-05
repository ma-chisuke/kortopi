package postgres

import (
	"context"
	"crypto/tls"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// stagedPanic is the value of every panic that a test of the recovers
// stages.
const stagedPanic = "a panic that a test staged"

// deadlinePanics is a context whose Deadline panics, as a bug that the
// dialer reaches would.
type deadlinePanics struct{ context.Context }

func (deadlinePanics) Deadline() (time.Time, bool) { panic(stagedPanic) }

// The driver runs some functions of kortopi in goroutines of its own: the
// watcher of the contexts with context.AfterFunc, and the dialer and the
// check of TLS for a cancel request, which it also sends from the goroutine
// that closes a broken connection. Each hands its panic to Options.Crash,
// which reports it and ends the process with status 1, and not to the
// runtime, which would end it with status 2 (ADR-0068).
func TestDriverFunctionsRecover(t *testing.T) {
	t.Parallel()

	panicked := func() (func(any, []byte), func() any) {
		var mu sync.Mutex
		var got any
		return func(v any, _ []byte) {
				mu.Lock()
				defer mu.Unlock()
				got = v
			}, func() any {
				mu.Lock()
				defer mu.Unlock()
				return got
			}
	}
	// withPasswords returns the configuration of the driver for two hosts
	// with passwords of their own, whose functions attempts wraps, after
	// adjust has set them.
	withPasswords := func(crash func(any, []byte), adjust func(*pgx.ConnConfig)) (*pgx.ConnConfig, error) {
		cfg, err := pgx.ParseConfig("host=a,b user=alice dbname=app passfile=/nonexistent sslmode=disable")
		if err != nil {
			return nil, err
		}
		adjust(cfg)
		passwords := []byte("a:*:app:alice:pa\nb:*:app:alice:pb\n")
		(&hostPasswords{file: passwords, database: "app", user: "alice", crash: crash}).attempts(cfg)
		return cfg, nil
	}
	for _, tt := range []struct {
		name string
		run  func(ctx context.Context, crash func(any, []byte)) error
	}{
		{"the watcher, when a context is done", func(ctx context.Context, crash func(any, []byte)) error {
			// Without the handlers of the driver, the call panics.
			w := &watcher{guard: &guard{crash: crash}}
			w.HandleCancel(ctx)
			return nil
		}},
		{"the watcher, after the statement", func(_ context.Context, crash func(any, []byte)) error {
			w := &watcher{guard: &guard{crash: crash}}
			w.HandleUnwatchAfterCancel()
			return nil
		}},
		{"the check of the protocol of TLS", func(_ context.Context, crash func(any, []byte)) error {
			verify := requirePostgresqlProtocol(func(tls.ConnectionState) error { panic(stagedPanic) }, crash)
			_ = verify(tls.ConnectionState{NegotiatedProtocol: "postgresql"})
			return nil
		}},
		{"the dialer of the passwords of the hosts", func(ctx context.Context, crash func(any, []byte)) error {
			cfg, err := withPasswords(crash, func(cfg *pgx.ConnConfig) {
				cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) { panic(stagedPanic) }
			})
			if err != nil {
				return err
			}
			_, _ = cfg.DialFunc(ctx, "tcp", "127.0.0.1:1")
			return nil
		}},
		{"the hook of the passwords of the hosts after a dial", func(ctx context.Context, crash func(any, []byte)) error {
			cfg, err := withPasswords(crash, func(cfg *pgx.ConnConfig) {
				cfg.AfterNetConnect = func(context.Context, *pgconn.Config, net.Conn) (net.Conn, error) { panic(stagedPanic) }
			})
			if err != nil {
				return err
			}
			_, _ = cfg.AfterNetConnect(ctx, &pgconn.Config{}, nil)
			return nil
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			crash, got := panicked()
			if err := tt.run(t.Context(), crash); err != nil {
				t.Fatal(err)
			}
			if v := got(); v == nil {
				t.Error("the panic did not reach the crash of the options")
			}
		})
	}
	t.Run("the dialer of a session", func(t *testing.T) {
		t.Parallel()
		crash, got := panicked()
		g := &guard{crash: crash}
		_, _ = g.dial(time.Second)(deadlinePanics{t.Context()}, "tcp", "127.0.0.1:1")
		if v := got(); v != stagedPanic {
			t.Errorf("the crash of the options got %v, want the panic of the dial", v)
		}
	})
}
