# kortopi plan

`kortopi plan` は、宣言を読んでデータベースと比べ、テーブルごとに増える行・変わる行・減る行を出力する。
計画は、データベースのどのテーブルも変えない。

読むファイルは[宣言のファイル](declaration.ja.md)に、2つの値が等しいかの決め方は[値の比べ方](comparison.ja.md)にある。

## 使い方

`kortopi help plan` は、次のヘルプを出力する。

```text
usage: kortopi plan [flags]

Show how the database differs from the declaration: the rows that each
table would gain, change, and lose. A plan changes no table of the
database.

flags:
  --dir <path>      the data directory, which holds the declaration and
                    kortopi.toml (default: the current directory)
  --schema <name>   plan only the tables of this schema; repeat the flag for
                    more schemas
  --format <name>   text (the default), or sql: print the plan as SQL
                    statements that run as they are
  --exit-code       exit with status 2 when the plan is not empty
  --no-pending      fail on a table or a column that the database lacks,
                    instead of showing it as waiting for the schema change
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
  0   the plan was made (with --exit-code: there is nothing to apply)
  1   the plan failed
  2   with --exit-code only: the plan is not empty
```

`--schema` は、計画を、指定したスキーマの宣言したテーブルに絞る。
テーブルを1つも宣言していないスキーマを指定するとエラーになる。そのため、綴りを誤った名前で計画が空に絞られることはない。
`kortopi.toml` の設定は、`--schema` が外したスキーマのものも含め、宣言したすべてのテーブルと照らし合わせる。
計画をテーブルごとに絞ることはできない。`--table` は `kortopi export` のフラグであり、計画はそれを拒んで `--schema` を使うよう告げる。

`--format sql` は、計画をテキストのかわりに SQL の文として出力する（[計画を SQL として出力する](#計画を-sql-として出力する)）。

`--no-pending` は、データベースにない宣言済みのテーブルと列をすべてエラーにする。スキーマをすでに適用した実行のためのフラグである（[スキーマの変更を待つテーブルと列](#スキーマの変更を待つテーブルと列)）。

`--lock-timeout` は、ほかのセッションが持つロックを待つ時間に上限を設ける（[ロックを待つとき](#ロックを待つとき)）。

`kortopi plan --help` と `kortopi plan -h` も、同じヘルプを標準出力に出す。

kortopi はフラグ以外の引数を取らない。データのディレクトリは `--dir data` のように書く。

## データベースへの接続

接続先は、`psql` と同じ libpq の環境変数から決める。パスワードファイル（`~/.pgpass` か、`PGPASSFILE` が指すファイル）とサービスファイル（`PGSERVICE`）も読む。
フラグ `--host`・`--port`・`--user`・`--dbname` は、環境変数より優先する。

```sh
export PGHOST=db.example.test PGUSER=planner PGDATABASE=app
kortopi plan --dir data
```

パスワードのフラグはない。プロセスの引数にパスワードを出さないためである。
パスワードは、`PGPASSWORD`・パスワードファイル・サービスファイルのどれかで渡す。

kortopi には、データベースの名前が要る。`psql` と違い、ユーザーの名前をデータベースの名前として使わない（[ADR-0032](../adr/ADR-0032-require-the-name-of-the-database.ja.md)）。`--dbname`・`PGDATABASE`・サービスの `dbname` のどれもなければ、接続する前に止まる。

```text
kortopi: the name of the database is missing: give it with --dbname or in PGDATABASE, or as dbname in the service that PGSERVICE names
```

`--host`・`--user`・`--dbname` と、環境変数 `PGHOST`・`PGUSER`・`PGDATABASE` は、接続文字列ではなく名前を受け取る。`://` か `=` を含む値はエラーである。
そうした値はパスワードを含みうる。しかも libpq はそれを名前として読み、接続に失敗したときのエラーで繰り返してしまう。
エラーは、その値を繰り返さない。

```text
kortopi: invalid value for flag --dbname: it takes only the name of the database, not a connection string: give the other settings in the environment variables of libpq, such as PGHOST and PGPASSWORD
kortopi: the database of the connection looks like a connection string, which may hold a password: give only the name of the database, in PGDATABASE or --dbname, and the other settings in their own environment variables of libpq
```

フラグのエラーは、どれも入力された値を繰り返さない。

ドライバーが読めない環境変数は、その名前を示し、値は繰り返さない。

```text
kortopi: read the connection settings: the port is not a number from 1 to 65535: correct PGPORT, or the port of the service that PGSERVICE names
kortopi: read the connection settings: the SSL mode is not one that libpq knows: set PGSSLMODE, or sslmode in the service that PGSERVICE names, to disable, allow, prefer, require, verify-ca, or verify-full
```

接続に失敗すると、計画は1つのエラーを出して止まる。エラーは、データベースとユーザーを挙げる行と、接続の試みごとにドライバーが示す原因を字下げして書いた行からなる。

```text
kortopi: cannot connect to database "app" as user "app":
kortopi:   127.0.0.1:5432 (127.0.0.1): failed SASL auth: FATAL: password authentication failed for user "app" (SQLSTATE 28P01)
```

- ドライバーは、各ホストのアドレスごとに接続を試みる。既定の `sslmode` である `prefer` では、まず TLS で試み、次に TLS なしで試みる。設定が TLS なしの試みを許すときは、同じホストへのあとの試みが別の理由で失敗していれば、TLS の拒否は示さない。原因はその試みが示すからである。`sslmode` が `require` なら、TLS の拒否はすべて示す。前の試みと同じことを述べる試みも示さない。
- サーバーがパスワードを拒んだとき、`PGPASSWORD`・パスワードファイル・サービスのどれでもパスワードを渡していなければ、その試みの行の終わりに `: no password was given: ...` を足す。続きは、パスワードを `PGPASSWORD` かパスワードファイル（`~/.pgpass` か `PGPASSFILE` が指すファイル）で渡すよう告げる。サーバーはパスワードがないときも誤っているときも同じに答える。そのため、この追記がなければ、パスワードは渡されたが誤っているか、そのユーザーがそれでログインできない。
- 接続のタイムアウトが終わらせた試みは、そう伝える。そうした試みのエラーは、過ぎた試みの期限を表す `context deadline exceeded` で終わる。その時間と、それを与えた設定と、確かめることも挙げる。別の種類のタイムアウトは、ドライバーのエラー以上のことを伝えない。応答のない TCP の接続をシステムがあきらめたときなどである。
  サービスがなければ、その設定は `PGCONNECT_TIMEOUT` である。`PGSERVICE` の挙げるサービスがあれば、サービスは環境に勝つので、その設定はサービスの `connect_timeout` になる。`PGCONNECT_TIMEOUT` が同じ時間を持つときは、そのどちらかとして両方を挙げる。
  サーバーに届かなかった試み（`dial error`）は、サーバー・ホストとポート・ネットワークを確かめるよう伝える。

  ```text
  kortopi: cannot connect to database "app" as user "planner":
  kortopi:   192.0.2.1:5432 (192.0.2.1): dial error: timeout: context deadline exceeded: the attempt to reach the server did not end within 3s, the time that PGCONNECT_TIMEOUT allows: check that the server runs at this host and port, and that the network lets kortopi reach it, or allow more time with PGCONNECT_TIMEOUT
  ```

  サーバーに届いたがセッションの始まらなかった試みは、代わりに次の文面を伝える。`failed to receive message` で終わる試みなどである。

  ```text
  a connection was made, but the server did not finish the start of the session within 3s, the time that PGCONNECT_TIMEOUT allows: check that this host and port are those of the server, that the server, or a connection pooler in front of it, is not too busy to take a new connection, and that its authentication answers, or allow more time with PGCONNECT_TIMEOUT
  ```

  試みは自分の時間を得る。ただし、すぐ前の試みと同じアドレスへ行く試みは、その時間を分け合う。既定の `sslmode` である `prefer` では、アドレスが1つのホストへの TLS の試みに続く、TLS なしの試みがそうである。アドレスがいくつもあるホストでは、ドライバーは各アドレスを TLS で試み、次に TLS なしで試み、どの試みも時間をすべて得る。
  接続を受けて答えないサーバーなどで試みが分け合う時間を使い切ると、続く試みはすぐに失敗し、その行は代わりにそう伝える。

  ```text
  the attempts to this address share the 3s that PGCONNECT_TIMEOUT allows, and an earlier attempt to this address used them up, so this one had no time left
  ```

### 接続の設定

ホスト・ポート・ユーザー・データベース・パスワードのほかに、kortopi は次の libpq の環境変数を受け付ける。読むのは kortopi のドライバーである。ただし、TLS の設定には kortopi が自分で読むものがある（[サーバーの検証](#サーバーの検証)）。

| 変数 | 用途 |
|---|---|
| `PGPASSFILE` | パスワードファイル。既定は `~/.pgpass` で、ホスト・ポート・データベース・ユーザーごとに1行を持つ。 |
| `PGSERVICE`、`PGSERVICEFILE` | サービスファイルのサービス。サービスファイルの既定は `~/.pg_service.conf` で、Windows では利用者のアプリケーションデータのディレクトリの `postgresql\.pg_service.conf` である。サービスは接続のすべての設定を持てる（[サーバーの検証](#サーバーの検証)）。 |
| `PGSSLMODE` | `disable`・`allow`・`prefer`（既定）・`require`・`verify-ca`・`verify-full` のどれか（[サーバーの検証](#サーバーの検証)）。 |
| `PGSSLROOTCERT` | ルート証明書のファイル。サーバーの証明書に署名しているべき認証局の証明書で、既定は `~/.postgresql/root.crt`、Windows では利用者のアプリケーションデータのディレクトリの `postgresql\root.crt` である。`system` は、その代わりにシステムの認証局を信頼する。これは `verify-full` とだけ組み合わせられる。libpq と同じく、`verify-ca` と `verify-full` にはルート証明書のファイルが要る。 |
| `PGSSLCERT`、`PGSSLKEY` | クライアントの証明書と鍵。 |
| `PGSSLCRL`、`PGSSLCRLDIR` | 証明書失効リスト。kortopi はこれを確かめられず、ルート証明書のファイルがあるときは代わりに止まる。存在しないリストでも止まる。 |
| `PGSSLMINPROTOCOLVERSION`、`PGSSLMAXPROTOCOLVERSION` | TLS の最小と最大のバージョン。`TLSv1`・`TLSv1.1`・`TLSv1.2`・`TLSv1.3` のどれか。最小を設定していないとき、最小は `TLSv1.2` である。 |
| `PGSSLNEGOTIATION` | 既定の `postgres` か `direct` を、小文字で書く。libpq 17 以降と同じく、`direct` は `require`・`verify-ca`・`verify-full` とだけ組み合わせられる。 |
| `PGREQUIRESSL` | `PGSSLMODE` もサービスも `sslmode` を設定しないとき、`1` で始まる値は `sslmode` の `require` を表す。 |
| `PGCONNECT_TIMEOUT` | 接続の1回の試みにかけてよい最長の秒数。ないときは、オペレーティングシステムが許すだけ待つ。ある試験では、何も応答しないアドレスへの試みは約 150 秒で終わった。macOS でも Linux のコンテナでも同じだった。誰も見ていない実行では、10 などに設定する。 |
| `PGTARGETSESSIONATTRS` | ホストの一覧のうち、残すサーバーの種類。計画と apply が要するプライマリには `read-write` か `primary`、スタンバイには `standby` か `prefer-standby` を使う。書き出しはスタンバイを読める（[kortopi export](export.ja.md#スタンバイからの書き出し)）。libpq と同じく `read-only` もある。既定の `any` は、接続を受け付けた最初のサーバーを残す。 |
| `PGAPPNAME` | セッションの `application_name`。`pg_stat_activity` に表示される。既定は `kortopi` である。 |
| `PGOPTIONS` | セッションの設定。`-c statement_timeout=5min` のように `-c name=value` の形で書く。後で述べるとおり、トランザクションモードのコネクションプーラーの後ろでは、プーラーが渡すものだけが届く。 |
| `PGTZ` | セッションの `TimeZone`。`Asia/Tokyo` などで、`PGOPTIONS` の `-c TimeZone=Asia/Tokyo` と同じになる。後で述べるとおり、トランザクションモードのコネクションプーラーの後ろでは、プーラーが渡すときだけ届く。 |

`PGHOSTADDR` か `PGREQUIREPEER` に値を設定したとき、または `PGGSSENCMODE` が `disable` と `prefer` 以外のとき、kortopi は接続する前に止まる。ドライバーはどれも読まないので、`PGHOSTADDR` では kortopi は libpq とは別のサーバーへ接続してしまう。`PGREQUIREPEER` ではソケットのサーバーを動かすユーザーを確かめず、`PGGSSENCMODE=require` では libpq が求める GSS の暗号化を使わない。ホストは `PGHOST` で指定し、ほかは外す。サービスの中の、kortopi もドライバーも使わない libpq のキーワード（`hostaddr`・`requirepeer`・`gssencmode` など）も、kortopi を止める（[サーバーの検証](#サーバーの検証)）。`PGLOADBALANCEHOSTS`・`PGKRBSRVNAME`・`PGGSSLIB`・`PGGSSDELEGATION`・`PGSSLCOMPRESSION` は何も変えない。`PGDATESTYLE` も、ドライバーが読まないので何も変えない。セッションの `DateStyle` は、代わりに `PGOPTIONS` で `-c DateStyle=ISO,DMY` のように与える。

パスワードファイルは、libpq と同じく、サーバーごとに `host:port:database:user:password` の行を持つ（[パスワードファイル](https://www.postgresql.org/docs/current/libpq-pgpass.html)）。kortopi は、次に挙げる違いを除き、libpq と同じようにそれを読む。

- 各ホストは、接続のホスト・ポート・データベース・ユーザーに合う最初の行のパスワードを得る。`*` だけのフィールドは何にでも合う。バックスラッシュは、続く文字（コロンやバックスラッシュなど）をフィールドの一部にし、それ自体は取り除かれる。そのため `pa\ss` は `pass` である。`#` で始まる行はコメントだが、空白で始まる行はコメントではない。
- パスワードは、バックスラッシュでエスケープしていないコロンまでの行の残りであり、空白やタブも含む。ホストの前に空白のある行は、どのホストにも合わない。
- ホストがないときと、`/var/run/postgresql`・`/private/tmp`・`/tmp` の Unix ソケットは、ホスト `localhost` に合う。これらは、ホストがないときに kortopi がサーバーのソケットを探すディレクトリである。ほかのディレクトリのソケットは、そのディレクトリに合う。libpq が合わせるのは、それがビルドされたときの1つの既定のディレクトリだけなので、kortopi が `localhost` の行を取るところで、`psql` は `/tmp` の行を取ることがある。
- `PGPASSWORD` かサービスにあるパスワードがファイルに優先し、そのときファイルは読まない。
- 各ホストに自分の行を渡すのは、通常のファイルだけである。libpq も通常のファイルしか読まない。`PGPASSFILE=<(...)` のパイプなど、通常のファイルでないパスワードファイルは、最初のホストの行のパスワードをすべてのホストに渡す。接続を始めるときに kortopi が読めないファイルも同じである。通常のファイルでないサービスファイルは、kortopi を止める（[サーバーの検証](#サーバーの検証)）。
- libpq はグループやほかの利用者が読めるパスワードファイルを警告を出して無視するが、kortopi はそれも読む。

これらの決まりは、この版で新しくなった。以前は kortopi のドライバーが独自の読み方でファイルを読んでいたので、当時使えたファイルが、今後は別のパスワードを渡すか、パスワードを渡さないことがある。既存のファイルでは次の点を確かめる。パスワードのあとの空白やタブは、今後はパスワードの一部である。ホストの前に空白のある行は、今後はどのホストにも合わない。コロンとバックスラッシュ以外の文字の前のバックスラッシュは、今後は取り除かれる。バックスラッシュでエスケープしていないパスワードのコロンは、今後はそこでパスワードを終わらせる。ホストの一覧では、後の各ホストがどの行に合うかを、下に述べるとおり確かめる。

`PGOPTIONS` や `PGTZ` の設定は、kortopi が固定する設定を変えない（[値の比べ方](comparison.ja.md#セッションの設定)）。
kortopi は、セッションが始まったあとで、自分のトランザクションの中でそれらを固定する。そのため、`-c TimeZone=Asia/Tokyo` や `-c search_path=app` は計画の何も変えない。
apply も固定した設定で読み、比べる。ただし書き込みは、`PGOPTIONS` と `PGTZ` の設定も含めたセッションの設定で行う（[kortopi apply](apply.ja.md#書き込みの設定)）。

`PGHOST` はコンマで区切って複数のホストを挙げられる。`PGPORT` は、すべてに共通の1つのポートか、同じ順に各ホストのポートを挙げる。
kortopi はホストを順に試し、接続を受け付け、かつ `PGTARGETSESSIONATTRS` の示す種類である最初のサーバーを残す。

```sh
export PGHOST=db1.example.test,db2.example.test PGTARGETSESSIONATTRS=read-write PGCONNECT_TIMEOUT=10
kortopi apply --dir data
```

- 何も応答しないホストは、`PGCONNECT_TIMEOUT` が試みを終えるまで、それがなければオペレーティングシステムが許すだけ、後のホストを待たせる。
- 種類の違うサーバーへの試みは失敗する。どれも見つからなかった実行のエラーは、ホストごとに理由を挙げる。`ValidateConnect failed: server is not in hot standby mode` などである。
- 一覧の各ホストは、そのポートとともに、libpq と同じくパスワードファイルの自分の行のパスワードを得る。サービスのホストとポートも同じである。`PGPASSWORD` かサービスにあるパスワードは、すべてのホストに渡る。以前は、最初のホストの行がそのパスワードをすべてのホストに渡していた。その行だけを持つパスワードファイルは、今後は後のホストにパスワードを渡さない。後のホストは、それに合う行を何であれ取る。`*` の行、古い行、別のポートの行などである。そこのパスワードが誤っていれば、以前は接続できた実行で認証が失敗する。ホストごとの行か、ホストを `*` とした行を、そのサーバーのパスワードで書く。
- パスワードを得なかったホストの認証をサーバーが拒んだときは、その試みの行が、パスワードが与えられなかったと告げる。誤ったパスワードを得たホストの行は、そう終わらない。

トランザクションモードのコネクションプーラーの後ろでは、`PGOPTIONS` や `PGTZ` の設定のような接続の起動パラメータは、プーラーが渡すときだけセッションに届く。
あるプーラーは、それらの `TimeZone`・`DateStyle`・`search_path` をクライアントごとに設定し直し、`extra_float_digits` は拒んだ。そのため実行は接続できなかった。プーラーは、その設定によっては、そうしたパラメータを何も言わずに捨てることもある。
セッションの設定も、全般にそこでは保たれない。トランザクションごとに、別のサーバーとの接続で動くことがあるからである。
kortopi が自分で設定するものは、どれも自分のトランザクションの中に限られるので、そこでも保たれる。固定する設定と、`--lock-timeout` のロック待ちの上限である。
ロールの設定（`ALTER ROLE ... SET`）は、その後にプーラーが開くサーバーとの接続に、ロールのすべてのセッションについて届く。
トランザクションの外では、プーラーは往復が終わるたびにサーバー接続を別のクライアントへ渡すことがあり、そこで自分の文を送ることもある。そのため kortopi は、トランザクションの外の文をどれも1回の往復で送る（[ADR-0072](../adr/ADR-0072-send-each-statement-outside-a-transaction-in-one-round-trip-and-read-the-severity-that-a-pooler-sends.ja.md)）。

接続のタイムアウトが上限を与えるのは、kortopi が届く先への接続であり、コネクションプーラーの後ろではプーラーへの接続である。
コネクションプーラーは、後ろのサーバーが止まっていても、セッションの開始を受け入れることがある。前のサーバー接続からサーバーのパラメータを持っていたプーラーがそうした。
そのとき実行は、最初の文であるトランザクションの開始でプールのサーバー接続を待ち、5 秒後に待ちの行を出す。そして、その待ちに対するプーラーの制限で止まる。ある試験では、その制限は既定値で 120 秒だった（[データベースの待ちと、PostgreSQL から来なかったエラー](#データベースの待ちとpostgresql-から来なかったエラー)）。
サーバーが戻った直後にも、そうしたプーラーは、保っていた失敗で実行を拒むことがある。
サーバーのパラメータを持たないプーラーでは、代わりにセッションの開始が待ち、接続のタイムアウトがその試みを終わらせる。

kortopi は、通信のない接続に 10 秒後からプローブを送り、5 秒おきに送り、応答のないプローブが4回で接続を落とす。そのため、応答しなくなったホストや切れたネットワークには約 30 秒の沈黙のあとに気付く。コミットの応答を待つ間も同じである。
そのとき手順のエラーは、サーバーへの接続が切れたことを伝える（[データベースの待ちと、PostgreSQL から来なかったエラー](#データベースの待ちとpostgresql-から来なかったエラー)）。
プローブに応答するのは、サーバーではなくホストのオペレーティングシステムである。ホストが動いたままサーバーやコネクションプーラーのプロセスが固まると、接続は応答し続ける。そうした実行を終わらせるのは、ジョブの時間の制限だけである。
プローブを送るのは、サーバーの確認応答を待つデータのない接続だけである。kortopi が文や `COMMIT` を送った直後、サーバーが確認応答する前に切れたときは、待つのは TCP の再送に委ねられ、何分もかかることがある。その待ちも、2度目の割り込みで終わらせられる。
サービスファイルでは、そのための libpq の設定でこれを変えられる。これらの設定に環境変数はない。`keepalives=0` はプローブを止める。`keepalives_idle`・`keepalives_interval`・`keepalives_count` は、待つ秒数・間隔の秒数・プローブの回数を設定する。libpq と同じく、0 と負の値はシステムの値を保つ。
これらのプローブは、サーバーがいなくなったことを kortopi に知らせる。クライアントのいなくなったセッションをサーバーがどう保つかは、[スクリプトから kortopi を実行する](automation.ja.md#途中で途切れた実行)にある。

### データベースの待ちと、PostgreSQL から来なかったエラー

実行を開く手順がデータベースから 5 秒の間答えを得ないと、標準エラー出力に1行を1回だけ出し、実行は待ち続ける。

```text
kortopi: still waiting for database "app" to answer the start of the transaction of the plan, after 5s: behind a connection pooler, this is the wait for a server connection of its pool
```

- 対象の手順は、セッションの開始（ホストに届いた最初の接続から数える）と、計画・書き出し・apply のトランザクションの開始である。apply のトランザクションの開始は、その最初の文であり、セッションの設定も読む（[kortopi apply](apply.ja.md#書き込みの設定)）。apply にはさらに1つ手順がある。ほかの apply を待つトランザクションの開始である（[kortopi apply](apply.ja.md#2つの-apply-を同時に動かす)）。削除をする apply の2つ目の接続にも、それ自身の手順がある（[kortopi apply](apply.ja.md#apply-に要るもの)）。
- トランザクションモードのコネクションプーラーの後ろでは、プールのサーバー接続がすべて使われている間、これらの手順はサーバー接続を待つ。プーラーはそのことを kortopi に伝えないので、そこでの待ちが何であるかは、行が伝える。セッションの開始の行は `this can be the wait` と言う。この手順は認証も待つからである。答えの遅いサーバーでも、この行は出る。サーバーが止まっているのにプーラーがセッションの開始を受け入れた実行でも出る（[接続の設定](#接続の設定)）。
- この行はエラーではない。実行は続き、行は終了コードも標準エラー出力の最後の行も変えない。手順が答えを得たあとや失敗したあと、割り込みのあとには、行は来ない（[スクリプトから kortopi を実行する](automation.ja.md#スクリプトが頼れること)）。

コネクションプーラーなど、kortopi とサーバーの間にあるものは、自分のエラーメッセージで実行を終わらせることがある。問い合わせの時間に対する制限や、サーバー接続の待ちに対する制限がそうである。
PostgreSQL は、送るエラーメッセージのそれぞれに、発生箇所のファイル・行・ルーチンを書く。そうしたメッセージは、そのどれも書かない（[ADR-0070](../adr/ADR-0070-tell-an-error-that-did-not-come-from-postgresql-and-say-when-a-run-waits-behind-a-connection-pooler.ja.md)）。
kortopi はこれでそうしたメッセージを見分け、その SQLSTATE の助言の代わりに次の助言を付ける。接続の試みの行でも同じである。

```text
kortopi: begin the transaction of the plan: FATAL: query_wait_timeout (SQLSTATE 08P01): the error did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler: read it as an error of that thing, such as one of its limits on the time of a query or on the wait for a server connection of a pool
```

重大度が `FATAL` のメッセージは、PostgreSQL のものと同じくセッションを終わらせる。そのため kortopi は、それを届いたとおりに助言とともに示し、接続が切れたことには触れない。
間にあるものから来たそうしたメッセージは、サーバーのセッションが終わったことを伝えない。サーバーのセッションは、文とロックを持ったまま動き続けうる。トランザクションが開いていたときは、エラーのあとの行がそう伝える（[kortopi apply](apply.ja.md#サーバーでまだ動いているかもしれないセッション)）。
PostgreSQL は重大度を2回送る。サーバーの言語のものと、PostgreSQL 9.6 から送る、決して翻訳しない欄のものであり、kortopi は後者を読む。
プーラーは前者だけを送ることがあり、あるプーラーは `FATAL` をそう送った。そのとき kortopi は前者を読む（[ADR-0072](../adr/ADR-0072-send-each-statement-outside-a-transaction-in-one-round-trip-and-read-the-severity-that-a-pooler-sends.ja.md)）。
書き込みのエラーは、PostgreSQL のエラーと同じく、重大度と SQLSTATE を除いたメッセージを示す。

```text
kortopi: update table m.status: query timeout: the error did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler: read it as an error of that thing, such as one of its limits on the time of a query or on the wait for a server connection of a pool
```

プーラーは、重大度が `ERROR` のメッセージを送ってから接続を閉じることもある。
そのとき kortopi のドライバーは、単純プロトコルの文、バッチ、`COPY`、文の解析の答えでそのメッセージを失う。ドライバーは答えの終わりを求めて読み続け、メッセージの代わりにその読み取りのエラー（`unexpected EOF` など）を返すからである。
拡張プロトコルの文が実行に入ったあとは、ドライバーは接続が閉じたあとでメッセージそのものを返す。行を返す kortopi の問い合わせは、パラメータの有無にかかわらず、どれも拡張プロトコルを使う。
kortopi は、接続が切れる直前のエラーメッセージを保ち、ドライバーのエラーの代わりにそれを示す。ドライバーが閉じた接続で返したメッセージも、この直前のメッセージとして扱う。続けて、そのメッセージのあとで接続が切れたことを伝え、最後にどこを見ればよいかを伝える。メッセージが PostgreSQL から来なかったときは、それは上の助言であり、1回だけ示す。書き込みのエラーは、ほかのときはメッセージの直後に助言を示すが、このときも同じである（[ADR-0071](../adr/ADR-0071-say-that-the-connection-was-lost-with-the-error-message-before-and-give-the-start-of-the-transaction-with-the-pid.ja.md)）。

```text
kortopi: update table m.status: ERROR: query timeout (SQLSTATE 08P01): the connection to the server was lost after this error message, before the end of the answer: the error did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler: read it as an error of that thing, such as one of its limits on the time of a query or on the wait for a server connection of a pool
```

エラーメッセージなしに切れた接続は、ドライバーのエラーのあとで、そのことと原因をどこで探すかを伝える。エラーメッセージなしに接続を閉じるプーラーや、切れたネットワークがその例である。

```text
kortopi: update table m.status: conn closed: the connection to the server was lost before the answer came, and no error message said why: look for the cause in the server, in the network, and in anything between kortopi and the server, such as a connection pooler
```

- kortopi がエラーメッセージを接続が切れる前のものとみなすのは、そのあとに別のメッセージが始まっていないとき、つまり進行中だった答えの一部であるときに限る。答えの終わりと一緒に来たメッセージは、すでにその文のエラーになっている。失敗した書き込みの助言のための読み取りのように、手順のあとの文が閉じた接続に出会ったときも同じである。手順はそのエラーを助言とともに示し、接続が切れたことには触れない。64 KiB より長いメッセージは保たない。PostgreSQL のメッセージは数百バイトである。
- すでに閉じていた接続に送ろうとした文のように、kortopi が送らなかった文には、ドライバーのエラーだけが付く。割り込みと kortopi の上限も、それぞれのエラーを保つ。kortopi が手順を実行するセーブポイントへのロールバックのように、そうした文は、接続を失った手順のあとに行を足さない。重大度が `FATAL` のメッセージは、セッションが終わった理由をそれ自体で伝える。kortopi はそのメッセージを示し、接続が切れたとは言わない。PostgreSQL から来なかったメッセージなら、上の助言を付ける。kortopi の側のエラーのあとでドライバーが接続を閉じたときは、kortopi はそのエラーをそのまま示し、接続についても何も言わない。`kortopi export` がいっぱいのディスクに書き込んだときがその例である。
- 接続が閉じる前のエラーメッセージを、答えとみなして先へ進む手順はない。次の読み取りは、接続が開いているときだけ先へ進み、そうでなければ接続が切れたことを伝える。ロールが読めないシーケンスの読み取りと、行を見つけないシーケンスの読み取り（別のセッションがシーケンスを削除したときなど）である。apply のコミットの直前の読み取りでサーバーが拒んだものも同じである。
- 書き込みのエラーが PostgreSQL のエラーメッセージでないときは、そのエラーはバッチの文ではなく、`update table m.status` のように書き込みそのものを挙げる。届いた答えからは、どの文が失敗したかが分からないからである。
- コミットの前の apply は、今までどおり `kortopi: nothing was changed` で終わる。こうして保ったエラーメッセージがコミットに答えたものなら、それはコミットの答えである。エラーメッセージなしに接続が切れたコミットの結果は分からない（[kortopi apply](apply.ja.md#出力の読み方)）。コミットの前に接続が閉じていたために kortopi が送らなかったコミットは、何も変えていない。
- 実行のトランザクションが開いたまま、セッションが終わったと PostgreSQL が言う前に接続が閉じたときは、セッションはサーバーに委ねられる。サーバーは、ロックを持ったまま文を動かし続けうる。エラーのあとの行がそのことを伝え、セッションを終わらせる文を示す。計画、書き出し、apply のどれでも同じである。apply と書き出しは、この行を結果の行の前に出す（[kortopi apply](apply.ja.md#サーバーでまだ動いているかもしれないセッション)）。

### サーバーの検証

kortopi は、TLS の設定を libpq 16 以降と同じに読む。そのため、これらの設定は `psql` に対するのと同じ意味を持つ（[ADR-0062](../adr/ADR-0062-read-sslmode-and-sslrootcert-as-libpq-does.ja.md)）。読む変数は `PGSSLMODE`・`PGSSLROOTCERT`・`PGSSLCRL`・`PGSSLCRLDIR`・`PGSSLMINPROTOCOLVERSION`・`PGSSLMAXPROTOCOLVERSION`・`PGSSLNEGOTIATION` である。
サービスにあるそれらのキーワードは、変数に優先する。
`PGSSLMODE` もサービスも `sslmode` を設定しないとき、`1` で始まる `PGREQUIRESSL` の値は `require` を与える。以前の kortopi は `PGREQUIRESSL` を無視していた。今は、TLS のないサーバーへの接続は失敗し、既定のルート証明書のファイルがあれば、サーバーの証明書の連鎖が検証される。
`verify-ca` は、サーバーの証明書にルート証明書のファイルの認証局が署名したことを確かめる。`verify-full` は、さらにサーバーの名前も確かめる。

`verify-ca` か `verify-full` で、ルート証明書のファイルがない、つまり `PGSSLROOTCERT` が指すファイルも既定のファイルもないとき、kortopi は接続する前に止まり、探したファイルを挙げる。

```text
kortopi: read the connection settings: sslmode verify-full verifies the certificate of the server against a root certificate, and root certificate file "/home/deployer/.postgresql/root.crt" does not exist, nor does PGSSLROOTCERT name another: name the certificate of the authority that signed the certificate of the server in PGSSLROOTCERT, or set PGSSLROOTCERT to system to trust the authorities of the system, which needs sslmode verify-full, or set PGSSLMODE to a mode that does not verify the server
```

- 既定のファイルは、ホームディレクトリにある。ホームディレクトリは `HOME` で、`HOME` が設定されていないときはユーザーデータベースが示すホームディレクトリである。Windows では、利用者のアプリケーションデータのディレクトリの中の `postgresql` にある。kortopi はそのディレクトリを `APPDATA` から取り、libpq はシステムに問い合わせる。
- TLS のない Unix ソケットでは、何も検証せず、ルート証明書のファイルも要らない。kortopi はどのホストを試すよりも前に決めるので、Unix ソケットと TCP のホストを含む一覧（`PGHOST=/var/run/postgresql,db.example.test` など）では止まる。`psql` はソケットで接続する。
- システムの認証局を名指しせずに頼っていた構成（以前の kortopi はそれらを信頼していた）は、`PGSSLMODE=verify-full` とともに `PGSSLROOTCERT=system` を設定する。

`PGSSLROOTCERT=system` は、システムの認証局を信頼する。組み合わせられるのは `verify-full` だけで、どの設定も `sslmode` を与えないときは `verify-full` が既定になる。ほかの `sslmode` では、kortopi は接続する前に止まる。

```text
kortopi: read the connection settings: PGSSLROOTCERT is system, which trusts the authorities of the system, and libpq allows that only with sslmode verify-full, but PGSSLMODE is "require": set PGSSLMODE to verify-full, or name the certificate of the authority that signed the certificate of the server in PGSSLROOTCERT instead
```

`PGSSLNEGOTIATION` は `postgres` か `direct` を取り、libpq 17 以降はそれを完全一致で比べる。ほかの値（`Direct` など）は、kortopi を接続する前に止める。ドライバーはそれを `postgres` としていた。`direct` は、libpq 17 以降と同じく `require`・`verify-ca`・`verify-full` とだけ組み合わせられる。ほかの `sslmode` や `sslmode` なしでは、kortopi は接続する前に止まる。以前は接続しており、`allow` と `disable` では TLS なしで接続していた。`direct` では、サーバーが TLS のハンドシェイクでプロトコル `postgresql` を選ばなければ、kortopi は何かを送る前にハンドシェイクを止める。libpq 17 以降と同じである。libpq 15 と 16 はこの設定を知らない。

kortopi は、サーバーの証明書を証明書失効リストに照らして確かめられない。ルート証明書のファイルと TCP のホストがあるときは、次のリストが kortopi を接続する前に止める。`PGSSLCRL` か `PGSSLCRLDIR` が指すリスト（存在しないものも含む）と、既定のルート証明書のファイルの隣に既定の `root.crl` があるときのそれである。libpq は、読み込めるリストに照らしてサーバーを確かめ、存在しないリストは無視する。`sslmode` を一度も設定しなかった実行も、これで止まる。既定の `prefer` で、`~/.postgresql/root.crt` と `~/.postgresql/root.crl` の両方があるときである。その確認なしで接続するには、設定を外すか、ファイルを移す。

`PGSSLMINPROTOCOLVERSION` と `PGSSLMAXPROTOCOLVERSION` は、`TLSv1`・`TLSv1.1`・`TLSv1.2`・`TLSv1.3` を大文字か小文字かを問わず取る。
そして、libpq と同じく接続の TLS のバージョンを限る。どの設定も最小を与えないとき、最小は libpq と同じく `TLSv1.2` である。kortopi は空の `PGSSLMINPROTOCOLVERSION` を設定されていないものとし、libpq は最小を設けない。サービスは空の最小を与えない。以前の kortopi はこれらを無視していた。今は、libpq の知らない値は実行を止め、最大より上の最小も止める。`PGSSLMAXPROTOCOLVERSION=TLSv1.1` だけのときがその例である。サーバーが満たせない範囲は、ハンドシェイクを失敗させる。

サービスファイルについては、次のとおりである。

- kortopi は、これらの設定とパスワードのために、接続ごとに1回、ドライバーより前にサービスファイルを読む。`PGSERVICEFILE=<(...)` のパイプなど、通常のファイルでないサービスファイルは、何かがそれを読む前に kortopi を止める。`psql` はそれで接続する。サービスは通常のファイルで与える。Windows では、ホームディレクトリの `.pg_service.conf` も kortopi を止める。利用者のアプリケーションデータのディレクトリにファイルがないときにドライバーが読み、libpq は決して読まないファイルである。`%APPDATA%\postgresql\.pg_service.conf` に移すか、`PGSERVICEFILE` で指定する。kortopi は、サービスファイル・パスワードファイル・既定のルート証明書のファイルを、与えられたとおりのパスでシステムと同じに開く。Windows 以外では、`..` の前にシンボリックリンクがあれば、リンクの指す先の親に行く。パスの文字列の上で `..` を解決する Windows では、リンクのあるディレクトリに行く。
- kortopi が受け入れるのは、libpq とドライバーとで kortopi が読み方の違いを知らない、単純な形のサービスファイルだけである。kortopi は libpq と同じく行ごとに読み、行の両端にある C ロケールの空白は行に含めない。次のものでは接続する前に止まり、エラーはファイルと行を挙げ、値は挙げない。
  - ファイルのどこにあっても、次のもので止まる。タブ・改行・復帰以外の制御バイト・0x80 以上のバイトで始まる行・`[` で始まり `[name]` だけでない行（`[local] # for the laptop` など）である。制御バイトには、NUL バイトや、Windows の libpq がファイルの終わりとする 0x1A がある。
  - サービスのセクションの終わりまでは、行末を数えて 1023 バイト以上の行で止まる。libpq もその行を拒む。
  - サービスの2つ目のセクションで止まる。
  - サービスのセクションの中では、`ldap` で始まる行・`=` のない行・`=` の前の空白・`service` を設定する行・libpq 18 の知らないキーワード・値のないキーワードで止まる。`host = db.example.test` のような `=` の前の空白を、libpq はキーワードの一部とする。libpq はキーワードを完全一致で比べるので、`SSLMODE` や `database` や、`search_path` などサーバーの設定は知らないキーワードである。kortopi もドライバーも使わない libpq のキーワード（`hostaddr`・`requirepeer`・`gssencmode` など）でも止まる。ドライバーはそれを、セッションの設定としてサーバーへ送ってしまう。値のないキーワードは、libpq では環境変数に優先する。

  ```text
  kortopi: read the connection settings: line 3 of service "deploy" in the service file "/home/deployer/.pg_service.conf" sets a keyword that libpq 18 does not know, which libpq refuses: write a keyword of libpq, which libpq compares exactly, in lower case, or remove the line
  ```

- kortopi は、ドライバーと同じにもファイルを読む。ドライバーはキーワードの最後の値を残し、値のまわりの空白を取り除く。libpq は最初の値を残し、空白も残す。2つの読み方がサービスのキーワードに違う値を与えるとき、kortopi は止まり、キーワードを挙げ、値は挙げない。パスワードのあとに貼り付けたノーブレークスペースで終わる値も、その例である。

  ```text
  kortopi: read the connection settings: libpq and the driver of kortopi read the value of sslmode in service "deploy" of the service file "/home/deployer/.pg_service.conf" differently: set each keyword once, and write its value right after the =, without white space around it
  ```

- これらの決まりは新しい。以前は kortopi のドライバーが読んでいた、単純な形でないサービスファイルは、今は実行を止める。kortopi は libpq 18 のキーワードを知っているので、のちの libpq が加えるキーワードは、kortopi のリリースがそれを知るまで実行を止める。

ほかのモードでは次のとおりである。

- `require` は、ルート証明書のファイル（`PGSSLROOTCERT` が指すものか既定のもの）があるとき、そのファイルの認証局が証明書に署名したサーバーだけを受け入れる。`verify-ca` と同じであり、libpq とも同じである。
- `prefer` は、何も検証しない。libpq は、ルート証明書のファイルがあればそれに対してサーバーを検証し、検証に失敗すると TLS なしで接続する。
- `allow` は、libpq と同じくまず TLS なしで試し、TLS でもう一度試すときは何も検証しない。libpq はそのとき、ルート証明書のファイルがあればそれに対してサーバーを検証し、検証の失敗は接続の失敗になる。
- `PGSSLROOTCERT` が指すルート証明書のファイルが存在しないか読めないとき、TCP のホストに対しては、kortopi はどの `sslmode` でも止まる。既定のファイルも、存在して PEM でないか読めなければ、`disable` と `prefer` を含めて同じである。libpq はファイルをサーバーの検証のためにだけ読む。指したファイルが存在しなくても `require`・`prefer`・`allow` では続け、既定のファイルが読めないときは `disable` では接続し、`prefer` では TLS なしで接続する。

apply の2つ目の接続（削除のあとの検査のために読む）は同じ設定で作られ、1つ目と同じくサーバーを検証する（[kortopi apply](apply.ja.md#apply-に要るもの)）。
kortopi は、自分の決めた `sslmode` とルート証明書のファイルをドライバーに渡す。そして TCP の各ホストについて、ドライバーが組み立てたものを確かめる。kortopi がサーバーを検証するときは、TLS を使い、Go の検証を有効にしているか、証明書を確かめるドライバー自身の処理を設定していることである。`verify-full` では、ホストの名前による Go の検証である。さらに、自分の認証局を持つことも確かめるが、それをファイルのものとは比べない。

libpq とのほかの違いは、次のとおりである。

- 一覧の1つのホストで検証に失敗すると、kortopi は次のホストを試す。libpq は止まる。
- 名前を Common Name にだけ持つサーバーの証明書を、kortopi は `verify-full` で拒み、末尾にドットのあるホスト名を受け入れる。`psql` はその逆である。
- 中間証明書や、認証局が署名したサーバーの証明書だけを持つルート証明書のファイルを、kortopi は受け入れるが、`psql` は拒む。自身で署名したサーバーの証明書は、どちらも受け入れる。
- `sslsni=0` と `verify-full` では、kortopi は TLS のハンドシェイクでサーバーの名前を送る。
- 空の `PGSSLMODE` は、kortopi では設定されていないのと同じで、`psql` はそれで止まる。
- 空の `PGSERVICE` は、kortopi では設定されていないのと同じで、kortopi はサービスを読まない。libpq は空の名前のセクションを探し、なければ止まる。
- 空の `PGSERVICEFILE` は、kortopi では設定されていないのと同じで、kortopi は既定のサービスファイルを読む。libpq は、存在しないファイルと同じく止まる。
- 空の `PGSSLNEGOTIATION` は、kortopi では設定されていないのと同じで、libpq 17 以降はそれで止まる。
- 空の `PGGSSENCMODE` は、kortopi では設定されていないのと同じで、libpq ではエラーになる。
- 空の `PGSSLMINPROTOCOLVERSION` は、kortopi では設定されていないのと同じで、kortopi は最小のバージョンを `TLSv1.2` とする。libpq は最小を設けない。
- サービスの `tcp_user_timeout` は、セッションの設定としてサーバーに届き、サーバーのソケットのタイムアウトを設定する。libpq は自分のソケットのものを設定する。
- どのセクションよりも前の行と、別のサービスの `=` のない行を、libpq は読まない。kortopi はそこでドライバーのモジュールのエラーで止まり、`psql` は接続する。サービスのセクションのあとの、行末を数えずに 64 KiB 以上の行も同じである。
- libpq は、プロセスのロケールの空白を行の両端から取り除く。その空白は、一部のシステムでは U+00A0 などの文字のバイトを含む。kortopi は C ロケールの空白だけを取り除くので、そうしたバイトで終わる値は違いうる。
- kortopi は、システム全体のサービスファイル（`PGSYSCONFDIR` の `pg_service.conf`）を読まない。libpq は、利用者のサービスファイルにサービスがないか、利用者に既定のサービスファイルがないとき、それを読む。そのとき kortopi は止まる。存在しない `PGSERVICEFILE` では、libpq も止まる。
- `HOME` が設定されていないとき、libpq はユーザーデータベースが示すホームディレクトリのサービスファイルを読む。kortopi もドライバーもどれも読まず、サービスを指定していれば止まる。
- Windows では、libpq はサービスファイルをテキストモードで読み、行末を1バイトと数える。1021 バイトに CR LF の付いた行を、libpq は読み、kortopi は拒む。
- 既定のサービスファイルとパスワードファイルは、ドライバーのものである。そのパスは、`HOME/.pg_service.conf` と `HOME/.pgpass` を整えたものである。libpq は書かれたとおりのパスを開くので、Windows 以外で `HOME` が `..` の前にシンボリックリンクを持つときは別のファイルになる。
- `PGGSSENCMODE=prefer` は、GSSAPI とともに組み立てた libpq の既定でもある。そのとき libpq は、資格情報のキャッシュがあり、サーバーが受け入れれば、GSS で暗号化する。kortopi は GSS で暗号化しない。
- `PGSSLROOTCERT=system` の認証局は違うことがある。libpq は、組み立てたときの既定の証明書のパスを読み込む。macOS と Windows の Go は、`SSL_CERT_FILE` も `SSL_CERT_DIR` も設定されていなければ、プラットフォームの検証に問い合わせる。

### ロックを待つとき

計画・apply・書き出しは、読み書きするテーブルのロックをほかのセッションが持っている間は待つ。`ALTER TABLE` を実行するスキーマの変更がその例であり、apply が更新か削除をする行のロックでも待つ。
待っていたスキーマの変更は、そのあとに読むテーブルを変えていることがある。変えていれば、実行は止まる（[実行中のスキーマの変更](#実行中のスキーマの変更)）。
ロック待ちの上限がなければ、際限なく、何も言わずに待つ。
`--lock-timeout` は、実行にその上限を与える。値は `10s`・`500ms`・`1m30s` のような時間の長さで、`1ms` から `24h` までである。

```sh
kortopi apply --dir data --lock-timeout 10s
```

kortopi は、自分の各トランザクションの初めに、そのトランザクションに限って `lock_timeout` をこの値にする。そのため、計画、書き出し、そして書き込みとコミットを含む apply のどの段階でも、実行のすべての待ちに効き、トランザクションモードのコネクションプーラーの後ろでも効く。
フラグがなければ、サーバー・データベース・ロール・`PGOPTIONS` が設定した、セッションの `lock_timeout` が効く。

待ちが上限に達すると、実行は止まり、何も変わらない。起きたことと、どの上限が待ちを終わらせたかは、エラーが示す。

```text
kortopi: create the temporary table of table facility.room_types: ERROR: canceling statement due to lock timeout (SQLSTATE 55P03): another session holds a lock on a table or on rows that the plan needs, and the plan waited for it as long as --lock-timeout 10s allows: nothing was changed: run the plan again once that session has released the lock
```

セッションが設定した上限のときは `as long as lock_timeout of the session allows` となる。そして `or allow the wait more time with --lock-timeout` が足される。
セッションの `statement_timeout` は、理由を問わず長くかかりすぎる文を終わらせ、ロックを待つ文も終わらせる。そのときのエラーは、`statement_timeout` かほかのセッションが文をキャンセルしたと伝え、フラグを挙げない。kortopi にはそのためのフラグがない。
デプロイのときの実行には、毎回ロック待ちの上限を与える。そこでは、待っている実行がデプロイ全体を止めてしまうからである（[スクリプトから kortopi を実行する](automation.ja.md#デプロイのとき)）。

apply の文が失敗すると、apply はトランザクションをロールバックし、それからエラーの原因を示すものを読む。たとえば、書き込みを外部キーが拒んだときは、そのキーが参照するテーブルを読む（[実行中のスキーマの変更](#実行中のスキーマの変更)）。
このときトランザクションのロック待ちの上限はもう効かないので、これらの読み取りはテーブルをロックしない。ほかのセッションがテーブルやそのパーティションに持つロックが、読み取りを止めることはない。
システムカタログのロックは読み取りを止めうるが、それも1つの読み取りにつき、その前のロールバックも含めて最大2秒であり、割り込みは読み取りをすぐに終わらせる（[kortopi apply](apply.ja.md#存在しない行を参照する行)）。
たいていの失敗では、そうした読み取りは1つである。宣言したテーブルの外部キーが削除を拒んだときは、キーの動作と参照されるテーブルの2つを読むので、そうしたロックは apply を4秒止めうる。

### 実行中のスキーマの変更

計画・apply・書き出しは、トランザクションの最初の問い合わせでスナップショットを取り、すべてのテーブルをそのスナップショットで読む。apply がトランザクションを始めるときの `SHOW` の文は、スナップショットを取らない（[kortopi apply](apply.ja.md#書き込みの設定)）。
宣言したテーブルのロックは、それを読むまで取らない。読むのは、カタログを読んだあとである。
その間にほかのセッションがコミットしたスキーマの変更は、テーブルの読み取りには見え、スナップショットには見えない。
テーブルに新しいストレージを与える変更は、それより前のスナップショットを持つトランザクションにはテーブルを空に見せる。`ALTER COLUMN ... TYPE` のようにテーブルを書き換える `ALTER TABLE` の形と、`TRUNCATE` がその例である。PostgreSQL は、これらのコマンドを MVCC に対して安全でないと説明している。

そこで kortopi は、テーブルの行を初めて読んだ直後に、それがスナップショットのテーブルであることを確かめる。スナップショットのあとにほかのセッションが次のどれかをしていれば、止まる。

- テーブルか、そのパーティションを書き換えたか、空にした。
- テーブルを削除したか、名前を変えたか、同じ名前の別のテーブルに置き換えた。
- テーブルのパーティションをアタッチしたか、デタッチしたか、作ったか、削除した。

```text
kortopi: another session rewrote or truncated table geo.postal_codes after the plan began, so what the plan read from the table may not be what it holds: nothing was changed: run the plan again, and make schema changes before a run of kortopi, not during one
```

実行は、`--exit-code` があっても終了コード 1 で終わる。スキーマの変更が実行に対して空に見せたテーブルは、ずれではないからである。計画は計画を出さず、apply は何も書き込まず、書き出しはファイルを書かない。
スキーマの変更がコミットしてから、もう一度実行する。

kortopi が確かめるのは、実行の宣言したテーブルと、外部キーを通して削除が着くテーブルであり、どれもその最初の読み取りの直後に確かめる。後者は、削除がほかの行にすることを数えるために計画が読む（[削除がほかの行にすること](#削除がほかの行にすること)）。
削除する行を持つ宣言したテーブルは、外部キーをたどったあとにもう一度確かめる。たどる処理がそれらをもう一度読むからである。
`on_insert` の値の確認はそれより前に来る。この確認は、宣言したテーブルを文の中で挙げるが、その行は1つも読まない。しかも、その文はロールバックするセーブポイントの中で動くので、文のロックはそこで手放される。確認があとに続くのは、行の最初の読み取りである。

実行はテーブルを一度読むと、終わるまでそのロックを持つ。
テーブルに新しいストレージや別の実体を与える変更は、このロックを待つ。テーブルを書き換える `ALTER TABLE` の形・`TRUNCATE`・`VACUUM FULL`・`CLUSTER` がそうである。`DROP TABLE`・`ALTER TABLE ... RENAME`・`CONCURRENTLY` のない `DETACH PARTITION` も同じである。そのため、確認はそうした変更をすべて見る。
`ATTACH PARTITION` は、このロックを待たない。`DETACH PARTITION ... CONCURRENTLY` も、このロックを待たずにパーティションを印付けする（下を参照）。
アタッチより前に動いた文は、そのパーティションの行を読んでいない。最後の確認のあとのアタッチは、その確認には見えない。
apply は、書き込みとコミット前の比較でテーブルをもう一度読み、そうしたパーティションの行を、計画が示さなかった行として見つける（[kortopi apply](apply.ja.md#コミット前の比較)）。

`DETACH PARTITION ... CONCURRENTLY` は、まずパーティションをデタッチ待ちとしてコミットする。次に、パーティションテーブルにロックを持つトランザクションを待ち、続いてそのパーティションにロックを持つトランザクションを待ち、それからパーティションを外す。
どちらのロックも持たないトランザクションは、スナップショットがいつのものでも待たない。
実行は、宣言したテーブルのパーティションのロックをカタログを読むときから持ち、読むテーブルのロックをそれを初めて読んだときから持つ。
そのため、実行の間に始まったデタッチは、実行がそうしたロックを持ったあとなら実行を待つ。そのときは、実行はスナップショットが示すとおりに、そのパーティションも含めてテーブルを読み、デタッチは実行が終わってから終わる。
実行のスナップショットのあと、実行がそうしたロックを持つ前に始まったデタッチは、実行を待たない。デタッチはパーティションを外し、上の確認が `another session detached or dropped a partition of table ...` で実行を止める。`CONCURRENTLY` のないデタッチと同じである。
待つ間に取り消されるか中断されたデタッチは、`ALTER TABLE ... DETACH PARTITION ... FINALIZE` までパーティションをデタッチ待ちに残す。PostgreSQL はそのパーティションをテーブルから外すが、カタログはそれをまだパーティションとして持つ。
実行が読むテーブルのパーティションをスナップショットがデタッチ待ちと示すとき、実行は止まる。宣言したテーブルを通して読むときも、削除が着くテーブルを通して読むときも同じである。

```text
kortopi: partition app.regions_us of table app.regions is pending detach: a DETACH PARTITION ... CONCURRENTLY was cancelled or failed, or has not finished yet, and PostgreSQL leaves the rows of the partition out of table app.regions, while the catalogs still hold it as a partition: nothing was changed: finish the detach with ALTER TABLE "app"."regions" DETACH PARTITION "app"."regions_us" FINALIZE, unless it still runs, and run the plan again
```

デタッチがまだ動いているのでなければ、エラーが示す文でデタッチを終え、もう一度実行する。テーブルにそのパーティションの行を残すべきなら、そのあとでパーティションをもう一度アタッチする。
宣言がデタッチ待ちのパーティションそのものを挙げるなら、それは独立したテーブルであり、実行はほかのテーブルと同じくそれを読み書きする。

失敗した読み取りのあとも確かめる。ほかのセッションが型を変えた列や、ほかのセッションが削除したテーブルは、読み取りを失敗させうるからである。
テーブルが変わっていれば、エラーはまず読み取りのエラーを示し、次に、失敗の原因でありうるものとしてその変更を示す。エラーは読み取りのエラーで始まり、次のように続く。

```text
, and another session rewrote or truncated table geo.postal_codes after the plan began, so the failure may come from that change
```

apply は、書き込みを外部キーが拒んだとき、そのキーが参照するテーブルも確かめる。コミットまで遅らせたキーがコミットで拒んだときも同じである。
apply はそのテーブルを自分では読まない。しかし、キーの検査はそれをスナップショットで読む。そのため、スナップショットのあとにほかのセッションが書き換えたテーブルは、キーの検査には空に見え、キーはテーブルが持つ行への参照を拒む。
そのときエラーは、PostgreSQL のエラーの前にその変更を挙げ、参照される行を宣言するようにという助言は付けない。

```text
kortopi: another session rewrote or truncated table m.country after the apply began, and foreign key "city_country_fkey" of table m.city references table m.country, so the check of the key may not have seen its rows: run the apply again, and make schema changes before a run of kortopi, not during one: insert into table m.city: insert or update on table "city" violates foreign key constraint "city_country_fkey" (detail: Key (country)=(FR) is not present in table "country".) (constraint: city_country_fkey)
kortopi: nothing was changed
```

apply は、失敗したトランザクションが終わってから参照されるテーブルを読む。そのため、その読み取りはテーブルをロックせず、2秒のうちに終わり、割り込みでも終わる（[ロックを待つとき](#ロックを待つとき)）。
テーブルを読めなかったときは、書き込みのエラーはその助言を保ち、助言は次のように続く。

```text
; or another session rewrote, truncated, or replaced table m.country, which the key references, or changed its partitions, after the apply began, so the check of the key may not have seen its rows, which kortopi could not rule out, as it could not read the table after the failure: if so, run the apply again, and make schema changes before a run of kortopi, not during one
```

参照されるテーブルのデタッチ待ちのパーティションは、変更ではない。PostgreSQL はそれをテーブルから外し、apply も外す（[kortopi apply](apply.ja.md#存在しない行を参照する行)）。

スナップショットのあと、実行がカタログを読む前にほかのセッションが削除したテーブルは、カタログを読む時点で実行を止める。外部キーを通して削除が着くテーブルも同じである。

```text
kortopi: another session dropped or replaced table geo.postal_codes while the plan read the catalogs: nothing was changed: run the plan again, and make schema changes before a run of kortopi, not during one
```

`VACUUM FULL`・`CLUSTER`・`ALTER TABLE ... SET TABLESPACE` も、テーブルに新しいストレージを与えるが、行は保つ。実行が読んだのは、テーブルが持つとおりの行である。
kortopi はこれらをカタログの上で書き換えと区別できないので、これらのあとでも止まる。

テーブルのストレージを変えない変更は、kortopi は確かめない。

- 宣言したテーブルの列が、スナップショットのあと、実行がカタログを読む前に削除されると、削除されたテーブルと同じく、カタログを読むときに実行を止める。宣言した列でもそうでなくても同じである。エラーはその列を挙げる。`another session dropped column "lat" of table geo.postal_codes while the plan read the catalogs` となる。
- 実行が読む列を、実行がカタログを読んだあとにほかのセッションが削除したり名前を変えたりすると、読み取りは失敗する。実行が読む列とは、計画や apply の宣言した列と、書き出しが書く列である。それは、テーブルを初めて読むときに実行が変更のロックを待つ間に起きる。エラーは、ほかのセッションがその列を変えたことを伝える。

  ```text
  kortopi: create the temporary table of table geo.postal_codes: ERROR: column s.lat does not exist (SQLSTATE 42703): another session dropped or renamed a column of table geo.postal_codes after the plan began, which the catalogs that the plan read still show: nothing was changed: run the plan again, and make schema changes before a run of kortopi, not during one
  ```

  その読み取りのあとの検査が、ほかのセッションによるテーブルの置き換えを見つけたときは、その検査のエラーが列の代わりにそれを伝える。新しいテーブルにはその列がないかもしれないからである。実行が読まない列は、実行がカタログを読んだあとに削除されても何も変えない。

- スナップショットのあとに追加された、宣言した列は、スナップショットのテーブルのとおりに、スキーマの適用後に決まるものとして示される（[スキーマの変更を待つテーブルと列](#スキーマの変更を待つテーブルと列)）。`--exit-code` では終了コード 2 になる。

スキーマの変更は kortopi の実行の前にし、実行の間にはしない。
デプロイでは、スキーマを先に、行をあとに、順に適用する（[kortopi apply](apply.ja.md#デプロイでの使い方)）。スキーマの変更に出会った定期的なずれの検出は、終了コード 1 で失敗し、次の実行では通る（[スクリプトから kortopi を実行する](automation.ja.md#定期的なずれの検出)）。

## セッションに要るもの

計画は宣言の行を一時テーブルに読み込み、宣言したすべてのテーブルを読む。そのため、セッションには書き込みのできることが求められる。
kortopi は、テーブルを読み込む前に、次の順でカタログを調べる。

1. サーバーがスタンバイでなく、トランザクションが読み取り専用でなく、ロールがデータベースに対する `TEMPORARY` を持つ。kortopi はこれを、最初に読み込むテーブルで1回だけ調べる。
2. ロールが、そのテーブルのスキーマに対する `USAGE` を持つ。
3. ロールが、テーブルにある宣言したすべての列と、`kortopi.toml` の `on_insert` のすべての列を読める。`on_insert` の列は、計画がその値を検査するために型を読む。テーブルに対する `SELECT` でも、それらの列だけに対する `SELECT` でもよい。kortopi は、`on_insert` の列の値をどれも読む前に、その列を調べる。
4. そのテーブルで、行単位セキュリティがロールにかからない。テーブルで有効になっていないか、ロールが `BYPASSRLS` を持つか、ロールが行単位セキュリティを強制していないテーブルを所有していればよい。

ロールが接続できること（データベースに対する `CONNECT`）は、PostgreSQL 自身が調べる。PostgreSQL は、既定で `CONNECT` と `TEMPORARY` を `PUBLIC` に与えている。
値を書く識別列や `serial` の列のシーケンスを apply がどこまで進めるかを示すため、計画はシーケンスの `SELECT` とそのスキーマの `USAGE` でシーケンスを読む。それがなければ、シーケンスの行がそう伝え、計画は続く（[シーケンス](#シーケンス)）。ロールがその進め方を許されないときも、行がそう伝える。`nextval` で値を順に取るにはシーケンスの `USAGE` か `UPDATE` が要り、`setval` には `UPDATE` が要る。
スキーマの変更を待つテーブルには、これらはどれも要らない。ただし、そうしたテーブルの CSV ファイルは一時テーブルで数えるので、1つ目が要る。

計画を立てるだけのロールなら、次のように権限を与える。

```sql
GRANT CONNECT, TEMPORARY ON DATABASE app TO planner;
GRANT USAGE ON SCHEMA facility TO planner;
GRANT SELECT ON facility.room_types, facility.rooms TO planner;
-- 宣言した列だけに与えてもよい
GRANT SELECT (code, name, capacity) ON facility.room_types TO planner;
```

宣言した列だけで足りるのは、削除する行のないテーブルと、削除する行をどの行も参照しないテーブルである。
削除する行を参照するテーブルには、テーブル全体に対する `SELECT` が要る。宣言したテーブルも、自分自身を参照するテーブルも同じである（[削除がほかの行にすること](#削除がほかの行にすること)）。

どの検査も、失敗すればそれぞれのエラーで計画を止める。エラーは、何が足りないかと、何を与えればよいかを示す。

```text
kortopi: cannot create temporary tables in database "app", because the role lacks the TEMPORARY privilege on the database: a plan needs a session that can write, on the primary, with the TEMPORARY privilege on the database
kortopi: a plan needs USAGE on schema "facility" and SELECT on table facility.room_types, and the role "planner" lacks USAGE on the schema: grant the role USAGE on the schema and SELECT on the table, or narrow the plan with --schema to the schemas that the role may use
kortopi: a plan needs SELECT on table facility.room_types, and the role "planner" lacks it: grant the role SELECT on the table
kortopi: a plan needs SELECT on table facility.room_types, and the role "planner" may not read its column "capacity": grant the role SELECT on the table
kortopi: table facility.room_types has row-level security, so the role "planner" sees only the rows that its policies allow, and a plan would take the others for missing rows: plan as a role with BYPASSRLS, or as the owner of the table if the table does not force row-level security
```

理由がスタンバイや読み取り専用のトランザクションなら、1つ目のエラーは「because the server is a standby」や「because the transaction is read-only」と示す。
リードレプリカに対しては、計画を立てられず、apply もできない。書き出しはできる（[kortopi export](export.ja.md#スタンバイからの書き出し)）。

行単位セキュリティをエラーにするのは、計画にはポリシーが許す行しか見えないからである。
ポリシーが隠す行は、存在しないように見える。計画はそれらを挿入する行として示し、更新する行や削除する行としては決して示さない。
セッションは `row_security` も off に固定する。そのため、ポリシーが絞り込む問い合わせは、少ない行を返さずに失敗する。

削除がほかの行にすることを数えるため、計画は、削除する行を参照するテーブルと、カスケードが消す行を参照するテーブルも、すべての段で読む（[削除がほかの行にすること](#削除がほかの行にすること)）。
ロールがそうしたテーブルのスキーマに対する `USAGE` かテーブルに対する `SELECT` を欠くか、そのテーブルに行単位セキュリティがかかるときは、そこで削除がすることを数えられなかったと示して計画を続ける。
外部キーの列だけに対する `SELECT` では足りない。計画は行の識別子を読み、それはどの列の権限にも含まれないからである。

計画がデータベースの中ですることは、次のことだけである。

- 接続を1つ開く。`PGAPPNAME` が別の値を設定しない限り、`application_name` は `kortopi` にする。
- すべてを分離レベル `REPEATABLE READ` の1つのトランザクションで実行し、最後にロールバックする。そのため、どのテーブルも1つのスナップショットと比べる。`--lock-timeout` があれば、トランザクションは `SET LOCAL lock_timeout` で始まる。
- 値の読み方を変える設定を固定する（[値の比べ方](comparison.ja.md#セッションの設定)）。
- どの行を読み込むよりも前に、存在するテーブルの `on_insert` の値ごとに、セーブポイントの中でその列だけの一時テーブルを作って値を挿入する。そのあと、セーブポイントをロールバックする（[挿入のときだけ設定する値](#挿入のときだけ設定する値)）。
- 宣言したテーブルごとに、セーブポイントの中で一時テーブルを作って宣言の行を読み込み、本物のテーブルと比べる。削除の波及は、すべてのテーブルの宣言の行を読むので、一時テーブルは計画が終わるまで残る。
- 削除する行があるときは、それを参照する外部キーを問い合わせでたどり、たどり着いた行を識別子でもう1つの一時テーブルに控える。行は削除しない。
- 挿入する行か更新する行が値を書く、シーケンスを持つ列については、列の最大の値と、シーケンスの位置を読む。`nextval` も `setval` も呼ばない。
- 書き込む行があるときは、実行が発火させうるトリガー・ルール・イベントトリガーをカタログから読む。そのためのロックは取らない（[実行が発火させうるトリガー](#実行が発火させうるトリガー)）。
- ふつうのテーブルは `ONLY` を付けて読むので、そのテーブルを継承するテーブルの行は数えない。パーティションテーブルは全体を読む。宣言した名前がビュー・外部テーブル・シーケンスを指していればエラーである。

PostgreSQL は、一時テーブルの作成のそれぞれを DDL のコマンドとみなす。テーブル `pg_temp.kortopi_1` の `CREATE TABLE AS` などである。そのため、`ON ddl_command_end` のような DDL のコマンドのイベントトリガーが、計画のセッションの中で、そのロールで、作成ごとに動く。
そうしたトリガーの関数がロールにできないことをすれば、計画は PostgreSQL のエラーで失敗する。エラーにはヒントが付き、そのコマンドで発火しうるイベントトリガーを、それぞれのイベントとともに挙げる。

```text
kortopi: create the temporary table of table billing.payment_methods: ERROR: permission denied for table ddl_log (SQLSTATE 42501) (hint: the event triggers on DDL commands fire for the temporary tables of a run, and these can fire for CREATE TABLE AS: log_ddl (ddl_command_end))
```

ヒントが名前を挙げるのは、`session_replication_role` が `origin` のセッションで有効なイベントトリガーのうち、コマンドが起こすイベントのもので、タグがないかコマンドのタグを持つものである。
コマンドは3つある。1つ目は `CREATE TABLE AS` であり、宣言した行の一時テーブル、`on_insert` の値、apply が書く行を選ぶものに使う。2つ目は `CREATE TABLE` であり、削除の波及のテーブルと、kortopi が相対的な時刻を確かめる宣言した行の文字列に使う。3つ目は、その文字列のテーブルの `DROP TABLE` であり、これは `sql_drop` も起こす。
ヒントは `can fire` と言う。そのどれかがコマンドを失敗させたかどうかを、kortopi は知らない。そのため、コマンドがほかの原因で失敗した場合も、それらを挙げる。
発火しうるものがないときと、イベントトリガーの読み取りが失敗したときは、PostgreSQL のエラーだけが出る。
apply の行の選択が同じように失敗したときは、apply はトランザクションをロールバックしてからそれらを読み、同じヒントをエラーの助言の前に付ける。

関数が書いたものは、計画とともにロールバックされる。apply も同じように一時テーブルを作り、関数が書いたものはそのコミットとともに残る。
関数のすることをロールに許すか、セッションの一時テーブルを関数の対象から外す。
書き込む計画は、そうしたイベントトリガーの名前を挙げる（[実行が発火させうるトリガー](#実行が発火させうるトリガー)）。

計画を止めるには Ctrl-C を押すか、SIGTERM を送る。
kortopi は動いている文のキャンセルをサーバーに求め、トランザクションをロールバックし、接続を閉じ、終了コード 1 で終わる。

```text
kortopi: interrupted: the plan was stopped, and the database is as it was
```

セッションが終わったという応答が5秒以内にサーバーからないときは、apply と同じく1行が続く（[kortopi apply](apply.ja.md#apply-に割り込む)）。その行は、文がまだ動いてロックを持っているかもしれないことと、それを `pg_stat_activity` で見つけて終わらせる方法を伝える。
2度目の割り込みは、待つのをその場で終える。

### スキーマごとのロール

文脈ごとに1つのスキーマを持つアプリケーションには、スキーマごとに所有者のロールと実行時のロールがあり、すべてのスキーマを使えるロールはないことが多い。
そのときは、スキーマごとに1回、そのスキーマのロールで、`--schema` を付けて kortopi を実行する。

```sh
PGUSER=facility_owner kortopi plan --dir data --schema facility
PGUSER=notification_owner kortopi plan --dir data --schema notification
```

- `--schema` は、実行をそのスキーマの宣言済みのテーブルに絞る。そのため、ロールに要るのはそのスキーマの権限だけである。`kortopi.toml` の設定は、引き続き宣言したすべてのテーブルに対して検査する。
- 計画は、[この節](#セッションに要るもの)が挙げるものを持つ、そのスキーマのどのロールでも実行できる。たとえば、宣言したテーブルに `SELECT` を持つ実行時のロールである。apply は、宣言したテーブルに書くこともできるロールで実行する。ふつうは所有者である（[kortopi apply](apply.ja.md#スキーマごとの-apply)）。
- 各ロールのパスワードは、その実行の `PGPASSWORD` か、ユーザーごとに1行を持つパスワードファイルで与える。

`--schema` がなければ、ロールが使えないスキーマの最初のテーブルで実行が止まる。エラーは両方の対処を示す。

```text
kortopi: a plan needs USAGE on schema "notification" and SELECT on table notification.mail_templates, and the role "facility_owner" lacks USAGE on the schema: grant the role USAGE on the schema and SELECT on the table, or narrow the plan with --schema to the schemas that the role may use
```

## 出力の読み方

3つのテーブルの計画の例である。

```text
catalog.plans (sync, key: code)
  + code=team  name=Team  price=40.00
  ~ code=pro  name: Pro -> "Pro Plan"  price: 20.00 -> 25.00
  - code=legacy
  1 to insert, 1 to update, 1 to delete

facility.room_types (upsert, key: code)
  + code=suite  name="Suite Room"  capacity=4
  ~ code=twin  capacity: 2 -> 3
  1 to insert, 1 to update

facility.rooms (upsert, key: id)
  + id=103  room_type=suite  note=NULL
  1 to insert, 0 to update

Plan: 3 to insert, 2 to update, 1 to delete in 3 tables.
```

| 行 | 意味 |
|---|---|
| `catalog.plans (sync, key: code)` | テーブル、そのモード、照合キーの列。 |
| `+ code=team  name=Team  price=40.00` | 挿入する行。キーと、ほかの宣言した列を示す。 |
| `~ code=pro  name: Pro -> "Pro Plan"` | 更新する行。キーと、変わる列のそれぞれを `column: stored -> declared` の形で示す。変わらない列は示さない。 |
| `- code=legacy` | 削除する行。キーを示す。行を削除するのは、モード `sync` のテーブルだけである。 |
| `1 to insert, 1 to update, 1 to delete` | テーブルの件数。そのモードが求める変更の種類だけを示す。 |
| `2 stored rows are not declared, which mode upsert does not delete` | モード `upsert` か `insert` のテーブルが持ち、宣言にない保存された行。モードはそれをどれも削除しない（[宣言にない保存された行](#宣言にない保存された行)）。 |
| `sequence catalog.plans_id_seq of column id: next value 3 -> 4` | 行が値を書く列のシーケンスと、apply がそれをどこまで進めるか（[シーケンス](#シーケンス)）。 |
| `Plan: 3 to insert, 2 to update, 1 to delete in 3 tables.` | 計画全体の件数と、計画に含まれる宣言したテーブルの数。 |
| `The changes can fire these triggers, and the plan does not show what they do:` | 実行が発火させうるトリガー・ルール・イベントトリガー。続く行がそれらを挙げる（[実行が発火させうるトリガー](#実行が発火させうるトリガー)）。 |

テーブルは、スキーマ、テーブル名の順に並べる。
テーブルの中では、挿入する行、更新する行、削除する行の順に並べ、それぞれを照合キーで並べる。

テーブルの件数の行は、そのモードが求める変更の種類だけを示す。`insert` なら挿入、`upsert` なら挿入と更新、`sync` なら3つすべてである。
モード `upsert` のテーブルに `0 to delete` が出ることはない。そのモードは行を削除しないからである。代わりに、宣言にない保存された行を数える行が出る（[宣言にない保存された行](#宣言にない保存された行)）。

変更のないテーブルは、宣言にない保存された行を持たない限り示さない。最後の行は、示さないテーブルの数を示す。

```text
2 tables without changes are not shown.
```

計画が1行になるのは、違うものもスキーマの変更を待つものもなく、モード `insert` のテーブルも宣言にない保存された行を持つテーブルもないときである。そうした行を数えるのに失敗したテーブルもあってはならない。

```text
No changes. The database matches the declaration.
```

宣言の値は、保存されている `1000.0` に対する `1000.00` のように、列の型が保存されている値と等しいとみなすときに一致する。そのとき、適用は保存されている値に手を付けない（[型が等しいとみなす値](comparison.ja.md#型が等しいとみなす値)）。
期間は例外であり、月数・日数・時間がどれも等しいときにだけ一致する。そのため、保存されている `30 days` に対する `1 mon` は変更になる（[期間](comparison.ja.md#期間)）。

モード `insert` のテーブルは、欠けている行を得るだけである。そのため計画は、宣言した行と保存されている行をキーだけで比べ、値では比べない。
計画にそうしたテーブルがあれば、空の計画はデータベースが一致しているとは言わず、代わりにそれらのテーブルを挙げる。挙げるのは5つまでとし、残りは数で示す。

```text
No changes. There is nothing to apply.
A table of mode insert is compared by its key only, not by its values: notification.mail_templates.
```

### 宣言にない保存された行

モード `upsert` と `insert` のテーブルは行を削除しないので、宣言にない保存された行を持ちうる。管理画面が足した行や、取り消したコミットが宣言から外した行である。
計画は、モード `sync` のテーブルが削除する行を見つけるのと同じく、照合キーでそうした行を数え、行ではなく数を示す。
モードはその行をどれも削除しないので、それは計画の変更ではない。

まとまりを持つテーブルは、件数の行のあとにその数を示す。
まとまりのないテーブルのうちそうした行を持つものは、まとまりのあとに1つのグループとして挙げる。計画の順に最初の5つを挙げ、残りのテーブルとその行を1行で数える。
`Plan:` のあとの1行が、それをまとめる。

```text
geo.regions (upsert, key: code)
  + code=kanto  name=Kanto
  1 to insert, 0 to update
  2 stored rows are not declared, which mode upsert does not delete

geo.currency: 1 stored row is not declared, which mode upsert does not delete

Plan: 1 to insert, 0 to update, 0 to delete in 2 tables.
Not declared: 3 stored rows in 2 tables, which mode upsert does not delete.
```

グループのテーブルが5つを超えると、その最後の行が残りを数える。`45 more tables hold 45 stored rows that are not declared.` のような行である。

ほかに違うものがなければ、計画はデータベースが宣言と一致しているとは言わず、最初の行のあとにこれらの行を置く。

```text
No changes. There is nothing to apply.
geo.currency: 1 stored row is not declared, which mode upsert does not delete
Not declared: 1 stored row in 1 table, which mode upsert does not delete.
```

- これらの行は違いとして数えない。違うものがこれらの行だけなら、`--exit-code` での終了コードは 0 である（[終了コードとずれ](#終了コードとずれ)）。これらの行で失敗させたい検査は、`Not declared:` で始まる行を探せばよい。
- これらの行が伝えるのは、モードがすることだけである。apply の書き込みは、それでもそうした行を削除したり変えたりしうる。apply が行を削除するテーブルからの外部キーのカスケードはその例で、計画はそれをそのテーブルの下に示す（[削除がほかの行にすること](#削除がほかの行にすること)）。apply が参照されるキーを更新する外部キーの `ON UPDATE` の動作や、トリガーもその例である。
- 行を挙げたいときや削除したいときは、テーブルにモード `sync` を与える。そうすると、計画はそれぞれを削除する行として示し、apply は `--allow-delete` のときだけそれを削除する。
- apply は、計画と一緒に同じ行を出す。

行を数えるため、モード `upsert` か `insert` のテーブルの計画は、テーブルのすべての保存された行のキーを読むようになった。以前は、宣言したキーだけを読んでいた。モード `sync` の計画も、削除する行を見つけるために同じ行を読む。
権限は、計画に要るもので足りる（[セッションに要るもの](#セッションに要るもの)）。
ある1台のマシンで 200,000 行のテーブルに対して測ると、数える時間は、199,000 行を宣言したときにテーブルの比較の約6パーセントだった。1,000 行を宣言したときには 42〜46 パーセントだった。大きなテーブルの小さな宣言では、比較に以前の約 1.7〜1.8 倍の時間がかかる（[ADR-0046](../adr/ADR-0046-count-the-stored-rows-that-the-declaration-lacks-in-modes-that-delete-no-row.ja.md)）。

数える問い合わせは、それ専用のセーブポイントの中で実行する。
ロールの `statement_timeout` などで PostgreSQL がそれをエラーで終えると、計画は数えずに先へ進む。そのテーブルの行は、数えていないことと、その理由を伝える。

```text
geo.big: the stored rows that are not declared are not counted, because PostgreSQL ended the count: ERROR: canceling statement due to statement timeout (SQLSTATE 57014): statement_timeout of the session, or another session, cancelled it: allow the session more time to count them
Not declared: the rows of 1 table are not counted.
```

終了コードは、数えないときと同じである。そうしたテーブルを持つ空の計画は、データベースが宣言と一致しているとは言わない。
数える間の割り込みや切れた接続は、これまでどおり計画を止める。

### スキーマの変更を待つテーブルと列

テーブルや列を足すプルリクエストの時点では、データベースにそれらはまだない。
このとき計画は、それらに印を付け、ほかのものはふだんどおりに比べる。

```text
billing.discounts: known after the schema is applied (2 declared rows)

facility.rooms (upsert, key: id)
  column floor: known after the schema is applied
  no changes

Plan: 0 to insert, 0 to update, 0 to delete in 2 tables.
Known after the schema is applied: 1 table, 1 column.
```

- データベースにないテーブルは、宣言した行の数を添えた1行で示す。その値は検査しない。
- テーブルにない列は、`column <name>: ...` の行で示す。その値はテキストとして読み込むが、比べない。テーブルのほかの列は、ふだんどおりに比べる。`no changes` は、ほかの列に違いがないことを示す。
- テーブルにない列が照合キーに含まれていれば、エラーである。スキーマを適用するまで、どの行も照合できないからである。
- SQL ファイルで、`'high'::facility.level` のようにスキーマの変更が足す型へキャストした値は、その型がまだないので読み込みに失敗する。kortopi は、PostgreSQL のエラーにヒントを足す。

  ```text
  kortopi: data/seed.sql:2: type "facility.level" does not exist (hint: if the schema change adds the type, apply the schema first, or remove the cast)
  ```

  別のスキーマにある型へスキーマなしでキャストすると、かわりにそのスキーマを挙げるヒントが付く（[宣言のファイル](declaration.ja.md#値)）。

データベースの名前と空白か大小だけが違う名前は、スキーマの変更を待たない。それは誤りであり、計画は止まる（[宣言のファイル](declaration.ja.md#大小の違う名前)）。
Unicode の正規化形式だけが違う名前も同じである。名前を分解した形で保存するファイルシステムは、ファイル名をそうした形で書く。2つの名前は同じに表示される（[宣言のファイル](declaration.ja.md#unicode-の形の違う名前)）。
そのほかの綴りを誤ったテーブルや列の名前は、`sort_order` を `sortorder` と書いたときのように、スキーマの変更を待つものと同じに見える。そのため、レビューではこれらの行を読む。

#### スキーマを適用済みのとき

プルリクエストのスキーマを使い捨てのデータベースに適用するチェック（[スクリプトから kortopi を実行する](automation.ja.md#プルリクエストで)）のように、スキーマをすでに適用したところでは、スキーマの変更を待つものはないはずである。
このとき `--no-pending` は、データベースにない宣言済みのテーブルと列をすべてエラーにする。

```text
$ kortopi plan --dir data --no-pending
kortopi: data/billing/discounts.csv: table billing.discounts does not exist in the database, and without --no-pending it would wait for the schema change: correct the name, or apply the schema change that adds the table
kortopi: data/facility/room_types.csv: column "capacty" of table facility.room_types does not exist in the database, and without --no-pending it would wait for the schema change: correct the name, or apply the schema change that adds the column
```

- そうしたテーブルと列には、1つごとにエラーを1つ出す。エラーは、それを宣言したファイルと、宣言が指す名前を挙げる。CSV ファイルなら書いたとおりの名前であり、SQL ファイルなら PostgreSQL が読んだとおりの名前で、引用符のない名前は小文字になる。これらのエラーは、計画がどの行も読み込む前に見つけるほかの誤りと一緒に出る（[エラー](#エラー)）。計画は終了コード 1 で終わり、標準出力には何も出さない。
- データベースの名前と空白・大小・Unicode の正規化形式だけが違う名前は、フラグがないときと同じく、それ自体のエラーになる。
- 宣言したテーブルと列がすべてあれば、出力と終了コードはフラグなしの計画と同じである。
- このフラグは、`--format sql`・`--exit-code`・`--schema` と組み合わせて使える。`--schema` は、検査するテーブルを絞る。
- apply には、このフラグはない。apply は、データベースにないテーブルや列があれば必ず止まり、何も変えない（[kortopi apply](apply.ja.md#データベースにないテーブルや列)）。`kortopi apply --no-pending` は、そう告げるエラーになる。

### 挿入のときだけ設定する値

設定が `on_insert` で列に値を与えるテーブル（[宣言のファイル](declaration.ja.md#kortopitoml)）は、挿入する行があるとき、その値を1行で示す。

```text
facility.rooms (upsert, key: name)
  on insert: created_at="now"  created_by="kortopi"  note=""  sort_order="0"
  + name=annex  capacity=10
  + name=hall  capacity=80
  ~ name=lobby  capacity: 20 -> 30
  2 to insert, 1 to update

Plan: 2 to insert, 1 to update, 0 to delete in 1 table.
```

- 値は、PostgreSQL が読んだ値ではなく、`kortopi.toml` に書いたとおりの文字列を、常に二重引用符で囲んで出す。`now` は `"now"` のままなので、同じ設定の2つの計画は同じ行を出す。apply は、挿入するすべての行にこれらの値を与える。
- この行は、適用待ちの列の行のあと、行の前に置く。挿入する行のないテーブルには、この行を出さない。
- kortopi はこれらの列を比べない。そのため変更として示すことはなく、すでにある行は持っている値を保つ。
- テーブルにない `on_insert` の列は、宣言した列と同じくスキーマの変更を待つ。その行は、名前の出どころを `column floor of on_insert in kortopi.toml: known after the schema is applied` のように示す。
- 計画は、どの行を読み込むよりも前に、挿入する行がないときも含めて、存在するテーブルのそれぞれの値を列の型で読む。スキーマの変更を待つテーブルの値は、テーブルができてから検査する。値ごとに、ロールバックする専用のセーブポイントの中で、その列だけを持つ一時テーブルを作り、値を挿入する。一時テーブルの列は、テーブルの列から型を受け継ぐ。そのため、ほかの列が値や既定値を得ることはない。また、ロールには、型を読むためにこれらの列に対する `SELECT` が要る。宣言した列と同じである（[セッションに要るもの](#セッションに要るもの)）。

### シーケンス

テーブルの挿入する行か更新する行が識別列や `serial` の列に値を書くとき、apply はコミットの直前に、その列のシーケンスを書いた値の先へ進める。アプリケーションの次の挿入がそのどれかを取らないようにするためである（[kortopi apply](apply.ja.md#シーケンス)）。
計画は、テーブルの件数のあとで、その進め方を示す。

```text
billing.fees (upsert, key: id)
  + id=3  name=express  amount=900
  1 to insert, 0 to update
  sequence billing.fees_id_seq of column id: next value 3 -> 4
```

- `next value 3 -> 4` は、シーケンスが次に返す値と、進めたあとに次に返す値である。後者は、増分ずつ進めたシーケンスの値のうち、列の最大の値の先にある最初の値である。減るシーケンスなら最小の値の下である。
- 計画は、保存された行と、apply が書くはずの宣言した値を数える。apply が更新や削除をする保存された行は、保存された値で数える。apply は書き込みのあとで進め方をもう一度求めるので、計画が示すより手前までしか進めないことがある。
- すでに列の先の値を返すシーケンスには、行を出さない。
- 計画のロールによる apply がそのままにするシーケンスには、その理由とすることを伝える行を出す。

  ```text
  sequence billing.fees_id_seq of column id: next value 3, not moved to 4: the role may not take values from the sequence: grant the role USAGE on sequence billing.fees_id_seq, or take 1 value from it as a role that may, with SELECT pg_catalog.nextval('"billing"."fees_id_seq"'::pg_catalog.regclass) FROM pg_catalog.generate_series(1, 1)
  sequence billing.tax_rates_id_seq of column id: not moved: the role may not read the sequence, so kortopi cannot tell where it stands: grant the role SELECT and UPDATE on sequence billing.tax_rates_id_seq
  sequence billing.codes of column code: next value 1, not moved: the sequence cycles, so it has no next value beyond the values of the column for good, and kortopi leaves it as it is
  sequence billing.ranks of column rank: next value 1, not moved: the sequence gives no value beyond 100, the largest value of the column, because its MAXVALUE is 100: raise its MAXVALUE
  sequence billing.levels of column level: next value 1, not moved: the sequence gives no value beyond 32767, the largest value of the column, because 32767 is the largest value of its type smallint: give the column and its sequence the type bigint
  ```

- 計画は、各シーケンスをその `SELECT` とスキーマの `USAGE` で読み、どれも進めない。ロールがその進め方を許されるかは、シーケンスの位置が求める進め方で判断する。`nextval` で値を順に取るにはシーケンスの `USAGE` か `UPDATE` が要る。100,000 個を超えて進めるときは `setval` で設定し、それには `UPDATE` が要る。ロールの読めないシーケンスや進められないシーケンスがあっても計画は止まらず、終了コードも変わらない。助言は、シーケンスとそのスキーマを SQL の識別子で挙げ、必要なところは引用符で囲む。
- これらの行は、apply するロールではなく、計画のロールについて伝える。計画だけをするロールには、行が勧める付与はどれも要らない。apply のロールでの計画は、その apply がする進め方を示す。
- シーケンスを読むとき、ほかのセッションが持つロックを待つのは最大 5 秒であり、`--lock-timeout` がそれより短ければその時間である。読み取りは自分のセーブポイントの中で動き、そのあと `lock_timeout` はもとの値に戻る。その上限などで PostgreSQL が読み取りを終えたときは、計画はそう伝えて先へ進み、apply はそれでも進めようとする。

  ```text
  sequence billing.fees_id_seq of column id: could not be read: PostgreSQL ended the read: ERROR: canceling statement due to lock timeout (SQLSTATE 55P03): another session held a lock on the sequence for more than 5s, the longest that kortopi waits for a lock on a sequence: an apply reads it again, and moves it if it can
  ```

- 計画が始まったあとで、ほかのセッションがシーケンスを削除するか、名前を変えて同じ名前の別のシーケンスに置き換えても、計画は止まらない。計画はシーケンスを名前で指すので、そのとき名前は別のシーケンスを指すか、何も指さない。その行は次のように伝える。

  ```text
  could not be read: another session dropped or replaced the sequence after the run began: plan again, which reads the sequence that the column owns then
  ```

### 削除がほかの行にすること

削除する行をほかの行が参照するテーブルには、件数の行のあとに、削除する行から離して、まとまりを置く。そのまとまりは、削除が外部キーを通じてほかにすることを示す。

```text
m.plan (sync, key: code)
  - code=legacy
  0 to insert, 0 to update, 1 to delete
  Through foreign keys, the deletion of this row also reaches other rows:
    1 row of t.orders (plan_id) references it through orders_plan_id_fkey, ON DELETE CASCADE, so the deletion deletes this row too.
      50000 rows of t.order_line (order_id) reference that row of t.orders through order_line_order_id_fkey, ON DELETE CASCADE, so the deletion deletes these rows too.
        2000 rows of t.line_note (line_id) reference those rows of t.order_line through line_note_line_id_fkey, ON DELETE CASCADE, so the deletion deletes these rows too.

m.plan_feature (sync, key: id)
  - id=2
  - id=3
  0 to insert, 0 to update, 2 to delete

Plan: 0 to insert, 0 to update, 3 to delete in 2 tables.
Through foreign keys, the deletions also delete 52001 rows.
```

まとまりの各行は、参照しているテーブル・その列・外部キーを挙げ、消える行を参照する行を数える。そして、PostgreSQL がそれらに何をするかを、キーの `ON DELETE` の動作に応じて示す。

| 動作 | 行の示すこと |
|---|---|
| `CASCADE` | the deletion deletes these rows too |
| `SET NULL` | the deletion sets the columns of these rows to NULL |
| `SET DEFAULT` | the deletion sets the columns of these rows to their defaults |
| `NO ACTION`、`RESTRICT` | the deletion fails while these rows reference them |

- カスケードが消す行も、続けてたどる。これはすべての段で続き、自分自身を参照するテーブルや循環もたどる。たどる処理の各ステップは、1つの段の1つの外部キーである。ステップは、前の段が消した行のうち、そのキーが参照するテーブルかそのパーティションにある行を参照する行を数える。どのステップがその行を消したかは問わない。
- ステップは、そうした行を消した前の段の最初のステップより、2文字深く字下げして置く。それを決めるのはたどる処理であり、キーがパーティションにあるときや、パーティションを参照するときのように、そのステップと別のテーブルを名指すときも同じである。`that row of` と `those rows of` は、キーが参照するテーブルを、そうした行の数に応じて挙げる。
- 自分自身を参照するテーブルや外部キーの循環を通じて、たどる処理が同じ外部キーを深い段でもう一度たどっても、その段には行を足さない。そのキーで数える行は、キーが最初に現れた上の行にまとめて数え、その行は段の数も示す。それらの段で消える行を参照する行は、その行の下で、キーごとに1行で数える。そうした行とその下の行は、削除が消すテーブルの行を参照すると示す。参照先の行を消す段が1つではないからである。同じテーブルの別の行のあとに続く 300 行の連なりは、次の2行になる。

  ```text
  app.plans (sync, key: code)
    - code=legacy
    0 to insert, 0 to update, 1 to delete
    Through foreign keys, the deletion of this row also reaches other rows:
      1 row of app.steps (plan_code) references it through steps_plan_code_fkey, ON DELETE CASCADE, so the deletion deletes this row too.
        299 rows of app.steps (after_id) reference rows of app.steps that the deletion deletes, through steps_after_id_fkey, ON DELETE CASCADE, at 299 levels, so the deletion deletes these rows too.
  ```

- 削除が複数の外部キーを通じてたどり着くテーブルには、キーごとに行を置く。2つの行の下に現れるキーには、それぞれの下に行を置く。
- 行は5つ目の位置より深くは置かず、それより深い行は5つ目に置く。それ以外では、行の位置はその行が始まる段である。ただし、段をまとめた行の下では、位置は段より浅くなる。行は、位置が始まる段を示さないときは、必ずその段を示す。1つのステップの行なら `at level 6`、複数のステップの行なら `at 3 levels from level 8` と示す。
- `SET NULL` と `SET DEFAULT` の行は、設定する列を挙げる。PostgreSQL 15 以降の列の一覧が挙げる列も同じである。変わる行から先はたどらない。
- どの外部キーもたどる。宣言したかどうかにかかわらずどのテーブルからでも、どのスキーマからでも、そのテーブル自身からでもたどる。テーブルの1つのパーティションを指すキーも、テーブルの上にあるパーティションテーブルを指すキーも同じである。件数は、照合キーではなく、外部キーの列で、そのキー自身の演算子と照合順序を使って結び付ける。キーの列と参照される列の照合順序が違うときは、PostgreSQL の動作が行を見つけるのと同じ照合順序で比べる。参照される列の照合順序が非決定的ならその照合順序を使い、そうでなければ参照する列の照合順序を使う。参照しているテーブルが宣言したテーブル自身・そのパーティション・その上にあるパーティションテーブルのどれかなら、その行のうち宣言したテーブルに属する行を、宣言したテーブルの行とみなす。そのため、外部キーをパーティションテーブルに定義してそのパーティションを宣言したときも、その逆のときも、宣言した行を宣言した行として数える。
- PostgreSQL 18 が許す `NOT ENFORCED` の外部キーは、削除のときに何もしない。PostgreSQL はその動作も検査も働かせないので、まとまりはそれを除く。
- 計画が自分で削除する行は数えない。計画が削除の前に別の行を指すように変える行も数えない。apply は削除より先に挿入と更新をするからである。上の例では、`m.plan_feature` の行が `ON DELETE CASCADE` で行 `legacy` を参照しているが、計画がそれらを自分で削除するので、削除する行として1回だけ数える。
- どの行も1回だけ数える。カスケードが消す行は、変わる行にも、削除を妨げる行にも数えない。2つの外部キーがたどり着く行は、最も浅い段の、最初の外部キーのもとで数える。2つのテーブルの削除がたどり着く行は、先に来るテーブルのものとして数える。
- 件数に行を足さない外部キーは除く。それを通じて参照する行がないとき、参照している行を計画が自分で削除するか別の行を指すように変えるとき、それを通じて参照する行をすべて前の行が数えたときである。そのため、消える行を参照する行があっても、その外部キーがまとまりにないことがある。
- テーブルの行を数えられないときは、件数のかわりにその理由を示し、その先はたどらない。

  ```text
  Rows of b.facts (kind) may reference it through facts_kind_fkey, ON DELETE SET NULL, but the role may not use schema b, so what the deletion does to them is not known.
  ```

  理由は、ロールがテーブルのスキーマを使えないこと、テーブル全体を読めないこと、参照される列を読めないことである。テーブルに行単位セキュリティがかかるときと、外部キーのトリガーが無効なときも同じである。トリガーが無効なら、PostgreSQL はその動作も検査も働かせない。

- `SET NULL` か `SET DEFAULT` が、別の外部キーの参照する列を変えるときは、その外部キーの `ON UPDATE` の動作がすることは分からないと、行が示す。動作が設定する列を読む格納される生成列は、それとともに変わる。そのため、その生成列を参照するキーも同じに扱う。

`Plan:` の行のあとには、すべてのテーブルをまとめた行を、事実ごとに1行ずつ置く。削除がさらに消し、変える行、削除を失敗させる行、そして波及が分からない外部キーであり、どのキーも1回だけ数える。まとまりの行の件数を足すと、これらの数になる。

```text
Plan: 1 to insert, 0 to update, 4 to delete in 3 tables.
Through foreign keys, the deletions also delete 126 rows and change 8 rows.
Through foreign keys ON DELETE NO ACTION or RESTRICT, 15 rows make the deletions fail.
What the deletions do through 6 foreign keys is not known.
```

計画は外部キーをたどるが、ほかのテーブルの行を消す、変える、または挿入するトリガー・ルール・コミットまで遅らせた制約トリガーはたどれない。その実行が発火させうるものは、名前を挙げる（[実行が発火させうるトリガー](#実行が発火させうるトリガー)）。
`kortopi.toml` の `allow_unplanned_changes` が、計画を超えて apply の書き込みが行を変えてよいテーブルを挙げるとき（[宣言のファイル](declaration.ja.md#計画を超えて変わってよいテーブル)）、外部キーの行のあとの多くとも3行が、次のようにそれを伝える。

```text
Plan: 0 to insert, 0 to update, 1 to delete in 1 table.
The writes may also delete, update, or insert rows of shop.category_labels and shop.totals beyond what the plan shows, which allow_unplanned_changes in kortopi.toml allows.
The database has no table shop.archive, which allow_unplanned_changes in kortopi.toml names.
A partition is checked with the partitioned table at the top of its tree, so allow_unplanned_changes in kortopi.toml does not cover partition audit.log_1 of audit.log: name audit.log instead.
```

- 1行目は、apply が計画を超えて変わることを許し、コミットのあとに報告するテーブルを挙げる。`--allow-delete` の有無は問わない（[kortopi apply](apply.ja.md#計画を超えて変わってよいテーブル)）。
- 2行目は、設定のテーブルのうちデータベースにないものを挙げる。これは誤りではない。スキーマの変更がそれを足すかもしれないからである。
- 3行目は、ツリーの最上位のパーティションテーブルを挙げずに設定が挙げたパーティションを挙げる。apply はその行を最上位のパーティションテーブルと一緒に数えるので、設定はそれを含まない。
- 各行はテーブルを多くとも5つ挙げ、ほかは `and 3 more tables` のように数える。
- 挿入・更新・削除する行のない計画は、これらの行をどれも出さず、これらの行は終了コードを変えない。
- この設定のテーブルについて、まとまりと外部キーの行が伝えるのは、外部キーだけがするはずのことである。それらが数える行を、トリガーが先に削除することがある。削除を失敗させると数えた行も同じであり、そのとき apply はコミットする。

削除が消す宣言した行や、削除が宣言した列を設定する宣言した行は、まとまりの行ではなく誤りである。計画は失敗し、その行と、それを宣言したファイルを挙げる（[kortopi apply](apply.ja.md#削除とぶつかる宣言した行)）。
モード `insert` のテーブルは、保存された行をキーだけで比べる。そのため、そこで保存された行が誤りになるのは、削除がそのキーの列を設定するときだけであり、ほかの列の変更はまとまりの行になる。
[kortopi apply](apply.ja.md#削除の安全策) は、削除の上限にこの件数を使う。参照される列の更新には件数を示さない。

### 実行が発火させうるトリガー

計画は、トリガー・ルール・イベントトリガーをたどれない。それらの関数はコードだからである。
トリガー・ルール・イベントトリガーが計画を超えて削除するか更新する行で、apply は止まる。それ以外にそれらがすることを、apply は保証しない（[kortopi apply](apply.ja.md#apply-が保証すること)）。
書き込む計画は、その実行が発火させうるものの名前を挙げる。場所は、計画をまとめる行、削除がほかの行にすることをまとめた行、`allow_unplanned_changes` のテーブルの行のあとで、宣言にない保存された行をまとめる出力の行の前である（[宣言にない保存された行](#宣言にない保存された行)）。

```text
Plan: 1 to insert, 1 to update, 1 to delete in 1 table.
Through foreign keys, the deletion also deletes 2 rows and changes 1 row.
The changes can fire these triggers and rules, and the plan does not show what they do:
  catalog.plans: plans_audit (INSERT, UPDATE, DELETE), plans_touch (UPDATE)
  billing.invoices, through a foreign key: invoices_stamp (UPDATE), rule invoices_redirect (UPDATE)
  billing.subscriptions, through a foreign key: subscriptions_log (DELETE)
The run can fire these event triggers, and the plan does not show what they do: ddl_audit (ddl_command_end), greet (login).
```

- 1行目は、その下の行が持つものに応じて、`these triggers`・`these rules`・`these triggers and rules` のどれかを言う。
- 続いて、実行がトリガーかルールを発火させうるテーブルごとに1行を置く。最初は計画が書くテーブルで、計画の順に置く。それぞれのあとに、独自のトリガーを持つそのパーティションをスキーマ・名前の順に置く。次に、外部キーだけが着くテーブルをスキーマ・名前の順に置き、`, through a foreign key` を付ける。計画が書き、外部キーも着くテーブルは、計画が書くテーブルの並びの中に1行だけ置き、両方の種類を書く。
- 1つの行は、そのテーブルのトリガーを名前の順に挙げる。PostgreSQL は、同じ種類のトリガーをこの順に発火させる。そのあとにルールを挙げ、それぞれに `rule` という言葉を付ける。それぞれの名前のあとには、それを発火させうる実行の書き込みの種類を、`INSERT`・`UPDATE`・`DELETE` の順に書く。
- 最後の行は、イベントトリガーを名前の順に挙げ、それぞれにそのイベントを付ける。SQL として出す計画は、この行を出さない（[スクリプトの読み方](#スクリプトの読み方)）。
- 一覧は切らない。名前はスキーマやテーブルの名前と同じように出し、出力の形に使う文字を含むときは二重引用符で囲む（[値と名前](#値と名前)）。
- 挙げる名前のない計画は、これらの行を出さない。ただし、名前がどこで止まるかを伝える行は、それだけでも出す（この節の最後で述べる）。挿入・更新・削除する行のない計画は、これらの出力の行をどれも出さず、名前も読まない。これらの行は終了コードを変えず、どれも `Plan:` や `Not declared:` で始まらない。

宣言したテーブルの書き込みについて、計画は次のものを挙げる。

- 計画が行を持つ書き込みの種類（`INSERT`・`UPDATE`・`DELETE`）ごとの、そのトリガー。apply は行のない種類の文を送らないので、その種類のトリガーは発火しない。
- 特定の列の `UPDATE OF` のトリガー。更新がそのどれかの列を設定するときに挙げる。apply は、値の変わらない列も含めて比べるすべての列を設定するので、そうした列のトリガーも挙げる（[kortopi apply](apply.ja.md#分かっている制限)）。SQL として出す計画は値の違う列だけを設定し、それらの列のトリガーを挙げる（[スクリプトの読み方](#スクリプトの読み方)）。格納される生成列は、それが読む列とともに変わる。そのため、生成列の `UPDATE OF` のトリガーも数える。
- 条件 `WHEN` を持つトリガー（発火しうるからである）と、チームが作った制約トリガー。
- 宣言したパーティションテーブルでは、すべての深さのパーティションの行トリガー。計画は、どのパーティションが行を受け取るかを知らないからである。パーティションの文トリガーは挙げない。PostgreSQL が発火させるのは、文が指すテーブルの文トリガーであり、そのパーティションの文トリガーではないからである。パーティションがパーティションテーブルから受け継いだトリガーは、1度だけ挙げる。挙げる先は、文が指すテーブルとそのパーティションのうち、そのトリガーを持つ最も上のテーブルである。
- 更新がパーティションテーブルのパーティションキーの列を変えるとき、PostgreSQL は削除と挿入で行を別のパーティションへ移しうる。そのときは、パーティションの `DELETE` と `INSERT` の行トリガーを、その種類で挙げる。式であるパーティションキーは、すべての更新で変わるものとして数える。

外部キーの動作については、次のものを挙げる。

- 削除をたどる処理（[削除がほかの行にすること](#削除がほかの行にすること)）がすべての段で出会う外部キーのうち、動作が書き込むものについて、その参照元のテーブルのトリガー。`ON DELETE CASCADE` では `DELETE` のトリガー、`SET NULL` と `SET DEFAULT` では `UPDATE` のトリガーである。`UPDATE OF` は、動作が設定する列に限る。
- PostgreSQL は、削除する行ごとに、そうした動作を参照元のテーブルへの文として実行する。その行を参照する行がないときも実行する。そのため、そうした外部キーのたびにテーブルの文トリガーを挙げる。行トリガーは、動作が変える行をたどる処理が数えるところでだけ挙げる。
- `SET NULL` か `SET DEFAULT` が行を別のパーティションへ移しうるところでは、計画の更新と同じく、パーティションの `DELETE` と `INSERT` の行トリガー。
- 計画の更新が値を変える列を参照し、動作 `ON UPDATE CASCADE`・`SET NULL`・`SET DEFAULT` を持つ外部キーごとに、その参照元のテーブルの `UPDATE` のトリガー。外部キーは、ほかのテーブルのものも、そのテーブル自身のものも含む。計画はそうした動作の行を数えないので、行トリガーも文トリガーも挙げる。`UPDATE OF` はキーの列に限る。キーの列が参照元のテーブルのパーティションキーにあるとき、またはパーティションキーが式であるときは、そのパーティションの `DELETE` と `INSERT` の行トリガーも挙げる。
- 名前は `ON UPDATE` の動作の参照元のテーブルで止まる。計画は `ON UPDATE` の動作をたどらないので、そうした動作が変える列か、その列を読む格納される生成列を参照する外部キーの先のトリガーは挙げない。そうした外部キーがあるときは、その外部キー自身の動作によらず、名前がどこで止まるかを伝える出力の行を出す。`SET NULL` か `SET DEFAULT` のステップが設定する列をほかの外部キーが参照するときと同じである（[削除がほかの行にすること](#削除がほかの行にすること)）。
- 参照元のテーブルのルール。動作の書き込みの種類について挙げる。宣言したテーブルのルールで、そのモードの書き込みが発火させるものは、代わりに計画を止める（[宣言のファイル](declaration.ja.md#ルールを持つテーブル)）。外部キーが着く宣言したテーブルは、そのモードがしない種類の書き込みのルールを持ちうる。そのルールは挙げる。

イベントトリガーは、そのイベントを実行が起こすときに挙げる。

- `ddl_command_start` と `ddl_command_end`。トリガーにタグがないか、タグが `CREATE TABLE`・`CREATE TABLE AS`・`DROP TABLE` のどれかであるときである。これらは、実行が一時テーブルのために送るコマンドである（[セッションに要るもの](#セッションに要るもの)）。
- `sql_drop`。トリガーにタグがないか、タグが `DROP TABLE` であるときである。
- `login`。PostgreSQL 17 以降にあり、実行の接続ごとに発火する。

行は、実行がそれらを発火させうると言う。実行が一時テーブルに `DROP TABLE` を送るのは、日付か時刻の型の列を持つ宣言したテーブルのときだけであり、行はそうした実行とほかの実行を区別しないからである。
ログインのトリガーは、計画がそれを挙げる時点ですでに発火している。それは独自のトランザクションで動くので、計画のロールバックはそれを取り消さない。削除をする apply の2つ目の接続では、もう1度発火する。
書き込む行のない計画は、イベントトリガーを挙げない。DDL のコマンドのトリガーはその一時テーブルについて発火しているが、その実行はロールバックで終わる。apply でも同じであり、トリガーが書いたものも一緒にロールバックされる。

計画は次のものを挙げない。

- 無効なトリガー・ルール・イベントトリガーと、`session_replication_role` が `replica` のセッションでだけ発火するもの（`ENABLE REPLICA`）。名前は、apply が求める `origin` のセッションのものである（[kortopi apply](apply.ja.md#session_replication_role)）。`ENABLE ALWAYS` で有効にしたものは挙げる。
- 外部キーを守る PostgreSQL のトリガー、`TRUNCATE` のトリガー、実行がしない種類の書き込みのトリガー。
- `table_rewrite` のようなほかのイベントのイベントトリガーと、タグがほかのコマンドを挙げるイベントトリガー。セッションの設定 `event_triggers` が `off` のときは、イベントトリガーは発火せず、どれも挙げない。この設定は PostgreSQL 17 以降にある。
- 動作のトリガーが無効な外部キーと、`NOT ENFORCED` の外部キー（PostgreSQL 18 以降にある）についてのもの。PostgreSQL はその動作を働かせない。
- 挙げたトリガーやルールがさらに発火させるものと、`ON UPDATE` の動作の先で発火するもの。後者は、その動作が変える列を参照する外部キーの動作である。

挙げる名前は、次の場合に、実際に発火するものより多くなる。

- 宣言したパーティションテーブルのすべてのパーティションの行トリガー。行が入るのはその一部である。
- `sql_drop` のイベントトリガーと、タグが `DROP TABLE` だけの DDL のコマンドのイベントトリガー。実行がテーブルを削除しない場合もある。
- パーティションの間の移動の行トリガー。行が移らない場合もある。
- `ON UPDATE` の動作が着くテーブルの行トリガー。変わる値を参照する行がない場合もある。波及が分からないステップのテーブルの行トリガーも同じである。
- 削除のトリガー。`--allow-delete` のない apply の計画では、apply が削除を省く。SQL として出す計画の冒頭のコメントでは、スクリプトが削除をコメントとして持つ。

たどる処理のステップの波及が分からないときも（ロールが参照元のテーブルを読めないときなど）、PostgreSQL は動作を働かせる。そのため、そのステップのテーブルの行トリガーと文トリガーを動作の種類で挙げ、その先のものは挙げない。名前がそこで止まることを、もう1行が伝える。この行は、前に名前がなくても出し、SQL として出す計画にもある。

```text
The changes can fire these triggers, and the plan does not show what they do:
  billing.invoices, through a foreign key: invoices_log (DELETE), invoices_stamp (DELETE)
Where the plan cannot tell what a foreign key reaches, the names of the triggers and the rules stop there.
```

名前が `ON UPDATE` の動作の先で止まるところでも、同じ出力の行を出す。上の外部キーの動作の一覧で述べたとおりである。

計画は、削除をたどる処理のあとに、自分のスナップショットの中で名前を読む。読む先はどのロールも読めるカタログであり、そのためにロックは取らない。
ほかのセッションが読み取りのあとに作るトリガーは挙げない。そのセッションが加える外部キーをたどらないのと同じである。

計画は、トリガー・ルール・イベントトリガーがすることを示さない。
apply の前に、それらのコードを読む。psql の `\d catalog.plans` はテーブルのトリガーとルールを一覧にし、`\dy` はイベントトリガーを一覧にし、`\sf` はトリガーが実行する関数を示す。
apply の計画も、書き込みの前に同じものを挙げる。`--allow-delete` がないときも挙げ、apply が省く削除のトリガーもほかと一緒に挙げる（[kortopi apply](apply.ja.md#出力の読み方)）。

### 値と名前

値は PostgreSQL が出力するとおりに示し、NULL は `NULL` と示す。
次の値は、Go のエスケープを使って二重引用符で囲む。空の値、`NULL` と読める値、空白・`=`・二重引用符・一重引用符・表示できない文字を含む値である。

| 計画での表示 | 値 |
|---|---|
| `value=NULL` | NULL |
| `value=""` | 空文字列 |
| `value="NULL"` | 文字列の `NULL` |
| `value=null` | 文字列の `null` |
| `value="two words"` | 空白を含む値 |
| `value="a=b"` | `=` を含む値 |
| `value="say \"hi\""` | 二重引用符を含む値 |
| `value="tab\there"` | タブを含む値 |
| `value="東京\u3000タワー"` | 全角の空白を含む値（空白として表示されない文字である） |
| `value=back\slash` | バックスラッシュを含む値（引用符は要らない） |
| `value="カ\u3099ス"` | Unicode の正規化形式 NFC でない値（前の文字と結合する文字はエスケープで示す） |
| `value="\u212b"` | NFC が `U+00C5`（`Å`）に置き換える記号 `U+212B`（エスケープで示す） |

NFC でない値は、端末では NFC の値と同じに表示されうる。2つの値は違うのに、ファイルが分解した形で持つ値について、計画は `name: ガス -> ガス` と示すことになる。分解した形は、エディタやファイルシステムによって書かれることがある。
そこで、そうした値は二重引用符で囲み、NFC が置き換える文字をエスケープで示す。前の文字と結合する文字（濁点 U+3099 や結合用のアクセントなど）と、それだけで NFC でない文字（`U+212B` や互換漢字など）である。`name: ガス -> "カ\u3099ス"` となる。
NFC の値は、これまでどおりに示す。

スキーマ・テーブル・列の名前も、空白・ドット・コンマ・コロンなど、出力の形に使う文字を含むときは、同じように引用符で囲む。

```text
"my schema"."Rooms.v2" (upsert, key: Code, 部屋)
  column "new, column": known after the schema is applied
```

NFC でない名前は、そうした値と同じく、二重引用符で囲んでエスケープを付けて示す。NFC の名前と見分けられるようにするためである。`shop."カ\u3099ス" (upsert, key: id)` となる。
NFC の名前は、これまでどおりに示す。

出力は色のないテキストであり、端末でも、CI のログでも、ファイルでも同じである。

## 計画を SQL として出力する

`kortopi plan --format sql` は、計画を SQL のスクリプトとして出力する。適用が実行する文に値を書き出したもので、kortopi なしで実行できる。
データベースを版管理のマイグレーションだけで変えるチームは、スクリプトをレビューし、マイグレーションに貼る。
計画はテキストのときと同じく同じセッションで立て、それ以上のものは要らない。

[出力の読み方](#出力の読み方)の3つのテーブルの計画を SQL にすると、次のようになる。

```sql
-- Written by kortopi from the data directory data, against the database app.
-- It is the difference at the moment of the plan: 3 to insert, 2 to update, 1 to delete in 3 tables.
-- Run the statements in one transaction.

-- These settings make the values below mean what they meant to the plan. SET LOCAL keeps them until the end of the transaction.
SET LOCAL client_encoding = 'UTF8';
SET LOCAL lc_monetary = 'C';
SET LOCAL xmloption = content;
SET LOCAL array_nulls = on;
SET LOCAL timezone_abbreviations = 'Default';

-- catalog.plans: 1 to insert, 1 to update
INSERT INTO "catalog"."plans" ("code", "name", "price") VALUES
  ('team', 'Team', '40.00');
UPDATE ONLY "catalog"."plans" SET "name" = 'Pro Plan', "price" = '25.00' WHERE "code" OPERATOR("pg_catalog".=) 'pro'::"pg_catalog"."text";

-- facility.room_types: 1 to insert, 1 to update
INSERT INTO "facility"."room_types" ("code", "name", "capacity") VALUES
  ('suite', 'Suite Room', '4');
UPDATE ONLY "facility"."room_types" SET "capacity" = '3' WHERE "code" OPERATOR("pg_catalog".=) 'twin'::"pg_catalog"."text";

-- facility.rooms: 1 to insert
INSERT INTO "facility"."rooms" ("id", "room_type", "note") VALUES
  ('103', 'suite', NULL);

-- The deletions, in the reverse order of the foreign keys. An apply makes them only with --allow-delete,
-- so they are comments here: remove the "-- " before every line of a statement to run it.

-- catalog.plans: 1 to delete
-- DELETE FROM ONLY "catalog"."plans" AS s USING (VALUES
--   ('legacy'::"pg_catalog"."text")
-- ) AS d ("code") WHERE s."code" OPERATOR("pg_catalog".=) d."code";
```

### スクリプトの読み方

- 冒頭のコメントは、スクリプトの出どころを示す。データのディレクトリと、名前だけのデータベースである。ホスト・ユーザー・パスワードは決して示さない。スクリプトは計画した時点の差分であり、その件数は計画の件数である。削除が外部キーを通じてほかにすることをまとめた行、`allow_unplanned_changes` の行（[削除がほかの行にすること](#削除がほかの行にすること)）、宣言にない保存された行をまとめた行も添える。設定がテーブルを含むときは、さらに次の1行が続く。

  ```text
  The script does not check or report what its writes change beyond the plan; an apply reports it, and counts its deletions against --max-delete.
  ```

  次に、スクリプトの文が発火させうるトリガーとルールを挙げる行と、名前がどこで止まるかを伝える行が、宣言にない保存された行をまとめた行の前に続く。`UPDATE OF` のトリガーは、スクリプトの更新が設定する列のものを挙げる（[実行が発火させうるトリガー](#実行が発火させうるトリガー)）。これらの行は、削除のトリガーと、削除が外部キーを通じてほかにすることのトリガーも挙げる。スクリプトは削除をコメントとして持つが、人が削除の文を実行すれば、それらのトリガーは発火する。名前を挙げる行のあとには、`The names are those of a session whose session_replication_role is origin.` の1行が続く。ヘッダーはイベントトリガーを挙げない。スクリプトの文は DDL のコマンドではないので、DDL のイベントを起こさない。ログインのトリガーは、スクリプトを実行するセッションが接続するときに発火し、そのセッションが何を実行するかによらない。

  冒頭のコメントのあとには、スキーマの変更を待つテーブルと列を、1行ずつコメントで示す。そのあとに、宣言にない保存された行を持つテーブルのグループをコメントで示す。挙げるテーブルは多くとも5つで、残りは1行で数える（[宣言にない保存された行](#宣言にない保存された行)）。
- コメントに続く5つの `SET LOCAL` の文は、スクリプトのリテラルの読み方を変える設定を、トランザクションの終わりまで固定する（[スクリプトの値](#スクリプトの値)）。スクリプトが `on_insert` の値を持つときは、コメントが「but those of on_insert」と添えて、それらの値を設定が固定しないことを示す。セッションは、それらの値を自分の設定で読む。
- 適用が循環の外部キーを遅らせるときは、`SET CONSTRAINTS ... DEFERRED` が続く（[kortopi apply](apply.ja.md#外部キーと循環)）。それは各キーを、それを定義するテーブルのスキーマで名指しする。宣言したパーティションがキーを持つパーティションテーブルも同じである。そのため、スクリプトを動かすロールにはそのスキーマの `USAGE` が要り、計画はそれを確かめない。スキーマのほかのテーブルが、同じ名前の遅らせられない制約を持てば、計画は適用と同じエラーで失敗する（[kortopi apply](apply.ja.md#同じ名前の制約)）。
- 適用が断る循環には、代わりにコメントが付く。それは循環のテーブルと各キーを1回ずつ挙げ、テーブルの行が互いを順に要するとき、順番によらず文の一部がそのキーで失敗すると伝える。
- テーブルは、適用の順に、参照されるテーブルから参照するテーブルへと続く。各テーブルの上には、件数のコメント1行を置く。テーブルの挿入する行には `INSERT` を1つ書き、各行をそれぞれ1行に置く。更新する行ごとに `UPDATE` を1つ書き、値の違う列だけを設定する。
- 削除はそのあとに、逆の順でコメントとして置く。テーブルごとに `DELETE` を1つ書き、その行のキーを1行に1つずつ挙げる（[削除](#削除)）。
- 最後にシーケンスが来る。その前には、文がすることを伝えるコメント行が並ぶ（[シーケンス](#シーケンス)）。各シーケンスには計画の行をコメントで置き、その下に apply が実行するのと同じ文を置く。スクリプトが動くとき、文はスクリプトの挿入と更新のあとで列の最大の値とシーケンスを読み、`nextval` で、100,000 個を超えて進めるときは `setval` で、シーケンスを列の先へ進める。すでに列の先にあるシーケンスは、そのままにする。計画より遅れてスクリプトが動き、その間にアプリケーションが値を取った場合がそうである。
- スクリプトは、計画したロールによる apply と同じことをし、そのロールで実行すればシーケンスで失敗しない。文が実行されるのは、apply が進めると計画が示したシーケンス、つまり計画したロールが読めて進められるシーケンスだけである。値を取れるがシーケンスを設定できないロールの文は `setval` を持たず、100,000 個を超える値が要るシーケンスはそのままにする。そのときの行は、列 `how` で `left: it needs setval, which the role of the plan may not run` と伝える。進める必要を示すほかの行と、計画が読めなかったシーケンスの行の下では、文をコメントにする。それは実行を許されたロールのためであり、上の行が計画と同じく理由を伝える。循環するシーケンスと上限が先に来るシーケンスには、コメントの行だけを置き、文は置かない。
- 名前はすべて二重引用符で囲む。PostgreSQL のある版でそのまま書ける名前が、別の版ではキーワードでありうるからである。ふつうのテーブルには適用と同じく `ONLY` を付け、パーティションテーブルには付けない。
- スキーマの変更を待つテーブルには文を書かない。スキーマの変更を待つ列は、そのテーブルの文から除く。
- `on_insert` の値を持つテーブルの `INSERT` は、宣言した列のあとにその列を挙げ、すべての行にその値を与える。文の前には、2行のコメントを置く。

  ```sql
  -- facility.rooms: 2 to insert, 1 to update
  -- on insert: created_at="now"  created_by="kortopi"  note=""  sort_order="0"
  -- The database reads the values of on_insert when the script runs, in the settings of its session: a value such as now is the time of the transaction that runs the script.
  INSERT INTO "facility"."rooms" ("name", "capacity", "created_at", "created_by", "note", "sort_order") VALUES
    ('annex', '10', 'now', 'kortopi', '', '0'),
    ('hall', '80', 'now', 'kortopi', '', '0');
  ```

することのない計画は、1行になる。

```sql
-- No changes: the database matches the declaration, so there is nothing to do.
```

計画にモード `insert` のテーブルか、宣言にない保存された行を持つテーブルがあれば、代わりに空の計画の行をコメントとして書く。

```sql
-- No changes: there is nothing to do.
-- A table of mode insert is compared by its key only, not by its values: notification.mail_templates.
-- geo.currency: 1 stored row is not declared, which mode upsert does not delete
-- Not declared: 1 stored row in 1 table, which mode upsert does not delete.
```

スキーマの変更を待つテーブルと列しかない計画は、冒頭のコメントと次の行になる。

```sql
-- There is no statement to run until the schema is applied.
```

スクリプトには `BEGIN` も `COMMIT` もない。トランザクションは、実行する人が決める。
スクリプトはそろってから標準出力に出すので、失敗した計画はそこに何も出さない。
`--exit-code` は、テキストのときと同じ終了コードを返す。

### スクリプトの実行

スクリプトは、計画が読んだデータベースに対して、計画のすぐあとに、1つのトランザクションで実行する。

```sh
kortopi plan --dir data --format sql > rows.sql
psql --single-transaction -v ON_ERROR_STOP=1 -f rows.sql
```

`--single-transaction` はファイルを1つのトランザクションで実行し、`ON_ERROR_STOP=1` は最初のエラーで止める。そのため、トランザクションはロールバックされる。
スクリプトの文は、それを実行するセッションの設定で動く。ただし、スクリプトが固定する `client_encoding`・`lc_monetary`・`xmloption`・`array_nulls`・`timezone_abbreviations` は別である。そのため、文が発火させる既定値とトリガーは、そのセッションの設定を見る。適用の書き込みも同じように自分のセッションの設定を見るが、固定したままにするのは `client_encoding` だけである（[kortopi apply](apply.ja.md#書き込みの設定)）。対象は、`money` の値を表示するトリガーと、`xml` の断片・配列のテキスト・タイムゾーンの略称を読むトリガーである。これらは、スクリプトのもとでは `lc_monetary` の `C`、`xmloption` の `content`、`array_nulls` の `on`、`timezone_abbreviations` の `Default` を見る。適用のもとでは、セッションの値を見る。PostgreSQL 18 では、`TimeZone` のタイムゾーンの略称が組より先に来るが、スクリプトは `TimeZone` を固定しない。
スクリプトが固定する設定はトランザクションの終わりまで続く。そのため、マイグレーションの残りのように、同じトランザクションでスクリプトのあとに動く SQL も、自分の値をその設定で読む。
版管理のマイグレーションの道具は、ふつう各ファイルをそれぞれのトランザクションで実行する。使う道具がそうするかを確かめる。
`SET LOCAL` の文には、そのトランザクションが要る。トランザクションの外では、警告を出すだけである。
`SET LOCAL client_encoding` が効くのは、クライアントがそのあとに別のメッセージとして送る文である。`psql` はそう送る。スクリプト全体を1つのメッセージで送るクライアントでは、スクリプトはすでにそのクライアントの符号化方式で読まれている。そのため、そうしたクライアントは `client_encoding` を UTF8 にして接続する必要がある。データベースのドライバーは、ふつうそうする。

スクリプトのあとの `kortopi plan --exit-code` は、コメントのまま残った削除と、トリガーやルールが宣言と違うものにした値を示す。
宣言にない保存された行も数え直すが、それ自体は終了コードに表れない（[宣言にない保存された行](#宣言にない保存された行)）。
コメントのまま残ったシーケンスの進め方は示さない。計画も apply も、列に書く値があるときにだけシーケンスを示し、その値はスクリプトがすでに書いたからである。
スクリプトは、それを実行するロールで計画する。そうすれば、スクリプトはそのロールが進められるシーケンスをすべて進める。それでもコメントのまま残る文は、スクリプトのあとで、その進め方を許されたロールが、その文のコメントの印を外して実行する。列の値の手前に残ったシーケンスから値を取る挿入は、一意な列では重複したキーで失敗することがある。

### 削除

削除はコメントである。その文のどの行も、コメントの印 `--` で始まる。
適用がこれらの行を削除するのは `--allow-delete` のときだけである（[kortopi apply](apply.ja.md#削除の安全策)）。同じく、スクリプトがそれらを削除するのは、その印を外したときだけである。
テーブルの削除がほかにすることのまとまり（[削除がほかの行にすること](#削除がほかの行にすること)）は、そのテーブルの削除の上にコメントとして置く。
印を外す前に、それを読む。スクリプトの中には、`--max-delete` を当てはめるものも、行を数え直すものもない。

### スクリプトの値

値はどれも文字列リテラルである。PostgreSQL は、それを受け取る列の型で読む。NULL は `NULL` と書く。
リテラルは、どのセッションでも同じに読める。

- そのテキストは、計画の設定で PostgreSQL が出力するとおりの値である（[値の比べ方](comparison.ja.md#セッションの設定)）。それは、ほかの設定でも同じに読める形である。日付は `YYYY-MM-DD`、`timestamptz` はオフセット付き、間隔は符号の要るフィールドすべてに符号付き、`bytea` は16進、浮動小数点数は同じ値に読み戻せる最短のテキストである。
- バックスラッシュも制御文字も含まないテキストは、標準の文字列 `'...'` にする。これは、`standard_conforming_strings` がどうであれ同じに読める。
- それ以外のテキストは、エスケープ文字列 `E'...'` にし、制御文字はエスケープで書く。そのため、リテラルはいつも1行である。

| 値 | スクリプトでの形 |
|---|---|
| NULL | `NULL` |
| 空文字列 | `''` |
| 文字列の `NULL` | `'NULL'` |
| `it's` | `'it''s'` |
| バックスラッシュ（`a\b`） | `E'a\\b'` |
| 2行とタブ | `E'two\nlines\tand a tab'` |
| `bytea`（`\x6869`） | `E'\\x6869'` |

行を探すキーは、型のスキーマを添えて列の型へキャストし、計画が行を照合する演算子で比べる。演算子にもスキーマを添える。そのため、検索パスにかかわらず、計画が照合したとおりに行が見つかる。

```sql
"code" OPERATOR("pg_catalog".=) 'pro'::"pg_catalog"."text"
```

`on_insert` の値は、計画が出力した値ではなく、`kortopi.toml` に書いた文字列である（[挿入のときだけ設定する値](#挿入のときだけ設定する値)）。
PostgreSQL はそれを、スクリプトの実行時に、実行するセッションの設定で読む。`now` は計画の時刻ではなく、そのトランザクションの時刻になる。また、オフセットのないタイムスタンプのように意味が設定に左右される値は、apply とは違う値として読まれることがある。apply は、計画が固定する設定でその値を読むからである。
PostgreSQL 18 では、こうした値の中のタイムゾーンの略称を、まずそのセッションの `TimeZone` のタイムゾーンの略称として読む。`on_insert = { at = "2026-01-01 00:00:00 CST" }` は、`Asia/Shanghai` で動くスクリプトでは中国標準時として UTC の `2025-12-31 16:00:00` になる。適用では、アメリカの中部標準時として UTC の `2026-01-01 06:00:00` になる。
こうした値は、どのセッションでも同じに読めるように書く。タイムスタンプには略称でなくオフセットを付け、日付は `YYYY-MM-DD` で書く。

リテラルの読み方を変える設定のうち5つは、どんなリテラルにも運べない。

- `client_encoding`：ASCII でないテキストの読み方を決める。
- `lc_monetary`：`money` の読み方を決める。
- `xmloption`：文書全体でなく断片である `xml` の値の読み方を決める。
- `array_nulls`：NULL の要素を持つ配列の読み方を決める。off なら、`{a,NULL}` を `a` とテキスト `NULL` の配列と読む。
- `timezone_abbreviations`：紀元前の日付や時刻の読み方を決める。PostgreSQL は、語を自分の語より先にタイムゾーンの略称の中から探し、サーバーが持つ略称の組は `BC` を略称にできる。PostgreSQL の同梱する組には、そうするものはない。

スクリプトは、計画が値を読んだときと同じに、それらを `SET LOCAL` で固定する。
値の読み方を変えるほかの設定は、スクリプトのリテラルの意味を変えないので、スクリプトは手を付けない。`DateStyle`・`IntervalStyle`・`TimeZone`・`standard_conforming_strings` がそうである。
`backslash_quote`・`lc_numeric`・`lc_time`・`default_text_search_config` も同じである。
kortopi のテストを動かすサーバーには C と en_US のロケールしかなく、どちらも `money` を同じに書く。そのため、テストが示すのは、`lc_monetary` の固定がそこで害にならないことだけである。

`search_path` は、ある種類の値だけを変える。データベースのオブジェクトを名前で指す型の値であり、`regclass`・`regtype`・`regproc`・`regconfig` などがそうである。配列・ドメイン・複合型の中でも同じである。
計画は検索パスを `pg_catalog` にして読むので、`pg_catalog` のオブジェクトをスキーマなしで出力する。スクリプトを実行するセッションは、その名前を自分の検索パスで読む。
スクリプトはパスを固定しない。文の既定値とトリガーは、適用のものと同じく、そのパスで動くからである。
例を挙げる。スキーマ `s` に `s.text`・`s.pg_class`・`s.english`・`s.now()` があるとする。スクリプトは、`regtype`・`regclass`・`regconfig`・`regproc` の列に `'text'`・`'pg_class'`・`'english'`・`'now'` を書く。`PGOPTIONS='-c search_path=s,pg_catalog'` のもとでは、それらは `s.text`・`s.pg_class`・`s.english`・`s.now` になる。適用は `pg_catalog` のオブジェクトを書き、次の計画はその違いを示す。
そうした値を持つスクリプトは、既定の `"$user", public` のように、`pg_catalog` より前にスキーマを挙げない検索パスで実行する。

正しい UTF-8 でない値は、UTF-8 のスクリプトには書けないので、エラーである。そうした値は、符号化方式 `SQL_ASCII` のデータベースなら持てる。

```text
kortopi: write the plan as SQL: table s.t: column "v" holds a value that is not valid UTF-8, which the encoding of the database allows: the SQL that kortopi writes is UTF-8, so correct the value in the database
```

### スクリプトがしないこと

スクリプトは、適用と同じ変更を同じ順にする。ただし、適用が文の前後ですることはしない。

- ロックを取らない。そのため、同時に動く適用を待たない。
- 各文が書く行の数を計画と照らし合わせず、適用のようにコミットの前に宣言したテーブルをもう一度比べることもしない（[kortopi apply](apply.ja.md#書き込みの行数)）。トランザクションは実行する側のものであり、kortopi は文とそのコミットの間に手順を挟めないからである。行が計画と違うデータベースでは、行の見つからない更新や削除は、エラーなしに何も変えない。挿入がキーで失敗することもある。文のすることを変えるトリガーや、計画のあとに作られたルール、たとえば宣言した値を書き換えるトリガーにも、次の計画まで気づかない。計画のときにあるルールは、計画を止める（[宣言のファイル](declaration.ja.md#ルールを持つテーブル)）。
- `--max-delete` を当てはめず、挿入と更新のあとで削除の外部キーをもう一度たどることも、削除がしたことを確かめることもしない。書き込みが計画を超えて変えたものも確かめず、`allow_unplanned_changes` のテーブルでそれを報告もしない。
- 更新は値の違う列だけを設定する。そのため、要るのはそれらの列に対する `UPDATE` だけであり、`UPDATE OF` のトリガーもそれらの列でしか発火しない。
- apply と違い、スクリプトを実行するセッションの `session_replication_role` を確かめない。冒頭のコメントの名前は、`origin` のセッションに当てはまる。`replica` のセッションは、`ENABLE REPLICA` か `ENABLE ALWAYS` で有効にしたトリガーとルールだけを発火させ、外部キーの動作を働かせない。
- 1つの文で1行を更新する。適用は、テーブルの行を1つの文で更新する。PostgreSQL は、遅らせていない外部キーと、遅らせていなくても `DEFERRABLE` な一意制約を、各文の終わりに検査する。そのため、テーブルのすべての行が変わって初めて成り立つ変更は、適用では動き、スクリプトでは失敗する。そうした一意制約の値を2つの行で入れ替える変更や、同じテーブルのほかの行が参照する値（親カテゴリのコードなど）をその参照と一緒に変える変更である。1つのトランザクションで実行すれば、スクリプトは失敗し、何も変えない。対処は2つある。apply を実行するか、制約を `DEFERRABLE` と宣言し、更新より前の `SET CONSTRAINTS ... DEFERRED` によって、スクリプトのトランザクションの中で遅らせるかである。遅らせられない一意制約は行ごとに検査される。そのため、その値の入れ替えは適用でもできない。
- 順序と遅らせるキーは、`--allow-delete` のある適用と同じく削除も数えて決める。そのため、削除のコメントを外しても、スクリプトの順序は正しいままである。
- 適用が拒む外部キーの循環も、エラーにしない。そのテーブルは名前の順に置き、その上にコメントを置く。コメントは、どの外部キーで文が失敗しうるかを示し、そのどれかを `DEFERRABLE` にするように示す。削除があるときだけ適用がその循環を拒むなら、コメントは、`--allow-delete` のある適用はそれを拒み、ない適用は拒まないと示す。

参照が環境ごとに違う ID、たとえば参照される行の UUID を持つ宣言では、スクリプトはそれらの ID が同じ場所でしか動かない（[ADR-0020](../adr/ADR-0020-runnable-sql-instead-of-generated-migrations.ja.md)）。

## エラー

計画は標準出力に出す。エラーは、1つのエラーにつき1行ずつ、`kortopi: <message>` として標準エラー出力に出す。例外は接続の失敗で、接続の試みごとにも1行を出す（[データベースへの接続](#データベースへの接続)）。
失敗した計画は、標準出力に何も出さない。ただし、計画の書き込みそのものが失敗したときは、計画の一部がそこに残ることがある。

標準出力に書けない計画は、`--exit-code` でも終了コード 1 で終わり、書き込みのエラーを出す。満杯のデバイスや、読み手がいなくなったパイプに書くときがそうである。後者の例は、`kortopi plan | head` の `head` が終わったあとである。

```text
kortopi: write the plan: write /dev/stdout: broken pipe
```

`write /dev/stdout:` のあとの言葉はシステムのものであり、Linux と macOS では `broken pipe` である。Windows では別の言葉になる。
計画は1回の書き込みである。読み手が終わる前にパイプが丸ごと受け取った計画は、これまでどおりに終わる。パイプが受け取りきる前に読み手が去った計画は失敗する。
読み手が終わったあとに書いた計画や、パイプに収まらない大きさで、読み手が全部を読む前に終わった計画がそうである。`head` は、先頭の数行を読むとそのように終わる。

kortopi は、次の順に検査する。

1. `kortopi.toml` と宣言のファイルを読み、`--schema` で計画を絞る。ここでの誤りは、データベースへ接続する前に報告し、最初の誤りで計画を止める。
2. 接続してカタログを読み、テーブルごとに照合キー・宣言した列・モードを検査する。パーティションをその上にあるパーティションテーブルと一緒に宣言していないことも検査する。宣言した名前がデータベースの名前と空白・大小・Unicode の正規化形式だけで違っていないこと、apply の文を書き換えるルールをどのテーブルも持たないこと（[宣言のファイル](declaration.ja.md#ルールを持つテーブル)）も検査する。`--no-pending` があれば、宣言したテーブルと列がすべてデータベースにあることも検査する。`on_insert` の列も検査し、その値を PostgreSQL に読ませる。すべてのテーブルのすべての誤りを、まとめて報告する。一意キーがあっても、行を照合できないときは、エラーがそのキーと理由を示す。そのインデックスが列とは違う照合順序を使うとき・列の型の既定とは違う演算子クラスを使うとき・部分的なとき・式を持つとき・有効でないときと、キーが `DEFERRABLE` のときである。インデックスが有効でない主キーも、エラーが理由とともに示す（[宣言のファイル](declaration.ja.md#行を照合できないキー)）。外部テーブルをパーティションに持つテーブルのエラーは、どんなキーがあっても、キーの代わりに、そのテーブルがキーを持てないことを示す。
3. テーブルを1つずつ読み込んで比べる。最初のエラーで計画を止める。権限の不足・行単位セキュリティ・列の受け付けない値・2つの行が持つキー・キーや NOT NULL の列の NULL がこれにあたる。日付や時刻の列の現在の時刻を表す語、計画が始まったあとにほかのセッションが変えたテーブル（[実行中のスキーマの変更](#実行中のスキーマの変更)）、データベースのほかのエラーも同じである。
4. 各テーブルの挿入する行が、`NOT NULL` で既定値のないどの列にも値を得られることを検査する。宣言も `on_insert` も挙げないそうした列は誤りである。すべてのテーブルの誤りをまとめて報告し、手順 3 のエラーで計画が止まったときは、そのエラーより前に置く。
5. 削除する行があるときは、それを参照する外部キーをたどる。削除が消す宣言した行や、削除が宣言した列を NULL か既定値にする宣言した行は誤りであり、手順 4 の誤りと一緒に報告する（[kortopi apply](apply.ja.md#削除とぶつかる宣言した行)）。
6. `--format sql` のときは、外部キーを読んでスクリプトを書く。ここでのエラーは `write the plan as SQL:` で始まる。

よくある誤りとそのメッセージは、[宣言のファイル](declaration.ja.md#よくある誤り)にある。

kortopi が自身の不具合でクラッシュすると、計画は終了コード 1 で終わる。エラーは `kortopi: internal error:` で始まり、不具合の報告のために、クラッシュのスタックがそのあとに続く。最後の行は `kortopi: the plan was stopped, and the database is as it was` である。
kortopi が報告できないクラッシュは、Go のランタイムの報告だけを出し、計画を Linux と macOS では 134 で終える。Windows、kortopi が始まる前、そしてそうしたクラッシュのために kortopi がする準備をシステムが拒む場合は 2 で終える（[スクリプトから kortopi を実行する](automation.ja.md#kortopi-のクラッシュ)）。

## 終了コードとずれ

| 終了コード | 意味 |
|---|---|
| 0 | 計画を立てた。`--exit-code` があるときは、適用するものもない。つまり、データベースは宣言と一致している。ただし、計画が比べないモード `insert` のテーブルの値は除く。モード `upsert` と `insert` のテーブルが宣言を超えて持つ保存された行も除く。計画はそれを数え、そのモードはそれを削除しない。 |
| 1 | 計画が失敗した。フラグの誤り、宣言の誤り、`--no-pending` があるときのデータベースにないテーブルや列、計画の間にほかのセッションが変えたテーブル、データベースのエラー、書けなかった標準出力、割り込み、kortopi が報告するクラッシュを含む。 |
| 2 | `--exit-code` のときだけ使う。計画が空でない。 |

kortopi が報告できないクラッシュは、代わりに Go のランタイムの終了コードを与える。Linux と macOS では 134 である。Windows と、そうしたクラッシュのために kortopi がする準備をシステムが拒む場合は 2 である。ランタイムの開始のときのクラッシュも、どのプラットフォームでも 2 を与える（[スクリプトから kortopi を実行する](automation.ja.md#kortopi-のクラッシュ)）。

`--exit-code` がなければ、変更を示した計画も 0 で終わる。そのため、マスタデータを変えるプルリクエストが、自分の計画で失敗することはない。

`--exit-code` があれば、計画でずれを検出できる。挿入・更新・削除する行が1つでもあるか、スキーマの変更を待つテーブルや列があれば、終了コードは 2 になる。
`--no-pending` もあれば、そうしたテーブルや列での終了コードは、代わりに 1 である。
`--format sql` でも、終了コードは同じである。
モード `upsert` か `insert` のテーブルが持ち、宣言にない保存された行は、終了コードの上ではずれではない。そのモードはその行をどれも削除しないので、それは計画の変更ではない。代わりに、計画がそれを行で数える（[宣言にない保存された行](#宣言にない保存された行)）。
計画がその行を数えられなかったときも、終了コードは同じである。
データベースを main ブランチの宣言と比べる定期実行は、次のように計画をログに出して3つの結果を見分ける。その行をまとめる行も探せる。

```sh
status=0
kortopi plan --dir data --exit-code > plan.txt || status=$?
cat plan.txt
case "$status" in
  0) echo "there is nothing to apply" ;;
  2)
    if grep -q '^Plan: ' plan.txt; then
      echo "the database has drifted from the declaration"
    else
      echo "the check failed"
    fi
    ;;
  *) echo "the check failed" ;;
esac
if grep -q '^Not declared:' plan.txt; then
  echo "tables of mode upsert or insert hold stored rows that the declaration lacks"
fi
```

定期実行は、`Plan:` で始まる計画の要約の行があるときだけ、終了コード 2 をずれとして読む。空でないテキストの計画はこの行を必ず出し、計画を 2 で終えるクラッシュ（Windows でのもの、ランタイムの開始のときのもの、またはクラッシュのために kortopi がする準備をシステムが拒むときのもの）はこの行を決して出さない。
`|| status=$?` は、`set -e` のシェルが終了コード 2 で止まらないようにする。`grep` が行を見つけないときも、シェルは止まらない。その `grep` は `if` の条件だからである。
失敗した計画はエラーを標準エラー出力へ出す。定期実行のログは、そのエラーもそのまま含む。

SQL としての計画は、`Plan:` の行を出さない。そのスクリプトは、計画が空でなければ行 `-- Written by kortopi` で始まり、空なら `-- No changes` で始まる（[計画を SQL として出力する](#計画を-sql-として出力する)）。そのため、定期実行は代わりにこの最初の行を探す。

```sh
status=0
kortopi plan --dir data --exit-code --format sql > plan.sql || status=$?
cat plan.sql
case "$status" in
  0) echo "there is nothing to apply" ;;
  2)
    if grep -q '^-- Written by kortopi' plan.sql; then
      echo "the database has drifted from the declaration"
    else
      echo "the check failed"
    fi
    ;;
  *) echo "the check failed" ;;
esac
```

この振る舞いの理由は、[ADR-0016](../adr/ADR-0016-plan-by-reading-the-target-database.ja.md)・[ADR-0020](../adr/ADR-0020-runnable-sql-instead-of-generated-migrations.ja.md)・[ADR-0021](../adr/ADR-0021-cli-with-subcommands.ja.md)・[ADR-0024](../adr/ADR-0024-plan-in-one-rolled-back-transaction-and-print-what-differs.ja.md)・[ADR-0029](../adr/ADR-0029-print-the-plan-as-sql-in-the-order-of-an-apply.ja.md)・[ADR-0031](../adr/ADR-0031-stop-on-rows-declared-twice-and-near-names-and-claim-only-what-was-compared.ja.md)・[ADR-0034](../adr/ADR-0034-let-a-plan-stop-on-every-name-that-the-database-lacks.ja.md)・[ADR-0038](../adr/ADR-0038-stop-on-a-rule-of-a-table-that-an-apply-would-write-through.ja.md)・[ADR-0039](../adr/ADR-0039-plan-and-guard-the-whole-effect-of-deletions.ja.md) にある。そのあとの決定は、[ADR-0046](../adr/ADR-0046-count-the-stored-rows-that-the-declaration-lacks-in-modes-that-delete-no-row.ja.md)・[ADR-0050](../adr/ADR-0050-sum-up-the-levels-that-repeat-a-foreign-key-in-one-line-of-the-plan.ja.md)・[ADR-0051](../adr/ADR-0051-let-the-settings-name-the-tables-that-the-deletions-of-an-apply-may-change-beyond-its-plan.ja.md)・[ADR-0057](../adr/ADR-0057-pin-in-the-plan-as-sql-every-setting-that-no-literal-can-carry.ja.md)・[ADR-0068](../adr/ADR-0068-report-a-crash-with-status-1-and-its-outcome-and-end-the-others-with-sigabrt-and-no-core-file.ja.md) にある。

<!-- i18n-source: plan.md sha256:cdf44f72efc6e8e935506947d211c8402916a3dd6b6c7fb1b594e67bda2102b8 -->
