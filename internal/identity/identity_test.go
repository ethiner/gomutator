package identity

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

func parse(t *testing.T, src string) *ast.File {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// scopeHash returns the ScopeHash of the first declaration in src.
func scopeHash(t *testing.T, src string) string {
	t.Helper()
	return Scopes(parse(t, "package p\n\n"+src))[0].Hash
}

func TestScopeHashSame(t *testing.T) {
	base := "func F(x []int, a int) []int {\n\treturn x[a:]\n}\n"
	for name, src := range map[string]string{
		"comments":            "// F returns something.\nfunc F(x []int, a int) []int {\n\t// here\n\treturn x[a:] // end of line\n}\n",
		"spaces and newlines": "func F(x []int,\n\ta int) []int { return x[a:] }\n",
		"leading blank lines": "\n\n\nfunc F(x []int, a int) []int {\n\treturn x[a:]\n}\n",
	} {
		if got, want := scopeHash(t, src), scopeHash(t, base); got != want {
			t.Errorf("%s: ScopeHash changed", name)
		}
	}
}

func TestScopeHashDifferent(t *testing.T) {
	pairs := map[string][2]string{
		"omitted slice bound": {"func F(x []int, a int) []int { return x[a:] }", "func F(x []int, a int) []int { return x[:a] }"},
		"operator":            {"func F(a, b int) bool { return a < b }", "func F(a, b int) bool { return a <= b }"},
		"literal":             {"func F() int { return 1 }", "func F() int { return 2 }"},
		"name":                {"func F(a int) int { return a }", "func G(a int) int { return a }"},
		"var and const":       {"var X = 1", "const X = 1"},
		"string literal":      {`func F() string { return "a" }`, "func F() string { return `a` }"},
		// Cases that differ only in whether a position field (CallExpr.Ellipsis, TypeSpec.Assign)
		// is set.
		"variadic argument expansion": {"func F(xs ...any) string { return fmt.Sprint(xs...) }", "func F(xs ...any) string { return fmt.Sprint(xs) }"},
		"definition and alias":        {"type T int", "type T = int"},
	}
	for name, p := range pairs {
		if scopeHash(t, p[0]) == scopeHash(t, p[1]) {
			t.Errorf("%s: ScopeHash is the same for both", name)
		}
	}
}

func TestScopes(t *testing.T) {
	f := parse(t, `package p

type T struct{}

func (t *T) M() {}

func (t T) N() {}

func F() {}

func init() {}

var (
	a, b = 1, 2
	_    = 3
)

const C = 1
`)
	var got []string
	for _, s := range Scopes(f) {
		got = append(got, s.Name)
	}
	want := []string{"type T", "func (*T) M", "func (T) N", "func F", "func init", "var a, b", "var _", "const C"}
	if len(got) != len(want) {
		t.Fatalf("Scopes = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Scopes[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestPaths(t *testing.T) {
	f := parse(t, "package p\n\nfunc F(a, b int) bool { return a < b || b < a }\n")
	fn := f.Decls[0]
	paths := Paths(fn)
	var cmps []string
	ast.Inspect(fn, func(n ast.Node) bool {
		if e, ok := n.(*ast.BinaryExpr); ok && e.Op != token.LOR {
			cmps = append(cmps, paths[e])
		}
		return true
	})
	if len(cmps) != 2 || cmps[0] == cmps[1] || cmps[0] == "" {
		t.Errorf("AST paths of the comparisons = %q, want distinct non-empty values", cmps)
	}
	// Adding a declaration before the function does not change the paths inside it.
	f2 := parse(t, "package p\n\nvar X = 1\n\n// comment\nfunc F(a, b int) bool { return a < b || b < a }\n")
	paths2 := Paths(f2.Decls[1])
	var cmps2 []string
	ast.Inspect(f2.Decls[1], func(n ast.Node) bool {
		if e, ok := n.(*ast.BinaryExpr); ok && e.Op != token.LOR {
			cmps2 = append(cmps2, paths2[e])
		}
		return true
	})
	if len(cmps2) != 2 || cmps2[0] != cmps[0] || cmps2[1] != cmps[1] {
		t.Errorf("paths after the move = %q, want %q", cmps2, cmps)
	}
}

func TestHash(t *testing.T) {
	if Hash("ab", "c") == Hash("a", "bc") {
		t.Error("lists split at different points have the same hash")
	}
}
