package coverage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

// counting returns the function that Measure calls to build the test binary of package pkgPath, in
// the module in dir, in ModeAtomic.
func counting(t *testing.T, dir, pkgPath string) func(context.Context) (string, error) {
	bin := filepath.Join(t.TempDir(), "count.test")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	return func(ctx context.Context) (string, error) {
		return bin, Build(ctx, dir, pkgPath, []string{pkgPath}, ModeAtomic, bin, os.Environ())
	}
}

// noCounting is used in place of counting if no test fails alone, so that nothing needs the binary.
func noCounting(t *testing.T) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		t.Error("Measure built the counting binary although no test fails alone")
		return "", errors.New("not expected")
	}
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
	if err := Build(context.Background(), dir, pkgPath, []string{pkgPath}, ModeSet, bin, os.Environ()); err != nil {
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
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 4, counting(t, dir, "example.com/m"))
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
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 2, counting(t, dir, "example.com/tm"))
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
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 2, counting(t, dir, "example.com/hang"))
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
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 2, counting(t, dir, "example.com/all"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Failed, []string{"TestBroken"}) || !slices.Equal(m.Retried, []string{"TestFlaky"}) {
		t.Errorf("Failed = %v, Retried = %v; want [TestBroken], [TestFlaky]", m.Failed, m.Retried)
	}
}

// dependentModule is a module with a test that depends on another one. TestNeedsSet fails when run
// alone, before it reaches Late. When all tests run, it covers Shared (which TestSet covers too) and
// Late. Once is executed by whichever test comes first, and TestNeedsSet is the one that calls it
// before it fails. No test covers Unused.
var dependentModule = map[string]string{
	"go.mod": "module example.com/dep\n\ngo 1.22\n",
	"a.go": `package dep

import "sync"

var once sync.Once

func Shared(x int) int { return x + 1 }

func Late(x int) int { return x + 2 }

func Once() { once.Do(func() { state++ }) }

func Unused(x int) int { return x + 3 }

func OnlySet(x int) int { return x + 4 }

var state int
`,
	"a_test.go": `package dep

import "testing"

var set bool

func TestSet(t *testing.T) { set = true; Shared(1); OnlySet(1) }

func TestNeedsSet(t *testing.T) {
	Once()
	if !set {
		t.Fatal("TestSet has not run before this test")
	}
	Shared(1)
	Late(1)
}

func TestOnce(t *testing.T) { Once() }
`,
}

// TestMeasureFailedCoverage checks that the coverage of a test that fails alone is what it covers
// when all tests run together: also the code after the point where it fails alone (Late), code that
// another test covers too (Shared), and code that only the first caller executes (Once). Code that
// it does not cover (OnlySet, Unused) is not attributed to it.
func TestMeasureFailedCoverage(t *testing.T) {
	if testing.Short() {
		t.Skip("builds with the go command")
	}
	dir, bin := buildModule(t, "example.com/dep", dependentModule)
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 2, counting(t, dir, "example.com/dep"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Failed, []string{"TestNeedsSet"}) {
		t.Fatalf("Failed = %v, want [TestNeedsSet]", m.Failed)
	}
	for _, tc := range []struct {
		name      string
		line, col int
		want      []string
	}{
		{"Shared", 7, 34, []string{"TestSet", "TestNeedsSet"}},
		{"Late", 9, 32, []string{"TestNeedsSet"}},
		{"Once", 11, 32, []string{"TestNeedsSet", "TestOnce"}},
		{"Unused", 13, 34, nil},
		{"OnlySet", 15, 35, []string{"TestSet"}},
	} {
		if tests, known := m.TestsFor("example.com/dep", filepath.Join(dir, "a.go"), tc.line, tc.col); !known || !slices.Equal(tests, tc.want) {
			t.Errorf("%s: %v, known %v; want %v, true", tc.name, tests, known, tc.want)
		}
	}
}

// TestMeasureFailedCoverageUnknown checks that a test that fails alone counts as covering
// everything if what it covers cannot be told because the binary that counts could not be built,
// and that a cancellation at that point is an error.
func TestMeasureFailedCoverageUnknown(t *testing.T) {
	if testing.Short() {
		t.Skip("builds with the go command")
	}
	dir, bin := buildModule(t, "example.com/dep", dependentModule)
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 2, func(context.Context) (string, error) {
		return "", errors.New("build failed")
	})
	if err != nil {
		t.Fatal(err)
	}
	if tests, known := m.TestsFor("example.com/dep", filepath.Join(dir, "a.go"), 13, 34); !known || !slices.Equal(tests, []string{"TestNeedsSet"}) {
		t.Errorf("Unused: %v, known %v; want [TestNeedsSet], true", tests, known)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := Measure(ctx, bin, dir, t.TempDir(), os.Environ(), 2, func(context.Context) (string, error) {
		cancel()
		return "", errors.New("build failed")
	}); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: error %v, want context.Canceled", err)
	}
}
