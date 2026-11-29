package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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

// editFile は、dir の name(区切りは /)の中の old を 1 か所だけ new に置き換えます。
func editFile(t *testing.T, dir, name, old, new string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), old) {
		t.Fatalf("%s に %q がありません", name, old)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(b), old, new, 1)), 0o644); err != nil {
		t.Fatal(err)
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

// chainModule は、import が何段もつながるモジュールです。コードは dd → b → c → d、テストだけの依存は
// dd のテスト → helper → helper/base です。dd が直接 import するのは b と helper だけです。
// d は unit.txt を go:embed で埋め込みます。
// ミュータントがあるのは dd だけです(ほかのパッケージには比較がない)。
var chainModule = map[string]string{
	"go.mod": "module example.com/dd\n\ngo 1.22\n",
	"a.go": `package dd

import "example.com/dd/b"

// Fit は、n と d の上限の 2 倍の小さいほうが 100 を超えるときだけ Other まで進みます。
func Fit(n int) bool {
	if b.Clamp(n) > 100 {
		return Other(n)
	}
	return false
}

func Other(n int) bool { return n < 1000 }
`,
	"a_test.go": `package dd

import (
	"testing"

	"example.com/dd/helper"
)

func TestFit(t *testing.T) {
	helper.Check(t, !Fit(1))
	if Fit(500) {
		t.Log("Other まで進んだ")
	}
}
`,
	"b/b.go": `package b

import "example.com/dd/c"

func Clamp(n int) int { return min(n, c.Cap()) }
`,
	"c/c.go": `package c

import "example.com/dd/d"

func Cap() int { return 2 * d.Limit() }
`,
	"d/d.go": `package d

import _ "embed"

//go:embed unit.txt
var unit string

func Limit() int { return 10 }

func Unit() string { return unit }
`,
	"d/unit.txt": "個",
	"d/d_test.go": `package d

import "testing"

func TestLimit(t *testing.T) {
	if Limit() <= 0 {
		t.Fatal(Limit())
	}
}
`,
	"helper/h.go": `package helper

import (
	"testing"

	"example.com/dd/helper/base"
)

func Check(t *testing.T, ok bool) {
	t.Helper()
	if !ok {
		base.Fail(t)
	}
}
`,
	"helper/base/base.go": `package base

import "testing"

func Fail(t *testing.T) {
	t.Helper()
	t.Fatal("失敗")
}
`,
}

// replaceModule は、replace でローカルのモジュール(lib。入れ子のモジュールなので ./... に入らない)を指す
// モジュールです。コードは rp → lib → lib/inner、テストだけの依存は rp のテスト → lib/check です。
// ミュータントがあるのは rp だけです。
var replaceModule = map[string]string{
	"go.mod": "module example.com/rp\n\ngo 1.22\n\nrequire example.com/lib v0.0.0\n\nreplace example.com/lib => ./lib\n",
	"a.go": `package rp

import "example.com/lib"

// Fit は、n と lib の上限の小さいほうが 100 を超えるときだけ Other まで進みます。
func Fit(n int) bool {
	if lib.Clamp(n) > 100 {
		return Other(n)
	}
	return false
}

func Other(n int) bool { return n < 1000 }
`,
	"a_test.go": `package rp

import (
	"testing"

	"example.com/lib/check"
)

func TestFit(t *testing.T) {
	check.True(t, !Fit(1))
	if Fit(500) {
		t.Log("Other まで進んだ")
	}
}
`,
	"lib/go.mod": "module example.com/lib\n\ngo 1.22\n",
	"lib/lib.go": `package lib

import "example.com/lib/inner"

func Clamp(n int) int { return min(n, inner.Cap()) }
`,
	"lib/inner/inner.go": `package inner

func Cap() int { return 20 }
`,
	"lib/check/check.go": `package check

import "testing"

func True(t *testing.T, ok bool) {
	t.Helper()
	if !ok {
		t.Fatal("失敗")
	}
}
`,
}

// workspaceModule は、go.work でもう 1 つのモジュール(b。入れ子のモジュールなので ./... に入らない)を使う
// モジュールです。コードは ws → b です。b の go.mod の go の行は 1.21 で、go.work の 1.22 より低くできます。
var workspaceModule = map[string]string{
	"go.mod":  "module example.com/ws\n\ngo 1.22\n",
	"go.work": "go 1.22\n\nuse (\n\t.\n\t./b\n)\n",
	"a.go": `package ws

import "example.com/b"

// Fit は、n と b の上限の小さいほうが 100 を超えるときだけ Other まで進みます。
func Fit(n int) bool {
	if b.Clamp(n) > 100 {
		return Other(n)
	}
	return false
}

func Other(n int) bool { return n < 1000 }
`,
	"a_test.go": `package ws

import "testing"

func TestFit(t *testing.T) {
	if Fit(1) || Fit(500) {
		t.Log("Other まで進んだ")
	}
}
`,
	"b/go.mod": "module example.com/b\n\ngo 1.21\n",
	"b/b.go": `package b

func Clamp(n int) int { return min(n, 20) }
`,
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
