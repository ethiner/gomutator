package mutators

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"testing"
)

func TestRORReplacements(t *testing.T) {
	got := RORReplacements(token.GEQ)
	want := []token.Token{token.LSS, token.LEQ, token.GTR, token.EQL, token.NEQ}
	if !slices.Equal(got, want) {
		t.Errorf("RORReplacements(>=) = %v, want %v", got, want)
	}
	if got := RORReplacements(token.ADD); got != nil {
		t.Errorf("RORReplacements(+) = %v, want nil", got)
	}
	for _, op := range Comparisons {
		if n := len(RORReplacements(op)); n != len(Comparisons)-1 {
			t.Errorf("RORReplacements(%s) の数 = %d, want %d", op, n, len(Comparisons)-1)
		}
	}
}

// TestROR は、どの比較式が変異の対象になるかを確かめます。
func TestROR(t *testing.T) {
	const src = `package p

type Age int

type S struct{}

const C = 3

func f[T int | string](x, y T) bool { return x < y }

func g(i, j int, f float64, s string, a Age, p, q *S, e, k any, u uint8) {
	_ = i < j    // 対象: int
	_ = f >= 1.5 // 対象: float64 と型の決まっていない定数
	_ = s == "x" // 対象: string
	_ = 18 <= a  // 対象: 名前付きの型
	_ = u != 0   // 対象: uint8
	_ = C < 4    // 対象外: 定数式
	_ = p == q   // 対象外: ポインター
	_ = e != k   // 対象外: インターフェース
	_ = i + j    // 対象外: 比較でない
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
	if _, err := (&types.Config{}).Check("p", fset, []*ast.File{f}, info); err != nil {
		t.Fatal(err)
	}
	var got []string
	ast.Inspect(f, func(n ast.Node) bool {
		if e, ok := n.(*ast.BinaryExpr); ok && len(ROR(e, info)) > 0 {
			got = append(got, types.ExprString(e))
		}
		return true
	})
	want := []string{"i < j", "f >= 1.5", `s == "x"`, "18 <= a", "u != 0"}
	if !slices.Equal(got, want) {
		t.Errorf("対象の式 = %q, want %q", got, want)
	}
}

// TestRORResultType は、比較の結果が bool 以外の型として使われる場所を ROR が外し、
// RORAnyResult は外さないことを確かめます。
func TestRORResultType(t *testing.T) {
	const src = `package p

type MyBool bool

func h(m MyBool) {}

func g(i, j int) MyBool {
	var b bool = i < j // 対象: bool
	if i > j {         // 対象: 型の決まっていない bool のまま
	}
	h(i == j)          // 対象外: MyBool の引数
	var m MyBool = i != j // 対象外: MyBool の変数
	_, _ = b, m
	return i <= j // 対象外: MyBool の戻り値
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
	if _, err := (&types.Config{}).Check("p", fset, []*ast.File{f}, info); err != nil {
		t.Fatal(err)
	}
	var got, gotAny []string
	ast.Inspect(f, func(n ast.Node) bool {
		if e, ok := n.(*ast.BinaryExpr); ok {
			if len(ROR(e, info)) > 0 {
				got = append(got, types.ExprString(e))
			}
			if len(RORAnyResult(e, info)) > 0 {
				gotAny = append(gotAny, types.ExprString(e))
			}
		}
		return true
	})
	if want := []string{"i < j", "i > j"}; !slices.Equal(got, want) {
		t.Errorf("ROR の対象 = %q, want %q", got, want)
	}
	if want := []string{"i < j", "i > j", "i == j", "i != j", "i <= j"}; !slices.Equal(gotAny, want) {
		t.Errorf("RORAnyResult の対象 = %q, want %q", gotAny, want)
	}
}
