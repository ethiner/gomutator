package runner

import (
	"slices"
	"strings"
	"testing"
	"time"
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
// test. The warning is given in the stage 1 run after that too, but not once the mutants are
// evaluated again.
func TestRunCoverRetryWarningStage2(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].coverFlaky = true // TestB
	c := newFakeEnv(t, infModule, world)
	want := coverRetryWarning("example.com/inf", "TestB")
	if rep, _ := c.run(); !slices.Equal(rep.Warnings, []string{want}) {
		t.Fatalf("first run: Warnings = %q, want [%q]", rep.Warnings, want)
	}
	// Second run: TestB passes its measurement on the first try. Only Neg in the file changes, so
	// this is stage 2, and the verdicts of Pos are reused.
	c.f.test("example.com/inf", "TestB").coverFlaky = false
	c.edit("inf.go", "func Neg(x int) bool { return x < 0 }", "func Neg(x int) bool { return 0 > x }")
	rep, got := c.run()
	if r := byName(got)["Pos >→<"]; !r.Reused {
		t.Fatalf("second run: Pos >→< was not reused (this is not stage 2)")
	}
	if !slices.Equal(rep.Warnings, []string{want}) {
		t.Errorf("second run (reused in stage 2): Warnings = %q, want [%q]", rep.Warnings, want)
	}
	if rep, _ := c.run(); !slices.Equal(rep.Warnings, []string{want}) {
		t.Errorf("third run (stage 1): Warnings = %q, want [%q]", rep.Warnings, want)
	}
	// Fourth run: change Pos so that it is evaluated again (TestB passes on the first try). No
	// warning is given.
	c.edit("inf.go", "func Pos(x int) bool { return x > 0 }", "func Pos(x int) bool { return x > 0 && x < 1000 }")
	if rep, _ := c.run(); len(rep.Warnings) != 0 {
		t.Errorf("fourth run (evaluated again): Warnings = %q, want none", rep.Warnings)
	}
}

// TestRunCoverRetryWarningPartial checks that after a run that evaluates only some of the mutants
// (partial, because a directive ignores some), the cache keeps the retry warnings of the tests used
// by the entries that were not evaluated. When a directive ignored Pos in the second run, the
// entries of Pos stayed as they were after the first run, but the warnings were overwritten with
// those of the second run (where TestB passed on the first try) and lost. When the directive was
// removed in the third run, stage 2 reused the first run's verdicts of Pos without warning that
// they had been obtained with a flaky test. Warnings for tests used only by entries that were
// evaluated again are not kept.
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
	// Running again with no change reuses everything in stage 1. The warnings are the same as in
	// the second run (the kept warning is given only when stage 2 reuses the verdicts).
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
	// Warnings for tests used only by entries that were evaluated again are not kept. If, after the
	// first run, Neg is ignored with a directive and TestB is changed, Pos is evaluated again with
	// TestB, which passes on the first try, and the only test used by the entries of the ignored
	// Neg is TestC. (Changing Pos instead would change the Key of its mutants and leave the
	// previous entries under the old Keys, so the test is changed.) The run that removes the
	// directive and reuses the entries of Pos and Neg in stage 2 does not give the warning about
	// TestB (it would if all previous warnings were kept).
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
	c.edit("inf.go", "//gomutator:ignore all test\n", "")
	rep, got = c.run()
	if r := byName(got)["Neg <→>"]; !r.Reused {
		t.Fatalf("run after removing the directive: Neg <→> was not reused")
	}
	if len(rep.Warnings) != 0 {
		t.Errorf("run after removing the directive (all reused verdicts were obtained with tests that are not flaky): Warnings = %q, want none", rep.Warnings)
	}
}
