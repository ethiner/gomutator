package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// The environment variables of Git that decide which repository a directory belongs to.
const (
	envGitDir       = "GIT_DIR"
	envGitCommonDir = "GIT_COMMON_DIR"
	envGitCeiling   = "GIT_CEILING_DIRECTORIES"
)

// gitCommonDir returns the directory that all worktrees of the repository of dir share, which is .git in the
// main one, as an absolute path. ok is false if dir is not in a repository, or if Git would not be able to use it.
//
// It finds the same as git rev-parse --git-common-dir, but without running git, which may not be installed, for
// example in a container. It leaves out what does not matter for a directory with Go code: bare repositories
// around it, who owns the repository, and file system boundaries. A relative GIT_COMMON_DIR is looked up in
// GIT_DIR first. Git only does so in the current directory.
func gitCommonDir(dir string) (common string, ok bool) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	// The parents of a link are not those of the directory that Git looks at.
	dir = resolveLinks(dir)
	gitDir := os.Getenv(envGitDir)
	if gitDir != "" {
		gitDir = pathFrom(dir, gitDir)
		if fi, err := os.Stat(gitDir); err == nil && fi.Mode().IsRegular() {
			if gitDir, ok = readGitFile(gitDir); !ok {
				return "", false
			}
		}
	}
	if value := os.Getenv(envGitCommonDir); value != "" {
		if common := pathFrom(gitDir, value); gitDir != "" && isGitDir(common) {
			return common, true
		}
		common := pathFrom(dir, value)
		return common, isGitDir(common)
	}
	if gitDir != "" {
		return commonDirOf(gitDir)
	}
	ceilings := gitCeilings()
	for {
		git := filepath.Join(dir, ".git")
		fi, err := os.Stat(git)
		switch {
		case err != nil:
		case fi.IsDir() && isGitDir(git):
			return git, true
		case fi.Mode().IsRegular():
			// Git gives up too if the file is of no use. A repository further up would be another one.
			gitDir, ok := readGitFile(git)
			if !ok {
				return "", false
			}
			return commonDirOf(gitDir)
		}
		parent := filepath.Dir(dir)
		if parent == dir || slices.ContainsFunc(ceilings, func(c string) bool { return samePath(c, parent) }) {
			return "", false
		}
		dir = parent
	}
}

// gitCeilings returns the directories in GIT_CEILING_DIRECTORIES, which the search from below must not enter. As
// in Git, relative ones do not count, and links are not resolved in those after an empty one.
func gitCeilings() []string {
	var out []string
	resolve := true
	for _, c := range filepath.SplitList(os.Getenv(envGitCeiling)) {
		switch {
		case c == "":
			resolve = false
		case !filepath.IsAbs(c):
		case resolve:
			out = append(out, resolveLinks(c))
		default:
			out = append(out, filepath.Clean(c))
		}
	}
	return out
}

// readGitFile returns the directory that the file at path points to. Linked worktrees and submodules have such a
// file in the place of .git, with the line "gitdir: <path>".
func readGitFile(path string) (gitDir string, ok bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	line, _, _ := strings.Cut(string(b), "\n")
	target, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:")
	if target = strings.TrimSpace(target); !ok || target == "" {
		return "", false
	}
	return pathFrom(filepath.Dir(path), target), true
}

// commonDirOf returns the common directory for gitDir, the directory that belongs to one worktree. The one of a
// linked worktree has a file with the path. For the main worktree and for submodules, both are the same.
func commonDirOf(gitDir string) (common string, ok bool) {
	common = gitDir
	b, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err == nil {
		common = pathFrom(gitDir, strings.TrimSpace(string(b)))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	return common, isGitDir(common)
}

// isGitDir reports whether dir looks like the common directory of a repository, and not like something else with
// the same name.
func isGitDir(dir string) bool {
	head, err := os.Lstat(filepath.Join(dir, "HEAD")) // it can be a link to a branch that does not exist yet
	if err != nil || head.IsDir() {
		return false
	}
	objects, err := os.Stat(filepath.Join(dir, "objects"))
	return err == nil && objects.IsDir()
}

// pathFrom returns path, relative to dir unless it is absolute.
func pathFrom(dir, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(dir, path)
}

// resolveLinks returns path without symbolic links, or just cleaned if that is not possible.
func resolveLinks(path string) string {
	if p, err := filepath.EvalSymlinks(path); err == nil {
		return p
	}
	return filepath.Clean(path)
}

func samePath(a, b string) bool {
	return a == b || runtime.GOOS == "windows" && strings.EqualFold(a, b)
}
