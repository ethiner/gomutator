package mutators

import (
	"go/ast"
	"go/token"
	"go/types"
)

// RORName is the name of the mutator that replaces comparison operators.
const RORName = "ROR"

// Comparisons holds the comparison operators that ROR handles. The order corresponds to the
// operator numbers in the runtime.
var Comparisons = []token.Token{token.LSS, token.LEQ, token.GTR, token.GEQ, token.EQL, token.NEQ}

// Mutation is one candidate mutation.
type Mutation struct {
	Mutator     string
	Original    token.Token
	Replacement token.Token
}

// RORReplacements returns the operators that replace the comparison operator op, in a fixed order.
// It returns nil if op is not a comparison operator.
func RORReplacements(op token.Token) []token.Token {
	if OpIndex(op) < 0 {
		return nil
	}
	out := make([]token.Token, 0, len(Comparisons)-1)
	for _, c := range Comparisons {
		if c != op {
			out = append(out, c)
		}
	}
	return out
}

// OpIndex returns the position of op in Comparisons, or -1 if it is not found.
func OpIndex(op token.Token) int {
	for i, c := range Comparisons {
		if c == op {
			return i
		}
	}
	return -1
}

// RORKind is the kind of a comparison, which decides how it is instrumented.
type RORKind int

const (
	RORNone RORKind = iota
	// ROROrdered is a comparison whose operands are both of ordered basic types. It is replaced by
	// the other five comparison operators.
	ROROrdered
	// ROREquality is == or != that is not ROROrdered. == and != are swapped (one mutant).
	ROREquality
)

// ROR returns the candidate mutations for the comparison e and the kind of the comparison. For an
// expression that does not qualify, it returns nil and RORNone.
//
// A comparison whose operands are both of ordered basic types (integers, floating-point numbers,
// strings, and named types based on them) is ROROrdered and is replaced by the other five
// comparison operators. Any other == or != is ROREquality, and == and != are only swapped
// (pointers, interfaces, channels, structs, arrays, bool, complex numbers, comparisons with nil,
// type parameters, and so on). Constant expressions do not qualify in either case.
//
// The type of the result is not checked. For ROROrdered sites whose result is used as a type other
// than bool (such as type MyBool bool), the instrumentation detects this with ResultIsBool and
// wraps them differently.
func ROR(e *ast.BinaryExpr, info *types.Info) ([]Mutation, RORKind) {
	if OpIndex(e.Op) < 0 {
		return nil, RORNone
	}
	if tv, ok := info.Types[e]; ok && tv.Value != nil {
		return nil, RORNone // constant expression
	}
	if isOrdered(info.TypeOf(e.X)) && isOrdered(info.TypeOf(e.Y)) {
		reps := RORReplacements(e.Op)
		out := make([]Mutation, 0, len(reps))
		for _, r := range reps {
			out = append(out, Mutation{Mutator: RORName, Original: e.Op, Replacement: r})
		}
		return out, ROROrdered
	}
	switch e.Op {
	case token.EQL:
		return []Mutation{{Mutator: RORName, Original: token.EQL, Replacement: token.NEQ}}, ROREquality
	case token.NEQ:
		return []Mutation{{Mutator: RORName, Original: token.NEQ, Replacement: token.EQL}}, ROREquality
	}
	return nil, RORNone
}

// ResultIsBool reports whether t, the type of the result of a comparison, is bool or untyped bool.
// Any other ROROrdered comparison would not compile if it were only wrapped in a helper that
// returns bool, so the instrumentation compares the result of the helper with true to turn it back
// into an untyped bool. For an untyped bool expression, go/types records the type determined by
// where it is used.
func ResultIsBool(t types.Type) bool {
	b, ok := t.(*types.Basic)
	return ok && (b.Kind() == types.Bool || b.Kind() == types.UntypedBool)
}

func isOrdered(t types.Type) bool {
	if t == nil {
		return false
	}
	if _, ok := t.(*types.TypeParam); ok {
		return false
	}
	b, ok := t.Underlying().(*types.Basic)
	if !ok {
		return false
	}
	// An untyped constant is fine, because as a call argument it takes the type of the other
	// operand. An untyped non-constant (such as a shift expression) is excluded, because its type
	// may change when it becomes an argument.
	if b.Info()&types.IsUntyped != 0 {
		return false
	}
	return b.Info()&types.IsOrdered != 0
}
