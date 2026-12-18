---
status: accepted
date: 2026-12-19
---

# ADR-0086: apply の挿入の直前に、テーブルの照合キーを確かめる

## 背景と課題

apply は、宣言した各テーブルのキーをスナップショットのカタログから読む。そのとき、apply はまだテーブルにロックを持たない（ADR-0024、ADR-0047）。
挿入は、スナップショットにキーがない宣言した行を選び、それを書く。
そうしたキーの行を、スナップショットのあとで別のトランザクションがコミットすると、挿入は照合キーの一意インデックスで失敗する。apply は何も書かない。
これが成り立つのは、そのインデックスがあるあいだである。

issue 226 は、インデックスがない場合を報告する。PostgreSQL 15 から 18 で次のとおりである。

```sql
CREATE TABLE app.labels (code text PRIMARY KEY, name text);
INSERT INTO app.labels VALUES ('a', 'Alpha');
```

宣言は、行 `a,Alpha` と `b,Beta` を持つ。
ほかのセッションが、開いたトランザクションで `app.labels` にロックを取る。
apply が始まり、スナップショットを取り、テーブルのキーを読み、テーブルを最初に読むところでロックを待つ。
そのセッションは、続いて主キーを削除し、行 `('b', 'Other')` を挿入してコミットする。
apply は、挿入する行が1つの計画を出し、`b,Beta` を挿入する。そして、終了コード 0 と `Applied: 1 inserted, 0 updated, 0 deleted.` でコミットする。
テーブルはコード `b` の行を2つ持ち、次の計画はキーのないテーブルで止まる。

apply のどの確認も、これを見ない。

- ADR-0047 の確認は、テーブルのストレージを比べる。キーの削除は、ストレージをそのまま残す。
- ADR-0048 の確認は、削除が着くテーブルのキーを比べる。それをするのは削除する apply だけであり、比べるのは削除のあとである。削除は挿入のあとに来る。
- コミット前の比較（ADR-0042）は、スナップショットの照合キーで比べ、宣言した行をそこに見つける。

apply は、テーブルを一度読むと、終わるまでそのテーブルに `ACCESS SHARE` を持つ。`ALTER TABLE ... DROP CONSTRAINT` と `DROP INDEX` は、そのロックを待つ。
そのため、キーがなくなりうるのは、キーを読んでからテーブルを最初に読むまでのあいだである。
制約に属さない一意インデックスの `DROP INDEX CONCURRENTLY` は、もっと弱いロックを取る。インデックスを有効でないものにしてコミットし、それから apply を待つ。そのため、最初の読み込みのあとでも働く。
待つあいだも、インデックスはまだある。PostgreSQL は、それでキーの同じ2つ目の行を拒み続ける。

PostgreSQL 15 から 18 は、次のように振る舞う。この記録のテストがそれを確かめる。

- `INSERT ... ON CONFLICT (<列>) DO NOTHING` は、競合の判定に一意インデックスを使う。ただし、有効で部分インデックスでなく、式を含まないものに限る。キーの列も、ちょうどそれらの列でなければならないが、順は問わない。そのようなインデックスがなければ、`there is no unique or exclusion constraint matching the ON CONFLICT specification`（SQLSTATE `42P10`）で失敗する。`INCLUDE` に列を足したインデックス、`NULLS NOT DISTINCT` のもの、`DEFERRABLE` のものは使える。
- プランナーは、文がテーブルにロックを取ると、最新のカタログを読む。スナップショットのあとでほかのセッションが削除したキーは、その文にとってはない。一方、トランザクションでのカタログの問い合わせは、まだそのキーを示す。
- `ANALYZE` のない `EXPLAIN` は、文の実行計画を立てて権限を検査し、ロックを取るが、何も実行しない。行を書かず、トリガーを発火させない。挿入では、そのロックは挿入のロックである `ROW EXCLUSIVE` である。競合の判定に使う列には、`SELECT` が要る。
- PostgreSQL 18 では、`WITHOUT OVERLAPS` のキーのインデックスは一意で、排他制約のインデックスでもある（`pg_index.indisexclusion`）。それに対して `ON CONFLICT (<その列>)` は `42P10` で失敗する。
- `ON CONFLICT` は、`ON UPDATE` のルールを持つテーブルでは、ルールの状態を問わず拒まれる。そのメッセージは `INSERT with ON CONFLICT clause cannot be used with table that has INSERT or UPDATE rules` である。`user_catalog_table` がロジカルデコーディングのカタログテーブルとするテーブルでも拒まれる。そのメッセージは `ON CONFLICT is not supported on table ... used as a catalog table` である（どちらも `0A000`）。無効な `ON INSERT` のルールと、レプリカでだけ発火する `ON INSERT` のルールは、それを拒まない。

スナップショットのあとでキーが変わったとき、テーブルが持つキーの行をもう1つ挿入が書くことを、apply はどう防ぐか。

## 判断の基準

- apply は計画が示す行を書き、それ以外を書かない。失敗した apply は何も変えない（ADR-0026、ADR-0080）。
- 照合は、宣言した各行を、保存されている行の多くとも1つと組にする（ADR-0012）。
- 新しい権限も、データベースの中の独自のオブジェクトも要らない（ADR-0010）。apply がロックを取る順も今のままである。
- SQL としての計画は、apply が書くもののスクリプトのままである（ADR-0029）。
- エラーは働いた原因を挙げ、役に立ちうる助言をする（ADR-0082、ADR-0083）。
- 確認の費用は挿入に比べて小さく、挿入する行のない apply には何もかからない。

## 検討した選択肢

- 各挿入の直前に、照合キーで競合を判定する挿入の実行計画を `EXPLAIN` で立て、PostgreSQL がそのインデックスを見つけなければ止まる
- スナップショットの前に、宣言したテーブルをロックする
- スナップショットのキーのインデックスがまだあるかを、その OID で確かめる
- 挿入の前に、2つ目の接続でテーブルのキーを読み直す
- `ON CONFLICT (<キー>) DO NOTHING` を挿入そのものに書く

## 決定

採用：「各挿入の直前に、照合キーで競合を判定する挿入の実行計画を `EXPLAIN` で立て、PostgreSQL がそのインデックスを見つけなければ止まる」。そうすると、PostgreSQL が、まさにその文についてその問いに答える。答えは、挿入が使うカタログから、同じ往復の中で来る。ロックと権限は挿入のものであり、何も書かない。

決まりは次のとおりである。

apply が実行するもの：

- 挿入する行がある各挿入の前に、apply は `EXPLAIN` を実行する。対象は、挿入の文の後ろに `ON CONFLICT (<照合キーの列>) DO NOTHING` を付けたものである。実行するのは、挿入のバッチの中の挿入の直前であり、設定も挿入と同じである。その文は apply が書く文そのものであり、選んだ行の一時テーブルと `on_insert` の値の一時テーブルも同じである。
- `42P10` で失敗すると、apply は挿入の前に止まる。エラーは、テーブル、キーの列、起きたことを挙げる。
- 確認のほかのエラーは、挿入も出会うエラーである。`lock_timeout` で終わるロックの待ち、取り消し、権限の不足がその例である。これらは挿入のエラーとして、挿入が今受けるのと同じ助言とともに伝える。
- PostgreSQL が `ON CONFLICT` を拒むテーブルは、スナップショットが示すとおりに見て、確認しない。1つは、状態を問わず `ON UPDATE` のルールを持つテーブルである。ADR-0038 がそれを通すのは、ルールが無効なとき、レプリカでだけ発火するとき、モード `insert` のテーブルのものであるときである。もう1つは、`user_catalog_table` を持つテーブルである。その挿入は以前と同じく動く。
- スナップショットで見たインデックスが排他制約のインデックスでもある照合キーも、確認しない。`WITHOUT OVERLAPS` のキーのインデックスがその例である。PostgreSQL はそうしたインデックスを競合の判定に使わないので、確認はそのテーブルへの挿入をどれも止めてしまう。確認するかどうかは、テーブルだけでは決まらず、比較が使うキーで決まる。そのキーは、主キーか、`key` で挙げたキーである。その挿入は以前と同じく動く。

止めるものと止めないもの：

- なくなったキーで、apply は止まる。ほかのセッションが部分一意インデックスや列の多い一意インデックスに置き換えたキーや、インデックスなしにしたキーでも止まる。有効でないインデックスでも止まり、`DROP INDEX CONCURRENTLY` が削除を始めたものがその例である。
- 同じ列の一意インデックスは、名前が違っても止めない。主キーと `UNIQUE` 制約の一方を他方に置き換えた場合も同じである。そのとき挿入は、テーブルが持つキーの行で以前と同じく失敗し、そのインデックスを挙げる。
- 確認の対象で、スナップショットが示すとおりのキーは通る。`DEFERRABLE` の主キー、複数の列のキー、`key` で挙げた一意キー、パーティションテーブル、宣言したパーティションも通る。

エラー：

- ほかのセッションがキーを変えたとき：

  ```text
  kortopi: insert into table app.labels: the table has no valid unique index on the columns of its match key ("code") any more: another session dropped or replaced its primary key after the apply began, which the catalogs that the apply read still show, so nothing would keep the insert from writing a row with the key of a row that the table holds: run the apply again, and make schema changes before a run of kortopi, not during one
  kortopi: nothing was changed
  ```

  照合キーが主キーでないときは、`unique key` と言う。
- apply のトランザクション自身がキーを変えたとき。それより前の書き込みのトリガーや、apply の一時テーブルのイベントトリガーがそうしうる。これをほかのセッションと見分けるため（ADR-0082）、apply は、そのようなインデックスをテーブルが持つかをトランザクションの中で読む。読むのは、挿入を準備する文の最後であり、同じバッチの中である。この読み取りは、スナップショットとトランザクションの変更を見る。そこでも見つからなければ、エラーはトランザクションを挙げ、どこを探すかを言う。次の apply も同じ変更に出会うからである。

  ```text
  kortopi: insert into table app.labels: the table has no valid unique index on the columns of its match key ("code") any more: a trigger, a rule, or an event trigger dropped or replaced its primary key while the apply ran, so nothing would keep the insert from writing a row with the key of a row that the table holds: find what drops or replaces the primary key of table app.labels, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
  kortopi: nothing was changed
  ```

  コミットまで遅らせた制約トリガーは、最後の書き込みのあとに動く（ADR-0084）。そのため、原因には挙げない。
- コードでは、このエラーは DB ごとの部品のパッケージの独自の型であり、PostgreSQL のエラーを包む。`ErrConflict` ではない。

費用：

- 各挿入のバッチに、カタログの読み取りと挿入の実行計画の2つの文が増える。往復は増えない。挿入する行のない apply は、どちらも実行しない。
- 挿入と計画のもののほかに権限は要らない。競合の判定にはキーの列への `SELECT` が要るが、計画がすでにその列を読んでいる。
- 新しいロックも、ロックの新しい順もない。確認は、挿入の直前に挿入のロックを取る。そのロックの待ちは確認で起き、同じエラーで終わる。

確認が扱わないもの：

- 上のとおり確認しないテーブルの挿入と、インデックスが排他制約のインデックスである照合キーによる挿入。そこでは、apply が始まったあとにほかのセッションがキーを削除するか置き換えると、テーブルが持つキーの行を挿入がまだ書きうる。
- 確認のあとのキーの変更。挿入は、同じバッチの中で確認の直後に動く。確認が取るロックは apply が終わるまで続き、キーの変更を締め出す。例外は `DROP INDEX CONCURRENTLY` であり、これはそのあと apply を待つ。そのあいだも、インデックスはテーブルが持つキーの行を拒む。
- 更新と削除。これらにこの確認は要らない。どちらもスナップショットが示す行に働き、その行はキーで一意である。スナップショットのあとにほかのセッションが足した行は見ない。
- 何も書かない計画と、何も確かめない SQL としての計画（ADR-0029）。
- キーを区別して保つが、PostgreSQL が競合の判定に使わない一意インデックス。キーより列の少ないものと、`DROP INDEX CONCURRENTLY` が待つあいだ有効でないとしたインデックスである。重複を書きえないのに、apply はそこで止まる。もう一度実行すると、そのときテーブルが持つキーで計画する。
- スナップショットのあとで、ほかのセッションが `ON UPDATE` のルールか `user_catalog_table` を足すと、確認は `0A000` で失敗する。それは挿入のエラーとして伝わり、`ON CONFLICT` についての PostgreSQL のメッセージを含む。挿入は `ON CONFLICT` を持たない。
- 計画が読んだあとで、ほかのセッションがキーの列への権限を取り消すと、確認は `42501` で失敗する。それは挿入のエラーとして伝わる。

この記録は、ADR-0080 の範囲を変えない。
確認は、apply のトリガーではなく、ほかのセッションがする変更のために加える。
apply のトランザクション自身がキーを削除するか置き換えたときも、確認は apply を止め、トランザクションを挙げる。これは、ADR-0080 が保証の外に置くものの一部を ADR-0048 の確認が止めるのと同じであり、保証の一部ではない。
トリガーによる定義の変更は、保証の外のままである。確認しない照合キーの変更と、挿入のあとのキーの変更も同じである。

この記録は ADR-0047 を次のように詳しくする。

- 「ストレージを変えない変更は、確認には見えない。」ADR-0047 の確認については、今もそのとおりである。挿入する行のあるテーブルの照合キーの削除や置き換えは、ストレージをそのまま残す。それをこの記録の確認が、そのテーブルの挿入の前に見る。以前は、挿入がキーの同じ2つ目の行をコミットしていた。

### 結果

- 良い点：apply が待つあいだにほかのセッションがキーを削除するか置き換えても、テーブルが持つキーの行を apply がもう1つコミットすることはない。エラーは、起きたことと、apply をもう一度実行することを伝える。
- 良い点：問いには、挿入が動くときの規則で PostgreSQL が答える。そのため確認は、次のものでも同じく成り立ち、テストがそれを示す。パーティションテーブル・宣言したパーティション・`INCLUDE`・`NULLS NOT DISTINCT`・`DEFERRABLE` のキーである。
- 良い点：挿入のもののほかに、権限もロックも往復も要らない。挿入する行のない apply には何もかからない。
- 良い点：apply のトランザクションがキーを変えたときは、そうと挙げ、それを見つける助言をする。
- 悪い点：`ON UPDATE` のルールか `user_catalog_table` を持つテーブルは確認せず、この欠陥が残る。
- 悪い点：`WITHOUT OVERLAPS` のキーのように、インデックスが排他制約のインデックスである照合キーは確認せず、この欠陥が残る。
- 悪い点：PostgreSQL が競合の判定に使わない一意インデックスがキーを区別して保つ場合にも、確認は apply を止める。
- 悪い点：apply の実行中にほかのセッションが `ON UPDATE` のルールか `user_catalog_table` を足すと、挿入のエラーが `ON CONFLICT` についての PostgreSQL のメッセージを含む。挿入は `ON CONFLICT` を持たない。

### 確認の方法

- `make check-all` の、PostgreSQL 15 から 18 に対する `internal/postgres` の結合テスト：
  - `TestInsertAfterTheMatchKeyChanged` は、キーを読んでからテーブルを最初に読むまでのあいだに、ほかの接続からキーを変える。対象は、削除した主キーと、部分一意インデックス・列の多い一意インデックス・同じ列の一意インデックスに置き換えた主キーである。有効でなくしたインデックスと、削除した複数の列のキーも対象にする。`key` で挙げて削除した一意キーと、宣言したパーティションの上のパーティションテーブルの削除した主キーも対象にする。無効な `ON INSERT` のルールを持つテーブルも対象にする。どれもエラーで止まり、テーブルはほかのセッションが残したものを保つ。ただし、同じ列の一意インデックスでは、挿入が以前と同じく重複したキーで失敗する。通る場合も固定する。変わらないキー・`DEFERRABLE` の主キー・`INCLUDE` のある主キー・複数の列のキーである。`key` で挙げた一意キーと、`NULLS NOT DISTINCT` の一意キーも通る。前者のテーブルでは、文ごとのトリガーが1回だけ発火する。パーティションテーブルと宣言したパーティションも通る。確認しないテーブルも通り、それは無効な `ON UPDATE` のルール、モード `insert` での `ON UPDATE` のルール、`user_catalog_table` を持つものである。PostgreSQL 18 では、確認しない `WITHOUT OVERLAPS` のキーで、行を挿入してコミットする。
  - `TestInsertAfterTheTransactionChangedTheMatchKey` は、apply のトランザクションの中で主キーを削除する。削除するのは、apply の一時テーブルが発火させるイベントトリガーである。トランザクションを挙げるエラーを固定する。
  - `TestInsertAfterTheIndexOfTheMatchKeyBeganToDrop` は、テーブルを最初に読んだあとで、キーの一意インデックスの `DROP INDEX CONCURRENTLY` を始め、エラーを固定する。削除が待つあいだも、テーブルが持つキーの行をインデックスが拒むことを確かめる。
  - `TestInsertWaitsAtTheCheckOfTheMatchKey` は、挿入が要るロックを持ち、`--lock-timeout` で終わる挿入のエラーを固定する。確認がないときと同じエラーである。
- `cmd/kortopi` の `TestMatchKeyDroppedDuringAnApplyCommand` は、issue 226 の再現を各バージョンで動かす。ほかのセッションがテーブルをロックし、apply は最初の読み込みで待つ。そのセッションは主キーを削除し、宣言した行のキーの行を挿入してコミットする。apply は計画を出し、終了コード 1 とエラーで終わる。テーブルはそのセッションの行を保ち、次の apply はキーのないテーブルで止まる。確認がなければ、同じテストは issue のとおりに終わる。`TestMatchKeyDroppedByTheTransactionOfAnApplyCommand` は、トランザクションを挙げるエラーの全体と、ロールバックが保つ行とキーを固定する。

## 選択肢の長所と短所

### 各挿入の直前に、照合キーで競合を判定する挿入の実行計画を `EXPLAIN` で立て、PostgreSQL がそのインデックスを見つけなければ止まる

- 良い点：答えは、挿入が動くときのカタログと規則から来る。テーブルとインデックスの種類を問わず、PostgreSQL と食い違いうるカタログの読み取りを kortopi はしない。
- 良い点：挿入のもののほかに、往復もロックも権限も要らない。
- 悪い点：PostgreSQL がそれを拒むテーブルと、競合の判定に使わないキーがあり、そこは確認しないままになる。
- 悪い点：まだあるが有効でないインデックスや、列の少ない一意インデックスでも止まる。それらは、キーを区別して保つ。

### スナップショットの前に、宣言したテーブルをロックする

- 良い点：apply の実行中に、ほかのセッションはキーを削除も置き換えもできない。
- 悪い点：`LOCK TABLE` には、テーブル全体への権限が要る。計画と apply には、宣言した列への権限しか要らない（ADR-0024、ADR-0026）。
- 悪い点：apply がロックを取る順が変わる。ADR-0024 と ADR-0047 にない待ちが、スナップショットの前に加わる。

### スナップショットのキーのインデックスがまだあるかを、その OID で確かめる

- 良い点：`pg_get_indexdef` のようなカタログの関数が、挿入のバッチの中で答える。
- 悪い点：あるが有効でないインデックスを見逃す。`DROP INDEX CONCURRENTLY` が削除を始めたものがその例である。
- 悪い点：`REINDEX CONCURRENTLY` がインデックスを新しい OID のものに置き換えると止まる。そのインデックスは、以前と同じくキーを区別して保つ。

### 挿入の前に、2つ目の接続でテーブルのキーを読み直す

- 良い点：ADR-0048 が削除のあとでするように、最新のカタログを読む。
- 悪い点：挿入する apply がどれも、2つ目の接続を開くことになる。ADR-0048 のすべての決まりがその接続にも及び、コネクションプーラーの後ろでもそうである。
- 悪い点：kortopi は独自の問い合わせでキーを読むことになり、それは PostgreSQL が競合の判定に使うものと食い違いうる。

### `ON CONFLICT (<キー>) DO NOTHING` を挿入そのものに書く

- 良い点：キーが何であれ、テーブルが持つキーの行は書かれない。
- 悪い点：SQL としての計画が変わる。重複したキーで apply が止まる場合も、スクリプトは止まらなくなる。
- 悪い点：スナップショットのあとで別のトランザクションが挿入した行は、エラーなしに飛ばされる。今は、apply が失敗してもう一度実行するよう求める。飛ばしたことが何を意味するかは、書き込みの行数の確認が決めることになる。
- 悪い点：PostgreSQL は同じテーブルでそれを拒むので、そこでは挿入が失敗する。

## 補足

- [INSERT](https://www.postgresql.org/docs/current/sql-insert.html)：`ON CONFLICT` と、競合の判定に使うインデックスについて
- [EXPLAIN](https://www.postgresql.org/docs/current/sql-explain.html)
- [DROP INDEX](https://www.postgresql.org/docs/current/sql-dropindex.html)：`CONCURRENTLY` について
- 利用者のためのリファレンス：[docs/reference/apply.ja.md](../reference/apply.ja.md#ほかのセッションが削除するか置き換えた照合キー)

<!-- i18n-source: ADR-0086-check-the-match-key-of-a-table-right-before-the-insert-of-an-apply.md sha256:bda05abb377ef732800664547c9816bc8b56defa19680a5e868a29ec170001cd -->
