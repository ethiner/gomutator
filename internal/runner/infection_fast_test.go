package runner

import (
	"slices"
	"testing"
	"time"
)

// 速いテストは、感染しなくても外さない(map の順や時刻で決まる場所の取りこぼしを、
// 速いテストでは起こさない)ことを確かめるテストです。

// TestRunInfectionKeepFast は、カバレッジの測定で測った時間が fastTestLimit より短いテストを、記録で感染しなくても
// 外さずに実行し、感染したテストのあとに並べることを確かめます。遅いテストは今までどおり外します。
func TestRunInfectionKeepFast(t *testing.T) {
	parallelRun(t)
	fast, slow := 10*time.Millisecond, 2*fastTestLimit
	for _, tc := range []struct {
		name     string
		set      func(a, b *fakeTest)
		want     string // Pos >→>= の起動(空白で区切る)
		status   Status
		narrowed bool
		uninf    bool
	}{
		// どちらも速く、感染しない: 外さずに実行し、TestB が(記録では感染しないが)検出する。
		{"速いテストは外さない", func(a, b *fakeTest) { a.took, b.took = fast, fast }, "TestA TestB", Killed, false, false},
		// TestB は遅いので外し、速い TestA だけを実行する。どのテストも記録で感染しないので印を付ける。
		{"遅いテストは外す", func(a, b *fakeTest) { a.took, b.took = fast, slow }, "TestA", Survived, true, true},
		// 測っていない(0)のは速いとみなさない(偽の世界と verify の模型は時間が 0)。
		{"時間 0 は外す", func(a, b *fakeTest) {}, "", Survived, true, true},
		// 感染したテスト(TestB、遅い)を先に、残した速いテスト(TestA)をあとに並べる。
		{"感染したテストが先", func(a, b *fakeTest) {
			a.took, b.took = fast, fastTestLimit/2
			a.weak, b.uninfected = false, nil
		}, "TestB", Killed, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world := infWorld()
			a, b := world["example.com/inf"][0], world["example.com/inf"][1]
			a.uninfected, b.uninfected = []string{"Pos >→>="}, []string{"Pos >→>="}
			tc.set(a, b)
			c := newFakeEnv(t, infModule, world)
			c.cacheDir = ""
			_, got := c.run()
			r := byName(got)["Pos >→>="]
			ran := c.f.runsOf()["Pos >→>="]
			if ran != tc.want || r.Status != tc.status || r.Narrowed != tc.narrowed || r.Uninfected != tc.uninf {
				t.Errorf("起動 %q、%s(%s)、Narrowed %v、Uninfected %v; want %q、%s、%v、%v",
					ran, r.Status, r.KilledBy, r.Narrowed, r.Uninfected, tc.want, tc.status, tc.narrowed, tc.uninf)
			}
		})
	}
}

// TestRunInfectionKeepFastUninfected は、速いテストだけが通り、どれも記録で感染しないミュータントが、実行して通ったときも
// 「記録では値が変わらない」の印(Uninfected)を保つことを確かめます(入力が境界を通っていない、という手がかりは同じ)。
func TestRunInfectionKeepFastUninfected(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	a, b := world["example.com/inf"][0], world["example.com/inf"][1]
	a.took, b.took = 10*time.Millisecond, 10*time.Millisecond
	a.uninfected, b.uninfected = []string{"Pos >→>="}, []string{"Pos >→>="}
	b.survive = []string{"Pos >→>="}
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	_, got := c.run()
	r := byName(got)["Pos >→>="]
	if l := c.f.launches("Pos >→>="); !slices.Equal(l, []string{"TestA", "TestB"}) || r.Status != Survived || !r.Uninfected || r.Narrowed {
		t.Errorf("起動 %v、%s、Uninfected %v、Narrowed %v; want [TestA TestB]、Survived、true、false", l, r.Status, r.Uninfected, r.Narrowed)
	}
}
