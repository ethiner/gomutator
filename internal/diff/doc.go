// Package diff extracts the changed ranges from git diff and selects the target mutants.
//
// It is used by --since <ref>. The common ancestor of ref and HEAD from git merge-base is the base,
// and the ranges of changed lines come from comparing the base with the working tree using git diff
// -U0. Uncommitted changes are included, and every line of an untracked file counts as changed.
// Mutants are selected not by matching lines but by the overlap between the changed ranges and the
// range of the mutant (from the first to the last line of the mutation site: the whole expression
// for comparisons, arithmetic, logical operators, and !, the assignment statement for assignment
// operators, the condition for COND, the statement for STMT, and the return statement for ZERO). A
// deletion-only change is treated as touching the lines before and after it.
//
// For --include-test-changes, Changes.Under lists the changed files of a directory with both sides of
// their hunks, and Changes.BaseContent reads the version of the base.
package diff
