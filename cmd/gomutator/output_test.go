package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ethiner/gomutator/internal/runner"
)

// expectDir checks which files are in the current directory, and so that no temporary file is left.
func expectDir(t *testing.T, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("files = %q, want %q", got, want)
	}
}

func expectFile(t *testing.T, path, want string) {
	t.Helper()
	if b, err := os.ReadFile(path); err != nil || string(b) != want {
		t.Errorf("%s = %q, %v; want %q", path, b, err, want)
	}
}

// TestRunOutputChecked checks that an --output that cannot be written is reported before anything is run and
// before the cache directory is created, also in a dry run.
func TestRunOutputChecked(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("dir", 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"file", "readonly"} {
		if err := os.WriteFile(name, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod("readonly", 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod("readonly", 0o644) })
	tests := map[string]string{
		"dir":                              "dir is a directory",
		filepath.Join("none", "r.json"):    "the directory none does not exist",
		filepath.Join("file", "r.json"):    "", // the message depends on the system
		filepath.Join("none", "a", "b"):    "does not exist",
		"dir" + string(filepath.Separator): "is a directory",
	}
	if os.Geteuid() != 0 { // root can write to any file
		tests["readonly"] = "readonly"
	}
	for output, want := range tests {
		for _, extra := range [][]string{nil, {"--dry-run"}} {
			var stdout, stderr bytes.Buffer
			args := append([]string{"run", "--cache-dir", "cache", "--output", output}, extra...)
			if code := run(args, &stdout, &stderr, noRun(t)); code != exitError || stdout.Len() != 0 ||
				!strings.HasPrefix(stderr.String(), "gomutator: --output: ") || !strings.Contains(stderr.String(), want) {
				t.Errorf("%q: exit code %d, stdout %q, stderr %q; want %q", args, code, stdout.String(), stderr.String(), want)
			}
		}
	}
	expectDir(t, "dir", "file", "readonly")
	expectFile(t, "file", "old")
}

// TestRunOutputReplaced checks that the file has its old contents until the results are complete, keeps them if the
// run fails, and is then replaced by all of them.
func TestRunOutputReplaced(t *testing.T) {
	t.Chdir(t.TempDir())
	old := strings.Repeat("old", 10_000) // longer than the results
	if err := os.WriteFile("r.txt", []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	var fail error
	fake := func(context.Context, runner.Config) (*runner.Report, error) {
		expectFile(t, "r.txt", old)
		expectDir(t, "cache", "r.txt")
		return reportOf(map[runner.Status]int{runner.Killed: 1}), fail
	}
	args := []string{"run", "--no-progress", "--cache-dir", "cache", "--output", "r.txt"}
	var stdout, stderr bytes.Buffer
	fail = errors.New("failed")
	if code := run(args, &stdout, &stderr, fake); code != exitError {
		t.Errorf("exit code = %d, want %d", code, exitError)
	}
	expectFile(t, "r.txt", old)
	fail = nil
	stderr.Reset()
	if code := run(args, &stdout, &stderr, fake); code != exitOK || stdout.Len() != 0 || stderr.Len() != 0 {
		t.Errorf("exit code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
	if b, err := os.ReadFile("r.txt"); err != nil || !strings.Contains(string(b), "Score: 100.0% of 1") || strings.Contains(string(b), "old") {
		t.Errorf("r.txt = %q, %v", b, err)
	}
	if fi, err := os.Stat("r.txt"); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("r.txt: %v, %v; want the permissions that it had", fi.Mode(), err)
	}
	expectDir(t, "cache", "r.txt")
}

func TestWriteOutput(t *testing.T) {
	t.Chdir(t.TempDir())
	write := func(path, data string) {
		t.Helper()
		if err := checkOutput(path); err != nil {
			t.Errorf("checkOutput(%s): %v", path, err)
		}
		if err := writeOutput(path, []byte(data)); err != nil {
			t.Errorf("writeOutput(%s): %v", path, err)
		}
	}
	write("new", "1")
	expectFile(t, "new", "1")
	// A new file has the permissions that os.WriteFile gives it, and not those of a temporary file.
	if err := os.WriteFile("other", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := os.Stat("new")
	if err != nil {
		t.Fatal(err)
	}
	if want, err := os.Stat("other"); err != nil || got.Mode() != want.Mode() {
		t.Errorf("mode = %v, want %v (%v)", got.Mode(), want.Mode(), err)
	}

	// On Windows, a file that is open cannot be replaced.
	f, err := os.Open("new")
	if err != nil {
		t.Fatal(err)
	}
	write("new", "2")
	f.Close()
	expectFile(t, "new", "2")

	write(os.DevNull, "x")
	if fi, err := os.Stat(os.DevNull); err != nil || fi.Mode().IsRegular() {
		t.Errorf("%s was replaced by a file: %v, %v", os.DevNull, fi, err)
	}
	expectDir(t, "new", "other")
}

// TestWriteOutputLink checks that the file is replaced to which a symbolic link points, and not the link.
func TestWriteOutputLink(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("d", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("d", "file"), "link"); err != nil {
		t.Skipf("cannot create symbolic links: %v", err)
	}
	for _, data := range []string{"first", "second"} { // the file does not exist at first
		if err := checkOutput("link"); err != nil {
			t.Fatal(err)
		}
		if err := writeOutput("link", []byte(data)); err != nil {
			t.Fatal(err)
		}
		expectFile(t, filepath.Join("d", "file"), data)
		if fi, err := os.Lstat("link"); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			t.Errorf("link = %v, %v; want a symbolic link", fi, err)
		}
	}
	expectDir(t, "d", "link")
}

// TestCheckOutputDanglingLink checks that a symbolic link to a file that cannot be created is reported before the
// run, and that links are followed one after another, with relative targets from where the links really are.
func TestCheckOutputDanglingLink(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join("a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"broken":                     filepath.Join("none", "file"),
		"dir":                        filepath.Join("a", "b"),
		filepath.Join("a", "b", "l"): filepath.Join("..", "file"),
		"chain":                      filepath.Join("dir", "l"),
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("cannot create symbolic links: %v", err)
		}
	}
	if err := checkOutput("broken"); err == nil || !strings.Contains(err.Error(), "none does not exist") {
		t.Errorf("checkOutput(broken) = %v", err)
	}
	if err := checkOutput("chain"); err != nil {
		t.Errorf("checkOutput(chain) = %v", err)
	}
	if err := writeOutput("chain", []byte("x")); err != nil {
		t.Errorf("writeOutput(chain) = %v", err)
	}
	expectFile(t, filepath.Join("a", "file"), "x")
	expectDir(t, "a", "broken", "chain", "dir")
}
