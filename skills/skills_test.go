package skills

import (
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestFrontmatter checks the skills against the Agent Skills specification
// (https://agentskills.io/specification): the frontmatter has a name, which is that of the directory,
// and a description. The values are plain YAML strings, so they are read without a YAML parser.
func TestFrontmatter(t *testing.T) {
	files, err := fs.Glob(FS, "*/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, file := range files {
		dirs = append(dirs, path.Dir(file))
	}
	if want := slices.Sorted(slices.Values(Names)); !slices.Equal(dirs, want) {
		t.Errorf("embedded skills = %q, but Names = %q", dirs, want)
	}
	for _, name := range Names {
		b, err := FS.ReadFile(name + "/SKILL.md")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "\r") {
			t.Errorf("%s: want LF line endings", name)
		}
		rest, ok := strings.CutPrefix(string(b), "---\n")
		head, body, found := strings.Cut(rest, "\n---\n")
		if !ok || !found || strings.TrimSpace(body) == "" {
			t.Fatalf("%s: no frontmatter or no body", name)
		}
		fields := map[string]string{}
		for _, line := range strings.Split(head, "\n") {
			key, value, ok := strings.Cut(line, ": ")
			// ": " and " #" would end a plain string or make it invalid.
			if !ok || strings.Contains(value, ": ") || strings.Contains(value, " #") || strings.ContainsAny(value[:1], "\"'[{&*!|>%@`") {
				t.Errorf("%s: not a plain YAML string: %q", name, line)
			}
			fields[key] = value
		}
		if fields["name"] != name || len(name) > 64 || !regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`).MatchString(name) {
			t.Errorf("%s: invalid name: %q", name, fields["name"])
		}
		if n := len(fields["description"]); n == 0 || n > 1024 {
			t.Errorf("%s: the description has %d bytes, want 1 to 1024", name, n)
		}
	}
}
