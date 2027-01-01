package runner

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/instrument"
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
// 1, 2, and 6, with and without running several tests in one process, and both with and without selecting
// tests by infection. It checks that neither the parallelism nor the batches change a verdict, and returns the
// verdicts ("function original→replacement" to "verdict(test)").
func sameAtAnyParallelism(t *testing.T, world func() map[string][]*fakeTest) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, noInf := range []bool{false, true} {
		var want []string
		for i := range 6 {
			isolate, parallel := i < 3, []int{1, 2, 6}[i%3]
			c := newFakeEnv(t, contendedModule, world())
			c.isolate = isolate
			c.cacheDir = ""
			c.f.crowd = parallel > 1
			cfg := c.config()
			cfg.Parallel, cfg.NoInfection, cfg.Progress = parallel, noInf, NewProgress()
			_, got := c.runConfig(cfg)
			if s := cfg.Progress.State(); s.Done != s.Batch || s.Batch == 0 {
				t.Errorf("--isolate-tests %v, --parallel %d, --no-infection %v: %d / %d mutants done at the end", isolate, parallel, noInf, s.Done, s.Batch)
			}
			v := verdicts(got)
			if i == 0 {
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
					t.Errorf("--isolate-tests %v, --parallel %d, --no-infection %v:\n got %s\nwant %s (as with --isolate-tests --parallel 1)", isolate, parallel, noInf, v[i], want[i])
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

// TestRunContendedOnlyWithoutMutant checks that TestB is run again, with nothing else running, for the
// mutants that survived it only because other tests were running, if the only sign that others
// disturb it is a run with no mutant active that failed and then passed: a recording, or an alone
// check. With a mutant active, TestB never fails while others are running.
func TestRunContendedOnlyWithoutMutant(t *testing.T) {
	parallelRun(t)
	for _, noInf := range []bool{false, true} {
		c := newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: {
			{name: "TestB", covers: []string{"Pos"}, crowdFails: true, crowdPasses: true},
			{name: "TestC", covers: []string{"Neg"}, weak: true},
		}})
		c.cacheDir, c.f.crowd = "", true
		cfg := c.config()
		cfg.Parallel, cfg.NoInfection = 2, noInf
		rep, got := c.runConfig(cfg)
		for name, r := range byName(got) {
			if strings.HasPrefix(name, "Pos ") && (r.Status != Killed || r.KilledBy != "TestB") {
				t.Errorf("--no-infection %v: %s: %s(%s), want Killed(TestB)", noInf, name, r.Status, r.KilledBy)
			}
		}
		if len(rep.Warnings) == 0 || !strings.Contains(rep.Warnings[len(rep.Warnings)-1], ":\n  TestB (") {
			t.Errorf("--no-infection %v: warnings %q, want one about TestB", noInf, rep.Warnings)
		}
	}
}

// TestRunContendedCheck checks that a test that fails its recording and, only while another test
// binary is running, its alone check is not taken for a test that fails alone. The two ways to
// evaluate differ for Pos >→>=: each test passes alone, but run together, TestD fails because TestC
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

// TestRunContendedWait checks that a test that waits until its limit only because another test binary
// is running does not make a mutant Timeout, however often that happens. TestA detects nothing, but
// every launch of it that overlaps another one waits.
func TestRunContendedWait(t *testing.T) {
	parallelRun(t)
	got := sameAtAnyParallelism(t, func() map[string][]*fakeTest {
		return map[string][]*fakeTest{contendedPkg: {
			{name: "TestA", covers: []string{"Pos", "Neg"}, weak: true, crowdWaits: true},
			{name: "TestB", covers: []string{"Pos"}, survive: []string{"Pos >→>="}, took: time.Second},
		}}
	})
	for m, v := range got {
		want := "Survived()"
		if strings.HasPrefix(m, "Pos") && m != "Pos >→>=" {
			want = "Killed(TestB)"
		}
		if v != want {
			t.Errorf("%s: %s, want %s", m, v, want)
		}
	}
}

// TestRunLitter checks that a mutant is not Killed only because a launch that was stopped at its limit
// left something behind that makes the next launch of the test fail, whatever the mutation. This
// happens with nothing else running too. TestA waits with three mutants of Pos, one after the
// other, each time when the failure of another mutant is about to be confirmed. TestD fails alone
// and does the same in the launches that run all tests together. It makes no difference whether the
// tests wait or use the CPU until they are stopped.
func TestRunLitter(t *testing.T) {
	for _, loops := range []bool{false, true} {
		t.Run(fmt.Sprintf("loops %v", loops), func(t *testing.T) {
			parallelRun(t)
			got := sameAtAnyParallelism(t, func() map[string][]*fakeTest {
				a := &fakeTest{name: "TestA", covers: []string{"Pos"}, survive: []string{"Pos >→<", "Pos >→>="}, litters: "a.db"}
				d := &fakeTest{name: "TestD", covers: []string{"Neg"}, alone: true, survive: []string{"Neg <→>", "Neg <→>="}, litters: "d.db"}
				stop(a, loops, "Pos >→<=", "Pos >→==", "Pos >→!=")
				stop(d, loops, "Neg <→<=", "Neg <→==", "Neg <→!=")
				return map[string][]*fakeTest{contendedPkg: {a, d}}
			})
			for m, v := range got {
				want := "Timeout()"
				if slices.Contains([]string{"Pos >→<", "Pos >→>=", "Neg <→>", "Neg <→>="}, m) {
					want = "Survived()"
				}
				if v != want {
					t.Errorf("%s: %s, want %s", m, v, want)
				}
			}
		})
	}
}

// stop makes every launch of t with one of the mutants run until its limit, using the CPU if loops is
// set.
func stop(t *fakeTest, loops bool, mutants ...string) {
	if loops {
		t.hang = mutants
		return
	}
	t.script = map[string]string{}
	for _, m := range mutants {
		t.script[m] = strings.Repeat("S", 20)
	}
}

// TestRunLitterOtherTest checks that a mutant is not Killed only because launches of another test that
// were stopped left something behind twice: once before the first launch of TestB, and once before
// its failure is confirmed. TestB detects only Neg <→!=.
func TestRunLitterOtherTest(t *testing.T) {
	for _, loops := range []bool{false, true} {
		t.Run(fmt.Sprintf("loops %v", loops), func(t *testing.T) {
			parallelRun(t)
			got := sameAtAnyParallelism(t, func() map[string][]*fakeTest {
				a := &fakeTest{name: "TestA", covers: []string{"Pos"}, litters: "test.db"}
				stop(a, loops, "Pos >→<", "Pos >→<=", "Pos >→>=", "Pos >→==", "Pos >→!=")
				return map[string][]*fakeTest{contendedPkg: {
					a,
					{name: "TestB", covers: []string{"Neg"}, litters: "test.db", survive: []string{"Neg <→>", "Neg <→<=", "Neg <→>=", "Neg <→=="}},
				}}
			})
			for m, v := range got {
				want := "Timeout()"
				switch {
				case m == "Neg <→!=":
					want = "Killed(TestB)"
				case strings.HasPrefix(m, "Neg"):
					want = "Survived()"
				}
				if v != want {
					t.Errorf("%s: %s, want %s", m, v, want)
				}
			}
		})
	}
}

// TestRunLitterOtherPackage checks that what a stopped test of another package left behind does not
// count as the second failure either. y.TestSign has already run (for the mutants of a) when b.TestWait
// is stopped. The last launch of b.TestWait is a stopped one, so nothing has cleaned up when y.TestSign
// runs next: its first launch with Pos >→< of b fails for another reason, before it gets to the file
// that b.TestWait left behind, and the second one because of that file.
func TestRunLitterOtherPackage(t *testing.T) {
	parallelRun(t)
	const a, b, y = "example.com/lit/a", "example.com/lit/b", "example.com/lit/y"
	for _, noInf := range []bool{false, true} {
		wait := &fakeTest{name: "TestWait", covers: []string{"Pos"}, litters: "test.db", survive: []string{"Pos >→<"}}
		stop(wait, false, "Pos >→<=", "Pos >→>=", "Pos >→==", "Pos >→!=")
		c := newFakeEnv(t, map[string]string{
			"go.mod":      "module example.com/lit\n\ngo 1.22\n",
			"a/a.go":      "package a\n\nfunc Pos(n int) bool { return n > 0 }\n",
			"b/b.go":      "package b\n\nfunc Pos(n int) bool { return n > 0 }\n",
			"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestWait(t *testing.T) {}\n",
			"y/y_test.go": "package y\n\nimport (\n\t\"testing\"\n\n\t\"example.com/lit/a\"\n\t\"example.com/lit/b\"\n)\n\nfunc TestSign(t *testing.T) { _, _ = a.Pos, b.Pos }\n",
		}, map[string][]*fakeTest{
			b: {wait},
			y: {{name: "TestSign", covers: []string{a + ".Pos", b + ".Pos"}, litters: "test.db", survive: []string{b + ".Pos >→<"}, script: map[string]string{b + ".Pos >→<": "X"}}},
		})
		c.cacheDir = ""
		c.f.list = memoList(realToolchain{}.listDeps)
		cfg := c.config("./...")
		cfg.CrossPackage, cfg.NoInfection, cfg.Parallel = true, noInf, 1
		rep, _ := c.runConfig(cfg)
		if len(rep.Results) != 10 {
			t.Errorf("--no-infection %v: %d mutants, want 10", noInf, len(rep.Results))
		}
		for _, r := range rep.Results {
			want := Killed
			switch {
			case r.PkgPath == b && mutantName(r.Mutant) == "Pos >→<":
				want = Survived
			case r.PkgPath == b:
				want = Timeout
			}
			if r.Status != want {
				t.Errorf("--no-infection %v: %s %s: %s(%s), want %s", noInf, r.PkgPath, mutantName(r.Mutant), r.Status, r.KilledBy, want)
			}
		}
	}
}

// TestRunLitterBaseline checks that what a stopped test leaves behind does not make gomutator
// conclude that the tests fail with no mutant active. y.TestSign waits for a mutant of x until its
// limit, and after that all tests of y are run with no mutant active for the first time, because
// the mutants of y come next. The first such run fails.
func TestRunLitterBaseline(t *testing.T) {
	parallelRun(t)
	const x, y = "example.com/lit/x", "example.com/lit/y"
	sign := &fakeTest{name: "TestSign", covers: []string{"Same", x + ".Pos"}, litters: "test.db",
		survive: []string{x + ".Pos >→<", x + ".Pos >→<=", x + ".Pos >→>=", x + ".Pos >→=="}}
	stop(sign, false, x+".Pos >→!=")
	c := newFakeEnv(t, map[string]string{
		"go.mod":      "module example.com/lit\n\ngo 1.22\n",
		"x/x.go":      "package x\n\nfunc Pos(n int) bool { return n > 0 }\n",
		"y/y.go":      "package y\n\nimport \"example.com/lit/x\"\n\nfunc Same(a, b int) bool { return x.Pos(a) == x.Pos(b) }\n",
		"y/y_test.go": "package y\n\nimport \"testing\"\n\nfunc TestSign(t *testing.T) {}\n",
	}, map[string][]*fakeTest{y: {sign}})
	c.f.list = memoList(realToolchain{}.listDeps)
	cfg := c.config("./...")
	cfg.CrossPackage = true
	rep, _ := c.runConfig(cfg)
	if len(rep.Results) != 6 {
		t.Errorf("%d mutants, want 6", len(rep.Results))
	}
	for _, r := range rep.Results {
		want := Killed
		switch {
		case mutantName(r.Mutant) == "Pos >→!=":
			want = Timeout
		case r.PkgPath == x:
			want = Survived
		}
		if r.Status != want {
			t.Errorf("%s: %s, want %s", mutantName(r.Mutant), r.Status, want)
		}
	}
	if len(c.f.baselines) != 2 {
		t.Errorf("%d baseline runs, want 2", len(c.f.baselines))
	}
	if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "all tests together (1 time)") {
		t.Errorf("warnings = %q, want one about all tests together", rep.Warnings)
	}
}

// TestRunConfirm checks which launches settle the verdict of Pos >→>= when TestA behaves differently
// from launch to launch. A failure counts only if there is another one before TestA has passed 3
// times in a row, and the same goes for a launch that waits without using the CPU. A failure right
// after a launch that was stopped does not count. The parallelism makes no difference: if it is 1,
// the first launch happens with nothing else running, and the rule is the same. (Here, each test runs in a
// process of its own; TestRunBatchConfirm is about batches.)
func TestRunConfirm(t *testing.T) {
	const mutant = "Pos >→>="
	for _, tc := range []struct {
		script   string // what TestA does, launch by launch (fakeTest.script); after that it passes
		hang     bool   // after that, it uses the CPU until the limit
		launches int    // of TestA
		want     string
	}{
		{"", false, 1, "Survived()"},
		{"F", false, 4, "Survived()"},
		{"FF", false, 2, "Killed(TestA)"},
		{"FPPF", false, 4, "Killed(TestA)"},
		{"FPPPF", false, 4, "Survived()"},
		{"", true, 1, "Timeout()"},
		{"F", true, 2, "Timeout()"},
		{"S", false, 4, "Survived()"},
		{"S", true, 2, "Timeout()"},
		{"SS", false, 2, "Timeout()"},
		{"SPPS", false, 4, "Timeout()"},
		{"SPPPS", false, 4, "Survived()"},
		{"SF", false, 5, "Survived()"},
		{"SFF", false, 6, "Survived()"},
		{"SFFF", false, 4, "Killed(TestA)"},
		{"SPFF", false, 4, "Killed(TestA)"},
		{"FSS", false, 3, "Timeout()"},
		{"FSF", false, 6, "Survived()"},
		{"FSFF", false, 4, "Killed(TestA)"},
		{"FPSPF", false, 5, "Killed(TestA)"},
		{"FPPS", false, 7, "Survived()"},
	} {
		for _, parallel := range []int{1, 2} {
			t.Run(fmt.Sprintf("parallel %d %q hang %v", parallel, tc.script, tc.hang), func(t *testing.T) {
				parallelRun(t)
				a := &fakeTest{name: "TestA", covers: []string{"Pos"}, script: map[string]string{mutant: tc.script},
					survive: []string{"Pos >→<", "Pos >→<=", "Pos >→>=", "Pos >→==", "Pos >→!="}}
				if tc.hang {
					a.hang = []string{mutant}
				}
				c := newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: {
					a,
					{name: "TestB", covers: []string{"Pos"}, weak: true, took: time.Second},
				}})
				c.cacheDir, c.isolate = "", true
				cfg := c.config()
				cfg.Parallel = parallel
				rep, got := c.runConfig(cfg)
				r := byName(got)[mutant]
				if v := fmt.Sprintf("%s(%s)", r.Status, r.KilledBy); v != tc.want {
					t.Errorf("got %s, want %s", v, tc.want)
				}
				launches := slices.Repeat([]string{"TestA"}, tc.launches)
				if r.Status == Survived {
					launches = append(launches, "TestB")
				}
				if l := c.f.allLaunches(mutant); !slices.Equal(l, launches) {
					t.Errorf("launches %v, want %v", l, launches)
				}
				// A warning names TestA if something was discarded.
				var want []string
				if r.Status == Survived && tc.script != "" {
					want = []string{contendedPkg + ": tests that failed or waited until the time limit, but passed when run again with nothing else running. These failures and timeouts were not counted." +
						" The cause may be other tests, which were running at the same time (a fixed port or file, load) or left something behind, or the test itself may not do the same each time (iteration order of a map, time, random numbers):\n  TestA (1 time)"}
				}
				if !slices.Equal(rep.Warnings, want) {
					t.Errorf("warnings %q, want %q", rep.Warnings, want)
				}
			})
		}
	}
}

// TestRunConfirmTogether checks that the same rules apply to the launch that runs all tests
// together.
func TestRunConfirmTogether(t *testing.T) {
	const mutant = "Pos >→>="
	for _, tc := range []struct{ script, launches, want string }{
		{"", "TestA *", "Survived()"},
		{"F", "TestA * * * *", "Survived()"},
		{"FF", "TestA * *", "Killed(TestB)"},
		{"S", "TestA * * * *", "Survived()"},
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
			rep, got := c.runConfig(cfg)
			r := byName(got)[mutant]
			if v := fmt.Sprintf("%s(%s)", r.Status, r.KilledBy); v != tc.want {
				t.Errorf("got %s, want %s", v, tc.want)
			}
			if l := strings.Join(c.f.allLaunches(mutant), " "); l != tc.launches {
				t.Errorf("launches %s, want %s", l, tc.launches)
			}
			if discarded := slices.ContainsFunc(rep.Warnings, func(w string) bool {
				return strings.Contains(w, "passed when run again with nothing else running. ") && strings.HasSuffix(w, ":\n  all tests together (1 time)")
			}); discarded != (tc.script != "" && tc.want == "Survived()") {
				t.Errorf("warnings %q: discarded launch named = %v", rep.Warnings, discarded)
			}
		})
	}
}

// TestRunRecheckLimit checks that the passes of a test that is known to be affected by other tests
// are made again only if this does not take too long. TestA and TestB are such tests, each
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
	if l := strings.Join(c.f.allLaunches("Pos >→<"), " "); l != "TestA TestB TestA" {
		t.Errorf("Pos >→<: launches %s, want TestA TestB TestA (only TestA is run again)", l)
	}
	if l := strings.Join(c.f.allLaunches("Pos >→>="), " "); strings.Count(l, "TestA") != 4 {
		t.Errorf("Pos >→>=: launches %s, want TestA 4 times (it has already passed with nothing else running)", l)
	}
	want := contendedPkg + ": tests that may have passed only because of other tests that were running at the same time or before in the same process. Running them again for the mutants that survived them would have taken too long, so mutants that they detect may be reported as Survived. These results are not reused, so run again with --parallel 1 to settle them:\n  TestB"
	if len(rep.Warnings) != 2 || rep.Warnings[1] != want {
		t.Errorf("warnings %q, want the second one to be %q", rep.Warnings, want)
	}
}

// TestRunRecheckSettled checks that there is no warning that running TestB again would take too long
// if no mutant is left for which that would be needed. TestA and TestB both have to be run again for
// the mutants of Pos that survived them. TestA takes less time, so it comes first, and it detects
// them all.
func TestRunRecheckSettled(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: {
		{name: "TestA", covers: []string{"Pos"}, coverFlaky: true, crowdPasses: true},
		{name: "TestB", covers: []string{"Pos"}, coverFlaky: true, weak: true, took: 4 * time.Second},
		{name: "TestC", covers: []string{"Neg"}, weak: true},
	}})
	c.f.crowd = true
	cfg := c.config()
	cfg.Parallel = 6
	rep, got := c.runConfig(cfg)
	rechecked := false
	for name, r := range byName(got) {
		if !strings.HasPrefix(name, "Pos ") {
			continue
		}
		if r.Status != Killed {
			t.Errorf("%s: %s, want Killed", name, r.Status)
		}
		rechecked = rechecked || slices.Contains(c.f.allLaunches(name), "TestB")
	}
	if !rechecked {
		t.Error("no mutant of Pos survived TestA at first, so this checks nothing")
	}
	for _, w := range rep.Warnings {
		if strings.Contains(w, "too long") {
			t.Errorf("unexpected warning: %s", w)
		}
	}
}

// TestRunUncheckedReuse checks that a mutant that survived a test that may have passed only because
// of another one, and that was not run again because it would have taken too long, is evaluated again
// by the next run, as the warning says. Only TestB covers Pos. While another test is running, it can
// fail for no reason or pass although it would detect the mutant. The results that do not depend on
// it, or that it has settled, are reused.
//
// The next run knows from the start that TestB behaves like this. It does not have to fail again for
// its passes to be checked, which matters because the mutant for which it failed in the first run is
// settled and is not evaluated again.
func TestRunUncheckedReuse(t *testing.T) {
	type step struct {
		parallel int
		noTime   bool // there is no time to run TestB again
	}
	for _, steps := range [][]step{
		{{6, true}, {1, false}},
		{{6, true}, {6, false}},
		{{6, true}, {6, true}, {6, false}},
	} {
		for _, noInf := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v no infection %v", steps, noInf), func(t *testing.T) {
				parallelRun(t)
				c := newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: {
					{name: "TestB", covers: []string{"Pos"}, crowdFails: true, crowdPasses: true, survive: []string{"Pos >→>="}},
					{name: "TestC", covers: []string{"Neg"}, weak: true},
				}})
				c.f.crowd = true
				missed := 0
				for i, st := range steps {
					cfg := c.config()
					cfg.Parallel, cfg.NoInfection = st.parallel, noInf
					if st.noTime {
						cfg.recheckFloor = -time.Hour
					}
					rep, got := c.runConfig(cfg)
					if i > 0 && (rep.Reused < 5 || rep.Reused > 10-missed) {
						t.Errorf("run %d: %d results reused, want at least those of Neg (5) and at most %d", i+1, rep.Reused, 10-missed)
					}
					missed = 0
					for name, r := range byName(got) {
						want := Survived
						if strings.HasPrefix(name, "Pos ") && name != "Pos >→>=" {
							want = Killed
						}
						if st.noTime && want == Killed && r.Status == Survived {
							missed++
						} else if r.Status != want {
							t.Errorf("run %d: %s: %s (reused %v), want %s", i+1, name, r.Status, r.Reused, want)
						}
					}
					if !st.noTime {
						continue
					}
					if missed == 0 || len(rep.Warnings) == 0 || !strings.Contains(rep.Warnings[len(rep.Warnings)-1], "before in the same process. ") || !strings.HasSuffix(rep.Warnings[len(rep.Warnings)-1], "\n  TestB") {
						t.Fatalf("run %d: missed %d mutants, warnings %q; want at least 1, and a warning about TestB", i+1, missed, rep.Warnings)
					}
				}
			})
		}
	}
}

// TestRunUncheckedOtherPackage is like TestRunUncheckedReuse, but the test whose passes could not be
// checked belongs to another package (--cross-package), so its name is saved with the path of that
// package. The next run knows about it too.
func TestRunUncheckedOtherPackage(t *testing.T) {
	parallelRun(t)
	const a, y = "example.com/unc/a", "example.com/unc/y"
	for _, noInf := range []bool{false, true} {
		c := newFakeEnv(t, map[string]string{
			"go.mod":      "module example.com/unc\n\ngo 1.22\n",
			"a/a.go":      "package a\n\nfunc Pos(n int) bool { return n > 0 }\n\nfunc Neg(n int) bool { return n < 0 }\n",
			"y/y_test.go": "package y\n\nimport (\n\t\"testing\"\n\n\t\"example.com/unc/a\"\n)\n\nfunc TestSign(t *testing.T) { _ = a.Pos }\n\nfunc TestOther(t *testing.T) { _ = a.Neg }\n",
		}, map[string][]*fakeTest{
			y: {
				{name: "TestSign", covers: []string{a + ".Pos"}, crowdFails: true, crowdPasses: true, survive: []string{a + ".Pos >→>="}},
				{name: "TestOther", covers: []string{a + ".Neg"}, weak: true},
			},
		})
		c.f.crowd = true
		c.f.list = memoList(realToolchain{}.listDeps)
		cfg := c.config("./...")
		cfg.CrossPackage, cfg.NoInfection, cfg.Parallel, cfg.recheckFloor = true, noInf, 6, -time.Hour
		_, got := c.runConfig(cfg)
		missed := 0
		for _, r := range got {
			if r.Status == Survived && slices.Equal(r.unchecked, []string{y + ".TestSign"}) {
				missed++
			}
		}
		if missed < 2 {
			t.Fatalf("--no-infection %v: first run: %d mutants unchecked, want at least 2", noInf, missed)
		}
		cfg.recheckFloor = 0
		_, got = c.runConfig(cfg)
		for name, r := range byName(got) {
			want := Killed
			if name == "Pos >→>=" || strings.HasPrefix(name, "Neg ") {
				want = Survived
			}
			if r.Status != want {
				t.Errorf("--no-infection %v: second run: %s: %s (reused %v), want %s", noInf, name, r.Status, r.Reused, want)
			}
		}
	}
}

// quietTests runs cfg and returns the tests that it passes to the store as those that passed with
// nothing else running (cache.Update.QuietTests), by mutant ("function original→replacement"). They must
// be among the tests of an entry and not be Unchecked.
func (c *fakeEnv) quietTests(cfg Config) map[string][]string {
	c.t.Helper()
	s := spy(&cfg)
	_, got := c.runConfig(cfg)
	out := map[string][]string{}
	for _, us := range s.saves {
		for _, u := range us {
			for k, tests := range u.QuietTests {
				name, e := mutantName(got[k].Mutant), u.Entries[k]
				for _, test := range tests {
					if !slices.Contains(e.Tests, test) || slices.Contains(e.Unchecked, test) {
						c.t.Errorf("%s: %s passed with nothing else running, but the entry is %+v", name, test, e)
					}
				}
				if e.Status == Survived.String() {
					out[name] = tests
				}
			}
		}
	}
	return out
}

// TestRunQuietTests checks which passes count as made with nothing else running: all of those with
// --parallel 1, and otherwise only those that were made again because the test is contended. A test that
// was left out because it does not infect the mutant has not passed, and neither has one that only ran
// together with all others.
func TestRunQuietTests(t *testing.T) {
	parallelRun(t)
	world := func() map[string][]*fakeTest {
		return map[string][]*fakeTest{contendedPkg: {
			{name: "TestA", covers: []string{"Pos", "Neg"}, weak: true, crowdFails: true, uninfected: []string{"Pos >→>=", "Neg <→<="}},
			{name: "TestB", covers: []string{"Pos"}, survive: []string{"Pos >→>="}},
			{name: "TestC", covers: []string{"Neg"}, weak: true, uninfected: []string{"Neg <→<="}},
		}}
	}
	c := newFakeEnv(t, contendedModule, world())
	c.isolate = true
	both := []string{"TestA", "TestC"}
	want := map[string][]string{"Pos >→>=": {"TestB"}, "Neg <→>": both, "Neg <→>=": both, "Neg <→==": both, "Neg <→!=": both}
	if got := c.quietTests(c.config()); !reflect.DeepEqual(got, want) {
		t.Errorf("--parallel 1: %q, want %q", got, want)
	}

	c = newFakeEnv(t, contendedModule, world())
	c.f.crowd = true
	cfg := c.config()
	cfg.Parallel = 6
	got, loud := c.quietTests(cfg), 0
	for name := range want {
		if strings.HasPrefix(name, "Neg ") {
			if !slices.Contains(got[name], "TestA") {
				t.Errorf("--parallel 6: %s: %q, want TestA, which had to be run again", name, got[name])
			}
			if !slices.Contains(got[name], "TestC") {
				loud++
			}
		}
	}
	if loud < 3 { // the last mutant may be left alone
		t.Errorf("--parallel 6: %q, want no TestC, which passed at the first attempt", got)
	}

	// TestB passes only because of other tests, and there is no time to run it again.
	c = newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: {
		{name: "TestB", covers: []string{"Pos"}, crowdFails: true, crowdPasses: true, survive: []string{"Pos >→>="}},
		{name: "TestC", covers: []string{"Neg"}, weak: true},
	}})
	c.f.crowd = true
	cfg = c.config()
	cfg.Parallel, cfg.recheckFloor = 6, -time.Hour
	c.quietTests(cfg)

	// TestB fails alone, so it only runs together with TestA.
	c = newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: {
		{name: "TestA", covers: []string{"Pos", "Neg"}, weak: true},
		{name: "TestB", covers: []string{"Neg"}, weak: true, alone: true},
	}})
	for name, tests := range c.quietTests(c.config()) {
		if !slices.Equal(tests, []string{"TestA"}) {
			t.Errorf("a test that fails alone: %s: %q, want TestA", name, tests)
		}
	}
}

// TestRunOtherRunsDoubt checks what a run does with a doubt that another run saves while it is evaluating the
// same package (cache.Entry.Unchecked). With --parallel 1, the run has seen the test pass with nothing else
// running, so its entry can be used. Otherwise, the entry takes over the doubt.
func TestRunOtherRunsDoubt(t *testing.T) {
	parallelRun(t)
	for _, parallel := range []int{1, 6} {
		c := newFakeEnv(t, contendedModule, map[string][]*fakeTest{contendedPkg: {{name: "TestA", covers: []string{"Pos", "Neg"}, weak: true}}})
		cfg := c.config()
		cfg.CacheDir = t.TempDir()
		c.runConfig(cfg)
		env, _ := readStore(t, cfg.CacheDir)

		cfg = c.config()
		cfg.Parallel = parallel
		s := spy(&cfg)
		wrap := cfg.wrapStore
		cfg.wrapStore = func(st cache.Store) cache.Store {
			st = wrap(st)
			s.before = func(updates []cache.Update) {
				for _, u := range updates {
					u.Entries = maps.Clone(u.Entries)
					for k, e := range u.Entries {
						e.Unchecked = []string{"TestA"}
						u.Entries[k] = e
					}
					if err := cache.OpenSegments(c.cacheDir, "", env).Save(u); err != nil {
						t.Error(err)
					}
				}
			}
			return st
		}
		c.runConfig(cfg)
		rep, _ := c.run()
		if want := map[int]int{1: 10, 6: 0}[parallel]; rep.Reused != want {
			t.Errorf("--parallel %d: the next run reuses %d results, want %d", parallel, rep.Reused, want)
		}
	}
}

// TestRunQuietTestsCross checks that the tests of all test sources that evaluate a mutant are there, in
// the form used in Entry.Tests.
func TestRunQuietTestsCross(t *testing.T) {
	parallelRun(t)
	const a, y = "example.com/unc/a", "example.com/unc/y"
	c := newFakeEnv(t, map[string]string{
		"go.mod":      "module example.com/unc\n\ngo 1.22\n",
		"a/a.go":      "package a\n\nfunc Pos(n int) bool { return n > 0 }\n",
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) {}\n",
		"y/y_test.go": "package y\n\nimport (\n\t\"testing\"\n\n\t\"example.com/unc/a\"\n)\n\nfunc TestPos(t *testing.T) { _ = a.Pos }\n",
	}, map[string][]*fakeTest{
		a: {{name: "TestPos", covers: []string{"Pos"}, weak: true}},
		y: {{name: "TestPos", covers: []string{a + ".Pos"}, weak: true}},
	})
	c.f.list = memoList(realToolchain{}.listDeps)
	cfg := c.config("./...")
	cfg.CrossPackage = true
	got := c.quietTests(cfg)
	if len(got) != 5 {
		t.Fatalf("got %d survivors, want 5: %q", len(got), got)
	}
	for name, tests := range got {
		if !slices.Equal(tests, []string{"TestPos", y + ".TestPos"}) {
			t.Errorf("%s: %q, want TestPos of both packages", name, tests)
		}
	}
}

// TestSaveResultsUnchecked checks that the entry of a mutant that survived tests that may have
// passed only because of others names these tests, so that it is not reused, whether all or only some
// of the mutants of the package were evaluated. If another test source then detected the mutant, the
// verdict is saved as usual.
func TestSaveResultsUnchecked(t *testing.T) {
	result := func(key string, st Status, unchecked ...string) MutantResult {
		return MutantResult{Mutant: instrument.Mutant{Key: key, PkgPath: "p"}, Status: st, unchecked: unchecked}
	}
	results := []MutantResult{result("checked", Survived), result("unchecked", Survived, "TestA"), result("killed", Killed, "TestA")}
	for _, partial := range []bool{false, true} {
		store := openTestStore(t, map[string]*cache.Package{"p": {Mutants: map[string]cache.Entry{"unchecked": {Fingerprint: oldFP}}}})
		counts := map[string]int{"p": len(results)}
		if partial {
			counts["p"]++
		}
		saveResults(t, store, results, nil, counts, nil)
		for key, want := range map[string]bool{"checked": true, "unchecked": false, "killed": true} {
			e := store.Current("p", newFP).Mutants[key]
			if got := e.ReusableIn(false) && e.ReusableIn(true); got != want || e.Fingerprint != newFP {
				t.Errorf("only some mutants evaluated %v: entry of %s: %+v, reusable %v, want %v", partial, key, e, got, want)
			}
		}
	}
}
