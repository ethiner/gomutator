package runner

import (
	"context"
	"strings"
	"testing"
)

// このファイルは、絞った組だけが変異と関係なく落ちる場合を確かめます。
// 汚すテスト D、戻すテスト E、汚れていると落ちるテスト V がどれも変異の位置を通り、E だけが感染しないと、絞った組
// {D, V} は変異と関係なく落ちます。絞った組で Killed や Timeout になったら、その組を変異なしで実行して確かめ、
// 変異なしでも落ちる組なら、その単位は絞らずに通るテスト全部で判定し直します。

// stateModule は、Pos を D、E、V の 3 本のテストが通るモジュールです。
var stateModule = map[string]string{
	"go.mod": "module example.com/st\n\ngo 1.22\n",
	"st.go": `package st

func Pos(x int) bool { return x > 0 }
`,
	"st_test.go": `package st

import "testing"

func TestD(t *testing.T) {}

func TestE(t *testing.T) {}

func TestV(t *testing.T) {}
`,
}

// stateWorld は、D が汚し、E が戻し、V が汚れていると落ちる世界です。どのテストも Pos のミュータントを検出しません
// (weak)。E は Pos >→>= と Pos >→!= に感染しません。
func stateWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{
		"example.com/st": {
			{name: "TestD", covers: []string{"Pos"}, weak: true, dirties: true},
			{name: "TestE", covers: []string{"Pos"}, weak: true, cleans: true, uninfected: []string{"Pos >→>=", "Pos >→!="}},
			{name: "TestV", covers: []string{"Pos"}, weak: true, failsIfDirty: true},
		},
	}
}

// TestRunInfectionStatefulPick は、絞った組だけが変異と関係なく落ちるとき、その組を変異なしで確かめて、絞らずに
// 判定し直すことを確かめます。判定は --no-infection と同じ(どれも Survived)で、キャッシュありと --no-cache でも
// 同じです。変異なしの確かめは、同じ組を 1 回だけ実行します。
func TestRunInfectionStatefulPick(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, stateModule, stateWorld())
	statuses := func(got map[string]MutantResult) map[string]Status {
		out := map[string]Status{}
		for _, r := range got {
			out[mutantName(r.Mutant)] = r.Status
		}
		return out
	}
	noCache := c.config()
	noCache.CacheDir = ""
	noInf := noCache
	noInf.NoInfection = true
	_, all := c.runConfig(noInf)
	want := statuses(all)
	for name, st := range want {
		if st != Survived {
			t.Fatalf("--no-infection: %s は %s(この世界では、どのテストも検出しないので Survived のはず)", name, st)
		}
	}

	c.f.mu.Lock()
	c.f.baselines, c.f.runs = nil, nil
	c.f.mu.Unlock()
	rep, got := c.runConfig(noCache)
	if g := statuses(got); !mapsEqual(g, want) {
		t.Errorf("既定(--no-cache): %v, want %v(--no-infection と同じ)", g, want)
	}
	for _, r := range got {
		if n := mutantName(r.Mutant); (n == "Pos >→>=" || n == "Pos >→!=") && r.Narrowed {
			t.Errorf("%s: 絞った組が変異なしで落ちるのに Narrowed", n)
		}
	}
	// 絞った組 {D, V} を変異なしで確かめるのは 1 回だけ(Pos >→>= と Pos >→!= で同じ組)。
	checks := 0
	c.f.mu.Lock()
	for _, b := range c.f.baselines {
		if b.args == "-test.run=^(TestD|TestV)$" {
			checks++
		}
	}
	c.f.mu.Unlock()
	if checks != 1 {
		t.Errorf("絞った組 {TestD, TestV} の変異なしの確かめ %d 回, want 1", checks)
	}
	if rep.PickChecks < checks {
		t.Errorf("Report.PickChecks %d 回, want %d 回以上", rep.PickChecks, checks)
	}
	if rep.Count(Killed) != 0 {
		t.Errorf("Killed %d 個, want 0", rep.Count(Killed))
	}

	// キャッシュあり(1 回目と、何も変えない 2 回目)も同じ。
	for i := 1; i <= 2; i++ {
		_, got = c.run()
		if g := statuses(got); !mapsEqual(g, want) {
			t.Errorf("キャッシュあり %d 回目: %v, want %v", i, g, want)
		}
	}
}

// TestRunInfectionStatefulPickGenuine は、絞った組の変異なしの確かめが通るときは(落ちたのが変異のせい)、絞った組の
// Killed をそのまま使うことを確かめます。
func TestRunInfectionStatefulPickGenuine(t *testing.T) {
	parallelRun(t)
	world := stateWorld()
	// 汚さない世界では、絞った組 {D, V} は変異なしで通る。V は Pos >→>= を検出する。
	for _, tt := range world["example.com/st"] {
		tt.dirties = false
	}
	world["example.com/st"][2].weak = false
	world["example.com/st"][2].survive = []string{"Pos >→<", "Pos >→<=", "Pos >→==", "Pos >→!="}
	c := newFakeEnv(t, stateModule, world)
	c.cacheDir = ""
	_, got := c.run()
	r := byName(got)["Pos >→>="]
	if r.Status != Killed || r.KilledBy != "TestV" || !r.Narrowed {
		t.Errorf("Pos >→>=: %s(%s)、Narrowed %v; want Killed(TestV)、true", r.Status, r.KilledBy, r.Narrowed)
	}
	if runs := c.f.runsOf(); runs["Pos >→>="] != "TestD,TestV" {
		t.Errorf("Pos >→>=: 実行したテスト %q, want TestD,TestV だけ(確かめが通るので、絞らずに実行し直さない)", runs["Pos >→>="])
	}
}

// stateCrossModule は、テストのない b を、a の TestSign と、e2e の D、E、V が通るモジュールです(ほかのテスト元の形)。
var stateCrossModule = map[string]string{
	"go.mod":      "module example.com/stx\n\ngo 1.22\n",
	"b/b.go":      "package b\n\nfunc Pos(x int) bool { return x > 0 }\n",
	"a/a.go":      "package a\n\nimport \"example.com/stx/b\"\n\nfunc Sign(x int) bool { return b.Pos(x) }\n",
	"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestSign(t *testing.T) {}\n",
	"e2e/e2e_test.go": "package e2e\n\nimport (\n\t\"testing\"\n\n\t_ \"example.com/stx/b\"\n)\n\n" +
		"func TestD(t *testing.T) {}\n\nfunc TestE(t *testing.T) {}\n\nfunc TestV(t *testing.T) {}\n",
}

// TestRunInfectionStatefulPickCrossPackage は、ほかのテスト元(e2e)で絞った組だけが変異と関係なく落ちるときも、
// 絞らずに判定し直すことを確かめます(全部の範囲。--no-infection と同じ判定)。
func TestRunInfectionStatefulPickCrossPackage(t *testing.T) {
	parallelRun(t)
	const pos = "example.com/stx/b.Pos"
	world := map[string][]*fakeTest{
		"example.com/stx/a": {{name: "TestSign", covers: []string{"Sign", pos}, weak: true}},
		"example.com/stx/e2e": {
			{name: "TestD", covers: []string{pos}, weak: true, dirties: true},
			{name: "TestE", covers: []string{pos}, weak: true, cleans: true, uninfected: []string{pos + " >→>="}},
			{name: "TestV", covers: []string{pos}, weak: true, failsIfDirty: true},
		},
	}
	c := newFakeEnv(t, stateCrossModule, world)
	c.cacheDir = ""
	c.f.list = realToolchain{}.listDeps
	run := func(noInf bool) map[string]Status {
		t.Helper()
		cfg := c.config()
		cfg.CrossPackage, cfg.NoInfection = true, noInf
		_, got := c.runConfig(cfg)
		out := map[string]Status{}
		for _, r := range got {
			out[strings.TrimPrefix(r.PkgPath, "example.com/stx/")+" "+mutantName(r.Mutant)] = r.Status
		}
		return out
	}
	want, got := run(true), run(false)
	if !mapsEqual(got, want) {
		t.Errorf("既定: %v\nwant(--no-infection と同じ) %v", got, want)
	}
	if st := got["b Pos >→>="]; st != Survived {
		t.Errorf("b Pos >→>=: %s, want Survived", st)
	}
}

// stateRealModule は、絞った組だけが変異と関係なく落ちる形の再現です。D と V は Big(10)、E は Big(20) を呼び、どのテストも
// Big の結果を見ません。> → >= は D と V に感染し、E には感染しません。
var stateRealModule = map[string]string{
	"go.mod": "module example.com/rst\n\ngo 1.22\n",
	"p.go": `package rst

var dirty bool

func Big(x int) bool { return x > 10 }
`,
	"p_test.go": `package rst

import "testing"

func TestD(t *testing.T) { Big(10); dirty = true }

func TestE(t *testing.T) { Big(20); dirty = false }

func TestV(t *testing.T) {
	Big(10)
	if dirty {
		t.Fatal("汚れている")
	}
}
`,
}

// TestRunInfectionStatefulPickReal は、本物の go で、stateRealModule の判定が、既定と --no-infection で同じに
// なることを確かめます(どのテストも Big の結果を見ないので、全部 Survived)。
func TestRunInfectionStatefulPickReal(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, stateRealModule)
	run := func(noInf bool) map[string]Status {
		t.Helper()
		rep, err := Run(context.Background(), Config{Parallel: testParallel, Dir: dir, NoInfection: noInf, Mutators: []string{"ROR"}})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]Status{}
		for _, r := range rep.Results {
			out[key(r)] = r.Status
		}
		return out
	}
	want, got := run(true), run(false)
	if !mapsEqual(got, want) {
		t.Errorf("既定: %v\nwant(--no-infection と同じ) %v", got, want)
	}
	if st := got["5:>→>="]; st != Survived {
		t.Errorf(">→>=: %s, want Survived(変異と関係なく落ちる組で Killed にしない)", st)
	}
}

func mapsEqual[K comparable, V comparable](a, b map[K]V) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}
