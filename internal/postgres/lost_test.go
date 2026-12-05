package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/ma-chisuke/kortopi/internal/apply"
)

// A step whose connection is lost says so, before the error that the driver
// returned: with the error message that came last before, and with the
// advice of an error message that did not come from PostgreSQL when it did
// not (ADR-0070). A message that came with its whole answer, or the end of a
// connection that had closed before the statement, goes with no later
// error.
func TestLostConnection(t *testing.T) {
	step := func(t *testing.T, s *Session, sql string) error {
		t.Helper()
		_, err := s.tx.Exec(t.Context(), sql)
		err = fmt.Errorf("read the rows of table s.t: %w", err)
		s.explain(t.Context(), &err, false)
		return err
	}
	wantLost := func(t *testing.T, err error, said string) {
		t.Helper()
		var lost *lostError
		if !errors.As(err, &lost) {
			t.Fatalf("the error of the step = %v, want a lost connection", err)
		}
		driver := driverError(lost.err).Error()
		if want := "read the rows of table s.t: " + said + ": " + driver; err.Error() != want {
			t.Errorf("the error of the step =\n%v\nwant\n%s", err, want)
		}
		if driver == "" || strings.Contains(driver, "read the rows") {
			t.Errorf("the error of the driver is %q", driver)
		}
	}
	t.Run("no error message", func(t *testing.T) {
		s := fakeSession(t, startFake(t, endAt(isQuery("SELECT 1"), nil)))
		wantLost(t, step(t, s, "SELECT 1"), lostWithout)
	})
	t.Run("an error message of something between", func(t *testing.T) {
		s := fakeSession(t, startFake(t, endAt(isQuery("SELECT 1"), poolerTimeout)))
		wantLost(t, step(t, s, "SELECT 1"), "ERROR: query timeout (SQLSTATE 08P01): "+betweenAdvice+": "+lostAfter)
	})
	t.Run("an error message of PostgreSQL", func(t *testing.T) {
		s := fakeSession(t, startFake(t, endAt(isQuery("SELECT 1"), serverTimeout)))
		wantLost(t, step(t, s, "SELECT 1"), "ERROR: canceling statement due to statement timeout (SQLSTATE 57014): "+lostAfter)
	})
	t.Run("an error message with its whole answer, before", func(t *testing.T) {
		addr := startFake(t, func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
			switch {
			case isQuery("SELECT 1")(m):
				be.Send(poolerTimeout)
				be.Send(&pgproto3.ReadyForQuery{TxStatus: 'E'})
				_ = be.Flush()
				return true
			case isQuery("SELECT 2")(m):
				return false
			}
			return endAt(func(pgproto3.FrontendMessage) bool { return false }, nil)(be, m)
		})
		s := fakeSession(t, addr)
		if err := step(t, s, "SELECT 1"); !strings.Contains(err.Error(), "query timeout") || errors.As(err, new(*lostError)) {
			t.Fatalf("the first step = %v, want the error message alone", err)
		}
		wantLost(t, step(t, s, "SELECT 2"), lostWithout)
	})
	t.Run("an error message that the driver returned", func(t *testing.T) {
		// The reader of a statement of the extended protocol with its
		// parameters keeps the error message of its answer, and the driver
		// returns it; the connection is closed then, and a later statement
		// is not sent.
		s := fakeSession(t, startFake(t, endAt(isSync, poolerTimeout)))
		err := s.conn.PgConn().ExecParams(t.Context(), "SELECT $1::integer", [][]byte{[]byte("1")}, nil, nil, nil).Read().Err
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || !s.conn.IsClosed() {
			t.Fatalf("Exec = %v, closed %v, want the error message and a closed connection", err, s.conn.IsClosed())
		}
		err = step(t, s, "SELECT 2")
		if errors.As(err, new(*lostError)) || strings.Contains(err.Error(), "query timeout") {
			t.Errorf("a step after the connection closed = %v, want the error of the driver alone", err)
		}
	})
	t.Run("an error that is not of the connection", func(t *testing.T) {
		s := fakeSession(t, startFake(t, endAt(isQuery("SELECT 1"), nil)))
		other := errors.New("cannot scan")
		if err := s.lost(t.Context(), other); !errors.Is(err, other) || errors.As(err, new(*lostError)) {
			t.Errorf("lost on an open connection = %v", err)
		}
	})
	t.Run("an interrupt", func(t *testing.T) {
		s := fakeSession(t, startFake(t, endAt(isQuery("SELECT 1"), poolerTimeout)))
		_, err := s.tx.Exec(t.Context(), "SELECT 1")
		interrupted, cancel := context.WithCancel(t.Context())
		cancel()
		if got := s.lost(interrupted, err); !errors.Is(got, err) || errors.As(got, new(*lostError)) {
			t.Errorf("lost after an interrupt = %v, want %v", got, err)
		}
	})
}

// A commit whose connection is lost after an error message has that message
// for its answer, and its outcome is not known, as the session cannot ask
// the server; without a message, the cause says that the connection was
// lost (ADR-0069, ADR-0071).
func TestLostCommit(t *testing.T) {
	unknown := "commit the apply: the commit got no answer from the database, so it is not known whether the changes were made: " + testAdvice
	for _, tt := range []struct {
		end   *pgproto3.ErrorResponse
		cause string
	}{
		{end: poolerTimeout, cause: "ERROR: query timeout (SQLSTATE 08P01), " + betweenCause +
			", and then the connection had closed, so the session could not ask the server what became of the transaction"},
		{cause: lostWithout + ": "},
	} {
		s := fakeSession(t, startFake(t, endAt(isQuery("COMMIT"), tt.end)))
		s.commitID = testIdentity
		s.statusHook = func(context.Context, string) (askedStatus, error) {
			t.Error("the session asked what became of the transaction on a closed connection")
			return askedStatus{}, io.ErrUnexpectedEOF
		}
		err := s.Commit(t.Context())
		if err == nil || !strings.HasPrefix(err.Error(), unknown+" (cause: "+tt.cause) || !errors.Is(err, apply.ErrUnknownOutcome) {
			t.Errorf("Commit with %v before the end =\n%v\nwant\n%s (cause: %s", tt.end, err, unknown, tt.cause)
		}
	}

	// An end of the session during the wait of the commit for a synchronous
	// standby closes the connection after the warning of the server, with no
	// error message. The warning says why, so the cause is the error of the
	// driver alone, as ADR-0056 decided.
	s := fakeSession(t, startFake(t, func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
		if isQuery("COMMIT")(m) {
			be.Send(&pgproto3.NoticeResponse{
				Severity: "WARNING", SeverityUnlocalized: "WARNING", Code: standbyTerminated.Code, Message: standbyTerminated.Message,
				Detail: standbyTerminated.Detail, File: standbyTerminated.File, Routine: standbyTerminated.Routine,
			})
			_ = be.Flush()
			return false
		}
		return endAt(func(pgproto3.FrontendMessage) bool { return false }, nil)(be, m)
	}))
	s.commitID = testIdentity
	s.statusHook = func(context.Context, string) (askedStatus, error) {
		t.Error("the session asked what became of the transaction on a closed connection")
		return askedStatus{}, io.ErrUnexpectedEOF
	}
	err := s.Commit(t.Context())
	var standby *standbyError
	if !errors.As(err, &standby) || !strings.HasSuffix(err.Error(), " (cause: conn closed)") || !errors.Is(err, apply.ErrUnknownOutcome) {
		t.Errorf("Commit after the warning of the end of the session =\n%v\nwant the error of the warning, with the cause conn closed", err)
	}
}

// The watch keeps an error message that comes last, in any pieces, and
// forgets it once a byte of another message comes, or once it was taken.
func TestMessageWatch(t *testing.T) {
	encode := func(msgs ...pgproto3.BackendMessage) []byte {
		var buf []byte
		for _, m := range msgs {
			var err error
			if buf, err = m.Encode(buf); err != nil {
				t.Fatal(err)
			}
		}
		return buf
	}
	errorThenEnd := encode(&pgproto3.DataRow{Values: [][]byte{[]byte("1")}}, poolerTimeout)
	for _, tt := range []struct {
		name  string
		bytes []byte
		want  string
	}{
		{"an error message last", errorThenEnd, "ERROR: query timeout (SQLSTATE 08P01)"},
		{"an error message with its answer", encode(poolerTimeout, &pgproto3.ReadyForQuery{TxStatus: 'I'}), ""},
		{"a byte of another message after it", append(append([]byte{}, errorThenEnd...), 'Z'), ""},
		{"a part of an error message", errorThenEnd[:len(errorThenEnd)-1], ""},
		{"no error message", encode(&pgproto3.ReadyForQuery{TxStatus: 'I'}), ""},
		{"a long error message", encode(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "08P01", Message: strings.Repeat("x", maxErrorBody)}), ""},
	} {
		for _, size := range []int{1, 3, len(tt.bytes)} {
			w := &messageWatch{}
			for b := tt.bytes; len(b) > 0; b = b[min(size, len(b)):] {
				w.watch(b[:min(size, len(b))])
			}
			got := ""
			if m := w.take(); m != nil {
				got = m.Error()
			}
			if got != tt.want {
				t.Errorf("%s, in pieces of %d bytes: the last error message is %q, want %q", tt.name, size, got, tt.want)
			}
			if again := w.take(); again != nil {
				t.Errorf("%s: a second take = %v, want nothing", tt.name, again)
			}
		}
	}
}
