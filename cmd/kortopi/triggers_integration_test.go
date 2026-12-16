//go:build integration

package main

import (
	"testing"

	"github.com/ma-chisuke/kortopi/internal/postgres/pgtest"
)

// shopTriggers is a declared table with triggers, whose deletion cascades
// into a table with a trigger and a rule, in a database with an event
// trigger on DDL commands. Each trigger and the rule log into shop.log.
const shopTriggers = `CREATE SCHEMA shop;
CREATE TABLE shop.plans (code text PRIMARY KEY, name text NOT NULL, price integer NOT NULL);
INSERT INTO shop.plans VALUES ('basic', 'Basic', 10), ('legacy', 'Legacy', 5), ('pro', 'Pro', 20);
CREATE TABLE shop.subscriptions (id integer PRIMARY KEY, plan_code text REFERENCES shop.plans ON DELETE CASCADE);
INSERT INTO shop.subscriptions VALUES (1, 'legacy'), (2, 'basic');
CREATE TABLE shop.log (what text);
CREATE FUNCTION shop.audit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	INSERT INTO shop.log VALUES (TG_NAME || ' ' || TG_OP);
	RETURN NULL;
END $$;
CREATE TRIGGER plans_audit AFTER INSERT OR UPDATE OR DELETE ON shop.plans FOR EACH ROW EXECUTE FUNCTION shop.audit();
CREATE TRIGGER plans_price AFTER UPDATE OF price ON shop.plans FOR EACH ROW EXECUTE FUNCTION shop.audit();
CREATE TRIGGER subscriptions_log AFTER DELETE ON shop.subscriptions FOR EACH ROW EXECUTE FUNCTION shop.audit();
CREATE RULE subscriptions_keep AS ON DELETE TO shop.subscriptions DO ALSO INSERT INTO shop.log VALUES ('subscriptions_keep');
CREATE FUNCTION shop.ddl() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN END $$;
CREATE EVENT TRIGGER ddl_audit ON ddl_command_end EXECUTE FUNCTION shop.ddl();`

// shopLogin is an event trigger on login, which PostgreSQL 17 and later
// have.
const shopLogin = `CREATE FUNCTION shop.greet() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN END $$;
CREATE EVENT TRIGGER greet ON login EXECUTE FUNCTION shop.greet();`

// TestPlanNamesTheTriggersThatCanFire runs a plan, a plan as SQL, and an
// apply with and without --allow-delete as the binary does, against each
// version, of shopTriggers, and from PostgreSQL 17 shopLogin (ADR-0081).
//
//   - The plan names them after its summary: the triggers of each kind of
//     write of the declared table, with a trigger UPDATE OF a compared
//     column that the update leaves as it is, those of the table that the
//     cascade reaches, and the event triggers.
//   - The plan as SQL names them in its header, without the trigger UPDATE
//     OF a column that it does not set, with the session_replication_role
//     for which the names hold, and without the event triggers: its
//     statements are no DDL commands. It names the triggers of the
//     deletion, which it holds as comments.
//   - An apply prints the same names with its plan, and commits. Without
//     --allow-delete, its plan names the triggers of the deletion that it
//     leaves out with the rest, and those triggers do not fire.
func TestPlanNamesTheTriggersThatCanFire(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			events := "ddl_audit (ddl_command_end)"
			if srv.Major >= 17 {
				events += ", greet (login)"
			}
			database := func() *pgtest.DB {
				db := srv.Database(t)
				db.Exec(t, shopTriggers)
				if srv.Major >= 17 {
					db.Exec(t, shopLogin)
				}
				return db
			}
			db := database()
			e := connect(t, db)
			dir := writeFiles(t, map[string]string{
				"shop/plans.csv": "code,name,price\nbasic,Basic,10\npro,Pro Plan,20\nteam,Team,30\n",
				"kortopi.toml":   "[tables.\"shop.plans\"]\nmode = \"sync\"\n",
			})
			planText := lines(
				"shop.plans (sync, key: code)",
				"  + code=team  name=Team  price=30",
				`  ~ code=pro  name: Pro -> "Pro Plan"`,
				"  - code=legacy",
				"  1 to insert, 1 to update, 1 to delete",
				"  Through foreign keys, the deletion of this row also reaches other rows:",
				"    1 row of shop.subscriptions (plan_code) references it through subscriptions_plan_code_fkey, ON DELETE CASCADE, so the deletion deletes this row too.",
				"",
				"Plan: 1 to insert, 1 to update, 1 to delete in 1 table.",
				"Through foreign keys, the deletion also deletes 1 row.",
				"The changes can fire these triggers and rules, and the plan does not show what they do:",
				"  shop.plans: plans_audit (INSERT, UPDATE, DELETE), plans_price (UPDATE)",
				"  shop.subscriptions, through a foreign key: subscriptions_log (DELETE), rule subscriptions_keep (DELETE)",
				"The run can fire these event triggers, and the plan does not show what they do: "+events+".",
			)
			code, stdout, stderr := runTest(t, append([]string{"plan", "--dir", dir, "--exit-code"}, e.conn...), e.dialects(t))
			checkRun(t, code, stdout, stderr, exitChanges, planText)

			code, stdout, stderr = runTest(t, append([]string{"plan", "--dir", dir, "--format", "sql"}, e.conn...), e.dialects(t))
			checkRun(t, code, stdout, stderr, exitOK, lines(
				"-- Written by kortopi from the data directory "+dir+", against the database "+db.Name+".",
				"-- It is the difference at the moment of the plan: 1 to insert, 1 to update, 1 to delete in 1 table.",
				"-- Through foreign keys, the deletion also deletes 1 row.",
				"-- The changes can fire these triggers and rules, and the plan does not show what they do:",
				"--   shop.plans: plans_audit (INSERT, UPDATE, DELETE)",
				"--   shop.subscriptions, through a foreign key: subscriptions_log (DELETE), rule subscriptions_keep (DELETE)",
				"-- The names are those of a session whose session_replication_role is origin.",
				"-- Run the statements in one transaction.",
				"",
				"-- These settings make the values below mean what they meant to the plan. SET LOCAL keeps them until the end of the transaction.",
				"SET LOCAL client_encoding = 'UTF8';",
				"SET LOCAL lc_monetary = 'C';",
				"SET LOCAL xmloption = content;",
				"SET LOCAL array_nulls = on;",
				"SET LOCAL timezone_abbreviations = 'Default';",
				"",
				"-- shop.plans: 1 to insert, 1 to update",
				`INSERT INTO "shop"."plans" ("code", "name", "price") VALUES`,
				"  ('team', 'Team', '30');",
				`UPDATE ONLY "shop"."plans" SET "name" = 'Pro Plan' WHERE "code" OPERATOR("pg_catalog".=) 'pro'::"pg_catalog"."text";`,
				"",
				"-- The deletions, in the reverse order of the foreign keys. An apply makes them only with --allow-delete,",
				`-- so they are comments here: remove the "-- " before every line of a statement to run it.`,
				"",
				"-- shop.plans: 1 to delete",
				"-- Through foreign keys, the deletion of this row also reaches other rows:",
				"--   1 row of shop.subscriptions (plan_code) references it through subscriptions_plan_code_fkey, ON DELETE CASCADE, so the deletion deletes this row too.",
				`-- DELETE FROM ONLY "shop"."plans" AS s USING (VALUES`,
				`--   ('legacy'::"pg_catalog"."text")`,
				`-- ) AS d ("code") WHERE s."code" OPERATOR("pg_catalog".=) d."code";`,
			))

			code, stdout, stderr = runTest(t, append([]string{"apply", "--dir", dir, "--allow-delete"}, e.conn...), e.dialects(t))
			checkRun(t, code, stdout, stderr, exitOK, planText+lines(
				"",
				"Applied: 1 inserted, 1 updated, 1 deleted.",
				"Through foreign keys, the deletion also deleted 1 row.",
			))
			if got, want := db.Query(t, "SELECT string_agg(what, ', ' ORDER BY what) FROM shop.log")[0][0],
				"plans_audit DELETE, plans_audit INSERT, plans_audit UPDATE, plans_price UPDATE, subscriptions_keep, subscriptions_log DELETE"; got != want {
				t.Errorf("what the triggers and the rule logged: %s, want %s", got, want)
			}

			// Without --allow-delete, in a database of its own.
			kept := database()
			e = connect(t, kept)
			code, stdout, stderr = runTest(t, append([]string{"apply", "--dir", dir}, e.conn...), e.dialects(t))
			checkRun(t, code, stdout, stderr, exitOK, planText+lines(
				"",
				"Applied: 1 inserted, 1 updated, 0 deleted.",
				"Not deleted: 1 row of 1 table. Through foreign keys, its deletion would also delete 1 row. Run apply with --allow-delete to delete it.",
			))
			if got, want := kept.Query(t, "SELECT string_agg(what, ', ' ORDER BY what) FROM shop.log")[0][0],
				"plans_audit INSERT, plans_audit UPDATE, plans_price UPDATE"; got != want {
				t.Errorf("what the triggers and the rule logged in an apply without --allow-delete: %s, want %s", got, want)
			}
		})
	}
}
