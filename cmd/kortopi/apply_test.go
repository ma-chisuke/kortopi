package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/dialect"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

func TestParseApply(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    []string
		want    applyOptions
		wantErr string
	}{
		{name: "defaults", args: nil, want: applyOptions{common: common{dir: "."}, maxDelete: apply.DefaultMaxDelete}},
		{
			name: "every flag",
			args: []string{
				"--dir", "data", "--schema", "app", "--schema", "geo", "--allow-delete", "--max-delete", "7",
				"--host", "db.example.test", "--port", "5433", "--user", "deployer", "--dbname", "shop",
			},
			want: applyOptions{
				common: common{
					dir: "data", schemas: []string{"app", "geo"},
					conn: connection{host: "db.example.test", port: "5433", user: "deployer", dbname: "shop"},
				},
				allowDelete: true, maxDelete: 7, maxDeleteSet: true,
			},
		},
		{name: "deletions without a limit of their own", args: []string{"--allow-delete"}, want: applyOptions{common: common{dir: "."}, allowDelete: true, maxDelete: apply.DefaultMaxDelete}},
		{name: "a limit of 0", args: []string{"--max-delete=0", "--allow-delete"}, want: applyOptions{common: common{dir: "."}, allowDelete: true, maxDelete: 0, maxDeleteSet: true}},
		{name: "a limit without deletions", args: []string{"--max-delete", "5"}, want: applyOptions{common: common{dir: "."}, maxDelete: 5, maxDeleteSet: true}},
		{name: "a limit below 0", args: []string{"--allow-delete", "--max-delete", "-1"},
			wantErr: "invalid value for flag --max-delete: give the largest number of rows to delete, a whole number from 0"},
		{name: "a limit that is not a number", args: []string{"--allow-delete", "--max-delete", "all"},
			wantErr: "invalid value for flag --max-delete: give the largest number of rows to delete, a whole number from 0"},
		{name: "a flag of plan", args: []string{"--exit-code"}, wantErr: "flag provided but not defined: --exit-code"},
		{name: "deletions with a value", args: []string{"--allow-delete=true"}, want: applyOptions{common: common{dir: "."}, allowDelete: true, maxDelete: apply.DefaultMaxDelete}},
		{name: "deletions with a bad value", args: []string{"--allow-delete=yes please"},
			wantErr: "invalid value for flag --allow-delete: give the flag alone, or --allow-delete=true or --allow-delete=false"},
		{name: "positional argument", args: []string{"data"}, wantErr: `apply takes no arguments, but got "data": give the data directory with --dir`},
		{name: "database that is a URL", args: []string{"--dbname", "postgresql://app:secret@db/prod"},
			wantErr: "invalid value for flag --dbname: it takes only the name of the database, not a connection string: " +
				"give the other settings in the environment variables of libpq, such as PGHOST and PGPASSWORD"},
		{name: "help", args: []string{"--help"}, wantErr: "flag: help requested"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseApply(tt.args)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Errorf("parseApply(%q) error = %v, want %q", tt.args, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseApply(%q) error = %v", tt.args, err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseApply(%q) = %+v, want %+v", tt.args, got, tt.want)
			}
		})
	}
}

var (
	// syncPlans makes app.plans a table of mode sync.
	syncPlans = map[string]string{"kortopi.toml": "[tables.\"app.plans\"]\nmode = \"sync\"\n"}

	// goldAndOld is the difference of a database that lacks the plan Gold
	// and holds a plan 3 that the declaration lacks.
	goldAndOld = map[declaration.TableName]plan.TableDiff{plans: {
		Inserts: []plan.Row{{Key: []plan.Value{{Text: "2"}}, Values: []plan.Value{{Text: "Gold"}}}},
		Deletes: []plan.Row{{Key: []plan.Value{{Text: "3"}}}},
	}}
)

// planOfGoldAndOld is the plan of goldAndOld with app.plans in mode sync.
const planOfGoldAndOld = "app.plans (sync, key: id)\n" +
	"  + id=2  name=Gold\n" +
	"  - id=3\n" +
	"  1 to insert, 0 to update, 1 to delete\n" +
	"\n" +
	"Plan: 1 to insert, 0 to update, 1 to delete in 2 tables.\n" +
	"1 table without changes is not shown.\n"

var (
	// labels and totals are tables that the trigger of a deletion changes,
	// and unplannedPlans names them in allow_unplanned_changes, with
	// shop.archive, which the database does not have (ADR-0051).
	labels, totals = declaration.TableName{Schema: "shop", Name: "labels"}, declaration.TableName{Schema: "shop", Name: "totals"}
	noArchive      = map[declaration.TableName]bool{{Schema: "shop", Name: "archive"}: true}
	unplannedPlans = map[string]string{
		"kortopi.toml": "allow_unplanned_changes = [\"shop.totals\", \"shop.labels\", \"shop.archive\"]\n\n[tables.\"app.plans\"]\nmode = \"sync\"\n",
	}
)

// planOfGoldAndOldWithUnplanned is the plan of goldAndOld with the settings
// of unplannedPlans, when the database does not have shop.archive.
const planOfGoldAndOldWithUnplanned = "app.plans (sync, key: id)\n" +
	"  + id=2  name=Gold\n" +
	"  - id=3\n" +
	"  1 to insert, 0 to update, 1 to delete\n" +
	"\n" +
	"Plan: 1 to insert, 0 to update, 1 to delete in 2 tables.\n" +
	"The writes may also delete, update, or insert rows of shop.labels and shop.totals beyond what the plan shows, which allow_unplanned_changes in kortopi.toml allows.\n" +
	"The database has no table shop.archive, which allow_unplanned_changes in kortopi.toml names.\n" +
	"1 table without changes is not shown.\n"

// renamedPlan is the difference of a database whose plan 1 has another
// name, Bronze.
var renamedPlan = map[declaration.TableName]plan.TableDiff{plans: {
	Updates: []plan.Update{{Key: []plan.Value{{Text: "1"}}, Changes: []plan.Change{{Column: "name", Old: plan.Value{Text: "Bronze"}, New: plan.Value{Text: "Basic"}}}}},
}}

// planOfRenamed is the plan of renamedPlan, with app.plans in mode upsert.
const planOfRenamed = "app.plans (upsert, key: id)\n" +
	"  ~ id=1  name: Bronze -> Basic\n" +
	"  0 to insert, 1 to update\n" +
	"\n" +
	"Plan: 0 to insert, 1 to update, 0 to delete in 2 tables.\n" +
	"1 table without changes is not shown.\n"

// planOfGold is the plan of newPlan, with app.plans in mode upsert.
const planOfGold = "app.plans (upsert, key: id)\n" +
	"  + id=2  name=Gold\n" +
	"  1 to insert, 0 to update\n" +
	"\n" +
	"Plan: 1 to insert, 0 to update, 0 to delete in 2 tables.\n" +
	"1 table without changes is not shown.\n"

func TestRunApply(t *testing.T) {
	t.Parallel()

	errDB := errors.New("connection reset")
	diffs := []string{"Diff app.plans", "Diff geo.countries"}
	nothingChanged := "kortopi: nothing was changed\n"
	tests := []struct {
		name       string
		files      map[string]string
		args       []string
		session    *fakeSession
		connectErr error
		wantCode   int
		wantStdout string
		// wantStderr is the whole error output.
		wantStderr string
		// wantCalls is checked when it is not nil.
		wantCalls []string
		// outcomeUnknown is true when the run may have changed the database.
		outcomeUnknown bool
	}{
		{
			name:       "nothing to change",
			files:      twoTables,
			session:    &fakeSession{},
			wantCode:   exitOK,
			wantStdout: "No changes. The database matches the declaration.\n",
			wantCalls:  diffs,
		},
		{
			// The apply prints the lines of the stored rows that the
			// declaration lacks with its plan, and does nothing with them
			// (ADR-0046).
			name:     "nothing to change but stored rows that the declaration lacks",
			files:    twoTables,
			session:  &fakeSession{diffs: map[declaration.TableName]plan.TableDiff{countries: {Undeclared: 3}}},
			wantCode: exitOK,
			wantStdout: "No changes. There is nothing to apply.\n" +
				"geo.countries: 3 stored rows are not declared, which mode upsert does not delete\n" +
				"Not declared: 3 stored rows in 1 table, which mode upsert does not delete.\n",
			wantCalls: diffs,
		},
		{
			name:       "changes",
			files:      twoTables,
			session:    &fakeSession{diffs: newPlan},
			wantCode:   exitOK,
			wantStdout: planOfGold + "\nApplied: 1 inserted, 0 updated, 0 deleted.\n",
			wantCalls:  append(diffs, "PrepareWrites", "ForeignKeys", "Insert app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries", "PrepareCommit", "Commit"),
		},
		{
			// The plan that the apply prints names the triggers and the event
			// triggers that its run can fire, before the summary (ADR-0081).
			name:       "changes with triggers",
			files:      twoTables,
			session:    &fakeSession{diffs: newPlan, triggers: plansTriggers},
			wantCode:   exitOK,
			wantStdout: strings.Replace(planOfGold, "1 table without", plansTriggerLines+"1 table without", 1) + "\nApplied: 1 inserted, 0 updated, 0 deleted.\n",
			wantCalls:  append(diffs, "PrepareWrites", "ForeignKeys", "Insert app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries", "PrepareCommit", "Commit"),
		},
		{
			name:     "deletions left out",
			files:    with(twoTables, syncPlans),
			session:  &fakeSession{diffs: goldAndOld},
			wantCode: exitOK,
			wantStdout: planOfGoldAndOld +
				"\n" +
				"Applied: 1 inserted, 0 updated, 0 deleted.\n" +
				"Not deleted: 1 row of 1 table. Run apply with --allow-delete to delete it.\n",
			wantCalls: append(diffs, "PrepareWrites", "ForeignKeys", "Insert app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries", "PrepareCommit", "Commit"),
		},
		{
			// A trigger deleted the row that the declaration lacks and added
			// another (ADR-0042): the counts of the database show both.
			name:       "deletions left out, and a row deleted and another added",
			files:      with(twoTables, syncPlans),
			session:    &fakeSession{diffs: goldAndOld, counted: map[declaration.TableName]apply.Written{plans: {Deleted: 1, Inserted: 2}}},
			wantCode:   exitError,
			wantStdout: planOfGoldAndOld,
			wantStderr: "kortopi: {dir}/app/plans.csv: after the writes of the apply, table app.plans holds as many rows that the declaration lacks as the plan shows, " +
				"but the transaction deleted 1 row of the table and inserted 2 rows into it, by the counts of the database, and the plan inserts 1: " +
				"an apply without --allow-delete deletes no row of a table of mode sync and inserts into it only the rows that its plan shows, " +
				"so a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger deleted or inserted rows of the table, " +
				"and the apply stops before its commit: find what deletes or inserts rows of table app.plans, " +
				"among the triggers, the rules, and the event triggers that the plan names, and change it, " +
				`or give the table mode upsert in [tables."app.plans"] of {dir}/kortopi.toml, which leaves the rows that the declaration lacks to other writes` + "\n" +
				nothingChanged,
			wantCalls: append(diffs, "PrepareWrites", "ForeignKeys", "Insert app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries"),
		},
		{
			name:     "only deletions, left out",
			files:    with(twoTables, syncPlans),
			session:  &fakeSession{diffs: map[declaration.TableName]plan.TableDiff{plans: {Deletes: goldAndOld[plans].Deletes}}},
			wantCode: exitOK,
			wantStdout: "app.plans (sync, key: id)\n" +
				"  - id=3\n" +
				"  0 to insert, 0 to update, 1 to delete\n" +
				"\n" +
				"Plan: 0 to insert, 0 to update, 1 to delete in 2 tables.\n" +
				"1 table without changes is not shown.\n" +
				"\n" +
				"Not deleted: 1 row of 1 table. The plan holds nothing else to write, so nothing was written. Run apply with --allow-delete to delete it.\n",
			wantCalls: diffs,
		},
		{
			name:       "deletions allowed",
			files:      with(twoTables, syncPlans),
			args:       []string{"--allow-delete"},
			session:    &fakeSession{diffs: goldAndOld},
			wantCode:   exitOK,
			wantStdout: planOfGoldAndOld + "\nApplied: 1 inserted, 0 updated, 1 deleted.\n",
			wantCalls:  append(diffs, "PrepareWrites deletes", "ForeignKeys", "Insert app.plans", "Delete app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries", "PrepareCommit", "Commit"),
		},
		{
			// The plan names the tables of allow_unplanned_changes, and the
			// apply says what the deletions did beyond the plan there
			// (ADR-0051).
			name:     "deletions with unplanned changes",
			files:    with(twoTables, unplannedPlans),
			args:     []string{"--allow-delete"},
			session:  &fakeSession{diffs: goldAndOld, missing: noArchive, beyond: []apply.Unplanned{{Table: labels, Deleted: 2}, {Table: totals, Updates: 1}}},
			wantCode: exitOK,
			wantStdout: planOfGoldAndOldWithUnplanned +
				"\nApplied: 1 inserted, 0 updated, 1 deleted.\n" +
				"Unplanned changes in shop.labels, by the counts of the database: 2 deletions.\n" +
				"Unplanned changes in shop.totals, by the counts of the database: 1 update.\n",
			wantCalls: append(diffs, "PrepareWrites deletes", "ForeignKeys", "Insert app.plans", "Delete app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries", "PrepareCommit", "Commit"),
		},
		{
			// The rows that the deletions deleted beyond the plan pass the
			// limit after the deletions: the apply stops before its commit.
			name:       "unplanned deletions over the limit",
			files:      with(twoTables, unplannedPlans),
			args:       []string{"--allow-delete", "--max-delete", "2"},
			session:    &fakeSession{diffs: goldAndOld, missing: noArchive, beyond: []apply.Unplanned{{Table: labels, Deleted: 2}, {Table: totals, Updates: 1}}},
			wantCode:   exitError,
			wantStdout: planOfGoldAndOldWithUnplanned,
			wantStderr: "kortopi: the deletions of the apply come to 3, more than the limit of 2: 1 row of app.plans to delete, " +
				"and 2 deletions beyond the plan in tables that allow_unplanned_changes names, by the counts of the database (2 in shop.labels), " +
				"so the apply stops before its commit: a count of the database can exceed the rows that are gone, " +
				"since it holds what a block of a trigger rolled back and both halves of a move between partitions: " +
				"check the triggers and the rules that delete rows of these tables, and if the deletions are right, raise the limit with --max-delete 3\n" + nothingChanged,
			wantCalls: append(diffs, "PrepareWrites deletes", "ForeignKeys", "Insert app.plans", "Delete app.plans", "CheckCounts"),
		},
		{
			// Without --allow-delete, the plan says the same, and the apply
			// checks the counts of its writes all the same (ADR-0084).
			name:     "deletions left out with unplanned changes",
			files:    with(twoTables, unplannedPlans),
			session:  &fakeSession{diffs: goldAndOld, missing: noArchive, beyond: []apply.Unplanned{{Table: labels, Deleted: 2}}},
			wantCode: exitOK,
			wantStdout: planOfGoldAndOldWithUnplanned +
				"\n" +
				"Applied: 1 inserted, 0 updated, 0 deleted.\n" +
				"Unplanned changes in shop.labels, by the counts of the database: 2 deletions.\n" +
				"Not deleted: 1 row of 1 table. Run apply with --allow-delete to delete it.\n",
			wantCalls: append(diffs, "PrepareWrites", "ForeignKeys", "Insert app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries", "PrepareCommit", "Commit"),
		},
		{
			// --max-delete without --allow-delete is valid where the settings
			// name a table, whose deletions beyond the plan count against it
			// (ADR-0084). The rows of the plan do not.
			name:       "unplanned deletions over the limit, without --allow-delete",
			files:      with(twoTables, unplannedPlans),
			args:       []string{"--max-delete", "1"},
			session:    &fakeSession{diffs: goldAndOld, missing: noArchive, beyond: []apply.Unplanned{{Table: labels, Deleted: 2}}},
			wantCode:   exitError,
			wantStdout: planOfGoldAndOldWithUnplanned,
			wantStderr: "kortopi: the deletions of the apply come to 2, more than the limit of 1: " +
				"2 deletions beyond the plan in tables that allow_unplanned_changes names, by the counts of the database (2 in shop.labels), " +
				"so the apply stops before its commit: a count of the database can exceed the rows that are gone, " +
				"since it holds what a block of a trigger rolled back and both halves of a move between partitions: " +
				"check the triggers and the rules that delete rows of these tables, and if the deletions are right, raise the limit with --max-delete 2\n" + nothingChanged,
			wantCalls: append(diffs, "PrepareWrites", "ForeignKeys", "Insert app.plans", "CheckCounts"),
		},
		{
			name:       "deletions over the limit",
			files:      with(twoTables, syncPlans),
			args:       []string{"--allow-delete", "--max-delete", "0"},
			session:    &fakeSession{diffs: goldAndOld},
			wantCode:   exitError,
			wantStdout: planOfGoldAndOld,
			wantStderr: "kortopi: the apply would delete 1 row, more than the limit of 0: 1 row of app.plans to delete: " +
				"check the rows to delete with kortopi plan, and if they are right, raise the limit with --max-delete 1\n" + nothingChanged,
			wantCalls: diffs,
		},
		{
			name:       "a table that waits for the schema change",
			files:      twoTables,
			session:    &fakeSession{missing: map[declaration.TableName]bool{countries: true}},
			wantCode:   exitError,
			wantStderr: "kortopi: table geo.countries does not exist in the database yet: apply the schema change first, and then the rows\n" + nothingChanged,
			wantCalls:  []string{"Diff app.plans", "CountRows geo.countries"},
		},
		{
			name:       "a mistake in a file",
			files:      with(twoTables, map[string]string{"geo/regions.csv": "id,id\n"}),
			wantCode:   exitError,
			wantStderr: `the header names the column "id" twice`,
		},
		{
			name:       "the connection fails",
			files:      twoTables,
			connectErr: errors.New("connect to the database: connection refused"),
			wantCode:   exitError,
			wantStderr: "kortopi: connect to the database: connection refused\n" + nothingChanged,
		},
		{
			name:       "a statement fails",
			files:      twoTables,
			session:    &fakeSession{diffs: newPlan, fail: map[string]error{"Insert app.plans": errDB}},
			wantCode:   exitError,
			wantStdout: planOfGold,
			wantStderr: "kortopi: connection reset\n" + nothingChanged,
			wantCalls:  append(diffs, "PrepareWrites", "ForeignKeys", "Insert app.plans"),
		},
		{
			name:       "the commit fails",
			files:      twoTables,
			session:    &fakeSession{diffs: newPlan, fail: map[string]error{"Commit": errDB}},
			wantCode:   exitError,
			wantStdout: planOfGold,
			wantStderr: "kortopi: connection reset\n" + nothingChanged,
			wantCalls:  append(diffs, "PrepareWrites", "ForeignKeys", "Insert app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries", "PrepareCommit", "Commit"),
		},
		{
			// The sequence of a column that the apply writes values into
			// moves last before the commit (ADR-0045).
			name:  "a sequence that moves",
			files: twoTables,
			session: &fakeSession{diffs: newPlan, sequences: map[declaration.TableName][]plan.Sequence{plans: {
				{Column: "id", Name: plan.SequenceName{Schema: "app", Name: "plans_id_seq"}, Next: "2", Goal: "3"},
			}}},
			wantCode: exitOK,
			wantStdout: strings.Replace(planOfGold, "  1 to insert, 0 to update\n", "  1 to insert, 0 to update\n  sequence app.plans_id_seq of column id: next value 2 -> 3\n", 1) +
				"\nApplied: 1 inserted, 0 updated, 0 deleted.\n" +
				"Sequence app.plans_id_seq of app.plans (id): next value 2 -> 3.\n",
			wantCalls: append(diffs, "PrepareWrites", "ForeignKeys", "Insert app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries", "MoveSequences app.plans", "PrepareCommit", "Commit"),
		},
		{
			// A rollback does not move a sequence back, so the last line
			// names the sequences that moved before the commit failed.
			name:  "the commit fails after a sequence moved",
			files: twoTables,
			session: &fakeSession{
				diffs: newPlan,
				sequences: map[declaration.TableName][]plan.Sequence{plans: {
					{Column: "id", Name: plan.SequenceName{Schema: "app", Name: "plans_id_seq"}, Next: "2", Goal: "3"},
				}},
				fail: map[string]error{"Commit": errDB},
			},
			wantCode:   exitError,
			wantStdout: strings.Replace(planOfGold, "  1 to insert, 0 to update\n", "  1 to insert, 0 to update\n  sequence app.plans_id_seq of column id: next value 2 -> 3\n", 1),
			wantStderr: "kortopi: connection reset\n" +
				"kortopi: nothing was changed but the sequences that the apply had moved before its commit, which a rollback does not move back, " +
				"so they only skip values: app.plans_id_seq to next value 3\n",
			wantCalls: append(diffs, "PrepareWrites", "ForeignKeys", "Insert app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries", "MoveSequences app.plans", "PrepareCommit", "Commit"),
		},
		{
			// A move that an interrupt stopped before the apply could read
			// the sequence again may have moved it forward, and the last
			// line says so.
			name:  "a move that may have moved the sequence",
			files: twoTables,
			session: &fakeSession{
				diffs: newPlan,
				sequences: map[declaration.TableName][]plan.Sequence{plans: {
					{Column: "id", Name: plan.SequenceName{Schema: "app", Name: "plans_id_seq"}, Next: "2", Goal: "3"},
				}},
				moved: map[declaration.TableName][]plan.Sequence{plans: {
					{Column: "id", Name: plan.SequenceName{Schema: "app", Name: "plans_id_seq"}, Next: "2", Goal: "3", Unknown: true},
				}},
				fail: map[string]error{"MoveSequences app.plans": errDB},
			},
			wantCode:   exitError,
			wantStdout: strings.Replace(planOfGold, "  1 to insert, 0 to update\n", "  1 to insert, 0 to update\n  sequence app.plans_id_seq of column id: next value 2 -> 3\n", 1),
			wantStderr: "kortopi: connection reset\n" +
				"kortopi: nothing was changed but the sequences that the apply had moved before its commit, which a rollback does not move back, " +
				"so they only skip values: app.plans_id_seq, which may have moved forward\n",
			wantCalls: append(diffs, "PrepareWrites", "ForeignKeys", "Insert app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries", "MoveSequences app.plans"),
		},
		{
			// A sequence that the role may not move stays, and a note on
			// standard error says what to do after the commit (ADR-0045).
			name:  "a sequence that the role may not move",
			files: twoTables,
			session: &fakeSession{diffs: newPlan, sequences: map[declaration.TableName][]plan.Sequence{plans: {{
				Column: "id", Name: plan.SequenceName{Schema: "app", Name: "plans_id_seq"}, Next: "2", Goal: "3",
				Stays: "the role may not take values from the sequence", Advice: "grant the role USAGE on sequence app.plans_id_seq",
			}}}},
			wantCode: exitOK,
			wantStdout: strings.Replace(planOfGold, "  1 to insert, 0 to update\n", "  1 to insert, 0 to update\n"+
				"  sequence app.plans_id_seq of column id: next value 2, not moved to 3: the role may not take values from the sequence: "+
				"grant the role USAGE on sequence app.plans_id_seq\n", 1) +
				"\nApplied: 1 inserted, 0 updated, 0 deleted.\n" +
				"Sequence app.plans_id_seq of app.plans (id): next value 2, not moved to 3: the role may not take values from the sequence.\n",
			wantStderr: "note: sequence app.plans_id_seq of column id of table app.plans: next value 2, not moved to 3: " +
				"the role may not take values from the sequence: grant the role USAGE on sequence app.plans_id_seq\n",
			wantCalls: append(diffs, "PrepareWrites", "ForeignKeys", "Insert app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries", "MoveSequences app.plans", "PrepareCommit", "Commit"),
		},
		{
			// Whether or not the commit was made, the sequences that moved
			// before it stay moved.
			name:  "the outcome of the commit is not known after a sequence moved",
			files: twoTables,
			session: &fakeSession{
				diffs: newPlan,
				sequences: map[declaration.TableName][]plan.Sequence{plans: {
					{Column: "id", Name: plan.SequenceName{Schema: "app", Name: "plans_id_seq"}, Next: "2", Goal: "3"},
				}},
				fail: map[string]error{"Commit": fmt.Errorf("commit the apply: %w", apply.ErrUnknownOutcome)},
			},
			wantCode:   exitError,
			wantStdout: strings.Replace(planOfGold, "  1 to insert, 0 to update\n", "  1 to insert, 0 to update\n  sequence app.plans_id_seq of column id: next value 2 -> 3\n", 1),
			wantStderr: "kortopi: commit the apply: " + apply.ErrUnknownOutcome.Error() + "\n" +
				"kortopi: whether or not the commit was made, the sequences that the apply had moved before it stay moved, " +
				"which only skips values: app.plans_id_seq to next value 3\n",
			wantCalls:      append(diffs, "PrepareWrites", "ForeignKeys", "Insert app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries", "MoveSequences app.plans", "PrepareCommit", "Commit"),
			outcomeUnknown: true,
		},
		{
			// If the commit was made, the sequences that the apply left
			// behind need their moves: a note gives each, with its statement.
			name:  "the outcome of the commit is not known after a sequence stayed behind",
			files: twoTables,
			session: &fakeSession{
				diffs: newPlan,
				sequences: map[declaration.TableName][]plan.Sequence{plans: {
					{Column: "id", Name: plan.SequenceName{Schema: "app", Name: "plans_id_seq"}, Next: "2", Goal: "3"},
				}},
				moved: map[declaration.TableName][]plan.Sequence{plans: {{
					Column: "id", Name: plan.SequenceName{Schema: "app", Name: "plans_id_seq"}, Next: "2", Goal: "3", After: "2",
					Stays: "the statement that moves it failed: lock timeout", Advice: "take 1 value from it, with SELECT 1",
				}}},
				fail: map[string]error{"Commit": fmt.Errorf("commit the apply: %w", apply.ErrUnknownOutcome)},
			},
			wantCode:   exitError,
			wantStdout: strings.Replace(planOfGold, "  1 to insert, 0 to update\n", "  1 to insert, 0 to update\n  sequence app.plans_id_seq of column id: next value 2 -> 3\n", 1),
			wantStderr: "kortopi: commit the apply: " + apply.ErrUnknownOutcome.Error() + "\n" +
				"note: if the commit was made, sequence app.plans_id_seq of column id of table app.plans: next value 2, not moved to 3: " +
				"the statement that moves it failed: lock timeout: take 1 value from it, with SELECT 1\n",
			wantCalls:      append(diffs, "PrepareWrites", "ForeignKeys", "Insert app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries", "MoveSequences app.plans", "PrepareCommit", "Commit"),
			outcomeUnknown: true,
		},
		{
			name:  "the outcome of the commit is not known",
			files: twoTables,
			session: &fakeSession{diffs: newPlan, fail: map[string]error{
				"Commit": fmt.Errorf("commit the apply: %w", apply.ErrUnknownOutcome),
			}},
			wantCode:       exitError,
			wantStdout:     planOfGold,
			wantStderr:     "kortopi: commit the apply: " + apply.ErrUnknownOutcome.Error() + "\n",
			wantCalls:      append(diffs, "PrepareWrites", "ForeignKeys", "Insert app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries", "PrepareCommit", "Commit"),
			outcomeUnknown: true,
		},
		{
			name:       "closing fails after the commit",
			files:      twoTables,
			session:    &fakeSession{diffs: newPlan, closeErr: errDB},
			wantCode:   exitOK,
			wantStdout: planOfGold + "\nApplied: 1 inserted, 0 updated, 0 deleted.\n",
			wantStderr: "kortopi: the apply committed its changes, but closing the connection failed: connection reset\n",
		},
		{
			// The other writes of the apply had updated the row already,
			// and the comparison before the commit found the tables as
			// declared (ADR-0042).
			name:     "an update that found fewer rows to update than the plan shows",
			files:    twoTables,
			session:  &fakeSession{diffs: renamedPlan, written: map[string]int{"Update app.plans": 0}},
			wantCode: exitOK,
			wantStdout: planOfRenamed + "\nApplied: 0 inserted, 0 updated, 0 deleted.\n" +
				"Fewer than planned: 1 row to update of app.plans held its declared values already, after the other writes of the apply.\n",
			wantCalls: append(diffs, "PrepareWrites", "ForeignKeys", "Update app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries", "PrepareCommit", "Commit"),
		},
		{
			// A commit whose statements wrote no row is a commit all the
			// same: closing the connection after it does not undo it.
			name:     "closing fails after a commit that wrote no row",
			files:    twoTables,
			session:  &fakeSession{diffs: renamedPlan, written: map[string]int{"Update app.plans": 0}, closeErr: errDB},
			wantCode: exitOK,
			wantStdout: planOfRenamed + "\nApplied: 0 inserted, 0 updated, 0 deleted.\n" +
				"Fewer than planned: 1 row to update of app.plans held its declared values already, after the other writes of the apply.\n",
			wantStderr: "kortopi: the apply committed its changes, but closing the connection failed: connection reset\n",
		},
		{
			// In a table of mode upsert without values of on_insert, the
			// comparison before the commit reads every declared value of the
			// row that another write inserted first, and the apply goes on
			// (ADR-0084).
			name:     "an insert that found fewer rows to insert than the plan shows",
			files:    twoTables,
			session:  &fakeSession{diffs: newPlan, written: map[string]int{"Insert app.plans": 0}},
			wantCode: exitOK,
			wantStdout: planOfGold + "\nApplied: 0 inserted, 0 updated, 0 deleted.\n" +
				"Fewer than planned: 1 row to insert into app.plans was there already, after the other writes of the apply.\n",
			wantCalls: append(diffs, "PrepareWrites", "ForeignKeys", "Insert app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries", "PrepareCommit", "Commit"),
		},
		{
			// In a table of mode insert, the comparison does not read the
			// stored rows, and the insert keeps its strict count.
			name:       "an insert into a table of mode insert that found fewer rows to insert than the plan shows",
			files:      with(twoTables, map[string]string{"kortopi.toml": "[tables.\"app.plans\"]\nmode = \"insert\"\n"}),
			session:    &fakeSession{diffs: newPlan, written: map[string]int{"Insert app.plans": 0}},
			wantCode:   exitError,
			wantStdout: strings.Replace(strings.Replace(planOfGold, "(upsert, key: id)", "(insert, key: id)", 1), "1 to insert, 0 to update\n", "1 to insert\n", 1),
			wantStderr: "kortopi: the insert into table app.plans found 0 rows to insert, but the plan has 1: " +
				"another write of the apply had written declared rows of the table before the insert, " +
				"and the comparison before the commit cannot tell whether they hold the values that the insert would give, " +
				"since the table has mode insert, whose values beyond the key the comparison does not read, so the apply stops: " +
				"change the trigger or the rule that writes rows of table app.plans while the apply writes, " +
				"or, where an action ON UPDATE of a foreign key wrote them by changing a column of the match key, " +
				"change the referenced key with an UPDATE of your own before the apply, which the action follows, " +
				"or leave the table out of the declaration\n" + nothingChanged,
			wantCalls: append(diffs, "PrepareWrites", "ForeignKeys", "Insert app.plans"),
		},
		{
			// An apply writes only the rows that its plan shows (ADR-0042).
			name:       "an update that found more rows to update than the plan shows",
			files:      twoTables,
			session:    &fakeSession{diffs: renamedPlan, written: map[string]int{"Update app.plans": 2}},
			wantCode:   exitError,
			wantStdout: planOfRenamed,
			wantStderr: "kortopi: the update of table app.plans found 2 rows that differ from the declaration, but the plan has 1: " +
				"another write of the apply changed declared rows of the table after the plan, through a trigger of this table or of another, " +
				"or a cascade or another action of a foreign key, and an apply writes only the rows that its plan shows, so it stops: " +
				"declare the values that those writes give, or change the trigger or the foreign key\n" + nothingChanged,
			wantCalls: append(diffs, "PrepareWrites", "ForeignKeys", "Update app.plans"),
		},
		{
			name:  "a difference that is left after the writes",
			files: twoTables,
			session: &fakeSession{diffs: renamedPlan, written: map[string]int{"Update app.plans": 0}, left: map[declaration.TableName]plan.TableDiff{
				plans: renamedPlan[plans],
			}},
			wantCode:   exitError,
			wantStdout: planOfRenamed,
			wantStderr: "kortopi: {dir}/app/plans.csv: after the writes of the apply, table app.plans still differs from the declaration in 1 row to update: " +
				"~ id=1  name: Bronze -> Basic: declare each value as the table stores it after the writes, or leave its column out of {dir}/app/plans.csv, " +
				`and give the column a value in on_insert of [tables."app.plans"] in {dir}/kortopi.toml if new rows need one` + "\n" +
				"kortopi: the database did something else with the writes of the apply than the declaration says, so the apply stops before its commit: " +
				"a trigger that changes the values that a write gives, skips a row, or writes rows of a declared table, " +
				"the cascade or another action of a foreign key, or a rule created after the plan can do that, " +
				"and the writes that found fewer rows than the plan shows are the place to look first: " +
				"the update of table app.plans wrote 0 rows, and the plan has 1\n" + nothingChanged,
			wantCalls: append(diffs, "PrepareWrites", "ForeignKeys", "Update app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries"),
		},
		{
			name:       "closing fails without a commit",
			files:      twoTables,
			session:    &fakeSession{closeErr: errDB},
			wantCode:   exitError,
			wantStdout: "No changes. The database matches the declaration.\n",
			wantStderr: "kortopi: connection reset\n" + nothingChanged,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := writeFiles(t, tt.files)
			fd := &fakeDialect{session: tt.session, err: tt.connectErr}
			var stdout, stderr strings.Builder
			args := append([]string{"apply", "--dir", dir}, tt.args...)
			code := run(t.Context(), args, env{stdout: &stdout, stderr: &stderr, dialects: fd.registry(t)})

			if code != tt.wantCode {
				t.Errorf("kortopi apply exit status = %d, want %d (stderr %q)", code, tt.wantCode, stderr.String())
			}
			if stdout.String() != tt.wantStdout {
				t.Errorf("kortopi apply stdout =\n%s\nwant\n%s", stdout.String(), tt.wantStdout)
			}
			// The last line says that nothing was changed, but for sequences
			// that moved before a failed commit, which it names after "but".
			lines := strings.Split(strings.TrimSuffix(stderr.String(), "\n"), "\n")
			if last := lines[len(lines)-1] + "\n"; code == exitError && !tt.outcomeUnknown &&
				last != nothingChanged && !strings.HasPrefix(last, strings.TrimSuffix(nothingChanged, "\n")+" but the sequences ") {
				t.Errorf("kortopi apply stderr =\n%s\nwant the last line %q", stderr.String(), nothingChanged)
			}
			wantStderr := strings.ReplaceAll(tt.wantStderr, "{dir}/", dir+string(filepath.Separator))
			if !strings.Contains(stderr.String(), wantStderr) || wantStderr == "" && stderr.Len() > 0 ||
				strings.HasPrefix(wantStderr, "kortopi: ") && stderr.String() != wantStderr {
				t.Errorf("kortopi apply stderr =\n%s\nwant\n%s", stderr.String(), wantStderr)
			}
			if tt.wantCalls != nil && !reflect.DeepEqual(tt.session.calls, tt.wantCalls) {
				t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(tt.session.calls, "\n"), strings.Join(tt.wantCalls, "\n"))
			}
			if fd.calls > 0 {
				// The notes of the server go to stderr, through the hold of the
				// commit (heldNotes).
				notes, held := fd.opts.Notes.(*heldNotes)
				if !fd.opts.Apply || gated(fd.opts.Wait) != &stderr || !held || gated(notes.w) != &stderr || fd.opts.Dir != dir {
					t.Errorf("kortopi apply connected to %+v, want a session for an apply in %s that tells on stderr that it waits, and the warnings of the server", fd.opts, dir)
				}
				if tt.session != nil && !tt.session.closed && tt.session.closeErr == nil {
					t.Error("kortopi apply left the session open")
				}
			}
		})
	}
}

// A write that the database refused before an interrupt came, whose error
// the session finished after it, ends the apply with that error, and not
// with the interrupt, which did not stop the write (ADR-0055).
func TestRunApplyFailedBeforeAnInterrupt(t *testing.T) {
	t.Parallel()

	dir := writeFiles(t, twoTables)
	ctx, cancel := context.WithCancel(t.Context())
	refused := errors.New(`insert into table app.plans: duplicate key value violates unique constraint "plans_name_key": another declared row: change the declared value`)
	s := &fakeSession{diffs: newPlan, fail: map[string]error{"Insert app.plans": &dialect.FailedBeforeInterruptError{Err: refused}}, after: func(call string) {
		if call == "Insert app.plans" {
			cancel()
		}
	}}
	fd := &fakeDialect{session: s}
	var stdout, stderr strings.Builder
	code := run(ctx, []string{"apply", "--dir", dir}, env{stdout: &stdout, stderr: &stderr, dialects: fd.registry(t)})

	if want := "kortopi: " + refused.Error() + "\nkortopi: nothing was changed\n"; code != exitError || stderr.String() != want {
		t.Errorf("kortopi apply = %d, stderr %q, want %d, stderr %q", code, stderr.String(), exitError, want)
	}
}

// An interrupt during the writes stops the apply before the commit, and the
// session is still closed.
func TestRunApplyInterrupted(t *testing.T) {
	t.Parallel()

	dir := writeFiles(t, twoTables)
	ctx, cancel := context.WithCancel(t.Context())
	s := &fakeSession{diffs: newPlan, after: func(call string) {
		if call == "Insert app.plans" {
			cancel()
		}
	}}
	fd := &fakeDialect{session: s}
	var stdout, stderr strings.Builder
	code := run(ctx, []string{"apply", "--dir", dir}, env{stdout: &stdout, stderr: &stderr, dialects: fd.registry(t)})

	if code != exitError {
		t.Errorf("kortopi apply exit status = %d, want %d", code, exitError)
	}
	if want := "kortopi: interrupted: the apply was stopped\nkortopi: nothing was changed\n"; stderr.String() != want {
		t.Errorf("kortopi apply stderr = %q, want %q", stderr.String(), want)
	}
	if stdout.String() != planOfGold {
		t.Errorf("kortopi apply stdout = %q, want the plan", stdout.String())
	}
	if want := []string{"Diff app.plans", "Diff geo.countries", "PrepareWrites", "ForeignKeys", "Insert app.plans"}; !reflect.DeepEqual(s.calls, want) {
		t.Errorf("calls = %v, want %v", s.calls, want)
	}
	if !s.closed {
		t.Error("kortopi apply did not close the session after the interrupt")
	}
}

// An interrupt during a commit whose outcome is not known does not turn the
// error into "interrupted ... nothing was changed": the changes may have been
// made.
func TestRunApplyInterruptedUnknownOutcome(t *testing.T) {
	t.Parallel()

	dir := writeFiles(t, twoTables)
	ctx, cancel := context.WithCancel(t.Context())
	unknown := fmt.Errorf("commit the apply: %w", apply.ErrUnknownOutcome)
	notice := "kortopi: " + errCommitStarted.Error() + "\n"
	var stdout, stderr lockedBuffer
	s := &fakeSession{diffs: newPlan, fail: map[string]error{"Commit": unknown}, after: func(call string) {
		if call == "Commit" {
			// The interrupt comes while the commit waits for its answer,
			// which never comes.
			cancel()
			stderr.waitFor(t, notice)
		}
	}}
	fd := &fakeDialect{session: s}
	code := run(ctx, []string{"apply", "--dir", dir}, env{stdout: &stdout, stderr: &stderr, dialects: fd.registry(t)})

	if want := notice + "kortopi: " + unknown.Error() + "\n"; code != exitError || stderr.String() != want || stdout.String() != planOfGold {
		t.Errorf("kortopi apply = %d, stdout %q, stderr %q, want %d, the plan, stderr %q", code, stdout.String(), stderr.String(), exitError, want)
	}
	if !s.closed {
		t.Error("kortopi apply did not close the session")
	}
}

// failAfter is a writer that takes n writes and fails the ones after them.
type failAfter struct {
	n int
}

func (w *failAfter) Write(p []byte) (int, error) {
	if w.n == 0 {
		return 0, errors.New("broken pipe")
	}
	w.n--
	return len(p), nil
}

func TestRunApplyWriteError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// writes is the number of writes to stdout that succeed.
		writes     int
		files      map[string]string
		session    *fakeSession
		wantCode   int
		wantStderr string
		wantCalls  []string
	}{
		{
			name:       "the plan, before the first write",
			files:      twoTables,
			session:    &fakeSession{diffs: newPlan},
			wantCode:   exitError,
			wantStderr: "kortopi: write the plan: broken pipe\nkortopi: nothing was changed\n",
			wantCalls:  []string{"Diff app.plans", "Diff geo.countries"},
		},
		{
			name:       "the summary, after a commit",
			writes:     1,
			files:      twoTables,
			session:    &fakeSession{diffs: newPlan},
			wantCode:   exitOK,
			wantStderr: "kortopi: the apply committed its changes, but its result could not be written: broken pipe\n",
			wantCalls:  []string{"Diff app.plans", "Diff geo.countries", "PrepareWrites", "ForeignKeys", "Insert app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries", "PrepareCommit", "Commit"},
		},
		{
			name:   "the summary, without a commit",
			writes: 1,
			files:  with(twoTables, syncPlans),
			session: &fakeSession{diffs: map[declaration.TableName]plan.TableDiff{plans: {
				Deletes: []plan.Row{{Key: []plan.Value{{Text: "3"}}}},
			}}},
			wantCode:   exitError,
			wantStderr: "kortopi: write the result of the apply: broken pipe\nkortopi: nothing was changed\n",
			wantCalls:  []string{"Diff app.plans", "Diff geo.countries"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := writeFiles(t, tt.files)
			fd := &fakeDialect{session: tt.session}
			var stderr strings.Builder
			stdout := &failAfter{n: tt.writes}
			code := run(t.Context(), []string{"apply", "--dir", dir}, env{stdout: stdout, stderr: &stderr, dialects: fd.registry(t)})
			if code != tt.wantCode || stderr.String() != tt.wantStderr {
				t.Errorf("kortopi apply = %d, stderr %q, want %d, %q", code, stderr.String(), tt.wantCode, tt.wantStderr)
			}
			if !reflect.DeepEqual(tt.session.calls, tt.wantCalls) {
				t.Errorf("calls = %v, want %v", tt.session.calls, tt.wantCalls)
			}
		})
	}
}

// An apply whose note on a sequence that stays cannot be written on standard
// error loses the note, and ends as when it is written: it has committed, has
// written its result, and ends with status 0 (ADR-0079).
func TestRunApplyWhoseNotesFail(t *testing.T) {
	t.Parallel()

	dir := writeFiles(t, twoTables)
	s := &fakeSession{diffs: newPlan, sequences: map[declaration.TableName][]plan.Sequence{plans: {{
		Column: "id", Name: plan.SequenceName{Schema: "app", Name: "plans_id_seq"}, Next: "2", Goal: "3",
		Stays: "the role may not take values from the sequence", Advice: "grant the role USAGE on sequence app.plans_id_seq",
	}}}}
	fd := &fakeDialect{session: s}
	var stdout strings.Builder
	stderr := &lostStderr{}
	code := run(t.Context(), []string{"apply", "--dir", dir}, env{stdout: &stdout, stderr: stderr, dialects: fd.registry(t)})
	// The note is the one line that the apply writes on standard error.
	if code != exitOK || stderr.writes != 1 {
		t.Errorf("kortopi apply = %d, %d failed writes to stderr, want %d, and the one write of the note", code, stderr.writes, exitOK)
	}
	wantStdout := strings.Replace(planOfGold, "  1 to insert, 0 to update\n", "  1 to insert, 0 to update\n"+
		"  sequence app.plans_id_seq of column id: next value 2, not moved to 3: the role may not take values from the sequence: "+
		"grant the role USAGE on sequence app.plans_id_seq\n", 1) +
		"\nApplied: 1 inserted, 0 updated, 0 deleted.\n" +
		"Sequence app.plans_id_seq of app.plans (id): next value 2, not moved to 3: the role may not take values from the sequence.\n"
	if stdout.String() != wantStdout {
		t.Errorf("kortopi apply stdout =\n%s\nwant\n%s", stdout.String(), wantStdout)
	}
	wantCalls := []string{"Diff app.plans", "Diff geo.countries", "PrepareWrites", "ForeignKeys", "Insert app.plans", "CheckCounts", "DiffAgain app.plans", "DiffAgain geo.countries", "MoveSequences app.plans", "PrepareCommit", "Commit"}
	if !reflect.DeepEqual(s.calls, wantCalls) || !s.closed {
		t.Errorf("calls = %v, closed %t, want %v, and the session closed", s.calls, s.closed, wantCalls)
	}
}
