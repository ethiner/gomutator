package runner

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
)

// This file tests edge cases of retrying tests that failed during coverage measurement: the limits
// of retried tests, reused entries, and when the warning is repeated.

// limitsOf returns the limits of the launches that ran mutants of the function fn with the test
// binary of the test source src.
func (f *fakeToolchain) limitsOf(src, fn string) []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []time.Duration
	for _, r := range f.firstRuns() {
		if r.src == src && strings.HasPrefix(r.name, fn+" ") {
			out = append(out, r.limit)
		}
	}
	return out
}

// expectRetried checks that the saved entry of every mutant in results names exactly the retried tests
// that want has for its function (none if it has nothing for it).
func (c *fakeEnv) expectRetried(step string, results map[string]MutantResult, want map[string][]string) {
	c.t.Helper()
	saved, seen := c.saved(), map[string]bool{}
	for k, r := range results {
		fn, _, _ := strings.Cut(mutantName(r.Mutant), " ")
		seen[fn] = true
		if got := saved[r.PkgPath].Mutants[k].Retried; !slices.Equal(got, want[fn]) {
			c.t.Errorf("%s: the entry of %s has Retried %q, want %q", step, mutantName(r.Mutant), got, want[fn])
		}
	}
	for fn := range want {
		if !seen[fn] {
			c.t.Errorf("%s: no mutant of %s", step, fn)
		}
	}
}

// TestRunCoverRetryLimitQuickFail checks that the limit leaves room for load even for a test that
// failed quickly during measurement (the failed pass was short). The retry runs without load (one
// test at a time), so its time is multiplied by the parallelism of the measurement. If only the
// longer of the two passes were used, a test that failed in 0.1s and took 3s in the retry would
// count as 3s, and its limit would have less room than those of tests measured under load (false
// Timeouts, silently inflating the score).
func TestRunCoverRetryLimitQuickFail(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][0].took = 2 * time.Second // TestA
	world["example.com/inf"][1].took = 3 * time.Second // retry of TestB
	world["example.com/inf"][1].coverFlaky, world["example.com/inf"][1].coverFlakyTook = true, 100*time.Millisecond
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	cfg := c.config()
	cfg.Parallel = 2
	c.runConfig(cfg)
	// The limit of launches of TestB is 3×(3s×2) + 5s (the time of the retry multiplied by the
	// parallelism, 2), and that of TestA is 3×2s + 5s.
	want := map[string]time.Duration{"TestB": 3*(6*time.Second) + 5*time.Second, "TestA": 3*(2*time.Second) + 5*time.Second}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	n := 0
	for _, r := range c.f.runs {
		if r.src != "example.com/inf" || !strings.HasPrefix(r.name, "Pos ") {
			continue
		}
		n++
		if r.limit != want[r.tests] {
			t.Errorf("%s(%s): limit %v, want %v", r.name, r.tests, r.limit, want[r.tests])
		}
	}
	if n == 0 {
		t.Fatal("no mutant of Pos was run")
	}
}

// TestRunCoverRetryLimitCross checks that the time of a retried test includes room for load in the
// other test sources of --cross-package too (not own; there too, the limit of a launch comes from
// the time of the one test it runs). TestZero of e2e fails after 0.1s during measurement and takes 3s
// in the retry.
// Pos >→>= of b survives a.TestSign and is evaluated with e2e.
func TestRunCoverRetryLimitCross(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	z := c.f.test("example.com/cross/e2e", "TestZero")
	z.took, z.coverFlaky, z.coverFlakyTook = 3*time.Second, true, 100*time.Millisecond
	cfg := c.config("./...")
	cfg.Mutators, cfg.CrossPackage, cfg.Parallel = nil, true, 2
	rep, _ := c.runConfig(cfg)
	checkCross(t, "e2e failed quickly during measurement", rep, crossAll)
	// The limit of launches of TestZero is 3 times 6s (the 3s of the retry multiplied by the
	// parallelism, 2), plus 5s.
	want := 3*(6*time.Second) + 5*time.Second
	limits := c.f.limitsOf("example.com/cross/e2e", "Pos")
	if len(limits) == 0 {
		t.Fatal("e2e ran no mutant of Pos")
	}
	for _, l := range limits {
		if l != want {
			t.Errorf("limit of Pos in e2e: %v, want %v", l, want)
		}
	}
}

// TestRunCoverRetryWarningStage2 checks that when the next run reuses in stage 2 a verdict obtained
// with a test that passed the retry, the retry warning is repeated even if the test passed its
// measurement on the first try in that run, because the reused verdict was obtained with the flaky
// test. The warning is given for as long as the verdict is reused, whichever stages the runs
// alternate between, but not once the mutants are evaluated again. Only the entries of the mutants
// that the test covers name it.
func TestRunCoverRetryWarningStage2(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].coverFlaky = true // TestB
	c := newFakeEnv(t, infModule, world)
	want := coverRetryWarning("example.com/inf", "TestB")
	retried := map[string][]string{"Pos": {"example.com/inf.TestB"}}
	rep, got := c.run()
	if !slices.Equal(rep.Warnings, []string{want}) {
		t.Fatalf("first run: Warnings = %q, want [%q]", rep.Warnings, want)
	}
	c.expectRetried("first run", got, retried)
	// Nothing changes, so this is stage 1, and the entries are saved again as they were.
	c.f.test("example.com/inf", "TestB").coverFlaky = false
	rep, got = c.run()
	if rep.CoverBuilds != 0 || !slices.Equal(rep.Warnings, []string{want}) {
		t.Errorf("run without a change (stage 1): %d coverage builds, Warnings = %q, want 0, [%q]", rep.CoverBuilds, rep.Warnings, want)
	}
	c.expectRetried("run without a change (stage 1)", got, retried)
	// Second run: TestB passes its measurement on the first try. Only Neg in the file changes, so
	// this is stage 2, and the verdicts of Pos are reused.
	c.edit("inf.go", "func Neg(x int) bool { return x < 0 }", "func Neg(x int) bool { return 0 > x }")
	rep, got = c.run()
	if r := byName(got)["Pos >→<"]; !r.Reused {
		t.Fatalf("second run: Pos >→< was not reused (this is not stage 2)")
	}
	if !slices.Equal(rep.Warnings, []string{want}) {
		t.Errorf("second run (reused in stage 2): Warnings = %q, want [%q]", rep.Warnings, want)
	}
	c.expectRetried("second run (reused in stage 2)", got, retried)
	// Neg changes once more: the verdicts of Pos are reused in stage 2 from a run that had already
	// reused them.
	c.edit("inf.go", "return 0 > x", "return !(x >= 0)")
	rep, got = c.run()
	if r := byName(got)["Pos >→<"]; !r.Reused || !slices.Equal(rep.Warnings, []string{want}) {
		t.Errorf("reused in stage 2 again: Pos >→< reused %v, Warnings = %q, want true, [%q]", r.Reused, rep.Warnings, want)
	}
	c.expectRetried("reused in stage 2 again", got, retried)
	if rep, _ := c.run(); !slices.Equal(rep.Warnings, []string{want}) {
		t.Errorf("third run (stage 1): Warnings = %q, want [%q]", rep.Warnings, want)
	}
	// Fourth run: change Pos so that it is evaluated again (TestB passes on the first try). No
	// warning is given.
	c.edit("inf.go", "func Pos(x int) bool { return x > 0 }", "func Pos(x int) bool { return x > 0 && x < 1000 }")
	rep, got = c.run()
	if len(rep.Warnings) != 0 {
		t.Errorf("fourth run (evaluated again): Warnings = %q, want none", rep.Warnings)
	}
	c.expectRetried("fourth run (evaluated again)", got, nil)
}

// TestRunCoverRetryWarningOtherRun checks that a reused verdict does not take on a test that was
// retried only in the measurement of the run that reused it. That run gives the warning, like any run
// that measures, and so does stage 1 after it, but the verdict was obtained without the retry, so
// stage 2 does not give the warning later.
func TestRunCoverRetryWarningOtherRun(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, infModule, infWorld())
	if rep, _ := c.run(); len(rep.Warnings) != 0 {
		t.Fatalf("first run: Warnings = %q, want none", rep.Warnings)
	}
	c.f.test("example.com/inf", "TestB").coverFlaky = true
	c.edit("inf.go", "return x < 0", "return 0 > x")
	want := []string{coverRetryWarning("example.com/inf", "TestB")}
	rep, got := c.run()
	if r := byName(got)["Pos >→<"]; !r.Reused || !slices.Equal(rep.Warnings, want) {
		t.Errorf("run in which TestB was retried: Pos >→< reused %v, Warnings = %q, want true, %q", r.Reused, rep.Warnings, want)
	}
	c.expectRetried("run in which TestB was retried", got, nil)
	if rep, _ := c.run(); !slices.Equal(rep.Warnings, want) {
		t.Errorf("run without a change (stage 1): Warnings = %q, want %q", rep.Warnings, want)
	}
	c.f.test("example.com/inf", "TestB").coverFlaky = false
	c.edit("inf.go", "return 0 > x", "return !(x >= 0)")
	rep, got = c.run()
	if r := byName(got)["Pos >→<"]; !r.Reused || len(rep.Warnings) != 0 {
		t.Errorf("run in which no test was retried: Pos >→< reused %v, Warnings = %q, want true, none", r.Reused, rep.Warnings)
	}
}

// TestRunCoverRetryWarningUncovered checks that stage 2 gives the warning about a retried test only
// while the test covers the mutant, but that the entry goes on naming it. TestA, which was retried,
// does not kill the mutants of Pos (TestB does), so they are reused whether or not it covers them.
func TestRunCoverRetryWarningUncovered(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, infModule, infWorld())
	a := c.f.test("example.com/inf", "TestA")
	a.coverFlaky = true
	want := coverRetryWarning("example.com/inf", "TestA")
	if rep, _ := c.run(); !slices.Equal(rep.Warnings, []string{want}) {
		t.Fatalf("first run: Warnings = %q, want [%q]", rep.Warnings, want)
	}
	a.coverFlaky = false
	covers := a.covers
	for _, tt := range []struct {
		step, old, new string
		covers         []string
		want           []string
	}{
		{"TestA does not cover Pos", "return x < 0", "return 0 > x", nil, nil},
		{"TestA covers Pos again", "return 0 > x", "return !(x >= 0)", covers, []string{want}},
	} {
		a.covers = tt.covers
		c.edit("inf.go", tt.old, tt.new)
		rep, got := c.run()
		if r := byName(got)["Pos >→<"]; !r.Reused || !slices.Equal(rep.Warnings, tt.want) {
			t.Errorf("%s: Pos >→< reused %v, Warnings = %q, want true, %q", tt.step, r.Reused, rep.Warnings, tt.want)
		}
		c.expectRetried(tt.step, got, map[string][]string{"Pos": {"example.com/inf.TestA"}})
	}
}

// TestRunCoverRetryWarningStage2Cross checks that with --cross-package, the entries name a retried
// test with its package path, both in the package of the test and in another one, and that stage 2
// gives the warning again once.
func TestRunCoverRetryWarningStage2Cross(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	// TestSign kills all mutants of Pos. Otherwise TestZero of e2e would kill one, which would be
	// evaluated again in the second run, because b is part of the contents of the tests of e2e.
	sign := c.f.test("example.com/cross/a", "TestSign")
	sign.coverFlaky, sign.survive = true, nil
	cfg := c.config("./...")
	cfg.Mutators, cfg.CrossPackage = nil, true
	want := []string{coverRetryWarning("example.com/cross/a", "TestSign")}
	retried := map[string][]string{"Sign": {"example.com/cross/a.TestSign"}, "Pos": {"example.com/cross/a.TestSign"}}
	rep, got := c.runConfig(cfg)
	if !slices.Equal(rep.Warnings, want) {
		t.Fatalf("first run: Warnings = %q, want %q", rep.Warnings, want)
	}
	c.expectRetried("first run", got, retried)
	sign.coverFlaky = false
	c.edit("b/b.go", "return x + 1", "return 1 + x")
	rep, got = c.runConfig(cfg)
	if r := byName(got)["Pos >→<"]; !r.Reused || !slices.Equal(rep.Warnings, want) {
		t.Errorf("second run (stage 2): Pos >→< reused %v, Warnings = %q, want true, %q", r.Reused, rep.Warnings, want)
	}
	c.expectRetried("second run (stage 2)", got, retried)
}

// TestRetriedTests checks that the retried tests of a mutant are sorted, whatever the order of its
// test sources, that they leave out tests that do not belong to its units, and that the warnings about
// them are only about tests of its units.
func TestRetriedTests(t *testing.T) {
	unit := func(path string, retried []string, tests ...string) runUnit {
		return runUnit{src: &testSource{path: path, cov: &coverage.Map{Retried: retried}}, tests: tests}
	}
	units := []runUnit{
		unit("z", []string{"TestA", "TestB", "TestOther"}, "TestB", "TestA", "TestC"),
		unit("a", []string{"TestC"}, "TestB", "TestC"),
	}
	want := []string{"a.TestC", "z.TestA", "z.TestB"}
	if got := retriedTests(units); !slices.Equal(got, want) {
		t.Errorf("retriedTests = %q, want %q", got, want)
	}
	if got := retriedTests([]runUnit{unit("z", []string{"TestOther"}, "TestA")}); got != nil {
		t.Errorf("retriedTests without a retried test = %q, want nil", got)
	}
	warnings := []string{coverRetryWarning("z", "TestA"), coverRetryWarning("a", "TestC")}
	if got := retryWarnings([]string{"a.TestC", "z.TestA", "z.TestGone"}, units); !slices.Equal(got, warnings) {
		t.Errorf("retryWarnings = %q, want %q", got, warnings)
	}
}

// TestRunCoverRetryWarningPartial checks that after a run that evaluates only some of the mutants
// (partial, because a directive ignores some), the entries that were not evaluated still name the
// tests that were retried for them, and that the entries of the evaluated mutants do not. When a directive ignored Pos in the second run, the
// entries of Pos stayed as they were after the first run, but the warnings were overwritten with
// those of the second run (where TestB passed on the first try) and lost. When the directive was
// removed in the third run, stage 2 reused the first run's verdicts of Pos without warning that
// they had been obtained with a flaky test. Tests that were retried only for entries that were
// evaluated again are forgotten.
func TestRunCoverRetryWarningPartial(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].coverFlaky = true // TestB
	c := newFakeEnv(t, infModule, world)
	want := coverRetryWarning("example.com/inf", "TestB")
	if rep, _ := c.run(); !slices.Equal(rep.Warnings, []string{want}) {
		t.Fatalf("first run: Warnings = %q, want [%q]", rep.Warnings, want)
	}
	// Second run: TestB passes its measurement on the first try. Ignore Pos with a directive, and
	// change Neg so that it is evaluated.
	c.f.test("example.com/inf", "TestB").coverFlaky = false
	c.edit("inf.go", "func Pos(x int) bool { return x > 0 }", "//gomutator:ignore all test\nfunc Pos(x int) bool { return x > 0 }")
	c.edit("inf.go", "func Neg(x int) bool { return x < 0 }", "func Neg(x int) bool { return 0 > x }")
	rep, got := c.run()
	if r := byName(got)["Pos >→<"]; r.Status != Ignored {
		t.Fatalf("second run: Pos >→<: %v, want Ignored", r.Status)
	}
	if len(rep.Warnings) != 0 {
		t.Errorf("second run (Pos is not evaluated): Warnings = %q, want none", rep.Warnings)
	}
	c.expectRetried("second run (Pos is not evaluated)", got, map[string][]string{"Pos": {"example.com/inf.TestB"}})
	// Running again with no change reuses everything in stage 1. The warnings are the same as in
	// the second run (the warning about Pos is given only when stage 2 reuses its verdicts).
	if rep, _ := c.run(); len(rep.Warnings) != 0 {
		t.Errorf("run with the same input as the second run (stage 1): Warnings = %q, want none (same as the second run)", rep.Warnings)
	}
	// Third run: remove the directive. Stage 2 reuses the first run's verdicts of Pos, so the
	// warning is repeated.
	c.edit("inf.go", "//gomutator:ignore all test\n", "")
	rep, got = c.run()
	if r := byName(got)["Pos >→<"]; !r.Reused {
		t.Fatalf("third run: Pos >→< was not reused (this is not stage 2)")
	}
	if !slices.Equal(rep.Warnings, []string{want}) {
		t.Errorf("third run (directive removed, reused in stage 2): Warnings = %q, want [%q]", rep.Warnings, want)
	}
	// Tests retried only for entries that were evaluated again are forgotten. If, after the
	// first run, Neg is ignored with a directive and TestB is changed, Pos is evaluated again with
	// TestB, which passes on the first try, and the only test used by the entries of the ignored
	// Neg is TestC. (Changing Pos instead would change the Key of its mutants and leave the
	// previous entries under the old Keys, so the test is changed.) The run that removes the
	// directive and reuses the entries of Pos and Neg in stage 2 does not give the warning about
	// TestB (it would if the retry were remembered for the package and not for each entry).
	world = infWorld()
	world["example.com/inf"][1].coverFlaky = true
	c = newFakeEnv(t, infModule, world)
	c.run()
	c.f.test("example.com/inf", "TestB").coverFlaky = false
	c.edit("inf.go", "func Neg(x int) bool { return x < 0 }", "//gomutator:ignore all test\nfunc Neg(x int) bool { return x < 0 }")
	c.edit("inf_test.go", "func TestB(t *testing.T) {}", "func TestB(t *testing.T) { _ = 1 }")
	rep, got = c.run()
	if r := byName(got)["Pos >→<"]; r.Reused || r.Status != Killed {
		t.Fatalf("run after changing TestB: Pos >→<: %v (reused %v), want Killed, evaluated again", r.Status, r.Reused)
	}
	if len(rep.Warnings) != 0 {
		t.Errorf("run that evaluated Pos again: Warnings = %q, want none", rep.Warnings)
	}
	c.expectRetried("run that evaluated Pos again", got, nil)
	c.edit("inf.go", "//gomutator:ignore all test\n", "")
	rep, got = c.run()
	if r := byName(got)["Neg <→>"]; !r.Reused {
		t.Fatalf("run after removing the directive: Neg <→> was not reused")
	}
	if len(rep.Warnings) != 0 {
		t.Errorf("run after removing the directive (all reused verdicts were obtained with tests that are not flaky): Warnings = %q, want none", rep.Warnings)
	}
}
