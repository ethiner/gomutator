package runner

import (
	"slices"
	"testing"
	"time"
)

// These tests check that fast tests are not dropped even when they are not infected, so that fast
// tests do not miss mutants at sites that depend on map order or time.

// TestRunInfectionKeepFast checks that a test whose time in the coverage measurement is shorter
// than fastTestLimit is run, not dropped, even if it was not infected while recording, and that it
// comes after the infected tests. Slow tests are dropped as before.
func TestRunInfectionKeepFast(t *testing.T) {
	parallelRun(t)
	fast, slow := 10*time.Millisecond, 2*fastTestLimit
	for _, tc := range []struct {
		name     string
		set      func(a, b *fakeTest)
		want     string // launches of Pos >→>= (separated by spaces)
		status   Status
		narrowed bool
		uninf    bool
	}{
		// Both are fast and not infected: both run, and TestB detects the mutant (although it is
		// not infected while recording).
		{"fast tests are not dropped", func(a, b *fakeTest) { a.took, b.took = fast, fast }, "TestA TestB", Killed, false, false},
		// TestB is slow, so it is dropped, and only the fast TestA runs. No test is infected while
		// recording, so the mutant is marked.
		{"slow tests are dropped", func(a, b *fakeTest) { a.took, b.took = fast, slow }, "TestA", Survived, true, true},
		// A test that was not measured (0) is not considered fast (in the fake world and the verify
		// model, times are 0).
		{"tests with time 0 are dropped", func(a, b *fakeTest) {}, "", Survived, true, true},
		// Both are fast. The infected test (TestB, the slower of the two) comes first, and the
		// uninfected test that was kept because it is fast (TestA) comes after it.
		{"infected tests come first", func(a, b *fakeTest) {
			a.took, b.took = fast, fastTestLimit/2
			a.weak, b.uninfected = false, nil
		}, "TestB", Killed, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world := infWorld()
			a, b := world["example.com/inf"][0], world["example.com/inf"][1]
			a.uninfected, b.uninfected = []string{"Pos >→>="}, []string{"Pos >→>="}
			tc.set(a, b)
			c := newFakeEnv(t, infModule, world)
			c.isolate = true
			c.cacheDir = ""
			_, got := c.run()
			r := byName(got)["Pos >→>="]
			ran := c.f.runsOf()["Pos >→>="]
			if ran != tc.want || r.Status != tc.status || r.Narrowed != tc.narrowed || r.Uninfected != tc.uninf {
				t.Errorf("launches %q, %s(%s), Narrowed %v, Uninfected %v; want %q, %s, %v, %v",
					ran, r.Status, r.KilledBy, r.Narrowed, r.Uninfected, tc.want, tc.status, tc.narrowed, tc.uninf)
			}
		})
	}
}

// TestRunInfectionKeepFastUninfected checks that a mutant that is covered only by fast tests, none
// of them infected while recording, keeps the "value unchanged while recording" mark (Uninfected)
// even after those tests have run and passed (the hint is the same: no input hits the boundary).
func TestRunInfectionKeepFastUninfected(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	a, b := world["example.com/inf"][0], world["example.com/inf"][1]
	a.took, b.took = 10*time.Millisecond, 10*time.Millisecond
	a.uninfected, b.uninfected = []string{"Pos >→>="}, []string{"Pos >→>="}
	b.survive = []string{"Pos >→>="}
	c := newFakeEnv(t, infModule, world)
	c.isolate = true
	c.cacheDir = ""
	_, got := c.run()
	r := byName(got)["Pos >→>="]
	if l := c.f.launches("Pos >→>="); !slices.Equal(l, []string{"TestA", "TestB"}) || r.Status != Survived || !r.Uninfected || r.Narrowed {
		t.Errorf("launches %v, %s, Uninfected %v, Narrowed %v; want [TestA TestB], Survived, true, false", l, r.Status, r.Uninfected, r.Narrowed)
	}
}
