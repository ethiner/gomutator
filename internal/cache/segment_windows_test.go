package cache

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// lock opens the file or directory at path like a program that lets nobody else use it.
func lock(t *testing.T, path string) (unlock func()) {
	t.Helper()
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := syscall.CreateFile(name, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	return func() { syscall.CloseHandle(h) }
}

// TestSegmentLockedRename checks that renaming waits for another program that has the file open, but not
// forever.
func TestSegmentLockedRename(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "a.tmp"), filepath.Join(dir, "a.seg")
	if err := os.WriteFile(from, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	rename := func() error { return os.Rename(from, to) }
	unlock := lock(t, from)
	if err := retryTransient(20*time.Millisecond, rename); !errors.Is(err, errSharingViolation) {
		t.Errorf("a locked file: %v", err)
	}
	time.AfterFunc(50*time.Millisecond, unlock)
	if err := retryTransient(renameLimit, rename); err != nil {
		t.Errorf("a file locked for a moment: %v", err)
	}
	calls := 0
	err := retryTransient(time.Hour, func() error { calls++; return rename() })
	if !errors.Is(err, os.ErrNotExist) || calls != 1 {
		t.Errorf("a missing file: %v after %d attempts", err, calls)
	}
}

// TestSegmentLockedRead checks that reading waits for a moment too, and that a segment that stays locked is
// not taken for one that the caller has seen.
func TestSegmentLockedRead(t *testing.T) {
	dir := t.TempDir()
	c := &testClock{testStart}
	c.save(t, dir, "1", one(fpA, survived(fpA, "T1")))
	s := c.open(dir, "", "2")
	path := listed(t, s)[0].path
	unlock := lock(t, path)
	s.loadLimit = 300 * time.Millisecond
	// This segment alone would hide the doubt. It is from a run that could not know about it.
	c.add(time.Second)
	put(t, dir, c.t, "44444444", fpB, false, segment{Mutants: map[string]storedEntry{"m": {Entry: survived(fpB)}}})
	if p := s.Previous("p", fpB); p != nil {
		t.Errorf("a locked segment: %+v", p)
	}
	// Without knowing the doubts of others, there is one about every test that the run did not see pass alone.
	u := one("cc", survived("cc"))
	u.QuietTests = map[string][]string{"m": {"T2"}}
	mustSave(t, s, u)
	unlock()
	expectEntries(t, "saved while a segment was locked", c.open(dir, "", "3").Current("p", "cc"), map[string]Entry{"m": survived("cc", "T1")})
	mustSave(t, s, one(fpA, survived(fpA)))
	expectEntries(t, "saved without having read the segment", s.Current("p", fpA), map[string]Entry{"m": survived(fpA, "T1")})

	time.AfterFunc(30*time.Millisecond, lock(t, path))
	expectEntries(t, "a segment locked for a moment", c.open(dir, "", "3").Current("p", fpA), map[string]Entry{"m": survived(fpA, "T1")})
}

// TestSegmentLockedDirectory checks that the results in one directory are not used as long as the other one, which
// has a newer entry with a doubt, cannot be read.
func TestSegmentLockedDirectory(t *testing.T) {
	dir, seed := t.TempDir(), t.TempDir()
	c := &testClock{testStart}
	c.save(t, dir, "1", one(fpA, survived(fpA)))
	c.add(time.Second)
	c.save(t, seed, "2", one(fpB, survived(fpB, "T1")))
	s := c.open(dir, seed, "3")
	unlock := lock(t, s.packageDir(seed, "p"))
	s.loadLimit = time.Millisecond
	if got := s.Candidates("p", "cc"); len(got) != 0 {
		t.Errorf("a locked directory: %+v", got)
	}
	unlock()
	if got := s.Candidates("p", "cc"); len(got) != 2 {
		t.Errorf("a directory that was locked: %+v", got)
	}
}

// TestSaveRemovedDirectory checks that Save waits until a directory is gone that another process is removing.
// For as long as anyone has it open, it is still there, but nothing can be created in it.
func TestSaveRemovedDirectory(t *testing.T) {
	dir := t.TempDir()
	c := &testClock{testStart}
	s := c.open(dir, "", "1")
	pkgDir := s.packageDir(dir, "p")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	name, err := syscall.UTF16PtrFromString(pkgDir)
	if err != nil {
		t.Fatal(err)
	}
	const (
		share         = syscall.FILE_SHARE_READ | syscall.FILE_SHARE_WRITE | syscall.FILE_SHARE_DELETE
		deleteAccess  = 0x00010000
		deleteOnClose = 0x04000000
	)
	open := func(access, flags uint32) syscall.Handle {
		h, err := syscall.CreateFile(name, access, share, nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS|flags, 0)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	reader := open(syscall.GENERIC_READ, 0)
	syscall.CloseHandle(open(deleteAccess, deleteOnClose))
	if err := os.WriteFile(filepath.Join(pkgDir, "x"), nil, 0o644); !transient(err) {
		t.Errorf("a file in a directory that is being removed: %v", err)
	}
	s.loadLimit = time.Millisecond // reading waits too, but gives up after about 4*openLimit
	time.AfterFunc(6*openLimit, func() { syscall.CloseHandle(reader) })
	mustSave(t, s, one(fpA, killed(fpA, "T1")))
	expectEntries(t, "saved", c.open(dir, "", "2").Current("p", fpA), map[string]Entry{"m": killed(fpA, "T1")})
}

// TestPruneLocked checks that Prune reports a segment that it cannot delete, that the segment does not count
// any more although the newer one with a doubt is gone, and that the next Prune deletes it.
func TestPruneLocked(t *testing.T) {
	dir := t.TempDir()
	c := &testClock{testStart}
	c.save(t, dir, "1", one(fpA, survived(fpA)))
	s := c.open(dir, "", "2")
	unlock := lock(t, listed(t, s)[0].path)
	c.save(t, dir, "2", one(fpB, survived(fpB, "T1")))
	c.add(100 * day)
	if st, err := s.Prune(); !errors.Is(err, errSharingViolation) || st.Expired != 2 {
		t.Errorf("Prune: %+v, %v", st, err)
	}
	if got := s.Candidates("p", "cc"); len(got) != 0 {
		t.Errorf("a locked segment: %+v", got)
	}
	unlock()
	if got := s.Candidates("p", "cc"); len(got) != 0 {
		t.Errorf("a segment that was locked: %+v", got)
	}
	if st, err := s.Prune(); err != nil || st.Freed == 0 || len(names(t, s, dir, ".seg")) != 0 {
		t.Errorf("the next Prune: %+v, %v", st, err)
	}

	// Combined segments that cannot be deleted do not matter, but nothing is gained.
	for _, e := range []Entry{survived(fpA, "T1"), survived(fpA)} {
		put(t, dir, c.t, "33333333", fpA, false, segment{Mutants: map[string]storedEntry{"m": {Entry: e}}})
		c.add(time.Second)
	}
	s.limits, s.compactAt = Limits{}, 2
	// Reading works, but deleting does not.
	var open []*os.File
	for _, f := range listed(t, s) {
		file, err := os.Open(f.path)
		if err != nil {
			t.Fatal(err)
		}
		open = append(open, file)
	}
	if st, err := s.Prune(); err != nil || st.Merged != 2 || st.Freed != 0 {
		t.Errorf("Prune: %+v, %v", st, err)
	}
	for _, file := range open {
		file.Close()
	}
	expectEntries(t, "a combined segment", c.open(dir, "", "3").Current("p", fpA), map[string]Entry{"m": survived(fpA)})
}

// TestSegmentLockedReplacement checks that load does not stop at a segment that cannot be opened when others
// replace it: such a segment may be on its way out, and then there is another one with its entries.
func TestSegmentLockedReplacement(t *testing.T) {
	dir := t.TempDir()
	c := &testClock{testStart}
	c.save(t, dir, "1", one(fpA, killed(fpA, "T1")))
	s := c.open(dir, "", "2")
	calls := 0
	var unlock func()
	segs, _, _, _ := s.load("p", func(files []segmentFile, read readFunc) []loadedSegment {
		switch calls++; calls {
		case 1: // replaced after it was listed
			c.save(t, dir, "3", one(fpA, killed(fpA, "T2")))
			if err := os.Remove(files[0].path); err != nil {
				t.Error(err)
			}
		case 2: // on its way out, and replaced after it was listed
			unlock = lock(t, files[0].path)
			at := time.Unix(0, files[0].at+1)
			put(t, dir, at, "44444444", fpA, false, segment{Mutants: map[string]storedEntry{"m": {Entry: killed(fpA, "T3")}}})
		}
		if calls == 3 {
			unlock()
		}
		return chooseFP(files, fpA, read)
	})
	expectEntries(t, "replaced twice", mergePackage(segs, fpA), map[string]Entry{"m": killed(fpA, "T3")})
}

// TestSaveAfterFailedLookup checks that Save takes over all doubts if the last stage 2 lookup of the run gave up,
// also those that an earlier lookup has seen: the caller had no previous results to hear about them from.
func TestSaveAfterFailedLookup(t *testing.T) {
	for _, tt := range []struct {
		name   string
		doubt  string // its package hash
		seeded bool   // whether it is in the seed
		small  bool   // whether the first lookup leaves something out because of its limits
		before func(s *SegmentStore)
	}{
		{name: "nothing before", doubt: fpA, before: func(*SegmentStore) {}},
		{name: "stage 1", doubt: fpA, before: func(s *SegmentStore) { s.Current("p", fpA) }},
		{name: "stage 1, in the seed", doubt: fpA, seeded: true, before: func(s *SegmentStore) { s.Current("p", fpA) }},
		{name: "stage 2", doubt: fpB, before: func(s *SegmentStore) { s.Candidates("p", fpA) }},
		{name: "stage 2, in the seed", doubt: fpB, seeded: true, before: func(s *SegmentStore) { s.Candidates("p", fpA) }},
		{name: "stage 2 with a gap", doubt: fpB, small: true, before: func(s *SegmentStore) { s.Candidates("p", fpA) }},
	} {
		// The file that is in use can be the segment with the doubt, or the directory, so that nothing is listed.
		for _, directory := range []bool{false, true} {
			dirs := map[bool]string{false: t.TempDir(), true: t.TempDir()}
			c := &testClock{testStart}
			if tt.small {
				c.save(t, dirs[false], "1", one("dd", killed("dd", "T2")))
			}
			c.save(t, dirs[tt.seeded], "1", one(tt.doubt, survived(tt.doubt, "T1")))
			s := c.open(dirs[false], dirs[true], "2")
			if tt.small {
				s.maxBytes = 1
			}
			tt.before(s)
			if s.gaps["p"] != (gap{}) != tt.small {
				t.Errorf("%s: the first lookup leaves the gap %+v", tt.name, s.gaps["p"])
			}
			path := listed(t, s)[0].path
			if directory {
				path = filepath.Dir(path)
			}
			unlock := lock(t, path)
			s.loadLimit = time.Millisecond
			if got := s.Candidates("p", fpA); got != nil {
				t.Fatalf("%s: the lookup finds %+v", tt.name, got)
			}
			unlock()
			if s.gaps["p"] != (gap{}) {
				t.Errorf("%s: the gap %+v is left", tt.name, s.gaps["p"])
			}
			s.loadLimit = loadLimit
			mustSave(t, s, one(fpA, survived(fpA)))
			expectEntries(t, fmt.Sprintf("%s, directory in use: %v", tt.name, directory), c.open(dirs[false], dirs[true], "3").Current("p", fpA), map[string]Entry{"m": survived(fpA, "T1")})
		}
	}
}
