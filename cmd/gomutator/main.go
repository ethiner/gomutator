// Command gomutator is a diff-driven mutation testing tool for Go.
//
// The kinds of mutations it supports are listed in doc.go of internal/mutators.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/report"
	"github.com/ethiner/gomutator/internal/runner"
)

// Exit codes. They are documented in the help and in README.md, and CI scripts rely on them.
const (
	exitOK       = 0 // success; every quality gate passed
	exitError    = 1 // usage, configuration, or tool error
	exitGate     = 2 // a quality gate failed (--min-score, --fail-on-survived)
	exitBaseline = 4 // the tests fail with no mutant active (runner.BaselineError)
)

func main() {
	version = resolveVersion(version, debug.ReadBuildInfo)
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, runner.Run))
}

// mutationRunner is a function that runs mutation testing. The real one is runner.Run.
type mutationRunner func(context.Context, runner.Config) (*runner.Report, error)

// run interprets the arguments and returns the exit code. It is separate from main so that tests
// can call it. The run subcommand is delegated to runMutation, which tests replace to avoid real,
// heavy runs.
func run(args []string, stdout, stderr io.Writer, runMutation mutationRunner) int {
	if len(args) == 0 {
		usage(stderr)
		return exitError
	}
	switch args[0] {
	case "version":
		return versionCmd(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		return helpCmd(args[1:], stdout, stderr)
	case "run":
		return runCmd(args[1:], stdout, stderr, runMutation)
	case "cache":
		return cacheCmd(args[1:], stdout, stderr)
	case "init-skill":
		return initSkillCmd(args[1:], stdout, stderr)
	default:
		return unknownCommand(args[0], stderr)
	}
}

// runCmd is the run subcommand. Packages are resolved relative to the current directory.
func runCmd(args []string, stdout, stderr io.Writer, runMutation mutationRunner) int {
	opts, given, err := parseRunFlags(args)
	if errors.Is(err, errHelp) {
		runUsage(stdout)
		return exitOK
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	// On a termination signal, cancel and kill the test binaries with all their descendants. On
	// Unix the test binaries are in other process groups, which signals sent to the terminal or to
	// our group do not reach. On Windows, closing the console or logging off arrives as SIGTERM.
	// When started with SIGHUP ignored, as by nohup, do not listen for SIGHUP (calling Notify would
	// stop ignoring it).
	sigs := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		sigs = append(sigs, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(context.Background(), sigs...)
	defer stop()
	dir, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	config, err := loadConfig(ctx, dir, opts.config, stderr)
	if err == nil && config != nil {
		err = config.merge(&opts, given)
	}
	if err == nil {
		err = opts.finish()
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	if opts.output != "" {
		if err := checkOutput(opts.output); err != nil {
			fmt.Fprintf(stderr, "gomutator: --output: %v\n", err)
			return exitError
		}
	}
	loc, err := resolveCacheDir(dir, opts)
	if err != nil {
		fmt.Fprintf(stderr, "gomutator: %v\n", err)
		return exitError
	}
	if msg := loc.notice(); msg != "" {
		fmt.Fprintln(stderr, msg)
	}
	if _, err := cache.LimitsFromEnv(); err != nil && !opts.dryRun {
		for _, msg := range strings.Split(err.Error(), "\n") {
			fmt.Fprintf(stderr, "warning: %s; the default is used\n", msg)
		}
	}
	if !opts.dryRun {
		// Now and not with the results, so that the user can decide to wait for the other run.
		others, done := cache.OpenSegments(loc.path, "", "").Announce()
		defer done()
		if others {
			fmt.Fprintf(stderr, "warning: another gomutator run is using the same cache directory (%s). They do not overwrite each other's results, "+
				"but the load of both can slow the tests down and make more of them run again\n", loc.path)
		}
	}
	// Progress goes to stderr so that it does not pollute the results on stdout. A dry run finishes
	// quickly, so it prints none.
	var progress *runner.Progress
	var printer *progressPrinter
	if !opts.noProg && !opts.dryRun {
		progress = runner.NewProgress()
		printer = startProgress(stderr, progress)
	}
	rep, err := runMutation(ctx, runner.Config{
		Dir: dir, Patterns: opts.patterns,
		CacheDir:       loc.path,
		CacheSeedDir:   loc.seed,
		NoReuse:        opts.noCache,
		CrossPackage:   opts.cross,
		CrossUncovered: opts.uncovered,
		NoInfection:    opts.noInf,
		IsolateTests:   opts.isolate,
		Since:          opts.since,
		Only:           opts.only,
		Mutators:       opts.mutators,
		Timeout:        opts.timeout,
		TimeBudget:     opts.budget,
		MutantsPerLine: opts.perLine,
		Parallel:       opts.parallel,
		DryRun:         opts.dryRun,
		ExcludeFiles:   opts.excludeFiles,
		SkipCalls:      opts.skipCalls,
		Progress:       progress,
		ToolVersion:    version,

		IncludeTestChanges: opts.testDiff,
	})
	// Stop before printing results, warnings, or errors (on a terminal, this clears the line).
	printer.Stop()
	if err != nil {
		fmt.Fprintf(stderr, "gomutator: %v\n", err)
		var baseline *runner.BaselineError
		if errors.As(err, &baseline) {
			return exitBaseline
		}
		return exitError
	}
	printWarnings(stderr, rep)
	if err := writeReport(ctx, stdout, dir, opts, rep); err != nil {
		fmt.Fprintf(stderr, "gomutator: %v\n", err)
		return exitError
	}
	// Check every gate, so that one run names all those that failed.
	code := exitOK
	if msg := belowMinScore(rep, opts.minScore); msg != "" {
		fmt.Fprintf(stderr, "gomutator: %s\n", msg)
		code = exitGate
	}
	if opts.failSurv {
		if msg := undetected(rep); msg != "" {
			fmt.Fprintf(stderr, "gomutator: %s\n", msg)
			code = exitGate
		}
	}
	return code
}

// resolveCacheDir returns the directory for the previous results (locateCache) for a run in dir, the
// current directory. It is created and checked here, unless it is the default outside of a Git repository or in
// CI. If the user chose one that cannot be used, that is reported before the tests run and not when the results are
// saved. A dry run does not use the directory, so nothing is checked.
func resolveCacheDir(dir string, opts runOptions) (cacheLocation, error) {
	writable := cache.MakeWritable
	if opts.dryRun {
		writable = nil
	}
	l, err := locateCache(dir, opts.cacheDir, opts.cacheConf, writable)
	if err != nil || l.chosen == "" || writable == nil {
		return l, err
	}
	if err := writable(l.path); err != nil {
		return cacheLocation{}, l.unusable(err)
	}
	return l, nil
}

// belowMinScore returns a one-line message if the score is below minScore. It returns an empty
// string if it is not, or if there are no mutants to score (none selected by --since, all of them
// CompileError, and so on).
func belowMinScore(rep *runner.Report, minScore float64) string {
	score, detected, scored := rep.Score()
	if scored == 0 || score >= minScore {
		return ""
	}
	return fmt.Sprintf("score %.1f%% (mutants: %d, detected: %d) is below --min-score %s",
		score, scored, detected, strconv.FormatFloat(minScore, 'f', -1, 64))
}

// undetected returns a one-line message for --fail-on-survived if a mutant is undetected: Survived
// or NoCoverage, the mutants that lower the score. It returns an empty string if there is none.
func undetected(rep *runner.Report) string {
	survived, noCoverage := rep.Count(runner.Survived), rep.Count(runner.NoCoverage)
	if survived+noCoverage == 0 {
		return ""
	}
	return fmt.Sprintf("undetected mutants: %d (Survived %d, NoCoverage %d), so --fail-on-survived fails",
		survived+noCoverage, survived, noCoverage)
}

// printWarnings prints the warnings, each from the start of a line. One that lists tests or mutants has more lines,
// which are indented (Report.Warnings).
func printWarnings(w io.Writer, rep *runner.Report) {
	for _, m := range rep.Warnings {
		fmt.Fprintf(w, "warning: %s\n", m)
	}
}

// writeReport writes the results in opts.format. If opts.output is not empty, it writes to that
// file instead of stdout.
func writeReport(ctx context.Context, stdout io.Writer, dir string, opts runOptions, rep *runner.Report) error {
	var buf bytes.Buffer
	switch opts.format {
	case "json":
		if err := report.JSON(&buf, dir, rep, version); err != nil {
			return err
		}
	case "github":
		if err := report.GitHub(&buf, dir, dirFromRoot(ctx, dir), rep); err != nil {
			return err
		}
	case "agent":
		if err := report.Agent(&buf, dir, rep, version, report.AgentOptions{GapKinds: opts.gapKinds, MaxGaps: opts.maxGaps}); err != nil {
			return err
		}
	default:
		if opts.survivors {
			report.TextSurvivors(&buf, dir, rep)
		} else {
			report.Text(&buf, dir, rep)
		}
	}
	if opts.output == "" {
		_, err := stdout.Write(buf.Bytes())
		return err
	}
	if err := writeOutput(opts.output, buf.Bytes()); err != nil {
		return fmt.Errorf("could not write the results: %w", err)
	}
	return nil
}

// The path of the root (--show-toplevel) has its links resolved, so it cannot be compared with a
// dir that goes through a junction or a symlink. --show-prefix returns the position relative to the
// root no matter where the links are.
func dirFromRoot(ctx context.Context, dir string) string {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--show-prefix")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimRight(string(out), "\r\n")
}
