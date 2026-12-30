package runner

import (
	"cmp"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/instrument"
)

// These tests check what a run looks up in the store of the previous results and what it passes to it
// (snapshotSaver).

// spyStore records the calls to a store.
type spyStore struct {
	cache.Store
	// calls holds, for each call, the name of the method and what it was about: the last element of
	// the package path, and for Save, the number of entries of each package.
	calls  []string
	saves  [][]cache.Update
	before func([]cache.Update) // called at the start of Save, if not nil
	fail   func() error         // if not nil, Save returns its error instead of saving
}

func (s *spyStore) record(call, pkgPath string) {
	s.calls = append(s.calls, call+" "+pkgPath[strings.LastIndex(pkgPath, "/")+1:])
}

func (s *spyStore) Current(pkgPath, fp string) *cache.Package {
	s.record("current", pkgPath)
	return s.Store.Current(pkgPath, fp)
}

func (s *spyStore) Candidates(pkgPath, fp string) []cache.FPCandidate {
	s.record("candidates", pkgPath)
	return s.Store.Candidates(pkgPath, fp)
}

func (s *spyStore) Peek(pkgPath, fp string) []cache.FPCandidate {
	s.record("peek", pkgPath)
	return s.Store.Peek(pkgPath, fp)
}

func (s *spyStore) Reused(pkgPath, fp string) {
	s.record("reused", pkgPath)
	s.Store.Reused(pkgPath, fp)
}

func (s *spyStore) Save(updates ...cache.Update) error {
	call := "save"
	for _, u := range updates {
		call += fmt.Sprintf(" %s:%d", u.PkgPath[strings.LastIndex(u.PkgPath, "/")+1:], len(u.Entries))
	}
	s.calls = append(s.calls, call)
	s.saves = append(s.saves, updates)
	if s.before != nil {
		s.before(updates)
	}
	if s.fail != nil {
		return s.fail()
	}
	return s.Store.Save(updates...)
}

// spy makes runs with cfg record their calls to the store, and returns the record, which starts over
// with each run.
func spy(cfg *Config) *spyStore {
	s := &spyStore{}
	cfg.wrapStore = func(st cache.Store) cache.Store {
		*s = spyStore{Store: st}
		return s
	}
	return s
}

// readStore reads the segments in the cache directory dir. It returns the environment of the newest one, and
// for each package that has segments with it, what a run would get in stage 2 if nothing had changed since
// the newest one: the entries with its package hash, and the newest of the others. Both are empty if there
// are no segments.
func readStore(t *testing.T, dir string) (env string, pkgs map[string]*cache.Package) {
	t.Helper()
	type header struct {
		Env, Pkg, FP string
		At           int64
	}
	var all []header
	err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		switch filepath.Ext(path) {
		case ".tmp":
			t.Errorf("a temporary file is left: %s", path)
		case ".seg":
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			var h header
			zr, err := gzip.NewReader(f)
			if err == nil {
				err = json.NewDecoder(zr).Decode(&h)
			}
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			all = append(all, h)
		}
		return err
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	slices.SortFunc(all, func(a, b header) int { return cmp.Compare(b.At, a.At) })
	for _, h := range all {
		if h.Env != all[0].Env || pkgs[h.Pkg] != nil {
			continue
		}
		p := cache.OpenSegments(dir, "", h.Env).Previous(h.Pkg, h.FP)
		if p == nil {
			t.Fatalf("the store does not find its results of %s", h.Pkg)
		}
		if pkgs == nil {
			env, pkgs = h.Env, map[string]*cache.Package{}
		}
		pkgs[h.Pkg] = p
	}
	return env, pkgs
}

// expectCalls checks the calls of the last run.
func (s *spyStore) expectCalls(t *testing.T, step string, want ...string) {
	t.Helper()
	if !slices.Equal(s.calls, want) {
		t.Errorf("%s: the run called\n%s\nwant\n%s", step, strings.Join(s.calls, "\n"), strings.Join(want, "\n"))
	}
}

// TestRunStoreCalls checks that a run looks up a package only when it gets to it, that each save has
// only the package evaluated last, and that nothing is passed for packages reused in stage 1.
func TestRunStoreCalls(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	cfg := c.config()
	cfg.Mutators = nil
	s := spy(&cfg)
	_, all := c.runConfig(cfg)
	n, m := len(keysOf(all, cmPkg)), len(keysOf(all, cmSub))
	cm, sub := fmt.Sprintf(" cm:%d", n), fmt.Sprintf(" sub:%d", m)
	s.expectCalls(t, "first run", "current cm", "candidates cm", "save"+cm, "current sub", "candidates sub", "save"+sub, "save")
	for _, us := range s.saves {
		for _, u := range us {
			if !u.Whole || u.Fingerprint == "" {
				t.Errorf("first run: %s was saved with Whole = %v and the hash %q", u.PkgPath, u.Whole, u.Fingerprint)
			}
		}
	}
	first := c.saved()

	c.runConfig(cfg)
	s.expectCalls(t, "unchanged", "current cm", "reused cm", "current sub", "reused sub", "save")
	if got := c.saved(); !reflect.DeepEqual(got, first) {
		t.Error("unchanged: the saved results changed")
	}

	// sub is evaluated again after cm is reused, and then the other way round.
	c.edit("sub/s_test.go", "Adult(300) {", "Adult(300) || Adult(200) {")
	c.runConfig(cfg)
	s.expectCalls(t, "sub changed", "current cm", "reused cm", "current sub", "candidates sub", "save"+sub, "save")
	c.edit("a_test.go", "IsAdult(10) {", "IsAdult(10) || !IsAdult(18) {")
	c.runConfig(cfg)
	s.expectCalls(t, "cm changed", "current cm", "candidates cm", "save"+cm, "current sub", "reused sub", "save")

	// Without reuse, nothing is looked up, and everything is saved at the end.
	cfg.NoReuse = true
	c.runConfig(cfg)
	s.expectCalls(t, "no reuse", "save"+cm+sub, "save")
}

// TestRunStoreDelta checks that a run that evaluates only some mutants of a package passes only these
// to the store, and that the others keep their entries, with and without reuse.
func TestRunStoreDelta(t *testing.T) {
	parallelRun(t)
	for _, noReuse := range []bool{false, true} {
		c := newFakeEnv(t, snapModule, snapWorld())
		cfg := c.config()
		cfg.Mutators = nil
		s := spy(&cfg)
		_, all := c.runConfig(cfg)
		old := c.saved()[snapPkg].Mutants

		// Everything has to be evaluated again. The mutants of Neg are ignored.
		c.edit("a_test.go", "func TestAll(t *testing.T) {}", "func TestAll(t *testing.T) { _ = 1 }")
		c.edit("b.go", "return n < 0 }", "return n < 0 } //gomutator:ignore all reason")
		cfg.NoReuse = noReuse
		_, got := c.runConfig(cfg)
		var evaluated []string
		for k, r := range got {
			if r.Status != Ignored {
				evaluated = append(evaluated, k)
			}
		}
		slices.Sort(evaluated)
		if len(evaluated) == 0 || len(evaluated) == len(all) {
			t.Fatalf("no reuse %v: %d of %d mutants evaluated", noReuse, len(evaluated), len(all))
		}
		checkDelta := func(step string, want []string) {
			t.Helper()
			if len(s.saves[0]) != 1 {
				t.Fatalf("%s, no reuse %v: the first save has %d packages, want 1", step, noReuse, len(s.saves[0]))
			}
			u := s.saves[0][0]
			if have := slices.Sorted(maps.Keys(u.Entries)); u.Whole || !slices.Equal(have, want) {
				t.Errorf("%s, no reuse %v: saved %q (Whole %v), want %q", step, noReuse, have, u.Whole, want)
			}
		}
		checkDelta("some ignored", evaluated)
		now := c.saved()[snapPkg].Mutants
		expectMerged(t, old, now, got)

		cfg.Only = []string{keyOf(t, all, "Pos >→>=")}
		c.edit("a_test.go", "_ = 1", "_ = 2")
		_, got = c.runConfig(cfg)
		checkDelta("one selected", cfg.Only)
		expectMerged(t, now, c.saved()[snapPkg].Mutants, got)
	}
}

// TestRunStoreExcludedLater checks that a package is saved again when the build for a later one
// excludes one of its mutation sites, whether it was evaluated or reused in stage 1, and only then.
func TestRunStoreExcludedLater(t *testing.T) {
	parallelRun(t)
	c, all := newExcludeEnv(t)
	bad := c.f.badSites
	cfg := c.config()
	s := spy(&cfg)

	// The first save has p1 as if it was the only package. The build for p2 changes its results.
	c.runConfig(cfg)
	sizes := map[string]int{}
	for _, us := range s.saves {
		for _, u := range us {
			sizes[u.PkgPath] = len(u.Entries)
		}
	}
	n1, n2, n3 := sizes[ceP1], sizes[ceP2], sizes[ceP3]
	s.expectCalls(t, "first run",
		"current p1", "candidates p1", fmt.Sprintf("save p1:%d", n1),
		"current p2", "candidates p2", fmt.Sprintf("save p1:%d p2:%d", n1, n2),
		"current p3", "candidates p3", fmt.Sprintf("save p3:%d", n3), "save")
	count := func(st Status) (n int) {
		for _, e := range c.saved()[ceP1].Mutants {
			if e.Status == st.String() {
				n++
			}
		}
		return n
	}
	if n := count(CompileError); n != 5 {
		t.Errorf("first run: %d mutants of p1 are saved as CompileError, want 5", n)
	}

	// p1 is reused, and the build for p2 excludes the same site again, which changes nothing.
	c.edit("p2/f_test.go", "F(1)", "F(2)")
	c.runConfig(cfg)
	s.expectCalls(t, "same site", "current p1", "reused p1", "current p2", "candidates p2", fmt.Sprintf("save p2:%d", n2),
		"current p3", "reused p3", "save")

	// If p1 was saved without the excluded site, only the mutants of this site are new.
	c.f.badSites = nil
	noReuse := cfg
	noReuse.NoReuse = true
	c.runConfig(noReuse)
	if n := count(NoCoverage); n != n1 {
		t.Fatalf("without excluded sites: %d mutants of p1 are saved as NoCoverage, want %d", n, n1)
	}
	old := c.saved()[ceP1].Mutants
	c.f.badSites = bad
	c.edit("p2/f_test.go", "F(2)", "F(3)")
	c.runConfig(cfg)
	s.expectCalls(t, "new site", "current p1", "reused p1", "current p2", "candidates p2", fmt.Sprintf("save p1:5 p2:%d", n2),
		"current p3", "reused p3", "save")
	for k, e := range c.saved()[ceP1].Mutants {
		if u, ok := s.saves[0][0].Entries[k]; ok != (e.Status == CompileError.String()) || ok && !reflect.DeepEqual(u, e) {
			t.Errorf("new site: %s of p1 is saved as %+v, want %+v (passed to the store: %v)", all[k].Key, e, u, ok)
		} else if !ok && !reflect.DeepEqual(e, old[k]) {
			t.Errorf("new site: %s of p1 changed from %+v to %+v", k, old[k], e)
		}
	}
}

// TestRunStoreExcludedEarlier checks that, when the build for a package excludes a mutation site of a
// later one that is then reused in stage 1, the mutants of the site are saved as CompileError, but only
// the first time.
func TestRunStoreExcludedEarlier(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	cfg := c.config()
	s := spy(&cfg)
	_, all := c.runConfig(cfg)
	c.f.badSites = map[int]string{}
	for _, r := range all {
		if r.PkgPath == cmSub {
			c.f.badSites[r.Site] = "does not compile"
		}
	}
	for i, last := range [][]string{{"save sub:5", "save"}, {"save"}} {
		c.edit("a_test.go", []string{"IsAdult(20)", "IsAdult(21)"}[i], []string{"IsAdult(21)", "IsAdult(22)"}[i])
		c.runConfig(cfg)
		s.expectCalls(t, last[0], append([]string{"current cm", "candidates cm", "save cm:25", "current sub", "reused sub"}, last...)...)
		for k, e := range c.saved()[cmSub].Mutants {
			if e.Status != CompileError.String() || e.Tests != nil {
				t.Errorf("run %d: %s of sub is saved as %+v, want CompileError without tests", i+1, k, e)
			}
		}
	}
}

// TestRunStoreReused checks that a run that reuses all mutants of a package in stage 1 saves nothing and
// keeps the entries of the mutants that were not selected or not created, so that they are reused once they
// are back.
func TestRunStoreReused(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, snapModule, snapWorld())
	cfg := c.config()
	cfg.Mutators = nil
	s := spy(&cfg)
	_, all := c.runConfig(cfg)
	old := c.saved()

	only := cfg
	only.Only = []string{keyOf(t, all, "Pos >→>=")}
	c.runConfig(only)
	s.expectCalls(t, "one selected", "current snap", "reused snap", "save")
	if got := c.saved(); !reflect.DeepEqual(got, old) {
		t.Error("one selected: the saved results changed")
	}

	cfg.ExcludeFiles = []string{"b.go"}
	_, got := c.runConfig(cfg)
	s.expectCalls(t, "a file excluded", "current snap", "reused snap", "save")
	if len(got) == 0 || len(got) == len(all) {
		t.Fatalf("a file excluded: %d of %d mutants left", len(got), len(all))
	}
	if now := c.saved(); !reflect.DeepEqual(now, old) {
		t.Error("a file excluded: the saved results changed")
	}
	cfg.ExcludeFiles = nil
	rep, _ := c.runConfig(cfg)
	expectRuns(t, "nothing excluded", rep, 0, 0, 0)
	if rep.Reused != len(all) {
		t.Errorf("nothing excluded: reused = %d, want %d", rep.Reused, len(all))
	}
}

// TestSaverDirty checks what is passed to the store when there is nothing to save, when a save fails,
// and when a site is excluded, without running anything.
func TestSaverDirty(t *testing.T) {
	result := func(pkg, key string, site int, st Status) MutantResult {
		return MutantResult{Mutant: instrument.Mutant{Key: key, PkgPath: pkg, Site: site}, Status: st}
	}
	store := &spyStore{Store: cache.OpenSegments(t.TempDir(), "", "env")}
	b := &builder{excluded: map[int]string{}}
	saver := &snapshotSaver{cache: runCache{store: store, dir: "DIR", fps: map[string]string{"none": "aa", "p": "aa", "empty": "aa", "q": "aa"}}, rep: &Report{}, b: b, counts: map[string]int{"p": 1, "q": 4}}

	// A package without a verdict does not touch the store.
	saver.evaluated("none", []MutantResult{result("none", "a", 0, Pending), result("none", "b", 1, Ignored)}, []string{"warning"}, false)
	saver.checkpoint()
	store.expectCalls(t, "no verdict")

	// The packages of a failed save are passed again until one succeeds, also with a package
	// without a verdict in between, which does not hide the error. The names of the files in the
	// errors differ, but there is only one warning.
	store.fail = func() error {
		n := len(store.saves)
		if n%2 == 0 {
			return fmt.Errorf("saving: %w", &os.LinkError{Op: "rename", Old: fmt.Sprint(n), New: "new", Err: errors.New("disk full")})
		}
		return &fs.PathError{Op: "write", Path: fmt.Sprint(n), Err: errors.New("disk full")}
	}
	saver.evaluated("p", []MutantResult{result("p", "a", 2, Killed)}, nil, false)
	saver.checkpoint()
	saver.evaluated("empty", nil, nil, false)
	saver.checkpoint()
	// A run that ends early tries once more. The sites excluded since the last save do not count.
	cause := errors.New("interrupted")
	b.excluded[2] = "build in progress"
	if err := saver.interrupted(cause); !errors.Is(err, cause) || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("after failed saves: %v, want the error of the save too", err)
	}
	if e := store.saves[len(store.saves)-1][0].Entries["a"]; e.Status != Killed.String() {
		t.Errorf("after failed saves: the interrupted run saved %+v, want Killed", e)
	}
	delete(b.excluded, 2)
	if want := []string{saveWarning("DIR", errors.New("disk full"))}; !slices.Equal(saver.rep.Warnings, want) {
		t.Errorf("after failed saves: warnings %q, want %q", saver.rep.Warnings, want)
	}
	store.fail = nil
	q := []MutantResult{result("q", "a", 3, Killed), result("q", "b", 4, Survived), result("q", "c", 5, Pending), result("q", "d", 6, Ignored)}
	saver.evaluated("q", q, nil, false)
	saver.checkpoint()
	saver.checkpoint()
	if err := saver.interrupted(cause); err != cause { //nolint:errorlint // It must not be wrapped.
		t.Errorf("after a save that succeeded: %v, want %v alone", err, cause)
	}
	store.expectCalls(t, "failed saves", "save p:1", "save p:1", "save p:1", "save p:1 q:2")

	// Only the package whose site is excluded is saved again, also if Run applies the exclusion
	// before the save.
	store.calls = nil
	b.excluded[2] = "does not compile"
	saver.exclude()
	saver.checkpoint()
	b.excluded[1] = "does not compile" // now, there is a verdict
	saver.checkpoint()
	saver.checkpoint()
	saver.save()
	store.expectCalls(t, "excluded sites", "save p:1", "save none:1", "save")
	if e := store.Current("p", "aa").Mutants["a"]; e.Status != CompileError.String() || e.Reason != "does not compile" {
		t.Errorf("the entry of the excluded site is %+v, want CompileError", e)
	}
}
