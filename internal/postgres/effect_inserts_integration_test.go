//go:build integration

package postgres

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// insertedSchema is the schema of issue 70: the deletion of a plan cascades
// into its orders, and keep_order, as a trigger AFTER DELETE of the orders,
// inserts a deleted order again, without its plan.
const insertedSchema = `
CREATE SCHEMA app;
CREATE TABLE app.plans (code text PRIMARY KEY);
CREATE TABLE app.orders (id integer PRIMARY KEY, plan_code text REFERENCES app.plans ON DELETE CASCADE, note text NOT NULL DEFAULT '');
INSERT INTO app.plans VALUES ('basic'), ('legacy');
INSERT INTO app.orders VALUES (1, 'basic'), (2, 'legacy');
CREATE FUNCTION app.keep_order() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	INSERT INTO app.orders VALUES (OLD.id, NULL, 'kept');
	RETURN NULL;
END
$$;
`

// An apply that deletes stops before its commit when the database counted
// insertions into a table whose rows the deletions delete or change beyond
// those that the plan explains (ADR-0053): the trigger of issue 70, which
// puts a deleted row back, an insertion that a block of a trigger rolled
// back, a constraint trigger deferred to the commit, and a trigger of a
// change of SET NULL. A table that the deletions do not reach may gain rows,
// the inserts of the apply come before its first deletion, a row that SET
// NULL moves to another partition is one insertion that the plan explains,
// and a table of allow_unplanned_changes may gain rows, which the apply
// returns. Every error is compared whole, so that the advice to name a table
// shows only where naming it helps.
func TestApplyEffectOfInsertionsWhereTheDeletionsReach(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			// inserted is the error of the insertions into table, with what
			// follows the advice to change the trigger.
			inserted := func(what, table, after string) string {
				return "after its first deletion, the database counted " + what + " in table " + table + " for the transaction, and the plan counted 0: " +
					"the deletions delete or change rows of the table, and a trigger or a rule that inserts rows into it when rows of it are deleted or changed, " +
					"or a constraint trigger deferred to the commit, which the apply runs before this check, inserted rows that the plan does not show, " +
					"which can put back a row that it shows as deleted, or attempted to in a block that it rolled back, which the count holds too, " +
					"so nothing was written: check the triggers and the rules of the tables that the deletions reach, " +
					"and the constraint triggers of the tables that the apply writes, for one that inserts rows into table " + table + ", and change it" + after
			}
			naming := func(table string) string {
				return ", or, if it inserts rows into table " + table + " on purpose, name the table in allow_unplanned_changes of {settings}"
			}
			keepOrder := `CREATE TRIGGER keep_order AFTER DELETE ON app.orders FOR EACH ROW EXECUTE FUNCTION app.keep_order();`
			shelves := `CREATE TABLE app.shelves (id int, plan_code text REFERENCES app.plans ON DELETE SET NULL) PARTITION BY LIST (plan_code);
				CREATE TABLE app.shelves_basic PARTITION OF app.shelves FOR VALUES IN ('basic');
				CREATE TABLE app.shelves_legacy PARTITION OF app.shelves FOR VALUES IN ('legacy');
				CREATE TABLE app.shelves_none PARTITION OF app.shelves DEFAULT;
				INSERT INTO app.shelves VALUES (1, 'basic'), (2, 'legacy');`
			for _, tt := range []struct {
				name string
				// setUp follows insertedSchema.
				setUp     string
				unplanned []string
				// files is the declaration, the plans alone when it is nil, and
				// modes the modes of the tables beside the plans, which have the
				// mode sync.
				files map[string]string
				modes map[declaration.TableName]config.Mode
				// tables are the tables to dump beside the plans and the orders.
				tables []string
				// wantErr is the whole error, with {settings} for the path of the
				// settings file; without it, the apply commits.
				wantErr string
				want    []apply.Unplanned
				// rows are the rows after the apply that commits.
				rows []string
			}{
				{
					name:    "the trigger of issue 70",
					setUp:   keepOrder,
					wantErr: inserted("1 insertion", "app.orders", naming("app.orders")),
				},
				{
					name:      "the trigger of issue 70, in a table that the setting names",
					setUp:     keepOrder,
					unplanned: []string{"app.orders"},
					want:      []apply.Unplanned{{Table: tn("app", "orders"), Inserted: 1}},
					rows:      []string{"app.plans (basic)", `app.orders (1,basic,"")`, "app.orders (2,,kept)"},
				},
				{
					// A log of the deletions, in a table that they do not reach,
					// may gain rows, from a trigger of the table whose rows the
					// plan deletes and of the table that the cascade reaches.
					name: "a log of the deletions in a table that they do not reach",
					setUp: `CREATE TABLE app.log (what text);
						CREATE FUNCTION app.log_order() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN INSERT INTO app.log VALUES (TG_TABLE_NAME); RETURN OLD; END $$;
						CREATE TRIGGER log_order AFTER DELETE ON app.orders FOR EACH ROW EXECUTE FUNCTION app.log_order();
						CREATE TRIGGER log_plan AFTER DELETE ON app.plans FOR EACH ROW EXECUTE FUNCTION app.log_order();`,
					tables: []string{"app.log"},
					rows:   []string{"app.plans (basic)", `app.orders (1,basic,"")`, "app.log (orders)", "app.log (plans)"},
				},
				{
					// The inserts of the apply into the plans and the orders, and
					// the order that a trigger of the insert of a plan inserts,
					// come before the first deletion, outside the counts of the
					// check.
					name: "a declared table with inserts and deletions in one apply",
					setUp: `CREATE FUNCTION app.welcome() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN INSERT INTO app.orders VALUES (100, NEW.code, 'welcome'); RETURN NEW; END $$;
						CREATE TRIGGER welcome AFTER INSERT ON app.plans FOR EACH ROW EXECUTE FUNCTION app.welcome();`,
					files: map[string]string{"app/plans.csv": "code\nbasic\npro\n", "app/orders.csv": "id,plan_code\n1,basic\n3,pro\n"},
					modes: map[declaration.TableName]config.Mode{tn("app", "orders"): config.ModeUpsert},
					rows:  []string{"app.plans (basic)", "app.plans (pro)", `app.orders (1,basic,"")`, `app.orders (3,pro,"")`, "app.orders (100,pro,welcome)"},
				},
				{
					// A constraint trigger of the insert of a plan that is
					// deferred to the commit runs after the deletions, before the
					// check (ADR-0048), so its insertion counts.
					name: "a constraint trigger deferred to the commit of an insert of the apply",
					setUp: `CREATE FUNCTION app.welcome() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN INSERT INTO app.orders VALUES (100, NEW.code, 'welcome'); RETURN NEW; END $$;
						CREATE CONSTRAINT TRIGGER welcome AFTER INSERT ON app.plans DEFERRABLE INITIALLY DEFERRED
							FOR EACH ROW EXECUTE FUNCTION app.welcome();`,
					files:   map[string]string{"app/plans.csv": "code\nbasic\npro\n"},
					wantErr: inserted("1 insertion", "app.orders", naming("app.orders")),
				},
				{
					name: "a constraint trigger deferred to the commit that puts the row back",
					setUp: `CREATE CONSTRAINT TRIGGER keep_order AFTER DELETE ON app.orders DEFERRABLE INITIALLY DEFERRED
						FOR EACH ROW EXECUTE FUNCTION app.keep_order();`,
					wantErr: inserted("1 insertion", "app.orders", naming("app.orders")),
				},
				{
					// The count holds the insertion that the block rolled back,
					// and the error says that it may be such an attempt.
					name: "an insertion in a block that rolls back",
					setUp: `CREATE FUNCTION app.try_keep() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN
							BEGIN
								INSERT INTO app.orders VALUES (OLD.id, NULL, 'kept');
								RAISE EXCEPTION 'undo';
							EXCEPTION WHEN raise_exception THEN NULL;
							END;
							RETURN NULL;
						END $$;
						CREATE TRIGGER try_keep AFTER DELETE ON app.orders FOR EACH ROW EXECUTE FUNCTION app.try_keep();`,
					wantErr: inserted("1 insertion", "app.orders", naming("app.orders")),
				},
				{
					// The rows that SET NULL changes are rows that the deletions
					// change, and a trigger of their update inserts a row of
					// history into the table.
					name: "a trigger of a change of SET NULL that inserts into the changed table",
					setUp: `CREATE TABLE app.notes (id int, plan_code text REFERENCES app.plans ON DELETE SET NULL, note text);
						INSERT INTO app.notes VALUES (1, 'basic', 'b'), (2, 'legacy', 'l');
						CREATE FUNCTION app.keep_note() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN INSERT INTO app.notes VALUES (OLD.id, NULL, 'old'); RETURN NEW; END $$;
						CREATE TRIGGER keep_note AFTER UPDATE ON app.notes FOR EACH ROW EXECUTE FUNCTION app.keep_note();`,
					tables:  []string{"app.notes"},
					wantErr: inserted("1 insertion", "app.notes", naming("app.notes")),
				},
				{
					// SET NULL of the partition key moves a shelf to the default
					// partition, as one deletion and one insertion, which the plan
					// explains.
					name:   "rows that SET NULL moves to another partition",
					setUp:  shelves,
					tables: []string{"app.shelves"},
					rows:   []string{"app.plans (basic)", `app.orders (1,basic,"")`, "app.shelves (1,basic)", "app.shelves (2,)"},
				},
				{
					// A trigger that inserts one more shelf leaves an insertion
					// that no move explains.
					name: "rows that SET NULL moves to another partition, and a trigger that inserts one more",
					setUp: shelves + `CREATE FUNCTION app.open_shelf() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN INSERT INTO app.shelves VALUES (99, 'basic'); RETURN OLD; END $$;
						CREATE TRIGGER open_shelf AFTER DELETE ON app.plans FOR EACH ROW EXECUTE FUNCTION app.open_shelf();`,
					tables: []string{"app.shelves"},
					wantErr: "after its first deletion, the database counted 1 deletion and 2 insertions in table app.shelves for the transaction, " +
						"and the plan counted 0 deletions, and one more deletion and one insertion for each row that SET NULL or SET DEFAULT moves to another partition: " +
						"a trigger or a rule of a table that the deletions reach, or a constraint trigger deferred to the commit, which the apply runs before this check, " +
						"did other than the plan shows, so nothing was written: check the triggers and the rules of the tables that the deletions reach, " +
						"and the constraint triggers of the tables that the apply writes, for one that changes table app.shelves",
				},
				{
					// The settings file cannot name a table whose name holds a
					// dot, so the error does not advise it.
					name: "a table whose name holds a dot",
					setUp: `CREATE TABLE app."my.orders" (id integer PRIMARY KEY, plan_code text REFERENCES app.plans ON DELETE CASCADE);
						INSERT INTO app."my.orders" VALUES (2, 'legacy');
						CREATE FUNCTION app.keep_mine() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN INSERT INTO app."my.orders" VALUES (OLD.id, NULL); RETURN NULL; END $$;
						CREATE TRIGGER keep_mine AFTER DELETE ON app."my.orders" FOR EACH ROW EXECUTE FUNCTION app.keep_mine();`,
					tables:  []string{`app."my.orders"`},
					wantErr: inserted("1 insertion", "app.my.orders", ", which allow_unplanned_changes of {settings} cannot name, since its name holds a dot"),
				},
				{
					// A declared table of mode sync holds no row that the
					// declaration lacks, so naming it would not help: the
					// comparison before the commit would find the row.
					name: "a declared table of mode sync whose deleted row a trigger puts back",
					setUp: `CREATE FUNCTION app.keep_plan() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN INSERT INTO app.plans VALUES (OLD.code); RETURN NULL; END $$;
						CREATE TRIGGER keep_plan AFTER DELETE ON app.plans FOR EACH ROW EXECUTE FUNCTION app.keep_plan();`,
					wantErr: inserted("1 insertion", "app.plans", ""),
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, insertedSchema+tt.setUp)
					files := tt.files
					if files == nil {
						files = map[string]string{"app/plans.csv": "code\nbasic\n"}
					}
					dir := writeFiles(t, files)
					decl, err := declaration.Load(dir, Parser{})
					if err != nil {
						t.Fatal(err)
					}
					names := make([]declaration.TableName, len(tt.unplanned))
					for i, n := range tt.unplanned {
						schema, table, _ := strings.Cut(n, ".")
						names[i] = tn(schema, table)
					}
					modes := map[declaration.TableName]config.Table{tn("app", "plans"): {Mode: config.ModeSync}}
					for name, mode := range tt.modes {
						modes[name] = config.Table{Mode: mode}
					}
					settings := config.New(modes, names...)
					tables := append([]string{"app.plans", "app.orders"}, tt.tables...)
					before := dump(t, db, tables...)
					r, err := applyWith(t, db, decl, settings, apply.Options{AllowDelete: true, MaxDelete: apply.DefaultMaxDelete})
					if tt.wantErr != "" {
						want := strings.ReplaceAll(tt.wantErr, "{settings}", filepath.Join(dir, config.FileName))
						if err == nil || err.Error() != want {
							t.Errorf("apply: %v\nwant %s", err, want)
						}
						if got := dump(t, db, tables...); !slices.Equal(got, before) {
							t.Errorf("rows after the failed apply: %v, want %v", got, before)
						}
						return
					}
					if err != nil {
						t.Fatalf("apply: %v", err)
					}
					if !reflect.DeepEqual(r.Unplanned, tt.want) || r.Deleted != 1 {
						t.Errorf("apply: %d deleted, unplanned %+v, want 1 deleted and %+v", r.Deleted, r.Unplanned, tt.want)
					}
					// The rows are compared in the order of Go, which does not
					// depend on the collation of the database.
					if got, want := slices.Sorted(slices.Values(dump(t, db, tables...))), slices.Sorted(slices.Values(tt.rows)); !slices.Equal(got, want) {
						t.Errorf("rows after the apply: %v, want %v", got, want)
					}
				})
			}
		})
	}
}
