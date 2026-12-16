package instrument

import (
	"encoding/json"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// checkPkg type-checks src and returns it as a Package. It writes src to dir/p.go.
func checkPkg(t *testing.T, dir, src string) *Package {
	t.Helper()
	path := filepath.Join(dir, "p.go")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}}
	tp, err := (&types.Config{Importer: importer.ForCompiler(fset, "source", nil)}).Check("example.com/p", fset, []*ast.File{f}, info)
	if err != nil {
		t.Fatal(err)
	}
	return &Package{PkgPath: "example.com/p", Name: "p", Dir: dir, Fset: fset, Files: []*ast.File{f}, Types: tp, Info: info}
}

// typeCheck type-checks the transformed files together with the runtime file.
func typeCheck(t *testing.T, files map[string][]byte) {
	t.Helper()
	fset := token.NewFileSet()
	var asts []*ast.File
	for name, src := range files {
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("%s をパースできません: %v\n%s", name, err, src)
		}
		asts = append(asts, f)
	}
	conf := &types.Config{Importer: importer.Default()}
	if _, err := conf.Check("example.com/p", fset, asts, nil); err != nil {
		t.Fatalf("変換後のソースが型検査を通りません: %v", err)
	}
}

func TestInstrumentNested(t *testing.T) {
	const src = "package p\n\nfunc g(b bool) int {\n\tif b {\n\t\treturn 1\n\t}\n\treturn 0\n}\n\nfunc F(a, b, c int) bool {\n\treturn g(a < b) < c\n}\n"
	dir := t.TempDir()
	p := checkPkg(t, dir, src)
	out := t.TempDir()
	res, err := Instrument([]*Package{p}, out, Options{Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Mutants) != 10 {
		t.Fatalf("ミュータントの数 = %d, want 10", len(res.Mutants))
	}
	orig := filepath.Join(dir, "p.go")
	got, err := os.ReadFile(res.Overlay[orig])
	if err != nil {
		t.Fatal(err)
	}
	// The outer comparison comes first and gets IDs 0 to 4; the inner one gets IDs 5 to 9.
	const wantLine = "\treturn _gomutator_cmp(0, 0, g(_gomutator_cmp(5, 0, a , b)) , c)\n"
	if !strings.Contains(string(got), wantLine) {
		t.Errorf("変換後のソース:\n%s\n次の行を含むはず:\n%s", got, wantLine)
	}
	// The number of lines does not change, so line numbers match the original source.
	if strings.Count(string(got), "\n") != strings.Count(src, "\n") {
		t.Errorf("行の数が変わりました")
	}
	rt := filepath.Join(dir, RuntimeFileName)
	rtSrc, err := os.ReadFile(res.Overlay[rt])
	if err != nil {
		t.Fatalf("ランタイムファイルが overlay にありません: %v", err)
	}
	typeCheck(t, map[string][]byte{"p.go": got, RuntimeFileName: rtSrc})

	// The original file is not modified.
	if b, _ := os.ReadFile(orig); string(b) != src {
		t.Errorf("元ファイルが書き換えられました")
	}
	if _, err := os.Stat(rt); err == nil {
		t.Errorf("元のディレクトリにランタイムファイルが作られました")
	}
}

func TestInstrumentCRLFAndMultiline(t *testing.T) {
	src := strings.ReplaceAll("package p\n\nfunc F(a, b int) bool {\n\treturn a >=\n\t\tb\n}\n", "\n", "\r\n")
	dir := t.TempDir()
	p := checkPkg(t, dir, src)
	res, err := Instrument([]*Package{p}, t.TempDir(), Options{Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(res.Overlay[filepath.Join(dir, "p.go")])
	if err != nil {
		t.Fatal(err)
	}
	want := "\treturn _gomutator_cmp(0, 3, a ,\r\n\t\tb)\r\n"
	if !strings.Contains(string(got), want) {
		t.Errorf("変換後のソース:\n%q\n次を含むはず: %q", got, want)
	}
	if m := res.Mutants[0]; m.Pos.Line != 4 || m.Original != ">=" {
		t.Errorf("ミュータントの位置 = %v %s, want 4 行目の >=", m.Pos, m.Original)
	}
}

func TestInstrumentLineDirective(t *testing.T) {
	for _, directive := range []string{"//line other.go:10:7", "//line other.go:10"} {
		t.Run(directive, func(t *testing.T) {
			src := "package p\n\n" + directive + "\nfunc F(a, b int) bool { return a < b }\n"
			dir := t.TempDir()
			p := checkPkg(t, dir, src)
			res, err := Instrument([]*Package{p}, t.TempDir(), Options{Mutators: rorOnly})
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Mutants) == 0 {
				t.Fatal("ミュータントがありません")
			}
			op := strings.Index(src, "<")
			line := strings.Count(src[:op], "\n") + 1
			col := op - strings.LastIndex(src[:op], "\n")
			path := filepath.Join(dir, "p.go")
			for _, m := range res.Mutants {
				if m.Pos.Filename != path || m.Pos.Line != line || m.Pos.Column != col {
					t.Errorf("Pos = %s:%d:%d, want %s:%d:%d", m.Pos.Filename, m.Pos.Line, m.Pos.Column, path, line, col)
				}
				if m.End.Filename != path || m.End.Line != line || m.End.Column != col+1 {
					t.Errorf("End = %s:%d:%d, want %s:%d:%d", m.End.Filename, m.End.Line, m.End.Column, path, line, col+1)
				}
			}
		})
	}
}

func TestInstrumentNoMutants(t *testing.T) {
	dir := t.TempDir()
	p := checkPkg(t, dir, "package p\n\nfunc F(a, b int) int { return a + b }\n")
	res, err := Instrument([]*Package{p}, t.TempDir(), Options{Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Mutants) != 0 || len(res.Overlay) != 0 {
		t.Errorf("ミュータント %d 個、overlay %d 件, want どちらも 0", len(res.Mutants), len(res.Overlay))
	}
}

func TestInstrumentCollisions(t *testing.T) {
	t.Run("識別子", func(t *testing.T) {
		p := checkPkg(t, t.TempDir(), "package p\n\nvar _gomutator_cmp = 1\n\nfunc F(a, b int) bool { return a < b }\n")
		_, err := Instrument([]*Package{p}, t.TempDir(), Options{Mutators: rorOnly})
		if err == nil || !strings.Contains(err.Error(), "_gomutator_cmp") {
			t.Errorf("err = %v, 識別子の衝突のエラーになるはず", err)
		}
	})
	t.Run("ファイル名", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, RuntimeFileName), []byte("package p\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		p := checkPkg(t, dir, "package p\n\nfunc F(a, b int) bool { return a < b }\n")
		_, err := Instrument([]*Package{p}, t.TempDir(), Options{Mutators: rorOnly})
		if err == nil || !strings.Contains(err.Error(), RuntimeFileName) {
			t.Errorf("err = %v, ファイル名の衝突のエラーになるはず", err)
		}
	})
}

func TestWriteOverlay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "overlay.json")
	want := map[string]string{`C:\src\a.go`: `C:\tmp\a.go`}
	if err := WriteOverlay(path, want); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Replace map[string]string }
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Replace[`C:\src\a.go`] != `C:\tmp\a.go` {
		t.Errorf("overlay = %s", b)
	}
}

// TestWriteSubset checks that embedding only some of the comparisons does not change the IDs, and
// that the runtime file stays.
func TestWriteSubset(t *testing.T) {
	const src = "package p\n\nfunc F(a, b int) bool { return a < b }\n\nfunc G(a, b int) bool { return a > b }\n"
	dir := t.TempDir()
	p := checkPkg(t, dir, src)
	in, err := New([]*Package{p}, Options{Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Sites) != 2 || in.Sites[0].ID != 0 || in.Sites[1].ID != 5 {
		t.Fatalf("比較 = %d 個(ID %v), want 2 個(ID 0 と 5)", len(in.Sites), in.Sites)
	}
	for _, m := range in.Mutants {
		if m.Site != m.ID/5*5 {
			t.Errorf("ミュータント %d の Site = %d", m.ID, m.Site)
		}
	}
	orig := filepath.Join(dir, "p.go")
	rt := filepath.Join(dir, RuntimeFileName)

	// Embed only the second one. Its ID is still 5.
	out, err := in.Write(t.TempDir(), func(s *Site) bool { return s.ID == 5 })
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out.Overlay[orig])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "return a < b }") || !strings.Contains(string(got), "_gomutator_cmp(5, 2, a , b)") {
		t.Errorf("変換後のソース:\n%s", got)
	}

	// The runtime file is added even when nothing is embedded (to identify failures not caused by
	// the comparisons).
	out, err = in.Write(t.TempDir(), func(*Site) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := out.Overlay[orig]; ok {
		t.Errorf("比較を埋め込まないのに、元ファイルが overlay にあります")
	}
	if _, ok := out.Overlay[rt]; !ok {
		t.Errorf("ランタイムファイルが overlay にありません")
	}
}

// TestSiteAt checks that SiteAt returns the innermost comparison that contains a line and column of
// the transformed file.
func TestSiteAt(t *testing.T) {
	const src = "package p\n\nfunc g(b bool) int {\n\tif b {\n\t\treturn 1\n\t}\n\treturn 0\n}\n\nfunc F(a, b, c int) bool {\n\treturn g(a < b) < c\n}\n"
	dir := t.TempDir()
	p := checkPkg(t, dir, src)
	in, err := New([]*Package{p}, Options{Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	out, err := in.Write(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	orig := filepath.Join(dir, "p.go")
	dst := out.Overlay[orig]
	// Line 11 is "\treturn _gomutator_cmp(0, 0, g(_gomutator_cmp(5, 0, a , b)) , c)".
	line := "\treturn _gomutator_cmp(0, 0, g(_gomutator_cmp(5, 0, a , b)) , c)"
	col := func(sub string) int { return strings.Index(line, sub) + 1 }
	tests := []struct {
		name string
		file string
		col  int
		want int // Site.ID; -1 means not found
	}{
		{"外側の呼び出しの始まり", dst, col("_gomutator_cmp(0"), 0},
		{"内側の呼び出しの始まり", dst, col("_gomutator_cmp(5"), 5},
		{"内側の引数", dst, col("a , b"), 5},
		{"外側の 2 つ目の引数", dst, col(", c)") + 2, 0},
		{"return", dst, col("return"), -1},
		{"元ファイルのパスでも引ける", orig, col("_gomutator_cmp(5"), 5},
		{"大文字小文字の違うパス", strings.ToUpper(dst), col("_gomutator_cmp(5"), 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name == "大文字小文字の違うパス" && runtime.GOOS != "windows" {
				t.Skip("Windows だけ")
			}
			s := out.SiteAt(tt.file, 11, tt.col)
			got := -1
			if s != nil {
				got = s.ID
			}
			if got != tt.want {
				t.Errorf("SiteAt(11, %d) = %d, want %d", tt.col, got, tt.want)
			}
		})
	}
	if s := out.SiteAt(dst, 99, 1); s != nil {
		t.Errorf("範囲の外で %v が返りました", s.ID)
	}
}

func TestNewOldGoVersion(t *testing.T) {
	p := checkPkg(t, t.TempDir(), "package p\n\nfunc F(a, b int) bool { return a < b }\n")
	p.GoVersion = "1.17"
	if _, err := New([]*Package{p}, Options{Mutators: rorOnly}); err == nil || !strings.Contains(err.Error(), "1.18 以上") {
		t.Errorf("err = %v, go 1.17 のエラーになるはず", err)
	}
	p.GoVersion = "1.18"
	if _, err := New([]*Package{p}, Options{Mutators: rorOnly}); err != nil {
		t.Errorf("go 1.18 でエラー: %v", err)
	}
}

// TestNamedBoolResult checks that a comparison of an ordered type whose result is used as a named
// bool type keeps its 5 mutants and is wrapped as (_gomutator_cmp(…) == true), which turns the
// result back into an untyped bool. A comparison whose result is a bool (G) is still wrapped in
// _gomutator_cmp alone.
func TestNamedBoolResult(t *testing.T) {
	const src = `package p

type MyBool bool

func F(a, b int) MyBool { return a < b }

func G(a, b int) bool { return a > b }

func H(a, b int) MyBool { return a == b }

func J(a, b float64) bool { return bool(MyBool(a >= b)) }
`
	dir := t.TempDir()
	p := checkPkg(t, dir, src)
	in, err := New([]*Package{p}, Options{Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	// F, G, H and J have 5 each (starting at IDs 0, 5, 10 and 15).
	if len(in.Sites) != 4 || len(in.Mutants) != 20 {
		t.Fatalf("比較 %d 個、ミュータント %d 個, want 4 個と 20 個", len(in.Sites), len(in.Mutants))
	}
	out, err := in.Write(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out.Overlay[filepath.Join(dir, "p.go")])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"return (_gomutator_cmp(0, 0, a , b) == true) }",
		"return _gomutator_cmp(5, 2, a , b) }",
		"return (_gomutator_cmp(10, 4, a , b) == true) }",
		"return bool(MyBool((_gomutator_cmp(15, 3, a , b) == true))) }",
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("変換後のソースに %q がありません:\n%s", want, got)
		}
	}
	rtSrc, err := os.ReadFile(out.Overlay[filepath.Join(dir, RuntimeFileName)])
	if err != nil {
		t.Fatal(err)
	}
	typeCheck(t, map[string][]byte{"p.go": got, RuntimeFileName: rtSrc})
}

// TestInstrumentEquality checks that == and != on types that are not ordered are wrapped in a form
// that keeps the original comparison and inverts its result, and that the same form is used where
// the result is used as a named bool type (verified by type-checking). It also checks that the
// source type-checks with every mutator, which wraps the same ranges as conditions and returns.
func TestInstrumentEquality(t *testing.T) {
	const src = `package p

type MyBool bool

type S struct{ A int }

func h(b MyBool) MyBool { return b }

func F(p, q *int, err error, a, b int, c bool, s1, s2 S, sl []int) MyBool {
	if err != nil {
		return h(p == q)
	}
	_ = a < b == c
	var m MyBool = s1 != s2
	return m || sl == nil
}
`
	dir := t.TempDir()
	p := checkPkg(t, dir, src)
	in, err := New([]*Package{p}, Options{Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	// err != nil, p == q, a < b == c, a < b, s1 != s2, sl == nil. Only the ordered a < b has 5.
	if len(in.Sites) != 6 || len(in.Mutants) != 10 {
		t.Fatalf("場所 %d 個、ミュータント %d 個, want 6 個と 10 個", len(in.Sites), len(in.Mutants))
	}
	out, err := in.Write(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out.Overlay[filepath.Join(dir, "p.go")])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"\tif ((err != nil) != _gomutator_on(0)) {\n",
		"\t\treturn h(((p == q) != _gomutator_on(1)))\n",
		// a < b == c is (a < b) == c. The outer swap is ID 2, and the inner ordered comparison is
		// IDs 3 to 7.
		"\t_ = ((_gomutator_cmp(3, 0, a , b) == c) != _gomutator_on(2))\n",
		"\tvar m MyBool = ((s1 != s2) != _gomutator_on(8))\n",
		"\treturn m || ((sl == nil) != _gomutator_on(9))\n",
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("変換後のソースに %q がありません:\n%s", want, got)
		}
	}
	for _, m := range in.Mutants {
		if m.Site != 3 && !(m.Original == "==" && m.Replacement == "!=" || m.Original == "!=" && m.Replacement == "==") {
			t.Errorf("ミュータント %d: %s → %s, == と != の入れ替えのはず", m.ID, m.Original, m.Replacement)
		}
	}
	rt, err := os.ReadFile(out.Overlay[filepath.Join(dir, RuntimeFileName)])
	if err != nil {
		t.Fatal(err)
	}
	typeCheck(t, map[string][]byte{"p.go": got, RuntimeFileName: rt})

	// Every mutator (they wrap the same ranges as the if condition and the return result).
	all, err := New([]*Package{p}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	out, err = all.Write(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(out.Overlay[filepath.Join(dir, "p.go")])
	if err != nil {
		t.Fatal(err)
	}
	typeCheck(t, map[string][]byte{"p.go": got, RuntimeFileName: rt})
	if strings.Count(string(got), "\n") != strings.Count(src, "\n") {
		t.Errorf("行の数が変わりました:\n%s", got)
	}
	for _, want := range []string{"if _gomutator_cond(", ", ((err != nil) != _gomutator_on(", "return _gomutator_zero[MyBool]("} {
		if !strings.Contains(string(got), want) {
			t.Errorf("変換後のソースに %q がありません:\n%s", want, got)
		}
	}
}

// TestInstrumentAllMutators checks that source with every mutator embedded type-checks, keeps its
// number of lines, and nests wraps of the same range (if condition and comparison, return result
// and comparison) in the right order.
func TestInstrumentAllMutators(t *testing.T) {
	const src = `package p

type MyBool bool

type E struct{}

func (*E) Error() string { return "e" }

var sink int

func F(a, b int) bool {
	if a < b {
		return a < b
	}
	return false
}

func G(m MyBool, x float64) (float64, error) {
	if m {
		return 1, nil
	}
	f := func() int { return 2 }
	sink = f()
	x = x * 2
	if x > 10 {
		return x, &E{}
	} else if x > 5 {
		sink++
	}
	return x / 2, nil
}
`
	dir := t.TempDir()
	p := checkPkg(t, dir, src)
	in, err := New([]*Package{p}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	out, err := in.Write(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out.Overlay[filepath.Join(dir, "p.go")])
	if err != nil {
		t.Fatal(err)
	}
	rt, err := os.ReadFile(out.Overlay[filepath.Join(dir, RuntimeFileName)])
	if err != nil {
		t.Fatal(err)
	}
	typeCheck(t, map[string][]byte{"p.go": got, RuntimeFileName: rt})
	if strings.Count(string(got), "\n") != strings.Count(src, "\n") {
		t.Errorf("行の数が変わりました:\n%s", got)
	}
	for _, want := range []string{
		// The if condition is outside, the comparison inside.
		"if _gomutator_cond(1, _gomutator_cmp(3, 0, a , b)) {",
		// The return result is outside, the comparison inside.
		"return _gomutator_zero[bool](8, _gomutator_cmp(9, 0, a , b))",
		// A return with two results wraps both with the same ID. The types come from the signature.
		"return _gomutator_zero[float64](18, 1), _gomutator_zero[error](18, nil)",
		// A return inside a function literal uses the signature of the literal.
		"return _gomutator_zero[int](",
		// Statement deletion.
		"if _gomutator_on(",
		"_gomutator_farith(",
		// A condition of a named bool type.
		"if _gomutator_cond(16, m) {",
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("変換後のソースに %q がありません:\n%s", want, got)
		}
	}
	// return false is already the zero value, so it is not wrapped.
	if strings.Contains(string(got), "_gomutator_zero[bool]") && strings.Contains(string(got), ", false)") || !strings.Contains(string(got), "return false") {
		t.Errorf("return false を包んでいます:\n%s", got)
	}

	// The count per mutator, and no duplicate MutantKey.
	count := map[string]int{}
	keys := map[string]bool{}
	for _, m := range in.Mutants {
		count[m.Mutator]++
		if keys[m.Key] {
			t.Errorf("MutantKey が重なっています: %+v", m)
		}
		keys[m.Key] = true
	}
	want := map[string]int{
		"ROR":  20, // 4 sites (a < b twice, x > 10, x > 5) × 5
		"AOR":  2,  // x * 2, x / 2
		"COND": 8,  // a < b, m, x > 10, x > 5
		"STMT": 3,  // sink = f(), x = x * 2, sink++
		"ZERO": 6,  // return a < b; return 1, nil; return 2; return x, &E{}; return x / 2, nil; return "e" in Error
	}
	for k, n := range want {
		if count[k] != n {
			t.Errorf("%s のミュータント = %d, want %d(全体 %v)", k, count[k], n, count)
		}
	}
}

// TestRuntimeSource checks that the runtime file type-checks on its own. If it did not, no package
// would build.
func TestRuntimeSource(t *testing.T) {
	typeCheck(t, map[string][]byte{RuntimeFileName: RuntimeSource("p", 0, 10)})
}

// TestInstrumentLoopAndAssign checks that source with wrapped for conditions and assignment
// operators type-checks and is wrapped as expected. The assignment operators are in statement
// position (with the statement deletion outside), in the post statement of a for, and in the
// initializer of an if.
func TestInstrumentLoopAndAssign(t *testing.T) {
	const src = `package p

func Sum(xs []int) int {
	s := 0
	for i := 0; i < len(xs); i += 1 {
		s += xs[i]
	}
	return s
}

func Inc(x float64, m map[string]int) bool {
	m["a"] += 1
	if x += 1; x > 0 {
		return true
	}
	return false
}
`
	dir := t.TempDir()
	p := checkPkg(t, dir, src)
	in, err := New([]*Package{p}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	out, err := in.Write(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out.Overlay[filepath.Join(dir, "p.go")])
	if err != nil {
		t.Fatal(err)
	}
	rt, err := os.ReadFile(out.Overlay[filepath.Join(dir, RuntimeFileName)])
	if err != nil {
		t.Fatal(err)
	}
	typeCheck(t, map[string][]byte{"p.go": got, RuntimeFileName: rt})
	if strings.Count(string(got), "\n") != strings.Count(src, "\n") {
		t.Errorf("行の数が変わりました:\n%s", got)
	}
	for _, want := range []string{
		// The for condition is outside, the comparison inside. += in the post statement becomes the
		// helper that takes an address.
		"for i := 0; _gomutator_cond(0, _gomutator_cmp(2, 0, i , len(xs))); _gomutator_iassign(7, 0, &i , 1) {",
		// The statement deletion is outside, the assignment operator inside.
		"if _gomutator_on(8) {} else { _gomutator_iassign(9, 0, &s , xs[i]) }",
		// The initializer of an if. It uses the floating-point helper.
		"if _gomutator_fassign(",
		// A map element gets only the statement deletion.
		"} else { m[\"a\"] += 1 }",
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("変換後のソースに %q がありません:\n%s", want, got)
		}
	}
	count := map[string]int{}
	for _, m := range in.Mutants {
		count[m.Mutator+" "+m.Original+"→"+m.Replacement]++
	}
	for k, n := range map[string]int{"AOR +=→-=": 3, "COND 条件→true": 2, "COND 条件→false": 2} {
		if count[k] != n {
			t.Errorf("%s = %d, want %d(全体 %v)", k, count[k], n, count)
		}
	}
}
