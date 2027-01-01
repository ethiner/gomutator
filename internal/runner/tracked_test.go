package runner

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"go/build"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/ethiner/gomutator/internal/instrument"
)

// The tests in this file check that previous results are not reused as they are after a change to
// something outside the AST of the declarations that affects how a package builds or how its tests
// behave (go.work, the selected module versions, non-Go files, cgo files, and the testdata of
// test-only dependencies). Tests that depend on what go list reports use the real one; the others
// start no go command.

// expectRedo checks that no previous result was used, and that there were one build, one coverage
// measurement and runs mutant runs (after a change to the environment key or the test hashes).
func expectRedo(t *testing.T, step string, rep *Report, runs int) {
	t.Helper()
	expectRuns(t, step, rep, 1, 1, runs)
	if rep.Reused != 0 {
		t.Errorf("%s: reused = %d, want 0", step, rep.Reused)
	}
}

// TestRunCacheWorkFile checks that previous results are not reused as they are after the godebug
// line of go.work changes. The module's go.mod does not change. godebug changes the default GODEBUG
// at test run time. go list itself may add lines to go.work.sum, so results are still reused when
// that file changes (the selected versions are tracked per package).
//
// No go command is started. A fake go env returns this module's go.work in GOWORK (reading the real
// go env is covered by TestRunCacheWorkspaceRequire).
func TestRunCacheWorkFile(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/wf\n\ngo 1.22\n",
		"go.work":   "go 1.22\n\nuse .\n",
		"a.go":      "package wf\n\nfunc Fit(n int) bool {\n\tif n > 100 {\n\t\treturn Other(n)\n\t}\n\treturn false\n}\n\nfunc Other(n int) bool { return n < 1000 }\n",
		"a_test.go": "package wf\n\nimport \"testing\"\n\nfunc TestFit(t *testing.T) { _ = Fit(1) }\n",
	}, map[string][]*fakeTest{"example.com/wf": {{name: "TestFit", covers: []string{"Fit"}}}})
	work := filepath.Join(c.dir, "go.work")
	c.f.env = func(context.Context, string, ...string) (map[string]string, error) {
		return map[string]string{"GOVERSION": "go1.fake", "GOWORK": work}, nil
	}

	c.run()
	c.edit("go.work", "go 1.22\n", "go 1.22\n\ngodebug panicnil=1\n")
	rep, _ := c.run()
	expectRedo(t, "godebug added", rep, 5)
	// The redone results were saved, so they are reused even after go.work.sum is added.
	writeModule(t, c.dir, map[string]string{"go.work.sum": "example.com/unused v1.0.0/go.mod h1:6zIE16KqH3CtlJyqhWAYSDWFutmJWl1SJX3ZyKSIbM0=\n"})
	rep, _ = c.run()
	expectRuns(t, "go.work.sum added after godebug", rep, 0, 0, 0)
}

// TestRunCacheWorkspacePatterns checks that previous results are reused when the modules m and n of
// a go.work are run alternately by switching the pattern. When the go line (the language version)
// of a go.mod changes, only the packages of that module are redone, and the entries of the other
// module are reused. The go line cannot be raised above the go line of go.work (go refuses to load
// the module), so go.work uses 1.24.
//
// No go command is started. A fake go env returns GOWORK, and the loader passes "./m/..." to the
// fake load as "./..." in module m (the real load also returns m/go.mod as the go.mod of the
// packages in m).
func TestRunCacheWorkspacePatterns(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.work":     "go 1.24\n\nuse (\n\t./m\n\t./n\n)\n",
		"m/go.mod":    "module example.com/m\n\ngo 1.22\n",
		"m/a.go":      "package m\n\nfunc Fit(n int) bool {\n\tif n > 100 {\n\t\treturn Other(n)\n\t}\n\treturn false\n}\n\nfunc Other(n int) bool { return n < 1000 }\n",
		"m/a_test.go": "package m\n\nimport \"testing\"\n\nfunc TestFit(t *testing.T) { _ = Fit(1) }\n",
		"n/go.mod":    "module example.com/n\n\ngo 1.22\n",
		"n/s.go":      "package n\n\nfunc Small(n int) bool { return n < 3 }\n",
		"n/s_test.go": "package n\n\nimport \"testing\"\n\nfunc TestSmall(t *testing.T) { _ = Small(1) }\n",
	}, map[string][]*fakeTest{
		"example.com/m": {{name: "TestFit", covers: []string{"Fit"}}},
		"example.com/n": {{name: "TestSmall", covers: []string{"Small"}}},
	})
	work := filepath.Join(c.dir, "go.work")
	c.f.env = func(context.Context, string, ...string) (map[string]string, error) {
		return map[string]string{"GOVERSION": "go1.fake", "GOWORK": work}, nil
	}
	c.f.loader = func(dir string, patterns []string) ([]*instrument.Package, error) {
		var out []*instrument.Package
		for _, pat := range patterns {
			mod, ok := strings.CutSuffix(pat, "/...")
			if !ok {
				return nil, fmt.Errorf("pattern not supported by this test: %s", pat)
			}
			pkgs, err := srcLoad(filepath.Join(dir, filepath.FromSlash(mod)), []string{"./..."})
			if err != nil {
				return nil, err
			}
			out = append(out, pkgs...)
		}
		return out, nil
	}

	c.run("./m/...")
	c.run("./n/...")
	rep, _ := c.run("./m/...")
	expectRuns(t, "./m/... after n", rep, 0, 0, 0)
	rep, _ = c.run("./n/...")
	expectRuns(t, "./n/... after m", rep, 0, 0, 0)

	c.edit("n/go.mod", "go 1.22", "go 1.23")
	rep, _ = c.run("./m/...")
	expectRuns(t, "./m/... after changing the go line of n", rep, 0, 0, 0)
	c.edit("m/go.mod", "go 1.22", "go 1.23")
	rep, _ = c.run("./m/...")
	expectRedo(t, "./m/... after changing the go line of m", rep, 5)
}

// useProxy creates a file proxy (GOPROXY=file://) with v1.0.0 and v1.1.0 of the external modules x
// and y, changes the environment variables so that go uses it, and returns the contents of go.sum.
// Because it changes environment variables, tests that use it do not run at the same time as other
// tests (they do not call t.Parallel).
//   - x: Cap returns 20 in v1.0.0 and 200 in v1.1.0
//   - y: imported only by tests; Want returns a different value in each version
func useProxy(t *testing.T) string {
	t.Helper()
	proxy := t.TempDir()
	var sums []string
	for _, v := range []struct{ ver, cap, want string }{{"v1.0.0", "20", "1"}, {"v1.1.0", "200", "2"}} {
		sums = append(sums, writeProxyModule(t, proxy, "example.com/x", v.ver, map[string]string{
			"x.go": "package x\n\nfunc Cap() int { return " + v.cap + " }\n",
		})...)
		sums = append(sums, writeProxyModule(t, proxy, "example.com/y", v.ver, map[string]string{
			"y.go": "package y\n\nfunc Want() int { return " + v.want + " }\n",
		})...)
	}
	t.Setenv("GOPROXY", fileURL(proxy))
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOMODCACHE", t.TempDir())
	t.Setenv("GOFLAGS", "-modcacherw") // so that cleanup can delete it
	t.Setenv("GOWORK", "")
	t.Setenv("GOTOOLCHAIN", "local")
	return strings.Join(sums, "")
}

// fitUsingX returns the source of a package pkg whose Fit uses Cap of x.
func fitUsingX(pkg string) string {
	return "package " + pkg + `

import "example.com/x"

// Fit reaches Other only when the smaller of n and the limit of x exceeds 100.
func Fit(n int) bool {
	if min(n, x.Cap()) > 100 {
		return Other(n)
	}
	return false
}

func Other(n int) bool { return n < 1000 }
`
}

// TestRunCacheWorkspaceRequire checks that previous results are not reused as they are when raising
// a require in a go.work module changes the selected version of an external module. In a workspace,
// go.mod is not part of the environment key, so even changes to the go.mod of the loaded module
// (wr) are tracked by the versions alone.
//   - Switching the pattern to "./sub" (which uses no external modules) still reuses the results
//     (the modules that go list prints depend on the pattern, but the versions are recorded per
//     package).
//   - Raising x, which the code imports, in the require of wr makes wr measure coverage again (as
//     when a code dependency changes). sub is reused.
//   - Raising y, which only the tests import, in the require of another module (b, which no package
//     imports) counts as a change to all tests of wr, and everything is run again. Neither go.mod
//     nor go.sum of wr changes, nor does go.work.
//
// go env, go list and the load are real (the fake load cannot import other modules).
func TestRunCacheWorkspaceRequire(t *testing.T) {
	sum := useProxy(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod":        "module example.com/wr\n\ngo 1.22\n\nrequire (\n\texample.com/x v1.0.0\n\texample.com/y v1.0.0\n)\n",
		"go.sum":        sum,
		"go.work":       "go 1.22\n\nuse (\n\t.\n\t./b\n)\n",
		"a.go":          fitUsingX("wr"),
		"a_test.go":     "package wr\n\nimport (\n\t\"testing\"\n\n\t\"example.com/y\"\n)\n\nfunc TestFit(t *testing.T) { _ = Fit(500); _ = y.Want() }\n",
		"sub/s.go":      "package sub\n\nfunc Small(n int) bool { return n < 3 }\n",
		"sub/s_test.go": "package sub\n\nimport \"testing\"\n\nfunc TestSmall(t *testing.T) { _ = Small(1) }\n",
		"b/go.mod":      "module example.com/b\n\ngo 1.22\n\nrequire (\n\texample.com/x v1.0.0\n\texample.com/y v1.0.0\n)\n",
		"b/b.go":        "package b\n",
	}, map[string][]*fakeTest{
		"example.com/wr":     {{name: "TestFit", covers: []string{"Fit"}}},
		"example.com/wr/sub": {{name: "TestSmall", covers: []string{"Small"}}},
	})
	c.f.list = realToolchain{}.listDeps
	c.f.loader = instrument.Load
	c.f.env = realToolchain{}.goEnv

	if _, got := c.run(); len(got) != 15 {
		t.Fatalf("got %d mutants, want 15", len(got))
	}
	c.f.takeRuns()
	rep, _ := c.run("./sub")
	expectRuns(t, "./sub", rep, 0, 0, 0)

	// x becomes v1.1.0 and Cap becomes 200, so TestFit reaches Other. Even after "./sub", only wr
	// is measured again.
	c.fitToggle("example.com/wr", "x raised in the require of wr", "go.mod", "example.com/x v1.0.0", "example.com/x v1.1.0", true)
	c.edit("b/go.mod", "example.com/y v1.0.0", "example.com/y v1.1.0")
	rep, got := c.run()
	expectRuns(t, "y raised in the require of b", rep, 1, 1, 10)
	if rep.Reused != 5 {
		t.Errorf("y raised in the require of b: reused = %d, want 5 (only Small in sub)", rep.Reused)
	}
	c.expectRan("y raised in the require of b", got, "Fit", "Other")
}

// writeProxyModule writes version ver of module mod to dir in the GOPROXY file layout, and returns
// the two lines for go.sum.
func writeProxyModule(t *testing.T, dir, mod, ver string, files map[string]string) []string {
	t.Helper()
	gomod := "module " + mod + "\n\ngo 1.21\n"
	files = maps.Clone(files)
	files["go.mod"] = gomod
	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	zipped := map[string]string{}
	for name, src := range files {
		full := mod + "@" + ver + "/" + name
		w, err := zw.Create(full)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(src))
		zipped[full] = src
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	writeModule(t, filepath.Join(dir, filepath.FromSlash(mod), "@v"), map[string]string{
		ver + ".mod":  gomod,
		ver + ".info": `{"Version":"` + ver + `"}`,
		ver + ".zip":  zbuf.String(),
	})
	return []string{
		fmt.Sprintf("%s %s %s\n", mod, ver, dirHash1(zipped)),
		fmt.Sprintf("%s %s/go.mod %s\n", mod, ver, dirHash1(map[string]string{"go.mod": gomod})),
	}
}

// dirHash1 returns the h1: hash used in go.sum (the same formula as Hash1 in
// golang.org/x/mod/sumdb/dirhash).
func dirHash1(files map[string]string) string {
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		fmt.Fprintf(h, "%x  %s\n", sha256.Sum256([]byte(files[n])), n)
	}
	return "h1:" + base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// fileURL returns the file: URL of directory dir (file:///C:/... on Windows).
func fileURL(dir string) string {
	p := filepath.ToSlash(dir)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return "file://" + p
}

// TestRunCacheOtherFiles checks that, after a change to a non-Go file (assembly, object or header),
// the importing package (dd) does not reuse previous results as they are.
//   - With ".", change stub.s of the loaded package itself and obj.syso of a dependency that is not
//     loaded (b).
//   - With "./...", change defs.h of a loaded dependency (c); the change reaches dd through the
//     import chain.
func TestRunCacheOtherFiles(t *testing.T) {
	parallelRun(t)
	module := maps.Clone(chainModule)
	module["stub.s"] = "// 1\n"
	module["b/obj.syso"] = "1"
	module["c/defs.h"] = "#define CAP 1\n"
	c := newFakeEnv(t, module, map[string][]*fakeTest{
		"example.com/dd":   {{name: "TestFit", covers: []string{"Fit"}}},
		"example.com/dd/d": {{name: "TestLimit", covers: []string{"Limit"}}},
	})
	c.f.list = realToolchain{}.listDeps

	c.run(".")
	c.f.takeRuns()
	c.fitToggle("example.com/dd", "stub.s changed (pattern .)", "stub.s", "// 1", "// 2", true, ".")
	c.fitToggle("example.com/dd", "b/obj.syso changed (pattern .)", "b/obj.syso", "1", "2", false, ".")

	c.run("./...")
	c.f.takeRuns()
	c.fitToggle("example.com/dd", "c/defs.h changed (pattern ./...)", "c/defs.h", "CAP 1", "CAP 2", true, "./...")
}

// TestRunCacheTestdataDep checks that a change to the testdata of a package imported only by tests
// (testutil) counts as a change to all tests, and everything is run again. It uses ".", which does
// not load testutil (with "./...", which does, test-only dependencies are still taken from the same
// go list output).
func TestRunCacheTestdataDep(t *testing.T) {
	parallelRun(t)
	module := maps.Clone(depsModule)
	module["testutil/testdata/want.txt"] = "1"
	c := newFakeEnv(t, module, depsWorld())
	c.f.list = realToolchain{}.listDeps
	const all = 10

	c.run(".")
	c.edit("testutil/testdata/want.txt", "1", "2")
	rep, _ := c.run(".")
	expectRedo(t, "testutil/testdata changed", rep, all)
}

// TestRunCacheTestdataLink checks that a link to a directory inside testdata (a junction on
// Windows, a symbolic link elsewhere) does not stop the run, and that the tests are run again after
// a file in the link target changes. The target is outside the package (fixtures in the module). No
// go command is started.
func TestRunCacheTestdataLink(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod":            "module example.com/tl\n\ngo 1.22\n",
		"a.go":              "package tl\n\nfunc Fit(n int) bool {\n\tif n > 100 {\n\t\treturn Other(n)\n\t}\n\treturn false\n}\n\nfunc Other(n int) bool { return n < 1000 }\n",
		"a_test.go":         "package tl\n\nimport \"testing\"\n\nfunc TestFit(t *testing.T) { _ = Fit(1) }\n",
		"fixtures/want.txt": "1",
	}, map[string][]*fakeTest{"example.com/tl": {{name: "TestFit", covers: []string{"Fit"}}}})
	if err := os.MkdirAll(filepath.Join(c.dir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir(t, filepath.Join(c.dir, "testdata", "shared"), filepath.Join(c.dir, "fixtures"))

	c.run()
	c.edit("fixtures/want.txt", "1", "2")
	rep, _ := c.run()
	expectRedo(t, "link target changed", rep, 5)
}

// linkDir creates link, a link to directory target. On Windows it creates a junction (mklink /J),
// which needs no special privileges.
func linkDir(t *testing.T, link, target string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
			t.Fatalf("could not create a junction: %v\n%s", err, out)
		}
		return
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// TestRunCacheCgo checks that previous results are not reused as they are after a change to the cgo
// files of a loaded package (the Go code, and the C code in the comment before import "C") or to
// its C files (.c and .h). It is skipped when there is no C compiler (go list uses the C compiler
// for cgo packages).
func TestRunCacheCgo(t *testing.T) {
	if !cgoAvailable() {
		t.Skip("cgo is not available (CGO_ENABLED=0, or no C compiler)")
	}
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod": "module example.com/cg\n\ngo 1.22\n",
		"c.go": `package cg

/*
#include "defs.h"
int twice(int);
static int base(void) { return CAP; }
*/
import "C"

func Cap() int { return int(C.twice(C.base())) + 0 }
`,
		"defs.h":  "#define CAP 10\n",
		"twice.c": "int twice(int x) { return 2 * x; }\n",
		"a.go": `package cg

// Fit reaches Other only when the smaller of n and Cap exceeds 100.
func Fit(n int) bool {
	if min(n, Cap()) > 100 {
		return Other(n)
	}
	return false
}

func Other(n int) bool { return n < 1000 }
`,
		"a_test.go": "package cg\n\nimport \"testing\"\n\nfunc TestFit(t *testing.T) { _ = Fit(500) }\n",
	}, map[string][]*fakeTest{"example.com/cg": {{name: "TestFit", covers: []string{"Fit"}}}})
	c.f.list = realToolchain{}.listDeps
	c.f.loader = instrument.Load

	if _, got := c.run(); len(got) != 10 {
		t.Fatalf("got %d mutants, want 10", len(got))
	}
	c.f.takeRuns()
	// Whether Fit reaches Other alternates in the test world (it does not follow the values in the
	// C code).
	c.fitToggle("example.com/cg", "Go code of the cgo file changed", "c.go", "+ 0", "+ 1000", true)
	c.fitToggle("example.com/cg", "C code in the cgo comment changed", "c.go", "return CAP;", "return 10 * CAP;", false)
	c.fitToggle("example.com/cg", ".h changed", "defs.h", "CAP 10", "CAP 1", true)
	c.fitToggle("example.com/cg", ".c changed", "twice.c", "2 * x", "200 * x", false)
}

// cgoAvailable reports whether cgo is likely to work, without starting the go command. Like go, if
// CGO_ENABLED is not set, it goes by whether a C compiler (CC, or by default gcc, then clang) is in
// PATH.
func cgoAvailable() bool {
	switch os.Getenv("CGO_ENABLED") {
	case "0":
		return false
	case "1":
		return true
	}
	if !build.Default.CgoEnabled {
		return false
	}
	for _, cc := range []string{os.Getenv("CC"), "gcc", "clang"} {
		if cc == "" {
			continue
		}
		if _, err := exec.LookPath(strings.Fields(cc)[0]); err == nil {
			return true
		}
	}
	return false
}
