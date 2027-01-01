package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestEditDistance(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want int
	}{
		{"", "", 0}, {"", "abc", 3}, {"abc", "", 3}, {"since", "since", 0},
		{"mutator", "mutators", 1}, {"mutators", "mutator", 1}, {"formst", "format", 1},
		{"formta", "format", 2}, {"kitten", "sitting", 3}, {"ä", "a", 1},
	} {
		if got := editDistance(tt.a, tt.b); got != tt.want {
			t.Errorf("editDistance(%q, %q) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

// TestUnknownFlag checks the suggestions of all subcommands for unknown flags.
func TestUnknownFlag(t *testing.T) {
	for _, tt := range []struct{ args, want string }{
		{"run --mutator", "unknown flag: --mutator (did you mean --mutators?)"},
		{"run --mutator=ROR", "unknown flag: --mutator=ROR (did you mean --mutators?)"},
		{"run -formta json", "unknown flag: -formta (did you mean --format?)"},
		{"run --no-cach", "unknown flag: --no-cach (did you mean --no-cache?)"},
		{"run --no-dryrun", "unknown flag: --no-dryrun (did you mean --no-dry-run?)"},
		{"run --hepl", "unknown flag: --hepl (did you mean --help?)"},
		{"run --timeouts", "unknown flag: --timeouts (did you mean --timeout?)"}, // the closest one
		{"run --nope", "unknown flag: --nope"},
		{"run --mutat", "unknown flag: --mutat"}, // distance 3
		{"run -x", "unknown flag: -x"},
		{"run --", "unknown flag: --"},
		{"run --no-no-cache", "unknown flag: --no-no-cache"}, // the negation of --no-cache is --cache
		{"run --no-since", "unknown flag: --no-since"},
		{"cache info --cachedir x", "unknown flag: --cachedir (did you mean --cache-dir?)"},
		{"init-skill --forec", "unknown flag: --forec (did you mean --force?)"},
		{"init-skill -d x", "unknown flag: -d"}, // too short to tell
	} {
		var stdout, stderr bytes.Buffer
		if code := run(strings.Fields(tt.args), &stdout, &stderr, noRun(t)); code != exitError || stdout.Len() != 0 || stderr.String() != tt.want+"\n" {
			t.Errorf("%s: exit code %d, stdout %q, stderr %q; want %q", tt.args, code, stdout.String(), stderr.String(), tt.want)
		}
	}
}

func TestNegatedFlags(t *testing.T) {
	for _, tt := range []struct {
		args string
		on   func(o runOptions) bool
		want bool
	}{
		{"--dry-run --no-dry-run", func(o runOptions) bool { return o.dryRun }, false},
		{"--no-dry-run --dry-run", func(o runOptions) bool { return o.dryRun }, true},
		{"--fail-on-survived --no-fail-on-survived", func(o runOptions) bool { return o.failSurv }, false},
		{"--survivors-only --no-survivors-only --format json", func(o runOptions) bool { return o.survivors }, false},
		{"--include-test-changes --no-include-test-changes", func(o runOptions) bool { return o.testDiff }, false},
		{"--no-cache --cache", func(o runOptions) bool { return o.noCache }, false},
		{"--cache --no-cache", func(o runOptions) bool { return o.noCache }, true},
		{"--no-infection --infection", func(o runOptions) bool { return o.noInf }, false},
		{"--no-progress --progress", func(o runOptions) bool { return o.noProg }, false},
		{"--cross-package=uncovered --no-cross-package", func(o runOptions) bool { return o.cross || o.uncovered }, false},
		{"--cross-package=uncovered --no-cross-package --cross-package", func(o runOptions) bool { return o.cross && !o.uncovered }, true},
	} {
		if o, err := parseRunArgs(strings.Fields(tt.args)); err != nil || tt.on(o) != tt.want {
			t.Errorf("%s: %+v, %v; want %v", tt.args, o, err, tt.want)
		}
	}
	for _, a := range []string{"--no-dry-run=true", "--no-cross-package=all", "--cache=1", "--no-config=1"} {
		if _, err := parseRunArgs([]string{a}); err == nil || !strings.HasSuffix(err.Error(), " takes no value: "+a) {
			t.Errorf("%s: err = %v", a, err)
		}
	}
}

// checkFlags checks that each flag of a table has what its kind needs, and that no name is used twice.
func checkFlags[T any](t *testing.T, flags []flagDef[T]) {
	t.Helper()
	names := []string{"h", "help"}
	for i := range flags {
		f := &flags[i]
		names = append(names, f.name)
		if n := f.negation(); n != "" {
			names = append(names, n)
		}
		if f.set == nil || f.summary == "" || strings.Contains(f.summary, "\n") || strings.HasSuffix(f.summary, ".") {
			t.Errorf("--%s: no set, or the summary is not one line without a period: %q", f.name, f.summary)
		}
		if f.takesValue() != (f.example != "") || (f.kind == boolFlag) != (f.arg == "") || (f.kind == modeFlag) != (len(f.modes) > 0) {
			t.Errorf("--%s: example %q, arg %q, or modes %q does not fit the kind", f.name, f.example, f.arg, f.modes)
		}
	}
	slices.Sort(names)
	if unique := slices.Compact(slices.Clone(names)); len(unique) != len(names) {
		t.Errorf("a name is used twice: %q", names)
	}
}

func TestFlagTables(t *testing.T) {
	checkFlags(t, runFlags)
	checkFlags(t, cacheFlags)
	checkFlags(t, initSkillFlags)
	// The example in the message for a missing value is a valid value.
	for i := range runFlags {
		f := &runFlags[i]
		if !f.takesValue() {
			continue
		}
		_, err := parseRunArgs([]string{"--" + f.name})
		if want := fmt.Sprintf("--%s requires a value (for example: --%s %s)", f.name, f.name, f.example); err == nil || err.Error() != want {
			t.Errorf("--%s without a value: %v, want %q", f.name, err, want)
		}
		args := []string{"--" + f.name, strings.Trim(f.example, "'")}
		if f.name == "gap-kind" || f.name == "max-gaps" {
			args = append(args, "--format", "agent") // an error without it
		}
		if _, err := parseRunArgs(args); err != nil {
			t.Errorf("--%s with its example: %v", f.name, err)
		}
	}
}

// TestHelp checks each way to ask for a help. None of them runs anything or creates a file.
func TestHelp(t *testing.T) {
	t.Chdir(t.TempDir())
	const runHelp, cacheHelp, skillHelp = "Usage: gomutator run ", "Usage: gomutator cache ", "Usage: gomutator init-skill "
	for args, want := range map[string]string{
		"help":                              "Usage: gomutator <subcommand> ",
		"--help":                            "Usage: gomutator <subcommand> ",
		"-h":                                "Usage: gomutator <subcommand> ",
		"help help":                         "Usage: gomutator <subcommand> ",
		"help --help":                       "Usage: gomutator <subcommand> ",
		"help run":                          runHelp,
		"--help run":                        runHelp,
		"run --help":                        runHelp,
		"run -h":                            runHelp,
		"run ./... --since main -help":      runHelp,
		"run --include-test-changes -h":     runHelp, // although it is an error without --since
		"run --cache-dir c --output o/o -h": runHelp,
		"help cache":                        cacheHelp,
		"help cache prune":                  cacheHelp,
		"cache info -h":                     cacheHelp,
		"help init-skill":                   skillHelp,
		"init-skill --help":                 skillHelp,
		"init-skill --dir d -h":             skillHelp,
		"help version":                      "Usage: gomutator version\n",
		"version --help":                    "Usage: gomutator version\n",
		"version -h":                        "Usage: gomutator version\n",
	} {
		var stdout, stderr bytes.Buffer
		if code := run(strings.Fields(args), &stdout, &stderr, noRun(t)); code != exitOK || stderr.Len() != 0 || !strings.HasPrefix(stdout.String(), want) {
			t.Errorf("%s: exit code %d, stderr %q, stdout:\n%s", args, code, stderr.String(), stdout.String())
		}
		for _, line := range strings.Split(stdout.String(), "\n") {
			if utf8.RuneCountInString(line) > helpWidth || strings.TrimRight(line, " ") != line {
				t.Errorf("%s: a line is too long or ends with a space: %q", args, line)
			}
		}
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Errorf("entries = %v, %v; want none", entries, err)
	}
	for args, want := range map[string]string{
		"help nope":          "unknown subcommand: nope\n",
		"run --since --help": `invalid value for --since: "--help"`, // as for any other flag
	} {
		var stdout, stderr bytes.Buffer
		if code := run(strings.Fields(args), &stdout, &stderr, noRun(t)); code != exitError || stdout.Len() != 0 || !strings.HasPrefix(stderr.String(), want) {
			t.Errorf("%s: exit code %d, stdout %q, stderr %q; want %q", args, code, stdout.String(), stderr.String(), want)
		}
	}
}

// TestHelpContents checks that the help of run has every flag of the table, and that the short help is short and
// has every subcommand.
func TestHelpContents(t *testing.T) {
	var short, long bytes.Buffer
	usage(&short)
	runUsage(&long)
	for i := range runFlags {
		f := &runFlags[i]
		if !strings.Contains(long.String(), "\n  --"+f.name) {
			t.Errorf("the help of run does not have --%s", f.name)
		}
		if got := strings.Contains(short.String(), "\n  --"+f.name); got != f.key {
			t.Errorf("the short help has --%s: %v, want %v", f.name, got, f.key)
		}
	}
	for _, c := range commands() {
		if !strings.Contains(short.String(), "\n  "+c.name+" ") {
			t.Errorf("the short help does not have %s", c.name)
		}
	}
	if n := strings.Count(short.String(), "\n"); n > 40 {
		t.Errorf("the short help has %d lines", n)
	}
	if !strings.Contains(short.String(), "gomutator help run") {
		t.Error("the short help does not say where all flags are")
	}
}

func TestWriteText(t *testing.T) {
	word := strings.Repeat("x", 30)
	var buf bytes.Buffer
	writeText(&buf, 60, word+" "+word+"\n- \t"+word+" y "+word)
	pad := strings.Repeat(" ", 60)
	want := word + "\n" + pad + word + "\n" + pad + "- " + word + " y\n" + pad + "  " + word + "\n"
	if buf.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", buf.String(), want)
	}
}

func TestVersionArgs(t *testing.T) {
	for _, args := range [][]string{{"version", "x"}, {"version", "--nope"}, {"version", ""}, {"version", "x", "--help"}, {"version", "help"}} {
		var stdout, stderr bytes.Buffer
		if code := run(args, &stdout, &stderr, noRun(t)); code != exitError || stdout.Len() != 0 || stderr.String() != "version takes no arguments\n" {
			t.Errorf("%q: exit code %d, stdout %q, stderr %q", args, code, stdout.String(), stderr.String())
		}
	}
}

func TestParseRunArgsHelp(t *testing.T) {
	// The arguments before --help are checked, and those after it are not.
	if _, err := parseRunArgs([]string{"--help", "--nope"}); !errors.Is(err, errHelp) {
		t.Errorf("--help --nope: %v", err)
	}
	if _, err := parseRunArgs([]string{"--nope", "--help"}); err == nil || errors.Is(err, errHelp) {
		t.Errorf("--nope --help: %v", err)
	}
}
