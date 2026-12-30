package report

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/token"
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
	var buf bytes.Buffer
	if err := Agent(&buf, dir, rep, "1.2.3"); err != nil {
		t.Fatal(err)
	}
	var got agentReport
	dec := json.NewDecoder(bytes.NewReader(buf.Bytes()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, buf.String())
	}
	return buf.String(), got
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
	if got.SchemaVersion != "1" || got.Tool != (agentTool{"gomutator", "1.2.3"}) {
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
	if want := (agentSummary{Total: 6, Killed: 1, Survived: 1, Timeout: 1, NoCoverage: 1, CompileError: 1, Ignored: 1}); s != want {
		t.Errorf("summary = %+v, want %+v", s, want)
	}
	if len(got.Gaps) != 2 {
		t.Fatalf("got %d gaps, want 2 (Survived and NoCoverage):\n%s", len(got.Gaps), out)
	}
	fn := &agentFunction{Name: "F", StartLine: 3, EndLine: 3, Source: strings.Split(wideSrc, "\n")[2]}
	want := agentGap{
		ID: "k2", Package: "example.com/p", File: "a.go", Line: 3, Col: rep.Results[1].Pos.Column,
		Mutator: "ROR", Original: "<", Replacement: ">", Status: "Survived", GapKind: "not_detected",
		Hint: gapHint(&rep.Results[1]), CoveringTests: []string{"TestA"}, EnclosingFunction: fn,
	}
	if g := got.Gaps[0]; fmt.Sprintf("%+v", *g.EnclosingFunction) != fmt.Sprintf("%+v", *fn) {
		t.Errorf("enclosingFunction = %+v, want %+v", *g.EnclosingFunction, *fn)
	}
	got.Gaps[0].EnclosingFunction = fn
	if g := got.Gaps[0]; fmt.Sprintf("%+v", g) != fmt.Sprintf("%+v", want) {
		t.Errorf("gap = %+v, want %+v", g, want)
	}
	if g := got.Gaps[1]; g.ID != "k3" || g.Status != "NoCoverage" || g.GapKind != "not_reached" || g.CoveringTests != nil {
		t.Errorf("gap = %+v", g)
	}
	// Operators and sources stay readable, and fields without a value are left out.
	if strings.Contains(out, `\u003`) || !strings.Contains(out, `"original": "<"`) {
		t.Errorf("< and > must not be escaped:\n%s", out)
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
		for _, want := range append(tt.want, `"gaps": []`) {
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
		_, got := agentOutput(t, t.TempDir(), &runner.Report{Results: []runner.MutantResult{tt.r}})
		g := got.Gaps[0]
		if g.GapKind != tt.kind || g.StatusReason != tt.reason {
			t.Errorf("%s: gapKind = %q, statusReason = %q; want %q, %q", tt.name, g.GapKind, g.StatusReason, tt.kind, tt.reason)
		}
		if !strings.Contains(g.Hint, tt.hint) || strings.Contains(g.Hint, directive) != tt.wantDirective || strings.Contains(g.Hint, "\n") {
			t.Errorf("%s: hint = %q, want one line with %q (with the directive: %v)", tt.name, g.Hint, tt.hint, tt.wantDirective)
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

// TestAgentSorted checks the order of the gaps: by file, line, column, and id.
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
		{"2 } // in literal", &agentFunction{"F", 8, 10, "func F() {\n\t_ = func() { _ = 2 } // in literal\n}"}},
		{"3 } // in value", &agentFunction{"T.Value", 12, 12, "func (T) Value() { _ = 3 } // in value"}},
		{"4 // in push", &agentFunction{"(*List[E]).Push", 14, 16, "func (t *List[E]) Push() {\n\t_ = 4 // in push\n}"}},
	} {
		_, got := agentOutput(t, dir, &runner.Report{Results: []runner.MutantResult{mutantAt(t, path, src, tt.marker)}})
		fn := got.Gaps[0].EnclosingFunction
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
		if g := got.Gaps[0]; g.Line != tt.line || g.EnclosingFunction == nil || *g.EnclosingFunction != (agentFunction{"F", 3, tt.last, tt.want}) {
			t.Errorf("%s: got %+v, want source\n%s", tt.name, g.EnclosingFunction, tt.want)
		}
	}
}
