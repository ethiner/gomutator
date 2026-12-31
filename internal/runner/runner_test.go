package runner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/instrument"
	"github.com/ethiner/gomutator/internal/proctree/proctreetest"
)

// key formats a mutant as "line:original operator→replacement".
func key(r MutantResult) string {
	return fmt.Sprintf("%d:%s→%s", r.Pos.Line, r.Original, r.Replacement)
}

// snapshot returns the names and content hashes of the files under dir.
func snapshot(t *testing.T, dir string) map[string][32]byte {
	t.Helper()
	m := map[string][32]byte{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		m[path] = sha256.Sum256(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestRunSample checks that running on testdata/sample gives the results in the table of
// testdata/sample/README.md.
func TestRunSample(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	parallelRun(t)
	dir, err := filepath.Abs(filepath.Join("..", "..", "testdata", "sample"))
	if err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, dir)

	cfg := Config{Parallel: testParallel, Mutators: rorOnly, Dir: dir, CacheDir: t.TempDir(), ToolVersion: "test"}
	rep, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Builds != 1 || rep.CoverBuilds != 1 {
		t.Errorf("got %d builds and %d coverage builds, want 1 of each (there is one package)", rep.Builds, rep.CoverBuilds)
	}
	// Even when the cache environment and the hashes come from the real go env and go list, nothing
	// runs if nothing changed.
	again, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if again.Builds != 0 || again.CoverBuilds != 0 || again.TestRuns != 0 || again.Reused != len(rep.Results) {
		t.Errorf("second run: %d builds, %d coverage builds, %d test runs, %d reused; want 0, 0, 0, %d",
			again.Builds, again.CoverBuilds, again.TestRuns, again.Reused, len(rep.Results))
	}
	if len(rep.Results) != 20 {
		t.Errorf("got %d mutants, want 20 (4 comparisons × 5 replacements)", len(rep.Results))
	}
	// Each mutant is evaluated only with the tests that cover its function.
	testsByLine := map[int]string{8: "TestClamp", 11: "TestClamp", 19: "TestIsAdult", 24: "TestDiscount"}
	for _, r := range rep.Results {
		if got := strings.Join(r.Tests, ","); r.AllTests || got != testsByLine[r.Pos.Line] {
			t.Errorf("%s: tests run = %q (all tests = %v), want %q", key(r), got, r.AllTests, testsByLine[r.Pos.Line])
		}
	}
	// The mutations listed in the README table.
	want := map[string]Status{
		"8:<→<=":   Survived, // x < lo in Clamp (equivalent)
		"11:>→>=":  Survived, // x > hi in Clamp (equivalent)
		"19:>=→>":  Survived, // age >= 18 in IsAdult (gap in the tests)
		"24:>=→>":  Killed,   // total >= 10000 in Discount
		"24:>=→<=": Killed,
	}
	seen := map[string]bool{}
	for _, r := range rep.Results {
		k := key(r)
		seen[k] = true
		w, ok := want[k]
		if !ok {
			w = Killed // every mutation not in the table must be Killed
		}
		if r.Status != w {
			t.Errorf("%s: %s, want %s", k, r.Status, w)
		}
	}
	for k := range want {
		if !seen[k] {
			t.Errorf("mutant %s is missing", k)
		}
	}

	after := snapshot(t, dir)
	if len(before) != len(after) {
		t.Errorf("the number of files changed: %d -> %d", len(before), len(after))
	}
	for path, h := range before {
		if after[path] != h {
			t.Errorf("%s was modified or removed", path)
		}
	}
}

// TestRunTricky checks that the build succeeds, and that the verdicts and the choice of tests to
// run are correct, for a module that contains nested comparisons, package variable initialization,
// methods, strings, loop conditions, a function covered by no test, switch cases, and a package
// without test files. Which positions coverage measures (it does not measure package variable
// initialization or case expressions) is a fact about the real go command, so this test does not
// use a fake toolchain. The Timeout of a mutation that never finishes is checked by
// TestRunLoopsAndAssign (it waits until the limit, so there is none here).
func TestRunTricky(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	parallelRun(t)
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/tricky\n\ngo 1.22\n",
		"a.go": `package tricky

type Name string

type Box struct{ N int }

// Big uses a comparison in a package variable initializer.
var Big = limit > 100

var limit = 1000

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Nested is a nested comparison.
func Nested(a, b, c int) bool { return b2i(a < b) < c }

func (x Box) Less(y Box) bool { return x.N < y.N }

func Before(a, b Name) bool { return a < b }

// Steps never finishes for an odd n if i < n becomes i != n (the test calls it with an even n).
func Steps(n int) int {
	k := 0
	for i := 0; i < n; i += 2 {
		k++
	}
	return k
}

// Unused is not called by any test.
func Unused(a, b int) bool { return a < b }

// Sign uses a comparison in a switch case.
func Sign(x int) int {
	switch {
	case x < 0:
		return -1
	}
	return 1
}
`,
		"a_test.go": `package tricky

import "testing"

func TestAll(t *testing.T) {
	if !Big {
		t.Error("Big")
	}
	if !Nested(1, 2, 2) || Nested(2, 1, 0) {
		t.Error("Nested")
	}
	if !(Box{1}).Less(Box{2}) || (Box{2}).Less(Box{2}) {
		t.Error("Less")
	}
	if !Before("a", "b") || Before("b", "a") {
		t.Error("Before")
	}
}

func TestSteps(t *testing.T) {
	if Steps(6) != 3 {
		t.Error("Steps")
	}
}

func TestSign(t *testing.T) {
	if Sign(-1) != -1 || Sign(1) != 1 {
		t.Error("Sign")
	}
}

func TestNothing(t *testing.T) {}

func BenchmarkSteps(b *testing.B) {
	for range b.N {
		Steps(6)
	}
}
`,
		"notest/n.go": "package notest\n\nfunc Less(a, b int) bool { return a < b }\n",
	}
	for name, src := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := Run(context.Background(), Config{Parallel: testParallel, Mutators: rorOnly, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	// notest has no test files, so it is not built.
	if rep.Builds != 1 || rep.CoverBuilds != 1 {
		t.Errorf("got %d builds and %d coverage builds, want 1 of each", rep.Builds, rep.CoverBuilds)
	}
	// tricky has 8 comparisons (Big, 2 in Nested, Less, Before, Steps, Unused, Sign), and notest
	// has 1.
	if len(rep.Results) != 45 {
		t.Errorf("got %d mutants, want 45", len(rep.Results))
	}
	// NoCoverage is the 5 mutants of Unused and the 5 of notest; the others run.
	if n := rep.Count(NoCoverage); n != 10 {
		t.Errorf("NoCoverage = %d, want 10", n)
	}
	// Tests are selected by infection, so a Survived mutant whose value changes in no test does not
	// run slow tests (35 runs with the earlier method).
	expectUninfected(t, rep, 35)

	type want struct {
		status Status
		tests  string // tests that ran; "*" means all tests
	}
	got := map[string]want{}
	for _, r := range rep.Results {
		k := key(r)
		if strings.HasSuffix(filepath.ToSlash(r.File), "notest/n.go") {
			k = "notest:" + k
		}
		tests := strings.Join(r.Tests, ",")
		if r.AllTests {
			tests = "*"
		}
		got[k] = want{r.Status, tests}
	}
	checks := map[string]want{
		"29:<→!=":       {Survived, "TestSteps"}, // Steps: same result because n is even
		"29:<→<=":       {Killed, "TestSteps"},
		"29:<→>":        {Killed, "TestSteps"},
		"8:>→<":         {Killed, "*"}, // Big: coverage does not measure package variable initialization
		"24:<→>=":       {Killed, "TestAll"},
		"22:<→<=":       {Killed, "TestAll"}, // Less
		"36:<→<=":       {NoCoverage, ""},    // Unused
		"41:<→>=":       {Killed, "*"},       // Sign: coverage does not measure case expressions
		"notest:3:<→>=": {NoCoverage, ""},
	}
	for k, w := range checks {
		if g, ok := got[k]; !ok || g != w {
			t.Errorf("%s: %+v (ok=%v), want %+v", k, g, ok, w)
		}
	}
}

// writeModule writes files to dir. Names are separated by /.
func writeModule(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, src := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestHelperProcess is launched as a child process by the execTest tests.
func TestHelperProcess(t *testing.T) {
	// If proctreetest.Env is set, start a grandchild before going on.
	proctreetest.Act()
	switch os.Getenv("GOMUTATOR_HELPER") {
	case "":
		t.Skip("only runs when launched as a child process")
	case "sleep":
		time.Sleep(time.Minute)
	case "fail":
		t.Fatal("failing on purpose")
	case "pass":
	case "hits":
		os.Exit(instrument.ExitHitLimit)
	}
}

func TestExecTest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		mode       string
		timeout    time.Duration
		hitLimited bool
		want       Status
		wantKiller string
	}{
		{"pass", time.Minute, true, Survived, ""},
		{"fail", time.Minute, true, Killed, "TestHelperProcess"},
		{"sleep", 500 * time.Millisecond, true, Timeout, ""},
		{"hits", time.Minute, true, Timeout, ""},
		{"hits", time.Minute, false, Killed, ""}, // the exit code is the test's own
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s/%v", tt.mode, tt.hitLimited), func(t *testing.T) {
			t.Parallel()
			env := append(os.Environ(), "GOMUTATOR_HELPER="+tt.mode)
			start := time.Now()
			got, err := execTest(context.Background(), os.Args[0], t.TempDir(), []string{"-test.run=^TestHelperProcess$"}, env, tt.timeout, tt.hitLimited)
			if err != nil {
				t.Fatal(err)
			}
			if got.status != tt.want || got.failed != tt.wantKiller {
				t.Errorf("verdict = %s(%q), want %s(%q)", got.status, got.failed, tt.want, tt.wantKiller)
			}
			if got.hitLimit != (tt.mode == "hits" && tt.hitLimited) {
				t.Errorf("hitLimit = %v", got.hitLimit)
			}
			if got.took <= 0 || tt.mode == "sleep" && (got.took < tt.timeout || got.cpu > tt.timeout/2) {
				t.Errorf("took %v, CPU time %v (limit %v)", got.took, got.cpu, tt.timeout)
			}
			if d := time.Since(start); d > 30*time.Second {
				t.Errorf("took %v; the process may not have been killed on timeout", d)
			}
		})
	}
}

// TestExecTestStopsGrandchild checks that a grandchild started by a test (one that never finishes
// and holds the output pipe) is not left behind, whether the test passes or is killed. The kill is
// done by canceling ctx once the grandchild has appeared (the same cmd.Cancel path as a timeout).
// No fixed time is involved, so even if launching is slow under heavy load, the test is never
// killed before the grandchild appears.
func TestExecTestStopsGrandchild(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"pass", "sleep"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			pidFile := filepath.Join(t.TempDir(), "pid")
			env := append(os.Environ(), "GOMUTATOR_HELPER="+mode)
			env = append(env, proctreetest.Env(pidFile)...)
			g := proctreetest.Watch(t, pidFile)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "sleep" {
				go func() {
					<-g.Ready()
					cancel()
				}()
			}
			start := time.Now()
			got, err := execTest(ctx, os.Args[0], t.TempDir(), []string{"-test.run=^TestHelperProcess$"}, env, 2*time.Minute, false)
			switch {
			case mode == "pass" && (err != nil || got.status != Survived):
				t.Errorf("verdict = %s, err = %v, want Survived", got.status, err)
			case mode == "sleep" && !errors.Is(err, context.Canceled):
				t.Errorf("err = %v, want context.Canceled", err)
			}
			if d := time.Since(start); d > time.Minute {
				t.Errorf("took %v; waiting for the output without killing the grandchild", d)
			}
			if !g.Gone(t, 5*time.Second) {
				t.Errorf("the grandchild (PID %d) is still running", g.PID())
			}
		})
	}
}

func TestEnviron(t *testing.T) {
	others := []string{instrument.EnvRecord, instrument.EnvMapOrder, instrument.EnvHitLimit, instrument.EnvHitTime, cache.EnvDir, cache.EnvTTL, cache.EnvMax}
	for _, name := range others {
		t.Setenv(name, "outer")
	}
	t.Setenv(instrument.EnvActive, "7")
	has := func(env []string, kv string) bool {
		for _, e := range env {
			if strings.EqualFold(e, kv) {
				return true
			}
		}
		return false
	}
	if env := environ(-1); has(env, instrument.EnvActive+"=7") {
		t.Errorf("the parent's %s is still set", instrument.EnvActive)
	}
	env := environ(3)
	if !has(env, instrument.EnvActive+"=3") || has(env, instrument.EnvActive+"=7") {
		t.Errorf("want only %s=3 to be set", instrument.EnvActive)
	}
	for _, name := range others {
		if has(env, name+"=outer") {
			t.Errorf("the parent's %s is still set", name)
		}
	}
}

func TestFailWatcher(t *testing.T) {
	w := &failWatcher{}
	// It works even if a write is split in the middle of a line. Subtests are in indented lines. The first of
	// each kind counts, whichever kind comes first.
	for _, chunk := range []string{"=== RUN TestA\n    --- FAIL: TestA/sub (0.0", "0s)\n--- FA", "IL: TestA (0.00s)\r\n--- FAIL: TestB (0.00s)\n    --- FAIL: TestB/sub (0.00s)\n"} {
		w.Write([]byte(chunk))
	}
	if first, sub := w.names(); first != "TestA" || sub != "TestA/sub" {
		t.Errorf("names = %q, %q; want TestA, TestA/sub", first, sub)
	}
	for _, tt := range []struct{ out, first, sub string }{
		{"ok\n", "", ""},
		{"--- FAIL: TestA (0.00s)\n    a_test.go:3: x\n", "TestA", ""},
		{"--- FAIL: TestA (0.00s)\n    --- PASS: TestA/x (0.00s)\n    --- FAIL: TestA/y#01 (0.00s)\r\n        --- FAIL: TestA/y#01/z (0.00s)\n", "TestA", "TestA/y#01"},
		{"--- FAIL: TestA (0.00s)\n    --- FAIL: TestA (0.00s)\n", "TestA", ""},                                              // logged by the test, not a subtest
		{"--- FAIL: TestA (0.00s)\n" + strings.Repeat("x", 1<<20) + "\n    --- FAIL: TestA/x (0.00s)\n", "TestA", "TestA/x"}, // a long line in between
		{"    --- FAIL: TestA/x (0.00s)", "", ""}, // no complete line
	} {
		w := &failWatcher{}
		for chunk := range slices.Chunk([]byte(tt.out), 1000) {
			w.Write(chunk)
		}
		if first, sub := w.names(); first != tt.first || sub != tt.sub {
			t.Errorf("%.80q: names = %q, %q; want %q, %q", tt.out, first, sub, tt.first, tt.sub)
		}
	}
}

// TestDefaultParallel checks that the default parallelism is the number of CPUs, never above
// MaxDefaultParallel and never below 1. With 0, not a single test binary could be launched.
func TestDefaultParallel(t *testing.T) {
	for _, tt := range []struct{ numCPU, want int }{
		{0, 1}, {1, 1}, {2, 2}, {4, 4}, {6, 6}, {7, 6}, {12, 6}, {128, 6},
	} {
		if got := DefaultParallel(tt.numCPU); got != tt.want {
			t.Errorf("DefaultParallel(%d) = %d, want %d", tt.numCPU, got, tt.want)
		}
	}
}
