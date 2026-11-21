package runner

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/instrument"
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
	dir, err := filepath.Abs(filepath.Join("..", "..", "testdata", "sample"))
	if err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, dir)

	rep, err := Run(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Builds != 1 {
		t.Errorf("ビルドの回数 = %d, want 1(パッケージは 1 つ)", rep.Builds)
	}
	if len(rep.Results) != 20 {
		t.Errorf("ミュータントの数 = %d, want 20(比較 4 か所 × 置換 5 種類)", len(rep.Results))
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

// TestRunTricky は、入れ子の比較、パッケージ変数の初期化、メソッド、文字列、無限ループになる変異を含む
// モジュールで、ビルドが通り、判定が正しいことを確かめます。
func TestRunTricky(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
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

// Steps は i < n を i != n にすると、n が奇数のとき止まらない。
func Steps(n int) int {
	k := 0
	for i := 0; i < n; i += 2 {
		k++
	}
	return k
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
	if Steps(5) != 3 {
		t.Error("Steps")
	}
}
`,
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := Run(context.Background(), Config{Dir: dir, Timeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Builds != 1 {
		t.Errorf("ビルドの回数 = %d, want 1", rep.Builds)
	}
	// 比較は 6 か所(Big、Nested の 2 つ、Less、Before、Steps)。
	if len(rep.Results) != 30 {
		t.Errorf("ミュータントの数 = %d, want 30", len(rep.Results))
	}
	got := map[string]Status{}
	for _, r := range rep.Results {
		got[key(r)] = r.Status
	}
	checks := map[string]Status{
		"29:<→!=": Timeout,  // Steps: 止まらない
		"29:<→<=": Survived, // Steps: n が奇数なので結果が同じ
		"29:<→>":  Killed,
		"8:>→<":   Killed, // Big
		"24:<→>=": Killed, // Before
	}
	for k, w := range checks {
		if g, ok := got[k]; !ok || g != w {
			t.Errorf("%s: %v (ok=%v), want %s", k, g, ok, w)
		}
	}
}

func TestRunBaselineFails(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":    "module example.com/bad\n\ngo 1.22\n",
		"a.go":      "package bad\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package bad\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {\n\tif Less(1, 2) {\n\t\tt.Fatal(\"わざと失敗\")\n\t}\n}\n",
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, err := Run(context.Background(), Config{Dir: dir})
	if err == nil || !strings.Contains(err.Error(), "変異なしでテストが失敗しました") {
		t.Errorf("err = %v, 変異なしの失敗のエラーになるはず", err)
	}
}

// TestHelperProcess は execTest のテストで子プロセスとして起動されます。
func TestHelperProcess(t *testing.T) {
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
	tests := []struct {
		mode    string
		timeout time.Duration
		want    Status
	}{
		{"pass", time.Minute, Survived},
		{"fail", time.Minute, Killed},
		{"sleep", 500 * time.Millisecond, Timeout},
	}
	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			env := append(os.Environ(), "GOMUTATOR_HELPER="+tt.mode)
			start := time.Now()
			got, err := execTest(context.Background(), os.Args[0], t.TempDir(), []string{"-test.run=^TestHelperProcess$"}, env, tt.timeout)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("判定 = %s, want %s", got, tt.want)
			}
			if d := time.Since(start); d > 30*time.Second {
				t.Errorf("%v かかりました。時間切れでプロセスが終了していないかもしれません", d)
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
