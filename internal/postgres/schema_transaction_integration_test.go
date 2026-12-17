//go:build integration

package postgres

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// madeSchema holds plans, declared in mode sync without the plan legacy, and
// orders that reference the plans with ON DELETE CASCADE, one of them
// legacy, with a trigger of their own: the deletion of legacy deletes that
// order. once is the trigger AFTER DELETE of the plans, whose function runs
// the statement of a test, as a trigger that is meant to run once does.
func madeSchema(statement string) string {
	return `CREATE SCHEMA app;
		CREATE TABLE app.plans (code text PRIMARY KEY);
		INSERT INTO app.plans VALUES ('basic'), ('legacy');
		CREATE FUNCTION app.noop() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;
		CREATE TABLE app.orders (id integer PRIMARY KEY, plan_code text REFERENCES app.plans (code) ON DELETE CASCADE);
		INSERT INTO app.orders VALUES (1, 'basic'), (2, 'legacy');
		CREATE TRIGGER orders_audit AFTER UPDATE ON app.orders FOR EACH STATEMENT EXECUTE FUNCTION app.noop();
		CREATE FUNCTION app.once() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN ` + statement + ` RETURN NULL; END $$;
		CREATE TRIGGER plans_once AFTER DELETE ON app.plans FOR EACH STATEMENT EXECUTE FUNCTION app.once();`
}

// An apply whose transaction changes the schema of the tables that its
// deletions reach, through a trigger of its deletions, stops before its
// commit with an error that says that its transaction made the change, names
// the change as it was made, and says where to look, and the database is as
// it was (ADR-0082). The four cases of a report: a trigger that drops itself,
// a trigger of a referencing table that it drops, a referencing table that it
// renames and creates again, and a partition that it detaches or drops,
// which the checks of the relations (ADR-0063) name first. Then the changes
// that take a weaker lock than ACCESS EXCLUSIVE: a trigger created, a
// foreign key added, a trigger disabled, or enabled always, and a rule
// created, a trigger renamed, and a trigger created on a partitioned table,
// which PostgreSQL clones on its partitions. The apply reads the schema
// before its first write, so a change that a trigger of an insert makes,
// before the first deletion, is one of its transaction too.
func TestApplyNamesTheSchemaChangesOfItsTransaction(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			const compared = "whose schema decides what the deletions do"
			// made is the error of the changes of the transaction: did names
			// the first, does what to look for, and more counts the others.
			made := func(did, does, more string) string {
				return "the transaction of the apply changed the schema of the tables that the deletions reach: " + causes + did + " while the apply ran" + more + ", " +
					"so the deletions may have done other than the plan shows: the apply stops before its commit, and nothing was changed: " +
					"find what " + does + amongTail
			}
			// regions holds orders partitioned by their region, which
			// reference the plans with ON DELETE CASCADE, one of them legacy,
			// in the partition us.
			regions := func(statement string) string {
				return `CREATE SCHEMA app;
					CREATE TABLE app.plans (code text PRIMARY KEY);
					INSERT INTO app.plans VALUES ('basic'), ('legacy');
					CREATE TABLE app.orders (id integer, region text, plan_code text REFERENCES app.plans (code) ON DELETE CASCADE,
						PRIMARY KEY (id, region)) PARTITION BY LIST (region);
					CREATE TABLE app.orders_eu PARTITION OF app.orders FOR VALUES IN ('eu');
					CREATE TABLE app.orders_us PARTITION OF app.orders FOR VALUES IN ('us');
					INSERT INTO app.orders VALUES (1, 'eu', 'basic'), (2, 'us', 'legacy'), (3, 'us', 'basic');
					CREATE FUNCTION app.noop() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;
					CREATE FUNCTION app.once() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN ` + statement + ` RETURN NULL; END $$;
					CREATE TRIGGER plans_once AFTER DELETE ON app.plans FOR EACH STATEMENT EXECUTE FUNCTION app.once();`
			}
			for _, tt := range []struct {
				name, schema string
				// plans is the declared file of the plans, which holds basic
				// alone where it is empty.
				plans string
				// tables are the tables to dump before the apply and after it.
				tables  []string
				wantErr string
			}{
				{
					name:    "a trigger of the declared table that drops itself",
					schema:  madeSchema("DROP TRIGGER plans_once ON app.plans;"),
					wantErr: made(`dropped trigger "plans_once" of table app.plans`, `drops trigger "plans_once" of table app.plans`, ""),
				},
				{
					name:    "a trigger of a referencing table, which a trigger drops",
					schema:  madeSchema("DROP TRIGGER orders_audit ON app.orders;"),
					wantErr: made(`dropped trigger "orders_audit" of table app.orders`, `drops trigger "orders_audit" of table app.orders`, ""),
				},
				{
					// The rename comes first: the foreign key of the new table is
					// one more change, which the rename explains.
					name: "a referencing table, which a trigger renames and creates again",
					schema: madeSchema(`ALTER TABLE app.orders RENAME TO orders_old;
						CREATE TABLE app.orders (id integer PRIMARY KEY, plan_code text REFERENCES app.plans (code) ON DELETE CASCADE);`),
					tables: []string{"app.plans", "app.orders"},
					wantErr: "table app.orders, " + compared + ", is named app.orders_old in the transaction of the apply: " + causes +
						"renamed it while the apply ran, so nothing was written: find what renames table app.orders" + amongTail,
				},
				{
					name:   "a partition of a referencing table, which a trigger detaches",
					schema: regions("ALTER TABLE app.orders DETACH PARTITION app.orders_us;"),
					tables: []string{"app.plans", "app.orders_eu", "app.orders_us"},
					wantErr: "table app.orders_us, " + compared + ", is no longer a partition of table app.orders in the transaction of the apply: " + causes +
						"detached it while the apply ran, so nothing was written: find what detaches table app.orders_us from table app.orders" + amongTail,
				},
				{
					name:   "a partition of a referencing table, which a trigger drops",
					schema: regions("DROP TABLE app.orders_us;"),
					tables: []string{"app.plans", "app.orders_eu", "app.orders_us"},
					wantErr: "table app.orders_us, " + compared + ", is gone from the transaction of the apply: " + causes +
						"dropped it while the apply ran, so nothing was written: find what drops table app.orders_us" + amongTail,
				},
				{
					name:    "a trigger of the declared table, which a trigger creates",
					schema:  madeSchema("CREATE TRIGGER plans_noop AFTER UPDATE ON app.plans FOR EACH STATEMENT EXECUTE FUNCTION app.noop();"),
					wantErr: made(`created trigger "plans_noop" of table app.plans`, `creates trigger "plans_noop" of table app.plans`, ""),
				},
				{
					name:   "a foreign key of a referencing table, which a trigger adds",
					schema: madeSchema("ALTER TABLE app.orders ADD CONSTRAINT orders_plan_check_fkey FOREIGN KEY (plan_code) REFERENCES app.plans (code);"),
					wantErr: made(`added foreign key "orders_plan_check_fkey" of table app.orders, which references table app.plans,`,
						`adds foreign key "orders_plan_check_fkey" of table app.orders, which references table app.plans`, ""),
				},
				{
					name:    "a trigger of a referencing table, which a trigger disables",
					schema:  madeSchema("ALTER TABLE app.orders DISABLE TRIGGER orders_audit;"),
					wantErr: made(`disabled trigger "orders_audit" of table app.orders`, `disables trigger "orders_audit" of table app.orders`, ""),
				},
				{
					name:   "a trigger of a referencing table, which a trigger enables always",
					schema: madeSchema("ALTER TABLE app.orders ENABLE ALWAYS TRIGGER orders_audit;"),
					wantErr: made(`enabled trigger "orders_audit" of table app.orders for other values of session_replication_role`,
						`enables trigger "orders_audit" of table app.orders for other values of session_replication_role`, ""),
				},
				{
					name:    "a rule of a referencing table, which a trigger creates",
					schema:  madeSchema("CREATE RULE orders_seen AS ON UPDATE TO app.orders DO ALSO NOTIFY orders_seen;"),
					wantErr: made(`created rule "orders_seen" of table app.orders`, `creates rule "orders_seen" of table app.orders`, ""),
				},
				{
					name:   "a trigger of a referencing table, which a trigger renames",
					schema: madeSchema("ALTER TRIGGER orders_audit ON app.orders RENAME TO orders_audit_old;"),
					wantErr: made(`renamed trigger "orders_audit" of table app.orders to "orders_audit_old"`,
						`renames trigger "orders_audit" of table app.orders`, ""),
				},
				{
					// The insert of premium comes before the deletion of legacy.
					name: "a trigger of a referencing table, which a trigger of an insert drops",
					schema: madeSchema("") + `
						CREATE FUNCTION app.on_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN DROP TRIGGER orders_audit ON app.orders; RETURN NULL; END $$;
						CREATE TRIGGER plans_insert AFTER INSERT ON app.plans FOR EACH STATEMENT EXECUTE FUNCTION app.on_insert();`,
					plans:   "code\nbasic\npremium\n",
					wantErr: made(`dropped trigger "orders_audit" of table app.orders`, `drops trigger "orders_audit" of table app.orders`, ""),
				},
				{
					name:   "a trigger of a partitioned referencing table, which a trigger creates",
					schema: regions("CREATE TRIGGER orders_noop AFTER UPDATE ON app.orders FOR EACH ROW EXECUTE FUNCTION app.noop();"),
					tables: []string{"app.plans", "app.orders_eu", "app.orders_us"},
					wantErr: made(`created trigger "orders_noop" of table app.orders`, `creates trigger "orders_noop" of table app.orders`,
						", and made 2 more changes to that schema"),
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, tt.schema)
					plans := tt.plans
					if plans == "" {
						plans = "code\nbasic\n"
					}
					dir := writeFiles(t, map[string]string{"app/plans.csv": plans})
					decl, err := declaration.Load(dir, Parser{})
					if err != nil {
						t.Fatal(err)
					}
					tables := tt.tables
					if tables == nil {
						tables = []string{"app.plans", "app.orders"}
					}
					// schema lists the triggers with their states, the constraints,
					// the rules, and the relations of the schema app.
					schema := "SELECT tgname::text || ' ' || tgenabled::text FROM pg_trigger WHERE NOT tgisinternal " +
						"UNION ALL SELECT conname::text FROM pg_constraint WHERE connamespace = 'app'::regnamespace " +
						"UNION ALL SELECT rulename::text FROM pg_rewrite JOIN pg_class ON pg_class.oid = ev_class WHERE relnamespace = 'app'::regnamespace AND relkind <> 'v' " +
						"UNION ALL SELECT relname::text FROM pg_class WHERE relnamespace = 'app'::regnamespace ORDER BY 1"
					before, objects := dump(t, db, tables...), db.Query(t, schema)
					settings := config.New(map[declaration.TableName]config.Table{tn("app", "plans"): {Mode: config.ModeSync}})
					_, err = applyWith(t, db, decl, settings, apply.Options{AllowDelete: true, MaxDelete: apply.DefaultMaxDelete})
					if err == nil || err.Error() != tt.wantErr {
						t.Errorf("apply: %v\nwant %s", err, tt.wantErr)
					}
					if got := dump(t, db, tables...); !slices.Equal(got, before) {
						t.Errorf("rows after the failed apply: %v, want %v", got, before)
					}
					if got := db.Query(t, schema); !slices.EqualFunc(got, objects, slices.Equal) {
						t.Errorf("schema after the failed apply: %v, want %v", got, objects)
					}
				})
			}
		})
	}
}

// Where another session changes an object of the schema of the tables that
// the deletions reach while the apply runs, and the transaction of the apply
// changes it again, the transaction sees both versions of its row, and the
// error names both changes and the step that tells them apart. Where the
// other session changes one object and the transaction another, the error
// names the change of the transaction, which the comparison with the newest
// catalogs (ADR-0048) would name as the opposite change of another session;
// and the change of another session alone stays one of another session
// (ADR-0082).
func TestApplyTellsTheSchemaChangesOfItsTransactionFromThoseOfAnotherSession(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			// The foreign key is NO ACTION, and no order references legacy: the
			// deletion locks the orders in ROW SHARE mode alone, which lets
			// another session enable, disable, or create a trigger of theirs.
			const schema = `CREATE SCHEMA app;
				CREATE TABLE app.plans (code text PRIMARY KEY);
				INSERT INTO app.plans VALUES ('basic'), ('legacy');
				CREATE FUNCTION app.noop() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;
				CREATE TABLE app.orders (id integer PRIMARY KEY, plan_code text REFERENCES app.plans (code));
				INSERT INTO app.orders VALUES (1, 'basic');
				CREATE TRIGGER orders_audit AFTER UPDATE ON app.orders FOR EACH STATEMENT EXECUTE FUNCTION app.noop();`
			for _, tt := range []struct {
				name string
				// trigger runs after the deletion of legacy, once the test let it
				// go, and concurrent in another session while it waits.
				trigger, concurrent string
				wantErr             string
			}{
				{
					name:       "a trigger that another session disables, and that a trigger enables always",
					trigger:    "ALTER TABLE app.orders ENABLE ALWAYS TRIGGER orders_audit;",
					concurrent: "ALTER TABLE app.orders DISABLE TRIGGER orders_audit",
					wantErr: `another session changed trigger "orders_audit" of table app.orders after the apply began, and ` + causes +
						"changed it again in the transaction of the apply, so the apply cannot tell what either did to it: " +
						"the apply stops before its commit, and nothing was changed: " +
						"run the apply again, and make schema changes before an apply, not while it runs; if it stops again, " +
						`find what changes trigger "orders_audit" of table app.orders` + amongTail,
				},
				{
					name:       "a trigger that another session disables, and another that a trigger creates",
					trigger:    "CREATE TRIGGER plans_noop AFTER UPDATE ON app.plans FOR EACH STATEMENT EXECUTE FUNCTION app.noop();",
					concurrent: "ALTER TABLE app.orders DISABLE TRIGGER orders_audit",
					wantErr: "the transaction of the apply changed the schema of the tables that the deletions reach: " + causes +
						`created trigger "plans_noop" of table app.plans while the apply ran, ` +
						"so the deletions may have done other than the plan shows: the apply stops before its commit, and nothing was changed: " +
						`find what creates trigger "plans_noop" of table app.plans` + amongTail,
				},
				{
					name:       "a trigger that another session creates, while a trigger changes nothing",
					trigger:    "PERFORM 1;",
					concurrent: "CREATE TRIGGER orders_noop AFTER UPDATE ON app.orders FOR EACH STATEMENT EXECUTE FUNCTION app.noop()",
					wantErr: `another session changed the schema while the apply ran: it created or renamed trigger "orders_noop" of table app.orders after the apply began, ` +
						"so the deletions may have done other than the plan shows: the apply stops before its commit, and nothing was changed: " +
						"run the apply again, and make schema changes before an apply, not while it runs",
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, schema+`CREATE FUNCTION app.once() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN PERFORM pg_advisory_xact_lock(4242); `+tt.trigger+` RETURN NULL; END $$;
						CREATE TRIGGER plans_once AFTER DELETE ON app.plans FOR EACH STATEMENT EXECUTE FUNCTION app.once();`)
					dir := writeFiles(t, map[string]string{"app/plans.csv": "code\nbasic\n"})
					decl, err := declaration.Load(dir, Parser{})
					if err != nil {
						t.Fatal(err)
					}
					settings := config.New(map[declaration.TableName]config.Table{tn("app", "plans"): {Mode: config.ModeSync}})
					lock := holder(t, db, "SELECT pg_advisory_xact_lock(4242)")
					applied := make(chan error, 1)
					go func() {
						s, err := ConnectConfig(t.Context(), db.Config, Options{Dir: dir, Apply: true})
						if err != nil {
							applied <- err
							return
						}
						_, err = apply.Run(t.Context(), decl, settings, s, apply.Options{AllowDelete: true, MaxDelete: apply.DefaultMaxDelete})
						if cerr := s.Close(context.Background()); err == nil {
							err = cerr
						}
						applied <- err
					}()
					waitForBackend(t, db, "wait_event = 'advisory'")
					db.Exec(t, "SET lock_timeout = '30s'; "+tt.concurrent)
					before := dump(t, db, "app.plans", "app.orders")
					if err := lock.Rollback(t.Context()); err != nil {
						t.Fatal(err)
					}
					select {
					case err := <-applied:
						if err == nil || err.Error() != tt.wantErr {
							t.Errorf("apply: %v\nwant %s", err, tt.wantErr)
						}
					case <-time.After(2 * time.Minute):
						t.Fatal("the apply did not end")
					}
					if got := dump(t, db, "app.plans", "app.orders"); !slices.Equal(got, before) {
						t.Errorf("rows after the failed apply: %v, want %v", got, before)
					}
				})
			}
		})
	}
}
