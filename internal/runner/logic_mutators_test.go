package runner

import (
	"context"
	"slices"
	"testing"
	"time"
)

// logicModule is a module with logical operators and !, in which some mutants survive.
var logicModule = map[string]string{
	"go.mod": "module example.com/logic\n\ngo 1.22\n",
	"a.go": `package logic

type flag bool

type node struct {
	next *node
	n    int
}

// Last relies on the right operand not being evaluated for nil.
func Last(p *node) bool { return p != nil && p.next == nil }

// Both is only tested with two equal operands.
func Both(a, b bool) bool { return a && b }

// State counts the calls of bump and drop.
var State int

func bump() bool { State++; return true }

func drop() bool { State++; return false }

func boom() bool { panic("boom") }

// AndBump, OrDrop, AndBoom, and AndIndex are only tested where the mutant gives the same result or
// the right operand panics. It does not evaluate the right operand.
func AndBump(a bool) bool { return a && bump() }

func OrDrop(a bool) bool { return a || drop() }

func AndBoom(a bool) bool { return a && boom() }

func AndIndex(a bool, s []bool) bool { return a && s[0] }

// Either is tested with one operand.
func Either(a, b bool) bool { return a || b }

// Negated is tested with both values.
func Negated(f flag) flag { return !f }

// Unchecked has a result that the test ignores.
func Unchecked(a int) flag { return !(a > 1) }

// Never is not reached.
func Never(a, b bool) bool { return !a || b }

// Guarded has a mutant that a directive ignores.
func Guarded(a, b bool) bool {
	return a && !b //gomutator:ignore LOR:&&→|| not tested
}
`,
	"a_test.go": `package logic

import (
	"testing"
	"time"
)

func TestLast(t *testing.T) {
	if Last(nil) || !Last(&node{}) || Last(&node{next: &node{}}) {
		t.Error("Last")
	}
}

// It is too slow to run for mutants that it does not infect.
func TestBoth(t *testing.T) {
	time.Sleep(600 * time.Millisecond)
	if !Both(true, true) {
		t.Error("Both")
	}
}

// The tests of the operands that are not evaluated by the mutant are too slow to run for mutants that
// they do not infect.
func TestAndBump(t *testing.T) {
	time.Sleep(600 * time.Millisecond)
	State = 0
	if !AndBump(true) || State != 1 {
		t.Error("AndBump")
	}
}

func TestOrDrop(t *testing.T) {
	time.Sleep(600 * time.Millisecond)
	State = 0
	if OrDrop(false) || State != 1 {
		t.Error("OrDrop")
	}
}

func TestAndBoom(t *testing.T) {
	time.Sleep(600 * time.Millisecond)
	defer func() {
		if recover() == nil {
			t.Error("AndBoom")
		}
	}()
	AndBoom(true)
}

func TestAndIndex(t *testing.T) {
	time.Sleep(600 * time.Millisecond)
	defer func() {
		if recover() == nil {
			t.Error("AndIndex")
		}
	}()
	AndIndex(true, nil)
}

func TestEither(t *testing.T) {
	if !Either(true, false) {
		t.Error("Either")
	}
}

func TestNegated(t *testing.T) {
	if Negated(true) || !Negated(false) {
		t.Error("Negated")
	}
	Unchecked(1)
}

func TestGuarded(t *testing.T) {
	if !Guarded(true, false) {
		t.Error("Guarded")
	}
}
`,
}

// TestRunLogic checks the verdicts of LOR and NOT with the real go command. A mutant that no test
// infects is not run with a slow test, but one that only skips the evaluation of the right operand
// is, and everything builds at the first attempt.
func TestRunLogic(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, logicModule)
	rep, err := Run(context.Background(), Config{Parallel: testParallel, Dir: dir, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Builds != 1 || rep.Count(CompileError) != 0 {
		t.Errorf("builds %d, CompileError %d; want 1 and 0", rep.Builds, rep.Count(CompileError))
	}
	checks := []struct {
		scope, mutator, original, replacement string
		want                                  Status
		uninfected                            bool
	}{
		{"Last", "LOR", "&&", "||", Killed, false}, // panics for nil
		{"Both", "LOR", "&&", "||", Survived, true},
		{"AndBump", "LOR", "&&", "||", Killed, false},
		{"OrDrop", "LOR", "||", "&&", Killed, false},
		{"AndBoom", "LOR", "&&", "||", Killed, false},
		{"AndIndex", "LOR", "&&", "||", Killed, false},
		{"Either", "LOR", "||", "&&", Killed, false},
		{"Negated", "NOT", "!", "deleted", Killed, false},
		{"Unchecked", "NOT", "!", "deleted", Survived, false},
		{"Never", "LOR", "||", "&&", NoCoverage, false},
		{"Never", "NOT", "!", "deleted", NoCoverage, false},
		{"Guarded", "LOR", "&&", "||", Ignored, false},
		{"Guarded", "NOT", "!", "deleted", Killed, false},
	}
	for _, c := range checks {
		got := find(rep.Results, c.scope, c.mutator, c.original, c.replacement)
		if len(got) != 1 {
			t.Errorf("%s %s: got %d mutants, want 1", c.scope, c.mutator, len(got))
			continue
		}
		if r := got[0]; r.Status != c.want || r.Uninfected != c.uninfected {
			t.Errorf("%s %s: %s (uninfected %v), want %s (%v)", c.scope, c.mutator, r.Status, r.Uninfected, c.want, c.uninfected)
		}
	}
	n := len(rep.Results) - len(slices.DeleteFunc(slices.Clone(rep.Results), func(r MutantResult) bool { return r.Mutator == "LOR" || r.Mutator == "NOT" }))
	if n != len(checks) {
		t.Errorf("%d mutants of LOR and NOT, want %d", n, len(checks))
	}
}
