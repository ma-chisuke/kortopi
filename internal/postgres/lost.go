package postgres

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/dialect"
)

// This file holds how a session says that its connection to the server was
// lost before the answer of a statement came, with the error message that
// came last before, which the driver does not return (ADR-0071).
//
// The driver closes its connection when a read fails, and returns the error
// of the read, such as "unexpected EOF", or "conn closed". An error message
// of severity ERROR that came right before is lost then: the driver reads on
// after it, for the ReadyForQuery that ends every answer, and the error of
// that read takes its place. Something between kortopi and the server, such
// as a connection pooler, can send such a message and close the connection,
// and so can PostgreSQL itself, when the connection breaks after its message.

// maxErrorBody is the most bytes of an error message, or of a notice, that a
// messageWatch keeps. An error message of PostgreSQL holds a few hundred; one
// that is longer is not kept, and the connection is then lost without a
// message.
const maxErrorBody = 64 << 10

// messageWatch reads the messages of the server on a connection, for the
// driver, which builds its frontend on it (guard.frontend), and keeps the
// last one when it is an error message, until a byte of another message
// comes. PostgreSQL ends each answer with a ReadyForQuery, so an error
// message that is the last message when the connection is lost is part of
// the answer that was in progress, and none that came before it is: each of
// those answers had ended, and the driver returned its error message.
//
// It also keeps whether PostgreSQL said that it ends the session
// (sessionEnded), whatever came after: a session whose connection closed
// without such a word may go on on the server (Session.closeOwn, ADR-0075).
//
// The driver reads the connection in the goroutine of the statement, and
// during COPY FROM in a goroutine of its own, so Read recovers its panics
// (ADR-0068), and the watch is locked.
type messageWatch struct {
	r     io.Reader
	crash dialect.Crash

	mu sync.Mutex
	// header holds the header of the message that comes, its kind and its
	// length, and got counts its bytes that came.
	header [5]byte
	got    int
	// left counts the bytes of the body of that message that have not come
	// yet. body holds those that came, for an error message or a notice, and
	// long is true once it has more than maxErrorBody.
	left int
	body []byte
	long bool
	// last is the error message that came last, while no byte of another
	// message has come after it, and nil otherwise.
	last *pgconn.PgError
	// ended is true once a step took that the driver had closed the
	// connection (takeClose).
	ended bool
	// serverEnded is true once PostgreSQL said on the connection that it
	// ends the session (sessionEnded).
	serverEnded bool
}

// Read reads the bytes of the connection for the driver, as they came, and
// watches them.
func (w *messageWatch) Read(p []byte) (int, error) {
	defer dialect.Recover(w.crash)
	n, err := w.r.Read(p)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.watch(p[:n])
	return n, err
}

// watch takes the bytes p of the messages of the server, as the driver read
// them.
func (w *messageWatch) watch(p []byte) {
	for len(p) > 0 {
		if w.got < len(w.header) {
			if w.got == 0 {
				// Another message begins.
				w.last = nil
			}
			n := copy(w.header[w.got:], p)
			w.got += n
			p = p[n:]
			if w.got < len(w.header) {
				return
			}
			// The length counts itself. The driver refuses a message whose
			// length is shorter, and closes the connection.
			w.left = max(int(binary.BigEndian.Uint32(w.header[1:]))-4, 0)
			w.body, w.long = w.body[:0], false
		} else {
			n := min(w.left, len(p))
			if kept(w.header[0]) && !w.long {
				w.long = len(w.body)+n > maxErrorBody
				if !w.long {
					w.body = append(w.body, p[:n]...)
				}
			}
			w.left -= n
			p = p[n:]
		}
		if w.left == 0 {
			w.end()
		}
	}
}

// kept reports whether the watch reads the body of a message of kind: an
// error message, 'E', or a notice, 'N', which have the same fields.
func kept(kind byte) bool {
	return kind == 'E' || kind == 'N'
}

// end takes the end of a message.
func (w *messageWatch) end() {
	w.got = 0
	kind := w.header[0]
	if !kept(kind) || w.long {
		return
	}
	var msg pgproto3.ErrorResponse
	if msg.Decode(w.body) != nil {
		return
	}
	m := pgconn.ErrorResponseToPgError(&msg)
	w.serverEnded = w.serverEnded || sessionEnded(kind, m)
	if kind == 'E' {
		w.last = m
	}
}

// sessionEnded reports whether m, an error message for kind 'E' or a notice
// for 'N', is the word of PostgreSQL that it ends the session: an error
// message of severity FATAL or PANIC, after which the server process exits,
// or the warning that a server process sends to its client alone as it
// exits at once, in a crash of another server process or in an immediate
// shutdown, with no error message after it (quickdie in the source of
// PostgreSQL). A message that did not come from PostgreSQL, as one of a
// connection pooler, says nothing of the session on the server (ADR-0070,
// ADR-0075).
func sessionEnded(kind byte, m *pgconn.PgError) bool {
	switch {
	case !fromPostgreSQL(m):
		return false
	case kind == 'E':
		return fatal(m)
	}
	return m.Routine == "quickdie"
}

// frontend returns the builder of the frontend of the driver for the
// connection, which reads the messages of the server through a messageWatch
// (pgconn.Config.BuildFrontend). The driver builds one for each attempt of
// the connection, one after another, so the last one is the watch of the
// connection that it made.
func (g *guard) frontend() pgconn.BuildFrontendFunc {
	return func(r io.Reader, w io.Writer) *pgproto3.Frontend {
		watch := &messageWatch{r: r, crash: g.crash}
		g.mu.Lock()
		g.messages = watch
		g.mu.Unlock()
		return pgproto3.NewFrontend(watch, w)
	}
}

// takeClose takes that the driver has closed the connection
// (messageWatch.takeClose).
func (g *guard) takeClose() (bool, *pgconn.PgError) {
	g.mu.Lock()
	watch := g.messages
	g.mu.Unlock()
	return watch.takeClose()
}

// takeClose takes that the driver has closed the connection. The first time,
// it returns true, with the error message that came last on the connection
// when no byte of another message came after it, or nil; after that, it
// returns false and nil. The driver closes a connection during one step,
// whose error says so: every later step finds it closed, and sends nothing.
// Without a watch, each time is the first.
func (w *messageWatch) takeClose() (bool, *pgconn.PgError) {
	if w == nil {
		return true, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ended {
		return false, nil
	}
	w.ended = true
	last := w.last
	w.last = nil
	return true, last
}

// serverEnded reports whether PostgreSQL said on the connection that it ends
// the session (messageWatch.serverEnded).
func (g *guard) serverEnded() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	watch := g.messages
	g.mu.Unlock()
	if watch == nil {
		return false
	}
	watch.mu.Lock()
	defer watch.mu.Unlock()
	return watch.serverEnded
}

// lostError is the error of a statement whose connection to the server was
// lost before its answer came. err is the error of the step, whose text ends
// with the error that the driver returned, and message is the error message
// that came last before the connection was lost, or nil.
type lostError struct {
	err     error
	message *pgconn.PgError
}

// lostWithout says that the connection was lost without an error message.
const lostWithout = "the connection to the server was lost before the answer came, and no error message said why"

// lostAfter says that the connection was lost after an error message.
const lostAfter = "the connection to the server was lost after this error message, before the end of the answer"

// lostWhere says where to look for the cause of a lost connection, which
// kortopi does not know.
const lostWhere = "look for the cause in the server, in the network, and in anything between kortopi and the server, such as a connection pooler"

// Error returns the error of the step in the order of a message of kortopi
// (docs/guides/messages.md): what happened, then that the connection was
// lost, then where to look. What happened is the error of the step, which
// ends with the error that the driver returned; the error message, when one
// came, takes the place of that error, unless the driver returned the
// message itself, which the error of the step holds already. Where to look
// is betweenAdvice after an error message that did not come from PostgreSQL
// (ADR-0070), and lostWhere otherwise. The line gives an advice once: the
// error of a write that it wraps leaves betweenAdvice to it (Session.lost,
// ADR-0072).
func (e *lostError) Error() string {
	text := e.err.Error()
	if e.message == nil {
		return text + ": " + lostWithout + ": " + lostWhere
	}
	where := lostWhere
	if !fromPostgreSQL(e.message) {
		where = betweenAdvice
	}
	driver := driverError(e.err)
	switch before, ok := strings.CutSuffix(text, driver.Error()); {
	case errors.Is(driver, e.message):
	case ok:
		text = before + e.message.Error()
	default:
		text += ": " + e.message.Error()
	}
	return text + ": " + lostAfter + ": " + where
}

// Unwrap returns the error of the step. An error message that the watch kept
// is not part of it: kortopi did not get it as the answer of a statement. One
// that the driver returned is, but the connection closed before the end of
// its answer. No rule of an answer applies to either (Session.explain).
func (e *lostError) Unwrap() error {
	return e.err
}

// driverError returns the error that the driver returned in err: the first
// one of its chain that neither fmt nor kortopi made. In an error that joins
// others, it follows the last one, whose text ends the text of the join.
func driverError(err error) error {
	for {
		if join, ok := err.(interface{ Unwrap() []error }); ok {
			errs := join.Unwrap()
			if len(errs) == 0 {
				return err
			}
			err = errs[len(errs)-1]
			continue
		}
		next := errors.Unwrap(err)
		if next == nil || !kortopiWraps(err) {
			return err
		}
		err = next
	}
}

// kortopiWraps reports whether err is an error that fmt or kortopi made.
func kortopiWraps(err error) bool {
	t := reflect.TypeOf(err)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	pkg := t.PkgPath()
	return pkg == "fmt" || strings.HasPrefix(pkg, "github.com/ma-chisuke/kortopi/")
}

// lost returns err, the error of a step of the session under ctx, as a
// *lostError when the connection to the server was lost before the answer of
// its statement came: the driver has closed the connection, and err is the
// first error that the session takes after it closed (messageWatch.takeClose).
// err is no error message of severity FATAL or PANIC, after which the driver
// closes the connection itself, and which says why the session ended; nor
// the error of a bound of kortopi or of an interrupt; nor the error of a
// statement that the driver did not send (notSent); nor an error of
// kortopi's own side, after which the driver closed the connection itself
// (localError). Any other err is returned as it is.
//
// An error message of another severity that the driver returned, which it
// does for a statement of the extended protocol once the connection has
// closed before the end of the answer, is the message that came last before
// the loss when the watch kept the same message: no byte of another message,
// as the end of its answer, came after it. A step must not take it for an
// answer that the session can go on from (readInSavepoint, sequenceError).
// One whose answer ended is the whole answer of its statement, with its own
// advice, also when a later statement of the step, whose error the step
// drops, as a read for its advice, found the connection closed: err stays as
// it is, and says nothing of that loss, which no statement of the step
// depended on.
//
// A step that calls lost gives it its own error, and not one that joins it
// to the error of a later statement, such as the rollback to a savepoint
// after it: that statement finds the connection closed, and is no second
// finding (Session.savepoint).
func (s *Session) lost(ctx context.Context, err error) error {
	if err == nil || s.conn == nil || !s.conn.IsClosed() {
		return err
	}
	first, message := true, (*pgconn.PgError)(nil)
	if s.guard != nil {
		first, message = s.guard.takeClose()
	}
	var pgErr *pgconn.PgError
	var said *lostError
	switch {
	case errors.As(err, new(*localError)):
		// The driver closed the connection itself, with a cancel request,
		// while the server sent the rows of the statement: the server ends
		// the session as it finds the connection closed, at the latest as it
		// sends the next rows, and Close says nothing of a session that may go
		// on (ADR-0075).
		s.localClose = s.localClose || first
		return err
	case !first, ctx.Err() != nil, notSent(err),
		errors.As(err, &said), errors.Is(err, apply.ErrUnknownOutcome), errors.Is(err, errGaveUp),
		errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), errors.Is(err, os.ErrDeadlineExceeded):
		return err
	case errors.As(driverError(err), &pgErr):
		if fatal(pgErr) || message == nil || *message != *pgErr {
			return err
		}
		// The message of the driver, which the error of the step holds
		// (lostError.Error).
		message = pgErr
	case errors.As(err, &pgErr) && fatal(pgErr):
		return err
	}
	// The line gives an advice once, at its end: the error of a write that
	// gives betweenAdvice after its message leaves it to the line of the
	// loss, which gives it after an error message that did not come from
	// PostgreSQL (ADR-0072).
	var we *writeError
	if message != nil && !fromPostgreSQL(message) && errors.As(err, &we) {
		we.adviceAfterLoss = true
	}
	return &lostError{err: err, message: message}
}

// notSent reports whether err, the error of a step, is the error with which
// the driver refuses a statement on a connection that it had closed before:
// it cannot take the connection, before it sends anything, and that error
// alone wraps pgconn.ErrConnClosed with nothing between and says that it is
// safe to retry. Other errors that the driver calls safe to retry can come
// after a statement was sent, as the error of the last write of COPY FROM,
// and the driver wraps pgconn.ErrConnClosed, as not safe to retry, for a
// connection that closed during a statement. The test follows the chain of
// err alone, not the errors that err joins, which are of other statements.
func notSent(err error) bool {
	for ; err != nil; err = errors.Unwrap(err) {
		retry, ok := err.(interface{ SafeToRetry() bool })
		if ok && retry.SafeToRetry() && errors.Unwrap(err) == pgconn.ErrConnClosed { //nolint:errorlint // the error that this link wraps, not one deeper in its chain
			return true
		}
	}
	return false
}

// localError is an error of kortopi's own side of a statement, as of the
// writer into which COPY TO writes the rows. The driver closes the connection
// after such an error, as it cannot read on in the middle of the answer, but
// the connection was not lost: the error says what happened by itself
// (Session.lost).
type localError struct {
	err error
}

func (e *localError) Error() string {
	return e.err.Error()
}

func (e *localError) Unwrap() error {
	return e.err
}

// localWriter is a writer whose errors are localErrors, for the rows that a
// statement writes on kortopi's side.
type localWriter struct {
	w io.Writer
}

func (l *localWriter) Write(p []byte) (int, error) {
	n, err := l.w.Write(p)
	if err != nil {
		err = &localError{err: err}
	}
	return n, err
}
