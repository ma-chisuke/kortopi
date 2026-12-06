//go:build integration

package main

import (
	"testing"
)

// TestReadsAfterAFailedWriteInAPool runs, through the stand-in of a pooler,
// applies whose write fails, after which the session reads the catalogs
// outside a transaction, to give the advice of the error: the table that a
// foreign key references, the unique index that refused an update, and the
// action of a foreign key that refused a deletion. The stand-in hands the
// server connection over between two round trips, and drops the unnamed
// statement then, so each read takes one round trip, and the error gives
// the advice of what it read, as without the stand-in (ADR-0072).
//
// The rollback and the read after the failed write must end within
// failureReadWait, 2 seconds, or the advice names every cause that the read
// would have told apart. Through the stand-in, the rollback goes on the
// server connection that the failed transaction holds, and the read takes
// one of a pool of two that no other client uses, which the stand-in hands
// over at once, after its own statement: three statements on the loopback
// of the machine, which take milliseconds, also with the race detector on a
// busy runner. A machine slow enough to miss the bound fails the test with
// the advice of every cause in place of the expected one, not with a wait.
func TestReadsAfterAFailedWriteInAPool(t *testing.T) {
	const schema = `
		CREATE SCHEMA m;
		CREATE TABLE m.country (code text PRIMARY KEY);
		INSERT INTO m.country VALUES ('JP');
		CREATE TABLE m.city (id int PRIMARY KEY, country text NOT NULL REFERENCES m.country, name text NOT NULL UNIQUE);
		INSERT INTO m.city VALUES (1, 'JP', 'Tokyo'), (2, 'JP', 'Osaka');
		CREATE TABLE m.shop (id int PRIMARY KEY, city int NOT NULL REFERENCES m.city);
		INSERT INTO m.shop VALUES (1, 2);
	`
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			t.Parallel()
			for _, tt := range []struct {
				name  string
				files map[string]string
				args  []string
				want  string
			}{
				{
					name:  "the table that a foreign key references",
					files: map[string]string{"m/city.csv": "id,country,name\n1,JP,Tokyo\n2,JP,Osaka\n3,FR,Paris\n"},
					want: `kortopi: insert into table m.city: insert or update on table "city" violates foreign key constraint "city_country_fkey" ` +
						`(detail: Key (country)=(FR) is not present in table "country".) (constraint: city_country_fkey): ` +
						"a row refers to a row that does not exist: declare the referenced row too, or correct the reference",
				},
				{
					name:  "the unique index that refused an update",
					files: map[string]string{"m/city.csv": "id,country,name\n1,JP,Osaka\n2,JP,Tokyo\n"},
					// The key is not DEFERRABLE, and no foreign key
					// references it, which the read tells: the advice
					// names its creation as DEFERRABLE.
					want: `kortopi: update table m.city: duplicate key value violates unique constraint "city_name_key" ` +
						`(detail: Key (name)=(Osaka) already exists.) (constraint: city_name_key): ` +
						"another row already holds the value of a unique key other than the match key: " +
						"the row may be another declared row that holds the same value, a declared row whose value of the key the update changes too, " +
						"as when declared rows swap their values or pass them on, which fails because the key is not DEFERRABLE, " +
						"so PostgreSQL checks it for each row as the update writes it, " +
						"or a row that another transaction wrote after the apply read the table: give each declared row a value of its own, " +
						"change rows that swap or pass on their values in two applies, the first of which gives them values that no row holds, " +
						"create the key again as DEFERRABLE, which PostgreSQL then checks at the end of the statement, " +
						"change or delete that row first (declare its new value in an earlier apply, or delete it with a statement of your own), " +
						"or run the apply again, if another transaction wrote it",
				},
				{
					name: "the action of a foreign key that refused a deletion",
					files: map[string]string{
						"m/city.csv":   "id,country,name\n1,JP,Tokyo\n",
						"kortopi.toml": "[tables.\"m.city\"]\nmode = \"sync\"\n",
					},
					args: []string{"--allow-delete"},
					want: `kortopi: delete from table m.city: update or delete on table "city" violates foreign key constraint "shop_city_fkey" on table "shop" ` +
						`(detail: Key (id)=(2) is still referenced from table "shop".) (constraint: shop_city_fkey): ` +
						"the row is still referenced by other rows: it is id=2, the row to delete of table m.city, " +
						"or a row that the deletion deletes with it, through ON DELETE CASCADE or a trigger: " +
						"change or remove the rows that reference it first, or keep id=2 in the declaration",
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					db := srv.Database(t)
					db.Exec(t, schema)
					dir := writeFiles(t, tt.files)
					args := append([]string{"apply", "--dir", dir}, tt.args...)
					want := tt.want + "\nkortopi: nothing was changed\n"
					e := connect(t, db)
					for _, through := range []struct {
						name string
						e    *e2e
					}{{"without the stand-in", e}, {"through the stand-in", e.through(startPool(t, db, 2))}} {
						code, _, stderr := through.e.command(t, args...)
						if code != exitError || stderr != want {
							t.Errorf("kortopi apply %s = %d, stderr\n%s\nwant %d, stderr\n%s", through.name, code, stderr, exitError, want)
						}
					}
				})
			}
		})
	}
}
