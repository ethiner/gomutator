package coverage

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ethiner/gomutator/internal/proctree"
)

// Block is one line (one block) of a coverage profile. Lines and columns are counted from 1.
type Block struct {
	File                string // name in the profile (usually "import path/file name")
	StartLine, StartCol int
	EndLine, EndCol     int
	NumStmt             int
	Count               int
}

// contains reports whether (line, col) is inside the range of the block.
func (b Block) contains(line, col int) bool {
	if line < b.StartLine || line > b.EndLine {
		return false
	}
	if line == b.StartLine && col < b.StartCol {
		return false
	}
	if line == b.EndLine && col > b.EndCol {
		return false
	}
	return true
}

// ParseProfile reads a profile in the text format written by go test -coverprofile.
func ParseProfile(r io.Reader) ([]Block, error) {
	var blocks []Block
	sc := bufio.NewScanner(r)
	first := true
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if first {
			first = false
			if strings.HasPrefix(line, "mode:") {
				continue
			}
		}
		b, err := parseLine(line)
		if err != nil {
			return nil, fmt.Errorf("malformed profile line: %q: %w", line, err)
		}
		blocks = append(blocks, b)
	}
	return blocks, sc.Err()
}

// parseLine reads a line of the form "name.go:8.2,8.12 1 1". It splits at the last colon, because
// absolute paths on Windows contain a colon.
func parseLine(line string) (Block, error) {
	i := strings.LastIndex(line, ":")
	if i < 0 {
		return Block{}, errors.New("missing colon")
	}
	var b Block
	b.File = line[:i]
	n, err := fmt.Sscanf(line[i+1:], "%d.%d,%d.%d %d %d",
		&b.StartLine, &b.StartCol, &b.EndLine, &b.EndCol, &b.NumStmt, &b.Count)
	if err != nil || n != 6 {
		return Block{}, fmt.Errorf("invalid format: %v", err)
	}
	return b, nil
}

// Map is the per-test coverage of one test binary. If several packages were passed to -coverpkg, it
// contains all of their blocks.
type Map struct {
	Tests []string // top-level tests of the test binary (Test, Example, and Fuzz)
	// Failed holds the tests that failed when run alone, both in the measurement and in the retry
	// after it (in the order of Measure). Once a test fails its retry, the rest are not retried, so
	// tests that failed only in the measurement are included too (the test source runs all its
	// tests together in any case). If it is not empty, the tests may depend on each other, and
	// evaluating with only the tests selected from the coverage could give wrong results.
	Failed []string
	// Retried holds the tests that failed in the measurement but passed when run alone once more
	// after it (in the order of Measure). Their coverage and times are those of the retry. They are
	// treated as tests that flaked under load and are not added to Failed.
	Retried []string
	// RetriedFirst holds the times of the Retried tests in the measurement itself (the run that
	// failed). For the limit, the longer of this time and the time of the retry (Durations)
	// multiplied by Parallel is used (LimitDuration).
	RetriedFirst map[string]time.Duration
	// Parallel is the number of tests run at once during the measurement (LimitDuration multiplies
	// the time of a retry, which runs without load, by it).
	Parallel int
	// Durations holds the time of each test, measured while running the tests one at a time.
	// Measure takes them under the load of up to parallel tests running at once (launch time and
	// the cost of coverage instrumentation are included).
	Durations map[string]time.Duration
	blocks    []Block // all blocks (including those not covered by any test)
	covered   map[int][]string
	// byName and byPath look up block indexes by the file name in the profile and by the key used
	// to compare that name as an absolute path (pathKey). They let TestsFor look only at the blocks
	// of the file in question (with --cross-package, one map holds the blocks of every linked
	// package).
	byName map[string][]int
	byPath map[string][]int
}

// NewMap builds a Map from the profiles of the tests, keyed by test name. For each block, the tests
// that cover it are listed in the order of tests.
func NewMap(tests []string, profiles map[string][]Block) *Map {
	m := &Map{Tests: tests, covered: map[int][]string{}, byName: map[string][]int{}, byPath: map[string][]int{}}
	index := map[Block]int{}
	key := func(b Block) Block { b.Count = 0; return b }
	for _, t := range tests {
		for _, b := range profiles[t] {
			k := key(b)
			i, ok := index[k]
			if !ok {
				i = len(m.blocks)
				index[k] = i
				m.blocks = append(m.blocks, k)
				m.byName[k.File] = append(m.byName[k.File], i)
				pk := pathKey(k.File)
				m.byPath[pk] = append(m.byPath[pk], i)
			}
			if b.Count > 0 {
				m.covered[i] = append(m.covered[i], t)
			}
		}
	}
	return m
}

// TestsFor returns the tests that cover (line, col) of file in package pkgPath. File names in the
// profile are "import path/file name", so they are matched using the path of the package of file.
//
// known is false if no block in the profile contains the position. Coverage does not measure
// initializers of package variables or the expressions of switch cases. For such positions there is
// no way to tell which tests cover them, so the caller runs all tests.
//
// Only the blocks whose name matches (in either of the two ways of sameFile) are examined. Going
// through all blocks of the map would grow nearly with the square of the size of the target with
// --cross-package.
func (m *Map) TestsFor(pkgPath, file string, line, col int) (tests []string, known bool) {
	seen := map[string]bool{}
	check := func(idx []int) {
		for _, i := range idx {
			if !m.blocks[i].contains(line, col) {
				continue
			}
			known = true
			for _, t := range m.covered[i] {
				seen[t] = true
			}
		}
	}
	// If a block appears in both tables, the same tests are just put into seen again, so nothing is
	// counted twice.
	check(m.byName[path.Join(pkgPath, filepath.Base(file))])
	check(m.byPath[pathKey(file)])
	// Put them in the order of Tests.
	for _, t := range m.Tests {
		if seen[t] {
			tests = append(tests, t)
		}
	}
	return tests, known
}

// sameFile reports whether the file name name in a profile refers to file, the absolute path of a
// source file of package pkgPath. TestsFor does the same matching by looking up the tables (byName
// and byPath).
func sameFile(pkgPath, name, file string) bool {
	if name == path.Join(pkgPath, filepath.Base(file)) {
		return true
	}
	// Outside a module, for example, an absolute path may be written.
	return pathKey(name) == pathKey(file)
}

// pathKey returns the key used to compare a file name as an absolute path: the result of
// filepath.Clean and, on Windows, case-insensitive (like strings.EqualFold, each character is
// replaced by the smallest character in its simple case-folding orbit).
func pathKey(name string) string {
	p := filepath.Clean(name)
	if runtime.GOOS != "windows" {
		return p
	}
	return strings.Map(func(r rune) rune {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		return least
	}, p)
}

// Build builds the test binary of package pkgPath with coverage into out. It measures the packages
// in coverPkgs (-coverpkg; must not be empty). It does not use an overlay and builds from the
// original, untransformed sources.
func Build(ctx context.Context, dir, pkgPath string, coverPkgs []string, out string, env []string) error {
	cmd := exec.CommandContext(ctx, "go", "test", "-c", "-cover", "-covermode=set",
		"-coverpkg="+strings.Join(coverPkgs, ","), "-o", out, pkgPath)
	cmd.Dir = dir
	cmd.Env = env
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("could not build the coverage test binary of %s: %w\n%s", pkgPath, err, buf.String())
	}
	if _, err := os.Stat(out); err != nil {
		return fmt.Errorf("no coverage test binary was produced for %s\n%s", pkgPath, buf.String())
	}
	return nil
}

var testNameRE = regexp.MustCompile(`^(Test|Example|Fuzz)[\p{L}\p{N}_]*$`)

// ParseTestList extracts test names from the output of -test.list. Benchmarks are dropped because
// -test.run does not run them. Other lines, such as those printed by TestMain, are ignored.
func ParseTestList(out []byte) []string {
	var tests []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if testNameRE.MatchString(line) {
			tests = append(tests, line)
		}
	}
	return tests
}

// ListTests returns the names of the top-level tests in the test binary bin.
func ListTests(ctx context.Context, bin, pkgDir string, env []string) ([]string, error) {
	cmd := exec.CommandContext(ctx, bin, "-test.list", ".")
	cmd.Dir = pkgDir
	cmd.Env = env
	out, err := proctree.CombinedOutput(cmd)
	if err != nil {
		return nil, fmt.Errorf("could not list the tests: %w\n%s", err, out)
	}
	return ParseTestList(out), nil
}

// Measure runs the tests one at a time to measure their coverage and returns a Map. Profiles are
// written to workDir. Up to parallel (at least 1) tests run at once. After all measurements, each
// test that failed is run alone once more; those that pass go to Retried and those that fail again
// go to Failed. Once a test fails again, the rest go to Failed without being retried.
func Measure(ctx context.Context, bin, pkgDir, workDir string, env []string, parallel int) (*Map, error) {
	tests, err := ListTests(ctx, bin, pkgDir, env)
	if err != nil {
		return nil, err
	}
	profiles := make([][]Block, len(tests))
	failed := make([]bool, len(tests))
	took := make([]time.Duration, len(tests))
	errs := make([]error, len(tests))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, t := range tests {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			start := time.Now()
			profiles[i], failed[i], errs[i] = measureOne(ctx, bin, pkgDir, filepath.Join(workDir, strconv.Itoa(i)), t, env)
			took[i] = time.Since(start)
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	// After all measurements, run each test that failed alone once more (one at a time), and if it
	// passes, use the coverage and time of that run, so that a test that flaked under the load of
	// the parallel measurement is not taken for a test that fails alone. Once a test fails its
	// retry, put the rest into Failed without retrying them: the test source will run all its tests
	// together in any case, so retrying the rest would not change any verdict (and a test source
	// whose tests all fail does not rerun every one of them). One retry is stopped after
	// retryTimeout, and a stopped retry counts as a failure.
	var longest time.Duration
	for _, d := range took {
		longest = max(longest, d)
	}
	retried := make([]bool, len(tests))
	first := map[string]time.Duration{}
	for i, t := range tests {
		if !failed[i] {
			continue
		}
		start := time.Now()
		rctx, cancel := context.WithTimeout(ctx, retryTimeout(longest))
		blocks, again, err := measureOne(rctx, bin, pkgDir, filepath.Join(workDir, strconv.Itoa(i)+"-retry"), t, env)
		cancel()
		if err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			again, err = true, nil
		}
		if err != nil {
			return nil, err
		}
		if again {
			break
		}
		first[t] = took[i]
		profiles[i], took[i], failed[i], retried[i] = blocks, time.Since(start), false, true
	}
	byTest := map[string][]Block{}
	durations := make(map[string]time.Duration, len(tests))
	var failedTests, retriedTests []string
	for i, t := range tests {
		byTest[t] = profiles[i]
		durations[t] = took[i]
		if failed[i] {
			failedTests = append(failedTests, t)
		}
		if retried[i] {
			retriedTests = append(retriedTests, t)
		}
	}
	m := NewMap(tests, byTest)
	m.Failed = failedTests
	m.Retried = retriedTests
	m.RetriedFirst = first
	m.Parallel = parallel
	m.Durations = durations
	return m, nil
}

// measureOne runs the test test alone and measures its coverage. If the test fails, it returns
// failed as true (this is not an error), and the coverage of that run is not used.
func measureOne(ctx context.Context, bin, pkgDir, work, test string, env []string) (blocks []Block, failed bool, err error) {
	covDir := filepath.Join(work, "covdata")
	if err := os.MkdirAll(covDir, 0o755); err != nil {
		return nil, false, err
	}
	prof := filepath.Join(work, "cover.out")
	cmd := exec.CommandContext(ctx, bin, "-test.run=^"+test+"$", "-test.coverprofile="+prof, "-test.gocoverdir="+covDir)
	cmd.Dir = pkgDir
	cmd.Env = env
	out, err := proctree.CombinedOutput(cmd)
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("could not run %s: %w\n%s", test, err, out)
	}
	f, err := os.Open(prof)
	if err != nil {
		return nil, false, fmt.Errorf("could not read the coverage of %s: %w", test, err)
	}
	defer f.Close()
	blocks, err = ParseProfile(f)
	return blocks, false, err
}

// RunPattern returns the regular expression for -test.run that runs only tests.
func RunPattern(tests []string) string {
	return "^(" + strings.Join(tests, "|") + ")$"
}

// LimitDuration returns the time of the test test to be used for deciding limits. For a retried
// test (one in RetriedFirst), it is the longer of the time in the measurement (the run that failed)
// and the time of the retry (Durations) multiplied by the parallelism of the measurement
// (Parallel). For any other test, it is Durations. A retry runs one at a time without load, so
// using its time as is would leave less slack in the limit than for the tests measured under
// parallel load. A run that would have finished would then become a Timeout and count as detected
// (silently raising the score). The time is multiplied by the parallelism on the assumption that,
// with Parallel processes running at once, each process gets at least 1/Parallel of the machine
// (this leaves slack even if the failed run failed right away and took little time). The order of
// execution and the threshold for fast tests use Durations.
func (m *Map) LimitDuration(test string) time.Duration {
	first, ok := m.RetriedFirst[test]
	if !ok {
		return m.Durations[test]
	}
	return max(first, m.Durations[test]*time.Duration(max(m.Parallel, 1)))
}

// retryTimeout returns the limit of one retry. longest is the longest of the test times in the
// measurement. Stopping a retry and counting it as a failure only makes the test source run all its
// tests together as before, so it does not push verdicts toward a higher score. The slack is large
// (tests shorten it).
var retryTimeout = func(longest time.Duration) time.Duration { return 20*longest + time.Minute }
