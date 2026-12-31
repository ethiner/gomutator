package runner

import (
	"context"
	"strings"
	"testing"
)

// This file tests the case where only the narrowed set fails regardless of the mutation. If the
// test D that dirties the state, the test E that restores it and the test V that fails if it is
// dirty all cover the mutation site, and only E is not infected, then in the previous design (the
// infected tests run together in one process) the narrowed set {D, V} failed regardless of the
// mutation. Now mutants are evaluated with each test run alone, one at a time, so there are no
// sets, and no test receives a dirty state.

// stateModule is a module in which the 3 tests D, E and V cover Pos.
var stateModule = map[string]string{
	"go.mod": "module example.com/st\n\ngo 1.22\n",
	"st.go": `package st

func Pos(x int) bool { return x > 0 }
`,
	"st_test.go": `package st

import "testing"

func TestD(t *testing.T) {}

func TestE(t *testing.T) {}

func TestV(t *testing.T) {}
`,
}

// stateWorld is a world where D dirties the state, E restores it, and V fails if it is dirty. No
// test detects any mutant of Pos (weak). E is not infected by Pos >→>= and Pos >→!=.
func stateWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{
		"example.com/st": {
			{name: "TestD", covers: []string{"Pos"}, weak: true, dirties: true},
			{name: "TestE", covers: []string{"Pos"}, weak: true, cleans: true, uninfected: []string{"Pos >→>=", "Pos >→!="}},
			{name: "TestV", covers: []string{"Pos"}, weak: true, failsIfDirty: true},
		},
	}
}

// TestRunInfectionStatefulPick checks that every mutant is Survived in a world where, in the
// previous design, only the narrowed set failed regardless of the mutation. The verdicts are the
// same as with --no-infection, and the same with the cache and with --no-cache. Every launch runs a
// single test, and there are no alone checks with no mutant active (they are not needed, since
// recording succeeded).
func TestRunInfectionStatefulPick(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, stateModule, stateWorld())
	c.isolate = true
	statuses := func(got map[string]MutantResult) map[string]Status {
		out := map[string]Status{}
		for _, r := range got {
			out[mutantName(r.Mutant)] = r.Status
		}
		return out
	}
	noCache := c.config()
	noCache.CacheDir = ""
	noInf := noCache
	noInf.NoInfection = true
	_, all := c.runConfig(noInf)
	want := statuses(all)
	for name, st := range want {
		if st != Survived {
			t.Fatalf("--no-infection: %s is %s (want Survived: no test in this world detects anything)", name, st)
		}
	}

	c.f.mu.Lock()
	c.f.baselines, c.f.runs = nil, nil
	c.f.mu.Unlock()
	rep, got := c.runConfig(noCache)
	if g := statuses(got); !mapsEqual(g, want) {
		t.Errorf("default (--no-cache): %v, want %v (same as --no-infection)", g, want)
	}
	for _, r := range got {
		if n := mutantName(r.Mutant); (n == "Pos >→>=" || n == "Pos >→!=") && !r.Narrowed {
			t.Errorf("%s: the uninfected TestE was dropped, but Narrowed is not set", n)
		}
	}
	c.f.mu.Lock()
	for _, run := range c.f.runs {
		if strings.Contains(run.tests, ",") || run.tests == "*" {
			t.Errorf("%s ran tests %q together (want one at a time)", run.name, run.tests)
		}
	}
	c.f.mu.Unlock()
	if rep.AloneChecks != 0 {
		t.Errorf("Report.AloneChecks = %d, want 0 (every test was recorded)", rep.AloneChecks)
	}
	if rep.Count(Killed) != 0 {
		t.Errorf("got %d Killed, want 0", rep.Count(Killed))
	}

	// The same holds with the cache (the first run, and the second run with no change).
	for i := 1; i <= 2; i++ {
		_, got = c.run()
		if g := statuses(got); !mapsEqual(g, want) {
			t.Errorf("with the cache, run %d: %v, want %v", i, g, want)
		}
	}
}

// TestRunInfectionStatefulPickGenuine checks that the test V, which fails because of the mutation,
// is run alone and makes the mutant Killed, and that the uninfected E does not run.
func TestRunInfectionStatefulPickGenuine(t *testing.T) {
	parallelRun(t)
	world := stateWorld()
	// In a world where nothing dirties the state, the narrowed set {D, V} passes with no mutant
	// active. V detects Pos >→>=.
	for _, tt := range world["example.com/st"] {
		tt.dirties = false
	}
	world["example.com/st"][2].weak = false
	world["example.com/st"][2].survive = []string{"Pos >→<", "Pos >→<=", "Pos >→==", "Pos >→!="}
	c := newFakeEnv(t, stateModule, world)
	c.isolate = true
	c.cacheDir = ""
	_, got := c.run()
	r := byName(got)["Pos >→>="]
	if r.Status != Killed || r.KilledBy != "TestV" || !r.Narrowed {
		t.Errorf("Pos >→>=: %s(%s), Narrowed %v; want Killed(TestV), true", r.Status, r.KilledBy, r.Narrowed)
	}
	if runs := c.f.runsOf(); runs["Pos >→>="] != "TestD TestV" {
		t.Errorf("Pos >→>=: ran %q, want TestD and TestV one at a time (the uninfected TestE does not run)", runs["Pos >→>="])
	}
}

// stateCrossModule is a module in which b, which has no tests, is covered by TestSign of a and by
// D, E and V of e2e (the case of other test sources).
var stateCrossModule = map[string]string{
	"go.mod":      "module example.com/stx\n\ngo 1.22\n",
	"b/b.go":      "package b\n\nfunc Pos(x int) bool { return x > 0 }\n",
	"a/a.go":      "package a\n\nimport \"example.com/stx/b\"\n\nfunc Sign(x int) bool { return b.Pos(x) }\n",
	"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestSign(t *testing.T) {}\n",
	"e2e/e2e_test.go": "package e2e\n\nimport (\n\t\"testing\"\n\n\t_ \"example.com/stx/b\"\n)\n\n" +
		"func TestD(t *testing.T) {}\n\nfunc TestE(t *testing.T) {}\n\nfunc TestV(t *testing.T) {}\n",
}

// TestRunInfectionStatefulPickCrossPackage checks that in another test source (e2e) too, a mutant
// is not Killed in a world where, in the previous design, only the narrowed set would have failed
// regardless of the mutation (full mode; the verdicts are the same as with --no-infection).
func TestRunInfectionStatefulPickCrossPackage(t *testing.T) {
	parallelRun(t)
	const pos = "example.com/stx/b.Pos"
	world := map[string][]*fakeTest{
		"example.com/stx/a": {{name: "TestSign", covers: []string{"Sign", pos}, weak: true}},
		"example.com/stx/e2e": {
			{name: "TestD", covers: []string{pos}, weak: true, dirties: true},
			{name: "TestE", covers: []string{pos}, weak: true, cleans: true, uninfected: []string{pos + " >→>="}},
			{name: "TestV", covers: []string{pos}, weak: true, failsIfDirty: true},
		},
	}
	c := newFakeEnv(t, stateCrossModule, world)
	c.cacheDir = ""
	c.f.list = realToolchain{}.listDeps
	run := func(noInf bool) map[string]Status {
		t.Helper()
		cfg := c.config()
		cfg.CrossPackage, cfg.NoInfection = true, noInf
		_, got := c.runConfig(cfg)
		out := map[string]Status{}
		for _, r := range got {
			out[strings.TrimPrefix(r.PkgPath, "example.com/stx/")+" "+mutantName(r.Mutant)] = r.Status
		}
		return out
	}
	want, got := run(true), run(false)
	if !mapsEqual(got, want) {
		t.Errorf("default: %v\nwant (same as --no-infection) %v", got, want)
	}
	if st := got["b Pos >→>="]; st != Survived {
		t.Errorf("b Pos >→>=: %s, want Survived", st)
	}
}

// stateRealModule is a real module in which the narrowed set would fail regardless of the mutation.
// D and V call Big(10), E calls Big(20), and no test looks at the result of Big. D and V are
// infected by > → >=, and E is not.
var stateRealModule = map[string]string{
	"go.mod": "module example.com/rst\n\ngo 1.22\n",
	"p.go": `package rst

var dirty bool

func Big(x int) bool { return x > 10 }
`,
	"p_test.go": `package rst

import "testing"

func TestD(t *testing.T) { Big(10); dirty = true }

func TestE(t *testing.T) { Big(20); dirty = false }

func TestV(t *testing.T) {
	Big(10)
	if dirty {
		t.Fatal("dirty")
	}
}
`,
}

// TestRunInfectionStatefulPickReal checks with the real go command that the verdicts for
// stateRealModule are the same by default and with --no-infection (no test looks at the result of
// Big, so every mutant is Survived).
func TestRunInfectionStatefulPickReal(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, stateRealModule)
	run := func(noInf bool) map[string]Status {
		t.Helper()
		rep, err := Run(context.Background(), Config{Parallel: testParallel, Dir: dir, NoInfection: noInf, Mutators: []string{"ROR"}})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]Status{}
		for _, r := range rep.Results {
			out[key(r)] = r.Status
		}
		return out
	}
	want, got := run(true), run(false)
	if !mapsEqual(got, want) {
		t.Errorf("default: %v\nwant (same as --no-infection) %v", got, want)
	}
	if st := got["5:>→>="]; st != Survived {
		t.Errorf(">→>=: %s, want Survived (not Killed by a set that fails regardless of the mutation)", st)
	}
}

func mapsEqual[K comparable, V comparable](a, b map[K]V) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}
