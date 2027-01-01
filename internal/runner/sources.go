package runner

import (
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
	"github.com/ethiner/gomutator/internal/instrument"
)

// testSource is one package whose tests are used (a test source). The coverage, the switch binary,
// and the baseline run are obtained only when needed, and only once per Run (with --cross-package,
// they are reused when evaluating other packages).
type testSource struct {
	path, dir string
	index     int      // used in the names of temporary files
	links     []string // packages loaded for mutation that the test binary links (-coverpkg; in import path order)
	goVersion string   // language version of the module, for a test source that was not loaded (Module.GoVersion of go list)
	code      string   // hash of its own non-test code (without imported packages; with --cross-package and the cache; set by fingerprints)

	cov *coverage.Map // coverage; nil if not measured
	// warnings holds the warnings about tests that failed when run alone in the coverage
	// measurement (and failed the retry too) and about tests that passed the retry
	// (runEnv.measure).
	warnings []string
	// covErr is the error from the coverage build or from listing the tests (tried only once per
	// Run), and covWarning is the warning printed in that case when evaluating other packages.
	covErr     error
	covWarning string
	// rec holds the infection recordings of each test (runEnv.record; only for tests that were
	// recorded; once per Run).
	rec map[string]*testRecord
	// alone holds whether each test passed when run alone with the switch binary and no mutant
	// active (runEnv.checkAlone; only for tests that could not be recorded and for tests used with
	// --no-infection; once per test per Run). aloneTook holds the times of those runs for the tests
	// that passed (switchTook).
	alone     map[string]bool
	aloneTook map[string]time.Duration
	// aloneOrders holds, for the tests in alone that passed, the time of the runs that passed with the map
	// ranges in ascending and descending order, by test and order (only if wraps is set, and for the orders in which
	// no recording passed; orderTook).
	aloneOrders map[string]map[string]time.Duration
	// wraps means that map ranges are wrapped in some package of this run (Instrumenter.HasMapRanges), so the map
	// order can make a difference.
	wraps bool
	bin   string // switch binary; empty if not built
	// mapDrops is the value of builder.mapDrops when bin was built (if it is smaller than the
	// current value, bin still contains map range wrappers that were removed later;
	// unwrapMapRanges).
	mapDrops int
	took     time.Duration // time of running all tests once with no mutant active and nothing else running (if baselined is true)
	// baselined means that the baseline run of all tests passed. baselineErr is the error if it
	// failed (tried only once per Run and not again after that), and baselineWarning is the warning
	// printed in that case when evaluating other packages.
	baselined       bool
	baselineErr     error
	baselineWarning string

	// together holds the map orders in which all tests together have to pass with a mutant active, and togetherTook
	// the longest time that they took in one of them with no mutant active (evaluator.allOrders; not set until
	// needed).
	together     []string
	togetherTook time.Duration

	// batches says for some batches of tests, by the map order and their -test.run pattern, whether they pass with
	// no mutant active (evaluator.passUnmutated).
	batches   map[string]bool
	behaviors map[string]*behavior // tests that did not do the same in every launch (behavior)
}

func (s *testSource) binPath(tmp, kind string) string {
	bin := filepath.Join(tmp, "bin", fmt.Sprintf("s%d.%stest", s.index, kind))
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	return bin
}

// testName returns the test name of the test source s in the form used in Tests and KilledBy of the
// mutants of package pkg: just the name for tests of pkg itself, and "package path.test name" for
// tests of other packages (TestID).
func (s *testSource) testName(pkg, name string) string {
	if s.path == pkg {
		return name
	}
	return s.path + "." + name
}

// TestID returns an element of MutantResult.Tests, or KilledBy, of a mutant in package pkgPath in
// the form "package path.test name". In Tests, tests of the package itself appear by name only and
// tests of other packages (--cross-package) as "package path.test name". Test names (which start
// with Test, Example, or Fuzz) never contain a dot, so the presence of a dot tells them apart.
func TestID(pkgPath, test string) string {
	if strings.Contains(test, ".") {
		return test
	}
	return pkgPath + "." + test
}

// sourceSet holds the test sources of one Run.
type sourceSet struct {
	cross  bool // Config.CrossPackage
	all    bool // full mode (not Config.CrossUncovered; meaningful only if cross is set)
	byPath map[string]*testSource
	sorted []*testSource // in import path order
}

// sourcesFor determines the test sources of this run.
//
// A loaded package is a test source if it has test files used under the current build settings
// (hasTests). It links itself. If cross is set, the loaded packages that its test binary (X.test)
// links are added according to deps of go list. Local packages that match the patterns (Match is
// not empty) but were not loaded (such as packages that contain only test files) also become test
// sources if they have test files and link at least one loaded package.
func sourcesFor(pkgs []*instrument.Package, deps depSums, cross bool) *sourceSet {
	set := &sourceSet{cross: cross, byPath: map[string]*testSource{}}
	loaded := map[string]bool{}
	for _, p := range pkgs {
		loaded[p.PkgPath] = true
	}
	linksOf := func(path string) []string {
		var links []string
		for _, d := range deps.testBins[path] {
			if loaded[d] && d != path {
				links = append(links, d)
			}
		}
		return links
	}
	for _, p := range pkgs {
		if !hasTests(p, deps) {
			continue
		}
		s := &testSource{path: p.PkgPath, dir: p.Dir, links: []string{p.PkgPath}}
		if cross {
			s.links = append(s.links, linksOf(p.PkgPath)...)
		}
		set.byPath[p.PkgPath] = s
	}
	if cross {
		for path, lp := range deps.local {
			if loaded[path] || len(lp.Match) == 0 || len(lp.TestGoFiles)+len(lp.XTestGoFiles) == 0 {
				continue
			}
			links := linksOf(path)
			if len(links) == 0 {
				continue // keeps -coverpkg from being empty; not used to evaluate any mutant
			}
			s := &testSource{path: path, dir: lp.Dir, links: links}
			if lp.Module != nil {
				s.goVersion = lp.Module.GoVersion
			}
			set.byPath[path] = s
		}
	}
	for _, s := range set.byPath {
		sort.Strings(s.links)
		s.links = slices.Compact(s.links)
		set.sorted = append(set.sorted, s)
	}
	sort.Slice(set.sorted, func(i, j int) bool { return set.sorted[i].path < set.sorted[j].path })
	for i, s := range set.sorted {
		s.index = i
	}
	return set
}

// linking returns the test sources used to evaluate the mutants of package pkg: pkg itself first
// and the rest in import path order. If cross is not set, only pkg itself.
func (set *sourceSet) linking(pkg string) []*testSource {
	var out []*testSource
	if s, ok := set.byPath[pkg]; ok {
		out = append(out, s)
	}
	if !set.cross {
		return out
	}
	for _, s := range set.sorted {
		if s.path != pkg && slices.Contains(s.links, pkg) {
			out = append(out, s)
		}
	}
	return out
}

// runUnit is the unit of running one mutant with one test source.
type runUnit struct {
	src *testSource
	// cands holds the tests that may detect the mutant (names without package paths): those that
	// cover its position, or all tests of src if the position does not tell which tests cover it.
	cands []string
	// tests holds the tests that the verdict depends on (Tests and the test hashes): cands, or all
	// tests of src if together is set. all means that it holds all tests of src.
	tests []string
	all   bool
	// pick holds the tests that can be run alone, in the order in which to run them (shortest measured time
	// first) (plan). Several of them are run in one process first (evaluator.nextBatch). It does not
	// include tests that did not infect the mutant in the recordings.
	// picked means that some covering tests were left out because they did not infect the mutant
	// (the Narrowed mark). If pick is empty and together is not set, nothing is run for this test
	// source. The limit is decided for each launch from the tests it runs (runMutants).
	pick   []string
	picked bool
	// uninfected means that no test of the unit infected this mutant in the recordings (plan; also
	// set when fast tests were run because they are never left out; the Uninfected mark).
	uninfected bool
	// together means that cands includes a test that is not known to pass alone (passesAlone). Such
	// a test may depend on others, so it is not in pick. If the tests in pick all pass, all tests of
	// the test source are run together once in one process. This is backed by the baseline run of
	// all tests (with a subset, a set containing only tests that fail alone would fail regardless
	// of the mutation). ranAll means that this was done.
	together, ranAll bool
}

// runTogether sets together, and tests to all tests of the test source, which then all affect the
// verdict.
func (u *runUnit) runTogether() {
	u.tests, u.all, u.together = u.src.cov.Tests, true, true
}

// together returns the paths of the test sources of those of units that run all tests together.
func together(units []runUnit) []string {
	var paths []string
	for _, u := range units {
		if u.together {
			paths = append(paths, u.src.path)
		}
	}
	return paths
}

// failsAlone reports whether the test t failed alone in the coverage measurement, both at first and
// in the retry (coverage.Map.Failed).
func (s *testSource) failsAlone(t string) bool { return slices.Contains(s.cov.Failed, t) }

// passesAlone reports whether there is evidence that the test t passes when run alone with the
// switch binary and no mutant active: both natural-order recording runs, or else the alone check
// (neither is made for a test that fails alone).
func (s *testSource) passesAlone(t string) bool { return s.recordedAlone(t) || s.alone[t] }

// unit returns the unit of running the mutant r with the test source s.
func (r *MutantResult) unit(s *testSource) *runUnit {
	for i := range r.units {
		if r.units[i].src == s {
			return &r.units[i]
		}
	}
	return nil
}

// useUnits sets the units of r to units and determines Tests and AllTests from them. If units is
// empty, the verdict is NoCoverage.
func (r *MutantResult) useUnits(units []runUnit) {
	r.units, r.Tests, r.AllTests = units, nil, len(units) > 0
	for _, u := range units {
		r.AllTests = r.AllTests && u.all
		for _, t := range u.tests {
			r.Tests = append(r.Tests, u.src.testName(r.PkgPath, t))
		}
	}
	if len(units) == 0 {
		r.Status = NoCoverage
	}
}
