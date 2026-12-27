package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"regexp"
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

// The gofmt step fails for a file that is not formatted, also for a test file.
func TestGofmtStep(t *testing.T) {
	goroot, err := goEnv("GOROOT")
	if err != nil {
		t.Fatal(err)
	}
	gofmt := lintSteps(filepath.Join(goroot, "bin", "gofmt"), "")[0]
	t.Chdir(t.TempDir())
	for _, tt := range []struct {
		src  string
		want bool
	}{
		{"package p\n\nvar x = 1\n", true},
		{"package p\n\nvar x  =  1\n", false},
	} {
		if err := os.WriteFile("p_test.go", []byte(tt.src), 0o644); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if got := run([]step{gofmt}, nil, &out); got != tt.want {
			t.Errorf("%q: run = %v, want %v\n%s", tt.src, got, tt.want, &out)
		}
	}
}

func TestSuitable(t *testing.T) {
	const out = `{"goVersion":"go1.27.4","version":"2.16.0","commit":"4142a21e"}`
	for _, tt := range []struct {
		out, want, goVersion string
		ok                   bool
	}{
		{out, "2.16.0", "go1.26.0", true},
		{out, "2.16.0", "go1.27.5", true},
		{out, "2.16.0", "go1.28.0", false},
		{out, "2.15.0", "go1.27.4", false},
		{"golangci-lint has version 2.16.0", "2.16.0", "go1.27.4", false},
	} {
		if got := suitable([]byte(tt.out), tt.want, tt.goVersion); got != tt.ok {
			t.Errorf("suitable(%q, %q, %q) = %v, want %v", tt.out, tt.want, tt.goVersion, got, tt.ok)
		}
	}
}

// The action in GitHub Actions and check read the version from the same file.
func TestPinnedVersion(t *testing.T) {
	data, err := os.ReadFile("../../" + versionFile)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^2\.\d+\.\d+\n$`).Match(data) {
		t.Errorf("%s holds %q, want a version such as 2.0.0", versionFile, data)
	}
	ci, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	uses := strings.Count(string(ci), "golangci/golangci-lint-action@")
	if n := strings.Count(string(ci), "version-file: "+versionFile); uses == 0 || n != uses {
		t.Errorf("ci.yml uses the action %d times, and %d of them read %s", uses, n, versionFile)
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
