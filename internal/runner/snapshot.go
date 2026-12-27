package runner

import (
	"slices"
	"strings"

	"github.com/ethiner/gomutator/internal/cache"
)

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
// Results without a verdict to save (Status.cacheable: Pending and Ignored) are skipped. The previous
// entries of these mutants stay as they are: a package with such a result is merged like those in
// partial (see below), and a package that has nothing else is not touched.
//
// The entries of packages in unstamped (evaluated without a test source that failed with no mutant
// active) do not get the current package hash. The test source may have failed because of the
// environment and not because of a change to the files. If the entries were reused in stage 1 after
// it is fixed, because the files are the same, the results evaluated without it would remain. In
// stage 2, once the test source is fixed, the set of covering tests changes, so the mutants are run
// again.
//
// The entries of packages in partial (only some of the mutants were evaluated, for example because
// of --since or --only) are merged into the previous entries by key. The entries of mutants that
// were not evaluated keep their old package hash, so the next run that includes them does not
// qualify for stage 1 and checks them against the conditions of stage 2. This run's warnings go
// into Warnings, and, of the previous warnings, the retry warnings (coverRetryWarning) about tests
// used by the entries that were not evaluated stay in Kept (keptRetryWarnings; so that
// retryWarnings gives them again when stage 2 reuses those entries). If they were added to
// Warnings, repeating the run without any change would print them in stage 1, and its warnings
// would differ from those of this run, so they are kept separately.
func saveSnapshot(snap *cache.Snapshot, results []MutantResult, warnings map[string][]string, fps map[string]string, partial, unstamped map[string]bool) {
	byPkg := map[string]map[string]cache.Entry{}
	skipped := map[string]bool{} // packages with results that are not saved
	for _, r := range results {
		if !r.Status.cacheable() {
			skipped[r.PkgPath] = true
			continue
		}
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
		if partial[pkg] || skipped[pkg] {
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
