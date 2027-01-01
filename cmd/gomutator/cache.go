package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
)

// cacheUsage is the help of the cache subcommand.
func cacheUsage(w io.Writer) {
	fmt.Fprint(w, `Usage: gomutator cache <subcommand> [--cache-dir <dir>]

Looks after the results that gomutator run keeps for later runs. The default directory in a Git repository is
shared by all of its worktrees, so prune and clean are about the results of all of them.

Subcommands:
  dir      print the path of the cache directory, which a run in the current directory writes to
  info     print the cache directory and why it is that one, what it holds, and the limits
  prune    apply the limits now, and combine files. A run does this by itself: it combines files as it saves, and
           applies the limits at its end, once a day and for no longer than about 2 seconds
  clean    remove all results that this version can read. Other files in the cache directory are kept

None of them creates the cache directory. To find out whether a run could write to the shared directory of a
repository, they create an empty file in it and remove it at once (if it does not exist, an empty directory in
.git). If a run could not, they are about .gomutator in the current directory, like the run. The shared directory is
then only read: info prints it as the seed directory, and prune and clean do not change it.
`)
	writeFlags(w, cacheFlags, false)
	fmt.Fprint(w, "\nEnvironment variables (gomutator run uses the default instead of an invalid value; prune stops):\n")
	writeEntry(w, cache.EnvTTL, "remove results that were not used for this long, such as 30d or 12h (default: "+
		formatTTL(cache.DefaultLimits.TTL)+"; 0 keeps them)")
	writeEntry(w, cache.EnvMax, "remove the results that were not used for the longest time while the files are larger than this in total, "+
		"such as 500MB, 1GiB, or a number of bytes (default: "+formatMax(cache.DefaultLimits.MaxBytes)+"; 0 means no limit)")
}

// cacheDirExample is a value of --cache-dir for error messages.
const cacheDirExample = "../gomutator-cache"

// cacheOptions holds the arguments of the cache subcommand.
type cacheOptions struct {
	name     string // of the subcommand of cache
	cacheDir string // --cache-dir as written; empty if omitted
	config   configFlags
}

// cacheFlags are the flags of the cache subcommand.
var cacheFlags = []flagDef[cacheOptions]{
	{
		name: "cache-dir", example: cacheDirExample,
		set: func(o *cacheOptions, value string) error {
			o.cacheDir = value
			return nil
		},
		section: "Flags", arg: "<dir>",
		summary: "the cache directory",
		details: `The default is that of gomutator run: the environment variable ` + cache.EnvDir + ` if it is set, or else the first that applies of those in gomutator help run, such as cache-dir in the configuration file`,
	},
	configPathFlag(func(o *cacheOptions) *configFlags { return &o.config }),
	noConfigFlag(func(o *cacheOptions) *configFlags { return &o.config }),
}

// parseCacheArgs parses the arguments of cache. The flag can be before or after the name of the subcommand. The
// error is errHelp if they ask for the help.
func parseCacheArgs(args []string) (cacheOptions, error) {
	var o cacheOptions
	err := parseFlags(cacheFlags, args, &o, func(a string) error {
		if o.name != "" {
			return fmt.Errorf("cache %s takes no arguments other than flags: %s", o.name, a)
		}
		o.name = a
		return nil
	})
	if err == nil && o.name == "help" {
		err = errHelp
	}
	return o, err
}

// cacheCmd is the cache subcommand. None of its subcommands creates the cache directory.
func cacheCmd(args []string, stdout, stderr io.Writer) int {
	opts, err := parseCacheArgs(args)
	if errors.Is(err, errHelp) {
		cacheUsage(stdout)
		return exitOK
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	var do func(w io.Writer, loc cacheLocation) error
	switch opts.name {
	case "dir":
		do = func(w io.Writer, loc cacheLocation) error {
			_, err := fmt.Fprintln(w, loc.path)
			return err
		}
	case "info":
		do = cacheInfo
	case "prune":
		do = cachePrune
	case "clean":
		do = cacheClean
	default:
		if opts.name != "" {
			fmt.Fprintf(stderr, "unknown subcommand: cache %s\n\n", opts.name)
		}
		cacheUsage(stderr)
		return exitError
	}
	loc, err := opts.locate(stderr)
	if err == nil {
		err = do(stdout, loc)
	}
	if err != nil {
		fmt.Fprintf(stderr, "gomutator: %v\n", err)
		return exitError
	}
	return exitOK
}

// locate returns the directory that a run in the current directory uses.
func (o cacheOptions) locate(stderr io.Writer) (cacheLocation, error) {
	wd, err := os.Getwd()
	if err != nil {
		return cacheLocation{}, err
	}
	c, err := loadConfig(context.Background(), wd, o.config, stderr)
	if err != nil {
		return cacheLocation{}, err
	}
	var run runOptions
	if c != nil {
		if err := c.merge(&run, nil); err != nil {
			return cacheLocation{}, err
		}
	}
	return locateCache(wd, o.cacheDir, run.cacheConf, cache.CheckWritable)
}

// cacheSetting is the cache directory in the configuration file. It is empty if there is none.
type cacheSetting struct {
	path   string // absolute
	source string // the key and the file
}

// cacheLocation is the directory for the previous results.
type cacheLocation struct {
	path string // absolute
	// source says why it is this one. chosen is the value of the flag, the environment variable, or the key of the
	// configuration file source with which the user chose it, and empty for a default.
	source, chosen string
	// shared is the directory for all worktrees, but only if path is another one because it cannot be written to.
	// unwritable says why not.
	shared     string
	unwritable error
	// seed is shared if it can at least be read, for the results of the other worktrees (cache.OpenSegments).
	seed string
}

// unusable returns err with the information which setting is to blame.
func (l cacheLocation) unusable(err error) error {
	return fmt.Errorf("%s: cannot use %q as the cache directory: %w", l.source, l.chosen, err)
}

// notice returns a line for the user if the shared directory cannot be written to, or else an empty string.
func (l cacheLocation) notice() string {
	if l.unwritable == nil {
		return ""
	}
	// The path in the error is that of a temporary file.
	reason := l.unwritable
	if pathErr := (*fs.PathError)(nil); errors.As(reason, &pathErr) {
		reason = pathErr.Err
	}
	use := ""
	if l.seed != "" {
		use = ", and the shared ones are only read"
	}
	return fmt.Sprintf("notice: cannot write to the shared cache %s (%v), so the results are saved in %s%s", l.shared, reason, l.path, use)
}

// sharedName is the name of the cache directory in the directory that the worktrees of a repository share.
const sharedName = "gomutator"

// ciVars are the environment variables that tell that this is a CI job: those of GitHub Actions, GitLab CI,
// CircleCI, Buildkite, and Azure Pipelines. CI is not one of them, because tools that run commands on a developer's
// machine set it too.
var ciVars = []string{"GITHUB_ACTIONS", "GITLAB_CI", "CIRCLECI", "BUILDKITE", "TF_BUILD"}

// locateCache decides where the previous results are, for all subcommands. dir is the current directory. In this
// order, that is
//
//  1. flag, the value of --cache-dir
//  2. the environment variable cache.EnvDir
//  3. conf, that of the configuration file
//  4. in a CI job (ciVars), .gomutator in dir: there is only one worktree, and caches are kept by path
//  5. in a Git repository, gomutator in the directory that all worktrees share (gitCommonDir)
//  6. .gomutator in dir
//
// It calls writable for the shared directory, which returns an error if files cannot be created in it. Then the
// sixth is used instead, and the shared one is only read. This can happen in a sandbox or a container that only
// allows changes to the worktree. If writable is nil, it is not checked. It does not look at any other directory.
func locateCache(dir, flag string, conf cacheSetting, writable func(dir string) error) (cacheLocation, error) {
	l := cacheLocation{source: "--cache-dir", chosen: flag}
	if l.chosen == "" {
		l.source, l.chosen = cache.EnvDir, os.Getenv(cache.EnvDir)
	}
	if l.chosen == "" {
		l.source, l.chosen = conf.source, conf.path
	}
	if l.chosen == "" {
		return defaultCache(dir, writable), nil
	}
	// Not filepath.Join(dir, l.chosen): on Windows, \x and C:x are not absolute, but they are not
	// relative to dir either.
	path, err := filepath.Abs(l.chosen)
	if err != nil {
		return cacheLocation{}, l.unusable(err)
	}
	l.path = path
	return l, nil
}

// defaultCache is locateCache for a directory that the user did not choose.
func defaultCache(dir string, writable func(dir string) error) cacheLocation {
	l := cacheLocation{path: filepath.Join(dir, ".gomutator")}
	for _, name := range ciVars {
		if os.Getenv(name) != "" {
			l.source = fmt.Sprintf("CI (%s is set)", name)
			return l
		}
	}
	common, ok := gitCommonDir(dir)
	if !ok {
		l.source = "local (not in a Git repository)"
		return l
	}
	shared := filepath.Join(common, sharedName)
	if writable != nil {
		l.unwritable = writable(shared)
	}
	if l.unwritable == nil {
		return cacheLocation{path: shared, source: "git common dir (shared by all worktrees)"}
	}
	l.source, l.shared = "local fallback (the git common dir cannot be written to)", shared
	if _, err := os.ReadDir(shared); err == nil {
		l.seed = shared
	}
	return l
}

// openCache returns the store in loc for the subcommands, which are about all environments. exists is false if
// there is no such directory. The store knows about the seed, because Prune has to remember what it removed for
// as long as the seed has older results.
func openCache(loc cacheLocation) (s *cache.SegmentStore, exists bool, err error) {
	fi, err := os.Stat(loc.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return cache.OpenSegments(loc.path, loc.seed, ""), false, nil
	case err == nil && !fi.IsDir():
		err = fmt.Errorf("%s is not a directory", loc.path)
	}
	if err != nil {
		return nil, false, err
	}
	return cache.OpenSegments(loc.path, loc.seed, ""), true, nil
}

func cacheInfo(w io.Writer, loc cacheLocation) error {
	s, exists, err := openCache(loc)
	if err != nil {
		return err
	}
	st, err := s.Stats()
	if err != nil {
		return fmt.Errorf("could not read the cache: %w", err)
	}
	note := ""
	if !exists {
		note = " (does not exist yet)"
	}
	row := func(name, format string, args ...any) {
		fmt.Fprintf(w, "%-16s%s\n", name+":", fmt.Sprintf(format, args...))
	}
	row("directory", "%s%s", loc.path, note)
	row("source", "%s", loc.source)
	if loc.seed != "" {
		row("seed directory", "%s (only read, and not included below)", loc.seed)
	}
	row("format", "v%d", cache.FormatVersion)
	row("environments", "%d (Go version and settings, go.mod, version of gomutator)", st.Envs)
	row("packages", "%d", st.Packages)
	row("package states", "%d (versions of the code and the tests of a package)", st.Hashes)
	row("segment files", "%d", st.Segments)
	row("size", "%s", formatBytes(st.Bytes))
	if st.Hashes > 0 {
		row("last used", "%s to %s (UTC)", st.Oldest.UTC().Format(time.DateOnly), st.Newest.UTC().Format(time.DateOnly))
	}
	_, invalid := cache.LimitsFromEnv()
	row("unused limit", "%s (%s)", formatTTL(s.Limits().TTL), cache.EnvTTL)
	row("size limit", "%s (%s)", formatMax(s.Limits().MaxBytes), cache.EnvMax)
	if invalid != nil {
		return fmt.Errorf("a run uses the default for this limit: %w", invalid)
	}
	return nil
}

func cachePrune(w io.Writer, loc cacheLocation) error {
	// With the default instead of an invalid value, it could remove more than the user wants.
	limits, err := cache.LimitsFromEnv()
	if err != nil {
		return fmt.Errorf("nothing was removed: %w", err)
	}
	if common, ok := gitCommonDir("."); ok && loc.seed == "" {
		// Runs that cannot write to the shared directory may use this one together with it, also if the user
		// chose it with a flag now. Prune only looks at the seed to find out what it has to remember.
		loc.seed = filepath.Join(common, sharedName)
	}
	s, exists, err := openCache(loc)
	if err != nil {
		return err
	}
	if !exists {
		fmt.Fprintf(w, "nothing to prune: %s does not exist\n", loc.path)
		return nil
	}
	st, err := s.Prune()
	fmt.Fprintf(w, "pruned %s\n", loc.path)
	fmt.Fprintf(w, "  segment files combined: %d into %d\n", st.Merged, st.Compacted)
	fmt.Fprintf(w, "  package states removed: %d not used within the limit (%s), %d for the size limit (%s)\n",
		st.Expired, formatTTL(limits.TTL), st.Evicted, formatMax(limits.MaxBytes))
	fmt.Fprintf(w, "  stale temporary files removed: %d\n", st.Temporary)
	fmt.Fprintf(w, "  freed: %s\n", formatBytes(st.Freed))
	if err != nil {
		return fmt.Errorf("could not prune everything: %w", err)
	}
	return nil
}

func cacheClean(w io.Writer, loc cacheLocation) error {
	s, exists, err := openCache(loc)
	if err != nil {
		return err
	}
	if loc.seed != "" {
		defer fmt.Fprintf(w, "only the local directory is cleaned: %s is only read, and runs still use its results\n", loc.seed)
	}
	if !exists {
		fmt.Fprintf(w, "nothing to clean: %s does not exist\n", loc.path)
		return nil
	}
	st, err := s.Clean()
	fmt.Fprintf(w, "cleaned %s\n  package states removed: %d\n  freed: %s\n", loc.path, st.Removed, formatBytes(st.Freed))
	if err != nil {
		return fmt.Errorf("could not remove everything: %w", err)
	}
	return nil
}

// formatTTL and formatMax return a limit in the form in which it can be set.
func formatTTL(d time.Duration) string {
	switch days := d / (24 * time.Hour); {
	case d == 0:
		return "none"
	case d%(24*time.Hour) == 0:
		return fmt.Sprintf("%dd", days)
	}
	return d.String()
}

func formatMax(n int64) string {
	if n == 0 {
		return "none"
	}
	return formatBytes(n)
}

// formatBytes returns n in the largest binary unit of which it has at least one, with up to one decimal place.
func formatBytes(n int64) string {
	v, units := float64(n), []string{"B", "KiB", "MiB", "GiB", "TiB"}
	for v >= 1024 && len(units) > 1 {
		v, units = v/1024, units[1:]
	}
	return strings.TrimSuffix(strconv.FormatFloat(v, 'f', 1, 64), ".0") + " " + units[0]
}
