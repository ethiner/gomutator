package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
)

// cacheUsage is the help of the cache subcommand.
func cacheUsage(w io.Writer) {
	fmt.Fprintf(w, `Usage: gomutator cache <subcommand> [--cache-dir <dir>]

Looks after the results that gomutator run keeps for later runs.

Subcommands:
  dir      print the path of the cache directory
  info     print what the cache directory holds, and the limits
  prune    apply the limits now, and combine files. A run does this by itself: it combines files as it saves, and
           applies the limits at its end, once a day and for no longer than about 2 seconds
  clean    remove all results that this version can read. Other files in the cache directory are kept

Flags:
  --cache-dir <dir>    the cache directory (default: as for gomutator run, the environment variable
                       %s if it is set, or else .gomutator in the current directory)

Environment variables (gomutator run uses the default instead of an invalid value; prune stops):
  %s  remove results that were not used for this long, such as 30d or 12h (default: %s; 0 keeps them)
  %s  remove the results that were not used for the longest time while the files are larger than this in
                       total, such as 500MB, 1GiB, or a number of bytes (default: %s; 0 means no limit)
`, cache.EnvDir, cache.EnvTTL, formatTTL(cache.DefaultLimits.TTL), cache.EnvMax, formatMax(cache.DefaultLimits.MaxBytes))
}

// parseCacheArgs parses the arguments of cache in the same way as parseRunArgs. The flag can be before or
// after the name of the subcommand. help means that the help is wanted.
func parseCacheArgs(args []string) (name, cacheDir string, help bool, err error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			if name != "" {
				return "", "", false, fmt.Errorf("cache %s takes no arguments other than flags: %s", name, a)
			}
			name = a
			continue
		}
		flag, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		switch flag {
		case "h", "help":
			return "", "", true, nil
		case "cache-dir":
			if !hasValue {
				if i+1 >= len(args) {
					return "", "", false, errors.New("--cache-dir requires a value (for example: --cache-dir ../gomutator-cache)")
				}
				i++
				value = args[i]
			}
			if value == "" || strings.HasPrefix(value, "-") {
				return "", "", false, fmt.Errorf("invalid value for --cache-dir: %q", value)
			}
			cacheDir = value
		default:
			return "", "", false, fmt.Errorf("unknown flag: %s", a)
		}
	}
	return name, cacheDir, name == "help", nil
}

// cacheCmd is the cache subcommand. None of its subcommands creates the cache directory.
func cacheCmd(args []string, stdout, stderr io.Writer) int {
	name, flag, help, err := parseCacheArgs(args)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	if help {
		cacheUsage(stdout)
		return exitOK
	}
	var do func(w io.Writer, dir string) error
	switch name {
	case "dir":
		do = func(w io.Writer, dir string) error {
			_, err := fmt.Fprintln(w, dir)
			return err
		}
	case "info":
		do = cacheInfo
	case "prune":
		do = cachePrune
	case "clean":
		do = cacheClean
	default:
		if name != "" {
			fmt.Fprintf(stderr, "unknown subcommand: cache %s\n\n", name)
		}
		cacheUsage(stderr)
		return exitError
	}
	wd, err := os.Getwd()
	if err == nil {
		var loc cacheLocation
		if loc, err = locateCache(wd, flag); err == nil {
			err = do(stdout, loc.path)
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "gomutator: %v\n", err)
		return exitError
	}
	return exitOK
}

// cacheLocation is the directory for the previous results.
type cacheLocation struct {
	path string // absolute
	// source is the flag or the environment variable with which the user chose the directory, and chosen
	// its value. Both are empty for the default.
	source, chosen string
}

// unusable returns err with the information which setting is to blame, if there is one.
func (l cacheLocation) unusable(err error) error {
	if l.source == "" {
		return err
	}
	return fmt.Errorf("%s: cannot use %q as the cache directory: %w", l.source, l.chosen, err)
}

// locateCache decides where the previous results are, for all subcommands: in flag, the value of
// --cache-dir, or else in the environment variable cache.EnvDir, or else in .gomutator in dir, which is the
// current directory. It does not look at the directory.
func locateCache(dir, flag string) (cacheLocation, error) {
	l := cacheLocation{source: "--cache-dir", chosen: flag}
	if l.chosen == "" {
		l.source, l.chosen = cache.EnvDir, os.Getenv(cache.EnvDir)
	}
	if l.chosen == "" {
		return cacheLocation{path: filepath.Join(dir, ".gomutator")}, nil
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

// openCache returns the store in dir for the subcommands, which are about all environments. exists is false if
// there is no such directory.
func openCache(dir string) (s *cache.SegmentStore, exists bool, err error) {
	fi, err := os.Stat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return cache.OpenSegments(dir, "", ""), false, nil
	case err == nil && !fi.IsDir():
		err = fmt.Errorf("%s is not a directory", dir)
	}
	if err != nil {
		return nil, false, err
	}
	return cache.OpenSegments(dir, "", ""), true, nil
}

func cacheInfo(w io.Writer, dir string) error {
	s, exists, err := openCache(dir)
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
	row("directory", "%s%s", dir, note)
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

func cachePrune(w io.Writer, dir string) error {
	// With the default instead of an invalid value, it could remove more than the user wants.
	limits, err := cache.LimitsFromEnv()
	if err != nil {
		return fmt.Errorf("nothing was removed: %w", err)
	}
	s, exists, err := openCache(dir)
	if err != nil {
		return err
	}
	if !exists {
		fmt.Fprintf(w, "nothing to prune: %s does not exist\n", dir)
		return nil
	}
	st, err := s.Prune()
	fmt.Fprintf(w, "pruned %s\n", dir)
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

func cacheClean(w io.Writer, dir string) error {
	s, exists, err := openCache(dir)
	if err != nil {
		return err
	}
	if !exists {
		fmt.Fprintf(w, "nothing to clean: %s does not exist\n", dir)
		return nil
	}
	st, err := s.Clean()
	fmt.Fprintf(w, "cleaned %s\n  package states removed: %d\n  freed: %s\n", dir, st.Removed, formatBytes(st.Freed))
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
