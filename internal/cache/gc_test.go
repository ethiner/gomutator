package cache

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// hash returns a package hash for the number i.
func hash(i int) string { return fmt.Sprintf("%032x", i) }

// touch creates an empty file, and its directory if needed.
func touch(t *testing.T, elem ...string) {
	t.Helper()
	path := filepath.Join(elem...)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// scrambleTimes gives the files in dir modification times that say the opposite of their names, so that a
// test fails if anything depends on them.
func scrambleTimes(t *testing.T, dir string) {
	t.Helper()
	n := 0
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		n++
		at := testStart.AddDate(-20*(n%2), 0, -n)
		return os.Chtimes(path, at, at)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// hashesOf returns the package hashes of the package pkgPath that have segments in dir.
func hashesOf(s *SegmentStore, dir, pkgPath string) []string {
	p, _ := readPackage(s.packageDir(dir, pkgPath))
	var out []string
	for _, h := range p.hashes {
		if len(h.segs) > 0 {
			out = append(out, h.fp)
		}
	}
	slices.Sort(out)
	return out
}

// paths returns the paths of all files and directories in dir.
func paths(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	for _, line := range listTree(t, dir) {
		path, _, _ := strings.Cut(line, " ")
		out = append(out, path)
	}
	return out
}

// TestSaveMaxHashes checks that Save keeps the results for the newest package hashes, whatever was reused
// since (TestTidyGuards), that the hash that was just saved stays in any case, and that neither the seed nor
// other packages matter.
func TestSaveMaxHashes(t *testing.T) {
	dir, seed := t.TempDir(), t.TempDir()
	c := &testClock{testStart}
	save := func(dir, pkgPath string, i int) {
		t.Helper()
		c.add(time.Hour)
		mustSave(t, c.open(dir, "", "1"), Update{PkgPath: pkgPath, Fingerprint: hash(i), Entries: map[string]Entry{"m": killed(hash(i), "T1")}})
		scrambleTimes(t, dir)
	}
	for i := range 3 {
		save(seed, "p", 100+i)
		save(dir, "q", i)
	}
	for i := range maxHashes {
		save(dir, "p", i)
	}
	c.add(10 * day)
	c.open(dir, seed, "1").Reused("p", hash(1))
	// A mark alone is not a result, so it does not count.
	c.open(dir, seed, "1").Reused("p", hash(100))
	before := listTree(t, seed)
	s := c.open(dir, seed, "1")
	if got := hashesOf(s, dir, "p"); len(got) != maxHashes {
		t.Fatalf("%d package hashes, want %d", len(got), maxHashes)
	}
	mustSave(t, s, one(hash(50), killed(hash(50), "T1")), one(hash(51), killed(hash(51), "T1")))
	want := []string{hash(50), hash(51)}
	for i := 2; i < maxHashes; i++ {
		want = append(want, hash(i))
	}
	slices.Sort(want)
	if got := hashesOf(s, dir, "p"); !slices.Equal(got, want) {
		t.Errorf("package hashes %q, want %q", got, want)
	}
	if got := hashesOf(s, dir, "q"); len(got) != 3 {
		t.Errorf("package hashes of the other package: %q", got)
	}
	if after := listTree(t, seed); !slices.Equal(before, after) {
		t.Errorf("the seed changed from %q to %q", before, after)
	}

	// All others seem to have been used later.
	for _, fp := range want {
		touch(t, s.packageDir(dir, "p"), fp+".20270101.use")
	}
	mustSave(t, s, one(hash(60), killed(hash(60), "T1")))
	if got := hashesOf(s, dir, "p"); len(got) != maxHashes || !slices.Contains(got, hash(60)) {
		t.Errorf("the hash that was just saved is not among the %d in %q", len(got), got)
	}
}

// TestDaily checks that a run applies the limits when it is over, but only the first one of the day (in UTC),
// and that nothing is created for that.
func TestDaily(t *testing.T) {
	dir, seed := t.TempDir(), t.TempDir()
	c := &testClock{time.Date(2026, 3, 1, 12, 0, 0, 0, time.FixedZone("east", 9*60*60))}
	old := func(dir string, i int) {
		t.Helper()
		at := c.t.Add(-31*day + time.Duration(i)*time.Second) // newer than what was removed before
		put(t, dir, at, "11111111", hash(i), true, segment{Mutants: map[string]storedEntry{"m": {Entry: killed(hash(i), "T1")}}})
	}
	step := func(name string, want []string, marks ...string) {
		t.Helper()
		s := c.open(dir, seed, "2")
		if got := hashesOf(s, dir, "p"); !slices.Equal(got, want) {
			t.Errorf("%s: package hashes %q, want %q", name, got, want)
		}
		var got []string
		for _, path := range dailyMarks(s.versionDir(dir)) {
			got = append(got, filepath.Base(path))
		}
		if !slices.Equal(got, marks) {
			t.Errorf("%s: marks %q, want %q", name, got, marks)
		}
	}
	over := func() { mustSave(t, c.open(dir, seed, "2")) }

	over()
	if got := paths(t, dir); len(got) != 1 {
		t.Errorf("without results: %q", got)
	}
	old(dir, 1)
	old(seed, 9)
	before := listTree(t, seed)
	s := c.open(dir, seed, "2")
	mustSave(t, s, Update{PkgPath: "q", Fingerprint: fpA, Entries: map[string]Entry{"m": killed(fpA, "T1")}})
	step("during the run", []string{hash(1)})
	mustSave(t, s)
	step("after the run", nil, "gc.20260301")
	old(dir, 2)
	over()
	c.add(20 * time.Hour) // 23:00 in UTC
	over()
	step("same day", []string{hash(2)}, "gc.20260301")
	if st, err := c.open(dir, seed, "2").Prune(); err != nil || st.Expired != 1 {
		t.Errorf("Prune: %+v, %v", st, err)
	}
	step("Prune on the same day", nil, "gc.20260301")
	old(dir, 3)
	touch(t, c.open(dir, "", "").versionDir(dir), "gc.x")
	c.add(time.Hour)
	over()
	step("next day", nil, "gc.20260302")

	// It stops when the time is up, and does not combine segments.
	c.add(day)
	old(dir, 4)
	s = c.open(dir, seed, "2")
	s.dailyLimit = 0
	mustSave(t, s)
	step("no time", []string{hash(4)}, "gc.20260303")
	c.add(day)
	for range compactThreshold {
		c.add(time.Second)
		s = c.open(dir, seed, "2")
		s.compactAt = 100
		mustSave(t, s, one(fpA, killed(fpA, "T1")))
	}
	over()
	step("many segments", []string{fpA}, "gc.20260304")
	if got := names(t, s, dir, ".seg"); len(got) != compactThreshold {
		t.Errorf("segments: %q", got)
	}
	if after := listTree(t, seed); !slices.Equal(before, after) {
		t.Errorf("the seed changed from %q to %q", before, after)
	}
	if _, err := os.Stat(filepath.Join(s.versionDir(dir), "gc.x")); err != nil {
		t.Errorf("a file that is not a mark: %v", err)
	}
}

// TestPrune checks what Prune removes, and that it keeps everything else, in several environments and
// packages.
func TestPrune(t *testing.T) {
	dir, seed := t.TempDir(), t.TempDir()
	c := &testClock{testStart}
	const otherEnv = "ffffffffffffffffffffffffffffffff"
	at := func(env, pkgPath string, i int, ago time.Duration) {
		t.Helper()
		now := c.t
		defer func() { c.t = now }()
		c.add(-ago)
		for _, root := range []string{dir, seed} {
			s := c.open(root, "", "1")
			s.env, s.compactAt = env, 100
			key := fmt.Sprint(ago)
			mustSave(t, s, Update{PkgPath: pkgPath, Fingerprint: hash(i), Whole: ago == 9*day, Entries: map[string]Entry{key: killed(hash(i), key)}})
		}
	}
	at(testEnv, "p", 1, 31*day)
	at(testEnv, "p", 3, 31*day) // with marks
	at(testEnv, "p", 2, 31*day)
	at(testEnv, "p", 6, 30*day+12*time.Hour) // too old, but newer than 3, which is still in use
	at(testEnv, "p", 2, 29*day)
	at(testEnv, "expired", 1, 31*day)
	at(otherEnv, "expired", 1, 31*day)
	const thirdEnv = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	for i := range compactThreshold + 1 {
		at(thirdEnv, "q", 1, time.Duration(5+i)*day)
	}
	s := c.open(dir, seed, "2")
	p := s.packageDir(dir, "p")
	touch(t, p, hash(3)+".20260110.use")
	touch(t, p, hash(3)+".20260130.use") // 30 days before 2026-03-01, and it may have been late that day
	touch(t, p, hash(4)+".20260110.use")
	for _, ago := range []time.Duration{45 * day, 46 * day} {
		touch(t, p, cutName(c.t.Add(-ago).UnixNano(), c.t.Add(-ago)))
	}
	touch(t, p, hash(5)+".20260228.use")
	hour := func(ago time.Duration) string { return fmt.Sprintf("%x.123.tmp", c.t.Add(-ago).Unix()) }
	touch(t, p, hour(2*time.Hour))
	touch(t, p, hour(50*time.Minute))
	touch(t, p, "111.tmp") // from a version without the time in the name
	touch(t, p, "222.tmp")
	touch(t, s.versionDir(dir), otherEnv[1:], "0123", hour(2*time.Hour))
	// Not from a SegmentStore of this version of the format.
	others := []string{"snapshot.json", "notes.txt", "v11/a/b/" + hash(1) + ".0000000000000001.11111111.full.seg", "v12/notes.txt",
		"v12/" + testEnv + "/x.tmp", "v12/dir/sub/main.go", "v12/dir/sub/" + hash(1) + ".seg", "v12/dir/sub/deep/" + hour(9*time.Hour)}
	for _, path := range others {
		touch(t, dir, path)
	}
	scrambleTimes(t, dir)
	for name, at := range map[string]time.Time{"111.tmp": c.t.Add(-2 * time.Hour), "222.tmp": c.t.Add(-time.Minute)} {
		if err := os.Chtimes(filepath.Join(p, name), at, at); err != nil {
			t.Fatal(err)
		}
	}

	before := listTree(t, seed)
	third := c.open(dir, "", "3")
	third.env = thirdEnv
	views := []*Package{s.Current("p", hash(2)), s.Current("p", hash(3)), third.Current("q", hash(1))}
	sizeBefore, err := s.Stats()
	if err != nil {
		t.Fatal(err)
	}
	st, err := OpenSegments(dir, seed, "").withClock(c).Prune()
	if err != nil {
		t.Fatal(err)
	}
	stats, err := s.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if want := (PruneStats{Merged: compactThreshold + 1, Compacted: 1, Expired: 3, Temporary: 3, Freed: sizeBefore.Bytes - stats.Bytes}); st != want {
		t.Errorf("Prune: %+v, want %+v", st, want)
	}
	if want := (Stats{Envs: 2, Packages: 2, Hashes: 4, Segments: 5, Bytes: stats.Bytes, Oldest: testStart.Add(-30*day - 12*time.Hour), Newest: testStart.Add(-5 * day)}); stats.Bytes == 0 || !equalStats(stats, want) {
		t.Errorf("Stats: %+v, want %+v", stats, want)
	}
	if got := []*Package{s.Current("p", hash(2)), s.Current("p", hash(3)), third.Current("q", hash(1))}; !reflect.DeepEqual(got, views) {
		t.Errorf("Current: %+v, want %+v", got, views)
	}
	if got, want := names(t, s, dir, ".use"), []string{hash(3) + ".20260130.use", hash(5) + ".20260228.use"}; !slices.Equal(got, want) {
		t.Errorf("marks %q, want %q", got, want)
	}
	if got := names(t, s, dir, ".tmp"); len(got) != 2 || !slices.Contains(got, "222.tmp") {
		t.Errorf("temporary files %q", got)
	}
	if got := names(t, s, dir, ".cut"); len(got) != 1 {
		t.Errorf("files that say what was removed: %q, want only the last one", got)
	}
	expectLeft := func(step string, dirs ...string) {
		t.Helper()
		left := paths(t, dir)
		for _, path := range others {
			if !slices.Contains(left, path) {
				t.Errorf("%s: %s was removed", step, path)
			}
		}
		for _, d := range []string{"v12/" + otherEnv, "v12/" + otherEnv[1:], "v12/" + testEnv + "/" + packageName("expired")} {
			if slices.Contains(left, d) != slices.Contains(dirs, d) {
				t.Errorf("%s: the directory %s is there: %v", step, d, slices.Contains(left, d))
			}
		}
	}
	// The seed still has old results of these packages, so the store has to remember what was removed.
	remembered := []string{"v12/" + otherEnv, "v12/" + testEnv + "/" + packageName("expired")}
	expectLeft("after Prune", remembered...)
	c.add(2 * time.Hour)
	if st, err := s.Prune(); err != nil || st != (PruneStats{Temporary: 2}) {
		t.Errorf("two hours later: %+v, %v", st, err)
	}
	expectLeft("two hours later", remembered...)
	if after := listTree(t, seed); !slices.Equal(before, after) {
		t.Errorf("the seed changed from %q to %q", before, after)
	}

	// Without limits, age does not matter.
	c.add(1000 * day)
	forever := c.open(dir, "", "2")
	forever.limits = Limits{}
	if st, err := forever.Prune(); err != nil || st != (PruneStats{}) {
		t.Errorf("without limits: %+v, %v", st, err)
	}
	expectLeft("without a seed")

	touch(t, p, hour(0))
	st, err = s.Clean()
	if err != nil || st.Removed != 4 || st.Freed != stats.Bytes || st.Temporary != 1 {
		t.Errorf("Clean: %+v, %v", st, err)
	}
	left := slices.DeleteFunc(paths(t, dir), func(path string) bool { return slices.Contains(others, path) })
	if want := []string{".", ".gitignore", "v11", "v11/a", "v11/a/b", "v12", "v12/" + testEnv, "v12/dir", "v12/dir/sub", "v12/dir/sub/deep"}; !slices.Equal(left, want) {
		t.Errorf("Clean left %q, want %q", left, want)
	}
}

func equalStats(a, b Stats) bool {
	// A segment can be some nanoseconds newer than the clock (Save).
	same := a.Oldest.Truncate(time.Second).Equal(b.Oldest) && a.Newest.Truncate(time.Second).Equal(b.Newest)
	a.Oldest, a.Newest, b.Oldest, b.Newest = time.Time{}, time.Time{}, time.Time{}, time.Time{}
	return same && a == b
}

// withClock makes s use the clock c.
func (s *SegmentStore) withClock(c *testClock) *SegmentStore {
	s.now = func() time.Time { return c.t }
	return s
}

// TestPruneMaxBytes checks that Prune removes the results that were not used for the longest time in any
// package until the rest is within the limit, and that older results of a package go first even if they were
// used later.
func TestPruneMaxBytes(t *testing.T) {
	dir := t.TempDir()
	c := &testClock{testStart}
	pkgs := []string{"p", "q", "r"}
	for i := range 6 {
		c.add(time.Hour)
		mustSave(t, c.open(dir, "", "1"), Update{PkgPath: pkgs[i%3], Fingerprint: hash(i), Entries: map[string]Entry{"m": killed(hash(i), "T1")}})
	}
	c.add(5 * day)
	c.open(dir, "", "1").Reused("p", hash(0))
	scrambleTimes(t, dir)
	s := c.open(dir, "", "2")
	left := func() (out []string) {
		for _, pkg := range pkgs {
			out = append(out, hashesOf(s, dir, pkg)...)
		}
		slices.Sort(out)
		return out
	}
	prune := func(maxBytes int64, evicted int, want ...string) {
		t.Helper()
		s.limits.MaxBytes = maxBytes
		st, err := s.Prune()
		if err != nil || st.Evicted != evicted || (st.Freed > 0) != (evicted > 0) {
			t.Errorf("limit %d: %+v, %v; want %d removed", maxBytes, st, err, evicted)
		}
		if got := left(); !slices.Equal(got, want) {
			t.Errorf("limit %d: left %q, want %q", maxBytes, got, want)
		}
	}
	all, err := s.Stats()
	if err != nil || all.Hashes != 6 {
		t.Fatalf("Stats: %+v, %v", all, err)
	}
	prune(all.Bytes, 0, left()...)
	prune(all.Bytes-1, 1, hash(0), hash(2), hash(3), hash(4), hash(5))
	prune(all.Bytes/2, 2, hash(0), hash(3), hash(5))
	if _, err := os.Stat(s.packageDir(dir, "p")); err != nil {
		t.Errorf("the directory of a package with results: %v", err)
	}
	prune(1, 3)
	c.add(2 * time.Hour) // until then, another process could be combining what was removed
	prune(1, 0)
	if got := paths(t, dir); !slices.Equal(got, []string{".", ".gitignore", "v12"}) {
		t.Errorf("nothing left: %q", got)
	}
	prune(1, 0)

	// Nothing is created where there is nothing.
	missing := filepath.Join(dir, "missing")
	s = c.open(missing, "", "2")
	if st, err := s.Prune(); err != nil || st != (PruneStats{}) {
		t.Errorf("Prune of a missing directory: %+v, %v", st, err)
	}
	if st, err := s.Clean(); err != nil || st != (PruneStats{}) {
		t.Errorf("Clean of a missing directory: %+v, %v", st, err)
	}
	if st, err := s.Stats(); err != nil || st != (Stats{}) {
		t.Errorf("Stats of a missing directory: %+v, %v", st, err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("the missing directory: %v", err)
	}
}

// TestTmpNames checks that the age of a temporary file is that in its name.
func TestTmpNames(t *testing.T) {
	dir := t.TempDir()
	f, err := os.CreateTemp(dir, tmpPattern(testStart))
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	scrambleTimes(t, dir)
	for after, want := range map[time.Duration]bool{-day: false, 0: false, tmpLimit: false, tmpLimit + time.Second: true} {
		if got := stale(f.Name(), testStart.Add(after)); got != want {
			t.Errorf("after %v: stale = %v, want %v", after, got, want)
		}
	}
	if stale(filepath.Join(dir, "gone.tmp"), testStart) {
		t.Error("a missing file is stale")
	}
}
