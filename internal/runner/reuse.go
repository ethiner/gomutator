package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/identity"
	"github.com/ethiner/gomutator/internal/instrument"
)

func statusFromString(s string) (Status, bool) {
	for _, st := range []Status{Killed, Survived, Timeout, NoCoverage, CompileError} {
		if st.String() == s {
			return st, true
		}
	}
	return 0, false
}

// fingerprints returns the hashes used to decide whether each package is the same as last time, and
// the test hashes.
//
// The hash of a package includes the environment (env), all top-level declarations of its non-test
// sources (normalized AST, including declarations without mutants), its test files and testdata,
// and the hashes of the imported packages loaded this time. From imported packages, only the code
// part without tests is used (changing the tests of an imported package does not change the results
// of the importing one). The code of an imported package includes the code of its own imports, so
// changes further down propagate as well.
//
// Following imports only goes through the packages loaded this time. Local dependencies that this
// chain does not reach (packages that were not loaded, and loaded packages that can be reached only
// through them) are selected from the transitive dependencies in go list, and the hashes of their
// file contents are added (unreached). If there is nothing to add, the hash is the same as without
// this step. The files of the standard library and of external modules are not included. For
// external modules, depHashes includes the version selected by go.
//
// What cannot be tracked through the AST of the sources (cgo Go files, go:embed files, non-Go
// sources, module versions, and local packages imported only by tests) is computed by depHashes and
// added. The language version of the package's module is added too.
//
// With --cross-package (sources.cross; a nil sources means without it), a marker (cross) is added
// and, if there are other test sources A that link B, the code of A (code if it was loaded, the
// hash of its files if not) and the test files and testdata of A are added too (because the tests
// of A are used to evaluate B). The test hashes of test sources that were not loaded are also
// returned. The part of the code hash of a test source A that is A's own (own for a loaded one,
// without imported packages) is also stored in the testSource of A (code), and testHashesFor adds
// it to the hashes of A's tests used to evaluate B. Without the flag, neither is added, so the
// hashes are the same as before the flag existed.
func fingerprints(deps depSums, pkgs []*instrument.Package, env string, sources *sourceSet) (map[string]string, map[string]map[string]string, error) {
	own := map[string]string{}      // only non-test sources
	testsAll := map[string]string{} // test files and testdata
	tests := map[string]map[string]string{}
	byPath := map[string]*instrument.Package{}
	for _, p := range pkgs {
		byPath[p.PkgPath] = p
		// Sort the hashes of the top-level declarations and the imports before combining them, so
		// that the result does not depend on which file a declaration is in. Moving a function to
		// another file changes nothing.
		var decls []string
		for _, f := range p.Files {
			for _, d := range f.Decls {
				if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.IMPORT {
					for _, s := range g.Specs {
						decls = append(decls, "import "+identity.HashNode(s))
					}
					continue
				}
				decls = append(decls, identity.HashNode(d))
			}
		}
		sort.Strings(decls)
		// The language version (the go line of go.mod) changes the meaning of the code of the
		// package, so it goes both into the code part that propagates to importing packages and
		// into the shared part of the tests, which makes all tests of this package run again. In a
		// workspace, go.mod is not part of the environment key, so this is the only place where the
		// language version of a loaded package is tracked.
		lang := "go " + p.GoVersion
		parts := append([]string{env, p.PkgPath, p.Name, lang, "files " + deps.code[p.PkgPath]}, decls...)
		// If there is a go list result, read only the test files used under the current build
		// settings (so that a test with the same name in a file excluded by build constraints does
		// not overwrite the hash of the one in use). Otherwise, look at the directory.
		var files []string
		if lp, ok := deps.local[p.PkgPath]; ok {
			files = lp.testFiles()
		}
		th, all, err := cache.TestHashes(p.Dir, files, identity.Hash(lang, deps.tests[p.PkgPath]))
		if err != nil {
			return nil, nil, err
		}
		tests[p.PkgPath] = th
		testsAll[p.PkgPath] = all
		own[p.PkgPath] = identity.Hash(parts...)
	}
	unreached, err := unreachedDeps(deps.local, byPath)
	if err != nil {
		return nil, nil, err
	}
	// code combines the non-test sources, the code of the imported packages, and the dependencies
	// that the chain does not reach.
	code := map[string]string{}
	var codeFP func(p *instrument.Package) string
	codeFP = func(p *instrument.Package) string {
		if h, ok := code[p.PkgPath]; ok {
			return h
		}
		parts := []string{own[p.PkgPath]}
		var imps []string
		for _, imp := range p.Types.Imports() {
			imps = append(imps, imp.Path())
		}
		sort.Strings(imps)
		for _, path := range imps {
			if q, ok := byPath[path]; ok {
				parts = append(parts, path, codeFP(q))
			}
		}
		if u, ok := unreached[p.PkgPath]; ok {
			// An import path contains no spaces, so this cannot be confused with the pairs of
			// imported packages.
			parts = append(parts, " unreached", u)
		}
		code[p.PkgPath] = identity.Hash(parts...)
		return code[p.PkgPath]
	}
	// srcCode holds the non-test code of the test sources (--cross-package).
	srcCode := map[string]string{}
	cross := sources != nil && sources.cross
	if cross {
		for _, s := range sources.sorted {
			if q, ok := byPath[s.path]; ok {
				srcCode[s.path] = codeFP(q)
				continue
			}
			// A test source that was not loaded (such as a package that contains only test files).
			// Include the language version too.
			lp, ok := deps.local[s.path]
			if !ok {
				continue
			}
			h, err := lp.hashSource()
			if err != nil {
				return nil, nil, err
			}
			srcCode[s.path] = h
			th, all, err := cache.TestHashes(s.dir, lp.testFiles(), identity.Hash("go "+s.goVersion, deps.tests[s.path]))
			if err != nil {
				return nil, nil, err
			}
			tests[s.path] = th
			testsAll[s.path] = all
		}
	}
	if cross {
		// testHashesFor adds only the code of the test source itself (without imported packages).
		// If imported packages were included, just changing the patterns without changing any file
		// (how an imported package is represented depends on whether it is loaded) would cause
		// results from other test sources to be evaluated again. This is the same approximation as
		// for the tests of the package itself, which do not track edits to what they call. For a
		// test source that was not loaded, it is the hash of its own files to begin with.
		for _, s := range sources.sorted {
			if _, ok := byPath[s.path]; ok {
				s.code = own[s.path]
			} else {
				s.code = srcCode[s.path]
			}
		}
	}
	fps := map[string]string{}
	for _, p := range pkgs {
		parts := []string{codeFP(p), testsAll[p.PkgPath]}
		if cross {
			// Changing the flag or the mode must not reuse results in stage 1. The marker for full
			// mode is cross, the same as before the modes were separated.
			parts = append(parts, "cross")
			if !sources.all {
				parts = append(parts, "uncovered")
			}
			for _, s := range sources.linking(p.PkgPath) {
				if s.path != p.PkgPath {
					parts = append(parts, s.path, srcCode[s.path], testsAll[s.path])
				}
			}
		}
		fps[p.PkgPath] = identity.Hash(parts...)
	}
	return fps, tests, nil
}

// testHashesFor makes the test hashes of the test sources sources, used to evaluate the mutants of
// package pkg, available in the same form as in MutantResult.Tests (just the name for tests of pkg,
// "package path.test name" for others). It returns nil if tests is nil (the cache is not used).
//
// The hash of A's own non-test code (testSource.code, set by fingerprints; without imported
// packages) is added to the hashes of the tests of another test source A. Changing the code of A
// (such as A.F, which calls B) changes how the tests of A use B, so this keeps the results of B
// that were evaluated with the tests of A from being reused (this errs on the safe side; it is not
// added to the tests of the package itself, so nothing changes without the flag). Edits to the
// packages that A imports (including B itself) are not tracked (the same approximation as for the
// tests of the package itself).
func testHashesFor(tests map[string]map[string]string, pkg string, sources []*testSource) map[string]string {
	if tests == nil {
		return nil
	}
	if len(sources) == 0 || len(sources) == 1 && sources[0].path == pkg {
		return tests[pkg]
	}
	out := map[string]string{}
	for _, s := range sources {
		for name, h := range tests[s.path] {
			if s.path != pkg {
				h = identity.Hash(h, " code", s.code)
			}
			out[s.testName(pkg, name)] = h
		}
	}
	return out
}

// unreachedDeps returns, for each loaded package (loaded), the file hashes of the local
// dependencies that following imports does not reach. Packages with nothing to add are not
// returned.
//
// The chain reaches the packages that can be reached by following only the imports of loaded
// packages (the same as codeFP in fingerprints). local is created by depHashes from go list and
// holds the transitive dependencies (Deps). If it is empty, nothing is returned.
func unreachedDeps(local map[string]*listedPkg, loaded map[string]*instrument.Package) (map[string]string, error) {
	reached := map[string]map[string]bool{}
	var reach func(p *instrument.Package) map[string]bool
	reach = func(p *instrument.Package) map[string]bool {
		if r, ok := reached[p.PkgPath]; ok {
			return r
		}
		r := map[string]bool{}
		for _, imp := range p.Types.Imports() {
			if q, ok := loaded[imp.Path()]; ok {
				r[q.PkgPath] = true
				maps.Copy(r, reach(q))
			}
		}
		reached[p.PkgPath] = r
		return r
	}
	sums := map[string]string{} // file hashes; each package is read only once
	out := map[string]string{}
	for path, p := range loaded {
		lp, ok := local[path]
		if !ok {
			continue
		}
		r := reach(p)
		var parts []string
		for _, d := range slices.Sorted(slices.Values(lp.Deps)) {
			q, ok := local[d]
			if !ok || d == path || r[d] {
				continue
			}
			h, ok := sums[d]
			if !ok {
				var err error
				if h, err = q.hashSource(); err != nil {
					return nil, err
				}
				sums[d] = h
			}
			parts = append(parts, d, h)
		}
		if len(parts) > 0 {
			out[path] = identity.Hash(parts...)
		}
	}
	return out, nil
}

// reuseAll creates the results of mutants from the previous entries (stage 1). ok is false if, for
// any of them, there is no entry, the package hash of the entry differs from the current fp, the
// current limit timeout is longer than the limit of a Timeout entry, or the run does not select by
// infection (noInfection) and the entry was narrowed by infection (Narrowed). Mutation sites that
// are already excluded (excluded; by the build of an earlier package) become CompileError without
// looking at the entries.
func reuseAll(mutants []instrument.Mutant, prev *cache.Package, excluded map[int]string, fp string, timeout time.Duration, noInfection bool) ([]MutantResult, bool) {
	results := make([]MutantResult, len(mutants))
	for i, m := range mutants {
		if reason, ok := excluded[m.Site]; ok {
			results[i] = MutantResult{Mutant: m, Status: CompileError, Reason: reason}
			continue
		}
		e, ok := prev.Mutants[m.Key]
		if !ok || e.Fingerprint != fp || e.ScopeHash != m.ScopeHash || !e.WithinLimit(timeout) || !e.ReusableIn(noInfection) {
			return nil, false
		}
		st, ok := statusFromString(e.Status)
		if !ok {
			return nil, false
		}
		results[i] = MutantResult{
			Mutant: m, Status: st, Tests: e.Tests, AllTests: e.AllTests, KilledBy: e.KilledBy,
			Reason: e.Reason, Reused: true, testHashes: e.TestHashes, limit: e.Limit, defaultLimit: e.DefaultLimit, took: e.Took, cpu: e.CPU,
			Narrowed: e.Narrowed, Uninfected: e.Uninfected, noInfection: e.NoInfection, together: e.Together,
		}
	}
	return results, true
}

// runEnv holds what is shared across packages within Run.
type runEnv struct {
	cfg      Config
	dir, tmp string
	rep      *Report
	b        *builder
	tc       toolchain
	patterns []string // patterns used for loading (Config.Patterns; ./... if empty)
}

// measure builds the coverage binary of the test source s and runs its tests one at a time to
// measure their coverage. It does so only once per Run. If the build or the listing of the tests
// fails (go or the test binary exited with a nonzero code), it remembers this in s.covErr and
// s.covWarning and from then on returns the same error without trying again. If the run was
// canceled or a process could not be started, it returns the error without remembering it (as in
// baseline, so that this is not mistaken for a failure and the test source is not dropped).
func (e *runEnv) measure(ctx context.Context, s *testSource) error {
	if s.cov != nil {
		return nil
	}
	if s.covErr != nil {
		return s.covErr
	}
	failed := func(err error, stage string) error {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && ctx.Err() == nil {
			s.covErr = err
			s.covWarning = coverFailureWarning(s.path, stage)
		}
		return err
	}
	covBin := s.binPath(e.tmp, "cover.")
	e.rep.CoverBuilds++
	limit := cmp.Or(e.cfg.coverPkgLimit, maxCoverPkg)
	if err := e.tc.buildCover(ctx, e.dir, s.path, coverPkgs(s.links, e.patterns, limit), covBin); err != nil {
		return failed(err, "building for coverage")
	}
	cov, err := e.tc.measure(ctx, covBin, s.dir, filepath.Join(e.tmp, "cover", strconv.Itoa(s.index)), e.cfg.Parallel)
	if err != nil {
		// Tests that fail when run one at a time go into Failed and are not an error. The only
		// error with a nonzero exit code is a failure to list the tests (-test.list).
		return failed(fmt.Errorf("%s: %w", s.path, err), "listing the tests")
	}
	s.cov = cov
	if len(cov.Failed) > 0 {
		s.warnings = append(s.warnings, isolatedFailureWarning(s.path, cov.Failed, e.cfg.CrossPackage))
	}
	for _, t := range cov.Retried {
		s.warnings = append(s.warnings, coverRetryWarning(s.path, t))
	}
	return nil
}

// baseline runs all tests once with no mutant active, using the switch binary of the test source s
// (which must have been built). It does so only once per Run. If a test fails (the test binary
// exited with a nonzero code), it remembers this in s.baselineErr and s.baselineWarning and from
// then on returns the same error without trying again. If the run was canceled or the test binary
// could not be launched, it returns the error without remembering it (so that this is not mistaken
// for a test failure and results without the test source are not saved). On a failure, it checks
// whether the wrappers of map ranges are the cause (unwrapMapRanges).
func (e *runEnv) baseline(ctx context.Context, s *testSource) error {
	if s.baselined {
		return nil
	}
	if s.baselineErr != nil {
		return s.baselineErr
	}
	took, err := e.runBaseline(ctx, s, nil)
	if err != nil && s.baselineErr != nil {
		took, err = e.unwrapMapRanges(ctx, s, err)
	}
	if err != nil {
		return err
	}
	s.took, s.baselined = took, true
	return nil
}

// unwrapMapRanges checks whether the wrappers of map ranges (which vary the map order while
// recording) are the cause when the baseline run of the test source s failed (failed). It removes
// the wrappers in the package of s, rebuilds the binary of s, and runs the tests again. If they
// still fail, it removes the wrappers in all packages and tries once more (the binary of s also
// contains the wrappers of the other packages that s links). Even if there are no wrappers to
// remove, if the binary of s was built before wrappers were removed for another test source
// (s.mapDrops), it is rebuilt with the current overlay and tried again.
//
// If the tests pass without the wrappers, it runs the original binary with the wrappers once more,
// and only if that fails again does it take the wrappers to be the cause, leave them removed, and
// add a warning. If the original binary passes too, the failure was a flake unrelated to the
// wrappers, so it restores the wrappers and the binary and, in line with the first run, returns the
// error of that run as a failure with no mutant active (the same as for a package without
// wrappers). If there are no wrappers to remove, or if the tests fail without them too, it returns
// the error of the failed run (s.baselineErr and s.baselineWarning are those of the last run). If
// the tests fail without the wrappers too, the wrappers are not the cause, so it restores the
// removed wrappers and the binary of s (so that the wrappers of packages built later do not stay
// silently removed).
//
// On cancellation, on failure to launch the test binary, and on failure to write the overlay or to
// build, it restores the wrappers and the binary, clears s.baselineErr and s.baselineWarning, and
// returns the error (if this were remembered as a test failure, baselineTests would report results
// without the test source). The wrappers can affect tests that count allocations, as with
// AllocsPerRun, and tests that look at the name of the calling function (the body of a wrapped
// range becomes a function).
func (e *runEnv) unwrapMapRanges(ctx context.Context, s *testSource, failed error) (time.Duration, error) {
	if e.b == nil || e.b.in == nil {
		return 0, failed
	}
	orig, origDrops := s.bin, s.mapDrops
	first, firstErr, firstWarning := failed, s.baselineErr, s.baselineWarning
	var restores []func()
	undo := func() error {
		s.bin, s.mapDrops = orig, origDrops
		if len(restores) == 0 {
			return nil
		}
		for _, r := range restores {
			r()
		}
		restores = nil
		return e.b.regenerate()
	}
	abort := func(err error) (time.Duration, error) {
		err = errors.Join(err, undo())
		s.baselineErr, s.baselineWarning = nil, ""
		return 0, err
	}
	for i, pkg := range []string{s.path, ""} {
		restore := e.b.in.DropMapRanges(pkg)
		if restore != nil {
			restores = append(restores, restore)
			if err := e.b.regenerate(); err != nil {
				return abort(err)
			}
		} else if pkg != "" || s.mapDrops == e.b.mapDrops {
			continue
		}
		bin := s.binPath(e.tmp, "nomap"+strconv.Itoa(i))
		if err := e.b.build(ctx, s.path, bin); err != nil {
			return abort(err)
		}
		s.bin, s.baselineErr, s.baselineWarning = bin, nil, ""
		took, err := e.runBaseline(ctx, s, nil)
		if err != nil {
			if s.baselineErr == nil {
				return abort(err) // canceled or failed to launch
			}
			failed = err
			continue
		}
		// Check with the original, wrapped binary that this is not a flake.
		s.bin = orig
		if _, err := e.runBaseline(ctx, s, nil); err == nil {
			// It passed with the wrappers too, so they are not the cause and it was a flake.
			// Restore the wrappers and the binary and, in line with the first run, treat it as a
			// failure with no mutant active (the same as for a package without wrappers; the flake
			// is neither let through silently nor blamed on the wrappers).
			if err := undo(); err != nil {
				return abort(err)
			}
			s.baselineErr, s.baselineWarning = firstErr, firstWarning
			return 0, first
		} else if s.baselineErr == nil {
			return abort(err)
		}
		// The recordings and alone checks made with the wrapped binary may have failed because of
		// the wrappers, so discard them (they are made again when needed).
		s.bin, s.baselineErr, s.baselineWarning, s.rec, s.alone, s.aloneTook = bin, nil, "", nil, nil, nil
		if restore != nil {
			e.b.mapDrops++
		}
		s.mapDrops = e.b.mapDrops
		e.b.mapWarnings = append(e.b.mapWarnings, mapRangeBaselineWarning(s.path, pkg))
		return took, nil
	}
	if err := undo(); err != nil {
		return abort(err)
	}
	return 0, failed
}

// mapRangeBaselineWarning is the warning for when the baseline run failed only with map ranges
// wrapped and the wrappers were removed. pkg is the package whose wrappers were removed (all
// packages if empty).
func mapRangeBaselineWarning(source, pkg string) string {
	what := pkg + "'s map ranges"
	if pkg == "" {
		what = "the map ranges of any package"
	}
	return fmt.Sprintf("%s: the tests failed with no mutant active when map ranges were wrapped, so the test binary was rebuilt without wrapping %s"+
		" (infection recording runs that vary the map order are then the same as the natural order there)", source, what)
}

// baselineTests runs all tests of s, a test source used to evaluate other packages, together with
// no mutant active (baseline; once per Run) for the sake of a batch batch (indexes into results)
// that uses units that run all tests together (a test source with a test that fails alone, or units
// that use a test that also failed the alone check). If the run fails, it returns all of batch as
// mutants that cannot use s. It does nothing if all tests have already been run.
//
// Units that run tests alone are backed by the recordings and the alone checks, which show that the
// tests pass alone, so they are not handled here (running all tests together with no mutant active
// backs only the units that are evaluated by running tests together). This function used to run the
// union of the tests used by the batch, and subsets per mutant, but since evaluation also runs
// tests alone, it is called only for units of all tests. The path for subsets was no longer reached
// and has been removed.
//
// The first test that failed goes into s.baselineWarning (the warning). Cancellation and failure to
// launch are returned as errors.
func (e *runEnv) baselineTests(ctx context.Context, s *testSource, batch []int) ([]int, error) {
	if s.baselined || len(batch) == 0 {
		return nil, nil
	}
	if err := e.baseline(ctx, s); err != nil {
		if s.baselineErr == nil {
			return nil, err // canceled or failed to launch
		}
		return slices.Clone(batch), nil
	}
	return nil, nil
}

// runBaseline performs one baseline run. If a test fails, it remembers this in s.baselineErr and
// s.baselineWarning (cancellation and failure to launch are not remembered; see baseline).
func (e *runEnv) runBaseline(ctx context.Context, s *testSource, args []string) (time.Duration, error) {
	took, err := e.tc.baseline(ctx, s.bin, s.dir, args)
	var exitErr *exec.ExitError
	if errors.Is(err, errBaselineFailed) && errors.As(err, &exitErr) && ctx.Err() == nil {
		fw := &failWatcher{}
		fmt.Fprintln(fw, err.Error())
		s.baselineErr = fmt.Errorf("%s: %w", s.path, err)
		s.baselineWarning = baselineFailureWarning(s.path, fw.name())
		return 0, s.baselineErr
	}
	if err != nil {
		return 0, fmt.Errorf("%s: %w", s.path, err)
	}
	return took, nil
}

// pkgRun evaluates one package that differs from last time (stage 2).
type pkgRun struct {
	env *runEnv
	p   *instrument.Package
	// sources holds the test sources used to evaluate the mutants of this package: the package
	// itself first and the rest in import path order (without Config.CrossPackage, only the package
	// itself).
	sources    []*testSource
	mutants    []instrument.Mutant
	prev       *cache.Package    // previous results; nil if there are none
	testHashes map[string]string // test hashes of this run (looked up in the same form as in Tests); nil if the cache is not used
	// dropped means that a test source that failed with no mutant active was dropped from the
	// evaluation of this package (set by run).
	dropped bool
}

// run measures the coverage and runs only the mutants whose previous results cannot be used. The
// switch binary of the package itself is built at the same time as the coverage is measured if
// there are no previous entries (there will almost certainly be mutants to run). If there are, it
// is built only if there are mutants to run.
//
// The test sources are processed one at a time in the order of pr.sources. For a test source s, it
// collects the mutants that are not detected yet (neither Killed nor Timeout) and that are covered
// by tests of s, builds the binary of s (once per Run), decides which tests to run with the
// recordings and the alone checks, and runs the mutants in parallel. If there are no such mutants,
// the binary of s is not built. Mutants that remain after all test sources are Survived. builder
// cannot be used concurrently, so builds happen only between test sources.
//
// All tests are run with no mutant active only for the package's own test source (s is this
// package) and for other test sources that have units that run all tests together (test sources
// with a test that fails alone, and units that use a test that also failed the alone check). For
// tests that are run alone, the recordings and the alone checks show that they pass alone. If that
// run of all tests fails for a test source s of another package, it does not stop but adds a
// warning, and s is not used to evaluate the mutants whose units run tests together. The tests of s
// are removed from the Tests and test hashes of the collected mutants (otherwise, after s is fixed,
// entries evaluated with tests that were never run would be reused), and a mutant with no other
// test source to run becomes NoCoverage. If the coverage build or the measurement of s fails, it
// also adds a warning and does not use s at all. If s is this package, both cases stop with an
// error. When a test source was dropped, the entries do not get the hash of this package
// (pr.dropped; saveSnapshot).
func (pr *pkgRun) run(ctx context.Context) ([]MutantResult, []string, error) {
	p, e := pr.p, pr.env
	results := make([]MutantResult, len(pr.mutants))
	if len(pr.sources) == 0 {
		// There are no tests that use this package for evaluation, so no mutant has covering tests.
		for i, m := range pr.mutants {
			results[i] = MutantResult{Mutant: m, Status: NoCoverage}
		}
		return results, nil, nil
	}
	// Decide the mutants to run by the sites that were excluded before this build, just as without
	// building ahead (so that if this build fails after excluding sites, it is an error).
	excludedBeforeBuild := maps.Clone(e.b.excluded)
	var own *testSource
	if s := pr.sources[0]; s.path == p.PkgPath {
		own = s
	}
	var early *job[struct{}]
	var earlyErr error
	if pr.prev == nil && own != nil && own.bin == "" {
		bin := own.binPath(e.tmp, "")
		// Only this job touches builder until it finishes.
		early = start(ctx, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, e.b.build(ctx, own.path, bin)
		})
		// On Windows, a running go command gets in the way of cleaning up the temporary directory,
		// so wait for it to finish before returning.
		defer early.stop()
	}
	var warnings []string
	var sources []*testSource // test sources whose coverage could be measured (in the order of pr.sources)
	measure := func(ss []*testSource) error {
		for _, s := range ss {
			if err := e.measure(ctx, s); err != nil {
				if s.covErr == nil || s == own {
					return err
				}
				warnings = append(warnings, s.covWarning)
				pr.dropped = true
				continue
			}
			sources = append(sources, s)
			warnings = append(warnings, s.warnings...)
		}
		return nil
	}
	// In fast mode (Config.CrossUncovered), mutants covered by tests of their own package are
	// evaluated with only those tests, as without the flag (byOwn). The coverage of other test
	// sources is measured only if there are mutants that no test of their own package covers.
	rest := pr.sources
	byOwn := make([]*MutantResult, len(pr.mutants))
	needRest := !e.cfg.CrossUncovered || own == nil
	if own != nil {
		if err := measure(pr.sources[:1]); err != nil {
			return nil, nil, err
		}
		rest = pr.sources[1:]
		for i, m := range pr.mutants {
			if _, ex := excludedBeforeBuild[m.Site]; ex || !e.cfg.CrossUncovered {
				continue
			}
			if r := selectTests(m, []*testSource{own}); r.Status != NoCoverage {
				byOwn[i] = &r
			} else {
				needRest = true
			}
		}
	}
	if needRest {
		if err := measure(rest); err != nil {
			return nil, nil, err
		}
	}
	if early != nil {
		if _, earlyErr = early.wait(); earlyErr == nil {
			own.bin, own.mapDrops = own.binPath(e.tmp, ""), e.b.mapDrops
		}
	}

	var toRun []int
	for i, m := range pr.mutants {
		if reason, ok := excludedBeforeBuild[m.Site]; ok {
			results[i] = MutantResult{Mutant: m, Status: CompileError, Reason: reason}
			continue
		}
		var r MutantResult
		if byOwn[i] != nil {
			r = *byOwn[i]
		} else {
			r = selectTests(m, sources)
		}
		if r.Status == NoCoverage {
			results[i] = r
			continue
		}
		r.testHashes = subset(pr.testHashes, r.Tests)
		// together means that one of the selected test sources has a test that fails alone (all
		// tests of that test source are run together) or, as added later, that tests were run
		// together because of a test that also failed the alone check (for Killed, only what
		// applies to the test source that detected it is kept). It also covers test sources that
		// were dropped because they failed with no mutant active (the next run selects the same
		// test sources, so this makes it possible to compare, at selection time, whether the entry
		// and this run have the same form).
		r.together = isolatedFailures(r.units)
		if pr.prev != nil {
			// A verdict from running tests together (Together) is used only if this run also
			// evaluates with a test source that has a test that fails alone, and a verdict from
			// running tests alone only if it does not (because Killed means something different). A
			// verdict from running tests together because of a test that also failed the alone
			// check may be evaluated again instead of being used, because that is not known at this
			// point (this only runs more than necessary).
			if ent, ok := pr.prev.Mutants[m.Key]; ok && ent.ReusableIn(e.cfg.NoInfection) && ent.Together == togetherFor(&r, ent) &&
				ent.Reusable(m.ScopeHash, r.Tests, r.AllTests, pr.testHashes, e.cfg.Timeout) {
				if st, ok := statusFromString(ent.Status); ok {
					r.Status, r.KilledBy, r.Reused = st, ent.KilledBy, true
					r.limit, r.defaultLimit, r.took, r.cpu = ent.Limit, ent.DefaultLimit, ent.Took, ent.CPU
					r.Narrowed, r.Uninfected, r.noInfection, r.together = ent.Narrowed, ent.Uninfected, ent.NoInfection, ent.Together
					results[i] = r
					warnings = appendNew(warnings, retryWarnings(slices.Concat(pr.prev.Warnings, pr.prev.Kept), r.units)...)
					continue
				}
			}
		}
		results[i] = r
		toRun = append(toRun, i)
	}
	if len(toRun) == 0 {
		// The build made ahead is not used, so discard it even if it failed.
		return results, warnings, nil
	}

	// Do not run mutants of mutation sites excluded by the build (they become CompileError at the
	// end).
	excluded := func(i int) bool {
		_, ex := e.b.excluded[results[i].Site]
		return ex
	}
	// pending must not share its array with toRun (slices.DeleteFunc moves elements up and zeroes
	// the tail, so if they shared it, looking at toRun at the end would touch the mutant at index
	// 0).
	pending := slices.Clone(toRun)
	for _, i := range pending {
		results[i].Status = Survived
	}
	// ran holds the mutants that were run with some test source, and narrowed those for which some
	// test source left out tests based on the recordings (the marks are decided at the end).
	// ranTogether holds the mutants that were run in a unit that runs all tests together with some
	// test source (the together mark).
	ran, narrowed, ranTogether := map[int]bool{}, map[int]bool{}, map[int]bool{}
	// planned holds the mutants for which the tests to run were decided with some test source, and
	// infected those among them for which some unit had a test that infected the mutant in the
	// recordings (or a test that the recordings could not decide) (the Uninfected mark).
	planned, infected := map[int]bool{}, map[int]bool{}
	for _, s := range sources {
		var batch []int
		for _, i := range pending {
			if results[i].unit(s) != nil {
				batch = append(batch, i)
			}
		}
		if len(batch) == 0 {
			continue
		}
		if s.bin == "" {
			if s == own && earlyErr != nil {
				return nil, nil, earlyErr
			}
			bin := s.binPath(e.tmp, "")
			if err := e.b.build(ctx, s.path, bin); err != nil {
				return nil, nil, err
			}
			s.bin, s.mapDrops = bin, e.b.mapDrops
		}
		batch = slices.DeleteFunc(batch, excluded)
		// drop removes the units of another test source s from the mutants whose set of tests to
		// run together fails with no mutant active.
		drop := func(bad []int) {
			if len(bad) == 0 {
				return
			}
			warnings = append(warnings, s.baselineWarning)
			pr.dropped = true
			for _, i := range bad {
				r := &results[i]
				r.useUnits(slices.DeleteFunc(slices.Clone(r.units), func(u runUnit) bool { return u.src == s }))
				r.testHashes = subset(pr.testHashes, r.Tests)
				// The dropped test source does not run tests together, so decide again from the
				// remaining units and from how they were run (so that no mark remains on a verdict
				// that did not run tests together, on account of a dropped test source).
				r.together = isolatedFailures(r.units) || ranTogether[i]
			}
			batch = slices.DeleteFunc(batch, func(i int) bool { return slices.Contains(bad, i) })
		}
		// Baseline run. The package's own test source runs all its tests, and a failure stops the
		// run. Another test source that has a test that fails alone (and runs all its tests
		// together) runs the tests it uses together, and s is dropped from the mutants that use a
		// set that fails. For a test source that runs tests alone, the recordings and the alone
		// checks (below) show that the tests pass alone.
		if s == own {
			if err := e.baseline(ctx, s); err != nil {
				return nil, nil, err
			}
		} else if len(s.cov.Failed) > 0 {
			bad, err := e.baselineTests(ctx, s, batch)
			if err != nil {
				return nil, nil, err
			}
			drop(bad)
		}
		if len(batch) == 0 {
			pending = slices.DeleteFunc(pending, func(i int) bool { return excluded(i) || results[i].Status != Survived })
			continue
		}
		// Select by infection: record, check the tests that could not be recorded (with
		// --no-infection, all of them) alone with no mutant active, and decide the tests to run for
		// each mutant. The limits are decided below from the units before any tests are left out.
		for {
			if !e.cfg.NoInfection {
				if err := e.record(ctx, s, results, batch); err != nil {
					return nil, nil, err
				}
			}
			if err := e.checkAlone(ctx, s, results, batch); err != nil {
				return nil, nil, err
			}
			// If another test source has a test for which there is no evidence that it passes
			// alone, the units that use it run all tests together, so run all tests with no mutant
			// active before deciding which tests to run (the same single run as baselineTests
			// below). If that run fails because of the wrappers of map ranges and the binary is
			// rebuilt without them (unwrapMapRanges discards s.rec and s.alone), do the recordings
			// and alone checks again with the new binary. Deciding from the results of the wrapped
			// binary would wrongly conclude that the tests fail alone and run them together.
			if s == own || len(s.cov.Failed) > 0 || s.baselined || s.baselineErr != nil || !failsAlone(s, results, batch) {
				break
			}
			bin := s.bin
			if err := e.baseline(ctx, s); err != nil && s.baselineErr == nil {
				return nil, nil, err // canceled or failed to launch
			}
			if s.bin == bin {
				break
			}
		}
		var together []int
		// inf holds, for the mutants whose tests to run were decided, whether there was a test that
		// infected the mutant or a test that the recordings could not decide (it is added to
		// planned and infected only after test sources have been dropped, so that a dropped test
		// source does not affect the marks).
		inf := map[int]bool{}
		batch = slices.DeleteFunc(batch, func(i int) bool {
			r := &results[i]
			plan(s, r, e.cfg.NoInfection, cmp.Or(e.cfg.keepFast, fastTestLimit))
			u := r.unit(s)
			inf[i] = u.together || !u.uninfected
			if u.together {
				together = append(together, i)
				if len(s.cov.Failed) == 0 {
					// The unit uses a test that also failed the alone check, so run all tests of
					// the test source together. Set Tests, AllTests, and the test hashes to all
					// tests too, which is what is actually run (so that the number shown and
					// coveredBy in the JSON include KilledBy, and the cache checks against the set
					// that was run).
					u.tests, u.all = s.cov.Tests, true
					r.useUnits(r.units)
					r.testHashes = subset(pr.testHashes, r.Tests)
				}
				return false
			}
			if len(u.pick) == 0 {
				narrowed[i] = true
				return true
			}
			return false
		})
		// Units of another test source that use a test that also failed the alone check run all
		// tests together, so check that all tests pass with no mutant active (test sources with a
		// test that fails alone have already been checked above, and all tests of the package's own
		// test source have passed).
		if s != own && len(s.cov.Failed) == 0 && len(together) > 0 {
			bad, err := e.baselineTests(ctx, s, together)
			if err != nil {
				return nil, nil, err
			}
			drop(bad)
		}
		for i, v := range inf {
			if results[i].unit(s) != nil {
				planned[i] = true
				infected[i] = infected[i] || v
			}
		}
		warnings = appendNew(warnings, aloneWarnings(s, results, batch, e.cfg.NoInfection)...)
		// Limits are decided for each launch from the tests it runs (runMutants; testLimit and
		// togetherLimit).
		n, err := runMutants(ctx, e.tc, s, results, batch, e.cfg.Parallel, s == own, e.cfg.Timeout, e.cfg.Progress)
		if err != nil {
			return nil, nil, err
		}
		e.rep.TestRuns += n
		for _, i := range batch {
			if r := &results[i]; r.Status == Killed {
				r.together = r.unit(s).together // how the test source that detected it ran its tests
			} else {
				r.together = r.together || r.unit(s).together
			}
			ranTogether[i] = ranTogether[i] || results[i].unit(s).together
			ran[i] = true
			narrowed[i] = narrowed[i] || results[i].unit(s).picked
		}
		pending = slices.DeleteFunc(pending, func(i int) bool { return excluded(i) || results[i].Status != Survived })
	}
	// Marks: Narrowed, on any verdict, means that some covering tests were not run because they did
	// not infect the mutant (not reused with --no-infection). Uninfected, on Survived, means that
	// no test infected the mutant in the recordings (slow tests were not run; fast tests were run
	// and passed; fastTestLimit).
	for _, i := range toRun {
		if r := &results[i]; !excluded(i) && r.Status != NoCoverage {
			r.noInfection = e.cfg.NoInfection
			r.Narrowed = narrowed[i]
			r.Uninfected = r.Status == Survived && planned[i] && !infected[i]
		}
	}
	return results, warnings, nil
}

// failsAlone reports whether the units of batch (indexes into results) with the test source s
// include a test for which neither the recordings nor the alone check showed that it passes alone
// (plan makes such a unit run all tests together).
func failsAlone(s *testSource, results []MutantResult, batch []int) bool {
	for _, i := range batch {
		for _, t := range results[i].unit(s).candidates() {
			if !s.recordedAlone(t) && !s.alone[t] {
				return true
			}
		}
	}
	return false
}

// aloneWarnings returns, one per test and in name order, the warnings about the tests of the test
// source s that are used to evaluate batch (indexes into results after dropping) and for which the
// recordings did not show that they pass alone.
//
//   - A test that also failed the alone check (used in a unit that runs tests together):
//     aloneFailureWarning. Not given for a dropped test source (it would contradict the warning
//     about dropping it).
//   - A test that failed in the record mode but passed the alone check and is therefore run alone:
//     recheckWarning. Not given with --no-infection, which does not record.
func aloneWarnings(s *testSource, results []MutantResult, batch []int, noInf bool) []string {
	if len(s.cov.Failed) > 0 {
		return nil
	}
	failed, rechecked := map[string]bool{}, map[string]bool{}
	for _, i := range batch {
		u := results[i].unit(s)
		if u == nil {
			continue
		}
		if u.together {
			for _, t := range u.candidates() {
				if ok, done := s.alone[t]; done && !ok {
					failed[t] = true
				}
			}
			continue
		}
		for _, t := range u.pick {
			if !noInf && !s.recordedAlone(t) && s.alone[t] {
				rechecked[t] = true
			}
		}
	}
	var out []string
	for _, t := range slices.Sorted(maps.Keys(failed)) {
		out = append(out, aloneFailureWarning(s.path, t, noInf))
	}
	for _, t := range slices.Sorted(maps.Keys(rechecked)) {
		out = append(out, recheckWarning(s.path, t))
	}
	return out
}

// appendNew appends only the warnings that are not in ws yet.
func appendNew(ws []string, add ...string) []string {
	for _, w := range add {
		if !slices.Contains(ws, w) {
			ws = append(ws, w)
		}
	}
	return ws
}

// retryWarnings returns those of the previous warnings prev that are retry warnings
// (coverRetryWarning) about the tests of units. When stage 2 reuses a previous verdict and a test
// flaked in the measurement of the run that produced it, the warning is given again even if the
// test passed at the first attempt this time (the reused verdict was produced with the flaky test).
// The repeated warning is kept in the entries of this run too, so it is given for as long as the
// verdict is reused.
func retryWarnings(prev []string, units []runUnit) []string {
	var out []string
	for _, u := range units {
		for _, t := range u.tests {
			if w := coverRetryWarning(u.src.path, t); slices.Contains(prev, w) {
				out = append(out, w)
			}
		}
	}
	return out
}

// isolatedFailures reports whether a test source of units has a test that fails alone (and is
// therefore evaluated by running all its tests together).
func isolatedFailures(units []runUnit) bool {
	return slices.ContainsFunc(units, func(u runUnit) bool { return len(u.src.cov.Failed) > 0 })
}

// togetherFor returns the value for this run that Together of the previous entry ent must match for
// the entry to be reused. For Killed with a known test, it is whether the test source of that test
// has a test that fails alone (what the detection means depends only on how that test source ran
// its tests). Otherwise, it is whether any of the selected test sources has one (r.together).
func togetherFor(r *MutantResult, ent cache.Entry) bool {
	if ent.Status != Killed.String() || ent.KilledBy == "" {
		return r.together
	}
	path := r.PkgPath
	if i := strings.LastIndex(ent.KilledBy, "."); i >= 0 {
		path = ent.KilledBy[:i] // a test of another test source is "package path.test name" (test names contain no dots)
	}
	return isolatedFailures(slices.DeleteFunc(slices.Clone(r.units), func(u runUnit) bool { return u.src.path != path }))
}

// testLimit returns the default limit of one launch that runs only the test t of the test source s
// alone: 3 × max(d, w) + 5 seconds. own means that s is the test source of the package of the
// mutant being evaluated.
//
// d is the time of t in the coverage measurement. The measurement runs as many tests at once as
// when running mutants, so d includes the slowdown under parallel load. For a retried test
// (coverage.Map.Retried), it is the longer of the time in the measurement and the time of the retry
// multiplied by the parallelism (LimitDuration).
//
// w is the time in which t passed when run alone with no mutant active, using the same switch
// binary as for evaluation (switchTook; from a recording launch or the alone check). d is measured
// with the coverage binary, so it does not include the slowness of the switch binary, which
// contains the instrumentation of all mutants. For a test with a lot of instrumentation in the
// loops it goes through, the switch binary can be more than 3 times slower. If only d were used,
// every launch of that test would time out regardless of the mutation, and mutants that should
// survive would turn into Timeout.
//
// In the default path, w is the time in the record mode, which also computes the value of the
// mutants at each site, so for tests with heavy instrumentation it is many times longer than with
// the plain switch binary (3.9 times in one measurement). For the package's own test source, w is
// capped at T (s.took, the time of running all tests once with the same switch binary, no mutant
// active, and nothing else running), because without load, the time of a single test does not
// exceed T. This keeps the limit from being longer than the previous limit, 3 × max(T, S) + 5
// seconds. T is a value without load, so this has the same approximation as before. For other test
// sources, all tests have not necessarily been run with no mutant active before a launch with a
// single test, and whether they have depends on how Run is put together (which packages were
// processed earlier, whether there were units that run tests together), so w is not capped at T
// (the limit of a mutant must not depend on which other mutants are evaluated with it). The limit
// is longer by the overhead of the record mode, but verdicts do not change; only the wait for
// mutants that never stop gets longer.
//
// The times of the other tests of the same mutant are not included. One launch runs only t, so
// extending the limit by the times of other tests would only make the wait for mutants that never
// stop longer (until 2026-12-12, a single value decided from the longer of the sum over all tests
// of the mutant and the time of the baseline run was used for every launch).
func testLimit(s *testSource, t string, own bool) time.Duration {
	w := s.switchTook(t)
	if own && s.baselined {
		w = min(w, s.took)
	}
	return 3*max(s.cov.LimitDuration(t), w) + 5*time.Second
}

// togetherLimit returns the default limit of one launch that runs all tests of the test source s
// together in one process. S is the sum of the measured times of all tests (the sum of
// LimitDuration).
//
// For the test source of the package of the mutants being evaluated (own; its baseline run of all
// tests always happens before limits are decided), it is 3 × min(P × T, max(T, S)) + 5 seconds. T
// (s.took) is the time of running all tests once with no mutant active and nothing else running. It
// is a value without load, so it is multiplied by the parallelism P (parallel) to allow for load
// (with P processes running at once, each is assumed to get at least 1/P of the machine, the same
// idea as in LimitDuration for retried tests). With T alone, all tests of the runner took more than
// 3 times T at a parallelism of 6, which caused false Timeouts. The min keeps it from exceeding the
// previous limit, 3 × max(T, S) + 5 seconds (S includes the fixed cost per launch once for every
// test, so it comes out large).
//
// For other test sources, it is 3 × max(S, T) + 5 seconds. S is measured with the coverage binary,
// so if there are tests with heavy instrumentation, running all tests with the switch binary and no
// mutant active can take more than 3S+5, and every mutant that uses such a launch would turn into
// Timeout (the same problem as with d for launches with a single test; see testLimit). Before a
// launch that runs tests together, the baseline run of all tests of that test source has always
// passed (baselineTests in pkgRun.run; if it fails, s is dropped), so T always exists, and whether
// it does is independent of how Run is put together (the reason for not using T until 2026-12-12
// dates from when one limit was decided per mutant). The formula for the package's own test source
// (P × T) is not applied, because S is a sum of times measured under parallel load, and the limit
// must not become shorter than the previous 3 × S + 5 seconds when P × T < S. If there is no T
// (s.took is 0), it is 3 × S + 5 seconds as before.
func togetherLimit(s *testSource, own bool, parallel int) time.Duration {
	var sum time.Duration
	for _, t := range s.cov.Tests {
		sum += s.cov.LimitDuration(t)
	}
	if !own {
		return 3*max(sum, s.took) + 5*time.Second
	}
	return 3*min(time.Duration(max(parallel, 1))*s.took, max(s.took, sum)) + 5*time.Second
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

func subset(m map[string]string, keys []string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		if h, ok := m[k]; ok {
			out[k] = h
		}
	}
	return out
}

// saveSnapshot puts the entries of the packages with results from this run into snap. The entries
// of packages that were not targets of this run are kept.
//
// The entries of packages in unstamped (evaluated without a test source that failed with no mutant
// active) do not get the current package hash. The test source may have failed because of the
// environment and not because of a change to the files. If the entries were reused in stage 1 after
// it is fixed, because the files are the same, the results evaluated without it would remain. In
// stage 2, once the test source is fixed, the set of covering tests changes, so the mutants are run
// again.
//
// The entries of packages in partial (only some of the mutants were evaluated, because of --since)
// are merged into the previous entries by key. The entries of mutants that were not evaluated keep
// their old package hash, so the next run that includes them does not qualify for stage 1 and
// checks them against the conditions of stage 2. This run's warnings go into Warnings, and, of the
// previous warnings, the retry warnings (coverRetryWarning) about tests used by the entries that
// were not evaluated stay in Kept (keptRetryWarnings; so that retryWarnings gives them again when
// stage 2 reuses those entries). If they were added to Warnings, repeating the run without any
// change would print them in stage 1, and its warnings would differ from those of this run, so they
// are kept separately.
func saveSnapshot(snap *cache.Snapshot, results []MutantResult, warnings map[string][]string, fps map[string]string, partial, unstamped map[string]bool) {
	byPkg := map[string]map[string]cache.Entry{}
	for _, r := range results {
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
		if partial[pkg] {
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
