package cache

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestDirRemoved checks which errors can mean that a directory was removed. The rule of each system is checked on
// all of them.
func TestDirRemoved(t *testing.T) {
	open := func(err error) error { return &fs.PathError{Op: "open", Path: "x.tmp", Err: err} }
	for _, tt := range []struct {
		name          string
		err           error
		darwin, other bool
	}{
		{"no error", nil, false, false},
		{"the directory is gone", open(syscall.ENOENT), true, true},
		{"the directory was in the way of os.MkdirAll", &fs.PathError{Op: "mkdir", Path: "x", Err: syscall.EEXIST}, true, true},
		{"creating a file on macOS", open(syscall.EINVAL), true, false},
		{"renaming a file on macOS", &os.LinkError{Op: "rename", Old: "x.tmp", New: "x.seg", Err: syscall.EINVAL}, true, false},
		{"wrapped", fmt.Errorf("could not save: %w", open(syscall.EINVAL)), true, false},
		{"the disk is full", open(syscall.ENOSPC), false, false},
		{"the name is too long", open(syscall.ENAMETOOLONG), false, false},
		{"only the text is the same", errors.New(syscall.EINVAL.Error()), false, false},
	} {
		for goos, want := range map[string]bool{"darwin": tt.darwin, "linux": tt.other, "windows": tt.other} {
			if got := dirRemovedOn(goos, tt.err); got != want {
				t.Errorf("%s: %v on %s: %v, want %v", tt.name, tt.err, goos, got, want)
			}
		}
	}
}

// TestRetryInvalid checks that creating a file is tried again after EINVAL on macOS, but not forever, so that an
// error that stays is returned, and that it is returned at once anywhere else.
func TestRetryInvalid(t *testing.T) {
	invalid := &fs.PathError{Op: "open", Path: "x.tmp", Err: syscall.EINVAL}
	for _, tt := range []struct {
		name     string
		goos     string
		limit    time.Duration
		failures int // how often it fails before it works; -1 stands for always
		fails    bool
		min, max int // attempts
	}{
		{"macOS, for a moment", "darwin", time.Hour, 3, false, 4, 4},
		// It waits twice as long each time, so there cannot be many attempts.
		{"macOS, for good", "darwin", 200 * time.Millisecond, -1, true, 2, 10},
		{"another system", "linux", time.Hour, -1, true, 1, 1},
	} {
		calls := 0
		err := retry(tt.limit, func(err error) bool { return dirRemovedOn(tt.goos, err) }, func() error {
			if calls++; tt.failures >= 0 && calls > tt.failures {
				return nil
			}
			return invalid
		})
		if (err != nil) != tt.fails || err != nil && !errors.Is(err, syscall.EINVAL) {
			t.Errorf("%s: %v", tt.name, err)
		}
		if calls < tt.min || calls > tt.max {
			t.Errorf("%s: %d attempts, want %d to %d", tt.name, calls, tt.min, tt.max)
		}
	}
}

// TestCreateWhileRemoving creates files in a directory that is removed all the time, and checks that dirRemoved
// knows every error that the system this runs on has for that. Save only shows one that it does not know if it
// happens to hit it.
func TestCreateWhileRemoving(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "env", "pkg")
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				os.Remove(dir) // fails if there is anything in it
				os.Remove(filepath.Dir(dir))
			}
		}
	}()
	for i := range 2000 {
		path := filepath.Join(dir, fmt.Sprint(i))
		err := os.MkdirAll(dir, 0o755)
		if err == nil {
			err = createFile(path, nil, testStart, false)
		}
		if err != nil && !dirRemoved(err) {
			t.Errorf("attempt %d: %v", i, err)
		}
		if err == nil {
			if _, err := remove(path); err != nil {
				t.Errorf("attempt %d: %v", i, err)
			}
		}
	}
	close(stop)
	<-done
}
