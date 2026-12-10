package main

import (
	"os"
	"os/exec"
	"runtime"
	"testing"
)

// The tests of a pipe whose reader has gone run kortopi as the binary runs,
// in a process of its own (runCrashProcess), with a real pipe as its
// standard output, as a pipeline gives it: whether a write to such a pipe
// ends the process with SIGPIPE, or fails with an error that the command
// reports, is a matter of the process, not of the run (ADR-0078).

// gonePipe returns the write end of a pipe whose read end is closed, as a
// pipeline gives kortopi once the command after it has exited, as true
// does at once.
func gonePipe(t *testing.T) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	return w
}

// skipWithoutSIGPIPE skips a test of a pipe whose reader has gone on
// Windows, which has no SIGPIPE: a write to such a pipe fails there with an
// error of its own, which kortopi reports as any failed write.
func skipWithoutSIGPIPE(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no SIGPIPE, and its error of a write to a pipe whose reader has gone is its own")
	}
}

// pipedProcess is a process of the test binary that runs as kortopi
// (runCrashProcess), whose standard output and standard error are files
// that the test gives.
type pipedProcess struct {
	cmd *exec.Cmd
	// stderr is what the process writes on standard error, when the test
	// gave it no file.
	stderr *lockedBuffer
	done   <-chan struct{}
}

// startPipedProcess starts the test binary as kortopi with args, as
// crashCommand makes it with env, and with sessions that end nothing, with
// stdout as its standard output, and stderr as its standard error, or, when
// stderr is nil, an output that the test reads (pipedProcess.stderr). The
// process gets each file itself, as a shell gives a pipe to a command.
func startPipedProcess(t *testing.T, env []string, stdout, stderr *os.File, args ...string) *pipedProcess {
	t.Helper()
	p := &pipedProcess{cmd: crashCommand(t, "none none", env, nil, args...)}
	p.cmd.Stdout = stdout
	if stderr != nil {
		p.cmd.Stderr = stderr
	} else {
		p.stderr = &lockedBuffer{}
		p.cmd.Stderr = p.stderr
	}
	p.done = startCommand(t, p.cmd)
	return p
}

// wait returns how the process ended, as "status 1" or "signal SIGABRT",
// and fails the test after a minute.
func (p *pipedProcess) wait(t *testing.T) string {
	t.Helper()
	return ended(waitForCommand(t, p.cmd, p.done, p.stderr))
}

// stderrOf returns what the process wrote on standard error, or "" when the
// test gave it a file.
func (p *pipedProcess) stderrOf() string {
	if p.stderr == nil {
		return ""
	}
	return p.stderr.String()
}

// writePlanFailed is the line of a plan, and of an apply, whose standard
// output is a pipe whose reader has gone.
const writePlanFailed = "kortopi: write the plan: write /dev/stdout: broken pipe\n"

// TestPlanWhoseReaderHasGone runs kortopi plan, whose plan is not empty, as
// the binary runs, with a standard output whose reader has gone, as in
// kortopi plan | true. The write of the plan fails, and kortopi says so on
// standard error and ends with status 1, also with --exit-code, where a plan
// that is not empty gives 2; it never ends with SIGPIPE, which a shell
// reports as 141 (ADR-0078). With standard error on the same pipe, as with
// 2>&1, the line is lost, and the status still says that the plan failed.
func TestPlanWhoseReaderHasGone(t *testing.T) {
	t.Parallel()
	skipWithoutSIGPIPE(t)

	dir := writeFiles(t, twoTables)
	for _, tt := range []struct {
		name string
		args []string
		// sameStderr gives the process the pipe as its standard error too.
		sameStderr bool
	}{
		{name: "a plan", args: []string{"plan", "--dir", dir}},
		{name: "a plan with --exit-code", args: []string{"plan", "--exit-code", "--dir", dir}},
		{name: "a plan with --exit-code and standard error on the pipe", args: []string{"plan", "--exit-code", "--dir", dir}, sameStderr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stdout := gonePipe(t)
			var stderr *os.File
			want := writePlanFailed
			if tt.sameStderr {
				stderr, want = stdout, ""
			}
			p := startPipedProcess(t, nil, stdout, stderr, tt.args...)
			if got := p.wait(t); got != "status 1" || p.stderrOf() != want {
				t.Errorf("kortopi %v ended with %s, stderr\n%s\nwant status 1, stderr\n%s", tt.args, got, p.stderrOf(), want)
			}
		})
	}
}

// TestVersionAndHelpWhoseReaderHasGone runs kortopi version and the help, as
// the binary runs, with a standard output whose reader has gone, as in
// kortopi version | true. What they print is all that they were asked for,
// so the failed write fails the run: kortopi says so on standard error, and
// ends with status 1, as a plan does (ADR-0079). With standard error on the
// same pipe, as with 2>&1, the line is lost, and the status still says that
// the run failed.
func TestVersionAndHelpWhoseReaderHasGone(t *testing.T) {
	t.Parallel()
	skipWithoutSIGPIPE(t)

	const (
		version = "kortopi: write the version: write /dev/stdout: broken pipe\n"
		help    = "kortopi: write the help: write /dev/stdout: broken pipe\n"
	)
	for _, tt := range []struct {
		name string
		args []string
		// sameStderr gives the process the pipe as its standard error too.
		sameStderr bool
		want       string
	}{
		{name: "version", args: []string{"version"}, want: version},
		{name: "help", args: []string{"help"}, want: help},
		{name: "help of a command", args: []string{"plan", "--help"}, want: help},
		{name: "version with standard error on the pipe", args: []string{"--version"}, sameStderr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stdout := gonePipe(t)
			var stderr *os.File
			if tt.sameStderr {
				stderr = stdout
			}
			p := startPipedProcess(t, nil, stdout, stderr, tt.args...)
			if got := p.wait(t); got != "status 1" || p.stderrOf() != tt.want {
				t.Errorf("kortopi %v ended with %s, stderr\n%s\nwant status 1, stderr\n%s", tt.args, got, p.stderrOf(), tt.want)
			}
		})
	}
}
