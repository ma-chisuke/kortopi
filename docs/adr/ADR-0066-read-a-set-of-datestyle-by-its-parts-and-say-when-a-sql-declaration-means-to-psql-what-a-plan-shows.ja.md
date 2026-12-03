---
status: accepted
date: 2026-12-04
---

# ADR-0066: DateStyle の SET を出力形式と日付の順序で読み、SQL の宣言が psql にとって計画の示すものを意味するときを述べる

## 背景と課題

ADR-0058 は、ADR-0022 と同じく、SQL の宣言の `DateStyle` の `SET` を「`ISO` だけか、`ISO` と `MDY`（順番と大文字・小文字は問わない）」を設定するときに受け付ける。ほかの値はすべて拒む。
ADR-0058 は、この決まりの理由として「検査を通ったファイルは、`psql` にとっても計画の示すものを意味する」を挙げる。

`DateStyle` は2つの部分を持ち、PostgreSQL はそれらを別々に設定するか、一緒に設定する。出力形式（`ISO`・`SQL`・`Postgres`・`German`）と日付の順序（`MDY`・`DMY`・`YMD`）であり、日付の順序は、`01/02/2026` のような日付をどう読むかを決める。
`SET DateStyle = 'ISO'` は出力形式だけを設定し、日付の順序をセッションのままにする。
そのため、読み込む処理は、日付の順序をセッションに任せる文を受け付け、kortopi が読むときの日付の順序を設定する `SET DateStyle = 'MDY'` を拒んでいた。

日付 `'01/02/2026'` を書くファイルを kortopi で計画し、`DateStyle` が `ISO, DMY` のセッションの `psql` で実行すると、PostgreSQL 15〜18 で次のようになる。`ISO, DMY` は、日を先に書く国のデータベースやロールが設定しうる値である。

| ファイル | kortopi | `psql` が保存する値 |
|---|---|---|
| `SET DateStyle = 'ISO'` | 受け付け、`2026-01-02` を計画する | `2026-02-01` |
| `SET` なし | 受け付け、`2026-01-02` を計画する | `2026-02-01` |
| `SET DateStyle = 'MDY'` | 拒む | `2026-01-02` |

問題は文だけではない。
`SET` のないファイルは、`01/02/2026` の意味を、ファイルを実行するセッションに任せる。`psql` がセッションの `TimeZone` で読む、オフセットのない `timestamptz` も、ほかの設定が意味を変える各値も同じである。
kortopi は、自分が固定する設定でファイルを読み、計画と適用のどちらでも同じように読む（ADR-0023、ADR-0037）。そのため、kortopi を通して計画と違うものが書かれることはない。
しかし、ADR-0058 の文は成り立つことより強く、リファレンスは、`psql` が同じファイルを別のように読みうることを述べていない。

読み込む処理は `DateStyle` の `SET` をどう読むのか。SQL の宣言は `psql` にとって何を意味するのか。

## 判断の基準

- 宣言は、kortopi にとって1つの意味を持ち、それはどの計画とどの適用についても同じである（ADR-0022）。
- これまで計画の読めたファイルは、どれも失敗しない。
- 読み込む処理の受け付ける文は、ファイルを kortopi の読み方と違うように読ませるものを何も設定しない。拒む文には、PostgreSQL がその文を読むとおりに、理由を示すエラーを出す。
- 読み込む処理は、kortopi が接続する前に文について決める（ADR-0058）。
- 記録とリファレンスは、テストが示す以上のことを述べない。

## 検討した選択肢

- `DateStyle` の `SET` を出力形式と日付の順序で読み、宣言が `psql` にとって計画の示すものを意味するときを述べる
- 意味がセッションの設定で決まる値をすべて拒む
- ADR-0058 の決まりのままにし、宣言が `psql` にとって計画の示すものを意味するときを述べる

## 決定

採用：「`DateStyle` の `SET` を出力形式と日付の順序で読み、宣言が `psql` にとって計画の示すものを意味するときを述べる」。そうすれば、読み込む処理は値の意味を変える部分を理由に文を拒み、kortopi が読むときの値を設定する文を受け付ける。これまで計画の読めたファイルはどれも止めず、記録とリファレンスは成り立つことを述べる。

決まりは次のとおりである。

読み込む処理は、`DateStyle` の値を次のように読む。PostgreSQL 15〜18 の読み方（`check_datestyle`）と同じである。

- `SET` は値をコンマと空白でつなぎ、`set_config` は1つの文字列を与える。
  値はコンマで区切った部分のリストであり、PostgreSQL はそれを名前のリストとして分ける。部分の前後の空白は無視し、二重引用符で囲んだ部分はそのままであり、その中の `""` は二重引用符である。空の値は何も設定しない。
- 部分は、ASCII の大文字と小文字を問わずに比べ、次のどれかである。
  - 出力形式：`ISO`・`SQL`・`postgres_verbose` のような `POSTGRES` で始まる語・`GERMAN`。`GERMAN` は、どの部分も日付の順序を設定しないときは、日付の順序 `DMY` も設定する。
  - 日付の順序：`YMD`。`DMY` か、`European` のような `EURO` で始まる語。`MDY`・`US`・`NonEuropean` のような `NONEURO` で始まる語。
  - `DEFAULT`。2つのうちほかの部分が設定しないものを、セッションが始まったときの値からとる。
- PostgreSQL は、`'ISO,'` や `'ISO MDY'` のようにそうしたリストでない値と、`'ISO, MYD'` のように知らない部分を持つ値を拒む。`'ISO, SQL'` のように出力形式を2つ持つ値と、`'DMY, MDY'` のように日付の順序を2つ持つ値も拒む。同じ部分が2回あっても矛盾ではない。
- PostgreSQL 17 と 18 は、部分のあいだの垂直タブを空白として読む。PostgreSQL 15 と 16 は、二重引用符の外に垂直タブを持つ値を拒む。読み込む処理は、17 と 18 のように読む。そのため、どの版も、そうした値を読み込む処理と同じに読むか、拒む。

読み込む処理が受け付けるもの：

- `ISO` 以外の出力形式も `MDY` 以外の日付の順序も設定しない文。`'ISO'`・`'MDY'`・`'US'`・`'ISO, MDY'`・`'MDY, ISO'` などであり、大文字と小文字は問わない。
  文が設定しない部分は、文がないときと同じく、セッションのままである。どちらの場合も、`psql` はファイルをセッションの設定で読み、kortopi は自分の設定で読む（後述）。
- 日付の順序と同じく、出力形式も意味を変える。`'2026-01-02'::date::text` のようにファイルがテキストにキャストする日付は、`SQL, MDY` のもとではテキスト `01/02/2026` であり、`German, MDY` のもとでは `02.01.2026` である。kortopi はそれを `2026-01-02` と読む。そのため、ほかの出力形式を設定する文は、これまでどおり拒む。
- これまで計画の読めたファイルがどれも失敗しないように、ADR-0058 の決まりが受け付けた値は、すべて受け付けたままにする。そのうちいくつかを PostgreSQL は拒む。ADR-0058 の決まりは空白と大文字・小文字を Unicode のとおりに扱ったので、ノーブレークスペースのような ASCII の外の空白で囲んだ部分と、`'İSO'` を受け付けた。`psql` はそうした文で止まるか、`ON_ERROR_STOP` がなければ、文がないときと同じく、セッションの `DateStyle` のまま続ける。

読み込む処理は、次のものを ADR-0058 のエラーで拒む。`DateStyle` についてのエラーの決まりは、今後は「must set no other output format than ISO and no other date order than MDY」である。

- `'ISO, DMY'`・`'SQL'`・`'German'` のように、ほかの日付の順序かほかの出力形式を設定するもの。

  ```text
  kortopi: data/hr/holidays.sql:1: DateStyle must set no other output format than ISO and no other date order than MDY, but this statement sets it to 'ISO, DMY', which sets the date order DMY: write dates as YYYY-MM-DD and remove the statement
  ```

  エラーは、値の設定する部分を示す。たとえば「which sets the output format SQL」であり、`'German'` では「which sets the output format German and the date order DMY」である。
- 部分としての `DEFAULT` と、文字列の値全体としての `DEFAULT`。エラーは「where DEFAULT stands for the value of the session, which the file does not show」と示す。ADR-0058 が `TO DEFAULT`・`FROM CURRENT`・NULL を与える `set_config` を拒むのと同じである。PostgreSQL が `ISO, MDY` と読む `'ISO, MDY, DEFAULT'` のように、ほかの部分が両方を設定するときも拒む。
- PostgreSQL が拒む値。エラーは、そのことを「which is not a list that PostgreSQL reads」か「which holds a part that PostgreSQL does not know」で示す。または「which sets two output formats」か「which sets two date orders」で示す。どれにも「so PostgreSQL refuses the statement」を続ける。することは「write the value as 'ISO, MDY', or remove the statement」である。
- ADR-0058 の決まりと同じく、これらの決まりは `SET`・`SET LOCAL`・`SET SESSION`・`SELECT pg_catalog.set_config(...)` で同じである。

SQL の宣言が `psql` にとって意味するもの：

- kortopi は、ファイルのどの値も計画が固定する設定で読む。計画と適用のどちらでも、セッション・ロール・データベースが何を設定していても同じである（ADR-0023、ADR-0037）。kortopi にとって、ファイルの意味は1つである。
- `psql` はファイルを自分のセッションの設定で読み、ファイルの `SET` は、それより後の文に対してその設定を変える。SQL の宣言が `psql` にとって計画の示すものを意味するのは、`psql` のセッションが計画の読むときの設定を持つときか、ファイル自身がそれらを設定するときであり、それ以外のときではない。`SET` のないファイルは、`01/02/2026` のような日付、オフセットのない `timestamptz`、そのほか設定が意味を変える値の意味を、ファイルを実行するセッションに任せる。読み込む処理は、そうした値を拒まない。
- `psql` でも実行するファイルには2つの方法があり、リファレンスがそれを示す。
  - 設定に頼らない値を書く。日付は `YYYY-MM-DD` で書き、各タイムスタンプにはオフセットを書き、期間は `postgres` の形で書く。テキスト NULL である配列の要素は二重引用符で囲み、`money` は C ロケールの形で書く。`pg_catalog` の外の型へのキャストにはスキーマを書き、日付・時刻・数・バイト列をテキストにキャストしない。
  - kortopi が読むときの値を設定する文を、ファイルの先頭に置く。読み込む処理はそのどれも受け付ける。それらがあれば、そのすべてについて別の値を持つセッションでも、`psql` は計画が読む値を保存する。

    ```sql
    SET client_encoding = 'UTF8';
    SET standard_conforming_strings = on;
    SET search_path = pg_catalog;
    SET TimeZone = 'UTC';
    SET DateStyle = 'ISO, MDY';
    SET IntervalStyle = 'postgres';
    SET array_nulls = on;
    SET timezone_abbreviations = 'Default';
    SET lc_monetary = 'C';
    SET xmloption = content;
    SET extra_float_digits = 1;
    SET bytea_output = 'hex';
    ```

    `extra_float_digits` と `bytea_output` は値の出力のしかたを変え、そのため、`'0.30000000000000004'::float8::text` のようにファイルがテキストにキャストする値のテキストを変える。これらはただの `SET` 文である。`SET LOCAL` はトランザクションブロックの中でしか効かない。

この記録が詳しくするもの：

- ADR-0058：
  - `DateStyle` の行「`ISO` だけか、`ISO` と `MDY`（順番と大文字・小文字は問わない。ADR-0022）」は、上の決まりに代わる。
  - 次の3つが成り立つのは、計画の読むときの設定を持つ `psql` のセッションか、それらを自分で設定するファイルについてである。その理由「検査を通ったファイルは、`psql` にとっても計画の示すものを意味する」と、選択肢の長所と短所にある同じ言葉と、結果「計画はファイルが `psql` にとって意味するものを示す」である。読み飛ばす設定についての「こうした文を持つファイルは、`psql` にとっても計画の示すものを意味するか、`psql` で失敗する」も同じである。
  - そのエラーは「`<setting> must stay <value>`」である。`DateStyle` では、エラーの決まりは「must set no other output format than ISO and no other date order than MDY」である。`search_path` が自分の決まりを持つのと同じである。
  - ADR-0058 は「値の出力のしかたを決める設定」（`bytea_output`・`extra_float_digits`・`quote_all_identifiers`）を、「どれもファイルの値の意味を変えない」として読み飛ばす。読み込む処理はいまもそれらを読み飛ばす。しかし、下の確認の方法が示すとおり、`bytea_output` と `extra_float_digits` は、ファイルがテキストにキャストする値のテキストを変える。リファレンスは、今後はそのことを述べる。
- ADR-0022：`DateStyle` を「ISO だけか、ISO と MDY」以外にする読み飛ばす文はエラーである、という決まりは、上の決まりに代わる。その理由「そのすべてで同じ意味になるのは、セッションに何も委ねないファイルだけ」は、どのファイルも自分の設定で読む kortopi については成り立つ。`psql` にとっては、`SET` のないファイルは、日付と時刻をセッションに委ねる。

### 結果

- 良い点：読み込む処理は、`DateStyle` の `SET` を、値の意味を変える部分を理由に拒む。そして、`SET DateStyle = 'MDY'` と `'ISO, MDY'` を受け付ける。それらがあれば、`psql` はファイルの日付を kortopi と同じに読む。
- 良い点：これまで計画の読めたファイルは、どれも失敗しない。ADR-0058 の決まりが受け付けた値は、すべていまも受け付ける。
- 良い点：記録とリファレンスは、宣言が `psql` にとって何を意味するかと、`psql` でも実行するファイルを両方にとって同じ意味にする方法を述べる。
- 悪い点：`SET` のないファイルや `SET DateStyle = 'ISO'` を持つファイルは、ほかの日付の順序を持つ `psql` のセッションに、計画の示すものと違う日付をなお与える。kortopi はそれを止めず、リファレンスがそう述べるだけである。
- 悪い点：読み込む処理は、`'İSO'` のように、ADR-0058 の決まりの値のうち PostgreSQL が拒むものを受け付け続ける。また、PostgreSQL が `ISO, MDY` と読む `'ISO, MDY, DEFAULT'` を拒む。
- 悪い点：`E'\vDMY'` のように垂直タブを持ち、読み込む処理がその設定する部分を理由に拒む値を、PostgreSQL 15 と 16 は、その部分を読まずに拒む。エラーが挙げるのは、PostgreSQL 17 と 18 が読む部分である。

### 確認の方法

- `internal/postgres` の単体テスト。`TestParseInsertsDateStyle` は、部分の書き方、`DEFAULT` の書き方、PostgreSQL が拒むリスト、ADR-0058 の決まりの値を持つ。それぞれを `SET`・`SET LOCAL`・`SET SESSION` で、値が1つの文字列なら `set_config` でも確かめ、拒むものはエラー全体を確かめる。`TestParseInsertsRejectsSettings` は、`TO DEFAULT`・`FROM CURRENT`・NULL を与える `set_config`・定数でない値を持つ。
- `cmd/kortopi` の `TestRunPlanSettingOfTheValuesInASQLFile` は、`'ISO, DMY'` を設定するファイルで `kortopi plan` を実行し、エラー全体と、計画が接続しないことを確かめる。
- `make check-all` の、PostgreSQL 15〜18 に対する結合テスト。
  - `internal/postgres` の `TestDateStyleAsTheServerReadsIt` は、`TestParseInsertsDateStyle` の各値を2つのセッションで実行する。`SET` で実行し、値が1つの文字列なら `set_config` でも実行する。どちらのセッションも、持っている値とは別の `DateStyle` の値で始まる。そのため、文が残す部分、設定する部分、`DEFAULT` がとる部分を見分けられる。このテストは、次のことを確かめる。読み込む処理の読み方がサーバーの示すものと同じであること（PostgreSQL 15 と 16 が垂直タブを拒むところを除く）。読み込む処理が文を受け付けるのは、サーバーがその文を拒むときか、`ISO` 以外の出力形式も `MDY` 以外の日付の順序も設定しないときだけであること。サーバーがそれらだけを設定する文のうち、読み込む処理が拒むのは `DEFAULT` を持つ値だけであること。エラーがそう示す各文をサーバーが拒み、エラーの挙げる部分をサーバーが設定すること。PostgreSQL 15 と 16 が表の垂直タブを持つ各値を拒み、17 と 18 が受け付けることも確かめる。また、日付の順序が `MDY` のセッションで、各出力形式のもとで `'2026-01-02'::date::text` を読む。`ISO` では `2026-01-02`、`SQL` では `01/02/2026`、`Postgres` では `01-02-2026`、`German` では `02.01.2026` である。
  - `internal/postgres` の `TestSettingsAtTheTopMakePsqlReadAsAPlan` は、各イメージの `psql` でファイルを実行する。そのセッションの設定は、`xmloption` を除く上のすべてについて計画の設定と違う。ファイルは次の値を持つ。`01/02/2026` の形の日付・テキストにキャストした日付・オフセットのない `timestamptz`・略称を持つ `timestamptz`・符号を持つ期間・`NULL` を持つ配列である。パスのスキーマのドメインが隠す `float8` へのキャスト・バックスラッシュと ASCII の外の文字を持つ文字列・`xml` の断片・`money`・テキストにキャストした数とバイト列もある。上の文がなければ、そのあとの計画は、`xml` と `money` 以外のどの列にも別の値を見つける。`money` は、そのセッションのロケール `en_US.utf8` が C と同じに読む。上の文を先頭に置けば、`xmloption` も `document` にしたそのセッションで、そのあとの計画は変えるものを見つけない。
  - `cmd/kortopi` の `TestDateOfASQLFileInASessionOfPsql` は、`01/02/2026` のファイルの4つの版で `kortopi plan` と `psql` を実行する。セッションの `DateStyle` は `ISO, DMY` である。4つの版の先頭は、`SET DateStyle = 'ISO'`・`SET` なし・`SET DateStyle = 'MDY'`・`SET DateStyle = 'ISO, MDY'` である。どの計画も `2026-01-02` を示す。`psql` は、初めの2つからは `2026-02-01` を、ほかからは `2026-01-02` を保存する。

## 選択肢の長所と短所

### `DateStyle` の `SET` を出力形式と日付の順序で読み、宣言が `psql` にとって計画の示すものを意味するときを述べる

- 良い点：ほかの設定と同じく、読み込む処理は、kortopi が接続する前に文だけで決める（ADR-0058）。
- 良い点：これまで計画が受け付けたものは、どれも拒まれない。
- 悪い点：`SET` のないファイルは、なお日付と時刻を `psql` のセッションに任せ、リファレンスがそう述べるだけである。

### 意味がセッションの設定で決まる値をすべて拒む

- 良い点：計画が受け付けるファイルは、日付と時刻に関する限り、どのセッションの `psql` にとっても同じ意味になる。
- 悪い点：いま受け付けるファイルを止める。オフセットのない `timestamptz` と、`YYYY-MM-DD` 以外の形の日付すべてである。
- 悪い点：読み込む処理は、そうした値をファイルのテキストから見分けられない。`'01/02/2026'` が日付かどうかは列の型で決まり、kortopi が接続する前には、読み込む処理はその型を知らない。各ファイルを、計画の設定とほかの設定とで2回読み、値を比べなければならない。
- 悪い点：それでも、`standard_conforming_strings`・`array_nulls`・`search_path` のような、日付と時刻に関わらない設定が残る。`psql` のセッションは、それらの値も設定できる。

### ADR-0058 の決まりのままにし、宣言が `psql` にとって計画の示すものを意味するときを述べる

- 良い点：読み込む処理は変わらない。
- 悪い点：読み込む処理は、日付の順序をセッションに任せる `'ISO'` を受け付け、kortopi が読むときの日付の順序を設定する `'MDY'` を拒み続ける。そのため、ファイルは、kortopi が読むときの日付の順序を `psql` のために設定できない。

## 補足

- 日付の順序と出力形式については [`DateStyle`](https://www.postgresql.org/docs/current/runtime-config-client.html#GUC-DATESTYLE) と [日付と時刻の入力](https://www.postgresql.org/docs/current/datatype-datetime.html#DATATYPE-DATETIME-INPUT)
- 利用者向けの説明：[docs/reference/declaration.ja.md](../reference/declaration.ja.md#psql-でも実行するファイル)、[docs/reference/comparison.ja.md](../reference/comparison.ja.md#セッションの設定)

<!-- i18n-source: ADR-0066-read-a-set-of-datestyle-by-its-parts-and-say-when-a-sql-declaration-means-to-psql-what-a-plan-shows.md sha256:d15375f54f948bf082f081b6363d6d3545fc68452801955f0e72664dfbf93c4d -->
