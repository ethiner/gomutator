package mutators

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"testing"
)

func check(t *testing.T, src string) (*ast.File, *types.Info) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}}
	if _, err := (&types.Config{Importer: importer.Default()}).Check("p", fset, []*ast.File{f}, info); err != nil {
		t.Fatal(err)
	}
	return f, info
}

func TestAOR(t *testing.T) {
	f, info := check(t, `package p

type Meter float64

const C = 2

func g(i, j int, u uint8, x, y float64, m Meter, s string, c complex128) {
	_ = i + j   // 対象: 整数
	_ = u % 3   // 対象: 整数の %
	_ = x / y   // 対象: 浮動小数点数
	_ = m * 2   // 対象: 名前付き型
	_ = s + "x" // 対象外: 文字列
	_ = c * c   // 対象外: 複素数
	_ = C * 3   // 対象外: 定数式
	_ = i << 1  // 対象外: シフト
	_ = i & j   // 対象外: ビット演算
}
`)
	var got []string
	kinds := map[string]ArithKind{}
	ast.Inspect(f, func(n ast.Node) bool {
		if e, ok := n.(*ast.BinaryExpr); ok {
			if m, k, ok := AOR(e, info); ok {
				s := types.ExprString(e) + " → " + m.Replacement.String()
				got = append(got, s)
				kinds[s] = k
			}
		}
		return true
	})
	want := []string{"i + j → -", "u % 3 → *", "x / y → *", "m * 2 → /"}
	if !slices.Equal(got, want) {
		t.Errorf("AOR の対象 = %q, want %q", got, want)
	}
	if kinds["x / y → *"] != ArithFloat || kinds["u % 3 → *"] != ArithInt {
		t.Errorf("式の種類 = %v", kinds)
	}
}

func TestCondTarget(t *testing.T) {
	f, info := check(t, `package p

type MyBool bool

const debug = false

func g(a, b int, m MyBool) {
	if a < b {  // 対象
	}
	if m {      // 対象: 名前付きの bool
	}
	if debug {  // 対象外: 定数
	}
	if true {   // 対象外: 定数
	}
}
`)
	var got []string
	ast.Inspect(f, func(n ast.Node) bool {
		if s, ok := n.(*ast.IfStmt); ok && CondTarget(s.Cond, info) {
			got = append(got, types.ExprString(s.Cond))
		}
		return true
	})
	if want := []string{"a < b", "m"}; !slices.Equal(got, want) {
		t.Errorf("COND の対象 = %q, want %q", got, want)
	}
}

func TestStmtTarget(t *testing.T) {
	f, info := check(t, `package p

var sink int

func h() {}

func g(ch chan int) int {
	h()            // 対象: 呼び出し
	sink = 1       // 対象: 代入
	sink += 2      // 対象: 複合代入
	sink++         // 対象: ++
	x := 3         // 対象外: 宣言
	defer h()      // 対象外: defer
	go h()         // 対象外: go
	ch <- x        // 対象外: 送信
	var y int      // 対象外: 宣言
	_ = y
	if x > 0 {
		panic("x") // 対象外: panic
	}
	return x       // 対象外: return
}
`)
	var got []string
	ast.Inspect(f, func(n ast.Node) bool {
		if b, ok := n.(*ast.BlockStmt); ok {
			for _, s := range b.List {
				if StmtTarget(s, info) {
					got = append(got, types.ExprString(stmtExpr(s)))
				}
			}
		}
		return true
	})
	if want := []string{"h()", "sink", "sink", "sink", "_"}; !slices.Equal(got, want) {
		t.Errorf("STMT の対象 = %q, want %q", got, want)
	}
}

// stmtExpr は表示用に、文の最初の式を返します。
func stmtExpr(s ast.Stmt) ast.Expr {
	switch s := s.(type) {
	case *ast.ExprStmt:
		return s.X
	case *ast.AssignStmt:
		return s.Lhs[0]
	case *ast.IncDecStmt:
		return s.X
	}
	return nil
}

func TestIsZeroValue(t *testing.T) {
	f, info := check(t, `package p

type S struct{ A int }

func g() {
	_ = []any{nil, 0, 0.0, "", false, S{}, [2]int{}, 1, "a", true, S{A: 1}, []int{}}
}
`)
	var got []bool
	ast.Inspect(f, func(n ast.Node) bool {
		if cl, ok := n.(*ast.CompositeLit); ok && len(cl.Elts) == 12 {
			for _, e := range cl.Elts {
				got = append(got, IsZeroValue(e, info))
			}
			return false
		}
		return true
	})
	want := []bool{true, true, true, true, true, true, true, false, false, false, false, false}
	if !slices.Equal(got, want) {
		t.Errorf("IsZeroValue = %v, want %v", got, want)
	}
}

func TestAll(t *testing.T) {
	if want := []string{"ROR", "AOR", "COND", "STMT", "ZERO"}; !slices.Equal(All, want) {
		t.Errorf("All = %q, want %q", All, want)
	}
	for _, op := range Arith {
		if r, ok := AORReplacement(op); !ok || ArithIndex(r) < 0 {
			t.Errorf("%s の置き換え先 %s が Arith にない", op, r)
		}
	}
}
