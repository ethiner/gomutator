package runner

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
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
// natural-order recording passes passed (or of several such tests; TestRunBatchStages), and only if the time limit leaves enough time before it. A
// launch that exceeds it is a Timeout at once, without another launch to confirm it.
func TestRunHitLimit(t *testing.T) {
	parallelRun(t)
	for _, tt := range []struct {
		name  string
		hits  []int64
		setUp func(a *fakeTest, cfg *Config)
		want  string
	}{
		{"few hits", []int64{4, 2}, nil, "TestA=10000"},
		{"many hits", []int64{2048, 4096}, nil, "TestA=409600"},
		{"other passes", []int64{256, 128, 1024, 2048}, nil, "TestA=25600"},
		{"only in one pass", []int64{0, 512}, nil, "TestA=51200"},
		{"--timeout", []int64{256, 256}, func(_ *fakeTest, cfg *Config) { cfg.Timeout = time.Hour }, "TestA=25600"},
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
			for _, r := range c.f.runs {
				if r.hits > 0 && (r.hitTime < r.limit/16 || r.hitTime >= r.limit) {
					t.Errorf("%s: %d hits after %v, with a time limit of %v", r.name, r.hits, r.hitTime, r.limit)
				}
			}
			if r := byName(got)["Pos >→<"]; r.Status != Timeout || r.HitLimit != limited {
				t.Errorf("Pos >→<: %s, HitLimit %v; want Timeout, %v", r.Status, r.HitLimit, limited)
			}
		})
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
