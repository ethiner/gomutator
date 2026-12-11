package runner

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// このファイルは、カバレッジの測定で落ちたテストの確かめ直しの細かい場合
// (確かめ直したテストの上限と、判定を使い回すときの警告)を確かめるテストです。

// limitsOf は、テスト元 src のテストバイナリで、関数 fn のミュータントを実行した起動の上限を返します。
func (f *fakeToolchain) limitsOf(src, fn string) []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []time.Duration
	for _, r := range f.runs {
		if r.src == src && strings.HasPrefix(r.name, fn+" ") {
			out = append(out, r.limit)
		}
	}
	return out
}

// TestRunCoverRetryLimitQuickFail は、測定の回がすぐ落ちたテスト(落ちた回の時間が短い)でも、上限に負荷の余裕が入る
// ことを確かめます。確かめ直しの回は負荷がない(同時に 1 つだけ)ので、その時間に測定の並列の数を掛けた値を使います。
// 2 回の長いほうだけでは、落ちた回が 0.1 秒、確かめ直しが 3 秒なら 3 秒になり、負荷の下で測ったほかのテストより
// 余裕のない上限になる(偽の Timeout。黙って高く出る)。
func TestRunCoverRetryLimitQuickFail(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][0].took = 2 * time.Second // TestA
	world["example.com/inf"][1].took = 3 * time.Second // TestB の確かめ直しの回
	world["example.com/inf"][1].coverFlaky, world["example.com/inf"][1].coverFlakyTook = true, 100*time.Millisecond
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	cfg := c.config()
	cfg.Parallel = 2
	c.runConfig(cfg)
	// TestB の起動の上限は 3×(3 秒×2)+5 秒(確かめ直しの回の時間に並列の数 2 を掛ける)、TestA は 3×2 秒+5 秒。
	want := map[string]time.Duration{"TestB": 3*(6*time.Second) + 5*time.Second, "TestA": 3*(2*time.Second) + 5*time.Second}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	n := 0
	for _, r := range c.f.runs {
		if r.src != "example.com/inf" || !strings.HasPrefix(r.name, "Pos ") {
			continue
		}
		n++
		if r.limit != want[r.tests] {
			t.Errorf("%s(%s)の上限 %v, want %v", r.name, r.tests, r.limit, want[r.tests])
		}
	}
	if n == 0 {
		t.Fatal("Pos のミュータントを実行していません")
	}
}

// TestRunCoverRetryLimitCross は、--cross-package のほかのテスト元(own でない。上限の下限も測った時間の和)でも、
// 確かめ直したテストの時間に負荷の余裕が入ることを確かめます。e2e の TestZero は測定の回が
// 0.1 秒で落ち、確かめ直しで 3 秒です。b の Pos の >→>= は a.TestSign を通り抜けて e2e で判定します。
func TestRunCoverRetryLimitCross(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	z := c.f.test("example.com/cross/e2e", "TestZero")
	z.took, z.coverFlaky, z.coverFlakyTook = 3*time.Second, true, 100*time.Millisecond
	cfg := c.config("./...")
	cfg.Mutators, cfg.CrossPackage, cfg.Parallel = nil, true, 2
	rep, _ := c.runConfig(cfg)
	checkCross(t, "e2e が測定ですぐ落ちた", rep, crossAll)
	// TestZero の起動の上限は、確かめ直しの回の 3 秒に並列の数 2 を掛けた 6 秒の 3 倍に 5 秒。
	want := 3*(6*time.Second) + 5*time.Second
	limits := c.f.limitsOf("example.com/cross/e2e", "Pos")
	if len(limits) == 0 {
		t.Fatal("e2e で Pos のミュータントを実行していません")
	}
	for _, l := range limits {
		if l != want {
			t.Errorf("e2e での Pos の上限 %v, want %v", l, want)
		}
	}
}

// TestRunCoverRetryWarningStage2 は、確かめ直しで通ったテストで出した判定を、次の回に 2 段目で使い回すとき、その回の
// 測定でテストが一発で通っても、確かめ直しの警告を出し直すことを確かめます。
// 使い回す判定は、揺れたテストで出したものだからです。そのあとの 1 段目でも出します。判定し直したときは出しません。
func TestRunCoverRetryWarningStage2(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].coverFlaky = true // TestB
	c := newFakeEnv(t, infModule, world)
	want := coverRetryWarning("example.com/inf", "TestB")
	if rep, _ := c.run(); !slices.Equal(rep.Warnings, []string{want}) {
		t.Fatalf("1 回目の警告 = %q, want [%q]", rep.Warnings, want)
	}
	// 2 回目: TestB は測定で一発で通る。Neg のファイルだけを変えて 2 段目に入り、Pos の判定は使い回す。
	c.f.test("example.com/inf", "TestB").coverFlaky = false
	c.edit("inf.go", "func Neg(x int) bool { return x < 0 }", "func Neg(x int) bool { return 0 > x }")
	rep, got := c.run()
	if r := byName(got)["Pos >→<"]; !r.Reused {
		t.Fatalf("2 回目: Pos >→< を使い回していません(2 段目の形になっていない)")
	}
	if !slices.Equal(rep.Warnings, []string{want}) {
		t.Errorf("2 回目(2 段目で使い回す)の警告 = %q, want [%q]", rep.Warnings, want)
	}
	if rep, _ := c.run(); !slices.Equal(rep.Warnings, []string{want}) {
		t.Errorf("3 回目(1 段目)の警告 = %q, want [%q]", rep.Warnings, want)
	}
	// 4 回目: Pos を変えて判定し直す(TestB は一発で通る)。警告は出さない。
	c.edit("inf.go", "func Pos(x int) bool { return x > 0 }", "func Pos(x int) bool { return x > 0 && x < 1000 }")
	if rep, _ := c.run(); len(rep.Warnings) != 0 {
		t.Errorf("4 回目(判定し直した)の警告 = %q, want なし", rep.Warnings)
	}
}

// TestRunCoverRetryWarningPartial は、一部のミュータントしか判定しない回(partial。注釈で止めたものがある)のあとも、
// 判定しなかった記録が使ったテストの確かめ直しの警告を、キャッシュに残すことを確かめます。
// 2 回目に Pos を注釈で止めると、Pos の記録は 1 回目のまま残るのに、警告は 2 回目のもの(TestB は一発で通った)で
// 上書きして消していました。3 回目に注釈を外すと、Pos の 1 回目の判定を 2 段目で使い回すのに、揺れたテストで出した
// 判定である警告を出さなかった。判定し直した記録だけが使ったテストの警告は残しません。
func TestRunCoverRetryWarningPartial(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].coverFlaky = true // TestB
	c := newFakeEnv(t, infModule, world)
	want := coverRetryWarning("example.com/inf", "TestB")
	if rep, _ := c.run(); !slices.Equal(rep.Warnings, []string{want}) {
		t.Fatalf("1 回目の警告 = %q, want [%q]", rep.Warnings, want)
	}
	// 2 回目: TestB は測定で一発で通る。Pos を注釈で止め、Neg を変えて判定する。
	c.f.test("example.com/inf", "TestB").coverFlaky = false
	c.edit("inf.go", "func Pos(x int) bool { return x > 0 }", "//gomutator:ignore all テスト\nfunc Pos(x int) bool { return x > 0 }")
	c.edit("inf.go", "func Neg(x int) bool { return x < 0 }", "func Neg(x int) bool { return 0 > x }")
	rep, got := c.run()
	if r := byName(got)["Pos >→<"]; r.Status != Ignored {
		t.Fatalf("2 回目: Pos >→< は %v, want Ignored", r.Status)
	}
	if len(rep.Warnings) != 0 {
		t.Errorf("2 回目(Pos は判定しない)の警告 = %q, want なし", rep.Warnings)
	}
	// 何も変えずにもう一度回すと 1 段目で使い回す。出す警告は 2 回目と同じ(残した警告は、2 段目で判定を使い回す
	// ときだけ出す)。
	if rep, _ := c.run(); len(rep.Warnings) != 0 {
		t.Errorf("2 回目と同じ入力の回(1 段目)の警告 = %q, want なし(2 回目と同じ)", rep.Warnings)
	}
	// 3 回目: 注釈を外す。Pos は 1 回目の判定を 2 段目で使い回すので、警告を出し直す。
	c.edit("inf.go", "//gomutator:ignore all テスト\n", "")
	rep, got = c.run()
	if r := byName(got)["Pos >→<"]; !r.Reused {
		t.Fatalf("3 回目: Pos >→< を使い回していません(2 段目の形になっていない)")
	}
	if !slices.Equal(rep.Warnings, []string{want}) {
		t.Errorf("3 回目(注釈を外して 2 段目で使い回す)の警告 = %q, want [%q]", rep.Warnings, want)
	}
	// 判定し直した記録だけが使ったテストの警告は残さない。1 回目のあと、Neg を注釈で止めて TestB を変えると、Pos は
	// 一発で通る TestB で判定し直し(Pos を変えるとミュータントの Key が変わり、前の記録が別の Key で残るので、
	// テストを変える)、止めた Neg の記録が使うのは TestC だけです。注釈を外して Pos と Neg の記録を 2 段目で使い回す
	// 回に、TestB の警告を出しません(前回の警告を丸ごと残すと出る)。
	world = infWorld()
	world["example.com/inf"][1].coverFlaky = true
	c = newFakeEnv(t, infModule, world)
	c.run()
	c.f.test("example.com/inf", "TestB").coverFlaky = false
	c.edit("inf.go", "func Neg(x int) bool { return x < 0 }", "//gomutator:ignore all テスト\nfunc Neg(x int) bool { return x < 0 }")
	c.edit("inf_test.go", "func TestB(t *testing.T) {}", "func TestB(t *testing.T) { _ = 1 }")
	rep, got = c.run()
	if r := byName(got)["Pos >→<"]; r.Reused || r.Status != Killed {
		t.Fatalf("TestB を変えた回: Pos >→< は %v(使い回し %v), want 判定し直して Killed", r.Status, r.Reused)
	}
	if len(rep.Warnings) != 0 {
		t.Errorf("Pos を判定し直した回の警告 = %q, want なし", rep.Warnings)
	}
	c.edit("inf.go", "//gomutator:ignore all テスト\n", "")
	rep, got = c.run()
	if r := byName(got)["Neg <→>"]; !r.Reused {
		t.Fatalf("注釈を外した回: Neg <→> を使い回していません")
	}
	if len(rep.Warnings) != 0 {
		t.Errorf("注釈を外した回(使い回す判定は、どれも揺れていないテストで出したもの)の警告 = %q, want なし", rep.Warnings)
	}
}
