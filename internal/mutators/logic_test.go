package mutators

import (
	"go/ast"
	"go/types"
	"slices"
	"testing"
)

func TestLogicTargets(t *testing.T) {
	f, info := check(t, `package p

type flag bool

const k = true && false // not a target: constant

const n = !true         // not a target: constant

func g[B ~bool](a, b, c bool, f flag, x, y B, i int) {
	_ = a && b && c     // targets: both operators
	_ = f || i > 0      // target: named bool type
	_ = x && !y         // targets: type parameter
	_ = !(!a)           // targets: both
	_ = a && true       // target: only one operand is constant
	_ = a || k && !k    // target: only ||; the rest is constant
	_ = i & ^i          // not a target: bitwise operation
	_ = -i              // not a target: arithmetic negation
	switch {
	case true || false: // not a target: constant
	case !k:            // not a target: constant
	case !a:            // target
	}
}
`)
	var got []string
	ast.Inspect(f, func(n ast.Node) bool {
		switch e := n.(type) {
		case *ast.BinaryExpr:
			if m, ok := LOR(e, info); ok {
				got = append(got, m.Mutator+" "+types.ExprString(e)+" "+m.Original.String()+" → "+m.Replacement.String())
			}
		case *ast.UnaryExpr:
			if NotTarget(e, info) {
				got = append(got, "NOT "+types.ExprString(e))
			}
		}
		return true
	})
	want := []string{"LOR a && b && c && → ||", "LOR a && b && → ||", "LOR f || i > 0 || → &&", "LOR x && !y && → ||", "NOT !y",
		"NOT !(!a)", "NOT !a", "LOR a && true && → ||", "LOR a || k && !k || → &&", "NOT !a"}
	if !slices.Equal(got, want) {
		t.Errorf("targets:\n got %q\nwant %q", got, want)
	}
}

func TestUntypedBool(t *testing.T) {
	f, info := check(t, `package p

import "unicode"

type flag bool

const untyped = true

const typed flag = true

var _ = unicode.MaxRune

func h() bool { return true }

func g(a bool, f flag, i int) {
	_ = []flag{i > 0, i == 0, !(i > 0), i > 0 && i < 9, true, untyped, untyped || i > 0} // untyped, although recorded as flag
	_ = []flag{f, !f, f && i > 0, i > 0 || f, typed, typed && i > 0, flag(a), (f)}
	_ = []bool{a, !a, a && i > 0, h(), bool(f)}
}
`)
	var got [][]bool
	ast.Inspect(f, func(n ast.Node) bool {
		if cl, ok := n.(*ast.CompositeLit); ok {
			var l []bool
			for _, e := range cl.Elts {
				l = append(l, UntypedBool(e, info))
			}
			got = append(got, l)
		}
		return true
	})
	for i, want := range []bool{true, false, false} {
		if slices.Contains(got[i], !want) {
			t.Errorf("list %d: UntypedBool = %v, want all %v", i, got[i], want)
		}
	}
}

func TestSkippable(t *testing.T) {
	f, info := check(t, `package p

import "unicode"

type inner struct{ n int }

type outer struct {
	inner
	in  inner
	ptr *inner
}

type dynamic struct{ v any }

type embedded struct{ *inner }

type box[T any] struct{ v T }

const zero = 0

var global int

func call() bool { return true }

func num() int { return 0 }

func (inner) method() bool { return true }

func g[T comparable, N ~int](a, b bool, i, j int, x float64, s string, o outer, p, q *outer, e embedded, sl []int, m map[string]bool,
	arr [3]int, ap *[3]int, ch chan bool, e1, e2 any, err error, fn func() bool, t1, t2 T, n N, bx box[int], d1, d2 dynamic) {
	_ = []any{ // skippable
		a, !a, (a), true, a && b, a || !b, i > 0, i+j*2 > -i, i&^j == ^i, x < 1, s == "", s < "b", a == b,
		zero, global, global > zero, unicode.MaxRune, o.in.n, o.n, bx.v, o == o, o.in == o.inner,
		p == nil, nil != err, fn == nil, sl == nil, m != nil, e1 == nil, p == q, len(sl) > i, cap(sl), len(m), len(s),
		len(ap), float64(i) < x, string(s), int64(i), o.ptr == nil, arr == arr,
	}
	_ = []any{ // not skippable
		call(), a && call(), !call(), fn(), o.in.method(), func() bool { return a }(), <-ch, !<-ch, a || <-ch,
		p.in, p.n > 0, o.ptr.n, e.n, *ap, sl[0], arr[i], ap[i], m[s], sl[1:], s[i], s[:i],
		i / j, i % 2, i << j, i >> j, e1.(bool), e1 == e2, err == e1, e1 == i, d1 == d2, o == *p, t1 == t2,
		append(sl, 1), &p.in, [2]int(sl), len(sl[1:]), float64(num()), (call()), box[int]{num()}.v, inner.method(o.in),
	}
}
`)
	var got [][]string
	ast.Inspect(f, func(n ast.Node) bool {
		cl, ok := n.(*ast.CompositeLit)
		if !ok || types.ExprString(cl.Type) != "[]any" {
			return true
		}
		var wrong []string
		for _, e := range cl.Elts {
			if Skippable(e, info) != (len(got) == 0) {
				wrong = append(wrong, types.ExprString(e))
			}
		}
		got = append(got, wrong)
		return false
	})
	if len(got) != 2 || len(got[0]) > 0 || len(got[1]) > 0 {
		t.Errorf("wrong results for (skippable, not skippable): %q", got)
	}
}
