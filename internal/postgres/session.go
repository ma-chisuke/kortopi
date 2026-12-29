package postgres

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/dialect"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// Options name the database and say what the session is for. An empty field
// of the connection falls back to the environment variables of libpq
// (PGHOST, PGPORT, PGUSER, PGDATABASE, PGPASSWORD, PGSSLMODE, PGSERVICE, the
// password file), which pgx reads.
type Options struct {
	Host     string
	Port     string
	User     string
	Database string
	// Dir is the data directory of the declaration. Diff and CountRows read
	// the CSV files of the tables from it.
	Dir string
	// Apply opens a session that can write, for an apply (ADR-0017): it takes
	// the lock of kortopi on the database before its transaction starts,
	// keeps the declared rows that Diff loads until it ends, and implements
	// apply.Database. Without it, the session is for a plan, and writes
	// nothing.
	Apply bool
	// Export opens a session that only reads, for an export: a READ ONLY
	// transaction that needs no TEMPORARY privilege and creates nothing, so
	// it also runs on a standby. It implements export.Database. Apply and
	// Export exclude each other.
	Export bool
	// Wait gets one line when an apply waits for another apply to finish, and
	// one when the start of the session, or of a transaction as the session
	// opens, has had no answer of the database for answerWait (waitLine). It
	// may be nil.
	Wait io.Writer
	// Notes gets a note for each warning that the server sends to the
	// session (serverNotes). It may be nil.
	Notes io.Writer
	// LockTimeout, when it is not zero, is the lock_timeout of every
	// transaction of the session, as --lock-timeout gives it (ADR-0044).
	LockTimeout time.Duration
	// GiveUp is closed by a second interrupt, after the first cancelled the
	// context of Connect: the session stops waiting for the server at once
	// (dialect.Options.GiveUp). It may be nil.
	GiveUp <-chan struct{}
	// Crash reports a panic of a goroutine of the session, and ends the
	// process (dialect.Options.Crash). It may be nil.
	Crash dialect.Crash

	// settings are the settings of the connection of Dialect.settings, which
	// connString writes before the fields of the connection above.
	settings map[string]string
	// passwords is where the hosts of the connection take their passwords
	// from (ADR-0060). Connect sets it; without it, every host gets the
	// password of the configuration.
	passwords *hostPasswords
	// home, when it is not empty, is the home directory of a test, which the
	// files that kortopi reads itself take in place of HOME, USERPROFILE,
	// and APPDATA (platform), so that a test that runs in parallel with
	// others reads none of those of this machine. The driver still reads its
	// own defaults from the home directory of the process.
	home string
	// adjustDriver, when it is not nil, changes the configuration that the
	// driver built, before kortopi checks it (tlsSettings.checkDriver), so
	// that a test can make the two differ.
	adjustDriver func(cfg *pgx.ConnConfig)
	// cancelWait, when it is not zero, replaces the constant of the same
	// name, so that a test can wait less.
	cancelWait time.Duration
	// newest opens the second session of an apply, which reads the newest
	// catalogs for the check after the deletions (ADR-0048): a READ ONLY
	// transaction at READ COMMITTED, which creates nothing and takes no lock
	// of kortopi. pinned is the address of TCP that its connection reaches:
	// that of the connection of the apply.
	newest bool
	pinned string
	// notes, when it is not nil, are the notes of the session that opens
	// this one, the second session of an apply, which writes its warnings
	// with them (serverNotes); Notes is then not used.
	notes *serverNotes
	// timeout names the settings that gave the connect timeout, for the line
	// of an attempt that the timeout ended (connectTimeoutSource). Connect
	// sets it; without it, the line names no setting.
	timeout timeoutSource
	// opening, for the second session of an apply, bounds its opening as a
	// whole: its connection, and the start of its transaction up to its
	// answer, which behind a connection pooler waits for a server connection
	// of the pool (ADR-0070).
	opening time.Duration
	// answerWait, when it is not zero, replaces the constant of the same
	// name, so that a test can wait less.
	answerWait time.Duration
}

// settings are the settings that change how PostgreSQL reads and prints a
// value, or which rows a query sees. A session pins them, so that a
// declaration means the same in every environment. search_path holds only
// pg_catalog: a type in a cast must be written with its schema, as a dump
// writes it. row_security is off, so that a policy of row-level security
// makes a query fail instead of hiding rows from it.
//
// enable_tidscan changes no value and no row, but whether the planner may
// find a row by its ctid: the read of the check of the versions finds each
// saved row of a table so, and without a TID scan it would scan the table
// for each saved row, in time that grows with the square of its rows, while
// the apply holds its locks (versionsSQL, ADR-0091).
//
// The pinned values are for reading and comparing. The statements of an
// apply that write rows of the tables run with the values that the session
// had before kortopi pinned them, all but client_encoding (ADR-0037).
var settings = [...][2]string{
	{"search_path", "pg_catalog"},
	{"TimeZone", "UTC"},
	{"DateStyle", "ISO, MDY"},
	{"IntervalStyle", "postgres"},
	{"standard_conforming_strings", "on"},
	{"client_encoding", "UTF8"},
	{"extra_float_digits", "1"},
	{"bytea_output", "hex"},
	{"xmloption", "content"},
	{"lc_monetary", "C"},
	{"row_security", "off"},
	// array_nulls off would read {NULL} as an array of the text NULL, and
	// another set of abbreviations would read EST or CST as another zone
	// (ADR-0037).
	{"array_nulls", "on"},
	{"timezone_abbreviations", "Default"},
	{"enable_tidscan", "on"},
}

// applicationName names kortopi to the server, unless the environment names
// the application.
const applicationName = "kortopi"

// Session is a connection to the database that a plan reads, or that an
// apply writes. Everything that it does runs in one transaction, at the
// isolation level REPEATABLE READ, so every query sees the same snapshot.
// Close rolls the transaction back, unless Commit made it lasting, so the
// session leaves nothing behind (ADR-0010).
//
// A Session implements plan.Database, and, when Options.Apply opened it,
// apply.Database. It is not safe for concurrent use.
type Session struct {
	conn *pgx.Conn
	tx   pgx.Tx
	dir  string
	// notes writes the warnings of the server (Options.Notes), and ownNotes
	// is true when the session made them, rather than the session that
	// opened it: the end of its run is then its Close.
	notes    *serverNotes
	ownNotes bool
	// apply is true for a session of an apply. loaded holds the declared
	// rows that Diff loaded, in a plan too, and committed is true after
	// Commit.
	apply  bool
	loaded map[declaration.TableName]*loadedTable
	// export is true for a session of an export, which only reads, and
	// newest for the second session of an apply (Options.newest).
	export    bool
	newest    bool
	committed bool
	// config is the configuration of the connection as Connect got it, and
	// giveUp Options.GiveUp: an apply opens its second session with them.
	config *pgx.ConnConfig
	giveUp <-chan struct{}
	// crash is Options.Crash, which every goroutine of the session defers
	// (dialect.Recover), and which the second session of an apply takes too.
	crash dialect.Crash
	// peek is the second session of an apply, when an interrupt came while
	// it read the catalogs: Close closes it after the session itself.
	// newestNotEnded is the error of a second session that the interrupt
	// stopped as it connected, which closed itself. waitFromClose is true
	// for a session whose connection was idle while another session of the
	// run waited for the server after the interrupt, and for a second
	// session that Close closes after the session of the apply: its wait
	// starts as its close starts, not at the interrupt.
	peek           *Session
	newestNotEnded error
	waitFromClose  bool
	// reading is the read of a second session that an interrupt stopped,
	// which its close waits for: the cancel request of the interrupt, or the
	// second interrupt, ends it.
	reading <-chan newestRead
	// beforeNewestRead, when it is not empty, is a statement that the second
	// session runs before it reads the catalogs, so that a test can hold it.
	beforeNewestRead string
	// beforeNewestClose, when it is not nil, runs as the second session is
	// about to close after a read that ended, so that a test can interrupt
	// it there. adjustNewest, when it is not nil, changes the configuration
	// of the second session and returns the address of TCP that it reaches,
	// so that a test can send it elsewhere.
	beforeNewestClose func(peek *Session)
	adjustNewest      func(cfg *pgx.ConnConfig, pinned string) string
	// afterFailedWrite, when it is not nil, runs after a write of an apply
	// failed and before the reads of its error, so that a test can
	// interrupt the apply there. failureWait, when it is not 0, replaces
	// failureReadWait (readWait), so that a test can show that an interrupt,
	// and not that bound, ends a read after a failure.
	afterFailedWrite func()
	failureWait      time.Duration
	// deletesChecked is true after the privileges of the deletions were
	// checked, and writtenBefore holds the counters of the rows that the
	// transaction had deleted, updated, and inserted then, by relation.
	deletesChecked bool
	writtenBefore  relationCounts
	// writtenStart holds the counters of the rows that the connection of an
	// apply had deleted, updated, and inserted when its transaction began,
	// by relation, which CheckCounts takes from the counters at its end, and
	// trackCounts the setting track_counts then, which PrepareWrites checks
	// (readStart, ADR-0084).
	writtenStart relationCounts
	trackCounts  string
	// updateKeys holds the foreign keys ON UPDATE CASCADE, SET NULL, or SET
	// DEFAULT that the updates of the plan can run, and those that such an
	// action can run in turn, as Triggers read them last, for the bounds of
	// CheckCounts (ADR-0084).
	updateKeys []updateKey
	// reach holds the temporary tables in which the first write of an apply
	// recorded the rows that the actions of updateKeys reach and that the
	// plan updates or deletes, reachBuilt is true once the session built
	// them (records), and reachRecorded once the first write has queued them
	// (recordReach, ADR-0088). The update of each declared table notes in
	// its record which of its rows are no longer in the recorded version,
	// before its statement (noteReach, ADR-0089).
	reach                     []reachRecord
	reachBuilt, reachRecorded bool
	// versions holds the temporary tables in which the first write of an
	// apply saved the versions of the rows of each checked tree that the plan
	// does not show, which the check of the counts reads after the writes,
	// and writesDeletes is true for an apply that deletes the rows to delete
	// of its plan, as PrepareWrites was told, whose save leaves out the rows
	// that the deletions delete or change (ADR-0090).
	versions      []versionSave
	writesDeletes bool
	// updated holds the order of the tables whose rows Update updated, and
	// updatePicks and deletePicks the temporary tables in which the pick of
	// the update and of the deletion of each table recorded the rows that its
	// statement wrote, which the allowance of the actions ON UPDATE reads
	// (ADR-0088).
	updated                  map[declaration.TableName]int
	updatePicks, deletePicks map[declaration.TableName]string
	// effect is the temporary table of the rows that the deletions reach,
	// which Effects made last (ADR-0039), and effectUpdates the most updates
	// that the deletions may make in each partitioned table at the top of a
	// relation, as it counted them; CheckCounts compares the counts with them.
	effect        string
	effectUpdates map[uint32]int64
	// effectMoves holds the partitioned tables at the top of a relation in
	// which a change of the deletions can move a row to another partition,
	// and effectGone the pairs of updates that go when rows go first.
	effectMoves map[uint32]bool
	effectGone  []goneFirst
	// effectMet holds the foreign keys with an action that writes that
	// Effects met last in the plan that Describe began, which Triggers names
	// the triggers of (ADR-0081).
	effectMet []metKey
	// effectRelations holds the tables whose schema decides what the
	// deletions do, as Effects found them last, which CheckCounts compares
	// with the newest catalogs (ADR-0048).
	effectRelations []uint32
	// unplannedOIDs holds the tables of allow_unplanned_changes that
	// Unplanned found in the snapshot, by their OIDs, and unplannedTops
	// those of them that are no partitions, with their names, by which
	// CheckCounts tells the counts of such a table. reachable holds the
	// relations that the deletions can reach and the declared tables, as the
	// transaction saw them before the first deletion, and reachableLocks the
	// locks in ACCESS EXCLUSIVE mode that it held then, which CheckCounts
	// reads again (ADR-0063).
	unplannedOIDs  []uint32
	unplannedTops  map[uint32]declaration.TableName
	reachable      []reachableRelation
	reachableLocks exclusiveLocks
	// schemaBefore is the schema of the tables of effectRelations as the
	// transaction saw it before its first write, which PrepareWrites read,
	// and schemaAfter the same after the deletions, which checkReachable
	// read, and which checkSchema compares with the newest catalogs
	// (ADR-0082).
	schemaBefore, schemaAfter *schemaReading
	// deleted holds the order of the tables whose rows Delete deleted.
	deleted map[declaration.TableName]int
	// references holds the table that each foreign key of the loaded tables
	// references, and referenced how the snapshot stores each such table, by
	// its OID, which readReferences reads before the first write, for the
	// error of a write that a foreign key refuses (ADR-0047).
	references map[constraintKey]readTable
	referenced map[uint32]map[uint32]storedRelation
	// tables holds what Describe learned, for Diff.
	tables map[declaration.TableName]*tableMeta
	// temps counts the temporary tables, to name the next one, and
	// savepoints the savepoints (savepoint).
	temps      int
	savepoints int
	// tempChecked and tempErr remember whether the session can create
	// temporary tables.
	tempChecked bool
	tempErr     error
	// databaseName is the name of the database, and role the role of the
	// session, for messages.
	databaseName string
	role         string
	// major is the major version of the server, such as 17.
	major  int
	closed bool
	// sessionSettings holds, in a session of an apply, the settings that a
	// write runs with, each with the value that the session had before
	// kortopi pinned it: what the server, the database, the role, and the
	// options of the connection set (ADR-0037), as the message that began the
	// transaction read them, on the server connection that runs it
	// (ADR-0074). The transaction commits with the statements of commitSQL,
	// which set them again.
	sessionSettings [][2]string
	// lockTimeout is Options.LockTimeout.
	lockTimeout time.Duration
	// lines is where the session says that a step waits for an answer of the
	// database (waitLine). openBy, until the first transaction of the second
	// session of an apply has begun, is when its opening ends
	// (Options.opening), and opening is that bound.
	lines   waitLines
	openBy  time.Time
	opening time.Duration
	// guard is what the connection shares with the session, and interrupt
	// what the session knows of the interrupt of its run, whose context is
	// run. stopWatch stops watching run (watchInterrupt).
	guard     *guard
	run       context.Context
	interrupt interruption
	stopWatch func() bool
	// application is the application_name of the session, and pid the
	// process ID of the server that runs its transaction, read inside it: 0
	// until then. xactStart is when that transaction began, which the
	// statement that reads pid reads too, as pg_stat_activity shows it in
	// xact_start. They name the session in the error of an interrupt whose
	// end the server did not confirm.
	application string
	pid         int32
	xactStart   time.Time
	// commitSent is true once the commit has gone to the server.
	commitSent bool
	// localClose is true when the driver closed the connection itself after
	// an error of kortopi's own side, while the server sent rows (lost).
	localClose bool
	// waitEnding is true from the moment that the transaction that waits for
	// another apply has taken the lock of kortopi until the answer of its
	// commit (waitForLock). A connection that closes then may leave the
	// session idle in that transaction, with the lock of kortopi, until the
	// server notices, or the commit may have run: the line of Close says so
	// (goneOn, ADR-0075).
	waitEnding bool
	// readEnded is true once the read of the second session of an apply had
	// the answer of the server, with its connection open: no error, an error
	// message of PostgreSQL, or an error of kortopi's own side (endRead). The
	// session then runs nothing, idle in its read-only transaction, and Close
	// says nothing of a session that may go on, as before ADR-0075: the server
	// ends the session as the close of the connection reaches it, and under a
	// network that was cut, the session stays, with its locks on the
	// catalogs, until the server notices.
	readEnded bool
	// commitID is the identity of the commit, which PrepareCommit reads
	// before the commit: zero until then.
	commitID commitIdentity
	// csvStamps holds the stamp of each CSV file that the session loaded, by
	// the path of the file in the data directory (stampCSV).
	csvStamps map[string]fileStamp
	// failedEnded is true once the transaction of a statement that failed
	// has been rolled back, so that the session could read the catalogs for
	// its error (endFailed).
	failedEnded bool
	// beforeCount, when it is not nil, runs in the savepoint of the count of
	// the stored rows that the declaration lacks, before the count, so that
	// a test can make PostgreSQL end the count (countUndeclared).
	beforeCount func(ctx context.Context, tx pgx.Tx) error
	// beforeDeferred, when it is not nil, runs right before the batch of
	// runDeferred, in the pinned settings, in which the reads of that batch
	// run too, so that a test can read the plan of the read of the versions
	// of the rows that the plan does not show (versionsSQL).
	beforeDeferred func(ctx context.Context, tx pgx.Tx) error
	// sequenceHook, when it is set, runs in the savepoint of each statement
	// on a sequence, right before the statement, with the name of its step
	// (onSequence), for the tests of a statement that PostgreSQL ends or
	// that an interrupt stops.
	sequenceHook func(ctx context.Context, step string, tx pgx.Tx) error
	// identityHook and statusHook, when they are set, stand for the read of
	// the identity of the commit and for the question of what became of it
	// (readIdentity, askStatus), for the tests of a commit without a server.
	// statusWait, when it is not 0, replaces commitStatusWait.
	identityHook func(ctx context.Context) (commitIdentity, error)
	statusHook   func(ctx context.Context, xid string) (askedStatus, error)
	statusWait   time.Duration
}

var _ plan.Database = (*Session)(nil)

// Connect connects to the database that opts name, and starts the
// transaction of the plan or the apply.
func Connect(ctx context.Context, opts Options) (*Session, error) {
	cfg, passwords, err := opts.readConnection(opts.platform())
	if err != nil {
		return nil, err
	}
	opts.timeout = connectTimeoutSource(cfg.ConnectTimeout)
	opts.passwords = passwords
	return ConnectConfig(ctx, cfg, opts)
}

// connConfig returns the connection settings that o names, completed from
// the environment variables and the password file of libpq.
func (o Options) connConfig() (*pgx.ConnConfig, error) {
	cfg, _, err := o.readConnection(o.platform())
	return cfg, err
}

// readConnection returns the connection settings that o names, as connConfig
// does, with the defaults of libpq on p, and where its hosts take their
// passwords from (hostPasswords). It reads the service once, for the
// settings that kortopi reads itself (readService).
//
// It refuses the settings of TLS that libpq refuses, before anything is
// sent: as libpq does, sslrootcert system with an sslmode other than
// verify-full before the driver reads the settings, and verify-ca or
// verify-full without a root certificate file once the driver says which
// hosts it reaches over TCP. It gives the driver the root certificate file
// that libpq would read, the default one included, so that the driver looks
// for none of its own, and checks that the driver verifies the server as
// kortopi decided (ADR-0062).
func (o Options) readConnection(p platform) (*pgx.ConnConfig, *hostPasswords, error) {
	if err := checkUnsupported(p); err != nil {
		return nil, nil, err
	}
	service, err := readService(o.settings, p)
	if err != nil {
		return nil, nil, err
	}
	ssl, sslErr := readTLSSettings(o.settings, service, p)
	connString := o.connString()
	if sslErr == nil {
		if err := ssl.checkSettings(); err != nil {
			return nil, nil, err
		}
		connString = strings.TrimSpace(connString + " " + ssl.driverSettings())
	}
	cfg, err := pgx.ParseConfig(connString)
	if err != nil {
		if sslErr == nil {
			if rootErr := ssl.rootFileError(err); rootErr != nil {
				return nil, nil, rootErr
			}
		}
		return nil, nil, settingsError(err)
	}
	if sslErr != nil {
		return nil, nil, sslErr
	}
	// libpq reads these settings as names, and the errors of a connection
	// repeat them. A connection string there may hold a password, so it is
	// refused, and not repeated.
	for _, f := range [...]struct{ what, value, env, flag string }{
		{"host", cfg.Host, "PGHOST", "--host"},
		{"user", cfg.User, "PGUSER", "--user"},
		{"database", cfg.Database, "PGDATABASE", "--dbname"},
	} {
		if strings.Contains(f.value, "://") || strings.Contains(f.value, "=") {
			return nil, nil, fmt.Errorf("the %s of the connection looks like a connection string, which may hold a password: "+
				"give only the name of the %s, in %s or %s, and the other settings in their own environment variables of libpq",
				f.what, f.what, f.env, f.flag)
		}
	}
	// Without a name, the server would take the name of the user for the
	// name of the database, and fail on a database that does not exist.
	if cfg.Database == "" {
		return nil, nil, errors.New("the name of the database is missing: give it with --dbname or in PGDATABASE, or as dbname in the service that PGSERVICE names")
	}
	if err := ssl.checkRoot(usesTLS(cfg)); err != nil {
		return nil, nil, err
	}
	if err := ssl.checkCRL(usesTLS(cfg)); err != nil {
		return nil, nil, err
	}
	ssl.applyToDriver(cfg, o.Crash)
	if o.adjustDriver != nil {
		o.adjustDriver(cfg)
	}
	if err := ssl.checkDriver(cfg); err != nil {
		return nil, nil, err
	}
	return cfg, o.hostPasswords(cfg, service, p), nil
}

// errInvalidSSLMode is the error of an sslmode that libpq does not know.
var errInvalidSSLMode = errors.New("read the connection settings: the SSL mode is not one that libpq knows: " +
	"set PGSSLMODE, or sslmode in the service that PGSERVICE names, to disable, allow, prefer, require, verify-ca, or verify-full")

// settingsError turns an error of the driver about the settings of the
// connection into one that says which setting is wrong. It leaves out the
// connection string that the driver quotes, which kortopi built from the
// flags and the user never wrote.
func settingsError(err error) error {
	msg := err.Error()
	var parseErr *pgconn.ParseConfigError
	if errors.As(err, &parseErr) {
		// The driver writes "cannot parse `<string>`: <what>", and what it
		// says after the string holds no backquote.
		if i := strings.LastIndex(msg, "`: "); i >= 0 {
			msg = msg[i+len("`: "):]
		}
	}
	switch {
	case strings.HasPrefix(msg, "invalid port"):
		return errors.New("read the connection settings: the port is not a number from 1 to 65535: correct PGPORT, or the port of the service that PGSERVICE names")
	case strings.Contains(msg, "sslmode is invalid"):
		return errInvalidSSLMode
	case strings.HasPrefix(msg, "invalid connect_timeout"):
		return errors.New("read the connection settings: the connection timeout is not a whole number of seconds: correct PGCONNECT_TIMEOUT, or connect_timeout in the service that PGSERVICE names")
	case strings.Contains(msg, "unable to find service"):
		return errors.New("read the connection settings: the service that PGSERVICE names is not in the service file, PGSERVICEFILE or ~/.pg_service.conf: correct the name of the service")
	case strings.Contains(msg, "://") || strings.Contains(msg, "="):
		// The driver repeats some values that it cannot read, and such a
		// value may be a connection string with a password.
		return errors.New("read the connection settings: a variable of libpq, or the service file, holds a value that the driver cannot read")
	}
	return fmt.Errorf("read the connection settings: %s", msg)
}

// invalidPassword is the SQLSTATE of PostgreSQL for a password that does not
// authenticate the user, also when none was given.
const invalidPassword = "28P01"

// connectFailure is the error of a connection that failed. It keeps the
// error of the driver, and says what failed in fewer words.
type connectFailure struct {
	msg string
	err error
}

func (e *connectFailure) Error() string {
	return e.msg
}

func (e *connectFailure) Unwrap() error {
	return e.err
}

// missingPassword follows the attempt whose password the server refused,
// when the settings held none.
const missingPassword = "no password was given: give it in PGPASSWORD, or in the password file, ~/.pgpass or the file that PGPASSFILE names"

// connectError says why a connection failed, as one error of several lines:
// the first says which database and which user, and each further line is
// one attempt, indented. The driver tries a host more than once, as libpq
// does: with sslmode prefer, the default, first with TLS for each address of
// the host, and then without, so for a server without TLS an attempt says
// "server refused TLS connection", whatever the cause. When the settings
// allow an attempt without TLS, such a refusal is left out if a later
// attempt to the same host failed for another reason; an attempt that says
// the same as an earlier one is left out too. An attempt whose password the
// server refused, when the settings held none for its host, says that no
// password was given. given tells, for the text of an attempt, whether the
// settings held a password for its host, from any source. An attempt that
// the connect timeout ended says so, with the settings that timeout names
// (timeoutSource.text).
//
// The driver gives the attempts to one address, which follow one another,
// one connect timeout, as for the attempt with TLS and the one without it of
// sslmode prefer: an attempt after one that the timeout ended had no time
// left, and fails at once, and its line says so instead.
func connectError(err error, given func(attempt string) bool, timeout timeoutSource) error {
	var connectErr *pgconn.ConnectError
	if !errors.As(err, &connectErr) {
		return fmt.Errorf("connect to the database: %w", err)
	}
	plain := connectErr.Config.TLSConfig == nil
	for _, f := range connectErr.Config.Fallbacks {
		plain = plain || f.TLSConfig == nil
	}
	attempts := attemptsOf(connectErr.Unwrap())
	lines := attemptCauses(attempts, given, plain)
	for i, a := range attemptsAfterCauses(attempts, lines) {
		if a < 0 || !connectTimedOut(attempts[a]) {
			continue
		}
		spent := a > 0 && connectTimedOut(attempts[a-1]) && attemptAddress(attempts[a-1].Error()) == attemptAddress(attempts[a].Error())
		lines[i] += timeout.text(connectErr.Config.ConnectTimeout, lines[i], spent)
	}
	msg := fmt.Sprintf("cannot connect to database %q as user %q:\n  %s",
		connectErr.Config.Database, connectErr.Config.User, strings.Join(lines, "\n  "))
	return &connectFailure{msg: msg, err: err}
}

// timeoutSource names the settings that gave the connect timeout of a
// connection (connectTimeoutSource): gave names them, and more says how to
// allow more time. The zero value names none.
type timeoutSource struct {
	gave, more string
}

// connectTimeoutSource returns the settings that gave timeout, the connect
// timeout that the settings of a connection hold, as the environment of the
// process tells them. The driver reads connect_timeout from
// PGCONNECT_TIMEOUT, and from the service that PGSERVICE names, which wins
// over the environment, and keeps no record of which one it took: without a
// service, the timeout is that of PGCONNECT_TIMEOUT; with one, it is that of
// the service when PGCONNECT_TIMEOUT is not set or holds another time, and
// either when they agree.
func connectTimeoutSource(timeout time.Duration) timeoutSource {
	service := os.Getenv("PGSERVICE")
	if service == "" {
		return timeoutSource{gave: "PGCONNECT_TIMEOUT", more: "allow more time with PGCONNECT_TIMEOUT"}
	}
	ofService := fmt.Sprintf("connect_timeout of service %q", service)
	inService := fmt.Sprintf("allow more time with connect_timeout in service %q", service)
	seconds, err := strconv.ParseInt(os.Getenv("PGCONNECT_TIMEOUT"), 10, 64)
	if err != nil || time.Duration(seconds)*time.Second != timeout {
		return timeoutSource{gave: ofService, more: inService}
	}
	return timeoutSource{gave: "PGCONNECT_TIMEOUT, or " + ofService + ", which wins over it,", more: inService + ", or with PGCONNECT_TIMEOUT if the service sets none"}
}

// connectTimedOut reports whether the connect timeout ended an attempt: the
// driver then gives the error of its context, whose deadline passed
// (guard.dial). Another timeout, such as that of the system for a TCP
// connect, gives an error that says "timeout" without it.
func connectTimedOut(attempt error) bool {
	return errors.Is(attempt, context.DeadlineExceeded)
}

// attemptAddress returns the address that the error of one attempt names,
// as the driver writes it: "address:port (host): ...", after the message
// that the driver may write before every attempt.
func attemptAddress(text string) string {
	end := strings.Index(text, "): ")
	start := strings.LastIndex(text[:max(end, 0)], " (")
	if end < 0 || start < 0 {
		return text
	}
	return text[:start]
}

// text returns what the line of an attempt that the connect timeout ended
// adds, for the attempt whose line is line: the phase that the driver names,
// with what to check for it, the time, and the settings. Before the
// connection is made, the driver says "dial error"; after it, as it waits
// for the start of the session, it names the step, such as "failed to
// receive message". spent is true for an attempt after one to the same
// address that the timeout ended, which had no time left. Without the
// settings, or a timeout, it returns "".
func (t timeoutSource) text(timeout time.Duration, line string, spent bool) string {
	switch {
	case t.gave == "" || timeout <= 0:
		return ""
	case spent:
		return fmt.Sprintf(": the attempts to this address share the %s that %s allows, and an earlier attempt to this address used them up, so this one had no time left",
			timeout, t.gave)
	}
	if strings.Contains(line, "): dial error: ") {
		return fmt.Sprintf(": the attempt to reach the server did not end within %s, the time that %s allows: "+
			"check that the server runs at this host and port, and that the network lets kortopi reach it, or %s", timeout, t.gave, t.more)
	}
	return fmt.Sprintf(": a connection was made, but the server did not finish the start of the session within %s, the time that %s allows: "+
		"check that this host and port are those of the server, that the server, or a connection pooler in front of it, is not too busy to take a new connection, "+
		"and that its authentication answers, or %s", timeout, t.gave, t.more)
}

// attemptsAfterCauses returns, for each line of attemptCauses, the index of
// the attempt whose text the line starts with, or -1.
func attemptsAfterCauses(attempts []error, lines []string) []int {
	out := make([]int, len(lines))
	for i, line := range lines {
		out[i] = slices.IndexFunc(attempts, func(a error) bool { return strings.HasPrefix(line, strings.ReplaceAll(a.Error(), "\n", " ")) })
	}
	return out
}

// attemptsOf returns the attempts of a connection that failed, each as an
// error of one attempt. The driver joins them, and may wrap the joined
// errors in a message of its own, such as for a host whose name it could not
// resolve: that message then stands before each attempt.
func attemptsOf(err error) []error {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var attempts []error
		for _, e := range joined.Unwrap() {
			attempts = append(attempts, attemptsOf(e)...)
		}
		return attempts
	}
	inner := errors.Unwrap(err)
	if inner == nil {
		return []error{err}
	}
	prefix, wrapped := strings.CutSuffix(err.Error(), inner.Error())
	attempts := attemptsOf(inner)
	if !wrapped || len(attempts) < 2 {
		return []error{err}
	}
	for i, a := range attempts {
		attempts[i] = &prefixedError{prefix: prefix, err: a}
	}
	return attempts
}

// prefixedError is an attempt with the message that the driver wrapped
// around all attempts.
type prefixedError struct {
	prefix string
	err    error
}

func (e *prefixedError) Error() string {
	return e.prefix + e.err.Error()
}

func (e *prefixedError) Unwrap() error {
	return e.err
}

// attemptCauses returns a line for each attempt that says why the
// connection failed. When plain is true, as with sslmode prefer or allow,
// whose settings allow an attempt without TLS, a refusal of TLS is left out
// if a later attempt to the same host failed for another reason: that
// attempt, the retry without TLS, gives the cause. With sslmode require,
// every refusal of TLS is a cause and stays. An attempt that says the same as
// an earlier one is left out. A refused password, when the settings held
// none for the host of the attempt, as given tells by the text of the
// attempt, gets missingPassword after it. An error message that did not come
// from PostgreSQL gets betweenAdvice after it (ADR-0070).
func attemptCauses(attempts []error, given func(attempt string) bool, plain bool) []string {
	var lines []string
	for i, a := range attempts {
		text := strings.ReplaceAll(a.Error(), "\n", " ")
		if plain && refusedTLS(text) && slices.ContainsFunc(attempts[i+1:], func(later error) bool {
			return !refusedTLS(later.Error()) && attemptHost(later.Error()) == attemptHost(text)
		}) {
			continue
		}
		var pgErr *pgconn.PgError
		if errors.As(a, &pgErr) && pgErr.Code == invalidPassword && !given(text) {
			text += ": " + missingPassword
		}
		if errors.As(a, &pgErr) && !fromPostgreSQL(pgErr) {
			text += ": " + betweenAdvice
		}
		if !slices.Contains(lines, text) {
			lines = append(lines, text)
		}
	}
	return lines
}

// refusedTLS reports whether the text of an attempt says that the server
// refused TLS.
func refusedTLS(text string) bool {
	return strings.HasSuffix(text, "tls error: server refused TLS connection")
}

// attemptHost returns the host that the error of one attempt names, as the
// driver writes it: "address:port (host): ...". The addresses of one host,
// such as ::1 and 127.0.0.1 of localhost, name the same host.
func attemptHost(text string) string {
	end := strings.Index(text, "): ")
	start := strings.LastIndex(text[:max(end, 0)], " (")
	if end < 0 || start < 0 {
		return text
	}
	return text[start+2 : end]
}

// connString returns the settings of o, sorted by their keywords, and the
// fields of the connection of o that are set as a connection string of
// keywords and values. pgx takes the other settings from the environment,
// and looks up the password for the first host, which kortopi replaces with
// the password of each host (hostPasswords). Of two values of a keyword, pgx
// takes the later: the fields come last, so that they override the
// settings, as they override the environment.
func (o Options) connString() string {
	fields := [...][2]string{
		{"host", o.Host},
		{"port", o.Port},
		{"user", o.User},
		{"dbname", o.Database},
	}
	var parts []string
	for _, keyword := range slices.Sorted(maps.Keys(o.settings)) {
		parts = append(parts, keywordValue(keyword, o.settings[keyword]))
	}
	for _, f := range fields {
		if f[1] != "" {
			parts = append(parts, keywordValue(f[0], f[1]))
		}
	}
	return strings.Join(parts, " ")
}

// keywordValue returns one setting of a connection string, with its value
// quoted.
func keywordValue(keyword, value string) string {
	return keyword + "='" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(value) + "'"
}

// ConnectConfig connects with cfg, in place of the fields of opts that name
// the database, and starts the transaction of the plan or the apply. Unlike
// Connect, it reads no environment variable, so tests use it.
//
// An interrupt cancels ctx. The session then asks the server to cancel the
// statement that runs, and its Close waits a short time for the server to
// confirm that the work of the session ended (ADR-0043). The connection
// notices a server that no longer answers by its keepalive.
func ConnectConfig(ctx context.Context, cfg *pgx.ConnConfig, opts Options) (*Session, error) {
	if opts.Apply && opts.Export {
		return nil, errors.New("a session is for an apply or for an export, not for both")
	}
	if opts.LockTimeout < 0 {
		return nil, errors.New("the lock timeout is negative")
	}
	config := cfg.Copy()
	cfg = cfg.Copy()
	// Describe each query in an unnamed statement, so the session prepares
	// no statement that outlives a query. That takes two round trips, which
	// only a transaction keeps on one server connection behind a connection
	// pooler: a statement outside a transaction takes one (queryOutside).
	cfg.DefaultQueryExecMode = pgx.QueryExecModeDescribeExec
	if _, ok := cfg.RuntimeParams["application_name"]; !ok {
		cfg.RuntimeParams["application_name"] = applicationName
	}
	g := &guard{wait: cmp.Or(opts.cancelWait, cancelWait), pinned: opts.pinned, crash: opts.Crash}
	var err error
	if g.keepAlive, err = keepAliveConfig(cfg.RuntimeParams); err != nil {
		return nil, err
	}
	// The dialer of the settings is the default one of the driver, with
	// connect_timeout; guard.dial dials as it does.
	cfg.DialFunc = g.dial(cfg.ConnectTimeout)
	cfg.BuildContextWatcherHandler = g.handler
	// The session keeps the error message that came last before its
	// connection was lost, which the driver does not return (ADR-0071).
	cfg.BuildFrontend = g.frontend()
	notes, ownNotes := opts.notes, opts.notes == nil
	if ownNotes {
		notes = &serverNotes{w: opts.Notes}
	}
	cfg.OnNotice = notes.receive
	// given tells whether the attempt of an error had a password: with the
	// passwords of the hosts, that of its host.
	given := func(string) bool { return cfg.Password != "" }
	var attempts *hostAttempts
	connectCtx := ctx
	if opts.passwords != nil {
		attempts = opts.passwords.attempts(cfg)
		given = attempts.given
		connectCtx = attemptsContext(ctx, attempts)
	}
	// The line of a start of the session that waits runs from the first
	// connection that the dialer makes (waitLine.start).
	lines := waitLines{w: opts.Wait, after: cmp.Or(opts.answerWait, answerWait), database: cfg.Database, crash: opts.Crash}
	work := (&Session{apply: opts.Apply, export: opts.Export, newest: opts.newest}).of()
	login := lines.line(ctx, "answer the start of the session of "+work, pooledLoginWait)
	g.dialed = login.start
	var openBy time.Time
	if opts.opening > 0 {
		openBy = time.Now().Add(opts.opening)
	}
	conn, err := pgx.ConnectConfig(connectCtx, cfg)
	login.stop()
	if attempts != nil {
		attempts.finish()
	}
	if err != nil {
		return nil, connectError(err, given, opts.timeout)
	}
	if attempts != nil {
		// The second session of an apply reaches the server of this one, and
		// authenticates as this one did (ADR-0048).
		config.Password = attempts.connected()
	}
	s := &Session{
		conn: conn, dir: opts.Dir, notes: notes, ownNotes: ownNotes, tables: make(map[declaration.TableName]*tableMeta), major: serverMajor(conn),
		apply: opts.Apply, export: opts.Export, newest: opts.newest, loaded: make(map[declaration.TableName]*loadedTable),
		lockTimeout: opts.LockTimeout, guard: g, application: cfg.RuntimeParams["application_name"],
		config: config, giveUp: opts.GiveUp, crash: opts.Crash, lines: lines, openBy: openBy, opening: opts.opening,
	}
	s.watchInterrupt(ctx, opts.GiveUp)
	if err := s.begin(ctx, opts.Wait); err != nil {
		// A connection that was lost says so, an error message that did not
		// come from PostgreSQL says so, and so does a statement that the
		// session did not send after an interrupt (unsentAfterInterrupt),
		// before the line of a session whose end the server did not confirm
		// joins the error.
		err = unsentAfterInterrupt(ctx, fromBetween(s.lost(ctx, err)))
		// Close rolls back what began, with a context of its own, also after
		// an interrupt, and says when the server did not confirm the end of
		// the session.
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
		defer cancel()
		var notEnded *dialect.NotEndedError
		if closeErr := s.Close(closeCtx); errors.As(closeErr, &notEnded) {
			return nil, errors.Join(err, notEnded)
		}
		return nil, err
	}
	return s, nil
}

// of names what a session is for in the lines of its waits, after "the
// session of" or "the transaction of": a plan, an apply, or an export, or
// the check after the deletions of an apply, for its second session.
func (s *Session) of() string {
	if s.newest {
		return "the check after the deletions"
	}
	return "the " + s.work()
}

// lockKey is the key of the advisory lock that keeps two applies on one
// database apart: the bytes of "kortopi" in ASCII. It is a lock of the
// server, not an object in the database (ADR-0010).
const lockKey = 0x6b6f72746f7069

// begin starts the transaction and pins the settings of the session inside
// it, as SET LOCAL does.
//
// In an apply, the message that begins the transaction reads the settings
// of the session first, which the writes and the commit use (beginTx). The
// first query of the transaction then tries to take the advisory lock of
// kortopi, for the transaction only, so that its end releases the lock, also
// through a connection pooler. When another apply holds the lock, begin
// rolls back, writes one line to wait, waits in a short transaction of its
// own until the other apply ends, and starts again, with a read of its own.
// The snapshot of REPEATABLE READ is taken by that first query, a moment
// before the lock: an apply that commits in that moment makes the writes of
// this apply fail with ErrConflict instead of overwriting its rows.
//
// Each transaction of the session, the wait included, starts with the
// lock_timeout of --lock-timeout, when it is given (beginSQL). On an error,
// the transaction that began is s.tx, which Close rolls back with a context
// of its own: a rollback with a context that an interrupt cancelled would
// break the connection instead.
func (s *Session) begin(ctx context.Context, wait io.Writer) error {
	waited := false
	for {
		tx, err := s.beginWaiting(ctx, "the transaction of "+s.of(), s.beginSQL(s.export || s.newest, s.apply), s.apply)
		if err != nil {
			return fmt.Errorf("begin the transaction of the %s: %w", s.work(), err)
		}
		if !s.apply {
			break
		}
		var locked bool
		var database string
		err = tx.QueryRow(ctx, `SELECT pg_catalog.pg_try_advisory_xact_lock($1), pg_catalog.current_database()::pg_catalog.text,
			pg_catalog.pg_backend_pid(), pg_catalog.transaction_timestamp()`, int64(lockKey)).Scan(&locked, &database, &s.pid, &s.xactStart)
		if err != nil {
			return fmt.Errorf("take the lock of kortopi: %w", err)
		}
		if locked {
			break
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("take the lock of kortopi: %w", err)
		}
		if err := tx.Rollback(ctx); err != nil {
			return fmt.Errorf("take the lock of kortopi: %w", err)
		}
		// The transaction has ended, and so has its process ID.
		s.pid, s.xactStart = 0, time.Time{}
		if !waited && wait != nil {
			_, _ = fmt.Fprintf(wait, "kortopi: waiting for another apply on database %q to finish\n", database)
		}
		waited = true
		if err := s.waitForLock(ctx, database); err != nil {
			return err
		}
	}

	names := make([]string, len(settings))
	values := make([]string, len(settings))
	for i, setting := range settings {
		names[i], values[i] = setting[0], setting[1]
	}
	_, err := s.tx.Exec(ctx, `SELECT pg_catalog.set_config(s.name, s.value, true)
		FROM ROWS FROM (pg_catalog.unnest($1::pg_catalog.text[]), pg_catalog.unnest($2::pg_catalog.text[])) AS s(name, value)`, names, values)
	if err != nil {
		return fmt.Errorf("set the settings of the session: %w", err)
	}
	if err := s.tx.QueryRow(ctx, `SELECT CURRENT_USER::pg_catalog.text, pg_catalog.current_database()::pg_catalog.text, pg_catalog.pg_backend_pid(),
		pg_catalog.transaction_timestamp()`).Scan(&s.role, &s.databaseName, &s.pid, &s.xactStart); err != nil {
		return fmt.Errorf("read the role of the session: %w", err)
	}
	if s.apply {
		return s.readStart(ctx)
	}
	return nil
}

// unsentError is the error of the begin of a transaction that found its
// context done before it sent its statements: the error of the context, and
// safe to retry, as the driver says of a statement that it refuses under
// such a context. The context is that of the run, which an interrupt
// cancels (cancelledBefore), or, for the second session of an apply, the
// bound of its opening, which can pass after the connection, just before
// the begin: the start of the transaction was then not sent, as the error
// of the opening says (beginWaiting).
type unsentError struct {
	err error
}

func (e *unsentError) Error() string { return e.err.Error() }

func (e *unsentError) Unwrap() error { return e.err }

// SafeToRetry reports that the begin sent nothing.
func (e *unsentError) SafeToRetry() bool { return true }

// beginTx begins a transaction with the statements of begin, which commits
// with COMMIT, and makes it s.tx. The process ID of the server is not known
// in it yet. With a context that is done, as an interrupt or the bound of
// an opening leaves it, it sends nothing (unsentError): pgx breaks the
// connection when a begin fails without an answer.
//
// With read, for the transaction of an apply, the transaction begins in two
// messages. The first, of kortopi, begins it and reads the settings of the
// session (beginReading), and the second, of the driver, sets the mode of
// the transaction, as begin gives it with SET TRANSACTION, and makes the
// transaction of the driver, which commits with the statements that set
// those settings again and commit (commitSQL). The driver takes the
// statements of the commit as its transaction begins, so it begins after
// the read (ADR-0074).
//
// The answer to each message that begins the transaction must end with a
// transaction in progress (inTransaction).
func (s *Session) beginTx(ctx context.Context, begin string, read bool) (pgx.Tx, error) {
	// The process ID of the transaction before is no longer the session's,
	// whether this one begins or not: behind a connection pooler in
	// transaction mode, that process may serve another client by now.
	s.pid, s.xactStart = 0, time.Time{}
	if err := ctx.Err(); err != nil {
		return nil, &unsentError{err: err}
	}
	commit := ""
	if read {
		var err error
		if commit, err = s.readSessionSettings(ctx); err != nil {
			return nil, err
		}
		// The transaction has begun, and holds nothing yet: the connection
		// ends it as Close closes the connection. The driver would break
		// the connection at a done context instead, and Close could not tell
		// that the server ended the session.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	tx, err := s.conn.BeginTx(ctx, pgx.TxOptions{BeginQuery: begin, CommitQuery: commit})
	if err != nil {
		return nil, err
	}
	first := "BEGIN"
	if read {
		first = "SET TRANSACTION"
	}
	if err := s.inTransaction(first); err != nil {
		// The transaction of the driver is not s.tx, so Close sends no
		// rollback, which would only warn, and closes the connection, which
		// ends any transaction that the session began.
		return nil, err
	}
	s.tx = tx
	return tx, nil
}

// inTransaction returns an error when the last answer of the server, to the
// message that began the transaction of the session, whose first statement
// is first, BEGIN or SET TRANSACTION, did not end with a transaction in
// progress (ADR-0074). PostgreSQL ends its answer to BEGIN with one, and to
// SET TRANSACTION within a transaction. Outside one, SET TRANSACTION only
// warns, and with SET LOCAL after it in the message, nothing warns, as the
// two run in the transaction of the message alone. So the second message
// of the begin of an apply would succeed on a server connection that did
// not run the first: the driver would then hold a transaction that the
// server lacks, and the lock of kortopi would last for one statement.
func (s *Session) inTransaction(first string) error {
	if s.conn.PgConn().TxStatus() == 'T' {
		return nil
	}
	const advice = "run kortopi on a connection that does not go through it"
	if first == "BEGIN" {
		return errors.New("the answer to BEGIN reported no transaction in progress, which PostgreSQL never does after BEGIN: " +
			"something between kortopi and the server, such as a connection pooler, may have changed it: look at that thing, or " + advice)
	}
	return errors.New("the answer to SET TRANSACTION reported no transaction in progress, so the server connection that answered it did not run the BEGIN before it: " +
		"something between kortopi and the server, such as a connection pooler, may have sent the two to different server connections: " +
		"check that it keeps a server connection with one client until the transaction ends, or " + advice)
}

// errOpeningBound is the cause of the context of the start of the first
// transaction of the second session of an apply when the bound of its
// opening ends it (beginWaiting).
var errOpeningBound = errors.New("the opening of the second session of the check after the deletions reached its bound")

// openingError is the error of the start of the first transaction of the
// second session of an apply: bound is the bound of its opening when that
// ended the start, and zero when the start failed otherwise. unsent is true
// when the start was not sent, as when the connection used the whole bound.
type openingError struct {
	err    error
	bound  time.Duration
	unsent bool
}

func (e *openingError) Error() string {
	return e.err.Error()
}

func (e *openingError) Unwrap() error {
	return e.err
}

// beginWaiting begins a transaction, which the lines of the session call
// what, with beginTx, and says once when its start has had no answer for a
// while: behind a connection pooler in transaction mode, the start of a
// transaction waits for a server connection of the pool (waitLine). In an
// apply, the start is the first statement of the session, which also reads
// the settings of the session (read).
//
// The first transaction of the second session of an apply starts within the
// bound of the opening of the session, which its connection used a part of
// (Options.opening): the bound ends the wait with the deadline of the
// connection at once, and does not first send a cancel request and wait for
// it to end the wait, as an interrupt does: the start of a transaction has
// no work on the server to cancel, and a connection pooler does not pass on
// the cancel request of a client that waits for a server connection, so the
// wait would last until the deadline that follows the request. An
// interrupt ends the wait as it ends any (ADR-0043).
func (s *Session) beginWaiting(ctx context.Context, what, begin string, read bool) (pgx.Tx, error) {
	defer s.lines.waitFor(ctx, "answer the start of "+what)()
	if s.openBy.IsZero() {
		return s.beginTx(ctx, begin, read)
	}
	bounded, cancel := context.WithDeadlineCause(ctx, s.openBy, errOpeningBound)
	defer cancel()
	s.openBy = time.Time{}
	// The connection can use the whole bound. The start is then not sent:
	// the bound passed before the begin (late), or it passes just after,
	// before beginTx checks the context, whose error then says that it is
	// safe to retry (unsentError), or before the driver sends the start, and
	// the driver says the same. Each way, the error of the opening says that
	// the connection took the whole bound, and not that the start had no
	// answer.
	late := bounded.Err() != nil
	tx, err := s.beginTx(bounded, begin, read)
	if err != nil && ctx.Err() == nil {
		opening := &openingError{err: err, unsent: late || pgconn.SafeToRetry(err)}
		if errors.Is(context.Cause(bounded), errOpeningBound) {
			opening.bound = s.opening
		}
		return nil, opening
	}
	return tx, err
}

// beginSQL returns the statements that begin a transaction of the session:
// at the isolation level REPEATABLE READ, or READ COMMITTED for the second
// session of an apply, which reads the newest catalogs (ADR-0048), and READ
// ONLY when readOnly is true, with the lock_timeout of --lock-timeout, local
// to the transaction (ADR-0044). Both go in one message, as pgx sends a
// begin. SET takes no snapshot, so the snapshot of REPEATABLE READ is still
// taken by the first query of the transaction.
//
// When begun is true, the transaction has begun already, in the message
// that read the settings of the session (beginReading), and the statements
// set its mode with SET TRANSACTION, which PostgreSQL takes until the first
// query of the transaction takes its snapshot.
func (s *Session) beginSQL(readOnly, begun bool) string {
	sql, level := "BEGIN", "REPEATABLE READ"
	if begun {
		sql = "SET TRANSACTION"
	}
	if s.newest {
		level = "READ COMMITTED"
	}
	sql += " ISOLATION LEVEL " + level
	if readOnly {
		sql += " READ ONLY"
	}
	return sql + s.lockTimeoutSQL()
}

// lockTimeoutSQL returns the statement that sets lock_timeout to the value of
// --lock-timeout for the rest of the transaction, after a semicolon, or
// nothing without the flag. The value is a whole number of milliseconds, the
// unit of the setting.
func (s *Session) lockTimeoutSQL() string {
	if s.lockTimeout <= 0 {
		return ""
	}
	return "; SET LOCAL lock_timeout = " + strconv.FormatInt(max(s.lockTimeout.Milliseconds(), 1), 10)
}

// waitForLock waits until the apply that holds the lock of kortopi ends, in
// a transaction of its own that takes the lock and lets it go at once.
func (s *Session) waitForLock(ctx context.Context, database string) error {
	tx, err := s.beginWaiting(ctx, "the transaction that waits for another apply", "BEGIN"+s.lockTimeoutSQL(), false)
	if err != nil {
		return fmt.Errorf("wait for another apply on database %q: %w", database, err)
	}
	if err := tx.QueryRow(ctx, "SELECT pg_catalog.pg_backend_pid(), pg_catalog.transaction_timestamp()").Scan(&s.pid, &s.xactStart); err != nil {
		return fmt.Errorf("wait for another apply on database %q: %w", database, err)
	}
	if _, err := tx.Exec(ctx, "SELECT pg_catalog.pg_advisory_xact_lock($1)", int64(lockKey)); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("wait for another apply on database %q: %w", database, err)
		}
		return s.waitForLockError(database, err)
	}
	s.waitEnding = true
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("wait for another apply on database %q: %w", database, err)
	}
	s.waitEnding = false
	s.pid, s.xactStart = 0, time.Time{}
	return nil
}

// readStart reads, in one batch, session_replication_role, track_counts,
// which PrepareWrites checks, and the counts that the database keeps of the
// rows that the connection deleted, updated, and inserted, which the check
// of the counts of the apply takes from those at its end (ADR-0084): they
// hold what the connection counted before the transaction and has not
// reported to the statistics of the server yet. The transaction has written
// nothing then, and has created no temporary table, whose creation fires the
// event triggers on DDL commands.
//
// It returns an error when session_replication_role is not origin. A
// superuser can set it to replica or local, and then the triggers of
// foreign keys do not fire, so an apply could commit rows that break its
// foreign keys. kortopi reads the setting, and does not change it.
func (s *Session) readStart(ctx context.Context) error {
	b := &pgx.Batch{}
	b.Queue("SELECT pg_catalog.current_setting('session_replication_role')")
	b.Queue(trackCountsSQL)
	b.Queue(writtenSQL)
	br := s.tx.SendBatch(ctx, b)
	defer func() { _ = br.Close() }()
	var role string
	if err := br.QueryRow().Scan(&role); err != nil {
		return fmt.Errorf("read session_replication_role: %w", err)
	}
	if err := br.QueryRow().Scan(&s.trackCounts); err != nil {
		return fmt.Errorf("read track_counts: %w", err)
	}
	rows, err := br.Query()
	if err != nil {
		return fmt.Errorf("%s: %w", writtenWhat, err)
	}
	if s.writtenStart, err = scanWritten(rows); err != nil {
		return err
	}
	if err := br.Close(); err != nil {
		return fmt.Errorf("%s: %w", writtenWhat, err)
	}
	if role != "origin" {
		return fmt.Errorf("an apply needs session_replication_role = origin, but the session has %q: "+
			"the triggers of foreign keys do not fire then, and the apply could commit rows that break them: "+
			"apply in a session that leaves session_replication_role at origin", role)
	}
	return nil
}

// DatabaseName returns the name of the database of the session, as
// current_database() gives it when the session begins: the name only, with
// no host, user, or password, for the header of a script.
func (s *Session) DatabaseName() string {
	return s.databaseName
}

// work returns what the session is for, plan, apply, or export, for
// messages, or check for the second session of an apply, which reads the
// catalogs for the check after the deletions.
func (s *Session) work() string {
	switch {
	case s.apply:
		return "apply"
	case s.export:
		return "export"
	case s.newest:
		return "check"
	}
	return "plan"
}

// needs returns "a plan", "an apply", or "an export", for messages that say
// what the session needs.
func (s *Session) needs() string {
	if s.apply || s.export {
		return "an " + s.work()
	}
	return "a plan"
}

// Close rolls the transaction back, unless Commit made it lasting, and
// closes the connection. Every temporary table of the session disappears
// with it, and so does the lock of an apply.
//
// After an interrupt, the server has been asked to cancel the statement that
// ran, and Close waits for the rollback until guard.wait after the interrupt
// at most, or until the second interrupt, after which it gives the driver
// up to cancelSendWait to send its cancel request. When the server answered
// and the rollback came back, the work of the session has ended and its
// locks are gone, and the server ends the session as the connection closes.
// Otherwise
// the statement may still run on the server, and Close returns a
// *dialect.NotEndedError that says how to find and end it; a session whose
// commit was sent never does, because its outcome is the error of Commit.
//
// Without an interrupt, a connection that has closed while the transaction
// was open, or that closes as the rollback gets no answer, leaves the session
// to the server: Close returns a *dialect.NotEndedError too, after the other
// errors of the close, unless PostgreSQL said that the session ended
// (sessionEnded), or the driver closed the connection after an error of
// kortopi's own side, while the server sent rows (localError). Something
// between kortopi and the server, as a connection pooler at its limit on the
// time of a query, can close the server connection with no cancel request,
// and the statement then runs on, with its locks, until it ends (ADR-0075).
//
// An apply whose check after the deletions was interrupted while its second
// session read the catalogs closes that session after its own, each with a
// wait of its own, and names the second session in a line of its own after
// its own (ADR-0048).
//
// The session that made the notes of the run writes the last of them, how
// many warnings the run did not show (serverNotes.finish).
func (s *Session) Close(ctx context.Context) error {
	err := s.closeOwn(ctx)
	check := s.newestNotEnded
	if s.peek != nil {
		check = s.peek.Close(ctx)
		s.peek = nil
	}
	if s.ownNotes {
		s.notes.finish()
	}
	return joinNotEnded(err, check)
}

// closeOwn rolls back and closes the connection of the session itself, as
// Close says.
func (s *Session) closeOwn(ctx context.Context) error {
	if s.closed {
		return nil
	}
	s.closed = true
	if s.reading != nil {
		<-s.reading
		s.reading = nil
	}
	interrupted, endBy := s.interrupted()
	if interrupted && s.waitFromClose {
		// The connection was idle while another session of the run waited
		// for the server after the interrupt: the wait of this one starts
		// now.
		endBy = time.Now().Add(s.guard.wait)
	}
	if interrupted {
		// The rollback waits until endBy, and a done context ends the wait
		// at once, without a cancel request. The second interrupt ends it
		// too, with the deadline that it sets on the connection.
		s.guard.noCancel.Store(true)
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, endBy)
		defer cancel()
	}
	answered := !s.conn.IsClosed()
	// The driver keeps the status of the transaction that the last answer of
	// the server gave, also after the connection closed: a transaction had
	// begun on the server unless it is idle.
	began := s.conn.PgConn().TxStatus() != 'I'
	var errs []error
	if s.tx != nil {
		var pgErr *pgconn.PgError
		switch err := s.tx.Rollback(ctx); {
		case err == nil, errors.Is(err, pgx.ErrTxClosed):
		case errors.As(err, &pgErr) && fromPostgreSQL(pgErr):
			// The server answered: its work has ended.
			errs = append(errs, fmt.Errorf("roll back the transaction of the %s: %w", s.work(), err))
		default:
			// An error message that did not come from PostgreSQL, as of a
			// connection pooler, does not say that the work of the server
			// ended (ADR-0070), nor does a connection that was lost
			// (ADR-0071).
			answered = false
			errs = append(errs, fromBetween(s.lost(ctx, fmt.Errorf("roll back the transaction of the %s: %w", s.work(), err))))
		}
	}
	if err := s.conn.Close(ctx); err != nil {
		errs = append(errs, fmt.Errorf("close the connection: %w", err))
	}
	if interrupted && !s.commitSent && s.gaveUp() {
		// The second interrupt does not keep the cancel request from going
		// out: the driver sends one in the background as it gives the
		// connection up, and the process of kortopi may end right after
		// Close, so Close lets it go out first. A commit is never cancelled.
		timer := time.NewTimer(cancelSendWait)
		select {
		case <-s.conn.PgConn().CleanupDone():
		case <-timer.C:
		}
		timer.Stop()
	}
	if s.stopWatch != nil {
		s.stopWatch()
		close(s.interrupt.closed)
	}
	switch {
	case s.commitSent || answered:
	case interrupted:
		return s.notEnded(began)
	case began && !s.localClose && !s.readEnded && !s.guard.serverEnded():
		// The connection closed with a transaction open, with no word of
		// PostgreSQL that the session ended (ADR-0075).
		return errors.Join(append(errs, s.goneOn())...)
	}
	return errors.Join(errs...)
}

// ErrTemporaryTables is the error of a session that cannot create temporary
// tables. A plan loads the declared rows into temporary tables, so it needs a
// session that can write, on the primary, with the TEMPORARY privilege on the
// database (ADR-0016), and so does an apply.
var ErrTemporaryTables = errors.New("a plan needs a session that can write, on the primary, with the TEMPORARY privilege on the database")

// temporaryTablesError is ErrTemporaryTables with the database, the reason,
// and what the session is for.
type temporaryTablesError struct {
	msg string
}

func (e *temporaryTablesError) Error() string {
	return e.msg
}

// Is makes the error match ErrTemporaryTables.
func (e *temporaryTablesError) Is(target error) bool {
	return target == ErrTemporaryTables
}

// checkTemporary returns ErrTemporaryTables, with the reason, when the
// session cannot create temporary tables. It asks the database once.
func (s *Session) checkTemporary(ctx context.Context) error {
	if s.tempChecked {
		return s.tempErr
	}
	var readOnly, standby, privileged bool
	err := s.tx.QueryRow(ctx, `SELECT
			pg_catalog.current_setting('transaction_read_only') = 'on',
			pg_catalog.pg_is_in_recovery(),
			pg_catalog.has_database_privilege(pg_catalog.current_database(), 'TEMPORARY'),
			pg_catalog.current_database()::pg_catalog.text,
			CURRENT_USER::pg_catalog.text`).Scan(&readOnly, &standby, &privileged, &s.databaseName, &s.role)
	if err != nil {
		return fmt.Errorf("check whether the session can create temporary tables: %w", err)
	}
	s.tempChecked = true
	switch {
	case standby:
		s.tempErr = s.temporaryError("the server is a standby")
	case readOnly:
		s.tempErr = s.temporaryError("the transaction is read-only")
	case !privileged:
		s.tempErr = s.temporaryError("the role lacks the TEMPORARY privilege on the database")
	}
	return s.tempErr
}

// temporaryError returns ErrTemporaryTables with the database and the reason.
func (s *Session) temporaryError(reason string) error {
	return &temporaryTablesError{msg: fmt.Sprintf("cannot create temporary tables in database %q, because %s: "+
		"%s needs a session that can write, on the primary, with the TEMPORARY privilege on the database",
		s.databaseName, reason, s.needs())}
}

// serverMajor returns the major version of the server that conn reached, as
// the server reports it when the connection starts, or 0 when it cannot be
// read.
func serverMajor(conn *pgx.Conn) int {
	version := conn.PgConn().ParameterStatus("server_version")
	end := strings.IndexFunc(version, func(r rune) bool { return r < '0' || r > '9' })
	if end < 0 {
		end = len(version)
	}
	n, err := strconv.Atoi(version[:end])
	if err != nil {
		return 0
	}
	return n
}
