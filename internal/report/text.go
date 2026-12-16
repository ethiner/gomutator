package report

import (
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ethiner/gomutator/internal/mutators"
	"github.com/ethiner/gomutator/internal/runner"
)

// Text writes the results as text. dir is the base for making file names relative.
func Text(w io.Writer, dir string, rep *runner.Report) {
	if rep.Since != "" {
		if len(rep.Results) == 0 {
			fmt.Fprintln(w, noneLine(rep))
			// Print the excluded count even if the changes are only in files excluded by
			// --exclude-files, so that the user can notice when a pattern that is too broad
			// excludes the whole change.
			silencedLines(w, rep)
			return
		}
		fmt.Fprintln(w, sinceLine(rep))
	}
	for _, r := range rep.Results {
		tests := ""
		note := ""
		switch {
		case r.Uninfected:
			note = "。記録では値が変わらない"
		case r.Narrowed && r.Status == runner.Survived:
			note = "。値が変わるものと速いものだけ実行"
		}
		switch {
		case r.AllTests:
			tests = " (全テスト" + note + ")"
		case len(r.Tests) > 0:
			tests = fmt.Sprintf(" (テスト %d 個%s)", len(r.Tests), note)
		case r.Status == runner.CompileError:
			tests = fmt.Sprintf(" (%s)", r.Reason)
		case r.Status == runner.Ignored && r.SkippedCall != "":
			tests = fmt.Sprintf(" (--skip-calls: %s)", r.SkippedCall)
		case r.Status == runner.Ignored:
			tests = fmt.Sprintf(" (注釈: %s)", r.Reason)
		}
		if r.Reused {
			tests += " [前回の結果]"
		}
		fmt.Fprintf(w, "%-12s %s:%d:%d %s %s → %s%s\n",
			r.Status, textPath(dir, r.Pos.Filename), r.Pos.Line, r.Pos.Column, r.Mutator, r.Original, r.Replacement, tests)
	}
	if rep.DryRun {
		fmt.Fprintf(w, "\n%s\n%s", dryRunLine(rep), dryRunPackages(rep))
		silencedLines(w, rep)
		return
	}
	fmt.Fprintf(w, "\n%s\n%s\n", scoreLine(rep), statsLine(rep))
	if line := uninfectedLine(rep); line != "" {
		fmt.Fprintln(w, line)
	}
	silencedLines(w, rep)
}

// silencedLines writes the lines with the number of items left out by the user's settings
// (--skip-calls and --exclude-files). They come at the end of text and github so that the user
// notices what is left out.
func silencedLines(w io.Writer, rep *runner.Report) {
	for _, line := range []string{skippedCallsLine(rep), excludedFilesLine(rep)} {
		if line != "" {
			fmt.Fprintln(w, line)
		}
	}
}

// excludedFilesLine returns one line with the number of files and mutants excluded by
// --exclude-files, or an empty string if there are none. Excluded mutants do not appear in the
// results, so this line is the only place where a pattern that is too broad (such as internal/)
// shows up.
func excludedFilesLine(rep *runner.Report) string {
	if rep.ExcludedMutants == 0 {
		return ""
	}
	return fmt.Sprintf("--exclude-files で外したファイル %d 個(ミュータント %d 個。判定せず、結果にも出していません)", rep.ExcludedFiles, rep.ExcludedMutants)
}

// skippedCallsLine returns one line with the number of statements that --skip-calls left out of
// STMT (Ignored), or an empty string if there are none. They are left out by default, so text and
// github print the line to make this noticeable (in json, each one is visible as Ignored).
func skippedCallsLine(rep *runner.Report) string {
	n := skippedCalls(rep)
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("Ignored のうち %d 個は、--skip-calls で STMT の判定から外したログなどの呼び出しの文です(判定するときは --skip-calls none)", n)
}

// skippedCalls returns the number of statements left out by --skip-calls (Ignored).
func skippedCalls(rep *runner.Report) int {
	n := 0
	for _, r := range rep.Results {
		if r.Status == runner.Ignored && r.SkippedCall != "" {
			n++
		}
	}
	return n
}

// dryRunLine returns one line with the number of mutants to evaluate in a dry run (Pending),
// counted per mutator.
func dryRunLine(rep *runner.Report) string {
	counts := map[string]int{}
	for _, r := range rep.Results {
		if r.Status == runner.Pending {
			counts[r.Mutator]++
		}
	}
	var parts []string
	for _, name := range mutators.All {
		parts = append(parts, fmt.Sprintf("%s %d", name, counts[name]))
	}
	ignored := ""
	if n := rep.Count(runner.Ignored); n > 0 {
		var parts []string
		if calls := skippedCalls(rep); calls < n {
			parts = append(parts, fmt.Sprintf("注釈 %d 個", n-calls))
		}
		if calls := skippedCalls(rep); calls > 0 {
			parts = append(parts, fmt.Sprintf("--skip-calls %d 個", calls))
		}
		ignored = fmt.Sprintf("。ほかに止めたもの %d 個(%s)", n, strings.Join(parts, "、"))
	}
	return fmt.Sprintf("dry-run: 判定するミュータント %d 個(%s)%s。ビルドもテストもしていません",
		rep.Count(runner.Pending), strings.Join(parts, "、"), ignored)
}

// dryRunPackages lists the number of mutants to evaluate in a dry run, one package per line in path
// order.
func dryRunPackages(rep *runner.Report) string {
	counts := map[string]int{}
	for _, r := range rep.Results {
		if r.Status == runner.Pending {
			counts[r.PkgPath]++
		}
	}
	var b strings.Builder
	for _, pkg := range slices.Sorted(maps.Keys(counts)) {
		fmt.Fprintf(&b, "  %s %d 個\n", pkg, counts[pkg])
	}
	return b.String()
}

// uninfectedLine returns one line with the number of Survived mutants for which no test changed the
// value (no test infected them), or an empty string if there are none.
func uninfectedLine(rep *runner.Report) string {
	n := 0
	for _, r := range rep.Results {
		if r.Uninfected {
			n++
		}
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("Survived %d 個のうち %d 個は、通るテストはあるが、記録した実行では、どのテストでも変異の場所の値が元と変わらなかったものです(遅いテストは実行せず、速いテストは実行して通りました。%s)",
		rep.Count(runner.Survived), n, uninfectedHint)
}

// noneLine returns the line for when --since leaves no mutants to evaluate.
func noneLine(rep *runner.Report) string {
	return fmt.Sprintf("--since %s: 全体 %d 個のうち、変更と交差するミュータントはありません", rep.Since, rep.Total)
}

// sinceLine returns the line with the number of mutants evaluated with --since. A dry run evaluates
// nothing, so it only gives the number that overlap.
func sinceLine(rep *runner.Report) string {
	if rep.DryRun {
		return fmt.Sprintf("--since %s: 全体 %d 個のうち、変更と交差するのは %d 個です", rep.Since, rep.Total, len(rep.Results))
	}
	n := rep.Count(runner.Ignored)
	if n == 0 {
		return fmt.Sprintf("--since %s: 全体 %d 個のうち、変更と交差する %d 個を判定しました", rep.Since, rep.Total, len(rep.Results))
	}
	// The number evaluated excludes the ignored ones (the wording avoids one "of" inside another).
	return fmt.Sprintf("--since %s: 全体 %d 個のうち、変更と交差するのは %d 個で、%d 個を判定しました(Ignored の %d 個は判定していません)",
		rep.Since, rep.Total, len(rep.Results), len(rep.Results)-n, n)
}

// scoreLine returns the line with the number of mutants per status and the score. CompileError and
// Ignored (ignored by directives, or left out by --skip-calls) are not part of the score. Ignored
// is omitted if there are none.
func scoreLine(rep *runner.Report) string {
	killed, survived := rep.Count(runner.Killed), rep.Count(runner.Survived)
	timeout, noCov := rep.Count(runner.Timeout), rep.Count(runner.NoCoverage)
	compileErr, ignored := rep.Count(runner.CompileError), rep.Count(runner.Ignored)
	score, _, scored := rep.Score()
	if ignored > 0 {
		return fmt.Sprintf("ミュータント %d 個: Killed %d、Survived %d、Timeout %d、NoCoverage %d、CompileError %d、Ignored %d、スコア %.1f%%(CompileError と Ignored を除く %d 個に対して)",
			scored+compileErr+ignored, killed, survived, timeout, noCov, compileErr, ignored, score, scored)
	}
	return fmt.Sprintf("ミュータント %d 個: Killed %d、Survived %d、Timeout %d、NoCoverage %d、CompileError %d、スコア %.1f%%(CompileError を除く %d 個に対して)",
		scored+compileErr, killed, survived, timeout, noCov, compileErr, score, scored)
}

// statsLine returns the line with the number of builds and runs.
func statsLine(rep *runner.Report) string {
	line := fmt.Sprintf("ビルド %d 回(カバレッジ用 %d 回)、ミュータントを有効にした実行 %d 回、前回の結果を使ったミュータント %d 個",
		rep.Builds, rep.CoverBuilds, rep.TestRuns, rep.Reused)
	if rep.RecordRuns > 0 {
		line += fmt.Sprintf("、感染の記録 %d 回", rep.RecordRuns)
		if rep.RecordSkips > 0 {
			line += fmt.Sprintf("(map の順を変えた回を %d 回省いた)", rep.RecordSkips)
		}
	}
	if rep.AloneChecks > 0 {
		line += fmt.Sprintf("、単独の確かめ %d 回", rep.AloneChecks)
	}
	return line
}

// textPath makes name relative to dir and uses / as the separator. If it is outside dir, it starts
// with ../.
func textPath(dir, name string) string {
	if rel, err := filepath.Rel(dir, name); err == nil {
		name = rel
	}
	return filepath.ToSlash(name)
}
