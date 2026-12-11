package runner

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// このファイルは、カバレッジの測定で落ちたが、測定のあとの確かめ直しで通ったテスト(coverage.Map.Retried)の扱いを、
// 偽の toolchain で確かめます。確かめ直しそのもの
// (Measure がもう一度だけ流すこと)は、internal/coverage の TestMeasureRetry が本物の go で確かめます。

// groupLaunches は、ミュータントを有効にした起動のうち、テスト 1 本だけでないもの(全テストか、カンマでつないだ組)を返します。
func (f *fakeToolchain) groupLaunches() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.runs {
		if r.tests == "*" || strings.Contains(r.tests, ",") {
			out = append(out, r.name+" "+r.tests)
		}
	}
	return out
}

// TestRunCoverRetryAlone は、測定の 1 回目だけ落ちて確かめ直しで通ったテストのあるテスト元を、「単独で落ちるテストの
// あるテスト元」(全テストを一緒に実行する)にせず、ほかのテスト元と同じく、記録して 1 本ずつ単独で実行することと、
// 名前を警告に出すこと、次の回で 1 段目に使い回すときも警告を出し直すことを確かめます。
func TestRunCoverRetryAlone(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].coverFlaky = true // TestB
	c := newFakeEnv(t, infModule, world)
	rep, got := c.run()
	r := byName(got)["Pos >→<"]
	if r.Status != Killed || r.KilledBy != "TestB" || r.together || r.AllTests {
		t.Errorf("Pos >→<: %s(%s)、一緒 %v、AllTests %v; want Killed(TestB)、false、false", r.Status, r.KilledBy, r.together, r.AllTests)
	}
	if l := c.f.launches("Pos >→<"); !slices.Equal(l, []string{"TestA", "TestB"}) {
		t.Errorf("Pos >→< の起動 %v, want [TestA TestB](感染したテストを 1 本ずつ)", l)
	}
	if g := c.f.groupLaunches(); len(g) != 0 {
		t.Errorf("一緒に実行した起動 %q, want なし", g)
	}
	if rep.RecordRuns == 0 {
		t.Errorf("記録 0 回, want 記録する(単独で落ちるテストのあるテスト元にしない)")
	}
	want := []string{coverRetryWarning("example.com/inf", "TestB")}
	if !slices.Equal(rep.Warnings, want) {
		t.Errorf("警告 = %q, want %q", rep.Warnings, want)
	}
	rep2, got2 := c.run()
	if r := byName(got2)["Pos >→<"]; !r.Reused || r.Status != Killed {
		t.Errorf("2 回目: Pos >→< は %s、使い回し %v; want Killed、true", r.Status, r.Reused)
	}
	if !slices.Equal(rep2.Warnings, want) {
		t.Errorf("2 回目の警告 = %q, want %q(1 段目でも出し直す)", rep2.Warnings, want)
	}
}

// TestRunCoverRetryWithFailed は、確かめ直しで通ったテストと、確かめ直しでも落ちたテストが同じテスト元にあれば、
// これまでどおり全テストを一緒に実行し、警告を両方出すことを確かめます。
func TestRunCoverRetryWithFailed(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].coverFlaky = true
	world["example.com/inf"] = append(world["example.com/inf"], &fakeTest{name: "TestAlone", alone: true})
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	rep, got := c.run()
	if r := byName(got)["Pos >→<"]; r.Status != Killed || !r.together {
		t.Errorf("Pos >→<: %s、一緒 %v; want Killed、true", r.Status, r.together)
	}
	if l := c.f.launches("Pos >→<"); !slices.Equal(l, []string{"*"}) {
		t.Errorf("Pos >→< の起動 %v, want [*](全テストを一緒に)", l)
	}
	want := []string{isolatedFailureWarning("example.com/inf", []string{"TestAlone"}, false), coverRetryWarning("example.com/inf", "TestB")}
	if !sameStrings(rep.Warnings, want) {
		t.Errorf("警告 = %q, want %q", rep.Warnings, want)
	}
}

// TestRunCoverRetrySoloBroken は、確かめ直しで通ったテストも、ほかのテストと同じく、記録(切り替え用のバイナリで単独に
// 2 回)で単独で通ることを裏付けてから使い、記録でも変異なしの単独の確かめでも落ちれば、これまでの「単独の確かめでも
// 落ちるテスト」(テスト元の全テストを一緒に実行する単位)に入ることを確かめます。確かめ直しの 1 回の
// 合格だけを信じて、単独で揺れるテストを黙って判定に使わないためです。
func TestRunCoverRetrySoloBroken(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].coverFlaky = true
	world["example.com/inf"][1].soloBroken = true
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	rep, got := c.run()
	if r := byName(got)["Pos >→<"]; r.Status != Killed || !r.together || !r.AllTests {
		t.Errorf("Pos >→<: %s、一緒 %v、AllTests %v; want Killed、true、true", r.Status, r.together, r.AllTests)
	}
	if rep.AloneChecks != 1 {
		t.Errorf("単独の確かめ %d 回, want 1(TestB)", rep.AloneChecks)
	}
	want := []string{coverRetryWarning("example.com/inf", "TestB"), aloneFailureWarning("example.com/inf", "TestB", false)}
	if !sameStrings(rep.Warnings, want) {
		t.Errorf("警告 = %q, want %q", rep.Warnings, want)
	}
}

// TestRunCoverRetryNoInfection は、--no-infection でも、確かめ直しで通ったテストを、ほかのテストと同じく変異なしの
// 単独の確かめのあと 1 本ずつ単独で実行し、警告を出すことを確かめます。
func TestRunCoverRetryNoInfection(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].coverFlaky = true
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	cfg := c.config()
	cfg.NoInfection = true
	rep, got := c.runConfig(cfg)
	if r := byName(got)["Pos >→<"]; r.Status != Killed || r.KilledBy != "TestB" || r.together {
		t.Errorf("Pos >→<: %s(%s)、一緒 %v; want Killed(TestB)、false", r.Status, r.KilledBy, r.together)
	}
	if l := c.f.launches("Pos >→<"); !slices.Equal(l, []string{"TestA", "TestB"}) {
		t.Errorf("Pos >→< の起動 %v, want [TestA TestB]", l)
	}
	if rep.AloneChecks != 3 {
		t.Errorf("単独の確かめ %d 回, want 3", rep.AloneChecks)
	}
	if want := []string{coverRetryWarning("example.com/inf", "TestB")}; !slices.Equal(rep.Warnings, want) {
		t.Errorf("警告 = %q, want %q", rep.Warnings, want)
	}
}

// TestRunCoverRetryCross は、--cross-package で、ほかのパッケージのテスト元(e2e)のテストが確かめ直しで通ったとき、
// そのテスト元を一緒に実行するテスト元にせず、1 本ずつ単独で実行して判定に使うことと、警告を出すことを確かめます。
func TestRunCoverRetryCross(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	c.f.test("example.com/cross/e2e", "TestZero").coverFlaky = true
	cfg := c.config("./...")
	cfg.Mutators, cfg.CrossPackage = nil, true
	rep, _ := c.runConfig(cfg)
	checkCross(t, "e2e が測定で揺れた", rep, crossAll)
	if g := c.f.groupLaunches(); len(g) != 0 {
		t.Errorf("一緒に実行した起動 %q, want なし", g)
	}
	if want := []string{coverRetryWarning("example.com/cross/e2e", "TestZero")}; !slices.Equal(rep.Warnings, want) {
		t.Errorf("警告 = %q, want %q", rep.Warnings, want)
	}
}

// TestRunCoverRetryVerdict は、判定がどう変わるかの例です(TestRunAloneCacheTogether の世界)。Pos >→>= を有効にすると
// D が状態を汚し、V は汚れていると落ちます(E は何もしない)。E が測定で落ちると、確かめ直しがなければ(E が単独で
// 落ちる、の形)全テストを一緒に実行し、D が汚した状態で V が落ちて Killed(TestV) です。E が測定の 1 回目だけ落ちた
// なら、確かめ直しで通るので 1 本ずつ単独で実行し、どのテストも単独では通るので Survived です(Killed の意味「通る
// テストのどれかを、変異を有効にして単独で実行すると落ちる」のとおり。遅い道でだけ出ていた Killed が Survived になる)。
func TestRunCoverRetryVerdict(t *testing.T) {
	parallelRun(t)
	world := func(flaky, broken bool) map[string][]*fakeTest {
		return map[string][]*fakeTest{
			"example.com/st": {
				{name: "TestD", covers: []string{"Pos"}, weak: true, dirtiesUnder: []string{"Pos >→>="}},
				{name: "TestE", covers: []string{"Pos"}, weak: true, coverFlaky: flaky, alone: broken},
				{name: "TestV", covers: []string{"Pos"}, weak: true, failsIfDirty: true},
			},
		}
	}
	c := newFakeEnv(t, stateModule, world(true, false))
	c.cacheDir = ""
	rep, got := c.run()
	if r := byName(got)["Pos >→>="]; r.Status != Survived || r.together {
		t.Errorf("Pos >→>=: %s(%s)、一緒 %v; want Survived、false", r.Status, r.KilledBy, r.together)
	}
	if g := c.f.groupLaunches(); len(g) != 0 {
		t.Errorf("一緒に実行した起動 %q, want なし", g)
	}
	if want := []string{coverRetryWarning("example.com/st", "TestE")}; !slices.Equal(rep.Warnings, want) {
		t.Errorf("警告 = %q, want %q", rep.Warnings, want)
	}
	// 確かめ直しでも落ちれば、これまでどおり一緒に実行して Killed(TestV)。
	c = newFakeEnv(t, stateModule, world(false, true))
	c.cacheDir = ""
	_, got = c.run()
	if r := byName(got)["Pos >→>="]; r.Status != Killed || r.KilledBy != "TestV" || !r.together {
		t.Errorf("TestE が確かめ直しでも落ちる: Pos >→>= は %s(%s)、一緒 %v; want Killed(TestV)、true", r.Status, r.KilledBy, r.together)
	}
}

// TestRunCoverRetryLimit は、確かめ直しで通ったテストの起動の上限(testLimit)に、測定の回(落ちた回)と確かめ直しの回の
// 長いほうの時間を使うことを確かめます。確かめ直しの回は負荷がなく短くなりがちで、そのまま使うと上限が縮み、終わる
// はずのものが Timeout になって検出に数えられる(黙って高く出る)ためです。実行の順と速いテストの線引きには、
// 確かめ直しの回の時間を使います(TestB が先に実行される)。
func TestRunCoverRetryLimit(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][0].took = 2 * time.Second                                                        // TestA
	world["example.com/inf"][1].took = time.Second                                                            // TestB の確かめ直しの回
	world["example.com/inf"][1].coverFlaky, world["example.com/inf"][1].coverFlakyTook = true, 10*time.Second // 測定の回
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	_, got := c.run()
	if r := byName(got)["Pos >→<"]; r.Status != Killed || r.KilledBy != "TestB" {
		t.Errorf("Pos >→<: %s(%s), want Killed(TestB)", r.Status, r.KilledBy)
	}
	if l := c.f.launches("Pos >→<"); !slices.Equal(l, []string{"TestB"}) {
		t.Errorf("Pos >→< の起動 %v, want [TestB](確かめ直しの回の時間で速い順に並べ、最初に落ちたところで止める)", l)
	}
	// TestB の起動の上限は 3×10 秒+5 秒(長いほうの 10 秒。確かめ直しの回の 1 秒に並列の数を掛けても 10 秒より短い)。
	want := 3*(10*time.Second) + 5*time.Second
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	for _, run := range c.f.runs {
		if strings.HasPrefix(run.name, "Pos ") && run.limit != want {
			t.Errorf("%s(%s)の上限 %v, want %v(測定の回と確かめ直しの回の長いほう)", run.name, run.tests, run.limit, want)
		}
	}
}
