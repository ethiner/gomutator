package coverage

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

// buildModule は、files(パスは / 区切り)で小さなモジュールを作り、パッケージ pkgPath のカバレッジ用のバイナリを
// ビルドして、モジュールのディレクトリとバイナリのパスを返します。
func buildModule(t *testing.T, pkgPath string, files map[string]string) (dir, bin string) {
	t.Helper()
	dir = t.TempDir()
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bin = filepath.Join(t.TempDir(), "m.test")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if err := Build(context.Background(), dir, pkgPath, []string{pkgPath}, bin, os.Environ()); err != nil {
		t.Fatal(err)
	}
	return dir, bin
}

// retryTests は、確かめ直しを確かめるテストです。TestFlaky1 と TestFlaky2 は、測定の 1 回目(印のファイルがない)だけ
// 落ちます。1 回目は 600ms 眠ってから落ち、確かめ直しでは 300ms 眠って通ります(上限には長いほうを使う)。
// 確かめ直しでは、同時に動いていないこと(running の印がないこと)も確かめ、同時なら落ちます(確かめ直しを
// 1 本ずつ流すことの確かめ)。TestBroken はいつも落ち、TestOK はいつも通ります。
const retryTests = `package m

import (
	"os"
	"testing"
	"time"
)

func flaky(t *testing.T, mark string) {
	if _, err := os.Stat(mark); err != nil {
		if err := os.WriteFile(mark, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(600 * time.Millisecond)
		t.Fatal("1 回目だけ落ちる")
	}
	f, err := os.OpenFile("running", os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		t.Fatal("ほかの確かめ直しと同時に動いた")
	}
	f.Close()
	defer os.Remove("running")
	time.Sleep(300 * time.Millisecond)
	F(1)
}

func TestFlaky1(t *testing.T) { flaky(t, "flaky1.mark") }

func TestFlaky2(t *testing.T) { flaky(t, "flaky2.mark") }

func TestBroken(t *testing.T) { F(2); t.Fatal("いつも落ちる") }

func TestOK(t *testing.T) { F(3) }
`

// TestMeasureRetry は、測定で落ちたテストを、測定のあとで 1 本ずつ単独にもう一度だけ流し、通ったものは Failed に
// 入れずに Retried に入れ、その回のカバレッジと時間を使うことと、もう一度でも落ちたものは Failed に残すことを
// 確かめます。
func TestMeasureRetry(t *testing.T) {
	if testing.Short() {
		t.Skip("go コマンドでビルドする")
	}
	dir, bin := buildModule(t, "example.com/m", map[string]string{
		"go.mod":    "module example.com/m\n\ngo 1.22\n",
		"a.go":      "package m\n\nfunc F(x int) int {\n\tif x == 1 {\n\t\treturn 1\n\t}\n\treturn 0\n}\n",
		"a_test.go": retryTests,
	})
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 4)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Failed, []string{"TestBroken"}) {
		t.Errorf("Failed = %v, want [TestBroken](確かめ直しでも落ちたものだけ)", m.Failed)
	}
	if m.Parallel != 4 {
		t.Errorf("Parallel = %d, want 4(測定で同時に動かした数)", m.Parallel)
	}
	if !slices.Equal(m.Retried, []string{"TestFlaky1", "TestFlaky2"}) {
		t.Errorf("Retried = %v, want [TestFlaky1 TestFlaky2](テストの一覧の順)", m.Retried)
	}
	// 5 行目(return 1)は、確かめ直しで通った 2 本だけが通る(確かめ直しの回のカバレッジを使う)。
	file := filepath.Join(dir, "a.go")
	if tests, known := m.TestsFor("example.com/m", file, 5, 3); !known || !slices.Equal(tests, []string{"TestFlaky1", "TestFlaky2"}) {
		t.Errorf("a.go:5 = %v, %v; want [TestFlaky1 TestFlaky2], true", tests, known)
	}
	for _, name := range []string{"TestFlaky1", "TestFlaky2"} {
		if d := m.Durations[name]; d < 300e6 {
			t.Errorf("%s の時間 = %v, 確かめ直しの回の時間(300ms 以上)のはず", name, d)
		}
		if d := m.RetriedFirst[name]; d < 600e6 {
			t.Errorf("%s の測定の回の時間 = %v, 落ちた回の時間(600ms 以上)のはず", name, d)
		}
		if d, want := m.LimitDuration(name), max(4*m.Durations[name], m.RetriedFirst[name]); d != want {
			t.Errorf("%s の上限に使う時間 = %v, want %v(落ちた回と、確かめ直しの回の 4 倍(測定の並列の数)の長いほう)", name, d, want)
		}
	}
}

// TestMeasureRetryTestMain は、TestMain が落とすテスト(テスト自身は通るが、m.Run のあとで TestMain が 0 でない
// 終了コードで終わる)は、確かめ直しでも落ちるので Failed に残ることを確かめます。
func TestMeasureRetryTestMain(t *testing.T) {
	if testing.Short() {
		t.Skip("go コマンドでビルドする")
	}
	dir, bin := buildModule(t, "example.com/tm", map[string]string{
		"go.mod": "module example.com/tm\n\ngo 1.22\n",
		"a.go":   "package tm\n\nfunc F() int { return 1 }\n",
		"a_test.go": `package tm

import (
	"os"
	"testing"
)

var leaked bool

func TestMain(m *testing.M) {
	code := m.Run()
	if leaked {
		code = 1
	}
	os.Exit(code)
}

func TestLeak(t *testing.T) { F(); leaked = true }

func TestOK(t *testing.T) { F() }
`,
	})
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Failed, []string{"TestLeak"}) || len(m.Retried) != 0 {
		t.Errorf("Failed = %v、Retried = %v; want [TestLeak]、[]", m.Failed, m.Retried)
	}
}

// TestMeasureRetryTimeout は、確かめ直しが上限(retryTimeout)のあいだ終わらないテストを、確かめ直しでも落ちたものと
// して Failed に入れ、Measure が止まらずに返ることを確かめます(測定の 1 回目は落ち、確かめ直しでは止まらない)。
func TestMeasureRetryTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("go コマンドでビルドする")
	}
	old := retryTimeout
	retryTimeout = func(time.Duration) time.Duration { return time.Second }
	t.Cleanup(func() { retryTimeout = old })
	dir, bin := buildModule(t, "example.com/hang", map[string]string{
		"go.mod": "module example.com/hang\n\ngo 1.22\n",
		"a.go":   "package hang\n\nfunc F() int { return 1 }\n",
		"a_test.go": `package hang

import (
	"os"
	"testing"
	"time"
)

func TestHang(t *testing.T) {
	if _, err := os.Stat("hang.mark"); err != nil {
		os.WriteFile("hang.mark", nil, 0o644)
		t.Fatal("1 回目は落ちる")
	}
	time.Sleep(time.Hour)
}

func TestOK(t *testing.T) { F() }
`,
	})
	start := time.Now()
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Failed, []string{"TestHang"}) || len(m.Retried) != 0 {
		t.Errorf("Failed = %v、Retried = %v; want [TestHang]、[]", m.Failed, m.Retried)
	}
	if d := time.Since(start); d > time.Minute {
		t.Errorf("Measure に %v かかりました(確かめ直しを上限で止めるはず)", d)
	}
}

// TestMeasureRetryStop は、確かめ直しでも落ちたテストが 1 本出たら、残りの落ちたテストは確かめ直さずに Failed に
// 入れることを確かめます(テスト元は、どのみち全テストを一緒に実行する道に入るので、残りを確かめ直しても判定は
// 変わらない。全部のテストが落ちるテスト元で、全部を 1 本ずつ流し直さないため)。TestBroken はいつも落ち、
// TestFlaky は測定の 1 回目だけ落ち、起動のたびに runs.txt に 1 行足します。
func TestMeasureRetryStop(t *testing.T) {
	if testing.Short() {
		t.Skip("go コマンドでビルドする")
	}
	dir, bin := buildModule(t, "example.com/stop", map[string]string{
		"go.mod": "module example.com/stop\n\ngo 1.22\n",
		"a.go":   "package stop\n\nfunc F() int { return 1 }\n",
		"a_test.go": `package stop

import (
	"os"
	"testing"
)

func TestBroken(t *testing.T) { F(); t.Fatal("いつも落ちる") }

func TestFlaky(t *testing.T) {
	f, err := os.OpenFile("runs.txt", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("x\n")
	f.Close()
	if _, err := os.Stat("flaky.mark"); err != nil {
		os.WriteFile("flaky.mark", nil, 0o644)
		t.Fatal("1 回目だけ落ちる")
	}
	F()
}
`,
	})
	m, err := Measure(context.Background(), bin, dir, t.TempDir(), os.Environ(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Failed, []string{"TestBroken", "TestFlaky"}) || len(m.Retried) != 0 {
		t.Errorf("Failed = %v、Retried = %v; want [TestBroken TestFlaky]、[]", m.Failed, m.Retried)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "runs.txt")); err != nil || string(b) != "x\n" {
		t.Errorf("TestFlaky の起動 %q(%v), want 1 回(確かめ直さない)", b, err)
	}
}
