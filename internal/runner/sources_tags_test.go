package runner

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ethiner/gomutator/internal/instrument"
)

// TestSourcesForBuildConstraints checks that, when the go list results (deps.local) are available,
// only packages with test files that the current build settings (-tags in GOFLAGS, GOOS and so on)
// use become test sources. When a package whose test files are excluded by build constraints (it
// has only //go:build integration tests, only x_linux_test.go, and so on) was made a test source,
// go test -c produced no test binary and the whole run stopped with an error. Packages without go
// list results still go by the *_test.go files in the directory.
func TestSourcesForBuildConstraints(t *testing.T) {
	root := t.TempDir()
	var pkgs []*instrument.Package
	for _, name := range []string{"a", "b", "c", "d"} {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "x_test.go"), []byte("//go:build integration\n\npackage "+name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		pkgs = append(pkgs, &instrument.Package{PkgPath: "example.com/" + name, Dir: dir})
	}
	deps := depSums{local: map[string]*listedPkg{
		"example.com/a": {ImportPath: "example.com/a", Dir: pkgs[0].Dir, TestGoFiles: []string{"x_test.go"}},
		"example.com/b": {ImportPath: "example.com/b", Dir: pkgs[1].Dir}, // the test file is excluded by build constraints
		"example.com/c": {ImportPath: "example.com/c", Dir: pkgs[2].Dir, XTestGoFiles: []string{"x_test.go"}},
		// d is not in the go list results (goes by the directory)
	}}
	got := slices.Sorted(maps.Keys(sourcesFor(pkgs, deps, false).byPath))
	if want := []string{"example.com/a", "example.com/c", "example.com/d"}; !slices.Equal(got, want) {
		t.Errorf("test sources = %v, want %v", got, want)
	}
	got = slices.Sorted(maps.Keys(sourcesFor(pkgs, depSums{}, false).byPath))
	if want := []string{"example.com/a", "example.com/b", "example.com/c", "example.com/d"}; !slices.Equal(got, want) {
		t.Errorf("test sources without go list results = %v, want %v", got, want)
	}
}

// tagsModule is a module with a package integ, whose tests are only in files with a build tag
// (integration), and a package a with ordinary tests.
var tagsModule = map[string]string{
	"go.mod":            "module example.com/tg\n\ngo 1.22\n",
	"a/a.go":            "package a\n\nfunc Pos(x int) bool { return x > 0 }\n",
	"a/a_test.go":       "package a\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) {\n\tif !Pos(1) || Pos(0) {\n\t\tt.Fatal(\"Pos\")\n\t}\n}\n",
	"integ/integ.go":    "package integ\n\nfunc Neg(x int) bool { return x < 0 }\n",
	"integ/x_test.go":   "//go:build integration\n\npackage integ\n\nimport \"testing\"\n\nfunc TestNeg(t *testing.T) {\n\tif !Neg(-1) || Neg(0) {\n\t\tt.Fatal(\"Neg\")\n\t}\n}\n",
	"integ/doc_test.go": "//go:build integration\n\npackage integ_test\n",
}

// TestRunBuildConstraintsReal checks with the real go that, for a package with only tagged tests,
// running without the tag does not stop the whole run (the package gets NoCoverage), and that a
// warning says that all its test files are excluded. The fix that chooses test sources from the go
// list results relies on Run waiting for go list before it chooses them, so the unit test of
// sourcesFor alone would still pass if that wiring were reverted. Runs that use the cache (like the
// CLI) and runs that do not are both checked. The warning is determined from the source every time,
// and appears exactly once, also in runs that reuse previous results.
func TestRunBuildConstraintsReal(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, tagsModule)
	warning := "example.com/tg/integ: all test files are excluded by the current build settings (-tags in GOFLAGS, GOOS and so on), so the package is evaluated as one without tests (to use the tagged tests, run with GOFLAGS=-tags=…)"
	for _, c := range []struct {
		name  string
		cache string
	}{
		{"with cache", filepath.Join(dir, ".gomutator")},
		{"with cache (reusing run)", filepath.Join(dir, ".gomutator")},
		{"without cache", ""},
	} {
		rep, err := Run(context.Background(), Config{Parallel: testParallel, Dir: dir, CacheDir: c.cache})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var integ, killed int
		for _, r := range rep.Results {
			switch {
			case r.PkgPath == "example.com/tg/integ" && r.Status != NoCoverage:
				t.Errorf("%s: integ %s %s→%s is %v, want NoCoverage", c.name, r.Mutator, r.Original, r.Replacement, r.Status)
			case r.PkgPath == "example.com/tg/integ":
				integ++
			case r.Status == Killed:
				killed++
			}
		}
		if integ == 0 || killed == 0 {
			t.Errorf("%s: NoCoverage in integ %d, Killed in a %d; want at least 1 of each", c.name, integ, killed)
		}
		if n := slices.Index(rep.Warnings, warning); n < 0 || slices.Index(rep.Warnings[n+1:], warning) >= 0 {
			t.Errorf("%s: warnings = %q, want %q exactly once", c.name, rep.Warnings, warning)
		}
	}
}

// TestHasTestFilesIgnored checks that files that go always ignores, regardless of the build
// settings (names that start with _ or ., such as a temporarily disabled _x_test.go or an editor
// lock file .#x_test.go), do not count as test files. When they counted, the warning said that all
// test files were excluded by the build settings, although adding a tag changes nothing.
func TestHasTestFilesIgnored(t *testing.T) {
	for _, c := range []struct {
		files []string
		want  bool
	}{
		{[]string{"a.go", "_scratch_test.go"}, false},
		{[]string{"a.go", ".#a_test.go"}, false},
		{[]string{"a.go", "_scratch_test.go", "a_test.go"}, true},
		{[]string{"a.go"}, false},
	} {
		dir := t.TempDir()
		for _, f := range c.files {
			if err := os.WriteFile(filepath.Join(dir, f), []byte("package p\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got := hasTestFiles(dir); got != c.want {
			t.Errorf("%v: hasTestFiles = %v, want %v", c.files, got, c.want)
		}
	}
}

// constrainedTestsModule is a module where two test files with opposite build constraints have a
// test with the same name, TestPos. The current build settings (no tags) use a_on_test.go, and
// b_off_test.go, which comes later in name order, is excluded.
var constrainedTestsModule = map[string]string{
	"go.mod":        "module example.com/ct\n\ngo 1.22\n",
	"ct.go":         "package ct\n\nfunc Pos(x int) bool { return x > 0 }\n",
	"a_on_test.go":  "//go:build !gm_off\n\npackage ct\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) { _ = Pos(1) }\n",
	"b_off_test.go": "//go:build gm_off\n\npackage ct\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) {\n\tif !Pos(1) || Pos(0) {\n\t\tt.Fatal(\"Pos\")\n\t}\n}\n",
}

// TestRunTestHashesBuildConstraints checks that test files excluded by build constraints are not
// part of the test hashes. All *_test.go files in the directory used to be read, so TestPos in the
// excluded b_off_test.go overwrote the hash of TestPos in a_on_test.go, the one in use. When
// TestPos in a_on_test.go was rewritten, stage 2 still treated TestPos as unchanged and reused the
// previous Survived without ever running the rewritten test. Conversely, changing the excluded
// TestPos still reuses the previous results (only the test files that go list prints are read).
func TestRunTestHashesBuildConstraints(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, constrainedTestsModule, map[string][]*fakeTest{
		"example.com/ct": {{name: "TestPos", covers: []string{"Pos"}, weak: true}},
	})
	// The test files in use are determined from go list, so use the real one.
	c.f.list = memoList(realToolchain{}.listDeps)
	_, got := c.run()
	if len(got) == 0 {
		t.Fatal("no mutants")
	}
	for _, r := range got {
		if r.Status != Survived {
			t.Fatalf("first run: %s %s→%s is %v, want Survived (TestPos checks nothing)", r.Mutator, r.Original, r.Replacement, r.Status)
		}
	}
	// Rewrite the TestPos in use so that it checks Pos.
	c.f.test("example.com/ct", "TestPos").weak = false
	c.edit("a_on_test.go", "func TestPos(t *testing.T) { _ = Pos(1) }", "func TestPos(t *testing.T) {\n\tif !Pos(1) || Pos(0) {\n\t\tt.Fatal(\"Pos\")\n\t}\n}")
	_, got = c.run()
	for _, r := range got {
		if r.Status != Killed || r.Reused {
			t.Errorf("after rewriting TestPos: %s %s→%s is %v (reused %v), want Killed from a new run", r.Mutator, r.Original, r.Replacement, r.Status, r.Reused)
		}
	}
	c.edit("b_off_test.go", "t.Fatal(\"Pos\")", "t.Fatal(\"Pos!\")")
	_, got = c.run()
	for _, r := range got {
		if r.Status != Killed || !r.Reused {
			t.Errorf("after changing the excluded b_off_test.go: %s %s→%s is %v (reused %v), want the previous Killed reused", r.Mutator, r.Original, r.Replacement, r.Status, r.Reused)
		}
	}
}

// ignoredBrokenModule is a module with test files that are marked //go:build ignore and have broken
// syntax. ok also has an ordinary test, and in only, the broken file is the only *_test.go.
var ignoredBrokenModule = map[string]string{
	"go.mod":              "module example.com/ib\n\ngo 1.22\n",
	"ok/ok.go":            "package ok\n\nfunc Pos(x int) bool { return x > 0 }\n",
	"ok/ok_test.go":       "package ok\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) {\n\tif !Pos(1) || Pos(0) {\n\t\tt.Fatal(\"Pos\")\n\t}\n}\n",
	"ok/broken_test.go":   "//go:build ignore\n\npackage ok\n\nfunc broken( {\n",
	"only/only.go":        "package only\n\nfunc Neg(x int) bool { return x < 0 }\n",
	"only/broken_test.go": "//go:build ignore\n\npackage only\n\nfunc broken( {\n",
}

// TestRunIgnoredBrokenTestFile checks that a broken test file marked //go:build ignore does not
// stop the whole run (go test passed, but the run stopped because the file could not be read when
// computing the test hashes). The second run, which reuses previous results, is checked too.
func TestRunIgnoredBrokenTestFile(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, ignoredBrokenModule, map[string][]*fakeTest{
		"example.com/ib/ok": {{name: "TestPos", covers: []string{"Pos"}}},
	})
	c.f.list = memoList(realToolchain{}.listDeps)
	for _, step := range []string{"first run", "second run (reusing run)"} {
		rep, err := Run(context.Background(), c.config())
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		var ok, only int
		for _, r := range rep.Results {
			switch {
			case r.PkgPath == "example.com/ib/ok" && r.Status == Killed:
				ok++
			case r.PkgPath == "example.com/ib/only" && r.Status == NoCoverage:
				only++
			default:
				t.Errorf("%s: %s: %s %s→%s is %v", step, r.PkgPath, r.Mutator, r.Original, r.Replacement, r.Status)
			}
		}
		if ok == 0 || only == 0 {
			t.Errorf("%s: Killed in ok %d, NoCoverage in only %d; want at least 1 of each", step, ok, only)
		}
	}
}

// TestRunConstrainedWarningSince checks that, with --since, the warning that all test files are
// excluded by build constraints appears only for packages with mutants that overlap the changes (it
// was decided from the mutants before narrowing by --since, so it appeared every time for unchanged
// packages too). Without --since, it appears.
func TestRunConstrainedWarningSince(t *testing.T) {
	parallelRun(t)
	c := fakeSinceRepo(t) // the IsAdult line of sample.go is changed
	// Add and commit a package with only tagged tests (it is not part of the changes).
	writeModule(t, c.dir, map[string]string{
		"integ/integ.go":  "package integ\n\nfunc Neg(x int) bool { return x < 0 }\n",
		"integ/x_test.go": "//go:build integration\n\npackage integ\n\nimport \"testing\"\n\nfunc TestNeg(t *testing.T) {}\n",
	})
	for _, args := range [][]string{{"add", "integ"}, {"commit", "-q", "-m", "integ"}} {
		cmd := exec.Command("git", append([]string{"-c", "user.name=gomutator-test", "-c", "user.email=test@example.invalid",
			"-c", "core.autocrlf=false", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = c.dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	c.f.list = memoList(realToolchain{}.listDeps)
	warning := "example.com/sample/integ: all test files are excluded by the current build settings (-tags in GOFLAGS, GOOS and so on), so the package is evaluated as one without tests (to use the tagged tests, run with GOFLAGS=-tags=…)"
	if rep := c.since("HEAD"); slices.Contains(rep.Warnings, warning) {
		t.Errorf("--since (integ unchanged): warnings = %q, want none for integ", rep.Warnings)
	}
	if rep, _ := c.run(); !slices.Contains(rep.Warnings, warning) {
		t.Errorf("without --since: warnings = %q, want %q among them", rep.Warnings, warning)
	}
}
