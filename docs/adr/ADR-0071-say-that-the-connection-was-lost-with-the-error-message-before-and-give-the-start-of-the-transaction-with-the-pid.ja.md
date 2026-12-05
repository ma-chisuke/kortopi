---
status: accepted
date: 2026-12-06
---

# ADR-0071: サーバーへの接続が切れたことを、その前に来たエラーメッセージとともに伝え、終わらなかったセッションのプロセス ID にトランザクションの開始時刻を添える

## 背景と課題

4つの issue が、答えの前にサーバーへの接続が終わったときと、まだ動いているかもしれないセッションを挙げるときに、kortopi が何を伝えるかを報告している。

issue 174：コネクションプーラーのように kortopi とサーバーの間にあるものは、重大度 `ERROR` のエラーメッセージを送ってから接続を閉じることがある。
kortopi のドライバーは、メッセージのあとも、どの答えも締めくくる `ReadyForQuery` を求めて読み続け、メッセージの代わりにその読み取りのエラー（`unexpected EOF` など）を返す。
ADR-0070 は、これを悪い点として受け入れた。パラメータを持たないすべての文、バッチ、`COPY`、文の解析の答えでは、メッセージとその助言が失われていた。

issue 175：apply の書き込みは、対象の行を選ぶ文やセッションの設定の文と書き込みを合わせて、1つのバッチとして動く。
エラーメッセージではないエラーでバッチが失敗すると、kortopi は、最後に届いた結果の次の文を挙げた。サーバーがまだ答えていないバッチでは、それは最初の選択の文だった（`pick the rows to update in table m.status: unexpected EOF`）。

issue 161 の2番目の項目：接続が切れた実行は、`unexpected EOF` や `conn closed` のように、ドライバーのエラーだけを出す。接続が切れたことも、どこを見ればよいかも、どこにも書かれていない。

issue 176：割り込みのあとにサーバーがセッションの終わりを確かめなかったとき、kortopi はセッションをプロセス ID で挙げる。そして、`pg_cancel_backend` か `pg_terminate_backend` で終わらせるよう伝える（ADR-0043）。
実行のトランザクションが終わったあとは、そのプロセス ID が別のセッションを指すことがある。トランザクションモードのコネクションプーラーの後ろでは、同じサーバー接続が別のクライアントのトランザクションに使われていることもある。
ADR-0070 のページは、セッションを終わらせるのは `xact_start` が割り込みより前である間に限るよう伝えた。`xact_start` を示さない `idle in transaction (aborted)` のセッションについては、`query_start` が割り込みより前である間に限るとした。
しかし、kortopi は割り込みの時刻を出さない。運用者はそれをジョブの時計でしか知らず、サーバーの時計では知らない。

答えが来る前に切れた接続について、kortopi は何を伝えるのか。そして、終わらなかったセッションの行は、実行のセッションをあとから始まったものとどう見分けさせるのか。

## 判断の基準

- メッセージは kortopi に見える原因を挙げ、それ以上のことは言わない（ADR-0056）。
- 結果が分からないことを、何も変わらなかったことのように読ませない（ADR-0069）。
- パイプラインが読むものは変えない。終了コード、最後の行、コミットの前の失敗のあとの `kortopi: nothing was changed`、結果が分からないコミットの行の最初の言葉、終わらなかったセッションの行の最初の言葉である（[自動化のリファレンス](../reference/automation.ja.md)）。
- kortopi とサーバーの間にあるものについての決まりは、そうしたものすべてに当てはまり、どれも名指ししない（ADR-0070）。
- ドライバーが動かす kortopi の関数は、どれもパニックを回復する（ADR-0068）。
- テストは PostgreSQL 以外を起動しない（ADR-0019）。間にあるものの代わりには、コネクションプーラーの代役とコミットの前に置くプロキシを使う。

## 検討した選択肢

ドライバーが失ったエラーメッセージを kortopi が得る方法：

- ドライバーのリーダーの下での、サーバーのメッセージの監視
- エラーメッセージごとに呼ばれるドライバーのハンドラー
- エラーメッセージを得ず、接続が切れたことだけを伝える

終わらなかったセッションの行が実行のセッションを見分けさせる方法：

- プロセス ID とともに読み、`xact_start` がそれと等しいことを求めるトランザクションの開始時刻
- `xact_start` か `query_start` がそれより前であることを求める割り込みの時刻
- `backend_xid` が示すトランザクション ID

## 決定

採用：「ドライバーのリーダーの下での、サーバーのメッセージの監視」。接続が切れる直前のエラーメッセージ、つまり進行中の答えの一部だったメッセージを特定でき、しかもドライバーを変えずに済むからである。もう1つは「プロセス ID とともに読み、`xact_start` がそれと等しいことを求めるトランザクションの開始時刻」である。下の実験が確かめたとおり、セッションがトランザクションのロックを持ち、その文を動かしているのは、`pg_stat_activity` がその開始時刻を示している間に限る。また、開始時刻はサーバーの時計で読める。

決まりは次のとおりである。

監視：

- ドライバーは、読む接続の上に、サーバーのメッセージのリーダーを組み立てる（`BuildFrontend`）。kortopi はそこに、バイトを届いたとおりに渡しながら、その中のメッセージを追うリーダーを与える。このリーダーは、最後のメッセージがエラーメッセージならそれを保ち、別のメッセージの最初のバイトが来たら手放す。
- PostgreSQL はどの答えも `ReadyForQuery` で締めくくる。そのため、接続が切れた時点で最後のメッセージであるエラーメッセージは、進行中だった答えの一部である。一方、答えの終わりと一緒に来たエラーメッセージの答えは、すでに終わっている。ドライバーはそちらを、その文のエラーとして返している。
- 保つエラーメッセージは 64 KiB までである。PostgreSQL のエラーメッセージは数百バイトである。それより長いものは捨て、メッセージがなかったものとして扱う。
- `COPY ... FROM` の間、ドライバーは自分のゴルーチンで読むので、リーダーはパニックを回復する（ADR-0068）。
- kortopi はメッセージを1回だけ取り出す。メッセージは1つの手順のエラーにだけ付く。

接続が切れたときのエラー：

- 手順のエラーが次のどれでもなく、しかもドライバーが接続を閉じているとき、その手順は、サーバーへの接続が切れたことを伝える。

  - エラーメッセージ
  - kortopi の上限、割り込み、待つのをやめたコミットのエラー
  - 前に接続が閉じていたためにドライバーが送らなかった文のエラー

  言葉はドライバーのエラーの前に置き、ドライバーのエラーは行の終わりに残る。エラーメッセージのあとで切れたときは、PostgreSQL から来なかったメッセージに ADR-0070 の助言が続く。

  ```text
  kortopi: update table m.status: ERROR: query timeout (SQLSTATE 08P01): the error did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler: read it as an error of that thing, such as one of its limits on the time of a query or on the wait for a server connection of a pool: the connection to the server was lost after this error message, before the end of the answer: unexpected EOF
  ```

  エラーメッセージがないとき：

  ```text
  kortopi: update table m.status: the connection to the server was lost before the answer came, and no error message said why: look for the cause in the server, in the network, and in anything between kortopi and the server, such as a connection pooler: conn closed
  ```

- これは、セッションが始まったあとの計画・apply・書き出しの各手順に当てはまる。apply のセッションの設定の読み取り、トランザクションの開始、テーブルを読み書きする手順、コミットの前の読み取り、コミット、ロールバック、削除のあとの検査の読み取りである。セッションを始める試みは、自分の行を保つ（ADR-0056）。
- kortopi にとって、このメッセージは文の答えではない。そのため、ロック待ちの上限の助言のような、SQLSTATE による助言は続かない。
- コミットの前の apply は、今までどおり `kortopi: nothing was changed` で終わる。

コミット：

- コミットに答えたメッセージを監視が保ったときは、ドライバーが返すメッセージと同じくそれをコミットの答えとし、ADR-0069 の判断にかける。接続は閉じているので、セッションはトランザクションがどうなったかをサーバーに問い合わせられず、結果は分からない。原因はメッセージを挙げ、PostgreSQL から来なかったものならそのことを足す。そして `and then the connection had closed, so the session could not ask the server what became of the transaction` で終わる。
- メッセージなしに接続が切れたコミットの結果は分からず、その原因は上の、接続が切れたときのエラーである。ただし、コミットの同期スタンバイの待ちが終わったという警告のあとでは、原因は ADR-0056 が決めたとおり、ドライバーのエラーだけのままである。接続が閉じた理由は、その警告が伝えている。
- SQLSTATE `25P02`（コミットの前に失敗していたトランザクション）のエラーメッセージを、PostgreSQL のロールバック（何も変わらなかったもの）とみなすのは、それが PostgreSQL から来たときに限る。間にあるものから来たものは、重大度 `ERROR` のほかのエラーメッセージと同じく、ADR-0069 の問い合わせにかける。その SQLSTATE は、トランザクションについて何も伝えないからである（ADR-0070）。前は、何が送ったかにかかわらず、ロールバックとみなしていた。

書き込み：

- PostgreSQL のエラーメッセージではないエラーでバッチが失敗した書き込みは、`update table m.status` のように書き込みそのものを挙げる。ADR-0070 が、PostgreSQL から来なかったエラーメッセージについてそう決めたのと同じである。サーバーは、バッチの文の結果を、全部を実行するまで手元に留めることがある。そのため、届いた結果からは、どの文が失敗したかが分からない。

終わらなかったセッションの行：

- トランザクションの中でセッションのプロセス ID を読む文は、一緒に `transaction_timestamp()` を読む。これはトランザクションの開始時刻であり、`pg_stat_activity` はそれを `xact_start` として示す。kortopi は、トランザクションが終わると両方を一緒に忘れる。
- 行は最初の言葉を保ち、`if it does not end` のあとに次を足す。

  ```text
  , only while its xact_start is 2026-12-05 23:05:10.604455+00, when its transaction began: with another xact_start, or none, the session holds no lock of that transaction and runs none of its statements
  ```

- 開始時刻は UTC でマイクロ秒まで書く。PostgreSQL が、タイムゾーン UTC のもとで、`timestamp with time zone` を `ISO` の形式で書くのと同じ形である。そのため、`xact_start = '2026-12-05 23:05:10.604455+00'` のような条件は、`pg_stat_activity` を読むセッションのタイムゾーンがどうであっても成り立つ。
- kortopi がプロセス ID を知らないセッションの行は、ADR-0070 が決めたとおりのままである。

実験：

- コンテナの PostgreSQL 15.20 と 18.7 で、トランザクションの中の `transaction_timestamp()` は `now()` と等しかった。`pg_stat_activity` にあるそのセッションの行の `xact_start` とも等しかった。`xact_start` は、そのセッションから読んでも、別のセッションから読んでも同じだった。
- エラーかキャンセルがセーブポイントの外で文を終わらせると、セッションは `idle in transaction (aborted)` になった。そのとき `xact_start` と `backend_xid` はなく、`pg_locks` で許可されたロックもなかった。セーブポイントの中では、セッションは同じ状態になったが、`xact_start`・`backend_xid`・ロックを保った。
- `pg_signal_backend` を持ち `pg_read_all_stats` を持たないロールには、別のロールのセッションの `xact_start` も `state` も見えなかった。`pg_read_all_stats` を持たせると、両方が見えた。
- 手作業で、コンテナで動かす Linux 用のバイナリを、別のコンテナの PostgreSQL 18.7 に対して、専用の Docker ネットワークの上で動かした。apply が、別のセッションが持つ行を待っている間に、`docker network disconnect` でクライアントを切り離した。この変更の前、apply は `kortopi: pick the rows to update in table m.status: unexpected EOF` と `kortopi: nothing was changed` を出した。切り離しの 31 秒後に、終了コード 1 で終わった。変更のあとは次を出した。

  ```text
  kortopi: update table m.status: the connection to the server was lost before the answer came, and no error message said why: look for the cause in the server, in the network, and in anything between kortopi and the server, such as a connection pooler: unexpected EOF
  kortopi: nothing was changed
  ```

  終了コードは 1 で、切り離しの 31 秒後に終わった。
- プロトコルを話す偽物のサーバーに対して、kortopi のドライバー v5.13.0 で、実験のために書いたテストで確かめた。接続を閉じる直前の重大度 `ERROR` のエラーメッセージは、パラメータを持つ文が実行に入ってからの答えでは kortopi に届いた。単純プロトコル、文の解析、バッチ、`COPY ... TO` では失われた。エラーメッセージごとに呼ばれるドライバーのハンドラーは、どの場合にもメッセージを受け取った。

動かしていないもの：本物のコネクションプーラー、この変更のもとでのコミット中のネットワークの切断、Windows での監視、PostgreSQL 16 と 17 での `xact_start` の手作業の実験。最後のものは、行の結合テストが 15 から 18 で確かめている。

この決定は、4つの記録を細かくする。

- ADR-0043：プロセス ID があるときの、サーバーがセッションの終わりを確かめなかったときの行は、トランザクションの開始時刻を添え、`xact_start` がその時刻である間に限ってセッションを終わらせるよう伝える。
- ADR-0056：エラーメッセージなしに接続が閉じたコミットの原因は、接続が切れたときのエラーである。ただし、同期スタンバイの待ちが終わったという警告のあとでは、ADR-0056 が決めたとおりのままである。
- ADR-0069：監視が保ったエラーメッセージは、コミットの答えである。`25P02` のエラーメッセージが問い合わせを省くのは、それが PostgreSQL から来たときに限る。
- ADR-0070：接続を閉じる直前の `ERROR` のエラーメッセージが `unexpected EOF` として kortopi に届くという悪い点は、もう当てはまらない。書き込みのエラーは、PostgreSQL のエラーメッセージではないどのエラーでも、書き込みそのものを挙げる。ページは、終わらせるセッションについて、割り込みの時刻も `query_start` も使わなくなる。

### 結果

- 良い点：接続を閉じる直前のプーラーのエラーメッセージは、kortopi が文を動かすどこでも、ADR-0070 の助言とともに運用者に届く。
- 良い点：切れたネットワーク、去ったサーバー、何も言わずに接続を閉じたプーラーは、接続が切れたことと、どこを見ればよいかを伝える。前は `unexpected EOF` や `conn closed` だけだった。ドライバーのエラーは行の終わりに残るので、それを探していたスクリプトは今も見つけられる。
- 良い点：間にあるものから来た `25P02` のエラーメッセージは、何も変わらなかったコミットとして読まれなくなる。
- 良い点：終わらなかったセッションの行は、同じプロセスであとから始まったセッションと実行のセッションを、ジョブの時計なしに見分ける条件を示す。実行の何も持たないセッションは、その条件を満たさない。
- 悪い点：監視は、リーダーを組み立てるドライバーの仕組み（`BuildFrontend`）に頼る。ドライバーの将来のバージョンがそれを変えることがある。各手順のテストが結果を固定する。
- 悪い点：メッセージを保つのは、それが最後のメッセージであるときに限る。プーラーがエラーメッセージのあとに通知のような別のメッセージを送れば、エラーはメッセージなしで伝わる。
- 悪い点：監視は、サーバーが送るどのバイトも見て、エラーメッセージのバイトを写す。そのコストは測っていない。
- 悪い点：終わらなかったセッションの行が長くなる。
- 悪い点：`pg_read_all_stats` の権限も実行のロールの権限も持たないロールには、セッションの `xact_start` が見えず、条件を使えない。ページはそのことを伝える。
- 悪い点：「look for the cause in the server, in the network, and in anything between kortopi and the server」は一般的な言葉である。kortopi にはそれらを見分けられない。

### 確認の方法

- `internal/postgres` では、`TestMessageWatch` が、分かれて届くメッセージに対する監視を固定する。`TestLostConnection` は手順のエラーを固定する。対象は、間にあるもののエラーメッセージと PostgreSQL のエラーメッセージのあと、メッセージなし、答えの終わりと一緒に来たメッセージのあと、ドライバーが返したメッセージのあとである。接続とは関係のないエラーと割り込みのあとには付かないことも固定する。`TestLostWrite` は書き込みの名前を、`TestLostCommit` は、メッセージのあと、メッセージなし、スタンバイの警告のあとのコミットの原因を固定する。`TestCommitOutcome` は、間にあるものから来た `25P02` のあとの問い合わせを固定する。`TestNotEnded` と `TestBeginForgetsTheProcessID` は、行と開始時刻を固定する。
- PostgreSQL の各バージョンに対して、次の3つが行を固定し、行の条件で `pg_stat_activity` のセッションを見つける。`TestInterruptWithoutAnAnswer`・`TestInterruptDuringTheCheck`・`TestInterruptAsTheCheckClosesItsSession` である。`TestApplyCommitWhoseStandbyWaitEnds` は、警告のあとの原因を固定する。
- `cmd/kortopi` では、代役を通して、`TestLimitsOfAPooler` が出力の全体を固定する。対象は、問い合わせを `ERROR` と接続の終わりで終わらせる制限と、接続の終わりだけで終わらせる制限である。`TestCommitQuestionThroughAPooler` はプロキシを通して、メッセージのあとで接続が切れたコミットと、メッセージなしに切れたコミットの分からない結果を固定する。`TestApplyWhoseSessionEndsDuringTheWaitForAStandby` は警告のあとの原因を固定する。`TestEveryGoroutineRecovers` は、リーダーがパニックを回復することを確かめる。

## 選択肢の長所と短所

### ドライバーのリーダーの下での、サーバーのメッセージの監視

- 良い点：プロトコルが各メッセージの区切りを示すので、どのメッセージが最後に来たかと、その答えが終わっていたかが分かる。
- 良い点：ドライバーを変えずに済む。
- 悪い点：ドライバーとは別に、プロトコルの区切りをもう一度追う。

### エラーメッセージごとに呼ばれるドライバーのハンドラー

- 良い点：実験のどの場合にも、ドライバーはエラーメッセージのたびにこれを呼んだ。
- 悪い点：ほかのメッセージは見えない。そのため、答えが終わったメッセージと失われたメッセージを見分けられず、前の文のメッセージと失敗した文のメッセージも見分けられない。
- 悪い点：その既定のふるまいは `FATAL` のあとで接続を閉じる。kortopi のハンドラーは、それをやり直さなければならない。

### エラーメッセージを得ず、接続が切れたことだけを伝える

- 良い点：最も単純である。
- 悪い点：運用者が必要とする原因であるプーラーのメッセージは、失われたままである。

### プロセス ID とともに読み、`xact_start` がそれと等しいことを求めるトランザクションの開始時刻

- 良い点：どちらもサーバーから、1つの文で得られる。
- 良い点：トランザクションのロックを持たず、その文を動かしていないセッションは、別の `xact_start` を持つか、何も持たない。
- 悪い点：セッションの `xact_start` が見えないロールは、これを使えない。

### `xact_start` か `query_start` がそれより前であることを求める割り込みの時刻

- 良い点：サーバーからほかに何も要らない。
- 悪い点：割り込みの時刻はサーバーではなくジョブの時計のものであり、kortopi はそれを出さない。
- 悪い点：運用者は、実行のロックを持たない `idle in transaction (aborted)` のセッションまで終わらせてしまう。

### `backend_xid` が示すトランザクション ID

- 良い点：サーバーの稼働の中で、1つのトランザクションを指す。
- 悪い点：トランザクションが ID を得るのは最初の書き込みのときである。そのため、計画、書き出し、書き込みの前の apply には ID がない。また、セーブポイントの外で文が失敗すると、PostgreSQL は ID を消す。

## 補足

- issue 161 の2番目の項目、issue 174・175・176。
- ADR-0019、ADR-0043、ADR-0056、ADR-0068、ADR-0069、ADR-0070。
- PostgreSQL の文書の [`pg_stat_activity`](https://www.postgresql.org/docs/current/monitoring-stats.html#MONITORING-PG-STAT-ACTIVITY-VIEW) と、プロトコルの [message flow](https://www.postgresql.org/docs/current/protocol-flow.html)。

<!-- i18n-source: ADR-0071-say-that-the-connection-was-lost-with-the-error-message-before-and-give-the-start-of-the-transaction-with-the-pid.md sha256:2998a863319a1bca2f2be3c0d0f87c57cc87c65b9d6319f5d9d6925fc531a50a -->
