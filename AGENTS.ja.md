# AGENTS.md

コーディングエージェント向けの指示である。人は [README.ja.md](README.ja.md) から読む。

このファイルには、コマンド、置き場所、一般的な既定と違う決まりだけを書く。
決まりの理由は、その決まりが挙げる決定の記録（[docs/adr/](docs/adr/README.ja.md)）にある。

## コマンド

| コマンド | 使いどころ |
|---|---|
| `make setup` | 固定した道具・依存・Git フックを入れる。 |
| `make fmt` | ファイルを整形する。 |
| `make gen` | 生成物を作り直す。 |
| `make check` | 速いチェック。これが通るまで、変更は終わっていない。 |
| `make check-all` | 速いチェックと遅いチェック。CI が実行する。 |
| `make build` | `bin/kortopi` をビルドする。 |

- 作業中は範囲を絞れる。`CHECK_SCOPE=changed make check` か `CHECK_FILES=<paths> make check` を使う。`CHECK_FILES` のパスは改行で区切る。最後は絞らずに `make check` を実行する。
- チェックが失敗すると `file:line: [rule] message` の形で出る。原因を直す。ルールを無効にしない。無視するコメントを足さない。ファイルを対象から外さない。
- ルールが今回の場合に合わないと考えたら、作業を止めてそう伝える。決定を変えるには決定の記録が要る（スキル `write-adr`）。

## 置き場所

| パス | 中身 |
|---|---|
| `cmd/kortopi/` | CLI の入口。 |
| `internal/` | kortopi のパッケージ。データベースごとに違う部分は、`internal/postgres/` のような、その DB ごとの部品のパッケージにまとめる。ほかの部分は、接点である `internal/dialect/` を通して DB ごとの部品を使う。この接点自体は DB ごとの部品ではない。`lint-go` がこの境界を守らせる。（ADR-0019、ADR-0036） |
| `tools/` | このリポジトリのチェックと生成器（独立した Go のモジュールとスクリプト）。ここにあるものはバイナリに入らない。 |
| `make/` | make のターゲット。分野ごとに1ファイル。 |
| `docs/adr/` | 決定の記録。 |
| `docs/reference/` | kortopi の利用者に向けたページ。宣言のファイル、値の比べ方、各コマンドを説明する。 |
| `docs/guides/` | 繰り返す作業のやり方。`.claude/skills/` のスキルはこれに従う。 |
| `.claude/` | Claude Code のフック・スキル・サブエージェント。 |

## 一般的な既定と違う決まり

- **道具。** 道具をグローバルに入れない。`npx`・`go install`・`pip` で実行しない。`mise.toml`（そのあと `make tools-lock`）・`package.json`・`pyproject.toml`・`tools/go.mod` のどれかでバージョンを固定し、`make` から実行する。lint や整形の道具を足す前に、固定済みの道具がその関心事を扱っていないかを確かめる。（ADR-0004）
- **文書。** `foo.md` は英語で、これを正とする。`foo.ja.md` はその日本語の対訳である。2つを同じコミットで変え、`make i18n-stamp` を実行する。コード・コメント・コミットメッセージと、kortopi が出力するメッセージは英語だけで書く。（ADR-0003、[ガイド](docs/guides/translation.ja.md)）
- **決定の記録。** 新しい決定や決定の変更は `docs/adr/ADR-NNNN-<slug>.md` に書く。受け入れた記録の決定を書き換えない。その記録を置き換える記録を書く。（ADR-0001）
- **生成物とロックファイル。** 手で書き換えない。元を直して `make gen` を実行するか、パッケージマネージャーを使う。
- **データベース。** テストは、テストがコンテナで起動した PostgreSQL だけを相手にする。マシンにどんな認証情報があっても、実際の環境のデータベースには接続しない。（ADR-0019）
- **コマンドのテスト。** 並列に動かし、接続の設定は `t.Setenv` ではなく、テストの `e2e`（`connect`・`connectAs`・`withOptions`）を通してコマンドに渡す。環境変数を設定するのは環境変数の読み取りを確かめるテストだけで、それは順に動かす。（ADR-0052）
- **データベースを汚さない。** kortopi が作るのはセッションの一時テーブルだけである。自分用のテーブル・スキーマ・関数・拡張は作らない。（ADR-0010）
- **コミット。** Conventional Commits に従い、1つのコミットの目的は1つにする。フックを飛ばさない。
- **GitHub Actions。** ワークフローのステップは、チェックアウトと mise の準備のあとは `make` だけを呼ぶ。Action はコミット SHA で固定する。すべてのチェックが通ったうえで `fast` が時間の予算だけで失敗したときは、`full` が通ってから、失敗したジョブを再実行する。ロックファイルを変えるプルリクエストで起こりうる。（ADR-0004、ADR-0005、ADR-0061）
- **Issue。** issue は、その種類のフォームと[ガイド](docs/guides/issues.ja.md)に従う（スキル `write-issue`）。issue を作ると公開されるので、作るのは、依頼した人か作業の指示が求めたときだけにする。（ADR-0041）
- **禁止。** `.env` を読まない。force push をしない。`main` に push しない。

<!-- i18n-source: AGENTS.md sha256:f4d3555ad27d0cc818b0ee4daa291b49548bbfffccbf015f47d47c2f0fcf0cd4 -->
