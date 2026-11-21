package main

import (
	"bytes"
	"strings"
	"testing"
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
