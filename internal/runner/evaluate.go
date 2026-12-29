package runner

// This file runs the mutants of a batch with the tests of one test source and settles their
// verdicts.
//
// Test binaries that run at the same time can disturb each other: tests that use the same fixed port
// or file fail, wait for each other, or pass because they reach the server that another one has
// started, and tests that depend on timing fail under load. A launch that was stopped at its limit
// can also leave something behind that makes a later launch fail, of the same test or of another one,
// even if launches never overlap. None of this has anything to do with the mutation. So a launch that
// fails, or that waits until its limit, only makes a mutant a suspect, at any parallelism. The
// verdict comes from launches that have the machine to themselves, as far as this run is concerned
// (quiet launches). The rules are all in decide.

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
)

// confirmRuns is how many times a test that did not pass must then pass with nothing else running
// before what happened is discarded. A mutant that makes a test fail with the probability p is then
// detected with the probability p × (1 − (1 − p)³) instead of p × p.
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
	env      *runEnv
	s        *testSource
	own      bool // s is the test source of the package of the mutants
	launches atomic.Int64
}

// evaluation is the state of evaluating one mutant.
type evaluation struct {
	r *MutantResult // Status is Pending until a test detects the mutant (settle)
	u *runUnit
	// passes holds the launches that passed, of the first tests of u.pick.
	passes []testPass
	// odd is what the launch of the next test of u.pick did instead of passing, if that does not
	// settle the verdict by itself (decide). It is Survived if there was no such launch.
	odd Status
	// oddTook is how long that launch took.
	oddTook time.Duration
	// started is false while the mutant waits for its turn. If the time is up by then, it is never
	// evaluated (Config.TimeBudget).
	started bool
	// counted means that the mutant was recorded as finished (Progress.mutantDone).
	counted bool
}

// testPass is a launch of a single test that passed. quiet means that nothing else was running.
type testPass struct {
	took  time.Duration
	quiet bool
}

// done reports whether no test of u.pick is left to run alone: the mutant was detected, or all of
// them passed.
func (e *evaluation) done() bool { return e.r.Status.detected() || len(e.passes) == len(e.u.pick) }

// next returns the first test of u.pick that has not passed yet.
func (e *evaluation) next() string { return e.u.pick[len(e.passes)] }

// launch is one launch of the test binary with a mutant active.
type launch struct {
	launchResult
	test       string // the test that was run alone, or empty if all tests were run together
	limit, def time.Duration
}

// loops reports whether the launch was in a loop that the mutation keeps from ending: it evaluated the
// mutation site too often for too long (hitLimit, hitTime), or it used the CPU until it was stopped at
// its time limit. If it hardly used the CPU, it waited for something. A mutation that makes the code
// wait forever does that, but so does anything that holds up the process from outside, such as a server
// that another test has started on the same port, or a machine that stands still for a moment.
func (l *launch) loops() bool {
	return l.status == Timeout && (l.hitLimit || l.cpu >= l.limit/2)
}

// runMutants runs the elements of results whose indexes are in toRun with the binary of the test
// source s, fills in Status and KilledBy (and together, for Killed) of those that the tests detect,
// and returns the number of test binary launches with a mutant active. The unit of results[i] for s must have been decided
// beforehand (by selectTests, with plan deciding the tests to run). own means that s is the test
// source of the package of the mutants being evaluated.
//
// For each mutant, the tests in pick are run alone, one at a time (-test.run=^(TestX)$), in the
// order of pick (shortest measured time first), and the first failure or timeout is the verdict.
// The default limit of a launch is decided from the time of its test (testLimit), and how often it may
// evaluate the mutation site from the recordings of the test (hitLimit, hitTime). This happens in rounds:
//
//  1. Up to Config.Parallel mutants run at once, each until its tests have passed or one has not.
//  2. Each test that did not pass is then run again with nothing else running (decide), unless it
//     looped until its limit, which counts by itself (launch.loops). If it does not detect the
//     mutant after all, the rest of the tests of the mutant go into the next round.
//
// The mutants that no test detected in these rounds are then run again, with nothing else running
// (decide):
//
//   - With the tests that are known by now to be affected by other tests, if other tests were
//     running when they passed (recheck).
//   - If the unit is together, with all tests of the test source in one process with
//     -test.failfast (the default limit is togetherLimit). Such a launch contains every test and
//     would collide with any other.
//
// A mutant that gets through everything stays Pending, and its KilledBy stays empty: other test
// sources may still detect it, so only the caller knows when it is Survived (pkgRun.run). On a
// timeout, the limit and the default limit of that launch are stored in limit and defaultLimit, and
// whether it exceeded the limit of hits in hitLimit (Entry.Limit, DefaultLimit, and HitLimit in the
// cache). The tests that passed alone with nothing else running are added to quiet.
//
// With Config.TimeBudget, mutants are started in the order of toRun as long as there is time. All that are
// started are evaluated to the end. Those of a round may still need launches with nothing else running after
// it, which take much longer than the round itself if there are many. So this time is set aside, and once
// there is no more than that left, the round ends without starting others. If there is time left after these
// launches, the next round goes on. The mutants not started in the end become Pending as OutOfTime.
//
// The size of the batch and each finished mutant are recorded in Config.Progress (only for display).
func (env *runEnv) runMutants(ctx context.Context, s *testSource, results []MutantResult, toRun []int, own bool) (int, error) {
	parallel, pg := env.cfg.Parallel, env.cfg.Progress
	pg.batchStart(len(toRun))
	start := time.Now()
	v := &evaluator{env: env, s: s, own: own}
	all := make([]*evaluation, len(toRun))
	for j, i := range toRun {
		r := &results[i]
		r.Status, r.KilledBy = Pending, ""
		all[j] = &evaluation{r: r, u: r.unit(s), odd: Survived}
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
		if e.done() && (e.r.Status.detected() || !e.u.together) {
			finished(e)
		}
	}
	// allTogether runs all tests together for the mutants that have survived all others.
	allTogether := func() error {
		for _, e := range all {
			if !e.started || !e.done() || e.r.Status.detected() || !e.u.together || e.u.ranAll {
				continue
			}
			e.u.ranAll = true
			if err := v.decide(ctx, e, "", Survived); err != nil {
				return err
			}
			finished(e)
		}
		return nil
	}
	for {
		todo := slices.DeleteFunc(slices.Clone(all), func(e *evaluation) bool {
			if e.started {
				return e.done()
			}
			return env.budget.spent()
		})
		if len(todo) == 0 {
			break
		}
		quiet := isQuiet(parallel, len(todo))
		var owed atomic.Int64 // time that the mutants of this round still need after it (evaluator.owes)
		err := forEach(parallel, len(todo), func(j int) error {
			e := todo[j]
			if !e.started && !env.budget.allows(time.Duration(owed.Load())) {
				return nil
			}
			e.started = true
			err := v.advance(ctx, e, quiet)
			owed.Add(int64(v.owes(e)))
			settled(e)
			return err
		})
		if err != nil {
			return 0, err
		}
		// Launches that waited come first. They are stopped again now, and each time, the next failure
		// of every other test no longer counts, which costs another launch (decide).
		for _, odd := range []Status{Timeout, Killed} {
			for _, e := range todo {
				if e.odd != odd {
					continue
				}
				if err := v.decide(ctx, e, e.next(), odd); err != nil {
					return 0, err
				}
				if !e.r.Status.detected() {
					e.passes, e.odd = append(e.passes, testPass{quiet: true}), Survived
				}
				settled(e)
			}
		}
		if env.budget.limited() {
			// Do this before other mutants are started, so that they do not use up the time for it.
			if err := allTogether(); err != nil {
				return 0, err
			}
		}
	}
	if err := v.recheck(ctx, all, cmp.Or(env.cfg.recheckFloor, recheckFloor)+time.Since(start)/recheckShare); err != nil {
		return 0, err
	}
	if err := allTogether(); err != nil {
		return 0, err
	}
	for _, e := range all {
		if !e.started {
			e.r.outOfTime()
			continue
		}
		if !e.r.Status.detected() {
			for i, p := range e.passes {
				if p.quiet {
					e.r.quiet = append(e.r.quiet, s.testName(e.r.PkgPath, e.u.pick[i]))
				}
			}
		}
		finished(e)
	}
	return int(v.launches.Load()), nil
}

// advance runs the tests of e that are left, one at a time, until the verdict is settled, all of
// them have passed, or one did something that has to be looked at again with nothing else running
// (e.odd). quiet means that nothing else is running now.
func (v *evaluator) advance(ctx context.Context, e *evaluation, quiet bool) error {
	for !e.done() {
		l, err := v.launch(ctx, e, e.next())
		switch {
		case err != nil:
			return err
		case l.status == Survived:
			e.passes = append(e.passes, testPass{took: l.took, quiet: quiet})
		case l.loops():
			e.settle(v.s, l)
		default:
			e.odd, e.oddTook = l.status, l.took
			return nil
		}
	}
	return nil
}

// owes returns about how long the launches take that e needs with nothing else running after advance
// (decide): the one that confirms what the last one did, or the one of all tests together.
func (v *evaluator) owes(e *evaluation) time.Duration {
	switch {
	case e.odd != Survived:
		return e.oddTook
	case e.done() && !e.r.Status.detected() && e.u.together:
		return v.s.took
	}
	return 0
}

// decide runs test for e (or all tests together if test is empty), with nothing else running, until
// it is clear whether it detects the mutant, and settles the verdict of e if it does. odd is what an
// earlier launch did instead of passing (evaluation.odd), or Survived if there was none.
//
//   - A launch that loops until one of its limits (launch.loops) detects the mutant.
//   - A launch that fails, or that waits until its limit, detects the mutant if an earlier launch has
//     done the same.
//   - However, a failure does not count if any launch has been stopped since the last time that
//     decide ran the test. That launch could not clean up, and what it left behind may be the reason,
//     even if it ran another test, or one of another package. One such failure is assumed to be
//     enough: the test that failed is expected to have cleaned up.
//   - Otherwise, the test does not detect the mutant once it has passed: confirmRuns times since the
//     last launch that did not pass, or once if there was none. If there was one, the test is
//     remembered as contended.
func (v *evaluator) decide(ctx context.Context, e *evaluation, test string, odd Status) error {
	b := v.s.behavior(test)
	seen := map[Status]bool{odd: true}
	suspect := odd != Survived
	for passes := 0; passes == 0 || suspect && passes < confirmRuns; {
		stops := v.env.stops.Load()
		l, err := v.launch(ctx, e, test)
		if err != nil {
			return err
		}
		littered := b.stops != stops
		b.stops = stops
		switch {
		case l.status == Survived:
			passes++
			continue
		case l.status == Killed && littered:
		case seen[l.status], l.loops():
			e.settle(v.s, l)
			return nil
		default:
			seen[l.status] = true
		}
		suspect, passes = true, 0
	}
	if suspect {
		b.discarded++
	}
	return nil
}

// recheck runs, for the mutants that survived, the contended tests again that passed while other
// tests were running (decide). A test that fails or waits only because of other tests may also pass
// only because of them (for example, if it connects to the server that another one has started on
// the same port).
//
// This runs one test binary at a time, so it stops being worth it for slow tests that cover many
// mutants. The tests are taken from the shortest to the longest total time of these passes, as long
// as the total fits into budget. For the rest, a warning says that mutants may have been missed
// (behavior.unchecked), and the results of these mutants name the tests (MutantResult.unchecked), so
// that the next run does not reuse them but checks these tests.
func (v *evaluator) recheck(ctx context.Context, all []*evaluation, budget time.Duration) error {
	type loudPass struct {
		e *evaluation
		p *testPass
	}
	for {
		// This is worked out again for each test, because running the one before may have settled
		// some of the mutants.
		passes, cost := map[string][]loudPass{}, map[string]time.Duration{}
		for _, e := range all {
			for i, t := range e.u.pick[:len(e.passes)] {
				if p := &e.passes[i]; !e.r.Status.detected() && !p.quiet && v.s.isContended(t) {
					passes[t] = append(passes[t], loudPass{e, p})
					cost[t] += p.took
				}
			}
		}
		if len(passes) == 0 {
			return nil
		}
		test := slices.MinFunc(slices.Collect(maps.Keys(passes)), func(a, b string) int {
			return cmp.Or(cmp.Compare(cost[a], cost[b]), cmp.Compare(a, b))
		})
		if budget -= cost[test]; budget < 0 {
			for _, t := range slices.Sorted(maps.Keys(passes)) {
				v.s.behavior(t).unchecked = true
				for _, p := range passes[t] {
					p.e.r.unchecked = append(p.e.r.unchecked, v.s.testName(p.e.r.PkgPath, t))
				}
			}
			return nil
		}
		for _, p := range passes[test] {
			if err := v.decide(ctx, p.e, test, Survived); err != nil {
				return err
			}
			p.p.quiet = true
		}
	}
}

// launch runs the test binary once with the mutant of e active, with only the test test, or with
// all tests together if test is empty.
func (v *evaluator) launch(ctx context.Context, e *evaluation, test string) (launch, error) {
	v.launches.Add(1)
	// Only runs of a single test are recorded, so the number of hits of all tests together is not
	// known, and such a launch only has a time limit.
	run := mutantRun{bin: v.s.bin, pkgDir: v.s.dir, mutant: e.r.Mutant, args: []string{"-test.failfast"}}
	def := togetherLimit(v.s)
	if test != "" {
		run.args, def = []string{"-test.run=" + coverage.RunPattern([]string{test})}, testLimit(v.s, test, v.own)
	}
	run.timeout = cmp.Or(v.env.cfg.Timeout, def)
	if test != "" {
		if t := hitTime(testTook(v.s, test, v.own), run.timeout); t < run.timeout {
			run.hitLimit, run.hitTime = hitLimit(v.s.recordedHits(test, e.r.Mutant)), t
		}
	}
	l := launch{test: test, limit: run.timeout, def: def}
	var err error
	l.launchResult, err = v.env.tc.runMutant(ctx, run)
	if l.status == Timeout {
		v.env.stops.Add(1)
	}
	return l, err
}

// settle makes the result of l, a launch with the test source s, the verdict of e.
func (e *evaluation) settle(s *testSource, l launch) {
	r := e.r
	r.Status = l.status
	switch l.status {
	case Timeout:
		r.limit, r.defaultLimit, r.took, r.cpu, r.HitLimit = l.limit, l.def, l.took, l.cpu, l.hitLimit
	case Killed:
		if l.test == "" {
			r.together = together(r.units)
		}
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

// forEach calls f with 0 to n-1, at most parallel of them at once, and waits for them. After an
// error, it does not start any more of them. It returns the first error.
func forEach(parallel, n int, f func(i int) error) error {
	var failed atomic.Pointer[error]
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i := range n {
		sem <- struct{}{}
		if failed.Load() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-sem }()
			if err := f(i); err != nil {
				failed.CompareAndSwap(nil, &err)
			}
		})
	}
	wg.Wait()
	if err := failed.Load(); err != nil {
		return *err
	}
	return nil
}
