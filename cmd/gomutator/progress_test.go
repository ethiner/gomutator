package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ethiner/gomutator/internal/runner"
)

func TestProgressTTY(t *testing.T) {
	pp := &progressPrinter{tty: true}
	s := runner.ProgressState{Packages: 12, Index: 2, Seq: 2, Package: "example.com/foo", Mutants: 120, Phase: "evaluating", Batch: 120, Done: 37, Elapsed: 151 * time.Second}
	if got, want := pp.render(s), "\r[2/12] example.com/foo evaluating 37/120 2m31s"; got != want {
		t.Errorf("first line = %q, want %q", got, want)
	}
	// A shorter line clears the rest of the previous one with spaces.
	s.Phase, s.Elapsed = "building", 152*time.Second
	got := pp.render(s)
	if want := "\r[2/12] example.com/foo building 2m32s"; !strings.HasPrefix(got, want) || displayWidth(got[1:]) != displayWidth("[2/12] example.com/foo evaluating 37/120 2m31s") {
		t.Errorf("second line = %q, want %q followed by spaces (up to the width of the previous line)", got, want)
	}
	// A package without a phase (reused in stage 1), and the time before the first package.
	if got := pp.render(runner.ProgressState{Packages: 12, Index: 3, Package: "example.com/bar", Elapsed: time.Second}); !strings.HasPrefix(got, "\r[3/12] example.com/bar 1s") {
		t.Errorf("no phase = %q", got)
	}
	if got := pp.render(runner.ProgressState{Phase: "loading", Elapsed: 2 * time.Second}); !strings.HasPrefix(got, "\rloading 2s") {
		t.Errorf("before the first package = %q", got)
	}
	// The front of a long package path is replaced with ... so that the line fits in 79 columns.
	long := runner.ProgressState{Packages: 120, Index: 100, Package: "example.com/" + strings.Repeat("abcdefghij/", 8) + "last", Phase: "measuring coverage", Elapsed: time.Hour}
	got = pp.render(long)
	line := strings.TrimRight(got[1:], " ")
	if displayWidth(line) > maxLineWidth || !strings.Contains(line, "...") || !strings.HasSuffix(line, "/last measuring coverage 1h0m0s") {
		t.Errorf("long line = %q (width %d)", line, displayWidth(line))
	}
	if got := pp.clear(); got != "\r"+strings.Repeat(" ", pp.lastWidth)+"\r" || pp.lastWidth == 0 {
		t.Errorf("clear = %q", got)
	}
}

// TestProgressPlain checks the output when stderr is not a terminal. Nothing is printed for the
// first 30 seconds (a short run prints nothing to stderr). After that, one line is printed when
// work on a package starts and every 30 seconds. Lines start with "gomutator progress:" to keep
// them apart from error lines ("gomutator:").
func TestProgressPlain(t *testing.T) {
	pp := &progressPrinter{beat: 30 * time.Second, quiet: 30 * time.Second}
	// Nothing is printed for the first 30 seconds, even when a package starts.
	s := runner.ProgressState{Packages: 3, Index: 1, Seq: 1, Package: "example.com/a", Mutants: 40, Phase: "building", Elapsed: 2 * time.Second}
	if got := pp.render(s); got != "" {
		t.Errorf("package started before 30 seconds = %q", got)
	}
	// After 30 seconds, the current package is printed.
	s.Phase, s.Batch, s.Done, s.Runs, s.Elapsed = "evaluating", 30, 4, 9, 31*time.Second
	if got, want := pp.render(s), "gomutator progress: [1/3] example.com/a: mutants to evaluate: 40 (elapsed 31s)\n"; got != want {
		t.Errorf("after 30 seconds = %q, want %q", got, want)
	}
	// Packages reused in stage 1 (without a phase) are not printed.
	s = runner.ProgressState{Packages: 3, Index: 2, Seq: 2, Package: "example.com/b", Mutants: 5, Elapsed: 40 * time.Second}
	if got := pp.render(s); got != "" {
		t.Errorf("no phase = %q", got)
	}
	s = runner.ProgressState{Packages: 3, Index: 3, Seq: 3, Package: "example.com/c", Mutants: 40, Phase: "building", Elapsed: 42 * time.Second}
	if got, want := pp.render(s), "gomutator progress: [3/3] example.com/c: mutants to evaluate: 40 (elapsed 42s)\n"; got != want {
		t.Errorf("package start = %q, want %q", got, want)
	}
	s.Phase, s.Batch, s.Done, s.Runs, s.Elapsed = "evaluating", 30, 4, 9, 60*time.Second
	if got := pp.render(s); got != "" {
		t.Errorf("less than 30 seconds after the previous line = %q", got)
	}
	s.Elapsed = 73 * time.Second
	if got, want := pp.render(s), "gomutator progress: [3/3] example.com/c: evaluating 4/30, launches: 9 (elapsed 1m13s)\n"; got != want {
		t.Errorf("every 30 seconds = %q, want %q", got, want)
	}
	if got := pp.render(s); got != "" {
		t.Errorf("right after that = %q", got)
	}
	if got := pp.clear(); got != "" {
		t.Errorf("clear without a TTY = %q", got)
	}
	// Even before the first package, a line is printed after 30 seconds.
	pp = &progressPrinter{beat: 30 * time.Second, quiet: 30 * time.Second}
	if got, want := pp.render(runner.ProgressState{Phase: "loading", Elapsed: 31 * time.Second}), "gomutator progress: loading (elapsed 31s)\n"; got != want {
		t.Errorf("loading = %q, want %q", got, want)
	}
}

// TestStartProgressQuiet checks that startProgress sets the quiet first 30 seconds for output that
// is not a terminal (the render tests build progressPrinter by hand, so the wiring of the CLI is
// checked here).
func TestStartProgressQuiet(t *testing.T) {
	var buf bytes.Buffer
	pp := startProgress(&buf, runner.NewProgress())
	defer pp.Stop()
	if pp.tty || pp.quiet != progressBeat || pp.beat != progressBeat {
		t.Errorf("tty %v, quiet %s, beat %s; want false, %s, %s", pp.tty, pp.quiet, pp.beat, progressBeat, progressBeat)
	}
}

// TestPlainEnv checks that in CI (the CI environment variable is not empty) and with TERM=dumb, the
// line is not rewritten even if stderr is a terminal (in a CI that allocates a PTY, the rewritten
// lines pile up in the log).
func TestPlainEnv(t *testing.T) {
	for _, c := range []struct {
		env  map[string]string
		want bool
	}{
		{map[string]string{}, false},
		{map[string]string{"TERM": "xterm-256color"}, false},
		{map[string]string{"CI": "true"}, true},
		{map[string]string{"CI": "1", "TERM": "xterm"}, true},
		{map[string]string{"TERM": "dumb"}, true},
	} {
		if got := plainEnv(func(k string) string { return c.env[k] }); got != c.want {
			t.Errorf("%v: plainEnv = %v, want %v", c.env, got, c.want)
		}
	}
}

// TestProgressConfirming checks what is shown about the mutants of the batch, on a terminal and otherwise.
func TestProgressConfirming(t *testing.T) {
	for _, tt := range []struct {
		done, killed, survived, confirming int
		want                               string
	}{
		{0, 0, 0, 0, "evaluating 0/400"},
		{0, 0, 0, 3, "evaluating 0/400 (3 to confirm)"},
		{120, 98, 22, 7, "evaluating 120/400 (7 to confirm) 81%"},
		{120, 98, 22, 0, "evaluating 120/400 81%"},
		{2, 0, 2, 0, "evaluating 2/400 0%"},
		{400, 399, 1, 0, "evaluating 400/400 99%"}, // rounded down, so 100% means all
		{400, 400, 0, 0, "evaluating 400/400 100%"},
	} {
		s := runner.ProgressState{Packages: 12, Index: 3, Seq: 3, Package: "pkg", Mutants: 400, Phase: "evaluating", Batch: 400,
			Done: tt.done, Killed: tt.killed, Survived: tt.survived, Confirming: tt.confirming, Runs: 500, Elapsed: 130 * time.Second}
		tty := &progressPrinter{tty: true}
		if got, want := tty.render(s), "\r[3/12] pkg "+tt.want+" 2m10s"; got != want {
			t.Errorf("terminal: %q, want %q", got, want)
		}
		plain := &progressPrinter{beat: 30 * time.Second, shownSeq: 3}
		if got, want := plain.render(s), "gomutator progress: [3/12] pkg: "+tt.want+", launches: 500 (elapsed 2m10s)\n"; got != want {
			t.Errorf("no terminal: %q, want %q", got, want)
		}
	}
	// Another phase, such as a check with no mutant active, hides the numbers.
	if got := phaseText(runner.ProgressState{Phase: "alone check", Batch: 4, Confirming: 1, Killed: 1}, ""); got != "alone check" {
		t.Errorf("other phase: %q", got)
	}
}

func TestDisplayWidth(t *testing.T) {
	for s, want := range map[string]int{"abc": 3, "判定": 4, "[1/2] a 判定 1/2 1s": 19, "カバレッジ": 10, "、": 2} {
		if got := displayWidth(s); got != want {
			t.Errorf("displayWidth(%q) = %d, want %d", s, got, want)
		}
	}
}

// TestRunProgressFlag checks that --no-progress leaves runner.Config.Progress unset, and that
// otherwise it is set and does not pollute stdout (it is not set for a dry run).
func TestRunProgressFlag(t *testing.T) {
	t.Chdir(t.TempDir())
	var got runner.Config
	fake := func(_ context.Context, cfg runner.Config) (*runner.Report, error) {
		got = cfg
		return &runner.Report{DryRun: cfg.DryRun}, nil
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"run", "--format", "json", "./..."}, &stdout, &stderr, fake); code != 0 || got.Progress == nil {
		t.Fatalf("default: exit code %d, Progress %v", code, got.Progress)
	}
	if !strings.HasPrefix(stdout.String(), "{") {
		t.Errorf("stdout of --format json does not start as JSON: %q", stdout.String())
	}
	for _, args := range [][]string{{"run", "--no-progress", "./..."}, {"run", "--dry-run", "./..."}} {
		if code := run(args, &stdout, &stderr, fake); code != 0 || got.Progress != nil {
			t.Errorf("%q: exit code %d, Progress %v; want nil", args, code, got.Progress)
		}
	}
	if _, err := parseRunArgs([]string{"--no-progress=1"}); err == nil {
		t.Error("no error for --no-progress=1")
	}
}

// TestFitLineNonASCII checks that dropping the front of a long package path that contains Japanese
// or other non-ASCII text never cuts in the middle of a character (it used to cut by bytes and sent
// broken UTF-8 to the terminal). The result still fits in 79 columns and uses nearly all of them
// (one column can be left over because of characters of width 2).
func TestFitLineNonASCII(t *testing.T) {
	for n := 5; n < 15; n++ {
		for _, last := range []string{"pkg", "pkgx", "pkgxy"} {
			s := runner.ProgressState{Packages: 1, Index: 1, Package: "example.com/" + strings.Repeat("日本語/", n) + last, Phase: "building", Elapsed: 10 * time.Second}
			line := fitLine(s)
			if full := "[1/1] " + s.Package + " building 10s"; displayWidth(full) <= maxLineWidth {
				if line != full {
					t.Errorf("%d repeats (%s): %q, want %q with nothing dropped", n, last, line, full)
				}
				continue
			}
			w := displayWidth(line)
			if !utf8.ValidString(line) || w > maxLineWidth || w < maxLineWidth-1 || !strings.HasPrefix(line, "[1/1] ...") || !strings.HasSuffix(line, "/"+last+" building 10s") {
				t.Errorf("%d repeats (%s): %q (width %d, valid UTF-8: %v)", n, last, line, w, utf8.ValidString(line))
			}
		}
	}
}

// TestProgressStopTwice checks that calling Stop twice does not crash (a deferred call on top of an
// explicit one used to close a closed channel and panic).
func TestProgressStopTwice(t *testing.T) {
	var buf bytes.Buffer
	pp := startProgress(&buf, runner.NewProgress())
	pp.Stop()
	pp.Stop()
}
