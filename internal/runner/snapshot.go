package runner

import (
	"slices"
	"strings"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/instrument"
)

// mutantCounts returns the number of mutants of each package that a run has to save before its
// results stand for the whole package (saveSnapshot). It has no count for a package of which the run
// cannot evaluate every mutant, whatever it selects:
//
//   - If only some of the mutators are used (subset), that is every package: the mutants of the others
//     were just not created.
//   - Mutants ignored by directives are not evaluated, just as if they had not been created. A
//     directive is a comment and does not change the hash, so the earlier entries can be reused in
//     stage 1 once the directive is removed.
//
// Mutants in files excluded by Config.ExcludeFiles and those left out by Config.SkipCalls are not
// counted, so a package can be saved as a whole without them.
func mutantCounts(in *instrument.Instrumenter, subset bool) map[string]int {
	counts := map[string]int{}
	if subset {
		return counts
	}
	for _, m := range in.Mutants {
		if !in.Filtered[m.PkgPath] {
			counts[m.PkgPath]++
		}
	}
	return counts
}

// keptRetryWarnings returns the retry warnings (coverRetryWarning) about tests used by those
// previous entries prev of package pkg that were not evaluated this time (not in entries), in the
// order of prev.Warnings and then prev.Kept. The tests of an entry have the form used in
// MutantResult.Tests (just the name for tests of pkg, "package path.test name" for other test
// sources; test names contain no dots).
func keptRetryWarnings(pkg string, prev *cache.Package, entries map[string]cache.Entry) []string {
	used := map[string]bool{}
	for k, e := range prev.Mutants {
		if _, ok := entries[k]; ok {
			continue
		}
		for _, t := range e.Tests {
			src := pkg
			if i := strings.LastIndex(t, "."); i >= 0 {
				src, t = t[:i], t[i+1:]
			}
			used[coverRetryWarning(src, t)] = true
		}
	}
	var out []string
	for _, w := range slices.Concat(prev.Warnings, prev.Kept) {
		if used[w] {
			out = appendNew(out, w)
		}
	}
	return out
}

// saveSnapshot puts the entries of the packages with results from this run into snap. The entries
// of packages that were not targets of this run are kept.
//
// Results without a verdict to save (Status.cacheable: Pending and Ignored) are skipped, and a package
// that has nothing else is not touched.
//
// If as many mutants of a package are saved as counts says (mutantCounts), its entries are replaced
// as a whole, so that those of mutants that no longer exist go away. Otherwise, or if there is no
// count for the package, it is only partly evaluated, and the results are merged into the previous
// entries by key. It does not matter why mutants are missing: they may not have been selected (as with
// --since or --only) or have no verdict to save.
//
// The entries of packages in unstamped (evaluated without a test source that failed with no mutant
// active) do not get the current package hash. The test source may have failed because of the
// environment and not because of a change to the files. If the entries were reused in stage 1 after
// it is fixed, because the files are the same, the results evaluated without it would remain. In
// stage 2, once the test source is fixed, the set of covering tests changes, so the mutants are run
// again.
//
// When merging, the entries of mutants that were not evaluated keep their old package hash, so the
// next run that includes them does not qualify for stage 1 and checks them against the conditions of
// stage 2 (with the current hash, stage 1 would reuse what was not evaluated). This run's warnings go
// into Warnings, and, of the previous warnings, the retry warnings (coverRetryWarning) about tests
// used by the entries that were not evaluated stay in Kept (keptRetryWarnings; so that
// retryWarnings gives them again when stage 2 reuses those entries). If they were added to
// Warnings, repeating the run without any change would print them in stage 1, and its warnings
// would differ from those of this run, so they are kept separately.
func saveSnapshot(snap *cache.Snapshot, results []MutantResult, warnings map[string][]string, fps map[string]string, counts map[string]int, unstamped map[string]bool) {
	byPkg := map[string]map[string]cache.Entry{}
	saved := map[string]int{} // number of results saved for each package
	for _, r := range results {
		if !r.Status.cacheable() {
			continue
		}
		saved[r.PkgPath]++
		if byPkg[r.PkgPath] == nil {
			byPkg[r.PkgPath] = map[string]cache.Entry{}
		}
		e := cache.Entry{
			// Both the results evaluated this time and the results revalidated and reused this time
			// count as evaluated with the current hash.
			Fingerprint: fps[r.PkgPath],
			ScopeHash:   r.ScopeHash,
			Status:      r.Status.String(),
			Tests:       r.Tests,
			AllTests:    r.AllTests,
			KilledBy:    r.KilledBy,
			TestHashes:  r.testHashes,
			Reason:      r.Reason,
			Narrowed:    r.Narrowed,
			Uninfected:  r.Uninfected,
			NoInfection: r.noInfection && r.Status == Survived,
			Together:    r.together,
		}
		if r.Status == Survived {
			e.Unchecked = r.unchecked
		}
		if r.Status == Timeout {
			// A reused Timeout also inherits the limit of its previous entry (if it were set to 0,
			// the next run could not compare limits).
			e.Limit, e.DefaultLimit, e.Took, e.CPU = r.limit, r.defaultLimit, r.took, r.cpu
		}
		if unstamped[r.PkgPath] {
			e.Fingerprint = ""
		}
		byPkg[r.PkgPath][r.Key] = e
	}
	for pkg, entries := range byPkg {
		if n, ok := counts[pkg]; !ok || saved[pkg] < n {
			merged := map[string]cache.Entry{}
			var kept []string
			if prev := snap.Packages[pkg]; prev != nil {
				for k, e := range prev.Mutants {
					merged[k] = e
				}
				for _, w := range keptRetryWarnings(pkg, prev, entries) {
					if !slices.Contains(warnings[pkg], w) {
						kept = append(kept, w)
					}
				}
			}
			for k, e := range entries {
				merged[k] = e
			}
			snap.Packages[pkg] = &cache.Package{Mutants: merged, Warnings: warnings[pkg], Kept: kept}
			continue
		}
		snap.Packages[pkg] = &cache.Package{Mutants: entries, Warnings: warnings[pkg]}
	}
}
