package main

import (
	"strings"
	"testing"
	"time"
)

func TestHeader(t *testing.T) {
	o := options{patterns: []string{".", "./a"}, runs: 2, parallel: 3}
	got := header(o, [2]revision{{name: "base", ref: "main", commit: "0123456789abcdef"}, {name: "head", ref: "HEAD", commit: "fedcba9876543210"}})
	for _, want := range []string{
		"- base: `main` (0123456789ab)\n",
		"- head: `HEAD` (fedcba987654)\n",
		"- packages: `. ./a`, runs of each revision: 2, `--parallel`: 3\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no line %q in\n%s", want, got)
		}
	}
}

func TestSection(t *testing.T) {
	const mib = 1 << 20
	runs := []measurement{
		{turn{0, 1}, 100 * time.Second, usage{true, 200 * time.Second, 1000 * mib}, map[string]string{
			"a.go:9:1 ROR: < → <=":  "Killed",
			"a.go:10:1 ROR: < → <=": "Killed",
			"a.go:11:1 STMT":        "Survived",
			"a.go:12:1 STMT":        "NoCoverage",
			"a.go:13:1 STMT":        "Ignored",
		}},
		{turn{1, 1}, 75 * time.Second, usage{true, 210 * time.Second, 1000 * mib}, map[string]string{
			"a.go:9:1 ROR: < → <=":  "Survived",
			"a.go:10:1 ROR: < → <=": "Survived",
			"a.go:11:1 STMT":        "Timeout",
			"a.go:12:1 STMT":        "NoCoverage",
			"b.go:1:1 ZERO":         "Killed",
		}},
	}
	want := "\n## x (example.com/x, v1)\n\n" +
		`|        |    Wall |     CPU |  Max RSS | Mutants | Killed | Survived | Timeout | NoCoverage | CompileError | Ignored | Score |
|--------|--------:|--------:|---------:|--------:|-------:|---------:|--------:|-----------:|-------------:|--------:|------:|
| base   | 100.0 s | 200.0 s | 1000 MiB |       5 |      2 |        1 |       0 |          1 |            0 |       1 | 50.0% |
| head   |  75.0 s | 210.0 s | 1000 MiB |       5 |      1 |        2 |       1 |          1 |            0 |       0 | 40.0% |
| change |  -25.0% |   +5.0% |    +0.0% |       0 |     -1 |       +1 |      +1 |          0 |            0 |      -1 | -10.0 |

CPU is the user and system time of all processes. Max RSS is that of the largest single process.

Verdicts that differ between base and head: 5 of 6 mutants.
Tests that are not deterministic can cause such differences too. Use ` + "`--runs`" + ` to tell them apart.

(none) → Killed (1):

` + "```text\nb.go:1:1 ZERO\n```" + `

Ignored → (none) (1):

` + "```text\na.go:13:1 STMT\n```" + `

Killed → Survived (2):

` + "```text\na.go:9:1 ROR: < → <=\na.go:10:1 ROR: < → <=\n```" + `

Survived → Timeout (1):

` + "```text\na.go:11:1 STMT\n```\n"
	if got := section(target{name: "x", url: "https://example.com/x", version: "v1"}, runs); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// With several runs, a verdict that differs between runs of one revision is not a change from base
// to head, and the change is that of the medians.
func TestSectionRuns(t *testing.T) {
	run := func(rev, n, seconds int, stable, flaky string) measurement {
		return measurement{turn: turn{rev, n}, wall: time.Duration(seconds) * time.Second,
			verdicts: map[string]string{"a.go:1:1 STMT": stable, "a.go:2:1 STMT": flaky, "a.go:3:1 STMT": "Killed"}}
	}
	runs := []measurement{
		run(0, 1, 10, "Killed", "Killed"), run(1, 1, 30, "Survived", "Killed"),
		run(1, 2, 20, "Survived", "Survived"), run(0, 2, 30, "Killed", "Killed"),
	}
	want := "\n## sample (testdata/sample of head)\n\n" +
		`|               |   Wall | CPU | Max RSS | Mutants | Killed | Survived | Timeout | NoCoverage | CompileError | Ignored |  Score |
|---------------|-------:|----:|--------:|--------:|-------:|---------:|--------:|-----------:|-------------:|--------:|-------:|
| base 1        | 10.0 s | n/a |     n/a |       3 |      3 |        0 |       0 |          0 |            0 |       0 | 100.0% |
| head 1        | 30.0 s | n/a |     n/a |       3 |      2 |        1 |       0 |          0 |            0 |       0 |  66.7% |
| head 2        | 20.0 s | n/a |     n/a |       3 |      1 |        2 |       0 |          0 |            0 |       0 |  33.3% |
| base 2        | 30.0 s | n/a |     n/a |       3 |      3 |        0 |       0 |          0 |            0 |       0 | 100.0% |
| base (median) | 20.0 s | n/a |     n/a |       3 |      3 |        0 |       0 |          0 |            0 |       0 | 100.0% |
| head (median) | 25.0 s | n/a |     n/a |       3 |    1.5 |      1.5 |       0 |          0 |            0 |       0 |  50.0% |
| change        | +25.0% | n/a |     n/a |       0 |   -1.5 |     +1.5 |       0 |          0 |            0 |       0 |  -50.0 |

CPU is the user and system time of all processes. Max RSS is that of the largest single process.

Verdicts that differ between base and head: 1 of 3 mutants.

Killed → Survived (1):

` + "```text\na.go:1:1 STMT\n```" + `

Verdicts that differ between runs of the same revision (1):

` + "```text\na.go:2:1 STMT: base Killed, Killed; head Killed, Survived\n```\n"
	if got := section(target{name: "sample", dir: "testdata/sample"}, runs); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}
