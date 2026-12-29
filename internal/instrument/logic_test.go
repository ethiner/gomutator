package instrument

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/mutators"
)

// logicSrc is a source with logical operators and ! in all kinds of places. Cases holds a call of
// each function for each input. A case returns the result with its type and the operands that were
// evaluated (see), in order.
const logicSrc = `package p

import (
	"fmt"
	"strings"
)

type flag bool

type point struct{ x int }

type kase struct {
	Name string
	Run  func() any
}

var Trace string

func see[B ~bool](name string, v B) B {
	Trace += name
	return v
}

func mustNotCall() bool { panic("called") }

const constant = true && false

const negated = !true

const typed flag = true

func NilAnd(p *point) bool { return p != nil && p.x > 0 }

func NilOr(p *point) bool { return p == nil || p.x > 0 }

func Index(s []int, i int) bool { return i < len(s) && s[i] == 0 }

func And(a, b bool) bool { return see("a", a) && see("b", b) }

func Or(a, b bool) bool { return see("a", a) || see("b", b) }

func PureAnd(a, b bool) bool { return a && b }

func PureOr(a, b bool) bool { return a || b }

func Shadow(a, b int) any {
	true, false := a > 1, a < 0
	var f flag = a < b && !(b < 1)
	g := a > b || b > 1 && a > 0
	return []any{true, false, f, g}
}

func Not(a bool) bool { return !see("a", a) }

func ConstAnd() bool { return false && mustNotCall() }

func ConstOr() bool { return true || mustNotCall() }

func CallAnd(a bool) bool { return see("a", a) && mustNotCall() }

func CallOr(a bool) bool { return see("a", a) || mustNotCall() }

func Chain(a, b, c bool) bool { return see("a", a) && see("b", b) && see("c", c) }

func Mixed(a, b, c bool) bool { return see("a", a) || see("b", b) && see("c", c) }

func Group(a, b, c bool) bool { return (see("a", a) || see("b", b)) && !(see("c", c)) }

func NotAnd(a, b bool) bool { return !(see("a", a) && see("b", b)) }

func NotEach(a, b bool) bool { return !see("a", a) && !see("b", b) }

func NotNot(a bool) (bool, bool) { return !(!see("a", a)), !!see("a", a) }

func Compare(a, b, c, d int) bool { return a < b && c == d }

func Sum(a, b, c int) bool { return a+b < c || !(a-b == c) }

func Lines(a, b bool) bool {
	return see("a", a) && // the first
		see("b", b) ||
		!a
}

func NamedVar(f, g flag) any { return see("f", f) && !see("g", g) }

func NamedMixed(f flag, a, b int) (any, any) { return f && a < b, a < b || f }

func NamedResult(a, b, c int) flag { return a < b && b < c }

func NamedNot(a, b int) flag { return !(a < b) }

func NamedAssign(a, b int) any {
	var f flag = a < b || a == 0 && !(b == 0)
	return f
}

func Untyped(a, b int) any {
	x := a < b && !(b < a)
	return x
}

func ConstOperand(a bool, f flag) (any, any, any) { return a && true, f || negated, typed && f }

func Generic[B ~bool](a, b B) B { return see("a", a) && !see("b", b) || b }

func GenericMixed[B ~bool](x B, i int) B { return x && i > 0 || !(i == 1) && true }

func GenericUntyped[B ~bool](i int) B { return i > 0 && !(i > 1) }

func Cond(a, b bool) string {
	if see("a", a) && see("b", b) {
		return "if"
	} else if !a {
		return "else"
	}
	for i := 0; !b && i < 2; i++ {
		Trace += "i"
		if i > 3 { // the loop would not end with || and b
			break
		}
	}
	return "end"
}

func Switch(f flag, a, b int) string {
	switch {
	case bool(f) && a < b:
		return "both"
	case bool(!f):
		switch f {
		case a < b && b < 9:
			return "inner"
		}
	case true && constant, negated:
		return "constant"
	}
	return "none"
}

func Closure(a, b bool) bool {
	return func() bool { return see("a", a) || b }() && !func() bool { return a && see("b", b) }()
}

func Cases() []kase {
	var out []kase
	add := func(run func() any, name string, args ...any) {
		out = append(out, kase{fmt.Sprintf("%s%v", name, args), run})
	}
	pair := func(a, b any) any { return []any{a, b} }
	bools := []bool{false, true}
	add(func() any { return ConstAnd() }, "ConstAnd")
	add(func() any { return ConstOr() }, "ConstOr")
	for i, p := range []*point{{0}, {1}, nil} {
		p := p
		add(func() any { return NilAnd(p) }, "NilAnd", i)
		add(func() any { return NilOr(p) }, "NilOr", i)
	}
	for i := 0; i < 3; i++ {
		i := i
		add(func() any { return Index([]int{0, 1}, i) }, "Index", i)
	}
	for _, a := range bools {
		a := a
		add(func() any { return Not(a) }, "Not", a)
		add(func() any { return CallAnd(a) }, "CallAnd", a)
		add(func() any { return CallOr(a) }, "CallOr", a)
		add(func() any { return pair(NotNot(a)) }, "NotNot", a)
		for _, b := range bools {
			b := b
			add(func() any { return And(a, b) }, "And", a, b)
			add(func() any { return Or(a, b) }, "Or", a, b)
			add(func() any { return PureAnd(a, b) }, "PureAnd", a, b)
			add(func() any { return PureOr(a, b) }, "PureOr", a, b)
			add(func() any { return NotAnd(a, b) }, "NotAnd", a, b)
			add(func() any { return NotEach(a, b) }, "NotEach", a, b)
			add(func() any { return Lines(a, b) }, "Lines", a, b)
			add(func() any { return NamedVar(flag(a), flag(b)) }, "NamedVar", a, b)
			add(func() any { x, y, z := ConstOperand(a, flag(b)); return []any{x, y, z} }, "ConstOperand", a, b)
			add(func() any { return Generic(flag(a), flag(b)) }, "Generic", a, b)
			add(func() any { return Cond(a, b) }, "Cond", a, b)
			add(func() any { return Closure(a, b) }, "Closure", a, b)
			for _, c := range bools {
				c := c
				add(func() any { return Chain(a, b, c) }, "Chain", a, b, c)
				add(func() any { return Mixed(a, b, c) }, "Mixed", a, b, c)
				add(func() any { return Group(a, b, c) }, "Group", a, b, c)
			}
		}
	}
	for a := 0; a < 3; a++ {
		for b := 0; b < 3; b++ {
			a, b := a, b
			add(func() any { return Untyped(a, b) }, "Untyped", a, b)
			add(func() any { return pair(GenericMixed(flag(b > 0), a), GenericUntyped[flag](a)) }, "GenericMixed", a, b)
			add(func() any { return Shadow(a, b) }, "Shadow", a, b)
			add(func() any { return NamedNot(a, b) }, "NamedNot", a, b)
			add(func() any { return NamedAssign(a, b) }, "NamedAssign", a, b)
			for _, f := range bools {
				f := flag(f)
				add(func() any { return pair(NamedMixed(f, a, b)) }, "NamedMixed", f, a, b)
				add(func() any { return Switch(f, a, b) }, "Switch", f, a, b)
			}
			for c := 0; c < 3; c++ {
				c := c
				add(func() any { return Compare(a, b, b, c) }, "Compare", a, b, c)
				add(func() any { return Sum(a, b, c) }, "Sum", a, b, c)
				add(func() any { return NamedResult(a, b, c) }, "NamedResult", a, b, c)
			}
		}
	}
	return out
}

// Report returns one line for each case whose name starts with prefix.
func Report(prefix string) string {
	out := ""
	for _, c := range Cases() {
		if strings.HasPrefix(c.Name, prefix) {
			out += c.Name + ": " + run(c.Run) + "\n"
		}
	}
	return out
}

func run(f func() any) (s string) {
	Trace = ""
	defer func() {
		if r := recover(); r != nil {
			s = fmt.Sprintf("panic %v after %s", r, Trace)
		}
	}()
	v := f()
	return fmt.Sprintf("%#v after %s", v, Trace)
}
`

// isLogic reports whether m is a mutant of LOR or NOT.
func isLogic(m Mutant) bool {
	return m.Mutator == mutators.LORName || m.Mutator == mutators.NotName
}

// TestInstrumentLogicWraps checks how logical operators and ! are wrapped: in which order wraps of
// the same range nest, and that a result is turned back into an untyped bool only if it was one.
func TestInstrumentLogicWraps(t *testing.T) {
	const src = `package p

type flag bool

func F(a, b, c bool, x, y int, f flag) {
	_ = a && b && c
	_ = !(!a)
	_ = x < y && !b
	_ = f || x < y
	var _ flag = !(x < y)
	if a || b {
	}
}

func G(a, b bool) bool { return a && b }
`
	dir := t.TempDir()
	in, err := New([]*Package{checkPkg(t, dir, src)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := writeSites(t, in, dir, nil)
	for _, want := range []string{
		// The left operand of the outer && is the whole inner one.
		"_ = _gomutator_logic(4, (0 == 0), _gomutator_left(4, _gomutator_logic(5, (0 == 0), _gomutator_left(5, a) && _gomutator_flip(5, b))) && _gomutator_flip(4, c)) }",
		"_ = !_gomutator_not(6, (!_gomutator_not(7, a))) }",
		// The operand is outside, the comparison inside.
		"_ = _gomutator_logic(8, (0 == 0), (_gomutator_left(8, _gomutator_cmp(9, 0, x , y)) == (0 == 0)) && _gomutator_flip(8, !_gomutator_not(14, b))) }",
		// With an operand of a named type, the result has that type too.
		"_ = _gomutator_logic(15, (0 != 0), _gomutator_left(15, f) || (_gomutator_flip(15, (_gomutator_cmp(16, 0, x , y) == (0 == 0))) == (0 == 0))) }",
		"var _ flag = !(_gomutator_not(21, ((_gomutator_cmp(22, 0, x , y) == (0 == 0)))) == (0 == 0))\n",
		// The if condition and the return result are outside.
		"if _gomutator_cond(27, _gomutator_logic(29, (0 != 0), _gomutator_left(29, a) || _gomutator_flip(29, b))) {",
		"return _gomutator_zero[bool](30, _gomutator_logic(31, (0 == 0), _gomutator_left(31, a) && _gomutator_flip(31, b))) }",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the transformed source does not contain %q:\n%s", want, got)
		}
	}
	// The mutants are at the operators, and their lines are those of the whole expression.
	for _, m := range in.Mutants {
		if isLogic(m) && (m.Equivalent || m.End.Offset-m.Pos.Offset != len(m.Original) || src[m.Pos.Offset:m.End.Offset] != m.Original) {
			t.Errorf("mutant %+v does not cover its operator", m)
		}
	}
}

// writeSites embeds the sites for which include returns true, checks that the result type-checks and
// has the same number of lines, and returns the transformed source of dir/p.go.
func writeSites(t *testing.T, in *Instrumenter, dir string, include func(*Site) bool) string {
	t.Helper()
	out, err := in.Write(t.TempDir(), include)
	if err != nil {
		t.Fatal(err)
	}
	orig, err := os.ReadFile(filepath.Join(dir, "p.go"))
	if err != nil {
		t.Fatal(err)
	}
	got := orig
	if dst := out.Overlay[filepath.Join(dir, "p.go")]; dst != "" {
		if got, err = os.ReadFile(dst); err != nil {
			t.Fatal(err)
		}
	}
	rt, err := os.ReadFile(out.Overlay[filepath.Join(dir, RuntimeFileName)])
	if err != nil {
		t.Fatal(err)
	}
	typeCheck(t, map[string][]byte{"p.go": got, RuntimeFileName: rt})
	if strings.Count(string(got), "\n") != strings.Count(string(orig), "\n") {
		t.Errorf("the number of lines changed:\n%s", got)
	}
	return string(got)
}

// TestInstrumentLogicSubsets checks that logicSrc type-checks whichever sites are embedded: those of
// one mutator, one site alone, and all but one. When a build fails, the runner leaves out sites one
// by one, so a wrap must not rely on the wraps around it.
func TestInstrumentLogicSubsets(t *testing.T) {
	dir := t.TempDir()
	p := checkPkg(t, dir, logicSrc)
	for _, names := range [][]string{nil, {mutators.LORName}, {mutators.NotName}, {mutators.LORName, mutators.NotName, mutators.RORName}} {
		in, err := New([]*Package{p}, Options{Mutators: names})
		if err != nil {
			t.Fatal(err)
		}
		writeSites(t, in, dir, nil)
	}
	in, err := New([]*Package{p}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range in.Sites {
		if m := s.Mutants[0]; isLogic(m) {
			t.Run(fmt.Sprintf("%d:%d", m.Pos.Line, m.Pos.Column), func(t *testing.T) {
				t.Parallel()
				writeSites(t, in, dir, func(o *Site) bool { return o == s })
				writeSites(t, in, dir, func(o *Site) bool { return o != s })
			})
		}
	}
}

// logicBinary builds a program with the instrumented logicSrc (all mutators), the original, and a copy
// of it for each mutant of LOR and NOT, in which the operator is really replaced (replaced). Called
// with "switch", "original", or the ID of the mutant, and a prefix, it prints Report(prefix) of that one.
func logicBinary(t *testing.T) (bin string, in *Instrumenter) {
	t.Helper()
	if testing.Short() {
		t.Skip("uses go build")
	}
	dir := t.TempDir()
	write := func(name, src string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pdir := filepath.Join(dir, "p")
	write("p/p.go", logicSrc)
	p := checkPkg(t, pdir, logicSrc)
	in, err := New([]*Package{p}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	out, err := in.Write(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	write("original/p.go", logicSrc)
	imports := "\toriginal \"example.com/logic/original\"\n\t\"example.com/logic/p\"\n"
	entries := "\t\"original\": original.Report,\n\t\"switch\": p.Report,\n"
	for _, m := range in.Mutants {
		if !isLogic(m) {
			continue
		}
		name := fmt.Sprintf("m%d", m.ID)
		write(name+"/p.go", replaced(p, m))
		imports += fmt.Sprintf("\t%s \"example.com/logic/%s\"\n", name, name)
		entries += fmt.Sprintf("\t\"%d\": %s.Report,\n", m.ID, name)
	}
	write("go.mod", "module example.com/logic\n\ngo 1.18\n")
	write("main.go", "package main\n\nimport (\n\t\"fmt\"\n\t\"os\"\n\n"+imports+")\n\nvar reports = map[string]func(string) string{\n"+entries+
		"}\n\nfunc main() { fmt.Print(reports[os.Args[1]](os.Args[2])) }\n")
	overlay := filepath.Join(t.TempDir(), "overlay.json")
	if err := WriteOverlay(overlay, out.Overlay); err != nil {
		t.Fatal(err)
	}
	bin = filepath.Join(dir, "gm_logic.exe")
	build := exec.Command("go", "build", "-overlay", overlay, "-o", bin, ".")
	build.Dir = dir
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, b)
	}
	return bin, in
}

// replaced returns logicSrc with the operator of m, a mutant of LOR or NOT, replaced in the source. A
// logical expression gets parentheses, because the replacement must not change what its operands are:
// in a && b && c, replacing the first operator gives (a || b) && c.
func replaced(p *Package, m Mutant) string {
	if m.Mutator == mutators.NotName {
		return logicSrc[:m.Pos.Offset] + logicSrc[m.End.Offset:]
	}
	off := func(pos token.Pos) int { return p.Fset.Position(pos).Offset }
	var out string
	ast.Inspect(p.Files[0], func(n ast.Node) bool {
		if e, ok := n.(*ast.BinaryExpr); ok && off(e.OpPos) == m.Pos.Offset {
			start, end := off(e.Pos()), off(e.End())
			out = logicSrc[:start] + "(" + logicSrc[start:m.Pos.Offset] + m.Replacement + logicSrc[m.End.Offset:end] + ")" + logicSrc[end:]
		}
		return true
	})
	return out
}

// runLogic runs the program of logicBinary with env added to the environment.
func runLogic(t *testing.T, bin, which, prefix string, env ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, which, prefix)
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GOMUTATOR_") }), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s %v: %v\n%s", which, prefix, env, err, out)
	}
	return string(out)
}

// diffLines returns the lines in which got and want differ.
func diffLines(got, want string) string {
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	var out []string
	for i := range max(len(g), len(w)) {
		var a, b string
		if i < len(g) {
			a = g[i]
		}
		if i < len(w) {
			b = w[i]
		}
		if a != b {
			out = append(out, fmt.Sprintf(" got %s\nwant %s", a, b))
		}
	}
	return strings.Join(out, "\n")
}

// TestLogic runs the checks that need the program of logicBinary.
func TestLogic(t *testing.T) {
	bin, in := logicBinary(t)
	t.Run("behavior", func(t *testing.T) { testLogicBehavior(t, bin, in) })
	t.Run("infection", func(t *testing.T) { testLogicInfection(t, bin, in) })
}

// testLogicBehavior checks that a mutant of LOR or NOT behaves exactly like the source with the
// operator replaced: the results and their types, which operands are evaluated and in which order,
// and the panics, also those of an operand that only the original or only the mutant evaluates. With
// no mutant active, with a mutant that is not in the package, and while recording, it checks the
// same against the original.
func testLogicBehavior(t *testing.T, bin string, in *Instrumenter) {
	orig := runLogic(t, bin, "original", "")
	if d := diffLines(runLogic(t, bin, "switch", ""), orig); d != "" {
		t.Errorf("no mutant active:\n%s", d)
	}
	for _, want := range []string{
		"ConstAnd[]: false after \n", "ConstOr[]: true after \n", "CallAnd[false]: false after a\n", "CallOr[true]: true after a\n",
		"CallAnd[true]: panic called after a\n", "NilAnd[2]: false after \n", "NilOr[2]: true after \n", "Index[2]: false after \n",
		"And[false true]: false after a\n", "And[true true]: true after ab\n", "Or[true false]: true after a\n", "Or[false false]: false after ab\n",
		"NamedResult[0 1 2]: true after \n", "NamedVar[true false]: true after fg\n",
	} {
		if !strings.Contains(orig, want) {
			t.Errorf("the output of the original does not contain %q", want)
		}
	}
	if d := diffLines(runLogic(t, bin, "switch", "", EnvActive+"=99999"), orig); d != "" {
		t.Errorf("mutant of another package:\n%s", d)
	}
	if d := diffLines(runLogic(t, bin, "switch", "", EnvRecord+"="+filepath.Join(t.TempDir(), "rec")), orig); d != "" {
		t.Errorf("recording:\n%s", d)
	}
	n := map[string]int{}
	for _, m := range in.Mutants {
		if !isLogic(m) {
			continue
		}
		n[m.Mutator]++
		id := strconv.Itoa(m.ID)
		want := runLogic(t, bin, id, "")
		if d := diffLines(runLogic(t, bin, "switch", "", EnvActive+"="+id), want); d != "" {
			t.Errorf("line %d, %s %s → %s:\n%s", m.Pos.Line, m.Mutator, m.Original, m.Replacement, d)
		}
		if want == orig {
			t.Errorf("line %d, %s: the replacement changes nothing for any input", m.Pos.Line, m.Mutator)
		}
	}
	if n[mutators.LORName] < 25 || n[mutators.NotName] < 15 {
		t.Errorf("too few mutants: %v", n)
	}
}

// testLogicInfection checks which mutants of LOR and NOT each input infects. Only one of the original
// and a mutant of LOR evaluates the right operand. So if the left one decides the result, the mutant
// counts as infected, and if evaluating the right one can make a difference, it always does. An
// operand in see counts as such, because see is a function.
func testLogicInfection(t *testing.T, bin string, in *Instrumenter) {
	byID := map[int]Mutant{}
	for _, m := range in.Mutants {
		byID[m.ID] = m
	}
	for _, tt := range []struct{ name, want string }{
		// Evaluating the right operand makes no difference.
		{"PureAnd[true true]", ""},
		{"PureAnd[true false]", "&&"},
		{"PureAnd[false true]", "&&"},
		{"PureAnd[false false]", "&&"},
		{"PureOr[false false]", ""},
		{"PureOr[false true]", "||"},
		{"PureOr[true false]", "||"},
		{"PureOr[true true]", "||"},
		{"NamedResult[0 1 2]", ""},
		{"NamedResult[0 2 1]", "&&"},
		{"Compare[0 1 1]", ""},
		{"Compare[1 0 0]", "&&"},
		// The right operand is a call, whatever it returns.
		{"And[true true]", "&&"},
		{"And[true false]", "&&"},
		{"And[false true]", "&&"},
		{"Or[false false]", "||"},
		{"Or[false true]", "||"},
		{"Or[true true]", "||"},
		// The right operand panics.
		{"CallAnd[true]", "&&"},
		{"CallOr[false]", "||"},
		// The right operand is not evaluated, but the mutant evaluates it.
		{"ConstAnd[]", "&&"},
		{"ConstOr[]", "||"},
		{"CallAnd[false]", "&&"},
		{"CallOr[true]", "||"},
		{"NilAnd[2]", "&&"},
		{"NilOr[2]", "||"},
		// The right operand could panic for other inputs. The result is the same.
		{"NilAnd[1]", "&&"},
		{"NilOr[0]", "||"},
		{"Index[0]", "&&"},
		{"Not[true]", "!"},
		{"Not[false]", "!"},
		{"NotNot[true]", "! ! ! !"},
		{"NotAnd[true true]", "! &&"},
		{"NotEach[false false]", "&& ! !"},
		{"NotEach[true false]", "&& !"}, // the right ! is not reached
		{"Chain[true true true]", "&& &&"},
		{"Chain[false true true]", "&& &&"},
		{"Mixed[false true true]", "|| &&"},
		{"Mixed[true false false]", "||"}, // the && is not reached
	} {
		rec := filepath.Join(t.TempDir(), "rec")
		if out := runLogic(t, bin, "switch", tt.name, EnvRecord+"="+rec); strings.Count(out, "\n") != 1 {
			t.Fatalf("%s selects %q, want one case", tt.name, out)
		}
		b, err := os.ReadFile(rec)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		var ids []int
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if line == "" || strings.HasPrefix(line, "hit ") {
				continue
			}
			id, err := strconv.Atoi(line)
			if err != nil {
				t.Fatalf("unexpected line %q", line)
			}
			if isLogic(byID[id]) {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		var got []string
		for _, id := range ids {
			got = append(got, byID[id].Original)
		}
		if g := strings.Join(got, " "); g != tt.want {
			t.Errorf("%s infects %q, want %q", tt.name, g, tt.want)
		}
	}
}

// TestIgnoreLogic checks the targets of directives for LOR, whose replacement and original can be
// selected, and for NOT, which has only one replacement.
func TestIgnoreLogic(t *testing.T) {
	const src = `package p

func use(...bool) {}

func F(a, b, c bool) {
	use(a && b || c)  //gomutator:ignore LOR:&&→|| pair
	use(a && b || c)  //gomutator:ignore LOR:||->&& ascii
	use(a && b, !c)   //gomutator:ignore lor:|| replacement
	use(!a || !b)     //gomutator:ignore NOT all of the line
	use(a && b, !c)   //gomutator:ignore LOR,NOT both
	use(a && b && !c) //gomutator:ignore LOR:&&→* every replacement
	use(a && b || c)  //gomutator:ignore LOR:|| mixed up
	use(a && b)       //gomutator:ignore LOR:&&→&& wrong
	use(!a)           //gomutator:ignore NOT:deleted wrong
	use(a && b)       //gomutator:ignore LOR:& wrong
}
`
	in, err := New([]*Package{checkPkg(t, t.TempDir(), src)}, Options{Mutators: []string{mutators.LORName, mutators.NotName}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"6:LOR:&&→||":      "pair",
		"7:LOR:||→&&":      "ascii",
		"8:LOR:&&→||":      "replacement",
		"9:NOT:!→deleted":  "all of the line",
		"10:LOR:&&→||":     "both",
		"10:NOT:!→deleted": "both",
		"11:LOR:&&→||":     "every replacement",
		"12:LOR:&&→||":     "mixed up",
	}
	if got := ignoredOf(in); !maps.Equal(got, want) {
		t.Errorf("ignored = %v, want %v", got, want)
	}
	if len(in.Ignored) != 10 { // the directives on lines 9 and 11 apply to two mutants each
		t.Errorf("%d mutants ignored, want 10", len(in.Ignored))
	}
	wantNotes := []string{
		"13: //gomutator:ignore: invalid LOR pair: &&→&& (&&→|| ||→&& are the valid pairs)",
		"14: //gomutator:ignore: NOT has only one replacement, so none can be selected: NOT:deleted",
		"15: //gomutator:ignore: invalid LOR replacement: & (choose from && ||;",
		"12: //gomutator:ignore LOR:|| ignores the mutant whose replacement is || (&& → ||) and does not ignore the mutant whose original is ||, || → && (the replacement is the right-hand side of →; to ignore mutants whose original is ||, write LOR:||→&&;",
	}
	if len(in.Notices) != len(wantNotes) {
		t.Fatalf("notices = %v, want %d", in.Notices, len(wantNotes))
	}
	for i, n := range in.Notices {
		if got := fmt.Sprintf("%d: %s", n.Pos.Line, n.Msg); !strings.HasPrefix(got, wantNotes[i]) {
			t.Errorf("notice %d = %q, want it to start with %q", i, got, wantNotes[i])
		}
	}
}

// TestLogicPairs checks that the pairs that a directive can select are those that LOR creates.
func TestLogicPairs(t *testing.T) {
	want := [][2]string{{token.LAND.String(), token.LOR.String()}, {token.LOR.String(), token.LAND.String()}}
	if got := pairs[mutators.LORName]; !slices.Equal(got, want) {
		t.Errorf("pairs = %q, want %q", got, want)
	}
}
