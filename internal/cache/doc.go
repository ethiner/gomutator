// Package cache saves the previous results and decides whether they can be reused.
//
// Saving goes through Store, which works on one package at a time: the caller looks up the previous
// results of a package and passes the entries that a run adds to them (Update). SegmentStore, which
// internal/runner uses, writes each update to a file of its own and merges them when reading, so that
// several processes can share a directory. It keeps the results for several states of a package side by
// side, combines files as their number grows, and removes results that were not used for a long time
// (Limits, SegmentStore.Prune). Within a package, it only removes the oldest ones, so that no result is used
// again because a newer one that spoke against it is gone.
//
// The decision has two stages (the caller is internal/runner).
//
//  1. If every entry of the mutants to evaluate was evaluated with the same package hash as this
//     time (non-test sources, test files and testdata, code of imported packages, environment),
//     everything is reused without building or testing. The hash is kept per entry, so this works
//     even after evaluating only some of the mutants with --since or --only. For the code of imported
//     packages, only the packages loaded this time are followed, to any depth. Local dependencies
//     that are not reached this way (packages of the main module and of modules that replace
//     points to a directory) are included by file contents. Files that are not part of the AST of
//     declarations (cgo Go files, go:embed files, and non-Go sources such as .c, .s, .h, and
//     .syso) are included by name and contents. External modules are included by the version that
//     go selected. With --cross-package, a marker for it and the code and tests of the other test
//     sources that link the package are included too. The only thing that results with another hash can
//     do is to speak against a Survived: if one of them has a newer doubt (Entry.Unchecked) that is not
//     settled, the package goes to stage 2, which only evaluates the mutants that the doubt is about.
//  2. Otherwise, the coverage is measured again, and Entry.Reusable decides for each mutant and each of
//     its entries. There can be one for each package hash (Store.Candidates), for example of several
//     branches. If more than one can be used, the caller uses the newest, unless they contradict each
//     other or there is a newer doubt (Entry.Unchecked).
//
// Conditions for reuse in stage 2:
//   - Killed by a test that was run alone: ScopeHash is the same, and the test that killed the
//     mutant still exists, is unchanged, still covers the position, and does not fail alone
//   - Killed when all tests of a package were run together in one process (Entry.Together), or by an
//     unknown test: the conditions are those of Survived, because the failure can depend on what the
//     other tests do
//   - Survived, Timeout: ScopeHash, the set of covering tests (or of all tests, if they are also run
//     together), and their contents are the same, and so are the packages whose tests are run
//     together. For Timeout, this run's limit must also not be longer than the recorded one (the
//     limit of the launch that timed out; Entry.WithinLimit, which is checked in stage 1 too),
//     also if the launch was stopped before because it evaluated the mutation site too often
//     (Entry.HitLimit)
//   - NoCoverage, CompileError: not used, because they can be determined again without running
//     anything
//   - Survived from a run that does not select by infection (--no-infection; Entry.NoInfection):
//     not used in a run that selects by infection (so that the mark is shown)
//   - Survived although some tests may have passed only because of other tests that were running
//     (Entry.Unchecked): not used in either stage
//   - Verdicts narrowed by infection (Entry.Narrowed; Killed, Survived, Timeout), and Timeout with
//     Entry.HitLimit: not used in either stage in a run that does not select by infection
//     (--no-infection; checked by the caller, internal/runner). In a run that selects by infection,
//     they are used under the same conditions as the respective verdicts (with the same code and the
//     same tests, the recordings are assumed to be the same). When reused, the marks (Narrowed and
//     Uninfected) are carried over
//
// Warnings are repeated along with the verdicts that they are about: stage 1 prints all warnings of
// the package again (Package.Warnings), and stage 2 only those about tests that had to be retried in
// the coverage measurement, for each verdict obtained with such a test (Entry.Retried). A warning that
// tests detected a mutant only in one process with others is therefore not repeated in stage 2.
//
// The contents of a test also include the other declarations in the test files (helpers, TestMain,
// and so on), the contents of testdata, local packages imported only by tests (and their testdata),
// and files embedded with go:embed. Links in testdata are followed (HashDir). In Entry.Tests and
// the keys of TestHashes, tests of the package itself are given by name only and tests of other
// packages (--cross-package) as "package path.test name".
//
// Everything is invalidated if any of these change: the Go version, build settings such as GOOS,
// go.mod and go.sum (for a single module), go.work, the version of gomutator, the value that
// identifies gomutator (ToolID: version and sum for a release, hash of the executable for a
// development build), or the version of the format of the cache. The module versions of dependencies
// selected by go are included in the package hash (code dependencies) and in the test contents
// (test-only dependencies). The language version of the package's module is included in both. In a
// workspace, go.mod is not part of the key, and these two track it instead (the go.mod files of the
// loaded packages depend on the patterns). go.mod, go.sum, and go.work are included by contents
// (with CRLF read as LF) and not by path, so the results can be reused in another checkout of the
// same module (EnvKey). The choice of mutators is not included (the caller
// merges the results of a partial run into the previous entries).
//
// The CLI saves to the directory given by --cache-dir or EnvDir, or else to gomutator/ in the
// directory that all worktrees of a Git repository share, or else to .gomutator/ in the current
// directory (with a .gitignore inside). If the shared one cannot be written to, the last one is used
// too, with the shared one as its seed. Runs that use a directory at the same time do not get in
// each other's way, but the CLI tells the user about it (SegmentStore.Announce), because they slow
// each other down.
package cache
