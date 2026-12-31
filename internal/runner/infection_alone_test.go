package runner

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

// This file tests evaluating mutants with each test run alone, one at a time, using what the fake
// toolchain records.

// launches returns the tests of each launch of a mutant ("function original→replacement"), in
// launch order, without those that just confirm a failure (firstRuns).
func (f *fakeToolchain) launches(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return launchesOf(f.firstRuns(), name)
}

// allLaunches is launches including those that confirm a failure.
func (f *fakeToolchain) allLaunches(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return launchesOf(f.runs, name)
}

func launchesOf(runs []fakeRun, name string) []string {
	var out []string
	for _, r := range runs {
		fn, rest, _ := strings.Cut(r.name, " ")
		_, op, _ := strings.Cut(rest, ":")
		if fn+" "+op == name {
			out = append(out, r.tests)
		}
	}
	return out
}

// cancelWorld is a world in which running only the infected tests together in one process gives a
// wrong verdict. With Pos >→>= active, D dirties the state, E (not infected) restores it, and V
// fails if it is dirty. Running all of them together in declaration order passes because E restores
// the state, and running only the infected {D, V} together fails ({D, V} passes with no mutant
// active, so the check of the narrowed set does not find this). Run alone, every test passes.
func cancelWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{
		"example.com/st": {
			{name: "TestD", covers: []string{"Pos"}, weak: true, dirtiesUnder: []string{"Pos >→>="}},
			{name: "TestE", covers: []string{"Pos"}, weak: true, cleans: true, uninfected: []string{"Pos >→>="}},
			{name: "TestV", covers: []string{"Pos"}, weak: true, failsIfDirty: true},
		},
	}
}

// TestRunAloneCancelHole checks that the mutant is not Killed when an uninfected test was canceling
// out the effect of the mutation (in the previous design the narrowed set {D, V} failed and the
// check with no mutant active passed, so it was Killed, which inflates the score). Every launch
// runs a single test, and the verdict is the same by default and with --no-infection.
func TestRunAloneCancelHole(t *testing.T) {
	parallelRun(t)
	for _, noInf := range []bool{false, true} {
		c := newFakeEnv(t, stateModule, cancelWorld())
		c.isolate = true
		c.cacheDir = ""
		cfg := c.config()
		cfg.NoInfection = noInf
		_, got := c.runConfig(cfg)
		r := byName(got)["Pos >→>="]
		if r.Status != Survived {
			t.Errorf("--no-infection %v: Pos >→>=: %s(%s), want Survived", noInf, r.Status, r.KilledBy)
		}
		c.f.mu.Lock()
		for _, run := range c.f.runs {
			if strings.Contains(run.tests, ",") || run.tests == "*" {
				t.Errorf("--no-infection %v: %s ran tests %q together (want one at a time)", noInf, run.name, run.tests)
			}
		}
		c.f.mu.Unlock()
		if !noInf {
			if l := c.f.launches("Pos >→>="); !slices.Equal(l, []string{"TestD", "TestV"}) {
				t.Errorf("Pos >→>= launches %v, want [TestD TestV] (the uninfected TestE does not run)", l)
			}
			if !r.Narrowed || r.Uninfected {
				t.Errorf("Pos >→>=: Narrowed %v, Uninfected %v; want true, false", r.Narrowed, r.Uninfected)
			}
		}
	}
}

// fastModule is a module in which 3 tests cover F.
var fastModule = map[string]string{
	"go.mod": "module example.com/fast\n\ngo 1.22\n",
	"f.go":   "package fast\n\nfunc F(x int) bool { return x > 0 }\n",
	"f_test.go": "package fast\n\nimport \"testing\"\n\nfunc TestASlow(t *testing.T) {}\n\nfunc TestBMid(t *testing.T) {}\n\n" +
		"func TestCFast(t *testing.T) {}\n",
}

// TestRunAloneFastestFirst checks that infected tests run one at a time in order of measured time,
// shortest first (not by name), stopping at the first failure, and that the limit of each launch is
// computed from the time of the one test it runs. Until 2026-12-12 it was a single value computed
// from the unit before narrowing.
func TestRunAloneFastestFirst(t *testing.T) {
	parallelRun(t)
	world := map[string][]*fakeTest{
		"example.com/fast": {
			// TestASlow and TestCFast detect everything but >→>=, and TestBMid detects nothing.
			{name: "TestASlow", covers: []string{"F"}, took: 3 * time.Second, survive: []string{"F >→>="}},
			{name: "TestBMid", covers: []string{"F"}, took: 2 * time.Second, weak: true},
			{name: "TestCFast", covers: []string{"F"}, took: time.Second, survive: []string{"F >→>="}},
		},
	}
	c := newFakeEnv(t, fastModule, world)
	c.isolate = true
	c.cacheDir = ""
	_, got := c.run()
	res := byName(got)
	if r := res["F >→<"]; r.Status != Killed || r.KilledBy != "TestCFast" {
		t.Errorf("F >→<: %s(%s), want Killed(TestCFast)", r.Status, r.KilledBy)
	}
	if l := c.f.launches("F >→<"); !slices.Equal(l, []string{"TestCFast"}) {
		t.Errorf("F >→< launches %v, want [TestCFast] (stop once the fast test fails)", l)
	}
	if r := res["F >→>="]; r.Status != Survived {
		t.Errorf("F >→>=: %s, want Survived", r.Status)
	}
	if l := c.f.launches("F >→>="); !slices.Equal(l, []string{"TestCFast", "TestBMid", "TestASlow"}) {
		t.Errorf("F >→>= launches %v, want [TestCFast TestBMid TestASlow] (all of them, fastest first)", l)
	}
	// The limit is 3 times the time of the test that the launch runs, plus 5 seconds (not computed
	// from the 6 seconds that the unit's 3 tests take in total).
	want := map[string]time.Duration{"TestCFast": 8 * time.Second, "TestBMid": 11 * time.Second, "TestASlow": 14 * time.Second}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	for _, run := range c.f.runs {
		if run.limit != want[run.tests] {
			t.Errorf("%s(%s): limit %v, want %v (3 times the time of one test, plus 5 seconds)", run.name, run.tests, run.limit, want[run.tests])
		}
	}
}

// TestRunAloneRecordFailChecked checks that a test whose recording failed is checked alone once
// with no mutant active and is then run alone to evaluate mutants.
func TestRunAloneRecordFailChecked(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].recordFail = true // TestB
	c := newFakeEnv(t, infModule, world)
	c.isolate = true
	c.cacheDir = ""
	rep, got := c.run()
	if r := byName(got)["Pos >→<"]; r.Status != Killed || r.KilledBy != "TestB" {
		t.Errorf("Pos >→<: %s(%s), want Killed(TestB)", r.Status, r.KilledBy)
	}
	checks := 0
	c.f.mu.Lock()
	for _, b := range c.f.baselines {
		if b.args == "-test.run=^(TestB)$" {
			checks++
		}
	}
	for _, run := range c.f.runs {
		if strings.Contains(run.tests, ",") || run.tests == "*" {
			t.Errorf("%s ran tests %q together (want one at a time)", run.name, run.tests)
		}
	}
	c.f.mu.Unlock()
	if checks != 1 || rep.AloneChecks != 1 {
		t.Errorf("got %d alone checks of TestB and Report.AloneChecks %d, want 1 and 1", checks, rep.AloneChecks)
	}
}

// TestRunAloneSoloBroken checks that a test that could not be recorded and also fails its alone
// check with no mutant active is not run alone to evaluate mutants, with a warning (treated like a
// test that fails alone). A unit that uses it runs its other tests alone, and then all tests of the
// test source together in one process. Units that do not use that test only run tests alone.
func TestRunAloneSoloBroken(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].soloBroken = true // TestB: fails only when run alone
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	rep, got := c.run()
	res := byName(got)
	if r := res["Pos >→<"]; r.Status != Killed || r.KilledBy != "TestB" {
		t.Errorf("Pos >→<: %s(%s), want Killed(TestB)", r.Status, r.KilledBy)
	}
	if l := c.f.launches("Pos >→<"); !slices.Equal(l, []string{"TestA", "*"}) {
		t.Errorf("Pos >→< launches %v, want [TestA *] (the test that passes alone, then all tests together, once)", l)
	}
	if r := res["Pos >→<"]; r.Narrowed {
		t.Errorf("Pos >→<: Narrowed although all tests ran together")
	}
	if l := c.f.launches("Neg <→>"); !slices.Equal(l, []string{"TestC"}) {
		t.Errorf("Neg <→> launches %v, want [TestC] (units that do not use TestB still run tests alone)", l)
	}
	if want := aloneFailureWarning("example.com/inf", "TestB", false); !slices.Equal(rep.Warnings, []string{want}) {
		t.Errorf("Warnings = %q, want %q", rep.Warnings, want)
	}
}

// TestRunAloneNarrowed checks which verdicts say that covering tests were left out, if TestD is left
// out (it infects no mutant) and TestE fails alone, so that all tests, including TestD, are run
// together for the mutants that survive TestV: only the verdict that TestV reaches by itself.
func TestRunAloneNarrowed(t *testing.T) {
	parallelRun(t)
	all := []string{"Pos >→<", "Pos >→<=", "Pos >→>=", "Pos >→==", "Pos >→!="}
	c := newFakeEnv(t, stateModule, map[string][]*fakeTest{"example.com/st": {
		{name: "TestD", covers: []string{"Pos"}, weak: true, uninfected: all},
		{name: "TestE", covers: []string{"Pos"}, alone: true, hang: []string{"Pos >→<"}, survive: []string{"Pos >→<=", "Pos >→!="}},
		{name: "TestV", covers: []string{"Pos"}, survive: []string{"Pos >→<", "Pos >→<=", "Pos >→>=", "Pos >→!="}},
	}})
	_, got := c.run()
	res := byName(got)
	for name, want := range map[string]string{
		"Pos >→==": "Killed(TestV) true",
		"Pos >→>=": "Killed(TestE) false",
		"Pos >→<":  "Timeout() false",
		"Pos >→<=": "Survived() false",
		"Pos >→!=": "Survived() false",
	} {
		r := res[name]
		if v := fmt.Sprintf("%s(%s) %v", r.Status, r.KilledBy, r.Narrowed); v != want {
			t.Errorf("%s: %s, want %s", name, v, want)
		}
	}
}

// TestRunAloneSoloBrokenOnly checks that mutants covered only by a test that is unstable when run
// alone do not become Killed regardless of the mutation (if the set to run together were just that
// test, the launch would be the same as the alone check that failed with no mutant active). All
// tests run together, so the baseline run backs the verdict.
func TestRunAloneSoloBrokenOnly(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][2].soloBroken = true // TestC: fails only when run alone
	world["example.com/inf"][2].weak = true       // detects no mutant of Neg
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	_, got := c.run()
	for name, r := range byName(got) {
		if strings.HasPrefix(name, "Neg ") && r.Status != Survived {
			t.Errorf("%s: %s(%s), want Survived (TestC fails only when run alone and detects no mutation)", name, r.Status, r.KilledBy)
		}
	}
}

// TestRunAloneCacheTogether checks that a verdict obtained by running all tests together is not
// reused by a run that evaluates with tests run alone (Killed has a different meaning, and a cached
// run must match --no-cache). While TestE fails alone, all tests run together after the others have
// passed alone, and with Pos >→>= V fails in the state that D dirtied: Killed(TestV). Once TestE is
// fixed, tests run alone, and every test passes alone: Survived.
func TestRunAloneCacheTogether(t *testing.T) {
	parallelRun(t)
	world := func(broken bool) map[string][]*fakeTest {
		return map[string][]*fakeTest{
			"example.com/st": {
				{name: "TestD", covers: []string{"Pos"}, weak: true, dirtiesUnder: []string{"Pos >→>="}},
				{name: "TestE", covers: []string{"Pos"}, weak: true, alone: broken},
				{name: "TestV", covers: []string{"Pos"}, weak: true, failsIfDirty: true},
			},
		}
	}
	c := newFakeEnv(t, stateModule, world(true))
	_, got := c.run()
	if r := byName(got)["Pos >→>="]; r.Status != Killed || r.KilledBy != "TestV" {
		t.Fatalf("TestE fails alone: Pos >→>=: %s(%s), want Killed(TestV) (all tests run together)", r.Status, r.KilledBy)
	}
	// Fix only the function TestE (TestD and TestV do not change, so stage 2 could reuse
	// Killed(TestV)).
	c.f.test("example.com/st", "TestE").alone = false
	c.edit("st_test.go", "func TestE(t *testing.T) {}", "func TestE(t *testing.T) { _ = 1 }")
	_, cached := c.run()
	fresh := newFakeEnv(t, stateModule, world(false))
	fresh.cacheDir = ""
	_, want := fresh.run()
	if g, w := byName(cached)["Pos >→>="], byName(want)["Pos >→>="]; g.Status != w.Status || g.Status != Survived {
		t.Errorf("after fixing TestE: with the cache %s(%s, reused %v), with --no-cache %s; want Survived for both",
			g.Status, g.KilledBy, g.Reused, w.Status)
	}
}

// TestRunAloneIsolatedFailure checks that a test that fails alone (TestAlone, which covers Pos and
// detects all its mutants) does not change how the other tests are used: they are recorded and run
// alone, one at a time. Only a mutant that TestAlone covers and that survives them (Pos >→>=) is
// also evaluated by running all tests together. TestAlone itself is neither recorded nor run alone.
func TestRunAloneIsolatedFailure(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].survive = []string{"Pos >→>="} // TestB
	world["example.com/inf"] = append(world["example.com/inf"], &fakeTest{name: "TestAlone", covers: []string{"Pos"}, alone: true})
	c := newFakeEnv(t, infModule, world)
	c.isolate = true
	c.cacheDir = ""
	rep, got := c.run()
	res := byName(got)
	all := []string{"TestA", "TestB", "TestC", "TestAlone"}
	for _, tc := range []struct {
		name, killedBy string
		launches       []string
		together       bool
		tests          []string
	}{
		{"Pos >→<", "TestB", []string{"TestA", "TestB"}, false, all},
		{"Pos >→>=", "TestAlone", []string{"TestA", "TestB", "*"}, true, all},
		{"Neg <→>", "TestC", []string{"TestC"}, false, []string{"TestC"}},
	} {
		r := res[tc.name]
		if r.Status != Killed || r.KilledBy != tc.killedBy || len(r.together) > 0 != tc.together || !slices.Equal(r.Tests, tc.tests) {
			t.Errorf("%s: %s(%s), together %v, Tests %v; want Killed(%s), %v, %v", tc.name, r.Status, r.KilledBy, r.together, r.Tests, tc.killedBy, tc.together, tc.tests)
		}
		if l := c.f.launches(tc.name); !slices.Equal(l, tc.launches) {
			t.Errorf("%s launches %v, want %v", tc.name, l, tc.launches)
		}
	}
	if rep.RecordRuns != 3*recordPasses || rep.AloneChecks != 0 || slices.Contains(c.f.records, "example.com/inf TestAlone") {
		t.Errorf("got %d recordings (%q) and %d alone checks, want %d, without TestAlone, and 0", rep.RecordRuns, c.f.records, rep.AloneChecks, 3*recordPasses)
	}
}

// TestRunAloneIsolatedFailureReuse checks that a verdict from tests run alone is still reused after
// another test that covers the mutant starts to fail alone, and that a verdict of the test that now
// fails alone is not: its launch alone would fail regardless of the mutation.
func TestRunAloneIsolatedFailureReuse(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].survive = []string{"Pos >→>="} // TestB
	world["example.com/inf"] = append(world["example.com/inf"], &fakeTest{name: "TestD", covers: []string{"Pos"}})
	module := maps.Clone(infModule)
	module["inf_test.go"] += "\nfunc TestD(t *testing.T) {}\n"
	c := newFakeEnv(t, module, world)
	if _, got := c.run(); byName(got)["Pos >→<"].KilledBy != "TestB" || byName(got)["Pos >→>="].KilledBy != "TestD" {
		t.Fatalf("first run: Pos >→< killed by %q and Pos >→>= by %q, want TestB and TestD", byName(got)["Pos >→<"].KilledBy, byName(got)["Pos >→>="].KilledBy)
	}
	c.f.test("example.com/inf", "TestD").alone = true
	c.edit("inf_test.go", "func TestA(t *testing.T) {}", "func TestA(t *testing.T) { _ = 1 }") // keeps stage 1 from reusing everything
	c.f.takeRuns()
	_, got := c.run()
	if r := byName(got)["Pos >→<"]; !r.Reused || r.Status != Killed || len(r.together) != 0 {
		t.Errorf("Pos >→<: %s(%s), reused %v, together %v; want Killed(TestB), true, false", r.Status, r.KilledBy, r.Reused, r.together)
	}
	if r := byName(got)["Pos >→>="]; r.Reused || r.Status != Killed || r.KilledBy != "TestD" || len(r.together) == 0 {
		t.Errorf("Pos >→>=: %s(%s), reused %v, together %v; want Killed(TestD), false, true", r.Status, r.KilledBy, r.Reused, r.together)
	}
	// The verdict of the run of all tests depends on all of them, so it is made again although TestD,
	// which fails in it, has not changed.
	c.edit("inf_test.go", "{ _ = 1 }", "{ _ = 2 }")
	if _, got := c.run(); byName(got)["Pos >→>="].Reused || !byName(got)["Pos >→<"].Reused {
		t.Errorf("third run: Pos >→>= reused %v and Pos >→< %v, want false and true", byName(got)["Pos >→>="].Reused, byName(got)["Pos >→<"].Reused)
	}
}

// TestRunTogetherReuse checks that the verdicts of a second run, which may reuse those of the first
// one, are the same as without a cache if what changes in between changes which tests are run alone
// and which together for b.Pos, or what they do when run together. The code of b.Pos never changes.
// The tests of a and b cover it. Most of them detect nothing by themselves, but with Pos >→< active,
// TestLeave leaves something behind that makes TestFind fail if both run in one process.
func TestRunTogetherReuse(t *testing.T) {
	parallelRun(t)
	const a, b = "example.com/tog/a", "example.com/tog/b"
	module := map[string]string{
		"go.mod":      "module example.com/tog\n\ngo 1.22\n",
		"b/b.go":      "package b\n\nfunc Pos(x int) bool { return x > 0 }\n",
		"b/more.go":   "package b\n\nfunc more() {}\n",
		"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestLeave(t *testing.T) {}\n\nfunc TestFind(t *testing.T) {}\n",
		"a/a.go":      "package a\n\nimport _ \"example.com/tog/b\"\n",
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestLeave(t *testing.T) {}\n\nfunc TestFind(t *testing.T) {}\n",
	}
	// leave and find name the package of the test that they change.
	leave := func(w map[string][]*fakeTest, pkg string) *fakeTest { return w[pkg][0] }
	find := func(w map[string][]*fakeTest, pkg string) *fakeTest { return w[pkg][1] }
	world := func(setup func(map[string][]*fakeTest)) map[string][]*fakeTest {
		w := map[string][]*fakeTest{}
		for _, pkg := range []string{a, b} {
			pos := strings.TrimPrefix(b+".Pos", pkg+".") //nolint:gocritic // The order is right: "b.Pos" loses the prefix in package b only.
			w[pkg] = []*fakeTest{
				{name: "TestLeave", covers: []string{pos}, weak: true, dirtiesUnder: []string{pos + " >→<"}},
				{name: "TestFind", covers: []string{pos}, weak: true, failsIfDirty: true},
			}
		}
		setup(w)
		return w
	}
	code := []string{"b/more.go", "func more() {}", "func more() { _ = 1 }"}
	for _, tc := range []struct {
		name          string
		cross         bool
		first, second func(map[string][]*fakeTest) // the second one is called after the first one
		edit          []string                     // file, old text, new text
		want          string                       // verdicts of the two runs
		reused        bool
	}{
		{
			name:   "nothing that matters",
			first:  func(w map[string][]*fakeTest) { find(w, b).alone = true },
			second: func(map[string][]*fakeTest) {},
			edit:   code, want: "Killed(TestFind) Killed(TestFind)", reused: true,
		},
		{
			name:   "the test that detects the mutant alone stops covering it",
			first:  func(w map[string][]*fakeTest) { leave(w, b).weak, find(w, b).alone = false, true },
			second: func(w map[string][]*fakeTest) { leave(w, b).covers, leave(w, b).dirtiesUnder = nil, nil },
			edit:   code, want: "Killed(TestLeave) Survived()",
		},
		{
			name:   "the test on which the failing test depends is changed",
			first:  func(w map[string][]*fakeTest) { find(w, b).alone = true },
			second: func(w map[string][]*fakeTest) { leave(w, b).dirtiesUnder = nil },
			edit:   []string{"b/b_test.go", "func TestLeave(t *testing.T) {}", "func TestLeave(t *testing.T) { _ = 1 }"}, want: "Killed(TestFind) Survived()",
		},
		{
			name:   "a test starts to fail alone",
			first:  func(map[string][]*fakeTest) {},
			second: func(w map[string][]*fakeTest) { find(w, b).alone = true },
			edit:   code, want: "Survived() Killed(TestFind)",
		},
		{
			name:  "a test of another package starts to fail alone, and one of this package stops",
			cross: true,
			first: func(w map[string][]*fakeTest) { find(w, b).alone, leave(w, b).dirtiesUnder = true, nil },
			second: func(w map[string][]*fakeTest) {
				find(w, b).alone, find(w, a).alone = false, true
			},
			edit: code, want: "Survived() Killed(" + a + ".TestFind)",
		},
	} {
		verdict := func(step string, rep *Report) MutantResult {
			i := slices.IndexFunc(rep.Results, func(r MutantResult) bool { return mutantName(r.Mutant) == "Pos >→<" })
			if i < 0 {
				t.Fatalf("%s, %s: no result for Pos >→<", tc.name, step)
			}
			return rep.Results[i]
		}
		run := func(c *fakeEnv) *Report {
			c.f.list = memoList(realToolchain{}.listDeps)
			cfg := c.config("./...")
			cfg.CrossPackage = tc.cross
			rep, _ := c.runConfig(cfg)
			return rep
		}
		both := func(w map[string][]*fakeTest) { tc.first(w); tc.second(w) }
		c := newFakeEnv(t, module, world(tc.first))
		first := verdict("first run", run(c))
		c.edit(tc.edit[0], tc.edit[1], tc.edit[2])
		for pkg, tests := range world(both) {
			c.f.pkgs[pkg].tests = tests
		}
		second := verdict("second run", run(c))
		fresh := newFakeEnv(t, module, world(both))
		fresh.cacheDir = ""
		third := verdict("without a cache", run(fresh))
		got := fmt.Sprintf("%s(%s) %s(%s)", first.Status, first.KilledBy, second.Status, second.KilledBy)
		if got != tc.want || second.Reused != tc.reused {
			t.Errorf("%s: %s, reused %v; want %s, %v", tc.name, got, second.Reused, tc.want, tc.reused)
		}
		if second.Status != third.Status || second.KilledBy != third.KilledBy {
			t.Errorf("%s: %s(%s) without a cache", tc.name, third.Status, third.KilledBy)
		}
	}
}

// TestRunAloneNoInfection checks that --no-infection runs all covering tests alone, one at a time,
// after their alone checks with no mutant active. Nothing is recorded.
func TestRunAloneNoInfection(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].uninfected = []string{"Pos >→<"} // has no effect, since nothing is recorded
	c := newFakeEnv(t, infModule, world)
	c.isolate = true
	c.cacheDir = ""
	cfg := c.config()
	cfg.NoInfection = true
	rep, got := c.runConfig(cfg)
	if r := byName(got)["Pos >→<"]; r.Status != Killed || r.KilledBy != "TestB" || r.Narrowed {
		t.Errorf("Pos >→<: %s(%s), Narrowed %v, want Killed(TestB), false", r.Status, r.KilledBy, r.Narrowed)
	}
	if l := c.f.launches("Pos >→<"); !slices.Equal(l, []string{"TestA", "TestB"}) {
		t.Errorf("Pos >→< launches %v, want [TestA TestB] (all of them, one at a time)", l)
	}
	if rep.RecordRuns != 0 || rep.AloneChecks != 3 {
		t.Errorf("got %d recordings and %d alone checks, want 0 and 3 (one per test)", rep.RecordRuns, rep.AloneChecks)
	}
}

// TestRunAloneKilledByLaunched checks that when a launch of a single test fails, KilledBy is the
// test that was run, whatever name the first "--- FAIL:" in the output has (if the output of go
// test in a child process started by the test is mixed in, the name of another test appears).
func TestRunAloneKilledByLaunched(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].failName = "TestChild" // when TestB fails, the failure of TestChild in a child process is printed first
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	_, got := c.run()
	if r := byName(got)["Pos >→<"]; r.Status != Killed || r.KilledBy != "TestB" {
		t.Errorf("Pos >→<: %s(%s), want Killed(TestB)", r.Status, r.KilledBy)
	}
}
