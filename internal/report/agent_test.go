package report

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ethiner/gomutator/internal/instrument"
	"github.com/ethiner/gomutator/internal/runner"
)

// agentOutput runs Agent on rep and returns the raw output and the decoded report.
func agentOutput(t *testing.T, dir string, rep *runner.Report) (string, agentReport) {
	t.Helper()
	return agentOutputOf(t, dir, rep, AgentOptions{})
}

// agentOutputOf is agentOutput with options. It also checks what holds for every output: gapsShown is the
// number of gaps, and functions has exactly those that the gaps refer to, numbered in that order and without
// duplicates.
func agentOutputOf(t *testing.T, dir string, rep *runner.Report, opts AgentOptions) (string, agentReport) {
	t.Helper()
	var buf bytes.Buffer
	if err := Agent(&buf, dir, rep, "1.2.3", opts); err != nil {
		t.Fatal(err)
	}
	var got agentReport
	dec := json.NewDecoder(bytes.NewReader(buf.Bytes()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, buf.String())
	}
	if s := got.Summary; s.GapsShown != len(got.Gaps) || s.GapsTotal < s.GapsShown {
		t.Errorf("%d gaps, but gapsShown = %d and gapsTotal = %d", len(got.Gaps), s.GapsShown, s.GapsTotal)
	}
	seen := map[agentFunction]bool{}
	for _, g := range got.Gaps {
		ref := g.EnclosingFunction
		if ref == nil {
			continue
		}
		fn, ok := got.Functions[ref.Ref]
		if !ok || fn.File != g.File || *ref != (agentFunctionRef{ref.Ref, fn.Name, fn.StartLine, fn.EndLine}) {
			t.Errorf("%s: enclosingFunction = %+v refers to %+v", g.ID, *ref, fn)
		}
		if !seen[fn] {
			seen[fn] = true
			if want := fmt.Sprintf("f%d", len(seen)); ref.Ref != want {
				t.Errorf("%s: ref = %q, want %q", g.ID, ref.Ref, want)
			}
		}
	}
	if got.Functions == nil || len(got.Functions) != len(seen) {
		t.Errorf("%d functions, but the gaps refer to %d", len(got.Functions), len(seen))
	}
	return buf.String(), got
}

// functionOf returns the function that g refers to, or nil if there is none.
func functionOf(rep agentReport, g agentGap) *agentFunction {
	if g.EnclosingFunction == nil {
		return nil
	}
	fn := rep.Functions[g.EnclosingFunction.Ref]
	return &fn
}

// mutantAt returns an undetected mutant at the first occurrence of marker in the file path, whose
// contents are src.
func mutantAt(t *testing.T, path, src, marker string) runner.MutantResult {
	t.Helper()
	off := strings.Index(src, marker)
	if off < 0 {
		t.Fatalf("%q is not in the source", marker)
	}
	pos := token.Position{Filename: path, Offset: off, Line: strings.Count(src[:off], "\n") + 1, Column: off - strings.LastIndex(src[:off], "\n")}
	return runner.MutantResult{
		Mutant: instrument.Mutant{Key: marker, PkgPath: "example.com/p", Pos: pos, End: pos, Mutator: "STMT", Original: "statement", Replacement: "deleted"},
		Status: runner.NoCoverage,
	}
}

func writeSource(t *testing.T, src string) (dir, path string) {
	t.Helper()
	dir = t.TempDir()
	path = filepath.Join(dir, "a.go")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, path
}

func TestAgent(t *testing.T) {
	dir := t.TempDir()
	rep := &runner.Report{Results: wideResults(t, dir), Since: "main", Only: []string{"k2", "k3"}, Total: 99}
	rep.Results = append(rep.Results, runner.MutantResult{Status: runner.Timeout}, runner.MutantResult{Status: runner.Ignored})
	out, got := agentOutput(t, dir, rep)
	if got.SchemaVersion != "2" || got.Tool != (agentTool{"gomutator", "1.2.3"}) {
		t.Errorf("schemaVersion = %q, tool = %+v", got.SchemaVersion, got.Tool)
	}
	if got.Scope.Since != "main" || !slices.Equal(got.Scope.Only, []string{"k2", "k3"}) {
		t.Errorf("scope = %+v", got.Scope)
	}
	s := got.Summary
	if s.Score == nil || *s.Score != 50 {
		t.Errorf("score = %v, want 50", s.Score)
	}
	s.Score = nil
	if want := (agentSummary{Total: 6, Killed: 1, Survived: 1, Timeout: 1, NoCoverage: 1, CompileError: 1, Ignored: 1, GapsShown: 2, GapsTotal: 2}); s != want {
		t.Errorf("summary = %+v, want %+v", s, want)
	}
	if len(got.Gaps) != 2 {
		t.Fatalf("got %d gaps, want 2 (Survived and NoCoverage):\n%s", len(got.Gaps), out)
	}
	fn := &agentFunctionRef{Ref: "f1", Name: "F", StartLine: 3, EndLine: 3}
	if want := (agentFunction{File: "a.go", Name: "F", StartLine: 3, EndLine: 3, Source: strings.Split(wideSrc, "\n")[2]}); len(got.Functions) != 1 || got.Functions["f1"] != want {
		t.Errorf("functions = %+v, want only %+v", got.Functions, want)
	}
	want := agentGap{
		ID: "k2", Package: "example.com/p", File: "a.go", Line: 3, Col: rep.Results[1].Pos.Column,
		Mutator: "ROR", Original: "<", Replacement: ">", Status: "Survived", GapKind: "not_detected",
		Hint: gapHint(&rep.Results[1]), CoveringTests: []string{"TestA"}, EnclosingFunction: fn,
	}
	if g := got.Gaps[0]; *g.EnclosingFunction != *fn {
		t.Errorf("enclosingFunction = %+v, want %+v", *g.EnclosingFunction, *fn)
	}
	got.Gaps[0].EnclosingFunction = fn
	if g := got.Gaps[0]; fmt.Sprintf("%+v", g) != fmt.Sprintf("%+v", want) {
		t.Errorf("gap = %+v, want %+v", g, want)
	}
	if g := got.Gaps[1]; g.ID != "k3" || g.Status != "NoCoverage" || g.GapKind != "not_reached" || g.CoveringTests != nil || *g.EnclosingFunction != *fn {
		t.Errorf("gap = %+v", g)
	}
	// Operators and sources stay readable, and fields without a value are left out.
	if strings.Contains(out, `\u003`) || !strings.Contains(out, `"original": "<"`) {
		t.Errorf("< and > must not be escaped:\n%s", out)
	}
	if !strings.Contains(out, `"equivalent": 0`) {
		t.Errorf("the summary has no number of equivalent gaps:\n%s", out)
	}
	if strings.Contains(out, "statusReason") || strings.Contains(out, "coveringTestsOmitted") {
		t.Errorf("empty fields are written:\n%s", out)
	}
}

// TestAgentEmpty checks the output without gaps: gaps is an empty array, and the score is null if
// there is nothing to score.
func TestAgentEmpty(t *testing.T) {
	for _, tt := range []struct {
		name string
		rep  *runner.Report
		want []string
	}{
		{"nothing selected", &runner.Report{Since: "main", Total: 3}, []string{`"score": null`, `"total": 0`, `"since": "main"`}},
		{"changed tests", &runner.Report{Since: "main", IncludeTestChanges: true}, []string{`"since": "main"`, `"includeTestChanges": true`}},
		{"dry run", &runner.Report{DryRun: true, Results: []runner.MutantResult{{Status: runner.Pending}}}, []string{`"score": null`, `"total": 1`, `"pending": 1`}},
		{"all killed", &runner.Report{Results: []runner.MutantResult{{Status: runner.Killed}}}, []string{`"score": 100`}},
	} {
		out, _ := agentOutput(t, t.TempDir(), tt.rep)
		for _, want := range append(tt.want, `"gaps": []`, `"functions": {}`, `"gapsShown": 0`, `"gapsTotal": 0`) {
			if !strings.Contains(out, want) {
				t.Errorf("%s: output does not contain %s:\n%s", tt.name, want, out)
			}
		}
		if tt.rep.Since == "" && strings.Contains(out, "scope") {
			t.Errorf("%s: scope is written without --since and --only:\n%s", tt.name, out)
		}
	}
}

// TestAgentGapKind checks gapKind, statusReason, and the hint for each kind of undetected mutant.
func TestAgentGapKind(t *testing.T) {
	const directive = "//gomutator:ignore ROR:>=→> <reason>"
	for _, tt := range []struct {
		name          string
		r             runner.MutantResult
		kind, reason  string
		hint          string // part of the hint
		wantDirective bool
	}{
		{"no coverage", runner.MutantResult{Status: runner.NoCoverage}, "not_reached", "", "Add a test", false},
		{"no coverage, equivalent", runner.MutantResult{Status: runner.NoCoverage, Mutant: instrument.Mutant{Equivalent: true}},
			"not_reached", "", "Do not write a test", true},
		{"uninfected", runner.MutantResult{Status: runner.Survived, Narrowed: true, Uninfected: true},
			"not_infected", "value unchanged while recording", "Add an input", false},
		{"equivalent wins over uninfected", runner.MutantResult{Status: runner.Survived, Uninfected: true, Mutant: instrument.Mutant{Equivalent: true}},
			"equivalent", "equivalent, not run", "Do not write a test", true},
		{"narrowed", runner.MutantResult{Status: runner.Survived, Narrowed: true},
			"not_detected", "only infected and fast tests were run", "Strengthen an assertion", true},
		{"all tests", runner.MutantResult{Status: runner.Survived, AllTests: true}, "not_detected", "all tests were run", "Strengthen an assertion", true},
		{"survived", runner.MutantResult{Status: runner.Survived}, "not_detected", "", "Strengthen an assertion", true},
	} {
		tt.r.Mutator, tt.r.Original, tt.r.Replacement = "ROR", ">=", ">"
		_, got := agentOutputOf(t, t.TempDir(), &runner.Report{Results: []runner.MutantResult{tt.r}}, AgentOptions{GapKinds: GapKinds})
		g := got.Gaps[0]
		if g.GapKind != tt.kind || g.StatusReason != tt.reason {
			t.Errorf("%s: gapKind = %q, statusReason = %q; want %q, %q", tt.name, g.GapKind, g.StatusReason, tt.kind, tt.reason)
		}
		if !strings.Contains(g.Hint, tt.hint) || strings.Contains(g.Hint, directive) != tt.wantDirective || strings.Contains(g.Hint, "\n") {
			t.Errorf("%s: hint = %q, want one line with %q (with the directive: %v)", tt.name, g.Hint, tt.hint, tt.wantDirective)
		}
		// The values of the expression can differ, as in if x < c { x = c }: only the program behaves the same.
		if proof := "the mutation does not change what the program does"; strings.Contains(g.Hint, proof) != tt.r.Equivalent {
			t.Errorf("%s: hint = %q, want %q: %v", tt.name, g.Hint, proof, tt.r.Equivalent)
		}
	}
}

func TestIgnoreTarget(t *testing.T) {
	for _, tt := range []struct{ mutator, original, replacement, want string }{
		{"ROR", "<", "<=", "ROR:<→<="},
		{"AOR", "+=", "-=", "AOR:+=→-="},
		{"LOR", "&&", "||", "LOR:&&→||"},
		{"NOT", "!", "deleted", "NOT"},
		{"COND", "condition", "true", "COND:true"},
		{"STMT", "statement", "deleted", "STMT"},
		{"ZERO", "x", "0", "ZERO"},
	} {
		r := runner.MutantResult{Mutant: instrument.Mutant{Mutator: tt.mutator, Original: tt.original, Replacement: tt.replacement}}
		if got := ignoreTarget(&r); got != tt.want {
			t.Errorf("%+v: got %q", tt, got)
		}
	}
}

// TestAgentCoveringTests checks that a long list of tests is cut with the number of the others, and
// that the list is left out if it holds all tests instead of the covering ones.
func TestAgentCoveringTests(t *testing.T) {
	var tests []string
	for i := range maxCoveringTests + 5 {
		tests = append(tests, fmt.Sprintf("Test%02d", i))
	}
	for _, tt := range []struct {
		n, want, omitted int
		all              bool
	}{
		{n: maxCoveringTests, want: maxCoveringTests},
		{n: maxCoveringTests + 5, want: maxCoveringTests, omitted: 5},
		{n: maxCoveringTests + 5, all: true},
	} {
		r := runner.MutantResult{Status: runner.Survived, Tests: tests[:tt.n], AllTests: tt.all}
		_, got := agentOutput(t, t.TempDir(), &runner.Report{Results: []runner.MutantResult{r}})
		if g := got.Gaps[0]; !slices.Equal(g.CoveringTests, tests[:tt.want]) || g.CoveringTestsOmitted != tt.omitted {
			t.Errorf("%+v: coveringTests = %q, omitted %d", tt, g.CoveringTests, g.CoveringTestsOmitted)
		}
	}
}

// TestAgentSorted checks the order of the gaps of one kind outside of functions: by file, line, column, and id.
func TestAgentSorted(t *testing.T) {
	mk := func(file string, line, col int, id string) runner.MutantResult {
		return runner.MutantResult{Status: runner.Survived, Mutant: instrument.Mutant{Key: id,
			Pos: token.Position{Filename: filepath.Join("dir", filepath.FromSlash(file)), Line: line, Column: col}}}
	}
	want := []runner.MutantResult{mk("a.go", 2, 9, "z"), mk("a.go", 10, 1, "y"), mk("a.go", 10, 2, "a"), mk("a.go", 10, 2, "b"), mk("b/a.go", 1, 1, "x")}
	shuffled := []runner.MutantResult{want[4], want[3], want[1], want[2], want[0]}
	_, got := agentOutput(t, "dir", &runner.Report{Results: shuffled})
	for i, g := range got.Gaps {
		if g.ID != want[i].Key {
			t.Errorf("gap %d = %s:%d:%d %s, want %s", i, g.File, g.Line, g.Col, g.ID, want[i].Key)
		}
	}
	if f := got.Gaps[4].File; f != "b/a.go" {
		t.Errorf("file = %q, want forward slashes", f)
	}
	if shuffled[0].Key != "x" {
		t.Error("the results of the report were reordered")
	}
}

func TestAgentEnclosingFunction(t *testing.T) {
	// //line does not change the positions of mutants. The file has CRLF line endings.
	src := strings.ReplaceAll(`package p

var top = 1 // in top

// Doc of F.
//
//line other.go:100
func F() {
	_ = func() { _ = 2 } // in literal
}

func (T) Value() { _ = 3 } // in value

func (t *List[E]) Push() {
	_ = 4 // in push
}
`, "\n", "\r\n")
	dir, path := writeSource(t, src)
	for _, tt := range []struct {
		marker string
		want   *agentFunction
	}{
		{"1 // in top", nil},
		{"2 } // in literal", &agentFunction{"a.go", "F", 8, 10, "func F() {\n\t_ = func() { _ = 2 } // in literal\n}"}},
		{"3 } // in value", &agentFunction{"a.go", "T.Value", 12, 12, "func (T) Value() { _ = 3 } // in value"}},
		{"4 // in push", &agentFunction{"a.go", "(*List[E]).Push", 14, 16, "func (t *List[E]) Push() {\n\t_ = 4 // in push\n}"}},
	} {
		_, got := agentOutput(t, dir, &runner.Report{Results: []runner.MutantResult{mutantAt(t, path, src, tt.marker)}})
		fn := functionOf(got, got.Gaps[0])
		if (fn == nil) != (tt.want == nil) || fn != nil && *fn != *tt.want {
			t.Errorf("%s: got %+v, want %+v", tt.marker, fn, tt.want)
		}
	}
}

// TestAgentUnusableSource checks that the gap is still reported if its file cannot be read or parsed.
func TestAgentUnusableSource(t *testing.T) {
	src := "package p\n\nfunc F() { x x }\n"
	dir, path := writeSource(t, src)
	missing := mutantAt(t, filepath.Join(dir, "missing.go"), src, "x x")
	out, got := agentOutput(t, dir, &runner.Report{Results: []runner.MutantResult{mutantAt(t, path, src, "x x"), missing, missing}})
	if len(got.Gaps) != 3 || strings.Contains(out, "enclosingFunction") {
		t.Errorf("want 3 gaps without enclosingFunction:\n%s", out)
	}
}

// TestAgentLongFunction checks what is kept of a function that is too long: the signature, the lines
// around the mutant, and the last line, with the numbers of the omitted lines in between.
func TestAgentLongFunction(t *testing.T) {
	// F starts at line 3, its signature ends at line 5, and its last line is last.
	source := func(last int) string {
		b := strings.Builder{}
		b.WriteString("package p\n\nfunc F(\n\tx int,\n) {\n")
		for i := 6; i < last; i++ {
			fmt.Fprintf(&b, "\tg(%d)\n", i)
		}
		b.WriteString("}\n")
		return b.String()
	}
	const signature = "func F(\n\tx int,\n) {\n"
	body := func(from, to int) string {
		b := strings.Builder{}
		for i := from; i <= to; i++ {
			fmt.Fprintf(&b, "\tg(%d)\n", i)
		}
		return b.String()
	}
	for _, tt := range []struct {
		name       string
		last, line int
		want       string
	}{
		{"at the limit", 2 + maxFunctionLines, 30, signature + body(6, 61) + "}"},
		{"one line over", 3 + maxFunctionLines, 40, signature + "// ... lines 6-19 omitted ...\n" + body(20, 60) + "// ... lines 61-62 omitted ...\n}"},
		{"middle", 200, 100, signature + "// ... lines 6-79 omitted ...\n" + body(80, 120) + "// ... lines 121-199 omitted ...\n}"},
		{"start", 200, 6, signature + body(6, 26) + "// ... lines 27-199 omitted ...\n}"},
		{"end", 200, 199, signature + "// ... lines 6-178 omitted ...\n" + body(179, 199) + "}"},
	} {
		src := source(tt.last)
		dir, path := writeSource(t, src)
		_, got := agentOutput(t, dir, &runner.Report{Results: []runner.MutantResult{mutantAt(t, path, src, fmt.Sprintf("g(%d)", tt.line))}})
		if g := got.Gaps[0]; g.Line != tt.line || g.EnclosingFunction == nil || *functionOf(got, g) != (agentFunction{"a.go", "F", 3, tt.last, tt.want}) {
			t.Errorf("%s: got %+v, want source\n%s", tt.name, functionOf(got, g), tt.want)
		}
	}
}

// gapAt returns an undetected mutant like mutantAt, with the given kind of gap. Its id is marker.
func gapAt(t *testing.T, path, src, marker, kind string) runner.MutantResult {
	t.Helper()
	r := mutantAt(t, path, src, marker)
	if kind != gapNotReached {
		r.Status = runner.Survived
	}
	r.Uninfected, r.Equivalent = kind == gapNotInfected, kind == gapEquivalent
	if got := gapKind(&r); got != kind {
		t.Fatalf("%s: kind %s, want %s", marker, got, kind)
	}
	return r
}

func gapIDs(rep agentReport) string {
	var ids []string
	for _, g := range rep.Gaps {
		ids = append(ids, g.ID)
	}
	return strings.Join(ids, " ")
}

// TestAgentFunctions checks that a function with several gaps is there once, and which gaps of a long
// function share an excerpt.
func TestAgentFunctions(t *testing.T) {
	b := strings.Builder{}
	b.WriteString("package p\n\nvar top = s1\n\nfunc F() { s2; s3 }\n\nfunc G() { s4 }\n\nfunc Long() {\n")
	for i := range 100 {
		fmt.Fprintf(&b, "\tl%02d; r%02d\n", i, i)
	}
	b.WriteString("}\n")
	src := b.String()
	dir, path := writeSource(t, src)
	var results []runner.MutantResult
	for _, marker := range []string{"s1", "s2", "s3", "s4", "l30", "r30", "l31", "l80"} {
		results = append(results, gapAt(t, path, src, marker, gapNotReached))
	}
	out, got := agentOutput(t, dir, &runner.Report{Results: results})
	refs := map[string]string{}
	for _, g := range got.Gaps {
		if g.EnclosingFunction != nil {
			refs[g.ID] = g.EnclosingFunction.Ref
		}
	}
	want := map[string]string{"s2": "f1", "s3": "f1", "s4": "f2", "l30": "f3", "r30": "f3", "l31": "f4", "l80": "f5"}
	if !maps.Equal(refs, want) {
		t.Errorf("refs = %v, want %v", refs, want)
	}
	if n := strings.Count(out, "func F() { s2; s3 }"); n != 1 {
		t.Errorf("the source of F appears %d times, want once:\n%s", n, out)
	}
	// Each excerpt has the line of its gaps, and the function keeps its own lines.
	for id, line := range map[string]string{"l30": "l30; r30", "l31": "l31; r31", "l80": "l80; r80"} {
		if fn := got.Functions[want[id]]; fn.Name != "Long" || fn.StartLine != 9 || fn.EndLine != 110 || !strings.Contains(fn.Source, line) {
			t.Errorf("%s: function = %+v, want Long with %q", id, fn, line)
		}
	}
}

// TestAgentFunctionsByFile checks that functions with the same name, lines, and source in different files are not
// taken for one.
func TestAgentFunctionsByFile(t *testing.T) {
	src := "package p\n\nfunc init() { s1 }\n"
	dir, path := writeSource(t, src)
	other := filepath.Join(dir, "b.go")
	if err := os.WriteFile(other, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	rep := &runner.Report{Results: []runner.MutantResult{gapAt(t, other, src, "s1", gapNotReached), gapAt(t, path, src, "s1", gapNotReached)}}
	_, got := agentOutput(t, dir, rep)
	if len(got.Functions) != 2 || got.Functions["f1"].File != "a.go" || got.Functions["f2"].File != "b.go" {
		t.Errorf("functions = %+v, want one for each file", got.Functions)
	}
	if _, got := agentOutputOf(t, dir, rep, AgentOptions{MaxGaps: 1}); len(got.Gaps) != 1 {
		t.Errorf("%d gaps, want 1", len(got.Gaps))
	}
}

// TestAgentSelection checks which gaps are listed, in which order, for the options.
func TestAgentSelection(t *testing.T) {
	src := `package p

func A() { a1; a2; a3 }

func B() { b1; b2; b3 }

func C() { c1 }

var v = v1 + v2

func D() { d1 }

func E() { e1; e2 }
`
	dir, path := writeSource(t, src)
	// In this order, so that neither the order of the results nor that in the file is the expected one.
	var results []runner.MutantResult
	for _, m := range [][2]string{
		{"e2", gapEquivalent}, {"e1", gapEquivalent}, {"d1", gapNotDetected}, {"v2", gapNotInfected}, {"v1", gapNotInfected}, {"c1", gapNotReached},
		{"b3", gapNotDetected}, {"b2", gapNotReached}, {"b1", gapNotInfected}, {"a3", gapEquivalent}, {"a2", gapNotInfected}, {"a1", gapNotReached},
	} {
		results = append(results, gapAt(t, path, src, m[0], m[1]))
	}
	results = append(results, runner.MutantResult{Status: runner.Killed}, runner.MutantResult{Status: runner.Pending})
	rep := &runner.Report{Results: results}
	const all = "b3 b1 b2 d1 a2 a1 v1 v2 c1" // without the equivalent ones
	for _, tt := range []struct {
		kinds []string
		max   int
		want  string
		total int
	}{
		{nil, 0, all, 9},
		{DefaultGapKinds, 0, all, 9},
		{GapKinds, 0, "b3 b1 b2 d1 a2 a1 a3 v1 v2 c1 e1 e2", 12},
		{[]string{gapEquivalent}, 0, "a3 e1 e2", 3},
		{[]string{gapNotReached, gapNotInfected}, 0, "a2 a1 b1 b2 v1 v2 c1", 7},
		{[]string{gapNotDetected}, 0, "b3 d1", 2},

		{nil, 100, all, 9},
		{nil, 9, all, 9},
		{nil, 8, "b3 b1 b2 d1 a2 a1 v1 v2", 9},
		{nil, 7, "b3 b1 b2 d1 a2 a1", 9}, // c1 would fit, but v1 and v2 are before it
		{nil, 6, "b3 b1 b2 d1 a2 a1", 9},
		{nil, 5, "b3 b1 b2 d1", 9},
		{nil, 4, "b3 b1 b2 d1", 9},
		{nil, 3, "b3 b1 b2", 9},
		{nil, 2, "b3 b1 b2", 9}, // the first function is listed as a whole
		{nil, 1, "b3 b1 b2", 9},
		{[]string{gapEquivalent}, 1, "a3", 3},
		{[]string{gapEquivalent}, 2, "a3", 3},
		{[]string{gapNotDetected}, 1, "b3", 2}, // gaps of other kinds do not count
	} {
		opts := AgentOptions{GapKinds: tt.kinds, MaxGaps: tt.max}
		out, got := agentOutputOf(t, dir, rep, opts)
		if ids := gapIDs(got); ids != tt.want || got.Summary.GapsTotal != tt.total {
			t.Errorf("%+v: gaps %q of %d, want %q of %d", opts, ids, got.Summary.GapsTotal, tt.want, tt.total)
		}
		// The options do not change the counts and the score.
		s := got.Summary
		if s.Equivalent != 3 || s.Survived != 9 || s.NoCoverage != 3 || s.Killed != 1 || s.Pending != 1 || s.Total != 14 || s.Score == nil {
			t.Errorf("%+v: summary = %+v", opts, s)
		}
		// The order of the results does not matter.
		reversed := slices.Clone(results)
		slices.Reverse(reversed)
		if again, _ := agentOutputOf(t, dir, &runner.Report{Results: reversed}, opts); again != out {
			t.Errorf("%+v: the output depends on the order of the results:\n%s\n%s", opts, out, again)
		}
	}
	// The first function is the only one.
	only := &runner.Report{Results: results[:2]}
	if _, got := agentOutputOf(t, dir, only, AgentOptions{GapKinds: GapKinds, MaxGaps: 1}); gapIDs(got) != "e1 e2" || got.Summary.GapsTotal != 2 {
		t.Errorf("only one function: gaps %q of %d, want \"e1 e2\" of 2", gapIDs(got), got.Summary.GapsTotal)
	}
	if rep.Results[0].Key != "e2" || len(rep.Results) != 14 {
		t.Error("the report was changed")
	}
}

// TestAgentLongFunctionNotSplit checks that --max-gaps does not split a long function either, whose gaps
// refer to different excerpts.
func TestAgentLongFunctionNotSplit(t *testing.T) {
	b := strings.Builder{}
	b.WriteString("package p\n\nfunc Long() {\n")
	for i := range 100 {
		fmt.Fprintf(&b, "\tl%02d\n", i)
	}
	b.WriteString("}\n\nfunc Z() { z1 }\n")
	src := b.String()
	dir, path := writeSource(t, src)
	rep := &runner.Report{}
	for _, marker := range []string{"z1", "l70", "l40", "l10"} {
		rep.Results = append(rep.Results, gapAt(t, path, src, marker, gapNotDetected))
	}
	for limit, want := range map[int]string{1: "l10 l40 l70", 3: "l10 l40 l70", 4: "l10 l40 l70 z1"} {
		if _, got := agentOutputOf(t, dir, rep, AgentOptions{MaxGaps: limit}); gapIDs(got) != want || got.Summary.GapsTotal != 4 {
			t.Errorf("limit %d: gaps %q of %d, want %q of 4", limit, gapIDs(got), got.Summary.GapsTotal, want)
		}
	}
}
