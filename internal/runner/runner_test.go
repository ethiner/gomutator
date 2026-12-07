package runner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/instrument"
	"github.com/ethiner/gomutator/internal/proctree/proctreetest"
)

// key はミュータントを「行:元の演算子→置換」で表します。
func key(r MutantResult) string {
	return fmt.Sprintf("%d:%s→%s", r.Pos.Line, r.Original, r.Replacement)
}

// snapshot は dir 以下のファイルの名前と中身のハッシュを返します。
func snapshot(t *testing.T, dir string) map[string][32]byte {
	t.Helper()
	m := map[string][32]byte{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		m[path] = sha256.Sum256(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestRunSample は testdata/sample に対して、testdata/sample/README.md の表どおりの結果になることを確かめます。
func TestRunSample(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	parallelRun(t)
	dir, err := filepath.Abs(filepath.Join("..", "..", "testdata", "sample"))
	if err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, dir)

	cfg := Config{Parallel: testParallel, Mutators: rorOnly, Dir: dir, CacheDir: t.TempDir(), ToolVersion: "test"}
	rep, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Builds != 1 || rep.CoverBuilds != 1 {
		t.Errorf("ビルドの回数 = %d(カバレッジ用 %d), want どちらも 1(パッケージは 1 つ)", rep.Builds, rep.CoverBuilds)
	}
	// 本物の go env と go list でキャッシュの環境とハッシュを求めても、何も変えなければ何も実行しない。
	again, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if again.Builds != 0 || again.CoverBuilds != 0 || again.TestRuns != 0 || again.Reused != len(rep.Results) {
		t.Errorf("2 回目: ビルド %d 回(カバレッジ用 %d 回)、実行 %d 回、使い回し %d; want 0、0、0、%d",
			again.Builds, again.CoverBuilds, again.TestRuns, again.Reused, len(rep.Results))
	}
	if len(rep.Results) != 20 {
		t.Errorf("ミュータントの数 = %d, want 20(比較 4 か所 × 置換 5 種類)", len(rep.Results))
	}
	// 各ミュータントは、その関数を通るテストだけで判定する。
	testsByLine := map[int]string{8: "TestClamp", 11: "TestClamp", 19: "TestIsAdult", 24: "TestDiscount"}
	for _, r := range rep.Results {
		if got := strings.Join(r.Tests, ","); r.AllTests || got != testsByLine[r.Pos.Line] {
			t.Errorf("%s: 実行したテスト = %q (全テスト=%v), want %q", key(r), got, r.AllTests, testsByLine[r.Pos.Line])
		}
	}
	// README の表に載っている変異。
	want := map[string]Status{
		"8:<→<=":   Survived, // Clamp の x < lo(等価)
		"11:>→>=":  Survived, // Clamp の x > hi(等価)
		"19:>=→>":  Survived, // IsAdult の age >= 18(テストの抜け)
		"24:>=→>":  Killed,   // Discount の total >= 10000
		"24:>=→<=": Killed,
	}
	seen := map[string]bool{}
	for _, r := range rep.Results {
		k := key(r)
		seen[k] = true
		w, ok := want[k]
		if !ok {
			w = Killed // 表にない変異はすべて Killed になるはず
		}
		if r.Status != w {
			t.Errorf("%s: %s, want %s", k, r.Status, w)
		}
	}
	for k := range want {
		if !seen[k] {
			t.Errorf("ミュータント %s がありません", k)
		}
	}

	after := snapshot(t, dir)
	if len(before) != len(after) {
		t.Errorf("ファイルの数が変わりました: %d → %d", len(before), len(after))
	}
	for path, h := range before {
		if after[path] != h {
			t.Errorf("%s が書き換えられたか、消えました", path)
		}
	}
}

// TestRunTricky は、入れ子の比較、パッケージ変数の初期化、メソッド、文字列、ループの条件、
// どのテストも通らない関数、switch の case、テストファイルのないパッケージを含むモジュールで、
// ビルドが通り、判定と実行するテストの選び方が正しいことを確かめます。どの位置をカバレッジが
// 測るか(パッケージ変数の初期化と case の式は測らない)は本物の go の事実なので、偽の toolchain にしません。
// 止まらない変異の Timeout は TestRunLoopsAndAssign で確かめます(上限まで待つので、ここでは作らない)。
func TestRunTricky(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	parallelRun(t)
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/tricky\n\ngo 1.22\n",
		"a.go": `package tricky

type Name string

type Box struct{ N int }

// Big はパッケージ変数の初期化で比較を使う。
var Big = limit > 100

var limit = 1000

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Nested は入れ子の比較。
func Nested(a, b, c int) bool { return b2i(a < b) < c }

func (x Box) Less(y Box) bool { return x.N < y.N }

func Before(a, b Name) bool { return a < b }

// Steps は i < n を i != n にすると、n が奇数のとき止まらない(テストは偶数で呼ぶ)。
func Steps(n int) int {
	k := 0
	for i := 0; i < n; i += 2 {
		k++
	}
	return k
}

// Unused はどのテストからも呼ばれない。
func Unused(a, b int) bool { return a < b }

// Sign は switch の case で比較を使う。
func Sign(x int) int {
	switch {
	case x < 0:
		return -1
	}
	return 1
}
`,
		"a_test.go": `package tricky

import "testing"

func TestAll(t *testing.T) {
	if !Big {
		t.Error("Big")
	}
	if !Nested(1, 2, 2) || Nested(2, 1, 0) {
		t.Error("Nested")
	}
	if !(Box{1}).Less(Box{2}) || (Box{2}).Less(Box{2}) {
		t.Error("Less")
	}
	if !Before("a", "b") || Before("b", "a") {
		t.Error("Before")
	}
}

func TestSteps(t *testing.T) {
	if Steps(6) != 3 {
		t.Error("Steps")
	}
}

func TestSign(t *testing.T) {
	if Sign(-1) != -1 || Sign(1) != 1 {
		t.Error("Sign")
	}
}

func TestNothing(t *testing.T) {}

func BenchmarkSteps(b *testing.B) {
	for range b.N {
		Steps(6)
	}
}
`,
		"notest/n.go": "package notest\n\nfunc Less(a, b int) bool { return a < b }\n",
	}
	for name, src := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := Run(context.Background(), Config{Parallel: testParallel, Mutators: rorOnly, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	// テストファイルのない notest はビルドしない。
	if rep.Builds != 1 || rep.CoverBuilds != 1 {
		t.Errorf("ビルドの回数 = %d(カバレッジ用 %d), want どちらも 1", rep.Builds, rep.CoverBuilds)
	}
	// tricky の比較は 8 か所(Big、Nested の 2 つ、Less、Before、Steps、Unused、Sign)、notest は 1 か所。
	if len(rep.Results) != 45 {
		t.Errorf("ミュータントの数 = %d, want 45", len(rep.Results))
	}
	// NoCoverage は Unused の 5 個と notest の 5 個で、それ以外を実行する。
	if n := rep.Count(NoCoverage); n != 10 {
		t.Errorf("NoCoverage = %d, want 10", n)
	}
	// 感染で選ぶので、どのテストでも値が変わらない Survived は、遅いテストを実行しない(前の方式なら 35 回)。
	expectUninfected(t, rep, 35)

	type want struct {
		status Status
		tests  string // 実行したテスト。"*" は全テスト
	}
	got := map[string]want{}
	for _, r := range rep.Results {
		k := key(r)
		if strings.HasSuffix(filepath.ToSlash(r.File), "notest/n.go") {
			k = "notest:" + k
		}
		tests := strings.Join(r.Tests, ",")
		if r.AllTests {
			tests = "*"
		}
		got[k] = want{r.Status, tests}
	}
	checks := map[string]want{
		"29:<→!=":       {Survived, "TestSteps"}, // Steps: n が偶数なので結果が同じ
		"29:<→<=":       {Killed, "TestSteps"},
		"29:<→>":        {Killed, "TestSteps"},
		"8:>→<":         {Killed, "*"}, // Big: パッケージ変数の初期化はカバレッジの計測対象でない
		"24:<→>=":       {Killed, "TestAll"},
		"22:<→<=":       {Killed, "TestAll"}, // Less
		"36:<→<=":       {NoCoverage, ""},    // Unused
		"41:<→>=":       {Killed, "*"},       // Sign: case の式はカバレッジの計測対象でない
		"notest:3:<→>=": {NoCoverage, ""},
	}
	for k, w := range checks {
		if g, ok := got[k]; !ok || g != w {
			t.Errorf("%s: %+v (ok=%v), want %+v", k, g, ok, w)
		}
	}
}

// writeModule は files を dir に書き出します。名前の区切りは / です。
func writeModule(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, src := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestHelperProcess は execTest のテストで子プロセスとして起動されます。
func TestHelperProcess(t *testing.T) {
	// proctreetest.Env が付いていれば、孫を起こしてから続ける。
	proctreetest.Act()
	switch os.Getenv("GOMUTATOR_HELPER") {
	case "":
		t.Skip("子プロセスとして起動されたときだけ動く")
	case "sleep":
		time.Sleep(time.Minute)
	case "fail":
		t.Fatal("わざと失敗")
	case "pass":
	}
}

func TestExecTest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		mode       string
		timeout    time.Duration
		want       Status
		wantKiller string
	}{
		{"pass", time.Minute, Survived, ""},
		{"fail", time.Minute, Killed, "TestHelperProcess"},
		{"sleep", 500 * time.Millisecond, Timeout, ""},
	}
	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			t.Parallel()
			env := append(os.Environ(), "GOMUTATOR_HELPER="+tt.mode)
			start := time.Now()
			got, killer, err := execTest(context.Background(), os.Args[0], t.TempDir(), []string{"-test.run=^TestHelperProcess$"}, env, tt.timeout)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want || killer != tt.wantKiller {
				t.Errorf("判定 = %s(%q), want %s(%q)", got, killer, tt.want, tt.wantKiller)
			}
			if d := time.Since(start); d > 30*time.Second {
				t.Errorf("%v かかりました。時間切れでプロセスが終了していないかもしれません", d)
			}
		})
	}
}

// テストが起こした孫(出力のパイプを握ったまま止まらない)を、テストが通ったときも、止めたときも残さない。
// 止めるのは、孫が出たところで ctx を取り消して行う(時間切れと同じ cmd.Cancel の経路)。決まった時間で
// 切らないので、負荷が高くて起動が遅くても、孫が出る前に止めてしまうことはない。
func TestExecTestStopsGrandchild(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"pass", "sleep"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			pidFile := filepath.Join(t.TempDir(), "pid")
			env := append(os.Environ(), "GOMUTATOR_HELPER="+mode)
			env = append(env, proctreetest.Env(pidFile)...)
			g := proctreetest.Watch(t, pidFile)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "sleep" {
				go func() {
					<-g.Ready()
					cancel()
				}()
			}
			start := time.Now()
			got, _, err := execTest(ctx, os.Args[0], t.TempDir(), []string{"-test.run=^TestHelperProcess$"}, env, 2*time.Minute)
			switch {
			case mode == "pass" && (err != nil || got != Survived):
				t.Errorf("判定 = %s, err = %v, want Survived", got, err)
			case mode == "sleep" && !errors.Is(err, context.Canceled):
				t.Errorf("err = %v, want context.Canceled", err)
			}
			if d := time.Since(start); d > time.Minute {
				t.Errorf("%v かかりました。孫を止めずに出力を待っています", d)
			}
			if !g.Gone(t, 5*time.Second) {
				t.Errorf("孫(PID %d)が残っています", g.PID())
			}
		})
	}
}

func TestEnviron(t *testing.T) {
	t.Setenv(instrument.EnvActive, "7")
	has := func(env []string, kv string) bool {
		for _, e := range env {
			if strings.EqualFold(e, kv) {
				return true
			}
		}
		return false
	}
	if env := environ(-1); has(env, instrument.EnvActive+"=7") {
		t.Errorf("親の %s が残っています", instrument.EnvActive)
	}
	env := environ(3)
	if !has(env, instrument.EnvActive+"=3") || has(env, instrument.EnvActive+"=7") {
		t.Errorf("%s=3 だけが入っているはず", instrument.EnvActive)
	}
}

func TestFailWatcher(t *testing.T) {
	w := &failWatcher{}
	// 書き込みが行の途中で切れても読める。サブテストの行(字下げあり)は見ない。
	for _, chunk := range []string{"=== RUN TestA\n    --- FAIL: TestA/sub (0.0", "0s)\n--- FA", "IL: TestA (0.00s)\r\n--- FAIL: TestB (0.00s)\n"} {
		w.Write([]byte(chunk))
	}
	if got := w.name(); got != "TestA" {
		t.Errorf("name = %q, want TestA", got)
	}
}

// TestDefaultParallel は、並列の既定が CPU の数の半分で、MaxDefaultParallel を超えず、1 を下回らないことを
// 確かめます。0 になると、テストバイナリを 1 本も起動できません。
func TestDefaultParallel(t *testing.T) {
	for _, tt := range []struct{ numCPU, want int }{
		{1, 1}, {2, 1}, {3, 1}, {4, 2}, {8, 4}, {12, 6}, {13, 6}, {20, 6}, {128, 6},
	} {
		if got := DefaultParallel(tt.numCPU); got != tt.want {
			t.Errorf("DefaultParallel(%d) = %d, want %d", tt.numCPU, got, tt.want)
		}
	}
}
