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
	res, err := Instrument([]*Package{p}, out)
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
	res, err := Instrument([]*Package{p}, t.TempDir())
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

func TestInstrumentNoMutants(t *testing.T) {
	dir := t.TempDir()
	p := checkPkg(t, dir, "package p\n\nfunc F(a, b int) int { return a + b }\n")
	res, err := Instrument([]*Package{p}, t.TempDir())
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
		_, err := Instrument([]*Package{p}, t.TempDir())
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
		_, err := Instrument([]*Package{p}, t.TempDir())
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
