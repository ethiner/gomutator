package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/diff"
	"github.com/ethiner/gomutator/internal/instrument"
	"github.com/ethiner/gomutator/internal/mutators"
	"github.com/ethiner/gomutator/internal/proctree"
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
	Pending                    // only listed, not evaluated, because of Config.DryRun (not part of the score)
)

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
	// noInfection means that the mutant was evaluated in a run that does not select by infection
	// (Config.NoInfection) (saved to the cache for Survived).
	noInfection bool
	// unchecked holds, for Survived, the contended tests (in the same form as in Tests) whose passes
	// other tests may have caused, because making them again would have taken too long
	// (evaluator.recheck). Such a verdict is not reused (cache.Entry.Unchecked).
	unchecked []string
	// together holds the paths of the test sources for which running all their tests together in one
	// process is part of the evaluation (runUnit.together). It is empty if the mutant was Killed by a
	// test that was run alone (saved to the cache, cache.Entry.Together).
	together []string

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
	// CacheDir is the directory for the previous results (the snapshot). If it is empty, the cache
	// is not used.
	CacheDir string
	// NoReuse starts over without using the previous results. The results of this run are saved to
	// CacheDir (the entries of packages that are not targets of this run are kept), but only at the
	// end, not after each package.
	NoReuse bool
	// Mutators holds the names of the mutators to use (from mutators.All; not case-sensitive). nil
	// means all of them. If it is not nil, it is checked with mutators.Select (empty is an error).
	// When only some are used, the results are saved by merging them into the previous entries by
	// key, as with --since.
	Mutators []string
	// If Since is not empty, only the mutants that overlap the changes from the common ancestor of
	// that ref and HEAD to the working tree are evaluated and reported (internal/diff).
	Since string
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
	// DryRun stops after creating the mutants and selecting them with --since, and returns the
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
}

// Report is the result of Run.
type Report struct {
	Results []MutantResult
	// Builds is the number of times test binaries with embedded mutants were built. It includes
	// rebuilds and the builds of the bisection when a build failed and the offending mutation sites
	// were searched for.
	Builds      int
	CoverBuilds int // number of times coverage test binaries were built
	TestRuns    int // number of test binary launches with a mutant active, including those that confirm a failure (one per test run alone; launches for recording infection and for alone checks are not included)
	RecordRuns  int // number of test binary launches for recording infection (2 or 4 per test; see recordPasses, and skipOrder for skipping the runs that vary the order; runs made again because they failed, and tests recorded again after the wrappers were removed, are counted again)
	RecordSkips int // number of recording runs with varied map order that were skipped (2 for each test that did not reach a wrapped map range in its two natural-order runs)
	AloneChecks int // number of test binary launches for checking tests alone with no mutant active (tests that could not be recorded and tests used with --no-infection; one per test, and one more if it failed)
	Reused      int // number of mutants whose previous result was used
	// Total is the number of mutants before narrowing with --since. Since is the value of --since.
	Total int
	Since string
	// DryRun means that Config.DryRun was set (the mutants were only listed and not evaluated).
	DryRun bool
	// ExcludedFiles and ExcludedMutants are the number of files excluded by --exclude-files
	// (Config.ExcludeFiles) and the number of mutants that would have been created in them (they
	// are part of neither Total nor Results). With --since, only the mutants that overlap the
	// changes, and their files, are counted.
	ExcludedFiles   int
	ExcludedMutants int
	// Warnings holds things that did not stop the run but that the user should know (without the
	// "warning: " prefix).
	Warnings []string
}

// togetherNote says in warnings what is done for a test that fails when run alone.
const togetherNote = "may depend on other tests, so a mutant they cover that survives the other tests is also evaluated by running all tests of this package together once in one process (Killed can then mean that a test fails only when all of them run)"

// oftenFailsNote says in warnings what a test that has failed once can do to verdicts.
const oftenFailsNote = "a failure with a mutant active only counts if it happens twice, but if the test often fails even when run alone, mutants may become Killed regardless of the mutation"

// isolatedFailureWarning is the warning for when the test source pkgPath has tests that failed when
// run alone in the coverage measurement and failed again in the retry after it
// (coverage.Map.Failed).
func isolatedFailureWarning(pkgPath string, tests []string) string {
	return fmt.Sprintf("%s: tests that fail when run alone: %s. They %s", pkgPath, strings.Join(tests, ", "), togetherNote)
}

// coverRetryWarning is the notice for when the test test of the test source pkgPath failed when run
// alone in the coverage measurement but passed when run alone once more after it
// (coverage.Map.Retried), so that it is not treated as a test that fails alone. The retry is there
// for tests that flake under the load of the parallel measurement, but a test that often fails alone
// may cause Killed regardless of the mutation, so the notice names the test (like recheckWarning).
// It is created at the time of the measurement, so it does not say how the test was used for
// evaluation (alone, together for some other reason, or not at all because the test source was
// dropped), in order not to contradict other warnings. It contains nothing that changes from run to
// run (output or times), because it is kept in the cache and printed again in stage 1.
func coverRetryWarning(pkgPath, test string) string {
	return fmt.Sprintf("%s: test %s failed when run alone during coverage measurement, but passed when run alone once more afterwards, so it is not treated as a test that fails alone (%s)",
		pkgPath, test, oftenFailsNote)
}

// aloneFailureWarning is the warning for when the test test of the test source pkgPath failed both
// while recording infection and in the alone check with no mutant active (it passed alone in the
// coverage measurement but is unstable when run alone). It is handled like a test that fails alone.
// With noInf (--no-infection) nothing is recorded, so only the alone check is mentioned. There is
// one warning per test so that the warning about a test appears only once across the batches of
// different packages.
func aloneFailureWarning(pkgPath, test string, noInf bool) string {
	how := "both while recording infection and when run alone with no mutant active"
	if noInf {
		how = "when run alone with no mutant active"
	}
	return fmt.Sprintf("%s: test %s failed %s. Such tests %s", pkgPath, test, how, togetherNote)
}

// recheckWarning is the notice for when the test test of the test source pkgPath failed in the
// record mode but passed the alone check with no mutant active, and was therefore run alone and
// used for evaluation (this is fine if the test fails only in the record mode, but a test that often
// fails alone may cause Killed regardless of the mutation, so the notice names the test).
func recheckWarning(pkgPath, test string) string {
	return fmt.Sprintf("%s: test %s failed in infection record mode, but passed when run alone with no mutant active, so it was run alone to evaluate mutants (%s)",
		pkgPath, test, oftenFailsNote)
}

// baselineFailureWarning is the warning for when the baseline run of all tests of the test source
// pkgPath failed, so that its tests that fail when run alone are not used to evaluate other
// packages. failed is the name of the first top-level test that failed, or empty if unknown. It
// contains nothing that changes from run to run (output or times), because it is kept in the cache
// and the same warning must appear only once.
func baselineFailureWarning(pkgPath, failed string) string {
	detail := ""
	if failed != "" {
		detail = " (first failing test: " + failed + ")"
	}
	return fmt.Sprintf("%s: the tests fail with no mutant active%s. Those that fail when run alone are not used to evaluate mutants of other packages",
		pkgPath, detail)
}

// coverFailureWarning is the warning for when the coverage build of the test source pkgPath or the
// listing of its tests (stage) failed, so that it is not used to evaluate other packages. It
// contains nothing that changes from run to run (the output of go), for the same reason as
// baselineFailureWarning.
func coverFailureWarning(pkgPath, stage string) string {
	return fmt.Sprintf("%s: could not measure the coverage of the tests (%s failed). They are not used to evaluate mutants of other packages",
		pkgPath, stage)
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

// Score returns the percentage of mutants that were detected (Killed and Timeout). The denominator,
// scored, is the number of Killed, Survived, Timeout, and NoCoverage mutants; CompileError is not
// included. If scored is 0, score is 0.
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
// them: the next run reuses them. Nothing is saved for the package in progress.
func Run(ctx context.Context, cfg Config) (*Report, error) {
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
		envJob = start(ctx, func(ctx context.Context) (map[string]string, error) { return tc.goEnv(ctx, dir) })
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
		return nil, err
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
	// Compute the changes for --since only once, and use the same ranges to select both the ignored
	// mutants and those to evaluate.
	changes, err := sinceChanges(ctx, dir, cfg.Since)
	if err != nil {
		return nil, err
	}
	if cfg.DryRun {
		return dryRun(cfg, in, changes, notices), nil
	}
	ignored := sinceSelect(changes, ignoredMutants(in.Ignored))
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

	rep := &Report{Total: len(in.Mutants) + len(in.Ignored), Since: cfg.Since}
	rep.ExcludedFiles, rep.ExcludedMutants = excludedCounts(changes, in.Excluded)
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
	// Packages whose test files are all excluded by build constraints. Print the warning every time
	// so that a missing tag is noticed (it is not kept in the cache). With --since, only for
	// packages that have mutants overlapping the changes.
	rep.warn(constrainedWarnings(pkgs, deps, sinceSelect(changes, in.Mutants))...)
	sources.all = !cfg.CrossUncovered

	// Cache. Not used if there is no directory for it.
	var snap *cache.Snapshot
	var fps map[string]string
	var testHashes map[string]map[string]string
	if cfg.CacheDir != "" {
		tool, err := cache.ToolID()
		if err != nil {
			// It is unknown whether gomutator has changed, so neither use the previous results nor
			// save.
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("could not read the gomutator executable, so the previous results are not used and this run's results are not saved: %v", err))
		} else {
			goEnv, err := envJob.wait()
			if err != nil {
				return nil, err
			}
			goWork := goEnv["GOWORK"]
			if goWork == "off" {
				goWork = ""
			}
			// In a workspace, the go.mod files of the loaded packages depend on the patterns, so
			// they are not part of the key. What go.mod controls (the language version and the
			// selected versions) is included per package by fingerprints.
			var goMods []string
			for _, p := range pkgs {
				if p.GoMod != "" && goWork == "" {
					goMods = append(goMods, p.GoMod)
				}
			}
			deps, err := depJob.wait()
			if err != nil {
				return nil, err
			}
			env, err := cache.EnvKey(goEnv, goMods, goWork, cfg.ToolVersion, tool)
			if err != nil {
				return nil, err
			}
			// Read it even with NoReuse. It is not used for evaluation, but saving must not drop
			// the entries of packages that are not targets of this run.
			snap = cache.Load(filepath.Join(cfg.CacheDir, cache.FileName), env)
			if fps, testHashes, err = fingerprints(deps, pkgs, env, sources); err != nil {
				return nil, err
			}
		}
	}

	// --since: evaluate only the mutants that overlap the changes.
	selected := sinceSelect(changes, in.Mutants)
	byPkg := map[string][]instrument.Mutant{}
	for _, m := range selected {
		byPkg[m.PkgPath] = append(byPkg[m.PkgPath], m)
	}
	cfg.Progress.begin(len(byPkg))
	// Packages of which only some mutants are evaluated. Their results are saved to the cache by
	// merging them into the previous entries by key, and the entries that were not evaluated do not
	// get the current package hash (otherwise, the next full run would reuse in stage 1 even what
	// was not evaluated).
	partial := map[string]bool{}
	if use != nil {
		// Mutants of the mutators that are not used were just not created; they were not evaluated.
		for pkg := range byPkg {
			partial[pkg] = true
		}
	}
	// Mutants ignored by directives are not evaluated, just as if they had not been created, so
	// merge in the same way as for a subset of --mutators (a directive is a comment and does not
	// change the hash, so the earlier entries can be reused in stage 1 once the directive is
	// removed).
	for pkg := range in.Filtered {
		if len(byPkg[pkg]) > 0 {
			partial[pkg] = true
		}
	}
	if len(selected) < len(in.Mutants) {
		chosen := map[int]bool{}
		for _, m := range selected {
			chosen[m.ID] = true
		}
		for _, m := range in.Mutants {
			if !chosen[m.ID] && len(byPkg[m.PkgPath]) > 0 {
				partial[m.PkgPath] = true
			}
		}
	}
	env := &runEnv{cfg: cfg, dir: dir, tmp: tmp, rep: rep, b: b, tc: tc, patterns: patterns}
	pkgWarnings := map[string][]string{}
	unstamped := map[string]bool{} // packages for which a test source was dropped because it failed with no mutant active or its coverage could not be measured (saveSnapshot)
	// save writes the snapshot with the results so far, all of which must be complete. It always
	// starts from the snapshot that was read, so it can be called again when there are more results.
	// It saves all of them each time, and not only those of the last package, because the build for
	// that package may have excluded mutation sites of earlier ones (excludeSites).
	save := func() error {
		excludeSites(rep.Results, b.excluded)
		next := *snap
		next.Packages = maps.Clone(snap.Packages)
		saveSnapshot(&next, rep.Results, pkgWarnings, fps, partial, unstamped)
		return next.Save(filepath.Join(cfg.CacheDir, cache.FileName))
	}
	// checkpointErr is the error of the last save made after a package. It does not stop the run,
	// because a later save, which includes the same results, may succeed. It only matters if the run
	// ends early (interrupted).
	var checkpointErr error
	interrupted := func(err error) error {
		if checkpointErr != nil {
			return fmt.Errorf("%w (the results of the packages completed before this could not be saved: %v)", err, checkpointErr)
		}
		return err
	}
	for _, p := range pkgs {
		mutants := byPkg[p.PkgPath]
		if len(mutants) == 0 {
			continue
		}
		cfg.Progress.startPackage(p.PkgPath, len(mutants)) // only for display (no effect on verdicts)
		var prev *cache.Package
		if snap != nil {
			if !cfg.NoReuse {
				prev = snap.Packages[p.PkgPath]
			}
		}

		// Stage 1: if all mutants to evaluate already have a verdict with the same package hash as
		// this time, reuse everything without running anything. This also works after evaluating
		// only some of them with --since.
		if prev != nil {
			if results, ok := reuseAll(mutants, prev, b.excluded, fps[p.PkgPath], cfg.Timeout, cfg.NoInfection); ok {
				rep.Results = append(rep.Results, results...)
				rep.warn(prev.Warnings...)
				pkgWarnings[p.PkgPath] = prev.Warnings
				continue
			}
		}

		linking := sources.linking(p.PkgPath)
		pr := pkgRun{env: env, p: p, sources: linking, mutants: mutants, prev: prev, testHashes: testHashesFor(testHashes, p.PkgPath, linking)}
		results, warnings, err := pr.run(ctx)
		if err == nil {
			// A launch that was killed because the run was canceled can look like one that failed, so
			// do not trust the results even if nothing along the way returned an error.
			err = ctx.Err()
		}
		if err != nil {
			return nil, interrupted(err)
		}
		rep.Results = append(rep.Results, results...)
		rep.warn(warnings...)
		pkgWarnings[p.PkgPath] = warnings
		unstamped[p.PkgPath] = pr.dropped
		// With --cross-package too, the verdicts of a package are complete here: run has evaluated its
		// mutants with all test sources. Packages reused in stage 1 have nothing new to save.
		if snap != nil && !cfg.NoReuse {
			checkpointErr = save()
		}
	}
	// Removal of the wrappers of map ranges (build and unwrapMapRanges). Not kept in the cache (a
	// run that reuses results does not build).
	rep.warn(b.mapWarnings...)
	for _, s := range sources.sorted {
		rep.warn(s.contentionWarnings()...)
	}
	excludeSites(rep.Results, b.excluded)
	if err := ctx.Err(); err != nil {
		return nil, interrupted(err)
	}
	if snap != nil {
		if err := save(); err != nil {
			return nil, fmt.Errorf("could not save the cache: %w", err)
		}
	}
	// Mutants ignored by directives and statements left out by --skip-calls. They are not evaluated
	// and not kept in the cache (they are added after saving).
	rep.Results = append(rep.Results, ignoredResults(ignored, in.Ignored)...)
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
// that imports it).
func excludeSites(results []MutantResult, excluded map[int]string) {
	for i := range results {
		if reason, ok := excluded[results[i].Site]; ok {
			r := &results[i]
			r.Status, r.Reason, r.Tests, r.AllTests, r.Reused, r.KilledBy = CompileError, reason, nil, false, false, ""
			r.Narrowed, r.Uninfected = false, false
		}
	}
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

// sinceChanges returns the changes since the ref since (internal/diff), or nil if since is empty.
// They are computed only once per run, and the same ranges are used to select both the ignored
// mutants and those to evaluate.
func sinceChanges(ctx context.Context, dir, since string) (*diff.Changes, error) {
	if since == "" {
		return nil, nil
	}
	return diffChanged(ctx, dir, since)
}

// sinceSelect returns only the mutants that overlap changes, or mutants unchanged if changes is
// nil.
func sinceSelect(changes *diff.Changes, mutants []instrument.Mutant) []instrument.Mutant {
	if changes == nil {
		return mutants
	}
	var selected []instrument.Mutant
	for _, m := range mutants {
		if changes.Intersects(m.File, m.StartLine, m.EndLine) {
			selected = append(selected, m)
		}
	}
	return selected
}

// dryRun is the run for Config.DryRun. It selects mutants with --since and returns them as Pending
// without evaluating them. It does not write files with embedded mutants and does not read or write
// the cache.
func dryRun(cfg Config, in *instrument.Instrumenter, changes *diff.Changes, notices []string) *Report {
	selected := sinceSelect(changes, in.Mutants)
	ignored := sinceSelect(changes, ignoredMutants(in.Ignored))
	rep := &Report{Total: len(in.Mutants) + len(in.Ignored), Since: cfg.Since, DryRun: true}
	rep.ExcludedFiles, rep.ExcludedMutants = excludedCounts(changes, in.Excluded)
	rep.warn(notices...)
	for _, m := range selected {
		rep.Results = append(rep.Results, MutantResult{Mutant: m, Status: Pending})
	}
	rep.Results = append(rep.Results, ignoredResults(ignored, in.Ignored)...)
	sortResults(rep.Results)
	return rep
}

// excludedCounts returns the number of files and the number of mutants among excluded, the mutants
// excluded by --exclude-files, that overlap changes (all of them if changes is nil).
func excludedCounts(changes *diff.Changes, excluded []instrument.Mutant) (files, mutants int) {
	seen := map[string]bool{}
	for _, m := range sinceSelect(changes, excluded) {
		if !seen[m.File] {
			seen[m.File] = true
			files++
		}
		mutants++
	}
	return files, mutants
}

// ignoredMutants returns just the Mutant of the mutants ignored by directives and the statements
// left out by --skip-calls (for selecting with --since).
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
// that are in selected (as selected by --since) into Ignored results. Reason is the reason given in
// the directive, and SkippedCall is the callee of the call left out.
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

// noticeWarnings turns the notices about directives (instrument.Notice) into warnings that start
// with the path relative to dir and the line.
func noticeWarnings(dir string, notices []instrument.Notice) []string {
	out := make([]string, len(notices))
	for i, n := range notices {
		name := n.Pos.Filename
		if rel, err := filepath.Rel(dir, name); err == nil {
			name = rel
		}
		out[i] = fmt.Sprintf("%s:%d: %s", filepath.ToSlash(name), n.Pos.Line, n.Msg)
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

// constrainedWarnings returns the warnings about packages with mutants that have *_test.go files in
// their directory, all of which are excluded under the current build settings (-tags in GOFLAGS,
// GOOS, and so on) (go list returns no test files). Such a package is treated as a package without
// tests, so a missing tag would make it look like untested code.
func constrainedWarnings(pkgs []*instrument.Package, deps depSums, mutants []instrument.Mutant) []string {
	withMutants := map[string]bool{}
	for _, m := range mutants {
		withMutants[m.PkgPath] = true
	}
	var out []string
	for _, p := range pkgs {
		lp, ok := deps.local[p.PkgPath]
		if !ok || !withMutants[p.PkgPath] || len(lp.TestGoFiles)+len(lp.XTestGoFiles) > 0 || !hasTestFiles(p.Dir) {
			continue
		}
		out = append(out, fmt.Sprintf("%s: all test files are excluded by the current build settings (-tags in GOFLAGS, GOOS and so on), so the package is evaluated as one without tests (to use the tagged tests, run with GOFLAGS=-tags=…)", p.PkgPath))
	}
	return out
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

// errBuildFailed means that go test -c failed, for example with a compile error.
var errBuildFailed = errors.New("build failed")

// Build builds the test binary of package pkgPath into out, using overlay. It returns the output of
// the go command. The error for a failed build wraps errBuildFailed.
func Build(ctx context.Context, dir, pkgPath, overlay, out string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", "test", "-c", "-o", out, "-overlay="+overlay, pkgPath)
	cmd.Dir = dir
	// Without PWD, the go command resolves the symbolic links in dir, and the files that it builds
	// are then not the ones in overlay.
	cmd.Env = append(environ(-1), "PWD="+dir)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return buf.String(), ctx.Err()
	case errors.As(err, &exitErr):
		return buf.String(), fmt.Errorf("%s: %w (%v)", pkgPath, errBuildFailed, err)
	case err != nil:
		return buf.String(), fmt.Errorf("could not run the go command: %w", err)
	}
	if _, err := os.Stat(out); err != nil {
		return buf.String(), fmt.Errorf("no test binary was produced for %s\n%s", pkgPath, buf.String())
	}
	return buf.String(), nil
}

// BaselineError is the error of Run when the tests of a target package fail with no mutant active:
// the run of all tests failed, or the test binary exited with a nonzero code while listing them (as
// when TestMain or an init function fails). It says that the tests have to be fixed, as opposed to
// gomutator or its settings. It is not used for a canceled run or for a process that could not be
// started. The failing tests of another package (Config.CrossPackage) are only a warning.
type BaselineError struct{ Err error }

func (e *BaselineError) Error() string { return e.Err.Error() }

func (e *BaselineError) Unwrap() error { return e.Err }

// errBaselineFailed means that a test failed with no mutant active. The temporary directory
// (internal/proctree) is what can make tests fail here that pass with go test.
var errBaselineFailed = errors.New("the tests fail with no mutant active; fix the tests first (if they pass with go test, note that gomutator gives each launch an empty temporary directory of its own, with a longer path)")

// Baseline runs the tests with no mutant active, checks that they pass, and returns the time taken.
// args holds the arguments passed to the test binary (all tests if empty).
func Baseline(ctx context.Context, bin, pkgDir string, args ...string) (time.Duration, error) {
	start := time.Now()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = pkgDir
	cmd.Env = environ(-1)
	out, err := proctree.CombinedOutput(cmd)
	if err != nil {
		return 0, fmt.Errorf("%w: %w\n%s", errBaselineFailed, err, out)
	}
	return time.Since(start), nil
}

// maxCoverPkg is the maximum length of the value passed to -coverpkg. The command line on Windows is
// limited to 32767 characters, so this leaves some margin.
const maxCoverPkg = 16 << 10

// coverPkgs returns what to pass to -coverpkg in the coverage build of a test source: normally
// links (the import paths of the loaded packages it links). If they exceed limit when joined with
// commas, it returns patterns, the patterns used for loading. All of links are loaded packages, and
// every loaded package matches patterns, so the measured packages include links (go resolves the
// patterns of -coverpkg from the directory in which go test runs). The blocks measured in excess
// are never matched with any mutant, so verdicts do not change (the position of a mutant is looked
// up only in the maps of test sources that link its package).
func coverPkgs(links, patterns []string, limit int) []string {
	if len(strings.Join(links, ",")) <= limit {
		return links
	}
	return patterns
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
//     sources without tests).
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
	r := MutantResult{Mutant: m}
	r.useUnits(units)
	return r
}

// launchResult is the result of one launch of a test binary with a mutant active.
type launchResult struct {
	status Status // Killed, Survived, or Timeout
	// failed is, for Killed, the name of the first top-level test that failed, taken from the "---
	// FAIL: name" lines in the output. It is empty if there was no such line.
	failed string
	// took is the wall-clock time, and cpu the CPU time of the test process (user and system; on
	// Windows without its child processes).
	took, cpu time.Duration
}

// execTest runs the test binary once.
//
// Timeout means that the process was killed because of the limit. A process that exited by itself
// counts as finished even if the limit passed before its output was read to the end.
//
// Both on timeout and on normal exit, it kills even the grandchild processes started by the tests
// (proctree).
func execTest(ctx context.Context, bin, dir string, args, env []string, timeout time.Duration) (launchResult, error) {
	if err := ctx.Err(); err != nil {
		return launchResult{}, err
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	// Do not store the output; only pick up the name of the failed test.
	fw := &failWatcher{}
	cmd.Stdout = fw
	cmd.Stderr = fw
	start := time.Now()
	err := proctree.Run(cmd)
	res := launchResult{took: time.Since(start)}
	if res.status, err = outcome(ctx, err); err != nil {
		return launchResult{}, err
	}
	if s := cmd.ProcessState; s != nil {
		res.cpu = s.UserTime() + s.SystemTime()
	}
	if res.status == Killed {
		res.failed = fw.name()
	}
	return res, nil
}

// outcome returns what a launch of a test binary did: Survived (it passed), Killed (it failed), or
// Timeout (it was stopped at its limit). err is the error of proctree.Run, and ctx the context
// without the limit of the launch. It returns an error if ctx is done or if the test binary could not
// be run.
func outcome(ctx context.Context, err error) (Status, error) {
	var exitErr *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return 0, ctx.Err()
	case err == nil:
		return Survived, nil
	case errors.Is(err, proctree.ErrKilled), errors.Is(err, context.DeadlineExceeded):
		// The latter is the error if the limit passed before the process was started.
		return Timeout, nil
	case errors.As(err, &exitErr):
		return Killed, nil
	}
	return 0, fmt.Errorf("could not run the test binary: %w", err)
}

// failWatcher looks for "--- FAIL: name (time)" at the start of a line in the test output and
// remembers the first name. Indented lines are subtests and are skipped.
type failWatcher struct {
	mu      sync.Mutex
	partial []byte
	first   string
}

func (w *failWatcher) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.first != "" {
		return len(p), nil
	}
	w.partial = append(w.partial, p...)
	for {
		i := bytes.IndexByte(w.partial, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(string(w.partial[:i]), "\r")
		w.partial = w.partial[i+1:]
		if rest, ok := strings.CutPrefix(line, "--- FAIL: "); ok {
			name, _, _ := strings.Cut(rest, " ")
			w.first = name
			w.partial = nil
			break
		}
	}
	// Do not accumulate long output without newlines.
	if len(w.partial) > 64<<10 {
		w.partial = nil
	}
	return len(p), nil
}

func (w *failWatcher) name() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.first
}

// environ returns the environment variables of the parent without GOMUTATOR_ACTIVE,
// GOMUTATOR_RECORD (the record mode), and GOMUTATOR_MAPORDER (the map order while recording), and
// with the ID id set if it is 0 or greater. The recording variables are removed too, so that when
// gomutator is applied to itself, the test binaries launched by the gomutator inside the runner
// tests do not write unrelated IDs to the outer record file and do not inherit the outer order.
// Windows does not distinguish case in the names of environment variables, so neither does the
// comparison.
func environ(id int) []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(name, instrument.EnvActive) || strings.EqualFold(name, instrument.EnvRecord) ||
			strings.EqualFold(name, instrument.EnvMapOrder) {
			continue
		}
		env = append(env, kv)
	}
	if id >= 0 {
		env = append(env, instrument.EnvActive+"="+strconv.Itoa(id))
	}
	return env
}
