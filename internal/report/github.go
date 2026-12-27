package report

import (
	"fmt"
	"io"
	"path"
	"path/filepath"
	"strings"

	"github.com/ethiner/gomutator/internal/runner"
)

// GitHub writes the results as GitHub Actions workflow commands.
//
// Undetected mutants (Survived and NoCoverage) become ::warning at their position. The others get no
// annotation; in particular, a Pending mutant is undecided, so it is only counted. At the end, the
// score line is written as ::notice. GitHub limits the number of annotations it shows, so this line
// is where to see the totals. If a range spans multiple lines, no columns are given (GitHub does
// not accept columns when the start and end lines differ). If --since selects no mutants, only a
// line saying so and the line with the number excluded by --exclude-files (if any) are written.
// This avoids a 0% notice on every change, while the excluded count makes it possible to notice
// when a change touches only excluded files.
func GitHub(w io.Writer, dir, dirFromRoot string, rep *runner.Report) error {
	if narrowed(rep) {
		if len(rep.Results) == 0 {
			fmt.Fprintln(w, noneLine(rep))
			silencedLines(w, rep) // so that a change that touches only excluded files is noticed
			return nil
		}
		fmt.Fprintln(w, selectedLine(rep))
	}
	src := sources{}
	for _, r := range rep.Results {
		var msg string
		switch r.Status {
		case runner.Survived:
			tests := fmt.Sprintf("%d test(s)", len(r.Tests))
			if r.AllTests {
				tests = "all tests"
			}
			msg = fmt.Sprintf("%s %s → %s survived (%s ran and passed)", r.Mutator, r.Original, r.Replacement, tests)
			if r.Narrowed {
				// Some tests were not run, so do not say that all of them passed.
				msg = fmt.Sprintf("%s %s → %s survived (covered by %s; only the fast tests and those that changed the value in the recording runs were run, and all of them passed. The others did not change the value in the recording runs, so they were not run)",
					r.Mutator, r.Original, r.Replacement, tests)
			}
			if r.Uninfected {
				msg = fmt.Sprintf("%s %s → %s survived (covered by %s, but no test changed the value in the recording runs. %s)",
					r.Mutator, r.Original, r.Replacement, tests, uninfectedHint)
			}
			if r.Undetectable() {
				msg = fmt.Sprintf("%s %s → %s survived (covered by %s, but not run. %s)", r.Mutator, r.Original, r.Replacement, tests, undetectableHint)
			}
		case runner.NoCoverage:
			msg = fmt.Sprintf("%s %s → %s is not covered by any test", r.Mutator, r.Original, r.Replacement)
		default:
			continue
		}
		b, err := src.read(r.Pos.Filename)
		if err != nil {
			return fmt.Errorf("could not read the source for the report: %w", err)
		}
		loc := fmt.Sprintf("line=%d,endLine=%d", r.Pos.Line, r.End.Line)
		if r.Pos.Line == r.End.Line {
			loc = fmt.Sprintf("line=%d,col=%d,endLine=%d,endColumn=%d", r.Pos.Line, column(b, r.Pos), r.End.Line, column(b, r.End))
		}
		file := filepath.ToSlash(r.Pos.Filename)
		if rel, err := filepath.Rel(dir, r.Pos.Filename); err == nil {
			if p := path.Join(dirFromRoot, filepath.ToSlash(rel)); filepath.IsLocal(p) {
				file = p
			}
		}
		fmt.Fprintf(w, "::warning file=%s,%s,title=%s::%s\n",
			escapeProperty(file), loc, escapeProperty("gomutator "+r.Status.String()), escapeData(msg))
	}
	fmt.Fprintf(w, "::notice title=gomutator::%s\n", escapeData(scoreLine(rep)))
	fmt.Fprintln(w, statsLine(rep))
	silencedLines(w, rep)
	return nil
}

// escapeData escapes the message of a workflow command.
func escapeData(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
}

// escapeProperty escapes a property value of a workflow command.
func escapeProperty(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A", ":", "%3A", ",", "%2C").Replace(s)
}
