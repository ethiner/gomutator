package runner

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// This file tests stopping a launch that evaluates the mutation site far more often than the test
// does with no mutant active (hitLimit), and does so for longer than the test takes (hitTime).

func TestHitLimit(t *testing.T) {
	for _, tt := range []struct{ recorded, want int64 }{
		{0, 0}, // not recorded, or not reached: no limit
		{-1, 0},
		{1, 10_000},
		{100, 10_000},
		{101, 10_100},
		{32768, 3_276_800},
		{math.MaxInt64 / 100, math.MaxInt64 / 100 * 100},
		{math.MaxInt64/100 + 1, math.MaxInt64},
		{math.MaxInt64, math.MaxInt64},
	} {
		if got := hitLimit(tt.recorded); got != tt.want {
			t.Errorf("hitLimit(%d) = %d, want %d", tt.recorded, got, tt.want)
		}
	}
}

func TestHitTime(t *testing.T) {
	for _, tt := range []struct{ took, limit, want time.Duration }{
		{10 * time.Millisecond, 5030 * time.Millisecond, 314375 * time.Microsecond}, // default limits: 3 × took + 5s
		{2 * time.Second, 11 * time.Second, 6 * time.Second},
		{10 * time.Millisecond, time.Minute, 3750 * time.Millisecond}, // --timeout
		{2 * time.Second, 5 * time.Second, 6 * time.Second},           // longer than the limit
	} {
		if got := hitTime(tt.took, tt.limit); got != tt.want {
			t.Errorf("hitTime(%v, %v) = %v, want %v", tt.took, tt.limit, got, tt.want)
		}
	}
}

// hitWorld is infWorld in which TestA covers Pos and detects nothing except that it hangs with Pos
// >→<, whose site it evaluates as often as hits says in each recording pass. TestB does not cover
// Pos.
func hitWorld(hits ...int64) map[string][]*fakeTest {
	world := infWorld()
	a, b := world["example.com/inf"][0], world["example.com/inf"][1]
	a.weak, a.hits = false, map[string][]int64{"Pos >→<": hits}
	a.survive, a.hang = []string{"Pos >→<=", "Pos >→>=", "Pos >→==", "Pos >→!="}, []string{"Pos >→<"}
	b.covers = nil
	return world
}

// hitLimits returns "tests=limit of hits" for each launch of Pos >→<, in launch order.
func (f *fakeToolchain) hitLimits() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.runs {
		if strings.HasPrefix(r.name, "Pos ") && strings.HasSuffix(r.name, ":>→<") {
			out = append(out, fmt.Sprintf("%s=%d", r.tests, r.hits))
		}
	}
	return strings.Join(out, " ")
}

// TestRunHitLimit checks which launches get a limit of hits: only those of a test of which both
// natural-order recording passes passed (or of several such tests; TestRunBatchStages), and only if the time limit leaves enough time before it. The
// limit comes from the highest count of any pass. A launch that exceeds it is made once more with more time
// (hitFloor), and is a Timeout if it exceeds it again.
func TestRunHitLimit(t *testing.T) {
	parallelRun(t)
	for _, tt := range []struct {
		name  string
		hits  []int64
		setUp func(a *fakeTest, cfg *Config)
		want  string
	}{
		{"few hits", []int64{4, 2}, nil, "TestA=10000 TestA=10000"},
		{"many hits", []int64{2048, 4096}, nil, "TestA=409600 TestA=409600"},
		{"other passes", []int64{256, 128, 1024, 2048}, nil, "TestA=204800 TestA=204800"},
		{"only in one pass", []int64{0, 512}, nil, "TestA=51200 TestA=51200"},
		{"--timeout", []int64{256, 256}, func(_ *fakeTest, cfg *Config) { cfg.Timeout = time.Hour }, "TestA=25600 TestA=25600"},
		{"--timeout below 3 times the time of the test", []int64{256, 256}, func(a *fakeTest, cfg *Config) { a.took, cfg.Timeout = time.Second, 2*time.Second }, "TestA=0"},
		{"site not reached", nil, nil, "TestA=0"},
		{"--no-infection", []int64{256, 256}, func(_ *fakeTest, cfg *Config) { cfg.NoInfection = true }, "TestA=0"},
		{"recording failed", []int64{256, 256}, func(a *fakeTest, _ *Config) { a.recordFail = true }, "TestA=0"},
		{"one recording pass failed", []int64{256, 256}, func(a *fakeTest, _ *Config) { a.recordFailPass = 2 }, "TestA=0"},
		{"all tests together", []int64{256, 256}, func(a *fakeTest, _ *Config) { a.alone = true }, "*=0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newFakeEnv(t, infModule, hitWorld(tt.hits...))
			c.cacheDir = ""
			cfg := c.config()
			if tt.setUp != nil {
				tt.setUp(c.f.test("example.com/inf", "TestA"), &cfg)
			}
			_, got := c.runConfig(cfg)
			if l := c.f.hitLimits(); l != tt.want {
				t.Errorf("launches and limits of hits %s, want %s", l, tt.want)
			}
			limited := !strings.HasSuffix(tt.want, "=0")
			seen := map[string]bool{}
			for _, r := range c.f.runs {
				floor := r.limit / 16
				if seen[r.key] {
					floor = max(floor, hitFloor)
				}
				if seen[r.key] = true; r.hits > 0 && (r.hitTime < floor || r.hitTime >= r.limit) {
					t.Errorf("%s: %d hits after %v, with a time limit of %v; want at least %v", r.name, r.hits, r.hitTime, r.limit, floor)
				}
			}
			if r := byName(got)["Pos >→<"]; r.Status != Timeout || r.HitLimit != limited {
				t.Errorf("Pos >→<: %s, HitLimit %v; want Timeout, %v", r.Status, r.HitLimit, limited)
			}
		})
	}
}

// TestRunHitLimitRecheck checks what becomes of a launch that exceeded the limit of hits, depending on what the
// test does when it gets more time with nothing else running.
func TestRunHitLimitRecheck(t *testing.T) {
	const mutant = "Pos >→<"
	for _, tt := range []struct {
		name     string
		ends     time.Duration // how long the loop takes; 0 if it never ends
		survives bool          // what the test does after the loop
		timeout  time.Duration // --timeout
		launches int
		want     string        // verdict(KilledBy, HitLimit)
		took     time.Duration // the time of the Timeout
	}{
		{"never ends", 0, false, 0, 2, "Timeout(, true)", hitFloor},
		{"ends and passes", time.Second, true, 0, 2, "Survived(, false)", 0},
		// The launch that was stopped may be the reason for the first failure, so that does not count.
		{"ends and fails", time.Second, false, 0, 4, "Killed(TestA, false)", 0},
		{"ends before the limit", 100 * time.Millisecond, true, 0, 1, "Survived(, false)", 0},
		{"ends too late", hitFloor + time.Second, true, 0, 2, "Timeout(, true)", hitFloor},
		// 1/16 of the time limit is more than hitFloor, so the second launch has the same limits.
		{"longer --timeout", 0, false, time.Minute, 2, "Timeout(, true)", time.Minute / 16},
		// The time limit comes before hitFloor.
		{"shorter --timeout", 0, false, time.Second, 2, "Timeout(, false)", time.Second},
		{"shorter --timeout, ends and passes", 500 * time.Millisecond, true, time.Second, 2, "Survived(, false)", 0},
	} {
		for _, parallel := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s, parallel %d", tt.name, parallel), func(t *testing.T) {
				parallelRun(t)
				c := newFakeEnv(t, infModule, hitWorld(4, 4))
				c.cacheDir = ""
				a := c.f.test("example.com/inf", "TestA")
				if tt.ends > 0 {
					a.endsAfter = map[string]time.Duration{mutant: tt.ends}
				}
				if tt.survives {
					a.survive = append(a.survive, mutant)
				}
				cfg := c.config()
				cfg.Parallel, cfg.Timeout = parallel, tt.timeout
				rep, got := c.runConfig(cfg)
				r := byName(got)[mutant]
				if v := fmt.Sprintf("%s(%s, %v)", r.Status, r.KilledBy, r.HitLimit); v != tt.want || r.Status == Timeout && r.took != tt.took {
					t.Errorf("got %s after %v, want %s after %v", v, r.took, tt.want, tt.took)
				}
				if l := c.f.allLaunches(mutant); len(l) != tt.launches {
					t.Errorf("launches %q, want %d", l, tt.launches)
				}
				// A loop that just takes longer says nothing about the test.
				if len(rep.Warnings) != 0 {
					t.Errorf("warnings %q, want none", rep.Warnings)
				}
				// So the test is not run again for the mutants that it passed with.
				for _, m := range []string{"Pos >→>=", "Pos >→!="} {
					if l := c.f.allLaunches(m); tt.survives && len(l) != 1 {
						t.Errorf("%s: launches %q, want 1", m, l)
					}
				}
			})
		}
	}
}

// TestRunHitLimitBatch checks a batch that exceeded the limit of hits. Each of its tests then runs alone, until one
// needs more time and ends. If none detects the mutant, the batch is run again with more time, and if it passes then,
// there is nothing to warn about.
func TestRunHitLimitBatch(t *testing.T) {
	const mutant, both = "Pos >→<", "TestA,TestB"
	for _, tt := range []struct {
		name     string
		ends     [2]time.Duration // of TestA and TestB
		launches string
		want     Status
	}{
		{"each test ends before the limit", [2]time.Duration{200 * time.Millisecond, 200 * time.Millisecond}, both + " TestA TestB " + both, Survived},
		{"a test takes longer", [2]time.Duration{time.Second, 100 * time.Millisecond}, both + " TestA TestA TestB " + both, Survived},
		// After TestA, TestB has more time from the start. Alone, each of them has hitFloor, so together they have
		// twice as long.
		{"both tests take longer", [2]time.Duration{1500 * time.Millisecond, 1500 * time.Millisecond}, both + " TestA TestA TestB " + both, Survived},
		{"a test never ends", [2]time.Duration{200 * time.Millisecond, time.Hour}, both + " TestA TestB TestB", Timeout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parallelRun(t)
			world := hitWorld(4, 4)
			a := world["example.com/inf"][0]
			a.survive = append(a.survive, mutant)
			b := *a
			b.name = "TestB"
			a.endsAfter, b.endsAfter = map[string]time.Duration{mutant: tt.ends[0]}, map[string]time.Duration{mutant: tt.ends[1]}
			world["example.com/inf"][1] = &b
			c := newFakeEnv(t, infModule, world)
			c.cacheDir = ""
			rep, got := c.run()
			if r := byName(got)[mutant]; r.Status != tt.want || r.HitLimit != (tt.want == Timeout) {
				t.Errorf("%s, HitLimit %v; want %s", r.Status, r.HitLimit, tt.want)
			}
			if l := strings.Join(c.f.allLaunches(mutant), " "); l != tt.launches {
				t.Errorf("launches %s, want %s", l, tt.launches)
			}
			if len(rep.Warnings) != 0 {
				t.Errorf("warnings %q, want none", rep.Warnings)
			}
		})
	}
}

// TestRunHitLimitSlow checks how the tests go on after one of them has shown that the mutation makes a loop longer, but
// not endless (evaluation.slow): together again and with more time, so that they do not have to be confirmed one by
// one. Nothing but a limit of hits lets them go back into batches, and that only once.
func TestRunHitLimitSlow(t *testing.T) {
	const all = "TestA,TestB,TestC,TestD"
	// slow returns a test that passes, with a loop that takes ends with batchMutant.
	slow := func(name string, ends time.Duration, set ...func(*fakeTest)) *fakeTest {
		f := &fakeTest{name: name, covers: []string{"Pos"}, survive: append(onlyWith(), batchMutant), hang: []string{batchMutant},
			endsAfter: map[string]time.Duration{batchMutant: ends}, hits: map[string][]int64{batchMutant: {4, 4}}}
		for _, s := range set {
			s(f)
		}
		return f
	}
	endless := func(f *fakeTest) { f.endsAfter = nil }
	dirties := func(f *fakeTest) { f.dirtiesUnder = []string{batchMutant} }
	dirtyFails := func(f *fakeTest) { f.failsIfDirty = true }
	silent := func(f *fakeTest) { f.silent = true }
	const ms = time.Millisecond
	for _, tt := range []struct {
		name    string
		tests   []*fakeTest
		setUp   func(cfg *Config)
		want    string // the launches; + after one that has at least hitFloor for each test, and m after one with a memory limit
		status  Status
		quiet   []string // the tests that passed alone with nothing else running, with --parallel 2
		warning string   // a part of the only warning; empty if there is none
	}{
		{"all take longer than the first limit", []*fakeTest{slow("TestA", 500*ms), slow("TestB", 500*ms), slow("TestC", 500*ms), slow("TestD", 500*ms)}, nil,
			all + " TestA TestA+m TestB,TestC,TestD+ " + all + "+", Survived, []string{"TestA"}, ""},
		// The tests that are run alone before that pass as usual.
		{"only a later one shows it", []*fakeTest{slow("TestA", 200*ms), slow("TestB", 500*ms), slow("TestC", 500*ms), slow("TestD", 500*ms)}, nil,
			all + " TestA TestB TestB+m TestC,TestD+ " + all + "+", Survived, []string{"TestB"}, ""},
		{"none shows it", []*fakeTest{slow("TestA", 200*ms), slow("TestB", 200*ms), slow("TestC", 200*ms), slow("TestD", 200*ms)}, nil,
			all + " TestA TestB TestC TestD " + all + "+", Survived, nil, ""},
		// More time does not make a loop count that does not end: TestC still needs a launch with nothing else running.
		{"another one is endless", []*fakeTest{slow("TestA", 500*ms), slow("TestB", 500*ms), slow("TestC", 0, endless)}, nil,
			"TestA,TestB,TestC TestA TestA+m TestB,TestC+ TestB+ TestC+ TestC+m", Timeout, nil, ""},
		// The second batch is stopped at its time limit, 5 seconds. There is no third one.
		{"too slow for a batch", []*fakeTest{slow("TestA", 1900*ms), slow("TestB", 1900*ms), slow("TestC", 1900*ms), slow("TestD", 1900*ms)}, nil,
			all + " TestA TestA+m TestB,TestC,TestD+ TestB+ TestC+ TestD+ " + all + "+ TestB,TestC,TestD+", Survived, []string{"TestA", "TestB", "TestC", "TestD"}, "one of 4 tests: TestA, TestB, TestC, …; one of 3 tests: TestB, TestC, TestD"},
		{"--isolate-tests", []*fakeTest{slow("TestA", 500*ms), slow("TestB", 500*ms), slow("TestC", 500*ms)}, func(cfg *Config) { cfg.IsolateTests = true },
			"TestA TestA+m TestB+ TestC+", Survived, []string{"TestA", "TestB", "TestC"}, ""},
		// The output of the batch does not name TestC, so the tests run alone until the end, also after TestA.
		{"a batch failed without a name", []*fakeTest{slow("TestA", 100*ms, dirties), slow("TestB", 100*ms, dirtyFails, silent), slow("TestC", 500*ms), slow("TestD", 100*ms)}, nil,
			all + " TestA TestB TestC TestC+m TestD+ " + all + "+", Survived, []string{"TestC", "TestD"}, "one of 4 tests: TestA, TestB, TestC, …"},
		// TestB and TestC each make a batch fail. After that, TestD shows that the loop ends, but TestE still runs alone.
		{"2 batches failed", []*fakeTest{slow("TestA", ms, dirties), slow("TestB", ms, dirtyFails), slow("TestC", ms, dirtyFails), slow("TestD", 500*ms), slow("TestE", ms)}, nil,
			"TestA,TestB,TestC,TestD,TestE TestB+ TestB+ TestB+ TestA,TestB,TestC,TestD,TestE+" +
				" TestA,TestC,TestD,TestE TestC+ TestC+ TestC+ TestA,TestC,TestD,TestE+ TestA TestD TestD+m TestE+",
			Survived, []string{"TestA", "TestB", "TestC", "TestD", "TestE"}, "TestB; TestC"},
		// With the time limit before hitFloor, there is no limit of hits. TestB needs a second launch although it used
		// the CPU until the time limit, because a loop that only takes longer could do that too under load.
		{"short --timeout", []*fakeTest{slow("TestA", 500*ms), slow("TestB", 0, endless)}, func(cfg *Config) { cfg.Timeout = time.Second },
			"TestA,TestB TestA TestA+m TestB+ TestB+", Timeout, nil, ""},
	} {
		for _, parallel := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s, parallel %d", tt.name, parallel), func(t *testing.T) {
				parallelRun(t)
				var tests []*fakeTest
				for _, f := range tt.tests {
					c := *f
					tests = append(tests, &c)
				}
				c := newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: tests})
				cfg := c.config()
				cfg.Parallel = parallel
				if tt.setUp != nil {
					tt.setUp(&cfg)
				}
				s := spy(&cfg)
				rep, got := c.runConfig(cfg)
				r := byName(got)[batchMutant]
				if r.Status != tt.status {
					t.Errorf("%s, want %s", r.Status, tt.status)
				}
				var launches []string
				for _, f := range c.f.runs {
					if f.key != r.Key {
						continue
					}
					l := f.tests
					if f.hits == 0 || f.hitTime >= time.Duration(strings.Count(l, ",")+1)*hitFloor {
						l += "+"
					}
					if f.memory {
						l += "m"
					}
					launches = append(launches, l)
				}
				if l := strings.Join(launches, " "); l != tt.want {
					t.Errorf("launches:\n got %s\nwant %s", l, tt.want)
				}
				// A pass in a batch is never one of these. The passes alone are if the mutant is the only one left in
				// the round, which it is in all rounds but the first.
				if parallel > 1 {
					for _, us := range s.saves {
						for _, u := range us {
							if q := u.QuietTests[r.Key]; !slices.Equal(q, tt.quiet) {
								t.Errorf("tests that passed with nothing else running: %q, want %q", q, tt.quiet)
							}
						}
					}
				}
				if tt.warning == "" && len(rep.Warnings) != 0 || tt.warning != "" && (len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], tt.warning)) {
					t.Errorf("warnings %q, want only one with %q (none if empty)", rep.Warnings, tt.warning)
				}
			})
		}
	}
}

// TestLaunchLoops checks which launches show by themselves that a mutant loops.
func TestLaunchLoops(t *testing.T) {
	for _, tt := range []struct {
		l        launchResult
		confirms bool
		want     bool
	}{
		{launchResult{status: Killed, cpu: time.Second}, true, false},
		{launchResult{status: Timeout, cpu: time.Second}, false, true},
		{launchResult{status: Timeout, cpu: time.Millisecond}, true, false}, // it waited for something
		{launchResult{status: Timeout, hitLimit: true}, true, true},
		{launchResult{status: Timeout, hitLimit: true}, false, false},
		{launchResult{status: Timeout, hitLimit: true, cpu: time.Second}, false, false}, // many goroutines
	} {
		l := launch{launchResult: tt.l, confirms: tt.confirms, limit: time.Second}
		if got := l.loops(); got != tt.want {
			t.Errorf("%+v, confirms %v: %v, want %v", tt.l, tt.confirms, got, tt.want)
		}
	}
}

// TestRunHitLimitCache checks that a Timeout because of the hits is reused, in both stages, with the
// same time limit or a shorter one, but not with a longer one. A run with --no-infection has no limit
// of hits, so it evaluates the mutant again.
func TestRunHitLimitCache(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, infModule, hitWorld(4, 4))
	// check runs with timeout and checks the verdict of Pos >→<.
	check := func(step string, timeout time.Duration, noInfection, hits, reused bool) {
		t.Helper()
		cfg := c.config()
		cfg.Timeout, cfg.NoInfection = timeout, noInfection
		_, got := c.runConfig(cfg)
		if r := byName(got)["Pos >→<"]; r.Status != Timeout || r.HitLimit != hits || r.Reused != reused {
			t.Errorf("%s: Pos >→<: %s, HitLimit %v, Reused %v; want Timeout, %v, %v", step, r.Status, r.HitLimit, r.Reused, hits, reused)
		}
	}
	check("first run", 10*time.Second, false, true, false)
	check("same limit", 10*time.Second, false, true, true)
	check("shorter limit", 5*time.Second, false, true, true)
	check("longer limit", 20*time.Second, false, true, false)
	check("same longer limit", 20*time.Second, false, true, true)
	c.edit("inf.go", "x < 0", "x < 0 && true") // stage 2
	check("same limit after rewriting Neg", 20*time.Second, false, true, true)
	c.edit("inf.go", "x < 0 && true", "x < 0 && true && true")
	check("longer limit after rewriting Neg", 40*time.Second, false, true, false)
	check("--no-infection", 40*time.Second, true, false, false)
}

// hitsModule has loops that a mutation keeps from ending, one of them in a function that recovers,
// and a loop with many iterations. Prefix and Fib become thousands of times longer without their
// break and their memo, but still end within milliseconds. (The directives leave out the mutants of
// Fib whose recursion never ends, because these use up to 1 GB before they overflow the stack.)
var hitsModule = map[string]string{
	"go.mod": "module example.com/hits\n\ngo 1.22\n",
	"hits.go": `package hits

func Step(n int) int {
	s := 0
	for i := 0; i < n; i += 3 {
		s++
	}
	return s
}

func Swallow(n int) (s int) {
	defer func() { recover() }()
	for i := 0; i < n; i += 3 {
		s++
	}
	return s
}

func Long(n int) int {
	s := 0
	for i := 0; i < n; i++ {
		s += i % 7
	}
	return s
}

func Prefix(xs []int, limit int) int {
	n := 0
	for i := range xs {
		if i >= limit {
			break
		}
		n++
	}
	return n
}

func Fib(n int, memo map[int]int) int {
	if n < 2 { //gomutator:ignore ROR,COND endless recursion
		return n
	}
	if v, ok := memo[n]; ok {
		return v
	}
	v := Fib(n-1, memo) + Fib(n-2, memo) //gomutator:ignore AOR endless recursion
	memo[n] = v
	return v
}
`,
	"hits_test.go": `package hits

import "testing"

func TestStep(t *testing.T) {
	if Step(10) != 4 {
		t.Fatal("Step")
	}
}

func TestSwallow(t *testing.T) {
	if Swallow(10) != 4 {
		t.Fatal("Swallow")
	}
}

func TestLong(t *testing.T) {
	if Long(50000) != 149997 {
		t.Fatal("Long")
	}
}

func TestPrefix(t *testing.T) {
	if Prefix(make([]int, 50000), 3) < 3 {
		t.Fatal("Prefix")
	}
}

func TestFib(t *testing.T) {
	if Fib(25, map[int]int{}) != 75025 {
		t.Fatal("Fib")
	}
}
`,
}

// TestRunHitLimitReal checks with real test binaries that the mutants that loop forever, and only
// those, are Timeout long before the time limit, that they run again with a longer time limit but not
// with the same one, and that the verdicts are the same without a limit of hits (--no-infection), also
// for the mutants that evaluate their site thousands of times as often but end.
func TestRunHitLimitReal(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	parallelRun(t)
	dir, cacheDir := t.TempDir(), filepath.Join(t.TempDir(), "cache")
	writeModule(t, dir, hitsModule)
	run := func(cfg Config) *Report {
		t.Helper()
		cfg.Parallel, cfg.Dir, cfg.ToolVersion = testParallel, dir, "test"
		rep, err := Run(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	name := func(r MutantResult) string {
		return strings.TrimPrefix(r.Scope, "func ") + " " + r.Mutator + " " + r.Original + "→" + r.Replacement
	}

	// Derived by hand. i takes the values 0, 3, 6, 9, 12, …, so i != 10 is always true, and with -=, i
	// stays below 10 for 2^63 / 3 iterations. Long evaluates its sites 50000 times, which is above
	// minHitLimit, also with i != 50000, which changes nothing.
	want := map[string]bool{"Long COND condition→true": true}
	for _, fn := range []string{"Step", "Swallow"} {
		for _, m := range []string{"ROR <→!=", "COND condition→true", "AOR +=→-="} {
			want[fn+" "+m] = true
		}
	}
	// These exceed the limit of hits, and end with a result that the tests accept.
	longer := map[string]bool{"Prefix COND condition→false": true, "Fib STMT statement→deleted": true, "Fib COND condition→false": true}
	const timeout = 10 * time.Second
	first := run(Config{CacheDir: cacheDir, Timeout: timeout})
	verdicts := map[string]Status{}
	evaluated := 0
	for _, r := range first.Results {
		verdicts[r.Key] = r.Status
		if r.Status == Ignored {
			continue
		}
		evaluated++
		if loops := want[name(r)]; loops != (r.Status == Timeout) || loops != r.HitLimit {
			t.Errorf("%s: %s, HitLimit %v; want a loop: %v", name(r), r.Status, r.HitLimit, loops)
		}
		if r.Status == Timeout && (r.took < timeout/16 || r.took > timeout/2) {
			t.Errorf("%s: stopped after %v", name(r), r.took)
		}
		if longer[name(r)] && r.Status != Survived {
			t.Errorf("%s: %s, want Survived", name(r), r.Status)
		}
		delete(longer, name(r))
		if name(r) == "Long ROR <→!=" && r.Status != Survived {
			t.Errorf("%s: %s, want Survived", name(r), r.Status)
		}
		delete(want, name(r))
	}
	if len(want) > 0 || len(longer) > 0 {
		t.Errorf("missing: %v %v", want, longer)
	}

	_, pkgs := readStore(t, cacheDir)
	for _, r := range first.Results {
		if e := pkgs["example.com/hits"].Mutants[r.Key]; e.HitLimit != (r.Status == Timeout) {
			t.Errorf("%s: %s is saved with HitLimit %v", name(r), e.Status, e.HitLimit)
		}
	}
	if rep := run(Config{CacheDir: cacheDir, Timeout: timeout}); rep.Reused != evaluated || rep.TestRuns != 0 {
		t.Errorf("same --timeout: %d of %d reused, %d runs; want everything to be reused", rep.Reused, evaluated, rep.TestRuns)
	}
	for _, r := range run(Config{CacheDir: cacheDir, Timeout: timeout + timeout/2}).Results {
		if r.Status != verdicts[r.Key] || r.HitLimit != (r.Status == Timeout) || r.Status == Timeout && r.Reused {
			t.Errorf("longer --timeout: %s: %s, HitLimit %v, Reused %v; want %s", name(r), r.Status, r.HitLimit, r.Reused, verdicts[r.Key])
		}
	}

	for _, r := range run(Config{NoInfection: true, Timeout: 3 * time.Second}).Results {
		if r.Status != verdicts[r.Key] || r.HitLimit {
			t.Errorf("--no-infection: %s: %s, HitLimit %v; want %s, false", name(r), r.Status, r.HitLimit, verdicts[r.Key])
		}
	}
}
