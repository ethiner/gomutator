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

// stmtExpr returns the first expression of a statement, for display.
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

func TestAORAssign(t *testing.T) {
	f, info := check(t, `package p

type Meter float64

type S struct{ n int }

func g[E ~[]int](i int, u uint8, x float64, m Meter, s string, mp map[string]int, sl []int, arr *[3]int, p *S, e E) {
	i += 1        // 対象: 右辺が型の決まっていない定数
	u %= 3        // 対象: 整数の %=
	x /= 2        // 対象: 浮動小数点数
	m *= 1.5      // 対象: 名前付き型
	sl[i] -= 2    // 対象: スライスの要素
	arr[0] += i   // 対象: 配列へのポインターの要素
	p.n += 1      // 対象: フィールド
	*(&i) += 1    // 対象: ポインターの参照先
	s += "x"      // 対象外: 文字列
	mp["a"] += 1  // 対象外: map の要素はアドレスを取れない
	e[0] += 1     // 対象外: 型パラメータの添字
	i <<= 1       // 対象外: シフト
	i &= 1        // 対象外: ビット演算
	i++           // 対象外: ++
	i = i + 1     // 代入の文としては対象外(右辺の + は AOR の対象)
}
`)
	var got []string
	ast.Inspect(f, func(n ast.Node) bool {
		if s, ok := n.(*ast.AssignStmt); ok {
			if m, _, ok := AORAssign(s, info); ok {
				got = append(got, types.ExprString(s.Lhs[0])+" "+m.Original.String()+" → "+m.Replacement.String())
			}
		}
		return true
	})
	want := []string{"i += → -=", "u %= → *=", "x /= → *=", "m *= → /=", "sl[i] -= → +=", "arr[0] += → -=", "p.n += → -=", "*(&i) += → -="}
	if !slices.Equal(got, want) {
		t.Errorf("代入演算子の AOR の対象 = %q, want %q", got, want)
	}
}

func TestCondTargetFor(t *testing.T) {
	f, info := check(t, `package p

func g(n int) {
	for i := 0; i < n; i++ { // 対象
	}
	for {                    // 条件なし
		break
	}
	for true {               // 対象外: 定数
		break
	}
}
`)
	var got []string
	ast.Inspect(f, func(n ast.Node) bool {
		if s, ok := n.(*ast.ForStmt); ok && s.Cond != nil && CondTarget(s.Cond, info) {
			got = append(got, types.ExprString(s.Cond))
		}
		return true
	})
	if want := []string{"i < n"}; !slices.Equal(got, want) {
		t.Errorf("for の COND の対象 = %q, want %q", got, want)
	}
}

func TestSelect(t *testing.T) {
	got, err := Select([]string{"zero", "ROR", " cond ", "ror"})
	if want := []string{"ROR", "COND", "ZERO"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("Select = %q, %v; want %q", got, err, want)
	}
	for _, bad := range [][]string{nil, {}, {"ROR", "XYZ"}, {""}} {
		if _, err := Select(bad); err == nil {
			t.Errorf("Select(%q) がエラーになりません", bad)
		}
	}
}
