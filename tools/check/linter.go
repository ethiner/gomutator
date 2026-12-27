package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/version"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// versionFile holds the version of golangci-lint. The action that installs it in GitHub Actions
// reads the same file.
const versionFile = ".golangci-lint-version"

const linterModule = "github.com/golangci/golangci-lint/v2/cmd/golangci-lint"

// findLinter returns the path of golangci-lint in the version of versionFile: the one in PATH if it
// is suitable, and otherwise one in the user cache directory, which it installs first if needed.
// goVersion is the version of the go command in use.
func findLinter(goVersion string, stderr io.Writer) (string, error) {
	data, err := os.ReadFile(versionFile)
	if err != nil {
		return "", fmt.Errorf("could not read the version of golangci-lint (run check in the root of the repository): %w", err)
	}
	want := strings.TrimPrefix(strings.TrimSpace(string(data)), "v")
	if path, err := exec.LookPath("golangci-lint"); err == nil && usable(path, want, goVersion) {
		return path, nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	// A golangci-lint may not be able to analyze the standard library of a Go that is newer than
	// the one that built it, so each Go release has its own binary.
	release := version.Lang(goVersion)
	if release == "" {
		release = goVersion
	}
	dir := filepath.Join(cache, "gomutator-tools", "golangci-lint", want, release)
	exe := "golangci-lint"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	path := filepath.Join(dir, exe)
	if usable(path, want, goVersion) {
		return path, nil
	}

	fmt.Fprintf(stderr, "check: installing golangci-lint v%s into %s (only needed once)\n", want, dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	// Build into a directory of its own and then rename, so that an interrupted or concurrent
	// installation does not leave a partial binary at path.
	tmp, err := os.MkdirTemp(dir, "install-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	cmd := exec.Command("go", "install", linterModule+"@v"+want)
	cmd.Env = append(os.Environ(), "GOBIN="+tmp)
	cmd.Stdout, cmd.Stderr = stderr, stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("could not install golangci-lint: %w", err)
	}
	// The rename fails on Windows if another run has installed the binary and is running it.
	if err := os.Rename(filepath.Join(tmp, exe), path); err != nil && !usable(path, want, goVersion) {
		return "", err
	}
	if !usable(path, want, goVersion) {
		return "", errors.New("the installed golangci-lint does not work: " + path)
	}
	return path, nil
}

// usable reports whether the golangci-lint at path can be run and is suitable.
func usable(path, want, goVersion string) bool {
	out, err := exec.Command(path, "version", "--json").Output()
	return err == nil && suitable(out, want, goVersion)
}

// suitable reports whether out, the output of "golangci-lint version --json", is that of the version
// want, built with a Go that is not older than the release of goVersion.
func suitable(out []byte, want, goVersion string) bool {
	var v struct {
		Version   string `json:"version"`
		GoVersion string `json:"goVersion"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return false
	}
	return strings.TrimPrefix(v.Version, "v") == want &&
		version.Compare(version.Lang(v.GoVersion), version.Lang(goVersion)) >= 0
}
