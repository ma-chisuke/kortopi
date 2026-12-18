package postgres

import (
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

// A tree that holds a foreign table as a partition keeps its upper bounds,
// and drops its lower bounds: the database counts no write in a foreign
// table (ADR-0084).
func TestCheckOfATreeWithAForeignPartition(t *testing.T) {
	t.Parallel()

	name := declaration.TableName{Schema: "app", Name: "t"}
	b := treeBound{name: name, deletions: 2, least: 2, most: 3, foreign: true}
	for _, tt := range []struct {
		got                               written
		fails, moreDeletions, moreUpdates bool
	}{
		{got: written{}},
		{got: written{deleted: 2, updated: 3}},
		{got: written{deleted: 3}, fails: true, moreDeletions: true},
		{got: written{updated: 4}, fails: true, moreUpdates: true},
	} {
		l := b.check(name, tt.got, false)
		if l.fails() != tt.fails || l.short() || l.moreDeletions != tt.moreDeletions || l.moreUpdates != tt.moreUpdates {
			t.Errorf("check(%+v) = %+v, want fails %t, nothing short, more deletions %t, more updates %t", tt.got, l, tt.fails, tt.moreDeletions, tt.moreUpdates)
		}
	}
}
