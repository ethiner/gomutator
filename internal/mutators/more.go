package mutators

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strings"
)

// Names of the mutators.
const (
	AORName  = "AOR"  // replace arithmetic operators
	LORName  = "LOR"  // replace logical operators
	NotName  = "NOT"  // delete a !
	CondName = "COND" // make the condition of an if true or false
	StmtName = "STMT" // delete a statement
	ZeroName = "ZERO" // make a return value the zero value
)

// All holds the names of all supported mutators.
var All = []string{RORName, AORName, LORName, NotName, CondName, StmtName, ZeroName}

// Select checks the mutator names given by the user and returns them in the order of All without
// duplicates. The names are not case-sensitive. It returns an error if there are none or if a name
// is unknown.
func Select(names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, fmt.Errorf("specify at least one mutator (%s)", strings.Join(All, ", "))
	}
	want := map[string]bool{}
	for _, n := range names {
		u := strings.ToUpper(strings.TrimSpace(n))
		if !slices.Contains(All, u) {
			return nil, fmt.Errorf("unknown mutator: %q (choose from %s)", n, strings.Join(All, ", "))
		}
		want[u] = true
	}
	var out []string
	for _, n := range All {
		if want[n] {
			out = append(out, n)
		}
	}
	return out, nil
}

// Arith holds the arithmetic operators that AOR handles. The order corresponds to the operator
// numbers in the runtime.
var Arith = []token.Token{token.ADD, token.SUB, token.MUL, token.QUO, token.REM}

// AORReplacement returns the replacement for the arithmetic operator op. There is one for each
// operator:
//
//   - → -, - → +, * → /, / → *, % → *
func AORReplacement(op token.Token) (token.Token, bool) {
	switch op {
	case token.ADD:
		return token.SUB, true
	case token.SUB:
		return token.ADD, true
	case token.MUL:
		return token.QUO, true
	case token.QUO:
		return token.MUL, true
	case token.REM:
		return token.MUL, true
	}
	return 0, false
}

// ArithIndex returns the position of op in Arith, or -1 if it is not found.
func ArithIndex(op token.Token) int {
	for i, a := range Arith {
		if a == op {
			return i
		}
	}
	return -1
}

// ArithKind is the kind of an arithmetic expression. Integers and floating-point numbers use
// different helpers (because % cannot be used with floating-point numbers).
type ArithKind int

const (
	ArithNone ArithKind = iota
	ArithInt
	ArithFloat
)

// AOR returns the candidate mutations for the arithmetic expression e and the kind of the
// expression. ok is false if the expression does not qualify.
//
// It applies only to + - * / % whose operands are both integers or floating-point numbers (or named
// types based on them). It does not handle + on strings, complex numbers, constant expressions,
// type parameters, shifts, and bitwise operators. Assignment operators such as += are handled by
// AORAssign. ++ and -- are not handled.
func AOR(e *ast.BinaryExpr, info *types.Info) (m Mutation, kind ArithKind, ok bool) {
	repl, ok := AORReplacement(e.Op)
	if !ok {
		return Mutation{}, ArithNone, false
	}
	if tv, ok := info.Types[e]; ok && tv.Value != nil {
		return Mutation{}, ArithNone, false
	}
	kx, ky := arithKind(info.TypeOf(e.X)), arithKind(info.TypeOf(e.Y))
	if kx == ArithNone || kx != ky {
		return Mutation{}, ArithNone, false
	}
	return Mutation{Mutator: AORName, Original: e.Op, Replacement: repl}, kx, true
}

// assignOps maps the assignment operators to the corresponding arithmetic operators.
var assignOps = map[token.Token]token.Token{
	token.ADD_ASSIGN: token.ADD,
	token.SUB_ASSIGN: token.SUB,
	token.MUL_ASSIGN: token.MUL,
	token.QUO_ASSIGN: token.QUO,
	token.REM_ASSIGN: token.REM,
}

// AssignOp returns the arithmetic operator that corresponds to the assignment operator tok (+ for
// +=).
func AssignOp(tok token.Token) (token.Token, bool) {
	op, ok := assignOps[tok]
	return op, ok
}

// assignTok returns the assignment operator that corresponds to the arithmetic operator op (+= for
// +).
func assignTok(op token.Token) token.Token {
	for tok, o := range assignOps {
		if o == op {
			return tok
		}
	}
	return token.ILLEGAL
}

// AORAssign returns the candidate mutations for the assignment operator statement s (such as x +=
// y) and the kind of the left-hand side. ok is false if the statement does not qualify. The
// replacements are the same as in AOR, one per site, as in += → -=.
//
// The instrumentation takes the address of the left-hand side and passes it to a helper (so that
// the left-hand side is evaluated only once). Map elements (m[k] += 1), which are not addressable,
// are therefore excluded. The conditions on the type of the left-hand side are the same as in AOR,
// so += on strings and the assignment operators for shifts and bitwise operators are not handled
// either.
func AORAssign(s *ast.AssignStmt, info *types.Info) (m Mutation, kind ArithKind, ok bool) {
	op, ok := AssignOp(s.Tok)
	if !ok || len(s.Lhs) != 1 || len(s.Rhs) != 1 {
		return Mutation{}, ArithNone, false
	}
	repl, _ := AORReplacement(op)
	if !addressable(s.Lhs[0], info) {
		return Mutation{}, ArithNone, false
	}
	kx, ky := arithKind(info.TypeOf(s.Lhs[0])), arithKind(info.TypeOf(s.Rhs[0]))
	if kx == ArithNone || kx != ky {
		return Mutation{}, ArithNone, false
	}
	return Mutation{Mutator: AORName, Original: s.Tok, Replacement: assignTok(repl)}, kx, true
}

// addressable reports whether the address of e, the left-hand side of an assignment, can be taken.
// It can for variables, pointer indirections, struct fields, and elements of slices and arrays, but
// not for map elements. If the type of the indexed operand is a type parameter, it might be a map,
// so the result is false.
func addressable(e ast.Expr, info *types.Info) bool {
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident, *ast.StarExpr, *ast.SelectorExpr:
		return true
	case *ast.IndexExpr:
		t := info.TypeOf(e.X)
		if _, ok := t.(*types.TypeParam); ok {
			return false
		}
		switch u := t.Underlying().(type) {
		case *types.Slice, *types.Array:
			return true
		case *types.Pointer:
			_, ok := u.Elem().Underlying().(*types.Array)
			return ok
		}
	}
	return false
}

func arithKind(t types.Type) ArithKind {
	if t == nil {
		return ArithNone
	}
	if _, ok := t.(*types.TypeParam); ok {
		return ArithNone
	}
	b, ok := t.Underlying().(*types.Basic)
	if !ok || b.Info()&types.IsUntyped != 0 {
		return ArithNone
	}
	switch {
	case b.Info()&types.IsInteger != 0:
		return ArithInt
	case b.Info()&types.IsFloat != 0:
		return ArithFloat
	}
	return ArithNone
}

// CondTarget reports whether the condition cond of an if or for can be replaced by true and false.
// Constant conditions (such as if true) are excluded. Making the condition of a for true often
// results in an endless loop, which becomes a Timeout (each one takes a few seconds, because it has
// to wait for the limit).
func CondTarget(cond ast.Expr, info *types.Info) bool {
	tv, ok := info.Types[cond]
	if !ok || tv.Value != nil {
		return false
	}
	b, ok := tv.Type.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsBoolean != 0
}

// StmtTarget reports whether the statement s can be deleted. The caller passes only statements
// listed in blocks and case bodies (not the init and post statements of for and if).
//
// It applies to call statements, assignments other than := (including += and the like), and ++ and
// --. Calls to panic are excluded (deleting one that is the last statement of a function would
// leave a missing return). return, branches, defer, go, declarations, labeled statements, and so on
// do not qualify.
func StmtTarget(s ast.Stmt, info *types.Info) bool {
	switch s := s.(type) {
	case *ast.ExprStmt:
		call, ok := ast.Unparen(s.X).(*ast.CallExpr)
		if !ok {
			return false
		}
		if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok {
			if b, ok := info.Uses[id].(*types.Builtin); ok && b.Name() == "panic" {
				return false
			}
		}
		return true
	case *ast.AssignStmt:
		return s.Tok != token.DEFINE
	case *ast.IncDecStmt:
		return true
	}
	return false
}

// IsZeroValue reports whether the expression e is already a zero value (nil, 0, "", false, or an
// empty struct or array literal). Making such a return value the zero value changes nothing, so
// this is used to exclude it from ZERO.
func IsZeroValue(e ast.Expr, info *types.Info) bool {
	tv, ok := info.Types[e]
	if !ok {
		return false
	}
	if tv.IsNil() {
		return true
	}
	if v := tv.Value; v != nil {
		switch v.Kind() {
		case constant.Bool:
			return !constant.BoolVal(v)
		case constant.String:
			return constant.StringVal(v) == ""
		case constant.Int, constant.Float, constant.Complex:
			return constant.Sign(v) == 0 && (v.Kind() != constant.Complex || constant.Sign(constant.Imag(v)) == 0)
		}
		return false
	}
	if cl, ok := ast.Unparen(e).(*ast.CompositeLit); ok && len(cl.Elts) == 0 {
		switch tv.Type.Underlying().(type) {
		case *types.Struct, *types.Array:
			return true
		}
	}
	return false
}
