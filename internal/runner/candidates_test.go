package runner

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
)

// These tests check which of the previous results with different package hashes a run uses in stage 2, and
// which doubts it takes over from them (chooseEntry, openDoubts).

// TestChooseEntry checks the choice between the entries of one mutant, and the doubts that are left. The
// entries are given in the order in which they were saved, each with a package hash of its own.
func TestChooseEntry(t *testing.T) {
	hashes := map[string]string{"TestA": "a", "TestB": "b"}
	entry := func(st Status, change ...func(*cache.CandidateEntry)) cache.CandidateEntry {
		e := cache.CandidateEntry{Entry: cache.Entry{ScopeHash: "now", Status: st.String(), Tests: []string{"TestA", "TestB"}, TestHashes: hashes}}
		if st == Killed {
			e.KilledBy = "TestA"
		}
		for _, c := range change {
			c(&e)
		}
		return e
	}
	seed := func(e *cache.CandidateEntry) { e.Seed = true }
	edited := func(e *cache.CandidateEntry) { e.ScopeHash = "edited" }
	noInf := func(e *cache.CandidateEntry) { e.NoInfection = true }
	onlyB := func(e *cache.CandidateEntry) { e.Tests = []string{"TestB"} }
	all := func(e *cache.CandidateEntry) { e.AllTests = true }
	byB := func(e *cache.CandidateEntry) { e.KilledBy = "TestB" }
	rewritten := func(e *cache.CandidateEntry) { e.TestHashes = map[string]string{"TestA": "old", "TestB": "b"} }
	limit := func(l time.Duration) func(*cache.CandidateEntry) {
		return func(e *cache.CandidateEntry) { e.Limit, e.DefaultLimit = l, 5*time.Second }
	}
	at := func(at int64) func(*cache.CandidateEntry) { return func(e *cache.CandidateEntry) { e.At = at } }
	doubt := func(tests ...string) func(*cache.CandidateEntry) {
		return func(e *cache.CandidateEntry) { e.Unchecked = tests }
	}
	for _, tt := range []struct {
		name    string
		entries []cache.CandidateEntry // the oldest first
		timeout time.Duration
		want    int    // index of the one to use, or -1
		doubts  string // if none is used
	}{
		{name: "none", want: -1},
		{name: "one", entries: []cache.CandidateEntry{entry(Survived)}, want: 0},
		{name: "the newest of two", entries: []cache.CandidateEntry{entry(Killed), entry(Killed)}, want: 1},
		{name: "the higher writer", entries: []cache.CandidateEntry{entry(Killed, at(7)), entry(Killed, at(7))}, want: 1},
		{name: "the same function edited since", entries: []cache.CandidateEntry{entry(Survived), entry(Killed, edited)}, want: 0},
		{name: "only edited", entries: []cache.CandidateEntry{entry(Killed, edited)}, want: -1},
		{name: "a test rewritten since", entries: []cache.CandidateEntry{entry(Survived), entry(Killed, rewritten)}, want: 0},
		{name: "other tests since", entries: []cache.CandidateEntry{entry(Survived), entry(Survived, onlyB)}, want: 0},
		{name: "another mode since", entries: []cache.CandidateEntry{entry(Survived), entry(Survived, noInf)}, want: 0},
		{name: "seed", entries: []cache.CandidateEntry{entry(Survived), entry(Survived, seed)}, want: 1},

		{name: "Killed, then Survived", entries: []cache.CandidateEntry{entry(Killed), entry(Survived)}, want: -1},
		{name: "Survived, then Killed", entries: []cache.CandidateEntry{entry(Survived), entry(Killed)}, want: -1},
		{name: "Killed and Survived, then Killed", entries: []cache.CandidateEntry{entry(Killed), entry(Survived), entry(Killed)}, want: -1},
		{name: "Killed and Survived of the seed", entries: []cache.CandidateEntry{entry(Killed, seed), entry(Survived)}, want: -1},
		{name: "Killed that cannot be used", entries: []cache.CandidateEntry{entry(Killed, rewritten), entry(Survived)}, want: 1},
		{name: "Killed, then Survived in another mode", entries: []cache.CandidateEntry{entry(Killed), entry(Survived, noInf)}, want: -1},
		{name: "Survived in another mode, then Killed", entries: []cache.CandidateEntry{entry(Survived, noInf), entry(Killed)}, want: -1},
		{name: "Survived in both modes", entries: []cache.CandidateEntry{entry(Survived), entry(Survived, noInf)}, want: 0},
		{name: "Killed, then Survived in another mode with other tests", entries: []cache.CandidateEntry{entry(Killed), entry(Survived, noInf, rewritten)}, want: 0},
		{name: "Survived of the edited function", entries: []cache.CandidateEntry{entry(Survived, edited), entry(Killed)}, want: 1},
		{name: "Timeout, then Survived", entries: []cache.CandidateEntry{entry(Timeout, limit(time.Second)), entry(Survived)}, timeout: time.Second, want: 1},
		{name: "Survived, then Timeout", entries: []cache.CandidateEntry{entry(Survived), entry(Timeout, limit(time.Second))}, timeout: time.Second, want: 1},
		{name: "Survived, then Timeout with a shorter limit", entries: []cache.CandidateEntry{entry(Survived), entry(Timeout, limit(time.Second))}, timeout: 8 * time.Second, want: 0},
		{name: "Timeout and Killed", entries: []cache.CandidateEntry{entry(Timeout, limit(time.Second)), entry(Killed)}, timeout: time.Second, want: 1},

		{name: "Unchecked", entries: []cache.CandidateEntry{entry(Survived, doubt("TestA"))}, want: -1, doubts: "TestA"},
		{name: "Unchecked after Survived", entries: []cache.CandidateEntry{entry(Survived), entry(Survived, doubt("TestA"))}, want: -1, doubts: "TestA"},
		{name: "Unchecked after Killed", entries: []cache.CandidateEntry{entry(Killed), entry(Survived, doubt("TestA"))}, want: -1, doubts: "TestA"},
		{name: "Unchecked, then Survived", entries: []cache.CandidateEntry{entry(Survived, doubt("TestA")), entry(Survived)}, want: 1},
		{name: "Unchecked, then other code", entries: []cache.CandidateEntry{entry(Survived, doubt("TestA")), entry(Survived, edited)}, want: -1},
		{name: "Unchecked with other code", entries: []cache.CandidateEntry{entry(Survived), entry(Survived, edited, doubt("TestA"))}, want: 0},
		{name: "only Unchecked with other code", entries: []cache.CandidateEntry{entry(Survived, edited, doubt("TestA"))}, want: -1, doubts: "TestA"},
		{name: "doubts of several entries", entries: []cache.CandidateEntry{entry(Survived, edited, doubt("TestA")), entry(Survived, doubt("TestB", "TestA"))}, want: -1, doubts: "TestB TestA"},
		{name: "settled for one of two tests", entries: []cache.CandidateEntry{entry(Survived, edited, doubt("TestA", "TestB")), entry(Survived, edited, onlyB)}, want: -1, doubts: "TestA"},
		{name: "settled by a run of all tests", entries: []cache.CandidateEntry{entry(Survived, edited, doubt("TestA", "TestB")), entry(Survived, edited, all)}, want: -1},
		{name: "run of all tests without that of another package", entries: []cache.CandidateEntry{entry(Survived, edited, doubt("ex/a.TestA")), entry(Survived, edited, all)}, want: -1, doubts: "ex/a.TestA"},
		{name: "settled by the test that detects it", entries: []cache.CandidateEntry{entry(Survived, edited, doubt("TestA")), entry(Killed, edited)}, want: -1},
		{name: "another test detects it", entries: []cache.CandidateEntry{entry(Survived, edited, doubt("TestA")), entry(Killed, edited, byB)}, want: -1, doubts: "TestA"},
		{name: "unknown test detects it", entries: []cache.CandidateEntry{entry(Survived, edited, doubt("TestA")), entry(Killed, edited, func(e *cache.CandidateEntry) { e.KilledBy = "" })}, want: -1, doubts: "TestA"},
		{name: "Timeout settles nothing", entries: []cache.CandidateEntry{entry(Survived, edited, doubt("TestA")), entry(Timeout, edited, limit(time.Second))}, want: -1, doubts: "TestA"},
		{name: "NoCoverage and CompileError settle nothing", entries: []cache.CandidateEntry{entry(Survived, edited, doubt("TestA")), entry(NoCoverage, edited), entry(CompileError, edited)}, want: -1, doubts: "TestA"},
		{name: "older than the doubt", entries: []cache.CandidateEntry{entry(Survived, edited), entry(Survived, edited, doubt("TestA"))}, want: -1, doubts: "TestA"},
		{name: "settled, then doubtful again", entries: []cache.CandidateEntry{entry(Survived, edited, doubt("TestA")), entry(Survived, edited), entry(Survived, edited, doubt("TestB"))}, want: -1, doubts: "TestB"},
		{name: "entry with another doubt settles nothing", entries: []cache.CandidateEntry{entry(Survived, edited, doubt("TestA")), entry(Survived, edited, doubt("TestB"))}, want: -1, doubts: "TestB TestA"},

		{name: "Survived, Unchecked, then without the test", entries: []cache.CandidateEntry{entry(Survived), entry(Survived, doubt("TestA")), entry(Survived, onlyB)}, want: -1, doubts: "TestA"},
		{name: "Killed, Unchecked, then without the test", entries: []cache.CandidateEntry{entry(Killed), entry(Survived, doubt("TestA")), entry(Survived, onlyB)}, want: -1, doubts: "TestA"},
		{name: "Survived, Unchecked, then Timeout with a shorter limit", entries: []cache.CandidateEntry{entry(Survived), entry(Survived, doubt("TestA")), entry(Timeout, limit(time.Second))}, timeout: 8 * time.Second, want: -1, doubts: "TestA"},
		{name: "Survived, Unchecked, then Killed by a test rewritten since", entries: []cache.CandidateEntry{entry(Survived), entry(Survived, doubt("TestA")), entry(Killed, byB, func(e *cache.CandidateEntry) { e.TestHashes = map[string]string{"TestA": "a", "TestB": "old"} })}, want: -1, doubts: "TestA"},
		{name: "Survived, Unchecked, then with the test rewritten", entries: []cache.CandidateEntry{entry(Survived), entry(Survived, doubt("TestA")), entry(Survived, rewritten)}, want: -1},
		{name: "Survived, Unchecked, then Killed by the test rewritten", entries: []cache.CandidateEntry{entry(Survived), entry(Survived, doubt("TestA")), entry(Killed, rewritten)}, want: -1},
		{name: "Survived, Unchecked, settled, then with the test rewritten", entries: []cache.CandidateEntry{entry(Survived), entry(Survived, doubt("TestA")), entry(Survived), entry(Survived, rewritten)}, want: 2},
		{name: "Unchecked, then Killed by another test", entries: []cache.CandidateEntry{entry(Survived, doubt("TestA")), entry(Killed, byB)}, want: 1},
		{name: "Unchecked, then Timeout", entries: []cache.CandidateEntry{entry(Survived, doubt("TestA")), entry(Timeout, limit(time.Second))}, timeout: time.Second, want: 1},
		{name: "Killed by another test, Unchecked, then without the test", entries: []cache.CandidateEntry{entry(Killed, byB), entry(Survived, doubt("TestA")), entry(Survived, onlyB)}, want: -1, doubts: "TestA"},
		{name: "Survived, Unchecked, then other code", entries: []cache.CandidateEntry{entry(Survived), entry(Survived, doubt("TestA")), entry(Survived, onlyB), entry(Survived, edited)}, want: -1},
		{name: "Survived, Unchecked, settled, then without the test", entries: []cache.CandidateEntry{entry(Survived), entry(Survived, doubt("TestA")), entry(Survived), entry(Survived, onlyB)}, want: 2},
		{name: "Unchecked and without the test, newer in the seed", entries: []cache.CandidateEntry{entry(Survived, doubt("TestA")), entry(Survived, onlyB), entry(Survived, seed)}, want: -1, doubts: "TestA"},
		{name: "Unchecked about a test not used now", entries: []cache.CandidateEntry{entry(Survived), entry(Survived, doubt("TestC"))}, want: -1, doubts: "TestC"},
		{name: "Unchecked in the seed about a test not used now", entries: []cache.CandidateEntry{entry(Survived), entry(Survived, seed, doubt("TestC"))}, want: -1, doubts: "TestC"},
		{name: "Unchecked about a test not used now, newer in the seed", entries: []cache.CandidateEntry{entry(Survived, doubt("TestC")), entry(Survived, seed)}, want: -1, doubts: "TestC"},

		{name: "Unchecked, newer in the seed", entries: []cache.CandidateEntry{entry(Survived, doubt("TestA")), entry(Survived, seed)}, want: -1, doubts: "TestA"},
		{name: "Unchecked, newer Killed in the seed", entries: []cache.CandidateEntry{entry(Survived, doubt("TestA")), entry(Killed, seed)}, want: -1, doubts: "TestA"},
		{name: "Unchecked and settled, newer in the seed", entries: []cache.CandidateEntry{entry(Survived, doubt("TestA")), entry(Survived), entry(Survived, seed)}, want: 2},
		{name: "Unchecked with other code, newer in the seed", entries: []cache.CandidateEntry{entry(Survived, edited, doubt("TestA")), entry(Survived, seed)}, want: 1},
		{name: "other code settled only in the seed", entries: []cache.CandidateEntry{entry(Survived, edited, doubt("TestA")), entry(Survived, edited, seed)}, want: -1, doubts: "TestA"},
		{name: "Unchecked in the seed", entries: []cache.CandidateEntry{entry(Survived), entry(Survived, seed, doubt("TestA"))}, want: -1, doubts: "TestA"},
		{name: "Unchecked in the seed, settled there", entries: []cache.CandidateEntry{entry(Survived, seed, doubt("TestA")), entry(Survived, seed)}, want: 1},
		{name: "Unchecked in the seed, settled in the store's own", entries: []cache.CandidateEntry{entry(Survived, edited, seed, doubt("TestA")), entry(Survived, edited)}, want: -1},
	} {
		// The store returns the package hash with the newest segment first, which need not be that of the
		// newest entry of the mutant.
		var prev []cache.FPCandidate
		for i, e := range tt.entries {
			if e.At == 0 {
				e.At = int64(i + 1)
			}
			e.Writer = fmt.Sprintf("%08x", i)
			tt.entries[i] = e
			prev = append(prev, cache.FPCandidate{FP: e.Writer, Mutants: map[string]cache.CandidateEntry{"m": e, "other": entry(Killed)}},
				cache.FPCandidate{FP: e.Writer + "0", Mutants: map[string]cache.CandidateEntry{"other": entry(Survived)}})
		}
		plan := cache.Plan{ScopeHash: "now", Tests: []string{"TestA", "TestB"}, Alone: []string{"TestA", "TestB"}, TestHashes: hashes, Timeout: tt.timeout}
		for _, order := range []string{"oldest first", "newest first"} {
			entries := entriesOf(prev, "m")
			got, ok := chooseEntry(entries, plan, false)
			switch {
			case ok != (tt.want >= 0):
				t.Errorf("%s (%s): used %v (%+v), want %v", tt.name, order, ok, got, tt.want >= 0)
			case ok && got.Writer != tt.entries[tt.want].Writer:
				t.Errorf("%s (%s): used entry %s, want %d", tt.name, order, got.Writer, tt.want)
			}
			if doubts := strings.Join(openDoubts(entries), " "); !ok && doubts != tt.doubts {
				t.Errorf("%s (%s): doubts %q, want %q", tt.name, order, doubts, tt.doubts)
			}
			slices.Reverse(prev)
		}
	}
}

// TestChooseEntryAfterRemoval checks that an old Survived is not used again when the store removes package
// hashes because there are too many, although a newer result of another mutant has the same hash as the old one,
// and the entry that keeps it from being used does not.
func TestChooseEntryAfterRemoval(t *testing.T) {
	hashes := map[string]string{"TestA": "a"}
	plan := cache.Plan{ScopeHash: "now", Tests: []string{"TestA"}, Alone: []string{"TestA"}, TestHashes: hashes}
	entry := func(st Status) cache.Entry {
		return cache.Entry{ScopeHash: "now", Status: st.String(), Tests: []string{"TestA"}, TestHashes: hashes}
	}
	unchecked, killed := entry(Survived), entry(Killed)
	unchecked.Unchecked, killed.KilledBy = []string{"TestA"}, "TestA"
	for name, guard := range map[string]cache.Entry{"Unchecked": unchecked, "Killed": killed} {
		dir := t.TempDir()
		save := func(fp string, whole bool, key string, e cache.Entry) {
			t.Helper()
			e.Fingerprint = fp
			if err := cache.OpenSegments(dir, "", "env").Save(cache.Update{PkgPath: "p", Fingerprint: fp, Whole: whole, Entries: map[string]cache.Entry{key: e}}); err != nil {
				t.Fatal(err)
			}
		}
		used := func() bool {
			_, ok := chooseEntry(entriesOf(cache.OpenSegments(dir, "", "env").Candidates("p", "cc"), "m"), plan, false)
			return ok
		}
		save("aa", true, "m", entry(Survived))
		if !used() {
			t.Errorf("%s: a single Survived is not used", name)
		}
		save("bb", true, "m", guard)
		save("aa", false, "other", killed)
		for i := range 40 {
			if used() {
				t.Errorf("%s: the old Survived is used after %d more package hashes", name, i)
				break
			}
			save(fmt.Sprintf("%04x", i), false, "other", killed)
		}
	}
}

// TestChooseEntryHiddenDoubts checks that a doubt in the store still counts after another entry with the same
// package hash has replaced the one with the doubt, unless that entry or one in between settles it.
func TestChooseEntryHiddenDoubts(t *testing.T) {
	hashes := map[string]string{"TestA": "a", "TestB": "b"}
	plan := cache.Plan{ScopeHash: "now", Tests: []string{"TestA", "TestB"}, Alone: []string{"TestA", "TestB"}, TestHashes: hashes, Timeout: 8 * time.Second}
	type saved struct {
		fp   string
		seed bool
		e    cache.Entry
	}
	entry := func(fp string, st Status, change ...func(*cache.Entry)) saved {
		e := cache.Entry{Fingerprint: fp, ScopeHash: "now", Status: st.String(), Tests: []string{"TestA", "TestB"}, TestHashes: hashes}
		for _, c := range change {
			c(&e)
		}
		return saved{fp: fp, e: e}
	}
	inSeed := func(s saved) saved { s.seed = true; return s }
	doubt := func(e *cache.Entry) { e.Unchecked = []string{"TestA"} }
	onlyB := func(e *cache.Entry) { e.Tests = []string{"TestB"} }
	unstamped := func(e *cache.Entry) { e.Fingerprint = "" }
	byA := func(e *cache.Entry) { e.KilledBy = "TestA" }
	newA := func(e *cache.Entry) { e.TestHashes = map[string]string{"TestA": "new", "TestB": "b"} }
	// The limit is too short for the plan, and TestB was rewritten since, so neither entry can be used now.
	short := func(e *cache.Entry) { e.Limit, e.DefaultLimit = time.Second, 5*time.Second }
	byOldB := func(e *cache.Entry) {
		e.KilledBy, e.TestHashes = "TestB", map[string]string{"TestA": "a", "TestB": "old"}
	}
	for _, tt := range []struct {
		name    string
		entries []saved // the oldest first
		want    string  // package hash of the entry to use, if any
		doubts  string
	}{
		{"Timeout", []saved{entry("aa", Survived), entry("bb", Survived, doubt), entry("bb", Timeout, short)}, "", "TestA"},
		{"Killed by another test", []saved{entry("aa", Survived), entry("bb", Survived, doubt), entry("bb", Killed, byOldB)}, "", "TestA"},
		{"NoCoverage", []saved{entry("aa", Survived), entry("bb", Survived, doubt), entry("bb", NoCoverage)}, "", "TestA"},
		{"CompileError", []saved{entry("aa", Survived), entry("bb", Survived, doubt), entry("bb", CompileError)}, "", "TestA"},
		{"without the test", []saved{entry("aa", Survived), entry("bb", Survived, doubt), entry("bb", Survived, onlyB)}, "", "TestA"},
		{"no package hash", []saved{entry("aa", Survived), entry("bb", Survived, doubt), entry("bb", Survived, onlyB, unstamped)}, "", "TestA"},
		{"newer in the seed", []saved{entry("bb", Survived, doubt), entry("bb", Timeout, short), inSeed(entry("aa", Survived))}, "", "TestA"},
		{"newer in the seed with the same hash", []saved{entry("bb", Survived, doubt), entry("bb", Timeout, short), inSeed(entry("bb", Survived))}, "", "TestA"},
		{"about a test not used, newer in the seed", []saved{entry("bb", Survived, func(e *cache.Entry) { e.Unchecked = []string{"TestC"} }), entry("bb", Timeout, short), inSeed(entry("bb", Survived))}, "bb", "TestC"},
		{"newer in the seed, after one that is settled", []saved{entry("bb", Survived, doubt), entry("dd", Survived), inSeed(entry("bb", Survived, doubt))}, "", "TestA"},
		{"newer in the seed about a test not used, after one that is settled", []saved{entry("bb", Survived, doubt), entry("dd", Survived), inSeed(entry("bb", Survived, func(e *cache.Entry) { e.Unchecked = []string{"TestC"} }))}, "", "TestC"},
		{"older than the result", []saved{entry("bb", Survived, doubt), entry("bb", Timeout, short), entry("aa", Survived)}, "aa", ""},
		{"settled with another hash", []saved{entry("aa", Survived), entry("bb", Survived, doubt), entry("bb", Timeout, short), entry("dd", Survived)}, "dd", ""},
		{"settled, newer in the seed", []saved{entry("aa", Survived, doubt), entry("aa", Survived), inSeed(entry("aa", Survived))}, "aa", ""},
		{"settled, then Timeout", []saved{entry("aa", Survived), entry("bb", Survived, doubt), entry("bb", Survived), entry("bb", Timeout, short)}, "aa", ""},
		{"settled with the test rewritten", []saved{entry("aa", Survived), entry("bb", Survived, doubt, newA), entry("bb", Survived, newA)}, "", ""},
		{"settled with the test rewritten, then CompileError", []saved{entry("aa", Survived), entry("bb", Survived, doubt, newA), entry("bb", Killed, byA, newA), entry("bb", CompileError)}, "", ""},
		{"settled with another hash and the test rewritten", []saved{entry("aa", Survived), entry("bb", Survived, doubt, newA), entry("dd", Survived, newA)}, "", ""},
		{"newer Killed in the seed", []saved{entry("bb", Survived, doubt), entry("aa", Survived), inSeed(entry("bb", Killed, byA))}, "", ""},
		{"settled by Killed, newer Survived in the seed", []saved{entry("aa", Survived, doubt), entry("bb", Killed, byA), inSeed(entry("aa", Survived))}, "", ""},
		{"newer in the seed with the same hash, nothing in between", []saved{entry("bb", Survived, doubt), inSeed(entry("bb", Survived))}, "", "TestA"},
		{"newer Killed in the seed with the same hash, nothing in between", []saved{entry("bb", Survived, doubt), inSeed(entry("bb", Killed, byA))}, "", "TestA"},
	} {
		for _, combined := range []bool{false, true} {
			dirs := map[bool]string{false: t.TempDir(), true: t.TempDir()}
			save := func(s saved, key string) {
				t.Helper()
				// The other directory is only there to make the time go past what is in it.
				u := cache.Update{PkgPath: "p", Fingerprint: s.fp, Entries: map[string]cache.Entry{key: s.e}, QuietTests: map[string][]string{key: s.e.Tests}}
				if err := cache.OpenSegments(dirs[s.seed], dirs[!s.seed], "env").Save(u); err != nil {
					t.Fatal(err)
				}
			}
			for _, s := range tt.entries {
				save(s, "m")
			}
			for i, s := range tt.entries {
				if combined && !slices.ContainsFunc(tt.entries[:i], func(o saved) bool { return o.fp == s.fp && o.seed == s.seed }) {
					for range 4 { // enough for the store to combine them
						save(s, "other")
					}
				}
			}
			entries := entriesOf(cache.OpenSegments(dirs[false], dirs[true], "env").Candidates("p", "cc"), "m")
			got, ok := chooseEntry(entries, plan, false)
			if ok != (tt.want != "") || got.Fingerprint != tt.want && ok {
				t.Errorf("%s (combined %v): used %v (%+v), want %q", tt.name, combined, ok, got, tt.want)
			}
			if doubts := strings.Join(openDoubts(entries), " "); doubts != tt.doubts {
				t.Errorf("%s (combined %v): doubts %q, want %q", tt.name, combined, doubts, tt.doubts)
			}
		}
	}
}

const candPkg = "example.com/cand"

var candModule = map[string]string{
	"go.mod":    "module example.com/cand\n\ngo 1.22\n",
	"a.go":      "package cand\n\nfunc F(n int) bool { return n > 0 }\n\nfunc G(n int) bool { return n < 0 }\n\nfunc H() int { return 0 }\n",
	"a_test.go": "package cand\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) {}\n\nfunc TestG(t *testing.T) {}\n",
}

func candWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{candPkg: {{name: "TestF", covers: []string{"F", "H"}}, {name: "TestG", covers: []string{"G"}}}}
}

// expectReused checks how many mutants of each of the functions F and G, which have 5 each, were reused.
func expectReused(t *testing.T, step string, got map[string]MutantResult, f, g int) {
	t.Helper()
	n := map[string]int{}
	for name, r := range byName(got) {
		if r.Reused {
			n[name[:1]]++
		}
	}
	if len(got) != 10 || n["F"] != f || n["G"] != g {
		t.Errorf("%s: %d mutants, reused %d of F and %d of G, want 10, %d, and %d", step, len(got), n["F"], n["G"], f, g)
	}
}

// TestRunCandidatesBranches checks that a run uses the results that an earlier one got for the same code of
// a function, although a run on another branch, where the function is different, came in between, and nothing
// else is the same as at that time.
func TestRunCandidatesBranches(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, candModule, candWorld())
	test := c.f.test(candPkg, "TestF")
	test.survive = []string{"F >→>="}
	_, first := c.run()

	c.edit("a.go", "return n > 0", "return n > 1")
	test.survive = nil
	_, other := c.run()
	expectReused(t, "other branch", other, 0, 5)
	if r := byName(other)["F >→>="]; r.Status != Killed {
		t.Fatalf("other branch: F >→>=: %s, want Killed", r.Status)
	}

	c.edit("a.go", "return n > 1", "return n > 0")
	c.edit("a.go", "return 0 }", "return 1 }")
	rep, got := c.run()
	expectReused(t, "first branch, another function edited", got, 5, 5)
	sameStatus(t, "first branch, another function edited", first, got)
	if rep.TestRuns != 0 {
		t.Errorf("first branch, another function edited: %d launches, want none", rep.TestRuns)
	}
}

// TestRunCandidatesDisagree checks when a mutant that is Killed according to one previous result and
// Survived according to another one is evaluated again.
func TestRunCandidatesDisagree(t *testing.T) {
	parallelRun(t)
	survivors := func(c *fakeEnv, names ...string) { c.f.test(candPkg, "TestF").survive = names }
	status := func(step string, got map[string]MutantResult, want Status) {
		t.Helper()
		if r := byName(got)["F >→>="]; r.Status != want {
			t.Errorf("%s: F >→>=: %s, want %s", step, r.Status, want)
		}
	}
	t.Run("same package hash", func(t *testing.T) {
		c := newFakeEnv(t, candModule, candWorld())
		_, got := c.run()
		status("first run", got, Killed)
		survivors(c, "F >→>=")
		cfg := c.config()
		cfg.NoReuse = true
		_, got = c.runConfig(cfg)
		status("run without reuse", got, Survived)
		c.edit("a.go", "return 0 }", "return 1 }")
		rep, got := c.run()
		expectReused(t, "another function edited", got, 5, 5)
		status("another function edited", got, Survived)
		if rep.TestRuns != 0 {
			t.Errorf("another function edited: %d launches, want none", rep.TestRuns)
		}
	})
	t.Run("different package hashes", func(t *testing.T) {
		c := newFakeEnv(t, candModule, candWorld())
		c.run()
		// H, which F could call, changes the verdict.
		survivors(c, "F >→>=")
		c.edit("a.go", "return 0 }", "return 1 }")
		cfg := c.config()
		cfg.NoReuse = true
		_, got := c.runConfig(cfg)
		status("run without reuse", got, Survived)
		for i, want := range []Status{Killed, Survived} {
			step := fmt.Sprintf("another function edited, %s now", want)
			survivors(c)
			if want == Survived {
				survivors(c, "F >→>=")
			}
			c.edit("a.go", fmt.Sprintf("return %d }", i+1), fmt.Sprintf("return %d }", i+2))
			c.f.takeRuns()
			_, got := c.run()
			expectReused(t, step, got, 4, 5)
			status(step, got, want)
			if runs := c.f.takeRuns(); len(runs) == 0 || slices.ContainsFunc(runs, func(r string) bool { return !strings.HasSuffix(r, ">→>=") }) {
				t.Errorf("%s: mutants run %q, want only F >→>=", step, runs)
			}
		}
	})
	t.Run("Timeout", func(t *testing.T) {
		c := newFakeEnv(t, candModule, candWorld())
		survivors(c, "F >→>=")
		c.f.test(candPkg, "TestF").took = 2 * time.Second
		cfg := c.config()
		cfg.Timeout = time.Second
		_, got := c.runConfig(cfg)
		status("--timeout 1s", got, Timeout)
		c.edit("a.go", "return 0 }", "return 1 }")
		cfg.Timeout = 8 * time.Second
		_, got = c.runConfig(cfg)
		status("--timeout 8s", got, Survived)
		for i, timeout := range []time.Duration{time.Second, 8 * time.Second} {
			step := fmt.Sprintf("another function edited, --timeout %v", timeout)
			c.edit("a.go", fmt.Sprintf("return %d }", i+1), fmt.Sprintf("return %d }", i+2))
			cfg.Timeout = timeout
			rep, got := c.runConfig(cfg)
			expectReused(t, step, got, 5, 5)
			status(step, got, Survived)
			if rep.TestRuns != 0 {
				t.Errorf("%s: %d launches, want none", step, rep.TestRuns)
			}
		}
	})
}

// TestRunCandidatesDoubts checks how long a doubt about TestF (cache.Entry.Unchecked) lasts, which a run has
// saved for every survivor of F. The doubt keeps the mutants from being reused, also if there is an older
// result without it, until a run settles it. If the doubt is in the store's own directory, a newer result of
// the seed does not settle it. Once it is settled, it does not come back, not even when F is edited.
func TestRunCandidatesDoubts(t *testing.T) {
	parallelRun(t)
	for _, seeded := range []bool{false, true} {
		t.Run(fmt.Sprintf("seed %v", seeded), func(t *testing.T) {
			c := newFakeEnv(t, candModule, candWorld())
			c.f.test(candPkg, "TestF").weak = true
			cfg := c.config()
			// run edits H, runs, and returns the open doubts about the mutants of F that the run found.
			version := 0
			run := func(step string, cfg Config, addDoubt bool, reused int) []string {
				t.Helper()
				c.edit("a.go", fmt.Sprintf("return %d }", version), fmt.Sprintf("return %d }", version+1))
				version++
				s := &doubtStore{addDoubt: addDoubt}
				cfg.wrapStore = func(st cache.Store) cache.Store { s.Store = st; return s }
				_, got := c.runConfig(cfg)
				expectReused(t, step, got, reused, map[bool]int{true: 5}[len(s.found) > 0])
				var doubts []string
				for name, r := range byName(got) {
					if strings.HasPrefix(name, "F ") && len(s.found[r.Key]) > 0 {
						doubts = append(doubts, strings.Join(s.found[r.Key], " "))
					}
				}
				return doubts
			}
			run("first run", cfg, false, 0)
			// Without the doubt, this one reuses everything.
			run("run that saves a doubt", cfg, true, 5)
			if seeded {
				other := cfg
				other.CacheDir = t.TempDir()
				run("run with another store", other, false, 0)
				cfg.CacheSeedDir = other.CacheDir
			}
			if doubts := run("after the doubt", cfg, false, 0); !slices.Equal(doubts, slices.Repeat([]string{"TestF"}, 5)) {
				t.Errorf("after the doubt: open doubts %q, want TestF for each of the 5 mutants", doubts)
			}
			if doubts := run("settled", cfg, false, 5); len(doubts) > 0 {
				t.Errorf("settled: open doubts %q", doubts)
			}
			c.edit("a.go", "return n > 0", "return n > 1")
			if doubts := run("function edited", cfg, false, 0); len(doubts) > 0 {
				t.Errorf("function edited: open doubts %q", doubts)
			}
		})
	}
}

// TestRunStage1Doubts checks that a run whose package hash has results for all mutants does not simply reuse them
// if there is a doubt about one of them in results with another hash: it evaluates that mutant only, and the next
// run reuses everything again without building anything. If the results are from the seed, this also goes for an
// older doubt in the store's own directory. If a run with a third hash has settled the doubt, nothing is run.
func TestRunStage1Doubts(t *testing.T) {
	parallelRun(t)
	const name = "F >→>="
	for _, tt := range []struct {
		name            string
		seeded, settled bool
	}{{name: "own directory"}, {name: "seed", seeded: true}, {name: "settled", settled: true}} {
		t.Run(tt.name, func(t *testing.T) {
			c := newFakeEnv(t, candModule, candWorld())
			c.f.test(candPkg, "TestF").weak = true
			c.f.test(candPkg, "TestG").weak = true
			version := 0
			edit := func(to int) {
				c.edit("a.go", fmt.Sprintf("return %d }", version), fmt.Sprintf("return %d }", to))
				version = to
			}
			// run makes a run that saves a doubt about TestF with the mutant whose key is doubt, if not empty.
			var calls *spyStore
			run := func(cfg Config, doubt string) (*Report, map[string]MutantResult) {
				t.Helper()
				calls = spy(&cfg)
				wrap := cfg.wrapStore
				cfg.wrapStore = func(st cache.Store) cache.Store {
					st = wrap(st)
					calls.before = func(updates []cache.Update) {
						for _, u := range updates {
							if e, ok := u.Entries[doubt]; ok {
								e.Unchecked = []string{"TestF"}
								u.Entries[doubt] = e
							}
						}
					}
					return st
				}
				c.f.takeRuns()
				return c.runConfig(cfg)
			}
			all := func(step string, rep *Report, got map[string]MutantResult) {
				t.Helper()
				expectReused(t, step, got, 5, 5)
				if rep.Builds != 0 || rep.TestRuns != 0 {
					t.Errorf("%s: %d builds and %d launches, want none", step, rep.Builds, rep.TestRuns)
				}
				calls.expectCalls(t, step, "current cand", "reused cand", "save")
			}
			cfg := c.config()
			first := cfg
			if tt.seeded {
				first.CacheDir = t.TempDir()
			}
			_, got := run(first, "")
			key := byName(got)[name].Key
			if r := byName(got)[name]; r.Status != Survived {
				t.Fatalf("first run: %s: %s, want Survived", name, r.Status)
			}
			rep, got := run(first, "")
			all("no change", rep, got)

			edit(1)
			run(cfg, key)
			if tt.seeded {
				// Make the first run once more, so that it is the newest.
				edit(0)
				first.NoReuse = true
				run(first, "")
				cfg.CacheSeedDir = first.CacheDir
			}
			if tt.settled {
				edit(2)
				run(cfg, "")
			}
			edit(0)
			rep, got = run(cfg, "")
			if tt.settled {
				all("doubt settled by another state", rep, got)
				return
			}
			expectReused(t, "doubt", got, 4, 5)
			if r := byName(got)[name]; r.Reused || r.Status != Survived {
				t.Errorf("doubt: %s: %s, reused %v", name, r.Status, r.Reused)
			}
			if runs := c.f.takeRuns(); len(runs) == 0 || slices.ContainsFunc(runs, func(r string) bool { return !strings.HasSuffix(r, ">→>=") }) {
				t.Errorf("doubt: mutants run %q, want only %s", runs, name)
			}
			calls.expectCalls(t, "doubt", "current cand", "candidates cand", "save cand:10", "save")
			rep, got = run(cfg, "")
			all("doubt settled", rep, got)
			edit(1)
			_, got = run(cfg, "")
			expectReused(t, "state with the doubt", got, 5, 5)
		})
	}
}

// doubtStore notes the open doubts (openDoubts) about each mutant that a run finds in the store. With
// addDoubt, it saves a doubt about TestF for every mutant that survived it.
type doubtStore struct {
	cache.Store
	addDoubt bool
	found    map[string][]string
}

func (s *doubtStore) Candidates(pkgPath, fp string) []cache.FPCandidate {
	prev := s.Store.Candidates(pkgPath, fp)
	s.found = map[string][]string{}
	for _, c := range prev {
		for key := range c.Mutants {
			s.found[key] = openDoubts(entriesOf(prev, key))
		}
	}
	return prev
}

func (s *doubtStore) Save(updates ...cache.Update) error {
	for _, u := range updates {
		for key, e := range u.Entries {
			if s.addDoubt && e.Status == Survived.String() && slices.Contains(e.Tests, "TestF") {
				e.Unchecked = []string{"TestF"}
				u.Entries[key] = e
			}
		}
	}
	return s.Store.Save(updates...)
}
