# gomutator

[![CI](https://github.com/ethiner/gomutator/actions/workflows/ci.yml/badge.svg)](https://github.com/ethiner/gomutator/actions/workflows/ci.yml)

Fast, diff-driven mutation testing for Go. `gomutator` injects small code mutations via Go build overlays—never modifying your source files—runs your tests against each mutant, and reports surviving gaps in your test suite.

> [!NOTE]
> **`gomutator` is pre-1.0 (`0.x`).** Until `v1.0.0`, a minor release (such as `v0.4.0` to `v0.5.0`) may contain breaking changes to CLI flags, configuration, and output schemas (such as `--format agent`). Pin a version in CI and scripts, and read the release notes before you upgrade.

## Why gomutator?

- **Diff-driven (`--since`)** — Evaluate only mutants overlapping your `git diff` (including uncommitted changes and untracked files) for fast local and PR feedback.
- **Single build + infection filtering** — Embeds all mutants into one test binary (`go test -overlay`), measures per-test coverage, and runs only covering tests that change the value at the mutation site (weak mutation) plus fast tests (`< 0.5s`).
- **Incremental caching** — Stores results using position-independent mutant IDs and per-function AST hashes, reusing untouched functions and unchanged packages instantly. Results are saved after each package, so an interrupted run resumes where it stopped.
- **Shared by all worktrees** — The worktrees of a Git repository use the same cache without any setup, so a new worktree starts with the results of the others, also with several runs at the same time.
- **Static equivalent-mutant pruning** — Detects provably equivalent comparisons (such as `len(s) > 0` → `len(s) != 0`, or `i < len(s)` → `i != len(s)` in a loop that counts up from 0) and skips running them.
- **Zero external runtime dependencies** — Single Go binary built on the standard `go` toolchain (requires `git` only for `--since` and relative paths in `--format github`).

![Automatic Git worktree cache sharing](docs/worktree-cache-demo.png)

## Install

Requires **Go 1.26** or later. `gomutator` type-checks your code with the Go release that built it, so build it with a release at least as new as the `go` line of the module you test: a binary built with Go 1.26 rejects a module that says `go 1.27`. There is no lower limit: modules with a `go` line below `1.18`, or without one, work too.

```bash
go install github.com/ethiner/gomutator/cmd/gomutator@latest
```

Or build from a local checkout (use `-o gomutator.exe` on Windows):

```bash
go build -o gomutator ./cmd/gomutator
```

## Quick Start

Run `gomutator` from your module root:

```bash
# Test only mutants overlapping changes since main
gomutator run --since main ./...

# Also re-evaluate the mutants covered by the tests that changed since main
gomutator run --since main --include-test-changes ./...

# Evaluate all packages in the module
gomutator run ./...

# Preview mutants without building or running tests
gomutator run --dry-run ./...

# List the gaps for a coding agent, with a hint and the source for each
gomutator run --since main --format agent ./...

# Re-check one surviving mutant after adding a test (the key is its "id" in --format json or agent)
gomutator run --only 4f0c1d6e2b7a98354f0c1d6e2b7a9835 ./...

# Get as many results as possible in 5 minutes, with at most 2 mutants for each line
gomutator run --time-budget 5m --mutants-per-line 2 ./...

# CI gate with GitHub Actions inline annotations
gomutator run --since origin/main --min-score 80 --format github ./...
```

Flags that a project always needs can be in a [configuration file](#configuration-file-gomutatoryaml), `.gomutator.yaml`.

Other subcommands: `gomutator init-skill` ([Coding Agents](#coding-agents---format-agent--init-skill)), `gomutator version`, and `gomutator help`. `help` is short; `gomutator help run` (or `gomutator run --help`) describes all flags, and `gomutator help cache` the cache. `version` prints the module version recorded by `go install` (such as `v0.1.1`), a value set with `-ldflags "-X main.version=..."` if there is one, or `0.0.0-dev` for a build without either. A `go build` in a Git checkout prints a version derived from the commit.

### Sample Output

Running `gomutator run ./...` in [`testdata/sample`](testdata/sample) (see [`testdata/sample/README.md`](testdata/sample/README.md) for expected results):

```text
Killed       sample.go:19:13 ROR >= → < (tests: 1; killed by TestIsAdult)
Killed       sample.go:19:13 ROR >= → <= (tests: 1; killed by TestIsAdult)
Survived     sample.go:19:13 ROR >= → > (tests: 1; value unchanged while recording)
Killed       sample.go:25:16 AOR - → + (tests: 1; killed by TestDiscount)
Killed       sample.go:25:23 AOR / → * (tests: 1; killed by TestDiscount)
...

Mutants: 34 (Killed 30, Survived 4, Timeout 0, NoCoverage 0, CompileError 0). Score: 88.2% of 34 (excluding CompileError)
Builds: 1 (for coverage: 1), runs with a mutant active: 64, mutants reused from previous results: 0, infection recording runs: 6 (runs with varied map order skipped: 6)
```

### Verdicts

| Verdict | Meaning | Score |
|---|---|---|
| `Killed` | A covering test fails when run alone (or all package tests fail together if a covering test fails alone). `text` names the test, and the first subtest that failed: `killed by TestClamp/below` | Detected |
| `Timeout` | A test launch exceeded its time limit, or was stopped earlier, twice, because the mutation seems to make a loop [endless](#how-it-works) (marked `hit limit`) | Detected |
| `Survived` | No test detected the mutant (includes statically detected equivalent mutants) | Undetected |
| `NoCoverage` | No test covers the mutation site | Undetected |
| `CompileError` | Code failed to build with the mutant embedded; the site is automatically excluded | Excluded |
| `Ignored` | Excluded by a source directive (`//gomutator:ignore`) or `--skip-calls` | Excluded |
| `Pending` | Not evaluated: listed by `--dry-run`, or left out because of [`--time-budget` or `--mutants-per-line`](#limiting-the-time---time-budget----mutants-per-line) | Excluded |

## GitHub Actions

The action in this repository installs `gomutator`, runs it, and keeps its results between runs. On a pull request it evaluates only the mutants that the pull request changes and annotates the undetected ones.

```yaml
name: Mutation testing

on:
  pull_request:
  push:
    branches: [main] # saves the results that pull requests start from

permissions:
  contents: read

jobs:
  gomutator:
    runs-on: ubuntu-latest # or macos-latest, windows-latest
    steps:
      - uses: actions/checkout@v7
      - uses: actions/setup-go@v7
        with:
          go-version: stable # 1.26 or later, and not older than the go line of go.mod
      - uses: ethiner/gomutator@v0.5.0
```

Set up Go before the action. Without `min-score` or `fail-on-survived`, surviving mutants do not fail the job. A push evaluates every mutant, which takes long on a large module until there are results to reuse.

| Input | Default | Description |
|---|---|---|
| `packages` | `./...` | Package patterns, separated by spaces or newlines. If omitted, `packages` of the configuration file comes before the default |
| `since` | PR base | Ref for `--since`. If omitted, pull requests use their base commit (fetched if the checkout is shallow) and other events evaluate every mutant. `none` evaluates every mutant on pull requests too |
| `include-test-changes` | `false` | `true` also evaluates the mutants covered by a [changed test](#changed-tests---include-test-changes). No effect in a run that evaluates every mutant anyway |
| `working-directory` | `.` | Directory of the Go module, relative to the repository root |
| `config` | *(found)* | Path of the [configuration file](#configuration-file-gomutatoryaml), relative to `working-directory`. If omitted, `gomutator` looks for `.gomutator.yaml` from `working-directory` up, as usual |
| `format` | `github` | `github`, `text`, `json`, or `agent` |
| `min-score` | *(none)* | Fail with exit code `2` if the score is below this value |
| `fail-on-survived` | `false` | Fail with exit code `2` if a mutant survives or has no coverage |
| `cross-package` | *(off)* | `uncovered` or `all` ([Cross-Package Testing](#cross-package-testing)) |
| `mutators` | all | Comma-separated mutators |
| `exclude-files` | *(none)* | Comma-separated glob patterns |
| `parallel` | auto | Number of test binaries to run at once |
| `timeout` | auto | Time limit of one test binary launch |
| `time-budget` | *(none)* | How long the run may take ([Limiting the Time](#limiting-the-time---time-budget----mutants-per-line)). The next run goes on with the other mutants, if `cache` is on |
| `mutants-per-line` | *(none)* | Maximum number of mutants to evaluate for each line |
| `args` | *(none)* | Extra [flags](#cli-options), appended last and split at spaces and newlines; quotes are not interpreted |
| `version` | see description | Version for `go install`, or `local` to build from the source of the action. If omitted, the `v*` tag after `uses: ethiner/gomutator@`, or else `latest` (also when pinned to a commit SHA, so set it then) |
| `cache` | `true` | Keep `.gomutator/` in `working-directory` between runs with `actions/cache`. It is saved also when a gate fails, but not when the run is canceled. The action sets `GOMUTATOR_CACHE_DIR` itself, so a value set in the workflow has no effect |

The inputs are passed as flags, so those that are set override the configuration file. `format` always does, because it has a default. `fail-on-survived: false` and omitted inputs leave the setting to the file. Its `cache-dir` has no effect, because the action sets `GOMUTATOR_CACHE_DIR`.

A shallow checkout is deepened with `git fetch`. In a private repository with `persist-credentials: false`, that fetch cannot authenticate, so check out with `fetch-depth: 0`.

## Mutation Operators

All operators are enabled by default; select a subset with `--mutators` (e.g. `--mutators ROR,COND`). Generated files (`// Code generated ... DO NOT EDIT.`) are always skipped.

| Operator | Description | Example (`before → after`) |
|---|---|---|
| `ROR` | Replaces comparison operators (`<`, `<=`, `>`, `>=`, `==`, `!=`) on ordered types; swaps `==` and `!=` on unordered types (pointers, interfaces, structs, etc.) | `age >= 18` → `age > 18` |
| `AOR` | Replaces numeric arithmetic (`+`, `-`, `*`, `/`, `%`) and addressable compound assignment (`+=`, `-=`, `*=`, `/=`, `%=`) operators (`+ ↔ -`, `* → /`, `/ → *`, `% → *`) | `total - disc` → `total + disc` |
| `LOR` | Swaps the logical operators `&&` and `\|\|`. The right operand is still evaluated only if the left one does not decide the result, with and without the mutation | `p != nil && p.ok` → `p != nil \|\| p.ok` |
| `NOT` | Deletes a `!` | `!found` → `found` |
| `COND` | Forces `if` and `for` conditions to `true` or `false` | `if x < lo` → `if true` |
| `STMT` | Deletes call statements (except `panic`), non-`:=` assignments, and `++`/`--` statements | `metrics.Inc("k")` → *(removed)* |
| `ZERO` | Replaces non-zero `return` expressions with their type's zero value | `return lo` → `return 0` |

The operands of an operator stay what they are: replacing the first `&&` of `a && b && c` gives `(a || b) && c`.

## CLI Options

Flags apply to `gomutator run [flags] [packages...]` (default packages: `./...`). A mistyped flag is an error that suggests the closest one. A later `--no-<flag>` turns off `--include-test-changes`, `--fail-on-survived`, `--survivors-only`, `--isolate-tests`, `--dry-run`, or `--cross-package` again. In the same way, `--cache`, `--infection`, and `--progress` turn off `--no-cache`, `--no-infection`, and `--no-progress`. This is also how to turn off what the [configuration file](#configuration-file-gomutatoryaml) turns on.

| Flag | Default | Description |
|---|---|---|
| `--since <ref>` | *(none)* | Evaluate only mutants overlapping changes from `git merge-base <ref> HEAD` to the working tree (including uncommitted changes and untracked files) |
| `--include-test-changes` | `false` | With `--since`, also evaluate the mutants covered by a test that has changed. See [Changed Tests](#changed-tests---include-test-changes). An error without `--since` or with `--dry-run` |
| `--only <keys>` | *(none)* | Evaluate only the mutants with these keys: the `id` fields of `--format json` or `agent`, comma-separated (repeatable). A key that no mutant has is an error. See [Re-checking Single Mutants](#re-checking-single-mutants---only) |
| `--mutators <list>` | all | Comma-separated mutators to run (`ROR,AOR,LOR,NOT,COND,STMT,ZERO`), case-insensitive |
| `--format <fmt>` | `text` | Output format: `text`, `json` ([mutation-testing-elements](https://github.com/stryker-mutator/mutation-testing-elements) schema v2), `github` (GitHub Actions annotations), or `agent` (compact JSON for coding agents; see [Coding Agents](#coding-agents---format-agent--init-skill)) |
| `--output <path>` | stdout | Write results to a file in UTF-8 (avoids PowerShell 5.1 UTF-16 redirection). Its directory must exist. Whether it can be written is checked before anything is run, and an existing file is replaced only when the results are complete |
| `--survivors-only` | `false` | List only the undetected mutants (`Survived` and `NoCoverage`). The lines with the counts and the score stay the same. An error with a `--format` other than `text` (`github` and `agent` always list only these) or with `--dry-run` |
| `--gap-kind <kinds>` | all but `equivalent` | With `--format agent`, list only the gaps of these kinds, comma-separated: `not_detected`, `not_infected`, `not_reached`, `equivalent`. No effect on the score and the quality gates. An error with another `--format` or with `--dry-run`. See [Coding Agents](#coding-agents---format-agent--init-skill) |
| `--max-gaps <n>` | *(no limit)* | With `--format agent`, list at most `<n>` gaps (1 or more), without splitting functions; if the first function alone has more, all of its gaps are listed. No effect on the score and the quality gates. An error with another `--format` or with `--dry-run` |
| `--min-score <n>` | `0` | Exit with code `2` if score (`0`–`100`) is below `<n>`. Does not fail when `0` or when no scorable mutants exist |
| `--fail-on-survived` | `false` | Exit with code `2` if any evaluated mutant is undetected (`Survived` or `NoCoverage`) |
| `--cross-package[=<mode>]` | off | Also evaluate mutants with tests from other specified packages that link them. Modes: `all` (default when set) or `uncovered` (only mutants uncovered by their own package) |
| `--exclude-files <globs>` | *(none)* | Comma-separated file/path patterns to omit completely (repeatable). Omitted files do not appear in results; totals print at the end of `text`/`github` output |
| `--skip-calls <patterns>` | `default` | Comma-separated call patterns (`pkg` or `pkg.Name` / `pkg.Type.Method`, wildcards allowed in names) that `STMT` skips as `Ignored` (repeatable). Use `default,…` to extend or `none` to disable |
| `--parallel <n>` | `min(CPUs, 6)` | Concurrent test binary launches for coverage and evaluation (packages run one at a time) |
| `--timeout <duration>` | auto | Per-launch test timeout (e.g. `30s`, `2m`). Default: `3 × max(coverage_time, switch_time) + 5s` per test, or `3 × T + 5s` for full-package runs. A process with several tests gets `3 × sum + 5s`, but at most `--timeout` per test. Loops that seem [endless](#how-it-works) are stopped earlier (`hit limit`); they get at least 1/16 of the timeout, and then at least 2s in a second launch |
| `--time-budget <duration>` | `0` (no limit) | How long the whole run may take (e.g. `30s`, `5m`), builds included. Mutants not evaluated by then are `Pending`. See [Limiting the Time](#limiting-the-time---time-budget----mutants-per-line) |
| `--mutants-per-line <n>` | `0` (no limit) | Evaluate at most `<n>` mutants for each line, the most productive ones first. The others are `Pending`. No effect with `--only` |
| `--cache-dir <dir>` | shared by the worktrees | Directory of the cached results, relative to the current directory. Overrides the environment variable `GOMUTATOR_CACHE_DIR`, which overrides `cache-dir` in the configuration file. The default is `.git/gomutator` of the main worktree, or `.gomutator` in CI and outside of Git. See [Cache Directory](#cache-directory--worktrees) |
| `--no-cache` | `false` | Ignore cached results and re-evaluate everything (still saves new results, but only at the end of the run) |
| `--no-infection` | `false` | Disable infection filtering and run every covering test. Also never stops a loop before the time limit |
| `--isolate-tests` | `false` | Run each test of a mutant in a process of its own. By default, several tests run in one process first, which is faster. See [Parallelism, Isolation & Caveats](#parallelism-isolation--caveats) |
| `--dry-run` | `false` | List target mutants (`Pending`) and counts without building, testing, or touching the cache. Those that `--mutants-per-line` leaves out are marked (not with `--format github`) |
| `--no-progress` | `false` | Suppress progress output on stderr |
| `--config <path>` | *(found)* | Read this [configuration file](#configuration-file-gomutatoryaml), relative to the current directory, instead of looking for one. An error if it cannot be read |
| `--no-config` | `false` | Do not look for a configuration file. An error with `--config` |

## Configuration File (`.gomutator.yaml`)

`.gomutator.yaml` (or `.gomutator.yml`) has the settings that a project always needs, so that everyone and CI use the same ones. Put it in the root of the module or of the workspace:

```yaml
# Package patterns for when the command line has none
packages:
  - ./cmd/...
  - ./internal/...

exclude-files:
  - "*_gen.go" # a value that starts with * needs quotes
  - internal/legacy/
skip-calls: [default, example.com/metrics.Inc]
cross-package: uncovered
timeout: 30s
min-score: 80
fail-on-survived: true
```

- **Keys** are the names of the [flags](#cli-options) without the dashes, and `packages`. `version: 1` is optional; no other version exists.
- **Keys that are not allowed:** `since`, `include-test-changes`, `only`, `output`, and `dry-run` are for a single run, and `--config` and `--no-config` choose the file. They are errors in the file.
- **Values:** The type has to be the one of the flag. Flags that take a comma-separated list take a YAML list of strings, numbers are numbers, durations such as `30s` are strings, and flags without a value are `true` or `false` (not `yes` or `on`). `cross-package` is `all` or `uncovered`.
- **Mistakes are errors** (exit code `1`) that name the line, also for keys that the command line overrides: unknown keys (with a suggestion), duplicate keys, empty values and lists, and values of another type. Anchors, aliases, and several documents in a file are not supported. An empty file is valid.
- **Which file:** The closest one is used, from the current directory up to the directory of `go.work`, or, if no workspace is active, up to the root of the module. Files further up, such as one in the home directory, are never read, nor is any outside of a module or workspace. Only this one is read; several files are never combined. A line on `stderr` names the file: `config: /path/to/.gomutator.yaml`. If a directory has both `.gomutator.yaml` and `.gomutator.yml`, that is an error.
- **Paths:** Patterns with a `/` in `exclude-files`, patterns in `packages` that start with `./` or `../`, and a relative `cache-dir` are relative to the directory of the file, wherever `gomutator` runs. This is so with `--config` too. Because `exclude-files` does not allow `..`, a file in a subdirectory such as `ci/` cannot exclude paths outside of it, only file names.
- **Order:** The command line comes first, then environment variables (`GOMUTATOR_CACHE_DIR`), then the file, then the defaults.
  - A flag replaces the key with its name. Lists are not combined: with `skip-calls: [log]` in the file, `--skip-calls none` skips nothing. To extend a list, repeat its items.
  - `--cache`, `--infection`, and `--progress` turn off `no-cache: true`, `no-infection: true`, and `no-progress: true`. `--no-cross-package`, `--no-fail-on-survived`, and so on turn off the other ones.
  - `--no-config` ignores the file altogether.
- **Settings for one format:** `gap-kind`, `max-gaps`, and `survivors-only` only have an effect in runs with the `--format` that they are for, and not with `--dry-run`. So `max-gaps: 20` applies whenever you use `--format agent`, and is no error otherwise. With `format: github`, `--dry-run` uses `text`.
- **Cache:** The results do not depend on where a setting comes from, and the file is not part of the cache key. Editing it does not invalidate anything. `gomutator cache` reads the file too, for its `cache-dir`.

## Exit Codes

| Code | Meaning |
|---|---|
| `0` | Success; every quality gate passed |
| `1` | Usage, configuration, or tool error (unknown flag, `--only` key that matches no mutant, packages that do not compile, `git` or `go` failing, canceled run, and so on) |
| `2` | A quality gate failed (`--min-score` or `--fail-on-survived`). The results are written first, and each failing gate prints one line on `stderr`. |
| `4` | The tests of a target package fail with no mutant active. Fix the tests first |

- **Quality gates:** `--fail-on-survived` fails on the mutants that lower the score: `Survived` (including equivalent mutants that are [not run](#caching-equivalent-mutants--build-tags); ignore them with a directive) and `NoCoverage`. `Timeout` counts as detected, and `CompileError`, `Ignored`, and `Pending` are excluded, so none of them fails it. So a run that evaluates nothing because of `--time-budget` passes, with a warning on `stderr`. Both gates look only at the mutants evaluated in this run (as narrowed by `--since`, `--only`, `--mutators`, and `--exclude-files`), include reused results, and never fail with `--dry-run`. Both can be set together.
- **Code `4`:** Tests run only when there is a mutant to evaluate with them, so a run that reuses every result or selects no mutants does not notice failing tests. With `--cross-package`, failing tests of *another* package only produce a warning.
- A crash of `gomutator` itself (a Go panic) exits with `2`, as for any Go program; it prints a stack trace. `go run` reports every failure as `1`, so use an installed or built binary in scripts that look at the code.

## Key Workflows

### Diff-Driven Runs & CI

- **Targeted diffs:** `--since <ref>` selects mutants whose AST span overlaps the `git diff` since the common ancestor of `<ref>` and `HEAD`, including staged, unstaged, and untracked files.
- **Reports & thresholds:** Without `--min-score` or `--fail-on-survived`, `gomutator` exits `0` even when mutants survive ([Exit Codes](#exit-codes)). Combine either gate with `--format github` for PR annotations (`::warning` on `Survived`/`NoCoverage`, `::notice` for the score) or `--format json --output report.json` for HTML viewers.
- **Progress output:** Written to `stderr` so `stdout` reports stay clean. `evaluating 120/400 (7 to confirm) 81%` means that 120 of the 400 mutants in progress are finished, 81% of these were detected so far, and 7 wait for launches that run one at a time with nothing else running (see [Parallelism](#parallelism-isolation--caveats)). On a TTY, a single status line updates every second; in CI/pipes (or when `CI` is set / `TERM=dumb`), lines prefixed with `gomutator progress: ` print after 30 seconds and every 30 seconds thereafter. Use `--no-progress` in scripts expecting silent `stderr`.

### Changed Tests (`--include-test-changes`)

A change that only touches tests selects no mutants with `--since` alone, so nothing shows whether it makes the tests weaker. With `--include-test-changes`, the mutants that a changed test covers are evaluated again too, in addition to those that overlap changed code:

```bash
gomutator run --since main --include-test-changes ./...
```

- **One test:** A change inside of a top-level `TestXxx`, `FuzzXxx`, or `ExampleXxx` function (including its doc comment and its subtests, and in `package foo_test` too) selects the mutants that this test covers. The same goes for lines that were deleted from it.
- **All tests of the package:** Everything else that the tests share counts as a change to all of them, as it does for the [cache](#caching-equivalent-mutants--build-tags): helpers, `TestMain`, variables, imports, build constraints, files in `testdata/`, files embedded by tests, and local packages that only tests import. So do test files that were added, deleted, or renamed, and tests that were deleted or renamed. Blank lines and comments between the functions do not count.
- **Unknown coverage:** Some positions, such as initializers of package variables, are not measured by the coverage. Any changed test of the package selects their mutants.
- **Lost coverage:** A mutant that a changed test does not reach any more is selected too if an earlier run, with the same code in the mutated function, used that test to evaluate it. This also applies if the test was deleted, or excluded by build constraints. The mutant is then evaluated with the tests that are left, or reported as `NoCoverage`, and counts for `--min-score` and `--fail-on-survived` like any other. Only the cache can tell this, because the coverage of the base commit is not measured: without a result from before the change (or with `--no-cache`), such mutants are not selected. To be sure to have one, run `gomutator` on the base first, or keep the cache between CI runs.
- **Weaker tests:** If a changed test detected a mutant in an earlier run, with the same code in the mutated function, and it now is `Survived` or `NoCoverage`, a warning on `stderr` names it. This depends on the cache in the same way, so no warning does not mean that nothing was lost. All earlier results that the cache has count, for the selection as well, so repeating the run selects and names the same mutants. In return, a mutant can also be selected, and fail `--fail-on-survived`, because of a version of the test that is older than the base or from another branch.
- **With `--cross-package`:** A changed test also selects the mutants that it covers in other packages, as far as it is used to evaluate them.
- **Cost:** It takes the coverage to know which mutants to evaluate, so it is measured in every run for the packages that are evaluated with changed tests. The verdicts are reused as usual. If `--time-budget` is reached before that, all mutants of the package that may be selected are `Pending`. `--mutants-per-line` applies to the mutants that are selected in the end.

### Re-checking Single Mutants (`--only`)

After adding a test for a survivor, evaluate just that mutant instead of everything the test change affects:

```bash
gomutator run --format json --output report.json ./...   # each mutant has an "id"
gomutator run --only <id> --fail-on-survived ./...       # exits 0 once the mutant is detected
```

- **Keys:** `--only` takes the exact `id` of a mutant from the `json` or `agent` report. It contains no line numbers, so it stays valid when code moves or other functions change. Pass several with commas or by repeating the flag.
- **Scope:** Only the selected mutants are evaluated, listed, scored, and checked by `--min-score` and `--fail-on-survived`. The cached results of all other mutants are kept. The selected ones are reused too if nothing relevant changed; add `--no-cache` to force them to run again.
- **Keys that match nothing:** A key that no mutant in the given packages has (or whose mutant is left out by `--mutators` or `--exclude-files`) is an error (exit code `1`), so a stale key cannot pass a gate unnoticed. A mutant ignored by a directive or `--skip-calls` can be selected, but stays `Ignored`.
- **With `--since`:** A mutant must match both. A selected mutant outside the changes (with `--include-test-changes`, also not covered by a changed test) is left out with a warning; if none is left, that is an error.
- **With `--dry-run`:** Lists the selected mutants without evaluating them.

### Limiting the Time (`--time-budget` & `--mutants-per-line`)

```bash
gomutator run --time-budget 5m ./...        # stop after 5 minutes; run it again to go on
gomutator run --mutants-per-line 1 ./...    # a quick look at the whole module
```

**`--time-budget <duration>`** limits the time of the whole run, from loading the packages to the last mutant.

- **When the time is up:** No other package or mutant is started. What has been started is finished (a build, a coverage measurement, the mutants being evaluated), so that every verdict is the same as without a budget. The run therefore takes somewhat longer than the budget.
- **The other mutants** are `Pending`. They are not part of the score, the quality gates do not look at them, and a warning on `stderr` says how many there are. As long as there are `Pending` mutants, `text` and `github` mark the score as provisional: `Score: 81.2% of 1760 (excluding CompileError and Pending) (provisional: 340 of 2,100 mutants are pending)`.
- **Going on:** The verdicts are saved, so running the same command again reuses them and spends its time on the other mutants (not with `--no-cache`). Results that can be reused without a build are used even after the time is up.
- **Order:** The packages with the fewest mutants come first, and in each package the mutants with the fastest tests.
- **How long:** The budget has to be longer than it takes to build a package, to measure its coverage, and to run its tests a few times in record mode. Otherwise, no run gets to its mutants, and repeating it does not help.

**`--mutants-per-line <n>`** evaluates at most `n` of the mutants of each line, because those of the same line often show the same gap.

- **Which ones:** The line of a mutant is the one on which the changed expression or statement starts. Mutants are preferred by operator, in the order `ROR`, `COND`, `AOR`, `LOR`, `NOT`, `ZERO`, `STMT`, and then by `id`. [Equivalent mutants](#caching-equivalent-mutants--build-tags) come last. The choice is the same in every run, so the cached results can be reused. Ignored mutants do not count.
- **The others** are `Pending` and not part of the score, also if there are cached results for them. These are kept, so with a higher limit or none, only the mutants without a result are evaluated.
- **With `--only`:** It has no effect, so every mutant that you name is evaluated.

`text` and `github` print the number of mutants for each reason at the end. In `json`, it is the `statusReason` of the mutant, and `agent` has the counts `pendingTimeBudget` and `pendingMutantsPerLine` in `summary`.

### Coding Agents (`--format agent` & `init-skill`)

`gomutator init-skill` installs two [Agent Skills](https://agentskills.io) into a project, so that a coding agent can find and close the gaps of a branch on its own: [`gomutator`](skills/gomutator/SKILL.md) (how to run and configure the tool) and [`mutation-test-loop`](skills/mutation-test-loop/SKILL.md) (find gaps, add tests, check again).

```bash
gomutator init-skill                       # into .claude/skills
gomutator init-skill --dir path/to/skills  # for agents that read another directory
gomutator init-skill --force               # overwrite skills that differ, for example after an upgrade
```

Files that are up to date are left alone. If an installed skill differs and `--force` is not given, nothing is written and the exit code is `1`.

`--format agent` writes only what a coding agent needs to close the gaps. Detected mutants are just counted in `summary`, and the undetected ones (`Survived` or `NoCoverage`) are the entries of `gaps`. The source of each function is written once, in `functions`, and the `ref` of a gap is its key there:

```json
{
  "schemaVersion": "2",
  "tool": { "name": "gomutator", "version": "…" },
  "summary": {
    "score": 88.23529411764706,
    "total": 34,
    "killed": 30,
    "survived": 4,
    …
    "equivalent": 0,
    "gapsShown": 4,
    "gapsTotal": 4
  },
  "functions": {
    "f2": {
      "file": "sample.go",
      "name": "IsAdult",
      "startLine": 18,
      "endLine": 20,
      "source": "func IsAdult(age int) bool {\n\treturn age >= 18\n}"
    },
    …
  },
  "gaps": [
    {
      "id": "8f93572ab748d33f95e856267f352239",
      "package": "example.com/sample",
      "file": "sample.go",
      "line": 19,
      "col": 13,
      "mutator": "ROR",
      "original": ">=",
      "replacement": ">",
      "status": "Survived",
      "gapKind": "not_infected",
      "statusReason": "value unchanged while recording",
      "hint": "Tests run this code, but none changed the value here. Add an input for which …",
      "coveringTests": ["TestIsAdult"],
      "enclosingFunction": { "ref": "f2", "name": "IsAdult", "startLine": 18, "endLine": 20 }
    },
    …
  ]
}
```

| `gapKind` | Meaning | What to do |
|---|---|---|
| `not_reached` | No test runs the code (`NoCoverage`) | Add a test that reaches it |
| `not_infected` | Tests run the code, but none changed the value there | Add an input for which the original and the replacement differ |
| `not_detected` | Tests run the code, but none fails | Strengthen an assertion |
| `equivalent` | [No test can detect it](#caching-equivalent-mutants--build-tags). Only listed with `--gap-kind equivalent` | Write no test; ignore it with a directive if it must not lower the score |

Two flags choose which gaps are listed. They change neither the counts of the mutants nor the score, and `--min-score` and `--fail-on-survived` look at all mutants with or without them:

```bash
gomutator run --format agent --max-gaps 20 ./...            # the most useful gaps, about 20 of them
gomutator run --format agent --gap-kind equivalent ./...    # what to ignore for a quality gate
```

- **`--gap-kind <kinds>`** lists only the gaps of these kinds. By default, these are all but `equivalent`. `summary.equivalent` has the number of `equivalent` gaps in any case; they are part of `survived`.
- **`--max-gaps <n>`** lists at most `n` gaps and does not split functions: the list ends before the first function whose gaps do not all fit. There are more than `n` only if the first function alone has more, because then all of its gaps are listed. Gaps outside of functions are kept together by line.
- **Order:** The gaps of a function are next to each other. Functions with a `not_detected` gap come first, then those with `not_infected`, `not_reached`, and `equivalent`, each by file and line. So with `--max-gaps`, the list is the beginning of the full one.
- **Counts:** `summary.gapsTotal` is the number of gaps of the selected kinds, before `--max-gaps`, and `summary.gapsShown` is the number of entries in `gaps`. If it is smaller, run the command again after closing these gaps to see the next ones.

About the fields:

- `file` is relative to the working directory, and `col` counts bytes, as in the messages of the `go` command.
- `coveringTests` lists at most 20 names (`coveringTestsOmitted` has the number of the others), and the `source` of a function longer than 60 lines is cut down to the part around the mutant. Gaps in different lines of such a function can therefore refer to different entries of `functions`, with the same name and lines but another `source`. `enclosingFunction` is missing for code outside of functions.
- `summary.score` is `null` if there is no mutant to score. With `--dry-run`, `gaps` is empty and the mutants are only counted as `pending`. This count includes the mutants not evaluated because of `--time-budget` or `--mutants-per-line`; if there are any, `pendingTimeBudget` and `pendingMutantsPerLine` say how many.
- `schemaVersion` changes when a field is removed or its meaning changes. In version `2`, the source moved from the gaps to `functions`, and `equivalent` gaps are no longer listed by default. After an upgrade, run `gomutator init-skill --force`, so that the installed skills describe the format of the new version.

### Ignoring Mutants & Controlling Scope

#### Inline Directives

Use comments to ignore intentional survivors (equivalent mutants, defensive checks, telemetry). Ignored mutants are not executed, appear as `Ignored` with your reason, and do not count toward the score. Because directives are comments, editing them does not invalidate cached results.

```go
func Clamp(x, lo, hi int) int {
	if x < lo { //gomutator:ignore ROR:<= equivalent when x == lo
		return lo
	}
	//gomutator:ignore STMT metrics only; no behavioral impact
	metrics.Inc("clamp")
	return x
}

//gomutator:ignore all startup-only defensive check
func mustConfig() Config { ... }
```

- **Syntax:** `//gomutator:ignore <target,…|all> <reason>` (no space after `//`; reason is required) or `//gomutator:file-ignore <target,…|all> <reason>` anywhere in a file.
- **Fine-grained targeting:** Narrow by replacement (`ROR:<=`, `COND:true`, `AOR:-`, `LOR:&&`) or `original→replacement` (`AOR:%→*`, `AOR:-→+`, `LOR:&&→||`, `ROR:==→*`; `->` works too). The single-operator form matches the right-hand side of `→`; if a directive like `AOR:-` sits on a scope containing an unignored `- → +` mutant, `gomutator` prints a warning so you can disambiguate with `AOR:+→-` or `AOR:-→+`.
- **Scope rules:**
  - *End of line:* Mutants on that line, plus `STMT` mutants of statements starting or ending on that line.
  - *Own line:* The following line (after any consecutive comments) and the full statement starting there—stopping before the body of `if`/`for`/`switch`/`select`/`case` and excluding function-literal bodies.
  - *Doc comment:* Applies to the entire top-level declaration (or single spec inside top-level `var (...)`).
- Invalid directives or directives matching nothing emit warnings (unused-directive warnings are suppressed when `--mutators` restricts the active set).

#### Bulk Exclusions (`--exclude-files` & `--skip-calls`)

```bash
# Omit generated code, mocks, and legacy directories completely
gomutator run --exclude-files '*_gen.go,mock_*.go,internal/legacy/' ./...

# Skip default logging calls plus custom metrics calls in STMT
gomutator run --skip-calls default,example.com/metrics.Inc ./...
```

- **`--exclude-files`:** Patterns without `/` match file basenames (`*_gen.go`); patterns with `/` match paths relative to the working directory (`./main.go`, `cmd/**/main.go`). Trailing `/` matches subtrees. Patterns are case-sensitive (`\` is also accepted on Windows), and unmatched patterns emit a warning.
- **`--skip-calls`:** Prevents `STMT` from deleting standalone calls to matching functions/methods (still mutates arguments like `a+b`). The default list skips standard logging: `log.Print*`, `log.Logger.Print*`, and `log/slog` (`Debug*`, `Info*`, `Warn*`, `Error*`, `Log*` and their `Logger` methods). It intentionally does **not** skip `fmt.Print*`, `fmt.Fprint*`, `log.Fatal*`, `log.Panic*`, or logger config calls.
  - **Side-effect guard:** Calls whose receiver or arguments contain other function calls (except type conversions and pure builtins like `len`), channel receives, or function literals are still mutated (e.g. `log.Println(q.Pop())` or `slog.Info("x", slog.String("k", v))`).
  - Write full package paths (`log/slog.Info`, not `slog.Info`). `*` does not cross `.` (`Inc*` will not match `Income.Save`).
- Neither `--exclude-files` nor `--skip-calls` invalidates the cache.

### Cross-Package Testing

By default, mutants are evaluated only with their own package's tests. Pass `--cross-package` to include tests from other specified packages that link the mutated package (including test-only packages like `e2e`):

| Mode | Mutants evaluated by other packages' tests | Best for |
|---|---|---|
| *(default)* | None | Fast unit-level runs |
| `--cross-package=uncovered` | Only mutants with no coverage in their own package | Pairing with `--since` to avoid measuring downstream coverage unnecessarily |
| `--cross-package` / `--cross-package=all` | Both uncovered mutants and survivors of their own package's tests | Maximum detection across integration/e2e suites |

Switching modes re-verifies affected cached entries. Downstream test packages that fail to compile or measure coverage print a warning and are skipped.

### Caching, Equivalent Mutants & Build Tags

- **Incremental cache:** Uses position-independent mutant IDs and per-function AST hashes, so moving functions or editing unrelated code preserves cached verdicts. Automatically invalidates on changes to imported packages, local `replace` targets, `go.work` modules, `go:embed` files, non-Go files (`.c`, `.s`, `.h`, `.syso`), `testdata` (following symlinks/junctions), external module versions, Go version, `GOFLAGS`, or the `gomutator` binary/version. Use `go build -trimpath` for reproducible dev binary hashes across directories. If `GOFLAGS` contains `-modfile` or `-overlay`, nothing is reused or saved (with a warning), because changes to the files they point to cannot be tracked.
- **Cache directory:** By default, all worktrees of a repository share one. See [Cache Directory & Worktrees](#cache-directory--worktrees).
- **Cache size:** The cache looks after itself. Saving combines files and keeps the results for the 32 states of a package (versions of its code and tests, such as those of several branches) that were saved last. At the end of a run, once a day, results that were not used for 30 days are removed, and then those not used for the longest time while the files take up more than 1 GiB. Within a package, the oldest results always go first, because an old one must not outlive a newer one that contradicts it. So results that are not used stay for as long as older ones of the package are. Two environment variables change these limits; `0` turns a limit off, and with an invalid value, a run prints a warning and uses the default:

  | Variable | Default | Examples |
  |---|---|---|
  | `GOMUTATOR_CACHE_TTL` | `30d` | `7d`, `12h`. Uses are recorded only every 3 days, so a shorter limit can also remove results that are in use |
  | `GOMUTATOR_CACHE_MAX` | `1GiB` | `500MB` (powers of 1000), `2GiB` or `2G` (powers of 1024), `1073741824` |

- **Managing the cache:** These commands use the same [directory](#cache-directory--worktrees) as `gomutator run`, so they take `--cache-dir`, `GOMUTATOR_CACHE_DIR`, and the [configuration file](#configuration-file-gomutatoryaml) (also `--config` and `--no-config`) too. By default, they are about the results of all worktrees. None of them creates the directory.

  | Command | Description |
  |---|---|
  | `gomutator cache dir` | Print the path of the cache directory that a run writes to, and nothing else |
  | `gomutator cache info` | Print the directory, why it is that one, and the seed directory if there is one. Then the number of packages, states, and files, the size, when the results were last used, and the limits |
  | `gomutator cache prune` | Apply the limits and combine files now, and print what was removed. With an invalid limit, it exits with code `1` and removes nothing |
  | `gomutator cache clean` | Remove all results. Only files that `gomutator` has saved in the current format are removed, so other files in the directory are safe |
- **Resuming interrupted runs:** Results are saved each time a package is finished. If a run is interrupted (Ctrl-C, a CI timeout) or fails in a later package, run the same command again: finished packages are reused, and evaluation continues with the package that was in progress, which starts over. In CI, this needs the cache directory (`.gomutator/`) to be kept between runs. With `--no-cache`, results are saved only when the whole run succeeds.
- **Equivalent mutants:** `gomutator` statically identifies mutants of comparisons (`ROR`, and `COND` if the whole condition is a comparison) that cannot change behavior. They are **not run** (even with `--no-infection`), reported as `Survived` with `equivalent, not run`, and still counted in the score unless ignored with `//gomutator:ignore`. Only what the types and the syntax prove counts, so other equivalent mutants are still executed:

  | Code | Example | Not included |
  |---|---|---|
  | `len` or `cap` compared with `0`, a string with `""`, or an integer with the least or greatest value of its type | `len(s) > 0` → `len(s) != 0`; for a `byte`, `b < 255` → `b != 255` | Methods such as `b.Len() > 0`; the greatest value of `uint` and `uintptr`, and both limits of `int`, because their sizes depend on the platform |
  | An `if` without `else` that only sets an integer variable to the value it is compared with | `if x < c { x = c }`: `<` → `<=` | Anything but local variables and constants (fields, elements, package variables, calls); variables whose address is taken or that a closure uses |
  | A loop that counts up to a limit that does not change, and that it provably starts at or below | `for i := 0; i < len(s); i++`: `<` → `!=` | A signed variable as the limit, because it can be negative; the same variables as above; loops that also assign to the counter or to the limit |
- **Build tags:** Pass build tags via `GOFLAGS` (there is no `-tags` flag):
  ```bash
  GOFLAGS=-tags=integration gomutator run ./...
  ```
  ```powershell
  $env:GOFLAGS = '-tags=integration'; gomutator run ./...; Remove-Item Env:GOFLAGS
  ```
  `GOFLAGS` is part of the cache key, and the results for each value are kept side by side, so alternating tags reuses them. Packages whose test files are all excluded by build tags are reported as `NoCoverage` with a warning.
- **Modules older than Go 1.18:** The code that `gomutator` embeds uses generics, so the packages of a module whose `go` line is below `1.18` (or missing) are compiled with `-gcflags=<package>=-lang=go1.18` in the test binaries with mutants. This does not change what the code does: loop variables, for example, keep their meaning from before Go 1.22. `go vet`, which `go test` runs too, is turned off for these binaries. If you also set `-gcflags` in `GOFLAGS` (such as `-gcflags=all=-l`), it has no effect on these packages, because the `go` command uses only the last `-gcflags` that match a package. Use Go 1.26.3 or later for such modules: up to 1.26.2, `go test -cover`, with which `gomutator` measures the coverage, gives loop variables the new meaning in modules below `go 1.22`, so tests that depend on the old one fail there.

### Cache Directory & Worktrees

The results are kept in the first of these that applies:

| | Directory | When |
|---|---|---|
| 1 | `--cache-dir <dir>` | The flag is given |
| 2 | `GOMUTATOR_CACHE_DIR` | The environment variable is set |
| 3 | `cache-dir` of the [configuration file](#configuration-file-gomutatoryaml) | The file has this key |
| 4 | `.gomutator/` in the current directory | In a CI job: `GITHUB_ACTIONS`, `GITLAB_CI`, `CIRCLECI`, `BUILDKITE`, or `TF_BUILD` is set. `CI` alone does not count, because tools and sandboxes on a developer's machine often set it |
| 5 | `<git-common-dir>/gomutator/` | In a Git repository. This is usually `.git/gomutator/` of the main worktree (see `git rev-parse --git-common-dir`). `gomutator` finds it without running `git` |
| 6 | `.gomutator/` in the current directory | Otherwise |

- **Sharing between worktrees:** With the default (5), a run in one worktree uses the results of all others. A package with the same code, tests, and dependencies as in any of them is reused as a whole, without building or testing. After a change, the results of the functions and tests that are still the same are reused, whichever branch they are from. The results are saved side by side, so switching between branches or worktrees loses nothing, and different modules in a repository can share the directory too.
- **Runs at the same time:** Any number of runs can use the same directory. They do not wait for each other or overwrite each other's results. A run prints a warning when it starts if another one is using the directory, because the load of both can slow the tests down and make more of them run again.
- **Read-only repositories:** Some sandboxes and containers only allow changes to the worktree and not to `.git` of the main one. If a run cannot write to `<git-common-dir>/gomutator/`, it prints one line about it, saves its results to `.gomutator/` in the current directory, and still reads those in the shared directory (the seed). `gomutator cache prune` and `clean` then change only `.gomutator/`. To find out whether they can write, the commands create an empty file and remove it at once.
- **Choosing a directory (1 to 3):** It is created if needed. If it cannot be written to, the run stops with exit code `1` before any test. Use a directory that holds nothing else, because `gomutator` puts a `.gitignore` in it that ignores everything.
- **Upgrading:** Earlier versions used `.gomutator/` in the current directory also in a Git repository. It is not used any more there and can be deleted.

### Parallelism, Isolation & Caveats

A verdict of `Killed` or `Timeout` always comes from a test that ran alone (`-test.run=^TestX$`) in its own process. Every launch has a fresh temporary directory (`TMPDIR`, or `TMP`/`TEMP` on Windows) and automatic process-tree cleanup (process group on Unix; Job Object on Windows).

- **Several tests in one process:** To start fewer processes, the tests of a mutant first run together: those that take up to 0.1 seconds in total, then those up to 1 second, and so on, so that slow tests come last. If they pass, they all count as passed. If one fails, it runs again alone, and only that decides. If it is not clear which one failed, or the process reaches a limit, the tests run one at a time. If it was the `hit limit`, they run together again, with more time, once one of them has shown that the loop ends.
  - A test may pass only because of what another one has done before in the same process, such as filling a cache or changing a global variable. A mutant that only a test alone would detect is then `Survived`. `go test` runs all tests of a package in one process too.
  - A mutant that makes a test fail together with others, but not alone, is `Survived` as well, and a warning names it, because `go test` may detect it.
  - `--isolate-tests` runs every test in its own process, so that neither can happen. It usually takes longer, and the cached results of the two modes are kept apart.
- **Map iteration order:** The order of a `range` over a map is random in Go, so a mutant that only shows with some order would be detected in one run and survive the next. Every launch with a mutant therefore iterates in ascending key order, and a test that reaches such a `range` has to pass in descending order too. If a mutant is detected only in descending order, it is `Killed`, and a warning names it, because `go test` may detect it only sometimes; a test that checks all elements, whatever their order, fixes that. This needs Go 1.23 or later in `go.mod` and covers the non-test files of the packages that have mutants in the run. Ranges elsewhere, such as in test files and dependencies, keep the random order, and a test that does not pass in a fixed order even without a mutant is not run in that order.
- **Handling flaky or contending tests:** Under `--parallel`, tests sharing fixed ports, external files, or tight timing can interfere, and some tests do not do the same each time because of time or random numbers. Any failure—or any timeout that used `< 50%` CPU or is marked `hit limit`—is confirmed by re-running with no other test binary active; passing 3 times consecutively discards the failure (once is enough after a `hit limit`, which then just was a loop that takes longer). After a launch is killed on timeout, the next failure is ignored in case of leftover external state. Tests known to be contended always run alone. Those that passed under concurrency, or together with others in one process, are re-checked serially within a time budget (unchecked survivors are not cached; `--parallel 1` avoids contention altogether).
- **Tests that fail alone:** Order-dependent tests that still fail when retried alone are never used solo; mutants they cover fall back to running all tests of the package together serially.
- **Practical caveats:**
  - **Heavy `TestMain` / init:** Coverage and recording launch each test individually (3–5 times), and every mutant needs at least one launch, so packages with a slow `TestMain` pay per-launch overhead (more with `--isolate-tests`).
  - **Parallel load & timeouts:** Default `--parallel` is `min(CPUs, 6)`. Multi-core tests running side-by-side can hit auto timeouts (`3 × measured + 5s`); lower `--parallel` or pass `--timeout`. Cached `Timeout` verdicts are automatically re-evaluated if a later run increases the timeout, including those marked `hit limit`.
  - **Isolated temp directories:** Each launch starts with an empty temp dir (~13 characters longer than the parent path). Tests expecting pre-populated files in `TMPDIR` will fail, and Unix socket tests near the ~100-char path limit may need a shorter `TMPDIR` (e.g. `TMPDIR=/tmp`).
  - **Child processes:** Descendants on Unix that call `setsid` or `setpgid` cannot be stopped automatically by the process group.

## How It Works

For each target package, `gomutator` runs a six-stage pipeline:

1. **Instrument** — Loads and type-checks target packages, generates mutant-switched copies and a small runtime helper in a temporary directory, and feeds them to `go` via `-overlay`. Original files are never modified.
2. **Reuse** — If the package hash (code, tests, dependencies, `testdata`, `GOFLAGS`, toolchain) is unchanged, reuses cached verdicts and skips building/testing.
3. **Measure coverage** — Builds an unmutated coverage binary and runs each test individually to map mutants to covering tests, then reuses per-mutant cached results for unchanged functions/tests.
4. **Build switch binary** — Compiles one test binary embedding all mutants for the package. If compilation fails, offending sites are pinpointed (by error position or bisection), marked `CompileError`, and excluded.
5. **Record infection** — Runs each covering test with no mutant active in record mode (twice in natural map order, plus ascending/descending map order if the test hits a wrapped map range) to find which mutants actually change runtime values, and how often the test evaluates each mutation site. If map-range wrapping breaks a test (e.g. allocation counting or stack inspection), wrappers are automatically removed with a warning.
6. **Evaluate** — Runs only infecting tests and fast tests (`< 0.5s`), shortest first, stopping at the first confirmed failure or timeout. Several tests run [in one process](#parallelism-isolation--caveats) first, unless `--isolate-tests` is given. A launch that seems to be in an endless loop is stopped as `Timeout` (marked `hit limit`) long before its time limit. Two things must come together: it has evaluated the site of the mutant more than 100 times as often as recorded (and more than 10,000 times), and it has run for at least 3 times the duration of the test and 1/16 of the time limit (about 0.3s for a fast test). It is then run again with nothing else running and at least 2s, and only if it exceeds both limits again, it is a `Timeout`. So a loop that only gets longer and ends within that time is left to the tests, and the other tests of that mutant get at least 2s from the start. Because an endless loop may allocate memory all that time, this second launch runs with `GOMEMLIMIT=512MiB`, a soft limit that only makes the garbage collector run more often, unless you have set `GOMEMLIMIT` yourself. Maps are iterated in a [fixed order](#parallelism-isolation--caveats). Mutants with no infecting test and passing fast tests are reported as `Survived` (`value unchanged while recording`). Pass `--no-infection` to bypass infection filtering, and with it the early stop of endless loops, for troubleshooting.

## Development

Run lint (`gofmt`, `go vet`, and `golangci-lint` with the rules in `.golangci.yml`) and tests using the same command CI executes:

```bash
go run ./tools/check                     # lint + all tests
go run ./tools/check -lint               # lint only
go run ./tools/check -short              # lint + tests skipping real go builds
go run ./tools/check ./internal/runner   # lint + tests for specific packages
```

- `golangci-lint` is pinned in `.golangci-lint-version`. If the one in `PATH` is another version, the first run builds the pinned one with `go install` and keeps it in the user cache directory, which takes a minute or so.
- On Windows, pointing `TMP` to an antivirus-excluded directory speeds up `go test ./...`.
- When running `gomutator` on itself, set `GOMUTATOR_TEST_SLOTS=1` so `internal/runner` tests run serially and do not distort auto-computed timeouts:
  ```bash
  GOMUTATOR_TEST_SLOTS=1 ./gomutator run --since main ./...
  ```
- The sample target module in `testdata/sample` has its own `go.mod` and is tested separately:
  ```bash
  cd testdata/sample && go test ./...
  ```

### Benchmarks (Manual)

Compare verdicts, wall time, CPU time, and max RSS between two Git commits on pinned versions of [gin](https://github.com/gin-gonic/gin) and [chi](https://github.com/go-chi/chi) (not run in CI):

```bash
go run ./tools/bench                                    # HEAD vs main (gin + chi; >30 min)
go run ./tools/bench --base <ref> --head <ref>          # any two commits
go run ./tools/bench --targets sample                   # fast sanity check on testdata/sample
go run ./tools/bench --targets chi --pkg ./middleware   # subset of packages
go run ./tools/bench --runs 3 --cpus 4 --wait-idle 10m  # lower-noise timings (Linux)
```

Commit changes before benchmarking (both revisions are built from Git commits). On Windows, `gin` and `chi` require `--allow-windows` (or running in WSL/Linux) because their tests open listening sockets.

### Project Layout

| Path | Responsibility |
|---|---|
| `action.yml` | GitHub Action |
| `cmd/gomutator` | CLI argument parsing, configuration file, progress display, exit handling, and `init-skill` |
| `internal/mutators` | Pure AST/type-checked mutation generators (`ROR`, `AOR`, `LOR`, `NOT`, `COND`, `STMT`, `ZERO`) and `--skip-calls` matching |
| `internal/instrument` | Mutant-switching source rewriting, `-overlay` generation, inline directives, and static equivalence detection |
| `internal/identity` | Position-independent `MutantKey` and per-function AST `ScopeHash` |
| `internal/coverage` | Per-test coverage measurement |
| `internal/runner` | Build orchestration, infection recording, parallel evaluation, contention handling, and reuse |
| `internal/proctree` | Process-tree termination (Unix process groups / Windows Job Objects) and isolated temp dirs |
| `internal/cache` | Cache persistence and invalidation |
| `internal/diff` | `git diff` span extraction for `--since` |
| `internal/report` | `text`, `json` (mutation-testing-elements), `github`, and `agent` output formatters |
| `skills` | Agent Skills installed by `gomutator init-skill` |
| `tools/check` | Unified lint + test runner for local dev and CI |
| `tools/bench` | Manual revision-vs-revision benchmark harness |
| `testdata/sample` | Standalone sample Go module for testing and demos |

Package `doc.go` files document internal design details—start with [`internal/runner/doc.go`](internal/runner/doc.go).

## Acknowledgments

`gomutator` is modeled on [mizchi/mutator](https://github.com/mizchi/mutator) (stable IDs, per-function hashes, and caching) and draws ideas from [mutest](https://github.com/fchimpan/mutest) (overlay-based mutant switching), [gorgon](https://github.com/aclfe/gorgon) (bisecting build-breaking mutants), [mutago](https://github.com/quality-gates/mutago) and [turango](https://github.com/jh125486/turango) (per-test coverage), and [gremlins](https://github.com/go-gremlins/gremlins) (Windows process cleanup).

## License

[MIT](LICENSE)
