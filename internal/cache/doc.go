// Package cache saves the previous results as a snapshot and decides whether they can be reused.
//
// The decision has two stages (the caller is internal/runner).
//
//  1. If every entry of the mutants to evaluate was evaluated with the same package hash as this
//     time (non-test sources, test files and testdata, code of imported packages, environment),
//     everything is reused without building or testing. The hash is kept per entry, so this works
//     even after evaluating only some of the mutants with --since. For the code of imported
//     packages, only the packages loaded this time are followed, to any depth. Local dependencies
//     that are not reached this way (packages of the main module and of modules that replace
//     points to a directory) are included by file contents. Files that are not part of the AST of
//     declarations (cgo Go files, go:embed files, and non-Go sources such as .c, .s, .h, and
//     .syso) are included by name and contents. External modules are included by the version that
//     go selected. With --cross-package, a marker for it and the code and tests of the other test
//     sources that link the package are included too.
//  2. Otherwise, the coverage is measured again, and Entry.Reusable decides for each mutant.
//
// Conditions for reuse in stage 2:
//   - Killed: ScopeHash is the same, and the test that killed the mutant still exists, is
//     unchanged, and still covers the position (if that test is unknown, the conditions are those
//     of Survived)
//   - Survived, Timeout: ScopeHash, the set of covering tests, and their contents are the same. For
//     Timeout, this run's limit must also not be longer than the recorded one (the limit of the
//     launch that timed out; Entry.WithinLimit, which is checked in stage 1 too)
//   - NoCoverage, CompileError: not used, because they can be determined again without running
//     anything
//   - Survived from a run that does not select by infection (--no-infection; Entry.NoInfection):
//     not used in a run that selects by infection (so that the mark is shown)
//   - Verdicts narrowed by infection (Entry.Narrowed; Killed, Survived, Timeout): not used in
//     either stage in a run that does not select by infection (--no-infection; checked by the
//     caller, internal/runner). In a run that selects by infection, they are used under the same
//     conditions as the respective verdicts (with the same code and the same tests, the set of
//     infecting tests is assumed to be the same). When reused, the marks (Narrowed and Uninfected)
//     are carried over
//   - Verdicts from running all tests together in one process (Entry.Together): Killed means
//     something different from running tests alone, so they are used only if the mutant is
//     evaluated in the same way this time (checked by the caller, internal/runner). In stage 1, if
//     the package hash is the same, they are reused like any other verdict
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
// development build), or the version of the snapshot format. The module versions of dependencies
// selected by go are included in the package hash (code dependencies) and in the test contents
// (test-only dependencies). The language version of the package's module is included in both. In a
// workspace, go.mod is not part of the key, and these two track it instead (the go.mod files of the
// loaded packages depend on the patterns). The choice of mutators is not included (the caller
// merges the results of a partial run into the previous entries). The CLI saves to .gomutator/ in
// the current directory (with a .gitignore inside).
package cache
