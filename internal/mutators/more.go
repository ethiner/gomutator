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

// mutator の名前です。
const (
	AORName  = "AOR"  // 算術演算子の置き換え
	CondName = "COND" // if の条件を true または false にする
	StmtName = "STMT" // 文の削除
	ZeroName = "ZERO" // 戻り値をゼロ値にする
)

// All は扱うすべての mutator の名前です。
var All = []string{RORName, AORName, CondName, StmtName, ZeroName}

// Select は、利用者が指定した mutator の名前を確かめ、All の順に並べて重複を除いたものを返します。
// 大文字と小文字は区別しません。空のときと、知らない名前があるときはエラーです。
func Select(names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, fmt.Errorf("mutator を 1 つ以上指定してください(%s)", strings.Join(All, ", "))
	}
	want := map[string]bool{}
	for _, n := range names {
		u := strings.ToUpper(strings.TrimSpace(n))
		if !slices.Contains(All, u) {
			return nil, fmt.Errorf("不明な mutator です: %q(%s から選んでください)", n, strings.Join(All, ", "))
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
// += などの代入演算子は AORAssign で扱います。++ と -- は扱いません。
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

// assignOps は代入演算子と、それに対応する算術演算子です。
var assignOps = map[token.Token]token.Token{
	token.ADD_ASSIGN: token.ADD,
	token.SUB_ASSIGN: token.SUB,
	token.MUL_ASSIGN: token.MUL,
	token.QUO_ASSIGN: token.QUO,
	token.REM_ASSIGN: token.REM,
}

// AssignOp は代入演算子 tok に対応する算術演算子を返します(+= なら +)。
func AssignOp(tok token.Token) (token.Token, bool) {
	op, ok := assignOps[tok]
	return op, ok
}

// assignTok は算術演算子 op に対応する代入演算子を返します(+ なら +=)。
func assignTok(op token.Token) token.Token {
	for tok, o := range assignOps {
		if o == op {
			return tok
		}
	}
	return token.ILLEGAL
}

// AORAssign は代入演算子の文 s(x += y など)に対する変異の候補と、左辺の種類を返します。
// 対象にならなければ ok は false です。置き換え先は AOR と同じで、+= → -= のように 1 か所 1 個です。
//
// 埋め込む側は、左辺のアドレスを取ってヘルパーに渡します(左辺を 1 回しか評価しないため)。
// そのため、アドレスを取れない map の要素(m[k] += 1)は外します。左辺の型の条件は AOR と同じで、
// 文字列の +=、シフトとビット演算の代入演算子も扱いません。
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

// addressable は、代入の左辺 e のアドレスを取れるかを返します。変数、ポインターの参照先、
// 構造体のフィールド、スライスと配列の要素は取れます。map の要素は取れません。
// 添字の対象の型が型パラメータのときは、map かもしれないので外します。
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

// CondTarget は、if と for の条件 cond を true と false に置き換える対象かを返します。
// 定数の条件(if true など)は外します。for の条件を true にすると止まらないことが多く、
// そのときは Timeout になります(時間切れまで待つので、1 個あたり数秒かかります)。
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
