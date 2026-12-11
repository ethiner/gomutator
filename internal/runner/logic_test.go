package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/instrument"
)

// このファイルのテストは、判断のロジックを偽の toolchain(fake_test.go)で確かめます。
// go コマンドもテストバイナリも起動しません(git は本物です。パッケージの読み込みは srcload_test.go)。

// fakeEnv は、偽の toolchain でモジュールを判定する環境です。
type fakeEnv struct {
	t        *testing.T
	dir      string
	cacheDir string // 空ならキャッシュを使わない
	f        *fakeToolchain
}

func newFakeEnv(t *testing.T, module map[string]string, world map[string][]*fakeTest) *fakeEnv {
	t.Helper()
	c := &fakeEnv{t: t, dir: t.TempDir(), cacheDir: filepath.Join(t.TempDir(), ".gomutator"), f: newFake(world)}
	writeModule(t, c.dir, module)
	return c
}

// config は、この環境で Run に渡す設定です(ROR だけ)。
func (c *fakeEnv) config(patterns ...string) Config {
	return Config{Mutators: rorOnly, Dir: c.dir, Patterns: patterns, CacheDir: c.cacheDir, ToolVersion: "test", tools: c.f}
}

func (c *fakeEnv) runConfig(cfg Config) (*Report, map[string]MutantResult) {
	c.t.Helper()
	rep, err := Run(context.Background(), cfg)
	if err != nil {
		c.t.Fatal(err)
	}
	got := map[string]MutantResult{}
	for _, r := range rep.Results {
		got[r.Key] = r
	}
	return rep, got
}

func (c *fakeEnv) run(patterns ...string) (*Report, map[string]MutantResult) {
	c.t.Helper()
	return c.runConfig(c.config(patterns...))
}

func (c *fakeEnv) edit(name, old, new string) {
	c.t.Helper()
	editFile(c.t, c.dir, name, old, new)
}

// expectRan は、前回からあとに実行したミュータントが、results のうち関数 funcs にあって
// NoCoverage と CompileError でないものとちょうど同じであることを確かめます。funcs が空なら何も実行していないはずです。
func (c *fakeEnv) expectRan(step string, results map[string]MutantResult, funcs ...string) {
	c.t.Helper()
	var want []string
	for _, r := range results {
		fn := r.Scope[strings.LastIndex(r.Scope, " ")+1:]
		if slices.Contains(funcs, fn) && r.Status != NoCoverage && r.Status != CompileError {
			want = append(want, fakeRunName(r))
		}
	}
	slices.Sort(want)
	if got := c.f.takeRuns(); !slices.Equal(got, want) {
		c.t.Errorf("%s: 実行したミュータント = %q, want %q", step, got, want)
	}
}

func fakeRunName(r MutantResult) string {
	return r.Scope[strings.LastIndex(r.Scope, " ")+1:] + " " + key(r)
}

// cacheWorld は cacheModule のテストの世界です。判定は、本物のテストで手で導いたものと同じにしています。
func cacheWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{
		"example.com/cm": {
			{name: "TestIsAdult", covers: []string{"IsAdult"}, survive: []string{"IsAdult >=→>"}},
			{name: "TestDiscount", covers: []string{"Discount"}, survive: []string{"Discount >=→=="}},
			// Steps(5): i <= n でも 3 のまま。i != n は止まらない。
			{name: "TestSteps", covers: []string{"Steps"}, survive: []string{"Steps <→<="}, hang: []string{"Steps <→!="}},
		},
		"example.com/cm/sub": {
			{name: "TestAdult", covers: []string{"Adult"}, survive: []string{"Adult <→<="}},
		},
	}
}

// TestRunCache は、前回の結果をどこまで使い回すかを、編集を重ねながら確かめます。
// go list は本物です(sub は cm を import するので、cm がテストだけの依存でないことを、本物の出力で確かめる)。
func TestRunCache(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	c.f.list = realToolchain{}.listDeps

	// 1 回目: 全部を判定する。
	rep1, first := c.run()
	if len(first) != 30 {
		t.Fatalf("ミュータントの数 = %d, want 30(cm 5 か所、sub 1 か所)", len(first))
	}
	for _, st := range []Status{Killed, Survived, Timeout, NoCoverage} {
		if rep1.Count(st) == 0 {
			t.Errorf("1 回目: %s が 1 つもありません", st)
		}
	}
	if rep1.Reused != 0 {
		t.Errorf("1 回目: 使い回し = %d, want 0", rep1.Reused)
	}
	c.expectRan("1 回目", first, "IsAdult", "Discount", "Steps", "Adult")
	if _, err := os.Stat(filepath.Join(c.cacheDir, cache.FileName)); err != nil {
		t.Fatalf("スナップショットがありません: %v", err)
	}
	if _, err := os.Stat(filepath.Join(c.cacheDir, ".gitignore")); err != nil {
		t.Errorf("キャッシュの .gitignore がありません: %v", err)
	}

	// 2 回目: 何も変えなければ、何もビルドも実行もしない。
	rep, got := c.run()
	expectRuns(t, "2 回目", rep, 0, 0, 0)
	c.expectRan("2 回目", got)
	sameStatus(t, "2 回目", first, got)
	if rep1.Count(CompileError) != 0 || rep.Reused != len(first) {
		t.Errorf("2 回目: 使い回し = %d、1 回目の CompileError = %d, want %d と 0", rep.Reused, rep1.Count(CompileError), len(first))
	}

	// コメントと空行を足し、IsAdult を別のファイルへ移しても、何も実行しない。行番号は新しくなる。
	c.edit("a.go", "package cm\n", "// Package cm はテスト用です。\npackage cm\n\n\n")
	c.edit("a.go", "func IsAdult(age int) bool { return age >= 18 }\n", "")
	if err := os.WriteFile(filepath.Join(c.dir, "b.go"), []byte("package cm\n\n// IsAdult は移しました。\nfunc IsAdult(age int) bool {\n\treturn age >= 18\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, got = c.run()
	expectRuns(t, "移動のあと", rep, 0, 0, 0)
	c.expectRan("移動のあと", got)
	sameStatus(t, "移動のあと", first, got)
	for _, r := range got {
		if strings.HasSuffix(r.Scope, " IsAdult") && (filepath.Base(r.File) != "b.go" || r.Pos.Line != 5) {
			t.Errorf("移動のあと: IsAdult の位置 = %s:%d, want b.go:5", filepath.Base(r.File), r.Pos.Line)
		}
	}

	// 関数を 1 つ編集すると、その関数の 5 個だけを実行する。sub は cm を import しているので
	// カバレッジは測り直すが、結果は使い回す。
	c.edit("a.go", "return total - total/10\n", "return total - total/10 + 0\n")
	rep, got = c.run()
	expectRuns(t, "Discount の編集", rep, 1, 2, 5)
	c.expectRan("Discount の編集", got, "Discount")
	sameStatus(t, "Discount の編集", first, got)
	if r, n := countReused(got, "Discount"); r != 0 || n != 5 {
		t.Errorf("Discount の編集: Discount の使い回し %d / %d, want 0 / 5", r, n)
	}

	// テストを編集すると、そのテストが通るミュータントだけを実行する。
	c.edit("a_test.go", "if !IsAdult(20) || IsAdult(10) {", "if !IsAdult(20) || IsAdult(10) || !IsAdult(18) {")
	c.f.test("example.com/cm", "TestIsAdult").survive = nil // 18 歳を試したので全部殺す
	rep, got = c.run()
	expectRuns(t, "TestIsAdult の編集", rep, 1, 1, 5)
	c.expectRan("TestIsAdult の編集", got, "IsAdult")
	sameStatus(t, "TestIsAdult の編集", first, got, "IsAdult")
	for _, r := range got {
		if strings.HasSuffix(r.Scope, " IsAdult") && r.Status != Killed {
			t.Errorf("TestIsAdult の編集: IsAdult %s: %s, 18 歳を試したので全部 Killed のはず", key(r), r.Status)
		}
	}
	afterTestEdit := got

	// テストを足すと、新しいテストが通る位置(NoCoverage だった Unused)だけを実行する。
	c.edit("a_test.go", "func TestSteps(", "func TestUnused(t *testing.T) {\n\tif !Unused(2, 1) || Unused(1, 2) || Unused(1, 1) {\n\t\tt.Error(\"Unused\")\n\t}\n}\n\nfunc TestSteps(")
	cm := c.f.pkgs["example.com/cm"]
	cm.tests = slices.Insert(cm.tests, 2, &fakeTest{name: "TestUnused", covers: []string{"Unused"}})
	rep, got = c.run()
	expectRuns(t, "テストの追加", rep, 1, 1, 5)
	c.expectRan("テストの追加", got, "Unused")
	sameStatus(t, "テストの追加", afterTestEdit, got, "Unused")
	for _, r := range got {
		if strings.HasSuffix(r.Scope, " Unused") && (r.Status == NoCoverage || r.Reused) {
			t.Errorf("テストの追加: Unused %s: %s(使い回し=%v), 実行するはず", key(r), r.Status, r.Reused)
		}
	}
	afterAdd := got

	// 一部のパッケージだけを実行しても、ほかのパッケージの記録は消えない。
	_, got = c.run("./sub")
	if len(got) != 5 {
		t.Errorf("sub だけ: ミュータントの数 = %d, want 5", len(got))
	}
	c.expectRan("sub だけ", got)
	// sub だけのときは cm を読み込まないので、sub のパッケージのハッシュが変わり、カバレッジは測り直す。
	rep, got = c.run()
	if rep.Builds != 0 || rep.TestRuns != 0 {
		t.Errorf("sub だけのあと: ビルド %d 回、実行 %d 回, want どちらも 0", rep.Builds, rep.TestRuns)
	}
	c.expectRan("sub だけのあと", got)
	sameStatus(t, "sub だけのあと", afterAdd, got)

	// go.mod を変えると、全部を無効にする。実行しないのは、どのテストも通らない F の 5 個(NoCoverage)だけ。
	c.edit("go.mod", "go 1.22\n", "go 1.22\n\n// 変更\n")
	rep, got = c.run()
	if rep.Reused != 0 || rep.Count(NoCoverage) != 5 {
		t.Errorf("go.mod の変更: 使い回し = %d、NoCoverage = %d, want 0 と 5", rep.Reused, rep.Count(NoCoverage))
	}
	c.expectRan("go.mod の変更", got, "IsAdult", "Discount", "Unused", "Steps", "Adult")
}

// TestRunCacheBroken は、壊れたスナップショットを空として扱うことを確かめます。
func TestRunCacheBroken(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/br\n\ngo 1.22\n",
		"a.go":      "package br\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package br\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {\n\tif !Less(1, 2) {\n\t\tt.Fatal()\n\t}\n}\n",
	}, map[string][]*fakeTest{"example.com/br": {{name: "TestLess", covers: []string{"Less"}}}})
	if err := os.MkdirAll(c.cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.cacheDir, cache.FileName), []byte("{壊れている"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, _ := c.run()
	if rep.Reused != 0 || rep.TestRuns != 5 {
		t.Errorf("使い回し %d、実行 %d 回, want 0 と 5", rep.Reused, rep.TestRuns)
	}
	rep, _ = c.run()
	if rep.Reused != 5 || rep.TestRuns != 0 {
		t.Errorf("2 回目: 使い回し %d、実行 %d 回, want 5 と 0", rep.Reused, rep.TestRuns)
	}
}

// TestRunCachePosOnlyEdit は、違いが AST の位置のフィールドがあるかないかにしか出ない書き換え
// (f(xs...) と f(xs)、type T int と type T = int)で、前回の結果を使い回さないことを確かめます。
// どちらの書き換えでもテストが失敗するようになるので、2 回目は変異なしの実行で止まるはずです。
func TestRunCachePosOnlyEdit(t *testing.T) {
	t.Parallel()
	module := map[string]string{
		"go.mod": "module example.com/po\n\ngo 1.22\n",
		"a.go": `package po

import "fmt"

type T int

func count(xs ...any) int { return len(xs) }

func Count(xs ...any) int {
	if len(xs) == 0 {
		return -1
	}
	return count(xs...)
}

func Name() string { return fmt.Sprintf("%T", T(0)) }
`,
		"a_test.go": `package po

import "testing"

func TestCount(t *testing.T) {
	if Count() != -1 || Count(1, 2) != 2 {
		t.Error(Count(1, 2))
	}
}

func TestName(t *testing.T) {
	if Name() != "po.T" {
		t.Error(Name())
	}
}
`,
	}
	for name, edit := range map[string]struct {
		old, new string
		broken   string // 書き換えで失敗するようになるテスト
	}{
		"可変長の引数の展開": {"count(xs...)", "count(xs)", "TestCount"},
		"定義と別名":     {"type T int", "type T = int", "TestName"},
	} {
		t.Run(name, func(t *testing.T) {
			parallelRun(t)
			c := newFakeEnv(t, module, map[string][]*fakeTest{"example.com/po": {
				// len(xs) <= 0 は、Count() と Count(1, 2) では結果が同じ。Survived があるので、
				// 実行するテストが変わると使い回さない(Killed は、殺したテストが同じなら使い回す)。
				{name: "TestCount", covers: []string{"Count", "count"}, survive: []string{"Count ==→<="}},
				{name: "TestName", covers: []string{"Name"}},
			}})
			c.run()
			c.edit("a.go", edit.old, edit.new)
			c.f.test("example.com/po", edit.broken).broken = true
			rep, err := Run(context.Background(), c.config())
			if err == nil {
				t.Fatalf("書き換えたあとの実行が成功しました(使い回し %d 個、ビルド %d 回)。変異なしでテストが失敗するはず", rep.Reused, rep.Builds)
			}
			if !strings.Contains(err.Error(), "変異なしでテストが失敗しました") {
				t.Errorf("err = %v, want 変異なしの失敗", err)
			}
		})
	}
}

// depsWorld は depsModule のテストの世界です。
func depsWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{"example.com/dl": {
		{name: "TestOver", covers: []string{"Over"}},
		{name: "TestUnder", covers: []string{"Under"}},
	}}
}

// TestRunCacheDeps は、テストだけが import するパッケージや go:embed のファイルを変えたら、
// 前回の結果を使わずに実行し直すこと、NoReuse で全部やり直すことを確かめます。go list は本物です。
func TestRunCacheDeps(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, depsModule, depsWorld())
	c.f.list = realToolchain{}.listDeps
	const all = 10 // Over と Under の 2 か所 × 5

	rep, _ := c.run()
	expectRuns(t, "1 回目", rep, 1, 1, all)
	rep, _ = c.run()
	expectRuns(t, "2 回目", rep, 0, 0, 0)

	// テストだけが import する testutil を変えると、テストがすべて変わったとみなして実行し直す。
	c.edit("testutil/u.go", "\tt.Helper()\n", "\tt.Helper()\n\t_ = 1\n")
	rep, _ = c.run()
	expectRuns(t, "testutil の変更", rep, 1, 1, all)
	if rep.Reused != 0 {
		t.Errorf("testutil の変更: 使い回し = %d, want 0", rep.Reused)
	}
	rep, _ = c.run()
	expectRuns(t, "testutil の変更のあと", rep, 0, 0, 0)

	// go:embed で埋め込むファイルを変えても、実行し直す。
	c.edit("limit.txt", "abc", "abcd")
	rep, _ = c.run()
	expectRuns(t, "limit.txt の変更", rep, 1, 1, all)
	if rep.Reused != 0 {
		t.Errorf("limit.txt の変更: 使い回し = %d, want 0", rep.Reused)
	}

	// NoReuse では、前回の結果を使わずに全部やり直し、結果は保存し直す。
	cfg := c.config()
	cfg.NoReuse = true
	rep, _ = c.runConfig(cfg)
	expectRuns(t, "NoReuse", rep, 1, 1, all)
	rep, _ = c.run()
	expectRuns(t, "NoReuse のあと", rep, 0, 0, 0)
}

// TestRunCacheDepsVariant は、testutil が対象のパッケージを import し、外部テストから使われる場合
// (go list が「testutil [p.test]」という変種しか出さない場合)でも、testutil の変更を追うことを
// 確かめます。testutil を含まないパターン(.)で実行します。go list は本物です。
func TestRunCacheDepsVariant(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod":        "module example.com/vr\n\ngo 1.22\n",
		"a.go":          "package vr\n\nfunc Under(n int) bool { return n < 100 }\n",
		"a_test.go":     "package vr\n\nimport \"testing\"\n\nfunc TestIn(t *testing.T) {}\n",
		"x_test.go":     "package vr_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/vr\"\n\t\"example.com/vr/testutil\"\n)\n\nfunc TestX(t *testing.T) { testutil.Check(t, vr.Under(1) && !vr.Under(200)) }\n",
		"testutil/u.go": "package testutil\n\nimport (\n\t\"testing\"\n\n\t\"example.com/vr\"\n)\n\nfunc Check(t *testing.T, ok bool) {\n\t_ = vr.Under(1)\n\tif !ok {\n\t\tt.Fatal()\n\t}\n}\n\n// Small はテストがないので NoCoverage になる。\nfunc Small(n int) bool { return n < 3 }\n",
	}, map[string][]*fakeTest{"example.com/vr": {{name: "TestIn"}, {name: "TestX", covers: []string{"Under"}}}})
	c.f.list = realToolchain{}.listDeps
	rep, _ := c.run(".")
	expectRuns(t, "1 回目", rep, 1, 1, 5)
	rep, _ = c.run(".")
	expectRuns(t, "2 回目", rep, 0, 0, 0)
	c.edit("testutil/u.go", "\t_ = vr.Under(1)\n", "\t_ = vr.Under(2)\n")
	rep, _ = c.run(".")
	expectRuns(t, "testutil の変更", rep, 1, 1, 5)

	// NoReuse で一部のパッケージ(vr)だけをやり直しても、ほかのパッケージ(testutil)の記録は消えない。
	c.run("./...")
	cfg := c.config(".")
	cfg.NoReuse = true
	c.runConfig(cfg)
	rep, _ = c.run("./...")
	expectRuns(t, "NoReuse で vr だけのあと", rep, 0, 0, 0)
	if rep.Reused != 10 {
		t.Errorf("NoReuse で vr だけのあと: 使い回し = %d, want 10(vr と testutil の 5 個ずつ)", rep.Reused)
	}
}

// TestRunCacheChain は、import が 2 段以上つながる奥のパッケージを変えたとき、手前のパッケージ(dd)が
// 1 段目で前回の結果を使い回さないことを確かめます(chainModule)。
//   - 奥のコード(d)を変えると、dd はカバレッジを測り直す。判定は、通るテストが変わったものだけを実行する
//     (直接 import する先を変えたときと同じ)。d をテストだけの依存に数えないので、ほかは使い回す。
//   - 奥のテストだけの依存(helper/base)を変えると、dd のテストがすべて変わったとみなし、全部実行し直す。
//   - 奥のテスト(d_test.go)だけを変えても、dd は何もしない。
//   - 奥のコードが go:embed で埋め込むファイル(d/unit.txt)を変えると、奥のコードを変えたときと同じく、
//     dd はカバレッジを測り直す。
//
// go list は本物です(テストだけの依存を go list -deps の推移的な Deps から、go:embed のファイルを
// EmbedFiles から見つけるため)。
func TestRunCacheChain(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, chainModule, map[string][]*fakeTest{
		"example.com/dd":   {{name: "TestFit", covers: []string{"Fit"}}},
		"example.com/dd/d": {{name: "TestLimit", covers: []string{"Limit"}}},
	})
	c.f.list = realToolchain{}.listDeps

	_, got := c.run()
	c.expectRan("1 回目", got, "Fit", "Other")
	if n := len(got); n != 10 {
		t.Fatalf("ミュータントの数 = %d, want 10(Fit と Other の 1 か所ずつ × 5)", n)
	}
	rep, got := c.run()
	expectRuns(t, "2 回目", rep, 0, 0, 0)
	c.expectRan("2 回目", got)

	c.edit("d/d_test.go", "Limit() <= 0", "Limit() < 1")
	rep, got = c.run()
	expectRuns(t, "d のテストの変更", rep, 0, 0, 0) // d にはミュータントがない
	c.expectRan("d のテストの変更", got)

	// d の上限を上げると、TestFit が Other まで進むようになる。dd は d を直接 import しないが、
	// カバレッジを測り直して、NoCoverage だった Other を実行する。
	c.edit("d/d.go", "return 10", "return 100")
	c.f.test("example.com/dd", "TestFit").covers = []string{"Fit", "Other"}
	rep, got = c.run()
	expectRuns(t, "d の変更", rep, 1, 1, 5)
	c.expectRan("d の変更", got, "Other")

	// 埋め込むファイルを変えると、TestFit が Other まで進まなくなる。dd はカバレッジを測り直し、Other は
	// NoCoverage に戻る(実行はしない)。
	c.edit("d/unit.txt", "個", "本")
	c.f.test("example.com/dd", "TestFit").covers = []string{"Fit"}
	rep, got = c.run()
	expectRuns(t, "d/unit.txt の変更", rep, 0, 1, 0)
	for _, r := range got {
		if strings.HasSuffix(r.Scope, " Other") && r.Status != NoCoverage {
			t.Errorf("d/unit.txt の変更: Other %s: %s, want NoCoverage", key(r), r.Status)
		}
	}

	c.edit("helper/base/base.go", `t.Fatal("失敗")`, `t.Fatal("失敗しました")`)
	rep, got = c.run()
	c.expectRan("helper/base の変更", got, "Fit", "Other")
	if rep.Reused != 0 {
		t.Errorf("helper/base の変更: 使い回し = %d, want 0", rep.Reused)
	}
}

// fitToggle は、chainModule と replaceModule で、奥のパッケージを編集して TestFit が Other まで進むかを
// 切り替え、手前の dd(rp)がカバレッジを測り直したことを確かめます。Other まで進むようになったら Other の
// 5 個だけを実行し、進まなくなったら実行せずに Other を NoCoverage に戻します。どちらでも Fit は使い回します。
// 測り直さずに前回の結果を使い回すと、ビルドもカバレッジの測定もしません(0、0、0)。
func (c *fakeEnv) fitToggle(pkg, step, file, old, new string, reachOther bool, patterns ...string) {
	c.t.Helper()
	c.edit(file, old, new)
	covers := []string{"Fit"}
	if reachOther {
		covers = []string{"Fit", "Other"}
	}
	c.f.test(pkg, "TestFit").covers = covers
	rep, got := c.run(patterns...)
	if reachOther {
		expectRuns(c.t, step, rep, 1, 1, 5)
		c.expectRan(step, got, "Other")
		return
	}
	expectRuns(c.t, step, rep, 0, 1, 0)
	for _, r := range got {
		if strings.HasSuffix(r.Scope, " Other") && r.Status != NoCoverage {
			c.t.Errorf("%s: Other %s: %s, want NoCoverage", step, key(r), r.Status)
		}
	}
}

// TestRunCacheUnloaded は、今回読み込んでいない import 先(対象にしなかったメインモジュールのパッケージ)を
// 変えたとき、手前のパッケージが前回の結果をそのまま使い回さないことを確かめます。
//   - 「.」だけ: dd が直接 import する b、その奥の c と d は、どれも読み込まない。
//   - 「. ./c」: c は読み込むが、読み込んでいない b の奥にあるので、import をたどる連鎖では届かない。
func TestRunCacheUnloaded(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, chainModule, map[string][]*fakeTest{
		"example.com/dd": {{name: "TestFit", covers: []string{"Fit"}}},
	})
	c.f.list = realToolchain{}.listDeps

	c.run(".")
	c.f.takeRuns()
	c.fitToggle("example.com/dd", "「.」で b の変更", "b/b.go", "min(n, c.Cap())", "min(n, 10*c.Cap())", true, ".")
	c.fitToggle("example.com/dd", "「.」で c の変更", "c/c.go", "2 * d.Limit()", "d.Limit()", false, ".")
	c.fitToggle("example.com/dd", "「.」で d の変更", "d/d.go", "return 10", "return 100", true, ".")

	// 読み込むパッケージを変えても、ファイルが同じなら使い回す(c にはミュータントがない)。
	rep, got := c.run(".", "./c")
	expectRuns(t, "「. ./c」の 1 回目", rep, 0, 0, 0)
	c.expectRan("「. ./c」の 1 回目", got)
	c.fitToggle("example.com/dd", "「. ./c」で c の変更", "c/c.go", "d.Limit()", "d.Limit() / 100", false, ".", "./c")
	c.fitToggle("example.com/dd", "「. ./c」で b の変更", "b/b.go", "10*c.Cap()", "1000*c.Cap()", true, ".", "./c")
}

// TestRunCacheReplace は、replace で指すローカルのモジュールを変えたとき、手前のパッケージが前回の結果を
// そのまま使い回さないことを確かめます。go.sum は変わらず、./... にも入らないモジュールです。
// 偽の読み込みはほかのモジュールを import できないので、本物の読み込みを使います。
func TestRunCacheReplace(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, replaceModule, map[string][]*fakeTest{
		"example.com/rp": {{name: "TestFit", covers: []string{"Fit"}}},
	})
	c.f.list = realToolchain{}.listDeps
	c.f.loader = instrument.Load

	_, got := c.run()
	if n := len(got); n != 10 {
		t.Fatalf("ミュータントの数 = %d, want 10(Fit と Other の 1 か所ずつ × 5)", n)
	}
	c.f.takeRuns()
	rep, got := c.run()
	expectRuns(t, "2 回目", rep, 0, 0, 0)
	c.expectRan("2 回目", got)

	c.fitToggle("example.com/rp", "lib/inner の変更", "lib/inner/inner.go", "return 20", "return 200", true)
	// go の行を下げると、lib のコードの言語の版が変わる(for の変数の扱いなど)。メインの go.mod は変わらない
	// (メインの go の行を超えて上げるときは、メインの go.mod も上げないと go list が失敗するので、go.mod で追える)。
	// テストだけが import する lib/check も同じモジュールなので、テストも変わったとみなし、Fit も実行し直す。
	c.edit("lib/go.mod", "go 1.22", "go 1.21")
	c.f.test("example.com/rp", "TestFit").covers = []string{"Fit"}
	rep, got = c.run()
	expectRuns(t, "lib/go.mod の変更", rep, 1, 1, 5)
	c.expectRan("lib/go.mod の変更", got, "Fit")

	c.edit("lib/check/check.go", `t.Fatal("失敗")`, `t.Fatal("失敗しました")`)
	rep, got = c.run()
	c.expectRan("lib/check の変更", got, "Fit")
	if rep.Reused != 0 {
		t.Errorf("lib/check の変更: 使い回し = %d, want 0", rep.Reused)
	}
}

// TestRunCacheReplaceVendor は、replace で指すローカルのモジュールを vendor に入れたモジュールで、キャッシュを
// 使えることを確かめます。vendor ではビルドが vendor の写しを使うので、写しの変更で測り直し、元のディレクトリの
// 変更では使い回します。go list は vendor のとき Module.GoMod を空にします(読むと止まる)。
func TestRunCacheReplaceVendor(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, replaceModule, map[string][]*fakeTest{
		"example.com/rp": {{name: "TestFit", covers: []string{"Fit"}}},
	})
	c.f.list = realToolchain{}.listDeps
	c.f.loader = instrument.Load
	cmd := exec.Command("go", "mod", "vendor")
	cmd.Dir = c.dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go mod vendor: %v\n%s", err, out)
	}

	if _, got := c.run(); len(got) != 10 {
		t.Fatalf("ミュータントの数 = %d, want 10", len(got))
	}
	c.f.takeRuns()
	c.edit("lib/inner/inner.go", "return 20", "return 200")
	rep, got := c.run()
	expectRuns(t, "vendor の外の lib/inner の変更", rep, 0, 0, 0)
	c.expectRan("vendor の外の lib/inner の変更", got)
	c.fitToggle("example.com/rp", "vendor の lib/inner の変更", "vendor/example.com/lib/inner/inner.go", "return 20", "return 200", true)
}

// TestRunCacheWorkspace は、go.work で使うもう 1 つのモジュール b のコードと、その go.mod の go の行を
// 変えたとき、前回の結果をそのまま使い回さないことを確かめます。メインの go.mod は変わりません。
// b を読み込まないときは、連鎖が届かない依存として、読み込むときは、import 先のコードの部分として伝わります
// (ワークスペースでは go.mod を環境のキーに入れない)。
func TestRunCacheWorkspace(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, workspaceModule, map[string][]*fakeTest{
		"example.com/ws": {{name: "TestFit", covers: []string{"Fit"}}},
	})
	c.f.list = realToolchain{}.listDeps
	c.f.loader = instrument.Load
	work := filepath.Join(c.dir, "go.work")
	c.f.env = func(context.Context, string) (map[string]string, error) {
		return map[string]string{"GOVERSION": "go1.fake", "GOWORK": work}, nil
	}

	if _, got := c.run(); len(got) != 10 {
		t.Fatalf("ミュータントの数 = %d, want 10", len(got))
	}
	c.f.takeRuns()
	c.fitToggle("example.com/ws", "b の変更", "b/b.go", "min(n, 20)", "min(n, 200)", true)
	c.fitToggle("example.com/ws", "b/go.mod の変更", "b/go.mod", "go 1.21", "go 1.22", false)
	c.run(".", "./b")
	c.f.takeRuns()
	c.fitToggle("example.com/ws", "b も読み込んで b/go.mod の変更", "b/go.mod", "go 1.22", "go 1.21", false, ".", "./b")
}

// TestRunCacheImportPath は、import のパスだけを変えたとき(宣言の AST は同じ)、前回の結果を
// 使い回さないことを確かめます。math/rand と math/rand/v2 はどちらもパッケージ名が rand で、Float64 を持ちます。
// 標準ライブラリは import 先のハッシュに入らないので、import の行のハッシュだけが変化を拾います。
func TestRunCacheImportPath(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod": "module example.com/ip\n\ngo 1.22\n",
		"a.go": `package ip

import "math/rand"

func Draw(n int) int {
	if rand.Float64() < 0.5 {
		return n
	}
	return Flip(n)
}

func Flip(n int) int {
	if n > 0 {
		return -n
	}
	return n
}
`,
		"a_test.go": "package ip\n\nimport \"testing\"\n\nfunc TestDraw(t *testing.T) { _ = Draw(1) }\n",
	}, map[string][]*fakeTest{"example.com/ip": {{name: "TestDraw", covers: []string{"Draw"}}}})

	c.run()
	c.f.takeRuns()
	// v2 に替えると乱数の列が変わり、TestDraw が Flip まで進む(テストの世界でそう決める)。
	c.edit("a.go", `import "math/rand"`, `import "math/rand/v2"`)
	c.f.test("example.com/ip", "TestDraw").covers = []string{"Draw", "Flip"}
	rep, got := c.run()
	expectRuns(t, "import の変更", rep, 1, 1, 5)
	c.expectRan("import の変更", got, "Flip")
}

// TestRunStopsPrefetch は、Run がキャッシュの準備の前にエラーで戻るとき、読み込みと同時に走らせた
// go list を取り消してから戻ることを確かめます(取り消さないと、終わらない go list を待ち続ける)。
func TestRunStopsPrefetch(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	c.f.list = func(ctx context.Context, _ string, _ []string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	cfg := c.config()
	cfg.Mutators = []string{"NOPE"}
	done := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), cfg)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("不明な mutator でエラーにならなかった")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run が戻らない。go list を取り消していない")
	}
}

// TestRunCacheToolUnreadable は、gomutator の実行ファイルを読めないときに、警告を出して、
// 前回の結果を使わず保存もせずに、判定は最後まで続けることを確かめます。
// cache.ToolID を差し替えるので、t.Parallel にしません。
func TestRunCacheToolUnreadable(t *testing.T) {
	orig := cache.ToolID
	cache.ToolID = func() (string, error) { return "", errors.New("読めない") }
	t.Cleanup(func() { cache.ToolID = orig })

	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/tu\n\ngo 1.22\n",
		"a.go":      "package tu\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package tu\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {\n\tif !Less(1, 2) {\n\t\tt.Fatal()\n\t}\n}\n",
	}, map[string][]*fakeTest{"example.com/tu": {{name: "TestLess", covers: []string{"Less"}}}})
	for i := range 2 {
		rep, _ := c.run()
		if rep.TestRuns != 5 || rep.Reused != 0 {
			t.Errorf("%d 回目: 実行 %d 回、使い回し %d, want 5 と 0", i+1, rep.TestRuns, rep.Reused)
		}
		if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "実行ファイルを読めない") {
			t.Errorf("%d 回目: 警告 = %q", i+1, rep.Warnings)
		}
	}
	if _, err := os.Stat(c.cacheDir); !os.IsNotExist(err) {
		t.Errorf("キャッシュのディレクトリが作られました: %v", err)
	}
}

// TestRunCacheTimeoutLimit は、Timeout の結果を、今回の上限のほうが長ければ使い回さないことを確かめます。
// 上限を 1ns にすると、偽のテストバイナリはどれも上限までに終わらないので、実行したものはすべて Timeout になります。
func TestRunCacheTimeoutLimit(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/tl\n\ngo 1.22\n",
		"a.go":      "package tl\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package tl\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {\n\tif !Less(1, 2) || Less(2, 1) {\n\t\tt.Fatal()\n\t}\n}\n",
	}, map[string][]*fakeTest{"example.com/tl": {{name: "TestLess", covers: []string{"Less"}}}})
	run := func(timeout time.Duration) *Report {
		t.Helper()
		cfg := c.config()
		cfg.Timeout = timeout
		rep, _ := c.runConfig(cfg)
		return rep
	}
	if rep := run(time.Nanosecond); rep.Count(Timeout) != 5 {
		t.Fatalf("1 回目: Timeout %d 個, want 5", rep.Count(Timeout))
	}
	// 同じ上限なら、使い回す。3 回目は、2 回目に使い回して保存し直した記録にも上限が残っていることを確かめる。
	for _, step := range []string{"2 回目(1ns)", "3 回目(1ns)"} {
		rep := run(time.Nanosecond)
		expectRuns(t, step, rep, 0, 0, 0)
		if rep.Reused != 5 {
			t.Errorf("%s: 使い回し %d, want 5", step, rep.Reused)
		}
	}
	// 既定の上限(変異なしの実行時間の 3 倍 + 5 秒)は 1ns より長いので、使い回さずに実行し直す。
	rep := run(0)
	if rep.TestRuns != 5 || rep.Count(Timeout) != 0 {
		t.Errorf("4 回目: 実行 %d 回、Timeout %d 個, want 5 と 0", rep.TestRuns, rep.Count(Timeout))
	}
}

// TestRunLimitFromTestTimes は、既定の上限が、カバレッジの測定で測ったテストごとの時間から決まることを
// 確かめます。並列の負荷で遅くなったテストは、変異なしの実行を 1 本だけで測った時間の 3 倍に 5 秒を
// 足した値を超えても、測定の時間の 3 倍に 5 秒を足した上限までは待ちます。上限は起動ごとで(2026-12-12 からは、
// 起動で実行するテスト 1 本の時間から決める)、遅いテストを動かさないミュータントの上限は延びません。--timeout は、
// それより優先します。
func TestRunLimitFromTestTimes(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/lt\n\ngo 1.22\n",
		"a.go":      "package lt\n\nfunc Less(a, b int) bool { return a < b }\n\nfunc More(a, b int) bool { return a > b }\n",
		"a_test.go": "package lt\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {}\n\nfunc TestMore(t *testing.T) {}\n",
	}, map[string][]*fakeTest{"example.com/lt": {
		// TestLess は 6 秒かかる(起動の上限は 23 秒。変異なしの実行の fakeBaselineTime からは決めない)。TestMore の
		// 起動の上限は 5 秒。
		{name: "TestLess", covers: []string{"Less"}, survive: []string{"Less <→<="}, took: 6 * time.Second},
		{name: "TestMore", covers: []string{"More"}, survive: []string{"More >→>="}, hang: []string{"More >→<"}},
	}})
	run := func(step string, timeout time.Duration, noReuse bool) map[string]Status {
		t.Helper()
		cfg := c.config()
		cfg.Timeout, cfg.NoReuse = timeout, noReuse
		rep, _ := c.runConfig(cfg)
		got := map[string]Status{}
		for _, r := range rep.Results {
			got[mutantName(r.Mutant)] = r.Status
		}
		return got
	}
	def := run("既定の上限", 0, false)
	for name, st := range def {
		want := Killed
		switch name {
		case "Less <→<=", "More >→>=":
			want = Survived
		case "More >→<":
			want = Timeout
		}
		if st != want {
			t.Errorf("既定の上限: %s = %s, want %s", name, st, want)
		}
	}
	c.f.takeRuns()
	// More >→< の Timeout は、上限 5 秒で出た。10 秒の --timeout のほうが長いので、使い回さずに実行し直す
	// (上限がパッケージで 1 つの 23 秒なら、使い回してしまう)。ほかは Timeout でないので使い回す。
	run("--timeout 10s", 10*time.Second, false)
	if runs := c.f.takeRuns(); len(runs) != 1 || !strings.HasPrefix(runs[0], "More ") || !strings.HasSuffix(runs[0], ">→<") {
		t.Errorf("--timeout 10s で実行したミュータント = %q, More >→< だけのはず", runs)
	}
	for name, st := range run("--timeout 5s", 5*time.Second, true) {
		want := def[name]
		if strings.HasPrefix(name, "Less ") {
			want = Timeout
		}
		if st != want {
			t.Errorf("--timeout 5s: %s = %s, want %s", name, st, want)
		}
	}
}

// TestRunLimitLongPattern は、-test.run の正規表現が長すぎて全テストを動かすミュータントの上限が、
// 選んだテストではなく全テストの時間から決まることを確かめます。
func TestRunLimitLongPattern(t *testing.T) {
	parallelRun(t)
	// Less を通るテストを、名前の合計が maxRunPattern を超えるだけ作る。どれも速い。
	var tests []*fakeTest
	for i := 0; len(tests)*100 <= maxRunPattern; i++ {
		tests = append(tests, &fakeTest{name: fmt.Sprintf("TestLess%095d", i), covers: []string{"Less"}, survive: []string{"Less <→<="}})
	}
	// Less を通らない遅いテスト。全テストを動かすと、これも動く。
	tests = append(tests, &fakeTest{name: "TestSlow", took: 6 * time.Second})
	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/lp\n\ngo 1.22\n",
		"a.go":      "package lp\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package lp\n",
	}, map[string][]*fakeTest{"example.com/lp": tests})
	c.cacheDir = ""
	_, got := c.run()
	for _, r := range got {
		want := Killed
		if mutantName(r.Mutant) == "Less <→<=" {
			want = Survived
		}
		if r.Status != want || r.AllTests {
			t.Errorf("%s = %s(AllTests %v), want %s(AllTests false)", mutantName(r.Mutant), r.Status, r.AllTests, want)
		}
	}
	if runs := c.f.takeRuns(); len(runs) == 0 {
		t.Error("ミュータントを実行していません")
	}
}

// sampleWorld は testdata/sample のテストの世界です(testdata/sample/README.md の表と同じ判定)。
func sampleWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{"example.com/sample": {
		{name: "TestClamp", covers: []string{"Clamp"}, survive: []string{"Clamp <→<=", "Clamp >→>=", "Clamp return→ゼロ値"}},
		{name: "TestIsAdult", covers: []string{"IsAdult"}, survive: []string{"IsAdult >=→>"}},
		{name: "TestDiscount", covers: []string{"Discount"}},
	}}
}

// TestRunMutatorsSubsetCache は、一部の mutator だけの実行と全体の実行を交互にしても、
// 判定済みのミュータントの記録が消えないことを確かめます(一部だけの実行は、前回の記録に併合する)。
// ROR だけ → 全体 → ROR だけ → 全体で、2 回目は ROR 以外の 14 個だけを実行し、3 回目と 4 回目は
// ビルドもテストもしません。
func TestRunMutatorsSubsetCache(t *testing.T) {
	parallelRun(t)
	dir, err := filepath.Abs(filepath.Join("..", "..", "testdata", "sample"))
	if err != nil {
		t.Fatal(err)
	}
	c := &fakeEnv{t: t, dir: dir, cacheDir: t.TempDir(), f: newFake(sampleWorld())}
	run := func(use []string) *Report {
		t.Helper()
		cfg := c.config()
		cfg.Mutators = use
		rep, _ := c.runConfig(cfg)
		return rep
	}
	// 小文字と重複も受け付ける。
	if rep := run([]string{"ror", "ROR"}); len(rep.Results) != 20 || rep.TestRuns != 20 {
		t.Fatalf("1 回目(ROR だけ): 結果 %d 個、実行 %d 回, want 20 と 20", len(rep.Results), rep.TestRuns)
	}
	c.f.takeRuns()
	rep := run(nil)
	if len(rep.Results) != 34 || rep.Reused != 20 || rep.TestRuns != 14 {
		t.Errorf("2 回目(全体): 結果 %d 個、使い回し %d、実行 %d 回; want 34、20、14", len(rep.Results), rep.Reused, rep.TestRuns)
	}
	for _, name := range c.f.takeRuns() {
		if strings.Contains(name, ":<") || strings.Contains(name, ":>") {
			t.Errorf("2 回目: ROR の %s を実行し直しました", name)
		}
	}
	for i, use := range [][]string{rorOnly, nil} {
		rep := run(use)
		want := 34
		if use != nil {
			want = 20
		}
		if len(rep.Results) != want || rep.Reused != want || rep.Builds != 0 || rep.CoverBuilds != 0 || rep.TestRuns != 0 {
			t.Errorf("%d 回目: 結果 %d 個、使い回し %d、ビルド %d 回(カバレッジ用 %d 回)、実行 %d 回; want %d、%d、0、0、0",
				i+3, len(rep.Results), rep.Reused, rep.Builds, rep.CoverBuilds, rep.TestRuns, want, want)
		}
	}
	if _, err := Run(context.Background(), Config{Mutators: []string{}, Dir: dir, tools: c.f}); err == nil {
		t.Error("空の Mutators がエラーになりません")
	}
}

// fakeSinceRepo は、testdata/sample の中身で git のリポジトリを作り、IsAdult をコミットせずに編集した環境です。
func fakeSinceRepo(t *testing.T) *fakeEnv {
	t.Helper()
	c := &fakeEnv{t: t, dir: gitRepo(t), cacheDir: t.TempDir(), f: newFake(sampleWorld())}
	c.edit("sample.go", "\treturn age >= 18\n", "\treturn age >= 18 // 編集\n")
	return c
}

func (c *fakeEnv) since(since string) *Report {
	c.t.Helper()
	cfg := c.config()
	cfg.Since = since
	rep, _ := c.runConfig(cfg)
	return rep
}

// TestRunSinceCache は、--since のあとの全体の実行で、判定していなかったミュータントを判定し、
// 判定したものは使い回すことを確かめます。git は本物です。
func TestRunSinceCache(t *testing.T) {
	parallelRun(t)
	c := fakeSinceRepo(t)
	rep := c.since("HEAD")
	if len(rep.Results) != 5 || rep.TestRuns != 5 {
		t.Fatalf("--since: 結果 %d 個、実行 %d 回, want 5 と 5", len(rep.Results), rep.TestRuns)
	}
	for _, name := range c.f.takeRuns() {
		if !strings.HasPrefix(name, "IsAdult ") {
			t.Errorf("--since: 変更していない %s を実行しました", name)
		}
	}
	// 同じ --since をもう一度: 何も変えていなければ、ビルドもテストもしない。
	rep = c.since("HEAD")
	if len(rep.Results) != 5 || rep.Reused != 5 || rep.TestRuns != 0 || rep.CoverBuilds != 0 || rep.Builds != 0 {
		t.Errorf("--since の 2 回目: 結果 %d 個、使い回し %d、実行 %d 回、ビルド %d 回(カバレッジ用 %d 回); want 5、5、0、0、0",
			len(rep.Results), rep.Reused, rep.TestRuns, rep.Builds, rep.CoverBuilds)
	}
	// 全体の実行: --since で判定した 5 個は使い回し、残りの 15 個を判定する。
	rep = c.since("")
	if len(rep.Results) != 20 || rep.Reused != 5 || rep.TestRuns != 15 {
		t.Errorf("全体: 結果 %d 個、使い回し %d、実行 %d 回; want 20、5、15", len(rep.Results), rep.Reused, rep.TestRuns)
	}
	for _, name := range c.f.takeRuns() {
		if strings.HasPrefix(name, "IsAdult ") {
			t.Errorf("全体: --since で判定した %s を実行し直しました", name)
		}
	}
	if rep.Count(Survived) != 3 {
		t.Errorf("全体: Survived = %d, want 3(testdata/sample/README.md の表)", rep.Count(Survived))
	}
	// もう一度全体を実行すると、何もしない。
	rep = c.since("")
	if rep.Builds != 0 || rep.CoverBuilds != 0 || rep.TestRuns != 0 || rep.Reused != 20 {
		t.Errorf("全体の 2 回目: ビルド %d 回(カバレッジ用 %d 回)、実行 %d 回、使い回し %d; want 0、0、0、20",
			rep.Builds, rep.CoverBuilds, rep.TestRuns, rep.Reused)
	}
}

// TestRunSinceAfterFull は、全体の実行 → --since → --since → 全体の実行を、何も変えずに続けたとき、
// 最初の 1 回のあとはビルドもテストもしないことを確かめます(README の記述どおり)。git は本物です。
func TestRunSinceAfterFull(t *testing.T) {
	parallelRun(t)
	c := fakeSinceRepo(t)
	if rep := c.since(""); rep.TestRuns != 20 {
		t.Fatalf("1 回目の全体: 実行 %d 回, want 20", rep.TestRuns)
	}
	for i, since := range []string{"HEAD", "HEAD", ""} {
		rep := c.since(since)
		want := 20
		if since != "" {
			want = 5
		}
		if len(rep.Results) != want || rep.Reused != want || rep.Builds != 0 || rep.CoverBuilds != 0 || rep.TestRuns != 0 {
			t.Errorf("%d 回目(--since=%q): 結果 %d 個、使い回し %d、ビルド %d 回(カバレッジ用 %d 回)、実行 %d 回; want %d、%d、0、0、0",
				i+2, since, len(rep.Results), rep.Reused, rep.Builds, rep.CoverBuilds, rep.TestRuns, want, want)
		}
	}
}

// TestRunIsolatedFailure は、単独で実行すると失敗するテストがあるとき、止めずに警告を出し、
// そのパッケージのミュータントをすべて全テストで判定することを確かめます。
func TestRunIsolatedFailure(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod": "module example.com/dep\n\ngo 1.22\n",
		"a.go": `package dep

var state int

func Less(a, b int) bool { return a < b }

// Unused はどのテストからも呼ばれない。カバレッジを使えば NoCoverage になる。
func Unused(a, b int) bool { return a > b }
`,
		"a_test.go": `package dep

import "testing"

func TestSet(t *testing.T) { state = 1 }

// TestNeedsSet は TestSet が先に動いていないと失敗する。
func TestNeedsSet(t *testing.T) {
	if state != 1 {
		t.Fatal("TestSet が先に動いていない")
	}
	if !Less(1, 2) || Less(2, 1) {
		t.Error("Less")
	}
}
`,
	}, map[string][]*fakeTest{"example.com/dep": {
		{name: "TestSet"},
		{name: "TestNeedsSet", covers: []string{"Less"}, alone: true, survive: []string{"Less <→<="}},
	}})
	c.cacheDir = ""
	rep, _ := c.run()
	want := "example.com/dep のテスト TestNeedsSet は、単独で実行すると失敗しました。テストどうしが依存しているかもしれないので、このパッケージのミュータントはすべて、全テストを 1 つのプロセスで一緒に実行して判定します(ほかのパッケージのようにテストを 1 本ずつ単独で実行しないので、Killed の意味が、全テストを一緒に実行して落ちる、になります)"
	if len(rep.Warnings) != 1 || rep.Warnings[0] != want {
		t.Errorf("警告 = %q, want [%q]", rep.Warnings, want)
	}
	if len(rep.Results) != 10 {
		t.Fatalf("ミュータントの数 = %d, want 10", len(rep.Results))
	}
	for _, r := range rep.Results {
		if !r.AllTests || r.Status == NoCoverage {
			t.Errorf("%s: %s (全テスト=%v), 全テストで判定するはず", key(r), r.Status, r.AllTests)
		}
	}
	if rep.TestRuns != 10 {
		t.Errorf("ミュータントの実行 = %d 回, want 10", rep.TestRuns)
	}
	for _, r := range c.f.runs {
		if r.tests != "*" {
			t.Errorf("%s: -test.run で %s だけを実行しました。全テストのはず", r.name, r.tests)
		}
	}
	got := map[string]Status{}
	for _, r := range rep.Results {
		got[key(r)] = r.Status
	}
	if got["5:<→>="] != Killed {
		t.Errorf("5:<→>=: %s, want Killed", got["5:<→>="])
	}
	if got["8:>→<"] != Survived {
		t.Errorf("8:>→<: %s, want Survived", got["8:>→<"])
	}
}

// TestRunBaselineFails は、変異なしの実行が失敗したら、ミュータントを実行せずにエラーで止めることを確かめます。
func TestRunBaselineFails(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/bad\n\ngo 1.22\n",
		"a.go":      "package bad\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package bad\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {\n\tif Less(1, 2) {\n\t\tt.Fatal(\"わざと失敗\")\n\t}\n}\n",
	}, map[string][]*fakeTest{"example.com/bad": {{name: "TestLess", covers: []string{"Less"}}}})
	c.f.test("example.com/bad", "TestLess").broken = true
	_, err := Run(context.Background(), c.config())
	if err == nil || !strings.Contains(err.Error(), "example.com/bad: 変異なしでテストが失敗しました。先にテストを直してください: exit status 1") {
		t.Errorf("err = %v, 変異なしの失敗のエラーになるはず", err)
	}
	if runs := c.f.takeRuns(); len(runs) != 0 {
		t.Errorf("ミュータントを実行しました: %q", runs)
	}
}

// namedBoolWorld は namedBoolModule のテストの世界です。
func namedBoolWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{"example.com/nb": {{name: "TestAll", covers: []string{"F", "G", "H", "K"}}}}
}

// badNamedBool は、namedBoolModule の F の a < b と K の a == b の変異の場所を、
// ビルドを失敗させる場所にした偽の環境を返します。場所の ID は、一度判定して調べます。
func badNamedBool(t *testing.T) *fakeEnv {
	t.Helper()
	c := newFakeEnv(t, namedBoolModule, namedBoolWorld())
	c.cacheDir = ""
	rep, _ := c.run()
	c.f.badSites = map[int]string{}
	for _, r := range rep.Results {
		if r.Pos.Line == 5 || (r.Pos.Line == 11 && r.Original == "==") {
			c.f.badSites[r.Site] = "cannot use _gomutator_cmp(…) (value of type bool) as MyBool value"
		}
	}
	if len(c.f.badSites) != 2 {
		t.Fatalf("ビルドを失敗させる場所 = %d か所, want 2", len(c.f.badSites))
	}
	c.f.takeRuns()
	return c
}

// TestRunCompileErrorAttribute は、ビルドが失敗したら、エラーの位置から原因の変異の場所を特定して外し、
// ビルドし直すことを確かめます。
func TestRunCompileErrorAttribute(t *testing.T) {
	parallelRun(t)
	c := badNamedBool(t)
	rep, got := c.run()
	checkCompileErrors(t, rep, byLine(got), "MyBool")
	// 2 か所とも 1 回目のエラーで見つかるので、ビルドは 2 回。
	if rep.Builds != 2 {
		t.Errorf("ビルドの回数 = %d, want 2", rep.Builds)
	}
	c.expectRan("外したあと", got, "F", "G", "H", "K")
}

// TestRunCompileErrorBisect は、エラーの位置から特定できないときに、二分探索で原因の変異の場所を
// 見つけることを確かめます。
func TestRunCompileErrorBisect(t *testing.T) {
	parallelRun(t)
	c := badNamedBool(t)
	c.f.noPos = true
	rep, got := c.run()
	checkCompileErrors(t, rep, byLine(got), "二分探索")
	if rep.Builds < 3 {
		t.Errorf("ビルドの回数 = %d, 二分探索で 3 回以上のはず", rep.Builds)
	}
	c.expectRan("外したあと", got, "F", "G", "H", "K")
}

// TestRunCompileErrorNotMutant は、変異の場所を埋め込まなくてもビルドが失敗するなら、探さずにエラーで止めることを確かめます。
func TestRunCompileErrorNotMutant(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, namedBoolModule, namedBoolWorld())
	c.cacheDir = ""
	c.f.brokenRuntime = true
	_, err := Run(context.Background(), c.config())
	if err == nil || !strings.Contains(err.Error(), "ランタイムファイル") {
		t.Fatalf("err = %v, 変異の場所のせいでない失敗のエラーになるはず", err)
	}
	if n := len(c.f.switchBuilds); n != 2 {
		t.Errorf("切り替え用のビルド = %d 回, want 2(全部を埋め込んだものと、1 つも埋め込まないもの)", n)
	}
}

// TestRunCompileErrorNothingToRun は、実行するミュータントがないパッケージでは、切り替え用のビルドが
// 失敗してもエラーにしないことを確かめます(前回の記録がないときは、カバレッジの測定と同時に先にビルドする)。
func TestRunCompileErrorNothingToRun(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, namedBoolModule, map[string][]*fakeTest{"example.com/nb": {{name: "TestNone"}}})
	c.cacheDir = ""
	c.f.brokenRuntime = true
	rep, err := Run(context.Background(), c.config())
	if err != nil {
		t.Fatal(err)
	}
	if n := rep.Count(NoCoverage); n == 0 || n != len(rep.Results) {
		t.Errorf("NoCoverage = %d 個(全 %d 個), 全部 NoCoverage のはず", n, len(rep.Results))
	}
	if runs := c.f.takeRuns(); len(runs) != 0 {
		t.Errorf("ミュータントを実行しました: %q", runs)
	}
}

// TestRunCompileErrorAfterExclude は、先回りのビルドが変異の場所を外したあとで、ミュータントのせいでない
// 理由で失敗したら、その場所のミュータントしか実行するものがなくても、エラーで止めることを確かめます
// (先回りしないときと同じく、実行するミュータントは、このビルドで外す前の場所で決める)。
func TestRunCompileErrorAfterExclude(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, namedBoolModule, map[string][]*fakeTest{"example.com/nb": {{name: "TestF", covers: []string{"F"}}}})
	c.cacheDir = ""
	rep, _ := c.run()
	c.f.badSites = map[int]string{}
	for _, r := range rep.Results {
		if r.Pos.Line == 5 {
			c.f.badSites[r.Site] = "cannot use _gomutator_cmp(…) (value of type bool) as MyBool value"
		}
	}
	if len(c.f.badSites) != 1 {
		t.Fatalf("ビルドを失敗させる場所 = %d か所, want 1", len(c.f.badSites))
	}
	c.f.takeRuns()
	c.f.brokenRuntime = true
	_, err := Run(context.Background(), c.config())
	if err == nil || !strings.Contains(err.Error(), "ランタイムファイル") {
		t.Fatalf("err = %v, 変異の場所のせいでない失敗のエラーになるはず", err)
	}
}

// byLine は、Key から結果への対応を、「行:元→置換」から結果への対応にします。
func byLine(results map[string]MutantResult) map[string]MutantResult {
	out := map[string]MutantResult{}
	for _, r := range results {
		out[key(r)] = r
	}
	return out
}

// TestRunParallelDefault は、Config.Parallel が 0 なら DefaultParallel を、指定すればその数を、カバレッジの
// 測定に渡すことを確かめます(ミュータントの実行にも同じ値が渡る)。0 のまま渡ると、どちらも 1 本も起動できません。
func TestRunParallelDefault(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/pd\n\ngo 1.22\n",
		"a.go":      "package pd\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package pd\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {\n\tif !Less(1, 2) {\n\t\tt.Fatal()\n\t}\n}\n",
	}, map[string][]*fakeTest{"example.com/pd": {{name: "TestLess", covers: []string{"Less"}}}})
	c.cacheDir = ""
	c.runConfig(c.config())
	cfg := c.config()
	cfg.Parallel = 3
	c.runConfig(cfg)
	if got, want := c.f.measureParallel, []int{DefaultParallel(runtime.NumCPU()), 3}; !slices.Equal(got, want) {
		t.Errorf("測定に渡した数 = %v, want %v", got, want)
	}
}
