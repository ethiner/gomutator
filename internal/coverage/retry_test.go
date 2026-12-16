package coverage

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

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
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 4)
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
	// Line 5 (return 1) is covered only by the 2 tests that passed in the retry (the coverage of
	// the retry is used).
	file := filepath.Join(dir, "a.go")
	if tests, known := m.TestsFor("example.com/m", file, 5, 3); !known || !slices.Equal(tests, []string{"TestFlaky1", "TestFlaky2"}) {
		t.Errorf("a.go:5 = %v, %v; want [TestFlaky1 TestFlaky2], true", tests, known)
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
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 2)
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
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 2)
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

// TestMeasureRetryStop checks that once a test also fails in the retry, the remaining failed tests
// go to Failed without a retry (the test source will run all tests together anyway, so retrying the
// rest would not change the verdicts; this avoids rerunning every test one by one in a test source
// where all tests fail). TestBroken always fails. TestFlaky fails only the first time, during the
// measurement, and appends a line to runs.txt on every launch.
func TestMeasureRetryStop(t *testing.T) {
	if testing.Short() {
		t.Skip("builds with the go command")
	}
	dir, bin := buildModule(t, "example.com/stop", map[string]string{
		"go.mod": "module example.com/stop\n\ngo 1.22\n",
		"a.go":   "package stop\n\nfunc F() int { return 1 }\n",
		"a_test.go": `package stop

import (
	"os"
	"testing"
)

func TestBroken(t *testing.T) { F(); t.Fatal("always fails") }

func TestFlaky(t *testing.T) {
	f, err := os.OpenFile("runs.txt", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("x\n")
	f.Close()
	if _, err := os.Stat("flaky.mark"); err != nil {
		os.WriteFile("flaky.mark", nil, 0o644)
		t.Fatal("fails only the first time")
	}
	F()
}
`,
	})
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Failed, []string{"TestBroken", "TestFlaky"}) || len(m.Retried) != 0 {
		t.Errorf("Failed = %v, Retried = %v; want [TestBroken TestFlaky], []", m.Failed, m.Retried)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "runs.txt")); err != nil || string(b) != "x\n" {
		t.Errorf("launches of TestFlaky: %q (%v), want 1 (no retry)", b, err)
	}
}
