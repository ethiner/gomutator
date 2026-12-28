package cache

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// These tests check that removing results never makes an older entry count again that a newer one, which is
// gone, spoke against. What decides about that in internal/runner (chooseEntry) can only see what Candidates
// returns, so whatever is left there has to be newer than all that is gone.

// guardCase is a package with an old, clean Survived for the mutant m with the hash fpA, a newer entry with
// the hash fpB that keeps it from being used, and later signs that fpA is in use.
type guardCase struct {
	guard string // "unchecked" or "killed"
	boost string // "use" (a mark of Reused), "part" (a later update of another mutant), or "combined" (both are one segment)
	seed  bool   // the seed has a copy of the old segment
}

func (g guardCase) String() string { return fmt.Sprintf("%s/%s/seed %v", g.guard, g.boost, g.seed) }

func guardCases() (out []guardCase) {
	for _, guard := range []string{"unchecked", "killed"} {
		for _, boost := range []string{"use", "part", "combined"} {
			for _, seed := range []bool{false, true} {
				out = append(out, guardCase{guard, boost, seed})
			}
		}
	}
	return out
}

// guardDays are the days after testStart on which setup saves the old entry, the one that speaks against it,
// and what makes fpA look newer.
var guardDays = [3]time.Duration{1 * day, 2 * day, 26 * day}

func (g guardCase) setup(t *testing.T, dir, seed string) {
	t.Helper()
	seg := func(key string, e Entry) segment {
		return segment{Mutants: map[string]storedEntry{key: {Entry: e}}}
	}
	at := func(i int) time.Time { return testStart.Add(guardDays[i]) }
	put(t, dir, at(0), "11111111", fpA, true, seg("m", survived(fpA)))
	if g.seed {
		put(t, seed, at(0), "11111111", fpA, true, seg("m", survived(fpA)))
	}
	guard := survived(fpB, "T1")
	if g.guard == "killed" {
		guard = killed(fpB, "T1")
	}
	put(t, dir, at(1), "22222222", fpB, true, seg("m", guard))
	c := &testClock{at(2)}
	s := c.open(dir, seed, "3")
	if g.boost == "use" {
		s.Reused("p", fpA)
		return
	}
	put(t, dir, at(2), "33333333", fpA, false, seg("other", killed(fpA, "T2")))
	if g.boost == "combined" {
		if n := compactNow(t, s, fpA); n != 2 {
			t.Fatalf("%d segments were combined, want 2", n)
		}
	}
}

// expectGuarded checks that a run with another package hash that finds the old entry of m also finds the one
// that speaks against it. It returns whether it finds each of them.
func expectGuarded(t *testing.T, step string, s *SegmentStore) (old, guard bool) {
	t.Helper()
	for _, c := range s.Candidates("p", "cc") {
		if _, ok := c.Mutants["m"]; ok {
			old = old || c.FP == fpA
			guard = guard || c.FP == fpB
		}
	}
	if old && !guard {
		t.Errorf("%s: the old Survived counts again: %+v", step, s.Candidates("p", "cc"))
	}
	return old, guard
}

// TestTidyGuards checks the limit for the number of package hashes, also if fpA is the one that was just
// saved.
func TestTidyGuards(t *testing.T) {
	for _, g := range guardCases() {
		t.Run(g.String(), func(t *testing.T) {
			dir, seed := t.TempDir(), t.TempDir()
			g.setup(t, dir, seed)
			c := &testClock{testStart.Add(27 * day)}
			if old, guard := expectGuarded(t, "at first", c.open(dir, seed, "4")); !old || !guard {
				t.Fatalf("at first: old entry %v, newer entry %v", old, guard)
			}
			for i := range maxHashes + 1 {
				c.add(time.Minute)
				s := c.open(dir, seed, "4")
				mustSave(t, s, Update{PkgPath: "p", Fingerprint: hash(i), Entries: map[string]Entry{"x": killed(hash(i), "T1")}})
				expectGuarded(t, fmt.Sprintf("after %d more hashes", i+1), s)
				if i == maxHashes-3 {
					c.add(time.Minute)
					mustSave(t, c.open(dir, seed, "5"), Update{PkgPath: "p", Fingerprint: fpA, Entries: map[string]Entry{"y": killed(fpA, "T1")}})
				}
			}
			s := c.open(dir, seed, "4")
			if got := hashesOf(s, dir, "p"); len(got) != maxHashes || slices.Contains(got, fpB) {
				t.Errorf("%d package hashes, with the oldest one: %v", len(got), slices.Contains(got, fpB))
			}
			if p := s.Current("p", fpA); p == nil || p.Mutants["y"].Status == "" || p.Mutants["m"].Status != "" {
				t.Errorf("the hash that was saved again: %+v", p)
			}
		})
	}
}

// TestGCGuards checks the other two limits: each age, and each size.
func TestGCGuards(t *testing.T) {
	for _, g := range guardCases() {
		t.Run(g.String(), func(t *testing.T) {
			// In the end, everything is too old.
			dir, seed := t.TempDir(), t.TempDir()
			g.setup(t, dir, seed)
			c := &testClock{testStart.Add(27 * day)}
			for range 40 {
				c.add(day)
				s := c.open(dir, seed, "4")
				if _, err := s.Prune(); err != nil {
					t.Fatal(err)
				}
				old, _ := expectGuarded(t, "limit for the age, "+c.t.Format(time.DateOnly), s)
				if used := c.t.Before(testStart.Add(guardDays[2] + 30*day)); used && !old && g.boost != "combined" {
					t.Errorf("%s: the results of a hash that is in use are gone", c.t.Format(time.DateOnly))
				}
			}
			if got := hashesOf(c.open(dir, seed, "4"), dir, "p"); len(got) != 0 {
				t.Errorf("left at the end: %q", got)
			}

			dir, seed = t.TempDir(), t.TempDir()
			g.setup(t, dir, seed)
			s := c.open(dir, seed, "4")
			st, err := s.Stats()
			if err != nil || st.Bytes == 0 {
				t.Fatalf("Stats: %+v, %v", st, err)
			}
			for size := st.Bytes; size > 0; size -= min(size, 50) {
				s := c.open(dir, seed, "4")
				s.limits = Limits{MaxBytes: size}
				if _, err := s.Prune(); err != nil {
					t.Fatal(err)
				}
				expectGuarded(t, fmt.Sprintf("limit of %d bytes", size), s)
				if st, err := s.Stats(); err != nil || st.Bytes > size {
					t.Errorf("limit of %d bytes: %+v, %v", size, st, err)
				}
			}
		})
	}
}

// TestGCKeepsNewest checks with random packages, limits, and segments that were combined, that every entry
// that is left is newer than every one that is gone.
func TestGCKeepsNewest(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6))
	type id struct {
		fp, key string
		at      int64
	}
	removed := 0
	for round := range 20 {
		dir := t.TempDir()
		c := &testClock{testStart}
		for i := range 12 {
			c.add(time.Duration(r.IntN(48)) * time.Hour)
			fp := hash(r.IntN(4))
			put(t, dir, c.t.Add(time.Duration(i)), "11111111", fp, r.IntN(3) == 0, segment{Mutants: map[string]storedEntry{fmt.Sprint(i): {Entry: killed(fp, "T1")}}})
			if r.IntN(4) == 0 {
				c.open(dir, "", "2").Reused("p", hash(r.IntN(4)))
			}
			if r.IntN(6) == 0 {
				compactNow(t, c.open(dir, "", "2"), fp)
			}
		}
		entries := func() map[id]bool {
			out := map[id]bool{}
			for i := range 4 {
				p, _, _, _ := c.open(dir, "", "3").load("p", func(files []segmentFile, read readFunc) []loadedSegment { return chooseFP(files, hash(i), read) })
				for key, e := range mergeEntries(p) {
					out[id{hash(i), key, e.At}] = true
				}
			}
			return out
		}
		before := entries()
		s := c.open(dir, "", "4")
		size, err := s.Stats()
		if err != nil {
			t.Fatal(err)
		}
		s.limits = Limits{TTL: time.Duration(1+r.IntN(20)) * day, MaxBytes: 1 + r.Int64N(size.Bytes+200)}
		if _, err := s.Prune(); err != nil {
			t.Fatal(err)
		}
		after := entries()
		var newestGone int64
		for e := range before {
			if !after[e] {
				removed++
				newestGone = max(newestGone, e.at)
			}
		}
		for e := range after {
			if e.at <= newestGone {
				t.Fatalf("round %d (%+v): %+v is left, but an entry of %d is gone", round, s.limits, e, newestGone)
			}
		}
	}
	if removed < 40 {
		t.Errorf("only %d entries were removed", removed)
	}
}

// TestGCAfterCompact checks that a process that combines segments while another one removes them does not
// bring anything back.
func TestGCAfterCompact(t *testing.T) {
	dir := t.TempDir()
	guardCase{guard: "unchecked", boost: "part"}.setup(t, dir, "")
	c := &testClock{testStart.Add(27 * day)}
	s := c.open(dir, "", "4")
	pkgDir := s.packageDir(dir, "p")
	saved := map[string][]byte{}
	for _, name := range names(t, s, dir, ".seg") {
		b, err := os.ReadFile(filepath.Join(pkgDir, name))
		if err != nil {
			t.Fatal(err)
		}
		saved[name] = b
	}
	s.limits = Limits{MaxBytes: 1}
	for range 2 { // the second time, there is nothing left, but it is too early to forget what was removed
		if _, err := s.Prune(); err != nil {
			t.Fatal(err)
		}
	}
	// The other process has read the segments with the hash fpA before, and writes the new one now.
	for name, b := range saved {
		if f, _ := parseSegmentName(name); f.fp == fpA {
			if err := os.WriteFile(filepath.Join(pkgDir, name), b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	compactNow(t, c.open(dir, "", "5"), fpA)
	expectGuarded(t, "combined too late", c.open(dir, "", "6"))
}

// TestCompactAfterCut checks that combining segments leaves out the entries that do not count any more.
func TestCompactAfterCut(t *testing.T) {
	dir := t.TempDir()
	guardCase{guard: "unchecked", boost: "combined"}.setup(t, dir, "")
	c := &testClock{testStart.Add(27 * day)}
	s := c.open(dir, "", "4")
	p, err := readPackage(s.packageDir(dir, "p"))
	if err != nil {
		t.Fatal(err)
	}
	if _, gone, err := p.cut(testStart.Add(guardDays[1]).UnixNano(), c.t); err != nil || gone != 1 {
		t.Fatalf("%d package hashes are gone, %v; want only that of the newer entry", gone, err)
	}
	compactNow(t, s, fpA)
	files := listed(t, s)
	if len(files) != 1 {
		t.Fatalf("segments: %+v", files)
	}
	f, err := os.Open(files[0].path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	l, err := s.decode(f, files[0], "p", -1)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := l.seg.Mutants["m"]; ok || len(l.seg.Mutants) != 1 {
		t.Errorf("the combined segment has %+v", l.seg.Mutants)
	}
}

// TestSaveAfterCut checks that new results count even if the clock was set back since others were removed.
func TestSaveAfterCut(t *testing.T) {
	dir := t.TempDir()
	c := &testClock{testStart}
	c.save(t, dir, "1", one(fpA, killed(fpA, "T1")))
	s := c.open(dir, "", "2")
	s.limits = Limits{MaxBytes: 1}
	if st, err := s.Prune(); err != nil || st.Evicted != 1 {
		t.Fatalf("Prune: %+v, %v", st, err)
	}
	c.add(-day)
	c.save(t, dir, "3", one(fpB, killed(fpB, "T2")))
	expectEntries(t, "saved with an earlier time", s.Current("p", fpB), map[string]Entry{"m": killed(fpB, "T2")})
}

// TestSeedCut checks that what was removed from the seed limits the store's own results too, because the entry
// that spoke against them may have been there.
func TestSeedCut(t *testing.T) {
	dir, seed := t.TempDir(), t.TempDir()
	put(t, dir, testStart, "11111111", fpA, true, segment{Mutants: map[string]storedEntry{"m": {Entry: survived(fpA)}}})
	put(t, seed, testStart.Add(day), "22222222", fpB, true, segment{Mutants: map[string]storedEntry{"m": {Entry: survived(fpB, "T1")}}})
	put(t, seed, testStart.Add(2*day), "22222222", "dd", true, segment{Mutants: map[string]storedEntry{"other": {Entry: killed("dd", "T1")}}})
	c := &testClock{testStart.Add(3 * day)}
	if old, guard := expectGuarded(t, "at first", c.open(dir, seed, "4")); !old || !guard {
		t.Fatalf("at first: old entry %v, newer entry %v", old, guard)
	}
	writer := c.open(seed, "", "5")
	p, err := readPackage(writer.packageDir(seed, "p"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.cut(testStart.Add(day).UnixNano(), c.t); err != nil {
		t.Fatal(err)
	}
	s := c.open(dir, seed, "4")
	expectGuarded(t, "after the seed has removed the newer entry", s)
	if got := s.Candidates("p", "cc"); len(got) != 1 || got[0].FP != "dd" {
		t.Errorf("left: %+v", got)
	}
}
