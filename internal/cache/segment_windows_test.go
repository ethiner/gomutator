package cache

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// lock opens the file at path like a program that lets nobody else use it.
func lock(t *testing.T, path string) (unlock func()) {
	t.Helper()
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := syscall.CreateFile(name, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, 0, 0)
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
	path := s.list("p")[0].path
	unlock := lock(t, path)
	if p := s.Previous("p", fpA); p != nil {
		t.Errorf("a locked segment: %+v", p)
	}
	unlock()
	mustSave(t, s, one(fpA, survived(fpA)))
	expectEntries(t, "saved without having read the segment", s.Current("p", fpA), map[string]Entry{"m": survived(fpA, "T1")})

	time.AfterFunc(30*time.Millisecond, lock(t, path))
	expectEntries(t, "a segment locked for a moment", c.open(dir, "", "3").Current("p", fpA), map[string]Entry{"m": survived(fpA, "T1")})
}

// TestPruneLocked checks that Prune reports a file that it cannot delete, and that it does not delete a newer
// segment then, because the older one would count again.
func TestPruneLocked(t *testing.T) {
	dir := t.TempDir()
	c := &testClock{testStart}
	c.save(t, dir, "1", one(fpA, survived(fpA)))
	s := c.open(dir, "", "2")
	unlock := lock(t, s.list("p")[0].path)
	doubt := map[string]Entry{"m": survived(fpA, "T1")}
	mustSave(t, s, one(fpA, doubt["m"]))
	c.add(100 * day)
	if st, err := s.Prune(); !errors.Is(err, errSharingViolation) || st != (PruneStats{}) {
		t.Errorf("Prune: %+v, %v", st, err)
	}
	unlock()
	expectEntries(t, "a locked file", c.open(dir, "", "3").Current("p", fpA), doubt)

	// Combined segments that cannot be deleted do not matter.
	unlock = lock(t, s.list("p")[0].path)
	s.limits, s.compactAt = Limits{}, 1
	if _, err := s.Prune(); err != nil {
		t.Errorf("Prune: %v", err)
	}
	unlock()
	expectEntries(t, "a combined segment", c.open(dir, "", "3").Current("p", fpA), doubt)
}
