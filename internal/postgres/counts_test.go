package postgres

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// The error of the counts names, for counts below a bound, the causes that
// are left for each kind (ADR-0084): an update that changes the key of a
// row that the plan deletes, which the deletion then misses, and a
// TRUNCATE, whose rows the database does not count. One phrase serves a
// line whose deletions and updates are both below their bounds. Where a
// line names a foreign key with an action ON UPDATE, the last line gives
// the step for it. No error holds a semicolon (ADR-0083).
func TestBoundsErrorOfCountsBelowTheBounds(t *testing.T) {
	t.Parallel()

	name := declaration.TableName{Schema: "app", Name: "t"}
	key := updateKey{name: "t_code_fkey", action: "CASCADE"}
	const fewerDeletions = ", fewer than the plan has, as when an update changes the key of a row that the plan deletes, or a TRUNCATE takes it, which the database does not count"
	const fewerUpdates = ", fewer than the plan has, as when a TRUNCATE takes rows that the plan updates, which the database does not count"
	const step = ", or, where an action ON UPDATE of a foreign key that a line names made the updates, " +
		"change the referenced key with an UPDATE of your own before the apply, which the action follows"
	for _, tt := range []struct {
		name  string
		bound treeBound
		got   written
		want  string
	}{
		{
			name: "deletions", bound: treeBound{deletions: 2}, got: written{deleted: 1},
			want: "table app.t: the database counted 1 deletion in the transaction of the apply" + fewerDeletions + ", and the plan has 2\n" +
				"the database counted fewer deletions or updates than the plan has, so the apply stops before its commit: " + countCauses + " does that: " +
				"find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it",
		},
		{
			name: "updates", bound: treeBound{least: 2, most: 3}, got: written{updated: 1},
			want: "table app.t: the database counted 1 update in the transaction of the apply" + fewerUpdates + ", and the plan allows from 2 to 3\n" +
				"the database counted fewer deletions or updates than the plan has, so the apply stops before its commit: " + countCauses + " does that: " +
				"find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it",
		},
		{
			name: "deletions and updates", bound: treeBound{deletions: 2, least: 2, most: 2}, got: written{deleted: 1, updated: 1},
			want: "table app.t: the database counted 1 deletion and 1 update in the transaction of the apply, fewer than the plan has, " +
				"as when an update changes the key of a row that the plan deletes, or a TRUNCATE takes rows that the plan deletes or updates, which the database does not count, " +
				"and the plan has 2 deletions and 2 updates\n" +
				"the database counted fewer deletions or updates than the plan has, so the apply stops before its commit: " + countCauses + " does that: " +
				"find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it",
		},
		{
			name: "deletions below and updates of a key beyond", bound: treeBound{deletions: 1, keys: []updateKey{key}}, got: written{updated: 1},
			want: "table app.t: the database counted 0 deletions in the transaction of the apply" + fewerDeletions +
				`, and 1 update, which foreign key "t_code_fkey" (ON UPDATE CASCADE) can make, and the plan has 1 deletion and 0 updates` + "\n" +
				"the database counted other deletions or updates than the plan has, so the apply stops before its commit: " + countCauses +
				" does that, or an action ON UPDATE of a foreign key: " +
				"find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it" + step,
		},
		{
			// The action of the key reaches a row that the apply deletes, and
			// its update can change the key of that row, which the deletion
			// then misses.
			name: "deletions below in a tree whose rows to delete a key reaches", bound: treeBound{deletions: 1, most: 1, keys: []updateKey{key}, deleteKeys: []updateKey{key}},
			got: written{updated: 1},
			want: "table app.t: the database counted 0 deletions in the transaction of the apply" + fewerDeletions +
				`, and foreign key "t_code_fkey" (ON UPDATE CASCADE) can make such an update, and the plan has 1` + "\n" +
				"the database counted fewer deletions or updates than the plan has, so the apply stops before its commit: " + countCauses +
				" does that, or an action ON UPDATE of a foreign key: " +
				"find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it" + step,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := &countCheck{s: &Session{dir: "data"}}
			b := tt.bound
			b.name = name
			err := c.boundsError([]boundLine{b.check(name, tt.got, false)})
			if err == nil || err.Error() != tt.want {
				t.Fatalf("boundsError() =\n%v\nwant\n%s", err, tt.want)
			}
			if strings.Contains(err.Error(), ";") {
				t.Errorf("boundsError() = %v, which holds a semicolon", err)
			}
		})
	}
}

// The last line of the error of the counts says what holds for the lines
// that it sums up (ADR-0090): a line of the check of the versions of the
// rows that the plan does not show that cannot tell whether rows changed, as
// a rewrite, a change of the partitions, or a write before the save, does
// not say that the database deleted or updated rows beyond the plan, and a
// rewrite or a change of the partitions adds the step of running the command
// outside the apply. A line of the updates and the deletions that the
// database counted outside the scanned part (ADR-0091) names each relation
// with its counts, and its last line is that of rows beyond the plan, with
// the step of naming the table; saved rows that the transaction wrote come
// first.
func TestBoundsErrorOfTheVersions(t *testing.T) {
	t.Parallel()

	key := updateKey{name: "b_code_fkey", action: "CASCADE"}
	within := func(schema, name string, keys []updateKey, v versionCount) boundLine {
		table := declaration.TableName{Schema: schema, Name: name}
		b := treeBound{name: table, most: 2, keys: keys}
		l := b.check(table, written{updated: 2}, false)
		l.versions = &v
		return l
	}
	short := func(schema, name string) boundLine {
		table := declaration.TableName{Schema: schema, Name: name}
		b := treeBound{name: table, least: 2, most: 2}
		return b.check(table, written{updated: 1}, false)
	}
	const (
		rows      = `table app.b: the transaction of the apply deleted or updated 1 row that the plan does not show, within the updates that foreign key "b_code_fkey" (ON UPDATE CASCADE) can make: the database counted 2 updates, and the plan allows from 0 to 2`
		rewrite   = "table app.c: the transaction of the apply rewrote the table after its first write, as CLUSTER, TRUNCATE, ALTER TABLE ... SET TABLESPACE, and an ALTER TABLE that changes the type of a column can, so the apply cannot tell whether it changed rows that the plan does not show"
		parts     = "table app.b: the transaction of the apply attached, detached, created, or dropped a partition in the tree of the table after its first write, so the apply cannot tell whether it changed rows that the plan does not show"
		early     = "table app.c: the database counted 1 deletion in the transaction of the apply before its first write, which an event trigger that fires for a temporary table of the apply can make, also in a block that it rolls back, so the apply cannot tell which rows were written"
		attached  = "table app.d: another session attached or created a partition in the tree of the table during or after the first write of the apply, so the apply cannot tell whether its transaction changed rows of that partition"
		rewriteD  = "table app.d: the transaction of the apply rewrote the table after its first write, as CLUSTER, TRUNCATE, ALTER TABLE ... SET TABLESPACE, and an ALTER TABLE that changes the type of a column can, so the apply cannot tell whether it changed rows that the plan does not show"
		unclear   = " in a way that keeps the apply from telling whether it deleted or updated rows that the plan does not show"
		stops     = ", so the apply stops before its commit: " + countCauses + " does that"
		findThese = ": find what changes these tables, among the triggers, the rules, and the event triggers that the plan names, and change it"
		findIt    = ": find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it"
		outside   = `table app.b: the database counted 1 update in partition app.b_two in the transaction of the apply, where the plan shows no row, ` +
			`within the updates that foreign key "b_code_fkey" (ON UPDATE CASCADE) can make: the database counted 2 updates, and the plan allows from 0 to 2`
		beyond = "the database deleted or updated rows beyond the plan"
	)
	partition := func(name string, updated, deleted int64) outsideCount {
		return outsideCount{name: declaration.TableName{Schema: "app", Name: name}, updated: updated, deleted: deleted}
	}
	settings := filepath.Join("data", "kortopi.toml")
	for _, tt := range []struct {
		name  string
		lines []boundLine
		want  string
	}{
		{
			name:  "written rows and a rewrite",
			lines: []boundLine{within("app", "b", []updateKey{key}, versionCount{written: 1}), within("app", "c", nil, versionCount{rewritten: 1})},
			want: rows + "\n" + rewrite + "\n" +
				"the database deleted or updated rows beyond the plan, and the transaction of the apply changed another table" + unclear + stops +
				", or an action ON UPDATE of a foreign key" + findThese + ", or run a command that rewrites a table before or after the apply, rather than in its transaction" +
				`, or, if it changes them on purpose, name them in allow_unplanned_changes of ` + settings + `, as allow_unplanned_changes = ["app.b", "app.c"]`,
		},
		{
			name: "written rows and two rewrites",
			lines: []boundLine{
				within("app", "b", []updateKey{key}, versionCount{written: 1}), within("app", "c", nil, versionCount{rewritten: 1}),
				within("app", "d", nil, versionCount{rewritten: 1}),
			},
			want: rows + "\n" + rewrite + "\n" + rewriteD + "\n" +
				"the database deleted or updated rows beyond the plan, and the transaction of the apply changed other tables" + unclear + stops +
				", or an action ON UPDATE of a foreign key" + findThese + ", or run a command that rewrites a table before or after the apply, rather than in its transaction" +
				`, or, if it changes them on purpose, name them in allow_unplanned_changes of ` + settings + `, as allow_unplanned_changes = ["app.b", "app.c", "app.d"]`,
		},
		{
			name:  "an update outside the scanned part",
			lines: []boundLine{within("app", "b", []updateKey{key}, versionCount{outside: []outsideCount{partition("b_two", 1, 0)}})},
			want: outside + "\n" + beyond + stops + ", or an action ON UPDATE of a foreign key" + findIt +
				`, or, if it changes the table on purpose, name it in allow_unplanned_changes of ` + settings + `, as allow_unplanned_changes = ["app.b"]`,
		},
		{
			name: "updates and deletions outside the scanned part in two partitions, without keys",
			lines: []boundLine{
				within("app", "c", nil, versionCount{outside: []outsideCount{partition("c_old", 0, 1), partition("c_two", 2, 1)}}),
			},
			want: "table app.c: the database counted 1 deletion in partition app.c_old, and 2 updates and 1 deletion in partition app.c_two in the transaction of the apply, " +
				"where the plan shows no row, within the updates that the plan allows: the database counted 2 updates, and the plan allows from 0 to 2\n" +
				beyond + stops + findIt + `, or, if it changes the table on purpose, name it in allow_unplanned_changes of ` + settings + `, as allow_unplanned_changes = ["app.c"]`,
		},
		{
			name: "written rows before an update outside the scanned part",
			lines: []boundLine{
				within("app", "b", []updateKey{key}, versionCount{written: 1, outside: []outsideCount{partition("b_two", 1, 0)}}),
			},
			want: rows + "\n" + beyond + stops + ", or an action ON UPDATE of a foreign key" + findIt +
				`, or, if it changes the table on purpose, name it in allow_unplanned_changes of ` + settings + `, as allow_unplanned_changes = ["app.b"]`,
		},
		{
			name:  "an update outside the scanned part and a rewrite",
			lines: []boundLine{within("app", "b", []updateKey{key}, versionCount{outside: []outsideCount{partition("b_two", 1, 0)}}), within("app", "c", nil, versionCount{rewritten: 1})},
			want: outside + "\n" + rewrite + "\n" +
				beyond + ", and the transaction of the apply changed another table" + unclear + stops +
				", or an action ON UPDATE of a foreign key" + findThese + ", or run a command that rewrites a table before or after the apply, rather than in its transaction" +
				`, or, if it changes them on purpose, name them in allow_unplanned_changes of ` + settings + `, as allow_unplanned_changes = ["app.b", "app.c"]`,
		},
		{
			name:  "a partition that another session attached",
			lines: []boundLine{within("app", "d", nil, versionCount{attached: 1, partitioned: true})},
			want: attached + "\n" +
				"another session attached or created a partition in the tree of the table during or after the first write of the apply, so the apply stops before its commit: " +
				"run the apply again, and make schema changes before an apply, not while it runs",
		},
		{
			name:  "written rows and a partition that another session attached",
			lines: []boundLine{within("app", "b", []updateKey{key}, versionCount{written: 1}), within("app", "d", nil, versionCount{attached: 1, partitioned: true})},
			want: rows + "\n" + attached + "\n" +
				"the database deleted or updated rows beyond the plan, and another session attached or created a partition in the tree of another table during or after the first write of the apply" + stops +
				", or an action ON UPDATE of a foreign key: find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it" +
				`, or, if it changes the table on purpose, name it in allow_unplanned_changes of ` + settings + `, as allow_unplanned_changes = ["app.b"]`,
		},
		{
			name: "partitions that another session attached to two tables",
			lines: []boundLine{
				within("app", "d", nil, versionCount{attached: 1, partitioned: true}), within("app", "e", nil, versionCount{attached: 2, partitioned: true}),
			},
			want: attached + "\n" + strings.Replace(attached, "app.d", "app.e", 1) + "\n" +
				"another session attached or created partitions in the trees of these tables during or after the first write of the apply, so the apply stops before its commit: " +
				"run the apply again, and make schema changes before an apply, not while it runs",
		},
		{
			name: "written rows and partitions that another session attached to two other tables",
			lines: []boundLine{
				within("app", "b", []updateKey{key}, versionCount{written: 1}), within("app", "d", nil, versionCount{attached: 1, partitioned: true}),
				within("app", "e", nil, versionCount{attached: 1, partitioned: true}),
			},
			want: rows + "\n" + attached + "\n" + strings.Replace(attached, "app.d", "app.e", 1) + "\n" +
				"the database deleted or updated rows beyond the plan, and another session attached or created partitions in the trees of other tables during or after the first write of the apply" + stops +
				", or an action ON UPDATE of a foreign key: find what changes the table, among the triggers, the rules, and the event triggers that the plan names, and change it" +
				`, or, if it changes the table on purpose, name it in allow_unplanned_changes of ` + settings + `, as allow_unplanned_changes = ["app.b"]`,
		},
		{
			name:  "a change of the partitions and a rewrite",
			lines: []boundLine{within("app", "b", nil, versionCount{relations: 1, rewritten: 1, partitioned: true}), within("app", "c", nil, versionCount{rewritten: 1})},
			want: parts + "\n" + rewrite + "\n" +
				"the transaction of the apply changed these tables" + unclear + stops + findThese +
				", or run a command that rewrites a table or changes its partitions before or after the apply, rather than in its transaction" +
				`, or, if it changes them on purpose, name them in allow_unplanned_changes of ` + settings + `, as allow_unplanned_changes = ["app.b", "app.c"]`,
		},
		{
			name:  "counts below the bounds and a write before the save",
			lines: []boundLine{short("app", "b"), within("app", "c", nil, versionCount{deleted: 1, rewritten: 1})},
			want: "table app.b: the database counted 1 update in the transaction of the apply, fewer than the plan has, as when a TRUNCATE takes rows that the plan updates, " +
				"which the database does not count, and the plan has 2\n" + early + "\n" +
				"the database counted fewer deletions or updates than the plan has, and the transaction of the apply changed another table" + unclear + stops + findThese +
				`, or, if it changes them on purpose, name the one that naming lets through in allow_unplanned_changes of ` + settings + `, as allow_unplanned_changes = ["app.c"]`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := &countCheck{s: &Session{dir: "data"}}
			err := c.boundsError(tt.lines)
			if err == nil || err.Error() != tt.want {
				t.Fatalf("boundsError() =\n%v\nwant\n%s", err, tt.want)
			}
			if strings.Contains(err.Error(), ";") {
				t.Errorf("boundsError() = %v, which holds a semicolon", err)
			}
		})
	}
}
