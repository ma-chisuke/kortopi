---
status: accepted
date: 2026-12-18
---

# ADR-0085: インデックスが有効でない主キーを照合キーにしない

## 背景と課題

照合キーは、宣言した各行を、保存されている行の多くとも1つと組にする（ADR-0012）。
何をキーとみなすかは、ADR-0023 が正確にした。一意インデックスは、有効で部分インデックスでなく、遅らせられず式を含まないときだけキーとみなす。インデックスは、主キーのものも含め、各列の照合順序とその既定の演算子クラスを使うときだけキーとみなす。
ADR-0023 は、その理由を「そうでなければ、計画が1つとみなす2つの行をインデックスが持てたり」すると述べる。
ADR-0023 は一意インデックスに有効であることを求め、主キーのインデックスが有効かどうかには触れていない。
キーの読み込みは、インデックスが有効かどうかを見る前に主キーを採っていた。

`ALTER TABLE ONLY` は、パーティションを持つパーティションテーブルに主キーを加え、どのパーティションにもインデックスを作らない。

```sql
CREATE TABLE app.r (id int NOT NULL, v text) PARTITION BY RANGE (id);
CREATE TABLE app.r_a PARTITION OF app.r DEFAULT;
ALTER TABLE ONLY app.r ADD PRIMARY KEY (id);
INSERT INTO app.r VALUES (1, 'a'), (1, 'b');
```

このキーのインデックスは有効でなく（`pg_index.indisvalid` が false）、テーブルはキーの値が同じ2つの行を持つ。
issue 218 は、このテーブルに kortopi が何をしたかを報告する。
宣言した行 `1,c` の計画は、その行を保存されている2つの行の両方と照合し、2つの更新を示した。apply は、宣言した1つの行を両方に書き、終了コード 0 でコミットした。
保存されている1つの行がすでに持つ値の行 `1,a` を宣言すると、計画は1つの更新を示した。apply は数の検査（ADR-0084）で止まり、そのエラーはトリガー・ポリシー・ルールを挙げた。どれもそのテーブルにはなかった。

PostgreSQL 15 から 18 は、このようなキーについて次のように振る舞う。この記録のテストがそれを確かめる。

- パーティションを持たないパーティションテーブルへの `ALTER TABLE ONLY` は、有効なインデックスを作る。
- インデックスが有効になるのは、どのパーティションのインデックスもアタッチされた状態で、`ALTER INDEX ... ATTACH PARTITION` がパーティションのインデックスをアタッチしたときである。アタッチ済みのインデックスをもう一度アタッチしても、そうなる。パーティションのインデックスは、制約のものでなければならない。主キーか `UNIQUE` 制約のものはアタッチでき、制約を持たない一意インデックスは拒まれる。
- `CREATE TABLE ... PARTITION OF` や `ALTER TABLE ... ATTACH PARTITION` で加えたパーティションには、インデックスがアタッチされる。ただし、それで有効になるものはない。デタッチでパーティションがなくなったパーティションテーブルは、インデックスをそのまま保ち、アタッチできるパーティションのインデックスを持たない。そのあと作ったパーティションも、インデックスを有効にしない。`ONLY` を付けずにキーを加え直すと、有効になる。
- `REINDEX` は、パーティションテーブルのインデックスを有効にしない。パーティションテーブルでないテーブルにこのようなキーを作るのは、カタログの書き換えだけであり、`REINDEX INDEX` がそのインデックスを有効にする。

ツリーは、`postgres_fdw` のテーブルのような外部テーブルを、パーティションとして持つこともある。
ADR-0084 は、apply の数がそのようなツリーをどう扱うかを決めた。そのテストは、宣言したパーティションテーブルを通して apply した。そのテーブルのキーは、`ALTER TABLE ONLY` が与えた主キーだけだった。
そこでも同じ誤りが起きる。外部テーブルのパーティションにキーの値が同じ2つの行があると、apply は宣言した1つの行を両方に書き、終了コード 0 でコミットした。
データベースは外部テーブルへの書き込みを数えないので、数は何も見なかった。
PostgreSQL 15 から 18 は、このようなツリーについて次のように振る舞う。この記録のテストがそれを確かめる。

- 外部テーブルをどこかの深さでパーティションに持つテーブルは、有効な一意インデックスを持てない。そのテーブルへの `CREATE UNIQUE INDEX` と、`ONLY` を付けない `ADD PRIMARY KEY` は、`cannot create unique index on partitioned table` で失敗する。外部テーブルへの `CREATE INDEX` は、`cannot create index on relation` で失敗する。そのため、`ALTER TABLE ONLY` がそのテーブルに与える主キーのインデックスは、有効にならない。`CREATE UNIQUE INDEX ... ON ONLY` が与える一意インデックスも同じである。
- 有効な主キーか一意インデックスを持つテーブルは、外部テーブルをパーティションにしない。`CREATE FOREIGN TABLE ... PARTITION OF` は `cannot create foreign partition of partitioned table` で失敗する。`ATTACH PARTITION` は `cannot attach foreign table ... as partition of partitioned table` で失敗する。
- 外部テーブルに着く外部キーはない。外部キーは、外部テーブルにも、外部テーブルを持つテーブルにも作れない。外部キーを持つテーブルのパーティションに、外部テーブルを加えることもできない。どれも `foreign key constraints are not supported on foreign tables` で失敗する。
- 外部テーブルでなく、外部テーブルを持ちもしないパーティションは、有効なキーを持てる。パーティションテーブルでないテーブルと、そうしたパーティションだけを持つパーティションテーブルである。
- デタッチ待ちの外部テーブルのパーティションは、インデックスを妨げない。外部テーブルがあったときに `ALTER TABLE ONLY` が加えた主キーのインデックスも、`ALTER INDEX ... ATTACH PARTITION` で有効になる。`pg_partition_tree` も、そうしたパーティションを除く。

インデックスが有効でない主キーで、行を照合してよいのか。

## 判断の基準

- 照合は、宣言した行を、保存されている行の多くとも1つと組にする（ADR-0012、ADR-0023）。
- apply は、計画が示す行を書き、それ以外を書かない（ADR-0080）。
- エラーは働いた原因を挙げ、助言は役に立ちうる手順だけを挙げる（ADR-0082、ADR-0083）。
- キーとみなすかどうかは、計画・apply・書き出しで同じである。

## 検討した選択肢

- 有効でない一意インデックスと同じように、キーにしない
- キーにして、1つのキーに保存されている行を2つ見つけた計画を拒む
- 外部テーブルのパーティションを持つツリーを除外する
- そのままにする

## 決定

採用：「有効でない一意インデックスと同じように、キーにしない」。そのようなインデックスは2つの行を区別して保たない。これは、ADR-0023 が一意インデックスについて挙げる理由そのものである。また、保存されている行の検査は、計画が読んだ行にしか当てはまらない。
外部テーブルのパーティションを持つツリーも、例外にしない。そこでも誤りは残り、それを見るものがほかにないからである。データベースは、外部テーブルへの書き込みを数えない。

決まりは次のとおりである。

- インデックスが有効でない主キーは、インデックスが有効になりえないときも、照合キーにならない。計画・apply・書き出しは、有効でない一意インデックスと同じように、理由とともにそれを除く。計画と apply は、どの書き込みよりも前に止まる。
- エラーと注記は、それを一意キーではなく主キーとして挙げる。助言は、主キーで行を照合できるようにする手順を挙げ、テーブルがすでに持つ主キーを与えるようには言わない。上のテーブルでは、計画と apply は次を出す。

  ```text
  kortopi: table app.r has no key that can match rows: the primary key ("id") cannot, because its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions is: give each partition a primary key of the same columns, and attach the index of each to the index of the primary key with ALTER INDEX ATTACH PARTITION, or drop the primary key and add it again without ONLY, or give the table a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class, and name it with key in [tables."app.r"] of data/kortopi.toml
  ```

  デタッチでパーティションがなくなったパーティションテーブルでは、理由と手順は、そこで成り立つものになる。

  ```text
  kortopi: table app.r has no key that can match rows: the primary key ("id") cannot, because its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions stays after they are all detached: drop the primary key and add it again without ONLY, or give the table a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class, and name it with key in [tables."app.r"] of data/kortopi.toml
  ```

  パーティションテーブルでないテーブルでは、理由は `its index is not valid`、手順は `rebuild the index of the primary key with REINDEX INDEX` である。
- 外部テーブルをどこかの深さでパーティションに持つテーブルは、行を照合できるキーを持たず、持つこともできない。テーブル全体としては宣言できず、その計画と apply はどの書き込みよりも前に止まる。kortopi は、そうしたテーブルをキーではなくパーティションのツリーから見分ける。そのため、この決まりはテーブルのキーによらず当てはまる。`ONLY` で与えた主キーや一意インデックスの有無は問わない。テーブルに対するどの手順もキーで行を照合できるようにしない。そのため、エラーと注記は、テーブルのキーも、与えるキーや `key` で挙げるキーも挙げない。キーを持てない理由と、代わりに役に立つことを伝える。それは、`kortopi.toml` に `key` があるときも、外部テーブルを持つパーティションテーブルでも同じである。外部テーブルでも外部テーブルを持つものでもないパーティションがツリーにあれば、助言はそれらと、それらが含まない外部テーブルの行を示す。

  ```text
  kortopi: table app.r has no key that can match rows, and can have none: the table holds a foreign table in its tree of partitions, and a foreign table can have no index, so no primary key or unique key of the table can have a valid index: declare in place of the table the partitions of its tree that neither are nor hold a foreign table, each with a key of its own, and the rows of the foreign tables of the tree where they are stored, if that is a database that kortopi can connect to
  ```

  どのパーティションも外部テーブルか外部テーブルを持つものであれば、助言は残る1つの方法を示す。外部テーブルだけを持つパーティション `app.r_mid` がその例である。

  ```text
  kortopi: table app.r_mid has no key that can match rows, and can have none: the table holds a foreign table in its tree of partitions, and a foreign table can have no index, so no primary key or unique key of the table can have a valid index: declare the rows of the foreign tables of the tree where they are stored, if that is a database that kortopi can connect to
  ```

  助言は、外部テーブルの行をどこで宣言できるかを伝え、kortopi がそこに届くとは言わない。外部テーブルが読むのは、kortopi が接続できないデータベースのこともあり、データベースでないもののこともある。

  外部テーブルでも外部テーブルを持つものでもないパーティションは、ほかのツリーのパーティションと同じく宣言し、照合し、数える。その数はツリーの一番上でまとまり、外部テーブルのパーティションは何も数えない。
- このような主キーと、行を照合できる一意キーを持つテーブルは、`kortopi.toml` の `key` がその一意キーを挙げれば、それで照合する。`key` がなければ、エラーはその一意キーを挙げ、そのあとに主キーの手順を挙げる。

  ```text
  kortopi: table app.r has no primary key that can match rows: the primary key ("id") cannot, because its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions is: name its unique key ("code", "id") with key in [tables."app.r"] of data/kortopi.toml, or give each partition a primary key of the same columns, and attach the index of each to the index of the primary key with ALTER INDEX ATTACH PARTITION, or drop the primary key and add it again without ONLY
  ```

- このような主キーの列を挙げる `key` はエラーになり、エラーはそのことを伝える。`key ("id") of table app.r is the primary key, which cannot match rows, because its index is not valid, ...` であり、助言は同じである。
- このようなテーブルも書き出せる。キーのないテーブルと同じく、すべての列で行を並べる。注記は、主キー・その理由・助言を挙げる。キーを持てないテーブルも書き出せ、その注記はエラーの理由と助言を伝える。
- キーについてのほかの扱いは変えない。インデックスが有効な主キーは照合キーである。パーティションのインデックスがアタッチ済みのパーティションテーブルの主キーも、パーティション自身の有効な主キーも、そうである。後者は、パーティションテーブルの主キーが有効でなくても変わらない。
- この記録は、`DEFERRABLE` の主キーについて何も決めず、今のままにする。

これは ADR-0023 を正確にする。

- 「一意キーとは、`UNIQUE` 制約か、次の条件を満たす一意インデックスである。有効であること・部分インデックスでないこと・遅らせられないこと・キーの列に式を含まないことである」：主キーも、インデックスが有効なときだけキーとみなす。

これは ADR-0084 を細かくする。宣言したテーブルが外部テーブルをパーティションとして持つツリーについての文は、場面を失う。宣言したテーブルは、そうしたパーティションを持たないからである。

- 「宣言したテーブルが外部テーブルをパーティションとしてどこかの深さに持つツリーでは、下限が成り立たない。削除は最初の決まりの数以下、更新は上限以下でなければならない」：場面はない。下限はどのツリーでも成り立つ。そうしたツリーで下限を外していたコードは、もう動きえないので、その単体テストとともに除く。そのコードは、apply が最初の書き込みの前に、宣言したテーブルごとにカタログから読む印だった。
- 「データベースは、外部テーブルへのトランザクションの書き込みを数えない。そのため、apply が外部テーブルで計画により削除や更新をする行は、どの数にも入らない」：場面はない。計画は外部テーブルの行を削除も更新もしない。
- 「上限はその行を含んだままなので、その数だけ緩い。そのツリーについて、apply が出力に足すものはない」：場面はない。そうした行の分だけ緩い範囲もない。
- 「外部テーブルへの書き込み。`postgres_fdw` のテーブルがその例で、データベースはその書き込みを数えない」：場面は残る。外部テーブルに書く apply のトリガーがそうであり、宣言したパーティションのツリーにある外部テーブルのパーティションに書くときも同じである。apply はトリガーがそこに書いたものをコミットし、どの数もそれを見ない。
- 「宣言したテーブルが外部テーブルをパーティションとして持つツリーでは、外部テーブルのパーティションでの計画を超える削除や更新は見えない」：書かれたとおりの場面はない。外部テーブルのパーティションについては、上の文のとおり、トリガーがそこでする書き込みに当てはまる。
- 「ツリーの `TRUNCATE` やキーの変更で、計画の削除や更新の対象の行が取られても、見えない」：これも、書かれたとおりの場面はない。
- 「ツリーのローカルのパーティションでの計画を超える削除や更新は、外部テーブルのパーティションで計画が削除や更新をする行の数を超えたときだけ、apply を止める。範囲はその数を含み、データベースはそれを数えないからである」：場面はない。その数は 0 である。宣言したパーティションのツリーで、ほかのローカルのパーティションに計画を超える削除や更新があれば、apply は止まる。
- ADR-0039 を細かくする箇所の「外部テーブルをパーティションとして持つツリーに下限はない。そのため、その決まりが止めていた、外部テーブルのパーティションの行の削除は、先へ進む」：場面はない。そうした行を削除する計画はない。
- ADR-0080 との違いを挙げる箇所の「前者は今のままである。ただし、外部テーブルをパーティションとして持つツリーでは、下限が成り立たない」：場面はない。削除の外部キーの下限は、どのツリーでも成り立つ。
- 「良い点：外部テーブルであるパーティションの行を更新する apply は、今までどおりコミットする。下限があれば止まっていた」：場面はない。そうした apply は、今は計画で止まる。
- 「悪い点：外部テーブルをパーティションとして持つツリーに、下限はない。外部テーブルのパーティションで起こることは、どの数にも入らない」：下限については場面はない。外部テーブルのパーティションで起こることがどの数にも入らないことは、トリガーの書き込みについて今も成り立つ。
- 「上限は、計画がそこで書く行の数だけ緩い。外部テーブルのパーティションの行を削除する apply は、以前は止まったが、今はコミットする」：範囲と削除に場面はない。
- 「`TestApplyThroughAForeignPartitionCommand` は、外部テーブルのパーティションの行の更新、削除、挿入を確かめる。…これはコミットする」：このテストは今成り立つことを確かめる。下の確認の方法のとおりである。

これは ADR-0080 を細かくする。

- 「削除の外部キーがしなければならない削除と更新の下限は、今のままである（ADR-0039）。ただし、外部テーブルをパーティションとして持つ木では、下限が効かない（ADR-0084）」：この例外に場面はない。宣言したテーブルは外部テーブルを持たず、外部キーは外部テーブルに着かない。そのため、削除も外部テーブルのパーティションに着かない。
- 保証の外の「外部テーブルへの書き込み。データベースはそれを数えない。外部テーブルが宣言したテーブルのパーティションであるときも同じである」：外部テーブルへの書き込みには、トリガーによるものなど、今も場面がある。宣言したテーブルのパーティションである外部テーブルには、場面がない。残る似た場面は、宣言したパーティションのツリーの中にある外部テーブルのパーティションである。
- ほかのセッションでの処理についての文は、同じデータベースを指す外部テーブルへの文を例に挙げるが、ツリーについては述べない。そのため、今のままである。

### 結果

- 良い点：計画は、このようなキーで宣言した1つの行を保存されている2つの行と照合しない。apply は、宣言した1つの行を保存されている2つの行に書かない。
- 良い点：エラーは、主キーを使わない理由と、主キーかほかのキーで行を照合できるようにする手順を伝える。キーを持てないテーブルについては、代わりに何を宣言するかを伝える。
- 良い点：このようなテーブルも書き出せ、注記は計画に要るものを伝える。
- 良い点：apply が書くどのツリーの数も下限を保ち、外部テーブルのパーティションのための例外のコードはなくなる。
- 悪い点：このような主キーしかキーを持たないテーブルは、インデックスが有効になるまで計画できない。利用者は、各パーティションにインデックスを与えてアタッチするか、`ONLY` を付けずにキーを加え直す。あるいは、行を照合できる一意キーをテーブルに与えて `key` で挙げる。キーの値が同じ2つの行をテーブルが持つあいだは、主キーのための2つの手順はどちらも失敗する。そのため、利用者は先に行を一意にする。
- 悪い点：このようなテーブルの計画は、以前は通ったが、今は失敗する。キーの値が同じ2つの行をテーブルが持たないときも同じである。
- 悪い点：外部テーブルのパーティションを持つツリーは、以前は `ALTER TABLE ONLY` が与えた主キーで、全体として計画し適用できたが、今はできない。利用者は、外部テーブルでなく外部テーブルを持ちもしないパーティションを、それぞれ独自のキーとともに、その代わりに宣言する。そのとき、外部テーブルのパーティションの行は、保存されている場所で、外部テーブルが読むテーブルの行としてしか宣言できない。それができるのも、そのデータベースに接続できる実行だけである。
- 悪い点：助言が長い。主キーのための2つの手順と、一意キーに要ることのすべてを挙げるからである。

### 確認の方法

- `make check-all` の、PostgreSQL 15 から 18 に対する結合テスト：
  - `internal/postgres` の `TestDescribePrimaryKeyWhoseIndexIsNotValid` は、カタログから読むキーを固定する。除かれる主キーについては、その理由・手順を固定する。対象は、パーティションを持つパーティションテーブル、デタッチでパーティションがなくなったもの、パーティションテーブルでないテーブル、一意キーがほかにあるテーブルである。キーを保つものとしては、独自のキーを持つパーティション、インデックスがアタッチ済みのパーティションテーブル、`DEFERRABLE` の主キーを固定する。アタッチ済みのものには、`ALTER TABLE ONLY` のあとでアタッチしたものも含む。`ONLY` を付けずにキーを加え直したパーティションテーブルも、キーを保つ。インデックスのないパーティションがキーを持たないことも固定する。外部テーブルを持つツリーも対象にし、読み込みはそれをツリーから見分ける。ツリーは、`ONLY` が与えた主キーを持つもの、`ON ONLY` の一意インデックスを持つもの、キーを持たないものである。ローカルのパーティションがあるものも、ないものもある。その一番上のテーブルと、外部テーブルを持つパーティションテーブルはキーを持てず、ほかのパーティションはキーを保つ。外部テーブルのパーティションがデタッチ待ちのテーブルは、キーを保つ。背景で挙げた PostgreSQL の振る舞いも、文を実行したあとにカタログから読むキーか、文が拒まれることで、1つずつ固定する。
  - `cmd/kortopi` の `TestPrimaryKeyWhoseIndexIsNotValidCommand` は、計画と apply の出力の全体を比べ、保存されている行を検査する。対象は、issue 218、主キーを挙げる `key`、一意キーがほかにあるテーブル（`key` のあるときとないとき）である。デタッチでパーティションがなくなったテーブル（助言の手順の前と後）、パーティションのインデックスがアタッチ済みの主キー、独自のキーを持つパーティションも対象にする。`TestExportPrimaryKeyWhoseIndexIsNotValid` は、issue 218 とパーティションのないテーブルについて、書き出しの注記と行の順を固定する。
  - `cmd/kortopi` の `TestApplyThroughAForeignPartitionCommand` は、外部テーブルのパーティションを持つツリーで次を固定する。外部テーブルのパーティションには、キーの値が同じ2つの行がある。パーティションテーブルの計画・apply・書き出しは、4つの場合に固定する。`ONLY` で与えた主キーを持つとき、代わりに `ON ONLY` の一意インデックスを持つとき、キーを持たないとき、`kortopi.toml` に `key` があるときである。外部テーブルだけを持つパーティションテーブルの計画・apply・書き出しも固定する。計画と apply は、どの書き込みよりも前に止まる。書き出しは注記を出す。ただし、`key` のある書き出しはそのキーで行を並べ、注記を出さない。宣言した外部テーブルのパーティションの計画は拒まれる。ローカルのパーティションと、ローカルのパーティションだけを持つパーティションテーブルの挿入・更新・削除は、コミットする。ほかのローカルのパーティションでの計画を超える削除と更新は、止まる。トリガーが外部テーブルのパーティションでする更新は、どの数にも入らずにコミットする。
- 単体テスト：`internal/plan` の `TestBuildErrors` は計画のエラーを固定する。キーを持てないテーブルのエラーも、キーがあるときとないとき、`key` があるときについて含む。`internal/export` の `TestRun` は書き出しの注記を固定する。

## 選択肢の長所と短所

### 有効でない一意インデックスと同じように、キーにしない

- 良い点：1つの決まりが、主キーを含むすべてのキーのインデックスに当てはまる。
- 良い点：計画のあとでほかのセッションが何を書いても、2つの行を区別して保たないインデックスに照合が頼ることはない。
- 悪い点：今は行が一意でも、このような主キーしかキーを持たないテーブルは計画できない。

### キーにして、1つのキーに保存されている行を2つ見つけた計画を拒む

- 良い点：保存されている行が一意なテーブルは計画できる。
- 悪い点：検査は、計画が読んだ行にしか当てはまらない。インデックスは2つの行を区別して保たないので、apply が書く前に、ほかのセッションが同じキーの2つめの行を挿入できる。そのとき apply は、宣言した1つの行を両方に書くか、数の検査で止まる。
- 悪い点：ADR-0023 が一意インデックスについて定める決まりに、主キーだけの例外を作る。

### 外部テーブルのパーティションを持つツリーを除外する

- 良い点：外部テーブルのパーティションを持つツリーを、これまでどおり全体として計画し適用できる。ADR-0084 も場面を保つ。
- 悪い点：そこでは誤りが残る。apply は、宣言した1つの行を外部テーブルのパーティションの2つの行に書き、終了コード 0 でコミットする。
- 悪い点：ほかに誤りを見るものがない。データベースは外部テーブルへの書き込みを数えないので、ADR-0084 の数はそれを通す。
- 悪い点：そうしたキーのインデックスは有効にならないので、除外は、手順が取られるまでではなく、いつまでも続く。

### そのままにする

- 良い点：何も変わらない。
- 悪い点：apply は、宣言した1つの行を保存されている2つの行に書き、コミットし続ける。

## 補足

- [ALTER TABLE](https://www.postgresql.org/docs/current/sql-altertable.html)、[ALTER INDEX](https://www.postgresql.org/docs/current/sql-alterindex.html)：`ONLY` と `ATTACH PARTITION` について
- [パーティションの保守](https://www.postgresql.org/docs/current/ddl-partitioning.html#DDL-PARTITIONING-DECLARATIVE-MAINTENANCE)：`ON ONLY` が作り、パーティションがアタッチされるインデックスについて
- [pg_index](https://www.postgresql.org/docs/current/catalog-pg-index.html)：`indisvalid` について
- 利用者のためのリファレンス：[docs/reference/declaration.ja.md](../reference/declaration.ja.md#行を照合できないキー)、[docs/reference/export.ja.md](../reference/export.ja.md#主キーのないテーブル)、[docs/reference/apply.ja.md](../reference/apply.ja.md#分かっている制限)

<!-- i18n-source: ADR-0085-refuse-a-primary-key-whose-index-is-not-valid-as-a-match-key.md sha256:25cd86d8aae813492476fed692115d390811d212ffc84f659a45b35d7942e0cd -->
