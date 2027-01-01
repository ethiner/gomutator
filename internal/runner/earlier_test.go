package runner

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/diff"
)

// reachModule has the function F, which TestF checks and TestNeg only executes, and G, which only TestG covers.
var reachModule = map[string]string{
	"go.mod":    "module example.com/cm\n\ngo 1.22\n",
	"a.go":      "package cm\n\nfunc F(n int) bool { return n > 0 }\n\nfunc G(n int) bool { return n < 0 }\n",
	"a_test.go": "package cm\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) {\n\tif !F(1) || F(0) || F(-1) {\n\t\tt.Error(\"F\")\n\t}\n}\n\nfunc TestNeg(t *testing.T) { F(-1) }\n\nfunc TestG(t *testing.T) {\n\tif !G(-1) || G(0) || G(1) {\n\t\tt.Error(\"G\")\n\t}\n}\n",
}

func reachWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{cmPkg: {
		{name: "TestF", covers: []string{"F"}},
		{name: "TestNeg", covers: []string{"F"}, survive: []string{"F >→<", "F >→<=", "F >→>=", "F >→==", "F >→!=", "F return→zero value"}},
		{name: "TestG", covers: []string{"G"}},
	}}
}

// dropF changes TestF so that it does not call F any more.
func dropF(c *fakeEnv) {
	c.edit("a_test.go", "!F(1) || F(0) || F(-1)", "false")
	c.f.test(cmPkg, "TestF").covers = nil
}

// undetected returns the number of results that are Survived or NoCoverage.
func undetected(rep *Report) int { return rep.Count(Survived) + rep.Count(NoCoverage) }

// expectWeakened checks that the warnings of rep are about n mutants of the package pkg that changed tests do
// not detect any more, or that there are none if n is 0.
func expectWeakened(t *testing.T, step string, rep *Report, pkg string, n int) {
	t.Helper()
	var got []string
	for _, w := range rep.Warnings {
		if strings.Contains(w, "may have become weaker") {
			got = append(got, w)
		}
	}
	switch {
	case n == 0 && len(got) == 0:
	case n == 0 || len(got) != 1 || !strings.HasPrefix(got[0], pkg+": ") || !strings.Contains(got[0], fmt.Sprintf("but not any more: %d:\n  ", n)):
		t.Errorf("%s: warnings %q, want one about %d mutants of %s", step, rep.Warnings, n, pkg)
	case rep.Count(NoCoverage) == 0 && strings.Contains(got[0], "(now NoCoverage)"):
		t.Errorf("%s: nothing is NoCoverage, but the warning is %q", step, got[0])
	}
}

// TestRunIncludeTestChangesReachLost changes a test so that it does not reach a function any more that another
// test still executes without checking it. No changed test covers the mutants now, but they must not be left
// out, however often the run is repeated and whatever else changes.
func TestRunIncludeTestChangesReachLost(t *testing.T) {
	parallelRun(t)
	c, cfg := newIncludeEnv(t, reachModule, reachWorld())
	before, _ := c.runConfig(withoutSince(cfg))
	if n := undetected(before); n != 0 {
		t.Fatalf("before the change: %d undetected", n)
	}
	dropF(c)
	c.f.takeRuns()

	rep, got := c.runConfig(cfg)
	if funcs := funcsOf(got); !slices.Equal(funcs, []string{"F"}) || rep.Count(Survived) != len(got) {
		t.Errorf("mutants of %q, %d of %d Survived; want only F, and all", funcs, rep.Count(Survived), len(got))
	}
	c.expectRan("changed", got, "F")
	expectWeakened(t, "changed", rep, cmPkg, len(got))
	fresh := withoutSince(cfg)
	fresh.CacheDir = ""
	_, all := c.runConfig(fresh)
	c.f.takeRuns()

	// Again: the newest results do not depend on TestF any more.
	rep, again := c.runConfig(cfg)
	sameStatus(t, "again", got, again)
	c.expectRan("again", again)
	expectWeakened(t, "again", rep, cmPkg, len(got))
	// A full run takes the verdicts over, and has the same ones as without previous results.
	_, full := c.runConfig(withoutSince(cfg))
	sameStatus(t, "full run", all, full)
	c.expectRan("full run", full)
	rep, again = c.runConfig(cfg)
	sameStatus(t, "after the full run", got, again)
	expectWeakened(t, "after the full run", rep, cmPkg, len(got))

	// The limits apply to these mutants like to any others.
	limited := cfg
	limited.MutantsPerLine = 1
	if rep, sampled := c.runConfig(limited); len(sampled) != len(got) || rep.Count(Survived) != 1 || rep.CountPending(SampledOut) != len(got)-1 {
		t.Errorf("one per line: %d results, %d Survived, %d left out; want %d, 1, and the others", len(sampled), rep.Count(Survived), rep.CountPending(SampledOut), len(got))
	}
	one, other := keyOf(t, got, "F >→>="), keyOf(t, all, "G <→<=")
	if rep, only := c.only(cfg, one, other); len(only) != 1 || only[one].Status != Survived || !slices.ContainsFunc(rep.Warnings, func(w string) bool { return strings.Contains(w, other) }) {
		t.Errorf("--only: results %+v, warnings %q; want %s, and a warning about %s", rep.Results, rep.Warnings, one, other)
	}

	// A new test detects one of them. The others are still there.
	c.edit("a_test.go", "func TestNeg", "func TestZero(t *testing.T) {\n\tif F(0) {\n\t\tt.Error(\"F\")\n\t}\n}\n\nfunc TestNeg")
	kept := slices.DeleteFunc(slices.Clone(c.f.test(cmPkg, "TestNeg").survive), func(s string) bool { return s == "F >→>=" })
	c.f.pkgs[cmPkg].tests = append(c.f.pkgs[cmPkg].tests, &fakeTest{name: "TestZero", covers: []string{"F"}, survive: kept})
	rep, got = c.runConfig(cfg)
	if got[one].Status != Killed || rep.Count(Survived) != len(got)-1 {
		t.Errorf("with TestZero: %s, %d of %d Survived; want Killed, and all others", got[one].Status, rep.Count(Survived), len(got))
	}
	expectWeakened(t, "with TestZero", rep, cmPkg, len(got)-1)
}

// TestRunIncludeTestChangesReachLostUnknown checks what is not selected because of previous results: mutants
// that a changed test only covered with other code of the function, and all if there are no previous results.
func TestRunIncludeTestChangesReachLostUnknown(t *testing.T) {
	parallelRun(t)
	c, cfg := newIncludeEnv(t, reachModule, reachWorld())
	dropF(c)
	if rep, got := c.runConfig(cfg); len(got) != 0 || len(rep.Warnings) != 0 {
		t.Errorf("no previous results: %d results, warnings %q", len(got), rep.Warnings)
	}
	c.edit("a_test.go", "false", "!F(1) || F(0) || F(-1)")
	c.f.test(cmPkg, "TestF").covers = []string{"F"}
	c.runConfig(withoutSince(cfg))
	dropF(c)
	ignore := cfg
	ignore.NoReuse = true
	if _, got := c.runConfig(ignore); len(got) != 0 {
		t.Errorf("--no-cache: %d results", len(got))
	}
	c.edit("a.go", "return n > 0", "return n > 0+0")
	commitAll(t, c.dir)
	c.edit("a_test.go", "false", "t == nil")
	if rep, got := c.runConfig(cfg); len(got) != 0 || len(rep.Warnings) != 0 {
		t.Errorf("other code: %d results, warnings %q", len(got), rep.Warnings)
	}
}

// TestRunIncludeTestChangesReachLostBudget lets the time be up at every point. The mutants that a changed test
// does not reach any more are Pending until they have a verdict, and the next run goes on with them, although
// the newest results of the others do not depend on that test.
func TestRunIncludeTestChangesReachLostBudget(t *testing.T) {
	parallelRun(t)
	setup := func() (*fakeEnv, Config) {
		c, cfg := newIncludeEnv(t, reachModule, reachWorld())
		c.runConfig(withoutSince(cfg))
		dropF(c)
		return c, cfg
	}
	full, cfg := setup()
	clock := useClock(&cfg, full.f)
	_, want := full.runConfig(cfg)
	if len(want) != 6 {
		t.Fatalf("%d mutants, want 6", len(want))
	}
	partial := 0
	for limit := time.Second; limit <= clock.elapsed+time.Second; limit += time.Second {
		c, cfg := setup()
		budgeted := cfg
		useClock(&budgeted, c.f)
		budgeted.TimeBudget = limit
		rep, got := c.runConfig(budgeted)
		for k := range want {
			if _, ok := got[k]; !ok {
				t.Errorf("%s: nothing is said about %s", limit, fakeRunName(want[k]))
			}
		}
		if n := rep.CountPending(OutOfTime); n > 0 && n < len(got) {
			partial++
		}
		none := cfg
		none.TimeBudget = time.Nanosecond
		reusedRep, reused := c.runConfig(none)
		done := len(got) - rep.CountPending(OutOfTime)
		expectWeakened(t, limit.String(), rep, cmPkg, done)
		expectWeakened(t, "no time after "+limit.String(), reusedRep, cmPkg, done)
		for k, r := range got {
			if r.Status != Pending && reused[k].Status != r.Status {
				t.Errorf("no time after %s: %s is %s, want %s", limit, fakeRunName(r), reused[k].Status, r.Status)
			}
		}
		rep, got = c.runConfig(cfg)
		sameStatus(t, "after "+limit.String(), want, got)
		expectWeakened(t, "after "+limit.String(), rep, cmPkg, len(want))
	}
	if partial == 0 {
		t.Error("no limit left only some of the mutants Pending")
	}
}

// TestRunIncludeTestChangesSourceLost changes the tests of one package so that they do not reach the functions
// of b any more, or are not used at all, in each mode of --cross-package. The mutants that they were used for
// have to be selected with the verdicts of a full run, and the warning has to name exactly those that are not
// detected any more. go list is real.
func TestRunIncludeTestChangesSourceLost(t *testing.T) {
	const a, b, e2e = "example.com/cross/a", "example.com/cross/b", "example.com/cross/e2e"
	remove := func(name string) func(*fakeEnv) {
		return func(c *fakeEnv) {
			if err := os.RemoveAll(filepath.Join(c.dir, filepath.FromSlash(name))); err != nil {
				c.t.Fatal(err)
			}
		}
	}
	exclude := func(name, clause string) func(*fakeEnv) {
		return func(c *fakeEnv) { c.edit(name, clause, "//go:build never\n\n"+clause) }
	}
	const pos, unused, sign = b + ".Pos", b + ".Unused", a + ".Sign"
	type modes struct{ off, fast, full []string } // functions whose mutants are selected in each mode
	for name, tt := range map[string]struct {
		change func(*fakeEnv)
		pkg    string // package whose tests change
		want   modes
	}{
		"own test emptied": {func(c *fakeEnv) { c.edit("b/b_test.go", "!Pos(1)", "false") }, b,
			modes{[]string{pos}, []string{pos}, []string{pos}}},
		"own test file deleted":  {remove("b/b_test.go"), b, modes{[]string{pos}, []string{pos}, []string{pos}}},
		"own test file excluded": {exclude("b/b_test.go", "package b"), b, modes{[]string{pos}, []string{pos}, []string{pos}}},
		"other test file deleted": {remove("a/a_test.go"), a,
			modes{[]string{sign}, []string{sign, unused}, []string{sign, pos, unused}}},
		"other test file excluded": {exclude("a/a_test.go", "package a"), a,
			modes{[]string{sign}, []string{sign, unused}, []string{sign, pos, unused}}},
		// TestPos covers Pos, so in fast mode, e2e is never used.
		"package without code deleted":  {remove("e2e"), e2e, modes{nil, nil, []string{pos}}},
		"package without code excluded": {exclude("e2e/e2e_test.go", "package e2e"), e2e, modes{nil, nil, []string{pos}}},
		"package without code does not import it": {func(c *fakeEnv) {
			c.edit("e2e/e2e_test.go", "\n\t\"example.com/cross/b\"\n", "")
			c.edit("e2e/e2e_test.go", "b.Pos(0)", "false")
		}, e2e, modes{nil, nil, []string{pos}}},
	} {
		for mode, want := range map[string][]string{"off": tt.want.off, "fast": tt.want.fast, "full": tt.want.full} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				parallelRun(t)
				// Each of the tests detects something that the others do not.
				module, world := scopeModule()
				world[b][0].survive = []string{"Pos >→=="}
				world[a][0].survive = []string{pos + " >→>=", pos + " >→==", pos + " >→!="}
				world[e2e][0].survive = []string{pos + " >→<", pos + " >→<=", pos + " return→zero value", pos + " >→!=", pos + " >→>="}
				c, cfg := newIncludeEnv(t, module, world)
				c.f.list = realToolchain{}.listDeps
				cfg.CrossPackage, cfg.CrossUncovered = mode != "off", mode == "fast"
				_, before := c.runConfig(withoutSince(cfg))

				tt.change(c)
				if name == "own test emptied" {
					world[b][0].covers = nil
				} else {
					c.f.pkgs[tt.pkg].tests = nil
				}
				c.f.takeRuns()
				rep, got := c.runConfig(cfg)
				if funcs := funcsOf(got); !slices.Equal(funcs, want) {
					t.Errorf("mutants of %q, want %q", funcs, want)
				}
				fresh := withoutSince(cfg)
				fresh.CacheDir = ""
				_, all := c.runConfig(fresh)
				weakened := map[string]int{}
				for k, r := range all {
					lost := before[k].Status == Killed && (r.Status == Survived || r.Status == NoCoverage)
					g, ok := got[k]
					if ok && (g.Status != r.Status || g.KilledBy != r.KilledBy) {
						t.Errorf("%s is %s (%s), want %s (%s)", crossKey(g), g.Status, g.KilledBy, r.Status, r.KilledBy)
					}
					if lost {
						weakened[r.PkgPath]++
						if !ok {
							t.Errorf("%s is %s and was Killed before, but is not selected", crossKey(r), r.Status)
						}
					}
				}
				pkg := b
				if weakened[a] > 0 {
					pkg = a
				}
				if len(weakened) > 1 {
					// There is one warning for each package.
					if n := strings.Count(strings.Join(rep.Warnings, "\n"), "may have become weaker"); n != len(weakened) {
						t.Errorf("warnings %q, want one for each of %v", rep.Warnings, weakened)
					}
				} else {
					expectWeakened(t, "changed", rep, pkg, weakened[pkg])
				}

				again, same := c.runConfig(cfg)
				sameStatus(t, "again", got, same)
				if !slices.Equal(again.Warnings, rep.Warnings) || again.TestRuns != 0 {
					t.Errorf("again: %d test runs, warnings %q, want none, and %q", again.TestRuns, again.Warnings, rep.Warnings)
				}
				_, full := c.runConfig(withoutSince(cfg))
				sameStatus(t, "full run", all, full)
			})
		}
	}
}

// TestTop checks the directory and the import path from which those of other packages follow, also for a
// package that go list only has as a variant that was compiled for a test.
func TestTop(t *testing.T) {
	dir := t.TempDir()
	writeModule(t, dir, map[string]string{"m/x/x.go": "package x\n", "other.txt": "\n"})
	commitAll(t, dir)
	expect := func(step, wantDir, wantPath string) {
		t.Helper()
		changes, err := diff.Changed(t.Context(), dir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"example.com/m/x/y", "example.com/m/x/y [example.com/m/x.test]"} {
			var p listedPkg
			if err := json.Unmarshal(fmt.Appendf(nil, `{"ImportPath": %q, "Module": {"Path": "example.com/m"}}`, name), &p); err != nil {
				t.Fatal(err)
			}
			p.Dir = filepath.Join(dir, "m", "x", "y")
			if got, path := p.top(changes); got != wantDir || path != wantPath {
				t.Errorf("%s: %s: %q, %q; want %q, %q", step, name, got, path, wantDir, wantPath)
			}
		}
	}
	expect("no change", "", "")
	writeModule(t, dir, map[string]string{"other.txt": "changed\n"})
	expect("outside of the module", "", "")
	writeModule(t, dir, map[string]string{"m/x/x.go": "package x // changed\n"})
	expect("in another package", filepath.Join(dir, "m"), "example.com/m")
}

// TestRunIncludeTestChangesModes checks that a test of another package that was used in full mode of
// --cross-package does not count as lost in a run in another mode that does not use it.
func TestRunIncludeTestChangesModes(t *testing.T) {
	parallelRun(t)
	module, world := scopeModule()
	const sign, pos, unused = "example.com/cross/a.Sign", "example.com/cross/b.Pos", "example.com/cross/b.Unused"
	c, cfg := newIncludeEnv(t, module, world)
	c.f.list = memoList(realToolchain{}.listDeps)
	full := withoutSince(cfg)
	full.CrossPackage = true
	c.runConfig(full)
	fast := cfg
	fast.CrossPackage, fast.CrossUncovered = true, true
	expect := func(step string, cfg Config, want ...string) {
		t.Helper()
		rep, got := c.runConfig(cfg)
		if funcs := funcsOf(got); !slices.Equal(funcs, want) || len(rep.Warnings) != 0 {
			t.Errorf("%s: mutants of %q, warnings %q; want %q, and none", step, funcs, rep.Warnings, want)
		}
	}
	// a.TestSign covers Pos too, and it is the only one that covers Unused. e2e.TestZero detected one of Pos.
	c.edit("a/a_test.go", "Sign(5)", "Sign(6)")
	c.edit("e2e/e2e_test.go", `"Pos(0)"`, `"Pos"`)
	expect("only the package itself", cfg, sign)
	expect("uncovered", fast, sign, unused)
	c.edit("b/b_test.go", "Pos(1)", "Pos(2)")
	expect("only the package itself, own test changed", cfg, sign, pos)
}

// TestRunIncludeTestChangesReachLostReal does the same with the real go: a test does not call a function any
// more that another one still executes, and then the test files are excluded and deleted.
func TestRunIncludeTestChangesReachLostReal(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, reachModule)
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
	for _, tt := range []struct {
		name   string
		change func()
		scopes []string
		status Status
	}{
		{"not called", func() { editFile(t, dir, "a_test.go", "!F(1) || F(0) || F(-1)", "false") }, []string{"func F"}, Survived},
		{"excluded", func() { editFile(t, dir, "a_test.go", "package cm", "//go:build never\n\npackage cm") }, []string{"func F", "func G"}, NoCoverage},
		{"deleted", func() {
			if err := os.Remove(filepath.Join(dir, "a_test.go")); err != nil {
				t.Fatal(err)
			}
		}, []string{"func F", "func G"}, NoCoverage},
	} {
		tt.change()
		rep, got := run(cfg)
		scopes := map[string]bool{}
		weaker := 0
		for k, r := range got {
			scopes[r.Scope] = true
			if r.Status != tt.status {
				t.Errorf("%s: %s of %s is %s, want %s", tt.name, r.Mutator, r.Scope, r.Status, tt.status)
			}
			if before[k].Status == Killed {
				weaker++
			}
		}
		if s := slices.Sorted(maps.Keys(scopes)); !slices.Equal(s, tt.scopes) || weaker == 0 {
			t.Errorf("%s: mutants of %q, want %q, and some that were Killed", tt.name, s, tt.scopes)
		}
		expectWeakened(t, tt.name, rep, "example.com/cm", weaker)
	}
}

// TestRunIncludeTestChangesLookups checks that looking for what the changed tests covered before does not count as
// looking up the results to reuse. If the latter fails, Save has to know that the run has seen no doubts.
func TestRunIncludeTestChangesLookups(t *testing.T) {
	parallelRun(t)
	c, cfg := newIncludeEnv(t, reachModule, reachWorld())
	c.runConfig(withoutSince(cfg))
	dropF(c)
	s := spy(&cfg)
	_, got := c.runConfig(cfg)
	if want := []string{"peek cm", "current cm", "candidates cm", fmt.Sprintf("save cm:%d", len(got)), "save"}; !slices.Equal(s.calls, want) {
		t.Errorf("calls %q, want %q", s.calls, want)
	}
}
