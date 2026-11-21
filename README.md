# gomutator

Go 向けの差分駆動ミューテーションテストツールです。変更したコードだけを回し、前回の結果を使い回して、再実行を速くすることを目指します。

> **状態:** プロトタイプです(マイルストーン 4 まで)。比較演算子の変異だけを扱い、全ミュータントを 1 回のビルドで判定します。各ミュータントは、それを通るテストだけで判定し、通るテストがなければ NoCoverage にします。埋め込むとビルドできない比較は外して CompileError として報告し、スコアには含めません。前回の結果を `.gomutator/` に保存し、何も変えずに再実行したら、ビルドもテストも実行せずに終わります(`--no-cache` で全部やり直せます)。`--since` はまだありません。

```bash
go build -o gomutator.exe ./cmd/gomutator
cd testdata/sample
../../gomutator.exe run ./...
```

結果は 1 行に 1 ミュータントずつ(判定、位置、mutator、置換、実行したテストの数)出て、最後にスコアが出ます。`testdata/sample` では 20 個のうち 3 個が Survived になります。

## 目指すもの

Go の既存ツールは、次の機能をそれぞれ一部しか持っていません。gomutator はこれを 1 つにまとめます。

- **1 回ビルドの切り替え方式:** 全ミュータントをソースに埋め込んでテストバイナリを 1 回だけ作り、実行時に切り替える
- **テストごとのカバレッジ:** 各ミュータントで、それを通るテストだけを実行する
- **位置に依存しない ID と関数単位の再利用:** 行と列を ID に入れないので、編集していない関数の結果はそのまま使える
- **差分実行:** `--since <ref>` で、`git diff` に含まれるミュータントだけを実行する

## 開発

Go 1.27 以降が必要です。

```bash
go build ./...
go vet ./...
go test ./...
```

動作確認用の対象モジュールが `testdata/sample` にあります(別モジュールなので、上の `./...` には含まれません)。

```bash
cd testdata/sample && go test ./...
```

## 構成

| パス | 役割 |
|---|---|
| `cmd/gomutator` | CLI |
| `internal/instrument` | 全ミュータントの埋め込みと overlay の生成 |
| `internal/mutators` | 変異の候補を作る |
| `internal/identity` | MutantKey と ScopeHash |
| `internal/coverage` | テストごとのカバレッジ |
| `internal/runner` | テストバイナリのビルドと実行 |
| `internal/cache` | スナップショットと再利用の判定 |
| `internal/diff` | `git diff` からの対象選択 |
| `testdata/sample` | 動作確認用の対象モジュール |

## ロードマップ

1. 切り替え方式のプロトタイプ
2. テストごとのカバレッジ
3. コンパイルエラーの処理
4. ID とキャッシュ
5. `--since`
6. 変異の種類を増やす
7. レポート
