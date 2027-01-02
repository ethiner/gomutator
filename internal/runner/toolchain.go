package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
	"github.com/ethiner/gomutator/internal/instrument"
)

// toolchain is what the runner asks of outside processes (the go command and test binaries).
// Loading packages is here too, because go/packages runs go list. It makes no decisions and only
// starts processes and returns their results. Tests replace it with a fake implementation through
// Config.tools.
type toolchain interface {
	// load loads and type-checks the packages that match patterns, relative to dir
	// (instrument.Load).
	load(dir string, patterns []string) ([]*instrument.Package, error)
	// goEnv returns the values of the go env variables vars.
	goEnv(ctx context.Context, dir string, vars ...string) (map[string]string, error)
	// listModules returns the output of go list -m -json for the main modules: in a workspace, all modules of
	// go.work.
	listModules(ctx context.Context, dir string) ([]byte, error)
	// listDeps returns the output of go list -deps -test -json (read by depHashes and builder.oldPkgs).
	listDeps(ctx context.Context, dir string, patterns []string) ([]byte, error)
	// buildCover builds the coverage test binary of package pkgPath into out. It measures the
	// packages in coverPkgs (-coverpkg).
	buildCover(ctx context.Context, dir, pkgPath string, coverPkgs []string, out string) error
	// buildSwitch builds the switch test binary of pkgPath into out with overlay and returns the
	// output of the go command. oldPkgs are the packages in it that are compiled with
	// instrument.RuntimeLang (builder.oldPkgs). The error for a failure such as a compile error wraps
	// errBuildFailed.
	buildSwitch(ctx context.Context, dir, pkgPath, overlay string, oldPkgs []string, out string) (string, error)
	// measure runs the tests one at a time with the coverage binary bin and returns the per-test
	// coverage. If a test fails, it calls quiet before it runs anything again (coverage.Measure).
	measure(ctx context.Context, bin, pkgDir, workDir string, parallel int, quiet func()) (*coverage.Map, error)
	// baseline runs the tests once with no mutant active and returns the time taken. If args is
	// empty, it runs all tests; otherwise args (-test.run) is passed to the test binary. order is the
	// order of map ranges (empty for the natural order). The error for a test failure wraps
	// errBaselineFailed.
	baseline(ctx context.Context, bin, pkgDir, order string, args []string) (time.Duration, error)
	// runMutant runs a test binary once with a mutant active, as described by run. If it exceeds one
	// of the limits, it is stopped, and the status is Timeout.
	runMutant(ctx context.Context, run mutantRun) (launchResult, error)
	// record runs only the test test once in the record mode with the switch binary bin and returns
	// the mutants whose value differed from the original (the mutants it infected). file is the
	// path of the file to which the recording is written (a different one for each call). It
	// returns nil if the test fails, if it takes longer than the limit timeout, or if the recording
	// cannot be read (the caller then assumes that the test infects every mutant). Being canceled
	// and failing to launch the test binary are errors. It only returns the result of one run;
	// comparing runs and selecting tests is up to the runner (infection.go). order is the order of
	// map ranges (empty for the natural order; passOrders). It also returns the time taken (the
	// times of passing runs are used as a lower bound for the limit of the launches for evaluation;
	// testLimit).
	record(ctx context.Context, bin, pkgDir, test, file, order string, timeout time.Duration) (infections, time.Duration, error)
}

// mutantRun describes one launch of a test binary with a mutant active (toolchain.runMutant).
type mutantRun struct {
	bin, pkgDir string            // the test binary, and the directory to run it in
	mutant      instrument.Mutant // the active mutant
	args        []string          // arguments of the test binary
	timeout     time.Duration     // time limit
	// hitLimit is how many times the process may evaluate the mutation site of mutant once it has run
	// for hitTime (instrument.EnvHitLimit and EnvHitTime). 0 means that there is only the time limit.
	hitLimit int64
	hitTime  time.Duration
	order    string // order of map ranges (empty for the natural order)
	// limitMemory sets confirmMemLimit for the process, unless the user has set a limit.
	limitMemory bool
}

// envMemLimit is the environment variable of the Go runtime for its soft memory limit, and confirmMemLimit its value
// for mutantRun.limitMemory. An endless loop that allocates memory can otherwise use 1.5 GB or more in the time that
// it gets (hitFloor), because the garbage collector lets the heap grow to twice of what is still in use. The limit
// only makes it run more often. It does not make a test fail that needs more.
const (
	envMemLimit     = "GOMEMLIMIT"
	confirmMemLimit = "512MiB"
)

// infections holds the mutants whose value differed from the original (the mutants that were
// infected) when one test was run once in the record mode.
type infections interface {
	infects(m instrument.Mutant) bool
	// reachedMap reports whether that run reached a wrapped map range (the map line in the record
	// file).
	reachedMap() bool
	// hits returns how many times that run evaluated the mutation site of m, to within a factor of 2
	// (never more than it did), or 0 if it did not reach the site.
	hits(m instrument.Mutant) int64
}

// realToolchain runs the real go command and test binaries.
type realToolchain struct{}

func (realToolchain) load(dir string, patterns []string) ([]*instrument.Package, error) {
	return instrument.Load(dir, patterns)
}

// goEnvVars holds the go env variables that the environment key is made from. GOWORK is the path of
// go.work: only the contents of the file go into the key, not the path (cache.EnvKey).
var goEnvVars = []string{"GOVERSION", "GOOS", "GOARCH", "GOFLAGS", "CGO_ENABLED", "GOEXPERIMENT", "GOWORK"}

func (realToolchain) goEnv(ctx context.Context, dir string, vars ...string) (map[string]string, error) {
	cmd := exec.CommandContext(ctx, "go", append([]string{"env", "-json"}, vars...)...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("could not run go env: %w", err)
	}
	var values map[string]string
	if err := json.Unmarshal(out, &values); err != nil {
		return nil, fmt.Errorf("could not parse the go env output: %w", err)
	}
	return values, nil
}

func (realToolchain) listModules(ctx context.Context, dir string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "go", "list", "-m", "-json")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("could not list the modules with go list: %w", err)
	}
	return out, nil
}

func (realToolchain) listDeps(ctx context.Context, dir string, patterns []string) ([]byte, error) {
	args := append([]string{"list", "-deps", "-test",
		"-json=ImportPath,Dir,Standard,Module,Match,GoFiles,TestGoFiles,XTestGoFiles,CgoFiles,CFiles,CXXFiles,MFiles,HFiles,FFiles,SFiles,SwigFiles,SwigCXXFiles,SysoFiles,EmbedFiles,TestEmbedFiles,XTestEmbedFiles,TestEmbedPatterns,XTestEmbedPatterns,Deps"}, patterns...)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("could not list the dependencies with go list: %w\n%s", err, stderr.String())
	}
	return out, nil
}

func (realToolchain) buildCover(ctx context.Context, dir, pkgPath string, coverPkgs []string, out string) error {
	return coverage.Build(ctx, dir, pkgPath, coverPkgs, out, environ(-1))
}

func (realToolchain) buildSwitch(ctx context.Context, dir, pkgPath, overlay string, oldPkgs []string, out string) (string, error) {
	return Build(ctx, dir, pkgPath, overlay, oldPkgs, out)
}

func (realToolchain) measure(ctx context.Context, bin, pkgDir, workDir string, parallel int, quiet func()) (*coverage.Map, error) {
	return coverage.Measure(ctx, bin, pkgDir, workDir, environ(-1), parallel, quiet)
}

func (realToolchain) baseline(ctx context.Context, bin, pkgDir, order string, args []string) (time.Duration, error) {
	return Baseline(ctx, bin, pkgDir, order, args...)
}

func (realToolchain) record(ctx context.Context, bin, pkgDir, test, file, order string, timeout time.Duration) (infections, time.Duration, error) {
	return recordTest(ctx, bin, pkgDir, test, file, order, timeout)
}

func (realToolchain) runMutant(ctx context.Context, run mutantRun) (launchResult, error) {
	return execTest(ctx, run.bin, run.pkgDir, run.args, mutantEnv(run), run.timeout, run.hitLimit > 0)
}

// mutantEnv returns the environment variables of the process of run.
func mutantEnv(run mutantRun) []string {
	env := append(environ(run.mutant.ID), orderEnv(run.order)...)
	if run.hitLimit > 0 {
		env = append(env,
			instrument.EnvHitLimit+"="+strconv.FormatInt(run.hitLimit, 10),
			instrument.EnvHitTime+"="+strconv.FormatInt(run.hitTime.Milliseconds(), 10))
	}
	if _, set := os.LookupEnv(envMemLimit); run.limitMemory && !set {
		env = append(env, envMemLimit+"="+confirmMemLimit)
	}
	return env
}
