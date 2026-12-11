package runner

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// このファイルは、判定もテストを 1 本ずつ単独で実行する形を、
// 偽の toolchain の記録で確かめます。

// launches は、ミュータント(「関数名 元→置換」)の起動ごとのテストを、起動の順に返します。
func (f *fakeToolchain) launches(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.runs {
		fn, rest, _ := strings.Cut(r.name, " ")
		_, op, _ := strings.Cut(rest, ":")
		if fn+" "+op == name {
			out = append(out, r.tests)
		}
	}
	return out
}

// cancelWorld は、絞った組の確かめのあとも残った穴の形です。Pos >→>= を有効にすると D が状態を汚し、
// 感染しない E が戻し、V は汚れていると落ちます。宣言の順に全部を一緒に実行すると E が戻すので通り、感染した
// {D, V} だけを一緒に実行すると落ちます(変異なしの {D, V} は通るので、絞った組の確かめでは見つからない)。
// 単独で実行すれば、どのテストも通ります。
func cancelWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{
		"example.com/st": {
			{name: "TestD", covers: []string{"Pos"}, weak: true, dirtiesUnder: []string{"Pos >→>="}},
			{name: "TestE", covers: []string{"Pos"}, weak: true, cleans: true, uninfected: []string{"Pos >→>="}},
			{name: "TestV", covers: []string{"Pos"}, weak: true, failsIfDirty: true},
		},
	}
}

// TestRunAloneCancelHole は、感染しないテストが変異の効き目を打ち消していた形で、Killed にしないことを確かめます
// (前の形では、絞った組 {D, V} で落ち、変異なしの確かめは通るので Killed になっていた。高く出る向き)。どの起動も
// テスト 1 本だけで、既定と --no-infection で同じ判定です。
func TestRunAloneCancelHole(t *testing.T) {
	parallelRun(t)
	for _, noInf := range []bool{false, true} {
		c := newFakeEnv(t, stateModule, cancelWorld())
		c.cacheDir = ""
		cfg := c.config()
		cfg.NoInfection = noInf
		_, got := c.runConfig(cfg)
		r := byName(got)["Pos >→>="]
		if r.Status != Survived {
			t.Errorf("--no-infection %v: Pos >→>= は %s(%s), want Survived", noInf, r.Status, r.KilledBy)
		}
		c.f.mu.Lock()
		for _, run := range c.f.runs {
			if strings.Contains(run.tests, ",") || run.tests == "*" {
				t.Errorf("--no-infection %v: %s をテスト %q と一緒に実行しました(1 本ずつのはず)", noInf, run.name, run.tests)
			}
		}
		c.f.mu.Unlock()
		if !noInf {
			if l := c.f.launches("Pos >→>="); !slices.Equal(l, []string{"TestD", "TestV"}) {
				t.Errorf("Pos >→>= の起動 %v, want [TestD TestV](感染しない TestE は実行しない)", l)
			}
			if !r.Narrowed || r.Uninfected {
				t.Errorf("Pos >→>=: Narrowed %v、Uninfected %v; want true、false", r.Narrowed, r.Uninfected)
			}
		}
	}
}

// fastModule は、F を 3 本のテストが通るモジュールです。
var fastModule = map[string]string{
	"go.mod": "module example.com/fast\n\ngo 1.22\n",
	"f.go":   "package fast\n\nfunc F(x int) bool { return x > 0 }\n",
	"f_test.go": "package fast\n\nimport \"testing\"\n\nfunc TestASlow(t *testing.T) {}\n\nfunc TestBMid(t *testing.T) {}\n\n" +
		"func TestCFast(t *testing.T) {}\n",
}

// TestRunAloneFastestFirst は、感染したテストを、測った時間の短い順に(名前の順ではなく)1 本ずつ実行し、最初に
// 落ちたところで止めることと、起動ごとの上限が、その起動で実行するテスト 1 本の時間から決まることを確かめます
// (2026-12-12 までは、絞る前の単位で決めた 1 つの値)。
func TestRunAloneFastestFirst(t *testing.T) {
	parallelRun(t)
	world := map[string][]*fakeTest{
		"example.com/fast": {
			// TestASlow と TestCFast は >→>= 以外を検出し、TestBMid はどれも検出しない。
			{name: "TestASlow", covers: []string{"F"}, took: 3 * time.Second, survive: []string{"F >→>="}},
			{name: "TestBMid", covers: []string{"F"}, took: 2 * time.Second, weak: true},
			{name: "TestCFast", covers: []string{"F"}, took: time.Second, survive: []string{"F >→>="}},
		},
	}
	c := newFakeEnv(t, fastModule, world)
	c.cacheDir = ""
	_, got := c.run()
	res := byName(got)
	if r := res["F >→<"]; r.Status != Killed || r.KilledBy != "TestCFast" {
		t.Errorf("F >→<: %s(%s), want Killed(TestCFast)", r.Status, r.KilledBy)
	}
	if l := c.f.launches("F >→<"); !slices.Equal(l, []string{"TestCFast"}) {
		t.Errorf("F >→< の起動 %v, want [TestCFast](速いテストで落ちたら止める)", l)
	}
	if r := res["F >→>="]; r.Status != Survived {
		t.Errorf("F >→>=: %s, want Survived", r.Status)
	}
	if l := c.f.launches("F >→>="); !slices.Equal(l, []string{"TestCFast", "TestBMid", "TestASlow"}) {
		t.Errorf("F >→>= の起動 %v, want [TestCFast TestBMid TestASlow](速い順に全部)", l)
	}
	// 上限は、起動で実行するテストの時間の 3 倍に 5 秒(単位の 3 本の合計 6 秒からは決めない)。
	want := map[string]time.Duration{"TestCFast": 8 * time.Second, "TestBMid": 11 * time.Second, "TestASlow": 14 * time.Second}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	for _, run := range c.f.runs {
		if run.limit != want[run.tests] {
			t.Errorf("%s(%s)の上限 %v, want %v(テスト 1 本の時間の 3 倍に 5 秒)", run.name, run.tests, run.limit, want[run.tests])
		}
	}
}

// TestRunAloneRecordFailChecked は、記録が落ちたテストを、変異なしで単独に 1 回確かめてから、単独で判定に使うことを
// 確かめます。
func TestRunAloneRecordFailChecked(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].recordFail = true // TestB
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	rep, got := c.run()
	if r := byName(got)["Pos >→<"]; r.Status != Killed || r.KilledBy != "TestB" {
		t.Errorf("Pos >→<: %s(%s), want Killed(TestB)", r.Status, r.KilledBy)
	}
	checks := 0
	c.f.mu.Lock()
	for _, b := range c.f.baselines {
		if b.args == "-test.run=^(TestB)$" {
			checks++
		}
	}
	for _, run := range c.f.runs {
		if strings.Contains(run.tests, ",") || run.tests == "*" {
			t.Errorf("%s をテスト %q と一緒に実行しました(1 本ずつのはず)", run.name, run.tests)
		}
	}
	c.f.mu.Unlock()
	if checks != 1 || rep.AloneChecks != 1 {
		t.Errorf("TestB の単独の確かめ %d 回、Report.AloneChecks %d 回, want 1 回と 1 回", checks, rep.AloneChecks)
	}
}

// TestRunAloneSoloBroken は、記録が取れず、変異なしの単独の確かめでも落ちるテストを使う単位を、テスト元の全テストを
// 1 つのプロセスで一緒に実行して判定し、警告を出すことを確かめます(単独で落ちるテストと同じ扱い)。
// そのテストを使わない単位は、単独のままです。
func TestRunAloneSoloBroken(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].soloBroken = true // TestB: 単独でだけ落ちる
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	rep, got := c.run()
	res := byName(got)
	if r := res["Pos >→<"]; r.Status != Killed || r.KilledBy != "TestB" {
		t.Errorf("Pos >→<: %s(%s), want Killed(TestB)", r.Status, r.KilledBy)
	}
	if l := c.f.launches("Pos >→<"); !slices.Equal(l, []string{"*"}) {
		t.Errorf("Pos >→< の起動 %v, want [*](全テストを一緒に 1 回)", l)
	}
	if r := res["Pos >→<"]; r.Narrowed {
		t.Errorf("Pos >→<: 一緒に実行したのに Narrowed")
	}
	if l := c.f.launches("Neg <→>"); !slices.Equal(l, []string{"TestC"}) {
		t.Errorf("Neg <→> の起動 %v, want [TestC](TestB を使わない単位は単独のまま)", l)
	}
	if want := aloneFailureWarning("example.com/inf", "TestB", false); !slices.Equal(rep.Warnings, []string{want}) {
		t.Errorf("警告 = %q, want %q", rep.Warnings, want)
	}
}

// TestRunAloneSoloBrokenOnly は、単独で不安定なテストだけが通るミュータントを、変異と関係なく Killed にしないことを
// 確かめます(一緒に実行する組をそのテストだけにすると、変異なしの単独の確かめで落ちたのと
// 同じ起動になる)。全テストを一緒に実行するので、変異なしの全テストの実行で裏付けられます。
func TestRunAloneSoloBrokenOnly(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][2].soloBroken = true // TestC: 単独でだけ落ちる
	world["example.com/inf"][2].weak = true       // Neg のどのミュータントも検出しない
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	_, got := c.run()
	for name, r := range byName(got) {
		if strings.HasPrefix(name, "Neg ") && r.Status != Survived {
			t.Errorf("%s: %s(%s), want Survived(TestC は単独でだけ落ち、変異を検出しない)", name, r.Status, r.KilledBy)
		}
	}
}

// TestRunAloneCacheTogether は、全テストを一緒に実行して出した判定を、単独で判定する回で使い回さないことを確かめます
// (Killed の意味が違う。キャッシュありと --no-cache が一致する)。TestE が単独で落ちる
// あいだは、全テストを一緒に実行し、Pos >→>= で D が汚した状態で V が落ちて Killed(TestV)です。TestE を直すと
// 単独で実行し、どのテストも単独では通るので Survived です。
func TestRunAloneCacheTogether(t *testing.T) {
	parallelRun(t)
	world := func(broken bool) map[string][]*fakeTest {
		return map[string][]*fakeTest{
			"example.com/st": {
				{name: "TestD", covers: []string{"Pos"}, weak: true, dirtiesUnder: []string{"Pos >→>="}},
				{name: "TestE", covers: []string{"Pos"}, weak: true, alone: broken},
				{name: "TestV", covers: []string{"Pos"}, weak: true, failsIfDirty: true},
			},
		}
	}
	c := newFakeEnv(t, stateModule, world(true))
	_, got := c.run()
	if r := byName(got)["Pos >→>="]; r.Status != Killed || r.KilledBy != "TestV" {
		t.Fatalf("TestE が単独で落ちる: Pos >→>= は %s(%s), want Killed(TestV)(全テストを一緒に実行する)", r.Status, r.KilledBy)
	}
	// TestE の関数だけを直す(TestD と TestV の内容は変わらないので、2 段目で Killed(TestV) を使い回せる形)。
	c.f.test("example.com/st", "TestE").alone = false
	c.edit("st_test.go", "func TestE(t *testing.T) {}", "func TestE(t *testing.T) { _ = 1 }")
	_, cached := c.run()
	fresh := newFakeEnv(t, stateModule, world(false))
	fresh.cacheDir = ""
	_, want := fresh.run()
	if g, w := byName(cached)["Pos >→>="], byName(want)["Pos >→>="]; g.Status != w.Status || g.Status != Survived {
		t.Errorf("TestE を直したあと: キャッシュあり %s(%s、使い回し %v)、--no-cache %s; want どちらも Survived",
			g.Status, g.KilledBy, g.Reused, w.Status)
	}
}

// TestRunAloneIsolatedFailureSource は、単独で落ちるテストのあるテスト元では、前と同じく全テストを 1 つのプロセスで
// 一緒に実行し、記録も単独の確かめもしないことを確かめます。
func TestRunAloneIsolatedFailureSource(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"] = append(world["example.com/inf"], &fakeTest{name: "TestAlone", alone: true})
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	rep, got := c.run()
	if r := byName(got)["Pos >→<"]; r.Status != Killed || r.KilledBy != "TestB" {
		t.Errorf("Pos >→<: %s(%s), want Killed(TestB)", r.Status, r.KilledBy)
	}
	if l := c.f.launches("Pos >→<"); !slices.Equal(l, []string{"*"}) {
		t.Errorf("Pos >→< の起動 %v, want [*](全テストを一緒に)", l)
	}
	if rep.RecordRuns != 0 || rep.AloneChecks != 0 {
		t.Errorf("記録 %d 回、単独の確かめ %d 回, want 0 と 0", rep.RecordRuns, rep.AloneChecks)
	}
}

// TestRunAloneNoInfection は、--no-infection で、通るテストを全部、変異なしの単独の確かめのあと、1 本ずつ単独で
// 実行することを確かめます。記録はしません。
func TestRunAloneNoInfection(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].uninfected = []string{"Pos >→<"} // 記録しないので効かない
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	cfg := c.config()
	cfg.NoInfection = true
	rep, got := c.runConfig(cfg)
	if r := byName(got)["Pos >→<"]; r.Status != Killed || r.KilledBy != "TestB" || r.Narrowed {
		t.Errorf("Pos >→<: %s(%s)、Narrowed %v, want Killed(TestB)、false", r.Status, r.KilledBy, r.Narrowed)
	}
	if l := c.f.launches("Pos >→<"); !slices.Equal(l, []string{"TestA", "TestB"}) {
		t.Errorf("Pos >→< の起動 %v, want [TestA TestB](全部を 1 本ずつ)", l)
	}
	if rep.RecordRuns != 0 || rep.AloneChecks != 3 {
		t.Errorf("記録 %d 回、単独の確かめ %d 回, want 0 と 3(テストごとに 1 回)", rep.RecordRuns, rep.AloneChecks)
	}
}

// TestRunAloneKilledByLaunched は、単独の起動で落ちたら、出力の最初の「--- FAIL:」の名前によらず、実行したテストを
// KilledBy にすることを確かめます(テストが起動した子プロセスの go test の出力が混ざると、
// 別のテストの名前が出る)。
func TestRunAloneKilledByLaunched(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].failName = "TestChild" // TestB が落ちると、子プロセスの TestChild の失敗が先に出る
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	_, got := c.run()
	if r := byName(got)["Pos >→<"]; r.Status != Killed || r.KilledBy != "TestB" {
		t.Errorf("Pos >→<: %s(%s), want Killed(TestB)", r.Status, r.KilledBy)
	}
}
