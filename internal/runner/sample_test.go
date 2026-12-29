package runner

import (
	"math/rand"
	"reflect"
	"slices"
	"testing"

	"github.com/ethiner/gomutator/internal/instrument"
)

// TestSampleLines checks which mutants of a line are kept, and that this does not depend on their order.
func TestSampleLines(t *testing.T) {
	m := func(key, file string, line int, mutator string) instrument.Mutant {
		return instrument.Mutant{Key: key, File: file, StartLine: line, Mutator: mutator}
	}
	equivalent := m("1", "a.go", 1, "ROR")
	equivalent.Equivalent = true
	mutants := []instrument.Mutant{
		equivalent,
		m("5", "a.go", 1, "STMT"),
		m("6", "a.go", 1, "ROR"),
		m("3", "a.go", 1, "ROR"),
		m("4", "a.go", 1, "COND"),
		m("7", "a.go", 2, "ZERO"),
		m("8", "b.go", 1, "ZERO"), // the same line of another file
		m("9", "b.go", 1, "NOT"),
	}
	for i := range mutants {
		mutants[i].ID = i
		mutants[i].Pos.Line = 100 + i // the operator can be on a later line than the start of the site
	}
	for perLine, want := range map[int][]string{
		1: {"3", "7", "9"},
		2: {"6", "3", "7", "8", "9"},
		3: {"6", "3", "4", "7", "8", "9"},
		4: {"5", "6", "3", "4", "7", "8", "9"},
		5: {"1", "5", "6", "3", "4", "7", "8", "9"},
	} {
		for range 10 {
			shuffled := slices.Clone(mutants)
			rand.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
			selected, others := sampleLines(shuffled, perLine)
			byID := func(ms []instrument.Mutant) []string {
				slices.SortFunc(ms, func(a, b instrument.Mutant) int { return a.ID - b.ID })
				var keys []string
				for _, m := range ms {
					keys = append(keys, m.Key)
				}
				return keys
			}
			if got := byID(selected); !slices.Equal(got, want) || len(selected)+len(others) != len(mutants) {
				t.Errorf("%d per line: kept %q and left out %d, want %q", perLine, got, len(others), want)
			}
		}
	}
}

// sampled returns the sorted keys of the mutants that were left out by MutantsPerLine.
func sampled(got map[string]MutantResult) []string {
	var keys []string
	for k, r := range got {
		if r.Status == Pending && r.PendingReason == SampledOut {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

// TestRunMutantsPerLine checks whole runs: the mutants left out are Pending, are not run, and are neither
// part of the score nor saved. A dry run and a repeated one leave out the same. A higher limit reuses the
// verdicts and adds others, and a lower one leaves the entries of those that it leaves out alone.
func TestRunMutantsPerLine(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	c.edit("a.go", "return a > b }", "return a > b } //gomutator:ignore all reason")
	cfg := c.config()
	cfg.Mutators = nil
	full := cfg
	full.CacheDir = ""
	_, want := c.runConfig(full)
	c.f.takeRuns()

	check := func(step string, perLine int, reuses bool) (left []string) {
		t.Helper()
		cfg := cfg
		cfg.MutantsPerLine = perLine
		dry := cfg
		dry.DryRun = true
		listed, dryGot := c.runConfig(dry)
		rep, got := c.runConfig(cfg)
		left = sampled(got)
		if !slices.Equal(sampled(dryGot), left) || listed.CountPending(NotEvaluated) != len(got)-len(left)-rep.Count(Ignored) {
			t.Errorf("%s: a dry run lists %d and leaves out %d, but the run left out %d", step, listed.CountPending(NotEvaluated), listed.CountPending(SampledOut), len(left))
		}
		perLineOf := map[instrument.Mutant]int{}
		for k, r := range got {
			if r.Status == Pending {
				if !reflect.DeepEqual(r, MutantResult{Mutant: r.Mutant, Status: Pending, PendingReason: SampledOut}) {
					t.Errorf("%s: left out, but %+v", step, r)
				}
				continue
			}
			if r.Status != want[k].Status {
				t.Errorf("%s: %s is %s, want %s", step, fakeRunName(r), r.Status, want[k].Status)
			}
			if r.Status != Ignored {
				perLineOf[instrument.Mutant{File: r.File, StartLine: r.StartLine}]++
			}
		}
		for l, n := range perLineOf {
			if perLine > 0 && n > perLine {
				t.Errorf("%s: %d mutants were evaluated on line %d", step, n, l.StartLine)
			}
		}
		if _, _, scored := rep.Score(); len(got) != len(want) || rep.Total != len(want) || scored != len(got)-len(left)-rep.Count(Ignored) {
			t.Errorf("%s: %d results of %d, %d scored", step, len(got), rep.Total, scored)
		}
		if (rep.Reused > 0) != reuses || rep.Count(Ignored) == 0 || len(rep.Warnings) != 0 {
			t.Errorf("%s: %d reused, %d Ignored, warnings %q", step, rep.Reused, rep.Count(Ignored), rep.Warnings)
		}
		return left
	}
	entries := func() int {
		n := 0
		for _, p := range c.saved() {
			n += len(p.Mutants)
		}
		return n
	}
	evaluable := len(want)
	for _, r := range want {
		if r.Status == Ignored {
			evaluable--
		}
	}

	one := check("1 per line", 1, false)
	if n := entries(); len(one) == 0 || n != evaluable-len(one) {
		t.Fatalf("1 per line: %d entries, %d left out of %d", n, len(one), evaluable)
	}
	saved := c.saved()
	c.f.takeRuns()
	if again := check("again", 1, true); !slices.Equal(again, one) || len(c.f.takeRuns()) != 0 || !reflect.DeepEqual(c.saved(), saved) {
		t.Errorf("again: left out %q, want %q, and nothing to be run or saved", again, one)
	}

	three := check("3 per line", 3, true)
	for _, k := range three {
		if !slices.Contains(one, k) {
			t.Errorf("%s is evaluated with 1 per line, but not with 3", k)
		}
	}
	for _, name := range c.f.takeRuns() {
		if !slices.ContainsFunc(one, func(k string) bool { return fakeRunName(want[k]) == name }) {
			t.Errorf("3 per line: %s was run again", name)
		}
	}
	if left := check("no limit", 0, true); len(left) != 0 || entries() != evaluable {
		t.Errorf("no limit: left out %q, %d entries, want none and %d", left, entries(), evaluable)
	}
	saved = c.saved()
	check("1 per line at last", 1, true)
	if !reflect.DeepEqual(c.saved(), saved) {
		t.Error("1 per line at last: the saved results changed")
	}

	// A mutant that Only names is evaluated even if the line has others that would be preferred.
	cfg.MutantsPerLine = 1
	rep, got := c.only(cfg, one...)
	if len(got) != len(one) || rep.Count(Pending) != 0 {
		t.Errorf("only: %d results, %d Pending; want %d and none", len(got), rep.Count(Pending), len(one))
	}
}

// TestRunMutantsPerLineBudget checks that the two reasons why a mutant can be Pending are kept apart.
func TestRunMutantsPerLineBudget(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	cfg := c.config()
	cfg.MutantsPerLine, cfg.TimeBudget = 2, 1
	rep, _ := c.runConfig(cfg)
	if late, left := rep.CountPending(OutOfTime), rep.CountPending(SampledOut); late != 12 || left != 18 || rep.Count(Pending) != 30 {
		t.Errorf("%d were too late and %d left out, want 12 and 18", late, left)
	}
	if want := budgetWarning(1, 12, 12, false, true); !slices.Equal(rep.Warnings, []string{want}) {
		t.Errorf("warnings %q, want %q", rep.Warnings, want)
	}
	if c.saved() != nil {
		t.Error("something was saved")
	}
}
