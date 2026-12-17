//go:build integration

package postgres

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/dialect"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// eventTriggersHintOf is the hint of an error of a DDL command of kortopi that
// event triggers can have fired for: command is its command tag, and names
// the event triggers, each with its event.
func eventTriggersHintOf(command, names string) string {
	return " (hint: the event triggers on DDL commands fire for the temporary tables of a run, and these can fire for " + command + ": " + names + ")"
}

// A DDL command of kortopi that fails, the creation or the drop of a
// temporary table, gets a hint that names the event triggers on DDL commands
// that can have fired for it, each with its event: those enabled, whose
// event the command raises, without tags or with its tag. The error of
// PostgreSQL stays as it was before the hint, and without such an event
// trigger, or where the read of the event triggers fails, the error is the
// error of PostgreSQL alone (ADR-0082). Each case has a database of its own,
// since an event trigger fires for every session of its database.
func TestDDLErrorsNameTheEventTriggersThatCanFire(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			// logDDL is the event trigger of a report, whose function writes a
			// table that the role of the plan may not write.
			const logDDL = `CREATE TABLE public.ddl_log (at timestamptz NOT NULL DEFAULT now(), tag text NOT NULL);
				CREATE FUNCTION public.log_ddl() RETURNS event_trigger LANGUAGE plpgsql AS $$
				BEGIN INSERT INTO public.ddl_log (tag) VALUES (tg_tag); END $$;
				CREATE EVENT TRIGGER log_ddl ON ddl_command_end EXECUTE FUNCTION public.log_ddl();`
			// others are event triggers that cannot fire for the creation of a
			// temporary table: one of the drops, one of another tag, and one
			// that is disabled, beside one that can, which does nothing.
			const others = `CREATE FUNCTION public.noop() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN END $$;
				CREATE EVENT TRIGGER drops ON sql_drop EXECUTE FUNCTION public.noop();
				CREATE EVENT TRIGGER creates ON ddl_command_start WHEN TAG IN ('CREATE TABLE') EXECUTE FUNCTION public.noop();
				CREATE EVENT TRIGGER disabled ON ddl_command_start EXECUTE FUNCTION public.noop();
				ALTER EVENT TRIGGER disabled DISABLE;
				CREATE EVENT TRIGGER "Starts" ON ddl_command_start WHEN TAG IN ('CREATE TABLE AS') EXECUTE FUNCTION public.noop();`
			const permission = "create the temporary table of table app.plans: ERROR: permission denied for table ddl_log (SQLSTATE 42501)"
			for _, tt := range []struct {
				name string
				// setUp follows a schema app with the table app.plans; role is
				// true for a plan as a role that may read the table and nothing
				// more.
				setUp   string
				role    bool
				files   map[string]string
				wantErr string
			}{
				{
					name: "an event trigger whose function lacks a privilege", setUp: logDDL, role: true,
					wantErr: permission + eventTriggersHintOf("CREATE TABLE AS", "log_ddl (ddl_command_end)"),
				},
				{
					name: "an event trigger whose function lacks a privilege, beside others", setUp: logDDL + others, role: true,
					wantErr: permission + eventTriggersHintOf("CREATE TABLE AS", "Starts (ddl_command_start), log_ddl (ddl_command_end)"),
				},
				{
					// The role may not use the type of a column, which a temporary
					// table of the column needs: no event trigger can fire.
					name: "a failure where no event trigger can fire",
					setUp: `CREATE TYPE app.mood AS ENUM ('calm'); REVOKE USAGE ON TYPE app.mood FROM PUBLIC;
						ALTER TABLE app.plans ADD COLUMN mood app.mood;
						CREATE FUNCTION public.noop() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN END $$;
						CREATE EVENT TRIGGER drops ON sql_drop EXECUTE FUNCTION public.noop();`,
					role: true, files: map[string]string{"app/plans.csv": "code,mood\nbasic,calm\n"},
					wantErr: "create the temporary table of table app.plans: ERROR: permission denied for type app.mood (SQLSTATE 42501)",
				},
				{
					name:  "an event trigger whose function lacks a privilege, where the read of the event triggers fails",
					setUp: logDDL + `REVOKE SELECT ON pg_catalog.pg_event_trigger FROM PUBLIC;`, role: true,
					wantErr: permission,
				},
				{
					// The words for relative times are checked in a temporary
					// table of text, which the check drops.
					name: "an event trigger that refuses the drop of a temporary table",
					setUp: `ALTER TABLE app.plans ADD COLUMN since date;
						CREATE FUNCTION public.no_drops() RETURNS event_trigger LANGUAGE plpgsql AS $$
						BEGIN RAISE EXCEPTION 'drops are logged elsewhere'; END $$;
						CREATE EVENT TRIGGER no_drops ON sql_drop WHEN TAG IN ('DROP TABLE') EXECUTE FUNCTION public.no_drops();`,
					files: map[string]string{"app/plans.csv": "code,since\nbasic,2026-01-01\n"},
					wantErr: "drop the text of the declared rows of table app.plans: ERROR: drops are logged elsewhere (SQLSTATE P0001)" +
						eventTriggersHintOf("DROP TABLE", "no_drops (sql_drop)"),
				},
				{
					name: "an event trigger that refuses the table of the effect of the deletions",
					setUp: `INSERT INTO app.plans VALUES ('legacy');
						CREATE FUNCTION public.no_tables() RETURNS event_trigger LANGUAGE plpgsql AS $$
						BEGIN RAISE EXCEPTION 'no tables here'; END $$;
						CREATE EVENT TRIGGER no_tables ON ddl_command_start WHEN TAG IN ('CREATE TABLE') EXECUTE FUNCTION public.no_tables();`,
					wantErr: "follow the foreign keys that reference the rows to delete: create the table of the effect of the deletions: " +
						"ERROR: no tables here (SQLSTATE P0001)" +
						eventTriggersHintOf("CREATE TABLE", "no_tables (ddl_command_start)"),
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, `CREATE SCHEMA app; CREATE TABLE app.plans (code text PRIMARY KEY); INSERT INTO app.plans VALUES ('basic');`+tt.setUp)
					cfg := db.Config
					if tt.role {
						cfg = db.Role(t, "planner")
						role := quoteIdent(cfg.User)
						db.Exec(t, "GRANT USAGE ON SCHEMA app TO "+role+"; GRANT SELECT ON ALL TABLES IN SCHEMA app TO "+role)
					}
					files := tt.files
					if files == nil {
						files = map[string]string{"app/plans.csv": "code\nbasic\n"}
					}
					dir := writeFiles(t, files)
					decl, err := declaration.Load(dir, Parser{})
					if err != nil {
						t.Fatal(err)
					}
					settings := config.New(map[declaration.TableName]config.Table{tn("app", "plans"): {Mode: config.ModeSync}})
					_, err = plan.Build(t.Context(), decl, settings, db.sessionWith(t, cfg, dir), plan.Options{})
					if err == nil || err.Error() != tt.wantErr {
						t.Errorf("plan: %v\nwant %s", err, tt.wantErr)
					}
				})
			}
		})
	}
}

// A pick of an apply, the creation of a temporary table in the batch of a
// write, that fails names the event triggers that can have fired for it, as
// the session reads them after the rollback, before the advice of the
// error, and nothing is changed; an interrupt after the failure, which ends
// the read, leaves the error of PostgreSQL alone (ADR-0082). The event
// trigger refuses a pick that reads the table with ONLY, and the apply has
// rows to delete alone.
func TestApplyNamesTheEventTriggersOfAFailedPick(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			const failed = "pick the rows to delete from table app.plans: no picks here"
			for _, tt := range []struct {
				name        string
				interrupted bool
				wantErr     string
			}{
				{name: "after the rollback", wantErr: failed + eventTriggersHintOf("CREATE TABLE AS", "no_picks (ddl_command_end)")},
				{name: "with an interrupt after the failure", interrupted: true, wantErr: failed},
			} {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, `CREATE SCHEMA app; CREATE TABLE app.plans (code text PRIMARY KEY); INSERT INTO app.plans VALUES ('basic'), ('legacy');
						CREATE FUNCTION public.no_picks() RETURNS event_trigger LANGUAGE plpgsql AS $$
						BEGIN IF current_query() LIKE '%FROM ONLY%' THEN RAISE EXCEPTION 'no picks here'; END IF; END $$;
						CREATE EVENT TRIGGER no_picks ON ddl_command_end WHEN TAG IN ('CREATE TABLE AS') EXECUTE FUNCTION public.no_picks();`)
					dir := writeFiles(t, map[string]string{"app/plans.csv": "code\nbasic\n"})
					decl, err := declaration.Load(dir, Parser{})
					if err != nil {
						t.Fatal(err)
					}
					before := dump(t, db, "app.plans")
					ctx, interrupt := context.WithCancel(runContext(t))
					defer interrupt()
					s, err := ConnectConfig(ctx, db.Config, Options{Dir: dir, Apply: true})
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = s.Close(context.Background()) })
					if tt.interrupted {
						s.afterFailedWrite = interrupt
					}
					settings := config.New(map[declaration.TableName]config.Table{tn("app", "plans"): {Mode: config.ModeSync}})
					_, err = apply.Run(ctx, decl, settings, s, apply.Options{AllowDelete: true, MaxDelete: apply.DefaultMaxDelete})
					var first *dialect.FailedBeforeInterruptError
					if err == nil || err.Error() != tt.wantErr || errors.As(err, &first) != tt.interrupted {
						t.Errorf("apply: %v\nwant %s", err, tt.wantErr)
					}
					// No statement runs at the interrupt, and the transaction
					// is still open on the connection: Close rolls it back,
					// and the server confirms the end of the session.
					if err := s.Close(context.Background()); err != nil {
						t.Fatalf("Close = %v, want the end of the session confirmed", err)
					}
					if got := dump(t, db, "app.plans"); !slices.Equal(got, before) {
						t.Errorf("rows after the failed apply: %v, want %v", got, before)
					}
				})
			}
		})
	}
}
