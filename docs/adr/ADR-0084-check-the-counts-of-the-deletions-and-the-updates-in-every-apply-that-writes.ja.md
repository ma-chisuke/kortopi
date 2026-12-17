---
status: accepted
date: 2026-12-17
---

# ADR-0084: 書き込みをするどの apply でも削除と更新の数を検査し、書き込みがその行をすでに書かれたものとして見つけたときは先へ進む

## 背景と課題

ADR-0080 は、apply が保証することを提案した。どのテーブルでも、トランザクションについてデータベースが数えた削除と更新は、出力が告げたものを超えない、という保証である。
この文を成り立たせる検査は、この記録に任せている。検査の読み取り、範囲、エラーと、計画が何も削除しない apply で `--max-delete` のエラーがどう読めるかである。

今の検査は、`--allow-delete` 付きで行を削除する apply でだけ動き、最初の削除から数える（ADR-0039）。
別のテーブルの行を削除するか更新する、apply の挿入か更新のトリガーは、終了コード 0 でコミットする。削除のトリガーが同じことをすると、apply は止まる。

同じ検査と、その隣にある書き込みの数（ADR-0026、ADR-0042）に、4つの報告が関わる。

- 計画より少ない行を見つけた apply の書き込みは、結果が宣言のとおりになるときも、apply を止める。`m.plans` の挿入のトリガーが `m.plan_features` の宣言した行を挿入すると、プランを加えるどの apply も止まる。`a.cat` の削除のトリガーが、計画が `a.aa_label` から削除する行を削除すると、apply は止まる。テーブルの名前が `a.zz_label` なら、同じトリガーでもコミットする。削除の順序を名前が決めるからである。
- `allow_unplanned_changes` が挙げるテーブルを、トリガーが `TRUNCATE` で作り直すと、削除する apply は止まる。設定がそのテーブルを挙げないときは、同じ apply がコミットする。トリガーがテーブルにすることを許す設定が、apply を止めさせる。
- 検査のエラーが挙げるテーブルは1つである。トリガーが3つのテーブルに書くデータベースでは、設定が3つとも挙げるまでに、apply が3回失敗する。
- エラーは、挙げても役に立たないところでも、テーブルを `allow_unplanned_changes` に挙げるよう助言する。宣言した行を失ったモード `sync` の宣言したテーブルは、挙げても、コミット前の比較で同じく失敗する。

検査がトランザクションの始めから数えるようになるまで、書き込みの下限は外せない。
モード `upsert` のテーブルでは、照合キーの列への外部キーのカスケードが、宣言にない保存された行を、挿入する宣言した行に変える。そのとき挿入は、自分の行がすでに書かれていることを見つけ、今は挿入の厳密な行数だけが apply を止める。カスケードがした更新は、計画が示さない更新であり、トランザクションのすべての更新を数える検査は、それを見つける。

書き込みをするどの apply も、どう数を検査するのか。テーブルごとに、どの範囲が成り立つのか。apply の書き込みが、自分の行がすでに書かれていることを見つけたとき、何が起こるのか。そのとき、エラーは何を言うのか。

## 判断の基準

- 同じトリガーは、apply のどの書き込みがそれを発火させても、テーブルの名前がどうであっても、同じ扱いを受ける。
- 行が出力の告げたとおりに終わる apply は、止まらない。
- トランザクションの数が、唯一の手がかりである。数で見分けられないところでは apply は先へ進み、どこがそうかをこの記録が述べる。
- 設定が挙げるテーブルは、計画を超えて変わってよい。挙げたことで、挙げなければコミットする apply が止まることはない。
- 1つのエラーが、違うすべてのテーブルを挙げ、その助言は、解決になる手順である。
- すでにある読み取りで足りるところには、読み取りを加えない。

## 検討した選択肢

- 1回の検査でコミットの前にトランザクションの始めから数え、数と比較が結果を保つところでは、少ない行を見つけた書き込みを先へ進ませる
- トランザクションの始めから数え、書き込みの厳密な行数は保つ
- 少ない行を見つけた書き込みを先へ進ませ、検査を広げるのはあとのリリースにする
- 計画がそのテーブルに書く行の数だけ、テーブルごとに更新を余分に許す

## 決定

採用：「1回の検査でコミットの前にトランザクションの始めから数え、数と比較が結果を保つところでは、少ない行を見つけた書き込みを先へ進ませる」。トランザクション全体の数は、トリガーが、その書き込みより先にしたことを見られる。そのため、書き込みは、結果を安全に保つために止まらなくてよくなる。無駄な停止は、抜けを塞ぐのと同じ変更で終わる。この抜けとは、挿入や更新のトリガーの書き込みを、どの検査も数えていなかったことである。
これは、ADR-0080 の保証の2つ目の文を実行する。違うところは、最後の決まりに挙げる。そして、ADR-0026・ADR-0027・ADR-0039・ADR-0042・ADR-0045・ADR-0046・ADR-0048・ADR-0051・ADR-0053・ADR-0063・ADR-0082 を細かくする。

読み取り：

- どの apply も、トランザクションの始めに、`pg_stat_xact_user_tables` の数を1回読む。読むのは、ADR-0026 のロックのあとで、一時テーブルを作る最初の文の前である。その文は、イベントトリガーを発火させうる最初の文である。数と一緒に `track_counts` の設定も読み、すでに行っている往復の中で読む。計画は、それらを読まない。
- 行を書くことになる apply は、検査のときにもう1回読み、2回目から1回目を引く。下のどの範囲も、この1つの読み取りを使う。そのまま残した行の検査（ADR-0042）、`--max-delete` の数、`Unplanned changes in` の行も同じである。
- 削除する apply は、最初の削除のときの読み取りも残す。使うのは、ADR-0053 の挿入、数が下がる場合、ADR-0063 の読み取りである。ほかのどの範囲も、そこからは数えない。
- 読み取りは、セッションの一時テーブルを除き、数を各ツリーの一番上のパーティションテーブルでまとめる。今までどおりである（ADR-0039）。
- 行を書くことになる apply は、`track_counts` が off のセッションを、最初の書き込みの前に拒む。

  ```text
  kortopi: an apply that writes rows needs track_counts = on, but the session has "off": the apply checks before its commit that the database counted no deletion and no update beyond its plan, and PostgreSQL keeps those counts only with track_counts on: apply in a session that leaves track_counts on, as it is by default
  ```

  何も書かない apply は、どの設定でも通る。

apply の最後の書き込みのあとの順序：

1. コミットを待つ制約と制約トリガーを、`SET CONSTRAINTS ALL IMMEDIATE` で実行する。
2. 削除した apply は、ADR-0063 と ADR-0048 の検査と、波及が数えた行（ADR-0039）の検査を、今までどおり実行する。
3. 数を読み、下の範囲と照らし、次に `--max-delete` と照らす。
4. コミット前の比較と、そのまま残した行の検査が続く（ADR-0042）。そのあとに、シーケンスを進める（ADR-0045）。進める処理は、もう制約を自分では実行しない。

範囲。各ツリーの一番上のテーブルごとに、トランザクションの始めから数える。

- 削除の数は、apply が計画でそのテーブルから削除する行に、外部キーの波及がそこで削除したと数える行（ADR-0039）を足した数に等しくなければならない。計画の数とは、計画が示す数であり、apply の文が削除した数ではない。削除する行を apply が残すときは、計画の分がない。
- 更新の数は、少なくとも、apply の更新が書いた行に、波及の下限を足した数でなければならない。多くとも、計画が示すそのテーブルの更新する行に、波及の上限と、下の `ON UPDATE` の動作の許容分を足した数でなければならない。
- 許容分は、次のとおりである。動作 `ON UPDATE CASCADE`・`SET NULL`・`SET DEFAULT` を持つ外部キーのうち、参照元のテーブルがそのツリーにあるものを数える。そうした外部キーごとに、動作が着いて計画も書く、そのテーブルの行を許容分とする。動作が着くのは、apply の前に持つ値で、計画が参照される列を変える参照先の行を参照する行である。そうした行は、計画が `--allow-delete` でその行を削除するときに数える。計画がその行のキーの列を更新するときは、その行を動作が宣言したとおりに残さないときだけ数える。apply の更新は、動作が宣言したとおりに残した行を、宣言した値を持つ行として見つけ、何も書かない。そのため、動作の1回の更新が、計画の示す更新の代わりになる。`CASCADE` が行をそう残すのは、宣言の持つキーの各列に宣言した値を書き、宣言の持つほかの列に違う値がないときである。`SET NULL` が行をそう残すのは、宣言の持つキーの各列がその行で NULL であり、宣言の持つほかの列に違う値がないときである。`SET DEFAULT` は、apply が読まない既定値を書くので、その行は数える。apply は、これらの行を最初の書き込みの前に、すでにしている往復で読む。動作が着いたかを見分けられない行は、数えない。ロールがキーの列を読めないときがその例である。動作が宣言したとおりに残したかを見分けられない行は、数える。強制されない外部キーと、トリガーが無効な外部キーは、許容分を与えない。そのため、計画の削除する行を更新する動作も、動作のあとで計画が更新し直す行を更新する動作も、計画の範囲に収まる。ほかの行への動作には、それ自身の余地がない。
- 更新が行を別のパーティションへ移しうるツリーでは、最初の決まりを超える削除には、計画が示す挿入する行を超える挿入が伴わなければならない。その削除は1つの更新と数える。ADR-0039 が波及について決めたとおりである。
- 計画のどの書き込みも、その書き込みの外部キーも着かないテーブルは、どの数も 0 なので、削除も更新も示してはならない。
- 宣言したテーブルが外部テーブルをパーティションとしてどこかの深さに持つツリーでは、下限が成り立たない。削除は最初の決まりの数以下、更新は上限以下でなければならない。データベースは、外部テーブルへのトランザクションの書き込みを数えない。そのため、apply が外部テーブルで計画により削除や更新をする行は、どの数にも入らない。そのツリーについて、apply が出力に足すものはない。
- 挿入の範囲は今までどおりであり、次のほかにはない。削除が着くテーブルでは最初の削除から（ADR-0053）、そのまま残した行の検査で、コミット前の比較である。

数では見分けられないもの：

- 範囲に収まる更新。apply は先へ進む。許容分は、行を宣言したとおりに残す動作かどうかを apply が見分けられないときも、着いた行を数える。そうした行は、2回目の書き込みを要しないことがある。1つめは、`SET DEFAULT` の動作で宣言した値になった行である。2つめは、2つの外部キーの動作が着く行である。どちらの動作から見ても、もう一方のキーの列が宣言と違うからである。3つめは、キーの列が参照先の新しい値を宣言した値に丸める行である。例は、スケールを持つ `numeric` の列である。そのとき、計画が示さない行を変える `ON UPDATE` の動作は、範囲に収まる。
- 宣言していないテーブルと、宣言が挙げない列に、更新が書く値。apply は、その値のまま先へ進む。
- トリガーのブロックがロールバックした削除や更新は、データベースがそれでも数えるので、行が変わっていない apply を止めうる（ADR-0039）。
- `TRUNCATE` が取り除くものは数えない（ADR-0053）。ほかの決まりが止めないところでは、apply は先へ進む。ADR-0080 は、これを保証の外に置く。
- 外部テーブルへの書き込み。`postgres_fdw` のテーブルがその例で、データベースはその書き込みを数えない。宣言したテーブルが外部テーブルをパーティションとして持つツリーでは、外部テーブルのパーティションでの計画を超える削除や更新は見えない。ツリーの `TRUNCATE` やキーの変更で、計画の削除や更新の対象の行が取られても、見えない。ツリーのローカルのパーティションでの計画を超える削除や更新は、今も apply を止める。

`allow_unplanned_changes` が挙げるテーブル：

- どの apply でも、このテーブルには上限が成り立たず、下限は成り立つ。計画より多い削除と更新を示してよく、挿入はいくつでもよい。ただし、更新が行を別のパーティションに移しうるツリーは、変わらず計画に合わせる。ADR-0051 が削除の動作について決めたとおりである。その数からは、そうした移動と、トリガーがある行を削除して別の行を挿入したこととを見分けられない。
- 計画を超えるこのテーブルの削除は、どの apply でも `--max-delete` に数える。`Unplanned changes in` の行は、コミットのあとにこのテーブルの数を伝え、`--allow-delete` のない apply でも伝える。この行は、更新を、範囲が許す最多を超えるときにだけ数える。最多が何によるものかも言い、`7 updates, at most 5 of them by the plan`、`by foreign keys`、`by the plan and its foreign keys` のどれかである。
- そのまま残した行の検査とコミット前の比較は、このテーブルについても厳しいままである。
- このテーブルの数が最初の削除のときより下がり、削除がそのツリーに着かないときは、apply はもう止まらない。下がるのは、`TRUNCATE` や、`CONCURRENTLY` のないマテリアライズドビューのリフレッシュのあとなどである。その範囲は、変わらず成り立つ。下限は成り立ち、更新が行を動かしうるところでは上限も成り立つ。コミットのあとの行がそれを伝え、そのあとにデータベースが数えたものを示す。

  ```text
  Unplanned changes in app.tier_stats: the transaction set its counts back, as a TRUNCATE does, and the database counted 2 insertions since.
  ```

- 削除が着くツリーは、挙げたかどうかにかかわらず、その停止を保つ（ADR-0053）。その下限に数が要るからである。挙げたテーブルでは、エラーが取れる手立てを伝える。

  ```text
  have the trigger delete the rows, which the database counts, rather than truncate the table, or write and delete in two applies, first without --allow-delete
  ```

- 削除のない apply には、比べる読み取りがない。そのため、そこでの `TRUNCATE` は、そのあとにデータベースが数えたものにしか表れない。

計画が示すより少ない行を見つける書き込み：

- 文は、今も、その選択が取った行を書かなければならない（ADR-0026、ADR-0037）。行を飛ばすトリガーや、行を隠すポリシーは、今までどおり apply を止める。
- 計画が示すより少ない行を選択が取る削除は、先へ進む。トランザクションの別の書き込みが、その行を先に取ったのである。その書き込みが削除したなら、データベースがそれを数えており、削除の範囲は成り立つ。`TRUNCATE` が取ったなら、数が計画に足りないか、ADR-0063 の検査がロックを見つける。そのとき apply は、そこで、その検査のエラーで止まる。宣言したパーティションでは、少ない行を選択が取る削除は、今までどおり apply を止める。そのツリーの数からは、別の書き込みが削除した行と、更新が別のパーティションに移した行とを見分けられない。ツリーの別のパーティションでの削除とも見分けられない。そのエラーは、残るすべての原因を挙げる（ADR-0083）。原因は、行を削除したか別のパーティションへ移した書き込みであり、`through a trigger, a rule, an event trigger, or an action of a foreign key` と言う。手順は2つ与える。1つは `delete those rows first, in an apply with --allow-delete whose declaration changes nothing else` である。もう1つは、数のエラーの助言である。
- 少ない行を選択が取る挿入は、`on_insert` の値のないモード `sync` か `upsert` のテーブルでは、先へ進む。コミット前の比較が、その行の宣言した値をすべて読むからである。宣言が挙げない列は、別の書き込みが与えた値を持つ。
- モード `insert` のテーブルや、`on_insert` の値があるテーブルでは、少ない行を見つけた挿入は、今までどおり apply を止める。比較がそれらの値を見ないからである（ADR-0042）。数の検査はその停止の前に動かないので、エラーは残るすべての原因を挙げる（ADR-0083）。テーブルに行を書くトリガーかルールには、それを変える手順を添える。外部キーの `ON UPDATE` の動作が、照合キーの列を変えてその行を書いたときも、手順を添える。手順は `change the referenced key with an UPDATE of your own before the apply, which the action follows` である。参照されるテーブルのスキーマだけの apply は、もう勧めない。それは今、参照元のテーブルの数で止まるからである。
- 少ない行を見つけた更新は、今までどおり先へ進む（ADR-0042）。
- そのまま残した行の検査は、挿入の数を、計画が示す挿入する行と比べる。挿入が書いたものとは比べない。
- コミットのあと、1行が、少ない行を見つけたすべての書き込みを伝える。この行は、`Unplanned changes in` の行のあとに出る。

  ```text
  Fewer than planned: 1 row to insert into m.plan_features was there already, 1 row to delete from a.aa_label was gone already, and 1 row to update of shop.prices held its declared values already, after the other writes of the apply.
  ```

  `Applied:` の行は、今までどおり、apply の文が書いたものを伝える。

エラー：

- 1つのエラーが、数が違うすべてのテーブルを、スキーマと名前の順で切らずに挙げる。テーブルの行が1つずつと、原因と手順を述べる最後の1行である。

  ```text
  kortopi: table shop.category_labels: the database counted 1 deletion in the transaction of the apply, and the plan has 0
  kortopi: table shop.totals: the database counted 1 update in the transaction of the apply, and the plan has 0
  kortopi: the database deleted or updated rows beyond the plan, so the apply stops before its commit: a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger does that, or an action ON UPDATE of a foreign key: find what changes these tables, among the triggers, the rules, and the event triggers that the plan names, and change it, or, if it changes them on purpose, name them in allow_unplanned_changes of data/kortopi.toml, as allow_unplanned_changes = ["shop.category_labels", "shop.totals"]
  kortopi: nothing was changed
  ```

- テーブルの行は、範囲の書き方のとおりに数を伝える。削除には `and the plan has 2`、更新には `and the plan allows from 2 to 4` である。
- `ON UPDATE` の動作を持つ外部キーが、計画の変える列を参照するとき、その参照元のテーブルの行はキーを挙げる。`, which foreign key "labels_category_fkey" (ON UPDATE CASCADE) can make`。
- 数が範囲を下回るテーブルは、自分の言葉を得る。削除では、残る2つの原因を両方挙げる。

  ```text
  fewer than the plan has, as when an update changes the key of a row that the plan deletes, or a TRUNCATE takes it, which the database does not count
  ```

  更新では、次のように読む。

  ```text
  fewer than the plan has, as when a TRUNCATE takes rows that the plan updates, which the database does not count
  ```

  両方が下回るときは、1つの句が両方を挙げる。

  ```text
  fewer than the plan has, as when an update changes the key of a row that the plan deletes, or a TRUNCATE takes rows that the plan deletes or updates, which the database does not count
  ```

  `ON UPDATE` の動作が、apply の削除する行に着くときは、削除の言葉がそのキーを挙げる。`, and foreign key "price_currency_iso_fkey" (ON UPDATE CASCADE) can make such an update` がその例である。そのとき、最後の行は、原因にその動作を含める。

  挙げたテーブルでは、行は、設定が許すのは多いほうで、少ないほうではないと加える（ADR-0051）。
- 更新か削除について行がキーを挙げるところでは、最後の行が、テーブルを挙げる助言の前に、そのキーの手順を与える。

  ```text
  or, where an action ON UPDATE of a foreign key that a line names made the updates, change the referenced key with an UPDATE of your own before the apply, which the action follows
  ```

  動作が宣言した行の照合キーの列を変えるところで効くのが、この手順である。宣言は、それを1回の変更として示せない（ADR-0042）。
- 最後の行の例が挙げるのは、挙げれば通るテーブルだけである。計画を超える削除のあるモード `sync` の宣言したテーブルは、その中にない。そこでの削除は、宣言した行か、apply が残す行を取る。そのため、比較かそのまま残した行の検査が、同じく apply を止める。そのテーブルのエラーの行は、そう述べ、役に立つ手順を添える。モード `sync` の宣言したパーティションを持つツリーも、そのパーティション自身の数が計画を超える削除を示すときは同じである。

  そのテーブルの削除する行を apply が残すときの行は、次のとおりである。

  ```text
  naming the table does not help, since the row is declared or left in place: remove from the declaration the rows that the trigger deletes, or, where it deletes rows that the apply leaves in place, apply with --allow-delete, or change the trigger
  ```

  ほかのどの apply でも、行は次のとおりである。

  ```text
  naming the table does not help, since the row is declared: remove from the declaration the rows that the trigger deletes, or change the trigger
  ```

- ADR-0053 の挿入と、削除が着くツリーで下がる数には、それぞれ自分のエラーが残る。2つめは、`TRUNCATE` を動かしうるものを、ADR-0082 の言い回しで挙げる。次のとおりである。

  ```text
  which a TRUNCATE of the table in the transaction does, run by a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger
  ```

- 数のどのエラーの助言も、ADR-0053 の挿入と下がる数のエラーの助言も、そのまま残した行の検査のエラーの助言も、計画の行を指す。その行は、計画の実行が発火させうるものを名前で挙げる（ADR-0081）。助言は `find what <does>, among the triggers, the rules, and the event triggers that the plan names, and change it` と言う。
- 原因は、数が下がるエラーを含め、数のどのエラーでも ADR-0082 の言い回しで挙げる。その言い回しは `a trigger, a rule, a constraint trigger deferred to the commit, or an event trigger` である。あるテーブルの更新が上限を超えるところでは、外部キーの `ON UPDATE` の動作をそのあとに挙げる。そうした更新は、トリガーが参照先の行を変えたキーの動作でありうる。apply はそれを除外できない。コミットまで遅らせた制約トリガーは、上の順序が言うとおり、検査の前に動いている。
- 数のどのエラーも、ADR-0083 の形の外にセミコロンを持たない。少ない行を見つけた挿入のエラーは、カスケードの助言とトリガーの助言をセミコロンでつないでいた。このエラーは、手順を `or` でつなぐので、セミコロンを持たない。

`--max-delete` の上限：

- 設定のテーブルでデータベースが数える、計画を超える削除は、どの apply でも上限に数える。計画の行は、今までどおり、`--allow-delete` のときにだけ数える。
- `--allow-delete` のない `--max-delete` は、設定ファイルが `allow_unplanned_changes` にテーブルを挙げているときは有効である。そうしたテーブルがないときは、フラグのエラーが残り（ADR-0027）、設定も挙げる。
- 計画が何も削除しない apply では、上限のエラーは計画の行を除く。

  ```text
  kortopi: the deletions of the apply come to 150, more than the limit of 100: 150 deletions beyond the plan in tables that allow_unplanned_changes names, by the counts of the database (150 in app.tier_stats), so the apply stops before its commit: a count of the database can exceed the rows that are gone, since it holds what a block of a trigger rolled back and both halves of a move between partitions: check the triggers and the rules that delete rows of these tables, and if the deletions are right, raise the limit with --max-delete 150
  ```

計画：

- 挿入・更新・削除する行のある計画は、設定を読み、その行を出す（ADR-0051）。設定は、書き込みをするどの apply にも関わるからである。最初の行は次のとおりである。

  ```text
  The writes may also delete, update, or insert rows of shop.category_labels and shop.totals beyond what the plan shows, which allow_unplanned_changes in kortopi.toml allows.
  ```

- SQL としての計画のコメントは次のとおりである。

  ```text
  The script does not check or report what its writes change beyond the plan; an apply reports it, and counts its deletions against --max-delete.
  ```

- 書く行のない計画は、これらの行をひとつも出さない。

これは ADR-0026 を細かくする。

- 「各文のあと、文が変えた行の数は、そのテーブルとその種類について計画が示す数と等しくなければならない」：文は、その選択が取った行を変えなければならない。削除の選択と挿入の選択は、上の決まりが認めるところで、計画が示すより少ない行を取ってよい。

これは ADR-0027 を細かくする。

- 「`--allow-delete` のない `--max-delete` は、フラグの誤りである。許しのない上限には効果がない」：設定がテーブルを挙げるところでは効果があり、そこでは有効である。
- 「ほかのテーブルが参照する列を更新すると、それらの `ON UPDATE` の動作が働くが、それを示す件数はない。」：件数は今それを示し、許容分を超える動作は apply を止める。

これは ADR-0039 を細かくする。

- 「削除のない apply には、その数は要らない」：行を書くどの apply も、その数を要する。
- 「どのテーブルも、計画がそこから削除する行と波及が数えた行を失っていなければならない。そして、下の範囲で更新されていなければならない。波及が着かなかったテーブルの範囲は、0 から 0 である」。範囲は、トランザクションの始めから数え、計画の更新と `ON UPDATE` の動作の許容分も含む。外部テーブルをパーティションとして持つツリーに下限はない。そのため、その決まりが止めていた、外部テーブルのパーティションの行の削除は、先へ進む。
- 「そのテーブルのバッチの選ぶ行は減り、その文は失敗する。その文は、計画が示す数だけ行を消さなければならないからである（ADR-0026、ADR-0037）」：削除の順序は今のままである。少ない行を取る選択は、宣言したパーティションを除いて、もう失敗しない。

これは ADR-0042 を細かくする。

- 「挿入と削除は、計画が示すのと同じ数の行を選ばなければならない」：削除は、宣言したパーティションを除いて、少ない行を選んでよい。`on_insert` の値のないモード `sync` か `upsert` のテーブルへの挿入も、少ない行を選んでよい。
- 「削除は厳密な行数を保つ」：その文は、選択が取った行を削除しなければならない。選択は、宣言したパーティションを除いて、計画が示すより少ない行を取ってよい。
- 「最初の書き込みの直前からの数である。テーブルは1行も失っていてはならず、そこに挿入された行は apply の挿入が書いた行でなければならない」：数はトランザクションの始めから数え、挿入は、計画が示す挿入する行でなければならない。
- 「そうしたテーブルのない apply は、これまでどおり数を要しない」：行を書くどの apply も、その数を要する。
- 「モード `upsert` と `insert` のテーブルは、その性質上、宣言にない行を持ってよい。トリガーはそうした行を足すことも除くこともでき、その数は読まない。」：数は読む。トリガーは今もそうした行を足してよい。計画を超えるその行の削除や更新は、設定がそのテーブルを挙げなければ、apply を止める。
- 「カスケードが先にその行を書くので、挿入は挿入する行を見つけられず、この記録の前と同じく apply を止める。」

  `on_insert` の値のないモード `sync` か `upsert` では、挿入は先へ進み、計画が示さないカスケードの更新が、数の検査で apply を止める。モード `insert` か `on_insert` の値があるテーブルでは、挿入が今もそれを止める。
- 「2つのテーブルが2つのスキーマにあるなら、参照されるテーブルのスキーマだけの apply を `--schema` で実行すれば変更ができ、そのあとの全体の apply は変えるものを見つけない。」

  その apply は今、設定がそれを挙げない限り、参照元のテーブルの数で止まる。どちらの場合にも通る道は、自分の `UPDATE` である。
- 「コミットまで遅らせた制約トリガーは、比較のあとに働く。それが変えるものは比べない。」：それは、行を書くどの apply でも、最後の書き込みのあと、検査の前に発火し、比較はそれが変えたものを見る。
- 「計画どおりの数の行を書く更新でも、計画した1行には書き込みが要らなくなり、別の宣言した1行には要るようになっていることがある。そのとき kortopi は、その別の行を宣言した値に書き戻す」。その別の行を変えた書き込みは、データベースが数える更新である。更新の数が範囲を超えるところで、apply は止まる。

これは ADR-0045 を細かくする。

- 「最初にシーケンスを進める直前に、apply はそれらを `SET CONSTRAINTS ALL IMMEDIATE` で実行する」：行を書くどの apply も、それらを最後の書き込みのあと、検査の前に実行する。
- 「これはほかのどの確認よりもあとに来る」：シーケンスを進める処理は、もう何も実行しない。そこで失敗する制約のエラーは、もうシーケンスを進める処理を挙げない。

これは ADR-0046 を細かくする。

- 「apply は、これらについて独自の確認を加えない。」：数の検査が、その確認の1つである。データベースが数えるところでは、計画を超えるそうした行の削除や更新が apply を止める。

これは ADR-0048 を細かくする。

- 「削除のない apply は削除のあとの検査をせず、遅らせたトリガーはこれまでどおりコミットで動く。」：その遅らせたトリガーは、最後の書き込みのあと、数の検査の前に発火する。
- 「コミットまで遅らせた制約トリガーのすることが見えないのは、削除のない apply だけである」と「が成り立つのは、削除のない apply だけである」と「これが成り立つのは、削除のない apply である。」

  これは、行を書くどの apply にも成り立たない。どの apply も、検査の前にそうしたトリガーを動かし、それが削除し更新するものを数える。

これは ADR-0051 を細かくする。

- 「行を削除する計画は、削除の波及をまとめる行のあとに、多くとも3行で次を伝える」：最初の行は「The writes」と言う。
- 「削除する行のない計画は、これらの行をひとつも出さない。そのときは、この設定の外す検査が動かないからである」：書く行のある計画は、それらの行を出す。
- 「The script does not check or report what the deletions change beyond the plan」：コメントは「its writes」と言う。
- 「挙げたテーブルでは、最初の削除からの数が、計画の数えたものを超えてよい」：数は、トランザクションの始めからの数である。
- 「apply の書き込みの行数は厳しいままである（ADR-0042）。そのため、apply の後続の削除が選ぶ行を消すトリガーは、今までどおり apply を止める」：宣言したパーティションを除いて、もう止めない。
- リフレッシュしたビューを `allow_unplanned_changes` から外すよう言うエラーはなくなる。apply は、そのビューを数が戻ったものとして報告する。
- 「テーブルを挙げれば apply が通る場合、件数のエラーは次の句で終わるようになる。」1つのエラーがすべてのテーブルを挙げ、その最後の行は次で終わる。

  ```text
  or, if it changes them on purpose, name them in allow_unplanned_changes of <dir>/kortopi.toml, as allow_unplanned_changes = [...]
  ```

- 「削除する行のない計画や、設定がテーブルを挙げない計画は、それ以上何も読まない。」：書く行のある計画で、設定がテーブルを挙げるなら、その読み取りをする。
- 「`7 updates, at most 5 of them by foreign keys`」：最多は計画の更新する行も含み、行は、上のとおり、それが何によるものかを言う。
- 「この設定は、apply の削除がほかのテーブルを変えることを許す」：この設定は、apply のどの書き込みにも、それらを変えることを許す。実行が残す行は、その記録が守るとおりのままである。
- 「削除のない apply は件数の検査をしないので、この設定が外すものはない。その計画も、この設定について何も出力しない。」：その apply は検査をし、設定はその上限を外し、計画はその行を出す。

これは ADR-0053 を細かくする。

- 「そのため、削除が着くツリーのリレーションか、設定が挙げて apply が数を報告するテーブルやマテリアライズドビューのリレーションで、検査のときの削除・更新・挿入の数が最初の削除のときより少ないものは apply を止める」。削除が着かないツリーにある、挙げたリレーションは、もう apply を止めない。
- 次の助言は、上のとおり、計画の行を指す。

  ```text
  find the trigger, the rule, or the constraint trigger that inserts rows into table app.orders, on that table or on another, and change it
  ```

これは ADR-0063 を細かくする。

- 「コミットまで遅らせていない、apply の挿入か更新のトリガーが、最初の削除の前にすること。1回目の読み取りは、そのトリガーが残したとおりのリレーションを見る。」：そのトリガーが削除し更新する行は、今はトランザクションの始めから数える。そのトリガーがすることの残りは、その記録と ADR-0082 が残すとおりである。

これは ADR-0082 を細かくする。

- 「数のエラーは言葉を変えない。`after its first deletion, the database counted 1 insertion in table app.orders for the transaction` など」。それらは今、その記録の言い回しで、原因の中にイベントトリガーを挙げる。その助言は、上のとおり、計画の行を指す。
- 「悪い点：ADR-0053 の数のエラーは、今もトリガー・ルール・制約トリガーを挙げ、イベントトリガーを挙げない。これは分かっている制限である」：この分かっている制限はなくなる。

これは、提案中（`proposed`）の ADR-0080 と、次の文で違う。ADR-0080 は、採用される前にこれらを取り込む。

- 「下限は今のままである。削除の外部キーがしなければならない削除と更新（ADR-0039）と、書くべき行がすでに書かれていた apply の書き込み（ADR-0042）の扱いは変わらない」：前者は今のままである。ただし、外部テーブルをパーティションとして持つツリーでは、下限が成り立たない。書くべき行がすでに書かれていた書き込みは、上のとおり先へ進む。
- 「削除する行を apply が残す宣言したテーブルでは、最初の書き込みから（ADR-0042）」：トランザクションの始めからであり、どの範囲も使う読み取りによる。
- 「エラーも同じ助言で終わる：トリガーを変えるか、そのテーブルを `allow_unplanned_changes` に挙げる」：助言が挙げるのは、挙げれば通るテーブルだけである。
- 「その書き込みのトリガーは、設定が挙げるテーブルの行を削除してよい」：そうしたテーブルを `TRUNCATE` で空にしてもよく、apply は、見えるところではそれを報告する。
- 「ADR-0048・ADR-0053・ADR-0063 の検査は、削除をする apply に、今のまま残す。数え始めも、今までどおり最初の削除である。」

  「ADR-0053 は今のままである。その決まりは、今までどおり最初の削除から数える。」

  それらは今も最初の削除から数える。削除が着かないツリーにある、挙げたリレーションは、もう apply を止めない。ADR-0053 のエラーは、上のとおり、原因と助言を挙げる。

### 結果

- 良い点：計画が示さない行を削除するか更新するトリガーは、apply のどの書き込みがそれを発火させても、`--allow-delete` の有無にかかわらず、apply を止める。
- 良い点：apply が計画の書き込みを先にするトリガーは、もう apply を止めない。テーブルの名前が、apply がコミットするかどうかを決めることもなくなる。
- 良い点：削除が着かないテーブルでは、設定にテーブルを挙げたことで、挙げなければコミットする apply が止まることはない。
- 良い点：失敗した1回の apply が、計画を超えて変わったすべてのテーブルと、それを通す設定を挙げる。
- 良い点：モード `upsert` のテーブルの照合キーの列への外部キーのカスケードは、挿入の数だけが止めていたが、今は更新として見つかる。
- 良い点：この検査のために増える往復は、削除のない apply では今までより1回多く、削除する apply では増えない。
- 良い点：外部テーブルであるパーティションの行を更新する apply は、今までどおりコミットする。下限があれば止まっていた。
- 悪い点：ADR-0080 が言うとおり、互換性を壊す変更である。今コミットする apply は、挿入か更新のトリガーが計画を超えて行を削除するか更新すると、設定がそのテーブルを挙げるまで止まる。
- 悪い点：`ON UPDATE` の動作を持つ外部キーが参照する列の更新は、動作が、計画が更新しないテーブルの行を変えるところで apply を止める。宣言していないテーブルがその例で、設定がそのテーブルを挙げるまで止まる。ADR-0042 が2つのスキーマのための道として示した、参照されるテーブルのスキーマだけの apply も止まる。
- 悪い点：`AFTER INSERT` や `AFTER UPDATE` のトリガーが、それを発火させた行を更新すると、たとえば列を `UPDATE` で埋めるトリガーがそうだが、計画を超える更新になる。行が宣言のとおりに終わるのに、apply は止まる。チームは、テーブルを挙げて、そのテーブルのすべての上限を外すか、作業を `BEFORE` のトリガーに移す。
- 悪い点：行を書くどの apply も `track_counts` が on であることを要し、検査の前に、コミットを待つ制約を動かす。そのため、コミットまで遅らせた制約トリガーは、今までより早く発火する。
- 悪い点：宣言したパーティションでの削除は、トリガーがその行を先に削除したところで、今も止まる。
- 悪い点：別の書き込みが先に挿入した行は、宣言が挙げない列に、この書き込みが与えた値を持ってコミットする。apply の挿入なら、それらの列に既定値を与えていた。
- 悪い点：コミットのあとの行は、削除のない apply での `TRUNCATE` を見分けられず、そのあとにデータベースが数えたものだけを伝える。
- 悪い点：`ON UPDATE` の動作が宣言したテーブルに着く3つの場合に、更新の範囲は緩いままである。決まりが挙げる場合で、apply が読まない既定値、2つのキーが着く行、丸めるキーの列である。計画が示さない行は、その範囲の中で変わりうる。
- 悪い点：外部テーブルをパーティションとして持つツリーに、下限はない。外部テーブルのパーティションで起こることは、どの数にも入らない。外部テーブルのパーティションの行を削除する apply は、以前は止まったが、今はコミットする。
- 悪い点：数の検査のエラー、`track_counts` のエラー、計画の中の設定の行は、言葉が変わる。それらを読むスクリプトは、それに合わせなければならない。

### 確認の方法

テストが決まりを確かめ、`make check-all` が PostgreSQL 15〜18 に対してそれを動かす。

- `TestApplyStopsOnRowsThatATriggerOfAWriteChanges` は、apply の書き込みの種類ごとに、`--allow-delete` の有無で、次を動かす。別のテーブルの行、自分のテーブルの行、モード `upsert` のテーブルで宣言にない行を、削除するトリガーと更新するトリガーである。停止とエラーの全文を期待する。同じテーブルを設定に挙げたときは、コミットとそのあとの行を期待する。
- `TestApplyGoesOnWhereAWriteFindsItsRowsWritten` は、テーブルの2つの名前での、issue 145 の2つの場合を確かめる。挿入が今も止まる場合（モード `insert`、`on_insert` の値）、モードごとの照合キーの列へのカスケード、`Fewer than planned` の行も確かめる。削除する行をトリガーが別のパーティションに移す、宣言したパーティションも確かめる。この apply は止まる。
- `TestApplyCountsTheActionsOnUpdate` は、一緒に変わる2つの宣言したテーブルの間の動作と、計画が示さない行を変える動作を確かめる。前者はコミットし、後者は宣言したテーブルでも宣言していないテーブルでも、キーを挙げて止まる。動作が変える行のそばで、計画が別の参照先の行へ向け直す行も確かめる。この apply は止まる。計画が削除し、動作が先に更新する行も確かめる。この apply はコミットする。動作 `CASCADE` か `SET NULL` が宣言したとおりに残す行も確かめる。その行のそばで、計画が示さない同じ数の行を書くトリガーがあると、apply は止まる。キーが2列のときと、参照される列と別の型のときも確かめる。動作が書いたあとで apply の更新がもう一度書く行も確かめる。この apply はコミットする。動作 `SET DEFAULT` のそばの同じトリガーも確かめる。この apply はコミットする。
- `TestApplyReportsATableOfTheSettingThatATriggerEmpties` は、issue 144 の場合とその変形、リフレッシュしたビュー、削除が着くツリーを確かめる。削除が着くツリーは、今も止まる。
- `TestApplyNamesEveryTableBeyondThePlan` は、3つのテーブルのエラーを確かめる。そのうち1つは、挙げても役に立たない、モード `sync` の宣言したテーブルである。
- `TestApplyLimitsTheDeletionsBeyondThePlan` は、`--allow-delete` のない apply の上限と、フラグを確かめる。
- `TestApplyCountsTheReportedCasesCommand` は、コマンドの出力と終了コードを確かめる。確かめるのは、issue 208 の3つの場合、issue 142 の `TRUNCATE`、issue 159 の宣言した行の削除である。
- `TestApplyThroughAForeignPartitionCommand` は、外部テーブルのパーティションの行の更新、削除、挿入を確かめる。この3つはコミットする。同じツリーのローカルのパーティションでの計画を超える削除も確かめる。これは止まる。
- `TestApplyNeedsTrackCounts`、`TestDeferredConstraintsRunBeforeTheChecks`、計画の中の設定の行のテストが、残りを確かめる。
- あるテストは、トランザクションの前に行を数えた接続で、始めの数を読み、その数が検査に入らないことを示す。

## 選択肢の長所と短所

### 1回の検査でコミットの前にトランザクションの始めから数え、数と比較が結果を保つところでは、少ない行を見つけた書き込みを先へ進ませる

- 良い点：1つの読み取りがどの範囲にも使え、テーブルの範囲は1つの合計である。
- 良い点：厳密な行数の無駄な停止は、ほかの検査が結果を保つところで終わる。
- 悪い点：挿入に、モードによる決まりと `on_insert` による決まりの2つが残る。

### トランザクションの始めから数え、書き込みの厳密な行数は保つ

- 良い点：ADR-0042 の決まりが残る。
- 悪い点：広くした検査は、止まる apply を増やし、その横に無駄な停止が残る。トリガーが計画の示すことをすると apply が止まり、テーブルの名前がそれを決める。

### 少ない行を見つけた書き込みを先へ進ませ、検査を広げるのはあとのリリースにする

- 良い点：最初のリリースは、何も壊さない。
- 悪い点：2つのリリースの間は、モード `upsert` のテーブルの照合キーの列へのカスケードが、計画の示さない更新をコミットする。

### 計画がそのテーブルに書く行の数だけ、テーブルごとに更新を余分に許す

- 良い点：トリガーが、それを発火させた行を更新しても、設定なしでコミットする。
- 悪い点：計画がテーブルの行を書くたびに、トリガーが、計画の示さない保存された行を更新できてしまう。それが、この検査の見つけるものである。

## 補足

- ADR-0080 は、この検査が成り立たせる保証を提案し、ADR-0081 は、エラーの最後の行が指すトリガーの名前を提案する。
- ADR-0082 は、削除が着くテーブルのスキーマの読み取りを、最初の書き込みの前に `track_counts` を読んでいた往復に入れた。今は、この設定をトランザクションの始めに数と一緒に読む。最初の書き込みの前の往復は、apply がそのスキーマか、宣言したパーティションのツリーの一番上のテーブルを必要とするところでだけ行う。
- ADR-0039 と ADR-0053 は、削除の波及の範囲を決める。ADR-0042 は、コミット前の比較と、そのまま残した行の検査を決める。
- [The cumulative statistics views of PostgreSQL](https://www.postgresql.org/docs/current/monitoring-stats.html)：`pg_stat_xact_user_tables` について

<!-- i18n-source: ADR-0084-check-the-counts-of-the-deletions-and-the-updates-in-every-apply-that-writes.md sha256:0797dfd4a97d35c07b31cd200ce070c6af64cdb080b614c48fa5b2a2a15eb437 -->
