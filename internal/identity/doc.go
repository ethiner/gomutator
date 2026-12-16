// Package identity computes position-independent mutant IDs and per-function hashes.
//
//	MutantKey = hash(package path, function name, AST path within the function, mutator, original, replacement)
//	ScopeHash = hash(normalized AST of the function, without comments and whitespace)
//
// Neither contains line or column numbers, so moving code or editing another function does not
// change the IDs and hashes. The function name includes the receiver type of a method. A top-level
// declaration outside functions is treated as one scope per declaration (one Spec in a var, const,
// or type). Scopes with the same name (such as multiple init functions) are distinguished by the
// caller with a number such as "#2".
package identity
