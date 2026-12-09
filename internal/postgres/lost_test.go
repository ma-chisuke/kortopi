package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/dialect"
	"github.com/ma-chisuke/kortopi/internal/export"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// wantLost checks that err is the error of the step that names itself with
// step, and whose connection was lost: said says what happened after the
// step, and after the error that the driver returned when no error message
// came, which the error message replaces otherwise.
func wantLost(t *testing.T, err error, step, said string) {
	t.Helper()
	var lost *lostError
	if !errors.As(err, &lost) {
		t.Fatalf("the error of the step = %v, want a lost connection", err)
	}
	driver := driverError(lost.err).Error()
	want := step + ": " + said
	if lost.message == nil {
		want = step + ": " + driver + ": " + said
	}
	if err.Error() != want {
		t.Errorf("the error of the step =\n%v\nwant\n%s", err, want)
	}
	// The error of the driver is one error, of the step, and joins none of a
	// later statement.
	if driver == "" || strings.Contains(driver, step) || strings.Contains(driver, "\n") {
		t.Errorf("the error of the driver is %q", driver)
	}
}

// The texts that a lost connection says without an error message, and with
// the error messages of the fake server.
var (
	saidWithout = lostWithout + ": " + lostWhere
	saidBetween = "ERROR: query timeout (SQLSTATE 08P01): " + lostAfter + ": " + betweenAdvice
	saidServer  = "ERROR: canceling statement due to statement timeout (SQLSTATE 57014): " + lostAfter + ": " + lostWhere
)

// A step whose connection is lost says so, before the error that the driver
// returned: with the error message that came last before, and with the
// advice of an error message that did not come from PostgreSQL when it did
// not (ADR-0070). A step in a savepoint says it once, without the rollback
// to the savepoint, which found the connection closed; so does a COPY, and
// a statement whose last write fails, which the driver calls safe to retry
// although it sent the statement before. A message that came with its whole
// answer, the end of a connection that had closed before the statement, or
// an error after the step that lost the connection goes with no later
// error.
func TestLostConnection(t *testing.T) {
	const name = "read the rows of table s.t"
	step := func(t *testing.T, s *Session, sql string) error {
		t.Helper()
		_, err := s.tx.Exec(t.Context(), sql)
		err = fmt.Errorf("%s: %w", name, err)
		s.explain(t.Context(), &err, false)
		return err
	}
	t.Run("no error message", func(t *testing.T) {
		s := fakeSession(t, startFake(t, endAt(isQuery("SELECT 1"), nil)))
		wantLost(t, step(t, s, "SELECT 1"), name, saidWithout)
	})
	t.Run("an error message of something between", func(t *testing.T) {
		s := fakeSession(t, startFake(t, endAt(isQuery("SELECT 1"), poolerTimeout)))
		wantLost(t, step(t, s, "SELECT 1"), name, saidBetween)
	})
	t.Run("an error message of PostgreSQL", func(t *testing.T) {
		s := fakeSession(t, startFake(t, endAt(isQuery("SELECT 1"), serverTimeout)))
		wantLost(t, step(t, s, "SELECT 1"), name, saidServer)
	})
	for _, tt := range []struct {
		before string
		end    *pgproto3.ErrorResponse
		said   string
	}{{"no error message", nil, saidWithout}, {"an error message", poolerTimeout, saidBetween}} {
		t.Run("a step in a savepoint, with "+tt.before, func(t *testing.T) {
			s := fakeSession(t, startFake(t, endAt(isQuery("SELECT 1"), tt.end)))
			err := s.savepoint(t.Context(), true, func(tx pgx.Tx) error {
				if _, err := tx.Exec(t.Context(), "SELECT 1"); err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
				return nil
			})
			s.explain(t.Context(), &err, false)
			wantLost(t, err, name, tt.said)
		})
		t.Run("a COPY, with "+tt.before, func(t *testing.T) {
			s := fakeSession(t, startFake(t, copyIn(tt.end)))
			_, err := s.tx.Conn().PgConn().CopyFrom(t.Context(), strings.NewReader("1\n"), "COPY s.t FROM STDIN")
			err = fmt.Errorf("%s: %w", name, err)
			s.explain(t.Context(), &err, false)
			wantLost(t, err, name, tt.said)
		})
	}
	t.Run("a step in a savepoint, ended by FATAL", func(t *testing.T) {
		// The driver returns the error message, and closes the connection,
		// as a standby does when its replay conflicts with a read.
		conflict := &pgproto3.ErrorResponse{
			Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "40001", Message: "terminating connection due to conflict with recovery",
			File: "postgres.c", Line: 3100, Routine: "ProcessInterrupts",
		}
		s := fakeSession(t, startFake(t, endAt(isQuery("SELECT 1"), conflict)))
		err := s.savepoint(t.Context(), true, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), "SELECT 1")
			return fmt.Errorf("%s: %w", name, err)
		})
		s.explain(t.Context(), &err, false)
		if want := name + ": FATAL: terminating connection due to conflict with recovery (SQLSTATE 40001)"; err == nil || err.Error() != want {
			t.Errorf("the error of the step =\n%v\nwant\n%s", err, want)
		}
	})
	t.Run("a COPY whose last write fails", func(t *testing.T) {
		// The first row fails to leave, and so does the CopyFail that ends
		// the COPY: the driver calls that error safe to retry, as none of
		// the bytes of its write left, but it sent the statement before.
		s := fakeSession(t, startFake(t, copyIn(nil)), breakWrites(t, 'd'))
		_, err := s.tx.Conn().PgConn().CopyFrom(t.Context(), strings.NewReader("1\n"), "COPY s.t FROM STDIN")
		if !errors.Is(err, errBrokenWrite) || !pgconn.SafeToRetry(err) {
			t.Fatalf("CopyFrom = %v, safe to retry %v, want the error of the write, safe to retry", err, pgconn.SafeToRetry(err))
		}
		err = fmt.Errorf("%s: %w", name, err)
		s.explain(t.Context(), &err, false)
		wantLost(t, err, name, saidWithout)
	})
	t.Run("an error after the step that lost the connection", func(t *testing.T) {
		s := fakeSession(t, startFake(t, endAt(isQuery("SELECT 1"), poolerTimeout)))
		wantLost(t, step(t, s, "SELECT 1"), name, saidBetween)
		other := errors.New("cannot scan")
		if err := s.lost(t.Context(), other); !errors.Is(err, other) || errors.As(err, new(*lostError)) {
			t.Errorf("lost after the step that lost the connection = %v, want %v", err, other)
		}
		if err := step(t, s, "SELECT 2"); errors.As(err, new(*lostError)) {
			t.Errorf("a step after the connection closed = %v, want the error of the driver alone", err)
		}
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
		wantLost(t, step(t, s, "SELECT 2"), name, saidWithout)
	})
	for _, tt := range []struct {
		end  *pgproto3.ErrorResponse
		said string
	}{{poolerTimeout, saidBetween}, {serverTimeout, saidServer}} {
		t.Run("an error message that the driver returned, of "+tt.end.Code, func(t *testing.T) {
			// The reader of a statement of the extended protocol keeps the
			// error message of its answer, and the driver returns it once the
			// connection has closed. The step says that the connection was
			// lost after it; a later statement is not sent.
			s := fakeSession(t, startFake(t, extended(1, map[int]execEnd{1: {err: tt.end, close: true}})))
			var n int64
			err := s.tx.QueryRow(t.Context(), "SELECT 1").Scan(&n)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || !s.conn.IsClosed() {
				t.Fatalf("QueryRow = %v, closed %v, want the error message and a closed connection", err, s.conn.IsClosed())
			}
			err = fmt.Errorf("%s: %w", name, err)
			s.explain(t.Context(), &err, false)
			wantLost(t, err, name, tt.said)
			err = step(t, s, "SELECT 2")
			if errors.As(err, new(*lostError)) || strings.Contains(err.Error(), tt.end.Message) {
				t.Errorf("a step after the connection closed = %v, want the error of the driver alone", err)
			}
		})
	}
	t.Run("an error message of FATAL that the driver returned", func(t *testing.T) {
		// The message says why the session ended.
		s := fakeSession(t, startFake(t, extended(1, map[int]execEnd{1: {err: adminShutdown, close: true}})))
		var n int64
		err := s.tx.QueryRow(t.Context(), "SELECT 1").Scan(&n)
		err = fmt.Errorf("%s: %w", name, err)
		s.explain(t.Context(), &err, false)
		if want := name + ": FATAL: terminating connection due to administrator command (SQLSTATE 57P01)"; err == nil || err.Error() != want {
			t.Errorf("the error of the step =\n%v\nwant\n%s", err, want)
		}
	})
	t.Run("an error message of FATAL without the field that PostgreSQL never translates", func(t *testing.T) {
		// A connection pooler sent it before it closed the connection: the
		// message says why the session ended, as a FATAL of PostgreSQL does,
		// with the advice of a message that did not come from PostgreSQL
		// (ADR-0072).
		for _, simple := range []bool{false, true} {
			answer := extended(1, map[int]execEnd{1: {err: poolerFatal, close: true}})
			if simple {
				answer = endAt(isQuery("SELECT 1"), poolerFatal)
			}
			s := fakeSession(t, startFake(t, answer))
			var err error
			if simple {
				_, err = s.tx.Exec(t.Context(), "SELECT 1")
			} else {
				var n int64
				err = s.tx.QueryRow(t.Context(), "SELECT $1::pg_catalog.int8", 1).Scan(&n)
			}
			err = fmt.Errorf("%s: %w", name, err)
			s.explain(t.Context(), &err, false)
			if want := name + ": FATAL: query timeout (SQLSTATE 08P01): " + betweenAdvice; err == nil || err.Error() != want || errors.As(err, new(*lostError)) {
				t.Errorf("simple %v: the error of the step =\n%v\nwant\n%s", simple, err, want)
			}
		}
	})
	t.Run("an error message that the driver returned, in a step whose error goes on after it", func(t *testing.T) {
		// The error of the step holds the message, and the words that come
		// after it stay in their place, once.
		missing := &pgproto3.ErrorResponse{
			Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: undefinedColumn, Message: `column "v" does not exist`,
			File: "parse_relation.c", Line: 3716, Routine: "errorMissingColumn",
		}
		s := fakeSession(t, startFake(t, extended(1, map[int]execEnd{1: {err: missing, close: true}})))
		var n int64
		table := declaration.TableName{Schema: "s", Name: "t"}
		err := s.columnChange(table, fmt.Errorf("create the temporary table of table %s: %w", table, s.tx.QueryRow(t.Context(), "SELECT 1").Scan(&n)))
		want := err.Error() + ": " + lostAfter + ": " + lostWhere
		s.explain(t.Context(), &err, false)
		if err.Error() != want || !errors.As(err, new(*lostError)) {
			t.Errorf("the error of the step =\n%v\nwant\n%s", err, want)
		}
	})
	t.Run("an error message whose answer ended, before a later statement lost the connection", func(t *testing.T) {
		// The message is the whole answer of the statement of the step, with
		// its own advice; a later statement, whose error the step drops,
		// as a read for advice, found the connection closed, and the line
		// says nothing of it.
		for _, tt := range []struct {
			code, message string
			want          func(*Session) string
		}{
			{
				uniqueViolation, `duplicate key value violates unique constraint "t_pkey"`,
				func(*Session) string {
					return name + `: ERROR: duplicate key value violates unique constraint "t_pkey" (SQLSTATE 23505)`
				},
			},
			{
				lockNotAvailable, "canceling statement due to lock timeout",
				func(s *Session) string {
					return name + ": ERROR: canceling statement due to lock timeout (SQLSTATE 55P03): " +
						"another session holds a lock on a table or on rows that the apply needs, and the apply waited for it as long as " + s.lockLimit() +
						" allows: run the apply again once that session has released the lock" + s.moreTime()
				},
			},
		} {
			end := &pgproto3.ErrorResponse{
				Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: tt.code, Message: tt.message,
				File: "nbtinsert.c", Line: 666, Routine: "_bt_check_unique",
			}
			s := fakeSession(t, startFake(t, extended(1, map[int]execEnd{1: {err: end}, 2: {close: true}})))
			var n int64
			err := s.tx.QueryRow(t.Context(), "SELECT 1").Scan(&n)
			if !errors.As(err, new(*pgconn.PgError)) || s.conn.IsClosed() {
				t.Fatalf("QueryRow = %v, closed %v, want the error message on an open connection", err, s.conn.IsClosed())
			}
			if read := s.tx.QueryRow(t.Context(), "SELECT 2").Scan(&n); read == nil || !s.conn.IsClosed() {
				t.Fatalf("the read for advice = %v, closed %v, want an error and a closed connection", read, s.conn.IsClosed())
			}
			err = fmt.Errorf("%s: %w", name, err)
			s.explain(t.Context(), &err, false)
			if want := tt.want(s); err.Error() != want || errors.As(err, new(*lostError)) {
				t.Errorf("%s: the error of the step =\n%v\nwant\n%s", tt.code, err, want)
			}
		}
	})
	t.Run("a rollback to a savepoint that lost the connection", func(t *testing.T) {
		// The step in the savepoint succeeded, or failed with an error of
		// its own; the rollback after it is the statement whose connection
		// was lost, and the error keeps its step.
		const rollback = "ROLLBACK TO SAVEPOINT kortopi_1; RELEASE SAVEPOINT kortopi_1"
		for _, tt := range []struct {
			name string
			f    error
			want string
		}{
			{"after a step that succeeded", nil, name + ": roll back to the savepoint: " + saidBetween},
			{"after a step that failed", errors.New("cannot scan"), name + ": cannot scan\nroll back to the savepoint: " + saidBetween},
		} {
			s := fakeSession(t, startFake(t, endAt(isQuery(rollback), poolerTimeout)))
			err := s.savepoint(t.Context(), false, func(tx pgx.Tx) error {
				if _, err := tx.Exec(t.Context(), "SELECT 1"); err != nil {
					return err
				}
				return tt.f
			})
			err = fmt.Errorf("%s: %w", name, err)
			s.explain(t.Context(), &err, false)
			if err.Error() != tt.want || !errors.As(err, new(*lostError)) {
				t.Errorf("%s: the error of the step =\n%v\nwant\n%s", tt.name, err, tt.want)
			}
		}
	})
	t.Run("an error that is not of the connection", func(t *testing.T) {
		s := fakeSession(t, startFake(t, endAt(isQuery("SELECT 1"), nil)))
		other := errors.New("cannot scan")
		if err := s.lost(t.Context(), other); !errors.Is(err, other) || errors.As(err, new(*lostError)) {
			t.Errorf("lost on an open connection = %v", err)
		}
	})
	t.Run("an error of the writer of COPY TO", func(t *testing.T) {
		// The driver closes the connection after the error of the writer,
		// in the middle of the answer, and returns that error; the rollback
		// to the savepoint is not sent.
		s := fakeSession(t, startFake(t, copyOut("1\n", "2\n")))
		full := errors.New("no space left on device")
		err := s.savepoint(t.Context(), true, func(tx pgx.Tx) error {
			_, err := tx.Conn().PgConn().CopyTo(t.Context(), &localWriter{w: failedWriter{err: full}}, "COPY s.t TO STDOUT")
			return fmt.Errorf("%s: %w", name, err)
		})
		if !s.conn.IsClosed() {
			t.Fatal("the driver left the connection open after the error of the writer")
		}
		s.explain(t.Context(), &err, false)
		if want := name + ": no space left on device"; err == nil || err.Error() != want || !errors.Is(err, full) {
			t.Errorf("the error of the step =\n%v\nwant\n%s", err, want)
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

// A step in a savepoint that failed as an interrupt came gives its own error
// alone: the driver does not send the rollback to the savepoint under the
// context that the interrupt cancelled, and the rollback is no second
// finding. The rollback is still an error after a step that succeeded, on a
// context whose deadline passed, when the driver sent it, and when its error
// joins the refusal to other errors. After a step that succeeded, the error is
// the refusal itself, which still says that the driver sent nothing
// (cancelledBefore).
func TestRollbackAfterAnInterrupt(t *testing.T) {
	const rollback = "ROLLBACK TO SAVEPOINT kortopi_1; RELEASE SAVEPOINT kortopi_1"
	// The fake server ends the connection at a rollback that reaches it.
	s := fakeSession(t, startFake(t, endAt(isQuery(rollback), nil)))
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithDeadline(t.Context(), time.Now())
	defer stop()
	// refused returns the error of the rollback as savepoint gives it, from
	// the driver, which refuses the statement under a context that is done.
	refused := func(ctx context.Context) error {
		t.Helper()
		_, err := s.tx.Exec(ctx, rollback)
		if !pgconn.SafeToRetry(err) || !errors.Is(err, ctx.Err()) {
			t.Fatalf("Exec under a done context = %v, want an error that is safe to retry and wraps %v", err, ctx.Err())
		}
		return fmt.Errorf("roll back to the savepoint: %w", err)
	}
	step := errors.New("read the rows of table s.t: ERROR: canceling statement due to user request (SQLSTATE 57014)")
	refusal := refused(cancelled)
	for _, tt := range []struct {
		name       string
		err, rbErr error
		want       string
		// alone is the error that rolledBack returns as it is, when it
		// returns one alone, and refusal tells whether that error is the
		// refusal of the driver under a cancelled context.
		alone   error
		refusal bool
	}{
		{"a step that failed, on a cancelled context", step, refusal, step.Error(), step, false},
		{"a step that succeeded, on a cancelled context", nil, refusal, "roll back to the savepoint: timeout: context already done: context canceled", refusal, true},
		{
			"a step that failed, on a context whose deadline passed", step, refused(expired),
			step.Error() + "\nroll back to the savepoint: timeout: context already done: context deadline exceeded", nil, false,
		},
		{
			// The driver sent the rollback, and the interrupt ended its wait
			// for the answer.
			"a rollback that was sent", step, fmt.Errorf("roll back to the savepoint: %w", context.Canceled),
			step.Error() + "\nroll back to the savepoint: context canceled", nil, false,
		},
		{
			"a refusal among other errors", step, errors.Join(errors.New("release the savepoint"), refusal),
			step.Error() + "\nrelease the savepoint\nroll back to the savepoint: timeout: context already done: context canceled", nil, false,
		},
	} {
		got := rolledBack(tt.err, tt.rbErr)
		if got == nil || got.Error() != tt.want {
			t.Errorf("%s: rolledBack =\n%v\nwant\n%s", tt.name, got, tt.want)
		}
		// A join of one error has the text of that error, and is not it.
		_, joined := got.(interface{ Unwrap() []error })
		if tt.alone != nil && (joined || !errors.Is(got, tt.alone)) {
			t.Errorf("%s: rolledBack = %#v, want %#v alone", tt.name, got, tt.alone)
		}
		if cancelledBefore(got) != tt.refusal {
			t.Errorf("%s: cancelledBefore(rolledBack) = %v, want %v", tt.name, !tt.refusal, tt.refusal)
		}
	}
	if s.conn.IsClosed() {
		t.Fatal("the driver sent a rollback under a done context")
	}

	// In the savepoint: the interrupt comes during the step, which fails,
	// or after the step, which succeeded and whose savepoint is to be rolled
	// back. The driver sends neither rollback.
	for _, tt := range []struct {
		name string
		f    error
		want string
	}{
		{"a step that failed", step, step.Error()},
		{"a step that succeeded", nil, "roll back to the savepoint: timeout: context already done: context canceled"},
	} {
		session := fakeSession(t, startFake(t, endAt(isQuery(rollback), nil)))
		ctx, interrupt := context.WithCancel(t.Context())
		err := session.savepoint(ctx, false, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT 1"); err != nil {
				return err
			}
			interrupt()
			return tt.f
		})
		if err == nil || err.Error() != tt.want || session.conn.IsClosed() {
			t.Errorf("%s: savepoint = %v, closed %v, want\n%s\nand the connection open", tt.name, err, session.conn.IsClosed(), tt.want)
		}
		// The error of the step that failed is that error alone, and the
		// error after the step that succeeded is the refusal.
		_, joined := err.(interface{ Unwrap() []error })
		if joined || tt.f != nil && !errors.Is(err, tt.f) || cancelledBefore(err) != (tt.f == nil) {
			t.Errorf("%s: savepoint = %#v, joined %v, refusal %v, want the error of the step alone or the refusal", tt.name, err, joined, cancelledBefore(err))
		}
	}
}

// retryable is an error of the driver that says whether it is safe to retry.
type retryable struct {
	err  error
	safe bool
}

func (e *retryable) Error() string { return "retryable: " + e.err.Error() }

func (e *retryable) Unwrap() error { return e.err }

func (e *retryable) SafeToRetry() bool { return e.safe }

// sameAsCanceled is an error that says that it matches context.Canceled, as
// the error of a dial that a context cancelled does.
type sameAsCanceled struct{}

func (sameAsCanceled) Error() string { return "operation was canceled" }

func (sameAsCanceled) Is(target error) bool { return errors.Is(target, context.Canceled) }

// A statement that the driver did not send under a cancelled context is the
// one whose chain holds an error that is safe to retry and wraps
// context.Canceled itself, with nothing between: an error between, a join, or
// an error that only matches context.Canceled is not one.
func TestCancelledBefore(t *testing.T) {
	t.Parallel()

	refusal := &retryable{err: context.Canceled, safe: true}
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{"the refusal", refusal, true},
		{"the refusal in the error of a step", fmt.Errorf("start a savepoint: %w", fmt.Errorf("timeout: %w", refusal)), true},
		{"context.Canceled alone", fmt.Errorf("read the rows: %w", context.Canceled), false},
		{"not safe to retry", &retryable{err: context.Canceled}, false},
		{"an error between", &retryable{err: fmt.Errorf("receive: %w", context.Canceled), safe: true}, false},
		{"a join", &retryable{err: errors.Join(context.Canceled), safe: true}, false},
		{"an error that matches context.Canceled", &retryable{err: sameAsCanceled{}, safe: true}, false},
		{"a deadline", &retryable{err: context.DeadlineExceeded, safe: true}, false},
		{"a join of the refusal", errors.Join(refusal), false},
	} {
		if got := cancelledBefore(tt.err); got != tt.want {
			t.Errorf("%s: cancelledBefore(%v) = %v, want %v", tt.name, tt.err, got, tt.want)
		}
	}
}

// noWatch watches the context of a statement and does nothing when it is
// done: the statement that runs as an interrupt comes ends as the server
// answers it, and the interrupt reaches the next statement.
type noWatch struct{}

func (noWatch) HandleCancel(context.Context) {}

func (noWatch) HandleUnwatchAfterCancel() {}

// A read of an export that ended at a statement that the driver did not
// send, as the interrupt came before it, says so
// (dialect.NotSentAfterInterruptError), so that the command leaves it out.
// In step 3, the read of a table: the start of the savepoint, the read, the
// release of the savepoint, and the check of the table after the read. In
// SQL, the read is a query that the session prepares in a round trip of its
// own first: an interrupt as the server answers the preparation keeps the
// execution unsent, although the preparation ran, and one as the server
// answers the execution keeps the release unsent. In step 2, the read of the
// tables of a schema and the first read of the catalogs that describe the
// tables, which are queries of the same kind: before the query, and at its
// preparation. A read that ran, and that the cancel of the interrupt ended,
// gives the error message of PostgreSQL.
func TestExportStepNotSentAfterAnInterrupt(t *testing.T) {
	table := declaration.TableName{Schema: "s", Name: "t"}
	const refused = "timeout: context already done: context canceled"
	canceled := &pgproto3.ErrorResponse{
		Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: queryCanceled, Message: "canceling statement due to user request",
		File: "postgres.c", Line: 3380, Routine: "ProcessInterrupts",
	}
	// query returns whether a message is a simple query that starts with
	// prefix; prepares and executes whether it is the Parse of a query, or an
	// Execute, of the extended protocol.
	query := func(prefix string) func(pgproto3.FrontendMessage) bool {
		return func(m pgproto3.FrontendMessage) bool {
			q, ok := m.(*pgproto3.Query)
			return ok && strings.HasPrefix(q.String, prefix)
		}
	}
	prepares := func(m pgproto3.FrontendMessage) bool {
		_, ok := m.(*pgproto3.Parse)
		return ok
	}
	executes := func(m pgproto3.FrontendMessage) bool {
		_, ok := m.(*pgproto3.Execute)
		return ok
	}
	// A reader is a read of an export: run runs it, and copy is true for a
	// read in CSV, a COPY, which is a simple query, and false for a query of
	// the extended protocol, whose first execution is the read.
	type reader struct {
		run  func(context.Context, *Session) error
		copy bool
	}
	write := func(format declaration.Format) reader {
		return reader{func(ctx context.Context, s *Session) error {
			_, err := s.Write(ctx, io.Discard, export.Request{Table: table, Columns: []string{"c"}, Format: format})
			return err
		}, format == declaration.CSV}
	}
	inCSV, inSQL := write(declaration.CSV), write(declaration.SQL)
	tables := reader{run: func(ctx context.Context, s *Session) error {
		_, err := s.Tables(ctx, []string{"s"})
		return err
	}}
	describe := reader{run: func(ctx context.Context, s *Session) error {
		_, err := s.Describe(ctx, []declaration.TableName{table})
		return err
	}}
	const cancelEnded = "ERROR: canceling statement due to user request (SQLSTATE 57014)"
	for _, tt := range []struct {
		name string
		read reader
		// at is the message of the session as which the interrupt comes,
		// before the server answers it, and end the error message of the
		// answer when it is not nil; with at nil, the interrupt comes before
		// the step.
		at     func(pgproto3.FrontendMessage) bool
		end    *pgproto3.ErrorResponse
		want   string
		unsent bool
	}{
		{"before the savepoint", inCSV, nil, nil, "start a savepoint: " + refused, true},
		{"before the read", inCSV, query("SAVEPOINT kortopi_1"), nil, "read the rows of table s.t: " + refused, true},
		{"before the release of the savepoint", inCSV, query("COPY "), nil, "release the savepoint: " + refused, true},
		{
			"before the check after the read", inCSV, query("RELEASE SAVEPOINT"), nil,
			"check that the tables that the export read are those of its snapshot: " + refused, true,
		},
		{"during the read", inCSV, query("COPY "), canceled, "read the rows of table s.t: " + cancelEnded, false},
		{"in SQL, before the read", inSQL, query("SAVEPOINT kortopi_1"), nil, "read the rows of table s.t: " + refused, true},
		{"in SQL, at the preparation of the read", inSQL, prepares, nil, "read the rows of table s.t: " + refused, true},
		{"in SQL, at the execution of the read", inSQL, executes, nil, "release the savepoint: " + refused, true},
		{
			"in SQL, before the check after the read", inSQL, query("RELEASE SAVEPOINT"), nil,
			"check that the tables that the export read are those of its snapshot: " + refused, true,
		},
		{"in SQL, during the read", inSQL, executes, canceled, "read the rows of table s.t: " + cancelEnded, false},
		{"before the read of the tables of a schema", tables, nil, nil, "read the tables of the schemas: " + refused, true},
		{"at the preparation of the read of the tables of a schema", tables, prepares, nil, "read the tables of the schemas: " + refused, true},
		{"during the read of the tables of a schema", tables, executes, canceled, "read the tables of the schemas: " + cancelEnded, false},
		{"before the description of the tables", describe, nil, nil, "read the columns of the tables: " + refused, true},
		{"at the preparation of the description of the tables", describe, prepares, nil, "read the columns of the tables: " + refused, true},
		{"during the description of the tables", describe, executes, canceled, "read the columns of the tables: " + cancelEnded, false},
	} {
		ctx, interrupt := context.WithCancel(t.Context())
		answer := copyOut("1\n")
		if !tt.read.copy {
			ends := map[int]execEnd{}
			if tt.end != nil {
				ends[1] = execEnd{err: tt.end}
			}
			answer = extended(1, ends)
		}
		addr := startFake(t, func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
			if tt.at != nil && tt.at(m) {
				interrupt()
				if tt.end != nil && tt.read.copy {
					be.Send(tt.end)
					be.Send(&pgproto3.ReadyForQuery{TxStatus: 'E'})
					_ = be.Flush()
					return true
				}
			}
			return answer(be, m)
		})
		s := fakeSession(t, addr, func(cfg *pgx.ConnConfig) {
			cfg.BuildContextWatcherHandler = func(*pgconn.PgConn) ctxwatch.Handler { return noWatch{} }
		})
		s.apply, s.export = false, true
		s.tables = map[declaration.TableName]*tableMeta{table: {name: table, exists: true, schemaUsage: true, oid: 1, columns: []columnMeta{{name: "c", selectable: true}}}}
		if tt.at == nil {
			interrupt()
		}
		err := tt.read.run(ctx, s)
		if err == nil || err.Error() != tt.want || errors.As(err, new(*dialect.NotSentAfterInterruptError)) != tt.unsent || s.conn.IsClosed() {
			t.Errorf("%s: the read = %v, not sent %v, closed %v, want\n%s\nnot sent %v, and the connection open",
				tt.name, err, errors.As(err, new(*dialect.NotSentAfterInterruptError)), s.conn.IsClosed(), tt.want, tt.unsent)
		}
	}
}

// The error of a write whose error message did not come from PostgreSQL
// gives the advice of such a message once: at the end, after the loss of the
// connection when the connection was lost after the message, and without it
// after a FATAL, which says why the session ended, with or without the field
// that PostgreSQL never translates (ADR-0070, ADR-0072).
func TestLostWriteGivesItsAdviceOnce(t *testing.T) {
	const statement = "update table s.t"
	fatalOfPostgreSQL := *poolerFatal
	fatalOfPostgreSQL.SeverityUnlocalized = "FATAL"
	for _, tt := range []struct {
		name string
		end  *pgproto3.ErrorResponse
		want string
	}{
		{"an ERROR", poolerTimeout, statement + ": query timeout: " + lostAfter + ": " + betweenAdvice},
		{"a FATAL without the field that PostgreSQL never translates", poolerFatal, statement + ": query timeout: " + betweenAdvice},
		{"a FATAL with it", &fatalOfPostgreSQL, statement + ": query timeout: " + betweenAdvice},
	} {
		s := fakeSession(t, startFake(t, extended(1, map[int]execEnd{1: {err: tt.end, close: true}})))
		var n int64
		read := s.tx.QueryRow(t.Context(), "SELECT 1").Scan(&n)
		var pgErr *pgconn.PgError
		if !errors.As(read, &pgErr) || !s.conn.IsClosed() {
			t.Fatalf("%s: QueryRow = %v, closed %v, want the error message and a closed connection", tt.name, read, s.conn.IsClosed())
		}
		var err error = &writeError{statement: statement, err: pgErr, advice: "the advice of PostgreSQL's own error"}
		s.explain(t.Context(), &err, false)
		if err.Error() != tt.want || strings.Count(err.Error(), betweenAdvice) != 1 {
			t.Errorf("%s: the error of the write =\n%v\nwant\n%s", tt.name, err, tt.want)
		}
	}
}

// The read of the identity of the commit, in a savepoint, before the commit,
// says that the connection was lost, once: the rollback to its savepoint
// found the connection closed (ADR-0069, ADR-0071). An error message that
// answers the read, after which the connection closed, is no refusal of the
// read after which the commit goes on, nor, with 25P02, a transaction that
// had failed: the driver keeps the status of the transaction from before the
// close.
func TestLostReadBeforeCommit(t *testing.T) {
	const step = "commit the apply: read the ID of the transaction before the commit"
	for _, tt := range []struct {
		end  *pgproto3.ErrorResponse
		said string
	}{{nil, saidWithout}, {poolerTimeout, saidBetween}} {
		// The read is a statement of the extended protocol: the Sync of its
		// description comes first.
		s := fakeSession(t, startFake(t, endAt(isSync, tt.end)))
		wantLost(t, s.PrepareCommit(t.Context()), step, tt.said)
	}
	failed := &pgproto3.ErrorResponse{
		Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: inFailedTransaction,
		Message: "current transaction is aborted, commands ignored until end of transaction block", File: "postgres.c", Line: 1110, Routine: "exec_parse_message",
	}
	for _, tt := range []struct {
		end  *pgproto3.ErrorResponse
		said string
	}{
		{poolerTimeout, saidBetween},
		{serverTimeout, saidServer},
		{failed, failed.Severity + ": " + failed.Message + " (SQLSTATE 25P02): " + lostAfter + ": " + lostWhere},
	} {
		s := fakeSession(t, startFake(t, extended(4, map[int]execEnd{1: {err: tt.end, close: true}})))
		wantLost(t, s.PrepareCommit(t.Context()), step, tt.said)
	}
}

// After PostgreSQL refused the first read of the identity of the commit, as
// for a role that lacks EXECUTE on one of its functions, an error message
// that answers the second read, after which the connection closed, stops the
// apply before the commit: the commit would find the connection closed
// (ADR-0069, ADR-0071).
func TestLostSecondReadBeforeCommit(t *testing.T) {
	denied := &pgproto3.ErrorResponse{
		Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "42501", Message: "permission denied for function pg_postmaster_start_time",
		File: "aclchk.c", Line: 2843, Routine: "aclcheck_error",
	}
	s := fakeSession(t, startFake(t, extended(4, map[int]execEnd{1: {err: denied}, 2: {err: poolerTimeout, close: true}})))
	wantLost(t, s.PrepareCommit(t.Context()), "commit the apply: read the ID of the transaction before the commit", saidBetween)
}

// A commit that the driver did not send, on a connection that had closed
// before, changed nothing, and says so, as an outcome that is known
// (ADR-0071).
func TestCommitNotSent(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		s := fakeSession(t, startFake(t, endAt(isQuery("SELECT 1"), nil)))
		s.application, s.pid, s.xactStart = "kortopi", 386, goneOnBegan
		if _, err := s.tx.Exec(t.Context(), "SELECT 1"); err == nil || !s.conn.IsClosed() {
			t.Fatalf("Exec = %v, closed %v, want an error and a closed connection", err, s.conn.IsClosed())
		}
		s.commitID = testIdentity
		s.statusHook = func(context.Context, string) (askedStatus, error) {
			t.Error("the session asked what became of a transaction whose commit it did not send")
			return askedStatus{}, io.ErrUnexpectedEOF
		}
		answered := false
		err := s.Commit(dialect.WithCommitAnswered(t.Context(), func() { answered = true }))
		want := "commit the apply: conn closed: the connection to the server had closed before the commit, so kortopi did not send it: " + lostWhere
		if err == nil || err.Error() != want || errors.Is(err, apply.ErrUnknownOutcome) || !answered {
			t.Errorf("Commit = %v, answered %v, want\n%s, answered", err, answered, want)
		}
		if !interrupt {
			// The commit did not reach the server, and the session may go on
			// there, as before the commit (ADR-0075).
			if got := goneOnLine(s.closeOwn(t.Context())); got != goneOnApply {
				t.Errorf("Close =\n%s\nwant\n%s", got, goneOnApply)
			}
			continue
		}
		// After an interrupt, the session is one whose end the server did
		// not confirm, as before the commit (ADR-0043): it may still hold its
		// locks there.
		run, stop := context.WithCancel(t.Context())
		stop()
		s.run = run
		if err := s.closeOwn(t.Context()); err == nil || !strings.HasPrefix(err.Error(), "the server did not confirm within 1s that the session of the apply ended") {
			t.Errorf("Close after an interrupt = %v, want the line of a session whose end the server did not confirm", err)
		}
	}
}

// A commit whose write to the connection failed, before any byte of it left
// kortopi or after some did, has an outcome that is not known: the driver
// says that the first is safe to retry, but kortopi does not tell it from a
// commit that left, and only a commit that the driver refused to send on a
// connection that it had closed before changed nothing (ADR-0069, ADR-0071).
func TestCommitWhoseWriteFails(t *testing.T) {
	broken := errors.New("write: broken pipe")
	for _, tt := range []struct {
		name    string
		written int
	}{{"no byte written", 0}, {"some bytes written", 3}} {
		conn := &failingConn{err: broken, written: tt.written}
		s := fakeSession(t, startFake(t, endAt(func(pgproto3.FrontendMessage) bool { return false }, nil)), conn.dial)
		s.commitID = testIdentity
		conn.failing.Store(true)
		answered := false
		err := s.Commit(dialect.WithCommitAnswered(t.Context(), func() { answered = true }))
		if !errors.Is(err, apply.ErrUnknownOutcome) || !errors.Is(err, broken) || answered {
			t.Errorf("%s: Commit = %v, answered %v, want an outcome that is not known", tt.name, err, answered)
		}
	}
}

// failingConn is a connection whose writes fail with err once failing is
// true, after they wrote the first written bytes.
type failingConn struct {
	net.Conn
	err     error
	written int
	failing atomic.Bool
	dialed  atomic.Bool
}

// dial makes the first connection of the driver through c
// (pgx.ConnConfig); a later one, as of a cancel request, is a plain one.
func (c *failingConn) dial(cfg *pgx.ConnConfig) {
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil || !c.dialed.CompareAndSwap(false, true) {
			return conn, err
		}
		c.Conn = conn
		return c, nil
	}
}

func (c *failingConn) Write(p []byte) (int, error) {
	if !c.failing.Load() {
		return c.Conn.Write(p)
	}
	n, _ := c.Conn.Write(p[:min(c.written, len(p))])
	return n, c.err
}

// A read of a sequence whose connection closed stops the run, whatever
// ended the read: the plan does not go on with the sequence unread, nor the
// apply with the sequence unmoved, on a session that can do nothing more,
// and the error says that the connection was lost (ADR-0071). The read ran
// in a savepoint, after the read of the bound of its wait for a lock.
func TestSequenceErrorAfterTheConnectionClosed(t *testing.T) {
	const rollback = "ROLLBACK TO SAVEPOINT kortopi_1; RELEASE SAVEPOINT kortopi_1"
	locked := &pgproto3.ErrorResponse{
		Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: lockNotAvailable, Message: "canceling statement due to lock timeout",
		File: "proc.c", Line: 1513, Routine: "ProcSleep",
	}
	o := &ownedSequence{name: plan.SequenceName{Schema: "app", Name: "t_id_seq"}, schemaIdent: "app", ident: "app.t_id_seq"}
	for _, tt := range []struct {
		name   string
		answer fakeAnswer
		said   string
	}{
		{
			// The read found no row, as for a sequence that another session
			// dropped, and the rollback to the savepoint lost the connection.
			"no row", extended(2, map[int]execEnd{2: {empty: true}}, endAt(isQuery(rollback), nil)),
			"read the sequence: no rows in result set\nroll back to the savepoint: conn closed: " + lostWithout + ": " + lostWhere,
		},
		{
			// An error message that leaves the session usable, but the
			// connection closed after it.
			"an error message", extended(2, map[int]execEnd{2: {err: locked, close: true}}),
			"read the sequence: ERROR: canceling statement due to lock timeout (SQLSTATE 55P03): " + lostAfter + ": " + lostWhere,
		},
	} {
		s := fakeSession(t, startFake(t, tt.answer))
		_, why, _, err := s.readPosition(t.Context(), "read", o, "NULL", "NULL")
		if err == nil {
			t.Fatalf("%s: readPosition = %q and no error, want the error of a lost connection", tt.name, why)
		}
		err = fmt.Errorf("read the sequence: %w", err)
		s.explain(t.Context(), &err, false)
		if err.Error() != tt.said || !errors.As(err, new(*lostError)) {
			t.Errorf("%s: the error of the read =\n%v\nwant\n%s", tt.name, err, tt.said)
		}
	}
}

// A count of the stored rows that the declaration lacks whose statement
// failed with an error message, after which the connection closed, gives
// that error alone: the rollback to its savepoint found the connection
// closed, and is no second finding.
func TestCountAfterTheConnectionClosed(t *testing.T) {
	s := fakeSession(t, startFake(t, endAt(isSync, poolerTimeout)))
	s.beforeCount = func(ctx context.Context, tx pgx.Tx) error {
		// The reader of a statement of the extended protocol with its
		// parameters returns the error message, and the driver closes the
		// connection.
		return tx.Conn().PgConn().ExecParams(ctx, "SELECT $1::integer", [][]byte{[]byte("1")}, nil, nil, nil).Read().Err
	}
	_, _, err := s.countUndeclared(t.Context(), s.tx, declaration.TableName{Schema: "s", Name: "t"}, nil)
	if want := "count the stored rows of table s.t that the declaration lacks: ERROR: query timeout (SQLSTATE 08P01)"; err == nil || err.Error() != want {
		t.Errorf("countUndeclared = %v, want %s", err, want)
	}
}

// A commit whose connection is lost after an error message has that message
// for its answer, and its outcome is not known, as the session cannot ask
// the server; without a message, the cause says that the connection was
// lost. A FATAL, also without the field that PostgreSQL never translates,
// says why the session ended, and the session asks nothing (ADR-0069,
// ADR-0071, ADR-0072).
func TestLostCommit(t *testing.T) {
	unknown := "commit the apply: the commit got no answer from the database, so it is not known whether the changes were made: " + testAdvice
	for _, tt := range []struct {
		end   *pgproto3.ErrorResponse
		cause string
	}{
		{end: poolerTimeout, cause: "ERROR: query timeout (SQLSTATE 08P01), " + betweenCause +
			", and then the connection had closed, so the session could not ask the server what became of the transaction"},
		{end: poolerFatal, cause: "FATAL: query timeout (SQLSTATE 08P01), " + betweenCause + ")"},
		{cause: "conn closed: " + saidWithout + ")"},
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
// forgets it once a byte of another message comes. The first step that takes
// the close of the connection takes the message too, and a later step takes
// neither.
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
			first, m := w.takeClose()
			if m != nil {
				got = m.Error()
			}
			if !first || got != tt.want {
				t.Errorf("%s, in pieces of %d bytes: the first take is %v, with the last error message %q, want true, with %q", tt.name, size, first, got, tt.want)
			}
			if again, m := w.takeClose(); again || m != nil {
				t.Errorf("%s: a second take = %v, %v, want false and nothing", tt.name, again, m)
			}
		}
	}

	// The watch keeps whether PostgreSQL said that it ends the session, also
	// after another message, and in any pieces: an error message of FATAL of
	// PostgreSQL, or the warning of quickdie, and not a FATAL or a warning
	// of something between, nor another warning of PostgreSQL (ADR-0075).
	crash := pgproto3.NoticeResponse{
		Severity: "WARNING", SeverityUnlocalized: "WARNING", Code: "57P02", Message: "terminating connection because of crash of another server process",
		File: "postgres.c", Line: 2895, Routine: "quickdie",
	}
	between := crash
	between.File, between.Line, between.Routine = "", 0, ""
	other := crash
	other.Code, other.Message, other.File, other.Line, other.Routine = "01000", "the row is old", "pl_exec.c", 3921, "exec_stmt_raise"
	ready := &pgproto3.ReadyForQuery{TxStatus: 'I'}
	for _, tt := range []struct {
		name  string
		bytes []byte
		want  bool
	}{
		{"a FATAL of PostgreSQL", encode(adminShutdown), true},
		{"a FATAL of PostgreSQL, and another message", encode(adminShutdown, ready), true},
		{"the warning of quickdie", encode(&crash), true},
		{"a FATAL of something between", encode(poolerFatal), false},
		{"an ERROR of PostgreSQL", encode(serverTimeout, ready), false},
		{"a warning of something between", encode(&between), false},
		{"another warning of PostgreSQL", encode(&other, ready), false},
	} {
		for _, size := range []int{1, 3, len(tt.bytes)} {
			w := &messageWatch{}
			for b := tt.bytes; len(b) > 0; b = b[min(size, len(b)):] {
				w.watch(b[:min(size, len(b))])
			}
			g := &guard{messages: w}
			if got := g.serverEnded(); got != tt.want {
				t.Errorf("%s, in pieces of %d bytes: the session ended %v, want %v", tt.name, size, got, tt.want)
			}
		}
	}
}
