package runner

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
	"github.com/ethiner/gomutator/internal/instrument"
)

// fakeToolchain stands in for the go command and the test binaries, and returns results from a
// world defined by each test. It starts no processes. It is used to test the decision logic (the
// cache, --since, limits, and the handling of build failures).
//
// Verdicts come from per-test rules. A test kills the mutants in the functions listed in covers,
// except that it passes on those in survive and hangs on those in hang. Rules are written as
// "function original→replacement" (for example, "IsAdult >=→>"). They contain no line or column, so
// the same rule still applies after the code moves. Functions of other packages (--cross-package)
// are written as "package path.function".
type fakeToolchain struct {
	mu   sync.Mutex
	pkgs map[string]*fakePkg // package path → tests

	// list, if not nil, is called instead of go list -deps -test. If nil, the output is empty (no
	// go:embed files, and no packages imported only by tests).
	list func(ctx context.Context, dir string, patterns []string) ([]byte, error)
	// loader, if not nil, is called instead of the fake load (srcLoad), regardless of
	// GOMUTATOR_TEST_LOAD. srcLoad cannot import other modules, so tests that use a module pointed
	// to by replace pass instrument.Load.
	loader func(dir string, patterns []string) ([]*instrument.Package, error)
	// env, if not nil, is called instead of go env. Tests that use go.work pass the real one.
	env func(ctx context.Context, dir string, vars ...string) (map[string]string, error)
	// modules, if not nil, is called instead of go list -m. If nil, the output is empty.
	modules func(ctx context.Context, dir string) ([]byte, error)

	// badSites maps the mutation sites (Site.ID) that break the build when embedded to their error
	// messages.
	badSites map[int]string
	// noPos leaves positions out of the output of a failed build, which leads to the bisection
	// path.
	noPos bool
	// brokenRuntime makes the build fail even with no mutation sites embedded.
	brokenRuntime bool
	// onBaseline, if not nil, is called at the start of each run with no mutant active, with the
	// package of the binary. onRecord is called in the same way at the start of each run in record
	// mode.
	onBaseline func(pkg string)
	// onRetry, if not nil, is called when a coverage measurement runs tests that failed again, and
	// onBuild at the start of each switch build.
	onRetry, onBuild func()
	// recordErr, if not nil, is the error of each run in record mode (the test binary cannot be run).
	recordErr error
	onRecord  func(pkg string)
	// coverFail gives the packages whose coverage build ("build") or test listing ("list") fails
	// because go or the test binary exits with a nonzero code. "build-start" and "list-start" fail
	// with an error that is not an exit code (go or the test binary cannot be started).
	coverFail map[string]string
	// onCover, if not nil, is called at the start of each coverage build, with its package.
	onCover func(ctx context.Context, pkg string)

	// litter holds what stopped launches have left behind (fakeTest.litters).
	litter map[string]bool

	bins     map[string]string   // switch binary path → package path
	wrapped  map[string]bool     // switch binary path → whether it was built with an overlay that wraps map ranges
	covPkgs  map[string]string   // coverage binary path → package path
	covLinks map[string][]string // coverage binary path → measured packages (-coverpkg)
	dirs     map[string]string   // loaded package path → directory

	// crowd makes each launch of a switch binary wait until it overlaps another one, or for
	// crowdWait if none comes, so that launches that can run at the same time do (overlaps). The
	// tests with crowdFails and crowdPasses then behave differently.
	crowd   bool
	waiting chan struct{} // if not nil, closed when another launch overlaps the one that waits for it

	// Log of calls.
	coverBuilds, switchBuilds []string // packages built
	runs                      []fakeRun
	measureParallel           []int // parallelism passed to each coverage measurement
	baselines                 []fakeBaseline
	recordStarts              atomic.Int64   // number of runs in record mode, whatever came of them
	records                   []string       // runs in record mode ("package test")
	recordCalls               map[string]int // "package test" → number of recording passes (counted across Runs)
	mutantCalls               map[string]int // "package test mutant" → number of launches that selected the test with the mutant active
}

// crowdWait is how long a launch waits for another one to overlap it (fakeToolchain.crowd).
const crowdWait = 20 * time.Millisecond

// overlaps waits as described for crowd and reports whether another launch was running at the same
// time.
func (f *fakeToolchain) overlaps() bool {
	if !f.crowd {
		return false
	}
	f.mu.Lock()
	if other := f.waiting; other != nil {
		close(other)
		f.waiting = nil
		f.mu.Unlock()
		return true
	}
	met := make(chan struct{})
	f.waiting = met
	f.mu.Unlock()
	select {
	case <-met:
		return true
	case <-time.After(crowdWait):
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.waiting != met {
		return true // another launch came just now
	}
	f.waiting = nil
	return false
}

// fakeBaseline is the log entry of one run with no mutant active.
type fakeBaseline struct {
	pkg   string // package of the test binary
	args  string // arguments passed to the test binary (empty for all tests)
	order string // map order
}

type fakePkg struct {
	tests []*fakeTest
}

type fakeTest struct {
	name   string
	covers []string // names of the covered functions (methods without the receiver)
	alone  bool     // fails when run alone, in the coverage measurement too (passes when all tests run in order)
	broken bool     // fails even with no mutant active (both alone and in the baseline run)
	// baselineBroken makes the test fail in every launch of the switch binary with no mutant active
	// (the baseline run, recording, and the alone check). It passes in the coverage measurement.
	baselineBroken bool
	// after, if not empty, makes the test fail when it runs after the test of that name in the same
	// run (an order dependency between tests; it passes alone, so it passes in the coverage
	// measurement). This applies both with no mutant active and with a mutant active.
	after string
	// dirties, cleans and failsIfDirty model state shared between tests within one run. A dirties
	// test dirties the state, a cleans test restores it, and a failsIfDirty test fails while it is
	// dirty (regardless of the mutation, both with no mutant active and with a mutant active).
	// Arrange the tests so that they pass alone and when all of them run in declaration order.
	// A hangsIfDirty test hangs instead, only with a mutant active.
	dirties, cleans, failsIfDirty, hangsIfDirty bool
	// dirtiesUnder lists the mutants ("function original→replacement") under which the test dirties
	// the state, only while they are active. It models a mutation whose effect is canceled out by
	// an uninfected cleans test.
	dirtiesUnder []string
	// soloBroken makes the test fail when it is the only test run in a switch binary. It passes in
	// the coverage measurement and when run together with other tests (stands in for a test that is
	// flaky when run alone).
	soloBroken bool
	// coverFlaky makes the test fail only the first time in the coverage measurement and pass in
	// the retry after the measurement (stands in for a test that is flaky under the load of the
	// parallel measurement; it goes into coverage.Map.Retried and has coverage as usual).
	coverFlaky bool
	// coverFlakyTook is the time a coverFlaky test takes the first time in the measurement, when it
	// fails (took is the time of the retry).
	coverFlakyTook time.Duration
	// crowdFails makes the test fail in every launch of the switch binary that overlaps another one
	// (fakeToolchain.crowd), with or without a mutant active. It stands in for a test that uses a
	// fixed port. crowdPasses makes it pass with any mutant active in such a launch (a test that
	// connects to the server that a test in the other launch has started on that port). With both, a
	// mutant that it detects makes it pass, and it fails otherwise. crowdWaits makes it wait until the
	// limit without using the CPU in such a launch with a mutant active (a test that waits for a
	// request that reached the server of the other launch).
	crowdFails, crowdPasses, crowdWaits bool
	// litters, if not empty, names something outside the temporary directory, such as a file, that the
	// test creates at its start and removes at its end. A launch that is stopped at its limit leaves it
	// behind. The next launch that runs a test with the same name here, of this package or another one,
	// with any mutant or none, fails and cleans up.
	litters string
	// script gives, for a mutant, what the test does in the first launches with it, one letter for
	// each: P (passes), F (fails), X (fails before it gets to what litters names), or S (waits until
	// the limit without using the CPU). After that, the test behaves as configured.
	script map[string]string
	// failName, if not empty, is the first "--- FAIL:" name in the output when this test fails (the
	// case where the output of go test from a child process started by the test is mixed in).
	failName string
	// failSub, if not empty, is the first indented "--- FAIL:" name in the output when this test fails. silent
	// means that there is no such line at all, indented or not, as when the test calls os.Exit.
	failSub string
	silent  bool
	// weak makes the test detect none of the mutants in the functions it covers (it only has
	// coverage).
	weak    bool
	survive []string // mutants this test does not kill ("function original→replacement")
	hang    []string // mutants that make this test hang
	// failsIn gives, for a map order ("asc" or "desc"), the mutants that the test detects only in that order,
	// whatever survive says ("natural" stands for the natural order). brokenIn lists the orders in which the test
	// fails whatever the mutation: while recording, with no mutant active, and with a mutant active. Both only
	// make sense in a module with map ranges that are wrapped (wrappedModule).
	failsIn  map[string][]string
	brokenIn []string
	// sortTime is the time that the test takes in addition in ascending and descending order.
	sortTime time.Duration
	// endsAfter gives, for a mutant of hang, the time after which the test ends after all, unless the launch is
	// stopped before that, and it then fails, or passes if survive has the mutant too. The times of the tests of a
	// launch add up.
	endsAfter map[string]time.Duration
	// The fields below configure record mode (infection). With none of them set, every mutant
	// infects the test, so all covering tests are run, as in the previous scheme. They are
	// independent of the results with a mutant active (survive, hang, weak), so a test that fails
	// when run but is recorded as not infected is also possible.
	uninfected []string // mutants that do not infect ("function original→replacement"; for other packages, "package path.function original→replacement")
	firstOnly  []string // mutants that infect only in the first natural-order recording pass
	secondOnly []string // mutants that infect only in the second natural-order recording pass
	// orderOnly lists the mutants that infect only in the recording passes with a varied map order
	// (ascending and descending). It stands in for a site that depends on the order of a
	// two-element map, where the two natural-order passes happened to see the same order.
	orderOnly []string
	// hits gives, for a mutant, how many hits of its site each recording pass records (0 for passes
	// that are not in the list). With a limit of hits, a launch with a mutant of hang that has hits
	// exceeds it at once instead of running until the time limit.
	hits       map[string][]int64
	recordFail bool // the recording run fails (record returns nil, as on a timeout or when the record cannot be read)
	// recordFailPass, if 1 to 4, makes only that recording pass fail, also when it is made again (the
	// other passes follow the infection settings; 3 and 4 are the ascending and descending passes).
	recordFailPass int
	// noMap makes every recording pass miss the wrapped map ranges (no map line is written). If
	// mapOnly is 1 or 2, only that one of the natural-order passes reaches them (the passes with a
	// varied order do too). With neither set, every pass reaches them.
	noMap   bool
	mapOnly int
	// aloneHang makes the test hang when it is the only test run in a switch binary with no mutant
	// active (it waits until the limit and is killed; stands in for a timeout of the alone check).
	aloneHang bool
	// wrapBroken makes the test fail in a switch binary built with an overlay that wraps map
	// ranges: in the baseline run, while recording, in the alone check, and with a mutant active
	// (stands in for a test that looks at the name of the calling function).
	wrapBroken bool
	// took is the time the coverage measurement reports for the test, and the time it adds to a run
	// with a mutant active (nothing actually waits).
	took time.Duration
	// runTook, if not 0, is the time in a switch binary: the time added to a run with a mutant
	// active, and the time of running only this test with no mutant active (the alone check and
	// recording). The coverage measurement still reports took. It models a world where a test with
	// heavy instrumentation is slower in the binary used for evaluation than in the one used for
	// measurement.
	runTook time.Duration
	// recordTook, if not 0, is the time in record mode (the time a recording launch returns).
	// Record mode also computes the values of the mutants at each site, so a test with heavy
	// instrumentation is several times slower than in the plain switch binary.
	recordTook time.Duration
}

// runTime returns the time in a switch binary (runTook, or took if not set).
func (t *fakeTest) runTime() time.Duration {
	return cmp.Or(t.runTook, t.took)
}

// recordTime returns the time in record mode (recordTook, or runTime if not set).
func (t *fakeTest) recordTime() time.Duration {
	return cmp.Or(t.recordTook, t.runTime())
}

// fakeRun is the log entry of one run with a mutant active.
type fakeRun struct {
	key     string // MutantKey
	name    string // "function line:original→replacement"
	src     string // package of the test binary that was run
	tests   string // tests that were run, or "*" for all tests
	limit   time.Duration
	order   string // map order
	hits    int64  // limit of hits, which applies after hitTime
	hitTime time.Duration
	memory  bool // mutantRun.limitMemory
	// failed means that a test failed. confirms means that the same launch was made right before and
	// failed, so that this one confirms the failure.
	failed, confirms bool
}

// firstRuns returns the launches in the log that do not just confirm a failure. (Every failure is
// confirmed by another launch. Most tests are about which tests are run for a mutant, so they look
// only at these.) The caller holds f.mu if launches may be running.
func (f *fakeToolchain) firstRuns() []fakeRun {
	return slices.DeleteFunc(slices.Clone(f.runs), func(r fakeRun) bool { return r.confirms })
}

// firstRuns returns the number of launches with a mutant active in rep, without those that just
// confirm a failure. It assumes that every failure happens again at once, so that there is one such
// launch for each mutant that was found to be Killed in this run.
func firstRuns(rep *Report) int {
	n := rep.TestRuns
	for _, r := range rep.Results {
		if r.Status == Killed && !r.Reused {
			n--
		}
	}
	return n
}

// fakeRunTime is the time one run of a fake test binary takes. If the limit is no longer than this,
// the result is Timeout.
const fakeRunTime = time.Millisecond

// fakeBaselineTime is the time a fake baseline run takes (the default limit is 3 times this plus 5
// seconds).
const fakeBaselineTime = 100 * time.Millisecond

func newFake(pkgs map[string][]*fakeTest) *fakeToolchain {
	f := &fakeToolchain{pkgs: map[string]*fakePkg{}, bins: map[string]string{}, covPkgs: map[string]string{},
		covLinks: map[string][]string{}, dirs: map[string]string{}}
	for p, tests := range pkgs {
		f.pkgs[p] = &fakePkg{tests: tests}
	}
	return f
}

// test returns the test called name in package pkg, so that a test can change the world.
func (f *fakeToolchain) test(pkg, name string) *fakeTest {
	for _, t := range f.pkgs[pkg].tests {
		if t.name == name {
			return t
		}
	}
	panic("no such fake test: " + pkg + " " + name)
}

// takeRuns returns the mutants run since the previous call as a sorted list of "function
// line:original→replacement", and clears the log.
func (f *fakeToolchain) takeRuns() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Tests are now launched one at a time, so merge the launches of each mutant and test source
	// into one entry (what matters is whether it was run).
	var out []string
	seen := map[string]bool{}
	for _, r := range f.runs {
		if k := r.key + " " + r.src; !seen[k] {
			seen[k] = true
			out = append(out, r.name)
		}
	}
	sort.Strings(out)
	f.runs = nil
	f.coverBuilds, f.switchBuilds = nil, nil
	return out
}

// load loads packages without starting the go command (srcLoad). The environment variable
// GOMUTATOR_TEST_LOAD changes this.
//   - go: use the real instrument.Load (to compare whether the fake load changes the test results)
//   - check: load both ways and return an error if the results differ (to check every module that
//     the fake tests load)
func (f *fakeToolchain) load(dir string, patterns []string) ([]*instrument.Package, error) {
	var pkgs []*instrument.Package
	var err error
	switch {
	case f.loader != nil:
		pkgs, err = f.loader(dir, patterns)
	case os.Getenv("GOMUTATOR_TEST_LOAD") == "go":
		pkgs, err = instrument.Load(dir, patterns)
	case os.Getenv("GOMUTATOR_TEST_LOAD") == "check":
		pkgs, err = checkedLoad(dir, patterns)
	default:
		pkgs, err = srcLoad(dir, patterns)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range pkgs {
		f.dirs[p.PkgPath] = p.Dir
	}
	return pkgs, err
}

func (f *fakeToolchain) goEnv(ctx context.Context, dir string, vars ...string) (map[string]string, error) {
	if f.env != nil {
		return f.env(ctx, dir, vars...)
	}
	return map[string]string{"GOVERSION": "go1.fake", "GOOS": "windows", "GOARCH": "amd64"}, nil
}

func (f *fakeToolchain) listModules(ctx context.Context, dir string) ([]byte, error) {
	if f.modules != nil {
		return f.modules(ctx, dir)
	}
	return nil, nil
}

func (f *fakeToolchain) listDeps(ctx context.Context, dir string, patterns []string) ([]byte, error) {
	if f.list != nil {
		return f.list(ctx, dir, patterns)
	}
	return nil, nil
}

func (f *fakeToolchain) buildCover(ctx context.Context, _, pkgPath string, coverPkgs []string, out string) error {
	if f.onCover != nil {
		f.onCover(ctx, pkgPath)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.coverBuilds = append(f.coverBuilds, pkgPath)
	if err := ctx.Err(); err != nil {
		// The real one kills go, so it ends with a nonzero exit code.
		return fmt.Errorf("could not build the coverage test binary of %s: %w", pkgPath, fakeExit{})
	}
	switch f.coverFail[pkgPath] {
	case "build":
		return fmt.Errorf("could not build the coverage test binary of %s: %w", pkgPath, fakeExit{})
	case "build-start":
		return fmt.Errorf("could not build the coverage test binary of %s: could not start go", pkgPath)
	}
	f.covPkgs[out] = pkgPath
	f.covLinks[out] = slices.Clone(coverPkgs)
	return nil
}

// siteRE matches a call to a helper that wraps a mutation site in a transformed file. The first
// argument is the ID of the site.
var siteRE = regexp.MustCompile(`_gomutator_[a-z]+(?:\[[^\]]*\])?\((\d+)\b`)

func (f *fakeToolchain) buildSwitch(_ context.Context, _, pkgPath, overlay string, _ []string, out string) (string, error) {
	if f.onBuild != nil {
		f.onBuild()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.switchBuilds = append(f.switchBuilds, pkgPath)
	b, err := os.ReadFile(overlay)
	if err != nil {
		return "", err
	}
	var o struct{ Replace map[string]string }
	if err := json.Unmarshal(b, &o); err != nil {
		return "", err
	}
	// Like the compiler, report errors with the path, line and column in the transformed file.
	var errs []string
	dsts := make([]string, 0, len(o.Replace))
	for _, dst := range o.Replace {
		dsts = append(dsts, dst)
	}
	sort.Strings(dsts)
	seq := false
	for _, dst := range dsts {
		src, err := os.ReadFile(dst)
		if err != nil {
			return "", err
		}
		seq = seq || strings.Contains(string(src), "_gomutator_seq(")
		for _, m := range siteRE.FindAllSubmatchIndex(src, -1) {
			var id int
			fmt.Sscan(string(src[m[2]:m[3]]), &id)
			msg, bad := f.badSites[id]
			if !bad {
				continue
			}
			line := 1 + strings.Count(string(src[:m[0]]), "\n")
			col := m[0] - strings.LastIndex(string(src[:m[0]]), "\n")
			errs = append(errs, fmt.Sprintf("%s:%d:%d: %s", dst, line, col, msg))
		}
	}
	if f.brokenRuntime {
		errs = append(errs, "identifiers of the runtime file and a test file collide")
	}
	if len(errs) == 0 {
		f.bins[out] = pkgPath
		if f.wrapped == nil {
			f.wrapped = map[string]bool{}
		}
		f.wrapped[out] = seq
		return "", nil
	}
	if f.noPos {
		errs = []string{"error without a position"}
	}
	return "# " + pkgPath + "\n" + strings.Join(errs, "\n") + "\n", fmt.Errorf("%s: %w", pkgPath, errBuildFailed)
}

func (f *fakeToolchain) measure(ctx context.Context, bin, pkgDir, _ string, parallel int, quiet func()) (*coverage.Map, error) {
	m, err := f.measured(bin, pkgDir, parallel)
	if err == nil && len(m.Failed)+len(m.Retried) > 0 {
		quiet()
		if f.onRetry != nil {
			f.onRetry()
		}
	}
	return m, err
}

func (f *fakeToolchain) measured(bin, pkgDir string, parallel int) (*coverage.Map, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.measureParallel = append(f.measureParallel, parallel)
	if parallel < 1 {
		// The real one would wait on a semaphore of capacity 0 and never launch anything, so fail
		// here to make it visible.
		return nil, fmt.Errorf("parallelism is %d", parallel)
	}
	pkgPath := f.covPkgs[bin]
	p := f.pkgs[pkgPath]
	if p == nil {
		return nil, fmt.Errorf("no such fake package: %s", pkgPath)
	}
	switch f.coverFail[pkgPath] {
	case "list":
		return nil, fmt.Errorf("could not list the tests: %w", fakeExit{})
	case "list-start":
		return nil, fmt.Errorf("could not list the tests: could not start the test binary")
	}
	// If -coverpkg contains a pattern (coverPkgs passes one when joining the linked packages would
	// be too long), measure every loaded package, like the real one (fake tests only use the
	// pattern ./...).
	var links []string
	for _, q := range f.covLinks[bin] {
		if _, ok := f.dirs[q]; ok || q == pkgPath {
			links = append(links, q)
			continue
		}
		if q != "./..." {
			return nil, fmt.Errorf("unknown pattern for the fake -coverpkg: %s", q)
		}
		links = append(links, slices.Sorted(maps.Keys(f.dirs))...)
	}
	slices.Sort(links)
	links = slices.Compact(links)
	var funcs []fakeFunc
	for _, q := range links {
		dir := f.dirs[q]
		if q == pkgPath {
			dir = pkgDir
		}
		fs, err := funcBodies(dir, q)
		if err != nil {
			return nil, err
		}
		funcs = append(funcs, fs...)
	}
	var names, failed, retried []string
	first := map[string]time.Duration{}
	profiles := map[string][]coverage.Block{}
	durations := map[string]time.Duration{}
	for _, t := range p.tests {
		names = append(names, t.name)
		durations[t.name] = t.took
		if t.alone || t.broken {
			failed = append(failed, t.name)
		} else if t.coverFlaky {
			retried = append(retried, t.name)
			first[t.name] = t.coverFlakyTook
		}
		for _, fn := range funcs {
			b := fn.block
			if t.coversFunc(pkgPath, fn.pkg, fn.name) {
				b.Count = 1
			}
			profiles[t.name] = append(profiles[t.name], b)
		}
	}
	m := coverage.NewMap(names, profiles)
	m.Failed = failed
	m.Retried = retried
	m.RetriedFirst = first
	m.Parallel = parallel
	m.Durations = durations
	return m, nil
}

type fakeFunc struct {
	pkg, name string
	block     coverage.Block
}

// funcBodies returns the body of each function in the non-test Go files of dir as a single block.
func funcBodies(dir, pkgPath string) ([]fakeFunc, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	var out []fakeFunc
	fset := token.NewFileSet()
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			s, e := fset.Position(fd.Body.Lbrace), fset.Position(fd.Body.Rbrace)
			out = append(out, fakeFunc{pkgPath, fd.Name.Name, coverage.Block{
				File: path.Join(pkgPath, filepath.Base(file)), StartLine: s.Line, StartCol: s.Column,
				EndLine: e.Line, EndCol: e.Column + 1, NumStmt: 1,
			}})
		}
	}
	return out, nil
}

// fakeExit wraps an exit code error of the test binary (*exec.ExitError), like the real Baseline.
// It adds nothing to the message.
type fakeExit struct{}

func (fakeExit) Error() string { return "" }
func (fakeExit) Unwrap() error { return &exec.ExitError{} }

func (f *fakeToolchain) baseline(ctx context.Context, bin, _, order string, args []string) (time.Duration, error) {
	if f.onBaseline != nil {
		f.onBaseline(f.binPkg(bin))
	}
	crowded := f.overlaps()
	f.mu.Lock()
	defer f.mu.Unlock()
	if ctx.Err() != nil {
		// When canceled, the real one kills the test binary and returns the exit code error wrapped
		// in errBaselineFailed.
		return 0, fmt.Errorf("%w: exit status 1%w", errBaselineFailed, fakeExit{})
	}
	var run *regexp.Regexp
	for _, a := range args {
		if pat, ok := strings.CutPrefix(a, "-test.run="); ok {
			run = regexp.MustCompile(pat)
		}
	}
	f.baselines = append(f.baselines, fakeBaseline{pkg: f.bins[bin], args: strings.Join(args, " "), order: order})
	if p := f.pkgs[f.bins[bin]]; p != nil && run != nil {
		var only *fakeTest
		n := 0
		for _, t := range p.tests {
			if run.MatchString(t.name) {
				only, n = t, n+1
			}
		}
		if n == 1 && only.aloneHang {
			// The test hangs. Release the lock while waiting for the limit (ctx), so that other
			// fake runs are not blocked.
			f.mu.Unlock()
			<-ctx.Done()
			f.mu.Lock()
			return 0, fmt.Errorf("%w: exit status 1%w", errBaselineFailed, fakeExit{})
		}
	}
	took := fakeBaselineTime
	if p := f.pkgs[f.bins[bin]]; p != nil {
		ran := map[string]bool{}
		dirty := false
		var selected []*fakeTest
		for _, t := range p.tests {
			if run == nil || run.MatchString(t.name) {
				selected = append(selected, t)
			}
		}
		if run != nil && len(selected) == 1 {
			took = selected[0].runTime() // a run of a single test (the alone check) takes the time of that test
		} else {
			// A run of all tests takes the sum of the times of the tests that set their time in the
			// switch binary (runTook), or fakeBaselineTime if that is longer (in a world where no
			// test sets runTook, it is fakeBaselineTime as before).
			var sum time.Duration
			for _, t := range selected {
				sum += t.runTook
			}
			took = max(took, sum)
		}
		if order != "" {
			for _, t := range selected {
				took += t.sortTime
			}
		}
		for _, t := range selected {
			if f.takeLitter(t) || t.broken || t.baselineBroken || (t.soloBroken || t.alone) && len(selected) == 1 || t.after != "" && ran[t.after] || t.failsIfDirty && dirty ||
				t.wrapBroken && f.wrapped[bin] || t.crowdFails && crowded || slices.Contains(t.brokenIn, order) {
				return 0, fmt.Errorf("%w: exit status 1\n--- FAIL: %s (0.00s)%w", errBaselineFailed, t.name, fakeExit{})
			}
			ran[t.name] = true
			dirty = (dirty || t.dirties) && !t.cleans
		}
	}
	return took, nil
}

func (f *fakeToolchain) binPkg(bin string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bins[bin]
}

// fakeVerdict is the result of running one test with a mutant active.
type fakeVerdict int

const (
	fakePass fakeVerdict = iota
	fakeFail
	fakeHang
)

// fakeInfections is one recording pass of one fake test.
type fakeInfections struct {
	t    *fakeTest
	src  string
	pass int // 1 to 4 (in the order of passOrders)
}

func (r fakeInfections) reachedMap() bool {
	switch {
	case r.t.noMap:
		return false
	case r.t.mapOnly != 0:
		return r.pass == r.t.mapOnly || r.pass > 2
	}
	return true
}

func (r fakeInfections) infects(m instrument.Mutant) bool {
	name := mutantName(m)
	if m.PkgPath != r.src {
		name = m.PkgPath + "." + name
	}
	switch {
	case slices.Contains(r.t.uninfected, name):
		return false
	case slices.Contains(r.t.firstOnly, name):
		return r.pass == 1
	case slices.Contains(r.t.secondOnly, name):
		return r.pass == 2
	case slices.Contains(r.t.orderOnly, name):
		return r.pass > 2
	}
	return true
}

func (r fakeInfections) hits(m instrument.Mutant) int64 {
	if h := r.t.hits[mutantName(m)]; r.pass <= len(h) {
		return h[r.pass-1]
	}
	return 0
}

func (f *fakeToolchain) record(ctx context.Context, bin, _, test, file, order string, _ time.Duration) (infections, time.Duration, error) {
	f.recordStarts.Add(1)
	if f.onRecord != nil {
		f.onRecord(f.binPkg(bin))
	}
	if f.recordErr != nil {
		return nil, 0, f.recordErr
	}
	crowded := f.overlaps()
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if file == "" {
		return nil, 0, fmt.Errorf("no record file")
	}
	src, ok := f.bins[bin]
	if !ok {
		return nil, 0, fmt.Errorf("switch binary was never built: %s", bin)
	}
	key := src + " " + test
	f.records = append(f.records, key)
	if f.recordCalls == nil {
		f.recordCalls = map[string]int{}
	}
	f.recordCalls[key]++
	// The name of the file ends with the index of the pass (runEnv.record). A pass that failed is
	// made again with the same file.
	pass, err := strconv.Atoi(strings.TrimPrefix(filepath.Ext(strings.TrimSuffix(file, ".txt")), "."))
	if err != nil || pass < 0 || pass >= recordPasses || passOrders[pass] != order {
		return nil, 0, fmt.Errorf("pass %d of %s has the map order %q", pass, file, order)
	}
	pass++
	for _, t := range f.pkgs[src].tests {
		if t.name != test {
			continue
		}
		if f.takeLitter(t) || t.recordFail || t.broken || t.alone || t.soloBroken || t.baselineBroken || t.aloneHang || t.recordFailPass == pass || t.wrapBroken && f.wrapped[bin] ||
			t.crowdFails && crowded || slices.Contains(t.brokenIn, order) {
			return nil, t.recordTime(), nil
		}
		took := t.recordTime()
		if order != "" {
			took += t.sortTime
		}
		return fakeInfections{t: t, src: src, pass: pass}, took, nil
	}
	return nil, 0, fmt.Errorf("no such fake test: %s", key)
}

// mutantName returns "function original→replacement", as written in the rules.
func mutantName(m instrument.Mutant) string {
	return m.Scope[strings.LastIndex(m.Scope, " ")+1:] + " " + m.Original + "→" + m.Replacement
}

// takeLitter reports whether something that an earlier launch left behind makes this launch of t fail,
// and cleans it up.
func (f *fakeToolchain) takeLitter(t *fakeTest) bool {
	l := f.litter[t.litters]
	delete(f.litter, t.litters)
	return l
}

// stopped records what t leaves behind when a launch is stopped while it runs.
func (f *fakeToolchain) stopped(t *fakeTest) {
	if t.litters != "" {
		if f.litter == nil {
			f.litter = map[string]bool{}
		}
		f.litter[t.litters] = true
	}
}

// coversFunc reports whether test t of test source src covers function fn of package pkg.
func (t *fakeTest) coversFunc(src, pkg, fn string) bool {
	return pkg == src && slices.Contains(t.covers, fn) || slices.Contains(t.covers, pkg+"."+fn)
}

// verdict returns the result of running test t of test source src with mutant m active.
func (t *fakeTest) verdict(src string, m instrument.Mutant) fakeVerdict {
	fn := m.Scope[strings.LastIndex(m.Scope, " ")+1:]
	name := mutantName(m)
	if m.PkgPath != src {
		name = m.PkgPath + "." + name
	}
	switch {
	case !t.coversFunc(src, m.PkgPath, fn), t.weak:
		return fakePass
	case slices.Contains(t.hang, name):
		return fakeHang
	case slices.Contains(t.survive, name):
		return fakePass
	}
	return fakeFail
}

func (f *fakeToolchain) runMutant(_ context.Context, launch mutantRun) (res launchResult, err error) {
	bin, m, args, timeout := launch.bin, launch.mutant, launch.args, launch.timeout
	crowded := f.overlaps()
	f.mu.Lock()
	defer f.mu.Unlock()
	src, ok := f.bins[bin]
	if !ok {
		return launchResult{}, fmt.Errorf("switch binary was never built: %s", bin)
	}
	p := f.pkgs[src]
	if p == nil {
		return launchResult{}, fmt.Errorf("no such fake package: %s", src)
	}
	var run *regexp.Regexp
	failfast := false
	for _, a := range args {
		switch {
		case a == "-test.failfast":
			failfast = true
		case strings.HasPrefix(a, "-test.run="):
			run = regexp.MustCompile(strings.TrimPrefix(a, "-test.run="))
		default:
			return launchResult{}, fmt.Errorf("unknown argument for the fake test binary: %s", a)
		}
	}
	var selected []*fakeTest
	var names []string
	for _, t := range p.tests {
		if run == nil || run.MatchString(t.name) {
			selected = append(selected, t)
			names = append(names, t.name)
		}
	}
	rec := fakeRun{key: m.Key, name: fmt.Sprintf("%s %d:%s→%s", m.Scope[strings.LastIndex(m.Scope, " ")+1:], m.Pos.Line, m.Original, m.Replacement), src: src, tests: "*", order: launch.order, limit: timeout, hits: launch.hitLimit, hitTime: launch.hitTime, memory: launch.limitMemory}
	if run != nil {
		rec.tests = strings.Join(names, ",")
	}
	for _, r := range slices.Backward(f.runs) {
		if r.key == rec.key && r.src == rec.src && r.tests == rec.tests && r.order == rec.order {
			rec.confirms = r.failed && !r.confirms
			break
		}
	}
	f.runs = append(f.runs, rec)
	defer func(i int) { f.runs[i].failed = res.status == Killed }(len(f.runs) - 1)
	took := fakeRunTime
	for _, t := range selected {
		took += t.runTime()
		if launch.order != "" {
			took += t.sortTime
		}
	}
	if timeout <= took {
		return launchResult{status: Timeout, took: timeout, cpu: timeout}, nil
	}
	// The tests run one at a time, in order. When a test hangs, nothing after it runs.
	killedBy, sub := "", ""
	failed := false
	ran := map[string]bool{}
	dirty := false
	var looped time.Duration // the time of endsAfter of the tests that have run
	name := mutantName(m)
	if m.PkgPath != src {
		name = m.PkgPath + "." + name
	}
	for _, t := range selected {
		v := t.verdict(src, m)
		if slices.Contains(t.failsIn[cmp.Or(launch.order, "natural")], name) || slices.Contains(t.brokenIn, launch.order) {
			v = fakeFail
		}
		if f.mutantCalls == nil {
			f.mutantCalls = map[string]int{}
		}
		calls := src + " " + t.name + " " + name
		f.mutantCalls[calls]++
		n, script := f.mutantCalls[calls], t.script[name]
		littered := (n > len(script) || script[n-1] != 'X') && f.takeLitter(t)
		switch {
		case littered: // below
		case n <= len(script) && script[n-1] == 'S', n > len(script) && crowded && t.crowdWaits:
			f.stopped(t)
			return launchResult{status: Timeout, took: timeout}, nil
		case n <= len(script):
			v = map[byte]fakeVerdict{'P': fakePass, 'F': fakeFail, 'X': fakeFail}[script[n-1]]
		case crowded && t.crowdPasses && v == fakeFail:
			v = fakePass
		case crowded && t.crowdFails:
			v = fakeFail
		}
		if littered {
			v = fakeFail
		}
		if t.after != "" && ran[t.after] || t.failsIfDirty && dirty || (t.soloBroken || t.alone) && len(selected) == 1 || t.wrapBroken && f.wrapped[bin] {
			v = fakeFail // fails regardless of the mutation: order dependency, dirty state, flaky when alone, or wrapping
		}
		if t.hangsIfDirty && dirty {
			v = fakeHang
		}
		if ends, ok := t.endsAfter[name]; ok && v == fakeHang && (launch.hitLimit == 0 || looped+ends < launch.hitTime) && took+ends < timeout {
			looped, took = looped+ends, took+ends
			if v = fakeFail; slices.Contains(t.survive, name) {
				v = fakePass
			}
		}
		ran[t.name] = true
		dirty = (dirty || t.dirties || slices.Contains(t.dirtiesUnder, name)) && !t.cleans
		switch v {
		case fakeHang:
			f.stopped(t)
			if launch.hitLimit > 0 {
				return launchResult{status: Timeout, hitLimit: true, took: launch.hitTime}, nil
			}
			return launchResult{status: Timeout, took: timeout, cpu: timeout}, nil
		case fakeFail:
			if !t.silent {
				killedBy, sub = cmp.Or(killedBy, t.failName, t.name), cmp.Or(sub, t.failSub)
			}
			failed = true
			if failfast {
				return launchResult{status: Killed, failed: killedBy, failedSub: sub, took: took}, nil
			}
		}
	}
	if failed {
		return launchResult{status: Killed, failed: killedBy, failedSub: sub, took: took}, nil
	}
	return launchResult{status: Survived, took: took}, nil
}
