package postgres

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

// This file holds how kortopi tells an error message that PostgreSQL sent
// from one that something between kortopi and the server sent, such as a
// connection pooler, whose own limits end a query or the wait for a server
// connection of its pool (ADR-0070).

// fromPostgreSQL reports whether err, an error message that reached kortopi,
// came from PostgreSQL. PostgreSQL names in each error message where in its
// source it raised it: the file, the line, and the routine, whatever the
// error, its severity, its SQLSTATE, and the settings of the server and of
// the session, as the experiments of ADR-0070 found on PostgreSQL 15 and 18.
// The rule assumes that something between kortopi and the server that makes
// up an error message of its own does not, as the stand-in for a connection
// pooler in the tests does not, and takes a message that names none of the
// three for one that did not come from PostgreSQL. A message of PostgreSQL
// that such a thing relays whole keeps them; one that relayed such messages
// without them would make each look like its own, which was not observed.
func fromPostgreSQL(err *pgconn.PgError) bool {
	return err.File != "" || err.Line != 0 || err.Routine != ""
}

// betweenAdvice says what an error message that did not come from PostgreSQL
// tells: where it came from, and that it is an error of that thing, with two
// of its limits for examples. A connection pooler also refuses options of
// the start of a session, checks a password itself, does not know a database
// or a user, pauses or shuts down, and says that the server ended a server
// connection.
const betweenAdvice = "the error did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler: " +
	"read it as an error of that thing, such as one of its limits on the time of a query or on the wait for a server connection of a pool"

// betweenCause says the same, in the cause of a commit whose outcome is not
// known, after the error message.
const betweenCause = "which did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler"

// betweenError is an error whose error message did not come from PostgreSQL,
// with betweenAdvice after it.
type betweenError struct {
	err error
}

func (e *betweenError) Error() string {
	return e.err.Error() + ": " + betweenAdvice
}

func (e *betweenError) Unwrap() error {
	return e.err
}

// fromBetween returns err with betweenAdvice after it when the error message
// that it holds did not come from PostgreSQL, unless err says so already:
// the error of a write says it in place of its own advice
// (writeError.Error), and the error of a connection on the line of its
// attempt (connectError). Any other err is returned as it is.
func fromBetween(err error) error {
	var pgErr *pgconn.PgError
	if err == nil || !errors.As(err, &pgErr) || fromPostgreSQL(pgErr) {
		return err
	}
	var said *betweenError
	var we *writeError
	var failure *connectFailure
	var lost *lostError
	if errors.As(err, &said) || errors.As(err, &we) && we.err == pgErr || errors.As(err, &failure) || errors.As(err, &lost) {
		return err
	}
	return &betweenError{err: err}
}

// causeFromBetween returns err, the error that answered a commit, for the
// cause of a commit whose outcome is not known: with betweenCause after it
// when it is an error message that did not come from PostgreSQL.
func causeFromBetween(err error) error {
	var pgErr *pgconn.PgError
	if err == nil || !errors.As(err, &pgErr) || fromPostgreSQL(pgErr) {
		return err
	}
	return &causeError{err: err}
}

// causeError is the error that answered a commit, an error message that did
// not come from PostgreSQL, with betweenCause after it.
type causeError struct {
	err error
}

func (e *causeError) Error() string {
	return e.err.Error() + ", " + betweenCause
}

func (e *causeError) Unwrap() error {
	return e.err
}
