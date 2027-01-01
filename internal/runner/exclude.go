package runner

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

// fileExcluder selects the files that match the patterns of --exclude-files (Config.ExcludeFiles).
//
//   - A pattern without / is compared with the file name (*_gen.go, mock_*.go). Starting it with ./
//     makes it a pattern with / (./main.go is only the main.go of the base directory).
//   - A pattern with / is compared with the path relative to the base directory (Config.Dir, unless
//     the pattern is from ExcludeBelow; separated by /). ** matches zero or more directories. A
//     pattern that ends with / means all files under that directory (dir/ is the same as dir/**).
//   - Each element is compared with path.Match. Patterns are case-sensitive. On Windows, \ is
//     accepted as a separator too.
type fileExcluder struct {
	dir      string // Config.Dir
	patterns []filePattern
}

type filePattern struct {
	dir      string   // base directory
	text     string   // as written by the user (used in notices)
	segments []string // split at /; a single element if base is set
	base     bool     // compare with the file name
	used     bool
}

// baseSeparator is between the base directory and the pattern in the result of ExcludeBelow. Neither paths nor
// command-line arguments can contain it, so no pattern of a user is mistaken for one with a base directory.
const baseSeparator = "\x00"

// ExcludeBelow returns pattern for Config.ExcludeFiles in a form in which dir, an absolute path, is its base directory
// instead of Config.Dir. This is for patterns from a file in another directory, whose meaning must not depend on
// where gomutator runs.
func ExcludeBelow(dir, pattern string) string { return dir + baseSeparator + pattern }

// CheckExclude returns the error that Run would return for pattern in Config.ExcludeFiles, or nil if it is valid.
func CheckExclude(pattern string) error {
	_, err := newFileExcluder("", []string{pattern})
	return err
}

// newFileExcluder returns a fileExcluder for patterns, or nil if there are no patterns.
func newFileExcluder(dir string, patterns []string) (*fileExcluder, error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	ex := &fileExcluder{dir: dir}
	for _, text := range patterns {
		base := dir
		if b, t, ok := strings.Cut(text, baseSeparator); ok && filepath.IsAbs(b) {
			base, text = b, t
		}
		p := filepath.ToSlash(text)
		if p == "" || strings.Contains(p, baseSeparator) || path.IsAbs(p) || filepath.IsAbs(text) || filepath.VolumeName(text) != "" {
			return nil, fmt.Errorf("invalid --exclude-files pattern: %q (use a file name or a path relative to %s)", text, ex.baseName(base))
		}
		// Decide whether to compare with the file name before removing ./ (./main.go is only the
		// main.go of the current directory).
		onlyName := !strings.Contains(p, "/")
		if strings.HasSuffix(p, "/") {
			p += "**"
		}
		p = strings.TrimPrefix(p, "./")
		fp := filePattern{dir: base, text: text, segments: strings.Split(p, "/"), base: onlyName}
		for _, s := range fp.segments {
			if _, err := path.Match(s, ""); err != nil || s == "" || s == "." || s == ".." {
				return nil, fmt.Errorf("invalid --exclude-files pattern: %q (use a file name or a path relative to %s; .. and empty elements are not allowed)", text, ex.baseName(base))
			}
		}
		ex.patterns = append(ex.patterns, fp)
	}
	return ex, nil
}

// baseName returns dir, the base directory of a pattern, for messages.
func (ex *fileExcluder) baseName(dir string) string {
	if dir == ex.dir {
		return "the current directory"
	}
	return dir
}

// match reports whether file (an absolute path) matches any of the patterns. It remembers the
// patterns that matched (for unused). It compares with every pattern, so if several patterns match
// one file, all of them count as used.
func (ex *fileExcluder) match(file string) bool {
	var rel []string // elements of the path of file relative to relTo; nil if it is not below it
	relTo := ""
	base := filepath.Base(file)
	matched := false
	for i := range ex.patterns {
		p := &ex.patterns[i]
		if p.dir != relTo {
			rel, relTo = nil, p.dir
			if r, err := filepath.Rel(p.dir, file); err == nil && filepath.IsLocal(r) {
				rel = strings.Split(filepath.ToSlash(r), "/")
			}
		}
		var ok bool
		if p.base {
			ok, _ = path.Match(p.segments[0], base)
		} else {
			ok = rel != nil && matchSegments(p.segments, rel)
		}
		if ok {
			p.used, matched = true, true
		}
	}
	return matched
}

// matchSegments reports whether the pattern p matches the whole path s, both split at /. ** matches
// zero or more elements.
func matchSegments(p, s []string) bool {
	if len(p) == 0 {
		return len(s) == 0
	}
	if p[0] == "**" {
		for i := 0; i <= len(s); i++ {
			if matchSegments(p[1:], s[i:]) {
				return true
			}
		}
		return false
	}
	if len(s) == 0 {
		return false
	}
	ok, _ := path.Match(p[0], s[0])
	return ok && matchSegments(p[1:], s[1:])
}

// unused returns notices for the patterns that matched no file (to help the user spot typos).
func (ex *fileExcluder) unused() []string {
	if ex == nil {
		return nil
	}
	var out []string
	for _, p := range ex.patterns {
		if !p.used {
			out = append(out, fmt.Sprintf("--exclude-files pattern %s matches no file (patterns that contain / are compared with paths relative to %s, others with file names; test files and files outside the target packages never match)", p.text, ex.baseName(p.dir)))
		}
	}
	return out
}
