package coverage

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestMeasureDurations(t *testing.T) {
	if testing.Short() {
		t.Skip("builds with the go command")
	}
	dir := t.TempDir()
	for name, content := range map[string]string{
		"go.mod":    "module example.com/m\n\ngo 1.22\n",
		"a.go":      "package m\n\nfunc F() int { return 1 }\n",
		"a_test.go": "package m\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestSlow(t *testing.T) { time.Sleep(time.Second); F() }\n\nfunc TestFast(t *testing.T) { F() }\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(t.TempDir(), "m.test")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	ctx := context.Background()
	if err := Build(ctx, dir, "example.com/m", []string{"example.com/m"}, ModeSet, bin, os.Environ()); err != nil {
		t.Fatal(err)
	}
	m, err := Measure(ctx, bin, dir, t.TempDir(), os.Environ(), 2, noCounting(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Durations) != 2 {
		t.Fatalf("Durations = %v, want 2 tests", m.Durations)
	}
	if d := m.Durations["TestSlow"]; d < time.Second {
		t.Errorf("duration of TestSlow = %v, want at least 1s", d)
	}
	if fast, slow := m.Durations["TestFast"], m.Durations["TestSlow"]; fast <= 0 || fast >= slow {
		t.Errorf("duration of TestFast = %v, want more than 0 and less than TestSlow (%v)", fast, slow)
	}
}

// TestBuildCoverPattern checks that the blocks of a linked package appear in the profile under the
// name "<import path>/<file name>" even if -coverpkg is given a pattern relative to the directory
// where go test runs (./...) instead of import paths (coverPkgs in runner passes a pattern when the
// joined list of linked packages is too long).
func TestBuildCoverPattern(t *testing.T) {
	if testing.Short() {
		t.Skip("builds with the go command")
	}
	dir := t.TempDir()
	for name, content := range map[string]string{
		"go.mod":      "module example.com/m\n\ngo 1.22\n",
		"b/b.go":      "package b\n\nfunc G(x int) int {\n\tif x > 0 {\n\t\treturn 1\n\t}\n\treturn 0\n}\n",
		"a/a.go":      "package a\n\nimport \"example.com/m/b\"\n\nfunc F() int { return b.G(1) }\n",
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) { F() }\n",
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(t.TempDir(), "a.test")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	ctx := context.Background()
	if err := Build(ctx, dir, "example.com/m/a", []string{"./..."}, ModeSet, bin, os.Environ()); err != nil {
		t.Fatal(err)
	}
	m, err := Measure(ctx, bin, filepath.Join(dir, "a"), t.TempDir(), os.Environ(), 1, noCounting(t))
	if err != nil {
		t.Fatal(err)
	}
	bFile := filepath.Join(dir, "b", "b.go")
	// TestF covers line 5 (return 1) but not line 7 (return 0).
	if tests, known := m.TestsFor("example.com/m/b", bFile, 5, 3); !known || len(tests) != 1 || tests[0] != "TestF" {
		t.Errorf("b.go:5 = %v, %v; want [TestF], true", tests, known)
	}
	if tests, known := m.TestsFor("example.com/m/b", bFile, 7, 2); !known || len(tests) != 0 {
		t.Errorf("b.go:7 = %v, %v; want [], true", tests, known)
	}
}
