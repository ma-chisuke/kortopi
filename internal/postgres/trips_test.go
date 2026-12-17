package postgres

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
)

// tripGuard is a tracer of the driver that a test gives the configuration
// of a connection (guardTrips), and that reports each round trip of a
// statement in two round trips that a session sends while no transaction is
// open on the server. TestStatementsOutsideATransaction reads the source;
// the guard reads what the connection sends and gets, so it also finds a
// statement in a transaction of the driver that the server no longer has, a
// helper that takes the connection, and what queryOutside sends (ADR-0072).
// The binary has none: a configuration gets it in the tests alone.
type tripGuard struct {
	report func(string)
	// outside, when it is not nil, gets each statement that a session sends
	// while no transaction is open on the server, whole.
	outside func(string)
}

// guardTrips gives cfg a tripGuard that fails t on each round trip that it
// reports, and, as t ends, on each statement that a session sent while no
// transaction was open and that names an operator that the search path
// finds (unqualifiedOperators): such a statement runs in the settings of
// the session, which kortopi does not pin there (ADR-0055). The check runs
// as t ends, so that the parser, which takes up to a second to start, does
// not slow a read that a test times.
func guardTrips(t *testing.T, cfg *pgx.ConnConfig) {
	t.Helper()
	var mu sync.Mutex
	outside := make(map[string]bool)
	cfg.Tracer = tripGuard{
		report: func(trip string) {
			t.Errorf("a session sent %s: send a statement outside a transaction in one round trip (queryOutside, ADR-0072)", trip)
		},
		outside: func(sql string) {
			mu.Lock()
			defer mu.Unlock()
			outside[sql] = true
		},
	}
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		for _, sql := range slices.Sorted(maps.Keys(outside)) {
			switch found, err := unqualifiedOperators(sql); {
			case err != nil:
				t.Errorf("the guard could not parse a statement that a session sent outside a transaction: %v: %s", err, shortQuery(sql))
			case len(found) > 0:
				t.Errorf("a session sent outside a transaction a statement whose operators the search path of the session finds, %s: "+
					"write each as OPERATOR(pg_catalog.op) (ADR-0055): %s", strings.Join(found, ", "), shortQuery(sql))
			}
		}
	})
}

// TraceQueryStart and TraceQueryEnd make tripGuard a pgx.QueryTracer, which
// a configuration takes; they do nothing.
func (tripGuard) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (tripGuard) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TraceConnectStart makes tripGuard a pgx.ConnectTracer; it does nothing.
func (tripGuard) TraceConnectStart(ctx context.Context, _ pgx.TraceConnectStartData) context.Context {
	return ctx
}

// TraceConnectEnd starts to watch the messages of a connection of a session,
// whose queries the driver describes in a round trip of their own
// (ConnectConfig), before the session sends its first statement. Another
// connection of the test is not watched.
func (g tripGuard) TraceConnectEnd(_ context.Context, data pgx.TraceConnectEndData) {
	if data.Err != nil || data.Conn == nil || data.Conn.Config().DefaultQueryExecMode != pgx.QueryExecModeDescribeExec {
		return
	}
	watch := &tripWatch{report: g.report, outside: g.outside, status: data.Conn.PgConn().TxStatus()}
	data.Conn.PgConn().Frontend().Trace(watch, pgproto3.TracerOptions{SuppressTimestamps: true})
}

// tripWatch reads the trace of the messages of a connection, one message in
// each Write, and follows the extended messages that the client sends from
// one Sync to the next: a round trip. One that begins while the server is
// idle outside a transaction, as the last ReadyForQuery said, must run what
// it parses: one that parses or describes a statement and runs none, or that
// binds a statement that an earlier round trip parsed, is half of a
// statement in two round trips, which something between kortopi and the
// server can break by handing the server connection over between them.
//
// It also hands outside each statement that the client sends while the
// server is idle outside a transaction: the Parse of such a round trip, and
// a simple query.
type tripWatch struct {
	report  func(string)
	outside func(string)

	mu     sync.Mutex
	status byte
	trip   roundTrip
}

// roundTrip is what a round trip of extended messages has sent so far.
type roundTrip struct {
	open, idle                         bool
	parsed, described, executed, bound bool
	// query is the statement of its Parse, or of the last Parse before it.
	query string
}

func (w *tripWatch) Write(p []byte) (int, error) {
	sender, rest, _ := strings.Cut(strings.TrimSuffix(string(p), "\n"), "\t")
	kind, rest, _ := strings.Cut(rest, "\t")
	_, detail, _ := strings.Cut(rest, "\t")
	w.mu.Lock()
	defer w.mu.Unlock()
	if sender == "B" {
		if kind == "ReadyForQuery" {
			if s := strings.TrimSpace(detail); s != "" {
				w.status = s[0]
			}
		}
		return len(p), nil
	}
	switch kind {
	case "Parse", "Bind", "Describe", "Execute", "Close":
		if !w.trip.open {
			w.trip = roundTrip{open: true, idle: w.status == 'I', query: w.trip.query}
		}
	}
	switch kind {
	case "Parse":
		w.trip.parsed = true
		w.trip.query = parsedQuery(detail)
		if w.trip.idle && w.outside != nil {
			w.outside(parsedStatement(detail))
		}
	case "Query":
		if w.status == 'I' && w.outside != nil {
			w.outside(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(detail), `"`), `"`))
		}
	case "Bind":
		w.trip.bound = w.trip.bound || !w.trip.parsed
	case "Describe":
		w.trip.described = true
	case "Execute":
		w.trip.executed = true
	case "Sync":
		trip := w.trip
		w.trip = roundTrip{query: trip.query}
		switch {
		case !trip.open || !trip.idle:
		case (trip.parsed || trip.described) && !trip.executed:
			w.report("a round trip that describes a statement and runs none while no transaction is open, the first of two: " + trip.query)
		case trip.bound:
			w.report("a round trip that runs a statement that an earlier round trip parsed while no transaction is open, the second of two: " + trip.query)
		}
	}
	return len(p), nil
}

// parsedQuery returns the statement of the trace of a Parse
// (parsedStatement), on one line, and cut after 120 bytes.
func parsedQuery(detail string) string {
	return shortQuery(parsedStatement(detail))
}

// parsedStatement returns the statement of the trace of a Parse, whose
// detail is its name and its statement, each in double quotes, and the types
// of its parameters: the name has no quote.
func parsedStatement(detail string) string {
	query := strings.TrimSpace(detail)
	_, rest, _ := strings.Cut(strings.TrimPrefix(query, `"`), `" "`)
	if end := strings.LastIndex(rest, `" `); end >= 0 {
		query = rest[:end]
	}
	return query
}

// shortQuery returns the statement sql on one line, and cut after 120
// bytes.
func shortQuery(sql string) string {
	query := strings.Join(strings.Fields(sql), " ")
	if len(query) > 120 {
		query = query[:120] + "..."
	}
	return query
}

// The guard takes each round trip by what it sends while no transaction is
// open: a query in one round trip, as queryOutside sends one, passes, and so
// does a query in two round trips in a transaction; the two round trips of a
// query outside one fail, also in a transaction of the driver after
// something between kortopi and the server answered that no transaction is
// open. It hands on each statement sent while no transaction is open, whole,
// for the check of its operators, and none sent in a transaction.
func TestTripWatch(t *testing.T) {
	t.Parallel()

	const (
		idle      = "B\tReadyForQuery\t5\t I\n"
		inTx      = "B\tReadyForQuery\t5\t T\n"
		parse     = "F\tParse\t30\t \"\" \"SELECT $1::pg_catalog.int8\" 0\n"
		bind      = "F\tBind\t20\t \"\" \"\" 0 1 '1' 1 1\n"
		describeS = "F\tDescribe\t6\t S \"\"\n"
		describeP = "F\tDescribe\t6\t P \"\"\n"
		execute   = "F\tExecute\t9\t \"\" 0\n"
		sync      = "F\tSync\t4\n"
		simple    = "F\tQuery\t10\t \"BEGIN\"\n"
		parsed    = "B\tParseComplete\t4\n"
	)
	// trace is the messages of a trace, one in each Write.
	trace := func(messages ...string) []string { return messages }
	describeOnly := trace(parse, describeS, sync, parsed)
	runOnly := trace(bind, describeP, execute, sync)
	firstOfTwo, secondOfTwo := "the first of two", "the second of two"
	query, begin := "SELECT $1::pg_catalog.int8", "BEGIN"
	tests := []struct {
		name    string
		trace   []string
		want    []string
		outside []string
	}{
		{"one round trip outside a transaction", trace(idle, parse, bind, describeP, execute, sync, parsed, idle), nil, []string{query}},
		{"two round trips in a transaction", slices.Concat(trace(idle, simple, inTx), describeOnly, trace(inTx), runOnly, trace(inTx)), nil, []string{begin}},
		{"a simple query outside a transaction", trace(idle, simple, idle), nil, []string{begin}},
		{
			"two round trips outside a transaction",
			slices.Concat(trace(idle), describeOnly, trace(idle), runOnly, trace(idle)), []string{firstOfTwo, secondOfTwo}, []string{query},
		},
		{
			"two round trips in a transaction that the server no longer has",
			slices.Concat(trace(inTx), describeOnly, trace(idle), runOnly, trace(idle)), []string{secondOfTwo}, nil,
		},
	}
	for _, tt := range tests {
		var got, outside []string
		w := &tripWatch{report: func(trip string) { got = append(got, trip) }, outside: func(sql string) { outside = append(outside, sql) }}
		for _, m := range tt.trace {
			if _, err := w.Write([]byte(m)); err != nil {
				t.Fatal(err)
			}
		}
		if !slices.Equal(outside, tt.outside) {
			t.Errorf("%s: the guard handed on %q as statements outside a transaction, want %q", tt.name, outside, tt.outside)
		}
		if len(got) != len(tt.want) {
			t.Errorf("%s: the guard reported %q, want %d round trips", tt.name, got, len(tt.want))
			continue
		}
		for i, want := range tt.want {
			if !strings.Contains(got[i], want) || !strings.HasSuffix(got[i], ": SELECT $1::pg_catalog.int8") {
				t.Errorf("%s: the guard reported %q, want %q with the statement", tt.name, got[i], want)
			}
		}
	}
}
