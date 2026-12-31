---
name: verify-cache-soundness
description: "Model-check that gomutator never reuses or saves a cached result of a mutant that another result speaks against, in any order of concurrent runs, combining, removal and seed updates (internal/cache SegmentStore: segments, doubts, gaps, compact, cutFile, seed; chooseEntry and openDoubts in internal/runner). Use when a change touches internal/cache or the reuse of previous results in internal/runner, when a report shows a reused result that looks wrong, or when asked to verify the cache."
---

# Verify the soundness of the cache

`formal/cache/CacheReuse.tla` is a TLA+ model of how runs that share a cache directory reuse previous
results. TLC checks two properties in every order of the steps of a few processes:

- `ReuseSound`: no run reuses a result that another result, which the run could have found, speaks against.
  Otherwise the report says Survived or Killed for a mutant that the tests would decide differently now.
- `SaveSound`: no run saves a Survived with nothing Unchecked over a doubt that was on disk, that nothing
  settles, and that the run did not check itself. Otherwise the doubt is hidden, and every later run reuses
  the Survived.

`formal/cache/README.md` has the details: the bounds, what is not covered, and the findings so far. Read it
before you change the model.

## Findings

At the sync commit, there are no known violations: every check expects either no error or the violation of a
`break/...` check, which takes a guard out on purpose. The four findings that the model has made so far are
fixed, and each one is a `Break` switch now, so that the model notices if it comes back:

| Check | Violates | What the code did | Guard |
| --- | --- | --- | --- |
| `break/SettledForAll` | `ReuseSound` | a doubt that a result with the same package hash settles was dropped for all versions of the test | `hiddenDoubts` keeps it, with the version (`CandidateEntry.Settled`) |
| `break/KeepSeen` | `SaveSound` | a doubt that the run saw in stage 1 was not taken over if the stage 2 lookup gave up | `forget`, called by `loadStage2` |
| `break/GapSeedTime` | `ReuseSound` | a gap that drops the seed kept entries that a newer entry of the seed speaks against | `readStage2` extends the gap up to the newest segment of the seed |
| `break/HeldBack` | `ReuseSound` | an entry of the seed was not returned if the newest one of the store's own directory with its package hash was a doubt, also when it said the opposite of the result that was reused | `mergeEntries` returns it, and `Doubtful` rejects a Survived that the doubt is about |

`formal/cache/README.md` tells each one as a counterexample in the words of the code.

## Does a change touch the verified code?

The model describes the code at commit `943eda7d95eea593717c1ad73f879184f8f21a31` (the sync commit, also
`sync` in `formal/cache/checks.json`). These are the files and functions that it covers:

| File | Functions | In the model |
| --- | --- | --- |
| `internal/cache/segment.go` | `Current`, `chooseStage1`, `chooseFP` | `Stage1`, `LookUpStage1` |
| | `Candidates`, `loadStage2`, `readStage2`, `chooseStage2`, `gapOf`, `gap.covers` | `Stage2`, `LookUpStage2`, `GapOf`, `Covers` |
| | `load` (lists again; `complete`), `forget` | lookups as one step, `LookUpStage2Fails` |
| | `Save`, `save`, `unseenDoubts`, `carriedOver`, `cleanSurvived` | `ListToSave`, `WriteSegment`, `CarryOver`, `SaveTime` |
| | `CandidateEntry.Compare`, `mergeEntries`, `candidates`, `loadedSegment.entry`, `segment.drop`, `list`, `newestFirst` | `Newer`, `Merge`, `EntriesOf`, `Lift`, `Listed`, `Before` |
| | `maxWhole`, `maxPart`, `maxSegmentBytes` | `MaxOther`, `MaxStage1` |
| `internal/cache/doubt.go` | `EntriesOf`, `supersedes`, `verified`, `Settles`, `unsettled`, `Doubtful`, `history`, `condense`, `hiddenDoubts` | `EntriesOf`, `Supersedes`, `Verified`, `Settles`, `Unsettled`, `Doubtful`, `History`, `Condense`, `HiddenDoubts` |
| `internal/cache/compact.go` | `compact`, `combine` | `CompactRead`, `CompactWrite`, `CompactDelete` |
| `internal/cache/gc.go` | `packageFiles.cut`, `cutIsDone`, `tidy`, and what `prune` and `Clean` remove | `Cut`, `DeleteCutOff`, `CutIsDone` |
| `internal/cache/cache.go`, `store.go` | `Entry` (`Status`, `Unchecked`, `TestHashes`), `Plan`, `Update.QuietTests`, the `Store` interface | the statuses, `TestVer`, `Evaluated` |
| `internal/runner/candidates.go` | `chooseEntry`, `openDoubts`, `entriesOf` | `ChooseEntry`, `OpenDoubts` |
| `internal/runner/pkgrun.go` | `reuseAll`, `reuseSome`, and where `chooseEntry` and `markUnchecked(openDoubts(...))` are called | `LookUpStage1`, `LookUpStage2` |
| `internal/runner/runner.go` | `Run`: `Current`, then `Candidates`, then the evaluation; `Config.NoReuse` | the kinds of run (`Starts`) |
| `internal/runner/contention.go`, `evaluate.go`, `snapshot.go` | `markUnchecked`, `evaluator.recheck`, the `Update` that a run saves | `Evaluated`, the `Hint` guard |

The command below says which of these files differ from the sync commit. To see how:

    git diff 943eda7d95eea593717c1ad73f879184f8f21a31 -- internal/cache internal/runner

A change touches the verified code if it changes what one of these functions returns, the order of their
steps, or what a run knows when it calls them. Renames, comments, messages and tests do not.

## Run the check

    go run ./tools/modelcheck

It needs Java 11 or later and takes less than a minute. It prints one line for each check, and at the end
whether all of them did what `formal/cache/checks.json` says. Run it

- before you change covered code, to see where you start,
- after you have changed the model in the same way as the code (see below),
- and with `-deep`, which takes about ten minutes, before you move the sync commit.

A pass only says something about the code that the model describes. If the command reports changed files and
the model was not compared with them, the result is about the old code.

## Read the result

Run a check that failed again with `-run '^<name>$' -workers 1 -keep <dir>`. With one worker, TLC finds the
shortest counterexample, and the same one every time. That leaves `<dir>/<name>.cfg`, the configuration with
its switches, and `<dir>/<name>.out`, the output of TLC (a `/` in the name of a check is a `_` in the name of
the file).

If the `/statechart` skill is available, give it `formal/cache/CacheReuse.tla` and that configuration. For a
violation, it tells the shortest way to it in plain words. For a check that passes, it draws how the system
moves between states (use `formal/cache/chart.cfg`: the others have too many states to draw). The skill is
optional. Otherwise, read the counterexample in the `.out` file: it is the list of states after "The behavior
up to this point is", and each state has the name of the action that led to it and the values of the
variables of the model.

The checks fail in three ways. If several fail after a change, start with those that expect no error: a
property that is broken also changes what the `break/...` checks find, and they are as before once it holds
again.

- **A check that expects no error reports a violation.** Either the code (or your change to it) breaks the
  property, or the model is wrong. See the next section.
- **A `break/...` check reports no error, or another length.** The model no longer notices that a guard is
  gone. That is an error in the model or in the property, even if every other check passes: find out what
  changed, and do not accept the new result before you can say why the guard is still needed.
- **A `finding-N` check reports no error.** The finding is gone from the model. If the code was fixed, see
  "When a finding is fixed".

## A bug in the code or an error in the model?

Do not decide by reading. Replay the counterexample against the code:

1. Tell the counterexample in the words of the code: which run saved what (`Status`, `Unchecked`), with
   which package hash and time, in which directory, what was combined or cut off, and what the last run
   looked up and got.
2. Write a throwaway test in `internal/cache` that puts these segments on disk and makes the lookup or the
   Save of the last step. The helpers of the existing tests do most of it: `put` and `putEntry` write a
   segment with a time and writer, `survived` and `killed` make entries, `testClock` sets the time, `fpA`
   and `fpB` are package hashes, `compactNow` combines, and `p.cut` removes (`segment_test.go`,
   `compact_test.go`, `cut_test.go`, `doubt_test.go`, `gap_test.go`). A step that needs a file in use is in
   `segment_windows_test.go`.
   If you are checking a change, run the test on the code without the change too: a test that fails only
   with the change shows that the change is the cause.
3. If the code does what the counterexample says, it is a bug in the code. Report it with the
   counterexample and the test. Do not weaken the invariant, and do not remove the check. If the bug is not
   fixed at once, record it as a finding: a `finding-N` check that expects the violation, a section in
   `formal/cache/README.md`, and, if you can say what would fix it, a `Fix` switch in the model with a
   `finding-N/fixed` check that passes.
4. If the code does something else, the model is wrong at the first step where the two differ. Correct that
   definition, and run all checks again: a correction can make a `break/...` check pass that has to fail.

The same goes for the ghost state. If a counterexample is right about what the code does, but what it does is
fine, the property asks too much. Say exactly which case it should leave out and why that case is harmless,
write that into `formal/cache/README.md`, and check that every `break/...` check still fails.

Do not leave the throwaway test in the repository: either it becomes a real test with the fix, or it goes.

## Bring the model up to date

When covered code changes on purpose:

1. For each function that changed, find its definition in the table above and change it in the same way.
   Keep the names of the code. Whatever is one step in the model has to be one step in the code: if a
   change lets another process get in between, split the action.
2. If the change adds a guard (a condition without which a wrong result would be reused or saved), add a
   `Break` switch that takes it out, find the smallest configuration in which the model fails without it,
   and add a `break/...` check with the invariant and the length that TLC reports. A guard that nothing can
   make fail goes on the list in `formal/cache/README.md` of guards that the model would not miss.
3. If the change needs something that no configuration has (another limit, another kind of run), add a
   constant or a configuration. Keep the fast checks under a minute, and put larger bounds into a check with
   `"deep": true`.
4. Run `go run ./tools/modelcheck -deep`. Lengths of counterexamples can change when the model does: accept
   a new length only after reading the counterexample and finding that it still shows the guard missing.
5. Update the tables in `formal/cache/README.md` and in this file.
6. Move the sync commit, here, in `formal/cache/README.md` and in `checks.json`, to the commit that has the
   change. Do it only after you have gone through the whole diff of the covered files since the old sync
   commit and found each change either in the model or without effect on it. `go test ./tools/modelcheck`
   checks that the three places agree.

## When a finding is fixed

The model may have the fix as a `Fix` switch, which may differ from what the code does now. Compare them, make the
fixed behavior what the model does without a switch, and remove the `Fix` switch and the `finding-N` check.
Turn the old behavior into a `Break` switch with a `break/...` check where that shows a guard, so that the
model keeps noticing it, and move the finding in the table above and in `formal/cache/README.md` to those that
are fixed. The checks of other findings can have this `Fix` switch on: remove it there too. Then go on as in
"Bring the model up to date".

## What a pass does not say

The model has one mutant and one test, a few runs, and no evaluation of mutants: `formal/cache/README.md`
lists what is not covered. It does not replace `go run ./tools/check` or `TestVerifyReuse`
(`go test -tags verify ./internal/runner`), which run the real code.
