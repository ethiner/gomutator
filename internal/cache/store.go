package cache

import "maps"

// Store keeps the results of earlier runs. internal/runner reads and saves them only through it, one
// package at a time, so that it does not depend on how they are laid out on disk. It is opened for one
// environment (EnvKey): results from another one do not exist as far as its user can tell.
//
// A run looks up a package when it gets to it, and saves it when its verdicts are complete. In between,
// it tells the store about the packages that needed no evaluation (Reused). A Store is not safe for
// concurrent use.
type Store interface {
	// Current returns the previous results of the package pkgPath to look at in stage 1, which can
	// only use entries with the package hash fp. It returns nil if there are none. There may also be
	// entries with other hashes, so the caller has to check Entry.Fingerprint. The caller must not
	// change the result.
	Current(pkgPath, fp string) *Package
	// Previous returns the previous results of the package pkgPath to look at in stage 2, which can
	// use entries with any package hash (Entry.Reusable). It returns nil if there are none. If the
	// store has several entries of a mutant, one with the hash fp is the best choice. The caller must
	// not change the result.
	Previous(pkgPath, fp string) *Package
	// Reused says that the results of the package pkgPath with the hash fp were used in stage 1. They
	// are in the store already, so there is nothing to save. If the run looked at every mutant of
	// the package, all holds their keys, and entries with other keys are obsolete. Otherwise, all is
	// nil.
	Reused(pkgPath, fp string, all []string)
	// Save saves updates, at most one for each package, and returns once they are on disk. There may
	// be none, in which case the store only does what it has to do at the end of a run. If Save fails,
	// any part of updates may have been saved, and the caller can pass them again.
	Save(updates ...Update) error
}

// Update is what one run has to add to the results of one package.
type Update struct {
	PkgPath string
	// Fingerprint is the package hash of this run. Whether stage 1 may use an entry depends on
	// Entry.Fingerprint alone, which can be empty instead.
	Fingerprint string
	// Entries holds, by key, the entries that this run evaluated or revalidated. Entries that are only
	// in the store are not copied into it. It belongs to the store once it is passed to Save.
	Entries map[string]Entry
	// Whole means that Entries has an entry for every mutant of the package, so that all other
	// entries of the package are obsolete. Otherwise, the others stay as they are.
	Whole bool
	// Warnings replaces Package.Warnings.
	Warnings []string
	// QuietTests holds, by key, tests that this run saw pass with the mutant while nothing else was
	// running. No doubt of another run (Entry.Unchecked) about them applies to the entry. It may be nil.
	QuietTests map[string][]string
}

// SnapshotStore is a Store that keeps all packages in one file, a Snapshot. It reads the file once and
// writes all of it on each Save.
type SnapshotStore struct {
	path string
	snap *Snapshot
}

var _ Store = (*SnapshotStore)(nil)

// OpenSnapshot opens the store in the file at path for the environment env. Like Load, it starts empty
// if the file cannot be used.
func OpenSnapshot(path, env string) *SnapshotStore {
	return &SnapshotStore{path: path, snap: Load(path, env)}
}

// Current implements Store. There is only one entry for each mutant, so it is the same as Previous.
func (s *SnapshotStore) Current(pkgPath, _ string) *Package { return s.snap.Packages[pkgPath] }

// Previous implements Store.
func (s *SnapshotStore) Previous(pkgPath, _ string) *Package { return s.snap.Packages[pkgPath] }

// Reused implements Store. The next Save drops the obsolete entries.
func (s *SnapshotStore) Reused(pkgPath, _ string, all []string) {
	if all != nil {
		s.snap.retain(pkgPath, all)
	}
}

// Save implements Store. It writes the file even without updates, because the one on disk may be
// missing or belong to another environment.
func (s *SnapshotStore) Save(updates ...Update) error {
	for _, u := range updates {
		s.snap.Apply(u)
	}
	return s.snap.Save(s.path)
}

// Apply adds u to s: it replaces the entries of the package if u stands for all of it (Update.Whole),
// and otherwise merges those of u into them by key. It does not change the Package that was there.
func (s *Snapshot) Apply(u Update) {
	entries := u.Entries
	if old := s.Packages[u.PkgPath]; old != nil && !u.Whole {
		entries = maps.Clone(old.Mutants)
		if entries == nil {
			entries = map[string]Entry{}
		}
		maps.Copy(entries, u.Entries)
	}
	s.Packages[u.PkgPath] = &Package{Mutants: entries, Warnings: u.Warnings}
}

// retain drops the entries of the package pkgPath whose keys are not in keys. It does not change the
// Package that was there.
func (s *Snapshot) retain(pkgPath string, keys []string) {
	old := s.Packages[pkgPath]
	if old == nil {
		return
	}
	entries := map[string]Entry{}
	for _, k := range keys {
		if e, ok := old.Mutants[k]; ok {
			entries[k] = e
		}
	}
	s.Packages[pkgPath] = &Package{Mutants: entries, Warnings: old.Warnings}
}
