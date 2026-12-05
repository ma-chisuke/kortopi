package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/dialect"
	"github.com/ma-chisuke/kortopi/internal/export"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// The tests of a crash stage it in the tests alone (ADR-0068): a dialect
// whose sessions end the run at a call, and the test binary run as kortopi
// in a process of its own, so that the process ends as the binary does.
// kortopi holds no way to make a crash.

// stagedPanic is the value of every panic that a test stages.
const stagedPanic = "a panic that a test staged"

// panicking is a dialect whose sessions end the run at the call at, such as
// Diff, Update, or Commit, in the way that mode names:
//
//   - panic: the call returns its result to nothing, and panics in the
//     goroutine of the run.
//   - goroutine: after the call, a goroutine that the session starts, as a
//     dialect starts one, panics, and the call does not return.
//   - library: after the call, a goroutine that kortopi does not start,
//     as a library starts one, panics, and the call does not return.
//   - fatal: after the call, the runtime ends the process with a fatal
//     error, which no recover stops.
//   - wait: after the call, the session writes "ready" on standard output,
//     and the call does not return, so that a test can send a signal.
//   - input: before the call, a goroutine that the session starts waits for
//     a line on standard input, and then panics; the call runs meanwhile,
//     so that a test can end the run while the call waits for the server.
type panicking struct {
	dialect.Dialect
	mode, at string
}

func (d panicking) Open(ctx context.Context, opts dialect.Options) (dialect.Session, error) {
	s, err := d.Dialect.Open(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &panickingSession{Session: s, mode: d.mode, at: d.at, crash: opts.Crash}, nil
}

// panickingSession is a session of panicking.
type panickingSession struct {
	dialect.Session
	mode, at string
	crash    dialect.Crash
}

// before ends the run before the call, in mode input.
func (s *panickingSession) before(call string) {
	if call != s.at || s.mode != "input" {
		return
	}
	go func() {
		defer dialect.Recover(s.crash)
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		panic(stagedPanic)
	}()
}

// after ends the run after the call, in the other modes.
func (s *panickingSession) after(call string) {
	if call != s.at {
		return
	}
	switch s.mode {
	case "panic":
		panic(stagedPanic)
	case "goroutine":
		go func() {
			defer dialect.Recover(s.crash)
			panic(stagedPanic)
		}()
	case "library":
		go func() {
			panic(stagedPanic)
		}()
	case "fatal":
		var mu sync.Mutex
		mu.Unlock()
	case "wait":
		_, _ = fmt.Fprintln(os.Stdout, "ready")
	default:
		return
	}
	time.Sleep(time.Minute)
	panic("the test did not end the process")
}

func (s *panickingSession) Diff(ctx context.Context, req plan.DiffRequest) (plan.TableDiff, error) {
	s.before("Diff")
	d, err := s.Session.Diff(ctx, req)
	s.after("Diff")
	return d, err
}

func (s *panickingSession) Update(ctx context.Context, req plan.DiffRequest) (apply.Count, error) {
	s.before("Update")
	c, err := s.Session.Update(ctx, req)
	s.after("Update")
	return c, err
}

func (s *panickingSession) Commit(ctx context.Context) error {
	s.before("Commit")
	err := s.Session.Commit(ctx)
	s.after("Commit")
	return err
}

func (s *panickingSession) Write(ctx context.Context, w io.Writer, req export.Request) (int, error) {
	s.before("Write")
	n, err := s.Session.Write(ctx, w, req)
	s.after("Write")
	return n, err
}

// The variables of the environment of a process of a test of a crash.
const (
	// crashCase is how the process ends the run: "<mode> <call>", as
	// panicking takes them; "panic registry", a panic while main builds the
	// dialects, before the run; or "limits", for the limits of a core file.
	crashCase = "KORTOPI_TEST_CRASH"
	// crashSettings and crashHome are, for a session of PostgreSQL, the
	// settings of the connection of the e2e of the test, in JSON, and the
	// home directory of the test (e2e.dialects).
	crashSettings = "KORTOPI_TEST_SETTINGS"
	crashHome     = "KORTOPI_TEST_HOME"
	// crashHold, when it is set, holds the process as it exits: it writes
	// "exiting" on standard output, and exits once it reads a line on
	// standard input, so that a test can look at the server meanwhile.
	crashHold = "KORTOPI_TEST_HOLD"
)

// runCrashProcess runs the test binary as kortopi, when the environment
// holds crashCase, with the arguments of the process, and ends the process
// as main does; otherwise it returns. TestMain calls it first. source
// returns the dialect whose sessions panicking wraps, when the environment
// holds crashSettings; otherwise, or without source, the sessions are those
// of a fakeDialect with the difference newPlan.
func runCrashProcess(source func() (dialect.Dialect, error)) {
	how := os.Getenv(crashCase)
	if how == "" {
		return
	}
	exit := os.Exit
	if os.Getenv(crashHold) != "" {
		exit = func(code int) {
			_, _ = fmt.Fprintln(os.Stdout, "exiting")
			_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
			os.Exit(code)
		}
	}
	if how == "limits" {
		endCrashesWithSignal()
		_, _ = fmt.Fprintln(os.Stdout, crashLimits())
		os.Exit(0)
	}
	mode, at, _ := strings.Cut(how, " ")
	registry := func() (*dialect.Registry, error) {
		if how == "panic registry" {
			panic(stagedPanic)
		}
		var d dialect.Dialect = &fakeDialect{session: &fakeSession{diffs: newPlan}}
		if source != nil && os.Getenv(crashSettings) != "" {
			var err error
			if d, err = source(); err != nil {
				return nil, err
			}
		}
		return dialect.NewRegistry(panicking{Dialect: d, mode: mode, at: at})
	}
	start(registry, os.Args[1:], os.Stdout, os.Stderr, exit)
}

// crashProcess is a process of the test binary that runs as kortopi
// (runCrashProcess).
type crashProcess struct {
	cmd            *exec.Cmd
	stdout, stderr lockedBuffer
	stdin          io.WriteCloser
	done           chan struct{}
}

// startCrashProcess starts the test binary as kortopi with args, whose
// session ends the run as how says (crashCase), with the variables of env
// added to the environment, but those of libpq, which the process does
// not take from this machine.
func startCrashProcess(t *testing.T, how string, env []string, args ...string) *crashProcess {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p := &crashProcess{done: make(chan struct{})}
	// The test binary runs itself, as the tests of os/exec do: the command
	// and its arguments come from the test alone.
	p.cmd = &exec.Cmd{Path: exe, Args: append([]string{exe}, args...)}
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "PG") {
			p.cmd.Env = append(p.cmd.Env, v)
		}
	}
	p.cmd.Env = append(append(p.cmd.Env, crashCase+"="+how), env...)
	p.cmd.Stdout, p.cmd.Stderr = &p.stdout, &p.stderr
	if p.stdin, err = p.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = p.cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = p.cmd.Process.Kill()
			<-p.done
		}
	})
	return p
}

// wait returns how the process ended, and fails the test after a minute.
func (p *crashProcess) wait(t *testing.T) *os.ProcessState {
	t.Helper()
	select {
	case <-p.done:
		return p.cmd.ProcessState
	case <-time.After(time.Minute):
		t.Fatalf("the process did not end; stderr:\n%s", p.stderr.String())
		return nil
	}
}

// ended says how a process ended: "status 1", or "signal SIGABRT".
func ended(ps *os.ProcessState) string {
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		if ws.Signal() == syscall.SIGABRT {
			return "signal SIGABRT"
		}
		return "signal " + ws.Signal().String()
	}
	return fmt.Sprintf("status %d", ps.ExitCode())
}

// uncaught is how the process ends after a crash that kortopi does not
// recover: with SIGABRT, which a shell reports as status 134, but on
// Windows, where the runtime ends it with status 2 (ADR-0068).
func uncaught() string {
	if runtime.GOOS == "windows" {
		return "status 2"
	}
	return "signal SIGABRT"
}

// crashReport splits the standard error of a run that a panic stopped into
// the lines before the stack, the stack, and the lines after it. The stack
// starts with the line of its goroutine, and ends with its last frame,
// whose line of the file starts with a tab.
func crashReport(t *testing.T, stderr string) (head, stack, tail string) {
	t.Helper()
	i := strings.Index(stderr, "\ngoroutine ")
	j := strings.LastIndex(stderr, "\n\t")
	if i < 0 || j < i {
		t.Fatalf("stderr holds no stack:\n%s", stderr)
	}
	end := j + 1 + strings.Index(stderr[j+1:], "\n") + 1
	return stderr[:i+1], stderr[i+1 : end], stderr[end:]
}

// internalError is the first line of the report of the panic of a test.
const internalError = "kortopi: internal error: " + stagedPanic + ": kortopi stopped on a bug of its own: report it, with the stack that follows\n"

// TestCrashOfTheProcess runs kortopi plan --exit-code, whose plan is not
// empty, as the binary runs, in a process of its own, and ends it in each
// way that a crash can end it (ADR-0068). A panic that kortopi recovers ends
// it with status 1, the error, the stack, and the line of the outcome, never
// with status 2; a panic before the run has no outcome to say. A crash that
// kortopi cannot recover, and SIGQUIT, end it with SIGABRT, and the runtime
// prints the error and the stacks, but on Windows, where it still ends with
// status 2.
func TestCrashOfTheProcess(t *testing.T) {
	t.Parallel()

	dir := writeFiles(t, twoTables)
	planned := "kortopi: " + errPlanCrashed.Error() + "\n"
	for _, tt := range []struct {
		name, how string
		// signal is sent once the session writes ready.
		signal os.Signal
		want   string
		// first is the first line of standard error, stack the line of a
		// frame of the stack of a report of kortopi, and tail what follows
		// the stack.
		first, stack, tail string
		reported           bool
	}{
		{name: "a panic before the run", how: "panic registry", want: "status 1", reported: true, stack: "runCrashProcess.func"},
		{name: "a panic of the run", how: "panic Diff", want: "status 1", reported: true, stack: "(*panickingSession).after(", tail: planned},
		{name: "a panic of a goroutine of kortopi", how: "goroutine Diff", want: "status 1", reported: true, stack: "(*panickingSession).after.func", tail: planned},
		{name: "a panic of a goroutine of a library", how: "library Diff", want: uncaught(), first: "panic: " + stagedPanic},
		{name: "a fatal error", how: "fatal Diff", want: uncaught(), first: "fatal error: sync: unlock of unlocked mutex"},
		{name: "SIGQUIT", how: "wait Diff", signal: syscall.SIGQUIT, want: uncaught(), first: "SIGQUIT: quit"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.signal != nil && runtime.GOOS == "windows" {
				t.Skip("Windows sends no SIGQUIT")
			}
			p := startCrashProcess(t, tt.how, nil, "plan", "--exit-code", "--dir", dir)
			if tt.signal != nil {
				p.stdout.waitFor(t, "ready\n")
				if err := p.cmd.Process.Signal(tt.signal); err != nil {
					t.Fatal(err)
				}
			}
			got := ended(p.wait(t))
			stderr := p.stderr.String()
			if got != tt.want {
				t.Errorf("the process ended with %s, want %s; stderr:\n%s", got, tt.want, stderr)
			}
			if !tt.reported {
				if first, _, _ := strings.Cut(stderr, "\n"); first != tt.first || strings.Contains("\n"+stderr, "\nkortopi:") {
					t.Errorf("stderr:\n%s\nwant the report of the runtime, which starts with %q, and no line of kortopi", stderr, tt.first)
				}
				return
			}
			if p.stdout.String() != "" {
				t.Errorf("stdout:\n%s\nwant nothing", p.stdout.String())
			}
			head, stack, tail := crashReport(t, stderr)
			if head != internalError || tail != tt.tail || !strings.Contains(stack, tt.stack) {
				t.Errorf("stderr:\n%s\nwant\n%s<the stack, with %s>\n%s", stderr, internalError, tt.stack, tt.tail)
			}
		})
	}
}

// TestCoreFileOfACrash checks that the binary allows no core file before it
// lets a crash end it with SIGABRT, and, on Linux, is not dumpable, which
// keeps the kernel from piping a core to a program too (ADR-0068).
func TestCoreFileOfACrash(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("kortopi leaves the crashes to the runtime on Windows")
	}

	p := startCrashProcess(t, "limits", nil)
	if got := ended(p.wait(t)); got != "status 0" {
		t.Fatalf("the process ended with %s; stderr:\n%s", got, p.stderr.String())
	}
	want := "core 0 0\n"
	if runtime.GOOS == "linux" {
		want = "core 0 0 dumpable 0\n"
	}
	if got := p.stdout.String(); got != want {
		t.Errorf("the limits of the process: %q, want %q", got, want)
	}
}
