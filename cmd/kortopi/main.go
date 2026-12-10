// Command kortopi manages the rows of PostgreSQL master tables declaratively:
// it compares the rows declared in files with the rows in the database, shows
// the difference as a plan, and applies it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/ma-chisuke/kortopi/internal/dialect"
)

// version is the release version. The release build sets it with -ldflags;
// a build with `go install` takes it from the module information instead.
var version = ""

var usage = "kortopi manages the rows of PostgreSQL master tables declaratively.\n" +
	"\n" +
	"usage: kortopi <command> [flags]\n" +
	"\n" +
	"commands:\n" +
	"  plan      show how the database differs from the declaration\n" +
	"  apply     change the rows of the database to match the declaration\n" +
	"  export    write the rows of tables of the database as a declaration\n" +
	"  version   print the version of kortopi\n" +
	"  help      print this help, or the help of a command\n" +
	"\n" +
	"flags of plan, apply, and export:\n" +
	usageDirFlag +
	lockTimeoutFlag +
	connectionFlags +
	"\n" +
	"flags of plan and apply:\n" +
	schemaFlag("use") +
	"\n" +
	"flags of plan:\n" +
	planOnlyFlags +
	"\n" +
	"flags of apply:\n" +
	applyOnlyFlags +
	"\n" +
	"flags of export:\n" +
	exportOnlyFlags +
	"\n" +
	connectionHelp

// Exit statuses (ADR-0021).
const (
	exitOK    = 0
	exitError = 1
	// exitChanges is the status of `plan --exit-code` when the plan is not
	// empty.
	exitChanges = 2
)

func main() {
	start(newRegistry, os.Args[1:], os.Stdout, os.Stderr, os.Exit)
}

// start sets up the process, runs the command of args, with the dialects of
// registry, and ends the process with exit and the status of the run. A
// crash that kortopi does not recover ends the process with a signal where
// it can, and not with the status 2 of the runtime, which a plan gives to a
// plan that is not empty; a panic that it recovers ends the run with its
// report, which a status of the run then never cuts short (ADR-0068). SIGINT
// and SIGTERM interrupt the run (ADR-0043). SIGPIPE is ignored (ADR-0078).
func start(registry func() (*dialect.Registry, error), args []string, stdout, stderr io.Writer, exit func(int)) {
	// A write to standard output or standard error whose pipe has lost its
	// reader, as after `kortopi plan | head`, then fails with the error of
	// the system, broken pipe, and the command reports it as it reports any
	// failed write, with the status and the last line of its outcome. With
	// the default of the runtime of Go, such a write would end the process
	// with SIGPIPE and nothing on standard error, also after the commit of an
	// apply, or between two moves of an export (ADR-0078). Windows has no
	// SIGPIPE, and the call changes nothing there.
	signal.Ignore(syscall.SIGPIPE)
	endCrashesWithSignal()
	c := newCrash(stderr, exit)
	c.end(startRun(c, registry, args, stdout, stderr))
}

// startRun runs the command of args for start, with the dialects of
// registry, and returns its status: that of a failed run after a panic, which
// c reports.
func startRun(c *crash, registry func() (*dialect.Registry, error), args []string, stdout, stderr io.Writer) (code int) {
	defer c.recoverRun(&code)
	dialects, err := registry()
	if err != nil {
		printError(stderr, err)
		return exitError
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	ctx, again := watchInterrupts(signals, func() { signal.Stop(signals) }, c.goroutine)
	return run(ctx, args, env{stdout: stdout, stderr: stderr, dialects: dialects, again: again, crash: c})
}

// watchInterrupts returns a context that the first interrupt, SIGINT or
// SIGTERM, cancels, and a channel that the second one closes (ADR-0043).
//
// The first interrupt stops the run: the session asks the server to cancel
// its statement and rolls back, unless the commit has started, which goes
// on so that its outcome is known. The second gives up the wait for the
// server, and kortopi says what it does not know. kortopi never dies from
// these two. After the second, stop is called, which lets a third end the
// process at once, as the signal does by default, for a run that does not
// end. crash reports a panic of the goroutine that watches the signals.
func watchInterrupts(signals <-chan os.Signal, stop func(), crash dialect.Crash) (context.Context, <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	again := make(chan struct{})
	go func() {
		defer dialect.Recover(crash)
		<-signals
		cancel()
		<-signals
		stop()
		close(again)
	}()
	return ctx, again
}

// newRegistry returns the registry of the databases that this build
// supports (ADR-0036). Each dialect has two files in this package, such as
// dialect_postgres.go and dialect_postgres_off.go, of which its build tag
// chooses one: the first returns the dialect, the second none. A second
// dialect adds its call here.
func newRegistry() (*dialect.Registry, error) {
	return dialect.NewRegistry(slices.Concat(
		postgresDialects(),
	)...)
}

// env is what a command takes from outside: where it writes, the dialects
// through which it reaches a database, the second interrupt, and the
// reporter of a panic. Tests replace dialects.
type env struct {
	stdout   io.Writer
	stderr   io.Writer
	dialects *dialect.Registry
	// again is closed by the second interrupt, after the first cancelled the
	// context of the run (watchInterrupts). It may be nil.
	again <-chan struct{}
	// crash reports a panic of the run (ADR-0068). run makes one when it is
	// nil, which reports a panic of another goroutine and lets it go on.
	crash *crash
}

// run executes one command and returns the exit status. A panic of the run
// ends it with its report and the status of a failed run, and the lines of
// the run wait for a report, and stop after it (ADR-0068).
func run(ctx context.Context, args []string, e env) (code int) {
	if e.crash == nil {
		e.crash = newCrash(e.stderr, nil)
	}
	defer e.crash.recoverRun(&code)
	e.stdout, e.stderr = e.crash.writer(e.stdout), e.crash.writer(e.stderr)
	if len(args) == 0 {
		_, _ = io.WriteString(e.stderr, usage)
		return exitError
	}
	switch args[0] {
	case "plan":
		e.crash.start("plan")
		return runPlan(ctx, args[1:], e)
	case "apply":
		e.crash.start("apply")
		return runApply(ctx, args[1:], e)
	case "export":
		e.crash.start("export")
		return runExport(ctx, args[1:], e)
	case "version", "--version":
		return runVersion(args[1:], e)
	case "help", "--help", "-h":
		return runHelp(args[1:], e)
	default:
		_, _ = fmt.Fprintf(e.stderr, "kortopi: unknown command %q\n\n%s", args[0], usage)
		return exitError
	}
}

const versionUsage = "usage: kortopi version\n"

const versionHelp = versionUsage + "\nPrint the version of kortopi.\n"

// runVersion prints the version. It takes no flag and no argument.
func runVersion(args []string, e env) int {
	fs := newFlagSet("version")
	if err := parse(fs, args, ""); err != nil {
		return flagError(e, err, versionHelp, versionUsage)
	}
	return writeOutput(e, "version", "kortopi "+buildVersion()+"\n")
}

// runHelp prints the help of kortopi, or of the command that args names.
func runHelp(args []string, e env) int {
	switch {
	case len(args) == 0:
		return writeOutput(e, "help", usage)
	case len(args) == 1 && args[0] == "plan":
		return writeOutput(e, "help", planHelp)
	case len(args) == 1 && args[0] == "apply":
		return writeOutput(e, "help", applyHelp)
	case len(args) == 1 && args[0] == "export":
		return writeOutput(e, "help", exportHelp)
	case len(args) == 1 && args[0] == "version":
		return writeOutput(e, "help", versionHelp)
	}
	_, _ = fmt.Fprintf(e.stderr, "kortopi: no help for %q\n\n%s", strings.Join(args, " "), usage)
	return exitError
}

// writeOutput writes text, which is all that a command was asked for, as
// the version or a help, to standard output, and returns the status of the
// run. A command that could not write it did not do what it was asked: it
// prints `kortopi: write the <what>: <error>` on standard error, as a plan
// does, and fails (ADR-0079). The writes to standard error, here and in
// every command, drop their errors.
func writeOutput(e env, what, text string) int {
	if _, err := io.WriteString(e.stdout, text); err != nil {
		printError(e.stderr, fmt.Errorf("write the %s: %w", what, err))
		return exitError
	}
	return exitOK
}

// newFlagSet returns an empty flag set for a command. Parse returns its
// errors, and the command prints them.
func newFlagSet(command string) *flag.FlagSet {
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// parse parses the flags of a command, which takes no other argument. hint
// follows the error for an argument, to say what to write instead.
func parse(fs *flag.FlagSet, args []string, hint string) error {
	if err := fs.Parse(args); err != nil {
		err = flagMessage(err)
		if m := undefinedFlagMessage.FindStringSubmatch(err.Error()); m != nil {
			if hint, ok := otherCommandsFlags[fs.Name()+" --"+m[1]]; ok {
				err = fmt.Errorf("%w: %s", err, hint)
			}
		}
		return err
	}
	if fs.NArg() > 0 {
		got := strconv.Quote(fs.Arg(0))
		if connectionString(fs.Arg(0)) {
			got = "a connection string"
		}
		err := fmt.Errorf("%s takes no arguments, but got %s", fs.Name(), got)
		if hint != "" {
			err = fmt.Errorf("%w: %s", err, hint)
		}
		return err
	}
	return nil
}

// connectionString reports whether s looks like a connection string, as a
// URL or as keywords and values. It may hold a password, so kortopi never
// prints it.
func connectionString(s string) bool {
	return strings.Contains(s, "://") || strings.Contains(s, "=")
}

// undefinedFlagMessage matches the error of flagMessage for a flag that the
// command does not define.
var undefinedFlagMessage = regexp.MustCompile(`^flag provided but not defined: --([A-Za-z0-9_-]+)$`)

// otherCommandsFlags says what to use instead of a flag that only another
// command has, by the command and the flag.
var otherCommandsFlags = map[string]string{
	"plan --table":  "a plan narrows the declaration by schema, with --schema <name>, and only an export takes --table",
	"apply --table": "an apply narrows the declaration by schema, with --schema <name>, and only an export takes --table",
	// An apply and an export cannot leave out a name that the database lacks
	// (ADR-0034).
	"apply --no-pending": "an apply always stops on names that wait for a schema change, and only a plan takes --no-pending: " +
		"remove --no-pending, or run kortopi plan --no-pending before the apply",
	"export --no-pending": "an export always stops on names that the database lacks, and only a plan takes --no-pending: remove --no-pending",
}

// The errors of the flag package, which name a flag with one dash.
var (
	undefinedFlag = regexp.MustCompile(`^flag provided but not defined: -(.*)$`)
	invalidBool   = regexp.MustCompile(`(?s)^invalid boolean value .* for (?:flag )?-([A-Za-z0-9_-]+): `)
	invalidValue  = regexp.MustCompile(`(?s)^invalid value .* for (?:flag )?-([A-Za-z0-9_-]+): (.*)$`)
	missingValue  = regexp.MustCompile(`^flag needs an argument: -(.*)$`)
	flagName      = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// flagMessage rewrites an error of the flag package as kortopi prints it:
// it names a flag with two dashes, as the help does, and it does not repeat
// a value, which may be a connection string with a password.
func flagMessage(err error) error {
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	msg := err.Error()
	if m := undefinedFlag.FindStringSubmatch(msg); m != nil {
		if !flagName.MatchString(m[1]) {
			return errors.New("flag provided but not defined: write a flag as --name or --name=value")
		}
		return fmt.Errorf("flag provided but not defined: --%s", m[1])
	}
	if m := invalidBool.FindStringSubmatch(msg); m != nil {
		return fmt.Errorf("invalid value for flag --%s: give the flag alone, or --%s=true or --%s=false", m[1], m[1], m[1])
	}
	if m := invalidValue.FindStringSubmatch(msg); m != nil {
		return fmt.Errorf("invalid value for flag --%s: %s", m[1], m[2])
	}
	if m := missingValue.FindStringSubmatch(msg); m != nil {
		return fmt.Errorf("flag needs an argument: --%s", m[1])
	}
	return errors.New("bad flag syntax: write a flag as --name or --name=value")
}

// flagError handles an error of parse. For --help it prints the help on
// standard output, as `kortopi help` does, and returns success, or failure
// when the help could not be written (writeOutput). For a wrong flag or
// argument it prints the error and usage, the short form of the help, on
// standard error, and returns failure.
func flagError(e env, err error, help, usage string) int {
	if errors.Is(err, flag.ErrHelp) {
		return writeOutput(e, "help", help)
	}
	printError(e.stderr, err)
	_, _ = io.WriteString(e.stderr, "\n"+usage)
	return exitError
}

// printError prints an error as `kortopi: <message>`, one line for each line
// of the message, so that each error of a joined error gets its own line.
func printError(w io.Writer, err error) {
	for line := range strings.Lines(err.Error()) {
		_, _ = fmt.Fprintf(w, "kortopi: %s\n", strings.TrimSuffix(line, "\n"))
	}
}

// buildVersion returns the version set at build time, the version of the
// module when the binary came from `go install`, or "dev".
func buildVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}
