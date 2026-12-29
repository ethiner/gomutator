// Package mutators contains the functions that create candidate mutations (replacement text) from
// AST nodes.
//
// Each mutator is a pure function without side effects. Its inputs are a node and type information
// (go/types), and its output is a list of replacements. The type information is used to avoid
// creating mutations that do not compile as much as possible.
//
// The mutators are the following (All). The comment of each function describes what exactly it
// applies to.
//   - ROR: replaces comparison operators (< <= > >= == !=). == and != on types that are not ordered
//     are only swapped
//   - AOR: replaces arithmetic operators (+ - * / %) and assignment operators (+= -= *= /= %=)
//   - LOR: swaps the logical operators && and ||
//   - NOT: deletes a ! (!x becomes x)
//   - COND: makes the condition of an if or for true or false
//   - STMT: deletes a statement
//   - ZERO: makes the result of a return the zero value
package mutators
