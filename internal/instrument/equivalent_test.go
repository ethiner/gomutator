package instrument

import (
	_ "embed"
	"fmt"
	"go/constant"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ethiner/gomutator/internal/mutators"
)

// equivalentOps holds, for each comparison operator, the replacement that TestEquivalent expects to
// be equivalent if the constant that the other operand is never less than (0 for a length, "" for
// a string) is on the right, or on the left.
var equivalentOps = map[string][2]string{
	"<=": {"==", ""}, "==": {"<=", ">="}, ">": {"!=", ""}, "!=": {">", "<"},
	"<": {"", "!="}, ">=": {"", "=="},
}

// constantCases returns the comparisons of a length and 0 and of a string and "" with every operator
// and the constant on either side, as lines of the program of TestEquivalent. They are called with
// values of length 0 and 1, for which every other replacement gives another result.
func constantCases() string {
	var b strings.Builder
	for _, op := range mutators.Comparisons {
		for _, v := range [][2]string{{"len(s)", "0"}, {`t`, `""`}} {
			for side, expr := range []string{v[0] + op.String() + v[1], v[1] + op.String() + v[0]} {
				eq := equivalentOps[op.String()][side]
				if eq == "" {
					eq = "none"
				}
				fmt.Fprintf(&b, "func init() { add(`%s`, func(s []int, t string) any { return %s }) } // equivalent: %s; differ: rest\n", expr, expr, eq)
			}
		}
	}
	return b.String()
}

// equivalentSrc is a program that prints the result of each function given to add, for a few values.
// A line with a comment "equivalent:" has one comparison, and the comment lists its replacements that
// are to be marked, or none. After "differ:", it lists replacements that change the output (rest
// for all others), so that leaving out the condition that keeps them from being marked would be an
// error.
const equivalentSrc = `package main

import (
	"fmt"
	"os"
)

type entry struct {
	name string
	f    func(s []int, t string) any
}

var entries []entry

func add(name string, f func(s []int, t string) any) { entries = append(entries, entry{name, f}) }

func main() {
	for _, e := range entries {
		fmt.Fprint(os.Stdout, e.name)
		for _, n := range []int{0, 1, 4} {
			fmt.Fprint(os.Stdout, " ", e.f([]int{1, 2, 3, 4}[:n], "abcd"[:n]))
		}
		fmt.Fprintln(os.Stdout)
	}
}

const zero, none = 0, ""

type (
	list []int
	name string
)

// Len returns what no length can be.
func (l list) Len() int { return len(l) - 1 }

func lenOf[S ~[]int](s S) bool {
	return len(s) > 0 // equivalent: !=; differ: rest
}

// Constants and lengths in other forms.
func init() {
	add("cap", func(s []int, t string) any {
		return cap(s[:len(s):len(s)]) <= 0 // equivalent: ==; differ: rest
	})
	add("named constant", func(s []int, t string) any {
		return (len)(s) > (zero) // equivalent: !=; differ: rest
	})
	add("named string", func(s []int, t string) any {
		return name(t) != none // equivalent: >; differ: rest
	})
	add("type parameter", func(s []int, t string) any { return lenOf(s) })
	add("channel", func(s []int, t string) any {
		c := make(chan int, 1)
		if t != "" { // equivalent: >
			c <- 1
		}
		return len(c) == 0 // equivalent: <=; differ: rest
	})
	add("side effect", func(s []int, t string) any {
		calls := 0
		next := func() []int { calls++; return s[:calls-1] }
		if len(s) > 1 { // equivalent: none; differ: !=
			next()
		}
		r := len(next()) > 0 // equivalent: !=; differ: < <= ==
		return fmt.Sprint(r, calls)
	})
	add("method", func(s []int, t string) any {
		return list(s).Len() > 0 // equivalent: none; differ: rest
	})
	add("other function", func(s []int, t string) any {
		len := func(s []int) int { return len(s) - 1 }
		return len(s) > 0 // equivalent: none; differ: rest
	})
	add("variable", func(s []int, t string) any {
		n := len(s) - 1
		return n > 0 // equivalent: none; differ: rest
	})
	add("other number", func(s []int, t string) any {
		return len(s) > 1 // equivalent: none; differ: != < <= ==
	})
	add("other string", func(s []int, t string) any {
		return t > "a" // equivalent: none; differ: != < <= ==
	})
	add("two strings", func(s []int, t string) any {
		return t > string(make([]byte, len(s))) // equivalent: none; differ: < <= ==
	})
}
`

// boundCases returns comparisons of integers with the least and the greatest value of their type, on
// either side, as lines of the program of TestEquivalent. They are called with these values, their
// neighbors, and 1. The smallest types get every operator, and the others only two, which is enough to
// tell whether the bounds are the right ones.
func boundCases() string {
	var b strings.Builder
	line := func(typ, least, greatest, bound, op string, side int, eq, differ string) {
		expr := "x " + op + " " + bound
		if side == 1 {
			expr = bound + " " + op + " x"
		}
		if eq == "" {
			eq = "none"
		}
		fmt.Fprintf(&b, "func init() { add(`%s: %s`, func() any { return each(func(x %s) any { return %s }, %s, %s+1, 1, %s-1, %s) }) } // equivalent: %s%s\n",
			typ, expr, typ, expr, least, least, greatest, greatest, eq, differ)
	}
	ops := func(typ string) []string {
		if typ == "int8" || typ == "uint8" {
			return []string{"<", "<=", ">", ">=", "==", "!="}
		}
		return []string{">", "=="}
	}
	for _, v := range [][3]string{
		{"int8", "-128", "127"}, {"int16", "math.MinInt16", "math.MaxInt16"}, {"int32", "math.MinInt32", "math.MaxInt32"}, {"int64", "math.MinInt64", "math.MaxInt64"},
		{"uint8", "0", "255"}, {"uint16", "0", "math.MaxUint16"}, {"uint32", "0", "math.MaxUint32"}, {"uint64", "0", "math.MaxUint64"},
		{"rune", "math.MinInt32", "math.MaxInt32"}, {"byte", "0", "0xff"}, {"small", "smallest", "127"}, {"code", "0", "anyCode"},
	} {
		for _, op := range ops(v[0]) {
			for side := range 2 {
				line(v[0], v[1], v[2], v[1], op, side, equivalentOps[op][side], "; differ: rest")
				// What is known of the greatest value on the right is what is known of the least on the left.
				line(v[0], v[1], v[2], v[2], op, side, equivalentOps[op][1-side], "; differ: rest")
			}
		}
	}
	// The sizes of these types depend on the platform, so only the least value of the unsigned ones counts.
	for _, v := range [][3]string{{"uint", "0", "math.MaxUint"}, {"uintptr", "0", "^uintptr(0)"}, {"word", "0", "math.MaxUint"}, {"int", "math.MinInt", "math.MaxInt"}} {
		for _, op := range ops(v[0]) {
			for side := range 2 {
				line(v[0], v[1], v[2], v[2], op, side, "", "")
				if v[0] == "int" {
					line(v[0], v[1], v[2], v[1], op, side, "", "")
				} else {
					line(v[0], v[1], v[2], v[1], op, side, equivalentOps[op][side], "; differ: rest")
				}
			}
		}
	}
	return b.String()
}

// stmtCases returns if statements that clamp an integer, with every operator and on either side, and
// loops that count, with either operator, as lines of the program of TestEquivalent. Some have parentheses
// that gofmt would remove.
func stmtCases() string {
	var b strings.Builder
	for _, op := range [][2]string{{"<", "<="}, {"<=", "<"}, {">", ">="}, {">=", ">"}, {"==", "false"}, {"!=", "true"}} {
		for _, cond := range []string{"x " + op[0] + " c", "c " + op[0] + " x", "((x) " + op[0] + " (c))"} {
			fmt.Fprintf(&b, `func init() { add("clamp %s", func() any { return pairs(func(x, c int) any {
	if %s { // equivalent: %s; differ: rest
		x = c
	}
	return x
}) }) }
`, cond, cond, op[1])
		}
	}
	for _, cond := range []string{"i < n", "n > i", "((i) < (n))", "(n > i)"} {
		fmt.Fprintf(&b, `func init() { add("count %s", func() any { return each(func(n uint8) any {
	for i := (uint8(0)); %s; (i)++ { // equivalent: !=; differ: rest
		tick()
	}
	return ticks
}, 0, 1, 255) }) }
`, cond, cond)
	}
	return b.String()
}

//go:embed testdata/equivalent/main.go
var ruleSrc string

// TestEquivalent checks which replacements of comparison operators and of conditions are marked as
// equivalent, and runs the program with each marked one active: its output has to be that of the
// original. The replacements listed after "differ:" have to change the output, which shows that the
// conditions for the mark are needed, and that the values that the program uses can tell the operators
// apart. Some conditions are only needed because of the race detector or of the platform. Those lines have
// no "differ:".
func TestEquivalent(t *testing.T) {
	for _, tc := range []struct {
		name, src string
		mutators  []string
	}{
		{"least constant", equivalentSrc + "\n" + constantCases(), rorOnly},
		{"rules", ruleSrc + "\n" + boundCases() + stmtCases(), []string{mutators.RORName, mutators.CondName}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testEquivalent(t, tc.src, tc.mutators)
		})
	}
}

func testEquivalent(t *testing.T, src string, use []string) {
	dir := t.TempDir()
	for name, s := range map[string]string{"go.mod": "module example.com/eq\n\ngo 1.23\n", "main.go": src} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pkgs, err := Load(dir, []string{"."})
	if err != nil {
		t.Fatal(err)
	}
	in, err := New(pkgs, Options{Mutators: use})
	if err != nil {
		t.Fatal(err)
	}
	// The expected marks and differences of each line, by line number.
	type line struct{ equivalent, differ []string }
	lines := map[int]line{}
	for i, l := range strings.Split(src, "\n") {
		_, comment, ok := strings.Cut(l, "// equivalent: ")
		if !ok {
			continue
		}
		eq, differ, _ := strings.Cut(comment, "; differ: ")
		lines[i+1] = line{strings.Fields(eq), strings.Fields(differ)}
	}
	marked := map[int][]string{}
	for _, m := range in.Mutants {
		if m.Equivalent {
			marked[m.Pos.Line] = append(marked[m.Pos.Line], m.Replacement)
		}
	}
	for n, l := range lines {
		want := l.equivalent
		if want[0] == "none" {
			want = nil
		}
		if !slices.Equal(marked[n], want) {
			t.Errorf("line %d: %q is marked, want %q: %s", n, marked[n], want, strings.Split(src, "\n")[n-1])
		}
		delete(marked, n)
	}
	for n, reps := range marked {
		t.Errorf("line %d, without a comment: %q is marked: %s", n, reps, strings.Split(src, "\n")[n-1])
	}
	if testing.Short() {
		t.Skip("running the program uses go build")
	}

	out := t.TempDir()
	res, err := in.Write(out, nil)
	if err != nil {
		t.Fatal(err)
	}
	overlay, bin := filepath.Join(out, "overlay.json"), filepath.Join(out, "gm_eq.exe")
	if err := WriteOverlay(overlay, res.Overlay); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-overlay", overlay, "-o", bin, ".")
	build.Dir = dir
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, b)
	}
	run := func(id int) string {
		cmd := exec.Command(bin)
		cmd.Env = append(os.Environ(), EnvActive+"="+strconv.Itoa(id))
		b, err := cmd.CombinedOutput()
		return fmt.Sprintf("%s\n%v", b, err)
	}
	original := run(-1)
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	ran := 0
	for _, m := range in.Mutants {
		l := lines[m.Pos.Line]
		differ := slices.Contains(l.differ, m.Replacement) || !m.Equivalent && slices.Contains(l.differ, "rest")
		if !m.Equivalent && !differ {
			continue
		}
		ran++
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			if got := run(m.ID); (got != original) != differ {
				t.Errorf("line %d, %s → %s: the output is another one: %v, want %v: %s", m.Pos.Line, m.Original, m.Replacement, got != original, differ, strings.Split(src, "\n")[m.Pos.Line-1])
			}
		})
	}
	wg.Wait()
	t.Logf("ran %d of %d mutants", ran, len(in.Mutants))
}

// TestIsZero: only the integer constant 0 is zero. constant.ToInt makes an unknown value of a constant
// that is not an integer, and the sign of an unknown value is 0 too.
func TestIsZero(t *testing.T) {
	for _, tc := range []struct {
		v    constant.Value
		want bool
	}{
		{constant.MakeInt64(0), true},
		{constant.MakeInt64(1), false},
		{constant.MakeInt64(-1), false},
		{constant.MakeFloat64(0), true},
		{constant.MakeFloat64(0.5), false},
		{constant.MakeFromLiteral("0i", token.IMAG, 0), true},
		{constant.MakeString(""), false},
		{constant.MakeBool(false), false},
		{constant.MakeUnknown(), false},
	} {
		if got := isZero(tc.v); got != tc.want {
			t.Errorf("isZero(%v) = %v, want %v", tc.v, got, tc.want)
		}
	}
}
