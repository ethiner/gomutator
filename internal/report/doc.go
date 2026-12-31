// Package report writes a runner.Report in the forms shown to the user.
//
// There are four formats.
//   - Text: one mutant per line, with the score at the end (default). TextSurvivors leaves out the
//     lines of the mutants that are not undetected
//   - JSON: the mutation-testing-elements format (schemaVersion 2), readable by its HTML viewer
//   - GitHub: GitHub Actions workflow commands that attach a warning to the source line of each
//     undetected mutant
//   - Agent: compact JSON for coding agents, with only the undetected mutants and what is needed to
//     add a test for each. AgentOptions select and limit them, and by default those that no test can
//     detect are only counted
//
// For a Survived mutant that is covered by tests but whose value at the mutation site no test
// changed in the recording (no test infected it, so the slow tests were not run;
// runner.MutantResult.Uninfected), every format says so (Text at the end of the line and in the
// count line at the end, JSON in statusReason, GitHub in the warning message, Agent in statusReason
// and gapKind). For Survived after running only some of the covering tests
// (runner.MutantResult.Narrowed), the output also avoids claiming that all tests passed, and says
// that only the tests that changed the value in the recording were run (Text at the end of the line,
// JSON and Agent in statusReason, GitHub in the warning message). For a Survived mutant that was not
// run because no test can detect it (runner.MutantResult.Undetectable), every format says that
// instead, in the same places as for Uninfected.
//
// Columns in JSON and GitHub are counted in UTF-16 units, not bytes (viewers treat them as
// positions in JavaScript strings). The sources are reread for this. Text and Agent count bytes, as
// the go command does.
package report
