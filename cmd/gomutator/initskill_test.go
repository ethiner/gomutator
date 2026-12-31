package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ethiner/gomutator/skills"
)

// initSkill runs init-skill, checks the exit code, and returns the output.
func initSkill(t *testing.T, wantCode int, args ...string) (stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := run(append([]string{"init-skill"}, args...), &out, &errOut, noRun(t)); code != wantCode {
		t.Fatalf("init-skill %q: exit code = %d, want %d\nstdout:\n%s\nstderr:\n%s", args, code, wantCode, out.String(), errOut.String())
	}
	return out.String(), errOut.String()
}

func embeddedSkill(t *testing.T, name string) string {
	t.Helper()
	b, err := skills.FS.ReadFile(name + "/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func checkFile(t *testing.T, path, want string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != want {
		t.Errorf("%s has other contents than expected:\n%s", path, b)
	}
}

// TestInitSkillInstall checks a fresh install and a second run, with the default directory and with
// --dir.
func TestInitSkillInstall(t *testing.T) {
	for _, tt := range []struct {
		args []string
		dir  string
	}{
		{nil, filepath.Join(".claude", "skills")},
		{[]string{"--dir", "my/skills"}, filepath.Join("my", "skills")},
		{[]string{"-dir=other"}, "other"},
	} {
		t.Chdir(t.TempDir())
		loop, tool := filepath.Join(tt.dir, "mutation-test-loop", "SKILL.md"), filepath.Join(tt.dir, "gomutator", "SKILL.md")
		stdout, stderr := initSkill(t, exitOK, tt.args...)
		if want := "wrote: " + tool + "\nwrote: " + loop + "\n"; stdout != want || stderr != "" {
			t.Errorf("%q: stdout = %q, stderr = %q; want %q", tt.args, stdout, stderr, want)
		}
		checkFile(t, tool, embeddedSkill(t, "gomutator"))
		checkFile(t, loop, embeddedSkill(t, "mutation-test-loop"))
		if entries, err := os.ReadDir("."); err != nil || len(entries) != 1 {
			t.Errorf("%q: entries = %v, %v; want only the directory of the skills", tt.args, entries, err)
		}

		// --force does not rewrite a file that is up to date either.
		for _, args := range [][]string{tt.args, append([]string{"--force"}, tt.args...)} {
			stdout, stderr = initSkill(t, exitOK, args...)
			if want := "up to date: " + tool + "\nup to date: " + loop + "\n"; stdout != want || stderr != "" {
				t.Errorf("second run with %q: stdout = %q, stderr = %q; want %q", args, stdout, stderr, want)
			}
		}
	}
}

// TestInitSkillModified checks that nothing is written if an installed skill was modified, and that
// --force overwrites it. The other skill is missing, so writing it despite the refusal would show.
func TestInitSkillModified(t *testing.T) {
	dir := t.TempDir()
	tool, loop := filepath.Join(dir, "gomutator", "SKILL.md"), filepath.Join(dir, "mutation-test-loop", "SKILL.md")
	initSkill(t, exitOK, "--dir", dir)
	const modified = "my own version\n"
	if err := os.WriteFile(loop, []byte(modified), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(tool); err != nil {
		t.Fatal(err)
	}
	stdout, stderr := initSkill(t, exitError, "--dir", dir)
	if stdout != "" || !strings.Contains(stderr, "  "+loop+"\n") || strings.Contains(stderr, tool) || !strings.Contains(stderr, "--force") {
		t.Errorf("stdout = %q, stderr = %q; want only %s and --force to be named", stdout, stderr, loop)
	}
	checkFile(t, loop, modified)
	if _, err := os.Stat(tool); !os.IsNotExist(err) {
		t.Errorf("%s was written despite the refusal (%v)", tool, err)
	}

	stdout, stderr = initSkill(t, exitOK, "--force", "--dir", dir)
	if want := "wrote: " + tool + "\nupdated: " + loop + "\n"; stdout != want || stderr != "" {
		t.Errorf("--force: stdout = %q, stderr = %q; want %q", stdout, stderr, want)
	}
	checkFile(t, tool, embeddedSkill(t, "gomutator"))
	checkFile(t, loop, embeddedSkill(t, "mutation-test-loop"))
}

// TestInitSkillCRLF checks that a file that differs only in its line endings, as Git may check it out
// on Windows, counts as up to date.
func TestInitSkillCRLF(t *testing.T) {
	dir := t.TempDir()
	initSkill(t, exitOK, "--dir", dir)
	path := filepath.Join(dir, "gomutator", "SKILL.md")
	crlf := strings.ReplaceAll(embeddedSkill(t, "gomutator"), "\n", "\r\n")
	if err := os.WriteFile(path, []byte(crlf), 0o644); err != nil {
		t.Fatal(err)
	}
	if stdout, _ := initSkill(t, exitOK, "--dir", dir); !strings.Contains(stdout, "up to date: "+path+"\n") {
		t.Errorf("stdout = %q", stdout)
	}
	checkFile(t, path, crlf)
}

func TestInitSkillErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"--dir"}, "--dir requires a value"},
		{[]string{"--dir="}, "invalid value for --dir"},
		{[]string{"--dir", "--force"}, "invalid value for --dir"},
		{[]string{"--force=1"}, "--force takes no value"},
		{[]string{"--nope"}, "unknown flag: --nope"},
		{[]string{"skills"}, "choose the directory with --dir"},
	} {
		if stdout, stderr := initSkill(t, exitError, tt.args...); stdout != "" || !strings.Contains(stderr, tt.want) {
			t.Errorf("%q: stdout = %q, stderr = %q; want %q", tt.args, stdout, stderr, tt.want)
		}
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Errorf("entries = %v, %v; want nothing to be written", entries, err)
	}
	// A directory in place of the file is neither overwritten nor taken for a missing file.
	if err := os.MkdirAll(filepath.Join("d", "gomutator", "SKILL.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, stderr := initSkill(t, exitError, "--force", "--dir", "d"); !strings.Contains(stderr, "could not read the installed skill") {
		t.Errorf("stderr = %q", stderr)
	}
}

// TestSkillsMatchCLI checks that the flags that the skills name exist and that their example commands
// can be parsed, so that they do not go stale when the CLI changes.
func TestSkillsMatchCLI(t *testing.T) {
	var help bytes.Buffer
	runUsage(&help)
	initSkillUsage(&help)
	flags := regexp.MustCompile(`--[a-z]+(-[a-z]+)*`)
	known := map[string]bool{}
	for _, f := range flags.FindAllString(help.String(), -1) {
		known[f] = true
	}
	for _, name := range skills.Names {
		text := embeddedSkill(t, name)
		for _, f := range flags.FindAllString(text, -1) {
			if !known[f] {
				t.Errorf("%s: %s is not in the help", name, f)
			}
		}
		// The commands in the code blocks are valid, apart from the placeholders.
		for _, line := range regexp.MustCompile(`(?m)^gomutator run (.*)$`).FindAllStringSubmatch(text, -1) {
			command, _, _ := strings.Cut(line[1], "#")
			if _, err := parseRunArgs(strings.Fields(command)); err != nil {
				t.Errorf("%s: %q: %v", name, line[0], err)
			}
		}
	}
}
