//go:build verify

package runner

// This file checks verdicts and the reuse of previous results in every case of a fixed scope. Run
// it before committing a change to how verdicts are decided, how previous results are reused, or
// how they are saved. It is excluded from go test ./... by the build tag verify because the whole
// check takes between half an hour and a little over an hour on a machine with 20 logical CPUs. If
// the machine is busy with something else, a scope in which tests time out may fail because a launch
// starts too late (see slack); run it again to see whether the same violation comes back. To run one
// scope only, add its name (see TestVerifyReuse) to -run, as in -run TestVerifyReuse/contention.
//
//	go test -tags verify -run TestVerifyReuse -count=1 -timeout 180m ./internal/runner
//
// It uses the real fingerprints, sourceSet.linking, testHashesFor, reuseAll, pkgRun.run
// (selectTests, useUnits, runMutants, testLimit, togetherLimit, execTest), cache.Entry.Reusable and
// WithinLimit, snapshotSaver, and cache.SegmentStore. The test binary is a small fake that returns
// results given from outside (pass, fail, slow but finishes, never finishes). On every launch it
// records the mutant and the tests that ran and how far it got (the ledger). In record mode
// (selecting tests by infection) it writes infections given from outside (infects, does not infect,
// only in the first pass, only in the second and later passes, only in the passes that vary the map
// order, recording fails), and records those in the ledger too. Its tests can depend on each other,
// they can behave differently while another launch is running, and a launch that was stopped can leave
// something behind that makes a later one fail, of the same test or of another one. The ledger shows
// that as well. Each test has its own coverage and can be rewritten on its own. The test checks that
// the verdicts and the saved entries are backed by the ledger.
//
// Several tests of a mutant run in one process first, as in a run without --isolate-tests. To check runs with
// it, set GOMUTATOR_VERIFY_ISOLATE=1. This only makes a difference in the worlds in which several tests of a
// test source cover a mutant (state, dependent, contention, leftovers, and unchecked).
//
// Most scopes have two runs, and the saved entries are checked after each. aba, two_writers, candidates,
// unchecked_suppress, and disagree have more, which share a cache directory the way runs on different
// branches do, one after the other or at the same time. The last three check which of the entries with
// different package hashes a run uses (chooseEntry), and which doubts it takes over (openDoubts). The check does not cover what a run does with doubts
// (cache.Entry.Unchecked) that another one saves while it is running (TestRunOtherRunsDoubt), the
// order in which the store reads the segments (TestMergeOrder in internal/cache), how many builds a
// run makes (TestRunBranchABA), how Run counts the mutants of a package (mutantCounts;
// snapshot_test.go), and CompileError. The coverage maps are made by hand and the run of all tests
// with no mutant active is assumed to pass, so it covers neither the coverage measurement
// (TestMeasureFailedCoverage and the other tests in internal/coverage) nor what a stopped launch
// leaves behind for these two (TestRunLitterBaseline). There is only one package with mutants, so
// it covers neither what the evaluation of one package leaves behind for the next one, nor what Run
// saves after each package and what a later run makes of it if the run was canceled
// (resume_test.go). With two mutants, a test also never fails for another reason while something
// that a test of another test source has left behind is still there, so the check does not notice
// if stopped launches are counted for each test source on its own (TestRunLitterOtherPackage does).
// To see whether it catches a deliberate breakage, set GOMUTATOR_VERIFY_FAST=1, which stops at the
// first violation.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/token"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/coverage"
	"github.com/ethiner/gomutator/internal/instrument"
)

const (
	vPkgA = "ex/a"
	vPkgB = "ex/b"
	// Tests are kept in the same form as MutantResult.Tests: B's tests, used to evaluate B's
	// mutants, by name only, and A's tests as "package path.test name".
	vTestA = "ex/a.TestA"
	vTestB = "TestB"
	// vTestBE and vTestBV are tests of B that exist only in the state scope (both cover M0). They
	// allow the form where TestB dirties the state, TestBE cleans it, and TestBV fails when it is
	// dirty (vWorld.dirty).
	vTestBE = "TestBE"
	vTestBV = "TestBV"
	// vTestA0 is a test of A that exists only in worlds where TestA fails when run alone
	// (vWorld.depA). It covers only M1 and passes with every mutant.
	vTestA0 = "ex/a.TestA0"

	// vDefault is the default limit: the value of the real testLimit and togetherLimit when the
	// baseline time and the measured test time are 0 (3×0+5 seconds; for TestB in the fast world,
	// 10 milliseconds, it is 5.03 seconds). The limit of a launch of one test of the other test
	// source (A) also includes 3 times the launch time of the fake test binary in recording and in
	// the alone check (a few milliseconds; switchTook), so it is slightly longer than 5 seconds
	// (for the own test source B that time is capped by T, which is 0, so it is not included). The
	// backing of Timeout compares only the lower side of the limit, so this difference does not
	// matter.
	vDefault = 5 * time.Second
	vShort   = 1000 * time.Millisecond // limit when --timeout is given
	vSlow    = 2500 * time.Millisecond // run time of "slow but finishes": over the --timeout limit, within the default limit
	// vAloneTimeout is the limit of one alone check with no mutant active (to stop failhang, a test
	// that never finishes, early).
	vAloneTimeout = 800 * time.Millisecond
)

// vWorld is the target's source and tests, and the test results, at the time of one run.
//
// Package B (ex/b) has M0 (the comparison in F0, ID 0) and M1 (the comparison in F1, ID 1). The
// test sources are B (TestB) and A (ex/a, TestA; A's code imports B). TestB covers only M0. TestA
// covers M1, and also M0 if A's code is version 0.
type vWorld struct {
	sv0 int // version of F0 (M0's scope)
	tvB int // version of B's test file
	tvA int // version of A's test file
	// tvTestB is the version of the body of TestB, if only that changes (on top of tvB).
	tvTestB int
	// brokenA means that A's tests fail with no mutant active (broken.txt exists in A's directory).
	// With depA, only TestA does, and TestA0 passes when run alone.
	brokenA bool
	acode   int // version of A's non-test code; if 0, A's G calls F0 (TestA covers M0)
	// bver is the version of another function of B (F2, which has no mutants). If 1, TestB does not
	// cover M0, though B's other tests do (this stands for TestB having called F0 through F2). The
	// hash of B's own tests does not include B's code, so only the covered positions change while the
	// content of TestB stays the same. Versions 2 and 3 are like 0, but give other package hashes (the
	// dependent scope uses 2 to change depB and depA without changing the tests).
	bver int
	// Test results: pass, fail, slow (finishes if the limit is extended), hang (never finishes),
	// stall (does not finish in the first launch with the mutant of a run, and passes after that),
	// stallfail (the same, but fails after that), failonce (fails in the first launch, and passes
	// after that).
	out0B, out0A, out1A string
	// Infection in record mode (selecting tests by infection):
	//
	//   - "": infects.
	//   - no: does not infect.
	//   - first: infects only in the first recording pass.
	//   - second: infects only in the second and later passes.
	//   - order: infects only in the passes that vary the map order (GOMUTATOR_MAPORDER is set).
	//   - fail: the recording launch of the test fails.
	//   - fail1: only the first recording pass fails, and the other passes do not infect.
	//   - failhang: recording fails, and the test never finishes when run alone with no mutant
	//     active (the alone check times out).
	//   - asc and desc: of the passes that vary the map order, infects only in the ascending or the
	//     descending one.
	//   - map2: the first natural-order pass does not reach a wrapped map range, only the second
	//     one and the reordered passes do, and it infects only in the reordered passes (the runner
	//     looks at the second pass before it records the reordered ones).
	//   - fail2: only the second natural-order recording pass fails, and the other passes do not
	//     infect.
	//
	// With no, the result of the test is pass (a deterministic test that is not infected also
	// passes with the mutant active). first, second, order, fail1 and the rest stand for
	// nondeterministic tests, so any result is possible.
	inf0B, inf0A, inf1A string
	// fast means that coverage measurement found TestB fast (shorter than fastTestLimit). It runs
	// and is not left out even if recording shows no infection.
	fast bool
	// trio is a world where B has TestBE and TestBV besides TestB (the state scope). All three
	// cover M0, and their results and infections for M0 are outBE, infBE, outBV and infBV. If dirty
	// is set, TestB dirties the state, TestBE cleans it, and TestBV fails when it is dirty,
	// regardless of the mutation (within one launch; it passes alone and when all tests run in
	// declaration order; so only a narrowed set that leaves out TestBE fails).
	trio                       bool
	outBE, outBV, infBE, infBV string
	dirty                      bool
	// depB (only with trio) means that TestBV fails unless TestB ran before it in the same launch,
	// so that it fails when run alone. depA means the same for A: TestA fails unless TestA0 ran
	// before it. The coverage measurement finds such tests (coverage.Map.Failed).
	depB, depA bool
	// pairA means that A has TestA0 even if TestA does not need it, and that TestA0 also covers M0 if
	// TestA does.
	pairA bool
	// crowdA and crowdBV (with trio) say what TestA and TestBV do while another launch is running,
	// as tests that use the same fixed port do:
	//
	//   - fails: the test fails, also when recording and with no mutant active.
	//   - flips: it also passes if it would fail otherwise.
	//   - waits: the test does not finish (only with a mutant active, to save time).
	crowdA, crowdBV string
	// litter, if not empty, means that a test that is stopped leaves a file behind, and that the next
	// test that uses the same file fails because of it and removes it. With own, each test has a file
	// of its own. With shared, all tests of both test sources use the same one.
	litter string
}

// failsAlone reports whether test t fails when run alone with no mutant active because it depends
// on another test.
func (w vWorld) failsAlone(t string) bool {
	return w.depB && t == vTestBV || w.depA && t == vTestA
}

// testsOf returns all tests of the test source of test t.
func (w vWorld) testsOf(t string) []string {
	switch {
	case !strings.HasPrefix(t, vPkgA+"."):
		return w.bTests()
	case w.depA || w.pairA:
		return []string{vTestA0, vTestA}
	}
	return []string{vTestA}
}

// bTests returns B's tests in declaration order.
func (w vWorld) bTests() []string {
	if w.trio {
		return []string{vTestB, vTestBE, vTestBV}
	}
	return []string{vTestB}
}

// outcome is the result of running test t alone with mutant id active (without the effect of shared
// state).
func (w vWorld) outcome(id int, t string) string {
	switch {
	case id == 0 && t == vTestB && w.bver != 1:
		return w.out0B
	case id == 0 && t == vTestBE:
		return w.outBE
	case id == 0 && t == vTestBV:
		return w.outBV
	case id == 0 && t == vTestA:
		return w.out0A
	case id == 1 && t == vTestA:
		return w.out1A
	}
	return "pass"
}

func vMode(m string) string {
	if m == "" {
		return "yes"
	}
	return m
}

// srcFiles returns the files that the fake test binary reads from the directory of a test source:
// tests.txt (test names in declaration order), outcome.txt ("ID result test-name"), infect.txt ("ID
// infection test-name" for record mode) and state.txt (state shared between tests: "dirty name",
// "clean name", "fails name", and "needs name other-name" for a test that fails unless the other one
// ran before it), crowd.txt ("fails name", "flips name", or "waits name"), and litter.txt
// (vWorld.litter, if it is set).
func (w vWorld) srcFiles(dir string, a bool) map[string]string {
	if a {
		files := map[string]string{
			filepath.Join(dir, "tests.txt"):   "TestA\n",
			filepath.Join(dir, "outcome.txt"): fmt.Sprintf("0 %s TestA\n1 %s TestA\n", w.out0A, w.out1A),
			filepath.Join(dir, "infect.txt"):  fmt.Sprintf("0 %s TestA\n1 %s TestA\n", vMode(w.inf0A), vMode(w.inf1A)),
		}
		if w.depA || w.pairA {
			files[filepath.Join(dir, "tests.txt")] = "TestA0\nTestA\n"
			files[filepath.Join(dir, "infect.txt")] += "0 yes TestA0\n1 yes TestA0\n"
		}
		if w.depA {
			files[filepath.Join(dir, "state.txt")] = "needs TestA TestA0\n"
		}
		if w.litter != "" {
			files[filepath.Join(dir, "litter.txt")] = w.litter + "\n"
		}
		if w.brokenA {
			files[filepath.Join(dir, "broken.txt")] = "TestA\n"
		}
		if w.crowdA != "" {
			files[filepath.Join(dir, "crowd.txt")] = w.crowdA + " TestA\n"
		}
		return files
	}
	tests := strings.Join(w.bTests(), "\n") + "\n"
	out := fmt.Sprintf("0 %s TestB\n", w.outcome(0, vTestB))
	inf := fmt.Sprintf("0 %s TestB\n", vMode(w.inf0B))
	if w.trio {
		out += fmt.Sprintf("0 %s TestBE\n0 %s TestBV\n", w.outBE, w.outBV)
		inf += fmt.Sprintf("0 %s TestBE\n0 %s TestBV\n", vMode(w.infBE), vMode(w.infBV))
	}
	files := map[string]string{
		filepath.Join(dir, "tests.txt"):   tests,
		filepath.Join(dir, "outcome.txt"): out,
		filepath.Join(dir, "infect.txt"):  inf,
	}
	state := ""
	if w.dirty {
		state += "dirty TestB\nclean TestBE\nfails TestBV\n"
	}
	if w.depB {
		state += "needs TestBV TestB\n"
	}
	if state != "" {
		files[filepath.Join(dir, "state.txt")] = state
	}
	if w.crowdBV != "" {
		files[filepath.Join(dir, "crowd.txt")] = w.crowdBV + " TestBV\n"
	}
	if w.litter != "" {
		files[filepath.Join(dir, "litter.txt")] = w.litter + "\n"
	}
	return files
}

// truth is the verdict for mutant id when each candidate test runs alone, one at a time (without
// selecting by infection; because the tests run alone, no state is shared between them), and the
// tests that cannot run alone run together with all others. In this world, a test that runs together
// with the others fails only if it also fails by itself with the mutant active. truth is used only
// in worlds where nothing is slow or hangs (timeless).
func (w vWorld) truth(c vConfig, id int) string {
	for _, t := range w.candidates(c, id) {
		if o := w.outcome(id, t); o == "fail" || o == "stallfail" {
			return "Killed"
		}
	}
	return "Survived"
}

// timeless reports whether nothing in the world is slow or hangs.
func (w vWorld) timeless() bool {
	for _, o := range []string{w.out0B, w.out0A, w.out1A, w.outBE, w.outBV} {
		if o == "slow" || o == "hang" {
			return false
		}
	}
	return true
}

// vConfig is the configuration of one run.
type vConfig struct {
	cross bool // --cross-package
	all   bool // --cross-package=all (only with cross)
	short bool // --timeout 1s (false means the default limit)
	only0 bool // evaluate only M0, as with --since
	noInf bool // --no-infection (do not select tests by infection)
	over  bool // there is no time to run contended tests again (recheckFloor)
	one   bool // --parallel 1 (false means 4)
}

func (w vWorld) scopeHash(id int) string {
	if id == 0 {
		return fmt.Sprintf("F0-v%d", w.sv0)
	}
	return "F1"
}

func (w vWorld) sv(id int) int {
	if id == 0 {
		return w.sv0
	}
	return 0
}

// version is the version of a test's content. For A's tests it also includes the version of A's
// non-test code (the hash of A's tests used to evaluate B includes A's own code but not the code of
// the imported B, so the versions of F0 and F2 are not included). Whether A fails with no mutant
// active is not included (the failure is taken to be caused by the environment and is not written
// to any file).
func (w vWorld) version(test string) string {
	switch {
	case strings.HasPrefix(test, vPkgA+"."):
		return fmt.Sprintf("a%d-c%d", w.tvA, w.acode)
	case test == vTestB:
		return fmt.Sprintf("b%d-%d", w.tvB, w.tvTestB)
	}
	return fmt.Sprintf("b%d", w.tvB)
}

// sourceVersion is the version of all tests of the test source of test. The result of a launch that
// runs them together depends on all of them.
func (w vWorld) sourceVersion(test string) string {
	var vs []string
	for _, t := range w.testsOf(test) {
		vs = append(vs, t+" "+w.version(t))
	}
	return strings.Join(vs, ", ")
}

// candidates returns the candidate tests of mutant id: the tests that must be used to evaluate it.
// Tests of a test source that fails with no mutant active are not included. In fast mode
// (--cross-package=uncovered), mutants covered by B's tests are evaluated with B's tests only.
func (w vWorld) candidates(c vConfig, id int) []string {
	var ts []string
	if id == 0 {
		ts = slices.DeleteFunc(w.bTests(), func(t string) bool { return t == vTestB && w.bver == 1 })
	}
	if c.cross && (c.all || len(ts) == 0) {
		if id == 1 && (w.depA || w.pairA) || w.pairA && w.acode == 0 {
			ts = append(ts, vTestA0)
		}
		if !w.brokenA && (id == 1 || w.acode == 0) {
			ts = append(ts, vTestA)
		}
	}
	return ts
}

func (w vWorld) String() string {
	a := fmt.Sprintf("A's tests (version %d) pass with no mutant active", w.tvA)
	if w.brokenA {
		a = fmt.Sprintf("A's tests (version %d) fail with no mutant active", w.tvA)
	}
	g := "A's code calls F0"
	if w.acode != 0 {
		g = "A's code does not call F0"
	}
	tb := "TestB covers M0"
	if w.bver == 1 {
		tb = "TestB does not cover M0"
	}
	inf := ""
	if w.inf0B != "" || w.inf0A != "" || w.inf1A != "" {
		mode := func(m string) string {
			if m == "" {
				return "yes"
			}
			return m
		}
		inf = fmt.Sprintf(". Infection: M0 %s with TestB, %s with TestA; M1 %s with TestA", mode(w.inf0B), mode(w.inf0A), mode(w.inf1A))
	}
	if w.trio {
		inf += fmt.Sprintf(". M0: %s with TestBE (infection %s), %s with TestBV (infection %s)", w.outBE, vMode(w.infBE), w.outBV, vMode(w.infBV))
		if w.dirty {
			inf += ". TestB dirties the state, TestBE cleans it, TestBV fails when it is dirty"
		}
	}
	if w.depB {
		inf += ". TestBV fails unless TestB ran before it"
	}
	if w.depA {
		inf += ". TestA fails unless TestA0 ran before it"
	}
	if w.pairA {
		inf += ". TestA0 covers what TestA does"
	}
	switch w.litter {
	case "own":
		inf += ". A test that is stopped leaves a file behind that makes its next launch fail"
	case "shared":
		inf += ". A test that is stopped leaves a file behind that makes the next launch of any test fail"
	}
	if w.crowdBV != "" {
		inf += fmt.Sprintf(". TestBV %s while another launch is running", w.crowdBV)
	}
	if w.crowdA != "" {
		inf += fmt.Sprintf(". TestA %s while another launch is running", w.crowdA)
	}
	if w.fast {
		inf += ". TestB is fast (it runs even if recording shows no infection)"
	}
	return fmt.Sprintf("F0 version %d, F2 version %d, B's tests version %d (TestB %d), %s, %s, %s. M0: %s with TestB, %s with TestA. M1: %s with TestA%s",
		w.sv0, w.bver, w.tvB, w.tvTestB, tb, a, g, w.out0B, w.out0A, w.out1A, inf)
}

func (c vConfig) String() string {
	var parts []string
	if c.cross && c.all {
		parts = append(parts, "--cross-package")
	} else if c.cross {
		parts = append(parts, "--cross-package=uncovered")
	}
	if c.short {
		parts = append(parts, "--timeout 1s")
	}
	if c.only0 {
		parts = append(parts, "M0 only")
	}
	if c.noInf {
		parts = append(parts, "--no-infection")
	}
	if c.over {
		parts = append(parts, "no time to run contended tests again")
	}
	if c.one {
		parts = append(parts, "--parallel 1")
	}
	if len(parts) == 0 {
		return "no flags"
	}
	return strings.Join(parts, ", ")
}

func (c vConfig) limit() time.Duration {
	if c.short {
		return vShort
	}
	return vDefault
}

// vExec is one line of the ledger: the run of one test in one launch of the fake test binary (a
// launch that runs all tests together gives one line per test).
type vExec struct {
	id, sv  int
	test    string // test ID
	version string // of the test, or of all tests of its test source if the launch ran them together
	result  string // pass, fail, timeout (killed before it finished)
	ran     time.Duration
	// alone means that the launch did not run all tests together: -test.run selected exactly one test, or
	// those in batch, which is empty otherwise. Of a batch that did not pass, only the test that failed or
	// did not finish has a line (readLogs), because a pass in it says nothing. base means a launch with
	// no mutant active (an alone check); its id is -1. cov (with alone and base) means that the test
	// failed alone in the coverage measurement (added by vHarness.run, because the coverage maps are
	// made by hand).
	alone, base, cov bool
	batch            string
	// loud means that another launch was running at some point during this one. littered means that the
	// test failed because of what an earlier launch that was stopped had left behind.
	loud, littered bool
	// rec means a launch in record mode (no mutant active). Then sv0 is the version of F0 in that
	// run, and infected holds the IDs of the mutants that were written (infected). step is the
	// number of the run that the launch belongs to (set by check). reordered means a recording pass
	// that varies the map order (GOMUTATOR_MAPORDER is set), and order is that order (asc or desc).
	// maps means that the recording pass reached a wrapped map range (the map line of the fake
	// binary).
	rec, reordered, maps bool
	order                string
	sv0                  int
	infected             []int
	step                 int
}

// vFake is the fake test binary. It runs the tests of tests.txt in the working directory that match
// -test.run, in declaration order. outcome.txt (lines of "ID result test-name") decides the results
// and state.txt the state shared between tests. It writes one log per launch to the working
// directory (the start, for each test its start, its progress every 20ms and its result, and the
// end). In record mode it writes the infections of infect.txt (lines of "ID infection test-name").
// If GOMUTATOR_VERIFY_STALL is start, an alone check (a launch that runs exactly one test with no
// mutant active) stalls for 1 second after it creates the log and before it writes the first line.
// If it is end, an alone check that passes stalls for 1 second after it writes the last line of the
// log and before it exits (both stand for a stall of the machine's file operations;
// TestVerifyReuseAloneStall). Appending a test name, as in "start TestBE", stalls only the alone
// check of that test.
//
// A launch that selects a test of crowd.txt waits for up to 150 milliseconds until there are two
// files in the directory busy, next to the working directory. There is one for each running launch
// (vToolchain).
//
// If litter.txt exists, a test that never finishes first creates a file: litter-NAME, or, if
// litter.txt says shared, the file litter next to the working directory. A test that finds its file
// removes it, writes a line l to the log, and fails.
const vFake = `package main

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

func lines(name string) [][]string {
	data, _ := os.ReadFile(name)
	var out [][]string
	for _, line := range strings.Split(string(data), "\n") {
		if f := strings.Fields(line); len(f) > 0 {
			out = append(out, f)
		}
	}
	return out
}

// crowds returns what the selected tests do because another launch is running now. It is empty if none is.
func crowds(selected []string) map[string]string {
	crowd := map[string]string{}
	for _, f := range lines("crowd.txt") {
		for _, t := range selected {
			if t == f[1] && (f[0] != "waits" || os.Getenv("GOMUTATOR_ACTIVE") != "") {
				crowd[t] = f[0]
			}
		}
	}
	for i := 0; i < 15 && len(crowd) > 0; i++ {
		if es, _ := os.ReadDir("../busy"); len(es) > 1 {
			return crowd
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil
}

func main() {
	id := os.Getenv("GOMUTATOR_ACTIVE")
	run := "*"
	failfast := false
	for _, a := range os.Args[1:] {
		if v, ok := strings.CutPrefix(a, "-test.run="); ok {
			run = v
		}
		if a == "-test.failfast" {
			failfast = true
		}
	}
	var selected []string
	for _, f := range lines("tests.txt") {
		if run == "*" || regexp.MustCompile(run).MatchString(f[0]) {
			selected = append(selected, f[0])
		}
	}
	// The tests in broken.txt fail with no mutant active (when recording and when run with no mutant active).
	broken := map[string]bool{}
	for _, f := range lines("broken.txt") {
		broken[f[0]] = true
	}
	// needs maps a test to the one that must have run before it in the same launch.
	state, needs := map[string]string{}, map[string]string{}
	for _, f := range lines("state.txt") {
		switch {
		case len(f) == 2:
			state[f[0]] = f[1]
		case len(f) == 3 && f[0] == "needs":
			needs[f[1]] = f[2]
		}
	}
	if rec := os.Getenv("GOMUTATOR_RECORD"); rec != "" {
		record(rec, selected, len(selected) == 1 && (broken[selected[0]] || needs[selected[0]] != ""))
		return
	}
	outcomes := map[string]string{}
	for _, f := range lines("outcome.txt") {
		if len(f) == 3 && f[0] == id {
			outcomes[f[2]] = f[1]
		}
	}
	// A failhang test never finishes when it runs alone with no mutant active (the alone check times out).
	if id == "" && len(selected) == 1 {
		for _, f := range lines("infect.txt") {
			if len(f) == 3 && f[1] == "failhang" && f[2] == selected[0] {
				outcomes[selected[0]] = "hang"
			}
		}
	}
	log, err := os.Create(fmt.Sprintf("x-%d-%d.log", os.Getpid(), time.Now().UnixNano()))
	if err != nil {
		os.Exit(3)
	}
	stall := ""
	if id == "" && run != "*" && len(selected) == 1 {
		pos, only, _ := strings.Cut(os.Getenv("GOMUTATOR_VERIFY_STALL"), " ")
		if only == "" || only == selected[0] {
			stall = pos
		}
	}
	if stall == "start" {
		time.Sleep(time.Second)
	}
	fmt.Fprintf(log, "start %s %s\n", id, run)
	crowd := crowds(selected)
	dirty, failed := false, false
	litter := "" // what the files that tests leave behind have in common ("" if they leave none)
	for _, f := range lines("litter.txt") {
		litter = f[0]
	}
	ran := map[string]bool{}
	for _, t := range selected {
		fmt.Fprintf(log, "b %s\n", t)
		outcome := outcomes[t]
		start := time.Now()
		var sleep time.Duration
		switch outcome {
		case "slow":
			sleep = SLOWMS * time.Millisecond
		case "hang":
			sleep = time.Hour
		case "stall", "stallfail", "failonce":
			first := false
			if f, err := os.OpenFile("stall-"+id+"-"+t+".mark", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644); err == nil {
				f.Close()
				first = true
			}
			switch {
			case outcome == "failonce" && !first, outcome == "stall":
				outcome = "pass"
			default:
				outcome = "fail"
			}
			if first && outcomes[t] != "failonce" {
				sleep = time.Hour
			}
		}
		if crowd[t] == "waits" {
			sleep = time.Hour
		}
		left := "litter-" + t
		if litter == "shared" {
			left = "../litter"
		}
		littered := litter != "" && os.Remove(left) == nil
		if littered {
			fmt.Fprintln(log, "l")
			sleep = 0
		}
		if litter != "" && sleep == time.Hour {
			os.WriteFile(left, nil, 0o644)
		}
		for time.Since(start) < sleep {
			time.Sleep(20 * time.Millisecond)
			fmt.Fprintf(log, "h %d\n", time.Since(start).Milliseconds())
		}
		res := "pass"
		if outcome == "fail" || littered || t == state["fails"] && dirty || needs[t] != "" && !ran[needs[t]] || broken[t] && id == "" {
			res = "fail"
		}
		switch {
		case crowd[t] == "flips" && res == "fail":
			res = "pass"
		case crowd[t] != "":
			res = "fail"
		}
		ran[t] = true
		if t == state["dirty"] {
			dirty = true
		}
		if t == state["clean"] {
			dirty = false
		}
		fmt.Fprintf(log, "t %s %s\n", t, res)
		if res == "fail" {
			fmt.Printf("--- FAIL: %s (0.00s)\n", t)
			failed = true
			if failfast {
				break
			}
		}
	}
	if failed {
		fmt.Fprintln(log, "end fail")
		log.Close()
		os.Exit(1)
	}
	fmt.Fprintln(log, "end pass")
	if stall == "end" {
		time.Sleep(time.Second)
	}
	log.Close()
}

// record is record mode (one test). It writes the infections of that test in infect.txt to rec. This is the first
// recording of the run if it is the one that creates the marker file of the test.
func record(rec string, selected []string, broken bool) {
	if len(selected) != 1 {
		os.Exit(4)
	}
	test := selected[0]
	if broken {
		fmt.Println("--- FAIL: " + test + " (0.00s)")
		os.Exit(1)
	}
	first := false
	if f, err := os.OpenFile("recpass-"+test+".mark", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644); err == nil {
		f.Close()
		first = true
	}
	log, err := os.Create(fmt.Sprintf("x-%d-%d.log", os.Getpid(), time.Now().UnixNano()))
	if err != nil {
		os.Exit(3)
	}
	defer log.Close()
	order := os.Getenv("GOMUTATOR_MAPORDER")
	if order == "" {
		order = "-"
	}
	fmt.Fprintf(log, "rec %s %s\n", test, order)
	if crowds(selected) != nil {
		fmt.Println("--- FAIL: " + test + " (0.00s)")
		fmt.Fprintln(log, "end fail")
		log.Close()
		os.Exit(1)
	}
	var ids []string
	maps := false
	for _, f := range lines("infect.txt") {
		if len(f) != 3 || f[2] != test {
			continue
		}
		// Every mode but no counts as reaching a wrapped map range (order infects only in reordered passes, so it must
		// reach one: the runner skips those passes for tests that do not). map2 reaches one only in the second natural-order
		// pass and the reordered passes, not in the first pass. first is false in reordered passes: they come after it.
		reordered := os.Getenv("GOMUTATOR_MAPORDER") != ""
		if f[1] != "no" && (f[1] != "map2" || !first) {
			maps = true
		}
		switch f[1] {
		case "asc", "desc":
			if os.Getenv("GOMUTATOR_MAPORDER") == f[1] {
				ids = append(ids, f[0])
			}
		case "map2":
			if reordered {
				ids = append(ids, f[0])
			}
		case "fail2":
			if !first && !reordered {
				fmt.Println("--- FAIL: " + test + " (0.00s)")
				fmt.Fprintln(log, "end fail")
				log.Close()
				os.Exit(1)
			}
		case "yes":
			ids = append(ids, f[0])
		case "first":
			if first {
				ids = append(ids, f[0])
			}
		case "second":
			if !first {
				ids = append(ids, f[0])
			}
		case "order":
			if os.Getenv("GOMUTATOR_MAPORDER") != "" {
				ids = append(ids, f[0])
			}
		case "fail", "failhang":
			fmt.Println("--- FAIL: " + test + " (0.00s)")
			fmt.Fprintln(log, "end fail")
			log.Close()
			os.Exit(1)
		case "fail1":
			if first {
				fmt.Println("--- FAIL: " + test + " (0.00s)")
				fmt.Fprintln(log, "end fail")
				log.Close()
				os.Exit(1)
		}
		}
	}
	out, err := os.OpenFile(rec, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		os.Exit(3)
	}
	for _, x := range ids {
		fmt.Fprintln(out, x)
		fmt.Fprintf(log, "inf %s\n", x)
	}
	if maps {
		fmt.Fprintln(out, "map")
		fmt.Fprintln(log, "map")
	}
	out.Close()
	fmt.Fprintln(log, "end pass")
}
`

// vHarness holds the loaded packages and the fake test binary.
type vHarness struct {
	root string
	fake string
	mu   sync.Mutex
	pkgs map[[3]int][]*instrument.Package // (version of F0, version of A's code, version of F2) -> loaded packages
	dirs map[[3]int]string
	n    int
}

func newVHarness(t *testing.T) *vHarness {
	root := t.TempDir()
	h := &vHarness{root: root, pkgs: map[[3]int][]*instrument.Package{}, dirs: map[[3]int]string{}}
	src := filepath.Join(root, "fake")
	writeModule(t, src, map[string]string{
		"go.mod":  "module fake\n\ngo 1.22\n",
		"main.go": strings.Replace(vFake, "SLOWMS", strconv.FormatInt(vSlow.Milliseconds(), 10), 1),
	})
	h.fake = filepath.Join(root, "fake.test")
	if runtime.GOOS == "windows" {
		h.fake += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", h.fake, ".")
	cmd.Dir = src
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to build the fake test binary: %v\n%s", err, out)
	}
	for sv0 := 0; sv0 < 2; sv0++ {
		for acode := 0; acode < 2; acode++ {
			for bver := 0; bver < 4; bver++ {
				dir := filepath.Join(root, fmt.Sprintf("src-%d-%d-%d", sv0, acode, bver))
				g := "return b.F0(x) && b.F1(x)"
				if acode != 0 {
					g = "return b.F1(x)"
				}
				writeModule(t, dir, map[string]string{
					"go.mod": "module ex\n\ngo 1.22\n",
					// Line 3 is F0 (M0) and line 4 is F1 (M1).
					"b/b.go": fmt.Sprintf("package b\n\nfunc F0(x int) bool { return x > %d }\nfunc F1(x int) bool { return x < 9 }\nfunc F2() int { return %d }\n", sv0, bver),
					"a/a.go": fmt.Sprintf("package a\n\nimport \"ex/b\"\n\nfunc G(x int) bool { %s }\n", g),
				})
				pkgs, err := instrument.Load(dir, []string{"./..."})
				if err != nil {
					t.Fatal(err)
				}
				h.pkgs[[3]int{sv0, acode, bver}] = pkgs
				h.dirs[[3]int{sv0, acode, bver}] = dir
			}
		}
	}
	return h
}

func (h *vHarness) newDir() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.n++
	return filepath.Join(h.root, "run", strconv.Itoa(h.n))
}

func (h *vHarness) mutants(w vWorld) []instrument.Mutant {
	file := filepath.Join(h.dirs[[3]int{w.sv0, w.acode, w.bver}], "b", "b.go")
	var ms []instrument.Mutant
	for id := 0; id < 2; id++ {
		ms = append(ms, instrument.Mutant{
			ID: id, Site: id, Key: vKey(id), ScopeHash: w.scopeHash(id), PkgPath: vPkgB, File: file,
			Pos: token.Position{Filename: file, Line: 3 + id, Column: 30}, StartLine: 3 + id, EndLine: 3 + id,
		})
	}
	return ms
}

func covBlock(line, count int) coverage.Block {
	return coverage.Block{File: "ex/b/b.go", StartLine: line, StartCol: 1, EndLine: line, EndCol: 80, NumStmt: 1, Count: count}
}

// vRun is the result of one run.
type vRun struct {
	results []MutantResult
	fp      string
	cache   vFiles // the cache directory after the run
	execs   []vExec
	// stage1 means that all results were reused in stage 1. launches is Report.TestRuns.
	stage1   bool
	launches int
	// known holds the tests that the run had to check again because of what the store said before it
	// (vDoubts; verdict.known), by mutant that it evaluated. marked holds those that it took for such
	// tests (markUnchecked).
	known  map[int][]string
	marked []string
	// saved holds the entries that the next run finds for the hash fp.
	saved *cache.Package
}

// vDoubts returns the tests whose passes with mutant id are still in doubt according to prev: those that an
// entry with any package hash and any ScopeHash, replaced or not, names as Unchecked, unless a newer entry shows that a run has
// settled what the test does with the mutant: a Survived without doubts that is based on the test, or a Killed
// by the test. An entry of the seed does not count as newer than one of the store's own directory. This is
// openDoubts, written once more, so that a mistake in one of the two is noticed (TestVerifyReuseDoubts).
func vDoubts(prev []cache.FPCandidate, id int) []string {
	open := map[string]bool{}
	var all []cache.CandidateEntry
	for _, c := range prev {
		if e, ok := c.Mutants[vKey(id)]; ok {
			all = append(all, e)
		}
		all = append(all, c.Doubts[vKey(id)]...)
	}
	for _, doubt := range all {
		for _, t := range doubt.Unchecked {
			settled := false
			for _, e := range all {
				if e.Compare(doubt) <= 0 || e.Seed && !doubt.Seed {
					continue
				}
				passed := e.Status == "Survived" && len(e.Unchecked) == 0 && slices.Contains(e.Tests, t)
				if passed || e.Status == "Killed" && e.KilledBy == t {
					settled = true
				}
			}
			if !settled {
				open[t] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(open))
}

// vFiles holds the contents of the files in a directory by their paths relative to it.
type vFiles map[string][]byte

func readFiles(dir string) (vFiles, error) {
	files := vFiles{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		files[rel], err = os.ReadFile(path)
		return err
	})
	return files, err
}

// write writes the files to dir, which it creates, in the order of their paths.
func (f vFiles) write(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, rel := range slices.Sorted(maps.Keys(f)) {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, f[rel], 0o644); err != nil {
			return err
		}
	}
	return nil
}

// openStore opens the store in dir with the environment that all runs use.
func openStore(dir, seedDir string) *cache.SegmentStore {
	return cache.OpenSegments(dir, seedDir, "env")
}

// vKey returns the key of mutant id.
func vKey(id int) string { return fmt.Sprintf("k%d", id) }

// run performs one run with w and c, following stage 1, stage 2 and the saving of Run in runner.go
// (the part for one package, copied by hand: the loop over packages with reuseAll and pkgRun, the
// calls to the store and to snapshotSaver, and clearing Uninfected for --no-infection; when that part
// of Run changes, change this too). prev holds the files of the cache directory, which may be none. The run
// works on a copy of them.
func (h *vHarness) run(w vWorld, c vConfig, prev vFiles) (*vRun, error) {
	return h.runSeeded(w, c, prev, nil)
}

// runSeeded is run with a second cache directory with the files seed, which the run only reads
// (Config.CacheSeedDir). There is none if seed is nil.
func (h *vHarness) runSeeded(w vWorld, c vConfig, prev, seed vFiles) (*vRun, error) {
	dir := h.newDir()
	dirB, dirA := filepath.Join(dir, "b"), filepath.Join(dir, "a")
	var bTest strings.Builder
	fmt.Fprintf(&bTest, "package b\n\nimport \"testing\"\n")
	for _, t := range w.bTests() {
		fmt.Fprintf(&bTest, "\nfunc %s(t *testing.T) { _ = %q }\n", t, w.version(t))
	}
	var aTest strings.Builder
	fmt.Fprintf(&aTest, "package a\n\nimport \"testing\"\n")
	for _, t := range w.testsOf(vTestA) {
		fmt.Fprintf(&aTest, "\nfunc %s(t *testing.T) { _ = %d }\n", strings.TrimPrefix(t, vPkgA+"."), w.tvA)
	}
	files := map[string]string{
		filepath.Join(dirB, "b_test.go"): bTest.String(),
		filepath.Join(dirA, "a_test.go"): aTest.String(),
	}
	maps.Copy(files, w.srcFiles(dirB, false))
	maps.Copy(files, w.srcFiles(dirA, true))
	for p, s := range files {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			return nil, err
		}
	}
	cacheDir := filepath.Join(dir, "cache")
	if err := prev.write(cacheDir); err != nil {
		return nil, err
	}
	seedDir := ""
	if seed != nil {
		seedDir = filepath.Join(dir, "seed")
		if err := seed.write(seedDir); err != nil {
			return nil, err
		}
	}

	// The loaded packages are shared between runs, so point the directory of a copy at this run's
	// test files (fingerprints reads the test hashes from the package directory).
	var pkgs []*instrument.Package
	var pkgB *instrument.Package
	for _, p := range h.pkgs[[3]int{w.sv0, w.acode, w.bver}] {
		q := *p
		switch q.PkgPath {
		case vPkgB:
			q.Dir, pkgB = dirB, &q
		case vPkgA:
			q.Dir = dirA
		}
		pkgs = append(pkgs, &q)
	}
	mutants := h.mutants(w)
	sb := &testSource{path: vPkgB, dir: dirB, index: 0, links: []string{vPkgB}}
	sa := &testSource{path: vPkgA, dir: dirA, index: 1, links: []string{vPkgA}}
	if c.cross {
		sa.links = []string{vPkgA, vPkgB} // A's test binary links B
	}
	// This stands in for sourcesFor (go list is not used).
	sources := &sourceSet{cross: c.cross, all: c.all, byPath: map[string]*testSource{vPkgA: sa, vPkgB: sb}, sorted: []*testSource{sa, sb}}
	fps, testHashes, err := fingerprints(depSums{}, pkgs, "env", sources)
	if err != nil {
		return nil, err
	}
	// Set the coverage (in place of runEnv.measure), the switch binary and the baseline run (in
	// place of builder.build and runEnv.baseline) beforehand.
	covA0, covPair0 := 0, 0
	if w.acode == 0 {
		covA0 = 1
		if w.pairA {
			covPair0 = 1
		}
	}
	bProfiles := map[string][]coverage.Block{}
	for _, t := range w.bTests() {
		bProfiles[t] = []coverage.Block{covBlock(3, 1), covBlock(4, 0)}
	}
	if w.bver == 1 {
		bProfiles[vTestB][0].Count = 0
	}
	sb.cov = coverage.NewMap(w.bTests(), bProfiles)
	if w.fast {
		sb.cov.Durations = map[string]time.Duration{vTestB: 10 * time.Millisecond}
	}
	if w.depB {
		sb.cov.Failed = []string{vTestBV}
	}
	var aTests []string
	for _, t := range w.testsOf(vTestA) {
		aTests = append(aTests, strings.TrimPrefix(t, vPkgA+"."))
	}
	sa.cov = coverage.NewMap(aTests, map[string][]coverage.Block{
		"TestA0": {covBlock(3, covPair0), covBlock(4, 1)}, "TestA": {covBlock(3, covA0), covBlock(4, 1)}})
	if w.depA {
		sa.cov.Failed = []string{"TestA"}
	}
	sb.bin, sb.baselined = h.fake, true
	sa.bin = h.fake
	if w.brokenA {
		sa.baselineErr = fmt.Errorf("%s: %w", vPkgA, errBaselineFailed)
		sa.baselineWarning = baselineFailureWarning(vPkgA, "TestA")
	} else {
		sa.baselined = true
	}

	before := openStore(cacheDir, seedDir).Candidates(vPkgB, fps[vPkgB])
	store := openStore(cacheDir, seedDir)
	selected := mutants
	if c.only0 {
		selected = mutants[:1]
	}
	counts := map[string]int{vPkgB: len(mutants)}
	cfg := Config{Parallel: 4, CrossPackage: c.cross, CrossUncovered: c.cross && !c.all, NoInfection: c.noInf, IsolateTests: os.Getenv("GOMUTATOR_VERIFY_ISOLATE") != "", aloneTimeout: vAloneTimeout}
	if c.short {
		cfg.Timeout = vShort
	}
	if c.over {
		cfg.recheckFloor = -time.Hour
	}
	if c.one {
		cfg.Parallel = 1
	}
	b := &builder{excluded: map[int]string{}}
	tc := &vToolchain{}
	if w.crowdA != "" || w.crowdBV != "" {
		tc.busy = filepath.Join(dir, "busy")
		if err := os.MkdirAll(tc.busy, 0o755); err != nil {
			return nil, err
		}
	}
	rep := &Report{}
	env := &runEnv{cfg: cfg, dir: dir, tmp: dir, rep: rep, b: b, tc: tc}
	saver := &snapshotSaver{cache: runCache{store: store, fps: fps, testHashes: testHashes}, rep: rep, b: b, counts: counts}
	done := false
	if prev := store.Current(vPkgB, fps[vPkgB]); prev != nil {
		var results []MutantResult
		if results, done = reuseAll(selected, prev, b.excluded, fps[vPkgB], cfg.Timeout, cfg.NoInfection); done {
			saver.reused(vPkgB, results, prev)
		}
	}
	if !done {
		linking := sources.linking(vPkgB)
		pr := pkgRun{env: env, p: pkgB, sources: linking, mutants: selected, prev: store.Candidates(vPkgB, fps[vPkgB]), testHashes: testHashesFor(testHashes, vPkgB, linking)}
		results, warnings, err := pr.run(context.Background())
		if err != nil {
			return nil, err
		}
		saver.evaluated(vPkgB, results, warnings, pr.dropped)
	}
	if saver.save(); saver.saveErr != nil {
		return nil, saver.saveErr
	}
	results := rep.Results
	known := map[int][]string{}
	for _, r := range results {
		if !r.Reused {
			known[r.ID] = vDoubts(before, r.ID)
		}
	}
	var marked []string
	for _, s := range []*testSource{sa, sb} {
		for t, b := range s.behaviors {
			if b.wasUnchecked {
				marked = append(marked, s.testName(vPkgB, t))
			}
		}
	}
	if c.noInf {
		for i := range results {
			results[i].Uninfected = false
		}
	}
	after, err := readFiles(cacheDir)
	if err != nil {
		return nil, err
	}
	ledgerDirs := map[string]string{dirB: "", dirA: vPkgA + "."}
	logs, err := readLogs(w, ledgerDirs)
	if err != nil {
		return nil, err
	}
	execs, err := tc.ledger(w, ledgerDirs, logs)
	if err != nil {
		return nil, err
	}
	for _, t := range []string{vTestBV, vTestA} {
		if !done && w.failsAlone(t) {
			execs = append(execs, vExec{id: -1, test: t, version: w.version(t), result: "fail", base: true, alone: true, cov: true})
		}
	}
	return &vRun{results: results, fp: fps[vPkgB], cache: after, execs: execs, stage1: done, launches: rep.TestRuns,
		known: known, marked: marked, saved: openStore(cacheDir, "").Current(vPkgB, fps[vPkgB])}, nil
}

// vLog is what one launch of the fake test binary wrote to its log.
type vLog struct {
	dir   string    // working directory
	at    time.Time // when the log was created
	id    int       // active mutant; -1 if none
	test  string    // the tests selected by -test.run (selectedTest)
	rec   bool      // record mode
	order string    // map order in record mode; - for the natural order
	execs []vExec
}

// readLogs reads the logs that the fake test binary wrote to dirs (directory -> prefix of the test
// IDs of that test source). It leaves out the logs without a first line.
func readLogs(w vWorld, dirs map[string]string) ([]vLog, error) {
	var logs []vLog
	for dir, prefix := range dirs {
		files, err := filepath.Glob(filepath.Join(dir, "x-*.log"))
		if err != nil {
			return nil, err
		}
		for _, p := range files {
			data, err := os.ReadFile(p)
			if err != nil {
				return nil, err
			}
			_, at, _ := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), "x-"), ".log"), "-")
			ns, err := strconv.ParseInt(at, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", p, err)
			}
			l := vLog{dir: dir, at: time.Unix(0, ns), id: -1}
			// cur returns the line of the test that is running.
			cur := func() *vExec { return &l.execs[len(l.execs)-1] }
			for _, line := range strings.Split(string(data), "\n") {
				f := strings.Fields(line)
				switch {
				case len(f) == 3 && f[0] == "rec":
					l.test, l.rec, l.order = f[1], true, f[2]
					l.execs = []vExec{{id: -1, test: prefix + f[1], version: w.version(prefix + f[1]), result: "timeout",
						rec: true, reordered: f[2] != "-", order: f[2], sv0: w.sv0}}
				case len(f) == 1 && f[0] == "map" && l.rec:
					cur().maps = true
				case len(f) == 2 && f[0] == "inf" && l.rec:
					x, err := strconv.Atoi(f[1])
					if err != nil {
						return nil, fmt.Errorf("%s: %q", p, line)
					}
					cur().infected = append(cur().infected, x)
				case len(f) == 2 && f[0] == "end" && l.rec:
					cur().result = f[1]
				case len(f) >= 2 && f[0] == "start":
					if len(f) == 3 {
						if l.id, err = strconv.Atoi(f[1]); err != nil {
							return nil, fmt.Errorf("%s: %q", p, line)
						}
					}
					if l.test = selectedTest([]string{"-test.run=" + f[len(f)-1]}); l.test == "" {
						return nil, fmt.Errorf("%s: unexpected -test.run in %q", p, line)
					}
				case len(f) == 2 && f[0] == "b":
					e := vExec{id: l.id, test: prefix + f[1], version: w.version(prefix + f[1]), result: "timeout", alone: l.test != "*", base: l.id < 0}
					if isBatch(l.test) {
						e.batch = l.test
					}
					if l.id >= 0 {
						e.sv = w.sv(l.id)
					}
					if !e.alone {
						e.version = w.sourceVersion(e.test)
					}
					l.execs = append(l.execs, e)
				case len(f) == 1 && f[0] == "l" && len(l.execs) > 0:
					cur().littered = true
				case len(f) == 2 && f[0] == "h" && len(l.execs) > 0:
					if ms, err := strconv.Atoi(f[1]); err == nil {
						cur().ran = time.Duration(ms) * time.Millisecond
					}
				case len(f) == 3 && f[0] == "t" && len(l.execs) > 0:
					cur().result = f[2]
				}
			}
			if n := len(l.execs); n > 0 && l.execs[n-1].result != "pass" && isBatch(l.test) {
				l.execs = l.execs[n-1:]
			}
			if l.test != "" {
				logs = append(logs, l)
			}
		}
	}
	return logs, nil
}

// selectedTest returns the tests that the arguments args of a test binary select: * for all of them, or their
// names with | in between. It returns an empty string for a -test.run that the runner never uses.
func selectedTest(args []string) string {
	pat := "*"
	for _, a := range args {
		if p, ok := strings.CutPrefix(a, "-test.run="); ok {
			pat = p
		}
	}
	if pat == "*" {
		return pat
	}
	tests, ok1 := strings.CutPrefix(pat, "^(")
	tests, ok2 := strings.CutSuffix(tests, ")$")
	if !ok1 || !ok2 {
		return ""
	}
	return tests
}

// isBatch reports whether tests, a result of selectedTest, are several tests, but not simply all of them.
func isBatch(tests string) bool { return strings.Contains(tests, "|") }

// vToolchain is the real toolchain, except that it remembers every launch of the fake test binary:
// what it ran, when it started and ended, whether another one was running at some point in between
// (loud), and whether it was killed at the limit. ledger adds this to what the launch itself wrote.
//
// The fake test binary writes a log on every launch, but if it is killed before it creates the log
// or before it writes the first line, nothing is left in the ledger. On 2026-12-15, file operations
// stalled for about 1 second on a Windows PC, and an alone check with a limit of 0.8 seconds
// (vAloneTimeout) left only an empty log. As designed, the runner found no evidence that the test
// passes alone and ran all tests together, but the timeout was not visible in the ledger, so the
// verdicts of the tests run together could not be backed, and "Killed is backed" and "Survived is
// backed" were violated. Conversely, if a check is killed after it writes the last line of the log
// and before it exits, the runner treats it as a timeout, but the ledger says that it passed.
//
// So an alone check that was killed at the limit after running for at least the lower side of the
// limit (vAloneTimeout minus slack) is a "timeout" of an alone launch with no mutant active in the
// ledger, whatever its log says. All other launches have the result from the log, as before. A
// breakage that runs tests together without an alone check is still caught, because there is no such
// launch. A breakage that treats a timeout as a pass is still caught, because this only adds
// timeouts.
type vToolchain struct {
	realToolchain
	// busy, if not empty, is the directory that has one file for each running launch (vFake).
	busy     string
	mu       sync.Mutex
	launches []*vLaunch
	running  map[*vLaunch]bool
}

// vLaunch is a launch of the fake test binary. The fields up to order are those of vLog.
type vLaunch struct {
	dir          string
	id           int
	test         string
	rec          bool
	order        string
	start, end   time.Time
	loud, killed bool
}

// enter remembers that the launch l starts, and returns a function to call when it has ended.
func (tc *vToolchain) enter(l *vLaunch) func() {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if tc.running == nil {
		tc.running = map[*vLaunch]bool{}
	}
	for o := range tc.running {
		o.loud, l.loud = true, true
	}
	tc.running[l] = true
	tc.launches = append(tc.launches, l)
	mark := ""
	if tc.busy != "" {
		mark = filepath.Join(tc.busy, strconv.Itoa(len(tc.launches)))
		if err := os.WriteFile(mark, nil, 0o644); err != nil {
			panic(err)
		}
	}
	l.start = time.Now()
	return func() {
		tc.mu.Lock()
		defer tc.mu.Unlock()
		l.end = time.Now()
		if mark != "" {
			if err := os.Remove(mark); err != nil {
				panic(err)
			}
		}
		delete(tc.running, l)
	}
}

func (tc *vToolchain) record(ctx context.Context, bin, dir, test, file, order string, timeout time.Duration) (infections, time.Duration, error) {
	defer tc.enter(&vLaunch{dir: dir, id: -1, test: test, rec: true, order: cmp.Or(order, "-")})()
	return tc.realToolchain.record(ctx, bin, dir, test, file, order, timeout)
}

func (tc *vToolchain) baseline(ctx context.Context, bin, pkgDir, order string, args []string) (time.Duration, error) {
	l := &vLaunch{dir: pkgDir, id: -1, test: selectedTest(args)}
	leave := tc.enter(l)
	took, err := tc.realToolchain.baseline(ctx, bin, pkgDir, order, args)
	leave()
	l.killed = err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) && l.end.Sub(l.start) >= vAloneTimeout-slack(vAloneTimeout)
	return took, err
}

func (tc *vToolchain) runMutant(ctx context.Context, run mutantRun) (launchResult, error) {
	defer tc.enter(&vLaunch{dir: run.pkgDir, id: run.mutant.ID, test: selectedTest(run.args)})()
	return tc.realToolchain.runMutant(ctx, run)
}

// ledger returns the ledger of one run, in the order in which the launches started: the lines of logs,
// completed with what tc knows about the launches. Launches that run several or all tests with no mutant
// active are left out: they do not show that a test passes alone. dirs is the same as in readLogs.
func (tc *vToolchain) ledger(w vWorld, dirs map[string]string, logs []vLog) ([]vExec, error) {
	lines := make([][]vExec, len(tc.launches))
	logged := map[*vLaunch]bool{}
	for _, g := range logs {
		// No two launches with the same mutant, the same tests, and the same order run at the same
		// time.
		i := slices.IndexFunc(tc.launches, func(l *vLaunch) bool {
			return l.dir == g.dir && l.id == g.id && l.test == g.test && l.rec == g.rec && l.order == g.order && !g.at.Before(l.start) && !g.at.After(l.end)
		})
		if i < 0 {
			return nil, fmt.Errorf("the log of a launch of %s in %s (mutant %d) belongs to no launch of the runner", g.test, g.dir, g.id)
		}
		l := tc.launches[i]
		logged[l] = true
		if l.id < 0 && (l.test == "*" || isBatch(l.test)) {
			continue
		}
		for _, e := range g.execs {
			e.loud = l.loud
			if l.killed {
				e.result = "timeout"
			}
			lines[i] = append(lines[i], e)
		}
	}
	for i, l := range tc.launches {
		if prefix, ok := dirs[l.dir]; ok && l.killed && !logged[l] && l.test != "*" && !isBatch(l.test) {
			lines[i] = []vExec{{id: -1, test: prefix + l.test, version: w.version(prefix + l.test), result: "timeout", base: true, alone: true, loud: l.loud}}
		}
	}
	return slices.Concat(lines...), nil
}

// slack is how much shorter than l a launch killed at limit l may appear in the ledger (the time to
// launch, and the recording interval of 20ms). It is small enough not to confuse a launch killed at
// the current limit with one killed at half that limit or less (400ms -> 200ms, 1s -> 250ms, 2s ->
// 500ms).
func slack(l time.Duration) time.Duration {
	return max(200*time.Millisecond, l/4)
}

// verdict is the verdict on mutant id (one of the results, or one of the saved entries).
type verdict struct {
	id       int
	status   string
	tests    []string
	killedBy string
	// narrowed and uninfected are the marks of narrowing by infection (MutantResult.Narrowed and
	// Uninfected).
	narrowed, uninfected bool
	// fresh means a reported verdict that was evaluated in this run (not reused). unchecked means a
	// reported Survived for which there was no time to run contended tests again
	// (MutantResult.unchecked).
	fresh, unchecked bool
	// known holds the tests for which the entries of this mutant that this run found in the store said so
	// (vDoubts). This run has to treat them as contended. It is empty if the verdict was reused.
	known []string
}

// backed checks whether verdict v is backed by ledger under the current w and c. If it is not,
// backed returns the name of the violated property and an explanation.
//
// A verdict comes from one evaluation, all of which happens in one run, so the ledger of one single
// run must back it (backedIn). For a reused verdict, that is an earlier run.
//
//   - In worlds where nothing is slow or hangs, what this run evaluated must be the same as when each
//     candidate test runs alone, one at a time (truth; this catches the hole where only the narrowed
//     set of tests fails regardless of the mutation, and the hole where tests that are not infected
//     cancel the effect). Reused verdicts and saved entries are backed only by the ledger of the
//     earlier run: when a model change rewrites B, which A imports, it also picks A's results again,
//     but the hash of A's tests is an approximation that does not follow edits of imported packages,
//     so a reused verdict may differ from the results of the current world. There is one exception: a
//     test that passes only because another launch is running, but never failed or waited only
//     because of one in this run, cannot be noticed (missed), unless the previous run already did
//     (verdict.known). The same goes for a Survived that is reported as unchecked (with a warning, and
//     only if there was no time to run the tests again).
//   - The uninfected mark is only on Survived (fast tests run even when they are not infected, so
//     it does not imply narrowed). In a --no-infection run no verdict has a mark of narrowing by
//     infection (such verdicts are not reused). Narrowed means that some candidate test really was
//     left out (leftOut; not checked for a reused Killed, which does not depend on the other tests).
func backed(w vWorld, c vConfig, v verdict, ledger []vExec) (rule, why string) {
	if v.status != "Survived" && v.uninfected {
		return "marks are backed", fmt.Sprintf("%s, but marked Uninfected", v.status)
	}
	if v.narrowed && c.noInf {
		return "marks are backed", fmt.Sprintf("a --no-infection run has a %s narrowed by infection (Narrowed)", v.status)
	}
	if v.uninfected && c.noInf {
		return "marks are backed", fmt.Sprintf("a --no-infection run has a %s with the recording mark Uninfected", v.status)
	}
	if v.unchecked && !c.over {
		return "marks are backed", "marked unchecked, but there was time to run contended tests again"
	}
	if v.fresh && w.timeless() && slices.Contains([]string{"Killed", "Survived", "Timeout"}, v.status) && v.status != w.truth(c, v.id) &&
		!v.unchecked && !missed(w, c, v, ledger) {
		return "verdict matches running alone", fmt.Sprintf("%s, but running each of the candidate tests %v alone gives %s", v.status, w.candidates(c, v.id), w.truth(c, v.id))
	}
	runs := map[int][]vExec{0: nil}
	for _, e := range ledger {
		runs[e.step] = append(runs[e.step], e)
	}
	for _, step := range slices.Sorted(maps.Keys(runs)) {
		if rule, why = backedIn(w, c, v, runs[step]); rule == "" {
			return "", ""
		}
	}
	return rule, why // of the last run
}

// missed reports whether v is a Survived that only a test with flips (vWorld.crowdA) contradicts that
// the last run in ledger could not know to be contended.
func missed(w vWorld, c vConfig, v verdict, ledger []vExec) bool {
	if len(ledger) == 0 {
		return false
	}
	last := slices.DeleteFunc(slices.Clone(ledger), func(e vExec) bool { return e.step != ledger[len(ledger)-1].step })
	flips := map[string]string{vTestA: w.crowdA, vTestBV: w.crowdBV}
	return v.status == "Survived" && !slices.ContainsFunc(w.candidates(c, v.id), func(t string) bool {
		return w.outcome(v.id, t) == "fail" && (flips[t] != "flips" || slices.Contains(v.known, t) || contended(w, t, last))
	})
}

// contended reports whether ledger, the ledger of one run, shows that test t fails, or waits until its
// limit, only while other launches are running: a launch did so then, and the same launch passed with
// nothing else running.
func contended(w vWorld, t string, ledger []vExec) bool {
	is := func(e vExec, loud bool, result string) bool {
		return !e.cov && e.test == t && e.version == w.version(t) && e.loud == loud && e.result == result
	}
	// A batch only has to pass again as a whole. That each of its tests passes alone does not mean that other
	// launches were the reason.
	return slices.ContainsFunc(ledger, func(f vExec) bool {
		return (is(f, true, "fail") || is(f, true, "timeout")) && slices.ContainsFunc(ledger, func(p vExec) bool {
			return is(p, false, "pass") && p.id == f.id && p.base == f.base && p.rec == f.rec && p.order == f.order && p.batch == f.batch
		})
	})
}

// backedIn checks whether verdict v is backed by ledger, the ledger of one run, under the current w
// and c.
//
// A candidate test backs a verdict in one of two ways.
//
//   - It passes alone: ledger shows that it passed alone with its current content and no mutant
//     active (passedAlone), and it does not fail alone in the current world. Then only launches that
//     run it alone count.
//   - It does not: it fails alone in the current world (it would be in coverage.Map.Failed now), or
//     its alone checks in ledger failed or timed out (aloneFailed). Then only launches that run all
//     tests of its test source together count.
//
// A test in neither state (for example, one that failed alone in the coverage measurement of that
// run but passes now, or one whose alone check is missing) backs nothing.
//
// A failure or a timeout counts only if it happens twice, the second time while no other launch is
// running (vExec.loud), and, for a failure, not because of what a stopped launch left behind
// (vExec.littered). A launch of all tests together counts only if none of them has changed since, and
// not if another one was running.
//
// A batch (vExec.batch) can stand for the first of these two failures, but never for the second one. All of its
// tests have passed if the launch has, but not as if nothing else had been running, even if nothing was. A batch
// that timed out counts for nothing.
//
//   - Survived: there is at least one candidate test. Every one that passes alone ran alone with its
//     current content against this mutant (in its current scope) and passed. With the mark of
//     narrowing by infection (narrowed), or if all tests of its test source ran together too, a test
//     that did not run alone may instead have been recorded with its current content and the current
//     scope without infecting this mutant (uninfected). With the uninfected mark, this holds for
//     every test. If some do not pass alone, all tests of their test source passed together. Tests
//     is exactly the candidate tests and all tests of the test sources that ran together. A test
//     that failed or timed out against this mutant (alone or together) then passed confirmRuns times
//     in a row with nothing else running, and one that is contended passed at least once that way. For one
//     that did not finish in a batch, a single pass alone after that is enough. What a batch does when it is
//     run again after that makes no difference.
//   - Killed: the test that failed is a candidate test that passes alone, and it failed alone
//     (twice, see above) with its current content against this mutant. Or it did when all tests of
//     its test source ran together, some candidate test of that test source does not pass alone, and
//     those that do all passed alone or were left out (running together comes last).
//   - Timeout: two launches of a candidate test (or of all tests together, as above) ran for at least
//     the current limit (minus slack) without finishing, the second one with nothing else running
//     (the fake test binary uses no CPU while it waits).
//   - NoCoverage: there is no candidate test.
func backedIn(w vWorld, c vConfig, v verdict, ledger []vExec) (rule, why string) {
	cand := w.candidates(c, v.id)
	alone := func(t string) bool { return !w.failsAlone(t) && passedAlone(w, t, ledger) }
	// together reports whether a candidate test of the test source of t does not pass alone, so that
	// all its tests are run together.
	together := func(t string) bool {
		return slices.ContainsFunc(cand, func(u string) bool {
			return slices.Contains(w.testsOf(t), u) && (w.failsAlone(u) || aloneFailed(w, u, ledger))
		})
	}
	// launches returns the launches of test against this mutant, in the order in which they happened. A
	// timeout counts only if the launch ran for the current limit.
	launches := func(alone bool, test string) []vExec {
		version := w.version(test)
		if !alone {
			version = w.sourceVersion(test)
		}
		return slices.DeleteFunc(slices.Clone(ledger), func(e vExec) bool {
			return e.rec || e.base || e.alone != alone || e.id != v.id || e.sv != w.sv(v.id) || e.test != test || e.version != version ||
				e.loud && !alone || e.result == "timeout" && e.ran < c.limit()-slack(c.limit())
		})
	}
	// count returns the number of those with the given result, or only of those that had nothing to do
	// with other launches if clean is set.
	count := func(alone, clean bool, result, test string) int {
		n := 0
		for _, e := range launches(alone, test) {
			if e.result == result && !(clean && (e.loud || e.littered || e.batch != "")) && !(result == "timeout" && e.batch != "") {
				n++
			}
		}
		return n
	}
	passed := func(alone bool, test string) bool { return count(alone, !alone, "pass", test) > 0 }
	// twice reports whether test did not pass in two launches that count.
	twice := func(alone bool, result, test string) bool {
		return count(alone, false, result, test) >= 2 && count(alone, true, result, test) > 0
	}
	// confirmed reports whether test passed often enough in a row, with nothing else running, since it
	// last did not pass. Once is enough if it always passed.
	confirmed := func(alone bool, test string) bool {
		passes, always, stopped := 0, true, false
		seen := map[string]bool{} // batches that did not pass
		for _, e := range launches(alone, test) {
			switch {
			case e.result != "pass" && seen[e.batch]:
			case e.result == "timeout" && e.batch != "":
				seen[e.batch], stopped = true, true
			case e.result != "pass":
				passes, always, seen[e.batch] = 0, false, e.batch != ""
			case e.batch == "":
				stopped = false
				if !e.loud {
					passes++
				}
			}
		}
		return !stopped && (always || passes >= confirmRuns)
	}
	// leftOut reports whether the candidate test t was not run because it does not infect this mutant.
	leftOut := func(t string) bool {
		ran := func(u string) bool {
			return slices.ContainsFunc(ledger, func(e vExec) bool { return !e.rec && !e.base && e.id == v.id && !e.alone && e.test == u })
		}
		return uninfected(w, v.id, t, ledger) && !passed(true, t) && !slices.ContainsFunc(w.testsOf(t), ran)
	}
	if v.narrowed && (v.fresh || v.status != "Killed") && !slices.ContainsFunc(cand, leftOut) {
		return "marks are backed", "marked Narrowed, but no candidate test was left out"
	}
	// survived explains why the candidate test t, which passes alone, does not back that the mutant
	// survived it. It returns an empty string if it does.
	survived := func(t string) string {
		switch {
		case v.uninfected && !uninfected(w, v.id, t, ledger):
			return fmt.Sprintf("Uninfected, but %s was not recorded in all the passes it needs with its current content without infecting this mutant", t)
		case !confirmed(true, t):
			return fmt.Sprintf("%s did not pass against this mutant at first, and not %d times in a row with nothing else running after that", t, confirmRuns)
		case passed(true, t) && (contended(w, t, ledger) || slices.Contains(v.known, t)) && count(true, true, "pass", t) == 0 && !v.unchecked:
			return fmt.Sprintf("%s fails only while other launches are running, but passed against this mutant only while one was running", t)
		case passed(true, t), (v.narrowed || v.uninfected || together(t)) && uninfected(w, v.id, t, ledger):
			return ""
		}
		return fmt.Sprintf("%s did not pass alone with its current content against this mutant (and no recording shows that it was not infected)", t)
	}
	switch v.status {
	case "Survived":
		if len(cand) == 0 {
			return "Survived is backed", "Survived, but there are no candidate tests"
		}
		if w.fast && slices.Contains(cand, vTestB) && !passed(true, vTestB) {
			return "fast tests are run", fmt.Sprintf("%s is fast, but it did not run and pass with its current content against this mutant", vTestB)
		}
		tests := slices.Clone(cand)
		for _, t := range cand {
			if alone(t) {
				if why := survived(t); why != "" && v.uninfected {
					return "marks are backed", why
				} else if why != "" {
					return "Survived is backed", why
				}
				continue
			}
			if !together(t) {
				return "Survived is backed", fmt.Sprintf("nothing shows whether %s passes alone", t)
			}
			if v.uninfected {
				return "marks are backed", fmt.Sprintf("Uninfected, but %s does not pass alone, so it was not recorded", t)
			}
			for _, u := range w.testsOf(t) {
				if !passed(false, u) || !confirmed(false, u) {
					return "Survived is backed", fmt.Sprintf("%s does not pass alone, and %s did not pass (often enough) together with all tests of its test source against this mutant", t, u)
				}
				if !slices.Contains(tests, u) {
					tests = append(tests, u)
				}
			}
		}
		if !vSameSet(v.tests, tests) {
			return "Survived is backed", fmt.Sprintf("Tests is %v, not %v", v.tests, tests)
		}
	case "Killed":
		if slices.Contains(cand, v.killedBy) && alone(v.killedBy) && twice(true, "fail", v.killedBy) {
			return "", ""
		}
		if !together(v.killedBy) || !twice(false, "fail", v.killedBy) {
			return "Killed is backed", fmt.Sprintf("%q did not fail with its current content against this mutant in launches that count (twice, the second time with nothing else running, and alone if it passes alone, or else together with all tests; candidate tests %v)", v.killedBy, cand)
		}
		for _, t := range cand {
			if alone(t) && slices.Contains(w.testsOf(v.killedBy), t) {
				if why := survived(t); why != "" {
					return "running together comes last", why
				}
			}
		}
	case "Timeout":
		if !slices.ContainsFunc(cand, func(t string) bool {
			return alone(t) && twice(true, "timeout", t) ||
				together(t) && slices.ContainsFunc(w.testsOf(t), func(u string) bool { return twice(false, "timeout", u) })
		}) {
			return "Timeout is backed", fmt.Sprintf("none of the candidate tests %v ran twice for the current limit %v without finishing, the second time with nothing else running", cand, c.limit())
		}
	case "NoCoverage":
		if len(cand) > 0 {
			return "NoCoverage is backed", fmt.Sprintf("NoCoverage, but there are candidate tests %v", cand)
		}
	default:
		return "verdict kind is known", "unexpected verdict " + v.status
	}
	return "", ""
}

// vStep is the world, the configuration and the result of one run.
type vStep struct {
	w   vWorld
	c   vConfig
	run *vRun
}

// verdict returns the reported result r of the run s for backed.
func (s vStep) verdict(r MutantResult) verdict {
	return verdict{id: r.ID, status: r.Status.String(), tests: r.Tests, killedBy: r.KilledBy, narrowed: r.Narrowed, uninfected: r.Uninfected, fresh: !r.Reused,
		unchecked: len(r.unchecked) > 0 && r.Status == Survived, known: s.run.known[r.ID]}
}

// check checks the results of the last run in steps and the entries it saved. It returns the
// violated properties.
func check(steps []vStep, idle bool) map[string]string {
	last := steps[len(steps)-1]
	known := last.run.known
	var ledger []vExec
	for i, s := range steps {
		for _, e := range s.run.execs {
			e.step = i
			ledger = append(ledger, e)
		}
	}
	broken := map[string]string{}
	fail := func(rule, why string) {
		if _, ok := broken[rule]; !ok {
			broken[rule] = why
		}
	}
	want := 2
	if last.c.only0 {
		want = 1
	}
	if len(last.run.results) != want {
		fail("number of verdicts is right", fmt.Sprintf("got %d verdicts, want %d", len(last.run.results), want))
	}
	var doubts []string
	for _, r := range last.run.results {
		v := last.verdict(r)
		if rule, why := backed(last.w, last.c, v, ledger); rule != "" {
			fail(rule, fmt.Sprintf("reported M%d %s: %s", r.ID, v.status, why))
		}
		doubts = append(doubts, v.known...)
		for _, t := range last.w.candidates(last.c, r.ID) {
			if slices.Contains(v.known, t) && !slices.Contains(last.run.marked, t) {
				fail("doubts are taken over", fmt.Sprintf("M%d was evaluated, and an earlier run could not check it again with %s, but this one does not know", r.ID, t))
			}
		}
	}
	for _, t := range last.run.marked {
		if !slices.Contains(doubts, t) {
			fail("settled doubts are gone", fmt.Sprintf("%s is taken for a test that an earlier run could not check, but there is no such doubt, or not any more", t))
		}
	}
	// Stage 1 uses an entry without any check if the package hash of the entry is the same as this
	// run's. So every entry that carries this run's hash (and whose scope is the same as this
	// run's) must be backed in this run's world. Entries with Unchecked are never used.
	unchecked := func(r MutantResult) bool { return len(r.unchecked) > 0 && r.Status == Survived }
	if p := last.run.saved; p != nil {
		for _, r := range last.run.results {
			if e := p.Mutants[r.Key]; unchecked(r) && !vSameSet(e.Unchecked, r.unchecked) {
				fail("doubts are saved", fmt.Sprintf("M%d could not be checked again with %v, but the entry says %v", r.ID, r.unchecked, e.Unchecked))
			}
		}
		for id := 0; id < 2; id++ {
			e, ok := p.Mutants[vKey(id)]
			if !ok || len(e.Unchecked) > 0 || e.Fingerprint != last.run.fp || e.ScopeHash != last.w.scopeHash(id) {
				continue
			}
			v := verdict{id: id, status: e.Status, tests: e.Tests, killedBy: e.KilledBy, narrowed: e.Narrowed, uninfected: e.Uninfected, known: known[id]}
			// Saved entries may still be Narrowed even in a --no-infection run (the --since merge
			// keeps the entries of mutants that were not evaluated as they are, and the
			// --no-infection run does not use them).
			c := last.c
			c.noInf = false
			if rule, why := backed(last.w, c, v, ledger); rule != "" {
				fail(rule, fmt.Sprintf("entry of M%d saved with this run's hash, %s: %s", id, v.status, why))
			}
		}
	} else {
		fail("results are saved", "the store has nothing for the hash of this run")
	}
	// Entries that dropped test source A because it fails with no mutant active are not used in
	// stage 1 but rechecked in stage 2 (if the environment was the cause, it may have been fixed).
	// So while A fails under --cross-package, test binaries may be launched even when nothing
	// changed.
	//
	// The same goes for survivors that could not be checked again.
	if r := last.run; idle && !(last.c.cross && last.w.brokenA) && !slices.ContainsFunc(steps[0].run.results, unchecked) &&
		(!r.stage1 || r.launches > 0 || len(r.execs) > 0 || slices.ContainsFunc(r.results, func(m MutantResult) bool { return !m.Reused })) {
		fail("nothing runs when nothing changes", fmt.Sprintf("the world and the configuration are the same as in an earlier run, but stage 1 was used: %v, %d launches with a mutant, %d lines in the ledger",
			r.stage1, r.launches, len(r.execs)))
	}
	return broken
}

// vChange is a change between two runs.
type vChange struct {
	name string
	w    vWorld
}

func passFail() []string { return []string{"pass", "fail"} }

// changes returns every change from w. The results of tests that the change may affect are picked
// again as pass or fail (the second run introduces no new result that never finishes).
func changes(w vWorld) []vChange {
	cs := []vChange{{"no change", w}}
	for _, o0B := range passFail() {
		for _, o0A := range passFail() {
			n := w
			n.sv0, n.out0B, n.out0A = 1-w.sv0, o0B, o0A
			cs = append(cs, vChange{"rewrite F0", n})
		}
	}
	for _, o0B := range passFail() {
		n := w
		n.tvB, n.out0B = w.tvB+1, o0B
		cs = append(cs, vChange{"rewrite B's tests", n})
	}
	for _, br := range []bool{false, true} {
		for _, o0A := range passFail() {
			for _, o1A := range passFail() {
				n := w
				n.tvA, n.brokenA, n.out0A, n.out1A = w.tvA+1, br, o0A, o1A
				cs = append(cs, vChange{"rewrite A's tests", n})
			}
		}
	}
	for _, o0A := range passFail() {
		for _, o1A := range passFail() {
			n := w
			n.acode, n.out0A, n.out1A = 1-w.acode, o0A, o1A
			cs = append(cs, vChange{"rewrite A's code", n})
		}
	}
	// Rewrite another function of B (F2) to change whether TestB covers M0 (the content of TestB
	// stays the same).
	for _, o0A := range passFail() {
		n := w
		n.bver, n.out0A = 1-w.bver, o0A
		cs = append(cs, vChange{"rewrite another function of B", n})
	}
	// A, which failed with no mutant active, is fixed without changing any file (the environment
	// was the cause). The opposite direction (A starts to fail without any file changing) is not
	// generated, because it falls under the approximation that does not track the environment. The
	// previous results are backed by tests that really ran in the environment of that time.
	if w.brokenA {
		for _, o0A := range passFail() {
			for _, o1A := range passFail() {
				n := w
				n.brokenA, n.out0A, n.out1A = false, o0A, o1A
				cs = append(cs, vChange{"A is fixed by the environment", n})
			}
		}
	}
	return cs
}

// configs returns the combinations of no --cross-package, fast mode and full mode (the latter two
// when crosses has true), the limits, and the mutants to evaluate.
func configs(crosses, shorts, only0s []bool) []vConfig {
	return configsInf(crosses, shorts, only0s, offOnly)
}

// configsInf is configs combined with and without --no-infection (noInfs).
func configsInf(crosses, shorts, only0s, noInfs []bool) []vConfig {
	var cs []vConfig
	for _, cr := range crosses {
		alls := []bool{false}
		if cr {
			alls = both
		}
		for _, all := range alls {
			for _, sh := range shorts {
				for _, o := range only0s {
					for _, ni := range noInfs {
						cs = append(cs, vConfig{cross: cr, all: all, short: sh, only0: o, noInf: ni})
					}
				}
			}
		}
	}
	return cs
}

var (
	both    = []bool{false, true}
	offOnly = []bool{false}
)

// vScope is a scope to check. Every combination of the world and configuration of the first run
// with the change and configuration of the second run is executed.
type vScope struct {
	first    []vWorld
	firstCfg []vConfig
	change   func(vWorld) []vChange
	second   []vConfig
	// If secondFor is not nil, it returns the configurations of the second run for configuration c
	// of the first run and change ch, in place of second.
	secondFor func(c vConfig, ch vChange) []vConfig
}

// timelessScope is the case where tests finish immediately. The first run covers every combination
// of the result of M0 in B, whether A's tests fail with no mutant active, the version of A's code,
// and the results in A. The second run covers all the changes above.
func timelessScope() vScope {
	var ws []vWorld
	for _, o0B := range passFail() {
		for _, br := range both {
			for acode := 0; acode < 2; acode++ {
				for _, o0A := range passFail() {
					for _, o1A := range passFail() {
						ws = append(ws, vWorld{brokenA: br, acode: acode, out0B: o0B, out0A: o0A, out1A: o1A})
					}
				}
			}
		}
	}
	return vScope{first: ws, firstCfg: configs(both, offOnly, both), change: changes, second: configs(both, offOnly, both)}
}

// timeoutScope is the case where M0 is slow or hangs in B's tests, and the case where M0 or M1 is
// slow or hangs in A's tests. It combines the limits (default or --timeout) and --cross-package in
// the first and the second run. Something slow becomes Timeout with --timeout, and finishes within
// the default limit.
func timeoutScope() vScope {
	var ws []vWorld
	for _, slow := range []string{"slow", "hang"} {
		for _, a := range []vWorld{
			{out0A: "pass", out1A: "pass"},
			{out0A: "fail", out1A: "pass"},
			{brokenA: true, out0A: "pass", out1A: "pass"},
		} {
			a.out0B = slow
			ws = append(ws, a)
		}
		// Slow or hanging in A's test source (the test source of another package). M0 gets through
		// B and reaches A.
		ws = append(ws, vWorld{out0B: "pass", out0A: slow, out1A: "pass"}, vWorld{out0B: "pass", out0A: "pass", out1A: slow})
	}
	change := func(w vWorld) []vChange {
		cs := []vChange{{"no change", w}}
		for _, o0B := range passFail() {
			n := w
			n.tvB, n.out0B = w.tvB+1, o0B
			cs = append(cs, vChange{"rewrite B's tests", n})
		}
		for _, o0A := range passFail() {
			for _, o1A := range passFail() {
				n := w
				n.tvA, n.out0A, n.out1A = w.tvA+1, o0A, o1A
				cs = append(cs, vChange{"rewrite A's tests", n})
			}
		}
		return cs
	}
	return vScope{first: ws, firstCfg: configs(both, both, offOnly), change: change, second: configs(both, both, offOnly)}
}

// TestVerifyReuseLedger passes handmade ledgers to backed and checks, one at a time, the rules about
// which launches count (backedIn), in particular when an alone check stalls (vToolchain). It uses
// only ledgers, so it depends neither on time nor on the machine.
//
//  1. A killed alone check is a timeout in the ledger of that run, whatever its log says
//     (vToolchain.ledger).
//  2. A together launch is accepted only if the ledger of the same run shows that there was no
//     evidence that some candidate test of the same test source passes alone (a stall in another
//     test source does not count), and that the tests that do pass alone did not detect the mutant.
//  3. An alone launch is accepted only if the ledger of the same run shows that the test passes
//     alone.
//  4. For a test that fails alone in the coverage measurement, what counts is whether it does in the
//     current world.
//  5. A failure and a timeout count only if they happen twice, the second time with nothing else
//     running, and for a failure not because of what a stopped launch left behind. After only one, a
//     test must pass confirmRuns times in a row, alone or together. What happens while another launch
//     is running does not back a pass of a test that fails or waits only then, or whose passes the
//     previous run could not check, unless the verdict is unchecked.
//  6. A together launch counts only if no test of the test source has changed since.
//  7. Narrowed needs a test that was left out.
//  8. A batch only backs passes, never those of a contended test, and the first of two failures.
func TestVerifyReuseLedger(t *testing.T) {
	// base makes the line of an alone check with no mutant active, and run the line of an
	// evaluation launch of mutant id. step is the number of the run.
	base := func(w vWorld, step int, test, result string) vExec {
		return vExec{id: -1, test: test, version: w.version(test), result: result, base: true, alone: true, step: step}
	}
	run := func(w vWorld, step, id int, test, result string, alone bool, ran time.Duration) vExec {
		version := w.version(test)
		if !alone {
			version = w.sourceVersion(test)
		}
		return vExec{id: id, sv: w.sv(id), test: test, version: version, result: result, alone: alone, step: step, ran: ran}
	}
	killed := func(by string, tests ...string) verdict {
		return verdict{id: 0, status: "Killed", killedBy: by, tests: tests, fresh: true}
	}
	survived := func(id int, tests ...string) verdict {
		return verdict{id: id, status: "Survived", tests: tests, fresh: true}
	}
	timeout := func(tests ...string) verdict { return verdict{id: 0, status: "Timeout", tests: tests, fresh: true} }
	hangF := vWorld{out0B: "fail", inf0B: "failhang", out0A: "pass", out1A: "pass"}
	hangP := vWorld{out0B: "pass", inf0B: "failhang", out0A: "pass", out1A: "pass"}
	plainF := vWorld{out0B: "fail", out0A: "pass", out1A: "pass"}
	plainP := vWorld{out0B: "pass", out0A: "pass", out1A: "pass"}
	hangs := vWorld{out0B: "hang", out0A: "pass", out1A: "pass"}
	trio := vWorld{trio: true, out0B: "pass", outBE: "fail", outBV: "pass", out0A: "pass", out1A: "pass"}
	trioP := vWorld{trio: true, out0B: "pass", outBE: "pass", outBV: "pass", out0A: "pass", out1A: "pass"}
	depP := trioP
	depP.depB = true
	depF := depP
	depF.outBV = "fail"
	// pass2 holds the lines of TestB and TestBE passing the alone check and then this mutant, and
	// failed the line of TestBV failing alone in the coverage measurement. passAll holds the lines of
	// a launch in which all tests pass together.
	pass2 := []vExec{base(depP, 0, vTestB, "pass"), base(depP, 0, vTestBE, "pass"),
		run(depP, 0, 0, vTestB, "pass", true, 0), run(depP, 0, 0, vTestBE, "pass", true, 0)}
	failed := vExec{id: -1, test: vTestBV, version: depP.version(vTestBV), result: "fail", base: true, alone: true, cov: true}
	passAll := []vExec{run(depP, 0, 0, vTestB, "pass", false, 0), run(depP, 0, 0, vTestBE, "pass", false, 0), run(depP, 0, 0, vTestBV, "pass", false, 0)}
	crossW := vWorld{out0B: "pass", out0A: "fail", out1A: "pass"}
	flips := crossW
	flips.crowdA = "flips"
	// newB is depF after TestB, on which TestBV depends, was rewritten.
	newB := depF
	newB.tvTestB = 1
	// rec holds the recordings of TestB without an infection.
	rec := slices.Repeat([]vExec{{id: -1, test: vTestB, version: depF.version(vTestB), result: "pass", rec: true, order: "-"}}, 2)
	narrowed := func(v verdict) verdict { v.narrowed = true; return v }
	unchecked := func(v verdict) verdict { v.unchecked = true; return v }
	known := func(v verdict, tests ...string) verdict { v.known = tests; return v }
	// twice repeats the last line, as for a failure or timeout that happened again.
	twice := func(es ...vExec) []vExec { return append(es, es[len(es)-1]) }
	// loud marks lines as launches during which another one was running.
	loud := func(es ...vExec) []vExec {
		for i := range es {
			es[i].loud = true
		}
		return es
	}
	// passB holds n lines of TestB passing against M0 with nothing else running, after its alone
	// check.
	passB := func(n int) []vExec {
		return append(slices.Repeat([]vExec{run(plainP, 0, 0, vTestB, "pass", true, 0)}, n), base(plainP, 0, vTestB, "pass"))
	}
	littered := func(e vExec) vExec { e.littered = true; return e }
	// batch marks lines as those of a launch of all tests in trio.
	batch := func(es ...vExec) []vExec {
		for i := range es {
			es[i].batch = "TestB|TestBE|TestBV"
		}
		return es
	}
	trioF := trioP
	trioF.outBV = "fail"
	// checks holds the alone checks of all tests in trio, and passes the lines of all of them passing alone
	// against M0.
	var checks, passes []vExec
	for _, t := range trio.bTests() {
		checks, passes = append(checks, base(trioP, 0, t, "pass")), append(passes, run(trioP, 0, 0, t, "pass", true, 0))
	}
	bv := func(result string) vExec { return run(trioP, 0, 0, vTestBV, result, true, 4900*time.Millisecond) }
	all := trio.bTests()
	hung := run(plainP, 0, 0, vTestB, "timeout", true, 4900*time.Millisecond)
	hungAll := run(plainP, 0, 0, vTestB, "timeout", false, 4900*time.Millisecond)
	const ok = "" // nothing violated
	for _, x := range []struct {
		name   string
		w      vWorld
		c      vConfig
		ledger []vExec
		v      verdict
		want   string // violated property
	}{
		// Guard 3: a test is used alone in this run without checking it (its check timed out or
		// failed in another run).
		{"guard 3, Killed", hangF, vConfig{}, slices.Concat(twice(base(hangF, 0, vTestB, "timeout")), twice(run(hangF, 1, 0, vTestB, "fail", true, 0))),
			killed(vTestB, vTestB), "Killed is backed"},
		{"guard 3, Survived", hangP, vConfig{}, append(twice(base(hangP, 0, vTestB, "timeout")), run(hangP, 1, 0, vTestB, "pass", true, 0)),
			survived(0, vTestB), "Survived is backed"},
		{"guard 3, run where A is fixed after a run where it failed with no mutant active", plainP, vConfig{cross: true},
			append(twice(base(plainP, 0, vTestA, "fail")), run(plainP, 1, 1, vTestA, "pass", true, 0)), survived(1, vTestA), "Survived is backed"},
		{"control for guard 3, timeout and together launch in the same run", hangF, vConfig{},
			append(twice(base(hangF, 1, vTestB, "timeout")), twice(run(hangF, 1, 0, vTestB, "fail", false, 0))...), killed(vTestB, vTestB), ok},
		{"control for guard 3, together launch that failed only once", hangF, vConfig{},
			append(twice(base(hangF, 1, vTestB, "timeout")), run(hangF, 1, 0, vTestB, "fail", false, 0)), killed(vTestB, vTestB), "Killed is backed"},
		{"control for guard 3, only one timeout of the check", hangF, vConfig{},
			append(twice(run(hangF, 1, 0, vTestB, "fail", false, 0)), base(hangF, 1, vTestB, "timeout")), killed(vTestB, vTestB), "Killed is backed"},
		// Guard 2 (same run): even if the test passed alone in an earlier run, the tests may run
		// together if the check of this run stalls.
		{"guard 2, stall in the same run allows a together launch", plainF, vConfig{},
			append(twice(base(plainF, 0, vTestB, "pass"), base(plainF, 1, vTestB, "timeout")), twice(run(plainF, 1, 0, vTestB, "fail", false, 0))...),
			killed(vTestB, vTestB), ok},
		{"guard 2, run without a stall does not allow a together launch", plainF, vConfig{},
			twice(base(plainF, 0, vTestB, "pass"), run(plainF, 1, 0, vTestB, "fail", false, 0)), killed(vTestB, vTestB), "Killed is backed"},
		{"guard 2, run with a stall does not allow an alone launch", plainF, vConfig{},
			append(twice(base(plainF, 0, vTestB, "pass"), base(plainF, 1, vTestB, "timeout")), twice(run(plainF, 1, 0, vTestB, "fail", true, 0))...),
			killed(vTestB, vTestB), "Killed is backed"},
		// Guard 2 (per unit): the tests may run together if the check of another test of the same
		// test source stalls. A stall in another test source does not allow it.
		{"guard 2, stall of a test of the unit allows a together launch", trio, vConfig{},
			append(twice(base(trio, 0, vTestB, "pass"), base(trio, 0, vTestBV, "pass"), base(trio, 0, vTestBE, "timeout")),
				twice(run(trio, 0, 0, vTestB, "pass", true, 0), run(trio, 0, 0, vTestBV, "pass", true, 0), run(trio, 0, 0, vTestBE, "fail", false, 0))...),
			killed(vTestBE, vTestB, vTestBE, vTestBV), ok},
		{"guard 2, unit without a stall does not allow a together launch", trio, vConfig{},
			twice(base(trio, 0, vTestB, "pass"), base(trio, 0, vTestBE, "pass"), base(trio, 0, vTestBV, "pass"),
				run(trio, 0, 0, vTestBE, "fail", false, 0)), killed(vTestBE, vTestB, vTestBE, vTestBV), "Killed is backed"},
		{"guard 2, together launch before the tests that pass alone", trio, vConfig{},
			append(twice(base(trio, 0, vTestB, "pass"), base(trio, 0, vTestBV, "pass"), base(trio, 0, vTestBE, "timeout")),
				twice(run(trio, 0, 0, vTestB, "pass", true, 0), run(trio, 0, 0, vTestBE, "fail", false, 0))...),
			killed(vTestBE, vTestB, vTestBE, vTestBV), "running together comes last"},
		// A test that fails alone in the coverage measurement (TestBV in depP and depF).
		{"fails alone, all tests pass together", depP, vConfig{}, slices.Concat(pass2, []vExec{failed}, passAll),
			survived(0, vTestB, vTestBE, vTestBV), ok},
		{"fails alone, no together launch", depP, vConfig{}, slices.Concat(pass2, []vExec{failed}),
			survived(0, vTestB, vTestBE, vTestBV), "Survived is backed"},
		{"fails alone, fails together", depF, vConfig{}, slices.Concat(pass2, twice(failed, run(depF, 0, 0, vTestBV, "fail", false, 0))),
			killed(vTestBV, vTestB, vTestBE, vTestBV), ok},
		{"fails alone, its alone launch does not count", depF, vConfig{}, slices.Concat(pass2, twice(failed, run(depF, 0, 0, vTestBV, "fail", true, 0))),
			killed(vTestBV, vTestB, vTestBE, vTestBV), "Killed is backed"},
		{"failed alone at the time and passes alone now", trioP, vConfig{}, slices.Concat(pass2, []vExec{failed}, passAll),
			survived(0, vTestB, vTestBE, vTestBV), "Survived is backed"},
		{"passed alone at the time and fails alone now", depP, vConfig{},
			slices.Concat(pass2, []vExec{base(depP, 0, vTestBV, "pass"), run(depP, 0, 0, vTestBV, "pass", true, 0)}),
			survived(0, vTestB, vTestBE, vTestBV), "Survived is backed"},
		{"guard 2, stall in another test source does not allow a together launch", crossW, vConfig{cross: true, all: true},
			append(twice(base(crossW, 0, vTestA, "pass"), base(crossW, 0, vTestB, "timeout")), twice(run(crossW, 0, 0, vTestA, "fail", false, 0))...),
			killed(vTestA, vTestB, vTestA), "Killed is backed"},
		// Timeout: the line of an alone timeout with no mutant active (including the lines added
		// for stalls) does not back Timeout. The timeout of a together launch is accepted only if
		// the same run has a stall.
		{"Timeout, only a line with no mutant active (default limit)", hangs, vConfig{},
			[]vExec{{id: -1, test: vTestB, version: hangs.version(vTestB), result: "timeout", base: true, alone: true, ran: 6 * time.Second}},
			timeout(vTestB), "Timeout is backed"},
		{"Timeout, only a line with no mutant active (--timeout 1s)", hangs, vConfig{short: true},
			[]vExec{{id: -1, test: vTestB, version: hangs.version(vTestB), result: "timeout", base: true, alone: true, ran: 6 * time.Second}},
			timeout(vTestB), "Timeout is backed"},
		{"Timeout, alone launch", hangs, vConfig{}, []vExec{base(hangs, 0, vTestB, "pass"), hung, hung}, timeout(vTestB), ok},
		{"Timeout, only one launch", hangs, vConfig{}, []vExec{base(hangs, 0, vTestB, "pass"), hung}, timeout(vTestB), "Timeout is backed"},
		{"Timeout, two loud launches", hangs, vConfig{}, append(loud(hung, hung), base(hangs, 0, vTestB, "pass")), timeout(vTestB), "Timeout is backed"},
		{"Timeout, loud launch, then a quiet one", hangs, vConfig{}, append(loud(hung), base(hangs, 0, vTestB, "pass"), hung), timeout(vTestB), ok},
		{"Timeout, together launch with a stall in the same run", hangs, vConfig{},
			append(twice(base(hangs, 0, vTestB, "timeout")), hungAll, hungAll), timeout(vTestB), ok},
		{"Timeout, together launch without a stall", hangs, vConfig{}, []vExec{hungAll, hungAll}, timeout(vTestB), "Timeout is backed"},
		{"Timeout, together launch with a stall in another run", hangs, vConfig{},
			append(twice(base(hangs, 0, vTestB, "timeout")), twice(run(hangs, 1, 0, vTestB, "timeout", false, 4900*time.Millisecond))...),
			timeout(vTestB), "Timeout is backed"},
		// Failures, and what happens while another launch is running.
		{"one failure", plainF, vConfig{}, []vExec{base(plainF, 0, vTestB, "pass"), run(plainF, 0, 0, vTestB, "fail", true, 0)},
			killed(vTestB, vTestB), "Killed is backed"},
		{"two failures", plainF, vConfig{}, twice(base(plainF, 0, vTestB, "pass"), run(plainF, 0, 0, vTestB, "fail", true, 0)),
			killed(vTestB, vTestB), ok},
		{"two loud failures", plainF, vConfig{}, append(loud(twice(run(plainF, 0, 0, vTestB, "fail", true, 0))...), base(plainF, 0, vTestB, "pass")),
			killed(vTestB, vTestB), "Killed is backed"},
		{"loud failure, then a quiet one", plainF, vConfig{},
			append(loud(run(plainF, 0, 0, vTestB, "fail", true, 0)), base(plainF, 0, vTestB, "pass"), run(plainF, 0, 0, vTestB, "fail", true, 0)),
			killed(vTestB, vTestB), ok},
		{"loud failure, then 3 quiet passes", plainP, vConfig{}, append(loud(run(plainP, 0, 0, vTestB, "fail", true, 0)), passB(3)...), survived(0, vTestB), ok},
		{"loud failure, then 2 quiet passes", plainP, vConfig{}, append(loud(run(plainP, 0, 0, vTestB, "fail", true, 0)), passB(2)...), survived(0, vTestB), "Survived is backed"},
		{"one timeout, then 3 passes", plainP, vConfig{}, append([]vExec{hung}, passB(3)...), survived(0, vTestB), ok},
		{"one timeout, then 2 passes", plainP, vConfig{}, append([]vExec{hung}, passB(2)...), survived(0, vTestB), "Survived is backed"},
		{"3 passes, then one timeout", plainP, vConfig{}, append(passB(3), hung), survived(0, vTestB), "Survived is backed"},
		{"one loud failure, then 2 passes, one timeout, and 2 passes", plainP, vConfig{},
			slices.Concat(loud(run(plainP, 0, 0, vTestB, "fail", true, 0)), passB(2), []vExec{hung}, passB(2)), survived(0, vTestB), "Survived is backed"},
		{"one loud failure, then 2 passes, one timeout, and 3 passes", plainP, vConfig{},
			slices.Concat(loud(run(plainP, 0, 0, vTestB, "fail", true, 0)), passB(2), []vExec{hung}, passB(3)), survived(0, vTestB), ok},
		{"one failure of all tests together, then 3 passes", depP, vConfig{},
			slices.Concat(pass2, []vExec{failed, run(depP, 0, 0, vTestBV, "fail", false, 0)}, passAll, passAll, passAll), survived(0, vTestB, vTestBE, vTestBV), ok},
		{"one failure of all tests together, then 2 passes", depP, vConfig{},
			slices.Concat(pass2, []vExec{failed, run(depP, 0, 0, vTestBV, "fail", false, 0)}, passAll, passAll), survived(0, vTestB, vTestBE, vTestBV), "Survived is backed"},
		{"two failures, the second one because of a stopped launch", plainF, vConfig{},
			append(loud(run(plainF, 0, 0, vTestB, "fail", true, 0)), base(plainF, 0, vTestB, "pass"), littered(run(plainF, 0, 0, vTestB, "fail", true, 0))),
			killed(vTestB, vTestB), "Killed is backed"},
		{"loud pass", plainP, vConfig{}, append(loud(run(plainP, 0, 0, vTestB, "pass", true, 0)), passB(0)...), survived(0, vTestB), ok},
		{"loud pass of a test that fails only while others run", plainP, vConfig{},
			append(loud(run(plainP, 0, 0, vTestB, "pass", true, 0), base(plainP, 0, vTestB, "fail")), passB(0)...), survived(0, vTestB), "Survived is backed"},
		{"loud pass of a test that waits only while others run", plainP, vConfig{},
			append(loud(run(plainP, 0, 0, vTestB, "pass", true, 0), base(plainP, 0, vTestB, "timeout")), passB(0)...), survived(0, vTestB), "Survived is backed"},
		{"loud pass of a test that the previous run could not check", plainP, vConfig{},
			append(loud(run(plainP, 0, 0, vTestB, "pass", true, 0)), passB(0)...), known(survived(0, vTestB), vTestB), "Survived is backed"},
		{"quiet pass of such a test", plainP, vConfig{},
			append(loud(run(plainP, 0, 0, vTestB, "pass", true, 0)), passB(1)...), known(survived(0, vTestB), vTestB), ok},
		{"unchecked loud pass of a test that fails only while others run", plainP, vConfig{over: true},
			append(loud(run(plainP, 0, 0, vTestB, "pass", true, 0), base(plainP, 0, vTestB, "fail")), passB(0)...), unchecked(survived(0, vTestB)), ok},
		{"missed, because the test never failed", flips, vConfig{cross: true, all: true},
			append(loud(run(flips, 0, 0, vTestA, "pass", true, 0)), base(flips, 0, vTestA, "pass"), base(flips, 0, vTestB, "pass"), run(flips, 0, 0, vTestB, "pass", true, 0)),
			survived(0, vTestB, vTestA), ok},
		{"missed, although the previous run could not check the test", flips, vConfig{cross: true, all: true},
			append(loud(run(flips, 0, 0, vTestA, "pass", true, 0)), base(flips, 0, vTestA, "pass"), base(flips, 0, vTestB, "pass"), run(flips, 0, 0, vTestB, "pass", true, 0)),
			known(survived(0, vTestB, vTestA), vTestA), "verdict matches running alone"},
		{"unchecked although there was time", plainP, vConfig{},
			append(loud(run(plainP, 0, 0, vTestB, "pass", true, 0), base(plainP, 0, vTestB, "fail")), passB(0)...), unchecked(survived(0, vTestB)), "marks are backed"},
		{"loud pass of such a test, then a quiet one", plainP, vConfig{},
			append(loud(run(plainP, 0, 0, vTestB, "pass", true, 0), base(plainP, 0, vTestB, "fail")), passB(1)...), survived(0, vTestB), ok},
		{"loud failure of the alone check does not allow a together launch", plainF, vConfig{},
			append(loud(twice(base(plainF, 0, vTestB, "fail"))...), twice(run(plainF, 0, 0, vTestB, "fail", false, 0))...), killed(vTestB, vTestB), "Killed is backed"},
		{"loud together launch", depP, vConfig{}, slices.Concat(pass2, []vExec{failed}, loud(slices.Clone(passAll)...)),
			survived(0, vTestB, vTestBE, vTestBV), "Survived is backed"},
		// A launch of all tests together, and changes to a test that did not fail.
		{"all tests together fail, then another test is rewritten", newB, vConfig{}, slices.Concat(pass2, twice(failed, run(depF, 0, 0, vTestBV, "fail", false, 0))),
			killed(vTestBV, vTestB, vTestBE, vTestBV), "Killed is backed"},
		// Marks.
		{"Narrowed, but all tests ran together", depF, vConfig{}, slices.Concat(rec, pass2[1:2], pass2[3:], twice(failed, run(depF, 0, 0, vTestBV, "fail", false, 0))),
			narrowed(killed(vTestBV, vTestB, vTestBE, vTestBV)), "marks are backed"},
		{"Narrowed, and a test was left out", trio, vConfig{}, slices.Concat(rec, twice(base(trio, 0, vTestBE, "pass"), run(trio, 0, 0, vTestBE, "fail", true, 0))),
			narrowed(killed(vTestBE, vTestB, vTestBE, vTestBV)), ok},
		// Batches.
		{"batch passes", trioP, vConfig{}, slices.Concat(checks, batch(slices.Clone(passes)...)), survived(0, all...), ok},
		{"batch passes with a contended test", trioP, vConfig{}, slices.Concat(checks, loud(base(trioP, 0, vTestBV, "fail")), batch(slices.Clone(passes)...)), survived(0, all...), "Survived is backed"},
		{"batch passes with a contended test, which then passes alone", trioP, vConfig{},
			slices.Concat(checks, loud(base(trioP, 0, vTestBV, "fail")), batch(slices.Clone(passes)...), passes[2:]), survived(0, all...), ok},
		{"batch passes with a test that the previous run could not check", trioP, vConfig{}, slices.Concat(checks, batch(slices.Clone(passes)...)), known(survived(0, all...), vTestBV), "Survived is backed"},
		{"batch fails, and the test fails alone", trioF, vConfig{}, slices.Concat(checks, batch(bv("fail")), []vExec{bv("fail")}), killed(vTestBV, all...), ok},
		{"batch fails, and the test fails alone while others run", trioF, vConfig{}, slices.Concat(checks, batch(bv("fail")), loud(bv("fail"))), killed(vTestBV, all...), "Killed is backed"},
		{"batch fails twice", trioF, vConfig{}, slices.Concat(checks, batch(bv("fail"), bv("fail"))), killed(vTestBV, all...), "Killed is backed"},
		{"batch fails, then 3 passes, and the batch fails again", trioP, vConfig{},
			slices.Concat(checks, batch(bv("fail")), slices.Repeat(passes[2:], 3), batch(bv("fail")), passes[:2]), survived(0, all...), ok},
		{"batch fails, then 2 passes", trioP, vConfig{}, slices.Concat(checks, batch(bv("fail")), slices.Repeat(passes[2:], 2), passes[:2]), survived(0, all...), "Survived is backed"},
		{"batch hangs, then one pass of each test", trioP, vConfig{}, slices.Concat(checks, batch(bv("timeout")), passes, batch(bv("timeout"))), survived(0, all...), ok},
		{"batch hangs, and the test does not run alone", trioP, vConfig{}, slices.Concat(checks, passes, batch(bv("timeout"))), survived(0, all...), "Survived is backed"},
		{"batch hangs, and the test hangs alone once", trioP, vConfig{}, slices.Concat(checks, batch(bv("timeout")), []vExec{bv("timeout")}),
			verdict{id: 0, status: "Timeout", tests: all}, "Timeout is backed"},
		{"batch hangs, and the test hangs alone twice", trioP, vConfig{}, slices.Concat(checks, batch(bv("timeout")), []vExec{bv("timeout"), bv("timeout")}),
			verdict{id: 0, status: "Timeout", tests: all}, ok},
		{"empty ledger", plainF, vConfig{}, nil, survived(0, vTestB), "verdict matches running alone"},
	} {
		if rule, why := backed(x.w, x.c, x.v, x.ledger); rule != x.want {
			t.Errorf("%s: violated property = \"%s\" (%s), want \"%s\"", x.name, rule, why, x.want)
		}
	}
	// Guard 1: a killed check is a timeout, even if its log says that it passed (TestB) or has no
	// first line (TestBV), and the lines of other launches are kept (TestBE, and TestB when it ran
	// again).
	at := func(sec int64) time.Time { return time.Unix(sec, 0) }
	check := func(test string, start int64, killed, loud bool) *vLaunch {
		return &vLaunch{dir: "dirB", id: -1, test: test, start: at(start), end: at(start + 10), killed: killed, loud: loud}
	}
	log := func(test string, sec int64) vLog {
		return vLog{dir: "dirB", at: at(sec), id: -1, test: test, execs: []vExec{base(trio, 0, test, "pass")}}
	}
	tc := &vToolchain{launches: []*vLaunch{check(vTestB, 0, true, true), check(vTestBE, 0, false, true), check(vTestBV, 0, true, true), check(vTestB, 20, false, false)}}
	dirs := map[string]string{"dirB": "", "dirA": vPkgA + "."}
	got, err := tc.ledger(trio, dirs, []vLog{log(vTestB, 1), log(vTestBE, 2), log(vTestB, 21)})
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, e := range got {
		lines = append(lines, fmt.Sprintf("%s %s base %v alone %v loud %v", e.test, e.result, e.base, e.alone, e.loud))
	}
	want := []string{"TestB timeout base true alone true loud true", "TestBE pass base true alone true loud true",
		"TestBV timeout base true alone true loud true", "TestB pass base true alone true loud false"}
	if !slices.Equal(lines, want) {
		t.Errorf("guard 1: ledger %q, want %q", lines, want)
	}
	if _, err := tc.ledger(trio, dirs, []vLog{log(vTestBE, 15)}); err == nil {
		t.Error("guard 1: a log that belongs to no launch is not an error")
	}
}

// TestVerifyReuseAloneStall checks that the ledger backs the verdicts of tests run together even
// when an alone check is killed at the limit (standing for a stall of the machine's file
// operations; vToolchain). With GOMUTATOR_VERIFY_STALL set, the fake binary stalls for 1 second in
// the alone check (the limit is 0.8 seconds). start stalls before the first line of the log is
// written (nothing is left in the ledger), and end after the last line is written (the ledger says
// that it passed). It also checks the form where B has three tests and only one of them stalls (the
// world of the state scope).
func TestVerifyReuseAloneStall(t *testing.T) {
	h := newVHarness(t)
	for _, pos := range []string{"start", "end"} {
		t.Setenv("GOMUTATOR_VERIFY_STALL", pos)
		for _, c := range []vConfig{{noInf: true}, {cross: true, noInf: true}} {
			for _, out := range []string{"pass", "fail"} {
				w := vWorld{out0B: out, out0A: "pass", out1A: "pass"}
				r, err := h.run(w, c, nil)
				if err != nil {
					t.Fatal(err)
				}
				// The stall must take effect: the alone check times out and M0 is evaluated by
				// running the tests together (otherwise this test checks nothing).
				if !slices.ContainsFunc(r.results, func(m MutantResult) bool { return m.ID == 0 && len(m.together) != 0 }) {
					t.Errorf("stall at %s; %s; %s: M0 was not run together (the alone check did not stall): %s", pos, c, w, describe(r.results))
				}
				for rule, why := range check([]vStep{{w, c, r}}, false) {
					t.Errorf("stall at %s; %s; %s: property \"%s\" violated: %s", pos, c, w, rule, why)
				}
			}
		}
		// B has three tests and only the alone check of TestBE stalls. The runner runs TestB and
		// TestBV alone and, if the mutant survives them, all tests together.
		t.Setenv("GOMUTATOR_VERIFY_STALL", pos+" "+vTestBE)
		for _, out := range []string{"pass", "fail"} {
			w := vWorld{trio: true, dirty: true, out0B: "pass", outBE: "pass", outBV: out, out0A: "pass", out1A: "pass"}
			c := vConfig{noInf: true}
			r, err := h.run(w, c, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(r.results, func(m MutantResult) bool { return m.ID == 0 && len(m.together) != 0 == (out == "pass") }) {
				t.Errorf("stall at %s of TestBE only; %s; %s: want M0 run together only if it survives TestBV: %s", pos, c, w, describe(r.results))
			}
			for rule, why := range check([]vStep{{w, c, r}}, false) {
				t.Errorf("stall at %s of TestBE only; %s; %s: property \"%s\" violated: %s", pos, c, w, rule, why)
			}
		}
		// The first run does not stall, and the test passes alone in its recordings. Only the
		// second run stalls, in the alone check: F0 was rewritten, and with --no-infection the run
		// does alone checks. The second run runs the tests together, so its own ledger must back it
		// (the fact that the test passed alone in the earlier run is not used).
		for _, out := range []string{"pass", "fail"} {
			w1 := vWorld{out0B: out, out0A: "pass", out1A: "pass"}
			c1, c2 := vConfig{}, vConfig{noInf: true}
			t.Setenv("GOMUTATOR_VERIFY_STALL", "")
			r1, err := h.run(w1, c1, nil)
			if err != nil {
				t.Fatal(err)
			}
			w2 := w1
			w2.sv0 = 1
			t.Setenv("GOMUTATOR_VERIFY_STALL", pos)
			r2, err := h.run(w2, c2, r1.cache)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(r2.results, func(m MutantResult) bool { return m.ID == 0 && len(m.together) != 0 && !m.Reused }) {
				t.Errorf("stall at %s; %s -> %s: M0 was not run together in the second run: %s", pos, w1, w2, describe(r2.results))
			}
			for rule, why := range check([]vStep{{w1, c1, r1}, {w2, c2, r2}}, false) {
				t.Errorf("stall at %s; %s -> %s: property \"%s\" violated: %s", pos, w1, w2, rule, why)
			}
		}
	}
}

// TestVerifyReuseDoubts compares openDoubts with vDoubts for random entries of one mutant.
func TestVerifyReuseDoubts(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	pick := func(from ...[]string) []string { return from[r.IntN(len(from))] }
	open, settled := 0, 0
	for range 100_000 {
		var prev []cache.FPCandidate
		doubts := 0
		for i := range 2 + r.IntN(3) {
			e := cache.CandidateEntry{At: r.Int64N(3), Writer: fmt.Sprintf("%08x", i), Seed: r.IntN(3) == 0}
			e.ScopeHash, e.AllTests = fmt.Sprint(r.IntN(2)), r.IntN(3) == 0
			e.Tests = pick([]string{vTestB}, []string{vTestA}, []string{vTestB, vTestA})
			switch e.Status = []string{"Survived", "Survived", "Killed", "Timeout", "NoCoverage", "CompileError"}[r.IntN(6)]; e.Status {
			case "Survived":
				e.Unchecked = pick(nil, []string{vTestA}, []string{vTestB, vTestA})
				doubts += len(e.Unchecked)
			case "Killed":
				e.KilledBy = []string{vTestA, vTestB, ""}[r.IntN(3)]
			}
			c := cache.FPCandidate{FP: e.Writer, Mutants: map[string]cache.CandidateEntry{vKey(0): e}}
			if r.IntN(4) == 0 {
				d := cache.CandidateEntry{At: e.At - 1, Writer: e.Writer, Seed: r.IntN(3) == 0, Replaced: true}
				d.ScopeHash, d.Status, d.Unchecked = e.ScopeHash, "Survived", []string{vTestA}
				c.Doubts = map[string][]cache.CandidateEntry{vKey(0): {d}}
				doubts++
			}
			prev = append(prev, c)
		}
		got, want := openDoubts(entriesOf(prev, vKey(0))), vDoubts(prev, 0)
		if !vSameSet(got, want) {
			t.Fatalf("openDoubts is %q, vDoubts is %q, for %+v", got, want, prev)
		}
		if len(want) > 0 {
			open++
		} else if doubts > 0 {
			settled++
		}
	}
	if open == 0 || settled == 0 {
		t.Errorf("%d times open doubts, %d times all settled", open, settled)
	}
}

func TestVerifyReuse(t *testing.T) {
	h := newVHarness(t)
	for _, sc := range []struct {
		name  string
		scope vScope
	}{
		{"timeless", timelessScope()},
		{"timeouts", timeoutScope()},
		{"infection", infectionScope()},
		{"state", stateScope()},
		{"dependent", dependentScope()},
		{"contention", contentionScope()},
		{"leftovers", leftoverScope()},
		{"unchecked", uncheckedScope()},
	} {
		t.Run(sc.name, func(t *testing.T) {
			verifyScope(t, h, sc.scope)
		})
	}
	t.Run("aba", func(t *testing.T) { verifyABA(t, h) })
	t.Run("two_writers", func(t *testing.T) { verifyTwoWriters(t, h) })
	t.Run("candidates", func(t *testing.T) { verifyCandidates(t, h) })
	t.Run("unchecked_suppress", func(t *testing.T) { verifyUncheckedSuppress(t, h) })
	t.Run("disagree", func(t *testing.T) { verifyDisagree(t, h) })
}

// vPool executes jobs at the same time and collects what check finds.
type vPool struct {
	jobs    chan func() error
	workers sync.WaitGroup
	// fast (GOMUTATOR_VERIFY_FAST) sets stopped at the first violated property, so that the remaining
	// runs are left out (for trying out breakages).
	fast    bool
	stopped atomic.Bool

	mu        sync.Mutex
	errs      []error
	found     map[string]string // violated property -> first counterexample
	sequences int
}

func newVPool() *vPool {
	p := &vPool{jobs: make(chan func() error), fast: os.Getenv("GOMUTATOR_VERIFY_FAST") != "", found: map[string]string{}}
	for range max(2, runtime.NumCPU()/2) {
		p.workers.Add(1)
		go func() {
			defer p.workers.Done()
			for j := range p.jobs {
				if err := j(); err != nil {
					p.mu.Lock()
					p.errs = append(p.errs, err)
					p.mu.Unlock()
				}
			}
		}()
	}
	return p
}

// record counts an execution sequence, whose steps have the given names, and the properties that it breaks.
func (p *vPool) record(steps []vStep, names []string, broken map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sequences++
	for rule, why := range broken {
		if p.fast {
			p.stopped.Store(true)
		}
		if _, ok := p.found[rule]; ok {
			continue
		}
		var b strings.Builder
		for i, s := range steps {
			fmt.Fprintf(&b, "\n  %d. %s; %s; %s\n     results: %s", i+1, names[i], s.c, s.w, describe(s.run.results))
		}
		p.found[rule] = fmt.Sprintf("%s\n  violation: %s", b.String(), why)
	}
}

// finish waits for the jobs, after which there must be no more, and reports what was found.
func (p *vPool) finish(t *testing.T) {
	t.Helper()
	close(p.jobs)
	p.workers.Wait()
	if err := errors.Join(p.errs...); err != nil {
		t.Fatal(err)
	}
	t.Logf("checked %d execution sequences", p.sequences)
	for _, r := range slices.Sorted(maps.Keys(p.found)) {
		t.Errorf("property \"%s\" violated; first example found (not necessarily the shortest):%s", r, p.found[r])
	}
}

func verifyScope(t *testing.T, h *vHarness, sc vScope) {
	p := newVPool()
	// Queue the first runs, and queue the second runs as each first run finishes.
	var firstWG sync.WaitGroup
	for _, w := range sc.first {
		for _, c := range sc.firstCfg {
			firstWG.Add(1)
			p.jobs <- func() error {
				defer firstWG.Done()
				if p.stopped.Load() {
					return nil
				}
				r1, err := h.run(w, c, nil)
				if err != nil {
					return fmt.Errorf("first run (%s; %s): %w", c, w, err)
				}
				s1 := vStep{w, c, r1}
				p.record([]vStep{s1}, []string{"run without a cache"}, check([]vStep{s1}, false))
				for _, ch := range sc.change(w) {
					second := sc.second
					if sc.secondFor != nil {
						second = sc.secondFor(c, ch)
					}
					for _, c2 := range second {
						firstWG.Add(1)
						go func() {
							p.jobs <- func() error {
								defer firstWG.Done()
								if p.stopped.Load() {
									return nil
								}
								r2, err := h.run(ch.w, c2, r1.cache)
								if err != nil {
									return fmt.Errorf("second run (%s -> %s; %s): %w", c, ch.name, c2, err)
								}
								steps := []vStep{s1, {ch.w, c2, r2}}
								idle := ch.name == "no change" && c2 == c
								p.record(steps, []string{"run without a cache", ch.name + ", run"}, check(steps, idle))
								return nil
							}
						}()
					}
				}
				return nil
			}
		}
	}
	firstWG.Wait()
	p.finish(t)
}

// verifyABA checks going back to an earlier state: a run in the world w1, one in a world w2 with another
// package hash, and one in w1 again, all with the same cache directory. The changes from w1 to w2 are those
// of the timeless scope, and using another --cross-package, which changes the package hash too. The second
// run also toggles --no-infection.
//
// If the first run settled everything, the third one must find all of it in stage 1: it launches nothing,
// and its results are those of the first run, backed by the ledger of the first run alone. In the other
// cases (A fails with no mutant active, so its results are not used in stage 1, or there was no time to
// run contended tests again), any single run may back a verdict, as in the other scopes.
func verifyABA(t *testing.T, h *vHarness) {
	fast, full := vConfig{cross: true}, vConfig{cross: true, all: true}
	type start struct {
		w  vWorld
		cs []vConfig
	}
	starts := []start{
		{vWorld{out0B: "fail", out0A: "pass", out1A: "fail"}, []vConfig{{}, {noInf: true}, fast}},
		{vWorld{out0B: "pass", out0A: "fail", out1A: "pass"}, []vConfig{{only0: true}, full, {cross: true, all: true, only0: true}}},
		{vWorld{out0B: "pass", out0A: "pass", out1A: "pass"}, []vConfig{full, {cross: true, all: true, noInf: true}}},
		{vWorld{out0B: "pass", inf0B: "no", out0A: "pass", inf0A: "no", out1A: "pass", inf1A: "no"}, []vConfig{full}}, // Uninfected
		{vWorld{brokenA: true, out0B: "pass", out0A: "pass", out1A: "fail"}, []vConfig{{}, full}},
		{vWorld{trio: true, depB: true, depA: true, out0B: "pass", outBE: "pass", outBV: "fail", out0A: "pass", out1A: "pass"}, []vConfig{full}}, // together
		{vWorld{out0B: "hang", out0A: "pass", out1A: "pass"}, []vConfig{{short: true}}},                                                          // Timeout
		{vWorld{crowdA: "flips", out0B: "pass", out0A: "fail", out1A: "pass"}, []vConfig{{cross: true, all: true, over: true}}},                  // unchecked
	}
	p := newVPool()
	var wg sync.WaitGroup
	// Sequences whose second run launched something, and those in which it also came to other verdicts.
	// Without them, the third run could not be led astray.
	var idle, launched, differ atomic.Int32
	names := []string{"run without a cache", "", "first world again, run"}
	third := func(s1 vStep, ch vChange, c2 vConfig) error {
		defer wg.Done()
		if p.stopped.Load() {
			return nil
		}
		r2, err := h.run(ch.w, c2, s1.run.cache)
		if err != nil {
			return fmt.Errorf("second run (%s -> %s; %s): %w", s1.c, ch.name, c2, err)
		}
		if r2.fp == s1.run.fp {
			return nil // the change does not concern the package with these flags
		}
		s2 := vStep{ch.w, c2, r2}
		p.record([]vStep{s1, s2}, []string{names[0], ch.name + ", run"}, check([]vStep{s1, s2}, false))
		r3, err := h.run(s1.w, s1.c, r2.cache)
		if err != nil {
			return fmt.Errorf("third run (%s -> %s; %s): %w", s1.c, ch.name, c2, err)
		}
		s3 := vStep{s1.w, s1.c, r3}
		names := []string{names[0], ch.name + ", run", names[2]}
		p.record([]vStep{s1, s2, s3}, names, check([]vStep{s1, s2, s3}, true))
		if r3.fp != s1.run.fp {
			return fmt.Errorf("the package hash of the third run is %s, not %s as in the first one", r3.fp, s1.run.fp)
		}
		settled := !(s1.c.cross && s1.w.brokenA) && !slices.ContainsFunc(s1.run.results, func(r MutantResult) bool { return len(r.unchecked) > 0 })
		if !settled {
			return nil
		}
		idle.Add(1)
		if len(r2.execs) > 0 {
			launched.Add(1)
			if verdictsOf(r2.results) != verdictsOf(s1.run.results) {
				differ.Add(1)
			}
		}
		// The second run is left out, so nothing but the first one can back the results.
		broken := check([]vStep{s1, s3}, true)
		if a, b := describe(s1.run.results), describe(r3.results); strings.ReplaceAll(b, ", reused", "") != a {
			broken["going back gives the same results"] = fmt.Sprintf("%s, not %s", b, a)
		}
		p.record([]vStep{s1, s2, s3}, names, broken)
		return nil
	}
	for _, st := range starts {
		for _, c := range st.cs {
			wg.Add(1)
			p.jobs <- func() error {
				defer wg.Done()
				r1, err := h.run(st.w, c, nil)
				if err != nil {
					return fmt.Errorf("first run (%s; %s): %w", c, st.w, err)
				}
				s1 := vStep{st.w, c, r1}
				p.record([]vStep{s1}, names, check([]vStep{s1}, false))
				toggled := c
				toggled.noInf = !c.noInf
				other := c
				other.cross, other.all = !c.cross, !c.cross
				for _, ch := range changes(st.w) {
					// A test that fails with a mutant infects it.
					for _, t := range []struct{ out, inf *string }{{&ch.w.out0B, &ch.w.inf0B}, {&ch.w.out0A, &ch.w.inf0A}, {&ch.w.out1A, &ch.w.inf1A}} {
						if *t.out == "fail" {
							*t.inf = ""
						}
					}
					cs := []vConfig{c, toggled}
					if ch.name == "no change" {
						cs = []vConfig{other}
					}
					for _, c2 := range cs {
						wg.Add(1)
						go func() { p.jobs <- func() error { return third(s1, ch, c2) } }()
					}
				}
				return nil
			}
		}
	}
	wg.Wait()
	p.finish(t)
	t.Logf("%d times back to a settled state, %d of them after a run that launched tests, %d after one with other verdicts", idle.Load(), launched.Load(), differ.Load())
	if !p.stopped.Load() && (launched.Load() == 0 || differ.Load() == 0) {
		t.Error("no second run could have led the third one astray")
	}
}

// verdictsOf returns the verdicts in rs as a string.
func verdictsOf(rs []MutantResult) string {
	var parts []string
	for _, r := range rs {
		parts = append(parts, fmt.Sprintf("M%d %s %s", r.ID, r.Status, r.KilledBy))
	}
	return strings.Join(parts, "; ")
}

// vPair is a case of two writers: runs in the worlds w1 and w2, which know nothing of each other, and
// then runs in each of the worlds of third.
type vPair struct {
	base   vWorld
	w1, w2 vWorld
	c1, c2 []vConfig
	third  []vWorld
	c3     []vConfig
}

// writerPairs returns the cases of two writers:
//
//   - Two branches, one of which rewrites F0 and the other one A's tests or B's tests, and then each of
//     them, and the merge of both. The merge has the scope of one branch and the tests of the other one, so
//     nothing that either has found out about M0 with the rewritten tests applies to it.
//   - Two runs in the same world with different flags: with and without --no-infection, of only M0 and of
//     both, and with and without time to run contended tests again. The entries have the same package hash.
func writerPairs() []vPair {
	var ps []vPair
	full := vConfig{cross: true, all: true}
	noInf := full
	noInf.noInf = true
	base := vWorld{out0B: "pass", out0A: "pass", out1A: "pass"}
	for _, o1 := range passFail() {
		for _, o2 := range passFail() {
			w1 := base
			w1.sv0, w1.out0A = 1, o1
			// A's tests. TestA is new, so its results are too.
			w2 := base
			w2.tvA, w2.out0A, w2.out1A = 1, o2, o1
			third := []vWorld{w1, w2}
			for _, o3 := range passFail() {
				m := w2
				m.sv0, m.out0A = 1, o3
				third = append(third, m)
			}
			ps = append(ps, vPair{base: base, w1: w1, w2: w2, c1: []vConfig{full}, c2: []vConfig{full, noInf}, third: third, c3: []vConfig{full}})
			// B's tests.
			w2 = base
			w2.tvB, w2.out0B = 1, o2
			third = []vWorld{w1, w2}
			for _, o3 := range passFail() {
				m := w1
				m.tvB, m.out0B = 1, o3
				third = append(third, m)
			}
			ps = append(ps, vPair{base: base, w1: w1, w2: w2, c1: []vConfig{{}, full}, c2: []vConfig{full}, third: third, c3: []vConfig{{}, full}})
		}
	}
	only0 := full
	only0.only0 = true
	for _, w := range []vWorld{
		{out0B: "pass", out0A: "fail", out1A: "pass"},
		{out0B: "pass", inf0B: "no", out0A: "pass", inf0A: "no", out1A: "fail"},
	} {
		n := w
		n.tvB = 1
		ps = append(ps, vPair{base: w, w1: n, w2: n, c1: []vConfig{only0, full}, c2: []vConfig{full, noInf}, third: []vWorld{n}, c3: []vConfig{full, noInf}})
	}
	over, short := full, full
	short.short = true
	over.short, over.over = true, true
	for _, crowd := range []string{"fails", "flips"} {
		for _, o := range passFail() {
			w := vWorld{crowdA: crowd, out0B: "pass", out0A: o, out1A: "pass"}
			n := w
			n.tvB = 1
			ps = append(ps, vPair{base: w, w1: n, w2: n, c1: []vConfig{over}, c2: []vConfig{over, short}, third: []vWorld{n}, c3: []vConfig{over, short}})
		}
	}
	return ps
}

// verifyTwoWriters checks runs that use the same cache directory at the same time (writerPairs). Both start
// from what a run in the base world has saved, or from an empty cache, and neither sees what the other one
// saves, as if each had looked up everything before the other one saved anything. Which of them saves last
// is tried both ways, because the newest entry wins. The third run finds the segments of both, and every one
// of its verdicts must be backed by the ledger of a single run. If it is the same as the first or the
// second run and the other one was in another world, it launches nothing.
func verifyTwoWriters(t *testing.T, h *vHarness) {
	p := newVPool()
	var wg sync.WaitGroup
	// Third runs that reused results of the first or the second writer in a union with results of both.
	var from1, from2, merged atomic.Int32
	sequence := func(x vPair, withBase, swap bool, c1, c2 vConfig) error {
		defer wg.Done()
		if p.stopped.Load() {
			return nil
		}
		w1, w2 := x.w1, x.w2
		if swap {
			w1, w2, c1, c2 = w2, w1, c2, c1
		}
		var steps []vStep
		var names []string
		var before vFiles
		if withBase {
			r0, err := h.run(x.base, vConfig{cross: true, all: true, short: c1.short}, nil)
			if err != nil {
				return fmt.Errorf("base run (%s): %w", x.base, err)
			}
			steps, names, before = []vStep{{x.base, vConfig{cross: true, all: true, short: c1.short}, r0}}, []string{"run without a cache"}, r0.cache
		}
		var writers []vStep
		for i, s := range []vStep{{w: w1, c: c1}, {w: w2, c: c2}} {
			r, err := h.run(s.w, s.c, before)
			if err != nil {
				return fmt.Errorf("writer %d (%s; %s): %w", i+1, s.c, s.w, err)
			}
			s.run = r
			own := append(slices.Clone(steps), s)
			p.record(own, append(slices.Clone(names), fmt.Sprintf("writer %d", i+1)), check(own, false))
			writers = append(writers, s)
		}
		union := maps.Clone(writers[0].run.cache)
		for path, b := range writers[1].run.cache {
			if old, ok := union[path]; ok && string(old) != string(b) {
				return fmt.Errorf("both writers have a file %s, with different contents", path)
			}
			union[path] = b
		}
		steps, names = append(steps, writers...), append(names, "writer 1", "writer 2, which does not see the results of writer 1")
		for _, w3 := range x.third {
			for _, c3 := range x.c3 {
				c3.short = c1.short
				r3, err := h.run(w3, c3, union)
				if err != nil {
					return fmt.Errorf("third run (%s; %s): %w", c3, w3, err)
				}
				all := append(slices.Clone(steps), vStep{w3, c3, r3})
				broken := check(all, false)
				why, err := h.sameViews(writers[0].run.cache, writers[1].run.cache, union, []string{writers[0].run.fp, writers[1].run.fp, r3.fp})
				if err != nil {
					return err
				}
				if why != "" {
					broken["the way the segments came together does not matter"] = why
				}
				for i, s := range writers {
					if other := writers[1-i]; s.w != w3 || s.c != c3 || other.run.fp == s.run.fp {
						continue
					}
					// The other writer is left out, so only this one, and the base run that it started from, can
					// back the results.
					maps.Copy(broken, check(append(slices.Clone(steps[:len(steps)-len(writers)]), s, all[len(all)-1]), true))
					[]*atomic.Int32{&from1, &from2}[i].Add(1)
				}
				if r3.fp != writers[0].run.fp && r3.fp != writers[1].run.fp && slices.ContainsFunc(r3.results, func(r MutantResult) bool { return r.Reused }) {
					merged.Add(1)
				}
				p.record(all, append(slices.Clone(names), "run with the results of both"), broken)
			}
		}
		return nil
	}
	for _, x := range writerPairs() {
		for _, c1 := range x.c1 {
			for _, c2 := range x.c2 {
				for _, withBase := range both {
					for _, swap := range both {
						wg.Add(1)
						p.jobs <- func() error { return sequence(x, withBase, swap, c1, c2) }
					}
				}
			}
		}
	}
	wg.Wait()
	p.finish(t)
	t.Logf("third runs that reused everything of writer 1: %d, of writer 2: %d; merges that reused something: %d", from1.Load(), from2.Load(), merged.Load())
	if !p.stopped.Load() && (from1.Load() == 0 || from2.Load() == 0 || merged.Load() == 0) {
		t.Error("the third runs do not use the results of both writers")
	}
}

// vSequence is a sequence of runs in one of the scopes below, and what is wrong with it.
type vSequence struct {
	h      *vHarness
	steps  []vStep
	names  []string
	broken map[string]string
}

// run makes one run with the files of the cache directory prev and of the seed (nil for none), adds it to the
// sequence, and checks it (check).
func (q *vSequence) run(name string, w vWorld, c vConfig, prev, seed vFiles) (*vRun, error) {
	r, err := q.h.runSeeded(w, c, prev, seed)
	if err != nil {
		return nil, fmt.Errorf("%s (%s; %s): %w", name, c, w, err)
	}
	q.steps, q.names = append(q.steps, vStep{w, c, r}), append(q.names, name)
	for rule, why := range check(q.steps, false) {
		q.fail(rule, name+": "+why)
	}
	return r, nil
}

func (q *vSequence) fail(rule, why string) {
	if q.broken == nil {
		q.broken = map[string]string{}
	}
	if _, ok := q.broken[rule]; !ok {
		q.broken[rule] = why
	}
}

// expectReused checks that the last run reused the verdict of the run from for M0, that it launched nothing
// with M0, and that the ledger of from alone backs the verdict.
func (q *vSequence) expectReused(from *vRun) {
	const rule = "valid results are reused"
	s := q.steps[len(q.steps)-1]
	got, want := s.run.results[0], from.results[0]
	if n := linesOf(s.run, 0); !got.Reused || n > 0 {
		q.fail(rule, fmt.Sprintf("M0 %s (reused %v), and %d lines in the ledger, although there is a valid %s", got.Status, got.Reused, n, want.Status))
	}
	if got.Status != want.Status || got.KilledBy != want.KilledBy || !vSameSet(got.Tests, want.Tests) {
		q.fail(rule, fmt.Sprintf("M0 is %s, not %s", describe([]MutantResult{got}), describe([]MutantResult{want})))
	}
	if broken, why := backedIn(s.w, s.c, s.verdict(got), from.execs); broken != "" {
		q.fail(rule, fmt.Sprintf("M0 %s is not backed by the run that it should come from: %s: %s", got.Status, broken, why))
	}
}

// expectEvaluated checks that the last run evaluated M0, and that its own ledger alone backs the verdict.
func (q *vSequence) expectEvaluated() {
	const rule = "contradictory and doubtful results are not reused"
	s := q.steps[len(q.steps)-1]
	got := s.run.results[0]
	if got.Reused || linesOf(s.run, 0) == 0 {
		q.fail(rule, fmt.Sprintf("M0 %s (reused %v), and %d lines in the ledger", got.Status, got.Reused, linesOf(s.run, 0)))
	}
	if broken, why := backedIn(s.w, s.c, s.verdict(got), s.run.execs); broken != "" {
		q.fail(rule, fmt.Sprintf("M0 %s is not backed by this run: %s: %s", got.Status, broken, why))
	}
}

// expectDoubts checks for which tests the last run took over a doubt.
func (q *vSequence) expectDoubts(want ...string) {
	if got := q.steps[len(q.steps)-1].run.marked; !vSameSet(got, want) {
		q.fail("doubts last until they are settled", fmt.Sprintf("the run took over doubts about %q, want %q", got, want))
	}
}

// linesOf returns the number of lines in the ledger of r that are about launches with mutant id active.
func linesOf(r *vRun, id int) int {
	return len(slices.DeleteFunc(slices.Clone(r.execs), func(e vExec) bool { return e.rec || e.base || e.id != id }))
}

// vSequences runs each of seqs, records what is wrong with it, and reports everything.
func vSequences(t *testing.T, h *vHarness, seqs []func(*vSequence) error) {
	t.Helper()
	p := newVPool()
	for _, seq := range seqs {
		p.jobs <- func() error {
			if p.stopped.Load() {
				return nil
			}
			q := &vSequence{h: h}
			err := seq(q)
			p.record(q.steps, q.names, q.broken)
			return err
		}
	}
	p.finish(t)
}

// unionOf returns the files that both runs left, which knew nothing of each other.
func unionOf(a, b *vRun) vFiles {
	files := maps.Clone(a.cache)
	maps.Copy(files, b.cache)
	return files
}

// verifyCandidates checks that a run finds the results for its code among those of several package hashes: a
// run in the world w1, one after F0 was rewritten, and one with the F0 of w1 again, but with another function
// of B rewritten, so that its package hash is new. The third run must take the verdict on M0 from the first
// one, although the entry of the second one is newer, and launch nothing for it.
func verifyCandidates(t *testing.T, h *vHarness) {
	full := vConfig{cross: true, all: true}
	noInf := full
	noInf.noInf = true
	type start struct {
		w  vWorld
		cs []vConfig
	}
	var starts []start
	for _, o0B := range passFail() {
		for _, o0A := range passFail() {
			for _, o1A := range passFail() {
				starts = append(starts, start{vWorld{out0B: o0B, out0A: o0A, out1A: o1A}, []vConfig{{}, {cross: true}, full, noInf}})
			}
		}
	}
	starts = append(starts,
		start{vWorld{out0B: "pass", inf0B: "no", out0A: "pass", inf0A: "no", out1A: "pass"}, []vConfig{full}}, // Uninfected
		start{vWorld{out0B: "pass", inf0B: "no", out0A: "fail", out1A: "pass"}, []vConfig{full}},              // Narrowed
		start{vWorld{trio: true, depB: true, out0B: "pass", outBE: "pass", outBV: "fail", out0A: "pass", out1A: "pass"}, []vConfig{{}, full}},
		start{vWorld{trio: true, depB: true, out0B: "pass", outBE: "pass", outBV: "pass", out0A: "pass", out1A: "pass"}, []vConfig{{}, full}},
		start{vWorld{out0B: "hang", out0A: "pass", out1A: "pass"}, []vConfig{{short: true}}}, // Timeout
	)
	// Second runs that came to another verdict on M0. Without them, the third run could not be led astray.
	var differ atomic.Int32
	var seqs []func(*vSequence) error
	for _, st := range starts {
		for _, c := range st.cs {
			for _, o0B := range passFail() {
				for _, o0A := range passFail() {
					for _, toggle := range both {
						seqs = append(seqs, func(q *vSequence) error {
							r1, err := q.run("run without a cache", st.w, c, nil, nil)
							if err != nil {
								return err
							}
							w2, c2 := st.w, c
							w2.sv0, w2.out0B, w2.out0A, w2.inf0B, w2.inf0A = 1, o0B, o0A, "", ""
							c2.noInf = c.noInf != toggle
							r2, err := q.run("rewrite F0, run", w2, c2, r1.cache, nil)
							if err != nil {
								return err
							}
							q.expectEvaluated()
							if verdictsOf(r2.results[:1]) != verdictsOf(r1.results[:1]) {
								differ.Add(1)
							}
							w3 := st.w
							w3.bver = 2
							r3, err := q.run("first F0 again, and rewrite another function of B, run", w3, c, r2.cache, nil)
							if err != nil {
								return err
							}
							q.expectReused(r1)
							if r3.fp == r1.fp || r3.fp == r2.fp {
								return fmt.Errorf("the package hash %s of the third run is not new", r3.fp)
							}
							return nil
						})
					}
				}
			}
		}
	}
	vSequences(t, h, seqs)
	t.Logf("%d second runs with another verdict on M0", differ.Load())
	if differ.Load() == 0 && os.Getenv("GOMUTATOR_VERIFY_FAST") == "" {
		t.Error("no second run could have led the third one astray")
	}
}

// verifyDisagree checks a run that finds the results of two others, which knew nothing of each other, for the
// same F0 and the same tests, but with another function of B rewritten, which changes the result of a test.
// If M0 is Killed according to one and Survived according to the other one, the run must evaluate it, and its
// own ledger alone must back the verdict, also if only one of them selected by infection. In all other cases, it must reuse the newest result that is valid
// with its limit: if both say the same, if one is Timeout because of a short --timeout, and if both have the
// same package hash.
func verifyDisagree(t *testing.T, h *vHarness) {
	full, short := vConfig{cross: true, all: true}, vConfig{short: true}
	noInf := full
	noInf.noInf = true
	var seqs []func(*vSequence) error
	var refused, agreed, limits, replaced atomic.Int32
	add := func(w1, w2 vWorld, c1, c2 vConfig, w3 vWorld, c3 vConfig) {
		seqs = append(seqs, func(q *vSequence) error {
			r1, err := q.run("run without a cache", w1, c1, nil, nil)
			if err != nil {
				return err
			}
			r2, err := q.run("run that does not see the results of the first one", w2, c2, nil, nil)
			if err != nil {
				return err
			}
			if _, err = q.run("rewrite another function of B, run with the results of both", w3, c3, unionOf(r1, r2), nil); err != nil {
				return err
			}
			st1, st2 := r1.results[0].Status, r2.results[0].Status
			switch {
			case r1.fp == r2.fp:
				replaced.Add(1)
				q.expectReused(r2)
			case st1 == st2:
				agreed.Add(1)
				q.expectReused(r2)
			case st1 == Timeout && !c3.short:
				limits.Add(1)
				q.expectReused(r2)
			case st2 == Timeout && !c3.short:
				limits.Add(1)
				q.expectReused(r1)
			case st1 == Timeout || st2 == Timeout:
				limits.Add(1)
				q.expectReused(r2)
			default:
				refused.Add(1)
				q.expectEvaluated()
			}
			return nil
		})
	}
	for _, o1 := range passFail() {
		for _, o2 := range passFail() {
			for _, o3 := range passFail() {
				for _, bver2 := range []int{0, 2} {
					for _, swap := range both {
						world := func(bver int, own, other string) vWorld {
							return vWorld{bver: bver, out0B: own, out0A: other, out1A: "pass"}
						}
						bver1, bver2 := 0, bver2
						if swap {
							bver1, bver2 = bver2, bver1
						}
						// The test that makes the difference is TestB, or TestA after TestB has passed.
						for _, c := range []vConfig{{}, full, noInf} {
							add(world(bver1, o1, "pass"), world(bver2, o2, "pass"), c, c, world(3, o3, "pass"), c)
						}
						for _, c := range []vConfig{full, noInf} {
							add(world(bver1, "pass", o1), world(bver2, "pass", o2), c, c, world(3, "pass", o3), c)
						}
					}
				}
			}
		}
	}
	// The run for which M0 survives does not select by infection, so its entry is not used in the other mode. It
	// counts all the same. With TestB not infected, the other one's is Narrowed, which --no-infection does not use.
	for _, inf0B := range []string{"", "no"} {
		world := func(bver int, out0A string) vWorld {
			return vWorld{bver: bver, out0B: "pass", inf0B: inf0B, out0A: out0A, out1A: "pass"}
		}
		for _, o3 := range passFail() {
			for _, c3 := range []vConfig{full, noInf} {
				add(world(0, "fail"), world(2, "pass"), full, noInf, world(3, o3), c3)
				add(world(2, "pass"), world(0, "fail"), noInf, full, world(3, o3), c3)
			}
		}
	}
	slow := func(bver int) vWorld { return vWorld{bver: bver, out0B: "slow", out0A: "pass", out1A: "pass"} }
	for _, c3 := range []vConfig{short, {}} {
		add(slow(0), slow(2), short, vConfig{}, slow(3), c3)
		add(slow(0), slow(2), vConfig{}, short, slow(3), c3)
	}
	vSequences(t, h, seqs)
	t.Logf("two results that disagree: %d, that agree: %d, with different limits: %d, with the same package hash: %d", refused.Load(), agreed.Load(), limits.Load(), replaced.Load())
	if (refused.Load() == 0 || agreed.Load() == 0 || limits.Load() == 0 || replaced.Load() == 0) && os.Getenv("GOMUTATOR_VERIFY_FAST") == "" {
		t.Error("a case does not occur")
	}
}

// verifyUncheckedSuppress checks what later runs make of a doubt about TestA with M0 (cache.Entry.Unchecked),
// which passes with M0 only while another launch is running, if there are results with other package hashes
// too:
//
//   - older: an older result of a run that saw TestA pass or fail reliably does not make the doubt go away. The
//     mutant is evaluated, and TestA is known to be contended. It does not matter whether the doubt is in the
//     store's own directory or in the seed.
//   - settled: a newer result without doubts, of a run with the same or another package hash that had time to
//     run TestA again, is reused, and the doubt does not come back, not even for a run after F0 was rewritten.
//   - seed: a newer Survived without doubts that is in the seed changes nothing about a doubt in the store's
//     own directory, whether F0 was rewritten since or not. Once a run has settled it there, it is gone.
//   - other tests: a run in between, for which TestA does not cover M0, does not hide the doubt from a later
//     one for which it does again.
//   - other test: a newer Killed by TestB, for which TestA was not run, is reused, but does not settle the doubt.
//     It is still there when TestB was rewritten and does not detect M0 any more.
//   - other version: a run in between with TestA rewritten settles what the new version does with M0. The result
//     from before the doubt is still not used once TestA is as before.
//   - time limit: the same goes for a newer Timeout of TestB. A run with a longer limit does not use the result
//     from before the doubt.
//   - not covered: M0 is evaluated even if TestA does not cover it now. There is no doubt to take over then.
func verifyUncheckedSuppress(t *testing.T, h *vHarness) {
	over := vConfig{cross: true, all: true, short: true, over: true}
	timely := over
	timely.over = false
	// In this world, TestA detects M0 if it runs alone.
	flips := vWorld{crowdA: "flips", out0B: "pass", out0A: "fail", out1A: "pass"}
	// This one has the same package hash and the same hashes of the tests. Only the environment differs.
	calm := func(out0A string) vWorld { return vWorld{out0B: "pass", out0A: out0A, out1A: "pass"} }
	at := func(w vWorld, bver, sv0 int) vWorld { w.bver, w.sv0 = bver, sv0; return w }
	uncovered := func(w vWorld, bver int) vWorld { w.bver, w.acode = bver, 1; return w }
	// doubtful makes a run without a cache that ends with the doubt, and with none about TestA with M1, which
	// would look the same to expectDoubts. Whether TestA overlaps another launch depends on the machine, so it
	// may take more than one attempt.
	doubtful := func(q *vSequence, c vConfig) (*vRun, error) {
		for range 10 {
			n := len(q.steps)
			r, err := q.run("run without a cache that has no time to check TestA again", flips, c, nil, nil)
			if err != nil {
				return nil, err
			}
			if m0, m1 := r.results[0], r.results[1]; m0.Status == Survived && slices.Equal(m0.unchecked, []string{vTestA}) && len(m1.unchecked) == 0 {
				return q.steps[n].run, nil
			}
			q.steps, q.names = q.steps[:n], q.names[:n]
		}
		return nil, errors.New("no run has a doubt about TestA with M0 alone")
	}
	var seqs []func(*vSequence) error
	for _, noInf := range both {
		over, timely := over, timely
		over.noInf, timely.noInf = noInf, noInf
		seqs = append(seqs, func(q *vSequence) error { // other test
			r1, err := doubtful(q, over)
			if err != nil {
				return err
			}
			w2 := at(flips, 2, 0)
			w2.out0B = "fail"
			r2, err := q.run("TestB detects M0 because of the environment, run", w2, timely, r1.cache, nil)
			if err != nil {
				return err
			}
			q.expectEvaluated()
			if by := r2.results[0].KilledBy; by != vTestB {
				q.fail("sequence is as intended", fmt.Sprintf("M0 is killed by %q, not by TestB", by))
			}
			w3 := w2
			w3.bver = 3
			r3, err := q.run("rewrite another function of B, run", w3, timely, r2.cache, nil)
			if err != nil {
				return err
			}
			q.expectReused(r2)
			w4 := at(flips, 3, 0)
			w4.tvTestB = 1
			r4, err := q.run("rewrite TestB, which does not detect M0 any more, run", w4, timely, r3.cache, nil)
			if err != nil {
				return err
			}
			q.expectEvaluated()
			q.expectDoubts(vTestA)
			if r4.results[0].Status != Killed {
				q.fail("a doubt is settled", fmt.Sprintf("M0 %s, but TestA detects it", r4.results[0].Status))
			}
			return nil
		}, func(q *vSequence) error { // other version
			r1, err := q.run("run without a cache", at(calm("pass"), 2, 0), timely, nil, nil)
			if err != nil {
				return err
			}
			r2, err := doubtful(q, over)
			if err != nil {
				return err
			}
			w3 := at(flips, 3, 0)
			w3.tvA, w3.out0A = 1, "pass"
			r3, err := q.run("rewrite TestA, which does not detect M0 any more, run with the results of both", w3, timely, unionOf(r1, r2), nil)
			if err != nil {
				return err
			}
			q.expectEvaluated()
			q.expectDoubts(vTestA)
			if _, err := q.run("first version of TestA again, run", at(flips, 3, 0), timely, r3.cache, nil); err != nil {
				return err
			}
			// The hint about TestA is gone, so whether this run notices that it is contended depends on the machine.
			q.expectEvaluated()
			return nil
		}, func(q *vSequence) error { // time limit
			r1, err := q.run("run without a cache", at(calm("pass"), 2, 0), timely, nil, nil)
			if err != nil {
				return err
			}
			r2, err := doubtful(q, over)
			if err != nil {
				return err
			}
			w3 := at(flips, 3, 0)
			w3.out0B = "slow"
			r3, err := q.run("TestB is slow because of the environment, run with the results of both", w3, timely, unionOf(r1, r2), nil)
			if err != nil {
				return err
			}
			q.expectEvaluated()
			if st := r3.results[0].Status; st != Timeout {
				q.fail("sequence is as intended", fmt.Sprintf("M0 %s, not Timeout", st))
			}
			long := timely
			long.short = false
			r4, err := q.run("run with the default limit", at(flips, 3, 0), long, r3.cache, nil)
			if err != nil {
				return err
			}
			q.expectEvaluated()
			q.expectDoubts(vTestA)
			if r4.results[0].Status != Killed {
				q.fail("a doubt is settled", fmt.Sprintf("M0 %s, but TestA detects it", r4.results[0].Status))
			}
			return nil
		})
		for _, old := range passFail() {
			for _, bver := range []int{0, 2} {
				for _, x := range []struct {
					c3     vConfig
					seeded bool // the doubt is in the seed
				}{{timely, false}, {over, false}, {timely, true}} {
					seqs = append(seqs, func(q *vSequence) error { // older
						r1, err := q.run("run without a cache", at(calm(old), bver, 0), timely, nil, nil)
						if err != nil {
							return err
						}
						r2, err := doubtful(q, over)
						if err != nil {
							return err
						}
						prev, seed := unionOf(r1, r2), vFiles(nil)
						if x.seeded {
							prev, seed = r1.cache, r2.cache
						}
						r3, err := q.run("rewrite another function of B, run with the results of both", at(flips, 3, 0), x.c3, prev, seed)
						if err != nil {
							return err
						}
						q.expectEvaluated()
						q.expectDoubts(vTestA)
						if !x.c3.over && r3.results[0].Status != Killed {
							q.fail("a doubt is settled", fmt.Sprintf("M0 %s, but TestA detects it", r3.results[0].Status))
						}
						return nil
					})
				}
				for _, seeded := range both { // the reliable result is newer, but in the seed
					seqs = append(seqs, func(q *vSequence) error { // other tests
						r2, err := doubtful(q, over)
						if err != nil {
							return err
						}
						r3, err := q.run("rewrite A's code, so that TestA does not cover M0, run", uncovered(flips, 2), timely, r2.cache, nil)
						if err != nil {
							return err
						}
						q.expectEvaluated()
						q.expectDoubts()
						r1, err := q.run("run without a cache, whose results are the seed or older than all others", at(calm(old), bver, 0), timely, nil, nil)
						if err != nil {
							return err
						}
						prev, seed := r3.cache, r1.cache
						if !seeded {
							// Make the first two runs once more, so that their results are newer.
							if r2, err = doubtful(q, over); err != nil {
								return err
							}
							if r3, err = q.run("rewrite A's code, so that TestA does not cover M0, run with the results of both", uncovered(flips, 2), timely, unionOf(r1, r2), nil); err != nil {
								return err
							}
							prev, seed = r3.cache, nil
						}
						r4, err := q.run("first code of A again, and rewrite another function of B, run", at(flips, 3, 0), timely, prev, seed)
						if err != nil {
							return err
						}
						q.expectEvaluated()
						q.expectDoubts(vTestA)
						if r4.results[0].Status != Killed {
							q.fail("a doubt is settled", fmt.Sprintf("M0 %s, but TestA detects it", r4.results[0].Status))
						}
						return nil
					})
				}
				seqs = append(seqs, func(q *vSequence) error { // settled
					r1, err := doubtful(q, over)
					if err != nil {
						return err
					}
					w2 := at(flips, bver, 0)
					w2.out0A = old
					r2, err := q.run("run with time to check TestA again", w2, timely, r1.cache, nil)
					if err != nil {
						return err
					}
					q.expectEvaluated()
					q.expectDoubts(vTestA)
					r3, err := q.run("rewrite another function of B, run", at(w2, 3, 0), timely, r2.cache, nil)
					if err != nil {
						return err
					}
					q.expectReused(r2)
					q.expectDoubts()
					if _, err := q.run("rewrite F0, run", at(w2, 3, 1), timely, r3.cache, nil); err != nil {
						return err
					}
					q.expectEvaluated()
					q.expectDoubts()
					return nil
				})
				for sv0 := range 2 {
					seqs = append(seqs, func(q *vSequence) error { // seed
						r1, err := doubtful(q, over)
						if err != nil {
							return err
						}
						seed, err := q.run("run without a cache whose results are the seed from now on", at(calm("pass"), bver, 0), timely, nil, nil)
						if err != nil {
							return err
						}
						r3, err := q.run("rewrite another function of B (and F0, if its version is 1), run with the results of the first run and the seed", at(flips, 3, sv0), timely, r1.cache, seed.cache)
						if err != nil {
							return err
						}
						q.expectEvaluated()
						q.expectDoubts(vTestA)
						if r3.results[0].Status != Killed {
							q.fail("a doubt is settled", fmt.Sprintf("M0 %s, but TestA detects it", r3.results[0].Status))
						}
						if _, err := q.run("rewrite F0, run with the seed", at(flips, 3, 1-sv0), timely, r3.cache, seed.cache); err != nil {
							return err
						}
						q.expectDoubts()
						return nil
					})
				}
			}
		}
	}
	for _, seeded := range []string{"", "doubt", "other"} { // what is in the seed
		seqs = append(seqs, func(q *vSequence) error { // not covered
			var rs [2]*vRun // the doubt, and the other result, which is older unless it is in the seed
			for _, i := range map[bool][]int{true: {0, 1}, false: {1, 0}}[seeded == "other"] {
				var err error
				if i == 0 {
					rs[i], err = doubtful(q, over)
				} else {
					rs[i], err = q.run("run without a cache for which TestA does not cover M0", uncovered(flips, 2), timely, nil, nil)
				}
				if err != nil {
					return err
				}
			}
			prev, seed := unionOf(rs[0], rs[1]), vFiles(nil)
			switch seeded {
			case "doubt":
				prev, seed = rs[1].cache, rs[0].cache
			case "other":
				prev, seed = rs[0].cache, rs[1].cache
			}
			if _, err := q.run("rewrite another function of B, run with the results of both", uncovered(flips, 3), timely, prev, seed); err != nil {
				return err
			}
			q.expectEvaluated()
			q.expectDoubts()
			return nil
		})
	}
	vSequences(t, h, seqs)
}

// sameViews compares what a run with each of the package hashes fps finds in stores that hold the
// segments of both a and b, whose union is union: all in the store's own directory, written in either
// order, all in the seed, and those of one in the seed of the other. The last one is only the same if nothing
// is Unchecked, because the seed cannot settle a doubt of the store's own directory (cache.SegmentStore).
// It returns an explanation if there is a difference.
func (h *vHarness) sameViews(a, b, union vFiles, fps []string) (string, error) {
	dir := h.newDir()
	at := func(name string, files ...vFiles) (string, error) {
		d := filepath.Join(dir, name)
		for _, f := range files {
			if err := f.write(d); err != nil {
				return "", err
			}
		}
		return d, nil
	}
	dirs := map[string]string{}
	for name, files := range map[string][]vFiles{"union": {union}, "a": {a}, "b": {b}, "a, b": {a, b}, "b, a": {b, a}, "none": nil} {
		var err error
		if dirs[name], err = at(name, files...); err != nil {
			return "", err
		}
	}
	for _, fp := range fps {
		type view struct{ current, previous *cache.Package }
		look := func(own, seed string) view {
			return view{openStore(dirs[own], dirs[seed]).Current(vPkgB, fp), openStore(dirs[own], dirs[seed]).Previous(vPkgB, fp)}
		}
		want := look("union", "none")
		others := [][2]string{{"a, b", "none"}, {"b, a", "none"}, {"none", "union"}}
		doubt := false
		for _, name := range []string{"a", "b"} {
			for _, f := range fps {
				if p := openStore(dirs[name], "").Previous(vPkgB, f); p != nil {
					for _, e := range p.Mutants {
						doubt = doubt || len(e.Unchecked) > 0
					}
				}
			}
		}
		if !doubt {
			others = append(others, [2]string{"a", "b"}, [2]string{"b", "a"})
		}
		for _, o := range others {
			if got := look(o[0], o[1]); !reflect.DeepEqual(got, want) {
				return fmt.Sprintf("with the segments %q and the seed %q, the hash %s finds %+v and %+v, not %+v and %+v", o[0], o[1], fp, got.current, got.previous, want.current, want.previous), nil
			}
		}
	}
	return "", nil
}

// passedAlone reports whether ledger, the ledger of one run, backs that test t passed alone with its
// current content and no mutant active: either both natural-order recording passes passed (passes
// that vary the map order are not counted, because they do not run the same way as an evaluation
// launch; this catches the breakage that accepts the reordered passes alone as evidence in the fail1
// world), or an alone check with no mutant active passed.
func passedAlone(w vWorld, t string, ledger []vExec) bool {
	recs := 0
	for _, e := range ledger {
		if e.test != t || e.version != w.version(t) || e.result != "pass" {
			continue
		}
		if e.base {
			return true
		}
		if e.rec && !e.reordered {
			recs++
		}
	}
	return recs >= 2
}

// aloneFailed reports whether ledger, the ledger of one run, shows that there was no evidence that
// test t passes alone with its current content: an alone check with no mutant active failed or timed
// out twice, the second time with nothing else running, and nothing else shows that it passes. A
// failure in the coverage measurement does not count (whether the test fails there now depends on
// the current world).
func aloneFailed(w vWorld, t string, ledger []vExec) bool {
	all, quiet := 0, 0
	for _, e := range ledger {
		if e.base && !e.cov && e.test == t && e.version == w.version(t) && e.result != "pass" {
			all++
			if !e.loud {
				quiet++
			}
		}
	}
	return !passedAlone(w, t, ledger) && all >= 2 && quiet > 0
}

// uninfected reports whether ledger, the ledger of one run, backs that test t was recorded with its
// current content and the current scope without infecting mutant id. This holds when no recording
// failed, none infected id, and all recordPasses passes were made (2 in natural order, and 2 that
// vary the map order, ascending and descending). This is the guard: if the passes disagree, nothing
// is narrowed, and an infection seen only in a reordered pass also counts as an infection here. If
// neither of the 2 natural-order passes reached a wrapped map range, the reordered passes are not
// needed (reordering changes nothing, so the runner skips them). If even one of them did, both the
// ascending and the descending pass are needed (this catches the breakage that substitutes another
// order for one of the two, and the breakage that skips them after looking at only one of the
// natural-order passes).
//
// A recording that failed while another launch was running is made again, so it does not count.
func uninfected(w vWorld, id int, t string, ledger []vExec) bool {
	natural, maps, reordered := 0, false, map[string]bool{}
	for _, e := range ledger {
		if !e.rec || e.loud && e.result == "fail" || e.test != t || e.version != w.version(t) || id == 0 && e.sv0 != w.sv0 {
			continue
		}
		if e.result != "pass" || slices.Contains(e.infected, id) {
			return false
		}
		if e.reordered {
			reordered[e.order] = true
		} else {
			natural++
			maps = maps || e.maps
		}
	}
	return natural >= 2 && (!maps || reordered["asc"] && reordered["desc"])
}

// infectionScope is the case of selecting tests by infection. The first run executes the
// combinations of result and infection (infects, does not infect, only in the first pass, only in
// the second and later passes, only in the passes that vary the map order, recording fails) of M0
// in TestB and TestA and of M1 in TestA, and the worlds where A fails with no mutant active, under
// the three forms of --cross-package, with and without --no-infection. The changes are: none,
// rewriting B's tests, rewriting A's tests, rewriting F0 (which also picks the infections again),
// and A being fixed by the environment. The second run uses all configurations if nothing changed,
// and otherwise the same --cross-package as the first run, with and without --no-infection (pairs
// that do not infect are generated only with the result pass).
func infectionScope() vScope {
	type pair struct{ out, inf string }
	// {"fail", "fail"} is a test whose recording fails, that passes the alone check with no mutant
	// active, and that fails with the mutant active (it exercises the evidence that a test passes
	// alone). fail1 is a test where only the first recording pass fails and the second does not
	// infect (if one recording is enough to conclude that it passes alone or is not infected, it
	// slips past the guard and the alone check). failhang is a test whose recording fails and whose
	// alone check with no mutant active times out (if a timeout counts as a pass, a test that never
	// finishes is used alone). {"fail", "order"} is a test that is not infected in the
	// natural-order recordings, is infected only in the passes that vary the map order, and fails
	// in the evaluation launch (the FirstBig form; without looking at the reordered passes it is
	// taken as not infected and left out).
	bPairs := []pair{{"pass", ""}, {"fail", ""}, {"pass", "no"}, {"fail", "first"}, {"fail", "second"}, {"fail", "order"}, {"pass", "fail"},
		{"fail", "fail"}, {"pass", "fail1"}, {"fail", "fail1"}, {"pass", "failhang"}, {"fail", "failhang"}}
	a0Pairs := []pair{{"pass", ""}, {"fail", ""}, {"pass", "no"}, {"fail", "first"}}
	a1Pairs := []pair{{"pass", ""}, {"fail", ""}, {"pass", "no"}}
	simple := []pair{{"pass", ""}, {"fail", ""}, {"pass", "no"}}
	var ws []vWorld
	for _, b := range bPairs {
		for _, a0 := range a0Pairs {
			for _, a1 := range a1Pairs {
				ws = append(ws, vWorld{out0B: b.out, inf0B: b.inf, out0A: a0.out, inf0A: a0.inf, out1A: a1.out, inf1A: a1.inf})
			}
		}
		for _, a0 := range []pair{{"pass", ""}, {"pass", "no"}} {
			ws = append(ws, vWorld{brokenA: true, out0B: b.out, inf0B: b.inf, out0A: a0.out, inf0A: a0.inf, out1A: "pass"})
		}
	}
	// Limited pairs (to save time, A only passes without infection, and the only change is "no
	// change"). Each is paired with a breakage that no other world catches. asc and desc are for
	// the breakage that substitutes another order for one of the two. map2 is for the breakage that
	// decides to skip the reordered passes from the first natural-order pass alone, and the
	// breakage that does not record the third wave. fail2 is for the breakage that accepts the
	// first natural-order recording alone as evidence that a test passes alone. fast is for the
	// breakage that leaves out fast tests, and the breakage that reports the Uninfected mark in a
	// --no-infection run (a Survived decided only by fast tests is not Narrowed, so it is reused).
	// They come first so that they are hit early when trying out breakages with
	// GOMUTATOR_VERIFY_FAST.
	limited := []pair{{"fail", "asc"}, {"fail", "desc"}, {"fail", "map2"}, {"fail", "fail2"}}
	var lws []vWorld
	for _, b := range limited {
		lws = append(lws, vWorld{out0B: b.out, inf0B: b.inf, out0A: "pass", inf0A: "no", out1A: "pass", inf1A: "no"})
	}
	lws = append(lws, vWorld{fast: true, out0B: "pass", inf0B: "no", out0A: "pass", inf0A: "no", out1A: "pass", inf1A: "no"})
	ws = append(lws, ws...)
	change := func(w vWorld) []vChange {
		cs := []vChange{{"no change", w}}
		if w.inf0B == "failhang" || w.fast || slices.ContainsFunc(limited, func(b pair) bool { return b.inf == w.inf0B }) {
			// Worlds with a test that never finishes wait for the limit at every alone check, so
			// use only "no change" for them (to save time). The same goes for the limited pairs.
			return cs
		}
		for _, b := range bPairs {
			if b.inf == "failhang" {
				continue // not used as the target of a change (same reason)
			}
			n := w
			n.tvB, n.out0B, n.inf0B = w.tvB+1, b.out, b.inf
			cs = append(cs, vChange{"rewrite B's tests", n})
		}
		for _, a0 := range a0Pairs {
			for _, a1 := range a1Pairs {
				n := w
				n.tvA, n.out0A, n.inf0A, n.out1A, n.inf1A = w.tvA+1, a0.out, a0.inf, a1.out, a1.inf
				cs = append(cs, vChange{"rewrite A's tests", n})
			}
		}
		for _, b := range simple {
			for _, a0 := range simple {
				n := w
				n.sv0, n.out0B, n.inf0B, n.out0A, n.inf0A = 1-w.sv0, b.out, b.inf, a0.out, a0.inf
				cs = append(cs, vChange{"rewrite F0", n})
			}
		}
		if w.brokenA {
			n := w
			n.brokenA = false
			cs = append(cs, vChange{"A is fixed by the environment", n})
		}
		return cs
	}
	first := configsInf(both, offOnly, offOnly, both)
	secondFor := func(c vConfig, ch vChange) []vConfig {
		if ch.name == "no change" {
			return first
		}
		var cs []vConfig
		for _, ni := range both {
			c2 := c
			c2.noInf = ni
			cs = append(cs, c2)
		}
		return cs
	}
	return vScope{first: ws, firstCfg: first, change: change, secondFor: secondFor}
}

// stateScope is the case where B has three tests (TestB, TestBE and TestBV, all covering M0). The
// first run executes every combination of the result and infection of M0 in each of the three
// (infected and passes, infected and fails, not infected and passes), with and without state shared
// between the tests (TestB dirties it, TestBE cleans it, TestBV fails when it is dirty), without
// --cross-package and in full mode, with and without --no-infection. It goes through the path where
// the narrowed set of tests is not empty but smaller than the unit, and the path where only the
// narrowed set fails regardless of the mutation. The changes are: none, and rewriting B's tests
// (toggling the state, the infection of TestBE, or the result of TestBV). The second run uses all
// configurations if nothing changed, and otherwise the same --cross-package as the first run, with
// and without --no-infection.
func stateScope() vScope {
	type pair struct{ out, inf string }
	pairs := []pair{{"pass", ""}, {"fail", ""}, {"pass", "no"}}
	var ws []vWorld
	for _, d := range pairs {
		for _, e := range pairs {
			for _, v := range pairs {
				for _, dirty := range both {
					ws = append(ws, vWorld{trio: true, dirty: dirty, out0B: d.out, inf0B: d.inf, outBE: e.out, infBE: e.inf,
						outBV: v.out, infBV: v.inf, out0A: "pass", out1A: "pass"})
				}
			}
		}
	}
	change := func(w vWorld) []vChange {
		cs := []vChange{{"no change", w}}
		n := w
		n.tvB, n.dirty = w.tvB+1, !w.dirty
		cs = append(cs, vChange{"rewrite B's tests (state)", n})
		n = w
		n.tvB = w.tvB + 1
		if n.infBE == "no" {
			n.infBE = ""
		} else {
			n.infBE, n.outBE = "no", "pass"
		}
		cs = append(cs, vChange{"rewrite B's tests (infection of TestBE)", n})
		if w.infBV == "" {
			n = w
			n.tvB = w.tvB + 1
			if w.outBV == "pass" {
				n.outBV = "fail"
			} else {
				n.outBV = "pass"
			}
			cs = append(cs, vChange{"rewrite B's tests (result of TestBV)", n})
		}
		return cs
	}
	first := []vConfig{{}, {noInf: true}, {cross: true, all: true}, {cross: true, all: true, noInf: true}}
	secondFor := func(c vConfig, ch vChange) []vConfig {
		if ch.name == "no change" {
			return first
		}
		c1, c2 := c, c
		c1.noInf, c2.noInf = false, true
		return []vConfig{c1, c2}
	}
	return vScope{first: ws, firstCfg: first, change: change, secondFor: secondFor}
}

// dependentScope is the case where tests depend on each other, so that they fail when run alone: in
// B, TestBV needs TestB, and in A, TestA needs TestA0. The first run executes the combinations of
// the results and infections of M0 in B's tests, of which tests depend on others, of whether TestA
// fails with no mutant active even when all tests run, and of the results of TestA, without
// --cross-package and in full mode, with and without --no-infection. The changes are:
//
//   - None.
//   - Rewriting B's tests or another function of B so that TestBV starts or stops to depend on TestB
//     (the latter leaves the hashes of the tests as they are), and the same for TestA by rewriting
//     A's tests.
//   - Rewriting only TestB, so that the result of TestBV, which depends on it, changes.
//   - Rewriting another function of B so that TestB, which still runs with all others, covers M0 no
//     longer, or so that TestA depends on another test instead of TestBV.
//   - TestA being fixed by the environment.
//
// The second run uses all configurations if nothing changed, and otherwise the same --cross-package
// as the first run, with and without --no-infection.
func dependentScope() vScope {
	type pair struct{ out, inf string }
	var ws []vWorld
	for _, d := range []pair{{"pass", ""}, {"fail", ""}, {"pass", "no"}, {"pass", "fail"}} {
		for _, v := range passFail() {
			for _, depB := range both {
				for _, a := range []vWorld{
					{out0A: "pass", out1A: "pass"},
					{depA: true, out0A: "pass", out1A: "fail"},
					{depA: true, out0A: "fail", out1A: "pass"},
					{depA: true, brokenA: true, out0A: "pass", out1A: "pass"},
				} {
					w := a
					w.trio, w.depB, w.out0B, w.inf0B, w.outBE, w.outBV = true, depB, d.out, d.inf, "pass", v
					ws = append(ws, w)
				}
			}
		}
	}
	for _, v := range passFail() {
		for _, a0 := range passFail() {
			ws = append(ws, vWorld{trio: true, depB: true, pairA: true, out0B: "pass", outBE: "pass", outBV: v, out0A: a0, out1A: "pass"})
		}
	}
	change := func(w vWorld) []vChange {
		cs := []vChange{{"no change", w}}
		n := w
		n.tvB, n.depB = w.tvB+1, !w.depB
		cs = append(cs, vChange{"rewrite B's tests", n})
		n = w
		n.bver, n.depB = 2-w.bver, !w.depB
		cs = append(cs, vChange{"rewrite another function of B", n})
		if w.depB {
			n = w
			n.tvTestB, n.outBV = w.tvTestB+1, map[string]string{"pass": "fail", "fail": "pass"}[w.outBV]
			cs = append(cs, vChange{"rewrite TestB", n})
			n = w
			n.bver = 1
			cs = append(cs, vChange{"rewrite another function of B, so that TestB does not cover M0", n})
		}
		if w.pairA {
			n = w
			n.bver, n.depA, n.depB = 2, w.depB, w.depA
			return append(cs, vChange{"rewrite another function of B, so that TestA depends on another test instead of TestBV", n})
		}
		n = w
		n.tvA, n.depA, n.brokenA = w.tvA+1, !w.depA, false
		cs = append(cs, vChange{"rewrite A's tests", n})
		if w.brokenA {
			n = w
			n.brokenA = false
			cs = append(cs, vChange{"A is fixed by the environment", n})
		}
		return cs
	}
	first := []vConfig{{}, {noInf: true}, {cross: true, all: true}, {cross: true, all: true, noInf: true}}
	secondFor := func(c vConfig, ch vChange) []vConfig {
		if ch.name == "no change" {
			return first
		}
		c1, c2 := c, c
		c1.noInf, c2.noInf = false, true
		return []vConfig{c1, c2}
	}
	return vScope{first: ws, firstCfg: first, change: change, secondFor: secondFor}
}

// contentionScope is the case where launches that run at the same time affect each other, and the
// case where something happens to a launch once. In the first run, TestA (which runs against M0 and M1
// at the same time) and TestBV (which is recorded and checked alone at the same time as B's other
// tests) fail, do not finish, or behave the other way round, while another launch is running. This is
// combined with the results of both tests and with whether the mutants infect them. In the other
// worlds, each of the launches (alone and of all tests together) stalls or fails once. The changes
// are: none, rewriting the tests so that they start or stop to behave that way, and rewriting F0. The
// second run uses the same --cross-package as the first run, with and without --no-infection.
func contentionScope() vScope {
	type pair struct{ out, inf string }
	var ws []vWorld
	for _, stall := range []string{"stall", "stallfail", "failonce"} {
		for _, w := range []vWorld{
			{out0B: stall, out0A: "pass", out1A: "pass"},
			{out0B: "pass", out0A: stall, out1A: "pass"},
			{out0B: "pass", out0A: "fail", out1A: stall},
			{out0B: "pass", out0A: "pass", out1A: stall, crowdA: "flips"},
			{out0B: "pass", out0A: stall, out1A: "fail", depA: true},
			{trio: true, out0B: "pass", outBE: "pass", outBV: stall, depB: true, out0A: "pass", out1A: "pass"},
		} {
			ws = append(ws, w)
		}
	}
	// All tests together never finish, after a test was left out.
	ws = append(ws, vWorld{trio: true, out0B: "pass", inf0B: "no", outBE: "pass", outBV: "hang", depB: true, out0A: "pass", out1A: "pass"})
	for _, crowd := range [][2]string{{"fails", ""}, {"flips", ""}, {"waits", ""}, {"", "fails"}, {"fails", "flips"}, {"flips", "fails"}} {
		vs := []pair{{"pass", ""}, {"fail", ""}, {"pass", "no"}}
		if crowd[0] == "waits" {
			vs = vs[:1] // it waits for the limit, so leave out what does not concern TestA (to save time)
		}
		for _, a0 := range passFail() {
			for _, a1 := range []pair{{"pass", ""}, {"fail", ""}, {"pass", "no"}} {
				for _, v := range vs {
					ws = append(ws, vWorld{trio: true, crowdA: crowd[0], crowdBV: crowd[1], out0B: "pass", inf0B: "no", outBE: "pass", infBE: "no",
						outBV: v.out, infBV: v.inf, out0A: a0, out1A: a1.out, inf1A: a1.inf})
				}
			}
		}
	}
	toggle := map[string]string{"": "flips", "fails": "", "flips": "fails", "waits": ""}
	change := func(w vWorld) []vChange {
		cs := []vChange{{"no change", w}}
		n := w
		n.tvA, n.crowdA = w.tvA+1, toggle[w.crowdA]
		cs = append(cs, vChange{"rewrite A's tests", n})
		if w.trio {
			n = w
			n.tvB, n.crowdBV = w.tvB+1, toggle[w.crowdBV]
			cs = append(cs, vChange{"rewrite B's tests", n})
		}
		n = w
		n.sv0 = 1 - w.sv0
		return append(cs, vChange{"rewrite F0", n})
	}
	// The limit is short because of the launches that stall.
	first := []vConfig{{short: true}, {short: true, noInf: true}, {cross: true, all: true, short: true}, {cross: true, all: true, short: true, noInf: true}}
	secondFor := func(c vConfig, _ vChange) []vConfig {
		c1, c2 := c, c
		c1.noInf, c2.noInf = false, true
		return []vConfig{c1, c2}
	}
	return vScope{first: ws, firstCfg: first, change: change, secondFor: secondFor}
}

// leftoverScope is the case where a launch that was stopped at its limit leaves a file behind that
// makes a later launch fail, whatever the mutation. Each test has a file of its own, or all tests of
// both test sources use the same one. TestA or TestB never finish, or not in the first launch. TestA0
// passes with every mutant and runs before TestA. So with --parallel 1 and the same file, what TestA
// leaves behind with M0 makes TestA0 fail with M1, and what it leaves behind when M0 is settled makes
// TestA0 fail with M1 once more. With --parallel 4, TestA is stopped with both mutants at once. There
// are no changes. The second run uses the same --parallel as the first run, with and without
// --no-infection.
func leftoverScope() vScope {
	var ws []vWorld
	for _, litter := range []string{"own", "shared"} {
		for _, o := range [][3]string{
			{"pass", "hang", "pass"}, {"pass", "hang", "fail"}, {"pass", "pass", "hang"}, {"pass", "fail", "hang"}, {"pass", "hang", "hang"},
			{"pass", "stall", "pass"}, {"pass", "stall", "fail"}, {"pass", "stallfail", "pass"},
			{"hang", "pass", "pass"}, {"hang", "pass", "fail"}, {"stall", "pass", "pass"}, {"stall", "hang", "pass"}, {"stallfail", "pass", "pass"},
		} {
			ws = append(ws, vWorld{litter: litter, pairA: true, out0B: o[0], out0A: o[1], out1A: o[2]})
		}
		for _, o := range [][2]string{{"hang", "pass"}, {"hang", "fail"}, {"stall", "pass"}} {
			ws = append(ws, vWorld{litter: litter, depA: true, out0B: "pass", out0A: o[0], out1A: o[1]})
		}
	}
	var first []vConfig
	for _, one := range both {
		for _, noInf := range both {
			first = append(first, vConfig{cross: true, all: true, short: true, one: one, noInf: noInf})
		}
	}
	change := func(w vWorld) []vChange { return []vChange{{"no change", w}} }
	secondFor := func(c vConfig, _ vChange) []vConfig {
		c1, c2 := c, c
		c1.noInf, c2.noInf = false, true
		return []vConfig{c1, c2}
	}
	return vScope{first: ws, firstCfg: first, change: change, secondFor: secondFor}
}

// uncheckedScope is the case where there is no time in the first run to run TestA, which behaves
// differently while another launch is running, again for the mutants that survived it. The results of
// M0 and M1 in TestA are combined. The changes are the same as in contentionScope. The second run
// is made with and without time for it.
func uncheckedScope() vScope {
	var ws []vWorld
	for _, crowd := range []string{"fails", "flips"} {
		for _, a0 := range passFail() {
			for _, a1 := range passFail() {
				ws = append(ws, vWorld{crowdA: crowd, out0B: "pass", out0A: a0, out1A: a1})
			}
		}
	}
	first := []vConfig{{cross: true, all: true, short: true, over: true}, {cross: true, all: true, short: true, over: true, noInf: true}}
	second := slices.Clone(first)
	for _, c := range first {
		c.over = false
		second = append(second, c)
	}
	return vScope{first: ws, firstCfg: first, change: contentionScope().change, second: second}
}

func vSameSet(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

func describe(rs []MutantResult) string {
	var parts []string
	for _, r := range rs {
		s := fmt.Sprintf("M%d %s", r.ID, r.Status)
		if r.Status == Killed {
			s += "(" + r.KilledBy + ")"
		}
		if r.Reused {
			s += ", reused"
		}
		s += fmt.Sprintf(", Tests %v", r.Tests)
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}
