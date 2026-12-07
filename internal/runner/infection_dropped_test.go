package runner

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// wrapCrossModule は、b に map の range(包む)があり、b を import する a のテストが、b のミュータントの判定に使える
// モジュールです(--cross-package)。a 自身にはミュータントがない(Sign に比べる式がない)ので、a のテスト元は、b の
// 判定でだけ、ほかのパッケージのテスト元として使われます。
var wrapCrossModule = map[string]string{
	"go.mod": "module example.com/wrapx\n\ngo 1.23\n",
	"b/b.go": `package b

func Pos(x int) bool { return x > 0 }

func Count(m map[int]int) int {
	n := 0
	for k := range m {
		if k > 0 {
			n++
		}
	}
	return n
}
`,
	"a/a.go": `package a

import "example.com/wrapx/b"

func Sign(x int) int {
	if b.Pos(x) {
		return 1
	}
	return 0
}
`,
	"a/a_test.go": `package a

import "testing"

func TestSign(t *testing.T) {
	if Sign(5) != 1 {
		t.Fatal("Sign")
	}
}
`,
}

// TestRunCrossPackageWrapBroken は、ほかのパッケージのテスト元で、テストが map の range の包みのせいで落ちる(記録でも
// 単独の確かめでも)とき、全テストの変異なしの実行で包みを外したら、外したバイナリで記録と単独の確かめをやり直し、
// テストを 1 本ずつ単独で実行して判定することを確かめます。前は、包んだバイナリでの記録と単独の確かめの結果のまま
// 決めて、単独でも落ちるという誤った警告を出し、全テストを一緒に実行していました。
func TestRunCrossPackageWrapBroken(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, wrapCrossModule, map[string][]*fakeTest{
		"example.com/wrapx/a": {
			{name: "TestSign", covers: []string{"Sign", "example.com/wrapx/b.Pos"}, wrapBroken: true, survive: []string{"example.com/wrapx/b.Pos >→>="}},
		},
	})
	c.f.list = memoList(realToolchain{}.listDeps)
	cfg := c.config("./...")
	cfg.CrossPackage = true
	rep, got := c.runConfig(cfg)
	for _, w := range rep.Warnings {
		if strings.Contains(w, "変異なしの単独の実行でも失敗しました") || strings.Contains(w, "変異なしの実行で失敗しました") {
			t.Errorf("誤った警告: %q", w)
		}
	}
	if !slices.ContainsFunc(rep.Warnings, func(w string) bool { return strings.Contains(w, "包まずにビルドし直しました") }) {
		t.Errorf("包みを外した警告がありません: %q", rep.Warnings)
	}
	g := byName(got)
	for name, want := range map[string]Status{"Pos >→>=": Survived, "Pos >→<": Killed} {
		if r := g[name]; r.Status != want {
			t.Errorf("%s = %v, want %v", name, r.Status, want)
		}
		if l := c.f.launches(name); !slices.Equal(l, []string{"TestSign"}) {
			t.Errorf("%s の起動 = %q, want [TestSign]", name, l)
		}
	}
}

// TestRunCrossPackageDroppedInfected は、ほかのパッケージのテスト元を、一緒に実行する組が変異なしで落ちたので外した
// ミュータントでは、外したテスト元で感染した(か決められなかった)ことを、Uninfected の印に入れないことを確かめます
// (外したテスト元は判定に使っていない)。
func TestRunCrossPackageDroppedInfected(t *testing.T) {
	parallelRun(t)
	module := map[string]string{
		"go.mod": "module example.com/dropinf\n\ngo 1.22\n",
		"b/b.go": "package b\n\nfunc Pos(x int) bool { return x > 0 }\n",
		"b/b_test.go": `package b

import "testing"

func TestB(t *testing.T) {
	if !Pos(1) {
		t.Fatal()
	}
}
`,
		"a/a.go":      "package a\n\nimport \"example.com/dropinf/b\"\n\nfunc Sign(x int) bool { return b.Pos(x) }\n",
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestSign(t *testing.T) {\n\tif !Sign(1) {\n\t\tt.Fatal()\n\t}\n}\n",
	}
	c := newFakeEnv(t, module, map[string][]*fakeTest{
		"example.com/dropinf/b": {
			{name: "TestB", covers: []string{"Pos"}, uninfected: []string{"Pos >→>="}, survive: []string{"Pos >→>="}},
		},
		"example.com/dropinf/a": {
			// 単独では落ち(記録も単独の確かめも落ちる)、全テストの変異なしの実行でも落ちる。
			{name: "TestSign", covers: []string{"example.com/dropinf/b.Pos"}, soloBroken: true, baselineBroken: true},
		},
	})
	c.f.list = memoList(realToolchain{}.listDeps)
	cfg := c.config("./...")
	cfg.CrossPackage = true
	_, got := c.runConfig(cfg)
	r := byName(got)["Pos >→>="]
	if r.Status != Survived || !r.Narrowed || !r.Uninfected || !slices.Equal(r.Tests, []string{"TestB"}) {
		t.Errorf("Pos >→>= = %v、Narrowed %v、Uninfected %v、Tests %q, want Survived、印 2 つ、[TestB]", r.Status, r.Narrowed, r.Uninfected, r.Tests)
	}
}

// TestRunNoInfectionHidesUninfected は、速いテストだけで Survived と Uninfected にした判定(どのテストも実行したので
// Narrowed ではない)を、--no-infection の回で使い回しても、Uninfected の印を出さないことを確かめます(記録しない回に、
// 記録の印を出さない)。印はキャッシュに残し、既定に戻した回では、
// 何も起動せずに印が戻ります。
func TestRunNoInfectionHidesUninfected(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	a, b := world["example.com/inf"][0], world["example.com/inf"][1]
	a.took, b.took = 10*time.Millisecond, 10*time.Millisecond
	a.uninfected, b.uninfected = []string{"Pos >→>="}, []string{"Pos >→>="}
	b.survive = []string{"Pos >→>="}
	c := newFakeEnv(t, infModule, world)
	_, got := c.run()
	if r := byName(got)["Pos >→>="]; r.Status != Survived || !r.Uninfected || r.Narrowed {
		t.Fatalf("1 回目: %s、Uninfected %v、Narrowed %v; want Survived、true、false", r.Status, r.Uninfected, r.Narrowed)
	}
	cfg := c.config()
	cfg.NoInfection = true
	_, got = c.runConfig(cfg)
	for name, r := range byName(got) {
		if r.Uninfected {
			t.Errorf("--no-infection の回: %s に Uninfected があります(%s、使い回し %v)", name, r.Status, r.Reused)
		}
	}
	if r := byName(got)["Pos >→>="]; r.Status != Survived {
		t.Errorf("--no-infection の回: Pos >→>= = %s, want Survived", r.Status)
	}
	c.f.takeRuns()
	_, got = c.run()
	if r := byName(got)["Pos >→>="]; r.Status != Survived || !r.Uninfected || !r.Reused {
		t.Errorf("既定に戻した回: %s、Uninfected %v、使い回し %v; want Survived、true、true", r.Status, r.Uninfected, r.Reused)
	}
	if runs := c.f.takeRuns(); len(runs) != 0 {
		t.Errorf("既定に戻した回で起動しました: %q", runs)
	}
}
