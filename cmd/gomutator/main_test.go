package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/instrument"
	"github.com/ethiner/gomutator/internal/mutators"
	"github.com/ethiner/gomutator/internal/runner"
)

// noRun returns a mutationRunner that fails the test if it is called. It keeps the real runner.Run
// from running even when a mutation breaks argument parsing (so that nothing is written to
// .gomutator/ in the current directory and nothing heavy is run).
func noRun(t *testing.T) mutationRunner {
	return func(context.Context, runner.Config) (*runner.Report, error) {
		t.Error("tried to run mutation testing")
		return nil, errors.New("must not run")
	}
}

// parseRunArgs does what runCmd does with the arguments if there is no configuration file.
func parseRunArgs(args []string) (runOptions, error) {
	o, _, err := parseRunFlags(args)
	if err == nil {
		err = o.finish()
	}
	return o, err
}

// The tests must not use the cache of the user, and what they find must not depend on where they run: in a CI
// job, in a Git hook, or with a temporary directory that is in a repository.
func TestMain(m *testing.M) {
	for _, name := range append([]string{cache.EnvDir, envGitDir, envGitCommonDir}, ciVars...) {
		os.Unsetenv(name)
	}
	os.Setenv(envGitCeiling, os.TempDir())
	if dir := os.Getenv(announceEnv); dir != "" {
		announceAndWait(dir)
	}
	os.Exit(m.Run())
}

func TestRun(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{name: "no arguments", args: nil, wantCode: 1, wantStderr: "Usage:"},
		{name: "version", args: []string{"version"}, wantCode: 0, wantStdout: version},
		{name: "help", args: []string{"help"}, wantCode: 0, wantStdout: "Usage:"},
		{name: "help shows the default parallelism", args: []string{"help"}, wantCode: 0,
			wantStdout: fmt.Sprintf("(default: the number of CPUs, up to %d; %d on this machine)", runner.MaxDefaultParallel, runner.DefaultParallel(runtime.NumCPU()))},
		{name: "help shows the directive syntax", args: []string{"help"}, wantCode: 0, wantStdout: "//gomutator:ignore <mutator,…|all> <reason>"},
		{name: "unknown flag for run", args: []string{"run", "-x"}, wantCode: 1, wantStderr: "unknown flag: -x"},
		{name: "unknown subcommand", args: []string{"nope"}, wantCode: 1, wantStderr: "unknown subcommand: nope"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if got := run(tt.args, &stdout, &stderr, noRun(t)); got != tt.wantCode {
				t.Errorf("exit code = %d, want %d", got, tt.wantCode)
			}
			if !strings.Contains(stdout.String(), tt.wantStdout) {
				t.Errorf("stdout = %q, want it to contain %q", stdout.String(), tt.wantStdout)
			}
			if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}

func TestPrintWarnings(t *testing.T) {
	var buf bytes.Buffer
	printWarnings(&buf, &runner.Report{Warnings: []string{"first", "second"}})
	if got, want := buf.String(), "warning: first\nwarning: second\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

// TestRunWarningLines checks that a warning of several lines goes to stderr as it is, with each format, and that
// stdout has nothing of it. GitHub reads commands that start with :: from both, so no line of it may do that.
func TestRunWarningLines(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	file := filepath.Join(dir, "p.go")
	if err := os.WriteFile(file, []byte("package p\n\nfunc Pos(x int) bool { return x > 0 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const warning = "example.com/p: tests that did something:\n  TestA (1 time)\n  TestB (2 times)"
	fake := func(context.Context, runner.Config) (*runner.Report, error) {
		rep := reportOf(map[runner.Status]int{runner.Killed: 1, runner.Survived: 1})
		for i := range rep.Results {
			rep.Results[i].Pos = token.Position{Filename: file, Line: 3, Column: 33}
		}
		rep.Warnings = []string{warning, "second"}
		return rep, nil
	}
	for _, format := range []string{"text", "github", "json", "agent"} {
		var stdout, stderr bytes.Buffer
		if code := run([]string{"run", "--no-progress", "--format", format}, &stdout, &stderr, fake); code != 0 {
			t.Fatalf("%s: exit code %d\nstderr:\n%s", format, code, stderr.String())
		}
		if want := "warning: " + warning + "\nwarning: second\n"; stderr.String() != want {
			t.Errorf("%s: stderr = %q, want %q", format, stderr.String(), want)
		}
		for line := range strings.Lines(stderr.String()) {
			if strings.HasPrefix(strings.TrimSpace(line), "::") {
				t.Errorf("%s: stderr has the line %q", format, line)
			}
		}
		if out := stdout.String(); strings.Contains(out, "TestA") || strings.Contains(out, "warning: ") || (format == "json" || format == "agent") && !json.Valid(stdout.Bytes()) {
			t.Errorf("%s: stdout = %q, want no warnings in it", format, out)
		}
	}
}

func TestParseRunArgs(t *testing.T) {
	for _, args := range [][]string{{"--no-cache", "./..."}, {"./...", "-no-cache"}} {
		o, err := parseRunArgs(args)
		if err != nil || !o.noCache || len(o.patterns) != 1 || o.patterns[0] != "./..." {
			t.Errorf("parseRunArgs(%q) = %+v, %v", args, o, err)
		}
	}
	if o, err := parseRunArgs([]string{"./a", "./b"}); err != nil || o.noCache || o.cross || len(o.patterns) != 2 {
		t.Errorf("no flags = %+v, %v", o, err)
	}
	for _, args := range [][]string{{"--cross-package", "./..."}, {"./...", "-cross-package"}} {
		o, err := parseRunArgs(args)
		if err != nil || !o.cross || len(o.patterns) != 1 || o.patterns[0] != "./..." {
			t.Errorf("parseRunArgs(%q) = %+v, %v", args, o, err)
		}
	}
	// Full mode is the default. =all means the same (the older spelling). Fast mode is used only
	// with =uncovered.
	for _, args := range [][]string{{"--cross-package", "./..."}, {"--cross-package=all", "./..."}, {"--cross-package=all", "--cross-package", "./..."},
		{"--cross-package", "--cross-package", "./..."}} {
		if o, err := parseRunArgs(args); err != nil || !o.cross || o.uncovered || len(o.patterns) != 1 {
			t.Errorf("%q: %+v, %v; want full mode", args, o, err)
		}
	}
	if o, err := parseRunArgs([]string{"--cross-package=uncovered", "./..."}); err != nil || !o.cross || !o.uncovered || len(o.patterns) != 1 {
		t.Errorf("--cross-package=uncovered: %+v, %v; want fast mode", o, err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--cross-package", "all"}, "--cross-package=all"},
		{[]string{"--cross-package", "all", "./..."}, "--cross-package=all"},
		{[]string{"--cross-package", "uncovered"}, "--cross-package=uncovered"},
		{[]string{"--cross-package=uncovered", "--cross-package", "./..."}, "use only one"},
		{[]string{"--cross-package=all", "--cross-package=uncovered"}, "use only one"},
	} {
		if o, err := parseRunArgs(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: %+v, %v; want an error containing %q", tc.args, o, err, tc.want)
		}
	}
	if _, err := parseRunArgs([]string{"--cross-package=true"}); err == nil || err.Error() != "--cross-package accepts only all or uncovered (all if omitted): --cross-package=true" {
		t.Errorf("error for --cross-package with a value other than all and uncovered = %v", err)
	}
	if o, err := parseRunArgs([]string{"--no-infection", "./..."}); err != nil || !o.noInf || len(o.patterns) != 1 {
		t.Errorf("--no-infection: %+v, %v", o, err)
	}
	if o, err := parseRunArgs([]string{"./..."}); err != nil || o.noInf {
		t.Errorf("no flags: %+v, %v; want tests selected by infection", o, err)
	}
	if _, err := parseRunArgs([]string{"--no-infection=1"}); err == nil || err.Error() != "--no-infection takes no value: --no-infection=1" {
		t.Errorf("error for --no-infection with a value = %v", err)
	}
	if _, err := parseRunArgs([]string{"--nope"}); err == nil || err.Error() != "unknown flag: --nope" {
		t.Errorf("error for an unknown flag = %v", err)
	}
}

func TestParseRunArgsSince(t *testing.T) {
	for _, args := range [][]string{{"--since", "main", "./..."}, {"--since=main", "./..."}, {"./...", "-since", "main"}} {
		o, err := parseRunArgs(args)
		if err != nil || o.since != "main" || len(o.patterns) != 1 || o.patterns[0] != "./..." {
			t.Errorf("parseRunArgs(%q) = %+v, %v", args, o, err)
		}
	}
	for _, args := range [][]string{{"--since"}, {"--since="}, {"--since", "--no-cache"}, {"--no-cache=1"}} {
		if _, err := parseRunArgs(args); err == nil {
			t.Errorf("parseRunArgs(%q) succeeded, want an error", args)
		}
	}
}

func TestParseRunArgsOnly(t *testing.T) {
	for _, tt := range []struct{ args, want []string }{
		{[]string{"./..."}, nil},
		{[]string{"--only", "k1", "./..."}, []string{"k1"}},
		{[]string{"--only", "k1", "./...", "--only=k2"}, []string{"k1", "k2"}},
		{[]string{"-only", "k1, k2", "--only", "k3", "./..."}, []string{"k1", "k2", "k3"}},
	} {
		o, err := parseRunArgs(tt.args)
		if err != nil || !slices.Equal(o.only, tt.want) || len(o.patterns) != 1 {
			t.Errorf("parseRunArgs(%q) = %+v, %v; want only %q", tt.args, o, err, tt.want)
		}
	}
	for _, args := range [][]string{{"--only"}, {"--only="}, {"--only", "--no-cache"}, {"--only", "k1,"}, {"--only", " "}} {
		if _, err := parseRunArgs(args); err == nil {
			t.Errorf("parseRunArgs(%q) succeeded, want an error", args)
		}
	}
}

// TestRunOnlyFlag checks that an id copied from the JSON report selects that mutant with --only, that
// the quality gates then look only at it, and that a key that matches nothing exits with code 1.
func TestRunOnlyFlag(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	dir := t.TempDir()
	for name, src := range map[string]string{
		"go.mod":    "module example.com/only\n\ngo 1.22\n",
		"a.go":      "package only\n\nfunc IsAdult(age int) bool { return age >= 18 }\n",
		"a_test.go": "package only\n\nimport \"testing\"\n\nfunc TestIsAdult(t *testing.T) {\n\tif !IsAdult(30) || IsAdult(5) {\n\t\tt.Fatal(\"IsAdult\")\n\t}\n}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	var stdout, stderr bytes.Buffer
	gomutator := func(want int, args ...string) string {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		if got := run(append([]string{"run", "--mutators", "ROR", "--no-progress"}, args...), &stdout, &stderr, runner.Run); got != want {
			t.Fatalf("%q: exit code = %d, want %d\nstdout:\n%s\nstderr:\n%s", args, got, want, stdout.String(), stderr.String())
		}
		return stdout.String()
	}
	var rep struct {
		Files map[string]struct {
			Mutants []struct{ ID, Replacement, Status string }
		}
	}
	if err := json.Unmarshal([]byte(gomutator(2, "--fail-on-survived", "--format", "json")), &rep); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, m := range rep.Files["a.go"].Mutants {
		ids[m.Replacement] = m.ID
	}
	if len(ids) != 5 {
		t.Fatalf("ids = %q, want 5", ids)
	}
	// >= → > survives, and the others are killed.
	out := gomutator(0, "--fail-on-survived", "--min-score", "100", "--only", ids["<"], "--only", ids["=="])
	if !strings.HasPrefix(out, "--only: of 5 mutants, evaluated the 2 that match the given keys\n") || strings.Count(out, "[reused]") != 2 {
		t.Errorf("--only with two killed mutants:\n%s", out)
	}
	if out := gomutator(2, "--fail-on-survived", "--only", ids[">"]); !strings.Contains(out, "Mutants: 1 (Killed 0, Survived 1,") {
		t.Errorf("--only with the survivor:\n%s", out)
	}
	if out := gomutator(1, "--only", "nope"); out != "" || !strings.Contains(stderr.String(), `gomutator: --only: no mutant in the target packages has the key "nope"`) {
		t.Errorf("unknown key: stdout = %q, stderr = %q", out, stderr.String())
	}
}

func TestParseRunArgsMutators(t *testing.T) {
	for _, args := range [][]string{{"--mutators", "cond,ror", "./..."}, {"--mutators=ROR,COND", "./..."}, {"./...", "-mutators", "ROR,COND,ror"}} {
		o, err := parseRunArgs(args)
		if err != nil || strings.Join(o.mutators, ",") != "ROR,COND" || len(o.patterns) != 1 {
			t.Errorf("parseRunArgs(%q) = %+v, %v", args, o, err)
		}
	}
	if o, err := parseRunArgs(nil); err != nil || o.mutators != nil {
		t.Errorf("without --mutators = %+v, %v; want nil", o, err)
	}
	for _, args := range [][]string{{"--mutators"}, {"--mutators="}, {"--mutators", "ROR,XYZ"}, {"--mutators", "ROR,"}} {
		if _, err := parseRunArgs(args); err == nil {
			t.Errorf("parseRunArgs(%q) succeeded, want an error", args)
		}
	}
}

func TestParseRunArgsFormat(t *testing.T) {
	if o, err := parseRunArgs(nil); err != nil || o.format != "text" || o.output != "" {
		t.Errorf("defaults = %+v, %v; want text and stdout", o, err)
	}
	for _, args := range [][]string{{"--format", "json", "--output", "r.json"}, {"--format=json", "-output=r.json"}} {
		if o, err := parseRunArgs(args); err != nil || o.format != "json" || o.output != "r.json" {
			t.Errorf("parseRunArgs(%q) = %+v, %v", args, o, err)
		}
	}
	for _, args := range [][]string{{"--format"}, {"--format", "xml"}, {"--format=JSON"}, {"--output"}, {"--output", "--format"}} {
		if _, err := parseRunArgs(args); err == nil {
			t.Errorf("parseRunArgs(%q) succeeded, want an error", args)
		}
	}
}

// TestWriteReportOutput checks that with --output, nothing is written to stdout and the results go
// to the file.
func TestWriteReportOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.json")
	var stdout bytes.Buffer
	rep := &runner.Report{Since: "main", Total: 3}
	if err := writeReport(context.Background(), &stdout, t.TempDir(), runOptions{format: "json", output: path}, rep); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if stdout.Len() != 0 || !strings.Contains(string(b), `"schemaVersion": "2"`) {
		t.Errorf("stdout = %q, file = %s", stdout.String(), b)
	}
	if err := writeReport(context.Background(), &stdout, t.TempDir(), runOptions{format: "text", output: filepath.Join(path, "x")}, rep); err == nil {
		t.Error("no error for a path that cannot be written")
	}
}

// agentJSON is the part of the output of --format agent that the tests look at.
type agentJSON struct {
	Tool  struct{ Name, Version string }
	Scope struct {
		Since string
		Only  []string
	}
	Summary struct {
		Score                  *float64
		Total, Killed, Pending int
		Equivalent             int
		GapsShown, GapsTotal   int
	}
	Functions map[string]struct{ File, Name, Source string }
	Gaps      []struct {
		ID, File, Status, GapKind string
		EnclosingFunction         struct{ Ref, Name string }
	}
}

// TestRunAgentFormat checks --format agent together with --output and the quality gates: only JSON
// is written to stdout or to the file, warnings and failing gates go to stderr, and the exit code is
// that of the gates.
func TestRunAgentFormat(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	fake := func(_ context.Context, cfg runner.Config) (*runner.Report, error) {
		rep := reportOf(map[runner.Status]int{runner.Killed: 1, runner.Survived: 1})
		rep.Only, rep.Warnings = cfg.Only, []string{"careful"}
		return rep, nil
	}
	for _, output := range []string{"", "gaps.json"} {
		args := []string{"run", "--no-progress", "--format", "agent", "--only", "k1", "--fail-on-survived", "--min-score", "80"}
		if output != "" {
			args = append(args, "--output", output)
		}
		var stdout, stderr bytes.Buffer
		if code := run(args, &stdout, &stderr, fake); code != exitGate {
			t.Errorf("exit code = %d, want %d\nstderr:\n%s", code, exitGate, stderr.String())
		}
		data := stdout.Bytes()
		if output != "" {
			if stdout.Len() != 0 {
				t.Errorf("--output: stdout = %q, want nothing", stdout.String())
			}
			var err error
			if data, err = os.ReadFile(filepath.Join(dir, output)); err != nil {
				t.Fatal(err)
			}
		}
		var got agentJSON
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatalf("invalid JSON: %v\n%s", err, data)
		}
		if got.Tool.Name != "gomutator" || got.Tool.Version != version || !slices.Equal(got.Scope.Only, []string{"k1"}) ||
			got.Summary.Score == nil || *got.Summary.Score != 50 || len(got.Gaps) != 1 {
			t.Errorf("output = %s", data)
		}
		for _, want := range []string{"warning: careful\n", "is below --min-score", "so --fail-on-survived fails"} {
			if !strings.Contains(stderr.String(), want) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), want)
			}
		}
	}
}

// TestRunAgentDryRun checks --format agent with --since and --dry-run: the mutants are only counted,
// and the quality gates do not fail.
func TestRunAgentDryRun(t *testing.T) {
	t.Chdir(t.TempDir())
	fake := func(_ context.Context, cfg runner.Config) (*runner.Report, error) {
		rep := reportOf(map[runner.Status]int{runner.Pending: 2})
		rep.Since, rep.DryRun = cfg.Since, cfg.DryRun
		return rep, nil
	}
	var stdout, stderr bytes.Buffer
	args := []string{"run", "--format", "agent", "--since", "main", "--dry-run", "--fail-on-survived", "--min-score", "80"}
	if code := run(args, &stdout, &stderr, fake); code != exitOK || stderr.Len() != 0 {
		t.Errorf("exit code = %d, stderr = %q; want 0 and nothing", code, stderr.String())
	}
	var got agentJSON
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, stdout.String())
	}
	if got.Scope.Since != "main" || got.Summary.Pending != 2 || got.Summary.Score != nil || got.Gaps == nil || len(got.Gaps) != 0 {
		t.Errorf("output = %s", stdout.String())
	}
}

// TestRunAgentLoop goes through the loop of a coding agent with real runs: read a gap from --format
// agent, add a test, and check the gap again with --only and its id.
func TestRunAgentLoop(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	dir := t.TempDir()
	write := func(name, src string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/loop\n\ngo 1.22\n")
	write("a.go", "package loop\n\nfunc IsAdult(age int) bool { return age >= 18 }\n")
	write("a_test.go", "package loop\n\nimport \"testing\"\n\nfunc TestIsAdult(t *testing.T) {\n\tif !IsAdult(30) || IsAdult(5) {\n\t\tt.Fatal(\"IsAdult\")\n\t}\n}\n")
	t.Chdir(dir)
	gomutator := func(want int, args ...string) agentJSON {
		t.Helper()
		var stdout, stderr bytes.Buffer
		args = append([]string{"run", "--mutators", "ROR", "--no-progress", "--fail-on-survived", "--format", "agent"}, args...)
		if code := run(args, &stdout, &stderr, runner.Run); code != want {
			t.Fatalf("%q: exit code = %d, want %d\nstdout:\n%s\nstderr:\n%s", args, code, want, stdout.String(), stderr.String())
		}
		var got agentJSON
		if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
			t.Fatalf("invalid JSON: %v\n%s", err, stdout.String())
		}
		return got
	}
	got := gomutator(exitGate, "./...")
	if len(got.Gaps) != 1 {
		t.Fatalf("gaps = %+v, want 1 (>= → >)", got.Gaps)
	}
	if g := got.Gaps[0]; g.File != "a.go" || g.GapKind != "not_infected" || g.EnclosingFunction.Name != "IsAdult" ||
		got.Functions[g.EnclosingFunction.Ref].Source != "func IsAdult(age int) bool { return age >= 18 }" {
		t.Errorf("gap = %+v, functions = %+v", g, got.Functions)
	}
	write("b_test.go", "package loop\n\nimport \"testing\"\n\nfunc TestBoundary(t *testing.T) {\n\tif !IsAdult(18) {\n\t\tt.Fatal(\"IsAdult(18)\")\n\t}\n}\n")
	if got := gomutator(exitOK, "--only", got.Gaps[0].ID, "./..."); got.Summary.Total != 1 || got.Summary.Killed != 1 || len(got.Gaps) != 0 {
		t.Errorf("after adding the test: %+v", got)
	}
}

func TestWriteReportGitHubLink(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	src := "package p\n\nfunc F(a, b int) bool { return a < b }\n"
	if err := os.WriteFile(filepath.Join(repo, "sub", "a.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if runtime.GOOS == "windows" {
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, repo).CombinedOutput(); err != nil {
			t.Fatalf("mklink: %v\n%s", err, out)
		}
	} else if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(link, "sub")
	path := filepath.Join(dir, "a.go")
	op := strings.Index(src, "<")
	col := op - strings.LastIndex(src[:op], "\n")
	rep := &runner.Report{Results: []runner.MutantResult{{
		Mutant: instrument.Mutant{
			Pos:     token.Position{Filename: path, Offset: op, Line: 3, Column: col},
			End:     token.Position{Filename: path, Offset: op + 1, Line: 3, Column: col + 1},
			Mutator: "ROR", Original: "<", Replacement: "<=",
		},
		Status: runner.Survived, Tests: []string{"TestF"},
	}}}
	var stdout bytes.Buffer
	if err := writeReport(context.Background(), &stdout, dir, runOptions{format: "github"}, rep); err != nil {
		t.Fatal(err)
	}
	if want := "::warning file=sub/a.go,"; !strings.Contains(stdout.String(), want) {
		t.Errorf("output does not contain %q:\n%s", want, stdout.String())
	}
}

func TestParseRunArgsMinScore(t *testing.T) {
	if o, err := parseRunArgs(nil); err != nil || o.minScore != 0 {
		t.Errorf("default = %+v, %v; want 0", o, err)
	}
	for _, tt := range []struct {
		args []string
		want float64
	}{
		{[]string{"--min-score", "80"}, 80},
		{[]string{"--min-score=75.5", "./..."}, 75.5},
		{[]string{"-min-score", "0"}, 0},
		{[]string{"--min-score", "100"}, 100},
	} {
		if o, err := parseRunArgs(tt.args); err != nil || o.minScore != tt.want {
			t.Errorf("parseRunArgs(%q) = %+v, %v; want minScore %v", tt.args, o, err, tt.want)
		}
	}
	for _, args := range [][]string{{"--min-score"}, {"--min-score="}, {"--min-score", "abc"}, {"--min-score", "NaN"},
		{"--min-score", "Inf"}, {"--min-score", "101"}, {"--min-score", "-1"}, {"--min-score", "80%"}} {
		if _, err := parseRunArgs(args); err == nil {
			t.Errorf("parseRunArgs(%q) succeeded, want an error", args)
		}
	}
}

// reportOf returns a Report with as many mutants of each status as counts specifies.
func reportOf(counts map[runner.Status]int) *runner.Report {
	rep := &runner.Report{}
	for s, n := range counts {
		for range n {
			rep.Results = append(rep.Results, runner.MutantResult{Status: s})
		}
	}
	return rep
}

func TestBelowMinScore(t *testing.T) {
	tests := []struct {
		name     string
		counts   map[runner.Status]int
		minScore float64
		want     string // empty if not below
	}{
		{"exactly equal passes", map[runner.Status]int{runner.Killed: 4, runner.Survived: 1}, 80, ""},
		{"division rounding does not count as below", map[runner.Status]int{runner.Killed: 29, runner.Survived: 71}, 29, ""},
		{"slightly below fails", map[runner.Status]int{runner.Killed: 4, runner.Survived: 1}, 80.1,
			"score 80.0% (mutants: 5, detected: 4) is below --min-score 80.1"},
		{"Timeout is detected, NoCoverage is not", map[runner.Status]int{runner.Timeout: 1, runner.NoCoverage: 3}, 50,
			"score 25.0% (mutants: 4, detected: 1) is below --min-score 50"},
		{"CompileError is not counted", map[runner.Status]int{runner.Killed: 1, runner.CompileError: 9}, 100, ""},
		{"without the flag, all Survived passes", map[runner.Status]int{runner.Survived: 3}, 0, ""},
		{"no check without evaluated mutants", map[runner.Status]int{runner.CompileError: 2}, 100, ""},
		{"no check without mutants", nil, 100, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := belowMinScore(reportOf(tt.counts), tt.minScore); got != tt.want {
				t.Errorf("belowMinScore = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRunGates checks the exit code and the messages of the quality gates for reports of each kind
// of verdict.
func TestRunGates(t *testing.T) {
	t.Chdir(t.TempDir())
	const minMsg, survMsg = "is below --min-score", "so --fail-on-survived fails"
	mixed := map[runner.Status]int{runner.Killed: 1, runner.Survived: 2, runner.NoCoverage: 1}
	for _, tt := range []struct {
		name     string
		counts   map[runner.Status]int
		flags    []string
		wantCode int
		want     []string // in stderr
	}{
		{"survivors without a gate", mixed, nil, exitOK, nil},
		{"--fail-on-survived", mixed, []string{"--fail-on-survived"}, exitGate,
			[]string{"undetected mutants: 3 (Survived 2, NoCoverage 1), " + survMsg}},
		{"NoCoverage alone fails", map[runner.Status]int{runner.NoCoverage: 1}, []string{"--fail-on-survived"}, exitGate, []string{survMsg}},
		{"other verdicts pass", map[runner.Status]int{runner.Killed: 1, runner.Timeout: 1, runner.CompileError: 1, runner.Ignored: 1, runner.Pending: 1},
			[]string{"--fail-on-survived", "--min-score", "100"}, exitOK, nil},
		{"no mutants", nil, []string{"--fail-on-survived"}, exitOK, nil},
		{"--min-score", mixed, []string{"--min-score", "80"}, exitGate, []string{minMsg}},
		{"both fail", mixed, []string{"--min-score", "80", "--fail-on-survived"}, exitGate, []string{minMsg, survMsg}},
		{"only --fail-on-survived fails", mixed, []string{"--min-score", "25", "--fail-on-survived"}, exitGate, []string{survMsg}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake := func(context.Context, runner.Config) (*runner.Report, error) { return reportOf(tt.counts), nil }
			var stdout, stderr bytes.Buffer
			args := append([]string{"run", "--no-progress"}, tt.flags...)
			if got := run(args, &stdout, &stderr, fake); got != tt.wantCode {
				t.Errorf("exit code = %d, want %d\nstderr:\n%s", got, tt.wantCode, stderr.String())
			}
			if n := strings.Count(stderr.String(), "\n"); n != len(tt.want) {
				t.Errorf("stderr = %q, want %d lines", stderr.String(), len(tt.want))
			}
			for _, want := range tt.want {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr = %q, want it to contain %q", stderr.String(), want)
				}
			}
			if stdout.Len() == 0 {
				t.Error("the results were not written")
			}
		})
	}
	if _, err := parseRunArgs([]string{"--fail-on-survived=true"}); err == nil {
		t.Error("no error for --fail-on-survived=true")
	}
}

// TestRunErrorExitCode checks that a failure of the tests with no mutant active is told apart from
// other errors, also when it is wrapped.
func TestRunErrorExitCode(t *testing.T) {
	t.Chdir(t.TempDir())
	baseline := &runner.BaselineError{Err: errors.New("the tests fail")}
	for _, tt := range []struct {
		err  error
		want int
	}{
		{errors.New("could not run go env"), exitError},
		{baseline, exitBaseline},
		{fmt.Errorf("wrapped: %w", baseline), exitBaseline},
	} {
		fake := func(context.Context, runner.Config) (*runner.Report, error) { return nil, tt.err }
		var stdout, stderr bytes.Buffer
		if got := run([]string{"run", "--no-progress", "--fail-on-survived"}, &stdout, &stderr, fake); got != tt.want {
			t.Errorf("%v: exit code = %d, want %d", tt.err, got, tt.want)
		}
		if !strings.Contains(stderr.String(), "gomutator: "+tt.err.Error()) {
			t.Errorf("stderr = %q", stderr.String())
		}
	}
}

// TestRunBaselineExitCode checks with a real run that a failing test gives exit code 4. The failing
// test is not the one that covers the mutant.
func TestRunBaselineExitCode(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":    "module example.com/bl\n\ngo 1.22\n",
		"a.go":      "package bl\n\nfunc IsAdult(age int) bool { return age >= 18 }\n",
		"a_test.go": "package bl\n\nimport \"testing\"\n\nfunc TestIsAdult(t *testing.T) {\n\tif !IsAdult(30) {\n\t\tt.Fatal(\"IsAdult\")\n\t}\n}\n\nfunc TestBroken(t *testing.T) { t.Fatal(\"broken\") }\n",
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	var stdout, stderr bytes.Buffer
	if got := run([]string{"run", "--mutators", "ROR", "--no-progress"}, &stdout, &stderr, runner.Run); got != exitBaseline {
		t.Errorf("exit code = %d, want %d\nstdout:\n%s\nstderr:\n%s", got, exitBaseline, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "the tests fail with no mutant active") {
		t.Errorf("stderr = %q", stderr.String())
	}
}

// TestRunMinScore checks that the run subcommand returns exit code 2 only when the score is below
// --min-score, and that the results are written even then. The tests do not try the boundary of
// IsAdult (18), so >= → > becomes Survived.
func TestRunMinScore(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":    "module example.com/ms\n\ngo 1.22\n",
		"a.go":      "package ms\n\nfunc IsAdult(age int) bool { return age >= 18 }\n",
		"a_test.go": "package ms\n\nimport \"testing\"\n\nfunc TestIsAdult(t *testing.T) {\n\tif !IsAdult(30) || IsAdult(5) {\n\t\tt.Fatal(\"IsAdult\")\n\t}\n}\n",
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)

	tests := []struct {
		name       string
		flags      []string
		wantCode   int
		wantStderr string
	}{
		{name: "no flag", flags: nil, wantCode: 0},
		{name: "below", flags: []string{"--min-score", "100"}, wantCode: exitGate, wantStderr: "is below --min-score"},
		{name: "above", flags: []string{"--min-score", "1"}, wantCode: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			// Progress is printed to stderr once a run takes longer than a second, which depends on
			// the speed of the machine, so turn it off.
			args := append([]string{"run", "--mutators", "ROR", "--no-progress"}, tt.flags...)
			if got := run(args, &stdout, &stderr, runner.Run); got != tt.wantCode {
				t.Errorf("exit code = %d, want %d\nstdout:\n%s\nstderr:\n%s", got, tt.wantCode, stdout.String(), stderr.String())
			}
			if !strings.Contains(stdout.String(), "Survived") || !strings.Contains(stdout.String(), "Score:") {
				t.Errorf("the results were not written:\n%s", stdout.String())
			}
			if tt.wantStderr == "" && stderr.Len() != 0 || !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q, want %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}

func TestParseRunArgsTimeoutParallel(t *testing.T) {
	if o, err := parseRunArgs(nil); err != nil || o.timeout != 0 || o.parallel != 0 {
		t.Errorf("defaults = %+v, %v; want both 0 (decided automatically, as before)", o, err)
	}
	for _, tt := range []struct {
		args     []string
		timeout  time.Duration
		parallel int
	}{
		{[]string{"--timeout", "30s", "--parallel", "2"}, 30 * time.Second, 2},
		{[]string{"--timeout=1m30s", "-parallel=1", "./..."}, 90 * time.Second, 1},
		{[]string{"-timeout", "500ms"}, 500 * time.Millisecond, 0},
	} {
		if o, err := parseRunArgs(tt.args); err != nil || o.timeout != tt.timeout || o.parallel != tt.parallel {
			t.Errorf("parseRunArgs(%q) = %+v, %v; want timeout %v, parallel %d", tt.args, o, err, tt.timeout, tt.parallel)
		}
	}
	for _, args := range [][]string{{"--timeout"}, {"--timeout", "30"}, {"--timeout", "0s"}, {"--timeout", "-1s"}, {"--timeout", "abc"},
		{"--parallel"}, {"--parallel", "0"}, {"--parallel", "-2"}, {"--parallel", "1.5"}, {"--parallel", "x"}} {
		if _, err := parseRunArgs(args); err == nil {
			t.Errorf("parseRunArgs(%q) succeeded, want an error", args)
		}
	}
}

// TestRunTimeoutFlag checks that --timeout and --no-infection reach the run. With a limit of 1ns,
// the timeout expires before the test binary is launched, so every mutant that is run becomes
// Timeout. When tests are selected by infection, TestIsAdult (30 and 5) does not infect >= → >, so
// that mutant is Survived if the test counts as slow, and Timeout if the test is fast enough to be
// run anyway.
func TestRunTimeoutFlag(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":    "module example.com/to\n\ngo 1.22\n",
		"a.go":      "package to\n\nfunc IsAdult(age int) bool { return age >= 18 }\n",
		"a_test.go": "package to\n\nimport \"testing\"\n\nfunc TestIsAdult(t *testing.T) {\n\tif !IsAdult(30) || IsAdult(5) {\n\t\tt.Fatal(\"IsAdult\")\n\t}\n}\n",
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	var stdout, stderr bytes.Buffer
	if got := run([]string{"run", "--mutators", "ROR", "--timeout", "1ns", "--parallel", "1", "--no-cache"}, &stdout, &stderr, runner.Run); got != 0 {
		t.Fatalf("exit code = %d\nstderr:\n%s", got, stderr.String())
	}
	// No test infects >= → > while recording. If the measured time is shorter than fastTestLimit,
	// the test is not left out, so it is run and the short limit makes the mutant Timeout; if the
	// machine is busy and the time is longer, the test is not run and the mutant becomes Survived
	// (with the mark). Which one happens depends on the speed of the machine, so both are accepted.
	// The other 4 are Timeout.
	if out := stdout.String(); !strings.Contains(out, "Survived 0, Timeout 5,") && !strings.Contains(out, "Survived 1, Timeout 4,") {
		t.Errorf("want 4 or 5 Timeout (no test infects >= → >, but it is run if the test is fast):\n%s", out)
	}
	stdout.Reset()
	if got := run([]string{"run", "--mutators", "ROR", "--timeout", "1ns", "--parallel", "1", "--no-infection"}, &stdout, &stderr, runner.Run); got != 0 {
		t.Fatalf("--no-infection: exit code = %d\nstderr:\n%s", got, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Timeout 5,") {
		t.Errorf("--no-infection: want all 5 to be Timeout:\n%s", stdout.String())
	}
}

// TestRunConfig checks that the run subcommand passes its flags to runner.Config and keeps the
// previous results in .gomutator/ in the current directory. It does not do a real run.
func TestRunConfig(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	var got runner.Config
	fake := func(_ context.Context, cfg runner.Config) (*runner.Report, error) {
		got = cfg
		return &runner.Report{}, nil
	}
	var stdout, stderr bytes.Buffer
	args := []string{"run", "--no-cache", "--cross-package", "--since", "main", "--only", "k1,k2", "--mutators", "ror", "--timeout", "30s", "--parallel", "3", "./a", "./b"}
	if code := run(args, &stdout, &stderr, fake); code != 0 {
		t.Fatalf("exit code = %d\nstderr:\n%s", code, stderr.String())
	}
	if got.Dir != dir || got.CacheDir != filepath.Join(dir, ".gomutator") || !got.NoReuse || !got.CrossPackage || got.Since != "main" || strings.Join(got.Only, ",") != "k1,k2" ||
		strings.Join(got.Mutators, ",") != "ROR" || got.Timeout != 30*time.Second || got.Parallel != 3 ||
		strings.Join(got.Patterns, " ") != "./a ./b" || got.ToolVersion != version {
		t.Errorf("Config = %+v", got)
	}
	if got.CrossUncovered {
		t.Errorf("--cross-package: got fast mode, want full mode (the default): %+v", got)
	}
	if code := run([]string{"run", "--cross-package=uncovered"}, &stdout, &stderr, fake); code != 0 || !got.CrossPackage || !got.CrossUncovered {
		t.Errorf("--cross-package=uncovered: exit code %d, Config = %+v", code, got)
	}
	if code := run([]string{"run", "--no-infection"}, &stdout, &stderr, fake); code != 0 || !got.NoInfection {
		t.Errorf("--no-infection: exit code %d, Config = %+v", code, got)
	}
	if code := run([]string{"run", "--isolate-tests"}, &stdout, &stderr, fake); code != 0 || !got.IsolateTests {
		t.Errorf("--isolate-tests: exit code %d, Config = %+v", code, got)
	}
	if code := run([]string{"run", "--isolate-tests", "--no-isolate-tests"}, &stdout, &stderr, fake); code != 0 || got.IsolateTests {
		t.Errorf("--isolate-tests --no-isolate-tests: exit code %d, Config = %+v", code, got)
	}
	if code := run([]string{"run"}, &stdout, &stderr, fake); code != 0 || got.Parallel != 0 || got.Timeout != 0 || got.NoReuse || got.CrossPackage || got.NoInfection || got.IsolateTests || got.Only != nil {
		t.Errorf("no flags: exit code %d, Config = %+v; want Parallel and Timeout 0 (decided by runner)", code, got)
	}
}

func TestParseRunArgsCacheDir(t *testing.T) {
	for _, args := range [][]string{{"--cache-dir", "../c", "./..."}, {"--cache-dir=../c", "./..."}, {"./...", "-cache-dir", "../c"}} {
		o, err := parseRunArgs(args)
		if err != nil || o.cacheDir != "../c" || !slices.Equal(o.patterns, []string{"./..."}) {
			t.Errorf("parseRunArgs(%q) = %+v, %v", args, o, err)
		}
	}
	for _, args := range [][]string{{"--cache-dir"}, {"--cache-dir="}, {"--cache-dir", ""}, {"--cache-dir", "--no-cache"}} {
		if _, err := parseRunArgs(args); err == nil || !strings.Contains(err.Error(), "--cache-dir") {
			t.Errorf("parseRunArgs(%q): err = %v, want an error about --cache-dir", args, err)
		}
	}
}

// TestRunCacheDir checks which directory is passed to runner.Config: --cache-dir, or else
// GOMUTATOR_CACHE_DIR, or else .gomutator. Except by a dry run, it is created before the run, and has only a
// .gitignore after one that saves nothing.
func TestRunCacheDir(t *testing.T) {
	abs, absEnv := filepath.Join(t.TempDir(), "abs"), filepath.Join(t.TempDir(), "abs")
	for _, tt := range []struct {
		name string
		env  string
		args []string
		want string // relative to the current directory unless absolute
	}{
		{name: "default", want: ".gomutator"},
		{name: "flag", args: []string{"--cache-dir", "a/b"}, want: "a/b"},
		{name: "environment variable", env: "e", want: "e"},
		{name: "flag over environment variable", env: "e", args: []string{"--cache-dir=f"}, want: "f"},
		{name: "relative path is cleaned", env: "./x/../e/", want: "e"},
		{name: "outside the current directory", args: []string{"--cache-dir", "../shared"}, want: "../shared"},
		{name: "absolute", args: []string{"--cache-dir", abs}, want: abs},
		{name: "absolute environment variable", env: absEnv, want: absEnv},
		{name: "--no-cache still saves there", args: []string{"--no-cache", "--cache-dir", "f"}, want: "f"},
	} {
		for _, dryRun := range []bool{true, false} { // the dry run first, before the directory exists
			t.Run(fmt.Sprintf("%s/dry run %v", tt.name, dryRun), func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "module")
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				t.Chdir(dir)
				t.Setenv(cache.EnvDir, tt.env)
				want := tt.want
				if !filepath.IsAbs(want) {
					want = filepath.Join(dir, want)
				}
				called := false
				expectFiles := func(when string, files ...string) {
					t.Helper()
					var got []string
					entries, err := os.ReadDir(want)
					for _, e := range entries {
						got = append(got, e.Name())
					}
					if (err == nil) != !dryRun || !dryRun && !slices.Equal(got, files) {
						t.Errorf("%s: the directory has %q, %v; want %q", when, got, err, files)
					}
				}
				fake := func(_ context.Context, cfg runner.Config) (*runner.Report, error) {
					called = true
					if cfg.CacheDir != want || cfg.NoReuse != slices.Contains(tt.args, "--no-cache") {
						t.Errorf("CacheDir = %q, NoReuse = %v; want %q", cfg.CacheDir, cfg.NoReuse, want)
					}
					expectFiles("before the run", ".gitignore", fmt.Sprintf("v%d", cache.FormatVersion))
					return &runner.Report{DryRun: cfg.DryRun}, nil
				}
				args := append([]string{"run", "--no-progress"}, tt.args...)
				if dryRun {
					args = append(args, "--dry-run")
				}
				var stdout, stderr bytes.Buffer
				if code := run(args, &stdout, &stderr, fake); code != exitOK || !called || stderr.Len() != 0 {
					t.Errorf("exit code = %d, called = %v\nstderr:\n%s", code, called, stderr.String())
				}
				expectFiles("after the run", ".gitignore")
			})
		}
	}
}

// TestRunCacheDirUnusable checks that a chosen directory that cannot be used is reported before the
// run, and that a dry run does not look at it.
func TestRunCacheDirUnusable(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("file", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"file", filepath.Join("file", "sub")} {
		for _, source := range []string{"--cache-dir", cache.EnvDir} {
			t.Run(source+" "+path, func(t *testing.T) {
				args := []string{"run", "--no-progress"}
				if source == cache.EnvDir {
					t.Setenv(cache.EnvDir, path)
				} else {
					args = append(args, source, path)
				}
				var stdout, stderr bytes.Buffer
				if code := run(args, &stdout, &stderr, noRun(t)); code != exitError {
					t.Errorf("exit code = %d, want %d", code, exitError)
				}
				if want := fmt.Sprintf("gomutator: %s: cannot use %q as the cache directory: ", source, path); !strings.HasPrefix(stderr.String(), want) || stdout.Len() != 0 {
					t.Errorf("stdout = %q, stderr = %q; want stderr to start with %q", stdout.String(), stderr.String(), want)
				}
				stderr.Reset()
				fake := func(_ context.Context, cfg runner.Config) (*runner.Report, error) {
					return &runner.Report{DryRun: cfg.DryRun}, nil
				}
				if code := run(append(args, "--dry-run"), &stdout, &stderr, fake); code != exitOK || stderr.Len() != 0 {
					t.Errorf("--dry-run: exit code = %d, stderr = %q", code, stderr.String())
				}
			})
		}
	}
	if b, err := os.ReadFile("file"); err != nil || string(b) != "x" {
		t.Errorf("file = %q, %v; want it unchanged", b, err)
	}
}

// TestRunCacheDirShared checks with real runs that two copies of a module share their results through
// the directory given by GOMUTATOR_CACHE_DIR or --cache-dir, and that neither gets a .gomutator/.
func TestRunCacheDirShared(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	shared := filepath.Join(t.TempDir(), "shared")
	checkout := func(args ...string) string {
		t.Helper()
		dir := t.TempDir()
		for name, src := range map[string]string{
			"go.mod":    "module example.com/shared\n\ngo 1.22\n",
			"a.go":      "package shared\n\nfunc IsAdult(age int) bool { return age >= 18 }\n",
			"a_test.go": "package shared\n\nimport \"testing\"\n\nfunc TestIsAdult(t *testing.T) {\n\tif !IsAdult(30) || IsAdult(5) {\n\t\tt.Fatal(\"IsAdult\")\n\t}\n}\n",
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		t.Chdir(dir)
		var stdout, stderr bytes.Buffer
		if code := run(append([]string{"run", "--mutators", "ROR", "--no-progress"}, args...), &stdout, &stderr, runner.Run); code != exitOK {
			t.Fatalf("%q: exit code = %d\nstderr:\n%s", args, code, stderr.String())
		}
		if _, err := os.Stat(filepath.Join(dir, ".gomutator")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%q: .gomutator: err = %v, want it not to exist", args, err)
		}
		return stdout.String()
	}
	t.Setenv(cache.EnvDir, shared)
	if out := checkout(); strings.Contains(out, "[reused]") {
		t.Errorf("first checkout: reused results from nowhere:\n%s", out)
	}
	if segs, err := filepath.Glob(filepath.Join(shared, "*", "*", "*", "*.seg")); err != nil || len(segs) == 0 {
		t.Errorf("no results in the shared directory: %q, %v", segs, err)
	}
	t.Setenv(cache.EnvDir, "")
	if out := checkout("--cache-dir", shared); strings.Count(out, "[reused]") != 5 {
		t.Errorf("second checkout: want all 5 results reused:\n%s", out)
	}
}

// TestRunCacheSaveFails checks with a real run that results that cannot be saved in the default directory,
// which is not checked before the run, are reported like any others, with a warning. The exit code is that
// of the gates.
func TestRunCacheSaveFails(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	dir := t.TempDir()
	for name, src := range map[string]string{
		".gomutator": "a file, so no directory can be created\n",
		"go.mod":     "module example.com/nosave\n\ngo 1.22\n",
		"a.go":       "package nosave\n\nfunc IsAdult(age int) bool { return age >= 18 }\n",
		"a_test.go":  "package nosave\n\nimport \"testing\"\n\nfunc TestIsAdult(t *testing.T) {\n\tif !IsAdult(18) || IsAdult(17) {\n\t\tt.Fatal(\"IsAdult\")\n\t}\n}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	t.Setenv(cache.EnvDir, "")
	for minScore, want := range map[string]int{"0": exitOK, "100": exitGate} {
		var stdout, stderr bytes.Buffer
		if code := run([]string{"run", "--mutators", "ROR", "--no-progress", "--min-score", minScore}, &stdout, &stderr, runner.Run); code != want {
			t.Errorf("--min-score %s: exit code = %d, want %d", minScore, code, want)
		}
		if n := strings.Count(stderr.String(), "warning: could not save results to the cache in "); n != 1 || !strings.Contains(stdout.String(), "Killed") {
			t.Errorf("--min-score %s: %d warnings about the cache, want 1 and the results\nstdout:\n%s\nstderr:\n%s", minScore, n, stdout.String(), stderr.String())
		}
	}
}

// TestRunDryRunFlag checks that --dry-run is passed to runner.Config and that it cannot be used
// with --format github.
func TestRunDryRunFlag(t *testing.T) {
	t.Chdir(t.TempDir())
	var got runner.Config
	fake := func(_ context.Context, cfg runner.Config) (*runner.Report, error) {
		got = cfg
		return &runner.Report{DryRun: cfg.DryRun}, nil
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"run", "--dry-run", "./..."}, &stdout, &stderr, fake); code != 0 || !got.DryRun {
		t.Fatalf("--dry-run: exit code %d, Config = %+v\nstderr:\n%s", code, got, stderr.String())
	}
	if !strings.Contains(stdout.String(), "dry-run: mutants to evaluate: 0 (") {
		t.Errorf("stdout = %q", stdout.String())
	}
	if code := run([]string{"run", "./..."}, &stdout, &stderr, fake); code != 0 || got.DryRun {
		t.Errorf("no flags: exit code %d, DryRun %v; want 0 and false", code, got.DryRun)
	}
	for _, args := range [][]string{{"--dry-run=1"}, {"--dry-run", "--format", "github"}, {"--format=github", "--dry-run"}} {
		if _, err := parseRunArgs(args); err == nil {
			t.Errorf("parseRunArgs(%q) succeeded, want an error", args)
		}
	}
	for _, format := range []string{"json", "agent"} {
		if o, err := parseRunArgs([]string{"--dry-run", "--format", format}); err != nil || !o.dryRun || o.format != format {
			t.Errorf("--dry-run --format %s = %+v, %v", format, o, err)
		}
	}
}

// TestRunSilenceFlags checks that --exclude-files and --skip-calls are parsed and passed to
// runner.Config. Both can be repeated and take comma-separated values. Omitting --skip-calls gives
// the default list, and none gives an empty one.
func TestRunSilenceFlags(t *testing.T) {
	t.Chdir(t.TempDir())
	var got runner.Config
	fake := func(_ context.Context, cfg runner.Config) (*runner.Report, error) {
		got = cfg
		skipped := runner.MutantResult{
			Mutant: instrument.Mutant{Pos: token.Position{Filename: filepath.Join(cfg.Dir, "a.go"), Line: 3, Column: 2},
				Mutator: "STMT", Original: "statement", Replacement: "deleted"},
			Status: runner.Ignored, SkippedCall: "log.Println",
		}
		return &runner.Report{Results: []runner.MutantResult{skipped}}, nil
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"run", "./..."}, &stdout, &stderr, fake); code != 0 {
		t.Fatalf("no flags: exit code %d\nstderr:\n%s", code, stderr.String())
	}
	if got.ExcludeFiles != nil || !slices.Equal(got.SkipCalls, mutators.DefaultSkipCalls) {
		t.Errorf("no flags: ExcludeFiles %q, SkipCalls %q; want nil and the default", got.ExcludeFiles, got.SkipCalls)
	}
	for _, want := range []string{"Ignored      a.go:3:2 STMT statement → deleted (--skip-calls: log.Println)\n",
		"Ignored by --skip-calls: 1 (statements that only make a call such as logging, not evaluated by STMT;"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("stdout does not contain %q:\n%s", want, stdout.String())
		}
	}
	args := []string{"run", "--exclude-files", "*_gen.go, internal/legacy/", "--exclude-files=mock_*.go",
		"--skip-calls", "default, example.com/obs.Inc", "--skip-calls= example.com/obs.Dec ", "./..."}
	if code := run(args, &stdout, &stderr, fake); code != 0 {
		t.Fatalf("%q: exit code %d\nstderr:\n%s", args, code, stderr.String())
	}
	if want := []string{"*_gen.go", "internal/legacy/", "mock_*.go"}; !slices.Equal(got.ExcludeFiles, want) {
		t.Errorf("ExcludeFiles = %q, want %q", got.ExcludeFiles, want)
	}
	// --skip-calls also trims the spaces after commas (--exclude-files and --mutators already did).
	if want := append(slices.Clone(mutators.DefaultSkipCalls), "example.com/obs.Inc", "example.com/obs.Dec"); !slices.Equal(got.SkipCalls, want) {
		t.Errorf("SkipCalls = %q, want %q", got.SkipCalls, want)
	}
	if code := run([]string{"run", "--skip-calls", "none", "./..."}, &stdout, &stderr, fake); code != 0 || got.SkipCalls == nil || len(got.SkipCalls) != 0 {
		t.Errorf("--skip-calls none: exit code %d, SkipCalls %q; want empty", code, got.SkipCalls)
	}
	for _, args := range [][]string{{"--exclude-files"}, {"--exclude-files="}, {"--skip-calls"}, {"--skip-calls", "none,fmt.Print*"},
		{"--skip-calls", "fmt.Print["}, {"--skip-calls", "fmt.Print*,"}, {"--skip-calls", "fmt.Print*, "}} {
		if _, err := parseRunArgs(args); err == nil {
			t.Errorf("parseRunArgs(%q) succeeded, want an error", args)
		}
	}
}

// TestParseRunArgsLimits checks the values of --time-budget and --mutants-per-line.
func TestParseRunArgsLimits(t *testing.T) {
	for _, tt := range []struct {
		args    []string
		budget  time.Duration
		perLine int
	}{
		{nil, 0, 0},
		{[]string{"--time-budget", "5m", "--mutants-per-line", "2"}, 5 * time.Minute, 2},
		{[]string{"--time-budget=1m30s", "--mutants-per-line=1"}, 90 * time.Second, 1},
		{[]string{"--time-budget", "0", "--mutants-per-line", "0"}, 0, 0},
	} {
		if o, err := parseRunArgs(tt.args); err != nil || o.budget != tt.budget || o.perLine != tt.perLine {
			t.Errorf("%q: %s and %d, %v; want %s and %d", tt.args, o.budget, o.perLine, err, tt.budget, tt.perLine)
		}
	}
	for flag, tt := range map[string]struct {
		values []string
		want   string
	}{
		"--time-budget":      {[]string{"-1s", "-5m", "30", "soon", "--since"}, "--time-budget must be a duration with a unit, such as 30s or 5m, or 0 for no limit: "},
		"--mutants-per-line": {[]string{"-1", "1.5", "two", "--since"}, "--mutants-per-line must be an integer of 1 or more, or 0 for no limit: "},
	} {
		for _, v := range tt.values {
			for _, args := range [][]string{{"run", flag, v}, {"run", flag + "=" + v}} {
				var stdout, stderr bytes.Buffer
				if code := run(args, &stdout, &stderr, noRun(t)); code != exitError || stderr.String() != fmt.Sprintf("%s%q\n", tt.want, v) {
					t.Errorf("%q: exit code %d, stderr %q; want %q", args, code, stderr.String(), tt.want)
				}
			}
		}
		for args, want := range map[string]string{flag: flag + " requires a value", flag + "=": "invalid value for " + flag} {
			if _, err := parseRunArgs([]string{args}); err == nil || !strings.HasPrefix(err.Error(), want) {
				t.Errorf("%s: err = %v, want %q", args, err, want)
			}
		}
	}
}

// TestIncludeTestChanges checks that --include-test-changes reaches the runner, and that it is an error
// without --since, with --dry-run, and with a value.
func TestIncludeTestChanges(t *testing.T) {
	t.Chdir(t.TempDir())
	var got runner.Config
	fake := func(_ context.Context, cfg runner.Config) (*runner.Report, error) {
		got = cfg
		return &runner.Report{}, nil
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"run", "--include-test-changes", "--since", "main"}, &stdout, &stderr, fake); code != exitOK || !got.IncludeTestChanges || got.Since != "main" {
		t.Errorf("exit code %d, Config = %+v, stderr %q", code, got, stderr.String())
	}
	if code := run([]string{"run", "--since", "main"}, &stdout, &stderr, fake); code != exitOK || got.IncludeTestChanges {
		t.Errorf("without the flag: exit code %d, Config = %+v", code, got)
	}
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"--include-test-changes"}, "--include-test-changes requires --since"},
		{[]string{"--include-test-changes", "--dry-run"}, "--include-test-changes requires --since"},
		{[]string{"--since", "main", "--dry-run", "--include-test-changes"}, "--include-test-changes cannot be used with --dry-run"},
		{[]string{"--since", "main", "--include-test-changes=true"}, "--include-test-changes takes no value"},
	} {
		stderr.Reset()
		if code := run(append([]string{"run"}, tt.args...), &stdout, &stderr, noRun(t)); code != exitError || !strings.HasPrefix(stderr.String(), tt.want) {
			t.Errorf("%q: exit code %d, stderr %q; want %q", tt.args, code, stderr.String(), tt.want)
		}
	}
}

// TestRunLimits checks with real runs that the flags reach the runner, that a run whose time is up at once
// succeeds with a warning on stderr whatever the gates, and what a dry run lists.
func TestRunLimits(t *testing.T) {
	t.Chdir(t.TempDir())
	for name, src := range map[string]string{
		"go.mod":    "module example.com/lim\n\ngo 1.22\n",
		"a.go":      "package lim\n\nfunc F(n int) bool { return n > 1 }\n",
		"a_test.go": "package lim\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) { F(1) }\n",
	} {
		if err := os.WriteFile(name, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	args := []string{"run", "--no-progress", "--cache-dir", "cache", "--mutants-per-line", "2"}
	if code := run(append(args, "--time-budget", "1ns", "--fail-on-survived", "--min-score", "100"), &stdout, &stderr, runner.Run); code != exitOK {
		t.Fatalf("exit code %d, want 0\nstderr:\n%s", code, stderr.String())
	}
	if want := "warning: the time budget of 1ns (--time-budget) was reached, so 2 of 2 mutants were not evaluated."; !strings.HasPrefix(stderr.String(), want) || strings.Count(stderr.String(), "\n") != 1 {
		t.Errorf("stderr = %q, want only %q", stderr.String(), want)
	}
	if want := "Score: 0.0% of 0 (excluding CompileError and Pending)"; !strings.Contains(stdout.String(), want) {
		t.Errorf("stdout does not contain %q:\n%s", want, stdout.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := run(append(args, "--dry-run"), &stdout, &stderr, runner.Run); code != exitOK || !strings.Contains(stdout.String(), "mutants to evaluate: 2 (ROR 2,") ||
		!strings.Contains(stdout.String(), "Left out by --mutants-per-line 2: 4 (") {
		t.Errorf("dry run: exit code %d\n%s%s", code, stdout.String(), stderr.String())
	}
}

// TestRunSurvivorsOnly checks which mutants are listed with --survivors-only, that the counts and the gates do not
// depend on it, and with which flags it is an error in any order.
func TestRunSurvivorsOnly(t *testing.T) {
	t.Chdir(t.TempDir())
	fake := func(context.Context, runner.Config) (*runner.Report, error) {
		return reportOf(map[runner.Status]int{runner.Killed: 3, runner.Survived: 2, runner.NoCoverage: 1}), nil
	}
	for _, tt := range []struct {
		args []string
		want int // mutants listed
	}{
		{nil, 6},
		{[]string{"--survivors-only"}, 3},
		{[]string{"--format", "text", "--survivors-only"}, 3},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(append([]string{"run", "--no-progress", "--fail-on-survived"}, tt.args...), &stdout, &stderr, fake); code != exitGate {
			t.Errorf("%q: exit code %d, want %d\nstderr:\n%s", tt.args, code, exitGate, stderr.String())
		}
		if out := stdout.String(); strings.Count(out, " → ") != tt.want || !strings.Contains(out, "Mutants: 6 (Killed 3, Survived 2, Timeout 0, NoCoverage 1, ") {
			t.Errorf("%q: want %d mutants and the counts of all:\n%s", tt.args, tt.want, out)
		}
	}
	for _, format := range []string{"json", "github", "agent"} {
		for _, args := range [][]string{{"--survivors-only", "--format", format}, {"--format=" + format, "--survivors-only"}} {
			if _, err := parseRunArgs(args); err == nil || !strings.HasPrefix(err.Error(), "--survivors-only cannot be used with --format "+format) {
				t.Errorf("%q: err = %v", args, err)
			}
		}
	}
	if _, err := parseRunArgs([]string{"--survivors-only", "--dry-run"}); err == nil || !strings.HasPrefix(err.Error(), "--survivors-only cannot be used with --dry-run") {
		t.Errorf("--dry-run: err = %v", err)
	}
	if _, err := parseRunArgs([]string{"--survivors-only=1"}); err == nil || err.Error() != "--survivors-only takes no value: --survivors-only=1" {
		t.Errorf("with a value: err = %v", err)
	}
}

// TestParseRunArgsGaps checks the values of --gap-kind and --max-gaps, and that they are errors without
// --format agent and with --dry-run, in any order.
func TestParseRunArgsGaps(t *testing.T) {
	for _, tt := range []struct {
		args  string
		kinds []string
		max   int
	}{
		{"", nil, 0},
		{"--gap-kind equivalent --max-gaps 5", []string{"equivalent"}, 5},
		{"--gap-kind=not_reached,not_infected,not_detected,equivalent --max-gaps=1", []string{"not_reached", "not_infected", "not_detected", "equivalent"}, 1},
		{"--gap-kind equivalent --gap-kind not_reached", []string{"not_reached"}, 0},
	} {
		if o, err := parseRunArgs(append(strings.Fields(tt.args), "--format", "agent")); err != nil || !slices.Equal(o.gapKinds, tt.kinds) || o.maxGaps != tt.max {
			t.Errorf("%q: %q and %d, %v; want %q and %d", tt.args, o.gapKinds, o.maxGaps, err, tt.kinds, tt.max)
		}
	}
	if o, err := parseRunArgs([]string{"--format", "agent", "--gap-kind", "not_reached, equivalent"}); err != nil || !slices.Equal(o.gapKinds, []string{"not_reached", "equivalent"}) {
		t.Errorf("with a space: %q, %v", o.gapKinds, err)
	}
	const unknown = "--gap-kind: unknown kind of gap: %q (choose from not_detected, not_infected, not_reached, equivalent)"
	const notAnInteger = "--max-gaps must be an integer of 1 or more: %q"
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"--gap-kind", "survived"}, fmt.Sprintf(unknown, "survived")},
		{[]string{"--gap-kind", "Equivalent"}, fmt.Sprintf(unknown, "Equivalent")},
		{[]string{"--gap-kind", "not_reached,"}, fmt.Sprintf(unknown, "")},
		{[]string{"--gap-kind", ","}, fmt.Sprintf(unknown, "")},
		{[]string{"--gap-kind="}, `invalid value for --gap-kind: ""`},
		{[]string{"--gap-kind", "--max-gaps"}, `invalid value for --gap-kind: "--max-gaps"`},
		{[]string{"--max-gaps", "0"}, fmt.Sprintf(notAnInteger, "0")},
		{[]string{"--max-gaps", "-1"}, fmt.Sprintf(notAnInteger, "-1")},
		{[]string{"--max-gaps=1.5"}, fmt.Sprintf(notAnInteger, "1.5")},
		{[]string{"--max-gaps", "all"}, fmt.Sprintf(notAnInteger, "all")},
		{[]string{"--max-gaps="}, `invalid value for --max-gaps: ""`},
		{[]string{"--max-gap", "1"}, "unknown flag: --max-gap (did you mean --max-gaps?)"},
		{[]string{"--gap-kinds", "equivalent"}, "unknown flag: --gap-kinds (did you mean --gap-kind?)"},
	} {
		var stdout, stderr bytes.Buffer
		args := append([]string{"run", "--format", "agent"}, tt.args...)
		if code := run(args, &stdout, &stderr, noRun(t)); code != exitError || stdout.Len() != 0 || stderr.String() != tt.want+"\n" {
			t.Errorf("%q: exit code %d, stderr %q; want %q", args, code, stderr.String(), tt.want)
		}
	}
	for name, value := range map[string]string{"--gap-kind": "equivalent", "--max-gaps": "5"} {
		for _, tt := range [][2]string{
			{"", "--format text"},
			{"--format text", "--format text"},
			{"--format json", "--format json"},
			{"--format github", "--format github"},
			{"--dry-run", "--format text"},
			{"--format agent --dry-run", "--dry-run"},
		} {
			want := name + " cannot be used with " + tt[1]
			for _, args := range [][]string{append(strings.Fields(tt[0]), name, value), append([]string{name, value}, strings.Fields(tt[0])...)} {
				if _, err := parseRunArgs(args); err == nil || !strings.HasPrefix(err.Error(), want) {
					t.Errorf("%q: err = %v, want %q", args, err, want)
				}
			}
		}
	}
}

// TestRunGapFlags checks that --gap-kind and --max-gaps choose the gaps in the output, but have no effect on the
// quality gates.
func TestRunGapFlags(t *testing.T) {
	t.Chdir(t.TempDir())
	equivalentOnly := false
	fake := func(context.Context, runner.Config) (*runner.Report, error) {
		rep := reportOf(map[runner.Status]int{runner.Killed: 5, runner.Survived: 3, runner.NoCoverage: 2})
		if equivalentOnly {
			rep = reportOf(map[runner.Status]int{runner.Killed: 7, runner.Survived: 3})
		}
		n := 0
		for i := range rep.Results {
			r := &rep.Results[i]
			r.Pos = token.Position{Filename: "a.go", Line: i + 1, Column: 1} // no such file, so each is on its own
			if r.Status == runner.Survived {
				r.Equivalent = equivalentOnly || n == 0
				n++
			}
		}
		return rep, nil
	}
	gates := []string{"run", "--no-progress", "--format", "agent", "--fail-on-survived", "--min-score", "80"}
	for _, tt := range []struct {
		equivalentOnly           bool
		args                     string
		equivalent, shown, total int
	}{
		{false, "", 1, 4, 4},
		{false, "--gap-kind equivalent", 1, 1, 1},
		{false, "--gap-kind not_infected", 1, 0, 0},
		{false, "--max-gaps 1", 1, 1, 4},
		{false, "--max-gaps 3 --gap-kind not_detected,equivalent", 1, 3, 3},
		{true, "", 3, 0, 0},
		{true, "--gap-kind equivalent --max-gaps 2", 3, 2, 3},
	} {
		equivalentOnly = tt.equivalentOnly
		var stdout, stderr bytes.Buffer
		if code := run(append(slices.Clone(gates), strings.Fields(tt.args)...), &stdout, &stderr, fake); code != exitGate {
			t.Errorf("%q: exit code %d, want %d", tt.args, code, exitGate)
		}
		score, undetected := "score 50.0% (mutants: 10, detected: 5) is below --min-score 80", "undetected mutants: 5 (Survived 3, NoCoverage 2)"
		if tt.equivalentOnly {
			score, undetected = "score 70.0% (mutants: 10, detected: 7) is below --min-score 80", "undetected mutants: 3 (Survived 3, NoCoverage 0)"
		}
		if !strings.Contains(stderr.String(), score) || !strings.Contains(stderr.String(), undetected) {
			t.Errorf("%q: stderr = %q, want %q and %q", tt.args, stderr.String(), score, undetected)
		}
		var got agentJSON
		if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
			t.Fatalf("invalid JSON: %v\n%s", err, stdout.String())
		}
		if s := got.Summary; s.Total != 10 || s.Equivalent != tt.equivalent || s.GapsShown != tt.shown || s.GapsTotal != tt.total || len(got.Gaps) != tt.shown {
			t.Errorf("%q: %d gaps, summary = %+v; want %d of %d", tt.args, len(got.Gaps), s, tt.shown, tt.total)
		}
	}
}
