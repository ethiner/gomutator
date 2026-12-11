package runner

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/ethiner/gomutator/internal/diff"
)

// ignoreModule は、注釈で変異を止めるテストのモジュールです。
var ignoreModule = map[string]string{
	"go.mod": "module example.com/ig\n\ngo 1.22\n",
	"a.go": `package ig

func IsAdult(age int) bool { return age >= 18 }

func Discount(total int) int {
	if total >= 10000 {
		return total - total/10
	}
	return total
}
`,
	"a_test.go": "package ig\n\nimport \"testing\"\n\nfunc TestIsAdult(t *testing.T) {}\n\nfunc TestDiscount(t *testing.T) {}\n",
}

func ignoreWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{"example.com/ig": {
		{name: "TestIsAdult", covers: []string{"IsAdult"}, survive: []string{"IsAdult >=→>"}},
		{name: "TestDiscount", covers: []string{"Discount"}},
	}}
}

// TestRunIgnore は、注釈(コメントだけの変更)を足すと、そのミュータントを判定せずに Ignored と理由で出し、スコアから
// 除くことを確かめます。コメントはパッケージのハッシュにも ScopeHash にも入らないので、ほかのミュータントは 1 段目で
// 使い回します。注釈を外すと、前の記録(併合して残したもの)を使い回し、Ignored は残りません。
// --mutators で絞ると、それだけでパッケージを併合するので、すべての mutator で回します。
func TestRunIgnore(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, ignoreModule, ignoreWorld())
	run := func() (*Report, map[string]MutantResult) {
		t.Helper()
		cfg := c.config()
		cfg.Mutators = nil
		return c.runConfig(cfg)
	}

	// IsAdult は ROR 5 と ZERO 1、Discount は COND 2、ROR 5、AOR 2、ZERO 2。
	rep, first := run()
	if len(first) != 17 || rep.Count(Survived) != 1 || rep.Count(Ignored) != 0 {
		t.Fatalf("1 回目: 結果 %d 個、Survived %d、Ignored %d; want 17、1、0", len(first), rep.Count(Survived), rep.Count(Ignored))
	}
	c.f.takeRuns()

	// 注釈を足す(コメントだけ)。IsAdult の 6 個は Ignored になり、Discount は 1 段目で使い回す。
	const directive = " //gomutator:ignore all 境界の 18 は仕様で決まっていない"
	c.edit("a.go", "return age >= 18 }", "return age >= 18 }"+directive)
	for _, step := range []string{"注釈を足した", "そのまま"} {
		rep, got := run()
		expectRuns(t, step, rep, 0, 0, 0)
		c.expectRan(step, got)
		if len(got) != 17 || rep.Total != 17 || rep.Count(Ignored) != 6 || rep.Reused != 11 {
			t.Errorf("%s: 結果 %d 個、全体 %d、Ignored %d、使い回し %d; want 17、17、6、11", step, len(got), rep.Total, rep.Count(Ignored), rep.Reused)
		}
		for _, r := range got {
			ignored := strings.HasSuffix(r.Scope, "IsAdult")
			if ignored != (r.Status == Ignored) || ignored && (r.Reason != "境界の 18 は仕様で決まっていない" || r.Reused || len(r.Tests) != 0) {
				t.Errorf("%s: %s: %s、理由 %q、使い回し %v、テスト %v", step, fakeRunName(r), r.Status, r.Reason, r.Reused, r.Tests)
			}
		}
		if score, detected, scored := rep.Score(); score != 100 || detected != 11 || scored != 11 {
			t.Errorf("%s: スコア %.1f(%d / %d), want 100(11 / 11。Ignored は除く)", step, score, detected, scored)
		}
		if len(rep.Warnings) != 0 {
			t.Errorf("%s: 警告 %q", step, rep.Warnings)
		}
	}

	// 注釈を外すと、前の記録を 1 段目で使い回す(注釈のあいだも併合して残した)。
	c.edit("a.go", directive, "")
	rep, got := run()
	expectRuns(t, "注釈を外した", rep, 0, 0, 0)
	sameStatus(t, "注釈を外した", first, got)
	if rep.Count(Ignored) != 0 || rep.Reused != 17 {
		t.Errorf("注釈を外した: Ignored %d、使い回し %d; want 0 と 17", rep.Count(Ignored), rep.Reused)
	}

	// 書き方の誤りは警告にして、止めない。警告はキャッシュに残さないので、直したら 1 段目でも出ない。
	c.edit("a.go", "return age >= 18 }", "return age >= 18 } //gomutator:ignore ROR")
	rep, got = run()
	if rep.Count(Ignored) != 0 || !slices.ContainsFunc(rep.Warnings, func(w string) bool {
		return strings.HasPrefix(w, "a.go:3: //gomutator:ignore に理由がありません")
	}) {
		t.Errorf("理由のない注釈: Ignored %d、警告 %q", rep.Count(Ignored), rep.Warnings)
	}
	sameStatus(t, "理由のない注釈", first, got)
	c.edit("a.go", "//gomutator:ignore ROR", "//gomutator:ignore ROR 理由")
	if rep, _ := run(); len(rep.Warnings) != 0 || rep.Count(Ignored) != 5 {
		t.Errorf("直した: 警告 %q、Ignored %d; want なしと 5", rep.Warnings, rep.Count(Ignored))
	}

	// 置換に絞ると、その置換だけを止め、同じ場所のほかの置換は判定に残す(ここではコメントだけの変更なので、
	// 前の記録を使い回す)。
	c.edit("a.go", "//gomutator:ignore ROR 理由", "//gomutator:ignore ROR:> 18 歳ちょうどの扱いは決まっていない")
	rep, got = run()
	expectRuns(t, "置換に絞った", rep, 0, 0, 0)
	if len(got) != 17 || rep.Count(Ignored) != 1 || rep.Count(Survived) != 0 || rep.Reused != 16 || len(rep.Warnings) != 0 {
		t.Errorf("置換に絞った: 結果 %d 個、Ignored %d、Survived %d、使い回し %d、警告 %q; want 17、1、0、16、なし",
			len(got), rep.Count(Ignored), rep.Count(Survived), rep.Reused, rep.Warnings)
	}
	for _, r := range got {
		if r.Status == Ignored && fakeRunName(r) != "IsAdult 3:>=→>" {
			t.Errorf("置換に絞った: %s を止めました", fakeRunName(r))
		}
	}
}

// TestRunIgnoreScopeChange は、注釈を付けたまま止めた関数のコードを変え、そのあとで注釈を外すと、止めていたあいだに
// 併合して残した古い記録(ScopeHash が違う)を使わず、判定し直すことを確かめます。
func TestRunIgnoreScopeChange(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, ignoreModule, ignoreWorld())
	run := func() (*Report, map[string]MutantResult) {
		t.Helper()
		cfg := c.config()
		cfg.Mutators = nil
		return c.runConfig(cfg)
	}
	rep, first := run()
	if len(first) != 17 || rep.Count(Survived) != 1 {
		t.Fatalf("1 回目: 結果 %d 個、Survived %d; want 17 と 1", len(first), rep.Count(Survived))
	}
	c.f.takeRuns()

	// IsAdult の ROR を止めたまま、IsAdult のコードを変える。ROR の 5 個は判定せず(古い記録は併合して残る)、
	// ZERO の 1 個だけを判定し直す。
	c.edit("a.go", "return age >= 18 }", "return age >= 20 } //gomutator:ignore ROR 境界は仕様で決まっていない")
	rep, got := run()
	if runs := c.f.takeRuns(); len(runs) != 1 || !strings.HasPrefix(runs[0], "IsAdult ") {
		t.Errorf("止めたまま変えた: 実行したミュータント %q; want IsAdult の ZERO の 1 個", runs)
	}
	if rep.Count(Ignored) != 5 || rep.Reused != 11 {
		t.Errorf("止めたまま変えた: Ignored %d、使い回し %d; want 5 と 11", rep.Count(Ignored), rep.Reused)
	}

	// 注釈を外すと、ROR の 5 個は、ScopeHash の違う古い記録を使わずに判定する。
	c.edit("a.go", " //gomutator:ignore ROR 境界は仕様で決まっていない", "")
	rep, got = run()
	var want []string
	for _, r := range got {
		if r.Mutator == "ROR" && strings.HasSuffix(r.Scope, "IsAdult") {
			want = append(want, fakeRunName(r))
			if r.Reused {
				t.Errorf("注釈を外した: %s に古い記録を使いました", fakeRunName(r))
			}
		}
	}
	slices.Sort(want)
	if runs := c.f.takeRuns(); len(want) != 5 || !slices.Equal(runs, want) {
		t.Errorf("注釈を外した: 実行したミュータント %q; want %q(IsAdult の ROR の 5 個)", runs, want)
	}
	if rep.Count(Ignored) != 0 || rep.Reused != 12 || rep.Count(Survived) != 1 {
		t.Errorf("注釈を外した: Ignored %d、使い回し %d、Survived %d; want 0、12、1", rep.Count(Ignored), rep.Reused, rep.Count(Survived))
	}
}

// TestRunIgnoreFirst は、前回の記録がないときも、止めたミュータントは実行せず、残りだけを判定することを確かめます。
// 止めたミュータントしかないパッケージは、ビルドもしません。
func TestRunIgnoreFirst(t *testing.T) {
	parallelRun(t)
	module := map[string]string{}
	for k, v := range ignoreModule {
		module[k] = v
	}
	module["a.go"] = strings.Replace(module["a.go"], "func IsAdult", "//gomutator:ignore all テスト\nfunc IsAdult", 1)
	module["sub/b.go"] = "//gomutator:file-ignore all 全部止める\npackage sub\n\nfunc F(a int) bool { return a > 0 }\n"
	module["sub/b_test.go"] = "package sub\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) {}\n"
	world := ignoreWorld()
	world["example.com/ig/sub"] = []*fakeTest{{name: "TestF", covers: []string{"F"}}}
	c := newFakeEnv(t, module, world)
	rep, got := c.run()
	c.expectRan("1 回目", got, "Discount")
	if rep.Count(Ignored) != 10 || rep.Count(Killed) != 5 || rep.Total != 15 {
		t.Errorf("Ignored %d、Killed %d、全体 %d; want 10、5、15", rep.Count(Ignored), rep.Count(Killed), rep.Total)
	}
	if rep.Builds != 1 || rep.CoverBuilds != 1 {
		t.Errorf("ビルド %d 回(カバレッジ用 %d 回), want 1 と 1(sub はビルドしない)", rep.Builds, rep.CoverBuilds)
	}

	// dry-run でも、止めたものを Ignored と理由で出す。
	cfg := c.config()
	cfg.DryRun = true
	rep, got = c.runConfig(cfg)
	if rep.Count(Ignored) != 10 || rep.Count(Pending) != 5 || rep.Total != 15 {
		t.Errorf("dry-run: Ignored %d、Pending %d、全体 %d; want 10、5、15", rep.Count(Ignored), rep.Count(Pending), rep.Total)
	}
	for _, r := range got {
		if r.Status == Ignored && r.Reason == "" {
			t.Errorf("dry-run: %s の理由がありません", fakeRunName(r))
		}
	}
}

// TestRunIgnoreSince は、--since で、変更と交差しない止めたミュータントを出さないことを確かめます。git は本物です。
func TestRunIgnoreSince(t *testing.T) {
	parallelRun(t)
	c := fakeSinceRepo(t) // IsAdult の行を変えた
	c.edit("sample.go", "func Clamp(", "//gomutator:ignore ROR コミットしていない注釈\nfunc Clamp(")
	c.edit("sample.go", "// 編集\n", "//gomutator:ignore ROR >= の境界\n")
	for _, dry := range []bool{false, true} {
		cfg := c.config()
		cfg.DryRun, cfg.Since = dry, "HEAD"
		rep, got := c.runConfig(cfg)
		// Clamp の行は、注釈の行を足しただけで、ミュータントのある行は変わっていない。
		if len(got) != 5 || rep.Count(Ignored) != 5 {
			t.Errorf("dry-run %v: 結果 %d 個、Ignored %d; want 5 と 5", dry, len(got), rep.Count(Ignored))
		}
		for _, r := range got {
			if r.Scope != "func IsAdult" || r.Reason != ">= の境界" {
				t.Errorf("dry-run %v: %s を出しました(理由 %q)", dry, fakeRunName(r), r.Reason)
			}
		}
	}
}

// TestRunSinceDiffOnce は、--since の変更範囲を、止めたミュータントと判定するミュータントとで 1 回だけ求めることを
// 確かめます(2 回求めると、そのあいだに作業ツリーが変わったときに選び方がずれる)。
// diffChanged を差し替えるので、並列にしません(並列のテストは、並列でないテストが終わってから動く)。
func TestRunSinceDiffOnce(t *testing.T) {
	c := fakeSinceRepo(t)
	c.edit("sample.go", "// 編集\n", "//gomutator:ignore ROR >= の境界\n")
	orig := diffChanged
	t.Cleanup(func() { diffChanged = orig })
	calls := 0
	diffChanged = func(ctx context.Context, dir, ref string) (*diff.Changes, error) {
		calls++
		return orig(ctx, dir, ref)
	}
	for _, dry := range []bool{false, true} {
		calls = 0
		cfg := c.config()
		cfg.DryRun, cfg.Since = dry, "HEAD"
		if rep, _ := c.runConfig(cfg); rep.Count(Ignored) != 5 {
			t.Errorf("dry-run %v: Ignored %d; want 5", dry, rep.Count(Ignored))
		}
		if calls != 1 {
			t.Errorf("dry-run %v: 変更範囲を %d 回求めました; want 1", dry, calls)
		}
	}
}
