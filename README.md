# gomutator

gomutator is a diff-driven mutation testing tool for Go. It makes small changes (mutations) to your code, runs your tests against each changed version (mutant), and reports the mutants that no test detects. It is designed to make repeated runs fast: it can evaluate only the code you changed, and it reuses previous results.

> **Status:** prototype (up to milestone 7 of the [roadmap](#roadmap)).

- **One build for all mutants.** All mutants are embedded in the sources, the test binary is built once, and the active mutant is selected at run time (mutant switching, also known as mutant schemata).
- **Only the tests that matter.** Each mutant is evaluated only with the covering tests that change the value at the mutation site (weak mutation), and each test runs alone.
- **Only the code you changed.** `--since <ref>` evaluates only the mutants that overlap the changes since a Git ref, including uncommitted changes and untracked files.
- **Previous results are reused.** Results are saved in `.gomutator/`. If nothing has changed, running again finishes without building or testing anything.
- **Your files are never modified.** Mutants are passed to the Go toolchain through a build overlay.

## Installation

Go 1.27 or later is required.

```bash
go install github.com/ethiner/gomutator/cmd/gomutator@latest
```

Or build it from a checkout (use `-o gomutator.exe` on Windows):

```bash
go build -o gomutator ./cmd/gomutator
```

## Usage

Run it in the directory of your module:

```bash
gomutator run ./...                # evaluate all mutants
gomutator run --since main ./...   # only the mutants that overlap the changes since main
gomutator run --dry-run ./...      # only list the mutants, without building or testing
gomutator help                     # show all flags
```

There is a small target module in `testdata/sample`. Running gomutator there prints one mutant per line (verdict, position, mutator, replacement, and number of covering tests), with the score at the end:

```text
Killed       sample.go:19:13 ROR >= → < (tests: 1)
Killed       sample.go:19:13 ROR >= → <= (tests: 1)
Survived     sample.go:19:13 ROR >= → > (tests: 1; value unchanged while recording)
...

Mutants: 34 (Killed 30, Survived 4, Timeout 0, NoCoverage 0, CompileError 0). Score: 88.2% of 34 (excluding CompileError)
```

4 of the 34 mutants survive. `testdata/sample/README.md` lists the expected results.

### Verdicts

| Verdict | Meaning | Score |
|---|---|---|
| `Killed` | With the mutant active, a covering test fails when it is run alone, or, if one of them [depends on other tests](#what-killed-means), a run of all tests of the package fails | detected |
| `Timeout` | A test binary did not finish within its [limit](#timeouts-and-parallelism) | detected |
| `Survived` | No test detected the mutant (some are not run, because [no test can detect them](#equivalent-mutants)) | not detected |
| `NoCoverage` | No test covers the mutant | not detected |
| `CompileError` | The code does not build with the mutant embedded (for example, a zero value for a `return` whose result type name is shadowed by a variable in the function). The site is excluded from the build | not counted |
| `Ignored` | Ignored by a [directive](#ignoring-mutants-with-directives) or by [`--skip-calls`](#excluding-files-and-calls) | not counted |
| `Pending` | Listed by `--dry-run` and not evaluated | not counted |

### Mutators

| Mutator | Mutations |
|---|---|
| `ROR` | Replaces comparison operators. For pointers, interfaces, and other types that are not ordered, `==` and `!=` are only swapped |
| `AOR` | Replaces arithmetic operators and assignment operators such as `+=` |
| `COND` | Makes the condition of an `if` or `for` true or false |
| `STMT` | Deletes a statement |
| `ZERO` | Makes return values zero values |

All of them are used by default. Select some of them with `--mutators` (for example, `--mutators ROR,COND`). No mutants are created in generated files (those with `// Code generated ... DO NOT EDIT.`).

### Output formats

`--format` selects the output format. `--output` writes to a file in UTF-8 instead of stdout (`>` in PowerShell 5.1 writes UTF-16).

```bash
# mutation-testing-elements JSON, readable by its HTML viewer
gomutator run --format json --output ~/mutation.json ./...
# GitHub Actions annotations: a warning on the line of each undetected mutant
gomutator run --format github ./...
```

### Failing in CI

Without further flags, the exit code is 0 even if mutants survive. To fail in CI, use `--min-score <n>` (0 to 100). If the score is below this value, gomutator exits with code 1 after writing the results.

```bash
gomutator run --min-score 80 ./...
```

### Listing mutants without evaluating them

`--dry-run` only prints the mutants to evaluate (with the status `Pending`) and their counts per mutator and per package. It builds and tests nothing, and it does not read or write `.gomutator/`. It does load and type-check the packages, so `go list` runs, and the C compiler may run for cgo packages.

Filters such as `--since` and `--mutators` still apply, so you can see how many mutants there are and where before deciding what to exclude, or estimate how heavy a run will be. Because previous results are not read, the number is an upper bound that includes mutants whose previous results can be reused (from the second run on, fewer mutants are normally evaluated). It works with `--format json` but not with `--format github`.

### Progress

During a long run, progress is printed to stderr, so the results on stdout (such as those of `--format json`) are not affected.

- If stderr is a terminal, one line such as `[3/12] example.com/foo evaluating 37/120 2m31s` is rewritten every second.
  - It shows the number of the package among those to evaluate, the phase of the work (building, measuring coverage, recording infection, evaluating, and so on), the number of finished mutants in the current batch, and the elapsed time.
  - It is cleared before results and warnings are printed.
- Otherwise (CI logs, pipes, mintty of Git Bash), nothing is printed for the first 30 seconds. After that, the following lines are printed.
  - One line when work on a package starts (including the package being worked on when the 30 seconds are over).
  - One line every 30 seconds with the number of finished mutants in the batch and the number of launches.
  - Nothing for packages whose previous results are reused as is.
  - The lines start with `gomutator progress: `. Error lines start with `gomutator: `, so searching a log for `^gomutator: ` does not match progress lines.
- If the environment variable `CI` is not empty, or if `TERM=dumb`, the non-terminal style is used even on a terminal (so that rewritten lines do not pile up in the log of a CI that allocates a PTY).
- `--no-progress` turns it off, and `--dry-run` never prints it. Use `--no-progress` in scripts that expect nothing on stderr from runs longer than 30 seconds.

## Excluding mutants

### Ignoring mutants with directives

Surviving mutants that you do not intend to fix (equivalent mutants, defensive code, logging, and so on) can be ignored with directives in the source. Ignored mutants are not evaluated. They appear in the results as `Ignored` with the reason and do not count toward the score, so you can keep a high `--min-score` in CI.

```go
func Clamp(x, lo, hi int) int {
	if x < lo { //gomutator:ignore ROR:<= if x == lo, both values are the same, so it does not matter which is returned
		return lo
	}
	//gomutator:ignore STMT only records a metric; the result does not change
	metrics.Inc("clamp")
	...
}

//gomutator:ignore all defensive code that is only called at startup
func mustConfig() Config { ... }
```

- The form is `//gomutator:ignore <mutator,…|all> <reason>`, with no space between `//` and `gomutator` (gofmt leaves this form alone, and it does not appear in godoc). Full-width spaces are accepted as separators too. Separate mutators with commas, as in `ROR,STMT` (not case-sensitive); `all` means all of them. The reason is required.
- `name:replacement`, as in `ROR:<=`, ignores only the mutant with that replacement. Usually only one of the replacements is equivalent (in the example above, only changing `<` to `<=`), and writing just `ROR` would also ignore the other four, which tests can detect. Replacements can be selected for ROR (`<` `<=` `>` `>=` `==` `!=`), COND (`true` `false`), and AOR (`+` `-` `*` `/` `+=` `-=` `*=` `/=`, for lines with several operators).
  - The replacement is the right-hand side of `→` in the results. `AOR:-` ignores `+ → -`, not `- → +`. To select the original operator as well, write `name:original→replacement`, as in `AOR:-→+` (`->` can be used instead of `→`; only for ROR and AOR). AOR changes both `/` and `%` to `*`, so to ignore only `%`, write `AOR:%→*`. ROR has five replacements for each original, so `ROR:==→*` ignores all replacements of `==` (only for ROR, because `*` in AOR is multiplication).
  - If a directive selects by replacement only, as in `AOR:-`, and its range contains a mutant whose original is that operator (`- → +`) and that no directive ignores, a warning is printed, because the two may have been mixed up. If you do mean the replacement, write the original too, as in `AOR:+→-`, to silence the warning. For directives that apply to a function or a file, there is no warning if some mutant matched the replacement (a wide range normally contains unrelated uses of the operator).
- Where the directive is placed decides its range.
  - At the end of a line: the mutants of that line, and the STMT mutants that delete a statement starting or ending on that line (so a directive after the closing parenthesis in the style of gofmt, as in `use(a,⏎b) //gomutator:ignore STMT …`, applies to the STMT mutant at the start of the statement). Operators on the other lines of the statement are not ignored, so that nothing is silently ignored on a line other than the one with the directive.
  - On a line of its own: the next line (or, if more comments follow, the line after the comment group) and the whole statement that starts there. If the next line has only a label, the statement after the label.
  - A statement that spans several lines is covered as a whole. However, `if`, `for`, `switch`, `select`, and `case` are covered only up to their body (the condition or the expressions), and the bodies of function literals are excluded. Put a directive on each statement in the body instead.
  - In the doc comment of a function (a top-level declaration): the whole declaration. Above one declaration in a top-level `var ( ... )`: that whole declaration (including the body in `f = func(…) {…}`, but not the other declarations in the group). A `var` inside a function is treated as a statement, so the bodies of function literals are excluded.
  - Lines and statement ranges are compared with the positions of the mutants in the results.
- For a whole file, use `//gomutator:file-ignore <mutator,…|all> <reason>` (anywhere in the file).
- Mistakes (an unknown mutator, replacement, or directive, or a missing reason) and directives that ignore nothing produce a warning and have no effect (when the mutators are restricted with `--mutators`, there is no warning about directives that ignore nothing).
- Directives are comments, so adding or removing them does not discard previous results. The other mutants keep their previous results, and a mutant that is no longer ignored uses its earlier result if there is one.

### Excluding files and calls

To exclude things in bulk without writing directives, use flags. Neither kind counts toward the score.

- Files excluded with `--exclude-files` get no mutants, so nothing appears in the results (unlike with directives, not even as `Ignored`). The number of excluded files and mutants is printed in one line at the end of the text and github output, such as `Files excluded by --exclude-files: 2 (mutants: 37; …)` (with `--since`, only for the changed ranges; json does not include it). Use this line to check that no pattern is too broad.
- Statements left out by `--skip-calls` are left out by default, so they appear in the results as `Ignored` (in text, `(--skip-calls: log.Println)`) to make this visible.

```bash
# exclude generated files, mocks, and an old package
gomutator run --exclude-files '*_gen.go,mock_*.go,internal/legacy/' ./...
# in addition to the default calls, do not delete calls that record metrics
gomutator run --skip-calls default,example.com/metrics.Inc ./...
```

`--exclude-files <pattern,…>` creates no mutants in matching files. It can be given more than once.

- A pattern without `/` is compared with the file name (`*_gen.go`), and one with `/` with the path relative to the current directory (`internal/legacy/*.go`). To exclude only the `main.go` of the current directory, write `./main.go` (`main.go` matches the `main.go` of any directory).
- `**` matches zero or more directories (`cmd/**/main.go`), and a pattern that ends with `/` matches everything below (`internal/legacy/`).
- Patterns are case-sensitive. On Windows, `\` is accepted as a separator too.
- Generated files with `// Code generated ... DO NOT EDIT.` are excluded without being specified.
- A pattern that matches no file produces a warning, because it may be a typo.

`--skip-calls <pattern,…>` keeps STMT from deleting statements that only call one of these functions. It can be given more than once.

- Write a package path (`log/slog`) or `package path.name` (`fmt.Print*`). For a method, the name is `Type.Method` (`log.Logger.Print*`). Names can contain wildcards such as `*`. `*` does not match `.`, so `example.com/metrics.Inc*` matches the functions `Inc` and `IncBy` but not the methods of the type `IncomeReport`.
- Write the path of the package (`log/slog.Info`), not the name used in the code (`slog.Info`). A pattern that matches no call statement produces a warning, because it may be a typo (except for those in the default list).
- If the flag is omitted, the following default list is used (logging with `log` and `log/slog`). Deleting a diagnostic log call whose arguments have no side effects is hard to detect with tests and is not a behavior worth detecting, so it would only add noise as Survived.
  - `log.Print*`, `log.Logger.Print*`
  - `log/slog.Debug*`, `log/slog.Info*`, `log/slog.Warn*`, `log/slog.Error*`, `log/slog.Log*`
  - `log/slog.Logger.Debug*`, `log/slog.Logger.Info*`, `log/slog.Logger.Warn*`, `log/slog.Logger.Error*`, `log/slog.Logger.Log*` (methods that do not write logs, such as `With` and `Enabled`, are not included)
- The following are not in the default list.
  - `fmt.Print*`, because it may be the actual output of a CLI or the output that the `// Output:` of an Example checks. To leave out printing to stdout, write `--skip-calls default,fmt.Print*`.
  - `log.Fatal*` and `log.Panic*`, because they stop the program, so deleting them changes the control flow.
  - `fmt.Fprint*`, because it is often real output, such as an HTTP response or a write to a file.
  - Configuration such as `log.SetOutput`, because it is not output itself.
- `default` is the default list, and `none` leaves nothing out. `--skip-calls example.com/metrics.Inc` alone does not use the default list. To add to it, write `default,…`.
- Statements left out are reported as `Ignored` with the function they call (in json, `statusReason` says `statement that only calls log.Println, skipped by --skip-calls (STMT was not evaluated)`). The text and github output ends with a line that gives their number.
- A statement is left out only if its receiver and arguments contain nothing that may have side effects: function calls (other than type conversions and builtins without side effects such as `len`), channel receives, and function literals. Deleting `log.Println("drop", q.Pop())`, `slog.Info("n", "v", c.Add(1))`, or `getLogger().Info("x")` would also remove side effects such as that of `q.Pop()`, which tests can detect, so their STMT mutants are still created.
- The following are not checked, so a statement is left out even if they have side effects (both are rare): expressions that may panic (a type assertion `x.(int)`, division, an index out of range, a nil dereference) and methods that the logger calls internally (`String`, `Error`, and `LogValue` of the argument types).
- Conversely, calls to standard functions without side effects still count as calls, so the statement is not left out. STMT mutants are created for `slog.Info("x", slog.String("k", v))`, `slog.Info("x", "d", time.Since(t))`, and `log.Default().Printf(...)` (this errs toward not losing detections).
- Only statement deletion (STMT) is left out. Mutations inside the arguments (the `+` in `log.Printf("%d", a+b)`) are still created.

Neither flag is part of the key of the previous results. When you stop excluding something, only the mutants that had been excluded are evaluated, and the others use their previous results (if all files of a package had been excluded, the previous results of that package are used as they are).

## How mutants are evaluated

### Overview

1. **Embed.** The target packages are loaded and type-checked, and the mutants are embedded in copies of the sources, which the go command reads through an overlay. With `--since`, only the mutants that overlap the changes are evaluated.
2. **Reuse.** If the package and everything its tests depend on are unchanged, all its previous results are used, and the remaining steps are skipped.
3. **Measure coverage.** A coverage binary is built from the original sources, and each test of the package is run alone to find the tests that cover each mutant. Previous results are then reused for the mutants whose function and covering tests have not changed (for a mutant Killed by a test that was run alone, that test is enough).
4. **Build.** One test binary that contains all mutants of the package is built. If the build fails, the site that causes the error is excluded (its mutants become CompileError), and the build is tried again.
5. **Record.** The covering tests are run alone with no mutant active to find the mutants whose value each test changes.
6. **Evaluate.** For each mutant, except those that [no test can detect](#equivalent-mutants), those tests and the fast ones are run alone, one at a time, with the mutant selected by an environment variable. The first failure or timeout ends the evaluation of that mutant. Several mutants are evaluated at the same time, and each failure has to [happen again with nothing else running](#tests-that-disturb-each-other).

Steps 2 to 6 are done for one package at a time. The results are then saved in `.gomutator/`.

### Selecting tests

A mutant is not evaluated with all the tests that cover it but only with those that change the value at the mutation site (that infect the mutant). To find them, gomutator first runs each covering test alone in a record mode. For a mutation of `a <= b` to `a < b`, for example, only tests with a = b change the value. If a test does not change the value, the mutant behaves the same as the original, so the test cannot detect it, and there is no need to run it (weak mutation).

- Each test is recorded 2 or 4 times: twice with map ranges in the natural order, and once each in ascending and descending key order. The latter two are skipped for a test that passed both natural-order runs without reaching a wrapped map range.
- If no test changes the value, the mutant is marked Survived without running the slow tests. Tests that took less than 0.5 seconds when measured are run even if they did not change the value while recording.
  - The line ends with `value unchanged while recording`, and the likely reason is given: the tests may lack an input that changes the value, or the expression may never be evaluated. This is a hint that no test input reaches the boundary. In JSON it appears in `statusReason`, and in GitHub annotations in the message.
  - The mark means "the value did not change in the recording runs". The value may still change in a run that was not recorded.
- A Survived mutant for which only some of the covering tests were run is marked `only infected and fast tests were run`.
- If tests are not deterministic, for example because they depend on time or map order, detections can be missed. If the recordings of a test disagree about whether the value changed for a mutant, none of the tests in the same package is left out for that mutant.
- The runs with varied map order are there to catch sites that depend on the order of a map with 2 elements. Runs that evaluate mutants keep the natural order.
- In some packages, wrapping map ranges makes tests fail with no mutant active (tests that count allocations or look at the name of the calling function). In that case, gomutator removes the wrappers, builds again, and prints a warning. Ranges whose body directly calls `recover`, `runtime.Caller`, and the like are never wrapped, because that would change their meaning.

### Equivalent mutants

Some replacements of a comparison operator give the same result as the original in every run of the program, so no test can detect them. gomutator finds the following ones from the code and does not run them, not even with `--no-infection`.

- **`len` or `cap` compared with 0.** The result of these builtins is never negative, so `len(s) > 0` and `len(s) != 0` are the same, and so are `len(s) <= 0` and `len(s) == 0`. With the constant on the left, `0 < len(s)` and `0 != len(s)` are the same, and so are `0 >= len(s)` and `0 == len(s)`.
- **A string compared with `""`.** No string is less than the empty one, so the same pairs of operators are the same.

They are reported as Survived and count toward the score like any other Survived mutant, but the line ends with `equivalent, not run`. In JSON the reason appears in `statusReason`, and in GitHub annotations in the message. Without tests that cover them, they are NoCoverage. To leave them out of the score, ignore them with a [directive](#ignoring-mutants-with-directives).

There are many other equivalent mutants, which are run and survive. For example, `b.Len() > 0` → `b.Len() != 0` is run, because a method can return a negative number.

### What Killed means

Evaluation also runs each test alone, in its own process, as `go test -run '^TestX$'` does. Killed means that one of the covering tests fails when run alone with the mutant active, so you can reproduce the detection by running the `KilledBy` test alone. The tests that change the value are run from the shortest to the longest measured time, stopping at the first failure.

Coverage and infection are also determined by running each test alone, so "running a test" means the same while recording and while evaluating. Leaving out tests that do not infect the mutant therefore does not change the verdict, as long as the tests are deterministic.

Verdicts can differ in both directions from those of tools that run the selected tests together in one process (many other tools, and earlier versions of gomutator):

- A failure of one test caused by state that the mutation broke in another test is not detected.
- Conversely, a test that fails alone but would pass with the state prepared by an earlier test does detect the mutant.

Tests that do not pass reliably are handled as follows.

- A test whose recording failed is run alone with no mutant active to check that it passes before it is used, and a warning names it.
- A test that failed during the coverage measurement (which runs in parallel) is run alone once more after the measurement. If it passes, it does not count as a test that fails alone and is used like any other test, and a warning names it.
- A test that fails alone (and fails again when retried), or that failed both the recording and the check alone, may depend on what other tests leave behind. Such a test is never run alone to evaluate a mutant. A mutant that it covers is first evaluated with the other covering tests as usual. If it survives them, all tests of the package are run together once in one process, with nothing else running at the same time. If that run fails, and fails again when repeated, the mutant is Killed, which then means "fails when all tests run together". A warning names these tests, and all tests of the package count as used for the verdict of such a mutant.
- What a test that fails alone covers cannot be measured by running it alone. Instead, all tests are run together once with and once without these tests. Code that is not executed equally often in both runs is covered by them. Code that is executed equally often can still be covered by them if it runs only once per process (`sync.Once`), because another test then runs it when they are left out. So it only counts as not covered if at least two of the other tests execute it, and exactly as often together as alone (added up). This makes the coverage larger than it really is, which only costs time. In one case it is too small (see [below](#tests-that-disturb-each-other)).

### Tests that disturb each other

gomutator runs several test binaries at once (`--parallel`). Tests that use the same fixed port or file can then make each other fail, or wait for each other forever, and tests that depend on timing can fail under load. A test that is stopped at its time limit cannot clean up, and what it leaves behind can make the next test fail. Such failures and timeouts say nothing about the mutation, so gomutator goes to some lengths not to count them. "With nothing else running" below means that gomutator runs no other test binary at that time.

- Each test binary gets an empty temporary directory of its own (`TMPDIR`, or `TMP` and `TEMP` on Windows), which is removed when it exits or is stopped. So tests that use a fixed name there do not collide, and nothing that a test leaves there affects the next one.
- If a test fails, it is run again with nothing else running. If it fails again, the mutant is Killed. If it passes 3 times in a row, the failure is discarded, and the evaluation of the mutant goes on with the next test.
- The same goes for a test that reaches its limit but has used the CPU for less than half of that time, because something outside the mutated code may have held it up. Only a second such timeout, with nothing else running, counts. A test that used the CPU until its limit is in a loop, which counts at once.
- After a test has been stopped at its limit, the next failure of that test does not count, and neither does the next failure of any other test. What the stopped test left behind outside its temporary directory may be the reason.
- A test for which a failure or timeout was discarded may also pass only because of others, for example by connecting to a server that another test has started on the same port. For the mutants that survived, the passes of such a test are therefore repeated with nothing else running. This takes at most 10 seconds plus 10% of the time spent on these mutants so far. A warning names the tests for which it would take longer. The results of the mutants that survived them are not reused. The next run evaluates these mutants again and, unless it uses `--no-cache`, already knows that these tests may pass because of others. With `--parallel 1`, no pass has to be repeated, so such a run always settles these mutants.
- Checks with no mutant active that fail are also repeated with nothing else running. This includes the run of all tests that every package has to pass, so gomutator only stops because of failing tests if they fail twice. A recording that fails is repeated only if other tests were running. Otherwise, the test is simply run for every mutant that it covers.

Failures and timeouts count by the same rules with any `--parallel`, but the results can still differ between runs in some of the cases below. Warnings name the tests whose failures or timeouts did not count.

Some cases remain:

- A test that passes because of another one, but never fails or waits because of one, is not noticed. Whether it passes depends on which tests run at the same time, so a mutant that only such a test detects can be Killed in one run and Survived in the next. `--parallel 1` avoids this.
- gomutator does not know about other programs, such as a development server that uses the same port.
- If something that a stopped test left behind outside its temporary directory makes that test or another one fail more than once, mutants evaluated after that are Killed regardless of the mutation. The same goes for something that makes a test wait more than once (Timeout).
- If a test that fails alone executes code in place of a later test, for example because it fills an entry of a cache first, this can be missed in its coverage when two or more other tests execute that code too. If no other test detects a mutation there, the mutant is reported as Survived.
- A test that waits for another one without sleeping uses the CPU until its limit, which looks like a loop. Its first timeout counts, even if it only had to wait because both tests were running at once.
- If a mutation makes a test fail only sometimes, the mutant can survive although the test failed once, because the failure has to happen twice.
- The temporary directory is empty at the start of each launch. Tests that keep something there for later runs, such as a downloaded file, have to make it again each time. A test that reads a file that something else has put there, such as a step in a Makefile or in CI, fails, and gomutator stops because the tests fail with no mutant active. The path of the directory is also about 13 characters longer than without gomutator. If a test then fails because the path of a Unix socket has become too long (the limit is about 100 characters), set `TMPDIR` to a directory with a shorter path, such as `/tmp`.

### Turning off the selection

`--no-infection` turns off the selection by infection and runs every covering test, each one alone (for comparison and troubleshooting). Previous verdicts that were selected by infection (Killed, Survived, Timeout) are not reused in such a run. Conversely, Survived from a run with `--no-infection` is evaluated again without it so that the mark can be shown. A run with the flag does not record, so it never reports `value unchanged while recording`.

### Fixed cost per launch

Each launch of a test binary costs time (TestMain and package initialization), and tests are launched one at a time: 2 to 4 launches per test for recording, and, for each mutant, up to as many launches as there are tests that infect it and fast tests, plus one that confirms the failure. Earlier versions launched once per mutant.

gomutator itself became faster, because its TestMain is light, but packages with a heavy TestMain are slower than before. For a package with 13 tests, 28 mutants, and a TestMain that sleeps for 0.7 seconds, the earlier version took 17.5 seconds, this one takes 36.3 seconds, and `--no-infection` takes 43.0 seconds.

### Timeouts and parallelism

The limit applies to one launch of a test binary and is decided from the tests that the launch runs. Because tests are launched one at a time, a single mutant can wait as many times as it has tests to run. A launch that exceeds its limit results in Timeout (counted as detected), except that one that hardly used the CPU has to [happen twice](#tests-that-disturb-each-other).

- **A launch with a single test:** 3 times the time of that test in the coverage measurement, plus 5 seconds.
  - The measurement runs as many tests at once as when running mutants, so the slowdown under parallel load is included. For a test that failed in the measurement and passed when run alone once more, the longer of the following is used: the time of the failed run, and the time of the retry (which ran without load) multiplied by the number of tests run at once.
  - Mutants run in a binary that contains the instrumentation of all mutants, so a test with a lot of instrumentation in its loops can be many times slower than in the measurement. If the time it took to run only that test in the same binary with no mutant active (while recording infection, or while checking that it passes alone) is longer, 3 times that time plus 5 seconds is used instead. Recording is slower because it compares values, so for tests of the package itself, this time is capped at the time of a single run of all tests with no mutant active.
- **A launch that runs all tests of a package together** (because a covering test fails alone): 3 times the time of a single run of all these tests with no mutant active, plus 5 seconds. Nothing else runs at the same time in either case, so there is no allowance for load.

A mutation that only makes a test 5 seconds slower or more can also result in Timeout (for short tests, the slack is the 5 seconds that are added).

```bash
gomutator run --timeout 30s --parallel 2 ./...
```

- `--timeout 30s` sets the same limit for all packages, and `--parallel 2` changes the number of test binaries run at once. They are useful when many mutants never stop (such as those that make the condition of a `for` true) or when the CI machine has few CPUs.
- By default, as many as there are CPUs, up to 6, run at once (`gomutator help` shows the value for your machine). If too many run at once, tests become slower and can exceed the limit, so mutants that would finish become Timeout. The limit is based on a coverage measurement with the same parallelism, but it cannot account for a load that is heavier while running mutants than while measuring. Tests that take 1 to 10 seconds and use several CPU cores are especially prone to this: in the measurement they run next to lighter tests, but when running mutants they run next to each other.
- A mutant that timed out last time is evaluated again if this run's limit is longer (so that a Timeout from a run with a short `--timeout` does not stay in later runs).

### Child processes

When a test binary is stopped, all processes started by the tests are stopped with it, both after a timeout and after a normal exit. gomutator uses a Job Object on Windows and a process group on Unix. On Unix, descendants that called `setsid` or `setpgid` themselves cannot be stopped. The same goes for test binaries started by an inner gomutator when gomutator is applied to itself.

## Tests in other packages

By default, a mutant is evaluated only with the tests of its own package. With `--cross-package`, it is also evaluated with the tests of the other specified packages that link its package (including packages that contain only test files, such as `e2e`).

```bash
gomutator run --cross-package ./...
```

| Flag | Mutants evaluated with the tests of other packages | Time on gomutator itself |
|---|---|---|
| (none) | None | 1143 seconds |
| `--cross-package=uncovered` (fast mode) | Only those that no test of their own package covers (they would be NoCoverage without the flag) | 1274 seconds |
| `--cross-package`, `--cross-package=all` (full mode) | Also those that survived the tests of their own package | 2253 seconds |

These times were measured on 2026-12-06, before each failure was confirmed by another launch, which takes additional time. On the same day, the version before tests were selected by infection took 9751 seconds in full mode.

- Code that is covered by the tests of another package is not NoCoverage even if its own package has no tests (code that no test covers is still NoCoverage). On gomutator itself, full mode reduces NoCoverage from 294 to 205 mutants and detects a little over 100 more mutants. Fast mode detects 46 fewer mutants than full mode.
- Use fast mode with `--since` to avoid measuring the coverage of the other packages that link the changed package.
- When you switch modes, the results of the previous mode are checked again before they are used.
- Tests of other packages are also run alone, one at a time, and the recordings (or a check with no mutant active) make sure that they pass alone. Tests that depend on each other's order are used as long as they pass alone.
- Before the tests of another package are run together (because one of them fails alone), they are run together with no mutant active to check that they pass. If they fail, a warning is printed, and those that fail alone are not used. The other tests of that package still are.
- If the coverage of the tests of another package cannot be measured (for example, because they do not compile), a warning is printed and the tests of that package are not used. The results are checked again in the next run, so once tests that failed because of the environment are fixed, they are used again.
- If the non-test code of another package changes, the results evaluated with its tests are not reused but evaluated again. Only the code of that package itself is tracked. Edits to the packages it imports are not, just as for the tests of the mutant's own package.
- Known limitation: if a different test of the test package starts to fail with no mutant active, a Killed verdict from the tests of that package is still reused as long as the test that detected the mutant has not changed. The same is true without the flag. After fixing the tests, you can start over with `--no-cache`.

## Build tags

Pass build tags in `GOFLAGS` (gomutator has no `-tags` flag). The go command reads `GOFLAGS` when loading, building, and running tests, so mutants in files with tags and tests with tags are handled like any others.

```bash
GOFLAGS=-tags=integration gomutator run ./...
```

```powershell
$env:GOFLAGS = '-tags=integration'; gomutator run ./...; Remove-Item Env:GOFLAGS
```

- `GOFLAGS` is part of the key of the previous results. With different tags, the previous results are not used, and everything is evaluated again.
- Only one set of previous results is kept. Alternating between tags evaluates everything each time. Previous results are used as long as you keep running with the same tags.
- A package whose test files are all excluded by tags (for example, one that only has tests with `//go:build integration`) is treated as a package without tests when the tag is missing (its mutants are NoCoverage). The same happens on Windows for a package that only has `x_linux_test.go`. A warning says that all test files of the package are excluded, so that a missing tag is noticed (with `--since`, only for packages with mutants that overlap the changes).

## Reusing previous results

Results are saved in `.gomutator/` in the current directory. `--no-cache` ignores the previous results, evaluates everything again, and saves the new results.

Mutant IDs do not contain line or column numbers, so the results of functions you did not edit can be reused even if their position changes.

If gomutator itself has changed, all previous results are discarded:

- A gomutator installed with `go install github.com/ethiner/gomutator/cmd/gomutator@version` is identified by its version, so `.gomutator/` can be carried over even if the install location or the machine differs (useful for keeping it in a CI cache).
- A gomutator built from a checkout is identified by the hash of the executable, so every rebuild that changes it discards the results. To get the same hash when building in different directories, use `go build -trimpath`.

Changes in the following are also tracked. The previous results are then not used as they are, and the coverage is measured again:

- Packages that the target packages use but that are not targets themselves (such as the packages of the main module imported by `sub` when you run only `./sub`), modules that `replace` points to a directory, and the other modules used through go.work.
- Non-Go files (such as `.s`, `.c`, `.h`, and `.syso`), cgo files, and the `testdata` of packages used only by tests. Symbolic links and Windows junctions in `testdata` are followed, and changes in their targets (even outside the workspace) are tracked.
- External modules, by the version selected by go, and the Go version, by `go env`.

For a single module, changing `go.mod` or `go.sum` evaluates everything again, and so does changing `go.work`. The `go.mod` files of the modules in a workspace (go.work) and of `replace` targets are tracked per package by the selected versions and the language version, so previous results can be used even if you change the patterns (for example, when alternating between `./m/...` and `./n/...`).

The following are not tracked: edits inside the standard library, go.work.sum, files that do not appear in `go list` (such as `#include "../x.h"` from outside the package directory, or a `.a` passed in `#cgo LDFLAGS`), and environment variables such as `CC` and `CGO_CFLAGS`.

## Why another tool?

Each of the existing Go tools has only some of the following features. gomutator combines them in one tool.

- **Mutant switching with a single build:** embed all mutants in the sources, build the test binary once, and switch at run time
- **Per-test coverage:** run only the tests that cover each mutant
- **Position-independent IDs and reuse per function:** IDs contain no line or column numbers, so the results of functions that were not edited can be used as they are
- **Incremental runs:** `--since <ref>` runs only the mutants in the `git diff`
- **Weak mutation:** of the covering tests, run only those that change the value at the mutation site, and report the mutants whose value never changes

## Development

Run the checks before you commit. GitHub Actions runs the same command on Linux and Windows for every pull request and every push to `main`, and also on macOS when the workflow is started by hand:

```bash
go run ./tools/check                     # lint and all tests
go run ./tools/check -lint               # lint only
go run ./tools/check ./internal/runner   # lint, and the tests of the given packages only
```

Lint is `gofmt`, `go vet`, and [staticcheck](https://staticcheck.dev/), always on the whole module. The version of staticcheck is pinned in `tools/staticcheck.mod`, and the go command downloads and builds it the first time, so there is nothing to install. `-short` skips the tests that build with the go command.

`go test ./...` takes about 25 seconds on Linux and 2 to 3 minutes on Windows. The tests of the decision logic in `internal/runner` (the cache, `--since`, Timeout, and build failures) use a fake implementation in place of the go command and test binaries, and only a few tests go through the real `go test -c` (`internal/runner/doc.go` lists them). The fake implementation also loads packages without running the go command (`TestSrcLoadMatchesLoad` checks that the result is the same as the real one). If antivirus scanning is slow on Windows, pointing `TMP` to an excluded directory while running the tests makes them faster.

To apply gomutator to itself, set `GOMUTATOR_TEST_SLOTS=1`. It runs the tests of `internal/runner` one at a time, so that the Timeout limit (decided from the time of the run with no mutant active) matches the time they take when run in parallel. Without it, many of the mutants in `internal/runner` become Timeout.

```bash
GOMUTATOR_TEST_SLOTS=1 ./gomutator run --since main ./...
```

### Benchmark

To see what a change does to the verdicts and to the speed, compare two revisions of gomutator on pinned versions of [gin](https://github.com/gin-gonic/gin) and [chi](https://github.com/go-chi/chi):

```bash
go run ./tools/bench                                    # HEAD against main; takes more than half an hour
go run ./tools/bench --base <ref> --head <ref>          # any two revisions
go run ./tools/bench --runs 3 --cpus 4 --wait-idle 10m  # for more reliable timings (Linux)
go run ./tools/bench --targets chi --pkg ./middleware   # only some packages of a target
go run ./tools/bench --targets sample                   # only testdata/sample, to try the command
```

The report is in Markdown (`--out` also writes it to a file). It lists every mutant whose verdict differs, and compares the number of mutants per verdict, the score, the wall-clock time, the CPU time, and the largest resident set size of a process (the last two not on Windows). Both revisions are built from their commits, so commit your changes first.

This is a manual command. GitHub Actions does not run it, because it takes too long and timings on shared machines are not reliable. On Windows, it refuses to run gin and chi unless you pass `--allow-windows`, because their tests listen on ports and Windows Firewall would show prompts. Use Linux or WSL instead.

### Sample module

The sample module in `testdata/sample` is a separate module, so `./...` above does not include it.

```bash
cd testdata/sample && go test ./...
```

### Layout

| Path | Role |
|---|---|
| `cmd/gomutator` | CLI |
| `internal/instrument` | Embeds all mutants and generates the overlay |
| `internal/mutators` | Creates candidate mutations |
| `internal/identity` | MutantKey and ScopeHash |
| `internal/coverage` | Per-test coverage |
| `internal/runner` | Builds and runs the test binaries |
| `internal/proctree` | Runs processes and leaves nothing of them behind (descendants, temporary files) |
| `internal/cache` | The snapshot of previous results and the decision whether to reuse them |
| `internal/diff` | Selects targets from `git diff` |
| `internal/report` | Writes text, JSON, and GitHub annotations |
| `tools/check` | Runs lint and the tests, for local development and GitHub Actions |
| `tools/bench` | Compares the verdicts and the speed of two revisions on pinned modules, run by hand |
| `testdata/sample` | Target module for checking how gomutator works |

The package comments (mostly in `doc.go`) explain the design of each package. Start with `internal/runner`.

## Roadmap

1. Prototype of mutant switching
2. Per-test coverage
3. Handling of compile errors
4. IDs and the cache
5. `--since`
6. More kinds of mutations
7. Reports

## Acknowledgments

gomutator is modeled on [mizchi/mutator](https://github.com/mizchi/mutator), a mutation testing tool for TypeScript: its stable IDs, per-function hashes, and cache are the starting point of the design here. It also takes ideas from these Go tools: [mutest](https://github.com/fchimpan/mutest) (mutant switching with an overlay), [gorgon](https://github.com/aclfe/gorgon) (finding the mutant that breaks the build by bisection), [mutago](https://github.com/quality-gates/mutago) and [turango](https://github.com/jh125486/turango) (per-test coverage), and [gremlins](https://github.com/go-gremlins/gremlins) (stopping processes on Windows).

## License

[MIT](LICENSE)
