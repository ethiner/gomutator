package runner

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/instrument"
)

// runCache holds the store of the previous results and what a run needs to check and save results. The
// zero value means that the cache is not used.
type runCache struct {
	store      cache.Store                  // nil if the cache is not used
	dir        string                       // Config.CacheDir, for messages
	fps        map[string]string            // package hashes
	testHashes map[string]map[string]string // see fingerprints
}

// loadCache opens the cache for cfg, whose CacheDir is set, and computes the hashes of pkgs and of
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
	env, err := cache.EnvKey(goEnv, goMods, goWork, cfg.ToolVersion, tool, cfg.IsolateTests)
	if err != nil {
		return runCache{}, "", err
	}
	c.dir = cfg.CacheDir
	// Open it even with NoReuse. Nothing is looked up then, but the results are saved.
	c.store = cache.OpenSegments(cfg.CacheDir, cfg.CacheSeedDir, env)
	if cfg.wrapStore != nil {
		c.store = cfg.wrapStore(c.store)
	}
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

// snapshotSaver collects the results of a run, package by package, and saves them to the cache. It
// passes only the packages with something new to the store (cache.Store): those evaluated since the last
// save, and those of which a later build changed the results (exclude).
type snapshotSaver struct {
	cache  runCache
	rep    *Report        // its Results are saved
	b      *builder       // knows the excluded mutation sites
	counts map[string]int // mutantCounts
	pkgs   []*pkgResults  // in the order of the results in rep.Results
	// saveErr is the error of the last save. It does not stop the run (commit).
	saveErr error
}

// pkgResults says where the results of one package are and what the cache needs to know about them.
type pkgResults struct {
	path     string
	from, to int      // the results are Report.Results[from:to]
	warnings []string // of the package
	// reused holds the previous results if all of them were used in stage 1. It is nil if the package
	// was evaluated.
	reused *cache.Package
	// unstamped means that a test source was dropped because it failed with no mutant active or its
	// coverage could not be measured (update).
	unstamped bool
	// dirty means that some of the results may not be in the store.
	dirty bool
}

// add adds the results of a package, all of which must be complete, to the report.
func (s *snapshotSaver) add(p pkgResults, results []MutantResult) {
	p.from = len(s.rep.Results)
	s.rep.Results = append(s.rep.Results, results...)
	p.to = len(s.rep.Results)
	s.pkgs = append(s.pkgs, &p)
}

// evaluated adds the results of the package path, which has been evaluated (stage 2). For unstamped,
// see pkgResults.
func (s *snapshotSaver) evaluated(path string, results []MutantResult, warnings []string, unstamped bool) {
	s.add(pkgResults{path: path, warnings: warnings, unstamped: unstamped, dirty: true}, results)
}

// unevaluated adds the results of the package path, for which there was no time and no previous result
// (reuseSome). There is nothing to save, unless its mutation sites were excluded by the build of another
// package (exclude).
func (s *snapshotSaver) unevaluated(path string, results []MutantResult) {
	s.add(pkgResults{path: path, dirty: true}, results)
}

// reused adds the results of the package path, for which stage 1 used the previous results prev. They
// are in the store already, except for mutants whose mutation sites were excluded by the build of an
// earlier package (reuseAll). If there was no time for stage 2, some can be Pending (reuseSome).
func (s *snapshotSaver) reused(path string, results []MutantResult, prev *cache.Package) {
	excluded := slices.ContainsFunc(results, func(r MutantResult) bool { return !r.Reused })
	s.add(pkgResults{path: path, warnings: prev.Warnings, reused: prev, dirty: excluded}, results)
	s.cache.store.Reused(path, s.cache.fps[path])
}

// exclude applies the mutation sites excluded so far to all results (excludeSites). The build for one
// package may exclude sites of earlier ones, whose results may have been saved already, so it marks the
// packages that this changes as dirty.
func (s *snapshotSaver) exclude() {
	for _, p := range s.pkgs {
		if excludeSites(s.rep.Results[p.from:p.to], s.b.excluded) {
			p.dirty = true
		}
	}
}

// save saves what is not in the store yet, if the cache is used. It is for the end of the run: unless that
// fails, it also tells the store that the run is over, with a call without updates.
func (s *snapshotSaver) save() {
	s.checkpoint()
	if s.cache.store != nil && s.saveErr == nil {
		s.commit(nil)
	}
}

// checkpoint saves the results after a package, if there is anything new. If the last save failed, its
// packages are still dirty, so they are saved again.
func (s *snapshotSaver) checkpoint() {
	if s.cache.store == nil {
		return
	}
	if updates := s.updates(); len(updates) > 0 {
		s.commit(updates)
	}
}

// updates returns what the dirty packages have to add to the store, after applying the mutation sites
// excluded so far.
func (s *snapshotSaver) updates() []cache.Update {
	s.exclude()
	return s.pending()
}

// pending returns what the dirty packages have to add to the store. Packages that turn out to have
// nothing to add are left out and are no longer dirty.
func (s *snapshotSaver) pending() []cache.Update {
	var out []cache.Update
	for _, p := range s.pkgs {
		if !p.dirty {
			continue
		}
		if u := s.update(p); len(u.Entries) > 0 {
			out = append(out, u)
		} else {
			p.dirty = false
		}
	}
	return out
}

// commit passes updates, those of all dirty packages, to the store. If that fails, the verdicts are as
// good as ever, so it does not stop the run but only adds a warning. The packages stay dirty, so that
// the next save includes them.
func (s *snapshotSaver) commit(updates []cache.Update) {
	if s.saveErr = s.cache.store.Save(updates...); s.saveErr != nil {
		s.rep.warn(saveWarning(s.cache.dir, s.saveErr))
		return
	}
	for _, p := range s.pkgs {
		p.dirty = false
	}
}

// interrupted returns err, the error that ends the run early. If the results of completed packages
// could not be saved, it tries once more. If that fails too, it adds this to err, because there will be
// no report with a warning.
//
// It does not apply the sites excluded since the last save. They belong to the package that is not
// complete, and the next run finds them again when it builds it. A run with Config.NoReuse has not
// tried to save anything yet, so nothing is saved for it here either.
func (s *snapshotSaver) interrupted(err error) error {
	if s.saveErr != nil {
		s.commit(s.pending())
	}
	if s.saveErr != nil {
		return fmt.Errorf("%w (the results of the packages completed before this could not be saved: %v)", err, s.saveErr)
	}
	return err
}

// mutantCounts returns the number of mutants of each package that a run has to save before its
// results stand for the whole package (whole). It has no count for a package of which the run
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

// whole reports whether n saved results of the package path stand for all its mutants (mutantCounts).
func (s *snapshotSaver) whole(path string, n int) bool {
	count, ok := s.counts[path]
	return ok && n >= count
}

// update returns what this run has to add to the entries of the package p. It has no entries if there
// is nothing to add.
//
// Results without a verdict to save (Status.cacheable: Pending and Ignored) are skipped. If p was
// evaluated, all others are included, whether they were evaluated this time or revalidated and reused in
// stage 2. If p was reused in stage 1, only those that differ from the previous entries are, because
// their mutation sites were excluded.
//
// If as many mutants of a package are saved as there are (whole), the update stands for the package as a
// whole, and its other entries are obsolete (cache.Update.Whole). Otherwise, it is only partly
// evaluated, and the store merges the results with the previous entries by key. It does not matter why
// mutants are missing: they may not have been selected (as with --since or --only) or have no verdict to
// save.
//
// The entries of an unstamped package (evaluated without a test source that failed with no mutant
// active) do not get the current package hash. The test source may have failed because of the
// environment and not because of a change to the files. If the entries were reused in stage 1 after
// it is fixed, because the files are the same, the results evaluated without it would remain. In
// stage 2, once the test source is fixed, the set of covering tests changes, so the mutants are run
// again.
//
// When merging, the entries of mutants that were not evaluated keep their old package hash, so the
// next run that includes them does not qualify for stage 1 and checks them against the conditions of
// stage 2 (with the current hash, stage 1 would reuse what was not evaluated). The warnings of the
// package are always replaced by those of this run, so that repeating the run without any change
// prints the same ones in stage 1. The retry warnings (coverRetryWarning) about the tests used by the
// entries that were not evaluated are not lost: these entries still name the tests (Entry.Retried), so
// retryWarnings gives the warnings again when stage 2 reuses them.
func (s *snapshotSaver) update(p *pkgResults) cache.Update {
	fp := s.cache.fps[p.path]
	u := cache.Update{PkgPath: p.path, Fingerprint: fp, Entries: map[string]cache.Entry{}, Warnings: p.warnings, QuietTests: map[string][]string{}}
	// Both the results evaluated this time and the results revalidated and reused this time count as
	// evaluated with the current hash.
	stamp := fp
	if p.unstamped {
		stamp = ""
	}
	saved := 0
	for _, r := range s.rep.Results[p.from:p.to] {
		if !r.Status.cacheable() || p.reused != nil && r.Reused {
			continue
		}
		e := r.entry(stamp)
		if p.reused != nil && reflect.DeepEqual(e, p.reused.Mutants[r.Key]) {
			continue // excluded last time too
		}
		saved++
		u.Entries[r.Key] = e
		if len(r.quiet) > 0 {
			u.QuietTests[r.Key] = r.quiet
		}
	}
	u.Whole = p.reused == nil && s.whole(p.path, saved)
	return u
}

// entry returns the cache entry of r, whose status must be cacheable, with the package hash fp.
func (r *MutantResult) entry(fp string) cache.Entry {
	e := cache.Entry{
		Fingerprint: fp,
		ScopeHash:   r.ScopeHash,
		Status:      r.Status.String(),
		Tests:       r.Tests,
		AllTests:    r.AllTests,
		KilledBy:    r.KilledBy,
		KilledBySub: r.KilledBySub,
		TestHashes:  r.testHashes,
		Reason:      r.Reason,
		Narrowed:    r.Narrowed,
		Uninfected:  r.Uninfected,
		NoInfection: r.noInfection && r.Status == Survived,
		Together:    r.together,
		Retried:     r.retried,
	}
	if r.Status == Survived {
		e.Unchecked = r.unchecked
	}
	if r.Status == Timeout {
		// A reused Timeout also inherits the limit of its previous entry (if it were set to 0,
		// the next run could not compare limits).
		e.Limit, e.DefaultLimit, e.Took, e.CPU, e.HitLimit = r.limit, r.defaultLimit, r.took, r.cpu, r.HitLimit
	}
	return e
}
