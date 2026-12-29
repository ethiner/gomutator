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

// This file handles the directives that ignore mutants. Like //lint:ignore and //lint:file-ignore
// of staticcheck, they have the form of a directive without a space (//name:directive). gofmt
// leaves them alone, and go/ast removes them from the text of doc comments.
//
//	//gomutator:ignore <target,...|all> <reason>       applies to a line or a function (a top-level declaration)
//	//gomutator:file-ignore <target,...|all> <reason>  applies to the whole file
//
// A target is one of: the name of a mutator (such as ROR); "name:replacement", which selects a
// single replacement (such as ROR:<= or COND:true); "name:original→replacement", which selects the
// original and the replacement (such as AOR:-→+; -> can be written instead of →); or
// "name:original→*", which selects all replacements of an original (such as ROR:==→*; not for AOR,
// because * there is the replacement by multiplication). The replacement is what appears to the
// right of → on the result line (AOR:- ignores + → -, not - → +). Replacements can be selected for
// ROR (< <= > >= == !=) and COND (true false), which create several mutants at one site, and for
// AOR (+ - * / += -= *= /=) and LOR (&& ||), which can have several sites on one line. This is
// because usually only one of the replacements is an equivalent mutation, and the others should not
// be ignored along with it. The original can be selected for ROR, AOR, and LOR (both / and % become
// * in AOR, so selecting only % is written AOR:%→*).
//
// Where an ignore directive is placed decides its range.
//   - At the end of a line (code comes before it on the same line): that line, and STMT mutants
//     that delete a statement starting or ending on that line (operators on the other lines of the
//     statement are not ignored).
//   - In the doc comment of a top-level declaration: the whole declaration (for a function, its
//     entire body).
//   - On a line of its own anywhere else: the line after the comment group (consecutive comments)
//     and the statement that starts on that line (if the line has only a label, the statement after
//     the label).
//
// For a directive on a line of its own, the statement is covered as a whole even if it spans
// several lines. However, if, for, switch, select, and case are covered only up to their body (the
// { or : that ends the condition or the expressions), and the bodies of function literals are
// excluded (put a directive on each statement in the body instead). Lines and statement ranges are
// compared using positions in the original file, ignoring //line (Mutant.Pos).
const (
	directivePrefix = "//gomutator:"
	directiveIgnore = "ignore"
	directiveFile   = "file-ignore"
	allMutators     = "all"
)

// replacements holds the replacements that "name:replacement" in a directive can select.
var replacements = map[string][]string{
	mutators.RORName:  {"<", "<=", ">", ">=", "==", "!="},
	mutators.AORName:  {"+", "-", "*", "/", "+=", "-=", "*=", "/="},
	mutators.LORName:  {"&&", "||"},
	mutators.CondName: {"true", "false"},
}

// IgnoredMutant is a mutant ignored by a directive in the source, or the STMT mutant of a call
// statement left out by --skip-calls (Options.SkipCall). It is not evaluated (and if all mutants of
// a site are ignored, the site is not instrumented either).
type IgnoredMutant struct {
	Mutant
	Reason string // reason given in the directive (empty if left out by --skip-calls)
	Call   string // callee of the call statement left out by --skip-calls (mutators.CallName; empty if ignored by a directive)
}

// Notice is something to tell the user without stopping, such as a mistake in a directive.
type Notice struct {
	Pos token.Position // position of the directive (absolute path of the original file)
	Msg string
}

// pairs holds the pairs that "name:original→replacement" in a directive can select (the pairs that
// mutators creates).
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
	for _, o := range mutators.Logical {
		r, _ := mutators.LORReplacement(o)
		out[mutators.LORName] = append(out[mutators.LORName], [2]string{o.String(), r.String()})
	}
	return out
}()

// target is one of the targets of a directive. If replacement is empty, it means all replacements
// of the mutator (or, if original is set, all replacements of that original; ROR:==→*). If original
// is empty, the original operator is not restricted.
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

// matches reports whether t matches the mutator and the replacement (and the original) of the
// mutant m.
func (t target) matches(m Mutant) bool {
	return t.mutator == m.Mutator && (t.replacement == "" || t.replacement == m.Replacement) &&
		(t.original == "" || t.original == m.Original)
}

// directive is one directive in a file.
type directive struct {
	pos     token.Position
	name    string   // directiveIgnore or directiveFile
	targets []target // nil means all
	reason  string
	// Range of the directive: the whole file if file is set, offsets [from, to) if decl is set, and
	// otherwise the line line and the statements in heads. If trailing is set (a directive at the
	// end of a line), the statements in heads are covered only for STMT mutants that delete the
	// statement itself.
	trailing bool
	file     bool
	decl     bool
	from, to int
	line     int
	heads    []head
	used     bool
}

// head is the range of a statement to which a line directive is extended. from and to are offsets
// in the original file ([from, to)); for if and the like, the range ends before the body, and holes
// holds the bodies of the function literals inside it ([from, to)). first and last are lines,
// ignoring //line.
type head struct {
	from, to    int
	first, last int
	holes       [][2]int
}

// contains reports whether the offset off is in the range of h and outside the bodies of function
// literals.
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

// scope returns how wide the range of the directive is (narrower is smaller). If several directives
// apply to the same mutant, the reason of the narrowest one is used.
func (d *directive) scope() int {
	switch {
	case d.file:
		return 2
	case d.decl:
		return 1
	}
	return 0
}

// covers reports whether the directive d applies to the mutant m.
func (d *directive) covers(m Mutant) bool {
	if d.targets != nil && !slices.ContainsFunc(d.targets, func(t target) bool { return t.matches(m) }) {
		return false
	}
	return d.inScope(m)
}

// inScope reports whether the mutant m is in the range of the directive d (regardless of the
// mutators it targets).
func (d *directive) inScope(m Mutant) bool {
	switch {
	case d.file:
		return true
	case d.decl:
		return d.from <= m.Pos.Offset && m.Pos.Offset < d.to
	}
	return d.line == m.Pos.Line || slices.ContainsFunc(d.heads, func(h head) bool {
		if d.trailing {
			// A directive at the end of a line does not ignore operators on other lines. The STMT
			// mutant of a statement is at the start of the statement.
			return m.Mutator == mutators.StmtName && m.Pos.Offset == h.from
		}
		return h.contains(m.Pos.Offset)
	})
}

// parseDirectives reads the directives in the file f. Mistakes are reported as notices, and those
// directives have no effect.
func parseDirectives(f *ast.File, tf *token.File, src []byte) ([]*directive, []Notice) {
	// docOf maps doc comments to declarations. The docs of declarations inside var ( ... ) are
	// included too and apply to the whole declaration (without this, they were treated as
	// directives on a line of their own and applied only to the first line).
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
	var heads []stmtHead // built only if there are line directives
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
				// At the end of a line, also apply to the statements that start or end on that
				// line; on a line of its own, to the statements that start on the next line.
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

// parseDirective reads what follows //gomutator: (rest). If there is a mistake, it returns the text
// of a notice.
func parseDirective(rest string) (*directive, string) {
	name, args := cutSpace(rest)
	if name != directiveIgnore && name != directiveFile {
		return nil, fmt.Sprintf("unknown directive: %s%s (only %s%s and %s%s are supported)", directivePrefix, name,
			directivePrefix, directiveIgnore, directivePrefix, directiveFile)
	}
	form := fmt.Sprintf("write it as %s%s <mutator,…|%s> <reason>", directivePrefix, name, allMutators)
	list, reason := cutSpace(args)
	if list == "" {
		return nil, fmt.Sprintf("%s%s has no mutator names and no reason; %s", directivePrefix, name, form)
	}
	d := &directive{name: name, reason: reason}
	if !strings.EqualFold(list, allMutators) {
		for _, item := range strings.Split(list, ",") {
			t, msg := parseTarget(item)
			if msg != "" {
				return nil, fmt.Sprintf("%s%s:%s; %s", directivePrefix, name, msg, form)
			}
			d.targets = append(d.targets, t)
		}
	}
	if reason == "" {
		return nil, fmt.Sprintf("%s%s has no reason; %s (the reason is shown in the report)", directivePrefix, name, form)
	}
	return d, ""
}

// parseTarget reads one target of a directive ("name", "name:replacement", or
// "name:original→replacement"). If there is a mistake, it returns part of the text of a notice.
func parseTarget(item string) (target, string) {
	name, repl, hasRepl := strings.Cut(item, ":")
	i := slices.IndexFunc(mutators.All, func(m string) bool { return strings.EqualFold(m, name) })
	if i < 0 {
		return target{}, fmt.Sprintf(" invalid mutator name: %s (choose from %s, or %s)",
			name, strings.Join(mutators.All, ", "), allMutators)
	}
	t := target{mutator: mutators.All[i]}
	if !hasRepl {
		return t, ""
	}
	choices := replacements[t.mutator]
	if len(choices) == 0 {
		return target{}, fmt.Sprintf(" %s has only one replacement, so none can be selected: %s", t.mutator, item)
	}
	orig, r, hasOrig := strings.Cut(repl, "→")
	if !hasOrig {
		orig, r, hasOrig = strings.Cut(repl, "->")
	}
	if hasOrig {
		ps := pairs[t.mutator]
		if len(ps) == 0 {
			return target{}, fmt.Sprintf(" %s does not accept an original: %s (write only the replacement)", t.mutator, item)
		}
		// original→*: all replacements of that original (ROR has 5 replacements for each original).
		// Not read for AOR, where * is also a replacement operator.
		if r == "*" && !slices.Contains(choices, "*") && slices.ContainsFunc(ps, func(p [2]string) bool { return p[0] == orig }) {
			t.original = orig
			return t, ""
		}
		if !slices.Contains(ps, [2]string{orig, r}) {
			var list []string
			for _, p := range ps {
				list = append(list, p[0]+"→"+p[1])
			}
			hint := strings.Join(list, " ") + " are the valid pairs"
			if t.mutator == mutators.RORName {
				hint = "use two different operators out of " + strings.Join(choices, " ") + " as original→replacement"
			}
			return target{}, fmt.Sprintf(" invalid %s pair: %s→%s (%s)", t.mutator, orig, r, hint)
		}
		t.original, t.replacement = orig, r
		return t, ""
	}
	// Replacements are not case-sensitive either (COND:True).
	j := slices.IndexFunc(choices, func(c string) bool { return strings.EqualFold(c, repl) })
	if j < 0 {
		msg := fmt.Sprintf(" invalid %s replacement: %s (choose from %s", t.mutator, repl, strings.Join(choices, " "))
		if len(pairs[t.mutator]) > 0 {
			msg += "; the replacement is the right-hand side of →. To select by the original operator, write " + t.mutator + ":original→replacement"
		}
		return target{}, msg + ")"
	}
	t.replacement = choices[j]
	return t, ""
}

// ambiguousTargets reports the ROR, AOR, and LOR targets selected only by replacement (such as AOR:-)
// whose range still contains, without ignoring it, a mutant whose original is that replacement (- →
// +) (a replacement is what is to the right of → in the results, so AOR:- ignores + → - and not - →
// +, and it is easy to write it meaning to ignore the original -). It returns the directives it
// reported, so that the notice about a directive that ignores no mutants is not added on top.
//
// To avoid a notice every time for directives that are written correctly, the following are not
// reported.
//   - In function and file ranges, directives that matched something by replacement (a wide range
//     usually contains unrelated uses of that operator as an original).
//   - Cases where the remaining mutants are ignored by other directives ("not ignored" would be
//     untrue).
//
// The suggestion for selecting by original is AOR:-→+ for AOR and LOR, which have one replacement per
// original, and ROR:==→* (all of that original) for ROR, which has five. If something matched by
// replacement, the notice also shows how to write the directive (with the original) so that the
// notice goes away when the replacement was indeed what was meant.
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
			done := fmt.Sprintf("matches no mutant whose replacement is %s", t.replacement)
			if hit != nil {
				done = fmt.Sprintf("ignores the mutant whose replacement is %s (%s → %s)", t.replacement, hit.Original, hit.Replacement)
			}
			fix := target{mutator: t.mutator, original: miss.Original, replacement: miss.Replacement}
			if n := len(slices.DeleteFunc(slices.Clone(pairs[t.mutator]), func(p [2]string) bool { return p[0] != miss.Original })); n > 1 {
				fix.replacement = ""
			}
			hint := fmt.Sprintf("the replacement is the right-hand side of →; to ignore mutants whose original is %s, write %s", t.replacement, fix)
			if hit != nil {
				hint += fmt.Sprintf("; if you do mean the replacement, write the original too, as in %s, to silence this notice",
					target{mutator: t.mutator, original: hit.Original, replacement: hit.Replacement})
			}
			*notices = append(*notices, Notice{Pos: d.pos, Msg: fmt.Sprintf("%s%s %s %s and does not ignore the mutant whose original is %s, %s → %s (%s)",
				directivePrefix, d.name, t, done, t.replacement, miss.Original, miss.Replacement, hint)})
		}
	}
	return hinted
}

// cutSpace splits s at the first whitespace (including full-width spaces and the like) into what
// comes before and after it. Leading and trailing whitespace is removed from the latter.
func cutSpace(s string) (head, tail string) {
	if i := strings.IndexFunc(s, unicode.IsSpace); i >= 0 {
		_, size := utf8.DecodeRuneInString(s[i:])
		return s[:i], strings.TrimSpace(s[i+size:])
	}
	return s, ""
}

// stmtHead is the range of a statement (or of a top-level or value declaration) to which a
// directive is extended. For if, for, switch, and select it ends at the { of the body, and for case
// at the :.
type stmtHead struct {
	node        ast.Node
	end         token.Pos // end of the range (exclusive)
	first, last int       // lines, ignoring //line
}

// stmtHeads collects the ranges of the statements in the file f. A labeled statement is also added
// as a statement that starts on the line of its label, so that a directive on a line of its own
// above a line with only a label applies to the statement after the label.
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

// headEnd returns the end (exclusive) of the range of the statement n to which a directive is
// extended: the { of the body for if, for, switch, and select, and the : for case. It returns false
// for things that have no range (blocks, labels, empty statements, and anything that is not a
// statement).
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

// head converts the statement range s into a range of offsets and the bodies of function literals
// to exclude.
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

// trailing reports whether the comment at pos is at the end of a line (code comes before it on the
// same line). The line is the one in the original file (tf.Line is not used because it returns the
// line after //line is applied).
func trailing(tf *token.File, src []byte, pos token.Pos) bool {
	off := tf.Offset(pos)
	start := tf.Offset(tf.LineStart(tf.PositionFor(pos, false).Line))
	return strings.TrimLeft(string(src[start:off]), " \t") != ""
}

// ignoreSites returns, among the mutants of the mutation sites sites of the file, those to which
// the directives dirs apply, with the reasons. kept holds the sites where at least one mutant is
// not ignored (these sites are instrumented; the IDs of the ignored mutants are just never
// activated). A directive that applies to no mutant becomes a notice if checkUnused is set (when
// the mutators are restricted with --mutators, it is not reported, because the kind of mutant it
// ignores may simply not have been created).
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
				notices = append(notices, Notice{Pos: d.pos, Msg: fmt.Sprintf("%s%s ignores no mutants (check its position and mutator names, or remove it if it is no longer needed)",
					directivePrefix, d.name)})
			}
		}
	}
	return kept, ignored, notices
}
