package main

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/dialect"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// sequenceOfPlans returns the sequences of a session whose table app.plans
// has a sequence that an apply moves from 2 to 3.
func sequenceOfPlans() map[declaration.TableName][]plan.Sequence {
	return map[declaration.TableName][]plan.Sequence{plans: {
		{Column: "id", Name: plan.SequenceName{Schema: "app", Name: "plans_id_seq"}, Next: "2", Goal: "3"},
	}}
}

// planWithSequence is planOfGold with the sequence of sequenceOfPlans.
var planWithSequence = strings.Replace(planOfGold, "  1 to insert, 0 to update\n",
	"  1 to insert, 0 to update\n  sequence app.plans_id_seq of column id: next value 2 -> 3\n", 1)

// unknownAfterCrash is the line of the outcome of an apply that crashed once
// its commit had started, before its session said how to learn the outcome
// of the commit.
const unknownAfterCrash = "kortopi: commit the apply: the commit got no answer from the database, so it is not known whether the changes were made: " +
	"run kortopi plan to see the state of the database once the session of the apply has ended its commit on the server, as a plan does not see the changes before " +
	"(cause: kortopi stopped on an internal error after the commit had started)\n"

// TestCrashOfARun stops runs with a panic of their session, at the calls
// that change what kortopi knows of the database. The run ends with status
// 1, never 2, and its standard error holds the error, the stack of the
// panic, and the line of the outcome last, which says what kortopi knows:
// a plan changed nothing, an apply changed nothing before its commit but
// the sequences that it moved, and an apply whose commit had started may
// have changed the rows, and then needs the moves of the sequences that it
// left behind (ADR-0068).
func TestCrashOfARun(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		args []string
		// at is the call after which the session panics.
		at         string
		session    *fakeSession
		wantStdout string
		wantTail   string
	}{
		{
			name: "a plan with --exit-code", args: []string{"plan", "--exit-code"}, at: "Diff app.plans",
			session:  &fakeSession{diffs: newPlan},
			wantTail: "kortopi: the plan was stopped, and the database is as it was\n",
		},
		{
			name: "an apply, at a write", args: []string{"apply"}, at: "Insert app.plans",
			session:    &fakeSession{diffs: newPlan},
			wantStdout: planOfGold,
			wantTail:   "kortopi: nothing was changed\n",
		},
		{
			name: "an apply, while it moves a sequence", args: []string{"apply"}, at: "MoveSequences app.plans",
			session:    &fakeSession{diffs: newPlan, sequences: sequenceOfPlans()},
			wantStdout: planWithSequence,
			wantTail: "kortopi: nothing was changed but the sequences that the apply had moved before its commit, which a rollback does not move back, " +
				"so they only skip values: app.plans_id_seq, which may have moved forward\n",
		},
		{
			// The read before the commit is a step before it (ADR-0069).
			name: "an apply, while it reads before its commit", args: []string{"apply"}, at: "PrepareCommit",
			session:    &fakeSession{diffs: newPlan, sequences: sequenceOfPlans()},
			wantStdout: planWithSequence,
			wantTail: "kortopi: nothing was changed but the sequences that the apply had moved before its commit, which a rollback does not move back, " +
				"so they only skip values: app.plans_id_seq to next value 3\n",
		},
		{
			name: "an apply, once its commit has started", args: []string{"apply"}, at: "Commit",
			session:    &fakeSession{diffs: newPlan},
			wantStdout: planOfGold,
			wantTail:   unknownAfterCrash,
		},
		{
			// The session said how to learn the outcome as it sent the
			// commit, and the line says it (ADR-0069).
			name: "an apply, once its session has sent the commit", args: []string{"apply"}, at: "Commit",
			session:    &fakeSession{diffs: newPlan, starting: "ask the server about pid 567"},
			wantStdout: planOfGold,
			wantTail: "kortopi: commit the apply: the commit got no answer from the database, so it is not known whether the changes were made: " +
				"ask the server about pid 567 (cause: kortopi stopped on an internal error after the commit had started)\n",
		},
		{
			name: "an apply, once its commit has started after a sequence moved", args: []string{"apply"}, at: "Commit",
			session:    &fakeSession{diffs: newPlan, sequences: sequenceOfPlans()},
			wantStdout: planWithSequence,
			wantTail: unknownAfterCrash + "kortopi: whether or not the commit was made, the sequences that the apply had moved before it stay moved, " +
				"which only skips values: app.plans_id_seq to next value 3\n",
		},
		{
			// The notes are those of a commit whose outcome is not known
			// (TestRunApply).
			name: "an apply, once its commit has started after a sequence stayed behind", args: []string{"apply"}, at: "Commit",
			session: &fakeSession{diffs: newPlan, sequences: sequenceOfPlans(), moved: map[declaration.TableName][]plan.Sequence{plans: {{
				Column: "id", Name: plan.SequenceName{Schema: "app", Name: "plans_id_seq"}, Next: "2", Goal: "3", After: "2",
				Stays: "the statement that moves it failed: lock timeout", Advice: "take 1 value from it, with SELECT 1",
			}}}},
			wantStdout: planWithSequence,
			wantTail: unknownAfterCrash +
				"note: if the commit was made, sequence app.plans_id_seq of column id of table app.plans: next value 2, not moved to 3: " +
				"the statement that moves it failed: lock timeout: take 1 value from it, with SELECT 1\n",
		},
		{
			name: "an export", args: []string{"export", "--table", "app.plans"}, at: "Write app.plans",
			session:  &fakeSession{},
			wantTail: "kortopi: " + errExportCrashed.Error() + "\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := writeFiles(t, twoTables)
			if tt.args[0] == "export" {
				dir = t.TempDir()
			}
			tt.session.after = func(call string) {
				if call == tt.at {
					panic(stagedPanic)
				}
			}
			fd := &fakeDialect{session: tt.session}
			code, stdout, stderr := runTest(t, append(tt.args, "--dir", dir), fd.registry(t))
			if code != exitError || stdout != tt.wantStdout {
				t.Errorf("kortopi %s = %d, stdout\n%s\nwant %d, stdout\n%s", tt.args[0], code, stdout, exitError, tt.wantStdout)
			}
			head, stack, tail := crashReport(t, stderr)
			if head != internalError || tail != tt.wantTail || !strings.Contains(stack, "(*fakeSession).record(") {
				t.Errorf("stderr:\n%s\nwant\n%s<the stack of the panic>\n%s", stderr, internalError, tt.wantTail)
			}
			if !tt.session.closed {
				t.Error("the panic did not close the session")
			}
		})
	}
}

// panickingWriter is a writer that panics once, at the first write that
// holds on, as a bug in the code that writes the outcome of a report would.
type panickingWriter struct {
	lockedBuffer
	on       string
	panicked atomic.Bool
}

// panicOfAWrite is the value of the panic of a panickingWriter.
const panicOfAWrite = "a panic of a write that a test staged"

func (w *panickingWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(w.on)) && w.panicked.CompareAndSwap(false, true) {
		panic(panicOfAWrite)
	}
	return w.lockedBuffer.Write(p)
}

// linesOfKortopi returns the lines of out that start with kortopi: or note:,
// which leaves the stacks out, and the number of stacks.
func linesOfKortopi(out string) (lines []string, stacks int) {
	for line := range strings.Lines(out) {
		switch {
		case strings.HasPrefix(line, "goroutine "):
			stacks++
		case strings.HasPrefix(line, "kortopi: "), strings.HasPrefix(line, "note: "):
			lines = append(lines, line)
		}
	}
	return lines, stacks
}

// TestPanicOfAReport stops an apply with a panic of its session, and makes
// the report of the panic panic as it writes the line of the outcome. The
// report then says that second panic, with its stack, and ends with the
// line of the outcome that names nothing and is still true (ADR-0068).
func TestPanicOfAReport(t *testing.T) {
	t.Parallel()

	second := "kortopi: internal error: " + panicOfAWrite +
		": kortopi stopped on a second bug of its own as it wrote the outcome: report it, with the stack that follows\n"
	for _, tt := range []struct {
		name, at, on string
		session      *fakeSession
		want         []string
	}{
		{
			name: "before the commit", at: "Insert app.plans", on: "nothing was changed",
			session: &fakeSession{diffs: newPlan},
			want:    []string{internalError, second, "kortopi: nothing was changed\n"},
		},
		{
			name: "after a sequence moved", at: "MoveSequences app.plans", on: "may have moved forward",
			session: &fakeSession{diffs: newPlan, sequences: sequenceOfPlans()},
			want: []string{internalError, second, "kortopi: nothing was changed but the sequences that the apply had moved before its commit, " +
				"which a rollback does not move back, so they only skip values\n"},
		},
		{
			name: "once the commit has started", at: "Commit", on: "whether or not the commit was made",
			session: &fakeSession{diffs: newPlan, sequences: sequenceOfPlans()},
			want:    []string{internalError, unknownAfterCrash, second, unknownAfterCrash},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.session.after = func(call string) {
				if call == tt.at {
					panic(stagedPanic)
				}
			}
			fd := &fakeDialect{session: tt.session}
			var stdout bytes.Buffer
			stderr := &panickingWriter{on: tt.on}
			code := run(t.Context(), []string{"apply", "--dir", writeFiles(t, twoTables)}, env{stdout: &stdout, stderr: stderr, dialects: fd.registry(t)})
			lines, stacks := linesOfKortopi(stderr.String())
			if code != exitError || !slices.Equal(lines, tt.want) || stacks != 2 {
				t.Errorf("kortopi apply = %d, stderr:\n%s\nwant %d, the lines\n%s\nand 2 stacks", code, stderr.String(), exitError, strings.Join(tt.want, ""))
			}
		})
	}
}

// TestCrashOfAGoroutine panics in a goroutine that kortopi starts, which
// cannot stop the run: the report says what kortopi knows, and ends the
// process with status 1. A second panic waits for the exit, and adds no
// report.
func TestCrashOfAGoroutine(t *testing.T) {
	t.Parallel()

	var stderr lockedBuffer
	var mu sync.Mutex
	var codes []int
	c := newCrash(&stderr, func(code int) {
		mu.Lock()
		defer mu.Unlock()
		codes = append(codes, code)
	})
	c.start("apply")
	panicIn := func() {
		go func() {
			defer dialect.Recover(c.goroutine)
			panic(stagedPanic)
		}()
	}
	panicIn()
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(codes) > 0
	})
	head, stack, tail := crashReport(t, stderr.String())
	if head != internalError || tail != "kortopi: nothing was changed\n" || !strings.Contains(stack, "TestCrashOfAGoroutine.func") {
		t.Errorf("stderr:\n%s\nwant\n%s<the stack of the goroutine>\nkortopi: nothing was changed", stderr.String(), internalError)
	}
	report := stderr.String()
	panicIn()
	waitForLock(t, "(*crash).goroutine", nil)
	// Neither a commit nor a move of a sequence starts after the report,
	// which they would make untrue: they wait for the exit.
	sequences := sequenceOfPlans()[plans]
	for fn, call := range map[string]func(){
		"(*crash).startMoves":   func() { c.startMoves(plans, sequences) },
		"(*crash).endMoves":     func() { c.endMoves(plans, sequences) },
		"(*crash).beforeCommit": func() { c.beforeCommit(nil, nil) },
		"(*crash).startCommit":  c.startCommit,
	} {
		go call()
		waitForLock(t, fn, nil)
	}
	mu.Lock()
	defer mu.Unlock()
	if stderr.String() != report || !slices.Equal(codes, []int{exitError}) {
		t.Errorf("after a second panic, stderr\n%s\nand the exits %v, want the first report alone, and one exit with %d", stderr.String(), codes, exitError)
	}
}

// TestNothingAfterTheReportOfAGoroutine panics in a goroutine of kortopi
// while an apply heads for its commit, and lets the run go on, as it does
// until the exit takes effect. Once the report has said that nothing was
// changed, the run moves no sequence and does not commit: it waits for the
// exit (ADR-0068).
func TestNothingAfterTheReportOfAGoroutine(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		// sequences are those of the session, whose call forbidden must not
		// come after the report, since the run waits in waits.
		sequences        map[declaration.TableName][]plan.Sequence
		forbidden, waits string
		wantStdout       string
	}{
		{name: "the commit", forbidden: "Commit", waits: "(*crash).beforeCommit", wantStdout: planOfGold},
		{name: "a move of a sequence", sequences: sequenceOfPlans(), forbidden: "MoveSequences app.plans", waits: "(*crash).startMoves", wantStdout: planWithSequence},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr lockedBuffer
			var exitCode atomic.Int64
			exited := make(chan struct{})
			// The exit never returns, as os.Exit does not.
			c := newCrash(&stderr, func(code int) {
				exitCode.Store(int64(code))
				close(exited)
				select {}
			})
			var after atomic.Bool
			session := &fakeSession{diffs: newPlan, sequences: tt.sequences}
			session.after = func(call string) {
				switch call {
				case "Insert app.plans":
					// A goroutine of kortopi panics, and its report is whole
					// before the run goes on.
					go func() {
						defer dialect.Recover(c.goroutine)
						panic(stagedPanic)
					}()
					<-exited
				case tt.forbidden:
					after.Store(true)
				}
			}
			fd := &fakeDialect{session: session}
			dir := writeFiles(t, twoTables)
			go func() {
				_ = run(t.Context(), []string{"apply", "--dir", dir}, env{stdout: &stdout, stderr: &stderr, dialects: fd.registry(t), crash: c})
			}()
			waitForLock(t, tt.waits, func() string {
				if after.Load() {
					return tt.forbidden + " came after the report that said that nothing was changed"
				}
				return ""
			})
			_, _, tail := crashReport(t, stderr.String())
			if code := exitCode.Load(); code != exitError || tail != "kortopi: nothing was changed\n" || stdout.String() != tt.wantStdout {
				t.Errorf("the exit with %d, stdout\n%s\nstderr\n%s\nwant %d, stdout\n%s\nthe line kortopi: nothing was changed last",
					code, stdout.String(), stderr.String(), exitError, tt.wantStdout)
			}
		})
	}
}

// blockingWriter holds its first write until release is closed.
type blockingWriter struct {
	lockedBuffer
	writing chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		close(w.writing)
		<-w.release
	})
	return w.lockedBuffer.Write(p)
}

// TestReportBeforeTheExit makes the exit of main and the lines of the run
// come while the report of a goroutine is written: they wait, the report is
// whole, and its status is that of the process. After the report of a panic
// of the run, the lines of the run are dropped (ADR-0068).
func TestReportBeforeTheExit(t *testing.T) {
	t.Parallel()

	t.Run("a report of a goroutine", func(t *testing.T) {
		t.Parallel()
		stderr := &blockingWriter{writing: make(chan struct{}), release: make(chan struct{})}
		var codes []int
		var mu sync.Mutex
		c := newCrash(stderr, func(code int) {
			mu.Lock()
			defer mu.Unlock()
			codes = append(codes, code)
		})
		c.start("plan")
		var line lockedBuffer
		w := c.writer(&line)
		go func() {
			defer dialect.Recover(c.goroutine)
			panic(stagedPanic)
		}()
		<-stderr.writing
		go func() { _, _ = w.Write([]byte("a line of the run\n")) }()
		waitForLock(t, "(*crashWriter).Write", nil)
		go c.end(exitChanges)
		waitForLock(t, "(*crash).end", nil)
		close(stderr.release)
		waitFor(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(codes) > 0
		})
		// The lock of the report is never released: the line and the exit
		// of main wait for good.
		waitForLock(t, "(*crash).end", nil)
		waitForLock(t, "(*crashWriter).Write", nil)
		mu.Lock()
		defer mu.Unlock()
		_, _, tail := crashReport(t, stderr.String())
		if !slices.Equal(codes, []int{exitError}) || tail != "kortopi: "+errPlanCrashed.Error()+"\n" || line.String() != "" {
			t.Errorf("the exits %v, stderr\n%s\nthe lines of the run %q, want one exit with %d, the report whole, and no line of the run",
				codes, stderr.String(), line.String(), exitError)
		}
	})

	t.Run("a report of the run", func(t *testing.T) {
		t.Parallel()
		var stderr, line lockedBuffer
		c := newCrash(&stderr, nil)
		w := c.writer(&line)
		code := func() (code int) {
			defer c.recoverRun(&code)
			panic(stagedPanic)
		}()
		if n, err := w.Write([]byte("a line of the run\n")); code != exitError || n != len("a line of the run\n") || err != nil || line.String() != "" {
			t.Errorf("status %d, a line after the report: %d, %v, written %q; want status %d, and the line dropped", code, n, err, line.String(), exitError)
		}
	})
}

// gated returns the writer that a writer of crash.writer writes to, through
// which every line of a run goes, and w itself otherwise.
func gated(w io.Writer) io.Writer {
	if g, ok := w.(*crashWriter); ok {
		return g.w
	}
	return w
}

// waitFor waits until done reports true, and fails the test after a minute.
func waitFor(t *testing.T, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if done() {
			return
		}
	}
	t.Fatal("waited a minute in vain")
}

// waitForLock waits until a goroutine that the calling goroutine started
// waits for a lock in the function fn, such as "(*crash).startCommit", and
// fails the test after a minute, or as soon as failed, when it is not nil,
// says why.
func waitForLock(t *testing.T, fn string, failed func() string) {
	t.Helper()
	creator := " in goroutine " + goroutineID() + "\n"
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if failed != nil {
			if why := failed(); why != "" {
				t.Fatal(why)
			}
		}
		for g := range strings.SplitSeq(allStacks(), "\n\n") {
			if strings.Contains(g, "[sync.Mutex.Lock") && strings.Contains(g, fn+"(") && strings.Contains(g, creator) {
				return
			}
		}
	}
	t.Fatalf("no goroutine of the test waits for a lock in %s", fn)
}

// goroutineID returns the ID of the calling goroutine, as its stack gives it.
func goroutineID() string {
	buf := make([]byte, 64)
	return strings.Fields(string(buf[:runtime.Stack(buf, false)]))[1]
}

// allStacks returns the stacks of every goroutine.
func allStacks() string {
	for n := 1 << 16; ; n *= 2 {
		buf := make([]byte, n)
		if m := runtime.Stack(buf, true); m < n {
			return string(buf[:m])
		}
	}
}

// TestEveryGoroutineRecovers reads the code of the binary, and checks that
// every function of kortopi that runs in a goroutine of its own defers
// dialect.Recover first, so that its panic gets the report of a crash and
// status 1, and not the status 2 of the runtime (ADR-0068):
//
//   - the function of a go statement;
//   - the function of AfterFunc, as of the package context, and of Go or
//     TryGo, as of sync.WaitGroup or of a group of errgroup;
//   - a method of a context watcher of the driver, HandleCancel or
//     HandleUnwatchAfterCancel, which the driver runs with AfterFunc;
//   - the Read of the messageWatch through which the frontend of the driver
//     reads the connection, which the driver reads in a goroutine of its own
//     during COPY FROM (ADR-0071);
//   - a function literal that dials, with a net.Conn among its results, or
//     that checks a handshake of TLS, with a parameter of crypto/tls or
//     crypto/x509: the driver also dials, and makes a handshake, in a
//     goroutine of its own, to send a cancel request.
//
// A go statement, AfterFunc, or Go whose function is not a literal fails
// it, and so does a dialer, a check of TLS, or a builder of the frontend of
// the configuration of the driver that is neither a literal nor a call, whose
// function the test cannot read. The test cannot see a function of kortopi
// that a library runs in a goroutine of its own through an interface or a
// field that it does not list, such as another io.Reader that a library
// would read in a goroutine. The package pgtest starts the servers of the
// tests, and the binary does not import it.
func TestEveryGoroutineRecovers(t *testing.T) {
	t.Parallel()

	const pgtest = "github.com/ma-chisuke/kortopi/internal/postgres/pgtest"
	watcherMethods := map[string]bool{"HandleCancel": true, "HandleUnwatchAfterCancel": true}
	// readers holds the types of kortopi whose Read the driver runs in a
	// goroutine of its own.
	readers := map[string]bool{"messageWatch": true}
	driverFields := map[string]bool{
		"DialFunc": true, "AfterNetConnect": true, "BuildFrontend": true,
		"VerifyConnection": true, "VerifyPeerCertificate": true, "GetClientCertificate": true, "GetCertificate": true,
	}
	fset := token.NewFileSet()
	var files int
	found := map[string]int{}
	for _, root := range []string{".", filepath.Join("..", "..", "internal")} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case d.IsDir() && d.Name() == "pgtest":
				return filepath.SkipDir
			case d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go"):
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			files++
			for _, imp := range f.Imports {
				if p, _ := strconv.Unquote(imp.Path.Value); p == pgtest {
					t.Errorf("%s imports %s, which only the tests may import", path, pgtest)
				}
			}
			ast.Inspect(f, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.GoStmt:
					found["go"]++
					if !recovers(n.Call.Fun) {
						t.Errorf("%s: a goroutine that does not defer dialect.Recover first", fset.Position(n.Pos()))
					}
				case *ast.CallExpr:
					if sel, ok := n.Fun.(*ast.SelectorExpr); ok && len(n.Args) > 0 && slices.Contains([]string{"AfterFunc", "Go", "TryGo"}, sel.Sel.Name) {
						found[sel.Sel.Name]++
						if !recovers(n.Args[len(n.Args)-1]) {
							t.Errorf("%s: a function of %s that does not defer dialect.Recover first", fset.Position(n.Pos()), sel.Sel.Name)
						}
					}
				case *ast.FuncDecl:
					if n.Recv != nil && watcherMethods[n.Name.Name] {
						found["watcher"]++
						if !recoversFirst(n.Body) {
							t.Errorf("%s: %s, which the driver runs in a goroutine of its own, does not defer dialect.Recover first", fset.Position(n.Pos()), n.Name.Name)
						}
					}
					if n.Recv != nil && n.Name.Name == "Read" && readers[strings.TrimPrefix(types.ExprString(n.Recv.List[0].Type), "*")] {
						found["reader"]++
						if !recoversFirst(n.Body) {
							t.Errorf("%s: Read, which the driver runs in a goroutine of its own, does not defer dialect.Recover first", fset.Position(n.Pos()))
						}
					}
				case *ast.FuncLit:
					if forTheDriver(n.Type) {
						found["driver"]++
						if !recovers(n) {
							t.Errorf("%s: a dialer or a check of TLS, which the driver also runs in a goroutine of its own, that does not defer dialect.Recover first",
								fset.Position(n.Pos()))
						}
					}
				case *ast.AssignStmt:
					for i, lhs := range n.Lhs {
						sel, ok := lhs.(*ast.SelectorExpr)
						if !ok || !driverFields[sel.Sel.Name] || i >= len(n.Rhs) {
							continue
						}
						switch n.Rhs[i].(type) {
						case *ast.FuncLit, *ast.CallExpr:
						default:
							t.Errorf("%s: %s gets a function that is neither a literal nor a call, which the test cannot read", fset.Position(n.Pos()), sel.Sel.Name)
						}
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if files < 50 || found["go"] == 0 || found["AfterFunc"] == 0 || found["watcher"] != len(watcherMethods) || found["reader"] != len(readers) || found["driver"] == 0 {
		t.Fatalf("read %d files of the binary, and found %v, want all of them, and some of each", files, found)
	}
}

// forTheDriver reports whether a function of type ft dials, with a net.Conn
// among its results, or checks a handshake of TLS, with a parameter of
// crypto/tls or crypto/x509.
func forTheDriver(ft *ast.FuncType) bool {
	if ft.Results != nil {
		for _, r := range ft.Results.List {
			if types.ExprString(r.Type) == "net.Conn" {
				return true
			}
		}
	}
	for _, p := range ft.Params.List {
		if s := types.ExprString(p.Type); strings.Contains(s, "tls.") || strings.Contains(s, "x509.") {
			return true
		}
	}
	return false
}

// recovers reports whether fn is a function literal whose first statement
// defers dialect.Recover.
func recovers(fn ast.Expr) bool {
	lit, ok := fn.(*ast.FuncLit)
	return ok && recoversFirst(lit.Body)
}

// recoversFirst reports whether the first statement of body defers
// dialect.Recover.
func recoversFirst(body *ast.BlockStmt) bool {
	if body == nil || len(body.List) == 0 {
		return false
	}
	d, ok := body.List[0].(*ast.DeferStmt)
	if !ok {
		return false
	}
	sel, ok := d.Call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Recover" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "dialect"
}
