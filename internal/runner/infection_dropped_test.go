package runner

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// wrapCrossModule is a module in which b has a map range (which gets wrapped) and the tests of a,
// which imports b, can be used to evaluate the mutants of b (--cross-package). a itself has no
// mutants (Sign has no comparison), so the test source of a is used only as a test source of
// another package, to evaluate b.
var wrapCrossModule = map[string]string{
	"go.mod": "module example.com/wrapx\n\ngo 1.23\n",
	"b/b.go": `package b

func Pos(x int) bool { return x > 0 }

func Count(m map[int]int) int {
	n := 0
	for k := range m {
		if k > 0 {
			n++
		}
	}
	return n
}
`,
	"a/a.go": `package a

import "example.com/wrapx/b"

func Sign(x int) int {
	if b.Pos(x) {
		return 1
	}
	return 0
}
`,
	"a/a_test.go": `package a

import "testing"

func TestSign(t *testing.T) {
	if Sign(5) != 1 {
		t.Fatal("Sign")
	}
}
`,
}

// TestRunCrossPackageWrapBroken checks that when a test of another package's test source fails
// because of the wrapping of a map range (in both recording and the alone check), and the baseline
// run has removed the wrapping, recording and the alone check are repeated with the unwrapped
// binary, and the tests are run alone, one at a time, to evaluate mutants. Previously the decision
// was based on the recording and alone check with the wrapped binary: a false warning said that the
// test fails when run alone, and all tests ran together.
func TestRunCrossPackageWrapBroken(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, wrapCrossModule, map[string][]*fakeTest{
		"example.com/wrapx/a": {
			{name: "TestSign", covers: []string{"Sign", "example.com/wrapx/b.Pos"}, wrapBroken: true, survive: []string{"example.com/wrapx/b.Pos >→>="},
				noMap: true}, // no range is wrapped any more when the test passes
		},
	})
	c.f.list = memoList(realToolchain{}.listDeps)
	cfg := c.config("./...")
	cfg.CrossPackage = true
	rep, got := c.runConfig(cfg)
	for _, w := range rep.Warnings {
		if strings.Contains(w, "failed both while recording infection and when run alone with no mutant active") || strings.Contains(w, "the tests fail with no mutant active") {
			t.Errorf("false warning: %q", w)
		}
	}
	if !slices.ContainsFunc(rep.Warnings, func(w string) bool { return strings.Contains(w, "rebuilt without wrapping") }) {
		t.Errorf("no warning about removing the wrapping: %q", rep.Warnings)
	}
	g := byName(got)
	for name, want := range map[string]Status{"Pos >→>=": Survived, "Pos >→<": Killed} {
		if r := g[name]; r.Status != want {
			t.Errorf("%s = %v, want %v", name, r.Status, want)
		}
		if l := c.f.launches(name); !slices.Equal(l, []string{"TestSign"}) {
			t.Errorf("%s: launches = %q, want [TestSign]", name, l)
		}
	}
}

// TestRunCrossPackageDroppedInfected checks that when another package's test source was dropped for
// a mutant because the set to run together fails with no mutant active, an infection in the dropped
// test source (or an undecided one) does not affect the Uninfected mark (the dropped test source is
// not used for the verdict).
func TestRunCrossPackageDroppedInfected(t *testing.T) {
	parallelRun(t)
	module := map[string]string{
		"go.mod": "module example.com/dropinf\n\ngo 1.22\n",
		"b/b.go": "package b\n\nfunc Pos(x int) bool { return x > 0 }\n",
		"b/b_test.go": `package b

import "testing"

func TestB(t *testing.T) {
	if !Pos(1) {
		t.Fatal()
	}
}
`,
		"a/a.go":      "package a\n\nimport \"example.com/dropinf/b\"\n\nfunc Sign(x int) bool { return b.Pos(x) }\n",
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestSign(t *testing.T) {\n\tif !Sign(1) {\n\t\tt.Fatal()\n\t}\n}\n",
	}
	c := newFakeEnv(t, module, map[string][]*fakeTest{
		"example.com/dropinf/b": {
			{name: "TestB", covers: []string{"Pos"}, uninfected: []string{"Pos >→>="}, survive: []string{"Pos >→>="}},
		},
		"example.com/dropinf/a": {
			// Fails when run alone (both recording and the alone check fail) and in the baseline
			// run too.
			{name: "TestSign", covers: []string{"example.com/dropinf/b.Pos"}, soloBroken: true, baselineBroken: true},
		},
	})
	c.f.list = memoList(realToolchain{}.listDeps)
	cfg := c.config("./...")
	cfg.CrossPackage = true
	_, got := c.runConfig(cfg)
	r := byName(got)["Pos >→>="]
	if r.Status != Survived || !r.Narrowed || !r.Uninfected || !slices.Equal(r.Tests, []string{"TestB"}) {
		t.Errorf("Pos >→>= = %v, Narrowed %v, Uninfected %v, Tests %q, want Survived, both marks, [TestB]", r.Status, r.Narrowed, r.Uninfected, r.Tests)
	}
}

// TestRunNoInfectionHidesUninfected checks that a verdict that became Survived and Uninfected with
// fast tests only (every test ran, so it is not Narrowed) does not show the Uninfected mark when a
// --no-infection run reuses it (a run that does not record must not show a mark that comes from
// recording). The mark stays in the cache and returns in the next default run without any launch.
func TestRunNoInfectionHidesUninfected(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	a, b := world["example.com/inf"][0], world["example.com/inf"][1]
	a.took, b.took = 10*time.Millisecond, 10*time.Millisecond
	a.uninfected, b.uninfected = []string{"Pos >→>="}, []string{"Pos >→>="}
	b.survive = []string{"Pos >→>="}
	c := newFakeEnv(t, infModule, world)
	_, got := c.run()
	if r := byName(got)["Pos >→>="]; r.Status != Survived || !r.Uninfected || r.Narrowed {
		t.Fatalf("first run: %s, Uninfected %v, Narrowed %v; want Survived, true, false", r.Status, r.Uninfected, r.Narrowed)
	}
	cfg := c.config()
	cfg.NoInfection = true
	_, got = c.runConfig(cfg)
	for name, r := range byName(got) {
		if r.Uninfected {
			t.Errorf("--no-infection run: %s has Uninfected set (%s, reused %v)", name, r.Status, r.Reused)
		}
	}
	if r := byName(got)["Pos >→>="]; r.Status != Survived {
		t.Errorf("--no-infection run: Pos >→>= = %s, want Survived", r.Status)
	}
	c.f.takeRuns()
	_, got = c.run()
	if r := byName(got)["Pos >→>="]; r.Status != Survived || !r.Uninfected || !r.Reused {
		t.Errorf("back to the default: %s, Uninfected %v, reused %v; want Survived, true, true", r.Status, r.Uninfected, r.Reused)
	}
	if runs := c.f.takeRuns(); len(runs) != 0 {
		t.Errorf("back to the default: unexpected launches: %q", runs)
	}
}
