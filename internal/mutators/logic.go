package mutators

import (
	"go/ast"
	"go/token"
	"go/types"
)

// Logical holds the logical operators that LOR handles, which are replaced by each other.
var Logical = []token.Token{token.LAND, token.LOR}

// LORReplacement returns the replacement for the logical operator op: && → || and || → &&.
func LORReplacement(op token.Token) (token.Token, bool) {
	switch op {
	case token.LAND:
		return token.LOR, true
	case token.LOR:
		return token.LAND, true
	}
	return 0, false
}

// LOR returns the candidate mutation for the logical expression e. ok is false if the expression
// does not qualify: it has another operator or is constant. In a chain such as a && b && c, which
// is (a && b) && c, each operator qualifies on its own. The operands stay what they are: replacing the
// first operator gives (a || b) && c.
func LOR(e *ast.BinaryExpr, info *types.Info) (m Mutation, ok bool) {
	repl, ok := LORReplacement(e.Op)
	if !ok || info.Types[e].Value != nil {
		return Mutation{}, false
	}
	return Mutation{Mutator: LORName, Original: e.Op, Replacement: repl}, true
}

// NotTarget reports whether the ! of the expression e can be deleted (NOT). Other unary operators
// and constant expressions do not qualify.
func NotTarget(e *ast.UnaryExpr, info *types.Info) bool {
	return e.Op == token.NOT && info.Types[e].Value == nil
}

// UntypedBool reports whether the boolean expression e has no type of its own, so that it takes the
// one that its context asks for: a comparison, an untyped constant, or an operation on only such
// operands. go/types cannot be asked for this, because it records the type that the expression got
// from the context.
//
// A helper that is generic over the type of its argument gives such an expression the type bool,
// which does not fit where a named bool type (type MyBool bool) is expected, so the instrumentation
// has to turn the result back into an untyped bool.
func UntypedBool(e ast.Expr, info *types.Info) bool {
	switch e := e.(type) {
	case *ast.ParenExpr:
		return UntypedBool(e.X, info)
	case *ast.UnaryExpr:
		return e.Op == token.NOT && UntypedBool(e.X, info)
	case *ast.BinaryExpr:
		return OpIndex(e.Op) >= 0 || UntypedBool(e.X, info) && UntypedBool(e.Y, info)
	case *ast.Ident:
		return isUntypedConst(info.Uses[e])
	case *ast.SelectorExpr:
		return isUntypedConst(info.Uses[e.Sel])
	}
	return false
}

// isUntypedConst reports whether obj is an untyped constant, such as true.
func isUntypedConst(obj types.Object) bool {
	c, ok := obj.(*types.Const)
	if !ok {
		return false
	}
	b, ok := c.Type().(*types.Basic)
	return ok && b.Info()&types.IsUntyped != 0
}

// Skippable reports whether it makes no difference whether e, the right operand of a logical
// operator, is evaluated: it has no side effects and cannot panic, block, or end the process. Then
// a mutant of LOR differs from the original only if the results differ. Otherwise it also differs if
// only one of the two evaluates e.
//
// Only what is known to be harmless counts: constants, variables, fields that are reached without a
// pointer, comparisons that cannot panic, !, && and ||, arithmetic on numbers without division and
// shifts, len and cap, and conversions between basic types. Everything else does not, such as calls,
// channel receives, type assertions, indexes, and pointer dereferences, and neither does what
// cannot be decided for lack of type information.
func Skippable(e ast.Expr, info *types.Info) bool {
	if tv := info.Types[e]; tv.Value != nil || tv.IsNil() {
		return true
	}
	switch e := e.(type) {
	case *ast.ParenExpr:
		return Skippable(e.X, info)
	case *ast.Ident:
		return info.Uses[e] != nil
	case *ast.SelectorExpr:
		if id, ok := e.X.(*ast.Ident); ok && isPkgName(info, id) {
			return true
		}
		s := info.Selections[e]
		return s != nil && s.Kind() == types.FieldVal && !s.Indirect() && Skippable(e.X, info)
	case *ast.UnaryExpr:
		switch e.Op {
		case token.NOT, token.ADD, token.SUB, token.XOR:
			return Skippable(e.X, info)
		}
	case *ast.BinaryExpr:
		return skippableOp(e, info) && Skippable(e.X, info) && Skippable(e.Y, info)
	case *ast.CallExpr:
		return len(e.Args) == 1 && skippableCall(e, info) && Skippable(e.Args[0], info)
	}
	return false
}

// skippableOp reports whether the operation e cannot panic, regardless of its operands.
func skippableOp(e *ast.BinaryExpr, info *types.Info) bool {
	x, y := info.TypeOf(e.X), info.TypeOf(e.Y)
	switch e.Op {
	case token.LAND, token.LOR:
		return true
	case token.EQL, token.NEQ:
		return info.Types[e.X].IsNil() || info.Types[e.Y].IsNil() || comparesSafely(x) && comparesSafely(y)
	case token.LSS, token.LEQ, token.GTR, token.GEQ:
		return isBasic(x, types.IsOrdered) && isBasic(y, types.IsOrdered)
	case token.ADD, token.SUB, token.MUL, token.AND, token.OR, token.XOR, token.AND_NOT:
		return isBasic(x, types.IsNumeric) && isBasic(y, types.IsNumeric)
	}
	return false
}

// skippableCall reports whether call is a call of the builtin len or cap or a conversion between
// basic types, regardless of its argument.
func skippableCall(call *ast.CallExpr, info *types.Info) bool {
	if info.Types[call.Fun].IsType() {
		const basic = types.IsBoolean | types.IsNumeric | types.IsString
		return isBasic(info.TypeOf(call.Fun), basic) && isBasic(info.TypeOf(call.Args[0]), basic)
	}
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if !ok {
		return false
	}
	b, ok := info.Uses[id].(*types.Builtin)
	return ok && (b.Name() == "len" || b.Name() == "cap")
}

// isBasic reports whether the underlying type of t is a basic type with one of the properties in
// want (not for a type parameter).
func isBasic(t types.Type, want types.BasicInfo) bool {
	if t == nil {
		return false
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&want != 0
}

// comparesSafely reports whether comparing two values of type t cannot panic. It can if they are or
// contain interfaces, whose dynamic types may not be comparable. A type parameter may stand for such
// a type.
func comparesSafely(t types.Type) bool {
	if t == nil {
		return false
	}
	switch u := t.Underlying().(type) {
	case *types.Basic, *types.Pointer, *types.Chan:
		return true
	case *types.Array:
		return comparesSafely(u.Elem())
	case *types.Struct:
		for i := range u.NumFields() {
			if !comparesSafely(u.Field(i).Type()) {
				return false
			}
		}
		return true
	}
	return false
}
