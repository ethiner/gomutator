package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/instrument"
)

// firstBigModule は、map の順で感染が決まる場所のあるモジュールです。y を先に、x を
// あとに入れた 2 要素の map は、自然の順ではほとんど y から回り、y で返すので、x の値は場所に来ません。v > 10 → v != 10
// は x(5)でだけ値が変わるので、自然の順の記録はたいてい感染を見ず、判定の起動ではときどき(x から回ったとき)落ちます。
var firstBigModule = map[string]string{
	"go.mod": "module example.com/firstbig\n\ngo 1.23\n",
	"f.go": `package firstbig

func FirstBig(m map[string]int) string {
	for k, v := range m {
		if v > 10 {
			return k
		}
	}
	return ""
}

func Pos(x int) bool { return x > 0 }
`,
	"f_test.go": `package firstbig

import "testing"

func TestFirstBig(t *testing.T) {
	m := map[string]int{}
	m["y"] = 20
	m["x"] = 5
	if got := FirstBig(m); got != "y" {
		t.Fatalf("FirstBig = %q", got)
	}
}

func TestPos(t *testing.T) {
	if !Pos(1) || Pos(0) {
		t.Fatal("Pos")
	}
}
`,
}

// TestRunMapOrderFirstBig は、記録で map の range をキーの昇順と降順でも回すので、自然の順ではたまにしか場所に来ない
// x の値で感染する v > 10 → v != 10 を、記録で感染しなかったとみなさず(Uninfected にせず)、テストを実行することを
// 確かめます。2 段目の前は、自然の順の 2 回の記録がどちらも y から回る率(約 77%)で、テストを外していました。
// 速いテストを外さない 1 段目と分けるため、keepFast を切ります。map の range に来ない TestPos は、自然の順の 2 回で
// map の行がないので、順を変えた回を省きます(記録は TestFirstBig が 4 回、TestPos が 2 回)。
func TestRunMapOrderFirstBig(t *testing.T) {
	if testing.Short() {
		t.Skip("go build を使う")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, firstBigModule)
	for i := range 3 {
		rep, err := Run(context.Background(), Config{Parallel: testParallel, Mutators: rorOnly, Dir: dir, keepFast: -1})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, r := range rep.Results {
			if !strings.HasSuffix(r.Scope, " FirstBig") || r.Replacement != "!=" {
				continue
			}
			found = true
			if r.Uninfected || r.Status != Killed && r.Status != Survived {
				t.Errorf("%d 回目: v > 10 → v != 10 が %s、Uninfected %v; want 実行した Survived か Killed", i+1, r.Status, r.Uninfected)
			}
		}
		if !found {
			t.Fatalf("v > 10 → v != 10 がありません")
		}
		if rep.RecordRuns != recordPasses+2 || rep.RecordSkips != 2 {
			t.Errorf("記録 %d 回、省いた回 %d, want %d と 2(TestFirstBig を 4 回、TestPos を 2 回)", rep.RecordRuns, rep.RecordSkips, recordPasses+2)
		}
	}
}

// callerModule は、呼び出し元の関数の名前を見るテストのあるモジュールです。map の range を包むと、range の本体は
// 関数(each-range1)になるので、TestCaller は包んだときだけ落ちます。
var callerModule = map[string]string{
	"go.mod": "module example.com/caller\n\ngo 1.23\n",
	"c.go": `package caller

func each(m map[string]int, f func(string)) {
	for k := range m {
		f(k)
	}
}

func Pos(x int) bool { return x > 0 }
`,
	"c_test.go": `package caller

import (
	"runtime"
	"testing"
)

func TestCaller(t *testing.T) {
	each(map[string]int{"a": 1}, func(string) {
		pc, _, _, _ := runtime.Caller(1)
		if name := runtime.FuncForPC(pc).Name(); name != "example.com/caller.each" {
			t.Fatalf("呼び出し元 = %s", name)
		}
	})
}

func TestPos(t *testing.T) {
	if !Pos(1) || Pos(0) {
		t.Fatal("Pos")
	}
}
`,
}

// TestRunMapRangeFallback は、変異なしの実行が map の range を包んだときだけ落ちるなら、そのパッケージの包みを外して
// ビルドし直し、止めずに判定して、警告を出すことを確かめます。
func TestRunMapRangeFallback(t *testing.T) {
	if testing.Short() {
		t.Skip("go build を使う")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, callerModule)
	rep, err := Run(context.Background(), Config{Parallel: testParallel, Mutators: rorOnly, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Count(Killed) == 0 {
		t.Errorf("Pos のミュータントを 1 つも検出していません: %+v", rep.Results)
	}
	want := "example.com/caller のテストは、map の range を包むと変異なしの実行で落ちたので、example.com/caller の map の range を包まずにビルドし直しました"
	if len(rep.Warnings) != 1 || !strings.HasPrefix(rep.Warnings[0], want) {
		t.Errorf("警告 = %q, want %q で始まる 1 つ", rep.Warnings, want)
	}
}

// unwrapTC は、unwrapMapRanges を確かめる toolchain です。切り替え用のバイナリのビルドで、overlay のどれかのファイルが
// map の range を包んでいたかを覚え、変異なしの実行は、包んだバイナリか、always なら常に落ちます。ほかの呼び出しは
// しない(埋め込んだ nil の toolchain で panic する)。
type unwrapTC struct {
	toolchain
	always  bool
	wrapped map[string]bool // バイナリ → 包んでいたか
	builds  []bool          // ビルドごとの包み
	// flaky は、包みと関係なく落ちる変異なしの実行の残りの回数です(揺れ)。failBuild なら、ビルドが(コンパイル
	// エラーでなく)失敗します。
	flaky     int
	failBuild bool
	// onBaseline があれば、変異なしの実行のたびに、実行したバイナリで呼びます。
	onBaseline func(bin string)
}

func (u *unwrapTC) buildSwitch(_ context.Context, _, _, overlay, out string) (string, error) {
	if u.failBuild {
		return "", fmt.Errorf("偽のビルドの失敗")
	}
	b, err := os.ReadFile(overlay)
	if err != nil {
		return "", err
	}
	var o struct{ Replace map[string]string }
	if err := json.Unmarshal(b, &o); err != nil {
		return "", err
	}
	seq := false
	for _, dst := range o.Replace {
		src, err := os.ReadFile(dst)
		if err != nil {
			return "", err
		}
		seq = seq || strings.Contains(string(src), "_gomutator_seq(")
	}
	u.wrapped[out] = seq
	u.builds = append(u.builds, seq)
	return "", nil
}

func (u *unwrapTC) baseline(_ context.Context, bin, _ string, _ []string) (time.Duration, error) {
	if u.onBaseline != nil {
		u.onBaseline(bin)
	}
	if u.flaky > 0 {
		u.flaky--
		return 0, fmt.Errorf("%w: exit status 1\n--- FAIL: TestF (0.00s)%w", errBaselineFailed, fakeExit{})
	}
	if u.always || u.wrapped[bin] {
		return 0, fmt.Errorf("%w: exit status 1\n--- FAIL: TestF (0.00s)%w", errBaselineFailed, fakeExit{})
	}
	return time.Millisecond, nil
}

// TestUnwrapMapRanges は、変異なしの実行が落ちたとき、テスト元のパッケージの map の range の包みを外してビルドし直し、
// 通れば包みを外したままにして警告を残し、外しても落ちるなら(包みのせいではない)、外した包みとバイナリを戻すことを
// 確かめます(あとでビルドするパッケージの包みを黙って消したままにしない)。
func TestUnwrapMapRanges(t *testing.T) {
	if testing.Short() {
		t.Skip("go list を使う")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, map[string]string{
		"go.mod":    "module example.com/unwrap\n\ngo 1.23\n",
		"u.go":      "package unwrap\n\nfunc F(m map[int]int) int {\n\tn := 0\n\tfor k := range m {\n\t\tif k > 0 {\n\t\t\tn++\n\t\t}\n\t}\n\treturn n\n}\n",
		"u_test.go": "package unwrap\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) {\n\tif F(map[int]int{1: 1}) != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
	})
	pkgs, err := instrument.Load(dir, []string{"./..."})
	if err != nil {
		t.Fatal(err)
	}
	for _, always := range []bool{false, true} {
		in, err := instrument.New(pkgs, instrument.Options{Mutators: rorOnly})
		if err != nil {
			t.Fatal(err)
		}
		tmp := t.TempDir()
		tc := &unwrapTC{always: always, wrapped: map[string]bool{"orig": true}}
		b := &builder{dir: dir, tmp: tmp, in: in, excluded: map[int]string{}, tc: tc}
		if err := b.regenerate(); err != nil {
			t.Fatal(err)
		}
		e := &runEnv{tmp: tmp, b: b, tc: tc, rep: &Report{}}
		s := &testSource{path: "example.com/unwrap", dir: dir, bin: "orig"}
		err = e.baseline(context.Background(), s)
		if !always {
			if err != nil || !s.baselined || !strings.Contains(s.bin, "nomap0") || in.MapRanges() != 0 || len(b.mapWarnings) != 1 {
				t.Errorf("包みのせいで落ちる: err %v、bin %s、残りの包み %d、警告 %q", err, s.bin, in.MapRanges(), b.mapWarnings)
			}
			continue
		}
		if err == nil || s.baselineErr == nil || s.bin != "orig" || in.MapRanges() != 1 || len(b.mapWarnings) != 0 {
			t.Errorf("包みと関係なく落ちる: err %v、bin %s、残りの包み %d、警告 %q", err, s.bin, in.MapRanges(), b.mapWarnings)
		}
		// 外したビルドは包みなしで、戻したあとの overlay は包む。
		if !slices.Equal(tc.builds, []bool{false}) {
			t.Errorf("ビルドの包み = %v, want [false]", tc.builds)
		}
		if _, err := tc.buildSwitch(context.Background(), dir, s.path, b.overlay, "after"); err != nil || !tc.wrapped["after"] {
			t.Errorf("戻したあとの overlay が包んでいません(err %v)", err)
		}
	}
}

// newUnwrapEnv は、files のモジュールを読み込み、unwrapMapRanges を確かめる runEnv を作ります。
func newUnwrapEnv(t *testing.T, files map[string]string, tc *unwrapTC) (*runEnv, *instrument.Instrumenter, string) {
	t.Helper()
	dir := t.TempDir()
	writeModule(t, dir, files)
	pkgs, err := instrument.Load(dir, []string{"./..."})
	if err != nil {
		t.Fatal(err)
	}
	in, err := instrument.New(pkgs, instrument.Options{Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	b := &builder{dir: dir, tmp: tmp, in: in, excluded: map[int]string{}, tc: tc}
	if err := b.regenerate(); err != nil {
		t.Fatal(err)
	}
	return &runEnv{tmp: tmp, b: b, tc: tc, rep: &Report{}}, in, dir
}

var unwrapModule = map[string]string{
	"go.mod":    "module example.com/unwrap\n\ngo 1.23\n",
	"u.go":      "package unwrap\n\nfunc F(m map[int]int) int {\n\tn := 0\n\tfor k := range m {\n\t\tif k > 0 {\n\t\t\tn++\n\t\t}\n\t}\n\treturn n\n}\n",
	"u_test.go": "package unwrap\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) {\n\tif F(map[int]int{1: 1}) != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
}

// TestUnwrapMapRangesFlaky は、変異なしの実行が包みと関係なく 1 回だけ落ちた(揺れ)とき、包みを外して通っても、
// 包んだバイナリでもう 1 回実行して通るなら、包みのせいとみなさず、包みとバイナリを戻して警告を出さず、最初の実行の
// とおり変異なしで落ちたとして扱うことを確かめます(包みのないパッケージと同じ。
// 揺れを黙って通さない)。
func TestUnwrapMapRangesFlaky(t *testing.T) {
	if testing.Short() {
		t.Skip("go list を使う")
	}
	parallelRun(t)
	tc := &unwrapTC{flaky: 1, wrapped: map[string]bool{"orig": false}}
	e, in, dir := newUnwrapEnv(t, unwrapModule, tc)
	s := &testSource{path: "example.com/unwrap", dir: dir, bin: "orig"}
	err := e.baseline(context.Background(), s)
	if err == nil || s.baselined || s.baselineErr == nil || s.bin != "orig" || in.MapRanges() != 1 || len(e.b.mapWarnings) != 0 {
		t.Errorf("揺れ: err %v、通った %v、bin %s、残りの包み %d、警告 %q", err, s.baselined, s.bin, in.MapRanges(), e.b.mapWarnings)
	}
}

// TestUnwrapMapRangesBuildFails は、包みを外したビルドが(コンパイルエラーでなく)失敗したとき、テストが落ちたとは
// 覚えず(s.baselineErr を残さない)、包みとバイナリを戻してエラーを返すことを確かめます。覚えると、ほかのテスト元の
// baselineTests が、ビルドの失敗や取り消しを変異なしで落ちたと取り違えて、
// テスト元を外した結果を出す。
func TestUnwrapMapRangesBuildFails(t *testing.T) {
	if testing.Short() {
		t.Skip("go list を使う")
	}
	parallelRun(t)
	tc := &unwrapTC{failBuild: true, wrapped: map[string]bool{"orig": true}}
	e, in, dir := newUnwrapEnv(t, unwrapModule, tc)
	s := &testSource{path: "example.com/unwrap", dir: dir, bin: "orig"}
	bad, err := e.baselineTests(context.Background(), s, []int{0})
	if err == nil || bad != nil || s.baselineErr != nil || s.baselineWarning != "" || s.bin != "orig" || in.MapRanges() != 1 {
		t.Errorf("ビルドの失敗: bad %v、err %v、覚えたエラー %v、bin %s、残りの包み %d", bad, err, s.baselineErr, s.bin, in.MapRanges())
	}
}

// TestUnwrapMapRangesStaleBin は、ほかのテスト元のためにどのパッケージの包みも外したあと、その前にビルドしたテスト元の
// バイナリ(包みが残る)が包みのせいで落ちたら、いまの overlay でビルドし直して確かめることを確かめます(外す包みが
// もうないので、前は変異なしで落ちるテスト元とみなして外していた)。
func TestUnwrapMapRangesStaleBin(t *testing.T) {
	if testing.Short() {
		t.Skip("go list を使う")
	}
	parallelRun(t)
	files := map[string]string{
		"go.mod":      "module example.com/stale\n\ngo 1.23\n",
		"p/p.go":      "package p\n\nfunc F(m map[int]int) int {\n\tn := 0\n\tfor k := range m {\n\t\tif k > 0 {\n\t\t\tn++\n\t\t}\n\t}\n\treturn n\n}\n",
		"a/a.go":      "package a\n\nimport \"example.com/stale/p\"\n\nfunc A() int { return p.F(map[int]int{1: 1}) }\n",
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n\tif A() != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
		"b/b.go":      "package b\n\nimport \"example.com/stale/p\"\n\nfunc B() int { return p.F(map[int]int{1: 1}) }\n",
		"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) {\n\tif B() != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
	}
	tc := &unwrapTC{wrapped: map[string]bool{"binA": true, "binB": true}}
	e, in, dir := newUnwrapEnv(t, files, tc)
	a := &testSource{path: "example.com/stale/a", dir: dir, bin: "binA", index: 1}
	b := &testSource{path: "example.com/stale/b", dir: dir, bin: "binB", index: 2}
	if err := e.baseline(context.Background(), a); err != nil || !a.baselined || in.MapRanges() != 0 {
		t.Fatalf("a: err %v、通った %v、残りの包み %d", err, a.baselined, in.MapRanges())
	}
	if err := e.baseline(context.Background(), b); err != nil || !b.baselined || b.bin == "binB" {
		t.Errorf("b: err %v、通った %v、bin %s", err, b.baselined, b.bin)
	}
}

// recoverModule は、defer した関数の中の map の range の本体が recover を直接呼ぶ
// モジュールです。包むと本体が別の関数になり、recover が nil を返して panic が外に出ます。b != 0 のミュータントは 0 で
// 割って panic しますが、元のコードは recover して -1 を返し、テストは結果を見ないので、どれも Survived が正しい。
var recoverModule = map[string]string{
	"go.mod": "module example.com/rec\n\ngo 1.23\n",
	"r.go": `package rec

var hooks = map[string]func(any){"log": func(any) {}}

func Safe(a, b int) (r int) {
	defer func() {
		for _, h := range hooks {
			if e := recover(); e != nil {
				h(e)
				r = -1
			}
		}
	}()
	if b != 0 {
		return a / b
	}
	return 0
}
`,
	"r_test.go": `package rec

import "testing"

func TestSafe(t *testing.T) {
	Safe(1, 0)
}
`,
}

// TestRunMapRangeRecover は、本体が recover を直接呼ぶ map の range を包まないこと(包むと recover できなくなり、
// 変異なしの実行では見えずに Killed が増える)を、本物の go で確かめます。
func TestRunMapRangeRecover(t *testing.T) {
	if testing.Short() {
		t.Skip("go build を使う")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, recoverModule)
	rep, err := Run(context.Background(), Config{Parallel: testParallel, Mutators: rorOnly, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range rep.Results {
		if r.Pos.Line != 14 {
			continue
		}
		n++
		if r.Status != Survived {
			t.Errorf("b != 0 → b %s 0 = %s, want Survived(recover して -1 を返す)", r.Replacement, r.Status)
		}
	}
	if n == 0 {
		t.Fatalf("b != 0 のミュータントがありません(%d 個)", len(rep.Results))
	}
}

// TestUnwrapMapRangesUndoFails は、包みを外しても落ちたので包みを戻すとき、overlay の書き出しが失敗したら、テストが
// 落ちたとは覚えずに(s.baselineErr を残さない)エラーを返すことを確かめます。
func TestUnwrapMapRangesUndoFails(t *testing.T) {
	if testing.Short() {
		t.Skip("go list を使う")
	}
	parallelRun(t)
	tc := &unwrapTC{always: true, wrapped: map[string]bool{"orig": true}}
	e, _, dir := newUnwrapEnv(t, unwrapModule, tc)
	// 外したバイナリの実行のあとで、書き出し先をファイルの下にして、戻すときの overlay の書き出しを失敗させる。
	block := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(block, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	tc.onBaseline = func(bin string) {
		if strings.Contains(bin, "nomap") {
			e.b.tmp = filepath.Join(block, "sub")
		}
	}
	s := &testSource{path: "example.com/unwrap", dir: dir, bin: "orig"}
	bad, err := e.baselineTests(context.Background(), s, []int{0})
	if err == nil || bad != nil || s.baselineErr != nil || s.baselineWarning != "" || s.bin != "orig" {
		t.Errorf("戻すときの失敗: bad %v、err %v、覚えたエラー %v、bin %s", bad, err, s.baselineErr, s.bin)
	}
}
