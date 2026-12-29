package cache

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"testing"
	"time"
)

// These tests check which doubts Candidates returns that a newer entry with the same package hash has replaced.
// TestCompactViews checks that it makes no difference whether the segments were combined.

// putEntry saves e for the mutant m in a segment of its own that is at seconds newer than testStart.
func putEntry(t *testing.T, dir string, at int, fp string, whole bool, e Entry) {
	t.Helper()
	put(t, dir, testStart.Add(time.Duration(at)*time.Second), fmt.Sprintf("%08x", at), fp, whole, segment{Mutants: map[string]storedEntry{"m": {Entry: e}}})
}

func timedOut(fp string) Entry {
	return Entry{Fingerprint: fp, ScopeHash: "s", Status: "Timeout", Tests: []string{"T1", "T2"}, Limit: time.Second}
}

// hiddenIn returns the doubts about the mutant m in FPCandidate.Doubts that Candidates finds, in the form
// "<seconds since testStart> <own or seed> <tests>".
func hiddenIn(s *SegmentStore) []string {
	var out []string
	for _, c := range s.Candidates("p", "cc") {
		for _, d := range c.Doubts["m"] {
			from := "own"
			if d.Seed {
				from = "seed"
			}
			out = append(out, fmt.Sprintf("%d %s %v", (d.At-testStart.UnixNano())/int64(time.Second), from, d.Unchecked))
		}
	}
	return out
}

func TestHiddenDoubts(t *testing.T) {
	type saved struct {
		seed bool
		e    Entry
	}
	own := func(e Entry) saved { return saved{false, e} }
	seed := func(e Entry) saved { return saved{true, e} }
	doubt, clean, timeout := survived(fpB, "T1"), survived(fpB), timedOut(fpB)
	narrow := survived(fpB)
	narrow.Tests = []string{"T2"}
	unstamped := narrow
	unstamped.Fingerprint = ""
	other := func(st string) Entry { return Entry{Fingerprint: fpB, ScopeHash: "s", Status: st} }
	for _, tt := range []struct {
		name    string
		entries []saved // the first one is one second newer than testStart
		want    []string
	}{
		{"Timeout", []saved{own(doubt), own(timeout)}, []string{"1 own [T1]"}},
		{"Killed by another test", []saved{own(doubt), own(killed(fpB, "T2"))}, []string{"1 own [T1]"}},
		{"NoCoverage", []saved{own(doubt), own(other("NoCoverage"))}, []string{"1 own [T1]"}},
		{"CompileError", []saved{own(doubt), own(other("CompileError"))}, []string{"1 own [T1]"}},
		{"without the test", []saved{own(doubt), own(narrow)}, []string{"1 own [T1]"}},
		{"without the test and a package hash", []saved{own(doubt), own(unstamped)}, []string{"1 own [T1]"}},
		{"replaced twice", []saved{own(doubt), own(timeout), own(killed(fpB, "T2"))}, []string{"1 own [T1]"}},
		{"another doubt", []saved{own(doubt), own(survived(fpB, "T2"))}, []string{"1 own [T1]"}},
		{"only the newest of each test", []saved{own(survived(fpB, "T1", "T2")), own(doubt), own(timeout)}, []string{"2 own [T1]", "1 own [T2]"}},
		{"same doubt again", []saved{own(doubt), own(doubt)}, nil},
		{"not replaced", []saved{own(doubt)}, nil},

		{"settled", []saved{own(doubt), own(clean)}, nil},
		{"settled by the test", []saved{own(doubt), own(killed(fpB, "T1"))}, nil},
		{"settled, then Timeout", []saved{own(doubt), own(clean), own(timeout)}, nil},
		{"settled by the test, then Timeout", []saved{own(doubt), own(killed(fpB, "T1")), own(timeout)}, nil},
		{"settled, then doubtful again, then Timeout", []saved{own(doubt), own(clean), own(doubt), own(timeout)}, []string{"3 own [T1]"}},
		{"one of two settled, then Timeout", []saved{own(survived(fpB, "T1", "T2")), own(killed(fpB, "T2")), own(timeout)}, []string{"1 own [T1]"}},

		{"settled, newer in the seed", []saved{own(doubt), own(clean), seed(clean)}, nil},
		{"Timeout, newer in the seed", []saved{own(doubt), own(timeout), seed(clean)}, []string{"1 own [T1]"}},
		{"in the seed, settled there, then Timeout", []saved{seed(doubt), seed(clean), own(timeout)}, nil},
		{"in the seed, settled in the store's own, then Timeout", []saved{seed(doubt), own(clean), own(timeout)}, nil},
		{"newer in the seed and settled there", []saved{own(doubt), seed(doubt), seed(clean), own(timeout)}, []string{"1 own [T1]"}},
		{"newer in the seed", []saved{own(doubt), seed(doubt), own(timeout)}, []string{"2 seed [T1]", "1 own [T1]"}},
		{"newer in the seed, which is held back", []saved{own(doubt), seed(doubt)}, []string{"2 seed [T1]"}},
		{"newer in the seed about another test, which is held back", []saved{own(doubt), seed(survived(fpB, "T2"))}, []string{"2 seed [T2]"}},
		{"newer in the seed and settled there, which is held back", []saved{own(doubt), seed(doubt), seed(clean)}, nil},
		{"older in the seed", []saved{seed(doubt), own(doubt), own(timeout)}, []string{"2 own [T1]"}},
	} {
		dirs := map[bool]string{false: t.TempDir(), true: t.TempDir()}
		for i, x := range tt.entries {
			putEntry(t, dirs[x.seed], i+1, fpB, false, x.e)
		}
		c := &testClock{testStart.Add(time.Hour)}
		s := c.open(dirs[false], dirs[true], "9")
		for _, step := range []string{"separate", "combined", "combined twice"} {
			if got := hiddenIn(s); !slices.Equal(got, tt.want) {
				t.Errorf("%s (%s): %q, want %q", tt.name, step, got, tt.want)
			}
			compactNow(t, c.open(dirs[false], "", "8"), fpB)
			compactNow(t, c.open(dirs[true], "", "7"), fpB)
		}
	}
}

// TestHeldBackDoubts checks that a doubt in the seed counts that is newer than the entry in the store's own
// directory that holds it back, because of a doubt of its own with the same package hash. A result with another
// hash that settles the latter does not settle the former.
func TestHeldBackDoubts(t *testing.T) {
	for _, test := range []string{"T1", "T2"} {
		dir, seed := t.TempDir(), t.TempDir()
		putEntry(t, dir, 1, fpB, true, survived(fpB, "T1"))
		putEntry(t, dir, 2, fpA, true, survived(fpA))
		putEntry(t, seed, 3, fpB, true, survived(fpB, test))
		s := (&testClock{testStart.Add(time.Hour)}).open(dir, seed, "9")
		if got := s.Current("p", fpA).Mutants["m"].Unchecked; !slices.Equal(got, []string{test}) {
			t.Errorf("%s: Current has doubts about %q", test, got)
		}
		entries := EntriesOf(s.Candidates("p", "cc"), "m")
		if len(entries) != 3 {
			t.Fatalf("%s: Candidates: %+v", test, entries)
		}
		if d := entries[0]; !d.Seed || d.Replaced || !slices.Equal(d.Unchecked, []string{test}) {
			t.Errorf("%s: the newest one is %+v", test, d)
		}
		if got := entries[1].Doubtful(entries); !slices.Equal(got, []string{test}) {
			t.Errorf("%s: the result with the other hash has doubts about %q", test, got)
		}
	}
}

// TestDoubtsComplete compares the doubts that Candidates returns with all entries that were saved, which are
// random: each doubt that no entry with its package hash settles is there, or one that is at least as hard to
// settle, and there are no others.
func TestDoubtsComplete(t *testing.T) {
	r := rand.New(rand.NewPCG(9, 10))
	open, newer := 0, 0
	for round := range 150 {
		dirs := map[bool]string{false: t.TempDir(), true: t.TempDir()}
		all := map[string][]CandidateEntry{}
		for i := range 2 + r.IntN(6) {
			fp, seed := []string{fpA, fpB}[r.IntN(2)], r.IntN(2) == 0
			e := []Entry{survived(fp, "T1"), survived(fp, "T2"), survived(fp, "T1", "T2"), survived(fp), killed(fp, "T1"), timedOut(fp)}[r.IntN(6)]
			putEntry(t, dirs[seed], i+1, fp, false, e)
			all[fp] = append(all[fp], CandidateEntry{Entry: e, At: testStart.Add(time.Duration(i+1) * time.Second).UnixNano(), Writer: fmt.Sprintf("%08x", i+1), Seed: seed})
		}
		settled := func(fp string, d CandidateEntry, test string) bool {
			return slices.ContainsFunc(all[fp], func(e CandidateEntry) bool { return e.Settles(d, test) })
		}
		c := &testClock{testStart.Add(time.Hour)}
		for _, step := range []string{"separate", "combined"} {
			for _, v := range c.open(dirs[false], dirs[true], "9").Candidates("p", "cc") {
				found := EntriesOf([]FPCandidate{v}, "m")
				for _, d := range all[v.FP] {
					for _, test := range d.Unchecked {
						if settled(v.FP, d, test) {
							continue
						}
						open++
						if !slices.ContainsFunc(found, func(f CandidateEntry) bool {
							return slices.Contains(f.Unchecked, test) && f.Compare(d) >= 0 && (d.Seed || !f.Seed)
						}) {
							t.Fatalf("round %d (%s): the doubt about %s in %+v is not in %+v", round, step, test, d, found)
						}
					}
				}
				for _, f := range v.Doubts["m"] {
					age := f.Compare(v.Mutants["m"])
					if age > 0 {
						newer++
					}
					if age == 0 || f.Replaced != (age < 0) || slices.ContainsFunc(f.Unchecked, func(test string) bool { return settled(v.FP, f, test) }) {
						t.Fatalf("round %d (%s): %+v is returned besides %+v", round, step, f, v.Mutants["m"])
					}
				}
			}
			for _, dir := range dirs {
				compactNow(t, c.open(dir, "", "8"), fpA)
				compactNow(t, c.open(dir, "", "7"), fpB)
			}
		}
	}
	if open < 100 || newer < 10 {
		t.Errorf("only %d open doubts, and %d that were held back", open, newer)
	}
}

// TestHiddenDoubtsCut checks that doubts go when the results of their time are removed, also those in a combined
// segment that is newer, and that this does not bring back one that was settled.
func TestHiddenDoubtsCut(t *testing.T) {
	for _, combined := range []bool{false, true} {
		dir := t.TempDir()
		for i, e := range []Entry{survived(fpB, "T1"), survived(fpB, "T2"), killed(fpB, "T1"), timedOut(fpB)} {
			putEntry(t, dir, i+1, fpB, false, e)
		}
		c := &testClock{testStart.Add(time.Hour)}
		s := c.open(dir, "", "9")
		if combined {
			compactNow(t, s, fpB)
		}
		for at, want := range [][]string{{"2 own [T2]"}, {"2 own [T2]"}, nil, nil} {
			p, err := readPackage(s.packageDir(dir, "p"))
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := p.cut(testStart.Add(time.Duration(at)*time.Second).UnixNano(), c.t); err != nil {
				t.Fatal(err)
			}
			if got := hiddenIn(s); !slices.Equal(got, want) {
				t.Errorf("combined %v, removed up to %d: %q, want %q", combined, at, got, want)
			}
		}
		// Combining what is left writes nothing about older ones.
		compactNow(t, s, fpB)
		for _, l := range readUsable(t, s) {
			for _, e := range l.seg.Doubts["m"] {
				if e.At <= testStart.Add(3*time.Second).UnixNano() {
					t.Errorf("combined %v: %+v is left", combined, e)
				}
			}
		}
	}
}

// readUsable returns the segments of the package p that s can read, the newest first.
func readUsable(t *testing.T, s *SegmentStore) []loadedSegment {
	t.Helper()
	var out []loadedSegment
	for _, f := range listed(t, s) {
		file, err := os.Open(f.path)
		if err != nil {
			t.Fatal(err)
		}
		if l, err := s.decode(file, f, "p", -1); err == nil {
			out = append(out, l)
		}
		file.Close()
	}
	return out
}

// TestDoubtsBounded checks that what a combined segment keeps about doubts does not grow with the number of
// entries that were replaced.
func TestDoubtsBounded(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 8))
	dir := t.TempDir()
	c := &testClock{testStart}
	s := c.open(dir, "", "9")
	for i := range 60 {
		e := []Entry{survived(fpB, "T1"), survived(fpB, "T2", "T1"), survived(fpB), killed(fpB, "T2"), timedOut(fpB)}[r.IntN(5)]
		putEntry(t, dir, i+1, fpB, false, e)
		if i%7 == 6 {
			compactNow(t, s, fpB)
			// A doubt and what settles it, for each of the two tests.
			if all := readUsable(t, s); len(all) != 1 || len(all[0].seg.Doubts["m"]) > 4 {
				t.Fatalf("after %d entries: %+v", i+1, all[0].seg.Doubts["m"])
			}
		}
	}
}
