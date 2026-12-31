package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/instrument"
)

// firstBigModule is a module with a site whose infection depends on the map order. A two-element
// map filled with y first and x second is almost always iterated from y in natural order, and the
// function returns at y, so the value of x does not reach the site. v > 10 → v != 10 changes the
// value only for x (5), so recordings in natural order mostly see no infection, while an evaluation
// launch fails now and then (when the iteration starts from x).
var firstBigModule = map[string]string{
	"go.mod": "module example.com/firstbig\n\ngo 1.23\n",
	"f.go": `package firstbig

func FirstBig(m map[string]int) string {
	for k, v := range m {
		if v > 10 {
			return k
		}
	}
	return ""
}

func Pos(x int) bool { return x > 0 }
`,
	"f_test.go": `package firstbig

import "testing"

func TestFirstBig(t *testing.T) {
	m := map[string]int{}
	m["y"] = 20
	m["x"] = 5
	if got := FirstBig(m); got != "y" {
		t.Fatalf("FirstBig = %q", got)
	}
}

func TestPos(t *testing.T) {
	if !Pos(1) || Pos(0) {
		t.Fatal("Pos")
	}
}
`,
}

// TestRunMapOrderFirstBig checks that v > 10 → v != 10, which infects only with the value of x that
// rarely reaches the site in natural order, is not treated as uninfected while recording (not
// marked Uninfected) and that its tests are run, because recording also iterates map ranges in
// ascending and descending key order. With natural-order recordings only, the test was left out
// whenever both natural-order recordings started from y (about 77% of the time). keepFast is turned
// off so that the test is not kept just because it is fast. TestPos reaches no map range, so its
// two natural-order passes write no map line and its passes with a varied order are skipped (4
// recording passes for TestFirstBig, 2 for TestPos).
func TestRunMapOrderFirstBig(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go build")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, firstBigModule)
	for i := range 3 {
		rep, err := Run(context.Background(), Config{Parallel: testParallel, Mutators: rorOnly, Dir: dir, keepFast: -1})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, r := range rep.Results {
			if !strings.HasSuffix(r.Scope, " FirstBig") || r.Replacement != "!=" {
				continue
			}
			found = true
			if r.Uninfected || r.Status != Killed && r.Status != Survived {
				t.Errorf("run %d: v > 10 → v != 10 is %s, Uninfected %v; want Survived or Killed from actual runs", i+1, r.Status, r.Uninfected)
			}
		}
		if !found {
			t.Fatalf("no mutant v > 10 → v != 10")
		}
		if rep.RecordRuns != recordPasses+2 || rep.RecordSkips != 2 {
			t.Errorf("recording runs %d, skipped %d; want %d and 2 (4 for TestFirstBig, 2 for TestPos)", rep.RecordRuns, rep.RecordSkips, recordPasses+2)
		}
	}
}

// callerModule is a module with a test that looks at the name of the calling function. Wrapping a
// map range turns its body into a function (each-range1), so TestCaller fails only when the range
// is wrapped.
var callerModule = map[string]string{
	"go.mod": "module example.com/caller\n\ngo 1.23\n",
	"c.go": `package caller

func each(m map[string]int, f func(string)) {
	for k := range m {
		f(k)
	}
}

func Pos(x int) bool { return x > 0 }
`,
	"c_test.go": `package caller

import (
	"runtime"
	"testing"
)

func TestCaller(t *testing.T) {
	each(map[string]int{"a": 1}, func(string) {
		pc, _, _, _ := runtime.Caller(1)
		if name := runtime.FuncForPC(pc).Name(); name != "example.com/caller.each" {
			t.Fatalf("caller = %s", name)
		}
	})
}

func TestPos(t *testing.T) {
	if !Pos(1) || Pos(0) {
		t.Fatal("Pos")
	}
}
`,
}

// TestRunMapRangeFallback checks that, if the baseline run fails only when map ranges are wrapped,
// the package is unwrapped and rebuilt, and evaluation goes on with a warning instead of stopping.
func TestRunMapRangeFallback(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go build")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, callerModule)
	rep, err := Run(context.Background(), Config{Parallel: testParallel, Mutators: rorOnly, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Count(Killed) == 0 {
		t.Errorf("no mutant of Pos was detected: %+v", rep.Results)
	}
	want := "example.com/caller: the tests failed with no mutant active when map ranges were wrapped, so the test binary was rebuilt without wrapping example.com/caller's map ranges"
	if len(rep.Warnings) != 1 || !strings.HasPrefix(rep.Warnings[0], want) {
		t.Errorf("warnings = %q, want one that starts with %q", rep.Warnings, want)
	}
}

// unwrapTC is the toolchain for testing unwrapMapRanges. When it builds a switch binary, it
// remembers whether any file in the overlay wraps a map range. A baseline run fails if the binary
// is wrapped, or always if always is set. No other method is called (the embedded nil toolchain
// would panic).
type unwrapTC struct {
	toolchain
	always  bool
	wrapped map[string]bool // binary → whether it was wrapped
	builds  []bool          // wrapping of each build
	// flaky is the number of remaining baseline runs that fail regardless of wrapping. failBuild
	// makes the build fail (not with a compile error).
	flaky     int
	failBuild bool
	// onBaseline, if set, is called on every baseline run with the binary that is run.
	onBaseline func(bin string)
}

func (u *unwrapTC) buildSwitch(_ context.Context, _, _, overlay string, _ []string, out string) (string, error) {
	if u.failBuild {
		return "", fmt.Errorf("fake build failure")
	}
	b, err := os.ReadFile(overlay)
	if err != nil {
		return "", err
	}
	var o struct{ Replace map[string]string }
	if err := json.Unmarshal(b, &o); err != nil {
		return "", err
	}
	seq := false
	for _, dst := range o.Replace {
		src, err := os.ReadFile(dst)
		if err != nil {
			return "", err
		}
		seq = seq || strings.Contains(string(src), "_gomutator_seq(")
	}
	u.wrapped[out] = seq
	u.builds = append(u.builds, seq)
	return "", nil
}

func (u *unwrapTC) baseline(_ context.Context, bin, _ string, _ []string) (time.Duration, error) {
	if u.onBaseline != nil {
		u.onBaseline(bin)
	}
	if u.flaky > 0 {
		u.flaky--
		return 0, fmt.Errorf("%w: exit status 1\n--- FAIL: TestF (0.00s)%w", errBaselineFailed, fakeExit{})
	}
	if u.always || u.wrapped[bin] {
		return 0, fmt.Errorf("%w: exit status 1\n--- FAIL: TestF (0.00s)%w", errBaselineFailed, fakeExit{})
	}
	return time.Millisecond, nil
}

// TestUnwrapMapRanges checks that, when the baseline run fails, the map ranges of the test source's
// package are unwrapped and the binary is rebuilt. If it then passes, the ranges stay unwrapped and
// a warning is recorded. If it still fails (wrapping is not the cause), the wrapping and the binary
// are restored, so that packages built later do not silently lose their wrapping.
func TestUnwrapMapRanges(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go list")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, map[string]string{
		"go.mod":    "module example.com/unwrap\n\ngo 1.23\n",
		"u.go":      "package unwrap\n\nfunc F(m map[int]int) int {\n\tn := 0\n\tfor k := range m {\n\t\tif k > 0 {\n\t\t\tn++\n\t\t}\n\t}\n\treturn n\n}\n",
		"u_test.go": "package unwrap\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) {\n\tif F(map[int]int{1: 1}) != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
	})
	pkgs, err := instrument.Load(dir, []string{"./..."})
	if err != nil {
		t.Fatal(err)
	}
	for _, always := range []bool{false, true} {
		in, err := instrument.New(pkgs, instrument.Options{Mutators: rorOnly})
		if err != nil {
			t.Fatal(err)
		}
		tmp := t.TempDir()
		tc := &unwrapTC{always: always, wrapped: map[string]bool{"orig": true}}
		b := &builder{dir: dir, tmp: tmp, in: in, excluded: map[int]string{}, tc: tc}
		if err := b.regenerate(); err != nil {
			t.Fatal(err)
		}
		e := &runEnv{tmp: tmp, b: b, tc: tc, rep: &Report{}}
		s := &testSource{path: "example.com/unwrap", dir: dir, bin: "orig"}
		err = e.baseline(context.Background(), s)
		if !always {
			if err != nil || !s.baselined || !strings.Contains(s.bin, "nomap0") || in.MapRanges() != 0 || len(b.mapWarnings) != 1 {
				t.Errorf("fails because of wrapping: err %v, bin %s, remaining wrapped ranges %d, warnings %q", err, s.bin, in.MapRanges(), b.mapWarnings)
			}
			continue
		}
		if err == nil || s.baselineErr == nil || s.bin != "orig" || in.MapRanges() != 1 || len(b.mapWarnings) != 0 {
			t.Errorf("fails regardless of wrapping: err %v, bin %s, remaining wrapped ranges %d, warnings %q", err, s.bin, in.MapRanges(), b.mapWarnings)
		}
		// The rebuild is unwrapped, and the overlay wraps again after the wrapping is restored.
		if !slices.Equal(tc.builds, []bool{false}) {
			t.Errorf("wrapping of the builds = %v, want [false]", tc.builds)
		}
		if _, err := tc.buildSwitch(context.Background(), dir, s.path, b.overlay, nil, "after"); err != nil || !tc.wrapped["after"] {
			t.Errorf("the restored overlay does not wrap (err %v)", err)
		}
	}
}

// newUnwrapEnv loads the module in files and returns a runEnv for testing unwrapMapRanges.
func newUnwrapEnv(t *testing.T, files map[string]string, tc *unwrapTC) (*runEnv, *instrument.Instrumenter, string) {
	t.Helper()
	dir := t.TempDir()
	writeModule(t, dir, files)
	pkgs, err := instrument.Load(dir, []string{"./..."})
	if err != nil {
		t.Fatal(err)
	}
	in, err := instrument.New(pkgs, instrument.Options{Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	b := &builder{dir: dir, tmp: tmp, in: in, excluded: map[int]string{}, tc: tc}
	if err := b.regenerate(); err != nil {
		t.Fatal(err)
	}
	return &runEnv{tmp: tmp, b: b, tc: tc, rep: &Report{}}, in, dir
}

var unwrapModule = map[string]string{
	"go.mod":    "module example.com/unwrap\n\ngo 1.23\n",
	"u.go":      "package unwrap\n\nfunc F(m map[int]int) int {\n\tn := 0\n\tfor k := range m {\n\t\tif k > 0 {\n\t\t\tn++\n\t\t}\n\t}\n\treturn n\n}\n",
	"u_test.go": "package unwrap\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) {\n\tif F(map[int]int{1: 1}) != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
}

// TestUnwrapMapRangesFlaky checks that baseline runs that fail regardless of wrapping are not blamed
// on wrapping, and do not stop the run either, if the tests then pass. After one failure, the same
// binary is just run again. After two, the unwrapped binary passes, and so does the wrapped one when
// it is run once more: the wrapping and the binary are restored. Both are remembered for the warning
// about tests that do not do the same in every launch, and the time comes from the run that passed.
func TestUnwrapMapRangesFlaky(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go list")
	}
	parallelRun(t)
	for i, want := range []string{"orig orig", "orig orig nomap0 orig"} {
		flaky := i + 1
		var bins []string
		tc := &unwrapTC{flaky: flaky, wrapped: map[string]bool{"orig": false}, onBaseline: func(bin string) {
			if strings.Contains(bin, "nomap0") {
				bin = "nomap0"
			}
			bins = append(bins, bin)
		}}
		e, in, dir := newUnwrapEnv(t, unwrapModule, tc)
		s := &testSource{path: "example.com/unwrap", dir: dir, bin: "orig"}
		err := e.baseline(context.Background(), s)
		if err != nil || !s.baselined || s.took != time.Millisecond || s.baselineErr != nil || s.baselineWarning != "" || s.bin != "orig" || in.MapRanges() != 1 || len(e.b.mapWarnings) != 0 || s.behavior("").discarded != 1 {
			t.Errorf("%d failures: err %v, passed %v, time %v, bin %s, remaining wrapped ranges %d, warnings %q, discarded %d", flaky, err, s.baselined, s.took, s.bin, in.MapRanges(), e.b.mapWarnings, s.behavior("").discarded)
		}
		if got := strings.Join(bins, " "); got != want {
			t.Errorf("%d failures: baseline runs of %q, want %q", flaky, got, want)
		}
	}
}

// TestUnwrapMapRangesBuildFails checks that, when the unwrapped build fails (not with a compile
// error), this is not remembered as a test failure (s.baselineErr is not kept), the wrapping and
// the binary are restored, and an error is returned. If it were remembered, Run would mistake a
// build failure or a cancellation for tests that fail with no mutant active, and produce results
// without the tests that fail alone.
func TestUnwrapMapRangesBuildFails(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go list")
	}
	parallelRun(t)
	tc := &unwrapTC{failBuild: true, wrapped: map[string]bool{"orig": true}}
	e, in, dir := newUnwrapEnv(t, unwrapModule, tc)
	s := &testSource{path: "example.com/unwrap", dir: dir, bin: "orig"}
	err := e.baseline(context.Background(), s)
	if err == nil || s.baselineErr != nil || s.baselineWarning != "" || s.bin != "orig" || in.MapRanges() != 1 {
		t.Errorf("build failure: err %v, remembered error %v, bin %s, remaining wrapped ranges %d", err, s.baselineErr, s.bin, in.MapRanges())
	}
}

// TestUnwrapMapRangesStaleBin checks the case where the map ranges of every package were unwrapped
// for another test source, and the binary of a test source built before that (still wrapped) then
// fails because of wrapping: it is rebuilt with the current overlay and checked again. There is
// nothing left to unwrap, so the source used to be dropped as one that fails with no mutant active.
func TestUnwrapMapRangesStaleBin(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go list")
	}
	parallelRun(t)
	files := map[string]string{
		"go.mod":      "module example.com/stale\n\ngo 1.23\n",
		"p/p.go":      "package p\n\nfunc F(m map[int]int) int {\n\tn := 0\n\tfor k := range m {\n\t\tif k > 0 {\n\t\t\tn++\n\t\t}\n\t}\n\treturn n\n}\n",
		"a/a.go":      "package a\n\nimport \"example.com/stale/p\"\n\nfunc A() int { return p.F(map[int]int{1: 1}) }\n",
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n\tif A() != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
		"b/b.go":      "package b\n\nimport \"example.com/stale/p\"\n\nfunc B() int { return p.F(map[int]int{1: 1}) }\n",
		"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) {\n\tif B() != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
	}
	tc := &unwrapTC{wrapped: map[string]bool{"binA": true, "binB": true}}
	e, in, dir := newUnwrapEnv(t, files, tc)
	a := &testSource{path: "example.com/stale/a", dir: dir, bin: "binA", index: 1}
	b := &testSource{path: "example.com/stale/b", dir: dir, bin: "binB", index: 2}
	if err := e.baseline(context.Background(), a); err != nil || !a.baselined || in.MapRanges() != 0 {
		t.Fatalf("a: err %v, passed %v, remaining wrapped ranges %d", err, a.baselined, in.MapRanges())
	}
	if err := e.baseline(context.Background(), b); err != nil || !b.baselined || b.bin == "binB" {
		t.Errorf("b: err %v, passed %v, bin %s", err, b.baselined, b.bin)
	}
}

// recoverModule is a module where the body of a map range inside a deferred function calls recover
// directly. Wrapping would turn the body into another function, so recover would return nil and the
// panic would escape. The mutants of b != 0 divide by 0 and panic, but the original code recovers
// and returns -1, and the test does not look at the result, so Survived is correct for all of them.
var recoverModule = map[string]string{
	"go.mod": "module example.com/rec\n\ngo 1.23\n",
	"r.go": `package rec

var hooks = map[string]func(any){"log": func(any) {}}

func Safe(a, b int) (r int) {
	defer func() {
		for _, h := range hooks {
			if e := recover(); e != nil {
				h(e)
				r = -1
			}
		}
	}()
	if b != 0 {
		return a / b
	}
	return 0
}
`,
	"r_test.go": `package rec

import "testing"

func TestSafe(t *testing.T) {
	Safe(1, 0)
}
`,
}

// TestRunMapRangeRecover checks with the real go that a map range whose body calls recover directly
// is not wrapped (wrapping would break the recover and increase Killed, without showing in the
// baseline run).
func TestRunMapRangeRecover(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go build")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, recoverModule)
	rep, err := Run(context.Background(), Config{Parallel: testParallel, Mutators: rorOnly, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range rep.Results {
		if r.Pos.Line != 14 {
			continue
		}
		n++
		if r.Status != Survived {
			t.Errorf("b != 0 → b %s 0 = %s, want Survived (recovers and returns -1)", r.Replacement, r.Status)
		}
	}
	if n == 0 {
		t.Fatalf("no mutants of b != 0 (%d in total)", len(rep.Results))
	}
}

// TestUnwrapMapRangesUndoFails checks that, if writing the overlay fails while the wrapping is
// being restored because the unwrapped binary failed too, an error is returned and this is not
// remembered as a test failure (s.baselineErr is not kept).
func TestUnwrapMapRangesUndoFails(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go list")
	}
	parallelRun(t)
	tc := &unwrapTC{always: true, wrapped: map[string]bool{"orig": true}}
	e, _, dir := newUnwrapEnv(t, unwrapModule, tc)
	// After the unwrapped binary has run, put the output directory below a file, so that writing
	// the overlay fails during the restore.
	block := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(block, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	tc.onBaseline = func(bin string) {
		if strings.Contains(bin, "nomap") {
			e.b.tmp = filepath.Join(block, "sub")
		}
	}
	s := &testSource{path: "example.com/unwrap", dir: dir, bin: "orig"}
	err := e.baseline(context.Background(), s)
	if err == nil || s.baselineErr != nil || s.baselineWarning != "" || s.bin != "orig" {
		t.Errorf("failure while restoring: err %v, remembered error %v, bin %s", err, s.baselineErr, s.bin)
	}
}
