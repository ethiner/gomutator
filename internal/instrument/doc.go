// Package instrument embeds all mutants of a package into its sources in a single transformation
// (mutant switching).
//
// The original files are not modified. The transformed files and a runtime file are written to a
// temporary directory, together with the overlay.json to pass to -overlay of go build. Which mutant
// is active is selected with an environment variable when the test binary runs.
//
// How a mutant is embedded depends on the kind of site.
//   - Expressions (comparisons, arithmetic, conditions of if and for, return results): wrapped in a
//     call to a helper function (the arguments are evaluated only once). Only == and != on types
//     that are not ordered keep the original comparison and become ((a == b) != _gomutator_on(id)),
//     so that the types of the operands and the order of evaluation do not change. Where the result
//     of a comparison of ordered types is used as a named bool type, it becomes (_gomutator_cmp(…)
//     == (0 == 0)) to turn the result back into an untyped bool (the names true and false can be
//     redeclared)
//   - Logical operators: the operator stays, so that the right operand is still evaluated only if the
//     left one does not decide the result, and the operands and the result are wrapped in helpers
//     that invert them if the mutant is active: !(!a && !b) is a || b
//   - !: the operand is wrapped in a helper that inverts it if the mutant is active
//   - Assignment operators (x += y): a call to a helper that takes the address of the left-hand
//     side (which is evaluated only once)
//   - Statements (statement deletion): wrapped as if _gomutator_on(id) {} else { original statement
//     } (no closure is used, so that return, break, goto, and defer keep their meaning)
//
// The runtime file also has a record mode (EnvRecord). The helpers keep returning the original
// value, and the first time the value of a mutant differs from the original value (the mutant is
// infected), its ID is written to a file. The runner uses this to find which mutants each test
// infects and evaluates each mutant only with the tests that infect it (RuntimeSource).
//
// The record mode also counts how often each site is evaluated (its hits). With a mutant active, the
// helpers count the hits of its site, and the process exits when there are more than EnvHitLimit
// allows and it has run for at least the time in EnvHitTime. That way, a mutation that makes a loop run
// forever is found long before a time limit, and one that only makes a short loop longer is not
// mistaken for it.
//
// Some replacements of a comparison operator, or of a condition that is a comparison, behave like the
// original in every run, such as len(s) > 0 → len(s) != 0. They are found from the code and marked
// (Mutant.Equivalent), so that the runner does not run them.
//
// The runtime file and the calls to its helpers need go1.18 (RuntimeLang). The files do not say so
// themselves (a //go:build line would move the lines below it, and an old // +build line would have to
// match it), so whoever builds them passes the version to the compiler for the packages of older
// modules (Instrumenter.OldPackages).
//
// The sites are rewritten by replacing text, not by printing the AST again with go/printer. This
// keeps lines and columns close to the original source and makes it easier to map the positions of
// errors and coverage back.
package instrument
