package postgres

import (
	"context"
	"fmt"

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
// $1::pg_catalog.oid, unless an operator gives it. The server reads a
// parameter in text under the settings of the session, which kortopi does
// not pin outside a transaction: DateStyle reads a date, and a nil element
// of an array, which the driver writes as NULL without quotes, is the text
// NULL where array_nulls is off. No statement of today sends either.
//
// The rows come in the binary format, as the session reads them in a
// transaction, so a value does not depend on those settings, such as
// DateStyle for a timestamp. The driver reads in binary only the types that
// it knows: it knows no type of some columns of PostgreSQL, such as
// regclass, pg_lsn, and oidvector, whose bytes it hands on as they came, and
// aclitem has no binary output at all. A query casts such a column to text,
// and queryOutside refuses a column of a type that the driver does not
// know, with an error that says so.
func (s *Session) queryOutside(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	var params pgx.ExtendedQueryBuilder
	if err := params.Build(s.conn.TypeMap(), nil, args); err != nil {
		return nil, err
	}
	reader := s.conn.PgConn().ExecParams(ctx, sql, params.ParamValues, nil, params.ParamFormats, []int16{pgx.BinaryFormatCode})
	for _, f := range reader.FieldDescriptions() {
		if _, ok := s.conn.TypeMap().TypeForOID(f.DataTypeOID); !ok {
			// The answer is read to its end, so the connection can take the
			// next statement.
			_, _ = reader.Close()
			return nil, fmt.Errorf("column %s of the query is of a type that the driver of kortopi does not read, with OID %d: cast it to text in the query", f.Name, f.DataTypeOID)
		}
	}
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
