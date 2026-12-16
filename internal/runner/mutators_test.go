package runner

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// find returns the results whose scope name ends with scope and whose mutator and replacement
// match.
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

// TestRunSampleAllMutators evaluates testdata/sample with every mutator and checks that the results
// match the two tables in testdata/sample/README.md.
func TestRunSampleAllMutators(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	parallelRun(t)
	dir, err := filepath.Abs(filepath.Join("..", "..", "testdata", "sample"))
	if err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, dir)
	rep, err := Run(context.Background(), Config{Parallel: testParallel, Dir: dir})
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
	// Only 3 ROR mutants and return lo in Clamp are Survived.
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

// trapsModule is a module that collects sites that are easy to wrap incorrectly.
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

// TestRunAllMutatorsTraps checks that a module with sites that are easy to wrap incorrectly builds
// at the first attempt with every mutator embedded, has no CompileError, and gets the verdicts
// derived by hand for each mutator.
func TestRunAllMutatorsTraps(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, trapsModule)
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
		scope, mutator, original, replacement string
		want                                  Status
		n                                     int // number of matching results
		line                                  int // if not 0, only those on this line
	}{
		{"Flag", "COND", "", "true", Killed, 1, 0},
		{"Flag", "COND", "", "false", Killed, 1, 0},
		{"Count", "COND", "", "false", Survived, 1, 58}, // i == 100 never happens
		{"Count", "COND", "", "true", Killed, 1, 58},
		{"Count", "COND", "", "false", Killed, 1, 57}, // for condition: never iterates, returns 0
		{"Count", "COND", "", "true", Killed, 1, 57},  // for condition: breaks at i == 100, returns 200
		{"Count", "AOR", "+=", "-=", Killed, 1, 61},   // k -= 2 gives -6
		{"Half", "ZERO", "", "ゼロ値", Killed, 2, 0},
		{"Half", "AOR", "/", "*", Killed, 1, 0},
		{"Find", "ZERO", "", "ゼロ値", Killed, 1, 0}, // return nil is already the zero value, so it is not a target
		{"Pair", "ZERO", "", "ゼロ値", Killed, 2, 0},
		{"Pair", "AOR", "%", "*", Killed, 1, 0},
		{"MustPos", "ZERO", "", "ゼロ値", Killed, 1, 0},
		{"MustPos", "STMT", "", "削除", Killed, 0, 0}, // panic is not deleted
		{"Count", "STMT", "", "削除", Killed, 1, 0},   // k += 2
		{"Join", "AOR", "", "-", Killed, 0, 0},      // + on strings is not a target
		{"Join", "ZERO", "", "ゼロ値", Killed, 1, 0},
		{"Adder", "ZERO", "", "ゼロ値", Killed, 2, 0}, // the outer one, and the one inside the function literal
		{"Adder", "AOR", "+", "-", Killed, 1, 0},
		{"Scale", "AOR", "*", "/", Survived, 1, 0},
		{"Log", "STMT", "", "削除", Survived, 1, 0},
		{"Log", "ZERO", "", "ゼロ値", Survived, 1, 0}, // the test only calls Log(0)
	}
	for _, c := range checks {
		got := find(rep.Results, c.scope, c.mutator, c.original, c.replacement)
		if c.line != 0 {
			got = slices.DeleteFunc(got, func(r MutantResult) bool { return r.Pos.Line != c.line })
		}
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
	// Every mutator has at least one Killed and one Survived.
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

// TestRunZeroShadowedType checks that, when the result type that ZERO copies is shadowed by a
// variable name in the function, the return that causes the build failure is identified and becomes
// CompileError, and the rest are evaluated.
func TestRunZeroShadowedType(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	parallelRun(t)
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
	rep, err := Run(context.Background(), Config{Parallel: testParallel, Dir: dir})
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

// loopsModule is a module that collects for conditions and assignment operators.
var loopsModule = map[string]string{
	"go.mod": "module example.com/loops\n\ngo 1.22\n",
	"a.go": `package loops

var counts = map[string]int{}

type Meter float64

var calls int

func next() int { calls++; return 0 }

// Sum は for の後処理に += がある。
func Sum(xs []int) int {
	s := 0
	for i := 0; i < len(xs); i += 1 {
		s += xs[i]
	}
	return s
}

// Halve は for の条件を true にすると止まらない。
func Halve(n int) int {
	steps := 0
	for n > 1 {
		n /= 2
		steps++
	}
	return steps
}

// Bump の左辺の添字は 1 回だけ評価する。
func Bump(a []int) int {
	a[next()] += 5
	return a[0]
}

// Grow は浮動小数点数の *=。
func Grow(m Meter) Meter {
	m *= 1.5
	return m
}

// Inc は if の初期化に += がある。
func Inc(x int) bool {
	if x += 1; x > 0 {
		return true
	}
	return false
}

// Record の map の要素は、代入演算子を置き換えない(文の削除だけ)。
func Record(k string) {
	counts[k] += 1
}

// Tag の文字列の += は対象外。
func Tag(s string) string {
	s += "!"
	return s
}
`,
	"a_test.go": `package loops

import "testing"

func TestLoops(t *testing.T) {
	if Sum([]int{1, 2, 3}) != 6 {
		t.Error("Sum")
	}
	if Halve(8) != 3 || Halve(1) != 0 {
		t.Error("Halve")
	}
	calls = 0
	if Bump([]int{1}) != 6 || calls != 1 {
		t.Error("Bump")
	}
	if Grow(2) != 3 {
		t.Error("Grow")
	}
	if !Inc(0) || Inc(-1) {
		t.Error("Inc")
	}
	Record("a")
	if counts["a"] != 1 {
		t.Error("Record")
	}
	if Tag("a") != "a!" {
		t.Error("Tag")
	}
}
`,
}

// TestRunLoopsAndAssign compares the replacement of for conditions and assignment operators with
// verdicts derived by hand. Mutants that never stop because their for condition becomes true are
// Timeout.
func TestRunLoopsAndAssign(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, loopsModule)
	rep, err := Run(context.Background(), Config{Parallel: testParallel, Dir: dir, Timeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Builds != 1 {
		t.Errorf("ビルドの回数 = %d, want 1", rep.Builds)
	}
	// AOR on assignment operators has 6 sites: 2 in Sum, and 1 each in Halve, Bump, Grow and Inc.
	// Map elements and strings are not targets.
	aor := map[string]int{}
	for _, r := range rep.Results {
		if r.Mutator == "AOR" {
			aor[r.Scope[strings.LastIndex(r.Scope, " ")+1:]+" "+r.Original+"→"+r.Replacement]++
		}
	}
	wantAOR := map[string]int{"Sum +=→-=": 2, "Halve /=→*=": 1, "Bump +=→-=": 1, "Grow *=→/=": 1, "Inc +=→-=": 1}
	if len(aor) != len(wantAOR) {
		t.Errorf("AOR = %v, want %v", aor, wantAOR)
	}
	for k, n := range wantAOR {
		if aor[k] != n {
			t.Errorf("AOR %s = %d, want %d(全体 %v)", k, aor[k], n, aor)
		}
	}
	// There are 2 Timeouts: the for condition of Halve replaced with true, and n /= 2 deleted. The
	// Survived ones are the comparisons in Sum, Halve and Inc replaced with != (the results are the
	// same for the test inputs).
	want := map[string]Status{
		"Halve COND 23:条件→true": Timeout,
		"Halve STMT 24:文→削除":    Timeout,
		"Sum ROR 14:<→!=":       Survived,
		"Halve ROR 23:>→!=":     Survived,
		"Inc ROR 44:>→!=":       Survived,
	}
	seen := map[string]bool{}
	for _, r := range rep.Results {
		name := r.Scope[strings.LastIndex(r.Scope, " ")+1:] + " " + r.Mutator + " " + key(r)
		w, ok := want[name]
		if !ok {
			w = Killed
		}
		seen[name] = true
		if r.Status != w {
			t.Errorf("%s: %s, want %s", name, r.Status, w)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("%s がありません", name)
		}
	}
}
