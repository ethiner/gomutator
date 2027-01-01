package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/instrument"
)

// The tests in this file check the decision logic with a fake toolchain (fake_test.go). They launch
// neither the go command nor test binaries (git is real; package loading is in srcload_test.go).

// fakeEnv is an environment that evaluates a module with the fake toolchain.
type fakeEnv struct {
	t        *testing.T
	dir      string
	cacheDir string // no cache if empty
	f        *fakeToolchain
	isolate  bool // Config.IsolateTests
	// reachedOther means that an earlier fitToggle made TestFit reach Other.
	reachedOther bool
}

func newFakeEnv(t *testing.T, module map[string]string, world map[string][]*fakeTest) *fakeEnv {
	t.Helper()
	c := &fakeEnv{t: t, dir: t.TempDir(), cacheDir: filepath.Join(t.TempDir(), ".gomutator"), f: newFake(world)}
	writeModule(t, c.dir, module)
	return c
}

// config returns the configuration to pass to Run in this environment (ROR only). It runs one
// launch at a time so that the order of the launches does not depend on the machine.
func (c *fakeEnv) config(patterns ...string) Config {
	return Config{Mutators: rorOnly, Dir: c.dir, Patterns: patterns, CacheDir: c.cacheDir, ToolVersion: "test", Parallel: 1, IsolateTests: c.isolate, tools: c.f}
}

func (c *fakeEnv) runConfig(cfg Config) (*Report, map[string]MutantResult) {
	c.t.Helper()
	rep, err := Run(context.Background(), cfg)
	if err != nil {
		c.t.Fatal(err)
	}
	got := map[string]MutantResult{}
	for _, r := range rep.Results {
		got[r.Key] = r
	}
	return rep, got
}

func (c *fakeEnv) run(patterns ...string) (*Report, map[string]MutantResult) {
	c.t.Helper()
	return c.runConfig(c.config(patterns...))
}

func (c *fakeEnv) edit(name, old, new string) {
	c.t.Helper()
	editFile(c.t, c.dir, name, old, new)
}

// expectRan checks that the mutants run since the last check are exactly those in results that
// belong to one of the functions funcs and are neither NoCoverage nor CompileError. With no funcs,
// nothing should have run.
func (c *fakeEnv) expectRan(step string, results map[string]MutantResult, funcs ...string) {
	c.t.Helper()
	var want []string
	for _, r := range results {
		fn := r.Scope[strings.LastIndex(r.Scope, " ")+1:]
		if slices.Contains(funcs, fn) && r.Status != NoCoverage && r.Status != CompileError {
			want = append(want, fakeRunName(r))
		}
	}
	slices.Sort(want)
	if got := c.f.takeRuns(); !slices.Equal(got, want) {
		c.t.Errorf("%s: mutants run = %q, want %q", step, got, want)
	}
}

func fakeRunName(r MutantResult) string {
	return r.Scope[strings.LastIndex(r.Scope, " ")+1:] + " " + key(r)
}

// TestRunParallel checks, for several of the worlds that the other tests evaluate one launch at a
// time, that 4 at once give the same results and warnings, also in a second run that reuses some of
// them because only code that no mutant is in was added.
func TestRunParallel(t *testing.T) {
	for name, tc := range map[string]struct {
		module map[string]string
		file   string // gets the new code
		world  func() map[string][]*fakeTest
		change func(world map[string][]*fakeTest)
	}{
		"cache":     {cacheModule, "a.go", cacheWorld, func(map[string][]*fakeTest) {}},
		"infection": {infModule, "inf.go", infWorld, func(w map[string][]*fakeTest) { w["example.com/inf"][1].soloBroken = true }},
		"state":     {stateModule, "st.go", cancelWorld, func(w map[string][]*fakeTest) { w["example.com/st"][1].alone = true }},
		"cross":     {crossModule, "b/b.go", crossWorld, func(map[string][]*fakeTest) {}},
	} {
		t.Run(name, func(t *testing.T) {
			parallelRun(t)
			run := func(parallel int) string {
				world := tc.world()
				tc.change(world)
				c := newFakeEnv(t, tc.module, world)
				c.f.list = memoList(realToolchain{}.listDeps)
				cfg := c.config("./...")
				cfg.Mutators, cfg.CrossPackage, cfg.Parallel = nil, true, parallel
				var out strings.Builder
				for range 2 {
					rep, _ := c.runConfig(cfg)
					for _, r := range rep.Results {
						fmt.Fprintf(&out, "%s %s: %s(%s), tests %v, Narrowed %v, Uninfected %v, together %v, reused %v\n", r.PkgPath, fakeRunName(r), r.Status, r.KilledBy, r.Tests, r.Narrowed, r.Uninfected, r.together, r.Reused)
					}
					fmt.Fprintf(&out, "warnings %q\n", rep.Warnings)
					writeModule(t, c.dir, map[string]string{tc.file: tc.module[tc.file] + "\nfunc more() {}\n"})
				}
				return out.String()
			}
			if one, four := run(1), run(4); one != four {
				t.Errorf("4 at once:\n%s\none at a time:\n%s", four, one)
			}
		})
	}
}

// cacheWorld is the world of cacheModule's tests. The verdicts are the same as those derived by
// hand for the real tests.
func cacheWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{
		"example.com/cm": {
			{name: "TestIsAdult", covers: []string{"IsAdult"}, survive: []string{"IsAdult >=→>"}},
			{name: "TestDiscount", covers: []string{"Discount"}, survive: []string{"Discount >=→=="}},
			// Steps(5): i <= n still gives 3. i != n does not terminate.
			{name: "TestSteps", covers: []string{"Steps"}, survive: []string{"Steps <→<="}, hang: []string{"Steps <→!="}},
		},
		"example.com/cm/sub": {
			{name: "TestAdult", covers: []string{"Adult"}, survive: []string{"Adult <→<="}},
		},
	}
}

// TestRunCache checks how much of the previous results is reused, over a series of edits. go list
// is real (sub imports cm, so the real output is used to check that cm is not a test-only
// dependency).
func TestRunCache(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	c.f.list = realToolchain{}.listDeps

	// First run: evaluate everything.
	rep1, first := c.run()
	if len(first) != 30 {
		t.Fatalf("got %d mutants, want 30 (5 sites in cm, 1 site in sub)", len(first))
	}
	for _, st := range []Status{Killed, Survived, Timeout, NoCoverage} {
		if rep1.Count(st) == 0 {
			t.Errorf("first run: no mutant is %s", st)
		}
	}
	if rep1.Reused != 0 {
		t.Errorf("first run: reused = %d, want 0", rep1.Reused)
	}
	c.expectRan("first run", first, "IsAdult", "Discount", "Steps", "Adult")
	expectPackages(t, c.saved(), cmPkg, cmSub)
	if _, err := os.Stat(filepath.Join(c.cacheDir, ".gitignore")); err != nil {
		t.Errorf("no .gitignore in the cache: %v", err)
	}

	// Second run: with no changes, nothing is built or run.
	rep, got := c.run()
	expectRuns(t, "second run", rep, 0, 0, 0)
	c.expectRan("second run", got)
	sameStatus(t, "second run", first, got)
	if rep1.Count(CompileError) != 0 || rep.Reused != len(first) {
		t.Errorf("second run: reused = %d, CompileError in the first run = %d, want %d and 0", rep.Reused, rep1.Count(CompileError), len(first))
	}

	// Adding comments and blank lines and moving IsAdult to another file runs nothing. The line
	// numbers are updated.
	c.edit("a.go", "package cm\n", "// Package cm is for testing.\npackage cm\n\n\n")
	c.edit("a.go", "func IsAdult(age int) bool { return age >= 18 }\n", "")
	if err := os.WriteFile(filepath.Join(c.dir, "b.go"), []byte("package cm\n\n// IsAdult was moved here.\nfunc IsAdult(age int) bool {\n\treturn age >= 18\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, got = c.run()
	expectRuns(t, "after the move", rep, 0, 0, 0)
	c.expectRan("after the move", got)
	sameStatus(t, "after the move", first, got)
	for _, r := range got {
		if strings.HasSuffix(r.Scope, " IsAdult") && (filepath.Base(r.File) != "b.go" || r.Pos.Line != 5) {
			t.Errorf("after the move: position of IsAdult = %s:%d, want b.go:5", filepath.Base(r.File), r.Pos.Line)
		}
	}

	// Editing one function runs only its 5 mutants. sub imports cm, so its coverage is measured
	// again, but its results are reused.
	c.edit("a.go", "return total - total/10\n", "return total - total/10 + 0\n")
	rep, got = c.run()
	expectRuns(t, "after editing Discount", rep, 1, 2, 5)
	c.expectRan("after editing Discount", got, "Discount")
	sameStatus(t, "after editing Discount", first, got)
	if r, n := countReused(got, "Discount"); r != 0 || n != 5 {
		t.Errorf("after editing Discount: reused %d / %d in Discount, want 0 / 5", r, n)
	}

	// Editing a test runs only the mutants that the test covers.
	c.edit("a_test.go", "if !IsAdult(20) || IsAdult(10) {", "if !IsAdult(20) || IsAdult(10) || !IsAdult(18) {")
	c.f.test("example.com/cm", "TestIsAdult").survive = nil // kills all of them, now that age 18 is tested
	rep, got = c.run()
	expectRuns(t, "after editing TestIsAdult", rep, 1, 1, 5)
	c.expectRan("after editing TestIsAdult", got, "IsAdult")
	sameStatus(t, "after editing TestIsAdult", first, got, "IsAdult")
	for _, r := range got {
		if strings.HasSuffix(r.Scope, " IsAdult") && r.Status != Killed {
			t.Errorf("after editing TestIsAdult: IsAdult %s: %s, want Killed for all, now that age 18 is tested", key(r), r.Status)
		}
	}
	afterTestEdit := got

	// Adding a test runs only the positions that the new test covers (Unused, which was
	// NoCoverage).
	c.edit("a_test.go", "func TestSteps(", "func TestUnused(t *testing.T) {\n\tif !Unused(2, 1) || Unused(1, 2) || Unused(1, 1) {\n\t\tt.Error(\"Unused\")\n\t}\n}\n\nfunc TestSteps(")
	cm := c.f.pkgs["example.com/cm"]
	cm.tests = slices.Insert(cm.tests, 2, &fakeTest{name: "TestUnused", covers: []string{"Unused"}})
	rep, got = c.run()
	expectRuns(t, "after adding a test", rep, 1, 1, 5)
	c.expectRan("after adding a test", got, "Unused")
	sameStatus(t, "after adding a test", afterTestEdit, got, "Unused")
	for _, r := range got {
		if strings.HasSuffix(r.Scope, " Unused") && (r.Status == NoCoverage || r.Reused) {
			t.Errorf("after adding a test: Unused %s: %s (reused=%v), want it to be run", key(r), r.Status, r.Reused)
		}
	}
	afterAdd := got

	// Running only some of the packages does not lose the entries of the other packages.
	_, got = c.run("./sub")
	if len(got) != 5 {
		t.Errorf("sub only: got %d mutants, want 5", len(got))
	}
	c.expectRan("sub only", got)
	// With sub only, cm is not loaded, so the package hash of sub changes and its coverage is
	// measured again.
	rep, got = c.run()
	if rep.Builds != 0 || firstRuns(rep) != 0 {
		t.Errorf("after sub only: builds = %d, test runs = %d, want 0 for both", rep.Builds, firstRuns(rep))
	}
	c.expectRan("after sub only", got)
	sameStatus(t, "after sub only", afterAdd, got)

	// Changing go.mod invalidates everything. The only mutants not run are the 5 of F (NoCoverage),
	// which no test covers.
	c.edit("go.mod", "go 1.22\n", "go 1.22\n\n// changed\n")
	rep, got = c.run()
	if rep.Reused != 0 || rep.Count(NoCoverage) != 5 {
		t.Errorf("after changing go.mod: reused = %d, NoCoverage = %d, want 0 and 5", rep.Reused, rep.Count(NoCoverage))
	}
	c.expectRan("after changing go.mod", got, "IsAdult", "Discount", "Unused", "Steps", "Adult")
}

// TestRunBranchABA checks that a run on one branch, one on another branch, and one on the first branch
// again, all with the same cache directory, leave nothing to do for the third one, although the second one
// changed the code, a test, and a verdict in both packages. A cache directory that is only the seed is
// enough for that.
func TestRunBranchABA(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	isAdult := c.f.test(cmPkg, "TestIsAdult")
	survive := isAdult.survive
	_, first := c.run()

	const old, now = "IsAdult(10) {", "IsAdult(10) || !IsAdult(18) {"
	c.edit("a.go", "return total - total/10\n", "return total - total/10 + 0\n")
	c.edit("a_test.go", old, now)
	isAdult.survive = nil
	c.f.takeRuns()
	rep, other := c.run()
	c.expectRan("other branch", other, "IsAdult", "Discount")
	sameStatus(t, "other branch", first, other, "IsAdult")
	if first[keyOf(t, first, "IsAdult >=→>")].Status != Survived || other[keyOf(t, other, "IsAdult >=→>")].Status != Killed {
		t.Error("the verdicts of the two branches are the same")
	}
	if rep.Builds == 0 || rep.CoverBuilds == 0 {
		t.Errorf("other branch: builds = %d, coverage builds = %d, want some", rep.Builds, rep.CoverBuilds)
	}

	c.edit("a.go", "return total - total/10 + 0\n", "return total - total/10\n")
	c.edit("a_test.go", now, old)
	isAdult.survive = survive
	seeded := c.config()
	seeded.CacheDir, seeded.CacheSeedDir = filepath.Join(t.TempDir(), "own"), c.cacheDir
	for step, cfg := range map[string]Config{"first branch again": c.config(), "first branch again, with a seed": seeded} {
		rep, got := c.runConfig(cfg)
		if rep.Builds != 0 || rep.CoverBuilds != 0 || rep.TestRuns != 0 || rep.RecordRuns != 0 || rep.AloneChecks != 0 || rep.Reused != len(first) {
			t.Errorf("%s: %+v, want no builds, no launches, and %d results reused", step, rep, len(first))
		}
		c.expectRan(step, got)
		sameStatus(t, step, first, got)
		for k, w := range first {
			if g := got[k]; g.KilledBy != w.KilledBy || !slices.Equal(g.Tests, w.Tests) {
				t.Errorf("%s: %s: killed by %q of %q, want %q of %q", step, fakeRunName(w), g.KilledBy, g.Tests, w.KilledBy, w.Tests)
			}
		}
	}
}

// TestRunCacheBroken checks that saved results that cannot be read count as missing, and that the next run
// uses the new ones.
func TestRunCacheBroken(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/br\n\ngo 1.22\n",
		"a.go":      "package br\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package br\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {\n\tif !Less(1, 2) {\n\t\tt.Fatal()\n\t}\n}\n",
	}, map[string][]*fakeTest{"example.com/br": {{name: "TestLess", covers: []string{"Less"}}}})
	c.run()
	segs, err := filepath.Glob(filepath.Join(c.cacheDir, "*", "*", "*", "*.seg"))
	if err != nil || len(segs) != 1 {
		t.Fatalf("segments %q, %v; want one", segs, err)
	}
	if err := os.WriteFile(segs[0], []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, _ := c.run()
	if rep.Reused != 0 || firstRuns(rep) != 5 {
		t.Errorf("reused = %d, test runs = %d, want 0 and 5", rep.Reused, firstRuns(rep))
	}
	rep, _ = c.run()
	if rep.Reused != 5 || firstRuns(rep) != 0 {
		t.Errorf("second run: reused = %d, test runs = %d, want 5 and 0", rep.Reused, firstRuns(rep))
	}
}

// TestRunCachePosOnlyEdit checks that the previous results are not reused after an edit whose only
// difference in the AST is whether a position field is set (f(xs...) and f(xs), type T int and type
// T = int). Both edits make a test fail, so the second run should stop at the baseline run.
func TestRunCachePosOnlyEdit(t *testing.T) {
	t.Parallel()
	module := map[string]string{
		"go.mod": "module example.com/po\n\ngo 1.22\n",
		"a.go": `package po

import "fmt"

type T int

func count(xs ...any) int { return len(xs) }

func Count(xs ...any) int {
	if len(xs) < 1 {
		return -1
	}
	return count(xs...)
}

func Name() string { return fmt.Sprintf("%T", T(0)) }
`,
		"a_test.go": `package po

import "testing"

func TestCount(t *testing.T) {
	if Count() != -1 || Count(1, 2) != 2 {
		t.Error(Count(1, 2))
	}
}

func TestName(t *testing.T) {
	if Name() != "po.T" {
		t.Error(Name())
	}
}
`,
	}
	for name, edit := range map[string]struct {
		old, new string
		broken   string // the test that fails after the edit
	}{
		"variadic argument expansion": {"count(xs...)", "count(xs)", "TestCount"},
		"definition and alias":        {"type T int", "type T = int", "TestName"},
	} {
		t.Run(name, func(t *testing.T) {
			parallelRun(t)
			c := newFakeEnv(t, module, map[string][]*fakeTest{"example.com/po": {
				// len(xs) <= 1 gives the same result for Count() and Count(1, 2). That leaves a
				// Survived result, which is not reused when the tests to run change (Killed is
				// reused if the test that killed the mutant is the same).
				{name: "TestCount", covers: []string{"Count", "count"}, survive: []string{"Count <→<="}},
				// TestName covers Count too, so that a run in which it fails alone has to evaluate
				// that result again.
				{name: "TestName", covers: []string{"Name", "Count"}, weak: true},
			}})
			c.run()
			c.edit("a.go", edit.old, edit.new)
			c.f.test("example.com/po", edit.broken).broken = true
			rep, err := Run(context.Background(), c.config())
			if err == nil {
				t.Fatalf("the run after the edit succeeded (reused = %d, builds = %d), want the tests to fail with no mutant active", rep.Reused, rep.Builds)
			}
			if !strings.Contains(err.Error(), "the tests fail with no mutant active") {
				t.Errorf("err = %v, want the failure with no mutant active", err)
			}
		})
	}
}

// depsWorld is the world of depsModule's tests.
func depsWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{"example.com/dl": {
		{name: "TestOver", covers: []string{"Over"}},
		{name: "TestUnder", covers: []string{"Under"}},
	}}
}

// TestRunCacheDeps checks that changing a package that only the tests import, or a go:embed file,
// runs everything again without using the previous results, and that NoReuse redoes everything. go
// list is real.
func TestRunCacheDeps(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, depsModule, depsWorld())
	c.f.list = realToolchain{}.listDeps
	const all = 10 // 2 sites, Over and Under, × 5

	rep, _ := c.run()
	expectRuns(t, "first run", rep, 1, 1, all)
	rep, _ = c.run()
	expectRuns(t, "second run", rep, 0, 0, 0)

	// Changing testutil, which only the tests import, counts as changing every test, so everything
	// is run again.
	c.edit("testutil/u.go", "\tt.Helper()\n", "\tt.Helper()\n\t_ = 1\n")
	rep, _ = c.run()
	expectRuns(t, "after changing testutil", rep, 1, 1, all)
	if rep.Reused != 0 {
		t.Errorf("after changing testutil: reused = %d, want 0", rep.Reused)
	}
	rep, _ = c.run()
	expectRuns(t, "second run after changing testutil", rep, 0, 0, 0)

	// Changing a file embedded with go:embed also runs everything again.
	c.edit("limit.txt", "abc", "abcd")
	rep, _ = c.run()
	expectRuns(t, "after changing limit.txt", rep, 1, 1, all)
	if rep.Reused != 0 {
		t.Errorf("after changing limit.txt: reused = %d, want 0", rep.Reused)
	}

	// NoReuse redoes everything without using the previous results, and saves the new results.
	cfg := c.config()
	cfg.NoReuse = true
	rep, _ = c.runConfig(cfg)
	expectRuns(t, "NoReuse", rep, 1, 1, all)
	rep, _ = c.run()
	expectRuns(t, "after NoReuse", rep, 0, 0, 0)
}

// TestRunCacheDepsVariant checks that changes to testutil are tracked even when testutil imports
// the target package and is used by external tests (go list then prints only the variant "testutil
// [p.test]"). It runs with a pattern that does not include testutil (.). go list is real.
func TestRunCacheDepsVariant(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod":        "module example.com/vr\n\ngo 1.22\n",
		"a.go":          "package vr\n\nfunc Under(n int) bool { return n < 100 }\n",
		"a_test.go":     "package vr\n\nimport \"testing\"\n\nfunc TestIn(t *testing.T) {}\n",
		"x_test.go":     "package vr_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/vr\"\n\t\"example.com/vr/testutil\"\n)\n\nfunc TestX(t *testing.T) { testutil.Check(t, vr.Under(1) && !vr.Under(200)) }\n",
		"testutil/u.go": "package testutil\n\nimport (\n\t\"testing\"\n\n\t\"example.com/vr\"\n)\n\nfunc Check(t *testing.T, ok bool) {\n\t_ = vr.Under(1)\n\tif !ok {\n\t\tt.Fatal()\n\t}\n}\n\n// Small has no tests, so it becomes NoCoverage.\nfunc Small(n int) bool { return n < 3 }\n",
	}, map[string][]*fakeTest{"example.com/vr": {{name: "TestIn"}, {name: "TestX", covers: []string{"Under"}}}})
	c.f.list = realToolchain{}.listDeps
	rep, _ := c.run(".")
	expectRuns(t, "first run", rep, 1, 1, 5)
	rep, _ = c.run(".")
	expectRuns(t, "second run", rep, 0, 0, 0)
	c.edit("testutil/u.go", "\t_ = vr.Under(1)\n", "\t_ = vr.Under(2)\n")
	rep, _ = c.run(".")
	expectRuns(t, "after changing testutil", rep, 1, 1, 5)

	// Redoing only some of the packages (vr) with NoReuse does not lose the entries of the other
	// packages (testutil).
	c.run("./...")
	cfg := c.config(".")
	cfg.NoReuse = true
	c.runConfig(cfg)
	rep, _ = c.run("./...")
	expectRuns(t, "after NoReuse with vr only", rep, 0, 0, 0)
	if rep.Reused != 10 {
		t.Errorf("after NoReuse with vr only: reused = %d, want 10 (5 each in vr and testutil)", rep.Reused)
	}
}

// TestRunCacheChain checks that, when a package two or more imports away changes, the package at
// the near end (dd) does not reuse the previous results in stage 1 (chainModule).
//   - Changing the far code (d) makes dd measure coverage again. Only the mutants whose covering
//     tests changed are run (the same as when a directly imported package changes). d does not
//     count as a test-only dependency, so the rest is reused.
//   - Changing the far test-only dependency (helper/base) counts as changing every test of dd, so
//     everything is run again.
//   - Changing only the far test (d_test.go) does nothing for dd.
//   - Changing a file that the far code embeds with go:embed (d/unit.txt) makes dd measure coverage
//     again, the same as changing the far code.
//
// go list is real (to find test-only dependencies from the transitive Deps of go list -deps, and the
// files embedded with go:embed from EmbedFiles).
func TestRunCacheChain(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, chainModule, map[string][]*fakeTest{
		"example.com/dd":   {{name: "TestFit", covers: []string{"Fit"}}},
		"example.com/dd/d": {{name: "TestLimit", covers: []string{"Limit"}}},
	})
	c.f.list = realToolchain{}.listDeps

	_, got := c.run()
	c.expectRan("first run", got, "Fit", "Other")
	if n := len(got); n != 10 {
		t.Fatalf("got %d mutants, want 10 (1 site each in Fit and Other, × 5)", n)
	}
	rep, got := c.run()
	expectRuns(t, "second run", rep, 0, 0, 0)
	c.expectRan("second run", got)

	c.edit("d/d_test.go", "Limit() <= 0", "Limit() < 1")
	rep, got = c.run()
	expectRuns(t, "after changing d's test", rep, 0, 0, 0) // d has no mutants
	c.expectRan("after changing d's test", got)

	// Raising the limit of d makes TestFit reach Other. dd does not import d directly, but it
	// measures coverage again and runs Other, which was NoCoverage.
	c.edit("d/d.go", "return 10", "return 100")
	c.f.test("example.com/dd", "TestFit").covers = []string{"Fit", "Other"}
	rep, got = c.run()
	expectRuns(t, "after changing d", rep, 1, 1, 5)
	c.expectRan("after changing d", got, "Other")

	// Changing the embedded file makes TestFit no longer reach Other. dd measures coverage again,
	// and Other goes back to NoCoverage (nothing is run).
	c.edit("d/unit.txt", "pcs", "items")
	c.f.test("example.com/dd", "TestFit").covers = []string{"Fit"}
	rep, got = c.run()
	expectRuns(t, "after changing d/unit.txt", rep, 0, 1, 0)
	for _, r := range got {
		if strings.HasSuffix(r.Scope, " Other") && r.Status != NoCoverage {
			t.Errorf("after changing d/unit.txt: Other %s: %s, want NoCoverage", key(r), r.Status)
		}
	}

	c.edit("helper/base/base.go", `t.Fatal("failed")`, `t.Fatal("the check failed")`)
	rep, got = c.run()
	c.expectRan("after changing helper/base", got, "Fit", "Other")
	if rep.Reused != 0 {
		t.Errorf("after changing helper/base: reused = %d, want 0", rep.Reused)
	}
}

// fitToggle edits something that the tests of package pkg depend on (code of a package it imports,
// possibly in another module, go.mod, or a non-Go file) to toggle whether TestFit of pkg reaches
// Other, and checks that pkg measured coverage again. If Other is reached for the first time, only its
// 5 mutants are run. If it is reached again, their results from the last time it was are reused, but only
// because the new measurement says so. If it is no longer reached, Other goes back to NoCoverage without
// running anything. Fit is reused in all cases. If the previous results were reused without measuring
// again, there would be neither a build nor a coverage measurement (0, 0, 0).
func (c *fakeEnv) fitToggle(pkg, step, file, old, new string, reachOther bool, patterns ...string) {
	c.t.Helper()
	c.edit(file, old, new)
	covers := []string{"Fit"}
	if reachOther {
		covers = []string{"Fit", "Other"}
	}
	c.f.test(pkg, "TestFit").covers = covers
	rep, got := c.run(patterns...)
	if reachOther && !c.reachedOther {
		c.reachedOther = true
		expectRuns(c.t, step, rep, 1, 1, 5)
		c.expectRan(step, got, "Other")
		return
	}
	expectRuns(c.t, step, rep, 0, 1, 0)
	for _, r := range got {
		if !strings.HasSuffix(r.Scope, " Other") {
			continue
		}
		if reachOther && (r.Status == NoCoverage || !r.Reused) {
			c.t.Errorf("%s: Other %s: %s (reused %v), want the earlier verdict", step, key(r), r.Status, r.Reused)
		}
		if !reachOther && r.Status != NoCoverage {
			c.t.Errorf("%s: Other %s: %s, want NoCoverage", step, key(r), r.Status)
		}
	}
}

// TestRunCacheUnloaded checks that, when an imported package that this run does not load (a package
// of the main module that is not a target) changes, the package at the near end does not reuse the
// previous results as they are.
//   - "." only: none of b, which dd imports directly, and c and d behind it are loaded.
//   - ". ./c": c is loaded, but it is behind b, which is not loaded, so the chain that follows the
//     imports does not reach it.
func TestRunCacheUnloaded(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, chainModule, map[string][]*fakeTest{
		"example.com/dd": {{name: "TestFit", covers: []string{"Fit"}}},
	})
	c.f.list = realToolchain{}.listDeps

	c.run(".")
	c.f.takeRuns()
	c.fitToggle("example.com/dd", "after changing b with pattern .", "b/b.go", "min(n, c.Cap())", "min(n, 10*c.Cap())", true, ".")
	c.fitToggle("example.com/dd", "after changing c with pattern .", "c/c.go", "2 * d.Limit()", "d.Limit()", false, ".")
	c.fitToggle("example.com/dd", "after changing d with pattern .", "d/d.go", "return 10", "return 100", true, ".")

	// Loading different packages still reuses the results if the files are the same (c has no
	// mutants).
	rep, got := c.run(".", "./c")
	expectRuns(t, "first run with patterns . ./c", rep, 0, 0, 0)
	c.expectRan("first run with patterns . ./c", got)
	c.fitToggle("example.com/dd", "after changing c with patterns . ./c", "c/c.go", "d.Limit()", "d.Limit() / 100", false, ".", "./c")
	c.fitToggle("example.com/dd", "after changing b with patterns . ./c", "b/b.go", "10*c.Cap()", "1000*c.Cap()", true, ".", "./c")
}

// TestRunCacheReplace checks that, when a local module that replace points to changes, the package
// at the near end does not reuse the previous results as they are. go.sum does not change, and the
// module is not part of ./... either. The fake loader cannot import other modules, so the real
// loader is used.
func TestRunCacheReplace(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, replaceModule, map[string][]*fakeTest{
		"example.com/rp": {{name: "TestFit", covers: []string{"Fit"}}},
	})
	c.f.list = realToolchain{}.listDeps
	c.f.loader = instrument.Load

	_, got := c.run()
	if n := len(got); n != 10 {
		t.Fatalf("got %d mutants, want 10 (1 site each in Fit and Other, × 5)", n)
	}
	c.f.takeRuns()
	rep, got := c.run()
	expectRuns(t, "second run", rep, 0, 0, 0)
	c.expectRan("second run", got)

	c.fitToggle("example.com/rp", "after changing lib/inner", "lib/inner/inner.go", "return 20", "return 200", true)
	// Lowering the go line changes the language version of lib's code (such as how for variables
	// behave). The main go.mod does not change (raising the line above the go line of the main
	// module requires raising the main go.mod too, because go list fails otherwise, so go.mod
	// tracks that case). lib/check, which only the test imports, is in the same module, so the test
	// also counts as changed, and Fit is run again as well.
	c.edit("lib/go.mod", "go 1.22", "go 1.21")
	c.f.test("example.com/rp", "TestFit").covers = []string{"Fit"}
	rep, got = c.run()
	expectRuns(t, "after changing lib/go.mod", rep, 1, 1, 5)
	c.expectRan("after changing lib/go.mod", got, "Fit")

	c.edit("lib/check/check.go", `t.Fatal("failed")`, `t.Fatal("the check failed")`)
	rep, got = c.run()
	c.expectRan("after changing lib/check", got, "Fit")
	if rep.Reused != 0 {
		t.Errorf("after changing lib/check: reused = %d, want 0", rep.Reused)
	}
}

// TestRunCacheReplaceVendor checks that the cache works in a module that vendors a local module
// that replace points to. With vendor, the build uses the vendored copy, so changing the copy
// measures again, and changing the original directory reuses the results. With vendor, go list
// leaves Module.GoMod empty (trying to read it would stop the run).
func TestRunCacheReplaceVendor(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, replaceModule, map[string][]*fakeTest{
		"example.com/rp": {{name: "TestFit", covers: []string{"Fit"}}},
	})
	c.f.list = realToolchain{}.listDeps
	c.f.loader = instrument.Load
	cmd := exec.Command("go", "mod", "vendor")
	cmd.Dir = c.dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go mod vendor: %v\n%s", err, out)
	}

	if _, got := c.run(); len(got) != 10 {
		t.Fatalf("got %d mutants, want 10", len(got))
	}
	c.f.takeRuns()
	c.edit("lib/inner/inner.go", "return 20", "return 200")
	rep, got := c.run()
	expectRuns(t, "after changing lib/inner outside vendor", rep, 0, 0, 0)
	c.expectRan("after changing lib/inner outside vendor", got)
	c.fitToggle("example.com/rp", "after changing lib/inner in vendor", "vendor/example.com/lib/inner/inner.go", "return 20", "return 200", true)
}

// TestRunCacheWorkspace checks that the previous results are not reused as they are when the code
// of b, another module used through go.work, or the go line of its go.mod changes. The main go.mod
// does not change. When b is not loaded, the change is noticed through the dependencies that the
// chain does not reach; when it is loaded, through the part for the code of the imported packages
// (in a workspace, go.mod is not part of the environment key).
func TestRunCacheWorkspace(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, workspaceModule, map[string][]*fakeTest{
		"example.com/ws": {{name: "TestFit", covers: []string{"Fit"}}},
	})
	c.f.list = realToolchain{}.listDeps
	c.f.loader = instrument.Load
	work := filepath.Join(c.dir, "go.work")
	c.f.env = func(context.Context, string, ...string) (map[string]string, error) {
		return map[string]string{"GOVERSION": "go1.fake", "GOWORK": work}, nil
	}

	if _, got := c.run(); len(got) != 10 {
		t.Fatalf("got %d mutants, want 10", len(got))
	}
	c.f.takeRuns()
	c.fitToggle("example.com/ws", "after changing b", "b/b.go", "min(n, 20)", "min(n, 200)", true)
	c.fitToggle("example.com/ws", "after changing b/go.mod", "b/go.mod", "go 1.21", "go 1.22", false)
	c.run(".", "./b")
	c.f.takeRuns()
	c.fitToggle("example.com/ws", "after changing b/go.mod with b loaded too", "b/go.mod", "go 1.22", "go 1.21", false, ".", "./b")
}

// TestRunCacheImportPath checks that the previous results are not reused when only the path of an
// import changes (the AST of the declarations is the same). math/rand and math/rand/v2 both have
// the package name rand and both have Float64. The standard library is not part of the hash of the
// imported packages, so only the hash of the import lines picks up the change.
func TestRunCacheImportPath(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod": "module example.com/ip\n\ngo 1.22\n",
		"a.go": `package ip

import "math/rand"

func Draw(n int) int {
	if rand.Float64() < 0.5 {
		return n
	}
	return Flip(n)
}

func Flip(n int) int {
	if n > 0 {
		return -n
	}
	return n
}
`,
		"a_test.go": "package ip\n\nimport \"testing\"\n\nfunc TestDraw(t *testing.T) { _ = Draw(1) }\n",
	}, map[string][]*fakeTest{"example.com/ip": {{name: "TestDraw", covers: []string{"Draw"}}}})

	c.run()
	c.f.takeRuns()
	// Switching to v2 changes the random number sequence, so TestDraw reaches Flip (the world of
	// the tests decides so).
	c.edit("a.go", `import "math/rand"`, `import "math/rand/v2"`)
	c.f.test("example.com/ip", "TestDraw").covers = []string{"Draw", "Flip"}
	rep, got := c.run()
	expectRuns(t, "after changing the import", rep, 1, 1, 5)
	c.expectRan("after changing the import", got, "Flip")
}

// TestRunStopsPrefetch checks that, when Run returns with an error before the cache is prepared, it
// first cancels the go list that it started together with loading (without canceling, it would keep
// waiting for a go list that never ends).
func TestRunStopsPrefetch(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	c.f.list = func(ctx context.Context, _ string, _ []string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	cfg := c.config()
	cfg.Mutators = []string{"NOPE"}
	done := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), cfg)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("no error for an unknown mutator")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run does not return; it did not cancel go list")
	}
}

// TestRunCacheToolUnreadable checks that, when the gomutator executable cannot be read, Run emits a
// warning and still evaluates everything to the end, neither using the previous results nor saving
// new ones. It replaces cache.ToolID, so it does not use t.Parallel.
func TestRunCacheToolUnreadable(t *testing.T) {
	orig := cache.ToolID
	cache.ToolID = func() (string, error) { return "", errors.New("unreadable") }
	t.Cleanup(func() { cache.ToolID = orig })

	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/tu\n\ngo 1.22\n",
		"a.go":      "package tu\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package tu\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {\n\tif !Less(1, 2) {\n\t\tt.Fatal()\n\t}\n}\n",
	}, map[string][]*fakeTest{"example.com/tu": {{name: "TestLess", covers: []string{"Less"}}}})
	for i := range 2 {
		rep, _ := c.run()
		if firstRuns(rep) != 5 || rep.Reused != 0 {
			t.Errorf("run %d: test runs = %d, reused = %d, want 5 and 0", i+1, firstRuns(rep), rep.Reused)
		}
		if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "could not read the gomutator executable") {
			t.Errorf("run %d: warnings = %q", i+1, rep.Warnings)
		}
	}
	if _, err := os.Stat(c.cacheDir); !os.IsNotExist(err) {
		t.Errorf("the cache directory was created: %v", err)
	}
}

// TestRunCacheTimeoutLimit checks that a Timeout result is not reused if the current limit is
// longer. With a limit of 1ns, no fake test binary finishes in time, so everything that is run
// becomes Timeout.
func TestRunCacheTimeoutLimit(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/tl\n\ngo 1.22\n",
		"a.go":      "package tl\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package tl\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {\n\tif !Less(1, 2) || Less(2, 1) {\n\t\tt.Fatal()\n\t}\n}\n",
	}, map[string][]*fakeTest{"example.com/tl": {{name: "TestLess", covers: []string{"Less"}}}})
	run := func(timeout time.Duration) *Report {
		t.Helper()
		cfg := c.config()
		cfg.Timeout = timeout
		rep, _ := c.runConfig(cfg)
		return rep
	}
	if rep := run(time.Nanosecond); rep.Count(Timeout) != 5 {
		t.Fatalf("first run: Timeout = %d, want 5", rep.Count(Timeout))
	}
	// With the same limit, the results are reused. The third run checks that the limit also remains
	// in the entries that the second run reused and saved again.
	for _, step := range []string{"second run (1ns)", "third run (1ns)"} {
		rep := run(time.Nanosecond)
		expectRuns(t, step, rep, 0, 0, 0)
		if rep.Reused != 5 {
			t.Errorf("%s: reused = %d, want 5", step, rep.Reused)
		}
	}
	// The default limit of a launch (3 times the time of its test + 5 seconds) is longer than 1ns,
	// so the results are not reused and the mutants are run again.
	rep := run(0)
	if firstRuns(rep) != 5 || rep.Count(Timeout) != 0 {
		t.Errorf("fourth run: test runs = %d, Timeout = %d, want 5 and 0", firstRuns(rep), rep.Count(Timeout))
	}
}

// TestRunLimitFromTestTimes checks that the default limit is derived from the per-test times
// measured during coverage measurement. A test slowed down by parallel load is waited for up to the
// limit of 3 times its measured time plus 5 seconds, even beyond 3 times the time of the baseline
// run, which is measured with nothing else running, plus 5 seconds. Limits are per launch (since
// 2026-12-12, they are derived from the time of the one test that the launch runs), so the limits
// of mutants that do not run the slow test do not grow. --timeout takes precedence over all of
// this.
func TestRunLimitFromTestTimes(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/lt\n\ngo 1.22\n",
		"a.go":      "package lt\n\nfunc Less(a, b int) bool { return a < b }\n\nfunc More(a, b int) bool { return a > b }\n",
		"a_test.go": "package lt\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {}\n\nfunc TestMore(t *testing.T) {}\n",
	}, map[string][]*fakeTest{"example.com/lt": {
		// TestLess takes 6 seconds (the per-launch limit is 23 seconds; it is not derived from
		// fakeBaselineTime of the baseline run). The per-launch limit of TestMore is 5 seconds.
		{name: "TestLess", covers: []string{"Less"}, survive: []string{"Less <→<="}, took: 6 * time.Second},
		{name: "TestMore", covers: []string{"More"}, survive: []string{"More >→>="}, hang: []string{"More >→<"}},
	}})
	run := func(step string, timeout time.Duration, noReuse bool) map[string]Status {
		t.Helper()
		cfg := c.config()
		cfg.Timeout, cfg.NoReuse = timeout, noReuse
		rep, _ := c.runConfig(cfg)
		got := map[string]Status{}
		for _, r := range rep.Results {
			got[mutantName(r.Mutant)] = r.Status
		}
		return got
	}
	def := run("default limit", 0, false)
	for name, st := range def {
		want := Killed
		switch name {
		case "Less <→<=", "More >→>=":
			want = Survived
		case "More >→<":
			want = Timeout
		}
		if st != want {
			t.Errorf("default limit: %s = %s, want %s", name, st, want)
		}
	}
	c.f.takeRuns()
	// The Timeout of More >→< came from a limit of 5 seconds. The 10 seconds of --timeout are
	// longer, so it is not reused but run again (with one limit of 23 seconds for the whole
	// package, it would be reused). The others are not Timeout, so they are reused.
	run("--timeout 10s", 10*time.Second, false)
	if runs := c.f.takeRuns(); len(runs) != 1 || !strings.HasPrefix(runs[0], "More ") || !strings.HasSuffix(runs[0], ">→<") {
		t.Errorf("mutants run with --timeout 10s = %q, want only More >→<", runs)
	}
	for name, st := range run("--timeout 5s", 5*time.Second, true) {
		want := def[name]
		if strings.HasPrefix(name, "Less ") {
			want = Timeout
		}
		if st != want {
			t.Errorf("--timeout 5s: %s = %s, want %s", name, st, want)
		}
	}
}

// longRunPattern is half of the limit of a command line on Windows (32767 characters). In the
// previous design, the tests of a unit were run in one launch, and all tests were run if the
// regular expression for -test.run was longer than this. The tests that use it check that a unit
// with that many tests runs them one at a time like any other.
const longRunPattern = 16 << 10

// TestRunLimitLongPattern checks that mutants covered by so many tests that a -test.run listing them
// would be too long are evaluated with the covering tests only, one at a time (AllTests is false),
// and not by running all tests, which would include the slow test that does not cover them.
func TestRunLimitLongPattern(t *testing.T) {
	parallelRun(t)
	// Create as many tests that cover Less as it takes for the total length of their names to
	// exceed longRunPattern. All of them are fast.
	var tests []*fakeTest
	for i := 0; len(tests)*100 <= longRunPattern; i++ {
		tests = append(tests, &fakeTest{name: fmt.Sprintf("TestLess%095d", i), covers: []string{"Less"}, survive: []string{"Less <→<="}})
	}
	// A slow test that does not cover Less. It would run if all tests were run.
	tests = append(tests, &fakeTest{name: "TestSlow", took: 6 * time.Second})
	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/lp\n\ngo 1.22\n",
		"a.go":      "package lp\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package lp\n",
	}, map[string][]*fakeTest{"example.com/lp": tests})
	c.cacheDir = ""
	_, got := c.run()
	for _, r := range got {
		want := Killed
		if mutantName(r.Mutant) == "Less <→<=" {
			want = Survived
		}
		if r.Status != want || r.AllTests {
			t.Errorf("%s = %s(AllTests %v), want %s(AllTests false)", mutantName(r.Mutant), r.Status, r.AllTests, want)
		}
	}
	if runs := c.f.takeRuns(); len(runs) == 0 {
		t.Error("no mutants were run")
	}
}

// sampleWorld is the world of the tests of testdata/sample. The verdicts are those of the tables in
// testdata/sample/README.md, except that all three returns of Clamp survive being replaced with the
// zero value (in the tables, only return lo does), because the rules name a mutant by its function
// and replacement and cannot tell the three apart.
func sampleWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{"example.com/sample": {
		{name: "TestClamp", covers: []string{"Clamp"}, survive: []string{"Clamp <→<=", "Clamp >→>=", "Clamp return→zero value"}},
		{name: "TestIsAdult", covers: []string{"IsAdult"}, survive: []string{"IsAdult >=→>"}},
		{name: "TestDiscount", covers: []string{"Discount"}},
	}}
}

// TestRunMutatorsSubsetCache checks that alternating between runs with only some mutators and full
// runs does not lose the entries of mutants that have already been evaluated (a run with only some
// mutators is merged into the previous entries). In the sequence ROR only → all → ROR only → all,
// the second run runs only the 14 mutants other than ROR, and the third and fourth runs neither
// build nor test anything.
func TestRunMutatorsSubsetCache(t *testing.T) {
	parallelRun(t)
	dir, err := filepath.Abs(filepath.Join("..", "..", "testdata", "sample"))
	if err != nil {
		t.Fatal(err)
	}
	c := &fakeEnv{t: t, dir: dir, cacheDir: t.TempDir(), f: newFake(sampleWorld())}
	run := func(use []string) *Report {
		t.Helper()
		cfg := c.config()
		cfg.Mutators = use
		rep, _ := c.runConfig(cfg)
		return rep
	}
	// Lower case and duplicates are accepted too.
	if rep := run([]string{"ror", "ROR"}); len(rep.Results) != 20 || firstRuns(rep) != 20 {
		t.Fatalf("first run (ROR only): results = %d, test runs = %d, want 20 and 20", len(rep.Results), firstRuns(rep))
	}
	c.f.takeRuns()
	rep := run(nil)
	if len(rep.Results) != 34 || rep.Reused != 20 || firstRuns(rep) != 14 {
		t.Errorf("second run (all): results = %d, reused = %d, test runs = %d; want 34, 20, 14", len(rep.Results), rep.Reused, firstRuns(rep))
	}
	for _, name := range c.f.takeRuns() {
		if strings.Contains(name, ":<") || strings.Contains(name, ":>") {
			t.Errorf("second run: ROR mutant %s was run again", name)
		}
	}
	for i, use := range [][]string{rorOnly, nil} {
		rep := run(use)
		want := 34
		if use != nil {
			want = 20
		}
		if len(rep.Results) != want || rep.Reused != want || rep.Builds != 0 || rep.CoverBuilds != 0 || firstRuns(rep) != 0 {
			t.Errorf("run %d: results = %d, reused = %d, builds = %d (coverage: %d), test runs = %d; want %d, %d, 0, 0, 0",
				i+3, len(rep.Results), rep.Reused, rep.Builds, rep.CoverBuilds, firstRuns(rep), want, want)
		}
	}
	if _, err := Run(context.Background(), Config{Mutators: []string{}, Dir: dir, tools: c.f}); err == nil {
		t.Error("no error for empty Mutators")
	}
}

// fakeSinceRepo returns an environment with a git repository made from the contents of
// testdata/sample, where IsAdult has an uncommitted edit.
func fakeSinceRepo(t *testing.T) *fakeEnv {
	t.Helper()
	c := &fakeEnv{t: t, dir: gitRepo(t), cacheDir: t.TempDir(), f: newFake(sampleWorld())}
	c.edit("sample.go", "\treturn age >= 18\n", "\treturn age >= 18 // edited\n")
	return c
}

func (c *fakeEnv) since(since string) *Report {
	c.t.Helper()
	cfg := c.config()
	cfg.Since = since
	rep, _ := c.runConfig(cfg)
	return rep
}

// TestRunSinceCache checks that a full run after --since evaluates the mutants that had not been
// evaluated and reuses those that had. git is real.
func TestRunSinceCache(t *testing.T) {
	parallelRun(t)
	c := fakeSinceRepo(t)
	rep := c.since("HEAD")
	if len(rep.Results) != 5 || firstRuns(rep) != 5 {
		t.Fatalf("--since: results = %d, test runs = %d, want 5 and 5", len(rep.Results), firstRuns(rep))
	}
	for _, name := range c.f.takeRuns() {
		if !strings.HasPrefix(name, "IsAdult ") {
			t.Errorf("--since: %s, which was not changed, was run", name)
		}
	}
	// The same --since again: if nothing changed, nothing is built or tested.
	rep = c.since("HEAD")
	if len(rep.Results) != 5 || rep.Reused != 5 || firstRuns(rep) != 0 || rep.CoverBuilds != 0 || rep.Builds != 0 {
		t.Errorf("second --since: results = %d, reused = %d, test runs = %d, builds = %d (coverage: %d); want 5, 5, 0, 0, 0",
			len(rep.Results), rep.Reused, firstRuns(rep), rep.Builds, rep.CoverBuilds)
	}
	// Full run: reuse the 5 mutants evaluated with --since and evaluate the remaining 15.
	rep = c.since("")
	if len(rep.Results) != 20 || rep.Reused != 5 || firstRuns(rep) != 15 {
		t.Errorf("full run: results = %d, reused = %d, test runs = %d; want 20, 5, 15", len(rep.Results), rep.Reused, firstRuns(rep))
	}
	for _, name := range c.f.takeRuns() {
		if strings.HasPrefix(name, "IsAdult ") {
			t.Errorf("full run: %s, which was evaluated with --since, was run again", name)
		}
	}
	if rep.Count(Survived) != 3 {
		t.Errorf("full run: Survived = %d, want 3 (the table in testdata/sample/README.md)", rep.Count(Survived))
	}
	// Another full run does nothing.
	rep = c.since("")
	if rep.Builds != 0 || rep.CoverBuilds != 0 || firstRuns(rep) != 0 || rep.Reused != 20 {
		t.Errorf("second full run: builds = %d (coverage: %d), test runs = %d, reused = %d; want 0, 0, 0, 20",
			rep.Builds, rep.CoverBuilds, firstRuns(rep), rep.Reused)
	}
}

// TestRunSinceAfterFull checks that, in the sequence full run → --since → --since → full run with
// no changes, nothing is built or tested after the first run (as the README says). git is real.
func TestRunSinceAfterFull(t *testing.T) {
	parallelRun(t)
	c := fakeSinceRepo(t)
	if rep := c.since(""); firstRuns(rep) != 20 {
		t.Fatalf("first full run: test runs = %d, want 20", firstRuns(rep))
	}
	for i, since := range []string{"HEAD", "HEAD", ""} {
		rep := c.since(since)
		want := 20
		if since != "" {
			want = 5
		}
		if len(rep.Results) != want || rep.Reused != want || rep.Builds != 0 || rep.CoverBuilds != 0 || firstRuns(rep) != 0 {
			t.Errorf("run %d (--since=%q): results = %d, reused = %d, builds = %d (coverage: %d), test runs = %d; want %d, %d, 0, 0, 0",
				i+2, since, len(rep.Results), rep.Reused, rep.Builds, rep.CoverBuilds, firstRuns(rep), want, want)
		}
	}
}

// TestRunIsolatedFailure checks that, when a test fails when run alone, Run emits a warning instead
// of stopping and evaluates the mutants that this test covers by running all tests together.
func TestRunIsolatedFailure(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod": "module example.com/dep\n\ngo 1.22\n",
		"a.go": `package dep

var state int

func Less(a, b int) bool { return a < b }

// Unused is not called by any test.
func Unused(a, b int) bool { return a > b }
`,
		"a_test.go": `package dep

import "testing"

func TestSet(t *testing.T) { state = 1 }

// TestNeedsSet fails unless TestSet has run before it.
func TestNeedsSet(t *testing.T) {
	if state != 1 {
		t.Fatal("TestSet has not run before this test")
	}
	if !Less(1, 2) || Less(2, 1) {
		t.Error("Less")
	}
}
`,
	}, map[string][]*fakeTest{"example.com/dep": {
		{name: "TestSet"},
		{name: "TestNeedsSet", covers: []string{"Less"}, alone: true, survive: []string{"Less <→<="}},
	}})
	c.cacheDir = ""
	rep, _ := c.run()
	want := "example.com/dep: tests that fail when run alone. They may depend on other tests, so a mutant they cover that survives the other tests is also evaluated by running all tests of this package together once in one process (Killed can then mean that a test fails only when all of them run):\n  TestNeedsSet"
	if len(rep.Warnings) != 1 || rep.Warnings[0] != want {
		t.Errorf("warnings = %q, want [%q]", rep.Warnings, want)
	}
	if len(rep.Results) != 10 {
		t.Fatalf("got %d mutants, want 10", len(rep.Results))
	}
	for _, r := range rep.Results {
		if covered := r.Pos.Line == 5; r.AllTests != covered || (r.Status == NoCoverage) == covered {
			t.Errorf("%s: %s (AllTests=%v), want Less evaluated with all tests and Unused as NoCoverage", key(r), r.Status, r.AllTests)
		}
	}
	if firstRuns(rep) != 5 {
		t.Errorf("mutant runs = %d, want 5", firstRuns(rep))
	}
	for _, r := range c.f.runs {
		if r.tests != "*" {
			t.Errorf("%s: only %s was run with -test.run, want all tests", r.name, r.tests)
		}
	}
	got := map[string]Status{}
	for _, r := range rep.Results {
		got[key(r)] = r.Status
	}
	if got["5:<→>="] != Killed {
		t.Errorf("5:<→>=: %s, want Killed", got["5:<→>="])
	}
	if got["5:<→<="] != Survived {
		t.Errorf("5:<→<=: %s, want Survived", got["5:<→<="])
	}
}

// TestRunBaselineFails checks that, if the baseline run fails twice, Run stops with an error without
// running any mutant.
func TestRunBaselineFails(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/bad\n\ngo 1.22\n",
		"a.go":      "package bad\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package bad\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {\n\tif Less(1, 2) {\n\t\tt.Fatal(\"fails on purpose\")\n\t}\n}\n",
	}, map[string][]*fakeTest{"example.com/bad": {{name: "TestLess", covers: []string{"Less"}}}})
	c.f.test("example.com/bad", "TestLess").broken = true
	_, err := Run(context.Background(), c.config())
	if err == nil || !strings.Contains(err.Error(), "example.com/bad: the tests fail with no mutant active; fix the tests first (") ||
		!strings.Contains(err.Error(), "an empty temporary directory of its own") || !strings.Contains(err.Error(), "): exit status 1") {
		t.Errorf("err = %v, want the error for a failure with no mutant active", err)
	}
	if !isBaselineError(err) {
		t.Errorf("err = %v, want a *BaselineError", err)
	}
	if runs := c.f.takeRuns(); len(runs) != 0 || len(c.f.baselines) != 2 {
		t.Errorf("mutants were run: %q, and %d baseline runs, want none and 2", runs, len(c.f.baselines))
	}
}

func isBaselineError(err error) bool {
	var be *BaselineError
	return errors.As(err, &be)
}

// TestRunBaselineErrorKinds checks which failures with no mutant active are a BaselineError: a test
// binary that fails while listing its tests is one; a process that could not be started and a
// canceled run are not, so that the CLI does not report them as failing tests.
func TestRunBaselineErrorKinds(t *testing.T) {
	parallelRun(t)
	files := map[string]string{
		"go.mod":    "module example.com/bad\n\ngo 1.22\n",
		"a.go":      "package bad\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package bad\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {\n\tif !Less(1, 2) {\n\t\tt.Fatal(\"Less\")\n\t}\n}\n",
	}
	world := func() map[string][]*fakeTest {
		return map[string][]*fakeTest{"example.com/bad": {{name: "TestLess", covers: []string{"Less"}}}}
	}
	for _, tt := range []struct {
		coverFail string
		want      bool
	}{{"list", true}, {"list-start", false}} {
		c := newFakeEnv(t, files, world())
		c.f.coverFail = map[string]string{"example.com/bad": tt.coverFail}
		if _, err := Run(context.Background(), c.config()); err == nil || isBaselineError(err) != tt.want {
			t.Errorf("%s: err = %v, want an error with *BaselineError: %v", tt.coverFail, err, tt.want)
		}
	}

	c := newFakeEnv(t, files, world())
	c.f.test("example.com/bad", "TestLess").broken = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.f.onBaseline = func(string) { cancel() }
	if _, err := Run(ctx, c.config()); err == nil || isBaselineError(err) {
		t.Errorf("canceled: err = %v, want an error that is not a *BaselineError", err)
	}
}

// namedBoolWorld is the world of namedBoolModule's tests.
func namedBoolWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{"example.com/nb": {{name: "TestAll", covers: []string{"F", "G", "H", "K"}}}}
}

// badNamedBool returns a fake environment where the mutation sites a < b in F and a == b in K of
// namedBoolModule break the build. It finds the site IDs by evaluating the module once.
func badNamedBool(t *testing.T) *fakeEnv {
	t.Helper()
	c := newFakeEnv(t, namedBoolModule, namedBoolWorld())
	c.cacheDir = ""
	rep, _ := c.run()
	c.f.badSites = map[int]string{}
	for _, r := range rep.Results {
		if r.Pos.Line == 5 || (r.Pos.Line == 11 && r.Original == "==") {
			c.f.badSites[r.Site] = "cannot use _gomutator_cmp(…) (value of type bool) as MyBool value"
		}
	}
	if len(c.f.badSites) != 2 {
		t.Fatalf("got %d sites that break the build, want 2", len(c.f.badSites))
	}
	c.f.takeRuns()
	return c
}

// TestRunCompileErrorAttribute checks that, when the build fails, the mutation sites that cause it
// are identified from the error positions and excluded, and the binary is built again.
func TestRunCompileErrorAttribute(t *testing.T) {
	parallelRun(t)
	c := badNamedBool(t)
	rep, got := c.run()
	checkCompileErrors(t, rep, byLine(got), "MyBool")
	// Both sites are found from the errors of the first build, so there are 2 builds.
	if rep.Builds != 2 {
		t.Errorf("builds = %d, want 2", rep.Builds)
	}
	c.expectRan("after the exclusion", got, "F", "G", "H", "K")
}

// TestRunCompileErrorBisect checks that, when the error positions do not identify the cause, the
// mutation sites that cause the failure are found by bisection.
func TestRunCompileErrorBisect(t *testing.T) {
	parallelRun(t)
	c := badNamedBool(t)
	c.f.noPos = true
	rep, got := c.run()
	checkCompileErrors(t, rep, byLine(got), "found by bisection")
	if rep.Builds < 3 {
		t.Errorf("builds = %d, want at least 3 with bisection", rep.Builds)
	}
	c.expectRan("after the exclusion", got, "F", "G", "H", "K")
}

// TestRunCompileErrorNotMutant checks that, if the build fails even with no mutation sites
// embedded, Run stops with an error without searching.
func TestRunCompileErrorNotMutant(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, namedBoolModule, namedBoolWorld())
	c.cacheDir = ""
	c.f.brokenRuntime = true
	_, err := Run(context.Background(), c.config())
	if err == nil || !strings.Contains(err.Error(), "only the runtime file") {
		t.Fatalf("err = %v, want the error for a failure not caused by a mutation site", err)
	}
	if n := len(c.f.switchBuilds); n != 2 {
		t.Errorf("switch builds = %d, want 2 (one with everything embedded and one with nothing embedded)", n)
	}
}

// TestRunCompileErrorNothingToRun checks that a failure of the switch build is not an error in a
// package with no mutants to run (when there is no previous entry, the switch binary is built ahead
// of time, in parallel with the coverage measurement).
func TestRunCompileErrorNothingToRun(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, namedBoolModule, map[string][]*fakeTest{"example.com/nb": {{name: "TestNone"}}})
	c.cacheDir = ""
	c.f.brokenRuntime = true
	rep, err := Run(context.Background(), c.config())
	if err != nil {
		t.Fatal(err)
	}
	if n := rep.Count(NoCoverage); n == 0 || n != len(rep.Results) {
		t.Errorf("NoCoverage = %d (of %d), want all NoCoverage", n, len(rep.Results))
	}
	if runs := c.f.takeRuns(); len(runs) != 0 {
		t.Errorf("mutants were run: %q", runs)
	}
}

// TestRunCompileErrorDiscarded checks that nothing remains of a failed build that is not an error because
// there are no mutants to run (TestRunCompileErrorNothingToRun), if it excluded mutation sites before it
// failed: their mutants are not CompileError, neither in the report nor in the cache. Otherwise, later runs
// would go on reusing that verdict.
func TestRunCompileErrorDiscarded(t *testing.T) {
	parallelRun(t)
	c := badNamedBool(t)
	c.cacheDir = filepath.Join(t.TempDir(), ".gomutator")
	c.f.test("example.com/nb", "TestAll").covers = nil
	c.f.brokenRuntime = true
	for _, step := range []string{"first run", "second run"} {
		rep, _ := c.run()
		if n := rep.Count(NoCoverage); n == 0 || n != len(rep.Results) {
			t.Errorf("%s: NoCoverage = %d (of %d), want all NoCoverage", step, n, len(rep.Results))
		}
		entries := c.saved()["example.com/nb"].Mutants
		if len(entries) != len(rep.Results) {
			t.Errorf("%s: %d entries were saved for %d mutants", step, len(entries), len(rep.Results))
		}
		for _, e := range entries {
			if e.Status != NoCoverage.String() {
				t.Errorf("%s: saved as %s (%s), want NoCoverage", step, e.Status, e.Reason)
			}
		}
	}
}

// TestRunCompileErrorAfterExclude checks that, if the build made ahead of time excludes mutation
// sites and then fails for a reason other than mutants, Run stops with an error even if the mutants
// of those sites are the only ones to run (as without building ahead of time, the mutants to run
// are decided from the sites before this build excludes any).
func TestRunCompileErrorAfterExclude(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, namedBoolModule, map[string][]*fakeTest{"example.com/nb": {{name: "TestF", covers: []string{"F"}}}})
	c.cacheDir = ""
	rep, _ := c.run()
	c.f.badSites = map[int]string{}
	for _, r := range rep.Results {
		if r.Pos.Line == 5 {
			c.f.badSites[r.Site] = "cannot use _gomutator_cmp(…) (value of type bool) as MyBool value"
		}
	}
	if len(c.f.badSites) != 1 {
		t.Fatalf("got %d sites that break the build, want 1", len(c.f.badSites))
	}
	c.f.takeRuns()
	c.f.brokenRuntime = true
	_, err := Run(context.Background(), c.config())
	if err == nil || !strings.Contains(err.Error(), "only the runtime file") {
		t.Fatalf("err = %v, want the error for a failure not caused by a mutation site", err)
	}
}

// byLine turns a map from Key to result into a map from "line:original→replacement" to result.
func byLine(results map[string]MutantResult) map[string]MutantResult {
	out := map[string]MutantResult{}
	for _, r := range results {
		out[key(r)] = r
	}
	return out
}

// TestRunParallelDefault checks that Run passes DefaultParallel to the coverage measurement if
// Config.Parallel is 0, and the given number if it is set (the same value is also passed to the
// mutant runs). If 0 were passed on as is, neither could launch a single test.
func TestRunParallelDefault(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/pd\n\ngo 1.22\n",
		"a.go":      "package pd\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package pd\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {\n\tif !Less(1, 2) {\n\t\tt.Fatal()\n\t}\n}\n",
	}, map[string][]*fakeTest{"example.com/pd": {{name: "TestLess", covers: []string{"Less"}}}})
	c.cacheDir = ""
	cfg := c.config()
	for _, cfg.Parallel = range []int{0, 3} {
		c.runConfig(cfg)
	}
	if got, want := c.f.measureParallel, []int{DefaultParallel(runtime.NumCPU()), 3}; !slices.Equal(got, want) {
		t.Errorf("numbers passed to the measurement = %v, want %v", got, want)
	}
}
