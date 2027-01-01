package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/build"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ethiner/gomutator/internal/instrument"
)

// loadError adds to err, the error of loading patterns in dir, what go says about them and what to do about it.
//
//   - If there are just no packages, go list may know why: it also looks at the tests, and its errors about them,
//     such as a missing module, do not show when the packages are loaded. depJob is the go list that is running
//     already. It is nil in a dry run, which needs none otherwise, so go list is run here then.
//   - In a workspace, ./... matches nothing in the directory of go.work unless that is a module itself
//     (workspaceHint).
func loadError(ctx context.Context, tc toolchain, dir string, patterns []string, depJob *job[depSums], err error) error {
	if errors.Is(err, instrument.ErrNoPackages) {
		var listErr error
		if depJob != nil {
			_, listErr = depJob.wait()
		} else {
			_, listErr = tc.listDeps(ctx, dir, patterns)
		}
		if listErr != nil {
			err = fmt.Errorf("%w\n%w", err, listErr)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if hint := workspaceHint(ctx, tc, dir, patterns); hint != "" {
		err = fmt.Errorf("%s\n%w", hint, err)
	}
	return err
}

// maxHintModules is the maximum number of modules that workspaceHint names.
const maxHintModules = 10

// workspaceHint returns a message that says which patterns to use, if dir is in a workspace (go.work) but not in a
// module, and one of patterns is a directory outside of all modules of the workspace. It returns an empty string
// otherwise, and if go cannot tell: it only adds to another error.
func workspaceHint(ctx context.Context, tc toolchain, dir string, patterns []string) string {
	env, err := tc.goEnv(ctx, dir, "GOWORK", "GOMOD")
	if err != nil {
		return ""
	}
	work, mod := env["GOWORK"], env["GOMOD"]
	if work == "" || work == "off" || mod != "" && mod != os.DevNull {
		return ""
	}
	out, err := tc.listModules(ctx, dir)
	if err != nil {
		return ""
	}
	var modules []string // relative to dir
	for dec := json.NewDecoder(bytes.NewReader(out)); dec.More(); {
		var m struct {
			Dir  string
			Main bool
		}
		if err := dec.Decode(&m); err != nil {
			return ""
		}
		if rel, err := filepath.Rel(dir, m.Dir); err == nil && m.Main && m.Dir != "" {
			modules = append(modules, rel)
		}
	}
	outside := func(pattern string) bool {
		base, _, _ := strings.Cut(filepath.ToSlash(pattern), "...")
		base = filepath.FromSlash(base)
		switch {
		case filepath.IsAbs(base):
			rel, err := filepath.Rel(dir, base)
			if err != nil {
				return true
			}
			base = rel
		case !build.IsLocalImport(filepath.ToSlash(pattern)):
			return false // an import path, which does not depend on dir
		}
		return !slices.ContainsFunc(modules, func(m string) bool {
			rel, err := filepath.Rel(m, filepath.Clean(base))
			return err == nil && filepath.IsLocal(rel)
		})
	}
	if len(modules) == 0 || !slices.ContainsFunc(patterns, outside) {
		return ""
	}
	where := "the directory is the root of a go.work workspace and is not in a module"
	if rel, err := filepath.Rel(filepath.Dir(work), dir); err != nil || rel != "." {
		where = fmt.Sprintf("the directory belongs to a go.work workspace (%s) and is not in a module", work)
	}
	var args []string
	for _, m := range modules[:min(len(modules), maxHintModules)] {
		m = filepath.ToSlash(m)
		if !strings.HasPrefix(m, "../") {
			m = "./" + m
		}
		args = append(args, m+"/...")
	}
	more := ""
	if n := len(modules) - len(args); n > 0 {
		more = fmt.Sprintf(" (and %d more)", n)
	}
	return fmt.Sprintf("%s; give the modules, for example: gomutator run %s%s", where, strings.Join(args, " "), more)
}
