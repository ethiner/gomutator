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
//
// To start fewer processes, several tests of a mutant are first run together in one (a batch; nextBatch),
// unless Config.IsolateTests is set. A batch is only a shortcut for the tests that pass:
//
//   - If it passes, so has each of its tests. But these passes are never quiet, even if nothing else was
//     running, because the tests that ran before in the same process may be the reason for them.
//   - If it fails, that makes the mutant a suspect, like any other launch that fails, and the test that
//     failed is run again alone. Only launches of a single test (or of all tests together, for a test that
//     fails alone) settle a verdict. So Killed, Timeout, and the limits in the cache mean the same with and
//     without batches.
//   - If it does not tell which test failed, or was stopped at one of its limits, the tests that are left are
//     run one at a time.
//
// If none of the tests detects the mutant alone, explain finds out why the batch did not pass.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
)

// confirmRuns is how many times a test that did not pass must then pass with nothing else running
// before what happened is discarded. A mutant that makes a test fail with the probability p is then
// detected with the probability p × (1 − (1 − p)³) instead of p × p.
const confirmRuns = 3

// maxBatchAlarms is how many batches of a mutant may fail because of tests that then pass alone, before the
// rest of its tests are run one at a time.
const maxBatchAlarms = 2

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
	// passes says for each test of u.pick whether it has passed, and how.
	passes []testPass
	// odd is the last launch, if it did not pass and that does not settle the verdict by itself (confirm).
	odd *oddLaunch
	// alone means that the tests are run one at a time, because batches have not worked out. alarms counts the
	// batches that failed because of a test that then passed alone (maxBatchAlarms).
	alone  bool
	alarms int
	// unclear holds the tests of the batch that was stopped at a limit, or that failed without telling which
	// test it was. The tests are then run one at a time, so there is at most one such batch.
	unclear []string
	// started is false while the mutant waits for its turn. If the time is up by then, it is never
	// evaluated (Config.TimeBudget).
	started bool
	// counted means that the mutant was recorded as finished (Progress.mutantDone).
	counted bool
}

// testPass says whether a test has passed. quiet means that it did so alone in its process, with nothing else
// running. took is the time that it takes.
type testPass struct {
	passed, quiet bool
	took          time.Duration
}

// oddLaunch is a launch that did something else than pass.
type oddLaunch struct {
	status Status        // Killed or Timeout
	test   string        // the test to run again
	batch  []string      // the tests of the launch, or nil if it ran only test
	took   time.Duration // about how long it takes to run test again
}

// done reports whether no test of u.pick is left to run: the mutant was detected, or all of them
// passed.
func (e *evaluation) done() bool {
	return e.r.Status.detected() || !slices.ContainsFunc(e.passes, func(p testPass) bool { return !p.passed })
}

// pass notes that test has passed.
func (e *evaluation) pass(test string, took time.Duration, quiet bool) {
	e.passes[slices.Index(e.u.pick, test)] = testPass{passed: true, quiet: quiet, took: took}
}

// launch is one launch of the test binary with a mutant active.
type launch struct {
	launchResult
	test       string // the test that was run alone, or empty if several or all tests were run together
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
// source s, fills in Status, KilledBy and KilledBySub (and together, for Killed) of those that the
// tests detect, and returns the number of test binary launches with a mutant active. The unit of results[i]
// for s must have been decided beforehand (by selectTests, with plan deciding the tests to run). own means
// that s is the test source of the package of the mutants being evaluated.
//
// For each mutant, the tests in pick are run in a few batches (-test.run=^(TestX|TestY)$ and
// -test.failfast; nextBatch), or one at a time with Config.IsolateTests, in the order of pick (shortest
// measured time first). The first test that fails or times out alone is the verdict. The default limit of a
// launch is decided from the times of its tests (testLimit, batchLimit), and how often it may evaluate the
// mutation site from their recordings (hitLimit, hitTime). This happens in rounds:
//
//  1. Up to Config.Parallel mutants run at once, each until its tests have passed or one has not.
//  2. Each test that did not pass is then run again alone with nothing else running (confirm), unless it was
//     alone and looped until its limit, which counts by itself (launch.loops). If it does not detect the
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
		r.Status, r.KilledBy, r.KilledBySub = Pending, "", ""
		u := r.unit(s)
		all[j] = &evaluation{r: r, u: u, passes: make([]testPass, len(u.pick)), alone: env.cfg.IsolateTests}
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
			if _, err := v.decide(ctx, e, "", nil); err != nil {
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
		for _, status := range []Status{Timeout, Killed} {
			for _, e := range todo {
				if e.odd == nil || e.odd.status != status {
					continue
				}
				if err := v.confirm(ctx, e); err != nil {
					return 0, err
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
			if e.unclear != nil {
				if err := v.explain(ctx, e, e.unclear, ""); err != nil {
					return 0, err
				}
			}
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

// advance runs the tests of e that are left until the verdict is settled, all of them have passed, or one
// did something that has to be looked at again with nothing else running (e.odd). quiet means that nothing
// else is running now.
func (v *evaluator) advance(ctx context.Context, e *evaluation, quiet bool) error {
	for !e.done() {
		tests := v.nextBatch(e)
		l, err := v.launch(ctx, e, tests...)
		switch batched := len(tests) > 1; {
		case err != nil:
			return err
		case l.status == Survived && !batched:
			e.pass(tests[0], l.took, quiet)
		case l.status == Survived:
			// Never quiet, even if nothing else is running (see the top of this file). The launch does not tell
			// how long each test took.
			for _, t := range tests {
				e.pass(t, testTook(v.s, t, v.own), false)
			}
		case batched && l.status == Killed && slices.Contains(tests, l.failed):
			// Which of the others have run is not known (tests can be parallel), so none of them has passed yet.
			e.odd = &oddLaunch{status: Killed, test: l.failed, batch: tests, took: testTook(v.s, l.failed, v.own)}
			return nil
		case batched:
			e.alone, e.unclear = true, tests
		case l.loops():
			e.settle(v.s, l)
		default:
			e.odd = &oddLaunch{status: l.status, test: tests[0], took: l.took}
			return nil
		}
	}
	return nil
}

// batchTime is the total time of the tests (testTook) up to which they go into the first batch of a mutant. It is
// multiplied by batchGrowth for each batch after that, so that a slow test does not hold up all the others.
//
// The first batch is small because a mutation often makes a fast test fail, but another one that comes before it
// in the source wait forever, which costs a whole time limit. With a second instead of 100ms,
// github.com/gin-gonic/gin took 1.3 times as long.
const (
	batchTime   = 100 * time.Millisecond
	batchGrowth = 10
)

// maxRunPattern is the maximum length of the value passed to -test.run for a batch, for the same reason as
// maxCoverPkg.
const maxRunPattern = 16 << 10

// nextBatch returns the tests of e to run next in one process.
//
// Within a process, the tests run in the order of the source, and not in that of u.pick. So that a slow test
// does not run before the fast ones that may detect the mutant, there are several batches: first the tests that
// take up to batchTime together, then those that take up to batchGrowth times as long together with the ones
// before, and so on. A batch also ends where the pattern would get longer than maxRunPattern.
//
// Tests that do not get along with others in one process are run alone (behavior.loner). So are contended ones.
// If they fail because of a test in another process, that would otherwise hold up all tests of the batch, and if
// nothing else is running, their passes count only when they are alone (recheck).
func (v *evaluator) nextBatch(e *evaluation) []string {
	pick := e.u.pick
	from := slices.IndexFunc(e.passes, func(p testPass) bool { return !p.passed })
	alone := func(t string) bool { return v.s.isLoner(t) || v.s.isContended(t) }
	if e.alone || alone(pick[from]) {
		return pick[from : from+1 : from+1]
	}
	// The tests that have passed count too, so what has passed does not change which tests belong together.
	limit, total := batchTime, time.Duration(0)
	for _, t := range pick[:from+1] {
		total += testTook(v.s, t, v.own)
	}
	for limit < total {
		limit *= batchGrowth
	}
	batch, length := []string{pick[from]}, len(coverage.RunPattern(pick[from:from+1]))
	for i, t := range pick[from+1:] {
		if total += testTook(v.s, t, v.own); total > limit {
			break
		}
		if e.passes[from+1+i].passed || alone(t) {
			continue
		}
		if length += len("|") + len(t); length > maxRunPattern {
			break
		}
		batch = append(batch, t)
	}
	return batch
}

// owes returns about how long the launches take that e needs with nothing else running after advance
// (decide): the one that confirms what the last one did, or the one of all tests together.
func (v *evaluator) owes(e *evaluation) time.Duration {
	switch {
	case e.odd != nil:
		return e.odd.took
	case e.done() && !e.r.Status.detected() && e.u.together:
		return v.s.took
	}
	return 0
}

// confirm decides whether the test of e.odd detects the mutant, by running it alone with nothing else running.
// If it does not, the test has passed. If it was in a batch, the reason why the batch failed is then something
// else (explain).
func (v *evaluator) confirm(ctx context.Context, e *evaluation) error {
	odd := e.odd
	e.odd = nil
	if odd.batch != nil && v.s.isLoner(odd.test) {
		return nil // This is known by now to happen with no mutant active too, so the test just runs alone next.
	}
	again, err := v.decide(ctx, e, odd.test, odd)
	if err != nil || e.r.Status.detected() {
		return err
	}
	e.pass(odd.test, 0, true)
	if odd.batch == nil {
		return nil
	}
	if e.alarms++; e.alarms >= maxBatchAlarms {
		e.alone = true
	}
	if again {
		return nil // The test does not do the same in every launch, so there is nothing to explain.
	}
	if v.s.isContended(odd.test) {
		// Most likely, it was another process once more. With many mutants, finding out for each would take long.
		v.s.behavior(odd.test).discarded++
		return nil
	}
	return v.explain(ctx, e, odd.batch, odd.test)
}

// explain finds out why batch did not pass with the mutant of e, although none of its tests detects the mutant
// alone. test is the one that failed, or empty if that is not known. It runs the batch again with nothing else
// running:
//
//   - If it passes now, something outside of the process was the reason, such as other tests that were
//     running, so this is counted like any other failure that does not happen again (behavior.discarded).
//   - If it does not, but it passes with no mutant active, it is because of the mutation. The mutant stays
//     undetected, because its verdict is that of the tests alone, but a warning names it
//     (MutantResult.batchOnly).
//   - If it does not pass with no mutant active either, these tests just do not get along without the others
//     of the test source, whatever the mutation. From now on, they are run alone (behavior.loner).
func (v *evaluator) explain(ctx context.Context, e *evaluation, batch []string, test string) error {
	l, err := v.launch(ctx, e, batch...)
	if err != nil {
		return err
	}
	if l.status == Survived {
		v.s.behavior(cmp.Or(test, unclearBatch)).discarded++
		return nil
	}
	ok, err := v.passUnmutated(ctx, batch)
	if err != nil {
		return err
	}
	if ok {
		e.r.batchOnly = append(e.r.batchOnly, batchFailure(v.s, e.r.PkgPath, batch, test))
		return nil
	}
	if test != "" {
		batch = []string{test}
	}
	for _, t := range batch {
		v.s.behavior(t).loner = true
	}
	return nil
}

// passUnmutated reports whether batch passes with no mutant active. If it does not, it gets a second chance,
// because of what a launch that was stopped may have left behind. The result is remembered for each batch,
// because the mutants of a function often have the same one.
func (v *evaluator) passUnmutated(ctx context.Context, batch []string) (bool, error) {
	pattern := coverage.RunPattern(batch)
	if ok, done := v.s.batches[pattern]; done {
		return ok, nil
	}
	ok := false
	for range 2 {
		tctx, cancel := context.WithTimeout(ctx, batchLimit(v.s, batch, v.own))
		_, err := v.env.tc.baseline(tctx, v.s.bin, v.s.dir, []string{"-test.run=" + pattern, "-test.failfast"})
		late := tctx.Err() != nil
		cancel()
		var exitErr *exec.ExitError
		switch {
		case ctx.Err() != nil:
			return false, ctx.Err()
		case err == nil:
			ok = true
		case late, errors.Is(err, errBaselineFailed) && errors.As(err, &exitErr):
			// Timed out or failed.
		default:
			return false, fmt.Errorf("%s: running %d tests with no mutant active: %w", v.s.path, len(batch), err)
		}
		if ok {
			break
		}
	}
	if v.s.batches == nil {
		v.s.batches = map[string]bool{}
	}
	v.s.batches[pattern] = ok
	return ok, nil
}

// maxBatchNames is the maximum number of tests that batchFailure names.
const maxBatchNames = 3

// batchFailure returns an element of MutantResult.batchOnly for a mutant of package pkg: the test that failed
// in the batch of tests of s, or the first ones of batch if test is empty.
func batchFailure(s *testSource, pkg string, batch []string, test string) string {
	if test != "" {
		return s.testName(pkg, test)
	}
	var names []string
	for _, t := range batch[:min(len(batch), maxBatchNames)] {
		names = append(names, s.testName(pkg, t))
	}
	if len(batch) > len(names) {
		names = append(names, "…")
	}
	return fmt.Sprintf("one of %d tests: %s", len(batch), strings.Join(names, ", "))
}

// decide runs test for e (or all tests together if test is empty), with nothing else running, until
// it is clear whether it detects the mutant, and settles the verdict of e if it does. odd is the earlier
// launch that did not pass, or nil if there was none. again reports whether any launch made here did not pass.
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
//     remembered as contended, unless it was only a batch with the test (explain).
func (v *evaluator) decide(ctx context.Context, e *evaluation, test string, odd *oddLaunch) (again bool, err error) {
	b := v.s.behavior(test)
	var tests []string // all of them if empty
	if test != "" {
		tests = []string{test}
	}
	seen := map[Status]bool{}
	if odd != nil {
		seen[odd.status] = true
	}
	for passes := 0; passes == 0 || (odd != nil || again) && passes < confirmRuns; {
		stops := v.env.stops.Load()
		l, err := v.launch(ctx, e, tests...)
		if err != nil {
			return again, err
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
			return true, nil
		default:
			seen[l.status] = true
		}
		again, passes = true, 0
	}
	if again || odd != nil && odd.batch == nil {
		b.discarded++
	}
	return again, nil
}

// recheck runs, for the mutants that survived, the contended tests again that passed while other
// tests were running, or in a batch (decide). A test that fails or waits only because of other tests may also
// pass only because of them (for example, if it connects to the server that another one has started on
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
			for i, t := range e.u.pick {
				if p := &e.passes[i]; !e.r.Status.detected() && p.passed && !p.quiet && v.s.isContended(t) {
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
			if _, err := v.decide(ctx, p.e, test, nil); err != nil {
				return err
			}
			p.p.quiet = true
		}
	}
}

// launch runs the test binary once with the mutant of e active: with one test alone, with several in a batch,
// or with all tests together if there are none in tests.
func (v *evaluator) launch(ctx context.Context, e *evaluation, tests ...string) (launch, error) {
	v.launches.Add(1)
	run := mutantRun{bin: v.s.bin, pkgDir: v.s.dir, mutant: e.r.Mutant}
	if len(tests) > 0 {
		run.args = append(run.args, "-test.run="+coverage.RunPattern(tests))
	}
	if len(tests) != 1 {
		run.args = append(run.args, "-test.failfast")
	}
	l := launch{}
	switch len(tests) {
	case 0:
		l.def = togetherLimit(v.s)
		run.timeout = cmp.Or(v.env.cfg.Timeout, l.def)
	case 1:
		l.test, l.def = tests[0], testLimit(v.s, tests[0], v.own)
		run.timeout = cmp.Or(v.env.cfg.Timeout, l.def)
	default:
		l.def = batchLimit(v.s, tests, v.own)
		run.timeout = l.def
		// --timeout is for a single test. If it is not less than the limit of the batch, neither is the sum.
		if each := v.env.cfg.Timeout; each > 0 && each < l.def {
			run.timeout = min(l.def, time.Duration(len(tests))*each)
		}
	}
	// Only runs of a single test are recorded, so the number of hits of all tests together is not
	// known, and such a launch only has a time limit.
	if len(tests) > 0 {
		if t := hitTime(batchTook(v.s, tests, v.own), run.timeout); t < run.timeout {
			run.hitLimit, run.hitTime = hitLimit(v.s.batchHits(tests, e.r.Mutant)), t
		}
	}
	l.limit = run.timeout
	var err error
	l.launchResult, err = v.env.tc.runMutant(ctx, run)
	if l.status == Timeout {
		v.env.stops.Add(1)
	}
	return l, err
}

// settle makes the result of l, a launch with the test source s, the verdict of e. l ran either a single test or
// all tests together.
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
		// For the same reason, the name of the subtest has to belong to that test. A test that was run alone only
		// becomes the verdict with nothing else running (decide).
		if l.test != "" && strings.HasPrefix(l.failedSub, l.test+"/") {
			r.KilledBySub = s.testName(r.PkgPath, l.failedSub)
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
