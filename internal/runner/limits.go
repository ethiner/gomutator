package runner

import (
	"time"
)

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
// together in one process: 3 × T + 5 seconds. T (s.took) is the time of running all tests once with
// the same binary, no mutant active, and nothing else running. Nothing else runs during such a
// launch either (runMutants), so T needs no allowance for load. The baseline run that measures it has
// always passed before such a launch (pkgRun.run).
func togetherLimit(s *testSource) time.Duration {
	return 3*s.took + 5*time.Second
}
