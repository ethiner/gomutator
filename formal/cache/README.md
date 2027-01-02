# Model of the reuse of previous results

`CacheReuse.tla` is a TLA+ model of how a run reuses the previous results of a mutant from a cache directory
that several processes share: `internal/cache.SegmentStore`, and `chooseEntry` and `openDoubts` in
`internal/runner`. TLC, the model checker of TLA+, tries every order in which a few runs, the process that
combines segments, the removal of old results and a second, read-only directory (the seed) can take their
steps, and checks two properties in every state that can be reached.

The model describes the code at commit `6388e87c2203ed1140ee45e0321bba91251e0aed` (`sync` in `checks.json`).

## Run it

    go run ./tools/modelcheck

It takes less than a minute and needs Java 11 or later (`-java`, or `java` in `PATH`). The first run
downloads `tla2tools.jar` 1.7.4 (TLC 2.19) to the user cache directory and checks its SHA-256; `-jar` uses a
file that is already there. Nothing is written to the repository.

    go run ./tools/modelcheck -deep           # also the checks with larger bounds, about ten minutes
    go run ./tools/modelcheck -run gap        # only the checks whose names match
    go run ./tools/modelcheck -keep <dir>     # keep the configurations and the output of TLC
    go run ./tools/modelcheck -list           # what each check has to find

`checks.json` lists the checks. Each one is a configuration (`*.cfg`, the bounds), optionally with guards of
the code taken out (`Break`) or changes to the code tried out (`Fix`; the model has none now), and what TLC
has to find: no error, or one invariant violated by a counterexample of a given length. The command fails if any
check finds something else, so it notices a model that has started to fail, a model that no longer fails where it
has to, and a finding that is gone. `go test ./tools/modelcheck` checks, without Java, that `checks.json` fits the files
around it.

The results below are from TLC 2.19 (tla2tools 1.7.4, rev 5a47802) with Java 17.0.3.1 on Windows 11.

## What is checked

Both properties are about one mutant of one package and the one test that covers it.

- **`ReuseSound`**: no run reuses a result that another result, which the run could have found, speaks
  against. A result must not be reused if it was removed, if there is a newer result with the same package
  hash, if it is a Survived and there is a doubt (a Survived whose test is Unchecked) that it does not
  supersede and that nothing settles for the version of the test that the run has, or, in stage 2, if the
  newest result with another package hash is newer and says the opposite (Killed against Survived).
  The harm: the report says Survived or Killed for a mutant that the tests would decide differently now.
- **`SaveSound`**: no run saves a Survived with nothing Unchecked over a doubt that was on disk when the run
  listed the directory to save, that nothing settles, and that the run did not check itself by running the
  test alone.
  The harm: the doubt is hidden behind a newer entry, and every later run reuses the Survived.

They are written in ghost state that the code does not have: `ideal` holds every entry that was ever saved,
with the entries that were on disk when its run listed the directory (`known`), and `forgot` the entries that
were removed. The properties never read the segments. So nothing that goes wrong between a Save and a lookup,
such as a segment that is combined, cut off or skipped because of a limit, can make them hold.

`SaveSound` asks who settles a doubt in the same two ways as the code. `openDoubts` is only a hint for the
evaluation, so a doubt is open unless any result settles it, whatever the version of the test. `Doubtful` and
`Entry.unsettled` decide about reuse, so only a result for the version of the test that the run has settles
it. Accordingly, a Survived that a run found by evaluating the mutant may rest on any result that settles the
doubt, and one that it reused only on a result for its version of the test.

"Newer" in the properties is what really happened if one of two entries was saved knowing the other
(`RefNewer`). Only for two entries that did not know each other do the time and the writer decide, as in the
code. This leaves out exactly the case that `SegmentStore.Save` documents: two runs that save at the very same
moment can miss each other.

## The model and the code

| Model | Code |
| --- | --- |
| `Newer` | `CandidateEntry.Compare` (`internal/cache/segment.go`) |
| `Lift`, `EntriesIn` | `loadedSegment.entry`, `segment.drop` (`segment.go`) |
| `Merge` | `mergeEntries` (`segment.go`); `HeldBack` in it is only for the `Break` switch |
| `EntriesOf` | `candidates` (`segment.go`), `EntriesOf` (`internal/cache/doubt.go`) |
| `History`, `Condense`, `HiddenDoubts` | `history`, `condense`, `hiddenDoubts` (`doubt.go`) |
| `repl`, `setl` | `CandidateEntry.Replaced`, and a test in `CandidateEntry.Settled` and not in `Unchecked` (`segment.go`). The version of the test that the code keeps there is `TestVer` of the package hash |
| `Supersedes`, `Verified`, `Settles`, `Unsettled`, `Doubtful` | `CandidateEntry.supersedes`, `Entry.verified`, `CandidateEntry.Settles`, `Entry.unsettled`, `CandidateEntry.Doubtful` (`doubt.go`) |
| `ChooseEntry`, `OpenDoubts` | `chooseEntry`, `openDoubts` (`internal/runner/candidates.go`) |
| `Listed`, `Before` | `SegmentStore.list`, `newestFirst` (`segment.go`) |
| `GapOf`, `Covers` | `gapOf`, `gap.covers` (`segment.go`) |
| `Stage1`, `LookUpStage1` | `chooseStage1`, `SegmentStore.Current` (`segment.go`), `reuseAll` (`internal/runner/pkgrun.go`), called from `Run` (`internal/runner/runner.go`) |
| `Stage2`, `LookUpStage2` | `chooseStage2`, `SegmentStore.readStage2`, `SegmentStore.loadStage2`, `SegmentStore.Candidates` (`segment.go`), then `chooseEntry` and `markUnchecked(openDoubts(...))` (`pkgrun.go`, `internal/runner/contention.go`) |
| `LookUpStage2Fails` | `SegmentStore.load` returns `complete = false`, so `loadStage2` returns nothing and forgets what the run has seen of the package (`forget`, `segment.go`) |
| `Evaluated`: `"Sq"`, `"Sp"`, `"U"` | a pass of the test alone with nothing else running (`Update.QuietTests`), any other pass, also one in a process with other tests (`evaluator.nextBatch`), and a pass that stays Unchecked (`evaluator.recheck`, `internal/runner/evaluate.go`; `internal/runner/snapshot.go`) |
| `EvaluateWithoutCache` | a run with `Config.NoReuse` (`--no-cache`), which saves but looks nothing up |
| `EvaluateOthers` | a run that evaluates other mutants of the package only (`--only`, `--since`, `--mutants-per-line`, `--include-test-changes`, or a `--time-budget` that is spent before the mutant): its segment has no entry of the mutant |
| `CarryOver`, `ListToSave` | `SegmentStore.unseenDoubts`, `carriedOver`, and the time in `SegmentStore.save` (`segment.go`) |
| `SaveTime`, `WriteSegment` | `at := max(now, last+1, newest+1)` and `createFile` in `SegmentStore.save` (`segment.go`) |
| `CompactRead`, `CompactWrite`, `CompactDelete` | `SegmentStore.compact`, `combine` (`internal/cache/compact.go`), called by `tidy` and `prune` (`internal/cache/gc.go`) |
| `Cut`, `DeleteCutOff`, `CutIsDone` | `packageFiles.cut`, `SegmentStore.cutIsDone` (`gc.go`), called by `tidy`, `prune` and `Clean` |
| `SaveToSeed` | a Save of another store whose directory is the seed of this one (`OpenSegments`, `segment.go`) |
| `run[r].seen`, `run[r].gap` | `SegmentStore.seen`, `SegmentStore.gaps` (`segment.go`) |
| `TestVer`, `Rewritten` | `Entry.TestHashes` against the hashes of the run (`cache.Plan`, `internal/cache/cache.go`) |
| statuses `"S"`, `"U"`, `"K"`, `"T"` | `Entry.Status` Survived with no `Unchecked`, Survived with `Unchecked`, Killed, Timeout (`cache.go`) |

### Steps

Each action is one step that other processes cannot get into. The model is only as good as these are true:

- A lookup (`LookUpStage1`, `LookUpStage2`) and the listing of a Save (`ListToSave`) see the directory as it is
  at one moment. In the code, a segment is complete when it gets its name (`createFile`) and never changes,
  and `SegmentStore.load` lists again whenever a file that it listed is gone, so what it returns is what one
  listing showed. Between the two lookups of a run, and between a lookup and the Save, anything can happen.
- A Save is two steps: `ListToSave` reads the segments that the run has not seen and decides the time, and
  `WriteSegment` makes the segment appear. Another run can save in between.
- An evaluation finds what the code says it does. A run tests a mutant with several tests in one process first (a
  batch). If the batch passes, that is `"Sp"` for each of them, never `"Sq"`, even with `--parallel 1` and nothing
  else running, because a test may pass there only thanks to what an earlier one left behind. So it settles no
  doubt. A run that knows about one does not put the test into a batch, and checks its pass again if something
  else was running (`evaluator.recheck`).
  `"Sq"` and `"K"` come only from launches of the test alone (or of all tests together) with nothing else running,
  and `"T"` never from a batch either: one that fails or is stopped only leads to such launches
  (`evaluator.decide`; `TestRunBatchQuiet`, `TestRunBatch`). Runs with `--isolate-tests` have no batches. They
  have another `EnvKey`, so the results of the two modes never meet.
- What a launch does is taken as a fact about the mutant and the test, also if it depends on the iteration order
  of a map: each launch fixes that order, and a pass stands for all orders that the test is run in
  (`testSource.orders`).
- Combining is one step that reads, one that creates the new segment, and one for each old segment that is
  deleted. Removing is one step that creates the cutFile, and one for each segment that is deleted.

### Bounds

| Configuration | Runs | At the same time | Package hashes | Also | States (distinct) |
| --- | --- | --- | --- | --- | --- |
| `writers.cfg` | 3, in any order | 2 | 2 | the clock stands still | 282,601 (136,717) |
| `sequence.cfg` | 4 | 1 | 2 | runs that save other mutants only | 190,059 (123,799) |
| `tidy.cfg` | 3 | 1 | 2 | combining once, removing once | 783,233 (265,007) |
| `compact.cfg` | 3, in any order | 2 | 2 | combining once, no Timeout | 581,611 (267,685) |
| `seed.cfg` | 3 | 1 | 2 | one segment in the seed, a clock that goes on | 237,749 (153,869) |
| `seed-cut.cfg` | 2 | 1 | 2 | one segment in the seed, removing once, a clock that goes on | 116,063 (51,059) |
| `gap.cfg` | 3 | 1 | 3 | lookups that read one segment of other hashes, one segment in the seed | 903,436 (570,637) |
| `chart.cfg` | 2 | 1 | 1 | small enough to draw | 33 (27) |
| `rewritten.cfg` | 4 | 1 | 2, one with another version of the test | | 69,255 (51,293) |
| `gives-up.cfg` | 3 | 1 | 2 | a stage 2 lookup that can give up | 6,969 (4,629) |
| `gap-seed.cfg` | 3 | 1 | 3 | as `gap.cfg`, with a clock that goes on, no Timeout | 516,286 (333,517) |
| `deep-writers.cfg` (`-deep`) | 4, in any order | 2 | 2 | the clock stands still | 26,333,721 (14,946,449) |
| `cut.cfg` (`-deep`) | 3, in any order | 2 | 2 | removing once | 3,062,719 (1,326,595) |
| `deep-compact.cfg` (`-deep`) | 3, in any order | 2 | 2 | combining once | 1,067,167 (487,111) |
| `deep-tidy.cfg` (`-deep`) | 4 | 1 | 2 | combining twice, removing once | 50,646,327 (15,121,945) |
| `deep-seed.cfg` (`-deep`) | 3 | 2 | 2 | one segment in the seed, combining once, a clock that goes on | 23,477,867 (10,370,429) |
| `deep-all.cfg` (`-deep`) | 3 | 1 | 3, one with another version of the test | everything above at once | 87,324,720 (27,592,704) |

In all of them, segments are combined when there are 2 with the same package hash (`compactThreshold` is 5).
Every configuration has runs that look the package up in both stages and runs that look nothing up
(`--no-cache`). `writers.cfg` and `sequence.cfg` also have runs that do not reuse in stage 1 because they
select mutants by their covering tests (`selection.late`), and `sequence.cfg` has runs that save other mutants
only.

Where the runs are one after the other, and in `deep-seed.cfg`, they start in the order of their numbers.
That leaves nothing out: the number of a run only matters as the writer of an entry, and only between two
entries of the same time. A run that lists the directory after the other one was saved never makes such an
entry, nor does any run when the clock goes on.

## Checks that have to fail

A property that cannot fail checks nothing. Each `Break` switch takes one guard of the code out of the model,
and `checks.json` records the invariant that is violated then and the length of the shortest counterexample.

| `Break` | What the code would do | Configuration | Violates | Steps |
| --- | --- | --- | --- | --- |
| `CarryUnseen` | `unseenDoubts` does not take over the doubts in segments that the run has not seen | `writers.cfg` | `SaveSound` | 6 |
| `Hint` | a run that finds an open doubt (`openDoubts`) does not check a pass again | `writers.cfg` | `SaveSound` | 6 |
| `Stage1Others` | `chooseStage1` reads the segments with the hash of the run only | `writers.cfg` | `ReuseSound` | 7 |
| `PastNewest` | `save` takes the time of the clock, and not one past the newest segment | `writers.cfg` | `ReuseSound` | 7 |
| `HiddenDoubts` | `candidates` does not add the doubts that a newer entry with the same hash replaced | `sequence.cfg` | `ReuseSound` | 10 |
| `Doubtful` | `chooseEntry` does not ask `Doubtful` | `rewritten.cfg` | `ReuseSound` | 11 |
| `CondenseDoubts` | `combine` does not keep the doubts of the entries that were replaced | `tidy.cfg` | `SaveSound` | 12 |
| `CompactOrder` | `compact` deletes the old segments before it creates the new one | `tidy.cfg` | `ReuseSound` | 9 |
| `CutByHash` | results are removed one package hash at a time, whatever their age, and not from the oldest on | `tidy.cfg` | `ReuseSound` | 10 |
| `SeedRule` | a newer entry of the seed supersedes an entry of the store's own directory | `seed.cfg` | `ReuseSound` | 5 |
| `CutDoneSeed` | `cutIsDone` does not look at the seed | `seed-cut.cfg` | `ReuseSound` | 8 |
| `Stage1Gap` | `Current` uses a Survived that is in the gap of `chooseStage1` | `gap.cfg` | `ReuseSound` | 8 |
| `Stage2Gap` | `loadStage2` does not leave out what is in the gap | `gap.cfg` | `ReuseSound` | 6 |
| `CarryGap` | `unseenDoubts` does not return the doubts in the gap of the last lookup | `gap.cfg` | `SaveSound` | 8 |
| `GapSeed` | a gap does not leave out the entries of the seed that are newer than what was skipped of the store's own directory (`gap.seed`) | `gap-seed.cfg` | `ReuseSound` | 6 |
| `SettledForAll` | `hiddenDoubts` drops a doubt that an entry with its package hash settles, whatever the version of the test (fixed finding 1) | `rewritten.cfg` | `ReuseSound` | 10 |
| `KeepSeen` | a stage 2 lookup that gives up does not forget which segments the run has seen (fixed finding 2) | `gives-up.cfg` | `SaveSound` | 7 |
| `GapSeedTime` | a gap that leaves out the seed does not reach up to the newest segment of the seed (fixed finding 3) | `gap-seed.cfg` | `ReuseSound` | 9 |
| `HeldBack` | `mergeEntries` does not return an entry of the seed if the newest entry of the store's own directory with its package hash is a doubt (fixed finding 4) | `seed.cfg` | `ReuseSound` | 9 |

`Doubtful` needs two versions of the test to fail: with one version, the other conditions of `chooseEntry`
already keep the run from an entry that `Doubtful` would reject. Only `rewritten.cfg` and `deep-all.cfg` have two.

Two guards are in the model, but taking them out does not make it fail, so the model would not notice if
the code lost them:

- The condition of `chooseEntry` that the newest entry, and the newest one of the store's own directory, is not a
  doubt. With one mutant and one test, `Doubtful` covers it. The same goes for what it needs of
  `CandidateEntry.Replaced`: that an entry of the seed does not replace one of the store's own directory.
- The condition of `chooseEntry` that the valid entries do not disagree. It is what `ReuseSound` asks of stage 2,
  but the property only looks at the newest result of each package hash, and `chooseEntry` is stricter.

## Findings

There are no known violations of the properties by the code at the sync commit. These four were found at
`ba502b3` and are fixed. Each one was replayed against the code, and is a test of `internal/cache` now. The
`Break` switch brings the old behavior back, so that the command says if the model does not notice it any more.

### 1. A doubt that is settled within its package hash was dropped for all versions of the test

`hiddenDoubts` (`doubt.go`) dropped a doubt that any entry with the same package hash settles. But whether a
doubt is settled depends on the version of the test (`Entry.unsettled`): a result for another version of the
test does not settle it for this one. So an older Survived with another package hash was reused, in stage 1
(`Current`) and in stage 2 (`Candidates`), although the doubt speaks against it. If the result that settles
the doubt has a third package hash, the same Survived was, correctly, not reused.

Counterexample (`break/SettledForAll`, 10 steps): a run saves Survived for hash a. The test is rewritten (hash
b). A run saves Survived with the test Unchecked for b, and another one Killed for b. The package goes back to a:
the next run reuses the first Survived in stage 1.

The fix: `hiddenDoubts` returns such a doubt too, but in `CandidateEntry.Settled` instead of `Unchecked`, with the
version of the test for which it is settled. `Entry.unsettled` compares that with the version of the result. To
return the doubt like any other would be sound as well, but it would come back for the same version of the test
once a Timeout replaces the entry that settled it. The version survives combining, because `condense` keeps the
`TestHashes` of what settles a doubt. In a combined segment without them, the doubt counts for all versions.
`openDoubts`, which does not ask for the version, takes the doubt as settled as before. `TestSettledForVersion`
and `TestDoubtsComplete` check this.

### 2. A run did not take over a doubt that it saw in stage 1 if the stage 2 lookup gave up

`Current` marks the segments with the package hash of the run as seen. If the entry there is a doubt, the run
goes on to stage 2. If that lookup gives up because a segment stays in use by another program
(`SegmentStore.load` returns `complete = false`), `loadStage2` returns nothing, so the run does not hear
about the doubt (`openDoubts`) and does not check a pass again. `unseenDoubts` then skipped the segment because
it was seen, and `Save` wrote a Survived with nothing Unchecked over the doubt.

Counterexample (`break/KeepSeen`, 7 steps): a run saves Survived with the test Unchecked for hash a. The next run
with hash a looks it up in stage 1, cannot use it, gets nothing in stage 2, evaluates the mutant, sees the
test pass, and saves Survived.

With `--include-test-changes`, it was worse, because `addEarlier` (`internal/runner/selection.go`) looks a package
up for stage 2 before stage 1, only to select mutants. So the segments with all package hashes were seen.

The fix: a stage 2 lookup that gives up forgets all segments of the package that the run has seen, and the gap of
an earlier lookup (`forget`), so that `Save` reads all segments, as it does after a run that looked nothing up.
In addition, `addEarlier` uses `SegmentStore.Peek`, which finds the same but does not count as a lookup.
`TestSaveAfterFailedLookup` and `TestPeek` check this.

### 3. A gap that drops the seed kept entries that a newer entry of the seed speaks against

When the limits of stage 2 skip a segment of the store's own directory, the lookup leaves out all entries of
the seed (`gap.seed`), because a doubt in the skipped segment could speak against them. But an entry of the
store's own directory that is newer than the gap stayed, also if an entry of the seed was newer still and spoke
against it: a doubt, or a Killed against a Survived. The run reused the entry. For a doubt, `Save` took it
over afterwards (`unseenDoubts`), so the store was right again, but the report of that run was not.

Counterexample (`break/GapSeedTime`, 9 steps): two runs save Killed for hash a. The seed gets a newer Survived for
hash b. A run with hash b reads one segment of hash a in stage 2, skips the other, drops the seed, and reuses
the Killed.

The fix: a gap that drops the seed reaches up to the newest segment of the seed (`readStage2`), so that nothing
older than what was dropped is left. `TestStage2GapSeed` checks this.

### 4. An entry of the seed that was held back was not seen when it said the opposite

An entry of the seed was not returned while the newest entry with its package hash in the store's own directory
was a doubt (`heldBack`, which `mergeEntries` applied to the segments of one package hash). The reason was that
the run of the seed did not know about the doubt, so its Survived says nothing about it. But `heldBack` hid a
Killed of the seed too, and it went on hiding the entry after a result with another package hash had settled
the doubt. So `chooseEntry` could not see that the entry of the seed is newer than a result with another package
hash and says the opposite, and reused that result.

Counterexample (`break/HeldBack`, 9 steps): a run saves Survived with the test Unchecked for hash a, and another
one Killed for hash b, which settles the doubt. A run with hash a cannot use the doubt in stage 1. The seed gets a
newer Survived for hash a. In stage 2, the run does not get it, and reuses the Killed. The code did the same the
other way round: with a doubt for hash b and a later Survived for hash a in the store's own directory, a newer
Killed for hash b in the seed was not returned.

The fix: `mergeEntries` does not hold entries of the seed back. The doubt is not lost by that: it is still one of
the entries (`hiddenDoubts`), an entry of the seed neither supersedes nor replaces it (`CandidateEntry.supersedes`,
`CandidateEntry.Replaced`), and so `Doubtful` rejects a Survived of the seed that it speaks against. The check
`break/SeedRule` shows that the model fails without that rule. `TestSeedOpposite` and `TestSegmentSeedUnchecked`
check both.

## What is not covered

- One package, one mutant, one test, one `ScopeHash`. Entries with several tests, of which some are Unchecked
  and some not, are not in the model, nor is `carriedOver` choosing among tests.
- When an entry is still valid for the run (`chooseEntry` with `cache.Plan`: the hashes of the tests, the
  timeout, `WithinLimit` for a Timeout at the hit limit, `noInfection`) is one number, the version of the test.
  `TestWithinLimit`, `TestChooseEntry` and `TestVerifyReuse` cover the rules themselves.
- A listing of the directory is one moment. A listing that shows a file twice or not at all while other
  processes create and delete files is not in the model.
- A run looks a package up once in each stage, and saves once. A run that saves several updates of a package (with
  what `compact` does about `seen`) is not in the model. Nor is the earlier lookup of a run that selects mutants by
  the tests that changed (`selection`, `--include-test-changes`). It uses `SegmentStore.Peek`, which leaves `seen`
  and `gaps` as they are, so it makes no difference to the two lookups in the model.
- One process combines segments at a time, and it reads all of them. Two processes that combine the same
  segments, and one that cannot read some of them, are not in the model.
- The seed only gets new segments. Its own combining and removing are not in the model.
- Which segments are removed (`maxHashes`, `Limits`, the marks of `Reused`) is any choice from the oldest on.
  That `cutIsDone` waits for an hour (`tmpLimit`) is the assumption that no process is still combining
  segments that it read before the cut.
- The limits of a lookup are numbers of segments. Sizes (`maxSegmentBytes`) and the difference between
  segments of the whole package and of a part are not in the model.
- Errors of the file system other than a lookup that gives up, and a Save that fails.
- The bounds: at most 4 runs, 2 at the same time, 3 package hashes, 2 versions of the test, 2 times that
  segments are combined, 1 time that results are removed, and 1 segment in the seed. Results are removed
  while two runs are going on at the same time only with `-deep`.

The model complements the Go tests. `TestVerifyReuse` (`-tags verify`) compares what real runs report on real
packages with and without the cache, one run after the other. The model has nothing of the evaluation, but
every order of the steps of several processes.

## Observations

These are not violations of the properties, but they came up while the model was compared with the code:

- A Save whose time is not past a cutFile that was created after it listed the directory writes a segment
  that never counts. Nothing wrong is reused, but the results of that run are lost without a message.
- A newer Killed of the seed is used although there is a doubt in the store's own directory, in stage 1 if it has
  the package hash of the run. The doubt is about a pass, and the verdict of Killed does not rest on one. In stage
  2, `chooseEntry` is stricter: it evaluates the mutant if the newest entry of the store's own directory is a doubt.
- After results are removed (a cutFile), a Survived of the seed that a doubt in the store's own directory spoke
  against is used again, if the doubt was removed. This is what the comment of `Clean` says.

## Keeping the model true

The model is worth something only while it describes the code. `go run ./tools/modelcheck` says which of the
files in `covers` (`checks.json`) differ from the `sync` commit. `.agents/skills/verify-cache-soundness/SKILL.md`
says what to do then, and how to tell a bug in the code from an error in the model.
