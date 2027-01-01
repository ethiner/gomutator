package main

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/mutators"
	"github.com/ethiner/gomutator/internal/report"
	"github.com/ethiner/gomutator/internal/runner"
)

// formats are the formats accepted by --format.
var formats = []string{"text", "json", "github", "agent"}

// runOptions holds the arguments of the run subcommand.
type runOptions struct {
	patterns  []string
	config    configFlags
	cacheDir  string       // --cache-dir as written; empty if omitted
	cacheConf cacheSetting // cache-dir of the configuration file
	noCache   bool
	cross     bool // --cross-package
	uncovered bool // --cross-package=uncovered (fast mode)
	noInf     bool // --no-infection
	isolate   bool // --isolate-tests
	since     string
	testDiff  bool          // --include-test-changes
	only      []string      // --only keys (split at commas, in the order written)
	mutators  []string      // nil means all
	format    string        // one of formats
	output    string        // empty means stdout
	survivors bool          // --survivors-only; list only the undetected mutants (text)
	gapKinds  []string      // --gap-kind, some of report.GapKinds (agent); nil means report.DefaultGapKinds
	maxGaps   int           // --max-gaps (agent); 0 means no limit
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
	// skipCallArgs holds the --skip-calls values (split at commas); nil if omitted. skipCalls is what
	// mutators.ExpandSkipCalls makes of them. If the flag is omitted, it is the default list.
	skipCallArgs, skipCalls []string
}

// defaultRunOptions returns the options of a run without flags and configuration file.
func defaultRunOptions() runOptions { return runOptions{format: "text"} }

// parseRunFlags parses the arguments of run. given has the names of the flags in them, which the configuration file
// does not change (configFile.merge). Afterwards, finish has to be called. The error is errHelp if they ask for the
// help.
func parseRunFlags(args []string) (o runOptions, given map[string]bool, err error) {
	o, given = defaultRunOptions(), map[string]bool{}
	flags := slices.Clone(runFlags)
	for i := range flags {
		name, set := flags[i].name, flags[i].set
		flags[i].set = func(o *runOptions, value string) error {
			given[name] = true
			return set(o, value)
		}
	}
	err = parseFlags(flags, args, &o, func(pattern string) error {
		o.patterns = append(o.patterns, pattern)
		return nil
	})
	return o, given, err
}

// expandSkipCalls sets skipCalls.
func (o *runOptions) expandSkipCalls() (err error) {
	calls := o.skipCallArgs
	if calls == nil {
		calls = []string{mutators.SkipCallsDefault}
	}
	if o.skipCalls, err = mutators.ExpandSkipCalls(calls); err != nil {
		return fmt.Errorf("--skip-calls: %w", err)
	}
	return nil
}

// finish does what is only possible when all flags and the configuration file are known: it expands skipCallArgs,
// and checks the flags that depend on each other.
func (o *runOptions) finish() error {
	if err := o.expandSkipCalls(); err != nil {
		return err
	}
	switch {
	case o.testDiff && o.since == "":
		return errors.New("--include-test-changes requires --since (for example: --since main --include-test-changes)")
	case o.testDiff && o.dryRun:
		return errors.New("--include-test-changes cannot be used with --dry-run, because finding the mutants that the changed tests cover takes a coverage measurement")
	case o.dryRun && o.format == "github":
		// Annotations are for undetected mutants, so they cannot be attached to a list that has not
		// been evaluated.
		return errors.New("--dry-run cannot be used with --format github (use text, json or agent)")
	case o.survivors && o.format != "text":
		return fmt.Errorf("--survivors-only cannot be used with --format %s (only with text; github and agent always list only the undetected mutants)", o.format)
	case o.survivors && o.dryRun:
		return errors.New("--survivors-only cannot be used with --dry-run, which evaluates no mutants, so none is known to be undetected")
	}
	for _, f := range []struct {
		name  string
		given bool
	}{{"--gap-kind", o.gapKinds != nil}, {"--max-gaps", o.maxGaps != 0}} {
		switch {
		case f.given && o.format != "agent":
			return fmt.Errorf("%s cannot be used with --format %s (only with agent)", f.name, o.format)
		case f.given && o.dryRun:
			return fmt.Errorf("%s cannot be used with --dry-run, which evaluates no mutants, so there are no gaps to list", f.name)
		}
	}
	return nil
}

// splitList returns the items of the value of a listFlag. They are trimmed because of the space in "a.go, b.go".
func splitList(value string) []string {
	items := strings.Split(value, ",")
	for i, item := range items {
		items[i] = strings.TrimSpace(item)
	}
	return items
}

// setBool returns a set function for a boolFlag that is stored in the field that field returns.
func setBool[T any](field func(o *T) *bool) func(o *T, value string) error {
	return func(o *T, value string) error {
		*field(o) = value == flagOn
		return nil
	}
}

// runFlags are the flags of the run subcommand, by section of the help.
var runFlags = []flagDef[runOptions]{
	{
		name: "since", example: "main", perRun: true,
		set: func(o *runOptions, value string) error {
			o.since = value
			return nil
		},
		section: "Which mutants to evaluate", arg: "<ref>", key: true,
		summary: "evaluate only the mutants that overlap the changes since the common ancestor of ref and HEAD",
		details: `The changes are those up to the working tree, including uncommitted changes and untracked files`,
	},
	{
		name: "include-test-changes", kind: boolFlag, perRun: true,
		set:     setBool(func(o *runOptions) *bool { return &o.testDiff }),
		summary: "with --since, also evaluate the mutants that are covered by a test that has changed",
		details: `This is so even if the code that they are in has not changed. It shows whether a change to the tests makes them weaker.
A change inside of a Test, Fuzz or Example function counts for that test, and any other one (helpers, TestMain, variables, imports, testdata and embedded files of the tests, packages that only tests import, and added, deleted or renamed files or tests) for all tests of the package.
Mutants that a changed test does not reach any more, or whose tests are gone, are only found if the cache has a result from before the change (so not with --no-cache). If a mutant is not detected any more that a changed test detected in an earlier run, a warning on stderr says so.
It takes the coverage of the packages with changed tests in every run, so it cannot be used with --dry-run. Error without --since`,
	},
	{
		name: "only", kind: listFlag, example: "0123456789abcdef0123456789abcdef", perRun: true,
		set: func(o *runOptions, value string) error {
			for _, k := range splitList(value) {
				if k == "" {
					return fmt.Errorf("--only: empty key in %q", value)
				}
				o.only = append(o.only, k)
			}
			return nil
		},
		arg:     "<key,…>",
		summary: "evaluate only the mutants with these keys",
		details: `For example, this checks whether a new test kills a survivor. The key of a mutant is its id in the output of --format json and --format agent. Repeatable. The previous results of the other mutants are kept. Error if no mutant in the packages has the key.
With --since, a mutant must also be selected by it (and --include-test-changes): one that is not gives a warning, and it is an error if none is left`,
	},
	{
		name: "mutators", kind: listFlag, example: "ROR,AOR",
		set: func(o *runOptions, value string) error {
			names, err := mutators.Select(strings.Split(value, ","))
			if err != nil {
				return fmt.Errorf("--mutators: %w", err)
			}
			o.mutators = names
			return nil
		},
		arg:     "<name,…>",
		summary: "comma-separated mutators to use (default: all), case-insensitive",
		details: `They are:
ROR   	comparison operators; for pointers, interfaces and the like, == and != are only swapped
AOR   	arithmetic and assignment operators
LOR   	logical operators: && and || are swapped
NOT   	deletion of !
COND  	conditions of if and for
STMT  	statement deletion
ZERO  	zero return values
Some ROR and COND mutants behave like the original in every run, such as len(s) > 0 → len(s) != 0. They are not run and are reported as Survived (equivalent, not run)`,
	},
	{
		name: "exclude-files", kind: listFlag, example: "'*_gen.go,internal/legacy/'",
		set: func(o *runOptions, value string) error {
			o.excludeFiles = append(o.excludeFiles, splitList(value)...)
			return nil
		},
		fromConfig: func(o *runOptions, c *configFile, items []string) error {
			for _, item := range items {
				if err := runner.CheckExclude(runner.ExcludeBelow(c.dir, item)); err != nil {
					return err
				}
				o.excludeFiles = append(o.excludeFiles, c.filePattern(item))
			}
			return nil
		},
		arg:     "<pattern,…>",
		summary: "create no mutants in matching files",
		details: `They do not appear in the results; text and github print the number of excluded files in one line at the end. Repeatable. A pattern without / is matched against the file name (*_gen.go), and one with / against the path relative to the current directory (internal/legacy/, cmd/**/main.go). ** matches zero or more directories, and a trailing / matches everything below. A pattern that matches no file produces a warning`,
	},
	{
		name: "skip-calls", kind: listFlag, example: "default,example.com/metrics.Inc",
		set: func(o *runOptions, value string) error {
			o.skipCallArgs = append(o.skipCallArgs, splitList(value)...)
			return nil
		},
		arg:     "<pattern,…>",
		summary: "functions whose call-only statements STMT does not evaluate",
		details: `They are reported as Ignored. Repeatable. A statement whose receiver or argument expressions contain a function call (other than type conversions, len and the like), a channel receive, or a function literal is evaluated even if it matches. Write a package path (log/slog) or <package path>.<name> (log.Print*, log.Logger.Print*; methods are <Type>.<Method>). Names can use wildcards such as * (* does not match .). A pattern that matches no statement produces a warning.
default is the default list, and none skips nothing. To also skip output to stdout, write default,fmt.Print*. If omitted, default is used:
` + wrapList(mutators.DefaultSkipCalls, 0, 49),
	},
	{
		name: "mutants-per-line", example: "2", dash: true, number: integer,
		set: func(o *runOptions, value string) error {
			n, err := strconv.Atoi(value)
			if err != nil || n < 0 {
				return fmt.Errorf("--mutants-per-line must be an integer of 1 or more, or 0 for no limit: %q", value)
			}
			o.perLine = n
			return nil
		},
		arg:     "<n>",
		summary: "evaluate at most n mutants for each line of a file (default: 0, no limit)",
		details: `The same ones are chosen in every run: first by mutator, in the order ROR, COND, AOR, LOR, NOT, ZERO, STMT, then by key. Those that no test can detect (equivalent) come last. The others are Pending: they are not evaluated and do not count toward the score, and their previous results are kept. Mutants ignored by a directive or --skip-calls do not count toward n. It has no effect with --only`,
	},
	{
		name: "dry-run", kind: boolFlag, perRun: true,
		set: setBool(func(o *runOptions) *bool { return &o.dryRun }),
		key: true,
		// Short, because it is also in the short help.
		summary: "only list the mutants to evaluate and their counts per mutator and per package",
		details: `It builds and tests nothing, and does not read or write previous results. Filters such as --since and --only still apply, and mutants that --mutants-per-line leaves out are marked and not counted as mutants to evaluate. --format github is not available (the json status is Pending; agent only counts the mutants, because none is known to be undetected)`,
	},
	{
		name: "cross-package", kind: modeFlag, modes: []string{"all", "uncovered"},
		set: func(o *runOptions, value string) error {
			if value == flagOff {
				o.cross, o.uncovered = false, false
				return nil
			}
			uncovered := value == "uncovered"
			if o.cross && o.uncovered != uncovered {
				return errors.New("--cross-package is given with two different modes (all and uncovered); use only one")
			}
			o.cross, o.uncovered = true, uncovered
			return nil
		},
		section: "How to evaluate them", arg: "[=<mode>]",
		summary: "also use the tests of the other specified packages that link the package of a mutant",
		details: `This includes test-only packages such as e2e. By default, a mutant is evaluated only with its own package's tests. The modes are:
all        	the default of the flag (full mode). Mutants that survive their own package's tests are also run against the tests of the other packages. On gomutator itself this takes about twice as long as without the flag and reduces NoCoverage from 294 to 205
uncovered  	use the tests of other packages only for mutants that their own package's tests do not cover (those that would be NoCoverage without the flag) (fast mode). With --since, this can avoid measuring the coverage of other packages. On gomutator itself this takes about 1.1 times as long as without the flag and detects 46 fewer mutants than full mode`,
	},
	{
		name: "no-infection", kind: boolFlag,
		set:     setBool(func(o *runOptions) *bool { return &o.noInf }),
		summary: "do not select tests by infection; run every covering test",
		details: `This is for comparison and troubleshooting. By default, each covering test is first run in record mode, and only the tests that change the value at the mutation site (infect it) and the fast tests are run. A mutant that no test infects is Survived if the fast tests pass (reported as "value unchanged while recording"). Either way, Killed means that one of the covering tests fails when run alone (a mutant covered by a test that fails alone even without the mutation, and not detected by the other tests, is also evaluated by running all tests of the package together).
Loops that seem endless are not stopped early (see --timeout), because this needs record mode: each of them runs until the time limit.
Verdicts that were selected by infection or are marked "hit limit" are not reused in a run with this flag, and Survived from a run with this flag is redone without it. A run with this flag never reports "value unchanged while recording" or "hit limit"`,
	},
	{
		name: "isolate-tests", kind: boolFlag,
		set:     setBool(func(o *runOptions) *bool { return &o.isolate }),
		summary: "run each test of a mutant in a process of its own, never several in one",
		details: `By default, the tests of a mutant are first run several in one process: the fastest ones in the first, and the slow ones in the last. If one of these fails or exceeds the limit, the tests in question are run again alone, and only this counts, so Killed and Timeout mean the same with and without this flag. The flag makes a difference in two cases:
A test can pass only because of what another one has done before in the same process. Without the flag, a mutant that it detects alone can then be Survived.
A test can also fail only because of that. This never counts, but without the flag, a warning names the mutants with which it happens, because go test may detect them.
With the flag, a run usually takes longer, above all if the package has many short tests or a slow TestMain. The results of runs with and without it are kept apart, so neither reuses those of the other`,
	},
	{
		name: "time-budget", example: "5m", dash: true,
		set: func(o *runOptions, value string) error {
			d, err := time.ParseDuration(value)
			if err != nil || d < 0 {
				return fmt.Errorf("--time-budget must be a duration with a unit, such as 30s or 5m, or 0 for no limit: %q", value)
			}
			o.budget = d
			return nil
		},
		arg: "<duration>", key: true,
		summary: "how long the run may take (30s, 5m, ...), builds included (default: 0, no limit)",
		details: `When the time is up, no other package or mutant is started. What has been started is finished, so the run takes somewhat longer. Results that need no build are still reused. The other mutants are Pending: they do not count toward the score, neither --min-score nor --fail-on-survived looks at them, and a warning on stderr says how many there are.
The packages with the fewest mutants are evaluated first, and in each package the mutants with the fastest tests. The verdicts are saved, so running the same command again goes on with the others (not with --no-cache). It has to be enough to build a package, to measure its coverage, and to run its tests a few times, or no run gets to its mutants. It has no effect with --dry-run`,
	},
	{
		name: "timeout", example: "30s",
		set: func(o *runOptions, value string) error {
			d, err := time.ParseDuration(value)
			if err != nil || d <= 0 {
				return fmt.Errorf("--timeout must be a positive duration with a unit, such as 30s or 2m: %q", value)
			}
			o.timeout = d
			return nil
		},
		arg:     "<duration>",
		summary: "limit for one launch of a test binary (30s, 2m, ...; default: decided per launch)",
		details: `Exceeding it is Timeout (counted as detected). A single mutant can wait once per test it runs, and once or twice more for tests that run together.
By default, a launch that runs one test gets 3 times the longer of the time measured for that test during coverage measurement and the time it took to run alone in the instrumented binary with no mutant active (for the package's own tests, capped at the time T of all tests with no mutant active), plus 5 seconds. A launch that runs all tests of a package together gets 3 × T + 5 seconds, and one that runs several tests (see --isolate-tests) 3 times the sum of their times plus 5 seconds, but with --timeout at most that time per test. Only the limits of launches with one test or all tests decide a verdict.
A launch of one test can become Timeout before its limit, if the mutation seems to make a loop endless: it evaluated the mutation site more than 100 times as often as without the mutation, and more than 10000 times, and has run for at least 3 times the time of the test and 1/16 of the limit (about 0.3 seconds for a fast test). It is then run again with nothing else running and for at least 2 seconds, and only if it does the same, this counts. It is marked "hit limit" in the results. If the loop would end, use a --timeout of more than 16 times the time that it needs, or --no-infection, which gives it all of the limit.
A mutant that timed out last time, also by the hit limit, is redone if this run's limit is longer`,
	},
	{
		name: "parallel", example: "4", number: integer,
		set: func(o *runOptions, value string) error {
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 {
				return fmt.Errorf("--parallel must be an integer of 1 or more: %q", value)
			}
			o.parallel = n
			return nil
		},
		arg: "<n>", key: true,
		summary: fmt.Sprintf("test binaries to run at once (default: the number of CPUs, up to %d; %d on this machine)",
			runner.MaxDefaultParallel, runner.DefaultParallel(runtime.NumCPU())),
		details: `This is both for mutants and for coverage measurement. Packages are processed one by one. Too many slow the tests down, and mutants that would finish can exceed the limit and become Timeout. Tests that use the same port or file make each other fail, so a test that fails is run again with nothing else running, and only a failure that happens again counts as Killed`,
	},
	{
		name: "format", example: "json",
		set: func(o *runOptions, value string) error {
			if !slices.Contains(formats, value) {
				return fmt.Errorf("--format: unknown format: %q (choose from %s)", value, strings.Join(formats, ", "))
			}
			o.format = value
			return nil
		},
		section: "Output", arg: "<format>", key: true,
		summary: "output format: " + strings.Join(formats, ", ") + " (default: text)",
		details: `The formats are:
text    	one mutant per line, with the score at the end
json    	mutation-testing-elements JSON (readable by its HTML viewer)
github  	GitHub Actions annotations (a warning for each undetected mutant)
agent   	compact JSON for coding agents: the counts, and for each undetected mutant its kind of gap, a hint, the covering tests, and the function that it is in. The source of each function is there once, in functions. See also --gap-kind and --max-gaps`,
	},
	{
		name: "output", example: "report.json", perRun: true,
		set: func(o *runOptions, value string) error {
			o.output = value
			return nil
		},
		arg:     "<path>",
		summary: "write the results to a file in UTF-8 instead of stdout",
		details: `With > instead, PowerShell 5.1 would write UTF-16. The directory has to exist. Whether the file can be written is checked before anything is run, and an existing file is replaced when the results are complete`,
	},
	{
		name: "survivors-only", kind: boolFlag,
		set:     setBool(func(o *runOptions) *bool { return &o.survivors }),
		summary: "list only the undetected mutants (Survived and NoCoverage)",
		details: `The lines with the counts and the score are the same as without the flag. Only for --format text, and not with --dry-run`,
	},
	{
		name: "gap-kind", kind: listFlag, example: "not_detected,not_infected",
		set: func(o *runOptions, value string) error {
			kinds := splitList(value)
			for _, k := range kinds {
				if !slices.Contains(report.GapKinds, k) {
					return fmt.Errorf("--gap-kind: unknown kind of gap: %q (choose from %s)", k, strings.Join(report.GapKinds, ", "))
				}
			}
			o.gapKinds = kinds
			return nil
		},
		arg:     "<kind,…>",
		summary: "with --format agent, list only the gaps of these kinds (default: all but equivalent)",
		details: `They are:
not_detected  	tests run the code, but none fails
not_infected  	tests run the code, but none changes the value there
not_reached   	no test runs the code
equivalent    	no test can detect the mutant. The summary has the number of these in any case
The counts of the mutants, the score, and the quality gates are the same as without the flag. Not with --dry-run`,
	},
	{
		name: "max-gaps", example: "20", dash: true, number: integer,
		set: func(o *runOptions, value string) error {
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 {
				return fmt.Errorf("--max-gaps must be an integer of 1 or more: %q", value)
			}
			o.maxGaps = n
			return nil
		},
		arg:     "<n>",
		summary: "with --format agent, list at most n gaps (default: no limit)",
		details: `Functions are not split: the list ends before the first one whose gaps do not all fit. Only if the first function alone has more than n gaps, all of these are listed. Functions with a gap of the kind not_detected come first, then those with not_infected, not_reached, and equivalent, each by file and line. In the summary, gapsShown is the number of gaps in the list, and gapsTotal is what it would be without the flag.
The counts of the mutants, the score, and the quality gates are the same as without the flag. Not with --dry-run`,
	},
	{
		name: "no-progress", kind: boolFlag,
		set:     setBool(func(o *runOptions) *bool { return &o.noProg }),
		summary: "do not print progress to stderr",
		details: `By default, if stderr is a terminal, one line is rewritten every second; otherwise (CI logs and so on, or when the CI environment variable is set or TERM=dumb), nothing is printed for the first 30 seconds, and after that one line starting with "gomutator progress: " is printed when work on a package starts and every 30 seconds`,
	},
	{
		name: "min-score", example: "80", number: decimal,
		set: func(o *runOptions, value string) error {
			v, err := strconv.ParseFloat(value, 64)
			// ParseFloat also accepts NaN and Inf, so the range comparison rejects them.
			if err != nil || !(v >= 0 && v <= 100) {
				return fmt.Errorf("--min-score must be a number from 0 to 100: %q", value)
			}
			o.minScore = v
			return nil
		},
		section: "Quality gates", arg: "<n>", key: true,
		summary: "exit with code 2 after writing the results if the score (0 to 100) is below n",
		details: `The default is 0, which never fails. With --since, --only or --mutators, the score of the mutants evaluated in this run is used. Nothing is checked if there are no mutants`,
	},
	{
		name: "fail-on-survived", kind: boolFlag,
		set:     setBool(func(o *runOptions) *bool { return &o.failSurv }),
		key:     true,
		summary: "exit with code 2 after writing the results if any mutant is undetected",
		details: `This is about the mutants evaluated in this run. Undetected means Survived, including equivalent ones that are not run, or NoCoverage. Timeout counts as detected; CompileError and Ignored do not count. Never fails with --dry-run`,
	},
	{
		name: "cache-dir", example: cacheDirExample,
		set: func(o *runOptions, value string) error {
			o.cacheDir = value
			return nil
		},
		fromConfig: func(o *runOptions, c *configFile, items []string) (err error) {
			o.cacheConf, err = c.cacheSetting(items[0])
			return err
		},
		section: "Results of earlier runs", arg: "<dir>",
		summary: "directory where the results are kept for later runs",
		details: `A relative path is relative to the current directory. The directory is created if needed, with a .gitignore that ignores everything in it, so use one that holds nothing else. If it cannot be written to, the run stops with exit code 1. Any number of checkouts, modules, and runs at the same time can share a directory. A run prints a warning if another one is using it, because both slow each other down.
The default is the first of these that applies:
- 	the environment variable ` + cache.EnvDir + `, in the same way as the flag
- 	cache-dir in the configuration file, where a relative path is relative to the directory of that file
- 	in a CI job, .gomutator in the current directory. That is if one of these is set, but not if only CI is, because tools on a developer's machine set it too: ` + strings.Join(ciVars, ", ") + `
- 	in a Git repository, gomutator in the directory that its worktrees share, usually .git/gomutator of the main one. So a new worktree starts with the results of the others. If it cannot be written to, as in some sandboxes, a run prints a notice, saves to .gomutator in the current directory, and only reads the results in the shared directory
- 	.gomutator in the current directory
See also gomutator help cache`,
	},
	{
		name: "no-cache", kind: boolFlag,
		set:     setBool(func(o *runOptions) *bool { return &o.noCache }),
		summary: "ignore the previous results and redo everything",
		details: `This run's results are still saved, but only at the end. Without this flag, they are saved after each package, so that running the same command again after an interruption continues where it stopped`,
	},
	configPathFlag(func(o *runOptions) *configFlags { return &o.config }),
	noConfigFlag(func(o *runOptions) *configFlags { return &o.config }),
}
