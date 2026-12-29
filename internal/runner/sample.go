package runner

import (
	"cmp"
	"slices"

	"github.com/ethiner/gomutator/internal/instrument"
	"github.com/ethiner/gomutator/internal/mutators"
)

// sampleLines divides mutants into those to evaluate, at most perLine for each line, and the others, both
// in the same order as in mutants. A mutant belongs to the line on which its mutation site starts
// (instrument.Mutant.StartLine).
//
// Of the mutants of a line, it prefers those that are the most likely to show a gap in the tests:
//
//  1. Those that a test can detect at all. Equivalent ones are not even run, so they would only take the
//     place of one that says something.
//  2. Those of the mutators with the lower mutators.Rank.
//  3. Those with the lower key, which is a hash and does not depend on the position. So the choice looks
//     random, but it is the same in every run, also after code around it was added or moved, and the
//     previous results of the mutants chosen can be reused.
func sampleLines(mutants []instrument.Mutant, perLine int) (selected, others []instrument.Mutant) {
	type line struct {
		file string
		line int
	}
	byLine := map[line][]instrument.Mutant{}
	for _, m := range mutants {
		l := line{m.File, m.StartLine}
		byLine[l] = append(byLine[l], m)
	}
	keep := map[int]bool{}
	for _, ms := range byLine {
		slices.SortFunc(ms, compareProductivity)
		for _, m := range ms[:min(perLine, len(ms))] {
			keep[m.ID] = true
		}
	}
	for _, m := range mutants {
		if keep[m.ID] {
			selected = append(selected, m)
		} else {
			others = append(others, m)
		}
	}
	return selected, others
}

// compareProductivity orders mutants of the same line as described for sampleLines.
func compareProductivity(a, b instrument.Mutant) int {
	equivalent := func(m instrument.Mutant) int {
		if m.Equivalent {
			return 1
		}
		return 0
	}
	return cmp.Or(
		cmp.Compare(equivalent(a), equivalent(b)),
		cmp.Compare(mutators.Rank(a.Mutator), mutators.Rank(b.Mutator)),
		cmp.Compare(a.Key, b.Key),
		cmp.Compare(a.ID, b.ID))
}
