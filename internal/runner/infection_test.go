package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/instrument"
)

// このファイルは、感染で選ぶ方式を、偽の toolchain の記録で確かめます。

// infModule は、Pos と Neg の 2 つの関数のモジュールです(ROR だけで 10 個)。
var infModule = map[string]string{
	"go.mod": "module example.com/inf\n\ngo 1.22\n",
	"inf.go": `package inf

func Pos(x int) bool { return x > 0 }

func Neg(x int) bool { return x < 0 }
`,
	"inf_test.go": `package inf

import "testing"

func TestA(t *testing.T) {}

func TestB(t *testing.T) {}

func TestC(t *testing.T) {}
`,
}

// infWorld は、TestA と TestB が Pos を、TestC が Neg を通る世界です。TestA は Pos のどのミュータントも検出せず、
// TestB と TestC は通る関数のミュータントをすべて検出します。感染の指定はテストが足します。
func infWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{
		"example.com/inf": {
			{name: "TestA", covers: []string{"Pos"}, weak: true},
			{name: "TestB", covers: []string{"Pos"}},
			{name: "TestC", covers: []string{"Neg"}},
		},
	}
}

// runsOf は、takeRuns の前に、実行したミュータントの「関数名 元→置換」→ 実行したテストを返します。起動ごとの
// テストを起動の順に空白でつなぎます(1 回の起動で一緒に実行したテストはカンマでつなぐ)。ミュータント 1 個の起動は
// 順に起こすので、順は決まります。
func (f *fakeToolchain) runsOf() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for _, r := range f.runs {
		fn, rest, _ := strings.Cut(r.name, " ")
		_, op, _ := strings.Cut(rest, ":")
		k := fn + " " + op
		if out[k] != "" {
			out[k] += " "
		}
		out[k] += r.tests
	}
	return out
}

func byName(results map[string]MutantResult) map[string]MutantResult {
	out := map[string]MutantResult{}
	for _, r := range results {
		out[mutantName(r.Mutant)] = r
	}
	return out
}

// TestRunInfectionSelect は、感染したテストだけを実行し、どのテストも感染しなければ実行せずに Survived にして
// 印を付けることと、--no-infection では通るテストをすべて実行することを確かめます。
func TestRunInfectionSelect(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	// TestB は Pos >→>= を実行すれば検出するが、感染しない(記録では値が変わらない)。TestA も感染しない。
	// Pos >→< は TestA だけが感染しない。
	// Pos >→!= は TestA だけが感染せず、TestB は感染するが検出しない(TestB だけを実行して Survived)。
	world["example.com/inf"][0].uninfected = []string{"Pos >→>=", "Pos >→<", "Pos >→!="}
	world["example.com/inf"][1].uninfected = []string{"Pos >→>="}
	world["example.com/inf"][1].survive = []string{"Pos >→!="}
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""

	rep, got := c.run()
	res := byName(got)
	runs := c.f.runsOf()
	if r := res["Pos >→>="]; r.Status != Survived || !r.Uninfected || !r.Narrowed || !slices.Equal(r.Tests, []string{"TestA", "TestB"}) {
		t.Errorf("Pos >→>=: %s、Uninfected %v、Narrowed %v、Tests %v; want Survived、true、true、[TestA TestB]", r.Status, r.Uninfected, r.Narrowed, r.Tests)
	}
	if _, ran := runs["Pos >→>="]; ran {
		t.Errorf("Pos >→>= を実行しました")
	}
	if r := res["Pos >→<"]; r.Status != Killed || r.KilledBy != "TestB" || runs["Pos >→<"] != "TestB" || r.Uninfected || !r.Narrowed {
		t.Errorf("Pos >→<: %s(%s)、実行したテスト %q、Uninfected %v、Narrowed %v; want Killed(TestB)、TestB、false、true",
			r.Status, r.KilledBy, runs["Pos >→<"], r.Uninfected, r.Narrowed)
	}
	if r := res["Pos >→!="]; r.Status != Survived || runs["Pos >→!="] != "TestB" || !r.Narrowed || r.Uninfected {
		t.Errorf("Pos >→!=: %s、実行したテスト %q、Narrowed %v、Uninfected %v; want Survived、TestB、true、false(一部を実行した)",
			r.Status, runs["Pos >→!="], r.Narrowed, r.Uninfected)
	}
	if r := res["Pos >→<="]; r.Status != Killed || runs["Pos >→<="] != "TestA TestB" {
		t.Errorf("Pos >→<=: %s、実行したテスト %q; want Killed、TestA と TestB を 1 本ずつ", r.Status, runs["Pos >→<="])
	}
	if r := res["Neg <→>"]; r.Status != Killed || runs["Neg <→>"] != "TestC" {
		t.Errorf("Neg <→>: %s、実行したテスト %q; want Killed、TestC", r.Status, runs["Neg <→>"])
	}
	// 起動はテスト 1 本ずつ: Pos >→< と >→!= が 1 回ずつ、>→<= と >→== が 2 回ずつ、Neg の 5 個が 1 回ずつ。
	if rep.TestRuns != 11 {
		t.Errorf("ミュータントを有効にした実行 %d 回, want 11", rep.TestRuns)
	}
	// 記録は、テストごとに 4 回だけ(自然の順 2 回と、昇順と降順)。
	for _, test := range []string{"TestA", "TestB", "TestC"} {
		if n := c.f.recordCalls["example.com/inf "+test]; n != recordPasses {
			t.Errorf("%s の記録 %d 回, want %d", test, n, recordPasses)
		}
	}
	c.f.takeRuns()

	// --no-infection: 通るテストをすべて、1 本ずつ実行する。記録はせず、テストごとに変異なしの単独の確かめをする。
	c.f.records = nil
	cfg := c.config()
	cfg.NoInfection = true
	rep, got = c.runConfig(cfg)
	res = byName(got)
	if r := res["Pos >→>="]; r.Status != Killed || r.KilledBy != "TestB" || r.Uninfected || r.Narrowed {
		t.Errorf("--no-infection: Pos >→>=: %s(%s)、Uninfected %v、Narrowed %v; want Killed(TestB)", r.Status, r.KilledBy, r.Uninfected, r.Narrowed)
	}
	if rep.TestRuns != 15 || len(c.f.records) != 0 || rep.AloneChecks != 3 {
		t.Errorf("--no-infection: 実行 %d 回、記録 %d 回、単独の確かめ %d 回; want 15、0、3", rep.TestRuns, len(c.f.records), rep.AloneChecks)
	}
}

// TestRunInfectionUnnarrowed は、感染しなかったテストを外さない場合(記録の回どうしで食い違ったテストのある単位、
// 記録が落ちたテスト、単独で落ちるテストのあるテスト元)を確かめます。食い違ったテストのある単位では全部のテストを、記録が
// 落ちて単独の確かめで通ったテストはそのテストを単独で実行し、単独で落ちるテストのあるテスト元では全テストを一緒に
// 実行します。TestA と TestB は Pos >→>= に
// 感染しないと記録され(TestB は実行すれば検出する)、TestA はどれも検出しません。
func TestRunInfectionUnnarrowed(t *testing.T) {
	parallelRun(t)
	for _, tc := range []struct {
		name     string
		set      func(a, b *fakeTest)
		want     string // Pos >→>= の実行したテスト(起動ごとに空白で区切る)。空なら実行しない
		status   Status
		narrowed bool
		records  bool // 記録するか
		// checks は、変異なしの単独の確かめの起動の回数です(-1 なら確かめない)。自然の順の記録が 1 回でも落ちた
		// テストは、単独で通ることを確かめる(順を変えた回だけが落ちたテストは確かめない)。
		checks int
	}{
		{"絞る", func(a, b *fakeTest) {}, "", Survived, true, true, 0},
		// 食い違ったテストがあれば、単位では何も外さない(2 回とも感染しなかった TestA も実行する)。
		{"1 回目だけ感染", func(a, b *fakeTest) { b.uninfected = nil; b.firstOnly = []string{"Pos >→>="} }, "TestA TestB", Killed, false, true, -1},
		{"2 回目だけ感染", func(a, b *fakeTest) { b.uninfected = nil; b.secondOnly = []string{"Pos >→>="} }, "TestA TestB", Killed, false, true, -1},
		// 単位のどれかのテストの記録が食い違えば、その位置は決定的でないかもしれないので、単位では何も外さない
		// (2 回とも感染しなかった TestB も実行する。map の順で決まる位置で、2 回とも感染しなかったテストが判定の
		// 起動では落ちることがある。2026-12-06 の計測)。
		{"別のテストの記録が食い違う", func(a, b *fakeTest) { a.uninfected = nil; a.firstOnly = []string{"Pos >→>="} }, "TestA TestB", Killed, false, true, -1},
		{"記録が落ちる", func(a, b *fakeTest) { a.recordFail = true }, "TestA", Survived, true, true, 1},
		// 2 回の記録の片方だけが落ちたテストは、通ったほうの 1 回で「感染しない」とみなさない(単独の確かめをして
		// 実行する)。
		{"1 回目の記録だけが落ちる", func(a, b *fakeTest) { b.recordFailPass = 1 }, "TestB", Killed, true, true, 1},
		{"2 回目の記録だけが落ちる", func(a, b *fakeTest) { b.recordFailPass = 2 }, "TestB", Killed, true, true, 1},
		// map の順を変えた回(昇順と降順)だけで感染したテストがあれば、自然の順の 2 回がそろっていても、その位置は
		// map の順で決まるので、単位では何も外さない。
		{"順を変えた回だけ感染", func(a, b *fakeTest) { b.uninfected = nil; b.orderOnly = []string{"Pos >→>="} }, "TestA TestB", Killed, false, true, -1},
		{"別のテストが順を変えた回だけ感染", func(a, b *fakeTest) { a.uninfected = nil; a.orderOnly = []string{"Pos >→>="} }, "TestA TestB", Killed, false, true, -1},
		// 順を変えた回の記録が落ちたテストは、そろっていないので外さない(自然の順の 2 回で単独で通ることは裏付けた)。
		{"昇順の記録だけが落ちる", func(a, b *fakeTest) { b.recordFailPass = 3 }, "TestB", Killed, true, true, 0},
		{"降順の記録だけが落ちる", func(a, b *fakeTest) { b.recordFailPass = 4 }, "TestB", Killed, true, true, 0},
		{"単独で落ちるテストがある", func(a, b *fakeTest) { a.alone = true }, "*", Killed, false, false, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world := infWorld()
			a, b := world["example.com/inf"][0], world["example.com/inf"][1]
			a.uninfected = []string{"Pos >→>="}
			b.uninfected = []string{"Pos >→>="}
			tc.set(a, b)
			c := newFakeEnv(t, infModule, world)
			c.cacheDir = ""
			rep, got := c.run()
			r := byName(got)["Pos >→>="]
			ran, ok := c.f.runsOf()["Pos >→>="]
			if tc.want == "" {
				if ok || r.Status != Survived || !r.Uninfected {
					t.Errorf("実行 %q、%s、Uninfected %v; want 実行しない Survived(Uninfected)", ran, r.Status, r.Uninfected)
				}
			} else if ran != tc.want || r.Status != tc.status || r.Uninfected || r.Narrowed != tc.narrowed {
				t.Errorf("実行したテスト %q、%s、Uninfected %v、Narrowed %v; want %q、%s、Narrowed %v",
					ran, r.Status, r.Uninfected, r.Narrowed, tc.want, tc.status, tc.narrowed)
			}
			if got := len(c.f.records) > 0; got != tc.records {
				t.Errorf("記録した: %v, want %v", got, tc.records)
			}
			if tc.checks >= 0 && rep.AloneChecks != tc.checks {
				t.Errorf("単独の確かめ %d 回, want %d", rep.AloneChecks, tc.checks)
			}
		})
	}
}

// TestRunInfectionLimit は、起動の上限を、その起動で実行するテスト 1 本の時間から決め、感染しなかったので外した
// テストの時間を入れないことを確かめます(2026-12-12 までは、
// 絞る前の単位で決めていた。外した TestA の 10 秒が入って 3×(10 秒 + 1 秒)+5 秒 = 38 秒)。
func TestRunInfectionLimit(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	a := world["example.com/inf"][0]
	a.uninfected = []string{"Pos >→>="}
	a.took = 10 * time.Second
	world["example.com/inf"][1].took = time.Second
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	c.run()
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	found := false
	for _, r := range c.f.runs {
		if !strings.HasSuffix(r.name, ":>→>=") {
			continue
		}
		found = true
		if r.tests != "TestB" || r.limit != 8*time.Second {
			t.Errorf("Pos >→>=: 実行したテスト %q、上限 %v; want TestB、8s(TestB の 3×1s+5s)", r.tests, r.limit)
		}
	}
	if !found {
		t.Error("Pos >→>= を実行していません")
	}
}

// TestRunInfectionCache は、印を使い回した結果にも付けて保存し直すことと、--no-infection では絞って出した記録を
// 1 段目でも 2 段目でも使わないことを確かめます。
func TestRunInfectionCache(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][0].uninfected = []string{"Pos >→>="}
	world["example.com/inf"][1].uninfected = []string{"Pos >→>="}
	c := newFakeEnv(t, infModule, world)
	snapPath := filepath.Join(c.cacheDir, cache.FileName)
	saved := func(step string) cache.Entry {
		t.Helper()
		b, err := os.ReadFile(snapPath)
		if err != nil {
			t.Fatal(err)
		}
		var s cache.Snapshot
		if err := json.Unmarshal(b, &s); err != nil {
			t.Fatal(err)
		}
		if s.Format != 9 {
			t.Errorf("%s: 形式の版 %d, want 9", step, s.Format)
		}
		for _, e := range s.Packages["example.com/inf"].Mutants {
			if e.Uninfected {
				return e
			}
		}
		t.Fatalf("%s: 印の付いた記録がありません", step)
		return cache.Entry{}
	}
	check := func(step string, got map[string]MutantResult, reused bool) {
		t.Helper()
		r := byName(got)["Pos >→>="]
		if r.Status != Survived || !r.Uninfected || !r.Narrowed || r.Reused != reused {
			t.Errorf("%s: Pos >→>= は %s、Uninfected %v、Narrowed %v、Reused %v; want Survived、true、true、%v", step, r.Status, r.Uninfected, r.Narrowed, r.Reused, reused)
		}
	}

	_, got := c.run()
	check("1 回目", got, false)
	if e := saved("1 回目"); !e.Narrowed || e.Status != "Survived" {
		t.Errorf("1 回目: 記録 %+v", e)
	}
	c.f.takeRuns()

	// 何も変えない: 1 段目で全部を使い回し、印も残す。
	rep, got := c.run()
	check("2 回目", got, true)
	saved("2 回目")
	if rep.TestRuns != 0 || len(c.f.takeRuns()) != 0 {
		t.Errorf("2 回目: 実行 %d 回, want 0", rep.TestRuns)
	}

	// Neg を書き換える: パッケージのハッシュが変わるので 2 段目。Pos の記録は 2 段目で使い回し、印も残す。
	c.edit("inf.go", "x < 0", "x < 0 && true")
	_, got = c.run()
	check("Neg の書き換えのあと", got, true)
	saved("Neg の書き換えのあと")
	if runs := c.f.runsOf(); runs["Pos >→>="] != "" {
		t.Errorf("Neg の書き換えのあと: Pos >→>= を実行しました")
	}
	c.f.takeRuns()

	// --no-infection: 1 段目も 2 段目も、絞って出した Pos >→>= の記録を使わずに、通るテストをすべて実行する。
	cfg := c.config()
	cfg.NoInfection = true
	rep, got = c.runConfig(cfg)
	r := byName(got)["Pos >→>="]
	if r.Status != Killed || r.KilledBy != "TestB" || r.Reused {
		t.Errorf("--no-infection: Pos >→>= は %s(%s)、Reused %v; want Killed(TestB)、実行し直し", r.Status, r.KilledBy, r.Reused)
	}
	if runs := c.f.takeRuns(); len(runs) != 1 || rep.Reused != 9 {
		t.Errorf("--no-infection: 実行 %v、使い回し %d; want Pos >→>= の 1 回と 9", runs, rep.Reused)
	}
	// 同じ --no-infection をもう一度: 全部を実行して出した記録なので、1 段目で使い回す。
	if rep, _ = c.runConfig(cfg); rep.TestRuns != 0 || rep.Reused != 10 {
		t.Errorf("--no-infection の 2 回目: 実行 %d 回、使い回し %d; want 0 と 10", rep.TestRuns, rep.Reused)
	}
	// 既定に戻す: 全部を実行して出した記録は使ってよい(印は付かない)。
	if rep, _ = c.run(); rep.TestRuns != 0 || rep.Reused != 10 {
		t.Errorf("既定に戻した回: 実行 %d 回、使い回し %d; want 0 と 10", rep.TestRuns, rep.Reused)
	}
}

// TestRunInfectionCrossPackage は、ほかのテスト元でも感染で絞ることと、印はどのテスト元でも感染しなかったときだけ
// 付くことを確かめます(--cross-package=all)。記録はテスト元のテストごとに 1 回の Run で 2 回だけです。
func TestRunInfectionCrossPackage(t *testing.T) {
	parallelRun(t)
	for _, tc := range []struct {
		name       string
		zeroInfect bool // e2e.TestZero が b.Pos >→>= に感染する
		want       Status
		uninfected bool
	}{
		{"e2e だけが感染する", true, Killed, false},
		{"どのテスト元でも感染しない", false, Survived, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world := crossWorld()
			world["example.com/cross/a"][0].uninfected = []string{"example.com/cross/b.Pos >→>="}
			if !tc.zeroInfect {
				world["example.com/cross/e2e"][0].uninfected = []string{"example.com/cross/b.Pos >→>="}
			}
			c := newFakeEnv(t, crossModule, world)
			c.cacheDir = ""
			c.f.list = realToolchain{}.listDeps
			cfg := c.config()
			cfg.Mutators = nil
			cfg.CrossPackage = true // 全部の範囲(既定)
			_, got := c.runConfig(cfg)
			var r MutantResult
			for _, x := range got {
				if crossKey(x) == "b/Pos:>→>=" {
					r = x
				}
			}
			if r.Status != tc.want || r.Uninfected != tc.uninfected {
				t.Errorf("b.Pos >→>=: %s、Uninfected %v; want %s、%v", r.Status, r.Uninfected, tc.want, tc.uninfected)
			}
			for _, run := range c.f.runs {
				if strings.HasSuffix(run.name, ":>→>=") && strings.HasPrefix(run.name, "Pos ") && run.src == "example.com/cross/a" {
					t.Errorf("感染しない a のテストで実行しました: %+v", run)
				}
			}
			for k, n := range c.f.recordCalls {
				if n != recordPasses {
					t.Errorf("%s の記録 %d 回, want %d", k, n, recordPasses)
				}
			}
		})
	}
}

// infVarModule は、位置を含むブロックがない場所(パッケージ変数の初期化)のミュータントのあるモジュールです。
var infVarModule = map[string]string{
	"go.mod": "module example.com/infvar\n\ngo 1.22\n",
	"v.go": `package infvar

var limit = base() > 3

func base() int { return 4 }
`,
	"v_test.go": `package infvar

import "testing"

func TestA(t *testing.T) {}

func TestB(t *testing.T) {}
`,
}

// TestRunInfectionUnknownPosition は、位置を含むブロックがない単位(全テストの u.all)も感染で絞ることを確かめます
// (記録は位置によらないので)。Tests と AllTests は絞る前のままです。
func TestRunInfectionUnknownPosition(t *testing.T) {
	parallelRun(t)
	world := map[string][]*fakeTest{
		"example.com/infvar": {
			{name: "TestA", covers: []string{"base"}, uninfected: []string{"limit >→>="}},
			{name: "TestB", covers: []string{"base"}, uninfected: []string{"limit >→>="}},
		},
	}
	c := newFakeEnv(t, infVarModule, world)
	c.cacheDir = ""
	_, got := c.run()
	res := byName(got)
	r, ok := res["limit >→>="]
	if !ok {
		t.Fatalf("limit >→>= がありません: %v", slices.Collect(func(yield func(string) bool) {
			for k := range res {
				if !yield(k) {
					return
				}
			}
		}))
	}
	if r.Status != Survived || !r.Uninfected || !r.AllTests || !slices.Equal(r.Tests, []string{"TestA", "TestB"}) {
		t.Errorf("limit >→>=: %s、Uninfected %v、AllTests %v、Tests %v; want Survived、true、true、[TestA TestB]", r.Status, r.Uninfected, r.AllTests, r.Tests)
	}
	runs := c.f.runsOf()
	if _, ran := runs["limit >→>="]; ran {
		t.Error("limit >→>= を実行しました")
	}
	// ほかの位置のないミュータントは、両方のテストが感染するので、1 本ずつ両方を実行する(どちらも検出しない)。
	if got := runs["limit >→<"]; got != "TestA TestB" {
		t.Errorf("limit >→<: 実行したテスト %q, want TestA と TestB を 1 本ずつ", got)
	}
}

// TestEnvironRecord は、gomutator が起動するテストバイナリの環境から、記録の環境変数(記録のファイルと map の順)を
// 除くことを確かめます(gomutator を自分に当てたとき、runner のテストの中の gomutator が起動するテストバイナリが、
// 外側の記録のファイルに違う ID を書かず、外側の順を継がないため)。
func TestEnvironRecord(t *testing.T) {
	t.Setenv("GOMUTATOR_RECORD", "x.txt")
	t.Setenv("GOMUTATOR_MAPORDER", "asc")
	for _, kv := range environ(3) {
		if u := strings.ToUpper(kv); strings.HasPrefix(u, "GOMUTATOR_RECORD=") || strings.HasPrefix(u, "GOMUTATOR_MAPORDER=") {
			t.Errorf("記録の環境変数が残っています: %s", kv)
		}
	}
}

// expectUninfected は、感染で選ぶ前に実行していたミュータントの数 before(テスト元が 1 つのとき)に対して、印のない
// 実行したミュータントと、印の付いた(記録でどのテストも感染しなかった。速いテストは実行したかもしれない)ミュータントの
// 和が before で、印の付いたものはどれも Survived であることを確かめます。起動の回数(TestRuns)はテスト 1 本ずつ
// なので、ミュータントの数とは別です。
func expectUninfected(t *testing.T, rep *Report, before int) {
	t.Helper()
	n, ran := 0, 0
	for _, r := range rep.Results {
		switch {
		case r.Uninfected:
			n++
			// 速いテストは感染しなくても実行するので、Narrowed とは限らない(plan)。
			if r.Status != Survived {
				t.Errorf("%s %s: 印が付いているのに %s", r.Scope, key(r), r.Status)
			}
		case !r.Reused && r.Status != NoCoverage && r.Status != CompileError:
			ran++
		}
	}
	if ran+n != before {
		t.Errorf("実行したミュータント %d 個と、実行しなかった %d 個の和が %d, want %d", ran, n, ran+n, before)
	}
	if rep.TestRuns < ran {
		t.Errorf("起動 %d 回が、実行したミュータント %d 個より少ない", rep.TestRuns, ran)
	}
}

// infRealModule は、本物の go で感染の記録を確かめるモジュールです。パッケージ変数の初期化(位置を含むブロックが
// ない)、tag のない switch の case の式、短絡評価、テストが自分を再実行した子プロセスの中だけで値が変わる場所
// (Half。親は Half(0) で通るだけで、子が Half(9) を計算する)を含みます。
var infRealModule = map[string]string{
	"go.mod": "module example.com/rinf\n\ngo 1.22\n",
	"rinf.go": `package rinf

var Limit = threshold() > 3

func threshold() int { return 4 }

func Classify(x int) string {
	switch {
	case x < 0:
		return "neg"
	case x > 100:
		return "big"
	}
	return "small"
}

func Both(a, b int) bool { return a > 0 && b > 0 }

func Add(a, b int) int {
	s := a + b
	return s
}

func Half(x int) int { return x / 2 }
`,
	"rinf_test.go": `package rinf

import (
	"os"
	"os/exec"
	"strconv"
	"testing"
)

func TestLimit(t *testing.T) {
	if !Limit {
		t.Fatal("Limit")
	}
}

func TestClassify(t *testing.T) {
	if Classify(-5) != "neg" || Classify(500) != "big" || Classify(50) != "small" {
		t.Fatal("Classify")
	}
}

func TestBoth(t *testing.T) {
	if Both(-1, 5) || !Both(3, 4) {
		t.Fatal("Both")
	}
}

func TestAdd(t *testing.T) {
	if Add(2, 3) != 5 {
		t.Fatal("Add")
	}
}

func TestChild(t *testing.T) {
	if os.Getenv("RINF_CHILD") == "1" {
		os.Stdout.WriteString(strconv.Itoa(Half(9)))
		os.Exit(0)
	}
	if Half(0) != 0 {
		t.Fatal("Half(0)")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestChild$")
	cmd.Env = append(os.Environ(), "RINF_CHILD=1")
	out, err := cmd.Output()
	if err != nil || string(out) != "4" {
		t.Fatalf("子: %q %v", out, err)
	}
}
`,
}

// TestRunInfectionReal は、本物の go で、感染で選んだ判定が、通るテストをすべて実行した判定(--no-infection)と
// すべてのミュータントで同じになることと、印が手で導いたミュータントにだけ付くことを確かめます。
func TestRunInfectionReal(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, infRealModule)
	// 速いテストを外さない線引き(fastTestLimit)は切る。切らないと、テストの時間が線引きの前後のどちらになるかで、
	// 下の「実行が減る」が機械の速さと負荷で揺れる(2026-12-07 に、gomutator 自身に当てた実行で、カバレッジの
	// 測定と記録の中でこのテストが落ち、runner の全ミュータントを一緒の実行にした)。
	run := func(noInf bool) *Report {
		t.Helper()
		rep, err := Run(context.Background(), Config{Parallel: testParallel, Dir: dir, NoInfection: noInf, keepFast: -1})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	inf, all := run(false), run(true)
	if len(inf.Results) != len(all.Results) || len(inf.Results) == 0 {
		t.Fatalf("ミュータントの数 %d と %d", len(inf.Results), len(all.Results))
	}
	var uninfected []string
	for i, r := range inf.Results {
		a := all.Results[i]
		name := strings.TrimPrefix(r.Scope, "func ") + " " + key(r)
		if r.Key != a.Key || r.Status != a.Status {
			t.Errorf("%s: 感染で選ぶと %s、すべて実行すると %s", name, r.Status, a.Status)
		}
		if a.Narrowed || a.Uninfected {
			t.Errorf("%s: --no-infection なのに印が付いています", name)
		}
		if r.Uninfected {
			uninfected = append(uninfected, name)
		}
	}
	slices.Sort(uninfected)
	// 手で導いた、どのテストでも値が変わらないもの(「スコープ 行:元→置換」)。
	//   - Limit(3 行目): threshold() は 4 なので、>= と != は > と同じ true。
	//   - Classify: -5、500、50 は境界(0 と 100)を通らないので、x < 0 の <→<= と x > 100 の >→>= は同じ。
	//     <→!= は 500 と 50 で、>→!= は 50 で値が変わる(-5 では x > 100 は評価されない)。
	//   - Both(17 行目): a > 0 は a = -1、3 で >→>= が同じ(>→!= は -1 で違う)。b > 0 は a = 3 のときの b = 4 でしか
	//     評価されない(-1 のときは短絡)ので、>→>= と >→!= が同じ。
	//   - Add: s := a + b の + → - は 2-3 = -1 で違い、return s のゼロ値も 5 で違う。
	//   - Half: 親の Half(0) では / → * は同じだが、子の Half(9) で違う(子の感染も同じファイルに足す)。
	want := []string{
		"Both 17:>→!=", "Both 17:>→>=", "Both 17:>→>=", "Classify 11:>→>=", "Classify 9:<→<=",
		"var Limit 3:>→!=", "var Limit 3:>→>=",
	}
	if !slices.Equal(uninfected, want) {
		t.Errorf("印の付いたミュータント:\n got %q\nwant %q", uninfected, want)
	}
	for _, r := range inf.Results {
		if strings.HasSuffix(r.Scope, " Half") && r.Mutator == "AOR" && r.Status != Killed {
			t.Errorf("Half の %s: %s, want Killed(子の感染を記録していない)", key(r), r.Status)
		}
	}
	if inf.TestRuns >= all.TestRuns {
		t.Errorf("実行 %d 回(すべて実行すると %d 回)。減っていない", inf.TestRuns, all.TestRuns)
	}
}

// TestRunInfectionMarkFirst は、パッケージの先頭のミュータントの印を、2 段目で使い回したあとも保つことと、
// 感染で絞って出した Killed も --no-infection では使い回さないことを確かめます(実行の添字の配列を
// 共有していて、ほかのミュータントが検出されると、先頭の印が消えていた)。
func TestRunInfectionMarkFirst(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	// Pos >→< は Pos の最初のミュータントで、どちらのテストも感染しない。Pos >→<= は TestA だけが感染しない
	// (TestB だけで実行して検出する)。
	world["example.com/inf"][0].uninfected = []string{"Pos >→<", "Pos >→<="}
	world["example.com/inf"][1].uninfected = []string{"Pos >→<"}
	c := newFakeEnv(t, infModule, world)
	_, got := c.run()
	if r := byName(got)["Pos >→<"]; r.ID != 0 || !r.Uninfected {
		t.Fatalf("1 回目: Pos >→< は ID %d、Uninfected %v; want 0、true", r.ID, r.Uninfected)
	}
	if r := byName(got)["Pos >→<="]; r.Status != Killed || !r.Narrowed || r.Uninfected {
		t.Errorf("1 回目: Pos >→<= は %s、Narrowed %v、Uninfected %v; want Killed、true、false", r.Status, r.Narrowed, r.Uninfected)
	}
	// Neg を書き換えると、Neg のミュータントを実行して検出し、Pos は 2 段目で使い回す。
	c.edit("inf.go", "x < 0", "x < 0 && true")
	_, got = c.run()
	if r := byName(got)["Pos >→<"]; r.Status != Survived || !r.Reused || !r.Uninfected || !r.Narrowed {
		t.Errorf("Neg の書き換えのあと: Pos >→< は %s、Reused %v、Uninfected %v、Narrowed %v; want Survived、true、true、true", r.Status, r.Reused, r.Uninfected, r.Narrowed)
	}
	c.f.takeRuns()
	cfg := c.config()
	cfg.NoInfection = true
	_, got = c.runConfig(cfg)
	for _, name := range []string{"Pos >→<", "Pos >→<="} {
		if r := byName(got)[name]; r.Status != Killed || r.KilledBy != "TestB" || r.Reused {
			t.Errorf("--no-infection: %s は %s(%s)、Reused %v; want Killed(TestB)、実行し直し", name, r.Status, r.KilledBy, r.Reused)
		}
	}
	if runs := c.f.runsOf(); runs["Pos >→<="] != "TestA TestB" {
		t.Errorf("--no-infection: Pos >→<= で実行したテスト %q, want TestA と TestB を 1 本ずつ", runs["Pos >→<="])
	}
}

// TestRunInfectionLongPattern は、単位のテストが多く、感染したテストを並べた -test.run が長すぎる場合も、1 本ずつ
// 実行するので、感染しないテストを外せる(印を付ける)ことを確かめます(前の形では、組の正規表現が長すぎると全テストを
// 実行することになるので、絞らなかった)。
func TestRunInfectionLongPattern(t *testing.T) {
	parallelRun(t)
	var tests []*fakeTest
	for i := 0; len(tests)*100 <= maxRunPattern+100; i++ {
		tests = append(tests, &fakeTest{name: fmt.Sprintf("TestLess%095d", i), covers: []string{"Less"}, survive: []string{"Less <→<="}})
	}
	// 最初のテストだけが Less <→<= に感染しない。残りの組も長すぎる。
	tests[0].uninfected = []string{"Less <→<="}
	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/lp\n\ngo 1.22\n",
		"a.go":      "package lp\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package lp\n",
	}, map[string][]*fakeTest{"example.com/lp": tests})
	c.cacheDir = ""
	_, got := c.run()
	r := byName(got)["Less <→<="]
	if r.Status != Survived || !r.Narrowed || r.Uninfected {
		t.Errorf("Less <→<=: %s、Narrowed %v、Uninfected %v; want Survived、true、false", r.Status, r.Narrowed, r.Uninfected)
	}
	l := c.f.launches("Less <→<=")
	if len(l) != len(tests)-1 || slices.Contains(l, tests[0].name) {
		t.Errorf("Less <→<=: 起動 %d 回(%s を含む: %v), want %d 回(感染しない %s を外して 1 本ずつ)",
			len(l), tests[0].name, slices.Contains(l, tests[0].name), len(tests)-1, tests[0].name)
	}
}

// TestReadRecord は、記録のファイルの読み方を確かめます。ファイルがなければ、どのミュータントにも感染していない
// (空の集合)。壊れた行と負の ID は読めない(nil。呼び出し側は絞らない)。
func TestReadRecord(t *testing.T) {
	dir := t.TempDir()
	if r := readRecord(filepath.Join(dir, "none.txt")); r == nil || r.infects(instrumentMutant(0)) {
		t.Errorf("ファイルがない: %v; want 空の集合", r)
	}
	for _, tc := range []struct {
		name, data string
		ok         bool
		want       []int
	}{
		{"ok.txt", "3\n130\n64\n", true, []int{3, 64, 130}},
		{"empty.txt", "", true, nil},
		{"torn.txt", "3\n13", false, nil}, // 最後の行が改行で終わらない(書きかけ)
		{"broken.txt", "3\n1x\n", false, nil},
		{"neg.txt", "-1\n", false, nil},
		{"blank.txt", "3\n\n", false, nil},
		{"map.txt", "3\nmap\n64\n", true, []int{3, 64}}, // map の行は、包んだ map の range に来たこと
		{"maptorn.txt", "3\nma", false, nil},
	} {
		p := filepath.Join(dir, tc.name)
		if err := os.WriteFile(p, []byte(tc.data), 0o644); err != nil {
			t.Fatal(err)
		}
		r := readRecord(p)
		if (r != nil) != tc.ok {
			t.Errorf("%s: %v, want 読める %v", tc.name, r, tc.ok)
			continue
		}
		for id := 0; id < 200 && r != nil; id++ {
			if got := r.infects(instrumentMutant(id)); got != slices.Contains(tc.want, id) {
				t.Errorf("%s: ID %d の感染 %v", tc.name, id, got)
			}
		}
		if r != nil && r.reachedMap() != (tc.name == "map.txt") {
			t.Errorf("%s: 包んだ range に来た %v", tc.name, r.reachedMap())
		}
	}
	if r := readRecord(filepath.Join(dir, "none.txt")); r == nil || r.reachedMap() {
		t.Errorf("ファイルがない: 包んだ range に来たことになっています")
	}
}

func instrumentMutant(id int) instrument.Mutant { return instrument.Mutant{ID: id} }

// TestRecordTestReal は、本物のテストバイナリで、記録の実行が落ちたときと時間切れのときに nil(どのミュータントにも
// 感染したとみなす)を返し、通ったときは記録を読む(なければ空の集合)ことを確かめます。map の順(order)は、
// GOMUTATOR_MAPORDER で渡します(TestOrder は、それを見て書く)。
func TestRecordTestReal(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, map[string]string{
		"go.mod": "module example.com/rec\n\ngo 1.22\n",
		"rec_test.go": `package rec

import (
	"os"
	"testing"
	"time"
)

func TestWrite(t *testing.T) {
	if err := os.WriteFile(os.Getenv("GOMUTATOR_RECORD"), []byte("5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestNone(t *testing.T) {}

func TestOrder(t *testing.T) {
	if os.Getenv("GOMUTATOR_MAPORDER") != "desc" {
		return
	}
	if err := os.WriteFile(os.Getenv("GOMUTATOR_RECORD"), []byte("7\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFail(t *testing.T) { t.Fatal("x") }

func TestHang(t *testing.T) { time.Sleep(time.Hour) }
`,
	})
	bin := filepath.Join(dir, "rec.test.exe")
	cmd := exec.Command("go", "test", "-c", "-o", bin, ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	ctx := context.Background()
	for _, tc := range []struct {
		test  string
		order string
		ok    bool
		id    int // 感染したはずの ID(-1 ならなし)
	}{
		{"TestWrite", "", true, 5},
		{"TestNone", "", true, -1},
		{"TestOrder", "", true, -1},
		{"TestOrder", "asc", true, -1},
		{"TestOrder", "desc", true, 7},
		{"TestFail", "", false, -1},
		{"TestHang", "", false, -1},
	} {
		file := filepath.Join(dir, tc.test+".txt")
		r, took, err := recordTest(ctx, bin, dir, tc.test, file, tc.order, 3*time.Second)
		if err != nil {
			t.Fatalf("%s: %v", tc.test, err)
		}
		if (r != nil) != tc.ok {
			t.Errorf("%s: %v, want 読める %v", tc.test, r, tc.ok)
			continue
		}
		if r != nil && took <= 0 {
			t.Errorf("%s(%q): かかった時間 %v, want 0 より長い(判定の起動の上限の下限に使う)", tc.test, tc.order, took)
		}
		if r != nil && tc.id >= 0 && !r.infects(instrumentMutant(tc.id)) {
			t.Errorf("%s(%q): ID %d に感染していない", tc.test, tc.order, tc.id)
		}
		if r != nil && tc.id < 0 && r.infects(instrumentMutant(7)) {
			t.Errorf("%s(%q): ID 7 に感染した", tc.test, tc.order)
		}
		if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: 記録のファイルが残っています", tc.test)
		}
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := recordTest(cctx, bin, dir, "TestNone", filepath.Join(dir, "c.txt"), "", time.Minute); err == nil {
		t.Error("取り消したのにエラーにならない")
	}
}

// TestRunInfectionMarkAfterNoInfection は、--no-infection の回に出した Survived を、既定の回で使い回さずに判定し直し、
// 「記録では値が変わらない」の印を出すことを確かめます(使い回すと、既定の回なのに印が消えた)。
// Killed は、どちらの回の記録も使い回します(落ちたテストで裏付けられ、印もない)。
func TestRunInfectionMarkAfterNoInfection(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][0].uninfected = []string{"Pos >→>="}
	world["example.com/inf"][1].uninfected = []string{"Pos >→>="}
	world["example.com/inf"][1].survive = []string{"Pos >→>="}
	c := newFakeEnv(t, infModule, world)
	if r := byName(func() map[string]MutantResult { _, g := c.run(); return g }())["Pos >→>="]; !r.Uninfected {
		t.Fatalf("1 回目: Pos >→>= の印がない")
	}
	cfg := c.config()
	cfg.NoInfection = true
	c.runConfig(cfg)
	c.f.takeRuns()
	rep, got := c.run()
	r := byName(got)["Pos >→>="]
	if r.Status != Survived || !r.Uninfected || r.Reused {
		t.Errorf("--no-infection のあとの既定: Pos >→>= は %s、Uninfected %v、Reused %v; want Survived、true、判定し直し", r.Status, r.Uninfected, r.Reused)
	}
	if rep.Reused != 9 {
		t.Errorf("--no-infection のあとの既定: 使い回し %d 個, want 9(Pos >→>= のほかは Killed)", rep.Reused)
	}
}
