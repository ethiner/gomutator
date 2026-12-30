package cache

import (
	"maps"
	"slices"
)

// This file is about doubts: the Unchecked tests of an entry, which may have passed only because of others that
// were running at the same time. A doubt speaks against older results that are based on the same pass, and it
// lasts until a newer run settles it. That another entry with the same package hash has replaced the one with
// the doubt does not settle it: that run may have timed out, or not have used the test. So what is replaced
// leaves behind what it said about doubts (condense).
//
// A result settles a doubt only for the version of the test that its run had. All results with one package hash
// have the same version, but there can be older ones of another version with another package hash. So a doubt that
// was settled within its package hash is still there for them (CandidateEntry.Settled).

// EntriesOf returns what prev says about the mutant key, the newest first: at most one result for each package
// hash, and the other doubts with that hash (FPCandidate.Doubts).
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
// none of entries settles them for the code and the version of the test that e is about, nor has one that was
// replaced (CandidateEntry.Settled). What a run found out about another version says nothing about this one.
func (e Entry) unsettled(d CandidateEntry, entries []CandidateEntry) []string {
	if d.ScopeHash != e.ScopeHash {
		return nil
	}
	var out []string
	for _, t := range slices.AppendSeq(slices.Clone(d.Unchecked), maps.Keys(d.Settled)) {
		if version, ok := d.Settled[t]; ok && version == e.TestHashes[t] {
			continue
		}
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
// newest, the newest entry in it: for each test, the newest doubt and the newest entry that can settle one, if
// newest does not say the same. They are in the form of a Survived, sorted by age, which has only the tests that
// it is about: in Unchecked for a doubt, and in Tests and TestHashes otherwise.
//
// The latter are needed as well. Otherwise, a doubt would come back that was settled before a Timeout replaced
// the entry that settled it. They have the versions of their tests, because newest need not know them, and the
// doubt still counts for others (CandidateEntry.Settled).
//
// The own directory of the store counts for more than the seed: its doubts can only be settled there, and what
// settles a doubt there does so in both. So of the seed, only what is newer is added. In the same way, an entry
// of the seed does not replace one of the store's own directory, so if the newest one there is a doubt, the caller
// can still tell that it is the newest one.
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
	own := false // whether there was a newer one of the store's own directory
	for _, e := range slices.SortedFunc(slices.Values(all), func(a, b CandidateEntry) int { return b.Compare(a) }) {
		isNewest := e.Compare(newest) == 0
		if isNewest {
			e = newest
		}
		doubts, settled := add(e, e.Unchecked, false), add(e, e.verified(), true)
		if !isNewest && len(doubts)+len(settled) > 0 {
			var versions map[string]string
			for _, t := range settled {
				if h, ok := e.TestHashes[t]; ok {
					if versions == nil {
						versions = map[string]string{}
					}
					versions[t] = h
				}
			}
			out = append(out, CandidateEntry{
				Entry: Entry{ScopeHash: e.ScopeHash, Status: "Survived", Tests: settled, TestHashes: versions, Unchecked: doubts},
				At:    e.At, Writer: e.Writer, Seed: e.Seed, Replaced: e.Seed || own,
			})
		}
		own = own || !e.Seed
	}
	return out
}

// hiddenDoubts returns the doubts in all, the history of a mutant with one package hash, besides those of newest
// (condense). Those that any entry with the hash settles are in Settled, with the version of the test in the
// newest such entry, and the others in Unchecked.
func hiddenDoubts(all []CandidateEntry, newest CandidateEntry) []CandidateEntry {
	var out []CandidateEntry
	for _, d := range condense(all, newest) {
		var open []string
		var settled map[string]string
		for _, t := range d.Unchecked {
			var by *CandidateEntry
			for i, n := range all {
				if n.ScopeHash == d.ScopeHash && n.Settles(d, t) && (by == nil || n.Compare(*by) > 0) {
					by = &all[i]
				}
			}
			if by == nil {
				open = append(open, t)
				continue
			}
			if settled == nil {
				settled = map[string]string{}
			}
			settled[t] = by.TestHashes[t]
		}
		if len(d.Unchecked) > 0 {
			out = append(out, CandidateEntry{
				Entry: Entry{ScopeHash: d.ScopeHash, Unchecked: open},
				At:    d.At, Writer: d.Writer, Seed: d.Seed, Replaced: d.Replaced, Settled: settled,
			})
		}
	}
	return out
}
