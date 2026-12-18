# kortopi のメッセージを書く

kortopi は、エラーを `kortopi: <message>`、注記を `note: <message>` として、標準エラー出力に1行ずつ出す。
ただし、いくつかのエラーは複数の行からなり、どの行にも `kortopi:` が付く。
接続の失敗は、データベースとユーザーを挙げる行と、接続の試みごとに字下げした行からなる。
apply の数の検査のエラーとコミット前の検査のエラーは、テーブルごとの行と、原因と手順を述べる最後の行からなる。
このガイドは、そうしたメッセージの形を定める。どのコマンドのメッセージも同じように読めるようにするためである。
対象はエラーと注記であり、計画の行ではない。計画の行の形は [kortopi plan](../reference/plan.ja.md#出力の読み方) が示す。
メッセージは英語だけで書く（ADR-0003）。

## 形

メッセージは、何がおかしいかから何をすればよいかへ進む。部分と部分の間は、コロンと空白で区切る。

```text
kortopi: <where>: <what is wrong>: <why, when it helps>: <what to do>
```

- `<where>` は、ファイルと、分かるならその行番号か、テーブルである。`data/facility/rooms.csv:3` や `table facility.rooms` のように書く。
- `<what is wrong>` は、kortopi が見つけたことを述べる。利用者がそれを探し当てられるように、名前と値を添える。ファイルが書いたとおりの列名を引用符で囲んだもの、テーブル、行のキーなどである。
- `<why>` は、ほかの部分から理由が明らかでないときだけ置く。
- `<what to do>` は、利用者がファイル・フラグ・スキーマを今のまま使ってとれる手順である。2つの手順は、1つの部分の中で「or」か「and」でつなぐ。

部分の間にはコロンを使い、セミコロンは使わない。
セミコロンを使うと1つのメッセージが2つの文になり、どの部分が助言なのか読み手に分からなくなる。
1つの部分の中の節は、「because」や「so」のような接続詞とコンマでつなぐ。

```text
kortopi: data/seed.sql:2: the table name room_types has no schema: write it with its schema, as <schema>.room_types
kortopi: flag --max-delete needs --allow-delete, or a table that allow_unplanned_changes of data/kortopi.toml names, without either of which the limit has no effect: an apply without --allow-delete deletes no row of its plan, and counts against the limit only the deletions beyond the plan in the tables of the setting: add --allow-delete, or remove --max-delete
```

順に試す2つの手順の助言だけは、セミコロンを使う。2つ目の手順が1つ目で解決しないときのものなら、それを1つ目のあとに `; if it stops again,` で続け、最後の部分の中に置く（ADR-0083）。
セミコロンはほかのどこにも置かない。

```text
kortopi: update table app.categories: null value in column "parent_code" of relation "categories" violates not-null constraint (detail: Failing row contains (2, novels, null).): the update wrote NULL into column "parent_code" of table app.categories, which does not allow it, through ON UPDATE SET NULL of foreign key "categories_parent_code_fkey" of the table to itself, in a row that references a row to update, or through a trigger of the update: change or remove the rows that reference the rows to update first, or declare those rows with the values that they reference; if it stops again, find the trigger among those that the plan names, and change it
```

## そのほかの決まり

- メッセージは、パスワードを含みうる値を繰り返さない。フラグの値・引数・接続文字列・ドライバーが読めない libpq の環境変数の値である。代わりに、そのフラグや環境変数の名前を示す（ADR-0024）。
- フラグの名前は、ヘルプと同じく2つのダッシュで書く。`--schema` である。
- PostgreSQL のエラーは、そのメッセージ・詳細・ヒントを `(detail: ...)` と `(hint: ...)` の形で保ち、kortopi は自分の部分をそのあとに足す。PostgreSQL のヒントを kortopi が自分のヒントに代えるのは、別の `DateStyle` のように、kortopi が拒む手順をそのヒントが挙げるときだけである（ADR-0083）。apply の文のように kortopi が原因を知っているときは、その部分を `: <what to do>` とする。原因を確かには言えない PostgreSQL のエラーに足すときは、`(hint: ...)` とする。見出しの行より多くのフィールドを持つ CSV ファイルの行や、まだない型へのキャストがその例である。
- テストが固定しているメッセージを変えるときは、そのテストと、それを引用する `docs/reference/` の説明も一緒に変える。

<!-- i18n-source: messages.md sha256:f6e2757c7fe67b1f6b84b15686d3f78d02aa635cf9aea92e3d61ffcf0aeeda3e -->
