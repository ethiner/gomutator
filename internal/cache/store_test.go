package cache

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// TestSnapshotStore checks how SnapshotStore puts updates into the file, that it leaves alone what it
// has returned before, and that it writes the file without updates too.
func TestSnapshotStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", FileName)
	entries := func(fp string, keys ...string) map[string]Entry {
		m := map[string]Entry{}
		for _, k := range keys {
			m[k] = Entry{Fingerprint: fp, Status: "Killed"}
		}
		return m
	}
	s := OpenSnapshot(path, "env")
	if s.Current("p", "1") != nil || s.Previous("p", "1") != nil {
		t.Error("an empty store has a package")
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("Save without updates: %v", err)
	}
	if err := s.Save(Update{PkgPath: "p", Entries: entries("1", "a", "b", "c"), Warnings: []string{"old"}}, Update{PkgPath: "q", Entries: entries("1", "a")}); err != nil {
		t.Fatal(err)
	}

	s = OpenSnapshot(path, "env")
	old := s.Current("p", "2")
	want := &Package{Mutants: entries("1", "a", "b", "c"), Warnings: []string{"old"}}
	if !reflect.DeepEqual(old, want) || s.Previous("p", "2") != old {
		t.Errorf("p: %+v, want %+v from both lookups", old, want)
	}
	step := func(name string, updates []Update, p, q *Package) {
		t.Helper()
		if err := s.Save(updates...); err != nil {
			t.Fatal(err)
		}
		if got := Load(path, "env").Packages; !reflect.DeepEqual(got, map[string]*Package{"p": p, "q": q}) {
			t.Errorf("%s: saved %+v and %+v, want %+v and %+v", name, got["p"], got["q"], p, q)
		}
	}
	q := &Package{Mutants: entries("1", "a")}
	merged := entries("1", "a", "b", "c")
	merged["b"] = Entry{Fingerprint: "2", Status: "Killed"}
	step("part of p", []Update{{PkgPath: "p", Entries: entries("2", "b"), Warnings: []string{"new"}}}, &Package{Mutants: merged, Warnings: []string{"new"}}, q)
	s.Reused("p", "1", nil)
	step("part of p reused", nil, &Package{Mutants: merged, Warnings: []string{"new"}}, q)
	delete(merged, "c")
	s.Reused("p", "1", []string{"a", "b", "not saved"})
	s.Reused("unknown", "1", []string{"a"})
	step("all of p reused", nil, &Package{Mutants: merged, Warnings: []string{"new"}}, q)
	step("all of p", []Update{{PkgPath: "p", Entries: entries("3", "a"), Whole: true}}, &Package{Mutants: entries("3", "a")}, q)
	if !reflect.DeepEqual(old, want) {
		t.Errorf("the package returned before changed to %+v", old)
	}
	if got := OpenSnapshot(path, "other").Current("p", "3"); got != nil {
		t.Errorf("another environment: %+v, want nothing", got)
	}
}
