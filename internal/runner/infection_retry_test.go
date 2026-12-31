package runner

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// This file tests, with the fake toolchain, how tests that failed during coverage measurement but
// passed the retry after it (coverage.Map.Retried) are handled. The retry itself (Measure running
// the test exactly once more) is verified with the real go command by TestMeasureRetry in
// internal/coverage.

// groupLaunches returns the launches with a mutant active that ran more than a single test (all
// tests, or a set joined with commas).
func (f *fakeToolchain) groupLaunches() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.runs {
		if r.tests == "*" || strings.Contains(r.tests, ",") {
			out = append(out, r.name+" "+r.tests)
		}
	}
	return out
}

// TestRunCoverRetryAlone checks that a test source with a test that failed only the first
// measurement and passed the retry is not treated as a test source with a test that fails alone
// (all tests run together) but, like any other test source, is recorded and has its tests run
// alone, one at a time. It also checks that the test is named in a warning, and that the warning is
// repeated when the next run reuses the results in stage 1.
func TestRunCoverRetryAlone(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].coverFlaky = true // TestB
	c := newFakeEnv(t, infModule, world)
	rep, got := c.run()
	r := byName(got)["Pos >→<"]
	if r.Status != Killed || r.KilledBy != "TestB" || len(r.together) != 0 || r.AllTests {
		t.Errorf("Pos >→<: %s(%s), together %v, AllTests %v; want Killed(TestB), false, false", r.Status, r.KilledBy, r.together, r.AllTests)
	}
	if l := c.f.launches("Pos >→<"); !slices.Equal(l, []string{"TestA", "TestB"}) {
		t.Errorf("Pos >→< launches %v, want [TestA TestB] (the infected tests, one at a time)", l)
	}
	if g := c.f.groupLaunches(); len(g) != 0 {
		t.Errorf("launches that ran tests together: %q, want none", g)
	}
	if rep.RecordRuns == 0 {
		t.Errorf("got 0 recordings, want some (not a test source with a test that fails alone)")
	}
	want := []string{coverRetryWarning("example.com/inf", "TestB")}
	if !slices.Equal(rep.Warnings, want) {
		t.Errorf("Warnings = %q, want %q", rep.Warnings, want)
	}
	rep2, got2 := c.run()
	if r := byName(got2)["Pos >→<"]; !r.Reused || r.Status != Killed {
		t.Errorf("second run: Pos >→<: %s, reused %v; want Killed, true", r.Status, r.Reused)
	}
	if !slices.Equal(rep2.Warnings, want) {
		t.Errorf("second run: Warnings = %q, want %q (repeated in stage 1 too)", rep2.Warnings, want)
	}
}

// TestRunCoverRetryWithFailed checks that if a test source has both a test that passed the retry
// (TestB) and a test that failed it too, TestB is still run alone, and both warnings are given.
func TestRunCoverRetryWithFailed(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].coverFlaky = true
	world["example.com/inf"] = append(world["example.com/inf"], &fakeTest{name: "TestAlone", covers: []string{"Pos"}, alone: true})
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	rep, got := c.run()
	if r := byName(got)["Pos >→<"]; r.Status != Killed || r.KilledBy != "TestB" || len(r.together) != 0 {
		t.Errorf("Pos >→<: %s(%s), together %v; want Killed(TestB), false", r.Status, r.KilledBy, r.together)
	}
	if l := c.f.launches("Pos >→<"); !slices.Equal(l, []string{"TestA", "TestB"}) {
		t.Errorf("Pos >→< launches %v, want [TestA TestB]", l)
	}
	want := []string{isolatedFailureWarning("example.com/inf", []string{"TestAlone"}), coverRetryWarning("example.com/inf", "TestB")}
	if !sameStrings(rep.Warnings, want) {
		t.Errorf("Warnings = %q, want %q", rep.Warnings, want)
	}
}

// TestRunCoverRetrySoloBroken checks that a test that passed the retry is, like any other test,
// used only after recording (run alone twice with the switch binary) has shown that it passes
// alone, and that if it fails both recording and the alone check with no mutant active, it is
// handled like any test that fails its alone check (a unit that runs all tests of the test source
// together). This keeps a test that is flaky when run alone from being used silently on the
// strength of one passing retry.
func TestRunCoverRetrySoloBroken(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].coverFlaky = true
	world["example.com/inf"][1].soloBroken = true
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	rep, got := c.run()
	if r := byName(got)["Pos >→<"]; r.Status != Killed || len(r.together) == 0 || !r.AllTests {
		t.Errorf("Pos >→<: %s, together %v, AllTests %v; want Killed, true, true", r.Status, r.together, r.AllTests)
	}
	if rep.AloneChecks != 2 {
		t.Errorf("got %d alone checks, want 2 (TestB, and again because it failed)", rep.AloneChecks)
	}
	want := []string{coverRetryWarning("example.com/inf", "TestB"), aloneFailureWarning("example.com/inf", "TestB", false)}
	if !sameStrings(rep.Warnings, want) {
		t.Errorf("Warnings = %q, want %q", rep.Warnings, want)
	}
}

// TestRunCoverRetryNoInfection checks that with --no-infection too, a test that passed the retry
// is, like any other test, run alone after its alone check with no mutant active, and that the
// warning is given.
func TestRunCoverRetryNoInfection(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].coverFlaky = true
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	cfg := c.config()
	cfg.NoInfection = true
	rep, got := c.runConfig(cfg)
	if r := byName(got)["Pos >→<"]; r.Status != Killed || r.KilledBy != "TestB" || len(r.together) != 0 {
		t.Errorf("Pos >→<: %s(%s), together %v; want Killed(TestB), false", r.Status, r.KilledBy, r.together)
	}
	if l := c.f.launches("Pos >→<"); !slices.Equal(l, []string{"TestA", "TestB"}) {
		t.Errorf("Pos >→< launches %v, want [TestA TestB]", l)
	}
	if rep.AloneChecks != 3 {
		t.Errorf("got %d alone checks, want 3", rep.AloneChecks)
	}
	if want := []string{coverRetryWarning("example.com/inf", "TestB")}; !slices.Equal(rep.Warnings, want) {
		t.Errorf("Warnings = %q, want %q", rep.Warnings, want)
	}
}

// TestRunCoverRetryCross checks that with --cross-package, when a test of another package's test
// source (e2e) passed the retry, the tests of that source are not run together but alone, one at a
// time, to evaluate mutants, and that the warning is given.
func TestRunCoverRetryCross(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	c.f.test("example.com/cross/e2e", "TestZero").coverFlaky = true
	cfg := c.config("./...")
	cfg.Mutators, cfg.CrossPackage = nil, true
	rep, _ := c.runConfig(cfg)
	checkCross(t, "e2e was flaky during measurement", rep, crossAll)
	if g := c.f.groupLaunches(); len(g) != 0 {
		t.Errorf("launches that ran tests together: %q, want none", g)
	}
	if want := []string{coverRetryWarning("example.com/cross/e2e", "TestZero")}; !slices.Equal(rep.Warnings, want) {
		t.Errorf("Warnings = %q, want %q", rep.Warnings, want)
	}
}

// TestRunCoverRetryVerdict is an example of how the verdict changes (in the world of
// TestRunAloneCacheTogether). With Pos >→>= active, D dirties the state, and V fails if it is dirty
// (E does nothing). When E fails during measurement, without a retry (as if E failed alone) all
// tests run together, and V fails in the state that D dirtied: Killed(TestV). If E failed only the
// first measurement, it passes the retry, so tests run alone, one at a time, and every test passes
// alone: Survived. This follows the meaning of Killed, "some covering test fails when run alone
// with the mutant active"; a Killed that appeared only on the slow path becomes Survived.
func TestRunCoverRetryVerdict(t *testing.T) {
	parallelRun(t)
	world := func(flaky, broken bool) map[string][]*fakeTest {
		return map[string][]*fakeTest{
			"example.com/st": {
				{name: "TestD", covers: []string{"Pos"}, weak: true, dirtiesUnder: []string{"Pos >→>="}},
				{name: "TestE", covers: []string{"Pos"}, weak: true, coverFlaky: flaky, alone: broken},
				{name: "TestV", covers: []string{"Pos"}, weak: true, failsIfDirty: true},
			},
		}
	}
	c := newFakeEnv(t, stateModule, world(true, false))
	c.isolate = true
	c.cacheDir = ""
	rep, got := c.run()
	if r := byName(got)["Pos >→>="]; r.Status != Survived || len(r.together) != 0 {
		t.Errorf("Pos >→>=: %s(%s), together %v; want Survived, false", r.Status, r.KilledBy, r.together)
	}
	if g := c.f.groupLaunches(); len(g) != 0 {
		t.Errorf("launches that ran tests together: %q, want none", g)
	}
	if want := []string{coverRetryWarning("example.com/st", "TestE")}; !slices.Equal(rep.Warnings, want) {
		t.Errorf("Warnings = %q, want %q", rep.Warnings, want)
	}
	// If it fails the retry too, all tests run together after the others have passed alone:
	// Killed(TestV).
	c = newFakeEnv(t, stateModule, world(false, true))
	c.cacheDir = ""
	_, got = c.run()
	if r := byName(got)["Pos >→>="]; r.Status != Killed || r.KilledBy != "TestV" || len(r.together) == 0 {
		t.Errorf("TestE fails the retry too: Pos >→>=: %s(%s), together %v; want Killed(TestV), true", r.Status, r.KilledBy, r.together)
	}
}

// TestRunCoverRetryLimit checks that the limit (testLimit) of launches of a test that passed the
// retry uses the longer of the time in the measurement (the run that failed) and the time of the
// retry multiplied by the parallelism of the measurement. The retry runs without load and tends to
// be short; using its time as is would shrink the limit, and launches that would finish would become
// Timeout and count as detected, silently inflating the score. The run order and the threshold for
// fast tests use the time of the retry (TestB runs first).
func TestRunCoverRetryLimit(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][0].took = 2 * time.Second                                                        // TestA
	world["example.com/inf"][1].took = time.Second                                                            // retry of TestB
	world["example.com/inf"][1].coverFlaky, world["example.com/inf"][1].coverFlakyTook = true, 10*time.Second // measurement
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	_, got := c.run()
	if r := byName(got)["Pos >→<"]; r.Status != Killed || r.KilledBy != "TestB" {
		t.Errorf("Pos >→<: %s(%s), want Killed(TestB)", r.Status, r.KilledBy)
	}
	if l := c.f.launches("Pos >→<"); !slices.Equal(l, []string{"TestB"}) {
		t.Errorf("Pos >→< launches %v, want [TestB] (ordered fastest first by the time of the retry, stopping at the first failure)", l)
	}
	// The limit of launches of TestB is 3×10s + 5s (10s is the longer one; the 1s of the retry
	// multiplied by the parallelism is still shorter than 10s).
	want := 3*(10*time.Second) + 5*time.Second
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	for _, run := range c.f.runs {
		if strings.HasPrefix(run.name, "Pos ") && run.limit != want {
			t.Errorf("%s(%s): limit %v, want %v (from the longer of the measurement and the retry)", run.name, run.tests, run.limit, want)
		}
	}
}

// TestRunCoverRetryQuiet checks that the switch build that is made at the same time as the coverage
// measurement has finished before tests that failed are run again, because its load can make a test
// that depends on timing fail again.
func TestRunCoverRetryQuiet(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].coverFlaky = true // TestB
	c := newFakeEnv(t, infModule, world)
	c.f.onBuild = func() { time.Sleep(50 * time.Millisecond) }
	var built []string // when tests are run again
	c.f.onRetry = func() {
		c.f.mu.Lock()
		defer c.f.mu.Unlock()
		built = slices.Clone(c.f.switchBuilds)
	}
	c.run()
	if want := []string{"example.com/inf"}; !slices.Equal(built, want) {
		t.Errorf("switch builds finished before tests are run again: %q, want %q", built, want)
	}
}
