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
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/mutators"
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
		fmt.Fprintln(stdout, version)
		return exitOK
	case "help", "-h", "--help":
		usage(stdout)
		return exitOK
	case "run":
		return runCmd(args[1:], stdout, stderr, runMutation)
	case "cache":
		return cacheCmd(args[1:], stdout, stderr)
	case "init-skill":
		return initSkillCmd(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown subcommand: %s\n\n", args[0])
		usage(stderr)
		return exitError
	}
}

func usage(w io.Writer) {
	fmt.Fprintf(w, `Usage: gomutator <subcommand> [arguments]

Subcommands:
  run [flags] [packages...]     run mutation testing (default: ./...)
  cache <subcommand>            show, prune, or remove the results kept for later runs: dir, info, prune, clean
                                (see gomutator cache --help)
  init-skill [flags]            install Agent Skills that teach coding agents to use gomutator
  version                       print the version
  help                          print this help

Flags for run:
  --cache-dir <dir>    directory where the results are kept for later runs. A relative path is relative to the current
                       directory. The directory is created if needed, with a .gitignore that ignores everything in it, so
                       use one that holds nothing else. If it cannot be written to, the run stops with exit code 1.
                       Any number of checkouts, modules, and runs at the same time can share a directory. A run prints a
                       warning if another one is using it, because both slow each other down.
                       The default is the first of these that applies:
                       - the environment variable %s, in the same way as the flag
                       - in a CI job, .gomutator in the current directory. That is if one of these is set, but not if only
                         CI is, because tools on a developer's machine set it too:
                         %s
                       - in a Git repository, gomutator in the directory that its worktrees share, usually .git/gomutator
                         of the main one. So a new worktree starts with the results of the others. If it cannot be written
                         to, as in some sandboxes, a run prints a notice, saves to .gomutator in the current
                         directory, and only reads the results in the shared directory
                       - .gomutator in the current directory
  --no-cache           ignore the previous results and redo everything. This run's results are still saved,
                       but only at the end. Without this flag, they are saved after each package, so that running the
                       same command again after an interruption continues where it stopped
  --cross-package      evaluate each mutant not only with its own package's tests but also with the tests of the other
                       specified packages that link it (including test-only packages such as e2e)
                       (full mode; same as --cross-package=all). Mutants that survive their own package's tests
                       are also run against the tests of the other packages. On gomutator itself this takes about
                       twice as long as without the flag and reduces NoCoverage from 294 to 205
  --cross-package=uncovered
                       use the tests of other packages only for mutants that their own package's tests do not cover
                       (those that would be NoCoverage without the flag) (fast mode). With --since, this can avoid
                       measuring the coverage of other packages. On gomutator itself this takes about 1.1 times as
                       long as without the flag and detects 46 fewer mutants than full mode
  --no-infection       do not select tests by infection; run every covering test, each one alone (for comparison and
                       troubleshooting). By default, each covering test is first run in record mode, and only the tests
                       that change the value at the mutation site (infect it) and the fast tests are run, each one alone.
                       A mutant that no test infects is Survived if the fast tests pass
                       (reported as "value unchanged while recording"). Either way, Killed means that one of the
                       covering tests fails when run alone (a mutant covered by a test that fails alone even without
                       the mutation, and not detected by the other tests, is also evaluated by running all tests of
                       the package together).
                       Loops that seem endless are not stopped early (see --timeout), because this needs record mode:
                       each of them runs until the time limit.
                       Verdicts that were selected by infection or are marked "hit limit" are not reused in a run with
                       this flag, and Survived from a run with this flag is redone without it. A run with this flag
                       never reports "value unchanged while recording" or "hit limit"
  --since <ref>        evaluate only the mutants that overlap the changes from the common ancestor of ref and HEAD to the
                       working tree (including uncommitted changes and untracked files)
  --include-test-changes
                       with --since, also evaluate the mutants that are covered by a test that has changed, even if the
                       code that they are in has not. This shows whether a change to the tests makes them weaker.
                       A change inside of a Test, Fuzz or Example function counts for that test, and any other one
                       (helpers, TestMain, variables, imports, testdata and embedded files of the tests, packages that
                       only tests import, and added, deleted or renamed files or tests) for all tests of the package.
                       Mutants that a changed test does not reach any more, or whose tests are gone, are only found if
                       the cache has a result from before the change (so not with --no-cache). If a mutant is not
                       detected any more that a changed test detected in an earlier run, a warning on stderr says so.
                       It takes the coverage of the packages with changed tests in every run, so it cannot be used with
                       --dry-run. Error without --since
  --only <key,…>       evaluate only the mutants with these keys, for example to check whether a new test kills a
                       survivor. The key of a mutant is its id in the output of --format json and --format agent.
                       Repeatable. The previous results of the other mutants are kept. Error if no mutant in the
                       packages has the key.
                       With --since, a mutant must also be selected by it (and --include-test-changes): one that is not
                       gives a warning, and it is an error if none is left
  --time-budget <duration>
                       how long the run may take (30s, 5m, ...), builds and coverage measurement included (default: 0, no
                       limit). When the time is up, no other package or mutant is started. What has been started is
                       finished, so the run takes somewhat longer. Results that need no build are still reused. The other
                       mutants are Pending: they do not count toward the score, neither --min-score nor
                       --fail-on-survived looks at them, and a warning on stderr says how many there are.
                       The packages with the fewest mutants are evaluated first, and in each package the mutants with the
                       fastest tests. The verdicts are saved, so running the same command again goes on with the others
                       (not with --no-cache). It has to be enough to build a package and to run its tests a few times, or
                       no run gets to its mutants. It has no effect with --dry-run
  --mutants-per-line <n>
                       evaluate at most n mutants for each line of a file (default: 0, no limit). The same ones are chosen
                       in every run: first by mutator, in the order ROR, COND, AOR, LOR, NOT, ZERO, STMT, then by key.
                       Those that no test can detect (equivalent) come last. The others are Pending: they are not
                       evaluated and do not count toward the score, and their previous results are kept. Mutants
                       ignored by a directive or --skip-calls do not count toward n. It has no effect with --only
  --mutators <name,…>  comma-separated mutators to use (default: all), case-insensitive
                       ROR (comparison operators; for pointers, interfaces and the like, == and != are only swapped),
                       AOR (arithmetic and assignment operators), LOR (logical operators: && and || are swapped),
                       NOT (deletion of !), COND (conditions of if and for), STMT (statement deletion),
                       ZERO (zero return values).
                       Some ROR mutants give the same result as the original in every run, such as
                       len(s) > 0 → len(s) != 0. They are not run and are reported as Survived (equivalent, not run)
  --format <format>    output format (default: text)
                       text   one mutant per line, with the score at the end
                       json   mutation-testing-elements JSON (readable by its HTML viewer)
                       github GitHub Actions annotations (a warning for each undetected mutant)
                       agent  compact JSON for coding agents: the counts, and for each undetected mutant its kind of
                              gap, a hint, the covering tests, and the source of the enclosing function
  --output <path>      write the results to a file in UTF-8 instead of stdout (> in PowerShell 5.1 writes UTF-16)
  --min-score <n>      exit with code 2 after writing the results if the score (0 to 100) is below this value
                       (default: 0, which never fails). With --since, --only or --mutators,
                       the score of the mutants evaluated in this run is used. Nothing is checked if there are no mutants
  --fail-on-survived   exit with code 2 after writing the results if any mutant evaluated in this run is undetected
                       (Survived, including equivalent ones that are not run, or NoCoverage). Timeout counts as
                       detected; CompileError and Ignored do not count. Never fails with --dry-run
  --timeout <duration> limit for one launch of a test binary (30s, 2m, ...). Exceeding it is Timeout (counted as detected).
                       Tests are launched one at a time, so a single mutant can wait once per test it runs
                       (default: decided per launch. A launch that runs one test gets 3 times the longer of the time
                       measured for that test during coverage measurement and the time it took to run alone in the
                       instrumented binary with no mutant active (for the package's own tests, capped at the time T of
                       all tests with no mutant active), plus 5 seconds.
                       A launch that runs all tests of a package together gets 3 × T + 5 seconds).
                       A launch of one test can become Timeout before its limit, if the mutation seems to make a loop
                       endless: it evaluated the mutation site more than 100 times as often as without the mutation, and
                       more than 10000 times, and has run for at least 3 times the time of the test and 1/16 of the
                       limit (about 0.3 seconds for a fast test). It is marked "hit limit" in the results. If the loop
                       would end, use a --timeout of more than 16 times the time that it needs, or --no-infection,
                       which gives it all of the limit.
                       A mutant that timed out last time, also by the hit limit, is redone if this run's limit is longer
  --parallel <n>       number of test binaries to run at once, both for mutants and for coverage measurement
                       (default: the number of CPUs, up to %d; %d on this machine). Packages are processed one by one.
                       Too many slow the tests down, and mutants that would finish can exceed the limit and become Timeout.
                       Tests that use the same port or file make each other fail, so a test that fails is run again with
                       nothing else running, and only a failure that happens again counts as Killed
  --dry-run            only list the mutants to evaluate and their counts per mutator and per package
                       (builds and tests nothing, and does not read or write previous results). Filters such as --since
                       and --only still apply, and mutants that --mutants-per-line leaves out are marked and not counted
                       as mutants to evaluate. --format github is not available (the json status is Pending; agent only
                       counts the mutants, because none is known to be undetected)
  --no-progress        do not print progress to stderr. By default, if stderr is a terminal, one line is rewritten every
                       second; otherwise (CI logs and so on, or when the CI environment variable is set or TERM=dumb),
                       nothing is printed for the first 30 seconds, and after that one line starting with
                       "gomutator progress: " is printed when work on a package starts and every 30 seconds
  --exclude-files <pattern,…>
                       create no mutants in matching files (they do not appear in the results; text and github print the
                       number of excluded files in one line at the end). Repeatable. A pattern without / is matched
                       against the file name (*_gen.go), and one with / against the path relative to the current
                       directory (internal/legacy/, cmd/**/main.go). ** matches zero or more directories, and a trailing
                       / matches everything below. A pattern that matches no file produces a warning
  --skip-calls <pattern,…>
                       functions whose call-only statements STMT does not evaluate (they are reported as Ignored).
                       Repeatable. A statement whose receiver or argument expressions contain a function call (other than
                       type conversions, len and the like), a channel receive, or a function literal is evaluated even if
                       it matches. Write a package path (log/slog) or <package path>.<name> (log.Print*,
                       log.Logger.Print*; methods are <Type>.<Method>). Names can use wildcards such as *
                       (* does not match .). A pattern that matches no statement produces a warning.
                       default is the default list, and none skips nothing. To also skip output to stdout, write
                       default,fmt.Print*. If omitted, default is used:
%s

Source directives that ignore mutants (ignored mutants are not evaluated; they are reported as Ignored with the reason and do not count toward the score):
  //gomutator:ignore <mutator,…|all> <reason>
                       At the end of a line, ignores the mutants of that line (and the STMT mutants of statements that
                       start or end there). In the doc comment of a function (a top-level declaration), ignores the whole
                       declaration. On a line of its own, ignores the next line (and all of any statement that starts
                       there). A statement includes all its lines, but if, for, case and the like stop before the body,
                       and the bodies of function literals are excluded.
                       Separate mutators with commas, as in ROR,STMT. A single replacement (the right-hand side of → in
                       the results) can be selected, as in ROR:<= or COND:true, and the original too, as in AOR:-→+
                       (ROR, AOR and LOR; ROR:==→* selects every replacement of ==)
  //gomutator:file-ignore <mutator,…|all> <reason>
                       ignores the mutants of the whole file

Flags for init-skill (it writes gomutator/SKILL.md and mutation-test-loop/SKILL.md):
  --dir <dir>          directory of the skills (default: %s)
  --force              overwrite installed skills that differ from those of this version. Without it, nothing is
                       written if there are any, and the exit code is 1

Exit codes:
  0  success; every quality gate passed
  1  usage, configuration, or tool error
  2  a quality gate failed (--min-score, --fail-on-survived); the results are written first
  4  the tests of a target package fail with no mutant active; fix them first
`, cache.EnvDir, strings.Join(ciVars, ", "), runner.MaxDefaultParallel, runner.DefaultParallel(runtime.NumCPU()), wrapList(mutators.DefaultSkipCalls, 23, 72), defaultSkillDir)
}

// wrapList joins items with commas and wraps them so that no line exceeds width characters. Each
// line is indented by indent spaces (no newline is added after the last line).
func wrapList(items []string, indent, width int) string {
	pad := strings.Repeat(" ", indent)
	var lines []string
	line := ""
	for i, item := range items {
		if i < len(items)-1 {
			item += ","
		}
		if line != "" && indent+len(line)+len(item) > width {
			lines = append(lines, pad+line)
			line = ""
		}
		line += item
	}
	return strings.Join(append(lines, pad+line), "\n")
}

// formats are the formats accepted by --format.
var formats = []string{"text", "json", "github", "agent"}

// runOptions holds the arguments of the run subcommand.
type runOptions struct {
	patterns  []string
	cacheDir  string // --cache-dir as written; empty if omitted
	noCache   bool
	cross     bool // --cross-package
	uncovered bool // --cross-package=uncovered (fast mode)
	noInf     bool // --no-infection
	since     string
	testDiff  bool          // --include-test-changes
	only      []string      // --only keys (split at commas, in the order written)
	mutators  []string      // nil means all
	format    string        // one of formats
	output    string        // empty means stdout
	minScore  float64       // 0 to 100; exit with code 2 if the score is below this (never with 0)
	timeout   time.Duration // limit for one launch of a test binary; 0 means it is decided per launch from the times of the tests it runs
	budget    time.Duration // --time-budget; 0 means no limit
	perLine   int           // --mutants-per-line; 0 means no limit
	parallel  int           // number of test binaries to run at once; 0 means runner.DefaultParallel
	dryRun    bool          // only list the mutants without evaluating them
	noProg    bool          // --no-progress (print no progress)
	failSurv  bool          // --fail-on-survived; exit with code 2 if a mutant is undetected
	// excludeFiles holds the --exclude-files patterns (split at commas, in the order written).
	excludeFiles []string
	// skipCalls is --skip-calls expanded by mutators.ExpandSkipCalls. If the flag is omitted, it is
	// the default list.
	skipCalls []string
}

// parseRunArgs parses the arguments of run. It does not use the flag package, so that the error
// messages are worded by gomutator itself. Flags can be written as either -name or --name, and
// values as either "--since ref" or "--since=ref".
func parseRunArgs(args []string) (runOptions, error) {
	o := runOptions{format: "text"}
	var skipCalls []string // --skip-calls values before expansion; nil if omitted
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			o.patterns = append(o.patterns, a)
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		// takeValue reads the value of a flag. For "--name value" it consumes the next argument. An
		// empty value and a value starting with - (the next flag mistaken for a value) are errors.
		takeValue := func(example string) error {
			if !hasValue {
				if i+1 >= len(args) {
					return fmt.Errorf("--%s requires a value (for example: --%s %s)", name, name, example)
				}
				i++
				value = args[i]
			}
			if value == "" || strings.HasPrefix(value, "-") {
				return fmt.Errorf("invalid value for --%s: %q", name, value)
			}
			return nil
		}
		switch name {
		case "cache-dir":
			if err := takeValue("../gomutator-cache"); err != nil {
				return o, err
			}
			o.cacheDir = value
		case "no-cache":
			if hasValue {
				return o, fmt.Errorf("--no-cache takes no value: %s", a)
			}
			o.noCache = true
		case "cross-package":
			// Values are accepted only in the forms "--cross-package=uncovered" (fast mode) and
			// "--cross-package=all" (full mode, the same as without a value). "--cross-package all"
			// is an error that points to the = form, instead of silently taking all as a pattern.
			// Conflicting modes (--cross-package=uncovered together with --cross-package) are also
			// an error.
			if hasValue && value != "all" && value != "uncovered" {
				return o, fmt.Errorf("--cross-package accepts only all or uncovered (all if omitted): %s", a)
			}
			if !hasValue && i+1 < len(args) && (args[i+1] == "all" || args[i+1] == "uncovered") {
				return o, fmt.Errorf("write the mode as --cross-package=%s (in --cross-package %s, %s is taken as a package pattern)",
					args[i+1], args[i+1], args[i+1])
			}
			uncovered := hasValue && value == "uncovered"
			if o.cross && o.uncovered != uncovered {
				return o, fmt.Errorf("--cross-package is given with two different modes (all and uncovered); use only one")
			}
			o.cross, o.uncovered = true, uncovered
		case "no-infection":
			if hasValue {
				return o, fmt.Errorf("--no-infection takes no value: %s", a)
			}
			o.noInf = true
		case "no-progress":
			if hasValue {
				return o, fmt.Errorf("--no-progress takes no value: %s", a)
			}
			o.noProg = true
		case "fail-on-survived":
			if hasValue {
				return o, fmt.Errorf("--fail-on-survived takes no value: %s", a)
			}
			o.failSurv = true
		case "dry-run":
			if hasValue {
				return o, fmt.Errorf("--dry-run takes no value: %s", a)
			}
			o.dryRun = true
		case "since":
			if err := takeValue("main"); err != nil {
				return o, err
			}
			o.since = value
		case "include-test-changes":
			if hasValue {
				return o, fmt.Errorf("--include-test-changes takes no value: %s", a)
			}
			o.testDiff = true
		case "only":
			if err := takeValue("0123456789abcdef0123456789abcdef"); err != nil {
				return o, err
			}
			for _, k := range strings.Split(value, ",") {
				if k = strings.TrimSpace(k); k == "" {
					return o, fmt.Errorf("--only: empty key in %q", value)
				}
				o.only = append(o.only, k)
			}
		case "mutators":
			if err := takeValue("ROR,AOR"); err != nil {
				return o, err
			}
			names, err := mutators.Select(strings.Split(value, ","))
			if err != nil {
				return o, fmt.Errorf("--mutators: %w", err)
			}
			o.mutators = names
		case "exclude-files":
			if err := takeValue("'*_gen.go,internal/legacy/'"); err != nil {
				return o, err
			}
			for _, p := range strings.Split(value, ",") {
				o.excludeFiles = append(o.excludeFiles, strings.TrimSpace(p)) // the space in "a.go, b.go"
			}
		case "skip-calls":
			if err := takeValue("default,example.com/metrics.Inc"); err != nil {
				return o, err
			}
			for _, p := range strings.Split(value, ",") {
				skipCalls = append(skipCalls, strings.TrimSpace(p)) // the space in "default, example.com/obs.Inc"
			}
		case "format":
			if err := takeValue("json"); err != nil {
				return o, err
			}
			if !slices.Contains(formats, value) {
				return o, fmt.Errorf("--format: unknown format: %q (choose from %s)", value, strings.Join(formats, ", "))
			}
			o.format = value
		case "output":
			if err := takeValue("report.json"); err != nil {
				return o, err
			}
			o.output = value
		case "min-score":
			if err := takeValue("80"); err != nil {
				return o, err
			}
			v, err := strconv.ParseFloat(value, 64)
			// ParseFloat also accepts NaN and Inf, so the range comparison rejects them.
			if err != nil || !(v >= 0 && v <= 100) {
				return o, fmt.Errorf("--min-score must be a number from 0 to 100: %q", value)
			}
			o.minScore = v
		case "timeout":
			if err := takeValue("30s"); err != nil {
				return o, err
			}
			d, err := time.ParseDuration(value)
			if err != nil || d <= 0 {
				return o, fmt.Errorf("--timeout must be a positive duration with a unit, such as 30s or 2m: %q", value)
			}
			o.timeout = d
		case "time-budget":
			// Let a negative value through, so that the message says what is allowed.
			if err := takeValue("5m"); err != nil && value == "" {
				return o, err
			}
			d, err := time.ParseDuration(value)
			if err != nil || d < 0 {
				return o, fmt.Errorf("--time-budget must be a duration with a unit, such as 30s or 5m, or 0 for no limit: %q", value)
			}
			o.budget = d
		case "mutants-per-line":
			if err := takeValue("2"); err != nil && value == "" {
				return o, err
			}
			n, err := strconv.Atoi(value)
			if err != nil || n < 0 {
				return o, fmt.Errorf("--mutants-per-line must be an integer of 1 or more, or 0 for no limit: %q", value)
			}
			o.perLine = n
		case "parallel":
			if err := takeValue("4"); err != nil {
				return o, err
			}
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 {
				return o, fmt.Errorf("--parallel must be an integer of 1 or more: %q", value)
			}
			o.parallel = n
		default:
			return o, fmt.Errorf("unknown flag: %s", a)
		}
	}
	if skipCalls == nil {
		skipCalls = []string{mutators.SkipCallsDefault}
	}
	calls, err := mutators.ExpandSkipCalls(skipCalls)
	if err != nil {
		return o, fmt.Errorf("--skip-calls: %w", err)
	}
	o.skipCalls = calls
	if o.testDiff && o.since == "" {
		return o, errors.New("--include-test-changes requires --since (for example: --since main --include-test-changes)")
	}
	if o.testDiff && o.dryRun {
		return o, errors.New("--include-test-changes cannot be used with --dry-run, because finding the mutants that the changed tests cover takes a coverage measurement")
	}
	if o.dryRun && o.format == "github" {
		// Annotations are for undetected mutants, so they cannot be attached to a list that has not
		// been evaluated.
		return o, fmt.Errorf("--dry-run cannot be used with --format github (use text, json or agent)")
	}
	return o, nil
}

// runCmd is the run subcommand. Packages are resolved relative to the current directory.
func runCmd(args []string, stdout, stderr io.Writer, runMutation mutationRunner) int {
	opts, err := parseRunArgs(args)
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
	l, err := locateCache(dir, opts.cacheDir, writable)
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

// printWarnings prints one warning per line.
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
		if err := report.Agent(&buf, dir, rep, version); err != nil {
			return err
		}
	default:
		report.Text(&buf, dir, rep)
	}
	if opts.output == "" {
		_, err := stdout.Write(buf.Bytes())
		return err
	}
	if err := os.WriteFile(opts.output, buf.Bytes(), 0o644); err != nil {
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
