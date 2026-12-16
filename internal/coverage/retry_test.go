package coverage

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// noRetry is passed to Measure as quiet if no test fails, so that nothing is run again.
func noRetry(t *testing.T) func() {
	return func() { t.Error("Measure waited for quiet although no test failed") }
}

// buildModule creates a small module from files (with / as the path separator), builds the coverage
// binary of package pkgPath, and returns the directory of the module and the path of the binary.
func buildModule(t *testing.T, pkgPath string, files map[string]string) (dir, bin string) {
	t.Helper()
	dir = t.TempDir()
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bin = filepath.Join(t.TempDir(), "m.test")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if err := Build(context.Background(), dir, pkgPath, []string{pkgPath}, bin, os.Environ()); err != nil {
		t.Fatal(err)
	}
	return dir, bin
}

// retryTests holds the tests for checking the retry. TestFlaky1 and TestFlaky2 fail only the first
// time, during the measurement (when the mark file does not exist). The first time they sleep for
// 600ms and fail; in the retry they sleep for 300ms and pass (the limit uses the longer of the
// first time and the time of the retry multiplied by the parallelism; Map.LimitDuration). In the
// retry they also check that nothing else is running at the same time (the running mark does not
// exist) and fail if something is (this checks that retries run one at a time). TestBroken always
// fails, and TestOK always passes.
const retryTests = `package m

import (
	"os"
	"testing"
	"time"
)

func flaky(t *testing.T, mark string) {
	if _, err := os.Stat(mark); err != nil {
		if err := os.WriteFile(mark, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(600 * time.Millisecond)
		t.Fatal("fails only the first time")
	}
	f, err := os.OpenFile("running", os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		t.Fatal("ran at the same time as another retry")
	}
	f.Close()
	defer os.Remove("running")
	time.Sleep(300 * time.Millisecond)
	F(1)
}

func TestFlaky1(t *testing.T) { flaky(t, "flaky1.mark") }

func TestFlaky2(t *testing.T) { flaky(t, "flaky2.mark") }

func TestBroken(t *testing.T) { F(2); t.Fatal("always fails") }

func TestOK(t *testing.T) { F(3) }
`

// TestMeasureRetry checks that tests that fail during measurement are run alone once more, one at a
// time, after the measurement; that those that pass go to Retried instead of Failed, with the
// coverage and time of the retry; and that those that fail again stay in Failed.
func TestMeasureRetry(t *testing.T) {
	if testing.Short() {
		t.Skip("builds with the go command")
	}
	dir, bin := buildModule(t, "example.com/m", map[string]string{
		"go.mod":    "module example.com/m\n\ngo 1.22\n",
		"a.go":      "package m\n\nfunc F(x int) int {\n\tif x == 1 {\n\t\treturn 1\n\t}\n\treturn 0\n}\n",
		"a_test.go": retryTests,
	})
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 4, func() {})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Failed, []string{"TestBroken"}) {
		t.Errorf("Failed = %v, want [TestBroken] (only those that also fail in the retry)", m.Failed)
	}
	if m.Parallel != 4 {
		t.Errorf("Parallel = %d, want 4 (the number of tests run at once during measurement)", m.Parallel)
	}
	if !slices.Equal(m.Retried, []string{"TestFlaky1", "TestFlaky2"}) {
		t.Errorf("Retried = %v, want [TestFlaky1 TestFlaky2] (in the order of the test list)", m.Retried)
	}
	// Line 5 (return 1) is covered by the 2 tests that passed in the retry (the coverage of the
	// retry is used) and not by TestOK. TestBroken fails when all tests run too, so what it covers
	// is unknown, and it counts as covering everything.
	file := filepath.Join(dir, "a.go")
	if tests, known := m.TestsFor("example.com/m", file, 5, 3); !known || !slices.Equal(tests, []string{"TestFlaky1", "TestFlaky2", "TestBroken"}) {
		t.Errorf("a.go:5 = %v, %v; want [TestFlaky1 TestFlaky2 TestBroken], true", tests, known)
	}
	for _, name := range []string{"TestFlaky1", "TestFlaky2"} {
		if d := m.Durations[name]; d < 300e6 {
			t.Errorf("duration of %s = %v, want that of the retry (at least 300ms)", name, d)
		}
		if d := m.RetriedFirst[name]; d < 600e6 {
			t.Errorf("duration of %s in the measurement = %v, want that of the failed run (at least 600ms)", name, d)
		}
		if d, want := m.LimitDuration(name), max(4*m.Durations[name], m.RetriedFirst[name]); d != want {
			t.Errorf("duration of %s used for the limit = %v, want %v (the longer of the failed run and 4 times the retry, where 4 is the parallelism of the measurement)", name, d, want)
		}
	}
}

// TestMeasureRetryTestMain checks that a test that fails because of TestMain (the test itself
// passes, but TestMain exits with a nonzero code after m.Run) also fails in the retry and stays in
// Failed.
func TestMeasureRetryTestMain(t *testing.T) {
	if testing.Short() {
		t.Skip("builds with the go command")
	}
	dir, bin := buildModule(t, "example.com/tm", map[string]string{
		"go.mod": "module example.com/tm\n\ngo 1.22\n",
		"a.go":   "package tm\n\nfunc F() int { return 1 }\n",
		"a_test.go": `package tm

import (
	"os"
	"testing"
)

var leaked bool

func TestMain(m *testing.M) {
	code := m.Run()
	if leaked {
		code = 1
	}
	os.Exit(code)
}

func TestLeak(t *testing.T) { F(); leaked = true }

func TestOK(t *testing.T) { F() }
`,
	})
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 2, func() {})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Failed, []string{"TestLeak"}) || len(m.Retried) != 0 {
		t.Errorf("Failed = %v, Retried = %v; want [TestLeak], []", m.Failed, m.Retried)
	}
}

// TestMeasureRetryTimeout checks that a test whose retry does not finish within the limit
// (retryTimeout) counts as failing in the retry and goes to Failed, and that Measure returns
// without hanging (the test fails the first time, during the measurement, and never finishes in the
// retry).
func TestMeasureRetryTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("builds with the go command")
	}
	old := retryTimeout
	retryTimeout = func(time.Duration) time.Duration { return time.Second }
	t.Cleanup(func() { retryTimeout = old })
	dir, bin := buildModule(t, "example.com/hang", map[string]string{
		"go.mod": "module example.com/hang\n\ngo 1.22\n",
		"a.go":   "package hang\n\nfunc F() int { return 1 }\n",
		"a_test.go": `package hang

import (
	"os"
	"testing"
	"time"
)

func TestHang(t *testing.T) {
	if _, err := os.Stat("hang.mark"); err != nil {
		os.WriteFile("hang.mark", nil, 0o644)
		t.Fatal("fails the first time")
	}
	time.Sleep(time.Hour)
}

func TestOK(t *testing.T) { F() }
`,
	})
	start := time.Now()
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 2, func() {})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Failed, []string{"TestHang"}) || len(m.Retried) != 0 {
		t.Errorf("Failed = %v, Retried = %v; want [TestHang], []", m.Failed, m.Retried)
	}
	if d := time.Since(start); d > time.Minute {
		t.Errorf("Measure took %v (the retry must be stopped at the limit)", d)
	}
}

// TestMeasureRetryAll checks that every test that failed during measurement is retried, also after
// another one has failed its retry (each test that fails alone is handled by itself, so the others
// must not be taken for such tests). TestBroken always fails, and TestFlaky only the first time.
func TestMeasureRetryAll(t *testing.T) {
	if testing.Short() {
		t.Skip("builds with the go command")
	}
	dir, bin := buildModule(t, "example.com/all", map[string]string{
		"go.mod": "module example.com/all\n\ngo 1.22\n",
		"a.go":   "package all\n\nfunc F() int { return 1 }\n",
		"a_test.go": `package all

import (
	"os"
	"testing"
)

func TestBroken(t *testing.T) { F(); t.Fatal("always fails") }

func TestFlaky(t *testing.T) {
	if _, err := os.Stat("flaky.mark"); err != nil {
		os.WriteFile("flaky.mark", nil, 0o644)
		t.Fatal("fails only the first time")
	}
	F()
}
`,
	})
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 2, func() {})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Failed, []string{"TestBroken"}) || !slices.Equal(m.Retried, []string{"TestFlaky"}) {
		t.Errorf("Failed = %v, Retried = %v; want [TestBroken], [TestFlaky]", m.Failed, m.Retried)
	}
}

// dependentModule is a module with a test that depends on another one. TestNeedsSet fails when run
// alone, before it reaches most of what it covers when all tests run. The other tests call the
// functions so that the number of times a function is executed says more or less about TestNeedsSet:
//
//   - Shared is called by TestSet too, and Late only by TestNeedsSet.
//   - Once, OnceLate, and OnceLoop have code that only the first caller executes. TestNeedsSet is the
//     first one, but reaches OnceLate and OnceLoop only after the point where it fails alone.
//     TestOther1 and TestOther2 call them too, except that only TestOther1 calls OnceLoop.
//   - TestNeedsSet calls First only in its first run alone, and Retry only when it is run again.
//   - TestNeedsSet does not call OnlySet and Others. TestSet calls the one, and TestOther1 and
//     TestOther2 the other.
//   - No test calls Unused.
var dependentModule = map[string]string{
	"go.mod": "module example.com/dep\n\ngo 1.22\n",
	"a.go": `package dep

import "sync"

var once, late, loop sync.Once

func Shared(x int) int { return x + 1 }

func Late(x int) int { return x + 2 }

func Once() { once.Do(func() { state++ }) }

func OnceLate() { late.Do(func() { state++ }) }

func OnceLoop() { loop.Do(func() { for range 3 { state++ } }) }

func First(x int) int { return x + 3 }

func Retry(x int) int { return x + 4 }

func OnlySet(x int) int { return x + 5 }

func Others(x int) int { return x + 6 }

func Unused(x int) int { return x + 7 }

var state int
`,
	"a_test.go": `package dep

import (
	"os"
	"testing"
)

var set bool

func TestSet(t *testing.T) { set = true; Shared(1); OnlySet(1) }

func TestNeedsSet(t *testing.T) {
	Once()
	if !set {
		if _, err := os.Stat("again"); err == nil {
			Retry(1)
		} else if err := os.WriteFile("again", nil, 0o644); err != nil {
			t.Fatal(err)
		} else {
			First(1)
		}
		t.Fatal("TestSet has not run before this test")
	}
	Shared(1)
	Late(1)
	OnceLate()
	OnceLoop()
}

func TestOther1(t *testing.T) { Once(); OnceLate(); OnceLoop(); Others(1) }

func TestOther2(t *testing.T) { Once(); OnceLate(); Others(1) }
`,
}

// TestMeasureFailedCoverage checks that the coverage of a test that fails alone is what it covers
// when all tests run together or when it is run alone, the first time or again. If the test may have
// executed code in place of another one (Once, OnceLate, OnceLoop), or if nothing speaks against
// that (OnlySet), it counts as covering the code. Code is only left out if no test runs it (Unused)
// or if the other tests run it just as often as each of them does alone (Others).
func TestMeasureFailedCoverage(t *testing.T) {
	if testing.Short() {
		t.Skip("builds with the go command")
	}
	dir, bin := buildModule(t, "example.com/dep", dependentModule)
	quiet := 0
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 2, func() { quiet++ })
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Failed, []string{"TestNeedsSet"}) {
		t.Fatalf("Failed = %v, want [TestNeedsSet]", m.Failed)
	}
	if quiet != 1 {
		t.Errorf("Measure waited for quiet %d times, want 1", quiet)
	}
	for at, want := range map[string][]string{
		"Shared x +":     {"TestSet", "TestNeedsSet"},
		"Late x +":       {"TestNeedsSet"},
		"Once state":     {"TestNeedsSet", "TestOther1", "TestOther2"},
		"OnceLate state": {"TestNeedsSet", "TestOther1", "TestOther2"},
		"OnceLoop state": {"TestNeedsSet", "TestOther1"},
		"First x +":      {"TestNeedsSet"},
		"Retry x +":      {"TestNeedsSet"},
		"OnlySet x +":    {"TestSet", "TestNeedsSet"},
		"Others x +":     {"TestOther1", "TestOther2"},
		"Unused x +":     nil,
	} {
		if tests, known := covering(m, dir, at); !known || !slices.Equal(tests, want) {
			t.Errorf("%s: %v, known %v; want %v, true", at, tests, known, want)
		}
	}
}

// covering returns the tests in m that cover the position at ("function text") of a.go of
// dependentModule in dir: the first text in the line of the function.
func covering(m *Map, dir, at string) ([]string, bool) {
	fn, text, _ := strings.Cut(at, " ")
	for i, line := range strings.Split(dependentModule["a.go"], "\n") {
		if strings.HasPrefix(line, "func "+fn+"(") {
			return m.TestsFor("example.com/dep", filepath.Join(dir, "a.go"), i+1, strings.Index(line, text)+1)
		}
	}
	return nil, false
}

// TestMeasureFailedCoverageUnknown checks that a test that fails alone counts as covering
// everything if what it covers cannot be told because not all tests pass together, and that a
// cancellation before the retry is an error.
func TestMeasureFailedCoverageUnknown(t *testing.T) {
	if testing.Short() {
		t.Skip("builds with the go command")
	}
	files := maps.Clone(dependentModule)
	files["b_test.go"] = "package dep\n\nimport \"testing\"\n\nfunc TestUnset(t *testing.T) {\n\tif set {\n\t\tt.Fatal(\"TestSet has run before this test\")\n\t}\n}\n"
	dir, bin := buildModule(t, "example.com/dep", files)
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 2, func() {})
	if err != nil {
		t.Fatal(err)
	}
	if tests, known := covering(m, dir, "Unused x +"); !known || !slices.Equal(tests, []string{"TestNeedsSet"}) {
		t.Errorf("Unused: %v, known %v; want [TestNeedsSet], true", tests, known)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := Measure(ctx, bin, dir, t.TempDir(), os.Environ(), 2, cancel); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: error %v, want context.Canceled", err)
	}
}
