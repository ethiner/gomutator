// Command check runs the checks of this repository. Local development and GitHub Actions run this
// same command, so that they cannot differ:
//
//	go run ./tools/check                    # lint and all tests (what GitHub Actions runs)
//	go run ./tools/check -lint              # lint only
//	go run ./tools/check ./internal/runner  # lint, and the tests of the given packages only
//
// Lint is gofmt, go vet, and golangci-lint, which is configured in .golangci.yml and includes
// staticcheck. It always covers the whole module, also when only some packages are tested. Only the
// files that are built on the current OS are analyzed (gofmt covers all of them); GitHub Actions
// runs check on each supported OS.
//
// The version of golangci-lint is pinned in .golangci-lint-version. To change the version, edit
// that file. If the golangci-lint in PATH is not that version, check installs it once into the
// user cache directory with go install.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	opts, err := parse(os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "check:", err)
		os.Exit(2)
	}
	// The gofmt of the go command in use, which is not always the one in PATH.
	goroot, err := goEnv("GOROOT")
	if err != nil {
		fmt.Fprintln(os.Stderr, "check:", err)
		os.Exit(2)
	}
	gofmt := filepath.Join(goroot, "bin", "gofmt")
	goVersion, err := goEnv("GOVERSION")
	if err != nil {
		fmt.Fprintln(os.Stderr, "check:", err)
		os.Exit(2)
	}
	linter, err := findLinter(goVersion, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "check:", err)
		os.Exit(2)
	}
	if !run(lintSteps(gofmt, linter), opts.testStep(), os.Stdout) {
		os.Exit(1)
	}
}

func goEnv(name string) (string, error) {
	out, err := exec.Command("go", "env", name).Output()
	if err != nil {
		return "", fmt.Errorf("go env %s: %w", name, err)
	}
	return strings.TrimSpace(string(out)), nil
}

type options struct {
	lintOnly bool
	short    bool
	packages []string
}

func parse(args []string, stderr io.Writer) (options, error) {
	var o options
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.BoolVar(&o.lintOnly, "lint", false, "run only gofmt, go vet, and golangci-lint, without the tests")
	fs.BoolVar(&o.short, "short", false, "pass -short to go test, which skips the tests that build with the go command")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: go run ./tools/check [-lint | [-short] [packages]]")
		fmt.Fprintln(stderr, "Runs lint on the whole module, then the tests of the packages (default ./...).")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	o.packages = fs.Args()
	for _, p := range o.packages {
		if strings.HasPrefix(p, "-") {
			return options{}, fmt.Errorf("put the flag %s before the packages", p)
		}
	}
	if o.lintOnly && (o.short || len(o.packages) > 0) {
		return options{}, errors.New("-lint runs no tests, so it cannot be combined with -short or packages")
	}
	if len(o.packages) == 0 {
		o.packages = []string{"./..."}
	}
	return o, nil
}

// A step is one command to run.
type step struct {
	name string
	args []string
	// outputFails makes the step fail if it prints anything: gofmt -l exits with 0 even if it lists
	// files.
	outputFails bool
}

func lintSteps(gofmt, linter string) []step {
	return []step{
		{name: "gofmt", args: []string{gofmt, "-l", "."}, outputFails: true},
		{name: "go vet", args: []string{"go", "vet", "./..."}},
		{name: "golangci-lint", args: []string{linter, "run", "./..."}},
	}
}

// testStep returns the step that runs the tests, or nil if only lint was asked for.
func (o options) testStep() *step {
	if o.lintOnly {
		return nil
	}
	// The tests run the go command on other modules, and the test cache does not know about the
	// files that it reads there. -count=1 turns the cache off.
	args := []string{"go", "test", "-count=1"}
	if o.short {
		args = append(args, "-short")
	}
	return &step{name: "go test", args: append(args, o.packages...)}
}

// run runs the lint steps at the same time, and then test (if not nil) alone, because some tests
// depend on timing. A failure does not stop the steps after it. It reports whether all passed.
func run(lint []step, test *step, w io.Writer) bool {
	type result struct {
		out  []byte
		err  error
		took time.Duration
	}
	start := time.Now()
	results := make([]chan result, len(lint))
	for i, s := range lint {
		results[i] = make(chan result, 1)
		go func() {
			out, err := exec.Command(s.args[0], s.args[1:]...).CombinedOutput()
			if err == nil && s.outputFails && len(out) > 0 {
				err = errors.New("these files are not formatted")
			}
			results[i] <- result{out, err, time.Since(start)}
		}()
	}
	ok := true
	for i, s := range lint {
		r := <-results[i]
		_, _ = w.Write(r.out)
		ok = report(w, s.name, r.err, r.took) && ok
	}
	if test != nil {
		start := time.Now()
		cmd := exec.Command(test.args[0], test.args[1:]...)
		cmd.Stdout, cmd.Stderr = w, w
		err := cmd.Run()
		ok = report(w, test.name, err, time.Since(start)) && ok
	}
	return ok
}

func report(w io.Writer, name string, err error, took time.Duration) bool {
	if err != nil {
		fmt.Fprintf(w, "FAIL: %s (%.1fs): %v\n", name, took.Seconds(), err)
		return false
	}
	fmt.Fprintf(w, "PASS: %s (%.1fs)\n", name, took.Seconds())
	return true
}
