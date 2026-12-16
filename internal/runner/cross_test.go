package runner

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
)

// crossModule is a module where b has no tests and only the tests of a cover it. e2e is a package
// with only test files, and it checks b.Pos(0).
var crossModule = map[string]string{
	"go.mod": "module example.com/cross\n\ngo 1.22\n",
	"b/b.go": `package b

func Pos(x int) bool { return x > 0 }

func Unused(x int) int { return x + 1 }
`,
	"a/a.go": `package a

import "example.com/cross/b"

func Sign(x int) int {
	if b.Pos(x) {
		return 1
	}
	return 0
}
`,
	"a/a_test.go": `package a

import "testing"

func TestSign(t *testing.T) {
	if Sign(5) != 1 || Sign(-5) != 0 {
		t.Fatal("Sign")
	}
}
`,
	"e2e/e2e_test.go": `package e2e

import (
	"testing"

	"example.com/cross/b"
)

func TestZero(t *testing.T) {
	if b.Pos(0) {
		t.Fatal("Pos(0)")
	}
}
`,
}

// crossWorld is the world of crossModule's tests (the same verdicts as those derived by hand for
// the real tests). a.TestSign covers Sign and b.Pos, and Pos >→>= gets past it because the result
// is the same for Sign(5) and Sign(-5). e2e.TestZero covers b.Pos.
func crossWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{
		"example.com/cross/a": {
			{name: "TestSign", covers: []string{"Sign", "example.com/cross/b.Pos"}, survive: []string{"example.com/cross/b.Pos >→>="}},
		},
		"example.com/cross/e2e": {
			{name: "TestZero", covers: []string{"example.com/cross/b.Pos"}},
		},
	}
}

// crossWant is the expectation for one mutant of crossModule.
type crossWant struct {
	status   Status
	killedBy string // KilledBy, without the example.com/cross/ prefix
}

// crossKey names a mutant as "package/function:original→replacement" (without the line, so that
// adding comments does not change it).
func crossKey(r MutantResult) string {
	return strings.TrimPrefix(r.PkgPath, "example.com/cross/") + "/" + strings.TrimPrefix(r.Scope, "func ") + ":" + r.Original + "→" + r.Replacement
}

// checkCross checks the verdicts of the mutants and the tests that failed.
func checkCross(t *testing.T, step string, rep *Report, want map[string]crossWant) {
	t.Helper()
	if len(rep.Results) != len(want) {
		t.Errorf("%s: ミュータントの数 = %d, want %d", step, len(rep.Results), len(want))
	}
	for _, r := range rep.Results {
		w, ok := want[crossKey(r)]
		if !ok {
			t.Errorf("%s: 思っていないミュータント %s", step, crossKey(r))
			continue
		}
		if killedBy := strings.TrimPrefix(r.KilledBy, "example.com/cross/"); r.Status != w.status || killedBy != w.killedBy {
			t.Errorf("%s: %s: %s(%s), want %s(%s)", step, crossKey(r), r.Status, r.KilledBy, w.status, w.killedBy)
		}
	}
}

// crossAll is the expectation for ./... with --cross-package (derived by hand). The 3 mutants of a
// are killed by tests of their own package, so only the test name appears. In b, the 5 mutants of
// Pos other than >→>= are detected by a.TestSign, and >→>= gets past a.TestSign and is detected by
// e2e.TestZero. No test covers Unused.
var crossAll = map[string]crossWant{
	"a/Sign:条件→true":      {Killed, "TestSign"},
	"a/Sign:条件→false":     {Killed, "TestSign"},
	"a/Sign:return→ゼロ値":   {Killed, "TestSign"},
	"b/Pos:>→<":           {Killed, "a.TestSign"},
	"b/Pos:>→<=":          {Killed, "a.TestSign"},
	"b/Pos:>→>=":          {Killed, "e2e.TestZero"},
	"b/Pos:>→==":          {Killed, "a.TestSign"},
	"b/Pos:>→!=":          {Killed, "a.TestSign"},
	"b/Pos:return→ゼロ値":    {Killed, "a.TestSign"},
	"b/Unused:+→-":        {NoCoverage, ""},
	"b/Unused:return→ゼロ値": {NoCoverage, ""},
}

// withoutE2E is crossAll as expected when the tests of e2e are not used. >→>= gets past a.TestSign
// and is Survived.
func withoutE2E() map[string]crossWant {
	want := maps.Clone(crossAll)
	want["b/Pos:>→>="] = crossWant{Survived, ""}
	return want
}

// crossOff is the expectation for ./... without --cross-package. b has no tests, so all 8 of its
// mutants are NoCoverage.
func crossOff() map[string]crossWant {
	want := map[string]crossWant{}
	for k, w := range crossAll {
		if strings.HasPrefix(k, "b/") {
			w = crossWant{NoCoverage, ""}
		}
		want[k] = w
	}
	return want
}

// results indexes the results of rep by MutantKey.
func results(rep *Report) map[string]MutantResult {
	got := map[string]MutantResult{}
	for _, r := range rep.Results {
		got[r.Key] = r
	}
	return got
}

func newCrossEnv(t *testing.T) *fakeEnv {
	c := newFakeEnv(t, crossModule, crossWorld())
	// Test sources and the packages they link are determined from go list, so use the real one. The
	// edits in the tests do not change the imports or the list of files, so launch it only once per
	// pattern and reuse the output (depHashes reads the contents of the files every time).
	c.f.list = memoList(realToolchain{}.listDeps)
	return c
}

// memoList remembers the go list output for each pattern and returns it.
func memoList(list func(ctx context.Context, dir string, patterns []string) ([]byte, error)) func(ctx context.Context, dir string, patterns []string) ([]byte, error) {
	var mu sync.Mutex
	seen := map[string][]byte{}
	return func(ctx context.Context, dir string, patterns []string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		key := strings.Join(patterns, " ")
		if out, ok := seen[key]; ok {
			return out, nil
		}
		out, err := list(ctx, dir, patterns)
		if err == nil {
			seen[key] = out
		}
		return out, err
	}
}

// crossConfig is a configuration with all mutators and no cache.
func (c *fakeEnv) crossConfig(cross bool, patterns ...string) Config {
	cfg := c.config(patterns...)
	cfg.Mutators, cfg.CacheDir, cfg.CrossPackage = nil, "", cross
	return cfg
}

// TestRunCrossPackage checks that, with --cross-package, the mutants of b, which has no tests, are
// evaluated with the tests of a, which links b, and of e2e, a package with only test files, and
// that tests of packages not in the patterns are not used. Without the flag, mutants are evaluated
// only with the tests of their own package (go list is launched even without the cache, to count
// the test files of the test sources under the build constraints).
func TestRunCrossPackage(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	listed := 0
	c.f.list = memoList(func(ctx context.Context, dir string, patterns []string) ([]byte, error) {
		listed++
		return realToolchain{}.listDeps(ctx, dir, patterns)
	})

	// ./... without the flag: one build of each kind for a, and runs for the 3 mutants of a. go
	// list is launched even without the cache.
	rep, _ := c.runConfig(c.crossConfig(false, "./..."))
	checkCross(t, "フラグなし", rep, crossOff())
	expectRuns(t, "フラグなし", rep, 1, 1, 3)
	if listed != 1 {
		t.Errorf("フラグなし: go list を %d 回起こした, want 1", listed)
	}
	if score, _, _ := rep.Score(); score < 27.2 || score > 27.3 {
		t.Errorf("フラグなし: スコア = %.1f%%, want 27.3%%(11 個中 3 個)", score)
	}

	// ./...: 2 switch builds and 2 coverage builds, for a and e2e. There are 10 runs: 3 mutants of
	// a, 5 of Pos in b (detected by a), and 2 for >→>= (gets past a, detected by e2e).
	c.f.takeRuns()
	rep, _ = c.runConfig(c.crossConfig(true, "./..."))
	checkCross(t, "./...", rep, crossAll)
	expectRuns(t, "./...", rep, 2, 2, 10)
	if listed != 1 {
		t.Errorf("./...: go list を %d 回起こした, want 1(同じパターンなので、前の回の結果を使う)", listed)
	}
	if score, _, _ := rep.Score(); score < 81.8 || score > 81.9 {
		t.Errorf("./...: スコア = %.1f%%, want 81.8%%(11 個中 9 個)", score)
	}
	// Both a.TestSign and e2e.TestZero cover the mutants of Pos in b (listed in the order of the
	// test sources).
	for _, r := range rep.Results {
		if strings.HasSuffix(r.Scope, " Pos") {
			if got := strings.Join(r.Tests, ","); got != "example.com/cross/a.TestSign,example.com/cross/e2e.TestZero" || r.AllTests {
				t.Errorf("./...: %s: 判定に使ったテスト = %q(全テスト=%v)", crossKey(r), got, r.AllTests)
			}
		}
	}
	// Only >→>= runs in the binary of e2e.
	var e2e []string
	for _, run := range c.f.runs {
		if run.src == "example.com/cross/e2e" {
			e2e = append(e2e, run.name)
		}
	}
	if !slices.Equal(e2e, []string{"Pos 3:>→>="}) {
		t.Errorf("./...: e2e で実行したミュータント = %q", e2e)
	}

	// ./a ./b: e2e is not used, so >→>= is Survived. There is one build of each kind for a, and
	// runs for the 3 mutants of a and the 6 of Pos.
	rep, _ = c.runConfig(c.crossConfig(true, "./a", "./b"))
	checkCross(t, "./a ./b", rep, withoutE2E())
	expectRuns(t, "./a ./b", rep, 1, 1, 9)

	// ./b only: no test source links b, so all 8 mutants are NoCoverage and nothing is built.
	rep, _ = c.runConfig(c.crossConfig(true, "./b"))
	onlyB := map[string]crossWant{}
	for k := range crossAll {
		if strings.HasPrefix(k, "b/") {
			onlyB[k] = crossWant{NoCoverage, ""}
		}
	}
	checkCross(t, "./b", rep, onlyB)
	expectRuns(t, "./b", rep, 0, 0, 0)
}

// TestRunCrossPackageStaged checks that, when an earlier test source detects everything, the
// binaries of later test sources are not built (their coverage is still measured, because it
// decides the tests used for evaluation).
func TestRunCrossPackageStaged(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	c.f.test("example.com/cross/a", "TestSign").survive = nil
	rep, _ := c.runConfig(c.crossConfig(true, "./..."))
	want := maps.Clone(crossAll)
	want["b/Pos:>→>="] = crossWant{Killed, "a.TestSign"}
	checkCross(t, "./...", rep, want)
	// The switch build is only for a; the coverage builds are for a and e2e. The runs are for the 3
	// mutants of a and the 6 of Pos.
	expectRuns(t, "./...", rep, 1, 2, 9)
}

// TestRunCrossPackageCache checks how much of the results evaluated with tests of other packages is
// reused.
func TestRunCrossPackageCache(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	run := func(patterns ...string) *Report {
		t.Helper()
		cfg := c.config(patterns...)
		cfg.Mutators, cfg.CrossPackage = nil, true
		rep, _ := c.runConfig(cfg)
		return rep
	}
	rep := run("./...")
	checkCross(t, "1 回目", rep, crossAll)

	// With no changes, nothing is built or run.
	rep = run("./...")
	expectRuns(t, "2 回目", rep, 0, 0, 0)
	checkCross(t, "2 回目", rep, crossAll)

	// When a comment is added to b, a is reused in stage 1 (the hash of a's code is based on the
	// AST, so it does not change). b is a test-only dependency of e2e, and test-only dependencies
	// are tracked by their raw files, so the tests of e2e count as changed. b goes to stage 2,
	// which reuses the 5 mutants detected by a.TestSign and runs >→>=, detected by e2e.TestZero,
	// again (gets past a, detected by e2e).
	c.edit("b/b.go", "package b\n", "// Package b はテスト用です。\npackage b\n")
	rep = run("./...")
	checkCross(t, "b のコメント", rep, crossAll)
	expectRuns(t, "b のコメント", rep, 2, 2, 2)
	got := results(rep)
	if r, n := countReused(got, "Sign"); r != 3 || n != 3 {
		t.Errorf("b のコメント: Sign の使い回し %d / %d, want 3 / 3", r, n)
	}
	if r, n := countReused(got, "Pos"); r != 5 || n != 6 {
		t.Errorf("b のコメント: Pos の使い回し %d / %d, want 5 / 6", r, n)
	}

	// Changing the test of e2e also runs only >→>= again.
	c.edit("e2e/e2e_test.go", "\tif b.Pos(0) {", "\t_ = b.Pos(1)\n\tif b.Pos(0) {")
	rep = run("./...")
	checkCross(t, "e2e の編集", rep, crossAll)
	expectRuns(t, "e2e の編集", rep, 2, 2, 2)

	// Change the non-test code of a (Sign does not change, so the 3 mutants of a are reused). The
	// results of b evaluated with a.TestSign cannot be trusted once the code of a changes, so they
	// are not reused but run again (the 5 mutants of Pos detected by a.TestSign). >→>=, detected by
	// e2e.TestZero, is reused because neither the tests nor the code of e2e changed.
	c.edit("a/a.go", "func Sign", "var _ = 0\n\nfunc Sign")
	rep = run("./...")
	checkCross(t, "a のコードの編集", rep, crossAll)
	expectRuns(t, "a のコードの編集", rep, 1, 2, 5)
	got = results(rep)
	if r, n := countReused(got, "Sign"); r != 3 || n != 3 {
		t.Errorf("a のコードの編集: Sign の使い回し %d / %d, want 3 / 3", r, n)
	}
	if r, n := countReused(got, "Pos"); r != 1 || n != 6 {
		t.Errorf("a のコードの編集: Pos の使い回し %d / %d, want 1 / 6", r, n)
	}

	// Running only ./b does not use the tests of a and e2e, so the entries evaluated with them are
	// not used.
	rep = run("./b")
	if n := rep.Count(NoCoverage); n != 8 || rep.Reused != 0 {
		t.Errorf("./b: NoCoverage %d 個、使い回し %d 個, want 8 と 0", n, rep.Reused)
	}
	expectRuns(t, "./b", rep, 0, 0, 0)
	// The following ./... reuses a in stage 1, runs the 6 mutants of Pos in b again, and returns to
	// the original verdicts (coverage and switch builds for a and e2e; 5 mutants run once each in
	// a, and >→>= runs twice).
	rep = run("./...")
	checkCross(t, "./b のあとの ./...", rep, crossAll)
	expectRuns(t, "./b のあとの ./...", rep, 2, 2, 7)
	if r, n := countReused(results(rep), "Sign"); r != 3 || n != 3 {
		t.Errorf("./b のあとの ./...: Sign の使い回し %d / %d, want 3 / 3", r, n)
	}
}

// TestRunCrossPackageToggle checks that toggling --cross-package does not mix the cached results
// with and without the flag. The package hash includes a mark for the flag, so stage 1 cannot be
// used, and the stage 2 conditions decide what is evaluated again.
func TestRunCrossPackageToggle(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	run := func(cross bool) *Report {
		t.Helper()
		cfg := c.config("./...")
		cfg.Mutators, cfg.CrossPackage = nil, cross
		rep, _ := c.runConfig(cfg)
		return rep
	}
	rep := run(false)
	checkCross(t, "フラグなし", rep, crossOff())
	expectRuns(t, "フラグなし", rep, 1, 1, 3)

	// With the flag, neither package is used in stage 1. The 3 mutants of a have the same covering
	// tests, so stage 2 reuses them. The 6 mutants of b were NoCoverage before (which is not
	// reused), so they are run (6 runs in a, and 1 in e2e for >→>=, which gets past a).
	rep = run(true)
	checkCross(t, "フラグあり", rep, crossAll)
	expectRuns(t, "フラグあり", rep, 2, 2, 7)
	if r, n := countReused(results(rep), "Sign"); r != 3 || n != 3 {
		t.Errorf("フラグあり: Sign の使い回し %d / %d, want 3 / 3", r, n)
	}

	// Without the flag again, stage 1 is again not used. a is reused in stage 2, and b goes back to
	// NoCoverage.
	rep = run(false)
	checkCross(t, "フラグなしに戻す", rep, crossOff())
	expectRuns(t, "フラグなしに戻す", rep, 0, 1, 0)
	if rep.Reused != 3 {
		t.Errorf("フラグなしに戻す: 使い回し %d 個, want 3", rep.Reused)
	}
}

// TestRunCrossPackageBrokenSource checks that, when a test source used only to evaluate other
// packages (e2e) fails with no mutant active, Run emits a warning and drops that test source, and
// that it still stops as before when the tests of a mutant's own package fail.
func TestRunCrossPackageBrokenSource(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	c.f.test("example.com/cross/e2e", "TestZero").broken = true
	cfg := c.config("./...")
	cfg.Mutators, cfg.CrossPackage = nil, true
	rep, _ := c.runConfig(cfg)
	checkCross(t, "e2e が落ちる", rep, withoutE2E())
	// e2e also fails when run alone (its coverage is not trusted), so that warning is emitted too.
	wantWarn := baselineFailureWarning("example.com/cross/e2e", "TestZero")
	if !slices.Contains(rep.Warnings, wantWarn) || !slices.Contains(rep.Warnings, isolatedFailureWarning("example.com/cross/e2e", []string{"TestZero"}, true)) {
		t.Errorf("警告 = %q", rep.Warnings)
	}
	// The tests of a dropped test source do not remain in the tests used for the verdict.
	for _, r := range rep.Results {
		if crossKey(r) == "b/Pos:>→>=" && strings.Join(r.Tests, ",") != "example.com/cross/a.TestSign" {
			t.Errorf(">→>=: 判定に使ったテスト = %q", r.Tests)
		}
	}
	// Entries made after dropping a failed test source are not used in stage 1 (if it failed
	// because of the environment, it may be fixed by now). In stage 2, the 5 mutants detected by a
	// are reused, and >→>= is run again in a because its set of covering tests (which includes e2e)
	// differs from the entry. e2e fails again, so it is dropped and the warning is emitted again.
	rep, _ = c.runConfig(cfg)
	checkCross(t, "2 回目", rep, withoutE2E())
	expectRuns(t, "2 回目", rep, 2, 2, 1)
	if !slices.Contains(rep.Warnings, wantWarn) {
		t.Errorf("2 回目: 警告 = %q", rep.Warnings)
	}

	// If the tests of the own package, a, fail, stop with an error.
	c.f.test("example.com/cross/e2e", "TestZero").broken = false
	c.f.test("example.com/cross/a", "TestSign").broken = true
	cfg.CacheDir = ""
	if _, err := Run(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "example.com/cross/a: ") {
		t.Errorf("a が落ちるときのエラー = %v", err)
	}
}

// TestRunCrossPackageReal checks the verdicts of --cross-package with the real go. It relies on the
// following, which the fake implementation cannot check: the file names in the profile when several
// packages are passed to -coverpkg, how go list reports a package with only test files, and that
// the test binaries of a and e2e contain the transformed code of b.
func TestRunCrossPackageReal(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, crossModule)
	// The real tests are all fast, so turn off the rule that fast tests are never left out
	// (fastTestLimit), to check the path that leaves tests out.
	rep, err := Run(context.Background(), Config{Parallel: testParallel, Dir: dir, CrossPackage: true, keepFast: -1})
	if err != nil {
		t.Fatal(err)
	}
	checkCross(t, "./...", rep, crossAll)
	// In a.TestSign (Sign(5) and Sign(-5)), the value of b.Pos >→>= does not change, so it is not
	// run in a; it is run in e2e.TestZero (Pos(0)) and detected (the earlier method would need 10
	// runs).
	expectRuns(t, "./...", rep, 2, 2, 9)
	for _, r := range rep.Results {
		if crossKey(r) == "b/Pos:>→>=" && (r.Uninfected || !r.Narrowed) {
			t.Errorf("b.Pos >→>=: Uninfected %v、Narrowed %v; want false、true(a のテストを省いて Killed)", r.Uninfected, r.Narrowed)
		}
	}
}

// TestRunCrossPackageBrokenSourceRecovers checks that, after a test source that failed with no
// mutant active (e2e) was dropped for the evaluation, if e2e works again without any file change
// (it had failed because of the environment), the results made without it are not reused and e2e is
// used to evaluate again.
func TestRunCrossPackageBrokenSourceRecovers(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	c.f.test("example.com/cross/e2e", "TestZero").broken = true
	cfg := c.config("./...")
	cfg.Mutators, cfg.CrossPackage = nil, true
	rep, _ := c.runConfig(cfg)
	checkCross(t, "e2e が落ちる", rep, withoutE2E())
	c.f.test("example.com/cross/e2e", "TestZero").broken = false
	rep, _ = c.runConfig(cfg)
	checkCross(t, "e2e が直った", rep, crossAll)
	if len(rep.Warnings) != 0 {
		t.Errorf("e2e が直った: 警告 = %q", rep.Warnings)
	}
	// a is reused in stage 1. In stage 2, b reuses the 5 mutants detected by a and runs >→>= again
	// in a and e2e.
	expectRuns(t, "e2e が直った", rep, 2, 2, 2)
	if r, n := countReused(results(rep), "Pos"); r != 5 || n != 6 {
		t.Errorf("e2e が直った: Pos の使い回し %d / %d, want 5 / 6", r, n)
	}
}

// TestRunCrossPackagePatternAndImports checks that the results of b evaluated with the tests of
// another test source, a, are reused even when the representation or the contents of a package that
// a imports (c) change. Only a's own code is added to the hash of the tests of a used to evaluate
// b, not the packages it imports (the same approximation as the tests of the own package, which do
// not track edits of callees). c has only declarations and no mutants.
func TestRunCrossPackagePatternAndImports(t *testing.T) {
	parallelRun(t)
	module := maps.Clone(crossModule)
	module["c/c.go"] = "package c\n\ntype T struct{}\n"
	module["a/a.go"] = strings.Replace(module["a/a.go"], `import "example.com/cross/b"`,
		"import (\n\t\"example.com/cross/b\"\n\t\"example.com/cross/c\"\n)\n\nvar _ c.T", 1)
	c := newFakeEnv(t, module, crossWorld())
	c.f.list = memoList(realToolchain{}.listDeps)
	run := func(patterns ...string) *Report {
		t.Helper()
		cfg := c.config(patterns...)
		cfg.Mutators, cfg.CrossPackage = nil, true
		rep, _ := c.runConfig(cfg)
		return rep
	}
	rep := run("./...")
	checkCross(t, "1 回目", rep, crossAll)

	// Changing only the patterns, without changing files, means that c is no longer loaded (its
	// representation in the hash of a's code changes from the AST of the declarations to the
	// contents of the files), so b cannot be used in stage 1, but stage 2 reuses everything.
	// Changing back gives the same result.
	for _, patterns := range [][]string{{"./a", "./b", "./e2e"}, {"./..."}} {
		step := strings.Join(patterns, " ")
		rep = run(patterns...)
		checkCross(t, step, rep, crossAll)
		if rep.TestRuns != 0 {
			t.Errorf("%s: 実行 %d 回, want 0", step, rep.TestRuns)
		}
		if r, n := countReused(results(rep), "Pos"); r != 6 || n != 6 {
			t.Errorf("%s: Pos の使い回し %d / %d, want 6 / 6", step, r, n)
		}
	}

	// Changing c, which a imports, still reuses the results of b evaluated with the tests of a.
	c.edit("c/c.go", "type T struct{}", "type T struct{ X int }")
	rep = run("./...")
	checkCross(t, "c の編集", rep, crossAll)
	if rep.TestRuns != 0 {
		t.Errorf("c の編集: 実行 %d 回, want 0", rep.TestRuns)
	}
}

// TestRunCrossPackageOwnTimeout checks that a mutant that became Timeout in the tests of its own
// package is not run in later test sources (detection settles the verdict).
func TestRunCrossPackageOwnTimeout(t *testing.T) {
	parallelRun(t)
	module := maps.Clone(crossModule)
	module["b/b_test.go"] = "package b\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) {\n\tif !Pos(1) {\n\t\tt.Fatal(\"Pos\")\n\t}\n}\n"
	world := crossWorld()
	// b's own TestPos does not terminate with Pos >→<. a.TestSign kills it.
	world["example.com/cross/b"] = []*fakeTest{{name: "TestPos", covers: []string{"Pos"}, hang: []string{"Pos >→<"}, survive: []string{"Pos >→>=", "Pos >→!="}}}
	c := newFakeEnv(t, module, world)
	c.f.list = memoList(realToolchain{}.listDeps)
	rep, _ := c.runConfig(c.crossConfig(true, "./b", "./a", "./e2e"))
	for _, r := range rep.Results {
		if crossKey(r) == "b/Pos:>→<" && (r.Status != Timeout || r.KilledBy != "") {
			t.Errorf("b/Pos:>→<: %s(%s), want Timeout", r.Status, r.KilledBy)
		}
	}
	for _, run := range c.f.runs {
		if run.name == "Pos 3:>→<" && run.src != "example.com/cross/b" {
			t.Errorf("b/Pos:>→< を %s のテストでも実行しました", run.src)
		}
	}
}

// TestRunCrossPackageCanceled checks that, when Run is canceled during the run of another package's
// test source with no mutant active, it stops with an error, without mistaking this for a test
// failure and dropping the test source, and without saving results made that way.
func TestRunCrossPackageCanceled(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// e2e is a test source whose tests are run alone, so it has no baseline run of all tests;
	// cancel when the recording is launched.
	stop := func(pkg string) {
		if pkg == "example.com/cross/e2e" {
			cancel()
		}
	}
	c.f.onBaseline, c.f.onRecord = stop, stop
	cfg := c.config("./...")
	cfg.Mutators, cfg.CrossPackage = nil, true
	if _, err := Run(ctx, cfg); err == nil {
		t.Fatal("取り消したのにエラーになりません")
	}
	// Nothing was saved, so the next run evaluates everything again and also uses e2e.
	c.f.onBaseline, c.f.onRecord = nil, nil
	c.f.takeRuns()
	rep, _ := c.runConfig(cfg)
	checkCross(t, "取り消しのあと", rep, crossAll)
	if rep.Reused != 0 || len(rep.Warnings) != 0 {
		t.Errorf("取り消しのあと: 使い回し %d 個、警告 %q", rep.Reused, rep.Warnings)
	}
}

// TestRunCrossPackageLongCoverPkg checks that, when the linked packages joined with commas exceed
// the limit for -coverpkg, the patterns used for loading are passed instead and the verdicts do not
// change (the Windows command line is limited to 32767 characters).
func TestRunCrossPackageLongCoverPkg(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	cfg := c.crossConfig(true, "./...")
	cfg.coverPkgLimit = len("example.com/cross/a") // one package fits, two or more joined do not
	rep, _ := c.runConfig(cfg)
	checkCross(t, "./...", rep, crossAll)
	expectRuns(t, "./...", rep, 2, 2, 10)
	// a links a and b, so it gets the patterns; e2e links only b, so that is passed as is.
	want := map[string][]string{"example.com/cross/a": {"./..."}, "example.com/cross/e2e": {"example.com/cross/b"}}
	got := map[string][]string{}
	for bin, links := range c.f.covLinks {
		got[c.f.covPkgs[bin]] = links
	}
	if !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("-coverpkg = %q, want %q", got, want)
	}
}

// TestRunCrossPackageBrokenCover checks that, when the coverage build or listing the tests fails
// for a test source used only to evaluate other packages (e2e), Run emits a warning, drops the test
// source and continues, the same as when it fails with no mutant active. Entries made without it
// are not used in stage 1, and once it is fixed, e2e is used to evaluate again. If the test source
// of a mutant's own package fails, Run stops as before, and a cancellation is not mistaken for a
// failure.
func TestRunCrossPackageBrokenCover(t *testing.T) {
	parallelRun(t)
	for _, stage := range []string{"build", "list"} {
		t.Run(stage, func(t *testing.T) {
			c := newCrossEnv(t)
			c.f.coverFail = map[string]string{"example.com/cross/e2e": stage}
			cfg := c.config("./...")
			cfg.Mutators, cfg.CrossPackage = nil, true
			wantWarn := coverFailureWarning("example.com/cross/e2e", map[string]string{"build": "カバレッジ用のビルド", "list": "テストの一覧の取得"}[stage])
			for _, step := range []string{"1 回目", "2 回目"} {
				c.f.takeRuns()
				rep, _ := c.runConfig(cfg)
				checkCross(t, step, rep, withoutE2E())
				if !slices.Equal(rep.Warnings, []string{wantWarn}) {
					t.Errorf("%s: 警告 = %q, want %q", step, rep.Warnings, wantWarn)
				}
				for _, r := range rep.Results {
					if crossKey(r) == "b/Pos:>→>=" && strings.Join(r.Tests, ",") != "example.com/cross/a.TestSign" {
						t.Errorf("%s: >→>=: 判定に使ったテスト = %q", step, r.Tests)
					}
				}
				// Entries made without e2e are not used in stage 1, so b goes to stage 2 in the
				// second run as well and tries the coverage of e2e again.
				if !slices.Contains(c.f.coverBuilds, "example.com/cross/e2e") {
					t.Errorf("%s: e2e のカバレッジ用のビルドを試していません(%q)", step, c.f.coverBuilds)
				}
			}
			// Once fixed, e2e is used to evaluate again.
			c.f.coverFail = nil
			rep, _ := c.runConfig(cfg)
			checkCross(t, "直った", rep, crossAll)
			if len(rep.Warnings) != 0 {
				t.Errorf("直った: 警告 = %q", rep.Warnings)
			}
		})
	}

	// Not being able to start go or a test binary is not a failure of the test source, so stop with
	// an error instead of dropping it and continuing (continuing would save results with more
	// NoCoverage).
	for _, stage := range []string{"build-start", "list-start"} {
		t.Run(stage, func(t *testing.T) {
			c := newCrossEnv(t)
			c.f.coverFail = map[string]string{"example.com/cross/e2e": stage}
			cfg := c.config("./...")
			cfg.Mutators, cfg.CrossPackage = nil, true
			if _, err := Run(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "起動できません") {
				t.Fatalf("e2e を起動できないときのエラー = %v", err)
			}
			// Nothing was saved, so once e2e can be started, it is used to evaluate.
			c.f.coverFail = nil
			rep, _ := c.runConfig(cfg)
			checkCross(t, "起動できるようになった", rep, crossAll)
			if rep.Reused != 0 || len(rep.Warnings) != 0 {
				t.Errorf("起動できるようになった: 使い回し %d 個、警告 %q", rep.Reused, rep.Warnings)
			}
		})
	}

	t.Run("自分のパッケージ", func(t *testing.T) {
		c := newCrossEnv(t)
		c.f.coverFail = map[string]string{"example.com/cross/a": "build"}
		if _, err := Run(context.Background(), c.crossConfig(true, "./...")); err == nil || !strings.Contains(err.Error(), "example.com/cross/a") {
			t.Errorf("a のカバレッジ用のビルドが失敗したときのエラー = %v", err)
		}
	})

	t.Run("取り消し", func(t *testing.T) {
		c := newCrossEnv(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		c.f.onCover = func(_ context.Context, pkg string) {
			if pkg == "example.com/cross/e2e" {
				cancel()
			}
		}
		cfg := c.config("./...")
		cfg.Mutators, cfg.CrossPackage = nil, true
		if _, err := Run(ctx, cfg); err == nil {
			t.Fatal("取り消したのにエラーになりません")
		}
		// Nothing was saved, so the next run evaluates everything again and also uses e2e.
		c.f.onCover = nil
		rep, _ := c.runConfig(cfg)
		checkCross(t, "取り消しのあと", rep, crossAll)
		if rep.Reused != 0 || len(rep.Warnings) != 0 {
			t.Errorf("取り消しのあと: 使い回し %d 個、警告 %q", rep.Reused, rep.Warnings)
		}
	})
}

// TestRunCrossPackagePartialBaseline checks that, for a test source used to evaluate other packages
// (e2e), the failure of an unused test (TestOther) with no mutant active does not drop e2e, and
// that only the failure of a used test (TestZero) drops it with a warning as before. e2e is a test
// source whose tests are run alone, so the recording backs up that the tests it uses pass alone,
// and they are not run together with no mutant active. When TestZero fails, both the recording and
// the alone check fail, so the unit is run together; that set of tests is run with no mutant active
// and fails, so e2e is dropped.
func TestRunCrossPackagePartialBaseline(t *testing.T) {
	parallelRun(t)
	world := func(broken string) map[string][]*fakeTest {
		w := crossWorld()
		w["example.com/cross/e2e"] = append(w["example.com/cross/e2e"], &fakeTest{name: "TestOther", covers: []string{"example.com/cross/a.Sign"}})
		for _, ft := range w["example.com/cross/e2e"] {
			ft.baselineBroken = ft.name == broken
		}
		return w
	}
	run := func(broken string) (*Report, *fakeToolchain) {
		t.Helper()
		c := newFakeEnv(t, crossModule, world(broken))
		c.f.list = memoList(realToolchain{}.listDeps)
		rep, _ := c.runConfig(c.crossConfig(true, "./..."))
		return rep, c.f
	}

	// An unused test fails: e2e is not run together with no mutant active (the recording shows that
	// TestZero passes alone), and it detects >→>=.
	rep, f := run("TestOther")
	checkCross(t, "TestOther が落ちる", rep, crossAll)
	if len(rep.Warnings) != 0 {
		t.Errorf("TestOther が落ちる: 警告 = %q", rep.Warnings)
	}
	var e2e []string
	for _, b := range f.baselines {
		if b.pkg == "example.com/cross/e2e" {
			e2e = append(e2e, b.args)
		}
	}
	if len(e2e) != 0 {
		t.Errorf("e2e の変異なしの実行 = %q, want なし", e2e)
	}

	// A used test fails: e2e is dropped as before.
	rep, _ = run("TestZero")
	checkCross(t, "TestZero が落ちる", rep, withoutE2E())
	// TestZero fails both the recording and the alone check, but e2e was dropped, so the warning
	// about running the tests together is not emitted (it would contradict the warning about
	// dropping e2e).
	if want := []string{baselineFailureWarning("example.com/cross/e2e", "TestZero")}; !slices.Equal(rep.Warnings, want) {
		t.Errorf("TestZero が落ちる: 警告 = %q, want %q", rep.Warnings, want)
	}
}

// TestDefaultLimitPartialBaseline checks the default per-launch limits.
//
//   - A launch that runs one test alone (testLimit) gets 3 times the measured time of that test (or
//     the time in which it passed in the switch binary with no mutant active, if longer) plus 5
//     seconds, regardless of the test source and of the run of all tests.
//   - A launch that runs all tests together in another test source (not the test source of the
//     package of the mutants being evaluated) (togetherLimit) gets 3 × max(S, T) + 5 seconds, from
//     the longer of S, the sum of the measured times of all tests, and T, the time of the baseline
//     run of all tests. It does not depend on the parallelism. The run of all tests has always
//     passed before a launch that runs them together, so T is always available (without T, only S
//     is used). The formula for the own test source (P × T) is not applied, so that the limit is
//     not shorter than the current 3 × S + 5 seconds.
//   - A launch that runs all tests together in the own test source gets 3 × min(P × T, max(T, S)) +
//     5 seconds (T is the time of the baseline run of all tests).
func TestDefaultLimitPartialBaseline(t *testing.T) {
	s := &testSource{cov: &coverage.Map{Tests: []string{"TestA", "TestB", "TestC"},
		Durations: map[string]time.Duration{"TestA": time.Second, "TestB": 2 * time.Second, "TestC": 4 * time.Second}}}
	for _, own := range []bool{false, true} {
		if got, want := testLimit(s, "TestB", own), 3*2*time.Second+5*time.Second; got != want {
			t.Errorf("単独の起動(own %v): 上限 = %v, want %v(TestB の 2 秒の 3 倍に 5 秒)", own, got, want)
		}
	}
	if got, want := togetherLimit(s, false, 2), 3*7*time.Second+5*time.Second; got != want {
		t.Errorf("全テストの実行なし: 上限 = %v, want %v(合計 7 秒の 3 倍に 5 秒)", got, want)
	}
	s.took, s.baselined = 3*time.Second, true
	for _, p := range []int{1, 2, 6} {
		if got, want := togetherLimit(s, false, p), 3*7*time.Second+5*time.Second; got != want {
			t.Errorf("ほかのテスト元、T < S、並列 %d: 上限 = %v, want %v(並列によらず S。P × T では縮めない)", p, got, want)
		}
	}
	for _, own := range []bool{false, true} {
		// Even if T (3 seconds) is available in the own test source, the measured time of 2 seconds
		// is not lowered (T caps only the time in the switch binary).
		if got, want := testLimit(s, "TestB", own), 3*2*time.Second+5*time.Second; got != want {
			t.Errorf("単独の起動、全テストの実行あり(own %v): 上限 = %v, want %v", own, got, want)
		}
	}
	for _, tc := range []struct {
		parallel int
		want     time.Duration
	}{
		{0, 3*3*time.Second + 5*time.Second}, // no parallelism counts as 1 (T)
		{1, 3*3*time.Second + 5*time.Second}, // P × T = 3 seconds
		{2, 3*6*time.Second + 5*time.Second}, // P × T = 6 seconds
		{6, 3*7*time.Second + 5*time.Second}, // P × T = 18 seconds is capped at max(T, S) = 7 seconds
	} {
		if got := togetherLimit(s, true, tc.parallel); got != tc.want {
			t.Errorf("自分のテスト元、並列 %d: 上限 = %v, want %v", tc.parallel, got, tc.want)
		}
	}
	// When T is longer than S, P × T is reduced no further than to T (the limit is not shorter than
	// 3T+5).
	s.took = 10 * time.Second
	if got, want := togetherLimit(s, true, 2), 3*10*time.Second+5*time.Second; got != want {
		t.Errorf("自分のテスト元、T > S: 上限 = %v, want %v(T の 3 倍に 5 秒)", got, want)
	}
	// For another test source too, T is used if it is longer than S (so that the launch that runs
	// all tests together with no mutant active does not time out even if they take more than 3
	// times S in the switch binary).
	for _, p := range []int{1, 2, 6} {
		if got, want := togetherLimit(s, false, p), 3*10*time.Second+5*time.Second; got != want {
			t.Errorf("ほかのテスト元、T > S、並列 %d: 上限 = %v, want %v(T の 3 倍に 5 秒)", p, got, want)
		}
	}
}

// scopeModule is crossModule with a test of b's own, TestPos, which covers Pos. TestPos misses Pos
// >→>= (a.TestSign misses it too, and e2e.TestZero detects it). Unused is not covered by the tests
// of b; a.TestSign covers and detects it (a convention of the fake world).
func scopeModule() (map[string]string, map[string][]*fakeTest) {
	module := maps.Clone(crossModule)
	module["b/b_test.go"] = "package b\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) {\n\tif !Pos(1) {\n\t\tt.Fatal(\"Pos\")\n\t}\n}\n"
	world := crossWorld()
	world["example.com/cross/b"] = []*fakeTest{{name: "TestPos", covers: []string{"Pos"}, survive: []string{"Pos >→>="}}}
	world["example.com/cross/a"][0].covers = append(world["example.com/cross/a"][0].covers, "example.com/cross/b.Unused")
	return module, world
}

// TestRunCrossPackageScope checks the two modes of --cross-package. In full mode (the default),
// mutants that survive the tests of their own package are also evaluated with the other test
// sources. In fast mode (Config.CrossUncovered, --cross-package=uncovered), mutants covered by the
// tests of their own package are evaluated only with those tests (even if they survive, they are
// not run in other test sources), and the coverage of the other test sources is not measured for
// them either. After switching modes, the results of the previous mode are not silently used (stage
// 1 separates the modes, and stage 2 rechecks with the set of tests used for the verdict).
func TestRunCrossPackageScope(t *testing.T) {
	parallelRun(t)
	module, world := scopeModule()
	c := newFakeEnv(t, module, world)
	c.f.list = memoList(realToolchain{}.listDeps)
	run := func(all bool) *Report {
		t.Helper()
		cfg := c.config("./b", "./a", "./e2e")
		// Full mode is the default (without CrossUncovered).
		cfg.Mutators, cfg.CrossPackage, cfg.CrossUncovered = nil, true, !all
		c.f.takeRuns()
		rep, _ := c.runConfig(cfg)
		return rep
	}
	ownWant := map[string]crossWant{
		"b/Pos:>→<": {Killed, "TestPos"}, "b/Pos:>→<=": {Killed, "TestPos"}, "b/Pos:>→==": {Killed, "TestPos"},
		"b/Pos:>→!=": {Killed, "TestPos"}, "b/Pos:return→ゼロ値": {Killed, "TestPos"},
		"b/Unused:+→-": {Killed, "a.TestSign"}, "b/Unused:return→ゼロ値": {Killed, "a.TestSign"},
		"a/Sign:条件→true": {Killed, "TestSign"}, "a/Sign:条件→false": {Killed, "TestSign"}, "a/Sign:return→ゼロ値": {Killed, "TestSign"},
	}
	fast := maps.Clone(ownWant)
	fast["b/Pos:>→>="] = crossWant{Survived, ""}
	all := maps.Clone(ownWant)
	all["b/Pos:>→>="] = crossWant{Killed, "e2e.TestZero"}
	ranElsewhere := func() []string {
		var out []string
		for _, r := range c.f.runs {
			if strings.HasPrefix(r.name, "Pos ") && r.src != "example.com/cross/b" {
				out = append(out, r.src)
			}
		}
		return out
	}

	// In fast mode, when the own tests cover everything (with ROR only, which leaves only the
	// mutants of Pos), the coverage of the other test sources is not measured (e2e is used only to
	// evaluate b). The cache is not used.
	cfg := c.crossConfig(true, "./b", "./e2e")
	cfg.Mutators, cfg.CrossUncovered = []string{"ROR"}, true
	c.f.takeRuns()
	c.runConfig(cfg)
	if slices.Contains(c.f.coverBuilds, "example.com/cross/e2e") {
		t.Errorf("速い範囲(ROR だけ): e2e のカバレッジを測った(%q)", c.f.coverBuilds)
	}

	// Fast mode: >→>= is evaluated only with TestPos and is Survived. The mutants of Pos, which the
	// own tests cover, are not run in other test sources. Unused, which the own tests do not cover,
	// is evaluated with the tests of a.
	rep := run(false)
	checkCross(t, "速い範囲", rep, fast)
	if got := ranElsewhere(); len(got) != 0 {
		t.Errorf("速い範囲: b のミュータントを %q で実行した", got)
	}
	for _, r := range rep.Results {
		if crossKey(r) == "b/Pos:>→>=" && strings.Join(r.Tests, ",") != "TestPos" {
			t.Errorf("速い範囲: >→>= の判定に使ったテスト = %q, want TestPos だけ", r.Tests)
		}
	}

	// Switch to full mode: >→>= is evaluated again with a and e2e, and e2e detects it (the Survived
	// of fast mode is not reused).
	rep = run(true)
	checkCross(t, "全部の範囲", rep, all)
	if got := ranElsewhere(); !slices.Equal(got, []string{"example.com/cross/a", "example.com/cross/e2e"}) {
		t.Errorf("全部の範囲: b のミュータントをほかで実行したテスト元 = %q", got)
	}

	// Back to fast mode: the Killed detected by e2e is not reused; >→>= is evaluated again with
	// TestPos only and is Survived.
	rep = run(false)
	checkCross(t, "速い範囲に戻す", rep, fast)
	if got := c.f.takeRuns(); !slices.Equal(got, []string{"Pos 3:>→>="}) {
		t.Errorf("速い範囲に戻す: 実行したミュータント = %q, want >→>= だけ", got)
	}
}

// orderModule is a module where b and c have no tests and are covered by the tests of e2e, a
// package with only test files.
var orderModule = map[string]string{
	"go.mod": "module example.com/order\n\ngo 1.22\n",
	"b/b.go": "package b\n\nfunc Pos(x int) bool { return x > 0 }\n",
	"c/c.go": "package c\n\nfunc Neg(x int) bool { return x < 0 }\n",
	"e2e/e2e_test.go": "package e2e\n\nimport (\n\t\"testing\"\n\n\t\"example.com/order/b\"\n\t\"example.com/order/c\"\n)\n\n" +
		"func TestSetup(t *testing.T) { b.Pos(1); c.Neg(1) }\n\nfunc TestUse(t *testing.T) { c.Neg(1) }\n\nfunc TestOther(t *testing.T) {}\n",
}

// TestRunCrossPackageOrderAcrossBatches checks that, even if the tests of another test source
// depend on their order, the order dependency causes no failures, because mutants are evaluated
// with each test run alone. TestUse in e2e fails if it runs after TestSetup (both pass alone). With
// the earlier design (running them together), TestUse failed in the batch of c regardless of the
// mutation, so a warning was emitted and e2e was not used to evaluate c. Now TestUse is run alone,
// and a mutant is Killed only if the mutation makes it fail (TestUse detects every mutation of c).
func TestRunCrossPackageOrderAcrossBatches(t *testing.T) {
	parallelRun(t)
	world := map[string][]*fakeTest{
		"example.com/order/e2e": {
			{name: "TestSetup", covers: []string{"example.com/order/b.Pos", "example.com/order/c.Neg"}, weak: true},
			{name: "TestUse", covers: []string{"example.com/order/c.Neg"}, after: "TestSetup"},
			{name: "TestOther"},
		},
	}
	c := newFakeEnv(t, orderModule, world)
	c.f.list = memoList(realToolchain{}.listDeps)
	rep, _ := c.runConfig(c.crossConfig(true, "./..."))
	for _, r := range rep.Results {
		switch {
		case r.PkgPath == "example.com/order/c" && (r.Status != Killed || r.KilledBy != "example.com/order/e2e.TestUse"):
			t.Errorf("c のミュータント %s: %s(%s), want Killed(example.com/order/e2e.TestUse。単独で実行して変異で落ちる)", crossKey(r), r.Status, r.KilledBy)
		case r.PkgPath == "example.com/order/b" && r.Status != Survived:
			t.Errorf("b のミュータント %s: %s, want Survived(TestSetup は単独で通り、何も検出しない)", crossKey(r), r.Status)
		}
	}
	if len(rep.Warnings) != 0 {
		t.Errorf("警告 = %q, want なし(一緒に実行しない)", rep.Warnings)
	}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	for _, run := range c.f.runs {
		if strings.Contains(run.tests, ",") || run.tests == "*" {
			t.Errorf("%s をテスト %q と一緒に実行しました(1 本ずつのはず)", run.name, run.tests)
		}
	}
}

// TestRunCrossPackageOrderCacheMatchesNoCache checks that, even with a test source whose tests
// depend on their order, the verdicts with the cache are the same as with --no-cache. TestOrder in
// e2e fails if it runs after TestUnused. The first run uses ROR only (only the mutants of Pos, and
// the batch uses only TestZero), and the second run evaluates everything without changing any file.
// The verdict of a mutant must not depend on which mutants are evaluated with it (the mutants of
// Pos are evaluated with TestZero, and those of Unused with TestOrder and TestUnused, each run
// alone; in the earlier design, the tests failed when run together for the mutants of Unused, so a
// warning was emitted and e2e was not used).
func TestRunCrossPackageOrderCacheMatchesNoCache(t *testing.T) {
	parallelRun(t)
	world := func() map[string][]*fakeTest {
		w := crossWorld()
		delete(w, "example.com/cross/a")
		w["example.com/cross/e2e"] = append(w["example.com/cross/e2e"],
			&fakeTest{name: "TestUnused", covers: []string{"example.com/cross/b.Unused"}},
			&fakeTest{name: "TestOrder", covers: []string{"example.com/cross/b.Unused"}, after: "TestUnused"})
		return w
	}
	statuses := func(rep *Report) map[string]string {
		out := map[string]string{}
		for _, r := range rep.Results {
			out[crossKey(r)] = r.Status.String() + " " + r.KilledBy
		}
		return out
	}
	c := newFakeEnv(t, crossModule, world())
	c.f.list = memoList(realToolchain{}.listDeps)
	cfg := c.config("./b", "./e2e") // ROR only
	cfg.CrossPackage = true
	c.runConfig(cfg)
	cfg.Mutators = nil
	cached, _ := c.runConfig(cfg)

	c2 := newFakeEnv(t, crossModule, world())
	c2.f.list = memoList(realToolchain{}.listDeps)
	fresh, _ := c2.runConfig(c2.crossConfig(true, "./b", "./e2e"))

	if got, want := statuses(cached), statuses(fresh); !maps.Equal(got, want) {
		t.Errorf("キャッシュあり = %v\n--no-cache = %v", got, want)
	}
	for _, r := range fresh.Results {
		if strings.HasPrefix(crossKey(r), "b/Pos:") && r.Status != Killed {
			t.Errorf("%s: %s, want Killed(TestZero だけなら変異なしで通る)", crossKey(r), r.Status)
		}
		if strings.HasPrefix(crossKey(r), "b/Unused:") && r.Status != Killed {
			t.Errorf("%s: %s, want Killed(TestUnused と TestOrder は単独なら通り、変異で落ちる)", crossKey(r), r.Status)
		}
	}
	for _, rep := range []*Report{cached, fresh} {
		if len(rep.Warnings) != 0 {
			t.Errorf("警告 = %q, want なし(一緒に実行しない)", rep.Warnings)
		}
	}
}
