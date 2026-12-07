package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/ma-chisuke/kortopi/internal/dialect"
)

// The tests of this file close a session whose connection closed without an
// interrupt, and check whether Close says that the session may go on on the
// server (ADR-0075).

// goneOnBegan is the start of the transaction of the sessions of these tests.
var goneOnBegan = time.Date(2026, 12, 5, 23, 5, 10, 604455000, time.FixedZone("JST", 9*60*60))

// goneOnEnding is what the line says after the statement that ends the
// session, as after an interrupt.
const goneOnEnding = ": the condition on xact_start, when the transaction of the session began, keeps the statement from ending a later transaction of the process, " +
	"and a statement that returns no row ended nothing"

// goneOnApply is the line of the session of an apply that may go on, as
// process 386, whose transaction began at goneOnBegan.
const goneOnApply = "the connection closed before PostgreSQL said that the session of the apply ended: " +
	"its statement may still run on the server, and hold its locks, until it ends and the server notices that the connection has closed, " +
	"although its transaction can no longer commit: " +
	`find the session in pg_stat_activity, where application_name is "kortopi" and pid is 386, and end it with ` +
	"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid = 386 AND xact_start = '2026-12-05 14:05:10.604455+00'" + goneOnEnding

// named gives s the name, the process ID, and the start of the transaction
// that kortopi reads as the transaction of a session begins, and returns s.
func named(s *Session) *Session {
	s.application, s.pid, s.xactStart = "kortopi", 386, goneOnBegan
	return s
}

// goneOnLine returns the message of the *dialect.NotEndedError that err
// holds, or "" for none.
func goneOnLine(err error) string {
	var notEnded *dialect.NotEndedError
	if !errors.As(err, &notEnded) {
		return ""
	}
	return notEnded.Message
}

// noticeThenEnd returns the answer that ends the connection at the simple
// query SELECT 1 with the notice w before, and no error message after it, as
// quickdie of PostgreSQL does. Before, it answers as endAt does.
func noticeThenEnd(w *pgproto3.ErrorResponse) fakeAnswer {
	before := endAt(func(pgproto3.FrontendMessage) bool { return false }, nil)
	return func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
		if isQuery("SELECT 1")(m) {
			notice := pgproto3.NoticeResponse(*w)
			be.Send(&notice)
			_ = be.Flush()
			return false
		}
		return before(be, m)
	}
}

// neverAnswers returns the answer that takes the simple query sql and never
// answers it, and answers as endAt does otherwise.
func neverAnswers(sql string) fakeAnswer {
	before := endAt(func(pgproto3.FrontendMessage) bool { return false }, nil)
	return func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
		if isQuery(sql)(m) {
			return true
		}
		return before(be, m)
	}
}

// A session whose connection closed with its transaction open, with no word
// of PostgreSQL that the session ended, may go on on the server: Close says
// so after the other errors of the close, with the statement that ends it,
// whatever closed the connection: an error message of FATAL or ERROR that did
// not come from PostgreSQL, a close without a message, also after a warning
// of PostgreSQL that does not end the session, a write that failed, a
// deadline of kortopi that the server did not answer, or a rollback that got
// no answer.
func TestSessionThatMayGoOn(t *testing.T) {
	for _, tt := range []struct {
		name   string
		answer fakeAnswer
		// failWrites makes every write of the connection fail once the
		// transaction has begun.
		failWrites bool
		// step runs what loses the connection, from a context that it may
		// bound.
		step func(ctx context.Context, s *Session) error
	}{
		{name: "a FATAL of something between", answer: endAt(isQuery("SELECT 1"), poolerFatal)},
		{name: "an ERROR of something between, and the close", answer: endAt(isQuery("SELECT 1"), poolerTimeout)},
		{name: "a close without a message", answer: endAt(isQuery("SELECT 1"), nil)},
		{
			// A warning of a trigger says nothing of the end of the session.
			name: "a close without a message, after a warning of PostgreSQL",
			answer: noticeThenEnd(&pgproto3.ErrorResponse{
				Severity: "WARNING", SeverityUnlocalized: "WARNING", Code: "01000", Message: "the row is old",
				File: "pl_exec.c", Line: 3921, Routine: "exec_stmt_raise",
			}),
		},
		{name: "a write that failed", answer: endAt(func(pgproto3.FrontendMessage) bool { return false }, nil), failWrites: true},
		{
			name: "a deadline of kortopi that the server did not answer", answer: neverAnswers("SELECT 1"),
			step: func(ctx context.Context, s *Session) error {
				bounded, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
				defer cancel()
				_, err := s.tx.Exec(bounded, "SELECT 1")
				return err
			},
		},
		{
			// The rollback of Close is the statement that gets no answer.
			name: "a rollback that got no answer", answer: endAt(isQuery("rollback"), nil),
			step: func(context.Context, *Session) error { return errors.New("the step failed") },
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conn := &failingConn{err: errBrokenWrite}
			s := named(fakeSession(t, startFake(t, tt.answer), conn.dial))
			conn.failing.Store(tt.failWrites)
			step := tt.step
			if step == nil {
				step = func(ctx context.Context, s *Session) error {
					_, err := s.tx.Exec(ctx, "SELECT 1")
					return err
				}
			}
			if err := step(t.Context(), s); err == nil {
				t.Fatal("the step succeeded, want the error of a lost connection")
			}
			err := s.closeOwn(t.Context())
			if got := goneOnLine(err); got != goneOnApply {
				t.Errorf("Close =\n%v\nwant the line\n%s", err, goneOnApply)
			}
			// The line comes last, after the error of the rollback.
			if !strings.HasSuffix(err.Error(), goneOnApply) || strings.Count(err.Error(), "SELECT pg_terminate_backend") != 1 {
				t.Errorf("Close =\n%v\nwant the line once, last", err)
			}
		})
	}
}

// A session whose connection closed says nothing of a session that may go
// on when PostgreSQL said that the session ended, with an error message of
// FATAL or PANIC, or with the warning of a crash or of an immediate shutdown;
// when the driver closed the connection after an error of kortopi's own side
// while the server sent rows; when no transaction was open, as after the
// rollback of a failed write; and when the server answered the rollback.
func TestSessionThatEnded(t *testing.T) {
	crash := &pgproto3.ErrorResponse{
		Severity: "WARNING", SeverityUnlocalized: "WARNING", Code: "57P02", Message: "terminating connection because of crash of another server process",
		File: "postgres.c", Line: 2895, Routine: "quickdie",
	}
	stop := &pgproto3.ErrorResponse{
		Severity: "WARNING", SeverityUnlocalized: "WARNING", Code: "57P01", Message: "terminating connection due to immediate shutdown command",
		File: "postgres.c", Line: 2907, Routine: "quickdie",
	}
	panicked := &pgproto3.ErrorResponse{
		Severity: "PANIC", SeverityUnlocalized: "PANIC", Code: "XX000", Message: "could not write to file",
		File: "xlog.c", Line: 2200, Routine: "XLogWrite",
	}
	for _, tt := range []struct {
		name   string
		answer fakeAnswer
		step   func(t *testing.T, s *Session) error
	}{
		{name: "a FATAL of PostgreSQL", answer: endAt(isQuery("SELECT 1"), adminShutdown)},
		{name: "a PANIC of PostgreSQL", answer: endAt(isQuery("SELECT 1"), panicked)},
		{name: "the warning of a crash of another server process", answer: noticeThenEnd(crash)},
		{name: "the warning of an immediate shutdown", answer: noticeThenEnd(stop)},
		{
			name: "an error of the writer of COPY TO", answer: copyOut("1\n", "2\n"),
			step: func(t *testing.T, s *Session) error {
				t.Helper()
				_, err := s.tx.Conn().PgConn().CopyTo(t.Context(), &localWriter{w: failedWriter{err: errors.New("no space left on device")}}, "COPY s.t TO STDOUT")
				err = fmt.Errorf("write table s.t: %w", err)
				s.explain(t.Context(), &err, false)
				return err
			},
		},
		{
			// The transaction of a failed write is rolled back for the reads
			// of its cause, which run outside a transaction.
			name: "a read after the rollback of a failed write",
			answer: func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
				switch {
				case isQuery("SELECT 1")(m):
					return false
				case isQuery("rollback")(m):
					be.Send(&pgproto3.CommandComplete{CommandTag: []byte("ROLLBACK")})
					be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
					_ = be.Flush()
					return true
				}
				return endAt(func(pgproto3.FrontendMessage) bool { return false }, nil)(be, m)
			},
			step: func(t *testing.T, s *Session) error {
				t.Helper()
				if !s.endFailed(t.Context()) {
					t.Fatal("the rollback of the failed write failed")
				}
				_, err := s.conn.Exec(t.Context(), "SELECT 1")
				return err
			},
		},
		{
			name: "a rollback that the server answered", answer: endAt(func(pgproto3.FrontendMessage) bool { return false }, nil),
			step: func(*testing.T, *Session) error { return nil },
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := named(fakeSession(t, startFake(t, tt.answer)))
			step := tt.step
			if step == nil {
				step = func(t *testing.T, s *Session) error {
					t.Helper()
					_, err := s.tx.Exec(t.Context(), "SELECT 1")
					return err
				}
			}
			_ = step(t, s)
			if got := goneOnLine(s.closeOwn(t.Context())); got != "" {
				t.Errorf("Close says that the session may go on:\n%s", got)
			}
		})
	}
}

// The line names the session by its work, and by the start of its
// transaction too when kortopi read it, as the line of an interrupt does; a
// session whose transaction began before kortopi read its process ID
// reached the server, so the line does not say that it may never have.
func TestGoneOnNamesTheSession(t *testing.T) {
	t.Parallel()

	ofCatalogs := "its query may still run on the server, and hold or wait for a lock on a system catalog, " +
		"until it ends and the server notices that the connection has closed"
	for _, tt := range []struct {
		name string
		s    *Session
		want string
	}{
		{name: "an apply", s: named(&Session{apply: true}), want: goneOnApply},
		{
			name: "the second session of an apply", s: named(&Session{newest: true}),
			want: "the connection closed before PostgreSQL said that the read-only session of the check after the deletions ended: " + ofCatalogs + ": " +
				`find the session in pg_stat_activity, where application_name is "kortopi" and pid is 386, and end it with ` +
				"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid = 386 AND xact_start = '2026-12-05 14:05:10.604455+00'" + goneOnEnding,
		},
		{
			// The statement that takes the lock of kortopi reads the process
			// ID: the session may hold the lock.
			name: "an apply before its process ID was read", s: &Session{apply: true, application: "deploy-rows"},
			want: "the connection closed before PostgreSQL said that the session of the apply ended: kortopi does not know the process ID of the session: " +
				"its statement may still run on the server, and hold its locks, until it ends and the server notices that the connection has closed, " +
				"although its transaction can no longer commit: " +
				`a session in pg_stat_activity where application_name is "deploy-rows" may also be of another run: ` +
				"end one only when no other run with that application_name is in progress, and its state is active, idle in transaction, or idle in transaction (aborted), " +
				"with pg_terminate_backend(pid): " +
				"one idle in transaction (aborted) that shows no xact_start holds no lock, " +
				"and while another run with that application_name is in progress, pg_stat_activity cannot tell the session of that run from the one of the apply",
		},
		{
			name: "an export", s: named(&Session{export: true}),
			want: strings.Replace(goneOnApply, "the session of the apply", "the session of the export", 1),
		},
		{
			name: "a plan", s: named(&Session{}),
			want: strings.Replace(goneOnApply, "the session of the apply", "the session of the plan", 1),
		},
	} {
		if got := goneOnLine(tt.s.goneOn()); got != tt.want {
			t.Errorf("%s: goneOn() =\n%s\nwant\n%s", tt.name, got, tt.want)
		}
	}
}

// waitAnswer returns the answer of a fake server to the transaction that
// waits for another apply: it gives the process ID 386 and the lock of
// kortopi, answers the commit when commit is true, and then answers as endAt
// does, which closes the connection at the simple query end.
func waitAnswer(commit bool, end string) fakeAnswer {
	fields := map[string][]pgproto3.FieldDescription{
		"pg_backend_pid": {
			{Name: []byte("pg_backend_pid"), DataTypeOID: 23, DataTypeSize: 4, TypeModifier: -1},
			{Name: []byte("transaction_timestamp"), DataTypeOID: 1184, DataTypeSize: 8, TypeModifier: -1},
		},
		"pg_advisory_xact_lock": {{Name: []byte("pg_advisory_xact_lock"), DataTypeOID: 2278, DataTypeSize: 4, TypeModifier: -1}},
	}
	rows := map[string][][]byte{
		"pg_backend_pid":        {[]byte("386"), []byte("2026-12-05 14:05:10.604455+00")},
		"pg_advisory_xact_lock": {[]byte("")},
	}
	before := endAt(isQuery(end), nil)
	return func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
		q, ok := m.(*pgproto3.Query)
		switch {
		case !ok:
		case q.String == "BEGIN":
			// The simple protocol of the driver needs the settings, which
			// PostgreSQL reports as the session starts.
			be.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
			be.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
		case q.String == "commit" && commit:
			be.Send(&pgproto3.CommandComplete{CommandTag: []byte("COMMIT")})
			be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			_ = be.Flush()
			return true
		default:
			for name, row := range rows {
				if strings.Contains(q.String, name) {
					be.Send(&pgproto3.RowDescription{Fields: fields[name]})
					be.Send(&pgproto3.DataRow{Values: row})
					be.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
					be.Send(&pgproto3.ReadyForQuery{TxStatus: 'T'})
					_ = be.Flush()
					return true
				}
			}
		}
		return before(be, m)
	}
}

// The transaction that waits for another apply holds the lock of kortopi
// from the moment that it took it until its commit: a connection that closes
// as that commit gets no answer may leave the session with the lock, or the
// commit may have run, and the line says both, with the process ID of the
// transaction, and not that the transaction can no longer commit. Once the
// commit had its answer, a connection that closes in the transaction of the
// apply gives the line of that transaction (ADR-0075).
func TestWaitForAnotherApply(t *testing.T) {
	simple := func(cfg *pgx.ConnConfig) { cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol }
	t.Run("a commit that gets no answer", func(t *testing.T) {
		s := fakeSession(t, startFake(t, waitAnswer(false, "commit")), simple)
		s.application = "kortopi"
		if err := s.waitForLock(t.Context(), "app"); err == nil {
			t.Fatal("the wait for another apply succeeded, want the error of its commit")
		}
		want := "the connection closed before PostgreSQL said that the session of the apply ended: " +
			"the commit of its transaction that waited for another apply, which had taken the lock of kortopi, got no answer: " +
			"the session may still hold that lock on the server until the server notices that the connection has closed, " +
			"and if the commit ran, the session holds nothing, and the statement returns no row: " +
			`find the session in pg_stat_activity, where application_name is "kortopi" and pid is 386, and end it with ` +
			"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid = 386 AND xact_start = '2026-12-05 14:05:10.604455+00'" + goneOnEnding
		if got := goneOnLine(s.closeOwn(t.Context())); got != want {
			t.Errorf("Close after the commit of the wait for another apply =\n%s\nwant\n%s", got, want)
		}
	})
	t.Run("a connection that closes in the transaction of the apply after the wait", func(t *testing.T) {
		s := fakeSession(t, startFake(t, waitAnswer(true, "SELECT 1")), simple)
		s.application = "kortopi"
		if err := s.waitForLock(t.Context(), "app"); err != nil {
			t.Fatal(err)
		}
		var err error
		if s.tx, err = s.conn.BeginTx(t.Context(), pgx.TxOptions{BeginQuery: "BEGIN", CommitQuery: "COMMIT"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.tx.Exec(t.Context(), "SELECT 1"); err == nil {
			t.Fatal("the step succeeded, want the error of a lost connection")
		}
		want := "the connection closed before PostgreSQL said that the session of the apply ended: kortopi does not know the process ID of the session: " +
			"its statement may still run on the server, and hold its locks, until it ends and the server notices that the connection has closed, " +
			"although its transaction can no longer commit: "
		if got := goneOnLine(s.closeOwn(t.Context())); !strings.HasPrefix(got, want) {
			t.Errorf("Close in the transaction of the apply after the wait =\n%s\nwant a line that starts with\n%s", got, want)
		}
	})
}

// endsAt returns the answer that answers the simple query SELECT 1 with
// message, or with its command tag when message is nil, and then closes the
// connection at the rollback, without an answer, as endAt does.
func endsAt(message *pgproto3.ErrorResponse) fakeAnswer {
	before := endAt(isQuery("rollback"), nil)
	return func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
		if isQuery("SELECT 1")(m) && message != nil {
			be.Send(message)
			be.Send(&pgproto3.ReadyForQuery{TxStatus: 'E'})
			_ = be.Flush()
			return true
		}
		return before(be, m)
	}
}

// The second session of an apply whose read had the answer of the server
// runs nothing, idle in its read-only transaction, so the rollback of its
// close that gets no answer gives no line: after a read without an error,
// after an error message of PostgreSQL, or after an error of kortopi's own
// side. After an error message that did not come from PostgreSQL, or a
// deadline of kortopi, the query may run on, also with the connection open,
// and the line comes (ADR-0075).
func TestSecondSessionAfterItsRead(t *testing.T) {
	for _, tt := range []struct {
		name    string
		message *pgproto3.ErrorResponse
		// own, when it is not nil, is the error that the read returns,
		// after the server answered it without an error.
		own  error
		line bool
	}{
		{name: "a read without an error"},
		{name: "an error message of PostgreSQL", message: serverTimeout},
		{name: "an error of kortopi's own side", own: errors.New("cannot scan the value")},
		{name: "an error message of something between", message: poolerTimeout, line: true},
		{name: "a deadline of kortopi", own: context.DeadlineExceeded, line: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := named(fakeSession(t, startFake(t, endsAt(tt.message))))
			s.newest = true
			_, err := s.tx.Exec(t.Context(), "SELECT 1")
			if (err != nil) != (tt.message != nil) {
				t.Fatalf("the read = %v", err)
			}
			if tt.own != nil {
				err = tt.own
			}
			_ = s.endRead(t.Context(), err)
			want := ""
			if tt.line {
				want = "the connection closed before PostgreSQL said that the read-only session of the check after the deletions ended: " +
					"its query may still run on the server, and hold or wait for a lock on a system catalog, until it ends and the server notices that the connection has closed: " +
					`find the session in pg_stat_activity, where application_name is "kortopi" and pid is 386, and end it with ` +
					"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid = 386 AND xact_start = '2026-12-05 14:05:10.604455+00'" + goneOnEnding
			}
			if got := goneOnLine(s.closeOwn(t.Context())); got != want {
				t.Errorf("Close after the read =\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// After an interrupt, a session whose connection closed has the line of the
// interrupt alone, which says the same, and a session whose commit was sent
// has none: the error of the commit names the session (ADR-0043, ADR-0069).
// Without the process ID, the line of the interrupt says that the session
// may never have reached the server only when its transaction had not
// begun, as the line of a closed connection does (ADR-0075).
func TestGoneOnAfterAnInterruptOrACommit(t *testing.T) {
	t.Run("an interrupt", func(t *testing.T) {
		s := named(fakeSession(t, startFake(t, endAt(isQuery("SELECT 1"), poolerFatal))))
		if _, err := s.tx.Exec(t.Context(), "SELECT 1"); err == nil {
			t.Fatal("the step succeeded, want the error of the pooler")
		}
		run, stop := context.WithCancel(t.Context())
		stop()
		s.run = run
		got := goneOnLine(s.closeOwn(t.Context()))
		if !strings.HasPrefix(got, "the server did not confirm within 1s that the session of the apply ended") || strings.Contains(got, "the connection closed before") {
			t.Errorf("Close after an interrupt =\n%s\nwant the line of the interrupt alone", got)
		}
	})
	for _, tt := range []struct {
		name  string
		began bool
		want  string
	}{
		{
			name: "an interrupt after the start of the transaction, before the process ID was read", began: true,
			want: "the server did not confirm within 1s that the session of the apply ended: kortopi does not know the process ID of the session: its statement may still run",
		},
		{
			name: "an interrupt before the start of the transaction had its answer", began: false,
			want: "the server did not confirm within 1s that the session of the apply ended: kortopi does not know the process ID of the session, " +
				"and the apply may never have reached the server, as when it waits in a connection pooler for a server connection: if it did, its statement may still run",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			status := byte('I')
			if tt.began {
				status = 'T'
			}
			before := endAt(isQuery("SELECT 1"), nil)
			s := fakeSession(t, startFake(t, func(be *pgproto3.Backend, m pgproto3.FrontendMessage) bool {
				if isQuery("BEGIN")(m) {
					be.Send(&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")})
					be.Send(&pgproto3.ReadyForQuery{TxStatus: status})
					_ = be.Flush()
					return true
				}
				return before(be, m)
			}))
			s.application = "kortopi"
			if _, err := s.tx.Exec(t.Context(), "SELECT 1"); err == nil {
				t.Fatal("the step succeeded, want the error of a lost connection")
			}
			run, stop := context.WithCancel(t.Context())
			stop()
			s.run = run
			if got := goneOnLine(s.closeOwn(t.Context())); !strings.HasPrefix(got, tt.want) {
				t.Errorf("Close after an interrupt =\n%s\nwant a line that starts with\n%s", got, tt.want)
			}
		})
	}
	t.Run("a commit that got no answer", func(t *testing.T) {
		s := named(fakeSession(t, startFake(t, endAt(isQuery("COMMIT"), nil))))
		s.commitID = testIdentity
		s.statusHook = func(context.Context, string) (askedStatus, error) {
			t.Error("the session asked what became of the transaction on a closed connection")
			return askedStatus{}, nil
		}
		if err := s.Commit(t.Context()); err == nil {
			t.Fatal("Commit succeeded, want an outcome that is not known")
		}
		if got := goneOnLine(s.closeOwn(t.Context())); got != "" {
			t.Errorf("Close after a commit that got no answer says that the session may go on:\n%s", got)
		}
	})
}
