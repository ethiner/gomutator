package cache

import (
	"slices"
)

// This file is about doubts: the Unchecked tests of an entry, which may have passed only because of others that
// were running at the same time. A doubt speaks against older results that are based on the same pass, and it
// lasts until a newer run settles it. That another entry with the same package hash has replaced the one with
// the doubt does not settle it: that run may have timed out, or not have used the test. So what is replaced
// leaves behind what it said about doubts (condense).

// EntriesOf returns what prev says about the mutant key, the newest first: at most one result for each package
// hash, and the other doubts with that hash that are not settled (FPCandidate.Doubts).
func EntriesOf(prev []FPCandidate, key string) []CandidateEntry {
	var out []CandidateEntry
	for _, c := range prev {
		if e, ok := c.Mutants[key]; ok {
			out = append(out, e)
		}
		out = append(out, c.Doubts[key]...)
	}
	slices.SortFunc(out, func(a, b CandidateEntry) int { return b.Compare(a) })
	return out
}

// supersedes reports whether e says more about the mutant than d, because it is newer. An entry of the seed
// does not supersede one of the store's own directory, about which its run did not know (SegmentStore).
func (e CandidateEntry) supersedes(d CandidateEntry) bool {
	return e.Compare(d) > 0 && (d.Seed || !e.Seed)
}

// verified returns the tests of which the run that evaluated e found out for certain what they do with the
// mutant. Tests alone does not say that: it also has the tests that were not run any more after another one had
// detected the mutant. Nor does AllTests, which is only about the test sources of that run, all of whose tests
// are in Tests.
func (e Entry) verified() []string {
	switch {
	case cleanSurvived(e):
		return e.Tests
	case e.Status == "Killed" && e.KilledBy != "":
		return []string{e.KilledBy}
	}
	return nil
}

// Settles reports whether e settles the doubt of d about the test t: it is newer, its run could know about the
// doubt (supersedes), and that run has seen what the test does with the mutant.
func (e CandidateEntry) Settles(d CandidateEntry, t string) bool {
	return e.supersedes(d) && slices.Contains(e.verified(), t)
}

// unsettled returns those of the doubts of d that matter for e, a result with the same tests or some of them:
// none of entries settles them for the code and the version of the test that e is about. What a run found out
// about another version says nothing about this one.
func (e Entry) unsettled(d CandidateEntry, entries []CandidateEntry) []string {
	if d.ScopeHash != e.ScopeHash {
		return nil
	}
	var out []string
	for _, t := range d.Unchecked {
		if !slices.ContainsFunc(entries, func(n CandidateEntry) bool {
			return n.ScopeHash == e.ScopeHash && n.TestHashes[t] == e.TestHashes[t] && n.Settles(d, t)
		}) {
			out = append(out, t)
		}
	}
	return out
}

// Doubtful returns, sorted, those of the tests of e about which one of entries, the previous results of the same
// mutant (EntriesOf), has a doubt that neither e supersedes nor any of them settles. If there are any, e must
// not be used.
func (e CandidateEntry) Doubtful(entries []CandidateEntry) []string {
	var out []string
	for _, d := range entries {
		if !e.supersedes(d) {
			out = append(out, e.unsettled(d, entries)...)
		}
	}
	out = slices.DeleteFunc(out, func(t string) bool { return !slices.Contains(e.Tests, t) })
	slices.Sort(out)
	return slices.Compact(out)
}

// history returns everything that segs say about each mutant: all entries, and what is left of those that were
// replaced when segments were combined (segment.Doubts).
func history(segs []loadedSegment) map[string][]CandidateEntry {
	out := map[string][]CandidateEntry{}
	for _, l := range segs {
		for key, e := range l.seg.Mutants {
			out[key] = append(out[key], l.entry(e))
		}
		for key, notes := range l.seg.Doubts {
			for _, e := range notes {
				out[key] = append(out[key], l.entry(e))
			}
		}
	}
	return out
}

// condense returns what has to be known about all, the history of a mutant with one package hash, besides
// newest, the entry in it that mergeEntries prefers to the others: for each test, the newest doubt and the newest entry that can settle
// one, if newest does not say the same. They are in the form of a Survived, sorted by age, which has only the
// tests that it is about: in Unchecked for a doubt, and in Tests otherwise.
//
// The latter are needed as well. Otherwise, a doubt would come back that was settled before a Timeout replaced
// the entry that settled it. The versions of the tests are not, because the package hash covers them.
//
// The own directory of the store counts for more than the seed: its doubts can only be settled there, and what
// settles a doubt there does so in both. So of the seed, only what is newer is added. It can also be newer than
// newest, if that is an Unchecked entry that holds the seed back (heldBack). Then newest has not replaced it, and
// what settles newest, with another package hash, need not settle a doubt in it.
func condense(all []CandidateEntry, newest CandidateEntry) []CandidateEntry {
	type note struct {
		scope, test   string
		settled, seed bool
	}
	noted := map[note]bool{}
	add := func(e CandidateEntry, tests []string, settled bool) (added []string) {
		for _, t := range tests {
			n := note{e.ScopeHash, t, settled, false}
			known := noted[n]
			n.seed = e.Seed
			if !known && !noted[n] {
				noted[n] = true
				added = append(added, t)
			}
		}
		slices.Sort(added)
		return added
	}
	var out []CandidateEntry
	for _, e := range slices.SortedFunc(slices.Values(all), func(a, b CandidateEntry) int { return b.Compare(a) }) {
		age := e.Compare(newest)
		if age == 0 {
			e = newest
		}
		doubts, settled := add(e, e.Unchecked, false), add(e, e.verified(), true)
		if age != 0 && len(doubts)+len(settled) > 0 {
			out = append(out, CandidateEntry{
				Entry: Entry{ScopeHash: e.ScopeHash, Status: "Survived", Tests: settled, Unchecked: doubts},
				At:    e.At, Writer: e.Writer, Seed: e.Seed, Replaced: age < 0,
			})
		}
	}
	return out
}

// hiddenDoubts returns the doubts in all, the history of a mutant with one package hash, that newest has
// replaced or holds back (condense), unless any entry with the hash settles them.
func hiddenDoubts(all []CandidateEntry, newest CandidateEntry) []CandidateEntry {
	var out []CandidateEntry
	for _, d := range condense(all, newest) {
		d.Tests = nil
		d.Unchecked = slices.DeleteFunc(d.Unchecked, func(t string) bool {
			return slices.ContainsFunc(all, func(n CandidateEntry) bool { return n.ScopeHash == d.ScopeHash && n.Settles(d, t) })
		})
		if len(d.Unchecked) > 0 {
			out = append(out, d)
		}
	}
	return out
}
