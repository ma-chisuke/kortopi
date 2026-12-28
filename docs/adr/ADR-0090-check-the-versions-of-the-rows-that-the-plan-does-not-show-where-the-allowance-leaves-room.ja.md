---
status: accepted
date: 2026-12-28
---

# ADR-0090: 許容分が余地を残すところでは、計画が示さない行の行バージョンを確かめる

## 背景と課題

ADR-0084 は、apply の各木でデータベースが数えた更新を、上の側の範囲に収める。
ADR-0088 は、その範囲の中に、外部キーの `ON UPDATE CASCADE`・`SET NULL`・`SET DEFAULT` の動作の許容分を、apply の書き込みが書いた行で数える。
ADR-0089 は、apply の更新より先に書かれ、更新の順番が何も与えない行の数を1増やす。
許容分は、動作が行を書くと見込めるところで、その行に動作を数える。ところが、ある書き込みが動作からその書き込みを奪うことがある。そうした書き込みをするのは、次のトリガーである。最初の動作と一緒に2つめのキーの列を書く `BEFORE UPDATE` のトリガーと、動作の更新を飛ばす `BEFORE UPDATE` のトリガー。計画が変えない共有の列を変える、参照先のテーブルのトリガー。複数のキーの列を、その動作より前に1回の書き込みで変えるトリガー。
このとき動作は行を見つけず、範囲に余地ができ、その中に収まるほかの行の書き込みがコミットする。
ADR-0084・ADR-0088・ADR-0089 は、これを受け入れる結果として挙げる。
issue 240 はそのうち5つを項目 1 から 5 として報告し、issue 243 はさらに2つを報告する。apply の更新より前に更新する行を書くほかの書き手（項目 1）と、テーブルを書き換えるイベントトリガーである。後者は、数が示す更新なしで、着いた行に別の行バージョンを与える（項目 2）。
どれでも apply は終了コード 0 でコミットし、計画が示さない行の変更が残る。

issue 240 の項目 1：

```sql
CREATE SCHEMA app;
CREATE TABLE app.a (id int PRIMARY KEY, code text NOT NULL UNIQUE);
CREATE TABLE app.b (id int PRIMARY KEY, first text REFERENCES app.a (code) ON UPDATE CASCADE,
  second text REFERENCES app.a (code) ON UPDATE CASCADE, note text);
INSERT INTO app.a VALUES (1, 'x'), (2, 'z');
INSERT INTO app.b VALUES (1, 'x', 'x', 'n'), (99, 'z', 'z', 'n');
CREATE FUNCTION app.touch() RETURNS trigger LANGUAGE plpgsql AS $$
  BEGIN UPDATE app.b SET note = note || '+' WHERE id = 99; RETURN NULL; END $$;
CREATE TRIGGER b_touch AFTER UPDATE OF first ON app.b FOR EACH ROW
  WHEN (OLD.first IS DISTINCT FROM NEW.first) EXECUTE FUNCTION app.touch();
CREATE FUNCTION app.second() RETURNS trigger LANGUAGE plpgsql AS $$
  BEGIN NEW.second := NEW.first; RETURN NEW; END $$;
CREATE TRIGGER b_second BEFORE UPDATE OF first ON app.b FOR EACH ROW
  WHEN (OLD.first IS DISTINCT FROM NEW.first) EXECUTE FUNCTION app.second();
```

宣言は、`app.a` の行 1 にコード `y` を、`app.b` の行 1 に値 `y`・`y`・`n` を与える。
トリガー `b_second` は、最初のキーの動作と一緒に新しいコードを `second` に書く。そのため、2つめのキーの動作は行を見つけない。
行 1 の更新は1回であり、許容分は2を数える。残りに `b_touch` による行 99 の更新が収まる。データベースは `app.b` に2つの更新を数え、計画は0から2を許す。

計画どおりに書いた apply を止めずに、許容分の余地の中で計画が示さない行を書く書き込みを止めるには、apply はどうすればよいか。

## 判断の基準

- apply は、計画が示す行だけを削除し更新する（ADR-0080）。数の検査がその文を支える（ADR-0084）。
- 計画どおりに書いた apply はコミットする。
- ADR-0084・ADR-0088・ADR-0089 の範囲は変えない。それらが止める apply は、どれも今も止まる。
- kortopi は、セッションの一時テーブルだけを作り、ほかは作らない（ADR-0010）。
- 検査の往復を増やさず、ロールが持たない権限のために apply を止めない。

## 検討した選択肢

- 限界を分かっている限界のまま残す
- 許容分の計算を締める
- 計画が示さない行の行バージョンを控え、書き込みのあとで読む
- 書かれた行を `age(xmin)` だけで見分ける
- 控えなしで、`xmin` を apply のトランザクションと比べる
- すべての行の照合キーを控える
- 範囲が余地を残さないところも含めて、すべての木を確かめる

## 決定

採用：「計画が示さない行の行バージョンを控え、書き込みのあとで読む」。ヒープでは、削除、更新、ほかのパーティションへの移動のどれも、トランザクションから見える行バージョンをその行の場所に残さない。そのため apply は、書き込みのあとで、控えた行のうちトランザクションが削除または更新したものをすべて見分けられる。何がそれを書いたかも、範囲にどれだけ余地があったかも問わない。issue 240 の項目 1 から 5 と、issue 243 の項目 2 は止まる。範囲は今のままである。新しい停止は4つある。1つめは、最初の書き込みのあとで検査する木のリレーションを書き換えるコマンドである。2つめは、最初の書き込みのあとで検査する木のパーティションを変えるコマンドである。3つめは、最初の書き込みより前の検査する木への書き込みである。4つめは、apply の最初の書き込みのあとでほかのセッションが検査する木に接続するパーティションである。

決まりは次のとおりである。

- 検査する木は、頂点のパーティションテーブル、またはパーティションでないテーブルで表す木である。そのうち、許容分の書き留める一時テーブル（ADR-0088）を持つ宣言したテーブルを含み、`allow_unplanned_changes` が挙げないものを検査する。ロールは頂点を全体として、名前で読めなければならない。つまり、頂点のスキーマへの `USAGE` と頂点への `SELECT` を持ち、頂点に行単位セキュリティが効いていないことである。計画が行を書く木の宣言したテーブルも、それぞれ全体を読めなければならない（ADR-0089）。控えは、それらの行をシステム列で見分けるからである。外部テーブルを含む木は、深さを問わず検査しない。頂点を通した読み取りは外部のサーバーに届き、`tableoid` の条件はそこでの読み取りを防がない。ほかの木は、以前のとおり数だけで範囲に照らす。
- 控え。検査する木ごとに1つの `CREATE TEMPORARY TABLE ... ON COMMIT DROP AS` が、頂点を通して読んだ木のすべての行の `tableoid`・`ctid`・`xmin` を控える。この文は apply の最初の書き込みの往復の中で、その選択の直後、許容分の書き留める一時テーブルとその書き込みの文より前に動く。除くのは、計画が書くと示す行である。木の宣言したテーブルそれぞれでその更新が書く行、削除する apply ではその削除が削除する行と、削除の波及が削除または変更する木の行（ADR-0039）がそれにあたる。挿入は行を足すだけなので、除く対象にならない。同じ文は、木のリレーションごとに1行を記録する。その行が持つのは、ファイルノード（`pg_relation_filenode`）と、控えまでにデータベースがそのリレーションでトランザクションについて数えた更新と削除から、トランザクションの開始時の数を引いたものである。開始時の数は、そのときリレーションがどの木にあったかを問わず、リレーションで引く。木のリレーションは、トランザクションの中で `pg_inherits` から頂点を起点に読む。この読み取りが見るのは、apply のスナップショットと、そのあとに自身のトランザクションが変えたものである。木の問い合わせと同じく、切り離し待ちのパーティションは除く。控えはこれと並べて、最新のカタログが木に持つリレーションも、ファイルノードと数とともに記録し、トランザクションから見えるかどうかで各リレーションに印を付ける。頂点を通したスキャンは最新のカタログのとおりにパーティションを探すので、スナップショットのあとでほかのセッションが接続や作成をしたパーティションの行も読むからである。パーティションテーブルの木では、控えのすぐ前の専用の文が、頂点の `pg_partition_tree` でそれらを読み、もう1つの `CREATE TEMPORARY TABLE ... ON COMMIT DROP AS` に入れる。PostgreSQL がスキャンするパーティションを決めるのは文の計画を立てるときであり、その文が `pg_partition_tree` を読むまでに、ほかのセッションがパーティションを接続しうる。そのため、控えそのものの読む一覧には、スキャンで行を読まなかったパーティションが入りうる。直前の文は、挙げた各パーティションに `ACCESS SHARE` を取るので、スキャンはそのどれも読む。2つの文のあいだにほかのセッションが加えたパーティションは、どちらの一覧にもない。控えを書き留める一時テーブルより前に置くのは、書き留める一時テーブルの文で発火するイベントトリガーを控えのあとで動かし、その書き込みを控えた行への書き込みにするためである。issue 240 の項目 1 では、列の比較を省くと次のとおりである。

  ```sql
  CREATE TEMPORARY TABLE pg_temp."kortopi_5" ON COMMIT DROP AS
  SELECT t.tableoid AS rel, t.ctid AS tid, t.xmin AS xm, NULL::pg_catalog.oid AS node, NULL::pg_catalog.int8 AS upd, NULL::pg_catalog.int8 AS del, NULL::pg_catalog.bool AS seen
  FROM ONLY "app"."b" AS t
  WHERE NOT EXISTS (SELECT FROM (SELECT s.tableoid, s.ctid FROM ONLY "app"."b" AS s LEFT JOIN pg_temp."kortopi_2" AS d ON d."id" OPERATOR("pg_catalog".=) s."id"
    WHERE (d.ctid IS NOT NULL AND (/* a compared column differs */))) AS o(rel, tid)
    WHERE o.rel OPERATOR(pg_catalog.=) t.tableoid AND o.tid OPERATOR(pg_catalog.=) t.ctid)
  UNION ALL
  SELECT r.rel, NULL, NULL, pg_catalog.pg_relation_filenode(r.rel), pg_catalog.pg_stat_get_xact_tuples_updated(r.rel), pg_catalog.pg_stat_get_xact_tuples_deleted(r.rel), r.seen
  FROM (SELECT n.rel, true FROM (SELECT 16397::pg_catalog.oid AS rel) AS n(rel)) AS r(rel, seen)
  ```

- 読み取り。最後の書き込みのあと、数と許容分を読む往復の中で、検査する木ごとに1つの問い合わせが次のものを数える。ファイルノードを保ったリレーションで、木がもう `tableoid` と `ctid` の場所にその `xmin` で持たない控えた行。これは `tableoid` と `ctid` での左外部結合で読み、`xmin` はフィルタとして比べる。ファイルノードが変わった、控えた行のリレーション。その控えた行はどれも書かれたものと数える。トランザクションから見た今の木と、控えがトランザクションから見えたものとして持つリレーションの、一方にだけあるリレーション。これは控えと同じく `pg_inherits` から読む。最新のカタログでは木にあり、控えのどちらの一覧にもないリレーション。これは頂点の `pg_partition_tree` で読む。この関数はスナップショットではなく、PostgreSQL が文のために探すのと同じ方法でパーティションを探す。頂点の名前を `to_regclass` で引いて、今も頂点が見つかるかどうか。そして、控えより前に記録した数である。
- PostgreSQL のテーブルの既定のアクセスメソッドであるヒープでは、更新は行の新しいバージョンを別の場所に作り、削除は何も残さない。トランザクションの書き込みが置き換えたバージョンは、そのトランザクションからは見えず、コミットまで自分の場所を保つ。そのため、ほかのバージョンがその場所を取ることはない。ほかのパーティションへの移動は、削除と挿入である。したがって、トランザクションが削除、更新、移動した控えた行は、控えた場所に、読み取りから見えるバージョンを残さない。行のロック（`FOR UPDATE` や、外部キーの `FOR KEY SHARE`）はバージョンを保ち、サブトランザクションがロールバックした書き込みも保つ。apply の実行中にコミットするほかのセッションの書き込みは、`REPEATABLE READ` のスナップショットから見えない。そのため、読み取りがそれをトランザクションの書き込みと取り違えることはない。
- ファイルノードなしで行バージョンを信用しない理由：`CLUSTER` は各行の `xmin` を保ち、インデックスの順に並んだテーブルでは各行を元の場所に戻す。リレーションを書き換えるコマンドは、トランザクションだけが見たバージョンも含めて、バージョンを置き直す。そのため、控えた場所に同じ `xmin` の別のバージョンが立ちうる。トランザクション自身が控えより前に挿入し、控えのあとで更新した行は、どちらのバージョンもトランザクションの `xmin` を持つ。そこで、ファイルノードが変わったリレーションは、その控えた行をすべて書かれたものと数える。書き換えを伴う `ALTER TABLE`、`CLUSTER`、`ALTER TABLE ... SET TABLESPACE` は、値を変えるかどうかにかかわらず、ファイルノードを変える。`TRUNCATE` もそれを変える。ただし、トランザクションがそのリレーションへ新しいファイルノードを先に与えたときは別である。先の `TRUNCATE` がそれを与える。そのときの `TRUNCATE` はリレーションをその場で空にし、ファイルノードを保つ。そのあとの挿入は、控えた場所にトランザクションの `xmin` で行を置きうる。読み取りはその行を控えた行とみなす。これは結果に挙げる限界である。書き換えの要らない `ALTER TABLE`（`text` から長さのない `varchar` への変更など）は、ファイルノードとすべてのバージョンを保つ。
- リレーションを比べる理由：読み取りは木を控えた行とだけ結合する。控えのあとでトランザクションが接続したパーティションは、どの控えにもない行を持ち込み、余地の中のその行の書き込みはコミットしてしまう。切り離しや削除をしたパーティションは控えた行を持ち去り、読み取りはそれを書かれた行か書き換えと数えてしまう。そこで、木のリレーションが1つでも増減すると apply は止まり、何が起きたかを言う行を出す。`pg_inherits` の2つの読み取りは、どちらもスナップショットとトランザクションの変更だけを見る。そのため、2つの違いはトランザクション自身の変更である。
- 最新のカタログとも比べる理由：apply の実行中に、ほかのセッションが木にパーティションを接続しうる。デフォルトパーティションのない木では、`ATTACH PARTITION` がパーティションテーブルに取るのは `SHARE UPDATE EXCLUSIVE` までであり、控えの `ACCESS SHARE` はそれを妨げない。トランザクションは `pg_inherits` にそのパーティションを見ないが、その文はそれを見つけうる。控えより前にほかのセッションが接続または作成したパーティションは、控えが記録する最新のカタログの一覧にあり、その行も控えに入る。そのため、木のほかの部分と同じく確かめられる。控えのあとにほかのセッションがコミットしたものは、どちらの一覧にもなく、その行も控えにない。止めなければ、トランザクションによるその行の書き込みは余地の中で通ってしまう。そうしたパーティションは、ほかのセッションを挙げる行で apply を止め、もう一度 apply するよう勧める。次の apply はその行を控えるからであり、ほかのセッションの変更について ADR-0082 のエラーが示すのと同じ助言である。この行は、ほかのセッションがパーティションを接続したと言う。下のとおり、ほかのセッションの `CREATE TABLE ... PARTITION OF` は控えのあとでは待つからである。
- 控えからあとでは、ほかのセッションによるそれ以外のパーティションの変更が、どれもコミットを待つ。控えの `ACCESS SHARE` は、次のコマンドが要するロックを妨げる。`CREATE TABLE ... PARTITION OF`、`CONCURRENTLY` のない `DETACH PARTITION`、`DROP TABLE`、デフォルトパーティションのある木への `ATTACH PARTITION` である。`DETACH PARTITION ... CONCURRENTLY` の2つめのトランザクションは、apply のスナップショットを待つ。控えより前の apply は、宣言しない木の頂点にも、宣言が挙げないパーティションにもロックを持たない。そのため、そのあいだはほかのセッションがそれらを変えうる。ほかのセッションが切り離しや削除をしたパーティションは、控えより前に木を出る。トランザクションによるそのリレーションの書き込みは、そのリレーション自身の数に照らされる。作成や接続をしたパーティションは、上のとおり控えに入る。
- 控えより前の期間。控えより前のトランザクションの更新や削除は、控えが見る行を変え、それを示す行バージョンはない。そうした書き込みをしうるのは、apply が最初の書き込みより前に作る一時テーブルで発火するイベントトリガーである。控えの記録する数がそれを示す。数は控えの文の中で読むので、その文の `ddl_command_start` のイベントトリガーがスキャンより前に書いたものも含む。スキャンのあとに動くものは控えた行を変え、読み取りがそれを見つける。数はサブトランザクションがロールバックした書き込みも含むので、そうした書き込みでも apply は止まる。控えより前にトランザクションが挿入した行は控えに入り、ほかに何もそれを書き直さない限り通る。データベースは `TRUNCATE` を削除として数えないので、控えより前のものも見えない。それとそのあとの挿入が残した行を控えは取る。ADR-0084 の数もそれを見ない。
- 停止。範囲を外れた木は、以前のとおり範囲の行を保つ。範囲に収まる検査する木で、読み取りが次のどれかを見つけたものは、数の1つのエラーの中に自分の行を得る。控えより前の書き込み、パーティションの変更、書き換え、書かれた行、ほかのセッションが接続したパーティションである。複数あるときは、この順に優先する。トランザクションの原因は次の apply でも起きるが、ほかのセッションのパーティションは起きないので、前者を先にする。

  ```text
  kortopi: table app.b: the database counted 1 update in the transaction of the apply before its first write, which an event trigger that fires for a temporary table of the apply can make, also in a block that it rolls back, so the apply cannot tell which rows were written
  kortopi: table app.b: the transaction of the apply attached, detached, created, or dropped a partition in the tree of the table after its first write, so the apply cannot tell whether it changed rows that the plan does not show
  kortopi: table e.r: the transaction of the apply rewrote the table after its first write, as CLUSTER, TRUNCATE, ALTER TABLE ... SET TABLESPACE, and an ALTER TABLE that changes the type of a column can, so the apply cannot tell whether it changed rows that the plan does not show
  kortopi: table app.b: the transaction of the apply deleted or updated 1 row that the plan does not show, within the updates that foreign keys "b_first_fkey" (ON UPDATE CASCADE) and "b_second_fkey" (ON UPDATE CASCADE) can make: the database counted 2 updates, and the plan allows from 0 to 2
  kortopi: table app.b: another session attached a partition to the tree of the table after the first write of the apply, and the apply did not save the rows of that partition, so it cannot tell whether its transaction changed them
  ```

  パーティションに分けた木の書き換えの行は、`the table, or a partition of it,` と言う。エラーの最後の行は原因を挙げ、書かれた行の行がキーを挙げるときは外部キーの `ON UPDATE` の動作を加え、テーブルを `allow_unplanned_changes` に挙げるよう勧める。挙げた木は検査から外れる。初めの3つの行は、行が変わったかどうかを見分けられない。そのため最後の行は、それらについて、データベースが計画を超えて行を削除または更新したとは言わない。代わりに、apply のトランザクションがテーブルを変えたので、計画が示さない行を削除したか更新したかを apply は見分けられないと言う。ほかの行があれば、まずそれらが示すことを言い、そのあとにこのことを言う（ADR-0083）。そうしたテーブルが1つのときは `another table` と言い、複数のときは `other tables` と言う。書き換えの行とパーティションの変更の行は、そのコマンドを apply のトランザクションの中ではなく、apply の前かあとに動かす手順を加える。すべての行がほかのセッションのパーティションの行であるときは、最後の行は、apply の最初の書き込みのあとでほかのセッションがテーブルにパーティションを接続したと言う。そして、もう一度 apply することと、スキーマの変更を apply の実行中ではなくその前にすることを勧める。ほかの種類の行と並ぶときは、それらの行が示すことのあとにこれを加え、それらの行の手順を示す。
- 読み取りは頂点を名前で見つける。控えのあとでトランザクションが頂点の名前を変える、ほかのスキーマへ移す、削除するときは、読み取りが失敗する。トランザクションかほかのセッションが頂点のスキーマの名前を変えたときも同じである。そのエラーは起きたことを言い、ADR-0082 のエラーと同じく、それをするものを探すよう勧める。PostgreSQL のエラーがどの名前を見つけなかったかを示すのはメッセージの中だけであり、その語は `lc_messages` に従う。そのため助言は、apply の確かめる木が1つならその頂点を挙げ、そうでなければすべての頂点を `one of the tables` として挙げる。そのあとでほかのテーブルがその名前を取ったときは、読み取りはそのテーブルを読んでしまう。そこで読み取りは、名前が見つけるものを控えが読んだ頂点と比べ、違えば同じ助言で apply を止める。控えはコミットまで頂点に `ACCESS SHARE` を持つので、そのあいだにほかのセッションが頂点の名前を変える、移す、削除することはない。ただし、ほかのセッションは頂点にパーティションを接続でき、そのときは上のとおり apply が止まる。
- 控えや読み取りのほかのエラーで、自分の助言を持たないものは、計画の示さない行の検査のために、その文がテーブルの木をそのテーブルを通して名前で読むと言う。トランザクションが頂点の名前の下にビューを置いた場合（ビューは `tableoid` を持たない）や、ほかのセッションが木に外部テーブルを接続し、文がそのサーバーに届いた場合がそうである。そのエラーは、apply の開始のあとで apply のトランザクションかほかのセッションがテーブルかそのパーティションを変えた可能性があるとも言う。そして、もう一度 apply するか、テーブルを `allow_unplanned_changes` に挙げるよう勧める。次の apply はそのときの木を読み、外部テーブルを含む木を外す。挙げた木は検査から外れる。権限の不足、直列化の失敗、デッドロックは自分の助言を保ち、ロックのタイムアウトとキャンセルも保つ。

| 場合 | 以前 | 今 |
|---|---|---|
| issue 240 の項目 1、最初の動作と一緒に2つめのキーの列を書くトリガー | コミットする | 止まる：`deleted or updated 1 row ..., within the updates that foreign keys "b_first_fkey" (ON UPDATE CASCADE) and "b_second_fkey" (ON UPDATE CASCADE) can make: the database counted 2 updates, and the plan allows from 0 to 2` |
| issue 240 の項目 2、動作の更新を飛ばすトリガー | コミットする | 止まる：`deleted or updated 1 row ..., within the updates that foreign key "b_a_code_fkey" (ON UPDATE CASCADE) can make: the database counted 2 updates, and the plan allows from 1 to 2` |
| issue 240 の項目 3、参照先のテーブルのトリガーが変える列を共有する2つのキー | コミットする | 止まる：`deleted or updated 1 row ..., within the updates that foreign keys "b_ab" (ON UPDATE CASCADE) and "b_at" (ON UPDATE CASCADE) can make: the database counted 3 updates, and the plan allows from 1 to 3` |
| issue 240 の項目 4、トリガーが挿入する行と更新する行の横の、2つのキーが着く削除する行 | コミットする | 止まる：`deleted or updated 1 row ..., within the updates that foreign keys "b_a_code_fkey" (ON UPDATE CASCADE) and "b_c_code_fkey" (ON UPDATE CASCADE) can make: the database counted 3 updates or moves to another partition, and the plan allows from 1 to 3` |
| issue 240 の項目 5、別々のグループの2つのキーの列を変える、トリガーの1回の書き込み | コミットする | 止まる：`deleted or updated 1 row ..., within the updates that foreign keys "b_one" (ON UPDATE CASCADE) and "b_two" (ON UPDATE CASCADE) can make: the database counted 3 updates, and the plan allows from 1 to 3` |
| issue 243 の項目 1、宣言が挙げない列での、更新する行のほかの書き手 | コミットする | コミットする |
| issue 243 の項目 2、ほかの行の更新の横で、テーブルを書き換えるイベントトリガー | コミットする | 止まる：`rewrote the table after its first write, ...` |

どのエラーも数のエラーの1行であり、`table <name>: the transaction of the apply` に続く。書かれた行の行では `...` は `that the plan does not show` を表し、書き換えの行では上の行の残りを表す。

issue 243 の項目 1 はコミットのまま残る。トリガーが書く行は `app.b` の行 1 であり、計画がこれを更新するので、控えはこの行を除く。書き込みが変えるのは列 `v` であり、宣言はこれを挙げず、コミット前の検査も読まない。ADR-0080 は、apply が削除し更新する行を計画が示すものに限り、行 1 はその1つである。そうした行の列を確かめるには、計画が更新するすべての行のすべての列の値が要る。それは下の照合キーの選択肢であり、しかもそれ以上を要する。

これは ADR-0084・ADR-0088・ADR-0089 を詳しくするものであり、どれも書き換えない。

- ADR-0084 の次の文。

  > 悪い点：`ON UPDATE` の動作が宣言したテーブルに着く4つの場合に、更新の範囲は緩いままである。どれも決まりが挙げる場合である。[...] 計画が示さない行は、その範囲の中で変わりうる。

  範囲は緩いままだが、検査する木では、計画が示さない行はその中で変われない。例外は、トランザクションが挿入した行と、トランザクションの `TRUNCATE` で消えたあと挿入で戻った行であり、結果に挙げる。
- ADR-0088 の、参照元のテーブルの `BEFORE UPDATE` のトリガー、共有の列を変える参照先のテーブルのトリガー、更新が行を動かしうる木の3つの結果。どれも、余地の中の計画を超える書き込みをコミットさせる。検査する木では、計画が示さない行へのそうした書き込みは止まる。
- ADR-0089 の2つ。テーブルを書き換えるコマンドの結果（「数が示す、別の行の計画を超える更新がその中でコミットする」）と、それが挙げる限界（複数のキーの列を変えるトリガーの1回の書き込み）である。検査する木では、どちらも止まる。更新する行のほかの書き手の結果は残る。その行は計画が示すものだからである。

### 結果

- 良い点：issue 240 の項目 1 から 5 と issue 243 の項目 2 が止まる。範囲に収まる検査する木で計画が示さない行を書く書き込みも、何がそれをしたかにかかわらず止まる。トリガー、ルール、イベントトリガー、文が評価する関数のどれでもよい。そうした行の削除も止まり、トリガーがそのキーで行を挿入し直す場合も止まる。宣言したパーティションの木で、宣言が挙げないパーティションの行を書く書き込みも止まる。
- 良い点：ADR-0084・ADR-0088・ADR-0089 の範囲は変わらず、それらが止めた apply はどれも同じエラーで今も止まる。
- 良い点：余地の中でトリガーが挿入する行と、挿入して更新する行、控えのあとでトリガーのブロックがロールバックする書き込み、計画が示すとおりに削除の波及が書く行は、以前のとおりコミットする。
- 良い点：設定が挙げる木は以前のとおりコミットする。余地が意図したものであるところでは、テーブルを挙げることが逃げ道になる。
- 悪い点：issue 243 の項目 1 はコミットのまま残る。計画が更新する行を、宣言が挙げない列で書く書き込みは、控えた行への書き込みではない。削除の波及が変更する行への余地の中の書き込みも同じである。`SET NULL` が変更する行などであり、宣言がその行を持たなければ、宣言が挙げる列も含めてどの列でもよい。控えはその行を計画が示す行として除き、コミット前の検査は宣言した行しか読まないからである。
- 悪い点：検査が外す木の行は、ADR-0088 と ADR-0089 の限界の中に残る。そうした木は3つある。まず、頂点を全体として、名前で読めない木である。ロールが列ごとの権限しか持たない場合、頂点のスキーマへの `USAGE` を持たない場合、頂点に行単位セキュリティが効いている場合がそれにあたる。次に、計画が書き、ロールが全体を読めない宣言したテーブルを持つ木、そして外部テーブルを含む木である。外部テーブルの中の行は、どの数にも入らない（ADR-0084）。
- 悪い点：控えのあとでトランザクションが挿入した行は控えに入らない。更新が行を動かしうる木では、トリガーが削除した着いた削除する行の代わりに、トリガーが挿入した行を apply が削除する書き込みが、今も余地の中でコミットする（ADR-0088）。テーブルは宣言のとおりに終わる。
- 悪い点：データベースは `TRUNCATE` を削除として数えない。控えより前の `TRUNCATE` と挿入は、控えが取る行を、見えないまま変える。控えのあとでは、トランザクションが先に新しいファイルノードを与えたリレーションの `TRUNCATE` が、そのリレーションをその場で空にする。先の `TRUNCATE` がそうしたファイルノードを与える。そのあとの挿入は、変わった行を同じ `xmin` で控えた場所に戻しうる。apply はそれを余地の中でコミットする。PostgreSQL 15 から 18 のテストがそれを示した。
- 悪い点：控えのあとで検査する木のリレーションを書き換える、トランザクションの中のコマンドは、値を変えるかどうかにかかわらず apply を止める。書き換えを伴う `ALTER TABLE`、インデックスの順に並んだテーブルのものも含む `CLUSTER`、`ALTER TABLE ... SET TABLESPACE` である。`TRUNCATE` も止め、木のパーティションを接続、切り離し、作成、削除するコマンドも止める。計画どおりに書き、以前はコミットした apply も、設定がテーブルを挙げるかコマンドを apply の前かあとに動かすまでは、こうして止まる。控えのあとのトランザクションによる頂点の名前の変更・移動・削除と、そのスキーマの名前の変更は、読み取りのエラーで apply を止める。ほかのテーブルが頂点の名前を取ったときも同じである。
- 悪い点：apply の最初の書き込みのあとでほかのセッションが検査する木に接続したパーティションは apply を止める。以前はコミットした。控えはそのパーティションの行を持たないので、止めなければ、トランザクションによるその行の書き込みが余地の中で通ってしまう。エラーはもう一度 apply するよう勧める。次の apply はそのパーティションの行を控える。最初の書き込みより前にほかのセッションが接続または作成したパーティションは控えに入り、木のほかの部分と同じく確かめられる。
- 悪い点：最初の書き込みより前の検査する木での更新や削除は apply を止める。apply の一時テーブルで発火するイベントトリガーの書き込みがそれにあたる。そのブロックがロールバックする書き込みも含む。数はそれを見分けられない。そうした書き込みは、以前は余地を使うか、apply を止めた。
- 悪い点：最初の書き込みは、検査する木ごとに `CREATE TABLE AS` を1つ多く動かし、パーティションテーブルの木ではさらにもう1つ動かす。それぞれが DDL コマンドのイベントトリガーを発火させ、控えは木をスキャンする。一時テーブルは、計画が示さない木の行ごとに1行を持ち、書き込みのあとの読み取りがそれを木と結合する。測ったのは、コンテナの PostgreSQL 15 から 18 を、ノートパソコンで4つ同時に負荷 3 から 4 で動かしたときである。200,000 行のうち 150,000 行の控えは、テーブルで 101 から 120 ms、パーティションテーブルで 113 から 226 ms かかった。読み取りは、それぞれ 54 から 70 ms と 65 から 228 ms かかった。別の測定もある。`ON UPDATE` の動作が着く、64 のパーティションに 400,000 行を持つ木で、10 行の宣言したパーティションを apply した。PostgreSQL 15 と 18 で 618 から 801 ms かかり、検査のないときの 162 ms と 251 ms より 420 から 580 ms 長かった。費用は、計画の行ではなく木の行とともに増える。
- 悪い点：控えは最初の書き込みで木のすべてのリレーションに `ACCESS SHARE` を取り、宣言が挙げないパーティションにも取り、コミットまで保つ。最初の書き込みは、そこでほかのセッションの `ACCESS EXCLUSIVE` のロックを、`--lock-timeout` の範囲で待ちうる。逆に、頂点かそうしたパーティションに `ACCESS EXCLUSIVE` を要するほかのセッションのコマンドは、apply のコミットを待つ。`CREATE TABLE ... PARTITION OF` がその例であり、apply がそのリレーションに何も書かないときも待つ。以前は待たなかった。一方がこうして他方を待ち、他方も一方を待つと、PostgreSQL はその一方を終わらせる。そのセッションが宣言したパーティションのロックを持つ場合などである。そのとき apply はデッドロックのエラーで終わりうる。そのエラーはもう一度 apply することを勧める。レビューのテストがそれを示した。宣言したパーティションのロックを `SHARE` モードで持ち、頂点に `ACCESS EXCLUSIVE` のロックを求めるテストである。
- 良い点：検査は往復を増やさず、セッションの一時テーブルのほかに何も作らない。検査に要る読み方ができない木は、拒まずに外す。要るのは、頂点のスキーマへの `USAGE`、頂点への `SELECT`、頂点に行単位セキュリティが効いていないこと、計画が行を書く木の宣言したテーブルそれぞれへの `SELECT` である。そのため、足りない権限のために失敗する apply はない。
- 悪い点：この理由づけはヒープについてのものである。ほかのテーブルアクセスメソッドは確かめていない。

### 確認の方法

テストが決まりを支え、`make check-all` がそれを PostgreSQL 15 から 18 で動かす。

- `internal/postgres` の `TestApplyCountsTheActionsOnUpdate` は、上の行で止まる issue 240 の項目 1 から 5 と issue 243 の項目 2 を持つ。コミットする issue 243 の項目 1 と、次の停止も持つ。
  - 宣言したパーティションの余地の中での、宣言が挙げないパーティションの行の書き込み
  - 更新で行の動きうる木の組の余地の中での、計画が更新せずトリガーの挿入し直す宣言した行の削除
  - 最初の書き込みより前の行の更新。先の一時テーブルの終わりに動くイベントトリガーによるもので、そのブロックがロールバックするものも含む。控えそのものの開始時に動くものも持つ
  - 控えのあとでテーブルを書き換えるイベントトリガー。ほかの行の書き込みがある場合とない場合、値を変えない型の変更による場合、インデックスの順に並んだテーブルの `CLUSTER` を持つ。行を元のとおりに挿入し直す `TRUNCATE` も持つ。テストがその場に作るテーブルスペースへの `ALTER TABLE ... SET TABLESPACE` も持つ。そのテーブルスペースの場所は空であり、`allow_in_place_tablespaces` がそれを許す
  - 計画が示さない行の横で、テーブルを書き換える列の型の変更
  - 控えのあとでパーティションを接続し、余地の中でその行を更新するイベントトリガーと、控えのあとでパーティションを切り離すか削除するイベントトリガー
  - 控えのあとで頂点の名前を変えるイベントトリガー。読み取りのエラーがそれを説明する。頂点の名前でほかのパーティションテーブルを作るイベントトリガーも持ち、そのテーブルに頂点のパーティションを接続する場合も持つ。頂点の名前の下にビューを置くイベントトリガーも持ち、その読み取りのエラーはもう一度 apply するよう勧める
  - 1つの検査する木での計画が示さない行の書き込みと、ほかの木でイベントトリガーが切り離すパーティション。最後の行は `another table` と言う

  次のコミットも持つ。余地の中で行を挿入するトリガーと、行を挿入して更新するトリガー。トリガーのブロックがロールバックする、計画が示さない行の更新。設定が挙げる木。`--allow-delete` の apply で `ON DELETE SET NULL` が書く行。書き換えの要らない型の変更。計画がすべての行を更新するテーブルを書き換える型の変更。ほかの場合は、以前のとおりコミットするか止まる。
- `internal/postgres` の `TestApplyCountsTheActionsOnUpdateForALimitedRole` は、issue 240 の項目 2 の場合を持つ。テーブルへの権限を持つロールでは止まり、列ごとの権限だけを持つロールではコミットする。
- `internal/postgres` の `TestApplyChecksNoTreeThatItMayNotRead` は、宣言したパーティションの余地の中での、宣言が挙げないパーティションの行の書き込みを持つ。頂点を読めるロールでは止まる。頂点のスキーマへの `USAGE` を持たないロール、頂点への `SELECT` を持たないロール、頂点に行単位セキュリティが効いているロール、外部テーブルのパーティションを持つ木ではコミットする。
- `internal/postgres` の `TestTheRelationsOfATreeInTheTransaction` は、`REPEATABLE READ` のトランザクションの中で、リレーションの比較の前提を持つ。スナップショットのあとでほかのセッションが頂点やより深い段に接続したパーティションを、`pg_inherits` の読み取りは示さず、`pg_partition_tree` は示す。トランザクション自身が接続、切り離し、作成、削除したものは、どちらも示す。切り離し待ちのパーティションは、どちらも除く。
- `internal/postgres` の `TestApplyChecksAPartitionThatAnotherSessionAdds` は、ほかのセッションが木にパーティションを加えるあいだに apply を動かす。控えより前の接続と作成ではコミットし、デフォルトパーティションのある木への接続でもコミットする。余地の中でその行をトリガーが更新する接続では、書かれた行の行で止まる。控えのあとの接続では、頂点への接続でもパーティションのパーティションへの接続でも、ほかのセッションの行で止まり、次の apply はコミットする。
- `internal/postgres` の `TestBoundsErrorOfTheVersions` は、いくつかの種類の行に対するエラーの最後の行を持つ。`TestVersionsGoneAdvice` は、頂点を見つけない読み取りの助言を、木が1つの場合と2つの場合について持つ。`TestVersionsAdvice` は、ほかの原因で失敗する控えや読み取りの助言を持ち、名前がドットを含む場合も持つ。
- `cmd/kortopi` の `TestApplyCountsTheReportedCasesCommand` は、issue 240 の項目 1 から 5 と issue 243 の項目 2 を、issue が示すとおりに持つ。それぞれについて、コマンドの出力、終了コード 1、変わらない行を確かめる。

## 選択肢の長所と短所

### 限界を分かっている限界のまま残す

- 良い点：何も変わらず、今コミットする apply は止まらない。
- 悪い点：動作が余地を残すところではどこでも、計画が示さない行の書き込みが ADR-0080 に反してコミットする。

### 許容分の計算を締める

動作が行を書いたとデータベースの示すところでだけ、動作を数える。参照元のテーブルごとに置く apply のトリガーや、トリガーの書き込みを差し引くことで行う。

- 良い点：控えが要らない。
- 悪い点：数は誰が行を書いたかを示さず、kortopi のトリガーはデータベースの中の kortopi 自身のオブジェクトになる（ADR-0010）。
- 悪い点：トリガーが動作から書き込みを奪うところで余地を残さない範囲は、計画が示すとおりに動作が行を書いた apply も止める。issue 220 と issue 221 の場合がそれにあたる。しかも限界ごとに決まりが要る。

### 計画が示さない行の行バージョンを控え、書き込みのあとで読む

- 良い点：何がそれを書いたかにかかわらず、トランザクションが削除、更新、移動したすべての行を見分け、範囲は今のまま残す。
- 良い点：サーバーのシステム列と関数だけを読み、木の頂点のスキーマへの `USAGE` と頂点への `SELECT` のほかに権限が要らない。
- 悪い点：最初の書き込みで検査する木ごとにスキャンを1回、書き込みのあとに結合を1回要する。
- 悪い点：リレーションの書き換え、パーティションの変更、控えより前の書き込み、ほかのセッションが接続するパーティションには、別の検査が要り、それが計画どおりに書いた apply を止める。

### 書かれた行を `age(xmin)` だけで見分ける

`xmin` が apply のトランザクションである行、つまり `age(xmin)` が 0 以下の行は、トランザクションが書いたものとする。

- 良い点：書き込みのあとの読み取りだけで足りる。
- 悪い点：凍結は行の元の `xmin` を保ち、`age` は32ビットの計算である。そのため、`xmin` が 2^31 トランザクションより古い凍結した行は、トランザクションが書いたものに見える。テストは PostgreSQL 15 から 18 でそれを示した（`age` が -2146435796）。
- 悪い点：最初の書き込みより前にトランザクションが挿入した行も、トランザクションの `xmin` を持つ。

### 控えなしで、`xmin` を apply のトランザクションと比べる

書き込みのあとの読み取りが、各行の `xmin` を `pg_current_xact_id()` と apply のサブトランザクションに比べる。

- 良い点：控えが要らない。
- 悪い点：トリガーのブロックが開くサブトランザクションは自分の識別子で書き、`pg_current_xact_id()` はそれを与えない。
- 悪い点：書き込みのあとでは、計画が書く行をほかの行から見分けられない。そのとき宣言した行はテーブルと一致しており、木のほかのテーブルの行には宣言した行がない。
- 悪い点：最初の書き込みより前にトランザクションが挿入した行も、トランザクションの `xmin` を持つ。

### すべての行の照合キーを控える

控えが木のすべての行の照合キーとすべての列の値を持ち、読み取りが書き込みのあとでそれらを比べる。

- 良い点：計画が更新する行の値の変化も見る。issue 243 の項目 1 がそれにあたる。
- 悪い点：すべての値を一時テーブルに写すので、各列の型への `USAGE` が要り、宣言が挙げない列を読む（ADR-0089）。費用は行の幅とともに増える。
- 悪い点：照合キーのない行（宣言が挙げないパーティションの行など）を持つ木は、そうして比べられない。

### 範囲が余地を残さないところも含めて、すべての木を確かめる

- 良い点：もう書く必要のなくなった計画の更新の横で、計画が示さない行を書く書き込みも見る。数はこの2つを互いに取り違える。
- 悪い点：書き込むすべての apply が書くすべての木をスキャンすることになる。余地のない木は、数とコミット前の検査がすでに支えている。

## 補足

- これは [ADR-0084](ADR-0084-check-the-counts-of-the-deletions-and-the-updates-in-every-apply-that-writes.ja.md)、[ADR-0088](ADR-0088-count-the-allowance-of-the-actions-on-update-by-the-rows-that-the-writes-of-the-apply-wrote.ja.md)、[ADR-0089](ADR-0089-count-one-action-on-update-for-a-row-that-the-order-gives-nothing-and-that-was-written-before-the-update-of-the-apply.ja.md) を詳しくする。
- [System Columns](https://www.postgresql.org/docs/current/ddl-system-columns.html)：`tableoid`・`ctid`・`xmin` について
- [Database Object Management Functions](https://www.postgresql.org/docs/current/functions-admin.html#FUNCTIONS-ADMIN-DBOBJECT)：`pg_relation_filenode` と `pg_partition_tree` について
- [Viewing Statistics](https://www.postgresql.org/docs/current/monitoring-stats.html)：トランザクションの数について
- [Preventing Transaction ID Wraparound Failures](https://www.postgresql.org/docs/current/routine-vacuuming.html#VACUUM-FOR-WRAPAROUND)：凍結について
- 利用者向けのリファレンス：[docs/reference/apply.ja.md](../reference/apply.ja.md#トランザクションの数)

<!-- i18n-source: ADR-0090-check-the-versions-of-the-rows-that-the-plan-does-not-show-where-the-allowance-leaves-room.md sha256:0b6191d46ffeb8a96c32dff394c327e325c303a00f6c61d9bd0abe6a95adf714 -->
