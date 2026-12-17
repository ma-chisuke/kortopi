package postgres

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/ma-chisuke/kortopi/internal/plan"
)

// The command tags of the DDL commands of kortopi, which fire the event
// triggers on DDL commands (runTags): the creation of a temporary table with
// columns of its own, the creation of one from a query, and the drop of one.
const (
	createTable   = "CREATE TABLE"
	createTableAs = "CREATE TABLE AS"
	dropTable     = "DROP TABLE"
)

// ddlError is the error of a DDL command of kortopi, the creation or the drop
// of a temporary table, whose command tag is command. An event trigger on
// DDL commands fires for such a command, in the session of the run and with
// its role, so what fails in the function of the trigger fails the command,
// with an error that names neither the trigger nor its event (ADR-0082).
// triggers holds the event triggers that can have fired for the command,
// where the session read them after the error, and the error names them in
// a hint, since the error may have another cause.
type ddlError struct {
	command  string
	err      error
	triggers []plan.EventTrigger
}

func (e *ddlError) Error() string {
	if len(e.triggers) == 0 {
		return e.err.Error()
	}
	return e.err.Error() + " (hint: " + eventTriggersHint(e.command, e.triggers) + ")"
}

// Unwrap returns the error of the command.
func (e *ddlError) Unwrap() error {
	return e.err
}

// eventTriggersHint says that the event triggers on DDL commands fire for
// the temporary tables of a run, and names triggers, which can fire for
// command, each with its event, as a plan names them (ADR-0081).
func eventTriggersHint(command string, triggers []plan.EventTrigger) string {
	names := make([]string, len(triggers))
	for i, e := range triggers {
		names[i] = plan.FormatName(e.Name) + " (" + e.Event + ")"
	}
	return "the event triggers on DDL commands fire for the temporary tables of a run, and these can fire for " + command + ": " +
		strings.Join(names, ", ")
}

// commandTriggers reads through query the event triggers that can have fired
// for the DDL command of kortopi with the command tag command. A read that
// fails reads none, so that the error of the command stays as it was.
func commandTriggers(ctx context.Context, query func(context.Context, string, ...any) (pgx.Rows, error), command string) []plan.EventTrigger {
	triggers, err := eventTriggers(ctx, query, commandTags(command))
	if err != nil {
		return nil
	}
	return triggers
}

// nameEventTriggers gives the error of a DDL command of kortopi that err
// holds the event triggers that can have fired for the command, which it
// reads in the transaction of the session, after the rollback to the
// savepoint of the command. The read runs in a savepoint of its own, so a
// read that fails leaves the transaction as it was, and err too.
func (s *Session) nameEventTriggers(ctx context.Context, err error) {
	var ddl *ddlError
	if !errors.As(err, &ddl) || ddl.triggers != nil {
		return
	}
	var triggers []plan.EventTrigger
	if s.savepoint(ctx, false, func(tx pgx.Tx) error {
		var rerr error
		triggers, rerr = eventTriggers(ctx, tx.Query, commandTags(ddl.command))
		return rerr
	}) == nil {
		ddl.triggers = triggers
	}
}
