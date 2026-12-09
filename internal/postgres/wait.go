package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/dialect"
)

// The SQLSTATEs of PostgreSQL for a statement that waited too long: lock_timeout
// ended its wait for a lock, or statement_timeout, or a cancel, ended the
// statement.
const (
	lockNotAvailable = "55P03"
	queryCanceled    = "57014"
)

// waitError is an error of PostgreSQL that ended a wait, with what happened
// in the words of kortopi. It keeps the error of PostgreSQL.
type waitError struct {
	err    error
	advice string
}

func (e *waitError) Error() string {
	return e.err.Error() + ": " + e.advice
}

func (e *waitError) Unwrap() error {
	return e.err
}

// lockLimit names what limited a wait for a lock: --lock-timeout with its
// value, which kortopi sets in each of its transactions (ADR-0044), or else
// the lock_timeout of the session, as the server, the database, the role, or
// PGOPTIONS set it.
func (s *Session) lockLimit() string {
	if s.lockTimeout > 0 {
		return "--lock-timeout " + s.lockTimeout.String()
	}
	return "lock_timeout of the session"
}

// moreTime says how to give a wait for a lock more time: --lock-timeout,
// unless the run has it already.
func (s *Session) moreTime() string {
	if s.lockTimeout > 0 {
		return ""
	}
	return ", or allow the wait more time with --lock-timeout"
}

// explainWait adds to *err what happened when PostgreSQL ended a statement
// that waited: another session held a lock that the statement needed, and
// lock_timeout or statement_timeout ended the wait. A session waits for a
// lock without limit unless one of these settings is set, as --lock-timeout
// sets lock_timeout. A plan and an export change nothing, and a failed apply
// rolls back, so the advice is to run the command again. After an interrupt,
// the cancel is kortopi's own, and the error gets no advice: its text stays
// as it is, although the error of a statement that the session did not send
// is marked so (unsentAfterInterrupt). An error of the second session of the
// check after the deletions, which says what happened in that session
// (checkError), gets no advice either.
func (s *Session) explainWait(ctx context.Context, err *error) {
	s.explain(ctx, err, true)
}

// explainRead is explainWait for the comparison before the commit of an
// apply (ADR-0042), which reads the tables that the plan read and locked
// already, so a cancel ends it while it works rather than while it waits
// for a lock.
func (s *Session) explainRead(ctx context.Context, err *error) {
	s.explain(ctx, err, false)
}

// explain adds to *err what happened, for explainWait and explainRead: waits
// says whether a cancel most likely came while the statement waited for a
// lock. The error of a commit whose outcome is not known stays as it is,
// also when its cause is such an error message: the advice to run the apply
// again is not true of it (ADR-0069). An error message that did not come
// from PostgreSQL gets betweenAdvice alone, whatever its SQLSTATE says
// (ADR-0070), and a connection that was lost before the answer came says so
// (ADR-0071). After an interrupt, the error of a step that ended at a
// statement that the session did not send says so (unsentAfterInterrupt).
func (s *Session) explain(ctx context.Context, err *error, waits bool) {
	*err = unsentAfterInterrupt(ctx, s.lost(ctx, *err))
	var pgErr *pgconn.PgError
	var explained *waitError
	var check *checkError
	var lost *lostError
	if *err == nil || ctx.Err() != nil || !errors.As(*err, &pgErr) || errors.As(*err, &explained) || errors.As(*err, &check) ||
		errors.As(*err, &lost) || errors.Is(*err, apply.ErrUnknownOutcome) {
		return
	}
	if !fromPostgreSQL(pgErr) {
		*err = fromBetween(*err)
		return
	}
	// The last line of a failed apply says that nothing was changed.
	unchanged := ": nothing was changed"
	if s.apply {
		unchanged = ""
	}
	switch pgErr.Code {
	case lockNotAvailable:
		*err = &waitError{err: *err, advice: fmt.Sprintf("another session holds a lock on a table or on rows that the %s needs, "+
			"and the %s waited for it as long as %s allows%s: run the %s again once that session has released the lock%s",
			s.work(), s.work(), s.lockLimit(), unchanged, s.work(), s.moreTime())}
	case queryCanceled:
		if !waits {
			*err = &waitError{err: *err, advice: fmt.Sprintf("the statement was cancelled, by statement_timeout or by another session%s: "+
				"run the %s again, and allow the statement more time if statement_timeout ended it", unchanged, s.work())}
			return
		}
		*err = &waitError{err: *err, advice: fmt.Sprintf("the statement was cancelled, by statement_timeout or by another session, "+
			"often while it waited for a lock that another session holds%s: run the %s again once that session has released the lock, or allow the statement more time",
			unchanged, s.work())}
	}
}

// unsentAfterInterrupt returns err, the error of a step of a session, as a
// *dialect.NotSentAfterInterruptError when the step ended at a statement that
// the session did not send because an interrupt had cancelled ctx, the
// context of the run, before it (cancelledBefore): the command that reports
// the interrupt leaves that error out. Otherwise, and for the error of a step
// that failed before the interrupt (ADR-0055), it returns err as it is. The
// steps of a session call it through explain, and the opening of a session
// before it joins the line of a session that the server did not confirm
// ended, so that the mark stays on the error of the step alone.
func unsentAfterInterrupt(ctx context.Context, err error) error {
	if ctx.Err() == nil || !cancelledBefore(err) || errors.As(err, new(*dialect.FailedBeforeInterruptError)) {
		return err
	}
	return &dialect.NotSentAfterInterruptError{Err: err}
}

// waitForLockError is the error of an apply that waited for the lock of
// kortopi until lock_timeout or statement_timeout ended the wait: another
// apply held it all that time, or the session of an apply that was stopped
// and that the server has not ended yet. Such a session may be in its
// commit, as while it waits for a synchronous standby, after the server made
// the commit: ending it does not undo the commit, so the advice says to run
// a plan before the next apply (ADR-0069).
//
// Behind a connection pooler, this apply holds a server connection of the
// pool while it waits, and the other apply may wait all that time for one,
// as the second connection of the check after its deletions does, so the
// error says so, as kortopi cannot see whether a pooler is there (ADR-0070).
// An error message that did not come from PostgreSQL is not one of these
// limits: the error says where it came from (fromBetween).
func (s *Session) waitForLockError(database string, err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || !fromPostgreSQL(pgErr) {
		return fmt.Errorf("wait for another apply on database %q: %w", database, err)
	}
	// What ended the wait: a lock timeout, which is the flag's when the run
	// has one, or a cancel, which the flag never makes.
	var what string
	switch pgErr.Code {
	case lockNotAvailable:
		what = fmt.Sprintf("the other apply held the lock of kortopi longer than %s allows", s.lockLimit())
	case queryCanceled:
		what = "the wait for the lock of kortopi, which the other apply held, was cancelled, by statement_timeout of the session or by another session"
	default:
		return fmt.Errorf("wait for another apply on database %q: %w", database, err)
	}
	return fmt.Errorf("wait for another apply on database %q: %w: %s, "+
		"and behind a connection pooler, the other apply may have waited all that time for a server connection of the pool that this apply held: "+
		"run the apply again once the other apply has ended, or, when no other apply runs, find the session that holds the lock in pg_stat_activity, "+
		"as an apply that was stopped may leave it, and end it with pg_terminate_backend; "+
		"ending a session in its commit does not undo a commit that the server has made, as for a session that waits for a synchronous standby: "+
		"the commit stays on that server, and a synchronous standby may lack it, so run kortopi plan after you end the session, before you apply again",
		database, err, what)
}
