package coverage

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestCoverIgnoresOverlay checks that go test -cover does not apply the overlay to the non-test
// files of the measured packages and passes the contents on disk to the cover tool (runCover in
// cmd/go/internal/work/exec.go of go1.27.1). Even if a file is replaced with contents that do not
// compile, the build silently succeeds.
func TestCoverIgnoresOverlay(t *testing.T) {
	if testing.Short() {
		t.Skip("builds with the go command")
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

	// If the build does not fail without -cover, the overlay key does not match a.go.
	plain := exec.Command("go", "test", "-c", "-overlay="+overlay, "-o", filepath.Join(dir, "plain.test.exe"), ".")
	plain.Dir = filepath.Join(dir, "m")
	if out, err := plain.CombinedOutput(); err == nil {
		t.Fatalf("the build without -cover succeeded; the overlay is not applied to a.go\n%s", out)
	}

	bin := filepath.Join(dir, "m.test.exe")
	build := exec.Command("go", "test", "-c", "-cover", "-covermode=set", "-coverpkg=example.com/m",
		"-overlay="+overlay, "-o", bin, ".")
	build.Dir = filepath.Join(dir, "m")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("the build with -cover failed; the overlay may now reach the cover tool. Revisit why the coverage binary is separate (package comment of internal/coverage): %v\n%s", err, out)
	}
	run := exec.Command(bin, "-test.v")
	run.Dir = filepath.Join(dir, "m")
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("the test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "F=disk") {
		t.Errorf("the test did not run with the contents on disk; the handling of the overlay may have changed. Revisit why the coverage binary is separate (package comment of internal/coverage)\n%s", out)
	}
}
