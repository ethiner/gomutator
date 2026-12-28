package cache

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// This file removes results that are no longer worth keeping. All of it is about the store's own directory
// and never about the seed, and nothing depends on the modification times of files, which do not survive
// copying. Only files that the store has created are deleted, one by one, and directories only once they are
// empty, so that nothing of anyone else, or that another process is just writing, can be lost.

const (
	// maxHashes is how many package hashes a package has results for. Save removes those that were not
	// used for the longest time.
	maxHashes = 32
	// tmpLimit is how old a temporary file has to be for its writer to be gone.
	tmpLimit = time.Hour
	// dailyLimit is about how long the daily Prune may take (Save).
	dailyLimit = 2 * time.Second
	// dailyMark and the day (dayFormat) are the name of the file that says that there was a daily Prune.
	dailyMark = "gc."
)

// hashFiles are the files with one package hash in one package directory.
type hashFiles struct {
	dir, fp string
	segs    []segmentFile // the oldest first
	marks   []string      // paths of the marks of Reused, the oldest first
	last    time.Time     // when the results were last in use, as far as the names of the files tell
	size    int64
}

// readPackage returns the files in the package directory dir for each package hash, the one that was not used
// for the longest time first, and the paths of the temporary files. Other files are ignored.
func readPackage(dir string) (hashes []*hashFiles, tmps []string) {
	entries, _ := os.ReadDir(dir)
	byHash := map[string]*hashFiles{}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		fi, err := e.Info()
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if strings.HasSuffix(e.Name(), ".tmp") {
			tmps = append(tmps, path)
			continue
		}
		fp, used, ok := lastUse(e.Name())
		if !ok {
			continue
		}
		h := byHash[fp]
		if h == nil {
			h = &hashFiles{dir: dir, fp: fp}
			byHash[fp] = h
			hashes = append(hashes, h)
		}
		if f, ok := parseSegmentName(e.Name()); ok {
			f.path = path
			h.segs = append(h.segs, f)
		} else {
			h.marks = append(h.marks, path)
			used = used.Add(day - 1) // it may have been at the end of the day
		}
		h.size += fi.Size()
		if used.After(h.last) {
			h.last = used
		}
	}
	for _, h := range hashes {
		slices.SortFunc(h.segs, func(a, b segmentFile) int { return newestFirst(b, a) })
		slices.Sort(h.marks)
	}
	slices.SortFunc(hashes, leastRecentlyUsed)
	return hashes, tmps
}

func leastRecentlyUsed(a, b *hashFiles) int {
	return cmp.Or(a.last.Compare(b.last), cmp.Compare(a.dir, b.dir), cmp.Compare(a.fp, b.fp))
}

// evict deletes the files of h and returns how many bytes that frees. The oldest segment goes first, and it
// stops if one cannot be deleted. So at any time, what is left are the newest ones, and an old entry never
// comes back because the one that replaced it is gone.
func (h *hashFiles) evict() (freed int64, err error) {
	for _, f := range h.segs {
		n, err := remove(f.path)
		if err != nil {
			return freed, err
		}
		freed += n
	}
	for _, m := range h.marks {
		if _, err := remove(m); err != nil {
			return freed, err
		}
	}
	return freed, nil
}

// remove deletes the file at path and returns its size. It is not an error if there is none, because
// another process may have been faster.
func remove(path string) (size int64, err error) {
	fi, err := os.Lstat(path)
	if err == nil {
		err = retryTransient(openLimit, func() error { return os.Remove(path) })
	}
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// tidy keeps the number of files of the package pkgPath small after something was saved for the package hash
// fp. dir is its directory. Errors do not matter: the next Save tries again.
func (s *SegmentStore) tidy(dir, pkgPath, fp string) {
	hashes, _ := readPackage(dir)
	var others []*hashFiles // those that may go
	for _, h := range hashes {
		switch {
		case h.fp != fp && len(h.segs) > 0:
			others = append(others, h)
		case h.fp == fp && len(h.segs) >= s.compactAt:
			_, _, _ = s.compact(h, pkgPath)
		}
	}
	for _, h := range others[:max(len(others)-(maxHashes-1), 0)] {
		_, _ = h.evict()
	}
}

// PruneStats says what Prune or Clean has done.
type PruneStats struct {
	Merged    int   // segments that were combined with others
	Compacted int   // segments that they were combined into
	Expired   int   // package hashes removed because of Limits.TTL
	Evicted   int   // package hashes removed because of Limits.MaxBytes
	Removed   int   // package hashes removed by Clean
	Temporary int   // temporary files left behind by a process that was stopped
	Freed     int64 // bytes
}

// Prune applies the limits of the store to the results for all environments and packages in its own
// directory, combines segments (compact), and removes what is left over from processes that were stopped.
// It does what it can and returns the errors at the end. It does not create the directory.
func (s *SegmentStore) Prune() (PruneStats, error) {
	return s.prune(func() bool { return false }, true)
}

// daily calls prune if that was not done today (in UTC) in any process, and gives it only a short time. A
// file says that it was done. It is not created in a directory without results or that cannot be written to,
// so nothing happens there. Errors do not matter: there is another day.
func (s *SegmentStore) daily() {
	root, name := s.versionDir(s.dir), dailyMark+s.now().UTC().Format(dayFormat)
	f, err := os.OpenFile(filepath.Join(root, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	f.Close()
	for _, old := range dailyMarks(root) {
		if filepath.Base(old) < name {
			_, _ = remove(old)
		}
	}
	deadline := time.Now().Add(s.dailyLimit)
	_, _ = s.prune(func() bool { return !time.Now().Before(deadline) }, false)
}

// dailyMarks returns the paths of the files in root, the directory of a format, that daily has created.
func dailyMarks(root string) []string {
	entries, _ := os.ReadDir(root)
	var out []string
	for _, e := range entries {
		if d, ok := strings.CutPrefix(e.Name(), dailyMark); ok && e.Type().IsRegular() {
			if _, err := time.Parse(dayFormat, d); err == nil {
				out = append(out, filepath.Join(root, e.Name()))
			}
		}
	}
	return out
}

// prune is Prune, but combines segments only if compact is set and stops early once late returns true.
func (s *SegmentStore) prune(late func() bool, compact bool) (st PruneStats, err error) {
	envs, err := subdirs(s.versionDir(s.dir))
	errs := []error{err}
	fail := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	now := s.now()
	var kept []*hashFiles
	var total int64
	for _, env := range envs {
		dirs, err := subdirs(env)
		fail(err)
		// The names of the directories say which environment the segments are of (decode).
		in := *s
		in.env = filepath.Base(env)
		for _, dir := range dirs {
			if late() {
				return st, errors.Join(errs...)
			}
			hashes, tmps := readPackage(dir)
			for _, tmp := range tmps {
				if stale(tmp, now) {
					n, err := remove(tmp)
					fail(err)
					if err == nil {
						st.Temporary++
						st.Freed += n
					}
				}
			}
			for _, h := range hashes {
				if s.limits.TTL > 0 && now.Sub(h.last) > s.limits.TTL {
					n, err := h.evict()
					fail(err)
					st.Freed += n
					if err == nil && len(h.segs) > 0 {
						st.Expired++
					}
					continue
				}
				// Only the newest mark says something.
				for _, m := range h.marks[:max(len(h.marks)-1, 0)] {
					_, err := remove(m)
					fail(err)
				}
				if compact && len(h.segs) >= s.compactAt {
					n, freed, err := in.compact(h, "")
					fail(err)
					st.Freed += freed
					if n > 0 {
						st.Merged += n
						st.Compacted++
					}
				}
				kept = append(kept, h)
				total += h.size
			}
			os.Remove(dir) // fails if there is anything in it
		}
		os.Remove(env)
	}
	if s.limits.MaxBytes > 0 {
		slices.SortFunc(kept, leastRecentlyUsed)
		for _, h := range kept {
			if total <= s.limits.MaxBytes || late() {
				break
			}
			if len(h.segs) == 0 {
				continue
			}
			n, err := h.evict()
			fail(err)
			total -= n
			st.Freed += n
			if err == nil {
				st.Evicted++
				os.Remove(h.dir)
				os.Remove(filepath.Dir(h.dir))
			}
		}
	}
	return st, errors.Join(errs...)
}

// Clean removes all results from the store's own directory. It leaves the directory itself, its .gitignore,
// what other versions of the format have saved, and all files that are not from a SegmentStore.
func (s *SegmentStore) Clean() (st PruneStats, err error) {
	root := s.versionDir(s.dir)
	envs, err := subdirs(root)
	errs := []error{err}
	for _, env := range envs {
		dirs, err := subdirs(env)
		errs = append(errs, err)
		for _, dir := range dirs {
			hashes, tmps := readPackage(dir)
			for _, h := range hashes {
				n, err := h.evict()
				errs = append(errs, err)
				st.Freed += n
				if err == nil && len(h.segs) > 0 {
					st.Removed++
				}
			}
			for _, tmp := range tmps {
				n, err := remove(tmp)
				errs = append(errs, err)
				st.Freed += n
				if err == nil {
					st.Temporary++
				}
			}
			os.Remove(dir)
		}
		os.Remove(env)
	}
	for _, m := range dailyMarks(root) {
		_, err := remove(m)
		errs = append(errs, err)
	}
	os.Remove(root)
	return st, errors.Join(errs...)
}

// Stats says what the store's own directory holds.
type Stats struct {
	Envs, Packages int   // environments and packages with results; a package counts once for each environment
	Hashes         int   // package hashes with results, over all packages
	Segments       int   // segments of all of them
	Bytes          int64 // size of all segments
	// Oldest and Newest are when the results of a package hash were last used: the longest ago and the
	// most recently. They are zero if there are none.
	Oldest, Newest time.Time
}

// Stats counts the results for all environments and packages in the store's own directory.
func (s *SegmentStore) Stats() (Stats, error) {
	var st Stats
	envs, err := subdirs(s.versionDir(s.dir))
	errs := []error{err}
	for _, env := range envs {
		dirs, err := subdirs(env)
		errs = append(errs, err)
		packages := st.Packages
		for _, dir := range dirs {
			hashes, _ := readPackage(dir)
			before := st.Hashes
			for _, h := range hashes {
				if len(h.segs) == 0 {
					continue
				}
				st.Hashes++
				st.Segments += len(h.segs)
				st.Bytes += h.size
				if st.Oldest.IsZero() || h.last.Before(st.Oldest) {
					st.Oldest = h.last
				}
				if h.last.After(st.Newest) {
					st.Newest = h.last
				}
			}
			if st.Hashes > before {
				st.Packages++
			}
		}
		if st.Packages > packages {
			st.Envs++
		}
	}
	return st, errors.Join(errs...)
}

// Limits returns the limits that Prune applies.
func (s *SegmentStore) Limits() Limits { return s.limits }

// versionDir returns the directory under root for the current version of the format.
func (s *SegmentStore) versionDir(root string) string {
	return filepath.Join(root, fmt.Sprintf("v%d", FormatVersion))
}

// subdirs returns the paths of the directories in dir, without links to directories. There are none if dir
// does not exist.
func subdirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out, err
}

// tmpPattern returns the pattern for os.CreateTemp for a temporary file created at the time now. The name has
// the time in seconds since 1970 in hexadecimal digits.
func tmpPattern(now time.Time) string { return fmt.Sprintf("%x.*.tmp", now.Unix()) }

// stale reports whether the temporary file at path was left behind. Only for files of versions that did not
// put the time in the name (tmpPattern), it looks at the modification time.
func stale(path string, now time.Time) bool {
	if parts := strings.Split(filepath.Base(path), "."); len(parts) == 3 {
		if sec, err := strconv.ParseInt(parts[0], 16, 64); err == nil {
			return now.Sub(time.Unix(sec, 0)) > tmpLimit
		}
	}
	fi, err := os.Lstat(path)
	return err == nil && now.Sub(fi.ModTime()) > tmpLimit
}
