//go:build integration

package postgres

import (
	"cmp"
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

// codesSchema is a table of codes, partitioned by their kind, whose
// partition of kind a a declaration declares in mode sync.
const codesSchema = `
CREATE SCHEMA app;
CREATE TABLE app.codes (kind text, code text, PRIMARY KEY (kind, code)) PARTITION BY LIST (kind);
CREATE TABLE app.codes_a PARTITION OF app.codes FOR VALUES IN ('a');
CREATE TABLE app.codes_b PARTITION OF app.codes FOR VALUES IN ('b');
INSERT INTO app.codes VALUES ('a', 'x'), ('a', 'y'), ('b', 'z');
`

// An apply that deletes stops before its commit when the database counted
// insertions into a table whose rows the deletions delete or change beyond
// those that the plan explains, by the partitioned table at the top of its
// tree (ADR-0053): the trigger of issue 70, which puts a deleted row back;
// a trigger, a statement trigger, and a rule that insert other rows; a
// trigger of a table that the deletions do not reach, which a trigger of the
// deletion writes; an insertion that a block of a trigger rolled back; a
// constraint trigger deferred to the commit; triggers of tables that SET
// NULL and SET DEFAULT change; and a trigger that inserts into another
// partition of a tree that the deletions reach. A table whose counts go back,
// as after a TRUNCATE, stops the apply too. A table that the deletions do not
// reach may gain rows, the inserts of the apply come before its first
// deletion, a row that SET NULL moves to another partition is one insertion
// that the plan explains, and a table of allow_unplanned_changes may gain
// rows, which the apply returns. Every error is compared whole, so that the
// advice to name a table shows only where naming it helps, and the cases
// where it does not, with the table named, show that the apply still stops.
func TestApplyEffectOfInsertionsWhereTheDeletionsReach(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			// inserted is the error of the insertions into table, with what
			// follows the advice to change the trigger.
			inserted := func(what, table, after string) string {
				return "after its first deletion, the database counted " + what + " in table " + table + " for the transaction, and the plan counted 0: " +
					"a trigger, a rule, or a constraint trigger deferred to the commit inserted rows into the table, which the deletions reach, " +
					"or attempted to in a block that it rolled back, which the count holds too, so nothing was written: " +
					"find the trigger, the rule, or the constraint trigger that inserts rows into table " + table + ", on that table or on another, and change it" + after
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
			ordersByID := `CREATE SCHEMA app;
				CREATE TABLE app.plans (code text PRIMARY KEY);
				CREATE TABLE app.orders (id integer PRIMARY KEY, plan_code text REFERENCES app.plans ON DELETE CASCADE, note text NOT NULL DEFAULT '')
					PARTITION BY RANGE (id);
				CREATE TABLE app.orders_lo PARTITION OF app.orders FOR VALUES FROM (MINVALUE) TO (100);
				CREATE TABLE app.orders_hi PARTITION OF app.orders FOR VALUES FROM (100) TO (MAXVALUE);
				INSERT INTO app.plans VALUES ('basic'), ('legacy');
				INSERT INTO app.orders VALUES (1, 'basic'), (2, 'legacy');
				CREATE FUNCTION app.keep_hi() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN INSERT INTO app.orders VALUES (OLD.id + 100, NULL, 'kept'); RETURN NULL; END $$;
				CREATE TRIGGER keep_hi AFTER DELETE ON app.orders FOR EACH ROW EXECUTE FUNCTION app.keep_hi();`
			keepCode := `CREATE FUNCTION app.keep_code() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN INSERT INTO app.codes VALUES (OLD.kind, OLD.code); RETURN NULL; END $$;
				CREATE TRIGGER keep_code AFTER DELETE ON app.codes_a FOR EACH ROW EXECUTE FUNCTION app.keep_code();`
			logCode := `CREATE FUNCTION app.log_code() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN INSERT INTO app.codes VALUES ('b', 'deleted ' || OLD.code); RETURN NULL; END $$;
				CREATE TRIGGER log_code AFTER DELETE ON app.codes_a FOR EACH ROW EXECUTE FUNCTION app.log_code();`
			codesFiles := map[string]string{"app/codes_a.csv": "kind,code\na,x\n"}
			codesModes := map[declaration.TableName]config.Mode{tn("app", "codes_a"): config.ModeSync}
			auditLog := `CREATE FUNCTION app.audit_plan() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN INSERT INTO app.audit (plan_code, what) VALUES (NULL, 'deleted ' || OLD.code); RETURN OLD; END $$;
				CREATE TRIGGER audit_plan AFTER DELETE ON app.plans FOR EACH ROW EXECUTE FUNCTION app.audit_plan();`
			for _, tt := range []struct {
				name string
				// schema, when it is not empty, stands in place of
				// insertedSchema, and its declaration declares no plans.
				schema string
				// setUp follows insertedSchema, or schema.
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
					// The trigger belongs to the table whose rows the plan
					// deletes, not to the table that it inserts into.
					name: "a trigger of another table",
					setUp: `CREATE FUNCTION app.replace_order() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN INSERT INTO app.orders VALUES (3, NULL, 'replacement'); RETURN OLD; END $$;
						CREATE TRIGGER replace_order AFTER DELETE ON app.plans FOR EACH ROW EXECUTE FUNCTION app.replace_order();`,
					wantErr: inserted("1 insertion", "app.orders", naming("app.orders")),
				},
				{
					name: "a statement trigger of another table, with the deleted rows",
					setUp: `CREATE FUNCTION app.replace_all() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN INSERT INTO app.orders SELECT -2, NULL, 'kept: ' || g.code FROM gone AS g; RETURN NULL; END $$;
						CREATE TRIGGER replace_all AFTER DELETE ON app.plans REFERENCING OLD TABLE AS gone
							FOR EACH STATEMENT EXECUTE FUNCTION app.replace_all();`,
					wantErr: inserted("1 insertion", "app.orders", naming("app.orders")),
				},
				{
					// The trigger that inserts belongs to a table that the
					// deletions do not reach, which a trigger of the deletion
					// writes.
					name: "a trigger of a log that a trigger of the deletion writes",
					setUp: `CREATE TABLE app.log (what text);
						CREATE FUNCTION app.log_plan() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN INSERT INTO app.log VALUES (OLD.code); RETURN OLD; END $$;
						CREATE TRIGGER log_plan AFTER DELETE ON app.plans FOR EACH ROW EXECUTE FUNCTION app.log_plan();
						CREATE FUNCTION app.from_log() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN INSERT INTO app.orders VALUES (-2, NULL, 'from the log'); RETURN NEW; END $$;
						CREATE TRIGGER from_log AFTER INSERT ON app.log FOR EACH ROW EXECUTE FUNCTION app.from_log();`,
					tables:  []string{"app.log"},
					wantErr: inserted("1 insertion", "app.orders", naming("app.orders")),
				},
				{
					name:    "a rule that inserts",
					setUp:   `CREATE RULE keep AS ON DELETE TO app.orders DO ALSO INSERT INTO app.orders VALUES (-OLD.id, NULL, 'kept by a rule');`,
					wantErr: inserted("1 insertion", "app.orders", naming("app.orders")),
				},
				{
					// The rows cannot move between the partitions of the orders,
					// and the counts are those of the tree, which the setting can
					// name as a whole.
					name:    "a trigger that inserts into another partition of a tree that the deletions reach",
					schema:  ordersByID,
					tables:  []string{"app.orders_lo", "app.orders_hi"},
					wantErr: inserted("1 insertion", "app.orders", naming("app.orders")),
				},
				{
					name:      "a trigger that inserts into another partition of a tree that the deletions reach, which the setting names",
					schema:    ordersByID,
					files:     map[string]string{"app/plans.csv": "code\nbasic\n"},
					modes:     map[declaration.TableName]config.Mode{tn("app", "plans"): config.ModeSync},
					unplanned: []string{"app.orders"},
					tables:    []string{"app.plans", "app.orders_lo", "app.orders_hi"},
					want:      []apply.Unplanned{{Table: tn("app", "orders"), Inserted: 1}},
					rows:      []string{"app.plans (basic)", `app.orders_lo (1,basic,"")`, "app.orders_hi (102,,kept)"},
				},
				{
					// The partition of the codes of kind a holds the row that the
					// trigger puts back, which the declaration lacks, so naming
					// the tree would not help, as the next case shows.
					name:    "a declared partition of mode sync whose deleted row a trigger puts back",
					schema:  codesSchema,
					setUp:   keepCode,
					files:   codesFiles,
					modes:   codesModes,
					tables:  []string{"app.codes_a", "app.codes_b"},
					wantErr: inserted("1 insertion", "app.codes", ""),
				},
				{
					name:      "a declared partition of mode sync whose deleted row a trigger puts back, with the tree named",
					schema:    codesSchema,
					setUp:     keepCode,
					files:     codesFiles,
					modes:     codesModes,
					unplanned: []string{"app.codes"},
					tables:    []string{"app.codes_a", "app.codes_b"},
					wantErr: "{dir}app/codes_a.csv: after the writes of the apply, table app.codes_a still differs from the declaration in 1 row to delete: " +
						`- kind=a  code=y: declare the rows that the writes add to the table, or give the table mode upsert in [tables."app.codes_a"] of {settings}, which deletes no row` +
						"\n" + resultCauses,
				},
				{
					// A log in another partition of the tree is in the tree that
					// the deletions reach, and the setting can name the tree.
					name:    "a declared partition of mode sync whose trigger logs into another partition",
					schema:  codesSchema,
					setUp:   logCode,
					files:   codesFiles,
					modes:   codesModes,
					tables:  []string{"app.codes_a", "app.codes_b"},
					wantErr: inserted("1 insertion", "app.codes", naming("app.codes")),
				},
				{
					name:      "a declared partition of mode sync whose trigger logs into another partition, with the tree named",
					schema:    codesSchema,
					setUp:     logCode,
					files:     codesFiles,
					modes:     codesModes,
					unplanned: []string{"app.codes"},
					tables:    []string{"app.codes_a", "app.codes_b"},
					want:      []apply.Unplanned{{Table: tn("app", "codes"), Inserted: 1}},
					rows:      []string{"app.codes_a (a,x)", "app.codes_b (b,z)", `app.codes_b (b,"deleted y")`},
				},
				{
					// The plan shows the rows of the audit as changed, not as
					// deleted.
					name: "a log of the deletions in a table that SET NULL reaches",
					setUp: `CREATE TABLE app.audit (id serial PRIMARY KEY, plan_code text REFERENCES app.plans ON DELETE SET NULL, what text);
						INSERT INTO app.audit (plan_code, what) VALUES ('legacy', 'created');` + auditLog,
					tables:  []string{"app.audit"},
					wantErr: inserted("1 insertion", "app.audit", naming("app.audit")),
				},
				{
					name: "a log of the deletions in a table that SET DEFAULT reaches",
					setUp: `CREATE TABLE app.audit (id serial PRIMARY KEY, plan_code text DEFAULT 'basic' REFERENCES app.plans ON DELETE SET DEFAULT, what text);
						INSERT INTO app.audit (plan_code, what) VALUES ('legacy', 'created');` + auditLog,
					tables:  []string{"app.audit"},
					wantErr: inserted("1 insertion", "app.audit", naming("app.audit")),
				},
				{
					name: "rows that SET DEFAULT changes",
					setUp: `CREATE TABLE app.audit (id serial PRIMARY KEY, plan_code text DEFAULT 'basic' REFERENCES app.plans ON DELETE SET DEFAULT, what text);
						INSERT INTO app.audit (plan_code, what) VALUES ('legacy', 'created');`,
					tables: []string{"app.audit"},
					rows:   []string{"app.plans (basic)", `app.orders (1,basic,"")`, "app.audit (1,basic,created)"},
				},
				{
					// The inserts of the apply give the orders counts before the
					// first deletion, and the TRUNCATE sets them back.
					name: "a TRUNCATE of a table that the deletions reach",
					setUp: `CREATE FUNCTION app.welcome() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN INSERT INTO app.orders VALUES (100, NEW.code, 'welcome'); RETURN NEW; END $$;
						CREATE TRIGGER welcome AFTER INSERT ON app.plans FOR EACH ROW EXECUTE FUNCTION app.welcome();
						CREATE FUNCTION app.wipe() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN TRUNCATE app.orders; RETURN NULL; END $$;
						CREATE TRIGGER wipe BEFORE DELETE ON app.plans FOR EACH STATEMENT EXECUTE FUNCTION app.wipe();`,
					files: map[string]string{"app/plans.csv": "code\nbasic\npro\n"},
					wantErr: "after its first deletion, the database counted fewer deletions, updates, or insertions in table app.orders for the transaction than before it, " +
						"which a TRUNCATE of the table in the transaction does, so the apply cannot check what its deletions did there, and nothing was written: " +
						"find the trigger, the rule, or the constraint trigger that empties table app.orders, on that table or on another, and change it",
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
					schema := cmp.Or(tt.schema, insertedSchema)
					db.Exec(t, schema+tt.setUp)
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
					modes := make(map[declaration.TableName]config.Table)
					if _, ok := files["app/plans.csv"]; ok {
						modes[tn("app", "plans")] = config.Table{Mode: config.ModeSync}
					}
					for name, mode := range tt.modes {
						modes[name] = config.Table{Mode: mode}
					}
					settings := config.New(modes, names...)
					tables := tt.tables
					if tt.schema == "" {
						tables = append([]string{"app.plans", "app.orders"}, tt.tables...)
					}
					before := dump(t, db, tables...)
					r, err := applyWith(t, db, decl, settings, apply.Options{AllowDelete: true, MaxDelete: apply.DefaultMaxDelete})
					if tt.wantErr != "" {
						want := strings.ReplaceAll(tt.wantErr, "{settings}", filepath.Join(dir, config.FileName))
						want = strings.ReplaceAll(want, "{dir}", dir+string(filepath.Separator))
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
