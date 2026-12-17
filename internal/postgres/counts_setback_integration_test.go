//go:build integration

package postgres

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// A table of allow_unplanned_changes whose counts a TRUNCATE or a refresh
// sets back below those of the first deletion, and that the deletions do
// not reach, no longer stops the apply: the line after the commit says that
// the transaction set its counts back (ADR-0084). Its lower bounds hold all
// the same, and a tree that the deletions reach still stops. The first case
// is issue 144: a trigger of the declared table app.plans rebuilds a table
// of totals with TRUNCATE and INSERT on every statement.
func TestApplyReportsATableOfTheSettingThatATriggerEmpties(t *testing.T) {
	const plans = `CREATE SCHEMA app;
		CREATE TABLE app.plans (code text PRIMARY KEY, tier text NOT NULL);
		INSERT INTO app.plans VALUES ('basic', 'free'), ('legacy', 'old');
		CREATE TABLE app.tier_stats (tier text PRIMARY KEY, plans integer NOT NULL);
		INSERT INTO app.tier_stats VALUES ('free', 1), ('old', 1);
		CREATE FUNCTION app.rebuild_tier_stats() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			{empty} app.tier_stats;
			INSERT INTO app.tier_stats SELECT tier, count(*) FROM app.plans GROUP BY tier;
			RETURN NULL;
		END $$;
		CREATE TRIGGER plans_rebuild_tier_stats AFTER INSERT OR UPDATE OR DELETE ON app.plans
			FOR EACH STATEMENT EXECUTE FUNCTION app.rebuild_tier_stats();`
	const plansRows = `SELECT (SELECT string_agg(code || ':' || tier, ' ' ORDER BY code) FROM app.plans),
		(SELECT string_agg(tier || ':' || plans, ' ' ORDER BY tier) FROM app.tier_stats)`
	const view = `CREATE SCHEMA app;
		CREATE TABLE app.plans (code text PRIMARY KEY, tier text NOT NULL);
		INSERT INTO app.plans VALUES ('basic', 'free'), ('legacy', 'old');
		CREATE MATERIALIZED VIEW app.plan_tiers AS SELECT tier, count(*) AS plans FROM app.plans GROUP BY tier;
		CREATE FUNCTION app.refresh_plan_tiers() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN REFRESH MATERIALIZED VIEW app.plan_tiers; RETURN NULL; END $$;
		CREATE TRIGGER plans_refresh_plan_tiers AFTER INSERT OR UPDATE OR DELETE ON app.plans
			FOR EACH STATEMENT EXECUTE FUNCTION app.refresh_plan_tiers();`
	const viewRows = `SELECT (SELECT string_agg(code || ':' || tier, ' ' ORDER BY code) FROM app.plans),
		(SELECT string_agg(tier || ':' || plans, ' ' ORDER BY tier) FROM app.plan_tiers)`
	// The deletion of app.plans cascades into app.plan_notes, which a
	// trigger of the insert writes before, and a trigger of the deletion
	// empties: the deletions reach it.
	const notes = `CREATE SCHEMA app;
		CREATE TABLE app.plans (code text PRIMARY KEY, tier text NOT NULL);
		INSERT INTO app.plans VALUES ('basic', 'free'), ('legacy', 'old');
		CREATE TABLE app.plan_notes (plan_code text NOT NULL REFERENCES app.plans ON DELETE CASCADE, note text NOT NULL);
		INSERT INTO app.plan_notes VALUES ('basic', 'note'), ('legacy', 'note');
		CREATE FUNCTION app.note_plan() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN INSERT INTO app.plan_notes VALUES (NEW.code, 'new'); RETURN NULL; END $$;
		CREATE TRIGGER plans_note AFTER INSERT ON app.plans FOR EACH ROW EXECUTE FUNCTION app.note_plan();
		CREATE FUNCTION app.clear_notes() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN TRUNCATE app.plan_notes; RETURN NULL; END $$;
		CREATE TRIGGER plans_clear_notes AFTER DELETE ON app.plans FOR EACH STATEMENT EXECUTE FUNCTION app.clear_notes();`
	const notesRows = `SELECT (SELECT string_agg(code || ':' || tier, ' ' ORDER BY code) FROM app.plans),
		(SELECT string_agg(plan_code || ':' || note, ' ' ORDER BY plan_code) FROM app.plan_notes)`
	// A trigger of app.zones empties and fills the declared table app.tiers,
	// which the plan updates before: the TRUNCATE takes the update, which
	// the database then does not count.
	const tiers = `CREATE SCHEMA app;
		CREATE TABLE app.tiers (tier text PRIMARY KEY, label text NOT NULL);
		INSERT INTO app.tiers VALUES ('free', 'Free'), ('paid', 'Old');
		CREATE TABLE app.zones (id int PRIMARY KEY);
		INSERT INTO app.zones VALUES (1), (2);
		CREATE FUNCTION app.refill_tiers() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN TRUNCATE app.tiers; INSERT INTO app.tiers VALUES ('free', 'Free'), ('paid', 'Paid'); RETURN NULL; END $$;
		CREATE TRIGGER zones_refill_tiers AFTER INSERT OR DELETE ON app.zones
			FOR EACH STATEMENT EXECUTE FUNCTION app.refill_tiers();`
	const tiersRows = `SELECT (SELECT string_agg(tier || ':' || label, ' ' ORDER BY tier) FROM app.tiers),
		(SELECT string_agg(id::text, ' ' ORDER BY id) FROM app.zones)`
	const tiersError = "table app.tiers: the database counted 0 updates in the transaction of the apply, " +
		"fewer than the plan has, as when a TRUNCATE takes rows that the plan updates, which the database does not count, and the plan has 1, " +
		"and allow_unplanned_changes of {settings} names the table, which allows more deletions and updates than the plan has, not fewer\n" +
		countsFewer + countsCauses + findTable
	plansFiles := map[string]string{"app/plans.csv": "code,tier\nbasic,free\npro,paid\n"}
	plansTables := []declaration.Table{csvTable("app", "plans", "code", "tier")}
	plansSync := map[declaration.TableName]config.Table{tn("app", "plans"): {Mode: config.ModeSync}}
	tiersTables := []declaration.Table{csvTable("app", "tiers", "tier", "label"), csvTable("app", "zones", "id")}
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			for _, tt := range []struct {
				name   string
				schema string
				rows   string
				files  map[string]string
				tables []declaration.Table
				modes  map[declaration.TableName]config.Table
				named  []declaration.TableName
				delete bool
				// first is what a first apply without --allow-delete prints,
				// where the case runs in two applies.
				first string
				// wantErr is the error of an apply that stops; wantPrinted
				// what an apply that commits prints after the commit, and
				// wantRows the rows after the last apply.
				wantErr, wantPrinted, wantRows string
			}{
				{
					name:   "issue 144, a TRUNCATE of a table that the setting names",
					schema: strings.ReplaceAll(plans, "{empty}", "TRUNCATE"), rows: plansRows, files: plansFiles, tables: plansTables, modes: plansSync,
					named: []declaration.TableName{tn("app", "tier_stats")}, delete: true,
					wantPrinted: "\nApplied: 1 inserted, 0 updated, 1 deleted.\n" +
						"Unplanned changes in app.tier_stats: the transaction set its counts back, as a TRUNCATE does, and the database counted 2 insertions since.\n",
					wantRows: "[[basic:free pro:paid free:1 paid:1]]",
				},
				{
					// The table is outside the setting, and its TRUNCATE is
					// neither a deletion nor an update.
					name:   "issue 144, without the name",
					schema: strings.ReplaceAll(plans, "{empty}", "TRUNCATE"), rows: plansRows, files: plansFiles, tables: plansTables, modes: plansSync,
					delete:      true,
					wantPrinted: "\nApplied: 1 inserted, 0 updated, 1 deleted.\n",
					wantRows:    "[[basic:free pro:paid free:1 paid:1]]",
				},
				{
					name:   "issue 144, with DELETE in place of TRUNCATE",
					schema: strings.ReplaceAll(plans, "{empty}", "DELETE FROM"), rows: plansRows, files: plansFiles, tables: plansTables, modes: plansSync,
					named: []declaration.TableName{tn("app", "tier_stats")}, delete: true,
					wantPrinted: "\nApplied: 1 inserted, 0 updated, 1 deleted.\n" +
						"Unplanned changes in app.tier_stats, by the counts of the database: 5 deletions and 5 insertions.\n",
					wantRows: "[[basic:free pro:paid free:1 paid:1]]",
				},
				{
					name:   "issue 144, with DELETE in place of TRUNCATE, without the name",
					schema: strings.ReplaceAll(plans, "{empty}", "DELETE FROM"), rows: plansRows, files: plansFiles, tables: plansTables, modes: plansSync,
					delete: true,
					wantErr: "table app.tier_stats: the database counted 5 deletions in the transaction of the apply, and the plan has 0\n" +
						countsBeyond + countsCauses + findTable + nameIt("{settings}", "app.tier_stats"),
				},
				{
					// The first apply has no deletion, so its counts show only
					// what the database counted after the TRUNCATE. The
					// second reads the counts of the table at its first
					// deletion, before the trigger of that deletion empties
					// it, so they do not fall: the line gives what the
					// database counted, and leaves out the rows that the
					// TRUNCATE took.
					name:   "issue 144, in two applies",
					schema: strings.ReplaceAll(plans, "{empty}", "TRUNCATE"), rows: plansRows, files: plansFiles, tables: plansTables, modes: plansSync,
					named: []declaration.TableName{tn("app", "tier_stats")}, delete: true,
					first: "\nApplied: 1 inserted, 0 updated, 0 deleted.\n" +
						"Unplanned changes in app.tier_stats, by the counts of the database: 3 insertions.\n" +
						"Not deleted: 1 row of 1 table. Run apply with --allow-delete to delete it.\n",
					wantPrinted: "\nApplied: 0 inserted, 0 updated, 1 deleted.\n" +
						"Unplanned changes in app.tier_stats, by the counts of the database: 2 insertions.\n",
					wantRows: "[[basic:free pro:paid free:1 paid:1]]",
				},
				{
					// A refresh without CONCURRENTLY sets the counts of the
					// view back, as a TRUNCATE does.
					name: "a materialized view of the setting that a trigger refreshes", schema: view, rows: viewRows, files: plansFiles, tables: plansTables, modes: plansSync,
					named: []declaration.TableName{tn("app", "plan_tiers")}, delete: true,
					wantPrinted: "\nApplied: 1 inserted, 0 updated, 1 deleted.\n" +
						"Unplanned changes in app.plan_tiers: the transaction set its counts back, as a TRUNCATE does, and the database counted 2 insertions since.\n",
					wantRows: "[[basic:free pro:paid free:1 paid:1]]",
				},
				{
					name: "a table of the setting that the deletions reach", schema: notes, rows: notesRows, files: plansFiles, tables: plansTables, modes: plansSync,
					named: []declaration.TableName{tn("app", "plan_notes")}, delete: true,
					wantErr: "after its first deletion, the database counted fewer deletions, updates, or insertions in table app.plan_notes for the transaction than before it, " +
						"which a TRUNCATE of the table in the transaction does, run by a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger, " +
						"so the apply cannot check what its deletions did there, and nothing was written: " +
						"allow_unplanned_changes of {settings} names the table, which lets it change beyond the plan but leaves the counts that the check needs, so " +
						"have the trigger delete the rows, which the database counts, rather than truncate the table, or write and delete in two applies, first without --allow-delete",
				},
				{
					// The bound of the updates holds for a table of the setting
					// whose counts the transaction set back.
					name: "a declared table of the setting that the plan updates, which a trigger of a deletion empties and fills", schema: tiers, rows: tiersRows,
					files:  map[string]string{"app/tiers.csv": "tier,label\nfree,Free\npaid,Paid\n", "app/zones.csv": "id\n1\n"},
					tables: tiersTables, modes: map[declaration.TableName]config.Table{tn("app", "zones"): {Mode: config.ModeSync}},
					named: []declaration.TableName{tn("app", "tiers")}, delete: true,
					wantErr: tiersError,
				},
				{
					name: "a declared table of the setting that the plan updates, which a trigger of an insert empties and fills", schema: tiers, rows: tiersRows,
					files:   map[string]string{"app/tiers.csv": "tier,label\nfree,Free\npaid,Paid\n", "app/zones.csv": "id\n1\n2\n3\n"},
					tables:  tiersTables,
					named:   []declaration.TableName{tn("app", "tiers")},
					wantErr: tiersError,
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, tt.schema)
					dir := writeFiles(t, tt.files)
					decl := &declaration.Declaration{Dir: dir, Tables: tt.tables}
					settings := config.New(tt.modes, tt.named...)
					if tt.first != "" {
						r, err := applyWith(t, db, decl, settings, apply.Options{MaxDelete: apply.DefaultMaxDelete})
						if err != nil {
							t.Fatalf("first apply error = %v", err)
						}
						if got := printed(t, r); got != tt.first {
							t.Errorf("first apply printed:\n%q\nwant:\n%q", got, tt.first)
						}
					}
					before := fmt.Sprint(db.Query(t, tt.rows))
					r, err := applyWith(t, db, decl, settings, apply.Options{AllowDelete: tt.delete, MaxDelete: apply.DefaultMaxDelete})
					if tt.wantErr != "" {
						want := strings.ReplaceAll(tt.wantErr, "{settings}", filepath.Join(dir, config.FileName))
						if err == nil || err.Error() != want {
							t.Fatalf("apply = %+v, %v, want the error:\n%s", r, err, want)
						}
						if got := fmt.Sprint(db.Query(t, tt.rows)); got != before {
							t.Errorf("rows after the failed apply: %s, want %s", got, before)
						}
						return
					}
					if err != nil {
						t.Fatalf("apply error = %v", err)
					}
					if got := printed(t, r); got != tt.wantPrinted {
						t.Errorf("apply printed:\n%q\nwant:\n%q", got, tt.wantPrinted)
					}
					if got := fmt.Sprint(db.Query(t, tt.rows)); got != tt.wantRows {
						t.Errorf("rows after the apply: %s, want %s", got, tt.wantRows)
					}
				})
			}
		})
	}
}

// printed returns what an apply that committed prints after the commit.
func printed(t *testing.T, r *apply.Result) string {
	t.Helper()
	var b strings.Builder
	if err := apply.RenderSummary(&b, r); err != nil {
		t.Fatal(err)
	}
	return b.String()
}
