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
//
// Whatever is removed, all entries of the package that are left are newer than all that are gone. Otherwise, an
// old Survived could be used again because a newer entry with another package hash, which is Unchecked or
// Killed, is gone. So results are only removed from the oldest on (packageFiles.cut), also if older ones were
// in use later: neither a mark of Reused nor a later update of other mutants says anything new about an entry.

const (
	// maxHashes is how many package hashes a package has results for. Save removes those that were saved
	// the longest time ago.
	maxHashes = 32
	// tmpLimit is how old a temporary file or a cutFile has to be for all processes of that time to be gone.
	tmpLimit = time.Hour
	// dailyLimit is about how long the daily Prune may take (Save).
	dailyLimit = 2 * time.Second
	// dailyMark and the day (dayFormat) are the name of the file that says that there was a daily Prune.
	dailyMark = "gc."
)

// hashFiles are the files with one package hash in one package directory, without the segments that are cut off.
type hashFiles struct {
	dir, fp string
	cutAt   int64           // packageFiles.cutAt
	segs    []storedSegment // the oldest first
	marks   []string        // paths of the marks of Reused, the oldest first
	last    time.Time       // when the results were last in use, as far as the names of the files tell
}

type storedSegment struct {
	segmentFile
	size int64
}

// packageFiles are the files in one package directory.
type packageFiles struct {
	dir    string
	hashes []*hashFiles
	tmps   []string  // paths of the temporary files
	cuts   []cutFile // the highest last
	cutAt  int64     // time of the highest cut, or 0
	dead   []string  // paths of the segments that are cut off, but could not be deleted
}

// cutFile is an empty file that says that all entries up to a time do not count any more, wherever they are.
// Its name has this time and when it was created. The files are deleted only afterwards. So it does not matter
// if some of them cannot be deleted, if a segment also has newer entries, or if another process that has read
// the segments before is combining them.
type cutFile struct {
	path        string
	at, created int64 // in nanoseconds and in seconds since 1970
}

// cutName returns the name of a cutFile.
func cutName(at int64, now time.Time) string { return fmt.Sprintf("%016x.%x.cut", at, now.Unix()) }

// parseCutName is the inverse of cutName. It returns false for any other file.
func parseCutName(name string) (c cutFile, ok bool) {
	parts := strings.Split(name, ".")
	if len(parts) != 3 || len(parts[0]) != 16 || parts[2] != "cut" || !isHex(parts[0]) || !isHex(parts[1]) {
		return cutFile{}, false
	}
	var errs [2]error
	c.at, errs[0] = strconv.ParseInt(parts[0], 16, 64)
	c.created, errs[1] = strconv.ParseInt(parts[1], 16, 64)
	return c, errors.Join(errs[:]...) == nil
}

// readPackage returns the files in the package directory dir. Those of others are ignored. If the directory
// cannot be read, there are none.
func readPackage(dir string) (*packageFiles, error) {
	p := &packageFiles{dir: dir}
	entries, err := readDir(dir)
	if err != nil {
		return p, err
	}
	for _, e := range entries {
		if c, ok := parseCutName(e.Name()); ok && e.Type().IsRegular() {
			c.path = filepath.Join(dir, e.Name())
			p.cuts = append(p.cuts, c)
			p.cutAt = max(p.cutAt, c.at)
		}
	}
	slices.SortFunc(p.cuts, func(a, b cutFile) int {
		return cmp.Or(cmp.Compare(a.at, b.at), cmp.Compare(a.created, b.created))
	})
	byHash := map[string]*hashFiles{}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		fi, err := e.Info()
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if strings.HasSuffix(e.Name(), ".tmp") {
			p.tmps = append(p.tmps, path)
			continue
		}
		fp, used, ok := lastUse(e.Name())
		if !ok {
			continue
		}
		f, isSegment := parseSegmentName(e.Name())
		if isSegment && f.at <= p.cutAt {
			p.dead = append(p.dead, path)
			continue
		}
		h := byHash[fp]
		if h == nil {
			h = &hashFiles{dir: dir, fp: fp, cutAt: p.cutAt}
			byHash[fp] = h
			p.hashes = append(p.hashes, h)
		}
		if isSegment {
			f.path = path
			h.segs = append(h.segs, storedSegment{f, fi.Size()})
		} else {
			h.marks = append(h.marks, path)
			used = used.Add(day - 1) // it may have been at the end of the day
		}
		if used.After(h.last) {
			h.last = used
		}
	}
	for _, h := range p.hashes {
		slices.SortFunc(h.segs, func(a, b storedSegment) int { return newestFirst(b.segmentFile, a.segmentFile) })
		slices.Sort(h.marks)
	}
	return p, nil
}

// readDir is os.ReadDir, but it waits for a moment if another program is in the way, and a directory that does
// not exist is empty.
func readDir(dir string) (entries []os.DirEntry, err error) {
	err = retryTransient(openLimit, func() (err error) {
		entries, err = os.ReadDir(dir)
		return err
	})
	if err != nil {
		entries = nil // it may be only a part
	}
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return entries, err
}

// removal is a segment that could be removed, with all older ones of the package.
type removal struct {
	p        *packageFiles
	at, size int64
	// used is when any of these was last in use. Going by it, results in use stay for as long as possible,
	// and so do newer ones, because they cannot go first.
	used time.Time
}

// removals returns the segments of p, the oldest first.
func (p *packageFiles) removals() []removal {
	var out []removal
	for _, h := range p.hashes {
		for _, f := range h.segs {
			out = append(out, removal{p, f.at, f.size, h.last})
		}
	}
	slices.SortFunc(out, func(a, b removal) int { return cmp.Compare(a.at, b.at) })
	for i := 1; i < len(out); i++ {
		if out[i].used.Before(out[i-1].used) {
			out[i].used = out[i-1].used
		}
	}
	return out
}

// cut removes all entries of p up to the time at, and updates p. now is the current time. It returns how many
// bytes that frees and the number of package hashes without results. Nothing has changed if the cutFile cannot
// be created. After any other error, some of the files are left, but do not count.
func (p *packageFiles) cut(at int64, now time.Time) (freed int64, gone int, err error) {
	c := cutFile{path: filepath.Join(p.dir, cutName(at, now)), at: at, created: now.Unix()}
	f, err := os.OpenFile(c.path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, 0, err
	}
	err = f.Sync()
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, 0, err
	}
	var errs []error
	drop := func(path string) bool {
		n, err := remove(path)
		freed += n
		errs = append(errs, err)
		return err == nil
	}
	p.cutAt = max(p.cutAt, at)
	for _, h := range p.hashes {
		h.cutAt = p.cutAt
		had := len(h.segs) > 0
		h.segs = slices.DeleteFunc(h.segs, func(f storedSegment) bool {
			if f.at > at {
				return false
			}
			if !drop(f.path) {
				p.dead = append(p.dead, f.path)
			}
			return true
		})
		if had && len(h.segs) == 0 {
			gone++
			h.marks = slices.DeleteFunc(h.marks, drop)
		}
	}
	p.hashes = slices.DeleteFunc(p.hashes, func(h *hashFiles) bool { return len(h.segs)+len(h.marks) == 0 })
	p.cuts = append(p.cuts, c)
	return freed, gone, errors.Join(errs...)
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
	p, _ := readPackage(dir)
	hashes := slices.DeleteFunc(slices.Clone(p.hashes), func(h *hashFiles) bool { return len(h.segs) == 0 })
	for _, h := range hashes {
		if h.fp == fp && len(h.segs) >= s.compactAt {
			_, _, _ = s.compact(h, pkgPath)
		}
	}
	newest := func(h *hashFiles) int64 { return h.segs[len(h.segs)-1].at }
	slices.SortFunc(hashes, func(a, b *hashFiles) int { return cmp.Compare(newest(a), newest(b)) })
	// The one that was just saved is the last one, unless others have saved a lot in the meantime.
	n := min(len(hashes)-maxHashes, slices.IndexFunc(hashes, func(h *hashFiles) bool { return h.fp == fp }))
	if n > 0 {
		_, _, _ = p.cut(newest(hashes[n-1]), s.now())
	}
}

// PruneStats says what Prune or Clean has done.
type PruneStats struct {
	Merged    int   // segments that were combined with others
	Compacted int   // segments that they were combined into
	Expired   int   // package hashes removed because of Limits.TTL
	Evicted   int   // package hashes removed because of Limits.MaxBytes
	Removed   int   // package hashes removed by Clean
	Temporary int   // temporary files and activeFiles left behind by a process that was stopped
	Freed     int64 // bytes
}

// Prune applies the limits of the store to the results for all environments and packages in its own
// directory, combines segments (compact), and removes what is left over from processes that were stopped.
// Results that are newer than others of the package stay for as long as the latter are in use (cut). It does
// what it can and returns the errors at the end. It does not create the directory.
func (s *SegmentStore) Prune() (PruneStats, error) {
	return s.prune(func() bool { return false }, true)
}

// daily calls prune if that was not done today (in UTC) in any process, and gives it only a short time. A
// file says that it was done. It is not created in a directory without results or that cannot be written to,
// so nothing happens there. Errors do not matter: there is another day.
func (s *SegmentStore) daily() {
	root, name := s.versionDir(s.dir), dailyMark+s.now().UTC().Format(dayFormat)
	if envs, _ := subdirs(root); len(envs) == 0 {
		return // Announce has created the directory
	}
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
	// If old segments cannot be deleted after they were combined, there are more bytes than before.
	defer func() { st.Freed = max(st.Freed, 0) }()
	envs, err := subdirs(s.versionDir(s.dir))
	errs := []error{err}
	fail := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	now := s.now()
	drop := func(path string) bool {
		n, err := remove(path)
		fail(err)
		st.Freed += n
		return err == nil
	}
	cut := func(p *packageFiles, at int64, count *int) {
		freed, gone, err := p.cut(at, now)
		fail(err)
		st.Freed += freed
		*count += gone
	}
	for _, a := range activeFiles(s.versionDir(s.dir)) {
		if !a.live(now) && drop(a.path) {
			st.Temporary++
		}
	}
	var left []removal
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
			p, err := readPackage(dir)
			fail(err)
			for _, tmp := range p.tmps {
				if stale(tmp, now) && drop(tmp) {
					st.Temporary++
				}
			}
			for _, path := range p.dead {
				drop(path)
			}
			expired := func(used time.Time) bool { return s.limits.TTL > 0 && now.Sub(used) > s.limits.TTL }
			at := int64(0)
			for _, r := range p.removals() {
				if !expired(r.used) {
					break
				}
				at = r.at
			}
			if at > 0 {
				cut(p, at, &st.Expired)
			}
			for _, h := range p.hashes {
				// Only the newest mark says something.
				for i, m := range h.marks {
					if i < len(h.marks)-1 || len(h.segs) == 0 && expired(h.last) {
						drop(m)
					}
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
			}
			for i, c := range p.cuts {
				if i < len(p.cuts)-1 || s.cutIsDone(p, now) {
					drop(c.path)
				}
			}
			for _, r := range p.removals() {
				left = append(left, r)
				total += r.size
			}
			os.Remove(dir) // fails if there is anything in it
		}
		os.Remove(env)
	}
	if s.limits.MaxBytes > 0 {
		slices.SortFunc(left, func(a, b removal) int {
			return cmp.Or(a.used.Compare(b.used), cmp.Compare(a.p.dir, b.p.dir), cmp.Compare(a.at, b.at))
		})
		// What cannot be deleted counts as gone too, because it is of no use any more.
		cuts := map[*packageFiles]int64{}
		var order []*packageFiles
		for _, r := range left {
			if total <= s.limits.MaxBytes {
				break
			}
			if _, ok := cuts[r.p]; !ok {
				order = append(order, r.p)
			}
			cuts[r.p] = r.at
			total -= r.size
		}
		for _, p := range order {
			if late() {
				break
			}
			cut(p, cuts[p], &st.Evicted)
		}
	}
	return st, errors.Join(errs...)
}

// cutIsDone reports whether the last cutFile of p is of no use any more: no segments are left, no process
// can still be combining those that were there, and the seed has none that it applies to.
func (s *SegmentStore) cutIsDone(p *packageFiles, now time.Time) bool {
	c := p.cuts[len(p.cuts)-1]
	if len(p.removals())+len(p.dead) > 0 || now.Sub(time.Unix(c.created, 0)) <= tmpLimit {
		return false
	}
	if s.seedDir == "" {
		return true
	}
	seed := filepath.Join(s.versionDir(s.seedDir), filepath.Base(filepath.Dir(p.dir)), filepath.Base(p.dir))
	entries, err := readDir(seed)
	return err == nil && !slices.ContainsFunc(entries, func(e os.DirEntry) bool {
		_, ok := parseSegmentName(e.Name())
		return ok
	})
}

// Clean removes all results from the store's own directory. It leaves the directory itself, its .gitignore,
// what other versions of the format have saved, the activeFiles of runs that are still going on, and all files
// that are not from a SegmentStore. The results in the seed are used again as if there had never been any others.
func (s *SegmentStore) Clean() (st PruneStats, err error) {
	root := s.versionDir(s.dir)
	envs, err := subdirs(root)
	errs := []error{err}
	for _, env := range envs {
		dirs, err := subdirs(env)
		errs = append(errs, err)
		for _, dir := range dirs {
			p, err := readPackage(dir)
			errs = append(errs, err)
			drop := func(paths ...string) (n int) {
				for _, path := range paths {
					freed, err := remove(path)
					errs = append(errs, err)
					st.Freed += freed
					if err == nil {
						n++
					}
				}
				return n
			}
			st.Temporary += drop(p.tmps...)
			if all := p.removals(); len(all) > 0 {
				freed, gone, err := p.cut(all[len(all)-1].at, s.now())
				errs = append(errs, err)
				st.Freed += freed
				st.Removed += gone
			}
			// cut has added what could not be deleted.
			done := drop(p.dead...) == len(p.dead)
			for _, h := range p.hashes {
				drop(h.marks...)
			}
			for _, c := range p.cuts {
				if done {
					drop(c.path)
				}
			}
			os.Remove(dir)
		}
		os.Remove(env)
	}
	left := dailyMarks(root)
	for _, a := range activeFiles(root) {
		if !a.live(s.now()) {
			left = append(left, a.path)
		}
	}
	for _, path := range left {
		_, err := remove(path)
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
			p, err := readPackage(dir)
			errs = append(errs, err)
			before := st.Hashes
			for _, h := range p.hashes {
				if len(h.segs) == 0 {
					continue
				}
				st.Hashes++
				st.Segments += len(h.segs)
				for _, f := range h.segs {
					st.Bytes += f.size
				}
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
