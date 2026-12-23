package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/ma-chisuke/kortopi/internal/plan"
)

// keptForWrites is the one pinned setting that the writes of an apply keep:
// client_encoding is about the bytes between kortopi and the server, and a
// write takes its rows from temporary tables, in the types of the database
// already (ADR-0037).
const keptForWrites = "client_encoding"

// pinnedForWrites returns the settings that a write of an apply changes
// back to the values of the session, with their pinned values: every pinned
// setting but keptForWrites.
func pinnedForWrites() [][2]string {
	pinned := make([][2]string, 0, len(settings))
	for _, setting := range settings {
		if setting[0] != keptForWrites {
			pinned = append(pinned, setting)
		}
	}
	return pinned
}

// setSQL returns the statement that sets n settings until the end of the
// transaction, as SET LOCAL does: the parameters $1 and $2 are the name and
// the value of the first, and so on. It runs in the search path of the
// session too, so its function is named with its schema.
func setSQL(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = "pg_catalog.set_config($" + strconv.Itoa(2*i+1) + ", $" + strconv.Itoa(2*i+2) + ", true)"
	}
	return "SELECT " + strings.Join(parts, ", ")
}

// setParams returns the parameters of setSQL for values, as text.
func setParams(values [][2]string) ([][]byte, []uint32) {
	params := make([][]byte, 0, 2*len(values))
	oids := make([]uint32, 0, 2*len(values))
	for _, v := range values {
		params = append(params, []byte(v[0]), []byte(v[1]))
		oids = append(oids, pgtype.TextOID, pgtype.TextOID)
	}
	return params, oids
}

// queueSettings adds to b the statement that sets values.
func queueSettings(b *pgconn.Batch, values [][2]string) {
	params, oids := setParams(values)
	b.ExecParams(setSQL(len(values)), params, oids, nil, nil)
}

// readSessionSettings begins the transaction of an apply with the read of
// the values that the settings of its writes have in the session
// (beginReading), keeps them, and returns the statements that commit the
// transaction with them (commitSQL). The read runs on the server connection
// of the transaction, before kortopi sets anything in it, so the writes and
// the commit run with the settings that the session has there, also behind a
// connection pooler in transaction mode (ADR-0074). SHOW names a setting
// alone, so the search path of the session finds nothing in it.
func (s *Session) readSessionSettings(ctx context.Context) (string, error) {
	pinned := pinnedForWrites()
	names := make([]string, len(pinned))
	for i, p := range pinned {
		names[i] = p[0]
	}
	values, err := s.beginReading(ctx, names)
	if err != nil {
		return "", err
	}
	s.sessionSettings = make([][2]string, len(names))
	for i, name := range names {
		s.sessionSettings[i] = [2]string{name, values[i]}
	}
	commit, err := commitSQL(s.sessionSettings)
	if err != nil {
		return "", fmt.Errorf("read the settings of the session: %w", err)
	}
	return commit, nil
}

// commitSQL returns the statements that commit an apply: they set the
// settings of the session again, so that the deferred constraints and
// triggers that the commit fires see what a commit of the application sees,
// and commit. Both go in one message of the simple protocol, as pgx sends a
// commit, so that a commit that gets no answer stays one request whose
// outcome is not known. The literals read the same in any session, and the
// settings are pinned when the commit comes anyway. A value is the text that
// SHOW gave, which set_config takes back as it is.
func commitSQL(values [][2]string) (string, error) {
	sets := make([]string, len(values))
	for i, v := range values {
		name, err := literal(plan.Value{Text: v[0]})
		if err != nil {
			return "", fmt.Errorf("the name of setting %q is not valid UTF-8", v[0])
		}
		value, err := literal(plan.Value{Text: v[1]})
		if err != nil {
			return "", fmt.Errorf("the value of setting %s is not valid UTF-8", v[0])
		}
		sets[i] = "pg_catalog.set_config(" + name + ", " + value + ", true)"
	}
	return "SELECT " + strings.Join(sets, ", ") + "; COMMIT", nil
}

// batchStatement is a statement of the batch of a write, with what an error
// of it says that the statement did, as in "pick the rows to insert into
// table app.t".
//
// A statement of prepare that reads the catalogs has params, its
// parameters as text, and read, which gets its result where the statement
// ran, also when a later statement failed. explain can give the error of
// the apply when the statement fails with err, in place of the error of the
// statement, or return nil. command is the command tag of a statement that
// is a DDL command, the creation of a temporary table, which fires the
// event triggers on DDL commands (ddlError), and after, of a statement that
// reads what the event triggers of such a command before it can have
// changed, the command tag of that command, whose event triggers its error
// names (nameCommandTriggers).
//
// probe, of the statement that writes, is a statement that runs right
// before it, with the same settings, and changes nothing: it checks what
// the write relies on in the newest catalogs, as keyCheck does (ADR-0086).
type batchStatement struct {
	what    string
	sql     string
	params  [][]byte
	read    func(*pgconn.Result)
	explain func(err *pgconn.PgError) error
	command string
	after   string
	probe   *batchStatement
}

// execWrite runs write, a statement of an apply that writes rows of a
// table, with the settings that the session had before kortopi pinned them,
// and returns the command tags of the first statement of prepare without a
// read, the pick, and of write (ADR-0037). The statements of prepare run
// first, in the pinned settings: those with a read read the catalogs, and
// the others pick the rows that write writes, with the conditions of the
// plan, so that every value is compared as the plan compared it. The settings are pinned again after write, for what the apply
// reads next. All of it goes to the server in one round trip, and every
// setting is local to the transaction.
//
// The probe of write, when it has one, runs right before it, with the
// settings of write, so that it plans what write runs.
//
// The statements of after run last, in the pinned settings, each with its
// read, which gets its result when the whole batch ran: the check of the
// counts reads them right after the constraints that wait for the commit
// (ADR-0084).
//
// On an error, failed says what the statement that failed did, and
// isWrite is true when it is write itself. An error that is no error
// message of PostgreSQL tells not which statement it ended: an error message
// of a connection pooler that ended the batch, or a connection that was lost
// before the answer came. The server may hold the results of the statements
// before the one that ran until the batch ends, so they may not have come.
// Its failed is what write did, for the whole batch, and isWrite is false
// (ADR-0070, ADR-0071).
func (s *Session) execWrite(ctx context.Context, prepare []batchStatement, write batchStatement, after ...batchStatement) (pick, wrote pgconn.CommandTag, failed string, isWrite bool, _ error) {
	b := &pgconn.Batch{}
	whats := make([]string, 0, len(prepare)+3+len(after))
	picked := len(prepare)
	for i, p := range prepare {
		b.ExecParams(p.sql, p.params, nil, nil, nil)
		whats = append(whats, p.what)
		if p.read == nil && picked == len(prepare) {
			picked = i
		}
	}
	queueSettings(b, s.sessionSettings)
	whats = append(whats, "set the settings of the session to "+write.what)
	if write.probe != nil {
		b.ExecParams(write.probe.sql, write.probe.params, nil, nil, nil)
		whats = append(whats, write.probe.what)
	}
	written := len(whats)
	b.ExecParams(write.sql, nil, nil, nil, nil)
	queueSettings(b, pinnedForWrites())
	whats = append(whats, write.what, "pin the settings of the session again after the statement to "+write.what)
	for _, a := range after {
		b.ExecParams(a.sql, a.params, nil, nil, nil)
		whats = append(whats, a.what)
	}
	results, err := s.tx.Conn().PgConn().ExecBatch(ctx, b).ReadAll()
	for i, r := range results {
		if i < len(prepare) && prepare[i].read != nil && r.Err == nil {
			prepare[i].read(r)
		}
	}
	if err == nil {
		for i, a := range after {
			if a.read != nil {
				a.read(results[len(whats)-len(after)+i])
			}
		}
		var pick pgconn.CommandTag
		if picked < len(prepare) {
			pick = results[picked].CommandTag
		}
		return pick, results[written].CommandTag, "", false, nil
	}
	if pgErr := (*pgconn.PgError)(nil); !errors.As(err, &pgErr) || !fromPostgreSQL(pgErr) {
		return pgconn.CommandTag{}, pgconn.CommandTag{}, write.what, false, err
	}
	i := min(failedStatement(results), len(whats)-1)
	return pgconn.CommandTag{}, pgconn.CommandTag{}, whats[i], i == written, err
}

// failedStatement returns the index of the statement of a batch that failed,
// from the results that the batch returned before its error: the first
// result with an error, or else the statement after the last result. A
// statement that returns rows has a result of its own when it fails, one
// that returns none does not.
func failedStatement(results []*pgconn.Result) int {
	for i, r := range results {
		if r.Err != nil {
			return i
		}
	}
	return len(results)
}
