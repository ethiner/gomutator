package mutators

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
)

// mutator の名前です。
const (
	AORName  = "AOR"  // 算術演算子の置き換え
	CondName = "COND" // if の条件を true または false にする
	StmtName = "STMT" // 文の削除
	ZeroName = "ZERO" // 戻り値をゼロ値にする
)

// All は扱うすべての mutator の名前です。
var All = []string{RORName, AORName, CondName, StmtName, ZeroName}

// Arith は AOR が扱う算術演算子です。並び順はランタイムの演算子番号と対応します。
var Arith = []token.Token{token.ADD, token.SUB, token.MUL, token.QUO, token.REM}

// AORReplacement は算術演算子 op の置き換え先を返します。1 つの演算子につき 1 つです。
//
//   - → -、- → +、* → /、/ → *、% → *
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

// ArithIndex は Arith の中での op の位置を返します。見つからなければ -1 です。
func ArithIndex(op token.Token) int {
	for i, a := range Arith {
		if a == op {
			return i
		}
	}
	return -1
}

// ArithKind は算術の式の種類です。整数と浮動小数点数で、埋め込むヘルパーを分けます
// (% は浮動小数点数では使えないため)。
type ArithKind int

const (
	ArithNone ArithKind = iota
	ArithInt
	ArithFloat
)

// AOR は算術の式 e に対する変異の候補と、その式の種類を返します。対象にならなければ ok は false です。
//
// 対象は、両辺が整数か浮動小数点数(とそれを基にした名前付き型)の + - * / % だけです。
// 文字列の +、複素数、定数式、型パラメータ、シフトとビット演算は扱いません。
// += や ++ は文なので、ここでは扱いません。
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

// CondTarget は、if の条件 cond を true と false に置き換える対象かを返します。
// 定数の条件(if true など)は外します。for の条件は、true にすると止まらないことが多いので扱いません。
func CondTarget(cond ast.Expr, info *types.Info) bool {
	tv, ok := info.Types[cond]
	if !ok || tv.Value != nil {
		return false
	}
	b, ok := tv.Type.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsBoolean != 0
}

// StmtTarget は、文 s を削除する対象かを返します。呼び出し側は、ブロックと case の本体に
// 並ぶ文だけを渡します(for や if の初期化と後処理の文は渡さない)。
//
// 対象は、呼び出しの式文、:= でない代入(+= なども含む)、++ と -- です。panic の呼び出しは外します
// (関数の最後の文だと、消すと return が足りなくなるため)。return、分岐、defer、go、宣言、
// ラベル付きの文などは対象にしません。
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

// IsZeroValue は、式 e がすでにゼロ値(nil、0、""、false、空の構造体や配列のリテラル)かを返します。
// 戻り値をゼロ値にしても変わらないので、ZERO の対象から外すのに使います。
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
