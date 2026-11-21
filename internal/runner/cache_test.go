package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
)

// cacheModule は、Killed、Survived、Timeout、NoCoverage、CompileError がそろうモジュールです。
// sub は cm を import します。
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
	rep, err := Run(context.Background(), Config{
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
func TestRunCache(t *testing.T) {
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
	for _, st := range []Status{Killed, Survived, Timeout, NoCoverage, CompileError} {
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
	if want := len(first) - rep1.Count(CompileError); rep.Reused != want {
		t.Errorf("2 回目: 使い回し = %d, want %d(型検査で決まる CompileError は毎回求める)", rep.Reused, want)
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
	if want := len(afterAdd) - rep.Count(CompileError); rep.TestRuns != want {
		t.Errorf("go.mod の変更: 実行 %d 回, want %d", rep.TestRuns, want)
	}
}

// TestRunCacheBroken は、壊れたスナップショットを空として扱うことを確かめます。
func TestRunCacheBroken(t *testing.T) {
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
