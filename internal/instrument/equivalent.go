package instrument

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"

	"github.com/ethiner/gomutator/internal/mutators"
)

// This file finds the mutants of comparisons (ROR) that give the same result as the original in
// every run of the program (Mutant.Equivalent), because the operands can never be in a relation for
// which the two operators differ. No test can detect such a mutant, so the runner does not run it.
//
// There is no such case for the other mutators. In particular, a constant operand does not make the
// mutant of a logical operator (LOR) equivalent: true && x is x, but true || x is true. Deleting a !
// (NOT) always changes the value, also in !!x.

// Relations between the two operands of a comparison of an ordered type, as bits: less, equal,
// greater, and unordered (one of them is a NaN).
const (
	relLT = 1 << iota
	relEQ
	relGT
	relUN
)

// relationsOf returns the relations for which the comparison operator op is true.
func relationsOf(op token.Token) int {
	switch op {
	case token.LSS:
		return relLT
	case token.LEQ:
		return relLT | relEQ
	case token.GTR:
		return relGT
	case token.GEQ:
		return relGT | relEQ
	case token.EQL:
		return relEQ
	case token.NEQ:
		return relLT | relGT | relUN
	}
	return 0
}

// markEquivalent sets Equivalent of the mutants of the site s, which are the mutations ms of the
// comparison e of an ordered type: those whose operator is true for the same ones as the original
// operator, of the relations that the operands can be in.
func (pl *planner) markEquivalent(s *Site, e *ast.BinaryExpr, ms []mutators.Mutation) {
	possible := pl.possibleRelations(e)
	for i, m := range ms {
		s.Mutants[i].Equivalent = (relationsOf(m.Original)^relationsOf(m.Replacement))&possible == 0
	}
}

// possibleRelations returns the relations that the operands of the comparison e of an ordered type
// can be in, as far as it can tell from one of these forms, and all relations otherwise. Replacing
// the operator does not change how the operands are evaluated, so their side effects and panics do
// not matter.
//
//   - A result of the len or cap builtin and the constant 0. The result is never negative. (This is
//     not known of a method such as Len.)
//   - A string and the constant "". No string is less than the empty one.
func (pl *planner) possibleRelations(e *ast.BinaryExpr) int {
	switch {
	case pl.isLeast(e.Y, e.X):
		return relEQ | relGT
	case pl.isLeast(e.X, e.Y):
		return relLT | relEQ
	}
	return relLT | relEQ | relGT | relUN
}

// isLeast reports whether c is a constant that x, the operand it is compared with, is never less
// than: 0 for a result of len or cap, and "" for a string.
func (pl *planner) isLeast(c, x ast.Expr) bool {
	v := pl.p.Info.Types[c].Value
	if v == nil {
		return false
	}
	if v.Kind() == constant.String {
		return constant.StringVal(v) == "" && isString(pl.p.Info.TypeOf(x))
	}
	return isZero(v) && pl.isLength(x)
}

// isZero reports whether the constant v is the number 0. constant.ToInt returns an unknown value for a
// constant that is not an integer (0.5, a string, or a boolean), and constant.Sign returns 0 for it,
// so the kind has to be checked.
func isZero(v constant.Value) bool {
	v = constant.ToInt(v)
	return v.Kind() == constant.Int && constant.Sign(v) == 0
}

// isString reports whether the underlying type of t is string (not for a type parameter).
func isString(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsString != 0
}

// isLength reports whether e is a call of the builtin len or cap.
func (pl *planner) isLength(e ast.Expr) bool {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok {
		return false
	}
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if !ok {
		return false
	}
	b, ok := pl.p.Info.Uses[id].(*types.Builtin)
	return ok && (b.Name() == "len" || b.Name() == "cap")
}
