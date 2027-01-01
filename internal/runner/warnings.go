package runner

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ethiner/gomutator/internal/instrument"
)

// togetherNote says in warnings what is done for a test that fails when run alone.
const togetherNote = "may depend on other tests, so a mutant they cover that survives the other tests is also evaluated by running all tests of this package together once in one process (Killed can then mean that a test fails only when all of them run)"

// oftenFailsNote says in warnings what a test that has failed once can do to verdicts.
const oftenFailsNote = "a failure with a mutant active only counts if it happens twice, but if the test often fails even when run alone, mutants may become Killed regardless of the mutation"

// itemized returns a warning of several lines: heading, and then each of items, such as a test or a mutant, in an
// indented line of its own. It is a single string, also in the cache, and whoever prints it keeps the lines together.
func itemized(heading string, items []string) string {
	return heading + ":\n  " + strings.Join(items, "\n  ")
}

// maxListed is the maximum number of mutants that a warning names.
const maxListed = 5

// listed returns the texts of the first maxListed of the mutants rs, and if there are others, a last one that says
// how many.
func listed(rs []MutantResult, text func(r MutantResult) string) []string {
	var out []string
	for _, r := range rs[:min(len(rs), maxListed)] {
		out = append(out, fmt.Sprintf("%s:%d:%d %s %s → %s %s",
			filepath.Base(r.Pos.Filename), r.Pos.Line, r.Pos.Column, r.Mutator, r.Original, r.Replacement, text(r)))
	}
	if n := len(rs) - len(out); n > 0 {
		out = append(out, fmt.Sprintf("and %d more", n))
	}
	return out
}

// isolatedFailureWarning is the warning for when the test source pkgPath has tests that failed when
// run alone in the coverage measurement and failed again in the retry after it
// (coverage.Map.Failed).
func isolatedFailureWarning(pkgPath string, tests []string) string {
	return itemized(fmt.Sprintf("%s: tests that fail when run alone. They %s", pkgPath, togetherNote), tests)
}

// coverRetryWarning is the notice for when the test test of the test source pkgPath failed when run
// alone in the coverage measurement but passed when run alone once more after it
// (coverage.Map.Retried), so that it is not treated as a test that fails alone. The retry is there
// for tests that flake under the load of the parallel measurement, but a test that often fails alone
// may cause Killed regardless of the mutation, so the notice names the test (like recheckWarning).
// It is created at the time of the measurement, so it does not say how the test was used for
// evaluation (alone, together for some other reason, or not at all because the test source was
// dropped), in order not to contradict other warnings. It contains nothing that changes from run to
// run (output or times), because it is kept in the cache and printed again in stage 1.
func coverRetryWarning(pkgPath, test string) string {
	return fmt.Sprintf("%s: test %s failed when run alone during coverage measurement, but passed when run alone once more afterwards, so it is not treated as a test that fails alone (%s)",
		pkgPath, test, oftenFailsNote)
}

// aloneFailureWarning is the warning for when the test test of the test source pkgPath failed both
// while recording infection and in the alone check with no mutant active (it passed alone in the
// coverage measurement but is unstable when run alone). It is handled like a test that fails alone.
// With noInf (--no-infection) nothing is recorded, so only the alone check is mentioned. There is
// one warning per test so that the warning about a test appears only once across the batches of
// different packages.
func aloneFailureWarning(pkgPath, test string, noInf bool) string {
	how := "both while recording infection and when run alone with no mutant active"
	if noInf {
		how = "when run alone with no mutant active"
	}
	return fmt.Sprintf("%s: test %s failed %s. Such tests %s", pkgPath, test, how, togetherNote)
}

// recheckWarning is the notice for when the test test of the test source pkgPath failed in the
// record mode but passed the alone check with no mutant active, and was therefore run alone and
// used for evaluation (this is fine if the test fails only in the record mode, but a test that often
// fails alone may cause Killed regardless of the mutation, so the notice names the test).
func recheckWarning(pkgPath, test string) string {
	return fmt.Sprintf("%s: test %s failed in infection record mode, but passed when run alone with no mutant active, so it was run alone to evaluate mutants (%s)",
		pkgPath, test, oftenFailsNote)
}

// baselineFailureWarning is the warning for when the baseline run of all tests of the test source
// pkgPath failed, so that its tests that fail when run alone are not used to evaluate other
// packages. failed is the name of the first top-level test that failed, or empty if unknown. It
// contains nothing that changes from run to run (output or times), because it is kept in the cache
// and the same warning must appear only once.
func baselineFailureWarning(pkgPath, failed string) string {
	detail := ""
	if failed != "" {
		detail = " (first failing test: " + failed + ")"
	}
	return fmt.Sprintf("%s: the tests fail with no mutant active%s. Those that fail when run alone are not used to evaluate mutants of other packages",
		pkgPath, detail)
}

// coverFailureWarning is the warning for when the coverage build of the test source pkgPath or the
// listing of its tests (stage) failed, so that it is not used to evaluate other packages. It
// contains nothing that changes from run to run (the output of go), for the same reason as
// baselineFailureWarning.
func coverFailureWarning(pkgPath, stage string) string {
	return fmt.Sprintf("%s: could not measure the coverage of the tests (%s failed). They are not used to evaluate mutants of other packages",
		pkgPath, stage)
}

// saveWarning is the warning for when results could not be saved in the cache directory dir because of
// err. A run tries to save them again with the next package, so the warning leaves open what is lost in
// the end. It does not contain the names of the files in err, which differ each time, so that the same
// problem gives only one warning per run.
func saveWarning(dir string, err error) string {
	var pathErr *fs.PathError
	var linkErr *os.LinkError
	switch {
	case errors.As(err, &pathErr):
		err = pathErr.Err
	case errors.As(err, &linkErr):
		err = linkErr.Err
	}
	return fmt.Sprintf("could not save results to the cache in %s, so the next run may have to evaluate these mutants again: %v", dir, err)
}

// noticeWarnings turns the notices about directives (instrument.Notice) into warnings that start
// with the path relative to dir and the line.
func noticeWarnings(dir string, notices []instrument.Notice) []string {
	out := make([]string, len(notices))
	for i, n := range notices {
		name := n.Pos.Filename
		if rel, err := filepath.Rel(dir, name); err == nil {
			name = rel
		}
		out[i] = fmt.Sprintf("%s:%d: %s", filepath.ToSlash(name), n.Pos.Line, n.Msg)
	}
	return out
}

// constrainedWarnings returns the warnings about packages with mutants that have *_test.go files in
// their directory, all of which are excluded under the current build settings (-tags in GOFLAGS,
// GOOS, and so on) (go list returns no test files). Such a package is treated as a package without
// tests, so a missing tag would make it look like untested code.
func constrainedWarnings(pkgs []*instrument.Package, deps depSums, mutants []instrument.Mutant) []string {
	withMutants := map[string]bool{}
	for _, m := range mutants {
		withMutants[m.PkgPath] = true
	}
	var out []string
	for _, p := range pkgs {
		lp, ok := deps.local[p.PkgPath]
		if !ok || !withMutants[p.PkgPath] || len(lp.TestGoFiles)+len(lp.XTestGoFiles) > 0 || !hasTestFiles(p.Dir) {
			continue
		}
		out = append(out, fmt.Sprintf("%s: all test files are excluded by the current build settings (-tags in GOFLAGS, GOOS and so on), so the package is evaluated as one without tests (to use the tagged tests, run with GOFLAGS=-tags=…)", p.PkgPath))
	}
	return out
}

// mapRangeBaselineWarning is the warning for when the baseline run failed only with map ranges
// wrapped and the wrappers were removed. pkg is the package whose wrappers were removed (all
// packages if empty).
func mapRangeBaselineWarning(source, pkg string) string {
	what := pkg + "'s map ranges"
	if pkg == "" {
		what = "the map ranges of any package"
	}
	return fmt.Sprintf("%s: the tests failed with no mutant active when map ranges were wrapped, so the test binary was rebuilt without wrapping %s"+
		" (infection recording runs that vary the map order are then the same as the natural order there)", source, what)
}

// aloneWarnings returns, one per test and in name order, the warnings about the tests of the test
// source s that are used to evaluate batch (indexes into results after dropping) and for which the
// recordings did not show that they pass alone.
//
//   - A test that also failed the alone check: aloneFailureWarning. Not given for a test that was
//     dropped (it would contradict the warning about dropping it), and not for one that failed
//     alone in the coverage measurement already (isolatedFailureWarning names it).
//   - A test that failed in the record mode but passed the alone check and is therefore run alone:
//     recheckWarning. Not given with --no-infection, which does not record.
func aloneWarnings(s *testSource, results []MutantResult, batch []int, noInf bool) []string {
	failed, rechecked := map[string]bool{}, map[string]bool{}
	for _, i := range batch {
		u := results[i].unit(s)
		for _, t := range u.cands {
			if ok, done := s.alone[t]; done && !ok {
				failed[t] = true
			}
		}
		for _, t := range u.pick {
			if !noInf && !s.recordedAlone(t) && s.alone[t] {
				rechecked[t] = true
			}
		}
	}
	var out []string
	for _, t := range slices.Sorted(maps.Keys(failed)) {
		out = append(out, aloneFailureWarning(s.path, t, noInf))
	}
	for _, t := range slices.Sorted(maps.Keys(rechecked)) {
		out = append(out, recheckWarning(s.path, t))
	}
	return out
}

// weakenedWarning is the warning for when the mutants weakened of the package pkgPath are not detected any
// more, although tests that changed since the ref since detected them in an earlier run (selection.weakened). It
// says what is known and not that the change to the tests is the reason, because code that the function of
// the mutant calls may have changed too. It is not kept in the cache, because it is about the difference
// between two runs.
func weakenedWarning(pkgPath, since string, weakened []MutantResult) string {
	return itemized(fmt.Sprintf("%s: the tests changed since %s may have become weaker. Mutants that they detected in an earlier run, with the same code in the mutated functions, but not any more: %d",
		pkgPath, since, len(weakened)), listed(weakened, func(r MutantResult) string { return fmt.Sprintf("(now %s)", r.Status) }))
}

// batchOnlyWarning is the warning about the Survived among results, those of the package pkgPath, with which
// tests failed or exceeded the time limit only in one process with others (MutantResult.batchOnly). It is empty
// if there are none. Each of these failures has happened twice, so the warning does not depend on the load, and
// it is kept in the cache. The lines in it are then those of the run that evaluated the mutants. They can be
// off if only comments or blank lines have changed since, so it names the function and the mutation too.
func batchOnlyWarning(pkgPath string, results []MutantResult) string {
	var only []MutantResult
	for _, r := range results {
		if r.Status == Survived && len(r.batchOnly) > 0 {
			only = append(only, r)
		}
	}
	if len(only) == 0 {
		return ""
	}
	return itemized(fmt.Sprintf("%s: mutants with which tests failed or exceeded the time limit only when several tests ran together in one process, and not when each test ran alone."+
		" They are reported as Survived, but go test, which runs all tests in one process, may detect them: %d", pkgPath, len(only)),
		listed(only, func(r MutantResult) string {
			return fmt.Sprintf("in %s (%s)", r.Scope, strings.Join(r.batchOnly, "; "))
		}))
}

// descOnlyWarning is the warning about those of results, of the package pkgPath, that a test detected in
// descending map order, after it had passed in ascending order (MutantResult.descOnly). It is empty if there are
// none. It says nothing that differs from run to run, and like batchOnlyWarning, it is kept in the cache and names
// the functions.
func descOnlyWarning(pkgPath string, results []MutantResult) string {
	var only []MutantResult
	for _, r := range results {
		if r.Status.detected() && r.descOnly != "" {
			only = append(only, r)
		}
	}
	if len(only) == 0 {
		return ""
	}
	return itemized(fmt.Sprintf("%s: mutants that were detected only with one iteration order of a map: the test passes if the keys come in ascending order, and not if they come in descending order."+
		" go test, where the order is random, may detect them only sometimes: %d", pkgPath, len(only)),
		listed(only, func(r MutantResult) string { return fmt.Sprintf("in %s (%s by %s)", r.Scope, r.Status, r.descOnly) }))
}

// appendNew appends only the warnings that are not in ws yet.
func appendNew(ws []string, add ...string) []string {
	for _, w := range add {
		if !slices.Contains(ws, w) {
			ws = append(ws, w)
		}
	}
	return ws
}

// retriedTests returns the tests of units that passed only the retry in the coverage measurement of
// this run (those named by coverRetryWarning), in the form used in cache.Entry.Retried.
func retriedTests(units []runUnit) []string {
	var out []string
	for _, u := range units {
		for _, t := range u.tests {
			if slices.Contains(u.src.cov.Retried, t) {
				out = append(out, TestID(u.src.path, t))
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// retryWarnings returns the retry warnings (coverRetryWarning) about those tests of units that are in
// retried, the Retried of the entry whose verdict stage 2 reuses. The warning is given again even if
// the test passed at the first attempt this time, because the reused verdict was obtained with the
// flaky test. The tests stay in the entry (MutantResult.retried), so the warning is given for as long
// as the verdict is reused.
func retryWarnings(retried []string, units []runUnit) []string {
	var out []string
	for _, u := range units {
		for _, t := range u.tests {
			if slices.Contains(retried, TestID(u.src.path, t)) {
				out = append(out, coverRetryWarning(u.src.path, t))
			}
		}
	}
	return out
}
