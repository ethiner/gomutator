package report

import (
	"cmp"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/ethiner/gomutator/internal/mutators"
	"github.com/ethiner/gomutator/internal/runner"
)

// agentSchemaVersion is the version of the format written by Agent. It changes only when a field is
// removed or its meaning changes, not when one is added.
const agentSchemaVersion = "2"

type agentReport struct {
	SchemaVersion string       `json:"schemaVersion"`
	Tool          agentTool    `json:"tool"`
	Scope         agentScope   `json:"scope,omitzero"`
	Summary       agentSummary `json:"summary"`
	// Functions holds the functions that Gaps refer to, by agentFunctionRef.Ref.
	Functions map[string]agentFunction `json:"functions"`
	Gaps      []agentGap               `json:"gaps"`
}

type agentTool struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// agentScope holds the values of the flags that narrowed the mutants of the run.
type agentScope struct {
	Since              string   `json:"since,omitempty"`
	IncludeTestChanges bool     `json:"includeTestChanges,omitempty"`
	Only               []string `json:"only,omitempty"`
}

type agentSummary struct {
	// Score is null if there is no mutant to score, so that it is not mistaken for a score of 0.
	Score        *float64 `json:"score"`
	Total        int      `json:"total"` // sum of the counts from Killed to Pending
	Killed       int      `json:"killed"`
	Survived     int      `json:"survived"`
	Timeout      int      `json:"timeout"`
	NoCoverage   int      `json:"noCoverage"`
	CompileError int      `json:"compileError"`
	Ignored      int      `json:"ignored"`
	Pending      int      `json:"pending"`
	// These say why mutants are Pending if it is not because of a dry run (runner.PendingReason). They are
	// part of Pending.
	PendingTimeBudget     int `json:"pendingTimeBudget,omitempty"`
	PendingMutantsPerLine int `json:"pendingMutantsPerLine,omitempty"`
	// Equivalent is the number of gaps of the kind gapEquivalent, whether they are listed or not. They are
	// part of Survived.
	Equivalent int `json:"equivalent"`
	// GapsTotal is the number of gaps of the selected kinds (AgentOptions.GapKinds), and GapsShown is how many
	// of them are listed (AgentOptions.MaxGaps).
	GapsShown int `json:"gapsShown"`
	GapsTotal int `json:"gapsTotal"`
}

type agentGap struct {
	ID           string `json:"id"`
	Package      string `json:"package,omitempty"`
	File         string `json:"file"`
	Line         int    `json:"line"`
	Col          int    `json:"col"`
	Mutator      string `json:"mutator"`
	Original     string `json:"original"`
	Replacement  string `json:"replacement"`
	Status       string `json:"status"`
	GapKind      string `json:"gapKind"`
	StatusReason string `json:"statusReason,omitempty"`
	Hint         string `json:"hint"`
	// CoveringTests holds at most maxCoveringTests names. CoveringTestsOmitted is the number of the
	// others.
	CoveringTests        []string          `json:"coveringTests,omitempty"`
	CoveringTestsOmitted int               `json:"coveringTestsOmitted,omitempty"`
	EnclosingFunction    *agentFunctionRef `json:"enclosingFunction,omitempty"`

	function *agentFunction // what EnclosingFunction refers to
}

// agentFunctionRef says which function a gap is in. Ref is its key in agentReport.Functions.
type agentFunctionRef struct {
	Ref       string `json:"ref"`
	Name      string `json:"name"`
	StartLine int    `json:"startLine"`
	EndLine   int    `json:"endLine"`
}

// agentFunction is a function with its source, which is cut down if the function is long (excerpt). Then
// gaps in different lines need different excerpts, so there can be several with the same name and lines.
type agentFunction struct {
	File      string `json:"file"`
	Name      string `json:"name"`
	StartLine int    `json:"startLine"`
	EndLine   int    `json:"endLine"`
	Source    string `json:"source"`
}

// Values of gapKind. Each calls for a different reaction.
const (
	gapNotReached  = "not_reached"  // no test runs the code
	gapNotInfected = "not_infected" // tests run the code, but none changed the value there
	gapEquivalent  = "equivalent"   // no test can detect the mutant
	gapNotDetected = "not_detected" // tests run the code, but none failed with the mutation
)

// GapKinds are the values of gapKind, from the kind that Agent lists first to the one that it lists last.
var GapKinds = []string{gapNotDetected, gapNotInfected, gapNotReached, gapEquivalent}

// DefaultGapKinds are the kinds that Agent lists by default: those that a test can close.
var DefaultGapKinds = []string{gapNotDetected, gapNotInfected, gapNotReached}

// AgentOptions choose the gaps that Agent lists. They do not change the counts of the mutants.
type AgentOptions struct {
	GapKinds []string // some of GapKinds; nil means DefaultGapKinds
	// MaxGaps is the maximum number of gaps; 0 means no limit. The gaps of a function are listed together or
	// not at all, so there can be fewer. There are more only if the first function alone has more.
	MaxGaps int
}

const (
	// maxCoveringTests is the maximum number of names in coveringTests. A helper can be covered by
	// hundreds of tests, and the names are repeated for each of its mutants.
	maxCoveringTests = 20
	// A function of more than maxFunctionLines lines is cut down to its signature, contextLines lines
	// on each side of the mutant, and its last line.
	maxFunctionLines = 60
	contextLines     = 20
)

// Agent writes the undetected mutants (Survived and NoCoverage) as JSON for coding agents, with what
// is needed to close each gap: its kind, a hint, the covering tests, and the source of the enclosing
// function. The other mutants are only counted, including Pending ones, for which it is not known
// whether there is a gap. dir is the base for making file names relative. opts chooses the gaps to
// list, and sortGaps has their order.
//
// The id of a gap is its MutantKey, which --only accepts. Unlike in JSON, columns are counted in
// bytes, as in Text and in the messages of the go command. If the source cannot be read or parsed,
// only the enclosing function is left out.
func Agent(w io.Writer, dir string, rep *runner.Report, version string, opts AgentOptions) error {
	kinds := opts.GapKinds
	if kinds == nil {
		kinds = DefaultGapKinds
	}
	gaps, equivalent := []agentGap{}, 0
	files := parsedFiles{}
	for i := range rep.Results {
		r := &rep.Results[i]
		if r.Status != runner.Survived && r.Status != runner.NoCoverage {
			continue
		}
		kind := gapKind(r)
		if kind == gapEquivalent {
			equivalent++
		}
		if slices.Contains(kinds, kind) {
			gaps = append(gaps, newGap(dir, r, files))
		}
	}
	total := len(gaps)
	sortGaps(gaps)
	gaps = limitGaps(gaps, opts.MaxGaps)
	out := agentReport{
		SchemaVersion: agentSchemaVersion,
		Tool:          agentTool{Name: "gomutator", Version: version},
		Scope:         agentScope{Since: rep.Since, IncludeTestChanges: rep.IncludeTestChanges, Only: rep.Only},
		Summary: agentSummary{
			Total:        len(rep.Results),
			Killed:       rep.Count(runner.Killed),
			Survived:     rep.Count(runner.Survived),
			Timeout:      rep.Count(runner.Timeout),
			NoCoverage:   rep.Count(runner.NoCoverage),
			CompileError: rep.Count(runner.CompileError),
			Ignored:      rep.Count(runner.Ignored),
			Pending:      rep.Count(runner.Pending),

			PendingTimeBudget:     rep.CountPending(runner.OutOfTime),
			PendingMutantsPerLine: rep.CountPending(runner.SampledOut),

			Equivalent: equivalent,
			GapsShown:  len(gaps),
			GapsTotal:  total,
		},
		Functions: shareFunctions(gaps),
		Gaps:      gaps,
	}
	if score, _, scored := rep.Score(); scored > 0 {
		out.Summary.Score = &score
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

// newGap returns the gap of an undetected mutant. Its EnclosingFunction is not set yet (shareFunctions).
func newGap(dir string, r *runner.MutantResult, files parsedFiles) agentGap {
	g := agentGap{
		ID:           r.Key,
		Package:      r.PkgPath,
		File:         textPath(dir, r.Pos.Filename),
		Line:         r.Pos.Line,
		Col:          r.Pos.Column,
		Mutator:      r.Mutator,
		Original:     r.Original,
		Replacement:  r.Replacement,
		Status:       r.Status.String(),
		GapKind:      gapKind(r),
		StatusReason: verdictNote(r),
		Hint:         gapHint(r),
		function:     files.enclosing(r.Pos),
	}
	if g.function != nil {
		g.function.File = g.File
	}
	if r.AllTests {
		// Tests holds all tests, not those that cover the mutant.
		g.StatusReason = cmp.Or(g.StatusReason, "all tests were run")
	} else {
		n := min(len(r.Tests), maxCoveringTests)
		g.CoveringTests, g.CoveringTestsOmitted = r.Tests[:n], len(r.Tests)-n
	}
	return g
}

// gapUnit identifies what limitGaps does not split: a function, or a line outside of functions.
type gapUnit struct {
	file       string
	start, end int
	name       string // empty outside of functions
}

func (g *agentGap) unit() gapUnit {
	if f := g.function; f != nil {
		return gapUnit{f.File, f.StartLine, f.EndLine, f.Name}
	}
	return gapUnit{g.File, g.Line, g.Line, ""}
}

// sortGaps sorts gaps by unit, so that those of a function are next to each other. The units with a gap of
// the first of GapKinds come first, and so on, and then they are ordered by file and line. In a unit, the
// gaps are ordered by kind, line, column, and id.
func sortGaps(gaps []agentGap) {
	kind := func(g *agentGap) int { return slices.Index(GapKinds, g.GapKind) }
	first := map[gapUnit]int{} // the first kind of each unit
	for i := range gaps {
		g := &gaps[i]
		if k, ok := first[g.unit()]; !ok || kind(g) < k {
			first[g.unit()] = kind(g)
		}
	}
	slices.SortStableFunc(gaps, func(a, b agentGap) int {
		u, v := a.unit(), b.unit()
		return cmp.Or(
			cmp.Compare(first[u], first[v]),
			cmp.Compare(u.file, v.file), cmp.Compare(u.start, v.start), cmp.Compare(u.name, v.name), cmp.Compare(u.end, v.end),
			cmp.Compare(kind(&a), kind(&b)),
			cmp.Compare(a.Line, b.Line), cmp.Compare(a.Col, b.Col), cmp.Compare(a.ID, b.ID),
		)
	})
}

// limitGaps returns the first units of the sorted gaps that have at most limit gaps together (0 means no
// limit). The first unit is always included, so that there is something to work on whatever the limit is.
func limitGaps(gaps []agentGap, limit int) []agentGap {
	if limit == 0 || len(gaps) <= limit {
		return gaps
	}
	n := limit
	for n > 0 && gaps[n-1].unit() == gaps[n].unit() {
		n--
	}
	// This only adds something if n is 0: otherwise, the first unit is complete already.
	for n < len(gaps) && gaps[n].unit() == gaps[0].unit() {
		n++
	}
	return gaps[:n]
}

// shareFunctions sets the EnclosingFunction of gaps and returns the functions that they refer to, each of
// them once. The keys are f1, f2, and so on, in the order in which gaps refer to them.
func shareFunctions(gaps []agentGap) map[string]agentFunction {
	functions := map[string]agentFunction{}
	refs := map[agentFunction]string{} // by all fields, because the source of a long function depends on the line
	for i := range gaps {
		f := gaps[i].function
		if f == nil {
			continue
		}
		ref, ok := refs[*f]
		if !ok {
			ref = fmt.Sprintf("f%d", len(refs)+1)
			refs[*f] = ref
			functions[ref] = *f
		}
		gaps[i].EnclosingFunction = &agentFunctionRef{Ref: ref, Name: f.Name, StartLine: f.StartLine, EndLine: f.EndLine}
	}
	return functions
}

// gapKind returns the gapKind of an undetected mutant.
func gapKind(r *runner.MutantResult) string {
	switch {
	case r.Status == runner.NoCoverage:
		return gapNotReached
	case r.Undetectable():
		return gapEquivalent
	case r.Uninfected:
		return gapNotInfected
	}
	return gapNotDetected
}

// gapHint returns one line that says how to close the gap of an undetected mutant.
func gapHint(r *runner.MutantResult) string {
	directive := "//gomutator:ignore " + ignoreTarget(r) + " <reason>"
	switch gapKind(r) {
	case gapNotReached:
		if r.Equivalent {
			return "No test of this run reaches this line, but no test could detect this mutant either: it is proven from the code that the mutation does not change what the program does. Do not write a test for it; to drop it from the score, use " + directive + "."
		}
		return "No test of this run reaches this line. Add a test, or a case to an existing one, that runs it and checks the result."
	case gapEquivalent:
		return "Do not write a test: it is proven from the code that the mutation does not change what the program does, so no test can detect it. To drop it from the score, use " + directive + "."
	case gapNotInfected:
		return "Tests run this code, but none changed the value here. Add an input for which the original and the replacement differ (such as a boundary value or the other branch), and check the result."
	}
	return "Tests run this code, but none failed with the mutation. Strengthen an assertion on what it changes. Only if the change cannot be observed, use " + directive + "."
}

// ignoreTarget returns the target of an ignore directive that selects the mutant as narrowly as the
// syntax allows (internal/instrument), so that its neighbors are not ignored along with it.
func ignoreTarget(r *runner.MutantResult) string {
	switch r.Mutator {
	case mutators.RORName, mutators.AORName, mutators.LORName:
		return r.Mutator + ":" + r.Original + "→" + r.Replacement
	case mutators.CondName:
		return r.Mutator + ":" + r.Replacement
	}
	return r.Mutator
}

// parsedFile is a source file with its functions and methods in source order.
type parsedFile struct {
	fset  *token.FileSet
	lines []string
	funcs []*ast.FuncDecl
}

// parsedFiles caches the files that have been parsed. A file that could not be read or parsed is nil.
type parsedFiles map[string]*parsedFile

func (p parsedFiles) get(path string) *parsedFile {
	if f, ok := p[path]; ok {
		return f
	}
	p[path] = nil
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	f := &parsedFile{fset: token.NewFileSet()}
	file, err := parser.ParseFile(f.fset, path, b, parser.SkipObjectResolution)
	if err != nil {
		return nil
	}
	f.lines = strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	for _, d := range file.Decls {
		if d, ok := d.(*ast.FuncDecl); ok {
			f.funcs = append(f.funcs, d)
		}
	}
	p[path] = f
	return f
}

// enclosing returns the function or method that contains pos, or nil if there is none (as in the
// initialization of a package variable) or if the file cannot be read or parsed. File is not set.
func (p parsedFiles) enclosing(pos token.Position) *agentFunction {
	f := p.get(pos.Filename)
	if f == nil {
		return nil
	}
	// Positions of mutants ignore //line.
	position := func(p token.Pos) token.Position { return f.fset.PositionFor(p, false) }
	for _, d := range f.funcs {
		start, end := position(d.Pos()), position(d.End())
		if pos.Offset < start.Offset || pos.Offset >= end.Offset {
			continue
		}
		signatureEnd := start.Line
		if d.Body != nil {
			signatureEnd = position(d.Body.Lbrace).Line
		}
		return &agentFunction{
			Name:      funcName(d),
			StartLine: start.Line,
			EndLine:   end.Line,
			Source:    excerpt(f.lines, start.Line, signatureEnd, end.Line, pos.Line),
		}
	}
	return nil
}

// funcName returns the name of a function, or that of a method with its receiver type, as in
// (*T).M.
func funcName(d *ast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return d.Name.Name
	}
	recv := types.ExprString(d.Recv.List[0].Type)
	if strings.HasPrefix(recv, "*") {
		recv = "(" + recv + ")"
	}
	return recv + "." + d.Name.Name
}

// excerpt returns the lines from start to end (from 1, inclusive) of a function whose signature ends
// at signatureEnd. If there are more than maxFunctionLines, it keeps only the signature, the lines
// around line, and the last line, and puts a comment with the line numbers in place of the others.
func excerpt(lines []string, start, signatureEnd, end, line int) string {
	if end-start+1 <= maxFunctionLines {
		return strings.Join(lines[start-1:end], "\n")
	}
	var out []string
	next := start // the first line not handled yet
	for _, keep := range [][2]int{{start, signatureEnd}, {line - contextLines, line + contextLines}, {end, end}} {
		from, to := max(keep[0], next), min(keep[1], end)
		if from > to {
			continue
		}
		if from > next {
			out = append(out, fmt.Sprintf("// ... lines %d-%d omitted ...", next, from-1))
		}
		out = append(out, lines[from-1:to]...)
		next = to + 1
	}
	return strings.Join(out, "\n")
}
