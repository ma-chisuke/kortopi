# kortopi export

`kortopi export` は、データベースのテーブルの行を宣言として書き出す。テーブルごとにファイルを1つ書き、同じ行に対する計画はそれを等しいと判断する。
書き出しは、データベースを読むだけである。

行をすでに持つデータベースから宣言を始めるときと、宣言したテーブルをデータベースから書き出し直すときに使う。
書くファイルは[宣言のファイル](declaration.ja.md)に、それを読む計画は [kortopi plan](plan.ja.md) にある。

## 使い方

`kortopi help export`・`kortopi export --help`・`kortopi export -h` は、次のヘルプを標準出力に出す。

```text
usage: kortopi export [flags]

Write the rows of tables of the database as a declaration: a file for each
table, which a plan of the same rows finds equal. An export only reads
the database.

Name the tables with --table or --schema: an export never writes every
table of a database.

A table that no file declares gets a new file, <schema>/<table>.csv, or
.sql with --format sql. It holds every column of the table but the
generated ones and those that on_insert in kortopi.toml names: remove the
columns that the declaration should not manage.

A table that a file declares already is written again only with
--overwrite, into that file, in its format, and with its columns.

flags:
  --dir <path>      the data directory to write into, created if it is
                    missing (default: the current directory)
  --schema <name>   export every table of this schema; repeat the flag for
                    more schemas
  --table <name>    export this table, written as <schema>.<table>; repeat
                    the flag for more tables
  --format <name>   csv (the default), or sql: the format of a new file
  --overwrite       replace the files that declare the exported tables
  --lock-timeout <duration>
                    stop when a statement waits longer than this for a lock
                    that another session holds, such as 10s, 500ms, or
                    1m30s (default: the lock_timeout of the session)
  --host <host>     the host of the database server
  --port <port>     the port of the database server
  --user <user>     the user to connect as
  --dbname <name>   the database to connect to

The connection comes from the environment variables of libpq, such as
PGHOST, PGPORT, PGUSER, PGDATABASE, PGPASSWORD, PGSSLMODE, and PGSERVICE,
and from the password file. The flags --host, --port, --user, and --dbname
override them. There is no flag for the password.

exit status:
  0   the files were written
  1   the export failed; the error names the files that it wrote
```

- `--table` は、テーブルを `<schema>.<table>` の形で1つ指定する。`--schema` は、スキーマのすべてのテーブルを指定する。どちらも繰り返せ、組み合わせられる。2回指定されたテーブルも、書くのは1回である。
- 2つのどちらかは必須である。書き出しは、データベースのすべてのテーブルを書くことはない。データベースには、注文・ユーザー・ログのように、宣言が行を持ってはならないテーブルがあるからである。
- `--schema` は、そのスキーマのふつうのテーブルとパーティションテーブルを書く。パーティションテーブルは全体として書き、そのパーティションを単独では書かない。
- `--dir` は、書き込むデータのディレクトリである。既定はカレントディレクトリで、ないときは作る。そこに `kortopi.toml` があれば、書き出しはテーブルのキーをそこから読む。
- `--format` は、新しいファイルの形式である。すでにテーブルを宣言しているファイルは、その形式を保つ。
- `--overwrite` は、指定したテーブルを宣言しているファイルを置き換えることを許す（[宣言したテーブルを書き出し直す](#宣言したテーブルを書き出し直す)）。
- `--lock-timeout` は、読むテーブルのロックをほかのセッションが持っているとき、それより長く待つ書き出しを止める。[kortopi plan](plan.ja.md#ロックを待つとき) と同じである。

接続は [kortopi plan](plan.ja.md#データベースへの接続) と同じである。libpq の環境変数・パスワードファイル・フラグ `--host`・`--port`・`--user`・`--dbname` を使う。
kortopi はフラグ以外の引数を取らない。

## データベースから宣言を始める

kortopi に管理させるテーブルを指定する。この例では、スキーマ `catalog` のすべてのテーブルと、`facility` の2つのテーブルである。

```sh
kortopi export --dir data --schema catalog --table facility.room_types --table facility.rooms
```

```text
wrote data/catalog/plans.csv (3 rows)
wrote data/facility/room_types.csv (2 rows)
wrote data/facility/rooms.csv (2 rows)
Exported 3 tables with 7 rows.
```

各テーブルはファイルを1つ得る。ファイルには、生成列と `kortopi.toml` の `on_insert` が挙げる列を除くテーブルのすべての列をテーブルの列の順に書き、行は主キーで並べる。

```csv
id,room_type,note
101,single,
102,twin,corner
```

書き出しの直後にそのディレクトリの計画を立てると、違いは見つからない。

```text
No changes. The database matches the declaration.
```

### 最初の書き出しのあとに直すこと

新しいファイルはすべての列を持つ。そのため、宣言がふつうはデータベースに任せる列も含んでいる。
ファイルが挙げる列は、kortopi の管理する列である。計画はそれを比べ、適用はそれをすべての環境に書く。
最初の適用の前に、各ファイルを見直す。

- 行を自然キーで照合し、しかもその照合がテーブルに合っているなら、データベースが割り当てる ID を除く（[生成される ID の代わりの自然キー](#生成される-id-の代わりの自然キー)）。この例の `catalog/plans.csv` は `id,code,name,price` で始まる。`id` は環境ごとに生成される UUID なので、その列を除き、行を `code` で照合する。
- 行を変えた時刻のように、データベースやほかのプログラムの設定する列は、既定値があれば除く。新しい行はその既定値を得る。
- 行を作った時刻をアプリケーションが書く場合のように、`NOT NULL` で既定値のない列には、新しい行で値が要る。値がなければ、計画はそうした列で止まる（[宣言のファイル](declaration.ja.md#挿入する行が値を得られない列)）。その列はファイルから除き、`kortopi.toml` の `on_insert` で `created_at = "now"` のように値を与える。そうすれば、新しい行はその値を得て、kortopi はその列を比べない（[宣言のファイル](declaration.ja.md#kortopitoml)）。ファイルに残した列は、ほかの列と同じく管理される。データベースと違う値は更新になる。
- `GENERATED ALWAYS` の識別列は、照合キーに含まれない限り除く。更新ではその列を変えられないので、計画がそこで止まる。

  ```text
  kortopi: data/a/t.csv: column "serial" of table a.t is an identity column that the database always generates, so an update cannot change it: remove the column from the file, or make it part of the match key
  ```

ファイルから列を除くには、[書き出しのあとで列を除く](#書き出しのあとで列を除く)に従う。

次に、テーブルの設定を `kortopi.toml` に書く（[宣言のファイル](declaration.ja.md#kortopitoml)）。自然キーで照合するテーブルの `key`、宣言にない行を失うべきテーブルの `mode`、除いた列に新しい行で値が要るテーブルの `on_insert` の値である。

```toml
[tables."catalog.plans"]
key = ["code"]
mode = "sync"
```

直したテーブルを `--overwrite` でもう一度書き出し、その行を新しいキーで並べる。
ファイルは、残した列を保つ。

```sh
kortopi export --dir data --table catalog.plans --overwrite
```

```text
wrote data/catalog/plans.csv (3 rows)
Exported 1 table with 3 rows.
```

```csv
code,name,price
basic,Basic,10.00
legacy,Legacy,5.00
pro,Pro,20.00
```

これで計画は、この宣言の計画がこの先使う設定のもとで、変更を見つけない。

最初の書き出しの前に書いた設定は、その書き出しにもう効く。新しいファイルは `on_insert` が挙げる列を除くので、ファイルと設定は初めから食い違わない。

```toml
[tables."facility.rooms"]
mode = "upsert"
on_insert = { created_at = "now", created_by = "kortopi", sort_order = "0", note = "" }
```

```sh
kortopi export --dir data --table facility.rooms
```

```csv
name,capacity
annex,10
hall,80
lobby,30
```

### 書き出しのあとで列を除く

CSV ファイルの列の管理をやめるには、見出しの行からだけその名前を除き、`--overwrite` でテーブルをもう一度書き出す。
書き出しは見出しの行が挙げる列を保ち、すべての行をそのフィールドで書き直す。

```sh
# facility/rooms.csv: the header was id,room_type,note, and is now id,room_type
kortopi export --dir data --table facility.rooms --overwrite
```

書き出し直すまでは、計画は行で止まる。行には、除いた列のフィールドがまだあるからである。

```text
kortopi: data/facility/rooms.csv:2: extra data after last expected column (hint: the row has more fields than the header, which names 2 columns: remove the extra fields, or write a value that holds a comma in double quotes)
```

SQL ファイルでは、各 `INSERT` の列の一覧とその行の値が一致していなければならない。そのため、列の一覧だけを直してもうまくいかない。
テーブルの `INSERT` を1つだけ残し、その列の一覧から列を、その行から値を除き、テーブルのほかの `INSERT` を消す。それから `--overwrite` でテーブルを書き出す。書き出しは、すべての行をその `INSERT` の列で書き直す。

### 生成される ID の代わりの自然キー

`code` のような自然キーで照合すると、生成される ID が違う複数の環境に、1つの宣言で対応できる。
ただしそのキーの値を変えると、更新ではなく、古い行の削除と新しい行の挿入になる（[ADR-0012](../adr/ADR-0012-match-rows-by-primary-key-or-a-chosen-unique-key.ja.md)）。

- 新しい行は、列の既定値から新しい ID を得る。
- 別のテーブルの行が外部キーを通じて古い ID を持っていれば、その行が削除を止めるか、キーの `ON DELETE` の動作に従う。計画はそれを削除する行の下に示す。外部キーなしで古い ID を持つ行、たとえば制約のない列や別のサービスにある写しは、kortopi には見えず、何も指さないまま残る。
- 削除をしないモード `upsert` では古い行が残り、テーブルはその行を古いキーと新しいキーで2つ持つ。

自然キーで照合するのは、外部キーなしで ID を持つ行がないときか、自然キーが決して変わらないときである。
そうでなければ、宣言に ID を残してそれで照合する。そうすれば、自然キーの変更は行の更新になり、行は ID を保つ。

行の自然キーを変えて ID を保つには、ファイルの変更と同じデプロイで、apply の前に、スキーマの変更の文でデータベースのキーを変える。

```sql
UPDATE inv.bed_types SET code = 'twin_standard' WHERE code = 'twin';
```

すると apply は、新しいキーでその行を ID ごと見つけ、そこでは何も変えない。
その文がなければ、計画は新しいキーを挿入する行として示し、モード `upsert` では古い行がその隣に残る。

2つの宣言したテーブルの間の外部キーは、その列の値で宣言する。そのため、外部キーがどの環境でも成り立つのは、宣言が値を持つ列を参照するときに限る。参照されるテーブルの自然キーがそれにあたり、環境ごとに振られる ID はあたらない。
振られる ID への宣言した参照は1つの環境の ID を持つので、別の環境での apply は、参照される行を宣言していても、外部キーで失敗する。

```text
kortopi: insert into table m.room: insert or update on table "room" violates foreign key constraint "room_room_type_id_fkey" (detail: Key (room_type_id)=(0b9d3c62-6f1e-4c55-9d0e-5a1f2b3c4d5e) is not present in table "room_type".) (constraint: room_room_type_id_fkey): a row refers to a row that does not exist: table m.room_type, which foreign key "room_room_type_id_fkey" references, is declared, but not its column "id", which the key references, so the declaration does not decide the values that a reference finds, and they can differ between databases: declare the referenced row too, if it is missing, declare column "id" for table m.room_type, with the values that the references hold, make the key reference the match key of table m.room_type, which the declaration holds, or correct the reference
```

マスタテーブルどうしが参照し合い、振られる ID が環境ごとに違うときは、`room_type_code text REFERENCES m.room_type (code)` のように、外部キーに自然キーを参照させる。

### 主キーのないテーブル

主キーがなく、`kortopi.toml` に `key` もないテーブルも書き出せる。そのときは、すべての列で行を並べ、標準エラー出力に注記を出す。
照合キーはテーブルの主キーか一意キーでなければならない（[宣言のファイル](declaration.ja.md#kortopitoml)）。そのため注記は、テーブルが持つキーを示す。
テーブルに一意キーがあれば、注記はそれを挙げる。`kortopi.toml` がそのキーを指定すれば、テーブルの計画は動く。

```text
note: table misc.labels has no primary key, so its rows are sorted by all their columns, and a plan of it needs a key: name its unique key ("label") with key in [tables."misc.labels"] of data/kortopi.toml
```

照合キーは `NOT NULL` でもなければならない。そのため、NULL になりうる列を持つ一意キーは、スキーマに要ることとともに挙がり、計画も同じことを伝える。

```text
note: table misc.pairs has no primary key, so its rows are sorted by all their columns, and a plan of it fails: its unique key ("a", "b") cannot match rows while column "b" may be NULL: make the column NOT NULL in the schema, and name the key with key in [tables."misc.pairs"] of data/kortopi.toml, or give the table a primary key
```

テーブルにどちらのキーもなければ、設定では解決しない。スキーマがテーブルに主キーか一意キーを与えるまで、テーブルの計画は失敗する。

```text
note: table misc.tags has neither a primary key nor a unique key, so its rows are sorted by all their columns, and a plan of it fails: a match key must be a primary key or a unique key of the table, so give the table one in the schema
```

列とは違う照合順序や、列の型の既定とは違う演算子クラスをインデックスが使うために、一意キーで行を照合できないテーブル（[宣言のファイル](declaration.ja.md#行を照合できないキー)）も、キーのないテーブルとして書き出す。すべての列で行を並べ、注記はキーとその理由を示す。次の例では、キーは `citext` の列に対する `code text_ops` の一意インデックスだけである。

```text
note: table app.labels has no key that can match rows, so its rows are sorted by all their columns, and a plan of it fails: the unique key ("code") cannot, because its index uses an operator class that is not the default for column "code": give the table a primary key or a unique key whose columns are NOT NULL and whose index uses the collation of each column and its default operator class
```

インデックスが有効でないために主キーで行を照合できないテーブル（[宣言のファイル](declaration.ja.md#行を照合できないキー)）は、キーのないテーブルとして、すべての列で行を並べて書き出す。注記は、計画がその主キーを使わない理由を示す。

```text
note: table app.r has no key that can match rows, so its rows are sorted by all their columns, and a plan of it fails: the primary key ("id") cannot, because its index is not valid, as the index of a primary key that ALTER TABLE ONLY added to a partitioned table with partitions is: give each partition a primary key of the same columns, and attach the index of each to the index of the primary key with ALTER INDEX ATTACH PARTITION, or drop the primary key and add it again without ONLY, or give the table a unique key that can match rows, whose columns are NOT NULL: a UNIQUE constraint that is not DEFERRABLE, or a unique index that is valid, not partial, and holds no expression, and whose index uses the collation of each column and its default operator class
```

外部テーブルをどこかの深さでパーティションに持つテーブルは、キーを持てない（[宣言のファイル](declaration.ja.md#行を照合できないキー)）。そのテーブルも同じように書き出し、注記はその理由と、代わりに宣言するものを示す。

```text
note: table app.r has no key that can match rows, and can have none, so its rows are sorted by all their columns, and a plan of it fails: the table holds a foreign table in its tree of partitions, and a foreign table can have no index, so no primary key or unique key of the table can have a valid index: declare in place of the table the partitions of its tree that neither are nor hold a foreign table, each with a key of its own, and the rows of the foreign tables of the tree where they are stored, if that is a database that kortopi can connect to
```

最初の書き出しの前にキーを指定してもよい。書き出しは設定を宣言と照らし合わせない。そのため、まだどのファイルも宣言していないテーブルの `key` も、その書き出しで行を並べる。

## 宣言したテーブルを書き出し直す

データベースで行が直接変えられ、宣言にそれを取り込みたいときは、`--overwrite` でテーブルをもう一度書き出す。

```sh
kortopi export --dir data --table facility.room_types --overwrite
```

書き出し直しは、テーブルを宣言しているファイルを次のように置き換える。

- `--format` の指定にかかわらず、そのファイルの形式で書く。`--format` が別の形式を指定していれば、ファイルが自分の形式を保つことを、標準エラー出力の注記が告げる。
- そのファイルの列で書く。そのため、書き出し直しで、人の除いた列の管理が始まることはない。
- ファイルが宣言していなかった行も含め、テーブルのすべての行を書く。

たとえば、`data/facility/room_types.csv` が `code,capacity` と行 `single,1` を宣言しているとする。データベースには、capacity が 1 の `single` と、3 の `twin` がある。
このとき書き出し直しは、次のように書く。

```csv
code,capacity
single,1
twin,3
```

ファイルが行のほかに持っていたもの、たとえば SQL ファイルのコメントや体裁は残らない。
置き換えたファイルは、そのモードを保つ。

書き出し直しは、宣言すべき行を持つデータベースから行う。
ある環境から書き出し直すと、試験の行のように、その環境だけが持つ行も書き、それについて何も言わない。

```text
$ kortopi export --dir data --overwrite --table billing.fees
wrote data/billing/fees.csv (2 rows)
Exported 1 table with 2 rows.
```

書き出し直す前にその環境に対して計画を立てると、モード `upsert` か `insert` のテーブルではそうした行を数え（[kortopi plan](plan.ja.md#宣言にない保存された行)）、モード `sync` のテーブルでは削除する行として示す。
ファイルの変更は、コミットする前に見直す。

書き出し直しは、ファイルを書いたあとにテーブルへ加わった列を足さない。その列は手でファイルに書き足し、もう一度書き出す。

`--overwrite` がなければ、宣言したテーブルの書き出しはエラーになり、何も書かない。

```text
kortopi: data/facility/room_types.csv: table facility.room_types is declared in this file already: export with --overwrite to replace the file, or leave the table out
```

テーブルを宣言しているディレクトリで `--table` も `--schema` もなければ、エラーはそれらを書き出し直す方法を示す。

```text
kortopi: name the tables to export with --table <schema>.<table>, or every table of a schema with --schema <name>: an export never writes every table of a database: to refresh the tables that the data directory data declares, add --overwrite, and name them, as in --table facility.room_types --table facility.rooms, or name their schemas, as in --schema facility
```

エラーは、宣言済みのテーブルとそのスキーマをフラグの形で挙げる。それぞれ4つまでとし、残りは数で示す。
カレントディレクトリでは「the current directory」と示す。

書き出し直しは、次のファイルを置き換えない。

- ほかのテーブルも宣言している SQL ファイル。書き出しは1つのファイルに1つのテーブルを書くので、ほかのテーブルの行が失われてしまう。

  ```text
  kortopi: data/seed.sql: the file declares table facility.rooms besides table billing.plans, and an export writes one table to a file: move them to files of their own first
  ```

- シンボリックリンクであるファイル。書き出しが置き換えるのはリンクであり、リンク先のファイルではないからである。

  ```text
  kortopi: data/facility/rooms.csv: the file is a symbolic link, and an export replaces only a file of its own: replace the link with the file that it points to, or export the table into another directory
  ```

- テーブルにない列や生成列を宣言しているファイル。

  ```text
  kortopi: data/facility/room_types.csv: column "floor" is not a column of table facility.room_types: remove it from the file, or apply the schema first
  kortopi: data/facility/room_types.csv: column "gen" of table facility.room_types is generated, so a declaration cannot set it: remove it from the file
  ```

書き出しは、どのテーブルが宣言されているかを知るため、計画と同じ決まりでデータのディレクトリのファイルを読む。そのため、計画の読めないファイルがあると、それを直すまで書き出しも止まる。

## ファイル

どのファイルも宣言していないテーブルは、そのスキーマのディレクトリに新しいファイルを得る。`<schema>/<table>.csv` か、`--format sql` なら `<schema>/<table>.sql` である。
どちらの形式でも、各ファイルは1つのテーブルを宣言する。

- 既存のファイルの上に新しいファイルを作ることはない。その場所に、そのテーブルを宣言していないファイルがあればエラーである。文字の大小か Unicode の形だけが違う名前のファイルやディレクトリがあっても、エラーである。大小を区別しないファイルシステムや名前を正規化するファイルシステムは、その2つを1つとみなすからである。
- 書き出す2つのテーブルのファイルが、その点だけで違う場合もエラーである。スキーマ `Foo` と `foo` のディレクトリのように、2つの新しいファイルのディレクトリがその点だけで違う場合もエラーである。大小を区別しないファイルシステムは2つのファイルを1つのディレクトリに入れ、計画は一方のテーブルのファイルを、もう一方のスキーマのテーブルとして読むからである。書き出しは、2つを区別するファイルシステムも含めて、どのファイルシステムでもこの場合に止まる。そのディレクトリを、あとで区別しないファイルシステムにコピーしうるからである。Unicode の正規化形式だけが違う2つの名前は同じに表示されるので、エラーは NFC でない名前を二重引用符で囲み、NFC が置き換える文字をエスケープで示し、名前が形だけ違うと告げる。すべての名前を1つの形で保存するファイルシステムでは、改名は役に立たない。もう一方の名前が既存のファイルの名前なら、エラーは `--format sql` でそのテーブルを書き出すよう告げる。SQL ファイルの名前には意味がないからである。そこでは行のないテーブルをファイルで宣言できないことも告げる。既存のディレクトリの名前なら、テーブルの新しいファイルはどちらの形式でもそのディレクトリに入る。そのため、エラーはどの形式も役に立たないと告げ、名前を書いたとおりに保つファイルシステムのディレクトリに書き出すよう告げる。
- 新しいファイルのパスは、スキーマとテーブルの名前をバイトごとにそのまま持つ。分解した形（NFD）の名前も同じであり、名前を書いたとおりに保つファイルシステムでは、計画はそのファイルをそのテーブルとして読み戻す。データベースとは別の形で名前を保存するファイルシステム（すべての名前を分解して保存するものなど）では、計画が別のテーブルとして読む CSV ファイルになってしまう。そこで書き出しは、まずすべてのテーブルの一時ファイルを作り、どのテーブルの行も書く前に、各ディレクトリが一覧に示す名前を1回ずつ読む。対象は、ASCII にない文字を含む新しい CSV ファイルのパスである。そうした名前があれば、止まって何も書かない。SQL ファイルの名前はテーブルを名指さないので、エラーは `--format sql` でそのテーブルを書き出すよう告げる。行のないテーブルは、そうしたファイルシステムではファイルで宣言できない。

  ```text
  kortopi: table shop.ガス cannot get a CSV file of its own here: the file system stores the name of data/shop/ガス.csv in another Unicode normalization form, as "data/shop/カ\u3099ス.csv", so a plan would read the file as table shop."カ\u3099ス", another table: export the table with --format sql, whose INSERT statements name the table; a table without rows cannot be declared in a file on this file system, since a SQL file without INSERT statements declares nothing
  kortopi: no file was written
  ```

- 名前がパスの区切り・コロン・制御文字を含むか、空白かドットで終わるスキーマやテーブルは、自分のファイルを持てない。別の名前の SQL ファイルで宣言し、そのファイルを `--overwrite` で書き出し直す。
- 名前にドットを含むテーブルは、この版では宣言できない（[宣言のファイル](declaration.ja.md#データのディレクトリ)）。
- 書き出しがディレクトリを要する場所にファイルがあれば、書く段階でエラーとなる。

  ```text
  kortopi: create the directory of data/facility/rooms.csv: data/facility is not a directory
  kortopi: no file was written
  ```

- 新しいファイルとディレクトリのモードは、利用者が作るほかのファイルと同じく、その umask で決まる。

### 行と列

新しいファイルには、生成列と `kortopi.toml` の `on_insert` が挙げる列を除くテーブルのすべての列を、テーブルの列の順に書く。
行は、テーブルの照合キーで並べる。`kortopi.toml` の `key` か、なければ主キーである。
照合順序を持つ列は照合順序 `"C"`、つまりバイトの順で並べるので、`B` は `a` より前に来る。ほかの列は、その型の順序で並べる。そのため、同じ行を2回書き出せば、どのサーバーでも同じファイルになる。
順序のない型の列は、そのテキストで並べる。
この順序は、計画が行を示す順序と違うことがある。計画は、列の照合順序で並べるからである。

### CSV

CSV ファイルは、PostgreSQL 自身が、見出しの行の付いた CSV 形式の `COPY` で書く。そのため、NULL と空文字列は、計画が読むとおりに区別される（[宣言のファイル](declaration.ja.md#null-と空文字列)）。

```csv
ID,Name,it's,order
1,one,"x,y",1
2,,"",
3,"line
break","""q""",3
```

行のないテーブルのファイルは、見出しの行だけになる。それがテーブルとその列を宣言する。
改行を含む名前の列は、見出しの行に書けない。そうしたテーブルは SQL で書き出す。

```text
kortopi: table s.rooms: column "two\nlines" has a line break in its name, which the header of a CSV file cannot hold: export the table as SQL
```

### SQL

SQL ファイルは、行ごとに `INSERT` を1つ持つ。名前はすべて二重引用符で囲み、値はどれも文字列リテラルにする。PostgreSQL は、それを列の型で読む。

```sql
INSERT INTO "Mixed"."Case Table" ("ID", "Name", "it's", "order") VALUES ('1', 'one', 'x,y', '1');
INSERT INTO "Mixed"."Case Table" ("ID", "Name", "it's", "order") VALUES ('2', NULL, '', NULL);
INSERT INTO "Mixed"."Case Table" ("ID", "Name", "it's", "order") VALUES ('3', E'line\nbreak', '"q"', '3');
```

- `GENERATED ALWAYS` の識別列があれば、`OVERRIDING SYSTEM VALUE` を付け、行がその値を保てるようにする。
- リテラルは、SQL として出力した計画と同じ決まりに従う（[スクリプトの値](plan.ja.md#スクリプトの値)）。バックスラッシュや制御文字を含むテキストは、エスケープ文字列 `E'...'` になる。
- 行のないテーブルは、SQL では書き出せない。`INSERT` のない SQL ファイルは、何も宣言しないからである。CSV で書き出す。SQL ファイルがすでに宣言しているテーブルなら、先にそのファイルを除く。

  ```text
  kortopi: data/seed.sql: table s.rooms has no rows, and a SQL file without INSERT statements declares nothing: declare the table in a CSV file, whose header declares a table without rows: remove this file, and export the table with --format csv
  ```

どちらの形式も、値は計画が固定する設定で書く（[値の比べ方](comparison.ja.md#セッションの設定)）。`timestamptz` はオフセット付きの UTC、日付は `YYYY-MM-DD`、`bytea` は16進である。
計画は、同じ設定でそれを読み戻す。
正しい UTF-8 でない値は、どちらの形式でもエラーである。そうした値は符号化方式 `SQL_ASCII` のデータベースなら持てるが、ファイルは UTF-8 だからである。

```text
kortopi: export table app.t into data/app/t.csv: table app.t holds a value that is not valid UTF-8, which the encoding of the database allows (invalid byte sequence for encoding "UTF8": 0xff): the files that kortopi writes are UTF-8, so correct the value in the database
kortopi: no file was written
```

## セッションに要るもの

書き出しは読むだけであり、データベースに何も作らない。一時テーブルも作らない。

- `REPEATABLE READ` かつ `READ ONLY` の1つのトランザクションで動く。そのため、どのテーブルも1つのスナップショットから読む。トランザクションは最後にロールバックする。
- 計画と同じ設定を固定する。
- ふつうのテーブルは計画と同じく `ONLY` を付けて読み、パーティションテーブルは全体を読む。
- 自分のロックは取らない。読むたびに、テーブルを読むどの文も取るロックを取り、書き出しが終わるまで持つ（[実行中のスキーマの変更](plan.ja.md#実行中のスキーマの変更)）。

ロールには、各テーブルのスキーマに対する `USAGE` と、書く列と行を並べる列に対する `SELECT` が要る。
`TEMPORARY` も書き込みのできるセッションも要らない。そのため、書き出しは読み取り専用のトランザクションでも、スタンバイでも動く（[スタンバイからの書き出し](#スタンバイからの書き出し)）。

```sql
GRANT USAGE ON SCHEMA facility TO reader;
GRANT SELECT ON facility.room_types, facility.rooms TO reader;
```

権限の不足と行単位セキュリティは、計画と同じくエラーである。「a plan」のかわりに「an export」と示す。

```text
kortopi: an export needs USAGE on schema "facility" and SELECT on table facility.room_types, and the role "reader" lacks USAGE on the schema: grant the role USAGE on the schema and SELECT on the table, or leave the tables of the schema out of the export
kortopi: an export needs SELECT on table facility.room_types, and the role "reader" may not read its column "capacity": grant the role SELECT on the table
kortopi: table facility.room_types has row-level security, so the role "reader" sees only the rows that its policies allow, and an export would leave the others out: export as a role with BYPASSRLS, or as the owner of the table if the table does not force row-level security
```

### スタンバイからの書き出し

書き出しは、接続したサーバーが持つ行を、トランザクションのスナップショットの時点で書く。そのサーバーについては、どのサーバーを読んだかも、スタンバイがプライマリからどれだけ遅れていたかも、何も出力しない。
スタンバイが持つのは、プライマリの変更を再生したところまでの行である。そのため、遅れているスタンバイからの書き出しは、それより前の時点の行を書き、終了コード 0 で終わる。
PostgreSQL 18.7 とそのストリーミングのスタンバイに対する試験で、スタンバイの再生を止め、プライマリで `shipped` のラベルを変えた。スタンバイからの書き出しは古いラベルを書いた。その宣言によるプライマリの計画は、変更を元へ戻す計画だった。

```text
$ kortopi export --dir data --overwrite --table catalog.order_statuses   # from the standby
wrote data/catalog/order_statuses.csv (2 rows)
Exported 1 table with 2 rows.
$ kortopi plan --dir data   # against the primary
catalog.order_statuses (upsert, key: code)
  ~ code=shipped  label: "Handed to the carrier" -> Shipped
  0 to insert, 1 to update

Plan: 0 to insert, 1 to update, 0 to delete in 1 table.
```

宣言はプライマリから書き出し直す（[宣言したテーブルを書き出し直す](#宣言したテーブルを書き出し直す)）。ホストの一覧では、`PGTARGETSESSIONATTRS=read-write` がプライマリを残す（[kortopi plan](plan.ja.md#接続の設定)）。

プライマリの変更の再生は、スタンバイでの書き出しの読み込みと競合することがある。書き出しが読むテーブルに、プライマリが `ACCESS EXCLUSIVE` のロックを取ったときがそうである。
再生は最長で `max_standby_streaming_delay`（既定は 30 秒）だけ書き出しを待ち、そのあとスタンバイは読み込みか、書き出しのセッションを終わらせる。
同じ試験でこの設定を `1s` にすると、書き出しは失敗し、ファイルを書かず、もう一度実行できた。

```text
kortopi: export table bulk.many into data/bulk/many.csv: read the rows of table bulk.many: FATAL: terminating connection due to conflict with recovery (SQLSTATE 40001)
kortopi: no file was written
```

再生がスタンバイでの読み込みと競合するプライマリの変更のほかの種類と、それに関わるスタンバイの設定は、PostgreSQL のホットスタンバイの文書にある。
書き出しの最後の読み込みのあと、ロールバックの前にスタンバイがセッションを終わらせると、ファイルは書かれたまま残り、書き出しは終了コード 1 で終わる（[出力とエラー](#出力とエラー)）。

## 出力とエラー

標準出力に書ける限り、そこにはファイルごとの1行と要約を出す。
注記とエラーは、`note: <message>` と `kortopi: <message>` として標準エラー出力に出す。
実行を開く手順がデータベースから 5 秒の間答えを得ないときの行もそこに出る。この行は `kortopi:` で始まり、エラーではない（[kortopi plan](plan.ja.md#データベースの待ちとpostgresql-から来なかったエラー)）。
標準エラー出力に書けない行は失われ、書き出しは続く。主キーのないテーブルのように注記を書けない書き出しも、ファイルと標準出力の行を書き、注記を書けた場合と同じく終わる。ほかに何も失敗しなければ、終了コードは 0 である。
ファイルが宣言するテーブルは、`--format` の指定にかかわらず、そのファイルの形式で書く。その注記が失われると、それを示すものは、標準出力の行にあるファイルの名前になる。

kortopi は次の順に進み、最後の手順の前までがすべて通るまで、どのファイルも所定の場所へ移さない。

1. フラグ・`kortopi.toml`・データのディレクトリのファイルを、データベースへ接続する前に読む。
2. 接続して指定されたテーブルを探し、テーブルごとに検査する。存在して宣言できること・そのファイル・その列・そのキーである。すべてのテーブルの誤りは、まとめて報告する。
3. 各テーブルの行を、そのファイルのそばの一時ファイルに書く。一時ファイルの名前はドットで始まるので、計画が読むことはない。SQL ファイルを得る行のないテーブルは、ここでエラーになる。
4. すべてのテーブルを書き終えたら、一時ファイルを1つずつ所定の場所へ移す。

手順 4 より前の失敗では、データのディレクトリは元のままである。
割り込みがなければ、手順 1 か 2 の誤りでは、書き出しは何も作らないうちに、そのエラーだけを出して終わる。
手順 3 の失敗では、一時ファイルと、書き出しが作ったディレクトリを消し、最後の行は `kortopi: no file was written` になる。
トランザクションが開いたまま、セッションが終わったと PostgreSQL が言う前に接続が閉じたときは、`kortopi: no file was written` の前の行が伝える。書き出しのセッションがまだサーバーで動いているかもしれないことと、その終わらせ方である（[kortopi apply](apply.ja.md#サーバーでまだ動いているかもしれないセッション)）。
手順 2 で、テーブルを見つけている間にそう閉じたときは、その行がエラーのあとに来て、最後の行になる。
一部のファイルが置き換わったまま残りうるのは、手順 4 での失敗だけである。そのときは、エラーが所定の場所にあるファイルを示す。
新しいファイルはその名前へリンクするので、書き出しの間にその場所へ現れたファイルは置き換えない。

```text
kortopi: data/facility/types.csv: a file appeared there while the export ran, and an export replaces only the file that declares a table: move the file, and export again
kortopi: these files were written before the error, and they stay as written: data/facility/room_types.csv, data/facility/rooms.csv
```

標準出力は、ファイルが所定の場所へ移るたびに、そのファイルの行を受け取る。
満杯のデバイスのように標準出力への書き込みが失敗したときは、書き出しは標準出力にもう何も書かず（失敗した行は途中で切れたまま残ることがある）、それでもほかのファイルを所定の場所へ移す。1回の書き出しのファイルはすべて1つのスナップショットで読み、すべてがそろってはじめて同じ時点の行を表すからである。
そのあと書き出しは、終了コード 1 と書き込みのエラーで終わり、最後の行がすべてのファイルを挙げる。

```text
kortopi: write the lines of the export to standard output: no space left on device: the export wrote every file all the same
kortopi: these files were written, and they stay as written: data/app/a.csv, data/app/b.csv
```

そのあとに移動が失敗したときは、ほかの移動の失敗と同じく、移動はそこで止まる。書き込みのエラーは `the export went on moving its files` で終わり、移動のエラーがそのあとに続く。最後の行は、所定の場所にあるファイルを挙げる。
`kortopi export ... | true` のように読み手が終わったパイプも、そうした書き込みに当たる。そのエラーは、Linux と macOS では `broken pipe` であり、Windows ではシステムの言葉である。書き出しはそれでもすべてのファイルを所定の場所へ移し、終了コード 1 で終わる。最後には、前と同じ2行を出す。

```text
kortopi: write the lines of the export to standard output: broken pipe: the export wrote every file all the same
kortopi: these files were written, and they stay as written: data/app/a.csv, data/app/b.csv
```

読み手が終わる前にパイプが受け取った行はエラーなしに書ける。失敗するのは、読み手が終わったあとに来た行と、そのときまでにパイプが受け取りきれていない行だけである。
`2>&1` のように標準エラー出力の読み手もいなくなると、そこへの行は失われる。ファイルと終了コードは変わらない。書き出しはすべてのファイルを所定の場所へ移し、終了コード 1 で終わる。
読み取りで失敗したときのように、どのファイルも書く前に失敗した書き出しも終了コード 1 で終わり、そのエラーも失われる。そのため、どのファイルを書いたかを伝えるのはデータのディレクトリだけである。

最後の読み込みのあと、書き出しがロールバックする前にサーバーがセッションを終わらせることがある。書き出しがファイルを書いている間に `idle_in_transaction_session_timeout` が終わらせる場合などである。そのとき、どのファイルも所定の場所へ移ったうえで、書き出しは終了コード 1 と、ロールバックのエラーだけを出して終わる。そのエラーは、どのファイルも示さない。

```text
wrote data/bulk/many.csv (2000000 rows)
Exported 1 table with 2000000 rows.
kortopi: roll back the transaction of the export: FATAL: terminating connection due to idle-in-transaction timeout (SQLSTATE 25P03)
```

ファイルは、そのとき書き出しがスナップショットで読んだものを持つ。どの読み込みも終わっていたからである。

書き出しを止めるには Ctrl-C を押すか、SIGTERM を送る。
kortopi は、計画と同じく、動いている文のキャンセルをサーバーに求める（[kortopi plan](plan.ja.md#セッションに要るもの)）。
そのとき、エラーは `kortopi: interrupted: the export was stopped` で始まり、最後の行は `kortopi: no file was written` になる。割り込みが書き出しを止めるのは手順 4 より前だけであり、そのときどのファイルも所定の場所にないからである。
割り込みは手順 4 を止めない。そのため、手順 4 やそのあとでの失敗にはこの行が付かない。
2つの行の間には、書き出しを止めたエラーが来る。ただし、割り込みのあと kortopi が文を送らなかったことだけを伝えるエラーは来ない。
たとえば、キャンセルが終わらせた文のエラーが来て、書き出しが止まった場所を伝える。

```text
kortopi: interrupted: the export was stopped
kortopi: export table m.status into data/m/status.csv: read the rows of table m.status: ERROR: canceling statement due to user request (SQLSTATE 57014)
kortopi: no file was written
```

代わりに、書き出しの見つけた `kortopi.toml`・データのディレクトリのファイル・テーブルの誤りが来ることもある。kortopi が接続を開く途中で割り込みが来たときは、接続のエラーが来る。
キャンセルが終わらせる書き出しの文が動いていなかったときは、kortopi は書き出しの文をそれ以上送らず、送らなかった文のエラーを省く。
たとえば、kortopi からサーバーへの2つの要求の間に割り込みが来たときである。キャンセルのサーバーへ届く前に、動いていた文が終わったときも同じである。そのときは、2つの行が間に何も挟まずに続くことがある。
それでも、閉じる処理はトランザクションをロールバックする。
セッションが終わったという応答が5秒以内にサーバーからないときは、最後の行の前に、もう1つ行が出る。その行は、文がまだ動いているかもしれないことと、それを `pg_stat_activity` で見つけて終わらせる方法を伝える（[kortopi apply](apply.ja.md#apply-に割り込む)）。

kortopi が自身の不具合でクラッシュすると、書き出しは後片付けをせずに止まる。エラーは `kortopi: internal error:` で始まり、不具合の報告のために、クラッシュのスタックがそのあとに続く。最後の行は、書き出しが残したかもしれないものを伝える。

```text
kortopi: the export was stopped: it may have written files of the tables, and left temporary files, whose names start with a dot and end with .tmp, in the data directory: remove the temporary files, and export again
```

標準出力は、クラッシュの前に所定の場所にあったファイルを示す。書き出しのゴルーチンではないゴルーチンのクラッシュでは、プロセスが終わるまでの間に、書き出しがもう1つのファイルを所定の場所へ移し、その名前を出さないことがある。そのため、宣言のファイルが、標準出力の示さないテーブルの新しい書き出しを含むことがある。

kortopi が報告できないクラッシュは、Go のランタイムの報告だけを出し、書き出しを Linux と macOS では 134 で終える。Windows、kortopi が始まる前、そしてそうしたクラッシュのために kortopi がする準備をシステムが拒む場合は 2 で終える（[スクリプトから kortopi を実行する](automation.ja.md#kortopi-のクラッシュ)）。

| 終了コード | 意味 |
|---|---|
| 0 | すべてのファイルを書いた。 |
| 1 | 書き出しが失敗した。フラグの誤り、ファイルや設定の誤り、データベースのエラー、書けない標準出力、割り込み、kortopi が報告するクラッシュを含む。エラーは、書いたファイルを示す。ただし、クラッシュのときは、それを標準出力に任せ、1つのファイルの名前が出ないことがある。 |

### よくあるエラー

例は kortopi のテストから取っているので、テーブルの名前はまちまちである。

存在しないテーブルやスキーマ。

```text
kortopi: table facility.room does not exist: correct the name, or apply the schema first
kortopi: schema "nowhere" does not exist in database "app"
kortopi: schema "nothing" has no table whose rows can be declared: name another schema, or tables with --table
```

データベースのテーブルと空白か大小だけが違う名前のテーブル。

```text
kortopi: table facility.Rooms does not exist, but table facility.rooms does, whose name differs only in white space or case: write the name as the database has it
```

データベースのものと Unicode の正規化形式だけが違う名前のテーブルやスキーマ。2つは同じに表示されるので、NFC でない名前はエスケープ付きで示す（[宣言のファイル](declaration.ja.md#unicode-の形の違う名前)）。

```text
kortopi: table shop."カ\u3099ス" does not exist, but table shop.ガス does, whose name differs only in its Unicode normalization form (NFD in --table, NFC in the database): write the name as the database has it
kortopi: schema "テ\u3099ータ" does not exist in database "app", but schema "データ" does, whose name differs only in its Unicode normalization form (NFD in --schema, NFC in the database): name the schema as the database has it
```

パーティションを、そのパーティションテーブルと一緒に指定したもの。宣言はその行を二重に持ってしまう。

```text
kortopi: table facility.events_2026 is a partition of table facility.events, and the export names both: the rows of a partition are rows of its partitioned table too, so a declaration of both would hold these rows twice: export only one of the two tables
```

データのディレクトリがすでにパーティションテーブルを宣言しているパーティションも、同じである。`--table` で、または `--schema` を通じて指定したパーティションテーブルのパーティションを、データのディレクトリがすでに宣言している場合も、同じである。

デタッチ待ちのパーティションを持つパーティションテーブル。`DETACH PARTITION ... CONCURRENTLY` が終わらなかったときにこのパーティションが残り、PostgreSQL はそれをテーブルから外す（[実行中のスキーマの変更](plan.ja.md#実行中のスキーマの変更)）。

```text
kortopi: export table app.regions into data/app/regions.csv: partition app.regions_us of table app.regions is pending detach: a DETACH PARTITION ... CONCURRENTLY was cancelled or failed, or has not finished yet, and PostgreSQL leaves the rows of the partition out of table app.regions, while the catalogs still hold it as a partition: nothing was changed: finish the detach with ALTER TABLE "app"."regions" DETACH PARTITION "app"."regions_us" FINALIZE, unless it still runs, and run the export again
kortopi: no file was written
```

テーブルでないリレーション。

```text
kortopi: geo.city_names is a view, not a table: kortopi declares the rows of tables only, so it cannot be exported
```

テーブルにない列を指す `kortopi.toml` のキー。

```text
kortopi: data/kortopi.toml: key of table billing.plans names column "kode", which the table does not have: correct the key
```

`kortopi.toml` の `on_insert` が挙げる照合キーの列。新しいファイルにはその列がなくなり、計画はそこで止まる。

```text
kortopi: data/kortopi.toml: on_insert of table facility.rooms gives a value to column "name", which is a column of the match key: each declared row holds its key, so the key cannot come from on_insert: remove the column from on_insert
```

SQL で書き出そうとした、行のないテーブル。

```text
kortopi: table misc.tags has no rows, and a SQL file without INSERT statements declares nothing: export it with --format csv, whose header declares a table without rows
```

ファイルシステムによっては1つのファイルになる、2つのテーブル。

```text
kortopi: tables App.t and app.t would be written to data/App/t.csv and data/app/t.csv, which are one file on a file system that ignores case or the form of Unicode characters: export them into two directories, or rename one of them
```

ファイルシステムによってはファイルが1つのディレクトリに入る、2つのテーブル。

```text
kortopi: tables Foo.a and foo.b would be written to data/Foo/a.csv and data/foo/b.csv, whose directories data/Foo and data/foo are one directory on a file system that ignores case or the form of Unicode characters: export them into two data directories, or rename one of them
```

ファイルの名前になれない名前。

```text
kortopi: table "a/b"."t" cannot get a file of its own: the name of its schema holds a path separator, which a file name cannot: declare the table in a SQL file of another name, with one INSERT of the table that names the columns to declare, and export the table with --overwrite to write its rows into that file, or rename the schema
```

形の誤ったフラグ。

```text
kortopi: invalid value for flag --table: write the table as <schema>.<table>, with one dot
kortopi: invalid value for flag --format: give csv or sql
```

この振る舞いの理由は、[ADR-0021](../adr/ADR-0021-cli-with-subcommands.ja.md)・[ADR-0028](../adr/ADR-0028-export-named-tables-into-a-file-each.ja.md)・[ADR-0043](../adr/ADR-0043-cancel-the-statement-of-an-interrupted-run-and-give-up-a-commit-only-on-a-second-interrupt.ja.md)・[ADR-0044](../adr/ADR-0044-set-the-lock-timeout-of-a-run-with-a-flag-local-to-each-transaction.ja.md)・[ADR-0068](../adr/ADR-0068-report-a-crash-with-status-1-and-its-outcome-and-end-the-others-with-sigabrt-and-no-core-file.ja.md)・[ADR-0076](../adr/ADR-0076-move-every-file-of-an-export-into-place-after-a-failed-write-to-standard-output.ja.md)・[ADR-0077](../adr/ADR-0077-leave-out-a-statement-not-sent-after-an-interrupt-and-end-an-interrupted-export-with-its-outcome.ja.md)・[ADR-0079](../adr/ADR-0079-fail-a-run-on-a-failed-write-to-standard-output-and-never-on-one-to-standard-error.ja.md) にある。

<!-- i18n-source: export.md sha256:6cf5c71221999f23b1ab6e75026c4942e8781db9ecb97f98d35793815a3ee0c7 -->
