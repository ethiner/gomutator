package mutators

import (
	"go/ast"
	"go/token"
	"go/types"
)

// RORName は比較演算子の置き換えを表す mutator の名前です。
const RORName = "ROR"

// Comparisons は ROR が扱う比較演算子です。並び順はランタイムの演算子番号と対応します。
var Comparisons = []token.Token{token.LSS, token.LEQ, token.GTR, token.GEQ, token.EQL, token.NEQ}

// Mutation は 1 つの変異の候補です。
type Mutation struct {
	Mutator     string
	Original    token.Token
	Replacement token.Token
}

// RORReplacements は比較演算子 op を置き換える先の演算子を、決まった順で返します。
// op が比較演算子でなければ nil を返します。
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

// OpIndex は Comparisons の中での op の位置を返します。見つからなければ -1 です。
func OpIndex(op token.Token) int {
	for i, c := range Comparisons {
		if c == op {
			return i
		}
	}
	return -1
}

// ROR は比較式 e に対する変異の候補を返します。対象にならない式では nil を返します。
//
// 対象は、両辺が順序のある基本型(整数、浮動小数点数、文字列とそれを基にした名前付き型)の
// 比較だけです。定数式、型パラメータ、インターフェースやポインターなどの
// 比較は扱いません。
func ROR(e *ast.BinaryExpr, info *types.Info) []Mutation {
	reps := RORReplacements(e.Op)
	if reps == nil {
		return nil
	}
	if tv, ok := info.Types[e]; ok && tv.Value != nil {
		return nil // 定数式
	}
	if !isOrdered(info.TypeOf(e.X)) || !isOrdered(info.TypeOf(e.Y)) {
		return nil
	}
	out := make([]Mutation, 0, len(reps))
	for _, r := range reps {
		out = append(out, Mutation{Mutator: RORName, Original: e.Op, Replacement: r})
	}
	return out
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
	// 型の決まっていない定数は、もう一方の辺の型に合わせて呼び出しの引数になるので問題ない。
	// 型の決まっていない非定数(シフト式など)は、引数にすると型が変わることがあるので外す。
	if b.Info()&types.IsUntyped != 0 {
		return false
	}
	return b.Info()&types.IsOrdered != 0
}
