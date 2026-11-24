package coverage

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// go test -cover は、計測するパッケージのテスト以外のファイルに overlay を当てず、ディスクの中身を
// cover ツールに渡します(go1.27.1 の cmd/go/internal/work/exec.go の runCover)。
// コンパイルできない中身に差し替えても、ビルドは黙って通ります。
func TestCoverIgnoresOverlay(t *testing.T) {
	if testing.Short() {
		t.Skip("go コマンドでビルドする")
	}
	dir := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("m/go.mod", "module example.com/m\n\ngo 1.22\n")
	src := write("m/a.go", "package m\n\nfunc F() string { return \"disk\" }\n")
	write("m/a_test.go", "package m\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) { t.Log(\"F=\" + F()) }\n")
	uncompilable := write("ov/a.go", "package m\n\nfunc F() string { return undefined }\n")
	b, err := json.Marshal(struct{ Replace map[string]string }{map[string]string{src: uncompilable}})
	if err != nil {
		t.Fatal(err)
	}
	overlay := write("overlay.json", string(b))

	// -cover なしで失敗しなければ、overlay のキーが a.go に合っていない。
	plain := exec.Command("go", "test", "-c", "-overlay="+overlay, "-o", filepath.Join(dir, "plain.test.exe"), ".")
	plain.Dir = filepath.Join(dir, "m")
	if out, err := plain.CombinedOutput(); err == nil {
		t.Fatalf("-cover なしのビルドが通りました。overlay が a.go に当たっていません\n%s", out)
	}

	bin := filepath.Join(dir, "m.test.exe")
	build := exec.Command("go", "test", "-c", "-cover", "-covermode=set", "-coverpkg=example.com/m",
		"-overlay="+overlay, "-o", bin, ".")
	build.Dir = filepath.Join(dir, "m")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("-cover でのビルドが失敗しました。overlay が cover ツールに通るようになったかもしれません。カバレッジ用のバイナリを分けている理由(internal/coverage のパッケージのコメント)を見直してください: %v\n%s", err, out)
	}
	run := exec.Command(bin, "-test.v")
	run.Dir = filepath.Join(dir, "m")
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("テストが失敗しました: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "F=disk") {
		t.Errorf("ディスクの中身で動いていません。overlay の扱いが変わったかもしれません。カバレッジ用のバイナリを分けている理由(internal/coverage のパッケージのコメント)を見直してください\n%s", out)
	}
}
