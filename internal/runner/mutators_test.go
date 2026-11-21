package runner

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// find は、スコープの名前が scope で終わり、mutator と置換が一致する結果を返します。
func find(results []MutantResult, scope, mutator, original, replacement string) []MutantResult {
	var out []MutantResult
	for _, r := range results {
		if strings.HasSuffix(r.Scope, " "+scope) && r.Mutator == mutator &&
			(original == "" || r.Original == original) && r.Replacement == replacement {
			out = append(out, r)
		}
	}
	return out
}

// TestRunSampleAllMutators は、全種類の mutator で testdata/sample を判定し、
// testdata/sample/README.md の 2 つの表どおりになることを確かめます。
func TestRunSampleAllMutators(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	dir, err := filepath.Abs(filepath.Join("..", "..", "testdata", "sample"))
	if err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, dir)
	rep, err := Run(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for _, r := range rep.Results {
		count[r.Mutator]++
	}
	want := map[string]int{"ROR": 20, "COND": 6, "ZERO": 6, "AOR": 2}
	if len(count) != len(want) {
		t.Errorf("種類ごとの数 = %v, want %v", count, want)
	}
	for k, n := range want {
		if count[k] != n {
			t.Errorf("%s = %d, want %d(全体 %v)", k, count[k], n, count)
		}
	}
	if rep.Builds != 1 || rep.Count(CompileError) != 0 {
		t.Errorf("ビルド %d 回、CompileError %d, want 1 と 0", rep.Builds, rep.Count(CompileError))
	}
	// Survived は ROR の 3 個と、Clamp の return lo だけ。
	var survived []string
	for _, r := range rep.Results {
		if r.Status == Survived {
			survived = append(survived, r.Mutator+" "+key(r))
		}
	}
	wantSurvived := map[string]bool{"ROR 8:<→<=": true, "ROR 11:>→>=": true, "ROR 19:>=→>": true, "ZERO 9:return→ゼロ値": true}
	if len(survived) != len(wantSurvived) {
		t.Errorf("Survived = %q, want %v", survived, wantSurvived)
	}
	for _, s := range survived {
		if !wantSurvived[s] {
			t.Errorf("Survived になるはずのない %s が Survived です", s)
		}
	}
	for _, r := range rep.Results {
		if r.Status != Survived && r.Status != Killed {
			t.Errorf("%s %s: %s, Killed か Survived のはず", r.Mutator, key(r), r.Status)
		}
	}
	after := snapshot(t, dir)
	if len(before) != len(after) {
		t.Errorf("ファイルの数が変わりました: %d → %d", len(before), len(after))
	}
}

// trapsModule は、包み方で間違えやすい場所を集めたモジュールです。
var trapsModule = map[string]string{
	"go.mod": "module example.com/traps\n\ngo 1.22\n",
	"a.go": `package traps

import "errors"

type MyBool bool

type E struct{}

func (*E) Error() string { return "e" }

var sink int

// Flag は名前付き bool の条件。
func Flag(m MyBool) int {
	if m {
		return 1
	}
	return 2
}

// Half は結果が float64 の関数で、型の決まっていない定数を返す。
func Half(x float64) float64 {
	if x > 0 {
		return 1
	}
	return x / 2
}

// Find は具体型のポインターを error として返す。ゼロ値にすると nil の error になる。
func Find(ok bool) error {
	if ok {
		return nil
	}
	return &E{}
}

// Pair は結果が 2 つ。
func Pair(a int) (int, error) {
	if a < 0 {
		return 0, errors.New("neg")
	}
	return a % 7, nil
}

// MustPos は最後の文が panic(消すと return が足りなくなる)。
func MustPos(x int) int {
	if x > 0 {
		return x
	}
	panic("neg")
}

// Count はラベル付きの for と、削除できる文。
func Count(n int) int {
	k := 0
outer:
	for i := 0; i < n; i++ {
		if i == 100 {
			break outer
		}
		k += 2
	}
	return k
}

// Join は文字列の +(AOR の対象外)。
func Join(a, b string) string { return a + b }

// Adder は関数リテラルの中の return。
func Adder() func(int) int {
	return func(x int) int { return x + 1 }
}

// Scale の * 1 を / 1 にしても同じ。
func Scale(x int) int { return x * 1 }

// Log の代入は、テストが sink を見ないので、消しても気づかない。
func Log(x int) int {
	sink = x
	return x
}
`,
	"a_test.go": `package traps

import "testing"

func TestTraps(t *testing.T) {
	if Flag(true) != 1 || Flag(false) != 2 {
		t.Error("Flag")
	}
	if Half(4) != 1 || Half(-4) != -2 {
		t.Error("Half")
	}
	if Find(true) != nil || Find(false) == nil {
		t.Error("Find")
	}
	if v, err := Pair(9); v != 2 || err != nil {
		t.Error("Pair")
	}
	if _, err := Pair(-1); err == nil {
		t.Error("Pair err")
	}
	if MustPos(3) != 3 {
		t.Error("MustPos")
	}
	if Count(3) != 6 {
		t.Error("Count")
	}
	if Join("a", "b") != "ab" {
		t.Error("Join")
	}
	if Adder()(1) != 2 {
		t.Error("Adder")
	}
	if Scale(5) != 5 {
		t.Error("Scale")
	}
	if Log(0) != 0 {
		t.Error("Log")
	}
}
`,
}

// TestRunAllMutatorsTraps は、包み方で間違えやすい場所を含むモジュールで、全種類の mutator を
// 埋め込んでもビルドが 1 回で通り、CompileError がなく、種類ごとの判定が手で導いた値になることを確かめます。
func TestRunAllMutatorsTraps(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	dir := t.TempDir()
	writeModule(t, dir, trapsModule)
	rep, err := Run(context.Background(), Config{Dir: dir, Timeout: 10 * time.Second})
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
		scope, mutator, original, replacement string
		want                                  Status
		n                                     int // 当てはまる結果の数
	}{
		{"Flag", "COND", "", "true", Killed, 1},
		{"Flag", "COND", "", "false", Killed, 1},
		{"Count", "COND", "", "false", Survived, 1}, // i == 100 にはならない
		{"Count", "COND", "", "true", Killed, 1},
		{"Half", "ZERO", "", "ゼロ値", Killed, 2},
		{"Half", "AOR", "/", "*", Killed, 1},
		{"Find", "ZERO", "", "ゼロ値", Killed, 1}, // return nil はゼロ値なので対象外
		{"Pair", "ZERO", "", "ゼロ値", Killed, 2},
		{"Pair", "AOR", "%", "*", Killed, 1},
		{"MustPos", "ZERO", "", "ゼロ値", Killed, 1},
		{"MustPos", "STMT", "", "削除", Killed, 0}, // panic は消さない
		{"Count", "STMT", "", "削除", Killed, 1},   // k += 2
		{"Join", "AOR", "", "-", Killed, 0},      // 文字列の + は対象外
		{"Join", "ZERO", "", "ゼロ値", Killed, 1},
		{"Adder", "ZERO", "", "ゼロ値", Killed, 2}, // 外側と、関数リテラルの中
		{"Adder", "AOR", "+", "-", Killed, 1},
		{"Scale", "AOR", "*", "/", Survived, 1},
		{"Log", "STMT", "", "削除", Survived, 1},
		{"Log", "ZERO", "", "ゼロ値", Survived, 1}, // テストは Log(0) だけ
	}
	for _, c := range checks {
		got := find(rep.Results, c.scope, c.mutator, c.original, c.replacement)
		if len(got) != c.n {
			t.Errorf("%s %s %s→%s: %d 個, want %d", c.scope, c.mutator, c.original, c.replacement, len(got), c.n)
			continue
		}
		for _, r := range got {
			if r.Status != c.want {
				t.Errorf("%s %s %s: %s, want %s", c.scope, c.mutator, key(r), r.Status, c.want)
			}
		}
	}
	// 種類ごとに Killed と Survived が 1 つ以上ある。
	for _, m := range []string{"ROR", "AOR", "COND", "STMT", "ZERO"} {
		var k, s int
		for _, r := range rep.Results {
			if r.Mutator == m && r.Status == Killed {
				k++
			}
			if r.Mutator == m && r.Status == Survived {
				s++
			}
		}
		if k == 0 || s == 0 {
			t.Errorf("%s: Killed %d、Survived %d, どちらも 1 つ以上のはず", m, k, s)
		}
	}
}

// TestRunZeroShadowedType は、ZERO で書き写した結果の型が関数の中の変数名に隠される場合に、
// ビルドの失敗から原因の return を特定して CompileError にし、ほかは判定することを確かめます。
func TestRunZeroShadowedType(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	dir := t.TempDir()
	writeModule(t, dir, map[string]string{
		"go.mod": "module example.com/shadow\n\ngo 1.22\n",
		"a.go": `package shadow

import "strings"

// Build の中では strings が変数なので、結果の型 *strings.Builder を書けない。
func Build(s string) (*strings.Builder, error) {
	strings := &strings.Builder{}
	strings.WriteString(s)
	return strings, nil
}

func Double(n int) int { return n * 2 }
`,
		"a_test.go": `package shadow

import "testing"

func TestAll(t *testing.T) {
	if b, err := Build("x"); err != nil || b.String() != "x" {
		t.Error("Build")
	}
	if Double(3) != 6 {
		t.Error("Double")
	}
}
`,
	})
	rep, err := Run(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatalf("止まらずに続けるはず: %v", err)
	}
	if rep.Builds != 2 {
		t.Errorf("ビルドの回数 = %d, want 2", rep.Builds)
	}
	for _, r := range rep.Results {
		bad := strings.HasSuffix(r.Scope, " Build") && r.Mutator == "ZERO"
		if bad != (r.Status == CompileError) {
			t.Errorf("%s %s %s: %s(%s), CompileError になるのは Build の ZERO だけのはず", r.Scope, r.Mutator, key(r), r.Status, r.Reason)
		}
		if bad && r.Reason == "" {
			t.Errorf("Build の ZERO に理由がありません")
		}
	}
	if got := find(rep.Results, "Build", "STMT", "", "削除"); len(got) != 1 || got[0].Status != Killed {
		t.Errorf("Build の STMT = %+v, 1 個で Killed のはず", got)
	}
	if got := find(rep.Results, "Double", "AOR", "*", "/"); len(got) != 1 || got[0].Status != Killed {
		t.Errorf("Double の AOR = %+v, 1 個で Killed のはず", got)
	}
}
