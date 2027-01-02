package runner

import (
	"math"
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
// Both are times in the natural map order. Launches run in a fixed one, which takes longer if the test ranges over
// large maps, because the keys are sorted, so d and w are extended by that difference (sortTook).
//
// The times of the other tests of the same mutant are not included. The launch runs only t, so
// extending the limit by the times of other tests would only make the wait for mutants that never
// stop longer (until 2026-12-12, a single value decided from the longer of the sum over all tests
// of the mutant and the time of the baseline run was used for every launch).
func testLimit(s *testSource, t string, own bool) time.Duration {
	return 3*testTook(s, t, own) + 5*time.Second
}

// testTook returns how long the test t takes with no mutant active: max(d, w) of testLimit, and sortTook.
func testTook(s *testSource, t string, own bool) time.Duration {
	w := s.switchTook(t)
	if own && s.baselined {
		w = min(w, s.took)
	}
	return max(s.cov.LimitDuration(t), w) + s.sortTook(t)
}

// batchTook returns how long tests take one after the other with no mutant active (testTook).
func batchTook(s *testSource, tests []string, own bool) time.Duration {
	var sum time.Duration
	for _, t := range tests {
		sum += testTook(s, t, own)
	}
	return sum
}

// batchLimit returns the default limit of one launch that runs tests, several tests of the test source s, in a
// batch: 3 × the sum of their times + 5 seconds. The 5 seconds are for the launch and not for each test, so
// that a mutant that makes a test wait forever does not take much longer than with a single test. A batch that
// exceeds its limit settles nothing, so the limit is not saved to the cache.
func batchLimit(s *testSource, tests []string, own bool) time.Duration {
	return 3*batchTook(s, tests, own) + 5*time.Second
}

// togetherLimit returns the default limit of one launch that runs all tests of the test source s
// together in one process: 3 × T + 5 seconds. T (s.took) is the time of running all tests once with
// the same binary, no mutant active, and nothing else running. Nothing else runs during such a
// launch either (runMutants), so T needs no allowance for load. The baseline run that measures it has
// always passed before such a launch (pkgRun.run). If the tests took longer in one of the map orders of these
// launches (evaluator.allOrders), T is that time.
func togetherLimit(s *testSource) time.Duration {
	return 3*max(s.took, s.togetherTook) + 5*time.Second
}

// hitLimitFactor and minHitLimit decide the limit of hits of a launch (hitLimit).
const (
	hitLimitFactor = 100
	minHitLimit    = 10_000
)

// hitLimit returns how many times a launch may evaluate the site of the active mutant, if its tests
// evaluated it recorded times with no mutant active (testSource.recordedHits, testSource.batchHits). A
// launch that exceeds this and has also run for hitTime is taken to be in a loop that the mutation
// keeps from ending, so there is no need to wait for the time limit. It is 0, which means no limit,
// if recorded is 0: nothing is known then about how often the test evaluates the site.
//
// The recorded number can be too low by a factor of 2 (infections.hits), and a loop that waits for
// something can take more turns than while recording. The factor leaves room for both.
func hitLimit(recorded int64) int64 {
	switch {
	case recorded <= 0:
		return 0
	case recorded > math.MaxInt64/hitLimitFactor:
		return math.MaxInt64
	}
	return max(minHitLimit, recorded*hitLimitFactor)
}

// hitTime returns how long a launch must at least have run before its limit of hits applies (hitLimit). took
// is the time of its tests with no mutant active (testTook, batchTook), and limit the time limit of the
// launch.
//
// The number of hits alone does not tell an endless loop from one that the mutation only makes longer,
// such as a search that goes on to the end of a long slice, or a recursion that no longer stores its
// results. These can evaluate a site thousands of times as often as the original and still end within
// milliseconds, and then the tests decide. So a launch gets 3 times the time of the test, and at least
// 1/16 of the time limit (about 0.3 seconds of the default limit of a fast test). Because of the latter,
// such a loop also gets more time if --timeout is more than 48 times the time of the test.
//
// That is not always enough for a loop that ends, so the launch is made again with more time (hitFloor) before it
// counts. If the loop ends then, the launches of the other tests with that mutant get more time from the start
// (evaluation.slow).
//
// If this is not less than limit, the time limit comes first, and the launch needs no limit of hits.
func hitTime(took, limit time.Duration) time.Duration {
	return max(3*took, limit/16)
}
