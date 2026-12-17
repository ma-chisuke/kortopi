---
status: accepted
date: 2026-12-17
---

# ADR-0083: エラーの助言には、残るすべての原因を挙げ、kortopi が拒む手順や解決にならない手順は挙げない

## 背景と課題

4つのエラーの助言に問題があった。原因を挙げないもの、kortopi が拒む手順や解決にならない手順を挙げるもの、1つの誤りの部分ごとに実行を1回要するものである。

- 挿入か更新が自分のテーブルの `NOT NULL` の列に NULL を書くと、次の助言を得た（issue 92）。

  ```text
  column "label" gets no value: declare the column, or give it a default
  ```

  計画はそれより前に止まる。`NOT NULL` の列に宣言した NULL と、既定値がなく宣言も `on_insert` も挙げない `NOT NULL` の列である（ADR-0026）。そのため、apply がその文まで来たときは、宣言した値は原因でなく、列を宣言しても解決しない。NULL は、トリガーから来るか、そのテーブル自身への外部キーの `ON UPDATE SET NULL` か `SET DEFAULT` から来る。何も挙げない列では、NULL を返す既定値から来ることもある。ADR-0055 は、ほかのテーブルへの NULL についてはそう言うが、そのテーブル自身については言わない。
- テーブルにない宣言した列は、次のエラーで apply を止めた（issue 159）。

  ```text
  table catalog.plans has no column "legacy_flag" yet: apply the schema change first, and then the rows
  ```

  スキーマの変更が加える列と、スキーマが `DROP` した列を、kortopi は見分けられない。`DROP` した列には、適用するスキーマの変更がない。
- `14/07/2026` のように、PostgreSQL が別の日付の順序でなら読める日付は、PostgreSQL の次のヒントを得た（issue 159）。

  ```text
  Perhaps you need a different "DateStyle" setting.
  ```

  kortopi は `DateStyle` を `ISO, MDY` に固定する（ADR-0023）。SQL ファイルが別の日付の順序を `SET` すると拒み（ADR-0058、ADR-0066）、CSV ファイルはそれを設定できない。ヒントは、kortopi が拒む手順を挙げていた。
- カスケードで削除とぶつかる宣言した行は、1回の実行で1段ずつ報告された（issue 159）。ADR-0039 のたどる処理は、削除とぶつかる宣言した行から先へ進まないからである。削除する行の下に宣言した部分木があると、実行のたびに次の段を挙げた。`ON DELETE CASCADE` で互いを参照するカテゴリーがその例である。運用者は、1回の実行ごとに1段ずつ行を除いた。

エラーは、残る原因をどう見つけ、解決になる手順だけをどう挙げるのか。

## 判断の基準

- エラーは、確かめていない原因を挙げない。2つの原因を見分けられないところでは、両方を挙げ、それらを見分ける手順も挙げる（ADR-0055）。
- 助言は、kortopi が拒む手順も、解決にならない手順も挙げない。
- 1回の実行は、見つけられる誤りをすべて、まとめて報告する（ADR-0026）。
- 原因と助言の言い回しは、ADR-0082 と[ガイド](../guides/messages.md)に従う。
- エラーを説明する読み取りが失敗しても、元のエラーを隠さない。コミットする apply は、往復を増やさない（ADR-0055、ADR-0082）。
- PostgreSQL のエラーは、PostgreSQL が保証するもの、つまりコードと関数で見分ける。サーバーが訳す文面では見分けない（ADR-0056）。

## 検討した選択肢

- 計画とカタログが除ける原因を除き、残るそれぞれの原因をその手順とともに挙げる
- エラーごとに、それを起こしうるすべての原因を1つの決まった文で挙げる
- エラーを変えず、その場合を分かっている制限として挙げる

## 決定

採用：「計画とカタログが除ける原因を除き、残るそれぞれの原因をその手順とともに挙げる」。計画は、どの書き込みよりも前に宣言した値を検査する。カタログは、どの外部キーが列に書きうるかを伝える。そして、残るそれぞれの原因には固有の手順がある。

テーブル自身の列の NULL：

- SQLSTATE `23502`（`not_null_violation`）で失敗した挿入か更新は、残る原因を "or" でつないで挙げ、それぞれの手順を伝える助言を得る。対象は、書くテーブルの列のエラーと、テーブルを挙げないエラーである。

  ```text
  kortopi: insert into table app.rooms: null value in column "label" of relation "rooms" violates not-null constraint (detail: Failing row contains (1, null).): the insert wrote NULL into column "label" of table app.rooms, which does not allow it, through a trigger of the insert, since each row to insert gives the column a value: find the trigger among those that the plan names, and change it
  ```

- 原因は、apply が知っていることから決める。
  - 生成列：その式が、行のほかの値から NULL を出す。助言は、式が読む宣言した値か式を変えるよう伝え、そのあと、それらの値を書くトリガーを探すよう伝える。
  - 行が列に値を与える挿入：挿入のトリガーだけが原因である。値は宣言したものか `on_insert` のものである。計画は宣言した NULL で止まり、`on_insert` の値は NULL にならない（ADR-0035）。
  - どこも列を挙げない挿入：次の原因を挙げる。

    ```text
    the default of the column or of its domain, since neither the declaration nor on_insert names the column, or through a trigger of the insert
    ```

    計画は、既定値のないそうした列で止まる（ADR-0026）。そのため、列には既定値がある。助言は、列を宣言するか、`on_insert` で値を与えるか、スキーマで NULL でない既定値を与えるよう伝える。それでも止まるときは、トリガーを探すよう伝える。
  - 更新：比べる列を宣言した値にし、その値は計画が検査する。失敗のあと、apply はテーブル自身への外部キーを読む。テーブルのパーティションのものも含め、動作 `ON UPDATE SET NULL` か `SET DEFAULT` がその列を設定し、トリガーが `origin` のセッションで発火するものである。読み取りが見つけたキーをそれぞれ挙げ、そのあとに更新のトリガーを挙げる。

    ```text
    kortopi: update table app.categories: null value in column "parent_code" of relation "categories" violates not-null constraint (detail: Failing row contains (2, novels, null).): the update wrote NULL into column "parent_code" of table app.categories, which does not allow it, through ON UPDATE SET NULL of foreign key "categories_parent_code_fkey" of the table to itself, in a row that references a row to update, or through a trigger of the update: change or remove the rows that reference the rows to update first, or declare those rows with the values that they reference; if it stops again, find the trigger among those that the plan names, and change it
    ```

    `SET DEFAULT` は次のように言う。

    ```text
    ON UPDATE SET DEFAULT of foreign key "<name>" of the table to itself, with a default that is NULL or missing
    ```

    読み取りがキーを見つけないときは、更新のトリガーだけが原因であり、次のように言う。

    ```text
    through a trigger of the update, since the update writes no NULL itself, and no foreign key of the table to itself sets the column ON UPDATE
    ```

- この読み取りは、ADR-0055 の失敗のあとの読み取りである。ロールバックのあと、トランザクションの外で、すべての演算子をスキーマ付きで挙げ、その上限の中で読む。読み取りが失敗したときや割り込みが終わらせたときは、助言はテーブル自身への外部キーを、kortopi が除けなかった原因として次のように挙げる。挿入は何も読まない。計画が持つものから原因が分かる。

  ```text
  through an action of a foreign key of the table to itself that references a row to update, ON UPDATE SET NULL, or SET DEFAULT with a default that is NULL or missing, or through a trigger of the update
  ```

- 助言は、計画のトリガーの行を指す（ADR-0081）。それが `find the trigger among those that the plan names, and change it` である。どのトリガーが NULL を書いたかを、kortopi は読めない。

テーブルにない宣言した列：

- apply は、今までどおりそれで止まる。そのエラーはファイルを挙げ、2つの解決の道を挙げる。

  ```text
  kortopi: data/catalog/plans.csv: table catalog.plans has no column "legacy_flag": apply the schema change that adds the column first, and then the rows, or remove the column from the file, if the schema dropped it
  kortopi: nothing was changed
  ```

- `on_insert` が挙げる、テーブルにない列も同じエラーを得る。ただし、列を除く場所は `on_insert` である。

  ```text
  kortopi: data/kortopi.toml: on_insert of table facility.rooms names column "floor", which the table does not have: apply the schema change that adds the column first, and then the rows, or remove the column from on_insert, if the schema dropped it
  ```

- 計画の出力の行は `column <name>: known after the schema is applied` のままである。その言葉は ADR-0024 が決め、ADR-0016・ADR-0034・ADR-0035 がその上に立つ。計画は通り、その行は計画が比べない列を示す。止まる apply のエラーが、解決の道を伝える。
- データベースにないテーブルは、エラーを変えない。1つの SQL ファイルは複数のテーブルを宣言できる。そのため、テーブルを除くことは、1文で伝えられる手順にならない。

別の日付の順序の日付：

- SQLSTATE `22008`（`datetime_field_overflow`）の PostgreSQL のエラーのうち、関数 `DateTimeParseError` から来てヒントのあるものは、kortopi のヒントを得る。そのヒントは PostgreSQL のヒントに代わる。CSV ファイル・SQL ファイル・`on_insert` の値のどれでもそうする。

  ```text
  kortopi: data/ref/holidays.csv:2: column "day": date/time field value out of range: "14/07/2026" (hint: kortopi reads dates in the date order MDY, as 11/19/2026 for November 19, and a file cannot set another order: write dates as YYYY-MM-DD)
  ```

- PostgreSQL 15〜18 がその関数でヒントを付けるのは、セッションの日付の順序で月か日が範囲の外にあるときだけである。月の場所にある 12 より大きい日がその例であり、その読み方は日付の順序が決める。コードと関数は、メッセージのどの言語でも同じである。そのため、見分けるときに訳された文面を読まない。`2026-02-30` のように、どの順序でも範囲の外にある日付には PostgreSQL がヒントを付けないので、そのエラーは元のまま残る。

削除とぶつかる宣言した行：

- 削除をたどる処理は、カスケードが消す保存した宣言した行から先へも進む。カスケードが消す行から先へ進むのと同じである。そうした行を参照する行は、宣言したものなら、削除とぶつかる。カスケードが消す行の下と同じく、`ON DELETE CASCADE`・`SET NULL`・`SET DEFAULT` のどれでもそうである。これを木の終わりまで続ける。
- 1つの宣言したテーブルで、1つの外部キーを通じて削除とぶつかる行は、1つのエラーにまとめる。どの段から来た行も、どのテーブルの削除から来た行もまとめる。エラーは、前と同じく5行まで挙げ、ほかの行は数える。削除とぶつかる宣言した行を参照する行は、そのことを言う。

  ```text
  kortopi: data/m/node.csv: declared rows of table m.node reference rows that the deletions remove, through foreign key "node_parent_id_fkey" (parent_id) to table m.node, so ON DELETE CASCADE would delete them too, and the declaration contradicts itself: id=3 references id=2 and id=4 references id=3 (a declared row that ON DELETE CASCADE deletes): remove these rows from the declaration too, or point them at rows that stay
  ```

- 削除とぶつかる宣言した行は、どの書き込みよりも前に計画と apply を止める（ADR-0039）。そのため、たどる処理がその先で着く行は、実行が出す合計にも、確かめる合計にも入らない。
- たどる処理が文を増やすのは、カスケードが保存した宣言した行を消す外部キーについてだけである。増えるのは、それらの行を控える1つの文と、その先の段の文である。そうした行を見つけないたどる処理は、今までと同じ文を送る。

順に試す2つの手順の助言：

- 助言が1つの手順と、それで解決しないときの2つ目の手順を挙げるときは、2つ目を1つ目のあとに `; if it stops again,` で続ける。どちらもメッセージの最後の部分の中に置く。上の、更新のテーブル自身の NULL の助言がその例である。

  ```text
  change or remove the rows that reference the rows to update first, or declare those rows with the values that they reference; if it stops again, find the trigger among those that the plan names, and change it
  ```

- ADR-0063 と ADR-0082 のエラーのうち、ほかのセッションとトランザクションを見分けられないものも、この形をとる。`run the apply again, and make schema changes before an apply, not while it runs; if it stops again, find what ...` である。
- セミコロンは、メッセージのほかのどこにも置かない。部分の間はコロンで区切り、1つの部分の中の手順は「or」か「and」でつなぐ。これは[ガイド](../guides/messages.md)のとおりである。ガイドは、この決まりを例とともに持つ。

これは ADR-0025 を細かくする。

- 結果の「良い点：PostgreSQL のエラーは、詳細・ヒント・位置から求めたファイルの行とともに利用者に届く」：別の日付の順序の日付のエラーは、上のとおり、PostgreSQL のヒントに代えて kortopi のヒントとともに届く。

これは ADR-0026 を細かくする。

- 決まり3「データベースにまだない宣言したテーブルや列は、apply のエラーであり、すべてをまとめて報告する。先にスキーマの変更を適用する必要がある（ADR-0016、ADR-0007）」：これはテーブルについて成り立つ。列については、エラーが2つの解決の道を挙げる。列を加えるスキーマの変更と、スキーマが列を `DROP` したときに、その列をファイルか `on_insert` から除くことである。

これは ADR-0039 を細かくする。

- 「たどる処理は、そうした行から先へは進まない」：たどる処理は、上のとおり、カスケードが消す保存した宣言した行から先へ進む。`SET NULL` か `SET DEFAULT` が宣言した列を設定する宣言した行からは、今も先へ進まない。変わる行から先へ進まないのと同じである。挿入する行からも進まない。削除は、挿入する行をどのテーブルの中にも見つけないからである。

### 結果

- 良い点：テーブル自身の列の NULL は、トリガー、テーブル自身への外部キー、既定値のどれかを挙げる。宣言が挙げる列を宣言するよう言うことはなくなる。
- 良い点：テーブルにない宣言した列のエラーは、スキーマが `DROP` した列についても、何をすればよいかを伝える。
- 良い点：別の日付の順序の日付は、kortopi が受け入れる手順を得る。
- 良い点：1回の計画が、カスケードで削除とぶつかるすべての宣言した行を、どの段のものも挙げる。エラーは、外部キーと宣言したテーブルごとに1つである。
- 良い点：コミットする apply は、何も増やさない。テーブル自身への外部キーの読み取りは、失敗した更新のあとにだけ行う。たどる処理が文を増やすのは、削除とぶつかる宣言した行があるところだけであり、その行は実行を止める。
- 良い点：順に試す2つの手順の助言は、どのエラーでも同じように読める。2つ目の手順は、セミコロンのところで始まる。
- 悪い点：助言は、計画のトリガーをまとめて挙げる。どのトリガーが NULL を書いたかを、kortopi は読めないからである。
- 悪い点：何も挙げない識別列の助言は、今も原因の中にその既定値を挙げるが、その既定値は NULL を返さない。実行が読むカタログは、識別列を既定値のある列とまとめて扱うからである。
- 悪い点：コミットまで遅らせた制約トリガーが書く NULL は、今も列を宣言するか既定値を与えるよう助言される。コミットのときも、シーケンスを進める前の遅らせた制約の検査のときも同じである。これは分かっている制限である。
- 悪い点：削除とぶつかる挿入する行を参照する、別の挿入する行は、同じ実行では挙げない。削除は、挿入する行をテーブルの中に見つけないからである。前者を除くと、後者は外部キーのエラーを得る。
- 悪い点：テーブルにない列についての計画の出力の行は、今もスキーマの適用後に決まるとだけ言う。
- 悪い点：この記録より前のメッセージには、ほかの場所にセミコロンを持つものがある。外部キーが `ON DELETE SET DEFAULT` かもしれない削除の助言は、2つの原因を `; or` でつなぐ。それらは、変わるまでセミコロンを持ち続ける。
- 悪い点：出力が変わる。テーブル自身の列の NULL の助言、テーブルにない列のエラー、別の日付の順序の日付のヒント、削除とぶつかる宣言した行のエラーの文面が変わる。最後のものは、より多くの行を持ちうる。

### 確認の方法

- `internal/postgres` の単体テスト：`TestOwnNullAdvice` は、テーブル自身の列の NULL の原因のすべての分かれ道を確かめる。読み取りが失敗した場合も含む。`TestDateOrderHint` は、CSV ファイル・SQL ファイル・`on_insert` の値のヒントを、PostgreSQL の英語と日本語のヒントで確かめる。ヒントがないとき、別の関数から来たとき、別のコードのときに、エラーが元のままであることも確かめる。
- `internal/postgres` の単体テスト `TestOwnNullAdvice`・`TestReachableChange`・`TestTransactionFindings` は、順に試す2つの手順の助言を、それぞれのエラーの全文で確かめる。
- `internal/apply` と `internal/plan` の単体テスト：`TestRun` はテーブルにない列のエラーを確かめ、`TestBuildConflicts` は削除とぶつかる宣言した行を参照する行の言葉を確かめる。
- `make check-all` で、PostgreSQL 15〜18 に対する結合テストを行う。どれも、それぞれのエラーの全文を比べる。
  - `internal/postgres` の `TestApplyNamesTheCausesOfNullInItsOwnTable` は、issue 92 の3つの場合を確かめる。挿入のトリガー、更新のトリガー、テーブル自身への外部キーの `ON UPDATE SET NULL` である。パーティションテーブルの同じキーと、NULL を返す既定値も確かめ、何も変わらなかったことを確かめる。
  - `internal/postgres` の `TestDateInAnotherOrderGetsTheHintOfKortopi` は、CSV ファイル・SQL ファイル・`on_insert` の値と、どの順序でも範囲の外にある日付を確かめる。
  - `internal/postgres` の `TestEffectsNameEveryDeclaredRowInTheWay` は、次の3つを確かめる。issue 159 の部分木、エラーが5行で切るより深い部分木、端に `SET NULL` のあるテーブルをまたぐ部分木である。`TestEffectsOfRowsThatThePlanChanges` は、ほかの行の下で削除とぶつかる行を確かめる。
  - `cmd/kortopi` の `TestApplyCommand`・`TestOnInsertMistakes`・`TestDeclaredRowsInTheWay` は、コマンドの出力を確かめる。

## 選択肢の長所と短所

### 計画とカタログが除ける原因を除き、残るそれぞれの原因をその手順とともに挙げる

- 良い点：エラーが挙げる原因は、どれも kortopi が除けなかったものであり、どの手順も解決になりうる。
- 良い点：計画の検査と、実行が読むカタログで、ほとんどの原因はもう見分けられる。1つ増える読み取りは、失敗のあとにだけ行う。
- 悪い点：それぞれのエラーのコードが、計画の検査するものを知っている。計画が変わると、分かれ道が誤りになりうる。テストが、それぞれの場合のエラーの全文を比べる。

### エラーごとに、それを起こしうるすべての原因を1つの決まった文で挙げる

- 良い点：1つの文なら、読み取りも分かれ道も要らない。
- 悪い点：その文は、宣言した NULL のように計画が除く原因や、解決にならない手順を挙げる。ガイドと ADR-0055 はこれを認めない。
- 悪い点：削除とぶつかる宣言した行で止まるたどる処理には、答えにならない。

### エラーを変えず、その場合を分かっている制限として挙げる

- 良い点：何も変わらない。
- 悪い点：エラーは、kortopi が拒む手順や解決にならない手順へ運用者を送り続ける。木の段ごとに1回の実行も要し続ける。

## 補足

- `23502` と `22008` については [PostgreSQL Error Codes](https://www.postgresql.org/docs/current/errcodes-appendix.html)
- 日付のフィールドと日付の順序については [Date/Time Input Interpretation](https://www.postgresql.org/docs/current/datetime-input-rules.html)
- テーブル自身への外部キーの読み取りが読む [pg_constraint](https://www.postgresql.org/docs/current/catalog-pg-constraint.html) と [pg_trigger](https://www.postgresql.org/docs/current/catalog-pg-trigger.html)
- 利用者向けの説明：[docs/reference/apply.md](../reference/apply.ja.md#よくあるエラー)、[docs/reference/declaration.md](../reference/declaration.ja.md#よくある誤り)

<!-- i18n-source: ADR-0083-name-in-the-advice-of-an-error-every-cause-that-is-left-and-no-step-that-kortopi-refuses-or-that-cannot-help.md sha256:6ec63cd192732eb6cbb0c36d43cd5286fae4ff5b979e9fba71b249826b64d1bb -->
