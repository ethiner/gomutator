package diff

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

// Range is a range of lines [Start, End] on the new side (the working tree). Lines are counted from
// 1.
type Range struct{ Start, End int }

// Hunk is a change of consecutive lines: Old in the base was replaced by New in the working tree. If
// lines were only added, Old is empty (Range.Empty), and if they were only deleted, New is.
type Hunk struct{ Old, New Range }

// Empty reports whether r contains no line. It then lies between the lines End and Start.
func (r Range) Empty() bool { return r.End < r.Start }

// File is a file that differs between the base and the working tree.
type File struct {
	// Rel is the path relative to the directory that the file was asked for (Changes.Under), with
	// slashes.
	Rel string
	// Added means that the base does not have the file, or that git does not track it. Deleted means
	// that the working tree does not have it.
	Added, Deleted bool
	// Hunks holds the changed lines. There are none for an untracked file, and none if git does not
	// compare the contents line by line (as for a binary file) or only the mode has changed.
	Hunks []Hunk

	name string // like Rel, but relative to the directory passed to Changed
}

// Changes holds the changed ranges of each file.
type Changes struct {
	Base  string             // commit used as the base (the common ancestor of ref and HEAD)
	files map[string][]Range // keys are normalized absolute paths
	whole map[string]bool    // untracked files (every line counts as changed)
	dir   string             // directory passed to Changed
	under map[string][]File  // Under; keys are normalized absolute paths of directories
}

// Under returns the files that changed in the directory dir (an absolute path) and in the directories below
// it, including deleted ones. If dir is not in the directory passed to Changed, there are none.
func (c *Changes) Under(dir string) []File { return c.under[normPath(dir)] }

// add adds the file f to under for each directory that it is in.
func (c *Changes) add(f File) {
	for dir := path.Dir(f.name); ; dir = path.Dir(dir) {
		f.Rel = f.name
		if dir != "." {
			f.Rel = f.name[len(dir)+1:]
		}
		key := normPath(filepath.Join(c.dir, filepath.FromSlash(dir)))
		c.under[key] = append(c.under[key], f)
		if dir == "." {
			return
		}
	}
}

// BaseContent returns the contents of the file f, which must not be Added, in the base.
func (c *Changes) BaseContent(ctx context.Context, f File) ([]byte, error) {
	// A path that starts with ./ is relative to the directory in which git runs.
	out, err := git(ctx, c.dir, "cat-file", "blob", c.Base+":./"+f.name)
	return []byte(out), err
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
	if silent(err) {
		return nil, fmt.Errorf("--since: %q is not a commit in this repository (in CI, the clone may be shallow: fetch the ref, or use fetch-depth: 0)", ref)
	}
	if err != nil {
		return nil, fmt.Errorf("could not resolve --since %q to a commit: %w", ref, err)
	}
	commit = strings.TrimSpace(commit)
	base, err := git(ctx, dir, "merge-base", commit, "HEAD")
	if silent(err) {
		return nil, fmt.Errorf("no common ancestor of %q and HEAD (in CI, the clone may be shallow: use fetch-depth: 0)", ref)
	}
	if err != nil {
		return nil, fmt.Errorf("no common ancestor of %q and HEAD: %w", ref, err)
	}
	base = strings.TrimSpace(base)
	out, err := git(ctx, dir, "diff", "-U0", "--no-color", "--no-ext-diff", "--no-renames",
		"--src-prefix=a/", "--dst-prefix=b/", "--relative", base, "--")
	if err != nil {
		return nil, err
	}
	untracked, err := git(ctx, dir, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	c := &Changes{Base: base, files: map[string][]Range{}, whole: map[string]bool{}, dir: dir, under: map[string][]File{}}
	files, err := parseFiles(out)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		c.add(f)
		if rs := f.newRanges(); len(rs) > 0 {
			c.files[normPath(filepath.Join(dir, filepath.FromSlash(f.name)))] = rs
		}
	}
	for _, name := range strings.Split(untracked, "\x00") {
		if name != "" {
			c.add(File{name: strings.TrimSuffix(name, "/"), Added: true}) // a nested repository ends with a slash
			c.whole[normPath(filepath.Join(dir, filepath.FromSlash(name)))] = true
		}
	}
	return c, nil
}

// gitError is returned by git if git ran and failed.
type gitError struct {
	args   []string
	code   int    // exit code
	stderr string // without spaces around it
}

func (e *gitError) Error() string {
	if e.stderr == "" {
		return fmt.Sprintf("git %s failed (exit %d)", strings.Join(e.args, " "), e.code)
	}
	return fmt.Sprintf("git %s failed: %s", strings.Join(e.args, " "), e.stderr)
}

// silent reports whether err is from git and has the exit code 1 without a message. That is how rev-parse --quiet
// says that there is no such commit, and merge-base that there is no common ancestor.
func silent(err error) bool {
	var failed *gitError
	return errors.As(err, &failed) && failed.code == 1 && failed.stderr == ""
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
			return "", &gitError{args: args, code: exitErr.ExitCode(), stderr: strings.TrimSpace(stderr.String())}
		}
		return "", fmt.Errorf("could not run git: %w", err)
	}
	return string(out), nil
}

var hunkRE = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// ParseDiff extracts the changed ranges on the new side for each file from the output of git diff -U0.
//
// A deletion-only hunk (+c,0) has no lines on the new side, so it is treated as touching the lines
// before and after it (c and c+1). Selecting too little would leave changed code untested. Deleted
// files are not included.
func ParseDiff(out string) (map[string][]Range, error) {
	files, err := parseFiles(out)
	if err != nil {
		return nil, err
	}
	ranges := map[string][]Range{}
	for _, f := range files {
		if rs := f.newRanges(); len(rs) > 0 {
			ranges[f.name] = rs
		}
	}
	return ranges, nil
}

// newRanges returns the changed ranges of f on the new side, as described for ParseDiff.
func (f File) newRanges() []Range {
	if f.Deleted {
		return nil
	}
	var rs []Range
	for _, h := range f.Hunks {
		r := h.New
		if r.Empty() {
			r = Range{max(r.End, 1), r.Start}
		}
		rs = append(rs, r)
	}
	return rs
}

// parseFiles extracts all files from the output of git diff -U0 --no-renames, also those without hunks.
//
// Lines of the contents start with a space, +, -, or \, so they cannot be mistaken for any of the lines
// that are looked at here.
func parseFiles(out string) ([]File, error) {
	var files []File
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if names, ok := strings.CutPrefix(line, "diff --git "); ok {
			name, err := headerName(names)
			if err != nil {
				return nil, fmt.Errorf("malformed path in the diff: %s", line)
			}
			files = append(files, File{name: name})
			continue
		}
		if len(files) == 0 {
			continue
		}
		f := &files[len(files)-1]
		switch {
		case strings.HasPrefix(line, "new file mode "):
			f.Added = true
		case strings.HasPrefix(line, "deleted file mode "):
			f.Deleted = true
		case strings.HasPrefix(line, "@@ "):
			m := hunkRE.FindStringSubmatch(line)
			if m == nil {
				return nil, fmt.Errorf("malformed hunk header in the diff: %s", line)
			}
			f.Hunks = append(f.Hunks, Hunk{Old: hunkRange(m[1], m[2]), New: hunkRange(m[3], m[4])})
		}
	}
	return files, sc.Err()
}

// headerName returns the path from names, the part of a header after "diff --git ". It holds the path
// twice, as a/path and b/path, because renames are not detected. So the space in the middle separates
// them, even if the path contains spaces.
func headerName(names string) (string, error) {
	mid := len(names) / 2
	if len(names)%2 == 0 || names[mid] != ' ' {
		return "", strconv.ErrSyntax
	}
	name := names[:mid]
	if strings.HasPrefix(name, `"`) {
		u, err := strconv.Unquote(name)
		if err != nil {
			return "", err
		}
		name = u
	}
	return strings.TrimPrefix(name, "a/"), nil
}

// hunkRange returns the range of one side of a hunk header. An omitted count means 1 line. If it is 0,
// start is the line before the change.
func hunkRange(start, count string) Range {
	s, _ := strconv.Atoi(start)
	switch count {
	case "":
		return Range{s, s}
	case "0":
		return Range{s + 1, s}
	}
	n, _ := strconv.Atoi(count)
	return Range{s, s + n - 1}
}

func normPath(p string) string {
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}
