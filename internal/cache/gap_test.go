package cache

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// TestStage2Gap checks that a stage 2 lookup, which does not read all segments, never returns an old Survived
// without the doubt about it, whichever limit it is that leaves the segment with the doubt out. It also checks
// that Save finds this doubt, once: after a run has settled it, it does not come back.
func TestStage2Gap(t *testing.T) {
	const newest = 40
	type dirs struct{ own, seed string }
	other := func(t *testing.T, dir string, at int, whole bool) {
		t.Helper()
		fp := hash(at)
		put(t, dir, testStart.Add(time.Duration(at)*time.Second), fmt.Sprintf("%08x", at), fp, whole, segment{Mutants: map[string]storedEntry{fmt.Sprint("other", at): {Entry: killed(fp, "T2")}}})
	}
	for _, tt := range []struct {
		name     string
		fp       string // of the run
		maxBytes int64
		setup    func(t *testing.T, d dirs)
		want     []int // times of the segments with others that are returned
	}{
		{name: "too many small ones", fp: "cc", setup: func(t *testing.T, d dirs) {
			putEntry(t, d.own, 1, fpA, true, survived(fpA))
			putEntry(t, d.own, 2, fpB, false, survived(fpB, "T1"))
			for i := range maxPart {
				other(t, d.own, newest-i, false)
			}
		}, want: []int{29, 30, 31, 32, 33, 34, 35, 36, 37, 38, 39, 40}},
		{name: "too many whole packages, back to the old hash", fp: fpA, setup: func(t *testing.T, d dirs) {
			putEntry(t, d.own, 1, fpA, true, survived(fpA))
			putEntry(t, d.own, 2, fpB, true, survived(fpB, "T1"))
			for i := range maxWhole {
				other(t, d.own, newest-i, true)
			}
		}, want: []int{37, 38, 39, 40}},
		{name: "newer in the seed", fp: "cc", setup: func(t *testing.T, d dirs) {
			putEntry(t, d.own, 1, fpB, false, survived(fpB, "T1"))
			for i := range maxPart {
				other(t, d.own, 10+i, false)
			}
			putEntry(t, d.seed, newest-1, fpA, true, survived(fpA))
			other(t, d.seed, newest, false)
		}}, // nothing, because all others are older than what is left out of the seed
		{name: "in the seed, newer than one that is settled", fp: "cc", setup: func(t *testing.T, d dirs) {
			putEntry(t, d.own, 1, fpB, true, survived(fpB, "T1"))
			putEntry(t, d.own, 2, fpA, true, survived(fpA))
			putEntry(t, d.seed, 3, fpB, true, survived(fpB, "T1"))
			for i := range maxPart {
				other(t, d.own, newest-i, false)
			}
			other(t, d.own, 4, false) // one too many
		}, want: []int{29, 30, 31, 32, 33, 34, 35, 36, 37, 38, 39, 40}},
		{name: "too large", fp: "cc", maxBytes: 2000, setup: func(t *testing.T, d dirs) {
			putEntry(t, d.own, 1, fpA, true, survived(fpA))
			seg := segment{Mutants: map[string]storedEntry{"m": {Entry: survived(fpB, "T1")}}}
			for i := range 50 {
				seg.Mutants[fmt.Sprint("more", i)] = storedEntry{Entry: killed(fpB, "T2")}
			}
			put(t, d.own, testStart.Add(2*time.Second), "00000002", fpB, false, seg)
			other(t, d.own, newest-1, true) // the newest one of a whole package does not count
			other(t, d.own, newest, false)
		}, want: []int{39, 40}},
		{name: "combined with a newer one", fp: "cc", setup: func(t *testing.T, d dirs) {
			putEntry(t, d.own, 1, fpA, true, survived(fpA))
			putEntry(t, d.own, 2, fpB, false, survived(fpB, "T1"))
			for i := range maxPart {
				other(t, d.own, 10+i, false)
			}
			put(t, d.own, testStart.Add(newest*time.Second), "00000040", fpB, false, segment{Mutants: map[string]storedEntry{"other40": {Entry: killed(fpB, "T2")}}})
			if n := compactNow(t, (&testClock{testStart}).open(d.own, "", "7"), fpB); n != 2 {
				t.Fatalf("%d segments were combined, want 2", n)
			}
		}, want: []int{11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 40}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := dirs{t.TempDir(), t.TempDir()}
			tt.setup(t, d)
			c := &testClock{testStart.Add(time.Hour)}
			look := func(fp string) (*SegmentStore, []CandidateEntry) {
				c.add(time.Second)
				s := c.open(d.own, d.seed, "9")
				if tt.maxBytes > 0 {
					s.maxBytes = tt.maxBytes
				}
				views := s.Candidates("p", fp)
				if fp == tt.fp {
					var others []int
					for i := range newest + 1 {
						if len(EntriesOf(views, fmt.Sprint("other", i))) > 0 {
							others = append(others, i)
						}
					}
					if !slices.Equal(others, tt.want) {
						t.Errorf("found the segments of %d, want %d", others, tt.want)
					}
				}
				return s, EntriesOf(views, "m")
			}
			save := func(step string, s *SegmentStore, fp string, quiet, want []string) {
				t.Helper()
				u := one(fp, survived(fp))
				u.QuietTests = map[string][]string{"m": quiet}
				mustSave(t, s, u)
				if got := listed(t, s)[0]; got.fp != fp {
					t.Fatalf("%s: the newest segment has the hash %s", step, got.fp)
				}
				if got := readUsable(t, s)[0].seg.Mutants["m"].Unchecked; !slices.Equal(got, want) {
					t.Errorf("%s: saved with doubts about %q, want %q", step, got, want)
				}
			}
			s, entries := look(tt.fp)
			if len(entries) > 0 {
				t.Errorf("found %+v", entries)
			}
			save("run that did not hear about the doubt", s, tt.fp, nil, []string{"T1"})
			s, entries = look("dd")
			if len(entries) != 1 || !slices.Equal(entries[0].Unchecked, []string{"T1"}) {
				t.Errorf("the next run finds %+v", entries)
			}
			save("run that settles it", s, "dd", []string{"T1"}, nil)
			s, _ = look("ee")
			save("run after that", s, "ee", nil, nil)
			// Another process saves a doubt while this one is running. It does not matter that there is a gap.
			s, _ = look("ff")
			c.save(t, d.own, "8", one("dd", survived("dd", "T2")))
			save("run with another one at the same time", s, "ff", nil, []string{"T2"})
		})
	}
}

// TestCurrentDoubts checks which doubts of other package hashes Current adds to a Survived with the hash fpA, and
// that it leaves out the Survived if it cannot read all that may have one. The mutant n, which nobody doubts, is
// always the same, and so is what a run finds after segments were combined.
func TestCurrentDoubts(t *testing.T) {
	type saved struct {
		seed bool
		fp   string
		e    Entry
	}
	changed, rewritten := survived(fpB, "T1"), survived("dd")
	changed.ScopeHash = "changed"
	rewritten.TestHashes = map[string]string{"T1": "new"}
	clean := saved{false, fpA, survived(fpA)}
	doubt := saved{false, fpB, survived(fpB, "T1")}
	inSeed := func(s saved) saved { s.seed = true; return s }
	const gone = "gone"
	for _, tt := range []struct {
		name     string
		entries  []saved // the oldest first
		maxBytes int64
		want     []string // doubts, or gone if there is no entry
	}{
		{name: "none", entries: []saved{clean}},
		{name: "newer", entries: []saved{clean, doubt}, want: []string{"T1"}},
		{name: "older", entries: []saved{doubt, clean}},
		{name: "newer and replaced", entries: []saved{clean, doubt, {false, fpB, timedOut(fpB)}}, want: []string{"T1"}},
		{name: "about a test not used", entries: []saved{clean, {false, fpB, survived(fpB, "T3")}}},
		{name: "about other code", entries: []saved{clean, {false, fpB, changed}}},
		{name: "settled with the same hash", entries: []saved{clean, doubt, {false, fpB, survived(fpB)}}},
		{name: "settled with a third hash", entries: []saved{clean, doubt, {false, "dd", survived("dd")}}},
		{name: "settled for another version of the test", entries: []saved{clean, doubt, {false, "dd", rewritten}}, want: []string{"T1"}},
		{name: "settled with the same hash for another version of the test", entries: []saved{clean, doubt, {false, fpB, rewritten}}, want: []string{"T1"}},
		{name: "settled with the same hash for another version of the test, and with a third one for this one", entries: []saved{clean, doubt, {false, fpB, rewritten}, {false, "dd", survived("dd")}}},
		{name: "settled by the current hash", entries: []saved{clean, doubt, clean}},
		{name: "in the seed", entries: []saved{clean, inSeed(doubt)}, want: []string{"T1"}},
		{name: "older, with the result in the seed", entries: []saved{doubt, inSeed(clean)}, want: []string{"T1"}},
		{name: "settled only in the seed", entries: []saved{doubt, inSeed(clean), inSeed(saved{false, "dd", survived("dd")})}, want: []string{"T1"}},
		{name: "older and settled, with the result in the seed", entries: []saved{doubt, {false, "dd", survived("dd")}, inSeed(clean)}},
		{name: "newer in the seed, after one that is settled", entries: []saved{doubt, clean, inSeed(doubt)}, want: []string{"T1"}},
		{name: "both in the seed", entries: []saved{inSeed(doubt), inSeed(clean)}},
		{name: "replaced with the current hash, with the result in the seed", entries: []saved{{false, fpA, survived(fpA, "T1")}, {false, fpA, timedOut(fpA)}, inSeed(clean)}, want: []string{"T1"}},
		{name: "newer, not read", entries: []saved{clean, doubt}, maxBytes: 10, want: []string{gone}},
		{name: "older, with the result in the seed, not read", entries: []saved{doubt, inSeed(clean)}, maxBytes: 10, want: []string{gone}},
		{name: "older, not needed", entries: []saved{doubt, clean}, maxBytes: 10},
	} {
		dirs := map[bool]string{false: t.TempDir(), true: t.TempDir()}
		for i, x := range tt.entries {
			seg := segment{Mutants: map[string]storedEntry{"m": {Entry: x.e}, "n": {Entry: killed(x.fp, "T2")}}}
			put(t, dirs[x.seed], testStart.Add(time.Duration(i+1)*time.Second), fmt.Sprintf("%08x", i), x.fp, true, seg)
		}
		c := &testClock{testStart.Add(time.Hour)}
		for _, step := range []string{"separate", "combined"} {
			s := c.open(dirs[false], dirs[true], "9")
			if tt.maxBytes > 0 {
				s.maxBytes = tt.maxBytes
			}
			p := s.Current("p", fpA)
			got := []string{gone}
			if e, ok := p.Mutants["m"]; ok {
				got = e.Unchecked
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("%s (%s): doubts about %q, want %q", tt.name, step, got, tt.want)
			}
			if e := p.Mutants["n"]; e.Status != "Killed" || e.Fingerprint != fpA {
				t.Errorf("%s (%s): the other mutant: %+v", tt.name, step, e)
			}
			for _, fp := range []string{fpA, fpB, "dd"} {
				compactNow(t, c.open(dirs[false], "", "8"), fp)
				compactNow(t, c.open(dirs[true], "", "7"), fp)
			}
		}
	}
}

// TestCurrentReads checks that Current only reads segments with other package hashes if they can have a doubt
// that matters, so that a run without any change stays fast.
func TestCurrentReads(t *testing.T) {
	dir, seed := t.TempDir(), t.TempDir()
	at := 0
	add := func(dir, fp string, e Entry) {
		at++
		putEntry(t, dir, at, fp, true, e)
	}
	s := (&testClock{testStart.Add(time.Hour)}).open(dir, seed, "9")
	expect := func(step string, want ...string) {
		t.Helper()
		var got []string
		s.load("p", func(files []segmentFile, read readFunc) []loadedSegment {
			got = nil
			out, _ := chooseStage1(files, fpA, s.maxBytes, func(f segmentFile, limit int64) (loadedSegment, error) {
				got = append(got, f.fp)
				return read(f, limit)
			})
			return out
		})
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: read %q, want %q", step, got, want)
		}
	}
	add(dir, fpB, survived(fpB, "T1"))
	add(seed, "cc", survived("cc", "T1"))
	add(dir, fpA, survived(fpA))
	expect("the last run", fpA)
	add(dir, "dd", survived("dd"))
	expect("a newer one", fpA, "dd")
	add(dir, fpA, killed(fpA, "T1"))
	add(dir, "dd", survived("dd"))
	expect("Killed", fpA, fpA)
	add(seed, fpA, survived(fpA))
	expect("Survived in the seed", fpA, fpA, fpA, fpB, "dd", "dd")
}

// TestStage2GapSeed checks that a stage 2 lookup does not return an entry without a newer one of the seed that speaks
// against it. If it leaves out a segment of the store's own directory, it leaves out all of the seed.
func TestStage2GapSeed(t *testing.T) {
	for _, tt := range []struct {
		name      string
		own, seed Entry
	}{
		{"a doubt about Survived", survived(fpA), survived(fpB, "T1")},
		{"Killed against Survived", survived(fpA), killed(fpB, "T1")},
		{"Survived against Killed", killed(fpA, "T1"), survived(fpB)},
	} {
		for _, skipped := range []bool{false, true} {
			dir, seed := t.TempDir(), t.TempDir()
			for i := range maxPart - 2 {
				fp := hash(10 + i)
				putEntry(t, dir, 10+i, fp, false, Entry{Fingerprint: fp, ScopeHash: "other code", Status: "NoCoverage"})
			}
			if skipped {
				putEntry(t, dir, 5, hash(5), false, killed(hash(5), "T2"))
			}
			putEntry(t, dir, 30, fpA, false, tt.own)
			putEntry(t, seed, 40, fpB, false, tt.seed)
			c := &testClock{testStart.Add(time.Hour)}
			s := c.open(dir, seed, "9")
			var got []string
			for _, e := range EntriesOf(s.Candidates("p", "cc"), "m") {
				if e.ScopeHash == "s" {
					got = append(got, e.Fingerprint)
				}
			}
			want := []string{fpB, fpA}
			if skipped {
				want = nil
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s, with a segment that is not read: %v: found %q, want %q", tt.name, skipped, got, want)
			}
			// The caller has not heard about the doubt, so it must not get lost.
			mustSave(t, s, one("cc", survived("cc")))
			var doubts []string
			if skipped {
				doubts = tt.seed.Unchecked
			}
			if got := readUsable(t, s)[0].seg.Mutants["m"].Unchecked; !slices.Equal(got, doubts) {
				t.Errorf("%s, with a segment that is not read: %v: saved with doubts about %q, want %q", tt.name, skipped, got, doubts)
			}
		}
	}
}
