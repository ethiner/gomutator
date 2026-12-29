package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var linux = host{"linux", 8}

func TestParseDefaults(t *testing.T) {
	o, err := parse(nil, linux, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	// targets starts with gin and chi, which are the default.
	want := options{base: "main", head: "HEAD", targets: targets[:2], patterns: []string{"./..."}, runs: 1}
	if !reflect.DeepEqual(o, want) {
		t.Errorf("got  %+v\nwant %+v", o, want)
	}
}

func TestParse(t *testing.T) {
	args := "--base v1 --head v2 --targets chi --pkg ./middleware,. --runs 3 --parallel 2 --cpus 4 --wait-idle 10m --cache-dir c --out r.md"
	o, err := parse(strings.Fields(args), linux, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	want := options{base: "v1", head: "v2", targets: targets[1:2], patterns: []string{"./middleware", "."}, runs: 3,
		parallel: 2, cpus: 4, waitIdle: 10 * time.Minute, cacheDir: "c", out: "r.md"}
	if !reflect.DeepEqual(o, want) {
		t.Errorf("got  %+v\nwant %+v", o, want)
	}
}

func TestParseErrors(t *testing.T) {
	for _, tt := range []struct {
		args string
		goos string
		want string // part of the message
	}{
		{"gin", "linux", "unexpected argument"},
		{"--targets echo", "linux", "unknown target"},
		{"--targets gin,gin", "linux", "given twice"},
		{"--pkg ./middleware", "linux", "single target"},
		{"--targets chi --pkg --dry-run", "linux", "invalid pattern"},
		{"--targets chi --pkg .,", "linux", "invalid pattern"},
		{"--runs 0", "linux", "--runs"},
		{"--parallel -1", "linux", "--parallel"},
		{"--cpus 9", "linux", "from 1 to 8"},
		{"--wait-idle -1s", "linux", "--wait-idle"},
		{"--cpus 4", "darwin", "only on Linux"},
		{"--wait-idle 1m", "darwin", "only on Linux"},
	} {
		_, err := parse(strings.Fields(tt.args), host{tt.goos, 8}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%q on %s: error %v, want one with %q", tt.args, tt.goos, err, tt.want)
		}
	}
	if _, err := parse([]string{"-h"}, linux, io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("-h: error %v, want ErrHelp", err)
	}
}

// Targets whose tests listen on ports must not run on Windows by accident.
func TestGuard(t *testing.T) {
	for _, tt := range []struct {
		args    string
		goos    string
		refused string // the targets that the message names; empty if they run
	}{
		{"", "windows", "gin and chi"},
		{"--targets chi", "windows", "chi"},
		{"--targets sample,gin", "windows", "gin"},
		{"--targets sample", "windows", ""},
		{"--allow-windows", "windows", ""},
		{"", "linux", ""},
		{"", "darwin", ""},
	} {
		_, err := parse(strings.Fields(tt.args), host{tt.goos, 8}, io.Discard)
		if tt.refused == "" {
			if err != nil {
				t.Errorf("%q on %s: %v", tt.args, tt.goos, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "not running "+tt.refused+" on Windows") || !strings.Contains(err.Error(), "--allow-windows") {
			t.Errorf("%q on %s: error %v, want one that refuses %s", tt.args, tt.goos, err, tt.refused)
		}
	}
}

func TestOrder(t *testing.T) {
	want := []turn{{0, 1}, {1, 1}, {1, 2}, {0, 2}, {0, 3}, {1, 3}}
	if got := order(3); !reflect.DeepEqual(got, want) {
		t.Errorf("order(3) = %v, want %v", got, want)
	}
}

func TestGomutatorArgs(t *testing.T) {
	for _, tt := range []struct {
		o    options
		want string
	}{
		{options{patterns: []string{"./..."}}, "gm_base run --no-cache --format json --output r.json ./..."},
		{options{patterns: []string{".", "./a"}, cpus: 4, parallel: 2},
			"taskset -c 0-3 gm_base run --no-cache --format json --output r.json --parallel 2 . ./a"},
	} {
		if got := strings.Join(gomutatorArgs(tt.o, "gm_base", "r.json"), " "); got != tt.want {
			t.Errorf("got  %s\nwant %s", got, tt.want)
		}
	}
}

func TestReadVerdicts(t *testing.T) {
	mutant := func(line, mutator, original, replacement, status string) string {
		return `{"id": "x", "mutatorName": "` + mutator + `", "replacement": "` + replacement +
			`", "description": "` + mutator + ": " + original + " → " + replacement + `", "status": "` + status +
			`", "location": {"start": {"line": ` + line + `, "column": 5}, "end": {"line": 99, "column": 9}}}`
	}
	want := map[string]string{
		"b.go:3:5 ROR: < → <=":  "Killed",
		"b.go:3:5 ROR: < → >":   "Survived",
		"a/a.go:7:5 COND: true": "Killed",
		"a/a.go:8:5 ZERO":       "NoCoverage",
		"a/a.go:9:5 STMT":       "Survived",
		"a/a.go:10:5 NOT":       "Killed",
		"a/a.go:9:5 STMT (2)":   "Timeout",
	}
	// The words that a revision uses must not matter.
	for _, words := range [][4]string{{"condition", "statement", "deleted", "zero value"}, {"cond", "stmt", "removed", "0"}} {
		got, err := readVerdicts([]byte(`{"schemaVersion": "2", "files": {
			"b.go": {"mutants": [` + mutant("3", "ROR", "<", "<=", "Killed") + "," + mutant("3", "ROR", "<", ">", "Survived") + `]},
			"a/a.go": {"mutants": [` + strings.Join([]string{
			mutant("7", "COND", words[0], "true", "Killed"),
			mutant("8", "ZERO", "return", words[3], "NoCoverage"),
			mutant("9", "STMT", words[1], words[2], "Survived"),
			mutant("9", "STMT", words[1], words[2], "Timeout"),
			mutant("10", "NOT", "!", words[2], "Killed"),
		}, ",") + `]}}}`))
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got  %v\nwant %v", got, want)
		}
	}
	if _, err := readVerdicts([]byte("no JSON")); err == nil {
		t.Error("no error for a broken report")
	}
}

func TestParseCPUTimes(t *testing.T) {
	got, err := parseCPUTimes("cpu  100 1 20 1000 50 2 3 4 90 0\ncpu0 1 2 3 4 5 6 7 8 9 0\n")
	if want := (cpuTimes{busy: 130, total: 1180}); err != nil || got != want {
		t.Errorf("got %+v, %v, want %+v", got, err, want)
	}
	for _, s := range []string{"", "cpu 1 2 3", "cpu a b c d e f g h", "intr 1 2 3 4 5 6 7 8"} {
		if _, err := parseCPUTimes(s); err == nil {
			t.Errorf("%q: no error", s)
		}
	}
}

func TestWaitIdle(t *testing.T) {
	// reader returns a function that reads the times after intervals of 100 ticks with these busy ticks.
	reader := func(busy ...uint64) func() (cpuTimes, error) {
		var now cpuTimes
		first := true
		return func() (cpuTimes, error) {
			if first {
				first = false
				return now, nil
			}
			if len(busy) == 0 {
				return now, errors.New("read once too often")
			}
			now.busy += busy[0]
			now.total += 100
			busy = busy[1:]
			return now, nil
		}
	}
	if idle, err := waitIdle(t.Context(), time.Hour, 0, reader(80, 5, 4)); !idle || err != nil {
		t.Errorf("becomes idle: %v, %v", idle, err)
	}
	if idle, err := waitIdle(t.Context(), -1, 0, reader(80)); idle || err != nil {
		t.Errorf("stays busy: %v, %v", idle, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := waitIdle(ctx, time.Hour, time.Hour, reader()); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: %v", err)
	}
}

// Exporting takes the files from the commit, not from the working tree, and leaves the repository
// alone. A download is made only once.
func TestSource(t *testing.T) {
	repo := t.TempDir()
	file := filepath.Join(repo, "a.txt")
	inRepo := func(args ...string) string {
		t.Helper()
		out, err := git(t.Context(), append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "core.autocrlf=false"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	inRepo("init", "--quiet")
	write("old\n")
	inRepo("add", ".")
	inRepo("commit", "--quiet", "--message=old")
	commit := inRepo("rev-parse", "HEAD")
	write("new\n")
	inRepo("commit", "--quiet", "--all", "--message=new")
	write("uncommitted\n")
	inRepo("add", ".")
	before := inRepo("status", "--porcelain")

	cache := filepath.Join(t.TempDir(), "cache")
	downloads := 0
	logf := func(string, ...any) { downloads++ }
	tgt := target{name: "x", url: repo, commit: commit}
	var s source
	for range 2 {
		var err error
		if s, err = download(t.Context(), tgt, cache, logf); err != nil {
			t.Fatal(err)
		}
	}
	if downloads != 1 {
		t.Errorf("downloaded %d times, want 1", downloads)
	}
	for _, s := range []source{s, {filepath.Join(repo, ".git"), commit}} {
		dir := filepath.Join(t.TempDir(), "out")
		for range 2 { // The second time, dir exists and has a file that must go.
			if err := s.export(t.Context(), dir); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(filepath.Join(dir, "a.txt"))
			if err != nil || string(b) != "old\n" {
				t.Errorf("exported %q, %v, want the content of the commit", b, err)
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 1 {
				t.Errorf("exported %v, want only a.txt", entries)
			}
			if err := os.WriteFile(filepath.Join(dir, "left"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if after := inRepo("status", "--porcelain"); after != before {
		t.Errorf("the status of the repository changed from %q to %q", before, after)
	}
}

func TestReportWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "report.md")
	var stdout bytes.Buffer
	w := &reportWriter{stdout: &stdout, path: path}
	for _, part := range []string{"a\n", "b\n"} {
		if err := w.add(part); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "a\nb\n" || stdout.String() != "a\nb\n" {
		t.Errorf("file %q (%v), stdout %q, want both parts in both", b, err, &stdout)
	}
	if err := (&reportWriter{stdout: io.Discard, path: filepath.Join(path, "x")}).add("a"); err == nil {
		t.Error("no error for a path that cannot be written")
	}
}
