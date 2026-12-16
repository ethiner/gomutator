package instrument

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ethiner/gomutator/internal/mutators"
)

// checkFiles writes files (file name to content) to dir and type-checks them as the package
// example.com/p.
func checkFiles(t *testing.T, dir string, files map[string]string) *Package {
	t.Helper()
	fset := token.NewFileSet()
	var asts []*ast.File
	for _, name := range slices.Sorted(maps.Keys(files)) {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(files[name]), 0o644); err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		asts = append(asts, f)
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}}
	tp, err := (&types.Config{Importer: importer.ForCompiler(fset, "source", nil)}).Check("example.com/p", fset, asts, info)
	if err != nil {
		t.Fatal(err)
	}
	return &Package{PkgPath: "example.com/p", Name: "p", Dir: dir, Fset: fset, Files: asts, Types: tp, Info: info}
}

// skipCallsSrc is a source with calls that STMT does not delete (the default --skip-calls) and
// calls that it does.
const skipCallsSrc = `package p

import (
	"fmt"
	"log"
	"log/slog"
	"os"
)

func F(l *log.Logger, s *slog.Logger, n *int) {
	fmt.Println("a")
	log.Printf("b")
	l.Println("c")
	s.Info("d")
	fmt.Fprintln(os.Stderr, "e")
	*n++
	//gomutator:ignore STMT the directive wins
	slog.Info("f")
}
`

func stmtLines(ms []Mutant) []int {
	var lines []int
	for _, m := range ms {
		if m.Mutator == mutators.StmtName {
			lines = append(lines, m.Pos.Line)
		}
	}
	return lines
}

// skippedCalls maps lines to callees for the mutants in ignored that --skip-calls skipped (those
// with a Call).
func skippedCalls(ignored []IgnoredMutant) map[int]string {
	out := map[int]string{}
	for _, m := range ignored {
		if m.Call != "" {
			out[m.Pos.Line] = m.Call
		}
	}
	return out
}

// TestSkipCalls checks that call statements matching SkipCall are not evaluated by STMT but put in
// Ignored with their callee, and that the IDs of other mutants do not change (only their number was
// counted, so json and other formats did not show them). A call that a directive applies to counts
// as ignored by the directive (no Call), and there is no warning about a directive that ignores
// nothing. A package where calls were only skipped is not Filtered (its results are not merged into
// the cache).
func TestSkipCalls(t *testing.T) {
	dir := t.TempDir()
	p := checkFiles(t, dir, map[string]string{"p.go": skipCallsSrc})
	all, err := New([]*Package{p}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got := stmtLines(all.Mutants); !slices.Equal(got, []int{11, 12, 13, 14, 15, 16}) {
		t.Fatalf("STMT lines without skipping = %v", got)
	}
	m, err := mutators.NewCallMatcher(mutators.DefaultSkipCalls)
	if err != nil {
		t.Fatal(err)
	}
	in, err := New([]*Package{p}, Options{SkipCall: m.Match})
	if err != nil {
		t.Fatal(err)
	}
	if got := stmtLines(in.Mutants); !slices.Equal(got, []int{11, 15, 16}) {
		t.Errorf("STMT lines = %v, want [11 15 16] (Println, Fprintln and *n++)", got)
	}
	want := map[int]string{12: "log.Printf", 13: "log.Logger.Println", 14: "log/slog.Logger.Info"}
	if got := skippedCalls(in.Ignored); !maps.Equal(got, want) {
		t.Errorf("skipped calls = %v, want %v", got, want)
	}
	var annotated []int
	for _, m := range in.Ignored {
		if m.Call == "" {
			annotated = append(annotated, m.Pos.Line)
		}
	}
	if !slices.Equal(annotated, []int{18}) || len(in.Notices) != 0 {
		t.Errorf("lines ignored by directives = %v, notices = %v; want only line 18 and no notices", annotated, in.Notices)
	}
	// Skipped sites get IDs too, so the remaining mutants have the same IDs as without skipping.
	ids := map[string]int{}
	for _, m := range all.Mutants {
		ids[m.Key] = m.ID
	}
	for _, m := range in.Mutants {
		if ids[m.Key] != m.ID {
			t.Errorf("%s: ID = %d, but %d without skipping", m.Key, m.ID, ids[m.Key])
		}
	}
	// Skipped sites are not embedded.
	for _, s := range in.Sites {
		if l := s.Mutants[0].Pos.Line; s.Mutants[0].Mutator == mutators.StmtName && l >= 12 && l <= 14 {
			t.Errorf("the skipped statement on line %d is embedded", l)
		}
	}

	// A package without directives does not become Filtered just because calls were skipped.
	dir2 := t.TempDir()
	src := strings.Replace(skipCallsSrc, "\t//gomutator:ignore STMT the directive wins\n", "", 1)
	in, err = New([]*Package{checkFiles(t, dir2, map[string]string{"p.go": src})}, Options{SkipCall: m.Match})
	if err != nil {
		t.Fatal(err)
	}
	if got := skippedCalls(in.Ignored); in.Filtered["example.com/p"] || len(got) != 4 || len(in.Ignored) != 4 {
		t.Errorf("Filtered = %v, skipped calls = %v, %d ignored mutants; want false and 4 of both", in.Filtered, got, len(in.Ignored))
	}
}

// TestSkipFile checks that files matching SkipFile get no mutants, that directives in them are not
// read, and that the IDs of mutants in other files do not change. SkipFile is called with the
// absolute path of every file, including generated ones (so that patterns matching nothing can be
// reported).
func TestSkipFile(t *testing.T) {
	files := map[string]string{
		"a_gen.go": "package p\n\nfunc A(x int) bool { return x > 0 } //gomutator:ignore ROR\n",
		"b.go":     "package p\n\nfunc B(x int) bool { return x < 0 }\n",
		"c.go":     "// Code generated by hand. DO NOT EDIT.\n\npackage p\n\nfunc C(x int) bool { return x == 0 }\n",
	}
	dir := t.TempDir()
	p := checkFiles(t, dir, files)
	all, err := New([]*Package{p}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var called []string
	in, err := New([]*Package{p}, Options{SkipFile: func(path string) bool {
		called = append(called, path)
		return strings.HasSuffix(path, "_gen.go")
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(dir, "a_gen.go"), filepath.Join(dir, "b.go"), filepath.Join(dir, "c.go")}
	if !slices.Equal(called, want) {
		t.Errorf("paths passed to SkipFile = %q, want %q", called, want)
	}
	ids := map[string]int{}
	for _, m := range all.Mutants {
		ids[m.Key] = m.ID
	}
	if len(in.Mutants) == 0 {
		t.Fatal("no mutants")
	}
	for _, m := range in.Mutants {
		if filepath.Base(m.File) != "b.go" {
			t.Errorf("got a mutant in %s", m.File)
		}
		if ids[m.Key] != m.ID {
			t.Errorf("%s: ID = %d, but %d without the exclusion", m.Key, m.ID, ids[m.Key])
		}
	}
	for _, s := range in.Sites {
		if filepath.Base(s.File) != "b.go" {
			t.Errorf("a site in %s is embedded", s.File)
		}
	}
	if len(in.Notices) != 0 || len(in.Ignored) != 0 || in.Filtered["example.com/p"] {
		t.Errorf("notices = %v, ignored = %v, Filtered = %v; want none (directives in excluded files are not read)", in.Notices, in.Ignored, in.Filtered)
	}
	if len(all.Notices) != 1 {
		t.Errorf("notices without the exclusion = %v, want 1 for the directive without a reason", all.Notices)
	}
	// Mutants that would have been created in excluded files stay in Excluded (so that their number
	// can be reported). Directives are not read, so Excluded also has the mutants that a directive
	// ignores without the exclusion.
	var wantIDs []int
	for _, m := range append(slices.Clone(all.Mutants), ignoredOnly(all.Ignored)...) {
		if filepath.Base(m.File) == "a_gen.go" {
			wantIDs = append(wantIDs, m.ID)
		}
	}
	var gotIDs []int
	for _, m := range in.Excluded {
		gotIDs = append(gotIDs, m.ID)
	}
	slices.Sort(wantIDs)
	slices.Sort(gotIDs)
	if len(wantIDs) == 0 || !slices.Equal(gotIDs, wantIDs) {
		t.Errorf("IDs in Excluded = %v, want %v", gotIDs, wantIDs)
	}
}

// ignoredOnly returns just the Mutant of each ignored mutant.
func ignoredOnly(ignored []IgnoredMutant) []Mutant {
	var out []Mutant
	for _, m := range ignored {
		out = append(out, m.Mutant)
	}
	return out
}

// sideEffectSrc is a source with statements that call skipped callees (log and log/slog in the
// default --skip-calls), some with and some without something that can have side effects (a
// function call or a channel receive) in the receiver or argument expressions.
const sideEffectSrc = `package p

import (
	"log"
	"log/slog"
	"os"
	"sync/atomic"
	"unsafe"
)

type Queue struct{ items []int }

func (q *Queue) Pop() int { v := q.items[0]; q.items = q.items[1:]; return v }

func getLogger() *slog.Logger { return slog.Default() }

type T struct{ l *slog.Logger }

func G(q *Queue, ch chan int, f *os.File, c *atomic.Int64, b []byte, xs []int, m map[string]int, t *T) {
	log.Println("drop", q.Pop())
	log.Println(<-ch)
	log.Printf("%v", f.Close())
	slog.Info("n", "v", c.Add(1))
	getLogger().Info("x")
	slog.Default().Info("y")
	log.Println(func() int { return q.Pop() })
	log.Println(struct{ n int }{n: q.Pop()})
	log.Println(xs[q.Pop()])
	log.Println(len(xs), cap(xs), string(b), int64(len(b)), m["k"], xs[0], unsafe.Sizeof(b), min(1, 2))
	t.l.Info("z", "n", len(xs))
	(log.Println)("paren")
	log.Println(*f, -c.Load())
	log.Println(func() { ch <- 1 })
	slog.Info("v", "f", func() { xs[0]++ })
}
`

// TestSkipCallsSideEffects checks that a statement calling a skipped callee still gets an STMT
// mutant if its receiver or argument expressions contain a function call (other than type
// conversions and builtins without side effects, such as len) or a channel receive (mutations that
// also delete a state change that tests can observe had disappeared by default).
func TestSkipCallsSideEffects(t *testing.T) {
	p := checkFiles(t, t.TempDir(), map[string]string{"p.go": sideEffectSrc})
	m, err := mutators.NewCallMatcher([]string{"log.Print*", "log/slog.Info*", "log/slog.Logger.*"})
	if err != nil {
		t.Fatal(err)
	}
	in, err := New([]*Package{p}, Options{SkipCall: m.Match})
	if err != nil {
		t.Fatal(err)
	}
	// Lines 20 to 28 and 32 can have side effects (c.Load on line 32 is a function call). Lines 29
	// to 31 cannot. The function literals on lines 33 and 34 contain no call or receive, but a
	// logger or LogValue may call them, so they count as having side effects without looking
	// inside.
	got := map[int]bool{}
	for _, l := range stmtLines(in.Mutants) {
		got[l] = true
	}
	for l := 20; l <= 34; l++ {
		want := l < 29 || l >= 32
		if got[l] != want {
			t.Errorf("line %d has an STMT mutant = %v, want %v", l, got[l], want)
		}
	}
	if got := skippedCalls(in.Ignored); len(got) != 3 || got[29] != "log.Println" || got[30] != "log/slog.Logger.Info" || got[31] != "log.Println" {
		t.Errorf("skipped calls = %v, want the 3 on lines 29 to 31", got)
	}
}
