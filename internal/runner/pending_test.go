package runner

import (
	"context"
	"go/token"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/coverage"
	"github.com/ethiner/gomutator/internal/instrument"
)

// These tests check that a mutant is Pending until its verdict is settled, and that a mutant without
// a verdict is never saved to the cache.

// TestStatusPredicates checks detected and cacheable for every status, and that a status can be read
// back from the cache exactly if it can be saved.
func TestStatusPredicates(t *testing.T) {
	for _, tt := range []struct {
		status              Status
		detected, cacheable bool
	}{
		{Killed, true, true},
		{Survived, false, true},
		{Timeout, true, true},
		{NoCoverage, false, true},
		{CompileError, false, true},
		{Ignored, false, false},
		{Pending, false, false},
		{Pending + 1, false, false}, // no such status
	} {
		if got := tt.status.detected(); got != tt.detected {
			t.Errorf("%s: detected = %v, want %v", tt.status, got, tt.detected)
		}
		if got := tt.status.cacheable(); got != tt.cacheable {
			t.Errorf("%s: cacheable = %v, want %v", tt.status, got, tt.cacheable)
		}
		if st, ok := statusFromString(tt.status.String()); ok != tt.cacheable || ok && st != tt.status {
			t.Errorf("statusFromString(%q) = %s, %v; want ok = %v", tt.status, st, ok, tt.cacheable)
		}
	}
}

// pendingTools is a toolchain whose tests always pass with no mutant active. With a mutant active, a
// launch ends as verdicts says for its test binary and the key of the mutant, or passes if there is
// nothing for them.
type pendingTools struct {
	toolchain // nil; the other methods are not called
	verdicts  map[string]map[string]Status
}

func (pendingTools) baseline(context.Context, string, string, []string) (time.Duration, error) {
	return time.Millisecond, nil
}

func (p pendingTools) runMutant(_ context.Context, bin, _ string, m instrument.Mutant, _ []string, timeout time.Duration) (launchResult, error) {
	st, ok := p.verdicts[bin][m.Key]
	switch {
	case !ok:
		return launchResult{status: Survived}, nil
	case st == Timeout:
		return launchResult{status: Timeout, took: timeout, cpu: timeout}, nil
	}
	return launchResult{status: st}, nil
}

// pendingWorld returns the mutants of a package p, one per line of its file, and the test sources p
// and q, whose coverage is known and whose switch binaries are built. The only test of each covers
// all mutants except the one with the key uncovered.
func pendingWorld(t *testing.T) (*runEnv, []*testSource, map[string]instrument.Mutant) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "p.go")
	mutants := map[string]instrument.Mutant{}
	var blocks []coverage.Block
	for i, key := range []string{"survives", "killedByP", "loopsInP", "killedByQ", "equivalent", "uncovered"} {
		line := i + 1
		mutants[key] = instrument.Mutant{
			ID: i, Site: i, Key: key, PkgPath: "example.com/p", File: file, Equivalent: key == "equivalent",
			Pos: token.Position{Filename: file, Line: line, Column: 5},
		}
		b := coverage.Block{File: "example.com/p/p.go", StartLine: line, StartCol: 1, EndLine: line, EndCol: 80, Count: 1}
		if key == "uncovered" {
			b.Count = 0
		}
		blocks = append(blocks, b)
	}
	source := func(path, test string) *testSource {
		return &testSource{path: path, bin: path, baselined: true, cov: coverage.NewMap([]string{test}, map[string][]coverage.Block{test: blocks})}
	}
	env := &runEnv{
		cfg: Config{Parallel: 1, NoInfection: true, CrossPackage: true}, rep: &Report{}, b: &builder{excluded: map[int]string{}},
		tc: pendingTools{verdicts: map[string]map[string]Status{
			"example.com/p": {"killedByP": Killed, "loopsInP": Timeout},
			"example.com/q": {"killedByQ": Killed},
		}},
	}
	return env, []*testSource{source("example.com/p", "TestP"), source("example.com/q", "TestQ")}, mutants
}

// TestSelectTestsPending checks that a mutant with covering tests is Pending once its tests are
// selected, and that one without is NoCoverage.
func TestSelectTestsPending(t *testing.T) {
	_, sources, mutants := pendingWorld(t)
	for key, m := range mutants {
		want := Pending
		if key == "uncovered" {
			want = NoCoverage
		}
		if r := selectTests(m, sources); r.Status != want {
			t.Errorf("%s: %s, want %s", key, r.Status, want)
		}
	}
}

// TestRunMutantsPending checks that running the mutants with the tests of one test source settles
// only the verdicts of those that it detects. The others stay Pending, because another test source
// may still detect them.
func TestRunMutantsPending(t *testing.T) {
	env, sources, mutants := pendingWorld(t)
	keys := []string{"survives", "killedByP", "loopsInP", "killedByQ"}
	results := make([]MutantResult, len(keys))
	for i, key := range keys {
		results[i] = selectTests(mutants[key], sources)
	}
	toRun := []int{0, 1, 2, 3}
	for i, want := range [][]Status{
		{Pending, Killed, Timeout, Pending}, // after the tests of p
		{Pending, Killed, Timeout, Killed},  // after those of q
	} {
		s := sources[i]
		if err := env.checkAlone(t.Context(), s, results, toRun); err != nil {
			t.Fatal(err)
		}
		for _, j := range toRun {
			plan(s, &results[j], true, 0)
		}
		if _, err := env.runMutants(t.Context(), s, results, toRun, i == 0); err != nil {
			t.Fatal(err)
		}
		var rest []int
		for j, r := range results {
			if r.Status != want[j] {
				t.Errorf("after the tests of %s: %s is %s, want %s", s.path, keys[j], r.Status, want[j])
			}
			if !r.Status.detected() {
				rest = append(rest, j)
			}
		}
		toRun = rest
	}
}

// TestPkgRunSettles checks that no mutant is Pending once a package has been evaluated with all test
// sources: those that no test detected are Survived, including the equivalent one, which is not run.
func TestPkgRunSettles(t *testing.T) {
	env, sources, mutants := pendingWorld(t)
	want := map[string]Status{
		"survives": Survived, "killedByP": Killed, "loopsInP": Timeout, "killedByQ": Killed, "equivalent": Survived, "uncovered": NoCoverage,
	}
	pr := pkgRun{env: env, p: &instrument.Package{PkgPath: "example.com/p"}, sources: sources}
	for _, m := range mutants {
		pr.mutants = append(pr.mutants, m)
	}
	results, _, err := pr.run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != len(want) {
		t.Fatalf("got %d results, want %d", len(results), len(want))
	}
	for _, r := range results {
		if r.Status != want[r.Key] {
			t.Errorf("%s: %s, want %s", r.Key, r.Status, want[r.Key])
		}
	}
}

// TestSaveSnapshotSkipsUndecided checks that Pending and Ignored results are not saved and do not
// change what an earlier run has saved for these mutants, whether or not there is a count of the
// mutants of the package.
func TestSaveSnapshotSkipsUndecided(t *testing.T) {
	result := func(pkg, key string, st Status) MutantResult {
		return MutantResult{Mutant: instrument.Mutant{Key: key, PkgPath: pkg}, Status: st}
	}
	results := []MutantResult{
		result("p", "evaluated", Killed),
		result("p", "pending", Pending),
		result("p", "ignored", Ignored),
		result("p", "new", Pending), // no earlier entry
		result("undecided", "pending", Pending),
		result("undecided", "ignored", Ignored),
		result("fresh", "pending", Pending), // no earlier entries at all
		result("complete", "evaluated", Survived),
	}
	retried := coverRetryWarning("p", "TestA")
	for _, counted := range []bool{false, true} {
		old := func() *cache.Package {
			return &cache.Package{Warnings: []string{retried, "old"}, Mutants: map[string]cache.Entry{
				"evaluated": {Fingerprint: "old", Status: "Survived"},
				"pending":   {Fingerprint: "old", Status: "Killed", KilledBy: "TestA", Tests: []string{"TestA"}},
				"ignored":   {Fingerprint: "old", Status: "Timeout", Limit: time.Second, Tests: []string{"TestB"}},
			}}
		}
		snap := cache.New("")
		for _, pkg := range []string{"p", "undecided", "complete"} {
			snap.Packages[pkg] = old()
		}
		counts := map[string]int{"complete": 1}
		if counted {
			counts["p"], counts["undecided"], counts["fresh"] = 4, 2, 1
		}
		saveSnapshot(snap, results, map[string][]string{"p": {"new"}, "undecided": {"new"}}, map[string]string{"p": "new", "undecided": "new", "complete": "new"}, counts, nil)

		want := old().Mutants
		want["evaluated"] = cache.Entry{Fingerprint: "new", Status: "Killed"}
		// The warning about the test of an entry that was not evaluated stays with it (Kept).
		if got := snap.Packages["p"]; !reflect.DeepEqual(got, &cache.Package{Mutants: want, Warnings: []string{"new"}, Kept: []string{retried}}) {
			t.Errorf("counted %v: package with one verdict: %+v", counted, got)
		}
		if got := snap.Packages["undecided"]; !reflect.DeepEqual(got, old()) {
			t.Errorf("counted %v: package without a verdict: %+v, want it unchanged", counted, got)
		}
		if got, ok := snap.Packages["fresh"]; ok {
			t.Errorf("counted %v: new package without a verdict: %+v, want none", counted, got)
		}
		// A package that was evaluated as a whole is still replaced, so that old entries go away.
		if got := snap.Packages["complete"]; !reflect.DeepEqual(got, &cache.Package{Mutants: map[string]cache.Entry{"evaluated": {Fingerprint: "new", Status: "Survived"}}}) {
			t.Errorf("counted %v: package that was evaluated as a whole: %+v", counted, got)
		}
	}
}
