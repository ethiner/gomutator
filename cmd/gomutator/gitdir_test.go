package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// writeFiles creates files in dir, given by their paths with slashes, and the directories they are in. A path with
// a slash at the end is a directory.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		parent := filepath.Dir(path)
		if strings.HasSuffix(name, "/") {
			parent = path
		}
		if err := os.MkdirAll(parent, 0o755); err != nil {
			t.Fatal(err)
		}
		if parent == path {
			continue
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// gitDirFiles returns what a directory at path needs to be the common directory of a repository, also for Git.
func gitDirFiles(path string) map[string]string {
	return map[string]string{path + "/HEAD": "ref: refs/heads/main\n", path + "/objects/": "", path + "/refs/": ""}
}

// TestGitCommonDir checks where the common directory is found. ROOT in the files and the variables stands for the
// directory that they are in. If Git is installed, it has to agree.
func TestGitCommonDir(t *testing.T) {
	const none = ""
	list := string(filepath.ListSeparator)
	for _, tt := range []struct {
		name  string
		repos []string          // common directories
		files map[string]string // others
		env   map[string]string
		dir   string // the start
		want  string
		// notGit means that Git does not agree, which is deliberate.
		notGit bool
	}{
		{name: "main worktree", repos: []string{"r/.git"}, dir: "r", want: "r/.git"},
		{name: "subdirectory", repos: []string{"r/.git"}, dir: "r/a/b", want: "r/.git"},
		{name: "innermost repository", repos: []string{"r/.git", "r/a/.git"}, dir: "r/a/b", want: "r/a/.git"},
		{name: "no repository", dir: "a/b", want: none},
		{name: "linked worktree with absolute paths", repos: []string{"r/.git"}, dir: "w/sub", want: "r/.git", files: map[string]string{
			"w/.git": "gitdir: ROOT/r/.git/worktrees/w\n", "r/.git/worktrees/w/HEAD": "ref: refs/heads/w\n", "r/.git/worktrees/w/commondir": "ROOT/r/.git\n"}},
		{name: "linked worktree with relative paths", repos: []string{"r/.git"}, dir: "w/sub", want: "r/.git", files: map[string]string{
			"w/.git": "gitdir: ../r/.git/worktrees/w\r\n", "r/.git/worktrees/w/HEAD": "ref: refs/heads/w\n", "r/.git/worktrees/w/commondir": "../..\n"}},
		{name: "linked worktree in the main one", repos: []string{"r/.git"}, dir: "r/w", want: "r/.git", files: map[string]string{
			"r/w/.git": "gitdir: ../.git/worktrees/w\n", "r/.git/worktrees/w/HEAD": "ref: refs/heads/w\n", "r/.git/worktrees/w/commondir": "../..\n"}},
		{name: "worktree of a bare repository", repos: []string{"r.git"}, dir: "w", want: "r.git", files: map[string]string{
			"w/.git": "gitdir: ../r.git/worktrees/w\n", "r.git/worktrees/w/HEAD": "ref: refs/heads/w\n", "r.git/worktrees/w/commondir": "../..\n"}},
		{name: "submodule", repos: []string{"r/.git", "r/.git/modules/m"}, dir: "r/m/a", want: "r/.git/modules/m", files: map[string]string{
			"r/m/.git": "gitdir: ../.git/modules/m\n"}},

		{name: "directory that is not from Git", repos: []string{"r/.git"}, dir: "r/a/b", want: "r/.git", files: map[string]string{"r/a/.git/": ""}},
		{name: "without objects", dir: "r", want: none, files: map[string]string{"r/.git/HEAD": "ref: refs/heads/main\n", "r/.git/refs/": ""}},
		{name: "without HEAD", dir: "r", want: none, files: map[string]string{"r/.git/objects/": "", "r/.git/refs/": ""}},
		{name: "file that is not from Git", repos: []string{"r/.git"}, dir: "r/a/b", want: none, files: map[string]string{"r/a/.git": "x\n"}},
		{name: "file without a path", repos: []string{"r/.git"}, dir: "r/a/b", want: none, files: map[string]string{"r/a/.git": "gitdir: \n"}},
		{name: "file with a path to nowhere", repos: []string{"r/.git"}, dir: "r/a/b", want: none, files: map[string]string{"r/a/.git": "gitdir: /nowhere/.git/worktrees/a\n"}},
		{name: "commondir with a path to nowhere", dir: "w", want: none, files: map[string]string{
			"w/.git": "gitdir: ../g\n", "g/HEAD": "ref: refs/heads/w\n", "g/commondir": "../nowhere\n"}},

		{name: "GIT_DIR", repos: []string{"r/.git", "s/.git"}, env: map[string]string{envGitDir: "ROOT/s/.git"}, dir: "r", want: "s/.git"},
		{name: "relative GIT_DIR", repos: []string{"r/.git", "s/.git"}, env: map[string]string{envGitDir: "../s/.git"}, dir: "r", want: "s/.git"},
		{name: "GIT_DIR of a linked worktree", repos: []string{"r/.git"}, env: map[string]string{envGitDir: "ROOT/r/.git/worktrees/w"}, dir: "w", want: "r/.git",
			files: map[string]string{"r/.git/worktrees/w/HEAD": "ref: refs/heads/w\n", "r/.git/worktrees/w/commondir": "../..\n"}},
		{name: "GIT_DIR is a file", repos: []string{"r/.git"}, env: map[string]string{envGitDir: ".git"}, dir: "w", want: "r/.git", files: map[string]string{
			"w/.git": "gitdir: ../r/.git/worktrees/w\n", "r/.git/worktrees/w/HEAD": "ref: refs/heads/w\n", "r/.git/worktrees/w/commondir": "../..\n"}},
		{name: "GIT_DIR is not a repository", repos: []string{"r/.git"}, env: map[string]string{envGitDir: "ROOT/nowhere"}, dir: "r", want: none},
		{name: "GIT_COMMON_DIR", repos: []string{"r/.git", "s/.git"}, env: map[string]string{envGitDir: ".git", envGitCommonDir: "ROOT/s/.git"}, dir: "r", want: "s/.git"},
		{name: "GIT_COMMON_DIR relative to the start", repos: []string{"r/.git", "s/.git"}, env: map[string]string{envGitDir: ".git", envGitCommonDir: "../s/.git"}, dir: "r", want: "s/.git"},
		{name: "GIT_COMMON_DIR relative to GIT_DIR", repos: []string{"r/.git"}, env: map[string]string{envGitDir: "ROOT/r/.git/worktrees/w", envGitCommonDir: "../.."}, dir: "w", want: "r/.git",
			files: map[string]string{"r/.git/worktrees/w/HEAD": "ref: refs/heads/w\n"}, notGit: true},
		{name: "only GIT_COMMON_DIR", repos: []string{"r/.git", "s/.git"}, env: map[string]string{envGitCommonDir: "../s/.git"}, dir: "r", want: "s/.git"},
		{name: "GIT_COMMON_DIR is not a repository", repos: []string{"r/.git"}, env: map[string]string{envGitDir: ".git", envGitCommonDir: "ROOT/nowhere"}, dir: "r", want: none},

		{name: "ceiling is the repository", repos: []string{"r/.git"}, env: map[string]string{envGitCeiling: "ROOT/r"}, dir: "r/a/b", want: none},
		{name: "ceiling on the way", repos: []string{"r/.git"}, env: map[string]string{envGitCeiling: "ROOT/x" + list + "ROOT/r/a"}, dir: "r/a/b", want: none},
		{name: "ceiling above", repos: []string{"r/.git"}, env: map[string]string{envGitCeiling: "ROOT"}, dir: "r/a/b", want: "r/.git"},
		{name: "ceiling is the start", repos: []string{"r/.git"}, env: map[string]string{envGitCeiling: "ROOT/r/a"}, dir: "r/a", want: "r/.git"},
		{name: "ceiling after an empty one", repos: []string{"r/.git"}, env: map[string]string{envGitCeiling: list + "ROOT/r"}, dir: "r/a/b", want: none},
		{name: "relative ceiling", repos: []string{"r/.git"}, env: map[string]string{envGitCeiling: ".."}, dir: "r/a/b", want: "r/.git"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// The path that Git sees, also if the temporary directory is a link or has a short name.
			root := resolveLinks(t.TempDir())
			expand := func(s string) string { return strings.ReplaceAll(s, "ROOT", filepath.ToSlash(root)) }
			files := map[string]string{tt.dir + "/": ""}
			for name, content := range tt.files {
				files[name] = expand(content)
			}
			for _, repo := range tt.repos {
				writeFiles(t, root, gitDirFiles(repo))
			}
			writeFiles(t, root, files)
			for name, value := range tt.env {
				t.Setenv(name, expand(value))
			}
			want := none
			if tt.want != none {
				want = filepath.Join(root, filepath.FromSlash(tt.want))
			}
			dir := filepath.Join(root, filepath.FromSlash(tt.dir))
			if got, ok := gitCommonDir(dir); ok != (want != none) || ok && got != want {
				t.Errorf("gitCommonDir = %q, %v; want %q", got, ok, want)
			}

			if _, err := exec.LookPath("git"); err != nil || tt.notGit {
				return
			}
			// Whoever the temporary directory belongs to.
			cmd := exec.Command("git", "-c", "safe.directory=*", "rev-parse", "--path-format=absolute", "--git-common-dir")
			cmd.Dir = dir
			out, err := cmd.Output()
			got := none
			if err == nil {
				got = filepath.Clean(strings.TrimSpace(string(out)))
			}
			if !samePath(got, want) {
				t.Errorf("Git finds %q (%v), want %q", got, err, want)
			}
		})
	}
}

// TestGitCommonDirLink checks that the search from a link goes on above the directory that it points to.
func TestGitCommonDirLink(t *testing.T) {
	root := resolveLinks(t.TempDir())
	writeFiles(t, root, gitDirFiles("r/.git"))
	writeFiles(t, root, gitDirFiles("other/.git"))
	writeFiles(t, root, map[string]string{"r/a/": ""})
	link := filepath.Join(root, "other", "link")
	if err := os.Symlink(filepath.Join(root, "r", "a"), link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("could not create a symbolic link (requires a privilege): %v", err)
		}
		t.Fatal(err)
	}
	if got, ok := gitCommonDir(link); !ok || got != filepath.Join(root, "r", ".git") {
		t.Errorf("gitCommonDir = %q, %v; want the one of r", got, ok)
	}
	// The same goes for a ceiling.
	t.Setenv(envGitCeiling, filepath.Join(root, "other", "up"))
	if err := os.Symlink(filepath.Join(root, "r"), filepath.Join(root, "other", "up")); err != nil {
		t.Fatal(err)
	}
	if got, ok := gitCommonDir(link); ok {
		t.Errorf("with a ceiling: gitCommonDir = %q, want none", got)
	}
}
