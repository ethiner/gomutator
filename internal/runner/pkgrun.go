package runner

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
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

// reuseAll creates the results of mutants from the previous entries (stage 1). ok is false if, for
// any of them, there is no entry, the package hash of the entry differs from the current fp, the
// current limit timeout is longer than the limit of a Timeout entry (WithinLimit), or the run does
// not select by infection (noInfection) and the entry depends on the recordings (ReusableIn).
// Mutation sites that are already excluded (excluded; by the build of an earlier package) become
// CompileError without looking at the entries.
func reuseAll(mutants []instrument.Mutant, prev *cache.Package, excluded map[int]string, fp string, timeout time.Duration, noInfection bool) ([]MutantResult, bool) {
	results := reuseSome(mutants, prev, excluded, fp, timeout, noInfection)
	if slices.ContainsFunc(results, func(r MutantResult) bool { return r.Status == Pending }) {
		return nil, false
	}
	return results, true
}

// reuseSome does the same as reuseAll for a run that has no time for stage 2 (Config.TimeBudget). The
// conditions of stage 1 are about each mutant by itself, so those that meet them can be reused even if
// others do not. The latter become Pending. prev may be nil.
func reuseSome(mutants []instrument.Mutant, prev *cache.Package, excluded map[int]string, fp string, timeout time.Duration, noInfection bool) []MutantResult {
	results := make([]MutantResult, len(mutants))
	for i, m := range mutants {
		results[i] = MutantResult{Mutant: m, Status: Pending, PendingReason: OutOfTime}
		if reason, ok := excluded[m.Site]; ok {
			results[i] = MutantResult{Mutant: m, Status: CompileError, Reason: reason}
			continue
		}
		if prev == nil {
			continue
		}
		e, ok := prev.Mutants[m.Key]
		if !ok || e.Fingerprint != fp || e.ScopeHash != m.ScopeHash || !e.WithinLimit(timeout) || !e.ReusableIn(noInfection) {
			continue
		}
		st, ok := statusFromString(e.Status)
		if !ok {
			continue
		}
		results[i] = MutantResult{
			Mutant: m, Status: st, Tests: e.Tests, AllTests: e.AllTests, KilledBy: e.KilledBy,
			Reason: e.Reason, Reused: true, testHashes: e.TestHashes, limit: e.Limit, defaultLimit: e.DefaultLimit, took: e.Took, cpu: e.CPU,
			HitLimit: e.HitLimit,
			Narrowed: e.Narrowed, Uninfected: e.Uninfected, noInfection: e.NoInfection, together: e.Together,
			retried: e.Retried,
		}
	}
	return results
}

// runEnv holds what is shared across packages within Run.
type runEnv struct {
	cfg      Config
	dir, tmp string
	rep      *Report
	b        *builder
	tc       toolchain
	patterns []string // patterns used for loading (Config.Patterns; ./... if empty)
	// stops counts the launches with a mutant active, of all test sources, that were stopped at their
	// limit, so that they may have left something behind (evaluator.decide).
	stops  atomic.Int64
	budget budget // Config.TimeBudget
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
	prev       []cache.FPCandidate // previous results; empty if there are none
	testHashes map[string]string   // test hashes of this run (looked up in the same form as in Tests); nil if the cache is not used
	sel        selection           // makes the final choice among mutants if it needs the coverage (pickCovered)
	// sampledOut holds the mutants that Config.MutantsPerLine leaves out only now (pickCovered; set by run).
	sampledOut []instrument.Mutant
	// weakened holds the mutants that changed tests detected in an earlier run, but not any more (weaker;
	// set by run).
	weakened []MutantResult
	// dropped means that a test source that failed with no mutant active was dropped from the
	// evaluation of this package (set by run).
	dropped bool
	// warnings holds the warnings so far (run). They all go into one slice, because some are only
	// added if they are not in it yet (appendNew).
	warnings []string
}

// run measures the coverage and runs only the mutants whose previous results cannot be used (reuse).
// It returns the warnings and the results of the mutants that pr.sel selects by their covering tests,
// which may be none. The switch binary of the package itself is built at the same time as the
// coverage is measured if there are no previous entries (there will almost certainly be mutants to
// run). If there are, it is built only if there are mutants to run.
//
// The test sources are processed one at a time in the order of pr.sources. For a test source s, it
// collects the mutants that are not detected yet (neither Killed nor Timeout) and that are covered
// by tests of s, builds the binary of s (once per Run), decides which tests to run with the
// recordings and the alone checks, and runs the mutants in parallel (runSource). If there are no such
// mutants, the binary of s is not built. A mutant is Pending until its verdict is settled, and those
// that are still Pending after all test sources are Survived (including those for which there was
// nothing to run, because they are equivalent or no test infects them). builder cannot be used
// concurrently, so builds happen only between test sources.
//
// If the time is up (Config.TimeBudget), no other test source is started. If the coverage of one is
// missing then, nothing can be said about any mutant, and the error is errOutOfTime. Otherwise, the
// mutants that have not been run with all test sources that cover them are Pending in the results
// (MutantResult.outOfTime), unless a test has detected them. The others have the same verdicts as
// without a budget: once the coverage is known, those that no test covers or that are equivalent need no
// time, nor do those whose previous results can be reused. If the switch binary of the package itself could
// not be built, that is an error as it is without a budget, whether there is time left or not.
//
// All tests are run with no mutant active only for the package's own test source (s is this
// package) and for other test sources that have units that run all tests together (those with a
// candidate that is not known to pass alone; runUnit.together). For tests that are run alone, the
// recordings and the alone checks show that they pass alone. If that run of all tests fails for a
// test source s of another package, it does not stop but adds a warning, and the tests of s that
// are not known to pass alone are not used. They are removed from the Tests and test hashes of the
// collected mutants (otherwise, after s is fixed, entries evaluated with tests that were never run
// would be reused), and a mutant with no other test to run becomes NoCoverage. If the coverage
// build or the measurement of s fails, it also adds a warning and does not use s at all. If s is
// this package, both cases stop with an error. When tests were dropped, the entries do not get the
// hash of this package (pr.dropped; snapshotSaver.update).
func (pr *pkgRun) run(ctx context.Context) ([]MutantResult, []string, error) {
	p, e := pr.p, pr.env
	results := make([]MutantResult, len(pr.mutants)) // in the order of pr.mutants until some are left out (pickCovered)
	if len(pr.sources) == 0 {
		// There are no tests that use this package for evaluation, so no mutant has covering tests.
		for i, m := range pr.mutants {
			results[i] = MutantResult{Mutant: m, Status: NoCoverage}
		}
		results, pr.sampledOut = pr.sel.pickCovered(p.PkgPath, results)
		return results, nil, nil
	}
	// Decide the mutants to run by the sites that were excluded before this build, just as without
	// building ahead. The build changes excluded while the coverage is measured.
	excludedBeforeBuild := maps.Clone(e.b.excluded)
	var own *testSource
	if s := pr.sources[0]; s.path == p.PkgPath {
		own = s
	}
	var early *job[struct{}]
	var earlyErr error
	if len(pr.prev) == 0 && own != nil && own.bin == "" {
		bin := own.binPath(e.tmp, "")
		// Only this job touches builder until it finishes.
		early = start(ctx, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, e.b.build(ctx, own.path, bin)
		})
		// On Windows, a running go command gets in the way of cleaning up the temporary directory,
		// so wait for it to finish before returning.
		defer early.stop()
	}
	// waitEarly waits for the build made ahead, if there is one, and returns its error.
	waitEarly := func() error {
		if early == nil {
			return nil
		}
		_, err := early.wait()
		return err
	}
	// quiet waits for the build made ahead, so that it does not disturb tests that are run again
	// because they failed.
	quiet := func() { _ = waitEarly() }
	var sources []*testSource // test sources whose coverage could be measured (in the order of pr.sources)
	measure := func(ss []*testSource) error {
		for _, s := range ss {
			if s.cov == nil && s.covErr == nil && e.budget.spent() {
				// Do not cancel the build made ahead: what has been started is finished. If it fails, the
				// budget must not hide that. Without the coverage, it is not known whether there are
				// mutants to run, so assume that there are.
				return cmp.Or(waitEarly(), errOutOfTime)
			}
			if err := e.measure(ctx, s, quiet); err != nil {
				if s.covErr == nil || s == own {
					return err
				}
				pr.warnings = append(pr.warnings, s.covWarning)
				pr.dropped = true
				continue
			}
			sources = append(sources, s)
			pr.warnings = append(pr.warnings, s.warnings...)
		}
		return nil
	}
	// In fast mode (Config.CrossUncovered), mutants covered by tests of their own package are
	// evaluated with only those tests, as without the flag (byOwn). The coverage of other test
	// sources is measured only if there are mutants that no test of their own package covers, and that
	// others can be a reason to select (worthOthers).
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
			if r := selectTests(m, []*testSource{own}); r.Status != NoCoverage || !pr.worthOthers(&m) {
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
		if earlyErr = waitEarly(); earlyErr == nil {
			own.bin, own.mapDrops = own.binPath(e.tmp, ""), e.b.mapDrops
		}
	}

	for i, m := range pr.mutants {
		if reason, ok := excludedBeforeBuild[m.Site]; ok {
			results[i] = MutantResult{Mutant: m, Status: CompileError, Reason: reason}
		} else if byOwn[i] != nil {
			results[i] = *byOwn[i]
		} else {
			results[i] = selectTests(m, sources)
		}
	}
	// From here on, mutants are identified by their index into results, no longer by that into
	// pr.mutants.
	for i := range results {
		if results[i].Status == NoCoverage && pr.weaker(&results[i]) {
			pr.weakened = append(pr.weakened, results[i])
		}
	}
	results, pr.sampledOut = pr.sel.pickCovered(p.PkgPath, results)
	toRun := pr.reuse(results)
	if len(toRun) == 0 {
		// The build made ahead is not used, so discard it even if it failed.
		return results, pr.warnings, nil
	}

	// pending must not share its array with toRun (slices.DeleteFunc moves elements up and zeroes
	// the tail, so if they shared it, looking at toRun at the end would touch the mutant at index
	// 0).
	pending := slices.Clone(toRun)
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
		if s == own && earlyErr != nil {
			return nil, nil, earlyErr // also if the time is up
		}
		err := errOutOfTime
		if !e.budget.spent() {
			if s.bin == "" {
				bin := s.binPath(e.tmp, "")
				if err := e.b.build(ctx, s.path, bin); err != nil {
					return nil, nil, err
				}
				s.bin, s.mapDrops = bin, e.b.mapDrops
			}
			err = pr.runSource(ctx, s, results, batch)
		}
		switch {
		case errors.Is(err, errOutOfTime):
			for _, i := range pending {
				// There is nothing to run for an equivalent mutant.
				if r := &results[i]; r.unit(s) != nil && !r.Equivalent {
					r.outOfTime()
				}
			}
		case err != nil:
			return nil, nil, err
		}
		// Besides the detected mutants, this drops those that became NoCoverage (dropTogether), and those for
		// which there was no time.
		pending = slices.DeleteFunc(pending, func(i int) bool { return e.excluded(&results[i]) || !results[i].undecided() })
	}
	// All test sources are finished, so the mutants that are still undecided survived. This is the
	// only place where a mutant that was evaluated becomes Survived.
	for _, i := range toRun {
		if r := &results[i]; !e.excluded(r) && r.undecided() {
			r.Status = Survived
		}
	}
	// Marks: Narrowed, on any verdict, means that some covering tests were not run because they did
	// not infect the mutant (not reused with --no-infection). If all tests were run together in the
	// end, none was left out after all. Uninfected, on Survived, means that no test infected the
	// mutant in the recordings (slow tests were not run; fast tests were run and passed;
	// fastTestLimit).
	for _, i := range toRun {
		if r := &results[i]; !e.excluded(r) && r.Status != NoCoverage && r.Status != Pending {
			r.noInfection = e.cfg.NoInfection
			if r.Status != Killed { // for Killed, set by runMutants
				r.together = together(r.units)
			}
			r.Narrowed = slices.ContainsFunc(r.units, func(u runUnit) bool { return u.picked && !u.ranAll })
			r.Uninfected = r.Status == Survived && !slices.ContainsFunc(r.units, func(u runUnit) bool { return !u.uninfected })
			r.retried = retriedTests(r.units)
			if r.Status == Survived && pr.weaker(r) {
				pr.weakened = append(pr.weakened, *r)
			}
		}
	}
	return results, pr.warnings, nil
}

// worthOthers reports whether the tests of other packages have to be known to decide whether m, which no
// test of its own package covers, is selected, or to evaluate it. If the only reason for looking at m is
// that tests of its own package changed, they do not.
func (pr *pkgRun) worthOthers(m *instrument.Mutant) bool {
	return pr.sel.tests == nil || !pr.sel.late(m.PkgPath) || pr.sel.overlaps(m) || pr.sel.testsChanged(pr.sources[1:])
}

// weaker reports whether a test that changed detected the mutant of r, whose verdict is Survived or
// NoCoverage, in the newest earlier run with the same code of the function: with another version of the
// test than now, or it does not exist any more.
func (pr *pkgRun) weaker(r *MutantResult) bool {
	if pr.sel.tests == nil {
		return false
	}
	entries := entriesOf(pr.prev, r.Key)
	i := slices.IndexFunc(entries, func(e cache.CandidateEntry) bool { return !e.Replaced && e.ScopeHash == r.ScopeHash })
	if i < 0 || entries[i].Status != Killed.String() || entries[i].KilledBy == "" {
		return false
	}
	t := entries[i].KilledBy
	return pr.sel.tests.includes(r.PkgPath, t) && pr.testHashes[t] != entries[i].TestHashes[t]
}

// reuse uses the previous results (stage 2) for those of results, whose tests have just been selected,
// for which they are still valid (chooseEntry), and returns the indexes of the others that have to be
// evaluated. Results that are not Pending are left as they are.
func (pr *pkgRun) reuse(results []MutantResult) (toRun []int) {
	cfg := &pr.env.cfg
	for i := range results {
		r := &results[i]
		if r.Status != Pending {
			continue
		}
		r.testHashes = subset(pr.testHashes, r.Tests)
		if entries := entriesOf(pr.prev, r.Key); len(entries) > 0 {
			// A unit that becomes together only because of a test that fails its alone check is not
			// known at this point, so such an entry may be evaluated again instead of being used (this
			// only runs more than necessary).
			if ent, ok := chooseEntry(entries, cachePlan(r, pr.testHashes, cfg.Timeout), cfg.NoInfection); ok {
				if st, ok := statusFromString(ent.Status); ok {
					r.Status, r.KilledBy, r.Reused = st, ent.KilledBy, true
					r.limit, r.defaultLimit, r.took, r.cpu, r.HitLimit = ent.Limit, ent.DefaultLimit, ent.Took, ent.CPU, ent.HitLimit
					r.Narrowed, r.Uninfected, r.noInfection, r.together = ent.Narrowed, ent.Uninfected, ent.NoInfection, ent.Together
					// Keep all of them, not only those that are among the tests this time: they
					// belong to the verdict, which goes on being reused.
					r.retried = ent.Retried
					pr.warnings = appendNew(pr.warnings, retryWarnings(ent.Retried, r.units)...)
					continue
				}
			}
			r.markUnchecked(openDoubts(entries))
		}
		toRun = append(toRun, i)
	}
	return toRun
}

// undecided reports whether r is Pending because its evaluation goes on, and not because the time is up.
func (r *MutantResult) undecided() bool { return r.Status == Pending && r.PendingReason != OutOfTime }

// excluded reports whether the build excluded the mutation site of r. Its mutants are not run (they
// become CompileError at the end; excludeSites).
func (e *runEnv) excluded(r *MutantResult) bool {
	_, ex := e.b.excluded[r.Site]
	return ex
}

// runSource evaluates those of results whose indexes are in batch with the test source s, whose binary
// has been built, and settles the verdicts of those that its tests detect. The others stay Pending,
// or become NoCoverage if their only tests turn out not to be usable. It removes elements from batch
// in place, so batch must not share its array with a slice that the caller still uses. results stays
// aligned: nothing is added to or removed from it.
//
// If the time is up (Config.TimeBudget) before the first mutant can be run, the error is errOutOfTime, and
// no mutant in batch has been evaluated. After that, the mutants not started are Pending as OutOfTime
// (runMutants).
func (pr *pkgRun) runSource(ctx context.Context, s *testSource, results []MutantResult, batch []int) error {
	e, own := pr.env, s.path == pr.p.PkgPath
	batch = slices.DeleteFunc(batch, func(i int) bool { return e.excluded(&results[i]) })
	// Baseline run. The package's own test source runs all its tests, and a failure stops the
	// run. For another test source, see below.
	if e.budget.spent() {
		return errOutOfTime
	}
	if own {
		if err := e.baseline(ctx, s); err != nil {
			return err
		}
	}
	// Select by infection: record, check the tests that could not be recorded (with
	// --no-infection, all of them) alone with no mutant active, and decide the tests to run for
	// each mutant.
	for {
		if !e.cfg.NoInfection {
			if err := e.record(ctx, s, results, batch); err != nil {
				return err
			}
		}
		if err := e.checkAlone(ctx, s, results, batch); err != nil {
			return err
		}
		// If a candidate of another test source is not known to pass alone, the units that use
		// it run all tests together, so run all tests with no mutant active (once per Run). If
		// that run fails because of the wrappers of map ranges and the binary is rebuilt
		// without them (unwrapMapRanges discards s.rec and s.alone), do the recordings and
		// alone checks again with the new binary. Deciding from the results of the wrapped
		// binary would wrongly conclude that the tests fail alone.
		if own || s.baselined || s.baselineErr != nil || !unitsTogether(s, results, batch) {
			break
		}
		bin := s.bin
		if err := e.baseline(ctx, s); err != nil && s.baselineErr == nil {
			return err // canceled or failed to launch
		}
		if s.bin == bin {
			break
		}
	}
	if s.baselineErr != nil {
		// All tests of this other test source fail together, so nothing backs a launch that
		// runs them together. Evaluate only with the tests that pass alone.
		dropped := false
		batch = slices.DeleteFunc(batch, func(i int) bool {
			r := &results[i]
			if r.dropTogether(s) {
				r.testHashes = subset(pr.testHashes, r.Tests)
				dropped = true
			}
			return r.unit(s) == nil
		})
		if dropped {
			pr.warnings = append(pr.warnings, s.baselineWarning)
			pr.dropped = true
		}
	}
	batch = slices.DeleteFunc(batch, func(i int) bool {
		r := &results[i]
		plan(s, r, e.cfg.NoInfection, cmp.Or(e.cfg.keepFast, fastTestLimit))
		u := r.unit(s)
		if u.together {
			// All tests of the test source affect the verdict, so Tests and the test hashes
			// hold all of them (so that the number shown and coveredBy in the JSON include
			// KilledBy, and the cache checks against the set that was run).
			r.useUnits(r.units)
			r.testHashes = subset(pr.testHashes, r.Tests)
			return false
		}
		return len(u.pick) == 0
	})
	pr.warnings = appendNew(pr.warnings, aloneWarnings(s, results, batch, e.cfg.NoInfection)...)
	if e.budget.limited() {
		sortByCost(s, results, batch, own)
	}
	// Limits are decided for each launch from the tests it runs (runMutants; testLimit and
	// togetherLimit).
	n, err := e.runMutants(ctx, s, results, batch, own)
	if err != nil {
		return err
	}
	e.rep.TestRuns += n
	return nil
}

// unitsTogether reports whether a unit of batch (indexes into results) with the test source s has a
// candidate that is not known to pass alone (plan makes such a unit run all tests together too).
func unitsTogether(s *testSource, results []MutantResult, batch []int) bool {
	return slices.ContainsFunc(batch, func(i int) bool {
		return slices.ContainsFunc(results[i].unit(s).cands, func(t string) bool { return !s.passesAlone(t) })
	})
}

// dropTogether removes the candidates that are not known to pass alone from the unit of r with the
// test source s, and the unit if none is left. It reports whether there were any.
func (r *MutantResult) dropTogether(s *testSource) bool {
	u := r.unit(s)
	rest := slices.DeleteFunc(slices.Clone(u.cands), func(t string) bool { return !s.passesAlone(t) })
	if len(rest) == len(u.cands) {
		return false
	}
	*u = runUnit{src: s, cands: rest, tests: rest}
	r.useUnits(slices.DeleteFunc(slices.Clone(r.units), func(u runUnit) bool { return len(u.cands) == 0 }))
	return true
}

// cachePlan returns how r, whose tests have just been selected, will be evaluated, for deciding
// whether a previous verdict can be used instead.
func cachePlan(r *MutantResult, testHashes map[string]string, timeout time.Duration) cache.Plan {
	p := cache.Plan{ScopeHash: r.ScopeHash, Tests: r.Tests, AllTests: r.AllTests, Together: together(r.units), TestHashes: testHashes, Timeout: timeout}
	for _, u := range r.units {
		for _, t := range u.cands {
			if !u.src.failsAlone(t) {
				p.Alone = append(p.Alone, u.src.testName(r.PkgPath, t))
			}
		}
	}
	return p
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

// selectTests decides which tests of the test sources sources (those whose coverage has been
// measured) to run to evaluate the mutant m.
//
//   - If no test source has a block containing the position of m in its map, all tests of all test
//     sources are run (for example, for the initializer of a package variable, it is unknown which
//     tests cover it).
//   - Otherwise, only the tests that cover the position of m are run. If one of them fails alone
//     (coverage.Map.Failed), all tests of its test source are run together too (not for an
//     equivalent mutant, for which nothing is run; plan).
//   - If there are no tests to run at all, the verdict is NoCoverage (the same goes for test
//     sources without tests). Otherwise, the mutant is Pending.
func selectTests(m instrument.Mutant, sources []*testSource) MutantResult {
	covered := make([][]string, len(sources))
	known := false
	for i, s := range sources {
		var k bool
		covered[i], k = s.cov.TestsFor(m.PkgPath, m.File, m.Pos.Line, m.Pos.Column)
		known = known || k
	}
	var units []runUnit
	for i, s := range sources {
		u := runUnit{src: s, cands: covered[i]}
		if !known {
			u.cands, u.all = s.cov.Tests, true
		}
		u.tests = u.cands
		if !m.Equivalent && slices.ContainsFunc(u.cands, s.failsAlone) {
			u.runTogether()
		}
		if len(u.cands) > 0 {
			units = append(units, u)
		}
	}
	r := MutantResult{Mutant: m, Status: Pending}
	r.useUnits(units)
	return r
}
