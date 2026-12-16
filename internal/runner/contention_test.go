package runner

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

// These tests check that launches that run at the same time do not change a verdict, even if tests
// affect each other then (for example, because they use the same fixed port).

// contendedModule has the functions Pos and Neg (10 mutants from ROR) and 4 tests.
var contendedModule = map[string]string{
	"go.mod": "module example.com/con\n\ngo 1.22\n",
	"con.go": `package con

func Pos(x int) bool { return x > 0 }

func Neg(x int) bool { return x < 0 }
`,
	"con_test.go": `package con

import "testing"

func TestA(t *testing.T) {}

func TestB(t *testing.T) {}

func TestC(t *testing.T) {}

func TestD(t *testing.T) {}
`,
}

const contendedPkg = "example.com/con"

// verdicts returns everything about the results that must not depend on the parallelism, as
// "mutant: verdict", sorted.
func verdicts(got map[string]MutantResult) []string {
	var out []string
	for name, r := range byName(got) {
		out = append(out, fmt.Sprintf("%s: %s(%s), Tests %v, Narrowed %v, Uninfected %v, together %v", name, r.Status, r.KilledBy, r.Tests, r.Narrowed, r.Uninfected, r.together))
	}
	slices.Sort(out)
	return out
}

// sameAtAnyParallelism runs world, whose launches overlap whenever they can, with a parallelism of
// 1, 2, and 6, both with and without selecting tests by infection, and checks that the verdicts are
// the same. It returns the verdicts ("function original→replacement" to "verdict(test)").
func sameAtAnyParallelism(t *testing.T, world func() map[string][]*fakeTest) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, noInf := range []bool{false, true} {
		var want []string
		for _, parallel := range []int{1, 2, 6} {
			c := newFakeEnv(t, contendedModule, world())
			c.cacheDir = ""
			c.f.crowd = parallel > 1
			cfg := c.config()
			cfg.Parallel, cfg.NoInfection, cfg.Progress = parallel, noInf, NewProgress()
			_, got := c.runConfig(cfg)
			if s := cfg.Progress.State(); s.Done != s.Batch || s.Batch == 0 {
				t.Errorf("--parallel %d, --no-infection %v: %d / %d mutants done at the end", parallel, noInf, s.Done, s.Batch)
			}
			v := verdicts(got)
			if parallel == 1 {
				want = v
				if !noInf {
					for name, r := range byName(got) {
						out[name] = fmt.Sprintf("%s(%s)", r.Status, r.KilledBy)
					}
				}
				continue
			}
			for i := range want {
				if v[i] != want[i] {
					t.Errorf("--parallel %d, --no-infection %v:\n got %s\nwant %s (as with --parallel 1)", parallel, noInf, v[i], want[i])
				}
			}
		}
	}
	return out
}

// TestRunContendedFailure checks that a failure that only happens while another test binary is
// running does not make a mutant Killed, and does not change the marks from the recordings either.
// TestA detects nothing but fails when another launch overlaps it.
func TestRunContendedFailure(t *testing.T) {
	parallelRun(t)
	got := sameAtAnyParallelism(t, func() map[string][]*fakeTest {
		return map[string][]*fakeTest{contendedPkg: {
			{name: "TestA", covers: []string{"Pos", "Neg"}, weak: true, crowdFails: true, uninfected: []string{"Pos >→>=", "Neg <→<="}},
			{name: "TestB", covers: []string{"Pos"}, survive: []string{"Pos >→>="}},
			{name: "TestC", covers: []string{"Neg"}, weak: true, uninfected: []string{"Neg <→<="}},
		}}
	})
	want := map[string]string{
		"Pos >→<": "Killed(TestB)", "Pos >→<=": "Killed(TestB)", "Pos >→>=": "Survived()", "Pos >→==": "Killed(TestB)", "Pos >→!=": "Killed(TestB)",
		"Neg <→>": "Survived()", "Neg <→<=": "Survived()", "Neg <→>=": "Survived()", "Neg <→==": "Survived()", "Neg <→!=": "Survived()",
	}
	if !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestRunContendedPass checks that a mutant does not survive only because the test that detects it
// passes while another test binary is running. TestB is such a test. It is known either because it
// fails only then, with some mutants and with no mutant active, or because it failed in the coverage
// measurement and passed the retry. If all tests also have to be run together, this comes first.
func TestRunContendedPass(t *testing.T) {
	for _, tc := range []struct {
		name  string
		test  fakeTest
		alone bool // there is a test that fails alone
	}{
		{"fails with other tests running", fakeTest{crowdFails: true}, false},
		{"retried in the coverage measurement", fakeTest{coverFlaky: true}, false},
		{"with a test that fails alone", fakeTest{coverFlaky: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parallelRun(t)
			got := sameAtAnyParallelism(t, func() map[string][]*fakeTest {
				b := tc.test
				b.name, b.covers, b.survive, b.crowdPasses = "TestB", []string{"Pos"}, []string{"Pos >→>="}, true
				return map[string][]*fakeTest{contendedPkg: {
					{name: "TestA", covers: []string{"Pos", "Neg"}, weak: true},
					&b,
					{name: "TestC", covers: []string{"Neg"}, weak: true},
					{name: "TestD", covers: []string{"Pos"}, weak: true, alone: tc.alone},
				}}
			})
			if got["Pos >→<"] != "Killed(TestB)" || got["Pos >→>="] != "Survived()" {
				t.Errorf("Pos >→<: %s, Pos >→>=: %s; want Killed(TestB), Survived()", got["Pos >→<"], got["Pos >→>="])
			}
		})
	}
}

// TestRunContendedCheck checks that a test that fails its recording and, only while another test
// binary is running, its alone check is not taken for a test that fails alone. The two ways to
// evaluate differ for Pos >→>=: each test passes alone, but run together, TestV fails because TestD
// leaves something behind.
func TestRunContendedCheck(t *testing.T) {
	parallelRun(t)
	got := sameAtAnyParallelism(t, func() map[string][]*fakeTest {
		return map[string][]*fakeTest{contendedPkg: {
			{name: "TestC", covers: []string{"Pos"}, weak: true, recordFail: true, dirtiesUnder: []string{"Pos >→>="}},
			{name: "TestD", covers: []string{"Pos"}, weak: true, recordFail: true, crowdFails: true, failsIfDirty: true},
		}}
	})
	if got["Pos >→>="] != "Survived()" {
		t.Errorf("Pos >→>=: %s, want Survived()", got["Pos >→>="])
	}
}

// TestRunConfirm checks which launches settle the verdict of Pos >→>= when TestA behaves differently
// from launch to launch. With a parallelism of 2, the first launch happens while another one is
// running, so a failure must happen again in one of 3 more launches. A launch that waits without
// using the CPU counts only if the next one times out too.
func TestRunConfirm(t *testing.T) {
	const mutant = "Pos >→>="
	for _, tc := range []struct {
		parallel int
		script   string // what TestA does, launch by launch (fakeTest.script); after that it passes
		hang     bool   // after that, it uses the CPU until the limit
		launches string
		want     string
	}{
		{1, "", false, "TestA TestB", "Survived()"},
		{1, "F", false, "TestA", "Killed(TestA)"},
		{1, "", true, "TestA", "Timeout()"},
		{1, "S", false, "TestA TestA TestB", "Survived()"},
		{1, "SF", false, "TestA TestA", "Killed(TestA)"},
		{1, "SS", false, "TestA TestA", "Timeout()"},
		{1, "S", true, "TestA TestA", "Timeout()"},
		{2, "", false, "TestA TestB", "Survived()"},
		{2, "FF", false, "TestA TestA", "Killed(TestA)"},
		{2, "FPPF", false, "TestA TestA TestA TestA", "Killed(TestA)"},
		{2, "FPPPF", false, "TestA TestA TestA TestA TestB", "Survived()"},
		{2, "", true, "TestA", "Timeout()"},
		{2, "F", true, "TestA TestA", "Timeout()"},
		{2, "S", false, "TestA TestA TestB", "Survived()"},
		{2, "SS", false, "TestA TestA", "Timeout()"},
		{2, "FSS", false, "TestA TestA TestA", "Timeout()"},
		{2, "FSPPP", false, "TestA TestA TestA TestA TestA TestB", "Survived()"},
		{2, "FPSPF", false, "TestA TestA TestA TestA TestA", "Killed(TestA)"},
	} {
		t.Run(fmt.Sprintf("parallel %d %q hang %v", tc.parallel, tc.script, tc.hang), func(t *testing.T) {
			parallelRun(t)
			a := &fakeTest{name: "TestA", covers: []string{"Pos"}, script: map[string]string{mutant: tc.script}, survive: []string{mutant}}
			if tc.hang {
				a.hang = a.survive
			}
			c := newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: {
				a,
				{name: "TestB", covers: []string{"Pos"}, weak: true, took: time.Second},
			}})
			c.cacheDir = ""
			cfg := c.config()
			cfg.Parallel = tc.parallel
			rep, got := c.runConfig(cfg)
			r := byName(got)[mutant]
			if v := fmt.Sprintf("%s(%s)", r.Status, r.KilledBy); v != tc.want {
				t.Errorf("got %s, want %s", v, tc.want)
			}
			if l := strings.Join(c.f.launches(mutant), " "); l != tc.launches {
				t.Errorf("launches %s, want %s", l, tc.launches)
			}
			// A warning names TestA if a failure or a stall was discarded.
			var want []string
			if survived := r.Status == Survived; survived && strings.Contains(tc.script, "F") {
				want = append(want, contendedPkg+": tests that failed only while other tests were running: TestA (1 time). They passed with nothing else running, so these failures were not counted. Such a test may use a fixed port or file, or be sensitive to load")
			}
			if strings.Contains(tc.script, "SP") || tc.script == "S" && !tc.hang {
				want = append(want, contendedPkg+": test runs that reached the time limit while hardly using the CPU, but finished when run again: TestA (1 time, limit 5s, CPU time at most 0s). They were not counted as Timeout. Something outside the mutated code held them up, such as another test or a busy machine")
			}
			if !slices.Equal(rep.Warnings, want) {
				t.Errorf("warnings %q, want %q", rep.Warnings, want)
			}
		})
	}
}

// TestRunConfirmTogether checks that the launch that runs all tests together, which happens with
// nothing else running, settles the verdict at once, unless it waits without using the CPU.
func TestRunConfirmTogether(t *testing.T) {
	const mutant = "Pos >→>="
	for _, tc := range []struct{ script, launches, want string }{
		{"", "TestA *", "Survived()"},
		{"F", "TestA *", "Killed(TestB)"},
		{"S", "TestA * *", "Survived()"},
		{"SS", "TestA * *", "Timeout()"},
	} {
		t.Run(fmt.Sprintf("%q", tc.script), func(t *testing.T) {
			parallelRun(t)
			c := newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: {
				{name: "TestA", covers: []string{"Pos"}, weak: true},
				{name: "TestB", covers: []string{"Pos"}, weak: true, alone: true, script: map[string]string{mutant: tc.script}},
			}})
			c.cacheDir = ""
			cfg := c.config()
			cfg.Parallel = 2
			_, got := c.runConfig(cfg)
			r := byName(got)[mutant]
			if v := fmt.Sprintf("%s(%s)", r.Status, r.KilledBy); v != tc.want {
				t.Errorf("got %s, want %s", v, tc.want)
			}
			if l := strings.Join(c.f.launches(mutant), " "); l != tc.launches {
				t.Errorf("launches %s, want %s", l, tc.launches)
			}
		})
	}
}

// TestRunRecheckLimit checks that the passes of a test that failed only while other tests were
// running are made again only if this does not take too long. TestA and TestB are such tests, each
// because of one mutant. Making the other passes again takes 4 times 1 second for TestA and 3 times
// 3 seconds for TestB, and the limit for both is a little more than 10 seconds.
func TestRunRecheckLimit(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: {
		{name: "TestA", covers: []string{"Pos"}, weak: true, took: time.Second, script: map[string]string{"Pos >→>=": "F"}},
		{name: "TestB", covers: []string{"Pos"}, weak: true, took: 3 * time.Second, script: map[string]string{"Pos >→<=": "F"}},
	}})
	c.cacheDir = ""
	cfg := c.config()
	cfg.Parallel = 2
	rep, _ := c.runConfig(cfg)
	if l := strings.Join(c.f.launches("Pos >→<"), " "); l != "TestA TestB TestA" {
		t.Errorf("Pos >→<: launches %s, want TestA TestB TestA (only TestA is run again)", l)
	}
	if l := strings.Join(c.f.launches("Pos >→>="), " "); strings.Count(l, "TestA") != 4 {
		t.Errorf("Pos >→>=: launches %s, want TestA 4 times (it has already passed with nothing else running)", l)
	}
	want := contendedPkg + ": tests that fail only while other tests are running may also pass only then, but running these again for the mutants that survived them would have taken too long: TestB. Mutants that they detect may be reported as Survived (--parallel 1 avoids this)"
	if len(rep.Warnings) != 2 || rep.Warnings[1] != want {
		t.Errorf("warnings %q, want the second one to be %q", rep.Warnings, want)
	}
}
