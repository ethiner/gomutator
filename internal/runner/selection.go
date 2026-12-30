package runner

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ethiner/gomutator/internal/diff"
	"github.com/ethiner/gomutator/internal/instrument"
)

// selection narrows the mutants of the target packages to those that a run evaluates and reports, in
// three steps. Each one only sees what the one before it left:
//
//  1. candidates looks at each mutant on its own, before anything is run: it has to overlap changes
//     (Config.Since) and its key has to be in only (Config.Only). With both, a mutant has to satisfy
//     both. With Config.IncludeTestChanges, the mutants of a package whose tests changed (affected) do not
//     have to overlap changes yet, because the changed tests may cover them.
//  2. covered looks at each mutant of such a package once the tests that cover it are known (pickCovered;
//     pkgRun.run): it has to overlap changes, or a changed test has to cover it.
//  3. sampleLines looks at all mutants that are left at once, and keeps at most perLine for each line
//     (Config.MutantsPerLine). The others are still reported, as Pending. This is before anything is run
//     (choose), except for the packages that go through step 2 (pickCovered): there, a mutant that is not
//     selected must not take the place of one that is.
//
// The mutants that are only reported or counted anyway (ignored and excluded ones) are never evaluated, so
// it is not known which tests cover them. They go only through step 1, and always have to overlap changes
// (pick). A dry run ends before step 2.
//
// The zero value selects everything. Leaving out mutants in any step keeps their entries in the cache
// (snapshotSaver.update).
type selection struct {
	changes *diff.Changes   // nil without Config.Since
	only    map[string]bool // nil without Config.Only
	perLine int             // 0 without Config.MutantsPerLine
	// tests holds the tests that changed, and affected the paths of the packages that are evaluated with
	// them. Both are nil without Config.IncludeTestChanges (addTestChanges).
	tests    testChanges
	affected map[string]bool
	// covered reports whether to keep a mutant whose tests have been selected (selectTests; Tests).
	// Its Status is Pending, or NoCoverage or CompileError if it will not be run. If the time was up
	// before the tests were known, it is Pending as OutOfTime (reuseSome). nil keeps all of them.
	covered func(*MutantResult) bool
}

// newSelection returns the selection for cfg among the mutants of in, and warnings about it.
//
// Config.Only names single mutants, so a run that leaves one out without a word would look as if the
// mutant had been evaluated, and one that evaluates nothing would pass every quality gate. So a key
// that no mutant has is an error. With Config.Since too, a key whose mutant does not overlap the
// changes gives a warning, or an error if that leaves no mutant at all. Keys are checked before git
// runs. Mutants ignored by directives and by Config.SkipCalls have keys too (they are reported as
// Ignored), but those not created because of Config.Mutators or Config.ExcludeFiles do not.
//
// The changes are computed only once per run, so that the ignored mutants and those to evaluate are
// selected with the same ranges. With Config.IncludeTestChanges, the selection is not complete yet
// (addTestChanges), and neither are the keys compared with the changes (checkOnly).
func newSelection(ctx context.Context, dir string, cfg Config, in *instrument.Instrumenter) (selection, []string, error) {
	s := selection{perLine: cfg.MutantsPerLine}
	if cfg.tuneSelection != nil {
		cfg.tuneSelection(&s)
	}
	all := slices.Concat(in.Mutants, ignoredMutants(in.Ignored))
	if len(cfg.Only) > 0 {
		s.only = map[string]bool{}
		for _, k := range cfg.Only {
			s.only[k] = true
		}
		if missing := missingKeys(cfg.Only, all); len(missing) > 0 {
			return s, nil, fmt.Errorf("--only: no mutant in the target packages has the key %s"+
				" (copy keys from the id fields of --format json or agent; mutants left out by --mutators or --exclude-files cannot be selected)",
				strings.Join(missing, ", "))
		}
	}
	if cfg.Since == "" {
		return s, nil, nil
	}
	var err error
	if s.changes, err = diffChanged(ctx, dir, cfg.Since); err != nil {
		return s, nil, err
	}
	if cfg.IncludeTestChanges {
		return s, nil, nil
	}
	warnings, err := checkOnly(cfg, s.pick(all))
	return s, warnings, err
}

// checkOnly compares the keys of Config.Only with left, the mutants that Config.Since leaves of them. It
// returns a warning for each key that is not among them, or an error if left is empty.
func checkOnly(cfg Config, left []instrument.Mutant) ([]string, error) {
	if len(cfg.Only) == 0 {
		return nil, nil
	}
	one, all := "does not overlap the changes of --since "+cfg.Since, "overlap the changes of --since "+cfg.Since
	if cfg.IncludeTestChanges {
		one, all = "neither overlaps the changes of --since "+cfg.Since+" nor is covered by a changed test", all+" or are covered by a changed test"
	}
	if len(left) == 0 {
		return nil, fmt.Errorf("--only: none of the selected mutants %s, so there is nothing to evaluate", all)
	}
	var warnings []string
	for _, k := range missingKeys(cfg.Only, left) {
		warnings = append(warnings, fmt.Sprintf("--only: the mutant with the key %s %s, so it is left out", k, one))
	}
	return warnings, nil
}

// addTestChanges completes s for Config.IncludeTestChanges, once the test sources of the run are known:
// pkgs are the target packages, and deps is the output of go list. If no test has changed, s stays as it is,
// so that the run does not need the coverage for the selection.
func (s *selection) addTestChanges(ctx context.Context, pkgs []*instrument.Package, sources *sourceSet, deps depSums) error {
	tests, err := findTestChanges(ctx, s.changes, sources, deps)
	if err != nil || len(tests) == 0 {
		return err
	}
	s.tests, s.affected = tests, map[string]bool{}
	for _, p := range pkgs {
		if s.testsChanged(sources.linking(p.PkgPath)) {
			s.affected[p.PkgPath] = true
		}
	}
	s.covered = func(r *MutantResult) bool {
		switch {
		case s.overlaps(&r.Mutant):
			return true
		case r.Status == CompileError, r.Status == Pending && r.PendingReason == OutOfTime:
			return true // It is not known which tests cover it.
		}
		return slices.ContainsFunc(r.Tests, func(t string) bool { return tests.includes(r.PkgPath, t) })
	}
	return nil
}

// testsChanged reports whether tests of any of sources changed.
func (s *selection) testsChanged(sources []*testSource) bool {
	return slices.ContainsFunc(sources, func(src *testSource) bool {
		_, ok := s.tests[src.path]
		return ok
	})
}

// overlaps reports whether m overlaps the changes of Config.Since. Without it, every mutant does.
func (s *selection) overlaps(m *instrument.Mutant) bool {
	return s.changes == nil || s.changes.Intersects(m.File, m.StartLine, m.EndLine)
}

// late reports whether the mutants of the package pkg go through step 2, so that it takes the coverage to
// tell which of them are selected.
func (s *selection) late(pkg string) bool {
	return s.covered != nil && (s.tests == nil || s.affected[pkg])
}

// missingKeys returns those of keys, quoted and without duplicates, that no mutant in mutants has.
func missingKeys(keys []string, mutants []instrument.Mutant) []string {
	found := map[string]bool{}
	for _, m := range mutants {
		found[m.Key] = true
	}
	var out []string
	for _, k := range keys {
		if !found[k] {
			found[k] = true
			out = append(out, strconv.Quote(k))
		}
	}
	return out
}

// pick returns only those of mutants that Config.Since and Config.Only select, without regard to changed
// tests.
func (s *selection) pick(mutants []instrument.Mutant) []instrument.Mutant {
	return s.filter(mutants, s.overlaps)
}

// candidates returns only the mutants that step 1 of s selects.
func (s *selection) candidates(mutants []instrument.Mutant) []instrument.Mutant {
	return s.filter(mutants, func(m *instrument.Mutant) bool { return s.affected[m.PkgPath] || s.overlaps(m) })
}

// filter returns only those of mutants that Config.Only names and that keep accepts.
func (s *selection) filter(mutants []instrument.Mutant, keep func(*instrument.Mutant) bool) []instrument.Mutant {
	if s.changes == nil && s.only == nil {
		return mutants
	}
	var selected []instrument.Mutant
	for _, m := range mutants {
		if (s.only == nil || s.only[m.Key]) && keep(&m) {
			selected = append(selected, m)
		}
	}
	return selected
}

// sample is step 3 of s. With Config.Only, the user has named every mutant that is left, so it keeps them
// all.
func (s *selection) sample(mutants []instrument.Mutant) (selected, sampledOut []instrument.Mutant) {
	if s.perLine <= 0 || s.only != nil {
		return mutants, nil
	}
	return sampleLines(mutants, s.perLine)
}

// choose returns those of mutants, the ones that can be evaluated, that s selects as far as this is known
// before the coverage, and those that only step 3 leaves out. The mutants of the packages that go through
// step 2 (late) are all in selected, and pickCovered makes the final choice among them.
func (s *selection) choose(mutants []instrument.Mutant) (selected, sampledOut []instrument.Mutant) {
	var early, late []instrument.Mutant
	for _, m := range s.candidates(mutants) {
		if s.late(m.PkgPath) {
			late = append(late, m)
		} else {
			early = append(early, m)
		}
	}
	selected, sampledOut = s.sample(early)
	return append(late, selected...), sampledOut
}

// pickCovered applies steps 2 and 3 of s to the results of the package pkg, if it goes through step 2
// (late). It returns only the results that are selected, and the mutants that only step 3 leaves out. It
// reuses the array of results.
func (s *selection) pickCovered(pkg string, results []MutantResult) (selected []MutantResult, sampledOut []instrument.Mutant) {
	if !s.late(pkg) {
		return results, nil
	}
	results = slices.DeleteFunc(results, func(r MutantResult) bool { return !s.covered(&r) })
	mutants := make([]instrument.Mutant, len(results))
	for i := range results {
		mutants[i] = results[i].Mutant
	}
	_, sampledOut = s.sample(mutants)
	left := map[int]bool{}
	for _, m := range sampledOut {
		left[m.ID] = true
	}
	return slices.DeleteFunc(results, func(r MutantResult) bool { return left[r.ID] }), sampledOut
}
