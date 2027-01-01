package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/diff"
	"github.com/ethiner/gomutator/internal/instrument"
	"github.com/ethiner/gomutator/internal/mutators"
)

// Status is the verdict of a mutant.
type Status int

const (
	Killed       Status = iota // a test failed
	Survived                   // all tests passed, or none was run because the mutant is equivalent (Mutant.Equivalent)
	Timeout                    // timed out
	NoCoverage                 // not run because no test covers it
	CompileError               // excluded because the build fails with it embedded (not part of the score)
	Ignored                    // ignored by a directive in the source (//gomutator:ignore) or left out by --skip-calls (not part of the score and not saved to the cache)
	Pending                    // undecided: not evaluated yet, or not at all (PendingReason) (not part of the score and not saved to the cache)
)

// PendingReason says why a mutant is still Pending at the end of a run.
type PendingReason int

const (
	NotEvaluated PendingReason = iota // a dry run (Config.DryRun), which evaluates nothing
	SampledOut                        // left out by Config.MutantsPerLine
	OutOfTime                         // the time was up before its evaluation was complete (Config.TimeBudget)
)

// detected reports whether s means that the tests detected the mutant, which settles its verdict. If
// it is false, the verdict is not necessarily Survived: the mutant may be undecided (Pending) or may
// not have been run at all.
func (s Status) detected() bool { return s == Killed || s == Timeout }

// cacheable reports whether s is a verdict that may be saved to the cache. Pending is not a verdict,
// and Ignored depends on directives and flags that are not part of the cache key.
func (s Status) cacheable() bool {
	switch s {
	case Killed, Survived, Timeout, NoCoverage, CompileError:
		return true
	}
	return false
}

func (s Status) String() string {
	switch s {
	case Killed:
		return "Killed"
	case Survived:
		return "Survived"
	case Timeout:
		return "Timeout"
	case NoCoverage:
		return "NoCoverage"
	case CompileError:
		return "CompileError"
	case Ignored:
		return "Ignored"
	case Pending:
		return "Pending"
	}
	return "Unknown"
}

// MutantResult is the result of evaluating one mutant.
type MutantResult struct {
	instrument.Mutant
	Status Status
	// PendingReason is set for Pending.
	PendingReason PendingReason
	// Tests holds the tests used for the verdict. Tests of this package are given by name only and
	// tests of other packages (Config.CrossPackage) as "package path.test name", in the order of
	// the test sources (this package first) (TestID). If AllTests is true, they are all tests of
	// every test source (because the position of the mutant is not measured by the coverage, so the
	// covering tests are unknown, or because one of the covering tests fails when run alone, so that
	// all tests are run together too).
	Tests    []string
	AllTests bool
	// Reason is, for CompileError, why the mutant was excluded (such as the message of the
	// compiler). For Ignored by a directive, it is the reason given in the directive.
	Reason string
	// SkippedCall is, for the Ignored result of a call statement left out by --skip-calls
	// (Config.SkipCalls), its callee (in the same form as the patterns, such as log.Println or
	// log/slog.Logger.Info). It is empty for mutants ignored by a directive.
	SkippedCall string
	// KilledBy is, for Killed, the top-level test that failed (in the same form as in Tests). It is
	// empty if unknown.
	KilledBy string
	// KilledBySub is, for Killed, the first subtest of KilledBy that failed when it was run alone (in the same
	// form as KilledBy, followed by a slash and the name that the testing package gives the subtest). It is
	// empty if there is none. It is only for display.
	KilledBySub string
	// Reused means that the previous result was used without running anything.
	Reused bool
	// Narrowed means that the verdict was reached without running some of the covering tests
	// (Tests), because they did not change the value (did not infect the mutant) while recording
	// (Killed, Survived, Timeout). Uninfected, for Survived, means that no test infected the mutant
	// while recording (slow tests were not run; fast tests were run and passed; if all of them are
	// fast, Narrowed is not set). In other words, there are covering tests, but in the recording
	// runs none of them changed the value (the tests may lack an input that changes the value, or
	// the expression may never be evaluated; the value may still change in runs that were not
	// recorded).
	Narrowed, Uninfected bool
	// HitLimit means, for Timeout, that the launch did not reach its time limit. It was stopped before,
	// because it had evaluated the mutation site far more often than the test does with no mutant
	// active, and had run for longer than the test takes (hitLimit and hitTime in limits.go).
	HitLimit bool
	// noInfection means that the mutant was evaluated in a run that does not select by infection
	// (Config.NoInfection) (saved to the cache for Survived).
	noInfection bool
	// unchecked holds, for Survived, the contended tests (in the same form as in Tests) whose passes
	// other tests may have caused, because making them again would have taken too long
	// (evaluator.recheck). Such a verdict is not reused (cache.Entry.Unchecked).
	unchecked []string
	// quiet holds the tests (in the same form as in Tests) that passed with the mutant when they were run
	// alone with nothing else running. It is only complete for Survived. It keeps the doubts of other runs
	// about these tests out of the saved entry (cache.Update.QuietTests).
	quiet []string
	// batchOnly holds the tests (in the form used in Tests, or as words for a batch of which it is not known
	// which test it was; batchFailure) that failed or exceeded the time limit with the mutant only in one
	// process with others, and not alone (evaluator.explain). It is only meaningful for Survived
	// (batchOnlyWarning).
	batchOnly []string
	// descOnly is, for Killed and Timeout, the test (in the form used in Tests, or as words for all tests
	// together) that detected the mutant in descending map order, if it had passed in ascending order before. It
	// is empty otherwise (descOnlyWarning).
	descOnly string
	// together holds the paths of the test sources for which running all their tests together in one
	// process is part of the evaluation (runUnit.together). It is empty if the mutant was Killed by a
	// test that was run alone (saved to the cache, cache.Entry.Together).
	together []string
	// retried holds, sorted and as "package path.test name", the tests used for the verdict that
	// passed only the retry in the coverage measurement of the run that evaluated the mutant
	// (coverage.Map.Retried; saved to the cache, cache.Entry.Retried). A reused verdict has those of
	// its entry.
	retried []string

	units      []runUnit         // tests for each test source when running (in the same order as Tests)
	testHashes map[string]string // hash of each test in Tests at the time of evaluation (saved to the cache)
	// limit and defaultLimit are, for Timeout, the limit and the default limit of the launch that
	// timed out (saved to the cache; a reused Timeout has the values of its entry).
	limit, defaultLimit time.Duration
	// took and cpu are, for Timeout, the wall-clock time and the CPU time of that launch (saved to
	// the cache for investigating timeouts; they have no effect on anything).
	took, cpu time.Duration
}

// Config holds the settings of Run.
type Config struct {
	Dir      string   // base directory for resolving package patterns
	Patterns []string // patterns of the target packages; ./... if empty
	// Timeout is the limit of each launch of a test binary that evaluates a mutant. If it is 0,
	// each launch gets its own limit, decided from the times of the tests it runs (testLimit and
	// togetherLimit).
	Timeout time.Duration
	// Parallel is the number of test binaries to run at once. It applies both to running mutants
	// and to measuring coverage. 0 means DefaultParallel.
	Parallel int
	// CacheDir is the directory for the previous results. If it is empty, the cache is not used.
	CacheDir string
	// CacheSeedDir is the cache directory of another checkout whose results are used too, but which is
	// never written to (cache.OpenSegments). It may be empty and has no effect without CacheDir.
	CacheSeedDir string
	// NoReuse starts over without using the previous results. The results of this run are saved to
	// CacheDir, but only at the end, not after each package.
	NoReuse bool
	// Mutators holds the names of the mutators to use (from mutators.All; not case-sensitive). nil
	// means all of them. If it is not nil, it is checked with mutators.Select (empty is an error).
	// When only some are used, the results are saved by merging them into the previous entries by
	// key, as with --since.
	Mutators []string
	// If Since is not empty, only the mutants that overlap the changes from the common ancestor of
	// that ref and HEAD to the working tree are evaluated and reported (internal/diff).
	Since string
	// IncludeTestChanges also evaluates and reports the mutants covered by a test that changed since the
	// base of Since, even if they do not overlap changes themselves (testchanges.go). It is an error
	// without Since, and with DryRun, which does not measure the coverage.
	IncludeTestChanges bool
	// If Only is not empty, only the mutants with these keys (instrument.Mutant.Key, the id in the
	// JSON and agent reports) are evaluated and reported. As with Since, their results are merged
	// into the previous entries. A key that no mutant of the target packages has is an error. With
	// Since too, a mutant has to be selected by both (newSelection).
	Only []string
	// TimeBudget is how long the run may take, from the call of Run on. Once that time has passed, no
	// other package or mutant is started, and the mutants that are left are Pending (OutOfTime), except for
	// those whose previous results can be used without building anything (stage 1). What has been started is
	// finished, so the run takes somewhat longer. With a budget, the packages with the fewest mutants, and
	// in each of them the mutants with the fastest tests, are evaluated first. 0 means no limit.
	TimeBudget time.Duration
	// MutantsPerLine is the maximum number of mutants to evaluate for each line of a file (sampleLines).
	// The others are Pending (SampledOut), even if there are previous results for them. It does not apply
	// to mutants selected by Only. 0 means no limit.
	MutantsPerLine int
	// ToolVersion is the version of gomutator. A change invalidates the whole cache.
	ToolVersion string
	// CrossPackage evaluates each mutant not only with the tests of its own package but also with
	// the tests of the other packages in this run that link its package (including packages that
	// contain only test files). If it is false, only the tests of its own package are used.
	CrossPackage bool
	// CrossUncovered, with CrossPackage, limits evaluation with other test sources to the mutants
	// that no test of their own package covers (those that would be NoCoverage without the flag)
	// (fast mode; --cross-package=uncovered of the CLI). If it is false (the default), mutants
	// covered by the tests of their own package (those that survived them) are evaluated with the
	// tests of other test sources too (full mode; --cross-package and --cross-package=all of the
	// CLI).
	CrossUncovered bool
	// NoInfection runs all covering tests without selecting by infection (the previous method; for
	// comparison and troubleshooting). Previous results narrowed by recordings (Narrowed) are not
	// used in stage 1 or stage 2.
	NoInfection bool
	// IsolateTests runs every test of a mutant in a process of its own. By default, several tests are run in one
	// process first (evaluate.go). A pass means less then, so the results of the two modes are never mixed:
	// this is part of the cache key.
	IsolateTests bool
	// DryRun stops after creating the mutants and selecting them (Since and Only), and returns the
	// mutants to evaluate as Pending (--dry-run of the CLI). Apart from loading and type-checking
	// (go/packages runs go list internally, and the C compiler may run for cgo packages), it runs
	// no go env, no go list for dependency hashes, no builds, and no tests, and it does not read or
	// write the cache. The number of Pending mutants therefore includes those whose previous
	// results could be reused.
	DryRun bool
	// ExcludeFiles holds the patterns of the files in which no mutants are created (--exclude-files
	// of the CLI; see fileExcluder for the syntax). It is not part of the cache key, and nothing is
	// merged because of it.
	ExcludeFiles []string
	// If Progress is not nil, the progress is written to it (the CLI reads it for display). It has
	// no effect on verdicts.
	Progress *Progress
	// SkipCalls holds the patterns of the calls that STMT does not delete (--skip-calls of the CLI,
	// as expanded by mutators.ExpandSkipCalls). nil means that no call is left out (the CLI passes
	// the default, mutators.DefaultSkipCalls). It is not part of the cache key, and nothing is
	// merged because of it.
	SkipCalls []string

	// now stands in for time.Now to measure the time for TimeBudget (tests use this). It may be nil.
	now func() time.Time
	// tools stands in for the go command and test binaries (tests replace it with a fake
	// implementation). nil means the real ones (toolchain.go).
	tools toolchain
	// coverPkgLimit is the maximum length of the value passed to -coverpkg (coverPkgs). 0 means
	// maxCoverPkg (tests make it smaller).
	coverPkgLimit int
	// aloneTimeout is the limit of one alone check with no mutant active (checkAlone). 0 means that
	// it is decided from the time in the coverage measurement (recordTimeout; tests and the verify
	// checks make it smaller so that tests that never stop are cut off sooner).
	aloneTimeout time.Duration
	// keepFast is the time below which a test is not left out even if it did not infect the mutant
	// in the recordings (plan). 0 means fastTestLimit. A negative value means that no test is kept
	// for this reason (tests with the real go use this to check the path that leaves tests out).
	keepFast time.Duration
	// recheckFloor is the part of the time for running contended tests again that does not depend on
	// the time spent so far (evaluator.recheck). 0 means the constant of the same name. With a
	// negative value, nothing is run again (tests use this).
	recheckFloor time.Duration
	// tuneSelection changes the selection of the run before it is used (tests use this to set the
	// steps that no setting uses yet).
	tuneSelection func(*selection)
	// wrapStore replaces the store of the previous results with one that wraps it (tests use this to
	// record what a run looks up and saves).
	wrapStore func(cache.Store) cache.Store
}

// Report is the result of Run.
type Report struct {
	Results []MutantResult
	// Builds is the number of times test binaries with embedded mutants were built. It includes
	// rebuilds and the builds of the bisection when a build failed and the offending mutation sites
	// were searched for.
	Builds      int
	CoverBuilds int // number of times coverage test binaries were built
	TestRuns    int // number of test binary launches with a mutant active, including those that confirm a failure (launches for recording infection and those with no mutant active are not included)
	RecordRuns  int // number of test binary launches for recording infection (2 or 4 per test; see recordPasses, and skipOrder for skipping the runs that vary the order; runs made again because they failed, and tests recorded again after the wrappers were removed, are counted again)
	RecordSkips int // number of recording runs with varied map order that were skipped (2 for each test that did not reach a wrapped map range in its two natural-order runs)
	AloneChecks int // number of test binary launches for checking tests alone with no mutant active (tests that could not be recorded and tests used with --no-infection; one per test, two more if map ranges are wrapped, in ascending and descending order, and one more for each that failed)
	Reused      int // number of mutants whose previous result was used
	// Total is the number of mutants before narrowing with --since and --only. Since and Only are the
	// values of these flags.
	Total int
	Since string
	Only  []string
	// IncludeTestChanges is the value of this setting.
	IncludeTestChanges bool
	// TimeBudget and MutantsPerLine are the values of these settings.
	TimeBudget     time.Duration
	MutantsPerLine int
	// DryRun means that Config.DryRun was set (the mutants were only listed and not evaluated).
	DryRun bool
	// ExcludedFiles and ExcludedMutants are the number of files excluded by --exclude-files
	// (Config.ExcludeFiles) and the number of mutants that would have been created in them (they
	// are part of neither Total nor Results). With --since, only the mutants that overlap the
	// changes, and their files, are counted. They are never counted with --only, which cannot select
	// them.
	ExcludedFiles   int
	ExcludedMutants int
	// Warnings holds things that did not stop the run but that the user should know (without the
	// "warning: " prefix). One that lists several tests or mutants has a line for each, after the first
	// one and indented (itemized).
	Warnings []string
}

// warn adds a warning. The same warning is added only once (with --cross-package, a warning about
// one test source comes up for every package it links).
func (r *Report) warn(warnings ...string) {
	for _, w := range warnings {
		if !slices.Contains(r.Warnings, w) {
			r.Warnings = append(r.Warnings, w)
		}
	}
}

// Count returns the number of mutants whose verdict is status.
func (r *Report) Count(status Status) int {
	n := 0
	for _, m := range r.Results {
		if m.Status == status {
			n++
		}
	}
	return n
}

// CountPending returns the number of Pending mutants with the reason why.
func (r *Report) CountPending(why PendingReason) int {
	n := 0
	for _, m := range r.Results {
		if m.Status == Pending && m.PendingReason == why {
			n++
		}
	}
	return n
}

// Score returns the percentage of mutants that were detected (Killed and Timeout). The denominator,
// scored, is the number of Killed, Survived, Timeout, and NoCoverage mutants; CompileError, Ignored,
// and Pending are not included. If scored is 0, score is 0.
func (r *Report) Score() (score float64, detected, scored int) {
	detected = r.Count(Killed) + r.Count(Timeout)
	scored = detected + r.Count(Survived) + r.Count(NoCoverage)
	if scored > 0 {
		// Multiply by 100 before dividing. Dividing first would make 29/100, for example, come out
		// as 28.999….
		score = float64(detected*100) / float64(scored)
	}
	return score, detected, scored
}

// MaxDefaultParallel is the upper bound of the default parallelism (DefaultParallel). On a machine
// with 20 logical CPUs, the heaviest package stopped getting faster at about 4 test binaries at
// once and lighter ones at 8 to 10. The verdicts at 6 were the same as at 4, while at 20 some
// mutants that would have finished timed out.
const MaxDefaultParallel = 6

// DefaultParallel returns the number of test binaries to run at once when Config.Parallel is 0:
// the number of CPUs numCPU, at most MaxDefaultParallel and at least 1.
//
// Running more at once than there are CPUs hardly makes things faster; it mostly makes each one
// slower.
func DefaultParallel(numCPU int) int {
	return max(1, min(numCPU, MaxDefaultParallel))
}

// Run embeds all mutants of the target packages, builds a test binary only once for each package
// whose tests are used (a test source), and runs it for each mutant. A mutant is evaluated with the
// tests of its own package. With cfg.CrossPackage, it is evaluated with the tests of every test
// source of this run that links its package.
//
// If the previous results are used, the results are saved each time the evaluation of a package is
// complete, so that a run that is interrupted later, or that fails in a later package, does not lose
// them: the next run reuses them. Nothing is saved for the package in progress. If results cannot be
// saved, the run goes on, and a warning in the report says so.
func Run(ctx context.Context, cfg Config) (*Report, error) {
	budget := newBudget(cfg)
	switch {
	case !cfg.IncludeTestChanges:
	case cfg.Since == "":
		return nil, errors.New("--include-test-changes requires --since")
	case cfg.DryRun:
		return nil, errors.New("--include-test-changes cannot be used with --dry-run, because finding the mutants that the changed tests cover takes a coverage measurement")
	}
	patterns := cfg.Patterns
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	dir, err := filepath.Abs(cfg.Dir)
	if err != nil {
		return nil, err
	}
	if cfg.Parallel <= 0 {
		cfg.Parallel = DefaultParallel(runtime.NumCPU())
	}
	tc := cfg.tools
	if tc == nil {
		tc = realToolchain{}
	}
	tc = withProgress(tc, cfg.Progress)
	var envJob *job[map[string]string]
	var depJob *job[depSums]
	// A dry run uses neither the cache nor test sources, so it runs neither go env nor go list for
	// dependency hashes (it does call tc.load to load the packages).
	if cfg.CacheDir != "" && !cfg.DryRun {
		envJob = start(ctx, func(ctx context.Context) (map[string]string, error) { return tc.goEnv(ctx, dir, goEnvVars...) })
		defer envJob.stop()
	}
	// Run go list even when the cache is not used, to determine the test sources without counting
	// test files excluded by build constraints (hasTests; --cross-package also looks at the tests
	// of other packages).
	if !cfg.DryRun {
		depJob = start(ctx, func(ctx context.Context) (depSums, error) { return depHashes(ctx, tc, dir, patterns) })
		defer depJob.stop()
	}
	pkgs, err := tc.load(dir, patterns)
	if err != nil {
		return nil, loadError(ctx, tc, dir, patterns, depJob, err)
	}

	var use []string // nil means all
	if cfg.Mutators != nil {
		if use, err = mutators.Select(cfg.Mutators); err != nil {
			return nil, err
		}
		if len(use) == len(mutators.All) {
			use = nil
		}
	}
	opts := instrument.Options{Mutators: use}
	excluder, err := newFileExcluder(dir, cfg.ExcludeFiles)
	if err != nil {
		return nil, err
	}
	if excluder != nil {
		opts.SkipFile = excluder.match
	}
	var calls *mutators.CallMatcher
	if len(cfg.SkipCalls) > 0 {
		if calls, err = mutators.NewCallMatcher(cfg.SkipCalls); err != nil {
			return nil, fmt.Errorf("--skip-calls: %w", err)
		}
		opts.SkipCall = calls.Match
	}
	in, err := instrument.New(pkgs, opts)
	if err != nil {
		return nil, err
	}
	// Mistakes in directives, and exclusion patterns that match nothing. They are determined from
	// the sources every time, so they are not kept in the cache (pkgWarnings).
	notices := append(noticeWarnings(dir, in.Notices), excluder.unused()...)
	if use == nil || slices.Contains(use, mutators.StmtName) {
		// Call patterns are matched only while looking for STMT sites, so a run that does not
		// create STMT mutants gives no notices about them.
		notices = append(notices, calls.Unused()...)
	}
	sel, selWarnings, err := newSelection(ctx, dir, cfg, in)
	if err != nil {
		return nil, err
	}
	notices = append(notices, selWarnings...)
	if cfg.DryRun {
		return dryRun(cfg, in, sel, notices), nil
	}
	ignored := sel.pick(ignoredMutants(in.Ignored))
	tmp, err := os.MkdirTemp("", "gomutator-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	// If TMP (TMPDIR) is a relative path, MkdirTemp returns a relative path too. Test binaries run
	// in the directory of their package, so make the path absolute to keep paths such as that of
	// the record file (GOMUTATOR_RECORD) correct.
	if tmp, err = filepath.Abs(tmp); err != nil {
		return nil, err
	}
	b := &builder{dir: dir, tmp: tmp, in: in, excluded: map[int]string{}, tc: tc}
	if err := b.regenerate(); err != nil {
		return nil, err
	}

	rep := newReport(cfg, in)
	rep.ExcludedFiles, rep.ExcludedMutants = excludedCounts(sel, in.Excluded)
	rep.warn(notices...)

	// The result of go list is used to determine the test sources (test files excluded by build
	// constraints are not counted; hasTests). Without --cross-package, a failure to read it does
	// not stop the run, and the *_test.go files in the directory are used instead (if the cache is
	// used, that path returns the same error).
	var deps depSums
	if depJob != nil {
		d, err := depJob.wait()
		switch {
		case err == nil:
			deps = d
		case cfg.CrossPackage:
			return nil, err
		}
	}
	sources := sourcesFor(pkgs, deps, cfg.CrossPackage)
	sources.all = !cfg.CrossUncovered

	// The cache is not used if there is no directory for it.
	var saved runCache
	var cacheWarning string
	if cfg.CacheDir != "" {
		if saved, cacheWarning, err = loadCache(cfg, pkgs, sources, envJob, depJob); err != nil {
			return nil, err
		}
	}
	reuse := saved.store != nil && !cfg.NoReuse
	if cfg.IncludeTestChanges {
		if err := sel.addTestChanges(ctx, pkgs, sources, deps); err != nil {
			return nil, err
		}
		if reuse {
			sel.addEarlier(in.Mutants, sources, saved)
		}
		// Some of the candidates may turn out not to be covered by the changed tests. That is checked at the
		// end.
		warnings, err := checkOnly(cfg, slices.Concat(sel.candidates(in.Mutants), ignored))
		if err != nil {
			return nil, err
		}
		rep.warn(warnings...)
	}
	// The mutants to evaluate, and those that are only reported.
	selected, sampledOut := sel.choose(in.Mutants)
	// Packages whose test files are all excluded by build constraints. Print the warning every time
	// so that a missing tag is noticed (it is not kept in the cache). Only for packages that have
	// mutants to evaluate.
	rep.warn(constrainedWarnings(pkgs, deps, selected)...)
	if cacheWarning != "" {
		rep.warn(cacheWarning)
	}

	byPkg := map[string][]instrument.Mutant{}
	for _, m := range selected {
		byPkg[m.PkgPath] = append(byPkg[m.PkgPath], m)
	}
	cfg.Progress.begin(len(byPkg))
	env := &runEnv{cfg: cfg, dir: dir, tmp: tmp, rep: rep, b: b, tc: tc, patterns: patterns, budget: budget}
	saver := &snapshotSaver{cache: saved, rep: rep, b: b, counts: mutantCounts(in, use != nil)}
	if budget.limited() {
		pkgs = cheapestFirst(pkgs, byPkg)
	}
	for _, p := range pkgs {
		mutants := byPkg[p.PkgPath]
		if len(mutants) == 0 {
			continue
		}
		cfg.Progress.startPackage(p.PkgPath, len(mutants)) // only for display (no effect on verdicts)
		fp := saved.fps[p.PkgPath]
		warnWeakened := func(results []MutantResult) {
			if weakened := sel.weakened(results); len(weakened) > 0 {
				rep.warn(weakenedWarning(p.PkgPath, cfg.Since, weakened))
			}
		}

		// Stage 1: if all mutants to evaluate already have a verdict with the same package hash as
		// this time, reuse everything without running anything. This also works after evaluating
		// only some of them with --since or --only. It is skipped if mutants are selected by their
		// covering tests (late), which are only known once the coverage has been measured. If there is a
		// doubt about a verdict, stage 2 evaluates that mutant and reuses the others.
		var current *cache.Package
		if reuse {
			if current = saved.store.Current(p.PkgPath, fp); current != nil && !sel.late(p.PkgPath) {
				if results, ok := reuseAll(mutants, current, b.excluded, fp, cfg.Timeout, cfg.NoInfection); ok {
					saver.reused(p.PkgPath, results, current)
					rep.warn(current.Warnings...)
					warnWeakened(results)
					continue
				}
			}
		}
		// If there is no time left for stage 2, use what stage 1 has. An entry that stage 1 can use also
		// says which tests cover the mutant. If it takes the coverage to tell whether one of the others is
		// selected, it counts as if it were, so that nothing is left out without a word.
		outOfTime := func() {
			results, others := sel.pickCovered(p.PkgPath, reuseSome(mutants, current, b.excluded, fp, cfg.Timeout, cfg.NoInfection))
			sampledOut = append(sampledOut, others...)
			warnWeakened(results)
			if !slices.ContainsFunc(results, func(r MutantResult) bool { return r.Reused }) {
				saver.unevaluated(p.PkgPath, results)
				return
			}
			saver.reused(p.PkgPath, results, current)
			rep.warn(current.Warnings...)
		}
		if budget.spent() {
			outOfTime()
			continue
		}

		var prev []cache.FPCandidate
		if reuse {
			prev = saved.store.Candidates(p.PkgPath, fp)
		}
		linking := sources.linking(p.PkgPath)
		pr := pkgRun{env: env, p: p, sources: linking, mutants: mutants, prev: prev, testHashes: testHashesFor(saved.testHashes, p.PkgPath, linking), sel: sel}
		results, warnings, err := pr.run(ctx)
		if late := errors.Is(err, errOutOfTime); late && ctx.Err() == nil {
			outOfTime()
			continue
		} else if late || err == nil {
			// A launch that was killed because the run was canceled can look like one that failed, so
			// do not trust the results even if nothing along the way returned an error.
			err = ctx.Err()
		}
		if err != nil {
			return nil, saver.interrupted(err)
		}
		saver.evaluated(p.PkgPath, results, warnings, pr.dropped)
		rep.warn(warnings...)
		sampledOut = append(sampledOut, pr.sampledOut...)
		if !pr.dropped {
			warnWeakened(results)
		}
		// With --cross-package too, the verdicts of a package are complete here: run has evaluated its
		// mutants with all test sources. Packages reused in stage 1 have nothing new to save.
		if !cfg.NoReuse {
			saver.checkpoint()
		}
	}
	// Removal of the wrappers of map ranges (build and unwrapMapRanges). Not kept in the cache (a
	// run that reuses results does not build).
	rep.warn(b.mapWarnings...)
	for _, s := range sources.sorted {
		rep.warn(s.contentionWarnings()...)
	}
	saver.exclude()
	if err := ctx.Err(); err != nil {
		return nil, saver.interrupted(err)
	}
	saver.save()
	if n := rep.CountPending(OutOfTime); n > 0 {
		rep.warn(budgetWarning(cfg.TimeBudget, n, len(rep.Results), rep.TestRuns > 0, saved.store != nil && !cfg.NoReuse && saver.saveErr == nil))
	}
	// Mutants ignored by directives, statements left out by --skip-calls, and mutants left out by
	// --mutants-per-line. They are not evaluated and not kept in the cache (they are added after saving).
	rep.Results = append(rep.Results, ignoredResults(ignored, in.Ignored)...)
	rep.Results = append(rep.Results, pendingResults(sampledOut, SampledOut)...)
	if cfg.IncludeTestChanges {
		reported := make([]instrument.Mutant, len(rep.Results))
		for i, r := range rep.Results {
			reported[i] = r.Mutant
		}
		warnings, err := checkOnly(cfg, reported)
		if err != nil {
			return nil, err
		}
		rep.warn(warnings...)
	}
	if cfg.NoInfection {
		// A run that does not select by infection does not record, so do not show the Uninfected
		// mark of the recordings even on reused verdicts (Survived decided only by fast tests, or
		// without running any test). It stays in the cache and is restored when a default run
		// reuses the entry.
		for i := range rep.Results {
			rep.Results[i].Uninfected = false
		}
	}
	rep.Builds = b.builds
	for _, r := range rep.Results {
		if r.Reused {
			rep.Reused++
		}
	}
	sortResults(rep.Results)
	return rep, nil
}

// excludeSites turns the results of the mutants of excluded mutation sites into CompileError, whether
// or not they were run (a site of a package without tests may be excluded by the build of a package
// that imports it). It reports whether this changed anything that is saved to the cache.
func excludeSites(results []MutantResult, excluded map[int]string) (changed bool) {
	for i := range results {
		if reason, ok := excluded[results[i].Site]; ok {
			r := &results[i]
			changed = changed || r.Status != CompileError || r.Reason != reason
			r.Status, r.Reason, r.Tests, r.AllTests, r.Reused, r.KilledBy, r.KilledBySub = CompileError, reason, nil, false, false, "", ""
			r.Narrowed, r.Uninfected, r.retried, r.PendingReason = false, false, nil, NotEvaluated
		}
	}
	return changed
}

// sortResults sorts the results by file name and, within a file, by mutant ID (source order).
func sortResults(results []MutantResult) {
	sort.SliceStable(results, func(i, j int) bool {
		a, b := results[i], results[j]
		if a.Pos.Filename != b.Pos.Filename {
			return a.Pos.Filename < b.Pos.Filename
		}
		return a.ID < b.ID
	})
}

// diffChanged is diff.Changed (tests replace it to count the calls).
var diffChanged = diff.Changed

// newReport returns the report of a run of cfg without any results.
func newReport(cfg Config, in *instrument.Instrumenter) *Report {
	return &Report{Total: len(in.Mutants) + len(in.Ignored), Since: cfg.Since, Only: cfg.Only, DryRun: cfg.DryRun,
		IncludeTestChanges: cfg.IncludeTestChanges, TimeBudget: cfg.TimeBudget, MutantsPerLine: cfg.MutantsPerLine}
}

// pendingResults returns mutants as Pending, with the reason why.
func pendingResults(mutants []instrument.Mutant, why PendingReason) []MutantResult {
	out := make([]MutantResult, len(mutants))
	for i, m := range mutants {
		out[i] = MutantResult{Mutant: m, Status: Pending, PendingReason: why}
	}
	return out
}

// dryRun is the run for Config.DryRun. It returns the mutants selected by sel as Pending without
// evaluating them, and those that a real run would leave Pending because of Config.MutantsPerLine with
// that reason. It does not write files with embedded mutants and does not read or write the
// cache.
func dryRun(cfg Config, in *instrument.Instrumenter, sel selection, notices []string) *Report {
	selected, sampledOut := sel.choose(in.Mutants)
	ignored := sel.pick(ignoredMutants(in.Ignored))
	rep := newReport(cfg, in)
	rep.ExcludedFiles, rep.ExcludedMutants = excludedCounts(sel, in.Excluded)
	rep.warn(notices...)
	rep.Results = append(rep.Results, pendingResults(selected, NotEvaluated)...)
	rep.Results = append(rep.Results, pendingResults(sampledOut, SampledOut)...)
	rep.Results = append(rep.Results, ignoredResults(ignored, in.Ignored)...)
	sortResults(rep.Results)
	return rep
}

// excludedCounts returns the number of files and the number of mutants among excluded, the mutants
// excluded by --exclude-files, that sel selects.
func excludedCounts(sel selection, excluded []instrument.Mutant) (files, mutants int) {
	seen := map[string]bool{}
	for _, m := range sel.pick(excluded) {
		if !seen[m.File] {
			seen[m.File] = true
			files++
		}
		mutants++
	}
	return files, mutants
}

// ignoredMutants returns just the Mutant of the mutants ignored by directives and the statements
// left out by --skip-calls (for selection.pick).
func ignoredMutants(ignored []instrument.IgnoredMutant) []instrument.Mutant {
	out := make([]instrument.Mutant, len(ignored))
	for i, m := range ignored {
		out[i] = m.Mutant
	}
	return out
}

// Undetectable reports whether r is Survived without having been run, because the mutant is
// equivalent to the original (Mutant.Equivalent), so that no test can detect it.
func (r *MutantResult) Undetectable() bool { return r.Status == Survived && r.Equivalent }

// ignoredResults turns those mutants ignored by directives and statements left out by --skip-calls
// that are in selected (as selected by selection.pick) into Ignored results. Reason is the reason
// given in the directive, and SkippedCall is the callee of the call left out.
func ignoredResults(selected []instrument.Mutant, all []instrument.IgnoredMutant) []MutantResult {
	byID := map[int]instrument.IgnoredMutant{}
	for _, m := range all {
		byID[m.ID] = m
	}
	out := make([]MutantResult, len(selected))
	for i, m := range selected {
		out[i] = MutantResult{Mutant: m, Status: Ignored, Reason: byID[m.ID].Reason, SkippedCall: byID[m.ID].Call}
	}
	return out
}

// hasTests reports whether the package p has test files used under the current build settings
// (-tags in GOFLAGS, GOOS, and so on). It uses the result of go list (deps.local) if there is one,
// and otherwise the *_test.go files in the directory (hasTestFiles). If a package whose test files
// are all excluded by build constraints (such as one that has only tests with //go:build
// integration) were used as a test source, go test -c would not create a test binary, and the whole
// run would stop with an error.
func hasTests(p *instrument.Package, deps depSums) bool {
	if lp, ok := deps.local[p.PkgPath]; ok {
		return len(lp.TestGoFiles)+len(lp.XTestGoFiles) > 0
	}
	return hasTestFiles(p.Dir)
}

// hasTestFiles reports whether the directory dir has test files (build constraints are not
// considered). Files whose names start with _ or ., which go always ignores regardless of the build
// settings, are not counted.
func hasTestFiles(dir string) bool {
	m, _ := filepath.Glob(filepath.Join(dir, "*_test.go"))
	return slices.ContainsFunc(m, func(p string) bool {
		name := filepath.Base(p)
		return !strings.HasPrefix(name, "_") && !strings.HasPrefix(name, ".")
	})
}

// BaselineError is the error of Run when the tests of a target package fail with no mutant active:
// the run of all tests failed, or the test binary exited with a nonzero code while listing them (as
// when TestMain or an init function fails). It says that the tests have to be fixed, as opposed to
// gomutator or its settings. It is not used for a canceled run or for a process that could not be
// started. The failing tests of another package (Config.CrossPackage) are only a warning.
type BaselineError struct{ Err error }

func (e *BaselineError) Error() string { return e.Err.Error() }

func (e *BaselineError) Unwrap() error { return e.Err }
