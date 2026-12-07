package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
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
}

func (u *unwrapTC) buildSwitch(_ context.Context, _, _, overlay, out string) (string, error) {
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
