package report

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ethiner/gomutator/internal/runner"
)

// JSON の形は mutation-testing-elements の mutation-testing-report-schema(schemaVersion 2)に従います。
// https://github.com/stryker-mutator/mutation-testing-elements/tree/master/packages/report-schema

type mteReport struct {
	SchemaVersion string                  `json:"schemaVersion"`
	Thresholds    mteThresholds           `json:"thresholds"`
	ProjectRoot   string                  `json:"projectRoot,omitempty"`
	Files         map[string]*mteFile     `json:"files"`
	TestFiles     map[string]*mteTestFile `json:"testFiles,omitempty"`
	Framework     mteFramework            `json:"framework"`
}

type mteThresholds struct {
	High int `json:"high"`
	Low  int `json:"low"`
}

type mteFile struct {
	Language string      `json:"language"`
	Source   string      `json:"source"`
	Mutants  []mteMutant `json:"mutants"`
}

type mteMutant struct {
	ID           string      `json:"id"`
	MutatorName  string      `json:"mutatorName"`
	Replacement  string      `json:"replacement,omitempty"`
	Description  string      `json:"description,omitempty"`
	Location     mteLocation `json:"location"`
	Status       string      `json:"status"`
	StatusReason string      `json:"statusReason,omitempty"`
	CoveredBy    []string    `json:"coveredBy,omitempty"`
	KilledBy     []string    `json:"killedBy,omitempty"`
}

type mteLocation struct {
	Start mtePosition `json:"start"`
	End   mtePosition `json:"end"`
}

type mtePosition struct {
	Line   int `json:"line"`
	Column int `json:"column"`
}

type mteTestFile struct {
	Tests []mteTest `json:"tests"`
}

type mteTest struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type mteFramework struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// しきい値は Stryker の既定と同じにします。ビューアの色分けにだけ使われます。
const (
	thresholdHigh = 80
	thresholdLow  = 60
)

// JSON は結果を mutation-testing-elements の形式で書き出します。dir はファイルの名前を相対パスにする
// 基準で、projectRoot にも入れます。ファイルの中身を入れるため、ソースを読み直します。
//
// ミュータントの id は MutantKey です(実行をまたいで同じミュータントを指す)。テストの id は
// 「パッケージパス.テスト名」で、testFiles のキーはパッケージパスです(テストのファイルは調べない)。
func JSON(w io.Writer, dir string, rep *runner.Report, version string) error {
	out := mteReport{
		SchemaVersion: "2",
		Thresholds:    mteThresholds{High: thresholdHigh, Low: thresholdLow},
		ProjectRoot:   dir,
		Files:         map[string]*mteFile{},
		Framework:     mteFramework{Name: "gomutator", Version: version},
	}
	tests := map[string]map[string]bool{} // テストのパッケージパス → テスト名
	// testID は、パッケージ pkg のミュータントの Tests の 1 つを、テストの id(「パッケージパス.テスト名」)にします。
	// ほかのパッケージのテスト(--cross-package)では、パッケージはミュータントのパッケージと違います。
	testID := func(pkg, test string) string {
		id := runner.TestID(pkg, test)
		i := strings.LastIndex(id, ".")
		tpkg, name := id[:i], id[i+1:]
		if tests[tpkg] == nil {
			tests[tpkg] = map[string]bool{}
		}
		tests[tpkg][name] = true
		return id
	}
	src := sources{}
	for _, r := range rep.Results {
		b, err := src.read(r.Pos.Filename)
		if err != nil {
			return fmt.Errorf("レポートのためにソースを読めませんでした: %w", err)
		}
		name := relPathInside(dir, r.Pos.Filename)
		f := out.Files[name]
		if f == nil {
			f = &mteFile{Language: "go", Source: string(b), Mutants: []mteMutant{}}
			out.Files[name] = f
		}
		m := mteMutant{
			ID:          r.Key,
			MutatorName: r.Mutator,
			Replacement: r.Replacement,
			Description: fmt.Sprintf("%s: %s → %s", r.Mutator, r.Original, r.Replacement),
			Location: mteLocation{
				Start: mtePosition{Line: r.Pos.Line, Column: column(b, r.Pos)},
				End:   mtePosition{Line: r.End.Line, Column: column(b, r.End)},
			},
			Status:       r.Status.String(),
			StatusReason: r.Reason,
		}
		switch {
		case r.Status == runner.Ignored && r.SkippedCall != "":
			m.StatusReason = fmt.Sprintf("--skip-calls で外した、%s を呼ぶだけの文(STMT を判定していない)", r.SkippedCall)
		case r.Uninfected:
			m.StatusReason = uninfectedReason
		case r.Narrowed && r.Status == runner.Survived:
			m.StatusReason = narrowedReason
		}
		for _, t := range r.Tests {
			m.CoveredBy = append(m.CoveredBy, testID(r.PkgPath, t))
		}
		if r.KilledBy != "" {
			m.KilledBy = []string{testID(r.PkgPath, r.KilledBy)}
		}
		f.Mutants = append(f.Mutants, m)
	}
	if len(tests) > 0 {
		out.TestFiles = map[string]*mteTestFile{}
		for pkg, names := range tests {
			tf := &mteTestFile{Tests: []mteTest{}}
			for name := range names {
				tf.Tests = append(tf.Tests, mteTest{ID: pkg + "." + name, Name: name})
			}
			sort.Slice(tf.Tests, func(i, j int) bool { return tf.Tests[i].Name < tf.Tests[j].Name })
			out.TestFiles[pkg] = tf
		}
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

// uninfectedHint は、どのテストでも値が変わらなかった(感染しなかった)理由の見込みです。記録した実行で見たことだけを
// 言い切り、理由は推測として書きます(時刻や map の順で分かれるテストでは、記録しなかった実行で値が変わることがある。
// 変異の種類によって、境界の入力がない、ゼロ値しか返さない、式が評価されない、のように意味が違う)。
// map の順や時刻で値が変わる場所のことも書く(利用者が「テストを足せばよい」とだけ
// 受け取らないように)。
const uninfectedHint = "値を変える入力がテストにないか、その式が評価されていないかもしれません。map の順や時刻で値が変わる場所では、記録しなかった実行で変わることもあります"

// uninfectedReason は、どのテストでも値が変わらなかった(感染しなかった)Survived の statusReason です。
const uninfectedReason = "通るテストはあるが、記録した実行では、どのテストでも変異の場所の値が元と変わらなかった(遅いテストは実行せず、速いテストは実行して通った。" + uninfectedHint + ")"

// narrowedReason は、通るテストの一部を、記録で値が変わらなかったので実行せずに出した Survived(Narrowed で、
// Uninfected でない)の statusReason です(実行していないテストがあるので、「すべて通った」とは書かない)。
const narrowedReason = "通るテストのうち、記録した実行で変異の場所の値が元と変わったものと、速いものだけを 1 本ずつ実行し、どれも通った(ほかのテストは値が変わらなかったので実行していない)"

// relPathInside は、name を dir からの相対パスにして、区切りを / にします。dir の外なら絶対パスのままです。
func relPathInside(dir, name string) string {
	if rel, err := filepath.Rel(dir, name); err == nil && filepath.IsLocal(rel) {
		name = rel
	}
	return filepath.ToSlash(name)
}
