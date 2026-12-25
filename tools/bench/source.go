package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// A revision is one of the two versions of gomutator to compare.
type revision struct {
	name   string // base or head
	ref    string // as given by the user
	commit string
	bin    string // path of the executable
}

// A source is a commit in a Git repository.
type source struct {
	gitDir string
	commit string
}

// export writes the files of the commit to dir, which it creates or empties first. It uses an index
// of its own, so neither the index nor the list of worktrees of the repository changes.
func (s source) export(ctx context.Context, dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	index := dir + ".index"
	defer os.Remove(index)
	for _, args := range [][]string{{"read-tree", s.commit}, {"checkout-index", "--all"}} {
		// Without autocrlf, the files are the same on every machine.
		cmd := command(ctx, dir, "git", append([]string{"-c", "core.autocrlf=false", "--git-dir=" + s.gitDir, "--work-tree=" + dir}, args...)...)
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
		if _, err := output(cmd); err != nil {
			return err
		}
	}
	return nil
}

// download returns the pinned commit of t. It is downloaded only the first time, and then kept in
// cacheDir.
func download(ctx context.Context, t target, cacheDir string, logf func(string, ...any)) (source, error) {
	s := source{gitDir: filepath.Join(cacheDir, t.name+".git"), commit: t.commit}
	ref := "refs/bench/" + t.commit
	// The ref is written only after a complete download.
	if _, err := git(ctx, "--git-dir="+s.gitDir, "rev-parse", "--verify", ref+"^{commit}"); err == nil {
		return s, nil
	}
	logf("downloading %s %s", t.url, t.version)
	if _, err := git(ctx, "init", "--quiet", "--bare", s.gitDir); err != nil {
		return source{}, err
	}
	_, err := git(ctx, "--git-dir="+s.gitDir, "fetch", "--quiet", "--depth=1", "--no-tags", t.url, "+"+t.commit+":"+ref)
	return s, err
}

// build builds the gomutator of r in tmp and returns the path of the executable.
func build(ctx context.Context, repo string, r revision, tmp string) (string, error) {
	src := filepath.Join(tmp, "src")
	if err := (source{repo, r.commit}).export(ctx, src); err != nil {
		return "", err
	}
	bin := filepath.Join(tmp, "gm_"+r.name)
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if _, err := output(command(ctx, src, "go", "build", "-trimpath", "-o", bin, "./cmd/gomutator")); err != nil {
		return "", fmt.Errorf("%s (%s): %w", r.name, r.ref, err)
	}
	return bin, os.RemoveAll(src)
}

// git runs git in the current directory and returns its output without the final newline.
func git(ctx context.Context, args ...string) (string, error) {
	return output(command(ctx, "", "git", args...))
}

// command returns a command that runs in dir. When ctx is done, it is asked to exit, so that
// gomutator can stop its test binaries, which are in other process groups.
func command(ctx context.Context, dir, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = cmd.Environ()
	if runtime.GOOS != "windows" { // On Windows, the test binaries are stopped when gomutator is killed.
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	}
	cmd.WaitDelay = 20 * time.Second
	return cmd
}

// output runs cmd and returns its stdout without the final newline. The error contains the stderr.
func output(cmd *exec.Cmd) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		return "", errors.Join(fmt.Errorf("%s: %w", strings.Join(cmd.Args, " "), err), errors.New(msg))
	}
	return strings.TrimRight(stdout.String(), "\r\n"), nil
}
