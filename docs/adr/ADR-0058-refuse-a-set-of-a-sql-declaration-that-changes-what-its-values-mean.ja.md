---
status: accepted
date: 2026-11-29
---

# ADR-0058: SQL の宣言の値の意味を変える SET は、kortopi が読むときの値にするのでなければ拒む

## 背景と課題

SQL の宣言は、ダンプと同じく `SET` 文を持ちうる。kortopi はそのどれも実行せず、ファイルのどの値も、計画が固定する設定で読む（ADR-0015、ADR-0022、ADR-0023）。
ADR-0022 は、ファイルの値の意味を変える設定として5つを挙げる。`standard_conforming_strings`・`client_encoding`・`TimeZone`・`DateStyle`・`IntervalStyle` である。そして、そのどれかを計画が固定する値以外にする文をエラーにする。
それ以外の `SET` は、何も言わずに読み飛ばす。

この一覧には、同じだけ値の意味を変える設定が欠けている。
ADR-0037 は `array_nulls` と `timezone_abbreviations` を読むために固定し、ADR-0023 は `lc_monetary` を固定する。しかし、読み込む処理は、そのどれの `SET` も読み飛ばす（issue 55）。
`array_nulls` を off にして `'{a,NULL}'` を持つファイルは、`psql` にとっては `a` とテキスト `NULL` の配列を意味するが、kortopi は NULL の要素を計画する。
`timezone_abbreviations` を `Australia` にして `'2026-01-01 00:00:00 EST'` を持つファイルは、UTC より10時間進んだ時刻を意味するが、kortopi は5時間遅れた時刻を計画する。
`lc_monetary` を `de_DE.utf8` にして `'1.234'` を持つファイルは 1234.00 を意味するが、kortopi は 1.23 を計画する。
ADR-0023 は `xmloption` も固定する。`xmloption` を `document` にして断片を持つファイルは `psql` では失敗するが、kortopi はその断片を計画する。これは別の種類の違いである。`psql` は kortopi の読む値を拒むが、別の値として読む値はない。

`search_path` は別の扱いを要する。
kortopi は、検索パスを `pg_catalog` だけにしてファイルの名前を読む。そのため、テーブルにはスキーマが要り、`pg_catalog` の外の型へのキャストにもスキーマが要る。スキーマがなければ、計画はエラーで失敗する（ADR-0023）。
PostgreSQL は、型と演算子を、パスのスキーマより先に `pg_catalog` で探す。ただし、パスが `pg_catalog` をほかのスキーマのあとに挙げるときは別である。
スキーマ `s` が `numeric(10,0)` のドメイン `float8` を持つとしよう。パスを `s, pg_catalog` にするファイルの `'1.5'::float8` は、`psql` にとっては 2 を意味するが、kortopi は 1.5 を計画する。

読み込む処理は、`SET`・`SET LOCAL`・`SET SESSION`・`RESET`・`SELECT pg_catalog.set_config(...)` のそれぞれをどう扱うのか。どの設定に従い、どれを拒み、どれを読み飛ばすのか。

## 判断の基準

- 宣言の意味は1つであり、計画はそれを示す（ADR-0022）。ファイルの値の意味を変える文は、何も言わずに読み飛ばさない。
- `--data-only` と `--column-inserts` を付けた `pg_dump` の出力は、そのまま読める（ADR-0015）。
- エラーは、kortopi が接続する前に、ファイル・行・設定とその値・することを示す。
- 決まりは、のちの記録が読むために固定する設定についても、保ちやすいほど単純にする。

## 検討した選択肢

- 値の意味を変えるどの設定の `SET` も、kortopi が読むときの値にするのでなければ拒む
- そうした `SET` に従う。そのあとの値を、それが与える設定で読む
- そうした `SET` を警告付きで読み飛ばす
- ADR-0022 の5つの設定のままにする

## 決定

採用：「値の意味を変えるどの設定の `SET` も、kortopi が読むときの値にするのでなければ拒む」。読み込む処理は、ADR-0022 の5つの設定を、すでに接続する前にこのように決めている。同じ検査がほかの設定も扱え、検査を通ったファイルは、`psql` にとっても計画の示すものを意味する。

決まりは次のとおりである。

ファイルの値の意味を変える設定：

- 計画が値を読むために固定する設定すべてである（ADR-0023、ADR-0037）。ただし、値の読み方でなく出力のしかたを変える `extra_float_digits` と `bytea_output`、問い合わせが見る行を変える `row_security` は除く。後述のとおり PostgreSQL に値を拒ませることしかできない `xmloption` も除く。
- そのどれかを設定する文は、kortopi が読むときの値にするなら受け付ける。

  | 設定 | 受け付ける値 |
  |---|---|
  | `standard_conforming_strings` | `on` と、真を表すほかの書き方（ADR-0022） |
  | `client_encoding`（`SET NAMES` も） | `UTF8`・`UTF-8`・`utf_8`・`unicode`（大文字と小文字は問わない。ADR-0022） |
  | `TimeZone`（`SET TIME ZONE` も） | `UTC` か `Etc/UTC`（大文字と小文字は問わない）、またはオフセット `0`（ADR-0022） |
  | `DateStyle` | `ISO` だけか、`ISO` と `MDY`（順番と大文字・小文字は問わない。ADR-0022） |
  | `IntervalStyle` | `postgres`（大文字と小文字は問わない。ADR-0022） |
  | `array_nulls` | `on` と、真を表すほかの書き方 |
  | `timezone_abbreviations` | 書いたとおりの `Default`。PostgreSQL は、組のファイルを書いたとおりの名前で探す |
  | `lc_monetary` | 書いたとおりの `C` か `POSIX`。パーサは引用符のない `C` を `c` に変え、`c` というロケールはない |
  | `search_path`（`SET SCHEMA` も） | `pg_catalog` より前にスキーマを挙げないパス、`DEFAULT`、`FROM CURRENT` |

- `pg_catalog` より前にスキーマを挙げないパスは、ファイルの型と演算子を kortopi と同じところに見つけるか、kortopi の見つけない型を見つける。後者は計画を失敗させる。`SET` はパスのスキーマを1つずつ別の値として書き、`set_config` は1つの文字列に書く。読み込む処理は、その文字列を PostgreSQL と同じに分ける。名前はコンマで区切り、二重引用符で囲んだ名前はそのまま、それ以外の名前は小文字にする。PostgreSQL が拒む文字列と、定数でない値はエラーである。
- `TO DEFAULT` と `FROM CURRENT` は、設定にセッションの値を与える。値を NULL にする `set_config` も同じである。その値はファイルからは分からないので、表の設定のうち `search_path` 以外ではエラーである。`search_path` では、この2つはどのスキーマも挙げない。ファイルがその文を持つかどうかにかかわらず、kortopi はセッションのパスを `pg_catalog` に置き換えるからである。
- この決まりは、`SET`・`SET LOCAL`・`SET SESSION`・`SELECT pg_catalog.set_config(...)` で同じである。`SET LOCAL` と、`true` を付けた `set_config` は、トランザクションブロックの中でしか効かない。そのため、`psql` がそれを実行するかどうかは、ファイルの実行のしかたで決まる。読み込む処理は、どちらにしてもそれを拒む。
- エラーは ADR-0022 と同じ形である。`<file>:<line>: <setting> must stay <value>, but this statement sets it to <value>: <what to do>`。`search_path` では `search_path must name no schema before pg_catalog` と示し、文を取り除いて、別のスキーマの型へのキャストにそのスキーマを書くように示す。
- 文の見た目とは違うように PostgreSQL 自身がその文を読むときは、エラーは PostgreSQL がその文をどう扱うかを示す。
  - `timezone_abbreviations` か `lc_monetary` の値で、引用符のない語はパーサが小文字にする。エラーは `to C without quotes, which PostgreSQL folds to c and refuses` と示し、`'C'` のように引用符で囲んで名前を書くように示す。引用符の有無にかかわらず、大文字と小文字の違う名前には `to 'default', which PostgreSQL refuses, as it takes the name as written` と示す。
  - 引用符のない `Default` は、大文字と小文字を問わずキーワード `DEFAULT` である。エラーはそれを `to DEFAULT, which without quotes is the keyword for the value of the session, not the name Default` と示す。そして、`'Default'` を引用符で囲んで書くように示す。
  - NULL を与える `set_config` には `to NULL, which PostgreSQL takes as DEFAULT, the value of the session` と示す。
  - `set_config` の文字列が PostgreSQL の読めるリストでないこともある。エラーはそれを `to 'a,', which is not a list of names that PostgreSQL reads, so PostgreSQL refuses the statement` と示す。そして、スキーマの名前をコンマで区切って書くように示す。

読み込む処理が読み飛ばすもの：

- PostgreSQL に、kortopi の読む値を拒ませるか、それについて警告させることしかできず、値を別の値として読ませることはない設定。`xmloption`・`backslash_quote`・`escape_string_warning` である。`document` のもとでは、PostgreSQL は断片である `xml` の値を拒む。kortopi が読むときの `content` のもとでは、`DOCTYPE` を持つものも含めて文書全体も受け付ける。どちらでも、PostgreSQL は書いたとおりのテキストを入れる。PostgreSQL 15〜18 で、`DOCTYPE`・宣言・`DOCTYPE` の前のコメント・前後の空白を持つ文書についてこれを確かめた。`backslash_quote` を off にすると文字列の中の `\'` が拒まれ、`escape_string_warning` は警告するだけである。こうした文を持つファイルは、`psql` にとっても計画の示すものを意味するか、`psql` で失敗する。
- ほかのすべての設定である。どれもファイルの値の意味を変えないからである。
  - `pg_dump` がダンプの冒頭に書く設定。`statement_timeout`・`lock_timeout`・`idle_in_transaction_session_timeout`・`transaction_timeout` がそうである。`check_function_bodies`・`client_min_messages`・`row_security` も同じである。スキーマも含むダンプでは、さらに `default_tablespace` と `default_table_access_method` を書く。
  - 値の出力のしかたを決める設定。`bytea_output`・`extra_float_digits`・`quote_all_identifiers` である。
  - 関数だけが読む設定。宣言の値はその関数を呼べない。`lc_numeric`・`lc_time`・`default_text_search_config`・`xmlbinary` である。
  - `= NULL` との比較だけを変える `transform_null_equals`。
  - セッションとトランザクションの設定。`session_replication_role`・`SET ROLE`・`SET SESSION AUTHORIZATION`・`SET TRANSACTION` などである。
- `SET CONSTRAINTS` と `SELECT pg_catalog.setval(...)` も、これまでどおり読み飛ばす（ADR-0022）。

エラーのままのもの：

- `RESET` である。ADR-0022 が読み飛ばさないどの文とも同じく、`RESET is not accepted: a SQL declaration holds only INSERT ... VALUES statements` になる。
- 名前が文字列定数でない `set_config` である（ADR-0022）。

ファイルの意味が変わらないのに拒むもの：

- 読み込む処理は文だけで決め、ファイルの値の中は見ない。そうすれば決まりは単純なままであり、kortopi が接続する前にすべてを決められる。そのため、それがなくてもファイルの意味が同じである文を、拒むことがある。
  - 表の設定のうち `search_path` 以外の `TO DEFAULT`・`FROM CURRENT`・NULL を与える `set_config`。セッションの値が kortopi の読むときの値であっても拒む。ADR-0022 も、その5つの設定の `TO DEFAULT` をすでに拒んでいる。
  - `en_US.utf8` のように、`money` を `C` と同じく読むロケールを設定する `lc_monetary`。
  - `pg_temp`・`"$user"`・`public` などのスキーマを `pg_catalog` より前に挙げるパスで、そのパスが見つけうる名前をファイルが持たないもの。スキーマのないキャストも、PostgreSQL が演算子として読む符号も持たないファイルがこれにあたる。
- こうしたファイルは、その文がなくても同じ意味なので、作者は文を取り除く。

この記録は ADR-0022 を詳しくする。ADR-0022 の設定の一覧は5つであり、`search_path` の `SET` は、パスにかかわらず読み飛ばしていた。

### 結果

- 良い点：ファイルの値の意味を変える文を、何も言わずに読み飛ばすことはない。計画はファイルが `psql` にとって意味するものを示すか、接続する前に、ファイル・行・設定・することを示して止まる。
- 良い点：`pg_dump` 15〜18 のダンプの冒頭は、受け付ける値しか設定しない。そのため、ダンプはこれまでどおり読める。
- 良い点：のちの記録が読むために固定する設定も、同じ決まりで一覧に加わる。
- 悪い点：これまで計画の読めたファイルが、失敗するようになることがある。`array_nulls` を off にするもの、ほかの略称の組にするもの、`lc_monetary` をほかのロケールにするもの、`pg_catalog` より前にスキーマを挙げるパスのものがそうである。そうしたファイルの作者は、文を取り除き、設定に頼らない形で値を書く。パスの決まりが影響するのは、パスを設定する手書きのファイルである。古い版の `pg_dump` は `SET search_path = public, pg_catalog;` と書いていたが、そのダンプはスキーマのない `INSERT INTO t` も書く。kortopi はそれをすでに拒んでいたので、最初のエラーが挿入から `SET` に移るだけである。
- 悪い点：値の中を見ないので、上に挙げたとおり、読み込む処理は、ファイルの意味が変わらない文も拒むことがある。
- 悪い点：拡張は、その拡張の型の読み方を変える設定を定義できるが、読み込む処理はそれを読み飛ばす。一覧が扱うのは、PostgreSQL 自身の設定である。

### 確認の方法

- `internal/postgres` の単体テスト。`TestParseInsertsSkipsSettings` は、表のどの設定についても受け付ける書き方、`pg_catalog` より前にスキーマを挙げないパス、読み飛ばす設定を持つ。`TestParseInsertsRejectsSettings` は、ほかのどの値、`TO DEFAULT` と `FROM CURRENT`、`SET LOCAL` と `SET SESSION`、`set_config` についても、エラー全体を確かめる。PostgreSQL が拒むパスの文字列も含む。
- `cmd/kortopi` の `TestRunPlanSettingOfTheValuesInASQLFile` は、issue 55 の2つのファイルで `kortopi plan` を実行し、エラー全体と、計画が接続しないことを確かめる。
- `make check-all` の、PostgreSQL 15〜18 に対する `internal/postgres` の結合テスト。`TestSkippedSettingsKeepTheValues` は、受け付ける文のそれぞれを先頭に置いたファイルを通常のセッションで実行し、計画が読み込むのと同じ値が入ることを示す。パスのスキーマに同じ名前の型があるときも同じである。また、そのスキーマを `pg_catalog` より前に挙げるパスでは、別の値が入ることを示す。このテストが示すのは、読み込む処理の読み飛ばす文を PostgreSQL がどう扱うかである。拒む文は実行しないので、拒むことは確かめない。それは上の単体テストが確かめる。`TestDumpRoundTrip` は、各版の `pg_dump` の出力を読む。

## 選択肢の長所と短所

### 値の意味を変えるどの設定の `SET` も、kortopi が読むときの値にするのでなければ拒む

- 良い点：ADR-0022 の決まりであり、kortopi が接続する前に、読み込む処理が確かめる。
- 良い点：検査を通ったファイルは、`psql` にとっても計画の示すものを意味する。
- 悪い点：そうした設定を設定するファイルは、書き直しが要る。

### そうした `SET` に従う。そのあとの値を、それが与える設定で読む

- 良い点：`array_nulls` を off にするファイルも、書き直さずに `psql` と同じに読める。
- 悪い点：`SET LOCAL` と、`true` を付けた `set_config` を `psql` がどう扱うかは、ファイルをトランザクションブロックの中で実行するかどうかで変わり、それはファイルからは分からない。
- 悪い点：kortopi は、各文の行を、その前の文が与える設定で読み込み、比べるたびに自分の設定を固定し直さなければならない。いまは、読み込む処理が kortopi の接続する前にすべてを決めている。
- 悪い点：`search_path` には従えない。ロールのスキーマのどのオブジェクトも計画を変えられないように、計画は名前を `pg_catalog` だけで読むからである（ADR-0023、ADR-0037）。

### そうした `SET` を警告付きで読み飛ばす

- 良い点：これまで計画が読めたファイルは、どれも失敗しない。
- 悪い点：計画はなお、ファイルの意味とは別の値を示し、適用はそれを書く。ログの1行では、それを防げない。

### ADR-0022 の5つの設定のままにする

- 良い点：何も変わらない。
- 悪い点：`array_nulls`・`timezone_abbreviations`・`lc_monetary`・`search_path` の `SET` によって、計画は、ファイルの意味とは別の値を何も言わずに示す（issue 55）。

## 補足

- `SET LOCAL`・`SET SESSION`・`SET SCHEMA`・`SET XML OPTION` については [SET](https://www.postgresql.org/docs/current/sql-set.html)、および [`set_config`](https://www.postgresql.org/docs/current/functions-admin.html#FUNCTIONS-ADMIN-SET)
- パスのスキーマより先に探す `pg_catalog` については [スキーマの検索パス](https://www.postgresql.org/docs/current/ddl-schemas.html#DDL-SCHEMAS-PATH)
- [`array_nulls`](https://www.postgresql.org/docs/current/runtime-config-compatible.html#GUC-ARRAY-NULLS)・[`timezone_abbreviations`](https://www.postgresql.org/docs/current/runtime-config-client.html#GUC-TIMEZONE-ABBREVIATIONS)・[`lc_monetary`](https://www.postgresql.org/docs/current/runtime-config-client.html#GUC-LC-MONETARY)・[`xmloption`](https://www.postgresql.org/docs/current/runtime-config-client.html#GUC-XMLOPTION)
- 利用者向けの説明：[docs/reference/declaration.ja.md](../reference/declaration.ja.md#kortopi-が読み飛ばすもの)

<!-- i18n-source: ADR-0058-refuse-a-set-of-a-sql-declaration-that-changes-what-its-values-mean.md sha256:8cbdcf67f06bba2cb1983428dfff25ea6d8c85b04ab4f83a501ef6da8730da17 -->
