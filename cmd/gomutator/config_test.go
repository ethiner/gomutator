package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/mutators"
	"github.com/ethiner/gomutator/internal/runner"
)

// runForConfig runs gomutator with args and returns the configuration that the runner gets.
func runForConfig(t *testing.T, args ...string) (cfg runner.Config, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	called := false
	code := run(append([]string{"run"}, args...), &out, &errOut, func(_ context.Context, c runner.Config) (*runner.Report, error) {
		cfg, called = c, true
		return &runner.Report{DryRun: c.DryRun}, nil
	})
	if code != exitOK || !called {
		t.Fatalf("%q: exit code %d, stderr:\n%s", args, code, errOut.String())
	}
	return cfg, errOut.String()
}

// configCases has a value for each flag that can be in the configuration file.
var configCases = map[string]struct {
	yaml string
	args []string
}{
	"mutators":         {"[ROR, cond]", []string{"--mutators", "ROR,cond"}},
	"exclude-files":    {"\n  - '*_gen.go'\n  - internal/legacy/", []string{"--exclude-files", "*_gen.go", "--exclude-files=internal/legacy/"}},
	"skip-calls":       {"[default, 'fmt.Print*']", []string{"--skip-calls", "default,fmt.Print*"}},
	"mutants-per-line": {"2", []string{"--mutants-per-line", "2"}},
	"cross-package":    {"uncovered", []string{"--cross-package=uncovered"}},
	"no-infection":     {"true", []string{"--no-infection"}},
	"isolate-tests":    {"true", []string{"--isolate-tests"}},
	"time-budget":      {"5m", []string{"--time-budget", "5m"}},
	"timeout":          {"30s", []string{"--timeout", "30s"}},
	"parallel":         {"3", []string{"--parallel", "3"}},
	"format":           {"agent", []string{"--format", "agent"}},
	"survivors-only":   {"true", []string{"--survivors-only"}},
	"gap-kind":         {"[not_reached]\nformat: agent", []string{"--gap-kind", "not_reached", "--format", "agent"}},
	"max-gaps":         {"7\nformat: agent", []string{"--max-gaps", "7", "--format", "agent"}},
	"no-progress":      {"true", []string{"--no-progress"}},
	"min-score":        {"80.5", []string{"--min-score", "80.5"}},
	"fail-on-survived": {"true", []string{"--fail-on-survived"}},
	"cache-dir":        {"results", []string{"--cache-dir", "results"}},
	"no-cache":         {"true", []string{"--no-cache"}},
}

// TestConfigEqualsFlags checks that a setting has the same effect in the configuration file as on the command line. So
// what the cache reuses does not depend on where a setting comes from, and the file is not part of its key.
func TestConfigEqualsFlags(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	parse := func(yaml string, args ...string) runOptions {
		o, given, err := parseRunFlags(args)
		if err != nil {
			t.Fatal(err)
		}
		if yaml != "" {
			c, err := parseConfig(filepath.Join(dir, configNames[0]), dir, []byte(yaml))
			if err != nil {
				t.Fatal(err)
			}
			if err := c.merge(&o, given); err != nil {
				t.Fatal(err)
			}
		}
		if err := o.finish(); err != nil {
			t.Fatal(err)
		}
		if o.cacheDir != "" {
			// TestConfigCacheDir has what is different.
			o.cacheDir, o.cacheConf.path = "", filepath.Join(dir, o.cacheDir)
		}
		o.cacheConf.source = ""
		return o
	}
	base, _ := runForConfig(t, "--no-progress")
	allYAML, allArgs := "packages: [./a/..., ./b]\n", []string{"./a/...", "./b"}
	for i := range runFlags {
		name := runFlags[i].name
		tt, ok := configCases[name]
		if ok == runFlags[i].perRun {
			t.Errorf("--%s: has a case: %v, but perRun is %v", name, ok, runFlags[i].perRun)
		}
		if !ok {
			continue
		}
		yaml := name + ": " + tt.yaml + "\n"
		if !strings.Contains(tt.yaml, "format:") && name != "format" && name != "survivors-only" {
			allYAML, allArgs = allYAML+yaml, append(allArgs, tt.args...)
		}
		want := parse("", tt.args...)
		if got := parse(yaml); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: options\n%+v, want\n%+v", name, got, want)
		}
		if reflect.DeepEqual(want, parse("")) {
			t.Errorf("%s: the case is the default", name)
		}
		writeFiles(t, dir, map[string]string{"c.yaml": yaml})
		// Otherwise, Progress is different in each run.
		got, _ := runForConfig(t, "--config", "c.yaml", "--no-progress")
		if want, _ := runForConfig(t, append(tt.args, "--no-progress")...); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: config\n%+v, want\n%+v", name, got, want)
		}
	}
	writeFiles(t, dir, map[string]string{"c.yaml": "# all of them\nversion: 1\n" + allYAML})
	got, _ := runForConfig(t, "--config", "c.yaml")
	want, _ := runForConfig(t, allArgs...)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("all: config\n%+v, want\n%+v", got, want)
	}
	if reflect.DeepEqual(got, base) || got.Progress != nil || !slices.Equal(got.Patterns, []string{"./a/...", "./b"}) {
		t.Errorf("all: config %+v", got)
	}
}

func TestConfigPrecedence(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	defaultCalls := mutators.DefaultSkipCalls
	for _, tt := range []struct {
		yaml, args string
		ok         func(c runner.Config) bool
	}{
		// Lists are replaced, but those given several times on the command line are still combined.
		{"exclude-files: [a/**, '*_x.go']", "", func(c runner.Config) bool { return slices.Equal(c.ExcludeFiles, []string{"a/**", "*_x.go"}) }},
		{"exclude-files: [a/**]", "--exclude-files b/**", func(c runner.Config) bool { return slices.Equal(c.ExcludeFiles, []string{"b/**"}) }},
		{"exclude-files: [a/**]", "--exclude-files b/** --exclude-files c.go", func(c runner.Config) bool { return slices.Equal(c.ExcludeFiles, []string{"b/**", "c.go"}) }},
		{"skip-calls: [log.Print*]", "", func(c runner.Config) bool { return slices.Equal(c.SkipCalls, []string{"log.Print*"}) }},
		{"skip-calls: [log.Print*]", "--skip-calls none", func(c runner.Config) bool { return c.SkipCalls != nil && len(c.SkipCalls) == 0 }},
		{"skip-calls: [none]", "--skip-calls default", func(c runner.Config) bool { return slices.Equal(c.SkipCalls, defaultCalls) }},
		{"skip-calls: [none]", "--skip-calls a.B --skip-calls a.C", func(c runner.Config) bool { return slices.Equal(c.SkipCalls, []string{"a.B", "a.C"}) }},
		{"skip-calls: [none]", "", func(c runner.Config) bool { return len(c.SkipCalls) == 0 }},
		{"timeout: 1s", "", func(c runner.Config) bool { return slices.Equal(c.SkipCalls, defaultCalls) }},
		{"mutators: [ROR]", "--mutators AOR", func(c runner.Config) bool { return slices.Equal(c.Mutators, []string{"AOR"}) }},
		{"packages: [./a]", "", func(c runner.Config) bool { return slices.Equal(c.Patterns, []string{"./a"}) }},
		{"packages: [./a]", "./b ./c", func(c runner.Config) bool { return slices.Equal(c.Patterns, []string{"./b", "./c"}) }},
		// Modes.
		{"cross-package: uncovered", "--cross-package", func(c runner.Config) bool { return c.CrossPackage && !c.CrossUncovered }},
		{"cross-package: uncovered", "--no-cross-package", func(c runner.Config) bool { return !c.CrossPackage && !c.CrossUncovered }},
		{"cross-package: all", "--cross-package=uncovered", func(c runner.Config) bool { return c.CrossPackage && c.CrossUncovered }},
		// What the file turns on can be turned off, and the other way around.
		{"no-cache: true", "", func(c runner.Config) bool { return c.NoReuse }},
		{"no-cache: true", "--cache", func(c runner.Config) bool { return !c.NoReuse }},
		{"no-cache: false", "--no-cache", func(c runner.Config) bool { return c.NoReuse }},
		{"no-infection: true", "--infection", func(c runner.Config) bool { return !c.NoInfection }},
		{"no-progress: true", "", func(c runner.Config) bool { return c.Progress == nil }},
		{"no-progress: true", "--progress", func(c runner.Config) bool { return c.Progress != nil }},
		{"isolate-tests: true", "--no-isolate-tests", func(c runner.Config) bool { return !c.IsolateTests }},
		{"time-budget: 5m", "--time-budget 0", func(c runner.Config) bool { return c.TimeBudget == 0 }},
		{"mutants-per-line: 2", "--mutants-per-line=0", func(c runner.Config) bool { return c.MutantsPerLine == 0 }},
		{"parallel: 2", "--timeout 3s", func(c runner.Config) bool { return c.Parallel == 2 && c.Timeout.Seconds() == 3 }},
	} {
		writeFiles(t, dir, map[string]string{"c.yaml": tt.yaml})
		if c, _ := runForConfig(t, append(strings.Fields(tt.args), "--config=c.yaml")...); !tt.ok(c) {
			t.Errorf("%s with %q: %+v", tt.yaml, tt.args, c)
		}
	}
}

// TestConfigOtherFormat checks that the settings for one format do not get in the way of a run with another one, or of
// a dry run. On the command line, they are still errors.
func TestConfigOtherFormat(t *testing.T) {
	const agent = "format: agent\nmax-gaps: 5\ngap-kind: [not_reached]"
	for _, tt := range []struct {
		yaml, args string
		format     string
		survivors  bool
		maxGaps    int
		kinds      int
		err        string
	}{
		{yaml: agent, format: "agent", maxGaps: 5, kinds: 1},
		{yaml: agent, args: "--format json", format: "json"},
		{yaml: agent, args: "--dry-run", format: "agent"},
		{yaml: agent, args: "--max-gaps 9", format: "agent", maxGaps: 9, kinds: 1},
		{yaml: "max-gaps: 5", format: "text"},
		{yaml: "max-gaps: 5", args: "--format agent", format: "agent", maxGaps: 5},
		{yaml: "survivors-only: true", format: "text", survivors: true},
		{yaml: "survivors-only: true", args: "--no-survivors-only", format: "text"},
		{yaml: "survivors-only: true", args: "--format agent", format: "agent"},
		{yaml: "survivors-only: true", args: "--dry-run", format: "text"},
		{yaml: "format: github", args: "--dry-run", format: "text"},
		{yaml: "format: github", args: "--dry-run --format json", format: "json"},
		{yaml: agent, args: "--dry-run --max-gaps 9", err: "--max-gaps cannot be used with --dry-run"},
		{yaml: agent, args: "--format text --max-gaps 9", err: "--max-gaps cannot be used with --format text"},
		{yaml: "format: github", args: "--dry-run --format github", err: "--dry-run cannot be used with --format github"},
		{yaml: "format: agent", args: "--survivors-only", err: "--survivors-only cannot be used with --format agent"},
	} {
		o, given, err := parseRunFlags(strings.Fields(tt.args))
		if err != nil {
			t.Fatal(err)
		}
		c, err := parseConfig(filepath.Join(t.TempDir(), "c.yaml"), t.TempDir(), []byte(tt.yaml))
		if err != nil {
			t.Fatal(err)
		}
		if err = c.merge(&o, given); err == nil {
			err = o.finish()
		}
		if tt.err != "" {
			if err == nil || !strings.HasPrefix(err.Error(), tt.err) {
				t.Errorf("%q with %q: %v, want %q", tt.yaml, tt.args, err, tt.err)
			}
			continue
		}
		if err != nil || o.format != tt.format || o.survivors != tt.survivors || o.maxGaps != tt.maxGaps || len(o.gapKinds) != tt.kinds {
			t.Errorf("%q with %q: %+v, %v", tt.yaml, tt.args, o, err)
		}
	}
}

func TestConfigErrors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".gomutator.yaml")
	for yaml, want := range map[string]string{
		// Keys.
		"timeout: 30s\nmutator: [ROR]": `:2: unknown key "mutator" (did you mean "mutators"?)`,
		"exclude_files: [a.go]":        `:1: unknown key "exclude_files" (did you mean "exclude-files"?)`,
		"package: [a]":                 `:1: unknown key "package" (did you mean "packages"?)`,
		"cache: true":                  `:1: unknown key "cache" (did you mean "no-cache"?)`,
		"nonsense: 1":                  `:1: unknown key "nonsense" (the keys are the names of the flags`,
		"help: true":                   `:1: unknown key "help" (`,
		"outputs: x":                   `:1: unknown key "outputs" (the keys`, // not a hint to a key that is not allowed
		"<<: {timeout: 30s}":           `:1: a key must be a string, not << (merge)`,
		"1: 2":                         `:1: a key must be a string, not the number 1`,
		"? [a]\n: 1":                   `:1: a key must be a string, not a list`,
		"timeout: 1s\nparallel: 2\n\"timeout\": 1s": `:3: duplicate key "timeout" (it is in line 1 too)`,
		"packages: [a]\npackages: [b]":              `:2: duplicate key "packages" (it is in line 1 too)`,
		"version: 1\nversion: 1":                    `:2: duplicate key "version"`,
		"foo: 1\nversion: 2":                        `:2: version must be 1, not the number 2`,
		"version: '1'":                              `:1: version must be 1, not the string "1"`,
		"version: 1.0":                              `:1: version must be 1, not the number 1.0`,
		"version:":                                  `:1: version must be 1, not an empty value`,
		// Types.
		"no-cache: yes":             `:1: no-cache must be true or false, not the string "yes"`,
		"no-cache: off":             `:1: no-cache must be true or false, not the string "off"`,
		"no-cache: 1":               `:1: no-cache must be true or false, not the number 1`,
		"no-cache: 'true'":          `:1: no-cache must be true or false, not the string "true"`,
		"no-cache: !!bool yes":      `:1: no-cache must be true or false, not the boolean yes`,
		"no-cache:":                 `:1: no-cache must be true or false, not an empty value`,
		"no-cache: ~":               `:1: no-cache must be true or false, not an empty value`,
		"no-cache: [true]":          `:1: no-cache must be true or false, not a list`,
		"timeout: 30":               `:1: timeout must be a string, such as "30s", not the number 30`,
		"timeout: null":             `:1: timeout must be a string, such as "30s", not an empty value`,
		"timeout: {a: b}":           `:1: timeout must be a string, such as "30s", not a mapping`,
		"cache-dir: 2024-01-01":     `:1: cache-dir must be a string, such as "../gomutator-cache", not 2024-01-01 (timestamp)`,
		"cache-dir: !x y":           `:1: cache-dir must be a string, such as "../gomutator-cache", not y (!x)`,
		"parallel: '4'":             `:1: parallel must be an integer, such as 4, not the string "4"`,
		"parallel: 1.5":             `:1: parallel must be an integer, such as 4, not the number 1.5`,
		"parallel: 0x10":            `:1: parallel must be an integer, such as 4, not the number 0x10`,
		"parallel: 010":             `:1: parallel must be an integer, such as 4, not the number 010`,
		"parallel: 1_0":             `:1: parallel must be an integer, such as 4, not the number 1_0`,
		"min-score: '80'":           `:1: min-score must be a number, such as 80, not the string "80"`,
		"min-score: .nan":           `:1: min-score must be a number, such as 80, not the number .nan`,
		"min-score: 80%":            `:1: min-score must be a number, such as 80, not the string "80%"`,
		"cross-package: true":       `:1: cross-package must be all or uncovered, or left out, not the boolean true`,
		"cross-package: of":         `:1: cross-package must be all or uncovered, or left out, not the string "of"`,
		"mutators: ROR":             `:1: mutators must be a list of strings, such as ["ROR", "AOR"], not the string "ROR"`,
		"mutators:":                 `:1: mutators must be a list of strings, such as ["ROR", "AOR"], not an empty value`,
		"mutators: []":              `:1: mutators is an empty list (`,
		"mutators:\n  - ROR\n  -":   `:3: the items of mutators must be strings, not an empty value`,
		"mutators:\n  - ROR\n  - 1": `:3: the items of mutators must be strings, not the number 1`,
		"mutators:\n  - [ROR]":      `:2: the items of mutators must be strings, not a list`,
		"mutators:\n  - ROR,AOR":    `:2: an item of mutators has a comma: "ROR,AOR" (`,
		"exclude-files:\n  - ''":    `:2: exclude-files has an empty item`,
		"packages: ./...":           `:1: packages must be a list of strings, such as ["./..."], not the string "./..."`,
		"packages:\n- ./a\n- -x=y":  `:3: invalid package pattern: "-x=y"`,
		"parallel: &n 4":            `:1: parallel must be an integer, such as 4, not an anchor or alias (`,
		"format: text\nskip-calls: &a [a.B]\nexclude-files: *a": `:2: skip-calls must be a list of strings, such as ["default", "example.com/metrics.Inc"], not an anchor or alias (`,
		"mutators: [&a ROR, *a]":                                `:1: the items of mutators must be strings, not an anchor or alias (`,
		// Values, which the flags check.
		"timeout: 30 seconds":             `:1: timeout must be a positive duration with a unit, such as 30s or 2m: "30 seconds"`,
		"timeout: -5s":                    `:1: invalid value for timeout: "-5s"`,
		"cache-dir: ''":                   `:1: invalid value for cache-dir: ""`,
		"cache-dir: ~/cache":              `:1: cache-dir: ~ does not stand for the home directory here: "~/cache"`,
		"time-budget: 5":                  `:1: time-budget must be a string, such as "5m", not the number 5`,
		"parallel: 0":                     `:1: parallel must be an integer of 1 or more: "0"`,
		"mutants-per-line: -1":            `:1: mutants-per-line must be an integer of 1 or more, or 0 for no limit: "-1"`,
		"min-score: 101":                  `:1: min-score must be a number from 0 to 100: "101"`,
		"format: xml":                     `:1: format: unknown format: "xml" (choose from text, json, github, agent)`,
		"mutators: [XOR]":                 `:1: mutators: unknown mutator: "XOR"`,
		"gap-kind: [x]":                   `:1: gap-kind: unknown kind of gap: "x"`,
		"timeout: 1s\nskip-calls: [a.b.]": `:2: skip-calls: invalid pattern: a.b.`,
		"timeout: 1s\nexclude-files: [a.go, ../x.go]": `:2: invalid exclude-files pattern: "../x.go" (use a file name or a path relative to ` + dir + `; .. and`,
		"exclude-files: ['[']":                        `:1: invalid exclude-files pattern: "["`,
		"exclude-files: [/abs/x.go]":                  `:1: invalid exclude-files pattern: "/abs/x.go"`,
		"skip-calls: [none, default, a.B]":            `:1: skip-calls: none cannot be combined with other values`,
		// The document.
		"- a":                        `:1: the file must have keys and values, such as min-score: 80, not a list`,
		"timeout":                    `:1: the file must have keys and values, such as min-score: 80, not the string "timeout"`,
		"null":                       `:1: the file must have keys and values, such as min-score: 80, not an empty value`,
		"timeout: 1s\n---\na: 1":     `: the file must have only one YAML document`,
		"timeout: 1s\n\tparallel: 1": `: invalid YAML: line 2: `,
		"timeout: [":                 `: invalid YAML: line 1: `,
		"exclude-files: [*_gen.go]":  `: invalid YAML: `,
		"exclude-files: [**/a.go]":   `: invalid YAML: `,
	} {
		_, err := parseConfig(path, dir, []byte(yaml))
		if err == nil || !strings.HasPrefix(err.Error(), path+want) {
			t.Errorf("%q: %v, want %s", yaml, err, path+want)
		}
		if strings.Contains(yaml, "[*") && (err == nil || !strings.Contains(err.Error(), "must be in quotes")) {
			t.Errorf("%q: no hint about the quotes: %v", yaml, err)
		}
	}
	for i := range runFlags {
		if name := runFlags[i].name; runFlags[i].perRun {
			_, err := parseConfig(path, dir, []byte(name+": true"))
			if want := path + `:1: "` + name + `" cannot be in the configuration file, because it is for a single run (use the flag --` + name + `)`; err == nil || err.Error() != want {
				t.Errorf("%s: %v, want %s", name, err, want)
			}
		}
	}
	var perRun []string
	for i := range runFlags {
		if runFlags[i].perRun {
			perRun = append(perRun, runFlags[i].name)
		}
	}
	slices.Sort(perRun)
	if want := []string{"config", "dry-run", "include-test-changes", "no-config", "only", "output", "since"}; !slices.Equal(perRun, want) {
		t.Errorf("not allowed: %q, want %q", perRun, want)
	}
}

func TestConfigValid(t *testing.T) {
	dir := t.TempDir()
	for yaml, want := range map[string]int{ // number of values
		"":                                  0,
		"# only a comment\n\n":              0,
		"---\n":                             0,
		"\ufeff":                            0,
		"{}":                                0,
		"version: 1":                        0,
		"version: 1\npackages: [a, ./b]":    0,
		"---\ntimeout: 30s\n...\n":          1,
		"\ufefftimeout: 30s\r\nparallel: 2": 2,
		"{timeout: 30s, \"parallel\": 2}":   2,
		"no-cache: True\nno-infection: FALSE\nmin-score: 0":      3,
		"timeout: \"30s\"\ntime-budget: '0'\nformat: >-\n  text": 3,
		"cache-dir: !!str 2024":                                  1,
	} {
		if c, err := parseConfig(filepath.Join(dir, "c.yaml"), dir, []byte(yaml)); err != nil || len(c.values) != want {
			t.Errorf("%q: %+v, %v; want %d values", yaml, c, err, want)
		}
	}
	for _, file := range []string{"README.md", "skills/gomutator/SKILL.md"} {
		b, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(file)))
		if err != nil {
			t.Fatal(err)
		}
		examples := 0
		for _, block := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "```yaml\n")[1:] {
			block, _, _ = strings.Cut(block, "```")
			if !strings.Contains(block, "\nexclude-files:") {
				continue // of GitHub Actions
			}
			examples++
			if c, err := parseConfig(filepath.Join(dir, "c.yaml"), dir, []byte(block)); err != nil || len(c.values) < 4 || len(c.patterns) != 2 {
				t.Errorf("example in %s: %+v, %v", file, c, err)
			}
		}
		if examples != 1 {
			t.Errorf("%s has %d examples, want 1", file, examples)
		}
	}
	// The example in the help.
	var help bytes.Buffer
	writeConfigHelp(&help)
	_, rest, _ := strings.Cut(help.String(), "\n\n")
	example, _, _ := strings.Cut(rest, "\n\n")
	if c, err := parseConfig(filepath.Join(dir, "c.yaml"), dir, []byte(example)); err != nil || len(c.values) != 4 || len(c.patterns) != 2 {
		t.Errorf("example in the help: %+v, %v\n%s", c, err, example)
	}
}

func TestFindConfig(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		".gomutator.yaml":           "",
		"ws/.gomutator.yaml":        "",
		"ws/mod/.gomutator.yml":     "",
		"ws/mod/sub/deep/":          "",
		"ws/mod/own/.gomutator.yml": "",
		"ws/other/sub/":             "",
		"ws/both/.gomutator.yaml":   "",
		"ws/both/.gomutator.yml":    "",
		"ws/both/sub/":              "",
		"none/sub/":                 "",
	})
	at := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	for _, tt := range []struct {
		wd        string
		work, mod string // relative to root, or as they are if they are not files
		want, err string
	}{
		{"ws/mod/sub/deep", "", "ws/mod/go.mod", "ws/mod/.gomutator.yml", ""},
		{"ws/mod/own", "", "ws/mod/go.mod", "ws/mod/own/.gomutator.yml", ""},
		{"ws/other/sub", "", "ws/other/go.mod", "", ""}, // not the one of ws
		{"ws/other/sub", "off", "ws/other/go.mod", "", ""},
		{"ws/other/sub", "ws/go.work", "ws/other/go.mod", "ws/.gomutator.yaml", ""},
		{"ws/mod/sub", "ws/go.work", "ws/mod/go.mod", "ws/mod/.gomutator.yml", ""}, // only the closest one
		{"ws", "ws/go.work", os.DevNull, "ws/.gomutator.yaml", ""},
		{"none/sub", "none/go.work", "none/sub/go.mod", "", ""},     // not the one above the workspace
		{"ws/other/sub", "none/go.work", "ws/other/go.mod", "", ""}, // the workspace is elsewhere
		{"ws/mod/sub", "none/go.work", "ws/mod/go.mod", "ws/mod/.gomutator.yml", ""},
		{"ws", "", os.DevNull, "", ""}, // no module, so nothing says how far to go
		{"ws", "", "", "", ""},
		{"ws/both/sub", "", "ws/both/go.mod", "", at("ws/both") + " has both .gomutator.yaml and .gomutator.yml; "},
		{"ws/both/sub", "", "ws/both/sub/go.mod", "", ""},
	} {
		env := goEnv{tt.work, tt.mod}
		for _, p := range []*string{&env.GOWORK, &env.GOMOD} {
			if strings.Contains(*p, "go.") {
				*p = at(*p)
			}
		}
		want := ""
		if tt.want != "" {
			want = at(tt.want)
		}
		got, err := findConfig(at(tt.wd), configFlags{}, func() (goEnv, error) { return env, nil })
		if got != want || (err == nil) != (tt.err == "") || err != nil && !strings.HasPrefix(err.Error(), tt.err) {
			t.Errorf("%s (GOWORK %q, GOMOD %q): %q, %v; want %q, %q", tt.wd, tt.work, tt.mod, got, err, want, tt.err)
		}
		got, err = findConfig(at(tt.wd), configFlags{off: true}, nil)
		if got != "" || err != nil {
			t.Errorf("%s with --no-config: %q, %v", tt.wd, got, err)
		}
	}
	if _, err := findConfig(root, configFlags{path: "x", off: true}, nil); err == nil || err.Error() != "--config cannot be used with --no-config" {
		t.Errorf("both flags: %v", err)
	}
	if _, err := findConfig(at("ws"), configFlags{}, func() (goEnv, error) { return goEnv{}, errors.New("no go") }); err == nil || !strings.HasSuffix(err.Error(), "no go") {
		t.Errorf("go env fails: %v", err)
	}
}

// TestConfigDiscovery checks with the real go command which file is used, and what is printed.
func TestConfigDiscovery(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		".gomutator.yaml":     "nonsense: 1", // never read
		"ws/go.work":          "go 1.22\n\nuse ./a\n",
		"ws/.gomutator.yaml":  "parallel: 2",
		"ws/a/go.mod":         "module example.com/a\n\ngo 1.22\n",
		"ws/a/sub/":           "",
		"ws/ci.yaml":          "parallel: 3",
		"ws/bad.yaml":         "mutator: [ROR]",
		"ws/a/dir.yaml/x.txt": "",
	})
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("GOWORK", "")
	// As the run sees it: on macOS, for example, the temporary directory is a link.
	t.Chdir(filepath.Join(root, "ws", "a", "sub"))
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Dir(filepath.Dir(wd))
	for _, tt := range []struct {
		args     []string
		gowork   string
		parallel int
		path     string
	}{
		{nil, "", 2, ".gomutator.yaml"},
		{[]string{"--dry-run"}, "", 2, ".gomutator.yaml"},
		{[]string{"--parallel=5"}, "", 5, ".gomutator.yaml"},
		{[]string{"--no-config"}, "", 0, ""},
		{nil, "off", 0, ""},
		{[]string{"--config", "../../ci.yaml"}, "", 3, "ci.yaml"},
		{[]string{"--config", filepath.Join(ws, "ci.yaml")}, "off", 3, "ci.yaml"},
	} {
		t.Setenv("GOWORK", tt.gowork)
		want := ""
		if tt.path != "" {
			want = "config: " + filepath.Join(ws, tt.path) + "\n"
		}
		if c, stderr := runForConfig(t, append(tt.args, "--no-progress")...); c.Parallel != tt.parallel || stderr != want {
			t.Errorf("%q, GOWORK=%s: parallel %d, stderr %q; want %d, %q", tt.args, tt.gowork, c.Parallel, stderr, tt.parallel, want)
		}
	}
	for _, tt := range []struct{ args, want string }{
		{"--config nope.yaml", "could not read the configuration file: open " + filepath.Join(wd, "nope.yaml")},
		{"--config ../dir.yaml", "could not read the configuration file: "},
		{"--config ../../bad.yaml", filepath.Join(ws, "bad.yaml") + `:1: unknown key "mutator" (did you mean "mutators"?)`},
		{"--config ../../ci.yaml --no-config", "--config cannot be used with --no-config\n"},
		{"--no-config --config nope.yaml", "--config cannot be used with --no-config\n"},
	} {
		for _, sub := range []string{"run", "cache info"} {
			var stdout, stderr bytes.Buffer
			code := run(append(strings.Fields(sub), strings.Fields(tt.args)...), &stdout, &stderr, noRun(t))
			if got := strings.TrimPrefix(stderr.String(), "gomutator: "); code != exitError || !strings.HasPrefix(got, tt.want) {
				t.Errorf("%s %s: exit code %d, stderr %q, want %q", sub, tt.args, code, got, tt.want)
			}
		}
	}
}

// TestConfigPaths checks that the paths in the file mean the same wherever gomutator runs.
func TestConfigPaths(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, "elsewhere")
	yaml := `
packages: [., ./..., ./sub, sub/x, ../out, example.com/a/..., '` + abs + `']
exclude-files: ['*_gen.go', sub/gen/, ./a.go]
cache-dir: results
`
	parse := func(wd string) (*configFile, runOptions) {
		c, err := parseConfig(filepath.Join(root, ".gomutator.yaml"), wd, []byte(yaml))
		if err != nil {
			t.Fatal(err)
		}
		var o runOptions
		if err := c.merge(&o, nil); err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(root, "results"); o.cacheConf.path != want {
			t.Errorf("in %s: cache directory %q, want %q", wd, o.cacheConf.path, want)
		}
		return c, o
	}
	_, o := parse(root)
	if want := []string{".", "./...", "./sub", "sub/x", "../out", "example.com/a/...", abs}; !slices.Equal(o.patterns, want) {
		t.Errorf("packages %q, want %q", o.patterns, want)
	}
	if want := []string{"*_gen.go", "sub/gen/", "./a.go"}; !slices.Equal(o.excludeFiles, want) {
		t.Errorf("exclude-files %q, want %q", o.excludeFiles, want)
	}
	_, o = parse(filepath.Join(root, "sub"))
	if want := []string{"..", "../...", ".", "sub/x", "../../out", "example.com/a/...", abs}; !slices.Equal(o.patterns, want) {
		t.Errorf("packages from sub: %q, want %q", o.patterns, want)
	}
	if want := []string{"*_gen.go", runner.ExcludeBelow(root, "sub/gen/"), runner.ExcludeBelow(root, "./a.go")}; !slices.Equal(o.excludeFiles, want) {
		t.Errorf("exclude-files from sub: %q, want %q", o.excludeFiles, want)
	}
	// With --config, the file can also be below the current directory.
	c, _ := parse(filepath.Dir(root))
	name := filepath.Base(root)
	for p, want := range map[string]string{".": "./" + name, "./...": "./" + name + "/...", "../out": "./out", "..": "."} {
		if got := c.packagePattern(p); got != want {
			t.Errorf("%s from above: %q, want %q", p, got, want)
		}
	}
	yaml = "cache-dir: '" + abs + "'"
	if c, err := parseConfig(filepath.Join(root, "c.yaml"), root, []byte(yaml)); err != nil {
		t.Error(err)
	} else if err := c.merge(&o, nil); err != nil || o.cacheConf.path != abs {
		t.Errorf("absolute cache-dir: %q, %v", o.cacheConf.path, err)
	}
	if runtime.GOOS == "windows" {
		if s, err := c.cacheSetting(`\cache`); err != nil || s.path != filepath.VolumeName(root)+`\cache` {
			t.Errorf(`\cache: %q, %v`, s.path, err)
		}
		if got := c.packagePattern(`.\...`); got != "./"+name+"/..." {
			t.Errorf(`.\...: %q`, got)
		}
	}
}

// TestConfigOtherDrive checks that the paths in the file do not depend on the drive of the current directory. No
// directory has to exist for this, so the drives do not have to either.
func TestConfigOtherDrive(t *testing.T) {
	for _, tt := range []struct{ dir, path, want string }{
		{"/a/b", "c", "/a/b/c"},
		{"/a/b", "../c/", "/a/c"},
		{"/a/b", "/c/../d", "/d"},
		{"/", "c", "/c"},
	} {
		if runtime.GOOS == "windows" {
			tt.dir = "Q:" + tt.dir
			tt.want = filepath.FromSlash("Q:" + tt.want)
		}
		if got, err := pathBelow(tt.dir, tt.path); err != nil || got != tt.want {
			t.Errorf("pathBelow(%q, %q) = %q, %v; want %q", tt.dir, tt.path, got, err, tt.want)
		}
	}
	if runtime.GOOS != "windows" {
		return
	}
	for _, tt := range []struct{ dir, path, want string }{
		{`Q:\a`, `\cache`, `Q:\cache`},
		{`Q:\a`, `/cache/x`, `Q:\cache\x`},
		{`Q:\`, `\cache`, `Q:\cache`},
		{`Q:\a`, `cache`, `Q:\a\cache`},
		{`Q:\a`, `R:\cache`, `R:\cache`},
		{`Q:\a`, `\\server\share\cache`, `\\server\share\cache`},
		{`\\server\share\a`, `\cache`, `\\server\share\cache`},
		{`\\server\share\a`, `cache`, `\\server\share\a\cache`},
	} {
		if got, err := pathBelow(tt.dir, tt.path); err != nil || got != tt.want {
			t.Errorf("pathBelow(%q, %q) = %q, %v; want %q", tt.dir, tt.path, got, err, tt.want)
		}
	}
	for _, path := range []string{`Q:cache`, `R:cache`, `Q:`} {
		if got, err := pathBelow(`Q:\a`, path); err == nil {
			t.Errorf("pathBelow(%q) = %q, want an error", path, got)
		}
	}
	c, err := parseConfig(`Q:\repo\.gomutator.yaml`, `R:\work`, []byte(`
packages: [./a/..., '.\b', example.com/c]
exclude-files: [gen/, '*_x.go']
cache-dir: \cache`))
	if err != nil {
		t.Fatal(err)
	}
	var o runOptions
	if err := c.merge(&o, nil); err != nil {
		t.Fatal(err)
	}
	if want := []string{`Q:\repo\a\...`, `Q:\repo\b`, "example.com/c"}; !slices.Equal(o.patterns, want) {
		t.Errorf("packages %q, want %q", o.patterns, want)
	}
	if want := []string{runner.ExcludeBelow(`Q:\repo`, "gen/"), "*_x.go"}; !slices.Equal(o.excludeFiles, want) {
		t.Errorf("exclude-files %q, want %q", o.excludeFiles, want)
	}
	if o.cacheConf.path != `Q:\cache` {
		t.Errorf(`cache-dir %q, want Q:\cache`, o.cacheConf.path)
	}
	// Such a pattern would be on the drive of the current directory.
	if _, err := parseConfig(`Q:\repo\.gomutator.yaml`, `R:\work`, []byte(`exclude-files: [\gen\x.go]`)); err == nil {
		t.Error(`exclude-files \gen\x.go: no error`)
	}
}

// TestConfigCacheDir checks the order of the flag, the environment variable, and the file, for run and for cache.
func TestConfigCacheDir(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"go.mod":          "module example.com/a\n\ngo 1.22\n",
		"sub/":            "",
		".gomutator.yaml": "cache-dir: fromfile",
	})
	t.Setenv("GOWORK", "off")
	t.Chdir(filepath.Join(root, "sub"))
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root = filepath.Dir(wd)
	file := filepath.Join(root, ".gomutator.yaml")
	for _, tt := range []struct {
		args         []string
		env          string
		want, source string
	}{
		{nil, "", filepath.Join(root, "fromfile"), "cache-dir in " + file},
		{nil, "fromenv", filepath.Join(wd, "fromenv"), cache.EnvDir},
		{[]string{"--cache-dir", "fromflag"}, "fromenv", filepath.Join(wd, "fromflag"), "--cache-dir"},
		{[]string{"--no-config"}, "", filepath.Join(wd, ".gomutator"), "CI (TF_BUILD is set)"},
	} {
		t.Setenv(cache.EnvDir, tt.env)
		t.Setenv("TF_BUILD", "1") // the file also comes before the defaults
		if c, _ := runForConfig(t, append(tt.args, "--dry-run")...); c.CacheDir != tt.want {
			t.Errorf("run %q, %s=%s: %q, want %q", tt.args, cache.EnvDir, tt.env, c.CacheDir, tt.want)
		}
		var stdout, stderr bytes.Buffer
		if code := run(append([]string{"cache", "info"}, tt.args...), &stdout, &stderr, noRun(t)); code != exitOK ||
			!strings.Contains(stdout.String(), " "+tt.want+" (does not exist yet)\n") || !strings.Contains(stdout.String(), " "+tt.source+"\n") {
			t.Errorf("cache info %q, %s=%s: exit code %d, want %q and %q\n%s%s", tt.args, cache.EnvDir, tt.env, code, tt.want, tt.source, &stdout, &stderr)
		}
	}
	// A directory that cannot be used is an error that names the key.
	t.Setenv(cache.EnvDir, "")
	writeFiles(t, root, map[string]string{"fromfile": "a file"})
	var stdout, stderr bytes.Buffer
	if code := run([]string{"run"}, &stdout, &stderr, noRun(t)); code != exitError || !strings.Contains(stderr.String(), "gomutator: cache-dir in "+file+": cannot use ") {
		t.Errorf("exit code %d, stderr %q", code, stderr.String())
	}
}

// TestConfigRealRun checks with the real go command that the packages and files that a file above the current directory
// names are the right ones.
func TestConfigRealRun(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the go command")
	}
	root := t.TempDir()
	const code = "\n\nfunc F(a int) bool { return a > 1 }\n"
	writeFiles(t, root, map[string]string{
		"go.mod":          "module example.com/a\n\ngo 1.22\n",
		"sub/x/x.go":      "package x" + code,
		"sub/x/gen/g.go":  "package gen" + code,
		"x/gen/g.go":      "package gen" + code,
		"y/y.go":          "package y" + code,
		"z/z.go":          "package z" + code,
		".gomutator.yaml": "packages: [./sub/..., ./x/..., ./y]\nexclude-files: [x/gen/, sub/nothing/]\nmutators: [ROR]",
	})
	t.Setenv("GOWORK", "off")
	t.Chdir(filepath.Join(root, "sub"))
	var stdout, stderr bytes.Buffer
	if code := run([]string{"run", "--dry-run"}, &stdout, &stderr, runner.Run); code != exitOK {
		t.Fatalf("exit code %d\n%s", code, &stderr)
	}
	out := filepath.ToSlash(stdout.String())
	for file, want := range map[string]bool{" x/x.go:3:": true, " x/gen/g.go:3:": true, "y/y.go:3:": true, "../x/gen/g.go:3:": false, "z/z.go:3:": false} {
		if got := strings.Contains(out, file); got != want {
			t.Errorf("mutants in %s: %v, want %v\n%s", file, got, want, out)
		}
	}
	if s := stderr.String(); strings.Count(s, "matches no file") != 1 || !strings.Contains(s, "pattern sub/nothing/ matches no file") || strings.Contains(s, "relative to the current directory") {
		t.Errorf("stderr:\n%s", s)
	}
}
