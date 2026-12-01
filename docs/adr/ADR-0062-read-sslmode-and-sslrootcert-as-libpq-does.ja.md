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

決まりは、libpq 16・17・18 のソースに従う。`fe-connect.c` の `connectOptions2`・`conninfo_add_defaults`・`parseServiceFile` と、TLS を始める `initialize_SSL` である。

kortopi が読むもの：

- kortopi は、`PGSERVICE` が指すサービス（環境変数に優先する）から、次のキーワードを読む。`sslmode`・`sslrootcert`・`sslcrl`・`sslcrldir`・`ssl_min_protocol_version`・`ssl_max_protocol_version`・`sslnegotiation` である。次に、libpq と同じく対応する変数から読む。`PGSSLMODE`・`PGSSLROOTCERT`・`PGSSLCRL`・`PGSSLCRLDIR`・`PGSSLMINPROTOCOLVERSION`・`PGSSLMAXPROTOCOLVERSION`・`PGSSLNEGOTIATION` である。`PGSSLMODE` もサービスも `sslmode` を設定しないとき、`1` で始まる `PGREQUIRESSL` の値は `require` を与える。設定されているが空の変数を、kortopi は設定されていないものとして扱い、libpq は空の値を取る（下のほかの違いを参照）。
- どの設定もファイルを指さないとき、ルート証明書のファイルは libpq の既定のものである。ホームディレクトリの `.postgresql/root.crt` である。ホームディレクトリは `HOME` で、`HOME` が設定されていないときは、Go のランタイムの読むユーザーデータベースが示すものである。Windows では、利用者のアプリケーションデータのディレクトリの `postgresql\root.crt` である。libpq はそのディレクトリをシステムに問い合わせ、kortopi は `APPDATA` を読む。プロセスの環境が変えていなければ、`APPDATA` はそのディレクトリを指す。既定の証明書失効リストは、同じディレクトリの `root.crl` である。
- kortopi は、これらの設定と ADR-0060 のパスワードのために、接続ごとに1回、ドライバーより前にサービスファイルを読む。どのファイルを読むかは、ドライバーと同じに決める。ただし、Windows でドライバーだけが読むファイルは別で、下に書く。
- kortopi は、自分で読むか確かめるファイルを、与えられたとおりのパスで、システムが開くとおりに探す。サービスファイル・パスワードファイル・既定のルート証明書のファイル・既定の失効リストである。libpq とドライバーも同じである。Windows 以外では、`..` の前にシンボリックリンクがあれば、リンクの指す先の親に行く。パスを整えるだけなら指すはずの、リンクのあるディレクトリには行かない。Windows はパスの文字列の上で `..` を解決し、パスを整えるのと同じになるので、kortopi はそこでは整えたパスを読む。
- 通常のファイルでないサービスファイル（シェルの `PGSERVICEFILE=<(...)` が与えるパイプなど）は、何かがそれを読む前に実行を止める。ドライバーがそれをもう一度読めば、空か、書き手を待ち続けるので、ドライバーがどの設定で接続するかを kortopi は知りえないからである。これは ADR-0060 の1点を変える。ADR-0060 の決まりのうち、通常のファイルでないサービスファイルをドライバーだけに任せるという文は、もう成り立たない。その確認の方法のうち、パイプのサービスファイルについての `TestHostPasswordsOfAPipe` の文も同じである。そうして接続していた構成（`psql` はそれで接続する）は止まるようになるので、サービスは通常のファイルで与える。kortopi が読んでからドライバーが読むまでのあいだに何かが通常のファイルを書き換えれば、ドライバーは別の設定を得ることがある。kortopi はそれを防がない。
- kortopi は、サービスファイルを行ごとに読み、行の両端にある C ロケールの空白は行に含めない。空の行と `#` で始まる行は飛ばし、`[name]` だけの行をセクションの始まりとする。サービスのセクションでは、libpq と同じく各行を最初の `=` で分け、キーワードの最初の値を取る。kortopi が受け入れるのは、libpq とドライバーのモジュール（ドライバーがファイルを読むのに使う）とで kortopi が読み方の違いを知らない、単純な形のファイルだけである。それ以外では、何かを送る前に止まる。エラーはファイルと行を挙げ、値は挙げない。
  - ファイルのどこにあっても、次の3つは kortopi を止める。タブ・改行・復帰以外の制御バイト、0x80 以上のバイトで始まる行、`[` で始まり `[name]` だけでない行である。制御バイトには、NUL バイトや 0x1A がある。libpq は NUL バイトで行を終え、モジュールは終えない。Windows の libpq はファイルをテキストモードで開き、0x1A でファイルを終える。U+00A0 や U+3000 などの文字のバイトを、libpq は一部のロケールで空白とし、モジュールも空白とするので、片方だけでセクションが始まりうる。`[` で始まり `[name]` だけでない行を、libpq はセクションとし、モジュールは設定とする。または、2つは別の名前のセクションとする。
  - libpq が読むのをやめるサービスのセクションの終わりまでは、行末を数えて 1023 バイト以上の行で止まる。libpq はその行を拒む。
  - サービスの2つ目のセクションで止まる。libpq はそれを読まず、モジュールは1つ目の代わりにそれを読む。
  - サービスのセクションの中では、次のもので止まる。`ldap` で始まる行・`=` のない行・`=` の前の空白・`service` を設定する行・libpq 18 の知らないキーワード・値のないキーワードである。LDAP とともに組み立てた libpq は、`ldap` で始まる行を設定の問い合わせのアドレスとして使い、kortopi はその問い合わせができない。キーワードは、libpq と同じく完全一致で比べる。libpq の知らないキーワードを libpq は拒み、ドライバーはサーバーに送るか、`database` のように自分の設定とする。`host = db.example.test` のような `=` の前の空白を、libpq はキーワードの一部とし、モジュールは取り除く。値のないキーワードは、libpq では環境変数に優先する。libpq は空の `sslmode` を拒むが、kortopi なら既定を取っていた。

  kortopi は libpq 18 のキーワードを持ち、それは libpq 15 から 17 のものを含む。kortopi はモジュールでもファイルを解析し、モジュールだけが止まるところではそのエラーで止まる。単純な形のファイルでは、2つの読み方が違いうるのはキーワードの値だけである。2回設定したキーワード（モジュールは最後の値を残す）と、`=` のあとか値の末尾に空白のあるキーワードである。末尾の空白とは、U+00A0 など C ロケールにない Unicode の空白で、モジュールはそれも取り除く。そのときも kortopi は止まり、キーワードを挙げ、値は挙げない。TLS の設定と ADR-0060 のパスワードは、kortopi の読み方から取る。テストは、次の場合を名前で挙げる。まず、NUL バイト・0x1A・垂直タブ・0x7F・`[` の前のバイト 0xA0 や空白 U+3000・`[` で始まり `]` で終わらない行・`[deploy]]`・`[` の前の空白・2つ目のセクションである。次に、LDAP の行・大文字のキーワード・`=` の前後の空白・`host = db.example.test`・サーバーの設定・`database`・`servicefile`・空の値である。さらに、違う値で2回設定したキーワード・`=` のあとの空白・値の末尾の Unicode の空白・どのセクションよりも前の行・別のサービスの `=` のない行である。

kortopi が、何かを送る前に拒むもの：

- `sslmode` が `verify-ca` か `verify-full` で、ルート証明書のファイルがないとき、kortopi は止まる。エラーは、kortopi が探したファイルを挙げる。そして、認証局の証明書を `PGSSLROOTCERT` で指定するか、`verify-full` とともに `PGSSLROOTCERT` を `system` にするか、サーバーを検証しない `sslmode` を選ぶよう告げる。
  この決まりは、一覧のホストのどれかに TCP で届くときに当てはまる。TLS のない Unix ソケットでは、libpq は何も検証せず、kortopi も検証しない。kortopi はどのホストを試すよりも前に決めるので、Unix ソケットと TCP のホストを含む一覧（`PGHOST=/var/run/postgresql,db.example.test` など）を拒む。libpq は、できればソケットで接続する。
- `sslrootcert=system` は、`sslmode` が `verify-full` のときシステムの認証局を信頼し、`verify-full` がその既定である。libpq と同じく、ほかの `sslmode` では kortopi は止まる。Unix ソケットでも同じである。
- `postgres` と `direct` 以外の `sslnegotiation` は、実行を止める。値は、libpq 17・18 と同じく完全一致で比べる。ドライバーは、`Direct` などほかの値を `postgres` とする。`require`・`verify-ca`・`verify-full` 以外の `sslmode` と組み合わせた `sslnegotiation=direct` は、`sslmode` がないときも含めて、実行を止める。libpq 17 と 18 がこれを拒むのと同じで、Unix ソケットでも同じである。`direct` では、サーバーが TLS のハンドシェイクでプロトコル `postgresql` を選ばなければ、kortopi は何かを送る前にハンドシェイクを止める。libpq 17・18 と同じである。ドライバーはそのプロトコルを示すが、サーバーが何を選んだかは確かめない。libpq 15 と 16 はこの設定を知らない。`PGSSLNEGOTIATION` を無視し、サービスの `sslnegotiation` では知らないキーワードとして止まる。
- `sslcrl` か `sslcrldir` が指す証明書失効リストは、ルート証明書のファイルが TCP のホストを検証するとき、実行を止める。存在しないリストも同じであり、既定のリストも存在すれば同じである。kortopi はリストを確かめられないからである。libpq は、読み込めるリストに照らしてサーバーの証明書を確かめ、存在しないリストは無視する。`sslrootcert=system` では libpq はリストを読まず、kortopi も止まらない。
- libpq の知らない TLS のバージョンは、実行を止める。libpq と同じく、大文字と小文字は区別しない。最大より上の最小のバージョンも止める。最小を設定していないとき、最小は TLSv1.2 で、libpq もそのときそう取る。サービスは空の最小を与えない。kortopi は空の変数を設定されていないものとし、libpq は最小を設けない（下のほかの違いを参照）。
- Windows では、利用者のアプリケーションデータのディレクトリにサービスファイルがないとき、ドライバーはホームディレクトリの `.pg_service.conf` を読む。libpq はこのファイルを決して読まない。ドライバーがそのファイルを読むことになるとき、kortopi は止まる。そのファイルを挙げ、libpq が探す場所に移すか、`PGSERVICEFILE` で指定するよう告げる。
- libpq は、TLS を始めるときにルート証明書のファイルを探す。サーバーが TLS の要求を受け入れたあとか、`sslnegotiation=direct` ではすぐである。kortopi は、何も送る前に、つまりどのホストを試すよりも前に止まる。実行は libpq と同じく失敗する。ただし、libpq が一覧の Unix ソケットへ先に届く場合は違う。

kortopi もドライバーも従わない libpq の設定は、何かを送る前に実行を止める。設定が libpq での意味を持つか、実行が止まるかのどちらかにするためである。

- 値を設定した `PGHOSTADDR` と `PGREQUIREPEER`、`disable` と `prefer` 以外の `PGGSSENCMODE` である。ドライバーはどれも読まない。`PGHOSTADDR` では、kortopi はアドレスの代わりに `PGHOST` のホストかローカルのソケットへ接続してしまう。`PGREQUIREPEER` では、Unix ソケットのサーバーを動かすユーザーを確かめない。`PGGSSENCMODE=require` では、libpq が求める GSS の暗号化を使わない。`disable` と `prefer` は通す。kortopi は GSS で暗号化しないが、どちらもそれを許すからである。libpq も、GSS で暗号化できないとき、`prefer` では接続する。
- サービスの中の、kortopi もドライバーも使わず、サーバーも自分の設定としない libpq のキーワードである。`hostaddr`・`fallback_application_name`・`sslcompression`・`requirepeer`・`gssencmode` がそれにあたる。`gsslib`・`gssdelegation`・`load_balance_hosts`・`scram_client_key`・`scram_server_key` もそうである。`oauth_issuer`・`oauth_client_id`・`oauth_client_secret`・`oauth_scope`・`sslkeylogfile` もそうである。ドライバーは、それをセッションの設定としてサーバーへ送ってしまう。エラーはそのキーワードを挙げる。ドライバーが送ってしまうので、サービスの `gssencmode` は `disable` や `prefer` でも止まる。

kortopi がドライバーに渡すもの、確かめるもの：

- kortopi は、自分の決めたルート証明書のファイルと `sslmode` をドライバーに渡す。そのため、ドライバーはどちらも、自分のサービスファイルの読み方からも自分の既定からも取らない。TLS の最小と最大のバージョンも渡し、それを各ホストの TLS の設定に入れる。`sslnegotiation=direct` では、上のプロトコルの確認を各 TLS の設定に入れる。ドライバーがサーバーに送るはずの `sslcrl`・`sslcrldir`・`ssl_min_protocol_version`・`ssl_max_protocol_version` は、セッションの設定から外す。
- ドライバーが設定を組み立てたあと、kortopi は TCP の各ホストを確かめる。kortopi がサーバーを検証するとき（`verify-ca`・`verify-full`、またはルート証明書のファイルがある `require`）、その設定は TLS を使わなければならない。そして、Go の検証を有効にしておくか、`verify-ca` でドライバーがするように、証明書を確かめる自分の処理を設定しなければならない。kortopi は、ドライバーのその処理が何をするかは確かめない。`verify-full` では Go の検証が有効で、サーバーの名前としてホストの名前を確かめなければならない。サーバーを検証する設定は、`sslrootcert` が `system` でない限り、自分の認証局を持たなければならない。持たなければ、Go はシステムの認証局を使うからである。この確認は、それらの認証局をルート証明書のファイルのものと比べない。kortopi はドライバーに自分の `sslmode` とルート証明書のファイルを渡すので、この確認は成り立つ。確かめる点で、ドライバーの変更などからのちに違いが生じたとき、この確認は実行を止める。直接のハンドシェイクのプロトコルの確認が入っていることは、確かめない。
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
- 中間証明書や、認証局が署名したサーバー自身の証明書だけを持つルート証明書のファイルを、kortopi は受け入れ、`psql` は拒む。自身で署名したサーバーの証明書は、どちらも受け入れる。
- `sslsni=0` と `verify-full` では、kortopi は TLS のハンドシェイクでサーバーの名前を送る。libpq は送らない。
- 空の `PGSSLMODE` は、kortopi では設定されていないのと同じで、`psql` ではエラーになる。
- 空の `PGSERVICE` は、kortopi では設定されていないのと同じで、kortopi はサービスを読まない。libpq は空の名前のセクションを探し、なければ止まる。
- 空の `PGSERVICEFILE` は、kortopi では設定されていないのと同じで、kortopi は既定のサービスファイルを読む。libpq は、存在しないファイルと同じく止まる。
- 空の `PGSSLNEGOTIATION` は、kortopi では設定されていないのと同じで、libpq 17 と 18 ではエラーになる。
- 空の `PGGSSENCMODE` は、kortopi では設定されていないのと同じで、libpq ではエラーになる。
- 空の `PGSSLMINPROTOCOLVERSION` は、kortopi では設定されていないのと同じで、kortopi は最小のバージョンを TLSv1.2 とする。libpq は最小を設けない。
- サービスの `tcp_user_timeout` は、セッションの設定としてサーバーに届き、サーバーのソケットのタイムアウトを設定する。libpq は自分のソケットのものを設定する。
- ドライバーは `PGLOADBALANCEHOSTS`・`PGKRBSRVNAME`・`PGGSSLIB`・`PGGSSDELEGATION`・`PGSSLCOMPRESSION` を読まず、kortopi も読まない。これらは何も変えない。
- どのセクションよりも前の行と、別のサービスの `=` のない行を、libpq は読まない。kortopi はそこでモジュールのエラーで止まり、`psql` は接続する。サービスのセクションのあとの、行末を数えずに 64 KiB 以上の行も同じで、モジュールが読める長さを超える。
- libpq は、プロセスのロケールの空白を行の両端から取り除く。その空白は、一部のシステムでは U+00A0 などの文字のバイトを含む。kortopi は C ロケールの空白だけを取り除くので、そうしたバイトで終わる値（パスワードなど）は違いうる。
- kortopi は、システム全体のサービスファイル（`PGSYSCONFDIR` の `pg_service.conf`）を読まない。libpq は、利用者のサービスファイルにサービスがないか、利用者に既定のサービスファイルがないとき、それを読む。そのとき kortopi は、サービスが見つからないときと同じく止まる。存在しない `PGSERVICEFILE` では、libpq も止まる。
- `HOME` が設定されていないとき、libpq はユーザーデータベースが示すホームディレクトリのサービスファイルを読む。kortopi もドライバーもどれも読まず、サービスを指定していれば止まる。
- `HOME` が設定されていないとき、既定のルート証明書のファイルのホームディレクトリは、Go のランタイムが読むユーザーデータベースから来る。ランタイムがユーザーのファイルだけを読むときなど、libpq が読むものと違うことがある。
- Windows では、kortopi は利用者のアプリケーションデータのディレクトリを `APPDATA` から読む。libpq はシステムに問い合わせる。
- Windows では、libpq はサービスファイルをテキストモードで読み、行末を1バイトと数える。1021 バイトに CR LF の付いた行を、libpq は読み、kortopi は拒む。
- 既定のサービスファイルとパスワードファイルは、ドライバーのものである。そのパスは、`HOME/.pg_service.conf` と `HOME/.pgpass` を整えたものである。libpq は書かれたとおりのパスを開くので、Windows 以外で `HOME` が `..` の前にシンボリックリンクを持つときは別のファイルになる。
- `PGGSSENCMODE=prefer` は、GSSAPI とともに組み立てた libpq の既定でもある。そのとき libpq は、資格情報のキャッシュがあり、サーバーが受け入れれば、GSS で暗号化する。kortopi は GSS で暗号化しない。
- `sslrootcert=system` の認証局は違うことがある。libpq は、組み立てたときの既定の証明書のパスを読み込む。macOS と Windows の Go は、`SSL_CERT_FILE` も `SSL_CERT_DIR` も設定されていなければ、プラットフォームの検証に問い合わせる。

### 結果

- 良い点：`PGSSLMODE`・`PGSSLROOTCERT`・サービスが、kortopi でも PostgreSQL のプログラムでも同じ意味を持つ。
- 良い点：検証を求めた実行は、ルート証明書のファイルがなければ何も送る前に止まり、エラーがそのファイルを挙げる。
- 良い点：`verify-full` 以外の `sslmode` と組み合わせた `system` は、`verify-full` として動くのではなく、libpq と同じく拒まれる。
- 良い点：TLS のバージョンと `PGREQUIRESSL` が効くようになる。kortopi が確かめられない失効リストは、捨てられるのではなく実行を止める。
- 良い点：libpq とドライバーが違って読むサービスファイルのうち、kortopi は自分の知る違い方のもので止まる。サービスについての自分の読み方とドライバーの読み方のどんな違いでも止まる。残りは、ほかの違いの一覧が挙げる。
- 良い点：kortopi もドライバーも使わない libpq のキーワードを持つサービスは、何かを送る前に止まる。そうしたサービスは、直接つないだ PostgreSQL のサーバーには一度も接続できなかった。サーバーは、認証のあとでその設定を拒むからである。開始メッセージの設定を捨てる何かが kortopi とサーバーのあいだにある場合だけ、通りえた。

- 悪い点：`verify-ca` か `verify-full` で、ルート証明書のファイルなしに、黙ってシステムの認証局に頼っていた構成は、止まるようになる。そうした構成は、`PGSSLMODE=verify-full` とともに `PGSSLROOTCERT=system` を設定するか、自分の認証局の証明書を `PGSSLROOTCERT` で指定する。`verify-ca` の構成が `system` を使うには、`verify-full` に移る必要がある。
- 悪い点：`PGSSLROOTCERT=system` と `verify-full` 以外の `sslmode` の構成は、ドライバーが `verify-full` として動かしていたが、止まるようになる。そうした構成は、その `sslmode` を設定している場所（`PGSSLMODE` かサービス）で `verify-full` にするか、それを外す。
- 悪い点：通常のファイルでないサービスファイルは、実行を止めるようになる。
- 悪い点：単純な形でないサービスファイルは、ドライバーが以前は読んでいたが、実行を止めるようになる。タブ・改行・復帰以外の制御バイト・0x80 以上のバイトで始まる行・`[` で始まり `[name]` だけでない行・サービスの2つ目のセクションである。サービスのセクションの中では、`ldap` で始まる行・libpq の知らないキーワード・`=` の前の空白（ドライバーは取り除いていた `host = db.example.test` など）・値のないキーワードである。libpq の知らないキーワードには、`search_path` などサーバーの設定や、ドライバーが `dbname` としていた `database` がある。違う値で2回設定したキーワードや、`=` のあとか値の末尾に空白のあるキーワードも同じで、libpq は何も言わずに読む。値の末尾の空白には、パスワードのあとに貼り付けたノーブレークスペースなどがある。
- 悪い点：サービスのセクションの終わりまでにある、行末を数えて 1023 バイト以上の行と、そのセクションで `service` を設定する行は、libpq と同じく実行を止めるようになる。ドライバーは以前それを読んでいた。
- 悪い点：kortopi は libpq 18 のキーワードを持つ。のちの libpq が加えるキーワードは、サービスにあれば、kortopi のリリースがそれを知るまで実行を止める。libpq 18 が知り、古い libpq が知らないキーワード（libpq 15 と 16 にとっての `sslnegotiation` など）は通る。古い `psql` はそこで止まる。
- 悪い点：Windows では、ホームディレクトリのサービスファイルが実行を止めるようになる。利用者のアプリケーションデータのディレクトリにサービスファイルがないとき、ドライバーが読んでいたファイルである。
- 悪い点：`postgres` と `direct` 以外の `sslnegotiation`（`Direct` など）は、ドライバーが `postgres` としていたが、実行を止めるようになる。
- 悪い点：kortopi が無視していた `PGREQUIRESSL=1` が効くようになる。TLS のないサーバーへの接続は失敗し、既定のルート証明書のファイルがあれば、サーバーの証明書の連鎖が検証される。
- 悪い点：kortopi が無視していた TLS のバージョンが効くようになる。libpq の知らない値は実行を止め、最大より上の最小も止める。最小のない、TLSv1.2 より下の最大も止める。サーバーが満たせない範囲は、ハンドシェイクを失敗させる。
- 悪い点：`disable`・`allow`・`prefer` か、`sslmode` なしと組み合わせた `sslnegotiation=direct` は、止まるようになる。ドライバーは接続していた。`prefer` では検証なしの TLS で、`allow` と `disable` では TLS なしで接続していた。
- 悪い点：失効リストは、ルート証明書のファイルのある実行を止めるようになる。`sslmode` を一度も設定しなかった実行も止める。既定の `prefer` で、`~/.postgresql/root.crt` と `~/.postgresql/root.crl` の両方があるときである。存在しないファイルを指す `PGSSLCRL` も実行を止める。libpq は、そのファイルを何も言わずに無視する。そうした構成は、設定を外すか既定のファイルを移し、その確認なしで接続する。
- 悪い点：`HOME` が設定されていないとき、kortopi はユーザーデータベースのホームディレクトリの `root.crt` を読むようになる。`require` はそれに対してサーバーを検証し、そこにある PEM でないか読めないファイルは、どの `sslmode` も止める。
- 悪い点：kortopi が無視していた、値を設定した `PGHOSTADDR` と `PGREQUIREPEER`、`PGGSSENCMODE=require` は、実行を止めるようになる。以前は、`PGHOSTADDR` ではアドレスの代わりに `PGHOST` かローカルのソケットへ、`PGGSSENCMODE=require` では GSS の暗号化なしに接続していた。`PGREQUIREPEER` は、ホストが何であっても実行を止める。Unix ソケットでは、libpq はサーバーを動かすユーザーを確かめるが、kortopi はそれができない。TCP では、libpq は何も確かめずに接続するが、この変数について規則を1つにするため、kortopi はそれでも止まる。そうした構成は、ホストを `PGHOST` で指定するか、変数を外す。
- 悪い点：Unix ソケットと TCP のホストを含む一覧は、`verify-ca` か `verify-full` でルート証明書のファイルがなければ止まる。`psql` はソケットで接続する。
- 悪い点：kortopi は、ドライバーとは別に、自分でサービスファイルを読み、既定のルート証明書のファイルを探す。ドライバーと同じサービスファイルを読む必要があり、そのためにドライバーの決まりに従う。
- 悪い点：libpq 15 は `system` を知らず、ファイルの名前として読む。kortopi は libpq 16 以降に従う。

### 確認の方法

- `internal/postgres` の `TestTLSSettings` は、libpq に従う表の行ごとに、テストが与えるシステムの上で決め方を確かめる。行は、Windows と `HOME` のないときの既定・Windows のホームディレクトリのサービスファイル・パイプを含む。サービスファイルと上に挙げたその決まりの場合、`PGREQUIRESSL`・失効リスト・TLS のバージョン・`sslnegotiation` の値も含む。このテストはドライバーを通らない。
- `TestReadConnection` は、接続がたどる道筋を通して確かめる。kortopi は `PGREQUIRESSL` の `sslmode` をドライバーに渡し、TLS のバージョンを入れる。そして、既定のものを含む失効リスト・`prefer` との `sslnegotiation=direct`・`sslnegotiation=Direct`・libpq の拒む TLS のバージョンを拒む。単純な形のサービスファイルの各決まり・2つが違って読むサービス・システムの認証局に対して検証するドライバーの設定も拒む。これらの手順と決まりは、取り除くとどれも行のどれかが失敗する。ただし、kortopi の読み方でサービスが見つからないときの確認は除く。そのときは、ドライバーが先に知らせるからである。Windows のホームディレクトリのサービスファイルと、モジュールの行の長さの上限は、`TestTLSSettings` だけが確かめる。
- `TestReadConnection` は、`PGHOSTADDR`・`PGREQUIREPEER`・`PGGSSENCMODE=require` が実行を止め、`disable` と `prefer` が通ることも確かめる。kortopi が対応しないサービスのキーワードが実行を止めることは、`TestTLSSettings` と `TestReadConnection` が確かめる。
- `TestReadConnectionThroughALink` は、本物のシンボリックリンクで確かめる。kortopi は、サービスファイルとパスワードファイルを読み、既定のルート証明書のファイルを探す。どれも、システムが開く場所でそうする。整えたパスを読む Windows の側は、Windows で動かすときにだけ確かめ、CI では動かさない。`TestDirectNegotiationProtocol` は、ローカルの TLS のリスナーに対して確かめる。`sslnegotiation=direct` では、プロトコルを選ばないサーバーに kortopi は何も送らず、`postgresql` を選ぶサーバーには開始メッセージを送る。
- `TestConnConfigTLS` は、ドライバーが読むファイルと、読めないファイルのエラーを確かめる。`TestCheckDriver` はドライバーが組み立てたものの確認を、別の名前を検証する設定も含めて確かめる。`TestApplyToDriver` は TLS のバージョンを確かめる。`TestRefusedTLSSendsNothing` は、拒んだ設定が何も送らないことを、`TestHostPasswordsOfAPipe` はパイプのサービスファイルを確かめる。
- `internal/postgres` の結合テスト `TestTLS` は、各バージョンの TLS のサーバーに対して、接続を数えるプロキシを通して決まりを確かめる。サーバーの証明書には、テストの認証局が署名する。確かめるのは、認証局を与えたとき・別の認証局・別の名前の証明書・ルート証明書がないとき・既定のファイルである。キーワードを繰り返すサービス・通常のファイルでないサービスファイル・apply の2つ目の接続（別の認証局が署名したサーバーでの場合も含む）も確かめ、Linux では `system` も確かめる。`verify-full` と `require` での `sslnegotiation=direct` も確かめる。17 と 18 では接続してクエリーを実行し、それを知らない 15 と 16 のサーバーではハンドシェイクで失敗する。
- `cmd/kortopi` の `TestCommandOverTLS` と `TestCommandWithoutARootCertificate` が、コマンドについて確かめる。`TestCommandOverTLS` は、17 と 18 での `sslnegotiation=direct` による plan も確かめる。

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
  - 単純な形のサービスファイルの決まりと、設定されているが空の変数は、libpq 16.16・17.12・18.7 で確かめた。どれも LDAP とともに組み立てたものである。大文字のキーワード・`database`・`servicefile` は構文エラーになった。問い合わせに失敗した LDAP の行のあと、libpq は読み続け、そのあとの `sslmode=disable` で TLS なしで接続した。空の `sslmode` と `sslnegotiation=Direct` は拒まれ、NUL バイトは行を終えた。`[deploy]]` はサービスのセクションを始めた。`[deploy]` の前のバイト 0xA0 と U+3000 は、イメージのロケールでは空白でなかった。空の `PGSERVICE` と `PGSERVICEFILE` は `psql` を止め、空の `PGSSLNEGOTIATION` も libpq 17 以降では止めた。`HOME` が設定されていないときと `PGSYSCONFDIR` では、`psql` はユーザーデータベースとシステムのサービスファイルをそれぞれ読んだ。libpq 16 は、サービスの `sslnegotiation` を知らないキーワードとした。
  - コメントの中の 0x1A のあとに `sslmode=disable` のあるサービスファイル（`#\x1a` と CR LF）を、libpq 16.16・17.12・18.7 で確かめた。プロトコルを選ばない TLS のリスナーへの `sslnegotiation=direct` も確かめた。Linux では、libpq は 0x1A のあとの `sslmode` を読んだ。libpq 17 と 18 は、プロトコルを選ばないリスナーへの直接の接続を、何も送る前に閉じた。`postgresql` を選ぶリスナーには、開始メッセージを送った。libpq 16 は `sslnegotiation` を知らない。
  - `PGHOSTADDR`・`PGREQUIREPEER`・`PGGSSENCMODE` は、libpq 16.16・17.12・18.7 で確かめた。`PGHOSTADDR=127.0.0.1` と `PGSSLMODE=require` で `PGHOST` がないとき、`psql` はそのアドレスに TLS で接続し、それらがなければソケットで接続した。`PGREQUIREPEER=nobody` では、`postgres` として動くサーバーのソケットで止まった。GSS の資格情報なしの `PGGSSENCMODE=require` では止まり、`prefer` と `disable` では接続した。
  - 次のものは、libpq のソースとこの変更のレビューによるもので、ここでは動かしていない。失効リスト・Windows の既定・Windows のテキストモード・macOS と Windows のシステムの認証局・ほかのシステムのロケールの空白・libpq とのほかの違いである。
- 利用者向けの説明：[docs/reference/plan.ja.md](../reference/plan.ja.md#サーバーの検証)

<!-- i18n-source: ADR-0062-read-sslmode-and-sslrootcert-as-libpq-does.md sha256:373a492d6ef2304e85032fd774e12a9a99ecddde3ffc0e3c531c13a19104f542 -->
