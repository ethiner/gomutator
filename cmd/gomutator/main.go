// Command gomutator は Go 向けの差分駆動ミューテーションテストツールです。
//
// いまはプロトタイプの段階です。
// 扱う変異の種類は internal/mutators の doc.go にあります。
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/ethiner/gomutator/internal/mutators"
	"github.com/ethiner/gomutator/internal/runner"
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
		return runCmd(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "不明なサブコマンドです: %s\n\n", args[0])
		usage(stderr)
		return 1
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `使い方: gomutator <サブコマンド> [引数]

サブコマンド:
  run [フラグ] [パッケージ...]   ミューテーションテストを実行する(省略時は ./...)
  version                       バージョンを表示する
  help                          この説明を表示する

run のフラグ:
  --no-cache           前回の結果(.gomutator/)を使わずに全部やり直す。今回の結果は保存し直す
  --since <ref>        ref と HEAD の共通の祖先から作業ツリーまでの変更(コミットしていない変更と
                       未追跡のファイルを含む)と交差するミュータントだけを判定する
  --mutators <名前,…>  使う mutator をカンマ区切りで選ぶ(省略時はすべて)。大文字と小文字は区別しない
                       ROR(比較演算子)、AOR(算術演算子と代入演算子)、COND(if と for の条件)、
                       STMT(文の削除)、ZERO(戻り値のゼロ値)
`)
}

// runOptions は run サブコマンドの引数です。
type runOptions struct {
	patterns []string
	noCache  bool
	since    string
	mutators []string // nil ならすべて
}

// parseRunArgs は run の引数を読みます。flag パッケージのエラーは英語なので、自分で読みます。
// フラグは -name と --name のどちらでも書けます。値は「--since ref」と「--since=ref」のどちらでも書けます。
func parseRunArgs(args []string) (runOptions, error) {
	var o runOptions
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			o.patterns = append(o.patterns, a)
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		switch name {
		case "no-cache":
			if hasValue {
				return o, fmt.Errorf("--no-cache は値を取りません: %s", a)
			}
			o.noCache = true
		case "since":
			if !hasValue {
				if i+1 >= len(args) {
					return o, fmt.Errorf("--since には ref を指定してください(例: --since main)")
				}
				i++
				value = args[i]
			}
			if value == "" || strings.HasPrefix(value, "-") {
				return o, fmt.Errorf("--since の値が正しくありません: %q", value)
			}
			o.since = value
		case "mutators":
			if !hasValue {
				if i+1 >= len(args) {
					return o, fmt.Errorf("--mutators には mutator の名前を指定してください(例: --mutators ROR,AOR)")
				}
				i++
				value = args[i]
			}
			names, err := mutators.Select(strings.Split(value, ","))
			if err != nil {
				return o, fmt.Errorf("--mutators: %w", err)
			}
			o.mutators = names
		default:
			return o, fmt.Errorf("不明なフラグです: %s", a)
		}
	}
	return o, nil
}

// runCmd は run サブコマンドです。カレントディレクトリを基準にパッケージを解釈します。
func runCmd(args []string, stdout, stderr io.Writer) int {
	opts, err := parseRunArgs(args)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	dir, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	rep, err := runner.Run(ctx, runner.Config{
		Dir: dir, Patterns: opts.patterns,
		// 前回の結果は、カレントディレクトリの .gomutator/ に置く。
		CacheDir:    filepath.Join(dir, ".gomutator"),
		NoReuse:     opts.noCache,
		Since:       opts.since,
		Mutators:    opts.mutators,
		ToolVersion: version,
	})
	if err != nil {
		fmt.Fprintf(stderr, "gomutator: %v\n", err)
		return 1
	}
	printWarnings(stderr, rep)
	printReport(stdout, dir, rep)
	return 0
}

// printWarnings は警告を 1 行ずつ書き出します。
func printWarnings(w io.Writer, rep *runner.Report) {
	for _, m := range rep.Warnings {
		fmt.Fprintf(w, "警告: %s\n", m)
	}
}

// printReport は結果をテキストで書き出します。
func printReport(w io.Writer, dir string, rep *runner.Report) {
	if rep.Since != "" {
		if len(rep.Results) == 0 {
			fmt.Fprintf(w, "--since %s: 全体 %d 個のうち、変更と交差するミュータントはありません\n", rep.Since, rep.Total)
			return
		}
		fmt.Fprintf(w, "--since %s: 全体 %d 個のうち、変更と交差する %d 個を判定しました\n", rep.Since, rep.Total, len(rep.Results))
	}
	for _, r := range rep.Results {
		name := r.Pos.Filename
		if rel, err := filepath.Rel(dir, name); err == nil {
			name = rel
		}
		tests := ""
		switch {
		case r.AllTests:
			tests = " (全テスト)"
		case len(r.Tests) > 0:
			tests = fmt.Sprintf(" (テスト %d 個)", len(r.Tests))
		case r.Status == runner.CompileError:
			tests = fmt.Sprintf(" (%s)", r.Reason)
		}
		if r.Reused {
			tests += " [前回の結果]"
		}
		fmt.Fprintf(w, "%-12s %s:%d:%d %s %s → %s%s\n",
			r.Status, filepath.ToSlash(name), r.Pos.Line, r.Pos.Column, r.Mutator, r.Original, r.Replacement, tests)
	}
	killed, survived := rep.Count(runner.Killed), rep.Count(runner.Survived)
	timeout, noCov := rep.Count(runner.Timeout), rep.Count(runner.NoCoverage)
	compileErr := rep.Count(runner.CompileError)
	// CompileError はスコアに含めない。
	scored := killed + survived + timeout + noCov
	score := 0.0
	if scored > 0 {
		score = float64(killed+timeout) / float64(scored) * 100
	}
	fmt.Fprintf(w, "\nミュータント %d 個: Killed %d、Survived %d、Timeout %d、NoCoverage %d、CompileError %d、スコア %.1f%%(CompileError を除く %d 個に対して)\n",
		scored+compileErr, killed, survived, timeout, noCov, compileErr, score, scored)
	fmt.Fprintf(w, "ビルド %d 回(カバレッジ用 %d 回)、ミュータントの実行 %d 回、前回の結果を使ったミュータント %d 個\n",
		rep.Builds, rep.CoverBuilds, rep.TestRuns, rep.Reused)
}
