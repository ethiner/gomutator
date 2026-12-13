package instrument

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ethiner/gomutator/internal/mutators"
)

// 変異を止める注釈です。staticcheck の //lint:ignore と //lint:file-ignore に
// 倣い、空白のない指示の形(//名前:指示)にします。gofmt は崩さず、go/ast は doc の本文から外します。
//
//	//gomutator:ignore <対象,…|all> <理由>       行、または関数(トップレベルの宣言)に効く
//	//gomutator:file-ignore <対象,…|all> <理由>  ファイル全体に効く
//
// 対象は mutator の名前(ROR など)か、置換を 1 つに絞った「名前:置換」(ROR:<=、COND:true など)か、元と置換を
// 絞った「名前:元→置換」(AOR:-→+。→ の代わりに -> も書ける)か、元のすべての置換を選ぶ「名前:元→*」(ROR:==→*。
// AOR の * は掛け算の置換なので ROR だけ)です。置換は、結果の行の「→」の右側です(AOR:- は
// + → - を止め、- → + は止めない)。置換を選べるのは、1 か所に複数のミュータントを作る ROR(< <= > >= == !=)と
// COND(true false)と、1 行に複数の場所があり得る AOR(+ - * / += -= *= /=)です。等価な変異はふつう置換の 1 つ
// だけなので、ほかの置換を道連れにしないためです。元を選べるのは ROR と AOR です(AOR の / と % はどちらも * に
// なるので、% だけを選ぶには AOR:%→* と書く)。
//
// ignore の効く範囲は、置き場所で決まります。
//   - 行の末尾(同じ行の前にコードがある): その行と、その行で始まるか終わる文を消す STMT(文のほかの行の演算子は
//     止めない)。
//   - トップレベルの宣言の doc コメントの中: その宣言の全体(関数なら本体のすべて)。
//   - それ以外の独立した行: そのコメントのまとまり(続けて書いたコメント)の次の行と、その行で始まる文(ラベルだけの
//     行なら、ラベルの次の文)。
//
// 独立した行の注釈の文は、複数の行にわたるものも全体です。ただし if、for、switch、select、case は本体の前
// (条件や式の終わりの { か :)まで、関数リテラルの本体は除きます(本体の文には、それぞれ注釈を書く)。
// 行と文の範囲は、//line を無視した元ファイルの位置(Mutant.Pos)で比べます。
const (
	directivePrefix = "//gomutator:"
	directiveIgnore = "ignore"
	directiveFile   = "file-ignore"
	allMutators     = "all"
)

// replacements は、注釈の「名前:置換」で選べる置換です。
var replacements = map[string][]string{
	mutators.RORName:  {"<", "<=", ">", ">=", "==", "!="},
	mutators.AORName:  {"+", "-", "*", "/", "+=", "-=", "*=", "/="},
	mutators.CondName: {"true", "false"},
}

// IgnoredMutant は、ソースの注釈で止めたミュータントか、--skip-calls(Options.SkipCall)で外した呼び出しの文の
// STMT です。判定しません(場所のミュータントがすべて止まったら、埋め込みもしません)。
type IgnoredMutant struct {
	Mutant
	Reason string // 注釈に書いた理由(--skip-calls で外したものは空)
	Call   string // --skip-calls で外した呼び出しの文の呼び出し先(mutators.CallName。注釈で止めたものは空)
}

// Notice は、注釈の書き方の誤りなど、止めずに利用者に知らせることです。
type Notice struct {
	Pos token.Position // 注釈の位置(元ファイルの絶対パス)
	Msg string
}

// pairs は、注釈の「名前:元→置換」で選べる組です(mutators が作る組)。
var pairs = func() map[string][][2]string {
	out := map[string][][2]string{}
	for _, o := range mutators.Comparisons {
		for _, r := range mutators.Comparisons {
			if o != r {
				out[mutators.RORName] = append(out[mutators.RORName], [2]string{o.String(), r.String()})
			}
		}
	}
	for _, o := range mutators.Arith {
		r, _ := mutators.AORReplacement(o)
		out[mutators.AORName] = append(out[mutators.AORName], [2]string{o.String(), r.String()})
	}
	for _, o := range mutators.Arith {
		r, _ := mutators.AORReplacement(o)
		out[mutators.AORName] = append(out[mutators.AORName], [2]string{o.String() + "=", r.String() + "="})
	}
	return out
}()

// target は、注釈の対象の 1 つです。replacement が空なら、その mutator のすべての置換です(original があれば、その元の
// すべての置換。ROR:==→*)。original が空なら、元の演算子を選びません。
type target struct {
	mutator, original, replacement string
}

func (t target) String() string {
	switch {
	case t.original != "":
		return fmt.Sprintf("%s:%s→%s", t.mutator, t.original, cmp.Or(t.replacement, "*"))
	case t.replacement != "":
		return t.mutator + ":" + t.replacement
	}
	return t.mutator
}

// matches は、t がミュータント m の mutator と置換(と元)に合うかを返します。
func (t target) matches(m Mutant) bool {
	return t.mutator == m.Mutator && (t.replacement == "" || t.replacement == m.Replacement) &&
		(t.original == "" || t.original == m.Original)
}

// directive は、ファイルの中の 1 つの注釈です。
type directive struct {
	pos     token.Position
	name    string   // directiveIgnore か directiveFile
	targets []target // nil ならすべて(all)
	reason  string
	// 効く範囲。file なら全体、decl なら [from, to) のオフセット、どちらでもなければ line の行と、heads の文。
	// trailing(行の末尾の注釈)なら、heads の文は、文そのものを消す STMT にだけ効く。
	trailing bool
	file     bool
	decl     bool
	from, to int
	line     int
	heads    []head
	used     bool
}

// head は、行の注釈を広げる文の範囲です。from と to は元ファイルのオフセット([from, to))で、if などは本体の前
// まで、holes はその中の関数リテラルの本体([from, to))です。first と last は、//line を無視した行です。
type head struct {
	from, to    int
	first, last int
	holes       [][2]int
}

// contains は、オフセット off が、h の範囲の、関数リテラルの本体の外にあるかを返します。
func (h head) contains(off int) bool {
	if off < h.from || off >= h.to {
		return false
	}
	for _, r := range h.holes {
		if r[0] <= off && off < r[1] {
			return false
		}
	}
	return true
}

// scope は、注釈の範囲の広さです(狭いほど小さい)。同じミュータントに複数の注釈が当たったら、狭いものの理由を使います。
func (d *directive) scope() int {
	switch {
	case d.file:
		return 2
	case d.decl:
		return 1
	}
	return 0
}

// covers は、注釈 d がミュータント m に効くかを返します。
func (d *directive) covers(m Mutant) bool {
	if d.targets != nil && !slices.ContainsFunc(d.targets, func(t target) bool { return t.matches(m) }) {
		return false
	}
	return d.inScope(m)
}

// inScope は、ミュータント m が注釈 d の範囲(対象の mutator によらない)にあるかを返します。
func (d *directive) inScope(m Mutant) bool {
	switch {
	case d.file:
		return true
	case d.decl:
		return d.from <= m.Pos.Offset && m.Pos.Offset < d.to
	}
	return d.line == m.Pos.Line || slices.ContainsFunc(d.heads, func(h head) bool {
		if d.trailing {
			// 行の末尾の注釈は、ほかの行の演算子を止めない。文の STMT は文の始まりにある。
			return m.Mutator == mutators.StmtName && m.Pos.Offset == h.from
		}
		return h.contains(m.Pos.Offset)
	})
}

// parseDirectives は、ファイル f の注釈を読みます。書き方の誤りは知らせにして、その注釈は効かせません。
func parseDirectives(f *ast.File, tf *token.File, src []byte) ([]*directive, []Notice) {
	// docOf は、doc コメントから宣言への表です。var ( ... ) の中の宣言の doc も入れ、その宣言全体に効かせる
	// (入れないと、独立した行の注釈として 1 行目にしか効かなかった)。
	docOf := map[*ast.CommentGroup]ast.Node{}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Doc != nil {
				docOf[d.Doc] = d
			}
		case *ast.GenDecl:
			if d.Doc != nil {
				docOf[d.Doc] = d
			}
			for _, s := range d.Specs {
				if s, ok := s.(*ast.ValueSpec); ok && s.Doc != nil {
					docOf[s.Doc] = s
				}
			}
		}
	}
	var dirs []*directive
	var notices []Notice
	var heads []stmtHead // 行の注釈があるときだけ作る
	for _, g := range f.Comments {
		for _, c := range g.List {
			rest, ok := strings.CutPrefix(c.Text, directivePrefix)
			if !ok {
				continue
			}
			pos := tf.PositionFor(c.Slash, false)
			d, msg := parseDirective(rest)
			if msg != "" {
				notices = append(notices, Notice{Pos: pos, Msg: msg})
				continue
			}
			d.pos = pos
			isTrailing := trailing(tf, src, c.Slash)
			switch {
			case d.name == directiveFile:
				d.file = true
			case !isTrailing && docOf[g] != nil:
				decl := docOf[g]
				d.decl, d.from, d.to = true, tf.Offset(decl.Pos()), tf.Offset(decl.End())
			default:
				// 行の末尾ならその行で始まるか終わる文、独立した行なら次の行で始まる文にも効かせる。
				d.line = tf.PositionFor(g.End(), false).Line + 1
				if isTrailing {
					d.line, d.trailing = pos.Line, true
				}
				if heads == nil {
					heads = stmtHeads(f, tf)
				}
				for _, h := range heads {
					if h.first == d.line || (isTrailing && h.last == d.line) {
						d.heads = append(d.heads, h.head(tf))
					}
				}
			}
			dirs = append(dirs, d)
		}
	}
	return dirs, notices
}

// parseDirective は、//gomutator: のあと(rest)を読みます。誤りがあれば、知らせの文を返します。
func parseDirective(rest string) (*directive, string) {
	name, args := cutSpace(rest)
	if name != directiveIgnore && name != directiveFile {
		return nil, fmt.Sprintf("知らない注釈です: %s%s(%s%s と %s%s だけです)", directivePrefix, name,
			directivePrefix, directiveIgnore, directivePrefix, directiveFile)
	}
	form := fmt.Sprintf("%s%s <mutator,…|%s> <理由> の形で書いてください", directivePrefix, name, allMutators)
	list, reason := cutSpace(args)
	if list == "" {
		return nil, fmt.Sprintf("%s%s に mutator の名前と理由がありません。%s", directivePrefix, name, form)
	}
	d := &directive{name: name, reason: reason}
	if !strings.EqualFold(list, allMutators) {
		for _, item := range strings.Split(list, ",") {
			t, msg := parseTarget(item)
			if msg != "" {
				return nil, fmt.Sprintf("%s%s の%s。%s", directivePrefix, name, msg, form)
			}
			d.targets = append(d.targets, t)
		}
	}
	if reason == "" {
		return nil, fmt.Sprintf("%s%s に理由がありません。%s(止めた理由はレポートに出ます)", directivePrefix, name, form)
	}
	return d, ""
}

// parseTarget は、注釈の対象の 1 つ(「名前」か「名前:置換」か「名前:元→置換」)を読みます。誤りがあれば、知らせの文の
// 一部を返します。
func parseTarget(item string) (target, string) {
	name, repl, hasRepl := strings.Cut(item, ":")
	i := slices.IndexFunc(mutators.All, func(m string) bool { return strings.EqualFold(m, name) })
	if i < 0 {
		return target{}, fmt.Sprintf(" mutator の名前が正しくありません: %s(%s か %s から選んでください)",
			name, strings.Join(mutators.All, ", "), allMutators)
	}
	t := target{mutator: mutators.All[i]}
	if !hasRepl {
		return t, ""
	}
	choices := replacements[t.mutator]
	if len(choices) == 0 {
		return target{}, fmt.Sprintf(" %s は置換が 1 つだけなので、置換を選べません: %s", t.mutator, item)
	}
	orig, r, hasOrig := strings.Cut(repl, "→")
	if !hasOrig {
		orig, r, hasOrig = strings.Cut(repl, "->")
	}
	if hasOrig {
		ps := pairs[t.mutator]
		if len(ps) == 0 {
			return target{}, fmt.Sprintf(" %s は元を選べません: %s(置換だけを書いてください)", t.mutator, item)
		}
		// 元→*: その元のすべての置換(ROR は元 1 つに置換が 5 つある)。* が置換の演算子でもある AOR では読まない。
		if r == "*" && !slices.Contains(choices, "*") && slices.ContainsFunc(ps, func(p [2]string) bool { return p[0] == orig }) {
			t.original = orig
			return t, ""
		}
		if !slices.Contains(ps, [2]string{orig, r}) {
			var list []string
			for _, p := range ps {
				list = append(list, p[0]+"→"+p[1])
			}
			hint := strings.Join(list, " ") + " から選んでください"
			if t.mutator == mutators.RORName {
				hint = "元と置換は " + strings.Join(choices, " ") + " の違うもの"
			}
			return target{}, fmt.Sprintf(" %s の組が正しくありません: %s→%s(%s)", t.mutator, orig, r, hint)
		}
		t.original, t.replacement = orig, r
		return t, ""
	}
	// 置換も大文字と小文字を区別しない(COND:True)。
	j := slices.IndexFunc(choices, func(c string) bool { return strings.EqualFold(c, repl) })
	if j < 0 {
		msg := fmt.Sprintf(" %s の置換が正しくありません: %s(%s から選んでください", t.mutator, repl, strings.Join(choices, " "))
		if len(pairs[t.mutator]) > 0 {
			msg += "。置換は → の右側です。元の演算子で選ぶときは " + t.mutator + ":元→置換 と書きます"
		}
		return target{}, msg + ")"
	}
	t.replacement = choices[j]
	return t, ""
}

// ambiguousTargets は、置換だけで選んだ ROR と AOR の対象(AOR:-)のうち、範囲に、元がその置換と同じミュータント
// (- → +)を止めずに残すものを知らせます(置換は結果の → の右側なので、AOR:- は + → - を
// 止め、- → + は止めない。元の - を止めるつもりで書きやすい)。知らせた注釈を返します(止めるミュータントがない
// という知らせを重ねないため)。
//
// 正しく書いた注釈に毎回出ないように、次のものは知らせません。
//   - 関数と file の範囲で、置換で当たったものがあるもの(広い範囲には、注釈と関係のない元の演算子がふつうにある)。
//   - 残ったミュータントが、ほかの注釈で止まっているもの(「止めていない」が事実と違う)。
//
// 元で選ぶ勧めは、元 1 つに置換が 1 つの AOR では AOR:-→+、置換が 5 つの ROR では ROR:==→*(その元のすべて)です。
// 置換で当たったものがあれば、置換の意味で正しいときに知らせを消す書き方(元も書く)を添えます。
func ambiguousTargets(sites []*Site, dirs []*directive, notices *[]Notice) map[*directive]bool {
	hinted := map[*directive]bool{}
	covered := func(m Mutant) bool {
		return slices.ContainsFunc(dirs, func(o *directive) bool { return o.covers(m) })
	}
	for _, d := range dirs {
		for _, t := range d.targets {
			if t.original != "" || t.replacement == "" || len(pairs[t.mutator]) == 0 {
				continue
			}
			var hit, miss *Mutant
			for _, s := range sites {
				for i := range s.Mutants {
					m := &s.Mutants[i]
					if m.Mutator != t.mutator || !d.inScope(*m) {
						continue
					}
					if hit == nil && m.Replacement == t.replacement {
						hit = m
					}
					if miss == nil && m.Original == t.replacement && !covered(*m) {
						miss = m
					}
				}
			}
			if miss == nil || (d.file || d.decl) && hit != nil {
				continue
			}
			hinted[d] = true
			done := fmt.Sprintf("置換が %s のものはなく", t.replacement)
			if hit != nil {
				done = fmt.Sprintf("置換が %s のもの(%s → %s)を止め", t.replacement, hit.Original, hit.Replacement)
			}
			fix := target{mutator: t.mutator, original: miss.Original, replacement: miss.Replacement}
			if n := len(slices.DeleteFunc(slices.Clone(pairs[t.mutator]), func(p [2]string) bool { return p[0] != miss.Original })); n > 1 {
				fix.replacement = ""
			}
			hint := fmt.Sprintf("置換は → の右側です。元が %s のものを止めるときは %s と書いてください", t.replacement, fix)
			if hit != nil {
				hint += fmt.Sprintf("。置換の意味で正しいなら、%s のように元も書くと、この知らせは出ません",
					target{mutator: t.mutator, original: hit.Original, replacement: hit.Replacement})
			}
			*notices = append(*notices, Notice{Pos: d.pos, Msg: fmt.Sprintf("%s%s の %s は、%s、元が %s のもの(%s → %s)は止めていません(%s)",
				directivePrefix, d.name, t, done, t.replacement, miss.Original, miss.Replacement, hint)})
		}
	}
	return hinted
}

// cutSpace は、s を最初の空白(全角の空白などを含む)の前と後ろに分けます。後ろは前後の空白を除きます。
func cutSpace(s string) (head, tail string) {
	if i := strings.IndexFunc(s, unicode.IsSpace); i >= 0 {
		_, size := utf8.DecodeRuneInString(s[i:])
		return s[:i], strings.TrimSpace(s[i+size:])
	}
	return s, ""
}

// stmtHead は、文(と、トップレベルの宣言と値の宣言)の、注釈を広げる範囲です。if、for、switch、select は本体の
// { まで、case は : までです。
type stmtHead struct {
	node        ast.Node
	end         token.Pos // 範囲の終わり(含まない)
	first, last int       // //line を無視した行
}

// stmtHeads は、ファイル f の文の範囲を集めます。ラベルの付いた文は、ラベルの行で始まる文としても入れます(ラベル
// だけの行の上に書いた独立した行の注釈を、ラベルの次の文に効かせるため)。
func stmtHeads(f *ast.File, tf *token.File) []stmtHead {
	var out []stmtHead
	line := func(p token.Pos) int { return tf.PositionFor(p, false).Line }
	ast.Inspect(f, func(n ast.Node) bool {
		if l, ok := n.(*ast.LabeledStmt); ok {
			if end, ok := headEnd(l.Stmt); ok {
				out = append(out, stmtHead{node: l.Stmt, end: end, first: line(l.Pos()), last: line(end - 1)})
			}
			return true
		}
		if end, ok := headEnd(n); ok {
			out = append(out, stmtHead{node: n, end: end, first: line(n.Pos()), last: line(end - 1)})
		}
		return true
	})
	return out
}

// headEnd は、文 n の注釈を広げる範囲の終わり(含まない)を返します。if、for、switch、select は本体の { まで、case は
// : までです。範囲にしないもの(ブロック、ラベル、空の文、文でないもの)は false です。
func headEnd(n ast.Node) (token.Pos, bool) {
	switch s := n.(type) {
	case *ast.BlockStmt, *ast.LabeledStmt, *ast.EmptyStmt:
		return 0, false
	case *ast.IfStmt:
		return s.Body.Lbrace + 1, true
	case *ast.ForStmt:
		return s.Body.Lbrace + 1, true
	case *ast.RangeStmt:
		return s.Body.Lbrace + 1, true
	case *ast.SwitchStmt:
		return s.Body.Lbrace + 1, true
	case *ast.TypeSwitchStmt:
		return s.Body.Lbrace + 1, true
	case *ast.SelectStmt:
		return s.Body.Lbrace + 1, true
	case *ast.CaseClause:
		return s.Colon + 1, true
	case *ast.CommClause:
		return s.Colon + 1, true
	case ast.Stmt, *ast.GenDecl, *ast.ValueSpec:
		return n.End(), true
	}
	return 0, false
}

// head は、文の範囲 s を、オフセットの範囲と、除く関数リテラルの本体にします。
func (s stmtHead) head(tf *token.File) head {
	h := head{from: tf.Offset(s.node.Pos()), to: tf.Offset(s.end), first: s.first, last: s.last}
	ast.Inspect(s.node, func(n ast.Node) bool {
		if fl, ok := n.(*ast.FuncLit); ok {
			if fl.Body.Lbrace < s.end {
				h.holes = append(h.holes, [2]int{tf.Offset(fl.Body.Lbrace) + 1, tf.Offset(fl.Body.Rbrace)})
			}
			return false
		}
		return true
	})
	return h
}

// trailing は、pos のコメントが行の末尾にあるか(同じ行の前にコードがあるか)を返します。行は元のファイルの行です
// (tf.Line は //line で付け替えたあとの行を返すので使わない)。
func trailing(tf *token.File, src []byte, pos token.Pos) bool {
	off := tf.Offset(pos)
	start := tf.Offset(tf.LineStart(tf.PositionFor(pos, false).Line))
	return strings.TrimLeft(string(src[start:off]), " \t") != ""
}

// ignoreSites は、ファイルの変異の場所 sites のミュータントのうち、注釈 dirs が効くものを、止めた理由と一緒に返します。
// kept は、止めていないミュータントが 1 つでも残る場所です(その場所は埋め込む。止めたミュータントは、ID を有効にしない
// だけ)。どのミュータントにも効かない注釈は、checkUnused なら知らせにします(--mutators で絞ったときは、止める種類の
// ミュータントを作っていないだけかもしれないので知らせない)。
func ignoreSites(sites []*Site, dirs []*directive, checkUnused bool) (kept []*Site, ignored []IgnoredMutant, notices []Notice) {
	if len(dirs) == 0 {
		return sites, nil, nil
	}
	for _, s := range sites {
		n := 0
		for _, m := range s.Mutants {
			var best *directive
			for _, d := range dirs {
				if d.covers(m) {
					d.used = true
					if best == nil || d.scope() < best.scope() {
						best = d
					}
				}
			}
			if best != nil {
				ignored = append(ignored, IgnoredMutant{Mutant: m, Reason: best.reason})
				n++
			}
		}
		if n < len(s.Mutants) {
			kept = append(kept, s)
		}
	}
	hinted := ambiguousTargets(sites, dirs, &notices)
	if checkUnused {
		for _, d := range dirs {
			if !d.used && !hinted[d] {
				notices = append(notices, Notice{Pos: d.pos, Msg: fmt.Sprintf("%s%s が止めるミュータントがありません(置き場所か mutator の名前を確かめてください。いらなくなった注釈なら消してください)",
					directivePrefix, d.name)})
			}
		}
	}
	return kept, ignored, notices
}
