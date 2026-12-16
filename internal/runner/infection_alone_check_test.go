package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
)

// These tests cover edge cases of selecting tests by infection: KilledBy of fast tests, the wording
// and number of warnings, recordings that fail, and the Together mark.

// TestRunAloneTogetherTests checks that for a verdict of a unit that uses a test that fails its
// alone check (all tests run together in the end), Tests, AllTests and the test hashes are those of
// all tests, so that the output and coveredBy in the JSON include KilledBy.
func TestRunAloneTogetherTests(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].soloBroken = true // TestB: fails only when run alone
	c := newFakeEnv(t, infModule, world)
	_, got := c.run()
	r := byName(got)["Pos >→<"]
	if r.Status != Killed || r.KilledBy != "TestB" {
		t.Fatalf("Pos >→<: %s(%s), want Killed(TestB)", r.Status, r.KilledBy)
	}
	all := []string{"TestA", "TestB", "TestC"}
	if !sameStrings(r.Tests, all) || !r.AllTests {
		t.Errorf("Pos >→<: Tests %v, AllTests %v, want %v, true (all tests ran together)", r.Tests, r.AllTests, all)
	}
	snap := readSnapshot(t, c.cacheDir)
	for _, pkg := range snap.Packages {
		for _, e := range pkg.Mutants {
			if e.Status == "Killed" && e.KilledBy == "TestB" && len(e.Together) != 0 {
				var keys []string
				for k := range e.TestHashes {
					keys = append(keys, k)
				}
				if !sameStrings(keys, all) || !e.AllTests {
					t.Errorf("saved entry: test hashes %v, AllTests %v, want %v, true", keys, e.AllTests, all)
				}
			}
		}
	}
}

// TestRunAloneNoInfectionWarning checks that with --no-infection, the warning about a test that
// failed its alone check with no mutant active does not mention infection recording, which did not
// take place.
func TestRunAloneNoInfectionWarning(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].soloBroken = true
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	cfg := c.config()
	cfg.NoInfection = true
	rep, _ := c.runConfig(cfg)
	want := aloneFailureWarning("example.com/inf", "TestB", true)
	if !slices.Equal(rep.Warnings, []string{want}) || strings.Contains(want, "recording") {
		t.Errorf("Warnings = %q, want [%q] (without mentioning recording)", rep.Warnings, want)
	}
}

// TestRunAloneRecheckWarning checks that a test that failed in record mode and passed its alone
// check with no mutant active is named in a warning (if it sometimes fails when run alone, mutants
// can become Killed regardless of the mutation).
func TestRunAloneRecheckWarning(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].recordFail = true // TestB
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	rep, _ := c.run()
	if want := recheckWarning("example.com/inf", "TestB"); !slices.Equal(rep.Warnings, []string{want}) {
		t.Errorf("Warnings = %q, want [%q]", rep.Warnings, want)
	}
}

// TestRunAloneCheckTimeout checks that a test whose alone check with no mutant active timed out is
// not considered to have passed (a test that hangs is not run alone to evaluate mutants; its units
// run all tests together in the end, with a warning).
func TestRunAloneCheckTimeout(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].recordFail = true // TestB: its recording fails, and
	world["example.com/inf"][1].aloneHang = true  // it hangs when run alone with no mutant active
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	cfg := c.config()
	cfg.aloneTimeout = 300 * time.Millisecond
	rep, _ := c.runConfig(cfg)
	if l := c.f.launches("Pos >→<"); !slices.Equal(l, []string{"TestA", "*"}) {
		t.Errorf("Pos >→< launches %v, want [TestA *] (all tests together instead of TestB alone, since there is no evidence that it passes alone)", l)
	}
	if want := aloneFailureWarning("example.com/inf", "TestB", false); !slices.Equal(rep.Warnings, []string{want}) {
		t.Errorf("Warnings = %q, want [%q]", rep.Warnings, want)
	}
}

// TestRunCrossPackageAloneWarningOnce checks that the warning about a test of another test source
// that failed its alone check is given only once per test (when failed tests were added batch by
// batch, the same test was warned about twice). TestOne covers b.Pos and TestTwo covers b.Unused,
// and both fail only when run alone.
func TestRunCrossPackageAloneWarningOnce(t *testing.T) {
	parallelRun(t)
	module := map[string]string{}
	for k, v := range crossModule {
		module[k] = v
	}
	module["e2e/e2e_test.go"] = `package e2e

import (
	"testing"

	"example.com/cross/b"
)

func TestOne(t *testing.T) { _ = b.Pos(1) }

func TestTwo(t *testing.T) { _ = b.Unused(1) }
`
	world := crossWorld()
	world["example.com/cross/e2e"] = []*fakeTest{
		{name: "TestOne", covers: []string{"example.com/cross/b.Pos"}, soloBroken: true},
		{name: "TestTwo", covers: []string{"example.com/cross/b.Unused"}, soloBroken: true},
	}
	c := newFakeEnv(t, module, world)
	c.cacheDir = ""
	c.f.list = memoList(realToolchain{}.listDeps)
	rep, _ := c.runConfig(c.crossConfig(true, "./..."))
	want := []string{aloneFailureWarning("example.com/cross/e2e", "TestOne", false), aloneFailureWarning("example.com/cross/e2e", "TestTwo", false)}
	if got := slices.Sorted(slices.Values(rep.Warnings)); !slices.Equal(got, want) {
		t.Errorf("Warnings = %q, want %q (once per test)", got, want)
	}
}

// TestRunCrossPackageDroppedTogether checks that a test source that was dropped because it fails
// with no mutant active (it has a test that fails alone) does not leave the mark for tests run
// together (Entry.Together) on verdicts for which no tests ran together.
func TestRunCrossPackageDroppedTogether(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	c.f.test("example.com/cross/e2e", "TestZero").broken = true
	cfg := c.config("./...")
	cfg.Mutators, cfg.CrossPackage = nil, true
	c.runConfig(cfg)
	snap := readSnapshot(t, c.cacheDir)
	n := 0
	for _, pkg := range snap.Packages {
		for key, e := range pkg.Mutants {
			if len(e.Together) != 0 {
				t.Errorf("%s: %s(%s) has Together set (e2e was dropped, so nothing ran together)", key, e.Status, e.KilledBy)
			}
			n++
		}
	}
	if n == 0 {
		t.Fatal("no entries")
	}
}

// readSnapshot reads the snapshot in the cache directory dir.
func readSnapshot(t *testing.T, dir string) cache.Snapshot {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, cache.FileName))
	if err != nil {
		t.Fatal(err)
	}
	var s cache.Snapshot
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// sameStrings reports whether a and b are equal, ignoring order.
func sameStrings(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}
