---
status: accepted
date: 2026-12-01
---

# ADR-0062: sslmode と sslrootcert を libpq と同じに読み、ルート証明書なしにはサーバーを検証しない

## 背景と課題

ADR-0021 は、接続を libpq の環境変数から読むと決めた。チームが `psql` や `pg_dump` のために持っている設定が、kortopi にもそのまま使えるようにするためである。
ドライバー（ADR-0025）は `PGSSLMODE` と `PGSSLROOTCERT`、およびサービスの同じキーワードを読む。しかし、次の2点で、kortopi での意味は libpq での意味と違っていた。

- `sslmode` が `verify-ca` か `verify-full` で、ルート証明書のファイルがないとき、ドライバーはシステムの認証局に対してサーバーを検証し、そのどれかがサーバーの証明書に署名していれば接続した。
  ファイルがないとは、`PGSSLROOTCERT` が指すファイルも既定の `~/.postgresql/root.crt` もないことである。
  libpq はこのとき接続を拒み、`root certificate file ".../root.crt" does not exist` と告げる。そして、ファイルを用意するか `sslrootcert=system` を使うか `sslmode` を変えるよう勧める。
- `sslrootcert=system` のとき、ドライバーはどの `sslmode` も、`disable` さえも `verify-full` に変えた。
  libpq はバージョン 16 から、`system` を `verify-full` とだけ組み合わせることを許す。どの設定も `sslmode` を与えなければ `verify-full` が既定になる。
  ほかの `sslmode` はすべて拒む（`weak sslmode "require" may not be used with sslrootcert=system (use "verify-full")`）。

利用者向けの説明は、1点目を libpq との違いとして述べていた。
これを決めた記録はなく、振る舞いはドライバーから来ていた。

パイプラインは、PostgreSQL のプログラムと kortopi のために `PGSSLMODE=verify-full` を一度だけ設定する。
新しいジョブの実行役や、ホームディレクトリのないコンテナのようにルート証明書のファイルがないとき、PostgreSQL のプログラムは止まるが、kortopi は続けてシステムのすべての認証局を信頼していた。
`verify-full` では、それらの認証局のどれかが名前を証明したサーバーを受け入れた。
`verify-ca` は証明書の連鎖を確かめ、名前は確かめないので、それらのどれかが証明書に署名したサーバーなら、どれでも受け入れるはずだった。

libpq にサーバーをより厳しく確かめさせるほかの設定は、kortopi では何もしなかった。ドライバーは `PGSSLCRL`・`PGSSLCRLDIR`・`PGSSLMINPROTOCOLVERSION`・`PGSSLMAXPROTOCOLVERSION`・`PGREQUIRESSL` を読まない。
サービスの同じキーワードは、セッションの設定としてサーバーに送る。サーバーはそれを拒む。
さらに、ドライバーがサービスファイルを読むモジュールは、1つのサービスの2つのセクションのうち後のものを、1つのキーワードの2つの値のうち後のものを残す。libpq は前のものを残す。

TLS の設定は、kortopi で libpq と同じ意味を持つのか。

## 判断の基準

- libpq の環境変数は、その意味を保つ（ADR-0021）。パイプラインが一度与えた設定は、kortopi でも PostgreSQL のプログラムでも同じ意味を持つ。
- サーバーの検証を求める設定は、利用者が指定したものより多くを信頼しない。より厳しい確認を求める設定は、黙って捨てられない。
- kortopi が拒む設定は、サーバーに何も送らない。
- エラーは、kortopi が探したファイルを挙げ、何をすればよいかを告げる。

## 検討した選択肢

- sslmode と sslrootcert を、kortopi のコードで libpq と同じに読む
- ドライバーのすることを保ち、それを説明に書く
- ドライバーを変える

## 決定

採用：「sslmode と sslrootcert を、kortopi のコードで libpq と同じに読む」。そうして初めて、設定が kortopi と `psql` で同じ意味を持つからである。しかも、ルート証明書のファイルがなければ、検証を求めた利用者の期待どおりに実行は止まり、信頼する範囲をシステムのすべての認証局に広げることがない。

決まりは、libpq 16・17・18（`fe-connect.c` と `fe-secure-openssl.c`）に従う。

kortopi が読むもの：

- kortopi は、`PGSERVICE` が指すサービス（環境変数に優先する）から、次のキーワードを読む。`sslmode`・`sslrootcert`・`sslcrl`・`sslcrldir`・`ssl_min_protocol_version`・`ssl_max_protocol_version`・`sslnegotiation` である。次に、libpq と同じく対応する変数から読む。`PGSSLMODE`・`PGSSLROOTCERT`・`PGSSLCRL`・`PGSSLCRLDIR`・`PGSSLMINPROTOCOLVERSION`・`PGSSLMAXPROTOCOLVERSION`・`PGSSLNEGOTIATION` である。`PGSSLMODE` もサービスも `sslmode` を設定しないとき、`1` で始まる `PGREQUIRESSL` の値は `require` を与える。空の `sslrootcert` は、どのファイルも指さない。
- どの設定もファイルを指さないとき、ルート証明書のファイルは libpq の既定のものである。ホームディレクトリの `.postgresql/root.crt` である。ホームディレクトリは `HOME` で、`HOME` が設定されていないときは、Go のランタイムの読むユーザーデータベースが示すものである。Windows では、利用者のアプリケーションデータのディレクトリの `postgresql\root.crt` である。libpq はそのディレクトリをシステムに問い合わせ、kortopi は `APPDATA` を読む。プロセスの環境が変えていなければ、`APPDATA` はそのディレクトリを指す。既定の証明書失効リストは、同じディレクトリの `root.crl` である。
- kortopi は、これらの設定と ADR-0060 のパスワードのために、接続ごとに1回、ドライバーより前にサービスファイルを読む。どのファイルを読むかは、ドライバーと同じに決める。
- 通常のファイルでないサービスファイル（シェルの `PGSERVICEFILE=<(...)` が与えるパイプなど）は、何かがそれを読む前に実行を止める。ドライバーがそれをもう一度読めば、空か、書き手を待ち続けるので、ドライバーがどの設定で接続するかを kortopi は知りえないからである。これは ADR-0060 の1点を変える。ADR-0060 の決まりのうち、通常のファイルでないサービスファイルをドライバーだけに任せるという文は、もう成り立たない。その確認の方法のうち、パイプのサービスファイルについての `TestHostPasswordsOfAPipe` の文も同じである。そうして接続していた構成（`psql` はそれで接続する）は止まるようになるので、サービスは通常のファイルで与える。
- kortopi は、サービスを libpq の `parseServiceFile` と同じに読む。行ごとに読み、行の両端の空白は行に含めない。サービスの最初のセクションを読み、そのセクションは `[` で始まるあとの行で終わる。その中の各行は最初の `=` で分け、`=` の前後の空白は残し、キーワードの最初の値を取る。kortopi は、ドライバーがサービスファイルを読むモジュールでも同じファイルを読む。このモジュールは、`[` で始まり `]` で終わる行でだけセクションを終える。`=` の前後の空白を取り除き、同じ名前の最後のセクションと、キーワードの最後の値を残す。2つの読み方がサービスに違う設定を与えるときは、kortopi は何かを送る前に止まる。片方にしかないキーワードや、違う値がそれにあたる。エラーは1つで、サービス・ファイル・キーワードを挙げ、値は挙げない。値がパスワードのこともあるからである。libpq がファイルで止まるところでは、kortopi も止まり、その行を挙げる。1023 バイト以上の行、サービスの中の `=` のない行、`service` を設定する行である。モジュールだけが止まるところでは、kortopi はモジュールのエラーで止まり、`psql` は接続する。どのセクションよりも前の行と、別のサービスの `=` のない行である。libpq は別のサービスの行を解析しない。ドライバーも、そこで止まる。TLS の設定と ADR-0060 のパスワードは、libpq の読み方から取る。テストは、次の場合を名前で挙げる。繰り返すセクション・違う値で繰り返すキーワード・`[` で始まり `]` で終わらない行・`[` の前の空白・`=` の前後の空白・どのセクションよりも前の行・別のサービスの `=` のない行である。

kortopi が、何かを送る前に拒むもの：

- `sslmode` が `verify-ca` か `verify-full` で、ルート証明書のファイルがないとき、kortopi は止まる。エラーは、kortopi が探したファイルを挙げる。そして、認証局の証明書を `PGSSLROOTCERT` で指定するか、`verify-full` とともに `PGSSLROOTCERT` を `system` にするか、サーバーを検証しない `sslmode` を選ぶよう告げる。
  この決まりは、一覧のホストのどれかに TCP で届くときに当てはまる。TLS のない Unix ソケットでは、libpq は何も検証せず、kortopi も検証しない。kortopi はどのホストを試すよりも前に決めるので、Unix ソケットと TCP のホストを含む一覧（`PGHOST=/var/run/postgresql,db.example.test` など）を拒む。libpq は、できればソケットで接続する。
- `sslrootcert=system` は、`sslmode` が `verify-full` のときシステムの認証局を信頼し、`verify-full` がその既定である。libpq と同じく、ほかの `sslmode` では kortopi は止まる。Unix ソケットでも同じである。
- `require`・`verify-ca`・`verify-full` 以外の `sslmode` と組み合わせた `sslnegotiation=direct` は、`sslmode` がないときも含めて、実行を止める。libpq 17 と 18 がこれを拒むのと同じで、Unix ソケットでも同じである。libpq 15 と 16 はこの設定を知らない。`PGSSLNEGOTIATION` を無視し、サービスの `sslnegotiation` では知らないキーワードとして止まる。
- `sslcrl` か `sslcrldir` が指す証明書失効リストは、ルート証明書のファイルが TCP のホストを検証するとき、実行を止める。存在しないリストも同じであり、既定のリストも存在すれば同じである。kortopi はリストを確かめられないからである。libpq は、読み込めるリストに照らしてサーバーの証明書を確かめ、存在しないリストは無視する。`sslrootcert=system` では libpq はリストを読まず、kortopi も止まらない。
- libpq の知らない TLS のバージョンは、libpq と同じく実行を止める。最大より上の最小のバージョンも同じである。どの設定も最小を与えないとき、最小は libpq と同じく TLSv1.2 である。
- libpq は、サーバーが TLS の要求を受け入れたあとでルート証明書のファイルを探す。kortopi は、何も送る前に、つまりどのホストを試すよりも前に止まる。実行は libpq と同じく失敗する。ただし、libpq が一覧の Unix ソケットへ先に届く場合は違う。

kortopi がドライバーに渡すもの、確かめるもの：

- kortopi は、自分の決めたルート証明書のファイルと `sslmode` をドライバーに渡す。そのため、ドライバーはどちらも、自分のサービスファイルの読み方からも自分の既定からも取らない。TLS の最小と最大のバージョンも渡し、それを各ホストの TLS の設定に入れる。ドライバーがサーバーに送るはずのキーワードは、セッションの設定から外す。
- ドライバーが設定を組み立てたあと、kortopi は TCP の各ホストを確かめる。kortopi がサーバーを検証するとき（`verify-ca`・`verify-full`、またはルート証明書のファイルがある `require`）、その設定は TLS を使い、サーバーの証明書の連鎖を検証しなければならない。`verify-full` では、ホストの名前も確かめなければならない。サーバーを検証する設定は、`sslrootcert` が `system` でない限り、自分の認証局を持たなければならない。持たなければ、Go はシステムの認証局を使うからである。この確認は、それらの認証局をルート証明書のファイルのものと比べない。kortopi はドライバーに自分の `sslmode` とルート証明書のファイルを渡すので、この確認は成り立つ。ドライバーの変更などで、のちに違いが生じたとき、この確認は実行を止める。
- ドライバーが読めないルート証明書のファイルは、実行を止める。そのエラーはファイルを挙げ、何がいけないかを告げる。
- apply の削除のあとの検査で読む、読み取り専用の接続（ADR-0048）は、1つ目の接続の設定から作られ、1つ目と同じくサーバーを検証する。

これらの設定でドライバーがするほかのことは保ち、利用者向けの説明に書く。

- `sslmode` が `require` でルート証明書のファイルがあるとき、ドライバーはサーバーの証明書の連鎖を検証する。libpq と同じであり、`verify-ca` と同じである。
- `prefer` では、ドライバーは何も検証しない。libpq は、ルート証明書のファイルがあればそれに対して連鎖を検証し、検証に失敗すると TLS なしで接続する。
- `allow` では、ドライバーも libpq も、まず TLS なしで試す。TLS でもう一度試すとき、ドライバーは何も検証しない。libpq はルート証明書のファイルがあればそれに対して連鎖を検証し、検証の失敗は接続の失敗になる。
- 設定が指すルート証明書のファイルが存在しないか読めないとき、TCP で届くホストについては、どの `sslmode` でも実行が止まる。既定のファイルも、存在して PEM でないか読めなければ、`disable` と `prefer` を含めて同じである。libpq は TLS を始めるときにだけファイルを読む。指したファイルが存在しなくても、`require`・`prefer`・`allow` では検証せずに続ける。既定のファイルが読めないとき、`disable` では接続し、`prefer` では TLS なしで接続する。

この記録が変えない、libpq とのほかの違い：

- 一覧の1つのホストで検証に失敗すると、kortopi は次のホストを試す。libpq は止まる。
- 名前を Common Name にだけ持つサーバーの証明書を、kortopi は `verify-full` で拒み、`psql` は受け入れる。
- 末尾にドットのあるホスト名を、kortopi は受け入れ、`psql` は拒む。
- 中間証明書やサーバー自身の証明書だけを持つルート証明書のファイルを、kortopi は受け入れ、`psql` は拒む。
- `sslsni=0` と `verify-full` では、kortopi は TLS のハンドシェイクでサーバーの名前を送る。libpq は送らない。
- 空の `PGSSLMODE` は、kortopi では設定されていないのと同じで、`psql` ではエラーになる。
- libpq の知らないサービスのキーワードは、`psql` を止める。kortopi はそれを確かめず、ドライバーはそれをセッションの設定としてサーバーに送る。
- `ldap` で始まるサービスの行は、kortopi にとっては設定である。LDAP とともに組み立てた libpq は、それを問い合わせのアドレスとして使う。
- kortopi は、libpq が利用者のサービスファイルのあとに読む、システム全体のサービスファイルを読まない。
- `HOME` が設定されていないとき、ホームディレクトリは Go のランタイムが読むユーザーデータベースから来る。ランタイムがユーザーのファイルだけを読むときなど、libpq が読むものと違うことがある。
- Windows では、kortopi は利用者のアプリケーションデータのディレクトリを `APPDATA` から読む。libpq はシステムに問い合わせる。

### 結果

- 良い点：`PGSSLMODE`・`PGSSLROOTCERT`・サービスが、kortopi でも PostgreSQL のプログラムでも同じ意味を持つ。
- 良い点：検証を求めた実行は、ルート証明書のファイルがなければ何も送る前に止まり、エラーがそのファイルを挙げる。
- 良い点：`verify-full` 以外の `sslmode` と組み合わせた `system` は、`verify-full` として動くのではなく、libpq と同じく拒まれる。
- 良い点：TLS のバージョンと `PGREQUIRESSL` が効くようになる。kortopi が確かめられない失効リストは、捨てられるのではなく実行を止める。
- 良い点：kortopi とドライバーが違って読むサービスは、libpq なら取らない設定で接続するのではなく、実行を止める。
- 悪い点：`verify-ca` か `verify-full` で、ルート証明書のファイルなしに、黙ってシステムの認証局に頼っていた構成は、止まるようになる。そうした構成は、`PGSSLMODE=verify-full` とともに `PGSSLROOTCERT=system` を設定するか、自分の認証局の証明書を `PGSSLROOTCERT` で指定する。`verify-ca` の構成が `system` を使うには、`verify-full` に移る必要がある。
- 悪い点：`PGSSLROOTCERT=system` と `verify-full` 以外の `sslmode` の構成は、ドライバーが `verify-full` として動かしていたが、止まるようになる。そうした構成は、`PGSSLMODE` を `verify-full` にするか、設定しないでおく。
- 悪い点：通常のファイルでないサービスファイルは、実行を止めるようになる。kortopi とドライバーが違って読むサービスも同じである。違う値でセクションやキーワードを繰り返すサービスがその例で、libpq は何も言わずに読む。
- 悪い点：kortopi が無視していた `PGREQUIRESSL=1` が効くようになる。TLS のないサーバーへの接続は失敗し、既定のルート証明書のファイルがあれば、サーバーの証明書の連鎖が検証される。
- 悪い点：kortopi が無視していた TLS のバージョンが効くようになる。libpq の知らない値は実行を止め、最大より上の最小も止める。最小のない、TLSv1.2 より下の最大も止める。サーバーが満たせない範囲は、ハンドシェイクを失敗させる。
- 悪い点：`disable`・`allow`・`prefer` か、`sslmode` なしと組み合わせた `sslnegotiation=direct` は、止まるようになる。ドライバーは接続していた。`prefer` では検証なしの TLS で、`allow` と `disable` では TLS なしで接続していた。
- 悪い点：失効リストは、ルート証明書のファイルのある実行を止めるようになる。`sslmode` を一度も設定しなかった実行も止める。既定の `prefer` で、`~/.postgresql/root.crt` と `~/.postgresql/root.crl` の両方があるときである。存在しないファイルを指す `PGSSLCRL` も実行を止める。libpq は、そのファイルを何も言わずに無視する。そうした構成は、設定を外すか既定のファイルを移し、その確認なしで接続する。
- 悪い点：`HOME` が設定されていないとき、kortopi はユーザーデータベースのホームディレクトリの `root.crt` を読むようになる。`require` はそれに対してサーバーを検証し、そこにある PEM でないか読めないファイルは、どの `sslmode` も止める。
- 悪い点：Unix ソケットと TCP のホストを含む一覧は、`verify-ca` か `verify-full` でルート証明書のファイルがなければ止まる。`psql` はソケットで接続する。
- 悪い点：kortopi は、ドライバーとは別に、自分でサービスファイルを読み、既定のルート証明書のファイルを探す。ドライバーと同じサービスファイルを読む必要があり、そのためにドライバーの決まりに従う。
- 悪い点：libpq 15 は `system` を知らず、ファイルの名前として読む。kortopi は libpq 16 以降に従う。

### 確認の方法

- `internal/postgres` の `TestTLSSettings` は、libpq に従う表の行ごとに、テストが与えるシステムの上で決め方を確かめる。行は、Windows と `HOME` のないときの既定、サービスファイルと上に挙げたその行の決まり、パイプを含む。`PGREQUIRESSL`・失効リスト・TLS のバージョン・`sslnegotiation` も含む。このテストはドライバーを通らない。
- `TestReadConnection` は、接続がたどる道筋を通して確かめる。kortopi は `PGREQUIRESSL` の `sslmode` をドライバーに渡し、TLS のバージョンを入れる。そして、失効リスト・`prefer` との `sslnegotiation=direct`・2つが違って読むサービスを拒む。システムの認証局に対して検証するドライバーの設定も拒む。そのどれも、その手順を取り除くと失敗する。
- `TestConnConfigTLS` は、ドライバーが読むファイルと、読めないファイルのエラーを確かめる。`TestCheckDriver` はドライバーが組み立てたものの確認を、`TestApplyToDriver` は TLS のバージョンを確かめる。`TestRefusedTLSSendsNothing` は、拒んだ設定が何も送らないことを、`TestHostPasswordsOfAPipe` はパイプのサービスファイルを確かめる。
- `internal/postgres` の結合テスト `TestTLS` は、各バージョンの TLS のサーバーに対して、接続を数えるプロキシを通して決まりを確かめる。サーバーの証明書には、テストの認証局が署名する。確かめるのは、認証局を与えたとき・別の認証局・別の名前の証明書・ルート証明書がないとき・既定のファイルである。キーワードを繰り返すサービス・通常のファイルでないサービスファイル・apply の2つ目の接続（別の認証局が署名したサーバーでの場合も含む）も確かめ、Linux では `system` も確かめる。
- `cmd/kortopi` の `TestCommandOverTLS` と `TestCommandWithoutARootCertificate` が、コマンドについて確かめる。

## 選択肢の長所と短所

### sslmode と sslrootcert を、kortopi のコードで libpq と同じに読む

- 良い点：ドライバーが何をしても、設定は libpq での意味を持つ。
- 良い点：kortopi はドライバーをそのまま使える。
- 悪い点：kortopi は設定の一部をもう一度読み、どのサービスファイルを読むかではドライバーに従う。

### ドライバーのすることを保ち、それを説明に書く

- 良い点：既存の構成にとって何も変わらない。
- 悪い点：1つの設定が2つの意味を持ち、ルート証明書のファイルがないと、kortopi が信頼する範囲が黙ってシステムのすべての認証局に広がる。

### ドライバーを変える

- 良い点：設定を読むのが1回で済む。
- 悪い点：kortopi は手を加えたドライバーの写しを持つか、ドライバーがしないかもしれない変更を待つことになる。ドライバーの振る舞いはほかのプログラムにも使われており、ドライバーは libpq との違いを自ら一覧にしている。

## 補足

- [libpq の SSL サポート](https://www.postgresql.org/docs/current/libpq-ssl.html)と、パラメータ [`sslmode` と `sslrootcert`](https://www.postgresql.org/docs/current/libpq-connect.html#LIBPQ-CONNECT-SSLMODE)
- 上の決まりは、TLS のサーバーとテストの認証局に対して、コンテナの `psql` で確かめた。
  - libpq 15.20・16.16・17.12 と libpq 18.7 で確かめた行は、次のものである。`verify-ca`・`verify-full`・`require`・`prefer`・`allow`・`disable`・`system`・サービスファイル・既定のファイル・`HOME` が設定されていないとき・存在しないか読めないファイルである。前の3つは、`psql` が自分のバージョンの libpq を使う PostgreSQL のイメージのものである。libpq 18.7 は、サーバーのバージョンによらず libpq 18.7 を読み込むイメージのものである。libpq 16・17・18 は同じに振る舞い、libpq 15 は `system` をファイルの名前として読んだ。
  - セクションやキーワードを繰り返すサービス、`PGREQUIRESSL`、TLS のバージョン、Unix ソケットを含むホストの一覧の行は、libpq 16.16 と 18.7 で確かめた。
  - サービスファイルの行の決まり、`sslnegotiation=direct`、最小のない TLS の最大のバージョンは、libpq 16.16・17.12・18.7 で確かめた。libpq 16 は `PGSSLNEGOTIATION` を無視した。
  - 失効リスト、Windows の既定、libpq とのほかの違いは、libpq のソースとこの変更のレビューによるもので、ここでは動かしていない。
- 利用者向けの説明：[docs/reference/plan.ja.md](../reference/plan.ja.md#サーバーの検証)

<!-- i18n-source: ADR-0062-read-sslmode-and-sslrootcert-as-libpq-does.md sha256:860e4c20c3f8aa7db6daac31dc0465aa92a53b2d4f80eedbc18780c7a7ec90fe -->
