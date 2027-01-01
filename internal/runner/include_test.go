package runner

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// newIncludeEnv returns an environment whose module is a git repository, and the configuration of a run
// with Config.IncludeTestChanges, all mutators, and the last commit as the base.
func newIncludeEnv(t *testing.T, module map[string]string, world map[string][]*fakeTest) (*fakeEnv, Config) {
	t.Helper()
	c := newFakeEnv(t, module, world)
	commitAll(t, c.dir)
	cfg := c.config()
	cfg.Mutators, cfg.Since, cfg.IncludeTestChanges = nil, "HEAD", true
	return c, cfg
}

// withoutSince returns cfg for a run of all mutants.
func withoutSince(cfg Config) Config {
	cfg.Since, cfg.IncludeTestChanges = "", false
	return cfg
}

// funcsOf returns the sorted names of the functions that the mutants of got are in, with the package if it is
// not cmPkg.
func funcsOf(got map[string]MutantResult) []string {
	seen := map[string]bool{}
	for _, r := range got {
		name := r.Scope[strings.LastIndex(r.Scope, " ")+1:]
		if r.PkgPath != cmPkg {
			name = r.PkgPath + "." + name
		}
		seen[name] = true
	}
	return slices.Sorted(maps.Keys(seen))
}

// TestRunIncludeTestChanges changes one test and checks that exactly the mutants that it covers are
// evaluated and merged into the previous results, although no code changed, that those that it no longer
// detects are found, and that a repeated run reuses the verdicts.
func TestRunIncludeTestChanges(t *testing.T) {
	parallelRun(t)
	c, cfg := newIncludeEnv(t, cacheModule, cacheWorld())
	_, all := c.runConfig(withoutSince(cfg))
	c.f.takeRuns()
	old := c.saved()

	// Without any change, nothing is selected and nothing is built.
	rep, got := c.runConfig(cfg)
	expectRuns(t, "no change", rep, 0, 0, 0)
	if len(got) != 0 || rep.Total != len(all) || !rep.IncludeTestChanges {
		t.Errorf("no change: %d results of %d", len(got), rep.Total)
	}

	c.edit("a_test.go", "Discount(9999) != 9999 || ", "")
	c.f.test(cmPkg, "TestDiscount").survive = append(c.f.test(cmPkg, "TestDiscount").survive, "Discount >=→<=")
	lost := keyOf(t, all, "Discount >=→<=")
	if all[lost].Status != Killed {
		t.Fatalf("before the change: %s", all[lost].Status)
	}

	// Without the flag, a change to a test selects nothing.
	plain := cfg
	plain.IncludeTestChanges = false
	if rep, got := c.runConfig(plain); len(got) != 0 || rep.CoverBuilds != 0 {
		t.Errorf("without the flag: %d results, %d coverage builds", len(got), rep.CoverBuilds)
	}

	rep, got = c.runConfig(cfg)
	if funcs := funcsOf(got); !slices.Equal(funcs, []string{"Discount"}) {
		t.Errorf("mutants of %q, want only Discount", funcs)
	}
	if !slices.Equal(c.f.coverBuilds, []string{cmPkg}) || rep.Reused != 0 {
		t.Errorf("coverage builds %q, %d reused; want only %s, and none", c.f.coverBuilds, rep.Reused, cmPkg)
	}
	c.expectRan("weaker test", got, "Discount")
	for k, r := range got {
		want := all[k].Status
		if k == lost {
			want = Survived
		}
		if r.Status != want {
			t.Errorf("%s: %s, want %s", fakeRunName(r), r.Status, want)
		}
	}
	want := []string{weakenedWarning(cmPkg, "HEAD", []MutantResult{got[lost]})}
	if !slices.Equal(rep.Warnings, want) || !strings.Contains(want[0], "but not any more: 1:\n  a.go:10:11 ROR >= → <= (now Survived)") {
		t.Errorf("warnings %q, want %q", rep.Warnings, want)
	}
	now := c.saved()
	expectMerged(t, old[cmPkg].Mutants, now[cmPkg].Mutants, got)
	if !reflect.DeepEqual(now[cmSub], old[cmSub]) {
		t.Errorf("the entries of %s changed", cmSub)
	}
	if len(now[cmPkg].Warnings) != 0 {
		t.Errorf("saved the warnings %q", now[cmPkg].Warnings)
	}

	// Again: the coverage is needed for the selection, but no mutant is run.
	rep, again := c.runConfig(cfg)
	expectRuns(t, "again", rep, 0, 1, 0)
	if rep.Reused != len(got) || !slices.Equal(rep.Warnings, want) {
		t.Errorf("again: %d of %d reused, warnings %q, want %q", rep.Reused, len(got), rep.Warnings, want)
	}
	sameStatus(t, "again", got, again)

	// A full run reuses everything that the change does not affect, and does not take over a verdict from
	// before the change.
	c.f.takeRuns()
	_, after := c.runConfig(withoutSince(cfg))
	c.expectRan("full", after)
	if after[lost].Status != Survived {
		t.Errorf("full run: %s, want Survived", after[lost].Status)
	}
	// Now there are results for every mutant of the package, but the selection stays the same.
	_, again = c.runConfig(cfg)
	c.expectRan("after the full run", again)
	sameStatus(t, "after the full run", got, again)

	// Undo the change: the verdicts from before it are valid again.
	c.edit("a_test.go", "if Discount(10000)", "if Discount(9999) != 9999 || Discount(10000)")
	if _, got := c.runConfig(withoutSince(cfg)); got[lost].Status != Killed {
		t.Errorf("undone: %s, want Killed", got[lost].Status)
	}
}

// TestRunIncludeTestChangesSelection checks which functions' mutants are selected for several kinds of
// changes, together with those of changed code. In the module, no test covers F and Unused.
func TestRunIncludeTestChangesSelection(t *testing.T) {
	covered := []string{"Discount", "IsAdult", "Steps"}
	module := maps.Clone(cacheModule)
	module["x_test.go"] = "package cm_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/cm\"\n)\n\nfunc TestOutside(t *testing.T) {\n\tcm.Steps(1)\n}\n\nfunc TestSame(t *testing.T) {}\n"
	module["testdata/in.txt"] = "in\n"
	for name, tt := range map[string]struct {
		change func(c *fakeEnv)
		want   []string
	}{
		"external package": {func(c *fakeEnv) { c.edit("x_test.go", "Steps(1)", "Steps(2)") }, []string{"Steps"}},
		"line deleted":     {func(c *fakeEnv) { c.edit("a_test.go", "\t\tt.Error(\"IsAdult\")\n", "") }, []string{"IsAdult"}},
		"two tests": {func(c *fakeEnv) {
			c.edit("a_test.go", "IsAdult(20)", "IsAdult(21)")
			c.edit("x_test.go", "Steps(1)", "Steps(2)")
		}, []string{"IsAdult", "Steps"}},
		"test that covers nothing": {func(c *fakeEnv) {
			c.edit("x_test.go", "func TestSame(t *testing.T) {}", "func TestSame(t *testing.T) { t.Log() }")
		}, nil},
		"test deleted": {func(c *fakeEnv) {
			c.edit("x_test.go", "func TestSame(t *testing.T) {}\n", "")
			c.f.pkgs[cmPkg].tests = c.f.pkgs[cmPkg].tests[:4]
		}, covered},
		// No test covers IsAdult after this.
		"only test of a function deleted": {func(c *fakeEnv) {
			c.edit("a_test.go", "func TestIsAdult(t *testing.T) {\n\tif !IsAdult(20) || IsAdult(10) {\n\t\tt.Error(\"IsAdult\")\n\t}\n}\n", "")
			c.f.pkgs[cmPkg].tests = c.f.pkgs[cmPkg].tests[1:]
		}, []string{"Discount", "Steps"}},
		"helper added": {func(c *fakeEnv) { c.edit("a_test.go", "func TestDiscount", "func helper() {}\n\nfunc TestDiscount") }, covered},
		"file deleted": {func(c *fakeEnv) {
			if err := os.Remove(filepath.Join(c.dir, "x_test.go")); err != nil {
				c.t.Fatal(err)
			}
			c.f.pkgs[cmPkg].tests = c.f.pkgs[cmPkg].tests[:3]
		}, covered},
		"file added": {func(c *fakeEnv) { writeModule(c.t, c.dir, map[string]string{"n_test.go": "package cm\n"}) }, covered},
		"testdata":   {func(c *fakeEnv) { c.edit("testdata/in.txt", "in", "out") }, covered},
		"code":       {func(c *fakeEnv) { c.edit("a.go", "return a > b }", "return a > b } //") }, []string{"Unused"}},
		"code and test": {func(c *fakeEnv) {
			c.edit("a.go", "return a > b }", "return a > b } //")
			c.edit("a_test.go", "IsAdult(20)", "IsAdult(21)")
		}, []string{"IsAdult", "Unused"}},
		"code, and tests of another package": {func(c *fakeEnv) {
			c.edit("a.go", "return a > b }", "return a > b } //")
			c.edit("sub/s_test.go", "Adult(20)", "Adult(21)")
		}, []string{"Unused", "example.com/cm/sub.Adult"}},
	} {
		t.Run(name, func(t *testing.T) {
			parallelRun(t)
			world := cacheWorld()
			world[cmPkg] = append(world[cmPkg], &fakeTest{name: "TestOutside", covers: []string{"Steps"}}, &fakeTest{name: "TestSame"})
			c, cfg := newIncludeEnv(t, module, world)
			tt.change(c)
			_, got := c.runConfig(cfg)
			if funcs := funcsOf(got); !slices.Equal(funcs, tt.want) {
				t.Errorf("mutants of %q, want %q", funcs, tt.want)
			}
			// The same mutants, with the same verdicts, without the selection of tests by infection, and with
			// several launches at once.
			for step, change := range map[string]func(*Config){
				"no infection": func(cfg *Config) { cfg.NoInfection = true },
				"parallel":     func(cfg *Config) { cfg.Parallel = 4 },
			} {
				cfg := cfg
				cfg.CacheDir = ""
				change(&cfg)
				_, same := c.runConfig(cfg)
				sameStatus(t, step, got, same)
			}
			// These verdicts are those of a full run, which reuses them, and evaluates the others.
			_, all := c.runConfig(withoutSince(cfg))
			for k, r := range got {
				if f := all[k]; f.Status != r.Status || !f.Reused && r.Status != NoCoverage {
					t.Errorf("full run: %s is %s (reused %v), want %s", fakeRunName(f), f.Status, f.Reused, r.Status)
				}
			}
			if n := len(got); len(all) <= n {
				t.Errorf("full run: %d results, and %d before", len(all), n)
			}
		})
	}
}

// TestRunIncludeTestChangesStage1 checks that packages whose tests have not changed are reused without
// any build, even if the tests of another one have.
func TestRunIncludeTestChangesStage1(t *testing.T) {
	parallelRun(t)
	c, cfg := newIncludeEnv(t, cacheModule, cacheWorld())
	c.edit("a.go", "return a > b }", "return a > b } //")
	c.runConfig(withoutSince(cfg))
	c.edit("sub/s_test.go", "Adult(20)", "Adult(21)")
	c.f.takeRuns()
	_, got := c.runConfig(cfg)
	if !slices.Equal(c.f.coverBuilds, []string{cmSub}) {
		t.Errorf("coverage builds %q, want only %s", c.f.coverBuilds, cmSub)
	}
	for _, r := range got {
		if r.PkgPath == cmPkg && !r.Reused {
			t.Errorf("%s was not reused", fakeRunName(r))
		}
	}
	c.expectRan("sub", got, "Adult")
}

// TestRunIncludeTestChangesNoCoverage checks that the mutants that the only test that covered them does not
// cover any more are selected, and that a warning names those that it detected, but only as long as the test is
// not in the same version as then, and the code of the function is.
func TestRunIncludeTestChangesNoCoverage(t *testing.T) {
	parallelRun(t)
	c, cfg := newIncludeEnv(t, cacheModule, cacheWorld())
	c.runConfig(withoutSince(cfg))
	test := c.f.test(cmPkg, "TestIsAdult")
	c.edit("a_test.go", "!IsAdult(20) || IsAdult(10)", "false")
	test.covers = nil
	// Six mutants, one of which TestIsAdult has missed.
	expect := func(step string, n, warned int) {
		t.Helper()
		rep, got := c.runConfig(cfg)
		if rep.Count(NoCoverage) != n || len(got) != n || n > 0 && !slices.Equal(funcsOf(got), []string{"IsAdult"}) {
			t.Errorf("%s: %d NoCoverage of %q, want %d of IsAdult", step, rep.Count(NoCoverage), funcsOf(got), n)
		}
		expectWeakened(t, step, rep, cmPkg, warned)
	}
	expect("not covered", 6, 5)
	expect("again", 6, 5)
	// If the code of the function changed as well, that may be the reason.
	c.edit("a.go", "return age >= 18", "return age >= 21")
	expect("with a change to the function", 6, 0)
	commitAll(t, c.dir)

	// A test that detected the mutants in its current version did not become weaker, whatever else is the
	// reason why it does not cover them any more.
	c.edit("a_test.go", "false", "!IsAdult(30)")
	test.covers = []string{"IsAdult"}
	if rep, got := c.runConfig(cfg); len(got) != 6 || rep.Count(Killed) != 5 {
		t.Errorf("covered again: %d of %d Killed, want 5 of 6", rep.Count(Killed), len(got))
	}
	test.covers = nil
	expect("same test", 0, 0)
	c.edit("a_test.go", "!IsAdult(30)", "!IsAdult(40)")
	expect("changed again", 6, 5)
}

// TestWeakenedWarning checks that a long list is cut off.
func TestWeakenedWarning(t *testing.T) {
	w := weakenedWarning("example.com/p", "main", make([]MutantResult, maxListed+2))
	if lines := strings.Split(w, "\n"); len(lines) != 1+maxListed+1 || strings.Count(w, "\n  ") != maxListed+1 || strings.Count(w, "(now ") != maxListed ||
		!strings.HasSuffix(lines[0], "any more: 7:") || lines[maxListed+1] != "  and 2 more" {
		t.Errorf("warning %q", w)
	}
}

// TestRunIncludeTestChangesPerLine checks that the limit for each line applies to the mutants that are
// selected in the end: one that no changed test covers must not take the place of one that is covered.
func TestRunIncludeTestChangesPerLine(t *testing.T) {
	parallelRun(t)
	module := map[string]string{
		"go.mod":    "module example.com/cm\n\ngo 1.22\n",
		"a.go":      "package cm\n\nfunc Low(a int) bool { return a < 1 }; func High(a int) bool { return a > 5 }; func None(a int) bool { return a > 7 }\n",
		"a_test.go": "package cm\n\nimport \"testing\"\n\nfunc TestLow(t *testing.T) { Low(1) }\n\nfunc TestHigh(t *testing.T) { High(1) }\n",
	}
	c, cfg := newIncludeEnv(t, module, map[string][]*fakeTest{cmPkg: {{name: "TestLow", covers: []string{"Low"}}, {name: "TestHigh", covers: []string{"High"}}}})
	for _, name := range []string{"Low", "High"} {
		c.edit("a_test.go", name+"(1)", name+"(2)")
		perLine := cfg
		perLine.MutantsPerLine = 1
		rep, got := c.runConfig(perLine)
		if funcs := funcsOf(got); !slices.Equal(funcs, []string{name}) {
			t.Errorf("mutants of %q, want only %s", funcs, name)
		}
		if n := rep.CountPending(SampledOut); n != len(got)-1 || n == 0 || rep.Count(Killed) != 1 {
			t.Errorf("%s: %d left out and %d Killed of %d, want all but one, and one", name, n, rep.Count(Killed), len(got))
		}
		// It has no effect on mutants that Only names.
		only := slices.Sorted(maps.Keys(got))
		if rep, got := c.only(perLine, only...); len(got) != len(only) || rep.Count(Killed) != len(only) {
			t.Errorf("only %s: %d of %d Killed, want %d", name, rep.Count(Killed), len(got), len(only))
		}
		commitAll(t, c.dir)
	}
}

// TestRunIncludeTestChangesBudget lets the time be up at many points. Whatever is not known to be left out
// is Pending until there is a verdict, only the verdicts are saved, and the next run goes on from there.
func TestRunIncludeTestChangesBudget(t *testing.T) {
	parallelRun(t)
	setup := func() (*fakeEnv, Config) {
		c, cfg := newIncludeEnv(t, cacheModule, cacheWorld())
		c.edit("a.go", "return a > b }", "return a > b } //")
		c.edit("a_test.go", "IsAdult(20)", "IsAdult(21)")
		c.edit("sub/s_test.go", "Adult(20)", "Adult(21)")
		return c, cfg
	}
	full, cfg := setup()
	clock := useClock(&cfg, full.f)
	_, want := full.runConfig(cfg)
	whole := clock.elapsed
	partial, early := 0, 0
	for limit := time.Second; limit <= whole+time.Second; limit += max(time.Second, whole/12) {
		c, cfg := setup()
		budgeted := cfg
		useClock(&budgeted, c.f)
		budgeted.TimeBudget = limit
		rep, got := c.runConfig(budgeted)
		pending := pendingKeys(t, got)
		for k, r := range got {
			if r.Status != Pending && r.Status != want[k].Status {
				t.Errorf("%s: %s is %s, want %s", limit, fakeRunName(r), r.Status, want[k].Status)
			}
		}
		for k, r := range want {
			if _, ok := got[k]; !ok {
				t.Errorf("%s: nothing is said about %s", limit, fakeRunName(r))
			}
		}
		switch n := len(got) - len(pending); {
		case len(got) > len(want):
			early++
		case n > 0 && n < len(got):
			partial++
		}
		if len(pending) > 0 && !slices.ContainsFunc(rep.Warnings, func(w string) bool {
			return strings.HasPrefix(w, strings.SplitAfter(budgetWarning(limit, len(pending), len(got), true, true), "score")[0])
		}) {
			t.Errorf("%s: %d of %d Pending, but the warnings are %q", limit, len(pending), len(got), rep.Warnings)
		}
		c.expectSavedVerdicts(limit.String(), got)

		// A run that has no time at all still shows the verdicts so far.
		none := cfg
		none.TimeBudget = time.Nanosecond
		_, reused := c.runConfig(none)
		for k, r := range got {
			if r.Status != Pending && r.Status != NoCoverage && reused[k].Status != r.Status {
				t.Errorf("no time after %s: %s is %s, want %s", limit, fakeRunName(r), reused[k].Status, r.Status)
			}
		}

		rep, got = c.runConfig(cfg)
		sameStatus(t, "after "+limit.String(), want, got)
		for k, r := range got {
			if !r.Reused && r.Status != NoCoverage && !slices.Contains(pending, k) {
				t.Errorf("after %s: %s was evaluated again", limit, fakeRunName(r))
			}
		}
		if rep.Count(Pending) != 0 || len(rep.Warnings) != 0 {
			t.Errorf("after %s: %d Pending, warnings %q", limit, rep.Count(Pending), rep.Warnings)
		}
	}
	if partial == 0 || early == 0 {
		t.Errorf("%d limits left some of the selected mutants Pending, and %d ended before the selection; want both", partial, early)
	}
}

// TestRunIncludeTestChangesOnly checks keys together with changed tests: one that is covered by them is
// evaluated, one that is not gives a warning, and if none is left, that is an error.
func TestRunIncludeTestChangesOnly(t *testing.T) {
	parallelRun(t)
	c, cfg := newIncludeEnv(t, cacheModule, cacheWorld())
	c.edit("a.go", "return a > b }", "return a > b } //gomutator:ignore all reason")
	_, all := c.runConfig(withoutSince(cfg))
	c.edit("a_test.go", "IsAdult(20)", "IsAdult(21)")
	covered, other, sub, ignored := keyOf(t, all, "IsAdult >=→>"), keyOf(t, all, "Discount >=→>"), keyOf(t, all, "Adult <→>"), keyOf(t, all, "Unused >→<")

	rep, got := c.only(cfg, covered)
	if len(got) != 1 || got[covered].Status != Survived || len(rep.Warnings) != 0 {
		t.Errorf("covered: results %+v, warnings %q", rep.Results, rep.Warnings)
	}
	rep, got = c.only(cfg, sub, covered, other, ignored)
	if len(got) != 2 || got[covered].Status != Survived || got[ignored].Status != Ignored {
		t.Errorf("several: results %+v", rep.Results)
	}
	if len(rep.Warnings) != 2 || !strings.Contains(rep.Warnings[0], sub) || !strings.Contains(rep.Warnings[1], other) ||
		!strings.Contains(rep.Warnings[1], "neither overlaps the changes of --since HEAD nor is (or was) covered by a changed test") {
		t.Errorf("several: warnings %q, want one about %s and one about %s", rep.Warnings, sub, other)
	}
	for _, k := range []string{sub, other} {
		cfg.Only = []string{k}
		c.f.takeRuns()
		if _, err := Run(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "--only: none of the selected mutants overlap the changes of --since HEAD or are (or were) covered by a changed test") {
			t.Errorf("%s: err = %v, want an error because nothing is left", fakeRunName(all[k]), err)
		}
		if k == sub && len(c.f.coverBuilds) != 0 {
			t.Errorf("coverage builds %q for a package without any changes", c.f.coverBuilds)
		}
	}
}

// TestRunIncludeTestChangesIgnored checks that mutants that are not evaluated anyway are only reported and
// counted if they overlap the changes.
func TestRunIncludeTestChangesIgnored(t *testing.T) {
	parallelRun(t)
	module := maps.Clone(cacheModule)
	module["a.go"] = strings.Replace(module["a.go"], "return age >= 18 }", "return age >= 18 } //gomutator:ignore all reason", 1)
	module["b.go"] = "package cm\n\nfunc Skipped(a int) bool { return a > 1 }\n"
	c, cfg := newIncludeEnv(t, module, cacheWorld())
	cfg.ExcludeFiles = []string{"b.go"}
	c.edit("a_test.go", "import \"testing\"", "import \"testing\"\n\nvar x = 1")
	rep, got := c.runConfig(cfg)
	if funcs := funcsOf(got); !slices.Equal(funcs, []string{"Discount", "Steps"}) || rep.ExcludedMutants != 0 {
		t.Errorf("mutants of %q, %d excluded; want those of Discount and Steps, and none", funcs, rep.ExcludedMutants)
	}
}

// TestRunIncludeTestChangesErrors checks that Run rejects settings that do not go together.
func TestRunIncludeTestChangesErrors(t *testing.T) {
	c := newFakeEnv(t, cacheModule, cacheWorld())
	for want, change := range map[string]func(*Config){
		"--include-test-changes requires --since":              func(*Config) {},
		"--include-test-changes cannot be used with --dry-run": func(cfg *Config) { cfg.Since, cfg.DryRun = "HEAD", true },
	} {
		cfg := c.config()
		cfg.IncludeTestChanges = true
		change(&cfg)
		if _, err := Run(context.Background(), cfg); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
}

// TestRunIncludeTestChangesCross checks that, with --cross-package, a changed test also selects the mutants
// that it covers in other packages, and that these are evaluated with all tests as usual. go list is real.
func TestRunIncludeTestChangesCross(t *testing.T) {
	const a, b, e2e = "example.com/cross/a.", "example.com/cross/b.", "example.com/cross/e2e"
	editA := func(c *fakeEnv) { c.edit("a/a_test.go", "Sign(5)", "Sign(6)") }
	editB := func(c *fakeEnv) { c.edit("b/b_test.go", "Pos(1)", "Pos(2)") }
	editE2E := func(c *fakeEnv) { c.edit("e2e/e2e_test.go", `"Pos(0)"`, `"Pos"`) }
	for name, tt := range map[string]struct {
		change          func(c *fakeEnv)
		off, fast, full []string // functions whose mutants are selected in each mode
	}{
		// In fast mode, the tests of other packages are not used for Pos, because TestPos covers it.
		"own and other package": {editA, []string{a + "Sign"}, []string{a + "Sign", b + "Unused"}, []string{a + "Sign", b + "Pos", b + "Unused"}},
		"own package":           {editB, []string{b + "Pos"}, []string{b + "Pos"}, []string{b + "Pos"}},
		"package without code":  {editE2E, nil, nil, []string{b + "Pos"}},
	} {
		t.Run(name, func(t *testing.T) {
			parallelRun(t)
			module, world := scopeModule()
			c, cfg := newIncludeEnv(t, module, world)
			c.f.list = memoList(realToolchain{}.listDeps)
			tt.change(c)
			for mode, want := range map[string][]string{"off": tt.off, "fast": tt.fast, "full": tt.full} {
				cfg := cfg
				cfg.CacheDir = ""
				cfg.CrossPackage, cfg.CrossUncovered = mode != "off", mode == "fast"
				_, all := c.runConfig(withoutSince(cfg))
				c.f.takeRuns()
				_, got := c.runConfig(cfg)
				if funcs := funcsOf(got); !slices.Equal(funcs, want) {
					t.Errorf("%s: mutants of %q, want %q", mode, funcs, want)
				}
				for k, r := range got {
					if r.Status != all[k].Status || r.KilledBy != all[k].KilledBy {
						t.Errorf("%s: %s is %s (%s), want %s (%s)", mode, crossKey(r), r.Status, r.KilledBy, all[k].Status, all[k].KilledBy)
					}
				}
				if name == "own package" && mode == "fast" && slices.Contains(c.f.coverBuilds, e2e) {
					t.Errorf("fast: the coverage of %s was measured, although its tests do not matter", e2e)
				}
			}
		})
	}
}

// TestRunIncludeTestChangesHelpers checks that go list finds the packages that only the tests import, and
// the files that they embed.
func TestRunIncludeTestChangesHelpers(t *testing.T) {
	parallelRun(t)
	module := maps.Clone(depsModule)
	module["e_test.go"] = "package dl\n\nimport _ \"embed\"\n\n//go:embed golden\nvar golden string\n"
	module["golden"] = "g\n"
	world := depsWorld()
	c, cfg := newIncludeEnv(t, module, world)
	c.f.list = realToolchain{}.listDeps
	for name, change := range map[string]func(){
		"helper package": func() { c.edit("testutil/u.go", `"failed"`, `"no"`) },
		"embedded file":  func() { c.edit("golden", "g", "h") },
	} {
		change()
		_, got := c.runConfig(cfg)
		funcs := map[string]bool{}
		for _, r := range got {
			funcs[r.Scope] = true
		}
		if !funcs["func Over"] || !funcs["func Under"] {
			t.Errorf("%s: mutants of %v, want Over and Under", name, funcs)
		}
		commitAll(t, c.dir)
	}
	if _, got := c.runConfig(cfg); len(got) != 0 {
		t.Errorf("no change: %d results", len(got))
	}
}

// TestRunIncludeTestChangesReal weakens a test of each kind of test package with the real go and git. The
// mutants that it covers are evaluated again, although the cache has verdicts from before, and those that it
// detected survive.
func TestRunIncludeTestChangesReal(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, map[string]string{
		"go.mod": "module example.com/inc\n\ngo 1.22\n",
		"a.go":   "package inc\n\nfunc Adult(n int) bool { return n >= 18 }\n\nfunc Big(n int) bool { return n > 100 }\n\nfunc Unused(n int) bool { return n > 1 }\n",
		"a_test.go": `package inc

import "testing"

func TestAdult(t *testing.T) {
	t.Run("boundary", func(t *testing.T) {
		if !Adult(18) || Adult(17) {
			t.Error("Adult")
		}
	})
}
`,
		"x_test.go": `package inc_test

import (
	"testing"

	"example.com/inc"
)

func TestBig(t *testing.T) {
	if inc.Big(100) || !inc.Big(101) {
		t.Error("Big")
	}
}
`,
	})
	commitAll(t, dir)
	cfg := Config{Parallel: testParallel, Mutators: rorOnly, Dir: dir, CacheDir: t.TempDir(), ToolVersion: "test"}
	run := func(cfg Config) (*Report, map[string]MutantResult) {
		t.Helper()
		rep, err := Run(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		return rep, results(rep)
	}
	_, before := run(cfg)
	cfg.Since, cfg.IncludeTestChanges = "HEAD", true
	for _, tt := range []struct{ file, old, new, scope string }{
		{"a_test.go", "!Adult(18) || Adult(17)", "!Adult(18)", "func Adult"},
		{"x_test.go", "inc.Big(100) || !inc.Big(101)", "!inc.Big(101)", "func Big"},
	} {
		editFile(t, dir, tt.file, tt.old, tt.new)
		rep, got := run(cfg)
		weaker := 0
		for k, r := range got {
			if r.Scope != tt.scope {
				t.Errorf("%s: a mutant of %s was selected", tt.file, r.Scope)
			}
			if r.Status == Survived && before[k].Status == Killed {
				weaker++
			}
		}
		if len(got) != 5 || weaker == 0 || len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "may have become weaker") {
			t.Errorf("%s: %d results, %d survive that were Killed before, warnings %q; want 5, some, and one", tt.file, len(got), weaker, rep.Warnings)
		}
		editFile(t, dir, tt.file, tt.new, tt.old)
	}
}
