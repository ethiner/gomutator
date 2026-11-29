package runner

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/ethiner/gomutator/internal/instrument"
)

// このファイルのテストは、宣言の AST の外にあって、パッケージのビルドやテストの結果を変えるもの
// (go.work、選ばれるモジュールの版、Go 以外のファイル、cgo のファイル、テストだけの依存の testdata)を
// 変えたとき、前回の結果をそのまま使い回さないことを確かめます。go list は本物です。

// expectRedo は、前回の結果を 1 つも使わずに、ビルドとカバレッジの測定を 1 回ずつして runs 個を
// 実行したことを確かめます(環境のキーかテストのハッシュが変わったとき)。
func expectRedo(t *testing.T, step string, rep *Report, runs int) {
	t.Helper()
	expectRuns(t, step, rep, 1, 1, runs)
	if rep.Reused != 0 {
		t.Errorf("%s: 使い回し = %d, want 0", step, rep.Reused)
	}
}

// TestRunCacheWorkFile は、go.work の godebug の行を変えたとき、前回の結果をそのまま使い回さないことを
// 確かめます。モジュールの go.mod は変わりません。godebug はテストの実行時の既定の GODEBUG を変えます。
// go.work.sum は go list 自身が書き足すことがあるので、変えても使い回します(選ばれる版はパッケージごとに追う)。
func TestRunCacheWorkFile(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, workspaceModule, map[string][]*fakeTest{
		"example.com/ws": {{name: "TestFit", covers: []string{"Fit"}}},
	})
	c.f.list = realToolchain{}.listDeps
	c.f.loader = instrument.Load
	c.f.env = realToolchain{}.goEnv

	c.run()
	c.edit("go.work", "go 1.22\n", "go 1.22\n\ngodebug panicnil=1\n")
	rep, _ := c.run()
	expectRedo(t, "godebug の追加", rep, 5)
	rep, _ = c.run()
	expectRuns(t, "godebug の追加のあと", rep, 0, 0, 0)

	writeModule(t, c.dir, map[string]string{"go.work.sum": "example.com/unused v1.0.0/go.mod h1:6zIE16KqH3CtlJyqhWAYSDWFutmJWl1SJX3ZyKSIbM0=\n"})
	rep, _ = c.run()
	expectRuns(t, "go.work.sum の追加", rep, 0, 0, 0)
}

// useProxy は、外部のモジュール x と y の v1.0.0 と v1.1.0 を置いたファイルのプロキシ(GOPROXY=file://)を作り、
// go がそれを使うように環境変数を変えて、go.sum の中身を返します。環境変数を変えるので、使うテストは
// ほかのテストと同時には動かしません(t.Parallel を呼ばない)。
//   - x: Cap が v1.0.0 では 20、v1.1.0 では 200 を返す
//   - y: テストだけが import する。Want が版ごとに違う値を返す
func useProxy(t *testing.T) string {
	t.Helper()
	proxy := t.TempDir()
	var sums []string
	for _, v := range []struct{ ver, cap, want string }{{"v1.0.0", "20", "1"}, {"v1.1.0", "200", "2"}} {
		sums = append(sums, writeProxyModule(t, proxy, "example.com/x", v.ver, map[string]string{
			"x.go": "package x\n\nfunc Cap() int { return " + v.cap + " }\n",
		})...)
		sums = append(sums, writeProxyModule(t, proxy, "example.com/y", v.ver, map[string]string{
			"y.go": "package y\n\nfunc Want() int { return " + v.want + " }\n",
		})...)
	}
	t.Setenv("GOPROXY", fileURL(proxy))
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOMODCACHE", t.TempDir())
	t.Setenv("GOFLAGS", "-modcacherw") // 片付けで消せるように
	t.Setenv("GOWORK", "")
	t.Setenv("GOTOOLCHAIN", "local")
	return strings.Join(sums, "")
}

// fitUsingX は、Fit が x の Cap を使うパッケージ pkg のソースです。
func fitUsingX(pkg string) string {
	return "package " + pkg + `

import "example.com/x"

// Fit は、n と x の上限の小さいほうが 100 を超えるときだけ Other まで進みます。
func Fit(n int) bool {
	if min(n, x.Cap()) > 100 {
		return Other(n)
	}
	return false
}

func Other(n int) bool { return n < 1000 }
`
}

// TestRunCacheWorkspaceRequire は、go.work のほかのモジュール(b。どのパッケージも import しない)の
// require を上げて、外部のモジュールの選ばれる版が変わったとき、前回の結果をそのまま使い回さないことを
// 確かめます。wr の go.mod も go.sum も、go.work も変わりません。
//   - コードが import する x を上げると、wr はカバレッジを測り直す(コードの依存が変わったとき)。
//   - テストだけが import する y を上げると、wr のテストがすべて変わったとみなし、全部実行し直す。
func TestRunCacheWorkspaceRequire(t *testing.T) {
	sum := useProxy(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/wr\n\ngo 1.22\n\nrequire (\n\texample.com/x v1.0.0\n\texample.com/y v1.0.0\n)\n",
		"go.sum":    sum,
		"go.work":   "go 1.22\n\nuse (\n\t.\n\t./b\n)\n",
		"a.go":      fitUsingX("wr"),
		"a_test.go": "package wr\n\nimport (\n\t\"testing\"\n\n\t\"example.com/y\"\n)\n\nfunc TestFit(t *testing.T) { _ = Fit(500); _ = y.Want() }\n",
		"b/go.mod":  "module example.com/b\n\ngo 1.22\n\nrequire (\n\texample.com/x v1.0.0\n\texample.com/y v1.0.0\n)\n",
		"b/b.go":    "package b\n",
	}, map[string][]*fakeTest{"example.com/wr": {{name: "TestFit", covers: []string{"Fit"}}}})
	c.f.list = realToolchain{}.listDeps
	c.f.loader = instrument.Load
	c.f.env = realToolchain{}.goEnv

	if _, got := c.run(); len(got) != 10 {
		t.Fatalf("ミュータントの数 = %d, want 10", len(got))
	}
	c.f.takeRuns()
	rep, _ := c.run()
	expectRuns(t, "2 回目", rep, 0, 0, 0)

	// x が v1.1.0 になり、Cap が 200 になるので、TestFit は Other まで進む。
	c.fitToggle("example.com/wr", "b の require で x を上げる", "b/go.mod", "example.com/x v1.0.0", "example.com/x v1.1.0", true)
	c.edit("b/go.mod", "example.com/y v1.0.0", "example.com/y v1.1.0")
	rep, _ = c.run()
	expectRedo(t, "b の require で y を上げる", rep, 10)
}

// TestRunCacheModulesPattern は、外部のモジュールを使うパッケージ(mp)と使わないパッケージ(sub)が
// あるとき、パターンを変えても(go list に出る外部のモジュールが変わっても)、前回の結果を使い回すことを
// 確かめます。
func TestRunCacheModulesPattern(t *testing.T) {
	sum := useProxy(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod":        "module example.com/mp\n\ngo 1.22\n\nrequire example.com/x v1.0.0\n",
		"go.sum":        sum,
		"a.go":          fitUsingX("mp"),
		"a_test.go":     "package mp\n\nimport \"testing\"\n\nfunc TestFit(t *testing.T) { _ = Fit(500) }\n",
		"sub/s.go":      "package sub\n\nfunc Small(n int) bool { return n < 3 }\n",
		"sub/s_test.go": "package sub\n\nimport \"testing\"\n\nfunc TestSmall(t *testing.T) { _ = Small(1) }\n",
	}, map[string][]*fakeTest{
		"example.com/mp":     {{name: "TestFit", covers: []string{"Fit"}}},
		"example.com/mp/sub": {{name: "TestSmall", covers: []string{"Small"}}},
	})
	c.f.list = realToolchain{}.listDeps
	c.f.loader = instrument.Load
	c.f.env = realToolchain{}.goEnv

	if _, got := c.run(); len(got) != 15 {
		t.Fatalf("ミュータントの数 = %d, want 15", len(got))
	}
	rep, _ := c.run("./sub")
	expectRuns(t, "「./sub」", rep, 0, 0, 0)
	rep, _ = c.run()
	expectRuns(t, "「./sub」のあとの「./...」", rep, 0, 0, 0)
}

// writeProxyModule は、GOPROXY のファイルの形でモジュール mod の版 ver を dir に書き、go.sum の 2 行を返します。
func writeProxyModule(t *testing.T, dir, mod, ver string, files map[string]string) []string {
	t.Helper()
	gomod := "module " + mod + "\n\ngo 1.21\n"
	files = maps.Clone(files)
	files["go.mod"] = gomod
	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	zipped := map[string]string{}
	for name, src := range files {
		full := mod + "@" + ver + "/" + name
		w, err := zw.Create(full)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(src))
		zipped[full] = src
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	writeModule(t, filepath.Join(dir, filepath.FromSlash(mod), "@v"), map[string]string{
		ver + ".mod":  gomod,
		ver + ".info": `{"Version":"` + ver + `"}`,
		ver + ".zip":  zbuf.String(),
	})
	return []string{
		fmt.Sprintf("%s %s %s\n", mod, ver, dirHash1(zipped)),
		fmt.Sprintf("%s %s/go.mod %s\n", mod, ver, dirHash1(map[string]string{"go.mod": gomod})),
	}
}

// dirHash1 は、go.sum の h1: のハッシュです(golang.org/x/mod/sumdb/dirhash の Hash1 と同じ式)。
func dirHash1(files map[string]string) string {
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		fmt.Fprintf(h, "%x  %s\n", sha256.Sum256([]byte(files[n])), n)
	}
	return "h1:" + base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// fileURL は、ディレクトリ dir を指す file: の URL です(Windows では file:///C:/...)。
func fileURL(dir string) string {
	p := filepath.ToSlash(dir)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return "file://" + p
}

// TestRunCacheOtherFiles は、Go 以外のファイル(アセンブリ、オブジェクト、ヘッダー)を変えたとき、手前の
// パッケージ(dd)が前回の結果をそのまま使い回さないことを確かめます。dd の stub.s は読み込んだパッケージ
// 自身のもの、b の obj.syso と c の defs.h は、「.」では読み込んでいない依存のもの、「./...」では
// 読み込んだ依存のものです。
func TestRunCacheOtherFiles(t *testing.T) {
	parallelRun(t)
	module := maps.Clone(chainModule)
	module["stub.s"] = "// 1\n"
	module["b/obj.syso"] = "1"
	module["c/defs.h"] = "#define CAP 1\n"
	c := newFakeEnv(t, module, map[string][]*fakeTest{
		"example.com/dd":   {{name: "TestFit", covers: []string{"Fit"}}},
		"example.com/dd/d": {{name: "TestLimit", covers: []string{"Limit"}}},
	})
	c.f.list = realToolchain{}.listDeps

	c.run(".")
	c.f.takeRuns()
	c.fitToggle("example.com/dd", "「.」で stub.s の変更", "stub.s", "// 1", "// 2", true, ".")
	c.fitToggle("example.com/dd", "「.」で b/obj.syso の変更", "b/obj.syso", "1", "2", false, ".")
	c.fitToggle("example.com/dd", "「.」で c/defs.h の変更", "c/defs.h", "CAP 1", "CAP 2", true, ".")

	c.run("./...")
	c.f.takeRuns()
	c.fitToggle("example.com/dd", "「./...」で b/obj.syso の変更", "b/obj.syso", "2", "3", false, "./...")
	c.fitToggle("example.com/dd", "「./...」で c/defs.h の変更", "c/defs.h", "CAP 2", "CAP 3", true, "./...")
}

// TestRunCacheTestdataDep は、テストだけが import するパッケージ(testutil)の testdata を変えたとき、
// テストがすべて変わったとみなして実行し直すことを確かめます。testutil を読み込まない「.」でも、
// 読み込む「./...」でも同じです。
func TestRunCacheTestdataDep(t *testing.T) {
	parallelRun(t)
	module := maps.Clone(depsModule)
	module["testutil/testdata/want.txt"] = "1"
	c := newFakeEnv(t, module, depsWorld())
	c.f.list = realToolchain{}.listDeps
	const all = 10

	for i, pattern := range []string{".", "./..."} {
		c.run(pattern)
		c.edit("testutil/testdata/want.txt", fmt.Sprint(i+1), fmt.Sprint(i+2))
		rep, _ := c.run(pattern)
		expectRedo(t, "「"+pattern+"」で testutil/testdata の変更", rep, all)
	}
}

// TestRunCacheCgo は、読み込んだパッケージの cgo のファイル(Go のコードと、import "C" の前のコメントに
// 書いた C のコード)と、C のファイル(.c と .h)を変えたとき、前回の結果をそのまま使い回さないことを
// 確かめます。C のコンパイラがなければ飛ばします(cgo のパッケージは go list が C のコンパイラを使う)。
func TestRunCacheCgo(t *testing.T) {
	parallelRun(t)
	if out, err := exec.Command("go", "env", "CGO_ENABLED").Output(); err != nil || strings.TrimSpace(string(out)) != "1" {
		t.Skip("cgo を使えません(C のコンパイラがない)")
	}
	c := newFakeEnv(t, map[string]string{
		"go.mod": "module example.com/cg\n\ngo 1.22\n",
		"c.go": `package cg

/*
#include "defs.h"
int twice(int);
static int base(void) { return CAP; }
*/
import "C"

func Cap() int { return int(C.twice(C.base())) + 0 }
`,
		"defs.h":  "#define CAP 10\n",
		"twice.c": "int twice(int x) { return 2 * x; }\n",
		"a.go": `package cg

// Fit は、n と Cap の小さいほうが 100 を超えるときだけ Other まで進みます。
func Fit(n int) bool {
	if min(n, Cap()) > 100 {
		return Other(n)
	}
	return false
}

func Other(n int) bool { return n < 1000 }
`,
		"a_test.go": "package cg\n\nimport \"testing\"\n\nfunc TestFit(t *testing.T) { _ = Fit(500) }\n",
	}, map[string][]*fakeTest{"example.com/cg": {{name: "TestFit", covers: []string{"Fit"}}}})
	c.f.list = realToolchain{}.listDeps
	c.f.loader = instrument.Load

	if _, got := c.run(); len(got) != 10 {
		t.Fatalf("ミュータントの数 = %d, want 10", len(got))
	}
	c.f.takeRuns()
	c.fitToggle("example.com/cg", "cgo の Go のコードの変更", "c.go", "+ 0", "+ 1000", true)
	c.fitToggle("example.com/cg", "cgo の Go のコードを戻す", "c.go", "+ 1000", "+ 0", false)
	c.fitToggle("example.com/cg", "cgo のコメントの C のコードの変更", "c.go", "return CAP;", "return 10 * CAP;", true)
	c.fitToggle("example.com/cg", ".h の変更", "defs.h", "CAP 10", "CAP 1", false)
	c.fitToggle("example.com/cg", ".c の変更", "twice.c", "2 * x", "200 * x", true)
}
