// Package report writes a runner.Report in the forms shown to the user.
//
// There are three formats.
//   - Text: one mutant per line, with the score at the end (default)
//   - JSON: the mutation-testing-elements format (schemaVersion 2), readable by its HTML viewer
//   - GitHub: GitHub Actions workflow commands that attach a warning to the source line of each
//     undetected mutant
//
// For a Survived mutant that is covered by tests but whose value at the mutation site no test
// changed in the recording (no test infected it, so the slow tests were not run;
// runner.MutantResult.Uninfected), every format says so (Text at the end of the line and in the
// count line at the end, JSON in statusReason, GitHub in the warning message). For Survived after
// running only some of the covering tests (runner.MutantResult.Narrowed), the output also avoids
// claiming that all tests passed, and says that only the tests that changed the value in the
// recording were run (Text at the end of the line, JSON in statusReason, GitHub in the warning
// message). For a Survived mutant that was not run because no test can detect it
// (runner.MutantResult.Undetectable), every format says that instead, in the same places as for
// Uninfected.
//
// Columns in JSON and GitHub are counted in UTF-16 units, not bytes (viewers treat them as
// positions in JavaScript strings). The sources are reread for this.
package report
