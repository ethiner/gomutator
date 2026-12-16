package instrument

import (
	"fmt"
	"go/ast"
	"go/format"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// ignoreSrc is a source with every scope of a directive (trailing, next line, function doc, file)
// and with malformed directives.
const ignoreSrc = `package p

func use(...any) {}

func Line(a, b int) int {
	x := a + b //gomutator:ignore AOR 桁あふれは確かめない
	if a < b { //gomutator:ignore cond,ror 境界は別のテストで見る
		x++
	}
	//gomutator:ignore STMT 呼び出しを消しても見分けられない
	// 説明の行が続いてもよい
	use(x)
	return x * b
}

//gomutator:ignore all 防御のためのコード
func Guard(a int) int {
	if a > 10 {
		return 10
	}
	return a
}

func After(a int) int { return a - 1 }

func Bad(a, b int) int {
	x := a + b //gomutator:ignore AOR
	y := a - b //gomutator:ignore STMNT 綴りの誤り
	z := a * b //gomutator:ignore 理由だけ
	w := a % b //gomutator:ignroe AOR 名前の誤り
	//gomutator:ignore ZERO 次の行は空

	return x + y + z + w
}

//gomutator:ignore ZERO 次の行に ZERO がない
func NoZero(a, b int) {
	use(a / b)
}
`

// ignoreFileSrc is a source for checking that a file-ignore directive applies to the whole file (it
// ignores only ROR).
const ignoreFileSrc = `package p

//gomutator:file-ignore ROR 生成に近い表
func T(a, b int) bool { return a < b && a+b > 0 }
`

func ignoredOf(in *Instrumenter) map[string]string {
	got := map[string]string{}
	for _, m := range in.Ignored {
		got[fmt.Sprintf("%d:%s:%s→%s", m.Pos.Line, m.Mutator, m.Original, m.Replacement)] = m.Reason
	}
	return got
}

func TestIgnoreDirectives(t *testing.T) {
	dir := t.TempDir()
	p := checkPkg(t, dir, ignoreSrc)
	in, err := New([]*Package{p}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := ignoredOf(in)
	want := map[string]string{
		"6:AOR:+→-":       "桁あふれは確かめない",
		"7:COND:条件→true":  "境界は別のテストで見る",
		"7:COND:条件→false": "境界は別のテストで見る",
		"12:STMT:文→削除":    "呼び出しを消しても見分けられない",
	}
	for _, repl := range []string{"<=", ">", ">=", "==", "!="} {
		want["7:ROR:<→"+repl] = "境界は別のテストで見る"
	}
	// The whole of Guard (2 COND, 5 ROR, 2 ZERO).
	for _, k := range []string{"18:COND:条件→true", "18:COND:条件→false", "19:ZERO:return→ゼロ値", "21:ZERO:return→ゼロ値"} {
		want[k] = "防御のためのコード"
	}
	for _, repl := range []string{"<", "<=", ">=", "==", "!="} {
		want["18:ROR:>→"+repl] = "防御のためのコード"
	}
	for k, w := range want {
		if g, ok := got[k]; !ok || g != w {
			t.Errorf("%s: 止めた理由 = %q(止めた %v), want %q", k, g, ok, w)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s を止めました(理由 %q)", k, got[k])
		}
	}
	// Ignored mutants are not embedded. The others stay (STMT of x++, AOR and ZERO of return x * b,
	// After).
	for _, m := range in.Mutants {
		if _, ok := got[fmt.Sprintf("%d:%s:%s→%s", m.Pos.Line, m.Mutator, m.Original, m.Replacement)]; ok {
			t.Errorf("止めた %d:%s を埋め込みます", m.Pos.Line, m.Mutator)
		}
	}
	lines := map[int]bool{}
	for _, s := range in.Sites {
		lines[s.Mutants[0].Pos.Line] = true
	}
	for _, l := range []int{8, 13, 24} {
		if !lines[l] {
			t.Errorf("%d 行のミュータントがありません", l)
		}
	}
	if !in.Filtered["example.com/p"] {
		t.Error("止めたミュータントのあるパッケージが Filtered にありません")
	}

	// Malformed directives and directives that ignore nothing produce notices (and ignore nothing).
	var notes []string
	for _, n := range in.Notices {
		notes = append(notes, fmt.Sprintf("%d: %s", n.Pos.Line, n.Msg))
	}
	for _, w := range []string{
		"27: //gomutator:ignore に理由がありません",
		"28: //gomutator:ignore の mutator の名前が正しくありません: STMNT",
		"29: //gomutator:ignore の mutator の名前が正しくありません: 理由だけ",
		"30: 知らない注釈です: //gomutator:ignroe",
		"31: //gomutator:ignore が止めるミュータントがありません",
		"36: //gomutator:ignore が止めるミュータントがありません",
	} {
		if !slices.ContainsFunc(notes, func(n string) bool { return strings.HasPrefix(n, w) }) {
			t.Errorf("知らせに %q がありません:\n%s", w, strings.Join(notes, "\n"))
		}
	}
	if len(notes) != 6 {
		t.Errorf("知らせが %d 個, want 6:\n%s", len(notes), strings.Join(notes, "\n"))
	}
	n := 0
	for _, m := range in.Mutants {
		if m.Pos.Line >= 27 && m.Pos.Line <= 30 {
			n++
		}
	}
	if n != 4 {
		t.Errorf("誤った注釈の行のミュータント = %d 個, want 4(どれも止めない)", n)
	}
}

// TestIgnoreDirectivesSubset checks that directives that ignore nothing produce no notice when
// --mutators narrows the mutators (the mutants they ignore may simply not have been created).
// Malformed directives still do.
func TestIgnoreDirectivesSubset(t *testing.T) {
	p := checkPkg(t, t.TempDir(), ignoreSrc)
	in, err := New([]*Package{p}, Options{Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range in.Notices {
		if strings.Contains(n.Msg, "止めるミュータントがありません") {
			t.Errorf("%d: %s", n.Pos.Line, n.Msg)
		}
	}
	if len(in.Notices) != 4 {
		t.Errorf("知らせが %d 個, want 4(書き方の誤りだけ)", len(in.Notices))
	}
	for _, m := range in.Ignored {
		if m.Mutator != "ROR" {
			t.Errorf("使わない mutator の %s を止めました", m.Mutator)
		}
	}
	if got := len(in.Ignored); got != 10 {
		t.Errorf("止めた ROR = %d 個, want 10(7 行と 18 行)", got)
	}
}

func TestIgnoreFileDirective(t *testing.T) {
	dir := t.TempDir()
	p := checkPkg(t, dir, ignoreFileSrc)
	in, err := New([]*Package{p}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range in.Ignored {
		if m.Mutator != "ROR" || m.Reason != "生成に近い表" {
			t.Errorf("%d:%s %s→%s を理由 %q で止めました", m.Pos.Line, m.Mutator, m.Original, m.Replacement, m.Reason)
		}
	}
	if len(in.Ignored) != 10 {
		t.Errorf("止めた数 = %d, want 10(< と > の 5 個ずつ)", len(in.Ignored))
	}
	for _, m := range in.Mutants {
		if m.Mutator == "ROR" {
			t.Errorf("ROR の %s→%s が残りました", m.Original, m.Replacement)
		}
	}
	if len(in.Mutants) == 0 || len(in.Notices) != 0 {
		t.Errorf("残り %d 個(AOR と ZERO のはず)、知らせ %v", len(in.Mutants), in.Notices)
	}
}

// TestIgnoreDirectiveGofmt checks that gofmt leaves directives intact and that they do not end up
// in the text of doc comments (go/ast excludes comments in directive form, //name:…, from the doc
// text).
func TestIgnoreDirectiveGofmt(t *testing.T) {
	dir := t.TempDir()
	p := checkPkg(t, dir, ignoreSrc)
	for _, d := range p.Files[0].Decls {
		if text := docText(d); strings.Contains(text, "gomutator") {
			t.Errorf("doc の本文に注釈が入りました: %q", text)
		}
	}
	src, err := os.ReadFile(filepath.Join(dir, "p.go"))
	if err != nil {
		t.Fatal(err)
	}
	formatted, err := format.Source(src)
	if err != nil {
		t.Fatal(err)
	}
	if string(formatted) != ignoreSrc {
		t.Errorf("gofmt で変わりました:\n%s", formatted)
	}
}

// docText returns the text of the doc comment of declaration d (CommentGroup.Text of go/ast).
func docText(d ast.Decl) string {
	switch d := d.(type) {
	case *ast.FuncDecl:
		return d.Doc.Text()
	case *ast.GenDecl:
		return d.Doc.Text()
	}
	return ""
}

// ignoreReplSrc is a source whose directives select a single replacement (such as ROR:<=).
const ignoreReplSrc = `package p

func Clamp(x, lo int) int {
	if x < lo { //gomutator:ignore ROR:<= x == lo のときはどちらも lo を返す
		return lo
	}
	return x
}

func Flags(a, b int) bool {
	//gomutator:ignore COND:false,ror:== 説明
	if a > b {
		return a*b+1 > 0 //gomutator:ignore AOR:- 桁は見ない
	}
	return false
}

func Bad(a, b int) int {
	x := a + b //gomutator:ignore ROR:=> 誤り
	y := a - b //gomutator:ignore STMT:削除 誤り
	z := a * b //gomutator:ignore AOR:% 誤り
	return x + y + z
}
`

// TestIgnoreReplacement checks that a directive narrowed to one replacement ignores only the mutant
// with that replacement, and that the other replacements at the same site are still evaluated (the
// site is embedded).
func TestIgnoreReplacement(t *testing.T) {
	p := checkPkg(t, t.TempDir(), ignoreReplSrc)
	in, err := New([]*Package{p}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := ignoredOf(in)
	want := map[string]string{
		"4:ROR:<→<=":       "x == lo のときはどちらも lo を返す",
		"12:COND:条件→false": "説明",
		"12:ROR:>→==":      "説明",
		"13:AOR:+→-":       "桁は見ない",
	}
	if !maps.Equal(got, want) {
		t.Errorf("止めたもの = %v, want %v", got, want)
	}
	// The ROR site on line 4 is embedded, and the ignored <= also stays in Site.Mutants (for the ID
	// range). Only the other 4 are evaluated.
	var site *Site
	for _, s := range in.Sites {
		if s.Mutants[0].Pos.Line == 4 && s.Mutants[0].Mutator == "ROR" {
			site = s
		}
	}
	if site == nil || len(site.Mutants) != 5 {
		t.Fatalf("4 行の ROR の場所 = %+v, want ミュータント 5 個の場所", site)
	}
	var judged []string
	for _, m := range in.Mutants {
		if m.Site == site.ID {
			judged = append(judged, m.Replacement)
		}
		if _, ok := got[fmt.Sprintf("%d:%s:%s→%s", m.Pos.Line, m.Mutator, m.Original, m.Replacement)]; ok {
			t.Errorf("止めた %d:%s %s→%s を判定します", m.Pos.Line, m.Mutator, m.Original, m.Replacement)
		}
	}
	if !slices.Equal(judged, []string{">", ">=", "==", "!="}) {
		t.Errorf("4 行の ROR で判定する置換 = %v, want [> >= == !=]", judged)
	}

	var notes []string
	for _, n := range in.Notices {
		notes = append(notes, fmt.Sprintf("%d: %s", n.Pos.Line, n.Msg))
	}
	for _, w := range []string{
		"19: //gomutator:ignore の ROR の置換が正しくありません: =>(< <= > >= == != から選んでください。置換は → の右側です",
		"20: //gomutator:ignore の STMT は置換が 1 つだけなので、置換を選べません: STMT:削除",
		"21: //gomutator:ignore の AOR の置換が正しくありません: %",
	} {
		if !slices.ContainsFunc(notes, func(n string) bool { return strings.HasPrefix(n, w) }) {
			t.Errorf("知らせに %q がありません:\n%s", w, strings.Join(notes, "\n"))
		}
	}
	if len(notes) != 3 {
		t.Errorf("知らせが %d 個, want 3:\n%s", len(notes), strings.Join(notes, "\n"))
	}
}

// TestIgnoreLineDirective checks that the scope of a directive is decided by the lines of the
// original file even in a file that remaps lines with //line (deciding by the remapped lines
// mistook the directive for a trailing one, or panicked on an out-of-range line).
func TestIgnoreLineDirective(t *testing.T) {
	for _, target := range []string{"500", "2"} {
		src := "package p\n\n//line gen.tmpl:" + target + "\nfunc G(a, b int) bool {\n\t//gomutator:ignore ROR 生成元で確かめる\n\treturn a < b\n}\n"
		in, err := New([]*Package{checkPkg(t, t.TempDir(), src)}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if len(in.Ignored) != 5 || len(in.Notices) != 0 {
			t.Errorf("//line gen.tmpl:%s: 止めたもの %d 個、知らせ %v; want 5 個となし", target, len(in.Ignored), in.Notices)
		}
	}
}

// TestIgnoreReplacementCase checks that replacements are case-insensitive too (COND:True).
func TestIgnoreReplacementCase(t *testing.T) {
	d, msg := parseDirective("ignore COND:True,ror:<= 理由")
	if msg != "" || len(d.targets) != 2 || d.targets[0] != (target{mutator: "COND", replacement: "true"}) || d.targets[1] != (target{mutator: "ROR", replacement: "<="}) {
		t.Errorf("parseDirective = %+v, %q", d, msg)
	}
}

// ignoreOrigSrc is a source for the form that also selects by the left-hand side, the original
// operator (AOR:-→+, AOR:%->*), and for mix-ups with the form that selects by replacement alone
// (AOR:- ignored the original + and left the original - to be evaluated).
const ignoreOrigSrc = `package p

func use(...any) {}

func A(a, b, c int) {
	use(a + b - c) //gomutator:ignore AOR:- 置換が - のもの
	use(a + b - c) //gomutator:ignore AOR:-→+ 元が - のもの
	use(a/b + a%c) //gomutator:ignore AOR:%->* 剰余だけ
	use(a - b)     //gomutator:ignore AOR:+->- 元の + はない
	use(a < b)     //gomutator:ignore ROR:<→<= 境界
	use(a - b)     //gomutator:ignore AOR:+→* 組の誤り
	use(a < b)     //gomutator:ignore ROR:<→< 組の誤り
	use(a - b)     //gomutator:ignore COND:条件→true 選べない
}
`

// TestIgnoreOriginal checks that "name:original→replacement" can select the original operator too,
// and that a directive that selects by replacement alone produces a notice when it leaves, in the
// same scope, a mutant whose original operator is that replacement.
func TestIgnoreOriginal(t *testing.T) {
	in, err := New([]*Package{checkPkg(t, t.TempDir(), ignoreOrigSrc)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := ignoredOf(in)
	want := map[string]string{
		"6:AOR:+→-":   "置換が - のもの",
		"7:AOR:-→+":   "元が - のもの",
		"8:AOR:%→*":   "剰余だけ",
		"10:ROR:<→<=": "境界",
	}
	if !maps.Equal(got, want) {
		t.Errorf("止めたもの = %v, want %v", got, want)
	}
	var notes []string
	for _, n := range in.Notices {
		notes = append(notes, fmt.Sprintf("%d: %s", n.Pos.Line, n.Msg))
	}
	wantNotes := []string{
		"6: //gomutator:ignore の AOR:- は、置換が - のもの(+ → -)を止め、元が - のもの(- → +)は止めていません(置換は → の右側です。元が - のものを止めるときは AOR:-→+ と書いてください。置換の意味で正しいなら、AOR:+→- のように元も書くと、この知らせは出ません)",
		"9: //gomutator:ignore が止めるミュータントがありません",
		"11: //gomutator:ignore の AOR の組が正しくありません: +→*",
		"12: //gomutator:ignore の ROR の組が正しくありません: <→<",
		"13: //gomutator:ignore の COND は元を選べません: COND:条件→true",
	}
	for _, w := range wantNotes {
		if !slices.ContainsFunc(notes, func(n string) bool { return strings.HasPrefix(n, w) }) {
			t.Errorf("知らせに %q がありません:\n%s", w, strings.Join(notes, "\n"))
		}
	}
	if len(notes) != len(wantNotes) {
		t.Errorf("知らせが %d 個, want %d:\n%s", len(notes), len(wantNotes), strings.Join(notes, "\n"))
	}
}

// ignoreAmbigSrc is a source for checking that the notice about mix-ups in directives that select
// by replacement alone does not appear for correctly written directives. Function and file scopes
// normally contain original operators unrelated to the directive, so there is no notice if some
// mutant matched by replacement. Mutants ignored by another directive do not count as "not
// ignored". An original has 5 replacements in ROR, so the suggestion for selecting by original is
// ROR:original→* (every replacement of that original).
const ignoreAmbigSrc = `package p

func use(...any) {}

//gomutator:ignore ROR:<= 境界を <= にする変異は等価
func A(a, b int) bool {
	if a < b {
		return true
	}
	return a <= b
}

//gomutator:ignore ROR:<= 置換が <= のものがない
func B(a, b int) bool {
	return a <= b
}

func C(a, b, c int) {
	use(a < b || a <= c) //gomutator:ignore ROR:<= 境界
	//gomutator:ignore ROR 全部
	use(a < b || a <= c) //gomutator:ignore ROR:<= ほかの注釈が元の <= を止める
	use(a == b)          //gomutator:ignore ROR:== 等価
	use(a == b)          //gomutator:ignore ROR:==→* 元が == のものすべて
	use(a < b || a <= c) //gomutator:ignore ROR:<→<= 元も書いた
	use(a - b)           //gomutator:ignore AOR:-→* AOR の * は掛け算
}
`

func TestIgnoreAmbiguousScope(t *testing.T) {
	in, err := New([]*Package{checkPkg(t, t.TempDir(), ignoreAmbigSrc)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	perLine := map[int]int{}
	for k := range ignoredOf(in) {
		var line int
		fmt.Sscanf(k, "%d:", &line)
		perLine[line]++
	}
	got := ignoredOf(in)
	for _, k := range []string{"7:ROR:<→<=", "19:ROR:<→<=", "24:ROR:<→<="} {
		if _, ok := got[k]; !ok {
			t.Errorf("%s を止めていません", k)
		}
	}
	if want := map[int]int{7: 1, 19: 1, 21: 10, 23: 5, 24: 1}; !maps.Equal(perLine, want) {
		t.Errorf("行ごとに止めた数 = %v, want %v", perLine, want)
	}
	var notes []string
	for _, n := range in.Notices {
		notes = append(notes, fmt.Sprintf("%d: %s", n.Pos.Line, n.Msg))
	}
	wantNotes := []string{
		"13: //gomutator:ignore の ROR:<= は、置換が <= のものはなく、元が <= のもの(<= → ",
		"19: //gomutator:ignore の ROR:<= は、置換が <= のもの(< → <=)を止め、元が <= のもの(<= → ",
		"22: //gomutator:ignore の ROR:== は、置換が == のものはなく、元が == のもの(== → ",
		"25: //gomutator:ignore の AOR の組が正しくありません: -→*",
	}
	for _, w := range wantNotes {
		if !slices.ContainsFunc(notes, func(n string) bool { return strings.HasPrefix(n, w) }) {
			t.Errorf("知らせに %q がありません:\n%s", w, strings.Join(notes, "\n"))
		}
	}
	if len(notes) != len(wantNotes) {
		t.Errorf("知らせが %d 個, want %d:\n%s", len(notes), len(wantNotes), strings.Join(notes, "\n"))
	}
	// For ROR the suggestion covers every replacement of the original (ROR:original→*). If some
	// mutant matched by replacement, the notice adds that writing the original too silences it.
	for _, n := range notes {
		switch {
		case strings.HasPrefix(n, "13:") && !strings.Contains(n, "元が <= のものを止めるときは ROR:<=→* と書いてください)"),
			strings.HasPrefix(n, "22:") && !strings.Contains(n, "元が == のものを止めるときは ROR:==→* と書いてください)"),
			strings.HasPrefix(n, "19:") && !strings.Contains(n, "元が <= のものを止めるときは ROR:<=→* と書いてください。置換の意味で正しいなら、ROR:<→<= のように元も書くと、この知らせは出ません)"):
			t.Errorf("勧めが違います: %s", n)
		}
	}
}

// ignoreTrailSrc has trailing directives on the first or the last line of multi-line statements. A
// trailing directive applies only to the mutants on its line and to the STMT mutant that deletes a
// statement starting or ending on that line. It does not ignore operators on the other lines of the
// statement (it never silently ignores mutants on a line other than its own). A directive on its
// own line above a label applies to the statement after the label.
const ignoreTrailSrc = `package p

func check(...bool) bool { return true }
func use(...any)         {}

func T(a, b, c, d int) bool {
	_ = check(a > b, //gomutator:ignore ROR a>b だけ
		c < d)
	_ = check(a > b,
		c < d) //gomutator:ignore ROR:<= c<d の境界だけ
	use(a,
		b) //gomutator:ignore STMT 呼び出しを消しても見分けられない
	//gomutator:ignore ROR ループの境界
outer:
	for i := 0; i < a; i++ {
		break outer
	}
	return true
}
`

func TestIgnoreTrailingLine(t *testing.T) {
	in, err := New([]*Package{checkPkg(t, t.TempDir(), ignoreTrailSrc)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := ignoredOf(in)
	perLine := map[int]int{}
	for k := range got {
		var line int
		fmt.Sscanf(k, "%d:", &line)
		perLine[line]++
	}
	if want := map[int]int{7: 5, 10: 1, 11: 1, 15: 5}; !maps.Equal(perLine, want) {
		t.Errorf("行ごとに止めた数 = %v, want %v\n%v", perLine, want, got)
	}
	if _, ok := got["10:ROR:<→<="]; !ok {
		t.Errorf("10 行の < → <= を止めていません: %v", got)
	}
	if len(in.Notices) != 0 {
		t.Errorf("知らせ = %v", in.Notices)
	}
}

// TestIgnoreAmbiguousFile checks the mix-up notice at file scope. There is no notice if some mutant
// matches by replacement (p != nil → ==). If mutants match only by original, there is one, and it
// suggests ROR:original→*. ROR:==->* is accepted too.
func TestIgnoreAmbiguousFile(t *testing.T) {
	p := checkFiles(t, t.TempDir(), map[string]string{
		"hit.go":  "//gomutator:file-ignore ROR:== nil の見比べは見ない\npackage p\n\nfunc Hit(p *int, a, b int) bool { return p != nil && a == b }\n",
		"orig.go": "//gomutator:file-ignore ROR:== 置換が == のものがない\npackage p\n\nfunc Orig(a, b int) bool { return a == b }\n",
		"star.go": "//gomutator:file-ignore ROR:==->* 元が == のものすべて\npackage p\n\nfunc Star(a, b int) bool { return a == b }\n",
	})
	in, err := New([]*Package{p}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	perFile := map[string]int{}
	for _, m := range in.Ignored {
		perFile[filepath.Base(m.File)]++
	}
	// hit.go has 1, p != nil → == (the original of the 5 for a == b is ==), and star.go has the 5
	// for a == b.
	if want := map[string]int{"hit.go": 1, "star.go": 5}; !maps.Equal(perFile, want) {
		t.Errorf("ファイルごとに止めた数 = %v, want %v", perFile, want)
	}
	if len(in.Notices) != 1 || filepath.Base(in.Notices[0].Pos.Filename) != "orig.go" ||
		!strings.HasPrefix(in.Notices[0].Msg, "//gomutator:file-ignore の ROR:== は、置換が == のものはなく、元が == のもの(== → ") ||
		!strings.Contains(in.Notices[0].Msg, "元が == のものを止めるときは ROR:==→* と書いてください)") {
		t.Errorf("知らせ = %v, want orig.go の 1 個だけ", in.Notices)
	}
}

// ignoreStmtSrc is a source for the scope of directives on multi-line statements (lines were
// compared, so a directive on the last line of a statement did not match the STMT mutant at its
// start, and ROR mutants on the second line of an if condition were silently left to be evaluated).
const ignoreStmtSrc = `package p

func use(...any) {}

func S(a, b, c, d int, f func(func())) {
	use(a,
		b) //gomutator:ignore STMT 呼び出しを消しても見分けられない
	//gomutator:ignore ROR 境界は見ない
	if a < b &&
		c > d {
		use(a < b)
	} else if a > c {
		use(c > d)
	}
	//gomutator:ignore all 表
	x := []bool{
		a < b,
		c > d,
	}
	f(func() {
		use(a < c)
	}) //gomutator:ignore STMT 登録は見ない
	use(a == d)
	use(x)
	switch {
	//gomutator:ignore ROR 範囲
	case a < b,
		c > d:
		use(b < c)
	}
}
`

// TestIgnoreStatement checks that trailing directives and directives on their own line apply to the
// whole of a statement that starts on that line (for trailing ones, also a statement that ends on
// it). For if, for, switch and case the scope stops before the body (it covers the condition or the
// expressions), and the bodies of function literals are excluded. Directives do not apply to the
// body, else, the inside of function literals or the next statement.
func TestIgnoreStatement(t *testing.T) {
	in, err := New([]*Package{checkPkg(t, t.TempDir(), ignoreStmtSrc)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, m := range in.Ignored {
		got[fmt.Sprintf("%d:%s", m.Pos.Line, m.Mutator)] = true
	}
	want := map[string]bool{"6:STMT": true, "9:ROR": true, "10:ROR": true, "17:ROR": true, "18:ROR": true,
		"20:STMT": true, "27:ROR": true, "28:ROR": true}
	if !maps.Equal(got, want) {
		t.Errorf("止めたもの = %v, want %v", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
	}
	if len(in.Notices) != 0 {
		t.Errorf("知らせ = %v, want なし", in.Notices)
	}
}

// TestIgnoreStatementLineDirective checks that the range of a statement is decided by positions in
// the original file even in a file that remaps lines with //line.
func TestIgnoreStatementLineDirective(t *testing.T) {
	src := "package p\n\n//line gen.tmpl:2\nfunc G(a, b, c, d int) bool {\n\t//gomutator:ignore ROR 生成元で確かめる\n\treturn a < b &&\n\t\tc > d\n}\n"
	in, err := New([]*Package{checkPkg(t, t.TempDir(), src)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Ignored) != 10 || len(in.Notices) != 0 {
		t.Errorf("止めたもの %d 個、知らせ %v; want 10 個(2 行の ROR)となし", len(in.Ignored), in.Notices)
	}
}

// TestIgnoreWideSpace checks that a full-width space is read as a separator too (easy to run into
// when the reason is written in Japanese).
func TestIgnoreWideSpace(t *testing.T) {
	d, msg := parseDirective("ignore AOR\u3000桁あふれは見ない")
	if msg != "" || len(d.targets) != 1 || d.targets[0].mutator != "AOR" || d.reason != "桁あふれは見ない" {
		t.Errorf("parseDirective = %+v, %q", d, msg)
	}
}

// TestIgnoreGroupSpec checks that a directive above a declaration inside var ( ... ) applies to
// that whole declaration (the doc comment of the declaration was not considered, so the directive
// counted as one on its own line and applied only to the first line, and it reported "ignores no
// mutants" without ignoring anything inside the function literal). It does not apply to other
// declarations in the same group.
func TestIgnoreGroupSpec(t *testing.T) {
	src := `package p

var (
	//gomutator:ignore all 表の関数
	f = func(x int) bool {
		return x < 10
	}
	h = func(x int) bool {
		return x > 10
	}
)

//gomutator:ignore all 単独の宣言
var g = func(x int) bool {
	return x < 10
}
`
	in, err := New([]*Package{checkPkg(t, t.TempDir(), src)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ignored, left := map[int]int{}, map[int]int{}
	for _, m := range in.Ignored {
		ignored[m.Pos.Line]++
	}
	for _, m := range in.Mutants {
		left[m.Pos.Line]++
	}
	if ignored[6] == 0 || ignored[15] == 0 || left[6] != 0 || left[15] != 0 || ignored[9] != 0 || left[9] == 0 {
		t.Errorf("行ごとに止めた数 %v、残した数 %v; want 6 行と 15 行はすべて止め、9 行は止めない", ignored, left)
	}
	if len(in.Notices) != 0 {
		t.Errorf("知らせ = %v, want なし", in.Notices)
	}
}
