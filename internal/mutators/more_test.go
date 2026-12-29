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
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{}}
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
	_ = i + j   // target: integer
	_ = u % 3   // target: integer %
	_ = x / y   // target: floating-point number
	_ = m * 2   // target: named type
	_ = s + "x" // not a target: string
	_ = c * c   // not a target: complex number
	_ = C * 3   // not a target: constant expression
	_ = i << 1  // not a target: shift
	_ = i & j   // not a target: bitwise operation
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
		t.Errorf("AOR targets = %q, want %q", got, want)
	}
	if kinds["x / y → *"] != ArithFloat || kinds["u % 3 → *"] != ArithInt {
		t.Errorf("expression kinds = %v", kinds)
	}
}

func TestCondTarget(t *testing.T) {
	f, info := check(t, `package p

type MyBool bool

const debug = false

func g(a, b int, m MyBool) {
	if a < b {  // target
	}
	if m {      // target: named bool
	}
	if debug {  // not a target: constant
	}
	if true {   // not a target: constant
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
		t.Errorf("COND targets = %q, want %q", got, want)
	}
}

func TestStmtTarget(t *testing.T) {
	f, info := check(t, `package p

var sink int

func h() {}

func g(ch chan int) int {
	h()            // target: call
	sink = 1       // target: assignment
	sink += 2      // target: compound assignment
	sink++         // target: ++
	x := 3         // not a target: declaration
	defer h()      // not a target: defer
	go h()         // not a target: go
	ch <- x        // not a target: send
	var y int      // not a target: declaration
	_ = y
	if x > 0 {
		panic("x") // not a target: panic
	}
	return x       // not a target: return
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
		t.Errorf("STMT targets = %q, want %q", got, want)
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
	if want := []string{"ROR", "AOR", "LOR", "NOT", "COND", "STMT", "ZERO"}; !slices.Equal(All, want) {
		t.Errorf("All = %q, want %q", All, want)
	}
	for _, op := range Arith {
		if r, ok := AORReplacement(op); !ok || ArithIndex(r) < 0 {
			t.Errorf("%s: replacement %s is not in Arith", op, r)
		}
	}
}

func TestAORAssign(t *testing.T) {
	f, info := check(t, `package p

type Meter float64

type S struct{ n int }

func g[E ~[]int](i int, u uint8, x float64, m Meter, s string, mp map[string]int, sl []int, arr *[3]int, p *S, e E) {
	i += 1        // target: the right-hand side is an untyped constant
	u %= 3        // target: integer %=
	x /= 2        // target: floating-point number
	m *= 1.5      // target: named type
	sl[i] -= 2    // target: slice element
	arr[0] += i   // target: element of a pointer to an array
	p.n += 1      // target: field
	*(&i) += 1    // target: pointer dereference
	s += "x"      // not a target: string
	mp["a"] += 1  // not a target: map elements are not addressable
	e[0] += 1     // not a target: index into a type parameter
	i <<= 1       // not a target: shift
	i &= 1        // not a target: bitwise operation
	i++           // not a target: ++
	i = i + 1     // not a target as an assignment (the + on the right-hand side is an AOR target)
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
		t.Errorf("AOR targets of assignment operators = %q, want %q", got, want)
	}
}

func TestCondTargetFor(t *testing.T) {
	f, info := check(t, `package p

func g(n int) {
	for i := 0; i < n; i++ { // target
	}
	for {                    // no condition
		break
	}
	for true {               // not a target: constant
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
		t.Errorf("COND targets of for = %q, want %q", got, want)
	}
}

func TestSelect(t *testing.T) {
	got, err := Select([]string{"zero", "ROR", " cond ", "ror"})
	if want := []string{"ROR", "COND", "ZERO"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("Select = %q, %v; want %q", got, err, want)
	}
	for _, bad := range [][]string{nil, {}, {"ROR", "XYZ"}, {""}} {
		if _, err := Select(bad); err == nil {
			t.Errorf("Select(%q) did not return an error", bad)
		}
	}
}
