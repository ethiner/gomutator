package runner

import (
	"context"
	"testing"
	"time"
)

// equalityModule is a module that collects == and != on types that are not ordered. Its go.mod sets
// go to 1.18, to check that it also builds with a language version where interfaces do not satisfy
// comparable.
var equalityModule = map[string]string{
	"go.mod": "module example.com/eq\n\ngo 1.18\n",
	"a.go": `package eq

import "errors"

var ErrEmpty = errors.New("empty")

type MyBool bool

type Point struct{ X, Y int }

type NotFound struct{}

func (*NotFound) Error() string { return "not found" }

var missing = &NotFound{}

// Same はポインターが同じかを返す。
func Same(p, q *int) bool { return p == q }

// Check はエラーを分類する。nil、sentinel(インターフェースどうし)、具体型のポインター。
func Check(err error) int {
	if err == nil {
		return 0
	}
	if err == ErrEmpty {
		return 1
	}
	if err == missing {
		return 2
	}
	return 3
}

// Recv はチャネルから受け取る。nil なら -1。
func Recv(ch chan int) int {
	if ch != nil {
		return <-ch
	}
	return -1
}

// IsOrigin は構造体の比較。
func IsOrigin(p Point) bool { return p == Point{} }

// Differ は配列の比較。
func Differ(a, b [2]int) bool { return a != b }

// Xor は bool の比較。
func Xor(a, b bool) bool { return a != b }

// IsZero は複素数の比較。
func IsZero(z complex128) bool { return z == 0 }

// Size は map の nil との比較。nil なら 0。
func Size(m map[string]int) int {
	if m == nil {
		return 0
	}
	return len(m)
}

// Call は関数の nil との比較。
func Call(f func() int) int {
	if f == nil {
		return 0
	}
	return f()
}

// Index は型パラメータの比較。
func Index[T comparable](xs []T, v T) int {
	for i, x := range xs {
		if x == v {
			return i
		}
	}
	return -1
}

// Match はインターフェースの比較。動的な型が比較できない(スライスなど)と panic する。
func Match(a, b any) bool { return a == b }

// Valid は結果が名前付きの bool 型として使われる比較。
func Valid(p *Point) MyBool { return p != nil }

// SameOrder は比較の結果どうしの比較。内側の 2 つは順序のある型の比較。
func SameOrder(a, b, c, d int) bool { return a < b == (c < d) }

// Unused はテストから呼ばない。
func Unused(p *int) bool { return p != nil }
`,
	"a_test.go": `package eq

import (
	"errors"
	"testing"
)

func TestSame(t *testing.T) {
	x, y := 1, 1
	if !Same(&x, &x) || Same(&x, &y) {
		t.Fatal("Same")
	}
}

func TestCheck(t *testing.T) {
	for _, c := range []struct {
		err  error
		want int
	}{{nil, 0}, {ErrEmpty, 1}, {missing, 2}, {errors.New("x"), 3}} {
		if got := Check(c.err); got != c.want {
			t.Fatalf("Check(%v) = %d, want %d", c.err, got, c.want)
		}
	}
}

// nil のチャネルからは受け取らない(止まるため)。
func TestRecv(t *testing.T) {
	ch := make(chan int, 1)
	ch <- 5
	if got := Recv(ch); got != 5 {
		t.Fatalf("Recv = %d", got)
	}
}

func TestValues(t *testing.T) {
	if !IsOrigin(Point{}) || IsOrigin(Point{1, 0}) {
		t.Fatal("IsOrigin")
	}
	if Differ([2]int{1, 2}, [2]int{1, 2}) || !Differ([2]int{1, 2}, [2]int{2, 1}) {
		t.Fatal("Differ")
	}
	if !Xor(true, false) || Xor(true, true) {
		t.Fatal("Xor")
	}
	if !IsZero(0) || IsZero(1i) {
		t.Fatal("IsZero")
	}
	if Valid(nil) || !Valid(&Point{}) {
		t.Fatal("Valid")
	}
	if !SameOrder(1, 2, 3, 4) || SameOrder(1, 2, 4, 3) {
		t.Fatal("SameOrder")
	}
}

// 空でない map を試していないので、m == nil を m != nil にしても気づかない。
func TestSize(t *testing.T) {
	if Size(nil) != 0 || Size(map[string]int{}) != 0 {
		t.Fatal("Size")
	}
}

func TestCall(t *testing.T) {
	if Call(nil) != 0 || Call(func() int { return 7 }) != 7 {
		t.Fatal("Call")
	}
}

func TestIndex(t *testing.T) {
	if got := Index([]string{"a", "b"}, "b"); got != 1 {
		t.Fatalf("Index = %d", got)
	}
}

// Match は panic することしか試していない。入れ替えても元の比較を実行するので、同じく panic する。
func TestMatchPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("panic しなかった")
		}
	}()
	Match([]int{1}, []int{1})
}
`,
}

// TestRunEquality checks that swapping == and != on types that are not ordered, embedded together
// with every other mutator, builds at the first attempt, has no CompileError, and gets the verdicts
// derived by hand.
func TestRunEquality(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, equalityModule)
	rep, err := Run(context.Background(), Config{Parallel: testParallel, Dir: dir, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Builds != 1 {
		t.Errorf("ビルドの回数 = %d, want 1", rep.Builds)
	}
	for _, r := range rep.Results {
		if r.Status == CompileError {
			t.Errorf("CompileError: %s %s %s: %s", r.Scope, r.Mutator, key(r), r.Reason)
		}
	}
	keys := map[string]bool{}
	for _, r := range rep.Results {
		if keys[r.Key] {
			t.Errorf("MutantKey が重なっています: %s %s", r.Scope, key(r))
		}
		keys[r.Key] = true
	}
	checks := []struct {
		scope, original, replacement string
		want                         Status
		n                            int
	}{
		{"Same", "==", "!=", Killed, 1},
		{"Check", "==", "!=", Killed, 3}, // nil, ErrEmpty and missing all return 3
		{"Recv", "!=", "==", Killed, 1},
		{"IsOrigin", "==", "!=", Killed, 1},
		{"Differ", "!=", "==", Killed, 1},
		{"Xor", "!=", "==", Killed, 1},
		{"IsZero", "==", "!=", Killed, 1},
		{"Size", "==", "!=", Survived, 1}, // 0 for both nil and an empty map
		{"Call", "==", "!=", Killed, 1},   // Call(nil) calls a nil function and panics
		{"Index", "==", "!=", Killed, 1},
		{"Match", "==", "!=", Survived, 1}, // runs the original comparison, so it panics even when swapped
		{"Valid", "!=", "==", Killed, 1},
		{"SameOrder", "==", "!=", Killed, 1},
		{"Unused", "!=", "==", NoCoverage, 1},
	}
	for _, c := range checks {
		got := find(rep.Results, c.scope, "ROR", c.original, c.replacement)
		if len(got) != c.n {
			t.Errorf("%s %s→%s: %d 個, want %d", c.scope, c.original, c.replacement, len(got), c.n)
			continue
		}
		for _, r := range got {
			if r.Status != c.want {
				t.Errorf("%s %s: %s, want %s", c.scope, key(r), r.Status, c.want)
			}
		}
	}
	// ROR has one swap at each of the 16 sites above, plus 5 mutants each for a < b and c < d in
	// SameOrder.
	n := 0
	for _, r := range rep.Results {
		if r.Mutator == "ROR" {
			n++
		}
	}
	if n != 16+10 {
		t.Errorf("ROR のミュータント = %d, want 26", n)
	}
}
