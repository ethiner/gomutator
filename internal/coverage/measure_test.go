package coverage

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// TestMeasureDurations は、Measure がテストごとの時間を返すことを確かめます。
func TestMeasureDurations(t *testing.T) {
	if testing.Short() {
		t.Skip("go コマンドでビルドする")
	}
	dir := t.TempDir()
	for name, content := range map[string]string{
		"go.mod":    "module example.com/m\n\ngo 1.22\n",
		"a.go":      "package m\n\nfunc F() int { return 1 }\n",
		"a_test.go": "package m\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestSlow(t *testing.T) { time.Sleep(300 * time.Millisecond); F() }\n\nfunc TestFast(t *testing.T) { F() }\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(t.TempDir(), "m.test")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	ctx := context.Background()
	if err := Build(ctx, dir, "example.com/m", bin, os.Environ()); err != nil {
		t.Fatal(err)
	}
	m, err := Measure(ctx, bin, dir, "example.com/m", t.TempDir(), os.Environ(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Durations) != 2 {
		t.Fatalf("Durations = %v, テスト 2 つ分のはず", m.Durations)
	}
	if d := m.Durations["TestSlow"]; d < 300*time.Millisecond {
		t.Errorf("TestSlow の時間 = %v, 300ms 以上のはず", d)
	}
	if fast, slow := m.Durations["TestFast"], m.Durations["TestSlow"]; fast <= 0 || fast >= slow {
		t.Errorf("TestFast の時間 = %v, 0 より長く TestSlow(%v)より短いはず", fast, slow)
	}
}
