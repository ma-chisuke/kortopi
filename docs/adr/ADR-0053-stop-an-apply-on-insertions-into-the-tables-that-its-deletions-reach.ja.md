---
status: accepted
date: 2026-11-28
---

# ADR-0053: 削除が着くテーブルへの、計画が説明しない挿入で apply を止める

## 背景と課題

行を削除する apply は、削除のあと、コミットの前に、トランザクションが各テーブルでしたことを確かめる。使うのは、PostgreSQL がトランザクションについて `pg_stat_xact_user_tables` に持つ数である（ADR-0039・ADR-0048・ADR-0051）。
どのテーブルも、計画がそこから削除する行と波及が数えた行を失い、削除の `SET NULL` と `SET DEFAULT` の動作が許す範囲で更新されたはずである。
挿入を読むのは、そうした動作が行を別のパーティションへ動かしうるテーブルだけである。そこでは、余分な削除はそれぞれ挿入1回を伴わなければならない。
ADR-0039 は、見えないものの1つに「削除の間にトリガーやルールが挿入する行」を挙げる。

issue 70 は、これが何を招くかを示す。
`app.orders` は `ON DELETE CASCADE` で `app.plans` を参照し、`app.orders` の `AFTER DELETE` のトリガーが、削除された注文を `plan_code` を NULL にしてもう一度挿入する。

```sql
CREATE FUNCTION app.keep_order() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO app.orders VALUES (OLD.id, NULL, 'kept');
  RETURN NULL;
END
$$;
CREATE TRIGGER keep_order AFTER DELETE ON app.orders
  FOR EACH ROW EXECUTE FUNCTION app.keep_order();
```

モード `sync` の `app.plans` の宣言は、もう `legacy` を持たない。
apply はコミットし、その出力は、削除が `app.orders` の行も1行消したと伝える。しかし `app.orders` の行の数は前と同じである。

```text
Applied: 0 inserted, 0 updated, 1 deleted.
Through foreign keys, the deletion also deleted 1 row.
```

ADR-0039 は、apply が出力の伝えない状態を決してコミットしないと約束する。この出力は消えた注文を伝えるが、その代わりに入った行は何も伝えない。
コミット前の比較（ADR-0042）がそうした行を見るのは、モード `sync` の宣言したテーブルだけである。
一方、どの削除も着かないテーブルに削除の記録を書くトリガーはよくあり、出力が伝える行とは関わりがない。

削除のあとの検査は、削除が着くテーブルにトリガーやルールが挿入する行をどう見つけ、ほかのテーブルに書くトリガーをどうそのままにするのか。

## 判断の基準

- apply は、出力の伝えない状態を決してコミットしない（ADR-0039）。出力が削除したと示す行は、コミットのときには消えている。
- 削除の記録のように、削除が着かないテーブルに行を挿入するトリガーは、そのまま動く。
- そうしたテーブルに意図して行を挿入するトリガーを持つチームは、ADR-0051 がほかの数のために作った設定で、それを許せる。
- 数はデータベースが数えたものであって行ではなく（ADR-0051）、エラーはそう伝える。
- 新しい権限も、新しい問い合わせも、データベースのオブジェクトも要らない（ADR-0010）。

## 検討した選択肢

- 削除が着くすべてのテーブルへの挿入を、計画が説明するものに限る
- すべてのテーブルへの挿入を、計画が説明するものに限る
- 削除のあとで、計画が削除すると示す各行をそのキーで探し、残っていれば止める
- 挿入を検査の外に置き、リファレンスでそう伝える

## 決定

採用：「削除が着くすべてのテーブルへの挿入を、計画が説明するものに限る」。
これは、検査がすでに読む数で issue 70 の apply を止める。ほかのテーブルへの削除の記録はそのままにし、挿入を意図するテーブルはチームが挙げられる。
これは、最後の決まりのとおり ADR-0039・ADR-0042・ADR-0051 を細かくする。

決まりは次のとおりである。

削除が着くテーブル：

- 検査がどのテーブルもそうするように、各リレーションの最上位のパーティションテーブルで数える（ADR-0039）。削除する行を持つテーブルと、たどる処理のステップが `CASCADE` で行を消すか、`SET NULL` か `SET DEFAULT` で行を変えるテーブルである。
- したがって、そうしたパーティションテーブルのツリー全体を数え、削除が触れないパーティションも含める。宣言したパーティションの削除の記録を、そのツリーの別のパーティションに書くトリガーは apply を止める。設定が最上位のパーティションテーブルを挙げれば止めない。
- ステップが `NO ACTION` か `RESTRICT` でしか着かないテーブルは含めない。そうした行が残る限り削除は失敗し、計画が消すか変えると示す行はそこにない。

計画が説明する挿入：

- 削除が着くテーブルでは、最初の削除から検査までにデータベースがトランザクションについて数える挿入は、計画が説明するものでなければならない。
  それは、検査がすでに数えているとおり、`SET NULL` か `SET DEFAULT` が別のパーティションへ動かす行1つにつき1回である（ADR-0039）。そうした移動の起こりえないテーブルでは0回である。
- apply は削除の前に挿入と更新をし（ADR-0026）、数は最初の削除から始まる。そのため、宣言したテーブルへの apply 自身の挿入は数に含まれず、決まりに含める必要もない。
  apply の挿入や更新のトリガーも最初の削除の前に動くので、それが挿入するものも数えない。ただし、下のとおり、コミットまで遅らせた制約トリガーは別である。
- それより多い挿入があれば、apply はコミットの前に止まり、何も変えない。

  ```text
  kortopi: after its first deletion, the database counted 1 insertion in table app.orders for the transaction, and the plan counted 0: a trigger, a rule, or a constraint trigger deferred to the commit inserted rows into the table, which the deletions reach, or attempted to in a block that it rolled back, which the count holds too, so nothing was written: find the trigger, the rule, or the constraint trigger that inserts rows into table app.orders, on that table or on another, and change it, or, if it inserts rows into table app.orders on purpose, name the table in allow_unplanned_changes of data/kortopi.toml
  kortopi: nothing was changed
  ```

- エラーは、ADR-0051 が数のエラーに定めた言い方でテーブルと数を挙げ、原因を伝え、すべきことを伝える。すべきことは、トリガー・ルール・制約トリガーを変えるか、挿入が意図したものなら `allow_unplanned_changes` にそのテーブルを挙げることである。
  挿入するものはどこにでもありうる。そのテーブル、削除が着く別のテーブル（計画が行を削除するテーブルの `AFTER DELETE` のトリガーなど）、削除が着かず、別のトリガーが書くテーブルである。そのため助言は、そのテーブルでもほかのテーブルでも、そのテーブルに挿入するものを探すよう伝える。
- テーブルを挙げる助言は、挙げれば apply が通るときを伝える。`pg_stat_xact_user_tables` では各パーティションが自分の数を持ち、apply はそれをリレーションごとに読む。
  そのため、モード `sync` の宣言したテーブル、モード `sync` の宣言したパーティション、その下のパーティションへの挿入を、ツリーのほかのパーティションへの挿入と見分けられる。
  前者に残る行は宣言にない行なので、挙げるかどうかによらず、コミット前の比較がそれで apply を止める（ADR-0042）。
  そこでテーブルを挙げて apply が通るのは、トリガーのブロックが挿入をロールバックするときのように、挿入した行が残らないときだけであり、助言はそう伝える。

  ```text
  ..., and change it, or, if no row that it inserts into table app.plans stays, as when a block rolls the insertion back, name the table in allow_unplanned_changes of data/kortopi.toml: a row that stays in a declared table or partition of mode sync is one that the declaration lacks, which the comparison before the commit stops on, named or not
  ```

- 名前にドットを含むテーブルについては、ADR-0051 がほかの数でそうするように、代わりに `allow_unplanned_changes` がそれを挙げられないと伝える。
- テーブルの削除と更新を先に確かめる。それらも計画を超えるときは、今までどおり削除か更新のエラーになる。行が別のパーティションへ動きうるテーブルでは、挿入は今までどおり移動と一緒に確かめ、エラーも移動のエラーのままである。

数：

- 数は、トリガーのブロックが試みてからロールバックしたものも含む（ADR-0051）。そのため、この検査は止める側に倒れる。
  `EXCEPTION` を持つブロックでそうしたテーブルへの挿入を試み、それをロールバックするトリガーは、行が戻らなくても apply を止める。エラーは「or attempted to in a block that it rolled back, which the count holds too」でそう伝える。
- コミットまで遅らせた制約トリガーは検査の前に動く（ADR-0048）ので、その挿入は数える。削除のトリガーのものも、apply の挿入や更新の制約トリガーのものも数える。後者は削除のあとで動くからである。
- トランザクションの中の `TRUNCATE` は、トランザクションがそのテーブルに書かなかったかのように、テーブルの数を戻す。
  `CONCURRENTLY` のない `REFRESH MATERIALIZED VIEW` も、挿入する行を数える前に、ビューの数を同じように戻す。
  最初の削除のときの数から引くと、そのあとにトランザクションがそこでしたことは見えなくなる。
  注文を空にし、もう一度挿入し、issue 70 のトリガーに削除した注文を戻させるトリガーは、apply の挿入が残したより少ない挿入を残す。そのままでは、apply は注文が戻ったままコミットする。
- そのため、削除が着くツリーのリレーションか、設定が挙げて apply が数を報告するテーブルやマテリアライズドビューのリレーションで、検査のときの削除・更新・挿入の数が最初の削除のときより少ないものは apply を止める。
  後者は、apply が数を伝えるものである。エラーは次のとおりである。

  ```text
  kortopi: after its first deletion, the database counted fewer deletions, updates, or insertions in table app.orders for the transaction than before it, which a TRUNCATE of the table in the transaction does, so the apply cannot check what its deletions did there, and nothing was written: find the trigger, the rule, or the constraint trigger that empties table app.orders, on that table or on another, and change it
  kortopi: nothing was changed
  ```

- 挙げたマテリアライズドビューには、リフレッシュを名指すエラーが出る。どの外部キーもビューを参照しないので、削除はビューに着かない。
  `CONCURRENTLY` のないリフレッシュについて、データベースは挿入だけを数える。そのため、そうしたリフレッシュには設定での名前が要らない。
  `CONCURRENTLY` のあるリフレッシュは削除と挿入を数え、apply はそれを読む。
  そうしたリフレッシュには、`WHERE` のない、列についてのビューの一意インデックスと、リフレッシュがすでに満たしたビューが要る。リファレンスはそれをエラーの隣で伝える。
  エラーは、そのどちらかをするよう伝える。

  ```text
  kortopi: after its first deletion, the database counted fewer deletions, updates, or insertions in materialized view app.plan_list for the transaction than before it, which a REFRESH MATERIALIZED VIEW without CONCURRENTLY in the transaction does, so the apply cannot return what the transaction did there, as allow_unplanned_changes of data/kortopi.toml asks by naming the view, and nothing was written: take the view out of allow_unplanned_changes, which a refresh without CONCURRENTLY does not need, since the deletions do not reach a view and the database counts only insertions for such a refresh, or refresh the view with CONCURRENTLY, whose counts the apply reads
  ```

- ほかのリレーションは、この決まりの外にある。ADR-0039 が、波及が着かないテーブルから `TRUNCATE` が空にする行をそう扱うのと同じである。
  検査はそれに、行を削除も変更もしないことだけを求める。そのため、数が戻ったときは0から、つまり戻ってからの数で数え、トランザクションが `DROP` したリレーションは外す。
  トランザクションが書いたあとでトリガーが空にするか `DROP` する削除の記録や、トリガーが `CONCURRENTLY` なしでリフレッシュするマテリアライズドビューは、apply を止めない。
- たどったテーブルは、削除する行を持つテーブルか、たどる処理が出会った外部キーの参照する側のテーブルである。トリガーがそれを `DROP` すると、それは apply のトランザクションから消える。
  数より先に行う、削除のあとのスキーマの比較（ADR-0048）がそれを見つけ、そう伝える。
  その外部キーを、ほかのセッションの変更として挙げはしない。apply のスナップショットは、ほかのセッションが `DROP` するテーブルを残す。
  そのため、たどったテーブルのうちトランザクションがもう見ないものは、トランザクション自身が `DROP` したものである。

  ```text
  kortopi: table app.orders, whose schema decides what the deletions do, is gone from the transaction of the apply: a trigger, a rule, or a constraint trigger deferred to the commit dropped it while the apply ran, so nothing was written: find the trigger, the rule, or the constraint trigger that drops table app.orders, on that table or on another, and change it
  ```

- これが成り立つのはたどったテーブルだけであり、これは分かっている制限である。比較がパーティションテーブルを通して見つける、そのパーティションは見分けない。
  それを `DROP` するかデタッチするトリガーは、今までどおり、ほかのセッションを挙げるエラーで apply を止める。
- 最初の削除の前にトランザクションが書き、トリガーが `DROP` し、比較が挙げないリレーションには、数が残らない。削除が着くツリーのリレーションと、設定のテーブルやそのパーティションがそれに当たる。
  apply は、そうしたどのリレーションにも成り立つことを伝える、別のエラーで止まる。挙げたテーブルは、トランザクションがもうその名前を解決しないので、最初の削除のときの名前で見つける。

  ```text
  kortopi: table app.log, whose counts the apply reads after the deletions, is gone from the transaction of the apply: a trigger, a rule, or a constraint trigger deferred to the commit dropped it while the apply ran, so the apply cannot tell what the transaction did there, and nothing was written: find the trigger, the rule, or the constraint trigger that drops table app.log, on that table or on another, and change it
  ```

- 最初の削除の前にトランザクションが書かなかったリレーションは、見落とす数を残さない。これは分かっている制限である。
  比較の外にあるパーティションを `DROP` するトリガーは、今までどおり、何も伝えずにその行を消す。宣言したパーティションのツリーのほかのパーティションがその例である。設定のテーブルを `DROP` するトリガーも同じである。
- 数が最初の削除のときと同じかそれ以上になり、しかも計画の範囲に収まる `TRUNCATE` やリフレッシュは見えない。これは分かっている制限である。
  削除が着くテーブルを空にしてから、計画が数えるだけの行をそこに挿入して削除するトリガーは通る。
  最初の削除のときにデータベースがビューで数えた挿入以上の行を残す、挙げたビューのリフレッシュも通る。
  そのときコミットのあとの行は、そのリフレッシュの挿入からそれを引いた数を伝え、それはデータベースの数ではない。
  最初の削除の前にトランザクションが書かなかったテーブルの数はそのとき0なので、その `TRUNCATE` が数を戻すことはない。

そのままのもの：

- 削除が着くテーブルのツリーの外にある、削除が着かないテーブル。その挿入は読まないので、そうしたテーブルに削除の記録を書くトリガーは今までどおり動く。
- 削除が着くテーブルを継承するが、そのパーティションでないテーブルは、ツリーの外にある別のテーブルである。kortopi が各テーブルを `ONLY` で読むからである（[宣言のファイル](../reference/declaration.ja.md)）。
  そうしたテーブルに削除した行を入れるトリガーは通る。これは分かっている制限であり、継承元のテーブルを `ONLY` なしで問い合わせれば、その行がまた返る。
- `allow_unplanned_changes` のテーブルは、ほかの数と同じくこの決まりから外れる（ADR-0051）。その挿入は今までどおり返され、コミットのあとに行 `Unplanned changes in <table>, by the counts of the database: ...` が伝える。
  削除の `SET NULL` か `SET DEFAULT` が行を別のパーティションへ動かしうる挙げたテーブルは、今までどおり計画に合わせる。
- `--allow-delete` のない apply が削除する行を残すテーブルの検査（ADR-0042）は、そのままである。これは最初の書き込みから数え、挿入を apply の挿入のものと比べる。実行が残す行に書き込みがすることを守るからである。
  この決まりは削除がすることを守り、最初の削除から数える。2つは同じ数、つまりセッションの一時テーブルを除いた `pg_stat_xact_user_tables` を読み、前の数をあとの数から同じやり方で引く。残りは、それぞれが守るものに応じて違う。

細かくするもの：

- ADR-0039 の「事後」の「変更が行を別のパーティションに動かしうるテーブルについては、挿入した行も読む」。削除が着くどのテーブルについても読む。
  「ほかのどのテーブルも上のとおりに確かめ、その挿入は読まない」。削除が着くテーブルは挿入を得ない。
  見えないものの1つ「削除の間にトリガーやルールが挿入する行。ただし、削除の変更が行を別のパーティションに動かしうるテーブルへのものは除く」。見えないのは、削除が着かないテーブルに挿入する行だけである。
- ADR-0039 の結果の「良い点：apply の出力は、削除がほかのテーブルで消して変えた行を挙げ、apply はそれをコミットの前に確かめた」。削除が着くテーブルに行を挿入するトリガーやルールも、今は apply を止める。
- ADR-0042 の「細かくするもの」の「削除の間にトリガーやルールが挿入する行（略）は削除のあとの検査からは見えないが、コミット前の比較がそれを見る」。削除のあとの検査は、削除が着くテーブルではそうした行を見て、先に止める。
  その結果の「削除のトリガーがモード `sync` の宣言したテーブルに挿入する行は、削除のあとの検査が見ないが、今は apply を止める」。削除が着くテーブルでは削除のあとの検査が止め、`allow_unplanned_changes` がそのテーブルを挙げるときは今もコミット前の比較が止める。
- ADR-0051 の「テーブルを挙げて手放すもの」の「設定が挙げないテーブルは、ADR-0039 の検査と、そこで見えないとされるものを保つ。そこでも、（略）トリガーが行をもう一度挿入すれば、数えた行が残りうる」。設定が挙げないテーブルでは、行をもう一度挿入するトリガーが、今は apply を止める。
  その「ADR-0039 を細かくする」の「見えないもののうち『削除の間にトリガーやルールが挿入する行』。挙げたテーブルでは、そうした挿入を数えて伝える」。削除が着き、設定が挙げないテーブルでは、それは apply を止める。
- ADR-0051 の「削除のあとの検査」で、テーブルを挙げる助言は「挙げても通らないところでは伝えない。数が計画を下回るときと、削除が行をパーティションの間で動かしうるテーブルである」。モード `sync` の宣言したテーブルやパーティションへの挿入については、残らない行についてだけ設定を勧める。
- ADR-0039 の見えないものの1つ「`TRUNCATE` でトリガーがテーブルから空にする行。PostgreSQL はそれを削除した行として数えない。波及が着かないテーブルのものである」。
  そこでは今もそのとおりであり、`TRUNCATE` がそうしたテーブルの数を戻すと、今はその数を0から数える。
  削除が着くテーブルか設定が挙げるテーブルの数を、最初の削除のときより下に戻す `TRUNCATE` は、今は apply を止める。同じかそれ以上に数を残すものは見えないままである。
- ADR-0048 の決まりの「apply はコミットの前に止まる。エラーは最初の変更を挙げ、ほかのセッションがどのテーブルのどのオブジェクトに何をしたかを伝え（略）」。
  apply のトランザクション自身が `DROP` した、比較のテーブルを先に挙げる。それは、ほかのセッションの変更としてではなく、そのとおりに挙げる。

### 結果

- 良い点：トリガーやルールが、出力が削除したと示す行を戻すとき、apply はもうコミットしない。コミット前の比較が読まない、宣言が持たないテーブルでも同じである。ただし、削除の間の `TRUNCATE` が計画に合う数をテーブルに残すときと、行がそのテーブルを継承するテーブルに入るときは別である。
- 良い点：検査は、すでに読んでいた数を、同じ1つの問い合わせでリレーションごとに読む。新しい問い合わせも権限もオブジェクトも要らない。
- 良い点：削除が着かないテーブルへの削除の記録はそのまま動く。意図して挿入するトリガーを持つチームはそのテーブルを挙げ、データベースがそこで数えた挿入をコミットのあとに読める。
- 悪い点：これは互換性を壊す変更である。以前はコミットした `--allow-delete` の apply が、データベースが削除の着くテーブルへの挿入を数えたとき、今はコミットの前に止まり、何も変えない。
  - そうしたテーブルの行やほかのテーブルの行が削除されるか変わるとき、そのテーブルに行を挿入するトリガーやルール。削除した行を戻す行、削除した行の代わりの行、`SET NULL` が行を変えるテーブルの履歴の行がこれに当たる；
  - そうしたテーブルに行を挿入する、コミットまで遅らせた制約トリガー。apply の挿入や更新の制約トリガーも、削除のあとで動くので含む；
  - そうした挿入を、ロールバックするブロックの中で試みるトリガー；
  - 宣言したパーティションの削除の記録を、そのツリーの別のパーティションに書くトリガー；
  - 削除が着くテーブルか設定が挙げるテーブルに、トランザクションが書いたあとで、その数を最初の削除のときより下に戻す `TRUNCATE`；
  - 設定が挙げるビューに、トランザクションが書いたあとで、その数を最初の削除のときより下に戻す、`CONCURRENTLY` のない `REFRESH MATERIALIZED VIEW`。
    データベースがそのとき数えたビューへの挿入より少ない行を残すリフレッシュがそうする；
  - トランザクションが書いたあとで、設定が挙げるテーブルやそのパーティションを `DROP` するトリガー；
  - トランザクションが書いたあとで、スキーマの比較が比べない、削除が着くツリーのパーティションを `DROP` するトリガー。宣言したパーティションのツリーのほかのパーティションがその例である。

  既存の利用者がすること：トリガーを変えて削除が着かないテーブルに挿入させる。挿入が意図したものなら、`kortopi.toml` の先頭の `allow_unplanned_changes` にそのテーブルを挙げる（ADR-0051）。すると apply はコミットし、その挿入をコミットのあとに伝える。
  モード `sync` の宣言したテーブルやパーティションは宣言にない行を持たない。そのため、そこへの挿入についてそのツリーを挙げて通るのは、挿入した行が残らないときだけである。
  ブロックが挿入をロールバックするときがそれに当たる。行が残るトリガーは変える。削除の間のそうしたテーブルの `TRUNCATE` はやめ、そのとき挙げたテーブルを `DROP` するトリガーもやめる。
  トリガーが `CONCURRENTLY` なしでリフレッシュする挙げたビューは、設定から外すか、トリガーが `CONCURRENTLY` でリフレッシュするようにする。
  記録のように、削除が着かないテーブルに行を挿入する削除のトリガーには、何も要らない。そのテーブルを空にするか `DROP` するトリガーや、設定が挙げないビューをリフレッシュするトリガーも同じである。
- 悪い点：数はデータベースの数なので、トリガーのブロックがロールバックした挿入も、行が戻らないのに apply を止める。
- 悪い点：削除した行を戻す行と、履歴の行のように、トリガーがそのテーブルに挿入するほかの行を、検査は見分けられない。設定がそのテーブルを挙げない限り、どちらも apply を止める。
- 悪い点：`SET NULL` か `SET DEFAULT` が行を別のパーティションへ動かしうるテーブルでは、挿入と移動を数だけで見分ける。ADR-0039 のとおり、そこで行を削除して別の行を挿入するトリガーは、更新の幅が残るところでは通る。
- 悪い点：上のとおり、数を最初の削除のときと同じかそれ以上に、計画の範囲で残す `TRUNCATE` は、削除がそのテーブルにしたことを今も隠す。
- 悪い点：削除が着くテーブルを継承するテーブルは、そのツリーにない。削除した行をそこに入れるトリガーは通り、着くテーブルを `ONLY` なしで問い合わせるとその行が返る。

### 確認の方法

- `make check-all` での PostgreSQL 15〜18 に対する結合テスト。`internal/postgres` で次を確かめる。
  - `TestApplyEffectOfInsertionsWhereTheDeletionsReach`。どのエラーも全体で比べる。issue 70 のトリガーを、設定なしとありで確かめる。
    計画が行を削除するテーブルの、トリガーと削除した行を使う文単位のトリガー、削除のトリガーが書く記録のテーブルのトリガー、`DO ALSO INSERT` のルールが、カスケードの着くテーブルに挿入する場合を確かめる。
    削除が着くツリーの別のパーティションに挿入するトリガーを、ツリーを挙げない場合と挙げる場合で確かめる。
    削除した行をトリガーが戻す、モード `sync` の宣言したパーティションを確かめる。そのエラーは残らない行についてだけ設定を勧め、ツリーを挙げるとコミット前の比較が止める。
    別のパーティションに記録を書くトリガーを持つ宣言したパーティションを、ツリーを挙げない場合と挙げる場合で確かめる。
    `SET NULL` と `SET DEFAULT` が着くテーブルへの削除の記録と、`SET DEFAULT` が変える行を確かめる。
    削除が着くテーブルの数を戻し、issue 70 のトリガーが戻す行を隠す `TRUNCATE` を確かめる。この決まりがなければ、それはコミットする。
    トランザクションが書いたあとでトリガーが空にするか `DROP` する記録を確かめる。
    トランザクションが書いたあとで、設定が挙げるテーブルをトリガーが空にする場合、`DROP` する場合、そのパーティションを `DROP` する場合を確かめる。
    トランザクションが書いた、宣言したパーティションの隣のツリーのパーティションをトリガーが `DROP` する場合と、トリガーが `DROP` する、削除の着くテーブルも確かめる。
    トリガーがリフレッシュするマテリアライズドビューを、`CONCURRENTLY` なしで挙げない場合と挙げる場合、`CONCURRENTLY` ありで挙げる場合で確かめる。
    注文を継承するテーブルに行を戻すトリガーも確かめ、それはコミットする。
    削除が着かないテーブルへの削除の記録も確かめる。
    1回の apply で挿入と削除をする宣言したテーブルと、その挿入のトリガーが削除の着くテーブルに挿入する場合を確かめる。apply の挿入と削除の、コミットまで遅らせた制約トリガーを確かめる。
    ロールバックするブロックの中の挿入と、`SET NULL` の変更のトリガーが変わったテーブルに挿入する場合を確かめる。`SET NULL` が別のパーティションへ動かす行を、それだけの場合と、もう1行挿入するトリガーがある場合で確かめる。
    名前にドットを含むテーブルと、削除した行をトリガーが戻すモード `sync` の宣言したテーブルも確かめる。
    ブロックが行を戻してロールバックする場合も、設定なしとありで確かめ、ありではコミットする；
  - `TestApplyChecksTheResult`。削除のトリガーがモード `sync` の宣言したテーブルに加える行を、削除のあとの検査が止めることと、設定がそのテーブルを挙げるときはコミット前の比較が止めることを確かめる；
  - `TestApplyEffectThatMovesRowsBetweenPartitions` と `TestApplyUnplannedChanges` は、そのケースを保つ。
- `cmd/kortopi` の `TestApplyInsertionsWhereTheDeletionsReachCommand` が、issue 70 をコマンドを通して各バージョンで動かす。設定なしではエラーと行を、設定ありでは計画の行、コミットのあとの行、データベースが持つ行を確かめる。

## 選択肢の長所と短所

### 削除が着くすべてのテーブルへの挿入を、計画が説明するものに限る

- 良い点：検査がすでに読む数で、issue 70 の apply を止める。
- 良い点：削除が着かないテーブルに書くトリガーは、そのまま動く。
- 悪い点：設定が挙げない限り、削除が着くテーブルは、削除のトリガーから履歴の行もほかの行も得られなくなる。
- 悪い点：数は、ブロックがロールバックしたものも含む。

### すべてのテーブルへの挿入を、計画が説明するものに限る

- 良い点：削除のトリガーは、見えないところで行を挿入できなくなる。
- 悪い点：削除のトリガーのよくある使い方である削除の記録が、削除をするどの apply も止める。チームは記録のテーブルをすべて挙げることになり、それはそのテーブルの削除と更新の検査も外す。

### 削除のあとで、計画が削除すると示す各行をそのキーで探し、残っていれば止める

- 良い点：戻した行を、数ではなくキーで見つけられる。
- 悪い点：たどる処理は行をその識別子 `tableoid` と `ctid` で控え、新しい行はそれを共有しない。検査は削除が着く各テーブルを、カタログの主キーか一意キーでもう一度読む必要がある。どちらもないテーブルには、探すキーがない。
- 悪い点：削除した行の代わりに別のキーで行を挿入するトリガーは通る。

### 挿入を検査の外に置き、リファレンスでそう伝える

- 良い点：今コミットする apply は、どれも止まらない。
- 悪い点：トリガーが行を戻すところで、apply の出力は誤ったままになる。リファレンスは警告できても、何もそれを止めない。

## 補足

- [The Cumulative Statistics System](https://www.postgresql.org/docs/current/monitoring-stats.html)：`pg_stat_xact_user_tables` について。トランザクションの数は、サブトランザクションがロールバックしたものも含む
- [Overview of trigger behavior](https://www.postgresql.org/docs/current/trigger-definition.html)：行を書く `AFTER DELETE` のトリガーについて
- 利用者向けのリファレンス：[docs/reference/apply.ja.md](../reference/apply.ja.md#削除が着くテーブルにトリガーが挿入する行)

<!-- i18n-source: ADR-0053-stop-an-apply-on-insertions-into-the-tables-that-its-deletions-reach.md sha256:1b1c69d935c3dc43256cde8c2325387abed5074d758a9d9df51fb3197b45340b -->
