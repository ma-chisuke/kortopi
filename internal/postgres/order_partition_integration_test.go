//go:build integration

package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/apply"
	"github.com/ma-chisuke/kortopi/internal/config"
	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/plan"
	"github.com/ma-chisuke/kortopi/internal/script"
)

// partitionKeysSchema holds foreign keys through trees of partitions:
//
//   - app.rates, partitioned at two depths, with a partition in another
//     schema and a partition that had a key of its own before it was
//     attached, which PostgreSQL then made a copy of the key of the
//     partitioned table, references app.regions;
//   - app.sites references the partitioned table app.zones, which has a
//     partition in another schema, and the partitions of app.visits
//     reference it too;
//   - a partition of app.logs defines a key of its own;
//   - the partitioned table app.nodes references itself.
const partitionKeysSchema = `
CREATE SCHEMA app; CREATE SCHEMA other;
CREATE TABLE app.regions (id integer PRIMARY KEY);
CREATE TABLE app.rates (id integer PRIMARY KEY, region_id integer) PARTITION BY RANGE (id);
CREATE TABLE app.rates_low PARTITION OF app.rates FOR VALUES FROM (0) TO (50) PARTITION BY RANGE (id);
CREATE TABLE app.rates_low_a PARTITION OF app.rates_low FOR VALUES FROM (0) TO (25);
CREATE TABLE other.rates_high PARTITION OF app.rates FOR VALUES FROM (100) TO (200);
CREATE TABLE app.rates_mid (id integer PRIMARY KEY, region_id integer, CONSTRAINT mid_own_fk FOREIGN KEY (region_id) REFERENCES app.regions);
ALTER TABLE app.rates ADD CONSTRAINT rates_region_id_fkey FOREIGN KEY (region_id) REFERENCES app.regions;
ALTER TABLE app.rates ATTACH PARTITION app.rates_mid FOR VALUES FROM (50) TO (100);
CREATE TABLE app.zones (id integer PRIMARY KEY) PARTITION BY RANGE (id);
CREATE TABLE app.zones_a PARTITION OF app.zones FOR VALUES FROM (0) TO (10);
CREATE TABLE other.zones_b PARTITION OF app.zones FOR VALUES FROM (10) TO (20);
CREATE TABLE app.sites (id integer PRIMARY KEY, zone_id integer REFERENCES app.zones);
CREATE TABLE app.visits (id integer PRIMARY KEY, zone_id integer REFERENCES app.zones) PARTITION BY RANGE (id);
CREATE TABLE app.visits_1 PARTITION OF app.visits FOR VALUES FROM (0) TO (100);
CREATE TABLE app.logs (id integer, region_id integer) PARTITION BY RANGE (id);
CREATE TABLE app.logs_1 PARTITION OF app.logs FOR VALUES FROM (0) TO (100);
ALTER TABLE app.logs_1 ADD CONSTRAINT logs_1_region_id_fkey FOREIGN KEY (region_id) REFERENCES app.regions;
CREATE TABLE app.nodes (id integer PRIMARY KEY, parent_id integer REFERENCES app.nodes) PARTITION BY RANGE (id);
CREATE TABLE app.nodes_1 PARTITION OF app.nodes FOR VALUES FROM (0) TO (100);
CREATE TABLE app.nodes_2 PARTITION OF app.nodes FOR VALUES FROM (100) TO (200);
`

// ForeignKeys links two named tables through a constraint whose tables, the
// one that defines it and the one that it references, are the named tables,
// a partitioned table above them, or a partition below them, each
// constraint once, by the name and the table that define it (ADR-0054): a
// declared partition at any depth, in another schema, or with a key that it
// had before it was attached, holds the key of its partitioned table; a key
// to a partitioned table links each of its declared partitions; a key that a
// partition defines links its declared partitioned table; and a key of a
// partitioned table to itself links each pair of its declared partitions,
// both ways, but those that it keeps apart (TestForeignKeysOfATreeToItself).
// Without partitions, the keys are as before, and a table that inherits from
// another, without being a partition, links only itself. A key NOT ENFORCED
// is marked so through its partitions, and a key NOT VALID is like any key.
func TestForeignKeysThroughPartitions(t *testing.T) {
	tn := func(schema, name string) declaration.TableName {
		return declaration.TableName{Schema: schema, Name: name}
	}
	regions, rates, logs1, nodes := tn("app", "regions"), tn("app", "rates"), tn("app", "logs_1"), tn("app", "nodes")
	nodes1, nodes2 := tn("app", "nodes_1"), tn("app", "nodes_2")
	zonesA, zonesB, visits := tn("app", "zones_a"), tn("other", "zones_b"), tn("app", "visits")
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			tests := []struct {
				name   string
				extra  string
				tables []declaration.TableName
				want   []apply.ForeignKey
			}{
				{
					name: "partitions on either side",
					tables: []declaration.TableName{
						tn("app", "rates_low_a"), tn("other", "rates_high"), tn("app", "rates_mid"), regions, tn("app", "sites"), zonesA, zonesB,
						tn("app", "visits_1"), tn("app", "logs"), nodes1, nodes2,
					},
					want: []apply.ForeignKey{
						{Name: "logs_1_region_id_fkey", Table: tn("app", "logs"), References: regions, On: logs1},
						{Name: "nodes_parent_id_fkey", Table: nodes1, References: nodes1, On: nodes},
						{Name: "nodes_parent_id_fkey", Table: nodes1, References: nodes2, On: nodes},
						{Name: "nodes_parent_id_fkey", Table: nodes2, References: nodes1, On: nodes},
						{Name: "nodes_parent_id_fkey", Table: nodes2, References: nodes2, On: nodes},
						{Name: "rates_region_id_fkey", Table: tn("app", "rates_low_a"), References: regions, On: rates},
						{Name: "rates_region_id_fkey", Table: tn("app", "rates_mid"), References: regions, On: rates},
						{Name: "sites_zone_id_fkey", Table: tn("app", "sites"), References: zonesA},
						{Name: "sites_zone_id_fkey", Table: tn("app", "sites"), References: zonesB},
						{Name: "visits_zone_id_fkey", Table: tn("app", "visits_1"), References: zonesA, On: visits},
						{Name: "visits_zone_id_fkey", Table: tn("app", "visits_1"), References: zonesB, On: visits},
						{Name: "rates_region_id_fkey", Table: tn("other", "rates_high"), References: regions, On: rates},
					},
				},
				{
					name:   "the partitioned tables",
					tables: []declaration.TableName{rates, regions, tn("app", "sites"), tn("app", "zones"), tn("app", "logs_1"), nodes},
					want: []apply.ForeignKey{
						{Name: "logs_1_region_id_fkey", Table: logs1, References: regions},
						{Name: "nodes_parent_id_fkey", Table: nodes, References: nodes},
						{Name: "rates_region_id_fkey", Table: rates, References: regions},
						{Name: "sites_zone_id_fkey", Table: tn("app", "sites"), References: tn("app", "zones")},
					},
				},
				{
					// A table that inherits from another holds no key of it, nor
					// does the other hold one of the table, and a key to either
					// references the rows of that table alone.
					name: "tables that inherit",
					extra: `CREATE TABLE app.base (id integer PRIMARY KEY, region_id integer REFERENCES app.regions);
						CREATE TABLE app.derived () INHERITS (app.base);
						CREATE TABLE app.kinds (id integer PRIMARY KEY);
						CREATE TABLE app.subkinds () INHERITS (app.kinds);
						CREATE TABLE app.things (id integer PRIMARY KEY, kind_id integer REFERENCES app.kinds);
						CREATE TABLE app.subthings () INHERITS (app.things);
						CREATE TABLE app.labels (id integer PRIMARY KEY);
						CREATE TABLE app.sublabels (region_id integer REFERENCES app.regions, PRIMARY KEY (id)) INHERITS (app.labels);
						CREATE TABLE app.notes (id integer PRIMARY KEY, label_id integer REFERENCES app.sublabels);`,
					tables: []declaration.TableName{
						tn("app", "derived"), regions, tn("app", "subkinds"), tn("app", "subthings"), tn("app", "labels"), tn("app", "notes"),
					},
				},
				{
					// A key NOT VALID on a partitioned table came in PostgreSQL
					// 18; a partition can have one in every version.
					name:   "a key NOT VALID of a partition",
					extra:  "ALTER TABLE app.logs_1 ADD CONSTRAINT logs_1_later_fkey FOREIGN KEY (region_id) REFERENCES app.regions NOT VALID;",
					tables: []declaration.TableName{tn("app", "logs"), regions},
					want: []apply.ForeignKey{
						{Name: "logs_1_later_fkey", Table: tn("app", "logs"), References: regions, On: logs1},
						{Name: "logs_1_region_id_fkey", Table: tn("app", "logs"), References: regions, On: logs1},
					},
				},
			}
			if srv.Major >= enforcedSince {
				tests = append(tests, struct {
					name   string
					extra  string
					tables []declaration.TableName
					want   []apply.ForeignKey
				}{
					name: "keys NOT ENFORCED and NOT VALID of a partitioned table",
					// On other columns: PostgreSQL 18 would make a partition use its
					// copy of rates_region_id_fkey for a key of the same columns.
					extra: `ALTER TABLE app.rates ADD COLUMN ignored_id integer, ADD COLUMN later_id integer;
						ALTER TABLE app.rates ADD CONSTRAINT rates_ignored_fkey FOREIGN KEY (ignored_id) REFERENCES app.regions NOT ENFORCED;
						ALTER TABLE app.rates ADD CONSTRAINT rates_later_fkey FOREIGN KEY (later_id) REFERENCES app.regions NOT VALID;`,
					tables: []declaration.TableName{tn("app", "rates_low_a"), regions},
					want: []apply.ForeignKey{
						{Name: "rates_ignored_fkey", Table: tn("app", "rates_low_a"), References: regions, On: rates, NotEnforced: true},
						{Name: "rates_later_fkey", Table: tn("app", "rates_low_a"), References: regions, On: rates},
						{Name: "rates_region_id_fkey", Table: tn("app", "rates_low_a"), References: regions, On: rates},
					},
				})
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, partitionKeysSchema+tt.extra)
					s := db.session(t, t.TempDir())
					keys, err := s.ForeignKeys(t.Context(), tt.tables)
					if err != nil {
						t.Fatal(err)
					}
					if !slices.Equal(keys, tt.want) {
						t.Errorf("ForeignKeys =\n%+v\nwant\n%+v", keys, tt.want)
					}
					// ForeignKeys reads a key where it is defined, and the copies
					// of a key NOT ENFORCED are NOT ENFORCED too.
					if strings.Contains(tt.extra, "rates_ignored_fkey") {
						got := db.Query(t, "SELECT pg_catalog.count(*) FILTER (WHERE conenforced) FROM pg_catalog.pg_constraint WHERE conname = 'rates_ignored_fkey'")
						if got[0][0] != "0" {
							t.Errorf("copies of rates_ignored_fkey that PostgreSQL enforces: %s, want 0", got[0][0])
						}
					}
				})
			}
		})
	}
}

// crossSchema is a tree whose partitions, by a column of a collation that
// holds 'A' and 'a' equal, take 'A' and 'a' apart by text_pattern_ops, which
// compares bytes: a row of p_a_upper references a row of p_b_lower through
// up_to_low, with the equality of the collation. The order must write
// p_b_lower first.
const crossSchema = `
CREATE SCHEMA app;
CREATE COLLATION app.ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false);
CREATE TABLE app.p (tenant text COLLATE app.ci, id integer, parent_id integer) PARTITION BY LIST (tenant text_pattern_ops);
CREATE TABLE app.p_a_upper PARTITION OF app.p FOR VALUES IN ('A');
CREATE TABLE app.p_b_lower PARTITION OF app.p FOR VALUES IN ('a');
ALTER TABLE app.p_b_lower ADD PRIMARY KEY (tenant, id);
ALTER TABLE app.p_a_upper ADD PRIMARY KEY (tenant, id);
ALTER TABLE app.p_a_upper ADD CONSTRAINT up_to_low FOREIGN KEY (tenant, parent_id) REFERENCES app.p_b_lower (tenant, id);
`

// A key of a tree of partitions to itself leaves out the pairs of declared
// partitions that it keeps apart, where the trees of the two partitions part
// at a partitioned table whose partition key the key maps to itself, with
// the collation and the equality of the partition key, by the default
// operator class and a deterministic collation: a list, a hash, and a default
// partition, and a level below them by other columns. It keeps the pair, on
// either side, for a key that maps another column to a column of the
// partition key or that column to another, also below the partitioned table
// where the two part, which the lowest such table decides; a partition key
// that is an expression; a collation of the partition key that differs from
// that of the column, or that is not deterministic; an operator class that is
// not the default one, text_pattern_ops and bpchar_pattern_ops, whose
// comparison of bytes takes apart values that the equality of a collation
// holds equal; and an equality of the key that its operator family lacks
// (ADR-0054). The expression, the other collation, and the equality that the
// family lacks need a key between partitions that have unique keys of their
// own: PostgreSQL refuses a unique key on a partitioned table with any of
// them.
func TestForeignKeysOfATreeToItself(t *testing.T) {
	tn := func(s string) declaration.TableName {
		schema, name, _ := strings.Cut(s, ".")
		return declaration.TableName{Schema: schema, Name: name}
	}
	// between is a key of a partition b of a tree to a partition a, each with
	// a unique key of its own, under a partitioned table app.p by key, with a
	// collation app.ci that holds 'a' and 'A' equal.
	between := func(column, key string) string {
		return `CREATE SCHEMA app;
			CREATE COLLATION app.ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false);
			CREATE TABLE app.p (tenant ` + column + `, id integer, parent_id integer) PARTITION BY LIST (` + key + `);
			CREATE TABLE app.p_a PARTITION OF app.p FOR VALUES IN (` + "'a'" + `);
			CREATE TABLE app.p_b PARTITION OF app.p FOR VALUES IN (` + "'b'" + `);
			ALTER TABLE app.p_a ADD UNIQUE (tenant, id);
			ALTER TABLE app.p_b ADD CONSTRAINT b_to_a FOREIGN KEY (tenant, parent_id) REFERENCES app.p_a (tenant, id);`
	}
	toA := []apply.ForeignKey{{Name: "b_to_a", Table: tn("app.p_b"), References: tn("app.p_a")}}
	self := func(tables ...string) []apply.ForeignKey {
		var keys []apply.ForeignKey
		for _, t := range tables {
			keys = append(keys, apply.ForeignKey{Name: "n_parent_fkey", Table: tn(t), References: tn(t), On: tn("app.n")})
		}
		return keys
	}
	// pairs links two partitions of app.n, sorted, both ways, and each to
	// itself.
	pairs := func(a, b string) []apply.ForeignKey {
		return []apply.ForeignKey{
			{Name: "n_parent_fkey", Table: tn(a), References: tn(a), On: tn("app.n")},
			{Name: "n_parent_fkey", Table: tn(a), References: tn(b), On: tn("app.n")},
			{Name: "n_parent_fkey", Table: tn(b), References: tn(a), On: tn("app.n")},
			{Name: "n_parent_fkey", Table: tn(b), References: tn(b), On: tn("app.n")},
		}
	}
	eachPair := pairs("app.n_1", "app.n_2")
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			for _, tt := range []struct {
				name, schema string
				tables       []string
				want         []apply.ForeignKey
			}{
				{
					name: "a list with a default partition, and a level below by another column",
					schema: `CREATE SCHEMA app;
						CREATE TABLE app.n (tenant text, region integer, id integer, parent_id integer, PRIMARY KEY (tenant, region, id)) PARTITION BY LIST (tenant);
						CREATE TABLE app.n_1 PARTITION OF app.n FOR VALUES IN ('one') PARTITION BY RANGE (region);
						CREATE TABLE app.n_1_low PARTITION OF app.n_1 FOR VALUES FROM (0) TO (10);
						CREATE TABLE app.n_2 PARTITION OF app.n FOR VALUES IN ('two');
						CREATE TABLE app.n_3 PARTITION OF app.n DEFAULT;
						ALTER TABLE app.n ADD CONSTRAINT n_parent_fkey FOREIGN KEY (tenant, region, parent_id) REFERENCES app.n (tenant, region, id);`,
					tables: []string{"app.n_1_low", "app.n_2", "app.n_3"},
					want:   self("app.n_1_low", "app.n_2", "app.n_3"),
				},
				{
					name: "a hash",
					schema: `CREATE SCHEMA app;
						CREATE TABLE app.n (tenant integer, id integer, parent_id integer, PRIMARY KEY (tenant, id)) PARTITION BY HASH (tenant);
						CREATE TABLE app.n_0 PARTITION OF app.n FOR VALUES WITH (MODULUS 2, REMAINDER 0);
						CREATE TABLE app.n_1 PARTITION OF app.n FOR VALUES WITH (MODULUS 2, REMAINDER 1);
						ALTER TABLE app.n ADD CONSTRAINT n_parent_fkey FOREIGN KEY (tenant, parent_id) REFERENCES app.n (tenant, id);`,
					tables: []string{"app.n_0", "app.n_1"},
					want:   self("app.n_0", "app.n_1"),
				},
				{
					// The two part at app.n_1, by the region, which the key maps
					// from parent_region; the tenant above, which it maps to
					// itself, does not decide.
					name: "two partitions below a partitioned table whose partition key the key does not map to itself",
					schema: `CREATE SCHEMA app;
						CREATE TABLE app.n (tenant text, region integer, id integer, parent_id integer, parent_region integer,
							PRIMARY KEY (tenant, id, region)) PARTITION BY LIST (tenant);
						CREATE TABLE app.n_1 PARTITION OF app.n FOR VALUES IN ('one') PARTITION BY RANGE (region);
						CREATE TABLE app.n_1_low PARTITION OF app.n_1 FOR VALUES FROM (0) TO (10);
						CREATE TABLE app.n_1_high PARTITION OF app.n_1 FOR VALUES FROM (10) TO (20);
						ALTER TABLE app.n ADD CONSTRAINT n_parent_fkey FOREIGN KEY (tenant, parent_id, parent_region) REFERENCES app.n (tenant, id, region);`,
					tables: []string{"app.n_1_low", "app.n_1_high"},
					want:   pairs("app.n_1_high", "app.n_1_low"),
				},
				{
					name: "a key that maps another column to the partition key",
					schema: `CREATE SCHEMA app;
						CREATE TABLE app.n (tenant text, home text, id integer, parent_id integer, PRIMARY KEY (tenant, id)) PARTITION BY LIST (tenant);
						CREATE TABLE app.n_1 PARTITION OF app.n FOR VALUES IN ('one');
						CREATE TABLE app.n_2 PARTITION OF app.n FOR VALUES IN ('two');
						ALTER TABLE app.n ADD CONSTRAINT n_parent_fkey FOREIGN KEY (home, parent_id) REFERENCES app.n (tenant, id);`,
					tables: []string{"app.n_1", "app.n_2"},
					want:   eachPair,
				},
				{
					// Each side has the column of the partition key, but the key
					// maps it to the other column.
					name: "a key that swaps the partition key with another column",
					schema: `CREATE SCHEMA app;
						CREATE TABLE app.n (tenant text, home text, id integer, parent_id integer, PRIMARY KEY (tenant, id), UNIQUE (home, tenant, id)) PARTITION BY LIST (tenant);
						CREATE TABLE app.n_1 PARTITION OF app.n FOR VALUES IN ('one');
						CREATE TABLE app.n_2 PARTITION OF app.n FOR VALUES IN ('two');
						ALTER TABLE app.n ADD CONSTRAINT n_parent_fkey FOREIGN KEY (tenant, home, parent_id) REFERENCES app.n (home, tenant, id);`,
					tables: []string{"app.n_1", "app.n_2"},
					want:   eachPair,
				},
				{
					name:   "a partition key that the key maps to itself",
					schema: between("text", "tenant"),
					tables: []string{"app.p_a", "app.p_b"},
				},
				{
					name:   "a partition key that is an expression",
					schema: between("text", "lower(tenant)"),
					tables: []string{"app.p_a", "app.p_b"},
					want:   toA,
				},
				{
					name:   "a partition key of another collation than the column",
					schema: between("text", `tenant COLLATE "C"`),
					tables: []string{"app.p_a", "app.p_b"},
					want:   toA,
				},
				{
					// The equality of the key is the *= of the unique index of
					// record_image_ops, which the family of the default class of
					// the records lacks: it compares by =.
					name: "a partition key whose operator family lacks the equality of the key",
					schema: `CREATE SCHEMA app; CREATE TYPE app.pair AS (a integer, b integer);
						CREATE TABLE app.p (tenant app.pair, id integer, parent_id integer) PARTITION BY LIST (tenant);
						CREATE TABLE app.p_a PARTITION OF app.p FOR VALUES IN ('(1,1)');
						CREATE TABLE app.p_b PARTITION OF app.p FOR VALUES IN ('(1,2)');
						CREATE UNIQUE INDEX ON app.p_a (tenant record_image_ops, id);
						ALTER TABLE app.p_b ADD CONSTRAINT b_to_a FOREIGN KEY (tenant, parent_id) REFERENCES app.p_a (tenant, id);`,
					tables: []string{"app.p_a", "app.p_b"},
					want:   toA,
				},
				{
					// The class is safe here, but not the default one, which alone
					// the rule trusts.
					name:   "a partition key of an operator class that is not the default one",
					schema: between("text", "tenant text_pattern_ops"),
					tables: []string{"app.p_a", "app.p_b"},
					want:   toA,
				},
				{
					name:   "a partition key of the default operator class under a collation that is not deterministic",
					schema: between("text COLLATE app.ci", "tenant"),
					tables: []string{"app.p_a", "app.p_b"},
					want:   toA,
				},
				{
					// The rows of the two partitions do reference each other.
					name:   "a partition key of text_pattern_ops under a collation that is not deterministic",
					schema: crossSchema,
					tables: []string{"app.p_a_upper", "app.p_b_lower"},
					want:   []apply.ForeignKey{{Name: "up_to_low", Table: tn("app.p_a_upper"), References: tn("app.p_b_lower")}},
				},
				{
					name:   "a partition key of bpchar_pattern_ops under a collation that is not deterministic",
					schema: between("character(1) COLLATE app.ci", "tenant bpchar_pattern_ops"),
					tables: []string{"app.p_a", "app.p_b"},
					want:   toA,
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, tt.schema)
					names := make([]declaration.TableName, len(tt.tables))
					for i, n := range tt.tables {
						names[i] = tn(n)
					}
					s := db.session(t, t.TempDir())
					keys, err := s.ForeignKeys(t.Context(), names)
					if err != nil {
						t.Fatal(err)
					}
					if !slices.Equal(keys, tt.want) {
						t.Errorf("ForeignKeys =\n%+v\nwant\n%+v", keys, tt.want)
					}
				})
			}
		})
	}
}

// ratesSchema is a partitioned table of rates, with a partition in the
// schema of the table and one in another schema, and a table of regions,
// which the rates reference through rates_region_id_fkey, whose clauses
// replace %s.
const ratesSchema = `
CREATE SCHEMA app; CREATE SCHEMA other;
CREATE TABLE app.regions (id integer PRIMARY KEY, rate_id integer);
CREATE TABLE app.rates (id integer PRIMARY KEY, region_id integer) PARTITION BY RANGE (id);
CREATE TABLE app.rates_low PARTITION OF app.rates FOR VALUES FROM (0) TO (100);
CREATE TABLE other.rates_high PARTITION OF app.rates FOR VALUES FROM (100) TO (200);
ALTER TABLE app.rates ADD CONSTRAINT rates_region_id_fkey FOREIGN KEY (region_id) REFERENCES app.regions %s;
`

// ratesAndRegions is ratesSchema, whose regions reference the rates too,
// through regions_rate_id_fkey, whose clauses replace the second %s.
const ratesAndRegions = ratesSchema + `ALTER TABLE app.regions ADD CONSTRAINT regions_rate_id_fkey FOREIGN KEY (rate_id) REFERENCES app.rates %s;
`

// An apply orders a declared partition by the keys that it holds through its
// partitioned table, and a table that references a partitioned table by the
// declared partitions of that table (ADR-0054):
//
//   - it inserts the referenced rows first, and deletes the referencing rows
//     first, so that issue 71 commits, and so does a key to a partition;
//   - a cycle through such a key is deferred, by the name of the constraint
//     in the schema of the table that defines it, which defers its copies on
//     the partitions too, also on a partition in another schema;
//   - a cycle that is not deferrable is refused, with the key named by the
//     table that defines it, for the rows of the partition;
//   - the check of the names before SET CONSTRAINTS looks in the schema of
//     the table that defines the key, and not in that of the partition;
//   - a partitioned table that references itself links its declared
//     partitions both ways: rows that reference each other across them
//     commit with a deferrable key, two partitions with rows to write are
//     refused without one, and one partition with rows to write commits;
//   - a key NOT ENFORCED, on PostgreSQL 18, closes no cycle.
//
// The plan as SQL writes the same order and the same SET CONSTRAINTS.
func TestApplyOrderOfDeclaredPartitions(t *testing.T) {
	cycle := func(keys, writing string) string {
		return "tables app.rates_low and app.regions reference each other through foreign keys that are not deferrable, " + keys +
			", and tables " + writing + " have rows to write, so their rows can need each other in turn, which no order of these tables can serve: declare one of these foreign keys DEFERRABLE"
	}
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			type applyCase struct {
				name   string
				schema string
				files  map[string]string
				// sync names the tables of mode sync.
				sync []string
				// rows reads the tables, and wantRows are the rows after an
				// apply that commits.
				rows     string
				wantRows []string
				// first and then are two tables whose inserts the plan as SQL
				// writes in this order, and deferred its SET CONSTRAINTS.
				first, then, deferred string
				wantErr               string
				// scriptErr is true when the plan as SQL fails with wantErr
				// too.
				scriptErr bool
			}
			rows := `SELECT 'regions ' || coalesce(string_agg(id || '/' || coalesce(rate_id::text, '-'), ' ' ORDER BY id), '') FROM app.regions
				UNION ALL SELECT 'rates ' || coalesce(string_agg(tableoid::regclass || ':' || id || '/' || coalesce(region_id::text, '-'), ' ' ORDER BY id), '') FROM app.rates`
			tests := []applyCase{
				{
					// The key of the partitioned table alone, with a partition in
					// its schema and one in another.
					name: "issue 71", schema: strings.Replace(ratesSchema, "%s", "", 1),
					files: map[string]string{"app/rates_low.csv": "id,region_id\n1,7\n", "app/regions.csv": "id\n7\n", "other/rates_high.csv": "id,region_id\n101,7\n"},
					rows:  rows, wantRows: []string{"regions 7/-", "rates app.rates_low:1/7 other.rates_high:101/7"},
					first: `INSERT INTO "app"."regions"`, then: `INSERT INTO "app"."rates_low"`,
				},
				{
					name:   "a cycle through the key of the partitioned table, deferred",
					schema: strings.ReplaceAll(ratesAndRegions, "%s", "DEFERRABLE"),
					files: map[string]string{
						"app/rates_low.csv": "id,region_id\n1,7\n", "other/rates_high.csv": "id,region_id\n101,8\n", "app/regions.csv": "id,rate_id\n7,101\n8,1\n",
					},
					rows: rows, wantRows: []string{"regions 7/101 8/1", "rates app.rates_low:1/7 other.rates_high:101/8"},
					deferred: `SET CONSTRAINTS "app"."rates_region_id_fkey", "app"."regions_rate_id_fkey" DEFERRED;`,
				},
				{
					name:    "a cycle through the key of the partitioned table, not deferrable",
					schema:  strings.ReplaceAll(ratesAndRegions, "%s", ""),
					files:   map[string]string{"app/rates_low.csv": "id,region_id\n1,7\n", "app/regions.csv": "id,rate_id\n7,1\n"},
					rows:    rows,
					wantErr: cycle(`"rates_region_id_fkey" of app.rates (for the rows of app.rates_low) and "regions_rate_id_fkey" of app.regions`, "app.rates_low and app.regions"),
				},
				{
					// SET CONSTRAINTS app.rates_region_id_fkey would fail on
					// app.blocker, and other.blocker is in another schema.
					name: "a constraint of the same name in the schema of the partitioned table",
					schema: strings.ReplaceAll(ratesAndRegions, "%s", "DEFERRABLE") +
						"CREATE TABLE app.blocker (id integer CONSTRAINT rates_region_id_fkey CHECK (id > 0));",
					files:     map[string]string{"app/rates_low.csv": "id,region_id\n1,7\n", "app/regions.csv": "id,rate_id\n7,1\n"},
					rows:      rows,
					scriptErr: true,
					wantErr: `foreign key "rates_region_id_fkey" of table app.rates (for the rows of app.rates_low) cannot be deferred: ` +
						`table app.blocker has a constraint of the same name in schema "app" that is not DEFERRABLE, ` +
						`and SET CONSTRAINTS names a constraint by its schema and name only: rename one of the two constraints`,
				},
				{
					name: "a constraint of the same name in the schema of the partition",
					schema: strings.ReplaceAll(ratesAndRegions, "%s", "DEFERRABLE") +
						"CREATE TABLE other.blocker (id integer CONSTRAINT rates_region_id_fkey CHECK (id > 0));",
					files:    map[string]string{"other/rates_high.csv": "id,region_id\n101,7\n", "app/regions.csv": "id,rate_id\n7,101\n"},
					rows:     rows,
					wantRows: []string{"regions 7/101", "rates other.rates_high:101/7"},
					deferred: `SET CONSTRAINTS "app"."regions_rate_id_fkey", "app"."rates_region_id_fkey" DEFERRED;`,
				},
				{
					// The stored site 2 references zone 6, which goes, and the
					// new site 3 a new zone.
					name: "a key to a partitioned table whose partition is declared",
					schema: `CREATE SCHEMA app;
						CREATE TABLE app.zones (id integer PRIMARY KEY) PARTITION BY RANGE (id);
						CREATE TABLE app.zones_a PARTITION OF app.zones FOR VALUES FROM (0) TO (10);
						CREATE TABLE app.sites (id integer PRIMARY KEY, zone_id integer REFERENCES app.zones);
						INSERT INTO app.zones VALUES (6); INSERT INTO app.sites VALUES (2, 6);`,
					files: map[string]string{"app/sites.csv": "id,zone_id\n3,7\n", "app/zones_a.csv": "id\n7\n"},
					sync:  []string{"app.sites", "app.zones_a"},
					rows: `SELECT 'zones ' || string_agg(id::text, ' ' ORDER BY id) FROM app.zones
						UNION ALL SELECT 'sites ' || string_agg(id || '/' || zone_id, ' ' ORDER BY id) FROM app.sites`,
					wantRows: []string{"zones 7", "sites 3/7"},
					first:    `INSERT INTO "app"."zones_a"`, then: `INSERT INTO "app"."sites"`,
				},
			}
			nodes := `CREATE SCHEMA app;
				CREATE TABLE app.nodes (id integer PRIMARY KEY, parent_id integer) PARTITION BY RANGE (id);
				CREATE TABLE app.nodes_1 PARTITION OF app.nodes FOR VALUES FROM (0) TO (100);
				CREATE TABLE app.nodes_2 PARTITION OF app.nodes FOR VALUES FROM (100) TO (200);
				ALTER TABLE app.nodes ADD CONSTRAINT nodes_parent_id_fkey FOREIGN KEY (parent_id) REFERENCES app.nodes `
			nodeRows := `SELECT 'nodes ' || coalesce(string_agg(tableoid::regclass || ':' || id || '/' || coalesce(parent_id::text, '-'), ' ' ORDER BY id), '') FROM app.nodes`
			tests = append(tests,
				applyCase{
					name: "a partitioned table that references itself, deferred", schema: nodes + "DEFERRABLE;",
					files: map[string]string{"app/nodes_1.csv": "id,parent_id\n1,101\n", "app/nodes_2.csv": "id,parent_id\n101,\n102,1\n"},
					rows:  nodeRows, wantRows: []string{"nodes app.nodes_1:1/101 app.nodes_2:101/- app.nodes_2:102/1"},
					deferred: `SET CONSTRAINTS "app"."nodes_parent_id_fkey" DEFERRED;`,
				},
				applyCase{
					name: "a partitioned table that references itself, not deferrable", schema: nodes + ";",
					files: map[string]string{"app/nodes_1.csv": "id,parent_id\n1,101\n", "app/nodes_2.csv": "id,parent_id\n101,\n"},
					rows:  nodeRows,
					wantErr: "tables app.nodes_1 and app.nodes_2 reference each other through a foreign key that is not deferrable, " +
						`"nodes_parent_id_fkey" of app.nodes (for the rows of app.nodes_1 and app.nodes_2), ` +
						"and tables app.nodes_1 and app.nodes_2 have rows to write, so their rows can need each other in turn, which no order of these tables can serve: declare this foreign key DEFERRABLE",
				},
				applyCase{
					name: "a partitioned table that references itself, with one partition to write", schema: nodes + "; INSERT INTO app.nodes VALUES (101, NULL);",
					files: map[string]string{"app/nodes_1.csv": "id,parent_id\n1,101\n", "app/nodes_2.csv": "id,parent_id\n101,\n"},
					rows:  nodeRows, wantRows: []string{"nodes app.nodes_1:1/101 app.nodes_2:101/-"},
				},
			)
			// The key holds the tenant, the partition key, so a row references
			// rows of its own partition alone: any order writes the rows.
			tenants := `CREATE SCHEMA app;
				CREATE TABLE app.nodes (tenant text, id integer, parent_id integer, PRIMARY KEY (tenant, id)) PARTITION BY LIST (tenant);
				CREATE TABLE app.nodes_1 PARTITION OF app.nodes FOR VALUES IN ('one');
				CREATE TABLE app.nodes_2 PARTITION OF app.nodes FOR VALUES IN ('two');
				CREATE TABLE app.nodes_3 PARTITION OF app.nodes DEFAULT;
				ALTER TABLE app.nodes ADD CONSTRAINT nodes_parent_fkey FOREIGN KEY (tenant, parent_id) REFERENCES app.nodes (tenant, id) `
			tenantFiles := map[string]string{
				"app/nodes_1.csv": "tenant,id,parent_id\none,2,1\none,1,\n",
				"app/nodes_2.csv": "tenant,id,parent_id\ntwo,1,\ntwo,2,1\n",
				"app/nodes_3.csv": "tenant,id,parent_id\nthree,1,\nthree,2,1\n",
			}
			tenantRows := `SELECT 'nodes ' || coalesce(string_agg(tableoid::regclass || ':' || tenant || '/' || id || '/' || coalesce(parent_id::text, '-'), ' ' ORDER BY tenant, id), '') FROM app.nodes`
			tenantWant := []string{"nodes app.nodes_1:one/1/- app.nodes_1:one/2/1 app.nodes_3:three/1/- app.nodes_3:three/2/1 app.nodes_2:two/1/- app.nodes_2:two/2/1"}
			for _, clauses := range []string{"", "DEFERRABLE"} {
				tests = append(tests, applyCase{
					name:   strings.TrimSpace("a partitioned table of tenants whose key holds the tenant " + clauses),
					schema: tenants + clauses + ";",
					files:  tenantFiles, rows: tenantRows, wantRows: tenantWant,
					first: `INSERT INTO "app"."nodes_2"`, then: `INSERT INTO "app"."nodes_3"`,
				})
			}
			// The key does not keep the partitions apart, so its row of 'a'
			// goes first, against the order of the names.
			tests = append(tests, applyCase{
				name:   "partitions that a key of text_pattern_ops under a collation that is not deterministic does not keep apart",
				schema: crossSchema,
				files: map[string]string{
					"app/p_a_upper.csv": "tenant,id,parent_id\nA,2,1\n",
					"app/p_b_lower.csv": "tenant,id,parent_id\na,1,\n",
				},
				rows:     `SELECT 'p ' || string_agg(tableoid::regclass || ':' || tenant || '/' || id || '/' || coalesce(parent_id::text, '-'), ' ' ORDER BY id) FROM app.p`,
				wantRows: []string{"p app.p_b_lower:a/1/- app.p_a_upper:A/2/1"},
				first:    `INSERT INTO "app"."p_b_lower"`, then: `INSERT INTO "app"."p_a_upper"`,
			})
			if srv.Major >= enforcedSince {
				tests = append(tests, applyCase{
					name:   "a cycle through a key of the partitioned table NOT ENFORCED",
					schema: strings.Replace(strings.Replace(ratesAndRegions, "%s", "NOT ENFORCED", 1), "%s", "", 1),
					files:  map[string]string{"app/rates_low.csv": "id,region_id\n1,7\n", "app/regions.csv": "id,rate_id\n7,1\n"},
					rows:   rows, wantRows: []string{"regions 7/1", "rates app.rates_low:1/7"},
					first: `INSERT INTO "app"."rates_low"`, then: `INSERT INTO "app"."regions"`,
				})
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, tt.schema)
					dir := writeFiles(t, tt.files)
					decl, err := declaration.Load(dir, Parser{})
					if err != nil {
						t.Fatal(err)
					}
					modes := make(map[declaration.TableName]config.Table)
					for _, n := range tt.sync {
						schema, name, _ := strings.Cut(n, ".")
						modes[declaration.TableName{Schema: schema, Name: name}] = config.Table{Mode: config.ModeSync}
					}
					settings := config.New(modes)
					before := db.Query(t, tt.rows)

					sql, err := planSQL(t, db, decl, settings)
					switch {
					case tt.scriptErr:
						if err == nil || err.Error() != tt.wantErr {
							t.Errorf("plan as SQL: %v\nwant %s", err, tt.wantErr)
						}
					case err != nil:
						t.Fatal(err)
					}
					if tt.first != "" {
						if first, then := strings.Index(sql, tt.first), strings.Index(sql, tt.then); first < 0 || then < 0 || first > then {
							t.Errorf("the plan as SQL does not write %s before %s:\n%s", tt.first, tt.then, sql)
						}
					}
					if got := strings.Contains(sql, "SET CONSTRAINTS"); !tt.scriptErr && (got != (tt.deferred != "") || tt.deferred != "" && !strings.Contains(sql, tt.deferred)) {
						t.Errorf("the plan as SQL defers %t, want %q:\n%s", got, tt.deferred, sql)
					}

					r, err := runApply(t, db, decl, settings)
					got := db.Query(t, tt.rows)
					if tt.wantErr != "" {
						if err == nil || err.Error() != tt.wantErr {
							t.Errorf("apply: %v\nwant %s", err, tt.wantErr)
						}
						if !slices.EqualFunc(got, before, slices.Equal) {
							t.Errorf("rows after the refused apply = %v, want %v", got, before)
						}
						return
					}
					if err != nil {
						t.Fatalf("apply: %v", err)
					}
					if !r.Committed {
						t.Errorf("apply = %+v, want a commit", r)
					}
					var lines []string
					for _, row := range got {
						lines = append(lines, row[0])
					}
					if !slices.Equal(lines, tt.wantRows) {
						t.Errorf("rows after the apply = %v, want %v", lines, tt.wantRows)
					}
				})
			}
		})
	}
}

// A write that the key of a partitioned table refuses on a declared
// partition gets the error of PostgreSQL, which names the partition that
// holds the row and its copy of the key, with the advice to declare the
// referenced row, which the order of the apply makes true. When another
// session rewrote the referenced table after the snapshot of the apply, the
// error names the rewrite, as for a key that the table defines itself
// (ADR-0047): the apply reads every copy of a key that the partitions hold.
func TestWriteThatTheKeyOfAPartitionedTableRefuses(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			refused := `insert into table m.city_1: insert or update on table "city_1_a" violates foreign key constraint "city_country_fkey" ` +
				`(detail: Key (country)=(%s) is not present in table "country".) (constraint: city_country_fkey)`
			for _, tt := range []struct {
				name, cities, change, want string
			}{
				{
					name: "a reference to a row that the table lacks", cities: "id,country\n1,JP\n2,XX\n",
					want: strings.Replace(refused, "%s", "XX", 1) + ": a row refers to a row that does not exist: declare the referenced row too, or correct the reference",
				},
				{
					name: "a key whose referenced table another session rewrote", cities: "id,country\n1,JP\n2,FR\n",
					change: "ALTER TABLE m.country ALTER COLUMN name TYPE varchar(100)",
					want: "another session rewrote or truncated table m.country after the apply began, " +
						`and foreign key "city_country_fkey" of table m.city_1_a references table m.country, so the check of the key may not have seen its rows: ` +
						"run the apply again, and make schema changes before a run of kortopi, not during one: " + strings.Replace(refused, "%s", "FR", 1),
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, `CREATE SCHEMA m;
						CREATE TABLE m.country (code text PRIMARY KEY, name text);
						INSERT INTO m.country VALUES ('JP', 'Japan'), ('FR', 'France');
						CREATE TABLE m.city (id int PRIMARY KEY, country text NOT NULL CONSTRAINT city_country_fkey REFERENCES m.country) PARTITION BY RANGE (id);
						CREATE TABLE m.city_1 PARTITION OF m.city FOR VALUES FROM (0) TO (100) PARTITION BY RANGE (id);
						CREATE TABLE m.city_1_a PARTITION OF m.city_1 FOR VALUES FROM (0) TO (100);
						INSERT INTO m.city VALUES (1, 'JP');`)
					dir := writeFiles(t, map[string]string{"m/city_1.csv": tt.cities})
					decl, err := declaration.Load(dir, Parser{})
					if err != nil {
						t.Fatal(err)
					}
					s := db.applySession(t, db.Config, dir)
					if tt.change != "" {
						db.Exec(t, tt.change)
					}
					_, err = apply.Run(t.Context(), decl, config.New(nil), s, apply.Options{})
					if err == nil || err.Error() != tt.want {
						t.Errorf("apply = %v\nwant %s", err, tt.want)
					}
					var pgErr *pgconn.PgError
					if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
						t.Errorf("the error of PostgreSQL is lost: %v", err)
					}
				})
			}
		})
	}
}

// planSQL plans decl against db, and returns the plan as SQL, or the error
// of writing it.
func planSQL(t *testing.T, db testDB, decl *declaration.Declaration, settings *config.Settings) (string, error) {
	t.Helper()
	s := db.session(t, decl.Dir)
	p, err := plan.Build(t.Context(), decl, settings, s, plan.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	err = script.Write(t.Context(), &b, p, s, script.Header{Dir: decl.Dir})
	return b.String(), err
}

// deferSchema has deferrable keys of a partitioned table, with a partition
// two levels down, one in another schema, and one that held an equal key
// before it was attached, in the schema of the table and in another schema,
// and a deferrable key to a partitioned table with a partition in another
// schema, whose row a site references.
const deferSchema = `
CREATE SCHEMA app; CREATE SCHEMA other;
CREATE TABLE app.regions (id integer PRIMARY KEY);
CREATE TABLE app.rates (id integer PRIMARY KEY, region_id integer) PARTITION BY RANGE (id);
CREATE TABLE app.rates_low PARTITION OF app.rates FOR VALUES FROM (0) TO (50) PARTITION BY RANGE (id);
CREATE TABLE app.rates_low_a PARTITION OF app.rates_low FOR VALUES FROM (0) TO (50);
CREATE TABLE other.rates_high PARTITION OF app.rates FOR VALUES FROM (100) TO (200);
CREATE TABLE app.rates_mid (id integer PRIMARY KEY, region_id integer, CONSTRAINT mid_own_fk FOREIGN KEY (region_id) REFERENCES app.regions DEFERRABLE);
ALTER TABLE app.rates ADD CONSTRAINT rates_region_id_fkey FOREIGN KEY (region_id) REFERENCES app.regions DEFERRABLE;
ALTER TABLE app.rates ATTACH PARTITION app.rates_mid FOR VALUES FROM (50) TO (100);
CREATE TABLE app.zones (id integer PRIMARY KEY) PARTITION BY RANGE (id);
CREATE TABLE other.zones_b PARTITION OF app.zones FOR VALUES FROM (10) TO (20);
CREATE TABLE app.sites (id integer PRIMARY KEY, zone_id integer REFERENCES app.zones DEFERRABLE);
INSERT INTO app.zones VALUES (15); INSERT INTO app.sites VALUES (1, 15);
CREATE SCHEMA b;
CREATE TABLE b.rates_x (id integer PRIMARY KEY, region_id integer, CONSTRAINT x_own_fk FOREIGN KEY (region_id) REFERENCES app.regions DEFERRABLE);
ALTER TABLE app.rates ATTACH PARTITION b.rates_x FOR VALUES FROM (200) TO (300);
`

// Defer defers a key that a declared partition holds by the name of the key
// in the schema of the table that defines it, and PostgreSQL defers with it
// the copies of the key on the partitions on either side (ADR-0054): writes
// in the order that the key would refuse at the end of each statement pass
// until the constraints run at once. Without the deferral, the first write
// fails.
func TestDeferTheKeyOfAPartitionedTable(t *testing.T) {
	tn := func(s string) declaration.TableName {
		schema, name, _ := strings.Cut(s, ".")
		return declaration.TableName{Schema: schema, Name: name}
	}
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			for _, tt := range []struct {
				name   string
				tables []string
				writes []string
			}{
				{
					name: "a partition two levels down", tables: []string{"app.rates_low_a", "app.regions"},
					writes: []string{"INSERT INTO app.rates_low_a VALUES (1, 7)", "INSERT INTO app.regions VALUES (7)"},
				},
				{
					name: "a partition in another schema", tables: []string{"other.rates_high", "app.regions"},
					writes: []string{"INSERT INTO other.rates_high VALUES (101, 8)", "INSERT INTO app.regions VALUES (8)"},
				},
				{
					name: "a partition that held its key before it was attached", tables: []string{"app.rates_mid", "app.regions"},
					writes: []string{"INSERT INTO app.rates_mid VALUES (60, 9)", "INSERT INTO app.regions VALUES (9)"},
				},
				{
					// The copy of the key is x_own_fk, in schema b, so naming the
					// key in the schema of the partition finds no constraint.
					name: "a partition in another schema that held its key before it was attached", tables: []string{"b.rates_x", "app.regions"},
					writes: []string{"INSERT INTO b.rates_x VALUES (201, 10)", "INSERT INTO app.regions VALUES (10)"},
				},
				{
					name: "a partition of the referenced table in another schema", tables: []string{"app.sites", "other.zones_b"},
					writes: []string{"DELETE FROM other.zones_b WHERE id = 15", "DELETE FROM app.sites WHERE id = 1"},
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, deferSchema)
					names := make([]declaration.TableName, len(tt.tables))
					for i, n := range tt.tables {
						names[i] = tn(n)
					}
					for _, deferred := range []bool{false, true} {
						s := db.applySession(t, db.Config, t.TempDir())
						keys, err := s.ForeignKeys(t.Context(), names)
						if err != nil {
							t.Fatal(err)
						}
						if len(keys) != 1 || !keys[0].Deferrable {
							t.Fatalf("ForeignKeys = %+v, want one deferrable key", keys)
						}
						if deferred {
							if err := s.Defer(t.Context(), keys); err != nil {
								t.Fatal(err)
							}
						}
						_, err = s.tx.Exec(t.Context(), tt.writes[0])
						if err == nil {
							_, err = s.tx.Exec(t.Context(), tt.writes[1]+"; SET CONSTRAINTS ALL IMMEDIATE")
						}
						var pgErr *pgconn.PgError
						switch {
						case deferred && err != nil:
							t.Errorf("writes after Defer(%+v): %v", keys, err)
						case !deferred && (!errors.As(err, &pgErr) || pgErr.Code != foreignKeyViolation):
							t.Errorf("writes without a deferral: %v, want the error of the key", err)
						}
					}
				})
			}
		})
	}
}

// The error of a cycle names a key that a declared partition holds by the
// partitioned table that defines it (ADR-0054), because that is where the
// key can change: PostgreSQL refuses ALTER CONSTRAINT on the copy of the key
// on a partition, and on the partitioned table makes every copy DEFERRABLE.
func TestAlterTheKeyOfAPartitionedTable(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			db := database(t, srv)
			db.Exec(t, strings.Replace(strings.Replace(ratesAndRegions, "%s", "", 1), "%s", "", 1))
			conn, err := pgx.ConnectConfig(t.Context(), db.Config)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close(context.Background()) }()
			_, err = conn.Exec(t.Context(), "ALTER TABLE app.rates_low ALTER CONSTRAINT rates_region_id_fkey DEFERRABLE")
			if err == nil || !strings.Contains(err.Error(), `cannot alter constraint "rates_region_id_fkey" on relation "rates_low"`) {
				t.Errorf("ALTER CONSTRAINT on the partition: %v, want an error", err)
			}
			if _, err := conn.Exec(t.Context(), "ALTER TABLE app.rates ALTER CONSTRAINT rates_region_id_fkey DEFERRABLE"); err != nil {
				t.Fatal(err)
			}
			got := db.Query(t, `SELECT pg_catalog.count(*) FILTER (WHERE NOT condeferrable) || '/' || pg_catalog.count(*)
				FROM pg_catalog.pg_constraint WHERE conname = 'rates_region_id_fkey'`)
			if got[0][0] != "0/3" {
				t.Errorf("copies of the key that are not deferrable, of all: %s, want 0/3", got[0][0])
			}
		})
	}
}

// SET CONSTRAINTS names a key in the schema of the table that defines it,
// which needs USAGE on that schema: an apply that defers the key of a
// partitioned table in a schema that the role may not use stops before any
// write, with an error that names the schema and the key (ADR-0054). With
// USAGE, it commits.
func TestDeferNeedsUsageOnTheSchemaOfTheKey(t *testing.T) {
	for _, srv := range eachServer(t) {
		t.Run(srv.Name, func(t *testing.T) {
			for _, usage := range []bool{false, true} {
				t.Run(fmt.Sprintf("usage %v", usage), func(t *testing.T) {
					db := database(t, srv)
					db.Exec(t, `CREATE SCHEMA app; CREATE SCHEMA hidden;
						CREATE TABLE app.regions (id integer PRIMARY KEY, rate_id integer);
						CREATE TABLE hidden.rates (id integer PRIMARY KEY, region_id integer) PARTITION BY RANGE (id);
						CREATE TABLE app.rates_low PARTITION OF hidden.rates FOR VALUES FROM (0) TO (100);
						ALTER TABLE hidden.rates ADD CONSTRAINT rates_region_id_fkey FOREIGN KEY (region_id) REFERENCES app.regions DEFERRABLE;
						ALTER TABLE app.regions ADD CONSTRAINT regions_rate_id_fkey FOREIGN KEY (rate_id) REFERENCES hidden.rates DEFERRABLE;`)
					cfg := db.Role(t, "applier")
					grants := "GRANT USAGE ON SCHEMA app TO {role}; GRANT SELECT, INSERT, UPDATE ON app.regions, app.rates_low TO {role}; " +
						"GRANT TEMPORARY ON DATABASE " + quoteIdent(db.Name) + " TO {role};"
					if usage {
						grants += " GRANT USAGE ON SCHEMA hidden TO {role};"
					}
					db.Exec(t, strings.ReplaceAll(grants, "{role}", quoteIdent(cfg.User)))
					dir := writeFiles(t, map[string]string{"app/rates_low.csv": "id,region_id\n1,7\n", "app/regions.csv": "id,rate_id\n7,1\n"})
					decl, err := declaration.Load(dir, Parser{})
					if err != nil {
						t.Fatal(err)
					}
					s := db.applySession(t, cfg, dir)
					r, err := apply.Run(t.Context(), decl, config.New(nil), s, apply.Options{})
					if usage {
						if err != nil || !r.Committed {
							t.Errorf("apply = %+v, %v, want a commit", r, err)
						}
						return
					}
					want := `foreign key "rates_region_id_fkey" of table hidden.rates (for the rows of app.rates_low) cannot be deferred: ` +
						`SET CONSTRAINTS names it in schema "hidden", of the table that defines it, and the role "` + cfg.User + `" may not use that schema: ` +
						`grant the role USAGE on schema "hidden"`
					if err == nil || err.Error() != want {
						t.Errorf("apply: %v\nwant %s", err, want)
					}
					if rows := db.Query(t, "SELECT (SELECT count(*) FROM app.regions) || '/' || (SELECT count(*) FROM hidden.rates)"); rows[0][0] != "0/0" {
						t.Errorf("rows after the refused apply: %v, want none", rows)
					}
				})
			}
		})
	}
}
