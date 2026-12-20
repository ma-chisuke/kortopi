# 宣言のファイル

宣言とは、マスタテーブルが持つべき行を書いたファイルの集まりである。
kortopi は宣言をデータのディレクトリから読む。`kortopi plan --dir data` のように指定し、`--dir` を省けばカレントディレクトリから読む。

このページは、kortopi がそのファイルで何を受け付けるかと、よくある誤りのそれぞれにどのエラーを出すかを説明する。
宣言した値をデータベースとどう比べるかは[値の比べ方](comparison.ja.md)に、コマンドは [kortopi plan](plan.ja.md) にある。
データベースがすでに持つ行から始めるときは、[kortopi export](export.ja.md) にこれらのファイルを書かせる。
例は `kortopi plan --dir data` で実行しているので、メッセージのパスは `data/` で始まる。

## データのディレクトリ

```text
data/
├── kortopi.toml              # 一部のテーブルの設定（なくてもよい）
├── facility/
│   ├── room_types.csv        # facility.room_types の行
│   └── rooms.csv             # facility.rooms の行
└── dumps/
    └── billing.sql           # 1つ以上のテーブルへの INSERT 文
```

- CSV ファイルは、パスが示すテーブルを宣言する。置き場所はちょうど `<schema>/<table>.csv` であり、`facility/room_types.csv` は `facility.room_types` を宣言する。
- SQL ファイルは `.sql` で終わり、データのディレクトリの下のどこに、どの深さに置いてもよい。名前に意味はない。各 `INSERT` が自分のテーブルを示し、1つのファイルで複数のテーブルを宣言してよい。
- 最上位の `kortopi.toml` には、テーブルの設定を書く。このファイルはなくてもよい。
- 各テーブルは、1つのファイルで宣言する。CSV ファイルと SQL ファイルの両方や、2つの SQL ファイルで宣言したテーブルはエラーである。1つの SQL ファイルが、同じテーブルへの `INSERT` 文をいくつ持ってもよい。
- 拡張子は小文字で書く。`rooms.CSV` や `dump.Sql` はエラーである。
- `README.md` など、ほかのファイルは無視する。名前がドットで始まるファイルとディレクトリは読み飛ばす。
- ディレクトリへのシンボリックリンクはエラーである。kortopi はそれをたどらないからである。
- 名前がドットを含むスキーマやテーブルは、この版では宣言できない。

CSV のパスの名前は、大文字と小文字も含めてそのまま使う。
PostgreSQL は引用符のない名前を小文字にするので、`CREATE TABLE Facility.Rooms` で作ったテーブルは `facility.rooms` であり、そのファイルは `facility/rooms.csv` である。
テーブル・スキーマ・列の名前が、データベースの名前と空白か大小だけで違っていれば、エラーである（[大小の違う名前](#大小の違う名前)）。Unicode の正規化形式だけで違っていても、エラーである（[Unicode の形の違う名前](#unicode-の形の違う名前)）。
データベースにないそのほかの名前は、計画を `--no-pending` 付きで実行しない限り、スキーマの変更を待つ（[綴りを誤った名前](#綴りを誤った名前)）。

パーティションと、その上にあるパーティションテーブルは、同じ行を持つ。計画は、パーティションテーブルをそのパーティションの行とともに読むからである。
宣言するのはどちらか一方であり、両方ではない（[パーティションとそのパーティションテーブル](#パーティションとそのパーティションテーブル)）。
別のテーブルを継承するテーブルは、パーティションではない。kortopi はそれぞれを `ONLY` で読み書きするので、両方を、それぞれの行で宣言できる。

kortopi の管理する列は、ファイルが挙げる列である。kortopi はその列を比べて更新し、テーブルのほかの列には手を出さない。
新しい行では、ファイルが挙げない列のそれぞれに既定値が入る。ただし `kortopi.toml` が `on_insert` で値を与える列には、その値が入る（[kortopi.toml](#kortopitoml)）。

kortopi はファイルをパスの順に読み、最初の誤りで止まる。
誤りを直して、もう一度計画を立てればよい。

### 行の終わりと Git

CSV の引用符で囲んだ値の中の改行と、SQL の文字列定数の中の改行は、値の一部である。そのバイトは、ファイルがそこに持つとおりの LF か CRLF である。
Git は、ファイルをチェックアウトするときに行の終わりを変換できる。`core.autocrlf=true` のときがそうであり、Git はこうした改行も変換する。
LF でコミットしたファイルをそうしてチェックアウトすると、そうした値は CRLF で宣言され、その計画は値の変更を示す。

```text
catalog.notices (upsert, key: code)
  ~ code=shipping  body: "Orders ship within 2 days.\nHolidays excluded." -> "Orders ship within 2 days.\r\nHolidays excluded."
  0 to insert, 1 to update
```

長い値の中の `\r` は見落としやすい。そのチェックアウトから apply すれば、それがデータベースに書かれる。
データのディレクトリのファイルは、リポジトリの最上位の `.gitattributes` に次の行を書いて、変換から外す。

```text
*.csv -text
*.sql -text
```

すると Git は、チェックアウトの設定にかかわらず、そうしたファイルをコミットしたときのバイトのままチェックアウトし、ファイルが持つバイトのままコミットする。そのため、値は、そのファイルをコミットしたときの改行を持つ。

`* text=auto` のような変換のもとでそれより前にコミットしたファイルを、これらの行は変えない。そのコミットは、ファイルが CRLF を持っていたところに、値の中も含めて LF を持つ。
これらの行のあとで `git add --renormalize .` とコミットをすれば、Git はそうしたファイルを作業ツリーのバイトで保存し直す。そのため、このコマンドとコミットは、宣言するバイトをファイルが持つところで実行する。ファイルを書いた作業ツリーがその例である。古いコミットのチェックアウトは変換されたバイトを持つので、そこで `--renormalize` は変えるものを見つけない。

## CSV ファイル

```csv
code,name,capacity
single,Single,1
twin,Twin,2
suite,"Suite, with a view",4
```

### 見出しの行

- 1行目は見出しの行である。宣言する列をコンマで区切って挙げる。
- 名前は、大文字と小文字も含めて列の名前そのものである。列の順番は自由である。
- kortopi に管理させる列だけを挙げる。

### 行

続く各行が1つの行であり、PostgreSQL の COPY の CSV 形式に従う。

- 値はコンマで区切る。
- 二重引用符で囲んだ値は、コンマと改行を含んでよい。その中の二重引用符は、2つ重ねて書く（`"say ""hi"""`）。
- 空白も値の一部である。`1, one` の2つ目の値は空白で始まり、`1,one` の値とは違う。
- 行の終わりは LF でも CRLF でもよく、最後の行には改行がなくてもよい。
- 引用符で囲んだ値の中の改行は、ファイルがそこに持つバイトのまま値の一部になる。そのため、行の終わりを変換すると、値が変わる（[行の終わりと Git](#行の終わりと-git)）。
- PostgreSQL 18 より前では、`\.` だけからなる行はエラーである。これらのバージョンの COPY は、その行をデータの終わりとみなし、ファイルの残りをエラーなしに捨てるからである。値を `"\."` のように引用符で囲めば、どのバージョンでもデータになる。PostgreSQL 18 ではその行がデータになるので、18 に対するチェックは、18 より前のサーバーが拒むファイルを通してしまう。18 より前のサーバーがファイルを読みうるなら、値を引用符で囲む。

### NULL と空文字列

| ファイルの書き方 | 値 |
|---|---|
| `1,,x`（2つのコンマの間に何もない） | NULL |
| `1,"",x` | 空文字列 |
| `1,NULL,x` | 文字列の `NULL` |
| `1,\N,x` | 文字列の `\N` |

スプレッドシートを CSV として保存すると、空のセルは何もない欄になる。そのため、空のセルは NULL になる。
空文字列が要る列には `""` と書く。

すべての欄を引用符で囲むスプレッドシートは、空のセルを空文字列の `""` として書く。
テキストの列はそれを受け付け、計画はそこに保存された NULL を変更 `NULL -> ""` として示す。ほかの型の列はそれを拒み、エラーは NULL の書き方を伝える。

```text
kortopi: data/facility/room_types.csv:2: column "capacity": invalid input syntax for type integer: "" (hint: "" in a CSV file is the empty string, which the type does not take, and a field with nothing in it is NULL: leave the field empty for NULL, or write a value)
```

### 値と文字コード

値は、列の型として PostgreSQL が読める形に書く。日付なら `2026-11-19`、真偽値なら `true` か `t`、配列なら `"{1,2,3}"`、JSON の文書なら `"{""a"": 1}"` である。
型ごとに何が等しいかは、[値の比べ方](comparison.ja.md)にある。

CSV ファイルの文字コードは UTF-8 である。
先頭のバイトオーダーマークは受け付ける。
ほかの文字コードのファイルは、PostgreSQL が読むときに `invalid byte sequence for encoding "UTF8"` のエラーで失敗する。

kortopi 自身が読むのは、見出しの行だけである。
行は、計画が読み込むときに PostgreSQL が読む。列の受け付けない値があれば、計画はファイル・行・列を示して止まる。

```text
kortopi: data/facility/room_types.csv:3: column "capacity": invalid input syntax for type integer: "many"
```

行の番号は、その行が終わるファイルの行であり、改行を含む引用符付きの値のあとでもずれない。
CRLF のファイルで引用符付きの値が LF だけを含むと、COPY は行を違うように数える。そこで kortopi は、ファイルの行を挙げるためにファイルを読み直す。そこでは LF・CRLF・CR だけのそれぞれが行を終える。PostgreSQL 18 より前の行 `\.` でも同じである。
ファイルが閉じない引用符付きの値は、ファイルの最後の行で終わる。
ファイルの行が分からないときは、COPY が数えた行を挙げ、そう伝える。読み込みのあとでファイルの大きさか更新時刻が変わったときなどである。`data/facility/room_types.csv:3: (the line as COPY counts the lines) column "capacity": ...` となる。
列挙型にない値にはヒントが付く。プルリクエストのスキーマの変更が、その値を足すかもしれないからである。

```text
kortopi: data/facility/rooms.csv:2: column "mood": invalid input value for enum facility.mood: "happy" (hint: if the schema change adds the value to the enum, apply the schema first, or correct the value)
```

行のどの値も原因でないエラーは、それが来たときに読み込みが着いていた行ではなく、テーブルを挙げる。`statement_timeout` や `transaction_timeout` による読み込みの終わり、サーバーのディスクがいっぱいになったとき、切れた接続などである。

```text
kortopi: data/m/item.csv: load the rows of table m.item: canceling statement due to statement timeout: the statement was cancelled, by statement_timeout or by another session, often while it waited for a lock that another session holds: nothing was changed: run the plan again once that session has released the lock, or allow the statement more time
```

値が原因になりうるエラーは、行と列を挙げる。内部エラーもそうであり、拡張の型の入力関数は、拒む値にそれを出す。

## SQL ファイル

```sql
INSERT INTO billing.plans (code, name, price) VALUES
  ('basic', 'Basic', 10.00),
  ('pro', 'Pro', 25.00);

INSERT INTO billing.discounts (code, percent) VALUES ('spring', 10);
```

### pg_dump から始める

`--data-only` と `--column-inserts` を付けた `pg_dump` の出力は、そのまま宣言になる。

```sh
pg_dump --data-only --column-inserts --schema billing app > data/dumps/billing.sql
```

ファイルの中のどの `INSERT` も、そのテーブルを宣言する。そのため、ダンプするのは kortopi に管理させるマスタテーブルだけにする。
`--column-inserts` がないと、`pg_dump` は `COPY ... FROM stdin` を書く。kortopi はこれを受け付けない。

[kortopi export](export.ja.md) も、データベースから宣言を書く。CSV か、`--format sql` ならこうした文で書く。1つのファイルに1つのテーブルを書き、行は照合キーで並べる。そのため、同じ行をもう一度書き出せば、同じファイルになる。

### 文に書けるもの

kortopi が受け付けるのは `INSERT INTO <schema>.<table> (<columns>) VALUES (...), (...)` だけである。

- テーブル名にはスキーマを付ける。`plans` ではなく `billing.plans` と書く。
- 列の一覧は必須である。列の一覧は列の全体を1回ずつ挙げ、各行はそれぞれの列に1つずつ値を持つ。
- 1つのテーブルのすべての `INSERT` は、同じ列を挙げる。順番は問わない。
- `OVERRIDING SYSTEM VALUE` は受け付ける。`GENERATED ALWAYS` の識別列に対して、`pg_dump` がこれを書くからである。
- 次のものはエラーである。`WITH`・テーブルの別名・`DEFAULT VALUES`・`INSERT ... SELECT`・`UNION`・`INTERSECT`・`EXCEPT`・`ORDER BY`・`LIMIT` である。`OFFSET`・`FOR UPDATE`・`ON CONFLICT`・`RETURNING`・`OVERRIDING USER VALUE` もエラーである。

PostgreSQL と同じく、引用符のない名前は小文字になり、引用符で囲んだ名前はそのまま使う。

### 値

値は、次のどれかである。

- 定数か `NULL`：`'twin'`・`4`・`-1.5`・`TRUE`・`E'line\nbreak'`・`$$it's$$`
- 1回以上キャストした定数：`'2026-11-19'::date`・`CAST('ok' AS facility.mood)`・`date '2026-11-19'`
- 符号の付いた数：`-1`・`+2`
- それらを並べた `ARRAY[...]` か `ROW(...)`：`ARRAY[1, 2, 3]`・`ROW(1, 'a')`

複数の行にまたがる文字列定数は、ファイルの改行を、ファイルが持つとおりの LF か CRLF で持つ（[行の終わりと Git](#行の終わりと-git)）。

キャストがなければ、PostgreSQL は定数を列の型で読む。そのため、キャストが要ることはめったにない。
`pg_catalog` の外の型へキャストするときは、`pg_dump` と同じように型のスキーマを書く。`'ok'::facility.mood` は通るが、`'ok'::mood` は通らない。
`text`・`integer`・`date`・`numeric(10,2)` のような組み込みの型には、スキーマは要らない。
kortopi は、検索パスを `pg_catalog` にしてファイルを読むからである（[値の比べ方](comparison.ja.md#セッションの設定)を参照）。
別のスキーマにある型へスキーマなしでキャストすると、そのスキーマを挙げるヒントが付く。列の型がその名前の型なら、ヒントはその型を挙げる。いくつものスキーマにその名前の型があり、どの列の型でもないときは、スキーマを挙げ、どれも選ばない。

```text
kortopi: data/seed.sql:1: type "mood" does not exist (hint: kortopi reads a SQL file with the search path set to pg_catalog, so a cast to a type of another schema names its schema, and schema "facility" has a type of that name, the type of column "mood": write the cast as ::facility.mood, or remove the cast)
```

それ以外はすべてエラーである。計画はデータベースを変えてはならず、毎回同じ結果を返さなければならないからである。

- `now()`・`gen_random_uuid()`・`nextval('...')` などの関数の呼び出し
- `'a' || 'b'` や `1 + 2` などの演算子
- 副問い合わせ・列の参照・パラメータ・`COLLATE`・`CASE`・`DEFAULT`

振られる ID や既定値のあるタイムスタンプのように、データベースに値を入れさせたい列は、ファイルから外す。それが列に合うかどうかは [kortopi export](export.ja.md#最初の書き出しのあとに直すこと) が示す。ほかの行が外部キーなしで持つ ID には合わない。
`NOT NULL` で既定値のない列には、新しい行で値が要る。その列を宣言するか、`kortopi.toml` の `on_insert` で値を与える（[kortopi.toml](#kortopitoml)）。

日付や時刻の値の中の `now`・`today`・`tomorrow`・`yesterday` は、大文字と小文字を問わずエラーである。PostgreSQL はこれらの語を読んだ時点として読むので、値が計画ごとに変わってしまうからである。
日付や時刻そのものを書く。
`kortopi.toml` の `on_insert` の値は、これらの語を持ってよい。kortopi はその値を比べないからである（[kortopi.toml](#kortopitoml)）。
kortopi は、2か所でこれらを見つける。

- SQL ファイルでは、日付や時刻の型へのキャストの下の文字列から、読み込む処理が見つける。`'now'::timestamptz`・`date 'today'`・`'{2026-04-01,tomorrow}'::date[]` などである。
- CSV ファイルと、そうしたキャストのない SQL の値は、接続したあとに計画が調べる。対象は、型が日付や時刻の型であるすべての宣言した列である。その型そのもの・その上のドメイン・その配列・その範囲と複数範囲が、これにあたる。

`text` などのほかの型の列は、これらの語を持ってよい。
この検査は、複合型のフィールドの中は見ない。`'today'::facility.day` のようにドメインへキャストした SQL の値の語も見えない。キャストがすでに日付に変えているからである。

### kortopi が読み飛ばすもの

ダンプが行の前後に書く次のものは、読み飛ばし、決して実行しない。

- `SET` 文（`SET LOCAL` と `SET SESSION` も）と `SET CONSTRAINTS`
- `SELECT pg_catalog.set_config(...)`
- `SELECT pg_catalog.setval(...)`。kortopi はファイルの `setval` を実行しない。apply は、自分が値を書く列のシーケンスを、自分の規則で進める（[kortopi apply](apply.ja.md#シーケンス)）。
- psql のメタコマンド `\restrict` と `\unrestrict` の行
- コメント

kortopi は、ファイルが何を設定していても、ファイルのどの値も計画が固定する設定で読む（[値の比べ方](comparison.ja.md#セッションの設定)）。
`psql` は、同じファイルを自分のセッションの設定で読む。ファイルの `SET` は、それより後の文に対してその設定を変える（[psql でも実行するファイル](#psql-でも実行するファイル)）。
そのため、ファイルの値の意味を変える設定を、kortopi が読むときの値以外にする `SET` はエラーである。ファイルの値の意味が、kortopi の読み込むものと変わってしまうからである。
エラーは、ファイル、文の行、文が設定する設定と値、代わりにすることを示す。

| 設定 | 受け付ける値 |
|---|---|
| `standard_conforming_strings` | `on` と、真を表すほかの書き方 |
| `client_encoding`（`SET NAMES` も） | `UTF8`・`UTF-8`・`utf_8`・`unicode`（大文字と小文字は問わない） |
| `TimeZone`（`SET TIME ZONE` も） | `UTC` か `Etc/UTC`（大文字と小文字は問わない）、またはオフセット `0` |
| `DateStyle` | `ISO` 以外の出力形式も `MDY` 以外の日付の順序も設定しない値。`ISO`・`MDY`・`US`・`ISO, MDY` などである（順番と大文字・小文字は問わない） |
| `IntervalStyle` | `postgres`（大文字と小文字は問わない） |
| `array_nulls` | `on` と、真を表すほかの書き方 |
| `timezone_abbreviations` | 書いたとおりの `Default` |
| `lc_monetary` | 書いたとおりの `C` か `POSIX` |
| `search_path`（`SET SCHEMA` も） | `pg_catalog` より前にスキーマを挙げないパス、`DEFAULT`、`FROM CURRENT` |

`SET LOCAL`・`SET SESSION`・`pg_catalog.set_config` でも同じである。
`TO DEFAULT`・`FROM CURRENT`・NULL を与える `set_config` は、設定にセッションの値を与える。その値はファイルからは分からないので、表の設定のうち `search_path` 以外ではエラーである。
文の見た目とは違うように PostgreSQL 自身がその文を読むときは、エラーはそのことを示す。引用符のない `timezone_abbreviations` や `lc_monetary` の名前は、PostgreSQL が小文字にし、大文字と小文字の違う名前は PostgreSQL が拒む。引用符のない `Default` はキーワード `DEFAULT` である。NULL と、PostgreSQL の読めるスキーマのリストでない `set_config` の文字列についても示す。
代わりに、設定に頼らない形で値を書く。タイムスタンプはタイムゾーンの略称でなく `'2026-04-01 09:00:00+09'` のようにオフセット付きで、日付は `YYYY-MM-DD` で、期間は `'1 day 02:00:00'` のように書く。テキスト `NULL` である配列の要素は `"NULL"` と書き、`money` は `'1234.56'` のように C ロケールの形で書く。

`DateStyle` は2つの部分を持つ。出力形式（`ISO`・`SQL`・`Postgres`・`German`）と日付の順序（`MDY`・`DMY`・`YMD`）である。文は、両方を一緒に設定するか、1つずつ設定する。
日付の順序は、`01/02/2026` のような日付をどう読むかを決める。出力形式は、ファイルがテキストにキャストする日付のテキストを決める。たとえば `'2026-01-02'::date::text` は、`SQL, MDY` のもとでは `01/02/2026` である。
文は、一方の部分を kortopi が読むときの値に設定し、もう一方をセッションのままにしてよい。そのため、`SET DateStyle = 'ISO'` も `SET DateStyle = 'MDY'` も受け付ける。
kortopi は、PostgreSQL と同じように部分を読む。大文字と小文字は問わず、`US` と `NonEuro` で始まる語は `MDY` であり、`European` は `DMY` である。
`German` は、ほかの部分が日付の順序を設定しない限り、日付の順序 `DMY` も設定する。部分としての `DEFAULT` は、セッションが始まったときの値をとる。そのため、どちらもエラーである。

```text
kortopi: data/hr/holidays.sql:1: DateStyle must set no other output format than ISO and no other date order than MDY, but this statement sets it to 'German', which sets the output format German and the date order DMY: write dates as YYYY-MM-DD and remove the statement
```

PostgreSQL が拒む値はエラーであり、エラーはそのことを示す。PostgreSQL の知らない部分を持つ値、`'ISO, SQL'` のように出力形式か日付の順序を2つ持つ値、`'ISO,'` のようにリストでない値である。
PostgreSQL が拒む値のうちいくつかは、以前の kortopi が受け付けていたので、受け付ける。ノーブレークスペースのような ASCII の外の空白で囲んだ `ISO` と、`İSO` である。
`psql` は、`ON_ERROR_STOP` のもとではそうした文で止まり、それがなければセッションの `DateStyle` のまま続ける。

PostgreSQL は、型と演算子を、検索パスのスキーマより先に `pg_catalog` で探す。ただし、パスが `pg_catalog` をほかのスキーマのあとに挙げるときは別である。
kortopi は、検索パスを `pg_catalog` だけにしてファイルを読む（[値](#値)）。そのため、`pg_catalog` より前にスキーマを挙げないパスは、ファイルのキャストの型を kortopi と同じところに見つけるか、kortopi の見つけない型を見つける。後者は計画のエラーになる。
`public, pg_catalog` のように `pg_catalog` より前にスキーマを挙げるパスは、`pg_catalog` の型より先に、そのスキーマの同じ名前の型を見つけてしまうので、エラーである。

kortopi は文だけで決め、ファイルの値の中は見ない。そのため、それがなくてもファイルの意味が同じである文も拒む。セッションの値が kortopi の読むときの値であるときの `TO DEFAULT` がそうである。`en_US.utf8` のように、`money` を C と同じく読むロケールを設定する `lc_monetary` も同じである。スキーマのないキャストも数の前の符号も持たないファイルで、`pg_catalog` より前にスキーマを挙げるパスも同じである。
こうした文は取り除く。それがなくても、ファイルの意味は同じである。

PostgreSQL に、kortopi の読む値を拒ませるか、それについて警告させることしかできない設定は、読み飛ばす。そうした文のもとでも、`psql` はファイルの各値をその文がないときと同じに読むか、失敗するからである。

- `xmloption`（`SET XML OPTION` も）。`document` のもとでは、PostgreSQL は断片である `xml` の値を拒む。kortopi が読むときの `content` のもとでは、`DOCTYPE` を持つものも含めて文書全体も受け付ける。どちらでも、書いたとおりのテキストを入れる。
- off のとき文字列の中の `\'` を拒む `backslash_quote` と、警告するだけの `escape_string_warning`。

ほかの設定はすべて読み飛ばす。ファイルの値の意味を変えないからである。

- `pg_dump` がダンプの冒頭に書く設定。`statement_timeout`・`lock_timeout`・`idle_in_transaction_session_timeout`・`transaction_timeout` がそうである。`check_function_bodies`・`client_min_messages` と、問い合わせが見る行を決める `row_security` も同じである。スキーマも含むダンプでは `default_tablespace` と `default_table_access_method` も書く。
- 値の読み方ではなく、出力のしかたを決める設定。`bytea_output`・`extra_float_digits`・`quote_all_identifiers` である。ただし、`'0.30000000000000004'::float8::text` のようにファイルがテキストにキャストする値については、そのテキストを変える。kortopi はそうした値を自分の設定で読むので、テキストそのものとして書く。
- 関数だけが読む設定。宣言の値は関数を呼べない。`lc_numeric` と `lc_time` は `to_char` と `to_number` のための設定である。`default_text_search_config` は `to_tsvector` などの全文検索の関数のため、`xmlbinary` は `xml` の関数のための設定である。
- `= NULL` との比較だけを変える `transform_null_equals`。値はその比較を持てない。
- セッションとトランザクションの設定。`session_replication_role`・`SET ROLE`・`SET SESSION AUTHORIZATION`・`SET TRANSACTION` などである。

`RESET` はエラーである（[エラーになる文](#エラーになる文)）。

### psql でも実行するファイル

kortopi は、ファイルのどの値も計画が固定する設定で読む。計画と適用のどちらでも、セッション・ロール・データベースが何を設定していても同じである（[値の比べ方](comparison.ja.md#セッションの設定)）。
`psql` は、同じファイルを自分のセッションの設定で読み、ファイルの `SET` は、それより後の文に対してその設定を変える。
そのため、SQL の宣言が `psql` にとって計画の示すものを意味するのは、`psql` のセッションが計画の読むときの設定を持つときか、ファイル自身がそれらを設定するときであり、それ以外のときではない。
`SET` のないファイルは、`01/02/2026` のような日付、オフセットのない `timestamptz`、そのほか設定が意味を変える値の意味を、ファイルを実行するセッションに任せる。kortopi はそうした値を拒まない。
日を先に書く国のデータベースやロールが設定しうるように、`DateStyle` が `ISO, DMY` のセッションでは、計画が1月2日と示す `'01/02/2026'` を、`psql` は2月1日として保存する。出力形式だけを設定する `SET DateStyle = 'ISO'` のあとでも同じである。

`psql` でも実行するファイルは、次の2つの方法で、両方にとって同じ意味にできる。

- 設定に頼らない値を書く。日付は `YYYY-MM-DD` で、タイムスタンプはタイムゾーンの略称でなく `'2026-04-01 09:00:00+09'` のようにオフセット付きで、期間は `'1 day 02:00:00'` のように書く。テキスト `NULL` である配列の要素は `"NULL"` と書き、`money` は `'1234.56'` のように C ロケールの形で書く。`pg_catalog` の外の型へのキャストにはスキーマを書き、日付・時刻・数・バイト列をテキストにキャストしない。
- 次の文をファイルの先頭に置く。これらは kortopi が読むときの値を設定し、kortopi はそのどれも受け付ける。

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

  これらは、`psql` のセッションの終わりまで効く。
  トランザクションブロックの中でしか効かない `SET LOCAL` ではなく、`SET` で書く。
  `extra_float_digits` と `bytea_output` は値の出力のしかただけを変え、そのため、ファイルがテキストにキャストする値のテキストを変える。

### エラーになる文

それ以外の文はすべてエラーであり、エラーは文の種類を示す。`UPDATE`・`DELETE`・`MERGE`・`TRUNCATE`・`CREATE`・`ALTER`・`DROP`・`GRANT`・`BEGIN`・`RESET`・`COPY` がこれにあたる。
それ以外の `SELECT` と、`\connect` などのほかの psql のメタコマンドもエラーである。
`pg_dump` が `--data-only` なしで書くスキーマの文（`CREATE`・`ALTER`・`DROP`・`COMMENT`・`GRANT`・`REVOKE` など）は、行だけをダンプするよう伝える。

```text
kortopi: data/dumps/countries.sql:30: CREATE TABLE is not accepted: a SQL declaration holds only INSERT ... VALUES statements: remove the statement, or, for a dump, dump the rows alone, with pg_dump --data-only --column-inserts
```

### 文字コードと大きさ

SQL ファイルの文字コードは UTF-8 であり、NUL バイトを含まない。
先頭のバイトオーダーマークは受け付ける。

kortopi は、WebAssembly にした PostgreSQL のパーサで SQL を読む。パーサは、1回の実行で最初の SQL ファイルを読むときに起動する。
起動には1秒近くかかり、ファイルの大きさにかかわらずメモリが要る。ある計測では、3行の SQL ファイルの計画に約 280 MiB が要り、同じ行の CSV ファイルの計画は 16 MiB で通った。
SQL ファイルが大きければ、メモリも増える。`pg_dump --column-inserts` の形で 200,000 行を書いた 25 MB の SQL ファイルの計画は、最大で 1.8 GiB を使った。
SQL ファイルを読まない実行は、パーサを起動しない。
大きなテーブルは CSV ファイルで宣言する。CSV ファイルは PostgreSQL が COPY で読み、kortopi は解析しない。
計測の条件と、ジョブに与えるメモリは、[スクリプトから kortopi を実行する](automation.ja.md#メモリ)にある。

## kortopi.toml

```toml
[tables."catalog.plans"]
key = ["code"]
mode = "sync"

[tables."facility.rooms"]
mode = "insert"
```

このファイルが挙げないテーブルは、モード `upsert` を使い、主キーで行を照合する。

- テーブルごとに `[tables."<schema>.<table>"]` の節を書く。引用符は必須である。`[tables.facility.rooms]` は、入れ子の2つの節になってしまう。
- `mode` は、計画がどの変更を求めるかを決める。

  | モード | 挿入する行 | 更新する行 | 削除する行 |
  |---|---|---|---|
  | `insert` | 求める | 求めない | 求めない |
  | `upsert`（既定） | 求める | 求める | 求めない |
  | `sync` | 求める | 求める | 求める |

  モード `insert` では、計画は宣言した行と保存されている行をキーだけで比べる。すでにある行の値が変わっていても示さない。空の計画は、データベースが宣言と一致しているとは言わず、代わりにモード `insert` のテーブルを挙げる（[kortopi plan](plan.ja.md#出力の読み方)）。
  apply はそのたびに、テーブルにない宣言した行をすべて挿入する。誰かがわざとテーブルから削除した行もそうである。行を削除したままにするには、宣言からも除く。

  モード `insert` と `upsert` は、宣言にない保存された行をどれも削除せず、計画はそれをテーブルの行で数える（[kortopi plan](plan.ja.md#宣言にない保存された行)）。モード `sync` は、そのそれぞれを削除する行として示す。

  書く文の種類が多いモードにすると、テーブルのルールの誤りが表に出ることがある。`ON UPDATE` のルールはモード `upsert` か `sync` のテーブルの計画を止め、`ON DELETE` のルールはモード `sync` のテーブルの計画を止める（[ルールを持つテーブル](#ルールを持つテーブル)）。

- `key` は、宣言の行と保存されている行を照合する列を挙げる。`key` がなければ、照合キーは主キーである。`key` の列は、次の条件を満たす。
  - テーブルの主キーの列か、1つの一意キーの列そのものである。一意キーとは、`UNIQUE` 制約か、有効で式を含まず、部分インデックスでも遅らせられるものでもない一意インデックスである。
  - どの列も `NOT NULL` である。
  - どの列も、そのテーブルのファイルが挙げている。
  - どの列の型も、等価性と B-tree の順序を持つ。計画は、それらで行を照合し、並べるからである。

  一意インデックスは、主キーのものも含め、キーのどの列についても列の照合順序と列の型の既定の演算子クラスを使うときだけ、キーとみなす。そのクラスは、インデックスがクラスを指定しないとき、PostgreSQL がその列に与えるものである。ほかの照合順序を持つ列に対する `code COLLATE "C"` のインデックスや、`slug text_pattern_ops` のインデックスはキーではない。`citext` の列に対する `code text_ops` のインデックスも同じである。どれも、計画が1つとみなす2つの値をインデックスが区別したり、その逆が起きたりしうるからである。`text_ops` は `citext` ではなく `text` の既定のクラスであり、`citext` が1つの値とみなす `a` と `A` を区別する。

  主キーも、インデックスが有効なときに限ってキーとみなす。`ALTER TABLE ONLY` がパーティションを持つパーティションテーブルに加える主キーは、インデックスが有効でない。そのテーブルは、キーの値が同じ2つの行を持ちうる（[行を照合できないキー](#行を照合できないキー)）。外部テーブルをどこかの深さでパーティションに持つテーブルは、キーを1つも持てない。

  列の順番は、計画がキーを表示する順番と、行を並べる順番を決める。
  キーの値を変えると、更新ではなく削除と挿入になる。データベースが生成する ID にとって何が起きるかは、[kortopi export](export.ja.md#生成される-id-の代わりの自然キー) が示す。
- `on_insert` は、kortopi が行を挿入するときにだけ設定する値を、テーブルの列に与える。新しい行には値が要るが、宣言で管理すべきでない列に向く。アプリケーションが書く行の作成時刻のように、`NOT NULL` で既定値のない列がその例である。

  ```toml
  [tables."facility.rooms"]
  on_insert = { created_at = "now", created_by = "kortopi", sort_order = "0", note = "" }
  ```

  列ごとに1行を書いた `[tables."facility.rooms".on_insert]` の節も、同じ意味である。

  - 値は文字列である。PostgreSQL は、CSV ファイルの欄を読むときと同じく、列の型で値を読む。`"now"` は行を挿入するトランザクションの時刻であり、整数の列の `"0"` は 0 であり、`""` は NULL ではなく空文字列である。`sort_order = 0` のように文字列でない値はエラーである。NULL は書けず、値が SQL になることはない。
  - 計画と apply は、チームのタイムゾーンではなく、自分が固定する設定で値を読む（[値の比べ方](comparison.ja.md#セッションの設定)）。`"today"` は UTC での日付であり、タイムゾーンのない `timestamp` の列の `"now"` は UTC での時計の時刻である。
  - 宣言では拒まれる `now`・`today`・`tomorrow`・`yesterday` の各単語も書ける。
  - kortopi がテーブルに挿入するどの行も、この値を得る。kortopi はこうした列を比べも更新もしない。すでにある行は持っている値を保ち、計画はその列の変更を示さない。
  - 列は、テーブルが持つとおりの名前で書く。テーブルのファイルはその列を宣言してはならず、その列は照合キーの列・生成列・`GENERATED ALWAYS` の識別列であってはならない。
  - テーブルにない列は、宣言した列と同じく、スキーマの変更を待つ（[kortopi plan](plan.ja.md#スキーマの変更を待つテーブルと列)）。
  - 計画は、どの行を読み込むよりも前に、挿入する行がないときも含めて、存在するテーブルのそれぞれの値を列の型で読む。列の読めない値があれば、計画は止まる（[on_insert の値](#on_insert-の値)）。スキーマの変更を待つテーブルの値は、テーブルができてから検査する。

  スキーマを変えられるなら、列の既定値のほうが適している。既定値は kortopi の挿入に限らず、あらゆる挿入に効くからである。
- ほかの設定はエラーであり、`key = []` もエラーである。
- どのファイルも宣言していないテーブルの設定はエラーである。綴りを誤った名前のテーブルが、既定の設定のまま残らないようにするためである。[kortopi export](export.ja.md) はこれを検査しない。最初の書き出しで、`key` がテーブルの行を並べられるようにするためである。

### 計画を超えて変わってよいテーブル

`allow_unplanned_changes` は、apply の書き込みが計画の示すものを超えて行を削除・更新・挿入してよいテーブルを挙げる。そうするのはトリガー・ルール・コミットまで遅らせた制約トリガー・イベントトリガーであり、計画はそれらをたどれない。次のように書く。

```toml
allow_unplanned_changes = ["shop.category_labels", "shop.totals"]

[tables."shop.categories"]
mode = "sync"
```

apply は、計画が数えなかった削除や更新をデータベースがトランザクションについてテーブルで数えたとき、または削除の着くテーブルが行を得たとき、コミットの前に止まる（[kortopi apply](apply.ja.md#トランザクションの数)）。そのため、カテゴリのラベルを消してカテゴリを数えるトリガーのように、ほかのテーブルを揃えるトリガーを持つテーブルは、書けないことになる。
この設定のテーブルについては、apply はデータベースが計画を超えて数えたもので止まらず、そこでの削除を `--max-delete` に数え、データベースの数えたものをコミットのあとに伝える（[計画を超えて変わってよいテーブル](apply.ja.md#計画を超えて変わってよいテーブル)）。
削除のトリガーがそうしたテーブルに取る `ACCESS EXCLUSIVE` モードのロックでも止まらない。`TRUNCATE` がこのロックを取る。そのため、`DROP COLUMN` や `ALTER COLUMN ... TYPE` のような、テーブルの定義の変更はどの数にも表れずにコミットし、apply はそれについて何も伝えない（[分かっている制限](apply.ja.md#分かっている制限)）。
ほかのテーブルは、計画に合わせる。
挙げたテーブルの `TRUNCATE` が apply を止めるのは、削除がその木に着くときだけである。その検査には数が要る（[kortopi apply](apply.ja.md#削除が着くテーブルにトリガーが挿入する行)）。
それ以外では apply は続く。文ごとに合計のテーブルを作り直す宣言したテーブルのトリガーがその例である。コミットのあとの行が、トランザクションがそのテーブルの数を戻したことと、それからデータベースが数えたものを伝える。
削除が着かず、宣言もしていないテーブルなら、`TRUNCATE` とそのあとの挿入のために挙げる必要はない。そこではそれらを検査しないからである。

- このキーは、ファイルの先頭、最初の節より前に書く。節のあとのキーはその節に属し、そこではテーブルの知らない設定になる。
- 各名前は `<schema>.<table>` と書き、大小はデータベースのとおりにし、1回だけ挙げる。空の配列はどのテーブルも挙げない。
- この設定のテーブルは、それを宣言するファイルも、自分の節も要らない。宣言したテーブルを挙げてもよい。apply は今までどおりコミットの前にそれをもう一度比べるので、そのテーブルは宣言のとおりに終わらなければならない。
- 名前は、通常のテーブル、パーティションテーブル、マテリアライズドビューのどれでもよい。マテリアライズドビューの行は、それをリフレッシュするトリガーが変える。
- パーティションテーブルは、すべての段のパーティションを含む。パーティションだけを挙げても何も含まない。apply はパーティションの行を、そのツリーの最上位のパーティションテーブルと一緒に数えるからである。計画はそれを伝え、代わりに挙げるテーブルを挙げる。
- データベースにその名前のテーブルがないことは、誤りではない。そのため、スキーマの変更が足すテーブルや、ある環境にないテーブルも挙げられる。削除する行を持つ計画はそれを伝える。データベースのテーブルと Unicode の正規化形式だけが違う名前は、そうした計画のエラーである。この設定はそのテーブルを対象にしないからである（[Unicode の形の違う名前](#unicode-の形の違う名前)）。
- スキーマか名前にドットを含むテーブルは、宣言できないのと同じく、挙げられない。

テーブルを挙げると、そのテーブルについて1つの検査を手放す。計画が削除すると示し、トリガーが更新して残した行を、apply はトリガーのほかの働きと見分けられなくなる。
そのため、出力がそこで起きたより多くを伝えうる（[計画を超えて変わってよいテーブル](apply.ja.md#計画を超えて変わってよいテーブル)）。トリガーが意図して変えるテーブルだけを挙げる。

削除する行を持つ計画は、この設定のテーブルを挙げる（[kortopi plan](plan.ja.md#削除がほかの行にすること)）。`--allow-delete` のない apply や、削除する行のない apply では、この設定は何も変えない。

## よくある誤り

### 置き場所を誤った CSV ファイル

```text
kortopi: data/room_types.csv: a CSV file must be at <schema>/<table>.csv in the data directory, as in facility/room_types.csv: move the file, or declare its rows in a .sql file
```

ファイルを、そのスキーマのディレクトリに移す。

`--dir` のない実行は、カレントディレクトリを読む。宣言が `data/` にあるリポジトリの最上位でそう実行すると、どのファイルも1段深すぎる。そのためエラーは、その下のディレクトリを挙げる。

```text
kortopi: data/facility/room_types.csv: a CSV file must be at <schema>/<table>.csv in the data directory, as in facility/room_types.csv, and the data directory is the current directory: if data holds the directories of the schemas, give it with --dir data; otherwise move the file, or declare its rows in a .sql file
```

### 大文字の拡張子

```text
kortopi: data/facility/room_types.CSV: the extension .CSV is not lower case: rename the file to room_types.csv
```

### 列を2回挙げた見出しの行、名前のない列のある見出しの行

```text
kortopi: data/facility/room_types.csv:1: the header names the column "code" twice, as columns 1 and 3: name each column once
kortopi: data/facility/room_types.csv:1: column 2 of the header has no name: name every column
```

見出しの行の末尾のコンマは、名前のない列を1つ足してしまう。

### 見出しの行より多いか少ないフィールドを持つ行

```text
kortopi: data/facility/rooms.csv:2: extra data after last expected column (hint: the row has more fields than the header, which names 6 columns: remove the extra fields, or write a value that holds a comma in double quotes)
kortopi: data/facility/room_types.csv:3: missing data for column "sort_order" (hint: the row has fewer fields than the header, which names 3 columns: give the row a field for every column, an empty one for NULL)
```

行を読んで行番号を示すのは PostgreSQL であり、ヒントは kortopi が足す。
最後の行のあとの空行などの空の行は、フィールドのない行であり、ヒントはそう伝える。

```text
kortopi: data/facility/room_types.csv:4: missing data for column "name" (hint: the line is empty, and COPY reads an empty line as a row: remove the line)
```

1列のファイルでは、空の行は、かわりに NULL を持つ行になる。
見出しの行から除いた列を行から除かなければ、1つ目のエラーになる。その列のフィールドをすべての行からも除くか、[kortopi export](export.ja.md#書き出しのあとで列を除く) に `--overwrite` で行を書き直させる。
メッセージが英語以外のサーバーでは、ヒントのないエラーになる。

### 2つのファイルにあるテーブル

```text
kortopi: table facility.room_types is declared in two files, data/facility/room_types.csv and data/seed.sql: declare each table in one file
```

### スキーマのないテーブル名

```text
kortopi: data/seed.sql:1: the table name room_types has no schema: write it with its schema, as <schema>.room_types
```

### 列の一覧のない INSERT

```text
kortopi: data/seed.sql:1: facility.room_types: the INSERT has no column list: name the columns, as pg_dump --column-inserts writes them
```

### 値としての関数の呼び出し

```text
kortopi: data/seed.sql:2: facility.room_types, column created_at: the function call now() is not accepted as a value: write a constant, because a plan must not change the database and must give the same result each time
```

値そのものを書くか、その列をファイルから外して、新しい行に既定値が入るようにする。

### 1つのテーブルで列の違う INSERT 文

```text
kortopi: data/seed.sql:2: facility.room_types: the INSERT names the columns (code, capacity), but the INSERT on line 1 names (code, name): every INSERT of one table must name the same columns
```

### --column-inserts なしのダンプ

```text
kortopi: data/seed.sql:3: COPY ... FROM stdin is not accepted: write the rows as INSERT ... VALUES statements, as pg_dump --column-inserts writes them, or as a CSV file
```

### SQL の値の中の現在の時刻を表す語

```text
kortopi: data/seed.sql:1: facility.events, column starts_at: the word now, which PostgreSQL reads as the current date or time, is not accepted in a value: write the date or time itself, because a plan must not change the database and must give the same result each time
```

### タイムゾーンの SET

```text
kortopi: data/seed.sql:1: TimeZone must stay UTC, but this statement sets it to 'Asia/Tokyo': write the offset in each value, as in '2026-04-01 09:00:00+09', and remove the statement
```

### array_nulls の SET

```text
kortopi: data/seed.sql:1: array_nulls must stay on, but this statement sets it to off: write an element that is the text NULL in double quotes, as in '{a,"NULL"}', and remove the statement
```

### pg_catalog より前にスキーマを挙げる検索パス

```text
kortopi: data/seed.sql:1: search_path must name no schema before pg_catalog, but this statement sets it to public, pg_catalog: remove the statement: kortopi reads the names of a SQL file with the search path set to pg_catalog, where PostgreSQL would look for a type or an operator of the file in a schema before pg_catalog first, so write a cast to a type of another schema with its schema
```

### INSERT で2回挙げた列

```text
kortopi: data/seed.sql:1: facility.room_types: the column list names column "code" twice: name each column once
```

### どのファイルも宣言していないテーブルの設定

```text
kortopi: data/kortopi.toml: table "facility.room_type" has settings, but no file declares it: correct the name, or remove its settings
```

### 引用符のない kortopi.toml のテーブル名

```text
kortopi: data/kortopi.toml:1: unknown setting tables.facility.room_types: write the name of the table in quotes, as in [tables."facility.room_types"]
```

### 知らないモードや設定

```text
kortopi: data/kortopi.toml: table "facility.room_types": unknown mode "synk": write "insert", "upsert", or "sync"
kortopi: data/kortopi.toml:2: unknown setting tables."facility.room_types".mood: the settings of a table are key, mode, and on_insert
```

### 書き方を誤った allow_unplanned_changes のテーブル

```text
kortopi: data/kortopi.toml: allow_unplanned_changes: table "category_labels": write the name of the table with its schema, as <schema>.<table>
kortopi: data/kortopi.toml: allow_unplanned_changes names table "shop.totals" twice: name each table once
kortopi: data/kortopi.toml:4: unknown setting tables."shop.categories".allow_unplanned_changes: allow_unplanned_changes names tables for the whole file, so write it at the top of the file, before the first section
```

各名前をスキーマ付きで1回だけ書き、キーはファイルの先頭に書く（[計画を超えて変わってよいテーブル](#計画を超えて変わってよいテーブル)）。

### 文字列でない on_insert の値

```text
kortopi: data/kortopi.toml: table "facility.rooms": on_insert gives column "sort_order" an integer, not a string: write the value as a string, which the database reads by the type of the column, as in sort_order = "0"
```

### キーの列のないファイル

```text
kortopi: data/app/plans.csv: column "id" of the primary key of table app.plans is not declared, so no row can be matched: add the column to the file, or name another key with key in data/kortopi.toml
```

キーの列をファイルに足すか、ファイルにある列からなる一意キーを `key` で指定する。

フィールドの間にセミコロンやタブを置いて CSV ファイルを書くプログラムは、1列の見出しの行を生む。その列の名前がすべてを含むからであり、エラーはそう伝える。

```text
kortopi: data/facility/rooms.csv: column "code" of the primary key of table facility.rooms is not declared, so no row can be matched: the header names one column, "code;name;capacity", which holds semicolons, and a CSV file separates its fields with commas: write the file with commas, add the column to the file, or name another key with key in data/kortopi.toml
```

### 大小の違う名前

```text
kortopi: data/facility/room_types.csv: column " name" is not a column of table facility.room_types, but column "name" is, whose name differs only in white space or case: write the name as the table has it
kortopi: data/facility/Rooms.csv: table facility.Rooms does not exist, but table facility.rooms does, whose name differs only in white space or case: write the name as the database has it
kortopi: data/Facility/rooms.csv: schema "Facility" of table Facility.rooms does not exist, but schema "facility" does, whose name differs only in white space or case: write the name as the database has it
```

見出しの行でコンマのあとに置いた空白は、列の名前の一部になる。名前は大文字と小文字も含めてそのまま使う。
データベースにない列・テーブル・スキーマの名前が、前後の空白を取り除き、大小を同一視するとデータベースの名前と等しいなら、それはこうした誤りである。スキーマの変更を待つ名前ではない。
空白を取り除くのは、宣言した名前だけである。
テーブルとスキーマの名前は ASCII の文字の大小だけを同一視し、列の名前はすべての文字の大小を同一視する。
そのとおりの名前で存在するスキーマのテーブルは、そのスキーマのテーブルとだけ比べる。そのため、そこへの新しいテーブルは、大小だけが違う名前の別のスキーマに同じ名前のテーブルがあっても、引き続きスキーマの変更を待つ。

### Unicode の形の違う名前

```text
kortopi: data/shop/ガス.csv: table shop."カ\u3099ス" does not exist, but table shop.ガス does, whose name differs only in its Unicode normalization form (NFD in the path of the file, NFC in the database): write the name as the database has it: rename the file, or, on a file system that stores names in another form, declare the rows in a SQL file
kortopi: data/shop/rates.csv: column "カ\u3099ス" is not a column of table shop.rates, but column "ガス" is, whose name differs only in its Unicode normalization form (NFD in the file, NFC in the table): write the name as the table has it
```

名前を分解した形（NFD）で保存するファイルシステムやアーカイブは、ガスを、カ・濁点 `U+3099`・スとして書く。一方、スキーマの変更は、合成した形（NFC）で、ガとスとして書く。
2つは端末では同じに表示されるが、PostgreSQL は2つを別の名前として持つ。そのため kortopi は、どちらも他方とみなさない。
データベースにないテーブル・スキーマ・列は、両方を NFC にするとデータベースの名前と等しいなら、スキーマの変更を待つ名前ではなく誤りである。形だけの違いでも、[大小の違う名前](#大小の違う名前)の空白や大小の違いと重なっていても、同じである。
エラーは、NFC でない名前やパスを二重引用符で囲み、NFC が置き換える文字をエスケープで示す。計画がそうした値を示すのと同じである（[kortopi plan](plan.ja.md#値と名前)）。さらに、それぞれの名前がどの形で書かれているかを告げる。

- ファイルか、そのスキーマのディレクトリを改名し、名前をデータベースのものにする。名前のバイトは `ls | od -c` で見られる。その名前のファイルがすでにそのテーブルを宣言していれば、エラーがそのファイルを挙げる。そのときは、両方の行をそのファイルで宣言する。
- すべての名前を1つの形で保存するファイルシステムには、もう一方の形の名前のファイルを置けない。そうしたテーブルの行は、`INSERT` がテーブルを名指す SQL ファイルで宣言する。そこでは、行のないテーブルはファイルで宣言できない。
- SQL ファイルの `INSERT` の名前と、`kortopi.toml` の `key` と `on_insert` の列も同じである。
- そのとおりの名前で存在するスキーマのテーブルは、上のとおりスキーマの変更を待つ。ただし、それと形だけが違う名前のスキーマがその名前のテーブルを持てば、同じ誤りである。2つのスキーマは同じに表示されるからである。
- どのファイルも宣言しないテーブルの設定、`--schema` のスキーマ、`allow_unplanned_changes` のテーブルについては、エラーが、それと形だけが違う名前の、宣言またはデータベースのテーブルやスキーマを挙げる。
- PostgreSQL がテーブルとスキーマの名前を正規化するのは、エンコーディングが `UTF8` のデータベースだけである。`SQL_ASCII` と、分解した形の名前の結合文字を持つエンコーディング（`U+0301` に対する `WIN1258` など）では、形の違うテーブルやスキーマは、引き続きスキーマの変更を待つ。宣言した名前の文字を持たないエンコーディング（結合文字に対する `LATIN1` や `EUC_JP` など）では、計画は PostgreSQL のエラーで止まる。そのエラーはファイルを挙げない。`character with byte sequence 0xcc 0x81 in encoding "UTF8" has no equivalent in encoding "LATIN1"` などである。列の名前は、どのエンコーディングでも NFC で比べる。
- サーバーは、そのバージョンの Unicode で正規化する。PostgreSQL 15 は 14.0、16 は 15.0、17 は 15.1、18 は 16.0 である。後のバージョンで加わった文字を含む名前は、古いサーバーでは見つからないことがあり、そのときはスキーマの変更を待つ。別の名前とみなされることはない。

### 綴りを誤った名前

```text
kortopi: data/billing/discounts.csv: table billing.discounts does not exist in the database, and without --no-pending it would wait for the schema change: correct the name, or apply the schema change that adds the table
kortopi: data/facility/room_types.csv: column "capacty" of table facility.room_types does not exist in the database, and without --no-pending it would wait for the schema change: correct the name, or apply the schema change that adds the column
```

`capacity` を `capacty` と書いたときのように、データベースのどの名前とも空白と大小のほかにも違いがある名前は、計画からはスキーマの変更を待つ名前と同じに見える。計画はそれにスキーマの適用後に決まるという印を付け、通ってしまう。
スキーマをすでに適用したところでは、`kortopi plan --no-pending` が、データベースにない宣言済みのテーブルと列を、上のようにすべてエラーにする（[kortopi plan](plan.ja.md#スキーマを適用済みのとき)）。
apply は、そうした名前があれば必ず止まる。

### パーティションとそのパーティションテーブル

```text
kortopi: table facility.events_2026 is a partition of table facility.events, and both tables are declared, in data/facility/events_2026.csv and data/facility/events.csv: the rows of a partition are rows of its partitioned table too, so these rows would be declared twice: declare only one of the two tables
```

この検査は、パーティションのどの深さにも及ぶ。パーティションのパーティションと、根にあるパーティションテーブルも、同じ誤りである。

### 行を照合できないキー

```text
kortopi: table facility.room_types has no key that can match rows: the unique key ("code") cannot, because its index uses another collation than column "code": give the table a primary key or a unique key whose columns are NOT NULL and whose index uses the collation of each column and its default operator class, and name it with key in [tables."facility.room_types"] of data/kortopi.toml if it is a unique key
kortopi: data/kortopi.toml: key ("code") of table facility.rooms is a unique key that cannot match rows, because its index uses an operator class that is not the default for column "code": name the columns of one of its keys, ("id")
```

列とは違う照合順序や、列の型の既定でない演算子クラスを使う一意インデックスは、計画が比べるとおりには行を照合できない。ほかの型の既定のクラスも、例外ではない。`citext` の列に対する `code text_ops` の一意インデックスは、計画が1つのキーとみなす `a` と `A` を区別するので、テーブルは両方を持てる。そのようなテーブルの計画と適用は、`key` があっても、どの書き込みよりも前に止まる。

```text
kortopi: data/kortopi.toml: key ("code") of table app.labels is a unique key that cannot match rows, because its index uses an operator class that is not the default for column "code", and the table has no other key: give the table a primary key or a unique key whose columns are NOT NULL and whose index uses the collation of each column and its default operator class, and name it with key in [tables."app.labels"] of data/kortopi.toml if it is a unique key
```

照合順序も演算子クラスも指定しない一意インデックスを列そのものに作るか、別のキーを指定する。既定のクラスが同じとみなす2つの行をテーブルが持つ間は、そのインデックスを作れない。`citext` の列の `a` と `A` がその例であり、先に行を一意にする。

部分的な一意インデックス、式を持つ一意インデックス、有効でない一意インデックス、`DEFERRABLE` の `UNIQUE` 制約も、キーにならない。エラーは、テーブルの持つものがどれかと、その理由を伝える。

```text
kortopi: data/kortopi.toml: key ("code") of table facility.rooms is a unique key that cannot match rows, because its index is partial, so it holds only the rows that its WHERE clause selects: name the columns of one of its keys, ("id")
kortopi: data/kortopi.toml: key ("code") of table facility.rooms is a unique key that cannot match rows, because it is DEFERRABLE, so PostgreSQL can let two rows hold the same key until it checks the key: name the columns of one of its keys, ("id")
kortopi: data/kortopi.toml: key ("code") of table facility.rooms is neither the primary key nor a unique key of the table, so a match could be ambiguous, and the unique index "rooms_lower_code" on (lower(code)) cannot match rows, because it holds an expression, where a match key holds columns alone: name the columns of one of its keys, ("id")
```

主キーも、行を照合できるほかのキーもないときは、助言は一意キーに要ることをすべて挙げる。それは、列が `NOT NULL` であること、`DEFERRABLE` でない `UNIQUE` 制約か、有効で部分的でなく式を持たない一意インデックスであること、そしてそのインデックスが各列の照合順序とその型の既定の演算子クラスを使うことである。

インデックスが有効でない主キーも、キーにならない。そのテーブルはキーの値が同じ2つの行を持ちえて、計画はその2つを1つの行とみなすからである。`ALTER TABLE ONLY` は、パーティションを持つパーティションテーブルにこのような主キーを加え、どのパーティションにもインデックスを作らない。計画と適用はどの書き込みよりも前に止まり、エラーは主キーと、主キーで行を照合できるようにする手順を示す。

```text
kortopi: table app.r has no key that can match rows: the primary key ("id") cannot, because its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions is: give each partition a primary key of the same columns, and attach the index of each to the index of the primary key with ALTER INDEX ATTACH PARTITION, or drop the primary key and add it again without ONLY, or give the table a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class, and name it with key in [tables."app.r"] of data/kortopi.toml
```

主キーのインデックスが有効になるのは、どのパーティションにも同じ列のインデックスがアタッチされ、`ALTER INDEX ... ATTACH PARTITION` が最後の1つをアタッチしたときである。すべてのパーティションのインデックスがアタッチ済みなら、そのどれかをもう一度アタッチしても有効になる。パーティションのインデックスは、主キーか `UNIQUE` 制約のものでなければならない。制約を持たない一意インデックスは、アタッチできない。`CREATE TABLE ... PARTITION OF` や `ALTER TABLE ... ATTACH PARTITION` で加えたパーティションには、インデックスがアタッチされる。ただし、それで主キーのインデックスが有効になることはない。主キーを削除して `ONLY` を付けずに加え直しても、インデックスは有効になる。キーの値が同じ2つの行をテーブルが持つあいだは、どちらの手順も失敗するので、先に行を一意にする。

デタッチでパーティションがなくなっても、インデックスはそのままである。そのあと作ったパーティションにはインデックスがアタッチされるが、それでも有効になるものはない。このようなテーブルでは、エラーはキーを加え直す手順を示す。

```text
kortopi: table app.r has no key that can match rows: the primary key ("id") cannot, because its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions stays after they are all detached: drop the primary key and add it again without ONLY, or give the table a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class, and name it with key in [tables."app.r"] of data/kortopi.toml
```

このような主キーと、行を照合できる一意キーを持つテーブルは、`key` が一意キーを挙げれば、その一意キーで照合する。`key` がなければ、エラーはその一意キーを示す。主キーの列を挙げる `key` はエラーになる。次の2つの例のうち2つめは、上の最初のエラーのテーブル、つまりほかのキーを持たないテーブルのものである。

```text
kortopi: table app.r has no primary key that can match rows: the primary key ("id") cannot, because its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions is: name its unique key ("code", "id") with key in [tables."app.r"] of data/kortopi.toml, or give each partition a primary key of the same columns, and attach the index of each to the index of the primary key with ALTER INDEX ATTACH PARTITION, or drop the primary key and add it again without ONLY
kortopi: data/kortopi.toml: key ("id") of table app.r is the primary key, which cannot match rows, because its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions is, and the table has no other key: give each partition a primary key of the same columns, and attach the index of each to the index of the primary key with ALTER INDEX ATTACH PARTITION, or drop the primary key and add it again without ONLY, or give the table a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class, and name it with key in [tables."app.r"] of data/kortopi.toml
```

パーティション自身の主キーが有効なら、パーティションテーブルの主キーが有効でなくても、そのパーティションの行は自身の主キーで照合する。

外部テーブルをどこかの深さでパーティションに持つテーブルは、キーを持てず、テーブル全体としては宣言できない。
PostgreSQL は、外部テーブルにはインデックスを作らない。
そのため、外部テーブルを持つパーティションテーブルには、`ONLY` を付けたときを除いて一意インデックスを作らず、`ONLY` で作ったインデックスは有効にならない。
テーブルに対するどの手順も役に立たない。
また PostgreSQL は、有効な主キーか一意インデックスを持つテーブルのパーティションに、外部テーブルを加えない。
このようなテーブルの計画と適用は、テーブルのキーによらず、`key` があっても、どの書き込みよりも前に止まる。外部テーブルを持つパーティションテーブルでも同じである。
エラーは、テーブルのキーを挙げず、キーを持てない理由と役に立つことを示す。
1つめは、外部テーブルでなく外部テーブルを持ちもしないパーティションを、それぞれ独自のキーとともに、テーブルの代わりに宣言することである。ローカルのパーティションだけを持つパーティションテーブルも、そのようなキーを持てる。
2つめは、外部テーブルの行を、それが保存されている場所で宣言することである。
外部テーブルが読むのは、kortopi が接続できないデータベースのこともあり、データベースでないもののこともある。そのため、助言はこの方法を、kortopi が接続できるデータベースに行が保存されている場合に限って示す。

```text
kortopi: table app.r has no key that can match rows, and can have none: the table holds a foreign table in its tree of partitions, and a foreign table can have no index, so no primary key or unique key of the table can have a valid index: declare in place of the table the partitions of its tree that neither are nor hold a foreign table, each with a key of its own, and the rows of the foreign tables of the tree where they are stored, if that is a database that kortopi can connect to
```

どのパーティションも外部テーブルか外部テーブルを持つものであれば、エラーは2つめの方法だけを示す。外部テーブルだけを持つパーティション `app.r_mid` がその例である。`key` があれば、エラーはそのキーについてのものになり、理由と助言は同じである。

```text
kortopi: table app.r_mid has no key that can match rows, and can have none: the table holds a foreign table in its tree of partitions, and a foreign table can have no index, so no primary key or unique key of the table can have a valid index: declare the rows of the foreign tables of the tree where they are stored, if that is a database that kortopi can connect to
kortopi: data/kortopi.toml: key ("id") of table app.r cannot match rows, since the table has no key that can match rows, and can have none: the table holds a foreign table in its tree of partitions, and a foreign table can have no index, so no primary key or unique key of the table can have a valid index: declare in place of the table the partitions of its tree that neither are nor hold a foreign table, each with a key of its own, and the rows of the foreign tables of the tree where they are stored, if that is a database that kortopi can connect to
```

### ルールを持つテーブル

```text
kortopi: table facility.rooms has rule "rooms_log" ON INSERT, and kortopi does not write through rules, because a rule makes the statements of an apply write other rows than the plan shows: replace the rule with a trigger, or leave the table out of the declaration
kortopi: table facility.rooms has rule "rooms_soft_delete" ON DELETE, and kortopi does not write through rules, because a rule makes the statements of an apply write other rows than the plan shows: replace the rule with a trigger, give the table mode upsert in [tables."facility.rooms"] of data/kortopi.toml, which deletes no row, or leave the table out of the declaration
```

PostgreSQL のルールは、文を実行する前に別の文へ書き換える。kortopi はルールを通して書かない。
`DO INSTEAD` のルールは、テーブルを元のままにしながら、計画どおりの行数を報告することがある。条件付きのルールは、書き込みから行を外す。`DO ALSO` のルールは、`serial` の列の次の値のような `NEW` の値をもう一度評価する。そのため apply は、何を書いたかを知りえない。
トリガーなら、アプリケーションの行と同じく、kortopi が書く各行について発動する。

- ルールを数えるのは、そのテーブルを宣言していて、テーブルのモードが書く種類の文をルールが書き換え、ルールが有効なときである。`INSERT` はどのモードでも、`UPDATE` は `upsert` と `sync` で、`DELETE` は `sync` で、`--allow-delete` がなくても数える。
- `ALTER TABLE ... DISABLE RULE` で無効にしたルールと、`ENABLE REPLICA RULE` でレプリカでだけ発動するルールは数えない。宣言したパーティションテーブルのパーティションのルールと、宣言したテーブルの上のビューのルールも数えない。
- ルールを持つテーブルも、ほかのテーブルと同じように書き出せる。

### on_insert の値

```text
kortopi: data/kortopi.toml: on_insert of table facility.rooms gives column "created_at" the value "soon", which the type of the column does not read: invalid input syntax for type timestamp with time zone: "soon": write the value as a CSV file writes a value of the column
kortopi: data/kortopi.toml: on_insert of table facility.rooms gives a value to column "created_at", which data/facility/rooms.csv declares too: a declared column is compared and updated, and a column of on_insert is set only when a row is inserted: remove the column from one of the two
kortopi: data/kortopi.toml: on_insert of table facility.rooms gives a value to column "name", which is a column of the match key: each declared row holds its key, so the key cannot come from on_insert: remove the column from on_insert
kortopi: data/kortopi.toml: on_insert of table facility.rooms names column "Sort_Order", which is not a column of the table, but column "sort_order" is, whose name differs only in white space or case: write the name as the table has it
```

PostgreSQL は、挿入する行がないときも含めて、計画のたびに存在するテーブルの `on_insert` の各値を読む。そのため、列が読めない値は、それを書いたプルリクエストの計画を止める。スキーマの変更を待つテーブルの値は、テーブルができてから検査する。
生成列と `GENERATED ALWAYS` の識別列もエラーである。どちらも挿入で値を受け取らないからである。
テーブルにない列はスキーマの変更を待ち、`--no-pending` があればエラーになる。

```text
kortopi: data/kortopi.toml: on_insert of table facility.rooms names column "floor", which does not exist in the database, and without --no-pending it would wait for the schema change: correct the name, or apply the schema change that adds the column
```

### 2つの行が持つキー

```text
kortopi: data/facility/room_types.csv: declared rows repeat a key, so they would match the same row: (code)=(twin) 2 times, on lines 2 and 4: declare each key once
```

CSV ファイルでは、エラーは、キーを持つ行の行番号を挙げる。ただし、ファイルがそのキーをデータベースの表示と同じに書いているとき（`twin` など）に限る。
別の書き方のキー、たとえば整数の列の `1` と `01` は、データベースは1つの値として読むが、行番号を得ない。SQL ファイルも行番号を得ない。
kortopi は、エラーのすべてのキーについて一度だけファイルを読み直して行を探す。読み込みのあとでファイルの大きさか更新時刻が変わっていれば、行を挙げない。

行がキーの列を空にすると、その列は NULL を持ち、どの行もそれでは照合できない。

```text
kortopi: data/facility/room_types.csv: 2 declared rows hold NULL in the key (code), on lines 2 and 4: give every row a value in each key column
kortopi: data/facility/tags.csv: 1 declared row holds NULL in the key (tag), on line 3: the line is empty, and in a file of one column, COPY reads an empty line as a row that holds NULL: remove the line
```

1列のファイルでは、空の行（最後の行のあとの空行など）がそうした行になる。

### NOT NULL の列の NULL

```text
kortopi: data/facility/room_types.csv: column "name" of table facility.room_types is NOT NULL, but 1 declared row holds NULL in it: (code)=(single): give each row a value, and write "" for the empty string, because in a CSV file an unquoted empty field is NULL
```

### 挿入する行が値を得られない列

```text
kortopi: data/facility/rooms.csv: column "room_type" of table facility.rooms is NOT NULL and has no default, and the declaration does not name it, so the row to insert would get no value for it: declare the column, give it a value in on_insert of [tables."facility.rooms"] in data/kortopi.toml, or give it a default in the schema
```

どの行にも値を書いてその列を宣言するか、`kortopi.toml` の `on_insert` でその列に値を与える（[kortopi.toml](#kortopitoml)）か、スキーマを変える道具でその列に既定値を与える。

### 削除が消すか変える宣言した行

```text
kortopi: data/m/plan_feature.csv: declared rows of table m.plan_feature reference rows that the deletions remove, through foreign key "plan_feature_plan_id_fkey" (plan_id) to table m.plan, so ON DELETE CASCADE would delete them too, and the declaration contradicts itself: id=2 references code=legacy and id=3 references code=legacy: remove these rows from the declaration too, or point them at rows that stay
```

宣言は、自分の宣言した行がまだ必要とする行を削除している。その外部キーの動作は、宣言した行を消すか、その宣言した列を設定する（[kortopi apply](apply.ja.md#削除とぶつかる宣言した行)）。
エラーは、削除とぶつかる宣言した行の先にある宣言した行も、どの段のものも挙げる。そのため、1回の計画がそれらをすべて挙げる。

### 別の日付の順序の日付

```text
kortopi: data/ref/holidays.csv:2: column "day": date/time field value out of range: "14/07/2026" (hint: kortopi reads dates in the date order MDY, as 11/19/2026 for November 19, and a file cannot set another order: write dates as YYYY-MM-DD)
```

kortopi は、どの値も日付の順序 `MDY` で読む（[値の比べ方](comparison.ja.md#セッションの設定)）。そのため、`14/07/2026` の月は 14 になる。
PostgreSQL は、そうしたエラーに `DateStyle` を変えるヒントを付けるが、ファイルはそれを変えられない。そのため、kortopi はその代わりに自分のヒントを付ける。CSV ファイル・SQL ファイル・`on_insert` の値のどれでもそうする。
日付は `YYYY-MM-DD` と書く。この形は、どの日付の順序でも同じに読める。

### CSV ファイルの中の現在の時刻を表す語

```text
kortopi: data/facility/events.csv: column "starts_at" of table facility.events holds a word that PostgreSQL reads as the current date or time, so the plan would differ on every run: (code)=(a) "now": write the date or time itself
```

### `\.` だけからなる CSV ファイルの行

```text
kortopi: data/facility/room_types.csv:3: the line \. ends the data of COPY on PostgreSQL before 18, so the rows after it would be lost: write the value in quotes, as "\."
```

最後の13個の誤りはデータベースを必要とするので、kortopi は接続したあとに報告する。

- 次の誤りは、どの行を読み込むよりも前に、すべてのテーブルについてまとめて報告する。キーの列のないファイル・大小だけが違う名前・`--no-pending` があるときの綴りを誤った名前・パーティションとそのパーティションテーブル・行を照合できないキー・ルールを持つテーブル・`on_insert` の値である。
- 2つの行が持つキー・NOT NULL の列の NULL・現在の時刻を表す語・`\.` の行は、列の受け付けない値と同じく、それを含む最初のテーブルで計画を止める。
- 挿入する行が値を得られない列と、削除が消すか変える宣言した行は、テーブルを比べたあとに、すべてのテーブルについてまとめて報告する。

<!-- i18n-source: declaration.md sha256:9451e138830cd4aa9995634f17abeae52a78da6753a57108358e2605d5654fb5 -->
