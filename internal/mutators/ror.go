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

// RORKind は比較の種類で、埋め込み方を決めます。
type RORKind int

const (
	RORNone RORKind = iota
	// ROROrdered は、両辺が順序のある基本型の比較です。残りの 5 つの比較演算子に置き換えます。
	ROROrdered
	// ROREquality は、ROROrdered でない == と != です。== と != を入れ替えます(1 個)。
	ROREquality
)

// ROR は比較式 e に対する変異の候補と、その比較の種類を返します。対象にならない式では
// nil と RORNone を返します。
//
// 両辺が順序のある基本型(整数、浮動小数点数、文字列とそれを基にした名前付き型)の比較は
// ROROrdered で、残りの 5 つの比較演算子に置き換えます。それ以外の == と != は ROREquality で、
// == と != を入れ替えるだけです(ポインター、インターフェース、チャネル、構造体、配列、bool、
// 複素数、nil との比較、型パラメータなど)。定数式は、
// どちらでも対象にしません。
//
// 比較の結果の型は調べません。ROROrdered の場所は、結果が bool 以外の型(type MyBool bool など)として
// 使われているとヘルパーで包めないので、埋め込む側が ResultIsBool で分けます。そのうち == と != は、
// 埋め込む側が EqualitySwap の 1 個に切り替えます。
func ROR(e *ast.BinaryExpr, info *types.Info) ([]Mutation, RORKind) {
	if OpIndex(e.Op) < 0 {
		return nil, RORNone
	}
	if tv, ok := info.Types[e]; ok && tv.Value != nil {
		return nil, RORNone // 定数式
	}
	if isOrdered(info.TypeOf(e.X)) && isOrdered(info.TypeOf(e.Y)) {
		reps := RORReplacements(e.Op)
		out := make([]Mutation, 0, len(reps))
		for _, r := range reps {
			out = append(out, Mutation{Mutator: RORName, Original: e.Op, Replacement: r})
		}
		return out, ROROrdered
	}
	if ms := EqualitySwap(e.Op); ms != nil {
		return ms, ROREquality
	}
	return nil, RORNone
}

// EqualitySwap は、== を != に、!= を == に入れ替える 1 個の候補を返します。
// op が == でも != でもなければ nil を返します。
func EqualitySwap(op token.Token) []Mutation {
	switch op {
	case token.EQL:
		return []Mutation{{Mutator: RORName, Original: token.EQL, Replacement: token.NEQ}}
	case token.NEQ:
		return []Mutation{{Mutator: RORName, Original: token.NEQ, Replacement: token.EQL}}
	}
	return nil
}

// ResultIsBool は、比較の結果の型 t が bool か、型の決まっていない bool かを返します。
// そうでない ROROrdered の比較は、bool を返すヘルパーで包むとビルドできません
// (== と != は入れ替えの 1 個にし、< <= > >= は CompileError にします)。
// go/types は、型の決まっていない bool の式に、使われた場所で決まった型を記録します。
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
	// 型の決まっていない定数は、もう一方の辺の型に合わせて呼び出しの引数になるので問題ない。
	// 型の決まっていない非定数(シフト式など)は、引数にすると型が変わることがあるので外す。
	if b.Info()&types.IsUntyped != 0 {
		return false
	}
	return b.Info()&types.IsOrdered != 0
}
