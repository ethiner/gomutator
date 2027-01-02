// Package runner builds test binaries and runs them for each mutant to evaluate it.
//
// For each package whose tests are used (a test source), a binary is built only once with go test
// -c -overlay=.... A mutant is evaluated with the tests of its own package. With
// Config.CrossPackage (--cross-package of the CLI), it is also evaluated with the tests of the
// other test sources in this run that link its package (including packages that contain only test
// files), its own package first and then one test source at a time (sources.go; only test sources
// that still have undetected mutants are built). With Config.CrossUncovered
// (--cross-package=uncovered), only the mutants that no test of their own package covers are
// evaluated with other test sources (fast mode). For each mutant, the covering tests that infect it
// are run with the environment variable that activates the mutant, from the shortest to the longest time
// measured in the coverage measurement, stopping at the first failure. Killed means that one of the
// covering tests fails when run alone (-test.run=^(TestX)$) with the mutant active. The covering tests are
// found by internal/coverage with a coverage binary built from the original sources.
//
// Batches (evaluator.nextBatch): most launches are of tests that pass, and starting a process often takes
// longer than the test itself. So the tests of a mutant are first run together in one process
// (-test.run=^(TestX|TestY)$ -test.failfast), the fast ones before the slow ones. If the launch passes,
// all of them have passed, and if not, the test that failed is run alone to settle the verdict. If that is not
// known, or the launch was stopped at a limit, the tests are run one at a time (after the limit of hits only until
// one of them shows that the mutation just makes a loop longer; evaluation.slow). So Killed and Timeout only come
// from a test that was run alone. A pass in a batch, however, can be due to what another test has done before
// in the same process. A mutant that a test detects alone can therefore be Survived, as it can be with go
// test. The opposite, tests that do not pass because of the mutation, but only together, gives a warning
// (MutantResult.batchOnly). Config.IsolateTests (--isolate-tests of the CLI) turns batches off. The results
// of the two modes are kept apart in the cache (cache.EnvKey).
//
// Map order (testSource.orders): a launch with a mutant active iterates over maps in ascending key order
// (instrument.EnvMapOrder), and not in the natural order, which differs each time and would make the verdict of a
// mutant that depends on it a matter of chance. A test that reaches a wrapped map range is then run in descending
// order too, and has to pass in both. What happens in an order is confirmed in the same one. An order in which the
// test does not pass with no mutant active is not used. A mutant that is detected only in descending order is
// Killed or Timeout like any other, and a warning names it (MutantResult.descOnly), because go test may detect it
// only sometimes. Only the ranges that the instrumentation wraps have a fixed order: not those in test files, in
// packages without mutants in this run, and in files with a language version below go1.23. Pointers and channels as keys are sorted by
// address, which can differ between two launches.
//
// Selecting tests by infection (infection.go): each covering test is run alone with the switch
// binary in the record mode (instrument.EnvRecord), 2 or 4 times (twice with map ranges in the
// natural order, and once each in ascending and descending key order; the latter two are skipped
// for a test that passed both natural-order runs without reaching a wrapped map range). This
// collects, for each test, the mutants whose value differed from the original at the mutation site
// (the mutants it infects). A mutant is evaluated with the covering tests that infect it and those
// that are fast (fastTestLimit). Coverage and infection are also determined by running each test
// alone, so "running a test" means the same while recording and while evaluating (except in a batch), and
// leaving out tests that do not infect does not change the verdict as long as the tests are deterministic. If
// no test infects it, it is marked Survived without running the slow tests, and
// MutantResult.Uninfected is set. If the recordings of some test disagree about infection, nothing
// is left out of that unit. A test whose recording failed, timed out, or could not be read is first
// run alone once with no mutant active, and if map ranges are wrapped, in the two fixed map orders as well
// (checkAlone; a warning names it if it fails). Tests and the test hashes
// are determined by the unit before any tests are left out. Config.NoInfection (--no-infection of
// the CLI) turns off only the selection by infection, so that all covering tests are run.
//
// Tests that fail alone: a test that failed both in the coverage measurement and in the retry after
// it (coverage.Map.Failed), or that failed or timed out in checkAlone, may depend on what other
// tests leave behind. It is never run alone to evaluate a mutant, because its failure would say
// nothing about the mutation. A mutant that it covers is evaluated with the other tests first. If it
// survives them, all tests of the test source are run together once in one process, with nothing
// else running (runUnit.together). Tests and the test hashes then cover all tests of the test
// source. What a test that fails alone covers is measured by running all tests with and without it
// (internal/coverage). A test that passed the retry (coverage.Map.Retried) is used like any other
// test, and a warning names it (coverRetryWarning). The saved entry of each mutant evaluated with it
// names it too (cache.Entry.Retried), so that the warning is given again when the verdict is reused.
//
// Launches that disturb each other (evaluate.go): tests that use the same fixed port or file, or
// that depend on timing, can fail, hang, or pass because of another test that is running, and a
// launch that was stopped can leave something behind that makes a later one fail. So a failure, or
// a launch that reaches its limit almost without using the CPU, counts only if it happens again
// with nothing else running, and is discarded if the test passes confirmRuns times instead
// (evaluator.decide). This is the same at any parallelism. The passes of such a test (behavior)
// that happened while others were running, or in a batch, are made again for the mutants that survived it, as
// far as the time allows. Alone checks that fail, and recordings that fail while others are running, are
// made again too, because they decide which tests are run for a mutant and how, and so is a run of
// all tests with no mutant active that fails (baseline; baseline.go). Launches that run all tests
// together always have nothing else running. Warnings name the tests (contentionWarnings).
//
// Verdicts (a mutant is Pending until one of them is settled; the results have Pending mutants only because of
// Config.DryRun, Config.MutantsPerLine, and Config.TimeBudget, and MutantResult.PendingReason says which):
//   - No covering tests: NoCoverage (nothing is run)
//   - Equivalent to the original, as the instrumentation finds from the code
//     (instrument.Mutant.Equivalent): Survived (nothing is run, since no test can detect it)
//   - There are covering tests, but none infects the mutant: Survived (slow tests are not run; fast
//     tests were run and passed. Uninfected; a run with --no-infection does not show the mark, even
//     on reused verdicts)
//   - A test failed twice, the second time with nothing else running, either alone or when all tests
//     were run together: Killed
//   - All launches passed, or their failures and timeouts were discarded: Survived
//   - A launch reached its limit (if it hardly used the CPU, twice, the second time with nothing else
//     running): Timeout (the whole process tree is killed)
//   - A launch evaluated the mutation site far more often than the test does with no mutant active,
//     and ran for much longer than the test takes, and did so again with nothing else running and at least
//     hitFloor of time: Timeout (the test binary exits by itself; MutantResult.HitLimit)
//   - The build fails with the mutant embedded: CompileError (not run, and not part of the score)
//
// If the switch build fails, the offending mutation site (Site; a comparison, arithmetic, a
// logical expression, a !, a condition, a statement, or a return) is identified from the position of
// the error and excluded, and the build is tried again. If the position does not identify it, it is
// searched for by bisection (build.go).
//
// The timeout limit is decided for each launch of a test binary from the tests it runs. For a
// launch with a single test, it is 3 times the longer of the time of the test in the coverage
// measurement and the time it took to pass when run alone with the switch binary and no mutant
// active (recording or alone check; switchTook; for the mutant's own test source, capped at T, the
// time of the baseline run of all tests), plus 5 seconds (testLimit). For a launch that runs all
// tests together, it is 3 times T plus 5 seconds, with T of that test source (togetherLimit), and for a
// batch, 3 times the sum of the times of its tests plus 5 seconds (batchLimit; all in limits.go). The limit of
// a batch only says when to go on with its tests one at a time, so it is never part of a result. All of these
// times include what sorting the keys of maps adds (sortTook).
// The recordings also say how often a test evaluates each mutation site. A launch of a single test, or of a
// batch (with the sum of its tests), that does so more than 100 times as often, and more than 10000 times (hitLimit), is stopped once it
// has also run for 3 times the time of the test and 1/16 of its time limit (hitTime). Both conditions
// are needed, because a mutation can make a loop much longer that still ends in no time. Such a launch of a single
// test is made again with nothing else running and at least 2 seconds (hitFloor), and only that one counts. It has a
// soft memory limit (GOMEMLIMIT, unless the user has set it), because an endless loop may allocate memory all that
// time. If the test passes then, the loop ends, and the other tests are run with that mutant with at least 2 seconds
// for each from the start, several in one process again (evaluation.slow).
// There is no such limit without the recordings of the test, which means with Config.NoInfection or if
// one failed, nor for a launch that runs all tests together, nor if the time limit is reached first.
// Config.Timeout (--timeout of the CLI) sets the same value for all launches (for a batch, it lowers the limit
// to this value for each of its tests). The number of
// launches at once is the number of CPUs, up to 6 (DefaultParallel). It can be changed with
// Config.Parallel (--parallel of the CLI).
//
// Config.Since and Config.Only (--since and --only of the CLI) narrow the mutants to evaluate, and so
// does Config.MutantsPerLine (--mutants-per-line), which limits their number for each line. The
// selection has three steps: one that looks at each mutant (Since and Only), one that looks at the tests
// that cover each mutant (Config.IncludeTestChanges), and one that looks at all mutants left
// (MutantsPerLine; sample.go) (selection; selection.go).
//
// With Config.IncludeTestChanges (--include-test-changes), a mutant that does not overlap the changes of
// Since is selected too if a test that changed since the base covers it: one that is among the tests that its
// verdict depends on (MutantResult.Tests), of its own package or, with Config.CrossPackage, of another one.
// testchanges.go finds the changed tests. The coverage is only measured after the previous results have been
// looked up, so stage 1 is skipped for each package that is evaluated with changed tests. All of its
// mutants are candidates until the coverage is known, and then only the selected ones are evaluated or
// reused in stage 2, reported, and saved. If the time is up before that, those of which it is not known
// are Pending. Nothing about the reuse is special: a verdict that depends on the old version of a test does
// not meet the conditions of stage 2.
//
// The coverage does not tell which mutants a changed test has covered before. If previous results with the
// same code of the function depended on it, the mutant is selected as if it overlapped the changes
// (selection.addEarlier), whether other tests cover it now or not. For this, tests also count that are not
// used any more because of the changes: those of a package whose test files were deleted or excluded, and
// with Config.CrossPackage, of one that does not link the target package any more (formerSources). Without
// previous results, nothing is known about such mutants. weakenedWarning names those that a changed test
// detected and that no test detects now.
//
// The entries of the mutants left out stay in the cache as they are: when the results of a package are saved,
// they make its other entries obsolete only if they stand for all its mutants (mutantCounts and
// snapshotSaver.update; snapshot.go). So do those of mutants without a verdict (Pending and Ignored), which
// are never saved.
//
// Config.TimeBudget (--time-budget) limits the time of the whole run. Once it is up, the run does not start
// another package, test source, or mutant, but it finishes what it has started and kills nothing (budget.go).
// Whether there is time is checked before each of them, before each launch of a recording or an alone check,
// and for a mutant, with regard to the launches that confirm the failures of those before it
// (runEnv.runMutants). A build and a coverage measurement always end by themselves, and once there is
// the coverage, the previous results of the package can be reused in stage 2 even if there is no time for more.
// Of the packages that are left, those results are used that stage 1 allows, for each mutant by itself
// (reuseSome). All other mutants are Pending. In particular, a mutant that has survived the tests of some
// test sources, but not been run with all of them, is not Survived. The verdicts that there are do not
// differ from those of a run without a budget, and are saved in the same way, so that the next run goes on
// with the other mutants. To have as many verdicts as possible when the time is up, a run with a budget
// starts with the packages with the fewest mutants (cheapestFirst), and in each batch with the mutants with
// the fastest tests (sortByCost).
//
// Saving: packages are evaluated one after another, and the results are saved to the cache each time
// the evaluation of one is complete, so that the next run can go on where a run that was canceled,
// killed, or stopped by an error left off. The verdicts of a package are complete when all test
// sources that evaluate its mutants have been run, which with --cross-package includes those of
// other packages (pkgRun.run, which calls pkgRun.runSource for each; pkgrun.go). The one thing that
// can still change them is the build for a later package, which may exclude mutation sites
// (CompileError). So snapshotSaver (snapshot.go) keeps track of the packages with results that may not
// be in the cache: those evaluated since the last save, those of which a later build changed the
// results, and those of a save that failed. Each save is only about these. A save that fails does not
// stop the run, because the verdicts are not affected: it adds a warning (snapshotSaver.commit), and the
// next save includes the same results. Nothing is saved for a
// package in which the run was canceled or failed; its entries from earlier runs stay. A run with
// Config.NoReuse (--no-cache) saves only at the end.
//
// The runner reads and saves previous results only through the seam cache.Store, which hides how they
// are laid out on disk. Run looks up a package when it gets to it (Store.Current for stage 1 and
// Store.Candidates for stage 2) and passes on what is new (Store.Save): for a package that was
// evaluated, the entries evaluated or revalidated in this run; for a package reused in stage 1, only
// the mutants whose sites were excluded since. Merging them with the previous entries is up to the
// store. Store.Reused tells it about each package reused in stage 1, so that it knows which results are
// still in use, and Store.Save without anything to save that the run is over, so that it can tidy up. The
// store that Run opens is a cache.SegmentStore in Config.CacheDir, which keeps the
// results of earlier states of the code. So after switching to another branch and back, stage 1 reuses
// everything (TestRunBranchABA), and stage 2 can use the results of each of these states, unless they
// contradict each other or are in doubt (chooseEntry). Tests put a store that records the calls in between
// (Config.wrapStore; store_test.go).
//
// The hashes that decide about reuse contain no path that depends on where the module is checked out
// (cache.EnvKey and fingerprints; the one exception is the target of a link in testdata that cannot be
// followed, cache.HashDir), so the results of one checkout are valid in another one with the same
// files. A directory that replace points to counts by the contents of its files (modulesOf). An
// absolute path in go.mod or go.work is part of the contents of that file, so it has to be the same.
// If GOFLAGS contains -modfile or -overlay, go reads files that no hash covers, so the run neither
// reuses nor saves results, and a warning says so (loadCache).
//
// go env and go list -deps -test run at the same time as the packages are loaded. For packages
// without previous entries, the switch binary is built at the same time as the coverage build and
// measurement (job).
//
// Test binaries are launched through internal/proctree, which kills the descendants started by the
// tests both on timeout and on normal exit (a Job Object on Windows, a process group on Unix), and
// gives each launch a temporary directory of its own, which it removes afterwards.
//
// The go command and the test binaries are launched through the toolchain seam (toolchain.go). The
// default is the real implementation. Tests check the decision logic (reusing the cache, selecting
// with --since, limits and the recording of Timeout, tests that fail alone, tests that disturb each
// other, failures with no mutant active, excluding mutation sites after a build failure, and
// selecting by infection) with a fake implementation (fake_test.go) in logic_test.go,
// infection_test.go, contention_test.go, batch_test.go, and eval_order_test.go. By default, every test
// infects every mutant in the recordings of the fake (so the execution is the same as without
// selection), and tests specify the pairs that do not infect. The fake returns results from a
// "world of tests" defined by the test and starts no processes. Loading packages (instrument.Load)
// also goes through the seam, and the fake loads them without running the go command
// (srcload_test.go). TestSrcLoadMatchesLoad checks that it gives the same result as the real one.
// Only the tests that use replace, vendor, go.work, or cgo (such as TestRunCacheReplace,
// TestRunCacheOtherCheckout, and TestRunCacheCgo) use the real loading, because the fake one cannot
// handle imports of other modules and cgo. TestRunCacheWorkspaceRequire uses the real go env too
// (tracked_test.go).
// TestRunCacheWorkspacePatterns calls the fake loading for each module of the workspace. Up to 4
// tests that call Run run at the same time. When applying gomutator to itself, set the environment
// variable GOMUTATOR_TEST_SLOTS=1 to run them one at a time (the lower bound of the default limit
// is decided from the time of the baseline run or the test times in the coverage measurement, so it
// shrinks as t.Parallel makes the tests faster).
//
// Only the tests that rely on facts about the go command and test binaries that the fake cannot
// check go through the real go.
//   - TestRunSample and TestRunSampleAllMutators: all of testdata/sample. The verdicts match the
//     table in its README, and the original files are not modified
//   - TestRunTricky: which positions the coverage measures (it does not measure the initialization
//     of package variables or case expressions), and that packages without tests are not built
//   - TestRunNamedBoolDefault, TestRunEquality, and TestRunAllMutatorsTraps: the embedded code
//     builds, and the mutations behave as derived by hand
//   - TestRunSymlinkedDir: the go command finds the files of the overlay also when the directory of
//     the module is behind a symbolic link
//   - TestRunZeroShadowedType: the offending mutation site is identified from the position of a
//     real compiler error and excluded
//   - TestRunLoopsAndAssign and TestRunHitLimitReal: a mutation that never stops is cut off with a
//     real test binary (Timeout), by the limit of hits long before the time limit, also in a function
//     that recovers from panics, and at the time limit with --no-infection. Mutations that make a
//     loop or a recursion thousands of times longer, but not endless, get the verdict of the tests
//   - TestRunSince: --since works with the real git and go (the tests with the fake implementation
//     use the real git too)
//   - TestExecTest: verdicts from a test binary, and no grandchild process left after a timeout or
//     a normal exit
//   - TestRunCrossPackageReal: with --cross-package, the file names in the profile when several
//     packages are passed to -coverpkg, the go list output for packages that contain only test
//     files, and that the binaries of other test sources contain the transformed code
//   - TestRunInfectionReal: the verdicts selected by the recordings of the real runtime are the
//     same as when all covering tests are run, and only the mutants derived by hand are marked
//     (including infection in the initialization of package variables, case expressions,
//     short-circuit evaluation, and a child process in which a test runs itself again)
//   - TestRunMapOrderFirstBig: the recording runs that vary the map order see an infection that
//     depends on the order of a map with 2 elements, and these runs are skipped for tests that do
//     not reach a wrapped map range
//   - TestRunMapOrderReal: mutants that a test detects only in one map order get the same verdicts and
//     warnings in each of 20 runs
//   - TestRunLoadErrorReal: what go env and go list say in the directory of a go.work file and about a package
//     of which only the tests are broken
//   - TestRunMapRangeFallback: a test that looks at the name of the calling function fails with no
//     mutant active when map ranges are wrapped, so the wrappers are removed, the binary is built
//     again, and evaluation goes on without stopping
//   - TestRunMapRangeRecover: when the body of a map range in a deferred function calls recover
//     directly, the range is not wrapped, so it can recover, and a panic of a mutant does not
//     result in Killed
//   - TestRunBuildConstraintsReal: when a package whose only tests have build tags is run without
//     the tags, go list returns no test files, so it is treated as a package without tests (the run
//     as a whole does not stop) and a warning is printed (both with and without the cache)
package runner
