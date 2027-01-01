package runner

import (
	"context"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/coverage"
)

// clockedFake is a fakeToolchain with a clock of its own, which only moves when something is run: by a
// second for each call, or for a launch with a mutant active, by the time that it says it took if that is
// longer.
type clockedFake struct {
	*fakeToolchain
	clockMu sync.Mutex
	elapsed time.Duration
	calls   []string // the kind and the package of each call, in order
	// expire, if not nil, is called at the end of each call. Once it returns true, an hour has passed.
	expire func(call string) bool
}

// useClock makes runs with cfg use f with a clock that starts now.
func useClock(cfg *Config, f *fakeToolchain) *clockedFake {
	c := &clockedFake{fakeToolchain: f}
	epoch := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	cfg.tools = c
	cfg.now = func() time.Time {
		c.clockMu.Lock()
		defer c.clockMu.Unlock()
		return epoch.Add(c.elapsed)
	}
	return c
}

func (c *clockedFake) pass(call string, took time.Duration) {
	c.clockMu.Lock()
	defer c.clockMu.Unlock()
	c.calls = append(c.calls, call)
	c.elapsed += max(time.Second, took)
	if c.expire != nil && c.expire(call) {
		c.elapsed += time.Hour
	}
}

func (c *clockedFake) buildCover(ctx context.Context, dir, pkgPath string, coverPkgs []string, out string) error {
	defer c.pass("cover "+pkgPath, 0)
	return c.fakeToolchain.buildCover(ctx, dir, pkgPath, coverPkgs, out)
}

func (c *clockedFake) buildSwitch(ctx context.Context, dir, pkgPath, overlay string, oldPkgs []string, out string) (string, error) {
	defer c.pass("build "+pkgPath, 0)
	return c.fakeToolchain.buildSwitch(ctx, dir, pkgPath, overlay, oldPkgs, out)
}

func (c *clockedFake) measure(ctx context.Context, bin, pkgDir, workDir string, parallel int, quiet func()) (*coverage.Map, error) {
	defer c.pass("measure", 0)
	return c.fakeToolchain.measure(ctx, bin, pkgDir, workDir, parallel, quiet)
}

func (c *clockedFake) baseline(ctx context.Context, bin, pkgDir, order string, args []string) (time.Duration, error) {
	defer c.pass("baseline "+c.binPkg(bin), 0)
	return c.fakeToolchain.baseline(ctx, bin, pkgDir, order, args)
}

func (c *clockedFake) record(ctx context.Context, bin, pkgDir, test, file, order string, timeout time.Duration) (infections, time.Duration, error) {
	defer c.pass("record "+c.binPkg(bin), 0)
	return c.fakeToolchain.record(ctx, bin, pkgDir, test, file, order, timeout)
}

func (c *clockedFake) runMutant(ctx context.Context, run mutantRun) (launchResult, error) {
	res, err := c.fakeToolchain.runMutant(ctx, run)
	c.pass("run "+c.binPkg(run.bin), res.took)
	return res, err
}

// pendingKeys returns the sorted keys of the mutants for which there was no time, and checks that these
// are all that are Pending, and that nothing is said about them.
func pendingKeys(t *testing.T, got map[string]MutantResult) []string {
	t.Helper()
	var keys []string
	for k, r := range got {
		if r.Status != Pending {
			if r.PendingReason != NotEvaluated {
				t.Errorf("%s is %s with the reason %d", fakeRunName(r), r.Status, r.PendingReason)
			}
			continue
		}
		if !reflect.DeepEqual(r, MutantResult{Mutant: r.Mutant, Status: Pending, PendingReason: OutOfTime}) {
			t.Errorf("Pending result with more than its reason: %+v", r)
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// expectSavedVerdicts checks that the cache has the verdicts of got, as entries that can be used, and
// nothing about the mutants that are Pending.
func (c *fakeEnv) expectSavedVerdicts(step string, got map[string]MutantResult) {
	c.t.Helper()
	entries := map[string]cache.Entry{}
	for _, p := range c.saved() {
		for k, e := range p.Mutants {
			entries[k] = e
		}
	}
	for k, r := range got {
		e, ok := entries[k]
		if ok != (r.Status != Pending) || ok && (e.Status != r.Status.String() || len(e.Unchecked) > 0) {
			c.t.Errorf("%s: %s is %s, but the cache has %+v", step, fakeRunName(r), r.Status, e)
		}
	}
	if n := len(got) - len(pendingKeys(c.t, got)); len(entries) != n {
		c.t.Errorf("%s: %d entries were saved for %d verdicts", step, len(entries), n)
	}
}

// TestRunBudgetSweep lets the time be up at many points of a run, and checks each time that the run
// succeeds, that every verdict is the one of a run without a budget, that the others are Pending, and that
// exactly the verdicts are saved. The next run then only has to evaluate the others.
func TestRunBudgetSweep(t *testing.T) {
	for name, tt := range map[string]struct {
		module map[string]string
		world  func() map[string][]*fakeTest
		change func(world map[string][]*fakeTest, cfg *Config)
	}{
		"cache":        {cacheModule, cacheWorld, func(map[string][]*fakeTest, *Config) {}},
		"no infection": {cacheModule, cacheWorld, func(_ map[string][]*fakeTest, cfg *Config) { cfg.NoInfection = true }},
		"parallel": {cacheModule, cacheWorld, func(_ map[string][]*fakeTest, cfg *Config) {
			cfg.Mutators, cfg.Parallel = nil, 4
		}},
		"cross": {crossModule, crossWorld, func(_ map[string][]*fakeTest, cfg *Config) {
			cfg.Mutators, cfg.CrossPackage = nil, true
		}},
		"uncovered": {crossModule, crossWorld, func(_ map[string][]*fakeTest, cfg *Config) {
			cfg.Mutators, cfg.CrossPackage, cfg.CrossUncovered = nil, true, true
		}},
		"together": {stateModule, stateWorld, func(w map[string][]*fakeTest, _ *Config) { w["example.com/st"][1].alone = true }},
	} {
		t.Run(name, func(t *testing.T) {
			parallelRun(t)
			list := memoList(realToolchain{}.listDeps)
			setup := func() (*fakeEnv, Config) {
				world := tt.world()
				c := newFakeEnv(t, tt.module, world)
				c.f.list = list
				cfg := c.config("./...")
				tt.change(world, &cfg)
				return c, cfg
			}
			full, cfg := setup()
			clock := useClock(&cfg, full.f)
			_, want := full.runConfig(cfg)
			whole := clock.elapsed

			limits := time.Duration(40) // how many limits to try at most
			if testing.Short() {
				limits = 8
			}
			partial := 0
			for limit := time.Second; limit <= whole+time.Second; limit += max(time.Second, whole/limits) {
				c, cfg := setup()
				useClock(&cfg, c.f)
				cfg.TimeBudget = limit
				rep, got := c.runConfig(cfg)
				pending := pendingKeys(t, got)
				for k, r := range got {
					if r.Status != Pending && r.Status != want[k].Status {
						t.Errorf("%s: %s is %s, want %s", limit, fakeRunName(r), r.Status, want[k].Status)
					}
				}
				if n := len(got) - len(pending); len(got) != len(want) || rep.Reused != 0 {
					t.Errorf("%s: %d results, %d reused, want %d and none", limit, len(got), rep.Reused, len(want))
				} else if n > 0 && n < len(got) {
					partial++
				}
				c.expectSavedVerdicts(limit.String(), got)

				cfg = c.config("./...")
				tt.change(c.world(), &cfg)
				rep, got = c.runConfig(cfg)
				sameStatus(t, "after "+limit.String(), want, got)
				for k, r := range got {
					// (The verdict for a mutant that no test covers is not reused but found again.)
					if fresh := !r.Reused && r.Status != NoCoverage; fresh && !slices.Contains(pending, k) {
						t.Errorf("after %s: %s was evaluated again", limit, fakeRunName(r))
					}
				}
				if rep.Count(Pending) != 0 || len(rep.Warnings) != 0 && name != "together" {
					t.Errorf("after %s: %d Pending, warnings %q", limit, rep.Count(Pending), rep.Warnings)
				}
				if t.Failed() {
					return
				}
			}
			if partial == 0 {
				t.Error("no limit left only some of the mutants Pending")
			}
		})
	}
}

// world returns the tests of c by package.
func (c *fakeEnv) world() map[string][]*fakeTest {
	out := map[string][]*fakeTest{}
	for p, f := range c.f.pkgs {
		out[p] = f.tests
	}
	return out
}

// TestRunBudgetResume repeats a run with a budget that is too short for all mutants. Each run reuses the
// verdicts of the ones before and adds others, until all are there. The report counts only the mutants that
// were evaluated in the score, and a warning says how many were not.
func TestRunBudgetResume(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	_, want := newFakeEnv(t, cacheModule, cacheWorld()).run()
	left := len(want)
	for run := 1; left > 0; run++ {
		cfg := c.config()
		useClock(&cfg, c.f)
		cfg.TimeBudget = 25 * time.Second
		rep, got := c.runConfig(cfg)
		pending := pendingKeys(t, got)
		if len(pending) >= left || run > 10 {
			t.Fatalf("run %d: %d Pending, %d before", run, len(pending), left)
		}
		if reused := len(want) - left; rep.Reused > reused || run == 2 && rep.Reused == 0 {
			t.Errorf("run %d: reused %d of %d", run, rep.Reused, reused)
		}
		left = len(pending)
		c.expectSavedVerdicts("resumed", got)
		if _, _, scored := rep.Score(); scored != len(got)-left {
			t.Errorf("run %d: %d mutants count for the score, want the %d that were evaluated", run, scored, len(got)-left)
		}
		if left == 0 {
			sameStatus(t, "last run", want, got)
			if len(rep.Warnings) != 0 || run < 3 {
				t.Errorf("run %d was the last one, with the warnings %q; want more runs, and none", run, rep.Warnings)
			}
			break
		}
		if warning := budgetWarning(cfg.TimeBudget, left, len(want), true, true); !slices.Equal(rep.Warnings, []string{warning}) {
			t.Errorf("run %d: warnings %q, want %q", run, rep.Warnings, warning)
		}
	}
	// Everything is reused now, whatever the budget.
	cfg := c.config()
	cfg.TimeBudget = time.Nanosecond
	rep, got := c.runConfig(cfg)
	expectRuns(t, "complete", rep, 0, 0, 0)
	if rep.Reused != len(want) || len(rep.Warnings) != 0 {
		t.Errorf("complete: reused %d of %d, warnings %q", rep.Reused, len(want), rep.Warnings)
	}
	sameStatus(t, "complete", want, got)
}

// TestRunBudgetOrder checks the order of evaluation: the package with fewer mutants first, and in it the
// mutants with the faster tests. Without a budget, it is that of the packages and of the code.
func TestRunBudgetOrder(t *testing.T) {
	parallelRun(t)
	for _, tt := range []struct {
		limit time.Duration
		want  []string
	}{
		{0, []string{"IsAdult", "Discount", "Steps", "Adult"}},
		{time.Hour, []string{"Adult", "Steps", "IsAdult", "Discount"}},
	} {
		world := cacheWorld()
		for i, took := range []time.Duration{2 * time.Second, 3 * time.Second, time.Second} {
			world[cmPkg][i].took = took
		}
		c := newFakeEnv(t, cacheModule, world)
		cfg := c.config()
		cfg.TimeBudget = tt.limit
		c.runConfig(cfg)
		var got []string
		for _, r := range c.f.firstRuns() {
			if fn, _, _ := strings.Cut(r.name, " "); !slices.Contains(got, fn) {
				got = append(got, fn)
			}
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("budget %s: evaluated %q, want %q", tt.limit, got, tt.want)
		}
	}
}

// TestRunBudgetConfirm checks that a run keeps time for the launches that confirm failures. Otherwise,
// all of it would be spent on first launches, and as many others would follow.
func TestRunBudgetConfirm(t *testing.T) {
	parallelRun(t)
	world := cacheWorld()
	for _, w := range world[cmPkg] {
		w.took, w.survive, w.hang = 10*time.Second, nil, nil
	}
	for _, parallel := range []int{1, 4} {
		c := newFakeEnv(t, cacheModule, world)
		cfg := c.config(".")
		cfg.Parallel = parallel
		clock := useClock(&cfg, c.f)
		before := time.Duration(0) // time at the first launch
		clock.expire = func(call string) bool {
			if before == 0 && strings.HasPrefix(call, "run ") {
				before = clock.elapsed - 10*time.Second
			}
			return false
		}
		cfg.TimeBudget = 130 * time.Second
		rep, got := c.runConfig(cfg)
		// About half of the 110 seconds or so that are left for launches of 10 seconds go to first launches.
		// (The clock counts launches that run at the same time one after another.)
		if n := rep.Count(Killed); n < 4 || n > 6+parallel || rep.TestRuns != 2*n || len(pendingKeys(t, got)) == 0 {
			t.Errorf("parallel %d: %d Killed with %d launches, %d Pending", parallel, n, rep.TestRuns, rep.Count(Pending))
		}
		if over := clock.elapsed - cfg.TimeBudget; before > 30*time.Second || over > time.Duration(parallel)*21*time.Second {
			t.Errorf("parallel %d: the first launch came after %s, and the run took %s longer than it may", parallel, before, over)
		}
	}
}

// TestRunBudgetSources checks a mutant that survives the tests of one package when the time is up before
// those of another one are run, which would detect it. It is Pending, while those that the first package
// detects, and those for which nothing has to be run, have their verdicts.
func TestRunBudgetSources(t *testing.T) {
	parallelRun(t)
	list := memoList(realToolchain{}.listDeps)
	const survivor = "b/Pos:>→>="
	for _, tt := range []struct {
		after   string // the time is up at the end of this call
		pending bool   // survivor is Pending
		killed  bool   // others of Pos are Killed
	}{
		{"cover example.com/cross/a", true, false}, // the coverage of e2e is missing
		{"build example.com/cross/a", true, false},
		{"run example.com/cross/a", true, true}, // the one that was started
		{"build example.com/cross/e2e", true, true},
		{"run example.com/cross/e2e", false, true},
	} {
		c := newFakeEnv(t, crossModule, crossWorld())
		c.f.list = list
		cfg := c.config("./...")
		cfg.CrossPackage = true
		cfg.TimeBudget = 10 * time.Minute
		clock := useClock(&cfg, c.f)
		clock.expire = func(call string) bool { return call == tt.after }
		rep, got := c.runConfig(cfg)
		// Only what was started is finished: the measurement after its build, and the launches for a mutant.
		for _, call := range clock.calls[slices.Index(clock.calls, tt.after)+1:] {
			if call != "measure" && !strings.HasPrefix(call, "run ") {
				t.Errorf("after %s: started %s", tt.after, call)
			}
		}
		for _, r := range got {
			if k := crossKey(r); k == survivor && (r.Status == Pending) != tt.pending {
				t.Errorf("after %s: %s is %s", tt.after, k, r.Status)
			}
		}
		if (rep.Count(Killed) > 0) != tt.killed || rep.Count(Survived) != 0 {
			t.Errorf("after %s: %d Killed, %d Survived", tt.after, rep.Count(Killed), rep.Count(Survived))
		}
		c.expectSavedVerdicts("after "+tt.after, got)
	}
}

// TestRunBudgetKeepsOld checks what a run with a budget does to the results of earlier ones. The entries of
// mutants for which there is no time stay as they are, also a doubt (Unchecked), and those that are
// still valid are reused after the time is up, also in a package of which others are missing.
func TestRunBudgetKeepsOld(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	_, all := c.run()

	// The time is up at once. sub has not changed, but there is no time to evaluate cm.
	c.edit("a_test.go", "IsAdult(10) {", "IsAdult(10) || !IsAdult(18) {")
	old := c.saved()
	cfg := c.config()
	s := spy(&cfg)
	cfg.TimeBudget = time.Nanosecond
	rep, got := c.runConfig(cfg)
	expectRuns(t, "changed", rep, 0, 0, 0)
	if rep.Reused != 5 || len(pendingKeys(t, got)) != 25 {
		t.Errorf("changed: reused %d, %d Pending; want 5 and 25", rep.Reused, rep.Count(Pending))
	}
	if now := c.saved(); !reflect.DeepEqual(now, old) {
		t.Error("changed: the saved results changed")
	}
	s.expectCalls(t, "changed", "current sub", "reused sub", "current cm", "save")

	// Only some mutants of cm have a verdict for the current code. They are reused, the others are not.
	key := keyOf(t, all, "Discount >=→>")
	c.only(c.config(), key)
	old = c.saved()
	if rep, got = c.runConfig(cfg); rep.Reused != 6 || !got[key].Reused || got[key].Status != Killed || rep.Count(Pending) != 24 {
		t.Errorf("some: reused %d, %s is %s, %d Pending; want 6, Killed, 24", rep.Reused, key, got[key].Status, rep.Count(Pending))
	}
	if now := c.saved(); !reflect.DeepEqual(now, old) {
		t.Error("some: the saved results changed")
	}

	// A doubt is neither lost nor reused.
	doubted := keyOf(t, all, "IsAdult >=→>")
	c.run()
	env, _ := readStore(t, c.cacheDir)
	e := c.saved()[cmPkg].Mutants[doubted]
	e.Status, e.KilledBy, e.Unchecked = "Survived", "", []string{"TestIsAdult"}
	u := cache.Update{PkgPath: cmPkg, Fingerprint: e.Fingerprint, Entries: map[string]cache.Entry{doubted: e}}
	if err := cache.OpenSegments(c.cacheDir, "", env).Save(u); err != nil {
		t.Fatal(err)
	}
	rep, got = c.runConfig(cfg)
	if p := pendingKeys(t, got); !slices.Equal(p, []string{doubted}) || rep.Reused != 29 {
		t.Errorf("doubt: %q are Pending, %d reused; want only %s", p, rep.Reused, doubted)
	}
	if e := c.saved()[cmPkg].Mutants[doubted]; !slices.Equal(e.Unchecked, []string{"TestIsAdult"}) {
		t.Errorf("doubt: the entry is now %+v", e)
	}
}

// TestRunBudgetNoReuse checks that a run that starts over also saves its verdicts if the time is up, and
// that the warning does not promise that repeating it goes on.
func TestRunBudgetNoReuse(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	cfg := c.config()
	useClock(&cfg, c.f)
	cfg.TimeBudget, cfg.NoReuse = 25*time.Second, true
	rep, got := c.runConfig(cfg)
	n := len(pendingKeys(t, got))
	c.expectSavedVerdicts("no reuse", got)
	if want := budgetWarning(cfg.TimeBudget, n, 30, true, false); n == 0 || n == 30 || !slices.Equal(rep.Warnings, []string{want}) || strings.Contains(want, "again") {
		t.Errorf("%d Pending, warnings %q; want %q", n, rep.Warnings, want)
	}
}

// TestRunBudgetExcluded checks that a build that excludes mutation sites is not interrupted, and that a
// site that it excludes in a package for which there is no time counts as CompileError.
func TestRunBudgetExcluded(t *testing.T) {
	parallelRun(t)
	other, _ := newExcludeEnv(t)
	_, want := other.run()
	c, _ := newExcludeEnv(t)
	cfg := c.config()
	cfg.TimeBudget = 10 * time.Minute
	clock := useClock(&cfg, c.f)
	clock.expire = func(call string) bool { return strings.HasPrefix(call, "build ") }
	rep, got := c.runConfig(cfg)
	if rep.Count(CompileError) == 0 || rep.Count(Pending) == 0 || len(got) != len(want) {
		t.Errorf("%d CompileError and %d Pending of %d", rep.Count(CompileError), rep.Count(Pending), len(got))
	}
	c.expectSavedVerdicts("excluded", got)
	_, got = c.run()
	sameStatus(t, "next run", want, got)
}

// TestRunBudgetCompileError checks that a switch build that excludes a mutation site and then fails for a
// reason other than mutants is an error also if the time is up by the time it is noticed, just as without
// a budget (TestRunCompileErrorAfterExclude). Nothing is saved, least of all the site as CompileError, so
// once the package can be built, its mutants get the same verdicts as if nothing had happened.
func TestRunBudgetCompileError(t *testing.T) {
	parallelRun(t)
	const p = "example.com/bc/p"
	module := map[string]string{
		"go.mod":      "module example.com/bc\n\ngo 1.22\n",
		"p/p.go":      "package p\n\nfunc F(n int) bool { return n > 1 }\n\nfunc G(n int) bool { return n < 2 }\n",
		"p/p_test.go": "package p\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) { F(1) }\n",
		"q/q_test.go": "package q\n\nimport (\n\t\"testing\"\n\n\t\"example.com/bc/p\"\n)\n\nfunc TestG(t *testing.T) { p.G(1) }\n",
	}
	for name, cross := range map[string]bool{
		"mutants to run":      false, // all coverage is known, and there is no time to run the mutants
		"coverage is missing": true,  // there is no time to measure the coverage of q
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newFakeEnv(t, module, map[string][]*fakeTest{
				p:                  {{name: "TestF", covers: []string{"F"}}},
				"example.com/bc/q": {{name: "TestG", covers: []string{p + ".G"}}},
			})
			c.f.list = memoList(realToolchain{}.listDeps) // the output names the directory of c
			cfg := c.config("./...")
			cfg.CrossPackage = cross
			clean := cfg
			clean.CacheDir = ""
			_, want := c.runConfig(clean)
			c.f.badSites = map[int]string{}
			for _, r := range want {
				if r.Scope == "func F" {
					c.f.badSites[r.Site] = "does not compile"
				}
			}
			if len(c.f.badSites) != 1 {
				t.Fatalf("got %d sites that break the build, want 1", len(c.f.badSites))
			}
			c.f.brokenRuntime = true
			limited := cfg
			limited.TimeBudget = 10 * time.Minute
			clock := useClock(&limited, c.f)
			clock.expire = func(call string) bool { return call == "cover "+p }
			if _, err := Run(context.Background(), limited); err == nil || !strings.Contains(err.Error(), "only the runtime file") {
				t.Errorf("err = %v, want the error for a failure not caused by a mutation site", err)
			}
			if slices.Contains(clock.calls, "cover example.com/bc/q") {
				t.Errorf("the coverage of q was measured after the time was up: %q", clock.calls)
			}
			expectPackages(t, c.saved())

			c.f.badSites, c.f.brokenRuntime = nil, false
			rep, got := c.runConfig(cfg)
			sameStatus(t, "once it can be built", want, got)
			if rep.Reused != 0 || rep.Count(CompileError) != 0 {
				t.Errorf("once it can be built: %d reused, %d CompileError, want none", rep.Reused, rep.Count(CompileError))
			}
		})
	}
}

// TestBudget checks the limits of budget.
func TestBudget(t *testing.T) {
	elapsed := time.Duration(0)
	start := time.Now()
	b := func(limit time.Duration) budget {
		return budget{limit: limit, start: start, now: func() time.Time { return start.Add(elapsed) }}
	}
	for _, tt := range []struct {
		limit, elapsed, owed time.Duration
		allowed              bool
	}{
		{0, time.Hour, time.Hour, true}, // no limit
		{time.Minute, 0, 0, true},
		{time.Minute, 59 * time.Second, 0, true},
		{time.Minute, 59 * time.Second, time.Second, false},
		{time.Minute, time.Minute, 0, false},
		{math.MaxInt64, time.Hour, time.Hour, true},
	} {
		elapsed = tt.elapsed
		if got := b(tt.limit).allows(tt.owed); got != tt.allowed {
			t.Errorf("budget %s after %s with %s owed: allowed %v, want %v", tt.limit, tt.elapsed, tt.owed, got, tt.allowed)
		}
	}
	var zero budget
	if zero.spent() || newBudget(Config{TimeBudget: -1}).spent() {
		t.Error("a budget without a limit is spent")
	}
}
