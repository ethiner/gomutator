package runner

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
	"github.com/ethiner/gomutator/internal/instrument"
)

// This file tests running several tests of a mutant in one process (evaluator.nextBatch): which tests a batch
// has, and that a launch of several tests never settles anything but that they pass.

// batchMutant is the mutant that the tests of this file look at.
const batchMutant = "Pos >→>="

// onlyWith returns the other mutants of Pos in contendedModule, so that a test with these in fakeTest.survive
// detects only batchMutant.
func onlyWith() []string { return []string{"Pos >→<", "Pos >→<=", "Pos >→==", "Pos >→!="} }

// batchNote is a part of the warning of batchOnlyWarning about batchMutant.
func batchNote(tests string) string {
	return "only when several tests ran together in one process, and not when each test ran alone. They are reported as Survived, but go test, which runs all tests in one process, may detect them: 1:\n  con.go:3:33 ROR > → >= in func Pos (" + tests + ")"
}

// TestRunBatch checks the launches and the verdict of one mutant, whatever the first launch of several tests does.
// They are the same with other mutants running at the same time.
func TestRunBatch(t *testing.T) {
	passes := func(name string) *fakeTest { return &fakeTest{name: name, covers: []string{"Pos"}, weak: true} }
	detects := func(name string) *fakeTest {
		return &fakeTest{name: name, covers: []string{"Pos"}, survive: onlyWith()}
	}
	dirties := func(name string) *fakeTest {
		return &fakeTest{name: name, covers: []string{"Pos"}, weak: true, dirtiesUnder: []string{batchMutant}}
	}
	with := func(f *fakeTest, set func(f *fakeTest)) *fakeTest { set(f); return f }
	dirtyFails := func(name string) *fakeTest {
		return with(passes(name), func(f *fakeTest) { f.failsIfDirty = true })
	}
	for _, tt := range []struct {
		name     string
		tests    []*fakeTest // in the order of the source; they all take the same time
		launches string
		want     string // verdict(KilledBy, KilledBySub)
		warning  string // a part of the only warning; empty if there is none
	}{
		{"all pass", []*fakeTest{passes("TestA"), passes("TestB"), passes("TestC")}, "TestA,TestB,TestC", "Survived(, )", ""},
		{"one test", []*fakeTest{detects("TestA")}, "TestA TestA", "Killed(TestA, )", ""},
		// The test that failed is run again alone, and only once. The other tests are not run any more.
		{"one fails", []*fakeTest{passes("TestA"), detects("TestB"), passes("TestC")}, "TestA,TestB,TestC TestB", "Killed(TestB, )", ""},
		{"a subtest fails", []*fakeTest{passes("TestA"), with(detects("TestB"), func(f *fakeTest) { f.failSub = "TestB/x/y" })},
			"TestA,TestB TestB", "Killed(TestB, TestB/x/y)", ""},
		// The line can come from a child process that runs another test binary.
		{"a subtest of another test fails", []*fakeTest{passes("TestA"), with(detects("TestB"), func(f *fakeTest) { f.failSub = "TestBig/x" })},
			"TestA,TestB TestB", "Killed(TestB, )", ""},
		// If the output does not name a test of the batch, they are all run one at a time.
		{"unknown name", []*fakeTest{passes("TestA"), with(detects("TestB"), func(f *fakeTest) { f.failName = "TestChild" }), passes("TestC")},
			"TestA,TestB,TestC TestA TestB TestB", "Killed(TestB, )", ""},
		{"no name", []*fakeTest{passes("TestA"), with(detects("TestB"), func(f *fakeTest) { f.silent = true }), passes("TestC")},
			"TestA,TestB,TestC TestA TestB TestB", "Killed(TestB, )", ""},
		// The mutation makes TestA leave something behind that makes TestB fail. This happens again (the third
		// launch of the batch), so it is not due to the load, but it is no verdict either. The others go on.
		{"fails only in the batch", []*fakeTest{dirties("TestA"), dirtyFails("TestB"), passes("TestC")},
			"TestA,TestB,TestC TestB TestB TestB TestA,TestB,TestC TestA,TestC", "Survived(, )", batchNote("TestB")},
		{"fails only in the batch, and another test detects the mutant", []*fakeTest{dirties("TestA"), dirtyFails("TestB"), detects("TestC")},
			"TestA,TestB,TestC TestB TestB TestB TestA,TestB,TestC TestA,TestC TestC", "Killed(TestC, )", ""},
		{"2 batches fail", []*fakeTest{dirties("TestA"), dirtyFails("TestB"), dirtyFails("TestC"), passes("TestD")},
			"TestA,TestB,TestC,TestD TestB TestB TestB TestA,TestB,TestC,TestD TestA,TestC,TestD TestC TestC TestC TestA,TestC,TestD TestA TestD",
			"Survived(, )", batchNote("TestB; TestC")},
		{"fails only in the batch, without a name", []*fakeTest{dirties("TestA"), with(dirtyFails("TestB"), func(f *fakeTest) { f.silent = true })},
			"TestA,TestB TestA TestB TestA,TestB", "Survived(, )", batchNote("one of 2 tests: TestA, TestB")},
		// A batch that is stopped at its limit does not tell which test it was.
		{"hangs", []*fakeTest{passes("TestA"), {name: "TestB", covers: []string{"Pos"}, survive: onlyWith(), hang: []string{batchMutant}}, passes("TestC")},
			"TestA,TestB,TestC TestA TestB", "Timeout(, )", ""},
		{"hangs only in the batch", []*fakeTest{dirties("TestA"), with(passes("TestB"), func(f *fakeTest) { f.hangsIfDirty = true }), passes("TestC"), passes("TestD")},
			"TestA,TestB,TestC,TestD TestA TestB TestC TestD TestA,TestB,TestC,TestD", "Survived(, )", batchNote("one of 4 tests: TestA, TestB, TestC, …")},
		{"hangs only in the batch, and another test detects the mutant", []*fakeTest{dirties("TestA"), with(passes("TestB"), func(f *fakeTest) { f.hangsIfDirty = true }), detects("TestC")},
			"TestA,TestB,TestC TestA TestB TestC TestC TestC", "Killed(TestC, )", ""}, // the first failure may be due to the stopped launch
	} {
		for _, parallel := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s, parallel %d", tt.name, parallel), func(t *testing.T) {
				parallelRun(t)
				tests := []*fakeTest{}
				for _, f := range tt.tests {
					c := *f
					tests = append(tests, &c)
				}
				c := newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: tests})
				c.cacheDir = ""
				cfg := c.config()
				cfg.Parallel = parallel
				rep, got := c.runConfig(cfg)
				r := byName(got)[batchMutant]
				if v := fmt.Sprintf("%s(%s, %s)", r.Status, r.KilledBy, r.KilledBySub); v != tt.want {
					t.Errorf("got %s, want %s", v, tt.want)
				}
				if l := strings.Join(c.f.allLaunches(batchMutant), " "); l != tt.launches {
					t.Errorf("launches:\n got %s\nwant %s", l, tt.launches)
				}
				if tt.warning == "" && len(rep.Warnings) != 0 || tt.warning != "" && (len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], tt.warning)) {
					t.Errorf("warnings %q, want only one with %q (none if empty)", rep.Warnings, tt.warning)
				}
			})
		}
	}
}

// TestRunBatchConfirm is TestRunConfirm with batches: a launch of several tests that does not pass only makes
// the mutant a suspect, like a launch that others may have disturbed. If the batch passes when it is run again,
// what happened before counts as such a disturbance, and not as something that the mutation does.
func TestRunBatchConfirm(t *testing.T) {
	const both = "TestA,TestB"
	const warned = "(iteration order of a map, time, random numbers):\n  "
	const unclear = "several tests in one process (1 time)"
	for _, tt := range []struct {
		script   string // what TestA does, launch by launch (fakeTest.script); after that it passes
		launches string
		want     string
		warning  string
	}{
		{"FF", both + " TestA", "Killed(TestA)", ""},
		{"FPPF", both + " TestA TestA TestA", "Killed(TestA)", ""},
		{"F", both + " TestA TestA TestA " + both + " TestB", "Survived()", warned + "TestA (1 time)"},
		{"FPPPF", both + " TestA TestA TestA " + both + " TestB", "Survived()", batchNote("TestA")},
		{"FPF", both + " TestA TestA", "Killed(TestA)", ""},
		{"FS", both + " TestA TestA TestA TestA TestB", "Survived()", warned + "TestA (1 time)"},
		{"FSF", both + " TestA TestA TestA TestA TestA TestB", "Survived()", warned + "TestA (1 time)"},
		{"FSS", both + " TestA TestA", "Timeout()", ""},
		{"S", both + " TestA TestB " + both, "Survived()", warned + unclear},
		{"SPS", both + " TestA TestB " + both, "Survived()", batchNote("one of 2 tests: TestA, TestB")},
		{"SS", both + " TestA TestA TestA TestA TestB " + both, "Survived()", warned + "TestA (1 time)\n  " + unclear},
		{"SSS", both + " TestA TestA", "Timeout()", ""},
		// The launch before the one that failed was stopped, so the failure may be due to what that left behind.
		{"SFF", both + " TestA TestA TestA TestA TestA TestB " + both, "Survived()", warned + "TestA (1 time)\n  " + unclear},
		{"SFFF", both + " TestA TestA TestA", "Killed(TestA)", ""},
	} {
		for _, parallel := range []int{1, 2} {
			t.Run(fmt.Sprintf("parallel %d %q", parallel, tt.script), func(t *testing.T) {
				parallelRun(t)
				c := newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: {
					{name: "TestA", covers: []string{"Pos"}, script: map[string]string{batchMutant: tt.script}, weak: true},
					{name: "TestB", covers: []string{"Pos"}, weak: true},
				}})
				c.cacheDir = ""
				cfg := c.config()
				cfg.Parallel = parallel
				rep, got := c.runConfig(cfg)
				r := byName(got)[batchMutant]
				if v := fmt.Sprintf("%s(%s)", r.Status, r.KilledBy); v != tt.want {
					t.Errorf("got %s, want %s", v, tt.want)
				}
				// Passes of TestA while others were running, or in a batch, are made again for the other
				// mutants, but not for this one: it has passed alone.
				if l := strings.Join(c.f.allLaunches(batchMutant), " "); l != tt.launches {
					t.Errorf("launches:\n got %s\nwant %s", l, tt.launches)
				}
				if tt.warning == "" && len(rep.Warnings) != 0 || tt.warning != "" && (len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], tt.warning)) {
					t.Errorf("warnings %q, want only one with %q (none if empty)", rep.Warnings, tt.warning)
				}
			})
		}
	}
}

// TestRunBatchLoner checks tests that do not get along in one process whatever the mutation: TestC fails after
// TestA unless TestB, which is not infected by any mutant and therefore not run, comes in between. TestC is run
// alone from then on, also for the mutants of the same round, and no warning blames a mutant.
func TestRunBatchLoner(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: {
		{name: "TestA", covers: []string{"Pos"}, weak: true, dirties: true},
		{name: "TestB", covers: []string{"Pos"}, weak: true, cleans: true, uninfected: append(onlyWith(), batchMutant)},
		{name: "TestC", covers: []string{"Pos"}, weak: true, failsIfDirty: true},
		{name: "TestD", covers: []string{"Pos"}, weak: true},
	}})
	c.cacheDir = ""
	rep, got := c.run()
	if rep.Count(Survived) != 5 || len(got) != 10 || len(rep.Warnings) != 0 {
		t.Errorf("%d of %d mutants Survived, warnings %q; want the 5 of Pos, and none", rep.Count(Survived), len(got), rep.Warnings)
	}
	if l := strings.Join(c.f.allLaunches("Pos >→<"), " "); l != "TestA,TestC,TestD TestC TestC TestC TestA,TestC,TestD TestA,TestD" {
		t.Errorf("first mutant: launches %s", l)
	}
	if l := strings.Join(c.f.allLaunches("Pos >→!="), " "); l != "TestA,TestC,TestD TestA,TestD TestC" {
		t.Errorf("last mutant: launches %s, want TestA,TestC,TestD TestA,TestD TestC", l)
	}
	checks := 0
	for _, b := range c.f.baselines {
		if b.args == "-test.run=^(TestA|TestC|TestD)$ -test.failfast" {
			checks++
		}
	}
	if checks != 2 {
		t.Errorf("the batch was run %d times with no mutant active, want 2", checks)
	}
}

// TestRunBatchQuiet checks that a pass in a batch never counts as one with nothing else running, not even with
// --parallel 1. A contended test (here, one that failed in the coverage measurement) runs alone, so that its pass
// counts.
func TestRunBatchQuiet(t *testing.T) {
	parallelRun(t)
	all := []string{"TestA", "TestB", "TestC"}
	for _, tt := range []struct {
		flaky, isolate bool
		launches       string
		quiet          []string
	}{
		{false, false, "TestA,TestB,TestC", nil},
		{false, true, "TestA TestB TestC", all},
		{true, false, "TestA,TestC TestB", []string{"TestB"}},
		{true, true, "TestA TestB TestC", all},
	} {
		c := newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: {
			{name: "TestA", covers: []string{"Pos"}, weak: true},
			{name: "TestB", covers: []string{"Pos"}, weak: true, coverFlaky: tt.flaky},
			{name: "TestC", covers: []string{"Pos"}, weak: true},
		}})
		c.isolate = tt.isolate
		want := map[string][]string{}
		for _, m := range append(onlyWith(), batchMutant) {
			if tt.quiet != nil {
				want[m] = tt.quiet
			}
		}
		got := c.quietTests(c.config())
		maps.DeleteFunc(got, func(_ string, tests []string) bool { return len(tests) == 0 })
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%+v: tests that passed with nothing else running: %q, want %q", tt, got, want)
		}
		if l := strings.Join(c.f.allLaunches(batchMutant), " "); l != tt.launches {
			t.Errorf("%+v: launches %s", tt, l)
		}
	}
}

// TestRunBatchContended checks that a test that is known to be contended is not put into a batch, and that if it
// was in one that failed, the batch is not run again to find out why: TestA fails once each with two mutants of
// the same round, and TestB has failed in the coverage measurement.
func TestRunBatchContended(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: {
		{name: "TestA", covers: []string{"Pos"}, weak: true, script: map[string]string{"Pos >→<": "F", "Pos >→>=": "F"}},
		{name: "TestB", covers: []string{"Pos"}, weak: true, coverFlaky: true},
		{name: "TestC", covers: []string{"Pos"}, weak: true},
	}})
	c.cacheDir = ""
	cfg := c.config()
	cfg.Parallel = 2
	rep, _ := c.runConfig(cfg)
	const both = "TestA,TestC"
	// The passes of TestB while others were running are made again.
	for m, want := range map[string]string{
		"Pos >→<":  both + " TestA TestA TestA " + both + " TestB TestC TestB",
		"Pos >→>=": both + " TestA TestA TestA TestB TestC TestB",
	} {
		if l := strings.Join(c.f.allLaunches(m), " "); l != want {
			t.Errorf("%s:\n got %s\nwant %s", m, l, want)
		}
	}
	if len(rep.Warnings) == 0 || !strings.Contains(strings.Join(rep.Warnings, "\n"), "TestA (2 times)") {
		t.Errorf("warnings %q, want one with TestA (2 times)", rep.Warnings)
	}
}

// TestRunBatchRecheck checks that a pass in a batch is made again alone if the test turns out to be contended
// later, even with --parallel 1: here, because TestA fails once with the last mutant.
func TestRunBatchRecheck(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: {
		{name: "TestA", covers: []string{"Pos"}, weak: true, script: map[string]string{"Pos >→!=": "F"}},
		{name: "TestB", covers: []string{"Pos"}, weak: true},
	}})
	c.cacheDir = ""
	c.run()
	if l := strings.Join(c.f.allLaunches("Pos >→<"), " "); l != "TestA,TestB TestA" {
		t.Errorf("Pos >→<: launches %s, want TestA,TestB TestA", l)
	}
}

// TestRunBatchStages checks that the fast tests come before the slow ones (batchTime), although within a launch,
// the tests run in the order of the source, and that the limits are those of all tests of the launch.
func TestRunBatchStages(t *testing.T) {
	parallelRun(t)
	for _, tt := range []struct {
		timeout        time.Duration
		launches       string
		limits, hits   []int64 // for each launch, in milliseconds, and in hits
		firstHitMillis int64
	}{
		// 3 × 0.07s + 5s, and 3 × 5s + 5s. The limit of hits applies after 1/16 of the time limit.
		{0, "TestCFast,TestDFast TestASlow,TestBMid", []int64{5210, 20000}, []int64{70000, 30000}, 325},
		// --timeout is for one test.
		{2550 * time.Millisecond, "TestCFast,TestDFast TestASlow,TestBMid", []int64{5100, 5100}, []int64{70000, 0}, 318},
		{time.Hour, "TestCFast,TestDFast TestASlow,TestBMid", []int64{5210, 20000}, []int64{70000, 30000}, 325},
	} {
		module := maps.Clone(fastModule)
		module["f_test.go"] += "\nfunc TestDFast(t *testing.T) {}\n"
		hits := func(n int64) map[string][]int64 { return map[string][]int64{"F >→>=": {n, n}} }
		c := newFakeEnv(t, module, map[string][]*fakeTest{"example.com/fast": {
			{name: "TestASlow", covers: []string{"F"}, took: 3 * time.Second, weak: true, hits: hits(100)},
			{name: "TestBMid", covers: []string{"F"}, took: 2 * time.Second, weak: true, hits: hits(200)},
			{name: "TestCFast", covers: []string{"F"}, took: 30 * time.Millisecond, weak: true, hits: hits(300)},
			{name: "TestDFast", covers: []string{"F"}, took: 40 * time.Millisecond, weak: true, hits: hits(400)},
		}})
		c.cacheDir = ""
		cfg := c.config()
		cfg.Timeout = tt.timeout
		c.runConfig(cfg)
		var launches []string
		var limits, hitLimits []int64
		for _, r := range c.f.runs {
			if strings.HasSuffix(r.name, ":>→>=") {
				if len(launches) == 0 && r.hitTime.Milliseconds() != tt.firstHitMillis {
					t.Errorf("--timeout %v: the limit of hits applies after %v, want %d ms", tt.timeout, r.hitTime, tt.firstHitMillis)
				}
				launches = append(launches, r.tests)
				limits = append(limits, r.limit.Milliseconds())
				hitLimits = append(hitLimits, r.hits)
			}
		}
		if l := strings.Join(launches, " "); l != tt.launches || !slices.Equal(limits, tt.limits) || !slices.Equal(hitLimits, tt.hits) {
			t.Errorf("--timeout %v: launches %s, limits %v, hits %v; want %s, %v, %v", tt.timeout, l, limits, hitLimits, tt.launches, tt.limits, tt.hits)
		}
	}
}

// TestRunBatchHitLimit checks that a batch that exceeds its limit of hits settles nothing: the Timeout, and what
// is saved about it, is that of the test alone. If a test of the batch has no complete recordings, the sum of
// the hits is not known, so there is no such limit.
func TestRunBatchHitLimit(t *testing.T) {
	parallelRun(t)
	for _, tt := range []struct {
		recordFail bool
		launches   string // with the limits of hits
	}{
		{false, "TestA,TestB=60000 TestA=10000 TestB=50000 TestB=50000"},
		{true, "TestA,TestB=0 TestA=0 TestB=50000 TestB=50000"},
	} {
		world := hitWorld(500, 400)
		tests := world["example.com/inf"]
		tests[1].covers, tests[1].weak = []string{"Pos"}, true
		tests[1].hits, tests[0].name, tests[1].name = map[string][]int64{"Pos >→<": {100, 100}}, "TestB", "TestA"
		tests[1].recordFail = tt.recordFail
		c := newFakeEnv(t, infModule, world)
		cfg := c.config()
		s := spy(&cfg)
		_, got := c.runConfig(cfg)
		// The fake lists the tests of a launch in the order of the world.
		if l := strings.ReplaceAll(c.f.hitLimits(), "TestB,TestA", "TestA,TestB"); l != tt.launches {
			t.Errorf("recording failed %v: launches %s, want %s", tt.recordFail, l, tt.launches)
		}
		r := byName(got)["Pos >→<"]
		if r.Status != Timeout || !r.HitLimit {
			t.Errorf("recording failed %v: %s, HitLimit %v; want Timeout, true", tt.recordFail, r.Status, r.HitLimit)
		}
		for _, us := range s.saves {
			for _, u := range us {
				if e := u.Entries[r.Key]; e.Limit != 5*time.Second || e.DefaultLimit != 5*time.Second || !e.HitLimit {
					t.Errorf("recording failed %v: saved %+v, want the limits of a launch of TestB alone (5s)", tt.recordFail, e)
				}
			}
		}
	}
}

// TestRunBatchCache checks that the results with and without --isolate-tests are kept apart, and that
// KilledBySub is saved and comes back in both stages.
func TestRunBatchCache(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].failSub = "TestB/case"
	c := newFakeEnv(t, infModule, world)
	check := func(step string, isolate bool, reused int) {
		t.Helper()
		c.isolate = isolate
		rep, got := c.run()
		if r := byName(got)["Pos >→>="]; rep.Reused != reused || r.Status != Killed || r.KilledBy != "TestB" || r.KilledBySub != "TestB/case" {
			t.Errorf("%s: %d reused, Pos >→>=: %s(%s, %s); want %d, Killed(TestB, TestB/case)", step, rep.Reused, r.Status, r.KilledBy, r.KilledBySub, reused)
		}
	}
	check("first run", false, 0)
	check("again", false, 10)
	check("--isolate-tests", true, 0)
	check("--isolate-tests again", true, 10)
	check("without the flag", false, 10)
	c.edit("inf.go", "x < 0", "x < 0 && true")
	check("after rewriting Neg", false, 5)
}

// TestNextBatch checks that a batch never has a -test.run pattern that is too long, and that every test is in
// exactly one.
func TestNextBatch(t *testing.T) {
	var tests []string
	for i := range 1000 {
		tests = append(tests, fmt.Sprintf("Test%046d", i))
	}
	for _, tt := range []struct {
		took time.Duration // of each test
		want []int         // number of tests of each batch
	}{
		{0, []int{321, 321, 321, 37}},                            // 51 bytes for each test, and 3 more
		{time.Millisecond, []int{100, 321, 321, 258}},            // up to 0.1 seconds, and 1 second
		{30 * time.Millisecond, []int{3, 30, 300, 321, 321, 25}}, // up to 0.1, 1, 10, and 100 seconds
		{2 * time.Second, []int{5, 45, 321, 129, 321, 179}},
	} {
		took := map[string]time.Duration{}
		for _, n := range tests {
			took[n] = tt.took
		}
		v := &evaluator{s: &testSource{cov: &coverage.Map{Durations: took}}}
		e := newEvaluation(v.s, &MutantResult{Status: Pending}, &runUnit{pick: tests}, false)
		var sizes []int
		var all []string
		for !e.done() {
			batch, _ := v.nextBatch(e)
			if n := len(coverage.RunPattern(batch)); n > maxRunPattern {
				t.Fatalf("%v: a pattern of %d bytes, want at most %d", tt.took, n, maxRunPattern)
			}
			for _, n := range batch {
				e.pass(n, 0, false)
			}
			sizes, all = append(sizes, len(batch)), append(all, batch...)
		}
		if !slices.Equal(sizes, tt.want) || !slices.Equal(all, tests) {
			t.Errorf("%v: batches of %v tests, all in order %v; want %v", tt.took, sizes, slices.Equal(all, tests), tt.want)
		}
	}
	// A single name can be longer than that.
	long := []string{"Test" + strings.Repeat("x", maxRunPattern), "TestB"}
	v := &evaluator{s: &testSource{cov: &coverage.Map{}}}
	e := newEvaluation(v.s, &MutantResult{Status: Pending}, &runUnit{pick: long}, false)
	if b, _ := v.nextBatch(e); len(b) != 1 {
		t.Errorf("a name of %d bytes: a batch of %d tests, want 1", len(long[0]), len(b))
	}
}

// TestBatchOnlyWarning checks that the warning only names mutants that are Survived in the end, and not too many.
func TestBatchOnlyWarning(t *testing.T) {
	result := func(line int, st Status, tests ...string) MutantResult {
		r := MutantResult{Status: st, batchOnly: tests}
		r.Mutant = instrument.Mutant{Scope: "func F"}
		r.Mutator, r.Original, r.Replacement, r.Pos.Filename, r.Pos.Line, r.Pos.Column = "ROR", ">", ">=", "a.go", line, 2
		return r
	}
	if w := batchOnlyWarning("p", []MutantResult{result(1, Survived), result(2, Killed, "TestA"), result(3, Pending, "TestA")}); w != "" {
		t.Errorf("no Survived: %q, want no warning", w)
	}
	var rs []MutantResult
	for i := range maxListed + 2 {
		rs = append(rs, result(i+1, Survived, "TestA"))
	}
	w := batchOnlyWarning("p", rs)
	if !strings.Contains(w, "may detect them: 7:\n  a.go:1:2 ROR > → >= in func F (TestA)\n  a.go:2:2 ") || !strings.Contains(w, "a.go:5:2") || strings.Contains(w, "a.go:6:2") || !strings.HasSuffix(w, "\n  and 2 more") {
		t.Errorf("got %q", w)
	}
}

// quickTimes runs the real go command and test binaries, but reports 1ms for each run with no mutant active that
// is timed. Those times include the start of the process, which can take more than half of batchTime on a loaded
// machine, and then two tests no longer go into the same batch.
type quickTimes struct{ realToolchain }

func (q quickTimes) measure(ctx context.Context, bin, pkgDir, workDir string, parallel int, quiet func()) (*coverage.Map, error) {
	m, err := q.realToolchain.measure(ctx, bin, pkgDir, workDir, parallel, quiet)
	if err == nil {
		for test := range m.Durations {
			m.Durations[test] = time.Millisecond
		}
	}
	return m, err
}

func (q quickTimes) baseline(ctx context.Context, bin, pkgDir, order string, args []string) (time.Duration, error) {
	_, err := q.realToolchain.baseline(ctx, bin, pkgDir, order, args)
	return time.Millisecond, err
}

// TestRunBatchReal checks with real test binaries that both modes give the same verdicts and subtests, and that
// the warning names the mutants that make a test fail only after another one: with >→>= and >→==, TestSet sets
// Last to 0, which makes TestUse panic. The warning needs TestSet and TestUse in one batch, so the times of the
// tests do not depend on the machine (quickTimes).
func TestRunBatchReal(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, map[string]string{
		"go.mod": "module example.com/bat\n\ngo 1.22\n",
		"bat.go": `package bat

func Sign(x int) int {
	if x < 0 {
		return -1
	}
	return 1
}

func At(s []int, i int) int {
	if i < len(s) {
		return s[i]
	}
	return 0
}

var Last = 5

func Set(x int) {
	if x > 9 {
		Last = 0
	}
}
`,
		"bat_test.go": `package bat

import "testing"

func TestCall(t *testing.T) { Sign(1) }

func TestSign(t *testing.T) {
	for name, x := range map[string]int{"minus one": -1} {
		t.Run(name, func(t *testing.T) {
			if Sign(x) != -1 {
				t.Error("wrong sign")
			}
		})
	}
}

func TestAt(t *testing.T) {
	t.Run("inside", func(t *testing.T) { At([]int{1}, 0) })
	t.Run("outside", func(t *testing.T) { t.Run("by one", func(t *testing.T) { At([]int{1}, 1) }) })
}

func TestSet(t *testing.T) { Set(9) }

func TestUse(t *testing.T) {
	Set(1)
	if 10/Last != 2 {
		t.Error("wrong")
	}
}
`,
	})
	results := map[bool]map[string]string{}
	for _, isolate := range []bool{true, false} {
		rep, err := Run(context.Background(), Config{Parallel: testParallel, Mutators: rorOnly, Dir: dir, IsolateTests: isolate, NoInfection: true, tools: quickTimes{}})
		if err != nil {
			t.Fatal(err)
		}
		if isolate && len(rep.Warnings) != 0 || !isolate && (len(rep.Warnings) != 1 || !strings.HasSuffix(rep.Warnings[0], ": 2:\n  bat.go:20:7 ROR > → >= in func Set (TestUse)\n  bat.go:20:7 ROR > → == in func Set (TestUse)")) {
			t.Errorf("--isolate-tests %v: warnings %q", isolate, rep.Warnings)
		}
		results[isolate] = map[string]string{}
		for _, r := range rep.Results {
			results[isolate][mutantName(r.Mutant)] = fmt.Sprintf("%s(%s, %s)", r.Status, r.KilledBy, r.KilledBySub)
		}
	}
	if !maps.Equal(results[true], results[false]) {
		t.Errorf("--isolate-tests: %v\nwithout it: %v", results[true], results[false])
	}
	for name, want := range map[string]string{
		"Sign <→>":  "Killed(TestSign, TestSign/minus_one)",
		"At <→<=":   "Killed(TestAt, TestAt/outside)", // panics
		"Sign <→<=": "Survived(, )",
		"Set >→>=":  "Survived(, )",
		"Set >→<":   "Killed(TestUse, )",
	} {
		if got := results[false][name]; got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
}
