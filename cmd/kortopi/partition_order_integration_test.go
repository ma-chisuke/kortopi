//go:build integration

package main

import (
	"slices"
	"strings"
	"testing"
)

// TestApplyOrderOfADeclaredPartitionCommand runs the case of issue 71 as the
// binary does, against each version: the declaration names a partition, and
// the partition holds the foreign key of its partitioned table, which
// references another declared table.
//
//   - The apply inserts the referenced row before the row of the partition,
//     and commits.
//   - The plan as SQL writes the two inserts in the same order.
//   - An apply that deletes the rows again deletes the row of the partition
//     before the referenced row.
func TestApplyOrderOfADeclaredPartitionCommand(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			db := srv.Database(t)
			db.Exec(t, `CREATE SCHEMA app;
				CREATE TABLE app.regions (id integer PRIMARY KEY);
				CREATE TABLE app.rates (id integer PRIMARY KEY, region_id integer) PARTITION BY RANGE (id);
				CREATE TABLE app.rates_low PARTITION OF app.rates FOR VALUES FROM (0) TO (100);
				ALTER TABLE app.rates ADD CONSTRAINT rates_region_id_fkey FOREIGN KEY (region_id) REFERENCES app.regions;`)
			e := connect(t, db)
			rows := func() []string {
				var got []string
				for _, r := range db.Query(t, `SELECT 'regions ' || coalesce(string_agg(id::text, ' ' ORDER BY id), '') FROM app.regions
					UNION ALL SELECT 'rates ' || coalesce(string_agg(id || '/' || region_id, ' ' ORDER BY id), '') FROM app.rates_low`) {
					got = append(got, r[0])
				}
				return got
			}
			dir := writeFiles(t, map[string]string{
				"app/rates_low.csv": "id,region_id\n1,7\n",
				"app/regions.csv":   "id\n7\n",
			})
			planText := lines(
				"app.rates_low (upsert, key: id)",
				"  + id=1  region_id=7",
				"  1 to insert, 0 to update",
				"",
				"app.regions (upsert, key: id)",
				"  + id=7",
				"  1 to insert, 0 to update",
				"",
				"Plan: 2 to insert, 0 to update, 0 to delete in 2 tables.",
			)

			code, stdout, stderr := e.command(t, "plan", "--dir", dir, "--format", "sql")
			checkRun(t, code, stdout, stderr, exitOK, stdout)
			regions, rates := strings.Index(stdout, `INSERT INTO "app"."regions"`), strings.Index(stdout, `INSERT INTO "app"."rates_low"`)
			if regions < 0 || rates < 0 || regions > rates {
				t.Errorf("plan as SQL, which should insert into app.regions before app.rates_low:\n%s", stdout)
			}

			code, stdout, stderr = e.command(t, "apply", "--dir", dir)
			checkRun(t, code, stdout, stderr, exitOK, planText+lines("", "Applied: 2 inserted, 0 updated, 0 deleted."))
			if got, want := rows(), []string{"regions 7", "rates 1/7"}; !slices.Equal(got, want) {
				t.Errorf("rows after the apply: %v, want %v", got, want)
			}

			empty := writeFiles(t, map[string]string{
				"app/rates_low.csv": "id,region_id\n",
				"app/regions.csv":   "id\n",
				"kortopi.toml":      "[tables.\"app.rates_low\"]\nmode = \"sync\"\n[tables.\"app.regions\"]\nmode = \"sync\"\n",
			})
			code, stdout, stderr = e.command(t, "apply", "--dir", empty, "--allow-delete")
			checkRun(t, code, stdout, stderr, exitOK, lines(
				"app.rates_low (sync, key: id)",
				"  - id=1",
				"  0 to insert, 0 to update, 1 to delete",
				"",
				"app.regions (sync, key: id)",
				"  - id=7",
				"  0 to insert, 0 to update, 1 to delete",
				"",
				"Plan: 0 to insert, 0 to update, 2 to delete in 2 tables.",
				"",
				"Applied: 0 inserted, 0 updated, 2 deleted.",
			))
			if got, want := rows(), []string{"regions ", "rates "}; !slices.Equal(got, want) {
				t.Errorf("rows after the deletions: %v, want %v", got, want)
			}
		})
	}
}
