---
status: accepted
date: 2026-11-29
---

# ADR-0057: SQL としての計画では、リテラルの読み方を変え、リテラルでは運べない設定をすべて固定する

## 背景と課題

ADR-0029 は、SQL としての計画の値をすべて、どのセッションでも同じに読める形のリテラルとして書く。そして、リテラルでは運べない3つの設定 `client_encoding`・`lc_monetary`・`xmloption` を `SET LOCAL` で固定する。
値の読み方を変えるほかの設定には手を付けない。「後述のリテラルは、それらに左右されないから」である。
その後 ADR-0037 は、計画と適用が読むための設定に `array_nulls` と `timezone_abbreviations` の2つを加えたが、スクリプトはそのままにした。

実際には、リテラルは `array_nulls` に左右される。
計画は NULL の要素を持つ配列を `{a,NULL}` と出力し、`array_nulls` が off なら、PostgreSQL は引用符のない `NULL` をテキスト `NULL` と読む。
ロールやデータベースが `array_nulls` を off にしたセッションでスクリプトを実行したとする。計画が NULL の要素を示した `text[]` の列には、スクリプトは `{a,"NULL"}` をエラーなしで書き、`integer[]` の列では失敗する（issue 54）。古い版の PostgreSQL 向けに書かれたアプリケーションは、この設定を必要とすることがある。
どんな形のリテラルでもこれは避けられない。この設定のもとでは、配列のテキストで NULL の要素を書く方法がなく、複合型や配列のドメインの中でも同じだからである。

セッションのどの設定が、スクリプトのリテラルの意味を変えうるのか。そのうちどれを、スクリプトは固定するのか。

## 判断の基準

- スクリプトの値は、それを実行するセッションの設定にかかわらず、計画にとっての意味を保つ（ADR-0029）。
- スクリプトは、同じトランザクションでマイグレーションの残りが自分の SQL を読む読み方を、できるだけ変えない（ADR-0029）。そのため、設定を固定するのは、リテラルがそれなしでは済まないときだけである。
- スクリプトと適用は同じ行を書く（ADR-0029）。一方、適用の書き込みはセッションの設定で動く（ADR-0037）。

## 検討した選択肢

- `array_nulls` と `timezone_abbreviations` も、計画が読むとおりに固定する
- `array_nulls` だけを固定する
- NULL の要素を持つ配列を、`array_nulls` に左右されない形で書く
- 計画が固定する設定をすべて固定する

## 決定

採用：「`array_nulls` と `timezone_abbreviations` も、計画が読むとおりに固定する」。2つはどちらも、スクリプトのリテラルに、計画が読んだのとは別の値を意味させうる。どちらも、リテラルの形では避けられない。そして、値の読み方を変える PostgreSQL のほかの設定は、どれもスクリプトのリテラルの意味を変えない。

PostgreSQL 15〜18 での、各設定がスクリプトのリテラルに及ぼすものは次のとおりである。

| 設定 | スクリプトのリテラルに及ぼすもの | スクリプトでの扱い |
|---|---|---|
| `client_encoding` | ASCII でないテキストの読み方を決める。 | `UTF8` に固定する（ADR-0029）。 |
| `lc_monetary` | `money` の読み方を決める。`de_DE.utf8` のもとでは、計画の出力するテキスト `'$1,234.56'` は失敗し、`'1234.56'` はエラーなしで 123456.00 と読む。 | `C` に固定する（ADR-0029）。 |
| `xmloption` | `xml` の断片を内容として読むか、文書として読んで失敗するかを決める。 | `content` に固定する（ADR-0029）。 |
| `array_nulls` | off なら、`'{a,NULL}'` を `a` とテキスト `NULL` の配列と読む。複合型やドメインの中でも同じであり、`integer[]` では失敗する。 | この記録で `on` に固定する。 |
| `timezone_abbreviations` | PostgreSQL は、日付や時刻の語を、自分の語より先に、組の略称の中から探す。PostgreSQL の同梱する組 `Default`・`Australia`・`India` は、計画の出力する語をどれも略称にしていない。しかし、サーバーが組のディレクトリに持つ組は、`BC` や `infinity` を略称にできる。`BC` を略称にする組のもとでは、`'0044-03-15 BC'` をエラーなしで紀元後44年の日付と読む。PostgreSQL 18 では、次の行のとおり、`TimeZone` の示すタイムゾーンの略称が組より先に来る。 | この記録で `Default` に固定する。 |
| `DateStyle` | 変えない。日付は `YYYY-MM-DD` と出力し、どの形式でも同じに読む。 | 手を付けない（ADR-0029）。 |
| `IntervalStyle` | 変えない。期間は、符号の要る部分すべてに符号を持ち、`sql_standard` でも同じに読む。 | 手を付けない（ADR-0029）。 |
| `TimeZone` | 変えない。`timestamptz` と `timetz` はオフセットを持つ。PostgreSQL 18 では、`TimeZone` は略称の読み方も決める。それが示すタイムゾーンの略称が、`timezone_abbreviations` の略称より先に来る。そのため `Asia/Shanghai` のもとでは、`'2026-01-01 00:00:00 CST'` を中国標準時として、前日の UTC の 16:00 と読む。`UTC` のもとと PostgreSQL 15〜17 では、アメリカの中部標準時として UTC の 06:00 と読む。計画の出力するリテラルは略称を持たないが、`on_insert` の値は持ちうる（後述）。 | 手を付けない（ADR-0029）。 |
| `standard_conforming_strings` | 変えない。リテラルは、バックスラッシュのない標準の文字列か、エスケープ文字列である。 | 手を付けない（ADR-0029）。 |
| `backslash_quote` | 変えない。リテラルは `'` を `''` と書き、`\'` とは書かない。 | 手を付けない。 |
| `escape_string_warning` | 変えない。警告するだけであり、しかも標準の文字列の中のバックスラッシュしか警告しない。リテラルはそれを持たない。 | 手を付けない。 |
| `bytea_output`・`extra_float_digits`・`quote_all_identifiers` | 変えない。値と名前の出力のしかたを決めるだけで、読み方は決めない。 | 手を付けない（ADR-0029）。 |
| `lc_numeric`・`lc_time` | 変えない。`to_char` と `to_number` の働きを決める。`de_DE.utf8` のもとでも、`'1234.5'` は数として、`'2026-03-15'` は日付として、`C` のもとと同じに読む。 | 手を付けない。 |
| `xmlbinary` | 変えない。`xml` の関数が `bytea` を書くしかたを決める。 | 手を付けない。 |
| `default_text_search_config` | 変えない。`tsvector` と `tsquery` の入力は構成を使わない。構成を使うのは `to_tsvector` などの関数だけである。 | 手を付けない。 |
| `transform_null_equals` | 変えない。文に書いた `= NULL` を `IS NULL` に変える設定であり、スクリプトが比べるのは、決して NULL にならないキーだけで、しかも `OPERATOR("pg_catalog".=)` で比べる。 | 手を付けない。 |
| `search_path` | データベースのオブジェクトを名前で指す型の値の読み方を決める。`regclass`・`regtype`・`regproc`・`regprocedure`・`regoper`・`regoperator`・`regconfig`・`regdictionary`・`regcollation` であり、配列・ドメイン・複合型の中でも同じである。計画は検索パスを `pg_catalog` にして読むので、`pg_catalog` のオブジェクトをスキーマなしで出力する。パスが `pg_catalog` より前にスキーマを挙げるセッションは、そうした名前を、そのスキーマのオブジェクトとして読む。スクリプトのほかの名前はどれもスキーマを持ち、ほかのリテラルは、受け取る列の型を取る。 | 手を付けない（ADR-0029）。限界である（後述）。 |

`row_security` や `session_replication_role` のように、文がどの行を見るか、トリガーや外部キーが何をするかを決めるセッションの設定は、どのリテラルも変えない。ADR-0029 と ADR-0037 のとおり、スクリプトの文はそれらの設定で動く。
拡張の設定は、その拡張の型の読み方を変えうる。この記録が扱うのは、PostgreSQL 自身の設定である。

決まりは次のとおりである。

- スクリプトは、ADR-0029 の3つの文のあとに、計画が読むときの値でさらに2つの設定を、トランザクションの終わりまで固定する。`SET LOCAL array_nulls = on;` と `SET LOCAL timezone_abbreviations = 'Default';` である。
- その前のコメントは変えない。設定は、値に計画にとっての意味を保たせる。スクリプトが `on_insert` の値を持つときは、その値を除く（ADR-0035）。`on_insert` の値は、配列を適用と同じく読むようになる。ただし、なおセッションの `TimeZone` と `DateStyle` で読む。略称は、PostgreSQL 15〜17 では適用と同じく組 `Default` で読む。PostgreSQL 18 では、セッションの `TimeZone` のタイムゾーンの略称が先に来る。`TimeZone` が `Asia/Shanghai` のもとでは、`on_insert = { at = "2026-01-01 00:00:00 CST" }` は、スクリプトでは UTC の `2025-12-31 16:00:00` になる。`UTC` で読む適用では、UTC の `2026-01-01 06:00:00` になる。スクリプトは `on_insert` の値を設定のテキストのまま書く。`now` を、スクリプトを実行するトランザクションの時刻にするためである（ADR-0035）。そして、スクリプトのトリガーが見る `TimeZone` は固定しない。こうした値はオフセット付きで書く。

同じ理由で、スクリプトは `search_path` も固定しない。文が発火させる既定値とトリガーは、適用の書き込みと同じく、セッションのパスで動く（ADR-0037）。そのため、`regtype` や `regclass` のようにオブジェクトを指す型の値は、別のスキーマのオブジェクトとして読まれることがある。例を挙げる。スキーマ `s` に `s.text`・`s.pg_class`・`s.english`・`s.now()` があるとする。そして、`regtype`・`regclass`・`regconfig`・`regproc` の列に `text`・`pg_class`・`english`・`now` を宣言したとする。`PGOPTIONS='-c search_path=s,pg_catalog'` のもとで、スクリプトは `s.text`・`s.pg_class`・`s.english`・`s.now` を書く。同じオプションの適用は `pg_catalog` のオブジェクトを書く。次の計画はその違いを示す。これらの値をスキーマ付きで書くには、配列・ドメイン・複合型のテキストや、`regprocedure` と `regoperator` の引数の型を、kortopi 独自の規則で分解しなければならない（ADR-0009）。そこでスクリプトはこれらを計画の出力するとおりに書き、リファレンスは、そうした値を持つスクリプトを `pg_catalog` より前にスキーマを挙げない検索パスで実行するように示す。

適用には、この抜けがない。適用の書き込みは、宣言した行を、固定した設定で読んで列の型にした一時テーブルから取り、リテラルを持たない（ADR-0037）。そのため、セッションの `array_nulls` と `timezone_abbreviations` は、適用が書くものを何も変えない。`TestSettingsThatChangeHowValuesRead` が両方についてこれを示し、`PGOPTIONS='-c array_nulls=off'` での適用も、`{a,NULL}` の NULL の要素を書く。適用の `on_insert` の値も、固定した設定で読む（ADR-0037）。

この記録は、ADR-0029 を詳しくする。ADR-0029 のスクリプトは3つの設定を固定し、値の読み方を変えるほかの設定には手を付けなかった。また、スクリプトと適用の書き込みは `lc_monetary` と `xmloption` で異なる、という ADR-0037 の注記も詳しくする。両者は `array_nulls` と `timezone_abbreviations` でも異なる。スクリプトが発火させるトリガーは `on` と `Default` を見て、適用が発火させるトリガーはセッションの値を見る。

### 結果

- 良い点：`array_nulls` が off のセッションでも、出力した日付の語を略称にする組のセッションでも、スクリプトは計画の示す行を書く。
- 良い点：固定する設定は、どれもリテラルがそれなしでは済まない設定である。そのため、ADR-0029 の決まりが意図どおりに成り立つ。スクリプトは、リテラルでは運べないものを固定し、それ以外は固定しない。
- 良い点：スクリプトの `on_insert` の値は、配列を適用と同じく読むようになる。PostgreSQL 15〜17 では、略称も同じく読む。
- 悪い点：2つの設定はトランザクションの終わりまで続く。そのため、同じトランザクションでスクリプトのあとにマイグレーションが実行する SQL は、配列を `array_nulls` が on のもとで、略称を組 `Default` で読む。PostgreSQL 18 では、略称は `TimeZone` のタイムゾーンのものが先に来る。ほかの値を当てにするマイグレーションは、スクリプトのあとでそれを設定し直す。
- 悪い点：スクリプトが発火させるトリガーは、`array_nulls` が on で組が `Default` の設定を見る。同じトリガーでも、適用のもとではセッションの値を見る。
- 悪い点：PostgreSQL の同梱する組では、`timezone_abbreviations` の場合を示せない。そこでテストは、テストのサーバーに独自の組を入れてそれを示す。
- 悪い点：`regtype` や `regclass` のようにオブジェクトを指す型の値は、スクリプトを実行するセッションの検索パスで読まれる。そのため、`pg_catalog` より前にスキーマを挙げ、そこに `pg_catalog` と同じ名前のオブジェクトがあるパスでは、スクリプトは適用と別のオブジェクトを書く。
- 悪い点：PostgreSQL 18 では、タイムゾーンの略称で書いた `on_insert` の値は、スクリプトを実行するセッションの `TimeZone` で読まれる。スクリプトはそれを固定せず、適用は `UTC` で読む。
- 悪い点：テストのサーバーには、`money` が `C` と異なるロケールがない。そのため、ADR-0029 のとおり、テストが示すのは、そこで `lc_monetary` を固定しても害がないことだけである。上の表の `lc_monetary`・`lc_numeric`・`lc_time` の働きは、ロケール `de_DE.utf8` を加えた使い捨てのサーバーで確かめた。

### 確認の方法

- `internal/postgres` の単体テスト `TestScriptStatements` が、設定の5つの文を固定する。
- `make check-all` の、PostgreSQL 15〜18 に対する `internal/postgres` の結合テストは、スクリプトとリテラルを、ADR-0029 のほかの設定へ2つを加えたセッションで実行する。`array_nulls` を off にし、`timezone_abbreviations` を、テストがサーバーへ入れる組とする。この組は `BC` を、UTC より10時間進んだタイムゾーンとする。
  - `TestScriptLikeAnApply` は、スクリプトのあとの行を、適用のあとの行と比べる。`text[]` を NULL の要素を持つ配列に変える型のケースと、日付を紀元前の日付に変えるケースを含む。スクリプトに `array_nulls` がなければ、スクリプトは `integer[]` で `invalid input syntax for type integer: "NULL"` を出して失敗する。`timezone_abbreviations` がなければ、適用が `0044-03-15 BC` を書くところに `0044-03-15` を書く。
  - `TestLiteralsInOtherSessions` は、どのリテラルも同じ値として読み戻す。日付 `0044-03-15 BC` と timestamp `0001-01-01 00:00:00 BC` もそこに含まれる。
  - `TestSettingsThatChangeHowValuesRead`（ADR-0037）は、セッションがこの2つを何に設定していても、適用が同じ行を書くことを示す。

## 選択肢の長所と短所

### `array_nulls` と `timezone_abbreviations` も、計画が読むとおりに固定する

- 良い点：リテラルの読み方を変える PostgreSQL のどの設定についても、スクリプトはリテラルを計画が読んだとおりに読む。
- 悪い点：トランザクションの残りで、さらに2つの設定が続く。

### `array_nulls` だけを固定する

- 良い点：ロールやデータベースの設定が起こしうる場合を直し、トランザクションの略称には手を付けない。
- 悪い点：サーバーが持つ略称の組は、紀元前の日付をエラーなしで紀元後の日付に変える。スクリプトはそれをしないと約束している。

### NULL の要素を持つ配列を、`array_nulls` に左右されない形で書く

- 良い点：スクリプトは、これ以上設定を固定しなくて済む。
- 悪い点：どのリテラルにもできない。`array_nulls` が off なら、配列のテキストで NULL の要素を書く方法がない。`ARRAY[...]` の構築子はリテラルではなく、各要素の型を要する。複合型の中の配列でも同じであり、kortopi は値を独自の規則で分解しなければならなくなる（ADR-0009）。
- 悪い点：紀元前の日付は、どの形でも `BC` の語なしでは書けない。そのため、`timezone_abbreviations` はなお固定が要る。

### 計画が固定する設定をすべて固定する

- 良い点：スクリプトは、何もかも計画と同じに読む。
- 悪い点：ADR-0029 がこれを退けた。`TimeZone`・`DateStyle`・`standard_conforming_strings`・`search_path` は、それを要しないリテラルのために、マイグレーションの残りが自分の SQL を読む読み方を変えてしまう。

## 補足

- [`array_nulls`](https://www.postgresql.org/docs/current/runtime-config-compatible.html#GUC-ARRAY-NULLS) と、[配列の入力](https://www.postgresql.org/docs/current/arrays.html#ARRAYS-IO)
- [`timezone_abbreviations`](https://www.postgresql.org/docs/current/runtime-config-client.html#GUC-TIMEZONE-ABBREVIATIONS) と、[略称の設定ファイル](https://www.postgresql.org/docs/current/datetime-config-files.html)
- [日付と時刻の入力の解釈](https://www.postgresql.org/docs/current/datetime-input-rules.html)（語を、PostgreSQL の語より先に略称の中から探す）
- 利用者向けの説明：[docs/reference/plan.ja.md](../reference/plan.ja.md#スクリプトの値)

<!-- i18n-source: ADR-0057-pin-in-the-plan-as-sql-every-setting-that-no-literal-can-carry.md sha256:b51871bb8176d89d0fee979e9a804f63270fbab7902fe75cd40dc71b8c0a7df1 -->
