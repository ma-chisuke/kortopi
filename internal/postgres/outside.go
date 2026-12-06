package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// This file holds how a session runs a statement while no transaction is
// open on its connection: the message that begins the transaction of an
// apply, and, after a rollback or a commit, the reads after a failed write
// and the question of what became of a commit (ADR-0072).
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
// Execute, and Sync together; or it begins a transaction, in a simple query,
// which is one round trip too, as the driver sends BEGIN (beginReading).
// TestStatementsOutsideATransaction checks that no other code of the package
// sends a statement on the connection of a session but in a transaction,
// and the guard of the tests (tripGuard) fails a test whose session sends a
// statement in two round trips while no transaction is open on the server.

// beginReading begins a transaction with one message, a simple query of
// BEGIN and of SHOW for each setting of names, and returns the value of each
// setting as SHOW gives it, the text that set_config takes back as it is.
// The values are those that the session has as its transaction begins, on
// the server connection that runs the transaction, before anything is set in
// it (ADR-0074).
//
// The message is one round trip, which begins the transaction: behind a
// connection pooler in transaction mode, the server connection that answers
// it stays with the session until the transaction ends. BEGIN alone gives
// the transaction the isolation level of the session, and the session sets
// the one that it needs next (beginTx): SHOW takes no snapshot, so the mode
// of the transaction can still be set, and the first query of the
// transaction still takes the snapshot.
//
// The driver ends the session when a begin fails without an error message,
// or with one that ends the session (pgx.Conn.BeginTx), and beginReading
// does so too. An answer that does not end with a transaction in progress
// is an error (inTransaction).
func (s *Session) beginReading(ctx context.Context, names []string) ([]string, error) {
	var sql strings.Builder
	sql.WriteString("BEGIN")
	for _, name := range names {
		sql.WriteString("; SHOW " + name)
	}
	results, err := s.conn.PgConn().Exec(ctx, sql.String()).ReadAll()
	if err != nil {
		if pgErr := (*pgconn.PgError)(nil); !errors.As(err, &pgErr) || fatal(pgErr) {
			// A done context closes the connection at once, as the driver
			// closes it after a begin that failed so.
			done, cancel := context.WithCancel(context.WithoutCancel(ctx))
			cancel()
			_ = s.conn.Close(done)
		}
		return nil, err
	}
	if err := s.inTransaction("BEGIN"); err != nil {
		return nil, err
	}
	if len(results) != len(names)+1 {
		return nil, fmt.Errorf("read the settings of the session: the server answered %d of the %d statements, BEGIN and a SHOW for each setting",
			len(results), len(names)+1)
	}
	values := make([]string, len(names))
	for i, r := range results[1:] {
		switch {
		case len(r.Rows) != 1:
			return nil, fmt.Errorf("read the settings of the session: the answer to SHOW %s has %d rows instead of one", names[i], len(r.Rows))
		case len(r.Rows[0]) != 1:
			return nil, fmt.Errorf("read the settings of the session: the row of the answer to SHOW %s has %d values instead of one", names[i], len(r.Rows[0]))
		}
		values[i] = string(r.Rows[0][0])
	}
	return values, nil
}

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
