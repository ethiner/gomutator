package runner

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// contention holds what a run has found out about the tests of a test source whose failures and
// timeouts did not happen again. It is the base of the warnings about them (contentionWarnings). It
// is not saved to the cache: verdicts do not rest on such launches.
type contention struct {
	// failures counts, for each test (empty for all tests together), the failures that did not
	// happen again with nothing else running: those of launches with a mutant active, recordings,
	// and alone checks.
	failures map[string]int
	// unchecked holds the tests whose passes were too expensive to make again
	// (evaluator.recheck).
	unchecked map[string]bool
	// stalls holds, for each test (empty for all tests together), the launches that stalled and
	// then passed when made again.
	mu     sync.Mutex
	stalls map[string][]launch
}

// contend remembers that test failed and then passed when run again with nothing else running.
func (c *contention) contend(test string) {
	if c.failures == nil {
		c.failures = map[string]int{}
	}
	c.failures[test]++
}

// recovered remembers that l stalled and that the same launch passed when made again. Launches that
// run at the same time may call it.
func (c *contention) recovered(l launch) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stalls == nil {
		c.stalls = map[string][]launch{}
	}
	c.stalls[l.test] = append(c.stalls[l.test], l)
}

// isContended reports whether other tests may be the reason that the test t behaves differently from
// launch to launch: it has failed and then passed when run again with nothing else running, here or
// in the coverage measurement (coverage.Map.Retried).
func (s *testSource) isContended(t string) bool {
	return s.failures[t] > 0 || slices.Contains(s.cov.Retried, t)
}

// contentionWarnings returns the warnings about the tests of s whose failures and timeouts did not
// happen again. The numbers in them differ from run to run, so they are added at the end of
// Run and not saved to the cache.
func (s *testSource) contentionWarnings() []string {
	times := func(n int) string {
		if n == 1 {
			return "1 time"
		}
		return fmt.Sprintf("%d times", n)
	}
	name := func(test string) string { return cmp.Or(test, "all tests together") }
	var out []string
	if len(s.failures) > 0 {
		var tests []string
		for _, t := range slices.Sorted(maps.Keys(s.failures)) {
			tests = append(tests, fmt.Sprintf("%s (%s)", name(t), times(s.failures[t])))
		}
		out = append(out, fmt.Sprintf("%s: tests that failed, but passed when run again with nothing else running: %s. These failures were not counted. Such a test may use a fixed port or file, which another test may be using or may have left behind, or be sensitive to load",
			s.path, strings.Join(tests, ", ")))
	}
	if len(s.unchecked) > 0 {
		out = append(out, fmt.Sprintf("%s: tests whose failures did not happen again may also have passed only because of other tests that were running, but running these again for the mutants that survived them would have taken too long: %s. Mutants that they detect may be reported as Survived (--parallel 1 avoids this)",
			s.path, strings.Join(slices.Sorted(maps.Keys(s.unchecked)), ", ")))
	}
	if len(s.stalls) > 0 {
		var tests []string
		for _, t := range slices.Sorted(maps.Keys(s.stalls)) {
			ls := s.stalls[t]
			longest := slices.MaxFunc(ls, func(a, b launch) int { return int(a.cpu - b.cpu) })
			tests = append(tests, fmt.Sprintf("%s (%s, limit %v, CPU time at most %v)", name(t), times(len(ls)), longest.limit.Round(time.Millisecond), longest.cpu.Round(time.Millisecond)))
		}
		out = append(out, fmt.Sprintf("%s: test runs that reached the time limit while hardly using the CPU, but finished when run again: %s. They were not counted as Timeout. Something outside the mutated code held them up, such as another test or a busy machine",
			s.path, strings.Join(tests, ", ")))
	}
	return out
}
