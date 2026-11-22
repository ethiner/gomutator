package report

import (
	"fmt"
	"io"
	"path/filepath"

	"github.com/ethiner/gomutator/internal/runner"
)

// Text は結果をテキストで書き出します。dir はファイルの名前を相対パスにする基準です。
func Text(w io.Writer, dir string, rep *runner.Report) {
	if rep.Since != "" {
		if len(rep.Results) == 0 {
			fmt.Fprintln(w, noneLine(rep))
			return
		}
		fmt.Fprintln(w, sinceLine(rep))
	}
	for _, r := range rep.Results {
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
		// json や github と違い、dir の外のファイルも ../ を付けて相対パスにする。
		name := r.Pos.Filename
		if rel, err := filepath.Rel(dir, name); err == nil {
			name = rel
		}
		fmt.Fprintf(w, "%-12s %s:%d:%d %s %s → %s%s\n",
			r.Status, filepath.ToSlash(name), r.Pos.Line, r.Pos.Column, r.Mutator, r.Original, r.Replacement, tests)
	}
	fmt.Fprintf(w, "\n%s\n%s\n", scoreLine(rep), statsLine(rep))
}

// noneLine は --since で判定するミュータントがなかったときの 1 行です。
func noneLine(rep *runner.Report) string {
	return fmt.Sprintf("--since %s: 全体 %d 個のうち、変更と交差するミュータントはありません", rep.Since, rep.Total)
}

// sinceLine は --since で判定した数の 1 行です。
func sinceLine(rep *runner.Report) string {
	return fmt.Sprintf("--since %s: 全体 %d 個のうち、変更と交差する %d 個を判定しました", rep.Since, rep.Total, len(rep.Results))
}

// scoreLine は判定ごとの数とスコアの 1 行です。CompileError はスコアに含めません。
func scoreLine(rep *runner.Report) string {
	killed, survived := rep.Count(runner.Killed), rep.Count(runner.Survived)
	timeout, noCov := rep.Count(runner.Timeout), rep.Count(runner.NoCoverage)
	compileErr := rep.Count(runner.CompileError)
	scored := killed + survived + timeout + noCov
	score := 0.0
	if scored > 0 {
		score = float64(killed+timeout) / float64(scored) * 100
	}
	return fmt.Sprintf("ミュータント %d 個: Killed %d、Survived %d、Timeout %d、NoCoverage %d、CompileError %d、スコア %.1f%%(CompileError を除く %d 個に対して)",
		scored+compileErr, killed, survived, timeout, noCov, compileErr, score, scored)
}

// statsLine はビルドと実行の回数の 1 行です。
func statsLine(rep *runner.Report) string {
	return fmt.Sprintf("ビルド %d 回(カバレッジ用 %d 回)、ミュータントの実行 %d 回、前回の結果を使ったミュータント %d 個",
		rep.Builds, rep.CoverBuilds, rep.TestRuns, rep.Reused)
}

// relPath は、name を dir からの相対パスにして、区切りを / にします。dir の外なら絶対パスのままです。
func relPath(dir, name string) string {
	if rel, err := filepath.Rel(dir, name); err == nil && filepath.IsLocal(rel) {
		name = rel
	}
	return filepath.ToSlash(name)
}
