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
//   - The entry is based on a test about which there is still a doubt (openDoubts). The newest entry does not
//     show that if its run did not use the test, for example without --cross-package.
//   - Of the entries that could be used, one is Killed and another one Survived. They were evaluated with
//     the same code of the function and the same tests, so something that neither covers made the
//     difference, such as a function that this one calls. It is not known which of them applies now.
//
// Timeout and Survived do not contradict each other: with a short --timeout, a mutant that survives can be
// Timeout. Two results with the same package hash do not either, because the newer one replaces the other
// one (as with --no-cache), so entries does not have both.
func chooseEntry(entries []cache.CandidateEntry, plan cache.Plan, noInfection bool) (e cache.CandidateEntry, ok bool) {
	var same, usable []cache.CandidateEntry
	for _, e := range entries {
		if e.ScopeHash != plan.ScopeHash {
			continue
		}
		same = append(same, e)
		if e.Reusable(plan) && e.ReusableIn(noInfection) {
			usable = append(usable, e)
		}
	}
	if len(usable) == 0 || len(same[0].Unchecked) > 0 {
		return e, false
	}
	own := slices.IndexFunc(same, func(e cache.CandidateEntry) bool { return !e.Seed })
	if own >= 0 && len(same[own].Unchecked) > 0 {
		return e, false
	}
	has := func(st Status) bool {
		return slices.ContainsFunc(usable, func(e cache.CandidateEntry) bool { return e.Status == st.String() })
	}
	if has(Killed) && has(Survived) {
		return e, false
	}
	e = usable[0]
	if slices.ContainsFunc(openDoubts(same), func(t string) bool { return basedOn(e, t) }) {
		return e, false
	}
	return e, true
}

// basedOn reports whether the test t is among those that the entry e was evaluated with.
func basedOn(e cache.CandidateEntry, t string) bool { return e.AllTests || slices.Contains(e.Tests, t) }

// openDoubts returns the tests that a run that evaluates a mutant again has to treat as contended
// (markUnchecked): those in the Unchecked of any of entries, the previous results of the mutant (entriesOf),
// whatever their ScopeHash, because an edit of the function does not change how a test behaves.
//
// A doubt about a test is settled, and does not count any more, once there is a newer entry that is based on
// the test and has no doubts itself. Otherwise, it would come back for as long as the store has the old
// entry. An entry of the seed cannot settle a doubt of the store's own directory (chooseEntry).
func openDoubts(entries []cache.CandidateEntry) []string {
	var out []string
	for i, e := range entries {
		for _, t := range e.Unchecked {
			settled := slices.ContainsFunc(entries[:i], func(n cache.CandidateEntry) bool {
				return len(n.Unchecked) == 0 && basedOn(n, t) && (e.Seed || !n.Seed)
			})
			if !settled && !slices.Contains(out, t) {
				out = append(out, t)
			}
		}
	}
	return out
}
