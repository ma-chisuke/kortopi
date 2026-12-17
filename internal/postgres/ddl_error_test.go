package postgres

import (
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/plan"
)

// A DDL command of kortopi can have fired the event triggers of the events
// that its command tag raises, with that tag alone: no login, which a
// connection raises, and no sql_drop for a creation (ADR-0082).
func TestCommandTags(t *testing.T) {
	for _, tt := range []struct {
		command string
		events  []string
	}{
		{command: createTable, events: []string{"ddl_command_end", "ddl_command_start"}},
		{command: createTableAs, events: []string{"ddl_command_end", "ddl_command_start"}},
		{command: dropTable, events: []string{"ddl_command_end", "ddl_command_start", "sql_drop"}},
	} {
		tags := commandTags(tt.command)
		if got := slices.Sorted(maps.Keys(tags)); !slices.Equal(got, tt.events) {
			t.Errorf("commandTags(%q) has the events %v, want %v", tt.command, got, tt.events)
		}
		for event, raised := range tags {
			if !slices.Equal(raised, []string{tt.command}) {
				t.Errorf("commandTags(%q)[%q] = %v, want the tag alone", tt.command, event, raised)
			}
		}
	}
}

// The error of a DDL command names the event triggers that can have fired
// for it in a hint after its own text, and is its own text without them.
func TestDDLError(t *testing.T) {
	cause := errors.New("create the temporary table of table app.plans: ERROR: permission denied for table ddl_log (SQLSTATE 42501)")
	e := &ddlError{command: createTableAs, err: cause}
	if e.Error() != cause.Error() || !errors.Is(e, cause) {
		t.Errorf("ddlError without event triggers = %q, want %q", e.Error(), cause.Error())
	}
	e.triggers = []plan.EventTrigger{{Name: "audit", Event: "ddl_command_start"}, {Name: "log_ddl", Event: "ddl_command_end"}}
	want := cause.Error() + " (hint: the event triggers on DDL commands fire for the temporary tables of a run, and these can fire for CREATE TABLE AS: " +
		"audit (ddl_command_start), log_ddl (ddl_command_end))"
	if e.Error() != want {
		t.Errorf("ddlError = %q\nwant %q", e.Error(), want)
	}
}
