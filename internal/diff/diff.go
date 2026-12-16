package diff

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

// Range is a range of lines [Start, End] on the new side (the working tree). Lines are counted from
// 1.
type Range struct{ Start, End int }

// Changes holds the changed ranges of each file.
type Changes struct {
	Base  string             // commit used as the base (the common ancestor of ref and HEAD)
	files map[string][]Range // keys are normalized absolute paths
	whole map[string]bool    // untracked files (every line counts as changed)
}

// Intersects reports whether lines start to end of the file (an absolute path) overlap a changed
// range.
func (c *Changes) Intersects(file string, start, end int) bool {
	key := normPath(file)
	if c.whole[key] {
		return true
	}
	for _, r := range c.files[key] {
		if start <= r.End && r.Start <= end {
			return true
		}
	}
	return false
}

// Changed returns the ranges under dir that changed between the common ancestor of ref and HEAD and
// the working tree. Because it compares with the working tree, uncommitted changes are included.
// Every line of a file that git does not track (untracked and not ignored) counts as changed.
//
// Colors, external diffs, rename detection, and path quoting are turned off so that the result does
// not depend on the user's git configuration.
func Changed(ctx context.Context, dir, ref string) (*Changes, error) {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return nil, fmt.Errorf("invalid --since value: %q", ref)
	}
	if _, err := git(ctx, dir, "rev-parse", "--is-inside-work-tree"); err != nil {
		return nil, fmt.Errorf("%s is not inside a git repository: %w", dir, err)
	}
	commit, err := git(ctx, dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return nil, fmt.Errorf("could not resolve --since %q to a commit: %w", ref, err)
	}
	commit = strings.TrimSpace(commit)
	base, err := git(ctx, dir, "merge-base", commit, "HEAD")
	if err != nil {
		return nil, fmt.Errorf("no common ancestor of %q and HEAD: %w", ref, err)
	}
	base = strings.TrimSpace(base)
	out, err := git(ctx, dir, "diff", "-U0", "--no-color", "--no-ext-diff", "--no-renames",
		"--src-prefix=a/", "--dst-prefix=b/", "--relative", base, "--")
	if err != nil {
		return nil, err
	}
	untracked, err := git(ctx, dir, "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	c := &Changes{Base: base, files: map[string][]Range{}, whole: map[string]bool{}}
	rel, err := ParseDiff(out)
	if err != nil {
		return nil, err
	}
	for name, rs := range rel {
		key := normPath(filepath.Join(dir, filepath.FromSlash(name)))
		c.files[key] = append(c.files[key], rs...)
	}
	for _, name := range strings.Split(untracked, "\n") {
		if name = strings.TrimSpace(name); name != "" {
			c.whole[normPath(filepath.Join(dir, filepath.FromSlash(name)))] = true
		}
	}
	return c, nil
}

// git runs git in dir and returns its stdout. stderr (warnings about line endings and so on) is not
// read.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.quotepath=off"}, args...)...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", fmt.Errorf("git %s failed: %s", strings.Join(args, " "), strings.TrimSpace(stderr.String()))
		}
		return "", fmt.Errorf("could not run git: %w", err)
	}
	return string(out), nil
}

var hunkRE = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

// ParseDiff extracts the changed ranges on the new side for each file (the path after "+++ b/")
// from the output of git diff -U0.
//
// A deletion-only hunk (+c,0) has no lines on the new side, so it is treated as touching the lines
// before and after it (c and c+1). Selecting too little would leave changed code untested. Deleted
// files are not included.
func ParseDiff(out string) (map[string][]Range, error) {
	files := map[string][]Range{}
	cur := ""
	// inHeader is true inside the header of a file (from diff --git to the first @@). An added line
	// whose content starts with "++ " becomes a line starting with "+++ ", so paths are only read
	// inside the header.
	inHeader := false
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		switch {
		case strings.HasPrefix(line, "diff --git "):
			cur, inHeader = "", true
		case inHeader && strings.HasPrefix(line, "+++ "):
			name := strings.TrimPrefix(line, "+++ ")
			if strings.HasPrefix(name, `"`) {
				u, err := strconv.Unquote(name)
				if err != nil {
					return nil, fmt.Errorf("malformed path in the diff: %s", line)
				}
				name = u
			}
			if name == "/dev/null" {
				cur = ""
				continue
			}
			cur = strings.TrimPrefix(name, "b/")
		case strings.HasPrefix(line, "@@ ") && cur != "":
			inHeader = false
			m := hunkRE.FindStringSubmatch(line)
			if m == nil {
				return nil, fmt.Errorf("malformed hunk header in the diff: %s", line)
			}
			start, _ := strconv.Atoi(m[1])
			count := 1
			if m[2] != "" {
				count, _ = strconv.Atoi(m[2])
			}
			r := Range{start, start + count - 1}
			if count == 0 {
				r = Range{max(start, 1), start + 1}
			}
			files[cur] = append(files[cur], r)
		}
	}
	return files, sc.Err()
}

func normPath(p string) string {
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}
