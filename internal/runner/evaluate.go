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
//     run one at a time. If it was the limit of hits, and a test alone then shows that the loop ends, the tests
//     after that go into batches again, with more time (evaluation.slow).
//
// If none of the tests detects the mutant alone, explain finds out why the batch did not pass.
//
// A mutant can change the code in a way that only shows with some iteration order of a map. In the natural order,
// which differs each time, such a mutant would be detected in one run and survive the next. So every launch fixes
// the order of the wrapped map ranges (orderAsc), and the tests that reach one have to pass in the opposite order
// too (testSource.orders). What a launch did only counts for its own order, so a failure is confirmed in the
// order in which it happened. Map ranges that are not wrapped, such as those in test files and in dependencies,
// keep the natural order.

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

// hitFloor is how long a launch that confirms another one, or that is for a slow mutant (evaluation.slow), must at
// least have run for each of its tests before its limit of hits applies (evaluator.launch). A loop that the mutation
// only makes longer can take more than hitTime: the longest one seen took 0.9 seconds. With nothing else running,
// twice as long is enough to tell it from an endless one.
const hitFloor = 2 * time.Second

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
	// alone means that the tests are run one at a time until the end, because of Config.IsolateTests or because
	// batches have not worked out. alarms counts the batches that failed because of a test that then passed alone
	// (maxBatchAlarms).
	alone  bool
	alarms int
	// unclear holds the batches that were stopped at a limit, or that failed without telling which test it was. The
	// tests are then run one at a time. Only after a batch that was stopped at its limit of hits can there be
	// another one, once the mutant is known to be slow. So there are at most two.
	unclear []*oddLaunch
	// slow means that a test exceeded the limit of hits, and then passed with more time and nothing else running: the
	// mutation makes a loop longer, but it ends. The launches after that get this time from the start (hitFloor), so
	// that the tests that are left do not all have to be confirmed like this one.
	slow bool
	// started is false while the mutant waits for its turn. If the time is up by then, it is never
	// evaluated (Config.TimeBudget).
	started bool
	// rechecking means that a pass of a contended test is about to be made again (evaluator.recheck).
	rechecking bool
	// waiting, counted, and survived are what Progress has been told about the mutant (evaluator.show): it waits for
	// launches with nothing else running, it is finished, and it was so without having been detected.
	waiting, counted, survived bool
}

// newEvaluation returns the state of r, whose unit u is for the test source s, before its evaluation.
func newEvaluation(s *testSource, r *MutantResult, u *runUnit, alone bool) *evaluation {
	e := &evaluation{r: r, u: u, passes: make([]testPass, len(u.pick)), alone: alone}
	for i, t := range u.pick {
		e.passes[i] = testPass{left: s.orders(t), quiet: true}
	}
	return e
}

// testPass says how far a test has got. left holds the map orders in which it still has to pass
// (testSource.orders). quiet means that each pass so far was alone in its process, with nothing else running. took
// is the time that the passes take together.
type testPass struct {
	left  []string
	quiet bool
	took  time.Duration
}

func (p *testPass) passed() bool { return len(p.left) == 0 }

// oddLaunch is a launch that did something else than pass.
type oddLaunch struct {
	status   Status        // Killed or Timeout
	hitLimit bool          // for Timeout, launchResult.hitLimit
	order    string        // the map order of the launch
	test     string        // the test to run again, or empty if it is not known which one of batch it is
	batch    []string      // the tests of the launch, or nil if it ran only test
	took     time.Duration // about how long it takes to run test again
}

// done reports whether no test of u.pick is left to run: the mutant was detected, or all of them
// passed.
func (e *evaluation) done() bool {
	return e.r.Status.detected() || !slices.ContainsFunc(e.passes, func(p testPass) bool { return !p.passed() })
}

// batches reports whether the tests that are left may run several at a time. After a batch that was stopped at its
// limit of hits, they may not until the mutant is known to be slow.
func (e *evaluation) batches() bool {
	return !e.alone && (len(e.unclear) == 0 || e.slow)
}

// pass notes that test has passed in the next one of the map orders in which it has to.
func (e *evaluation) pass(test string, took time.Duration, quiet bool) {
	p := &e.passes[slices.Index(e.u.pick, test)]
	p.left, p.quiet, p.took = p.left[1:], p.quiet && quiet, p.took+took
}

// owesTogether reports whether the only launches left for the mutant are those of all tests together.
func (e *evaluation) owesTogether() bool {
	return e.done() && !e.r.Status.detected() && e.u.together && !e.u.ranAll
}

// launchKind says what a launch is made for (evaluator.launch).
type launchKind int

const (
	// runsTests is for the next tests of the mutant. Other launches may be running.
	runsTests launchKind = iota
	// confirms is made with nothing else running, to find out more about what an earlier launch did (decide,
	// explain).
	confirms
	// confirmsHits is like confirms, after a launch of the same test that exceeded its limit of hits. An endless loop
	// that allocates memory has much more time for that now, so the launch gets a memory limit
	// (mutantRun.limitMemory).
	confirmsHits
)

// launch is one launch of the test binary with a mutant active.
type launch struct {
	launchResult
	test       string // the test that was run alone, or empty if several or all tests were run together
	order      string // the map order
	confirms   bool   // it was made with nothing else running (launchKind)
	limit, def time.Duration
}

// loops reports whether the launch was in a loop that the mutation keeps from ending: it evaluated the
// mutation site too often for too long (hitLimit, hitTime), or it used the CPU until it was stopped at
// its time limit. If it hardly used the CPU, it waited for something. A mutation that makes the code
// wait forever does that, but so does anything that holds up the process from outside, such as a server
// that another test has started on the same port, or a machine that stands still for a moment.
//
// The limit of hits only counts in a launch that had at least hitFloor with nothing else running. Otherwise, the loop
// may just be long, whatever CPU time it used: a test with many goroutines soon uses more than half of the limit.
func (l *launch) loops() bool {
	switch {
	case l.status != Timeout:
		return false
	case l.hitLimit:
		return l.confirms
	}
	return l.cpu >= l.limit/2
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
//     alone and looped until its time limit, which counts by itself (launch.loops) if the mutant is not known to
//     be slow (evaluation.slow). If it does not detect the mutant after all, the rest of the tests of the mutant go
//     into the next round.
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
// A test passes only if it does in each of the map orders that testSource.orders gives for it, and all tests
// together in each of those of allOrders. Each launch has one order.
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
		all[j] = newEvaluation(s, r, u, env.cfg.IsolateTests)
	}
	// allTogether runs all tests together for the mutants that have survived all others.
	allTogether := func() error {
		for _, e := range all {
			if !e.started || !e.owesTogether() {
				continue
			}
			orders, err := v.allOrders(ctx)
			if err != nil {
				return err
			}
			for _, order := range orders {
				if _, err := v.decide(ctx, e, "", order, nil); err != nil {
					return err
				}
				if e.r.Status.detected() {
					break
				}
			}
			e.u.ranAll = true
			v.show(e)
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
			v.show(e)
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
				v.show(e)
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
			for _, odd := range e.unclear {
				if err := v.explain(ctx, e, odd); err != nil {
					return 0, err
				}
			}
			for i, p := range e.passes {
				if p.passed() && p.quiet {
					e.r.quiet = append(e.r.quiet, s.testName(e.r.PkgPath, e.u.pick[i]))
				}
			}
		}
		v.show(e)
	}
	return int(v.launches.Load()), nil
}

// show records the state of e in Config.Progress (only for display): whether it waits for launches with nothing
// else running, and whether it is finished. A mutant that has survived can still be detected later (recheck).
func (v *evaluator) show(e *evaluation) {
	pg := v.env.cfg.Progress
	if waiting := e.odd != nil || e.owesTogether() || e.rechecking && !e.r.Status.detected(); waiting != e.waiting {
		e.waiting = waiting
		pg.mutantWaits(waiting)
	}
	detected := e.r.Status.detected()
	switch {
	case e.counted && e.survived && detected:
		e.survived = false
		pg.mutantRevised()
	case !e.counted && e.done() && !e.waiting:
		e.counted, e.survived = true, !detected
		pg.mutantDone(detected)
	}
}

// advance runs the tests of e that are left until the verdict is settled, all of them have passed, or one
// did something that has to be looked at again with nothing else running (e.odd). quiet means that nothing
// else is running now.
func (v *evaluator) advance(ctx context.Context, e *evaluation, quiet bool) error {
	for !e.done() {
		tests, order := v.nextBatch(e)
		l, err := v.launch(ctx, e, order, runsTests, tests...)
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
			e.odd = &oddLaunch{status: Killed, order: order, test: l.failed, batch: tests, took: testTook(v.s, l.failed, v.own)}
			return nil
		case batched:
			e.unclear = append(e.unclear, &oddLaunch{status: l.status, hitLimit: l.hitLimit, order: order, batch: tests})
			if !l.hitLimit || e.slow {
				e.alone = true
			}
		case l.loops() && !e.slow: // a slow mutant may reach a short time limit only because of the load, so confirm it
			e.settle(v.s, l)
		default:
			e.odd = &oddLaunch{status: l.status, hitLimit: l.hitLimit, order: order, test: tests[0], took: l.took}
			if l.hitLimit {
				e.odd.took = max(l.took, hitFloor)
			}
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

// nextBatch returns the tests of e to run next in one process, and the map order to run them in.
//
// All of them have to pass in that order next. So once a batch has passed in the first order, those of its tests
// that have to pass in another one too make up the next batch. The others would only do the same again.
//
// Within a process, the tests run in the order of the source, and not in that of u.pick. So that a slow test
// does not run before the fast ones that may detect the mutant, there are several batches: first the tests that
// take up to batchTime together, then those that take up to batchGrowth times as long together with the ones
// before, and so on. A batch also ends where the pattern would get longer than maxRunPattern.
//
// Tests that do not get along with others in one process are run alone (behavior.loner). So are contended ones.
// If they fail because of a test in another process, that would otherwise hold up all tests of the batch, and if
// nothing else is running, their passes count only when they are alone (recheck).
func (v *evaluator) nextBatch(e *evaluation) (tests []string, order string) {
	pick := e.u.pick
	from := slices.IndexFunc(e.passes, func(p testPass) bool { return !p.passed() })
	order = e.passes[from].left[0]
	alone := func(t string) bool { return v.s.isLoner(t) || v.s.isContended(t) }
	if !e.batches() || alone(pick[from]) {
		return pick[from : from+1 : from+1], order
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
		if p := &e.passes[from+1+i]; p.passed() || p.left[0] != order || alone(t) {
			continue
		}
		if length += len("|") + len(t); length > maxRunPattern {
			break
		}
		batch = append(batch, t)
	}
	return batch, order
}

// owes returns about how long the launches take that e needs with nothing else running after advance
// (decide): the one that confirms what the last one did, or the one of all tests together.
func (v *evaluator) owes(e *evaluation) time.Duration {
	switch {
	case e.odd != nil:
		return e.odd.took
	case e.owesTogether() && v.s.wraps:
		return 2 * v.s.took
	case e.owesTogether():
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
	again, err := v.decide(ctx, e, odd.test, odd.order, odd)
	if err != nil || e.r.Status.detected() {
		return err
	}
	e.pass(odd.test, 0, true)
	if odd.batch == nil {
		e.slow = e.slow || odd.hitLimit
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
	return v.explain(ctx, e, odd)
}

// explain finds out why the batch of odd did not pass with the mutant of e, although none of its tests detects the
// mutant alone. It runs the batch again in the same map order, with nothing else running:
//
//   - If it passes now, something outside of the process was the reason, such as other tests that were
//     running, so this is counted like any other failure that does not happen again (behavior.discarded).
//     A batch that was stopped at its limit of hits just was not given enough time (hitFloor), so that
//     is not counted.
//   - If it does not, but it passes with no mutant active, it is because of the mutation. The mutant stays
//     undetected, because its verdict is that of the tests alone, but a warning names it
//     (MutantResult.batchOnly).
//   - If it does not pass with no mutant active either, these tests just do not get along without the others
//     of the test source, whatever the mutation. From now on, they are run alone (behavior.loner).
func (v *evaluator) explain(ctx context.Context, e *evaluation, odd *oddLaunch) error {
	batch, test := odd.batch, odd.test
	l, err := v.launch(ctx, e, odd.order, confirms, batch...)
	if err != nil {
		return err
	}
	if l.status == Survived {
		if !odd.hitLimit {
			v.s.behavior(cmp.Or(test, unclearBatch)).discarded++
		}
		return nil
	}
	ok, err := v.passUnmutated(ctx, batch, odd.order)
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

// passUnmutated reports whether batch passes in the map order order with no mutant active. The result is
// remembered for each batch, because the mutants of a function often have the same one.
func (v *evaluator) passUnmutated(ctx context.Context, batch []string, order string) (bool, error) {
	pattern := coverage.RunPattern(batch)
	key := order + " " + pattern
	if ok, done := v.s.batches[key]; done {
		return ok, nil
	}
	_, tries, err := v.unmutated(ctx, batchLimit(v.s, batch, v.own), order, "-test.run="+pattern, "-test.failfast")
	if err != nil {
		return false, fmt.Errorf("%s: running %d tests with no mutant active: %w", v.s.path, len(batch), err)
	}
	if v.s.batches == nil {
		v.s.batches = map[string]bool{}
	}
	v.s.batches[key] = tries > 0
	return tries > 0, nil
}

// unmutated runs the test binary with args in the map order order with no mutant active, until it passes, but at
// most twice: what a launch that was stopped has left behind can make it fail once. tries is the number of runs,
// or 0 if none passed, and took the time of the one that passed.
func (v *evaluator) unmutated(ctx context.Context, limit time.Duration, order string, args ...string) (took time.Duration, tries int, err error) {
	for try := range 2 {
		tctx, cancel := context.WithTimeout(ctx, limit)
		took, err := v.env.tc.baseline(tctx, v.s.bin, v.s.dir, order, args)
		late := tctx.Err() != nil
		cancel()
		var exitErr *exec.ExitError
		switch {
		case ctx.Err() != nil:
			return 0, 0, ctx.Err()
		case err == nil:
			return took, try + 1, nil
		case late, errors.Is(err, errBaselineFailed) && errors.As(err, &exitErr):
			// Timed out or failed.
		default:
			return 0, 0, err
		}
	}
	return 0, 0, nil
}

// allOrders returns the map orders in which to run all tests of the test source together, as testSource.orders does
// for one test. No recording says whether they pass in an order and whether they reach a wrapped map range, so they
// are run once in each order with no mutant active, the first time that this is needed.
func (v *evaluator) allOrders(ctx context.Context) ([]string, error) {
	s := v.s
	if !s.wraps {
		return []string{orderAsc}, nil
	}
	if s.together != nil {
		return s.together, nil
	}
	var orders []string
	for _, order := range []string{orderAsc, orderDesc} {
		took, tries, err := v.unmutated(ctx, recordTimeout(s.took), order)
		if err != nil {
			return nil, fmt.Errorf("%s: running all tests with no mutant active: %w", s.path, err)
		}
		if tries > 0 {
			orders = append(orders, order)
			s.togetherTook = max(s.togetherTook, took)
		}
		if tries > 1 {
			s.behavior("").discarded++
		}
	}
	if orders == nil {
		orders = []string{orderNatural}
	}
	s.together = orders
	return orders, nil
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

// decide runs test for e (or all tests together if test is empty) in the map order order, with nothing else
// running, until it is clear whether it detects the mutant, and settles the verdict of e if it does. odd is the
// earlier launch that did not pass, which had the same order, or nil if there was none. again reports whether any
// launch made here did not pass.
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
//   - If odd was stopped at its limit of hits, it was not in a loop if a launch with more time (hitFloor) ends
//     by itself. Nothing speaks against the test then, so this is as if there had been no such launch, except
//     that the launches made here have a memory limit (confirmsHits).
func (v *evaluator) decide(ctx context.Context, e *evaluation, test, order string, odd *oddLaunch) (again bool, err error) {
	kind := confirms
	if odd != nil && odd.hitLimit {
		odd, kind = nil, confirmsHits
	}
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
		l, err := v.launch(ctx, e, order, kind, tests...)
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
	defer func() {
		for _, e := range all {
			e.rechecking = false
		}
	}()
	for {
		// This is worked out again for each test, because running the one before may have settled
		// some of the mutants.
		passes, cost := map[string][]loudPass{}, map[string]time.Duration{}
		for _, e := range all {
			if !e.started {
				continue
			}
			e.rechecking = false
			for i, t := range e.u.pick {
				if p := &e.passes[i]; !e.r.Status.detected() && p.passed() && !p.quiet && v.s.isContended(t) {
					passes[t] = append(passes[t], loudPass{e, p})
					cost[t] += p.took
					e.rechecking = true
				}
			}
			v.show(e)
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
			for _, order := range v.s.orders(test) {
				if _, err := v.decide(ctx, p.e, test, order, nil); err != nil {
					return err
				}
				if p.e.r.Status.detected() {
					break
				}
			}
			p.p.quiet = true
			v.show(p.e)
		}
	}
}

// launch runs the test binary once with the mutant of e active in the map order order: with one test alone, with
// several in a batch, or with all tests together if there are none in tests. If it confirms another one (kind), or if
// the mutant is slow (evaluation.slow), its limit of hits does not apply before hitFloor for each test, so there is
// none if the time limit is not longer than that.
func (v *evaluator) launch(ctx context.Context, e *evaluation, order string, kind launchKind, tests ...string) (launch, error) {
	v.launches.Add(1)
	run := mutantRun{bin: v.s.bin, pkgDir: v.s.dir, mutant: e.r.Mutant, order: order, limitMemory: kind == confirmsHits}
	if len(tests) > 0 {
		run.args = append(run.args, "-test.run="+coverage.RunPattern(tests))
	}
	if len(tests) != 1 {
		run.args = append(run.args, "-test.failfast")
	}
	l := launch{order: order, confirms: kind != runsTests}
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
		t := hitTime(batchTook(v.s, tests, v.own), run.timeout)
		if l.confirms || e.slow {
			t = max(t, time.Duration(len(tests))*hitFloor)
		}
		if t < run.timeout {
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
	if orders := s.together; l.order == orderDesc {
		if l.test != "" {
			orders = s.orders(l.test)
		}
		// The order comes after orderAsc, so if that is one of them, the test has passed in it.
		if slices.Contains(orders, orderAsc) {
			r.descOnly = "all tests together"
			if l.test != "" {
				r.descOnly = s.testName(r.PkgPath, l.test)
			}
		}
	}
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
