package runner

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// This file tests the map order of the launches with a mutant active (testSource.orders): which orders a test is
// run in, and that the verdict is the same each time.

// wrappedModule is contendedModule with a map range that is wrapped (go1.23 or later), so that the map order can
// matter.
var wrappedModule = map[string]string{
	"go.mod": "module example.com/con\n\ngo 1.23\n",
	"con.go": contendedModule["con.go"] + `
func Len(m map[string]int) (n int) {
	for range m {
		n++
	}
	return n
}
`,
	"con_test.go": contendedModule["con_test.go"],
}

// orderLaunches returns "tests:order" for each launch of the mutant name, in launch order.
func (f *fakeToolchain) orderLaunches(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.runs {
		if fn, _, _ := strings.Cut(r.name, " "); fn+" "+r.name[strings.LastIndex(r.name, ":")+1:] == name {
			out = append(out, r.tests+":"+cmp.Or(r.order, "natural"))
		}
	}
	return strings.Join(out, " ")
}

// TestRunMapOrder checks in which map orders the tests run with a mutant, that a failure is confirmed in the same
// order, and that an order in which a test does not pass anyway is not used.
func TestRunMapOrder(t *testing.T) {
	test := func(name string, set func(f *fakeTest)) *fakeTest {
		f := &fakeTest{name: name, covers: []string{"Pos"}, weak: true}
		if set != nil {
			set(f)
		}
		return f
	}
	noMap := func(f *fakeTest) { f.noMap = true }
	fails := func(orders ...string) func(f *fakeTest) {
		return func(f *fakeTest) {
			f.failsIn = map[string][]string{}
			for _, o := range orders {
				f.failsIn[o] = []string{batchMutant}
			}
		}
	}
	broken := func(orders ...string) func(f *fakeTest) { return func(f *fakeTest) { f.brokenIn = orders } }
	descNote := func(text string) string {
		return ", may detect them only sometimes: 1:\n  con.go:3:33 ROR > → >= in func Pos (" + text + ")"
	}
	const notSame = "the test itself may not do the same each time (iteration order of a map, time, random numbers):\n  "
	for _, tt := range []struct {
		name     string
		tests    []*fakeTest
		noInf    bool
		launches string
		want     string // verdict(KilledBy)
		warning  string // the end of the only warning; empty if there is none
	}{
		{"no range is reached", []*fakeTest{test("TestA", noMap), test("TestB", noMap)}, false,
			"TestA,TestB:asc", "Survived()", ""},
		// Only the tests that reach a range run in the other order too.
		{"one test reaches a range", []*fakeTest{test("TestA", nil), test("TestB", noMap)}, false,
			"TestA,TestB:asc TestA:desc", "Survived()", ""},
		{"fails in ascending order", []*fakeTest{test("TestA", fails("asc")), test("TestB", noMap)}, false,
			"TestA,TestB:asc TestA:asc", "Killed(TestA)", ""},
		{"fails in both orders", []*fakeTest{test("TestA", fails("asc", "desc"))}, false, "TestA:asc TestA:asc", "Killed(TestA)", ""},
		{"fails in descending order", []*fakeTest{test("TestA", fails("desc"))}, false,
			"TestA:asc TestA:desc TestA:desc", "Killed(TestA)", descNote("Killed by TestA")},
		{"fails in descending order, in a batch", []*fakeTest{test("TestA", nil), test("TestB", fails("desc")), test("TestC", noMap)}, false,
			"TestA,TestB,TestC:asc TestA,TestB:desc TestB:desc", "Killed(TestB)", descNote("Killed by TestB")},
		// The natural order is not used, so what the test does in it does not matter.
		{"fails in natural order", []*fakeTest{test("TestA", fails("natural"))}, false, "TestA:asc TestA:desc", "Survived()", ""},
		// One failure is not enough, and it is checked in the order in which it happened.
		{"fails once in descending order", []*fakeTest{test("TestA", func(f *fakeTest) { f.script = map[string]string{batchMutant: "PF"} })}, false,
			"TestA:asc TestA:desc TestA:desc TestA:desc TestA:desc", "Survived()", notSame + "TestA (1 time)"},
		{"fails once in ascending order", []*fakeTest{test("TestA", func(f *fakeTest) { f.script = map[string]string{batchMutant: "F"} })}, false,
			"TestA:asc TestA:asc TestA:asc TestA:asc TestA:desc", "Survived()", notSame + "TestA (1 time)"},
		// With no mutant active, the test does not pass in these orders either, so that does not detect anything.
		{"broken in ascending order", []*fakeTest{test("TestA", broken("asc")), test("TestB", noMap)}, false,
			"TestA:desc TestB:asc", "Survived()", ""},
		{"broken in descending order", []*fakeTest{test("TestA", broken("desc")), test("TestB", nil)}, false,
			"TestA,TestB:asc TestB:desc", "Survived()", ""},
		{"broken in both orders", []*fakeTest{test("TestA", broken("asc", "desc"))}, false, "TestA:natural", "Survived()", ""},
		{"broken in both orders, and detects the mutant", []*fakeTest{test("TestA", func(f *fakeTest) { broken("asc", "desc")(f); fails("natural")(f) })}, false,
			"TestA:natural TestA:natural", "Killed(TestA)", ""},
		// The test did not pass in ascending order, so nothing is known about the mutant there.
		{"broken in ascending order, and detects the mutant", []*fakeTest{test("TestA", func(f *fakeTest) { broken("asc")(f); fails("desc")(f) })}, false,
			"TestA:desc TestA:desc", "Killed(TestA)", ""},
		// Without recordings, it is not known which tests reach a range, so all run in both orders.
		{"--no-infection", []*fakeTest{test("TestA", nil), test("TestB", noMap)}, true, "TestA,TestB:asc TestA,TestB:desc", "Survived()", ""},
		{"--no-infection, fails in descending order", []*fakeTest{test("TestA", fails("desc"))}, true,
			"TestA:asc TestA:desc TestA:desc", "Killed(TestA)", descNote("Killed by TestA")},
		{"--no-infection, broken in ascending order", []*fakeTest{test("TestA", broken("asc"))}, true, "TestA:desc", "Survived()", ""},
		{"--no-infection, broken in both orders", []*fakeTest{test("TestA", broken("asc", "desc"))}, true, "TestA:natural", "Survived()", ""},
		// All tests together, because TestB fails alone.
		{"together", []*fakeTest{test("TestA", noMap), test("TestB", func(f *fakeTest) { f.alone = true })}, false,
			"TestA:asc *:asc *:desc", "Survived()", "\n  TestB"},
		{"together, broken in descending order", []*fakeTest{test("TestA", noMap), test("TestB", func(f *fakeTest) { f.alone = true; broken("desc")(f) })}, false,
			"TestA:asc *:asc", "Survived()", "\n  TestB"},
		{"together, broken in both orders", []*fakeTest{test("TestA", noMap), test("TestB", func(f *fakeTest) { f.alone = true; broken("asc", "desc")(f) })}, false,
			"TestA:asc *:natural", "Survived()", "\n  TestB"},
	} {
		for _, parallel := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s, parallel %d", tt.name, parallel), func(t *testing.T) {
				parallelRun(t)
				var tests []*fakeTest
				for _, f := range tt.tests {
					c := *f
					tests = append(tests, &c)
				}
				c := newFakeEnv(t, wrappedModule, map[string][]*fakeTest{contendedPkg: tests})
				c.cacheDir = ""
				cfg := c.config()
				cfg.Parallel, cfg.NoInfection = parallel, tt.noInf
				rep, got := c.runConfig(cfg)
				r := byName(got)[batchMutant]
				if v := fmt.Sprintf("%s(%s)", r.Status, r.KilledBy); v != tt.want {
					t.Errorf("got %s, want %s", v, tt.want)
				}
				want := tt.launches
				if parallel > 1 && tt.name == "fails once in descending order" {
					// Its pass in ascending order was made while others were running, which now counts.
					want += " TestA:asc TestA:desc"
				}
				if l := c.f.orderLaunches(batchMutant); l != want {
					t.Errorf("launches:\n got %s\nwant %s", l, want)
				}
				if tt.warning == "" && len(rep.Warnings) != 0 || tt.warning != "" && (len(rep.Warnings) != 1 || !strings.HasSuffix(rep.Warnings[0], tt.warning)) {
					t.Errorf("warnings %q, want only one that ends with %q (none if empty)", rep.Warnings, tt.warning)
				}
			})
		}
	}
}

// TestRunMapOrderTogether checks the warning about a mutant that only all tests together detect in descending
// order, and that these orders are checked with no mutant active just once.
func TestRunMapOrderTogether(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, wrappedModule, map[string][]*fakeTest{contendedPkg: {
		{name: "TestA", covers: []string{"Pos"}, weak: true, alone: true, failsIn: map[string][]string{"desc": {batchMutant}}},
		{name: "TestB"},
	}})
	c.cacheDir = ""
	rep, got := c.run()
	if r := byName(got)[batchMutant]; r.Status != Killed || r.KilledBy != "TestA" {
		t.Errorf("%s(%s), want Killed(TestA)", r.Status, r.KilledBy)
	}
	if l := c.f.orderLaunches(batchMutant); l != "*:asc *:desc *:desc" {
		t.Errorf("launches %s", l)
	}
	if len(rep.Warnings) != 2 || !strings.HasSuffix(rep.Warnings[1], "in func Pos (Killed by all tests together)") {
		t.Errorf("warnings %q", rep.Warnings)
	}
	all := map[string]int{}
	for _, b := range c.f.baselines {
		if b.args == "" {
			all[b.order]++
		}
	}
	if want := map[string]int{"": 1, "asc": 1, "desc": 1}; !reflect.DeepEqual(all, want) {
		t.Errorf("runs of all tests with no mutant active, by order: %v, want %v", all, want)
	}
}

// TestRunMapOrderCached checks that the warning about a mutant detected only in descending order comes back when
// the result is reused.
func TestRunMapOrderCached(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, wrappedModule, map[string][]*fakeTest{contendedPkg: {
		{name: "TestA", covers: []string{"Pos"}, weak: true, failsIn: map[string][]string{"desc": {batchMutant}}},
	}})
	first, _ := c.run()
	if len(first.Warnings) != 1 || !strings.Contains(first.Warnings[0], "only with one iteration order of a map") {
		t.Fatalf("warnings %q, want one about the order", first.Warnings)
	}
	again, got := c.run()
	if r := byName(got)[batchMutant]; again.TestRuns != 0 || !r.Reused || r.Status != Killed {
		t.Errorf("second run: %d launches, %s, Reused %v; want the Killed to be reused", again.TestRuns, r.Status, r.Reused)
	}
	if !slices.Equal(again.Warnings, first.Warnings) {
		t.Errorf("second run: warnings %q, want %q", again.Warnings, first.Warnings)
	}
}

// TestDescOnlyWarning checks that the warning only names mutants that are detected in the end, and not too many.
func TestDescOnlyWarning(t *testing.T) {
	result := func(st Status, test string) MutantResult { return MutantResult{Status: st, descOnly: test} }
	if w := descOnlyWarning("p", []MutantResult{result(Killed, ""), result(Survived, "TestA"), result(Pending, "TestA")}); w != "" {
		t.Errorf("nothing detected only in descending order: %q, want no warning", w)
	}
	w := descOnlyWarning("p", append(make([]MutantResult, 3), slices.Repeat([]MutantResult{result(Timeout, "TestA")}, maxListed+2)...))
	if lines := strings.Split(w, "\n"); !strings.HasSuffix(lines[0], ": 7:") || len(lines) != 1+maxListed+1 || !strings.HasSuffix(lines[1], "(Timeout by TestA)") || lines[maxListed+1] != "  and 2 more" {
		t.Errorf("got %q", w)
	}
}

// TestRunMapOrderLimits checks that the limits leave room for sorting the keys, which takes much longer than
// ranging over a large map in natural order.
func TestRunMapOrderLimits(t *testing.T) {
	parallelRun(t)
	const sorting = 10 * time.Second
	for _, noInf := range []bool{false, true} {
		c := newFakeEnv(t, wrappedModule, map[string][]*fakeTest{contendedPkg: {
			{name: "TestA", covers: []string{"Pos"}, weak: true, took: 10 * time.Millisecond, sortTime: sorting},
			{name: "TestB", covers: []string{"Pos"}, weak: true, took: 10 * time.Millisecond, noMap: true},
			{name: "TestC", covers: []string{"Pos"}, weak: true, alone: true},
		}})
		c.cacheDir, c.isolate = "", true
		cfg := c.config()
		cfg.NoInfection = noInf
		_, got := c.runConfig(cfg)
		if r := byName(got)[batchMutant]; r.Status != Survived {
			t.Errorf("--no-infection %v: %s, want Survived", noInf, r.Status)
		}
		want := map[string]time.Duration{
			"TestA": 3*(10*time.Millisecond+sorting) + 5*time.Second,
			"TestB": 3*10*time.Millisecond + 5*time.Second,
			"*":     3*(fakeBaselineTime+sorting) + 5*time.Second,
		}
		for _, r := range c.f.runs {
			if r.limit != want[r.tests] {
				t.Errorf("--no-infection %v: %s: limit %v, want %v", noInf, r.tests, r.limit, want[r.tests])
			}
		}
	}
}

// mapOrderModule has the same loop twice. With v > 10 → v != 10, it returns the key that comes first. TestAsc then
// fails if the keys come in ascending order, and TestDesc if they come in descending order, so in the natural
// order, each detects the mutant about every other time.
var mapOrderModule = map[string]string{
	"go.mod": "module example.com/order\n\ngo 1.23\n",
	"o.go": `package order

func Asc(m map[string]int) string {
	for k, v := range m {
		if v > 10 {
			return k
		}
	}
	return ""
}

func Desc(m map[string]int) string {
	for k, v := range m {
		if v > 10 {
			return k
		}
	}
	return ""
}
`,
	"o_test.go": `package order

import "testing"

func TestAsc(t *testing.T) {
	if got := Asc(map[string]int{"a": 5, "b": 20}); got != "b" {
		t.Errorf("got %s", got)
	}
}

func TestDesc(t *testing.T) {
	if got := Desc(map[string]int{"a": 20, "b": 5}); got != "a" {
		t.Errorf("got %s", got)
	}
}
`,
}

// onceBuilt is a toolchain that builds each test binary once and then copies it, so that a test can evaluate the
// same mutants many times.
type onceBuilt struct {
	toolchain
	mu    *sync.Mutex
	built map[string]string // kind and package → binary
	dir   string
}

func (o onceBuilt) build(kind, out string, build func(out string) error) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	bin := o.built[kind]
	if bin == "" {
		bin = filepath.Join(o.dir, fmt.Sprintf("gm_%d.exe", len(o.built)))
		if err := build(bin); err != nil {
			return err
		}
		o.built[kind] = bin
	}
	src, err := os.Open(bin)
	if err != nil {
		return err
	}
	defer src.Close()
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	// A process that another run starts while dst is open would inherit it until it executes its binary. On Linux,
	// out cannot be executed until then ("text file busy").
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	dst, err := os.OpenFile(out, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		return err
	}
	return dst.Close()
}

func (o onceBuilt) buildCover(ctx context.Context, dir, pkgPath string, coverPkgs []string, out string) error {
	return o.build("cover "+pkgPath, out, func(out string) error { return o.toolchain.buildCover(ctx, dir, pkgPath, coverPkgs, out) })
}

func (o onceBuilt) buildSwitch(ctx context.Context, dir, pkgPath, overlay string, oldPkgs []string, out string) (string, error) {
	var msg string
	err := o.build("switch "+pkgPath, out, func(out string) (err error) {
		msg, err = o.toolchain.buildSwitch(ctx, dir, pkgPath, overlay, oldPkgs, out)
		return err
	})
	return msg, err
}

// TestRunMapOrderReal checks with real test binaries that the verdicts and warnings of mutants that depend on the
// map order are the same in 20 runs, which do not reuse any results.
func TestRunMapOrderReal(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, mapOrderModule)
	tools := onceBuilt{realToolchain{}, &sync.Mutex{}, map[string]string{}, t.TempDir()}
	type outcome struct {
		verdicts map[string]string
		warnings []string
	}
	outcomes := make([]outcome, 20)
	if err := forEach(testParallel, len(outcomes), func(i int) error {
		rep, err := Run(context.Background(), Config{Parallel: 2, Mutators: rorOnly, Dir: dir, NoInfection: i%2 == 1, tools: tools})
		if err != nil {
			return err
		}
		o := outcome{map[string]string{}, rep.Warnings}
		for _, r := range rep.Results {
			o.verdicts[mutantName(r.Mutant)] = fmt.Sprintf("%s(%s)", r.Status, r.KilledBy)
		}
		outcomes[i] = o
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for i, o := range outcomes {
		if a, d := o.verdicts["Asc >→!="], o.verdicts["Desc >→!="]; a != "Killed(TestAsc)" || d != "Killed(TestDesc)" {
			t.Errorf("run %d: %s and %s, want Killed(TestAsc) and Killed(TestDesc)", i+1, a, d)
		}
		if len(o.warnings) != 1 || !strings.Contains(o.warnings[0], "\n  o.go:14:8 ROR > → != in func Desc (Killed by TestDesc)") || strings.Contains(o.warnings[0], "func Asc") {
			t.Errorf("run %d: warnings %q, want one about Desc", i+1, o.warnings)
		}
		if !reflect.DeepEqual(o, outcomes[0]) {
			t.Errorf("run %d: %v\nrun 1: %v", i+1, o, outcomes[0])
		}
	}
}
