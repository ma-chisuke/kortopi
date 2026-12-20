---
status: accepted
date: 2026-12-20
---

# ADR-0087: Take a unique index as a key only with the default operator class of the type of each column

## Context and Problem Statement

ADR-0023 decided what counts as a key, and gave the reason: a unique index can use "an operator class other than the default one of the type, and then the index and the plan disagree about which two values are the same".
Its rule reads: "An index, the one of the primary key included, counts only when, for every key column, it uses the collation of the column and a default operator class."
ADR-0085 repeated it: an index counts "only when it uses the collation of each column and its default operator class".
ADR-0086 relies on it: "A key counts only when its index uses the collation of each column and a default operator class (ADR-0023, ADR-0085), so these are how the plan compares the column."

The read of the keys took "a default operator class" for a class that `pg_opclass.opcdefault` marks.
That mark says only that the class is the default of its own input type.
PostgreSQL lets an index name a class of another type when the type of the column is binary-coercible to the input type of the class.
The extension `citext` gives its type an implicit cast `WITHOUT FUNCTION` to `text`, so an index of `text_ops`, the default class of `text`, can be made on a column of `citext`, whose default class is `citext_ops`.
Such an index passed the read.

Issue 229 reports what followed, on PostgreSQL 15 to 18:

```sql
CREATE EXTENSION citext;
CREATE SCHEMA app;
CREATE TABLE app.labels (code citext NOT NULL, name text);
CREATE UNIQUE INDEX labels_code ON app.labels (code text_ops);
INSERT INTO app.labels VALUES ('a', 'lower'), ('A', 'upper');
```

The index keeps `a` and `A` apart, so the table holds both.
A plan matches rows by the equality of `citext`, which takes them for one key.
With `key = ["code"]` in `kortopi.toml` and the declared row `a,x`, the plan matched that row with both stored rows and showed two updates. The apply wrote it into both, and committed with exit status 0.
`bpchar_ops`, the default class of `bpchar`, is the other way round: `text` and `varchar` are binary-coercible to `bpchar`, so an index of `bpchar_ops` can be made on a column of either, and it takes `'a'` and `'a '`, with a space at its end, for one key, which the plan tells apart.

PostgreSQL 15 to 18 find the default class of a type for an access method in the same way, when an index names no class (`GetDefaultOpClass` in `src/backend/commands/indexcmds.c`):

1. A domain counts as its base type, at any depth.
2. Among the classes of the access method that are marked default, the one whose input type is that type wins.
3. Otherwise, the classes whose input type the type is binary-coercible to are compatible (`IsBinaryCoercible` in `src/backend/parser/parse_coerce.c`): a polymorphic type that covers the type, as `anyarray` covers an array, `anyenum` an enum, `anyrange` a range, `anymultirange` a multirange, and `record` a composite type; and a type to which the type has an implicit cast `WITHOUT FUNCTION`. Exactly one compatible class for a preferred type of the category of the type wins. Otherwise exactly one compatible class wins.
4. Otherwise the type has no default class, and an index that names no class fails.

The rule of preferred types exists for `varchar`, which is binary-coercible to both `text` and `bpchar`: `text` is the preferred type of the strings, so `varchar` takes `text_ops`.
PostgreSQL applies the same class when an index becomes a primary key or a `UNIQUE` constraint with `USING INDEX`: an index whose class is not the default class of the type of its column fails with `index "..." column number 1 does not have default sorting behavior`, as issue 229 shows for its index.
No function of PostgreSQL returns the default class of a type.

Which operator class of a unique index counts as the default one, for a key?

## Decision Drivers

- A match pairs a declared row with at most one stored row (ADR-0012, ADR-0023).
- The index of a key keeps apart exactly the values that a plan tells apart (ADR-0023).
- An apply writes the rows that its plan shows, and nothing else (ADR-0080).
- kortopi reads what it needs from the catalogs, not from a list of type names (ADR-0023).
- A key counts or does not count alike for a plan, an apply, and an export.

## Considered Options

- The default class of the type of the column, as PostgreSQL finds it
- Keep `opcdefault`, and document the limit
- Compare the equality operator of the index with the one that the plan uses

## Decision Outcome

Chosen option: "The default class of the type of the column, as PostgreSQL finds it", because it is the class that PostgreSQL itself gives a column whose index names none, and requires of an index that becomes a primary key or a `UNIQUE` constraint, so an index counts exactly when PostgreSQL would have made it so for the column, and the plan compares the column by the equality of that class.

The rules are as follows.

- A unique index, the one of the primary key included, counts as a key only when, for every key column, it uses the collation of the column and the default operator class of the type of the column, for the access method of the index: B-tree, or GiST for a key `WITHOUT OVERLAPS` of PostgreSQL 18.
- That class is the one that PostgreSQL 15 to 18 find by the steps above. A type without one, as a type of the category of the types of users that is binary-coercible to both `text` and `bpchar`, has no index that counts.
- kortopi reads the class from the catalogs, by the same steps, in the query that reads the keys.
- The tests of this record find these classes on PostgreSQL 15 to 18, the same on each, and so does PostgreSQL for an index that names none:

  | Type of the column | Default class |
  |---|---|
  | `text`, `varchar(n)`, a domain over `text`, a domain over such a domain | `text_ops` |
  | `char(n)` | `bpchar_ops` |
  | `name` | `name_ops` |
  | `smallint`, `integer`, `bigint`, a domain over `integer` | `int2_ops`, `int4_ops`, `int8_ops`, `int4_ops` |
  | `numeric`, `uuid`, `date`, `timestamptz`, `boolean` | `numeric_ops`, `uuid_ops`, `date_ops`, `timestamptz_ops`, `bool_ops` |
  | `cidr` | `inet_ops` |
  | `regclass` | `oid_ops` |
  | an enum | `enum_ops` |
  | `integer[]`, `text[]` | `array_ops` |
  | `int4range` | `range_ops` |
  | `int4multirange` | `multirange_ops` |
  | a composite type | `record_ops` |
  | `citext`, in `public` or in another schema | `citext_ops` |

  A column of a nondeterministic collation counts with the default class of its type and its own collation.
- An index that uses another class for a key column is set aside, with the reason that the error and the note print today: `its index uses an operator class that is not the default for column "code"`. This now includes an index of the default class of another type: `text_ops` on a column of `citext`, `bpchar_ops` on a column of `text` or `varchar`, and `oid_ops` on a column of `integer`; and every class on a column whose type has no default class. A class that is the default of no type, as `text_pattern_ops`, is set aside as before.
- For the table of issue 229, without a key in `kortopi.toml`, a plan stops before any write with:

  ```text
  kortopi: table app.labels has no key that can match rows: the unique key ("code") cannot, because its index uses an operator class that is not the default for column "code": give the table a primary key or a unique key whose columns are NOT NULL and whose index uses the collation of each column and its default operator class, and name it with key in [tables."app.labels"] of data/kortopi.toml if it is a unique key
  ```

  With `key = ["code"]`:

  ```text
  kortopi: data/kortopi.toml: key ("code") of table app.labels is a unique key that cannot match rows, because its index uses an operator class that is not the default for column "code", and the table has no other key: give the table a primary key or a unique key whose columns are NOT NULL and whose index uses the collation of each column and its default operator class, and name it with key in [tables."app.labels"] of data/kortopi.toml if it is a unique key
  ```

  An apply prints the same, and `kortopi: nothing was changed`. An export sorts the rows by all their columns, and its note gives the reason and the advice. The messages stay as they are: in "the collation of each column and its default operator class", the class is that of the column.
- The rule of collations does not change, nor does the check of the match key before an insert (ADR-0086), which names the class of the index of the key: that class is now the default class of the type of each column.

This makes ADR-0023 precise:

- "an operator class other than the default one of the type": the type is that of the column.
- "An index, the one of the primary key included, counts only when, for every key column, it uses the collation of the column and a default operator class." The class is the default operator class of the type of the column, as PostgreSQL finds it. A class that is the default of another type does not count.
- "Bad, because a unique index with another collation than its column, or with an operator class such as `text_pattern_ops`, does not count as a key, and neither does a primary key built that way." It holds for an index of the default class of another type too.

This makes ADR-0085 precise:

- An index counts "only when it uses the collation of each column and its default operator class": the default operator class of the type of each column. The advice of its errors, "whose index uses the collation of each column and its default operator class", means that class.

This refines ADR-0086:

- "A key counts only when its index uses the collation of each column and a default operator class (ADR-0023, ADR-0085), so these are how the plan compares the column." That now holds as the sentence says. Before, an index of `text_ops` on a column of `citext` counted, and its class was not how the plan compares the column.
- Its confirmation names "a key of `text_ops` on a column of `citext`" among the cases that pass. That case is gone: such a table has no key that can match rows, and its plan stops before any insert. `TestInsertAfterTheMatchKeyChanged` no longer holds it. The case of a primary key of `citext` that another session replaces with a unique index of `text_ops`, which stops, stays.

This leaves ADR-0054 as it is.
Its rule of the partitions that a foreign key keeps apart reads `opcdefault` for the class of the partition key too, but asks another question: not how a plan compares the column, but whether the class places a row and the row that it references in the same partition.
For that, the rule requires that the operator family of the class hold the equality of the key, under a deterministic collation, and a default class compares as that equality does, whichever type it is the default of.
The equality of `citext` is not in the family of `text_ops`, so a partition key of `text_ops` on a column of `citext` keeps the link for a key that compares by it.

### Consequences

- Good, because a plan never matches one declared row with two stored rows through an index of the default class of another type, and an apply never writes one declared row into two stored rows.
- Good, because the rule is the one by which PostgreSQL makes an index that names no class, and takes an index for a primary key or a `UNIQUE` constraint, so every key that `PRIMARY KEY`, `UNIQUE`, or an index that names no class makes counts, whatever the type, also of an extension in any schema.
- Good, because the code does what the reference said already: "the default operator class of its type".
- Bad, because this is a breaking change. A plan and an apply of a table whose only key is such an index now stop before any write, where they ran before, also where the table holds no two rows that the index keeps apart. An export of such a table now prints the note and sorts the rows by all their columns. The user creates a unique index on the column that names no class, and drops the other, or names another key. Where the table holds two rows that the default class takes for one, as `a` and `A` in a column of `citext`, the new index fails until the rows are made unique.
- Bad, because an index whose class compares as the plan does can be set aside too: `oid_ops` on a column of `integer` takes the same values for equal as `int4_ops`.
- Bad, because the query that reads the keys repeats the steps of PostgreSQL, which a later version could change. The tests pin the class of each type above on each version.

### Confirmation

- Integration tests against PostgreSQL 15 to 18 in `make check-all`:
  - `TestDescribeKeysOfTheDefaultClassOfTheirType` in `internal/postgres` creates a unique index that names no class on a column of each type of the table above, and of a type of the strings that is binary-coercible to `text` and `bpchar`. It pins the class that PostgreSQL gives each index, that the read names the same class for the type of the column, that `USING INDEX` makes a `UNIQUE` constraint of each, and that each counts as a key. It sets aside, with the reason, `text_ops` on `citext`, `oid_ops` on `integer`, `bpchar_ops` on `text` and on `varchar`, `text_pattern_ops` on `text`, and `text_ops` on a type of the category of the types of users that is binary-coercible to `text` and `bpchar`, and pins that `USING INDEX` refuses each of them. It pins that PostgreSQL makes no index that names no class on that last type and on `xid`, and that the read names no class for either.
  - `TestKeyOfTheDefaultClassOfAnotherTypeCommand` in `cmd/kortopi` runs the reproduction of issue 229: a plan and an apply, with `key` and without, exit with status 1 and the whole error above before any write, and the stored rows stay. A unique index of the default class of `citext` matches rows. `TestExportKeyOfTheDefaultClassOfAnotherType` holds the note of an export of the table and the order of its rows.
  - `TestDescribeKeysThatMatchAsAPlanDoes` keeps its keys and its reasons, and `TestInsertAfterTheMatchKeyChanged` its cases, a key `WITHOUT OVERLAPS` of PostgreSQL 18, whose index is GiST, among them.

## Pros and Cons of the Options

### The default class of the type of the column, as PostgreSQL finds it

- Good, because the class that counts is the one that PostgreSQL gives an index that names none, and requires of a primary key or a `UNIQUE` constraint, for every type and access method.
- Good, because the read compares two OIDs, and needs no knowledge of operators.
- Bad, because the steps of PostgreSQL are repeated in SQL.
- Bad, because an index whose class compares as the plan does, but is not the default one, is set aside.

### Keep `opcdefault`, and document the limit

- Good, because no plan that runs today stops.
- Bad, because the defect of issue 229 stays: an apply writes one declared row into two stored rows, and commits.
- Bad, because ADR-0023, ADR-0085, and the reference say "of the type", and the code would keep reading less.

### Compare the equality operator of the index with the one that the plan uses

- Good, because it would keep an index of another class whose family holds the same equality, as `varchar_ops` on a column of `varchar`.
- Bad, because an equality in the family of a class does not make the class compare by it: the family of `text_pattern_ops` holds `=` of `text`, which compares by the collation, while the class compares bytes (ADR-0054), so under a nondeterministic collation the index keeps apart values that `=` takes for one, and the rule would count it.
- Bad, because a plan names its equality by the schema and the name of the operator, which PostgreSQL resolves for the type of the column, so kortopi would have to resolve the operator as PostgreSQL does.

## More Information

- [Operator Classes and Operator Families](https://www.postgresql.org/docs/current/indexes-opclass.html), for the default class of a type
- [CREATE INDEX](https://www.postgresql.org/docs/current/sql-createindex.html), for the class of a column of an index
- [ALTER TABLE](https://www.postgresql.org/docs/current/sql-altertable.html), for `ADD table_constraint_using_index`
- [pg_opclass](https://www.postgresql.org/docs/current/catalog-pg-opclass.html), for `opcdefault`
- The reference for users: [docs/reference/declaration.md](../reference/declaration.md#a-key-that-cannot-match-rows)
