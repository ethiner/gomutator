package main

import (
	"bytes"
	"context"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ethiner/gomutator/internal/instrument"
	"github.com/ethiner/gomutator/internal/runner"
)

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
		{name: "run に不明なフラグ", args: []string{"run", "-x"}, wantCode: 1, wantStderr: "不明なフラグです: -x"},
		{name: "不明なサブコマンド", args: []string{"nope"}, wantCode: 1, wantStderr: "不明なサブコマンドです: nope"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if got := run(tt.args, &stdout, &stderr); got != tt.wantCode {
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
	if o, err := parseRunArgs([]string{"./a", "./b"}); err != nil || o.noCache || len(o.patterns) != 2 {
		t.Errorf("フラグなし = %+v, %v", o, err)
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

// TestWriteReportOutput は、--output を付けると標準出力には何も書かず、ファイルに書くことを確かめます。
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

// TestWriteReportGitHubLink は、リポジトリへのリンク(Windows では junction)越しのディレクトリで
// 実行しても、github の file= がリポジトリのルートからの相対パスになることを確かめます。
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

	// ルートではなく sub で実行する。ルートからの位置(sub/)を付けない実装を通さないため。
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
