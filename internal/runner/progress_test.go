package runner

import (
	"slices"
	"testing"
	"time"
)

// TestRunProgress checks that Run writes to Progress the number of packages to evaluate, the start
// of each package, the phases of the work, the size of the batch of mutants being evaluated and how
// many of it are done, and the number of launches with a mutant active. A package reused in stage 1
// writes no phase (so that the display shows a line only for packages that did some work).
func TestRunProgress(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, excludeModule, excludeWorld())
	run := func() (*Report, []ProgressState, ProgressState) {
		t.Helper()
		pg := NewProgress()
		var states []ProgressState
		pg.onChange = func(s ProgressState) { states = append(states, s) }
		cfg := c.config()
		cfg.Progress = pg
		rep, _ := c.runConfig(cfg)
		return rep, states, pg.State()
	}

	rep, states, last := run()
	if last.Packages != 2 || last.Index != 2 || last.Package != "example.com/ex/sub" || last.Runs != rep.TestRuns || last.Elapsed <= 0 {
		t.Errorf("last state = %+v; want sub, the second of 2, with %d launches", last, rep.TestRuns)
	}
	phases := map[string][]string{}
	var order []string
	for _, s := range states {
		if s.Package == "" {
			continue
		}
		if !slices.Contains(order, s.Package) {
			order = append(order, s.Package)
			if s.Phase != "" || s.Mutants == 0 {
				t.Errorf("%s: state at the start = %+v; want no phase and some mutants", s.Package, s)
			}
		}
		if s.Phase != "" && !slices.Contains(phases[s.Package], s.Phase) {
			phases[s.Package] = append(phases[s.Package], s.Phase)
		}
		if s.Done > s.Batch {
			t.Errorf("more mutants done than the batch has: %+v", s)
		}
	}
	if !slices.Equal(order, []string{"example.com/ex", "example.com/ex/sub"}) {
		t.Errorf("package order = %v", order)
	}
	for _, pkg := range order {
		for _, want := range []string{"measuring coverage", "building", "evaluating"} {
			if !slices.Contains(phases[pkg], want) {
				t.Errorf("%s: phases %v do not include %s", pkg, phases[pkg], want)
			}
		}
	}
	if last.Batch == 0 || last.Done != last.Batch {
		t.Errorf("last batch: %d / %d done", last.Done, last.Batch)
	}

	// The second run reuses everything in stage 1, so the packages advance but no phase is written.
	_, states, last = run()
	if last.Index != 2 || last.Runs != 0 {
		t.Errorf("last state of the second run = %+v", last)
	}
	for _, s := range states {
		if s.Phase != "" && s.Phase != "loading" {
			t.Errorf("the second run wrote phase %q: %+v", s.Phase, s)
		}
	}
}

// TestProgressPhases checks that, of overlapping phases, the one shown is the last one started that
// has not finished yet.
func TestProgressPhases(t *testing.T) {
	var pg *Progress
	pg.enter("building") // does nothing on nil
	pg.leave("building")
	if s := pg.State(); s != (ProgressState{}) {
		t.Errorf("state of nil = %+v", s)
	}

	pg = NewProgress()
	pg.begin(1)
	pg.startPackage("p", 3)
	pg.enter("building")
	pg.enter("measuring coverage")
	if s := pg.State(); s.Phase != "measuring coverage" {
		t.Errorf("phase = %q, want measuring coverage", s.Phase)
	}
	pg.leave("measuring coverage")
	if s := pg.State(); s.Phase != "building" {
		t.Errorf("phase after the measurement finished = %q, want building, which has not finished yet", s.Phase)
	}
	pg.leave("building")
	if s := pg.State(); s.Phase != "building" {
		t.Errorf("phase after everything finished = %q, want it to stay at the last one, building", s.Phase)
	}
	pg.batchStart(2)
	pg.mutantWaits(true)
	pg.mutantDone(false)
	if s := pg.State(); s.Phase != "evaluating" || s.Batch != 2 || s.Done != 1 || s.Confirming != 1 || s.Killed != 0 || s.Survived != 1 {
		t.Errorf("batch = %+v", s)
	}
	pg.mutantWaits(false)
	pg.mutantRevised()
	if s := pg.State(); s.Done != 1 || s.Confirming != 0 || s.Killed != 1 || s.Survived != 0 {
		t.Errorf("batch after a Survived was detected = %+v", s)
	}
	pg.startPackage("q", 5)
	if s := pg.State(); s.Phase != "" || s.Batch != 0 || s.Done != 0 || s.Killed != 0 || s.Index != 2 || s.Seq != 2 {
		t.Errorf("start of the next package = %+v", s)
	}
	time.Sleep(time.Millisecond)
	if pg.State().Elapsed <= 0 {
		t.Error("elapsed time is 0")
	}
}

// TestRunProgressConfirming checks the numbers of mutants that are detected, undetected, and still to be confirmed.
func TestRunProgressConfirming(t *testing.T) {
	parallelRun(t)
	for _, tt := range []struct {
		name     string
		tests    []*fakeTest
		parallel int
		waits    bool // whether mutants have to wait for a confirmation
		revised  bool // whether a mutant that had survived is detected after all
	}{
		{"nothing to confirm", []*fakeTest{{name: "TestA", covers: []string{"Pos"}, weak: true}}, 2, false, false},
		{"failures", []*fakeTest{{name: "TestA", covers: []string{"Pos"}, survive: []string{batchMutant}}}, 1, true, false},
		{"failures in parallel", []*fakeTest{{name: "TestA", covers: []string{"Pos"}, survive: []string{batchMutant}}}, 4, true, false},
		{"all tests together", []*fakeTest{{name: "TestA", covers: []string{"Pos"}, alone: true, survive: []string{batchMutant}}, {name: "TestB"}}, 2, true, false},
		// TestA fails in the coverage measurement, and passes in a launch at the same time as another one.
		{"passes that do not count", []*fakeTest{{name: "TestA", covers: []string{"Pos"}, coverFlaky: true, crowdPasses: true}}, 2, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: tt.tests})
			c.cacheDir, c.f.crowd = "", tt.revised
			pg := NewProgress()
			var states []ProgressState
			pg.onChange = func(s ProgressState) { states = append(states, s) }
			cfg := c.config()
			cfg.Parallel, cfg.Progress = tt.parallel, pg
			rep, _ := c.runConfig(cfg)
			waited, revised := false, false
			for i, s := range states {
				if s.Killed+s.Survived != s.Done || s.Done > s.Batch || s.Confirming < 0 || s.Confirming > s.Batch {
					t.Fatalf("numbers that do not add up: %+v", s)
				}
				waited = waited || s.Confirming > 0
				revised = revised || i > 0 && s.Batch == states[i-1].Batch && s.Survived < states[i-1].Survived
			}
			if waited != tt.waits || revised != tt.revised {
				t.Errorf("mutants waited: %v, a Survived was detected: %v; want %v, %v", waited, revised, tt.waits, tt.revised)
			}
			last := pg.State()
			if last.Confirming != 0 || last.Done != last.Batch || last.Killed != rep.Count(Killed) || last.Survived != rep.Count(Survived) {
				t.Errorf("last state %+v, want %d Killed and %d Survived", last, rep.Count(Killed), rep.Count(Survived))
			}
		})
	}
}
