---
status: accepted
date: 2026-12-04
---

# ADR-0063: 削除が着きうるリレーションをトランザクションが変えるかロックする apply を止める

## 背景と課題

行を削除する apply は、削除のあと、コミットの前に、トランザクションがしたことを確かめる。削除が着くテーブルのスキーマを最新のカタログと比べ（ADR-0048）、トランザクションの数をリレーションごとに読む。パーティションのツリーは、それぞれ全体で数える（ADR-0039・ADR-0053）。
2つの報告は、削除のトリガーが、そのどちらからも見えないところで何をしうるかを示す。

1つ目では、モード `sync` の宣言したパーティション `app.orders_eu` が行を失い、その削除のトリガーが、同じツリーの別のパーティション `app.orders_us` を `DROP` する。

```sql
CREATE TABLE app.orders (id integer, region text, PRIMARY KEY (id, region)) PARTITION BY LIST (region);
CREATE TABLE app.orders_eu PARTITION OF app.orders FOR VALUES IN ('eu');
CREATE TABLE app.orders_us PARTITION OF app.orders FOR VALUES IN ('us');
CREATE FUNCTION app.drop_us() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  DROP TABLE app.orders_us;
  RETURN NULL;
END $$;
CREATE TRIGGER orders_eu_drop_us AFTER DELETE ON app.orders_eu FOR EACH STATEMENT EXECUTE FUNCTION app.drop_us();
```

apply は終了コード 0 でコミットし、`1 deleted` と伝える。`app.orders_us` の2行は、パーティションと一緒に消える。上限は計画の行だけを数えるので、`--max-delete 1` もこれを通す。
最初の削除の前にトランザクションが `app.orders_us` に書いていれば、同じトリガーは apply を止める。
ADR-0053 は、これを分かっている制限に挙げている。「最初の削除の前にトランザクションが書かなかったリレーションは、見落とす数を残さない」。
どちらの検査も、このパーティションを見ない。

- スキーマの比較が読むのは、たどったテーブルとその下のパーティションである。たどったテーブルとは、削除する行を持つテーブルか、たどる処理が出会った外部キーの参照元のテーブルである。宣言したパーティションの下には何もなく、その上のパーティションテーブルはたどったテーブルではない。そのため、`app.orders_us` は比較が読むテーブルに入らない。
- 数は `app.orders` のツリーを全体で数えるが、持つのは、`pg_stat_xact_user_tables` にトランザクションの数があるリレーションだけである。最初の削除のとき `app.orders_us` には数がなく、`DROP` は削除した行を数えない。しかも `DROP` のあとは、`pg_class` を結合する数の問い合わせが、そのリレーションをもう見つけない。そのため、何もそれを比べない。

2つ目では、削除のトリガーが、削除が着くテーブルの名前を変えるか、それを別のスキーマへ移す。
`app.orders` が宣言したテーブル `app.plans` への外部キーの参照元で、削除がその行に着かない場合、apply は終了コード 0 でコミットし、コミットは名前の変更を残す。そのあと `app.orders` という名前のテーブルはない。これは `DROP` のあとと同じだが、`DROP` なら apply は止まる。
スキーマの比較も数もテーブルを OID で識別し、名前の変更と移動は OID を変えない。そのため、どちらもこれを見ない。
宣言したテーブル `app.plans` 自身の場合は、コミット前の比較（ADR-0042）がテーブルを名前で読み、`relation "app.plans" does not exist` で失敗する。このエラーは、名前の変更もトリガーも挙げない。

PostgreSQL 18 でのレビューが示したとおり、削除のトリガーは、どちらの検査にも見えないほかのやり方でも、そうしたリレーションを変えられる。

- `app.orders_us` の `TRUNCATE` は `1 deleted` でコミットし、2行は消える。トランザクションが書かなかったパーティションの数は0のままであり、`TRUNCATE` は削除した行を数えない。`app.orders` の外部キーの参照するプランについて、その削除のトリガーが `app.orders` を `TRUNCATE` する場合もコミットし、注文は消える。
- `ALTER TABLE app.orders DROP COLUMN note` と `ALTER COLUMN amount TYPE integer USING 0` はコミットする。列の変更が取り去るか書き換える値は、どの数にも表れない。
- トリガーがデタッチするパーティションは、名前も行も保つ。宣言したパーティションの隣では、apply はコミットする。行を持つテーブルをトリガーが `app.orders` のツリーにアタッチする場合もコミットし、その行は `app.orders` に現れる。コミットまで遅らせた制約トリガーが宣言したパーティション自身をデタッチすると、apply は `app.orders` の数のエラーで止まり、そのエラーはデタッチを挙げない。
- 削除が着かない宣言したテーブルの名前を削除のトリガーが変えるか、それを `DROP` すると、apply はコミット前の比較で止まり、エラーは `relation "app.regions" does not exist` である。
- スキーマ `app` の名前の変更は、そのスキーマのすべてのテーブルの名前を変える。名前だけで見ると、それぞれの移動に見える。

しかも、apply のトランザクションでカタログを2回読んでも、見えるのはそのスナップショットだけではない。
トランザクションが書く行は、その行の最新のバージョンを元にした新しいバージョンであり、最新のバージョンはスナップショットのあとにほかのセッションがコミットしたものでありうる。ほかのセッションが名前を変えたテーブルにトランザクションが `GRANT` すると、新しい名前が見え、スナップショットのバージョンも見えたまま残る。
ほかのセッションが行を置き換えたあと（`GRANT` がそうする）に、トランザクションがテーブルを `DROP` すると、スナップショットのバージョンは見えたまま残る。テーブルは消えているのに、スナップショットのカタログはまだそれを示す。
したがって、2回の読み取りの名前は、ほかのセッションの変更で違うことがあり、トランザクションの `DROP` のあとでも同じままのことがある。

apply のトランザクションは、削除が着きうるリレーションや宣言したテーブルに、`DROP`・名前の変更・移動のほか、数に表れない変更も加えうる。トランザクションがそれに書いていたかどうかによらず、apply は削除のあとでそうした変更をどう見つけ、ほかのセッションの変更とどう見分けるのか。

## 判断の基準

- apply は、出力が伝えない状態を決してコミットしない（ADR-0039）。どの計画も示さなかった行は消えず、削除が着くテーブルの名前も変わらない。
- 迷うときは、apply はコミットの前に止まる。トリガーが結果として何も変えない変更で止まるほうが、どの計画も示さなかった変更をコミットするより損が小さい。
- 安全策は、削除の波及がどれだけ深く広がっても、その全体を数える（ADR-0039）。パーティションのツリーは全体で数える（ADR-0053）。
- スナップショットのあとにほかのセッションがした変更は、引き続きほかのセッションの変更であり、エラーもそう伝える（ADR-0048）。apply のトランザクション自身がした変更は、そのとおりに挙げ、探すべきトリガーを伝える。apply がどちらか見分けられないときは、エラーはそのことを伝え、どちらも挙げない。
- 新しい権限も、データベースのオブジェクトも要らない（ADR-0010）。

## 検討した選択肢

- 削除が着きうるリレーションと宣言したテーブルを、カタログの行のバージョンとトランザクションの `ACCESS EXCLUSIVE` モードのロックとともに、最初の削除の前と削除のあとに読む
- 削除が着きうるリレーションの名前を、最初の削除の前と削除のあとに、apply のトランザクションで読む
- スキーマの比較をツリー全体と `allow_unplanned_changes` のテーブルに広げ、そこでテーブルの名前も比べる
- 最初の削除から、ツリーのすべてのリレーションを数え、数のないリレーションは0とする
- 分かっている制限を残し、削除のトリガーがそうしたリレーションを `DROP` せず、名前を変えず、移さないよう、リファレンスで伝える

## 決定

採用：「削除が着きうるリレーションと宣言したテーブルを、カタログの行のバージョンとトランザクションの `ACCESS EXCLUSIVE` モードのロックとともに、最初の削除の前と削除のあとに読む」。
トランザクションに見えるカタログの行は、2回の読み取りの間に、そのトランザクションが書いたところでしか変わらない。しかもトランザクションのロックは、削除の間にそれがリレーションを変えたかロックしたところを示す。`TRUNCATE` やテーブルの定義の変更のほとんどがそのロックを取り、行と数のどちらにも何も表れない場合でも示す。
これは、最後の決まりのとおり ADR-0048・ADR-0053 を細かくし、ADR-0048 の1文を正す。

決まりは次のとおりである。

この記録では、次のリレーションを集合と呼ぶ。

- たどったテーブル。削除する行を持つテーブルと、削除をたどる処理の最後の回が出会ったすべての外部キーの参照元のテーブルであり、どの段でも、どの動作でも含む（ADR-0048）。
- それぞれのパーティションのツリーのすべてのリレーション。ツリーの最上位のパーティションテーブルから、すべての段のパーティションまでである。削除が触れないパーティションも、最初の削除の前にトランザクションが書かなかったパーティションも含む。
- `allow_unplanned_changes` が挙げ、計画が見つけたすべてのテーブルとマテリアライズドビュー。そのすべての段のパーティションも含む。
- その実行のすべての宣言したテーブル。そのすべての段のパーティションも含む。コミット前の比較は、これらを名前で読む。

デタッチ待ちのパーティション（ADR-0064）は、カタログがまだそれを持つので、ここではそのツリーのリレーションである。ただし、PostgreSQL はその行をパーティションテーブルから外す。ADR-0064 の確認は、宣言したテーブルか削除をたどる処理が読むテーブルの下にそうしたパーティションがあると、最初の削除の前に実行を止める。しかし、この集合がそれらの隣に持つものでは止めない。1つは、それ自身がパーティションであるたどったテーブル（削除する行を持つ宣言したパーティションなど）のツリーにある別のパーティションである。もう1つは、宣言しておらず、たどってもいない `allow_unplanned_changes` のテーブルのパーティションである。この記録の読み取りは `inhdetachpending` によらず `pg_inherits` をたどり、そうしたパーティションを最初の削除の前と削除のあとで同じに見る。そのため、それだけでは何も止めない。トリガーは `CONCURRENTLY` のデタッチを始められない。それはトランザクションブロックの中では動かないからである。`ALTER TABLE ... DETACH PARTITION ... FINALIZE` でデタッチを終えるトリガーは `pg_inherits` の行を消し、apply はデタッチのときと同じく止まる。

読む時点：

- 最初の削除の前、挿入・更新・波及の2回目のたどる処理（ADR-0039）のあとに、apply は集合を自分のトランザクションで、`pg_inherits`・`pg_class`・`pg_namespace` から読む。読むのは、それぞれのリレーションの OID・スキーマ・名前、スキーマの OID、上のパーティションテーブルである。さらに、`pg_class` のリレーションの行と `pg_namespace` のスキーマの行のバージョンを、`ctid` と `xmin` で読む。`pg_locks` からは、トランザクションが `ACCESS EXCLUSIVE` モードのロックを持つリレーションとスキーマを読む。
- 削除のあと、コミットまで遅らせた制約が動いたあと（ADR-0048）に、apply は集合のリレーションを OID でもう一度読む。そのリレーションのパーティションのうち集合にないものと、トランザクションのロックも読む。この検査は、削除のあとの検査のうち最初に来る。スキーマの比較、行の検査、数より前である。
- どの読み取りも、どのロールも読めるカタログと `pg_locks` の問い合わせである。システムキャッシュを読む関数は2つある。1つは `pg_table_is_visible` であり、消えたリレーションには `NULL` を返す。もう1つは `pg_identify_object_as_address` であり、スナップショットに行が見えないスキーマかパーティションテーブルの名前を返す（どちらも後述）。apply はそのために何も作らない。

読み取りに見えるもの：

- どちらの読み取りも、apply のスナップショットと、そのトランザクションが書いたものを見る。スナップショットが示す行のバージョンを、ほかのセッションが消すことも加えることもできない。そのため、2回の読み取りに見えるカタログの行が違うのは、トランザクションが書いたところだけである。1回目に見えて2回目に見えない行のバージョンは、トランザクションが削除したか置き換えたものであり、片方の読み取りにだけ見える `pg_inherits` の行は、トランザクションが削除したか挿入したものである。
- トランザクションが書く行は、スナップショットにまったく見えない行、つまりスナップショットのあとにほかのセッションがコミットした行を指すことがある。トリガーが、ほかのセッションの作ったスキーマへ集合のリレーションを移す場合、そうしたスキーマのテーブルを集合のツリーにアタッチする場合、ほかのセッションの作ったパーティションテーブルに集合のリレーションをアタッチする場合である。読み取りはそうしたリレーションを残し、そのスキーマやパーティションテーブルの名前をシステムキャッシュから取る。システムキャッシュは、最新のカタログとトランザクションが書いたものを持つ。リレーションの上のパーティションテーブルは、パーティションテーブルの行ではなく、リレーション自身の行がパーティションだと示すこと（`relispartition`）を条件に読む。1回目の読み取りが行を見なかったスキーマには、2回目で比べるバージョンがなく、その行は保たれたものとして扱う。システムキャッシュはほかのセッションが付けた名前も示しうるので、そうしたスキーマの名前が2回の読み取りの間で違うとき、誰の変更かは、5つ目と6つ目の決まりにより、スキーマのロックだけで見分ける。
- ほかのセッションがスナップショットのあとに行を置き換え、そのあとトランザクションがそのバージョンを置き換えた場合、トランザクションにはその行の2つのバージョンが見える。スナップショットのバージョンと、自分のバージョンであり、後者はほかのセッションの変更を含む。読み取りは最新のものを取る。自分のバージョンの `xmax` は空であり、スナップショットのバージョンの `xmax` にはほかのセッションが入っている。次に、バージョンを書いたトランザクションである `xmin` の年齢で比べる。トランザクションのブロックが自分のバージョンをさらに置き換え、そのあとロールバックした場合のためである。
- したがって、1回目のバージョンが残ったままで名前の違うリレーションでは、その名前はほかのセッションから来たものでありうる。リレーションの名前の変更と移動は、そのリレーションに `ACCESS EXCLUSIVE` モードのロックを取り、スキーマの名前の変更はそのスキーマにそのロックを取る。そのため、そのロックなしに違う名前は、ほかのセッションが付けたものである。
- `pg_locks` はスナップショットを通さず、apply のバックエンドのロックを今のとおりに示す。kortopi は集合のリレーションに `ACCESS EXCLUSIVE` モードのロックを取らない。それらを読み書きするだけであり、取るのは `ACCESS SHARE`・`ROW SHARE`・`ROW EXCLUSIVE` である。kortopi の一時テーブルとアドバイザリロックは、集合のリレーションではない。PostgreSQL は、削除・外部キーの動作・`SET CONSTRAINTS` のどれにも、このモードのロックを取らない。apply の結合テストは、この決まりのもとで通る。したがって、最初の削除のときトランザクションが持っていなかったこのモードのロックは、削除の間にトリガー・ルール・コミットまで遅らせた制約トリガーが取ったものか、イベントトリガーが取ったものである。apply は削除ごとに、その行のための一時テーブルを `CREATE TEMPORARY TABLE ... AS` で作り、それが DDL のコマンドのイベントトリガーを動かす。エラーが挙げるのはトリガー・ルール・制約トリガーだけであり、イベントトリガーがリレーションをロックしたか変えた場合も同じである。これは分かっている制限である。`EXCEPTION` でロールバックするトリガーのブロックは、取ったロックを手放す。読み取りが取るのは apply のバックエンドのロックだけなので、apply のトリガーのためにほかのセッションが取るロックは見えない。これは後述の分かっている制限である。
- PostgreSQL 15〜18 で手作業で試したところ、それを実行するトランザクションでは次のとおりだった。`DROP TABLE`・`TRUNCATE`・`ALTER TABLE ... RENAME`・`SET SCHEMA` は、対象のリレーションに `ACCESS EXCLUSIVE` を取る。`DROP COLUMN`・`ALTER COLUMN ... TYPE`・モードを付けない `LOCK TABLE` と、`CONCURRENTLY` のない `REFRESH MATERIALIZED VIEW` も同じである。`DROP` するか空にするパーティションテーブルでは、そのすべてのパーティションにも取る。パーティションの `DROP TABLE`・`DETACH PARTITION`・`CREATE TABLE ... PARTITION OF` は、パーティションテーブルにも取る。参照元のテーブルの `DROP TABLE` は、参照先のテーブルにも取る。`ATTACH PARTITION` が取るのはアタッチするテーブルであり、パーティションテーブルではない。`ALTER SCHEMA ... RENAME` はスキーマに取る。`CREATE INDEX` が取るのは新しいインデックスだけであり、`LOCK TABLE ... IN SHARE MODE`・`ANALYZE`・`GRANT`・`CREATE TRIGGER` は何も取らない。

apply を止めるものを、次の順に挙げる。それぞれのリレーションは、最初の削除の前の名前で挙げる。

1. トランザクションが `DROP` したリレーション。その行のバージョンの残っていない場合と、トランザクションの持つ `ACCESS EXCLUSIVE` モードのロック（`DROP` で取るもの）があってシステムキャッシュにも見つからない場合である。システムキャッシュは、最新のカタログとトランザクションが書いたものを持つ。トランザクションがそのロックを持つリレーションを、ほかのセッションは `DROP` できない。`DROP` したパーティションテーブルがパーティションを一緒に消すときは、ツリーのうち消えたリレーションで最も上のものを挙げる。たどったテーブルとその下のパーティションには、ADR-0053 が `DROP` したテーブルに与えるエラーを出す。

   ```text
   kortopi: table app.orders, whose schema decides what the deletions do, is gone from the transaction of the apply: a trigger, a rule, or a constraint trigger deferred to the commit dropped it while the apply ran, so nothing was written: find the trigger, the rule, or the constraint trigger that drops table app.orders, on that table or on another, and change it
   kortopi: nothing was changed
   ```

   集合のほかのリレーションには、ADR-0053 が、apply が数を読む `DROP` したリレーションに与えるエラーを、apply がそれを扱う理由を伝える句とともに出す。

   ```text
   kortopi: table app.orders_us, whose counts the apply reads after the deletions, is gone from the transaction of the apply: a trigger, a rule, or a constraint trigger deferred to the commit dropped it while the apply ran, so the apply cannot tell what the transaction did there, and nothing was written: find the trigger, the rule, or the constraint trigger that drops table app.orders_us, on that table or on another, and change it
   kortopi: nothing was changed
   ```

2. トランザクションが名前の変更・別のスキーマへの移動・デタッチ・別のパーティションテーブルへのアタッチをしたリレーションと、そのスキーマの名前を変えたリレーション。1回目の行のバージョンが消えたか、`pg_inherits` の行が増えたか減っている。エラーは変わったあとの名前を挙げ、トリガー・ルール・制約トリガーが何をしたかと、何を探すかを伝える。

   ```text
   kortopi: table app.orders, whose schema decides what the deletions do, is named app.orders_old in the transaction of the apply: a trigger, a rule, or a constraint trigger deferred to the commit renamed it while the apply ran, so nothing was written: find the trigger, the rule, or the constraint trigger that renames table app.orders, on that table or on another, and change it
   kortopi: nothing was changed
   ```

   移動では `moved it to another schema` と `moves table app.orders to another schema` になる。両方のときは `renamed it and moved it to another schema` と `renames table app.orders and moves it to another schema` になる。スキーマの名前の変更では `is named app2.orders` と `renamed schema app to app2` になる。探すものは `renames schema app, on a table of that schema or of another` になる。デタッチでは `is no longer a partition of table app.orders`・`detached it`・`detaches table app.orders_us from table app.orders` になる。アタッチは `is a partition of table app.orders in the transaction of the apply` と言う。そのあとに `which it was not before the first deletion` が続く。したことと探すものは `attached it` と `attaches table app.regions to table app.orders` になる。
   ほかのテーブルを継承するが、そのパーティションではないテーブルは、上にパーティションテーブルを持たない。そのため `ALTER TABLE ... NO INHERIT` は何もデタッチしない。それが取るロックは、4つ目の決まりで apply を止める。

3. 集合のリレーションのパーティションのうち、集合にないもの。1回目の読み取りは集合のすべてのリレーションから下へたどったので、そうしたパーティションは、そのあとトランザクションがアタッチしたか、パーティションとして作ったものである。集合のリレーションより上でツリーに入るリレーションは、別のパーティションテーブルを上に持つ集合のリレーションと一緒に入り、2つ目の決まりがそちらを先に挙げる。

   ```text
   kortopi: table app.orders_asia is a partition of table app.orders in the transaction of the apply, which it was not before the first deletion: a trigger, a rule, or a constraint trigger deferred to the commit attached it, or created it as a partition, while the apply ran, so the commit would keep a partition of table app.orders that no plan showed, and nothing was written: find the trigger, the rule, or the constraint trigger that attaches table app.orders_asia to table app.orders, or creates it, on that table or on another, and change it
   kortopi: nothing was changed
   ```

4. トランザクションが `ACCESS EXCLUSIVE` モードのロックを持ち、最初の削除のときには持っていなかったリレーションのうち、ここまでの決まりが挙げないもの。ただし、`allow_unplanned_changes` のリレーションは除く（後述）。このロックが示すのは、削除の間にトランザクションがそのリレーションを、数に表れないかもしれないやり方で変えたか、ロックしたことである。そのため、エラーは分かっていることだけを伝える。

   ```text
   kortopi: table app.orders_us, whose counts the apply reads after the deletions, is locked in ACCESS EXCLUSIVE mode by the transaction of the apply, which did not hold that lock before the first deletion: a trigger, a rule, or a constraint trigger deferred to the commit took it while the apply ran, as TRUNCATE, LOCK TABLE in its default mode, and many changes of the definition of a table do, so the apply cannot tell what the transaction did to the table, and nothing was written: find the trigger, the rule, or the constraint trigger that truncates, changes, or locks table app.orders_us, on that table or on another, and change it
   kortopi: nothing was changed
   ```

5. トランザクションが `ACCESS EXCLUSIVE` モードのロックを持つリレーションかスキーマのうち、名前は違うのに1回目のバージョンも残るもの。1回目のバージョンが残っているので、スナップショットのあとにほかのセッションが行を置き換えている。名前を変えたのはトランザクションかほかのセッションであり、エラーは apply がどちらか見分けられないと伝える。そのリレーションについては、ロックだけの決まりより先に来る。

   ```text
   kortopi: table app.orders_us, whose counts the apply reads after the deletions, is named app.orders_us_x in the transaction of the apply, which holds a lock in ACCESS EXCLUSIVE mode on it, and another session changed the table after the apply began, so the apply cannot tell whether a trigger, a rule, or a constraint trigger deferred to the commit or the other session renamed it, and nothing was written: run the apply again, and make schema changes before an apply, not while it runs; if it stops again, find the trigger, the rule, or the constraint trigger that renames table app.orders_us, on that table or on another, and change it
   kortopi: nothing was changed
   ```

   どちらも起こりうる。ほかのセッションが `GRANT` したあとにパーティションの名前を変えるトリガーも、ほかのセッションが名前を変えたパーティションを空にするトリガーも、同じ行と同じロックを残す。
   スキーマについて、エラーはロックを `which holds a lock in ACCESS EXCLUSIVE mode on its schema` と言う。ほかのセッションの変更は `another session changed the schema after the apply began`、名前の変更は `renamed schema app to app2` とエラーが言う。

6. 同じで、そのロックがないもの。スナップショットのあとにほかのセッションが名前を変え、そのあと `GRANT` のようにトランザクションがその行を書いたので、トランザクションにその名前が見えている。エラーは、ADR-0048 のエラーと同じく、ほかのセッションの変更のエラーである。

   ```text
   kortopi: another session changed the schema while the apply ran: it renamed table app.orders_us to app.orders_us_x after the apply began, which the plan does not show: the apply stops before its commit, and nothing was changed: run the apply again, and make schema changes before an apply, not while it runs
   kortopi: nothing was changed
   ```

   移動では `it moved table app.orders_us to schema archive`、スキーマの名前の変更では `it renamed schema app to app2` になる。

名前のあとの句は、apply がそのリレーションを扱う理由を伝える。たどったテーブルとその下のパーティションでは `whose schema decides what the deletions do` であり、比較がそのスキーマを読む。ほかの宣言したテーブルとその下のパーティションでは `whose rows the apply compares with the declaration after the deletions` である。集合のほかのリレーションでは `whose counts the apply reads after the deletions` である。エラーは、マテリアライズドビューを `table` でなく `materialized view` と呼ぶ。
1つの決まりに当たるリレーションがいくつもあるときは、スキーマと名前で最初のものを挙げる。
削除する行を持つ宣言したテーブルは、たどったテーブルである。そのため、その削除のトリガーがテーブルの名前を変えるか移すと、apply はここで止まる。名前でそれを見つけられないコミット前の比較より前である。削除が着かない宣言したテーブルの名前をトリガーが変えるか、それを `DROP` する場合も同じである。削除する行を持つ宣言したテーブルについて、同じ apply の先の削除のトリガーが名前の変更・別のスキーマへの移動・`DROP`・そのスキーマの名前の変更のどれかをすると、そのテーブルはこの検査まで来ない。apply は、それぞれのテーブルの削除する行を名前で選ぶので、そのテーブルから削除する前にそこで止まる。エラーは `relation "app.a" does not exist` のような PostgreSQL のエラーそのままであり、何も変わらない。
`--max-delete` は、このどれも変えない。上限によらず、この検査は apply を止める。

`allow_unplanned_changes` のリレーション：

- 4つ目の決まりは、これらを除く。そうしたリレーションがたどったテーブルや宣言したテーブルでもある場合も除く。テーブルやビューをそこに挙げるのはトリガーがそれを空にするかリフレッシュするためであり、`TRUNCATE` やリフレッシュのロックは、ほかの変更のロックと見分けられないからである。これらの数の決まりは今までどおりである（ADR-0053）。数は、削除とそのトリガーが削除・更新・挿入する行を見る。挙げたテーブルの `TRUNCATE` か、挙げたビューの `CONCURRENTLY` のない `REFRESH MATERIALIZED VIEW` が、数を最初の削除のときより下げれば、apply は数のエラーで止まる。下げなければ、今までどおり通る。最初の削除の前にトランザクションが書かなかった、挙げたテーブルの `TRUNCATE` がその例である。
- 数は、そうしたリレーションの定義の変更を見ない。挙げたテーブルの列を `DROP COLUMN` で消すか、その値を `ALTER COLUMN ... TYPE` で書き換える削除のトリガーがあっても、apply はコミットし、それについて何も伝えない。この記録の前と同じであり、これは分かっている制限である。
- ほかの決まりは、これらにも当たる。そうしたリレーションの `DROP`・名前の変更・移動・デタッチ・アタッチをするトリガーは、apply を止める。

コミットまで遅らせた制約トリガー：

- それらは、スキーマの比較の前に動くのと同じく（ADR-0048）、2回目の読み取りの前に動く。削除のものも、apply の挿入と更新のものも動く。そうしたトリガーがすることは、削除の間にトリガーがすることと同じように見つかる。
- `SET CONSTRAINTS ... DEFERRED` を実行し、そのあと、コミットまで遅らせた別の制約トリガーを持つテーブルに書く制約トリガーは、その別のトリガーをコミットに残す。それはすべての検査のあとに動くので、それがすることは見えない。これは分かっている制限である。PostgreSQL 15〜18 では、そうしたトリガーがコミットで `app.orders_us` を `DROP` しても、apply は終了コード 0 でコミットする。

まだ通るもの：

- 集合の外のリレーション。たどったテーブルのツリーの外にあり、`allow_unplanned_changes` が挙げず、宣言もしていないものであり、削除の記録がその例である。トリガーがそれに `DROP`・名前の変更・移動・空にすること・ほかの変更をしても、apply はコミットする。
- 集合のリレーションに `ACCESS EXCLUSIVE` モードのロックを取らず、その名前・スキーマ・パーティションを保つ変更は、この検査を通る。`CREATE INDEX`・`ANALYZE`・`GRANT`・弱いモードの `LOCK TABLE` は行を変えない。しかし、ほかのオブジェクトの変更は、リレーションにロックを取らずにその行の値を変えうる。リレーションの列が使う enum の `ALTER TYPE ... RENAME VALUE` は型だけをロックし、そのラベルを持つすべての行は新しいラベルを返すようになる。コミット前の比較は宣言したテーブルを同じ型で読むので、それも通り、apply はコミットする。トリガーがたどったテーブルに加えるトリガーや外部キー、トリガーが有効にするか無効にするトリガーも、そのロックを取らない。スキーマの比較（ADR-0048）は、比べるものについては apply を止める。ただし、そのエラーは変更をほかのセッションのものとして挙げる。トランザクションのしたことは、比較の2つ目の接続には見えないからである。トリガーが作ったトリガーなら、`it dropped or renamed trigger "noop" of table app.orders` のように挙げる。
- 最初の削除の前にトランザクションが `ACCESS EXCLUSIVE` モードでロックしたリレーション。apply の挿入か更新のトリガーがそうできる。同じロックを取るあとの変更を、4つ目の決まりは見ない。ほかの決まりは今も `DROP`・名前の変更・移動・デタッチ・アタッチを見て、数はトリガーが削除・更新・挿入する行を見る。しかし、定義の変更は通り、数を最初の削除のときより下げない `TRUNCATE` も通る。`app.orders_us` をロックする挿入のトリガーと、それを空にする削除のトリガーがあると、apply は `app.orders_us` の行が消えたままコミットする。
- コミットまで遅らせていない、apply の挿入か更新のトリガーが、最初の削除の前にすること。1回目の読み取りは、そのトリガーが残したとおりのリレーションを見る。
- 上で述べた、コミットに残る制約トリガー。
- トランザクションがあとで書かない、集合のリレーションへのほかのセッションの変更。apply のスナップショットはそれを示さない。たどったテーブルについては、今までどおりスキーマの比較が扱う（ADR-0048）。
- 集合のテーブルを継承するが、そのパーティションでないテーブルも、数の場合と同じく、ツリーのリレーションに入らない（ADR-0053）。
- 上で述べた、`allow_unplanned_changes` のリレーションの定義の変更。
- apply と一緒にコミットするほかのセッションに、トリガーが渡す仕事。同じデータベースを指す `postgres_fdw` の外部テーブルへの文がその例であり、そのセッションのトランザクションは apply のコミットのときにコミットする。その仕事のロック・カタログの変更・数はほかのセッションのバックエンドのものであり、削除のあとのどの検査もそれを見ない。宣言したパーティションのツリーの別のパーティションを、そうした外部テーブル越しに `TRUNCATE` するか `DELETE` すると、apply はそのパーティションの行が消えたままコミットする。そうした仕事はほかのセッションの変更であり、ADR-0039 の安全策もそれを数えない。
- `--allow-delete` のない apply と、削除する行のない apply は、今までどおり削除のあとの検査をしない。

これは ADR-0053 を細かくする。

- その決まりの「これが成り立つのはたどったテーブルだけであり、これは分かっている制限である。比較がパーティションテーブルを通して見つける、そのパーティションは見分けない」。続く「それを `DROP` するかデタッチするトリガーは、今までどおり、ほかのセッションを挙げるエラーで apply を止める」。
  トリガーが `DROP` するかデタッチするたどったテーブルのパーティションは、今は apply のトランザクションが `DROP` したかデタッチしたものとして挙げる。
- 「最初の削除の前にトランザクションが書き、トリガーが `DROP` し、比較が挙げないリレーションには、数が残らない。削除が着くツリーのリレーションと、設定のテーブルやそのパーティションがそれに当たる」。続く「apply は、そうしたどのリレーションにも成り立つことを伝える、別のエラーで止まる」。
  トランザクションがそのリレーションに書いたかどうかによらず、apply は同じエラーで止まる。止めるのはこの記録の検査であり、スキーマの比較より前である。
- 「最初の削除の前にトランザクションが書かなかったリレーションは、見落とす数を残さない。これは分かっている制限である」。続く「比較の外にあるパーティションを `DROP` するトリガーは、今までどおり、何も伝えずにその行を消す。宣言したパーティションのツリーのほかのパーティションがその例である。設定のテーブルを `DROP` するトリガーも同じである」。
  この分かっている制限はなくなる。そうした `DROP` は apply を止める。
- 「そのため、削除が着くツリーのリレーションか、設定が挙げるテーブルやマテリアライズドビューのリレーションで、検査のときの削除・更新・挿入の数が最初の削除のときより少ないものは apply を止める」。
  削除の間の、そうしたツリーのリレーションのうち設定が挙げないものの `TRUNCATE` は、`ACCESS EXCLUSIVE` モードのロックを取り、先にロックのエラーで apply を止める。数のエラーが残るのは、設定のリレーションと、最初の削除の前にトランザクションがそのモードでロックしていたリレーションである。
- 「数が最初の削除のときと同じかそれ以上になり、しかも計画の範囲に収まる `TRUNCATE` やリフレッシュは見えない。これは分かっている制限である」。
  これが今も成り立つのは、設定のリレーションと、最初の削除の前にトランザクションが `ACCESS EXCLUSIVE` モードでロックしていたリレーションだけである。
- ADR-0048 を細かくする部分の「apply のトランザクション自身が `DROP` した、比較のテーブルを先に挙げる。それは、ほかのセッションの変更としてではなく、そのとおりに挙げる」。
  比較の前に、この記録の検査が同じエラーでそれを挙げる。

これは ADR-0048 を細かくする。

- 「比べる時点」の「次にスキーマを比べ、そのあとで ADR-0039 の行と件数を確かめる」。遅らせた制約のあと、まずこの記録の検査をし、次にスキーマを比べる。apply のトランザクションがデタッチするかアタッチするたどったテーブルのパーティションは、比較ならほかのセッションの変更として挙げるが、この検査が先に挙げる。

これは ADR-0048 を正す。

- 「比べる時点」の「制約はトランザクションの残りの間ずっとすぐに検査するものになり、apply はそのあと何も書かない」。続く「そのため、コミットには遅らせた検査も遅らせたトリガーも残らない」と、その下の「最初の決まりのとおり、コミットは遅らせたトリガーを動かさない」。`SET CONSTRAINTS ALL IMMEDIATE` の間に `SET CONSTRAINTS ... DEFERRED` を実行する制約トリガーがありうる。それがそのあと、コミットまで遅らせた別の制約トリガーを持つテーブルに書くと、その別のトリガーはコミットに残る。上のとおり、これはこの記録の分かっている制限である。

### 結果

- 良い点：削除のトリガーが apply のトランザクションの中で次のことをしても、apply はもうコミットしない。削除が着くツリーのリレーションか宣言したテーブルのうち、トランザクションが書かなかったものを `DROP` するか空にすること、そうしたリレーションのデタッチか列の変更、そうしたツリーへのテーブルのアタッチである。そうした変更は、どの計画も示さず、`--max-delete` も数えなかった行か値を消すか、持ち込んでいた。上の分かっている制限は残る。`allow_unplanned_changes` のリレーションの定義の変更、行の値を変えるほかのオブジェクトの変更、トリガーがほかのセッションに渡す仕事もその中にある。
- 良い点：集合のリレーションかそのスキーマの名前の変更や移動は、どの計画も示さないが、今は apply を止める。エラーは両方の名前と探すべきトリガーを伝える。削除が着かない宣言したテーブルと、その削除のトリガーが名前を変えるか移す宣言したテーブルでもそうであり、そこではコミット前の比較が PostgreSQL のエラーをそのまま出していた。削除する行を持つ宣言したテーブルを先の削除のトリガーが名前の変更・移動・`DROP` するときは、apply がその行を選ぶところで、そのエラーを出したままである。
- 良い点：トリガーが `DROP` するかデタッチするたどったテーブルのパーティションは、apply のトランザクションの変更として挙げ、ほかのセッションがアタッチしたパーティションとしてはもう挙げない。制約トリガーがデタッチする宣言したパーティションも、数ではなくデタッチとして挙げる。
- 良い点：ほかのセッションが変えた名前を、トランザクションの変更として挙げない。apply がどちらか見分けられないときは、エラーがそう伝える。
- 良い点：この検査には、2つ目の接続も、新しい権限も、オブジェクトも要らない。
- 悪い点：これは互換性を壊す変更である。以前はコミットした `--allow-delete` の apply が、削除の間にトリガー・ルール・コミットまで遅らせた制約トリガーが次のことをすると、今はコミットの前に止まり、何も変えない。
  - 削除が着くツリーのリレーションのうち、最初の削除の前にトランザクションが書かなかったものを `DROP` する。宣言したパーティションのツリーのほかのパーティションがその例である；
  - `allow_unplanned_changes` が挙げるテーブルかマテリアライズドビュー、またはそうしたテーブルのパーティションのうち、最初の削除の前にトランザクションが書かなかったものを `DROP` する；
  - 集合のリレーションかそのスキーマの名前を変えるか、リレーションを別のスキーマへ移す；
  - 集合のツリーのパーティションをデタッチするか、そこにテーブルをアタッチするか、パーティションを作る；
  - `allow_unplanned_changes` が挙げない集合のリレーションに、`ACCESS EXCLUSIVE` モードのロックを取る。`TRUNCATE`・モードのない `LOCK TABLE`・`ALTER TABLE ... ADD COLUMN`・`DROP TRIGGER`・`CREATE RULE`、そのリレーションを外部キーで参照するテーブルの `DROP` がそれをする。変更がすべての行を保つ場合も、何も変えない場合も同じである。

  以前も止まった apply が、別のエラーで止まる場合もある。トリガーがたどったテーブルのパーティションを `DROP` するかデタッチするときは、エラーがそれを、ほかのセッションがアタッチしたパーティションとして挙げていた。トリガーが宣言したテーブルの名前の変更・移動・そのスキーマの名前の変更をするときと、削除が着かない宣言したテーブルを `DROP` するときは、コミット前の比較が失敗していた。そのエラーは、`relation "app.regions" does not exist` のような PostgreSQL のエラーそのままだった。ただし、削除する行を持つ宣言したテーブルを先の削除のトリガーが名前の変更・移動・`DROP` するときは、今までどおり apply がその行を選ぶところで失敗する。削除が着かず、宣言した行を持つ宣言したテーブルをトリガーが空にするときは、コミット前の比較がその行を挿入する行として挙げていた。制約トリガーが宣言したパーティションをデタッチするときは、数のエラーが挙げていた。トランザクションが書いたあとのたどったテーブルをトリガーが空にするときは、数のエラーが出ていた。
  既存の利用者がすること：トリガー・ルール・制約トリガーを変え、apply の削除の間には、集合のリレーションにそうした変更をせず、そうしたロックも取らないようにする。または、その変更を apply の前かあとに、それだけの文でする。トリガーが意図して空にするかリフレッシュするテーブルかビューは、`allow_unplanned_changes` に挙げる。そこではロックで apply は止まらず、数が最初の削除のときより下がると止まる。ただし、そうしたリレーションの定義の変更は何も伝えずに通る。
- 悪い点：集合のリレーションに `ACCESS EXCLUSIVE` モードのロックを取り、何も変えないトリガー（モードのない `LOCK TABLE` など）も、apply を止める。ロックからは、それを変更と見分けられない。
- 悪い点：削除をする apply は、より多く読む。最初の削除の前に集合とロックを、削除のあとに集合をもう一度と、そのリレーションのパーティションとロックを読む。4000 のパーティションのツリーでは、このリポジトリのテストで PostgreSQL 15〜18 に対し、最初の削除の前の読み取りに 35〜190 ミリ秒、削除のあとの読み取りに 80〜290 ミリ秒かかった。読み取りは、それぞれのリレーションをカタログのインデックスで引く。カタログ全体を結合する問い合わせや、パーティションテーブルの種類をそれぞれサブクエリで確かめる問い合わせは、数倍の時間がかかった。
- 悪い点：決まりは、上の分かっている制限を残す。最初の削除の前にトランザクションが持っていたロックと、コミットに残る制約トリガーである。`allow_unplanned_changes` のリレーションの定義の変更と、リレーションにロックを取らずに行の値を変えるほかのオブジェクトの変更（`ALTER TYPE ... RENAME VALUE` など）もそうである。トリガーがほかのセッションに渡す仕事と、イベントトリガーを挙げないエラーの助言もそうである。

### 確認の方法

- `make check-all` での PostgreSQL 15〜18 に対する結合テスト。`internal/postgres` で次を確かめる。
  - `TestApplyStopsOnRelationsThatTheDeletionsDropOrRename`。どのエラーも全体で比べ、止まったあとの行も比べる。
    ほかのパーティションの隣の、トリガーのない宣言したパーティションを確かめ、それはコミットする。
    そのツリーの別のパーティションについて、次の場合に apply が止まることを確かめる。トリガーが `DROP` する場合（`--max-delete 1` でも）と、削除か apply の挿入の制約トリガーでコミットまで遅らせたものが `DROP` する場合である。また、トリガーによる名前の変更・移動・デタッチ・`TRUNCATE`・ロックの場合と、変更を保つブロックでの `TRUNCATE` の場合である。
    `TRUNCATE` か `DROP` をしてロールバックするブロックでは、apply はコミットする。`SHARE` モードのロック・インデックスの作成・`ANALYZE`・`GRANT` をするトリガーでも、apply はコミットする。
    次のものでも apply が止まることを確かめる。コミットまで遅らせた制約トリガーがデタッチする宣言したパーティション、トリガーがツリーにアタッチする行を持つテーブル、トリガーがツリーに作るパーティションである。トリガーが名前を変える、宣言したパーティションの上のパーティションテーブルと、トリガーが名前を変えるスキーマもそうである。
    2つの分かっている制限がコミットすることを確かめる。削除のトリガーが別のパーティションを `TRUNCATE` する前に、挿入のトリガーがそれをロックする場合と、検査の前に動く制約トリガーが別の制約トリガーをコミットに残し、それが別のパーティションを `DROP` する場合である。
    トリガーが `DROP` するかデタッチするたどったテーブルのパーティションを確かめる。たどったテーブルについて、トリガーによる `DROP`・`TRUNCATE`・列の `DROP`・列の型の変更・名前の変更・移動・名前の変更と移動の場合を確かめる。トリガーがトリガーを作るたどったテーブルも確かめ、それはスキーマの比較が挙げる。
    その削除のトリガーが名前を変える宣言したテーブルと、移す宣言したテーブルを確かめる。削除が着かない宣言したテーブルについて、トリガーが名前を変え、`DROP` し、空にする場合を確かめる。ほかのテーブルを継承する宣言したテーブルについて、トリガーが継承から外し、それでロックする場合も確かめる。
    `allow_unplanned_changes` のテーブルについて、トリガーが `DROP` する場合（トランザクションの書く前）・名前を変える場合・空にする場合を確かめ、最後のものはコミットする。トランザクションが書く前にトリガーが `DROP` する、そうしたテーブルのパーティションも確かめる。設定のマテリアライズドビューについて、トリガーが `DROP` する場合と、`CONCURRENTLY` なしでリフレッシュする場合を確かめ、後者はコミットする。
    削除が着きえないテーブルの名前をトリガーが変える場合を確かめ、apply はコミットする。
    宣言したパーティションの隣のデタッチ待ちのパーティションと、`allow_unplanned_changes` のテーブルの下のそれでは apply がコミットし、前者のデタッチをトリガーが `FINALIZE` で終えると止まることを確かめる；
  - `TestApplyTellsItsTransactionFromAnotherSessionOnTheRelationsThatTheDeletionsReach`。削除のトリガーが、テストの持つアドバイザリロックを待つ間に、ほかのセッションが宣言したパーティションの隣のパーティションかスキーマを変え、コミットする。
    そのあとトリガーが、ほかのセッションが `GRANT` で行を置き換えたパーティションを `DROP` すると、apply はトランザクションの `DROP` として止まる。
    `GRANT` のあとにトリガーがそのパーティションの名前を変える場合、ほかのセッションが名前を変えたあとにトリガーがそれを空にする場合、ほかのセッションがスキーマに `GRANT` したあとにトリガーがスキーマの名前を変える場合は、どちらが名前を変えたか見分けられないというエラーで止まる。
    ほかのセッションがパーティションかスキーマの名前を変えたあとにトリガーが `GRANT` する場合は、ほかのセッションの変更のエラーで止まる。
    ほかのセッションが、スナップショットに見えないスキーマかパーティションテーブルを作る場合も確かめる。そうしたスキーマの、行を持つテーブルをツリーにアタッチするトリガーと、パーティションをそうしたスキーマへ移すトリガーは、アタッチと移動のエラーで apply を止める。最初の削除の前に apply の挿入のトリガーがパーティションをそうしたスキーマへ移し、削除のトリガーがそこでそれを `DROP` する場合は、`DROP` のエラーで止まり、エラーはそのスキーマにあるパーティションを挙げる。`allow_unplanned_changes` のテーブルをそうしたパーティションテーブルにアタッチするトリガーは、アタッチのエラーで apply を止める。
    止まったあとの行は、どれも前と同じである；
  - `TestApplyEffectOfInsertionsWhereTheDeletionsReach` は、そのケースを保つ。最初の削除の前にトランザクションが書いたリレーションの `DROP` もその中にあり、エラーも同じである。削除が着くテーブルの `TRUNCATE` は、今はロックで止まる。同じ `TRUNCATE` も、テーブルを設定に挙げれば数のエラーのままである。
- `cmd/kortopi` の `TestApplyRelationsThatTheDeletionsDropOrRenameCommand` が、各バージョンで次を動かす。宣言したパーティションのツリーの別のパーティションを `DROP` するトリガーを、`--max-delete 1` なしとありで動かす。参照元のテーブルと宣言したテーブルの名前を変え、また移すトリガーを動かす。それぞれ計画、エラーの全体、止まったあとの行と名前を確かめる。削除が着きえないテーブルの名前を変えるトリガーも動かし、それはコミットする。
- `make check` の単体テスト `TestReachableChange` が、エラーの順と言葉を保つ。

## 選択肢の長所と短所

### 削除が着きうるリレーションと宣言したテーブルを、カタログの行のバージョンとトランザクションの `ACCESS EXCLUSIVE` モードのロックとともに、最初の削除の前と削除のあとに読む

- 良い点：トランザクションがリレーションに書いたかどうかによらず、それを扱う。OID を保つ名前の変更・移動・デタッチ・アタッチも、名前を保つ `TRUNCATE` や列の変更も見つける。
- 良い点：名前だけでは見分けられないところで、行のバージョンがトランザクションの変更をほかのセッションの変更と見分け、見分けられないときはそう伝える。
- 悪い点：削除をする apply に、問い合わせを5つ加える。
- 悪い点：ロックからは、変更と、何も変えない `LOCK TABLE` を見分けられず、後者でも apply は止まる。
- 悪い点：最初の削除の前にトランザクションが持っていたロックは、同じリレーションへのあとの変更を隠す。

### 削除が着きうるリレーションの名前を、最初の削除の前と削除のあとに、apply のトランザクションで読む

- 良い点：小さな問い合わせ2つで、`DROP`・名前の変更・移動を見つける。
- 悪い点：`TRUNCATE`・列の変更・デタッチは名前を保つので、行は何も伝えずに消える。
- 悪い点：ほかのセッションが変えた名前は、トランザクションがその行を書くとトランザクションに見える。ほかのセッションが行を置き換えたあとのトランザクションの `DROP` では、名前がそのまま残る。名前だけでは、前者をトランザクションのせいにし、後者を通してしまう。

### スキーマの比較をツリー全体と `allow_unplanned_changes` のテーブルに広げ、そこでテーブルの名前も比べる

- 良い点：スキーマの比較が、すべてのリレーションを1か所で扱う。
- 悪い点：比較は2つ目の接続で最新のカタログを読む。そこでは、スナップショットのあとにほかのセッションが名前を変えたテーブルも違って見える。そのため、どちらの変更かを見分けるには、やはり最初の削除の前の名前が要る。
- 悪い点：ツリーのすべてのパーティションと設定のすべてのテーブルについて、外部キー・トリガー・ルールを比べることになる。それらは削除のすることを決めないのに、そこへのほかのセッションの変更で apply は止まる。

### 最初の削除から、ツリーのすべてのリレーションを数え、数のないリレーションは0とする

- 良い点：数を使い回せる。
- 悪い点：名前の変更と移動は数を保ち、トランザクションが書かなかったリレーションの `TRUNCATE` は数を0のままにする。そのため、見つけられるのは `DROP` だけである。

### 分かっている制限を残し、削除のトリガーがそうしたリレーションを `DROP` せず、名前を変えず、移さないよう、リファレンスで伝える

- 良い点：今コミットする apply は、どれも止まらない。
- 悪い点：どの計画も示さなかった行が、今も何も伝えずに消える。削除のトリガーが名前を変えた宣言したテーブルは、今も PostgreSQL のエラーをそのまま出す。

## 補足

- [pg_class](https://www.postgresql.org/docs/current/catalog-pg-class.html)・[pg_inherits](https://www.postgresql.org/docs/current/catalog-pg-inherits.html)・[pg_locks](https://www.postgresql.org/docs/current/view-pg-locks.html)：読み取りが問い合わせるもの
- [Explicit Locking](https://www.postgresql.org/docs/current/explicit-locking.html)：文が取るロックのモードについて
- [Transaction Isolation](https://www.postgresql.org/docs/current/transaction-iso.html)：`REPEATABLE READ` のスナップショットについて
- 利用者向けのリファレンス：[docs/reference/apply.ja.md](../reference/apply.ja.md#apply-の実行中にスキーマが変わったとき)

<!-- i18n-source: ADR-0063-stop-an-apply-whose-transaction-changes-or-locks-a-relation-that-its-deletions-can-reach.md sha256:56f21acf3ad339417ed1ab0adf867b18dd296f08cdc74077b2d844974e3259ad -->
