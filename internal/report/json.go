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

// The JSON follows mutation-testing-report-schema (schemaVersion 2) of mutation-testing-elements.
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

// The thresholds are the Stryker defaults. They are only used for coloring in the viewer.
const (
	thresholdHigh = 80
	thresholdLow  = 60
)

// JSON writes the results in the mutation-testing-elements format. dir is the base for making file
// names relative and also goes into projectRoot. The sources are reread because the output includes
// the file contents.
//
// The statuses of runner are all statuses of the format, so they are written as they are. Viewers
// leave Pending, like CompileError and Ignored, out of the score. The statusReason says why a mutant is
// Pending if it is not because of a dry run.
//
// The id of a mutant is its MutantKey, which identifies the same mutant across runs and which --only
// accepts. The id of a test is "package path.test name", and the keys of testFiles are package paths
// (the file of a test is not looked up).
func JSON(w io.Writer, dir string, rep *runner.Report, version string) error {
	out := mteReport{
		SchemaVersion: "2",
		Thresholds:    mteThresholds{High: thresholdHigh, Low: thresholdLow},
		ProjectRoot:   dir,
		Files:         map[string]*mteFile{},
		Framework:     mteFramework{Name: "gomutator", Version: version},
	}
	tests := map[string]map[string]bool{} // package path of the tests -> test names
	// testID turns one of the Tests of a mutant in package pkg into a test id ("package path.test
	// name"). For tests of other packages (--cross-package), the package differs from that of the
	// mutant.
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
			return fmt.Errorf("could not read the source for the report: %w", err)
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
			m.StatusReason = fmt.Sprintf("statement that only calls %s, skipped by --skip-calls (STMT was not evaluated)", r.SkippedCall)
		case r.Status == runner.Pending && r.PendingReason == runner.SampledOut:
			m.StatusReason = sampledOutReason
		case r.Status == runner.Pending && r.PendingReason == runner.OutOfTime:
			m.StatusReason = outOfTimeReason
		case r.Undetectable():
			m.StatusReason = undetectableReason
		case r.Uninfected:
			m.StatusReason = uninfectedReason
		case r.Narrowed && r.Status == runner.Survived:
			m.StatusReason = narrowedReason
		case r.HitLimit && r.Status == runner.Timeout:
			m.StatusReason = hitLimitReason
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

// uninfectedHint gives the likely reason why no test changed the value (infected the mutant). Only
// what was seen in the recording runs is stated as fact, and the reason is worded as a guess: a
// test that branches on time or map order may change the value in runs that were not recorded, and
// depending on the kind of mutation the meaning differs (no input at the boundary, only zero values
// returned, expression never evaluated, and so on). It also mentions sites whose value depends on
// map order or time, so that the user does not simply conclude that adding a test is enough.
const uninfectedHint = "The tests may lack an input that changes the value, or the expression may never be evaluated. If the value at the site depends on map order or time, it may still change in runs that were not recorded."

// uninfectedReason is the statusReason of a Survived mutant for which no test changed the value (no
// test infected it).
const uninfectedReason = "Covered by tests, but no test changed the value at the mutation site in the recording runs. (Slow tests were not run; fast tests were run and passed. " + uninfectedHint + ")"

// undetectableHint says why a mutant was not run (runner.MutantResult.Undetectable), and
// undetectableReason is the statusReason of such a mutant.
const (
	undetectableHint   = "The replacement gives the same result as the original for every value that the operands can have there, so no test can detect it."
	undetectableReason = "Covered by tests, but not run. (" + undetectableHint + ")"
)

// narrowedReason is the statusReason of a Survived mutant for which some covering tests were not
// run because they did not change the value while recording (Narrowed but not Uninfected). Some
// tests were not run, so it does not say that all of them passed.
const narrowedReason = "Of the covering tests, only the fast ones and those that changed the value at the mutation site in the recording runs were run, one at a time, and all of them passed. (The others did not change the value, so they were not run.)"

// hitLimitReason is the statusReason of a Timeout that was stopped before its time limit
// (runner.MutantResult.HitLimit).
const hitLimitReason = "Stopped before the time limit, because it looked like an endless loop (hit limit): the test evaluated the mutation site more than 100 times as often as without the mutation, and more than 10000 times, and it ran for at least 3 times the time of the test and 1/16 of the time limit. If the loop would end, use a longer --timeout or --no-infection."

// sampledOutReason and outOfTimeReason are the statusReason of a Pending mutant with these reasons
// (runner.PendingReason).
const (
	sampledOutReason = "Not evaluated: left out by --mutants-per-line, because the line has other mutants that were preferred."
	outOfTimeReason  = "Not evaluated: the time of --time-budget was up."
)

// relPathInside makes name relative to dir and uses / as the separator. If it is outside dir, the
// absolute path is kept.
func relPathInside(dir, name string) string {
	if rel, err := filepath.Rel(dir, name); err == nil && filepath.IsLocal(rel) {
		name = rel
	}
	return filepath.ToSlash(name)
}
