package runner

import (
	"slices"

	"github.com/ethiner/gomutator/internal/cache"
)

// entriesOf returns the previous results of the mutant key, at most one for each package hash, and the doubts
// that these have replaced but not settled, the newest first (cache.EntriesOf).
func entriesOf(prev []cache.FPCandidate, key string) []cache.CandidateEntry {
	return cache.EntriesOf(prev, key)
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
//     with the doubt (cache.CandidateEntry.Doubtful). The one with the doubt may have been replaced by a newer
//     one with the same package hash that says nothing about the test, such as a Timeout. The newest entry
//     does not show that if its run did not use the test, for example without --cross-package, or used
//     another version of it. What a run found out about another version does not settle the doubt here. An
//     entry that does supersede the one with the doubt is either Survived, and settles it, or its verdict
//     does not depend on whether that test passes.
//   - Of the entries that are valid for plan, one is Killed and another one Survived. They were evaluated
//     with the same code of the function and the same tests, so something that neither covers made the
//     difference, such as a function that this one calls. It is not known which of them applies now. This
//     includes entries that only ReusableIn rejects, because it does so for the sake of the marks and not
//     because their verdicts are wrong.
//
// Timeout and Survived do not contradict each other: with a short --timeout, a mutant that survives can be
// Timeout. Two results with the same package hash do not either, because the newer one replaces the other
// one (as with --no-cache), so entries does not have both. Of the latter, only a doubt is left.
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
	if i < 0 {
		return e, false
	}
	// What was replaced is not the newest of anything, so it only counts for the third case.
	doubtful := func(newest func(cache.CandidateEntry) bool) bool {
		i := slices.IndexFunc(same, func(e cache.CandidateEntry) bool { return !e.Replaced && newest(e) })
		return i >= 0 && len(same[i].Unchecked) > 0
	}
	if doubtful(func(cache.CandidateEntry) bool { return true }) || doubtful(func(e cache.CandidateEntry) bool { return !e.Seed }) {
		return e, false
	}
	has := func(st Status) bool {
		return slices.ContainsFunc(valid, func(e cache.CandidateEntry) bool { return e.Status == st.String() })
	}
	if has(Killed) && has(Survived) {
		return e, false
	}
	e = valid[i]
	return e, len(e.Doubtful(same)) == 0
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
			if !slices.Contains(out, t) && !slices.ContainsFunc(entries, func(e cache.CandidateEntry) bool { return e.Settles(d, t) }) {
				out = append(out, t)
			}
		}
	}
	return out
}
