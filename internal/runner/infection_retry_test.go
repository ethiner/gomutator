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
	if r.Status != Killed || r.KilledBy != "TestB" || r.together || r.AllTests {
		t.Errorf("Pos >→<: %s(%s)、一緒 %v、AllTests %v; want Killed(TestB)、false、false", r.Status, r.KilledBy, r.together, r.AllTests)
	}
	if l := c.f.launches("Pos >→<"); !slices.Equal(l, []string{"TestA", "TestB"}) {
		t.Errorf("Pos >→< の起動 %v, want [TestA TestB](感染したテストを 1 本ずつ)", l)
	}
	if g := c.f.groupLaunches(); len(g) != 0 {
		t.Errorf("一緒に実行した起動 %q, want なし", g)
	}
	if rep.RecordRuns == 0 {
		t.Errorf("記録 0 回, want 記録する(単独で落ちるテストのあるテスト元にしない)")
	}
	want := []string{coverRetryWarning("example.com/inf", "TestB")}
	if !slices.Equal(rep.Warnings, want) {
		t.Errorf("警告 = %q, want %q", rep.Warnings, want)
	}
	rep2, got2 := c.run()
	if r := byName(got2)["Pos >→<"]; !r.Reused || r.Status != Killed {
		t.Errorf("2 回目: Pos >→< は %s、使い回し %v; want Killed、true", r.Status, r.Reused)
	}
	if !slices.Equal(rep2.Warnings, want) {
		t.Errorf("2 回目の警告 = %q, want %q(1 段目でも出し直す)", rep2.Warnings, want)
	}
}

// TestRunCoverRetryWithFailed checks that if a test source has both a test that passed the retry
// and a test that failed it too, all tests run together as before, and both warnings are given.
func TestRunCoverRetryWithFailed(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].coverFlaky = true
	world["example.com/inf"] = append(world["example.com/inf"], &fakeTest{name: "TestAlone", alone: true})
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	rep, got := c.run()
	if r := byName(got)["Pos >→<"]; r.Status != Killed || !r.together {
		t.Errorf("Pos >→<: %s、一緒 %v; want Killed、true", r.Status, r.together)
	}
	if l := c.f.launches("Pos >→<"); !slices.Equal(l, []string{"*"}) {
		t.Errorf("Pos >→< の起動 %v, want [*](全テストを一緒に)", l)
	}
	want := []string{isolatedFailureWarning("example.com/inf", []string{"TestAlone"}, false), coverRetryWarning("example.com/inf", "TestB")}
	if !sameStrings(rep.Warnings, want) {
		t.Errorf("警告 = %q, want %q", rep.Warnings, want)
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
	if r := byName(got)["Pos >→<"]; r.Status != Killed || !r.together || !r.AllTests {
		t.Errorf("Pos >→<: %s、一緒 %v、AllTests %v; want Killed、true、true", r.Status, r.together, r.AllTests)
	}
	if rep.AloneChecks != 1 {
		t.Errorf("単独の確かめ %d 回, want 1(TestB)", rep.AloneChecks)
	}
	want := []string{coverRetryWarning("example.com/inf", "TestB"), aloneFailureWarning("example.com/inf", "TestB", false)}
	if !sameStrings(rep.Warnings, want) {
		t.Errorf("警告 = %q, want %q", rep.Warnings, want)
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
	if r := byName(got)["Pos >→<"]; r.Status != Killed || r.KilledBy != "TestB" || r.together {
		t.Errorf("Pos >→<: %s(%s)、一緒 %v; want Killed(TestB)、false", r.Status, r.KilledBy, r.together)
	}
	if l := c.f.launches("Pos >→<"); !slices.Equal(l, []string{"TestA", "TestB"}) {
		t.Errorf("Pos >→< の起動 %v, want [TestA TestB]", l)
	}
	if rep.AloneChecks != 3 {
		t.Errorf("単独の確かめ %d 回, want 3", rep.AloneChecks)
	}
	if want := []string{coverRetryWarning("example.com/inf", "TestB")}; !slices.Equal(rep.Warnings, want) {
		t.Errorf("警告 = %q, want %q", rep.Warnings, want)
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
	checkCross(t, "e2e が測定で揺れた", rep, crossAll)
	if g := c.f.groupLaunches(); len(g) != 0 {
		t.Errorf("一緒に実行した起動 %q, want なし", g)
	}
	if want := []string{coverRetryWarning("example.com/cross/e2e", "TestZero")}; !slices.Equal(rep.Warnings, want) {
		t.Errorf("警告 = %q, want %q", rep.Warnings, want)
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
	c.cacheDir = ""
	rep, got := c.run()
	if r := byName(got)["Pos >→>="]; r.Status != Survived || r.together {
		t.Errorf("Pos >→>=: %s(%s)、一緒 %v; want Survived、false", r.Status, r.KilledBy, r.together)
	}
	if g := c.f.groupLaunches(); len(g) != 0 {
		t.Errorf("一緒に実行した起動 %q, want なし", g)
	}
	if want := []string{coverRetryWarning("example.com/st", "TestE")}; !slices.Equal(rep.Warnings, want) {
		t.Errorf("警告 = %q, want %q", rep.Warnings, want)
	}
	// If it fails the retry too, all tests run together as before: Killed(TestV).
	c = newFakeEnv(t, stateModule, world(false, true))
	c.cacheDir = ""
	_, got = c.run()
	if r := byName(got)["Pos >→>="]; r.Status != Killed || r.KilledBy != "TestV" || !r.together {
		t.Errorf("TestE が確かめ直しでも落ちる: Pos >→>= は %s(%s)、一緒 %v; want Killed(TestV)、true", r.Status, r.KilledBy, r.together)
	}
}

// TestRunCoverRetryLimit checks that the limit (testLimit) of launches of a test that passed the
// retry uses the longer of the times of the measurement (the pass that failed) and the retry. The
// retry runs without load and tends to be short; using its time as is would shrink the limit, and
// launches that would finish would become Timeout and count as detected, silently inflating the
// score. The run order and the threshold for fast tests use the time of the retry (TestB runs
// first).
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
		t.Errorf("Pos >→< の起動 %v, want [TestB](確かめ直しの回の時間で速い順に並べ、最初に落ちたところで止める)", l)
	}
	// The limit of launches of TestB is 3×10s + 5s (10s is the longer one; the 1s of the retry
	// multiplied by the parallelism is still shorter than 10s).
	want := 3*(10*time.Second) + 5*time.Second
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	for _, run := range c.f.runs {
		if strings.HasPrefix(run.name, "Pos ") && run.limit != want {
			t.Errorf("%s(%s)の上限 %v, want %v(測定の回と確かめ直しの回の長いほう)", run.name, run.tests, run.limit, want)
		}
	}
}
