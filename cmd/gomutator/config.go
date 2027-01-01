package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/ethiner/gomutator/internal/runner"
)

// configNames are the names of the configuration file. A directory must not have both.
var configNames = []string{".gomutator.yaml", ".gomutator.yml"}

// Keys of the configuration file that are not flags.
const (
	keyVersion  = "version"
	keyPackages = "packages"
)

// configVersion is the only accepted value of keyVersion.
const configVersion = "1"

// configFlags are the flags that choose the configuration file.
type configFlags struct {
	path string // --config as written; empty if omitted
	off  bool   // --no-config
}

// configPathFlag returns the flag --config, whose value is stored in the field that field returns.
func configPathFlag[T any](field func(o *T) *configFlags) flagDef[T] {
	return flagDef[T]{
		name: "config", example: ".gomutator-ci.yaml", perRun: true,
		set: func(o *T, value string) error {
			field(o).path = value
			return nil
		},
		section: "Configuration file", arg: "<path>",
		summary: "read this configuration file instead of looking for one",
		details: `The path is relative to the current directory, and the file can have any name. It is an error if it cannot be read`,
	}
}

// noConfigFlag returns the flag --no-config.
func noConfigFlag[T any](field func(o *T) *configFlags) flagDef[T] {
	return flagDef[T]{
		name: "no-config", kind: boolFlag, perRun: true, oneWay: true,
		set:     setBool(func(o *T) *bool { return &field(o).off }),
		summary: "do not look for a configuration file",
		details: `Error with --config`,
	}
}

// writeConfigHelp writes the section of the help of run about the configuration file.
func writeConfigHelp(w io.Writer) {
	var perRun []string
	for i := range runFlags {
		if runFlags[i].perRun {
			perRun = append(perRun, runFlags[i].name)
		}
	}
	fmt.Fprint(w, "\n")
	writeText(w, 0, `The configuration file `+configNames[0]+` (or `+configNames[1]+`) has defaults for the flags. Its keys are the names of the flags without the dashes, and packages, a list of package patterns for when none are given as arguments:
`)
	fmt.Fprint(w, `  packages: [./cmd/..., ./internal/...]
  exclude-files: ["*_gen.go", internal/legacy/]
  skip-calls: [default, fmt.Print*]
  timeout: 30s
  min-score: 80

`)
	writeText(w, 0, `The closest one is used, from the current directory up to that of go.work, or up to the root of the module if there is no workspace. Only this one is read, and a line on stderr names it.
What is given on the command line comes first, then environment variables, the configuration file, and the defaults. A flag replaces the key with its name, so lists are not combined, and flags such as --cache or --no-cross-package turn off what the file turns on. gap-kind, max-gaps, survivors-only, and the format github have no effect in a run to which they do not apply, such as one with another --format or with --dry-run.
Paths in the file are relative to its directory, also with --config. These flags are for one run and cannot be keys: `+strings.Join(perRun, ", ")+`.`)
}

// configFile is a configuration file that has been read.
type configFile struct {
	path string // absolute
	dir  string // directory of path, to which the paths in the file are relative
	wd   string // current directory, to which those on the command line are relative

	patterns []string // packages, relative to wd; nil if omitted
	values   []configValue
}

// configValue is a key of the configuration file that is the name of a flag, and its value.
type configValue struct {
	flag  *flagDef[runOptions]
	items []string // just one, unless flag is a listFlag
}

// loadConfig reads the configuration file for a run in wd, the current directory, and prints its path to stderr. It
// returns nil if there is none.
func loadConfig(ctx context.Context, wd string, flags configFlags, stderr io.Writer) (*configFile, error) {
	path, err := findConfig(wd, flags, func() (goEnv, error) { return readGoEnv(ctx, wd) })
	if err != nil || path == "" {
		return nil, err
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("could not read the configuration file: %w", err)
	}
	c, err := parseConfig(path, wd, content)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(stderr, "config: %s\n", path)
	return c, nil
}

// goEnv holds the values of go env that say which module or workspace a directory belongs to.
type goEnv struct{ GOWORK, GOMOD string }

func readGoEnv(ctx context.Context, dir string) (goEnv, error) {
	cmd := exec.CommandContext(ctx, "go", "env", "-json", "GOWORK", "GOMOD")
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return goEnv{}, fmt.Errorf("could not run go env: %w\n%s", err, stderr.String())
	}
	var env goEnv
	if err := json.Unmarshal(out, &env); err != nil {
		return goEnv{}, fmt.Errorf("could not parse the go env output: %w", err)
	}
	return env, nil
}

// findConfig returns the absolute path of the configuration file for a run in wd, or an empty string if there is
// none. Without flags, it is the closest one from wd up to configRoot. env is only called if there is a file in wd or
// above, so that most runs do not have to wait for the go command.
func findConfig(wd string, flags configFlags, env func() (goEnv, error)) (string, error) {
	switch {
	case flags.off && flags.path != "":
		return "", errors.New("--config cannot be used with --no-config")
	case flags.off:
		return "", nil
	case flags.path != "":
		path, err := filepath.Abs(flags.path)
		if err != nil {
			return "", fmt.Errorf("--config: %w", err)
		}
		return path, nil
	}
	dirs := ancestors(wd)
	if !slices.ContainsFunc(dirs, func(dir string) bool { return len(configsIn(dir)) > 0 }) {
		return "", nil
	}
	e, err := env()
	if err != nil {
		return "", fmt.Errorf("could not find out which module the configuration file is for: %w", err)
	}
	for _, dir := range dirs[:configRoot(dirs, e)+1] {
		switch found := configsIn(dir); len(found) {
		case 0:
		case 1:
			return filepath.Join(dir, found[0]), nil
		default:
			return "", fmt.Errorf("%s has both %s; remove one of them, or choose one with --config", dir, strings.Join(found, " and "))
		}
	}
	return "", nil
}

// configRoot returns the index of the last one of dirs (ancestors of the current directory) that may have the
// configuration file: that of go.work, or the root of the module if no workspace is active. Further up, it could be
// the file of anything, such as the home directory, and the results would depend on where the repository is.
//
// GOWORK can name a file anywhere. If the current directory is not below it, the root of the module counts. If it is
// not in a module either, the result is -1, for none.
func configRoot(dirs []string, env goEnv) int {
	for _, file := range []string{env.GOWORK, env.GOMOD} {
		if !filepath.IsAbs(file) || file == os.DevNull { // empty, or off
			continue
		}
		if i := slices.IndexFunc(dirs, func(dir string) bool { return sameDir(dir, filepath.Dir(file)) }); i >= 0 {
			return i
		}
	}
	return -1
}

// configsIn returns the names of the configuration files in dir. A link to a file that does not exist counts too, so
// that it is an error and not ignored.
func configsIn(dir string) []string {
	var found []string
	for _, name := range configNames {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			found = append(found, name)
		}
	}
	return found
}

// ancestors returns dir and all directories above it, from the closest one on.
func ancestors(dir string) []string {
	dirs := []string{filepath.Clean(dir)}
	for {
		last := dirs[len(dirs)-1]
		parent := filepath.Dir(last)
		if parent == last {
			return dirs
		}
		dirs = append(dirs, parent)
	}
}

// sameDir reports whether a and b are the same directory, also if they are written in different ways.
func sameDir(a, b string) bool {
	if samePath(a, b) {
		return true
	}
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

// lineError is an error about a line of the configuration file.
type lineError struct {
	line int
	err  error
}

func (e *lineError) Error() string { return fmt.Sprintf("%d: %v", e.line, e.err) }
func (e *lineError) Unwrap() error { return e.err }

// errorAt returns an error about node.
func errorAt(node *yaml.Node, format string, args ...any) error {
	return &lineError{node.Line, fmt.Errorf(format, args...)}
}

// parseConfig parses and checks content, that of the configuration file at path, for a run in wd. Every mistake is an
// error, because a setting that is ignored would go unnoticed.
func parseConfig(path, wd string, content []byte) (*configFile, error) {
	c := &configFile{path: path, dir: filepath.Dir(path), wd: wd}
	// The go command names the files of the packages in the same way as wd. So if dir is wd or above it, but written
	// in another way, such as with a link, it has to be changed.
	dirs := ancestors(wd)
	if i := slices.IndexFunc(dirs, func(dir string) bool { return sameDir(dir, c.dir) }); i >= 0 {
		c.dir = dirs[i]
	}
	root, err := decodeConfig(content)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if root != nil {
		if err := c.parse(root); err != nil {
			return nil, fmt.Errorf("%s:%w", path, err)
		}
	}
	return c, nil
}

// parse sets patterns and values from root, the root of the document. Its errors are lineErrors.
func (c *configFile) parse(root *yaml.Node) error {
	if root.Kind != yaml.MappingNode {
		return errorAt(root, "the file must have keys and values, such as min-score: 80, not %s", describeNode(root))
	}
	lines := map[string]int{}
	for i := 0; i < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" {
			return errorAt(key, "a key must be a string, not %s", describeNode(key))
		}
		if line, ok := lines[key.Value]; ok {
			return errorAt(key, "duplicate key %q (it is in line %d too)", key.Value, line)
		}
		lines[key.Value] = key.Line
		// A file for another version can have other keys, so this is checked before them.
		if key.Value == keyVersion && (value.ShortTag() != "!!int" || value.Value != configVersion) {
			return errorAt(value, "%s must be %s, not %s", keyVersion, configVersion, describeNode(value))
		}
	}
	all := defaultRunOptions()
	for i := 0; i < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		switch key.Value {
		case keyVersion:
			continue
		case keyPackages:
			if err := c.parsePackages(value); err != nil {
				return err
			}
			continue
		}
		f, err := configKey(key.Value)
		if err != nil {
			return errorAt(key, "%w", err)
		}
		v := configValue{flag: f}
		if v.items, err = configItems(f, value); err != nil {
			return err
		}
		// This also checks what the command line replaces in this run.
		if err := v.check(c, &all); err != nil {
			return errorAt(value, "%s", strings.ReplaceAll(err.Error(), "--"+f.name, f.name))
		}
		c.values = append(c.values, v)
	}
	return nil
}

// parsePackages sets patterns from node, the value of packages.
func (c *configFile) parsePackages(node *yaml.Node) error {
	patterns, err := configList(keyPackages, `["./..."]`, node)
	if err != nil {
		return err
	}
	for i, p := range patterns {
		if strings.HasPrefix(p, "-") { // the go command would take it as a flag
			return errorAt(node.Content[i], "invalid package pattern: %q", p)
		}
		c.patterns = append(c.patterns, c.packagePattern(p))
	}
	return nil
}

// decodeConfig returns the root of the YAML document content, or nil if it is empty.
func decodeConfig(content []byte) (*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(content))
	var doc, next yaml.Node
	if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
		return nil, nil
	} else if err != nil {
		msg := "invalid YAML: " + strings.TrimPrefix(err.Error(), "yaml: ")
		if strings.Contains(msg, "unknown anchor") || strings.Contains(msg, "alphabetic or numeric character") {
			msg += ` (a value that starts with * must be in quotes, such as "*_gen.go")`
		}
		return nil, errors.New(msg)
	}
	if err := dec.Decode(&next); !errors.Is(err, io.EOF) {
		return nil, errors.New("the file must have only one YAML document (there is another --- line)")
	}
	root := doc.Content[0]
	if root.ShortTag() == "!!null" && root.Value == "" { // just ---
		return nil, nil
	}
	return root, nil
}

// configKey returns the flag for a key of the configuration file.
func configKey(key string) (*flagDef[runOptions], error) {
	f, negated := findFlag(runFlags, key)
	switch {
	case f != nil && f.perRun:
		return nil, fmt.Errorf("%q cannot be in the configuration file, because it is for a single run (use the flag --%s)", key, key)
	case negated:
		return nil, fmt.Errorf("unknown key %q (did you mean %q?)", key, f.name)
	case f != nil:
		return f, nil
	}
	names := []string{keyPackages, keyVersion}
	for i := range runFlags {
		if !runFlags[i].perRun {
			names = append(names, runFlags[i].name)
		}
	}
	if best := closest(key, names); best != "" {
		return nil, fmt.Errorf("unknown key %q (did you mean %q?)", key, best)
	}
	return nil, fmt.Errorf("unknown key %q (the keys are the names of the flags in gomutator help run, and %s)", key, keyPackages)
}

// plainNumber matches numbers that every version of YAML reads in the same way. 010, for example, is 8 or 10.
var plainNumber = regexp.MustCompile(`^[-+]?(0|[1-9][0-9]*)(\.[0-9]+)?$`)

// configItems returns the value of node for f.set, or the items if f is a listFlag. The type must be the one of f,
// without conversions: yes is not true, and 30 is not a string. Its errors are lineErrors.
func configItems(f *flagDef[runOptions], node *yaml.Node) ([]string, error) {
	example := strings.Trim(f.example, "'")
	if f.kind == listFlag {
		items, err := configList(f.name, `["`+strings.ReplaceAll(example, ",", `", "`)+`"]`, node)
		for i, item := range items {
			if strings.Contains(item, ",") {
				return nil, errorAt(node.Content[i], "an item of %s has a comma: %q (write each value as an item of its own)", f.name, item)
			}
		}
		return items, err
	}
	var want string
	var ok bool
	value, tag := node.Value, node.ShortTag()
	switch {
	case f.kind == boolFlag:
		value = strings.ToLower(value) // True and TRUE are the same in YAML
		want, ok = "true or false", tag == "!!bool" && (value == flagOn || value == flagOff)
	case f.kind == modeFlag:
		want, ok = strings.Join(f.modes, " or ")+", or left out", tag == "!!str" && slices.Contains(f.modes, value)
	case f.number == integer:
		want, ok = "an integer, such as "+example, tag == "!!int" && plainNumber.MatchString(value)
	case f.number == decimal:
		want, ok = "a number, such as "+example, (tag == "!!int" || tag == "!!float") && plainNumber.MatchString(value)
	default:
		want, ok = fmt.Sprintf("a string, such as %q", example), tag == "!!str"
	}
	if !ok || node.Kind != yaml.ScalarNode || node.Anchor != "" {
		return nil, errorAt(node, "%s must be %s, not %s", f.name, want, describeNode(node))
	}
	return []string{value}, nil
}

// configList returns the items of node, which must be a list of strings. An empty list is an error, because it is not
// clear whether it stands for nothing or for the default. Its errors are lineErrors.
func configList(key, example string, node *yaml.Node) ([]string, error) {
	if node.Kind != yaml.SequenceNode || node.ShortTag() != "!!seq" || node.Anchor != "" {
		return nil, errorAt(node, "%s must be a list of strings, such as %s, not %s", key, example, describeNode(node))
	}
	if len(node.Content) == 0 {
		return nil, errorAt(node, "%s is an empty list (leave it out to use the default)", key)
	}
	var items []string
	for _, n := range node.Content {
		if n.Kind != yaml.ScalarNode || n.ShortTag() != "!!str" || n.Anchor != "" {
			return nil, errorAt(n, "the items of %s must be strings, not %s", key, describeNode(n))
		}
		item := strings.TrimSpace(n.Value) // as in splitList
		if item == "" {
			return nil, errorAt(n, "%s has an empty item", key)
		}
		items = append(items, item)
	}
	return items, nil
}

// describeNode says what node is, for messages about a wrong type.
func describeNode(node *yaml.Node) string {
	switch {
	case node.Kind == yaml.AliasNode || node.Anchor != "":
		return "an anchor or alias (& or *), which are not supported"
	case node.Kind == yaml.SequenceNode:
		return "a list"
	case node.Kind == yaml.MappingNode:
		return "a mapping"
	}
	switch tag := node.ShortTag(); tag {
	case "!!null":
		return "an empty value"
	case "!!str":
		return fmt.Sprintf("the string %q", node.Value)
	case "!!int", "!!float":
		return "the number " + node.Value
	case "!!bool":
		return "the boolean " + node.Value
	default:
		return fmt.Sprintf("%s (%s)", node.Value, strings.TrimPrefix(tag, "!!"))
	}
}

// check checks the value in the same way as that of the flag. o has the values that were checked before.
func (v configValue) check(c *configFile, o *runOptions) error {
	if err := v.flag.apply(o, strings.Join(v.items, ",")); err != nil {
		return err
	}
	if v.flag.fromConfig != nil {
		if err := v.flag.fromConfig(o, c, v.items); err != nil {
			return err
		}
	}
	return o.expandSkipCalls()
}

// merge adds the settings of c to o, which has those of the command line. A flag that is given there replaces the key
// of its name: a list is not extended, and a mode is not in conflict with another one.
func (c *configFile) merge(o *runOptions, given map[string]bool) error {
	if len(o.patterns) == 0 {
		o.patterns = c.patterns
	}
	for _, v := range c.values {
		if given[v.flag.name] {
			continue
		}
		var err error
		if v.flag.fromConfig != nil {
			err = v.flag.fromConfig(o, c, v.items)
		} else {
			err = v.flag.apply(o, strings.Join(v.items, ","))
		}
		if err != nil {
			return fmt.Errorf("%s: %w", c.path, err)
		}
	}
	// The flags for one format are errors without it (finish). For the file, which is for all runs, this would mean
	// that --format or --dry-run can only be used after changing it.
	if o.dryRun && o.format == "github" && !given["format"] {
		o.format = defaultRunOptions().format
	}
	if (o.dryRun || o.format != "text") && !given["survivors-only"] {
		o.survivors = false
	}
	if o.dryRun || o.format != "agent" {
		if !given["gap-kind"] {
			o.gapKinds = nil
		}
		if !given["max-gaps"] {
			o.maxGaps = 0
		}
	}
	return nil
}

// filePattern returns an item of exclude-files for runner.Config, where patterns are relative to c.wd.
func (c *configFile) filePattern(p string) string {
	if c.dir == c.wd || !strings.Contains(filepath.ToSlash(p), "/") {
		return p
	}
	return runner.ExcludeBelow(c.dir, p)
}

// packagePattern returns an item of packages relative to c.wd. Import paths stay the same.
func (c *configFile) packagePattern(p string) string {
	first, _, _ := strings.Cut(filepath.ToSlash(p), "/")
	if c.dir == c.wd || first != "." && first != ".." {
		return p
	}
	path := filepath.Join(c.dir, p)
	rel, err := filepath.Rel(c.wd, path)
	if err != nil {
		return path // on another drive
	}
	rel = filepath.ToSlash(rel)
	if first, _, _ := strings.Cut(rel, "/"); first != "." && first != ".." {
		rel = "./" + rel
	}
	return rel
}

// cacheSetting returns the directory for cache-dir.
func (c *configFile) cacheSetting(value string) (cacheSetting, error) {
	if first, _, _ := strings.Cut(filepath.ToSlash(value), "/"); first == "~" {
		return cacheSetting{}, fmt.Errorf("--cache-dir: ~ does not stand for the home directory here: %q", value)
	}
	path, err := pathBelow(c.dir, value)
	if err != nil {
		return cacheSetting{}, fmt.Errorf("--cache-dir: %w", err)
	}
	return cacheSetting{path: path, source: "cache-dir in " + c.path}, nil
}

// pathBelow returns the absolute path of path, which is relative to dir, an absolute path, unless it is absolute
// itself. Unlike filepath.Abs, it does not look at the current directory. On Windows, this matters for two forms that
// are not absolute, but not relative to a directory either: \x is on the drive of dir, and C:x is an error, because it
// is relative to the current directory of that drive.
func pathBelow(dir, path string) (string, error) {
	switch {
	case filepath.IsAbs(path):
		return filepath.Clean(path), nil
	case filepath.VolumeName(path) != "":
		return "", fmt.Errorf("%q depends on the current directory of the drive (write an absolute path, or one without a drive)", path)
	case path != "" && os.IsPathSeparator(path[0]):
		// Not filepath.Join, which returns C:x for C: and \x.
		return filepath.Clean(filepath.VolumeName(dir) + path), nil
	}
	return filepath.Join(dir, path), nil
}
