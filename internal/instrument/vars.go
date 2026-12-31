package instrument

import (
	"go/ast"
	"go/token"
	"go/types"
)

// varOf returns the variable that the expression e consists of, or nil if it is anything else. A name
// that := declares is not one: go/types only records it as a use if the variable existed before.
func varOf(info *types.Info, e ast.Expr) *types.Var {
	id, ok := ast.Unparen(e).(*ast.Ident)
	if !ok {
		return nil
	}
	v, _ := info.Uses[id].(*types.Var)
	return v
}

// private returns the variable that e consists of if it is declared in a function (this includes
// parameters and results) and only the statements of that function can read or change it, and nil
// otherwise. Such a variable changes only where a statement assigns to it (assigns), and no other
// goroutine can see it.
func (pl *planner) private(e ast.Expr) *types.Var {
	v := varOf(pl.p.Info, e)
	if v == nil {
		return nil
	}
	switch v.Kind() {
	case types.LocalVar, types.ParamVar, types.ResultVar, types.RecvVar:
	default:
		return nil
	}
	if pl.shared == nil {
		pl.shared = sharedVars(pl.p.Info, pl.sc.Node)
	}
	if pl.shared[v] {
		return nil
	}
	return v
}

// sharedVars returns the variables that code outside of the function that declares them may use. root is
// a whole top-level declaration, so that it contains all uses of the variables declared in it.
//
//   - Those whose address is taken. A call of a method with a pointer receiver (v.Add()) and a value of
//     such a method (v.Add) take it without an &.
//   - Those that a function literal uses and does not declare itself. The body of a range over a function
//     is such a literal, too: the function that is ranged over calls it, from any goroutine.
//
// The address of an element or a field is not that of the variable for the types that this is used for:
// integers, strings and slices, and arrays, whose length is constant.
func sharedVars(info *types.Info, root ast.Node) map[*types.Var]bool {
	shared := map[*types.Var]bool{}
	share := func(e ast.Expr) {
		if v := varOf(info, e); v != nil {
			shared[v] = true
		}
	}
	// capture adds the variables used in fn that are declared outside of it.
	capture := func(fn ast.Node) {
		ast.Inspect(fn, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				if v, ok := info.Uses[id].(*types.Var); ok && (v.Pos() < fn.Pos() || fn.End() <= v.Pos()) {
					shared[v] = true
				}
			}
			return true
		})
	}
	ast.Inspect(root, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.UnaryExpr:
			if n.Op == token.AND {
				share(n.X)
			}
		case *ast.SelectorExpr:
			if !copiesReceiver(info.Selections[n]) {
				share(n.X)
			}
		case *ast.FuncLit:
			capture(n)
		case *ast.RangeStmt:
			if mayCallBody(info.TypeOf(n.X)) {
				capture(n)
			}
		}
		return true
	})
	return shared
}

// copiesReceiver reports whether s selects a method that gets a copy of the operand.
func copiesReceiver(s *types.Selection) bool {
	if s == nil {
		return false
	}
	f, ok := s.Obj().(*types.Func)
	if !ok {
		return false
	}
	_, pointer := types.Unalias(f.Signature().Recv().Type()).(*types.Pointer)
	return !pointer
}

// mayCallBody reports whether a range over a value of type t may be one over a function.
func mayCallBody(t types.Type) bool {
	if t == nil {
		return true
	}
	switch t.Underlying().(type) {
	case *types.Basic, *types.Slice, *types.Array, *types.Pointer, *types.Map, *types.Chan:
		return false
	}
	return true // a function, or a type parameter
}

// assigns reports whether a statement in root other than except assigns to v itself (not only to an
// element of it).
func assigns(info *types.Info, root ast.Node, v *types.Var, except ast.Stmt) bool {
	found := false
	target := func(e ast.Expr) {
		if e != nil && varOf(info, e) == v {
			found = true
		}
	}
	ast.Inspect(root, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for _, e := range n.Lhs {
				target(e)
			}
		case *ast.IncDecStmt:
			if n != except {
				target(n.X)
			}
		case *ast.RangeStmt:
			target(n.Key)
			target(n.Value)
		}
		return !found
	})
	return found
}
