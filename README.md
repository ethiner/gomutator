# gomutator

Go 向けの差分駆動ミューテーションテストツールです。変更したコードだけを回し、前回の結果を使い回して、再実行を速くすることを目指します。

> **状態:** プロトタイプです(マイルストーン 7 まで)。比較演算子(ポインターやインターフェースなどの `==` と `!=` は入れ替えだけ)、算術演算子、代入演算子(`+=` など)の置き換え、`if` と `for` の条件の true/false 化、文の削除、戻り値のゼロ値化を扱い(`--mutators` で種類を選べます)、全ミュータントを 1 回のビルドで判定します。各ミュータントは、それを通るテストだけで判定し、通るテストがなければ NoCoverage にします。埋め込むとビルドできない場所(結果の型の名前が関数の中の変数に隠される return のゼロ値など)は外して CompileError として報告し、スコアには含めません。`// Code generated ... DO NOT EDIT.` のある生成ファイルには変異を作りません。前回の結果を `.gomutator/` に保存し、何も変えずに再実行したら、ビルドもテストも実行せずに終わります(`--no-cache` で全部やり直せます)。`--since <ref>` で、ref からの変更(コミットしていない変更と未追跡のファイルを含む)と交差するミュータントだけを判定できます。

```bash
go build -o gomutator.exe ./cmd/gomutator
cd testdata/sample
../../gomutator.exe run ./...
```

結果は 1 行に 1 ミュータントずつ(判定、位置、mutator、置換、実行したテストの数)出て、最後にスコアが出ます。`testdata/sample` では 34 個のうち 4 個が Survived になります(期待は `testdata/sample/README.md`)。

`--format` で結果の形式を変えられます。`--output` を付けると、標準出力ではなくファイルに UTF-8 で書きます(PowerShell 5.1 の `>` は UTF-16 になるため)。

```bash
# mutation-testing-elements の JSON。HTML のビューアで読めます
../../gomutator.exe run --format json --output ~/mutation.json ./...
# GitHub Actions のアノテーション。検出できなかったミュータントの行に警告が付きます
../../gomutator.exe run --format github ./...
```

CI で失敗にしたいときは `--min-score <数>`(0 から 100)を付けます。スコアがその値を下回ると、結果を書き出したあとに終了コード 1 で終わります。付けなければ、Survived があっても終了コードは 0 です。

```bash
../../gomutator.exe run --min-score 80 ./...
```

ミュータント 1 個の実行の上限は、ミュータントごとに決まります。変異なしで全テストを 1 本だけ実行した時間と、そのミュータントが動かすテストをカバレッジの測定で測った時間の合計の、長いほうの 3 倍に 5 秒を足した値です。測定はミュータントの実行と同じ数を同時に動かすので、並列の負荷で遅くなる分も上限に入ります。超えたら Timeout(検出した側)になります。`--timeout 30s` で全パッケージに同じ上限を指定でき、`--parallel 2` で同時に実行する数を変えられます。`for` の条件を true にしたミュータントのように止まらないものが多いときや、CI の CPU が少ないときに使います。同時に実行する数の既定は CPU の数の半分で、6 までです(`gomutator help` に、その機械での値が出ます)。同時に動かす数を増やしすぎると、テストが遅くなって上限を超え、終わるはずのミュータントが Timeout になることがあります。上限は同じ数で動かしたカバレッジの測定の時間からも決まりますが、測定のときよりミュータントの実行のときのほうが負荷が重いと、見込みきれません。前回 Timeout だったミュータントは、今回の上限のほうが長ければ、前回の結果を使わずにやり直します(短い `--timeout` で出た Timeout が、そのあとの実行に残らないようにするため)。

テストが別のプロセスを起こしていても、テストバイナリを止めるときに、その子孫もまとめて止めます。時間切れのときと、テストバイナリが普通に終わったときの両方です。Windows では Job Object を、Unix ではプロセスグループを使います。Unix では、自分で `setsid` や `setpgid` をした子孫は止められません。gomutator を gomutator 自身に当てたときの、内側の gomutator が起こしたテストバイナリも同じです。

```bash
../../gomutator.exe run --timeout 30s --parallel 2 ./...
```

フラグの一覧は `gomutator help` で見られます。

gomutator 自身が変わったら、前回の結果はすべて捨てます。`go install github.com/ethiner/gomutator/cmd/gomutator@版` で入れたものは版で比べるので、入れた場所やマシンが違っても `.gomutator/` を引き継げます(CI でキャッシュを引き継ぐときに使えます)。checkout からビルドしたものは実行ファイルのハッシュで比べるので、ビルドし直すたびに捨てます。別のディレクトリでビルドしたものとも比べるなら、`go build -trimpath` を付けてください。

対象にしたパッケージが使う、対象にしなかったパッケージ(`./sub` だけを回したときの、`sub` が import するメインモジュールのパッケージなど)、`replace` でディレクトリを指すモジュール、go.work で使うほかのモジュールを変えたときも、前回の結果をそのまま使わず、カバレッジを測り直します。Go 以外のファイル(`.s`、`.c`、`.h`、`.syso` など)と cgo のファイル、テストだけが使うパッケージの `testdata` の変更も追います。外部のモジュールは go が選んだ版で、Go の版は `go env` で追います。対象にしたパッケージのモジュールの `go.mod` と `go.sum`、それに `go.work` を変えたら、全部を判定し直します(go.work のほかのモジュールや replace 先の `go.mod` は、選ばれる版と言語の版でパッケージごとに追います)。標準ライブラリの中の編集、go.work.sum、go list の一覧に出ないファイル(パッケージのディレクトリの外の `#include "../x.h"`、`#cgo LDFLAGS` で渡す `.a` など)、`CC` や `CGO_CFLAGS` などの環境変数は追いません。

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

`go test ./...` は十数秒で終わります。`internal/runner` の判断のロジック(キャッシュ、`--since`、Timeout、ビルドの失敗の扱い)のテストは、go コマンドとテストバイナリの代わりに偽の実装を使い、本物の `go test -c` を通すテストは数本だけです(どれを残したかは `internal/runner/doc.go`)。偽の実装は、パッケージの読み込みも go コマンドを起こさずにします(本物と同じ結果になることは `TestSrcLoadMatchesLoad` で確かめます)。Windows でウイルス対策ソフトのスキャンが遅いときは、テストを走らせるときだけ `TMP` を除外の中のディレクトリに向けると速くなります。

gomutator を gomutator 自身に当てるときは、`GOMUTATOR_TEST_SLOTS=1` を付けます。`internal/runner` のテストを 1 つずつ動かすので、Timeout の上限(変異なしの実行時間から決まる)が、同時に動かしたときの時間に見合うようになります。付けないと、`internal/runner` のミュータントの多くが Timeout になります。

```bash
GOMUTATOR_TEST_SLOTS=1 ./gomutator.exe run --since main ./...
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
| `internal/report` | テキスト、JSON、GitHub のアノテーションの書き出し |
| `testdata/sample` | 動作確認用の対象モジュール |

## ロードマップ

1. 切り替え方式のプロトタイプ
2. テストごとのカバレッジ
3. コンパイルエラーの処理
4. ID とキャッシュ
5. `--since`
6. 変異の種類を増やす
7. レポート
