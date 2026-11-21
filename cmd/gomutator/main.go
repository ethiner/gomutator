// Command gomutator は Go 向けの差分駆動ミューテーションテストツールです。
//
// まだ雛形の段階で、どのサブコマンドも
// ミューテーションテストは実行しません。
package main

import (
	"fmt"
	"io"
	"os"
)

// version はリリース時に -ldflags で上書きする想定です。
var version = "0.0.0-dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run は引数を解釈して終了コードを返します。テストから呼べるよう main から分けています。
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 1
	}
	switch args[0] {
	case "version":
		fmt.Fprintln(stdout, version)
		return 0
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	case "run":
		fmt.Fprintln(stderr, "gomutator run はまだ実装されていません")
		return 1
	default:
		fmt.Fprintf(stderr, "不明なサブコマンドです: %s\n\n", args[0])
		usage(stderr)
		return 1
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `使い方: gomutator <サブコマンド> [引数]

サブコマンド:
  run [パッケージ...]   ミューテーションテストを実行する(未実装)
  version              バージョンを表示する
  help                 この説明を表示する
`)
}
