package main

import (
	"bytes"
	"go/token"
	"path/filepath"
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

func TestPrintReport(t *testing.T) {
	mk := func(line int, st runner.Status, tests []string, all bool) runner.MutantResult {
		return runner.MutantResult{
			Mutant: instrument.Mutant{
				Pos:     token.Position{Filename: filepath.Join("dir", "a.go"), Line: line, Column: 3},
				Mutator: "ROR", Original: "<", Replacement: "<=",
			},
			Status: st, Tests: tests, AllTests: all,
		}
	}
	rep := &runner.Report{
		Results: []runner.MutantResult{
			mk(1, runner.Killed, []string{"TestA"}, false),
			mk(2, runner.Survived, []string{"TestA", "TestB"}, false),
			mk(3, runner.Killed, []string{"TestA", "TestB"}, true),
			mk(4, runner.NoCoverage, nil, false),
		},
		Builds: 1, CoverBuilds: 1, TestRuns: 3,
	}
	rep.Results[1].Reused = true
	rep.Reused = 1
	ce := mk(5, runner.CompileError, nil, false)
	ce.Reason = "cannot use x"
	rep.Results = append(rep.Results, ce)
	var buf bytes.Buffer
	printReport(&buf, "dir", rep)
	out := buf.String()
	for _, want := range []string{
		"Killed       a.go:1:3 ROR < → <= (テスト 1 個)\n",
		"Survived     a.go:2:3 ROR < → <= (テスト 2 個) [前回の結果]\n",
		"Killed       a.go:3:3 ROR < → <= (全テスト)\n",
		"NoCoverage   a.go:4:3 ROR < → <=\n",
		"CompileError a.go:5:3 ROR < → <= (cannot use x)\n",
		// CompileError は分母に入れないので、2 / 4 = 50%。
		"ミュータント 5 個: Killed 2、Survived 1、Timeout 0、NoCoverage 1、CompileError 1、スコア 50.0%(CompileError を除く 4 個に対して)",
		"ミュータントの実行 3 回、前回の結果を使ったミュータント 1 個",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("出力に %q がありません:\n%s", want, out)
		}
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

func TestPrintReportSince(t *testing.T) {
	var buf bytes.Buffer
	printReport(&buf, "dir", &runner.Report{Since: "main", Total: 20})
	if got, want := buf.String(), "--since main: 全体 20 個のうち、変更と交差するミュータントはありません\n"; got != want {
		t.Errorf("出力 = %q, want %q", got, want)
	}
	buf.Reset()
	printReport(&buf, "dir", &runner.Report{Since: "main", Total: 20, Results: []runner.MutantResult{{Status: runner.Killed}}})
	if !strings.HasPrefix(buf.String(), "--since main: 全体 20 個のうち、変更と交差する 1 個を判定しました\n") {
		t.Errorf("出力 = %q", buf.String())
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
