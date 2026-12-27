package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/ethiner/gomutator/skills"
)

// defaultSkillDir is the default of init-skill --dir.
const defaultSkillDir = ".claude/skills"

// initSkillOptions holds the arguments of the init-skill subcommand.
type initSkillOptions struct {
	dir   string
	force bool
}

// parseInitSkillArgs parses the arguments of init-skill in the same way as parseRunArgs.
func parseInitSkillArgs(args []string) (initSkillOptions, error) {
	o := initSkillOptions{dir: defaultSkillDir}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			return o, fmt.Errorf("init-skill takes no arguments other than flags: %s (choose the directory with --dir)", a)
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		switch name {
		case "dir":
			if !hasValue {
				if i+1 >= len(args) {
					return o, fmt.Errorf("--dir requires a value (for example: --dir %s)", defaultSkillDir)
				}
				i++
				value = args[i]
			}
			if value == "" || strings.HasPrefix(value, "-") {
				return o, fmt.Errorf("invalid value for --dir: %q", value)
			}
			o.dir = value
		case "force":
			if hasValue {
				return o, fmt.Errorf("--force takes no value: %s", a)
			}
			o.force = true
		default:
			return o, fmt.Errorf("unknown flag: %s", a)
		}
	}
	return o, nil
}

// initSkillCmd is the init-skill subcommand. It installs the embedded skills as
// <dir>/<name>/SKILL.md.
//
// All files are compared before any is written, so that a refusal changes nothing and the installed
// skills never come from two versions.
func initSkillCmd(args []string, stdout, stderr io.Writer) int {
	opts, err := parseInitSkillArgs(args)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "gomutator: %v\n", err)
		return exitError
	}
	type file struct {
		path   string
		data   []byte
		exists bool
		same   bool
	}
	var files []file
	var differing []string
	for _, name := range skills.Names {
		data, err := skills.FS.ReadFile(name + "/SKILL.md")
		if err != nil {
			return fail(err)
		}
		f := file{path: filepath.Join(opts.dir, name, "SKILL.md"), data: data}
		switch old, err := os.ReadFile(f.path); {
		case err == nil:
			f.exists = true
			// Git may have checked the file out with CRLF line endings on Windows. That is not a change
			// by the user.
			f.same = bytes.Equal(bytes.ReplaceAll(old, []byte("\r\n"), []byte("\n")), data)
		case !errors.Is(err, fs.ErrNotExist):
			return fail(fmt.Errorf("could not read the installed skill: %w", err))
		}
		if f.exists && !f.same {
			differing = append(differing, f.path)
		}
		files = append(files, f)
	}
	if len(differing) > 0 && !opts.force {
		fmt.Fprintln(stderr, "gomutator: these files differ from the skills of this version of gomutator, so nothing was written:")
		for _, path := range differing {
			fmt.Fprintf(stderr, "  %s\n", path)
		}
		fmt.Fprintln(stderr, "Use --force to overwrite them (changes made to them are lost)")
		return exitError
	}
	for _, f := range files {
		if f.same {
			fmt.Fprintf(stdout, "up to date: %s\n", f.path)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
			return fail(fmt.Errorf("could not install the skill: %w", err))
		}
		if err := os.WriteFile(f.path, f.data, 0o644); err != nil {
			return fail(fmt.Errorf("could not install the skill: %w", err))
		}
		verb := "wrote"
		if f.exists {
			verb = "updated"
		}
		fmt.Fprintf(stdout, "%s: %s\n", verb, f.path)
	}
	return exitOK
}
