package postgres

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// serverRoutine marks an error message of a test as one that PostgreSQL
// sent, which names the routine of its source that raised it
// (fromPostgreSQL). An error message of a test without it stands for one
// that something between kortopi and the server made up, such as a
// connection pooler.
const serverRoutine = "test"

// The texts of the errors of a connection pooler that the tests stand in
// for: the end of the wait of a client for a server connection of the pool,
// and of a query that ran longer than the pooler allows.
var (
	poolWaitEnded = &pgconn.PgError{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "08P01", Message: "query_wait_timeout"}
	queryTimedOut = &pgconn.PgError{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "08P01", Message: "query timeout"}
)

// An error message came from PostgreSQL when it names where in the source of
// PostgreSQL it was raised: the file, the line, or the routine. The
// experiments of ADR-0070 found all three in every error of PostgreSQL 15 and
// 18; any one of them is enough.
func TestFromPostgreSQL(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		err  *pgconn.PgError
		want bool
	}{
		{&pgconn.PgError{Severity: "ERROR", Code: "22012", Message: "division by zero", File: "int.c", Line: 841, Routine: "int4div"}, true},
		{&pgconn.PgError{Severity: "FATAL", Code: "57P01", File: "postgres.c"}, true},
		{&pgconn.PgError{Severity: "FATAL", Code: "28P01", Line: 326}, true},
		{&pgconn.PgError{Severity: "ERROR", Code: "P0001", Routine: "exec_stmt_raise"}, true},
		{poolWaitEnded, false},
		{queryTimedOut, false},
		{&pgconn.PgError{}, false},
	} {
		if got := fromPostgreSQL(tt.err); got != tt.want {
			t.Errorf("fromPostgreSQL(%+v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

// An error message that did not come from PostgreSQL says so once, with the
// two limits of a connection pooler that end a query or a wait, after the
// whole error: the error of a write in place of its advice, and the error of
// a connection on the line of its attempt. An error of PostgreSQL, and an
// error that holds none, stay as they are.
func TestFromBetween(t *testing.T) {
	t.Parallel()

	advice := ": the error did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler: " +
		"read it as an error of that thing, such as one of its limits on the time of a query or on the wait for a server connection of a pool"
	wrapped := fmt.Errorf("begin the transaction of the apply: %w", poolWaitEnded)
	got := fromBetween(wrapped)
	if want := "begin the transaction of the apply: FATAL: query_wait_timeout (SQLSTATE 08P01)" + advice; got.Error() != want {
		t.Errorf("fromBetween =\n%s\nwant\n%s", got, want)
	}
	if !errors.Is(got, poolWaitEnded) {
		t.Errorf("fromBetween lost the error %v", poolWaitEnded)
	}
	if again := fromBetween(fmt.Errorf("begin: %w", got)); again.Error() != "begin: "+got.Error() {
		t.Errorf("a second fromBetween = %s", again)
	}

	write := &writeError{statement: "update table m.status", err: queryTimedOut, advice: "a row to update breaks a constraint"}
	if want := "update table m.status: query timeout" + advice; write.Error() != want {
		t.Errorf("writeError =\n%s\nwant\n%s", write, want)
	}
	if got := fromBetween(write); !errors.Is(got, write) || got.Error() != write.Error() {
		t.Errorf("fromBetween of the error of a write = %s, want it as it is", got)
	}

	server := &pgconn.PgError{Routine: serverRoutine, Severity: "ERROR", Code: "22012", Message: "division by zero"}
	for _, err := range []error{nil, io.EOF, server, fmt.Errorf("read: %w", server)} {
		if got := fromBetween(err); !errors.Is(got, err) || (err != nil && got.Error() != err.Error()) {
			t.Errorf("fromBetween(%v) = %v, want it as it is", err, got)
		}
	}

	// The second line of a connection that failed: the error says where the
	// message came from on the line of the attempt, and nowhere else.
	attempt := fmt.Errorf("127.0.0.1:6432 (127.0.0.1): server error: %w", poolWaitEnded)
	lines := attemptCauses([]error{attempt}, func(string) bool { return true }, true)
	if want := attempt.Error() + advice; len(lines) != 1 || lines[0] != want {
		t.Errorf("attemptCauses = %q, want %q", lines, want)
	}
	failure := &connectFailure{msg: "cannot connect", err: attempt}
	if got := fromBetween(failure); !errors.Is(got, failure) || got.Error() != failure.Error() {
		t.Errorf("fromBetween of a failed connection = %s, want it as it is", got)
	}
}

// A statement whose error message did not come from PostgreSQL gets the
// advice of fromBetween in place of the advice of its SQLSTATE: a lock
// timeout or a cancel that a connection pooler made up is no wait for a
// lock.
func TestExplainWaitOfAnErrorFromBetween(t *testing.T) {
	t.Parallel()

	for _, code := range []string{lockNotAvailable, queryCanceled, "08P01"} {
		pooled := &pgconn.PgError{Severity: "ERROR", Code: code, Message: "query timeout"}
		err := fmt.Errorf("read table m.status: %w", pooled)
		(&Session{apply: true}).explainWait(t.Context(), &err)
		if want := fromBetween(fmt.Errorf("read table m.status: %w", pooled)).Error(); err.Error() != want {
			t.Errorf("explainWait of %s =\n%s\nwant\n%s", code, err, want)
		}
	}

	// The wait for the lock of kortopi that an error not of PostgreSQL ended
	// says only where the error came from, when the session opens.
	err := (&Session{apply: true}).waitForLockError("app", queryTimedOut)
	if want := `wait for another apply on database "app": ERROR: query timeout (SQLSTATE 08P01)`; err.Error() != want {
		t.Errorf("waitForLockError of an error not of PostgreSQL = %s, want %s", err, want)
	}

	// The advice of a SQLSTATE does not reach the error of a write that a
	// pooler answered.
	write := &writeError{statement: "commit", err: queryTimedOut, advice: adviceFor(queryTimedOut, "commit", declaration.TableName{})}
	if want := "commit: query timeout: " + betweenAdvice; write.Error() != want {
		t.Errorf("writeError of the commit =\n%s\nwant\n%s", write, want)
	}
}
