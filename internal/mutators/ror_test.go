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
			t.Errorf("len(RORReplacements(%s)) = %d, want %d", op, n, len(Comparisons)-1)
		}
	}
}

// TestROR checks which comparison expressions are mutation targets, and of which kind.
func TestROR(t *testing.T) {
	const src = `package p

type Age int

type S struct{ A int }

type E struct{}

func (*E) Error() string { return "" }

const C = 3

func f[T int | string](x, y T) bool { return x < y }

func eq[T comparable](x, y T) bool { return x == y }

func g(i, j int, f float64, s string, a Age, p, q *S, e, k any, u uint8, err error, pe *E,
	c chan int, s1, s2 S, a1, a2 [2]int, b1, b2 bool, z complex128, sl []int, m map[int]int, fn func()) {
	_ = i < j    // ordered: int
	_ = f >= 1.5 // ordered: float64 and an untyped constant
	_ = s == "x" // ordered: string
	_ = 18 <= a  // ordered: named type
	_ = u != 0   // ordered: uint8
	_ = C < 4    // not a target: constant expression
	_ = p == q   // swap: pointer
	_ = e != k   // swap: interface
	_ = err != nil
	_ = nil == err
	_ = err == pe // swap: interface and concrete type
	_ = e == 1    // swap: interface and constant
	_ = c != nil
	_ = s1 == s2
	_ = a1 != a2
	_ = b1 == b2
	_ = z == 1i
	_ = sl == nil
	_ = m != nil
	_ = fn == nil
	_ = (i < j) == b1 // swap: bool result of a comparison (the inner i < j is ordered)
	_ = i + j         // not a target: not a comparison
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
	var ordered, equality []string
	ast.Inspect(f, func(n ast.Node) bool {
		e, ok := n.(*ast.BinaryExpr)
		if !ok {
			return true
		}
		ms, kind := ROR(e, info)
		switch kind {
		case ROROrdered:
			if len(ms) != 5 {
				t.Errorf("%s: got %d mutants, want 5", types.ExprString(e), len(ms))
			}
			ordered = append(ordered, types.ExprString(e))
		case ROREquality:
			want := token.NEQ
			if e.Op == token.NEQ {
				want = token.EQL
			}
			if len(ms) != 1 || ms[0].Original != e.Op || ms[0].Replacement != want {
				t.Errorf("%s: mutants = %v, want only %s → %s", types.ExprString(e), ms, e.Op, want)
			}
			equality = append(equality, types.ExprString(e))
		default:
			if ms != nil {
				t.Errorf("%s: kind is RORNone, but got mutants: %v", types.ExprString(e), ms)
			}
		}
		return true
	})
	// x < y on a type parameter is not a target. The last i < j is the inner one of (i < j) == b1.
	if want := []string{"i < j", "f >= 1.5", `s == "x"`, "18 <= a", "u != 0", "i < j"}; !slices.Equal(ordered, want) {
		t.Errorf("ordered comparisons = %q, want %q", ordered, want)
	}
	wantEq := []string{"x == y", "p == q", "e != k", "err != nil", "nil == err", "err == pe", "e == 1", "c != nil",
		"s1 == s2", "a1 != a2", "b1 == b2", "z == 1i", "sl == nil", "m != nil", "fn == nil", "(i < j) == b1"}
	if !slices.Equal(equality, wantEq) {
		t.Errorf("swap comparisons = %q, want %q", equality, wantEq)
	}
}

// TestRORResultType checks that ROR returns candidates regardless of the result type of the
// comparison, and that ResultIsBool detects the places where the result is not used as a bool.
func TestRORResultType(t *testing.T) {
	const src = `package p

type MyBool bool

func h(m MyBool) {}

func g(i, j int, p, q *int) MyBool {
	var b bool = i < j // bool
	if i > j {         // stays an untyped bool
	}
	h(i == j)             // MyBool argument
	var m MyBool = i != j // MyBool variable
	h(p == q)             // MyBool argument (swap)
	_, _ = b, m
	return i <= j // MyBool return value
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
	var all, isBool []string
	ast.Inspect(f, func(n ast.Node) bool {
		if e, ok := n.(*ast.BinaryExpr); ok {
			if ms, _ := ROR(e, info); len(ms) > 0 {
				all = append(all, types.ExprString(e))
				if ResultIsBool(info.TypeOf(e)) {
					isBool = append(isBool, types.ExprString(e))
				}
			}
		}
		return true
	})
	if want := []string{"i < j", "i > j", "i == j", "i != j", "p == q", "i <= j"}; !slices.Equal(all, want) {
		t.Errorf("ROR targets = %q, want %q", all, want)
	}
	if want := []string{"i < j", "i > j"}; !slices.Equal(isBool, want) {
		t.Errorf("comparisons whose result is a bool = %q, want %q", isBool, want)
	}
}
