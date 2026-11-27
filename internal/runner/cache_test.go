package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
)

// cacheModule は、Killed、Survived、Timeout、NoCoverage がそろうモジュールです。sub は cm を import します。
// F は結果を名前付きの bool 型として使う比較です。2026-11-25 までは型検査で CompileError にしていましたが、
// いまは == true で包んで判定し、どのテストも呼ばないので NoCoverage になります。
var cacheModule = map[string]string{
	"go.mod": "module example.com/cm\n\ngo 1.22\n",
	"a.go": `package cm

type MyBool bool

func F(a, b int) MyBool { return a < b }

func IsAdult(age int) bool { return age >= 18 }

func Discount(total int) int {
	if total >= 10000 {
		return total - total/10
	}
	return total
}

func Unused(a, b int) bool { return a > b }

func Steps(n int) int {
	k := 0
	for i := 0; i < n; i += 2 {
		k++
	}
	return k
}
`,
	"a_test.go": `package cm

import "testing"

func TestIsAdult(t *testing.T) {
	if !IsAdult(20) || IsAdult(10) {
		t.Error("IsAdult")
	}
}

func TestDiscount(t *testing.T) {
	if Discount(9999) != 9999 || Discount(10000) != 9000 {
		t.Error("Discount")
	}
}

func TestSteps(t *testing.T) {
	if Steps(5) != 3 {
		t.Error("Steps")
	}
}
`,
	"sub/s.go": `package sub

import "example.com/cm"

func Adult(a int) bool { return cm.IsAdult(a) && a < 200 }
`,
	"sub/s_test.go": `package sub

import "testing"

func TestAdult(t *testing.T) {
	if !Adult(20) || Adult(300) {
		t.Error("Adult")
	}
}
`,
}

type cacheEnv struct {
	t        *testing.T
	dir      string
	cacheDir string
}

func (c *cacheEnv) run(patterns ...string) (*Report, map[string]MutantResult) {
	c.t.Helper()
	rep, err := Run(context.Background(), Config{Mutators: rorOnly,
		Dir: c.dir, Patterns: patterns, CacheDir: c.cacheDir, ToolVersion: "test",
		// Steps の止まらない変異のための上限。負荷が高いと短すぎて誤判定する。
		Timeout: 8 * time.Second,
	})
	if err != nil {
		c.t.Fatal(err)
	}
	got := map[string]MutantResult{}
	for _, r := range rep.Results {
		got[r.Key] = r
	}
	return rep, got
}

func (c *cacheEnv) edit(name, old, new string) {
	c.t.Helper()
	path := filepath.Join(c.dir, filepath.FromSlash(name))
	b, err := os.ReadFile(path)
	if err != nil {
		c.t.Fatal(err)
	}
	if !strings.Contains(string(b), old) {
		c.t.Fatalf("%s に %q がありません", name, old)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(b), old, new, 1)), 0o644); err != nil {
		c.t.Fatal(err)
	}
}

// expectRuns は、実行の回数とビルドの回数を確かめます。
func expectRuns(t *testing.T, step string, rep *Report, builds, coverBuilds, runs int) {
	t.Helper()
	if rep.Builds != builds || rep.CoverBuilds != coverBuilds || rep.TestRuns != runs {
		t.Errorf("%s: ビルド %d 回(カバレッジ用 %d 回)、実行 %d 回; want %d、%d、%d",
			step, rep.Builds, rep.CoverBuilds, rep.TestRuns, builds, coverBuilds, runs)
	}
}

// sameStatus は、want の各ミュータントが got でも同じ判定であることを確かめます。
// changed にある関数のミュータントは比べません。
func sameStatus(t *testing.T, step string, want, got map[string]MutantResult, changed ...string) {
	t.Helper()
	if len(want) != len(got) {
		t.Errorf("%s: ミュータントの数 = %d, want %d", step, len(got), len(want))
	}
	for k, w := range want {
		g, ok := got[k]
		if !ok {
			t.Errorf("%s: %s %s がありません", step, w.Scope, key(w))
			continue
		}
		skip := false
		for _, c := range changed {
			if strings.HasSuffix(w.Scope, " "+c) {
				skip = true
			}
		}
		if !skip && g.Status != w.Status {
			t.Errorf("%s: %s %s: %s, want %s", step, w.Scope, key(w), g.Status, w.Status)
		}
	}
}

func countReused(results map[string]MutantResult, scope string) (reused, total int) {
	for _, r := range results {
		if scope == "" || strings.HasSuffix(r.Scope, " "+scope) {
			total++
			if r.Reused {
				reused++
			}
		}
	}
	return reused, total
}

// TestRunCache は、前回の結果をどこまで使い回すかを、編集を重ねながら確かめます。
func TestOldRunCache(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	c := &cacheEnv{t: t, dir: t.TempDir(), cacheDir: filepath.Join(t.TempDir(), ".gomutator")}
	writeModule(t, c.dir, cacheModule)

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
	if _, err := os.Stat(filepath.Join(c.cacheDir, cache.FileName)); err != nil {
		t.Fatalf("スナップショットがありません: %v", err)
	}
	if _, err := os.Stat(filepath.Join(c.cacheDir, ".gitignore")); err != nil {
		t.Errorf("キャッシュの .gitignore がありません: %v", err)
	}

	// 2 回目: 何も変えなければ、何もビルドも実行もしない。
	rep, got := c.run()
	expectRuns(t, "2 回目", rep, 0, 0, 0)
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
	sameStatus(t, "Discount の編集", first, got)
	if r, n := countReused(got, "Discount"); r != 0 || n != 5 {
		t.Errorf("Discount の編集: Discount の使い回し %d / %d, want 0 / 5", r, n)
	}

	// テストを編集すると、そのテストが通るミュータントだけを実行する。
	c.edit("a_test.go", "if !IsAdult(20) || IsAdult(10) {", "if !IsAdult(20) || IsAdult(10) || !IsAdult(18) {")
	rep, got = c.run()
	expectRuns(t, "TestIsAdult の編集", rep, 1, 1, 5)
	sameStatus(t, "TestIsAdult の編集", first, got, "IsAdult")
	for _, r := range got {
		if strings.HasSuffix(r.Scope, " IsAdult") && r.Status != Killed {
			t.Errorf("TestIsAdult の編集: IsAdult %s: %s, 18 歳を試したので全部 Killed のはず", key(r), r.Status)
		}
	}
	afterTestEdit := got

	// テストを足すと、新しいテストが通る位置(NoCoverage だった Unused)だけを実行する。
	c.edit("a_test.go", "func TestSteps(", "func TestUnused(t *testing.T) {\n\tif !Unused(2, 1) || Unused(1, 2) || Unused(1, 1) {\n\t\tt.Error(\"Unused\")\n\t}\n}\n\nfunc TestSteps(")
	rep, got = c.run()
	expectRuns(t, "テストの追加", rep, 1, 1, 5)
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
	rep, got = c.run()
	if rep.Builds != 0 || rep.TestRuns != 0 {
		t.Errorf("sub だけのあと: ビルド %d 回、実行 %d 回, want どちらも 0", rep.Builds, rep.TestRuns)
	}
	sameStatus(t, "sub だけのあと", afterAdd, got)

	// go.mod を変えると、全部を無効にする。
	c.edit("go.mod", "go 1.22\n", "go 1.22\n\n// 変更\n")
	rep, _ = c.run()
	if rep.Reused != 0 {
		t.Errorf("go.mod の変更: 使い回し = %d, want 0", rep.Reused)
	}
	// 実行しないのは、どのテストも通らない F の 5 個(NoCoverage)だけ。
	if want := len(afterAdd) - rep.Count(NoCoverage); rep.Count(NoCoverage) != 5 || rep.TestRuns != want {
		t.Errorf("go.mod の変更: 実行 %d 回, want %d", rep.TestRuns, want)
	}
}

// TestRunCacheBroken は、壊れたスナップショットを空として扱うことを確かめます。
func TestOldRunCacheBroken(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	c := &cacheEnv{t: t, dir: t.TempDir(), cacheDir: t.TempDir()}
	writeModule(t, c.dir, map[string]string{
		"go.mod":    "module example.com/br\n\ngo 1.22\n",
		"a.go":      "package br\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package br\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {\n\tif !Less(1, 2) {\n\t\tt.Fatal()\n\t}\n}\n",
	})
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
func TestOldRunCachePosOnlyEdit(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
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
	for name, edit := range map[string][2]string{
		"可変長の引数の展開": {"count(xs...)", "count(xs)"},
		"定義と別名":     {"type T int", "type T = int"},
	} {
		t.Run(name, func(t *testing.T) {
			c := &cacheEnv{t: t, dir: t.TempDir(), cacheDir: t.TempDir()}
			writeModule(t, c.dir, module)
			c.run()
			c.edit("a.go", edit[0], edit[1])
			rep, err := Run(context.Background(), Config{Mutators: rorOnly, Dir: c.dir, CacheDir: c.cacheDir, ToolVersion: "test"})
			if err == nil {
				t.Fatalf("書き換えたあとの実行が成功しました(使い回し %d 個、ビルド %d 回)。変異なしでテストが失敗するはず", rep.Reused, rep.Builds)
			}
			if !strings.Contains(err.Error(), "変異なしでテストが失敗しました") {
				t.Errorf("err = %v, want 変異なしの失敗", err)
			}
		})
	}
}

// depsModule は、go:embed のファイルと、テストだけが import するパッケージ(testutil)を使うモジュールです。
var depsModule = map[string]string{
	"go.mod":    "module example.com/dl\n\ngo 1.22\n",
	"limit.txt": "abc",
	"a.go": `package dl

import _ "embed"

//go:embed limit.txt
var limitText string

func Over(n int) bool { return n > len(limitText) }

func Under(n int) bool { return n < 100 }
`,
	"a_test.go": `package dl

import (
	"testing"

	"example.com/dl/testutil"
)

func TestOver(t *testing.T) {
	testutil.Check(t, Over(10) && !Over(1))
}

func TestUnder(t *testing.T) {
	if !Under(1) {
		t.Error("Under")
	}
}
`,
	"testutil/u.go": `package testutil

import "testing"

func Check(t *testing.T, ok bool) {
	t.Helper()
	if !ok {
		t.Fatal("失敗")
	}
}
`,
}

// TestRunCacheDeps は、テストだけが import するパッケージや go:embed のファイルを変えたら、
// 前回の結果を使わずに実行し直すこと、NoReuse で全部やり直すことを確かめます。
func TestOldRunCacheDeps(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	c := &cacheEnv{t: t, dir: t.TempDir(), cacheDir: t.TempDir()}
	writeModule(t, c.dir, depsModule)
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
	rep, err := Run(context.Background(), Config{Mutators: rorOnly, Dir: c.dir, CacheDir: c.cacheDir, ToolVersion: "test", NoReuse: true})
	if err != nil {
		t.Fatal(err)
	}
	expectRuns(t, "NoReuse", rep, 1, 1, all)
	rep, _ = c.run()
	expectRuns(t, "NoReuse のあと", rep, 0, 0, 0)
}

// TestRunCacheDepsVariant は、testutil が対象のパッケージを import し、外部テストから使われる場合
// (go list が「testutil [p.test]」という変種しか出さない場合)でも、testutil の変更を追うことを
// 確かめます。testutil を含まないパターン(.)で実行します。
func TestOldRunCacheDepsVariant(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	c := &cacheEnv{t: t, dir: t.TempDir(), cacheDir: t.TempDir()}
	writeModule(t, c.dir, map[string]string{
		"go.mod":        "module example.com/vr\n\ngo 1.22\n",
		"a.go":          "package vr\n\nfunc Under(n int) bool { return n < 100 }\n",
		"a_test.go":     "package vr\n\nimport \"testing\"\n\nfunc TestIn(t *testing.T) {}\n",
		"x_test.go":     "package vr_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/vr\"\n\t\"example.com/vr/testutil\"\n)\n\nfunc TestX(t *testing.T) { testutil.Check(t, vr.Under(1) && !vr.Under(200)) }\n",
		"testutil/u.go": "package testutil\n\nimport (\n\t\"testing\"\n\n\t\"example.com/vr\"\n)\n\nfunc Check(t *testing.T, ok bool) {\n\t_ = vr.Under(1)\n\tif !ok {\n\t\tt.Fatal()\n\t}\n}\n\n// Small はテストがないので NoCoverage になる。\nfunc Small(n int) bool { return n < 3 }\n",
	})
	rep, _ := c.run(".")
	expectRuns(t, "1 回目", rep, 1, 1, 5)
	rep, _ = c.run(".")
	expectRuns(t, "2 回目", rep, 0, 0, 0)
	c.edit("testutil/u.go", "\t_ = vr.Under(1)\n", "\t_ = vr.Under(2)\n")
	rep, _ = c.run(".")
	expectRuns(t, "testutil の変更", rep, 1, 1, 5)

	// NoReuse で一部のパッケージ(vr)だけをやり直しても、ほかのパッケージ(testutil)の記録は消えない。
	c.run("./...")
	if _, err := Run(context.Background(), Config{Mutators: rorOnly, Dir: c.dir, Patterns: []string{"."}, CacheDir: c.cacheDir, ToolVersion: "test", NoReuse: true}); err != nil {
		t.Fatal(err)
	}
	rep, _ = c.run("./...")
	expectRuns(t, "NoReuse で vr だけのあと", rep, 0, 0, 0)
	if rep.Reused != 10 {
		t.Errorf("NoReuse で vr だけのあと: 使い回し = %d, want 10(vr と testutil の 5 個ずつ)", rep.Reused)
	}
}

// TestRunCacheToolUnreadable は、gomutator の実行ファイルを読めないときに、警告を出して、
// 前回の結果を使わず保存もせずに、判定は最後まで続けることを確かめます。
func TestOldRunCacheToolUnreadable(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	orig := cache.ToolID
	cache.ToolID = func() (string, error) { return "", errors.New("読めない") }
	t.Cleanup(func() { cache.ToolID = orig })

	c := &cacheEnv{t: t, dir: t.TempDir(), cacheDir: filepath.Join(t.TempDir(), ".gomutator")}
	writeModule(t, c.dir, map[string]string{
		"go.mod":    "module example.com/tu\n\ngo 1.22\n",
		"a.go":      "package tu\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package tu\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {\n\tif !Less(1, 2) {\n\t\tt.Fatal()\n\t}\n}\n",
	})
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
// 上限を 1ns にするとテストバイナリを起動する前に時間切れになるので、実行したものはすべて Timeout になります。
func TestOldRunCacheTimeoutLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	dir, cacheDir := t.TempDir(), t.TempDir()
	writeModule(t, dir, map[string]string{
		"go.mod":    "module example.com/tl\n\ngo 1.22\n",
		"a.go":      "package tl\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package tl\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {\n\tif !Less(1, 2) || Less(2, 1) {\n\t\tt.Fatal()\n\t}\n}\n",
	})
	run := func(step string, timeout time.Duration) *Report {
		t.Helper()
		rep, err := Run(context.Background(), Config{Mutators: rorOnly, Dir: dir, CacheDir: cacheDir, ToolVersion: "test", Timeout: timeout})
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		return rep
	}
	if rep := run("1 回目(1ns)", time.Nanosecond); rep.Count(Timeout) != 5 {
		t.Fatalf("1 回目: Timeout %d 個, want 5", rep.Count(Timeout))
	}
	// 同じ上限なら、使い回す。3 回目は、2 回目に使い回して保存し直した記録にも上限が残っていることを確かめる。
	for _, step := range []string{"2 回目(1ns)", "3 回目(1ns)"} {
		rep := run(step, time.Nanosecond)
		expectRuns(t, step, rep, 0, 0, 0)
		if rep.Reused != 5 {
			t.Errorf("%s: 使い回し %d, want 5", step, rep.Reused)
		}
	}
	// 既定の上限(変異なしの実行時間の 3 倍 + 5 秒)は 1ns より長いので、使い回さずに実行し直す。
	rep := run("4 回目(既定)", 0)
	if rep.TestRuns != 5 || rep.Count(Timeout) != 0 {
		t.Errorf("4 回目: 実行 %d 回、Timeout %d 個, want 5 と 0", rep.TestRuns, rep.Count(Timeout))
	}
}
