package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const modelDir = "../../formal/cache"

// TestManifest checks, without TLC, that checks.json fits the files around it: a check that names a
// configuration, a switch or an invariant that is not there would fail only when somebody runs it.
func TestManifest(t *testing.T) {
	m, err := readManifest(filepath.Join(modelDir, "checks.json"))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := os.ReadFile(filepath.Join(modelDir, m.Spec))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(m.Sync) {
		t.Errorf("sync is %q, want the full hash of a commit", m.Sync)
	}
	// The documents name the commit too, and have to be changed together with checks.json.
	for _, doc := range []string{filepath.Join(modelDir, "README.md"), "../../.agents/skills/verify-cache-soundness/SKILL.md"} {
		if text, err := os.ReadFile(doc); err != nil || !strings.Contains(string(text), m.Sync) {
			t.Errorf("%s does not name the sync commit %s (%v)", doc, m.Sync, err)
		}
	}
	for _, file := range m.Covers {
		if _, err := os.Stat(filepath.Join("..", "..", filepath.FromSlash(file))); err != nil {
			t.Errorf("covers: %v", err)
		}
	}
	// A switch is used in the model as "Name" \in Break or "Name" \notin Break.
	switches := map[string][]string{}
	for _, use := range regexp.MustCompile(`"(\w+)" \\(?:not)?in (Break|Fix)\b`).FindAllStringSubmatch(string(spec), -1) {
		switches[use[2]] = append(switches[use[2]], use[1])
	}
	var names, configs, broken []string
	for _, c := range m.Checks {
		if c.Name == "" || slices.Contains(names, c.Name) {
			t.Errorf("the name %q is empty or used twice", c.Name)
		}
		names = append(names, c.Name)
		configs = append(configs, c.Config)
		broken = append(broken, c.Break...)
		base, err := os.ReadFile(filepath.Join(modelDir, c.Config))
		if err != nil {
			t.Errorf("%s: %v", c.Name, err)
			continue
		}
		if _, err := configure(string(base), c); err != nil {
			t.Errorf("%s: %s: %v", c.Name, c.Config, err)
		}
		for kind, values := range map[string][]string{"Break": c.Break, "Fix": c.Fix} {
			for _, v := range values {
				if !slices.Contains(switches[kind], v) {
					t.Errorf("%s: the model has no %s switch %q", c.Name, kind, v)
				}
			}
		}
		switch {
		case c.Violates == "" && (c.Steps != 0 || c.Finding != "" || len(c.Break) > 0):
			t.Errorf("%s: expects no error, but has steps, a finding or a Break", c.Name)
		case c.Violates != "" && !strings.Contains(string(base), "\n    "+c.Violates+"\n"):
			t.Errorf("%s: %s is not an invariant of %s", c.Name, c.Violates, c.Config)
		case c.Violates != "" && c.Steps <= 0:
			t.Errorf("%s: no steps", c.Name)
		case c.Violates != "" && (c.Finding == "") == (len(c.Break) == 0):
			t.Errorf("%s: a violation is expected either of a Break or as a finding", c.Name)
		}
	}
	// Every switch that takes a guard out has a check that shows the model failing without the guard.
	for _, name := range switches["Break"] {
		if !slices.Contains(broken, name) {
			t.Errorf("no check uses the Break switch %q", name)
		}
	}
	all, err := filepath.Glob(filepath.Join(modelDir, "*.cfg"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range all {
		if !slices.Contains(configs, filepath.Base(file)) {
			t.Errorf("no check uses %s", filepath.Base(file))
		}
	}
}

func TestRunRejectsJobs(t *testing.T) {
	for _, jobs := range []int{0, -1} {
		var out strings.Builder
		ok, err := run(options{dir: modelDir, jobs: jobs, list: true}, &out)
		if ok || err == nil || err.Error() != "-jobs must be positive" {
			t.Errorf("-jobs %d: %v, %v, want the error that it must be positive", jobs, ok, err)
		}
		if out.Len() > 0 {
			t.Errorf("-jobs %d: printed %q before the error", jobs, out.String())
		}
	}
	// Listing the checks needs neither Java nor TLC.
	var out strings.Builder
	if ok, err := run(options{dir: modelDir, jobs: 1, list: true}, &out); !ok || err != nil || !strings.Contains(out.String(), "break/HeldBack: ReuseSound violated after 9 steps") {
		t.Errorf("-jobs 1 -list: %v, %v, %q", ok, err, out.String())
	}
}

func TestConfigure(t *testing.T) {
	base := "CONSTANTS\n    Break = {}\n    Fix = {}\n"
	got, err := configure(base, check{Break: []string{"A", "B"}, Fix: []string{"C"}})
	if want := "CONSTANTS\n    Break = {\"A\", \"B\"}\n    Fix = {\"C\"}\n"; err != nil || got != want {
		t.Errorf("got %q, %v, want %q", got, err, want)
	}
	if got, err := configure(base, check{}); err != nil || got != base {
		t.Errorf("without switches: got %q, %v", got, err)
	}
	if _, err := configure("CONSTANTS\n    Break = {}\n", check{}); err == nil {
		t.Error("no error without the line of Fix")
	}
}

func TestSelectChecks(t *testing.T) {
	checks := []check{{Name: "writers"}, {Name: "break/Hint"}, {Name: "deep/writers", Deep: true}}
	for _, tt := range []struct {
		pattern string
		deep    bool
		want    string
	}{
		{"", false, "writers break/Hint"},
		{"", true, "writers break/Hint deep/writers"},
		{"writers", true, "writers deep/writers"},
		{"^break/", false, "break/Hint"},
		{"deep", false, ""},
	} {
		got, err := selectChecks(checks, tt.pattern, tt.deep)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, c := range got {
			names = append(names, c.Name)
		}
		if strings.Join(names, " ") != tt.want {
			t.Errorf("-run %q, deep %v: %q, want %q", tt.pattern, tt.deep, names, tt.want)
		}
	}
	if _, err := selectChecks(checks, "(", false); err == nil {
		t.Error("no error for a pattern that is not a regular expression")
	}
}

// The output of TLC 2.19, shortened.
const (
	passed = `TLC2 Version 2.19 of 08 August 2024 (rev: 5a47802)
Starting... (2026-01-01 00:00:00)
Progress(9) at 2026-01-01 00:00:01: 20 states generated (1,200 s/min), 15 distinct states found (900 ds/min), 3 states left on queue.
Model checking completed. No error has been found.
  Estimates of the probability that TLC did not check all reachable states
33 states generated, 27 distinct states found, 0 states left on queue.
The depth of the complete state graph search is 9.
Finished in 00s at (2026-01-01 00:00:01)
`
	violated = `TLC2 Version 2.19 of 08 August 2024 (rev: 5a47802)
Error: Invariant SaveSound is violated.
Error: The behavior up to this point is:
State 1: <Initial predicate>
/\ cut = 0
/\ files = {}

State 2: <EvaluateWithoutCache line 383, col 5 to line 387, col 66 of module CacheReuse>
/\ cut = 0
/\ files = {}

State 3: <ListToSave line 399, col 5 to line 404, col 55 of module CacheReuse>
/\ cut = 0
/\ files = {}

1312 states generated, 1118 distinct states found, 649 states left on queue.
The depth of the complete state graph search is 8.
Finished in 00s at (2026-01-01 00:00:01)
`
	stopped = `TLC2 Version 2.19 of 08 August 2024 (rev: 5a47802)
Error: TLC threw an unexpected exception.
This was probably caused by an error in the spec or model.
`
	deadlock = `TLC2 Version 2.19 of 08 August 2024 (rev: 5a47802)
Error: Deadlock reached.
Error: The behavior up to this point is:
State 1: <Initial predicate>
/\ cut = 0
`
)

func TestParseOutput(t *testing.T) {
	if r := parseOutput(passed); r.failure != "" || r.violated != "" || r.generated != 33 || r.distinct != 27 || r.depth != 9 {
		t.Errorf("no error: %+v", r)
	}
	r := parseOutput(violated)
	if r.failure != "" || r.violated != "SaveSound" || r.generated != 1312 || r.distinct != 1118 {
		t.Errorf("a violation: %+v", r)
	}
	if want := "Initial EvaluateWithoutCache ListToSave"; strings.Join(r.trace, " ") != want {
		t.Errorf("the counterexample is %q, want %q", r.trace, want)
	}
	for name, out := range map[string]string{"an error in the model": stopped, "a deadlock": deadlock, "no output": ""} {
		if r := parseOutput(out); r.failure == "" {
			t.Errorf("%s: %+v, want a failure", name, r)
		}
	}
}

func TestJudge(t *testing.T) {
	steps := func(n int) []string { return make([]string, n+1) }
	pass := check{Name: "pass"}
	broken := check{Name: "broken", Break: []string{"Hint"}, Violates: "SaveSound", Steps: 6}
	finding := check{Name: "finding", Violates: "SaveSound", Steps: 7, Finding: "2"}
	for _, tt := range []struct {
		name string
		c    check
		r    result
		ok   bool
	}{
		{"no error as expected", pass, result{}, true},
		{"an unexpected violation", pass, result{violated: "SaveSound", trace: steps(3)}, false},
		{"the expected violation", broken, result{violated: "SaveSound", trace: steps(6)}, true},
		{"another invariant", broken, result{violated: "ReuseSound", trace: steps(6)}, false},
		{"another length", broken, result{violated: "SaveSound", trace: steps(5)}, false},
		{"a Break that is not noticed", broken, result{}, false},
		{"a finding that is still there", finding, result{violated: "SaveSound", trace: steps(7)}, true},
		{"a finding that is gone", finding, result{}, false},
		{"no result", pass, result{failure: "TLC stopped without a result"}, false},
		{"no result where a violation is expected", broken, result{failure: "TLC stopped without a result"}, false},
	} {
		if problem := tt.c.judge(tt.r); (problem == "") != tt.ok {
			t.Errorf("%s: %q", tt.name, problem)
		}
	}
}
