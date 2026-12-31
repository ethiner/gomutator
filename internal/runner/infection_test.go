package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/instrument"
	"github.com/ethiner/gomutator/internal/proctree"
)

// This file tests selecting tests by infection, using what the fake toolchain records.

// infModule is a module with two functions, Pos and Neg (10 mutants from ROR alone).
var infModule = map[string]string{
	"go.mod": "module example.com/inf\n\ngo 1.22\n",
	"inf.go": `package inf

func Pos(x int) bool { return x > 0 }

func Neg(x int) bool { return x < 0 }
`,
	"inf_test.go": `package inf

import "testing"

func TestA(t *testing.T) {}

func TestB(t *testing.T) {}

func TestC(t *testing.T) {}
`,
}

// infWorld is a world where TestA and TestB cover Pos and TestC covers Neg. TestA detects no mutant
// of Pos; TestB and TestC detect every mutant of the function they cover. Each test adds its own
// infection settings.
func infWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{
		"example.com/inf": {
			{name: "TestA", covers: []string{"Pos"}, weak: true},
			{name: "TestB", covers: []string{"Pos"}},
			{name: "TestC", covers: []string{"Neg"}},
		},
	}
}

// runsOf maps each mutant that was run, as "function original→replacement", to the tests that ran.
// Call it before takeRuns. The tests of each launch are joined with spaces in launch order (tests
// run together in one launch are joined with commas). The launches of one mutant happen one after
// another, so the order is deterministic.
func (f *fakeToolchain) runsOf() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for _, r := range f.firstRuns() {
		fn, rest, _ := strings.Cut(r.name, " ")
		_, op, _ := strings.Cut(rest, ":")
		k := fn + " " + op
		if out[k] != "" {
			out[k] += " "
		}
		out[k] += r.tests
	}
	return out
}

func byName(results map[string]MutantResult) map[string]MutantResult {
	out := map[string]MutantResult{}
	for _, r := range results {
		out[mutantName(r.Mutant)] = r
	}
	return out
}

// TestRunInfectionSelect checks that only infected tests run, that a mutant that infects no test
// becomes Survived without running and gets the mark, and that --no-infection runs all covering
// tests.
func TestRunInfectionSelect(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	// TestB would detect Pos >→>= if it ran, but is not infected by it (value unchanged while
	// recording). TestA is not infected by it either. Only TestA is not infected by Pos >→<. Only
	// TestA is not infected by Pos >→!=; TestB is infected by it but does not detect it (only TestB
	// runs, and the mutant is Survived).
	world["example.com/inf"][0].uninfected = []string{"Pos >→>=", "Pos >→<", "Pos >→!="}
	world["example.com/inf"][1].uninfected = []string{"Pos >→>="}
	world["example.com/inf"][1].survive = []string{"Pos >→!="}
	c := newFakeEnv(t, infModule, world)
	c.isolate = true
	c.cacheDir = ""

	rep, got := c.run()
	res := byName(got)
	runs := c.f.runsOf()
	if r := res["Pos >→>="]; r.Status != Survived || !r.Uninfected || !r.Narrowed || !slices.Equal(r.Tests, []string{"TestA", "TestB"}) {
		t.Errorf("Pos >→>=: %s, Uninfected %v, Narrowed %v, Tests %v; want Survived, true, true, [TestA TestB]", r.Status, r.Uninfected, r.Narrowed, r.Tests)
	}
	if _, ran := runs["Pos >→>="]; ran {
		t.Errorf("Pos >→>= was run")
	}
	if r := res["Pos >→<"]; r.Status != Killed || r.KilledBy != "TestB" || runs["Pos >→<"] != "TestB" || r.Uninfected || !r.Narrowed {
		t.Errorf("Pos >→<: %s(%s), ran %q, Uninfected %v, Narrowed %v; want Killed(TestB), TestB, false, true",
			r.Status, r.KilledBy, runs["Pos >→<"], r.Uninfected, r.Narrowed)
	}
	if r := res["Pos >→!="]; r.Status != Survived || runs["Pos >→!="] != "TestB" || !r.Narrowed || r.Uninfected {
		t.Errorf("Pos >→!=: %s, ran %q, Narrowed %v, Uninfected %v; want Survived, TestB, true, false (only some tests run)",
			r.Status, runs["Pos >→!="], r.Narrowed, r.Uninfected)
	}
	if r := res["Pos >→<="]; r.Status != Killed || runs["Pos >→<="] != "TestA TestB" {
		t.Errorf("Pos >→<=: %s, ran %q; want Killed, TestA and TestB one at a time", r.Status, runs["Pos >→<="])
	}
	if r := res["Neg <→>"]; r.Status != Killed || runs["Neg <→>"] != "TestC" {
		t.Errorf("Neg <→>: %s, ran %q; want Killed, TestC", r.Status, runs["Neg <→>"])
	}
	// One launch per test: one each for Pos >→< and >→!=, two each for >→<= and >→==, and one each
	// for the 5 mutants of Neg.
	if firstRuns(rep) != 11 {
		t.Errorf("got %d runs with a mutant active, want 11", firstRuns(rep))
	}
	// Each test is recorded exactly 4 times (twice in natural order, then ascending and
	// descending).
	for _, test := range []string{"TestA", "TestB", "TestC"} {
		if n := c.f.recordCalls["example.com/inf "+test]; n != recordPasses {
			t.Errorf("%s: got %d recordings, want %d", test, n, recordPasses)
		}
	}
	c.f.takeRuns()

	// --no-infection: all covering tests run, one at a time. Nothing is recorded, and each test
	// gets an alone check with no mutant active.
	c.f.records = nil
	cfg := c.config()
	cfg.NoInfection = true
	rep, got = c.runConfig(cfg)
	res = byName(got)
	if r := res["Pos >→>="]; r.Status != Killed || r.KilledBy != "TestB" || r.Uninfected || r.Narrowed {
		t.Errorf("--no-infection: Pos >→>=: %s(%s), Uninfected %v, Narrowed %v; want Killed(TestB)", r.Status, r.KilledBy, r.Uninfected, r.Narrowed)
	}
	if firstRuns(rep) != 15 || len(c.f.records) != 0 || rep.AloneChecks != 3 {
		t.Errorf("--no-infection: %d runs, %d recordings, %d alone checks; want 15, 0, 3", firstRuns(rep), len(c.f.records), rep.AloneChecks)
	}
}

// TestRunInfectionUnnarrowed checks the cases where uninfected tests are not dropped: a unit with a
// test whose recording passes disagree, a test whose recording failed, and a unit with a test that
// fails alone. A unit with a disagreeing test runs all of its tests, a test whose recording failed
// but whose alone check passed is run alone, and a unit with a test that fails alone runs all tests
// of the test source together in the end. TestA and TestB are recorded as not infected by Pos
// >→>= (TestB would detect it if it ran), and TestA detects nothing.
func TestRunInfectionUnnarrowed(t *testing.T) {
	parallelRun(t)
	for _, tc := range []struct {
		name     string
		set      func(a, b *fakeTest)
		want     string // tests run for Pos >→>= (launches separated by spaces); empty if it is not run
		status   Status
		narrowed bool
		records  bool // whether tests are recorded
		// checks is the number of alone check launches with no mutant active (-1 means the count is
		// not checked). A test that failed at least one natural-order recording must be shown to
		// pass alone (a test that failed only in the passes with a varied order is not checked).
		checks int
	}{
		{"narrowed", func(a, b *fakeTest) {}, "", Survived, true, true, 0},
		// If a test disagrees between passes, nothing is dropped from the unit (TestA runs too,
		// although it was not infected in either pass).
		{"infected only in pass 1", func(a, b *fakeTest) { b.uninfected = nil; b.firstOnly = []string{"Pos >→>="} }, "TestA TestB", Killed, false, true, -1},
		{"infected only in pass 2", func(a, b *fakeTest) { b.uninfected = nil; b.secondOnly = []string{"Pos >→>="} }, "TestA TestB", Killed, false, true, -1},
		// If the recordings of any test of the unit disagree, the site may not be deterministic, so
		// nothing is dropped from the unit (TestB runs too, although it was not infected in either
		// pass; at a site that depends on map order, a test that was not infected in either pass
		// can fail in an evaluation launch).
		{"recordings of another test disagree", func(a, b *fakeTest) { a.uninfected = nil; a.firstOnly = []string{"Pos >→>="} }, "TestA TestB", Killed, false, true, -1},
		{"recording fails", func(a, b *fakeTest) { a.recordFail = true }, "TestA", Survived, true, true, 1},
		// A test that failed only one of the two recordings is not considered uninfected on the
		// strength of the one that passed (it gets an alone check and runs).
		{"only recording 1 fails", func(a, b *fakeTest) { b.recordFailPass = 1 }, "TestB", Killed, true, true, 1},
		{"only recording 2 fails", func(a, b *fakeTest) { b.recordFailPass = 2 }, "TestB", Killed, true, true, 1},
		// If a test is infected only in the passes that vary the map order (ascending and
		// descending), the site depends on map order even though the two natural-order passes
		// agree, so nothing is dropped from the unit.
		{"infected only with varied order", func(a, b *fakeTest) { b.uninfected = nil; b.orderOnly = []string{"Pos >→>="} }, "TestA TestB", Killed, false, true, -1},
		{"another test infected only with varied order", func(a, b *fakeTest) { a.uninfected = nil; a.orderOnly = []string{"Pos >→>="} }, "TestA TestB", Killed, false, true, -1},
		// A test that failed a recording with a varied order does not have a complete set of
		// recordings, so it is not dropped (the two natural-order passes are the evidence that it
		// passes alone).
		{"only ascending recording fails", func(a, b *fakeTest) { b.recordFailPass = 3 }, "TestB", Killed, true, true, 0},
		{"only descending recording fails", func(a, b *fakeTest) { b.recordFailPass = 4 }, "TestB", Killed, true, true, 0},
		{"a test fails alone", func(a, b *fakeTest) { a.alone = true }, "*", Killed, false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world := infWorld()
			a, b := world["example.com/inf"][0], world["example.com/inf"][1]
			a.uninfected = []string{"Pos >→>="}
			b.uninfected = []string{"Pos >→>="}
			tc.set(a, b)
			c := newFakeEnv(t, infModule, world)
			c.isolate = true
			c.cacheDir = ""
			rep, got := c.run()
			r := byName(got)["Pos >→>="]
			ran, ok := c.f.runsOf()["Pos >→>="]
			if tc.want == "" {
				if ok || r.Status != Survived || !r.Uninfected {
					t.Errorf("ran %q, %s, Uninfected %v; want no run and Survived (Uninfected)", ran, r.Status, r.Uninfected)
				}
			} else if ran != tc.want || r.Status != tc.status || r.Uninfected || r.Narrowed != tc.narrowed {
				t.Errorf("ran %q, %s, Uninfected %v, Narrowed %v; want %q, %s, Narrowed %v",
					ran, r.Status, r.Uninfected, r.Narrowed, tc.want, tc.status, tc.narrowed)
			}
			if got := len(c.f.records) > 0; got != tc.records {
				t.Errorf("recorded = %v, want %v", got, tc.records)
			}
			if tc.checks >= 0 && rep.AloneChecks != tc.checks {
				t.Errorf("got %d alone checks, want %d", rep.AloneChecks, tc.checks)
			}
		})
	}
}

// TestRunInfectionStop checks that recording stops at the first error, whether the run is canceled or
// a test binary cannot be run: the recordings that have not been started yet are not, nothing is
// run again, and the error is reported once.
func TestRunInfectionStop(t *testing.T) {
	parallelRun(t)
	for _, canceled := range []bool{true, false} {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		c := newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: {
			{name: "TestA", covers: []string{"Pos"}}, {name: "TestB", covers: []string{"Pos"}},
			{name: "TestC", covers: []string{"Pos"}}, {name: "TestD", covers: []string{"Pos"}},
		}})
		want := "gone"
		if canceled {
			want = context.Canceled.Error()
			c.f.onRecord = func(string) { cancel() }
		} else {
			c.f.recordErr = errors.New(want)
		}
		cfg := c.config()
		cfg.Parallel = 2
		_, err := Run(ctx, cfg)
		if want := contendedPkg + ": infection recording: " + want; err == nil || err.Error() != want {
			t.Errorf("canceled %v: error %q, want %q", canceled, err, want)
		}
		if n := c.f.recordStarts.Load(); n > 2 {
			t.Errorf("canceled %v: %d recordings started, want at most the 2 that run at the same time", canceled, n)
		}
	}
}

// TestOutcome checks how the error of a launch is read, also in the cases that depend on when
// exactly the limit passes: the error then says that the process was killed, or that it was not
// started, but not how it exited.
func TestOutcome(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	exit, other := &exec.ExitError{}, errors.New("no such file")
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want Status
		fail error
	}{
		{"passed", t.Context(), nil, Survived, nil},
		{"failed", t.Context(), exit, Killed, nil},
		{"stopped at the limit", t.Context(), fmt.Errorf("%w: %w", proctree.ErrKilled, exit), Timeout, nil},
		{"stopped while it was being started", t.Context(), proctree.ErrKilled, Timeout, nil},
		{"limit passed before the start", t.Context(), context.DeadlineExceeded, Timeout, nil},
		{"not started", t.Context(), other, 0, other},
		{"canceled", canceled, fmt.Errorf("%w: %w", proctree.ErrKilled, exit), 0, context.Canceled},
	} {
		if st, err := outcome(tc.ctx, tc.err); st != tc.want || !errors.Is(err, tc.fail) {
			t.Errorf("%s: %v, %v; want %v, %v", tc.name, st, err, tc.want, tc.fail)
		}
	}
}

// TestRunInfectionLimit checks that the limit of a launch is computed from the time of the one test
// it runs, without the time of tests dropped because they were not infected. Until 2026-12-12 it
// was computed from the unit before narrowing, so the 10s of the dropped TestA were included:
// 3×(10s + 1s) + 5s = 38s.
func TestRunInfectionLimit(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	a := world["example.com/inf"][0]
	a.uninfected = []string{"Pos >→>="}
	a.took = 10 * time.Second
	world["example.com/inf"][1].took = time.Second
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	c.run()
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	found := false
	for _, r := range c.f.runs {
		if !strings.HasSuffix(r.name, ":>→>=") {
			continue
		}
		found = true
		if r.tests != "TestB" || r.limit != 8*time.Second {
			t.Errorf("Pos >→>=: ran %q, limit %v; want TestB, 8s (3×1s+5s for TestB)", r.tests, r.limit)
		}
	}
	if !found {
		t.Error("Pos >→>= was not run")
	}
}

// TestRunInfectionCache checks that reused results are marked too and saved again with the mark,
// and that --no-infection uses narrowed entries in neither stage 1 nor stage 2.
func TestRunInfectionCache(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][0].uninfected = []string{"Pos >→>="}
	world["example.com/inf"][1].uninfected = []string{"Pos >→>="}
	c := newFakeEnv(t, infModule, world)
	saved := func(step string) cache.Entry {
		t.Helper()
		for _, e := range c.saved()["example.com/inf"].Mutants {
			if e.Uninfected {
				return e
			}
		}
		t.Fatalf("%s: no entry has the mark", step)
		return cache.Entry{}
	}
	check := func(step string, got map[string]MutantResult, reused bool) {
		t.Helper()
		r := byName(got)["Pos >→>="]
		if r.Status != Survived || !r.Uninfected || !r.Narrowed || r.Reused != reused {
			t.Errorf("%s: Pos >→>=: %s, Uninfected %v, Narrowed %v, Reused %v; want Survived, true, true, %v", step, r.Status, r.Uninfected, r.Narrowed, r.Reused, reused)
		}
	}

	_, got := c.run()
	check("first run", got, false)
	if e := saved("first run"); !e.Narrowed || e.Status != "Survived" {
		t.Errorf("first run: entry %+v", e)
	}
	c.f.takeRuns()

	// Nothing changed: stage 1 reuses everything and keeps the mark.
	rep, got := c.run()
	check("second run", got, true)
	saved("second run")
	if firstRuns(rep) != 0 || len(c.f.takeRuns()) != 0 {
		t.Errorf("second run: TestRuns = %d, want 0", firstRuns(rep))
	}

	// Rewrite Neg: the package hash changes, so this is stage 2. The entries of Pos are reused in
	// stage 2 and keep the mark.
	c.edit("inf.go", "x < 0", "x < 0 && true")
	_, got = c.run()
	check("after rewriting Neg", got, true)
	saved("after rewriting Neg")
	if runs := c.f.runsOf(); runs["Pos >→>="] != "" {
		t.Errorf("after rewriting Neg: Pos >→>= was run")
	}
	c.f.takeRuns()

	// --no-infection: neither stage 1 nor stage 2 uses the narrowed entry of Pos >→>=, and all
	// covering tests run.
	cfg := c.config()
	cfg.NoInfection = true
	rep, got = c.runConfig(cfg)
	r := byName(got)["Pos >→>="]
	if r.Status != Killed || r.KilledBy != "TestB" || r.Reused {
		t.Errorf("--no-infection: Pos >→>=: %s(%s), Reused %v; want Killed(TestB), run again", r.Status, r.KilledBy, r.Reused)
	}
	if runs := c.f.takeRuns(); len(runs) != 1 || rep.Reused != 9 {
		t.Errorf("--no-infection: runs %v, Reused %d; want 1 run of Pos >→>= and 9", runs, rep.Reused)
	}
	// The same --no-infection again: the entries come from running everything, so stage 1 reuses
	// them.
	if rep, _ = c.runConfig(cfg); firstRuns(rep) != 0 || rep.Reused != 10 {
		t.Errorf("second --no-infection run: TestRuns %d, Reused %d; want 0 and 10", firstRuns(rep), rep.Reused)
	}
	// Back to the default: entries that come from running everything may be used (without the
	// mark).
	if rep, _ = c.run(); firstRuns(rep) != 0 || rep.Reused != 10 {
		t.Errorf("back to the default: TestRuns %d, Reused %d; want 0 and 10", firstRuns(rep), rep.Reused)
	}
}

// TestRunInfectionCrossPackage checks that tests are narrowed by infection for other test sources
// too, and that the mark is set only if the mutant infected no test in any test source
// (--cross-package=all). Each test of a test source is recorded only once per Run (in recordPasses
// passes).
func TestRunInfectionCrossPackage(t *testing.T) {
	parallelRun(t)
	for _, tc := range []struct {
		name       string
		zeroInfect bool // e2e.TestZero is infected by b.Pos >→>=
		want       Status
		uninfected bool
	}{
		{"only e2e is infected", true, Killed, false},
		{"no test source is infected", false, Survived, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world := crossWorld()
			world["example.com/cross/a"][0].uninfected = []string{"example.com/cross/b.Pos >→>="}
			if !tc.zeroInfect {
				world["example.com/cross/e2e"][0].uninfected = []string{"example.com/cross/b.Pos >→>="}
			}
			c := newFakeEnv(t, crossModule, world)
			c.cacheDir = ""
			c.f.list = realToolchain{}.listDeps
			cfg := c.config()
			cfg.Mutators = nil
			cfg.CrossPackage = true // full mode (the default)
			_, got := c.runConfig(cfg)
			var r MutantResult
			for _, x := range got {
				if crossKey(x) == "b/Pos:>→>=" {
					r = x
				}
			}
			if r.Status != tc.want || r.Uninfected != tc.uninfected {
				t.Errorf("b.Pos >→>=: %s, Uninfected %v; want %s, %v", r.Status, r.Uninfected, tc.want, tc.uninfected)
			}
			for _, run := range c.f.runs {
				if strings.HasSuffix(run.name, ":>→>=") && strings.HasPrefix(run.name, "Pos ") && run.src == "example.com/cross/a" {
					t.Errorf("ran the uninfected tests of a: %+v", run)
				}
			}
			for k, n := range c.f.recordCalls {
				if n != recordPasses {
					t.Errorf("%s: got %d recordings, want %d", k, n, recordPasses)
				}
			}
		})
	}
}

// infVarModule is a module with mutants at a site that is in no block (the initializer of a package
// variable).
var infVarModule = map[string]string{
	"go.mod": "module example.com/infvar\n\ngo 1.22\n",
	"v.go": `package infvar

var limit = base() > 3

func base() int { return 4 }
`,
	"v_test.go": `package infvar

import "testing"

func TestA(t *testing.T) {}

func TestB(t *testing.T) {}
`,
}

// TestRunInfectionUnknownPosition checks that a unit whose position is in no block (u.all, all
// tests) is narrowed by infection too, because recording does not depend on the position. Tests and
// AllTests stay as they were before narrowing.
func TestRunInfectionUnknownPosition(t *testing.T) {
	parallelRun(t)
	world := map[string][]*fakeTest{
		"example.com/infvar": {
			{name: "TestA", covers: []string{"base"}, uninfected: []string{"limit >→>="}},
			{name: "TestB", covers: []string{"base"}, uninfected: []string{"limit >→>="}},
		},
	}
	c := newFakeEnv(t, infVarModule, world)
	c.isolate = true
	c.cacheDir = ""
	_, got := c.run()
	res := byName(got)
	r, ok := res["limit >→>="]
	if !ok {
		t.Fatalf("limit >→>= not found: %v", slices.Collect(func(yield func(string) bool) {
			for k := range res {
				if !yield(k) {
					return
				}
			}
		}))
	}
	if r.Status != Survived || !r.Uninfected || !r.AllTests || !slices.Equal(r.Tests, []string{"TestA", "TestB"}) {
		t.Errorf("limit >→>=: %s, Uninfected %v, AllTests %v, Tests %v; want Survived, true, true, [TestA TestB]", r.Status, r.Uninfected, r.AllTests, r.Tests)
	}
	runs := c.f.runsOf()
	if _, ran := runs["limit >→>="]; ran {
		t.Error("limit >→>= was run")
	}
	// Both tests are infected by the other mutants without a position, so both run, one at a time
	// (neither detects them).
	if got := runs["limit >→<"]; got != "TestA TestB" {
		t.Errorf("limit >→<: ran %q, want TestA and TestB one at a time", got)
	}
}

// TestEnvironRecord checks that the environment variables for recording (the recording file and the
// map order) are removed from the environment of the test binaries that gomutator launches. When
// gomutator runs on itself, the test binaries launched by the gomutator inside the runner tests
// must neither write wrong IDs to the outer recording file nor inherit the outer order.
func TestEnvironRecord(t *testing.T) {
	t.Setenv("GOMUTATOR_RECORD", "x.txt")
	t.Setenv("GOMUTATOR_MAPORDER", "asc")
	for _, kv := range environ(3) {
		if u := strings.ToUpper(kv); strings.HasPrefix(u, "GOMUTATOR_RECORD=") || strings.HasPrefix(u, "GOMUTATOR_MAPORDER=") {
			t.Errorf("recording environment variable left in place: %s", kv)
		}
	}
}

// expectUninfected takes before, the number of mutants that used to run when tests were not yet
// selected by infection (with one test source). It checks that the unmarked mutants that ran and
// the marked mutants (no test was infected while recording; fast tests may still have run) add up
// to before, and that every marked mutant is Survived. The number of launches (TestRuns) counts
// each test, so it is not the number of mutants.
func expectUninfected(t *testing.T, rep *Report, before int) {
	t.Helper()
	n, ran := 0, 0
	for _, r := range rep.Results {
		switch {
		case r.Uninfected:
			n++
			// Fast tests run even when they are not infected, so Narrowed is not always set (plan).
			if r.Status != Survived {
				t.Errorf("%s %s: has the mark but is %s", r.Scope, key(r), r.Status)
			}
		case !r.Reused && r.Status != NoCoverage && r.Status != CompileError:
			ran++
		}
	}
	if ran+n != before {
		t.Errorf("%d mutants run and %d not run add up to %d, want %d", ran, n, ran+n, before)
	}
	if firstRuns(rep) < ran {
		t.Errorf("%d launches, fewer than the %d mutants run", firstRuns(rep), ran)
	}
}

// infRealModule is a module for verifying infection recording with the real go command. It has the
// initializer of a package variable (in no block), the case expressions of a switch without a tag,
// short-circuit evaluation, and a site whose value changes only in the child process in which a
// test re-executes itself (Half: the parent only covers it with Half(0), and the child computes
// Half(9)).
var infRealModule = map[string]string{
	"go.mod": "module example.com/rinf\n\ngo 1.22\n",
	"rinf.go": `package rinf

var Limit = threshold() > 3

func threshold() int { return 4 }

func Classify(x int) string {
	switch {
	case x < 0:
		return "neg"
	case x > 100:
		return "big"
	}
	return "small"
}

func Both(a, b int) bool { return a > 0 && b > 0 }

func Add(a, b int) int {
	s := a + b
	return s
}

func Half(x int) int { return x / 2 }
`,
	"rinf_test.go": `package rinf

import (
	"os"
	"os/exec"
	"strconv"
	"testing"
)

func TestLimit(t *testing.T) {
	if !Limit {
		t.Fatal("Limit")
	}
}

func TestClassify(t *testing.T) {
	if Classify(-5) != "neg" || Classify(500) != "big" || Classify(50) != "small" {
		t.Fatal("Classify")
	}
}

func TestBoth(t *testing.T) {
	if Both(-1, 5) || !Both(3, 4) {
		t.Fatal("Both")
	}
}

func TestAdd(t *testing.T) {
	if Add(2, 3) != 5 {
		t.Fatal("Add")
	}
}

func TestChild(t *testing.T) {
	if os.Getenv("RINF_CHILD") == "1" {
		os.Stdout.WriteString(strconv.Itoa(Half(9)))
		os.Exit(0)
	}
	if Half(0) != 0 {
		t.Fatal("Half(0)")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestChild$")
	cmd.Env = append(os.Environ(), "RINF_CHILD=1")
	out, err := cmd.Output()
	if err != nil || string(out) != "4" {
		t.Fatalf("child: %q %v", out, err)
	}
}
`,
}

// TestRunInfectionReal checks with the real go command that the verdicts with tests selected by
// infection equal those with all covering tests run (--no-infection) for every mutant, and that
// exactly the mutants derived by hand have the mark.
func TestRunInfectionReal(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, infRealModule)
	// Turn off the threshold that keeps fast tests (fastTestLimit). With it, "fewer runs" below
	// would be flaky: it would depend on which side of the threshold the test times fall, and so on
	// machine speed and load (when gomutator ran on itself on a small machine, this test failed
	// during coverage measurement and recording, and every mutant of runner was evaluated with all
	// tests run together).
	run := func(noInf bool) *Report {
		t.Helper()
		rep, err := Run(context.Background(), Config{Parallel: testParallel, Dir: dir, NoInfection: noInf, keepFast: -1})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	inf, all := run(false), run(true)
	if len(inf.Results) != len(all.Results) || len(inf.Results) == 0 {
		t.Fatalf("number of mutants: %d and %d", len(inf.Results), len(all.Results))
	}
	var uninfected []string
	for i, r := range inf.Results {
		a := all.Results[i]
		name := strings.TrimPrefix(r.Scope, "func ") + " " + key(r)
		if r.Key != a.Key || r.Status != a.Status {
			t.Errorf("%s: %s when selected by infection, %s when all tests run", name, r.Status, a.Status)
		}
		if a.Narrowed || a.Uninfected {
			t.Errorf("%s: has the mark despite --no-infection", name)
		}
		if r.Uninfected {
			uninfected = append(uninfected, name)
		}
	}
	slices.Sort(uninfected)
	// Derived by hand: the mutants whose value no test changes ("scope line:original→replacement").
	//   - Limit (line 3): threshold() is 4, so >= and != are true, just like >.
	//   - Classify: -5, 500 and 50 do not hit the boundaries (0 and 100), so <→<= in x < 0 and >→>=
	//     in x > 100 give the same value. <→!= changes the value for 500 and 50, and >→!= for 50 (x
	//     > 100 is not evaluated for -5).
	//   - Both (line 17): for a > 0, >→>= gives the same value for a = -1 and 3 (>→!= differs for
	//     -1). b > 0 is evaluated only with b = 4 when a = 3 (-1 short-circuits), so >→>= and >→!=
	//     give the same value.
	//   - Add: + → - in s := a + b differs (2-3 = -1), and the zero value for return s differs from
	//     5.
	//   - Half: / → * gives the same value for the parent's Half(0) but differs for the child's
	//     Half(9) (the child's infections are added to the same file).
	want := []string{
		"Both 17:>→!=", "Both 17:>→>=", "Both 17:>→>=", "Classify 11:>→>=", "Classify 9:<→<=",
		"var Limit 3:>→!=", "var Limit 3:>→>=",
	}
	if !slices.Equal(uninfected, want) {
		t.Errorf("marked mutants:\n got %q\nwant %q", uninfected, want)
	}
	for _, r := range inf.Results {
		if strings.HasSuffix(r.Scope, " Half") && r.Mutator == "AOR" && r.Status != Killed {
			t.Errorf("Half %s: %s, want Killed (the child's infection was not recorded)", key(r), r.Status)
		}
	}
	if inf.TestRuns >= all.TestRuns {
		t.Errorf("got %d runs (%d when all tests run), want fewer", inf.TestRuns, all.TestRuns)
	}
}

// TestRunInfectionMarkFirst checks that the mark of the first mutant of a package is kept after it
// is reused in stage 2, and that a Killed obtained with tests narrowed by infection is not reused
// by --no-infection either (the array of indexes to run was shared, so the mark of the first mutant
// disappeared when another mutant was detected).
func TestRunInfectionMarkFirst(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	// Pos >→< is the first mutant of Pos, and neither test is infected by it. Only TestA is not
	// infected by Pos >→<= (only TestB runs, and it detects the mutant).
	world["example.com/inf"][0].uninfected = []string{"Pos >→<", "Pos >→<="}
	world["example.com/inf"][1].uninfected = []string{"Pos >→<"}
	c := newFakeEnv(t, infModule, world)
	c.isolate = true
	_, got := c.run()
	if r := byName(got)["Pos >→<"]; r.ID != 0 || !r.Uninfected {
		t.Fatalf("first run: Pos >→<: ID %d, Uninfected %v; want 0, true", r.ID, r.Uninfected)
	}
	if r := byName(got)["Pos >→<="]; r.Status != Killed || !r.Narrowed || r.Uninfected {
		t.Errorf("first run: Pos >→<=: %s, Narrowed %v, Uninfected %v; want Killed, true, false", r.Status, r.Narrowed, r.Uninfected)
	}
	// After Neg is rewritten, the mutants of Neg run and are detected, and Pos is reused in stage
	// 2.
	c.edit("inf.go", "x < 0", "x < 0 && true")
	_, got = c.run()
	if r := byName(got)["Pos >→<"]; r.Status != Survived || !r.Reused || !r.Uninfected || !r.Narrowed {
		t.Errorf("after rewriting Neg: Pos >→<: %s, Reused %v, Uninfected %v, Narrowed %v; want Survived, true, true, true", r.Status, r.Reused, r.Uninfected, r.Narrowed)
	}
	c.f.takeRuns()
	cfg := c.config()
	cfg.NoInfection = true
	_, got = c.runConfig(cfg)
	for _, name := range []string{"Pos >→<", "Pos >→<="} {
		if r := byName(got)[name]; r.Status != Killed || r.KilledBy != "TestB" || r.Reused {
			t.Errorf("--no-infection: %s: %s(%s), Reused %v; want Killed(TestB), run again", name, r.Status, r.KilledBy, r.Reused)
		}
	}
	if runs := c.f.runsOf(); runs["Pos >→<="] != "TestA TestB" {
		t.Errorf("--no-infection: Pos >→<=: ran %q, want TestA and TestB one at a time", runs["Pos >→<="])
	}
}

// TestRunInfectionLongPattern checks that uninfected tests can be dropped (and the mutant marked as
// narrowed) even when a unit has so many tests that a -test.run listing the infected ones would be
// too long, because tests run one at a time. In the previous design, a set whose regular expression
// was too long meant running all tests, so the tests were not narrowed.
func TestRunInfectionLongPattern(t *testing.T) {
	parallelRun(t)
	var tests []*fakeTest
	for i := 0; len(tests)*100 <= longRunPattern+100; i++ {
		tests = append(tests, &fakeTest{name: fmt.Sprintf("TestLess%095d", i), covers: []string{"Less"}, survive: []string{"Less <→<="}})
	}
	// Only the first test is not infected by Less <→<=. The remaining set is too long as well.
	tests[0].uninfected = []string{"Less <→<="}
	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/lp\n\ngo 1.22\n",
		"a.go":      "package lp\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package lp\n",
	}, map[string][]*fakeTest{"example.com/lp": tests})
	c.isolate = true
	c.cacheDir = ""
	_, got := c.run()
	r := byName(got)["Less <→<="]
	if r.Status != Survived || !r.Narrowed || r.Uninfected {
		t.Errorf("Less <→<=: %s, Narrowed %v, Uninfected %v; want Survived, true, false", r.Status, r.Narrowed, r.Uninfected)
	}
	l := c.f.launches("Less <→<=")
	if len(l) != len(tests)-1 || slices.Contains(l, tests[0].name) {
		t.Errorf("Less <→<=: %d launches (includes %s: %v), want %d launches (the uninfected %s dropped, the rest one at a time)",
			len(l), tests[0].name, slices.Contains(l, tests[0].name), len(tests)-1, tests[0].name)
	}
}

// TestReadRecord checks how recording files are read. If there is no file, the test was infected by
// no mutant (empty set). A file with a broken line or a negative ID cannot be read (nil; the caller
// does not narrow).
func TestReadRecord(t *testing.T) {
	dir := t.TempDir()
	if r := readRecord(filepath.Join(dir, "none.txt")); r == nil || r.infects(instrumentMutant(0)) {
		t.Errorf("no file: %v; want an empty set", r)
	}
	for _, tc := range []struct {
		name, data string
		ok         bool
		want       []int
	}{
		{"ok.txt", "3\n130\n64\n", true, []int{3, 64, 130}},
		{"empty.txt", "", true, nil},
		{"torn.txt", "3\n13", false, nil}, // last line does not end with a newline (partial write)
		{"broken.txt", "3\n1x\n", false, nil},
		{"neg.txt", "-1\n", false, nil},
		{"blank.txt", "3\n\n", false, nil},
		{"map.txt", "3\nmap\n64\n", true, []int{3, 64}}, // a map line means a wrapped map range was reached
		{"maptorn.txt", "3\nma", false, nil},
		{"hit.txt", "hit 3 1\n3\nhit 3 2\nhit 64 1\nhit 3 8\nhit 3 4\nhit 3 1\n", true, []int{3}},
		{"hittorn.txt", "3\nhit 3 12", false, nil},
		{"hitcut.txt", "hit 3\n", false, nil},
		{"hitcut2.txt", "hit 3 \n", false, nil},
		{"hitbroken.txt", "hit 3 1 2\n", false, nil},
		{"hitneg.txt", "hit -3 1\n", false, nil},
		{"hitzero.txt", "hit 3 0\n", false, nil},
		{"hitbig.txt", "hit 3 9223372036854775808\n", false, nil},
	} {
		p := filepath.Join(dir, tc.name)
		if err := os.WriteFile(p, []byte(tc.data), 0o644); err != nil {
			t.Fatal(err)
		}
		r := readRecord(p)
		if (r != nil) != tc.ok {
			t.Errorf("%s: %v, want readable %v", tc.name, r, tc.ok)
			continue
		}
		for id := 0; id < 200 && r != nil; id++ {
			if got := r.infects(instrumentMutant(id)); got != slices.Contains(tc.want, id) {
				t.Errorf("%s: infected by ID %d = %v", tc.name, id, got)
			}
		}
		if r != nil && r.reachedMap() != (tc.name == "map.txt") {
			t.Errorf("%s: reached a wrapped range = %v", tc.name, r.reachedMap())
		}
		// The highest count of a site is used, and it is the same for all mutants of the site.
		for site, want := range map[int]int64{3: 8, 64: 1, 4: 0} {
			if tc.name != "hit.txt" {
				want = 0
			}
			if r != nil && r.hits(instrument.Mutant{ID: site + 2, Site: site}) != want {
				t.Errorf("%s: hits of site %d = %d, want %d", tc.name, site, r.hits(instrument.Mutant{Site: site}), want)
			}
		}
	}
	if r := readRecord(filepath.Join(dir, "none.txt")); r == nil || r.reachedMap() {
		t.Errorf("no file: reported as having reached a wrapped range")
	}
}

func instrumentMutant(id int) instrument.Mutant { return instrument.Mutant{ID: id} }

// TestRecordTestReal checks with a real test binary that a recording run that fails or times out
// returns nil (the test is assumed to be infected by every mutant), and that a run that passes
// returns its recording (an empty set if there is none). The map order (order) is passed in
// GOMUTATOR_MAPORDER (TestOrder writes depending on it).
func TestRecordTestReal(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, map[string]string{
		"go.mod": "module example.com/rec\n\ngo 1.22\n",
		"rec_test.go": `package rec

import (
	"os"
	"testing"
	"time"
)

func TestWrite(t *testing.T) {
	if err := os.WriteFile(os.Getenv("GOMUTATOR_RECORD"), []byte("5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestNone(t *testing.T) {}

func TestOrder(t *testing.T) {
	if os.Getenv("GOMUTATOR_MAPORDER") != "desc" {
		return
	}
	if err := os.WriteFile(os.Getenv("GOMUTATOR_RECORD"), []byte("7\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFail(t *testing.T) { t.Fatal("x") }

func TestHang(t *testing.T) { time.Sleep(time.Hour) }
`,
	})
	bin := filepath.Join(dir, "rec.test.exe")
	cmd := exec.Command("go", "test", "-c", "-o", bin, ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	ctx := context.Background()
	for _, tc := range []struct {
		test  string
		order string
		ok    bool
		id    int // ID that should have infected the test (-1 for none)
	}{
		{"TestWrite", "", true, 5},
		{"TestNone", "", true, -1},
		{"TestOrder", "", true, -1},
		{"TestOrder", "asc", true, -1},
		{"TestOrder", "desc", true, 7},
		{"TestFail", "", false, -1},
		{"TestHang", "", false, -1},
	} {
		file := filepath.Join(dir, tc.test+".txt")
		r, took, err := recordTest(ctx, bin, dir, tc.test, file, tc.order, 3*time.Second)
		if err != nil {
			t.Fatalf("%s: %v", tc.test, err)
		}
		if (r != nil) != tc.ok {
			t.Errorf("%s: %v, want readable %v", tc.test, r, tc.ok)
			continue
		}
		if r != nil && took <= 0 {
			t.Errorf("%s(%q): took %v, want more than 0 (used as the floor of the limit of evaluation launches)", tc.test, tc.order, took)
		}
		if r != nil && tc.id >= 0 && !r.infects(instrumentMutant(tc.id)) {
			t.Errorf("%s(%q): not infected by ID %d", tc.test, tc.order, tc.id)
		}
		if r != nil && tc.id < 0 && r.infects(instrumentMutant(7)) {
			t.Errorf("%s(%q): infected by ID 7", tc.test, tc.order)
		}
		if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: recording file left behind", tc.test)
		}
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := recordTest(cctx, bin, dir, "TestNone", filepath.Join(dir, "c.txt"), "", time.Minute); err == nil {
		t.Error("got no error after cancellation")
	}
}

// TestRunInfectionMarkAfterNoInfection checks that a Survived from a --no-infection run is not
// reused by a default run but evaluated again, so that the "value unchanged while recording" mark
// appears (when it was reused, the mark was missing even in a default run). Entries with Killed are
// reused from either kind of run (they are backed by the failing test and have no mark).
func TestRunInfectionMarkAfterNoInfection(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][0].uninfected = []string{"Pos >→>="}
	world["example.com/inf"][1].uninfected = []string{"Pos >→>="}
	world["example.com/inf"][1].survive = []string{"Pos >→>="}
	c := newFakeEnv(t, infModule, world)
	if r := byName(func() map[string]MutantResult { _, g := c.run(); return g }())["Pos >→>="]; !r.Uninfected {
		t.Fatalf("first run: Pos >→>= has no mark")
	}
	cfg := c.config()
	cfg.NoInfection = true
	c.runConfig(cfg)
	c.f.takeRuns()
	rep, got := c.run()
	r := byName(got)["Pos >→>="]
	if r.Status != Survived || !r.Uninfected || r.Reused {
		t.Errorf("default run after --no-infection: Pos >→>=: %s, Uninfected %v, Reused %v; want Survived, true, evaluated again", r.Status, r.Uninfected, r.Reused)
	}
	if rep.Reused != 9 {
		t.Errorf("default run after --no-infection: Reused = %d, want 9 (all but Pos >→>= are Killed)", rep.Reused)
	}
}
