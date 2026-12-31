package diff

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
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
+++ added line whose content starts with ++ (not a header)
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
		{"same line", f, 10, 10, true},
		{"only the second line of a multi-line comparison changed", f, 9, 10, true},
		{"range contains the change", f, 8, 12, true},
		{"only the next line", f, 11, 11, false},
		{"only the previous line", f, 9, 9, false},
		{"another file", filepath.Join(dir, "b.go"), 10, 10, false},
		{"untracked file", filepath.Join(dir, "new.go"), 1, 1, true},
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
		t.Skip("git not found")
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
		t.Error("want only line 2 of a.go to be changed")
	}
	if c.Intersects(filepath.Join(dir, "sub", "b.go"), 1, 1) {
		t.Error("sub/b.go was not changed, but is reported as changed")
	}
	if !c.Intersects(filepath.Join(dir, "sub", "new.go"), 1, 1) {
		t.Error("want the untracked sub/new.go to be changed")
	}

	// Calling from a subdirectory does not shift the paths.
	c, err = Changed(context.Background(), filepath.Join(dir, "sub"), "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if !c.Intersects(filepath.Join(dir, "sub", "new.go"), 1, 1) || c.Intersects(filepath.Join(dir, "sub", "b.go"), 1, 1) {
		t.Error("wrong result when called from a subdirectory")
	}
}

func TestChangedErrors(t *testing.T) {
	dir := t.TempDir()
	run := gitRepo(t, dir, map[string]string{"a.go": "1\n"})
	for _, ref := range []string{"no-such-branch", "--output=x", ""} {
		if _, err := Changed(context.Background(), dir, ref); err == nil {
			t.Errorf("ref %q did not return an error", ref)
		}
	}
	// git prints nothing for these.
	for _, ref := range []string{"origin/main", "0123456789abcdef0123456789abcdef01234567", "HEAD:a.go"} {
		want := fmt.Sprintf("--since: %q is not a commit in this repository (in CI, the clone may be shallow: fetch the ref, or use fetch-depth: 0)", ref)
		if _, err := Changed(context.Background(), dir, ref); err == nil || err.Error() != want {
			t.Errorf("ref %q: err = %v, want %q", ref, err, want)
		}
	}
	// The histories of an orphan branch and HEAD have nothing in common.
	run("branch", "main-line")
	run("checkout", "-q", "--orphan", "unrelated")
	run("commit", "-q", "-m", "unrelated")
	want := `no common ancestor of "main-line" and HEAD (in CI, the clone may be shallow: use fetch-depth: 0)`
	if _, err := Changed(context.Background(), dir, "main-line"); err == nil || err.Error() != want {
		t.Errorf("unrelated history: err = %v, want %q", err, want)
	}
	if _, err := git(context.Background(), dir, "merge-base", "main-line", "HEAD"); err == nil || err.Error() != "git merge-base main-line HEAD failed (exit 1)" {
		t.Errorf("git without a message: err = %v", err)
	}
	// What git prints is still in the error.
	if _, err := git(context.Background(), dir, "rev-parse", "--verify", "nope"); err == nil || !strings.HasPrefix(err.Error(), "git rev-parse --verify nope failed: fatal: ") {
		t.Errorf("git: err = %v", err)
	}
	if _, err := Changed(context.Background(), t.TempDir(), "HEAD"); err == nil || !strings.Contains(err.Error(), "is not inside a git repository") {
		t.Errorf("outside a git repository: err = %v", err)
	}
}

func TestParseFiles(t *testing.T) {
	out := sampleDiff + `diff --git a/with space b/x.dat b/with space b/x.dat
index 01e79c3..94ebaf9 100644
Binary files a/with space b/x.dat and b/with space b/x.dat differ
diff --git a/run.sh b/run.sh
old mode 100644
new mode 100755
`
	got, err := parseFiles(out)
	if err != nil {
		t.Fatal(err)
	}
	want := []File{
		{name: "sub/日本語.go", Hunks: []Hunk{{Range{4, 3}, Range{4, 4}}}},
		{name: "x.go", Hunks: []Hunk{
			{Range{2, 2}, Range{2, 2}}, {Range{4, 4}, Range{4, 3}}, {Range{6, 5}, Range{5, 6}}, {Range{9, 8}, Range{10, 10}}, {Range{9, 9}, Range{12, 12}},
		}},
		{name: "gone.go", Deleted: true, Hunks: []Hunk{{Range{1, 2}, Range{1, 0}}}},
		{name: "a\tb.go", Hunks: []Hunk{{Range{1, 1}, Range{1, 1}}}},
		{name: "new.go", Added: true, Hunks: []Hunk{{Range{1, 0}, Range{1, 3}}}},
		{name: "with space b/x.dat"},
		{name: "run.sh"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseFiles =\n%+v, want\n%+v", got, want)
	}
	for _, bad := range []string{"diff --git a/x b/xy\n", "diff --git \"a/x b/x\"\n", "diff --git a/x b/x\n@@ what @@\n"} {
		if _, err := parseFiles(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

// TestUnder checks which files are found for a directory, with paths relative to it, and that the base
// contents can be read: committed, staged, unstaged, untracked, and deleted files.
func TestUnder(t *testing.T) {
	dir := t.TempDir()
	run := gitRepo(t, dir, map[string]string{
		"mod/a.go": "1\n2\n", "mod/p/gone.go": "x\n", "mod/p/testdata/bin": "a\x00b", "mod/p/same.go": "x\n", "mod/pq/b.go": "x\n", "outside.go": "x\n",
	})
	write := func(name, src string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("mod/p/committed.go", "x\n")
	run("add", "-A")
	run("commit", "-q", "-m", "second")
	write("mod/p/staged.go", "x\n")
	run("add", "-A")
	write("mod/a.go", "2\n")
	write("mod/p/testdata/bin", "a\x00c")
	write("mod/p/new file.go", "x\n")
	write("mod/pq/b.go", "y\n")
	write("outside.go", "y\n")
	if err := os.Remove(filepath.Join(dir, "mod", "p", "gone.go")); err != nil {
		t.Fatal(err)
	}
	mod := filepath.Join(dir, "mod")
	c, err := Changed(t.Context(), mod, "HEAD~1")
	if err != nil {
		t.Fatal(err)
	}
	for sub, want := range map[string][]string{
		".":          {"a.go", "p/committed.go +", "p/gone.go -", "p/new file.go +", "p/staged.go +", "p/testdata/bin", "pq/b.go"},
		"p":          {"committed.go +", "gone.go -", "new file.go +", "staged.go +", "testdata/bin"},
		"p/testdata": {"bin"},
		"..":         nil,
		"q":          nil,
	} {
		var got []string
		for _, f := range c.Under(filepath.Join(mod, filepath.FromSlash(sub))) {
			name := f.Rel
			if f.Added {
				name += " +"
			}
			if f.Deleted {
				name += " -"
			}
			got = append(got, name)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("Under(%s) = %q, want %q", sub, got, want)
		}
	}
	for _, f := range c.Under(mod) {
		want, ok := map[string]string{"a.go": "1\n2\n", "p/gone.go": "x\n", "p/testdata/bin": "a\x00b"}[f.Rel]
		if !ok {
			continue
		}
		if b, err := c.BaseContent(t.Context(), f); err != nil || string(b) != want {
			t.Errorf("BaseContent(%s) = %q, %v; want %q", f.Rel, b, err, want)
		}
	}
}
