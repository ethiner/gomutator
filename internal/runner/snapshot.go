package runner

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/instrument"
)

// runCache holds the previous results and what a run needs to check and save results. The zero value
// means that the cache is not used.
type runCache struct {
	path       string                       // of the snapshot
	snap       *cache.Snapshot              // as read from path; nil if the cache is not used
	fps        map[string]string            // package hashes
	testHashes map[string]map[string]string // see fingerprints
}

// loadCache reads the snapshot for cfg, whose CacheDir is set, and computes the hashes of pkgs and of
// the tests of sources. The cache is not used, neither to reuse results nor to save them, and warning
// says so, if something that affects the results cannot be tracked: if the gomutator executable cannot
// be read, it is unknown whether gomutator has changed, and if GOFLAGS replaces files (fileFlag), their
// contents are not part of any hash.
func loadCache(cfg Config, pkgs []*instrument.Package, sources *sourceSet, envJob *job[map[string]string], depJob *job[depSums]) (c runCache, warning string, err error) {
	tool, err := cache.ToolID()
	if err != nil {
		return runCache{}, fmt.Sprintf("could not read the gomutator executable, so the previous results are not used and this run's results are not saved: %v", err), nil
	}
	goEnv, err := envJob.wait()
	if err != nil {
		return runCache{}, "", err
	}
	if flag := fileFlag(goEnv["GOFLAGS"]); flag != "" {
		return runCache{}, fmt.Sprintf("GOFLAGS contains %s, and changes to the files it points to cannot be tracked, so the previous results are not used and this run's results are not saved", flag), nil
	}
	goWork := goEnv["GOWORK"]
	if goWork == "off" {
		goWork = ""
	}
	// In a workspace, the go.mod files of the loaded packages depend on the patterns, so they are not
	// part of the key. What go.mod controls (the language version and the selected versions) is
	// included per package by fingerprints.
	var goMods []string
	for _, p := range pkgs {
		if p.GoMod != "" && goWork == "" {
			goMods = append(goMods, p.GoMod)
		}
	}
	deps, err := depJob.wait()
	if err != nil {
		return runCache{}, "", err
	}
	env, err := cache.EnvKey(goEnv, goMods, goWork, cfg.ToolVersion, tool)
	if err != nil {
		return runCache{}, "", err
	}
	c.path = filepath.Join(cfg.CacheDir, cache.FileName)
	// Read it even with NoReuse. It is not used for evaluation, but saving must not drop the entries
	// of packages that are not targets of this run.
	c.snap = cache.Load(c.path, env)
	if c.fps, c.testHashes, err = fingerprints(deps, pkgs, env, sources); err != nil {
		return runCache{}, "", err
	}
	return c, "", nil
}

// fileFlag returns the first flag in goflags (the value of GOFLAGS) that makes go read other files in
// place of those of the module: "-modfile" (go.mod and go.sum) or "-overlay" (any file). It returns an
// empty string if there is none.
func fileFlag(goflags string) string {
	for _, f := range splitGoFlags(goflags) {
		name, _, _ := strings.Cut(f, "=")
		switch name {
		case "-modfile", "--modfile":
			return "-modfile"
		case "-overlay", "--overlay":
			return "-overlay"
		}
	}
	return ""
}

// splitGoFlags splits the value of GOFLAGS into flags like go does: they are separated by white space,
// and a flag that contains white space is enclosed in single or double quotes. A quote anywhere but at
// the start of a flag is an ordinary character, and there are no escapes. If the closing quote is
// missing, which go rejects, the flag extends to the end.
func splitGoFlags(s string) []string {
	const space = " \t\r\n"
	var out []string
	for s = strings.TrimLeft(s, space); s != ""; s = strings.TrimLeft(s, space) {
		var f string
		if q := s[:1]; q == `"` || q == "'" {
			f, s, _ = strings.Cut(s[1:], q)
		} else {
			end := strings.IndexAny(s, space)
			if end < 0 {
				end = len(s)
			}
			f, s = s[:end], s[end:]
		}
		out = append(out, f)
	}
	return out
}

// snapshotSaver saves the results of a run so far, all of which must be complete.
type snapshotSaver struct {
	cache     runCache
	rep       *Report             // its Results are saved
	b         *builder            // knows the excluded mutation sites
	counts    map[string]int      // mutantCounts
	warnings  map[string][]string // warnings of each package
	unstamped map[string]bool     // packages for which a test source was dropped because it failed with no mutant active or its coverage could not be measured (saveSnapshot)
	// checkpointErr is the error of the last save made after a package (checkpoint). It does not stop
	// the run, because a later save, which includes the same results, may succeed. It only matters if
	// the run ends early (interrupted).
	checkpointErr error
}

// save writes the snapshot, if the cache is used. It always starts from the snapshot that was read,
// so it can be called again when there are more results. It saves all of them each time, and not only
// those of the last package, because the build for that package may have excluded mutation sites of
// earlier ones (excludeSites).
func (s *snapshotSaver) save() error {
	if s.cache.snap == nil {
		return nil
	}
	excludeSites(s.rep.Results, s.b.excluded)
	next := *s.cache.snap
	next.Packages = maps.Clone(s.cache.snap.Packages)
	saveSnapshot(&next, s.rep.Results, s.warnings, s.cache.fps, s.counts, s.unstamped)
	return next.Save(s.cache.path)
}

// checkpoint saves the results after a package.
func (s *snapshotSaver) checkpoint() { s.checkpointErr = s.save() }

// interrupted returns err, the error that ends the run early, with checkpointErr added if there is one.
func (s *snapshotSaver) interrupted(err error) error {
	if s.checkpointErr != nil {
		return fmt.Errorf("%w (the results of the packages completed before this could not be saved: %v)", err, s.checkpointErr)
	}
	return err
}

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
