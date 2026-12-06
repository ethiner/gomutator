package runner

import (
	"context"
	"strings"
	"testing"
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
`,
}

// TestRunMapOrderFirstBig は、記録で map の range をキーの昇順と降順でも回すので、自然の順ではたまにしか場所に来ない
// x の値で感染する v > 10 → v != 10 を、記録で感染しなかったとみなさず(Uninfected にせず)、テストを実行することを
// 確かめます。2 段目の前は、自然の順の 2 回の記録がどちらも y から回る率(約 77%)で、テストを外していました。
// 速いテストを外さない 1 段目と分けるため、keepFast を切ります。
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
		if rep.RecordRuns != recordPasses {
			t.Errorf("記録 %d 回, want %d(テスト 1 本を 4 回)", rep.RecordRuns, recordPasses)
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
