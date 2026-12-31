package report

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ethiner/gomutator/internal/mutators"
	"github.com/ethiner/gomutator/internal/runner"
)

// Text writes the results as text. dir is the base for making file names relative.
func Text(w io.Writer, dir string, rep *runner.Report) { writeText(w, dir, rep, false) }

// TextSurvivors is Text, but it lists only the undetected mutants (Survived and NoCoverage). The lines
// with the counts and the score are about all mutants, as in Text.
func TextSurvivors(w io.Writer, dir string, rep *runner.Report) { writeText(w, dir, rep, true) }

func writeText(w io.Writer, dir string, rep *runner.Report, survivorsOnly bool) {
	if narrowed(rep) {
		if len(rep.Results) == 0 {
			fmt.Fprintln(w, noneLine(rep))
			// Print the excluded count even if the changes are only in files excluded by
			// --exclude-files, so that the user can notice when a pattern that is too broad
			// excludes the whole change.
			silencedLines(w, rep)
			return
		}
		fmt.Fprintln(w, selectedLine(rep))
	}
	for _, r := range rep.Results {
		if survivorsOnly && r.Status != runner.Survived && r.Status != runner.NoCoverage {
			continue
		}
		tests := ""
		note := verdictNote(&r)
		if r.Status == runner.Killed && r.KilledBy != "" {
			note = "killed by " + cmp.Or(r.KilledBySub, r.KilledBy)
		}
		if note != "" {
			note = "; " + note
		}
		switch {
		case r.AllTests:
			tests = " (all tests" + note + ")"
		case len(r.Tests) > 0:
			tests = fmt.Sprintf(" (tests: %d%s)", len(r.Tests), note)
		case r.Status == runner.CompileError:
			tests = fmt.Sprintf(" (%s)", r.Reason)
		case r.Status == runner.Ignored && r.SkippedCall != "":
			tests = fmt.Sprintf(" (--skip-calls: %s)", r.SkippedCall)
		case r.Status == runner.Ignored:
			tests = fmt.Sprintf(" (directive: %s)", r.Reason)
		case r.Status == runner.Pending && r.PendingReason == runner.SampledOut:
			tests = " (left out by --mutants-per-line)"
		case r.Status == runner.Pending && r.PendingReason == runner.OutOfTime:
			tests = " (--time-budget reached)"
		}
		if r.Reused {
			tests += " [reused]"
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
	if line := undetectableLine(rep); line != "" {
		fmt.Fprintln(w, line)
	}
	silencedLines(w, rep)
}

// verdictNote says in a few words why a mutant is Survived although not all covering tests were run, or
// that a launch was stopped as Timeout before its time limit. It is empty for all other mutants.
func verdictNote(r *runner.MutantResult) string {
	switch {
	case r.Undetectable():
		return "equivalent, not run"
	case r.Uninfected:
		return "value unchanged while recording"
	case r.Narrowed && r.Status == runner.Survived:
		return "only infected and fast tests were run"
	case r.HitLimit && r.Status == runner.Timeout:
		return "hit limit"
	}
	return ""
}

// silencedLines writes the lines with the number of items left out by the user's settings
// (--time-budget, --mutants-per-line, --skip-calls, and --exclude-files). They come at the end of text and
// github so that the user notices what is left out.
func silencedLines(w io.Writer, rep *runner.Report) {
	for _, line := range []string{outOfTimeLine(rep), sampledOutLine(rep), skippedCallsLine(rep), excludedFilesLine(rep)} {
		if line != "" {
			fmt.Fprintln(w, line)
		}
	}
}

// outOfTimeLine returns one line with the number of mutants that were not evaluated because the time of
// --time-budget was up, or an empty string if there are none.
func outOfTimeLine(rep *runner.Report) string {
	n := rep.CountPending(runner.OutOfTime)
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("Not evaluated because the --time-budget of %s was reached: %d (Pending, not part of the score)", rep.TimeBudget, n)
}

// sampledOutLine returns one line with the number of mutants left out by --mutants-per-line, or an empty
// string if there are none.
func sampledOutLine(rep *runner.Report) string {
	n := rep.CountPending(runner.SampledOut)
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("Left out by --mutants-per-line %d: %d (Pending, not evaluated and not part of the score)", rep.MutantsPerLine, n)
}

// excludedFilesLine returns one line with the number of files and mutants excluded by
// --exclude-files, or an empty string if there are none. Excluded mutants do not appear in the
// results, so this line is the only place where a pattern that is too broad (such as internal/)
// shows up.
func excludedFilesLine(rep *runner.Report) string {
	if rep.ExcludedMutants == 0 {
		return ""
	}
	return fmt.Sprintf("Files excluded by --exclude-files: %d (mutants: %d; neither evaluated nor reported)", rep.ExcludedFiles, rep.ExcludedMutants)
}

// skippedCallsLine returns one line with the number of statements that --skip-calls left out of
// STMT (Ignored), or an empty string if there are none. They are left out by default, so text and
// github print the line to make this noticeable (in json, each one is visible as Ignored).
func skippedCallsLine(rep *runner.Report) string {
	n := skippedCalls(rep)
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("Ignored by --skip-calls: %d (statements that only make a call such as logging, not evaluated by STMT; use --skip-calls none to evaluate them)", n)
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

// toEvaluate reports whether r, a result of a dry run, is a mutant that a real run would evaluate.
func toEvaluate(r *runner.MutantResult) bool {
	return r.Status == runner.Pending && r.PendingReason == runner.NotEvaluated
}

// dryRunLine returns one line with the number of mutants to evaluate in a dry run (toEvaluate), counted
// per mutator.
func dryRunLine(rep *runner.Report) string {
	counts := map[string]int{}
	for _, r := range rep.Results {
		if toEvaluate(&r) {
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
			parts = append(parts, fmt.Sprintf("directives %d", n-calls))
		}
		if calls := skippedCalls(rep); calls > 0 {
			parts = append(parts, fmt.Sprintf("--skip-calls %d", calls))
		}
		ignored = fmt.Sprintf("; also ignored: %d (%s)", n, strings.Join(parts, ", "))
	}
	return fmt.Sprintf("dry-run: mutants to evaluate: %d (%s)%s. Nothing was built or tested",
		rep.CountPending(runner.NotEvaluated), strings.Join(parts, ", "), ignored)
}

// dryRunPackages lists the number of mutants to evaluate in a dry run, one package per line in path
// order.
func dryRunPackages(rep *runner.Report) string {
	counts := map[string]int{}
	for _, r := range rep.Results {
		if toEvaluate(&r) {
			counts[r.PkgPath]++
		}
	}
	var b strings.Builder
	for _, pkg := range slices.Sorted(maps.Keys(counts)) {
		fmt.Fprintf(&b, "  %s: %d\n", pkg, counts[pkg])
	}
	return b.String()
}

// uninfectedLine returns one line with the number of Survived mutants for which no test changed the
// value (no test infected them), or an empty string if there are none.
func uninfectedLine(rep *runner.Report) string {
	n := 0
	for _, r := range rep.Results {
		if r.Uninfected && !r.Undetectable() {
			n++
		}
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("Survived: %d, of which %d are covered by tests but had no test change the value at the mutation site in the recording runs (slow tests were not run; fast tests were run and passed). %s",
		rep.Count(runner.Survived), n, uninfectedHint)
}

// undetectableLine returns one line with the number of Survived mutants that were not run because no
// test can detect them, or an empty string if there are none.
func undetectableLine(rep *runner.Report) string {
	n := 0
	for _, r := range rep.Results {
		if r.Undetectable() {
			n++
		}
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("Survived: %d, of which %d were not run. %s", rep.Count(runner.Survived), n, undetectableHint)
}

// narrowed reports whether --since or --only narrowed the mutants of the run.
func narrowed(rep *runner.Report) bool { return rep.Since != "" || len(rep.Only) > 0 }

// narrowing returns the flags that narrowed the mutants of the run (narrowed), and what is true of
// the mutants that they leave (to follow a number of mutants). It leaves out the keys of --only,
// which would make the line long and mean nothing to a reader.
func narrowing(rep *runner.Report) (flags, what string) {
	const keys = "match the given keys"
	if rep.Since == "" {
		return "--only", keys
	}
	flags, what = "--since "+rep.Since, "overlap the changes"
	if rep.IncludeTestChanges {
		flags, what = flags+" --include-test-changes", what+" or are (or were) covered by a changed test"
	}
	switch {
	case len(rep.Only) == 0:
		return flags, what
	case rep.IncludeTestChanges:
		return flags + " --only", keys + " and " + what
	}
	return flags + " --only", what + " and " + keys
}

// noneLine returns the line for when --since leaves no mutants to evaluate.
func noneLine(rep *runner.Report) string {
	flags, what := narrowing(rep)
	return fmt.Sprintf("%s: none of the %d mutants %s", flags, rep.Total, what)
}

// selectedLine returns the line with the number of mutants evaluated with --since and --only, which
// excludes the Ignored and the Pending ones. A dry run evaluates nothing, so it only gives the number
// that the flags leave.
func selectedLine(rep *runner.Report) string {
	flags, what := narrowing(rep)
	if rep.DryRun {
		return fmt.Sprintf("%s: of %d mutants, %d %s", flags, rep.Total, len(rep.Results), what)
	}
	n := 0
	var not []string
	for _, st := range []runner.Status{runner.Ignored, runner.Pending} {
		if c := rep.Count(st); c > 0 {
			n += c
			not = append(not, fmt.Sprintf("%d %s", c, st))
		}
	}
	if n == 0 {
		return fmt.Sprintf("%s: of %d mutants, evaluated the %d that %s", flags, rep.Total, len(rep.Results), what)
	}
	// The wording avoids one "of" inside another.
	return fmt.Sprintf("%s: of %d mutants, %d %s and %d were evaluated (%s were not)",
		flags, rep.Total, len(rep.Results), what, len(rep.Results)-n, strings.Join(not, " and "))
}

// scoreLine returns the line with the number of mutants per status and the score. CompileError,
// Ignored (ignored by directives, or left out by --skip-calls), and Pending (not evaluated) are not
// part of the score. Ignored and Pending are omitted if there are none. If there are Pending ones, the
// line says that the score is provisional, because they can change it.
func scoreLine(rep *runner.Report) string {
	killed, survived := rep.Count(runner.Killed), rep.Count(runner.Survived)
	timeout, noCov := rep.Count(runner.Timeout), rep.Count(runner.NoCoverage)
	compileErr, ignored, pending := rep.Count(runner.CompileError), rep.Count(runner.Ignored), rep.Count(runner.Pending)
	score, _, scored := rep.Score()
	counts, excluding := "", "CompileError"
	switch {
	case ignored > 0 && pending > 0:
		counts, excluding = fmt.Sprintf(", Ignored %d, Pending %d", ignored, pending), "CompileError, Ignored, and Pending"
	case ignored > 0:
		counts, excluding = fmt.Sprintf(", Ignored %d", ignored), "CompileError and Ignored"
	case pending > 0:
		counts, excluding = fmt.Sprintf(", Pending %d", pending), "CompileError and Pending"
	}
	total, provisional := scored+compileErr+ignored+pending, ""
	if pending > 0 {
		mutants, are := "mutants", "are"
		if total == 1 {
			mutants = "mutant"
		}
		if pending == 1 {
			are = "is"
		}
		provisional = fmt.Sprintf(" (provisional: %s of %s %s %s pending)", thousands(pending), thousands(total), mutants, are)
	}
	return fmt.Sprintf("Mutants: %d (Killed %d, Survived %d, Timeout %d, NoCoverage %d, CompileError %d%s). Score: %.1f%% of %d (excluding %s)%s",
		total, killed, survived, timeout, noCov, compileErr, counts, score, scored, excluding, provisional)
}

// thousands returns n, which must not be negative, with commas between groups of three digits.
func thousands(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// statsLine returns the line with the number of builds and runs.
func statsLine(rep *runner.Report) string {
	line := fmt.Sprintf("Builds: %d (for coverage: %d), runs with a mutant active: %d, mutants reused from previous results: %d",
		rep.Builds, rep.CoverBuilds, rep.TestRuns, rep.Reused)
	if rep.RecordRuns > 0 {
		line += fmt.Sprintf(", infection recording runs: %d", rep.RecordRuns)
		if rep.RecordSkips > 0 {
			line += fmt.Sprintf(" (runs with varied map order skipped: %d)", rep.RecordSkips)
		}
	}
	if rep.AloneChecks > 0 {
		line += fmt.Sprintf(", alone checks: %d", rep.AloneChecks)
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
