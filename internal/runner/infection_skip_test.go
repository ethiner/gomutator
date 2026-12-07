package runner

import (
	"testing"
)

// TestRunInfectionSkipOrder は、自然の順の記録の 2 回がどちらも通り、どちらも包んだ map の range に来なかったテストだけ、
// map の順を変えた回(昇順と降順)を省くことと、省いても判定(状態、実行したテスト、印)が省かないときと同じことを
// 確かめます。省いてよいのは、包んだ range に来ないテストでは、順を変えても値の列が自然の順と同じになるためです。
// 自然の順の回が落ちたテストと、2 回のどちらかだけ来たテストは省きません(来なかった回が、たまたまだったかもしれない)。
// TestA と TestB は Pos >→>= に感染しないと記録され(TestB は実行すれば検出する)、TestC は Neg だけを通ります。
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
		// skipped は、順を変えた回を省くテストです(記録は 2 回)。ほかは 4 回。
		skipped []string
	}{
		{"どれも来ない", func(a, b *fakeTest) { a.noMap, b.noMap = true, true }, []string{"TestA", "TestB"}},
		{"TestB だけ来ない", func(a, b *fakeTest) { b.noMap = true }, []string{"TestB"}},
		{"1 回目だけ来る", func(a, b *fakeTest) { a.noMap, b.mapOnly = true, 1 }, []string{"TestA"}},
		{"2 回目だけ来る", func(a, b *fakeTest) { a.noMap, b.mapOnly = true, 2 }, []string{"TestA"}},
		// 自然の順の回が落ちたテストは、来たかどうかがわからないので省かない(単独で通ることは、単独の確かめで裏付ける)。
		{"来ないが 1 回目の記録が落ちる", func(a, b *fakeTest) { a.noMap, b.noMap, b.recordFailPass = true, true, 1 }, []string{"TestA"}},
		{"来ないが 2 回目の記録が落ちる", func(a, b *fakeTest) { a.noMap, b.noMap, b.recordFailPass = true, true, 2 }, []string{"TestA"}},
		// 自然の順の 2 回で食い違えば、省いても守りが効く(単位では何も外さない)。
		{"来ないが 1 回目だけ感染", func(a, b *fakeTest) {
			a.noMap, b.noMap = true, true
			b.uninfected, b.firstOnly = nil, []string{"Pos >→>="}
		}, []string{"TestA", "TestB"}},
		{"来ないが 2 回目だけ感染", func(a, b *fakeTest) {
			a.noMap, b.noMap = true, true
			b.uninfected, b.secondOnly = nil, []string{"Pos >→>="}
		}, []string{"TestA", "TestB"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, calls, rep := run(t, tc.set)
			// 省かないとき(どのテストも、どの回も包んだ range に来る)と同じ判定になる。
			want, _, _ := run(t, func(a, b *fakeTest) {
				tc.set(a, b)
				for _, x := range []*fakeTest{a, b} {
					x.noMap, x.mapOnly = false, 0
				}
			})
			if got != want {
				t.Errorf("判定 %+v, want 省かないときと同じ %+v", got, want)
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
					t.Errorf("%s の記録 %d 回, want %d", n, calls[n], want)
				}
				skips += recordPasses - want
			}
			if rep.RecordSkips != skips || rep.RecordRuns != 3*recordPasses-skips {
				t.Errorf("記録 %d 回、省いた回 %d, want %d と %d", rep.RecordRuns, rep.RecordSkips, 3*recordPasses-skips, skips)
			}
		})
	}
}
