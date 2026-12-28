package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ma-chisuke/kortopi/internal/declaration"
	"github.com/ma-chisuke/kortopi/internal/plan"
)

// tableMeta is what a session knows about a table from the catalogs.
type tableMeta struct {
	name   declaration.TableName
	exists bool
	// partitioned is true for a partitioned table.
	partitioned bool
	// partitionOf holds, for a partition, its parent and the ancestors of the
	// parent up to the root, nearest first.
	partitionOf []declaration.TableName
	// partitions holds, for a partitioned table, its partitions at every
	// depth, nearest first.
	partitions []declaration.TableName
	// nearNames and nearSchemas hold, for a table that does not exist, the
	// tables and the schemas whose names differ from the named ones only in
	// white space, case, or Unicode normalization form.
	nearNames   []declaration.TableName
	nearSchemas []string
	// rowSecurity is true when row-level security applies to the role of
	// the session: its policies would hide rows from a plan.
	rowSecurity bool
	// schemaUsage is true when the role of the session has USAGE on the
	// schema of the table.
	schemaUsage bool
	columns     []columnMeta
	primaryKey  []string
	uniqueKeys  [][]string
	// setAsideKeys are the unique keys that cannot match rows as a plan
	// compares them.
	setAsideKeys []plan.SetAsideKey
	// keyless is set for a table that can have no key that matches rows
	// (keylessTree).
	keyless *plan.Keyless
	// oid is the OID of the table.
	oid uint32
	// keyIndexes holds the columns of the index of each key, by the name of
	// the index, which is also the name of its constraint, and by the names
	// of the indexes of its partitions.
	keyIndexes map[string][]string
	// deletable is true when the role of the session may delete rows of the
	// table.
	deletable bool
	// wholeReadable is true when the role of the session may read the table
	// as a whole, SELECT on the table, which a read of its system columns,
	// as tableoid and ctid, needs: a privilege on each column does not give
	// them.
	wholeReadable bool
	// topReadable is true when the role of the session may read the
	// partitioned table at the top of the tree of the table, or the table
	// itself where it is no partition, as a whole and by its name: USAGE on
	// its schema, SELECT on it, and row-level security hides none of its rows
	// from the role; foreignTop is true when that tree holds a foreign table.
	// Where the effect of the deletions can reach the tree outside its
	// declared tables, the check of the rows that the plan does not show
	// reads the tree through its top, by its name, so it then leaves out a
	// tree that it may not read so, and one that holds a foreign table, whose
	// read would reach the server of the foreign table (ADR-0090, ADR-0091).
	// Neither reads a relation of the tree, so neither takes a lock on a
	// partition that the declaration does not name.
	topReadable, foreignTop bool
	// hasRules is true when the catalogs mark the table as one that has, or
	// had, rules, and rules holds those that can rewrite a write of an
	// apply.
	hasRules bool
	rules    []plan.Rule
	// noKeyCheck is true for a table on which PostgreSQL refuses INSERT ...
	// ON CONFLICT, so that an apply cannot check its match key before its
	// insert (keyCheck, ADR-0086): one with a rule ON UPDATE, whatever its
	// state, or one marked as a catalog table of logical decoding
	// (user_catalog_table).
	noKeyCheck bool
	// arbiters holds the index of each key that can match rows, the primary
	// key first, as the check of the match key before an insert names it
	// (keyCheck, ADR-0086).
	arbiters []keyArbiter
}

// columnMeta is what a session knows about a column from the catalogs.
type columnMeta struct {
	name      string
	notNull   bool
	generated bool
	// identityAlways is true for an identity column declared GENERATED
	// ALWAYS.
	identityAlways bool
	// hasDefault is true when a new row gets a value for the column without
	// naming it: the column has a default, its type is a domain with a
	// default, or it is an identity or a generated column.
	hasDefault bool
	// typeName is the type of the column, qualified with its schema and
	// quoted, without a type modifier, so that a cast to it names that type
	// whatever the search path is.
	typeName string
	// collatable is true when the column has a collation.
	collatable bool
	typ        uint32
	// eq is the equality of the type, which a unique index of the column
	// uses: a plan matches the rows by it.
	eq equality
	// interval is true when the type is interval or holds one. The equality
	// of interval takes a month for 30 days and a day for 24 hours, so a plan
	// compares the values of such a column by their text (ADR-0040).
	interval bool
	// ordered is true when the type has a B-tree ordering, which a key
	// column needs to sort and to match rows.
	ordered bool
	// dateTime is true when the type involves a date or time type, which
	// reads words such as now as the time of the plan.
	dateTime bool
	// selectable, insertable, and updatable are true when the role of the
	// session may read the column, insert into it, and update it.
	selectable bool
	insertable bool
	updatable  bool
	// sequence is the sequence that the column owns and takes its values
	// from, or nil (ownedSequenceSQL).
	sequence *ownedSequence
}

// info returns what the plan needs to know about the table.
func (m *tableMeta) info() plan.TableInfo {
	info := plan.TableInfo{
		Exists: m.exists, PrimaryKey: m.primaryKey, UniqueKeys: m.uniqueKeys, SetAsideKeys: m.setAsideKeys, PartitionOf: m.partitionOf,
		Partitions: m.partitions,
		NearNames:  m.nearNames, NearSchemas: m.nearSchemas,
		Rules: m.rules, Keyless: m.keyless,
	}
	for _, c := range m.columns {
		info.Columns = append(info.Columns, plan.ColumnInfo{
			Name: c.name, NotNull: c.notNull, Generated: c.generated, IdentityAlways: c.identityAlways, HasDefault: c.hasDefault,
			Sequence: c.sequence != nil,
		})
	}
	return info
}

// column returns the column called name.
func (m *tableMeta) column(name string) (columnMeta, bool) {
	i := slices.IndexFunc(m.columns, func(c columnMeta) bool { return c.name == name })
	if i < 0 {
		return columnMeta{}, false
	}
	return m.columns[i], true
}

// readable reports whether the table has each of columns, and the role of
// the session may read each.
func (m *tableMeta) readable(columns []string) bool {
	return !slices.ContainsFunc(columns, func(name string) bool {
		c, ok := m.column(name)
		return !ok || !c.selectable
	})
}

// relationKinds names the kinds of relation (pg_class.relkind) that are not
// tables, for the error about a declared name that belongs to one.
var relationKinds = map[string]string{
	"v": "a view",
	"m": "a materialized view",
	"f": "a foreign table",
	"S": "a sequence",
	"i": "an index",
	"I": "an index",
	"c": "a composite type",
	"t": "a TOAST table",
}

// Describe reports what the catalogs say about each named table: its
// columns in their order, without dropped and system columns, its primary
// key, and its unique keys. A name that belongs to a relation other than an
// ordinary or a partitioned table is an error. Names are matched exactly, as
// they are written.
//
// A plan calls Describe first, so Describe forgets the foreign keys that the
// walk of an earlier plan of the session met: the names of the triggers of a
// plan without deletions, which calls no Effects, are those of its own
// writes alone (ADR-0081).
func (s *Session) Describe(ctx context.Context, names []declaration.TableName) (_ map[declaration.TableName]plan.TableInfo, err error) {
	defer s.explainWait(ctx, &err)
	s.effectMet = nil
	metas, err := s.describe(ctx, names)
	if err != nil {
		return nil, err
	}
	infos := make(map[declaration.TableName]plan.TableInfo, len(metas))
	for name, m := range metas {
		s.tables[name] = m
		infos[name] = m.info()
	}
	return infos, nil
}

// table returns what the catalogs say about one table, from an earlier
// Describe when there was one.
func (s *Session) table(ctx context.Context, name declaration.TableName) (*tableMeta, error) {
	if m, ok := s.tables[name]; ok {
		return m, nil
	}
	metas, err := s.describe(ctx, []declaration.TableName{name})
	if err != nil {
		return nil, err
	}
	s.tables[name] = metas[name]
	return metas[name], nil
}

// describe reads the catalogs for names, with three queries in all: the
// relations and their columns, the keys, and the types of the columns. A
// fourth reads the rules, when a table has any.
func (s *Session) describe(ctx context.Context, names []declaration.TableName) (map[declaration.TableName]*tableMeta, error) {
	metas := make(map[declaration.TableName]*tableMeta, len(names))
	schemas := make([]string, 0, len(names))
	tables := make([]string, 0, len(names))
	for _, name := range names {
		if _, ok := metas[name]; ok {
			continue
		}
		metas[name] = &tableMeta{name: name, keyIndexes: make(map[string][]string)}
		schemas = append(schemas, name.Schema)
		tables = append(tables, name.Name)
	}

	byOID, err := s.readColumns(ctx, metas, schemas, tables)
	if err != nil {
		return nil, err
	}
	if err := s.readNearNames(ctx, metas); err != nil {
		return nil, err
	}
	if len(byOID) == 0 {
		return metas, nil
	}
	if err := s.readKeys(ctx, byOID); err != nil {
		return nil, err
	}
	if err := s.readEqualities(ctx, byOID); err != nil {
		return nil, err
	}
	if err := s.readRules(ctx, byOID); err != nil {
		return nil, err
	}
	return metas, nil
}

// ruleEvents names the kinds of statement of pg_rewrite.ev_type that write
// rows. The fourth kind, SELECT, belongs to the rule _RETURN of a view.
var ruleEvents = map[string]plan.RuleEvent{"2": plan.RuleOnUpdate, "3": plan.RuleOnInsert, "4": plan.RuleOnDelete}

// readRules fills in the rules of the tables that the catalogs mark as having
// rules, in one query, which needs no privilege: pg_rewrite is readable by
// every role. A rule counts when it rewrites a statement that writes rows
// and fires in a session whose session_replication_role is origin, as an
// apply's is (ADR-0026): its pg_rewrite.ev_enabled is O, the default, or A,
// for ENABLE ALWAYS. A rule that is disabled, D, or that fires only on a
// replica, R, cannot rewrite a statement of an apply (ADR-0038).
func (s *Session) readRules(ctx context.Context, byOID map[uint32]*tableMeta) error {
	var oids []uint32
	for oid, m := range byOID {
		if m.hasRules {
			oids = append(oids, oid)
		}
	}
	if len(oids) == 0 {
		return nil
	}
	rows, err := s.tx.Query(ctx, `SELECT r.ev_class, r.rulename::pg_catalog.text, r.ev_type::pg_catalog.text
		FROM pg_catalog.pg_rewrite AS r
		WHERE r.ev_class = ANY ($1::pg_catalog.oid[]) AND r.ev_type IN ('2', '3', '4') AND r.ev_enabled IN ('O', 'A')
		ORDER BY r.ev_class, r.rulename COLLATE pg_catalog."C"`, oids)
	if err != nil {
		return fmt.Errorf("read the rules of the tables: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var oid uint32
		var name, event string
		if err := rows.Scan(&oid, &name, &event); err != nil {
			return fmt.Errorf("read the rules of the tables: %w", err)
		}
		m := byOID[oid]
		m.rules = append(m.rules, plan.Rule{Name: name, Event: ruleEvents[event]})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the rules of the tables: %w", err)
	}
	return nil
}

// readColumns fills in the relations and columns of metas, and returns the
// tables that exist by their OID.
func (s *Session) readColumns(ctx context.Context, metas map[declaration.TableName]*tableMeta, schemas, tables []string) (map[uint32]*tableMeta, error) {
	rows, err := s.tx.Query(ctx, `SELECT r.nspname, r.relname, c.oid, c.relkind::pg_catalog.text,
			c.relkind IN ('r', 'p') AND pg_catalog.row_security_active(c.oid),
			pg_catalog.has_schema_privilege(n.oid, 'USAGE'),
			a.attname::pg_catalog.text, a.attnotnull, a.attgenerated <> '', a.attidentity = 'a', a.atttypid,
			a.atthasdef OR a.attidentity <> '' OR a.attgenerated <> ''
				OR EXISTS (SELECT FROM pg_catalog.pg_type AS ty WHERE ty.oid = a.atttypid AND ty.typdefaultbin IS NOT NULL),
			(SELECT ARRAY[tn.nspname::pg_catalog.text, ty.typname::pg_catalog.text] FROM pg_catalog.pg_type AS ty
				JOIN pg_catalog.pg_namespace AS tn ON tn.oid = ty.typnamespace WHERE ty.oid = a.atttypid),
			a.attcollation <> 0,
			a.attnum IS NOT NULL AND pg_catalog.has_column_privilege(c.oid, a.attnum, 'SELECT'),
			a.attnum IS NOT NULL AND pg_catalog.has_column_privilege(c.oid, a.attnum, 'INSERT'),
			a.attnum IS NOT NULL AND pg_catalog.has_column_privilege(c.oid, a.attnum, 'UPDATE'),
			c.relkind IN ('r', 'p') AND pg_catalog.has_table_privilege(c.oid, 'DELETE'),
			c.relkind IN ('r', 'p') AND pg_catalog.has_table_privilege(c.oid, 'SELECT'),
			c.relkind IN ('r', 'p') AND COALESCE(pg_catalog.has_table_privilege(`+treeTopSQL+`, 'SELECT')
				AND NOT pg_catalog.row_security_active(`+treeTopSQL+`)
				AND pg_catalog.has_schema_privilege((SELECT tc.relnamespace FROM pg_catalog.pg_class AS tc WHERE tc.oid = `+treeTopSQL+`), 'USAGE'), false),
			c.relispartition AND `+treeHoldsForeignSQL(treeTopSQL)+`,
			ARRAY(SELECT ARRAY[an.nspname::pg_catalog.text, ac.relname::pg_catalog.text]
				FROM pg_catalog.pg_partition_ancestors(c.oid::pg_catalog.regclass) WITH ORDINALITY AS pa(relid, n)
				JOIN pg_catalog.pg_class AS ac ON ac.oid = pa.relid
				JOIN pg_catalog.pg_namespace AS an ON an.oid = ac.relnamespace
				WHERE c.relispartition AND pa.relid <> c.oid
				ORDER BY pa.n),
			ARRAY(SELECT ARRAY[partns.nspname::pg_catalog.text, pc.relname::pg_catalog.text]
				FROM pg_catalog.pg_partition_tree(c.oid::pg_catalog.regclass) AS pt
				JOIN pg_catalog.pg_class AS pc ON pc.oid = pt.relid
				JOIN pg_catalog.pg_namespace AS partns ON partns.oid = pc.relnamespace
				WHERE c.relkind = 'p' AND pt.relid <> c.oid
				ORDER BY pt.level, partns.nspname COLLATE pg_catalog."C", pc.relname COLLATE pg_catalog."C"),
			c.relhasrules,
			c.relhasrules AND EXISTS (SELECT FROM pg_catalog.pg_rewrite AS rw WHERE rw.ev_class = c.oid AND rw.ev_type = '2')
				OR c.relkind = 'r' AND EXISTS (SELECT FROM pg_catalog.pg_options_to_table(c.reloptions) AS o
					WHERE o.option_name = 'user_catalog_table' AND o.option_value::pg_catalog.bool),
			c.relkind = 'p' AND `+holdsForeignSQL("c.oid")+`,
			CASE WHEN c.relkind = 'p' AND `+holdsForeignSQL("c.oid")+` THEN EXISTS (SELECT FROM pg_catalog.pg_partition_tree(c.oid::pg_catalog.regclass) AS lt
				JOIN pg_catalog.pg_class AS lc ON lc.oid = lt.relid
				WHERE lt.relid <> c.oid AND lc.relkind <> 'f' AND NOT `+holdsForeignSQL("lt.relid")+`) ELSE false END,
			`+ownedSequenceSQL+`
		FROM ROWS FROM (pg_catalog.unnest($1::pg_catalog.text[]), pg_catalog.unnest($2::pg_catalog.text[])) AS r(nspname, relname)
		JOIN pg_catalog.pg_namespace AS n ON n.nspname = r.nspname
		JOIN pg_catalog.pg_class AS c ON c.relnamespace = n.oid AND c.relname = r.relname
		LEFT JOIN pg_catalog.pg_attribute AS a ON a.attrelid = c.oid AND a.attnum > 0
			AND NOT a.attisdropped AND c.relkind IN ('r', 'p')
		ORDER BY r.nspname COLLATE pg_catalog."C", r.relname COLLATE pg_catalog."C", a.attnum`, schemas, tables)
	if err != nil {
		return nil, fmt.Errorf("read the columns of the tables: %w", err)
	}
	defer rows.Close()

	byOID := make(map[uint32]*tableMeta)
	var errs []error
	for rows.Next() {
		var schema, table, kind string
		var oid uint32
		var rowSecurity, topReadable, foreignTop, hasRules, noKeyCheck, foreignTree, localPartitions bool
		// The functions of the privileges read the newest catalogs, and give
		// NULL for a table of the snapshot that is gone.
		var schemaUsage, selectable, insertable, updatable, deletable, wholeReadable *bool
		var column *string
		var notNull, generated, identityAlways, hasDefault *bool
		var typeName []string
		var collatable *bool
		var typ *uint32
		var partitionOf, partitions [][]string
		var sequence []string
		if err := rows.Scan(&schema, &table, &oid, &kind, &rowSecurity, &schemaUsage, &column, &notNull, &generated, &identityAlways, &typ, &hasDefault, &typeName, &collatable,
			&selectable, &insertable, &updatable, &deletable, &wholeReadable, &topReadable, &foreignTop, &partitionOf, &partitions, &hasRules, &noKeyCheck, &foreignTree, &localPartitions, &sequence); err != nil {
			return nil, fmt.Errorf("read the columns of the tables: %w", err)
		}
		m := metas[declaration.TableName{Schema: schema, Name: table}]
		if schemaUsage != nil && deletable != nil && column != nil && (selectable == nil || insertable == nil || updatable == nil) {
			// The table is there, and its column is gone.
			return nil, &storageError{cause: fmt.Sprintf("dropped column %q of table %s", *column, m.name), work: s.work(), apply: s.apply, catalogs: true}
		}
		if schemaUsage == nil || selectable == nil || insertable == nil || updatable == nil || deletable == nil || wholeReadable == nil {
			return nil, s.droppedError(m.name)
		}
		if kind != "r" && kind != "p" {
			what, ok := relationKinds[kind]
			if !ok {
				what = "a relation of kind " + kind
			}
			advice := "so remove its declaration"
			if s.export {
				advice = "so it cannot be exported"
			}
			errs = append(errs, fmt.Errorf("%s is %s, not a table: kortopi declares the rows of tables only, %s", m.name, what, advice))
			continue
		}
		m.exists = true
		m.partitioned = kind == "p"
		m.rowSecurity = rowSecurity
		m.schemaUsage = *schemaUsage
		m.deletable = *deletable
		m.wholeReadable = *wholeReadable
		m.topReadable = topReadable
		m.foreignTop = foreignTop || foreignTree
		m.hasRules = hasRules
		m.noKeyCheck = noKeyCheck
		m.oid = oid
		m.partitionOf, m.partitions = tableNames(partitionOf), tableNames(partitions)
		if foreignTree {
			m.keyless = keylessTree(localPartitions)
		}
		byOID[oid] = m
		if column != nil {
			col := columnMeta{
				name: *column, notNull: *notNull, generated: *generated, identityAlways: *identityAlways, typ: *typ,
				hasDefault: *hasDefault, collatable: *collatable,
				selectable: *selectable, insertable: *insertable, updatable: *updatable,
			}
			if len(typeName) == 2 {
				col.typeName = quoteIdent(typeName[0]) + "." + quoteIdent(typeName[1])
			}
			col.sequence = ownedSequenceOf(sequence)
			m.columns = append(m.columns, col)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the columns of the tables: %w", err)
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return byOID, nil
}

// readNearNames fills in, for each named table that does not exist, the
// tables whose schema and name equal the named ones once the white space
// around the named ones is trimmed, both sides are in Unicode normalization
// form NFC, and case is folded, or else the schemas that equal its schema so.
// When the named schema exists as it is written, only its own tables count,
// and no other schema does but one whose name differs only in its Unicode
// normalization form, which prints the same (nearNames): a table that waits
// for the schema change may well be added to a schema that exists. It is one
// query, and only when a
// named table does not exist. Both sides fold in the collation "C", which
// folds the case of ASCII letters only, as PostgreSQL folds a name that is
// not quoted, and are normalized by PostgreSQL (nfcSQL).
func (s *Session) readNearNames(ctx context.Context, metas map[declaration.TableName]*tableMeta) error {
	var missing []*tableMeta
	var schemas, tables []string
	for _, m := range metas {
		if !m.exists {
			missing = append(missing, m)
			schemas = append(schemas, strings.TrimSpace(m.name.Schema))
			tables = append(tables, strings.TrimSpace(m.name.Name))
		}
	}
	if len(missing) == 0 {
		return nil
	}
	rows, err := s.tx.Query(ctx, `SELECT r.i, n.nspname::pg_catalog.text, c.relname::pg_catalog.text
		FROM ROWS FROM (pg_catalog.unnest($1::pg_catalog.text[]), pg_catalog.unnest($2::pg_catalog.text[])) WITH ORDINALITY AS r(nspname, relname, i)
		JOIN pg_catalog.pg_namespace AS n
			ON pg_catalog.lower((`+nfcSQL("n.nspname::pg_catalog.text")+`) COLLATE pg_catalog."C") = pg_catalog.lower((`+nfcSQL("r.nspname")+`) COLLATE pg_catalog."C")
		LEFT JOIN pg_catalog.pg_class AS c ON c.relnamespace = n.oid AND c.relkind IN ('r', 'p')
			AND pg_catalog.lower((`+nfcSQL("c.relname::pg_catalog.text")+`) COLLATE pg_catalog."C") = pg_catalog.lower((`+nfcSQL("r.relname")+`) COLLATE pg_catalog."C")
		ORDER BY r.i, n.nspname COLLATE pg_catalog."C", c.relname COLLATE pg_catalog."C"`, schemas, tables)
	if err != nil {
		return fmt.Errorf("look for names that differ only in case: %w", err)
	}
	defer rows.Close()
	// found holds, for each missing table, the schemas and tables of its rows.
	found := make([][]nearRow, len(missing))
	for rows.Next() {
		var i int
		var n nearRow
		if err := rows.Scan(&i, &n.schema, &n.table); err != nil {
			return fmt.Errorf("look for names that differ only in case: %w", err)
		}
		found[i-1] = append(found[i-1], n)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("look for names that differ only in case: %w", err)
	}
	for i, m := range missing {
		m.nearNames, m.nearSchemas = nearNames(m.name, found[i])
	}
	return nil
}

// nfcSQL returns the SQL of the text expr in Unicode normalization form NFC
// in a database whose encoding is UTF8. PostgreSQL normalizes text only in
// that encoding, and expr stays as it is in another one, such as SQL_ASCII,
// whose names kortopi then compares as they are (ADR-0059).
func nfcSQL(expr string) string {
	return "CASE WHEN pg_catalog.getdatabaseencoding() = 'UTF8' THEN pg_catalog.normalize(" + expr + ", 'NFC') ELSE " + expr + " END"
}

// nearRow is a row of the query of readNearNames: a schema whose name
// equals the named one once case is folded, and a table of it whose name
// equals the named one so, or nil.
type nearRow struct {
	schema string
	table  *string
}

// nearNames returns, from the rows that the query found for the named table
// name, the tables whose names differ from it only in white space, case, or
// Unicode normalization form, or else the schemas that do. When the named
// schema exists as it is written, only its own tables count, and those of a
// schema whose name differs from it only in its form, and no schema does.
func nearNames(name declaration.TableName, found []nearRow) ([]declaration.TableName, []string) {
	exact := slices.ContainsFunc(found, func(n nearRow) bool { return n.schema == name.Schema })
	var tables []declaration.TableName
	var schemas []string
	for _, n := range found {
		// A schema whose name differs from the named one only in its
		// Unicode normalization form prints the same, so its tables count
		// also when the named schema exists as it is written (ADR-0059).
		switch {
		case n.table != nil && (!exact || n.schema == name.Schema || declaration.SameNFC(n.schema, name.Schema)):
			tables = append(tables, declaration.TableName{Schema: n.schema, Name: *n.table})
		case n.table == nil && !exact:
			schemas = append(schemas, n.schema)
		}
	}
	if len(tables) > 0 {
		return tables, nil
	}
	return nil, schemas
}

// tableNames returns the names of tables that a query gives as pairs of a
// schema and a name, or nil for none.
func tableNames(pairs [][]string) []declaration.TableName {
	var names []declaration.TableName
	for _, pair := range pairs {
		if len(pair) == 2 {
			names = append(names, declaration.TableName{Schema: pair[0], Name: pair[1]})
		}
	}
	return names
}

// unusableIndexes says, for each kind of unique index that a key cannot use
// (ADR-0023), why, for the error of a key.
var unusableIndexes = map[string]string{
	"invalid":    "its index is not valid, as an index that CREATE INDEX CONCURRENTLY did not finish is, or one of a partitioned table that CREATE INDEX ON ONLY made before every partition has its own",
	"deferrable": "it is DEFERRABLE, so PostgreSQL can let two rows hold the same key until it checks the key",
	"expression": "it holds an expression, where a match key holds columns alone",
	"partial":    "its index is partial, so it holds only the rows that its WHERE clause selects",
}

// invalidPrimaryKey says why a primary key whose index is not valid cannot
// match rows, and what makes it match rows, for the error of a key
// (ADR-0085). ALTER TABLE ONLY adds such a key to a partitioned table with
// partitions. PostgreSQL 15 to 18 mark its index valid when ALTER INDEX
// ATTACH PARTITION attaches to it the index of a partition, even one that is
// attached already, and every partition has an index attached; CREATE TABLE
// PARTITION OF and ATTACH PARTITION attach the index of the new partition,
// and mark nothing valid. The index stays as it is when DETACH PARTITION
// leaves the table without partitions: no index is left to attach, and a
// new partition does not make it valid, but adding the key again without
// ONLY makes a valid one. On a table that is not partitioned, only a change
// of the catalogs makes such a key, and REINDEX makes its index valid.
//
// A table that holds a foreign table in its tree can have no key at all,
// and its errors say so in place of the keys (keylessTree).
func invalidPrimaryKey(partitioned, partitions bool) (reason, step string) {
	switch {
	case partitioned && partitions:
		return "its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions is",
			"give each partition a primary key of the same columns, and attach the index of each to the index of the primary key with ALTER INDEX ATTACH PARTITION, " +
				"or drop the primary key and add it again without ONLY"
	case partitioned:
		return "its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions stays after they are all detached",
			"drop the primary key and add it again without ONLY"
	}
	return "its index is not valid", "rebuild the index of the primary key with REINDEX INDEX"
}

// treeTopSQL is the OID of the partitioned table at the top of the tree of
// the relation c, or of c itself where it is no partition, in the queries of
// the catalogs of the declared tables.
const treeTopSQL = "COALESCE(pg_catalog.pg_partition_root(c.oid)::pg_catalog.oid, c.oid)"

// holdsForeignSQL is an SQL condition that is true when the relation rel, an
// expression of type regclass or oid, is a foreign table or holds one in its
// tree of partitions, at any depth. pg_partition_tree leaves out a partition
// that is pending detach, as PostgreSQL 15 to 18 do when they make an index
// of the tree.
func holdsForeignSQL(rel string) string {
	return `EXISTS (SELECT FROM pg_catalog.pg_partition_tree(` + rel + `::pg_catalog.regclass) AS ft
				JOIN pg_catalog.pg_class AS fc ON fc.oid = ft.relid WHERE fc.relkind = 'f')`
}

// treeHoldsForeignSQL is an SQL condition that is true when the relation
// rel, an expression of type oid, is a foreign table or holds one in its
// tree of partitions, at any depth, as the transaction sees the tree: a
// recursive read of pg_inherits, which leaves out a partition pending
// detach, as holdsForeignSQL does. Unlike pg_partition_tree, it reads no
// relation of the tree, so it takes no lock on any (ADR-0091).
func treeHoldsForeignSQL(rel string) string {
	return `EXISTS (WITH RECURSIVE ft(rel) AS (SELECT ` + rel + ` UNION SELECT i.inhrelid FROM pg_catalog.pg_inherits AS i JOIN ft ON i.inhparent = ft.rel
				WHERE NOT i.inhdetachpending)
				SELECT FROM ft JOIN pg_catalog.pg_class AS fc ON fc.oid = ft.rel WHERE fc.relkind = 'f')`
}

// defaultClassSQL is a scalar subquery that gives the default operator class
// of the type typ for the access method am, both expressions of type oid,
// as PostgreSQL 15 to 18 find it for an index that names no class
// (GetDefaultOpClass), or NULL when the type has none (ADR-0087).
//
// PostgreSQL takes the base type of a domain, at any depth. Among the
// classes of the access method that are marked default, the one for that
// type wins. Otherwise it looks at the classes for a type that the base type
// is binary-coercible to (IsBinaryCoercible): a polymorphic type that covers
// it, as anyarray covers an array and record a composite type, or a type to
// which it has an implicit cast WITHOUT FUNCTION. Of those, exactly one for
// a preferred type of the category of the base type wins, else exactly one
// at all: varchar, which is binary-coercible to both text and bpchar, takes
// text_ops, since text is preferred among the strings. Two or more leave the
// type without a default class.
//
// pg_opclass.opcdefault alone says only that a class is the default of its
// own input type. text_ops is that of text, and an index on a column of
// citext can use it, through the cast of citext to text, where the default
// class of citext is citext_ops.
func defaultClassSQL(typ, am string) string {
	return `(WITH RECURSIVE chain(oid) AS (
				SELECT ` + typ + `
				UNION ALL
				SELECT ty.typbasetype FROM chain JOIN pg_catalog.pg_type AS ty ON ty.oid = chain.oid WHERE ty.typtype = 'd'
			), base AS (
				SELECT ty.oid, ty.typtype, ty.typrelid, ty.typcategory,
					CASE WHEN ty.typelem <> 0 AND ty.typsubscript = 'pg_catalog.array_subscript_handler'::pg_catalog.regproc
						THEN ty.typelem ELSE 0 END AS elem
				FROM chain JOIN pg_catalog.pg_type AS ty ON ty.oid = chain.oid
				WHERE ty.typtype <> 'd'
			), elems(oid) AS (
				SELECT elem FROM base WHERE elem <> 0
				UNION ALL
				SELECT ty.typbasetype FROM elems JOIN pg_catalog.pg_type AS ty ON ty.oid = elems.oid WHERE ty.typtype = 'd'
			), classes AS (
				SELECT oc.oid, oc.opcintype = b.oid AS exact, it.typcategory = b.typcategory AND it.typispreferred AS preferred
				FROM base AS b
				JOIN pg_catalog.pg_opclass AS oc ON oc.opcmethod = ` + am + ` AND oc.opcdefault
				JOIN pg_catalog.pg_type AS it ON it.oid = oc.opcintype
				WHERE oc.opcintype = b.oid
					OR oc.opcintype IN ('pg_catalog."any"'::pg_catalog.regtype, 'pg_catalog.anyelement'::pg_catalog.regtype,
						'pg_catalog.anycompatible'::pg_catalog.regtype)
					OR (b.elem <> 0 AND oc.opcintype IN ('pg_catalog.anyarray'::pg_catalog.regtype,
						'pg_catalog.anycompatiblearray'::pg_catalog.regtype))
					OR (b.elem = 0 AND oc.opcintype IN ('pg_catalog.anynonarray'::pg_catalog.regtype,
						'pg_catalog.anycompatiblenonarray'::pg_catalog.regtype))
					OR (b.typtype = 'e' AND oc.opcintype = 'pg_catalog.anyenum'::pg_catalog.regtype)
					OR (b.typtype = 'r' AND oc.opcintype IN ('pg_catalog.anyrange'::pg_catalog.regtype,
						'pg_catalog.anycompatiblerange'::pg_catalog.regtype))
					OR (b.typtype = 'm' AND oc.opcintype IN ('pg_catalog.anymultirange'::pg_catalog.regtype,
						'pg_catalog.anycompatiblemultirange'::pg_catalog.regtype))
					OR (b.typrelid <> 0 AND oc.opcintype = 'pg_catalog.record'::pg_catalog.regtype)
					OR (oc.opcintype = 'pg_catalog.record[]'::pg_catalog.regtype
						AND EXISTS (SELECT FROM elems JOIN pg_catalog.pg_type AS ty ON ty.oid = elems.oid WHERE ty.typrelid <> 0))
					OR EXISTS (SELECT FROM pg_catalog.pg_cast AS ca
						WHERE ca.castsource = b.oid AND ca.casttarget = oc.opcintype AND ca.castmethod = 'b' AND ca.castcontext = 'i')
			)
			SELECT CASE
				WHEN pg_catalog.count(*) FILTER (WHERE exact) > 0 THEN
					CASE WHEN pg_catalog.count(*) FILTER (WHERE exact) = 1 THEN pg_catalog.min(oid) FILTER (WHERE exact) END
				WHEN pg_catalog.count(*) FILTER (WHERE preferred) > 0 THEN
					CASE WHEN pg_catalog.count(*) FILTER (WHERE preferred) = 1 THEN pg_catalog.min(oid) FILTER (WHERE preferred) END
				WHEN pg_catalog.count(*) = 1 THEN pg_catalog.min(oid)
				END
			FROM classes)`
}

// keylessTree says why a partitioned table that holds a foreign table in its
// tree of partitions, at any depth, can have no key that matches rows, and
// what works in its place (ADR-0085). PostgreSQL 15 to 18 make no index on a
// foreign table, and so refuse a unique index of a partitioned table that
// holds one, but with ONLY, whose index stays not valid, since no index of
// the foreign table can be attached to it. Nor do they take a foreign table
// as a partition of a table whose primary key or unique index is valid.
//
// The partitions of the tree that neither are nor hold a foreign table, when
// local is true, can have keys of their own, and be declared in place of the
// table. The rows of the foreign tables can be declared only where they are
// stored, as in the database that postgres_fdw reads, when kortopi can
// connect to it.
func keylessTree(local bool) *plan.Keyless {
	const reason = "the table holds a foreign table in its tree of partitions, and a foreign table can have no index, " +
		"so no primary key or unique key of the table can have a valid index"
	const foreign = "the rows of the foreign tables of the tree where they are stored, if that is a database that kortopi can connect to"
	if local {
		return &plan.Keyless{Reason: reason, Step: "declare in place of the table the partitions of its tree that neither are nor hold a foreign table, " +
			"each with a key of its own, and " + foreign}
	}
	return &plan.Keyless{Reason: reason, Step: "declare " + foreign}
}

// readKeys fills in the primary key and the unique keys of the tables. A
// unique key is a UNIQUE constraint or a unique index that is valid, not
// partial, not deferrable, and has no expression among its columns; it lists
// the key columns, not the INCLUDE columns. A unique index of another kind is
// set aside with the reason, and so is a primary key whose index is not
// valid (ADR-0085).
//
// A plan matches rows with the collation of each column and the default
// equality of its type. A key is kept only when its index agrees: for every
// key column, the collation of the index is that of the column, and the
// operator class is the default class of the type of the column, as
// PostgreSQL finds it for an index that names none (defaultClassSQL,
// ADR-0087), for the access method of the index. A class that is the default
// of another type, as text_ops on a column of citext, does not agree.
// Otherwise the index could hold two rows that a plan takes for one, or tell
// apart two rows that a plan matches; such a key is set aside, with the
// reason, so that an error can name it.
func (s *Session) readKeys(ctx context.Context, byOID map[uint32]*tableMeta) error {
	oids := make([]uint32, 0, len(byOID))
	for oid := range byOID {
		oids = append(oids, oid)
	}
	// defaults holds the default class of each type of a key column, for
	// each access method of the indexes, read once for each pair.
	rows, err := s.tx.Query(ctx, `WITH defaults AS MATERIALIZED (
			SELECT d.typ, d.am, `+defaultClassSQL("d.typ", "d.am")+` AS class
			FROM (SELECT DISTINCT a.atttypid, ic.relam
				FROM pg_catalog.pg_index AS i
				JOIN pg_catalog.pg_class AS ic ON ic.oid = i.indexrelid
				CROSS JOIN LATERAL pg_catalog.unnest(i.indkey::pg_catalog.int2[]) WITH ORDINALITY AS k(attnum, n)
				JOIN pg_catalog.pg_attribute AS a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
				WHERE i.indrelid = ANY ($1::pg_catalog.oid[]) AND i.indisunique AND k.n <= i.indnkeyatts) AS d(typ, am)
		)
		SELECT i.indrelid, i.indisprimary, ic.relname::pg_catalog.text,
			ARRAY(SELECT pc.relname::pg_catalog.text FROM pg_catalog.pg_partition_tree(i.indexrelid::pg_catalog.regclass) AS pt
				JOIN pg_catalog.pg_class AS pc ON pc.oid = pt.relid),
			ARRAY(SELECT a.attname::pg_catalog.text
				FROM pg_catalog.unnest(i.indkey::pg_catalog.int2[]) WITH ORDINALITY AS k(attnum, n)
				JOIN pg_catalog.pg_attribute AS a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
				WHERE k.n <= i.indnkeyatts
				ORDER BY k.n),
			(SELECT ARRAY[CASE WHEN k.coll IS DISTINCT FROM a.attcollation THEN 'collation' ELSE 'class' END,
					a.attname::pg_catalog.text]
				FROM ROWS FROM (pg_catalog.unnest(i.indkey::pg_catalog.int2[]),
					pg_catalog.unnest(i.indcollation::pg_catalog.oid[]),
					pg_catalog.unnest(i.indclass::pg_catalog.oid[])) WITH ORDINALITY AS k(attnum, coll, opclass, n)
				JOIN pg_catalog.pg_attribute AS a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
				WHERE k.n <= i.indnkeyatts AND (k.coll IS DISTINCT FROM a.attcollation
					OR k.opclass IS DISTINCT FROM (SELECT d.class FROM defaults AS d WHERE d.typ = a.atttypid AND d.am = ic.relam))
				ORDER BY k.n LIMIT 1),
			CASE WHEN NOT i.indisvalid THEN 'invalid'
				WHEN i.indisprimary THEN ''
				WHEN NOT i.indimmediate THEN 'deferrable'
				WHEN i.indexprs IS NOT NULL THEN 'expression'
				WHEN i.indpred IS NOT NULL THEN 'partial'
				ELSE '' END,
			CASE WHEN i.indexprs IS NOT NULL THEN pg_catalog.array_to_string(ARRAY(
				SELECT pg_catalog.pg_get_indexdef(i.indexrelid, k.n, true)
				FROM pg_catalog.generate_series(1, i.indnkeyatts::pg_catalog.int4) AS k(n) ORDER BY k.n), ', ') ELSE '' END,
			i.indisexclusion,
			ARRAY(SELECT ARRAY[a.attname::pg_catalog.text, COALESCE(cn.nspname::pg_catalog.text, ''), COALESCE(co.collname::pg_catalog.text, ''),
					ocn.nspname::pg_catalog.text, oc.opcname::pg_catalog.text, k.coll::pg_catalog.text, k.opclass::pg_catalog.text]
				FROM ROWS FROM (pg_catalog.unnest(i.indkey::pg_catalog.int2[]),
					pg_catalog.unnest(i.indcollation::pg_catalog.oid[]),
					pg_catalog.unnest(i.indclass::pg_catalog.oid[])) WITH ORDINALITY AS k(attnum, coll, opclass, n)
				JOIN pg_catalog.pg_attribute AS a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
				LEFT JOIN pg_catalog.pg_collation AS co ON co.oid = k.coll
				LEFT JOIN pg_catalog.pg_namespace AS cn ON cn.oid = co.collnamespace
				JOIN pg_catalog.pg_opclass AS oc ON oc.oid = k.opclass
				JOIN pg_catalog.pg_namespace AS ocn ON ocn.oid = oc.opcnamespace
				WHERE k.n <= i.indnkeyatts
				ORDER BY k.n)
		FROM pg_catalog.pg_index AS i
		JOIN pg_catalog.pg_class AS ic ON ic.oid = i.indexrelid
		WHERE i.indrelid = ANY ($1::pg_catalog.oid[]) AND i.indisunique
		ORDER BY i.indrelid, i.indisprimary DESC, ic.relname`, oids)
	if err != nil {
		return fmt.Errorf("read the keys of the tables: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var oid uint32
		var primary bool
		var index string
		var partitions, columns, setAside []string
		var kind, expression string
		var exclusion bool
		var arbiter [][]string
		if err := rows.Scan(&oid, &primary, &index, &partitions, &columns, &setAside, &kind, &expression, &exclusion, &arbiter); err != nil {
			return fmt.Errorf("read the keys of the tables: %w", err)
		}
		m := byOID[oid]
		switch {
		case kind != "":
			// A unique index that no key can use for what it holds or when it
			// checks the rows (ADR-0023), named so that an error can say why.
			k := plan.SetAsideKey{Columns: columns, Reason: unusableIndexes[kind], Structural: true}
			switch {
			case kind == "expression":
				k = plan.SetAsideKey{Index: index, Expression: expression, Reason: unusableIndexes[kind], Structural: true}
			case primary:
				// A primary key whose index is not valid, which can hold
				// two rows with one value of the key (ADR-0085).
				k.Primary = true
				k.Reason, k.Step = invalidPrimaryKey(m.partitioned, len(m.partitions) > 0)
			}
			m.setAsideKeys = append(m.setAsideKeys, k)
			continue
		case len(setAside) == 2:
			reason := fmt.Sprintf("its index uses another collation than column %q", setAside[1])
			if setAside[0] == "class" {
				reason = fmt.Sprintf("its index uses an operator class that is not the default for column %q", setAside[1])
			}
			m.setAsideKeys = append(m.setAsideKeys, plan.SetAsideKey{Columns: columns, Reason: reason})
		case primary:
			m.primaryKey = columns
			m.arbiters = append(m.arbiters, newKeyArbiter(columns, exclusion, arbiter))
		default:
			m.uniqueKeys = append(m.uniqueKeys, columns)
			m.arbiters = append(m.arbiters, newKeyArbiter(columns, exclusion, arbiter))
		}
		if len(setAside) != 2 {
			// The index of a partition names an error on a row of that
			// partition: it is the key of the partitioned table too.
			for _, name := range append(partitions, index) {
				m.keyIndexes[name] = columns
			}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the keys of the tables: %w", err)
	}
	return nil
}

// typeMeta is what the catalogs say about a type, for deciding how its
// values are compared.
type typeMeta struct {
	kind string // pg_type.typtype
	base uint32 // the base type of a domain
	elem uint32 // the element type of an array
	// fields are the types of the columns of a composite type.
	fields []uint32
	// eq is the equality operator of the default B-tree or hash operator
	// class of the type, when it has one. arrayEq and recordEq say that the
	// operator is that of every array or of every composite type, which works
	// only when the elements or the columns have equality too.
	eq       *equality
	arrayEq  bool
	recordEq bool
	// btree is true when the type has a default B-tree operator class.
	btree bool
	// category is pg_type.typcategory; D is the category of the date and
	// time types.
	category string
	// inner is the subtype of a range, or the range type of a multirange.
	inner uint32
}

// typesSQL reads the types of the columns, and every type that they are
// made of, with the equality operator of each.
//
// It finds the operator as the type cache of PostgreSQL does: the default
// operator class of B-tree, else of hash, for the type itself, else for a
// type that it is binary-coercible to: an implicit binary cast, or a
// polymorphic type such as anyarray, anyenum, anyrange, or record.
const typesSQL = `WITH RECURSIVE types(oid) AS (
	SELECT t.oid FROM pg_catalog.unnest($1::pg_catalog.oid[]) AS t(oid)
	UNION
	SELECT c.oid
	FROM types AS t
	JOIN pg_catalog.pg_type AS ty ON ty.oid = t.oid
	CROSS JOIN LATERAL (
		SELECT ty.typbasetype WHERE ty.typtype = 'd'
		UNION ALL
		SELECT ty.typelem WHERE ty.typelem <> 0
			AND ty.typsubscript = 'pg_catalog.array_subscript_handler'::pg_catalog.regproc
		UNION ALL
		SELECT a.atttypid FROM pg_catalog.pg_attribute AS a
		WHERE ty.typtype = 'c' AND a.attrelid = ty.typrelid AND a.attnum > 0 AND NOT a.attisdropped
		UNION ALL
		SELECT rg.rngsubtype FROM pg_catalog.pg_range AS rg WHERE ty.typtype = 'r' AND rg.rngtypid = ty.oid
		UNION ALL
		SELECT rg.rngtypid FROM pg_catalog.pg_range AS rg WHERE ty.typtype = 'm' AND rg.rngmultitypid = ty.oid
	) AS c(oid)
)
SELECT ty.oid, ty.typtype::pg_catalog.text, ty.typbasetype,
	CASE WHEN ty.typsubscript = 'pg_catalog.array_subscript_handler'::pg_catalog.regproc
		THEN ty.typelem ELSE 0 END,
	ARRAY(SELECT a.atttypid FROM pg_catalog.pg_attribute AS a
		WHERE ty.typtype = 'c' AND a.attrelid = ty.typrelid AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attnum),
	eq.schema, eq.op,
	COALESCE(eq.proc = 'pg_catalog.array_eq'::pg_catalog.regproc, false),
	COALESCE(eq.proc = 'pg_catalog.record_eq'::pg_catalog.regproc, false),
	COALESCE(eq.btree, false),
	ty.typcategory::pg_catalog.text,
	COALESCE((SELECT rg.rngsubtype FROM pg_catalog.pg_range AS rg WHERE ty.typtype = 'r' AND rg.rngtypid = ty.oid),
		(SELECT rg.rngtypid FROM pg_catalog.pg_range AS rg WHERE ty.typtype = 'm' AND rg.rngmultitypid = ty.oid), 0)
FROM types AS t
JOIN pg_catalog.pg_type AS ty ON ty.oid = t.oid
LEFT JOIN LATERAL (
	SELECT n.nspname::pg_catalog.text, o.oprname::pg_catalog.text, o.oprcode,
		pg_catalog.bool_or(am.amname = 'btree') OVER ()
	FROM pg_catalog.pg_opclass AS oc
	JOIN pg_catalog.pg_am AS am ON am.oid = oc.opcmethod
	JOIN pg_catalog.pg_amop AS ao ON ao.amopfamily = oc.opcfamily
		AND ao.amoplefttype = oc.opcintype AND ao.amoprighttype = oc.opcintype
		AND ao.amopstrategy = CASE am.amname WHEN 'btree' THEN 3 ELSE 1 END
	JOIN pg_catalog.pg_operator AS o ON o.oid = ao.amopopr
	JOIN pg_catalog.pg_namespace AS n ON n.oid = o.oprnamespace
	WHERE oc.opcdefault AND am.amname IN ('btree', 'hash')
		AND (oc.opcintype = ty.oid
			OR (oc.opcintype = 'pg_catalog.anyarray'::pg_catalog.regtype AND ty.typelem <> 0
				AND ty.typsubscript = 'pg_catalog.array_subscript_handler'::pg_catalog.regproc)
			OR (oc.opcintype = 'pg_catalog.record'::pg_catalog.regtype AND ty.typtype = 'c')
			OR (oc.opcintype = 'pg_catalog.anyenum'::pg_catalog.regtype AND ty.typtype = 'e')
			OR (oc.opcintype = 'pg_catalog.anyrange'::pg_catalog.regtype AND ty.typtype = 'r')
			OR (oc.opcintype = 'pg_catalog.anymultirange'::pg_catalog.regtype AND ty.typtype = 'm')
			OR EXISTS (SELECT FROM pg_catalog.pg_cast AS ca
				WHERE ca.castsource = ty.oid AND ca.casttarget = oc.opcintype
					AND ca.castmethod = 'b' AND ca.castcontext = 'i'))
	ORDER BY oc.opcintype = ty.oid DESC, am.amname = 'btree' DESC
	LIMIT 1
) AS eq(schema, op, proc, btree) ON true`

// jsonType is the OID of the type json, which has no equality: a plan
// compares its values as jsonb.
const jsonType = 114

// intervalType is the OID of the type interval. Its equality takes a month
// for 30 days and a day for 24 hours, so a plan compares its values, and the
// values of every type that holds one, by their text: under the pinned
// IntervalStyle postgres, the text of an interval tells its months, its
// days, and its time apart (ADR-0040).
const intervalType = 1186

// readEqualities decides for every column of the tables how its values are
// compared.
func (s *Session) readEqualities(ctx context.Context, byOID map[uint32]*tableMeta) error {
	var roots []uint32
	for _, m := range byOID {
		for _, c := range m.columns {
			roots = append(roots, c.typ)
		}
	}
	if len(roots) == 0 {
		return nil
	}
	rows, err := s.tx.Query(ctx, typesSQL, roots)
	if err != nil {
		return fmt.Errorf("read the types of the columns: %w", err)
	}
	defer rows.Close()
	types := make(map[uint32]*typeMeta)
	for rows.Next() {
		var oid uint32
		t := &typeMeta{}
		var schema, op *string
		if err := rows.Scan(&oid, &t.kind, &t.base, &t.elem, &t.fields, &schema, &op, &t.arrayEq, &t.recordEq,
			&t.btree, &t.category, &t.inner); err != nil {
			return fmt.Errorf("read the types of the columns: %w", err)
		}
		if schema != nil && op != nil && validOperator(*op) {
			t.eq = &equality{kind: compareOperator, schema: *schema, op: *op}
		}
		types[oid] = t
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the types of the columns: %w", err)
	}

	r := resolver{types: types, done: make(map[uint32]*equality)}
	for _, m := range byOID {
		for i := range m.columns {
			m.columns[i].eq = r.comparison(m.columns[i].typ)
			m.columns[i].interval = r.holdsInterval(m.columns[i].typ)
			m.columns[i].ordered = r.ordered(m.columns[i].typ)
			m.columns[i].dateTime = r.dateTime(m.columns[i].typ)
		}
	}
	return nil
}

// resolver decides how the values of each type are compared.
type resolver struct {
	types map[uint32]*typeMeta
	done  map[uint32]*equality
	// intervals holds what holdsInterval found for each type.
	intervals map[uint32]bool
}

// comparison returns how the values of type oid are compared: with the
// equality of the type, as jsonb for json, or else by their text.
func (r *resolver) comparison(oid uint32) equality {
	if eq := r.equality(oid); eq != nil {
		return *eq
	}
	if r.baseType(oid) == jsonType {
		return equality{kind: compareJSONB}
	}
	return textEquality
}

// holdsInterval reports whether type oid is interval or holds one: as the
// base type of a domain, the element type of an array, a column of a
// composite type, or the subtype of a range or of the range of a
// multirange.
func (r *resolver) holdsInterval(oid uint32) bool {
	oid = r.baseType(oid)
	if oid == intervalType {
		return true
	}
	if found, ok := r.intervals[oid]; ok {
		return found
	}
	if r.intervals == nil {
		r.intervals = make(map[uint32]bool)
	}
	// Mark the type before looking inside it, so that a cycle ends.
	r.intervals[oid] = false
	t, ok := r.types[oid]
	if !ok {
		return false
	}
	inner := slices.Clone(t.fields)
	if t.elem != 0 {
		inner = append(inner, t.elem)
	}
	if t.inner != 0 {
		inner = append(inner, t.inner)
	}
	found := slices.ContainsFunc(inner, r.holdsInterval)
	r.intervals[oid] = found
	return found
}

// baseType returns the type under the domains of oid.
func (r *resolver) baseType(oid uint32) uint32 {
	for {
		t, ok := r.types[oid]
		if !ok || t.kind != "d" {
			return oid
		}
		oid = t.base
	}
}

// ordered reports whether type oid has a B-tree ordering, as ORDER BY needs
// it: a domain has the ordering of its base type, an array when its elements
// have one, and a composite type when all its columns have one.
func (r *resolver) ordered(oid uint32) bool {
	t, ok := r.types[r.baseType(oid)]
	switch {
	case !ok || !t.btree:
		return false
	case t.arrayEq:
		return r.ordered(t.elem)
	case t.recordEq:
		for _, f := range t.fields {
			if f == oid || !r.ordered(f) {
				return false
			}
		}
	}
	return true
}

// dateTime reports whether type oid involves a date or time type: the type
// itself, the base type of a domain, the element type of an array, or the
// subtype of a range or a multirange.
func (r *resolver) dateTime(oid uint32) bool {
	t, ok := r.types[r.baseType(oid)]
	switch {
	case !ok:
		return false
	case t.category == "D":
		return true
	case t.elem != 0:
		return r.dateTime(t.elem)
	case t.inner != 0:
		return r.dateTime(t.inner)
	}
	return false
}

// equality returns the equality operator of type oid, or nil when it has
// none. A domain has the equality of its base type. An array has equality
// when its elements have, and a composite type when all its columns have.
func (r *resolver) equality(oid uint32) *equality {
	oid = r.baseType(oid)
	if eq, ok := r.done[oid]; ok {
		return eq
	}
	// Mark the type before looking inside it, so that a cycle ends.
	r.done[oid] = nil
	t, ok := r.types[oid]
	if !ok || t.eq == nil {
		return nil
	}
	switch {
	case t.arrayEq:
		if r.equality(t.elem) == nil {
			return nil
		}
	case t.recordEq:
		for _, f := range t.fields {
			if r.equality(f) == nil {
				return nil
			}
		}
	}
	r.done[oid] = t.eq
	return t.eq
}
