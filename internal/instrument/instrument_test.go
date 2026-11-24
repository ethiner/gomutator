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

// checkPkg は src を型検査して Package を作ります。src は dir/p.go に書き出します。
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
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
	tp, err := (&types.Config{}).Check("example.com/p", fset, []*ast.File{f}, info)
	if err != nil {
		t.Fatal(err)
	}
	return &Package{PkgPath: "example.com/p", Name: "p", Dir: dir, Fset: fset, Files: []*ast.File{f}, Types: tp, Info: info}
}

// typeCheck は変換後のファイルとランタイムファイルを合わせて型検査します。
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
	// 外側の比較が先に ID 0 から 4、内側の比較が ID 5 から 9 を受け取る。
	const wantLine = "\treturn _gomutator_cmp(0, 0, g(_gomutator_cmp(5, 0, a , b)) , c)\n"
	if !strings.Contains(string(got), wantLine) {
		t.Errorf("変換後のソース:\n%s\n次の行を含むはず:\n%s", got, wantLine)
	}
	// 行の数が変わらないので、元のソースと行番号が対応する。
	if strings.Count(string(got), "\n") != strings.Count(src, "\n") {
		t.Errorf("行の数が変わりました")
	}
	rt := filepath.Join(dir, RuntimeFileName)
	rtSrc, err := os.ReadFile(res.Overlay[rt])
	if err != nil {
		t.Fatalf("ランタイムファイルが overlay にありません: %v", err)
	}
	typeCheck(t, map[string][]byte{"p.go": got, RuntimeFileName: rtSrc})

	// 元ファイルは書き換えない。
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

// TestWriteSubset は、一部の比較だけを埋め込んでも ID が変わらず、ランタイムファイルは
// 残ることを確かめます。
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

	// 2 つ目だけ埋め込む。ID は 5 のまま。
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

	// どれも埋め込まなくても、ランタイムファイルは足す(比較のせいでない失敗を見分けるため)。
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

// TestSiteAt は、変換後のファイルの行と列から、それを含む一番内側の比較を返すことを確かめます。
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
	// 11 行目は「\treturn _gomutator_cmp(0, 0, g(_gomutator_cmp(5, 0, a , b)) , c)」。
	line := "\treturn _gomutator_cmp(0, 0, g(_gomutator_cmp(5, 0, a , b)) , c)"
	col := func(sub string) int { return strings.Index(line, sub) + 1 }
	tests := []struct {
		name string
		file string
		col  int
		want int // Site.ID。-1 は見つからない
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

// TestUnwrappable は、名前付きの bool 型として使われる順序のある型の < などは、ミュータントは作られるが
// 埋め込まれず、== と != は入れ替えの 1 個として埋め込まれることを確かめます。
func TestUnwrappable(t *testing.T) {
	const src = "package p\n\ntype MyBool bool\n\nfunc F(a, b int) MyBool { return a < b }\n\nfunc G(a, b int) bool { return a > b }\n\nfunc H(a, b int) MyBool { return a == b }\n"
	dir := t.TempDir()
	p := checkPkg(t, dir, src)
	in, err := New([]*Package{p}, Options{Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	// F と G は 5 個ずつ、H は入れ替えの 1 個(ID 10)。
	if len(in.Sites) != 3 || len(in.Mutants) != 11 {
		t.Fatalf("比較 %d 個、ミュータント %d 個, want 3 個と 11 個", len(in.Sites), len(in.Mutants))
	}
	want := "比較の結果が MyBool 型として使われているので、bool を返すヘルパーで包むとビルドできません"
	if in.Sites[0].Unwrappable != want || in.Sites[1].Unwrappable != "" || in.Sites[2].Unwrappable != "" {
		t.Errorf("Unwrappable = %q, %q, %q; want %q, 空, 空", in.Sites[0].Unwrappable, in.Sites[1].Unwrappable, in.Sites[2].Unwrappable, want)
	}
	if m := in.Sites[2].Mutants; len(m) != 1 || m[0].Original != "==" || m[0].Replacement != "!=" {
		t.Errorf("H のミュータント = %+v, == → != の 1 個のはず", m)
	}
	out, err := in.Write(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out.Overlay[filepath.Join(dir, "p.go")])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "return a < b }") || !strings.Contains(string(got), "_gomutator_cmp(5, 2, a , b)") ||
		!strings.Contains(string(got), "return ((a == b) != _gomutator_on(10)) }") {
		t.Errorf("F は包まず、G は _gomutator_cmp で、H は反転の形で包むはず:\n%s", got)
	}
	rtSrc, err := os.ReadFile(out.Overlay[filepath.Join(dir, RuntimeFileName)])
	if err != nil {
		t.Fatal(err)
	}
	typeCheck(t, map[string][]byte{"p.go": got, RuntimeFileName: rtSrc})
}

// TestInstrumentEquality は、順序のある型でない == と != を、元の比較を残して結果を反転する形で包み、
// 結果が名前付きの bool 型として使われる場所でも Unwrappable にしないことを確かめます。
// 全種類の mutator で、条件や return と同じ範囲を包んでも型検査を通ることも確かめます。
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
	// err != nil、p == q、a < b == c、a < b、s1 != s2、sl == nil。順序のある a < b だけが 5 個。
	if len(in.Sites) != 6 || len(in.Mutants) != 10 {
		t.Fatalf("場所 %d 個、ミュータント %d 個, want 6 個と 10 個", len(in.Sites), len(in.Mutants))
	}
	for _, s := range in.Sites {
		if s.Unwrappable != "" {
			t.Errorf("場所 %d が Unwrappable: %s", s.ID, s.Unwrappable)
		}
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
		// a < b == c は (a < b) == c。外側の入れ替えが ID 2、内側の順序の比較が ID 3 から 7。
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

	// 全種類の mutator(if の条件、return の結果と同じ範囲を包む)。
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

// TestInstrumentAllMutators は、全種類の mutator で埋め込んだソースが型検査を通り、行の数が変わらず、
// 同じ範囲の入れ子(if の条件と比較、return の結果と比較)が正しい順で包まれることを確かめます。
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
		// if の条件が外側、比較が内側。
		"if _gomutator_cond(1, _gomutator_cmp(3, 0, a , b)) {",
		// return の結果が外側、比較が内側。
		"return _gomutator_zero[bool](8, _gomutator_cmp(9, 0, a , b))",
		// 結果が 2 つの return は、同じ ID で両方を包む。型はシグネチャから取る。
		"return _gomutator_zero[float64](18, 1), _gomutator_zero[error](18, nil)",
		// 関数リテラルの中の return は、リテラルのシグネチャを使う。
		"return _gomutator_zero[int](",
		// 文の削除。
		"if _gomutator_on(",
		"_gomutator_farith(",
		// 名前付き bool の条件。
		"if _gomutator_cond(16, m) {",
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("変換後のソースに %q がありません:\n%s", want, got)
		}
	}
	// return false はすでにゼロ値なので包まない。
	if strings.Contains(string(got), "_gomutator_zero[bool]") && strings.Contains(string(got), ", false)") || !strings.Contains(string(got), "return false") {
		t.Errorf("return false を包んでいます:\n%s", got)
	}

	// 種類ごとの個数と、MutantKey が重ならないこと。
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
		"ROR":  20, // a < b が 2 か所、x > 10、x > 5 の 4 か所 × 5
		"AOR":  2,  // x * 2、x / 2
		"COND": 8,  // a < b、m、x > 10、x > 5
		"STMT": 3,  // sink = f()、x = x * 2、sink++
		"ZERO": 6,  // return a < b、return 1, nil、return 2、return x, &E{}、return x / 2, nil、Error の return "e"
	}
	for k, n := range want {
		if count[k] != n {
			t.Errorf("%s のミュータント = %d, want %d(全体 %v)", k, count[k], n, count)
		}
	}
}

// TestRuntimeSource は、ランタイムファイルだけでも型検査を通ることを確かめます。
// ここが通らないと、すべてのパッケージがビルドできなくなります。
func TestRuntimeSource(t *testing.T) {
	typeCheck(t, map[string][]byte{RuntimeFileName: RuntimeSource("p")})
}

// TestInstrumentLoopAndAssign は、for の条件と代入演算子を包んだソースが型検査を通り、
// 包み方が期待どおりであることを確かめます。代入演算子は、文の位置(文の削除が外側)、
// for の後処理、if の初期化の位置に置きます。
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
		// for の条件が外側、比較が内側。後処理の += はアドレスを渡すヘルパーにする。
		"for i := 0; _gomutator_cond(0, _gomutator_cmp(2, 0, i , len(xs))); _gomutator_iassign(7, 0, &i , 1) {",
		// 文の削除が外側、代入演算子が内側。
		"if _gomutator_on(8) {} else { _gomutator_iassign(9, 0, &s , xs[i]) }",
		// if の初期化の位置。浮動小数点数のヘルパーを使う。
		"if _gomutator_fassign(",
		// map の要素は文の削除だけ。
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
