package report

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/instrument"
	"github.com/ethiner/gomutator/internal/runner"
)

func TestText(t *testing.T) {
	mk := func(line int, st runner.Status, tests []string, all bool) runner.MutantResult {
		return runner.MutantResult{
			Mutant: instrument.Mutant{
				Pos:     token.Position{Filename: filepath.Join("dir", "a.go"), Line: line, Column: 3},
				Mutator: "ROR", Original: "<", Replacement: "<=",
			},
			Status: st, Tests: tests, AllTests: all,
		}
	}
	rep := &runner.Report{
		Results: []runner.MutantResult{
			mk(1, runner.Killed, []string{"TestA"}, false),
			mk(2, runner.Survived, []string{"TestA", "TestB"}, false),
			mk(3, runner.Killed, []string{"TestA", "TestB"}, true),
			mk(4, runner.NoCoverage, nil, false),
		},
		Builds: 1, CoverBuilds: 1, TestRuns: 3,
	}
	rep.Results[1].Reused = true
	rep.Reused = 1
	ce := mk(5, runner.CompileError, nil, false)
	ce.Reason = "cannot use x"
	rep.Results = append(rep.Results, ce)
	named, all := mk(6, runner.Killed, []string{"TestA", "TestB"}, false), mk(7, runner.Killed, []string{"TestA", "TestB"}, true)
	named.KilledBy, named.KilledBySub, named.Reused = "TestB", "TestB/x_<_1", true
	all.KilledBy = "example.com/q.TestA"
	rep.Results = append(rep.Results, named, all)
	var buf bytes.Buffer
	Text(&buf, "dir", rep)
	out := buf.String()
	for _, want := range []string{
		"Killed       a.go:1:3 ROR < → <= (tests: 1)\n",
		"Survived     a.go:2:3 ROR < → <= (tests: 2) [reused]\n",
		"Killed       a.go:3:3 ROR < → <= (all tests)\n",
		"NoCoverage   a.go:4:3 ROR < → <=\n",
		"CompileError a.go:5:3 ROR < → <= (cannot use x)\n",
		"Killed       a.go:6:3 ROR < → <= (tests: 2; killed by TestB/x_<_1) [reused]\n",
		"Killed       a.go:7:3 ROR < → <= (all tests; killed by example.com/q.TestA)\n",
		// CompileError is not in the denominator, so 4 / 6 = 66.7%.
		"Mutants: 7 (Killed 4, Survived 1, Timeout 0, NoCoverage 1, CompileError 1). Score: 66.7% of 6 (excluding CompileError)",
		"runs with a mutant active: 3, mutants reused from previous results: 1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not contain %q:\n%s", want, out)
		}
	}
}

// TestKilledBySub checks that only text shows the subtest that failed. The test ids in json are those of
// top-level tests, and github and agent do not list detected mutants.
func TestKilledBySub(t *testing.T) {
	dir := t.TempDir()
	outputs := func(sub string) map[string]string {
		results := wideResults(t, dir)
		results[0].KilledBySub = sub
		rep := &runner.Report{Results: results}
		var text, js, github, agent bytes.Buffer
		Text(&text, dir, rep)
		if err := errors.Join(JSON(&js, dir, rep, "1"), GitHub(&github, dir, "", rep), Agent(&agent, dir, rep, "1", AgentOptions{})); err != nil {
			t.Fatal(err)
		}
		return map[string]string{"text": text.String(), "json": js.String(), "github": github.String(), "agent": agent.String()}
	}
	without, with := outputs(""), outputs("TestB/case")
	for format, out := range with {
		if want := format != "text"; (out == without[format]) != want || strings.Contains(out, "TestB/case") == want {
			t.Errorf("%s with a subtest:\n%s\nwithout one:\n%s", format, out, without[format])
		}
	}
}

func TestTextOutsideDir(t *testing.T) {
	root := t.TempDir()
	rep := &runner.Report{Results: []runner.MutantResult{{
		Mutant: instrument.Mutant{
			Pos:     token.Position{Filename: filepath.Join(root, "a.go"), Line: 2, Column: 3},
			Mutator: "ROR", Original: "<", Replacement: "<=",
		},
		Status: runner.Survived, Tests: []string{"TestA"},
	}}}
	var buf bytes.Buffer
	Text(&buf, filepath.Join(root, "sub"), rep)
	if want := "Survived     ../a.go:2:3 ROR < → <= (tests: 1)\n"; !strings.Contains(buf.String(), want) {
		t.Errorf("output does not contain %q:\n%s", want, buf.String())
	}
}

func TestTextSince(t *testing.T) {
	var buf bytes.Buffer
	Text(&buf, "dir", &runner.Report{Since: "main", Total: 20})
	if got, want := buf.String(), "--since main: none of the 20 mutants overlap the changes\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
	// If the only changes are in files excluded by --exclude-files, the line with the number of
	// excluded files is printed too (Text used to return after the line saying that no mutant
	// overlaps the changes, so nobody could see that a pattern that was too broad had excluded all
	// the changes).
	buf.Reset()
	Text(&buf, "dir", &runner.Report{Since: "main", Total: 20, ExcludedFiles: 1, ExcludedMutants: 2})
	if got, want := buf.String(), "--since main: none of the 20 mutants overlap the changes\nFiles excluded by --exclude-files: 1 (mutants: 2; neither evaluated nor reported)\n"; got != want {
		t.Errorf("only excluded files: output = %q, want %q", got, want)
	}
	buf.Reset()
	Text(&buf, "dir", &runner.Report{Since: "main", Total: 20, Results: []runner.MutantResult{{Status: runner.Killed}}})
	if !strings.HasPrefix(buf.String(), "--since main: of 20 mutants, evaluated the 1 that overlap the changes\n") {
		t.Errorf("output = %q", buf.String())
	}
}

// TestSelectedLine checks the line about the mutants that --since and --only leave, with each of them
// and with both. (Text and GitHub print it first.)
func TestSelectedLine(t *testing.T) {
	keys := []string{"k1", "k2"}
	results := []runner.MutantResult{{Status: runner.Killed}, {Status: runner.Ignored}}
	for _, tt := range []struct {
		rep  runner.Report
		want string
	}{
		{runner.Report{Only: keys, Results: results[:1]}, "--only: of 20 mutants, evaluated the 1 that match the given keys"},
		{runner.Report{Only: keys, Results: results}, "--only: of 20 mutants, 2 match the given keys and 1 were evaluated (1 Ignored were not)"},
		{runner.Report{Only: keys, Results: results[:1], DryRun: true}, "--only: of 20 mutants, 1 match the given keys"},
		{runner.Report{Since: "main", Results: results}, "--since main: of 20 mutants, 2 overlap the changes and 1 were evaluated (1 Ignored were not)"},
		{runner.Report{Since: "main", Only: keys, Results: results[:1]}, "--since main --only: of 20 mutants, evaluated the 1 that overlap the changes and match the given keys"},
		{runner.Report{Since: "main", IncludeTestChanges: true, Results: results[:1]}, "--since main --include-test-changes: of 20 mutants, evaluated the 1 that overlap the changes or are (or were) covered by a changed test"},
		{runner.Report{Since: "main", IncludeTestChanges: true}, "--since main --include-test-changes: none of the 20 mutants overlap the changes or are (or were) covered by a changed test"},
		{runner.Report{Since: "main", IncludeTestChanges: true, Only: keys, Results: results}, "--since main --include-test-changes --only: of 20 mutants, 2 match the given keys and overlap the changes or are (or were) covered by a changed test and 1 were evaluated (1 Ignored were not)"},
	} {
		tt.rep.Total = 20
		var text, github bytes.Buffer
		Text(&text, "dir", &tt.rep)
		if got, _, _ := strings.Cut(text.String(), "\n"); got != tt.want {
			t.Errorf("text: got %q, want %q", got, tt.want)
		}
		if tt.rep.DryRun {
			continue // the CLI does not allow --format github
		}
		if err := GitHub(&github, "dir", "", &tt.rep); err != nil {
			t.Fatal(err)
		}
		if got, _, _ := strings.Cut(github.String(), "\n"); got != tt.want {
			t.Errorf("github: got %q, want %q", got, tt.want)
		}
	}
}

// wideSrc is a source with Japanese text (3 bytes and 1 UTF-16 unit per character) and an emoji (4
// bytes and 2 UTF-16 units) before the comparison. The byte column and the UTF-16 column differ by
// 6.
const wideSrc = "package p\n\nfunc F(x int) bool { return \"日本😀\" != \"\" && x < 1 }\n"

// wideResults writes wideSrc to dir/a.go and returns the results of ROR mutants at the < of x < 1.
func wideResults(t *testing.T, dir string) []runner.MutantResult {
	t.Helper()
	path := filepath.Join(dir, "a.go")
	if err := os.WriteFile(path, []byte(wideSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	off := strings.Index(wideSrc, "x < 1") + 2
	lineStart := strings.LastIndex(wideSrc[:off], "\n") + 1
	pos := token.Position{Filename: path, Offset: off, Line: 3, Column: off - lineStart + 1}
	end := pos
	end.Offset++
	end.Column++
	mk := func(key, repl string, st runner.Status) runner.MutantResult {
		return runner.MutantResult{
			Mutant: instrument.Mutant{Key: key, PkgPath: "example.com/p", Pos: pos, End: end, Mutator: "ROR", Original: "<", Replacement: repl},
			Status: st,
		}
	}
	killed := mk("k1", "<=", runner.Killed)
	killed.Tests, killed.KilledBy = []string{"TestA", "TestB"}, "TestB"
	survived := mk("k2", ">", runner.Survived)
	survived.Tests = []string{"TestA"}
	noCov := mk("k3", ">=", runner.NoCoverage)
	compileErr := mk("k4", "==", runner.CompileError)
	compileErr.Reason = "a: b, c"
	return []runner.MutantResult{killed, survived, noCov, compileErr}
}

// wantCol is the column of the < in wideSrc, counted in UTF-16 units.
var wantCol = len([]rune(`func F(x int) bool { return "日本😀" != "" && x `)) + 1 + 1 // the emoji is 2 units

// statuses holds the values of MutantStatus in mutation-testing-report-schema.
var statuses = []string{"Killed", "Survived", "NoCoverage", "CompileError", "RuntimeError", "Timeout", "Ignored", "Pending"}

// checkSchema checks that data has the required fields of mutation-testing-report-schema
// (schemaVersion 2) and that the values are in range. To avoid another dependency, the checks are
// written out by hand instead of using a JSON Schema validator. It returns the number of mutants.
func checkSchema(t *testing.T, data []byte) int {
	t.Helper()
	var r struct {
		SchemaVersion *string `json:"schemaVersion"`
		Thresholds    *struct {
			High *int `json:"high"`
			Low  *int `json:"low"`
		} `json:"thresholds"`
		Files map[string]*struct {
			Language *string `json:"language"`
			Source   *string `json:"source"`
			Mutants  []*struct {
				ID          *string `json:"id"`
				MutatorName *string `json:"mutatorName"`
				Location    *struct {
					Start *struct{ Line, Column int } `json:"start"`
					End   *struct{ Line, Column int } `json:"end"`
				} `json:"location"`
				Status    *string  `json:"status"`
				CoveredBy []string `json:"coveredBy"`
				KilledBy  []string `json:"killedBy"`
			} `json:"mutants"`
		} `json:"files"`
		TestFiles map[string]*struct {
			Tests []*struct {
				ID   *string `json:"id"`
				Name *string `json:"name"`
			} `json:"tests"`
		} `json:"testFiles"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, data)
	}
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(data, &raw)
	if string(raw["files"]) == "null" || r.Files == nil {
		t.Fatalf("files must be an object: %s", raw["files"])
	}
	if r.SchemaVersion == nil || *r.SchemaVersion != "2" {
		t.Errorf("schemaVersion = %v, want \"2\"", r.SchemaVersion)
	}
	if r.Thresholds == nil || r.Thresholds.High == nil || r.Thresholds.Low == nil ||
		*r.Thresholds.Low < 0 || *r.Thresholds.High > 100 || *r.Thresholds.Low > *r.Thresholds.High {
		t.Errorf("invalid thresholds: %s", raw["thresholds"])
	}
	testIDs := map[string]bool{}
	for key, tf := range r.TestFiles {
		if tf == nil || tf.Tests == nil {
			t.Errorf("testFiles[%q] has no tests", key)
			continue
		}
		for _, tt := range tf.Tests {
			if tt.ID == nil || tt.Name == nil {
				t.Errorf("a test in testFiles[%q] has no id or name", key)
				continue
			}
			testIDs[*tt.ID] = true
		}
	}
	n := 0
	ids := map[string]bool{}
	for name, f := range r.Files {
		if strings.Contains(name, `\`) {
			t.Errorf("file keys must use / as the separator: %q", name)
		}
		if f.Language == nil || f.Source == nil || f.Mutants == nil {
			t.Errorf("files[%q] lacks language, source or mutants", name)
			continue
		}
		for _, m := range f.Mutants {
			n++
			if m.ID == nil || m.MutatorName == nil || m.Location == nil || m.Status == nil ||
				m.Location.Start == nil || m.Location.End == nil {
				t.Errorf("a mutant in files[%q] lacks a required field", name)
				continue
			}
			if ids[*m.ID] {
				t.Errorf("duplicate mutant id: %s", *m.ID)
			}
			ids[*m.ID] = true
			if !slices.Contains(statuses, *m.Status) {
				t.Errorf("status %q is not in the schema", *m.Status)
			}
			s, e := m.Location.Start, m.Location.End
			if s.Line < 1 || s.Column < 1 || e.Line < s.Line || (e.Line == s.Line && e.Column <= s.Column) {
				t.Errorf("invalid location: from %+v to %+v", *s, *e)
			}
			for _, id := range append(slices.Clone(m.CoveredBy), m.KilledBy...) {
				if !testIDs[id] {
					t.Errorf("test id %q is not in testFiles", id)
				}
			}
		}
	}
	return n
}

// TestJSONCrossPackage checks that for a test of another package (--cross-package; it is in Tests
// as "<package path>.<test name>"), the id and the key of testFiles use the package of the test.
func TestJSONCrossPackage(t *testing.T) {
	dir := t.TempDir()
	results := wideResults(t, dir)
	// TestB is a test of q, another package that links p.
	results[0].Tests, results[0].KilledBy = []string{"TestA", "example.com/p/q.TestB"}, "example.com/p/q.TestB"
	var buf bytes.Buffer
	if err := JSON(&buf, dir, &runner.Report{Results: results}, "1.2.3"); err != nil {
		t.Fatal(err)
	}
	if n := checkSchema(t, buf.Bytes()); n != 4 {
		t.Errorf("got %d mutants, want 4", n)
	}
	var got mteReport
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	m := got.Files["a.go"].Mutants[0]
	if !slices.Equal(m.CoveredBy, []string{"example.com/p.TestA", "example.com/p/q.TestB"}) || !slices.Equal(m.KilledBy, []string{"example.com/p/q.TestB"}) {
		t.Errorf("coveredBy = %q, killedBy = %q", m.CoveredBy, m.KilledBy)
	}
	p, q := got.TestFiles["example.com/p"], got.TestFiles["example.com/p/q"]
	if len(got.TestFiles) != 2 || p == nil || !slices.Equal(p.Tests, []mteTest{{"example.com/p.TestA", "TestA"}}) ||
		q == nil || !slices.Equal(q.Tests, []mteTest{{"example.com/p/q.TestB", "TestB"}}) {
		t.Errorf("testFiles = %+v", got.TestFiles)
	}
}

func TestJSON(t *testing.T) {
	dir := t.TempDir()
	rep := &runner.Report{Results: wideResults(t, dir)}
	var buf bytes.Buffer
	if err := JSON(&buf, dir, rep, "1.2.3"); err != nil {
		t.Fatal(err)
	}
	if n := checkSchema(t, buf.Bytes()); n != 4 {
		t.Errorf("got %d mutants, want 4", n)
	}
	var got mteReport
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	f := got.Files["a.go"]
	if f == nil || f.Source != wideSrc || f.Language != "go" {
		t.Fatalf("files[a.go] = %+v", f)
	}
	m := f.Mutants[0]
	if m.ID != "k1" || m.Replacement != "<=" || m.Status != "Killed" || m.Description != "ROR: < → <=" {
		t.Errorf("first mutant = %+v", m)
	}
	if want := (mteLocation{Start: mtePosition{3, wantCol}, End: mtePosition{3, wantCol + 1}}); m.Location != want {
		t.Errorf("location = %+v, want %+v (byte column: %d)", m.Location, want, rep.Results[0].Pos.Column)
	}
	if !slices.Equal(m.CoveredBy, []string{"example.com/p.TestA", "example.com/p.TestB"}) || !slices.Equal(m.KilledBy, []string{"example.com/p.TestB"}) {
		t.Errorf("coveredBy = %q, killedBy = %q", m.CoveredBy, m.KilledBy)
	}
	if f.Mutants[2].CoveredBy != nil || f.Mutants[3].StatusReason != "a: b, c" {
		t.Errorf("NoCoverage and CompileError = %+v, %+v", f.Mutants[2], f.Mutants[3])
	}
	if got.Framework.Name != "gomutator" || got.Framework.Version != "1.2.3" || got.ProjectRoot != dir {
		t.Errorf("framework = %+v, projectRoot = %q", got.Framework, got.ProjectRoot)
	}
	if tf := got.TestFiles["example.com/p"]; tf == nil || len(tf.Tests) != 2 || tf.Tests[0] != (mteTest{"example.com/p.TestA", "TestA"}) {
		t.Errorf("testFiles = %+v", got.TestFiles)
	}
}

// TestJSONTestFilesSorted checks that the tests in testFiles are sorted by name. The names are
// collected in a map, so with only two names they can come out in that order by chance even without
// sorting (this made the verdict of a mutant flaky). It uses 30 names and checks the whole order.
func TestJSONTestFilesSorted(t *testing.T) {
	dir := t.TempDir()
	results := wideResults(t, dir)[:1] // only the Killed one
	var want []string
	for i := range 30 {
		want = append(want, "Test"+strconv.Itoa(10+i))
	}
	// Pass them in reverse order of name.
	results[0].Tests, results[0].KilledBy = slices.Clone(want), want[0]
	slices.Reverse(results[0].Tests)
	var buf bytes.Buffer
	if err := JSON(&buf, dir, &runner.Report{Results: results}, "dev"); err != nil {
		t.Fatal(err)
	}
	var got mteReport
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	var names []string
	if tf := got.TestFiles["example.com/p"]; tf != nil {
		for _, tt := range tf.Tests {
			names = append(names, tt.Name)
		}
	}
	if !slices.Equal(names, want) {
		t.Errorf("tests in testFiles = %q, want %q", names, want)
	}
}

// TestJSONEmpty checks that the JSON matches the schema even when --since leaves no mutants.
func TestJSONEmpty(t *testing.T) {
	var buf bytes.Buffer
	if err := JSON(&buf, t.TempDir(), &runner.Report{Since: "main", Total: 3}, "dev"); err != nil {
		t.Fatal(err)
	}
	if n := checkSchema(t, buf.Bytes()); n != 0 {
		t.Errorf("got %d mutants, want 0", n)
	}
	if strings.Contains(buf.String(), "testFiles") || !strings.Contains(buf.String(), `"files": {}`) {
		t.Errorf("output = %s", buf.String())
	}
}

func TestGitHub(t *testing.T) {
	dir := t.TempDir()
	rep := &runner.Report{Results: wideResults(t, dir), Builds: 1, CoverBuilds: 1, TestRuns: 2}
	var buf bytes.Buffer
	if err := GitHub(&buf, dir, "sub/", rep); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	want := []string{
		// file= is relative to the root of the repository. Columns are counted in UTF-16 units.
		"::warning file=sub/a.go,line=3,col=" + strconv.Itoa(wantCol) + ",endLine=3,endColumn=" + strconv.Itoa(wantCol+1) +
			",title=gomutator Survived::ROR < → > survived (1 test(s) ran and passed)",
		"::warning file=sub/a.go,line=3,col=" + strconv.Itoa(wantCol) + ",endLine=3,endColumn=" + strconv.Itoa(wantCol+1) +
			",title=gomutator NoCoverage::ROR < → >= is not covered by any test",
		"::notice title=gomutator::Mutants: 4 (Killed 1, Survived 1, Timeout 0, NoCoverage 1, CompileError 1). Score: 33.3%25 of 3 (excluding CompileError)",
		"Builds: 1 (for coverage: 1), runs with a mutant active: 2, mutants reused from previous results: 0",
	}
	if !slices.Equal(lines, want) {
		t.Errorf("output =\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

// TestStatsLineInfection checks that the numbers of infection recording runs and alone checks are
// added to the statistics line only when there are any.
func TestStatsLineInfection(t *testing.T) {
	base := "Builds: 3 (for coverage: 1), runs with a mutant active: 5, mutants reused from previous results: 0"
	for _, tc := range []struct {
		records, skips, checks int
		want                   string
	}{
		{0, 0, 0, base},
		{4, 0, 0, base + ", infection recording runs: 4"},
		{4, 0, 2, base + ", infection recording runs: 4, alone checks: 2"},
		{6, 2, 0, base + ", infection recording runs: 6 (runs with varied map order skipped: 2)"},
	} {
		rep := &runner.Report{Builds: 3, CoverBuilds: 1, TestRuns: 5, RecordRuns: tc.records, RecordSkips: tc.skips, AloneChecks: tc.checks}
		if got := statsLine(rep); got != tc.want {
			t.Errorf("%d recording runs, %d alone checks: %q, want %q", tc.records, tc.checks, got, tc.want)
		}
	}
}

// TestGitHubMultiline checks that a range over several lines (such as a deleted statement) gets no
// columns.
func TestGitHubMultiline(t *testing.T) {
	dir := t.TempDir()
	src := "package p\n\nfunc F() {\n\tg(1,\n\t\t2)\n}\n"
	path := filepath.Join(dir, "a.go")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	start := strings.Index(src, "g(1")
	r := runner.MutantResult{
		Mutant: instrument.Mutant{
			Pos:     token.Position{Filename: path, Offset: start, Line: 4, Column: 2},
			End:     token.Position{Filename: path, Offset: strings.Index(src, "2)") + 2, Line: 5, Column: 5},
			Mutator: "STMT", Original: "statement", Replacement: "deleted",
		},
		Status: runner.Survived, Tests: []string{"TestF"},
	}
	var buf bytes.Buffer
	if err := GitHub(&buf, dir, "", &runner.Report{Results: []runner.MutantResult{r}}); err != nil {
		t.Fatal(err)
	}
	want := "::warning file=a.go,line=4,endLine=5,title=gomutator Survived::STMT statement → deleted survived (1 test(s) ran and passed)\n"
	if got := strings.SplitAfter(buf.String(), "\n")[0]; got != want {
		t.Errorf("first line = %q, want %q", got, want)
	}
}

// TestGitHubSinceNone checks that when --since leaves no mutants, only the line saying so is printed
// (followed by the count of excluded files, if there are any).
func TestGitHubSinceNone(t *testing.T) {
	var buf bytes.Buffer
	if err := GitHub(&buf, t.TempDir(), "", &runner.Report{Since: "main", Total: 20}); err != nil {
		t.Fatal(err)
	}
	if got, want := buf.String(), "--since main: none of the 20 mutants overlap the changes\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
	// If the only changes are in files excluded by --exclude-files, the line with the number of
	// excluded files is printed too.
	buf.Reset()
	if err := GitHub(&buf, t.TempDir(), "", &runner.Report{Since: "main", Total: 20, ExcludedFiles: 1, ExcludedMutants: 2}); err != nil {
		t.Fatal(err)
	}
	if got, want := buf.String(), "--since main: none of the 20 mutants overlap the changes\nFiles excluded by --exclude-files: 1 (mutants: 2; neither evaluated nor reported)\n"; got != want {
		t.Errorf("only excluded files: output = %q, want %q", got, want)
	}
}

func TestEscape(t *testing.T) {
	if got, want := escapeData("50%\r\na:b,c"), "50%25%0D%0Aa:b,c"; got != want {
		t.Errorf("escapeData = %q, want %q", got, want)
	}
	if got, want := escapeProperty("50%\r\na:b,c"), "50%25%0D%0Aa%3Ab%2Cc"; got != want {
		t.Errorf("escapeProperty = %q, want %q", got, want)
	}
}

// TestJSONSample evaluates testdata/sample with all the mutators, writes the results as JSON, and
// checks that the JSON has the required fields of the schema and that the number of mutants and the
// verdicts are those of testdata/sample/README.md.
func TestJSONSample(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	dir, err := filepath.Abs(filepath.Join("..", "..", "testdata", "sample"))
	if err != nil {
		t.Fatal(err)
	}
	rep, err := runner.Run(context.Background(), runner.Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := JSON(&buf, dir, rep, "test"); err != nil {
		t.Fatal(err)
	}
	if n := checkSchema(t, buf.Bytes()); n != 34 {
		t.Errorf("got %d mutants, want 34 (testdata/sample/README.md)", n)
	}
	var got mteReport
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for _, m := range got.Files["sample.go"].Mutants {
		count[m.Status]++
	}
	if count["Survived"] != 4 || count["Killed"] != 30 {
		t.Errorf("counts per status = %v, want Survived 4, Killed 30", count)
	}
}

// uninfectedResults returns wideResults with its Survived result marked as uninfected.
func uninfectedResults(t *testing.T, dir string) []runner.MutantResult {
	rs := wideResults(t, dir)
	rs[1].Narrowed, rs[1].Uninfected = true, true
	return rs
}

// TestTextUninfected checks that a Survived mutant whose value no test changed is reported both at
// the end of its line and in the count line at the end.
func TestTextUninfected(t *testing.T) {
	dir := t.TempDir()
	rep := &runner.Report{Results: uninfectedResults(t, dir), TestRuns: 1}
	var buf bytes.Buffer
	Text(&buf, dir, rep)
	out := buf.String()
	for _, want := range []string{
		"Survived     a.go:3:",
		" ROR < → > (tests: 1; value unchanged while recording)",
		"Survived: 1, of which 1 are covered by tests but had no test change the value at the mutation site in the recording runs (slow tests were not run; fast tests were run and passed). The tests may lack an input that changes the value, or the expression may never be evaluated. If the value at the site depends on map order or time, it may still change in runs that were not recorded.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not contain %q:\n%s", want, out)
		}
	}
	// Without the mark, the count line is not printed.
	buf.Reset()
	Text(&buf, dir, &runner.Report{Results: wideResults(t, dir)})
	if strings.Contains(buf.String(), "value unchanged while recording") || strings.Contains(buf.String(), "had no test change the value") {
		t.Errorf("printed without the mark:\n%s", buf.String())
	}
}

// TestJSONUninfected checks that statusReason holds the reason for a Survived mutant whose value no
// test changed.
func TestJSONUninfected(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	if err := JSON(&buf, dir, &runner.Report{Results: uninfectedResults(t, dir)}, "1.2.3"); err != nil {
		t.Fatal(err)
	}
	if n := checkSchema(t, buf.Bytes()); n != 4 {
		t.Errorf("got %d mutants, want 4", n)
	}
	var got mteReport
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	m := got.Files["a.go"].Mutants[1]
	if m.Status != "Survived" || m.StatusReason != uninfectedReason || !slices.Equal(m.CoveredBy, []string{"example.com/p.TestA"}) {
		t.Errorf("Survived = %+v", m)
	}
	if r := got.Files["a.go"].Mutants[0].StatusReason; r != "" {
		t.Errorf("statusReason of Killed = %q", r)
	}
}

// TestHitLimit checks that text and json mark a Timeout that was stopped before its time limit, also
// if it was reused, and no other one.
func TestHitLimit(t *testing.T) {
	dir := t.TempDir()
	rs := wideResults(t, dir)
	rs = append(rs[:2:2], rs[1], rs[1])
	for i := range rs[1:] {
		rs[i+1].Status, rs[i+1].Key = runner.Timeout, fmt.Sprintf("timeout%d", i)
	}
	rs[1].HitLimit, rs[2].HitLimit, rs[2].Reused = true, true, true
	rep := &runner.Report{Results: rs}
	var text, js bytes.Buffer
	Text(&text, dir, rep)
	for i, want := range []string{" (tests: 1; hit limit)", " (tests: 1; hit limit) [reused]", " (tests: 1)"} {
		if line := strings.Split(text.String(), "\n")[i+1]; !strings.HasPrefix(line, "Timeout ") || !strings.HasSuffix(line, want) {
			t.Errorf("line %q, want a Timeout that ends with %q", line, want)
		}
	}
	if err := JSON(&js, dir, rep, "1.2.3"); err != nil {
		t.Fatal(err)
	}
	checkSchema(t, js.Bytes())
	var got mteReport
	if err := json.Unmarshal(js.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"", hitLimitReason, hitLimitReason, ""} {
		if m := got.Files["a.go"].Mutants[i]; m.StatusReason != want {
			t.Errorf("%s: statusReason %q, want %q", m.Status, m.StatusReason, want)
		}
	}
}

// TestGitHubUninfected checks that the annotation of a Survived mutant whose value no test changed
// says so.
func TestGitHubUninfected(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	if err := GitHub(&buf, dir, "", &runner.Report{Results: uninfectedResults(t, dir)}); err != nil {
		t.Fatal(err)
	}
	want := ",title=gomutator Survived::ROR < → > survived (covered by 1 test(s), but no test changed the value in the recording runs. The tests may lack an input that changes the value, or the expression may never be evaluated. If the value at the site depends on map order or time, it may still change in runs that were not recorded.)"
	if !strings.Contains(buf.String(), want) {
		t.Errorf("output does not contain %q:\n%s", want, buf.String())
	}
}

// TestUndetectable checks that every format says of a Survived mutant that is equivalent that it was
// not run, and nothing about the recordings.
func TestUndetectable(t *testing.T) {
	dir := t.TempDir()
	rs := uninfectedResults(t, dir)
	for i := range rs {
		rs[i].Equivalent = true // no effect on the mutants with other verdicts
	}
	rep := &runner.Report{Results: rs}
	var text, js, gh bytes.Buffer
	Text(&text, dir, rep)
	if err := JSON(&js, dir, rep, "1.2.3"); err != nil {
		t.Fatal(err)
	}
	if err := GitHub(&gh, dir, "", rep); err != nil {
		t.Fatal(err)
	}
	const hint = "It is proven from the code that the mutation does not change what the program does, so no test can detect it."
	for _, c := range []struct{ name, out, want string }{
		{"text", text.String(), " ROR < → > (tests: 1; equivalent, not run)\n"},
		{"text", text.String(), "\nSurvived: 1, of which 1 were not run. " + hint + "\n"},
		{"json", js.String(), `"statusReason": "Covered by tests, but not run. (` + hint + `)"`},
		{"github", gh.String(), ",title=gomutator Survived::ROR < → > survived (covered by 1 test(s), but not run. " + hint + ")\n"},
	} {
		if n := strings.Count(c.out, c.want); n != 1 {
			t.Errorf("%s: %q appears %d times, want once:\n%s", c.name, c.want, n, c.out)
		}
		if strings.Contains(c.out, "recording") {
			t.Errorf("%s: the output mentions the recording:\n%s", c.name, c.out)
		}
	}
	checkSchema(t, js.Bytes())
}

// TestNarrowedSurvived checks that a Survived mutant for which some of the covering tests were not
// run, because they did not change the value while recording (Narrowed but not Uninfected), is not
// reported as "all tests passed".
func TestNarrowedSurvived(t *testing.T) {
	dir := t.TempDir()
	rs := wideResults(t, dir)
	rs[1].Narrowed = true
	rep := &runner.Report{Results: rs, TestRuns: 1}
	var gh bytes.Buffer
	if err := GitHub(&gh, dir, "", rep); err != nil {
		t.Fatal(err)
	}
	want := "ROR < → > survived (covered by 1 test(s); only the fast tests and those that changed the value in the recording runs were run, and all of them passed. The others did not change the value in the recording runs, so they were not run)"
	if !strings.Contains(gh.String(), want) {
		t.Errorf("GitHub output does not contain %q:\n%s", want, gh.String())
	}
	var txt bytes.Buffer
	Text(&txt, dir, rep)
	if want := " ROR < → > (tests: 1; only infected and fast tests were run)"; !strings.Contains(txt.String(), want) {
		t.Errorf("text output does not contain %q:\n%s", want, txt.String())
	}
	var js bytes.Buffer
	if err := JSON(&js, dir, rep, "1.2.3"); err != nil {
		t.Fatal(err)
	}
	var got mteReport
	if err := json.Unmarshal(js.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if m := got.Files["a.go"].Mutants[1]; m.StatusReason != narrowedReason {
		t.Errorf("statusReason = %q, want %q", m.StatusReason, narrowedReason)
	}
}

// TestTextDryRun checks that the results of a dry run are printed as the list of mutants and the
// counts per mutator and per package.
func TestTextDryRun(t *testing.T) {
	mk := func(pkg, file string, line int, mutator string) runner.MutantResult {
		return runner.MutantResult{
			Mutant: instrument.Mutant{
				PkgPath: pkg, Pos: token.Position{Filename: filepath.Join("dir", file), Line: line, Column: 2},
				Mutator: mutator, Original: "statement", Replacement: "deleted",
			},
			Status: runner.Pending,
		}
	}
	rep := &runner.Report{DryRun: true, Total: 3, Results: []runner.MutantResult{
		mk("example.com/a", "a.go", 1, "STMT"),
		mk("example.com/a", "a.go", 2, "ROR"),
		mk("example.com/b", "b/b.go", 3, "STMT"),
	}}
	var buf bytes.Buffer
	Text(&buf, "dir", rep)
	out := buf.String()
	for _, want := range []string{
		"Pending      a.go:1:2 STMT statement → deleted\n",
		"Pending      b/b.go:3:2 STMT statement → deleted\n",
		"dry-run: mutants to evaluate: 3 (ROR 1, AOR 0, LOR 0, NOT 0, COND 0, STMT 2, ZERO 0). Nothing was built or tested\n",
		"  example.com/a: 2\n  example.com/b: 1\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not contain %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Score:") {
		t.Errorf("dry-run printed a score:\n%s", out)
	}

	// Together with --since.
	buf.Reset()
	rep.Since, rep.Total = "main", 10
	Text(&buf, "dir", rep)
	if !strings.HasPrefix(buf.String(), "--since main: of 10 mutants, 3 overlap the changes\n") {
		t.Errorf("output = %q", buf.String())
	}
	buf.Reset()
	Text(&buf, "dir", &runner.Report{DryRun: true, Since: "main", Total: 10})
	if got, want := buf.String(), "--since main: none of the 10 mutants overlap the changes\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

// TestJSONDryRun checks that the JSON of a dry run uses the Pending status of the schema and has
// the required fields.
func TestJSONDryRun(t *testing.T) {
	dir := t.TempDir()
	results := wideResults(t, dir)
	for i := range results {
		results[i].Status, results[i].Tests, results[i].KilledBy, results[i].Reason = runner.Pending, nil, "", ""
	}
	var buf bytes.Buffer
	if err := JSON(&buf, dir, &runner.Report{DryRun: true, Results: results}, "test"); err != nil {
		t.Fatal(err)
	}
	checkSchema(t, buf.Bytes())
	if n := strings.Count(buf.String(), `"status": "Pending"`); n != len(results) {
		t.Errorf("got %d Pending, want %d:\n%s", n, len(results), buf.String())
	}
}

// TestTextIgnored checks that a mutant ignored by a directive is printed with its reason, counted
// in the score line, and excluded from the score.
func TestTextIgnored(t *testing.T) {
	mk := func(line int, st runner.Status, reason string) runner.MutantResult {
		return runner.MutantResult{
			Mutant: instrument.Mutant{
				Pos:     token.Position{Filename: filepath.Join("dir", "a.go"), Line: line, Column: 2},
				Mutator: "STMT", Original: "statement", Replacement: "deleted",
			},
			Status: st, Reason: reason, Tests: []string{"TestA"},
		}
	}
	ig := mk(2, runner.Ignored, "logging is not checked")
	ig.Tests = nil
	rep := &runner.Report{Results: []runner.MutantResult{mk(1, runner.Killed, ""), ig}}
	var buf bytes.Buffer
	Text(&buf, "dir", rep)
	out := buf.String()
	for _, want := range []string{
		"Ignored      a.go:2:2 STMT statement → deleted (directive: logging is not checked)\n",
		"Mutants: 2 (Killed 1, Survived 0, Timeout 0, NoCoverage 0, CompileError 0, Ignored 1). Score: 100.0% of 1 (excluding CompileError and Ignored)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not contain %q:\n%s", want, out)
		}
	}

	// --since: of the mutants that overlap the changes, the ignored ones were not evaluated, so the
	// number evaluated excludes them (it used to read as "evaluated 1 (1 of them was not
	// evaluated)"). The line does not nest one "of" inside another.
	buf.Reset()
	rep.Since, rep.Total = "main", 9
	Text(&buf, "dir", rep)
	if want := "--since main: of 9 mutants, 2 overlap the changes and 1 were evaluated (1 Ignored were not)\n"; !strings.HasPrefix(buf.String(), want) {
		t.Errorf("output = %q, want prefix %q", buf.String(), want)
	}
	only := *rep
	only.Results = rep.Results[1:] // only the ignored one
	buf.Reset()
	Text(&buf, "dir", &only)
	if want := "--since main: of 9 mutants, 1 overlap the changes and 0 were evaluated (1 Ignored were not)\n"; !strings.HasPrefix(buf.String(), want) {
		t.Errorf("only ignored: output = %q, want prefix %q", buf.String(), want)
	}

	// dry-run: the number of ignored mutants is added after the number to evaluate.
	buf.Reset()
	rep.Since = ""
	rep.DryRun = true
	rep.Results[0].Status, rep.Results[0].Tests = runner.Pending, nil
	Text(&buf, "dir", rep)
	if want := "dry-run: mutants to evaluate: 1 (ROR 0, AOR 0, LOR 0, NOT 0, COND 0, STMT 1, ZERO 0); also ignored: 1 (directives 1). Nothing was built or tested\n"; !strings.Contains(buf.String(), want) {
		t.Errorf("output does not contain %q:\n%s", want, buf.String())
	}
}

// TestJSONIgnored checks that a mutant ignored by a directive is written with the Ignored status of
// the schema and with the reason in statusReason.
func TestJSONIgnored(t *testing.T) {
	dir := t.TempDir()
	results := wideResults(t, dir)[:1]
	results[0].Status, results[0].Tests, results[0].KilledBy, results[0].Reason = runner.Ignored, nil, "", "table value"
	var buf bytes.Buffer
	if err := JSON(&buf, dir, &runner.Report{Results: results}, "test"); err != nil {
		t.Fatal(err)
	}
	checkSchema(t, buf.Bytes())
	for _, want := range []string{`"status": "Ignored"`, `"statusReason": "table value"`} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("JSON does not contain %s:\n%s", want, buf.String())
		}
	}
}

// TestGitHubIgnored checks that a mutant ignored by a directive gets no annotation and is counted
// in the notice line.
func TestGitHubIgnored(t *testing.T) {
	dir := t.TempDir()
	results := wideResults(t, dir)[:1]
	results[0].Status, results[0].Reason = runner.Ignored, "table value"
	var buf bytes.Buffer
	if err := GitHub(&buf, dir, "", &runner.Report{Results: results}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "::warning") || !strings.Contains(buf.String(), "Ignored 1") {
		t.Errorf("output = %q", buf.String())
	}
}

// skippedCallResult returns the result of a call-only statement skipped by --skip-calls (Ignored).
func skippedCallResult(t *testing.T, dir string) runner.MutantResult {
	t.Helper()
	r := wideResults(t, dir)[0]
	r.Status, r.Tests, r.KilledBy, r.Reason, r.SkippedCall = runner.Ignored, nil, "", "", "log.Println"
	return r
}

// TestSkippedCallsAllFormats checks that call-only statements skipped by --skip-calls are visible
// in every format (they are skipped by default, but github and json did not show them). text has
// the Ignored line and the count line, json has Ignored and statusReason, and github has the count
// line.
func TestSkippedCallsAllFormats(t *testing.T) {
	dir := t.TempDir()
	rep := &runner.Report{Results: []runner.MutantResult{skippedCallResult(t, dir)}}
	line := "Ignored by --skip-calls: 1 (statements that only make a call such as logging, not evaluated by STMT; use --skip-calls none to evaluate them)"

	var buf bytes.Buffer
	Text(&buf, dir, rep)
	for _, want := range []string{" (--skip-calls: log.Println)\n", line + "\n"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("text does not contain %q:\n%s", want, buf.String())
		}
	}

	buf.Reset()
	if err := JSON(&buf, dir, rep, "test"); err != nil {
		t.Fatal(err)
	}
	checkSchema(t, buf.Bytes())
	for _, want := range []string{`"status": "Ignored"`, `"statusReason": "statement that only calls log.Println, skipped by --skip-calls (STMT was not evaluated)"`} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("json does not contain %s:\n%s", want, buf.String())
		}
	}

	buf.Reset()
	if err := GitHub(&buf, dir, "", rep); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), line+"\n") || strings.Contains(buf.String(), "::warning") {
		t.Errorf("github has no count line, or has an annotation:\n%s", buf.String())
	}

	// The count line of a dry run counts directives and --skip-calls separately.
	buf.Reset()
	ann := skippedCallResult(t, dir)
	ann.SkippedCall, ann.Reason = "", "table value"
	rep = &runner.Report{DryRun: true, Results: []runner.MutantResult{rep.Results[0], ann}}
	Text(&buf, dir, rep)
	if want := "also ignored: 2 (directives 1, --skip-calls 1)"; !strings.Contains(buf.String(), want) {
		t.Errorf("dry-run text does not contain %q:\n%s", want, buf.String())
	}
}

// TestExcludedFilesLine checks that text (also for a dry run) and github print the numbers of files
// and mutants excluded by --exclude-files in one line at the end (so that a pattern that is too
// broad gets noticed). Nothing is printed if nothing was excluded.
func TestExcludedFilesLine(t *testing.T) {
	dir := t.TempDir()
	line := "Files excluded by --exclude-files: 2 (mutants: 7; neither evaluated nor reported)\n"
	for _, dry := range []bool{false, true} {
		rep := &runner.Report{DryRun: dry, ExcludedFiles: 2, ExcludedMutants: 7}
		var buf bytes.Buffer
		Text(&buf, dir, rep)
		if !strings.Contains(buf.String(), line) {
			t.Errorf("dry-run %v: text does not contain %q:\n%s", dry, line, buf.String())
		}
		rep.ExcludedFiles, rep.ExcludedMutants = 0, 0
		buf.Reset()
		Text(&buf, dir, rep)
		if strings.Contains(buf.String(), "--exclude-files") {
			t.Errorf("dry-run %v: printed although nothing was excluded:\n%s", dry, buf.String())
		}
	}
	var buf bytes.Buffer
	if err := GitHub(&buf, dir, "", &runner.Report{ExcludedFiles: 2, ExcludedMutants: 7}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), line) {
		t.Errorf("github does not contain %q:\n%s", line, buf.String())
	}
}

// TestPending checks a report in which some mutants were not evaluated although it is not a dry run.
// Every format counts or lists them as Pending, none scores them or reports them as undetected, and
// text and github say how many there are.
func TestPending(t *testing.T) {
	dir := t.TempDir()
	results := wideResults(t, dir) // one each of Killed, Survived, NoCoverage, and CompileError
	pending := results[0]
	pending.Key, pending.Status, pending.KilledBy = "k5", runner.Pending, ""
	results = append(results, pending)
	ignored := results[0]
	ignored.Key, ignored.Status, ignored.Tests, ignored.KilledBy, ignored.Reason = "k6", runner.Ignored, nil, "", "table value"
	rep := &runner.Report{Results: results, Total: 9}

	text := func() string {
		var buf bytes.Buffer
		Text(&buf, dir, rep)
		return buf.String()
	}
	for _, tt := range []struct {
		since   string
		results []runner.MutantResult
		want    []string
	}{
		{"", results[:4], []string{"\nMutants: 4 (Killed 1, Survived 1, Timeout 0, NoCoverage 1, CompileError 1). Score: 33.3% of 3 (excluding CompileError)\n"}},
		{"", results, []string{
			"Pending      a.go:3:",
			"\nMutants: 5 (Killed 1, Survived 1, Timeout 0, NoCoverage 1, CompileError 1, Pending 1). Score: 33.3% of 3 (excluding CompileError and Pending) (provisional: 1 of 5 mutants is pending)\n",
		}},
		{"", append(slices.Clone(results), ignored), []string{
			"\nMutants: 6 (Killed 1, Survived 1, Timeout 0, NoCoverage 1, CompileError 1, Ignored 1, Pending 1). Score: 33.3% of 3 (excluding CompileError, Ignored, and Pending) (provisional: 1 of 6 mutants is pending)\n",
		}},
		{"", []runner.MutantResult{pending}, []string{"\nMutants: 1 (Killed 0, Survived 0, Timeout 0, NoCoverage 0, CompileError 0, Pending 1). Score: 0.0% of 0 (excluding CompileError and Pending) (provisional: 1 of 1 mutant is pending)\n"}},
		{"main", results[:4], []string{"--since main: of 9 mutants, evaluated the 4 that overlap the changes\n"}},
		{"main", results, []string{"--since main: of 9 mutants, 5 overlap the changes and 4 were evaluated (1 Pending were not)\n"}},
		{"main", append(slices.Clone(results), ignored), []string{"--since main: of 9 mutants, 6 overlap the changes and 4 were evaluated (1 Ignored and 1 Pending were not)\n"}},
	} {
		rep.Since, rep.Results = tt.since, tt.results
		for _, want := range tt.want {
			if out := text(); !strings.Contains(out, want) {
				t.Errorf("text does not contain %q:\n%s", want, out)
			}
		}
	}
	rep.Since, rep.Results = "", results

	var gh bytes.Buffer
	if err := GitHub(&gh, dir, "", rep); err != nil {
		t.Fatal(err)
	}
	if out := gh.String(); strings.Count(out, "::warning") != 2 || !strings.Contains(out, "CompileError 1, Pending 1). Score: 33.3%25 of 3 (excluding CompileError and Pending) (provisional: 1 of 5 mutants is pending)\n") {
		t.Errorf("github: want annotations only for Survived and NoCoverage, and the count:\n%s", out)
	}

	var js bytes.Buffer
	if err := JSON(&js, dir, rep, "test"); err != nil {
		t.Fatal(err)
	}
	checkSchema(t, js.Bytes())
	var got mteReport
	if err := json.Unmarshal(js.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if m := got.Files["a.go"].Mutants[4]; m.Status != "Pending" || m.StatusReason != "" || len(m.KilledBy) != 0 {
		t.Errorf("json: Pending = %+v", m)
	}

	if out, agent := agentOutput(t, dir, rep); agent.Summary.Pending != 1 || agent.Summary.Total != 5 || len(agent.Gaps) != 2 ||
		agent.Summary.Score == nil || *agent.Summary.Score < 33 || *agent.Summary.Score > 34 {
		t.Errorf("agent: want 1 Pending of 5, gaps only for Survived and NoCoverage, and a score of 33.3:\n%s", out)
	}
}

// TestPendingReasons checks that each format says why mutants are Pending: because of --mutants-per-line,
// or because the time of --time-budget was up. A dry run does not count the former as mutants to evaluate.
func TestPendingReasons(t *testing.T) {
	dir := t.TempDir()
	results := wideResults(t, dir)
	for i, why := range []runner.PendingReason{runner.OutOfTime, runner.SampledOut, runner.SampledOut} {
		p := runner.MutantResult{Mutant: results[0].Mutant, Status: runner.Pending, PendingReason: why}
		p.Key = fmt.Sprint("p", i)
		results = append(results, p)
	}
	rep := &runner.Report{Results: results, Total: 7, TimeBudget: 90 * time.Second, MutantsPerLine: 2}
	const (
		late = "\nNot evaluated because the --time-budget of 1m30s was reached: 1 (Pending, not part of the score)\n"
		left = "\nLeft out by --mutants-per-line 2: 2 (Pending, not evaluated and not part of the score)\n"
	)
	var text, gh, js bytes.Buffer
	Text(&text, dir, rep)
	if err := GitHub(&gh, dir, "", rep); err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{text.String(), gh.String()} {
		if !strings.Contains(out, late) || !strings.Contains(out, left) || !strings.Contains(out, "Pending 3). Score: 33.3%") {
			t.Errorf("want 3 Pending and the lines %q and %q:\n%s", late, left, out)
		}
	}
	if out := text.String(); strings.Count(out, " (--time-budget reached)\n") != 1 || strings.Count(out, " (left out by --mutants-per-line)\n") != 2 {
		t.Errorf("text does not say why each mutant is Pending:\n%s", out)
	}
	if n := strings.Count(gh.String(), "::warning"); n != 2 {
		t.Errorf("github: %d annotations, want only those for Survived and NoCoverage", n)
	}

	if err := JSON(&js, dir, rep, "test"); err != nil {
		t.Fatal(err)
	}
	checkSchema(t, js.Bytes())
	var got mteReport
	if err := json.Unmarshal(js.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	reasons := map[string]int{}
	for _, m := range got.Files["a.go"].Mutants {
		if m.Status == "Pending" {
			reasons[m.StatusReason]++
		}
	}
	if len(reasons) != 2 || reasons[outOfTimeReason] != 1 || reasons[sampledOutReason] != 2 {
		t.Errorf("json: reasons of the Pending mutants = %v", reasons)
	}

	if out, agent := agentOutput(t, dir, rep); agent.Summary.Pending != 3 || agent.Summary.PendingTimeBudget != 1 || agent.Summary.PendingMutantsPerLine != 2 || len(agent.Gaps) != 2 {
		t.Errorf("agent: want 3 Pending, 1 and 2 of them by reason, and 2 gaps:\n%s", out)
	}

	// In a dry run, only the last one would be evaluated.
	rep.DryRun, rep.Results = true, results[5:]
	rep.Results[1].PendingReason = runner.NotEvaluated
	text.Reset()
	Text(&text, dir, rep)
	for _, want := range []string{
		"dry-run: mutants to evaluate: 1 (", ": 1\n", "\nLeft out by --mutants-per-line 2: 1 (",
	} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("dry run: the output does not contain %q:\n%s", want, text.String())
		}
	}
}

// TestProvisionalScore checks that the line with the score says how many mutants are pending, and that this does not
// change the score.
func TestProvisionalScore(t *testing.T) {
	rep := &runner.Report{}
	add := func(st runner.Status, n int) {
		for range n {
			rep.Results = append(rep.Results, runner.MutantResult{Status: st, PendingReason: runner.OutOfTime})
		}
	}
	add(runner.Killed, 1429)
	add(runner.Survived, 331)
	const score = "Score: 81.2% of 1760 (excluding CompileError"
	if got := scoreLine(rep); !strings.HasSuffix(got, score+")") {
		t.Errorf("none pending: %s", got)
	}
	add(runner.Pending, 340)
	if got := scoreLine(rep); !strings.HasSuffix(got, score+" and Pending) (provisional: 340 of 2,100 mutants are pending)") {
		t.Errorf("340 pending: %s", got)
	}
}

func TestThousands(t *testing.T) {
	for n, want := range map[int]string{0: "0", 999: "999", 1000: "1,000", 12345: "12,345", 123456: "123,456", 1234567: "1,234,567"} {
		if got := thousands(n); got != want {
			t.Errorf("thousands(%d) = %q, want %q", n, got, want)
		}
	}
}

// TestTextSurvivors checks that only Survived and NoCoverage are listed, and that all other lines are those of Text.
func TestTextSurvivors(t *testing.T) {
	rep := &runner.Report{Since: "main", Total: 20, TimeBudget: time.Second, ExcludedFiles: 1, ExcludedMutants: 2}
	for _, st := range []runner.Status{runner.Killed, runner.Survived, runner.Timeout, runner.NoCoverage, runner.CompileError, runner.Ignored, runner.Pending} {
		r := runner.MutantResult{Mutant: instrument.Mutant{Mutator: "ROR", Original: "<", Replacement: "<="}, Status: st}
		if st == runner.Pending {
			r.PendingReason = runner.OutOfTime
		}
		rep.Results = append(rep.Results, r)
	}
	split := func(write func(w io.Writer, dir string, rep *runner.Report)) (mutants, others []string) {
		var buf bytes.Buffer
		write(&buf, "dir", rep)
		for _, line := range strings.Split(buf.String(), "\n") {
			if strings.Contains(line, " ROR < → <=") {
				status, _, _ := strings.Cut(line, " ")
				mutants = append(mutants, status)
			} else {
				others = append(others, line)
			}
		}
		return mutants, others
	}
	all, allOthers := split(Text)
	survivors, others := split(TextSurvivors)
	if len(all) != 7 || !slices.Equal(survivors, []string{"Survived", "NoCoverage"}) {
		t.Errorf("Text lists %q, TextSurvivors %q", all, survivors)
	}
	if !slices.Equal(others, allOthers) || len(others) < 6 {
		t.Errorf("the other lines are\n%q, want\n%q", others, allOthers)
	}
}
