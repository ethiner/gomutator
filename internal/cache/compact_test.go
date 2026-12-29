package cache

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// put writes seg, of the package p, to dir. The header follows from the time, the writer, and the other
// arguments.
func put(t *testing.T, dir string, at time.Time, writer, fp string, whole bool, seg segment) {
	t.Helper()
	seg.Format, seg.Env, seg.Pkg, seg.FP, seg.At, seg.Writer, seg.Whole = FormatVersion, testEnv, "p", fp, at.UnixNano(), writer, whole
	for key, e := range seg.Mutants {
		e.At = seg.At
		seg.Mutants[key] = e
	}
	s := OpenSegments(dir, "", testEnv)
	pkgDir := s.packageDir(dir, "p")
	if err := s.makeDir(pkgDir); err != nil {
		t.Fatal(err)
	}
	data, _, err := encode(&seg)
	if err == nil {
		err = createFile(filepath.Join(pkgDir, segmentName(fp, seg.At, writer, whole)), data, at, false)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// listed returns the segments of the package p that s finds, the newest first.
func listed(t *testing.T, s *SegmentStore) []segmentFile {
	t.Helper()
	files, _, err := s.list("p")
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// compactNow combines the segments of the package p with the hash fp in the directory of s, however few
// there are, and returns how many.
func compactNow(t *testing.T, s *SegmentStore, fp string) int {
	t.Helper()
	old := s.compactAt
	defer func() { s.compactAt = old }()
	s.compactAt = 1
	p, err := readPackage(s.packageDir(s.dir, "p"))
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range p.hashes {
		if h.fp == fp {
			n, _, err := s.compact(h, "p")
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
	}
	return 0
}

// segmentViews are what the lookups find for the package p.
type segmentViews struct {
	current, previous *Package
	candidates        []FPCandidate
}

func viewsOf(s *SegmentStore, fp string) segmentViews {
	return segmentViews{s.Current("p", fp), s.Previous("p", fp), s.Candidates("p", fp)}
}

// TestCompactViews checks with random segments that all lookups find exactly the same after segments were
// combined, including the time and the writer of each entry, the warnings, and the order of the package
// hashes. Except for the newest one of each hash, the segments have few different times, so that writers have
// to break ties, and those in the seed can be copies, or newer or older than those that are combined.
func TestCompactViews(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	combined, hidden := 0, 0
	for round := range 60 {
		dir, seed := t.TempDir(), t.TempDir()
		// Within the limits for stage 2, or combining would let it see more.
		whole := maxWhole
		for i := range 10 {
			fp := []string{fpA, fpA, fpB}[r.IntN(3)]
			if i < 2 {
				fp = []string{fpA, fpB}[i]
			}
			seg := segment{Mutants: map[string]storedEntry{}}
			if r.IntN(3) > 0 {
				seg.Warnings = []string{fmt.Sprint("warning ", i)}
			}
			for _, key := range []string{"a", "b", "c", "d"} {
				e := killed(fp, fmt.Sprint("T", i))
				if r.IntN(2) == 0 {
					e = survived(fp, []string{"T1", "T2"}[:r.IntN(3)]...)
				}
				e.Retried = []string{fmt.Sprint("p.T", i)}
				e.TestHashes = map[string]string{"T1": fmt.Sprint(i)}
				e.AllTests = r.IntN(2) == 0
				if key == "d" {
					e.ScopeHash = fp // not the same for both hashes
				}
				if r.IntN(3) > 0 {
					seg.Mutants[key] = storedEntry{Entry: e}
				}
			}
			at, writer := testStart.Add(time.Duration(r.IntN(4))*time.Second), fmt.Sprintf("%08x", r.Uint32())
			if i < 2 {
				at = testStart.Add(time.Duration(10+r.IntN(2)*4+i) * time.Second)
			}
			full := whole > 0 && r.IntN(3) == 0
			if full {
				whole--
			}
			where := r.IntN(6)
			if where != 0 {
				put(t, dir, at, writer, fp, full, seg)
			}
			if where <= 1 { // with 1, the seed has a copy
				put(t, seed, at, writer, fp, full, seg)
			}
		}
		c := &testClock{testStart.Add(100 * day)}
		hashes := []string{fpA, fpB, "cc"}
		var want []segmentViews
		for _, fp := range hashes {
			want = append(want, viewsOf(c.open(dir, seed, "1"), fp))
		}
		for _, v := range want[0].candidates {
			hidden += len(v.Doubts)
		}
		before := listTree(t, seed)
		for _, fp := range hashes[:2] {
			s := c.open(dir, "", "2")
			full := len(names(t, s, dir, ".full.seg"))
			fullOther := full
			for _, name := range names(t, s, dir, ".full.seg") {
				if strings.HasPrefix(name, fp) {
					fullOther--
				}
			}
			n := compactNow(t, s, fp)
			combined += n
			var left []string
			for _, name := range names(t, s, dir, ".seg") {
				if strings.HasPrefix(name, fp) {
					left = append(left, name)
				}
			}
			if len(left) != min(n, 1) || n > 0 && strings.HasSuffix(left[0], ".full.seg") != (full > fullOther) {
				t.Fatalf("round %d: %d segments, some of the whole package: %v, became %q", round, n, full > fullOther, left)
			}
			for i, fp := range hashes {
				if got := viewsOf(c.open(dir, seed, "1"), fp); !reflect.DeepEqual(got, want[i]) {
					t.Fatalf("round %d: the lookup of %s finds\n%+v\nwant\n%+v", round, fp, got, want[i])
				}
			}
		}
		if after := listTree(t, seed); !slices.Equal(before, after) {
			t.Fatalf("round %d: the seed changed from %q to %q", round, before, after)
		}
	}
	if combined < 200 || hidden < 20 {
		t.Errorf("only %d segments were combined, and %d mutants had doubts that were replaced", combined, hidden)
	}
}

// TestSaveCompacts checks when Save combines segments: once there are enough of them with the package hash in
// the store's own directory. Those in the seed neither count nor change.
func TestSaveCompacts(t *testing.T) {
	dir, seed := t.TempDir(), t.TempDir()
	c := &testClock{testStart}
	key := func(i int) Update {
		return Update{PkgPath: "p", Fingerprint: fpA, Whole: i == 1, Warnings: []string{fmt.Sprint(i)}, Entries: map[string]Entry{fmt.Sprint(i): killed(fpA, "T1")}}
	}
	for i := range 10 {
		c.add(time.Second)
		s := c.open(seed, "", "1")
		s.compactAt = 100
		mustSave(t, s, key(100+i))
	}
	before := listTree(t, seed)
	for i := 1; i <= 2*compactThreshold; i++ {
		c.add(time.Second)
		s := c.open(dir, seed, "2")
		mustSave(t, s, key(i))
		// 1, 2, 3, 4, 1, 2, 3, 4, 1, 2
		if got, want := names(t, s, dir, ".seg"), (i-1)%(compactThreshold-1)+1; len(got) != want {
			t.Errorf("after %d updates: segments %q, want %d", i, got, want)
		}
		if p := s.Current("p", fpA); len(p.Mutants) != 10+i || !slices.Equal(p.Warnings, []string{fmt.Sprint(i)}) {
			t.Errorf("after %d updates: %+v", i, p)
		}
	}
	if got := names(t, c.open(dir, "", "2"), dir, ".full.seg"); len(got) != 1 {
		t.Errorf("segments of the whole package: %q, want the combined one", got)
	}
	if got := names(t, c.open(dir, "", "2"), dir, ".tmp"); len(got) != 0 {
		t.Errorf("temporary files: %q", got)
	}
	if after := listTree(t, seed); !slices.Equal(before, after) {
		t.Errorf("the seed changed from %q to %q", before, after)
	}
	// Another hash has a count of its own.
	mustSave(t, c.open(dir, seed, "3"), one(fpB, killed(fpB, "T1")))
	if got := names(t, c.open(dir, "", "2"), dir, ".seg"); len(got) != 3 {
		t.Errorf("with another hash: %q", got)
	}
}

// TestCompactLeaves checks that segments stay as they are if they cannot be combined: if the result would be
// too large to be read, if too few of them can be read, and if one entry cannot stand for all.
func TestCompactLeaves(t *testing.T) {
	c := &testClock{testStart}
	changed := survived(fpA, "T1")
	changed.ScopeHash = "changed"
	for name, tt := range map[string]struct {
		last    Entry
		prepare func(t *testing.T, s *SegmentStore)
	}{
		"control": {last: killed(fpA, "T1")},
		"too large": {last: killed(fpA, "T1"), prepare: func(t *testing.T, s *SegmentStore) {
			var largest int64
			for _, f := range listed(t, s) {
				file, err := os.Open(f.path)
				if err != nil {
					t.Fatal(err)
				}
				l, err := s.decode(file, f, "p", -1)
				file.Close()
				if err != nil {
					t.Fatal(err)
				}
				largest = max(largest, l.size)
			}
			s.maxFileBytes = largest
		}},
		"unreadable": {last: killed(fpA, "T1"), prepare: func(t *testing.T, s *SegmentStore) {
			if err := os.WriteFile(listed(t, s)[1].path, []byte("broken"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		"two scopes": {last: changed},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for i := range compactThreshold {
				e := killed(fpA, "T1")
				if i == compactThreshold-1 {
					e = tt.last
				}
				c.add(time.Second)
				s := c.open(dir, "", "1")
				s.compactAt = 100
				mustSave(t, s, Update{PkgPath: "p", Fingerprint: fpA, Entries: map[string]Entry{"m": e, fmt.Sprint(i): killed(fpA, "T1")}})
			}
			s := c.open(dir, "", "2")
			if tt.prepare != nil {
				tt.prepare(t, s)
			}
			before := listTree(t, dir)
			s.tidy(s.packageDir(dir, "p"), "p", fpA)
			if same := slices.Equal(before, listTree(t, dir)); same == (name == "control") {
				t.Errorf("the directory is the same: %v", same)
			}
		})
	}
}

// TestCompactDoubts checks that Save takes over the same doubts, whether or not the segments that have them
// were combined with others since, also if a newer entry replaced them. That entry may come from a run that
// did not use the test.
func TestCompactDoubts(t *testing.T) {
	c := &testClock{testStart}
	for _, tt := range []struct {
		name         string
		seen, unseen []Entry
		quiet, want  []string
	}{
		{name: "unseen", unseen: []Entry{survived(fpA, "T1")}, want: []string{"T1"}},
		{name: "replaced", unseen: []Entry{survived(fpA, "T1"), killed(fpA, "T9")}, want: []string{"T1"}},
		{name: "several", unseen: []Entry{survived(fpA, "T2"), killed(fpA, "T9"), survived(fpA, "T1"), survived(fpA)}, want: []string{"T1", "T2"}},
		{name: "confirmed", unseen: []Entry{survived(fpA, "T1"), survived(fpA, "T2"), killed(fpA, "T9")}, quiet: []string{"T1"}, want: []string{"T2"}},
		{name: "seen", seen: []Entry{survived(fpA, "T1"), survived(fpA, "T2")}},
	} {
		for _, compact := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/combined %v", tt.name, compact), func(t *testing.T) {
				dir := t.TempDir()
				for _, e := range tt.seen {
					put(t, dir, c.t, "11111111", fpA, false, segment{Mutants: map[string]storedEntry{"m": {Entry: e}}})
					c.add(time.Second)
				}
				s := c.open(dir, "", "2")
				s.Current("p", fpA)
				for _, e := range tt.unseen {
					put(t, dir, c.t, "11111111", fpA, false, segment{Mutants: map[string]storedEntry{"m": {Entry: e}}})
					c.add(time.Second)
				}
				// The store itself combines the segments, and later another one combines the result with what
				// is new. The second time, the caller still has not seen the doubts.
				by := s
				want := survived(fpA, tt.want...)
				for _, step := range []string{"first save", "second save"} {
					if compact {
						compactNow(t, by, fpA)
						compactNow(t, by, fpA) // what was combined is combined again
					}
					u := one(fpA, survived(fpA))
					u.QuietTests = map[string][]string{"m": tt.quiet}
					mustSave(t, s, u)
					expectEntries(t, step, c.open(dir, "", "3").Current("p", fpA), map[string]Entry{"m": want})
					if by = c.open(dir, "", "4"); tt.unseen == nil {
						by = s // another store would make it forget what it has seen, which only costs time
					}
				}
			})
		}
	}
}

// TestPruneWhileSaving lets stores save and read while another one prunes all the time, which combines
// segments and removes empty directories. Nothing may fail or be lost.
func TestPruneWhileSaving(t *testing.T) {
	const writers, updates = 4, 8
	dir := t.TempDir()
	stop := make(chan struct{})
	var saving, pruning sync.WaitGroup
	pruning.Go(func() {
		s := OpenSegments(dir, "", "")
		s.compactAt = 2
		for {
			select {
			case <-stop:
				return
			default:
			}
			// It may have to give up on a file that is in use, but it must not remove a result.
			if st, _ := s.Prune(); st.Expired+st.Evicted+st.Temporary > 0 {
				t.Errorf("Prune removed something: %+v", st)
			}
			// An empty directory gets in the way of the writers when it is removed.
			os.MkdirAll(s.packageDir(dir, fmt.Sprint("own", 0)), 0o755)
		}
	})
	for w := range writers {
		saving.Go(func() {
			for i := range updates {
				s := OpenSegments(dir, "", testEnv)
				key := stressKey(w, i)
				for _, pkg := range []string{"p", fmt.Sprint("own", w), fmt.Sprint("new", w, "-", i)} {
					s.Current(pkg, fpA)
					if err := s.Save(Update{PkgPath: pkg, Fingerprint: fpA, Whole: i%2 == 0, Entries: map[string]Entry{key: killed(fpA, key)}}); err != nil {
						t.Errorf("%s: %v", key, err)
					}
				}
				p := s.Current("p", fpA)
				for j := range i + 1 {
					if k := stressKey(w, j); p == nil || p.Mutants[k].KilledBy != k {
						t.Errorf("%s: update %s is not there", key, k)
					}
				}
			}
		})
	}
	saving.Wait()
	close(stop)
	pruning.Wait()
	s := OpenSegments(dir, "", testEnv)
	for w := range writers {
		if got := s.Current(fmt.Sprint("own", w), fpA); got == nil || len(got.Mutants) != updates {
			t.Errorf("writer %d: its own package has %+v", w, got)
		}
		for i := range updates {
			key := stressKey(w, i)
			if p := s.Current(fmt.Sprint("new", w, "-", i), fpA); p == nil || p.Mutants[key].KilledBy != key {
				t.Errorf("update %s was lost", key)
			}
		}
	}
	if got := s.Current("p", fpA); len(got.Mutants) != writers*updates {
		t.Errorf("%d entries, want %d", len(got.Mutants), writers*updates)
	}
}
