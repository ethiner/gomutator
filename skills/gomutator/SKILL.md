---
name: gomutator
description: Run and configure gomutator, a mutation testing tool for Go that finds code whose behavior no test checks. Use when asked to run mutation tests on a Go module, read gomutator results, choose its flags, set up a quality gate, or ignore a mutant.
---

# gomutator

`gomutator` changes the code in small ways (mutants) and runs the tests against each change. A mutant that no test notices is a gap in the tests. It never modifies source files.

To close the gaps of a branch step by step, use the `mutation-test-loop` skill.

## Run

Run it from the module root. The tests must pass first.

```bash
gomutator run --since main --format agent ./...   # only what changed since main
gomutator run --format agent ./internal/foo       # one package
gomutator run --only <id> --format agent ./...    # one mutant, by the id of a gap
gomutator run --format agent --max-gaps 20 ./...  # a short list, if there are many gaps
gomutator run --dry-run ./...                     # only list the mutants; runs no tests
```

If the command is missing: `go install github.com/ethiner/gomutator/cmd/gomutator@latest`

A run over a whole module can take many minutes. Prefer `--since` or a few packages.

| Flag | Use |
|---|---|
| `--since <ref>` | Only mutants on lines changed since the common ancestor with `<ref>`, including uncommitted and untracked files |
| `--include-test-changes` | With `--since`, also the mutants covered by a changed test, to see whether a change to the tests makes them weaker. Mutants that the test no longer reaches are only found if the cache has a result from before the change. Not with `--dry-run` |
| `--only <id,...>` | Only these mutants. An id that matches nothing is an error |
| `--format agent` | Compact JSON with the gaps. Others: `text` (default), `json` (HTML viewer), `github` (annotations) |
| `--max-gaps <n>` | With `--format agent`, list at most `<n>` gaps, the most useful ones first. The gaps of a function are never split, so there are more if the first function alone has more |
| `--gap-kind <kind,...>` | With `--format agent`, list only the gaps of these kinds (see below). Default: all but `equivalent` |
| `--output <path>` | Write the results to a file |
| `--cross-package=uncovered` | Also run the tests of other packages, for mutants that their own package's tests do not reach |
| `--cross-package` | Also run them for mutants that survive their own package's tests (slower) |
| `--min-score <n>` | Exit with 2 if the score (0 to 100) is below `<n>` |
| `--fail-on-survived` | Exit with 2 if any mutant is undetected |
| `--time-budget <duration>` | Start nothing new after this time (such as `5m`). Run the same command again to go on with the mutants that are left |
| `--mutants-per-line <n>` | Evaluate at most `<n>` mutants for each line, for a quick look at a lot of code |
| `--mutators <list>` | Only some of `ROR` (comparisons), `AOR` (arithmetic), `LOR` (`&&` and `\|\|`), `NOT` (deleted `!`), `COND` (conditions), `STMT` (deleted statements), `ZERO` (zero return values) |
| `--exclude-files <globs>` | Leave files out, for example `'*_gen.go,internal/legacy/'` |
| `--config <path>`, `--no-config` | Use this configuration file, or none at all (see below) |

`gomutator help run` describes all flags.

## Configuration file

If the run prints `config: <path>` on stderr, the project has defaults for the flags in `.gomutator.yaml` (or `.gomutator.yml`). It is looked for from the current directory up to the root of the module, or up to the directory of `go.work`.

```yaml
packages: [./cmd/..., ./internal/...] # if the command names none
exclude-files: ["*_gen.go", internal/legacy/]
skip-calls: [default, example.com/metrics.Inc]
timeout: 30s
min-score: 80
```

- The keys are the names of the flags without the dashes, and `packages`. Lists are YAML lists, durations are strings, and switches are `true` or `false`. Values that start with `*` need quotes. An unknown key or a wrong type is an error that names the line.
- A flag on the command line replaces the key with its name, also if it is a list. To turn off what the file turns on, use `--cache`, `--infection`, or `--progress` for the `no-` keys, and the name with `no-` in front for the others, such as `--no-cross-package` or `--no-fail-on-survived`.
- Paths in the file are relative to its directory and cannot contain `..` in `exclude-files`, so keep the file in the root of the module.
- `since`, `include-test-changes`, `only`, `output`, and `dry-run` are for one run, so they cannot be in the file.

## Read the results

With `--format agent`, stdout is one JSON object (this describes `schemaVersion` `"2"`). Progress and warnings go to stderr.

- `summary`: the counts and the `score`, the percentage of detected mutants (`null` if there are none to score).
- `summary.pending`: mutants that were not evaluated, so it is not known whether they are gaps. `pendingTimeBudget` of them had no time left (`--time-budget`), and `pendingMutantsPerLine` were left out by `--mutants-per-line`. The score and the exit code do not take them into account.
- `gaps`: the undetected mutants. Each has an `id`, its position, `original` and `replacement`, `gapKind`, a `hint`, `coveringTests`, and the `enclosingFunction`. The gaps of a function are next to each other.
- `functions`: the source of the functions, each written once. `enclosingFunction.ref` of a gap is the key, such as `f1`. A function of more than 60 lines is cut down to the part around the gap, so it can have several entries.
- `summary.gapsShown` and `summary.gapsTotal`: the number of gaps in the list, and what it would be without `--max-gaps`. If they differ, there are more gaps than you see.
- `summary.equivalent`: the number of gaps of the kind `equivalent`. They are not in `gaps` unless you ask for them with `--gap-kind equivalent`.

| `gapKind` | Meaning |
|---|---|
| `not_reached` | No test runs the code |
| `not_infected` | Tests run the code, but no input makes the mutant differ from the original there |
| `not_detected` | Tests run the code, but none fails |
| `equivalent` | The mutant always behaves like the original, so no test can detect it. Not listed by default |

| Exit code | Meaning |
|---|---|
| `0` | Success. Without `--min-score` or `--fail-on-survived`, also when there are gaps |
| `1` | Usage or tool error, such as an unknown flag, an unknown id, or code that does not compile |
| `2` | `--min-score` or `--fail-on-survived` failed. The results are still written |
| `4` | The tests fail without any mutation. Fix them first |

## GitHub Actions

For a gate on pull requests, add `uses: ethiner/gomutator@v0.5.0` after `actions/checkout` and `actions/setup-go`, with `min-score` or `fail-on-survived`. It selects the changes of the pull request and caches the results; its inputs are in the README of gomutator.

## Ignore a mutant

Only for a change that no test could observe or that is not worth testing. A reason is required.

```go
if x < lo { //gomutator:ignore ROR:<→<= same result when x == lo
	return lo
}

//gomutator:ignore STMT metrics only
metrics.Inc("clamp")
```

- Form: `//gomutator:ignore <target,...|all> <reason>`, without a space after `//`.
- A target is a mutator (`STMT`), one replacement (`COND:true`), or an original and its replacement (`ROR:<→<=`, `AOR:-→+`, `LOR:&&→||`). Use the narrowest one, so that other mutants stay active. The `hint` of a gap has it ready to copy.
- At the end of a line it covers that line, on a line of its own the next statement, and in the doc comment of a function the whole function. `//gomutator:file-ignore` covers the file.
- Mutants of kind `equivalent` still lower the score and fail `--fail-on-survived` until they are ignored, although they are not listed by default. `--max-gaps` and `--gap-kind` have no effect on the score and the exit code.

## Notes

- **Cache:** results are kept and reused while the code and the tests stay the same. After an interruption, run the same command again to continue. `--no-cache` starts over.
- **`warning: the time budget of ... was reached`:** the verdicts so far are saved. Run the same command again to evaluate the other mutants. If the warning says that the run did not get as far as running a mutant, use a longer budget.
- **`warning: ... the tests changed since ... may have become weaker`:** with `--include-test-changes`, a changed test detected these mutants in an earlier run, but no test does now. Check whether the change dropped an assertion or an input that matters.
- **Cache directory:** all worktrees of a repository share `<git-common-dir>/gomutator/` (usually `.git/gomutator/` of the main one) without any setup, so a new worktree starts with the results of the others. Outside of Git, and in CI jobs (`GITHUB_ACTIONS`, `GITLAB_CI`, `CIRCLECI`, `BUILDKITE`, or `TF_BUILD` is set; `CI` alone does not count), it is `.gomutator/` in the current directory. `--cache-dir <dir>`, or else the environment variable `GOMUTATOR_CACHE_DIR`, or else `cache-dir` in the configuration file, chooses another one.
- **`notice: cannot write to the shared cache`:** nothing to fix. In a sandbox where `.git` is read-only, results are saved to `.gomutator/` in the current directory, and the shared ones are still read.
- **`warning: another gomutator run is using the same cache directory`:** the results are safe, but both runs are slower and more tests have to run again. Wait for the other run if you can.
- **Managing the cache:** `gomutator cache info` shows what it holds (`cache dir` only its path), `gomutator cache prune` removes old results now, and `gomutator cache clean` removes all of them, also those of the other worktrees. Old results are also removed automatically: those not used for `GOMUTATOR_CACHE_TTL` (default `30d`), and beyond a total size of `GOMUTATOR_CACHE_MAX` (default `1GiB`).
- **Flaky tests or too many timeouts:** lower the load with `--parallel 1`, or raise the limit with `--timeout 2m`.
- **`Timeout` with `(tests: 1; hit limit)`:** the mutation seemed to make a loop endless, so the test was stopped before the time limit: it evaluated the mutation site over 100 times as often as without the mutation (and over 10,000 times), and ran for much longer, twice, the second time for at least 2 seconds with nothing else running. If the loop would end, just slowly, raise `--timeout` to more than 16 times the time that the loop needs (the mutant is then evaluated again), or use `--no-infection`, which never stops a test early.
- **`warning: ... only when several tests ran together in one process`:** these mutants are `Survived`, because no test detects them alone. Usually, a test depends on what another one has left behind, such as a global variable. Write a test that detects the mutant by itself.
- **`warning: ... detected only with one iteration order of a map`:** these mutants are `Killed`, but `go test`, where the order is random, may miss them. Make the test check the result whatever the order, for example with an input for which the element that matters can come first or last.
- **`warning: ... passed when run again with nothing else running`:** these failures were not counted, so there is nothing to fix for the mutants. The tests named there do not do the same each time: because of other tests (a fixed port or file, load), or by themselves (map iteration order, time, random numbers).
- **A mutant that a test should detect is `Survived`:** the test may only pass because of what an earlier test did in the same process. `--isolate-tests` runs each one in its own process.
- **Windows:** in PowerShell 5.1, use `--output gaps.json` instead of `>`, which writes UTF-16.
- **`the directory is the root of a go.work workspace and is not in a module`:** `./...` matches nothing there. Give the modules, as the message shows: `gomutator run ./a/... ./b/...`.
- **Build tags:** there is no flag for them. Set `GOFLAGS=-tags=integration`.
- **Exit codes in scripts:** use the installed binary. `go run` turns every failure into `1`.
