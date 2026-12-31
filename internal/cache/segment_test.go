package cache

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	testEnv = "00112233445566778899aabbccddeeff"
	fpA     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	fpB     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

var testStart = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

// testClock is a clock that the stores of a test share. It only moves when the test says so.
type testClock struct{ t time.Time }

func (c *testClock) add(d time.Duration) { c.t = c.t.Add(d) }

// open returns a store with the clock c and the given digit repeated as its writer.
func (c *testClock) open(dir, seedDir, writer string) *SegmentStore {
	s := OpenSegments(dir, seedDir, testEnv)
	s.now = func() time.Time { return c.t }
	s.writer = strings.Repeat(writer, 8)
	return s
}

// save moves the clock and saves u with a new store, as a run that looked up nothing does.
func (c *testClock) save(t *testing.T, dir, writer string, u Update) {
	t.Helper()
	c.add(time.Second)
	mustSave(t, c.open(dir, "", writer), u)
}

func mustSave(t *testing.T, s *SegmentStore, updates ...Update) {
	t.Helper()
	if err := s.Save(updates...); err != nil {
		t.Fatal(err)
	}
}

func survived(fp string, unchecked ...string) Entry {
	return Entry{Fingerprint: fp, ScopeHash: "s", Status: "Survived", Tests: []string{"T1", "T2"}, Unchecked: unchecked}
}

func killed(fp, by string) Entry {
	return Entry{Fingerprint: fp, ScopeHash: "s", Status: "Killed", Tests: []string{by}, KilledBy: by}
}

// one returns an update of the package p with one entry, the mutant m.
func one(fp string, e Entry) Update {
	return Update{PkgPath: "p", Fingerprint: fp, Entries: map[string]Entry{"m": e}}
}

func expectEntries(t *testing.T, step string, got *Package, want map[string]Entry) {
	t.Helper()
	switch {
	case got == nil && want != nil:
		t.Errorf("%s: nothing, want %+v", step, want)
	case got != nil && !reflect.DeepEqual(got.Mutants, want):
		t.Errorf("%s: %+v, want %+v", step, got.Mutants, want)
	}
}

// listTree returns the paths of everything in dir, and the sizes and modification times of the files.
// Windows may update the time of a directory some time after the change.
func listTree(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		line := filepath.ToSlash(rel)
		if !d.IsDir() {
			line = fmt.Sprintf("%s %d %v", line, fi.Size(), fi.ModTime())
		}
		out = append(out, line)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// names returns the names of the files of the package p in dir that end with suffix.
func names(t *testing.T, s *SegmentStore, dir, suffix string) []string {
	t.Helper()
	entries, err := os.ReadDir(s.packageDir(dir, "p"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), suffix) {
			out = append(out, e.Name())
		}
	}
	return out
}

// TestSegmentStore checks the layout on disk, that entries come back as they were saved, and that an
// update holds nothing but its own entries.
func TestSegmentStore(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sub")
	c := &testClock{testStart}
	s := c.open(dir, "", "1")
	if s.Current("p", fpA) != nil || s.Previous("p", fpA) != nil || s.Candidates("p", fpA) != nil {
		t.Error("an empty store has a package")
	}
	mustSave(t, s)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the directory exists before there is anything to save: %v", err)
	}

	full := Entry{
		Fingerprint: fpA, ScopeHash: "s", Status: "Timeout", Tests: []string{"T1"}, AllTests: true, KilledBy: "T1", KilledBySub: "T1/x",
		TestHashes: map[string]string{"T1": "h"}, Reason: "r", Limit: 1, DefaultLimit: 2, Took: 3, CPU: 4, HitLimit: true, Narrowed: true,
		Uninfected: true, NoInfection: true, Together: []string{"p"}, Unchecked: []string{"T1"}, Retried: []string{"p.T1"},
	}
	for i := range reflect.TypeFor[Entry]().NumField() {
		if reflect.ValueOf(full).Field(i).IsZero() {
			t.Errorf("the test does not set Entry.%s", reflect.TypeFor[Entry]().Field(i).Name)
		}
	}
	unstamped := survived("")
	mustSave(t, s, Update{PkgPath: "p", Fingerprint: fpA, Entries: map[string]Entry{"full": full, "unstamped": unstamped}, Whole: true, Warnings: []string{"old"}})
	at := testStart.UnixNano()
	want := []string{fmt.Sprintf("%s.%016x.11111111.full.seg", fpA, at)}
	if got := names(t, s, dir, ""); !slices.Equal(got, want) {
		t.Errorf("files %q, want %q", got, want)
	}
	pkgDir := s.packageDir(dir, "p")
	if rel, _ := filepath.Rel(dir, pkgDir); filepath.Dir(rel) != filepath.Join("v13", testEnv) || len(filepath.Base(rel)) != 16 {
		t.Errorf("directory of the package: %s", rel)
	}
	if b, err := os.ReadFile(filepath.Join(dir, ".gitignore")); err != nil || string(b) != "# gomutator cache.\n*\n" {
		t.Errorf(".gitignore: %q, %v", b, err)
	}

	const edited = "edited by the user\n"
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}

	c.add(time.Second)
	s = c.open(dir, "", "2")
	expectEntries(t, "Current", s.Current("p", fpA), map[string]Entry{"full": full, "unstamped": unstamped})
	mustSave(t, s, Update{PkgPath: "p", Fingerprint: fpA, Entries: map[string]Entry{"new": killed(fpA, "T1")}, Warnings: []string{"new"}})
	if b, err := os.ReadFile(filepath.Join(dir, ".gitignore")); err != nil || string(b) != edited {
		t.Errorf("an existing .gitignore: %q, %v", b, err)
	}
	if got := names(t, s, dir, ".part.seg"); len(got) != 1 {
		t.Errorf("segments of a part of the package: %q", got)
	}
	expectEntries(t, "Current after a partial update", s.Current("p", fpA), map[string]Entry{"full": full, "unstamped": unstamped, "new": killed(fpA, "T1")})
	if got := s.Current("p", fpA).Warnings; !slices.Equal(got, []string{"new"}) {
		t.Errorf("warnings %q", got)
	}
	segs, _, _, _ := s.load("p", func(files []segmentFile, read readFunc) []loadedSegment { return chooseFP(files, fpA, read) })
	if len(segs) != 2 || len(segs[0].seg.Mutants) != 1 {
		t.Errorf("the partial update has more than its own entry: %+v", segs)
	}

	if s.Current("p", fpB) != nil || s.Current("q", fpA) != nil {
		t.Error("Current found results of another hash or package")
	}
	if got := OpenSegments(dir, "", fpB).Previous("p", fpA); got != nil {
		t.Errorf("another environment: %+v", got)
	}
	if err := s.Save(Update{PkgPath: "p", Fingerprint: "../x"}); err == nil {
		t.Error("Save accepted an invalid package hash")
	}
}

// TestSegmentTimes checks that updates get increasing times when the clock stands still, and that an
// update wins over what was there before even if the clock was set back.
func TestSegmentTimes(t *testing.T) {
	dir := t.TempDir()
	c := &testClock{testStart}
	s := c.open(dir, "", "9")
	for i := range compactThreshold - 1 {
		mustSave(t, s, one(fpA, killed(fpA, fmt.Sprint("T", i))))
	}
	if got := names(t, s, dir, ".seg"); len(got) != compactThreshold-1 {
		t.Errorf("segments: %q", got)
	}
	expectEntries(t, "clock stands still", s.Current("p", fpA), map[string]Entry{"m": killed(fpA, "T3")})
	c.add(-time.Hour)
	mustSave(t, c.open(dir, "", "1"), one(fpA, killed(fpA, "T5")))
	expectEntries(t, "clock set back", s.Current("p", fpA), map[string]Entry{"m": killed(fpA, "T5")})
}

// TestMergeOrder checks that merging does not depend on the order of the segments, on reading one twice,
// or on combining some of them first.
func TestMergeOrder(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 200 {
		var segs []loadedSegment
		for i := range 8 {
			// Few different times, so that writers have to break ties.
			f := segmentFile{path: fmt.Sprint(i), fp: []string{fpA, fpB}[r.IntN(2)], at: r.Int64N(4), writer: fmt.Sprintf("%08x", i), seed: r.IntN(2) == 0}
			seg := &segment{FP: f.fp, At: f.at, Writer: f.writer, Warnings: []string{f.path}, Mutants: map[string]storedEntry{}}
			for _, key := range []string{"a", "b", "c"} {
				e := killed(f.fp, f.path)
				if r.IntN(2) == 0 {
					e = survived(f.fp, f.path)
				}
				e.ScopeHash = fmt.Sprint(r.IntN(2))
				if r.IntN(4) > 0 {
					seg.Mutants[key] = storedEntry{Entry: e, At: f.at}
				}
			}
			segs = append(segs, loadedSegment{file: f, seg: seg})
		}
		current, views := mergePackage(segs, fpA), candidates(segs)
		for range 10 {
			shuffled := append(slices.Clone(segs), segs[r.IntN(len(segs))])
			r.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
			if got := mergePackage(shuffled, fpA); !reflect.DeepEqual(got, current) {
				t.Fatalf("mergePackage depends on the order: %+v and %+v", got, current)
			}
			if got := candidates(shuffled); !reflect.DeepEqual(got, views) {
				t.Fatalf("candidates depends on the order: %+v and %+v", got, views)
			}
		}
	}

	// Combining: each entry keeps its time and writer, so the groups do not matter.
	var segs []loadedSegment
	for i := range 6 {
		f := segmentFile{path: fmt.Sprint(i), fp: fpA, at: int64(i), writer: fmt.Sprintf("%08x", 9-i)}
		seg := &segment{Mutants: map[string]storedEntry{}}
		for j, key := range []string{"a", "b", "c"} {
			if (i+j)%3 != 0 {
				seg.Mutants[key] = storedEntry{Entry: killed(fpA, f.path), At: f.at}
			}
		}
		segs = append(segs, loadedSegment{file: f, seg: seg})
	}
	combined := func(segs ...loadedSegment) loadedSegment {
		seg, ok := combine(segs)
		if !ok {
			t.Fatal("the segments cannot be combined")
		}
		return loadedSegment{file: segmentFile{fp: fpA, at: seg.At, writer: seg.Writer}, seg: seg}
	}
	want := candidates(segs)
	for i := 1; i < len(segs); i++ {
		got := candidates([]loadedSegment{combined(segs[i:]...), combined(segs[:i]...)})
		if !reflect.DeepEqual(got, want) {
			t.Errorf("combining the first %d: %+v, want %+v", i, got, want)
		}
	}
}

// TestSegmentInvalid checks that files that are not valid segments are ignored, and that they do not use
// up the number of segments that stage 2 reads.
func TestSegmentInvalid(t *testing.T) {
	c := &testClock{testStart}
	pack := func(b []byte) []byte {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		zw.Write(b)
		zw.Close()
		return buf.Bytes()
	}
	header := func(change func(*segment)) func([]byte, segment) []byte {
		return func(_ []byte, seg segment) []byte {
			change(&seg)
			b, err := json.Marshal(seg)
			if err != nil {
				t.Fatal(err)
			}
			return pack(b)
		}
	}
	for name, corrupt := range map[string]func(valid []byte, seg segment) []byte{
		"empty":        func([]byte, segment) []byte { return nil },
		"not gzip":     func([]byte, segment) []byte { return []byte("{}") },
		"truncated":    func(valid []byte, _ segment) []byte { return valid[:len(valid)-9] },
		"checksum":     func(valid []byte, _ segment) []byte { valid[len(valid)-8] ^= 1; return valid },
		"invalid JSON": func([]byte, segment) []byte { return pack([]byte(`{"Format":11,`)) },
		"format":       header(func(s *segment) { s.Format++ }),
		"environment":  header(func(s *segment) { s.Env = fpB }),
		"package":      header(func(s *segment) { s.Pkg = "q" }),
		"package hash": header(func(s *segment) { s.FP = fpA }),
		"time":         header(func(s *segment) { s.At++ }),
		"writer":       header(func(s *segment) { s.Writer = "0" }),
		"kind":         header(func(s *segment) { s.Whole = false }),
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			u := one(fpA, killed(fpA, "valid"))
			u.Whole = true
			c.save(t, dir, "1", u)
			for range maxWhole + 1 {
				c.add(time.Second)
				s := c.open(dir, "", "2")
				s.compactAt = maxWhole + 2
				mustSave(t, s, Update{PkgPath: "p", Fingerprint: fpB, Whole: true, Entries: map[string]Entry{"m": killed(fpB, "invalid"), "n": killed(fpB, "invalid")}})
			}
			s := c.open(dir, "", "3")
			for _, f := range listed(t, s) {
				if f.fp == fpA {
					continue
				}
				b, err := os.ReadFile(f.path)
				if err != nil {
					t.Fatal(err)
				}
				file, _ := os.Open(f.path)
				l, err := s.decode(file, f, "p", -1)
				file.Close()
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(f.path, corrupt(b, *l.seg), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want := map[string]Entry{"m": killed(fpA, "valid")}
			expectEntries(t, "Current", s.Current("p", fpA), want)
			expectEntries(t, "Previous", s.Previous("p", fpA), want)
			if s.Current("p", fpB) != nil {
				t.Error("Current is not nil without a valid segment")
			}
			expectEntries(t, "Previous of the invalid hash", s.Previous("p", fpB), want)
			if got := s.Candidates("p", fpB); len(got) != 1 || got[0].FP != fpA {
				t.Errorf("Candidates: %+v", got)
			}
			mustSave(t, s, one(fpB, survived(fpB)))
			expectEntries(t, "saved next to invalid ones", s.Current("p", fpB), map[string]Entry{"m": survived(fpB)})
		})
	}
}

func TestParseSegmentName(t *testing.T) {
	name := segmentName(fpA, 0x123, "0123abcd", true)
	f, ok := parseSegmentName(name)
	if want := (segmentFile{fp: fpA, at: 0x123, writer: "0123abcd", whole: true}); !ok || f != want {
		t.Errorf("%s: %+v, %v", name, f, ok)
	}
	for _, name := range []string{
		"", ".gitignore", "123.tmp", name + ".tmp", fpA + ".20260301.use",
		".0000000000000123.0123abcd.full.seg", "a.123.0123abcd.full.seg", "a.+000000000000123.0123abcd.full.seg",
		"a.0000000000000123.0123abc.full.seg", "a.0000000000000123.0123ABCD.full.seg", "A.0000000000000123.0123abcd.full.seg",
		"a.ffffffffffffffff.0123abcd.full.seg", "a.7fffffffffffffff.0123abcd.full.seg", "a.0000000000000123.0123abcd.half.seg", "a.b.0000000000000123.0123abcd.full.seg",
	} {
		if f, ok := parseSegmentName(name); ok {
			t.Errorf("%q is a segment: %+v", name, f)
		}
	}
}

// TestSegmentStage2Limits checks which segments stage 2 reads.
func TestSegmentStage2Limits(t *testing.T) {
	dir := t.TempDir()
	c := &testClock{testStart}
	hash := func(i int) string { return fmt.Sprintf("%032x", i) }
	save := func(i int, whole bool, keys ...string) {
		t.Helper()
		u := Update{PkgPath: "p", Fingerprint: hash(i), Whole: whole, Entries: map[string]Entry{}}
		for _, k := range keys {
			u.Entries[k] = killed(hash(i), "T1")
		}
		c.save(t, dir, "1", u)
	}
	save(0, false, "oldest part")
	save(1, true, "old", "both")
	for i := 2; i < 22; i++ {
		save(i, false, fmt.Sprint("part", i), "both")
	}
	s := c.open(dir, "", "2")
	p := s.Previous("p", fpA)
	if len(p.Mutants) != 1+maxPart || p.Mutants["both"].Fingerprint != hash(21) {
		t.Errorf("one whole update and 20 newer partial ones: %+v", p.Mutants)
	}
	if got := s.Candidates("p", fpA); len(got) != maxPart || got[0].FP != hash(21) || got[maxPart-1].FP != hash(10) {
		t.Errorf("candidates: %+v", got)
	}
	// The current hash does not count, and is preferred, but not if it is older than what is left out.
	if p = s.Previous("p", hash(10)); len(p.Mutants) != 2+maxPart || p.Mutants["both"].Fingerprint != hash(10) {
		t.Errorf("Previous with the oldest hash that is read: %+v", p.Mutants)
	}
	if p = s.Previous("p", hash(1)); len(p.Mutants) != 1+maxPart || p.Mutants["both"].Fingerprint != hash(21) {
		t.Errorf("Previous with an old hash: %+v", p.Mutants)
	}

	for i := 22; i < 28; i++ {
		save(i, true, fmt.Sprint("whole", i))
	}
	p = s.Previous("p", fpA)
	if len(p.Mutants) != maxWhole || p.Mutants["whole24"].Status == "" || p.Mutants["whole23"].Status != "" {
		t.Errorf("more whole updates: %+v", p.Mutants)
	}
	// Too little room for anything but what does not count.
	s.maxBytes = 10
	expectEntries(t, "size limit", s.Previous("p", hash(26)), map[string]Entry{
		"whole27": killed(hash(27), "T1"), "whole26": killed(hash(26), "T1"),
	})
}

// TestSegmentStage2Baseline checks that stage 2 reads the newest usable segment of a whole package, even if
// newer ones are broken and there is no room for it, unless a newer one that has no room is left out.
func TestSegmentStage2Baseline(t *testing.T) {
	dir := t.TempDir()
	c := &testClock{testStart}
	hash := func(i int) string { return fmt.Sprintf("%032x", i) }
	save := func(i int, whole bool, key string) {
		t.Helper()
		c.save(t, dir, "1", Update{PkgPath: "p", Fingerprint: hash(i), Whole: whole, Entries: map[string]Entry{key: killed(hash(i), "T1")}})
	}
	s := c.open(dir, "", "2")
	damage := func(i int) {
		t.Helper()
		for _, f := range listed(t, s) {
			if f.fp == hash(i) {
				if err := os.WriteFile(f.path, []byte("broken"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	save(0, true, "older")
	save(1, true, "baseline")
	save(2, true, "broken")
	save(3, false, "part")
	save(4, true, "broken")
	damage(2)
	damage(4)
	baseline, part := killed(hash(1), "T1"), killed(hash(3), "T1")
	var size int64
	for _, l := range readUsable(t, s) {
		if l.file.fp == hash(3) {
			size = l.size
		}
	}
	s.maxBytes = size
	expectEntries(t, "room for the newer one", s.Previous("p", fpA), map[string]Entry{"baseline": baseline, "part": part})
	expectEntries(t, "broken segment with the current hash", s.Previous("p", hash(4)), map[string]Entry{"baseline": baseline, "part": part})
	s.maxBytes = size - 1
	expectEntries(t, "no room for the newer one", s.Previous("p", fpA), nil)
	expectEntries(t, "newer one with the current hash", s.Previous("p", hash(3)), map[string]Entry{"baseline": baseline, "part": part})
	s.maxBytes = 10_000
	expectEntries(t, "enough room", s.Previous("p", fpA), map[string]Entry{"baseline": baseline, "part": part, "older": killed(hash(0), "T1")})
	damage(0)
	damage(1)
	expectEntries(t, "all broken", s.Previous("p", fpA), map[string]Entry{"part": part})
}

// TestSegmentFileLimit checks that a segment that expands to more than the limit for one file is ignored
// without uncompressing all of it.
func TestSegmentFileLimit(t *testing.T) {
	dir := t.TempDir()
	c := &testClock{testStart}
	c.save(t, dir, "1", one(fpA, survived(fpA)))
	u := one(fpA, survived(fpA, "T1"))
	u.Whole = true
	c.save(t, dir, "2", u)
	s := c.open(dir, "", "3")

	// Spaces after the JSON value do not matter, so the segment is valid apart from its size.
	const limit, expanded = 64 << 10, 64 << 20
	f := listed(t, s)[0]
	file, err := os.Open(f.path)
	if err != nil {
		t.Fatal(err)
	}
	l, err := s.decode(file, f, "p", -1)
	file.Close()
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(l.seg)
	if err != nil {
		t.Fatal(err)
	}
	pad := func(size int) {
		t.Helper()
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		zw.Write(b)
		zw.Write(bytes.Repeat([]byte(" "), size-len(b)))
		zw.Close()
		if err := os.WriteFile(f.path, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	s.maxFileBytes = limit
	pad(limit)
	expectEntries(t, "as large as allowed", s.Current("p", fpA), u.Entries)
	pad(limit + 1)
	expectEntries(t, "one byte more", s.Current("p", fpA), map[string]Entry{"m": survived(fpA)})

	pad(expanded)
	s = c.open(dir, "", "3")
	s.maxFileBytes = limit
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	// Save looks at both segments, because nothing has been looked up.
	mustSave(t, s, Update{PkgPath: "p", Fingerprint: fpB, Entries: map[string]Entry{"m": survived(fpB)}})
	current, previous := s.Current("p", fpA), s.Previous("p", fpA)
	views := s.Candidates("p", "cc")
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > expanded/4 {
		t.Errorf("allocated %d bytes", got)
	}
	want := map[string]Entry{"m": survived(fpA)}
	expectEntries(t, "Current", current, want)
	expectEntries(t, "Previous", previous, want)
	if len(views) != 2 || views[1].Mutants["m"].Unchecked != nil {
		t.Errorf("Candidates: %+v", views)
	}
	expectEntries(t, "saved", s.Current("p", fpB), map[string]Entry{"m": survived(fpB)})
}

// TestSegmentReused checks when Reused leaves a mark.
func TestSegmentReused(t *testing.T) {
	seed, dir := t.TempDir(), t.TempDir()
	c := &testClock{testStart}
	c.save(t, seed, "1", one(fpA, killed(fpA, "T1")))
	before := listTree(t, seed)
	const day = 24 * time.Hour
	step := func(name string, after time.Duration, want ...string) {
		t.Helper()
		c.add(after)
		s := c.open(dir, seed, "2")
		s.Reused("p", fpA)
		s.Reused("p", fpA)
		for i, w := range want {
			want[i] = fpA + "." + w + ".use"
		}
		if got := names(t, s, dir, ".use"); !slices.Equal(got, want) {
			t.Errorf("%s: marks %q, want %q", name, got, want)
		}
	}
	step("only in the seed", 0, "20260301")
	step("two days later", 2*day, "20260301")
	step("three days later", day, "20260301", "20260304")
	c.save(t, dir, "1", one(fpA, killed(fpA, "T1")))
	c.save(t, dir, "1", one(fpB, killed(fpB, "T1")))
	c.add(-10 * time.Second)
	step("saved two days ago", 2*day, "20260301", "20260304")
	c.save(t, dir, "1", one(fpB, killed(fpB, "T1")))
	step("saved more than three days ago", 5*day, "20260301", "20260304", "20260311")
	if b, err := os.ReadFile(filepath.Join(dir, ".gitignore")); err != nil || len(b) == 0 {
		t.Errorf(".gitignore: %q, %v", b, err)
	}
	if after := listTree(t, seed); !slices.Equal(before, after) {
		t.Errorf("the seed changed from %q to %q", before, after)
	}
	c.open(dir, "", "2").Reused("p", "../../x")
	if got := names(t, c.open(dir, "", "2"), dir, ".use"); len(got) != 3 {
		t.Errorf("a mark for an invalid hash: %q", got)
	}
}

// TestSegmentSeed checks that the seed is read together with the store's own directory and never written.
func TestSegmentSeed(t *testing.T) {
	seed, dir := t.TempDir(), t.TempDir()
	c := &testClock{testStart}
	add := func(dir, key string, e Entry) {
		t.Helper()
		c.save(t, dir, "1", Update{PkgPath: "p", Fingerprint: fpA, Entries: map[string]Entry{key: e}})
	}
	add(seed, "seed", killed(fpA, "T1"))
	add(dir, "newer in seed", killed(fpA, "T1"))
	add(seed, "newer in seed", killed(fpA, "T2"))
	add(seed, "newer in own", killed(fpA, "T1"))
	add(dir, "newer in own", killed(fpA, "T2"))
	before := listTree(t, seed)
	want := map[string]Entry{"seed": killed(fpA, "T1"), "newer in seed": killed(fpA, "T2"), "newer in own": killed(fpA, "T2")}
	s := c.open(dir, seed, "2")
	expectEntries(t, "Current", s.Current("p", fpA), want)
	expectEntries(t, "Previous", s.Previous("p", fpB), want)
	views := s.Candidates("p", fpB)
	if len(views) != 1 || !views[0].Mutants["seed"].Seed || !views[0].Mutants["newer in seed"].Seed || views[0].Mutants["newer in own"].Seed {
		t.Errorf("Candidates: %+v", views)
	}
	s.Reused("p", fpA)
	s.Reused("only in the store's own", fpA)
	mustSave(t, s, one(fpB, survived(fpB)), Update{PkgPath: "q", Fingerprint: fpB, Entries: map[string]Entry{"m": survived(fpB)}})
	if after := listTree(t, seed); !slices.Equal(before, after) {
		t.Errorf("the seed changed from %q to %q", before, after)
	}

	// A seed that does not exist is not created, and a copy of the store's own segments does not count
	// as the seed.
	missing := filepath.Join(t.TempDir(), "missing")
	s = c.open(dir, missing, "2")
	mustSave(t, s, one(fpA, survived(fpA)))
	s.Current("p", fpA)
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("the missing seed: %v", err)
	}
	for _, f := range listed(t, c.open(dir, dir, "2")) {
		if f.seed {
			t.Errorf("%s is from the seed", f.path)
		}
	}
}

// TestSegmentSeedUnchecked checks that only the store's own directory can settle an Unchecked entry in it.
func TestSegmentSeedUnchecked(t *testing.T) {
	seed, dir := t.TempDir(), t.TempDir()
	c := &testClock{testStart}
	s := c.open(dir, seed, "9")
	expect := func(step, fp string, current, previous Entry) {
		t.Helper()
		if p := s.Current("p", fp); p == nil && current.Status != "" || p != nil && !reflect.DeepEqual(p.Mutants["m"], current) {
			t.Errorf("%s: Current is %+v, want %+v", step, p, current)
		}
		if p := s.Previous("p", fp); p == nil || !reflect.DeepEqual(p.Mutants["m"], previous) {
			t.Errorf("%s: Previous is %+v, want %+v", step, p, previous)
		}
	}
	doubt := survived(fpA, "T1")
	c.save(t, dir, "1", one(fpA, doubt))
	c.save(t, seed, "1", one(fpA, survived(fpA)))
	// The lookups return the newer result of the seed, but always with the doubt.
	expectDoubt := func(step, fp string) {
		t.Helper()
		entries := EntriesOf(s.Candidates("p", "cc"), "m")
		i := slices.IndexFunc(entries, func(e CandidateEntry) bool { return e.Fingerprint == fp && e.Seed && len(e.Unchecked) == 0 })
		if i < 0 {
			t.Fatalf("%s: Candidates does not return the result of the seed: %+v", step, entries)
		}
		if got := entries[i].Doubtful(entries); !slices.Equal(got, []string{"T1"}) {
			t.Errorf("%s: Candidates has doubts about %q", step, got)
		}
		if !slices.ContainsFunc(entries, func(e CandidateEntry) bool {
			return !e.Seed && !e.Replaced && slices.Equal(e.Unchecked, []string{"T1"})
		}) {
			t.Errorf("%s: Candidates does not return the doubt as the newest entry of the store's own directory: %+v", step, entries)
		}
	}
	expect("newer in the seed", fpA, doubt, doubt)
	expectDoubt("newer in the seed", fpA)
	c.save(t, seed, "1", one(fpB, survived(fpB)))
	expect("other hash in the seed", fpB, survived(fpB, "T1"), survived(fpB, "T1"))
	expectDoubt("other hash in the seed", fpB)
	expect("newest of any hash", "cc", Entry{}, survived(fpB, "T1"))
	c.save(t, seed, "1", one(fpA, killed(fpA, "T1")))
	expect("newer Killed in the seed", fpA, killed(fpA, "T1"), killed(fpA, "T1"))
	c.save(t, seed, "1", one(fpA, survived(fpA)))
	expect("newer in the seed again", fpA, doubt, doubt)
	other := survived(fpB)
	other.ScopeHash = "changed"
	c.save(t, seed, "1", one(fpB, other))
	expect("changed code in the seed", fpB, other, other)

	mustSave(t, s, one(fpA, survived(fpA)))
	expect("settled in the store's own directory", fpA, survived(fpA), survived(fpA))
	c.add(time.Second)
	c.save(t, seed, "1", one(fpA, killed(fpA, "T1")))
	expect("the seed counts again", fpA, killed(fpA, "T1"), killed(fpA, "T1"))
	c.save(t, seed, "1", one(fpA, doubt))
	expect("Unchecked in the seed", fpA, doubt, doubt)
}

// TestSegmentCarryOver checks that Save adds doubts that other runs saved since the lookup.
func TestSegmentCarryOver(t *testing.T) {
	type env struct {
		c         *testClock
		s         *SegmentStore
		dir, seed string
	}
	other := func(e Entry) func(*testing.T, env) {
		return func(t *testing.T, v env) { v.c.save(t, v.dir, "1", one(fpA, e)) }
	}
	changed := survived(fpA, "T1")
	changed.ScopeHash = "changed"
	all := survived(fpA)
	all.Tests, all.AllTests = nil, true
	for _, tt := range []struct {
		name          string
		before, since func(*testing.T, env)
		entry         Entry
		quiet         []string
		want          []string
	}{
		{name: "nothing", entry: survived(fpA)},
		{name: "own directory", since: other(survived(fpA, "T2", "T1")), entry: survived(fpA), want: []string{"T1", "T2"}},
		{name: "seed", since: func(t *testing.T, v env) { v.c.save(t, v.seed, "1", one(fpA, survived(fpA, "T1"))) }, entry: survived(fpA), want: []string{"T1"}},
		{name: "other hash", since: func(t *testing.T, v env) { v.c.save(t, v.dir, "1", one(fpB, survived(fpB, "T1"))) }, entry: survived(fpA), want: []string{"T1"}},
		{name: "two runs", since: func(t *testing.T, v env) {
			v.c.save(t, v.dir, "1", one(fpA, survived(fpA, "T1")))
			v.c.save(t, v.seed, "2", one(fpA, survived(fpA, "T1", "T2")))
		}, entry: survived(fpA), want: []string{"T1", "T2"}},
		{name: "clock behind", since: func(t *testing.T, v env) {
			v.c.add(-time.Hour)
			v.c.save(t, v.seed, "1", one(fpA, survived(fpA, "T1")))
		}, entry: survived(fpA), want: []string{"T1"}},
		{name: "confirmed", since: other(survived(fpA, "T1", "T2")), entry: survived(fpA), quiet: []string{"T1"}, want: []string{"T2"}},
		{name: "all confirmed", since: other(survived(fpA, "T1")), entry: survived(fpA), quiet: []string{"T1"}},
		{name: "seen", before: other(survived(fpA, "T1")), entry: survived(fpA)},
		{name: "test not used", since: other(survived(fpA, "T3")), entry: survived(fpA)},
		{name: "all tests", since: other(survived(fpA, "T3")), entry: all, want: []string{"T3"}},
		{name: "changed code", since: other(changed), entry: survived(fpA)},
		{name: "killed", since: other(survived(fpA, "T1")), entry: killed(fpA, "T1")},
		{name: "own doubts", since: other(survived(fpA, "T1")), entry: survived(fpA, "T2"), want: []string{"T2"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v := env{c: &testClock{testStart}, dir: t.TempDir(), seed: t.TempDir()}
			v.s = v.c.open(v.dir, v.seed, "9")
			// There is always a segment with another hash, so that Current alone does not see all.
			v.c.save(t, v.dir, "1", one(fpB, killed(fpB, "T1")))
			if tt.before != nil {
				tt.before(t, v)
			}
			v.s.Current("p", fpA)
			v.s.Previous("p", fpA)
			if tt.since != nil {
				tt.since(t, v)
			}
			u := one(fpA, tt.entry)
			if tt.quiet != nil {
				u.QuietTests = map[string][]string{"m": tt.quiet}
			}
			want := tt.entry
			want.Unchecked = tt.want
			// The second time, the caller still has not seen what the others saved.
			for _, step := range []string{"first save", "second save"} {
				mustSave(t, v.s, u)
				expectEntries(t, step, v.c.open(v.dir, "", "8").Current("p", fpA), map[string]Entry{"m": want})
			}
			if !reflect.DeepEqual(u.Entries["m"], tt.entry) {
				t.Errorf("Save changed the update to %+v", u.Entries["m"])
			}
		})
	}

	// What the store itself saved is no news, and without a lookup everything is.
	c := &testClock{testStart}
	dir := t.TempDir()
	s := c.open(dir, "", "1")
	mustSave(t, s, one(fpA, survived(fpA, "T1")))
	mustSave(t, s, one(fpA, survived(fpA)))
	expectEntries(t, "own segment", s.Current("p", fpA), map[string]Entry{"m": survived(fpA)})
	c.save(t, dir, "2", one(fpA, survived(fpA)))
	expectEntries(t, "no lookup", s.Current("p", fpA), map[string]Entry{"m": survived(fpA, "T1")})
}

// TestSegmentCoexist checks that the results of two states of the code do not replace each other.
func TestSegmentCoexist(t *testing.T) {
	dir := t.TempDir()
	c := &testClock{testStart}
	state := func(fp, test string) Update {
		u := Update{PkgPath: "p", Fingerprint: fp, Whole: true, Warnings: []string{fp}, Entries: map[string]Entry{}}
		for i := range 10 {
			u.Entries[fmt.Sprint(i)] = killed(fp, test)
		}
		return u
	}
	a, b := state(fpA, "TA"), state(fpB, "TB")
	expect := func(step string, u Update) {
		t.Helper()
		want := &Package{Mutants: u.Entries, Warnings: u.Warnings}
		s := c.open(dir, "", "3")
		if got := s.Current("p", u.Fingerprint); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: Current is %+v, want %+v", step, got, want)
		}
		if got := s.Previous("p", u.Fingerprint); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: Previous is %+v, want %+v", step, got, want)
		}
	}
	c.save(t, dir, "1", a)
	expect("A", a)
	expectEntries(t, "B before it is saved", c.open(dir, "", "3").Previous("p", fpB), a.Entries)
	c.save(t, dir, "2", b)
	expect("B", b)
	expect("back to A", a)
	views := c.open(dir, "", "3").Candidates("p", fpA)
	if len(views) != 2 || views[0].FP != fpB || views[1].FP != fpA || views[0].At <= views[1].At || views[1].Mutants["0"].KilledBy != "TA" {
		t.Errorf("Candidates: %+v", views)
	}
}

// TestSegmentVanishes checks that a segment that disappears between listing and reading makes the store
// list again, so that it finds the segment that replaces it.
func TestSegmentVanishes(t *testing.T) {
	dir := t.TempDir()
	c := &testClock{testStart}
	c.save(t, dir, "1", one(fpA, killed(fpA, "T1")))
	s := c.open(dir, "", "2")
	calls := 0
	segs, files, _, complete := s.load("p", func(files []segmentFile, read readFunc) []loadedSegment {
		if calls++; calls == 1 {
			c.save(t, dir, "3", one(fpA, killed(fpA, "T2")))
			if err := os.Remove(files[0].path); err != nil {
				t.Fatal(err)
			}
		}
		return chooseFP(files, fpA, read)
	})
	if calls != 2 || len(files) != 1 || !complete {
		t.Errorf("listed %d times, at last %+v", calls, files)
	}
	expectEntries(t, "after the replacement", mergePackage(segs, fpA), map[string]Entry{"m": killed(fpA, "T2")})

	// It finds the last one if that goes on for some time, and gives up, without a part of the results, if it
	// never ends.
	calls = 0
	replace := func(files []segmentFile) {
		t.Helper()
		calls++
		c.save(t, dir, "3", one(fpA, killed(fpA, fmt.Sprint("T", calls))))
		for _, f := range files {
			os.Remove(f.path)
		}
	}
	segs, _, _, complete = s.load("p", func(files []segmentFile, read readFunc) []loadedSegment {
		if calls < 20 {
			replace(files)
		}
		return chooseFP(files, fpA, read)
	})
	if !complete {
		t.Error("it gave up")
	}
	expectEntries(t, "after 20 replacements", mergePackage(segs, fpA), map[string]Entry{"m": killed(fpA, "T20")})
	s.loadLimit = 10 * time.Millisecond
	c.save(t, dir, "4", Update{PkgPath: "p", Fingerprint: fpA, Entries: map[string]Entry{"other": killed(fpA, "T1")}})
	segs, _, _, complete = s.load("p", func(files []segmentFile, read readFunc) []loadedSegment {
		segs := chooseFP(files, fpA, read)
		replace(files)
		return append(segs, chooseFP([]segmentFile{{path: filepath.Join(dir, fmt.Sprint(calls))}}, "", read)...)
	})
	if len(segs) != 0 || complete {
		t.Errorf("listed %d times, segments %+v, complete %v", calls, segs, complete)
	}
}

const (
	stressEnv     = "GOMUTATOR_TEST_SEGMENT_HELPER" // number of the process and the directory
	stressProcs   = 4
	stressUpdates = 20
)

func stressHash(proc int) string { return fmt.Sprintf("%032x", proc+1) }

func stressKey(proc, i int) string { return fmt.Sprintf("%d-%d", proc, i) }

// TestSegmentProcesses runs several processes that read and write the same package at the same time and
// checks that none of them fails and that no update is lost, although they also combine the segments that the
// others are reading and combining.
func TestSegmentProcesses(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var cmds []*exec.Cmd
	var outs []*bytes.Buffer
	for proc := range stressProcs {
		cmd, out := exec.Command(exe, "-test.run=^TestSegmentHelperProcess$", "-test.count=1"), &bytes.Buffer{}
		cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%d %s", stressEnv, proc, dir))
		cmd.Stdout, cmd.Stderr = out, out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds, outs = append(cmds, cmd), append(outs, out)
	}
	for proc, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Errorf("process %d: %v\n%s", proc, err, outs[proc])
		}
	}

	s := OpenSegments(dir, "", testEnv)
	shared := s.Current("p", fpA)
	if shared == nil {
		t.Fatal("no results")
	}
	for proc := range stressProcs {
		own := s.Current("p", stressHash(proc))
		if own == nil || len(own.Mutants) != stressUpdates {
			t.Errorf("process %d: own hash has %+v", proc, own)
			continue
		}
		for i := range stressUpdates {
			key := stressKey(proc, i)
			if shared.Mutants[key].KilledBy != key || own.Mutants[key].KilledBy != key {
				t.Errorf("update %s was lost", key)
			}
		}
	}
	if want := stressProcs*stressUpdates + 1; len(shared.Mutants) != want {
		t.Errorf("%d entries, want %d", len(shared.Mutants), want)
	}
	if got := names(t, s, dir, ".seg"); len(got) >= stressProcs*stressUpdates {
		t.Errorf("%d segments, so they were not combined", len(got))
	}
	if got := names(t, s, dir, ".tmp"); len(got) > 0 {
		t.Errorf("temporary files are left: %q", got)
	}
}

// TestSegmentHelperProcess is not a test. It is what the processes of TestSegmentProcesses run.
func TestSegmentHelperProcess(t *testing.T) {
	number, dir, ok := strings.Cut(os.Getenv(stressEnv), " ")
	if !ok {
		t.Skip("only runs as a helper of TestSegmentProcesses")
	}
	proc := int(number[0] - '0')
	for i := range stressUpdates {
		s := OpenSegments(dir, "", testEnv)
		key := stressKey(proc, i)
		for _, fp := range []string{fpA, stressHash(proc)} {
			s.Current("p", fp)
			entries := map[string]Entry{key: killed(fp, key)}
			if fp == fpA {
				entries["contended"] = killed(fp, key)
			}
			mustSave(t, s, Update{PkgPath: "p", Fingerprint: fp, Whole: i%2 == 0, Entries: entries})
			got := s.Current("p", fp)
			if got == nil {
				t.Fatalf("%s: nothing after saving", key)
			}
			for j := range i + 1 {
				if k := stressKey(proc, j); got.Mutants[k].KilledBy != k {
					t.Errorf("%s: update %s is not there", key, k)
				}
			}
			s.Reused("p", fp)
		}
		// The others may have saved more in the meantime than stage 2 reads. Then nothing older is there.
		p := s.Previous("p", fpA)
		if p == nil || p.Mutants["contended"].Fingerprint != fpA && (p.Mutants["contended"].Status != "" || s.gaps["p"] == gap{}) {
			t.Errorf("%s: Previous is %+v", key, p)
		}
	}
}

// TestPeek checks that Peek finds the same as Candidates, but that Save goes on as if nothing had been looked up.
func TestPeek(t *testing.T) {
	for _, limited := range []bool{false, true} {
		dir, seed := t.TempDir(), t.TempDir()
		c := &testClock{testStart}
		c.save(t, dir, "1", one(fpA, survived(fpA, "T1")))
		c.save(t, seed, "1", one(fpB, survived(fpB, "T2")))
		c.save(t, dir, "1", one("cc", killed("cc", "T1")))
		open := func() *SegmentStore {
			s := c.open(dir, seed, "2")
			if limited {
				s.maxBytes = 1
			}
			return s
		}
		s := open()
		got, want := s.Peek("p", "dd"), open().Candidates("p", "dd")
		if len(want) == 0 != limited || !reflect.DeepEqual(got, want) {
			t.Errorf("limited %v: Peek finds %+v, Candidates %+v", limited, got, want)
		}
		if len(s.seen) != 0 || len(s.gaps) != 0 {
			t.Errorf("limited %v: seen %v, gaps %v", limited, s.seen, s.gaps)
		}
		mustSave(t, s, one("dd", survived("dd")))
		expectEntries(t, fmt.Sprint("limited ", limited), open().Current("p", "dd"), map[string]Entry{"m": survived("dd", "T1", "T2")})
	}
}
