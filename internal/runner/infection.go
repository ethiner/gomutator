package runner

// This file selects tests by infection. Each covering test is run alone in the record mode
// (instrument.EnvRecord) with the switch binary of the test source, 4 times (twice with map ranges
// in the natural order, and once each in ascending and descending key order). For each mutant, only
// the tests for which the value differed from the original (the tests that infect it) are then run
// alone, one at a time.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
	"github.com/ethiner/gomutator/internal/instrument"
	"github.com/ethiner/gomutator/internal/proctree"
)

// idSet is a set of IDs of infected mutants (from one real recording run).
type idSet []uint64

func (s *idSet) add(id int) {
	for len(*s) <= id/64 {
		*s = append(*s, 0)
	}
	(*s)[id/64] |= 1 << (id % 64)
}

func (s idSet) infects(m instrument.Mutant) bool {
	return m.ID/64 < len(s) && s[m.ID/64]&(1<<(m.ID%64)) != 0
}

// recordTest runs only the test test once in the record mode with the switch binary bin and returns
// the infected mutants and the time taken (wall-clock time from launch to exit) (the real
// implementation of toolchain.record). If order is not empty, map ranges iterate in that order (asc
// or desc) (instrument.EnvMapOrder). It returns nil if the test fails, if it takes longer than the
// limit timeout, or if the recording cannot be read.
func recordTest(ctx context.Context, bin, dir, test, file, order string, timeout time.Duration) (infections, time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, 0, err
	}
	defer os.Remove(file)
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, bin, "-test.run="+coverage.RunPattern([]string{test}))
	cmd.Dir = dir
	cmd.Env = append(append(environ(-1), instrument.EnvRecord+"="+file), orderEnv(order)...)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	start := time.Now()
	st, err := outcome(ctx, proctree.Run(cmd))
	took := time.Since(start)
	if err != nil {
		return nil, 0, err
	}
	if st != Survived {
		return nil, took, nil
	}
	return readRecord(file), took, nil
}

// recordSet is the result of one real recording run. ids holds the IDs of the infected mutants, maps
// reports whether a wrapped map range was reached (the map line in the record file), and hitsAt holds
// the number of hits of each mutation site (Site.ID) that was reached (the hit lines).
type recordSet struct {
	ids    idSet
	maps   bool
	hitsAt map[int]int64
}

func (r recordSet) infects(m instrument.Mutant) bool { return r.ids.infects(m) }

func (r recordSet) reachedMap() bool { return r.maps }

func (r recordSet) hits(m instrument.Mutant) int64 { return r.hitsAt[m.Site] }

// readRecord reads a record file: one ID of an infected mutant per line, a map line if a wrapped map
// range was reached, and lines "hit SITE COUNT" (instrument.RuntimeSource). A site has several hit
// lines, in any order, and child processes that a test starts add those of their own counts. The
// highest one is used, because the limit made from it applies to one process (hitLimit).
//
// If the file does not exist, no mutant was infected and no site and no wrapped range was reached. It
// returns nil if the file cannot be read or if a line is broken (a last line cut off in the middle of
// a write does not end with a newline; reading it as a shorter number would lose the real ID).
func readRecord(file string) infections {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return recordSet{}
	}
	if err != nil || len(data) > 0 && data[len(data)-1] != '\n' {
		return nil
	}
	var set recordSet
	if len(data) == 0 {
		return set
	}
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if line == "map" {
			set.maps = true
			continue
		}
		if hit, ok := strings.CutPrefix(line, "hit "); ok {
			at, count, _ := strings.Cut(hit, " ")
			site, err := strconv.Atoi(at)
			n, err2 := strconv.ParseInt(count, 10, 64)
			if err != nil || err2 != nil || site < 0 || n <= 0 {
				return nil
			}
			if set.hitsAt == nil {
				set.hitsAt = map[int]int64{}
			}
			set.hitsAt[site] = max(set.hitsAt[site], n)
			continue
		}
		id, err := strconv.Atoi(line)
		if err != nil || id < 0 {
			return nil
		}
		set.ids.add(id)
	}
	return set
}

// recordPasses is the number of recording runs (passes) of one test. passOrders holds the order of
// map ranges for each of them (empty for the natural order).
//
// The two natural-order runs guard against sites that depend on time or goroutines (if the two
// disagree, nothing is narrowed). For a small map, only the starting point in the cycle of
// insertion order is random, so the two natural-order runs see almost the same order. The runs in
// ascending and descending order make sure that any infection that depends on the order of 2
// elements is seen. They also show that the test passes in these orders with no mutant active, which are
// the ones that launches for evaluation use (testSource.orders).
const recordPasses = 4

var passOrders = [recordPasses]string{orderNatural, orderNatural, orderAsc, orderDesc}

// The orders of the wrapped map ranges (instrument.EnvMapOrder).
const (
	orderNatural = "" // random, as without the wrappers
	orderAsc     = "asc"
	orderDesc    = "desc"
)

// orders returns the map orders in which the test t has to pass with a mutant active, one launch for each.
//
//   - orderAsc for every test. It changes nothing for a test that reaches no wrapped map range, but if a mutant
//     makes it reach one, the result is the same each time.
//   - Then orderDesc, for a test that reaches one with no mutant active, or of which that is not known
//     (testRecord.orderSkipped). Together, they show every dependence on the order of 2 elements, but not
//     everything that can go wrong with more.
//   - An order in which the test does not pass with no mutant active is left out, because every mutant would be
//     Killed in it. If that leaves none, the test runs in the natural order.
func (s *testSource) orders(t string) []string {
	if rec := s.rec[t]; !s.wraps || rec != nil && rec.orderSkipped {
		return []string{orderAsc}
	}
	var orders []string
	for _, o := range []string{orderAsc, orderDesc} {
		if _, ok := s.orderTook(t, o); ok {
			orders = append(orders, o)
		}
	}
	if orders == nil {
		return []string{orderNatural}
	}
	return orders
}

// orderTook returns how long the test t took when it passed alone in the map order order (orderAsc or orderDesc)
// with no mutant active, and whether it has: in a recording, or else in the alone check.
func (s *testSource) orderTook(t, order string) (time.Duration, bool) {
	if rec := s.rec[t]; rec != nil {
		if i := slices.Index(passOrders[:], order); rec.runs[i] != nil {
			return rec.took[i], true
		}
	}
	took, ok := s.aloneOrders[t][order]
	return took, ok
}

// sortTook returns how much longer the test t takes, with no mutant active, in the slowest of its map orders
// (orders) than in the natural order. Sorting the keys makes a range over a map of 10,000 elements about 100 times
// slower, so without this, a test that does that in a loop would reach its time limit whatever the mutant does.
func (s *testSource) sortTook(t string) time.Duration {
	rec := s.rec[t]
	if !s.wraps || rec != nil && rec.orderSkipped {
		return 0
	}
	natural := s.aloneTook[t]
	if s.recordedAlone(t) {
		natural = min(rec.took[0], rec.took[1])
	}
	if natural == 0 {
		return 0
	}
	slowest := natural
	for _, o := range s.orders(t) {
		took, _ := s.orderTook(t, o) // 0 for the natural order
		slowest = max(slowest, took)
	}
	return slowest - natural
}

// testRecord is the recording of one test of a test source (the results of running it recordPasses
// times in the record mode). If an element of runs is nil, that run failed or timed out, or its
// recording could not be read. If orderSkipped is set, the runs that vary the map order were
// skipped (both natural-order runs passed, and neither reached a wrapped map range; runs[2:] is
// nil). took holds the time of each run (used only where runs is not nil).
type testRecord struct {
	runs         [recordPasses]infections
	took         [recordPasses]time.Duration
	orderSkipped bool
}

// passes returns the recordings used for evaluation (only the two natural-order runs if the runs
// that vary the order were skipped).
func (rec *testRecord) passes() []infections {
	if rec.orderSkipped {
		return rec.runs[:2]
	}
	return rec.runs[:]
}

// skipOrder reports whether the runs that vary the map order can be skipped: only if both
// natural-order runs, a and b, passed and neither reached a wrapped map range. If no wrapped range
// is reached, the sequence of values is the same as in the natural order even when the order is
// varied. They are not skipped if a natural-order run failed (it is unknown whether it reached one)
// or if only one of the two did (the other may have missed it by chance).
func skipOrder(a, b infections) bool {
	return a != nil && b != nil && !a.reachedMap() && !b.reachedMap()
}

// clean reports whether all the recordings to use are present (no run failed) and none of them
// infected the mutant m (so the test can be left out).
func (rec *testRecord) clean(m instrument.Mutant) bool {
	for _, r := range rec.passes() {
		if r == nil || r.infects(m) {
			return false
		}
	}
	return true
}

// mixed reports whether the recordings that are present disagree about whether m was infected (the
// guard in plan).
func (rec *testRecord) mixed(m instrument.Mutant) bool {
	seen, inf := false, false
	for _, r := range rec.passes() {
		if r == nil {
			continue
		}
		if i := r.infects(m); !seen {
			seen, inf = true, i
		} else if i != inf {
			return true
		}
	}
	return false
}

// recordTimeout returns the limit for recording one test, based on took, its time in the coverage
// measurement. Exceeding it only means that the test is assumed to infect every mutant (nothing is
// narrowed), so the limit is generous.
func recordTimeout(took time.Duration) time.Duration {
	return 20*took + 60*time.Second
}

// candidates returns the union of the candidates (runUnit.cands) of the units of batch (indexes
// into results) with the test source s that satisfy want, without those that fail alone
// (failsAlone; they are neither recorded nor run alone to evaluate mutants).
func (s *testSource) candidates(results []MutantResult, batch []int, want func(t string) bool) []string {
	var tests []string
	seen := map[string]bool{}
	for _, i := range batch {
		for _, t := range results[i].unit(s).cands {
			if !seen[t] {
				seen[t] = true
				if want(t) && !s.failsAlone(t) {
					tests = append(tests, t)
				}
			}
		}
	}
	return tests
}

// record narrows the tests for the mutants in batch (indexes into results) with the test source s.
// It takes the candidates of their units (candidates) and runs each test that has not been recorded
// yet recordPasses times in the record mode (once per test per Run; the first natural-order run of
// all tests finishes before the remaining runs start; for a test that passed both natural-order
// runs without reaching a wrapped map range, the two runs that vary the order are skipped;
// skipOrder). A run that fails while others are running is made again with nothing else running, so
// that tests that disturb each other do not change which tests are run for a mutant. (One that
// reaches its limit is not, because that would take too long.) A run that fails with nothing else
// running is not made again: without it, the test is not left out for any mutant, which is safe,
// while one pass after a failure is weak evidence that the test does not infect a mutant.
//
// If the time is up (Config.TimeBudget), it starts no other run, and the error is errOutOfTime. The
// recordings made until then are dropped, because the tests of a mutant can only be decided with all.
func (e *runEnv) record(ctx context.Context, s *testSource, results []MutantResult, batch []int) error {
	tests := s.candidates(results, batch, func(t string) bool { return s.rec[t] == nil })
	if len(tests) == 0 {
		return nil
	}
	work := filepath.Join(e.tmp, "rec", strconv.Itoa(s.index))
	if err := os.MkdirAll(work, 0o755); err != nil {
		return err
	}
	recs := make([]testRecord, len(tests))
	// wave records pairs of a test index and a run in parallel.
	type job struct{ i, pass int }
	wave := func(jobs []job) error {
		one := func(n int) error {
			if e.budget.spent() {
				return errOutOfTime
			}
			j := jobs[n]
			t, rec := tests[j.i], &recs[j.i]
			file := filepath.Join(work, fmt.Sprintf("%d.%d.txt", len(s.rec)+j.i, j.pass))
			var err error
			rec.runs[j.pass], rec.took[j.pass], err = e.tc.record(ctx, s.bin, s.dir, t, file, passOrders[j.pass], recordTimeout(s.cov.Durations[t]))
			return err
		}
		if err := forEach(e.cfg.Parallel, len(jobs), one); err != nil {
			return fmt.Errorf("%s: infection recording: %w", s.path, err)
		}
		e.rep.RecordRuns += len(jobs)
		if isQuiet(e.cfg.Parallel, len(jobs)) {
			return nil
		}
		for n, j := range jobs {
			t, rec := tests[j.i], &recs[j.i]
			if rec.runs[j.pass] != nil || rec.took[j.pass] >= recordTimeout(s.cov.Durations[t]) {
				continue
			}
			if err := one(n); err != nil {
				return fmt.Errorf("%s: infection recording: %w", s.path, err)
			}
			e.rep.RecordRuns++
			if rec.runs[j.pass] != nil {
				s.behavior(t).discarded++
			}
		}
		return nil
	}
	// Finish the first natural-order run of all tests before starting the remaining runs. If the
	// two natural-order runs of a test ran at the same time, a test that branches on time would
	// tend to go the same way in both, and the guard would not work. The two runs that vary the
	// order are only for tests whose natural-order run failed or reached a wrapped map range. A
	// test for which that is already so after the first run gets them together with the second run.
	// For any other test, they wait for the second run and are skipped if both runs passed without
	// reaching one (skipOrder).
	var first, second, third []job
	for i := range tests {
		first = append(first, job{i, 0})
	}
	if err := wave(first); err != nil {
		return err
	}
	early := make([]bool, len(tests))
	for i := range tests {
		second = append(second, job{i, 1})
		if r := recs[i].runs[0]; r == nil || r.reachedMap() {
			early[i] = true
			second = append(second, job{i, 2}, job{i, 3})
		}
	}
	if err := wave(second); err != nil {
		return err
	}
	for i := range tests {
		switch {
		case early[i]:
		case skipOrder(recs[i].runs[0], recs[i].runs[1]):
			recs[i].orderSkipped = true
			e.rep.RecordSkips += recordPasses - 2
		default:
			third = append(third, job{i, 2}, job{i, 3})
		}
	}
	if err := wave(third); err != nil {
		return err
	}
	if s.rec == nil {
		s.rec = map[string]*testRecord{}
	}
	for i, t := range tests {
		s.rec[t] = &recs[i]
	}
	return nil
}

// recordedAlone reports whether both natural-order recording runs of the test t of the test source
// s passed (a recording runs only t with the switch binary and no mutant active, so it is evidence
// that t passes alone; whether it also does in the runs that vary the order is up to orders).
func (s *testSource) recordedAlone(t string) bool {
	rec := s.rec[t]
	return rec != nil && rec.runs[0] != nil && rec.runs[1] != nil
}

// recordedHits returns how many times the test t of the test source s evaluated the mutation site of
// m with no mutant active: the highest count of the recording runs that passed. (It can depend on the map
// order, as in a search that ends at the first match.) It is 0 if this is not known, because t was not
// recorded or one of the two natural-order runs failed, or if none of them reached the site.
func (s *testSource) recordedHits(t string, m instrument.Mutant) int64 {
	if !s.recordedAlone(t) {
		return 0
	}
	var hits int64
	for _, r := range s.rec[t].passes() {
		if r != nil {
			hits = max(hits, r.hits(m))
		}
	}
	return hits
}

// batchHits returns how many times tests together evaluated the mutation site of m with no mutant active
// (recordedHits). It is 0 if this is not known for one of them, because the sum would be too low then.
func (s *testSource) batchHits(tests []string, m instrument.Mutant) int64 {
	var sum int64
	for _, t := range tests {
		if !s.recordedAlone(t) {
			return 0
		}
		sum += min(s.recordedHits(t, m), math.MaxInt64-sum)
	}
	return sum
}

// checkAlone checks the tests, among the candidates of the units of batch (indexes into results)
// with the test source s, for which there is no evidence yet that they pass alone (tests whose
// recording failed, timed out, or could not be read; with --no-infection, which does not record,
// all tests). It runs each of them alone with the switch binary and no mutant active and remembers
// the result in s.alone (once per test per Run). The limit is the same as for recording
// (recordTimeout), and exceeding it counts as a failure. A test that fails is checked again with
// nothing else running, and only that result counts: a test that fails alone is evaluated in a
// different way, so a wrong result here can change verdicts. Cancellation and failure to launch are
// errors, and so is errOutOfTime, as in record.
//
// If map ranges are wrapped (testSource.wraps), the tests that passed are checked in the same way in ascending and
// descending map order too, unless a recording has passed in that order (testSource.aloneOrders). A failure then
// only means that the test is not run in that order.
func (e *runEnv) checkAlone(ctx context.Context, s *testSource, results []MutantResult, batch []int) error {
	tests := s.candidates(results, batch, func(t string) bool {
		_, done := s.alone[t]
		return !done && !s.recordedAlone(t)
	})
	if len(tests) == 0 {
		return nil
	}
	type check struct{ test, order string }
	// run makes the checks and returns the times of those that passed.
	run := func(checks []check) (map[check]time.Duration, error) {
		ok := make([]bool, len(checks))
		took := make([]time.Duration, len(checks))
		one := func(j int) error {
			if e.budget.spent() {
				return errOutOfTime
			}
			t := checks[j].test
			tctx, cancel := context.WithTimeout(ctx, cmp.Or(e.cfg.aloneTimeout, recordTimeout(s.cov.Durations[t])))
			defer cancel()
			var err error
			took[j], err = e.tc.baseline(tctx, s.bin, s.dir, checks[j].order, []string{"-test.run=" + coverage.RunPattern([]string{t})})
			var exitErr *exec.ExitError
			switch {
			case ctx.Err() != nil:
				return ctx.Err()
			case err == nil:
				ok[j] = true
			case tctx.Err() != nil, errors.Is(err, errBaselineFailed) && errors.As(err, &exitErr):
				// Timed out or failed.
			default:
				return fmt.Errorf("%s: alone check of test %s: %w", s.path, t, err)
			}
			return nil
		}
		if err := forEach(e.cfg.Parallel, len(checks), one); err != nil {
			return nil, err
		}
		e.rep.AloneChecks += len(checks)
		passed := map[check]time.Duration{}
		for j, c := range checks {
			if !ok[j] {
				if err := one(j); err != nil {
					return nil, err
				}
				e.rep.AloneChecks++
				if ok[j] {
					s.behavior(c.test).discarded++
				}
			}
			if ok[j] {
				passed[c] = took[j]
			}
		}
		return passed, nil
	}
	checks := make([]check, len(tests))
	for j, t := range tests {
		checks[j] = check{t, orderNatural}
	}
	natural, err := run(checks)
	if err != nil {
		return err
	}
	var ordered []check
	for _, c := range checks {
		if _, ok := natural[c]; !ok || !s.wraps {
			continue
		}
		for _, o := range []string{orderAsc, orderDesc} {
			if _, ok := s.orderTook(c.test, o); !ok {
				ordered = append(ordered, check{c.test, o})
			}
		}
	}
	inOrder, err := run(ordered)
	if err != nil {
		return err
	}
	if s.alone == nil {
		s.alone, s.aloneTook, s.aloneOrders = map[string]bool{}, map[string]time.Duration{}, map[string]map[string]time.Duration{}
	}
	for _, c := range checks {
		took, ok := natural[c]
		s.alone[c.test] = ok
		if ok {
			s.aloneTook[c.test] = took
		}
	}
	for c, took := range inOrder {
		if s.aloneOrders[c.test] == nil {
			s.aloneOrders[c.test] = map[string]time.Duration{}
		}
		s.aloneOrders[c.test][c.order] = took
	}
	return nil
}

// switchTook returns the shortest time in which the test t of the test source s passed when run
// alone with the switch binary (the same binary as in launches for evaluation) and no mutant active
// (from the recording runs that passed and the alone check; 0 if there is neither). The coverage
// measurement uses a binary without the instrumentation (built with -cover), so for tests with
// heavy instrumentation the binary for evaluation is many times slower. The limit of a launch with
// a single test has this time as its lower bound (testLimit). The record mode is slower than a
// launch for evaluation (it also computes the value of the mutants at each site), so recording
// times are longer than evaluation times (which makes the limit longer, not shorter).
//
// A test that is run alone has either passed both natural-order recording runs (recordedAlone) or
// passed the alone check (plan), so one of the two times always exists before a launch for
// evaluation. The recordings and alone checks are discarded and taken again when the wrappers are
// removed and the binary is rebuilt (unwrapMapRanges), so the times always come from the current
// binary.
func (s *testSource) switchTook(t string) time.Duration {
	var best time.Duration
	use := func(d time.Duration) {
		if d > 0 && (best == 0 || d < best) {
			best = d
		}
	}
	if rec := s.rec[t]; rec != nil {
		for i, r := range rec.runs {
			if r != nil {
				use(rec.took[i])
			}
		}
	}
	if s.alone[t] {
		use(s.aloneTook[t])
	}
	return best
}

// plan decides which tests to run in the unit of the mutant r with the test source s (u.pick,
// u.picked, and u.together).
//
//   - For an equivalent mutant (instrument.Mutant.Equivalent), nothing is run, with or without
//     noInf: no test can detect it.
//   - Candidates for which there is no evidence that they pass alone (passesAlone: they fail alone,
//     or both their recording and their alone check failed) are never run alone. They make the unit
//     together: all tests of the test source are run together once if the others do not detect r.
//   - Of the other candidates, those whose 4 recordings are all present and never infected r are
//     left out (not with noInf; fast tests are not left out but moved to the end), and the rest go
//     into pick in order of their time in the coverage measurement, shortest first (by name if
//     equal). picked is set if any were left out.
//   - Guard: if the recordings that are present disagree about r for some test of the unit, nothing
//     is left out of that unit. A disagreement is a sign that the value at the position depends on
//     the map order or on time, so a test that never infected r while recording may still infect it
//     and fail in a launch for evaluation (in measurements in which only the test that disagreed
//     was kept, a mutation of a sort that depends on the map order was sometimes missed in the runs
//     in which a test was left out).
//
// Whether tests are left out depends only on the recordings and checks of the tests of the unit (so
// that the verdict of a mutant does not depend on which other mutants are evaluated with it).
func plan(s *testSource, r *MutantResult, noInf bool, keepFast time.Duration) {
	if r.Equivalent {
		return
	}
	u := r.unit(s)
	mixed := false
	var cands []string // the candidates that pass alone
	for _, t := range u.cands {
		if s.passesAlone(t) {
			cands = append(cands, t)
		} else {
			u.runTogether()
		}
		if rec := s.rec[t]; rec != nil && rec.mixed(r.Mutant) {
			mixed = true
		}
	}
	var pick, kept []string
	for _, t := range cands {
		if !noInf && !mixed && s.recordedAlone(t) && s.rec[t].clean(r.Mutant) {
			// No recording run infected it. A fast test is not left out but runs after the tests
			// that infect the mutant (fastTestLimit).
			if d := s.cov.Durations[t]; d > 0 && d < keepFast {
				kept = append(kept, t)
			}
			continue
		}
		pick = append(pick, t)
	}
	byTime := func(a, b string) int {
		return cmp.Or(cmp.Compare(s.cov.Durations[a], s.cov.Durations[b]), strings.Compare(a, b))
	}
	slices.SortStableFunc(pick, byTime)
	slices.SortStableFunc(kept, byTime)
	// uninfected if no test infected it in the recordings (and neither noInf nor the guard is the
	// reason why nothing was left out). With a test that is not known to pass alone, this is not
	// known.
	u.uninfected = !noInf && len(pick) == 0 && !u.together
	pick = append(pick, kept...)
	u.pick, u.picked = pick, len(pick) < len(cands)
}

// fastTestLimit is the limit, in terms of the time in the coverage measurement, below which a test
// is not left out even if it did not infect the mutant in the recordings (such tests run alone, one
// at a time, after the tests that infect it). At sites that depend on the map order or on time, all
// recordings may miss an infection that then happens, and makes a test fail, in a launch for
// evaluation. Tests whose launch costs little are therefore checked rather than left out. The value
// of 0.5 seconds comes from gomutator's own tests: the time spent inside a test is either below 50
// milliseconds or above 1 second, and the measured time also includes the cost of the launch (tens
// to hundreds of milliseconds), so 0.5 seconds leaves room for light tests under load and stays
// below the heavy ones. A time that was not measured (0; in the fake world and the verify model)
// does not count as fast.
const fastTestLimit = 500 * time.Millisecond
