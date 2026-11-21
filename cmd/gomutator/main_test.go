package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
