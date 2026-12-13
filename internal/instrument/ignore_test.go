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

// ignoreSrc は、注釈の効く範囲(行の末尾、次の行、関数の doc、ファイル)と、書き方の誤りを並べたソースです。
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

// ignoreFileSrc は、file-ignore の注釈がファイル全体に効くことを見るソースです(ROR だけを止める)。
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
	// Guard は関数全体(COND 2、ROR 5、ZERO 2)。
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
	// 止めたものは埋め込まない。止めていないものは残る(x++ の STMT、return x * b の AOR と ZERO、After)。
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

	// 書き方の誤りと、何も止めない注釈は知らせる(止めない)。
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

// TestIgnoreDirectivesSubset は、--mutators で絞ったときは、何も止めない注釈を知らせないことを確かめます
// (止める種類のミュータントを作っていないだけかもしれないため)。書き方の誤りは知らせます。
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

// TestIgnoreDirectiveGofmt は、注釈が gofmt で崩れず、doc コメントの本文に入らないことを確かめます(指示の形
// //名前:… は、go/ast の doc の本文から外れる)。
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

// docText は、宣言 d の doc コメントの本文(go/ast の CommentGroup.Text)です。
func docText(d ast.Decl) string {
	switch d := d.(type) {
	case *ast.FuncDecl:
		return d.Doc.Text()
	case *ast.GenDecl:
		return d.Doc.Text()
	}
	return ""
}

// ignoreReplSrc は、注釈の対象を置換の 1 つに絞る形(ROR:<= など)のソースです。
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

// TestIgnoreReplacement は、置換に絞った注釈が、その置換のミュータントだけを止め、同じ場所のほかの置換は判定に
// 残す(場所は埋め込む)ことを確かめます。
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
	// 4 行の ROR の場所は埋め込み、止めた <= も Site.Mutants に残す(ID の範囲のため)。判定するのはほかの 4 個。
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

// TestIgnoreLineDirective は、//line で行を付け替えたファイルでも、注釈の範囲を元のファイルの行で決めることを
// 確かめます(付け替えたあとの行で決めると、行の末尾の注釈と取り違えたり、範囲外の行で panic したりした)。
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

// TestIgnoreReplacementCase は、置換の大文字と小文字も区別しないことを確かめます(COND:True)。
func TestIgnoreReplacementCase(t *testing.T) {
	d, msg := parseDirective("ignore COND:True,ror:<= 理由")
	if msg != "" || len(d.targets) != 2 || d.targets[0] != (target{mutator: "COND", replacement: "true"}) || d.targets[1] != (target{mutator: "ROR", replacement: "<="}) {
		t.Errorf("parseDirective = %+v, %q", d, msg)
	}
}

// ignoreOrigSrc は、置換の左側(元の演算子)も書いて選ぶ形(AOR:-→+、AOR:%->*)と、置換だけで選ぶ形の取り違えを
// 見るソースです(AOR:- は元の + を止め、元の - は判定に残していた)。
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

// TestIgnoreOriginal は、「名前:元→置換」で元の演算子も選べることと、置換だけで選んだ注釈が、同じ範囲の元の演算子が
// その置換と同じミュータントを止めずに残すときに知らせることを確かめます。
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

// ignoreAmbigSrc は、置換だけで選んだ注釈の取り違えの知らせが、正しく書いた注釈に出ない
// ことを見るソースです。関数と file の範囲には注釈と関係のない元の演算子がふつうに
// あるので、置換で当たったものがあれば知らせない。ほかの注釈が止めているミュータントは「止めていない」に数えない。
// ROR は元 1 つに置換が 5 つあるので、元で選ぶ勧めは ROR:元→*(その元のすべての置換)にする。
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
	// 勧めは、ROR では元のすべての置換(ROR:元→*)。置換で当たったものがあれば、元も書けば消えることを添える。
	for _, n := range notes {
		switch {
		case strings.HasPrefix(n, "13:") && !strings.Contains(n, "元が <= のものを止めるときは ROR:<=→* と書いてください)"),
			strings.HasPrefix(n, "22:") && !strings.Contains(n, "元が == のものを止めるときは ROR:==→* と書いてください)"),
			strings.HasPrefix(n, "19:") && !strings.Contains(n, "元が <= のものを止めるときは ROR:<=→* と書いてください。置換の意味で正しいなら、ROR:<→<= のように元も書くと、この知らせは出ません)"):
			t.Errorf("勧めが違います: %s", n)
		}
	}
}

// ignoreTrailSrc は、行の末尾の注釈を、複数行の文の最初か最後の行に書いた形です。
// 行の末尾の注釈は、その行のミュータントと、その行で始まるか終わる文そのものを消す STMT にだけ効き、文のほかの行の
// 演算子は止めない(書いた行と違う行のものを黙って止めない)。独立した行の注釈がラベルの上にあるときは、ラベルの
// 次の文に効く。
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

// TestIgnoreAmbiguousFile は、file の範囲の取り違えの知らせを確かめます。置換で当たる
// ものがあれば(p != nil → ==)出さず、元で当たるものだけなら出して ROR:元→* を勧めます。ROR:==->* も読みます。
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
	// hit.go は p != nil → == の 1 個(a == b の 5 個は元が ==)、star.go は a == b の 5 個。
	if want := map[string]int{"hit.go": 1, "star.go": 5}; !maps.Equal(perFile, want) {
		t.Errorf("ファイルごとに止めた数 = %v, want %v", perFile, want)
	}
	if len(in.Notices) != 1 || filepath.Base(in.Notices[0].Pos.Filename) != "orig.go" ||
		!strings.HasPrefix(in.Notices[0].Msg, "//gomutator:file-ignore の ROR:== は、置換が == のものはなく、元が == のもの(== → ") ||
		!strings.Contains(in.Notices[0].Msg, "元が == のものを止めるときは ROR:==→* と書いてください)") {
		t.Errorf("知らせ = %v, want orig.go の 1 個だけ", in.Notices)
	}
}

// ignoreStmtSrc は、複数行の文に書いた注釈の範囲を見るソースです(行で比べていたので、文の
// 終わりの行の注釈が文の先頭の STMT に当たらず、if の条件の 2 行目の ROR は黙って判定に残っていた)。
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

// TestIgnoreStatement は、行の末尾と独立した行の注釈が、その行で始まる文(行の末尾なら、その行で終わる文も)の
// 全体に効くことを確かめます。if、for、switch、case は本体の前(条件や式)まで、関数リテラルの本体は除きます。
// 本体、else、関数リテラルの中、次の文には効きません。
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

// TestIgnoreStatementLineDirective は、//line で行を付け替えたファイルでも、文の範囲を元のファイルの位置で決める
// ことを確かめます。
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

// TestIgnoreWideSpace は、全角の空白も区切りとして読むことを確かめます(日本語で理由を書くと
// 踏みやすい)。
func TestIgnoreWideSpace(t *testing.T) {
	d, msg := parseDirective("ignore AOR\u3000桁あふれは見ない")
	if msg != "" || len(d.targets) != 1 || d.targets[0].mutator != "AOR" || d.reason != "桁あふれは見ない" {
		t.Errorf("parseDirective = %+v, %q", d, msg)
	}
}

// TestIgnoreGroupSpec は、var ( ... ) の中の宣言の上に書いた注釈が、その宣言全体に効くことを確かめます
// (宣言の doc を見ていなかったので、独立した行の注釈として 1 行目にしか効かず、関数リテラルの
// 中を止めずに「止めるミュータントがありません」と知らせていた)。同じ組のほかの宣言には効きません。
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
