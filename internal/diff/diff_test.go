package diff

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const sampleDiff = `diff --git a/sub/日本語.go b/sub/日本語.go
index 01e79c3..94ebaf9 100644
--- a/sub/日本語.go
+++ b/sub/日本語.go
@@ -3,0 +4 @@
+4
diff --git a/x.go b/x.go
index 9405325..6dcb1d1 100644
--- a/x.go
+++ b/x.go
@@ -2 +2 @@ a
-b
+B
@@ -4 +3,0 @@ c
-d
@@ -5,0 +5,2 @@ e
+f
+g
@@ -8,0 +10 @@
+++ 中身が ++ で始まる追加行(見出しではない)
@@ -9 +12 @@
-old
+new
diff --git a/gone.go b/gone.go
deleted file mode 100644
--- a/gone.go
+++ /dev/null
@@ -1,2 +0,0 @@
-x
-y
diff --git "a/a\tb.go" "b/a\tb.go"
--- "a/a\tb.go"
+++ "b/a\tb.go"
@@ -1 +1 @@
-p
+q
diff --git a/new.go b/new.go
new file mode 100644
--- /dev/null
+++ b/new.go
@@ -0,0 +1,3 @@
+a
+b
+c
`

func TestParseDiff(t *testing.T) {
	got, err := ParseDiff(strings.ReplaceAll(sampleDiff, "\n", "\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]Range{
		"sub/日本語.go": {{4, 4}},                                     // an omitted count means 1 line
		"x.go":       {{2, 2}, {3, 4}, {5, 6}, {10, 10}, {12, 12}}, // a pure deletion (+3,0) touches the lines before and after
		"a\tb.go":    {{1, 1}},                                     // quoted path
		"new.go":     {{1, 3}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseDiff = %v, want %v", got, want)
	}
}

func TestIntersects(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "a.go")
	c := &Changes{
		files: map[string][]Range{normPath(f): {{10, 10}}},
		whole: map[string]bool{normPath(filepath.Join(dir, "new.go")): true},
	}
	tests := []struct {
		name       string
		file       string
		start, end int
		want       bool
	}{
		{"同じ行", f, 10, 10, true},
		{"複数行の比較の 2 行目だけを変えた", f, 9, 10, true},
		{"範囲が変更を包む", f, 8, 12, true},
		{"隣の行だけ", f, 11, 11, false},
		{"前の行だけ", f, 9, 9, false},
		{"別のファイル", filepath.Join(dir, "b.go"), 10, 10, false},
		{"未追跡のファイル", filepath.Join(dir, "new.go"), 1, 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := c.Intersects(tt.file, tt.start, tt.end); got != tt.want {
				t.Errorf("Intersects = %v, want %v", got, tt.want)
			}
		})
	}
}

// gitRepo creates a git repository in dir, writes files and commits them.
func gitRepo(t *testing.T, dir string, files map[string]string) func(args ...string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git がない")
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=gomutator-test", "-c", "user.email=test@example.invalid", "-c", "core.autocrlf=false", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	for name, src := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("add", "-A")
	run("commit", "-q", "-m", "init")
	return run
}

func TestChanged(t *testing.T) {
	dir := t.TempDir()
	gitRepo(t, dir, map[string]string{"a.go": "1\n2\n3\n", "sub/b.go": "x\n"})
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("1\nTWO\n3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "new.go"), []byte("n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Changed(context.Background(), dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if !c.Intersects(filepath.Join(dir, "a.go"), 2, 2) || c.Intersects(filepath.Join(dir, "a.go"), 1, 1) {
		t.Error("a.go の 2 行目だけが変更のはず")
	}
	if c.Intersects(filepath.Join(dir, "sub", "b.go"), 1, 1) {
		t.Error("sub/b.go は変えていない")
	}
	if !c.Intersects(filepath.Join(dir, "sub", "new.go"), 1, 1) {
		t.Error("未追跡の sub/new.go は変更のはず")
	}

	// Calling from a subdirectory does not shift the paths.
	c, err = Changed(context.Background(), filepath.Join(dir, "sub"), "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if !c.Intersects(filepath.Join(dir, "sub", "new.go"), 1, 1) || c.Intersects(filepath.Join(dir, "sub", "b.go"), 1, 1) {
		t.Error("サブディレクトリからの結果が違います")
	}
}

func TestChangedErrors(t *testing.T) {
	dir := t.TempDir()
	gitRepo(t, dir, map[string]string{"a.go": "1\n"})
	for _, ref := range []string{"no-such-branch", "--output=x", ""} {
		if _, err := Changed(context.Background(), dir, ref); err == nil {
			t.Errorf("ref %q でエラーにならない", ref)
		}
	}
	if _, err := Changed(context.Background(), t.TempDir(), "HEAD"); err == nil || !strings.Contains(err.Error(), "git のリポジトリの中ではありません") {
		t.Errorf("git の外: err = %v", err)
	}
}
