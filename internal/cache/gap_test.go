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
		}, want: []int{11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21}},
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
