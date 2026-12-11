package instrument

import (
	"fmt"
	"go/ast"
	"go/token"
	"slices"
	"strings"

	"github.com/ethiner/gomutator/internal/mutators"
)

// 変異を止める注釈です。staticcheck の //lint:ignore と //lint:file-ignore に
// 倣い、空白のない指示の形(//名前:指示)にします。gofmt は崩さず、go/ast は doc の本文から外します。
//
//	//gomutator:ignore <対象,…|all> <理由>       行、または関数(トップレベルの宣言)に効く
//	//gomutator:file-ignore <対象,…|all> <理由>  ファイル全体に効く
//
// 対象は mutator の名前(ROR など)か、置換を 1 つに絞った「名前:置換」(ROR:<=、COND:true など)です。置換を選べるのは、
// 1 か所に複数のミュータントを作る ROR(< <= > >= == !=)と COND(true false)と、1 行に複数の場所があり得る AOR
// (+ - * / += -= *= /=)です。等価な変異はふつう置換の 1 つだけなので、ほかの置換を道連れにしないためです。
//
// ignore の効く範囲は、置き場所で決まります。
//   - 行の末尾(同じ行の前にコードがある): その行。
//   - トップレベルの宣言の doc コメントの中: その宣言の全体(関数なら本体のすべて)。
//   - それ以外の独立した行: そのコメントのまとまり(続けて書いたコメント)の次の行。
//
// 行は、ミュータントを報告する位置(Mutant.Pos。//line を無視した元ファイルの行)で比べます。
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

// target は、注釈の対象の 1 つです。replacement が空なら、その mutator のすべての置換です。
type target struct {
	mutator, replacement string
}

// directive は、ファイルの中の 1 つの注釈です。
type directive struct {
	pos     token.Position
	name    string   // directiveIgnore か directiveFile
	targets []target // nil ならすべて(all)
	reason  string
	// 効く範囲。file なら全体、decl なら [from, to) のオフセット、どちらでもなければ line の行。
	file     bool
	decl     bool
	from, to int
	line     int
	used     bool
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
	if d.targets != nil && !slices.ContainsFunc(d.targets, func(t target) bool {
		return t.mutator == m.Mutator && (t.replacement == "" || t.replacement == m.Replacement)
	}) {
		return false
	}
	switch {
	case d.file:
		return true
	case d.decl:
		return d.from <= m.Pos.Offset && m.Pos.Offset < d.to
	}
	return d.line == m.Pos.Line
}

// parseDirectives は、ファイル f の注釈を読みます。書き方の誤りは知らせにして、その注釈は効かせません。
func parseDirectives(f *ast.File, tf *token.File, src []byte) ([]*directive, []Notice) {
	docOf := map[*ast.CommentGroup]ast.Decl{}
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
		}
	}
	var dirs []*directive
	var notices []Notice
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
			switch {
			case d.name == directiveFile:
				d.file = true
			case trailing(tf, src, c.Slash):
				d.line = pos.Line
			case docOf[g] != nil:
				decl := docOf[g]
				d.decl, d.from, d.to = true, tf.Offset(decl.Pos()), tf.Offset(decl.End())
			default:
				d.line = tf.PositionFor(g.End(), false).Line + 1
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

// parseTarget は、注釈の対象の 1 つ(「名前」か「名前:置換」)を読みます。誤りがあれば、知らせの文の一部を返します。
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
	// 置換も大文字と小文字を区別しない(COND:True)。
	j := slices.IndexFunc(choices, func(c string) bool { return strings.EqualFold(c, repl) })
	if j < 0 {
		return target{}, fmt.Sprintf(" %s の置換が正しくありません: %s(%s から選んでください)", t.mutator, repl, strings.Join(choices, " "))
	}
	t.replacement = choices[j]
	return t, ""
}

// cutSpace は、s を最初の空白(スペースかタブ)の前と後ろに分けます。後ろは前後の空白を除きます。
func cutSpace(s string) (head, tail string) {
	if i := strings.IndexAny(s, " \t"); i >= 0 {
		return s[:i], strings.TrimSpace(s[i+1:])
	}
	return s, ""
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
	if checkUnused {
		for _, d := range dirs {
			if !d.used {
				notices = append(notices, Notice{Pos: d.pos, Msg: fmt.Sprintf("%s%s が止めるミュータントがありません(置き場所か mutator の名前を確かめてください。いらなくなった注釈なら消してください)",
					directivePrefix, d.name)})
			}
		}
	}
	return kept, ignored, notices
}
