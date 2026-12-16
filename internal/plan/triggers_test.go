package plan

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// TriggerLines prints the names of each form, says what the lines under it
// hold, prints the line of the stop also alone, and leaves the event
// triggers out of the plan as SQL (ADR-0081).
func TestTriggerLines(t *testing.T) {
	t.Parallel()

	update := WriteKinds{Update: true}
	all := WriteKinds{Insert: true, Update: true, Delete: true}
	tests := []struct {
		name      string
		triggers  Triggers
		text, sql []string
	}{
		{name: "no names"},
		{
			// A trigger UPDATE OF a compared column whose values stay the same
			// fires in an apply and not in a session that runs the plan as
			// SQL: its relation gets no line there, and the first line says
			// rules.
			name: "each form",
			triggers: Triggers{Tables: []TriggerTable{
				{Name: name("app", "plans"), Names: []Trigger{{Name: "plans_price", Kinds: update}}},
				{Name: name("app", "subs"), Reached: true, Names: []Trigger{{Name: "subs_log", Rule: true, Kinds: all, SQLKinds: all}}},
			}},
			text: []string{
				"The changes can fire these triggers and rules, and the plan does not show what they do:",
				"  app.plans: plans_price (UPDATE)",
				"  app.subs, through a foreign key: rule subs_log (INSERT, UPDATE, DELETE)",
			},
			sql: []string{
				"The changes can fire these rules, and the plan does not show what they do:",
				"  app.subs, through a foreign key: rule subs_log (INSERT, UPDATE, DELETE)",
			},
		},
		{
			// Names sort by bytes, so an upper case letter comes first, and
			// a name that needs quotes, as one with a space, is quoted.
			name: "order and quotes",
			triggers: Triggers{Tables: []TriggerTable{{Name: name("app", "Plans"), Names: []Trigger{
				{Name: "b", Kinds: update, SQLKinds: update},
				{Name: "a", Rule: true, Kinds: update, SQLKinds: update},
				{Name: "B c", Kinds: update, SQLKinds: update},
				{Name: "a", Kinds: update, SQLKinds: update},
			}}}},
			text: []string{
				"The changes can fire these triggers and rules, and the plan does not show what they do:",
				`  app.Plans: "B c" (UPDATE), a (UPDATE), b (UPDATE), rule a (UPDATE)`,
			},
		},
		{
			// The line of the stop follows the names. Without a name, the plan
			// prints none of these lines.
			name: "stopped",
			triggers: Triggers{
				Tables:  []TriggerTable{{Name: name("app", "subs"), Reached: true, Names: []Trigger{{Name: "subs_row", Kinds: all, SQLKinds: all}}}},
				Stopped: true,
			},
			text: []string{
				"The changes can fire these triggers, and the plan does not show what they do:",
				"  app.subs, through a foreign key: subs_row (INSERT, UPDATE, DELETE)",
				"Where the plan cannot tell what a foreign key reaches, the names of the triggers and the rules stop there.",
			},
		},
		{
			// The line of the stop stands also without a name before it.
			name:     "stopped without names",
			triggers: Triggers{Stopped: true},
			text:     []string{"Where the plan cannot tell what a foreign key reaches, the names of the triggers and the rules stop there."},
		},
		{
			// Event triggers alone, by name. The plan as SQL names none: its
			// statements are no DDL commands.
			name:     "events",
			triggers: Triggers{Events: []EventTrigger{{Name: "z", Event: "sql_drop"}, {Name: "Log DDL", Event: "ddl_command_start"}}},
			text:     []string{`The run can fire these event triggers, and the plan does not show what they do: "Log DDL" (ddl_command_start), z (sql_drop).`},
			sql:      []string{},
		},
		{
			// A name that fires only in an apply, the stop, and an event
			// trigger: the plan as SQL keeps the stop alone.
			name: "stopped with events",
			triggers: Triggers{
				Tables:  []TriggerTable{{Name: name("app", "plans"), Names: []Trigger{{Name: "plans_price", Kinds: update}}}},
				Events:  []EventTrigger{{Name: "ddl_audit", Event: "ddl_command_end"}},
				Stopped: true,
			},
			text: []string{
				"The changes can fire these triggers, and the plan does not show what they do:",
				"  app.plans: plans_price (UPDATE)",
				"Where the plan cannot tell what a foreign key reaches, the names of the triggers and the rules stop there.",
				"The run can fire these event triggers, and the plan does not show what they do: ddl_audit (ddl_command_end).",
			},
			sql: []string{"Where the plan cannot tell what a foreign key reaches, the names of the triggers and the rules stop there."},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			want := tt.sql
			if want == nil {
				want = tt.text
			}
			p := &Plan{Triggers: tt.triggers}
			if got := p.TriggerLines(false); !slices.Equal(got, tt.text) {
				t.Errorf("TriggerLines(false) =\n%q\nwant\n%q", got, tt.text)
			}
			if got := p.TriggerLines(true); !slices.Equal(got, want) {
				t.Errorf("TriggerLines(true) =\n%q\nwant\n%q", got, want)
			}
			// NamesTriggers says whether the lines name a trigger or a rule.
			for _, sql := range []bool{false, true} {
				lines := p.TriggerLines(sql)
				names := slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "  ") })
				if got := p.NamesTriggers(sql); got != names {
					t.Errorf("NamesTriggers(%v) = %v, want %v for the lines %q", sql, got, names, lines)
				}
			}
		})
	}
	if got := (*Plan)(nil).TriggerLines(false); got != nil || (*Plan)(nil).NamesTriggers(false) {
		t.Errorf("TriggerLines of no plan = %q, want none", got)
	}
}

// Writing gives each table with a row to write its kinds of write, every
// compared column as set, and those whose values change, in the order of
// the compared columns; a pending table and a table without changes are not
// written.
func TestWriting(t *testing.T) {
	t.Parallel()

	tables := []Table{
		{Name: name("app", "pending"), Mode: config.ModeUpsert, PendingTable: true, DeclaredRows: 3},
		unchangedTable("app", "same"),
		{
			Name: name("app", "plans"), Mode: config.ModeSync, Key: []string{"id"}, Compare: []string{"name", "price", "note"},
			Diff: TableDiff{
				Updates: []Update{
					{Key: values("1"), Changes: []Change{{Column: "note", Old: text("a"), New: text("b")}}},
					{Key: values("2"), Changes: []Change{{Column: "name", Old: text("a"), New: text("b")}}},
				},
				Deletes: []Row{{Key: values("3")}},
			},
		},
		{
			Name: name("app", "codes"), Mode: config.ModeInsert, Key: []string{"code"}, Compare: []string{"name"},
			Diff: TableDiff{Inserts: []Row{{Key: values("a"), Values: values("A")}}},
		},
	}
	want := []TableWrites{
		{Name: name("app", "plans"), Updates: true, Deletes: true, Set: []string{"name", "price", "note"}, Changed: []string{"name", "note"}},
		{Name: name("app", "codes"), Inserts: true},
	}
	if got := Writing(tables); !reflect.DeepEqual(got, want) {
		t.Errorf("Writing() =\n%+v\nwant\n%+v", got, want)
	}
}

// Build asks the database for the names once, after the rest of the plan,
// with what the plan writes, and only for a plan with a row to write. An
// error of the database stops the plan.
func TestBuildTriggers(t *testing.T) {
	t.Parallel()

	names := Triggers{Tables: []TriggerTable{{Name: tableT, Names: []Trigger{{Name: "t_row", Kinds: WriteKinds{Update: true}}}}}}
	db := &fakeDB{
		infos: map[declaration.TableName]TableInfo{tableT: existing([]string{"id"}, "id", "name", "price")},
		diffs: map[declaration.TableName]TableDiff{tableT: {
			Updates: []Update{{Key: values("1"), Changes: []Change{{Column: "price", Old: text("1"), New: text("2")}}}},
			Deletes: []Row{{Key: values("9")}},
		}},
		triggers: names,
	}
	decl := &declaration.Declaration{Tables: []declaration.Table{csvTable(tableT, "id", "name", "price")}}
	settings := config.New(map[declaration.TableName]config.Table{tableT: {Mode: config.ModeSync}})
	p, err := Build(t.Context(), decl, settings, db, Options{})
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	want := [][]TableWrites{{{Name: tableT, Updates: true, Deletes: true, Set: []string{"name", "price"}, Changed: []string{"price"}}}}
	if !reflect.DeepEqual(db.triggerCalls, want) || !reflect.DeepEqual(p.Triggers, names) {
		t.Errorf("Triggers calls = %+v, plan = %+v, want %+v and %+v", db.triggerCalls, p.Triggers, want, names)
	}

	// Without a row to write, Build does not ask.
	db.triggerCalls = nil
	db.diffs = map[declaration.TableName]TableDiff{}
	if p, err := Build(t.Context(), decl, settings, db, Options{}); err != nil || db.triggerCalls != nil || !reflect.DeepEqual(p.Triggers, Triggers{}) {
		t.Errorf("Build() without a row to write: Triggers calls %v, plan %+v, error %v", db.triggerCalls, p, err)
	}

	// An error of the database stops the plan.
	db.diffs = map[declaration.TableName]TableDiff{tableT: {Inserts: []Row{{Key: values("3"), Values: values("c", "3")}}}}
	db.triggersErr = errors.New("connection reset")
	if _, err := Build(t.Context(), decl, settings, db, Options{}); !errors.Is(err, db.triggersErr) {
		t.Errorf("Build() error = %v, want %v", err, db.triggersErr)
	}
}
