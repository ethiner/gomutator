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
	x := a + b //gomutator:ignore AOR overflow is not tested
	if a < b { //gomutator:ignore cond,ror another test covers the boundary
		x++
	}
	//gomutator:ignore STMT deleting the call is not observable
	// more explanation may follow
	use(x)
	return x * b
}

//gomutator:ignore all defensive code
func Guard(a int) int {
	if a > 10 {
		return 10
	}
	return a
}

func After(a int) int { return a - 1 }

func Bad(a, b int) int {
	x := a + b //gomutator:ignore AOR
	y := a - b //gomutator:ignore STMNT misspelled
	z := a * b //gomutator:ignore reason-only
	w := a % b //gomutator:ignroe AOR wrong directive name
	//gomutator:ignore ZERO the next line is blank

	return x + y + z + w
}

//gomutator:ignore ZERO no ZERO mutant on the next line
func NoZero(a, b int) {
	use(a / b)
}
`

// ignoreFileSrc is a source for checking that a file-ignore directive applies to the whole file (it
// ignores only ROR).
const ignoreFileSrc = `package p

//gomutator:file-ignore ROR nearly generated table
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
		"6:AOR:+→-":                 "overflow is not tested",
		"7:COND:condition→true":     "another test covers the boundary",
		"7:COND:condition→false":    "another test covers the boundary",
		"12:STMT:statement→deleted": "deleting the call is not observable",
	}
	for _, repl := range []string{"<=", ">", ">=", "==", "!="} {
		want["7:ROR:<→"+repl] = "another test covers the boundary"
	}
	// The whole of Guard (2 COND, 5 ROR, 2 ZERO).
	for _, k := range []string{"18:COND:condition→true", "18:COND:condition→false", "19:ZERO:return→zero value", "21:ZERO:return→zero value"} {
		want[k] = "defensive code"
	}
	for _, repl := range []string{"<", "<=", ">=", "==", "!="} {
		want["18:ROR:>→"+repl] = "defensive code"
	}
	for k, w := range want {
		if g, ok := got[k]; !ok || g != w {
			t.Errorf("%s: ignore reason = %q (ignored: %v), want %q", k, g, ok, w)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s was ignored (reason %q)", k, got[k])
		}
	}
	// Ignored mutants are not embedded. The others stay (STMT of x++, AOR and ZERO of return x * b,
	// After).
	for _, m := range in.Mutants {
		if _, ok := got[fmt.Sprintf("%d:%s:%s→%s", m.Pos.Line, m.Mutator, m.Original, m.Replacement)]; ok {
			t.Errorf("ignored mutant %d:%s is embedded", m.Pos.Line, m.Mutator)
		}
	}
	lines := map[int]bool{}
	for _, s := range in.Sites {
		lines[s.Mutants[0].Pos.Line] = true
	}
	for _, l := range []int{8, 13, 24} {
		if !lines[l] {
			t.Errorf("no mutant on line %d", l)
		}
	}
	if !in.Filtered["example.com/p"] {
		t.Error("the package with ignored mutants is not in Filtered")
	}

	// Malformed directives and directives that ignore nothing produce notices (and ignore nothing).
	var notes []string
	for _, n := range in.Notices {
		notes = append(notes, fmt.Sprintf("%d: %s", n.Pos.Line, n.Msg))
	}
	for _, w := range []string{
		"27: //gomutator:ignore has no reason",
		"28: //gomutator:ignore: invalid mutator name: STMNT",
		"29: //gomutator:ignore: invalid mutator name: reason-only",
		"30: unknown directive: //gomutator:ignroe",
		"31: //gomutator:ignore ignores no mutants",
		"36: //gomutator:ignore ignores no mutants",
	} {
		if !slices.ContainsFunc(notes, func(n string) bool { return strings.HasPrefix(n, w) }) {
			t.Errorf("missing notice %q:\n%s", w, strings.Join(notes, "\n"))
		}
	}
	if len(notes) != 6 {
		t.Errorf("got %d notices, want 6:\n%s", len(notes), strings.Join(notes, "\n"))
	}
	n := 0
	for _, m := range in.Mutants {
		if m.Pos.Line >= 27 && m.Pos.Line <= 30 {
			n++
		}
	}
	if n != 4 {
		t.Errorf("got %d mutants on the lines with malformed directives, want 4 (none ignored)", n)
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
		if strings.Contains(n.Msg, "ignores no mutants") {
			t.Errorf("%d: %s", n.Pos.Line, n.Msg)
		}
	}
	if len(in.Notices) != 4 {
		t.Errorf("got %d notices, want 4 (only the malformed directives)", len(in.Notices))
	}
	for _, m := range in.Ignored {
		if m.Mutator != "ROR" {
			t.Errorf("ignored a mutant of %s, which is not selected", m.Mutator)
		}
	}
	if got := len(in.Ignored); got != 10 {
		t.Errorf("got %d ignored ROR mutants, want 10 (lines 7 and 18)", got)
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
		if m.Mutator != "ROR" || m.Reason != "nearly generated table" {
			t.Errorf("%d:%s %s→%s was ignored with reason %q", m.Pos.Line, m.Mutator, m.Original, m.Replacement, m.Reason)
		}
	}
	if len(in.Ignored) != 10 {
		t.Errorf("got %d ignored mutants, want 10 (5 each for < and >)", len(in.Ignored))
	}
	for _, m := range in.Mutants {
		if m.Mutator == "ROR" {
			t.Errorf("ROR mutant %s→%s is left", m.Original, m.Replacement)
		}
	}
	if len(in.Mutants) == 0 || len(in.Notices) != 0 {
		t.Errorf("%d mutants left (want AOR and ZERO), notices %v", len(in.Mutants), in.Notices)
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
			t.Errorf("the doc text contains a directive: %q", text)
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
		t.Errorf("gofmt changed the source:\n%s", formatted)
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
	if x < lo { //gomutator:ignore ROR:<= both return lo when x == lo
		return lo
	}
	return x
}

func Flags(a, b int) bool {
	//gomutator:ignore COND:false,ror:== explanation
	if a > b {
		return a*b+1 > 0 //gomutator:ignore AOR:- magnitude is not tested
	}
	return false
}

func Bad(a, b int) int {
	x := a + b //gomutator:ignore ROR:=> wrong
	y := a - b //gomutator:ignore STMT:deleted wrong
	z := a * b //gomutator:ignore AOR:% wrong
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
		"4:ROR:<→<=":              "both return lo when x == lo",
		"12:COND:condition→false": "explanation",
		"12:ROR:>→==":             "explanation",
		"13:AOR:+→-":              "magnitude is not tested",
	}
	if !maps.Equal(got, want) {
		t.Errorf("ignored = %v, want %v", got, want)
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
		t.Fatalf("ROR site on line 4 = %+v, want a site with 5 mutants", site)
	}
	var judged []string
	for _, m := range in.Mutants {
		if m.Site == site.ID {
			judged = append(judged, m.Replacement)
		}
		if _, ok := got[fmt.Sprintf("%d:%s:%s→%s", m.Pos.Line, m.Mutator, m.Original, m.Replacement)]; ok {
			t.Errorf("ignored mutant %d:%s %s→%s is evaluated", m.Pos.Line, m.Mutator, m.Original, m.Replacement)
		}
	}
	if !slices.Equal(judged, []string{">", ">=", "==", "!="}) {
		t.Errorf("replacements evaluated for ROR on line 4 = %v, want [> >= == !=]", judged)
	}

	var notes []string
	for _, n := range in.Notices {
		notes = append(notes, fmt.Sprintf("%d: %s", n.Pos.Line, n.Msg))
	}
	for _, w := range []string{
		"19: //gomutator:ignore: invalid ROR replacement: => (choose from < <= > >= == !=; the replacement is the right-hand side of →",
		"20: //gomutator:ignore: STMT has only one replacement, so none can be selected: STMT:deleted",
		"21: //gomutator:ignore: invalid AOR replacement: %",
	} {
		if !slices.ContainsFunc(notes, func(n string) bool { return strings.HasPrefix(n, w) }) {
			t.Errorf("missing notice %q:\n%s", w, strings.Join(notes, "\n"))
		}
	}
	if len(notes) != 3 {
		t.Errorf("got %d notices, want 3:\n%s", len(notes), strings.Join(notes, "\n"))
	}
}

// TestIgnoreLineDirective checks that the scope of a directive is decided by the lines of the
// original file even in a file that remaps lines with //line (deciding by the remapped lines
// mistook the directive for a trailing one, or panicked on an out-of-range line).
func TestIgnoreLineDirective(t *testing.T) {
	for _, target := range []string{"500", "2"} {
		src := "package p\n\n//line gen.tmpl:" + target + "\nfunc G(a, b int) bool {\n\t//gomutator:ignore ROR tested in the generator\n\treturn a < b\n}\n"
		in, err := New([]*Package{checkPkg(t, t.TempDir(), src)}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if len(in.Ignored) != 5 || len(in.Notices) != 0 {
			t.Errorf("//line gen.tmpl:%s: got %d ignored mutants and notices %v; want 5 and none", target, len(in.Ignored), in.Notices)
		}
	}
}

// TestIgnoreReplacementCase checks that replacements are case-insensitive too (COND:True).
func TestIgnoreReplacementCase(t *testing.T) {
	d, msg := parseDirective("ignore COND:True,ror:<= reason")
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
	use(a + b - c) //gomutator:ignore AOR:- replacement is -
	use(a + b - c) //gomutator:ignore AOR:-→+ original is -
	use(a/b + a%c) //gomutator:ignore AOR:%->* remainder only
	use(a - b)     //gomutator:ignore AOR:+->- there is no original +
	use(a < b)     //gomutator:ignore ROR:<→<= boundary
	use(a - b)     //gomutator:ignore AOR:+→* invalid pair
	use(a < b)     //gomutator:ignore ROR:<→< invalid pair
	use(a - b)     //gomutator:ignore COND:condition→true not selectable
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
		"6:AOR:+→-":   "replacement is -",
		"7:AOR:-→+":   "original is -",
		"8:AOR:%→*":   "remainder only",
		"10:ROR:<→<=": "boundary",
	}
	if !maps.Equal(got, want) {
		t.Errorf("ignored = %v, want %v", got, want)
	}
	var notes []string
	for _, n := range in.Notices {
		notes = append(notes, fmt.Sprintf("%d: %s", n.Pos.Line, n.Msg))
	}
	wantNotes := []string{
		"6: //gomutator:ignore AOR:- ignores the mutant whose replacement is - (+ → -) and does not ignore the mutant whose original is -, - → + (the replacement is the right-hand side of →; to ignore mutants whose original is -, write AOR:-→+; if you do mean the replacement, write the original too, as in AOR:+→-, to silence this notice)",
		"9: //gomutator:ignore ignores no mutants",
		"11: //gomutator:ignore: invalid AOR pair: +→*",
		"12: //gomutator:ignore: invalid ROR pair: <→<",
		"13: //gomutator:ignore: COND does not accept an original: COND:condition→true",
	}
	for _, w := range wantNotes {
		if !slices.ContainsFunc(notes, func(n string) bool { return strings.HasPrefix(n, w) }) {
			t.Errorf("missing notice %q:\n%s", w, strings.Join(notes, "\n"))
		}
	}
	if len(notes) != len(wantNotes) {
		t.Errorf("got %d notices, want %d:\n%s", len(notes), len(wantNotes), strings.Join(notes, "\n"))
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

//gomutator:ignore ROR:<= changing the boundary to <= is equivalent
func A(a, b int) bool {
	if a < b {
		return true
	}
	return a <= b
}

//gomutator:ignore ROR:<= no mutant has <= as its replacement
func B(a, b int) bool {
	return a <= b
}

func C(a, b, c int) {
	use(a < b || a <= c) //gomutator:ignore ROR:<= boundary
	//gomutator:ignore ROR all of them
	use(a < b || a <= c) //gomutator:ignore ROR:<= another directive ignores the original <=
	use(a == b)          //gomutator:ignore ROR:== equivalent
	use(a == b)          //gomutator:ignore ROR:==→* everything whose original is ==
	use(a < b || a <= c) //gomutator:ignore ROR:<→<= original written too
	use(a - b)           //gomutator:ignore AOR:-→* in AOR, * is multiplication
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
			t.Errorf("%s is not ignored", k)
		}
	}
	if want := map[int]int{7: 1, 19: 1, 21: 10, 23: 5, 24: 1}; !maps.Equal(perLine, want) {
		t.Errorf("ignored mutants per line = %v, want %v", perLine, want)
	}
	var notes []string
	for _, n := range in.Notices {
		notes = append(notes, fmt.Sprintf("%d: %s", n.Pos.Line, n.Msg))
	}
	wantNotes := []string{
		"13: //gomutator:ignore ROR:<= matches no mutant whose replacement is <= and does not ignore the mutant whose original is <=, <= → ",
		"19: //gomutator:ignore ROR:<= ignores the mutant whose replacement is <= (< → <=) and does not ignore the mutant whose original is <=, <= → ",
		"22: //gomutator:ignore ROR:== matches no mutant whose replacement is == and does not ignore the mutant whose original is ==, == → ",
		"25: //gomutator:ignore: invalid AOR pair: -→*",
	}
	for _, w := range wantNotes {
		if !slices.ContainsFunc(notes, func(n string) bool { return strings.HasPrefix(n, w) }) {
			t.Errorf("missing notice %q:\n%s", w, strings.Join(notes, "\n"))
		}
	}
	if len(notes) != len(wantNotes) {
		t.Errorf("got %d notices, want %d:\n%s", len(notes), len(wantNotes), strings.Join(notes, "\n"))
	}
	// For ROR the suggestion covers every replacement of the original (ROR:original→*). If some
	// mutant matched by replacement, the notice adds that writing the original too silences it.
	for _, n := range notes {
		switch {
		case strings.HasPrefix(n, "13:") && !strings.Contains(n, "to ignore mutants whose original is <=, write ROR:<=→*)"),
			strings.HasPrefix(n, "22:") && !strings.Contains(n, "to ignore mutants whose original is ==, write ROR:==→*)"),
			strings.HasPrefix(n, "19:") && !strings.Contains(n, "to ignore mutants whose original is <=, write ROR:<=→*; if you do mean the replacement, write the original too, as in ROR:<→<=, to silence this notice)"):
			t.Errorf("wrong suggestion: %s", n)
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
	_ = check(a > b, //gomutator:ignore ROR only a>b
		c < d)
	_ = check(a > b,
		c < d) //gomutator:ignore ROR:<= only the boundary of c<d
	use(a,
		b) //gomutator:ignore STMT deleting the call is not observable
	//gomutator:ignore ROR loop boundary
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
		t.Errorf("ignored mutants per line = %v, want %v\n%v", perLine, want, got)
	}
	if _, ok := got["10:ROR:<→<="]; !ok {
		t.Errorf("< → <= on line 10 is not ignored: %v", got)
	}
	if len(in.Notices) != 0 {
		t.Errorf("notices = %v, want none", in.Notices)
	}
}

// TestIgnoreAmbiguousFile checks the mix-up notice at file scope. There is no notice if some mutant
// matches by replacement (p != nil → ==). If mutants match only by original, there is one, and it
// suggests ROR:original→*. ROR:==->* is accepted too.
func TestIgnoreAmbiguousFile(t *testing.T) {
	p := checkFiles(t, t.TempDir(), map[string]string{
		"hit.go":  "//gomutator:file-ignore ROR:== nil comparisons are not tested\npackage p\n\nfunc Hit(p *int, a, b int) bool { return p != nil && a == b }\n",
		"orig.go": "//gomutator:file-ignore ROR:== no mutant has == as its replacement\npackage p\n\nfunc Orig(a, b int) bool { return a == b }\n",
		"star.go": "//gomutator:file-ignore ROR:==->* everything whose original is ==\npackage p\n\nfunc Star(a, b int) bool { return a == b }\n",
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
		t.Errorf("ignored mutants per file = %v, want %v", perFile, want)
	}
	if len(in.Notices) != 1 || filepath.Base(in.Notices[0].Pos.Filename) != "orig.go" ||
		!strings.HasPrefix(in.Notices[0].Msg, "//gomutator:file-ignore ROR:== matches no mutant whose replacement is == and does not ignore the mutant whose original is ==, == → ") ||
		!strings.Contains(in.Notices[0].Msg, "to ignore mutants whose original is ==, write ROR:==→*)") {
		t.Errorf("notices = %v, want only the one for orig.go", in.Notices)
	}
}

// ignoreStmtSrc is a source for the scope of directives on multi-line statements (lines were
// compared, so a directive on the last line of a statement did not match the STMT mutant at its
// start, and ROR mutants on the second line of an if condition were silently left to be evaluated).
const ignoreStmtSrc = `package p

func use(...any) {}

func S(a, b, c, d int, f func(func())) {
	use(a,
		b) //gomutator:ignore STMT deleting the call is not observable
	//gomutator:ignore ROR boundaries are not tested
	if a < b &&
		c > d {
		use(a < b)
	} else if a > c {
		use(c > d)
	}
	//gomutator:ignore all table
	x := []bool{
		a < b,
		c > d,
	}
	f(func() {
		use(a < c)
	}) //gomutator:ignore STMT registration is not tested
	use(a == d)
	use(x)
	switch {
	//gomutator:ignore ROR range
	case a < b,
		c > d:
		use(b < c)
	}
}
`

// TestIgnoreStatement checks which parts of a multi-line statement a directive applies to. A
// directive on its own line applies to the whole of a statement that starts on the next line. A
// trailing directive applies to its own line and to the STMT mutant of a statement that starts or
// ends on that line, but not to operators on the other lines of the statement. For if, for, switch
// and case the scope stops before the body (it covers the condition or the expressions), and the
// bodies of function literals are excluded. Directives do not apply to the body, else, the inside of
// function literals or the next statement.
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
		t.Errorf("ignored = %v, want %v", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
	}
	if len(in.Notices) != 0 {
		t.Errorf("notices = %v, want none", in.Notices)
	}
}

// TestIgnoreStatementLineDirective checks that the range of a statement is decided by positions in
// the original file even in a file that remaps lines with //line.
func TestIgnoreStatementLineDirective(t *testing.T) {
	src := "package p\n\n//line gen.tmpl:2\nfunc G(a, b, c, d int) bool {\n\t//gomutator:ignore ROR tested in the generator\n\treturn a < b &&\n\t\tc > d\n}\n"
	in, err := New([]*Package{checkPkg(t, t.TempDir(), src)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Ignored) != 10 || len(in.Notices) != 0 {
		t.Errorf("got %d ignored mutants and notices %v; want 10 (ROR on two lines) and none", len(in.Ignored), in.Notices)
	}
}

// TestIgnoreWideSpace checks that a full-width space is read as a separator too (easy to run into
// when the reason is written in Japanese).
func TestIgnoreWideSpace(t *testing.T) {
	d, msg := parseDirective("ignore AOR\u3000overflow is not tested")
	if msg != "" || len(d.targets) != 1 || d.targets[0].mutator != "AOR" || d.reason != "overflow is not tested" {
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
	//gomutator:ignore all table function
	f = func(x int) bool {
		return x < 10
	}
	h = func(x int) bool {
		return x > 10
	}
)

//gomutator:ignore all standalone declaration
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
		t.Errorf("ignored mutants per line %v, mutants left per line %v; want lines 6 and 15 fully ignored and line 9 not ignored", ignored, left)
	}
	if len(in.Notices) != 0 {
		t.Errorf("notices = %v, want none", in.Notices)
	}
}
