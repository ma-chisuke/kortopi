package postgres

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// This file holds the check of the match key of a table right before the
// insert of an apply (ADR-0086).
//
// An apply reads the keys of a table in the catalogs of its snapshot, before
// it holds a lock on the table (ADR-0047), and its insert picks the declared
// rows whose keys the snapshot lacks. A row with such a key that another
// transaction adds after the snapshot makes the insert fail on the unique
// index of the key, and nothing is written. That holds while the index is
// there: another session can drop or replace the key between the read of
// the keys and the first lock that the apply takes on the table, and the
// snapshot still shows the key. The insert would then write a second row
// with a key that the table holds, and commit.
//
// Updates and deletions need no such check: they act on rows that the
// snapshot shows, which are unique by the key, and do not see a row that
// another session adds after it. A plan writes nothing, and the plan as SQL
// checks nothing (ADR-0029, ADR-0080).
//
// So right before the insert, in the same batch and with the same settings,
// the apply runs EXPLAIN of the insert with the match key as the arbiter of a
// conflict (keyProbeSQL). Each column of the arbiter names the collation and
// the operator class of the index of the key in the snapshot, which match the
// column as the plan compares it (readKeys): without them, PostgreSQL takes a
// unique index of any collation or class on the columns, such as one of "C"
// on a column of a nondeterministic collation, or one of text_ops on a column
// of citext, which keeps apart two keys that the plan takes for one.
// PostgreSQL plans the statement from the newest catalogs, and only when the
// table has a unique index that is valid, not partial, and on exactly the
// columns of the key, each with the named collation and an operator class of
// the same family and input type; it fails with 42P10 otherwise. EXPLAIN
// without ANALYZE runs nothing: it inserts no row and fires no trigger. Its
// statement is the insert itself, so it needs the privileges of the insert,
// and SELECT on the columns of the key, which the plan read already. Any
// other error of it is one that the insert would meet too, and is the error
// of the insert.
//
// PostgreSQL refuses ON CONFLICT on a table with a rule ON UPDATE, in any
// state, and on a catalog table of logical decoding, so the apply checks no
// key of such a table, as its snapshot shows it (tableMeta.noKeyCheck). Nor
// does it check a match key whose index is an exclusion index too, as that
// of a key WITHOUT OVERLAPS of PostgreSQL 18, which PostgreSQL does not take
// as an arbiter by its columns (keyArbiter.exclusion).

// invalidColumnReference is the SQLSTATE of PostgreSQL for an arbiter of a
// conflict that no unique index of the table matches.
const invalidColumnReference = "42P10"

// keyArbiter is the index of a key that can match rows, as the snapshot of
// the apply shows it, and as the check of the match key names it in the
// arbiter of a conflict.
type keyArbiter struct {
	// columns are the key columns, in the order of the index.
	columns []string
	// elements are the columns of the arbiter, in SQL: each with the
	// collation of the index, for a collatable column, and its operator
	// class, as in "code" COLLATE "pg_catalog"."default" "pg_catalog"."text_ops".
	elements []string
	// collations and classes hold, for each column, the OID of the
	// collation of the index, 0 for none, and of its operator class, as text.
	collations, classes []string
	// exclusion is true for an index that is an exclusion index too, as that
	// of a key WITHOUT OVERLAPS, which the apply does not check.
	exclusion bool
}

// newKeyArbiter returns the arbiter of the index of a key with the key
// columns columns, from the rows that readKeys reads for each of them: the
// name of the column, the schema and the name of the collation of the index,
// empty for none, the schema and the name of its operator class, and the
// OIDs of both.
func newKeyArbiter(columns []string, exclusion bool, rows [][]string) keyArbiter {
	a := keyArbiter{columns: columns, exclusion: exclusion}
	for _, r := range rows {
		e := quoteIdent(r[0])
		if r[2] != "" {
			e += " COLLATE " + quoteIdent(r[1]) + "." + quoteIdent(r[2])
		}
		a.elements = append(a.elements, e+" "+quoteIdent(r[3])+"."+quoteIdent(r[4]))
		a.collations = append(a.collations, r[5])
		a.classes = append(a.classes, r[6])
	}
	return a
}

// keyArbiter returns the index of the match key of the table, as the
// snapshot shows it, and false when the apply does not check the key: for a
// table on which PostgreSQL refuses ON CONFLICT, and for a key whose index
// is an exclusion index too. A plan matches rows only by a key that readKeys
// reads, so the snapshot shows the index of every match key.
func (lt *loadedTable) keyArbiter() (keyArbiter, bool) {
	if lt.meta.noKeyCheck {
		return keyArbiter{}, false
	}
	key := lt.c.keyNames()
	for _, a := range lt.meta.arbiters {
		if len(a.columns) == len(key) && len(a.elements) == len(key) && !slices.ContainsFunc(key, func(name string) bool {
			return !slices.Contains(a.columns, name)
		}) {
			return a, !a.exclusion
		}
	}
	return keyArbiter{}, false
}

// keyHeldSQL reports whether the transaction of the apply, which sees its
// snapshot and what it changed itself, shows the table $1 with an index that
// PostgreSQL would take as the arbiter of the probe, by the rules with which
// it infers one: a unique index that is valid, not partial, not an exclusion
// index, and without an expression, whose key columns are, as a set, the
// columns $2, and that has, for each of them, a key column of that name with
// the collation $3 of the same place, or any for 0, and with an operator
// class of the family and the input type of the class $4 of the same place.
// The snapshot shows one: the index of the match key (keyArbiter). So when
// the probe finds none and this finds one, another session changed the key
// after the snapshot, and when this finds none either, the transaction
// changed it.
const keyHeldSQL = `SELECT EXISTS (SELECT FROM pg_catalog.pg_index AS i
	CROSS JOIN LATERAL (SELECT ARRAY(SELECT a.attname::pg_catalog.text COLLATE pg_catalog."C"
		FROM pg_catalog.unnest(i.indkey::pg_catalog.int2[]) WITH ORDINALITY AS k(attnum, n)
		JOIN pg_catalog.pg_attribute AS a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
		WHERE k.n <= i.indnkeyatts) AS names) AS c
	WHERE i.indrelid = $1::pg_catalog.oid AND i.indisunique AND i.indisvalid AND NOT i.indisexclusion
		AND i.indpred IS NULL AND i.indexprs IS NULL
		AND c.names @> $2::pg_catalog.text[] AND c.names <@ $2::pg_catalog.text[]
		AND NOT EXISTS (SELECT
			FROM ROWS FROM (pg_catalog.unnest($2::pg_catalog.text[]),
				pg_catalog.unnest($3::pg_catalog.oid[]),
				pg_catalog.unnest($4::pg_catalog.oid[])) AS g(name, coll, opclass)
			JOIN pg_catalog.pg_opclass AS gc ON gc.oid = g.opclass
			WHERE NOT EXISTS (SELECT
				FROM ROWS FROM (pg_catalog.unnest(i.indkey::pg_catalog.int2[]),
					pg_catalog.unnest(i.indcollation::pg_catalog.oid[]),
					pg_catalog.unnest(i.indclass::pg_catalog.oid[])) WITH ORDINALITY AS k(attnum, coll, opclass, n)
				JOIN pg_catalog.pg_attribute AS a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
				JOIN pg_catalog.pg_opclass AS oc ON oc.oid = k.opclass
				WHERE k.n <= i.indnkeyatts AND a.attname::pg_catalog.text COLLATE pg_catalog."C" = g.name
					AND (g.coll = 0 OR g.coll = k.coll)
					AND oc.opcfamily = gc.opcfamily AND oc.opcintype = gc.opcintype)))`

// keyCheck is the check of the match key of a table before its insert.
type keyCheck struct {
	lt *loadedTable
	// read is true once the read in the transaction gave its result, and
	// held is what it found (keyHeldSQL).
	read, held bool
}

// keyCheck returns the statements of the check of the match key, whose
// index is a, before the insert of the rows of the temporary tables picked
// and values: the read in the transaction, which goes last among the
// statements that prepare the insert, after every DDL command of kortopi in
// its batch, and the probe, which runs right before the insert.
func (lt *loadedTable) keyCheck(a keyArbiter, picked, values string) (read batchStatement, probe *batchStatement) {
	k := &keyCheck{lt: lt}
	quoted := make([]string, len(a.columns))
	for i, name := range a.columns {
		quoted[i] = `"` + strings.ReplaceAll(strings.ReplaceAll(name, `\`, `\\`), `"`, `\"`) + `"`
	}
	read = batchStatement{
		what: "read the match key of table " + lt.meta.name.String() + " before its insert", sql: keyHeldSQL,
		params: [][]byte{
			[]byte(strconv.FormatUint(uint64(lt.meta.oid), 10)), []byte("{" + strings.Join(quoted, ",") + "}"),
			[]byte("{" + strings.Join(a.collations, ",") + "}"), []byte("{" + strings.Join(a.classes, ",") + "}"),
		},
		read: k.readHeld,
	}
	probe = &batchStatement{
		what: "check the match key of table " + lt.meta.name.String() + " before its insert", sql: lt.c.keyProbeSQL(picked, values, a.elements),
		explain: k.explain,
	}
	return read, probe
}

// readHeld reads the result of keyHeldSQL, in text.
func (k *keyCheck) readHeld(res *pgconn.Result) {
	if len(res.Rows) == 1 && len(res.Rows[0]) == 1 {
		k.read, k.held = true, string(res.Rows[0][0]) == "t"
	}
}

// explain gives the error of the apply when the probe finds no unique index
// for the match key, and nil for any other error of the probe, which is then
// the error of the insert.
func (k *keyCheck) explain(err *pgconn.PgError) error {
	if err.Code != invalidColumnReference {
		return nil
	}
	lt := k.lt
	key := lt.c.keyNames()
	primary := len(lt.meta.primaryKey) == len(key) && !slices.ContainsFunc(key, func(name string) bool {
		return !slices.Contains(lt.meta.primaryKey, name)
	})
	return &keyGoneError{table: lt.meta.name, key: key, primary: primary, transaction: k.read && !k.held, err: err}
}

// keyGoneError is the error of an insert of an apply whose table has no
// unique index for its match key any more, in the newest catalogs, while the
// catalogs that the apply read show one (keyCheck).
type keyGoneError struct {
	table declaration.TableName
	// key holds the columns of the match key, and primary is true when it
	// is the primary key of the table.
	key     []string
	primary bool
	// transaction is true when the transaction of the apply does not show
	// such an index either, so that it changed the key itself, through a
	// trigger or a rule of an earlier write, or an event trigger of a
	// temporary table of the apply. A constraint trigger deferred to the
	// commit runs after the last write (ADR-0084), so it cannot. Otherwise
	// another session changed the key.
	transaction bool
	// err is the error of the probe.
	err *pgconn.PgError
}

func (e *keyGoneError) Error() string {
	quoted := make([]string, len(e.key))
	for i, name := range e.key {
		quoted[i] = strconv.Quote(name)
	}
	kind := "unique key"
	if e.primary {
		kind = "primary key"
	}
	gone := fmt.Sprintf("insert into table %s: the table has no valid unique index on the columns of its match key (%s) any more",
		e.table, strings.Join(quoted, ", "))
	insert := "so nothing would keep the insert from writing a row with the key of a row that the table holds"
	if e.transaction {
		return fmt.Sprintf("%s: a trigger, a rule, or an event trigger dropped or replaced its %s while the apply ran, %s: %s",
			gone, kind, insert, findWhat(fmt.Sprintf("drops or replaces the %s of table %s", kind, e.table)))
	}
	return fmt.Sprintf("%s: another session dropped or replaced its %s after the apply began, which the catalogs that the apply read still show, %s: "+
		"run the apply again, and make schema changes before a run of kortopi, not during one", gone, kind, insert)
}

// Unwrap returns the error of the probe.
func (e *keyGoneError) Unwrap() error {
	return e.err
}
