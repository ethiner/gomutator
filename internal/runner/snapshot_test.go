package runner

import (
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/instrument"
	"github.com/ethiner/gomutator/internal/mutators"
)

// These tests check when the results of a run stand for a package as a whole and when they are merged with
// the previous entries (snapshotSaver.update), and what a run passes to the store.

const snapPkg = "example.com/snap"

// snapModule is a package with one function per reason for not evaluating a mutant.
var snapModule = map[string]string{
	"go.mod": "module example.com/snap\n\ngo 1.22\n",
	"a.go": `package snap

import "log"

func Pos(n int) bool { return n > 0 }

func Gone(n int) bool { return n == 7 }

func Logs() { log.Println("x") }
`,
	"b.go":      "package snap\n\nfunc Neg(n int) bool { return n < 0 }\n",
	"a_test.go": "package snap\n\nimport \"testing\"\n\nfunc TestAll(t *testing.T) {}\n",
}

// oldFP and newFP are package hashes, for tests that need no real ones.
const oldFP, newFP = "01d", "ee"

// openTestStore returns a store in a new directory with the packages pkgs, saved with the hash oldFP.
func openTestStore(t *testing.T, pkgs map[string]*cache.Package) *cache.SegmentStore {
	t.Helper()
	dir := t.TempDir()
	for path, p := range pkgs {
		u := cache.Update{PkgPath: path, Fingerprint: oldFP, Entries: p.Mutants, Warnings: p.Warnings, Whole: true}
		if err := cache.OpenSegments(dir, "", "env").Save(u); err != nil {
			t.Fatal(err)
		}
	}
	return cache.OpenSegments(dir, "", "env")
}

// saveResults saves results, in which those of a package are next to each other, in the same way as a run
// that evaluated them with the package hash newFP, and returns what it passed to store. The maps are by
// package; for unstamped, see pkgResults.
func saveResults(t *testing.T, store cache.Store, results []MutantResult, warnings map[string][]string, counts map[string]int, unstamped map[string]bool) []cache.Update {
	t.Helper()
	fps := map[string]string{}
	for _, r := range results {
		fps[r.PkgPath] = newFP
	}
	s := &snapshotSaver{cache: runCache{fps: fps}, rep: &Report{}, b: &builder{}, counts: counts}
	for len(results) > 0 {
		pkg := results[0].PkgPath
		n := slices.IndexFunc(results, func(r MutantResult) bool { return r.PkgPath != pkg })
		if n < 0 {
			n = len(results)
		}
		s.evaluated(pkg, results[:n], warnings[pkg], unstamped[pkg])
		results = results[n:]
	}
	updates := s.updates()
	if err := store.Save(updates...); err != nil {
		t.Fatal(err)
	}
	return updates
}

func snapWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{snapPkg: {{name: "TestAll", covers: []string{"Pos", "Gone", "Logs", "Neg"}}}}
}

// TestRunSaveWhole removes a function after a full run and checks, for each way in which the next run can
// leave out mutants, whether its results stand for the package as a whole, so that all other entries are
// obsolete, or are merged with those of the mutants left out.
func TestRunSaveWhole(t *testing.T) {
	parallelRun(t)
	for name, tt := range map[string]struct {
		change func(c *fakeEnv, cfg *Config, all map[string]MutantResult)
		merge  bool
	}{
		"full":     {func(*fakeEnv, *Config, map[string]MutantResult) {}, false},
		"no reuse": {func(_ *fakeEnv, cfg *Config, _ map[string]MutantResult) { cfg.NoReuse = true }, false},
		// Mutants of excluded files and skipped calls do not count as left out.
		"exclude files": {func(_ *fakeEnv, cfg *Config, _ map[string]MutantResult) { cfg.ExcludeFiles = []string{"b.go"} }, false},
		"skip calls": {func(_ *fakeEnv, cfg *Config, _ map[string]MutantResult) {
			cfg.SkipCalls = mutators.DefaultSkipCalls
		}, false},
		// Those ignored by directives do, so that their entries are there when the directive is
		// removed.
		"directive": {func(c *fakeEnv, _ *Config, _ map[string]MutantResult) {
			c.edit("b.go", "return n < 0 }", "return n < 0 } //gomutator:ignore all reason")
		}, true},
		"some mutators": {func(_ *fakeEnv, cfg *Config, _ map[string]MutantResult) { cfg.Mutators = rorOnly }, true},
		"only": {func(c *fakeEnv, cfg *Config, all map[string]MutantResult) {
			cfg.Only = []string{keyOf(c.t, all, "Pos >→>=")}
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			c := newFakeEnv(t, snapModule, snapWorld())
			cfg := c.config()
			cfg.Mutators = nil
			s := spy(&cfg)
			_, all := c.runConfig(cfg)
			if got := slices.Sorted(maps.Keys(c.saved()[snapPkg].Mutants)); !slices.Equal(got, slices.Sorted(maps.Keys(all))) {
				t.Fatalf("first run: saved %q for the mutants %q", got, slices.Sorted(maps.Keys(all)))
			}

			c.edit("a.go", "func Gone(n int) bool { return n == 7 }\n\n", "")
			tt.change(c, &cfg, all)
			_, got := c.runConfig(cfg)
			want := map[string]bool{}
			for k, r := range got {
				if r.Status.cacheable() {
					want[k] = true
				}
			}
			if len(want) == 0 || len(want) >= len(all) {
				t.Fatalf("second run: %d of %d mutants evaluated, want fewer and at least one", len(want), len(all))
			}
			if len(s.saves[0]) != 1 {
				t.Fatalf("second run: the first save has %d packages, want 1", len(s.saves[0]))
			}
			u := s.saves[0][0]
			if have := slices.Sorted(maps.Keys(u.Entries)); !slices.Equal(have, slices.Sorted(maps.Keys(want))) || u.Whole == tt.merge {
				t.Errorf("second run: saved %q (Whole %v), want %q (Whole %v)", have, u.Whole, slices.Sorted(maps.Keys(want)), !tt.merge)
			}
			// Either way, the entries of the mutants left out can still be used.
			saved := c.saved()[snapPkg].Mutants
			for k := range all {
				if _, ok := saved[k]; !ok {
					t.Errorf("second run: the entry of %s is gone", fakeRunName(all[k]))
				}
			}
		})
	}
}

// TestMutantCounts checks which mutants have to be saved for a package to count as evaluated as a
// whole.
func TestMutantCounts(t *testing.T) {
	in := &instrument.Instrumenter{
		Mutants: []instrument.Mutant{
			{Key: "a", PkgPath: "p"}, {Key: "b", PkgPath: "p"}, {Key: "c", PkgPath: "calls"}, {Key: "d", PkgPath: "directive"},
		},
		Ignored: []instrument.IgnoredMutant{
			{Mutant: instrument.Mutant{Key: "e", PkgPath: "calls"}, Call: "log.Println"},
			{Mutant: instrument.Mutant{Key: "f", PkgPath: "directive"}, Reason: "reason"},
		},
		Filtered: map[string]bool{"directive": true},
		Excluded: []instrument.Mutant{{Key: "g", PkgPath: "p"}},
	}
	if got, want := mutantCounts(in, false), map[string]int{"p": 2, "calls": 1}; !maps.Equal(got, want) {
		t.Errorf("all mutators: %v, want %v", got, want)
	}
	if got := mutantCounts(in, true); len(got) != 0 {
		t.Errorf("some mutators: %v, want none", got)
	}
}

// TestSaveResultsMerge checks that results stand for a package as a whole only if all of its mutants are
// saved, and how a run with the same package hash finds them merged with the previous entries. The warnings
// are always those of the run that saved the results. The entries that stay keep their own retried tests,
// which no other entry gets.
func TestSaveResultsMerge(t *testing.T) {
	result := func(key string, st Status, retried ...string) MutantResult {
		return MutantResult{Mutant: instrument.Mutant{Key: key, PkgPath: "p"}, Status: st, retried: retried}
	}
	entry := func(fp string, st Status, retried ...string) cache.Entry {
		return cache.Entry{Fingerprint: fp, Status: st.String(), Retried: retried}
	}
	gone := entry(oldFP, Timeout, "q.TestB")
	retryA, retryC := coverRetryWarning("p", "TestA"), coverRetryWarning("p", "TestC")
	old := func() *cache.Package {
		return &cache.Package{
			Mutants: map[string]cache.Entry{
				"a": entry(oldFP, Survived, "p.TestC"), "b": entry(oldFP, Killed, "p.TestA"), "gone": gone,
			},
			Warnings: []string{"old", retryA, retryC},
		}
	}
	for _, tt := range []struct {
		name      string
		results   []MutantResult
		warnings  []string
		counts    map[string]int
		unstamped bool
		whole     bool
		want      *cache.Package
	}{
		{"all mutants", []MutantResult{result("a", Killed), result("b", CompileError)}, []string{"new"}, map[string]int{"p": 2}, false, true, &cache.Package{
			Mutants: map[string]cache.Entry{"a": entry(newFP, Killed), "b": entry(newFP, CompileError), "gone": gone}, Warnings: []string{"new"},
		}},
		{"one left out", []MutantResult{result("a", Killed)}, []string{"new"}, map[string]int{"p": 2}, false, false, &cache.Package{
			Mutants:  map[string]cache.Entry{"a": entry(newFP, Killed), "b": entry(oldFP, Killed, "p.TestA"), "gone": gone},
			Warnings: []string{"new"},
		}},
		{"one left out, another one retried", []MutantResult{result("a", Killed, "p.TestA", "p.TestC")}, []string{retryA, retryC}, map[string]int{"p": 2}, false, false, &cache.Package{
			Mutants:  map[string]cache.Entry{"a": entry(newFP, Killed, "p.TestA", "p.TestC"), "b": entry(oldFP, Killed, "p.TestA"), "gone": gone},
			Warnings: []string{retryA, retryC},
		}},
		{"one pending", []MutantResult{result("a", Killed), result("b", Pending)}, nil, map[string]int{"p": 2}, false, false, &cache.Package{
			Mutants: map[string]cache.Entry{"a": entry(newFP, Killed), "b": entry(oldFP, Killed, "p.TestA"), "gone": gone},
		}},
		{"no count", []MutantResult{result("a", Killed), result("b", Killed)}, nil, nil, false, false, &cache.Package{
			Mutants: map[string]cache.Entry{"a": entry(newFP, Killed), "b": entry(newFP, Killed), "gone": gone},
		}},
		{"unstamped", []MutantResult{result("a", Killed)}, nil, map[string]int{"p": 2}, true, false, &cache.Package{
			Mutants: map[string]cache.Entry{"a": entry("", Killed), "b": entry(oldFP, Killed, "p.TestA"), "gone": gone},
		}},
		{"nothing to save", []MutantResult{result("a", Pending)}, []string{"new"}, map[string]int{"p": 2}, false, false, old()},
		{"no results", nil, []string{"new"}, map[string]int{"p": 2}, false, false, old()},
	} {
		store := openTestStore(t, map[string]*cache.Package{"p": old(), "other": old()})
		updates := saveResults(t, store, tt.results, map[string][]string{"p": tt.warnings}, tt.counts, map[string]bool{"p": tt.unstamped})
		if whole := len(updates) > 0 && updates[0].Whole; whole != tt.whole {
			t.Errorf("%s: Whole = %v, want %v", tt.name, whole, tt.whole)
		}
		if got := store.Previous("p", newFP); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: saved %+v, want %+v", tt.name, got, tt.want)
		}
		if got := store.Previous("other", newFP); !reflect.DeepEqual(got, old()) {
			t.Errorf("%s: the entries of another package changed to %+v", tt.name, got)
		}
	}
}

// TestExcludeSitesRetried checks that a mutant whose site turns out not to compile after it was
// evaluated is saved without its retried tests, because its new verdict used no test.
func TestExcludeSitesRetried(t *testing.T) {
	results := []MutantResult{
		{Mutant: instrument.Mutant{Site: 0, Key: "a", PkgPath: "p"}, Status: Killed, Tests: []string{"TestA"}, retried: []string{"p.TestA"}},
		{Mutant: instrument.Mutant{Site: 1, Key: "b", PkgPath: "p"}, Status: Killed, Tests: []string{"TestA"}, retried: []string{"p.TestA"}},
	}
	excludeSites(results, map[int]string{0: "does not compile"})
	store := openTestStore(t, nil)
	saveResults(t, store, results, nil, map[string]int{"p": 2}, nil)
	want := map[string]cache.Entry{
		"a": {Fingerprint: newFP, Status: "CompileError", Reason: "does not compile"},
		"b": {Fingerprint: newFP, Status: "Killed", Tests: []string{"TestA"}, Retried: []string{"p.TestA"}},
	}
	if got := store.Current("p", newFP).Mutants; !reflect.DeepEqual(got, want) {
		t.Errorf("saved %+v, want %+v", got, want)
	}
}

// expectMerged checks that, of the entries old of a package, exactly those of the evaluated mutants
// in results were replaced by entries with another package hash, and that all others are unchanged.
func expectMerged(t *testing.T, old, now map[string]cache.Entry, results map[string]MutantResult) {
	t.Helper()
	if have, want := slices.Sorted(maps.Keys(now)), slices.Sorted(maps.Keys(old)); !slices.Equal(have, want) {
		t.Errorf("saved %q, want %q", have, want)
	}
	for k, e := range now {
		if r, ok := results[k]; ok && r.Status.cacheable() {
			if e.Fingerprint == old[k].Fingerprint {
				t.Errorf("the entry of %s, which was evaluated, still has the old package hash", fakeRunName(r))
			}
		} else if !reflect.DeepEqual(e, old[k]) {
			t.Errorf("the entry of %s, which was not evaluated, changed to %+v", k, e)
		}
	}
}
