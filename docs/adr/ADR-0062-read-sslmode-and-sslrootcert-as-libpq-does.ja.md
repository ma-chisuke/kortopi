---
status: accepted
date: 2026-12-01
---

# ADR-0062: sslmode と sslrootcert を libpq と同じに読み、ルート証明書なしにはサーバーを検証しない

## 背景と課題

ADR-0021 は、接続を libpq の環境変数から読むと決めた。チームが `psql` や `pg_dump` のために持っている設定が、kortopi にもそのまま使えるようにするためである。
ドライバー（ADR-0025）は `PGSSLMODE` と `PGSSLROOTCERT`、およびサービスの同じキーワードを読む。しかし、次の2点で、kortopi での意味は libpq での意味と違っていた。

- `sslmode` を `verify-ca` か `verify-full` にしても、ルート証明書のファイルのない場合がある。`PGSSLROOTCERT` が指すファイルも既定の `~/.postgresql/root.crt` もない場合である。
  このときドライバーはシステムの認証局に対してサーバーを検証し、そのどれかがサーバーの証明書に署名していれば接続した。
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

TLS の設定は、kortopi で libpq と同じ意味を持つのか。

## 判断の基準

- libpq の環境変数は、その意味を保つ（ADR-0021）。パイプラインが一度与えた設定は、kortopi でも PostgreSQL のプログラムでも同じ意味を持つ。
- サーバーの検証を求める設定は、利用者が指定したものより多くを信頼しない。
- kortopi が拒む設定は、サーバーに何も送らない。
- エラーは、kortopi が探したファイルを挙げ、何をすればよいかを告げる。

## 検討した選択肢

- sslmode と sslrootcert を、kortopi のコードで libpq と同じに読む
- ドライバーのすることを保ち、それを説明に書く
- ドライバーを変える

## 決定

採用：「sslmode と sslrootcert を、kortopi のコードで libpq と同じに読む」。そうして初めて、設定が kortopi と `psql` で同じ意味を持つからである。しかも、ルート証明書のファイルがなければ、検証を求めた利用者の期待どおりに実行は止まり、信頼する範囲をシステムのすべての認証局に広げることがない。

決まりは次のとおりで、libpq 16・17・18（`fe-connect.c` と `fe-secure-openssl.c`）に従う。

- kortopi は、`sslmode` と `sslrootcert` を、`PGSERVICE` が指すサービス（環境変数に優先する）から読み、次に `PGSSLMODE` と `PGSSLROOTCERT` から読む。libpq とドライバーと同じである。空の `sslrootcert` は、どのファイルも指さない。
- どの設定もファイルを指さないとき、ルート証明書のファイルは libpq の既定のものである。ホームディレクトリの `.postgresql/root.crt` で、ホームディレクトリは `HOME`、`HOME` が設定されていないときはユーザーデータベースが示すホームディレクトリである。Windows では、`APPDATA` が指すディレクトリの `postgresql\root.crt` である。
- `sslmode` が `verify-ca` か `verify-full` で、ルート証明書のファイルがないとき、kortopi は接続する前に止まる。エラーは、kortopi が探したファイルを挙げる。そして、認証局の証明書を `PGSSLROOTCERT` で指定するか、`verify-full` とともに `PGSSLROOTCERT` を `system` にするか、サーバーを検証しない `sslmode` を選ぶよう告げる。
  この決まりは、TCP で届くホストに当てはまる。TLS のない Unix ドメインソケットでは、libpq は何も検証せず、kortopi も検証しない。
- `sslrootcert=system` は、`sslmode` が `verify-full` のときシステムの認証局を信頼し、`verify-full` がその既定である。ほかの `sslmode` では、kortopi は接続する前に止まる。Unix ドメインソケットでも同じである。
- kortopi は、見つけたルート証明書のファイルをドライバーに渡し、ドライバーが自分でファイルを探さないようにする。ドライバーが読めないルート証明書のファイルは、実行を止める。そのエラーはファイルを挙げ、何がいけないかを告げる。
- libpq は、サーバーが TLS の要求を受け入れたあとでルート証明書のファイルを探す。kortopi は、何も送る前に止まる。実行は libpq と同じく失敗し、サーバーには接続が届かない。
- apply の削除のあとの検査で読む、読み取り専用の接続（ADR-0048）は、1つ目の接続の設定から作られ、1つ目と同じくサーバーを検証する。

これらの設定でドライバーがするほかのことは保ち、利用者向けの説明に書く。

- `sslmode` が `require` でルート証明書のファイルがあるとき、ドライバーはサーバーの証明書の連鎖を検証する。libpq と同じであり、`verify-ca` と同じである。
- `prefer` と `allow` では、ドライバーは何も検証しない。libpq は、ルート証明書のファイルがあればそれに対して連鎖を検証し、検証に失敗すると TLS なしで接続する。
- 設定が指すルート証明書のファイルが存在しないか読めないとき、TCP で届くホストについては、どの `sslmode` でも実行が止まる。libpq は TLS を始めるときにだけファイルを読み、ファイルが存在せず `sslmode` が `require`・`prefer`・`allow` のときは、検証せずに続ける。

### 結果

- 良い点：`PGSSLMODE`・`PGSSLROOTCERT`・サービスが、kortopi でも PostgreSQL のプログラムでも同じ意味を持つ。
- 良い点：検証を求めた実行は、ルート証明書のファイルがなければ何も送る前に止まり、エラーがそのファイルを挙げる。
- 良い点：`verify-full` 以外の `sslmode` と組み合わせた `system` は、`verify-full` として動くのではなく、libpq と同じく拒まれる。
- 悪い点：`verify-ca` か `verify-full` で、ルート証明書のファイルなしに、黙ってシステムの認証局に頼っていた構成は、止まるようになる。そうした構成は、`PGSSLMODE=verify-full` とともに `PGSSLROOTCERT=system` を設定するか、自分の認証局の証明書を `PGSSLROOTCERT` で指定する。`verify-ca` の構成が `system` を使うには、`verify-full` に移る必要がある。
- 悪い点：`PGSSLROOTCERT=system` と `verify-full` 以外の `sslmode` の構成は、ドライバーが `verify-full` として動かしていたが、止まるようになる。そうした構成は、`PGSSLMODE` を `verify-full` にするか、設定しないでおく。
- 悪い点：kortopi は、ドライバーとは別に、自分でサービスファイルを読み、既定のルート証明書のファイルを探す。ドライバーと同じサービスファイルを読む必要があり、そのためにドライバーの決まりに従う。
- 悪い点：libpq 15 は `system` を知らず、ファイルの名前として読む。kortopi は libpq 16 以降に従う。

### 確認の方法

- `internal/postgres` の単体テストが決まりを確かめる。`TestTLSSettings` は、libpq に従う表の行ごとに、サービスファイル、ユーザーデータベースのホームディレクトリ、Windows を、テストが与えるシステムの上で確かめる。`TestConnConfigTLS` は、ドライバーが読むファイルと、読めないファイルのエラーを確かめる。`TestRefusedTLSSendsNothing` は、拒んだ設定が何も送らないことを確かめる。
- `internal/postgres` の結合テスト `TestTLS` は、テストの認証局が証明書に署名した TLS のサーバーに対して、接続を数えるプロキシを通して決まりを確かめる。認証局を与えたとき、別の認証局、別の名前の証明書、ルート証明書がないとき、既定のファイル、apply の2つ目の接続、Linux では `system` である。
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
- libpq 15・16・17・18 の `psql` を、それぞれコンテナで動かすと、上の決まりのとおりに振る舞った。libpq 15 は `system` をファイルの名前として読んだ。
- 利用者向けの説明：[docs/reference/plan.ja.md](../reference/plan.ja.md#接続の設定)

<!-- i18n-source: ADR-0062-read-sslmode-and-sslrootcert-as-libpq-does.md sha256:abe964d67ae8c1b5d57bf65fa1939dcc1bd253176db7d2e97406cb654b2ab3d1 -->
