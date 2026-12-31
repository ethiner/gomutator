package runner

import (
	"context"
	"errors"
	"go/version"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ethiner/gomutator/internal/instrument"
)

// oldModule is a module with a language version from before generics (its go.mod says go 1.15). The
// comparisons and returns in it have these properties:
//
//   - The closures in Sum share the variable of the loop, as in every version before go1.22, so
//     Sum(3) is 3+3+3. With a variable for each iteration, it would be 0+1+2, and TestSum would fail.
//   - The //go:build and // +build lines of p.go have to agree, or go vet rejects the file. They name no
//     version of Go, because the file would then have a language version of its own, whatever -lang says.
//   - count.go does have one, which is newer than that of its module, so its map range is wrapped.
//   - h imports p, and only the external test of p imports h, so the binary of p has both, compiled
//     again for that test.
var oldModule = map[string]string{
	"go.mod": "module example.com/old\n\ngo 1.15\n",
	"p/p.go": `//go:build !ignore
// +build !ignore

package p

func Sum(n int) int {
	var fs []func() int
	for i := 0; i < n; i++ {
		fs = append(fs, func() int { return i })
	}
	sum := 0
	for _, f := range fs {
		sum += f()
	}
	return sum
}
`,
	"p/count.go": `//go:build go1.23
// +build go1.23

package p

func Count(m map[string]int, low int) int {
	n := 0
	for _, v := range m {
		if v > low {
			n++
		}
	}
	return n
}
`,
	"p/p_test.go": `package p

import "testing"

func TestSum(t *testing.T) {
	if got := Sum(3); got != 9 {
		t.Fatalf("Sum(3) = %d, want 9", got)
	}
}

func TestCount(t *testing.T) {
	if Count(map[string]int{"a": 1, "b": 2}, 1) != 1 {
		t.Fatal("Count")
	}
}
`,
	"p/x_test.go": `package p_test

import (
	"testing"

	"example.com/old/h"
)

func TestBig(t *testing.T) {
	if !h.Big(3) {
		t.Fatal("Big(3)")
	}
}
`,
	"h/h.go": `package h

import "example.com/old/p"

func Big(n int) bool { return p.Sum(n) > 8 }
`,
}

// oldSurvived holds the mutants of the package p of oldModule that its tests do not detect (by hand).
var oldSurvived = []string{
	"p/p.go:8:<→!=",
	"p/count.go:9:>→<=", "p/count.go:9:>→==", "p/count.go:9:>→!=",
}

// coverKeepsLoops reports whether go test -cover keeps the meaning of the loops of old modules. From
// go1.26.0 to go1.26.2, it gives each iteration its own variables, with or without gomutator. TestSum
// then fails in the coverage measurement, so there is a warning, and it is not recorded. The verdicts are
// the same, because it passes in the switch binary.
func coverKeepsLoops() bool {
	v := runtime.Version()
	return !version.IsValid(v) || version.Compare(v, "go1.26.3") >= 0
}

// oldLangTC is the real toolchain and remembers the packages that each switch build compiles with a
// newer language version, by the package under test.
type oldLangTC struct {
	realToolchain
	built map[string][]string
}

func (o *oldLangTC) buildSwitch(ctx context.Context, dir, pkgPath, overlay string, oldPkgs []string, out string) (string, error) {
	o.built[pkgPath] = oldPkgs
	return o.realToolchain.buildSwitch(ctx, dir, pkgPath, overlay, oldPkgs, out)
}

// runOldLang writes files to a new directory and runs the comparison and return mutants of patterns
// there. It checks that the first build of every binary succeeded, and returns the results by
// "file:line:original→replacement" and the packages of oldLangTC.
func runOldLang(t *testing.T, files map[string]string, cross bool, patterns ...string) (map[string]MutantResult, map[string][]string) {
	t.Helper()
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	dir := t.TempDir()
	writeModule(t, dir, files)
	tc := &oldLangTC{built: map[string][]string{}}
	rep, err := Run(context.Background(), Config{Dir: dir, Patterns: patterns, Parallel: testParallel,
		Mutators: []string{"ROR", "ZERO"}, CrossPackage: cross, tools: tc})
	if err != nil {
		t.Fatal(err)
	}
	if n := rep.Count(CompileError); n != 0 || rep.Builds != len(tc.built) {
		t.Errorf("%d CompileError and %d builds of %d binaries, want neither errors nor builds made again", n, rep.Builds, len(tc.built))
	}
	if coverKeepsLoops() && len(rep.Warnings) != 0 {
		t.Errorf("warnings: %q", rep.Warnings)
	}
	if rep.RecordRuns == 0 {
		t.Error("no test was recorded")
	}
	got := map[string]MutantResult{}
	for _, r := range rep.Results {
		rel, err := filepath.Rel(dir, r.File)
		if err != nil {
			t.Fatal(err)
		}
		got[filepath.ToSlash(rel)+":"+key(r)] = r
	}
	return got, tc.built
}

// checkOldP checks the results of the package p of oldModule, which is in the directory prefix. The
// mutant < → != of the loop changes no value, which only the recordings can tell.
func checkOldP(t *testing.T, got map[string]MutantResult, prefix string) {
	t.Helper()
	n := 0
	for k, r := range got {
		name, ok := strings.CutPrefix(k, prefix)
		if !ok || !strings.HasPrefix(name, "p/") {
			continue
		}
		n++
		want := Killed
		if slices.Contains(oldSurvived, name) {
			want = Survived
		}
		if r.Status != want {
			t.Errorf("%s: %s, want %s", k, r.Status, want)
		}
		if name == "p/p.go:8:<→!=" && !r.Uninfected && coverKeepsLoops() {
			t.Errorf("%s: a test infects it", k)
		}
	}
	// 5 for each comparison and 1 for each return, including the one in the closure.
	if n != 13 {
		t.Errorf("got %d mutants in p, want 13", n)
	}
}

// TestRunOldLang checks that a module with a language version from before generics is evaluated, and
// that its loops keep their meaning.
func TestRunOldLang(t *testing.T) {
	noGo := maps.Clone(oldModule)
	noGo["go.mod"] = "module example.com/old\n"
	for name, files := range map[string]map[string]string{"go 1.15": oldModule, "no go line": noGo} {
		t.Run(name, func(t *testing.T) {
			parallelRun(t)
			got, built := runOldLang(t, files, false, "./...")
			checkOldP(t, got, "")
			if want := map[string][]string{"example.com/old/p": {"example.com/old/h", "example.com/old/p"}}; !maps.EqualFunc(built, want, slices.Equal) {
				t.Errorf("built with a newer language version: %v, want %v", built, want)
			}
		})
	}
}

// TestRunOldLangVendor checks a package in vendor, for which go list reports no go.mod, and no language
// version either if vendor/modules.txt has none. That is so if the main module says less than go 1.17,
// or if the go.mod of the package has no go line. The package means go 1.16 then.
func TestRunOldLangVendor(t *testing.T) {
	const m, p = "example.com/m", "example.com/old/p"
	for goVersion, old := range map[string][]string{"1.15": {m, p}, "1.21": {p}} {
		t.Run("main module go "+goVersion, func(t *testing.T) {
			parallelRun(t)
			got, built := runOldLang(t, map[string]string{
				"go.mod":                        "module example.com/m\n\ngo " + goVersion + "\n\nrequire example.com/old v1.0.0\n",
				"vendor/modules.txt":            "# example.com/old v1.0.0\n## explicit\nexample.com/old/p\n",
				"vendor/example.com/old/p/p.go": oldModule["p/p.go"],
				"m.go": `package m

import "example.com/old/p"

func Nine() bool { return p.Sum(3) == 9 }

func Small(n int) bool { return n < 3 }
`,
				"m_test.go": `package m

import "testing"

func TestNine(t *testing.T) {
	if !Nine() {
		t.Fatal("Nine")
	}
}

func TestSmall(t *testing.T) {
	if !Small(2) || Small(3) {
		t.Fatal("Small")
	}
}
`,
			}, true, "./...", "example.com/old/...")
			n := 0
			for k, r := range got {
				name, ok := strings.CutPrefix(k, "vendor/example.com/old/")
				if !ok {
					continue
				}
				n++
				want, killedBy := Killed, m+".TestNine"
				if slices.Contains(oldSurvived, name) {
					want, killedBy = Survived, ""
				}
				if r.Status != want || r.KilledBy != killedBy {
					t.Errorf("%s: %s(%s), want %s(%s)", k, r.Status, r.KilledBy, want, killedBy)
				}
			}
			if n != 7 { // 5 for the comparison and 1 for each return
				t.Errorf("got %d mutants in vendor, want 7", n)
			}
			if want := map[string][]string{m: old}; !maps.EqualFunc(built, want, slices.Equal) {
				t.Errorf("built with a newer language version: %v, want %v", built, want)
			}
		})
	}
}

// oldWorkspace is a workspace with oldModule and a newer module, whose package use imports p. plain
// has nothing to do with oldModule, and e2e has only tests, which check h.
func oldWorkspace() map[string]string {
	files := map[string]string{
		"go.work":    "go 1.21\n\nuse (\n\t./new\n\t./old\n)\n",
		"new/go.mod": "module example.com/new\n\ngo 1.21\n",
		"new/use/use.go": `package use

import "example.com/old/p"

func Full(n int) bool { return p.Sum(n) >= 9 }
`,
		"new/use/use_test.go": `package use

import "testing"

func TestFull(t *testing.T) {
	if !Full(3) || Full(2) {
		t.Fatal("Full")
	}
}
`,
		"new/plain/plain.go": `package plain

func Less(a, b int) bool { return a < b }
`,
		"new/plain/plain_test.go": `package plain

import "testing"

func TestLess(t *testing.T) {
	if !Less(1, 2) || Less(2, 1) || Less(1, 1) {
		t.Fatal("Less")
	}
}
`,
		"new/e2e/e2e_test.go": `package e2e

import (
	"testing"

	"example.com/old/h"
)

func TestSmall(t *testing.T) {
	if h.Big(2) {
		t.Fatal("Big(2)")
	}
}
`,
	}
	for name, src := range oldModule {
		files["old/"+name] = src
	}
	return files
}

// TestRunOldLangWorkspace checks a workspace with an old and a newer module, without and with
// --cross-package: test binaries of the newer module that contain packages of the old one, and one that
// does not, which has to be built as without the old module.
func TestRunOldLangWorkspace(t *testing.T) {
	const h, p = "example.com/old/h", "example.com/old/p"
	built := map[string][]string{p: {h, p}, "example.com/new/use": {p}, "example.com/new/plain": nil}
	// The results of the comparisons outside of p: KilledBy, or the verdict if no test detects the mutant.
	want := map[string]string{
		"new/use/use.go:5:>=→<": "TestFull", "new/use/use.go:5:>=→<=": "TestFull", "new/use/use.go:5:>=→>": "TestFull",
		"new/use/use.go:5:>=→==": "Survived", "new/use/use.go:5:>=→!=": "TestFull",
		"new/plain/plain.go:3:<→<=": "TestLess", "new/plain/plain.go:3:<→>": "TestLess", "new/plain/plain.go:3:<→>=": "TestLess",
		"new/plain/plain.go:3:<→==": "TestLess", "new/plain/plain.go:3:<→!=": "TestLess",
		"old/h/h.go:5:>→>=": "NoCoverage", "old/h/h.go:5:>→<": "NoCoverage", "old/h/h.go:5:>→<=": "NoCoverage",
		"old/h/h.go:5:>→==": "NoCoverage", "old/h/h.go:5:>→!=": "NoCoverage",
	}
	crossBuilt := maps.Clone(built)
	crossBuilt["example.com/new/e2e"] = []string{h, p}
	crossWant := maps.Clone(want)
	maps.Copy(crossWant, map[string]string{
		"old/h/h.go:5:>→>=": "Survived", "old/h/h.go:5:>→==": p + ".TestBig",
		"old/h/h.go:5:>→<": "example.com/new/e2e.TestSmall", "old/h/h.go:5:>→<=": "example.com/new/e2e.TestSmall",
		"old/h/h.go:5:>→!=": "example.com/new/e2e.TestSmall",
	})
	for _, tt := range []struct {
		name  string
		cross bool
		want  map[string]string
		built map[string][]string
	}{
		{"own tests", false, want, built},
		{"cross-package", true, crossWant, crossBuilt},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parallelRun(t)
			got, built := runOldLang(t, oldWorkspace(), tt.cross, "./old/...", "./new/...")
			checkOldP(t, got, "old/")
			for k, w := range tt.want {
				r, ok := got[k]
				if !ok {
					t.Errorf("no mutant %s", k)
				} else if s := r.Status.String(); s != w && r.KilledBy != w {
					t.Errorf("%s: %s(%s), want %s", k, s, r.KilledBy, w)
				}
			}
			if !maps.EqualFunc(built, tt.built, slices.Equal) {
				t.Errorf("built with a newer language version: %v, want %v", built, tt.built)
			}
		})
	}
}

// TestBuildOldLang checks that the packages of an old module do not compile without the language version
// that the runner passes, and that they do with it.
func TestBuildOldLang(t *testing.T) {
	parallelRun(t)
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	dir, tmp := t.TempDir(), t.TempDir()
	writeModule(t, dir, oldModule)
	pkgs, err := instrument.Load(dir, []string{"./..."})
	if err != nil {
		t.Fatal(err)
	}
	in, err := instrument.New(pkgs, instrument.Options{Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	b := &builder{dir: dir, tmp: tmp, in: in, excluded: map[int]string{}, tc: realToolchain{}}
	if err := b.regenerate(); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(tmp, "p.test.exe")
	if out, err := Build(t.Context(), dir, "example.com/old/p", b.overlay, nil, bin); !errors.Is(err, errBuildFailed) || !strings.Contains(out, "requires go1.18") {
		t.Errorf("without the language version: err = %v, want a failed build that requires go1.18\n%s", err, out)
	}
	if out, err := Build(t.Context(), dir, "example.com/old/p", b.overlay, in.OldPackages(), bin); err != nil {
		t.Errorf("with the language version: %v\n%s", err, out)
	}
}

// TestBuildArgs checks that builds without packages of old modules have no additional flags, and that
// the others name each package.
func TestBuildArgs(t *testing.T) {
	for _, tt := range []struct {
		old  []string
		want []string
	}{
		{nil, []string{"test", "-c", "-o", "out", "-overlay=overlay.json", "example.com/new"}},
		{[]string{"example.com/a", "example.com/b"}, []string{"test", "-c", "-o", "out", "-overlay=overlay.json", "-vet=off",
			"-gcflags=example.com/a=-lang=go1.18", "-gcflags=example.com/b=-lang=go1.18", "example.com/new"}},
	} {
		if got := buildArgs("example.com/new", "overlay.json", tt.old, "out"); !slices.Equal(got, tt.want) {
			t.Errorf("%v:\n got %q\nwant %q", tt.old, got, tt.want)
		}
	}
}

// TestOldPkgsNone checks that nothing is looked up for a run without packages of old modules.
func TestOldPkgsNone(t *testing.T) {
	dir := t.TempDir()
	writeModule(t, dir, namedBoolModule)
	f := newFake(namedBoolWorld())
	f.list = func(context.Context, string, []string) ([]byte, error) {
		t.Error("ran go list")
		return nil, nil
	}
	pkgs, err := f.load(dir, []string{"./..."})
	if err != nil {
		t.Fatal(err)
	}
	in, err := instrument.New(pkgs, instrument.Options{Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	b := &builder{dir: dir, in: in, tc: f}
	if got, err := b.oldPkgs(t.Context(), "example.com/nb"); err != nil || got != nil {
		t.Errorf("got %v, %v, want none", got, err)
	}
}
