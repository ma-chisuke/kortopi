package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/ma-chisuke/kortopi/internal/apply"
)

// This file holds how an apply learns the outcome of a commit whose answer
// is an error message that may not come from PostgreSQL, as one that a
// connection pooler between kortopi and the server sends: it asks the server
// what became of the transaction, and names the session and the transaction
// in the error of a commit whose outcome is not known (ADR-0069).

// identitySQL reads, in the transaction of an apply, last before its commit,
// the transaction and the session (transactionSQL), and the start of the
// server (serverStartSQL).
const identitySQL = transactionSQL + `, ` + serverStartSQL

// transactionSQL reads the ID of the transaction, in text, or NULL when the
// transaction has none, as when it wrote nothing, and the process ID of the
// server that runs it.
const transactionSQL = `SELECT pg_catalog.pg_current_xact_id_if_assigned()::pg_catalog.text, pg_catalog.pg_backend_pid()`

// statusSQL asks, after the commit, what became of the transaction $1, as
// pg_xact_status tells it: committed, aborted, in progress, or NULL for a
// transaction too old to be known; whether the server is in recovery, as a
// standby is; and the start of the server (serverStartSQL).
const statusSQL = `SELECT pg_catalog.pg_xact_status($1::pg_catalog.text::pg_catalog.xid8), pg_catalog.pg_is_in_recovery(), ` + serverStartSQL

// serverStartSQL reads what tells a run of a server from another
// (serverStart): when its postmaster started, and when the statistics of its
// archiver were last reset, which a restart after a crash does.
const serverStartSQL = `pg_catalog.pg_postmaster_start_time(), (SELECT a.stats_reset FROM pg_catalog.pg_stat_get_archiver() AS a)`

// commitStatusWait bounds the question of what became of a commit, and
// commitStatusPoll is how often the question is asked again while the
// server says that the transaction is in progress. A commit that a cancel or
// the end of its session stops, as a connection pooler may do when its own
// limit of time passes, ends on the server within milliseconds; a commit that
// waits for a synchronous standby or for a lock in a deferred trigger may
// take longer than any wait, and its outcome is then not known.
const (
	commitStatusWait = 2 * time.Second
	commitStatusPoll = 100 * time.Millisecond
)

// commitIdentity is what the session of an apply reads in its transaction,
// last before the commit (readIdentity): the transaction and the session as
// the server knows them, and the run of the server. With them, the session
// can ask the server what became of the transaction, and the error of a
// commit whose outcome is not known can say how to learn it.
type commitIdentity struct {
	// xid is the ID of the transaction, in text, as pg_xact_status takes it:
	// empty when the transaction has none, or when the session could not
	// read it.
	xid string
	// pid is the process ID of the server that runs the transaction, or 0.
	pid int32
	// server is the run of the server that runs the transaction, or zero
	// when the session could not read it.
	server serverStart
}

// knowsServer reports whether the session read the run of the server, without
// which it cannot believe what a server answers of the transaction.
func (id commitIdentity) knowsServer() bool {
	return !id.server.postmaster.IsZero()
}

// serverStart tells a run of a server from another. The start of its
// postmaster tells another server, or the same one after a restart, but not
// after the restart that follows a crash of one of its processes, which
// keeps the postmaster and so its start: that restart resets the statistics
// of the server, among them the time of the last reset of the statistics of
// the archiver, which any role reads. Recovery after such a crash can give
// the ID of a transaction whose records were lost to a new transaction, so a
// question to that server could get the outcome of another transaction.
type serverStart struct {
	postmaster time.Time
	reset      pgtype.Timestamptz
}

// equal reports whether s and o are the same run of a server.
func (s serverStart) equal(o serverStart) bool {
	if !s.postmaster.Equal(o.postmaster) || s.reset.Valid != o.reset.Valid {
		return false
	}
	return !s.reset.Valid || s.reset.Time.Equal(o.reset.Time)
}

// PrepareCommit reads the identity of the commit of the apply
// (readIdentity), last before the commit, for Commit. The apply calls it
// under the context of its run, so an interrupt during the read stops the
// apply before the commit, with a cancel request, as it stops any statement
// before the commit: the commit, which no cancel request may reach, has not
// started (ADR-0043, ADR-0069).
func (s *Session) PrepareCommit(ctx context.Context) error {
	switch {
	case !s.apply:
		return errNotApply
	case s.closed || s.committed:
		return errors.New("the session has ended: there is nothing to commit")
	}
	id, err := s.readIdentity(ctx)
	if err != nil {
		if ctx.Err() == nil {
			// A connection that was lost says so (ADR-0071), and an error
			// message that did not come from PostgreSQL says so (ADR-0070).
			return fromBetween(s.lost(ctx, err))
		}
		return err
	}
	s.commitID = id
	return nil
}

// readIdentity reads the identity of the commit of the apply, in a savepoint.
// A transaction that had failed before refuses every statement, and its
// commit rolls back: the commit then goes on without the identity. A read
// that fails with an error message that the savepoint contains, as for a role
// that lacks EXECUTE on one of its functions, is read again without the run
// of the server: the commit then goes on with the transaction and the session
// alone, or without them when that read fails too. Any other error, as of a
// connection that broke or of an interrupt, is the error of the read, which
// stops the apply before the commit.
func (s *Session) readIdentity(ctx context.Context) (commitIdentity, error) {
	if s.identityHook != nil {
		return s.identityHook(ctx)
	}
	var id commitIdentity
	var xid pgtype.Text
	err := s.readInSavepoint(ctx, identitySQL, &xid, &id.pid, &id.server.postmaster, &id.server.reset)
	var refused *refusedReadError
	if errors.As(err, &refused) {
		// The second read costs its round trips only after the first one
		// failed.
		id, xid = commitIdentity{}, pgtype.Text{}
		err = s.readInSavepoint(ctx, transactionSQL, &xid, &id.pid)
	}
	switch {
	case err == nil:
		id.xid = xid.String
		return id, nil
	case errors.Is(err, errFailedTransaction), errors.As(err, &refused):
		return commitIdentity{}, nil
	}
	return commitIdentity{}, fmt.Errorf("commit the apply: read the ID of the transaction before the commit: %w", err)
}

// errFailedTransaction is the error of a read in a transaction that had
// failed before it, which refuses every statement until it ends.
var errFailedTransaction = errors.New("the transaction had failed before the read")

// refusedReadError is the error of a read that failed with an error message
// that its savepoint contained: the transaction can still commit.
type refusedReadError struct {
	err error
}

func (e *refusedReadError) Error() string {
	return e.err.Error()
}

func (e *refusedReadError) Unwrap() error {
	return e.err
}

// readInSavepoint runs the query sql, which returns one row, in a savepoint,
// and scans the row into dest. It returns errFailedTransaction for a
// transaction that had failed before, as PostgreSQL says with 25P02, and a
// *refusedReadError for a query that failed with an error message that is
// not FATAL, once the savepoint has rolled the transaction back to where it
// was. Any other error, as of a connection that broke, or after an
// interrupt, is returned as it is, and so is any error once the connection
// has closed: an error message after which the connection closed is the
// last word before its loss, which the apply says (Session.lost), and the
// driver keeps the status of the transaction from before the close.
func (s *Session) readInSavepoint(ctx context.Context, sql string, dest ...any) error {
	var readErr error
	err := s.savepoint(ctx, true, func(tx pgx.Tx) error {
		readErr = tx.QueryRow(ctx, sql).Scan(dest...)
		return readErr
	})
	var pgErr *pgconn.PgError
	switch {
	case err == nil || ctx.Err() != nil || s.conn.IsClosed():
		return err
	case errors.As(err, &pgErr) && pgErr.Code == inFailedTransaction && fromPostgreSQL(pgErr):
		// Only PostgreSQL says that the transaction had failed (ADR-0070).
		return errFailedTransaction
	case readErr != nil && errors.As(readErr, &pgErr) && !fatal(pgErr) && s.conn.PgConn().TxStatus() == 'T':
		return &refusedReadError{err: err}
	}
	return err
}

// fatal reports whether err is an error message that ends the session:
// FATAL or PANIC (severity).
func fatal(err *pgconn.PgError) bool {
	switch severity(err) {
	case "FATAL", "PANIC":
		return true
	}
	return false
}

// severity returns the severity of err, an error message or a notice, such
// as ERROR, FATAL, or WARNING. PostgreSQL sends it twice: in the language of
// the server, and in English, in a field that it never translates, from
// PostgreSQL 9.6 on, which is the one to read. Something between kortopi and
// the server, such as a connection pooler, can send the first field alone,
// in English, as one did with FATAL before it closed the connection: the
// severity is that field then (ADR-0072). Every reading of a severity in
// the package goes through severity.
func severity(err *pgconn.PgError) string {
	if err.SeverityUnlocalized != "" {
		return err.SeverityUnlocalized
	}
	return err.Severity
}

// askedStatus is what the server answered when the session asked what became
// of a transaction (statusSQL).
type askedStatus struct {
	// status is committed, aborted, or in progress, or NULL.
	status   pgtype.Text
	recovery bool
	server   serverStart
}

// commitStatus is what an apply learned of a commit whose answer was an
// error message (askCommit).
type commitStatus struct {
	// committed and aborted say that the server that ran the transaction
	// said so; neither, that the outcome is not known. pending says that
	// the server said that the transaction is in progress.
	committed, aborted, pending bool
	// found says what the session learned when it asked, for the error of
	// an outcome not known: empty when it did not ask.
	found string
}

// askable reports whether err, the error of COMMIT, is an error message
// that the server may not have sent, whose outcome the session can ask
// about: an error that is neither FATAL nor PANIC, which ends the session,
// nor the error of PostgreSQL of a transaction that had failed before the
// commit: the SQLSTATE of an error message that did not come from PostgreSQL
// tells nothing of the transaction (ADR-0070, ADR-0071). The session asks
// only with the ID of the transaction and the run of the server that ran it,
// which it believes alone. After the second interrupt, kortopi waits for the
// server no more, and asks nothing.
func (s *Session) askable(id commitIdentity, err error) bool {
	var pgErr *pgconn.PgError
	return id.xid != "" && id.knowsServer() && errors.As(err, &pgErr) && !fatal(pgErr) &&
		(pgErr.Code != inFailedTransaction || !fromPostgreSQL(pgErr)) && !s.gaveUp()
}

// askCommit asks the server what became of the transaction of a commit
// whose answer was err, an error message that may not come from PostgreSQL
// (askable), on the connection of the session: PostgreSQL refuses a commit
// with such a message, and the transaction is then aborted, but a connection
// pooler can send one while the server goes on with the commit. The session
// believes the answer only from the run of the server that ran the
// transaction, and not in recovery (serverStart).
//
// The question asks again while the transaction is in progress, every
// commitStatusPoll, as long as commitStatusWait leaves time for it. No
// cancel request leaves kortopi, as during the commit (ADR-0043): the bound
// and the second interrupt end the wait for the answer, and with it the
// connection, and the last answer stands; what the session found says which
// of them ended it. The first interrupt does not end it, as it does not end
// the wait for the answer of the commit.
//
// The driver closes the connection itself after an error message whose
// ReadyForQuery does not say that no transaction is open, which PostgreSQL
// never sends in answer to COMMIT: the session then cannot ask.
func (s *Session) askCommit(ctx context.Context, id commitIdentity, err error) commitStatus {
	if !s.askable(id, err) {
		return commitStatus{}
	}
	if s.conn != nil && s.conn.IsClosed() {
		return commitStatus{found: "and then the connection had closed, so the session could not ask the server what became of the transaction"}
	}
	wait := commitStatusWait
	if s.statusWait > 0 {
		wait = s.statusWait
	}
	deadline := time.Now().Add(wait)
	askCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()
	var last commitStatus
	for {
		answer, err := s.askStatus(askCtx, id.xid)
		if err != nil {
			return s.questionEnded(askCtx, last, err, wait)
		}
		last = id.judge(answer)
		if !last.pending || time.Until(deadline) < 2*commitStatusPoll {
			return last
		}
		select {
		case <-askCtx.Done():
			return last
		case <-time.After(commitStatusPoll):
		}
		if s.gaveUp() {
			return s.questionEnded(askCtx, last, errGaveUp, wait)
		}
	}
}

// questionEnded returns what the session learned of a commit when a question
// of what became of its transaction failed with err, after the answers of
// last, under askCtx, whose bound is wait: the second interrupt gave up the
// wait for the answer; the bound ended it; or the question failed. An answer
// that the transaction was in progress stands.
func (s *Session) questionEnded(askCtx context.Context, last commitStatus, err error, wait time.Duration) commitStatus {
	switch {
	case s.gaveUp() && last.pending:
		return commitStatus{pending: true, found: "and then the server said that the transaction was still in progress, until " + errGaveUp.Error()}
	case s.gaveUp():
		return commitStatus{found: "and then, as the session asked the server what became of the transaction, " + errGaveUp.Error()}
	case last.pending:
		return last
	case askCtx.Err() != nil:
		return commitStatus{found: fmt.Sprintf("and then the server did not answer the question of what became of the transaction within %s", wait)}
	}
	return commitStatus{found: "and then the question of what became of the transaction failed: " + err.Error()}
}

// askStatus asks the server what became of transaction xid (statusSQL), in
// one round trip, as the transaction has ended (queryRowOutside).
func (s *Session) askStatus(ctx context.Context, xid string) (askedStatus, error) {
	if s.statusHook != nil {
		return s.statusHook(ctx, xid)
	}
	var a askedStatus
	err := s.queryRowOutside(ctx, statusSQL, xid).Scan(&a.status, &a.recovery, &a.server.postmaster, &a.server.reset)
	return a, err
}

// judge returns what answer tells of the commit of the transaction of id.
func (id commitIdentity) judge(answer askedStatus) commitStatus {
	switch {
	case answer.recovery:
		return commitStatus{found: "and then the server that answered the question of what became of the transaction was in recovery, as a standby is"}
	case !id.server.equal(answer.server):
		return commitStatus{found: "and then the server that answered the question of what became of the transaction was not the run of the server " +
			"that ran it, as after a restart or behind a connection pooler that reaches another server"}
	case !answer.status.Valid:
		return commitStatus{found: "and then the server no longer knew what became of the transaction"}
	case answer.status.String == "committed":
		return commitStatus{committed: true}
	case answer.status.String == "aborted":
		return commitStatus{aborted: true}
	case answer.status.String == "in progress":
		return commitStatus{pending: true, found: "and then the server said that the transaction was still in progress"}
	}
	return commitStatus{found: fmt.Sprintf("and then the server said that the transaction was %q", answer.status.String)}
}

// answerError is the error that answered COMMIT, with what the session
// learned when it asked the server what became of the transaction, for the
// error of a commit whose outcome is not known.
type answerError struct {
	err   error
	found string
}

func (e *answerError) Error() string {
	return e.err.Error() + ", " + e.found
}

func (e *answerError) Unwrap() error {
	return e.err
}

// cause returns the error that answered COMMIT, with what the question
// found, if it asked.
func (c commitStatus) cause(err error) error {
	if c.found == "" {
		return err
	}
	return &answerError{err: err, found: c.found}
}

// committedNote is the note of a commit that the server made, although the
// answer of COMMIT was err, an error message that did not come from
// PostgreSQL, which never refuses a commit that it made.
func committedNote(err error) string {
	return "note: the commit was made, although its answer was an error that did not come from the commit of PostgreSQL, " +
		"such as one of a connection pooler between kortopi and the server: " + noticeLine(err.Error()) +
		": the server confirms that the transaction committed"
}

// identityAdvice names the session and the transaction of a commit, for the
// advice of a commit whose outcome is not known: the session in
// pg_stat_activity, by its process ID, pid, and the transaction xid, by the
// question that tells what became of it. pid 0 and an empty xid are not
// known. The names hold only on the run of the server that ran the
// transaction: after a restart or a failover, the server can give the ID to
// another transaction, as a restart after a crash does with the ID of a
// transaction whose records it lost, and the process ID to another process,
// and the question then answers for them. The advice says so.
func identityAdvice(pid int32, xid string) string {
	var advice, names, others string
	if pid != 0 {
		advice = fmt.Sprintf(": the session is pid %d in pg_stat_activity", pid)
		names, others = "the pid", "another session"
	}
	if xid != "" {
		join := ", and "
		names, others = "the pid and the ID", "another session and another transaction"
		if advice == "" {
			join = ": "
			names, others = "the ID", "another transaction"
		}
		advice += fmt.Sprintf("%sSELECT pg_xact_status('%s') on that server tells what became of its transaction: committed, aborted, or in progress", join, xid)
	}
	if advice == "" {
		return ""
	}
	return advice + ", unless the server has restarted or failed over since: " + names + " can then name " + others + ", and only a plan tells"
}

// unknownOutcome returns the error of a commit whose outcome is not known,
// whose cause is cause, with its advice (unknownAdvice).
func (s *Session) unknownOutcome(id commitIdentity, cause error) error {
	return &apply.UnknownOutcomeError{Advice: s.unknownAdvice(id), Cause: cause}
}

// unknownAdvice returns the advice of a commit whose outcome is not known:
// apply.UnknownOutcomeAdvice, with the names of the session and of the
// transaction of id (identityAdvice).
func (s *Session) unknownAdvice(id commitIdentity) string {
	return apply.UnknownOutcomeAdvice + identityAdvice(s.commitPID(id), id.xid)
}

// commitPID returns the process ID of the session that runs the commit of
// id: the one that the session read last before its commit, or else the one
// that it read as its transaction began, in the same transaction.
func (s *Session) commitPID(id commitIdentity) int32 {
	if id.pid != 0 {
		return id.pid
	}
	return s.pid
}
