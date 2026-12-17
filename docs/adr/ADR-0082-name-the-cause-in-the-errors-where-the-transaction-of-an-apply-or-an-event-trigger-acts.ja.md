---
status: accepted
date: 2026-12-17
---

# ADR-0082: apply のトランザクションやイベントトリガーが動いたところで、エラーに原因を挙げる

## 背景と課題

apply のトランザクションがスキーマを変えたところや、イベントトリガーが動いたところで、4つのエラーが違う原因を挙げるか、原因を挙げていなかった。

- 削除のトリガーが apply のトランザクションの中でスキーマを変えると、その変更は ADR-0048 の比較に届いた。その比較は、最新のカタログを2つ目の接続で読む。2つ目の接続には、トランザクションのしたことが見えない。そのためエラーは、ほかのセッションがした逆の変更を挙げ、apply をもう一度動かすよう助言した。もう一度動かしても解決しない。1回だけ動くつもりのトリガーは自分自身を `DROP` することがあるが、そうしたトリガーは、ほかのセッションが作ったものとして挙げられた。ADR-0063 は、それより前で apply を止めることがある。変更が `ACCESS EXCLUSIVE` モードのロックを取る場合と、リレーションの名前の変更・`DROP`・デタッチ・アタッチをする場合である。トリガーによるトリガー・ルール・外部キーの作成・追加・有効化・無効化・名前の変更は、そのロックを取らないので比較まで来ていた。自分自身を `DROP` するトリガーはそのロックを取るが、エラーはロックだけを挙げた。それが `truncates, changes, or locks table app.plans` である。
- 削除する行を持つ宣言したテーブルについて、先の削除のトリガーが名前の変更・移動・`DROP` をすると、そのテーブルは ADR-0063 の検査まで来ない。apply はそれぞれのテーブルの行を名前で選ぶので、そこで止まった。エラーは `relation "app.a" does not exist` という PostgreSQL のエラーそのままだった。
- ADR-0063 の検査のエラーは、原因としてトリガー・ルール・制約トリガーを挙げ、イベントトリガーを挙げなかった。apply は、削除ごとに、その行のための一時テーブルを `CREATE TEMPORARY TABLE ... AS` で自分のトランザクションの中に作る。そのコマンドは、DDL コマンドのイベントトリガーを発火させる（ADR-0081）。
- kortopi の DDL コマンドは、一時テーブルの作成と削除である。それがイベントトリガーの関数の中で失敗すると、エラーは `permission denied for table ddl_log` のように、実行が触れないテーブルを挙げた。イベントトリガーは挙げなかった。

エラーは、apply のトランザクションの変更とほかのセッションの変更を、どう見分けるのか。リレーションの見つからない選択を、apply はどう説明できるのか。エラーは、イベントトリガーをどう挙げるのか。

## 判断の基準

- エラーは、確かめていない原因を挙げない。2つの原因を見分けられないところでは、両方を挙げ、それらを見分ける手順も挙げる（ADR-0055）。
- ほかのセッションがした変更は、ADR-0048 と ADR-0063 が挙げるとおり、ほかのセッションの変更のままにする。
- コミットする apply は、往復を増やさない。kortopi は、新しい権限を必要とせず、オブジェクトも作らない（ADR-0010）。
- 削除のあとの検査のすべてのエラーで、原因を1つの言い回しで挙げ、助言も1つの言い回しで伝える（[ガイド](../guides/messages.md)）。
- エラーを説明する読み取りが失敗しても、元のエラーを隠さない。

## 検討した選択肢

- 削除が着くテーブルのスキーマを、最初の書き込みの前にもトランザクションの中で読み、その行のバージョンを削除のあとの読み取りのものと比べる
- トランザクションの変更とほかのセッションの変更を、トランザクションのロックだけで見分ける
- エラーを変えず、その場合を分かっている制限として挙げる

## 決定

採用：「削除が着くテーブルのスキーマを、最初の書き込みの前にもトランザクションの中で読み、その行のバージョンを削除のあとの読み取りのものと比べる」。どちらの読み取りも、スナップショットとトランザクションが書いたものを見る。そのため、2回の間で違う行は、トランザクションが書いたものである。そして、1回目の読み取りは、apply がもともと送るバッチに乗る。

トランザクションがした変更：

- apply は、最初の書き込みの前に、削除が着くテーブルについて ADR-0048 の問い合わせを自分のトランザクションの中で実行する。これは、最初の書き込みの前に設定 `track_counts` を読むバッチ（ADR-0039）に入るので、往復を増やさない。apply の挿入と更新はそのあとに来る（ADR-0026）。そのため、挿入か更新のトリガーがそれらのテーブルのスキーマにする変更も、トランザクションの変更として挙げる。問い合わせは、それぞれのオブジェクトの OID も返す。トリガーやルールが有効かどうかという状態は、その定義とは別に持つ。
- 削除のあとに、ADR-0063 の検査が同じテーブルについて問い合わせをもう一度実行する。ADR-0048 の比較は、この2回目の読み取りを最新のカタログと比べる。問い合わせを3回目に実行することはしない。
- 2回の読み取りは、オブジェクトを OID で比べる。パーティションは、そのテーブルとパーティションテーブルで比べる。2回目の読み取りにだけあるオブジェクトは、トランザクションが作ったか加えたものである。1回目の読み取りにだけあるものは、トランザクションが `DROP` したものである。行の違うものは、トランザクションが変えたか名前を変えたものである。2回目の読み取りがもう名前を挙げない、たどったテーブルは、トランザクションが `DROP` したものである。
- スナップショットが示す行のバージョンを、ほかのセッションが加えることも消すこともできない。ほかのセッションがスナップショットのあとにオブジェクトの行を変え、そのあとトランザクションがそれをまた変えると、トランザクションにはその行の2つのバージョンが見える。これは ADR-0063 と同じである。読み取りは、それぞれのオブジェクトのバージョンが持つものを比べる。名前・定義・状態・テーブルである。それが2回の読み取りの間で違い、どちらかの読み取りが2つ以上のバージョンを見るときは、トランザクションとほかのセッションの両方がそのオブジェクトを変えている。両方の読み取りが同じものを持つバージョンを見るときは、トランザクションの変更はない。最初の書き込みの前に1つのバージョンを見て、削除のあとに同じ2つのバージョンを見る場合がその例である。トランザクションが書いたバージョンはスナップショットが示すものを持つので、オブジェクトは1回目の読み取りのときと同じものを持つ。ほかのセッションがしたことは、最新のカタログを読む ADR-0048 の比較に任せる。
- トランザクションだけがした変更は、コミットの前に apply を止める。この変更の順位は、リレーションの `DROP`・名前の変更・移動・デタッチ・アタッチを挙げる ADR-0063 の決まりのあとで、ロックの決まりの前である。`DROP TRIGGER` のような変更はそのロックを取り、変更のほうがロックより多くを伝えるからである。エラーは最初の変更を、されたとおりに挙げ、ほかの変更の数を数える。

  ```text
  kortopi: the transaction of the apply changed the schema of the tables that the deletions reach: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger dropped trigger "plans_once" of table app.plans while the apply ran, so the deletions may have done other than the plan shows: the apply stops before its commit, and nothing was changed: find what drops trigger "plans_once" of table app.plans, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
  kortopi: nothing was changed
  ```

  変更は次のどれかを言う。助言は、`drops`・`creates`・`renames` のように、同じことを現在形で言う。

  - `dropped trigger "<name>" of table <table>`。ルール・外部キー・制約でも同じである。
  - `created trigger` か `rule "<name>" of table <table>`。
  - `added foreign key "<name>" of table <table>, which references table <table>,`。
  - `added constraint "<name>" of table <table>`。
  - `renamed trigger "<name>" of table <table> to "<name>"`。定義か状態も変わったときは `, and changed it` を付ける。
  - `disabled trigger "<name>" of table <table>`。ルールでも同じである。
  - `enabled trigger "<name>" of table <table>`。ルールでも同じである。
  - `enabled trigger "<name>" of table <table> for other values of session_replication_role`。ルールでも同じである。
  - `changed trigger "<name>" of table <table>`。状態も変わったときは `, and disabled it` などを付ける。
  - `changed foreign key` か `constraint "<name>" of table <table>, or enabled or disabled its triggers,`。
  - `attached or created partition <partition> of table <table>` か `detached or dropped partition <partition> of table <table>`。

  順序は ADR-0048 のものである。パーティションはそのオブジェクトより前に置く。オブジェクトは、PostgreSQL がそれから作ったものより前に置く。パーティションに複製するトリガーがその例である。トランザクションが `DROP` したオブジェクトは、トランザクションが作った同じ名前のものより前に置く。ほかにも変更があるときは、`while the apply ran` のあとに `, and made <n> more changes to that schema` が続く。
- トランザクションとほかのセッションの両方が変えたオブジェクトは、両方を挙げるエラーで apply を止める。エラーは、まず apply をもう一度動かすよう伝える。ほかのセッションの変更は繰り返さないが、トリガーの変更は繰り返すからである。順位は、検査が見分けられない名前についての ADR-0063 の決まりと同じである。

  ```text
  kortopi: another session changed trigger "orders_audit" of table app.orders after the apply began, and a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger changed it again in the transaction of the apply, so the apply cannot tell what either did to it: the apply stops before its commit, and nothing was changed: run the apply again, and make schema changes before an apply, not while it runs; if it stops again, find what changes trigger "orders_audit" of table app.orders, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
  kortopi: nothing was changed
  ```

- ほかのセッションだけがした変更には、ADR-0048 のエラーを残す。ほかのセッションが1つのオブジェクトを変え、トランザクションが別のオブジェクトを変えたときは、トランザクションの変更を、それ自体のエラーで先に挙げる。

先の削除が名前の変更・移動・`DROP` をした宣言したテーブル：

- 2つ目以降の削除では、ADR-0063 の1回目の読み取りが見たテーブルについて、削除のバッチがその選択の前に2つの読み取りを送る。1つは、リレーションとそのスキーマの行を、ADR-0063 の2回目の読み取りと同じように読む。もう1つは、そのリレーションとスキーマにトランザクションが持つ `ACCESS EXCLUSIVE` モードのロックを読む。どちらも、先の削除とそのトリガーのあと、選択の前のリレーションを、同じ往復の中で見る。
- SQLSTATE `42P01`（`undefined_table`）で失敗した選択は、そのリレーションについて、これらの読み取りから ADR-0063 の決まりのエラーを得る。`DROP`・名前の変更・別のスキーマへの移動・そのスキーマの名前の変更のどれかである。PostgreSQL は、名前を変えたスキーマにも `42P01` を返し、`3F000` は返さない。エラーは `relation "app.a" does not exist` になる。

  ```text
  kortopi: table app.a, whose schema decides what the deletions do, is named app.a_old in the transaction of the apply: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger renamed it while the apply ran, so nothing was written: find what renames table app.a, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
  kortopi: nothing was changed
  ```

- 読み取りがこの4つのどれも見つけないときは、選択は自分のエラーを残す。ロックだけを見つけたときや、パーティションのデタッチかアタッチを見つけたとき、何も見つけないときがそうである。そうした指摘のあとも、テーブルの名前はそのリレーションを指す。だから、文がリレーションを見つけなかったことを説明しない。そうしたエラーは、イベントトリガーが読むリレーションのような、別のリレーションから来ることもある。
- これらの読み取りは、失敗のあとには行えない。文が失敗したトランザクションは、もう何も読めない。ロールバックは名前の変更を取り消す。2つ目の接続には、トランザクションのしたことが見えない。

原因と助言：

- ADR-0063 の検査のエラー、ADR-0053 の `DROP` したテーブルのエラー、上の2つのエラーは、原因を1つの言い回しで挙げる。それが `a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger` である。
- その助言は、次の1つの言い回しで伝える。

  ```text
  find what <does>, among the triggers, the rules, and the constraint triggers of that table and of others, and the event triggers on DDL commands, which the temporary tables of the apply fire, and change it
  ```

- ほかのセッションとトランザクションを見分けられないエラーは、ほかのセッションを先に挙げる。それが `the apply cannot tell whether the other session renamed it, or <the causes> did` である。その助言は `run the apply again, and make schema changes before an apply, not while it runs; if it stops again,` で始まる。
- 数のエラーは言葉を変えない。`after its first deletion, the database counted 1 insertion in table app.orders for the transaction` などである。

失敗した kortopi の DDL コマンド：

- kortopi は、一時テーブルのために次の DDL コマンドを送る。
  - `CREATE TEMPORARY TABLE ... AS`。コマンドタグは `CREATE TABLE AS` である。テーブルの宣言した行、apply の選択、`on_insert` の値に使う。
  - `CREATE TEMPORARY TABLE`。タグは `CREATE TABLE` である。相対的な時刻を確かめる宣言した行の文字列と、削除の波及のテーブルに使う。
  - `DROP TABLE`。その文字列のテーブルに使う。
- どれかが失敗すると、PostgreSQL のエラーのあとのヒントが、そのコマンドタグで発火しうるイベントトリガーを挙げる。それは、ADR-0081 が挙げるものを、その1つのコマンドに絞ったものである。`origin` のセッションで有効であり、イベントが `ddl_command_start` か `ddl_command_end`（`DROP TABLE` では `sql_drop` も）であり、タグがないか、コマンドのタグを持つものである。ヒントはそれらを名前の順で挙げ、それぞれにイベントを付ける。名前は、計画と同じように出す。

  ```text
  kortopi: create the temporary table of table app.plans: ERROR: permission denied for table ddl_log (SQLSTATE 42501) (hint: the event triggers on DDL commands fire for the temporary tables of a run, and these can fire for CREATE TABLE AS: log_ddl (ddl_command_end))
  ```

- ヒントは `can fire` と言う。イベントトリガーがコマンドを失敗させたかどうかを、kortopi は知らないからである。発火しうるものがない失敗は、エラーを元のまま残す。イベントトリガーの読み取りが失敗したときも同じである。
- 計画は、コマンドのセーブポイントまでロールバックしたあと、別のセーブポイントの中でそれらを読む。apply では、選択が書き込みのバッチの中で失敗する。apply は、自分のトランザクションをロールバックしたあと、その外で、失敗した書き込みの読み取りの上限（ADR-0055）の中でそれらを読む。その読み取りは、すべての演算子をスキーマ付きで挙げる。そこでは、ヒントはエラーの制約のあと、助言の前に来る。失敗のあとの割り込みは読み取りを終わらせ、エラーは元のまま残る。

これは ADR-0048 を細かくする。

- 「エラーは最初の変更を挙げ、ほかのセッションがどのテーブルのどのオブジェクトに何をしたかを伝え、ほかの変更の数を数える」：これは、トランザクションがスキーマを変えなかったときに成り立つ。トランザクションのした変更は、比較の前に apply を止める。そのエラーは、トランザクションの変更のエラーか、両方が変えたオブジェクトのエラーである。
- 「apply は、同じ問い合わせを自分のトランザクションでも実行し、その前に `SET CONSTRAINTS ALL IMMEDIATE` を実行する」：apply は、自分のトランザクションの中で問い合わせを2回実行する。1回目は最初の書き込みの前であり、`track_counts` を読むバッチに入るので、それ自体の往復はない。2回目は削除のあとの ADR-0063 の検査の中であり、比較はその結果を使う。

これは ADR-0053 を細かくする。

- 決まりの中で、数を読むリレーションをトランザクションが `DROP` したときのエラーは、原因と助言を次のように言っていた。このエラーは今、上の言い回しで原因を挙げ、助言を伝える。

  ```text
  a trigger, a rule, or a constraint trigger deferred to the commit dropped it while the apply ran
  find the trigger, the rule, or the constraint trigger that drops table app.log, on that table or on another, and change it
  ```

- トランザクションが `DROP` した、たどったテーブルのエラーも同じである。その助言は、テーブルの名前のほかは上と同じだった。

これは ADR-0063 を細かくする。

- 決まり1〜5のエラーは、原因と助言を次のように言っていた。これらは今、上の言い回しで原因を挙げ、助言を伝える。

  ```text
  a trigger, a rule, or a constraint trigger deferred to the commit
  find the trigger, the rule, or the constraint trigger that ..., on that table or on another, and change it
  ```

- 決まり5のエラーは、次のように言っていた。これは今、ほかのセッションを先に挙げる。

  ```text
  the apply cannot tell whether a trigger, a rule, or a constraint trigger deferred to the commit or the other session renamed it
  ```

- 「エラーが挙げるのはトリガー・ルール・制約トリガーだけであり、イベントトリガーがリレーションをロックしたか変えた場合も同じである」：エラーは原因の中にイベントトリガーを挙げ、助言の中で DDL コマンドのイベントトリガーを挙げる。この分かっている制限はなくなる。
- 「apply を止めるものを、次の順に挙げる」：たどったテーブルのスキーマにトランザクションがした変更は、3つ目の決まりのあとに来る。ロックを取らない変更も、決まりが挙げるロックを取る変更も同じである。そして、4つ目のロックの決まりより前に来る。4つ目の決まりが当たるのは、上のどれにも当たらないリレーションである。自分自身を `DROP` するトリガーは、ロックでなく、その変更で挙げる。
- ADR-0063 は、次のように言う。「削除する行を持つ宣言したテーブルについて、同じ apply の先の削除のトリガーが名前の変更・別のスキーマへの移動・`DROP`・そのスキーマの名前の変更のどれかをすると、そのテーブルはこの検査まで来ない」。「apply は、それぞれのテーブルの削除する行を名前で選ぶので、そのテーブルから削除する前にそこで止まる」。「エラーは `relation "app.a" does not exist` のような PostgreSQL のエラーそのままであり、何も変わらない」。そうしたテーブルは今、その選択がリレーションを見つけないところで、上のとおりこれらの決まりのエラーを得る。読み取りがその4つの変更のどれも見つけないときは、選択は自分のエラーを残す。ロックだけや、パーティションのデタッチかアタッチを見つけたときがそうである。
- 「まだ通るもの」は、次のように言う。「トリガーがたどったテーブルに加えるトリガーや外部キー、トリガーが有効にするか無効にするトリガーも、そのロックを取らない」。「スキーマの比較（ADR-0048）は、比べるものについては apply を止める。ただし、そのエラーは変更をほかのセッションのものとして挙げる」。「トランザクションのしたことは、比較の2つ目の接続には見えないからである」。「トリガーが作ったトリガーなら、`it dropped or renamed trigger "noop" of table app.orders` のように挙げる」。そうした変更は、今も `ACCESS EXCLUSIVE` モードのロックを取らない。今は、トランザクションの変更のエラーで apply を止める。このエラーは、`created trigger "noop" of table app.orders` のように、変更をされたとおりに挙げる。
- 結果の中の2つの文は、先の削除のトリガーが名前の変更・移動・`DROP` をした、削除する行を持つ宣言したテーブルについて述べる。そのテーブルは、apply がその行を選ぶところで PostgreSQL のエラーを出したまま、と言う。そうしたテーブルは今、その記録の決まりのエラーを得る。
- 結果の中の最後の分かっている制限は、イベントトリガーを挙げないエラーの助言である。この分かっている制限はなくなる。

### 結果

- 良い点：削除のトリガーがしたスキーマの変更を、apply のトランザクションのしたこととして、されたとおりに挙げる。探すトリガーも伝える。apply をもう一度動かしても解決しないところで、そう助言することはなくなる。
- 良い点：ほかのセッションがした変更は、そのとおりに挙げたままである。apply が2つを見分けられないところでは、エラーは両方を挙げ、まず何をすればよいかを伝える。
- 良い点：先の削除が名前の変更・移動・`DROP` をした宣言したテーブルは、PostgreSQL のエラーそのままでなく、検査のエラーを得る。そのエラーは、変わったあとの名前と探すトリガーを伝える。
- 良い点：検査のエラーは原因の中にイベントトリガーを挙げる。失敗した kortopi の DDL コマンドは、それで発火しうるイベントトリガーを挙げる。
- 良い点：コミットする apply は、往復を増やさない。最初の書き込みの前の読み取りは、`track_counts` を読むバッチに入る。削除のあとの読み取りは、比較がトランザクションの中で行っていた読み取りに代わる。2つ目以降の削除の読み取りは、それぞれのバッチに入る。
- 悪い点：削除をする apply は、最初の書き込みの前に ADR-0048 の問い合わせをもう1回実行する。2つ目以降の削除は、カタログを読む文をそれぞれ2つ多く実行する。ADR-0048 は、apply のトランザクションの中の問い合わせを、そのテストで 2.1〜2.5 ミリ秒と測った。これはこの記録が2つの列を加える前の値である。2つ目以降の削除の文は、1つのリレーションを引き、そのスキーマとロックも引く。
- 悪い点：トランザクションの変更のエラーは変更を挙げるが、それをしたトリガーは挙げない。どのトリガーが文を実行したかを、kortopi は読めないからである。
- 悪い点：失敗した DDL コマンドのヒントは、そのコマンドで発火しうるすべてのイベントトリガーを挙げる。存在しない列のように、どれも発火する前にコマンドが失敗した場合も挙げる。
- 悪い点：ADR-0053 の数のエラーは、今もトリガー・ルール・制約トリガーを挙げ、イベントトリガーを挙げない。これは分かっている制限である。
- 悪い点：先の削除がテーブルに `ACCESS EXCLUSIVE` モードのロックを取るか、テーブルをデタッチかアタッチし、そのテーブルの選択が別の理由でリレーションを見つけないときは、PostgreSQL のエラーが残る。削除のあとの検査は動かない。
- 悪い点：出力が変わる。自分のトランザクションの変更について、ほかのセッションの変更のエラーかロックのエラーで止まっていた apply は、別のエラーで止まる。検査のすべてのエラーの助言も長くなる。

### 確認の方法

- `internal/postgres` の単体テスト：
  - `TestTransactionFindings` は、トランザクションの変更とその言葉を確かめる。対象は次のとおりである。
    - トリガーの作成・`DROP`・名前の変更・変更・有効化・無効化。
    - ルールの無効化。
    - 外部キーの追加・`DROP`・名前の変更と、そのトリガーの無効化。
    - 遅らせられる一意キーの追加。
    - パーティションのアタッチとデタッチ。
    - `DROP` したテーブル。
    - 両方が変えたオブジェクトと、同じ2つのバージョン。
    - 同じ名前の `DROP` を作成より前に置く順序と、ほかの変更の数。
  - `TestReachableChange` は、これらの指摘の、ADR-0063 の指摘の中での順位を確かめる。
  - `TestReachableExplain` は、リレーションを見つけない選択を説明する指摘を確かめる。説明するのは4つの変更の指摘である。ロックだけと、パーティションのデタッチやアタッチは説明しない。
  - `TestCommandTags` と `TestDDLError` は、それぞれの DDL コマンドのイベントとヒントを確かめる。
- `make check-all` の `internal/postgres` で、PostgreSQL 15〜18 に対する結合テストを行う。どれも、それぞれのエラーの全文を比べ、何も変わらなかったことを確かめる。
  - `TestApplyNamesTheSchemaChangesOfItsTransaction` は、報告の場合を確かめる。自分自身を `DROP` するトリガー、トリガーが `DROP` する参照元のテーブルのトリガー、トリガーが名前を変えて作り直す参照元のテーブル、トリガーがデタッチか `DROP` をするパーティションである。トリガーの作成、外部キーの追加、トリガーの無効化と常に有効にすること、ルールの作成、トリガーの名前の変更も確かめる。パーティションテーブルに作ったトリガーも確かめる。PostgreSQL はそれをパーティションに複製する。挿入のトリガーが最初の削除の前に `DROP` するトリガーも確かめる。
  - `TestApplyTellsTheSchemaChangesOfItsTransactionFromThoseOfAnotherSession` は、次の3つを確かめる。両方が変えたオブジェクト、ほかのセッションが別のオブジェクトを変える間のトランザクションの変更、ほかのセッションだけの変更である。最後のものは ADR-0048 のエラーのままである。
  - `TestApplyNamesWhatAnEarlierDeletionDidToADeclaredTable` は、先の削除のトリガーが宣言したテーブルにすることを確かめる。名前の変更、別のスキーマへの移動、`DROP`、そのスキーマの名前の変更である。読み取りがロックだけを見つけたときに選択がエラーを残すことも確かめる。
  - 次の3つは、新しい言い回しの ADR-0063 と ADR-0053 のエラーを確かめる。
    - `TestApplyStopsOnRelationsThatTheDeletionsDropOrRename`
    - `TestApplyTellsItsTransactionFromAnotherSessionOnTheRelationsThatTheDeletionsReach`
    - `TestApplyEffectOfInsertionsWhereTheDeletionsReach`
  - `TestApplyNamesTheEventTriggersAmongTheCausesOfALock` は、削除のイベントトリガーが取るロックを確かめる。
  - `TestDDLErrorsNameTheEventTriggersThatCanFire` は、DDL コマンドの種類ごとに、計画のヒントを確かめる。発火しえないイベントトリガーがあっても、それらは挙げない。発火しうるものがないときと、読み取りが失敗したときは、エラーが元のままであることも確かめる。`TestApplyNamesTheEventTriggersOfAFailedPick` は、apply の失敗した選択のヒントを確かめる。割り込みのあとでは、エラーが元のままであることと、セッションを閉じる処理がその終了を確かめられることも確かめる。
- `cmd/kortopi` の `TestApplyRelationsThatTheDeletionsDropOrRenameCommand` は、コマンドの出力を確かめる。
- ほかのセッションの変更についての ADR-0048 と ADR-0063 のテストは、今までどおり通る。

## 選択肢の長所と短所

### 削除が着くテーブルのスキーマを、最初の書き込みの前にもトランザクションの中で読み、その行のバージョンを削除のあとの読み取りのものと比べる

- 良い点：1つのスナップショットの2回の読み取りの間で違う行は、トランザクションが書いたものである。これは、ADR-0048 の比較が比べるすべてのオブジェクトについて、その変更が取るロックによらず成り立つ。
- 良い点：行のバージョンから、ほかのセッションもそれを変えたところが分かる。
- 良い点：読み取りは、apply がもともと送るバッチに乗る。
- 悪い点：apply は、最初の書き込みの前にスキーマをもう1回読む。

### トランザクションの変更とほかのセッションの変更を、トランザクションのロックだけで見分ける

- 良い点：ADR-0063 の検査は、すでにロックを読んでいる。
- 悪い点：`CREATE TRIGGER`・`ALTER TABLE ... ENABLE TRIGGER`・`ADD FOREIGN KEY` は `ACCESS EXCLUSIVE` モードのロックを取らない。そのため、それらの変更はほかのセッションのものと扱われたままになる。
- 悪い点：ロックは、どのオブジェクトがどう変わったかを伝えない。

### エラーを変えず、その場合を分かっている制限として挙げる

- 良い点：何も変わらない。
- 悪い点：エラーは起きていない原因を挙げ、apply をもう一度動かすという助言は解決にならない。ADR-0055 はこれを認めない。

## 補足

- [pg_trigger](https://www.postgresql.org/docs/current/catalog-pg-trigger.html)、[pg_rewrite](https://www.postgresql.org/docs/current/catalog-pg-rewrite.html)、[pg_constraint](https://www.postgresql.org/docs/current/catalog-pg-constraint.html)。読み取りはこれらの行を比べる。
- [Overview of Event Trigger Behavior](https://www.postgresql.org/docs/current/event-trigger-definition.html)。それぞれのコマンドが起こすイベントについて。
- [PostgreSQL Error Codes](https://www.postgresql.org/docs/current/errcodes-appendix.html)。`42P01` について。
- 利用者向けの説明：[docs/reference/apply.ja.md](../reference/apply.ja.md#apply-の実行中にスキーマが変わったとき)

<!-- i18n-source: ADR-0082-name-the-cause-in-the-errors-where-the-transaction-of-an-apply-or-an-event-trigger-acts.md sha256:03d7167e6fb95db0b59d8e0cf0c6dc243e988fe40960f8d4c3e0327a0a18a29e -->
