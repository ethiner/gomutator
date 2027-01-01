package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/instrument"
	"github.com/ethiner/gomutator/internal/proctree"
)

// errBuildFailed means that go test -c failed, for example with a compile error.
var errBuildFailed = errors.New("build failed")

// buildArgs returns the arguments of the go command that builds the test binary of package pkgPath
// into out, using overlay.
//
// The packages oldPkgs (instrument.Instrumenter.OldPackages) are compiled with
// instrument.RuntimeLang instead of the older version of their modules. go vet, which go test -c runs
// too, looks only at the version of the module and would reject the generic code, also in a package
// that the tested one imports, so it is turned off then. Without oldPkgs, there are no additional
// flags.
//
// A file whose //go:build line requires a version of Go is compiled with that version, but at least
// go1.21, with and without these flags.
//
// If GOFLAGS has -gcflags too, the ones here replace them for oldPkgs, because the go command uses only
// the last -gcflags that match a package.
func buildArgs(pkgPath, overlay string, oldPkgs []string, out string) []string {
	args := []string{"test", "-c", "-o", out, "-overlay=" + overlay}
	if len(oldPkgs) > 0 {
		args = append(args, "-vet=off")
	}
	for _, p := range oldPkgs {
		args = append(args, "-gcflags="+p+"=-lang="+instrument.RuntimeLang)
	}
	return append(args, pkgPath)
}

// Build builds the test binary of package pkgPath into out, using overlay. oldPkgs are the packages in
// it that need a newer language version (buildArgs). It returns the output of the go command. The error
// for a failed build wraps errBuildFailed.
func Build(ctx context.Context, dir, pkgPath, overlay string, oldPkgs []string, out string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", buildArgs(pkgPath, overlay, oldPkgs, out)...)
	cmd.Dir = dir
	// Without PWD, the go command resolves the symbolic links in dir, and the files that it builds
	// are then not the ones in overlay.
	cmd.Env = append(environ(-1), "PWD="+dir)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return buf.String(), ctx.Err()
	case errors.As(err, &exitErr):
		return buf.String(), fmt.Errorf("%s: %w (%v)", pkgPath, errBuildFailed, err)
	case err != nil:
		return buf.String(), fmt.Errorf("could not run the go command: %w", err)
	}
	if _, err := os.Stat(out); err != nil {
		return buf.String(), fmt.Errorf("no test binary was produced for %s\n%s", pkgPath, buf.String())
	}
	return buf.String(), nil
}

// errBaselineFailed means that a test failed with no mutant active. The temporary directory
// (internal/proctree) is what can make tests fail here that pass with go test.
var errBaselineFailed = errors.New("the tests fail with no mutant active; fix the tests first (if they pass with go test, note that gomutator gives each launch an empty temporary directory of its own, with a longer path)")

// Baseline runs the tests with no mutant active, checks that they pass, and returns the time taken.
// order is the order of map ranges (orderEnv), and args holds the arguments passed to the test binary (all
// tests if empty).
func Baseline(ctx context.Context, bin, pkgDir, order string, args ...string) (time.Duration, error) {
	start := time.Now()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = pkgDir
	cmd.Env = append(environ(-1), orderEnv(order)...)
	out, err := proctree.CombinedOutput(cmd)
	if err != nil {
		return 0, fmt.Errorf("%w: %w\n%s", errBaselineFailed, err, out)
	}
	return time.Since(start), nil
}

// maxCoverPkg is the maximum length of the value passed to -coverpkg. The command line on Windows is
// limited to 32767 characters, so this leaves some margin.
const maxCoverPkg = 16 << 10

// coverPkgs returns what to pass to -coverpkg in the coverage build of a test source: normally
// links (the import paths of the loaded packages it links). If they exceed limit when joined with
// commas, it returns patterns, the patterns used for loading. All of links are loaded packages, and
// every loaded package matches patterns, so the measured packages include links (go resolves the
// patterns of -coverpkg from the directory in which go test runs). The blocks measured in excess
// are never matched with any mutant, so verdicts do not change (the position of a mutant is looked
// up only in the maps of test sources that link its package).
func coverPkgs(links, patterns []string, limit int) []string {
	if len(strings.Join(links, ",")) <= limit {
		return links
	}
	return patterns
}

// launchResult is the result of one launch of a test binary with a mutant active.
type launchResult struct {
	status Status // Killed, Survived, or Timeout
	// hitLimit means, for Timeout, that the process stopped by itself because it had evaluated the
	// mutation site too often (mutantRun.hitLimit and hitTime), and not because of the time limit.
	hitLimit bool
	// failed is, for Killed, the name of the first top-level test that failed, taken from the "---
	// FAIL: name" lines in the output. It is empty if there was no such line.
	failed string
	// failedSub is, for Killed, the name of the first subtest that failed ("TestX/case"), taken from the
	// indented lines of the same form. It is empty if there was no such line.
	failedSub string
	// took is the wall-clock time, and cpu the CPU time of the test process (user and system; on
	// Windows without its child processes).
	took, cpu time.Duration
}

// execTest runs the test binary once.
//
// Timeout means that the process was killed because of the limit timeout, or that it exited with
// instrument.ExitHitLimit and hitLimited is set (env has a limit of hits). Any other process that
// exited by itself counts as finished even if timeout passed before its output was read to the end.
//
// Both on timeout and on normal exit, it kills even the grandchild processes started by the tests
// (proctree).
func execTest(ctx context.Context, bin, dir string, args, env []string, timeout time.Duration, hitLimited bool) (launchResult, error) {
	if err := ctx.Err(); err != nil {
		return launchResult{}, err
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	// Do not store the output; only pick up the names of the failed test and subtest.
	fw := &failWatcher{}
	cmd.Stdout = fw
	cmd.Stderr = fw
	start := time.Now()
	err := proctree.Run(cmd)
	res := launchResult{took: time.Since(start)}
	if res.status, err = outcome(ctx, err); err != nil {
		return launchResult{}, err
	}
	if s := cmd.ProcessState; s != nil {
		res.cpu = s.UserTime() + s.SystemTime()
		if hitLimited && res.status == Killed && s.ExitCode() == instrument.ExitHitLimit {
			res.status, res.hitLimit = Timeout, true
		}
	}
	if res.status == Killed {
		res.failed, res.failedSub = fw.names()
	}
	return res, nil
}

// outcome returns what a launch of a test binary did: Survived (it passed), Killed (it failed), or
// Timeout (it was stopped at its limit). err is the error of proctree.Run, and ctx the context
// without the limit of the launch. It returns an error if ctx is done or if the test binary could not
// be run.
func outcome(ctx context.Context, err error) (Status, error) {
	var exitErr *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return 0, ctx.Err()
	case err == nil:
		return Survived, nil
	case errors.Is(err, proctree.ErrKilled), errors.Is(err, context.DeadlineExceeded):
		// The latter is the error if the limit passed before the process was started.
		return Timeout, nil
	case errors.As(err, &exitErr):
		return Killed, nil
	}
	return 0, fmt.Errorf("could not run the test binary: %w", err)
}

// failWatcher looks for "--- FAIL: name (time)" in the test output and remembers two names: the first one at the
// start of a line, which is a top-level test, and the first one in an indented line, which is a subtest
// ("TestX/case"). A test binary prints these lines also without -test.v, and that of a test comes before those of
// its subtests. A child process started by a test can print such lines too, so the two names need not belong
// together (evaluation.settle).
type failWatcher struct {
	mu         sync.Mutex
	partial    []byte
	first, sub string
}

func (w *failWatcher) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.first != "" && w.sub != "" {
		return len(p), nil
	}
	w.partial = append(w.partial, p...)
	for {
		i := bytes.IndexByte(w.partial, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(string(w.partial[:i]), "\r")
		w.partial = w.partial[i+1:]
		text := strings.TrimLeft(line, " ")
		rest, ok := strings.CutPrefix(text, "--- FAIL: ")
		if !ok {
			continue
		}
		name, _, _ := strings.Cut(rest, " ")
		switch indented := len(text) < len(line); {
		case !indented && w.first == "":
			w.first = name
		case indented && w.sub == "" && strings.Contains(name, "/"):
			w.sub = name
		}
	}
	// Do not accumulate long output without newlines.
	if len(w.partial) > 64<<10 {
		w.partial = nil
	}
	return len(p), nil
}

// names returns the names found so far, or empty strings.
func (w *failWatcher) names() (first, sub string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.first, w.sub
}

// orderEnv returns the environment variable that makes wrapped map ranges iterate in the order order (orderAsc or
// orderDesc), or nothing for the natural order.
func orderEnv(order string) []string {
	if order == orderNatural {
		return nil
	}
	return []string{instrument.EnvMapOrder + "=" + order}
}

// ownVars are the environment variables that environ removes.
var ownVars = append(instrument.EnvVars(), cache.EnvDir, cache.EnvTTL, cache.EnvMax)

// environ returns the environment variables of the parent without those that the embedded code reads
// (instrument.EnvVars), and with the ID id set if it is 0 or greater. The recording variables and the
// limit of hits are removed too, so that when gomutator is applied to itself, the test binaries
// launched by the gomutator inside the runner tests do not write unrelated IDs to the outer record
// file and do not inherit the outer order or limit.
// GOMUTATOR_CACHE_DIR is removed for a similar reason: a gomutator launched by the tests would save its
// own results to the cache of this run. GOMUTATOR_CACHE_TTL and GOMUTATOR_CACHE_MAX, which are about that
// cache, are removed with it. In a Git repository, it can still find the same directory by itself. That
// does no harm, because processes can share one.
// Windows does not distinguish case in the names of environment variables, so neither does the
// comparison.
func environ(id int) []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if slices.ContainsFunc(ownVars, func(own string) bool { return strings.EqualFold(name, own) }) {
			continue
		}
		env = append(env, kv)
	}
	if id >= 0 {
		env = append(env, instrument.EnvActive+"="+strconv.Itoa(id))
	}
	return env
}
