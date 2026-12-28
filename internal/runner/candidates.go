package runner

import (
	"slices"

	"github.com/ethiner/gomutator/internal/cache"
)

// entriesOf returns the previous results of the mutant key, at most one for each package hash, the newest
// first.
func entriesOf(prev []cache.FPCandidate, key string) []cache.CandidateEntry {
	var out []cache.CandidateEntry
	for _, c := range prev {
		if e, ok := c.Mutants[key]; ok {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b cache.CandidateEntry) int { return b.Compare(a) })
	return out
}

// chooseEntry returns the one of entries, the previous results of one mutant (entriesOf), to use for a run
// that would evaluate the mutant according to plan. ok is false if the mutant has to be evaluated. That a
// run on another branch has saved something for other code since does not matter, but there are cases in
// which an entry that could be used by itself (cache.Entry.Reusable and ReusableIn) is not. All of them
// look only at the entries with the same ScopeHash:
//
//   - The newest entry is Unchecked. An older one may be based on the same passes that turned out to be
//     doubtful.
//   - The newest entry of the store's own directory is Unchecked, even if one of the seed is newer. The run
//     that saved the latter did not know about the doubt (cache.SegmentStore).
//   - There is still a doubt about one of the tests of the entry, and the entry does not supersede the one
//     with the doubt (supersedes). The newest entry does not show that if its run did not use the test, for
//     example without --cross-package, or used another version of it. What a run found out about another
//     version does not settle the doubt here. An entry that does supersede the one with the doubt is either
//     Survived, and settles it, or its verdict does not depend on whether that test passes.
//   - Of the entries that are valid for plan, one is Killed and another one Survived. They were evaluated
//     with the same code of the function and the same tests, so something that neither covers made the
//     difference, such as a function that this one calls. It is not known which of them applies now. This
//     includes entries that only ReusableIn rejects, because it does so for the sake of the marks and not
//     because their verdicts are wrong.
//
// Timeout and Survived do not contradict each other: with a short --timeout, a mutant that survives can be
// Timeout. Two results with the same package hash do not either, because the newer one replaces the other
// one (as with --no-cache), so entries does not have both.
func chooseEntry(entries []cache.CandidateEntry, plan cache.Plan, noInfection bool) (e cache.CandidateEntry, ok bool) {
	var same, valid []cache.CandidateEntry
	for _, e := range entries {
		if e.ScopeHash != plan.ScopeHash {
			continue
		}
		same = append(same, e)
		if e.Reusable(plan) && len(e.Unchecked) == 0 {
			valid = append(valid, e)
		}
	}
	// valid is in the same order, so this is the newest one.
	i := slices.IndexFunc(valid, func(e cache.CandidateEntry) bool { return e.ReusableIn(noInfection) })
	if i < 0 || len(same[0].Unchecked) > 0 {
		return e, false
	}
	own := slices.IndexFunc(same, func(e cache.CandidateEntry) bool { return !e.Seed })
	if own >= 0 && len(same[own].Unchecked) > 0 {
		return e, false
	}
	has := func(st Status) bool {
		return slices.ContainsFunc(valid, func(e cache.CandidateEntry) bool { return e.Status == st.String() })
	}
	if has(Killed) && has(Survived) {
		return e, false
	}
	e = valid[i]
	for _, d := range same {
		if supersedes(e, d) {
			continue
		}
		for _, t := range d.Unchecked {
			if slices.Contains(e.Tests, t) && !slices.ContainsFunc(same, func(n cache.CandidateEntry) bool {
				return settles(n, d, t) && n.TestHashes[t] == e.TestHashes[t]
			}) {
				return e, false
			}
		}
	}
	return e, true
}

// openDoubts returns the tests that a run that evaluates a mutant again has to treat as contended
// (markUnchecked): those about which any of entries, the previous results of the mutant (entriesOf), has a
// doubt that no other one settles. Without the latter, the doubt would come back for as long as the store has
// the entry. This is only a hint for the evaluation, so in contrast to chooseEntry, neither the ScopeHash nor
// the hash of the test matters: an edit seldom changes whether a test gets along with others.
func openDoubts(entries []cache.CandidateEntry) []string {
	var out []string
	for _, d := range entries {
		for _, t := range d.Unchecked {
			if !slices.Contains(out, t) && !slices.ContainsFunc(entries, func(e cache.CandidateEntry) bool { return settles(e, d, t) }) {
				out = append(out, t)
			}
		}
	}
	return out
}

// settles reports whether e settles the doubt of d about the test t: it supersedes d, and its run has seen
// what the test does with the mutant.
func settles(e, d cache.CandidateEntry, t string) bool { return supersedes(e, d) && verified(e, t) }

// supersedes reports whether e says more about the mutant than d, because it is newer. An entry of the seed
// does not supersede one of the store's own directory, about which its run did not know (chooseEntry).
func supersedes(e, d cache.CandidateEntry) bool { return e.Compare(d) > 0 && (d.Seed || !e.Seed) }

// verified reports whether the run that evaluated e found out for certain what the test t does with the
// mutant. Entry.Tests alone does not say that: it also has the tests that were not run any more after another
// one had detected the mutant. Nor does AllTests, which is only about the test sources of that run, all of
// whose tests are in Tests.
func verified(e cache.CandidateEntry, t string) bool {
	switch e.Status {
	case Survived.String():
		return len(e.Unchecked) == 0 && slices.Contains(e.Tests, t)
	case Killed.String():
		return e.KilledBy == t
	}
	return false
}
