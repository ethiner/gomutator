package runner

// This file runs the mutants of a batch with the tests of one test source and settles their
// verdicts.
//
// Test binaries that run at the same time can disturb each other: tests that use the same fixed
// port or file fail, wait for each other, or pass because they reach the server that another one
// has started, and tests that depend on timing fail under load. A launch that is killed at its limit
// can also leave something behind, such as a socket file, that makes the next launch of the test
// fail, even if launches never overlap. None of this has anything to do with the mutation. So a
// failure only makes a mutant a suspect, at any parallelism. The verdict comes from another launch
// that has the machine to itself, as far as this run is concerned (a quiet launch).

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
)

// confirmRuns is how many times a test that failed must pass with nothing else running before the
// failure is discarded. A mutant that makes a test fail with the probability p is then detected with
// the probability p × (1 − (1 − p)³) instead of p × p.
const confirmRuns = 3

// recheckFloor and recheckShare limit the time spent on running contended tests again for the
// mutants that survived them (evaluator.recheck): recheckFloor plus 1/recheckShare of the time that
// the batch has taken so far.
const (
	recheckFloor = 10 * time.Second
	recheckShare = 10
)

// evaluator evaluates a batch of mutants with the tests of the test source s (runMutants).
type evaluator struct {
	tc       toolchain
	s        *testSource
	own      bool          // s is the test source of the package of the mutants
	timeout  time.Duration // --timeout (0 means the default limit of each launch)
	launches atomic.Int64
}

// evaluation is the state of evaluating one mutant.
type evaluation struct {
	r *MutantResult // Status is Survived until the verdict is settled
	u *runUnit
	// passes holds the launches that passed, of the first tests of u.pick.
	passes []testPass
	// suspect means that the next test of u.pick failed, which has to be confirmed.
	suspect bool
	// stall is the launch of the next test that stalled, or nil (evaluator.launch).
	stall *launch
	// counted means that the mutant was recorded as finished (Progress.mutantDone).
	counted bool
}

// testPass is a launch of a single test that passed. quiet means that nothing else was running.
type testPass struct {
	took  time.Duration
	quiet bool
}

// done reports whether no test of u.pick is left to run alone: the verdict is settled, or all of
// them passed.
func (e *evaluation) done() bool { return e.r.Status != Survived || len(e.passes) == len(e.u.pick) }

// launch is one launch of the test binary with a mutant active.
type launch struct {
	launchResult
	test       string // the test that was run alone, or empty if all tests were run together
	limit, def time.Duration
	// again means that the launch does not count and must be made again because it stalled.
	again bool
}

// stalled reports whether the launch reached its limit almost without using the CPU. A mutation that
// makes the code wait forever does that, but so does anything that holds up the process from
// outside, such as a lock held by another test or a machine that stands still for a moment. (A
// mutation that loops forever uses the CPU.)
func (l *launch) stalled() bool { return l.status == Timeout && l.cpu < l.limit/2 }

// runMutants runs the elements of results whose indexes are in toRun with the binary of the test
// source s, fills in Status and KilledBy (and together, for Killed), and returns the number of test
// binary launches with a mutant active. The unit of results[i] for s must have been decided
// beforehand (by selectTests, with plan deciding the tests to run). own means that s is the test
// source of the package of the mutants being evaluated. timeout is --timeout (0 means the default
// limit for each launch).
//
// For each mutant, the tests in pick are run alone, one at a time (-test.run=^(TestX)$), in the
// order of pick (shortest measured time first), and the first failure or timeout is the verdict.
// The default limit of a launch is decided from the time of its test (testLimit). This happens in
// rounds:
//
//  1. Up to parallel mutants run at once, each until its tests have passed, one has timed out, or
//     one has failed.
//  2. Each failure is then confirmed with nothing else running (confirm). If it does not happen
//     again, the rest of the tests of the mutant go into the next round.
//
// A launch that stalled (launch.stalled) is made again in the next round, and only a second timeout
// counts.
//
// The mutants that survived these rounds are then run again, with nothing else running (again):
//
//   - With the tests that are known by now to be affected by other tests, if other tests were
//     running when they passed (recheck).
//   - If the unit is together, with all tests of the test source in one process with
//     -test.failfast (the default limit is togetherLimit). Such a launch contains every test and
//     would collide with any other.
//
// A mutant that gets through everything gets the Status Survived, and its KilledBy stays empty. On
// a timeout, the limit and the default limit of that launch are stored in limit and defaultLimit
// (Entry.Limit and DefaultLimit in the cache).
//
// The size of the batch and each finished mutant are recorded in pg (only for display; nothing is
// recorded if it is nil).
func runMutants(ctx context.Context, tc toolchain, s *testSource, results []MutantResult, toRun []int, parallel int, own bool, timeout time.Duration, pg *Progress) (int, error) {
	pg.batchStart(len(toRun))
	start := time.Now()
	v := &evaluator{tc: tc, s: s, own: own, timeout: timeout}
	all := make([]*evaluation, len(toRun))
	for j, i := range toRun {
		r := &results[i]
		r.Status, r.KilledBy = Survived, ""
		all[j] = &evaluation{r: r, u: r.unit(s)}
	}
	finished := func(e *evaluation) {
		if !e.counted {
			e.counted = true
			pg.mutantDone()
		}
	}
	// settled records e as finished unless there are tests left to run for it. (The few launches
	// that recheck makes are not worth waiting for here.)
	settled := func(e *evaluation) {
		if e.done() && (e.r.Status != Survived || !e.u.together) {
			finished(e)
		}
	}
	for todo := all; len(todo) > 0; {
		quiet := isQuiet(parallel, len(todo))
		err := forEach(parallel, len(todo), func(j int) error {
			err := v.advance(ctx, todo[j], quiet)
			settled(todo[j])
			return err
		})
		if err != nil {
			return 0, err
		}
		var next []*evaluation
		for _, e := range todo {
			if e.suspect {
				e.suspect = false
				t := e.u.pick[len(e.passes)]
				if err := v.confirm(ctx, e, t); err != nil {
					return 0, err
				}
				if e.r.Status == Survived {
					e.passes = append(e.passes, testPass{quiet: true})
				}
				settled(e)
			}
			if !e.done() {
				next = append(next, e)
			}
		}
		todo = next
	}
	if err := v.recheck(ctx, all, recheckFloor+time.Since(start)/recheckShare); err != nil {
		return 0, err
	}
	for _, e := range all {
		if e.r.Status == Survived && e.u.together {
			if err := v.again(ctx, e, ""); err != nil {
				return 0, err
			}
		}
		finished(e)
	}
	return int(v.launches.Load()), nil
}

// advance runs the tests of e that are left, one at a time, until the verdict is settled, all of
// them have passed, or something has to wait for the end of the round: a test that failed
// (e.suspect), or one whose launch has to be made again. quiet means that nothing else is running.
func (v *evaluator) advance(ctx context.Context, e *evaluation, quiet bool) error {
	for !e.done() {
		l, err := v.launch(ctx, e, e.u.pick[len(e.passes)])
		switch {
		case err != nil:
			return err
		case l.again:
			return nil
		case l.status == Survived:
			e.passes = append(e.passes, testPass{took: l.took, quiet: quiet})
		case l.status == Killed:
			e.suspect = true
			return nil
		default:
			e.settle(v.s, l)
		}
	}
	return nil
}

// confirm settles the verdict of e, for which test has failed (or all tests together if test is
// empty), by running it again with nothing else running. If it passes confirmRuns times, the failure
// is discarded, the verdict stays open, and the test is remembered as contended.
func (v *evaluator) confirm(ctx context.Context, e *evaluation, test string) error {
	for range confirmRuns {
		l, err := v.quietly(ctx, e, test)
		if err != nil {
			return err
		}
		if l.status != Survived {
			e.settle(v.s, l)
			return nil
		}
	}
	v.s.contend(test)
	return nil
}

// again runs test (or all tests together if test is empty) for e with nothing else running, and
// settles the verdict of e unless it passes. A failure is confirmed like any other.
func (v *evaluator) again(ctx context.Context, e *evaluation, test string) error {
	l, err := v.quietly(ctx, e, test)
	if err != nil {
		return err
	}
	if l.status == Killed {
		return v.confirm(ctx, e, test)
	}
	e.settle(v.s, l)
	return nil
}

// recheck runs, for the mutants that survived, the contended tests again that passed while other
// tests were running (again). A test that fails only because of other tests may also pass only
// because of them (for example, if it connects to the server that another one has started on the
// same port).
//
// This runs one test binary at a time, so it stops being worth it for slow tests that cover many
// mutants. The tests are taken from the shortest to the longest total time of these passes, as long
// as the total fits into budget. For the rest, a warning says that mutants may have been missed
// (testSource.unchecked).
func (v *evaluator) recheck(ctx context.Context, all []*evaluation, budget time.Duration) error {
	passed := map[string][]*evaluation{}
	cost := map[string]time.Duration{}
	for _, e := range all {
		if e.r.Status != Survived {
			continue
		}
		for i, p := range e.passes {
			if t := e.u.pick[i]; !p.quiet && v.s.isContended(t) {
				passed[t] = append(passed[t], e)
				cost[t] += p.took
			}
		}
	}
	tests := slices.SortedFunc(maps.Keys(passed), func(a, b string) int {
		return cmp.Or(cmp.Compare(cost[a], cost[b]), cmp.Compare(a, b))
	})
	for _, t := range tests {
		if budget -= cost[t]; budget < 0 {
			if v.s.unchecked == nil {
				v.s.unchecked = map[string]bool{}
			}
			v.s.unchecked[t] = true
			continue
		}
		for _, e := range passed[t] {
			if e.r.Status != Survived {
				continue // settled by another test
			}
			if err := v.again(ctx, e, t); err != nil {
				return err
			}
		}
	}
	return nil
}

// quietly is launch for when nothing else is running. It makes a launch that stalled again at once.
func (v *evaluator) quietly(ctx context.Context, e *evaluation, test string) (launch, error) {
	l, err := v.launch(ctx, e, test)
	if err == nil && l.again {
		l, err = v.launch(ctx, e, test)
	}
	return l, err
}

// launch runs the test binary once with the mutant of e active, with only the test test, or with
// all tests together if test is empty. If the launch is the first one with these tests to stall, it
// has to be made again. If that one passes, the stall is remembered for a warning.
func (v *evaluator) launch(ctx context.Context, e *evaluation, test string) (launch, error) {
	v.launches.Add(1)
	args, def := []string{"-test.failfast"}, togetherLimit(v.s)
	if test != "" {
		args, def = []string{"-test.run=" + coverage.RunPattern([]string{test})}, testLimit(v.s, test, v.own)
	}
	l := launch{test: test, limit: cmp.Or(v.timeout, def), def: def}
	var err error
	if l.launchResult, err = v.tc.runMutant(ctx, v.s.bin, v.s.dir, e.r.Mutant, args, l.limit); err != nil {
		return launch{}, err
	}
	switch {
	case l.stalled() && e.stall == nil:
		l.again = true
		e.stall = &l
	case l.status == Survived && e.stall != nil:
		v.s.recovered(*e.stall)
		e.stall = nil
	}
	return l, nil
}

// settle makes the result of l, a launch with the test source s, the verdict of e.
func (e *evaluation) settle(s *testSource, l launch) {
	r := e.r
	r.Status = l.status
	switch l.status {
	case Timeout:
		r.limit, r.defaultLimit, r.took, r.cpu = l.limit, l.def, l.took, l.cpu
	case Killed:
		r.together = l.test == ""
		// If the test was run alone, it is this one that failed (the "--- FAIL:" line in the output
		// is not used, because it can have a different name if the output of a child process started
		// by the test is mixed in).
		if name := cmp.Or(l.test, l.failed); name != "" {
			r.KilledBy = s.testName(r.PkgPath, name)
		}
	}
}

// isQuiet reports whether a round that runs n things, at most parallel at once, runs only one at a
// time.
func isQuiet(parallel, n int) bool { return min(parallel, n) <= 1 }

// forEach calls f with 0 to n-1, at most parallel of them at once, waits for all of them, and
// returns their errors.
func forEach(parallel, n int, f func(i int) error) error {
	errs := make([]error, n)
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i := range n {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			errs[i] = f(i)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}
