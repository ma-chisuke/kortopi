---
status: accepted
date: 2026-12-20
---

# ADR-0087: 一意インデックスは、各列の型の既定の演算子クラスを使うときだけキーとみなす

## 背景と課題

何をキーとみなすかは ADR-0023 が決め、その理由も述べた。一意インデックスは「型の既定とは違う演算子クラス」を使えて、「そのとき、どの2つの値を同じとみなすかについて、インデックスと計画の考えが食い違う」。
その決まりは次のとおりである。「インデックスは、主キーのものも含め、キーのどの列についても列の照合順序と既定の演算子クラスを使うときだけ、キーとみなす」。
ADR-0085 はこれを繰り返した。インデックスは「各列の照合順序とその既定の演算子クラスを使うときだけキーとみなす」。
ADR-0086 はこれに頼る。「インデックスが各列の照合順序とデフォルトの演算子クラスを使うときにだけ、キーとして数える（ADR-0023、ADR-0085）。そのため、これらは計画が列を比べるやり方である」。

キーの読み込みは、「既定の演算子クラス」を、`pg_opclass.opcdefault` の印が付いたクラスとして読んでいた。
この印が示すのは、そのクラスが自分の入力の型の既定であることだけである。
PostgreSQL では、列の型がクラスの入力の型へバイナリ変換できるとき、インデックスはほかの型のクラスを指定できる。
拡張 `citext` は、その型から `text` への `WITHOUT FUNCTION` の暗黙のキャストを作る。そのため、`citext` の列にも、`text` の既定のクラスである `text_ops` のインデックスを作れる。`citext` の既定のクラスは `citext_ops` である。
このようなインデックスが、キーの読み込みを通っていた。

issue 229 は、その結果を PostgreSQL 15 から 18 で報告する。

```sql
CREATE EXTENSION citext;
CREATE SCHEMA app;
CREATE TABLE app.labels (code citext NOT NULL, name text);
CREATE UNIQUE INDEX labels_code ON app.labels (code text_ops);
INSERT INTO app.labels VALUES ('a', 'lower'), ('A', 'upper');
```

インデックスは `a` と `A` を区別して保つので、テーブルは両方を持つ。
計画は `citext` の等価性で行を照合し、その等価性は2つを1つのキーとみなす。
`kortopi.toml` に `key = ["code"]` を書いて行 `a,x` を宣言すると、計画はその行を保存されている2つの行の両方と照合し、2つの更新を示した。apply はその行を両方に書き、終了コード 0 でコミットした。
`bpchar` の既定のクラスである `bpchar_ops` は、その逆である。`text` と `varchar` は `bpchar` へバイナリ変換できるので、どちらの列にも `bpchar_ops` のインデックスを作れる。そのインデックスは `'a'` と末尾に空白のある `'a '` を1つのキーとみなし、計画はこの2つを区別する。

PostgreSQL 15 から 18 は、インデックスがクラスを指定しないとき、アクセスメソッドについての型の既定のクラスを同じ手順で見つける。その手順は `src/backend/commands/indexcmds.c` の `GetDefaultOpClass` にある。

1. ドメインは、どの深さでも、その基底の型として扱う。
2. アクセスメソッドのクラスのうち既定の印が付いたものから、入力の型がその型であるものを選ぶ。
3. それがなければ、その型からバイナリ変換できる型を入力の型とするクラスを、互換のクラスとする（`src/backend/parser/parse_coerce.c` の `IsBinaryCoercible`）。変換先は、その型を受け持つ多相の型と、その型から `WITHOUT FUNCTION` の暗黙のキャストを持つ型である。多相の型の例は、配列の `anyarray`、enum の `anyenum`、範囲の `anyrange`、複数範囲の `anymultirange`、複合型の `record` である。その型のカテゴリーで優先される型のクラスが互換のクラスにちょうど1つあれば、それを選ぶ。なければ、互換のクラスがちょうど1つのときにそれを選ぶ。
4. どれでもなければ、その型には既定のクラスがなく、クラスを指定しないインデックスは失敗する。

優先される型の決まりは、`text` と `bpchar` の両方へバイナリ変換できる `varchar` のためにある。`text` は文字列のカテゴリーで優先される型なので、`varchar` は `text_ops` を得る。
インデックスを `USING INDEX` で主キーや `UNIQUE` 制約にするときも、PostgreSQL は同じクラスを使う。列の型の既定のクラスを使わないインデックスは、`index "..." column number 1 does not have default sorting behavior` で失敗する。issue 229 は、そのインデックスでこれを示している。
型の既定のクラスを返す PostgreSQL の関数はない。

一意インデックスのどの演算子クラスを、キーにとっての既定のクラスとみなすべきか。

## 判断の基準

- 照合は、宣言した行を、保存されている行と多くても1つだけ組にする（ADR-0012、ADR-0023）。
- キーのインデックスは、計画が区別する値をちょうど区別して保つ（ADR-0023）。
- apply は、計画が示す行を書き、それ以外を書かない（ADR-0080）。
- kortopi は、必要なことを型の名前の一覧ではなくカタログから読む（ADR-0023）。
- キーとみなすかどうかは、計画・apply・書き出しで同じである。

## 検討した選択肢

- 列の型の既定のクラスを、PostgreSQL が見つけるとおりに使う
- `opcdefault` のままにし、その限界を文書にする
- インデックスの等価演算子を、計画が使う等価演算子と比べる

## 決定

採用：「列の型の既定のクラスを、PostgreSQL が見つけるとおりに使う」。これは、インデックスがクラスを指定しない列に PostgreSQL 自身が与えるクラスである。インデックスを主キーや `UNIQUE` 制約にするとき、PostgreSQL が求めるクラスでもある。そのため、PostgreSQL がその列にそう作ったであろうインデックスだけがキーになり、計画はそのクラスの等価性で列を比べる。

決まりは次のとおりである。

- 一意インデックスは、主キーのものも含め、キーのどの列についても列の照合順序と列の型の既定の演算子クラスを使うときだけ、キーとみなす。クラスは、インデックスのアクセスメソッドについてのものである。そのアクセスメソッドは B-tree であり、PostgreSQL 18 の `WITHOUT OVERLAPS` のキーでは GiST である。
- そのクラスは、PostgreSQL 15 から 18 が上の手順で見つけるものである。既定のクラスを持たない型の列には、キーになるインデックスがない。ユーザー定義型のカテゴリーに属し、`text` と `bpchar` の両方へバイナリ変換できる型がその例である。
- kortopi は、キーを読む問い合わせの中で、同じ手順でそのクラスをカタログから読む。
- この記録のテストは、PostgreSQL 15 から 18 で次のクラスを見つけ、結果はどの版でも同じである。クラスを指定しないインデックスに PostgreSQL が与えるクラスも、これと同じである。

  | 列の型 | 既定のクラス |
  |---|---|
  | `text`・`varchar(n)`・`text` の上のドメイン・そのドメインの上のドメイン | `text_ops` |
  | `char(n)` | `bpchar_ops` |
  | `name` | `name_ops` |
  | `smallint`・`integer`・`bigint`・`integer` の上のドメイン | `int2_ops`・`int4_ops`・`int8_ops`・`int4_ops` |
  | `numeric`・`uuid`・`date`・`timestamptz`・`boolean` | `numeric_ops`・`uuid_ops`・`date_ops`・`timestamptz_ops`・`bool_ops` |
  | `cidr` | `inet_ops` |
  | `regclass` | `oid_ops` |
  | enum | `enum_ops` |
  | `integer[]`・`text[]` | `array_ops` |
  | `int4range` | `range_ops` |
  | `int4multirange` | `multirange_ops` |
  | 複合型 | `record_ops` |
  | `public` やほかのスキーマの `citext` | `citext_ops` |

  非決定的な照合順序の列は、その型の既定のクラスと自分の照合順序を使えばキーになる。
- キーの列にほかのクラスを使うインデックスは、エラーと注記が今出す理由とともに除く。理由は `its index uses an operator class that is not the default for column "code"` である。除くものには、ほかの型の既定のクラスを使うインデックスも入る。`citext` の列の `text_ops`、`text` や `varchar` の列の `bpchar_ops`、`integer` の列の `oid_ops` がその例である。既定のクラスを持たない型の列では、どのクラスのインデックスも除く。`text_pattern_ops` のように、どの型の既定でもないクラスは、今までどおり除く。
- issue 229 のテーブルでは、`kortopi.toml` に `key` がなければ、計画はどの書き込みよりも前に次を出して止まる。

  ```text
  kortopi: table app.labels has no key that can match rows: the unique key ("code") cannot, because its index uses an operator class that is not the default for column "code": give the table a primary key or a unique key whose columns are NOT NULL and whose index uses the collation of each column and its default operator class, and name it with key in [tables."app.labels"] of data/kortopi.toml if it is a unique key
  ```

  `key = ["code"]` があれば、次を出す。

  ```text
  kortopi: data/kortopi.toml: key ("code") of table app.labels is a unique key that cannot match rows, because its index uses an operator class that is not the default for column "code", and the table has no other key: give the table a primary key or a unique key whose columns are NOT NULL and whose index uses the collation of each column and its default operator class, and name it with key in [tables."app.labels"] of data/kortopi.toml if it is a unique key
  ```

  apply も同じものを出し、続けて `kortopi: nothing was changed` を出す。書き出しは、すべての列で行を並べ、注記は理由と助言を伝える。メッセージは今のままにする。「the collation of each column and its default operator class」のクラスは、列のものである。
- 照合順序の決まりは変えない。挿入の前の照合キーの確認（ADR-0086）も変えない。その確認はキーのインデックスのクラスを書き、そのクラスは今や各列の型の既定のクラスである。

これは ADR-0023 を正確にする。

- 「型の既定とは違う演算子クラス」：型は列のものである。
- 「インデックスは、主キーのものも含め、キーのどの列についても列の照合順序と既定の演算子クラスを使うときだけ、キーとみなす」：このクラスは PostgreSQL が見つけるとおりの列の型の既定の演算子クラスである。ほかの型の既定のクラスは、これに当たらない。
- 「悪い点：列とは違う照合順序を使う一意インデックスや、`text_pattern_ops` のような演算子クラスを使う一意インデックスは、キーとみなさない。そうして作った主キーも同じである」：ほかの型の既定のクラスのインデックスにも当てはまる。

これは ADR-0085 を正確にする。

- インデックスは「各列の照合順序とその既定の演算子クラスを使うときだけキーとみなす」：クラスは各列の型の既定の演算子クラスである。そのエラーの助言にある「whose index uses the collation of each column and its default operator class」も、このクラスを指す。

これは ADR-0086 を細かくする。

- 「インデックスが各列の照合順序とデフォルトの演算子クラスを使うときにだけ、キーとして数える（ADR-0023、ADR-0085）。そのため、これらは計画が列を比べるやり方である」：今は文のとおりに成り立つ。以前は、`citext` の列の `text_ops` のインデックスもキーになり、そのクラスは計画が列を比べるやり方ではなかった。
- その確認の方法は、通る場合に「`citext` の列での `text_ops` のキー」を挙げる。この場合はなくなる。そのようなテーブルは行を照合できるキーを持たず、その計画はどの挿入よりも前に止まる。`TestInsertAfterTheMatchKeyChanged` は、この場合をもう持たない。ほかのセッションが `citext` の主キーを `text_ops` の一意インデックスに置き換え、apply が止まる場合は残す。

ADR-0054 は今のままにする。
外部キーが区別するパーティションについてのその決まりも、パーティションキーのクラスを `opcdefault` で読む。ただし、問いが違う。計画が列をどう比べるかではなく、行とその行が参照する行をクラスが同じパーティションに置くかを問う。
そのために、その決まりは、クラスの演算子族がキーの等価性を持つことと、照合順序が決定的であることを求める。既定のクラスは、どの型の既定であっても、その等価性のとおりに比べる。
`citext` の等価性は `text_ops` の演算子族にない。そのため、`citext` の列に対する `text_ops` のパーティションキーは、その等価性で比べるキーのつながりを残す。

### 結果

- 良い点：計画は、ほかの型の既定のクラスのインデックスで、宣言した1つの行を保存されている2つの行と照合しない。apply は、宣言した1つの行を保存されている2つの行に書かない。
- 良い点：この決まりは、PostgreSQL がクラスを指定しないインデックスを作るときの決まりであり、インデックスを主キーや `UNIQUE` 制約にするときの決まりでもある。そのため、`PRIMARY KEY`・`UNIQUE`・クラスを指定しないインデックスが作るキーは、どれもキーになる。型を問わず、どのスキーマにある拡張の型でも同じである。
- 良い点：参照の文書がすでに述べていた「型の既定の演算子クラス」のとおりに、コードが動く。
- 悪い点：これは互換性を壊す変更である。このようなインデックスだけをキーに持つテーブルの計画と apply は、以前は動いたが、今はどの書き込みよりも前に止まる。インデックスが区別する2つの行をテーブルが持たないときも止まる。そのようなテーブルの書き出しは、注記を出し、すべての列で行を並べるようになる。利用者は、クラスを指定しない一意インデックスを列に作って元のものを削除するか、別のキーを指定する。既定のクラスが同じとみなす2つの行をテーブルが持つ間は、新しいインデックスの作成は失敗する。`citext` の列の `a` と `A` がその例であり、先に行を一意にする。
- 悪い点：計画と同じように比べるクラスのインデックスも、除くことがある。`integer` の列の `oid_ops` は、`int4_ops` と同じ値を等しいとみなす。
- 悪い点：キーを読む問い合わせは PostgreSQL の手順を繰り返すので、今後の版がその手順を変えるおそれがある。テストは、上の各型のクラスを版ごとに固定する。

### 確認の方法

- `make check-all` での PostgreSQL 15 から 18 に対する結合テスト：
  - `internal/postgres` の `TestDescribeKeysOfTheDefaultClassOfTheirType` は、上の表の各型の列に、クラスを指定しない一意インデックスを作る。`text` と `bpchar` へバイナリ変換できる文字列のカテゴリーの型の列にも作る。PostgreSQL が各インデックスに与えるクラスを固定し、列の型について読み込みが同じクラスを挙げることも固定する。`USING INDEX` がどのインデックスも `UNIQUE` 制約にすること、どれもキーになることも固定する。次のものは、理由とともに除く。`citext` の `text_ops`、`integer` の `oid_ops`、`text` と `varchar` の `bpchar_ops`、`text` の `text_pattern_ops` である。`text` と `bpchar` へバイナリ変換できるユーザー定義型のカテゴリーの型の `text_ops` も除く。`USING INDEX` がそのどれも拒むことを固定する。最後の型と `xid` では、PostgreSQL がクラスを指定しないインデックスを作らず、読み込みもクラスを挙げないことを固定する。
  - `cmd/kortopi` の `TestKeyOfTheDefaultClassOfAnotherTypeCommand` は、issue 229 の再現を動かす。計画と apply は、`key` の有無を問わず、どの書き込みよりも前に終了コード 1 と上のエラー全体で終わり、保存されている行は変わらない。`citext` の既定のクラスの一意インデックスは、行を照合する。`TestExportKeyOfTheDefaultClassOfAnotherType` は、そのテーブルの書き出しの注記と行の順番を確かめる。
  - `TestDescribeKeysThatMatchAsAPlanDoes` はそのキーと理由を保つ。`TestInsertAfterTheMatchKeyChanged` もその場合を保ち、その中にはインデックスが GiST である PostgreSQL 18 の `WITHOUT OVERLAPS` のキーもある。

## 選択肢の長所と短所

### 列の型の既定のクラスを、PostgreSQL が見つけるとおりに使う

- 良い点：キーになるクラスは、クラスを指定しないインデックスに PostgreSQL が与えるものであり、主キーや `UNIQUE` 制約に求めるものでもある。どの型でも、どのアクセスメソッドでも同じである。
- 良い点：読み込みは2つの OID を比べるだけで、演算子について何も知らなくてよい。
- 悪い点：PostgreSQL の手順を SQL で繰り返す。
- 悪い点：計画と同じように比べるが既定ではないクラスのインデックスを除く。

### `opcdefault` のままにし、その限界を文書にする

- 良い点：今動いている計画は止まらない。
- 悪い点：issue 229 の欠陥が残る。apply は宣言した1つの行を保存されている2つの行に書き、コミットする。
- 悪い点：ADR-0023・ADR-0085・参照の文書は「型の」と述べ、コードはそれより弱く読み続ける。

### インデックスの等価演算子を、計画が使う等価演算子と比べる

- 良い点：同じ等価性を演算子族に持つほかのクラスのインデックスを、キーとして残せる。`varchar` の列の `varchar_ops` がその例である。
- 悪い点：クラスの演算子族にある等価性でも、クラスがそれで比べるとは限らない。`text_pattern_ops` の演算子族は `text` の `=` を持ち、それは照合順序で比べるが、クラスはバイトで比べる（ADR-0054）。そのため、非決定的な照合順序のもとでは、インデックスは `=` が同じとみなす値を区別して保ち、この決まりはそれをキーとみなしてしまう。
- 悪い点：計画は等価性を演算子のスキーマと名前で書き、PostgreSQL はそれを列の型について解決する。kortopi は、演算子を PostgreSQL と同じように解決しなければならなくなる。

## 補足

- [演算子クラスと演算子族](https://www.postgresql.org/docs/current/indexes-opclass.html)（型の既定のクラス）
- [CREATE INDEX](https://www.postgresql.org/docs/current/sql-createindex.html)（インデックスの列のクラス）
- [ALTER TABLE](https://www.postgresql.org/docs/current/sql-altertable.html)（`ADD table_constraint_using_index`）
- [pg_opclass](https://www.postgresql.org/docs/current/catalog-pg-opclass.html)（`opcdefault`）
- 利用者向けの参照：[docs/reference/declaration.ja.md](../reference/declaration.ja.md#行を照合できないキー)

<!-- i18n-source: ADR-0087-take-a-unique-index-as-a-key-only-with-the-default-operator-class-of-the-type-of-each-column.md sha256:1d26fd5913500f7ce32c49752a6dc3344ddf10c97af8b39fa4f73bcba093301f -->
