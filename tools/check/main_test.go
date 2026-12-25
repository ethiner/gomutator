package main

import (
	"bytes"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	for _, tt := range []struct {
		args string
		want string // the command that runs the tests; empty if no tests are run
	}{
		{"", "go test -count=1 ./..."},
		{"-lint", ""},
		{"-short", "go test -count=1 -short ./..."},
		{"./internal/runner ./internal/diff", "go test -count=1 ./internal/runner ./internal/diff"},
	} {
		o, err := parse(strings.Fields(tt.args), io.Discard)
		if err != nil {
			t.Errorf("%q: %v", tt.args, err)
			continue
		}
		got := ""
		if s := o.testStep(); s != nil {
			got = strings.Join(s.args, " ")
		}
		if got != tt.want {
			t.Errorf("%q: runs %q, want %q", tt.args, got, tt.want)
		}
	}
	for _, args := range []string{"-lint ./internal/diff", "-lint -short", "./internal/diff -short", "-unknown"} {
		if _, err := parse(strings.Fields(args), io.Discard); err == nil {
			t.Errorf("%q: no error", args)
		}
	}
}

// TestHelperProcess is the command that TestRun runs. It prints CHECK_HELPER_OUT and exits with 1
// if its last argument is "fail".
func TestHelperProcess(t *testing.T) {
	out, ok := os.LookupEnv("CHECK_HELPER_OUT")
	if !ok {
		t.Skip("runs only when launched as a child process")
	}
	os.Stdout.WriteString(out)
	if slices.Contains(os.Args, "fail") {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestRun(t *testing.T) {
	t.Setenv("CHECK_HELPER_OUT", "a.go\n")
	helper := func(name, mode string, outputFails bool) step {
		return step{name: name, args: []string{os.Args[0], "-test.run=^TestHelperProcess$", mode}, outputFails: outputFails}
	}
	pass, fail, list := helper("pass", "pass", false), helper("fail", "fail", false), helper("list", "pass", true)
	for _, tt := range []struct {
		name string
		lint []step
		test *step
		want bool
	}{
		{"all pass", []step{pass, pass}, &pass, true},
		{"no tests", []step{pass}, nil, true},
		{"lint fails", []step{fail, pass}, &pass, false},
		{"lint prints files", []step{list, pass}, &pass, false},
		{"tests fail", []step{pass}, &fail, false},
	} {
		var out bytes.Buffer
		if got := run(tt.lint, tt.test, &out); got != tt.want {
			t.Errorf("%s: run = %v, want %v\n%s", tt.name, got, tt.want, &out)
		}
		// Every step runs even if an earlier one fails, and its output is shown.
		steps := len(tt.lint)
		if tt.test != nil {
			steps++
		}
		if n := strings.Count(out.String(), "a.go\n"); n != steps {
			t.Errorf("%s: the output of %d steps is shown, want %d\n%s", tt.name, n, steps, &out)
		}
	}
}
