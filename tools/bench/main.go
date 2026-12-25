// Command bench compares two revisions of gomutator on pinned versions of real modules:
//
//	go run ./tools/bench                                  # HEAD against main, on gin and chi
//	go run ./tools/bench --base v1 --head v2              # any two Git refs
//	go run ./tools/bench --targets sample                 # a quick check on testdata/sample
//	go run ./tools/bench --targets chi --pkg ./middleware # only some packages of a target
//
// It reports the mutants whose verdict differs, the number of mutants per verdict, the wall-clock
// time, the CPU time, and the largest resident set size. It is run by hand, not in CI: the default
// takes more than half an hour, and timings on shared machines mean little.
//
// # What makes the numbers comparable
//
// Only gomutator differs between two runs. Both revisions are built from their commits, so
// uncommitted changes are not included, and neither run uses previous results (--no-cache). Each run
// starts with a fresh copy of the target at the same path, and with its own copy of a Go build cache
// in which the target and its dependencies, but nothing made by gomutator, are already compiled.
// Otherwise the second run would profit from what the first one compiled.
//
// With --runs, the revisions take turns at going first, so that a machine that becomes slower over
// time does not count against one of them.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

func main() {
	opts, err := parse(os.Args[1:], host{runtime.GOOS, runtime.NumCPU()}, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "bench:", err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err = bench(ctx, opts, os.Stdout, os.Stderr)
	if ctx.Err() != nil {
		err = errors.New("interrupted")
	}
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "bench:", err)
		os.Exit(1)
	}
}

// A target is a module that both revisions are run on.
type target struct {
	name string
	// url and commit are the pinned version. Without a url, the target is part of this repository
	// and is taken from the head revision.
	url, commit string
	version     string // the commit as git describe prints it, for people
	dir         string // directory of the module in the repository
	listens     bool   // whether its tests listen on ports
}

// targets are all targets. After changing a commit, results are not comparable with earlier ones.
var targets = []target{
	{
		name:    "gin",
		url:     "https://github.com/gin-gonic/gin",
		commit:  "eb4d4b52e5a0cf794e915ac2a62f0b0e3c631fa8",
		version: "v1.12.0-46-geb4d4b5",
		listens: true,
	},
	{
		name:    "chi",
		url:     "https://github.com/go-chi/chi",
		commit:  "7a71d40988a63728d8a700c0667325ed29fd3933",
		version: "v5.5.0-13-g7a71d40",
		listens: true,
	},
	{name: "sample", dir: "testdata/sample"},
}

const defaultTargets = "gin,chi"

type options struct {
	base, head   string
	targets      []target
	patterns     []string // packages to run gomutator on
	runs         int
	parallel     int // 0 means the default of each revision
	cpus         int // 0 means all
	waitIdle     time.Duration
	cacheDir     string // empty means the default
	out          string
	allowWindows bool
}

// host is what the validity of the options depends on.
type host struct {
	goos string
	cpus int
}

func parse(args []string, h host, stderr io.Writer) (options, error) {
	var o options
	var names, pkg string
	fs := flag.NewFlagSet("bench", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.base, "base", "main", "Git `ref` of the revision to compare with")
	fs.StringVar(&o.head, "head", "HEAD", "Git `ref` of the revision to measure")
	fs.StringVar(&names, "targets", defaultTargets, "comma-separated `names` of the modules to run on: gin, chi, sample (testdata/sample, takes seconds)")
	fs.StringVar(&pkg, "pkg", "./...", "comma-separated package `patterns` to run gomutator on, for a quick check of a single target")
	fs.IntVar(&o.runs, "runs", 1, "`number` of runs of each revision; the revisions take turns at going first")
	fs.IntVar(&o.parallel, "parallel", 0, "pass --parallel `n` to gomutator (default: the default of each revision)")
	fs.IntVar(&o.cpus, "cpus", 0, "run only on the first `n` CPUs, with taskset (Linux only; default: all)")
	fs.DurationVar(&o.waitIdle, "wait-idle", 0, "before each run, wait up to this `duration` (such as 10m) until the machine is idle (Linux only; default: do not wait)")
	fs.StringVar(&o.cacheDir, "cache-dir", "", "`directory` for the downloaded targets (default: gomutator-bench in the user cache directory)")
	fs.StringVar(&o.out, "out", "", "also write the report to this `file`")
	fs.BoolVar(&o.allowWindows, "allow-windows", false, "run targets whose tests listen on ports also on Windows")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: go run ./tools/bench [flags]")
		fmt.Fprintln(stderr, "Compares two revisions of gomutator on pinned versions of real modules. The report is Markdown.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	if fs.NArg() > 0 {
		return options{}, fmt.Errorf("unexpected argument %q (use --pkg to select packages)", fs.Arg(0))
	}
	for name := range strings.SplitSeq(names, ",") {
		i := slices.IndexFunc(targets, func(t target) bool { return t.name == name })
		if i < 0 {
			return options{}, fmt.Errorf("--targets: unknown target %q", name)
		}
		if slices.Contains(o.targets, targets[i]) {
			return options{}, fmt.Errorf("--targets: %s is given twice", name)
		}
		o.targets = append(o.targets, targets[i])
	}
	o.patterns = strings.Split(pkg, ",")
	for _, p := range o.patterns {
		if p == "" || strings.HasPrefix(p, "-") {
			return options{}, fmt.Errorf("--pkg: invalid pattern %q", p)
		}
	}
	switch {
	case pkg != "./..." && len(o.targets) > 1:
		return options{}, errors.New("--pkg needs a single target, because the packages of the targets differ (for example: --targets chi --pkg ./middleware)")
	case o.runs < 1:
		return options{}, errors.New("--runs must be 1 or more")
	case o.parallel < 0:
		return options{}, errors.New("--parallel must not be negative")
	case o.cpus < 0 || o.cpus > h.cpus:
		return options{}, fmt.Errorf("--cpus must be from 1 to %d on this machine", h.cpus)
	case o.waitIdle < 0:
		return options{}, errors.New("--wait-idle must not be negative")
	case o.cpus > 0 && h.goos != "linux":
		return options{}, errors.New("--cpus works only on Linux")
	case o.waitIdle > 0 && h.goos != "linux":
		return options{}, errors.New("--wait-idle works only on Linux")
	}
	return o, guard(o, h.goos)
}

// guard returns an error if the targets must not be run on this operating system without asking.
func guard(o options, goos string) error {
	if goos != "windows" || o.allowWindows {
		return nil
	}
	var names []string
	for _, t := range o.targets {
		if t.listens {
			names = append(names, t.name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	return fmt.Errorf("not running %s on Windows: the tests listen on ports, so Windows Firewall would show a prompt for the test binaries. "+
		"Run this on Linux or in WSL, use --targets sample, or pass --allow-windows to run it anyway", strings.Join(names, " and "))
}

// bench builds both revisions, runs them on the targets, and writes the report to stdout one target
// at a time, so that the finished targets are not lost if a later one fails.
func bench(ctx context.Context, o options, stdout, stderr io.Writer) error {
	logf := func(format string, args ...any) { fmt.Fprintf(stderr, "bench: "+format+"\n", args...) }
	repo, err := git(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	revs := [2]revision{{name: "base", ref: o.base}, {name: "head", ref: o.head}}
	for i := range revs {
		if revs[i].commit, err = git(ctx, "rev-parse", "--verify", "--end-of-options", revs[i].ref+"^{commit}"); err != nil {
			return err
		}
	}
	if status, err := git(ctx, "status", "--porcelain"); err == nil && status != "" {
		logf("uncommitted changes are not included, because both revisions are built from commits")
	}
	if o.cacheDir == "" {
		dir, err := os.UserCacheDir()
		if err != nil {
			return fmt.Errorf("%w (use --cache-dir)", err)
		}
		o.cacheDir = filepath.Join(dir, "gomutator-bench")
	}
	if o.cacheDir, err = filepath.Abs(o.cacheDir); err != nil {
		return err
	}
	rep := &reportWriter{stdout: stdout, path: o.out}
	if err := rep.add(header(o, revs)); err != nil { // Also finds out now whether o.out can be written.
		return err
	}

	// The name is short because the tests of the targets may put Unix sockets below it.
	tmp, err := os.MkdirTemp("", "gmb")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	for i := range revs {
		logf("building %s (%s)", revs[i].name, revs[i].ref)
		if revs[i].bin, err = build(ctx, repo, revs[i], tmp); err != nil {
			return err
		}
	}
	sources := make([]source, len(o.targets))
	for i, t := range o.targets {
		if t.url == "" {
			sources[i] = source{repo, revs[1].commit}
			continue
		}
		if sources[i], err = download(ctx, t, o.cacheDir, logf); err != nil {
			return err
		}
	}
	for i, t := range o.targets {
		w := &workspace{target: t, source: sources[i], dir: filepath.Join(tmp, t.name), opts: o, stderr: stderr}
		logf("%s: compiling the target and its dependencies", t.name)
		if err := w.prepare(ctx); err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
		var runs []measurement
		for _, r := range order(o.runs) {
			if o.waitIdle > 0 {
				idle, err := waitIdle(ctx, o.waitIdle, idleInterval, readCPUTimes)
				if err != nil {
					return err
				}
				if !idle {
					logf("WARNING: the machine was not idle within %s, so the timings may be off", o.waitIdle)
				}
			}
			logf("%s: run %d of %d of %s", t.name, r.n, o.runs, revs[r.rev].name)
			m, err := w.run(ctx, revs[r.rev])
			if err != nil {
				return fmt.Errorf("%s: %s (%s): %w", t.name, revs[r.rev].name, revs[r.rev].ref, err)
			}
			m.turn = r
			logf("%s: run %d of %d of %s took %s", t.name, r.n, o.runs, revs[r.rev].name, m.wall.Round(100*time.Millisecond))
			runs = append(runs, m)
		}
		if err := os.RemoveAll(w.dir); err != nil {
			return err
		}
		if err := rep.add(section(t, runs)); err != nil {
			return err
		}
	}
	return nil
}

// A turn is one run of one revision.
type turn struct {
	rev int // 0 is base, 1 is head
	n   int // counts the runs of the revision, from 1
}

// order returns the runs in the order to do them: base first in odd rounds, head first in even ones.
func order(runs int) []turn {
	var out []turn
	for n := 1; n <= runs; n++ {
		first := (n - 1) % 2
		out = append(out, turn{first, n}, turn{1 - first, n})
	}
	return out
}
