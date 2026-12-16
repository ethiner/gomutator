package runner

import (
	"fmt"
	"maps"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
)

// This file tests computing the timeout limit from the tests that one launch runs.

// limModule is a module in which 2 tests cover F (the fast TestFast and the slow TestSlow).
var limModule = map[string]string{
	"go.mod": "module example.com/lim\n\ngo 1.22\n",
	"lim.go": "package lim\n\nfunc F(x int) bool { return x > 0 }\n",
	"lim_test.go": "package lim\n\nimport \"testing\"\n\n" +
		"func TestFast(t *testing.T) {}\n\nfunc TestSlow(t *testing.T) {}\n",
}

// limWorld is the world of TestFast (measured time 1s) and TestSlow (10s). F >→>= survives both
// tests (Survived), F >→< survives TestFast and hangs in TestSlow (Timeout), and TestFast fails
// with all the others.
func limWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{
		"example.com/lim": {
			{name: "TestFast", covers: []string{"F"}, took: time.Second, survive: []string{"F >→>=", "F >→<"}},
			{name: "TestSlow", covers: []string{"F"}, took: 10 * time.Second, survive: []string{"F >→>="}, hang: []string{"F >→<"}},
		},
	}
}

// launchLimits returns "test=limit" for each launch of a mutant ("function original→replacement"),
// in launch order.
func (f *fakeToolchain) launchLimits(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.runs {
		fn, rest, _ := strings.Cut(r.name, " ")
		_, op, _ := strings.Cut(rest, ":")
		if fn+" "+op == name {
			out = append(out, fmt.Sprintf("%s=%v", r.tests, r.limit))
		}
	}
	return out
}

// TestRunLimitPerLaunch checks that the default limit of a launch of a single test is 3 times d,
// the measured time of the one test that the launch runs, plus 5 seconds (the time of the mutant's
// other tests is not included). Previously a single value computed from the total time of the tests
// run for the mutant (3×(1+10)+5 = 38s) was used for every launch.
func TestRunLimitPerLaunch(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, limModule, limWorld())
	c.cacheDir = ""
	_, got := c.run()
	res := byName(got)
	for name, want := range map[string]Status{"F >→>=": Survived, "F >→<": Timeout, "F >→<=": Killed} {
		if r := res[name]; r.Status != want {
			t.Errorf("%s: %s, want %s", name, r.Status, want)
		}
	}
	for name, want := range map[string]string{
		"F >→>=": "[TestFast=8s TestSlow=35s]",
		"F >→<":  "[TestFast=8s TestSlow=35s]",
		"F >→<=": "[TestFast=8s]",
	} {
		if l := fmt.Sprint(c.f.launchLimits(name)); l != want {
			t.Errorf("%s: launches and limits %s, want %s (3 times the time of one test, plus 5 seconds)", name, l, want)
		}
	}
	// --timeout applies the same value to every launch.
	c.f.takeRuns()
	cfg := c.config()
	cfg.Timeout = 30 * time.Second
	c.runConfig(cfg)
	if l := fmt.Sprint(c.f.launchLimits("F >→>=")); l != "[TestFast=30s TestSlow=30s]" {
		t.Errorf("--timeout 30s: F >→>=: launches and limits %s, want [TestFast=30s TestSlow=30s]", l)
	}
}

// TestRunLimitPerLaunchCache checks through reuse that the limits in a Timeout entry (Entry.Limit
// and DefaultLimit) are those of the launch that timed out (Entry.WithinLimit compares this run's
// limit with the limit of the launch in the entry). F >→< survives TestFast (limit 8s) and times
// out in TestSlow (limit 35s). If the limit of the first launch were saved, the entry would say
// that we waited only 8s when we really waited 35s: a --timeout 20s run could not reuse it, and
// conversely, an entry where --timeout 9s cut TestSlow short would be reused by a run with the
// default limit (35s for TestSlow, which finishes in 10s).
func TestRunLimitPerLaunchCache(t *testing.T) {
	parallelRun(t)
	run := func(c *fakeEnv, timeout time.Duration) (*Report, map[string]MutantResult) {
		t.Helper()
		cfg := c.config()
		cfg.Timeout = timeout
		return c.runConfig(cfg)
	}
	t.Run("default, then default and --timeout", func(t *testing.T) {
		c := newFakeEnv(t, limModule, limWorld())
		if _, got := run(c, 0); byName(got)["F >→<"].Status != Timeout {
			t.Fatalf("first run: F >→<: %s, want Timeout", byName(got)["F >→<"].Status)
		}
		// Between default runs, the default limit in the entry is taken as this run's value, and
		// the entry is reused.
		rep, _ := run(c, 0)
		expectRuns(t, "second run (default)", rep, 0, 0, 0)
		// It did not finish in 35s, so it will not finish within a 20s limit either. Reuse it.
		rep, _ = run(c, 20*time.Second)
		expectRuns(t, "third run (--timeout 20s)", rep, 0, 0, 0)
		// 40s is longer than 35s, so the entry is not reused, and the mutant runs again (only F
		// >→<).
		c.f.takeRuns()
		rep, got := run(c, 40*time.Second)
		if rep.TestRuns != 2 || byName(got)["F >→<"].Status != Timeout || byName(got)["F >→<"].Reused {
			t.Errorf("fourth run (--timeout 40s): %d launches, F >→<: %s (reused %v), want 2 launches and Timeout, run again",
				rep.TestRuns, byName(got)["F >→<"].Status, byName(got)["F >→<"].Reused)
		}
	})
	t.Run("--timeout, then default", func(t *testing.T) {
		c := newFakeEnv(t, limModule, limWorld())
		// TestSlow (10s) does not finish in 9s, so F >→>= is Timeout too.
		if _, got := run(c, 9*time.Second); byName(got)["F >→>="].Status != Timeout {
			t.Fatalf("first run (--timeout 9s): F >→>=: %s, want Timeout", byName(got)["F >→>="].Status)
		}
		// With the default limit, TestSlow gets 35s and finishes in 10s. The default limit in the
		// entry (35s) is longer than 9s, so the entry is not reused; the mutant runs again and is
		// Survived.
		_, got := run(c, 0)
		if r := byName(got)["F >→>="]; r.Status != Survived || r.Reused {
			t.Errorf("second run (default): F >→>=: %s (reused %v), want Survived, run again", r.Status, r.Reused)
		}
		if r := byName(got)["F >→<"]; r.Status != Timeout || r.Reused {
			t.Errorf("second run (default): F >→<: %s (reused %v), want Timeout, run again", r.Status, r.Reused)
		}
	})
}

// TestRunLimitTogether checks that the default limit of a launch that runs all tests together in
// the mutant's own test source is 3 × min(P × T, max(T, S)) + 5 seconds. T is the time of one
// baseline run with nothing else running (in the fake world 0.1s, fakeBaselineTime), S is the sum
// of the measured times of all tests, and P is --parallel. T is measured without load, so it is
// multiplied by P to allow for load (with P launches running at once, each gets at least 1/P), and
// the result is kept from exceeding the previous limit, 3 × max(T, S) + 5 seconds.
func TestRunLimitTogether(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][0].took = 2 * time.Second // TestA
	world["example.com/inf"][1].took = 3 * time.Second // TestB
	world["example.com/inf"] = append(world["example.com/inf"], &fakeTest{name: "TestAlone", alone: true})
	for _, tc := range []struct {
		parallel int
		timeout  time.Duration
		want     time.Duration
	}{
		{2, 0, 3*200*time.Millisecond + 5*time.Second}, // P × T = 0.2s
		{100, 0, 3*5*time.Second + 5*time.Second},      // P × T = 10s exceeds S = 5s, so the limit stays as before
		{2, 7 * time.Second, 7 * time.Second},          // --timeout takes precedence
		// When the parallelism is not given, T is multiplied by the default parallelism that Run
		// chose (passing the 0 through would give 3T+5). On a machine with 3 CPUs or fewer the
		// default parallelism is 1, which cannot be told apart from passing the 0 through
		// (max(parallel, 1) is 1); with 4 or more CPUs it can.
		{0, 0, 3*min(time.Duration(DefaultParallel(runtime.NumCPU()))*100*time.Millisecond, 5*time.Second) + 5*time.Second},
	} {
		c := newFakeEnv(t, infModule, world)
		c.cacheDir = ""
		cfg := c.config()
		cfg.Parallel, cfg.Timeout = tc.parallel, tc.timeout
		c.runConfig(cfg)
		want := fmt.Sprintf("[*=%v]", tc.want)
		if l := fmt.Sprint(c.f.launchLimits("Pos >→<")); l != want {
			t.Errorf("parallel %d, --timeout %v: Pos >→<: launches and limits %s, want %s", tc.parallel, tc.timeout, l, want)
		}
	}
}

// heavyModule is a module in which a single test, TestHeavy, covers F.
var heavyModule = map[string]string{
	"go.mod":      "module example.com/lim\n\ngo 1.22\n",
	"lim.go":      "package lim\n\nfunc F(x int) bool { return x > 0 }\n",
	"lim_test.go": "package lim\n\nimport \"testing\"\n\nfunc TestHeavy(t *testing.T) {}\n",
}

// TestRunLimitSwitchBinary checks that the default limit of a launch of a single test is computed
// not only from d, its time measured with the coverage binary, but also from the time of running
// just that test with no mutant active in the switch binary, the one used for evaluation (recording
// or the alone check). TestHeavy takes 1s during measurement and 10s in the instrumented switch
// binary (a test with heavy instrumentation). With d alone the limit would be 3×1+5 = 8s: launches
// that finish with no mutant active would time out, and F >→>=, which survives because of weak
// checks, would turn into Timeout (detected). The limit is 3×10+5 = 35s, so F >→>= is Survived, F
// >→<, which hangs, is Timeout, and the others stay Killed (the same verdicts as with the previous
// limit).
func TestRunLimitSwitchBinary(t *testing.T) {
	parallelRun(t)
	for _, tc := range []struct {
		name              string
		noInf, recordFail bool
		recordTook        time.Duration
	}{
		{"recording time", false, false, 0},
		{"alone check time (recording failed)", false, true, 0},
		{"alone check time (--no-infection)", true, false, 0},
		// Record mode takes 40s, but this is the mutant's own test source, so the time is capped at
		// T, the time of the baseline run (10s).
		{"slow record mode", false, false, 40 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world := map[string][]*fakeTest{"example.com/lim": {
				{name: "TestHeavy", covers: []string{"F"}, took: time.Second, runTook: 10 * time.Second,
					survive: []string{"F >→>="}, hang: []string{"F >→<"}, recordFail: tc.recordFail, recordTook: tc.recordTook},
			}}
			c := newFakeEnv(t, heavyModule, world)
			c.cacheDir = ""
			cfg := c.config()
			cfg.NoInfection = tc.noInf
			_, got := c.runConfig(cfg)
			res := byName(got)
			for name, want := range map[string]Status{"F >→>=": Survived, "F >→<": Timeout, "F >→<=": Killed} {
				if r := res[name]; r.Status != want {
					t.Errorf("%s: %s, want %s", name, r.Status, want)
				}
			}
			for _, name := range []string{"F >→>=", "F >→<", "F >→<="} {
				if l := fmt.Sprint(c.f.launchLimits(name)); l != "[TestHeavy=35s]" {
					t.Errorf("%s: launches and limits %s, want [TestHeavy=35s] (3 times the 10s in the switch binary, plus 5 seconds; even if record mode is slow, the mutant's own test source caps it at T, 10s)", name, l)
				}
			}
		})
	}
}

// TestRunLimitSwitchBinaryCross checks that the time in the switch binary is also the floor of the
// limit for launches of a single test of another package's test source (--cross-package).
// a.TestSign takes 1s during measurement, 10s in the switch binary and 40s in record mode. b.Pos
// >→>= survives a.TestSign, so the launch of a finishes without turning into Timeout, and
// e2e.TestZero fails (with d alone, the limit of the launch of a would be 8s, and the mutant would
// be Timeout before reaching e2e). In other test sources, whether the baseline run has taken place
// depends on how Run is put together, so the recording time is not capped at T, and the limit is
// 3×40+5 = 125s.
func TestRunLimitSwitchBinaryCross(t *testing.T) {
	parallelRun(t)
	world := crossWorld()
	world["example.com/cross/a"][0].took = time.Second
	world["example.com/cross/a"][0].runTook = 10 * time.Second
	world["example.com/cross/a"][0].recordTook = 40 * time.Second
	c := newFakeEnv(t, crossModule, world)
	c.f.list = memoList(realToolchain{}.listDeps) // derive test sources and what they link from go list (as newCrossEnv does)
	rep, _ := c.runConfig(c.crossConfig(true, "./..."))
	var r MutantResult
	for _, x := range rep.Results {
		if crossKey(x) == "b/Pos:>→>=" {
			r = x
		}
	}
	if r.Status != Killed || r.KilledBy != "example.com/cross/e2e.TestZero" {
		t.Errorf("b.Pos >→>=: %s(%s), want Killed(e2e.TestZero)", r.Status, r.KilledBy)
	}
	if l := fmt.Sprint(c.f.launchLimits("Pos >→>=")); !strings.HasPrefix(l, "[TestSign=2m5s ") {
		t.Errorf("Pos >→>=: launches and limits %s, want 125s for a.TestSign (3 times the 40s in record mode, plus 5 seconds; other test sources are not capped at T)", l)
	}
}

// TestRunLimitCrossTogether checks that the limit of a launch that runs all tests of another
// package's test source together (--cross-package) uses T, the time of the baseline run. TestZero
// of e2e (a package with only test files, never a mutant's own test source) fails alone
// (soloBroken), so the units of e2e run all tests together. TestZero takes 1s during measurement
// and 10s in the switch binary. b.Pos >→>= survives every test, so the true verdict is Survived.
// With only S, the sum of the measured times of all tests (1.01s), the limit would be 8.03s, and
// the launch that runs all tests together, which takes 10s even with no mutant active, would turn
// into Timeout. A baseline run has always passed before such a launch, so the limit is 3 × max(S,
// T) + 5 = 35s.
func TestRunLimitCrossTogether(t *testing.T) {
	parallelRun(t)
	world := crossWorld()
	z := world["example.com/cross/e2e"][0]
	z.took, z.runTook, z.soloBroken = time.Second, 10*time.Second, true
	z.survive = []string{"example.com/cross/b.Pos >→>="}
	// soloBroken fails when only one test runs, so add a light test to make the run of all tests in
	// e2e run 2 tests.
	world["example.com/cross/e2e"] = append(world["example.com/cross/e2e"], &fakeTest{name: "TestLight",
		covers: []string{"example.com/cross/b.Pos"}, took: 10 * time.Millisecond, survive: []string{"example.com/cross/b.Pos >→>="}})
	mod := maps.Clone(crossModule)
	mod["e2e/e2e_test.go"] += "\nfunc TestLight(t *testing.T) {}\n"
	c := newFakeEnv(t, mod, world)
	c.f.list = memoList(realToolchain{}.listDeps) // derive test sources and what they link from go list (as newCrossEnv does)
	rep, _ := c.runConfig(c.crossConfig(true, "./..."))
	var r MutantResult
	for _, x := range rep.Results {
		if crossKey(x) == "b/Pos:>→>=" {
			r = x
		}
	}
	if r.Status != Survived {
		t.Errorf("b.Pos >→>=: %s(%s), want Survived (the launch that runs all e2e tests together must not turn into Timeout)", r.Status, r.KilledBy)
	}
	if l := fmt.Sprint(c.f.launchLimits("Pos >→>=")); !strings.HasSuffix(l, " *=35s]") {
		t.Errorf("Pos >→>=: launches and limits %s, want 35s for the launch that runs all e2e tests together (3 times T, 10s, plus 5 seconds)", l)
	}
}

// TestSwitchTook checks that the time used as the floor of the limit of a launch of a single test
// is the shortest time in which the test passed with no mutant active in the switch binary (in the
// recording passes and in the alone check). The time of a recording pass or a check that failed is
// not used.
func TestSwitchTook(t *testing.T) {
	rec := &testRecord{}
	rec.runs[0], rec.took[0] = recordSet{}, 4*time.Second
	rec.took[1] = time.Second // failed pass (its runs entry is nil)
	rec.runs[2], rec.took[2] = recordSet{}, 6*time.Second
	s := &testSource{cov: &coverage.Map{Tests: []string{"TestA"}, Durations: map[string]time.Duration{"TestA": time.Second}},
		rec: map[string]*testRecord{"TestA": rec}}
	if got, want := s.switchTook("TestA"), 4*time.Second; got != want {
		t.Errorf("recording only: %v, want %v (the shortest one that succeeded)", got, want)
	}
	if got, want := testLimit(s, "TestA", false), 3*4*time.Second+5*time.Second; got != want {
		t.Errorf("limit: %v, want %v (3 times 4s, which is longer than the measured 1s, plus 5 seconds)", got, want)
	}
	if got, want := testLimit(s, "TestA", true), 3*4*time.Second+5*time.Second; got != want {
		t.Errorf("own test source without T: %v, want %v (not capped at T)", got, want)
	}
	s.baselined, s.took = true, 3*time.Second
	if got, want := testLimit(s, "TestA", true), 3*3*time.Second+5*time.Second; got != want {
		t.Errorf("own test source with T = 3s: %v, want %v (4s capped at T, 3s)", got, want)
	}
	if got, want := testLimit(s, "TestA", false), 3*4*time.Second+5*time.Second; got != want {
		t.Errorf("other test source with T = 3s: %v, want %v (other test sources are not capped at T)", got, want)
	}
	s.took = 500 * time.Millisecond
	if got, want := testLimit(s, "TestA", true), 3*time.Second+5*time.Second; got != want {
		t.Errorf("own test source with T shorter than the measured time: %v, want %v (not below the measured 1s)", got, want)
	}
	s.baselined, s.took = false, 0
	s.alone, s.aloneTook = map[string]bool{"TestA": false}, map[string]time.Duration{"TestA": 2 * time.Second}
	if got, want := s.switchTook("TestA"), 4*time.Second; got != want {
		t.Errorf("alone check failed: %v, want %v (a failed check is not used)", got, want)
	}
	s.alone["TestA"] = true
	if got, want := s.switchTook("TestA"), 2*time.Second; got != want {
		t.Errorf("alone check passed too: %v, want %v", got, want)
	}
	if got, want := (&testSource{cov: s.cov}).switchTook("TestA"), time.Duration(0); got != want {
		t.Errorf("neither recording nor alone check: %v, want 0", got)
	}
}
