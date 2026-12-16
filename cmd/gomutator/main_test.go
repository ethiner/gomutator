package main

import (
	"bytes"
	"context"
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

	"github.com/ethiner/gomutator/internal/instrument"
	"github.com/ethiner/gomutator/internal/mutators"
	"github.com/ethiner/gomutator/internal/runner"
)

// noRun returns a mutationRunner that fails the test if it is called. It keeps the real runner.Run
// from running even when a mutation breaks argument parsing (so that nothing is written to
// .gomutator/ in the current directory and nothing heavy is run).
func noRun(t *testing.T) mutationRunner {
	return func(context.Context, runner.Config) (*runner.Report, error) {
		t.Error("ミューテーションテストを実行しようとしました")
		return nil, errors.New("実行しないはず")
	}
}

func TestRun(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{name: "引数なし", args: nil, wantCode: 1, wantStderr: "使い方"},
		{name: "version", args: []string{"version"}, wantCode: 0, wantStdout: version},
		{name: "help", args: []string{"help"}, wantCode: 0, wantStdout: "使い方"},
		{name: "help に並列の既定", args: []string{"help"}, wantCode: 0,
			wantStdout: fmt.Sprintf("CPU の数の半分で、%d まで。この機械では %d)", runner.MaxDefaultParallel, runner.DefaultParallel(runtime.NumCPU()))},
		{name: "help に注釈の書き方", args: []string{"help"}, wantCode: 0, wantStdout: "//gomutator:ignore <mutator,…|all> <理由>"},
		{name: "run に不明なフラグ", args: []string{"run", "-x"}, wantCode: 1, wantStderr: "不明なフラグです: -x"},
		{name: "不明なサブコマンド", args: []string{"nope"}, wantCode: 1, wantStderr: "不明なサブコマンドです: nope"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if got := run(tt.args, &stdout, &stderr, noRun(t)); got != tt.wantCode {
				t.Errorf("終了コード = %d, want %d", got, tt.wantCode)
			}
			if !strings.Contains(stdout.String(), tt.wantStdout) {
				t.Errorf("stdout = %q, %q を含むはず", stdout.String(), tt.wantStdout)
			}
			if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q, %q を含むはず", stderr.String(), tt.wantStderr)
			}
		})
	}
}

func TestPrintWarnings(t *testing.T) {
	var buf bytes.Buffer
	printWarnings(&buf, &runner.Report{Warnings: []string{"一つ目", "二つ目"}})
	if got, want := buf.String(), "警告: 一つ目\n警告: 二つ目\n"; got != want {
		t.Errorf("出力 = %q, want %q", got, want)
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
		t.Errorf("フラグなし = %+v, %v", o, err)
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
			t.Errorf("%q: %+v, %v; want 全部の範囲", args, o, err)
		}
	}
	if o, err := parseRunArgs([]string{"--cross-package=uncovered", "./..."}); err != nil || !o.cross || !o.uncovered || len(o.patterns) != 1 {
		t.Errorf("--cross-package=uncovered: %+v, %v; want 速い範囲", o, err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--cross-package", "all"}, "--cross-package=all"},
		{[]string{"--cross-package", "all", "./..."}, "--cross-package=all"},
		{[]string{"--cross-package", "uncovered"}, "--cross-package=uncovered"},
		{[]string{"--cross-package=uncovered", "--cross-package", "./..."}, "どちらか 1 つ"},
		{[]string{"--cross-package=all", "--cross-package=uncovered"}, "どちらか 1 つ"},
	} {
		if o, err := parseRunArgs(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: %+v, %v; want %q を含むエラー", tc.args, o, err, tc.want)
		}
	}
	if _, err := parseRunArgs([]string{"--cross-package=true"}); err == nil || err.Error() != "--cross-package の値は all か uncovered だけです(省略すると全部の範囲): --cross-package=true" {
		t.Errorf("--cross-package に all と uncovered でない値を付けたときのエラー = %v", err)
	}
	if o, err := parseRunArgs([]string{"--no-infection", "./..."}); err != nil || !o.noInf || len(o.patterns) != 1 {
		t.Errorf("--no-infection: %+v, %v", o, err)
	}
	if o, err := parseRunArgs([]string{"./..."}); err != nil || o.noInf {
		t.Errorf("フラグなしで感染で選ばない: %+v, %v", o, err)
	}
	if _, err := parseRunArgs([]string{"--no-infection=1"}); err == nil || err.Error() != "--no-infection は値を取りません: --no-infection=1" {
		t.Errorf("--no-infection に値を付けたときのエラー = %v", err)
	}
	if _, err := parseRunArgs([]string{"--nope"}); err == nil || err.Error() != "不明なフラグです: --nope" {
		t.Errorf("不明なフラグのエラー = %v", err)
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
			t.Errorf("parseRunArgs(%q) がエラーにならない", args)
		}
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
		t.Errorf("--mutators なし = %+v, %v; nil のはず", o, err)
	}
	for _, args := range [][]string{{"--mutators"}, {"--mutators="}, {"--mutators", "ROR,XYZ"}, {"--mutators", "ROR,"}} {
		if _, err := parseRunArgs(args); err == nil {
			t.Errorf("parseRunArgs(%q) がエラーにならない", args)
		}
	}
}

func TestParseRunArgsFormat(t *testing.T) {
	if o, err := parseRunArgs(nil); err != nil || o.format != "text" || o.output != "" {
		t.Errorf("既定 = %+v, %v; text と標準出力のはず", o, err)
	}
	for _, args := range [][]string{{"--format", "json", "--output", "r.json"}, {"--format=json", "-output=r.json"}} {
		if o, err := parseRunArgs(args); err != nil || o.format != "json" || o.output != "r.json" {
			t.Errorf("parseRunArgs(%q) = %+v, %v", args, o, err)
		}
	}
	for _, args := range [][]string{{"--format"}, {"--format", "xml"}, {"--format=JSON"}, {"--output"}, {"--output", "--format"}} {
		if _, err := parseRunArgs(args); err == nil {
			t.Errorf("parseRunArgs(%q) がエラーにならない", args)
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
		t.Errorf("標準出力 = %q、ファイル = %s", stdout.String(), b)
	}
	if err := writeReport(context.Background(), &stdout, t.TempDir(), runOptions{format: "text", output: filepath.Join(path, "x")}, rep); err == nil {
		t.Error("書けないパスでエラーになりません")
	}
}

func TestWriteReportGitHubLink(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git がありません")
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
		t.Errorf("出力に %q がありません:\n%s", want, stdout.String())
	}
}

func TestParseRunArgsMinScore(t *testing.T) {
	if o, err := parseRunArgs(nil); err != nil || o.minScore != 0 {
		t.Errorf("既定 = %+v, %v; 0 のはず", o, err)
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
			t.Errorf("parseRunArgs(%q) = %+v, %v; minScore %v のはず", tt.args, o, err, tt.want)
		}
	}
	for _, args := range [][]string{{"--min-score"}, {"--min-score="}, {"--min-score", "abc"}, {"--min-score", "NaN"},
		{"--min-score", "Inf"}, {"--min-score", "101"}, {"--min-score", "-1"}, {"--min-score", "80%"}} {
		if _, err := parseRunArgs(args); err == nil {
			t.Errorf("parseRunArgs(%q) がエラーにならない", args)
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
		{"ちょうど同じなら通る", map[runner.Status]int{runner.Killed: 4, runner.Survived: 1}, 80, ""},
		{"割り算の誤差で下回らない", map[runner.Status]int{runner.Killed: 29, runner.Survived: 71}, 29, ""},
		{"少しでも下回れば失敗", map[runner.Status]int{runner.Killed: 4, runner.Survived: 1}, 80.1,
			"スコア 80.0%(5 個のうち検出 4 個)が --min-score 80.1 を下回りました"},
		{"Timeout は検出、NoCoverage は未検出", map[runner.Status]int{runner.Timeout: 1, runner.NoCoverage: 3}, 50,
			"スコア 25.0%(4 個のうち検出 1 個)が --min-score 50 を下回りました"},
		{"CompileError は数えない", map[runner.Status]int{runner.Killed: 1, runner.CompileError: 9}, 100, ""},
		{"フラグなしはすべて Survived でも通る", map[runner.Status]int{runner.Survived: 3}, 0, ""},
		{"判定するミュータントがなければ比べない", map[runner.Status]int{runner.CompileError: 2}, 100, ""},
		{"ミュータントがなければ比べない", nil, 100, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := belowMinScore(reportOf(tt.counts), tt.minScore); got != tt.want {
				t.Errorf("belowMinScore = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRunMinScore checks that the run subcommand returns exit code 1 only when the score is below
// --min-score, and that the results are written even then. The tests do not try the boundary of
// IsAdult (18), so >= → > becomes Survived.
func TestRunMinScore(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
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
		{name: "フラグなし", flags: nil, wantCode: 0},
		{name: "下回る", flags: []string{"--min-score", "100"}, wantCode: 1, wantStderr: "を下回りました"},
		{name: "上回る", flags: []string{"--min-score", "1"}, wantCode: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			// Progress is printed to stderr once a run takes longer than a second, which depends on
			// the speed of the machine, so turn it off.
			args := append([]string{"run", "--mutators", "ROR", "--no-progress"}, tt.flags...)
			if got := run(args, &stdout, &stderr, runner.Run); got != tt.wantCode {
				t.Errorf("終了コード = %d, want %d\nstdout:\n%s\nstderr:\n%s", got, tt.wantCode, stdout.String(), stderr.String())
			}
			if !strings.Contains(stdout.String(), "Survived") || !strings.Contains(stdout.String(), "スコア") {
				t.Errorf("結果が書き出されていません:\n%s", stdout.String())
			}
			if tt.wantStderr == "" && stderr.Len() != 0 || !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q, want %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}

func TestParseRunArgsTimeoutParallel(t *testing.T) {
	if o, err := parseRunArgs(nil); err != nil || o.timeout != 0 || o.parallel != 0 {
		t.Errorf("既定 = %+v, %v; どちらも 0(今までどおり自動で決める)のはず", o, err)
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
			t.Errorf("parseRunArgs(%q) = %+v, %v; timeout %v、parallel %d のはず", tt.args, o, err, tt.timeout, tt.parallel)
		}
	}
	for _, args := range [][]string{{"--timeout"}, {"--timeout", "30"}, {"--timeout", "0s"}, {"--timeout", "-1s"}, {"--timeout", "abc"},
		{"--parallel"}, {"--parallel", "0"}, {"--parallel", "-2"}, {"--parallel", "1.5"}, {"--parallel", "x"}} {
		if _, err := parseRunArgs(args); err == nil {
			t.Errorf("parseRunArgs(%q) がエラーにならない", args)
		}
	}
}

// TestRunTimeoutFlag checks that --timeout and --no-infection reach the run. With a limit of 1ns,
// the timeout expires before the test binary is launched, so every mutant that is run becomes
// Timeout. When tests are selected by infection, >= → > is not run and becomes Survived, because
// TestIsAdult (30 and 5) does not change its value.
func TestRunTimeoutFlag(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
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
		t.Fatalf("終了コード = %d\nstderr:\n%s", got, stderr.String())
	}
	// No test infects >= → > while recording. If the measured time is shorter than fastTestLimit,
	// the test is not left out, so it is run and the short limit makes the mutant Timeout; if the
	// machine is busy and the time is longer, the test is not run and the mutant becomes Survived
	// (with the mark). Which one happens depends on the speed of the machine, so both are accepted.
	// The other 4 are Timeout.
	if out := stdout.String(); !strings.Contains(out, "Survived 0、Timeout 5、") && !strings.Contains(out, "Survived 1、Timeout 4、") {
		t.Errorf("4 個か 5 個が Timeout になるはず(感染しない >= → > は、速いテストなら実行する):\n%s", out)
	}
	stdout.Reset()
	if got := run([]string{"run", "--mutators", "ROR", "--timeout", "1ns", "--parallel", "1", "--no-infection"}, &stdout, &stderr, runner.Run); got != 0 {
		t.Fatalf("--no-infection: 終了コード = %d\nstderr:\n%s", got, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Timeout 5、") {
		t.Errorf("--no-infection: 5 個とも Timeout になるはず:\n%s", stdout.String())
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
	args := []string{"run", "--no-cache", "--cross-package", "--since", "main", "--mutators", "ror", "--timeout", "30s", "--parallel", "3", "./a", "./b"}
	if code := run(args, &stdout, &stderr, fake); code != 0 {
		t.Fatalf("終了コード = %d\nstderr:\n%s", code, stderr.String())
	}
	if got.Dir != dir || got.CacheDir != filepath.Join(dir, ".gomutator") || !got.NoReuse || !got.CrossPackage || got.Since != "main" ||
		strings.Join(got.Mutators, ",") != "ROR" || got.Timeout != 30*time.Second || got.Parallel != 3 ||
		strings.Join(got.Patterns, " ") != "./a ./b" || got.ToolVersion != version {
		t.Errorf("Config = %+v", got)
	}
	if got.CrossUncovered {
		t.Errorf("--cross-package: 速い範囲になった(既定は全部の範囲): %+v", got)
	}
	if code := run([]string{"run", "--cross-package=uncovered"}, &stdout, &stderr, fake); code != 0 || !got.CrossPackage || !got.CrossUncovered {
		t.Errorf("--cross-package=uncovered: 終了コード %d、Config = %+v", code, got)
	}
	if code := run([]string{"run", "--no-infection"}, &stdout, &stderr, fake); code != 0 || !got.NoInfection {
		t.Errorf("--no-infection: 終了コード %d、Config = %+v", code, got)
	}
	if code := run([]string{"run"}, &stdout, &stderr, fake); code != 0 || got.Parallel != 0 || got.Timeout != 0 || got.NoReuse || got.CrossPackage || got.NoInfection {
		t.Errorf("フラグなし: 終了コード %d、Config = %+v; Parallel と Timeout は 0(runner が決める)のはず", code, got)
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
		t.Fatalf("--dry-run: 終了コード %d、Config = %+v\nstderr:\n%s", code, got, stderr.String())
	}
	if !strings.Contains(stdout.String(), "dry-run: 判定するミュータント 0 個") {
		t.Errorf("stdout = %q", stdout.String())
	}
	if code := run([]string{"run", "./..."}, &stdout, &stderr, fake); code != 0 || got.DryRun {
		t.Errorf("フラグなし: 終了コード %d、DryRun %v; want 0 と false", code, got.DryRun)
	}
	for _, args := range [][]string{{"--dry-run=1"}, {"--dry-run", "--format", "github"}, {"--format=github", "--dry-run"}} {
		if _, err := parseRunArgs(args); err == nil {
			t.Errorf("parseRunArgs(%q) がエラーにならない", args)
		}
	}
	if o, err := parseRunArgs([]string{"--dry-run", "--format", "json"}); err != nil || !o.dryRun || o.format != "json" {
		t.Errorf("--dry-run --format json = %+v, %v", o, err)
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
				Mutator: "STMT", Original: "文", Replacement: "削除"},
			Status: runner.Ignored, SkippedCall: "log.Println",
		}
		return &runner.Report{Results: []runner.MutantResult{skipped}}, nil
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"run", "./..."}, &stdout, &stderr, fake); code != 0 {
		t.Fatalf("フラグなし: 終了コード %d\nstderr:\n%s", code, stderr.String())
	}
	if got.ExcludeFiles != nil || !slices.Equal(got.SkipCalls, mutators.DefaultSkipCalls) {
		t.Errorf("フラグなし: ExcludeFiles %q、SkipCalls %q; want nil と既定", got.ExcludeFiles, got.SkipCalls)
	}
	for _, want := range []string{"Ignored      a.go:3:2 STMT 文 → 削除 (--skip-calls: log.Println)\n",
		"Ignored のうち 1 個は、--skip-calls で STMT の判定から外したログなどの呼び出しの文です"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("stdout に %q がありません:\n%s", want, stdout.String())
		}
	}
	args := []string{"run", "--exclude-files", "*_gen.go, internal/legacy/", "--exclude-files=mock_*.go",
		"--skip-calls", "default, example.com/obs.Inc", "--skip-calls= example.com/obs.Dec ", "./..."}
	if code := run(args, &stdout, &stderr, fake); code != 0 {
		t.Fatalf("%q: 終了コード %d\nstderr:\n%s", args, code, stderr.String())
	}
	if want := []string{"*_gen.go", "internal/legacy/", "mock_*.go"}; !slices.Equal(got.ExcludeFiles, want) {
		t.Errorf("ExcludeFiles = %q, want %q", got.ExcludeFiles, want)
	}
	// --skip-calls also trims the spaces after commas (--exclude-files and --mutators already did).
	if want := append(slices.Clone(mutators.DefaultSkipCalls), "example.com/obs.Inc", "example.com/obs.Dec"); !slices.Equal(got.SkipCalls, want) {
		t.Errorf("SkipCalls = %q, want %q", got.SkipCalls, want)
	}
	if code := run([]string{"run", "--skip-calls", "none", "./..."}, &stdout, &stderr, fake); code != 0 || got.SkipCalls == nil || len(got.SkipCalls) != 0 {
		t.Errorf("--skip-calls none: 終了コード %d、SkipCalls %q; want 空", code, got.SkipCalls)
	}
	for _, args := range [][]string{{"--exclude-files"}, {"--exclude-files="}, {"--skip-calls"}, {"--skip-calls", "none,fmt.Print*"},
		{"--skip-calls", "fmt.Print["}, {"--skip-calls", "fmt.Print*,"}, {"--skip-calls", "fmt.Print*, "}} {
		if _, err := parseRunArgs(args); err == nil {
			t.Errorf("parseRunArgs(%q) がエラーにならない", args)
		}
	}
}
