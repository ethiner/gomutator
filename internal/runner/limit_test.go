package runner

import (
	"fmt"
	"maps"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
)

// このファイルは、時間切れの上限を、起動 1 回で
// 実行するテストから決める形を確かめます。

// limModule は、F を通るテストが 2 本(速い TestFast と遅い TestSlow)のモジュールです。
var limModule = map[string]string{
	"go.mod": "module example.com/lim\n\ngo 1.22\n",
	"lim.go": "package lim\n\nfunc F(x int) bool { return x > 0 }\n",
	"lim_test.go": "package lim\n\nimport \"testing\"\n\n" +
		"func TestFast(t *testing.T) {}\n\nfunc TestSlow(t *testing.T) {}\n",
}

// limWorld は、TestFast(測った時間 1 秒)と TestSlow(10 秒)の世界です。F >→>= はどちらも通り抜け(Survived)、
// F >→< は TestFast を通り抜けて TestSlow で止まらなくなり(Timeout)、ほかは TestFast で落ちます。
func limWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{
		"example.com/lim": {
			{name: "TestFast", covers: []string{"F"}, took: time.Second, survive: []string{"F >→>=", "F >→<"}},
			{name: "TestSlow", covers: []string{"F"}, took: 10 * time.Second, survive: []string{"F >→>="}, hang: []string{"F >→<"}},
		},
	}
}

// launchLimits は、ミュータント(「関数名 元→置換」)の起動ごとの「テスト=上限」を、起動の順に返します。
func (f *fakeToolchain) launchLimits(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.runs {
		fn, rest, _ := strings.Cut(r.name, " ")
		_, op, _ := strings.Cut(rest, ":")
		if fn+" "+op == name {
			out = append(out, fmt.Sprintf("%s=%v", r.tests, r.limit))
		}
	}
	return out
}

// TestRunLimitPerLaunch は、単独の起動の既定の上限が、その起動で実行するテスト 1 本の測った時間 d の 3 倍に 5 秒を
// 足した値であることを確かめます(同じミュータントのほかのテストの時間は入らない)。前は、ミュータントが動かす
// テストの時間の和から決めた 1 つの値(3×(1+10)+5 = 38 秒)を、どの起動にも使っていました。
func TestRunLimitPerLaunch(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, limModule, limWorld())
	c.cacheDir = ""
	_, got := c.run()
	res := byName(got)
	for name, want := range map[string]Status{"F >→>=": Survived, "F >→<": Timeout, "F >→<=": Killed} {
		if r := res[name]; r.Status != want {
			t.Errorf("%s: %s, want %s", name, r.Status, want)
		}
	}
	for name, want := range map[string]string{
		"F >→>=": "[TestFast=8s TestSlow=35s]",
		"F >→<":  "[TestFast=8s TestSlow=35s]",
		"F >→<=": "[TestFast=8s]",
	} {
		if l := fmt.Sprint(c.f.launchLimits(name)); l != want {
			t.Errorf("%s の起動と上限 %s, want %s(テスト 1 本の時間の 3 倍に 5 秒)", name, l, want)
		}
	}
	// --timeout は、どの起動にも同じ値を使う。
	c.f.takeRuns()
	cfg := c.config()
	cfg.Timeout = 30 * time.Second
	c.runConfig(cfg)
	if l := fmt.Sprint(c.f.launchLimits("F >→>=")); l != "[TestFast=30s TestSlow=30s]" {
		t.Errorf("--timeout 30s: F >→>= の起動と上限 %s, want [TestFast=30s TestSlow=30s]", l)
	}
}

// TestRunLimitPerLaunchCache は、Timeout の記録の上限(Entry.Limit と DefaultLimit)が、時間切れになった起動のもので
// あることを、使い回しで確かめます(Entry.WithinLimit は、今回の上限を、記録の起動の上限と比べる)。F >→< は、
// TestFast(上限 8 秒)を通り抜け、TestSlow(上限 35 秒)で時間切れになります。最初の起動の上限を記録すると、
// 実際には 35 秒待ったのに 8 秒しか待っていないことになり、--timeout 20s の回に使い回せず、逆に、--timeout 9s で
// TestSlow を打ち切った記録を、既定の上限(TestSlow には 35 秒で、10 秒で終わる)の回に使い回してしまいます。
func TestRunLimitPerLaunchCache(t *testing.T) {
	parallelRun(t)
	run := func(c *fakeEnv, timeout time.Duration) (*Report, map[string]MutantResult) {
		t.Helper()
		cfg := c.config()
		cfg.Timeout = timeout
		return c.runConfig(cfg)
	}
	t.Run("既定のあとに既定と--timeout", func(t *testing.T) {
		c := newFakeEnv(t, limModule, limWorld())
		if _, got := run(c, 0); byName(got)["F >→<"].Status != Timeout {
			t.Fatalf("1 回目: F >→< は %s, want Timeout", byName(got)["F >→<"].Status)
		}
		// 既定どうしは、記録の既定の上限を今回の値とみなして使い回す。
		rep, _ := run(c, 0)
		expectRuns(t, "2 回目(既定)", rep, 0, 0, 0)
		// 35 秒待って終わらなかったので、20 秒の上限でも終わらない。使い回す。
		rep, _ = run(c, 20*time.Second)
		expectRuns(t, "3 回目(--timeout 20s)", rep, 0, 0, 0)
		// 40 秒は 35 秒より長いので、使い回さずに実行し直す(F >→< だけ)。
		c.f.takeRuns()
		rep, got := run(c, 40*time.Second)
		if rep.TestRuns != 2 || byName(got)["F >→<"].Status != Timeout || byName(got)["F >→<"].Reused {
			t.Errorf("4 回目(--timeout 40s): 起動 %d 回、F >→< は %s(使い回し %v), want 2 回、実行し直した Timeout",
				rep.TestRuns, byName(got)["F >→<"].Status, byName(got)["F >→<"].Reused)
		}
	})
	t.Run("--timeoutのあとに既定", func(t *testing.T) {
		c := newFakeEnv(t, limModule, limWorld())
		// 9 秒では、TestSlow(10 秒)が終わらないので、F >→>= も Timeout になる。
		if _, got := run(c, 9*time.Second); byName(got)["F >→>="].Status != Timeout {
			t.Fatalf("1 回目(--timeout 9s): F >→>= は %s, want Timeout", byName(got)["F >→>="].Status)
		}
		// 既定の上限では、TestSlow の上限は 35 秒で、10 秒で終わる。記録の既定の上限(35 秒)が 9 秒より長いので、
		// 使い回さずに実行し直し、Survived になる。
		_, got := run(c, 0)
		if r := byName(got)["F >→>="]; r.Status != Survived || r.Reused {
			t.Errorf("2 回目(既定): F >→>= は %s(使い回し %v), want 実行し直した Survived", r.Status, r.Reused)
		}
		if r := byName(got)["F >→<"]; r.Status != Timeout || r.Reused {
			t.Errorf("2 回目(既定): F >→< は %s(使い回し %v), want 実行し直した Timeout", r.Status, r.Reused)
		}
	})
}

// TestRunLimitTogether は、自分のテスト元で全テストを一緒に実行する起動の既定の上限が、
// 3 × min(P × T, max(T, S)) + 5 秒であることを確かめます。T は変異なしの全テストを 1 本だけ実行した時間
// (偽の世界では fakeBaselineTime の 0.1 秒)、S は測った全テストの時間の和、P は --parallel です。T は負荷のない
// ときの時間なので、P を掛けて負荷を見込み(同時に P 本動くとき、1 本が使える分は少なくとも 1/P)、前の上限
// 3 × max(T, S) + 5 秒を超えないようにします。
func TestRunLimitTogether(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][0].took = 2 * time.Second // TestA
	world["example.com/inf"][1].took = 3 * time.Second // TestB
	world["example.com/inf"] = append(world["example.com/inf"], &fakeTest{name: "TestAlone", alone: true})
	for _, tc := range []struct {
		parallel int
		timeout  time.Duration
		want     time.Duration
	}{
		{2, 0, 3*200*time.Millisecond + 5*time.Second}, // P × T = 0.2 秒
		{100, 0, 3*5*time.Second + 5*time.Second},      // P × T = 10 秒は S = 5 秒より長いので、前の上限のまま
		{2, 7 * time.Second, 7 * time.Second},          // --timeout が優先
		// 並列を指定しないときも、Run が決めた既定の並列で掛ける(0 のまま渡すと 3T+5 になる)。CPU が 3 つ以下の
		// 機械では既定の並列が 1 になり、0 のまま渡したとき(max(parallel, 1) で 1)と区別できない(CPU が 4 つ以上の
		// 機械では区別できる)
		{0, 0, 3*min(time.Duration(DefaultParallel(runtime.NumCPU()))*100*time.Millisecond, 5*time.Second) + 5*time.Second},
	} {
		c := newFakeEnv(t, infModule, world)
		c.cacheDir = ""
		cfg := c.config()
		cfg.Parallel, cfg.Timeout = tc.parallel, tc.timeout
		c.runConfig(cfg)
		want := fmt.Sprintf("[*=%v]", tc.want)
		if l := fmt.Sprint(c.f.launchLimits("Pos >→<")); l != want {
			t.Errorf("並列 %d、--timeout %v: Pos >→< の起動と上限 %s, want %s", tc.parallel, tc.timeout, l, want)
		}
	}
}

// heavyModule は、F を通るテストが TestHeavy の 1 本のモジュールです。
var heavyModule = map[string]string{
	"go.mod":      "module example.com/lim\n\ngo 1.22\n",
	"lim.go":      "package lim\n\nfunc F(x int) bool { return x > 0 }\n",
	"lim_test.go": "package lim\n\nimport \"testing\"\n\nfunc TestHeavy(t *testing.T) {}\n",
}

// TestRunLimitSwitchBinary は、テスト 1 本の起動の既定の上限が、カバレッジの測定のバイナリで測った時間 d だけで
// なく、判定と同じ切り替え用のバイナリで、変異なしにそのテストだけを実行した時間(記録か単独の確かめ)からも
// 決まることを確かめます。TestHeavy は、測定では 1 秒、計装の入った切り替え用のバイナリ
// では 10 秒かかります(計装の重いテスト)。d だけで決めると上限は 3×1+5 = 8 秒で、変異なしでも終わる起動が
// 時間切れになり、確かめが弱くて生き残る F >→>= が Timeout(検出)に化けます。上限は 3×10+5 = 35 秒で、
// F >→>= は Survived、止まらなくなる F >→< は Timeout、ほかは Killed のままです(前の上限と同じ判定)。
func TestRunLimitSwitchBinary(t *testing.T) {
	parallelRun(t)
	for _, tc := range []struct {
		name              string
		noInf, recordFail bool
		recordTook        time.Duration
	}{
		{"記録の時間", false, false, 0},
		{"単独の確かめの時間(記録が落ちた)", false, true, 0},
		{"単独の確かめの時間(--no-infection)", true, false, 0},
		// 記録のモードは 40 秒かかるが、自分のテスト元なので、変異なしの全テストの時間 T(10 秒)で抑える
		{"記録のモードが重い", false, false, 40 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world := map[string][]*fakeTest{"example.com/lim": {
				{name: "TestHeavy", covers: []string{"F"}, took: time.Second, runTook: 10 * time.Second,
					survive: []string{"F >→>="}, hang: []string{"F >→<"}, recordFail: tc.recordFail, recordTook: tc.recordTook},
			}}
			c := newFakeEnv(t, heavyModule, world)
			c.cacheDir = ""
			cfg := c.config()
			cfg.NoInfection = tc.noInf
			_, got := c.runConfig(cfg)
			res := byName(got)
			for name, want := range map[string]Status{"F >→>=": Survived, "F >→<": Timeout, "F >→<=": Killed} {
				if r := res[name]; r.Status != want {
					t.Errorf("%s: %s, want %s", name, r.Status, want)
				}
			}
			for _, name := range []string{"F >→>=", "F >→<", "F >→<="} {
				if l := fmt.Sprint(c.f.launchLimits(name)); l != "[TestHeavy=35s]" {
					t.Errorf("%s の起動と上限 %s, want [TestHeavy=35s](切り替え用のバイナリの 10 秒の 3 倍に 5 秒。記録のモードが重くても、自分のテスト元では T の 10 秒で抑える)", name, l)
				}
			}
		})
	}
}

// TestRunLimitSwitchBinaryCross は、ほかのパッケージのテスト元(--cross-package)のテスト 1 本の起動でも、上限の下限に
// 切り替え用のバイナリの時間を使うことを確かめます。a.TestSign は、測定では 1 秒、切り替え用のバイナリでは 10 秒、
// 記録のモードでは 40 秒です。b.Pos の >→>= は a.TestSign を通り抜けるので、a の起動が時間切れに化けずに終わり、
// e2e.TestZero で落ちます(d だけで決めると、a の起動の上限は 8 秒で、Timeout になって e2e まで進まない)。ほかの
// テスト元では、全テストの変異なしの実行をしたかどうかが Run の組み立てで変わるので、記録の時間を T で抑えず、
// 上限は 3×40+5 = 125 秒です。
func TestRunLimitSwitchBinaryCross(t *testing.T) {
	parallelRun(t)
	world := crossWorld()
	world["example.com/cross/a"][0].took = time.Second
	world["example.com/cross/a"][0].runTook = 10 * time.Second
	world["example.com/cross/a"][0].recordTook = 40 * time.Second
	c := newFakeEnv(t, crossModule, world)
	c.f.list = memoList(realToolchain{}.listDeps) // テスト元とリンク先は go list から決める(newCrossEnv と同じ)
	rep, _ := c.runConfig(c.crossConfig(true, "./..."))
	var r MutantResult
	for _, x := range rep.Results {
		if crossKey(x) == "b/Pos:>→>=" {
			r = x
		}
	}
	if r.Status != Killed || r.KilledBy != "example.com/cross/e2e.TestZero" {
		t.Errorf("b.Pos >→>=: %s(%s), want Killed(e2e.TestZero)", r.Status, r.KilledBy)
	}
	if l := fmt.Sprint(c.f.launchLimits("Pos >→>=")); !strings.HasPrefix(l, "[TestSign=2m5s ") {
		t.Errorf("Pos >→>= の起動と上限 %s, want a.TestSign は 125 秒(記録のモードの 40 秒の 3 倍に 5 秒。ほかのテスト元は T で抑えない)", l)
	}
}

// TestRunLimitCrossTogether は、ほかのパッケージのテスト元(--cross-package)で全テストを一緒に実行する起動の上限に、
// 変異なしの全テストの時間 T を使うことを確かめます。e2e(テストファイルだけの
// パッケージで、自分のテスト元にならない)の TestZero は単独で落ちる(soloBroken)ので、e2e の単位は一緒の起動です。
// TestZero は、測定では 1 秒、切り替え用のバイナリでは 10 秒です。b.Pos の >→>= はどのテストでも生き残るので、
// 本当の判定は Survived です。測った全テストの時間の和 S(1.01 秒)だけで決めると、上限は 8.03 秒で、変異なしでも
// 10 秒かかる一緒の起動が Timeout に化けます。一緒の起動の前には全テストの変異なしの実行が必ず通っているので、
// 上限は 3 × max(S, T) + 5 = 35 秒です。
func TestRunLimitCrossTogether(t *testing.T) {
	parallelRun(t)
	world := crossWorld()
	z := world["example.com/cross/e2e"][0]
	z.took, z.runTook, z.soloBroken = time.Second, 10*time.Second, true
	z.survive = []string{"example.com/cross/b.Pos >→>="}
	// soloBroken は 1 本だけの実行で落ちるので、e2e の全テストの実行が 2 本になるよう、軽いテストを足す
	world["example.com/cross/e2e"] = append(world["example.com/cross/e2e"], &fakeTest{name: "TestLight",
		covers: []string{"example.com/cross/b.Pos"}, took: 10 * time.Millisecond, survive: []string{"example.com/cross/b.Pos >→>="}})
	mod := maps.Clone(crossModule)
	mod["e2e/e2e_test.go"] += "\nfunc TestLight(t *testing.T) {}\n"
	c := newFakeEnv(t, mod, world)
	c.f.list = memoList(realToolchain{}.listDeps) // テスト元とリンク先は go list から決める(newCrossEnv と同じ)
	rep, _ := c.runConfig(c.crossConfig(true, "./..."))
	var r MutantResult
	for _, x := range rep.Results {
		if crossKey(x) == "b/Pos:>→>=" {
			r = x
		}
	}
	if r.Status != Survived {
		t.Errorf("b.Pos >→>=: %s(%s), want Survived(e2e の一緒の起動が時間切れに化けない)", r.Status, r.KilledBy)
	}
	if l := fmt.Sprint(c.f.launchLimits("Pos >→>=")); !strings.HasSuffix(l, " *=35s]") {
		t.Errorf("Pos >→>= の起動と上限 %s, want e2e の一緒の起動は 35 秒(T の 10 秒の 3 倍に 5 秒)", l)
	}
}

// TestSwitchTook は、テスト 1 本の起動の上限の下限に使う時間が、切り替え用のバイナリで変異なしに通った回(記録の
// 通った回と、単独の確かめで通った回)のうち、いちばん短いものであることを確かめます。落ちた回の時間は使いません。
func TestSwitchTook(t *testing.T) {
	rec := &testRecord{}
	rec.runs[0], rec.took[0] = recordSet{}, 4*time.Second
	rec.took[1] = time.Second // 落ちた回(runs は nil)
	rec.runs[2], rec.took[2] = recordSet{}, 6*time.Second
	s := &testSource{cov: &coverage.Map{Tests: []string{"TestA"}, Durations: map[string]time.Duration{"TestA": time.Second}},
		rec: map[string]*testRecord{"TestA": rec}}
	if got, want := s.switchTook("TestA"), 4*time.Second; got != want {
		t.Errorf("記録だけ: %v, want %v(通った回のいちばん短いもの)", got, want)
	}
	if got, want := testLimit(s, "TestA", false), 3*4*time.Second+5*time.Second; got != want {
		t.Errorf("上限: %v, want %v(測った 1 秒より長い 4 秒の 3 倍に 5 秒)", got, want)
	}
	if got, want := testLimit(s, "TestA", true), 3*4*time.Second+5*time.Second; got != want {
		t.Errorf("自分のテスト元で T がない: %v, want %v(T で抑えない)", got, want)
	}
	s.baselined, s.took = true, 3*time.Second
	if got, want := testLimit(s, "TestA", true), 3*3*time.Second+5*time.Second; got != want {
		t.Errorf("自分のテスト元で T が 3 秒: %v, want %v(4 秒を T の 3 秒で抑える)", got, want)
	}
	if got, want := testLimit(s, "TestA", false), 3*4*time.Second+5*time.Second; got != want {
		t.Errorf("ほかのテスト元で T が 3 秒: %v, want %v(ほかのテスト元は T で抑えない)", got, want)
	}
	s.took = 500 * time.Millisecond
	if got, want := testLimit(s, "TestA", true), 3*time.Second+5*time.Second; got != want {
		t.Errorf("自分のテスト元で T が測った時間より短い: %v, want %v(測った 1 秒は下回らない)", got, want)
	}
	s.baselined, s.took = false, 0
	s.alone, s.aloneTook = map[string]bool{"TestA": false}, map[string]time.Duration{"TestA": 2 * time.Second}
	if got, want := s.switchTook("TestA"), 4*time.Second; got != want {
		t.Errorf("単独の確かめが落ちた: %v, want %v(落ちた確かめは使わない)", got, want)
	}
	s.alone["TestA"] = true
	if got, want := s.switchTook("TestA"), 2*time.Second; got != want {
		t.Errorf("単独の確かめも通った: %v, want %v", got, want)
	}
	if got, want := (&testSource{cov: s.cov}).switchTook("TestA"), time.Duration(0); got != want {
		t.Errorf("記録も確かめもない: %v, want 0", got)
	}
}
