package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// This file holds how a session runs a statement while no transaction is
// open on its connection: before its first transaction, after a rollback or
// a commit, as the reads after a failed write and the question of what
// became of a commit (ADR-0072).
//
// Something between kortopi and the server can hand the server connection to
// another client whenever the server is idle outside a transaction, as a
// connection pooler in transaction mode does, and can send statements of its
// own on it before the next message of kortopi reaches the server, as a
// pooler does to set the application_name of its next client. The server
// keeps nothing of the session between two round trips there that kortopi
// can rely on: a simple query, or a Parse of another client, drops the
// unnamed statement that the first round trip prepared, and the second round
// trip then fails, or runs the statement of another client. Inside a
// transaction, the server connection stays with kortopi until the
// transaction ends, so the session describes each query there in a round
// trip of its own (QueryExecModeDescribeExec), as ConnectConfig sets.
//
// Every statement outside a transaction goes through queryOutside or
// queryRowOutside, which send it in one round trip: Parse, Bind, Describe,
// Execute, and Sync together. TestStatementsOutsideATransaction checks that
// no other code of the package sends a statement on the connection of a
// session but in a transaction, and the guard of the tests (tripGuard)
// fails a test whose session sends a statement in two round trips while no
// transaction is open on the server.

// queryOutside runs the query sql with args on the connection of the session
// while no transaction is open on it, in one round trip (ADR-0072), and
// returns its rows, which the caller closes.
//
// The driver encodes each argument in text, as its mode QueryExecModeExec
// does, and the server takes the type of each parameter from the query, so a
// query names the type of each parameter with a cast, such as
// $1::pg_catalog.oid, unless an operator gives it. The rows come in the
// binary format, as the session reads them in a transaction, so a value does
// not depend on settings of the session that kortopi does not pin outside a
// transaction, such as DateStyle for a timestamp: every column must be of a
// type that the driver reads in binary, as every type of PostgreSQL itself
// is.
func (s *Session) queryOutside(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	var params pgx.ExtendedQueryBuilder
	if err := params.Build(s.conn.TypeMap(), nil, args); err != nil {
		return nil, err
	}
	reader := s.conn.PgConn().ExecParams(ctx, sql, params.ParamValues, nil, params.ParamFormats, []int16{pgx.BinaryFormatCode})
	return pgx.RowsFromResultReader(s.conn.TypeMap(), reader), nil
}

// queryRowOutside runs the query sql with args as queryOutside does, and
// returns its first row, which Scan reads as pgx.Row does: with
// pgx.ErrNoRows when the query returned none.
func (s *Session) queryRowOutside(ctx context.Context, sql string, args ...any) pgx.Row {
	rows, err := s.queryOutside(ctx, sql, args...)
	return outsideRow{rows: rows, err: err}
}

// outsideRow is the first row of a query of queryRowOutside, or the error
// that kept the query from being sent.
type outsideRow struct {
	rows pgx.Rows
	err  error
}

// Scan reads the first row into dest, and closes the rows.
func (r outsideRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	defer r.rows.Close()
	if !r.rows.Next() {
		if err := r.rows.Err(); err != nil {
			return err
		}
		return pgx.ErrNoRows
	}
	if err := r.rows.Scan(dest...); err != nil {
		return err
	}
	r.rows.Close()
	return r.rows.Err()
}
