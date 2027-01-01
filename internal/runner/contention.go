package runner

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
)

// behavior is what a run has found out about a test of a test source, or about all its tests run
// together, that does not do the same in every launch. It is the base of the warnings about such
// tests (contentionWarnings). Only the names of tests whose passes still have to be checked are saved
// to the cache (cache.Entry.Unchecked).
type behavior struct {
	// discarded counts how often the test failed, or waited until its limit, and then passed with
	// nothing else running: with a mutant active, in a recording, or with no mutant active.
	discarded int
	// unchecked means that some passes of the test while other tests were running, or in a batch, were too
	// expensive to make again (evaluator.recheck). wasUnchecked means that this was so in the
	// previous run, for a mutant that is evaluated again for this reason (markUnchecked).
	unchecked, wasUnchecked bool
	// loner means that the test fails with others in one process even with no mutant active, although it passes
	// alone and with all tests of the test source. So it is never put into a batch (evaluator.explain).
	loner bool
	// stops is the value of runEnv.stops when evaluator.decide last ran the test.
	stops int64
}

// unclearBatch stands for the tests of a batch in testSource.behaviors if it is not known which one failed.
const unclearBatch = "several tests in one process"

// behavior returns the behavior of test (or of all tests together if test is empty). It must not be called while
// mutants are run in parallel.
func (s *testSource) behavior(test string) *behavior {
	b := s.behaviors[test]
	if b == nil {
		if s.behaviors == nil {
			s.behaviors = map[string]*behavior{}
		}
		b = &behavior{}
		s.behaviors[test] = b
	}
	return b
}

// isContended reports whether other tests may be the reason that the test t behaves differently from
// launch to launch: it did not pass at first, but then did with nothing else running, here, in the
// coverage measurement (coverage.Map.Retried), or in the previous run (wasUnchecked).
func (s *testSource) isContended(t string) bool {
	b := s.behaviors[t]
	return b != nil && (b.discarded > 0 || b.wasUnchecked) || slices.Contains(s.cov.Retried, t)
}

// isLoner reports whether the test t must not be put into a batch (behavior.loner).
func (s *testSource) isLoner(t string) bool {
	b := s.behaviors[t]
	return b != nil && b.loner
}

// markUnchecked notes that the passes of tests (in the form used in Tests) with the mutant r could
// not be checked in the previous run (cache.Entry.Unchecked). Without this, a test that happens not
// to fail in this run would not be known to be contended, and its passes would count.
func (r *MutantResult) markUnchecked(tests []string) {
	for _, u := range r.units {
		for _, t := range u.cands {
			if slices.Contains(tests, u.src.testName(r.PkgPath, t)) {
				u.src.behavior(t).wasUnchecked = true
			}
		}
	}
}

// contentionWarnings returns the warnings about the tests of s that did not do the same in every
// launch. The numbers in them differ from run to run, so they are added at the end of Run and not
// saved to the cache.
func (s *testSource) contentionWarnings() []string {
	var discarded, unchecked, out []string
	for _, t := range slices.Sorted(maps.Keys(s.behaviors)) {
		b, name := s.behaviors[t], cmp.Or(t, "all tests together")
		switch {
		case b.discarded == 1:
			discarded = append(discarded, name+" (1 time)")
		case b.discarded > 1:
			discarded = append(discarded, fmt.Sprintf("%s (%d times)", name, b.discarded))
		}
		if b.unchecked {
			unchecked = append(unchecked, name)
		}
	}
	if len(discarded) > 0 {
		out = append(out, itemized(s.path+": tests that failed or waited until the time limit, but passed when run again with nothing else running. These failures and timeouts were not counted."+
			" The cause may be other tests, which were running at the same time (a fixed port or file, load) or left something behind,"+
			" or the test itself may not do the same each time (iteration order of a map, time, random numbers)", discarded))
	}
	if len(unchecked) > 0 {
		out = append(out, itemized(s.path+": tests that may have passed only because of other tests that were running at the same time or before in the same process."+
			" Running them again for the mutants that survived them would have taken too long, so mutants that they detect may be reported as Survived."+
			" These results are not reused, so run again with --parallel 1 to settle them", unchecked))
	}
	return out
}
