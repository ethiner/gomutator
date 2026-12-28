package runner

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/instrument"
)

const cmPkg, cmSub = "example.com/cm", "example.com/cm/sub" // evaluated in this order

// stoppingFake is a fakeToolchain that cancels the run at a launch with a mutant active.
type stoppingFake struct {
	*fakeToolchain
	cancel context.CancelFunc
	// stop is called before each launch, with the package of the test binary, until it returns true.
	stop    func(src string, m instrument.Mutant) bool
	stopped bool
}

// runMutant returns Killed once the run is canceled, as if the test binary that was killed had
// failed by itself. The real one returns the error of the context instead, so this is the worst case:
// nothing but the context says that the verdict is wrong.
func (f *stoppingFake) runMutant(ctx context.Context, bin, dir string, m instrument.Mutant, args []string, timeout time.Duration) (launchResult, error) {
	if f.stopped = f.stopped || f.stop(f.binPkg(bin), m); f.stopped {
		f.cancel()
		return launchResult{status: Killed, failed: "TestInterrupted"}, nil
	}
	return f.fakeToolchain.runMutant(ctx, bin, dir, m, args, timeout)
}

// interrupt runs cfg with a context that is canceled at the first launch for which stop returns
// true, and returns the error of Run, which must not have succeeded.
func (c *fakeEnv) interrupt(cfg Config, stop func(src string, m instrument.Mutant) bool) error {
	c.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg.tools = &stoppingFake{fakeToolchain: c.f, cancel: cancel, stop: stop}
	rep, err := Run(ctx, cfg)
	if err == nil {
		c.t.Fatalf("the interrupted run succeeded with %d results", len(rep.Results))
	}
	return err
}

// saved returns the packages in the snapshot of c. There are none if it was not written.
func (c *fakeEnv) saved() map[string]*cache.Package {
	c.t.Helper()
	path := filepath.Join(c.cacheDir, cache.FileName)
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		c.t.Fatal(err)
	}
	_, env, _ := strings.Cut(string(b), `"Env": "`)
	env, _, _ = strings.Cut(env, `"`)
	s := cache.Load(path, env)
	if len(s.Packages) == 0 {
		c.t.Fatalf("the snapshot cannot be read:\n%s", b)
	}
	if tmp, _ := filepath.Glob(filepath.Join(c.cacheDir, "*.tmp")); len(tmp) > 0 {
		c.t.Errorf("temporary files are left: %q", tmp)
	}
	return s.Packages
}

// expectPackages checks which packages the snapshot has.
func expectPackages(t *testing.T, got map[string]*cache.Package, want ...string) {
	t.Helper()
	if have := slices.Sorted(maps.Keys(got)); !slices.Equal(have, want) {
		t.Fatalf("packages in the snapshot = %q, want %q", have, want)
	}
}

// TestRunResume checks that, when a run is canceled in the second package, the results of the first
// one are saved and those of the second are not, wherever in the second package that happens, and
// that the next run evaluates only the second package and ends up with the same results as a run
// that was never interrupted.
func TestRunResume(t *testing.T) {
	parallelRun(t)
	_, want := newFakeEnv(t, cacheModule, cacheWorld()).run()
	never := func(string, instrument.Mutant) bool { return false }
	// at stops at the nth launch for sub. Each of its 5 mutants takes one launch, and 4 of them
	// another one that confirms the failure, but a stopped run needs fewer.
	at := func(n int) func(string, instrument.Mutant) bool {
		return func(src string, _ instrument.Mutant) bool {
			if src == cmSub {
				n--
			}
			return n == 0
		}
	}
	for name, tt := range map[string]struct {
		stop func(string, instrument.Mutant) bool
		hook func(f *fakeToolchain, cancel func(pkg string)) // cancels at another point, if not nil
	}{
		"coverage build": {never, func(f *fakeToolchain, cancel func(string)) {
			f.onCover = func(_ context.Context, pkg string) { cancel(pkg) }
		}},
		"baseline":     {never, func(f *fakeToolchain, cancel func(string)) { f.onBaseline = cancel }},
		"recording":    {never, func(f *fakeToolchain, cancel func(string)) { f.onRecord = cancel }},
		"first mutant": {at(1), nil},
		"third mutant": {at(3), nil},
		// Everything has been launched, so pkgRun.run returns wrong verdicts and no error.
		"last launch": {at(9), nil},
	} {
		t.Run(name, func(t *testing.T) {
			c := newFakeEnv(t, cacheModule, cacheWorld())
			cfg := c.config()
			var err error
			if tt.hook != nil {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				tt.hook(c.f, func(pkg string) {
					if pkg == cmSub {
						cancel()
					}
				})
				_, err = Run(ctx, cfg)
				tt.hook(c.f, func(string) {})
			} else {
				err = c.interrupt(cfg, tt.stop)
			}
			if err == nil || isBaselineError(err) {
				t.Fatalf("err = %v, want an error that is not a *BaselineError", err)
			}
			first := c.saved()
			expectPackages(t, first, cmPkg)
			if n := len(first[cmPkg].Mutants); n != 25 {
				t.Errorf("%d entries were saved for %s, want 25", n, cmPkg)
			}

			c.f.takeRuns()
			rep, got := c.run()
			if !slices.Equal(c.f.coverBuilds, []string{cmSub}) || !slices.Equal(c.f.switchBuilds, []string{cmSub}) {
				t.Errorf("next run: built %q for coverage and %q, want only %s", c.f.coverBuilds, c.f.switchBuilds, cmSub)
			}
			c.expectRan("next run", got, "Adult")
			sameStatus(t, "next run", want, got)
			if rep.Reused != 25 {
				t.Errorf("next run: reused = %d, want 25", rep.Reused)
			}
			last := c.saved()
			expectPackages(t, last, cmPkg, cmSub)
			if !reflect.DeepEqual(last[cmPkg], first[cmPkg]) {
				t.Errorf("the entries of %s changed from\n%+v\nto\n%+v", cmPkg, first[cmPkg], last[cmPkg])
			}
			// All 30 are reused now.
			rep, _ = c.run()
			expectRuns(t, "third run", rep, 0, 0, 0)
		})
	}
}

// TestRunInterruptedKeepsOld checks that a run that is canceled leaves the entries from an earlier
// run alone for the package in progress and for the ones it has not reached, and that it writes
// nothing if no package is complete.
func TestRunInterruptedKeepsOld(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	in := func(pkg string) func(string, instrument.Mutant) bool {
		return func(src string, _ instrument.Mutant) bool { return src == pkg }
	}
	if err := c.interrupt(c.config(), in(cmPkg)); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if got := c.saved(); got != nil {
		t.Errorf("interrupted in the first package: saved %v, want nothing", got)
	}

	_, before := c.run()
	old := c.saved()
	expectPackages(t, old, cmPkg, cmSub)

	// Both packages have something to evaluate again. IsAdult is killed by the changed test.
	c.edit("a_test.go", "IsAdult(10) {", "IsAdult(10) || !IsAdult(18) {")
	c.f.test(cmPkg, "TestIsAdult").survive = nil
	c.edit("sub/s_test.go", "Adult(300) {", "Adult(300) || Adult(200) {")
	c.f.test(cmSub, "TestAdult").survive = nil
	c.interrupt(c.config(), in(cmPkg))
	if got := c.saved(); !reflect.DeepEqual(got, old) {
		t.Error("interrupted in the first package: the snapshot changed")
	}
	c.interrupt(c.config(), in(cmSub))
	got := c.saved()
	if !reflect.DeepEqual(got[cmSub], old[cmSub]) {
		t.Errorf("interrupted in the second package: its entries changed from\n%+v\nto\n%+v", old[cmSub], got[cmSub])
	}
	for k, e := range got[cmPkg].Mutants {
		want := before[k].Status
		if strings.HasSuffix(before[k].Scope, " IsAdult") {
			want = Killed
		}
		if e.Status != want.String() {
			t.Errorf("interrupted in the second package: %s is saved as %s, want %s", fakeRunName(before[k]), e.Status, want)
		}
	}
	c.f.takeRuns()
	_, after := c.run()
	c.expectRan("next run", after, "Adult")
	sameStatus(t, "next run", before, after, "IsAdult", "Adult")
	for _, r := range after {
		if strings.HasSuffix(r.Scope, "Adult") && r.Status != Killed {
			t.Errorf("next run: %s is %s, want Killed", fakeRunName(r), r.Status)
		}
	}
}

// TestRunErrorKeepsCompleted checks that a package whose tests fail with no mutant active does not
// cost the results of the packages before it, and that the error is still a *BaselineError.
func TestRunErrorKeepsCompleted(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	c.f.test(cmSub, "TestAdult").baselineBroken = true
	if _, err := Run(context.Background(), c.config()); !isBaselineError(err) {
		t.Fatalf("err = %v, want a *BaselineError", err)
	}
	expectPackages(t, c.saved(), cmPkg)
	c.f.test(cmSub, "TestAdult").baselineBroken = false
	c.f.takeRuns()
	_, got := c.run()
	c.expectRan("after fixing the test", got, "Adult")
}

// TestRunNoReuseSavesAtEnd checks that a run with NoReuse does not touch the previous results until
// it is complete.
func TestRunNoReuseSavesAtEnd(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	c.run("./sub")
	old := c.saved()
	expectPackages(t, old, cmSub)
	cfg := c.config()
	cfg.NoReuse = true
	c.interrupt(cfg, func(src string, _ instrument.Mutant) bool { return src == cmSub })
	if got := c.saved(); !reflect.DeepEqual(got, old) {
		t.Error("the interrupted run changed the snapshot")
	}
	c.runConfig(cfg)
	expectPackages(t, c.saved(), cmPkg, cmSub)
}

// TestRunSaveFails checks that a run whose results cannot be saved has the same results as any other,
// and one warning about it, however many saves failed. The error of an interrupted run, which has no
// report, says that nothing was saved.
func TestRunSaveFails(t *testing.T) {
	parallelRun(t)
	_, want := newFakeEnv(t, cacheModule, cacheWorld()).run()
	c := newFakeEnv(t, cacheModule, cacheWorld())
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	c.cacheDir = filepath.Join(file, ".gomutator")
	const note = "the results of the packages completed before this could not be saved"
	err := c.interrupt(c.config(), func(src string, _ instrument.Mutant) bool { return src == cmSub })
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), note) {
		t.Errorf("interrupted: err = %v, want context.Canceled with %q", err, note)
	}
	for _, noReuse := range []bool{false, true} { // with NoReuse, the only save is the one at the end
		cfg := c.config()
		cfg.NoReuse = noReuse
		rep, got := c.runConfig(cfg)
		sameStatus(t, "complete", want, got)
		if len(rep.Warnings) != 1 || !strings.HasPrefix(rep.Warnings[0], "could not save results to the cache in "+c.cacheDir+",") {
			t.Errorf("complete (NoReuse %v): warnings = %q, want one about the cache", noReuse, rep.Warnings)
		}
	}
}

// TestRunSaveRecovers checks that the results of a save that failed are part of the next one, at the end
// of the run as well as when the run is interrupted, and that the warning is not saved with them.
func TestRunSaveRecovers(t *testing.T) {
	parallelRun(t)
	for _, interrupted := range []bool{false, true} {
		c := newFakeEnv(t, cacheModule, cacheWorld())
		cfg := c.config()
		s := spy(&cfg)
		wrap := cfg.wrapStore
		cfg.wrapStore = func(st cache.Store) cache.Store {
			st = wrap(st)
			s.fail = func() error { s.fail = nil; return errors.New("in use") } // the first save only
			return st
		}
		want := []string{cmPkg}
		if interrupted {
			if err := c.interrupt(cfg, func(src string, _ instrument.Mutant) bool { return src == cmSub }); !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "in use") {
				t.Errorf("err = %v, want only context.Canceled", err)
			}
		} else {
			rep, _ := c.runConfig(cfg)
			if len(rep.Warnings) != 1 || !strings.HasSuffix(rep.Warnings[0], ": in use") {
				t.Errorf("warnings = %q, want one about the failed save", rep.Warnings)
			}
			want = append(want, cmSub)
		}
		expectPackages(t, c.saved(), want...)
		if rep, _ := c.run(); rep.Reused < 25 || len(rep.Warnings) != 0 {
			t.Errorf("interrupted %v: next run: reused = %d, warnings = %q; want at least 25 and none", interrupted, rep.Reused, rep.Warnings)
		}
	}
}

// TestRunResumeCrossPackage checks that, with --cross-package, the verdicts of a package are saved
// only after the tests of the other packages have been run too. b, which a imports, is evaluated
// first. b.Pos >→>= survives the tests of a and is killed by those of e2e.
func TestRunResumeCrossPackage(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	cfg := c.crossConfig(true)
	cfg.CacheDir = c.cacheDir
	const a, b, e2e = "example.com/cross/a", "example.com/cross/b", "example.com/cross/e2e"

	// Between the tests of a and those of e2e, >→>= has survived so far.
	ran := false
	c.interrupt(cfg, func(src string, m instrument.Mutant) bool {
		ran = ran || src == a && m.PkgPath == b
		return src == e2e
	})
	if !ran {
		t.Fatal("the mutants of b were not run with the tests of a before the run was canceled")
	}
	if got := c.saved(); got != nil {
		t.Fatalf("interrupted before the tests of e2e: saved %+v, want nothing", got)
	}

	// While the mutants of a are evaluated, b is complete.
	c.interrupt(cfg, func(_ string, m instrument.Mutant) bool { return m.PkgPath == a })
	saved := c.saved()
	expectPackages(t, saved, b)
	c.f.takeRuns()
	rep, _ := c.runConfig(cfg)
	checkCross(t, "next run", rep, crossAll)
	for _, r := range rep.Results {
		if r.Reused != (r.PkgPath == b) {
			t.Errorf("next run: %s: reused = %v", crossKey(r), r.Reused)
		}
		if e := saved[b].Mutants[r.Key]; r.PkgPath == b && (e.Status != r.Status.String() || e.KilledBy != r.KilledBy) {
			t.Errorf("%s was saved as %s(%s), want %s(%s)", crossKey(r), e.Status, e.KilledBy, r.Status, r.KilledBy)
		}
	}
	for _, r := range c.f.runs {
		if !strings.HasPrefix(r.name, "Sign ") {
			t.Errorf("next run: %s was run again", r.name)
		}
	}
}

const ceP1, ceP2, ceP3 = "example.com/ce/p1", "example.com/ce/p2", "example.com/ce/p3" // evaluated in this order

// newExcludeEnv returns an environment of three packages in which the build for p2 excludes a mutation
// site of p1, which has no tests, and the results of a run without any excluded site. The excluded site
// is in F, which has 5 mutants, as many as G, the other function of p1.
func newExcludeEnv(t *testing.T) (*fakeEnv, map[string]MutantResult) {
	t.Helper()
	test := "\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) { F(1) }\n"
	c := newFakeEnv(t, map[string]string{
		"go.mod":       "module example.com/ce\n\ngo 1.22\n",
		"p1/f.go":      "package p1\n\nfunc F(n int) bool { return n > 1 }\n\nfunc G(n int) bool { return n < 2 }\n", // no tests
		"p2/f.go":      "package p2\n\nimport \"example.com/ce/p1\"\n\nfunc F(n int) bool { return p1.F(n) && n > 2 }\n",
		"p2/f_test.go": "package p2" + test,
		"p3/f.go":      "package p3\n\nfunc F(n int) bool { return n > 3 }\n",
		"p3/f_test.go": "package p3" + test,
	}, map[string][]*fakeTest{
		ceP2: {{name: "TestF", covers: []string{"F"}}},
		ceP3: {{name: "TestF", covers: []string{"F"}}},
	})
	cfg := c.config()
	cfg.CacheDir = ""
	_, all := c.runConfig(cfg)
	c.f.badSites = map[int]string{}
	for _, r := range all {
		if r.PkgPath == ceP1 && r.Scope == "func F" {
			c.f.badSites[r.Site] = "does not compile"
		}
	}
	if len(c.f.badSites) != 1 {
		t.Fatalf("got %d sites that break the build, want 1", len(c.f.badSites))
	}
	return c, all
}

// TestRunResumeCompileError checks that, when the build for a package excludes a mutation site of an
// earlier one, which has been saved already, the next save corrects its entry.
func TestRunResumeCompileError(t *testing.T) {
	parallelRun(t)
	const p1, p2, p3 = ceP1, ceP2, ceP3
	c, all := newExcludeEnv(t)
	expect := func(step string, compileErrors int) {
		t.Helper()
		got := 0
		for k, e := range c.saved()[p1].Mutants {
			want := NoCoverage
			if compileErrors > 0 && all[k].Scope == "func F" {
				want = CompileError
			}
			if e.Status != want.String() {
				t.Errorf("%s: p1 %s is saved as %s, want %s", step, fakeRunName(all[k]), e.Status, want)
			}
			if e.Status == CompileError.String() {
				got++
			}
		}
		if got != compileErrors {
			t.Errorf("%s: %d mutants of p1 are saved as CompileError, want %d", step, got, compileErrors)
		}
	}
	in := func(pkg string) func(string, instrument.Mutant) bool {
		return func(src string, _ instrument.Mutant) bool { return src == pkg }
	}
	c.interrupt(c.config(), in(p2))
	expectPackages(t, c.saved(), p1)
	expect("interrupted in p2", 0) // as if only p1 had been run
	c.interrupt(c.config(), in(p3))
	expectPackages(t, c.saved(), p1, p2)
	expect("interrupted in p3", 5)
	rep, _ := c.run()
	expect("complete", 5)
	if rep.Count(CompileError) != 5 || rep.Count(NoCoverage) != 5 || rep.Count(Killed) != 10 {
		t.Errorf("complete: CompileError %d, NoCoverage %d, Killed %d; want 5, 5, 10", rep.Count(CompileError), rep.Count(NoCoverage), rep.Count(Killed))
	}
}
