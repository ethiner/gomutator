package runner

import (
	"testing"
)

// TestRunInfectionSkipOrder checks that the passes that vary the map order (ascending and
// descending) are skipped only for tests whose two natural-order recordings both passed without
// reaching a wrapped map range, and that skipping them does not change the verdict (status, tests
// run, marks). Skipping is safe because for a test that does not reach a wrapped range, varying the
// order gives the same sequence of values as the natural order. The passes are not skipped for a
// test that failed a natural-order pass or reached a wrapped range in only one of the two (the pass
// that did not reach it may have been a coincidence). TestA and TestB are recorded as not infected
// by Pos >→>= (TestB would detect it if it ran), and TestC covers only Neg.
func TestRunInfectionSkipOrder(t *testing.T) {
	parallelRun(t)
	type result struct {
		status               Status
		ran                  string
		narrowed, uninfected bool
	}
	run := func(t *testing.T, set func(a, b *fakeTest)) (result, map[string]int, *Report) {
		t.Helper()
		world := infWorld()
		a, b := world["example.com/inf"][0], world["example.com/inf"][1]
		a.uninfected = []string{"Pos >→>="}
		b.uninfected = []string{"Pos >→>="}
		set(a, b)
		c := newFakeEnv(t, infModule, world)
		c.cacheDir = ""
		rep, got := c.run()
		r := byName(got)["Pos >→>="]
		calls := map[string]int{}
		c.f.mu.Lock()
		for _, n := range []string{"TestA", "TestB", "TestC"} {
			calls[n] = c.f.recordCalls["example.com/inf "+n]
		}
		c.f.mu.Unlock()
		return result{r.Status, c.f.runsOf()["Pos >→>="], r.Narrowed, r.Uninfected}, calls, rep
	}
	for _, tc := range []struct {
		name string
		set  func(a, b *fakeTest)
		// skipped lists the tests whose varied-order passes are skipped (2 recordings). The others
		// have 4.
		skipped []string
	}{
		{"neither reaches", func(a, b *fakeTest) { a.noMap, b.noMap = true, true }, []string{"TestA", "TestB"}},
		{"only TestB does not reach", func(a, b *fakeTest) { b.noMap = true }, []string{"TestB"}},
		{"reaches only in pass 1", func(a, b *fakeTest) { a.noMap, b.mapOnly = true, 1 }, []string{"TestA"}},
		{"reaches only in pass 2", func(a, b *fakeTest) { a.noMap, b.mapOnly = true, 2 }, []string{"TestA"}},
		// For a test that failed a natural-order pass, it is unknown whether it reached a wrapped
		// range, so its passes are not skipped (the alone check is the evidence that it passes
		// alone).
		{"does not reach but recording 1 fails", func(a, b *fakeTest) { a.noMap, b.noMap, b.recordFailPass = true, true, 1 }, []string{"TestA"}},
		{"does not reach but recording 2 fails", func(a, b *fakeTest) { a.noMap, b.noMap, b.recordFailPass = true, true, 2 }, []string{"TestA"}},
		// If the two natural-order passes disagree, the safeguard works even with passes skipped
		// (nothing is dropped from the unit).
		{"does not reach but infected only in pass 1", func(a, b *fakeTest) {
			a.noMap, b.noMap = true, true
			b.uninfected, b.firstOnly = nil, []string{"Pos >→>="}
		}, []string{"TestA", "TestB"}},
		{"does not reach but infected only in pass 2", func(a, b *fakeTest) {
			a.noMap, b.noMap = true, true
			b.uninfected, b.secondOnly = nil, []string{"Pos >→>="}
		}, []string{"TestA", "TestB"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, calls, rep := run(t, tc.set)
			// The verdict is the same as without skipping (every test reaches a wrapped range in
			// every pass).
			want, _, _ := run(t, func(a, b *fakeTest) {
				tc.set(a, b)
				for _, x := range []*fakeTest{a, b} {
					x.noMap, x.mapOnly = false, 0
				}
			})
			if got != want {
				t.Errorf("verdict %+v, want %+v as without skipping", got, want)
			}
			skips := 0
			for _, n := range []string{"TestA", "TestB", "TestC"} {
				want := recordPasses
				for _, s := range tc.skipped {
					if s == n {
						want = 2
					}
				}
				if calls[n] != want {
					t.Errorf("%s: got %d recordings, want %d", n, calls[n], want)
				}
				skips += recordPasses - want
			}
			if rep.RecordSkips != skips || rep.RecordRuns != 3*recordPasses-skips {
				t.Errorf("got %d recordings and %d skipped passes, want %d and %d", rep.RecordRuns, rep.RecordSkips, 3*recordPasses-skips, skips)
			}
		})
	}
}
