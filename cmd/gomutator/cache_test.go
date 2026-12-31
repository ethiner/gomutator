package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/runner"
)

// cacheRun runs the cache subcommand with args and returns what it prints.
func cacheRun(t *testing.T, wantCode int, args ...string) (stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := run(append([]string{"cache"}, args...), &out, &errOut, noRun(t)); code != wantCode {
		t.Errorf("cache %q: exit code = %d, want %d\nstdout:\n%s\nstderr:\n%s", args, code, wantCode, out.String(), errOut.String())
	}
	return out.String(), errOut.String()
}

// clearCacheEnv changes to a new directory in which no variable about the cache is set, and returns it.
func clearCacheEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	for _, name := range []string{cache.EnvDir, cache.EnvTTL, cache.EnvMax} {
		t.Setenv(name, "")
	}
	// Getwd, which the command uses, may spell it differently.
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// saveSegments saves n results of the package p in dir, each with another package hash.
func saveSegments(t *testing.T, dir string, n int) {
	t.Helper()
	for i := range n {
		fp := fmt.Sprintf("%032x", i)
		u := cache.Update{PkgPath: "p", Fingerprint: fp, Entries: map[string]cache.Entry{"m": {Fingerprint: fp, Status: "Killed"}}}
		if err := cache.OpenSegments(dir, "", "0123").Save(u); err != nil {
			t.Fatal(err)
		}
	}
}

// TestCacheDir checks which directory the subcommands use: the same as gomutator run. None creates it.
func TestCacheDir(t *testing.T) {
	dir := clearCacheEnv(t)
	for _, tt := range []struct {
		name string
		env  string
		args []string
		want string
	}{
		{name: "default", want: ".gomutator"},
		{name: "environment variable", env: "e/../f", want: "f"},
		{name: "flag over environment variable", env: "e", args: []string{"--cache-dir", "g"}, want: "g"},
		{name: "flag with =", args: []string{"-cache-dir=../g"}, want: "../g"},
		{name: "absolute", args: []string{"--cache-dir", filepath.Join(dir, "abs")}, want: "abs"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(cache.EnvDir, tt.env)
			want := filepath.Join(dir, tt.want)
			for _, args := range [][]string{append([]string{"dir"}, tt.args...), append(tt.args[:len(tt.args):len(tt.args)], "dir")} {
				if stdout, stderr := cacheRun(t, exitOK, args...); stdout != want+"\n" || stderr != "" {
					t.Errorf("%q: stdout = %q, stderr = %q; want %q", args, stdout, stderr, want)
				}
			}
			var got string
			fake := func(_ context.Context, cfg runner.Config) (*runner.Report, error) {
				got = cfg.CacheDir
				return &runner.Report{DryRun: true}, nil
			}
			var stdout, stderr bytes.Buffer
			if run(append([]string{"run", "--dry-run"}, tt.args...), &stdout, &stderr, fake); got != want {
				t.Errorf("gomutator run uses %q, want %q", got, want)
			}
			for sub, text := range map[string]string{"info": "(does not exist yet)", "prune": "nothing to prune", "clean": "nothing to clean"} {
				if stdout, stderr := cacheRun(t, exitOK, append([]string{sub}, tt.args...)...); !strings.Contains(stdout, text) || !strings.Contains(stdout, want) || stderr != "" {
					t.Errorf("%s: stdout = %q, stderr = %q; want %q and %q", sub, stdout, stderr, text, want)
				}
			}
			if _, err := os.Stat(want); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s: %v, want it not to exist", want, err)
			}
		})
	}
}

// TestCacheInfoPruneClean checks what the subcommands print and do with a directory that also has files that
// are not from gomutator.
func TestCacheInfoPruneClean(t *testing.T) {
	dir := clearCacheEnv(t)
	shared := filepath.Join(dir, "shared")
	t.Setenv(cache.EnvDir, shared)
	saveSegments(t, shared, 3)
	others := []string{"notes.txt", "snapshot.json", filepath.Join("v13", "main.go")}
	for _, name := range others {
		if err := os.WriteFile(filepath.Join(shared, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files := func() int {
		t.Helper()
		segs, err := filepath.Glob(filepath.Join(shared, "v13", "*", "*", "*.seg"))
		if err != nil {
			t.Fatal(err)
		}
		return len(segs)
	}
	expect := func(got string, want ...string) {
		t.Helper()
		got = strings.Join(strings.Fields(got), " ")
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("the output does not have %q:\n%s", w, got)
			}
		}
	}

	stdout, _ := cacheRun(t, exitOK, "info")
	today := time.Now().UTC().Format(time.DateOnly)
	expect(stdout, "directory: "+shared, "format: v13", "environments: 1 ", "packages: 1 ", "package states: 3 ", "segment files: 3 ",
		"last used: ", today, "30d (GOMUTATOR_CACHE_TTL)", "1 GiB (GOMUTATOR_CACHE_MAX)")
	stdout, _ = cacheRun(t, exitOK, "prune")
	expect(stdout, "pruned "+shared, "combined: 0 into 0", "removed: 0 not used within the limit (30d), 0 for the size limit (1 GiB)", "freed: 0 B")

	// prune does not guess what an invalid limit means.
	t.Setenv(cache.EnvMax, "tiny")
	if stdout, stderr := cacheRun(t, exitError, "prune"); stdout != "" || !strings.Contains(stderr, cache.EnvMax) {
		t.Errorf("prune with an invalid limit: stdout = %q, stderr = %q", stdout, stderr)
	}
	if stdout, stderr := cacheRun(t, exitError, "info"); !strings.Contains(stdout, "1 GiB") || !strings.Contains(stderr, cache.EnvMax) {
		t.Errorf("info with an invalid limit: stdout = %q, stderr = %q", stdout, stderr)
	}
	if got := files(); got != 3 {
		t.Errorf("%d segments left, want 3", got)
	}
	t.Setenv(cache.EnvTTL, "0")
	t.Setenv(cache.EnvMax, "1B")
	stdout, _ = cacheRun(t, exitOK, "info")
	expect(stdout, "none (GOMUTATOR_CACHE_TTL)", "1 B (GOMUTATOR_CACHE_MAX)")
	stdout, _ = cacheRun(t, exitOK, "prune")
	expect(stdout, "removed: 0 not used within the limit (none), 3 for the size limit (1 B)")
	if got := files(); got != 0 {
		t.Errorf("prune left %d segments", got)
	}

	saveSegments(t, shared, 2)
	stdout, _ = cacheRun(t, exitOK, "clean")
	expect(stdout, "cleaned "+shared, "package states removed: 2")
	var left []string
	for _, sub := range []string{".", "v13"} {
		entries, err := os.ReadDir(filepath.Join(shared, sub))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			left = append(left, e.Name())
		}
	}
	if got, want := strings.Join(left, " "), ".gitignore notes.txt snapshot.json v13 main.go"; got != want {
		t.Errorf("clean left %q, want %q", got, want)
	}
	stdout, _ = cacheRun(t, exitOK, "info")
	expect(stdout, "package states: 0 ", "segment files: 0 ", "size: 0 B")
}

// TestCacheErrors checks the help and wrong arguments.
func TestCacheErrors(t *testing.T) {
	dir := clearCacheEnv(t)
	for _, args := range [][]string{{"--help"}, {"help"}, {"-h"}, {"prune", "--help"}} {
		stdout, stderr := cacheRun(t, exitOK, args...)
		for _, want := range []string{"Usage: gomutator cache", "  dir ", "  info ", "  prune ", "  clean ", "--cache-dir", cache.EnvDir, cache.EnvTTL, cache.EnvMax, "30d", "1 GiB"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("%q: the help does not have %q:\n%s", args, want, stdout)
			}
		}
		if stderr != "" {
			t.Errorf("%q: stderr = %q", args, stderr)
		}
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--help"}, &stdout, &stderr, noRun(t)); code != exitOK || !strings.Contains(stdout.String(), "  cache <subcommand>") {
		t.Errorf("the help does not have the cache subcommand:\n%s", stdout.String())
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for want, args := range map[string][]string{
		"Usage: gomutator cache":            nil,
		"unknown subcommand: cache x":       {"x"},
		"takes no arguments":                {"clean", "x"},
		"unknown flag: --force":             {"clean", "--force"},
		"--cache-dir requires a value":      {"dir", "--cache-dir"},
		"invalid value for --cache-dir":     {"dir", "--cache-dir="},
		`invalid value for --cache-dir: "-`: {"dir", "--cache-dir", "--help"},
		"is not a directory":                {"clean", "--cache-dir", "file"},
	} {
		if stdout, stderr := cacheRun(t, exitError, args...); stdout != "" || !strings.Contains(stderr, want) {
			t.Errorf("%q: stdout = %q, stderr = %q; want %q", args, stdout, stderr, want)
		}
	}
}

// TestRunCacheLimits checks that a run with an invalid limit goes on with a warning.
func TestRunCacheLimits(t *testing.T) {
	clearCacheEnv(t)
	fake := func(_ context.Context, cfg runner.Config) (*runner.Report, error) {
		return &runner.Report{DryRun: cfg.DryRun}, nil
	}
	for _, tt := range []struct {
		ttl, size string
		args      []string
		want      int
	}{{want: 0}, {ttl: "1w", want: 1}, {ttl: "1w", size: "big", want: 2}, {ttl: "1w", args: []string{"--dry-run"}, want: 0}} {
		t.Setenv(cache.EnvTTL, tt.ttl)
		t.Setenv(cache.EnvMax, tt.size)
		var stdout, stderr bytes.Buffer
		if code := run(append([]string{"run", "--no-progress"}, tt.args...), &stdout, &stderr, fake); code != exitOK {
			t.Errorf("%+v: exit code %d", tt, code)
		}
		if got := strings.Count(stderr.String(), "warning: GOMUTATOR_CACHE_"); got != tt.want {
			t.Errorf("%+v: %d warnings, want %d:\n%s", tt, got, tt.want, stderr.String())
		}
	}
}

func TestFormatLimits(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1: "1 B", 1023: "1023 B", 1536: "1.5 KiB", 1 << 30: "1 GiB", 5 << 40: "5 TiB", 1 << 50: "1024 TiB"} {
		if got := formatBytes(n); got != want {
			t.Errorf("formatBytes(%d) = %q, want %q", n, got, want)
		}
	}
	for d, want := range map[time.Duration]string{0: "none", 30 * 24 * time.Hour: "30d", 90 * time.Minute: "1h30m0s"} {
		if got := formatTTL(d); got != want {
			t.Errorf("formatTTL(%v) = %q, want %q", d, got, want)
		}
	}
}
