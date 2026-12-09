package main

import (
	"context"
	"errors"
	"flag"
	"strings"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/dialect"
	"github.com/ma-chisuke/kortopi/internal/export"
)

// exportOnlyFlags is the help of the flags that only export has.
const exportOnlyFlags = "  --schema <name>   export every table of this schema; repeat the flag for\n" +
	"                    more schemas\n" +
	"  --table <name>    export this table, written as <schema>.<table>; repeat\n" +
	"                    the flag for more tables\n" +
	"  --format <name>   csv (the default), or sql: the format of a new file\n" +
	"  --overwrite       replace the files that declare the exported tables\n"

// exportFlags lists the flags of export, for its help.
const exportFlags = "  --dir <path>      the data directory to write into, created if it is\n" +
	"                    missing (default: the current directory)\n" +
	exportOnlyFlags +
	lockTimeoutFlag +
	connectionFlags

// exportUsage is the short help of export, which follows an error in its
// flags.
const exportUsage = "usage: kortopi export [flags]\n" +
	"\n" +
	"flags:\n" +
	exportFlags

// exportHelp is the help of export.
const exportHelp = "usage: kortopi export [flags]\n" +
	"\n" +
	"Write the rows of tables of the database as a declaration: a file for each\n" +
	"table, which a plan of the same rows finds equal. An export only reads\n" +
	"the database.\n" +
	"\n" +
	"Name the tables with --table or --schema: an export never writes every\n" +
	"table of a database.\n" +
	"\n" +
	"A table that no file declares gets a new file, <schema>/<table>.csv, or\n" +
	".sql with --format sql. It holds every column of the table but the\n" +
	"generated ones and those that on_insert in kortopi.toml names: remove the\n" +
	"columns that the declaration should not manage.\n" +
	"\n" +
	"A table that a file declares already is written again only with\n" +
	"--overwrite, into that file, in its format, and with its columns.\n" +
	"\n" +
	"flags:\n" +
	exportFlags +
	"\n" +
	connectionHelp +
	"\n" +
	"exit status:\n" +
	"  0   the files were written\n" +
	"  1   the export failed; the error names the files that it wrote\n"

// exportOptions are the flags of export.
type exportOptions struct {
	common
	tables []declaration.TableName
	format declaration.Format
	// formatGiven is true when the user gave --format.
	formatGiven bool
	overwrite   bool
}

// errExportInterrupted is the first line of the error of an export that an
// interrupt stopped.
var errExportInterrupted = errors.New("interrupted: the export was stopped")

// closeError is the error of the close of the session of an export that
// moved every file into place: only the close failed.
type closeError struct {
	err error
}

func (e *closeError) Error() string { return e.err.Error() }

func (e *closeError) Unwrap() error { return e.err }

// runExport runs `kortopi export`.
func runExport(ctx context.Context, args []string, e env) int {
	o, err := parseExport(args)
	if err != nil {
		return flagError(e, err, exportHelp, exportUsage)
	}
	if err := makeExport(ctx, o, e); err != nil {
		// After an interrupt the error still says which files were written. A
		// failure in the moves, in a move or in a write to standard output,
		// and a close that failed after them, are not of the interrupt, which
		// stops nothing there, so they get no line of the interrupt
		// (ADR-0076).
		var failed *export.FailedError
		var closed *closeError
		if ctx.Err() != nil && !errors.As(err, &closed) && (!errors.As(err, &failed) || !failed.InMoves) {
			printError(e.stderr, errExportInterrupted)
			err = afterInterrupt(err, failed)
		}
		printError(e.stderr, err)
		return exitError
	}
	return exitOK
}

// afterInterrupt returns err, the error of an export that an interrupt
// stopped before its moves, as the lines that follow the line of the
// interrupt: the cause, without the error of a step that ended at a
// statement that the session did not send (withoutUnsent), the line of a
// session not ended, and last the outcome, which says which files were
// written, or that none was (ADR-0077). failed is the failure of the export
// that err holds, if any: an error without one came before the writes, and
// gets the outcome of an export that wrote no file.
func afterInterrupt(err error, failed *export.FailedError) error {
	if failed == nil {
		err = &export.FailedError{Err: err, Outcome: export.NothingWritten()}
	}
	return withoutUnsent(err)
}

// withoutUnsent returns err, the error of an export that an interrupt
// stopped, without the error of a step that ended at a statement that the
// session did not send because of the interrupt, which says nothing that the
// line of the interrupt does not (dialect.NotSentAfterInterruptError). The
// session marks the whole error of such a step, which holds nothing else.
// The line of a session that the database did not confirm ended, which the
// close joins to the cause, and the line that says which files were
// written stay, in their order.
//
// The cause of a *export.FailedError loses that error in place, as the
// failure may be part of a larger error, which keeps the rest. Without a
// failure, err loses it, and withoutUnsent returns nil when nothing is left.
func withoutUnsent(err error) error {
	var failed *export.FailedError
	if errors.As(err, &failed) {
		failed.Err = withoutUnsent(failed.Err)
		return err
	}
	errs := []error{err}
	if join, ok := err.(interface{ Unwrap() []error }); ok {
		errs = join.Unwrap()
	}
	var kept []error
	for _, e := range errs {
		if !unsent(e) {
			kept = append(kept, e)
		}
	}
	if len(kept) == len(errs) {
		return err
	}
	return errors.Join(kept...)
}

// unsent reports whether err is the error of a step that ended at a
// statement that the session did not send after an interrupt, as the session
// marks it (dialect.NotSentAfterInterruptError). The mark must be on the
// chain of err alone: an error that joins it to other errors says more than
// the interrupt, and stays.
func unsent(err error) bool {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if _, joins := e.(interface{ Unwrap() []error }); joins {
			return false
		}
	}
	return errors.As(err, new(*dialect.NotSentAfterInterruptError))
}

// parseExport parses the flags of export.
func parseExport(args []string) (exportOptions, error) {
	var o exportOptions
	if err := parse(exportFlagSet(&o), args, "give the data directory with --dir"); err != nil {
		return exportOptions{}, err
	}
	return o, nil
}

// exportFlagSet returns the flags of export, which parsing writes into o.
func exportFlagSet(o *exportOptions) *flag.FlagSet {
	fs := newFlagSet("export")
	o.define(fs)
	o.format = declaration.CSV
	fs.Func("table", "", func(s string) error {
		schema, name, ok := strings.Cut(s, ".")
		if !ok || schema == "" || name == "" || strings.Contains(name, ".") {
			return errors.New("write the table as <schema>.<table>, with one dot")
		}
		o.tables = append(o.tables, declaration.TableName{Schema: schema, Name: name})
		return nil
	})
	fs.Func("format", "", func(s string) error {
		switch s {
		case "csv":
			o.format = declaration.CSV
		case "sql":
			o.format = declaration.SQL
		default:
			return errors.New("give csv or sql")
		}
		o.formatGiven = true
		return nil
	})
	fs.BoolVar(&o.overwrite, "overwrite", false, "")
	return fs
}

// makeExport chooses the dialect, reads the settings and the declaration
// that the data directory holds already, if any, checks the flags against
// them, and only then connects and exports.
func makeExport(ctx context.Context, o exportOptions, e env) (err error) {
	d, err := e.dialects.Choose()
	if err != nil {
		return err
	}
	// The directory may be missing, and the export creates it, but a path to
	// a file is named as such before anything is read under it.
	if err := declaration.CheckDir(o.dir, true); err != nil {
		return err
	}
	settings, err := config.Load(o.dir)
	if err != nil {
		return err
	}
	decl, err := declaration.LoadExisting(o.dir, d.Parser())
	if err != nil {
		return err
	}
	opts := export.Options{Tables: o.tables, Schemas: o.schemas, Format: o.format, FormatGiven: o.formatGiven, Overwrite: o.overwrite, Notes: e.stderr}
	if err := export.Check(decl, opts); err != nil {
		return err
	}
	db, err := o.open(ctx, d, dialect.Options{Dir: decl.Dir, Export: true, Wait: e.stderr, Notes: e.stderr}, e)
	if err != nil {
		return err
	}
	defer func() {
		var failed *export.FailedError
		switch closeErr := closeSession(ctx, db); {
		case closeErr != nil && err == nil:
			err = &closeError{err: closeErr}
		case closeErr != nil && errors.As(err, &failed):
			// The line of a session that the server did not confirm ended
			// comes before the line that says which files were written, the
			// outcome, as it comes before the outcome of an apply (ADR-0043,
			// ADR-0075).
			err = &export.FailedError{Err: withNotEnded(failed.Err, closeErr), Outcome: failed.Outcome, InMoves: failed.InMoves}
		case closeErr != nil:
			err = withNotEnded(err, closeErr)
		}
	}()
	_, err = export.Run(ctx, decl, settings, db, opts, e.stdout)
	return err
}
