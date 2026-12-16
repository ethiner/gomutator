package report

import (
	"bytes"
	"context"
	"encoding/json"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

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
	var buf bytes.Buffer
	Text(&buf, "dir", rep)
	out := buf.String()
	for _, want := range []string{
		"Killed       a.go:1:3 ROR < → <= (テスト 1 個)\n",
		"Survived     a.go:2:3 ROR < → <= (テスト 2 個) [前回の結果]\n",
		"Killed       a.go:3:3 ROR < → <= (全テスト)\n",
		"NoCoverage   a.go:4:3 ROR < → <=\n",
		"CompileError a.go:5:3 ROR < → <= (cannot use x)\n",
		// CompileError is not in the denominator, so 2 / 4 = 50%.
		"ミュータント 5 個: Killed 2、Survived 1、Timeout 0、NoCoverage 1、CompileError 1、スコア 50.0%(CompileError を除く 4 個に対して)",
		"ミュータントを有効にした実行 3 回、前回の結果を使ったミュータント 1 個",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("出力に %q がありません:\n%s", want, out)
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
	if want := "Survived     ../a.go:2:3 ROR < → <= (テスト 1 個)\n"; !strings.Contains(buf.String(), want) {
		t.Errorf("出力に %q がありません:\n%s", want, buf.String())
	}
}

func TestTextSince(t *testing.T) {
	var buf bytes.Buffer
	Text(&buf, "dir", &runner.Report{Since: "main", Total: 20})
	if got, want := buf.String(), "--since main: 全体 20 個のうち、変更と交差するミュータントはありません\n"; got != want {
		t.Errorf("出力 = %q, want %q", got, want)
	}
	// If the only changes are in files excluded by --exclude-files, the line with the number of
	// excluded files is printed too (Text used to return after the line saying that no mutant
	// overlaps the changes, so nobody could see that a pattern that was too broad had excluded all
	// the changes).
	buf.Reset()
	Text(&buf, "dir", &runner.Report{Since: "main", Total: 20, ExcludedFiles: 1, ExcludedMutants: 2})
	if got, want := buf.String(), "--since main: 全体 20 個のうち、変更と交差するミュータントはありません\n--exclude-files で外したファイル 1 個(ミュータント 2 個。判定せず、結果にも出していません)\n"; got != want {
		t.Errorf("外したファイルだけ: 出力 = %q, want %q", got, want)
	}
	buf.Reset()
	Text(&buf, "dir", &runner.Report{Since: "main", Total: 20, Results: []runner.MutantResult{{Status: runner.Killed}}})
	if !strings.HasPrefix(buf.String(), "--since main: 全体 20 個のうち、変更と交差する 1 個を判定しました\n") {
		t.Errorf("出力 = %q", buf.String())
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
		t.Fatalf("JSON として読めません: %v\n%s", err, data)
	}
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(data, &raw)
	if string(raw["files"]) == "null" || r.Files == nil {
		t.Fatalf("files はオブジェクトのはず: %s", raw["files"])
	}
	if r.SchemaVersion == nil || *r.SchemaVersion != "2" {
		t.Errorf("schemaVersion = %v, want \"2\"", r.SchemaVersion)
	}
	if r.Thresholds == nil || r.Thresholds.High == nil || r.Thresholds.Low == nil ||
		*r.Thresholds.Low < 0 || *r.Thresholds.High > 100 || *r.Thresholds.Low > *r.Thresholds.High {
		t.Errorf("thresholds が正しくありません: %s", raw["thresholds"])
	}
	testIDs := map[string]bool{}
	for key, tf := range r.TestFiles {
		if tf == nil || tf.Tests == nil {
			t.Errorf("testFiles[%q] に tests がありません", key)
			continue
		}
		for _, tt := range tf.Tests {
			if tt.ID == nil || tt.Name == nil {
				t.Errorf("testFiles[%q] のテストに id か name がありません", key)
				continue
			}
			testIDs[*tt.ID] = true
		}
	}
	n := 0
	ids := map[string]bool{}
	for name, f := range r.Files {
		if strings.Contains(name, `\`) {
			t.Errorf("ファイルのキーの区切りは / のはず: %q", name)
		}
		if f.Language == nil || f.Source == nil || f.Mutants == nil {
			t.Errorf("files[%q] に language、source、mutants のどれかがありません", name)
			continue
		}
		for _, m := range f.Mutants {
			n++
			if m.ID == nil || m.MutatorName == nil || m.Location == nil || m.Status == nil ||
				m.Location.Start == nil || m.Location.End == nil {
				t.Errorf("files[%q] のミュータントに必須の項目がありません", name)
				continue
			}
			if ids[*m.ID] {
				t.Errorf("ミュータントの id が重なっています: %s", *m.ID)
			}
			ids[*m.ID] = true
			if !slices.Contains(statuses, *m.Status) {
				t.Errorf("status %q はスキーマにありません", *m.Status)
			}
			s, e := m.Location.Start, m.Location.End
			if s.Line < 1 || s.Column < 1 || e.Line < s.Line || (e.Line == s.Line && e.Column <= s.Column) {
				t.Errorf("location が正しくありません: %+v から %+v", *s, *e)
			}
			for _, id := range append(slices.Clone(m.CoveredBy), m.KilledBy...) {
				if !testIDs[id] {
					t.Errorf("テストの id %q が testFiles にありません", id)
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
		t.Errorf("ミュータント %d 個, want 4", n)
	}
	var got mteReport
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	m := got.Files["a.go"].Mutants[0]
	if !slices.Equal(m.CoveredBy, []string{"example.com/p.TestA", "example.com/p/q.TestB"}) || !slices.Equal(m.KilledBy, []string{"example.com/p/q.TestB"}) {
		t.Errorf("coveredBy = %q、killedBy = %q", m.CoveredBy, m.KilledBy)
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
		t.Errorf("ミュータント %d 個, want 4", n)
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
		t.Errorf("1 つ目のミュータント = %+v", m)
	}
	if want := (mteLocation{Start: mtePosition{3, wantCol}, End: mtePosition{3, wantCol + 1}}); m.Location != want {
		t.Errorf("location = %+v, want %+v(バイトの列は %d)", m.Location, want, rep.Results[0].Pos.Column)
	}
	if !slices.Equal(m.CoveredBy, []string{"example.com/p.TestA", "example.com/p.TestB"}) || !slices.Equal(m.KilledBy, []string{"example.com/p.TestB"}) {
		t.Errorf("coveredBy = %q、killedBy = %q", m.CoveredBy, m.KilledBy)
	}
	if f.Mutants[2].CoveredBy != nil || f.Mutants[3].StatusReason != "a: b, c" {
		t.Errorf("NoCoverage と CompileError = %+v, %+v", f.Mutants[2], f.Mutants[3])
	}
	if got.Framework.Name != "gomutator" || got.Framework.Version != "1.2.3" || got.ProjectRoot != dir {
		t.Errorf("framework = %+v、projectRoot = %q", got.Framework, got.ProjectRoot)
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
		t.Errorf("testFiles のテスト = %q, want %q", names, want)
	}
}

// TestJSONEmpty checks that the JSON matches the schema even when --since leaves no mutants.
func TestJSONEmpty(t *testing.T) {
	var buf bytes.Buffer
	if err := JSON(&buf, t.TempDir(), &runner.Report{Since: "main", Total: 3}, "dev"); err != nil {
		t.Fatal(err)
	}
	if n := checkSchema(t, buf.Bytes()); n != 0 {
		t.Errorf("ミュータント %d 個, want 0", n)
	}
	if strings.Contains(buf.String(), "testFiles") || !strings.Contains(buf.String(), `"files": {}`) {
		t.Errorf("出力 = %s", buf.String())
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
			",title=gomutator Survived::ROR < → > が生き残りました(テスト 1 個がすべて通りました)",
		"::warning file=sub/a.go,line=3,col=" + strconv.Itoa(wantCol) + ",endLine=3,endColumn=" + strconv.Itoa(wantCol+1) +
			",title=gomutator NoCoverage::ROR < → >= は、どのテストも通らない位置にあります",
		"::notice title=gomutator::ミュータント 4 個: Killed 1、Survived 1、Timeout 0、NoCoverage 1、CompileError 1、スコア 33.3%25(CompileError を除く 3 個に対して)",
		"ビルド 1 回(カバレッジ用 1 回)、ミュータントを有効にした実行 2 回、前回の結果を使ったミュータント 0 個",
	}
	if !slices.Equal(lines, want) {
		t.Errorf("出力 =\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

// TestStatsLineInfection checks that the numbers of infection recording runs and alone checks are
// added to the statistics line only when there are any.
func TestStatsLineInfection(t *testing.T) {
	base := "ビルド 3 回(カバレッジ用 1 回)、ミュータントを有効にした実行 5 回、前回の結果を使ったミュータント 0 個"
	for _, tc := range []struct {
		records, skips, checks int
		want                   string
	}{
		{0, 0, 0, base},
		{4, 0, 0, base + "、感染の記録 4 回"},
		{4, 0, 2, base + "、感染の記録 4 回、単独の確かめ 2 回"},
		{6, 2, 0, base + "、感染の記録 6 回(map の順を変えた回を 2 回省いた)"},
	} {
		rep := &runner.Report{Builds: 3, CoverBuilds: 1, TestRuns: 5, RecordRuns: tc.records, RecordSkips: tc.skips, AloneChecks: tc.checks}
		if got := statsLine(rep); got != tc.want {
			t.Errorf("記録 %d 回、確かめ %d 回: %q, want %q", tc.records, tc.checks, got, tc.want)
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
			Mutator: "STMT", Original: "文", Replacement: "削除",
		},
		Status: runner.Survived, Tests: []string{"TestF"},
	}
	var buf bytes.Buffer
	if err := GitHub(&buf, dir, "", &runner.Report{Results: []runner.MutantResult{r}}); err != nil {
		t.Fatal(err)
	}
	want := "::warning file=a.go,line=4,endLine=5,title=gomutator Survived::STMT 文 → 削除 が生き残りました(テスト 1 個がすべて通りました)\n"
	if got := strings.SplitAfter(buf.String(), "\n")[0]; got != want {
		t.Errorf("1 行目 = %q, want %q", got, want)
	}
}

// TestGitHubSinceNone checks that when --since leaves no mutants, only the one line saying so is
// printed.
func TestGitHubSinceNone(t *testing.T) {
	var buf bytes.Buffer
	if err := GitHub(&buf, t.TempDir(), "", &runner.Report{Since: "main", Total: 20}); err != nil {
		t.Fatal(err)
	}
	if got, want := buf.String(), "--since main: 全体 20 個のうち、変更と交差するミュータントはありません\n"; got != want {
		t.Errorf("出力 = %q, want %q", got, want)
	}
	// If the only changes are in files excluded by --exclude-files, the line with the number of
	// excluded files is printed too.
	buf.Reset()
	if err := GitHub(&buf, t.TempDir(), "", &runner.Report{Since: "main", Total: 20, ExcludedFiles: 1, ExcludedMutants: 2}); err != nil {
		t.Fatal(err)
	}
	if got, want := buf.String(), "--since main: 全体 20 個のうち、変更と交差するミュータントはありません\n--exclude-files で外したファイル 1 個(ミュータント 2 個。判定せず、結果にも出していません)\n"; got != want {
		t.Errorf("外したファイルだけ: 出力 = %q, want %q", got, want)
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
// verdicts are the same as in the text output.
func TestJSONSample(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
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
		t.Errorf("ミュータント %d 個, want 34(testdata/sample/README.md)", n)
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
		t.Errorf("判定ごとの数 = %v, want Survived 4、Killed 30", count)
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
		" ROR < → > (テスト 1 個。記録では値が変わらない)",
		"Survived 1 個のうち 1 個は、通るテストはあるが、記録した実行では、どのテストでも変異の場所の値が元と変わらなかったものです(遅いテストは実行せず、速いテストは実行して通りました。値を変える入力がテストにないか、その式が評価されていないかもしれません。map の順や時刻で値が変わる場所では、記録しなかった実行で変わることもあります)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("出力に %q がありません:\n%s", want, out)
		}
	}
	// Without the mark, the count line is not printed.
	buf.Reset()
	Text(&buf, dir, &runner.Report{Results: wideResults(t, dir)})
	if strings.Contains(buf.String(), "値が変わらない") || strings.Contains(buf.String(), "値が元と変わらなかった") {
		t.Errorf("印がないのに出しました:\n%s", buf.String())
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
		t.Errorf("ミュータント %d 個, want 4", n)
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
		t.Errorf("Killed の statusReason = %q", r)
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
	want := ",title=gomutator Survived::ROR < → > が生き残りました(テスト 1 個が通りますが、記録した実行では、どのテストでも値が元と変わりませんでした。値を変える入力がテストにないか、その式が評価されていないかもしれません。map の順や時刻で値が変わる場所では、記録しなかった実行で変わることもあります)"
	if !strings.Contains(buf.String(), want) {
		t.Errorf("出力に %q がありません:\n%s", want, buf.String())
	}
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
	want := "ROR < → > が生き残りました(テスト 1 個のうち、記録で値が変わったものと速いものを実行して、どれも通りました。ほかは記録で値が変わらなかったので実行していません)"
	if !strings.Contains(gh.String(), want) {
		t.Errorf("GitHub の出力に %q がありません:\n%s", want, gh.String())
	}
	var txt bytes.Buffer
	Text(&txt, dir, rep)
	if want := " ROR < → > (テスト 1 個。値が変わるものと速いものだけ実行)"; !strings.Contains(txt.String(), want) {
		t.Errorf("テキストの出力に %q がありません:\n%s", want, txt.String())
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
				Mutator: mutator, Original: "文", Replacement: "削除",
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
		"Pending      a.go:1:2 STMT 文 → 削除\n",
		"Pending      b/b.go:3:2 STMT 文 → 削除\n",
		"dry-run: 判定するミュータント 3 個(ROR 1、AOR 0、COND 0、STMT 2、ZERO 0)。ビルドもテストもしていません\n",
		"  example.com/a 2 個\n  example.com/b 1 個\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("出力に %q がありません:\n%s", want, out)
		}
	}
	if strings.Contains(out, "スコア") {
		t.Errorf("dry-run にスコアを出しました:\n%s", out)
	}

	// Together with --since.
	buf.Reset()
	rep.Since, rep.Total = "main", 10
	Text(&buf, "dir", rep)
	if !strings.HasPrefix(buf.String(), "--since main: 全体 10 個のうち、変更と交差するのは 3 個です\n") {
		t.Errorf("出力 = %q", buf.String())
	}
	buf.Reset()
	Text(&buf, "dir", &runner.Report{DryRun: true, Since: "main", Total: 10})
	if got, want := buf.String(), "--since main: 全体 10 個のうち、変更と交差するミュータントはありません\n"; got != want {
		t.Errorf("出力 = %q, want %q", got, want)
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
		t.Errorf("Pending の数 = %d, want %d:\n%s", n, len(results), buf.String())
	}
}

// TestTextIgnored checks that a mutant ignored by a directive is printed with its reason, counted
// in the score line, and excluded from the score.
func TestTextIgnored(t *testing.T) {
	mk := func(line int, st runner.Status, reason string) runner.MutantResult {
		return runner.MutantResult{
			Mutant: instrument.Mutant{
				Pos:     token.Position{Filename: filepath.Join("dir", "a.go"), Line: line, Column: 2},
				Mutator: "STMT", Original: "文", Replacement: "削除",
			},
			Status: st, Reason: reason, Tests: []string{"TestA"},
		}
	}
	ig := mk(2, runner.Ignored, "ログは確かめない")
	ig.Tests = nil
	rep := &runner.Report{Results: []runner.MutantResult{mk(1, runner.Killed, ""), ig}}
	var buf bytes.Buffer
	Text(&buf, "dir", rep)
	out := buf.String()
	for _, want := range []string{
		"Ignored      a.go:2:2 STMT 文 → 削除 (注釈: ログは確かめない)\n",
		"ミュータント 2 個: Killed 1、Survived 0、Timeout 0、NoCoverage 0、CompileError 0、Ignored 1、スコア 100.0%(CompileError と Ignored を除く 1 個に対して)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("出力に %q がありません:\n%s", want, out)
		}
	}

	// --since: of the mutants that overlap the changes, the ignored ones were not evaluated, so the
	// number evaluated excludes them (it used to read as "evaluated 1 (1 of them was not
	// evaluated)"). The line does not nest one "of" inside another.
	buf.Reset()
	rep.Since, rep.Total = "main", 9
	Text(&buf, "dir", rep)
	if want := "--since main: 全体 9 個のうち、変更と交差するのは 2 個で、1 個を判定しました(Ignored の 1 個は判定していません)\n"; !strings.HasPrefix(buf.String(), want) {
		t.Errorf("出力 = %q, want %q で始まる", buf.String(), want)
	}
	only := *rep
	only.Results = rep.Results[1:] // only the ignored one
	buf.Reset()
	Text(&buf, "dir", &only)
	if want := "--since main: 全体 9 個のうち、変更と交差するのは 1 個で、0 個を判定しました(Ignored の 1 個は判定していません)\n"; !strings.HasPrefix(buf.String(), want) {
		t.Errorf("止めたものだけ: 出力 = %q, want %q で始まる", buf.String(), want)
	}

	// dry-run: the number of ignored mutants is added after the number to evaluate.
	buf.Reset()
	rep.Since = ""
	rep.DryRun = true
	rep.Results[0].Status, rep.Results[0].Tests = runner.Pending, nil
	Text(&buf, "dir", rep)
	if want := "dry-run: 判定するミュータント 1 個(ROR 0、AOR 0、COND 0、STMT 1、ZERO 0)。ほかに止めたもの 1 個(注釈 1 個)。ビルドもテストもしていません\n"; !strings.Contains(buf.String(), want) {
		t.Errorf("出力に %q がありません:\n%s", want, buf.String())
	}
}

// TestJSONIgnored checks that a mutant ignored by a directive is written with the Ignored status of
// the schema and with the reason in statusReason.
func TestJSONIgnored(t *testing.T) {
	dir := t.TempDir()
	results := wideResults(t, dir)[:1]
	results[0].Status, results[0].Tests, results[0].KilledBy, results[0].Reason = runner.Ignored, nil, "", "表の値"
	var buf bytes.Buffer
	if err := JSON(&buf, dir, &runner.Report{Results: results}, "test"); err != nil {
		t.Fatal(err)
	}
	checkSchema(t, buf.Bytes())
	for _, want := range []string{`"status": "Ignored"`, `"statusReason": "表の値"`} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("JSON に %s がありません:\n%s", want, buf.String())
		}
	}
}

// TestGitHubIgnored checks that a mutant ignored by a directive gets no annotation and is counted
// in the notice line.
func TestGitHubIgnored(t *testing.T) {
	dir := t.TempDir()
	results := wideResults(t, dir)[:1]
	results[0].Status, results[0].Reason = runner.Ignored, "表の値"
	var buf bytes.Buffer
	if err := GitHub(&buf, dir, "", &runner.Report{Results: results}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "::warning") || !strings.Contains(buf.String(), "Ignored 1") {
		t.Errorf("出力 = %q", buf.String())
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
	line := "Ignored のうち 1 個は、--skip-calls で STMT の判定から外したログなどの呼び出しの文です(判定するときは --skip-calls none)"

	var buf bytes.Buffer
	Text(&buf, dir, rep)
	for _, want := range []string{" (--skip-calls: log.Println)\n", line + "\n"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("text に %q がありません:\n%s", want, buf.String())
		}
	}

	buf.Reset()
	if err := JSON(&buf, dir, rep, "test"); err != nil {
		t.Fatal(err)
	}
	checkSchema(t, buf.Bytes())
	for _, want := range []string{`"status": "Ignored"`, `"statusReason": "--skip-calls で外した、log.Println を呼ぶだけの文(STMT を判定していない)"`} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("json に %s がありません:\n%s", want, buf.String())
		}
	}

	buf.Reset()
	if err := GitHub(&buf, dir, "", rep); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), line+"\n") || strings.Contains(buf.String(), "::warning") {
		t.Errorf("github に数の行がないか、アノテーションがあります:\n%s", buf.String())
	}

	// The count line of a dry run counts directives and --skip-calls separately.
	buf.Reset()
	ann := skippedCallResult(t, dir)
	ann.SkippedCall, ann.Reason = "", "表の値"
	rep = &runner.Report{DryRun: true, Results: []runner.MutantResult{rep.Results[0], ann}}
	Text(&buf, dir, rep)
	if want := "ほかに止めたもの 2 個(注釈 1 個、--skip-calls 1 個)"; !strings.Contains(buf.String(), want) {
		t.Errorf("dry-run の text に %q がありません:\n%s", want, buf.String())
	}
}

// TestExcludedFilesLine checks that text (also for a dry run) and github print the numbers of files
// and mutants excluded by --exclude-files in one line at the end (so that a pattern that is too
// broad gets noticed). Nothing is printed if nothing was excluded.
func TestExcludedFilesLine(t *testing.T) {
	dir := t.TempDir()
	line := "--exclude-files で外したファイル 2 個(ミュータント 7 個。判定せず、結果にも出していません)\n"
	for _, dry := range []bool{false, true} {
		rep := &runner.Report{DryRun: dry, ExcludedFiles: 2, ExcludedMutants: 7}
		var buf bytes.Buffer
		Text(&buf, dir, rep)
		if !strings.Contains(buf.String(), line) {
			t.Errorf("dry-run %v: text に %q がありません:\n%s", dry, line, buf.String())
		}
		rep.ExcludedFiles, rep.ExcludedMutants = 0, 0
		buf.Reset()
		Text(&buf, dir, rep)
		if strings.Contains(buf.String(), "--exclude-files") {
			t.Errorf("dry-run %v: 外したものがないのに出しました:\n%s", dry, buf.String())
		}
	}
	var buf bytes.Buffer
	if err := GitHub(&buf, dir, "", &runner.Report{ExcludedFiles: 2, ExcludedMutants: 7}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), line) {
		t.Errorf("github に %q がありません:\n%s", line, buf.String())
	}
}
