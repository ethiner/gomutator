package runner

import (
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/ethiner/gomutator/internal/instrument"
)

// These tests check the steps of a selection that no setting uses yet (thin and covered).

// TestSelectionChoose checks that thin sees only the mutants that pick left, cannot change the slice
// of the caller, and does not affect pick, which is also used for mutants that are only reported.
func TestSelectionChoose(t *testing.T) {
	all := func() []instrument.Mutant { return []instrument.Mutant{{Key: "a"}, {Key: "b"}, {Key: "c"}} }
	keys := func(ms []instrument.Mutant) []string {
		var out []string
		for _, m := range ms {
			out = append(out, m.Key)
		}
		return out
	}
	// dropFirst drops the first mutant in place.
	dropFirst := func(ms []instrument.Mutant) []instrument.Mutant { return slices.Delete(ms, 0, 1) }
	bc := map[string]bool{"b": true, "c": true}
	for _, tt := range []struct {
		name         string
		sel          selection
		choose, pick []string
	}{
		{"zero value", selection{}, []string{"a", "b", "c"}, []string{"a", "b", "c"}},
		{"only", selection{only: bc}, []string{"b", "c"}, []string{"b", "c"}},
		{"thin", selection{thin: dropFirst}, []string{"b", "c"}, []string{"a", "b", "c"}},
		{"only and thin", selection{only: bc, thin: dropFirst}, []string{"c"}, []string{"b", "c"}},
	} {
		mutants := all()
		if got := keys(tt.sel.choose(mutants)); !slices.Equal(got, tt.choose) {
			t.Errorf("%s: choose = %q, want %q", tt.name, got, tt.choose)
		}
		if !reflect.DeepEqual(mutants, all()) {
			t.Errorf("%s: choose changed its argument to %q", tt.name, keys(mutants))
		}
		if got := keys(tt.sel.pick(mutants)); !slices.Equal(got, tt.pick) {
			t.Errorf("%s: pick = %q, want %q", tt.name, got, tt.pick)
		}
	}
}

// TestPkgRunCovered checks that covered sees every mutant with the tests selected for it, also those
// that are not run, and that the mutants it keeps get their own verdicts, whichever others are left
// out and in whatever order they are.
func TestPkgRunCovered(t *testing.T) {
	want := map[string]Status{
		"survives": Survived, "killedByP": Killed, "loopsInP": Timeout, "killedByQ": Killed, "equivalent": Survived, "uncovered": NoCoverage, "broken": CompileError,
	}
	names := slices.Sorted(maps.Keys(want))
	for mask := range 1 << len(names) {
		env, sources, mutants := pendingWorld(t)
		env.cfg.Progress = NewProgress()
		broken := mutants["survives"]
		broken.Key, broken.Site, broken.ID = "broken", 100, 100
		mutants["broken"] = broken
		env.b.excluded[100] = "reason"
		keep := map[string]bool{}
		pr := pkgRun{env: env, p: &instrument.Package{PkgPath: "example.com/p"}, sources: sources}
		for i, key := range names {
			keep[key] = mask&(1<<i) != 0
			pr.mutants = append(pr.mutants, mutants[key])
		}
		pr.sel.covered = func(r *MutantResult) bool {
			tests, status := []string{"TestP", "example.com/q.TestQ"}, Pending
			switch r.Key {
			case "uncovered":
				tests, status = nil, NoCoverage
			case "broken":
				tests, status = nil, CompileError
			}
			if !slices.Equal(r.Tests, tests) || r.Status != status {
				t.Errorf("covered got %s as %s with the tests %q, want %s with %q", r.Key, r.Status, r.Tests, status, tests)
			}
			return keep[r.Key]
		}
		results, _, err := pr.run(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var got, kept []string
		for _, r := range results {
			got = append(got, r.Key)
			if r.Status != want[r.Key] {
				t.Errorf("keeping %07b: %s: %s, want %s", mask, r.Key, r.Status, want[r.Key])
			}
		}
		for _, key := range names {
			if keep[key] {
				kept = append(kept, key)
			}
		}
		if !slices.Equal(got, kept) {
			t.Errorf("keeping %07b: results for %q, want %q", mask, got, kept)
		}
		if st := env.cfg.Progress.State(); st.Done != st.Batch || st.Batch > len(kept) {
			t.Errorf("keeping %07b: progress %d of %d, with %d mutants kept", mask, st.Done, st.Batch, len(kept))
		}
		if mask == 0 && env.rep.TestRuns != 0 {
			t.Errorf("no mutant kept: %d launches, want none", env.rep.TestRuns)
		}
	}
}

// TestPkgRunCoveredNoSources checks that covered also applies to a package that no tests evaluate.
func TestPkgRunCoveredNoSources(t *testing.T) {
	env, _, mutants := pendingWorld(t)
	pr := pkgRun{env: env, p: &instrument.Package{PkgPath: "example.com/p"}, mutants: []instrument.Mutant{mutants["survives"], mutants["uncovered"]}}
	pr.sel.covered = func(r *MutantResult) bool { return r.Key == "uncovered" }
	results, _, err := pr.run(t.Context())
	if err != nil || len(results) != 1 || results[0].Key != "uncovered" || results[0].Status != NoCoverage {
		t.Errorf("results %+v, err %v; want only uncovered, NoCoverage", results, err)
	}
}

// TestRunThin checks a whole run whose selection thins out the mutants: the others are neither run
// nor reported, their entries stay in the cache, ignored mutants are still reported, and a dry run
// lists the same mutants.
func TestRunThin(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, snapModule, snapWorld())
	c.edit("b.go", "return n < 0 }", "return n < 0 } //gomutator:ignore all reason")
	cfg := c.config()
	cfg.Mutators = nil
	_, all := c.runConfig(cfg)
	old := c.saved()

	// Change the test, so that nothing can be reused, and keep one mutant per line.
	c.edit("a_test.go", "func TestAll(t *testing.T) {}", "func TestAll(t *testing.T) { _ = 1 }")
	c.f.takeRuns()
	cfg.tuneSelection = func(s *selection) {
		s.thin = func(ms []instrument.Mutant) []instrument.Mutant {
			return slices.CompactFunc(ms, func(a, b instrument.Mutant) bool { return a.File == b.File && a.StartLine == b.StartLine })
		}
	}
	dry := cfg
	dry.DryRun = true
	listed, _ := c.runConfig(dry)
	rep, got := c.runConfig(cfg)
	if n := listed.Count(Pending); n != 3 || rep.Count(Killed) != 3 || len(c.f.takeRuns()) != 3 || rep.Total != len(all) || listed.Total != len(all) {
		t.Errorf("listed %d, killed %d, total %d and %d; want 3, 3, and %d twice", n, rep.Count(Killed), listed.Total, rep.Total, len(all))
	}
	ignored := 0
	for _, r := range all {
		if r.Status == Ignored {
			ignored++
		}
	}
	if ignored == 0 || rep.Count(Ignored) != ignored || listed.Count(Ignored) != ignored {
		t.Errorf("%d and %d ignored, want %d", listed.Count(Ignored), rep.Count(Ignored), ignored)
	}
	expectMerged(t, old[snapPkg].Mutants, c.saved()[snapPkg].Mutants, got)
}

// TestRunCovered checks whole runs whose selection goes by the covering tests. The results are merged
// into the previous entries, a package of which no mutant is left keeps its entries as they are, and
// a later full run evaluates the rest.
func TestRunCovered(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	cfg := c.config()
	cfg.Mutators = nil // otherwise, everything is merged anyway
	byTest := cfg
	byTest.tuneSelection = func(s *selection) {
		s.covered = func(r *MutantResult) bool { return r.PkgPath == cmPkg && slices.Contains(r.Tests, "TestDiscount") }
	}

	// Without previous entries, only the mutants left are saved.
	_, got := c.runConfig(byTest)
	c.expectRan("first run", got, "Discount")
	saved := c.saved()
	expectPackages(t, saved, cmPkg)
	if n := len(saved[cmPkg].Mutants); n == 0 || n != len(got) {
		t.Errorf("first run: %d entries for %d results", n, len(got))
	}
	_, all := c.runConfig(cfg)
	c.f.takeRuns()
	old := c.saved()
	if n := len(old[cmPkg].Mutants) + len(old[cmSub].Mutants); n != len(all) || len(all) <= len(got) {
		t.Fatalf("full run: %d entries for %d mutants, %d of them evaluated before", n, len(all), len(got))
	}

	// If nothing has changed, the selection still goes by the covering tests, and nothing is run.
	rep, got := c.runConfig(byTest)
	c.expectRan("unchanged", got)
	if rep.Reused != len(got) || len(got) == 0 {
		t.Errorf("unchanged: reused %d of %d", rep.Reused, len(got))
	}
	if now := c.saved(); !reflect.DeepEqual(now, old) {
		t.Error("unchanged: the saved results changed")
	}

	// Change the package, so that the entries of the others show that they were left alone, and
	// remove a function.
	c.edit("a_test.go", "Discount(9999) != 9999", "Discount(9998) != 9998")
	c.edit("a.go", "func Unused(a, b int) bool { return a > b }\n\n", "")
	byTest.Progress = NewProgress()
	_, got = c.runConfig(byTest)
	c.expectRan("changed", got, "Discount")
	// The progress goes through both packages, also through the one of which no mutant is left.
	if st := byTest.Progress.State(); st.Packages != 2 || st.Index != 2 || st.Runs < len(got) {
		t.Errorf("changed: progress %+v, want 2 of 2 packages and at least %d launches", st, len(got))
	}
	now := c.saved()
	expectMerged(t, old[cmPkg].Mutants, now[cmPkg].Mutants, got)
	if !reflect.DeepEqual(now[cmSub], old[cmSub]) {
		t.Errorf("changed: the entries of %s, of which no mutant is left, changed", cmSub)
	}

	// Leaving out every mutant runs nothing and saves nothing new.
	none := cfg
	none.tuneSelection = func(s *selection) { s.covered = func(*MutantResult) bool { return false } }
	rep, got = c.runConfig(none)
	c.expectRan("none", got)
	if len(got) != 0 || rep.Total == 0 || !reflect.DeepEqual(c.saved(), now) {
		t.Errorf("none: %d results of %d mutants, or the saved results changed", len(got), rep.Total)
	}

	s := spy(&cfg)
	_, all = c.runConfig(cfg)
	u := s.saves[0][0]
	if have, want := slices.Sorted(maps.Keys(u.Entries)), keysOf(all, cmPkg); u.PkgPath != cmPkg || !u.Whole || !slices.Equal(have, want) {
		t.Errorf("full run at the end: saved %q of %s (Whole %v), want %q", have, u.PkgPath, u.Whole, want)
	}
}

// keysOf returns the sorted keys of those of results that belong to the package pkg.
func keysOf(results map[string]MutantResult, pkg string) []string {
	var keys []string
	for k, r := range results {
		if r.PkgPath == pkg {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}
