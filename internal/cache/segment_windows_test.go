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
