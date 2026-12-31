package instrument

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"math"

	"github.com/ethiner/gomutator/internal/mutators"
)

// This file finds the mutants that behave like the original in every run of the program
// (Mutant.Equivalent). No test can detect such a mutant, so the runner does not run it. There are two
// kinds, and both are mutants of a comparison (ROR), or of a condition that consists of one (COND):
//
//   - The operands can never be in a relation for which the original and the mutant differ, because of
//     their types (bounds) or of the loop that the comparison controls (countingLoop).
//   - They can, but then it makes no difference which way the program goes (clamp).
//
// A mutant that is marked by mistake hides a gap in the tests, and one that is not marked only costs
// time. So every rule relies only on what the types and the syntax prove, and leaves out everything
// else.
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
	relAll = 1<<iota - 1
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

// mirrored returns the relations of b and a, given those of a and b.
func mirrored(rel int) int {
	out := rel &^ (relLT | relGT)
	if rel&relLT != 0 {
		out |= relGT
	}
	if rel&relGT != 0 {
		out |= relLT
	}
	return out
}

// markEquivalent sets Equivalent of the mutants of the site s, which replace the comparison e of an
// ordered type. holds has the relations for which each of them is true. A mutant is equivalent if
// they are the same ones as for the original, of the relations that matter (possibleRelations).
func (pl *planner) markEquivalent(s *Site, e *ast.BinaryExpr, holds ...int) {
	possible := pl.possibleRelations(e)
	for i, rel := range holds {
		s.Mutants[i].Equivalent = (relationsOf(e.Op)^rel)&possible == 0
	}
}

// markCond is markEquivalent for the mutants true and false of the condition c of an if or for, if it
// is a comparison of an ordered type.
func (pl *planner) markCond(s *Site, c ast.Expr) {
	e, ok := ast.Unparen(c).(*ast.BinaryExpr)
	if !ok {
		return
	}
	if _, kind := mutators.ROR(e, pl.p.Info); kind == mutators.ROROrdered {
		pl.markEquivalent(s, e, relAll, 0)
	}
}

// possibleRelations returns the relations of the operands of the comparison e of an ordered type for
// which the result can matter, as far as it can tell. Leaving out one takes a proof that the operands
// are never in it, or that the program does the same for both results. Replacing the operator does not
// change how the operands are evaluated, so their side effects and panics do not matter.
func (pl *planner) possibleRelations(e *ast.BinaryExpr) int {
	if b, ok := pl.p.Info.TypeOf(e.X).Underlying().(*types.Basic); !ok || b.Info()&(types.IsInteger|types.IsString) == 0 {
		return relAll // a floating-point number can be a NaN or an infinity
	}
	possible := relLT | relEQ | relGT
	if c := pl.p.Info.Types[e.Y].Value; c != nil {
		possible = pl.relationsTo(e.X, c)
	} else if c := pl.p.Info.Types[e.X].Value; c != nil {
		possible = mirrored(pl.relationsTo(e.Y, c))
	}
	return possible &^ pl.harmless[e]
}

// relationsTo returns the relations that x, an integer or a string that is not constant, can be in to
// the constant c, given the bounds of x.
func (pl *planner) relationsTo(x ast.Expr, c constant.Value) int {
	rel := relLT | relEQ | relGT
	lo, hi := pl.bounds(x)
	if lo == nil || lo.Kind() != c.Kind() {
		return rel
	}
	if !constant.Compare(lo, token.LSS, c) {
		rel &^= relLT
	}
	if hi != nil && !constant.Compare(c, token.LSS, hi) {
		rel &^= relGT
	}
	return rel
}

// bounds returns the least and the greatest value that the expression x can have, or nil where it does
// not know one that is the same on every platform:
//
//   - A result of the len or cap builtin is never negative. (This is not known of a method such as Len.)
//   - No string is less than the empty one.
//   - An integer is within the range of its type. The sizes of int, uint and uintptr depend on the
//     platform, so all that is known of them is that the unsigned ones are never negative.
//
// The type of a type parameter is not known.
func (pl *planner) bounds(x ast.Expr) (lo, hi constant.Value) {
	signed := func(bits int) (lo, hi constant.Value) {
		return constant.MakeInt64(math.MinInt64 >> (64 - bits)), constant.MakeInt64(math.MaxInt64 >> (64 - bits))
	}
	unsigned := func(bits int) (lo, hi constant.Value) {
		return constant.MakeInt64(0), constant.MakeUint64(math.MaxUint64 >> (64 - bits))
	}
	if pl.lengthArg(x) != nil {
		return constant.MakeInt64(0), nil
	}
	b, ok := pl.p.Info.TypeOf(x).Underlying().(*types.Basic)
	if !ok {
		return nil, nil
	}
	switch b.Kind() {
	case types.String:
		return constant.MakeString(""), nil
	case types.Uint, types.Uintptr:
		return constant.MakeInt64(0), nil
	case types.Int8:
		return signed(8)
	case types.Int16:
		return signed(16)
	case types.Int32:
		return signed(32)
	case types.Int64:
		return signed(64)
	case types.Uint8:
		return unsigned(8)
	case types.Uint16:
		return unsigned(16)
	case types.Uint32:
		return unsigned(32)
	case types.Uint64:
		return unsigned(64)
	}
	return nil, nil
}

// clamp finds an if statement that only sets a variable to the value that it is compared with, such as
//
//	if x < c {
//		x = c
//	}
//
// If x and c are equal, the body changes nothing, so it does not matter whether it runs (harmless).
// This takes all of the following.
//
//   - There is no else, which would run instead of the body.
//   - x is a variable that only this function can see (private). Another goroutine could read any other
//     one at the same time, and then the race detector tells apart whether the body writes to it. An
//     assignment to a map element can also add the element.
//   - c is a constant or another such variable, so that it still has the same value in the body.
//   - Both are integers. Floating-point numbers can be equal and differ (0.0 and -0.0), and so can
//     strings in where their bytes are.
func (pl *planner) clamp(s *ast.IfStmt) {
	cmp, ok := ast.Unparen(s.Cond).(*ast.BinaryExpr)
	if !ok || s.Else != nil || len(s.Body.List) != 1 {
		return
	}
	set, ok := s.Body.List[0].(*ast.AssignStmt)
	if !ok || set.Tok != token.ASSIGN || len(set.Lhs) != 1 || len(set.Rhs) != 1 {
		return
	}
	x, c := set.Lhs[0], set.Rhs[0]
	if v := pl.private(x); v == nil || !isInteger(v.Type()) {
		return
	}
	if pl.same(cmp.X, x) && pl.same(cmp.Y, c) || pl.same(cmp.X, c) && pl.same(cmp.Y, x) {
		pl.harmless[cmp] |= relEQ
	}
}

// same reports whether a and b are the same private variable, or the same constant expression of the
// same type.
func (pl *planner) same(a, b ast.Expr) bool {
	a, b = ast.Unparen(a), ast.Unparen(b)
	if v := pl.private(a); v != nil {
		return v == pl.private(b)
	}
	ta, tb := pl.p.Info.Types[a], pl.p.Info.Types[b]
	return ta.Value != nil && tb.Value != nil && types.Identical(ta.Type, tb.Type) &&
		constant.Compare(ta.Value, token.EQL, tb.Value) && types.ExprString(a) == types.ExprString(b)
}

// countingLoop finds a loop that counts up to n:
//
//	for i := s; i < n; i++ {
//	}
//
// The condition is never evaluated with i greater than n (harmless), because i starts at n or less, only
// i++ changes it, and i++ only runs if i was less than n. So it does not matter that != is true for a
// greater i. This also holds if n is the greatest value of its type, because i++ does not run any more
// when i has reached it. The condition can also be written as n > i. This takes all of the following.
//
//   - i is a private integer variable, and nothing but i++ assigns to it.
//   - n does not change in the loop, and s <= n is known (startsWithin).
func (pl *planner) countingLoop(s *ast.ForStmt) {
	cmp, ok := ast.Unparen(s.Cond).(*ast.BinaryExpr)
	if !ok {
		return
	}
	var counter, n ast.Expr
	var beyond int
	switch cmp.Op {
	case token.LSS:
		counter, n, beyond = cmp.X, cmp.Y, relGT
	case token.GTR:
		counter, n, beyond = cmp.Y, cmp.X, relLT
	default:
		return
	}
	i := pl.private(counter)
	if i == nil || !isInteger(i.Type()) {
		return
	}
	init, ok := s.Init.(*ast.AssignStmt)
	if !ok || init.Tok != token.DEFINE || len(init.Lhs) != 1 || len(init.Rhs) != 1 {
		return
	}
	if id, ok := init.Lhs[0].(*ast.Ident); !ok || pl.p.Info.Defs[id] != i {
		return
	}
	post, ok := s.Post.(*ast.IncDecStmt)
	if !ok || post.Tok != token.INC || varOf(pl.p.Info, post.X) != i || assigns(pl.p.Info, s, i, post) {
		return
	}
	if pl.startsWithin(s, init.Rhs[0], n) {
		pl.harmless[cmp] |= beyond
	}
}

// startsWithin reports whether start <= n holds when the loop s starts, and n has the same value each
// time that the condition of s is evaluated. It knows these cases:
//
//   - Both are constants.
//   - start is 0, and n is the length or capacity of a private slice, array, or string variable that the
//     loop does not assign to. The length of a map or a channel changes without an assignment.
//   - start is 0, and n is a private unsigned variable that the loop does not assign to. A signed n could
//     be negative. The loop would not run then, but with != it would run until i overflows.
func (pl *planner) startsWithin(s *ast.ForStmt, start, n ast.Expr) bool {
	from := pl.p.Info.Types[start].Value
	if from == nil {
		return false
	}
	if to := pl.p.Info.Types[n].Value; to != nil {
		return constant.Compare(from, token.LEQ, to)
	}
	if !isZero(from) {
		return false
	}
	var v *types.Var
	if arg := pl.lengthArg(n); arg != nil {
		if v = pl.private(arg); v == nil || !hasFixedLength(v.Type()) {
			return false
		}
	} else if v = pl.private(n); v == nil || !isUnsigned(v.Type()) {
		return false
	}
	return !assigns(pl.p.Info, s, v, nil)
}

// isZero reports whether the constant v is the number 0. constant.ToInt returns an unknown value for a
// constant that is not an integer (0.5, a string, or a boolean), and constant.Sign returns 0 for it,
// so the kind has to be checked.
func isZero(v constant.Value) bool {
	v = constant.ToInt(v)
	return v.Kind() == constant.Int && constant.Sign(v) == 0
}

// isInteger reports whether the underlying type of t is an integer type (not for a type parameter).
func isInteger(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsInteger != 0
}

// isUnsigned reports whether the underlying type of t is an unsigned integer type (not for a type
// parameter).
func isUnsigned(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsUnsigned != 0
}

// hasFixedLength reports whether the length and the capacity of a variable of type t can only change if
// something is assigned to it.
func hasFixedLength(t types.Type) bool {
	switch t := t.Underlying().(type) {
	case *types.Slice, *types.Array:
		return true
	case *types.Basic:
		return t.Info()&types.IsString != 0
	}
	return false
}

// lengthArg returns the argument if e is a call of the builtin len or cap, and nil otherwise.
func (pl *planner) lengthArg(e ast.Expr) ast.Expr {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return nil
	}
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if !ok {
		return nil
	}
	if b, ok := pl.p.Info.Uses[id].(*types.Builtin); !ok || b.Name() != "len" && b.Name() != "cap" {
		return nil
	}
	return call.Args[0]
}
