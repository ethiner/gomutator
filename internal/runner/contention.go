package runner

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// behavior is what a run has found out about a test of a test source, or about all its tests run
// together, that does not do the same in every launch. It is the base of the warnings about such
// tests (contentionWarnings) and is not saved to the cache. The only verdicts that rest on launches
// that may have been disturbed (MutantResult.unchecked) are not saved either.
type behavior struct {
	// discarded counts how often the test failed, or waited until its limit, and then passed with
	// nothing else running: with a mutant active, in a recording, or with no mutant active.
	discarded int
	// unchecked means that some passes of the test while other tests were running were too
	// expensive to make again (evaluator.recheck).
	unchecked bool
	// stopped means that the last launch of the test with a mutant active was stopped at its limit,
	// so that it may have left something behind (evaluator.decide).
	stopped bool
}

// behavior returns the behavior of test (or of all tests together if test is empty).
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
// launch to launch: it did not pass at first, but then did with nothing else running, here or in the
// coverage measurement (coverage.Map.Retried).
func (s *testSource) isContended(t string) bool {
	return s.behavior(t).discarded > 0 || slices.Contains(s.cov.Retried, t)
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
		out = append(out, fmt.Sprintf("%s: tests that failed or waited until the time limit, but passed when run again with nothing else running: %s. These failures and timeouts were not counted. Such a test may use a fixed port or file, which another test may be using or may have left behind, or be sensitive to load",
			s.path, strings.Join(discarded, ", ")))
	}
	if len(unchecked) > 0 {
		out = append(out, fmt.Sprintf("%s: some of these tests may also have passed only because of other tests that were running, but running them again for the mutants that survived them would have taken too long: %s. Mutants that they detect may be reported as Survived. These results are not reused, so run again with --parallel 1 to settle them",
			s.path, strings.Join(unchecked, ", ")))
	}
	return out
}
