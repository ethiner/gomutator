package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/runner"
)

// sharedModule has two functions with a test each. Those of a.go have mutants of ROR only.
var sharedModule = map[string]string{
	"go.mod":    "module example.com/shared\n\ngo 1.22\n",
	"a.go":      "package shared\n\nfunc IsAdult(age int) bool { return age >= 18 }\n\nfunc IsCold(degrees int) bool { return degrees < 5 }\n",
	"a_test.go": "package shared\n\nimport \"testing\"\n\nfunc TestIsAdult(t *testing.T) {\n\tif !IsAdult(30) || IsAdult(5) {\n\t\tt.Fatal(\"IsAdult\")\n\t}\n}\n\nfunc TestIsCold(t *testing.T) {\n\tif IsCold(5) || !IsCold(4) {\n\t\tt.Fatal(\"IsCold\")\n\t}\n}\n",
}

// linkedWorktree creates a repository in root/main and a linked worktree in root/linked, without Git and without any
// other files, and returns the cache directory that they share.
func linkedWorktree(t *testing.T, root string) (shared string) {
	t.Helper()
	writeFiles(t, root, gitDirFiles("main/.git"))
	writeFiles(t, root, map[string]string{
		"linked/.git":                       "gitdir: ../main/.git/worktrees/linked\n",
		"main/.git/worktrees/linked/HEAD":   "ref: refs/heads/linked\n",
		"main/.git/worktrees/linked/gitdir": "../../../../linked/.git\n", "main/.git/worktrees/linked/commondir": "../..\n",
	})
	return filepath.Join(root, "main", ".git", "gomutator")
}

// denyWrites makes the directory dir and those in it read-only until restore is called or the test ends.
func denyWrites(t *testing.T, dir string) (restore func()) {
	t.Helper()
	change := func(deny bool) {
		t.Helper()
		if runtime.GOOS == "windows" {
			// The read-only attribute of a directory does not keep anyone from creating files in it. S-1-1-0 is
			// everyone. WD and AD are the rights to create files and directories.
			args := []string{dir, "/remove:d", "*S-1-1-0"}
			if deny {
				args = []string{dir, "/deny", "*S-1-1-0:(OI)(CI)(WD,AD)"}
			}
			if out, err := exec.Command("icacls", args...).CombinedOutput(); err != nil {
				t.Fatalf("icacls %q: %v\n%s", args, err, out)
			}
			return
		}
		mode := os.FileMode(0o755)
		if deny {
			mode = 0o555
		}
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return err
			}
			return os.Chmod(path, mode)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if os.Geteuid() == 0 {
		t.Skip("root can write to any directory")
	}
	change(true)
	restored := false
	restore = func() {
		if !restored {
			restored = true
			change(false)
		}
	}
	t.Cleanup(restore)
	return restore
}

// tree returns the paths, sizes, and modification times of all files in dir. There are none if it does not exist.
func tree(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path == dir {
			return nil
		}
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		if err == nil {
			out = append(out, fmt.Sprintf("%s %d %v", path, fi.Size(), fi.ModTime()))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// mutate runs gomutator run --mutators ROR with args in dir and returns the report, the configuration, and what it
// prints to stderr.
func mutate(t *testing.T, dir string, args ...string) (rep *runner.Report, cfg runner.Config, stderr string) {
	t.Helper()
	t.Chdir(dir)
	real := func(ctx context.Context, c runner.Config) (*runner.Report, error) {
		cfg = c
		r, err := runner.Run(ctx, c)
		rep = r
		return r, err
	}
	var out, errOut bytes.Buffer
	if code := run(append([]string{"run", "--mutators", "ROR", "--no-progress"}, args...), &out, &errOut, real); code != exitOK {
		t.Fatalf("run in %s: exit code %d\nstderr:\n%s", dir, code, errOut.String())
	}
	return rep, cfg, errOut.String()
}

// verdicts returns what the report rep says about each mutant, apart from whether the result was reused.
func verdicts(t *testing.T, dir string, rep *runner.Report) (out []string) {
	t.Helper()
	for _, m := range rep.Results {
		// The report has the path as Getwd returns it.
		out = append(out, fmt.Sprintf("%s %s:%d:%d %s → %s %v %s", m.Key, filepath.Base(m.Pos.Filename), m.Pos.Line, m.Pos.Column, m.Original, m.Replacement, m.Status, m.KilledBy))
	}
	if len(out) != 10 {
		t.Fatalf("%s: %d mutants, want 10: %q", dir, len(out), out)
	}
	return out
}

// expectNothingRun checks that all results of rep were reused in stage 1.
func expectNothingRun(t *testing.T, step string, rep *runner.Report) {
	t.Helper()
	if n := rep.Builds + rep.CoverBuilds + rep.TestRuns + rep.RecordRuns + rep.AloneChecks; n != 0 || rep.Reused != len(rep.Results) {
		t.Errorf("%s: %d builds and runs, %d of %d results reused; want 0 and all", step, n, rep.Reused, len(rep.Results))
	}
}

// TestLocateCache checks the order in which the settings and the places count, and that nothing is created.
func TestLocateCache(t *testing.T) {
	clearCacheEnv(t)
	root := resolveLinks(t.TempDir())
	shared := linkedWorktree(t, root)
	outside, linked := filepath.Join(root, "outside"), filepath.Join(root, "linked")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	type test struct {
		name string
		dir  string
		flag string
		env  map[string]string
		want string
		// source is a part of cacheLocation.source.
		source string
	}
	all := map[string]string{cache.EnvDir: "e", "CI": "1"}
	tests := []test{
		{name: "worktree", dir: linked, want: shared, source: "git common dir"},
		{name: "main worktree", dir: filepath.Join(root, "main"), want: shared, source: "git common dir"},
		{name: "outside", dir: outside, want: filepath.Join(outside, ".gomutator"), source: "not in a Git repository"},
		// Many tools that run commands on a developer's machine set CI.
		{name: "only CI", dir: linked, env: map[string]string{"CI": "1"}, want: shared, source: "git common dir"},
		{name: "CI=true", dir: linked, env: map[string]string{"CI": "true"}, want: shared, source: "git common dir"},
	}
	for _, name := range ciVars {
		all[name] = "true"
		tests = append(tests, test{name: name, dir: linked, env: map[string]string{name: "true", "CI": "true"}, want: filepath.Join(linked, ".gomutator"), source: "CI (" + name})
		tests = append(tests, test{name: name + " is empty", dir: linked, env: map[string]string{name: ""}, want: shared, source: "git common dir"})
		tests = append(tests, test{name: name + " and variable", dir: linked, env: map[string]string{name: "true", cache.EnvDir: "e"}, want: filepath.Join(linked, "e"), source: cache.EnvDir})
	}
	tests = append(tests,
		test{name: "variable", dir: linked, env: map[string]string{cache.EnvDir: "e"}, want: filepath.Join(linked, "e"), source: cache.EnvDir},
		test{name: "flag", dir: linked, flag: "f", want: filepath.Join(linked, "f"), source: "--cache-dir"},
		test{name: "flag over everything", dir: linked, flag: "f", env: all, want: filepath.Join(linked, "f"), source: "--cache-dir"},
	)
	before := tree(t, root)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CI", "")
			for name, value := range tt.env {
				t.Setenv(name, value)
			}
			t.Chdir(tt.dir)
			l, err := locateCache(tt.dir, tt.flag, cacheSetting{}, cache.CheckWritable)
			if err != nil || l.path != tt.want || !strings.Contains(l.source, tt.source) || l.seed != "" || l.notice() != "" {
				t.Errorf("%+v, %v; want %s from %s", l, err, tt.want, tt.source)
			}
			// Only the default in a repository can be replaced by another directory.
			full := errors.New("disk full")
			l, err = locateCache(tt.dir, tt.flag, cacheSetting{}, func(string) error { return full })
			if tt.want != shared {
				if err != nil || l.path != tt.want || l.notice() != "" {
					t.Errorf("not writable: %+v, %v; want %s", l, err, tt.want)
				}
				return
			}
			local := filepath.Join(tt.dir, ".gomutator")
			if err != nil || l.path != local || l.seed != "" || !strings.Contains(l.source, "local fallback") {
				t.Errorf("not writable: %+v, %v; want %s without a seed, because there is none", l, err, local)
			}
			if msg := l.notice(); !strings.Contains(msg, shared) || !strings.Contains(msg, local) || !strings.Contains(msg, "disk full") || strings.Contains(msg, "\n") {
				t.Errorf("notice = %q", msg)
			}
		})
	}
	if after := tree(t, root); !slices.Equal(before, after) || exists(t, shared) {
		t.Errorf("the files changed from %q to %q", before, after)
	}
}

// TestRunWorktrees checks with real runs in two worktrees that Git has created that the second one uses the results
// of the first one without any setting: all of them for the same code, and those of the other functions after a change.
func TestRunWorktrees(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	clearCacheEnv(t)
	t.Setenv("CI", "1") // it does not matter
	root := resolveLinks(t.TempDir())
	a, b := filepath.Join(root, "a"), filepath.Join(root, "elsewhere", "b")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=gomutator-test", "-c", "user.email=test@example.invalid",
			"-c", "core.autocrlf=false", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, out)
		}
		return string(out)
	}
	writeFiles(t, a, sharedModule)
	git(a, "init", "-q")
	git(a, "add", ".")
	git(a, "commit", "-q", "-m", "test")
	git(a, "worktree", "add", "-q", "-b", "b", b)
	shared := filepath.Join(a, ".git", "gomutator")

	first, cfg, stderr := mutate(t, a)
	if cfg.CacheDir != shared || cfg.CacheSeedDir != "" || first.Reused != 0 || first.TestRuns == 0 || stderr != "" {
		t.Errorf("first worktree: cache %q, seed %q, %d reused, %d runs\nstderr:\n%s", cfg.CacheDir, cfg.CacheSeedDir, first.Reused, first.TestRuns, stderr)
	}
	want := verdicts(t, a, first)

	second, cfg, stderr := mutate(t, b)
	if cfg.CacheDir != shared || cfg.CacheSeedDir != "" || stderr != "" {
		t.Errorf("second worktree: cache %q, seed %q\nstderr:\n%s", cfg.CacheDir, cfg.CacheSeedDir, stderr)
	}
	expectNothingRun(t, "second worktree", second)
	if got := verdicts(t, b, second); !slices.Equal(got, want) {
		t.Errorf("second worktree: %q, want %q", got, want)
	}

	// IsCold gets other mutants, and those of IsAdult stay the same.
	writeFiles(t, b, map[string]string{"a.go": strings.Replace(sharedModule["a.go"], "degrees < 5", "degrees <= 4", 1)})
	changed, _, stderr := mutate(t, b)
	if changed.Reused != 5 || changed.TestRuns == 0 || changed.Builds == 0 || stderr != "" {
		t.Errorf("after a change: %d reused, %d runs, %d builds; want 5 reused\nstderr:\n%s", changed.Reused, changed.TestRuns, changed.Builds, stderr)
	}
	if got := verdicts(t, b, changed); !slices.Equal(got[:5], want[:5]) {
		t.Errorf("after a change: %q, want %q", got[:5], want[:5])
	}
	for _, m := range changed.Results {
		if m.Reused != (m.Pos.Line == 3) {
			t.Errorf("after a change: %s:%d %s: reused = %v", m.Pos.Filename, m.Pos.Line, m.Replacement, m.Reused)
		}
	}

	// The results for the other state are still there.
	again, _, _ := mutate(t, a)
	expectNothingRun(t, "first worktree again", again)

	for dir, status := range map[string]string{a: "", b: " M a.go\n"} {
		t.Chdir(dir)
		if stdout, _ := cacheRun(t, exitOK, "dir"); stdout != shared+"\n" {
			t.Errorf("cache dir in %s: %q, want %q", dir, stdout, shared)
		}
		if got := git(dir, "status", "--porcelain", "--ignored"); got != status {
			t.Errorf("git status in %s: %q, want %q", dir, got, status)
		}
	}
}

// TestRunReadOnlyShared checks with real runs what happens if the shared directory cannot be written to: its results
// are used, new ones are saved in the worktree, and there is one line about it.
func TestRunReadOnlyShared(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	clearCacheEnv(t)
	root := resolveLinks(t.TempDir())
	shared := linkedWorktree(t, root)
	a, b := filepath.Join(root, "main"), filepath.Join(root, "linked")
	writeFiles(t, a, sharedModule)
	writeFiles(t, b, sharedModule)
	first, _, _ := mutate(t, a)
	want := verdicts(t, a, first)

	restore := denyWrites(t, shared)
	before := tree(t, shared)
	local := filepath.Join(b, ".gomutator")
	step := func(name string, args ...string) *runner.Report {
		t.Helper()
		rep, cfg, stderr := mutate(t, b, args...)
		if cfg.CacheDir != local || cfg.CacheSeedDir != shared {
			t.Errorf("%s: cache %q, seed %q; want %q and %q", name, cfg.CacheDir, cfg.CacheSeedDir, local, shared)
		}
		if strings.Count(stderr, "\n") != 1 || !strings.HasPrefix(stderr, "notice: cannot write to the shared cache "+shared) || !strings.Contains(stderr, local) || !strings.Contains(stderr, "only read") {
			t.Errorf("%s: stderr = %q, want one line about both directories", name, stderr)
		}
		return rep
	}
	rep := step("same code")
	expectNothingRun(t, "same code", rep)
	if got := verdicts(t, b, rep); !slices.Equal(got, want) {
		t.Errorf("same code: %q, want %q", got, want)
	}
	writeFiles(t, b, map[string]string{"a.go": strings.Replace(sharedModule["a.go"], "degrees < 5", "degrees <= 4", 1)})
	if rep = step("after a change"); rep.Reused != 5 || rep.TestRuns == 0 {
		t.Errorf("after a change: %d reused, %d runs; want 5 reused", rep.Reused, rep.TestRuns)
	}
	expectNothingRun(t, "after a change, again", step("after a change, again"))
	if segs, err := filepath.Glob(filepath.Join(local, "*", "*", "*", "*.seg")); err != nil || len(segs) == 0 {
		t.Errorf("no results in %s: %q, %v", local, segs, err)
	}
	if after := tree(t, shared); !slices.Equal(before, after) {
		t.Errorf("the shared directory changed from %q to %q", before, after)
	}
	// A dry run does not use the directory, so it does not matter.
	if _, _, stderr := mutate(t, b, "--dry-run"); stderr != "" {
		t.Errorf("dry run: stderr = %q", stderr)
	}

	// Without a writable directory, there is a warning about the results, and that is all.
	if err := os.RemoveAll(local); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(local, []byte("not a directory\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, _, stderr := mutate(t, b)
	if rep.Reused != 5 || strings.Count(stderr, "\n") != 2 || !strings.Contains(stderr, "warning: could not save results to the cache in "+local) {
		t.Errorf("nowhere to write: %d reused\nstderr:\n%s", rep.Reused, stderr)
	}

	restore()
	if _, cfg, stderr := mutate(t, b); cfg.CacheDir != shared || cfg.CacheSeedDir != "" || stderr != "" {
		t.Errorf("writable again: cache %q, seed %q\nstderr:\n%s", cfg.CacheDir, cfg.CacheSeedDir, stderr)
	}
}

// TestCacheReadOnlyShared checks the subcommands of cache if the shared directory cannot be written to. In
// particular, prune must not forget that a newer result, which spoke against one in the shared directory, was
// removed from the local one.
func TestCacheReadOnlyShared(t *testing.T) {
	clearCacheEnv(t)
	root := resolveLinks(t.TempDir())
	shared := linkedWorktree(t, root)
	worktree := filepath.Join(root, "linked")
	t.Chdir(worktree)
	local := filepath.Join(worktree, ".gomutator")
	const env, fp = "0123", "00000000000000000000000000000001"
	survived := cache.Entry{Fingerprint: fp, Status: "Survived", ScopeHash: "s", Tests: []string{"T"}}
	save := func(dir string, e cache.Entry) {
		t.Helper()
		if err := cache.OpenSegments(dir, "", env).Save(cache.Update{PkgPath: "p", Fingerprint: fp, Entries: map[string]cache.Entry{"m": e}}); err != nil {
			t.Fatal(err)
		}
	}
	usable := func() bool {
		p := cache.OpenSegments(local, shared, env).Current("p", fp)
		return p != nil && p.Mutants["m"].Status == "Survived" && len(p.Mutants["m"].Unchecked) == 0
	}
	save(shared, survived)
	if !usable() {
		t.Fatal("the result in the shared directory is not used")
	}
	restore := denyWrites(t, shared)
	before := tree(t, shared)
	expect := func(sub string, want ...string) {
		t.Helper()
		stdout, stderr := cacheRun(t, exitOK, sub)
		for _, w := range want {
			if !strings.Contains(stdout, w) {
				t.Errorf("cache %s: the output does not have %q:\n%s", sub, w, stdout)
			}
		}
		if stderr != "" {
			t.Errorf("cache %s: stderr = %q", sub, stderr)
		}
	}
	onlyLocal := "only the local directory is cleaned: " + shared
	expect("info", local+" (does not exist yet)", "local fallback", "seed directory: "+shared)
	expect("prune", "nothing to prune: "+local)
	expect("clean", "nothing to clean: "+local, onlyLocal)
	if stdout, stderr := cacheRun(t, exitOK, "dir"); stdout != local+"\n" || stderr != "" {
		t.Errorf("cache dir: %q, stderr = %q; want only %q", stdout, stderr, local)
	}
	if exists(t, local) {
		t.Errorf("%s was created", local)
	}

	doubtful := survived
	doubtful.Unchecked = []string{"T"}
	save(local, doubtful)
	if usable() {
		t.Error("the doubt in the local directory does not count")
	}
	expect("info", "package states: 1 ", "seed directory: "+shared)
	t.Setenv(cache.EnvMax, "1B")
	expect("prune", "pruned "+local, "1 for the size limit")
	cuts := func() []string {
		t.Helper()
		paths, err := filepath.Glob(filepath.Join(local, "*", "*", "*", "*.cut"))
		if err != nil {
			t.Fatal(err)
		}
		return paths
	}
	// The file is always kept for an hour. The second part of its name is when it was created.
	old := cuts()
	if len(old) != 1 {
		t.Fatalf("files that say what was removed: %q, want 1", old)
	}
	parts := strings.Split(filepath.Base(old[0]), ".")
	parts[1] = fmt.Sprintf("%x", time.Now().Add(-2*time.Hour).Unix())
	if err := os.Rename(old[0], filepath.Join(filepath.Dir(old[0]), strings.Join(parts, "."))); err != nil {
		t.Fatal(err)
	}
	expect("prune", "pruned "+local)
	if usable() {
		t.Error("prune: the old result in the shared directory is used again")
	}
	// The same goes if the user names the local directory, for example outside of the sandbox.
	t.Setenv(cache.EnvDir, local)
	expect("prune", "pruned "+local)
	t.Setenv(cache.EnvDir, "")
	if len(cuts()) != 1 || usable() {
		t.Errorf("prune with %s: files that say what was removed: %q, want 1", cache.EnvDir, cuts())
	}
	expect("clean", "cleaned "+local, onlyLocal)
	if after := tree(t, shared); !slices.Equal(before, after) {
		t.Errorf("the shared directory changed from %q to %q", before, after)
	}

	restore()
	if stdout, _ := cacheRun(t, exitOK, "dir"); stdout != shared+"\n" {
		t.Errorf("writable again: cache dir: %q, want %q", stdout, shared)
	}
}

// TestCacheReadOnlyGitDir checks that the subcommands find out that the shared directory cannot be created.
func TestCacheReadOnlyGitDir(t *testing.T) {
	clearCacheEnv(t)
	root := resolveLinks(t.TempDir())
	shared := linkedWorktree(t, root)
	worktree := filepath.Join(root, "linked")
	t.Chdir(worktree)
	if stdout, _ := cacheRun(t, exitOK, "info"); !strings.Contains(stdout, shared+" (does not exist yet)") || !strings.Contains(stdout, "git common dir") {
		t.Errorf("info: %s", stdout)
	}
	denyWrites(t, filepath.Dir(shared))
	stdout, _ := cacheRun(t, exitOK, "info")
	if !strings.Contains(stdout, filepath.Join(worktree, ".gomutator")) || !strings.Contains(stdout, "local fallback") || strings.Contains(stdout, "seed directory") {
		t.Errorf("read-only: info: %s", stdout)
	}
	if exists(t, shared) {
		t.Errorf("%s was created", shared)
	}
}

// announceEnv makes the test binary do what announceAndWait does, instead of running tests.
const announceEnv = "GOMUTATOR_TEST_ANNOUNCE"

// announceAndWait announces a run in the cache directory dir, prints a line, and waits until stdin is closed. Then it
// exits like a run that was killed.
func announceAndWait(dir string) {
	others, _ := cache.OpenSegments(dir, "", "").Announce()
	fmt.Println("others:", others)
	io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

// TestRunWarnsAboutOthers checks that a run says so if another process has one in the same directory, that it goes on
// anyway, and that a process that was killed does not count.
func TestRunWarnsAboutOthers(t *testing.T) {
	dir := clearCacheEnv(t)
	local := filepath.Join(dir, ".gomutator")
	active := func() []string {
		t.Helper()
		names, err := filepath.Glob(filepath.Join(local, fmt.Sprintf("v%d", cache.FormatVersion), "run.*.active"))
		if err != nil {
			t.Fatal(err)
		}
		return names
	}
	// expect does a run while there are others, of which left stay.
	expect := func(step string, warnings, during, left int, args ...string) {
		t.Helper()
		called := false
		fake := func(context.Context, runner.Config) (*runner.Report, error) {
			called = true
			if got := active(); len(got) != during {
				t.Errorf("%s: during the run: %q, want %d", step, got, during)
			}
			return nil, errors.New("failed") // the file has to go away in this case too
		}
		var stdout, stderr bytes.Buffer
		run(append([]string{"run", "--no-progress"}, args...), &stdout, &stderr, fake)
		if got := strings.Count(stderr.String(), "warning: another gomutator run is using the same cache directory ("+local+")"); got != warnings || strings.Count(stderr.String(), "\n") != warnings+1 || !called {
			t.Errorf("%s: %d warnings, want %d; called = %v\nstderr:\n%s", step, got, warnings, called, stderr.String())
		}
		if got := active(); len(got) != left {
			t.Errorf("%s: after the run: %q, want %d", step, got, left)
		}
	}
	expect("alone", 0, 1, 0)

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), announceEnv+"="+local)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || !regexp.MustCompile(`^others: false\r?\n$`).MatchString(line) {
		t.Errorf("the other process: %q, %v", line, err)
	}
	expect("another run", 1, 2, 1)
	expect("another run, again", 1, 2, 1)
	expect("another run in another directory", 0, 1, 1, "--cache-dir", "elsewhere")
	expect("dry run", 0, 1, 1, "--dry-run")
	for _, sub := range []string{"prune", "clean"} {
		cacheRun(t, exitOK, sub)
		if got := active(); len(got) != 1 {
			t.Errorf("cache %s: %q, want 1", sub, got)
		}
	}

	stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if got := active(); len(got) != 1 {
		t.Errorf("after the other process was killed: %q, want 1", got)
	}
	expect("another run was killed", 0, 1, 0)
}
