package cache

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
	//
	// If there is a doubt about a Survived that no result settles, also in results with other hashes, it is
	// in Entry.Unchecked, so that the entry is not used. If there may be one, there is no entry.
	Current(pkgPath, fp string) *Package
	// Candidates returns the previous results of the package pkgPath to look at in stage 2, which can
	// use entries with any package hash (Entry.Reusable), including fp. They are separate for each
	// package hash, with at most one entry of a mutant for each, the newest one, and older doubts, of which
	// some are settled for one version of the test (FPCandidate.Doubts). The caller has to choose between
	// them (EntriesOf), and must not change the result.
	// If any results are left out, so are all older ones that they could speak against. There may be none.
	Candidates(pkgPath, fp string) []FPCandidate
	// Peek returns the same as Candidates, for a caller that only wants to know how mutants were evaluated
	// before, and does not decide with it which results to use. It does not count as a lookup: Save still
	// looks for the doubts that Candidates would have told the caller about.
	Peek(pkgPath, fp string) []FPCandidate
	// Reused says that the results of the package pkgPath with the hash fp were used in stage 1. They
	// are in the store already, so there is nothing to save.
	Reused(pkgPath, fp string)
	// Save saves updates, at most one for each package, and returns once they are on disk. If Save fails,
	// any part of updates may have been saved, and the caller can pass them again. A call without updates
	// says that the run is over, so that the store can tidy up without getting in its way.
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
